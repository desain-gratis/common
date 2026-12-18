package statemachine

import (
	"time"

	entity "github.com/desain-gratis/common/types/entity/scheduler"
)

type Command string

const (
	// Subscribe to events related to raft app
	Command_Subscribe Command = "subscribe"

	// Create a recurring task
	Command_User_CreateRecurringTask Command = "user.recurring-task.create"

	// Update a recurring task
	Command_Leader_UpdateRecurringTask Command = "leader.recurring-task.update"

	// Generate recurring task's execution
	Command_Leader_GenerateRecurringTaskExecution Command = "leader.recurring-task.generate"

	// Create task execution (for leader & user)
	Command_CreateTaskExecution Command = "task-execution.create"

	// Retry task execution, user or automated
	Command_RetryTaskExecution Command = "task-execution.retry"

	// Cancel task execution by user
	Command_CancelTaskExecution Command = "task-execution.cancel"

	// Worker update task execution
	Command_Worker_UpdateTaskExecution Command = "worker.task-execution.update"

	// Worker update availability
	Command_Worker_UpdateAvailability Command = "worker.availability.update"

	// Worker notify shutdown
	Command_Worker_NotifyShutdown Command = "worker.notify-shutdown"
)

type CreateRecurringTask struct {
	Task       entity.RecurringTask `json:"task_definition"`
	ServerTime time.Time            `json:"server_time"`
}

type CreateSubscription struct {
	Node uint64

	// todo: add more field as wanted
}

type UpdateRecurringTask CreateRecurringTask

type GenerateRecurringTaskExecution struct {
	Task       *entity.RecurringTask
	ServerTime time.Time
}

// TaskExecution Instance
type CreateTaskExecution *entity.TaskExecution
type UpdateTaskExecution *entity.TaskExecution
type CancelTaskExecution *entity.TaskExecution
type RetryTaskExecution struct {
	*entity.TaskExecution
	RetryType   RetryType
	RequestTime time.Time
}

type RetryType string

const (
	RetryTypeAuto   RetryType = "AUTO"
	RetryTypeManual RetryType = "MANUAL"
)

type UpdateAvailability *entity.Worker
type NotifyShutdown *entity.Worker

type ReassignNode struct {
	FromNode uint64
	ToNode   uint64
	QueueIDs map[string][]NodeQueuePair
}

type NodeQueuePair struct {
	Queue  *entity.QueueState
	NodeID uint64
}

type TimeRange struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

type UpdateLastSchedulingTime struct {
	Time time.Time `json:"time"`
}
