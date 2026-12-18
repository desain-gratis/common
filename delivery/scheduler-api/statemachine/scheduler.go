package statemachine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"time"

	"github.com/arcward/crong"
	"github.com/desain-gratis/common/delivery/mycontent-api/mycontent"
	"github.com/desain-gratis/common/lib/notifier"
	notifier_impl "github.com/desain-gratis/common/lib/notifier/impl"
	"github.com/desain-gratis/common/lib/raft"
	runneretcd "github.com/desain-gratis/common/lib/raft/runner-etcd"
	entity "github.com/desain-gratis/common/types/entity/scheduler"
)

const (
	TableWorker        = "worker"
	TableRecurringTask = "recurring_task"
	TableTaskExecution = "task_execution"
)

const maxScheduledInstancePerTask = 100

var (
	ErrInvalidOperation = errors.New("invalid operation")
	ErrTaskCancelled    = errors.New("task cancelled")
)

var _ raft.ApplicationV2 = (*RaftStorage)(nil)
var _ raft.ApplicationV2WithSnapshot = (*RaftStorage)(nil)

type RaftStorage struct {
	namespace string
	topic     notifier.Topic

	workerStorageUsecase mycontent.Usecase[*entity.Worker]
	scheduledTaskUsecase mycontent.Usecase[*entity.RecurringTask]

	// experiment use chDB
	taskExecutionUsecaseV2 TaskExecutionUsecase
}

type CommandWrapper struct {
	Name  Command         `json:"name"`
	Value json.RawMessage `json:"value"`
}

type ApplyResult func() (any, error)

var (
	ErrRetryable             = errors.New("retryable")
	ErrTaskNotFound          = errors.New("task not found")
	ErrTaskAlreadySuccessful = errors.New("task already successful")
)

func NewRaftApp(
	namespace string,
	topic notifier.Topic,
	workerStorageUsecase mycontent.Usecase[*entity.Worker],
	recurringTaskStorage mycontent.Usecase[*entity.RecurringTask],
	teStorageV2 TaskExecutionUsecase,
) *RaftStorage {
	return &RaftStorage{
		namespace:              namespace,
		topic:                  topic,
		workerStorageUsecase:   workerStorageUsecase,
		scheduledTaskUsecase:   recurringTaskStorage,
		taskExecutionUsecaseV2: teStorageV2,
	}
}

func (m *RaftStorage) WriteSnapshot(writer io.Writer) (int, error) {
	return fmt.Fprintf(writer, "\n\nTHIS IS MY SNAPSHOT~ %v\n\n", time.Now())
}

func (m *RaftStorage) OnUpdateV2(ctx context.Context, entry raft.EntryV2) (any, error) {
	cmd, err := parseAs[CommandWrapper](entry.Data)
	if err != nil {
		return nil, err
	}
	switch cmd.Name {

	case Command_Subscribe:
		// todo maybe have Init() to get data but this work
		if entry.SourceNodeID != runneretcd.GetID(ctx) {
			return nil, fmt.Errorf("%w: not the intended subscriber", ErrInvalidOperation)
		}

		// Subscribe to raft events in the RaftStorage
		subs, err := m.topic.Subscribe(
			notifier_impl.NewStandardSubscriber(nil),
		)
		if err != nil {
			return nil, err
		}

		subs.Start()

		return subs, nil
	case Command_User_CreateRecurringTask:
		// Create a scheduled task
		data, err := parseAs[CreateRecurringTask](cmd.Value)
		if err != nil {
			return nil, err
		}
		return m.userCreateTask(ctx, data, "create")
	case Command_Leader_UpdateRecurringTask:
		// Update the scheduled task
		data, err := parseAs[UpdateRecurringTask](cmd.Value)
		if err != nil {
			return nil, err
		}
		return m.userCreateTask(ctx, CreateRecurringTask(data), "update")

	case Command_CreateTaskExecution:
		data, err := parseAs[CreateTaskExecution](cmd.Value)
		if err != nil {
			return nil, err
		}

		t := (*entity.TaskExecution)(data)

		result, err := m.taskExecutionUsecaseV2.Post(ctx, t, metadata{EventID: entry.Index})
		if err != nil {
			// todo for all: handling error for fatal
			return nil, err
		}

		m.topic.Broadcast(ctx, EventTaskExecutionCreated(result))

		return result, nil
	case Command_Worker_UpdateTaskExecution:
		data, err := parseAs[UpdateTaskExecution](cmd.Value)
		if err != nil {
			return nil, err
		}

		t := (*entity.TaskExecution)(data)

		prev, err := m.taskExecutionUsecaseV2.GetByID(ctx, t.Ns, t.QueueID, t.Id)
		if err != nil {
			return nil, err
		}
		if prev == nil {
			return nil, fmt.Errorf("task execution does not exist")
		}

		err = ValidateUpdate(prev, t)
		if err != nil {
			return nil, err
		}

		err = ValidateInProgress(entry.SourceNodeID, prev, t)
		if err != nil {
			return nil, err
		}

		result, err := m.taskExecutionUsecaseV2.Post(ctx, t, metadata{EventID: entry.Index})
		if err != nil {
			return nil, err
		}

		// special handling for task that has parent
		parentTask, err := m.getParent(ctx, prev, t, entry)
		if err != nil {
			return nil, err
		}

		if parentTask != nil {
			// todo: evaluate logic & refactor
			// eg. like cancellation, we can separate specific command
			// instead of general update
			err = m.checkRetryingParent(ctx, parentTask, prev, t, entry)
			if err != nil {
				return nil, err
			}
		}

		m.topic.Broadcast(ctx, EventTaskExecutionUpdated(result))

		return result, nil

	case Command_Leader_GenerateRecurringTaskExecution:
		data, err := parseAs[GenerateRecurringTaskExecution](cmd.Value)
		if err != nil {
			return nil, err
		}

		rt, err := m.scheduledTaskUsecase.Get(ctx, data.Task.Namespace(), data.Task.RefIDs(), data.Task.ID())
		if err != nil {
			return nil, err
		}

		if len(rt) != 1 {
			return nil, fmt.Errorf("requested recurring task is invalid")
		}

		task := rt[0]

		t, err := m.generateRecurringTasks(ctx, entry, task, data.ServerTime)
		if err != nil {
			return nil, err
		}

		return t, nil
	case Command_Worker_UpdateAvailability:
		rw, err := parseAs[UpdateAvailability](cmd.Value)
		if err != nil {
			return nil, err
		}

		result, err := m.workerStorageUsecase.Post(ctx, rw, nil)
		if err != nil {
			return nil, err
		}

		// broadcast to all worker that this node needs work
		// leader will then process this to allocate task
		m.topic.Broadcast(ctx, EventWorkerAvailable(result))
		return "SUCCESS", nil

	case Command_Worker_NotifyShutdown:
		w, err := parseAs[NotifyShutdown](cmd.Value)
		if err != nil {
			return nil, err
		}

		// simple validation, only the shutting-down worker can sent the notification
		if w.IdInt == entry.SourceNodeID {
			return nil, fmt.Errorf("invalid request: can only be sent for respective worker")
		}

		err = m.taskExecutionUsecaseV2.Interrupt(ctx, entry.SourceNodeID, entity.ExecutionStatusInterrupted)
		if err != nil {
			return nil, err
		}

		m.topic.Broadcast(ctx, EventWorkerShutdown(w))

		return "SUCCESS", nil
	case Command_CancelTaskExecution:
		data, err := parseAs[CancelTaskExecution](cmd.Value)
		if err != nil {
			return nil, err
		}

		update := (*entity.TaskExecution)(data)
		existing, err := m.taskExecutionUsecaseV2.GetByID(ctx, update.Ns, update.QueueID, update.Id)
		if err != nil {
			return nil, err
		}

		if existing == nil {
			return nil, fmt.Errorf("task execution does not exist")
		}

		switch existing.Status {
		case entity.ExecutionStatusInProgress, entity.ExecutionStatusPending:
		// not include RETRYING, you need to cancel the latest update from front end to bottom-up update (one way)
		// if we want to stop retrying, front end can get the latest task and cancel it
		// this to make the update one-way, bottom up (simpler)
		default:
			return nil, fmt.Errorf("unsupported cancellation state")
		}

		cancelTask(existing, update.CancelReason)

		// Store the update
		updatedTask, err := m.taskExecutionUsecaseV2.Post(ctx, existing, metadata{EventID: entry.Index})
		if err != nil {
			return nil, err
		}

		// Check parent and cancel the parent also
		parentTask, err := m.getParent(ctx, existing, update, entry)
		if err != nil {
			return nil, err
		}

		if parentTask != nil {
			cancelTask(parentTask, update.CancelReason)

			updatedParentTask, err := m.taskExecutionUsecaseV2.Post(ctx, parentTask, metadata{EventID: entry.Index})
			if err != nil {
				return nil, err
			}

			m.topic.Broadcast(ctx, EventTaskExecutionCancelled(updatedParentTask))
		}

		m.topic.Broadcast(ctx, EventTaskExecutionCancelled(updatedTask))

		return updatedTask, nil
	case Command_RetryTaskExecution:
		// a retry, is turning a completed task that is not yet success (failed / cancelled )
		// in to a retrying state, while creating a new child task
		// later, when the child task is completed, the state machine will update the parent again

		data, err := parseAs[RetryTaskExecution](cmd.Value)
		if err != nil {
			return nil, err
		}

		t := (*entity.TaskExecution)(data.TaskExecution)
		retryType := data.RetryType

		publishedAt := t.PublishedAt // modified during input;
		// maybe we can update the RetryTaskExecution message to cantain other field (instead of pure task)

		task, err := m.taskExecutionUsecaseV2.GetByID(ctx, t.Ns, t.QueueID, t.Id)
		if err != nil {
			return nil, err
		}
		if task == nil {
			return nil, fmt.Errorf("task execution does not exist")
		}

		// todo: move to a function / shared validation with integration

		if !task.IsCompleted() {
			return nil, fmt.Errorf("task is not yet completed")
		}

		if task.Status == entity.ExecutionStatusSucceed {
			// todo: return special error
			// since it should not retry succeessful task
			return nil, ErrTaskAlreadySuccessful
		}

		// completed task will always have completed attempts
		completedAttempts := filterCompletedAttempts(task.Attempts)
		latestAttempt := completedAttempts[len(completedAttempts)-1]

		retryCount := task.RetryCount + 1
		completedAt := latestAttempt.CompletedAt

		// for now, just to be safe
		// todo: maybe stricter with Fatal (since it's not an input problem, but a state inconsitency: since all completed task MUST have completedAt latest attempt
		if completedAt == nil {
			// log WARN (because some operation are async, so caller may not know)
			return nil, fmt.Errorf("no completed time: should be fatal!")
		}

		// set default
		if task.AutoRetryPolicy == nil {
			task.AutoRetryPolicy = &entity.DefaultAutoRetryPolicy
		}
		if task.ManualRetryPolicy == nil {
			task.ManualRetryPolicy = &entity.ManualRetryPolicy{Disabled: false}
		}

		var nextRetry time.Time
		var execMode entity.TaskExecutionMode

		switch retryType {
		case RetryTypeAuto:
			nextRetry, err = task.AutoRetryPolicy.NextRetry(retryCount, *completedAt)
			if err != nil {
				return nil, fmt.Errorf("err retry: %w", err)
			}
			execMode = entity.TaskExecutionModeImmediate
		case RetryTypeManual:
			nextRetry = data.RequestTime
			execMode = entity.TaskExecutionModeImmediate
		default:
			return nil, errors.New("invalid retry time")
		}

		// == create sub-task

		// Todo: maybye use new function to create blank task based on an existing task
		// or create base Retry task based on original task and additional input
		// streamline with task creation for recurring task
		childID := fmt.Sprintf("%v/%d", task.Id, retryCount) // deterministic ID
		retryTask := &entity.TaskExecution{
			ParentId:          &task.Id, // important one
			Ns:                task.Ns,
			Id:                childID,
			QueueID:           task.QueueID,
			ScheduledRunAt:    nextRetry,
			Status:            entity.ExecutionStatusPending,
			PublishedAt:       publishedAt,
			Input:             task.Input,
			UserTime:          task.UserTime,
			ExecutionMode:     execMode,
			AssignmentStatus:  entity.AssignmentStatusPending, // can be the same as task, but let's follow the recurring task creation pattern
			ExecutionState:    nil,
			Attempts:          nil,
			ManualRetryPolicy: &entity.NoneManualRetryPolicy, // retry task should not be retried manually
			AutoRetryPolicy:   &entity.NoneAutoRetryPolicy,   // retry task should not be retried automatically
			RecurringTaskID:   &task.Id,
		}
		retryTaskResult, err := m.taskExecutionUsecaseV2.Post(ctx, retryTask, metadata{EventID: entry.Index})
		if err != nil {
			return nil, err
		}

		// == end create sub-task

		// update original task to Retrying
		// Retrying task is when the task status depend on the retry tasks
		task.Status = entity.ExecutionStatusRetrying
		task.RetryCount = retryCount
		task.ChildIds = append(task.ChildIds, childID) // deprecate this
		task.RetryIds = task.ChildIds
		result, err := m.taskExecutionUsecaseV2.Post(ctx, task, metadata{EventID: entry.Index})
		if err != nil {
			return nil, err
		}

		// sub-task created, original task updated
		m.topic.Broadcast(ctx, EventTaskExecutionCreated(retryTaskResult))
		m.topic.Broadcast(ctx, EventTaskExecutionUpdated(result))

		return result, nil
	default:
		return nil, fmt.Errorf("%w command: %s", errors.ErrUnsupported, cmd.Name)
	}
}

func (m *RaftStorage) getParent(ctx context.Context, original, update *entity.TaskExecution, entry raft.EntryV2) (*entity.TaskExecution, error) {
	if original.ParentId == nil || *original.ParentId == "" {
		// it's not a sub-task
		return nil, nil
	}

	return m.taskExecutionUsecaseV2.GetByID(ctx, original.Ns, original.QueueID, *original.ParentId)
}

// sub-task specific for retry logic (todo: consider using different struct than RaftStorage )
func (m *RaftStorage) checkRetryingParent(ctx context.Context, parent, original, update *entity.TaskExecution, entry raft.EntryV2) error {
	if parent.Status != entity.ExecutionStatusRetrying {
		// if parent is not retring, no need to do anything
		return nil
	}

	if original.Status != entity.ExecutionStatusInProgress {
		// todo: later for cancelled task can be moved back to in-progress: a "retry" / from manual retry
		// (or maybe we can call "rerun" specific for cancellation)
		return nil
	}

	if !update.IsCompleted() {
		// not yet completed
		return nil
	}

	completedAttempts := filterCompletedAttempts(update.Attempts)
	latestAttempt := completedAttempts[len(completedAttempts)-1]

	// attribute the attempt by child ID
	latestAttempt.ChildId = &update.Id

	// update parent with the child completed status (either failure / success)
	parent.Attempts = append(parent.Attempts, latestAttempt) // put it in the parent
	parent.Status = update.Status
	parent.ExecutionState = latestAttempt

	// update parent task status
	parentResult, err := m.taskExecutionUsecaseV2.Post(ctx, parent, metadata{EventID: entry.Index})
	if err != nil {
		return err
	}

	// broadcast the parent result
	// if failure, it may begin the retry sequence again according to retry policy
	// if it's successful, then the original taks will also be successful
	m.topic.Broadcast(ctx, EventTaskExecutionUpdated(parentResult))

	return nil
}

func ValidateInProgress(proposer uint64, before, after *entity.TaskExecution) error {
	// validation specific for this two state
	if after.Status != entity.ExecutionStatusInProgress &&
		after.Status != entity.ExecutionStatusInterrupted {
		return nil
	}

	if proposer == before.AssignmentState.AssignedTo {
		return nil
	}

	return fmt.Errorf("%w: only the assigned worker can move state to %v", ErrInvalidOperation, entity.ExecutionStatusInProgress)
}

func ValidateUpdate(before, after *entity.TaskExecution) error {
	switch before.Status {
	case entity.ExecutionStatusPending:
		switch after.Status {
		case entity.ExecutionStatusPending, // pending
			entity.ExecutionStatusInProgress,
			entity.ExecutionStatusMissed:
			// since cancel has it's own path,  we excluded from here
			return nil
		}
	case entity.ExecutionStatusInProgress:
		switch after.Status {
		case entity.ExecutionStatusInterrupted,
			entity.ExecutionStatusInProgress, // there will be additional in-progress validation (can only done by same worker, etc.)
			entity.ExecutionStatusTimeout,
			entity.ExecutionStatusFailed,
			entity.ExecutionStatusSucceed:
			// since cancel has it's own path,  we excluded from here
			return nil
		}
	case entity.ExecutionStatusMissed:
		switch after.Status {
		case entity.ExecutionStatusPending, entity.ExecutionStatusCancelled:
			return nil
		}
	case entity.ExecutionStatusInterrupted:
		switch after.Status {
		case entity.ExecutionStatusInProgress:
			return nil
		}
	case entity.ExecutionStatusCancelled:
		switch after.Status {
		case entity.ExecutionStatusInProgress:
			return nil
		}
	case entity.ExecutionStatusTimeout:
		fallthrough
	case entity.ExecutionStatusFailed:
		fallthrough
	case entity.ExecutionStatusSucceed:
		// if you want to run again,
		// you need to create new (immediate) task execution, mentioning this as it's parent
		// TODO: allow update via retry mechanism (eg.  by creating another taskk, etc.)
		return fmt.Errorf("%w: task already in terminal state %v", ErrInvalidOperation, before.Status)
	}

	return fmt.Errorf("%w: task cannot go from %v to %v", ErrInvalidOperation, before.Status, after.Status)
}

func (m *RaftStorage) userCreateTask(ctx context.Context, data CreateRecurringTask, mode string) (any, error) {
	// TODO: check previous, and check their execution instances
	result, err := m.scheduledTaskUsecase.Post(ctx, &data.Task, nil)
	if err != nil {
		return nil, err
	}

	switch mode {
	case "create": // TODO: use enums
		m.topic.Broadcast(ctx, EventRecurringTaskCreated(result))
	case "update":
		m.topic.Broadcast(ctx, EventRecurringTaskUpdated(result))
	}

	return result, nil
}

func (m *RaftStorage) generateRecurringTasks(ctx context.Context, entry raft.EntryV2, task *entity.RecurringTask, serverTime time.Time) (*entity.RecurringTask, error) {
	if task == nil {
		return nil, fmt.Errorf("empty task definition")
	}

	// generate between last generate end, and server time's next one hour

	serverTime = serverTime.Truncate(1 * time.Second).In(task.UserTime.Location())

	t0 := serverTime

	if task.State != nil {
		// use start time from server
		t0 = task.State.LastGenerateEnd
	}

	t1 := serverTime.AddDate(1, 0, 0) // Generate for another whole year, but it can be lower; end time still uses server time

	loc := task.UserTime.Location() // schedule relative to Task's location / time zone
	schedule, err := crong.New(task.Cron, loc)
	if err != nil {
		return nil, err
	}

	count := 0
	execTimes := make([]time.Time, 0)

	lastGeneratedEnd := t0

	if task.State == nil {
		task.State = &entity.RecurringTaskState{
			LastGenerateStart: t0,
		}
	}

	// generate for one full year.., but limited to max task only if it's exceed one hour (since we need to schedule soon)

	for next := schedule.Next(t0); next.Before(t1) && (count < maxScheduledInstancePerTask || next.Before(t0.Add(1*time.Hour))); next = schedule.Next(next) {
		execTimes = append(execTimes, next)
		count++

		task.State.GenerateIndex++
		execID := fmt.Sprintf("%v.%d", task.Id, task.State.GenerateIndex)

		status := entity.ExecutionStatusPending
		if !next.After(serverTime) {
			status = entity.ExecutionStatusMissed // missed execution, we can ask user how to handle this using different strategies
		}

		rt := &entity.TaskExecution{
			Ns:               task.Ns,
			Id:               execID,
			QueueID:          task.QueueID,
			ScheduledRunAt:   next,
			Status:           status,
			PublishedAt:      serverTime.In(task.UserTime.Location()),
			Input:            task.Input,
			UserTime:         task.UserTime,
			ExecutionMode:    entity.TaskExecutionModeScheduled,
			AssignmentStatus: entity.AssignmentStatusPending,
			ExecutionState:   nil,
			RecurringTaskID:  &task.Id,
		}

		// avoid blocking the raft, since this one is inside a loop
		// instead of this, check root cause why slow
		// go func(rt *entity.TaskExecution, idx uint64) {
		result, err := m.taskExecutionUsecaseV2.Post(ctx, rt, metadata{EventID: entry.Index})
		if err != nil {
			log.Fatalf("raft: failed to create task execution: %v", err)
		}
		m.topic.Broadcast(ctx, EventTaskExecutionCreated(result))
		// }(rt, entry.Index)

		lastGeneratedEnd = next
	}

	// log.Printf("Scheduled %v task execution instance(s): %v. Updating the task.", count, execTimes)

	// Update the task definition state
	task.State.LastGenerateStart = t0
	task.State.LastGenerateEnd = lastGeneratedEnd

	updatedTask, err := m.scheduledTaskUsecase.Post(ctx, task, nil)
	if err != nil {
		log.Printf("ERROR update task %v", err)
		return nil, err
	}

	m.topic.Broadcast(ctx, EventRecurringTaskGenerated(updatedTask))

	return updatedTask, nil
}

func parseAs[T any](payload json.RawMessage) (T, error) {
	var t T
	err := json.Unmarshal(payload, &t)
	return t, err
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

func cancelTask(task *entity.TaskExecution, reason *string) {
	switch task.Status {
	case entity.ExecutionStatusPending, entity.ExecutionStatusInProgress, entity.ExecutionStatusRetrying:
	default:
		return
	}

	// If it's still pending, the execution will be nil; we don't do anything
	// If it's in progress, the CompletedAt will still be empty

	switch task.Status {
	case entity.ExecutionStatusInProgress:
		let := task.LatestExecutionState()
		if let != nil && let.CompletedAt == nil {
			let.CompletedAt = &task.PublishedAt
			err := ErrTaskCancelled.Error()
			let.Error = &err
			let.ErrorIsRetryable = false
			task.CancelReason = reason
		}
	}

	task.Status = entity.ExecutionStatusCancelled
}
