package schedulerapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/url"
	"sync"
	"time"

	"github.com/desain-gratis/common/delivery/scheduler-api/statemachine"
	"github.com/desain-gratis/common/lib/notifier"
	entity "github.com/desain-gratis/common/types/entity/scheduler"
	"go.etcd.io/raft/v3"
)

var (
	ErrNoHealthyNode = errors.New("no healthy node")
)

type leader struct {
	*worker

	client     *statemachine.Client
	timersLock *sync.RWMutex
	timers     map[string]*time.Timer
	id         uint64
	term       uint64

	node   map[uint64]*entity.Node
	ticker *time.Ticker

	// config
	healthyDurationWithin time.Duration

	raftNode     raft.Node
	subscription notifier.Subscription

	workers map[uint64]*workerStatus

	// preferredWorker to assign task to, taken from list of healthy worker
	preferredWorker uint64
}

type workerStatus struct {
	uid        uint64
	notHealthy bool
	lastSeen   time.Time

	data *entity.Worker
}

// utility to retrieve task from task-ish alias
func getTask(taskish any) *entity.RecurringTask {
	switch task := taskish.(type) {
	case statemachine.EventRecurringTaskCreated:
		return (*entity.RecurringTask)(task)
	case statemachine.EventRecurringTaskUpdated:
		return (*entity.RecurringTask)(task)
	case statemachine.EventRecurringTaskGenerated:
		return (*entity.RecurringTask)(task)
	}

	return nil
}

// Main loop for leader
func (ls *leader) Handler(ctx context.Context, term, leaderID uint64, t time.Time) {
	logger(ctx).Info("leader: initial check")
	if ctx.Err() != nil {
		return
	}

	// TODO: make it more elegant (state machine style, wait for worker events until ready)
	for range 10 {
		if ctx.Err() != nil {
			return
		}
		err := ls.healthCheck(ctx, t)
		if err != nil {
			if errors.Is(err, ErrNoHealthyNode) {
				logger(ctx).Warn("leader: no healthy node, retrying")
				time.Sleep(1 * time.Second)
				continue
			}
			logger(ctx).Error("leader: failed to do initial periodic check", slog.Any("err", err))
			return
		}
		break
	}
	if ctx.Err() != nil {
		return
	}

	logger(ctx).Info("leader: loading recurring task definition")
	allRecurringTasks, err := ls.taskDefinitionStoreRO.Get(ctx, ls.namespace, nil, "") // TODO: namespace handling
	if err != nil {
		logger(ctx).Error("leader: failed to load initial task definition")
		return
	}

	logger(ctx).Info("leader: schedule re-generate task executions")
	for _, task := range allRecurringTasks {

		log := logger(ctx).
			With("recurring_task_id", task.Id).
			With("ns", task.Ns).
			With("queue", task.QueueID)
		ctx := withLog(ctx, log)

		nextGenerate := t // immediate for new task
		if task.State != nil {
			nextGenerate = task.State.LastGenerateEnd
		}

		time.AfterFunc(time.Until(nextGenerate)/2, func() {
			logger(ctx).Info("leader: triggering task executions re-generate")
			err := ls.triggerGenerate(ctx, task, t)
			if err != nil {
				logger(ctx).Error("leader: err task execution re-generate", slog.Any("err", err))
				return
			}
		})
	}

	logger(ctx).Info("leader: starting the main leader loop")
	for {
		select {
		case <-ctx.Done():
			// no longer the leader (triggered from raft state machine)
			logger(ctx).Info("leader: resigning from leader", slog.Any("err", ctx.Err()))
			return // defer closes the subscription (outside of Handler, todo: refactor to make it easy to read)

		case t := <-ls.ticker.C:
			logger(ctx).Info("leader: periodic poll")
			if ctx.Err() != nil {
				err := ctx.Err()
				logger(ctx).Error("leader: context finished (in ticker)", slog.Any("err", err))
				return
			}

			// check tasks that has empty assignment / unhealthy node
			err := ls.periodicCheck(ctx, t)
			if err != nil {
				logger(ctx).Error("leader: error during periodic check", slog.Any("err", err))
			}

		case msg := <-ls.subscription.Listen():
			if ctx.Err() != nil {
				logger(ctx).Info("leader: context finished (in event)")
				return
			}

			t := time.Now()

			switch evt := msg.(type) {
			case statemachine.EventRecurringTaskCreated:
				log := logger(ctx).
					With("recurring_task_id", evt.Id).
					With("ns", evt.Ns).
					With("queue", evt.QueueID).
					With("event", "recurring-task-created")
				ctx := withLog(ctx, log)

				logger(ctx).Info("leader: received recurring task created event")
				task := getTask(evt)
				if task == nil {
					// TODO: error inside the raft app, can check which causes empty event
					logger(ctx).Error("leader: nil task")
					continue
				}

				logger(ctx).Info("leader: a new recurring task has come, triggering generate")
				err = ls.triggerGenerate(ctx, task, t)
				if err != nil {
					logger(ctx).Error("leader: failed to trigger generate", slog.Any("err", err))
					continue
				}

			case statemachine.EventRecurringTaskGenerated:
				log := logger(ctx).
					With("recurring_task_id", evt.Id).
					With("ns", evt.Ns).
					With("queue", evt.QueueID).
					With("event", "recurring-task-generated")
				ctx := withLog(ctx, log)

				logger(ctx).Info("leader: received recurring task generated event")
				task := getTask(evt)
				if task == nil {
					// TODO: error inside the raft app, can check which causes empty event
					logger(ctx).Error("leader: nil task")
					continue
				}

				nextGenerate := t // immediate for new task
				if task.State != nil {
					start := task.State.LastGenerateStart
					end := task.State.LastGenerateEnd

					nextGenerate = start.Add(end.Sub(start) / 2)
				}

				logger(ctx).Info(fmt.Sprintf("leader: recurring task has been generated, scheduling next trigger at %v", nextGenerate))

				time.AfterFunc(time.Until(nextGenerate), func() {
					t := time.Now()
					logger(ctx).Info("leader: regenerating recurring task")

					err := ls.triggerGenerate(ctx, task, t)
					if err != nil {
						// todo: maybe handle retries based on error
						//investigate on how to handle time-out
						logger(ctx).Error("leader: err creating scheduled task execution instances", slog.Any("err", err))
					}
				})

			case statemachine.EventTaskExecutionCreated:
				log := logger(ctx).
					With("task_id", evt.Id).
					With("ns", evt.Ns).
					With("queue", evt.QueueID).
					With("event", "task-execution-created")
				ctx := withLog(ctx, log)

				logger(ctx).Info("leader: received task execution created, preparing to assign")
				taskExec := (*entity.TaskExecution)(evt)
				if ls.preferredWorker == 0 {
					// should be fatal, since it's should be assigned during the first periodicCheck()
					logger(ctx).Error("leader: no healthy worker during task assignment")
					continue
				}
				ls.assignPendingTask(ctx, ls.preferredWorker, taskExec, t)
			case statemachine.EventWorkerAvailable:
				log := logger(ctx).
					With("worker_id", evt.Id).
					With("ns", evt.Ns).
					With("host", evt.Host).
					With("event", "worker-available")
				ctx := withLog(ctx, log)

				logger(ctx).Info("leader: received worker available event")
				err := ls.periodicCheck(ctx, t)
				if err != nil {
					logger(ctx).Error("leader: error during periodic check (worker available)", slog.Any("err", err))
					continue
				}
			case statemachine.EventTaskExecutionUpdated:
				log := logger(ctx).
					With("task_id", evt.Id).
					With("ns", evt.Ns).
					With("queue", evt.QueueID).
					With("event", "task-execution-updated")
				ctx := withLog(ctx, log)

				ls.checkCompletion(ctx, evt, t)
			default:
				// logger(ctx).Info("leader: Unknown job evt")
			}
		}
	}
}

func (ls *leader) triggerGenerate(ctx context.Context, task *entity.RecurringTask, t time.Time) error {
	// to avoid deadlock in the main leader loop, we use propose async;
	// or if we want to retrieve value, Propose inside goroutine.
	err := ls.client.ProposeAsync(ctx, statemachine.GenerateRecurringTaskExecution{
		Task:       task,
		ServerTime: t.In(task.UserTime.Location()),
	})
	if err != nil {
		return err
	}

	return nil
}

// healthCheck, purely local without aligning anything with raft (since it maybe not yet ready)
func (ls *leader) healthCheck(ctx context.Context, t0 time.Time) error {
	healthyCount := 0

	// todo: use cache
	workers, err := ls.workerStoreRO.Get(ctx, ls.namespace, nil, "")
	if err != nil {
		return fmt.Errorf("failed to get worker data: %w", err)
	}

	workersMap := make(map[uint64]*entity.Worker)
	for _, w := range workers {
		workersMap[w.IdInt] = w
	}

	// only available in leader
	for nodeID, progress := range ls.raftNode.Status().Progress {
		// workersMap
		w, ok := workersMap[nodeID]
		if !ok {
			// not yet telling the raft of their availability
			// we consider not exist
			continue
		}

		if _, ok := ls.workers[nodeID]; !ok {
			ls.workers[nodeID] = &workerStatus{}
		}

		ls.workers[nodeID].uid = nodeID

		if progress.RecentActive {
			ls.workers[nodeID].notHealthy = false
			ls.workers[nodeID].lastSeen = t0
			healthyCount++
		} else {
			ls.workers[nodeID].notHealthy = true
		}

		ls.workers[nodeID].data = w
	}

	if healthyCount == 0 {
		return ErrNoHealthyNode
	}

	// assign preferred worker from healthy node
	// sticky: only change the preferred worker at initialization & if we detected that the (currrent) preffered worker is not healthy
	//
	// todo: task can have node/worker preferences in which they may execute in
	preffered, ok := ls.workers[ls.preferredWorker]
	if ls.preferredWorker == 0 || (ok && preffered.notHealthy) {
		for workerUID, aWorker := range ls.workers {
			if !aWorker.notHealthy {
				ls.preferredWorker = workerUID
				break
			}
		}
	}

	return nil
}

// check for unhealthy and if found, re-assign task execution, notify worker
func (ls *leader) periodicCheck(ctx context.Context, t0 time.Time) error {
	err := ls.healthCheck(ctx, t0)
	if err != nil {
		return err
	}

	err = ls.assignPendingTasks(ctx, ls.preferredWorker, t0)
	if err != nil {
		return err
	}

	err = ls.reassignTasksFromUnhealthyNode(ctx, ls.preferredWorker, t0)
	if err != nil {
		return err
	}

	// TODO: check for (missed) retry

	return nil
}

// Assign pending tasks to a worker.
// Move pending task to another worker if detected unhealthy.
func (ls *leader) assignPendingTasks(ctx context.Context, anyHealthyUID uint64, t0 time.Time) error {
	// This is totally separate with worker code; we can use different value
	// todo: replace the hardcoded value
	before := t0.Add(materializeExecutionPeriod)
	notAssigned := entity.AssignmentStatusPending
	filter := statemachine.TaskExecutionFilter{
		Before:           &before,
		ExecutionStatus:  []entity.ExecutionStatus{entity.ExecutionStatusPending},
		AssignmentStatus: &notAssigned,
	}

	taskCh, errCh := ls.teStorageV2.GetAllWithFilter(ctx, filter, ls.namespace)
	for taskCh != nil || errCh != nil {
		select {
		case task, ok := <-taskCh:
			if !ok {
				taskCh = nil
				continue
			}
			ls.assignPendingTask(ctx, anyHealthyUID, task, t0)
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

	return nil
}

func (ls *leader) reassignTasksFromUnhealthyNode(ctx context.Context, prefferedUID uint64, t0 time.Time) error {
	unhealthyUIDs := make([]uint64, 0)
	if len(unhealthyUIDs) == 0 {
		// no error
		return nil
	}

	// This is totally separate with worker code. we can use different value
	// todo: replace the hardcoded value
	before := t0.Add(materializeExecutionPeriod)
	assigned := entity.AssignmentStatusAssigned
	filter := statemachine.TaskExecutionFilter{
		Before:           &before,
		ExecutionStatus:  []entity.ExecutionStatus{entity.ExecutionStatusPending}, // Maybe check also the one in progress
		AssignmentStatus: &assigned,
		AssignedNode:     unhealthyUIDs,
	}

	taskCh, errCh := ls.teStorageV2.GetAllWithFilter(ctx, filter, ls.namespace)
	for taskCh != nil || errCh != nil {
		select {
		case task, ok := <-taskCh:
			if !ok {
				taskCh = nil
				continue
			}

			if task.AssignmentState == nil {
				// should not happen
				continue
			}

			assignee := ls.workers[task.AssignmentState.AssignedTo]
			if !assignee.notHealthy {
				// healthy, no need reassign
				continue
			}

			if task.ScheduledRunAt.Before(assignee.lastSeen.Add(gracePeriod)) {
				// grace period. we hope (optimistic) that the asignee worker will be back within 10 minute
				// and execute the said task
				continue
			}

			ls.assignPendingTask(ctx, prefferedUID, task, t0)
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

	return nil
}

// assignPendingTask
// it can be called immediately during live request, or polled
func (ls *leader) assignPendingTask(ctx context.Context, anyHealthyUID uint64, taskExec *entity.TaskExecution, t time.Time) {
	// safeguard
	// todo: maybe responsibility of the caller
	if taskExec.Status != entity.ExecutionStatusPending {
		return
	}

	// if it's not immediate, we can assign to worker later
	if taskExec.ExecutionMode != entity.TaskExecutionModeImmediate && taskExec.ScheduledRunAt.After(t.Add(3*time.Hour)) {
		return
	}

	// in case of re-assignment, it's possible taskExec already have previous assignment
	if taskExec.AssignmentState == nil {
		taskExec.AssignmentState = &entity.AssignmentState{}
	}

	w := ls.workers[anyHealthyUID].data
	if w == nil {
		// should not happened
		return
	}

	taskExec.AssignmentState.AssignedTo = anyHealthyUID
	taskExec.AssignmentState.AssignedBy = ls.client.ID()
	taskExec.AssignmentState.AssignmentTime = t.In(taskExec.UserTime.Location())
	taskExec.AssignmentState.AssignmentCount++
	taskExec.AssignmentStatus = entity.AssignmentStatusAssigned

	// embed worker data (todo: might remove since worker API is live)
	func() {
		lu, err := url.Parse(w.LogUrl)
		if err != nil {
			return
		}

		q := lu.Query()
		q.Set("queue_id", taskExec.QueueID)
		q.Set("task_id", taskExec.Id)
		lu.RawQuery = q.Encode()

		taskExec.LogURL = lu.String()
	}()

	// Again, propose async to avoid deadlock in the main leader loop
	// where we will wait state-machine broadcasted event,
	// which will be stuck because the subscriber (leader) here waits for them.
	err := ls.client.ProposeAsync(ctx, statemachine.UpdateTaskExecution(taskExec))
	if err != nil {
		// determien error, maybe panic or maybe just fail
		logger(ctx).Error("leader: failed to (re)assign work", slog.Any("err", err))
		return
	}
}

// checkCompletion we can put all completion logic check here
func (ls *leader) checkCompletion(ctx context.Context, task *entity.TaskExecution, t time.Time) {
	ls.checkAutomatedRetry(ctx, task, t)
	// maybe other checks at completion
}

// checkAutomatedRetry for root task
// automated retry is only for failed task with retriable error
func (ls *leader) checkAutomatedRetry(ctx context.Context, task *entity.TaskExecution, t time.Time) {
	if !task.IsCompleted() {
		// not yet completed
		return
	}

	if task.Status != entity.ExecutionStatusFailed {
		return
	}

	logger(ctx).Info("leader: failed task detected")
	// TODO: use shared state machine retry validation ere

	// integration side validation. todo: make shared with the state machine later
	completedAttempts := filterCompletedAttempts(task.Attempts)
	if len(completedAttempts) == 0 {
		return
	}

	retryCount := len(completedAttempts)
	lastAttempt := completedAttempts[len(completedAttempts)-1]
	if lastAttempt.Error != nil && !lastAttempt.ErrorIsRetryable {
		// error is not retryable
		return
	}

	if lastAttempt.CompletedAt == nil {
		return
	}

	completedAt := lastAttempt.CompletedAt

	if task.AutoRetryPolicy == nil {
		task.AutoRetryPolicy = &entity.DefaultAutoRetryPolicy
	}

	_, err := task.AutoRetryPolicy.NextRetry(retryCount, *completedAt)
	if err != nil {
		return
	}

	// todo: a bit hacky
	// now there is "RequestTime field", prefer to use it
	task.PublishedAt = t.In(task.UserTime.Location())

	logger(ctx).Info("leader: requesting task retry")
	err = ls.client.ProposeAsync(ctx, statemachine.RetryTaskExecution{
		TaskExecution: task,
		RetryType:     statemachine.RetryTypeAuto,
		RequestTime:   task.PublishedAt,
	})
	if err != nil {
		logger(ctx).Error("leader: failed to create retry task", slog.Any("err", err))
		return
	}
}

func filterCompletedAttempts(attempts []*entity.ExecutionState) []*entity.ExecutionState {
	result := make([]*entity.ExecutionState, 0, len(attempts))
	for _, attempt := range attempts {
		if attempt.CompletedAt != nil {
			result = append(result, attempt)
		}
	}
	return result
}
