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

var ErrRetryable = errors.New("retryable")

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
			return nil, err
		}

		m.topic.Broadcast(ctx, EventTaskExecutionCreated(data))

		return result, nil
	case Command_Worker_UpdateTaskExecution:
		data, err := parseAs[UpdateTaskExecution](cmd.Value)
		if err != nil {
			return nil, err
		}

		t := (*entity.TaskExecution)(data)

		getData, err := m.taskExecutionUsecaseV2.GetByID(ctx, t.Ns, t.QueueID, t.Id)
		if err != nil {
			return nil, err
		}
		if getData == nil {
			return nil, fmt.Errorf("task execution does not exist")
		}

		err = ValidateUpdate(getData, t)
		if err != nil {
			return nil, err
		}

		err = ValidateInProgress(entry.SourceNodeID, getData, t)
		if err != nil {
			return nil, err
		}

		result, err := m.taskExecutionUsecaseV2.Post(ctx, t, metadata{EventID: entry.Index})
		if err != nil {
			return nil, err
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
	default:
		return nil, fmt.Errorf("%w command: %s", errors.ErrUnsupported, cmd.Name)
	}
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
			entity.ExecutionStatusCancelled,
			entity.ExecutionStatusMissed:
			return nil
		}
	case entity.ExecutionStatusInProgress:
		switch after.Status {
		case entity.ExecutionStatusCancelled,
			entity.ExecutionStatusInterrupted,
			entity.ExecutionStatusInProgress, // there will be additional in-progress validation (can only done by same worker)
			entity.ExecutionStatusTimeout,
			entity.ExecutionStatusFailed,
			entity.ExecutionStatusSucceed:
			return nil
		}
	case entity.ExecutionStatusMissed:
		switch after.Status {
		case entity.ExecutionStatusPending, entity.ExecutionStatusCancelled:
			return nil
		}
	case entity.ExecutionStatusInterrupted:
		switch after.Status {
		case entity.ExecutionStatusCancelled,
			entity.ExecutionStatusInProgress:
			return nil
		}
	case entity.ExecutionStatusTimeout:
		fallthrough
	case entity.ExecutionStatusCancelled:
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
			ExecutionMode:    entity.TaskExecutionModeRecurring,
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
