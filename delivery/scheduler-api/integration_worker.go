package schedulerapi

import (
	"context"
	"errors"
	"fmt"
	"log"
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

	log.Printf("scheduler-api worker: detected %v pending task", pendingTaskCount)
}

// Start the worker)
func (w *worker) start(ctx context.Context, client *statemachine.Client) error {
	w.id = client.ID()

	log.Printf("scheduler-api worker: starting executor queue worker id=%v", w.id)
	w.queue.start(ctx, client) // todo: refactormaxxing

	log.Println("scheduler-api worker: subscribing to state-machine event")
	subscriber, err := client.Subscribe(ctx)
	if err != nil {
		return fmt.Errorf("failed to subscribe to scheduler's raft event err=%w", err)
	}
	subscriber.Start()

	t0 := time.Now()

	log.Println("scheduler-api worker: load pending task")
	w.loadPendingTask(ctx, t0, true)

	poll := time.NewTicker(5 * time.Second)

	log.Println("scheduler-api worker: starting the worker main goroutine")
	go func() {
		defer log.Println("scheduler-api worker: stopped the worker main goroutine")
		defer poll.Stop()

		for {
			select {
			case err := <-ctx.Done():
				log.Printf("scheduler-api worker: context finished err=%v", err)
			case t := <-poll.C:
				if ctx.Err() != nil {
					log.Printf("scheduler-api worker: context finished err=%v", err)
					return
				}

				log.Printf("scheduler-api worker: [debug] pending task poll")
				w.loadPendingTask(ctx, t, false)
			case msg := <-subscriber.Listen():
				if ctx.Err() != nil {
					log.Printf("scheduler-api worker: context finished err=%v", err)
					return
				}

				switch evt := msg.(type) {
				case statemachine.EventTaskExecutionUpdated:
					log.Printf("scheduler-api worker: received task execution update event from the state machine")

					cancelled := w.checkCancellation(ctx, evt)
					if cancelled {
						log.Printf("scheduler-api worker: task=%v of queue=%v cancelled", evt.Id, evt.QueueID)
						continue
					}

					// TODO: refactor (or mabye with function called check interrupt)
					// ignore: live update with status interrupted ()
					if evt.Status == entity.ExecutionStatusInterrupted {
						continue
					}

					w.loadTaskExec(ctx, evt)
				}
			}
		}
	}()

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
	// if it's not pending
	if taskExec.Status != entity.ExecutionStatusPending && taskExec.Status != entity.ExecutionStatusInterrupted {
		return
	}

	// if it's not assigned
	if taskExec.AssignmentState == nil {
		return
	}

	// if it's not our task
	if taskExec.AssignmentState.AssignedTo != w.id {
		return
	}

	if taskExec.ScheduledRunAt.After(time.Now().Add(materializeExecutionPeriod)) {
		log.Printf("scheduler-api worker: the task=%v (queue=%v) is past 3 hours from now (%v), I'll schedule it later.", taskExec.Id, taskExec.QueueID, taskExec.ScheduledRunAt)
		return
	}

	var isLoadedAlready bool
	func() {
		defer w.scheduledLock.Unlock()
		w.scheduledLock.Lock()
		_, isLoadedAlready = w.scheduled[queueTaskPair{taskExec.QueueID, taskExec.Id}]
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
		log.Printf("scheduler-api worker: queue=%v not found. Ignoring task=%v ", taskExec.QueueID, taskExec.Id)
		return
	}

	select {
	case <-w.drain:
		// draining the worker of any new task
		log.Printf("scheduler-api worker: worker is draining, will not load any new task")
		return
	default:
	}

	ctx, cancel := context.WithCancelCause(ctx)
	taskExecRuntime := &TaskExecutionRuntime{
		TaskExecution: taskExec, ctx: ctx, cancel: cancel,
	}

	// reference for future
	func() {
		defer w.scheduledLock.Unlock()
		w.scheduledLock.Lock()
		w.scheduled[queueTaskPair{taskExec.QueueID, taskExec.Id}] = taskExecRuntime
	}()

	tq := timeQueue{taskExec.ScheduledRunAt, taskExec.QueueID}
	var newTimeBucket bool

	switch taskExec.ExecutionMode {
	case entity.TaskExecutionModeImmediate:
		// TODO: maybe there is another better approach to queue immediate tasks
		go func() {
			select {
			case q <- taskExecRuntime:
			default:
				log.Printf("scheduler-api worker: queue starting to get full~")
			}
		}()
	case entity.TaskExecutionModeRecurring, entity.TaskExecutionModeScheduled:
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

		// log.Printf("worker: got task execution assignment updated event (%v)", mode)

		if newTimeBucket {
			executeAt := time.Until(tq.taskScheduledRunAt)

			// TODO: fine tune
			// still execute if it's within asignment grace period
			if executeAt < 0 && executeAt.Abs() < gracePeriod {
				// immediately executed
				executeAt = 0
			}

			time.AfterFunc(executeAt, func() {
				var taskExecs []*TaskExecutionRuntime
				func() {
					defer w.timeBucketLock.Unlock()
					w.timeBucketLock.Lock()
					taskExecs = w.timeBucket[tq]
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
	log.Println("scheduler-api worker: drain")
	close(w.drain)

	// signal all of the loaded task that we're closing
	log.Println("scheduler-api worker: cancelling all the tasks")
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

	w.queue.close(ctx)

	log.Println("scheduler-api worker: closed properly")

	return nil
}

type timeQueue struct {
	taskScheduledRunAt time.Time
	queueID            string
}
