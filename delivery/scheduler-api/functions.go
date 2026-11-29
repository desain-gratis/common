package schedulerapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/desain-gratis/common/delivery/scheduler-api/statemachine"
	entity "github.com/desain-gratis/common/types/entity/scheduler"
)

// restricted view
type taskExecutionRuntimeView struct {
	base *TaskExecutionRuntime
}

// Return read-only copy
func (u *taskExecutionRuntimeView) TaskDefinition() *entity.TaskExecution {
	return u.base.TaskExecution.Copy()
}

// Cancel mean user cancelled the task
func (u *taskExecutionRuntimeView) Cancel(reason string) {
	if u.base.CancelReason == nil {
		u.base.ExecutionState = &entity.ExecutionState{}
	}
	u.base.Status = entity.ExecutionStatusCancelled
	u.base.CancelReason = &reason
	u.base.cancel(fmt.Errorf("%w: %v", ErrTaskExecutionCancelled, reason)) // todo: proper context handling
}

// can do other allowed mutation as well

const (
	teKey     = "task-execs"
	loggerKey = "log"
)

// TODO: maybe in their own module to be more user friendly
func GetTaskExecutionView(ctx context.Context) *taskExecutionRuntimeView {
	base := ctx.Value(teKey).(*TaskExecutionRuntime)
	return &taskExecutionRuntimeView{base}
}

func WithTaskExecution(ctx context.Context, rc *TaskExecutionRuntime) context.Context {
	return context.WithValue(ctx, teKey, rc)
}

func WithLogger(ctx context.Context, logger *slog.Logger) context.Context {
	return context.WithValue(ctx, loggerKey, logger)
}

func GetLogger(ctx context.Context) *slog.Logger {
	logger, _ := ctx.Value(loggerKey).(*slog.Logger)
	return logger
}

// Wrap any "stateless" function with state reporting to raft
func taskFunctionHarness(ctx context.Context, fn Executor, log *slog.Logger, client *statemachine.Client) func(taskExec *TaskExecutionRuntime) {
	return func(taskExec *TaskExecutionRuntime) {
		log := log.With(
			slog.String("task_id", taskExec.Id),
			slog.String("queue_id", taskExec.QueueID),
			slog.Uint64("executor_id", taskExec.AssignmentState.AssignedTo),
		)
		if taskExec.ParentId != nil {
			log = log.With(slog.String("task_parent_id", *taskExec.ParentId))
		}
		log.Info("worker: preparing task execution", slog.String("status", string(taskExec.Status)))

		fromStatus := taskExec.Status

		runAt := time.Now().In(taskExec.UserTime.Location())
		taskExec.Status = entity.ExecutionStatusInProgress
		taskExec.ExecutionState = &entity.ExecutionState{
			ActualRunAt: &runAt,
		}

		log.Info(fmt.Sprintf("worker: updating task execution, from %v to %v", fromStatus, entity.ExecutionStatusInProgress))

		// update before
		_, err := client.Propose(ctx, statemachine.UpdateTaskExecution(taskExec.TaskExecution))
		if err != nil {
			log.Error("worker: failed to update task execution", slog.String("err", err.Error()))
			return
		}
		log.Info("worker: finished updating task execution")

		// TODO: limit mutation (later..)

		log.Info("worker: task execution started")

		// task context
		tctx := taskExec.ctx
		tctx = WithTaskExecution(tctx, taskExec)
		tctx = WithLogger(tctx, log)
		out, err := fn(tctx, taskExec.Input)

		// in case of task exec cancellation, we allow function to gracefully close,
		// but will NOT report anything back to the state machine (because it's a top down process)
		if tctx.Err() != nil {
			cause := context.Cause(tctx)
			if errors.Is(cause, ErrTaskExecutionCancelled) {
				log.Info("worker: " + cause.Error())
				return
			}
		}

		if err != nil {
			taskExec.Status = entity.ExecutionStatusFailed

			// now we use err (instead of tctx.Err()), to allow to fit in user's fn graceful response
			if errors.Is(err, ErrWorkerInterrupted) {
				taskExec.Status = entity.ExecutionStatusInterrupted
				taskExec.ExecutionState.AllowRetry = true
			}

			if errors.Is(err, ErrRetryable) {
				taskExec.ExecutionState.AllowRetry = true
			}
		} else {
			taskExec.Status = entity.ExecutionStatusSucceed
		}

		tComplete := time.Now().In(taskExec.UserTime.Location())
		taskExec.ExecutionState.CompletedAt = &tComplete
		taskExec.ExecutionState.Output = out

		log.Info("worker: task execution finished")

		// best-effort
		// failure case should be handled in worker's task execution status polling
		// update after
		// TODO: maybe make outside the raft.
		log.Info(fmt.Sprintf("worker: updating task execution, from %v to %v", entity.ExecutionStatusInProgress, taskExec.Status))
		_, err = client.Propose(ctx, statemachine.UpdateTaskExecution(taskExec.TaskExecution))
		if err != nil {
			// failed to inform cluster back. Leader's timeout mechanism will kick in.
			log.Error("worker: failed to update task execution", slog.String("err", err.Error()))
			return
		}
		log.Info("worker: finished updating task execution")
	}
}
