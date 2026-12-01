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

package remove

import (
	"context"
	"errors"
	"fmt"

	"github.com/topfreegames/maestro/internal/core/entities/game_room"
	"github.com/topfreegames/maestro/internal/core/entities/operation"
	"github.com/topfreegames/maestro/internal/core/logs"
	"github.com/topfreegames/maestro/internal/core/operations"
	"github.com/topfreegames/maestro/internal/core/ports"
	porterrors "github.com/topfreegames/maestro/internal/core/ports/errors"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"golang.org/x/sync/errgroup"
)

const DefaultAmountLimit = 50

type Config struct {
	AmountLimit int
}
type Executor struct {
	roomManager      ports.RoomManager
	roomStorage      ports.RoomStorage
	operationManager ports.OperationManager
	schedulerManager ports.SchedulerManager
	config           Config
}

var _ operations.Executor = (*Executor)(nil)

// NewExecutor creates a new RemoveRoomExecutor
func NewExecutor(roomManager ports.RoomManager, roomStorage ports.RoomStorage, operationManager ports.OperationManager, schedulerManager ports.SchedulerManager, config Config) *Executor {
	if config.AmountLimit <= 0 {
		zap.L().Sugar().Infof("Remove Executor - Amount limit wrongly configured with %d, using default value %d", config.AmountLimit, DefaultAmountLimit)
		config.AmountLimit = DefaultAmountLimit
	}
	return &Executor{
		roomManager,
		roomStorage,
		operationManager,
		schedulerManager,
		config,
	}
}

// Execute execute operation RemoveRoom
func (e *Executor) Execute(ctx context.Context, op *operation.Operation, definition operations.Definition) error {
	logger := zap.L().With(
		zap.String(logs.LogFieldSchedulerName, op.SchedulerName),
		zap.String(logs.LogFieldOperationDefinition, definition.Name()),
		zap.String(logs.LogFieldOperationPhase, "Execute"),
		zap.String(logs.LogFieldOperationID, op.ID),
	)

	removeDefinition := definition.(*Definition)

	if len(removeDefinition.RoomsIDs) > 0 {
		logger.Debug("start removing rooms", zap.Strings("RoomIDs", removeDefinition.RoomsIDs))
		err := e.removeRoomsByIDs(ctx, op.SchedulerName, removeDefinition.RoomsIDs, op, removeDefinition.Reason)
		if err != nil {
			reportDeletionFailedTotal(op.SchedulerName, op.ID)
			logger.Warn("error removing rooms", zap.Error(err))

			return fmt.Errorf("error removing rooms by ids: %w", err)
		}
		e.operationManager.AppendOperationEventToExecutionHistory(ctx, op, fmt.Sprintf("removed rooms: %v", removeDefinition.RoomsIDs))
	}

	if removeDefinition.Amount > e.config.AmountLimit {
		logger.Info("operation called with amount greater than limit, capping it", zap.Int("calledAmount", removeDefinition.Amount), zap.Int("limit", e.config.AmountLimit))
		removeDefinition.Amount = e.config.AmountLimit
	}

	if removeDefinition.Amount > 0 {
		logger.Debug("start removing rooms", zap.Int("amount", removeDefinition.Amount))
		removedCount, err := e.removeRoomsByAmount(ctx, logger, op, removeDefinition)
		if err != nil {
			reportDeletionFailedTotal(op.SchedulerName, op.ID)
			logger.Warn("error removing rooms", zap.Error(err))

			return fmt.Errorf("error removing rooms by amount: %w", err)
		}
		e.operationManager.AppendOperationEventToExecutionHistory(ctx, op, fmt.Sprintf("removed %d rooms", removedCount))
	}

	logger.Debug("finished deleting rooms")
	return nil
}

func (e *Executor) removeRoomsByIDs(ctx context.Context, schedulerName string, roomsIDs []string, op *operation.Operation, reason string) error {
	rooms := make([]*game_room.GameRoom, 0, len(roomsIDs))
	for _, roomID := range roomsIDs {
		gameRoom := &game_room.GameRoom{ID: roomID, SchedulerID: schedulerName}
		rooms = append(rooms, gameRoom)
	}

	err := e.deleteRooms(ctx, rooms, op, reason)
	if err != nil {
		return err
	}

	return nil
}

func (e *Executor) removeRoomsByAmount(ctx context.Context, logger *zap.Logger, op *operation.Operation, def *Definition) (int, error) {
	rooms, err := e.selectRoomsToRemove(ctx, op.SchedulerName, def)
	if err != nil {
		return 0, err
	}

	logger.Debug("removing rooms by amount sorting by version",
		zap.Array("rooms:", zapcore.ArrayMarshalerFunc(func(enc zapcore.ArrayEncoder) error {
			for _, room := range rooms {
				enc.AppendString(fmt.Sprintf("%s-%s-%s", room.ID, room.Version, room.Status.String()))
			}
			return nil
		})),
	)

	if err := e.deleteRooms(ctx, rooms, op, def.Reason); err != nil {
		return 0, err
	}

	return len(rooms), nil
}

func (e *Executor) selectRoomsToRemove(ctx context.Context, schedulerName string, def *Definition) ([]*game_room.GameRoom, error) {
	if def.Reason == RollingUpdateReplace && def.TargetVersion != "" {
		return e.roomManager.ListRoomsForRollingUpdate(ctx, schedulerName, def.TargetVersion, def.Amount, def.MinimumAvailableRooms)
	}

	scheduler, err := e.schedulerManager.GetActiveScheduler(ctx, schedulerName)
	if err != nil {
		return nil, err
	}
	if def.Reason == RollingUpdateReplace && scheduler.DrainActiveRooms {
		// The next reconciliation will plan a replacement using the new policy.
		return nil, nil
	}
	return e.roomManager.ListRoomsWithDeletionPriority(ctx, scheduler, def.Amount)
}

func (e *Executor) deleteRooms(ctx context.Context, rooms []*game_room.GameRoom, op *operation.Operation, reason string) error {
	errs, ctx := errgroup.WithContext(ctx)

	for i := range rooms {
		room := rooms[i]
		errs.Go(func() error {
			err := e.roomManager.DeleteRoom(ctx, room, reason)
			if err != nil {
				msg := fmt.Sprintf("error removing room \"%v\". Reason => %v", room.ID, err.Error())
				e.operationManager.AppendOperationEventToExecutionHistory(ctx, op, msg)
			}
			if errors.Is(err, porterrors.ErrNotFound) {
				return nil
			}
			return err
		})
	}

	if err := errs.Wait(); err != nil {
		return err
	}

	return nil
}

// Rollback applies the correct rollback to RemoveRoom
func (e *Executor) Rollback(_ context.Context, _ *operation.Operation, _ operations.Definition, _ error) error {
	return nil
}

// Name returns the operation name
func (e *Executor) Name() string {
	return OperationName
}
