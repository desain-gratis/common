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
	// top-down error
	ErrTaskExecutionCancelled  = errors.New("task execution cancelled")
	ErrTaskExecutionReAssigned = errors.New("task execution reassigned")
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

func (w *worker) loadPendingTask(ctx context.Context, t0 time.Time) {
	// TODO: refactor
	// only load task that will be executed in the next 3 hour
	before := t0.Add(materializeExecutionPeriod)
	assigned := entity.AssignmentStatusAssigned

	filter := statemachine.TaskExecutionFilter{
		Before:           &before,
		ExecutionStatus:  []entity.ExecutionStatus{entity.ExecutionStatusPending, entity.ExecutionStatusInProgress},
		AssignmentStatus: &assigned,
		AssignedNode:     []uint64{w.id},
	}

	taskCh, errCh := w.teStorageV2.GetAllWithFilter(ctx, filter, w.namespace)
	for taskCh != nil || errCh != nil {
		select {
		case task, ok := <-taskCh:
			if !ok {
				taskCh = nil
				continue
			}

			// Process task.
			w.loadTaskExec(ctx, task, "backfill")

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
func (w *worker) Start(ctx context.Context, client *statemachine.Client) error {
	w.id = client.ID()
	subscriber, err := client.Subscribe(ctx)
	if err != nil {
		return err
	}

	subscriber.Start()

	w.queue.Start(ctx, client) // todo: refactormaxxing
	w.loadPendingTask(ctx, time.Now())

	poll := time.NewTicker(30 * time.Second)
	go func() {
		defer poll.Stop()

		for {
			select {
			case <-ctx.Done():
			case t := <-poll.C:
				w.loadPendingTask(ctx, t)

			case msg := <-subscriber.Listen():
				switch evt := msg.(type) {
				case statemachine.EventTaskExecutionUpdated:
					w.checkCancellation(ctx, evt)
					w.loadTaskExec(ctx, evt, "live")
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
func (w *worker) checkCancellation(_ context.Context, taskExec *entity.TaskExecution) {
	taskCoord := queueTaskPair{taskExec.QueueID, taskExec.Id}
	prev, ok := w.scheduled[taskCoord]
	if !ok {
		// no need to listen update, since it's already gone
		return
	}

	// task has been re-queued
	if taskExec.AssignmentState == nil {
		prev.Cancel(ErrTaskExecutionReAssigned)
		return
	}

	// task no longer ours :(
	if taskExec.AssignmentState.AssignedTo != w.id {
		prev.Cancel(ErrTaskExecutionReAssigned)
		return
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
		}
		return
	}
}

// loadTaskExec "materialize" task execution into an in-memory data structure, ready to be executed
// it also initialize context used for the execution
func (w *worker) loadTaskExec(ctx context.Context, taskExec *entity.TaskExecution, _ string) {
	log.Printf("1: %v", taskExec.QueueID)
	// if it's not pending
	if taskExec.Status != entity.ExecutionStatusPending {
		return
	}

	log.Printf("2: %v", taskExec.QueueID)

	// if it's not assigned
	if taskExec.AssignmentState == nil {
		return
	}
	log.Printf("3: %v", taskExec.QueueID)

	// if it's not our task
	if taskExec.AssignmentState.AssignedTo != w.id {
		return
	}

	log.Printf("4: %v", taskExec.QueueID)

	if taskExec.ScheduledRunAt.After(time.Now().Add(materializeExecutionPeriod)) {
		// to soon to load
		// use the polling mechanism later
		log.Printf("the task %v is past 3 hours from now (%v), I'll schedule it later.", taskExec.Id, taskExec.ScheduledRunAt)
		return
	}

	log.Printf("5: %v", taskExec.QueueID)

	// if the queue no longer found
	var q chan *TaskExecutionRuntime
	var queueFound bool

	func() {
		if w.queue == nil {
			log.Println("QUEUE NYA NENGENDI")
			return
		}

		w.queue.queueByIDLock.Lock()
		defer w.queue.queueByIDLock.Unlock()
		qs, ok := w.queue.queueByID[taskExec.QueueID]
		if !ok {
			log.Printf("LOH GAQ NEMUE: %v | %v", taskExec.QueueID, w.queue.queueByID)
			return
		}

		q = qs.queue
		queueFound = ok
	}()
	if !queueFound {
		// todo: queue validation should happens at creation
		// and additional handling..
		log.Printf("kenapa bye bye ")
		return
	}
	log.Printf("6: %v", taskExec.QueueID)

	var isLoadedAlready bool
	func() {
		defer w.scheduledLock.Unlock()
		w.scheduledLock.Lock()
		_, isLoadedAlready = w.scheduled[queueTaskPair{taskExec.QueueID, taskExec.Id}]
	}()
	if isLoadedAlready {
		// we already hold the task in memory
		log.Printf("LOH ALREADY?: %v", taskExec.QueueID)
		return
	}

	log.Printf("WO%v", taskExec.QueueID)
	select {
	case <-w.drain:
		// draining the worker of any new task
		log.Printf("LOH DRAIN: %v", taskExec.QueueID)
		return
	default:
		log.Printf("HEHE BISAH: %v", taskExec.QueueID)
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
				log.Printf("worker: queue starting to get full~")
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
					log.Printf("LOH DRAIN 2: %v", taskExec.QueueID)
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

var ErrWorkerClosed = errors.New("worker closed")

// TODO: refactor maxxing
func (w *worker) Close(ctx context.Context) error {
	// signal to stop loading / taking new task to execute in worker
	// the source raft may still be active
	log.Println("drain")
	close(w.drain)

	// signal all of the loaded task that we're closing
	log.Println("cancelling all the tasks")
	func() {
		w.scheduledLock.Lock()
		defer w.scheduledLock.Unlock()

		for _, w := range w.scheduled {
			w.cancel(ErrWorkerClosed)
		}

		// todo: delete
	}()

	// now, we wait for executor completion
	// each executor should respect the cancelation signal and handle accordingly
	// source raft may still be active, so we can do some clean up like report shutdown, etc. (for later)

	log.Println("closing all daqueue")
	func() {
		w.queue.queueByIDLock.Lock()
		defer w.queue.queueByIDLock.Unlock()
		for _, i := range w.queue.queueByID {
			close(i.queue)
		}
	}()

	log.Println("wait finish daqueue")
	w.queue.wg.Wait()

	log.Println("worker: CLOSED PROPERLY")

	return nil
}

type timeQueue struct {
	taskScheduledRunAt time.Time
	queueID            string
}
