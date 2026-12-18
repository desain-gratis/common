package schedulerapi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"

	"github.com/desain-gratis/common/delivery/mycontent-api/mycontent"
	"github.com/desain-gratis/common/delivery/scheduler-api/statemachine"
	notifier_api "github.com/desain-gratis/common/lib/notifier/api"
	entity "github.com/desain-gratis/common/types/entity/scheduler"
	"github.com/google/uuid"
	"github.com/julienschmidt/httprouter"
)

type httpAPI struct {
	*worker
	raftClient *statemachine.Client
	tes        statemachine.TaskExecutionUsecase
	ctx        context.Context
	eventsApi  *notifier_api.Api
}

func (h *httpAPI) GetAllByFilter(w http.ResponseWriter, r *http.Request, p httprouter.Params) {
	filter, location, indexes, err := parseAggregationInput(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": err.Error(),
		})
		return
	}

	// Get all with filter
	taskCh, errCh := h.tes.GetAllWithFilter(r.Context(), filter, location, indexes...)
	for taskCh != nil || errCh != nil {
		select {
		case task, ok := <-taskCh:
			if !ok {
				taskCh = nil
				continue
			}

			// Process task.
			result, err := json.Marshal(task)
			if err != nil {
				continue
			}
			fmt.Fprintln(w, string(result))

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

func (h *httpAPI) GetDailyCount(
	w http.ResponseWriter,
	r *http.Request,
	p httprouter.Params,
) {
	filter, timezone, indexes, err := parseAggregationInput(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": err.Error(),
		})
		return
	}

	var rootOnly string
	filter.ParentId = &rootOnly

	results, errs := h.tes.GetDailyCount(
		r.Context(),
		filter,
		timezone,
		indexes...,
	)

	data := make([]*statemachine.TaskExecutionDailyCount, 0)

	for results != nil || errs != nil {
		select {
		case result, ok := <-results:
			if !ok {
				results = nil
				continue
			}
			data = append(data, result)

		case err, ok := <-errs:
			if !ok {
				errs = nil
				continue
			}
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{
					"error": err.Error(),
				})
				return
			}

		case <-r.Context().Done():
			return
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{"success": data})
}

func (h *httpAPI) GetHourlyCount(
	w http.ResponseWriter,
	r *http.Request,
	p httprouter.Params,
) {
	filter, timezone, indexes, err := parseAggregationInput(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": err.Error(),
		})
		return
	}

	var rootOnly string
	filter.ParentId = &rootOnly

	results, errs := h.tes.GetHourlyCount(
		r.Context(),
		filter,
		timezone,
		indexes...,
	)

	data := make([]*statemachine.TaskExecutionHourlyCount, 0)

	for results != nil || errs != nil {
		select {
		case result, ok := <-results:
			if !ok {
				results = nil
				continue
			}
			data = append(data, result)

		case err, ok := <-errs:
			if !ok {
				errs = nil
				continue
			}
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{
					"error": err.Error(),
				})
				return
			}

		case <-r.Context().Done():
			return
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{"success": data})
}

func (h *httpAPI) ExecuteTask(w http.ResponseWriter, r *http.Request, p httprouter.Params) {
	payload, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1024*1024))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, "failed to read data")
		return
	}
	defer r.Body.Close()

	var input entity.TaskExecution
	err = json.Unmarshal(payload, &input)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, "invalid json")
		return
	}

	t0 := time.Now()

	if input.ExecutionMode == "" {
		input.ExecutionMode = entity.TaskExecutionModeImmediate
		input.ScheduledRunAt = t0
	}

	if input.ScheduledRunAt.IsZero() {
		input.ScheduledRunAt = t0
	}

	if input.ExecutionMode == entity.TaskExecutionModeScheduled {
		if input.ScheduledRunAt.Before(t0) {
			writeJSON(w, http.StatusBadRequest, "invalid scheduled time")
			return
		}
	}

	taskExec := &entity.TaskExecution{
		Ns:             input.Ns,
		Id:             uuid.NewString(),
		ParentId:       input.ParentId,
		QueueID:        input.QueueID,
		ScheduledRunAt: input.ScheduledRunAt.In(input.UserTime.Location()),
		Status:         entity.ExecutionStatusPending,
		Input:          input.Input,
		UserTime:       input.UserTime,
		ExecutionMode:  input.ExecutionMode,
		PublishedAt:    t0.In(input.UserTime.Location()),

		// overwrriten
		AssignmentState: nil,
		ExecutionState:  nil,
		RecurringTaskID: nil,
		URLx:            "",
	}

	// server do something
	data := statemachine.CreateTaskExecution(taskExec)

	result, err := h.raftClient.Propose(r.Context(), data)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, fmt.Sprintf("failed to store task: %v", err))
		return
	}

	writeJSON(w, http.StatusCreated, result)
}

func (h *httpAPI) CancelRecurringTask(w http.ResponseWriter, r *http.Request, p httprouter.Params) {

}

func (h *httpAPI) RetryTaskExecution(w http.ResponseWriter, r *http.Request, p httprouter.Params) {
	payload, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, "WADUUH: %v", err)
		return
	}

	var input entity.TaskExecution
	err = json.Unmarshal(payload, &input)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, "WADUUH: %v", err)
		return
	}

	task, err := h.tes.GetByID(r.Context(), input.Ns, input.QueueID, input.Id)
	if err != nil {
		if errors.Is(err, mycontent.ErrNotFound) {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintf(w, "WADUUH: %v", err)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, "WADUUH: %v", err)
		return
	}

	// client validation (raft will validate as well, this just to make it quicker)
	if !task.IsCompleted() {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, "task is not yet completed")
		return
	}

	if task.Status == entity.ExecutionStatusSucceed {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, "task already completed")
		return
	}

	// Perform manual task execution

	// Update to raft
	result, err := h.raftClient.Propose(r.Context(), statemachine.RetryTaskExecution{
		TaskExecution: task,
		RetryType:     statemachine.RetryTypeManual,
		RequestTime:   time.Now(),
	})
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, "XXX UWADUUH: %v %v", err, task)
		return
	}

	resp, err := json.Marshal(result)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, "XXX UWADUUH: %v %v", err, result)
		return
	}

	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, string(resp))
}

func (h *httpAPI) CancelTaskExecution(w http.ResponseWriter, r *http.Request, p httprouter.Params) {
	payload, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, "WADUUH: %v", err)
		return
	}

	var input entity.TaskExecution
	err = json.Unmarshal(payload, &input)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, "WADUUH: %v", err)
		return
	}

	taskExec, err := h.tes.GetByID(r.Context(), input.Ns, input.QueueID, input.Id)
	if err != nil {
		if errors.Is(err, mycontent.ErrNotFound) {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintf(w, "WADUUH: %v", err)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, "WADUUH: %v", err)
		return
	}

	// client validation (raft will validate as well, this just to make it quicker)

	taskExec.Status = entity.ExecutionStatusCancelled
	taskExec.PublishedAt = time.Now().In(taskExec.UserTime.Location())
	taskExec.CancelReason = input.CancelReason

	// TODO: take some field from input (eg. cancellation reason, etc..)

	// Update to raft
	result, err := h.raftClient.Propose(r.Context(), statemachine.CancelTaskExecution(taskExec))
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, "XXX UWADUUH: %v %v", err, taskExec)
		return
	}

	resp, err := json.Marshal(result)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, "XXX UWADUUH: %v %v", err, result)
		return
	}

	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, string(resp))
}

func (h *httpAPI) CreateRecurringTask(w http.ResponseWriter, r *http.Request, p httprouter.Params) {
	payload, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, "WADUUH: %v", err)
		return
	}

	var taskDefinition entity.RecurringTask
	err = json.Unmarshal(payload, &taskDefinition)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, "WADUUH: %v", err)
		return
	}

	taskDefinition.Id = uuid.NewString()
	taskDefinition.PublishedAt = time.Now().In(taskDefinition.UserTime.Location())

	// server do something
	data := statemachine.CreateRecurringTask{
		Task:       taskDefinition,
		ServerTime: time.Now(),
	}

	result, err := h.raftClient.Propose(r.Context(), data)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, "XXX UWADUUH: %v %v", err, data)
		return
	}

	resp, err := json.Marshal(result)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, "XXX UWADUUH: %v %v", err, data)
		return
	}

	w.WriteHeader(http.StatusCreated)
	fmt.Fprint(w, string(resp))
}

func (q *httpAPI) TailLog(w http.ResponseWriter, r *http.Request, p httprouter.Params) {
	if r.URL.Query().Get("task_id") == "" {
		q.tailLogAll(q.ctx, w, r, p)
		return
	}

	q.tailLogFiltered(q.ctx, w, r, p)
}

func (q *httpAPI) tailLogFiltered(
	appCtx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	_ httprouter.Params,
) {
	queueID := r.URL.Query().Get("queue_id")
	taskID := r.URL.Query().Get("task_id")

	task, err := q.worker.teStorageV2.GetByID(
		r.Context(),
		q.namespace,
		queueID,
		taskID,
	)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": err.Error(),
		})
		return
	}

	if time.Now().Add(15 * time.Minute).Before(task.ScheduledRunAt) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "logs not available yet",
		})
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	var queueState *queueState

	func() {
		q.worker.queue.queueByIDLock.RLock()
		defer q.worker.queue.queueByIDLock.RUnlock()

		queueState = q.worker.queue.queueByID[queueID]
	}()

	if queueState == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{
			"error": "queue not found",
		})
		return
	}

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	// Tell the client that the stream is established.
	w.Write([]byte{'\n'})
	flusher.Flush()

	ctx, cancel := context.WithCancel(appCtx)
	defer cancel()

	// Also stop when the HTTP connection is closed.
	go func() {
		select {
		case <-r.Context().Done():
			cancel()
		case <-ctx.Done():
		}
	}()

	taskScanner := newTaskLogScanner(taskID)

	// ---
	// pre-1. get ringbuffer first
	// --

	reader := queueState.logBuf.BlockingReader()
	reader.Reset() // can also intentionally read from initial ring buffer, allow duplicate, but hopeflly avoid many loss.
	// reader Reset() first since we need to read from file archive first that can take time.
	// client must do the de-duplication themself then

	var closeOnce sync.Once

	closeReader := func() {
		closeOnce.Do(func() {
			reader.Close()
		})
	}

	defer closeReader()

	// ---------------------------------------------------------
	// 1. Replay historical Lumberjack logs.
	// ---------------------------------------------------------

	files, err := taskLogFiles(queueID, task.ScheduledRunAt)
	if err != nil {
		log.Printf("task log: discover files for queue %s: %v", queueID, err)
	} else {
		for _, filename := range files {
			if ctx.Err() != nil {
				return
			}

			if err := scanTaskLogFile(
				filename,
				taskScanner,
				w,
				flusher,
			); err != nil {
				if ctx.Err() != nil {
					return
				}

				log.Printf(
					"task log: scan %s: %v",
					filename,
					err,
				)
			}
		}
	}

	// ---------------------------------------------------------
	// 2. Finished tasks only need historical logs.
	// ---------------------------------------------------------

	switch task.Status {
	case entity.ExecutionStatusCancelled,
		entity.ExecutionStatusFailed,
		entity.ExecutionStatusSucceed:
		return
	}

	// ---------------------------------------------------------
	// 3. Continue with real-time ring-buffer updates.
	// ---------------------------------------------------------

	go func() {
		<-ctx.Done()
		closeReader()
	}()

	scanner := bufio.NewScanner(reader)

	buf := make([]byte, 4*1024)
	scanner.Buffer(buf, 64*1024)

	for scanner.Scan() {
		if ctx.Err() != nil {
			return
		}

		if err := taskScanner.WriteLine(
			w,
			flusher,
			scanner.Bytes(),
		); err != nil {
			return
		}
	}

	if err := scanner.Err(); err != nil && ctx.Err() == nil {
		log.Printf("task log: ring buffer scanner: %v", err)
	}
}

// Raw streaming without JSON parsing or filtering.
func (q *httpAPI) tailLogAll(
	appCtx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	_ httprouter.Params,
) {
	// Move the TailLogRaw implementation here.
	queueID := r.URL.Query().Get("queue_id")

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	var queueState *queueState
	func() {
		q.worker.queue.queueByIDLock.RLock()
		defer q.worker.queue.queueByIDLock.RUnlock()

		queueState = q.worker.queue.queueByID[queueID]
	}()

	if queueState == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{
			"error": "queue not found",
		})
		return
	}

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	// so that the client knew server is up (before receiving any message)
	w.Write([]byte{'\n'})
	flusher.Flush()

	reader := queueState.logBuf.BlockingReader()
	reader.Reset()

	var closeOnce sync.Once
	closeReader := func() {
		closeOnce.Do(func() {
			reader.Close()
		})
	}

	go func() {
		defer closeReader()

		select {
		case <-r.Context().Done():
			return
		case <-appCtx.Done():
			return
		}
	}()

	scanner := bufio.NewScanner(reader)
	buf := make([]byte, 4*1024)
	scanner.Buffer(buf, 64*1024)

	var err error

	for scanner.Scan() {
		err = scanner.Err()
		if err != nil {
			break
		}

		line := scanner.Bytes()
		if len(line) == 0 {
			continue // Skip blank lines
		}

		w.Write(line)
		w.Write([]byte{'\n'})
		flusher.Flush()
	}
}

// Websocket is a wrapper to the notifier's event API
// to broadcast statemachine event update
func (q *httpAPI) Websocket(whitelist []string) httprouter.Handle {
	return func(w http.ResponseWriter, r *http.Request, p httprouter.Params) {
		reqNs := r.URL.Query().Get("namespace")
		q.eventsApi.Websocket(q.ctx, whitelist, filterNamespace(reqNs), transformTaskExecutionEvent)(w, r, p)
	}
}

// filterNamespace generic filter
// (I think can be removed)
func filterNamespace(reqNs string) func(any) bool {
	return func(msg any) bool {
		var ns string

		switch t := msg.(type) {
		case statemachine.EventTaskExecutionCreated:
			ns = t.Ns
		case statemachine.EventTaskExecutionUpdated:
			ns = t.Ns
		case statemachine.EventTaskExecutionCancelled:
			ns = t.Ns
		case statemachine.EventWorkerAvailable:
			ns = t.Ns
		case statemachine.EventWorkerShutdown:
			return true
		}

		nsMatch := reqNs == ns
		if reqNs == "*" || reqNs == "" {
			nsMatch = true
		}

		return !(nsMatch)
	}
}

// transform to event type
func transformTaskExecutionEvent(msg any) any {
	var eventName string
	var te *entity.TaskExecution

	switch value := msg.(type) {
	case statemachine.EventTaskExecutionCreated:
		eventName = "task-execution-created"
		te = value
	case statemachine.EventTaskExecutionUpdated:
		eventName = "task-execution-updated"
		te = value
	case statemachine.EventTaskExecutionCancelled:
		eventName = "task-execution-updated" // as updated
		te = value
	}

	if te == nil {
		return "-"
	}

	// make it fair so it's like the websocket
	return map[string]any{
		"table":          eventName,
		"task_execution": te,
	}
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func parseAggregationInput(
	r *http.Request,
) (statemachine.TaskExecutionFilter, string, []string, error) {
	query := r.URL.Query()

	namespace := strings.TrimSpace(r.Header.Get("X-Namespace"))
	if namespace == "" {
		return statemachine.TaskExecutionFilter{}, "", nil,
			fmt.Errorf("X-Namespace header is required")
	}

	timezone := query.Get("timezone")
	if timezone == "" {
		timezone = "UTC"
	}

	if _, err := time.LoadLocation(timezone); err != nil {
		return statemachine.TaskExecutionFilter{}, "", nil,
			fmt.Errorf("invalid timezone: %s", timezone)
	}

	filter := statemachine.TaskExecutionFilter{}

	if value := query.Get("before"); value != "" {
		before, err := time.Parse(time.RFC3339, value)
		if err != nil {
			return filter, "", nil,
				fmt.Errorf("invalid before: expected RFC3339")
		}
		filter.Before = &before
	}

	parseDate := func(key string) (*time.Time, error) {
		value := query.Get(key)
		if value == "" {
			return nil, nil
		}

		date, err := time.Parse("2006-01-02", value)
		if err != nil {
			return nil, fmt.Errorf("invalid %s: expected YYYY-MM-DD", key)
		}

		return &date, nil
	}

	var err error

	filter.StartDate, err = parseDate("start_date")
	if err != nil {
		return filter, "", nil, err
	}

	filter.EndDate, err = parseDate("end_date")
	if err != nil {
		return filter, "", nil, err
	}

	if filter.StartDate != nil &&
		filter.EndDate != nil &&
		filter.StartDate.After(*filter.EndDate) {
		return filter, "", nil,
			fmt.Errorf("start_date must not be after end_date")
	}

	if value := query["execution_status"]; len(value) > 0 {
		for _, v := range value {
			if strings.TrimSpace(v) == "" {
				return filter, "", nil,
					fmt.Errorf("execution_status cannot be empty")
			}
			filter.ExecutionStatus = append(filter.ExecutionStatus, entity.ExecutionStatus(v))
		}
	}

	if value := query.Get("assignment_status"); value != "" {
		v := entity.AssignmentStatus(value)
		filter.AssignmentStatus = &v
	}

	if values := query["assigned_node"]; len(values) > 0 {
		for _, value := range values {
			nodeID, err := strconv.ParseUint(value, 10, 64)
			if err != nil {
				return filter, "", nil,
					fmt.Errorf("invalid assigned_node: %s", value)
			}
			filter.AssignedNode = append(filter.AssignedNode, nodeID)
		}
	}

	indexes := []string{namespace}

	if value := query.Get("queue_id"); value != "" {
		indexes = append(indexes, value)
	} else if query.Has("id") {
		return filter, "", nil,
			fmt.Errorf("queue_id is required when id is specified")
	}

	if value := query.Get("id"); value != "" {
		indexes = append(indexes, value)
	}

	return filter, timezone, indexes, nil
}
