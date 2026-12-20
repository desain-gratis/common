package schedulerapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"sync"
	"time"

	mycontent_base "github.com/desain-gratis/common/delivery/mycontent-api/mycontent/base"
	"github.com/desain-gratis/common/delivery/scheduler-api/statemachine"
	entity "github.com/desain-gratis/common/types/entity/scheduler"
)

var (
	// top-down error user cancel a task (via raft)
	ErrTaskExecutionCancelled  = errors.New("task execution cancelled")
	ErrTaskExecutionReAssigned = errors.New("task execution reassigned")

	// scheduler API's Shutdown() method is called (eg. server receive sigint)
	ErrWorkerInterrupted = errors.New("worker interrupted")

	// to signal the state-machine that this failure is retryable
	ErrRetryable = errors.New("retryable")
)

const (
	// gracePeriod in case of a worker shutdown, leader will allow brief amount of time for the worker to start executing
	gracePeriod = 5 * time.Minute

	// materializeExecutionPeriod create actual entry in the TaskExecution database (from cron)
	materializeExecutionPeriod = 3 * time.Hour
)

type worker struct {
	id uint64

	namespace string

	workerStoreRO         *mycontent_base.Handler[*entity.Worker]
	taskDefinitionStoreRO *mycontent_base.Handler[*entity.RecurringTask]
	teStorageV2           statemachine.TaskExecutionUsecase
	// task IDs
	scheduled     map[queueTaskPair]*TaskExecutionRuntime
	scheduledLock *sync.Mutex

	queue *queueManager
	// client StateMachineClient

	timeBucket     map[timeQueue][]*TaskExecutionRuntime
	timeBucketLock *sync.Mutex

	log *slog.Logger

	// stop loading any new task
	drain chan struct{}
}
type queueTaskPair struct {
	queueID string
	TaskID  string
}

// or background process I guess
// strictly read-only from the raft events from assignmentUpdated channel.
// started before raft is ran.
func newWorker(
	namespace string,
	workerStoreRO *mycontent_base.Handler[*entity.Worker],
	taskDefinitionStoreRO *mycontent_base.Handler[*entity.RecurringTask],
	teStorageV2 statemachine.TaskExecutionUsecase,
	log *slog.Logger,
) *worker {
	return &worker{
		namespace:             namespace,
		workerStoreRO:         workerStoreRO,
		taskDefinitionStoreRO: taskDefinitionStoreRO,
		teStorageV2:           teStorageV2,
		scheduled:             make(map[queueTaskPair]*TaskExecutionRuntime),
		scheduledLock:         &sync.Mutex{},
		timeBucket:            make(map[timeQueue][]*TaskExecutionRuntime),
		timeBucketLock:        &sync.Mutex{},
		queue:                 nil,
		id:                    0,
		log:                   log,
		drain:                 make(chan struct{}),
	}
}

func (w *worker) loadPendingTask(ctx context.Context, t0 time.Time, init bool) {
	before := t0.Add(materializeExecutionPeriod)
	assigned := entity.AssignmentStatusAssigned

	statusFilter := []entity.ExecutionStatus{entity.ExecutionStatusPending, entity.ExecutionStatusInterrupted}

	// only at init, include task in progress and interrupted to continue
	if init {
		statusFilter = append(statusFilter, entity.ExecutionStatusInProgress)
	}

	filter := statemachine.TaskExecutionFilter{
		Before:           &before,
		ExecutionStatus:  statusFilter,
		AssignmentStatus: &assigned,
		AssignedNode:     []uint64{w.id},
	}

	var pendingTaskCount int

	taskCh, errCh := w.teStorageV2.GetAllWithFilter(ctx, filter, w.namespace)
	for taskCh != nil || errCh != nil {
		select {
		case task, ok := <-taskCh:
			if !ok {
				taskCh = nil
				continue
			}

			// at init, change previously in progress task for this node to pending/interrupted ()
			if init && task.Status == entity.ExecutionStatusInProgress {
				task.Status = entity.ExecutionStatusInterrupted
			}

			pendingTaskCount++

			_log := logger(ctx).With("task_id", task.Id).
				With("queue", task.QueueID).
				With("ns", task.Ns).
				With("status", task.Status).
				With("event", "task-execution-from-db")
			ctx := withLog(ctx, _log)

			// Process task.
			w.loadTaskExec(ctx, task)

		case err, ok := <-errCh:
			if !ok {
				errCh = nil
				continue
			}

			if err != nil {
				log.Println("GetAll error:", err)
			}
		}
	}
}

// Start the worker)
func (w *worker) start(ctx context.Context, client *statemachine.Client) error {
	w.id = client.ID()

	_log := w.log

	ctx = withLog(ctx, _log)

	logger(ctx).Info("worker: starting executor queue")

	w.queue.start(ctx, client) // todo: refactormaxxing

	logger(ctx).Info("worker: subscribing to state-machine event")

	subscriber, err := client.Subscribe(ctx)
	if err != nil {
		return fmt.Errorf("failed to subscribe to scheduler's raft event err=%w", err)
	}

	t0 := time.Now()

	logger(ctx).Info("worker: initial load pending task")
	w.loadPendingTask(ctx, t0, true)

	poll := time.NewTicker(5 * time.Second)

	// TODO: better API design later
	go func() {
		<-ctx.Done()

		err := ctx.Err()
		logger(ctx).Info("worker: context finished", slog.Any("err", err))

		err = subscriber.Close()
		if err != nil {
			logger(ctx).Error("worker: error closing subscriber", slog.Any("err", err))
		}
	}()

	logger(ctx).Info("worker: starting the worker main goroutine")
	go func() {
		defer logger(ctx).Info("worker: stopped the worker main goroutine")

		defer poll.Stop()

		for {
			select {
			case <-subscriber.Done():
				return

			case t := <-poll.C:
				if ctx.Err() != nil {
					logger(ctx).Error("worker: context finished (poll)", slog.Any("err", err))
					return
				}

				w.loadPendingTask(ctx, t, false)
			case msg := <-subscriber.Listen():
				if ctx.Err() != nil {
					logger(ctx).Error("worker: context finished (listen)", slog.Any("err", err))
					return
				}

				switch evt := msg.(type) {
				case statemachine.EventTaskExecutionCancelled:

					// if it's not assigned
					if evt.AssignmentState == nil {
						continue
					}

					// if it's not our task
					if evt.AssignmentState.AssignedTo != w.id {
						continue
					}

					_log := logger(ctx).With("task_id", evt.Id).
						With("queue", evt.QueueID).
						With("ns", evt.Ns).
						With("status", evt.Status).
						With("event", "task-execution-cancelled")

					if evt.RecurringTaskID != nil {
						_log = _log.With("recurring_task_id", *evt.RecurringTaskID)
					}

					if evt.ParentId != nil {
						_log = _log.With("parent_task_id", *evt.ParentId)
					}

					ctx := withLog(ctx, _log)

					logger(ctx).Info("worker: received task execution cancelled event")

					cancelled := w.checkCancellation(ctx, evt)
					if cancelled {
						logger(ctx).Error("worker: task execution cancelled")
						continue
					}

				case statemachine.EventTaskExecutionUpdated:

					// if it's not assigned
					if evt.AssignmentState == nil {
						continue
					}

					// if it's not our task
					if evt.AssignmentState.AssignedTo != w.id {
						continue
					}

					// only log what is assigned to this worker
					// we can just query the state machine if we want to look it all

					_log := logger(ctx).With("task_id", evt.Id).
						With("queue", evt.QueueID).
						With("ns", evt.Ns).
						With("status", evt.Status).
						With("event", "task-execution-updated")

					if evt.RecurringTaskID != nil {
						_log = _log.With("recurring_task_id", *evt.RecurringTaskID)
					}

					if evt.ParentId != nil {
						_log = _log.With("parent_task_id", *evt.ParentId)
					}

					ctx := withLog(ctx, _log)

					logger(ctx).Info("worker: received task execution update event")

					// TODO: refactor (or mabye with function called check interrupt)
					// ignore: live update with status interrupted ()
					if evt.Status == entity.ExecutionStatusInterrupted {
						logger(ctx).Debug("excluding interrupted task")
						continue
					}

					// if it's not pending
					if evt.Status != entity.ExecutionStatusPending && evt.Status != entity.ExecutionStatusInterrupted {
						continue
					}

					if evt.ScheduledRunAt.After(time.Now().Add(materializeExecutionPeriod)) {
						logger(ctx).Debug(
							"the task is past 3 hours from now, schedule it later.",
						)
						continue
					}

					w.loadTaskExec(ctx, evt)
				}
			}
		}
	}()

	// TODO: clean-up finished task goroutine

	return nil
}

// TODO: private and public
type TaskExecutionRuntime struct {
	*entity.TaskExecution
	ctx    context.Context
	cancel context.CancelCauseFunc
}

func (t *TaskExecutionRuntime) Cancel(err error) {
	if t == nil {
		return
	}
	t.cancel(err)
}

func (w *worker) cleanUp(taskExec *TaskExecutionRuntime) {
	taskExec.Cancel(fmt.Errorf("%w", ErrTaskExecutionCancelled))

	if taskExec == nil {
		return
	}

	if taskExec.TaskExecution == nil {
		return
	}

	func() {
		defer w.scheduledLock.Unlock()
		w.scheduledLock.Lock()
		delete(w.scheduled, queueTaskPair{taskExec.QueueID, taskExec.Id})
	}()

	func() {
		defer w.timeBucketLock.Unlock()
		w.timeBucketLock.Lock()

		tq := timeQueue{taskScheduledRunAt: taskExec.ScheduledRunAt, queueID: taskExec.QueueID}
		tasks := w.timeBucket[tq]
		for idx, tr := range tasks {
			if tr.QueueID == taskExec.QueueID && tr.Id == taskExec.Id {
				tasks = append(tasks[:idx], tasks[idx+1:]...)
				w.timeBucket[tq] = tasks
				break
			}
		}

		if len(tasks) == 0 {
			delete(w.timeBucket, tq)
		}
	}()

	// maybe cancel the timer as well
}

// for loaded task (in memory), we should check whether it's still relevant or not
func (w *worker) checkCancellation(_ context.Context, taskExec *entity.TaskExecution) bool {
	taskCoord := queueTaskPair{taskExec.QueueID, taskExec.Id}
	prev, ok := w.scheduled[taskCoord]
	if !ok {
		// no need to listen update, since it's already gone
		return false
	}

	// task has been re-queued
	if taskExec.AssignmentState == nil {
		prev.Cancel(ErrTaskExecutionReAssigned)
		return true
	}

	// task no longer ours :(
	if taskExec.AssignmentState.AssignedTo != w.id {
		prev.Cancel(ErrTaskExecutionReAssigned)
		return true
	}

	// user cancels the task
	// only cancel if the task is still pending or in progress
	if taskExec.Status == entity.ExecutionStatusCancelled {
		switch prev.Status {
		case entity.ExecutionStatusInProgress, entity.ExecutionStatusPending:
			if taskExec.CancelReason != nil {
				prev.Cancel(fmt.Errorf("%w: %v", ErrTaskExecutionCancelled, *taskExec.CancelReason))
			} else {
				prev.Cancel(ErrTaskExecutionCancelled)
			}
			return true
		}
	}

	return false
}

// loadTaskExec "materialize" task execution into an in-memory data structure, ready to be executed
// it also initialize context used for the execution
func (w *worker) loadTaskExec(ctx context.Context, taskExec *entity.TaskExecution) {
	var isLoadedAlready bool
	func() {
		defer w.scheduledLock.Unlock()
		w.scheduledLock.Lock()
		prev, ok := w.scheduled[queueTaskPair{taskExec.QueueID, taskExec.Id}]
		if !ok {
			return
		}
		if prev.ctx.Err() != nil {
			// already finished; not considered to be done
			// allow for retry
			return
		}

		isLoadedAlready = true
	}()
	if isLoadedAlready {
		// we already hold the task in memory
		return
	}

	// if the queue no longer found
	var q chan *TaskExecutionRuntime
	var queueFound bool

	func() {
		if w.queue == nil {
			return
		}

		w.queue.queueByIDLock.Lock()
		defer w.queue.queueByIDLock.Unlock()
		qs, ok := w.queue.queueByID[taskExec.QueueID]
		if !ok {
			return
		}

		q = qs.queue
		queueFound = ok
	}()
	if !queueFound {
		// todo: queue validation should happens at creation
		// and additional handling..
		logger(ctx).Error("worker: queue not found, ignoring task")
		return
	}

	select {
	case <-w.drain:
		// draining the worker of any new task
		logger(ctx).Error("worker: worker is closing, ignoring task")
		return
	default:
	}

	tq := timeQueue{taskExec.ScheduledRunAt, taskExec.QueueID}
	var newTimeBucket bool

	ctx, cancel := context.WithCancelCause(ctx)
	taskExecRuntime := &TaskExecutionRuntime{
		TaskExecution: taskExec, ctx: ctx, cancel: cancel,
	}

	switch taskExec.ExecutionMode {
	case entity.TaskExecutionModeImmediate:
		go w.executeImmediately(ctx, q, taskExecRuntime)

	case entity.TaskExecutionModeScheduled, entity.TaskExecutionModeRecurring:
		executeAt := time.Until(tq.taskScheduledRunAt)

		// TODO: fine tune (eg maybe grace period etc.)
		if executeAt <= 0 {
			// todo evaluate using go routine.. (maybe we can ommit)
			go w.executeImmediately(ctx, q, taskExecRuntime)
			break
		}

		// initialize
		func() {
			defer w.timeBucketLock.Unlock()
			w.timeBucketLock.Lock()

			if _, ok := w.timeBucket[tq]; !ok {
				w.timeBucket[tq] = make([]*TaskExecutionRuntime, 0)
				newTimeBucket = true
			}

			w.timeBucket[tq] = append(w.timeBucket[tq], taskExecRuntime)
		}()

		// for reference
		func() {
			defer w.scheduledLock.Unlock()
			w.scheduledLock.Lock()
			w.scheduled[queueTaskPair{taskExec.QueueID, taskExec.Id}] = taskExecRuntime
		}()

		logger(ctx).Info(
			fmt.Sprintf(
				"worker: queued scheduled task execution at %v",
				taskExec.ScheduledRunAt.In(taskExec.UserTime.Location()),
			),
		)

		// TODO: handle expired time bucket & various edge cases. important

		if newTimeBucket {
			time.AfterFunc(executeAt, func() {
				var taskExecs []*TaskExecutionRuntime
				func() {
					defer w.timeBucketLock.Unlock()
					w.timeBucketLock.Lock()
					taskExecs = w.timeBucket[tq]
					delete(w.timeBucket, tq)
					// todo: unit test maxxing
				}()

				select {
				case <-w.drain:
					// draining the worker of any new task
					return
				default:
				}

				for _, taskExecRuntime := range taskExecs {
					q <- taskExecRuntime
				}

				// todo: delete the bucket
			})
		}
	}
}

// TODO: refactor maxxing
func (w *worker) close(ctx context.Context) error {
	// signal to stop loading / taking new task to execute in worker
	// the source raft may still be active
	log.Println("worker: drain")
	close(w.drain)

	// signal all of the loaded task that we're closing
	log.Println("worker: cancelling all the tasks")
	func() {
		w.scheduledLock.Lock()
		defer w.scheduledLock.Unlock()

		for _, w := range w.scheduled {
			w.cancel(fmt.Errorf("task execution interrupted (%w)", ErrWorkerInterrupted))
		}

		// todo: delete
	}()

	// now, we wait for executor completion
	// each executor should respect the cancelation signal and handle accordingly
	// source raft may still be active, so we can do some clean up like report shutdown, etc. (for later)

	log.Println("worker: closing the queue")
	w.queue.close(ctx)

	log.Println("worker: closed properly")

	return nil
}

func (w *worker) executeImmediately(ctx context.Context, q chan *TaskExecutionRuntime, taskExecRuntime *TaskExecutionRuntime) {
	select {
	case q <- taskExecRuntime:
		logger(ctx).Info("worker: queued for immediate execution")

		func() {
			defer w.scheduledLock.Unlock()
			w.scheduledLock.Lock()
			w.scheduled[queueTaskPair{taskExecRuntime.QueueID, taskExecRuntime.Id}] = taskExecRuntime
		}()

		logger(ctx).Info(
			fmt.Sprintf(
				"worker: immediate task execution at %v",
				taskExecRuntime.ScheduledRunAt.In(taskExecRuntime.UserTime.Location()),
			),
		)
	default:
		// logger(ctx).Warn("worker: failed to queue for immediate execution (scheduled missed/interrupted task)")
	}
}

type timeQueue struct {
	taskScheduledRunAt time.Time
	queueID            string
}

// todo: move to util
type logKey string

const lk logKey = "log"

func withLog(ctx context.Context, log *slog.Logger) context.Context {
	return context.WithValue(ctx, lk, log)
}

func logger(ctx context.Context) *slog.Logger {
	return ctx.Value(lk).(*slog.Logger)
}
