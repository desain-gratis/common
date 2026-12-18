package entity

import (
	"errors"
	"fmt"
	"time"

	"github.com/desain-gratis/common/delivery/mycontent-api/mycontent"
)

var _ mycontent.Data = &TaskExecution{}

// TaskExecution represents raft TaskExecution configuration for a particular service
type TaskExecution struct {
	Ns string `json:"namespace"`

	Id       string  `json:"id"`
	ParentId *string `json:"parent_id,omitempty"`

	QueueID string `json:"queue_id"`

	Input          any       `json:"input,omitempty"`
	ScheduledRunAt time.Time `json:"scheduled_run_at"`
	UserTime       time.Time `json:"user_time"`

	// if State = ExecutionStatusFailed & ExecutionStatusSucceed, will have the final data
	// For ExecutionStatusInProgress & ExecutionStatusInterrupted, will only have partial data (eg. start execution time)
	Status ExecutionStatus `json:"status"`

	// deprecated: use attempts, this one is only used to store the "latest" execution state for backward compability
	ExecutionState *ExecutionState `json:"execution_state"`

	Attempts []*ExecutionState `json:"attempts"`

	AssignmentStatus AssignmentStatus `json:"assignment_status"`
	AssignmentState  *AssignmentState `json:"assignment_state"`

	ExecutionMode TaskExecutionMode `json:"execution_mode"` // todo: naming

	RecurringTaskID *string `json:"recurring_task_id"`

	CancelReason *string `json:"cancel_reason,omitempty"`

	AutoRetryPolicy   *AutoRetryPolicy   `json:"auto_retry_policy,omitempty"`
	ManualRetryPolicy *ManualRetryPolicy `json:"manual_retry_policy,omitempty"`

	// Deperecated: use RetryIds
	ChildIds []string `json:"child_ids,omitempty"` // doubly-linked for quick look

	RetryIds   []string `json:"retry_ids,omitempty"` //
	RetryCount int      `json:"retry_count"`

	PublishedAt time.Time `json:"published_at"`
	URLx        string    `json:"url"`

	LogURL string `json:"log_url"`
}

// IsCompleted guarantess ExecutionState / Attempts is not nil
func (t *TaskExecution) IsCompleted() bool {
	switch t.Status {
	case ExecutionStatusCancelled, ExecutionStatusFailed, ExecutionStatusSucceed:
		return true
	}
	return false
}

// ExecutionState
func (t *TaskExecution) LatestExecutionState() *ExecutionState {
	if len(t.Attempts) == 0 {
		return nil
	}

	return t.Attempts[len(t.Attempts)-1]
}

type AutoRetryPolicy struct {
	DelayStrategy RetryDelayStrategy `json:"delay_strategy"`
	MaximumRetry  int                `json:"maximum_retry"`

	DelayStrategyStaticParam *DelayStrategyStaticParam `json:"delay_strategy_static_param"`
	DelayStrategyLinearParam *DelayStrategyLinearParam `json:"delay_strategy_linear_param"`
}

type ManualRetryPolicy struct {
	Disabled bool `json:"disabled"`
}

var ErrRetryDisabled = errors.New("retry disabled")

func (r *AutoRetryPolicy) NextRetry(retryCount int, now time.Time) (time.Time, error) {
	if retryCount > r.MaximumRetry {
		return now, fmt.Errorf("retry threshold exceeded")
	}

	switch r.DelayStrategy {
	case RetryDelayStrategyStatic:
		return now.Add(r.DelayStrategyStaticParam.Delay), nil
	case RetryDelayStrategyLinear:
		return now.Add(time.Duration(retryCount-1) * r.DelayStrategyStaticParam.Delay), nil // -1 because retry is in base 1
	}

	// otherwise, immediate retry (todo: consider)
	return now, nil
}

type DelayStrategyStaticParam struct {
	Delay time.Duration `json:"delay"`
}

type DelayStrategyLinearParam struct {
	InitialDelay time.Duration `json:"initial_delay"`
}

var DefaultAutoRetryPolicy = AutoRetryPolicy{
	MaximumRetry:  2,
	DelayStrategy: RetryDelayStrategyStatic,
	DelayStrategyStaticParam: &DelayStrategyStaticParam{
		Delay: 20 * time.Second,
	},
}

var NoneAutoRetryPolicy = AutoRetryPolicy{
	MaximumRetry: 0,
}

var NoneManualRetryPolicy = ManualRetryPolicy{
	Disabled: true,
}

type RetryDelayStrategy string

const (
	RetryDelayStrategyStatic RetryDelayStrategy = "STATIC"
	RetryDelayStrategyLinear RetryDelayStrategy = "LINEAR"
)

type ExecutionState struct {
	ActualRunAt *time.Time `json:"actual_run_at,omitempty"`

	// if task is not completed yet (context cancelled by interrupt or user cancel);
	// it will be retried.
	// if task is completed, restart/not depend on user specified result or  error.
	CompletedAt      *time.Time `json:"completed_at,omitempty"`
	Output           any        `json:"output,omitempty"`
	Error            *string    `json:"error,omitempty"`
	ErrorIsRetryable bool       `json:"error_is_retryable,omitempty"`

	ChildId *string `json:"child_id,omitempty"`
}

type TaskExecutionMode string

const (
	TaskExecutionModeImmediate TaskExecutionMode = "IMMEDIATE"
	TaskExecutionModeScheduled TaskExecutionMode = "SCHEDULED"

	// DEPRECATED
	TaskExecutionModeRecurring TaskExecutionMode = "RECURRING"
)

type ReccurenceState struct {
	RecurrenceID string `json:"recurrence_id"`
}

type AssignmentState struct {
	AssignedTo      uint64    `json:"assigned_to"` // Who to execute this task, as assigned by the Leader
	AssignedBy      uint64    `json:"assigned_by"`
	AssignmentTime  time.Time `json:"assignment_time"`
	AssignmentCount int       `json:"assignment_count"`
}

type ExecutionStatus string

// -- materialized task only concern with this ---
// PENDING -> IN PROGRESS -> SUCCEED       (done as expected without error)
//         |              |_> FAILED       (finished with error)     --> leader will determine solution (retry)
//         |              |_> INTERRUPTED  (server shutdown etc..)   --> leader will determine solution (retry)
//         |              |_> CANCELLED    (user cancel)
//         |_> CANCELLED

const (
	ExecutionStatusMissed      ExecutionStatus = "MISSED"
	ExecutionStatusPending     ExecutionStatus = "PENDING"
	ExecutionStatusInProgress  ExecutionStatus = "IN_PROGRESS"
	ExecutionStatusTimeout     ExecutionStatus = "TIMEOUT"
	ExecutionStatusRetrying    ExecutionStatus = "RETRYING"
	ExecutionStatusInterrupted ExecutionStatus = "INTERRUPTED"
	ExecutionStatusCancelled   ExecutionStatus = "CANCELLED"
	ExecutionStatusFailed      ExecutionStatus = "FAILED"
	ExecutionStatusSucceed     ExecutionStatus = "SUCCEED"
)

// move to implementation
type AssignmentStatus string

const (
	AssignmentStatusAssigned AssignmentStatus = "ASSIGNED"
	AssignmentStatusPending  AssignmentStatus = "PENDING"
)

func (a *TaskExecution) CreatedTime() time.Time {
	return a.PublishedAt
}

func (a *TaskExecution) ID() string {
	return a.Id
}

func (a *TaskExecution) Namespace() string {
	return a.Ns
}

func (a *TaskExecution) RefIDs() []string {
	return []string{a.QueueID} // not include task ID expected
}

func (a *TaskExecution) URL() string {
	return a.URLx
}

func (a *TaskExecution) Validate() error {
	return nil
}

func (a *TaskExecution) WithCreatedTime(t time.Time) mycontent.Data {
	a.PublishedAt = t
	return a
}

func (a *TaskExecution) WithID(id string) mycontent.Data {
	a.Id = id
	return a
}

func (a *TaskExecution) WithNamespace(id string) mycontent.Data {
	a.Ns = id
	return a
}

func (a *TaskExecution) WithURL(url string) mycontent.Data {
	a.URLx = url
	return a
}

func (a *TaskExecution) WithVersion(ver uint64) mycontent.Data {
	return a
}

func (a *TaskExecution) DGVersion() *uint64 {
	return nil
}

func (a *TaskExecution) Copy() *TaskExecution {
	if a == nil {
		return nil
	}

	cp := *a

	if a.ParentId != nil {
		*cp.ParentId = *a.ParentId
	}

	if a.ExecutionState != nil {
		cp.ExecutionState = copyExecutionState(a.ExecutionState)
	}

	if len(a.Attempts) > 0 {
		attempts := make([]*ExecutionState, len(a.Attempts))
		for _, attempt := range a.Attempts {
			attempts = append(attempts, copyExecutionState(attempt))
		}
	}

	if a.AssignmentState != nil {
		*cp.AssignmentState = *a.AssignmentState
	}

	if a.RecurringTaskID != nil {
		*cp.RecurringTaskID = *a.RecurringTaskID
	}

	if a.AssignmentState != nil {
		*cp.AssignmentState = *a.AssignmentState
	}

	if a.CancelReason != nil {
		*cp.CancelReason = *a.CancelReason
	}

	if a.AutoRetryPolicy != nil {
		*cp.AutoRetryPolicy = *a.AutoRetryPolicy
	}

	if a.ManualRetryPolicy != nil {
		*cp.ManualRetryPolicy = *a.ManualRetryPolicy
	}

	return &cp
}

func copyExecutionState(original *ExecutionState) *ExecutionState {
	var copy ExecutionState
	copy.ActualRunAt = new(time.Time)
	copy.ChildId = new(string)
	copy.CompletedAt = new(time.Time)
	copy.Error = new(string)

	if original.ActualRunAt != nil {
		*copy.ActualRunAt = *original.ActualRunAt
	}

	if original.CompletedAt != nil {
		*copy.CompletedAt = *original.CompletedAt
	}

	// copy output ..?

	if original.Error != nil {
		*copy.Error = *original.Error
	}

	if original.ChildId != nil {
		*copy.ChildId = *original.ChildId
	}

	return &copy
}
