// MIT License
//
// Copyright (c) 2021 TFG Co
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in all
// copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
// SOFTWARE.

package healthcontroller

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/topfreegames/maestro/internal/core/filters"
	"github.com/topfreegames/maestro/internal/core/operations/rooms/add"
	"github.com/topfreegames/maestro/internal/core/operations/rooms/remove"

	"github.com/topfreegames/maestro/internal/core/entities"
	"github.com/topfreegames/maestro/internal/core/entities/game_room"
	"github.com/topfreegames/maestro/internal/core/logs"
	"github.com/topfreegames/maestro/internal/core/ports"
	porterrors "github.com/topfreegames/maestro/internal/core/ports/errors"

	"github.com/topfreegames/maestro/internal/core/entities/operation"
	"github.com/topfreegames/maestro/internal/core/operations"
	"go.uber.org/zap"
)

const (
	// TODO: refactor both maxSurge consts to SchedulerController
	schedulerMaxSurgeRelativeSymbol = "%"
	defaultMaxSurge                 = 1
)

// Config have the configs to execute healthcontroller.
type Config struct {
	RoomInitializationTimeout time.Duration
	RoomPingTimeout           time.Duration
	RoomDeletionTimeout       time.Duration
}

// Executor holds dependencies to execute Executor.
type Executor struct {
	autoscaler       ports.Autoscaler
	roomStorage      ports.RoomStorage
	roomManager      ports.RoomManager
	instanceStorage  ports.GameRoomInstanceStorage
	schedulerStorage ports.SchedulerStorage
	operationManager ports.OperationManager
	config           Config
}

var _ operations.Executor = (*Executor)(nil)

// NewExecutor creates a new instance of Executor.
func NewExecutor(
	roomStorage ports.RoomStorage,
	roomManager ports.RoomManager,
	instanceStorage ports.GameRoomInstanceStorage,
	schedulerStorage ports.SchedulerStorage,
	operationManager ports.OperationManager,
	autoscaler ports.Autoscaler,
	config Config,
) *Executor {
	return &Executor{
		autoscaler: autoscaler,
		// TODO: replace roomStorage operations with roomManager
		roomStorage:      roomStorage,
		roomManager:      roomManager,
		instanceStorage:  instanceStorage,
		schedulerStorage: schedulerStorage,
		operationManager: operationManager,
		config:           config,
	}
}

// Execute run the operation health_controller.
func (ex *Executor) Execute(ctx context.Context, op *operation.Operation, definition operations.Definition) error {
	logger := zap.L().With(
		zap.String(logs.LogFieldSchedulerName, op.SchedulerName),
		zap.String(logs.LogFieldOperationDefinition, op.DefinitionName),
		zap.String(logs.LogFieldOperationPhase, "Execute"),
		zap.String(logs.LogFieldOperationID, op.ID),
	)
	def := definition.(*Definition)

	gameRoomIDs, instances, scheduler, err := ex.loadActualState(ctx, op, logger)
	if err != nil {
		return err
	}

	logger = logger.With(zap.String(logs.LogFieldSchedulerVersion, scheduler.Spec.Version))

	nonexistentGameRoomsIDs, existentGameRoomsInstancesMap := ex.mapExistentAndNonExistentGameRooms(gameRoomIDs, instances)
	if len(nonexistentGameRoomsIDs) > 0 {
		logger.Error("found registered rooms that no longer exists")
		ex.tryEnsureCorrectRoomsOnStorage(ctx, op, logger, nonexistentGameRoomsIDs)
	}

	availableRooms, expiredRooms := ex.findAvailableAndExpiredRooms(ctx, scheduler, op, existentGameRoomsInstancesMap)
	reportCurrentNumberOfRooms(scheduler.Game, scheduler.Name, len(availableRooms))

	if len(expiredRooms) > 0 {
		logger.Sugar().Debugf("found %v expired rooms to be deleted", len(expiredRooms))
		err = ex.enqueueRemoveExpiredRooms(ctx, op, logger, expiredRooms)
		if err != nil {
			logger.Error("could not enqueue operation to delete expired rooms", zap.Error(err))
		}
		ex.setTookAction(def, true)
	}

	desiredNumberOfRooms, isRollingUpdating, err := GetDesiredNumberOfRooms(ctx, ex.autoscaler, ex.roomStorage, ex.schedulerStorage, logger, scheduler, availableRooms)
	if err != nil {
		logger.Error("error getting the desired number of rooms", zap.Error(err))
		return err
	}
	reportDesiredNumberOfRooms(scheduler.Game, scheduler.Name, desiredNumberOfRooms)

	err = ex.ensureDesiredAmountOfInstances(ctx, op, def, scheduler, logger, availableRooms, existentGameRoomsInstancesMap, desiredNumberOfRooms, isRollingUpdating)
	if err != nil {
		logger.Error("cannot ensure desired amount of instances", zap.Error(err))
		return err
	}

	return nil
}

// Rollback does not execute anything when a rollback executes.
func (ex *Executor) Rollback(ctx context.Context, op *operation.Operation, definition operations.Definition, executeErr error) error {
	return nil
}

// Name return the name of the operation.
func (ex *Executor) Name() string {
	return OperationName
}

func (ex *Executor) loadActualState(ctx context.Context, op *operation.Operation, logger *zap.Logger) (gameRoomIDs []string, instances []*game_room.Instance, scheduler *entities.Scheduler, err error) {
	gameRoomIDs, err = ex.roomStorage.GetAllRoomIDs(ctx, op.SchedulerName)
	if err != nil {
		logger.Error("error fetching game rooms")
		return
	}
	instances, err = ex.instanceStorage.GetAllInstances(ctx, op.SchedulerName)
	if err != nil {
		logger.Error("error fetching instances")
		return
	}

	scheduler, err = ex.schedulerStorage.GetScheduler(ctx, op.SchedulerName)
	if err != nil {
		return
	}
	return
}

func (ex *Executor) tryEnsureCorrectRoomsOnStorage(ctx context.Context, op *operation.Operation, logger *zap.Logger, nonexistentGameRoomIDs []string) {
	for _, gameRoomID := range nonexistentGameRoomIDs {
		roomStorageErr := ex.roomStorage.DeleteRoom(ctx, op.SchedulerName, gameRoomID)
		instanceStorageErr := ex.instanceStorage.DeleteInstance(ctx, op.SchedulerName, gameRoomID)
		if roomStorageErr != nil {
			msg := fmt.Sprintf("could not delete nonexistent room %s from storage", gameRoomID)
			logger.Warn(msg, zap.Error(roomStorageErr))
		}

		if instanceStorageErr != nil {
			msg := fmt.Sprintf("could not delete nonexistent instance %s from storage", gameRoomID)
			logger.Warn(msg, zap.Error(instanceStorageErr))
			continue
		}

		logger.Sugar().Warnf("removed nonexistent room from instance and game room storage: %s", gameRoomID)
	}
}

func (ex *Executor) ensureDesiredAmountOfInstances(ctx context.Context, op *operation.Operation, def *Definition, scheduler *entities.Scheduler, logger *zap.Logger, availableRooms []string, instances map[string]*game_room.Instance, desiredAmount int, isRollingUpdating bool) error {
	var msgToAppend string
	var tookAction bool
	actualAmount := len(availableRooms)
	removeAmount := actualAmount - desiredAmount
	rollingDrain := isRollingUpdating && scheduler.DrainActiveRooms
	if rollingDrain && removeAmount == 0 {
		// A pending old pod can fill the scheduler's surge limit without
		// contributing capacity. Free its slot before adding a replacement.
		var err error
		removeAmount, err = ex.countSupersededPendingRooms(ctx, scheduler, availableRooms, instances)
		if err != nil {
			return err
		}
	}
	logger = logger.With(zap.Int("actual", actualAmount), zap.Int("desired", desiredAmount))
	switch {
	case removeAmount > 0:
		removeDefinition := &remove.Definition{
			Amount: removeAmount,
			Reason: remove.ScaleDown,
		}
		if isRollingUpdating {
			removeDefinition.Reason = remove.RollingUpdateReplace
			if rollingDrain {
				removeDefinition.TargetVersion = scheduler.Spec.Version
				removeDefinition.MinimumAvailableRooms = desiredAmount
			} else {
				removeDefinition.Amount = CapRollingUpdateDownscaleAmount(ctx, availableRooms, removeAmount, ex.roomStorage, scheduler, logger)
			}
		}
		removeOperation, err := ex.operationManager.CreatePriorityOperation(ctx, op.SchedulerName, removeDefinition)
		if err != nil {
			return err
		}
		tookAction = true
		if rollingDrain {
			msgToAppend = fmt.Sprintf("created operation (id: %s) for rolling replacement of up to %d rooms.", removeOperation.ID, removeDefinition.Amount)
		} else {
			msgToAppend = fmt.Sprintf("created operation (id: %s) to remove %v rooms.", removeOperation.ID, removeDefinition.Amount)
		}
	case actualAmount < desiredAmount: // Need to scale up
		addAmount := desiredAmount - actualAmount
		addOperation, err := ex.operationManager.CreatePriorityOperation(ctx, op.SchedulerName, &add.Definition{
			Amount: int32(addAmount),
		})
		if err != nil {
			return err
		}
		tookAction = true
		msgToAppend = fmt.Sprintf("created operation (id: %s) to add %v rooms.", addOperation.ID, addAmount)
	default: // No need to scale
		tookAction = false
		msgToAppend = "current amount of rooms is equal to desired amount, no changes needed"
	}

	logger.Debug(msgToAppend)
	ex.setTookAction(def, tookAction)
	if tookAction {
		ex.operationManager.AppendOperationEventToExecutionHistory(ctx, op, msgToAppend)
	}
	return nil
}

func (ex *Executor) countSupersededPendingRooms(ctx context.Context, scheduler *entities.Scheduler, availableRooms []string, instances map[string]*game_room.Instance) (int, error) {
	count := 0
	for _, id := range availableRooms {
		if instances[id].Status.Type != game_room.InstancePending {
			continue
		}
		room, err := ex.roomStorage.GetRoom(ctx, scheduler.Name, id)
		if errors.Is(err, porterrors.ErrNotFound) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("read pending room %s for rolling update: %w", id, err)
		}
		if scheduler.IsSupersededPendingRoom(room) {
			count++
		}
	}
	return count, nil
}

func (ex *Executor) findAvailableAndExpiredRooms(ctx context.Context, scheduler *entities.Scheduler, op *operation.Operation, existentGameRoomsInstancesMap map[string]*game_room.Instance) (availableRoomsIDs, expiredRoomsIDs []string) {
	terminationTimedOutRooms := 0
	terminatedRooms := 0

	for gameRoomId, instance := range existentGameRoomsInstancesMap {
		if instance.Status.Type == game_room.InstanceUnknown {
			continue
		}
		if instance.Status.Type == game_room.InstancePending {
			availableRoomsIDs = append(availableRoomsIDs, gameRoomId)
			continue
		}

		room, err := ex.roomStorage.GetRoom(ctx, op.SchedulerName, gameRoomId)
		if err != nil {
			continue
		}

		switch {
		case ex.isInitializingRoomExpired(room):
			expiredRoomsIDs = append(expiredRoomsIDs, gameRoomId)
		case ex.isRoomPingExpired(room):
			expiredRoomsIDs = append(expiredRoomsIDs, gameRoomId)
		case ex.isRoomTerminatingExpired(room):
			expiredRoomsIDs = append(expiredRoomsIDs, gameRoomId)
			terminationTimedOutRooms += 1
		case ex.isRoomStatus(room, game_room.GameStatusTerminated):
			expiredRoomsIDs = append(expiredRoomsIDs, gameRoomId)
			terminatedRooms += 1
		case ex.isRoomStatus(room, game_room.GameStatusTerminating):
			continue
		case ex.isRoomStatus(room, game_room.GameStatusError):
			continue
		default:
			availableRoomsIDs = append(availableRoomsIDs, gameRoomId)
		}
	}

	reportRoomsWithTerminationTimeout(scheduler.Game, scheduler.Name, terminationTimedOutRooms)
	reportRoomsProperlyTerminated(scheduler.Game, scheduler.Name, terminatedRooms)

	return availableRoomsIDs, expiredRoomsIDs
}

func (ex *Executor) isInitializingRoomExpired(room *game_room.GameRoom) bool {
	timeDurationInPendingState := time.Since(room.CreatedAt)
	return (ex.isRoomStatus(room, game_room.GameStatusPending) || ex.isRoomStatus(room, game_room.GameStatusUnready)) &&
		timeDurationInPendingState > ex.config.RoomInitializationTimeout
}

func (ex *Executor) isRoomPingExpired(room *game_room.GameRoom) bool {
	timeDurationWithoutPing := time.Since(room.LastPingAt)
	return !ex.isRoomStatus(room, game_room.GameStatusPending) && timeDurationWithoutPing > ex.config.RoomPingTimeout
}

func (ex *Executor) isRoomTerminatingExpired(room *game_room.GameRoom) bool {
	timeDurationWithoutPing := time.Since(room.LastPingAt)
	return ex.isRoomStatus(room, game_room.GameStatusTerminating) && timeDurationWithoutPing > ex.config.RoomDeletionTimeout
}

func (ex *Executor) isRoomStatus(room *game_room.GameRoom, status game_room.GameRoomStatus) bool {
	return room.Status == status
}

func (ex *Executor) enqueueRemoveExpiredRooms(ctx context.Context, op *operation.Operation, logger *zap.Logger, roomsIDs []string) error {
	removeOperation, err := ex.operationManager.CreatePriorityOperation(ctx, op.SchedulerName, &remove.Definition{
		RoomsIDs: roomsIDs,
		Reason:   remove.Expired,
	})
	if err != nil {
		return err
	}

	msgToAppend := fmt.Sprintf("created operation (id: %s) to remove expired %v rooms.", removeOperation.ID, len(roomsIDs))
	logger.Debug(msgToAppend)
	ex.operationManager.AppendOperationEventToExecutionHistory(ctx, op, msgToAppend)

	return nil
}

func (ex *Executor) mapExistentAndNonExistentGameRooms(gameRoomIDs []string, instances []*game_room.Instance) ([]string, map[string]*game_room.Instance) {
	roomIdCountMap := make(map[string]int)
	nonexistentGameRoomsIDs := make([]string, 0)
	existentGameRoomsInstancesMap := make(map[string]*game_room.Instance)
	for _, gameRoomID := range gameRoomIDs {
		roomIdCountMap[gameRoomID]++
	}
	for _, instance := range instances {
		roomIdCountMap[instance.ID]++
	}

	for roomId, count := range roomIdCountMap {
		if count != 2 {
			nonexistentGameRoomsIDs = append(nonexistentGameRoomsIDs, roomId)
		}
	}

	for _, instance := range instances {
		if roomIdCountMap[instance.ID] == 2 {
			existentGameRoomsInstancesMap[instance.ID] = instance
		}
	}

	return nonexistentGameRoomsIDs, existentGameRoomsInstancesMap
}

func (ex *Executor) setTookAction(def *Definition, tookAction bool) {
	if def.TookAction != nil && *def.TookAction {
		return
	}
	def.TookAction = &tookAction
}

func CanPerformDownscale(ctx context.Context, autoscaler ports.Autoscaler, scheduler *entities.Scheduler, logger *zap.Logger) (bool, string) {
	can, err := autoscaler.CanDownscale(ctx, scheduler)
	if err != nil {
		logger.Error("error checking if scheduler can downscale", zap.Error(err))
		return can, err.Error()
	}

	if !can {
		message := fmt.Sprintf("scheduler %s can't downscale, occupation is above the threshold", scheduler.Name)
		logger.Info(message)
		return false, message
	}

	cooldown := 0
	if scheduler.Autoscaling != nil {
		cooldown = scheduler.Autoscaling.Cooldown
	}
	cooldownDuration := time.Duration(cooldown) * time.Second
	waitingCooldown := scheduler.LastDownscaleAt.Add(cooldownDuration).After(time.Now().UTC())

	if can && waitingCooldown {
		message := fmt.Sprintf("scheduler %s can downscale, but cooldown period has not passed yet", scheduler.Name)
		logger.Info(message)
		return false, message
	}

	return can && !waitingCooldown, "ok"
}

// TODO: refactor this logic into its own operation with its own deployment.
// Responsible for:
// 1. Get desired number of rooms from autoscaling or roomsReplica
// 2. Check if we are in the middle of a rolling update
// 3. Recalculate desired number of rooms if we are in a rolling update
// Then, the healthcontroller operation will only be responsible for checking if the
// desired number of rooms is correct and if not, create an operation to add or remove rooms.
func GetDesiredNumberOfRooms(
	// TODO: use context from SchedulerController execute once moved
	ctx context.Context,
	// TODO: get pors from SchedulerController operation once moved
	autoscaler ports.Autoscaler,
	roomStorage ports.RoomStorage,
	schedulerStorage ports.SchedulerStorage,
	logger *zap.Logger,
	scheduler *entities.Scheduler,
	availableRooms []string,
) (desiredNumber int, isRollingUpdating bool, err error) {
	desiredNumber = scheduler.RoomsReplicas
	schedulerUpperLimit := scheduler.RoomsReplicas
	if scheduler.Autoscaling != nil && scheduler.Autoscaling.Enabled {
		schedulerUpperLimit = scheduler.Autoscaling.Max
		desiredNumber, err = autoscaler.CalculateDesiredNumberOfRooms(ctx, scheduler)
		if err != nil {
			logger.Error("error using autoscaling policy to calculate the desired number of rooms, using roomsReplica", zap.Error(err), zap.Int("desired", desiredNumber))
			return
		}
	}

	// Check if we are rolling updating and need to recalculate the desired number of rooms
	isRollingUpdating = IsRollingUpdating(ctx, roomStorage, schedulerStorage, logger, scheduler, availableRooms)
	if isRollingUpdating {
		// Recalculate desired number of rooms based on the MaxSurge
		maxSurgeAmount, err := ComputeMaxSurge(scheduler, desiredNumber)
		if err != nil || maxSurgeAmount <= 0 {
			logger.Warn("failed to compute max surge, using default value", zap.Error(err), zap.Int("defaultMaxSurge", defaultMaxSurge))
			maxSurgeAmount = 1
		}
		upperLimitOfRooms := desiredNumber + maxSurgeAmount
		if scheduler.Autoscaling != nil && scheduler.Autoscaling.Enabled {
			upperLimitOfRooms = int(math.Min(float64(upperLimitOfRooms), float64(schedulerUpperLimit)))
		}
		// If we have room to grow, we should grow to the upper limit. If not, set the desired calculated
		if len(availableRooms) < upperLimitOfRooms {
			logger.Debug("recalculated desired number of rooms based on rolling update", zap.Int("autoscale", desiredNumber), zap.Int("upperLimit", upperLimitOfRooms), zap.Int("maxSurge", maxSurgeAmount))
			desiredNumber = upperLimitOfRooms
		}
	}

	if len(availableRooms) > desiredNumber {
		willDownscale := true
		if scheduler.Autoscaling != nil && scheduler.Autoscaling.Enabled {
			canDownscale, msg := CanPerformDownscale(ctx, autoscaler, scheduler, logger)
			if !canDownscale {
				willDownscale = false
				desiredNumber = len(availableRooms)
				logger.Debug("scheduler can't downscale, keeping the current number of rooms", zap.String("reason", msg))
			}
		}
		if willDownscale {
			scheduler.LastDownscaleAt = time.Now().UTC()
			if err := schedulerStorage.UpdateScheduler(ctx, scheduler); err != nil {
				logger.Error("error updating scheduler", zap.Error(err))
			}
		}
	}

	logger.Sugar().Debugf("[GetDesiredNumberOfRooms] desired %d, current %d, isRollingUpdating %t", desiredNumber, len(availableRooms), isRollingUpdating)
	return
}

func CapRollingUpdateDownscaleAmount(ctx context.Context, availableRooms []string, amountToBeDeleted int, roomStorage ports.RoomStorage, scheduler *entities.Scheduler, logger *zap.Logger) (downscaleAmount int) {
	roomAmountWithInactiveVersion := 0
	// Get downscale amount based on the number of rooms with inactive versions
	for _, roomID := range availableRooms {
		room, err := roomStorage.GetRoom(ctx, scheduler.Name, roomID)
		if err != nil {
			logger.Warn("error getting room while downscaling to check delete cap", zap.Error(err))
			continue
		}
		if room.Version != scheduler.Spec.Version {
			roomAmountWithInactiveVersion += 1
		}
		if roomAmountWithInactiveVersion >= amountToBeDeleted {
			return roomAmountWithInactiveVersion
		}
	}
	logger.Info(
		"readjusting desired number of rooms",
		zap.Int("roomAmountWithInactiveVersion", roomAmountWithInactiveVersion),
		zap.Int("originalDesiredNumberOfRooms", len(availableRooms)-amountToBeDeleted),
		zap.Int("originalAmountToBeDeleted", amountToBeDeleted),
		zap.Int("desiredNumberAfterAdjusting", len(availableRooms)-roomAmountWithInactiveVersion),
	)
	return roomAmountWithInactiveVersion
}

// TODO: refactor to SchedulerController execute
func IsRollingUpdating(
	// TODO: use context from SchedulerController execute once moved
	ctx context.Context,
	// TODO: get ports reference from the SchedulerController operation once moved
	roomStorage ports.RoomStorage,
	schedulerStorage ports.SchedulerStorage,
	logger *zap.Logger,
	scheduler *entities.Scheduler,
	availableRoomsIDs []string,
) bool {
	logger.Debug("checking if system is in the middle of a rolling update of scheduler")
	// TODO: build this struct during findAvailableAndExpiredRooms() call
	schedulerCache := make(map[string]*entities.Scheduler)
	for _, roomID := range availableRoomsIDs {
		room, err := roomStorage.GetRoom(ctx, scheduler.Name, roomID)
		// if err != nil we will miss the room, the system can still recover itself in
		// the next health_controller operation
		if err != nil || room.Version == scheduler.Spec.Version {
			continue
		}
		if _, ok := schedulerCache[room.Version]; !ok {
			roomScheduler, err := schedulerStorage.GetSchedulerWithFilter(ctx, &filters.SchedulerFilter{
				Name:    scheduler.Name,
				Version: room.Version,
			})
			// if err != nil when getting the scheduler we will miss this room, same as above, continue
			// we can get the next room of that scheduler and recover from the error
			if err != nil {
				continue
			}
			schedulerCache[room.Version] = roomScheduler
		}

		if schedulerCache[room.Version].IsMajorVersion(scheduler) {
			logger.Debug(
				"Rolling update detected, system has rooms with a major version of difference",
				zap.String("activeScheduler", scheduler.Spec.Version),
				zap.String("nonActiveSchedulerFound", room.Version),
			)
			return true
		}
	}
	logger.Debug("No rolling update detected, system only has rooms in previous minor scheduler versions")
	return false
}

// TODO: refactor to SchedulerController execute
func ComputeMaxSurge(scheduler *entities.Scheduler, desiredNumberOfRooms int) (maxSurgeNum int, err error) {
	if scheduler.MaxSurge != "" {
		isRelative := strings.HasSuffix(scheduler.MaxSurge, schedulerMaxSurgeRelativeSymbol)
		maxSurgeNum, err = strconv.Atoi(strings.TrimSuffix(scheduler.MaxSurge, schedulerMaxSurgeRelativeSymbol))
		if err != nil {
			return 0, fmt.Errorf("failed to parse max surge into a number: %w", err)
		}
		if isRelative {
			maxSurgeNum = int(math.Ceil((float64(maxSurgeNum) / 100.0) * float64(desiredNumberOfRooms)))
		}
	}

	return maxSurgeNum, nil
}
