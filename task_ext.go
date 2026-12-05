package finemcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// The tasks extension (io.modelcontextprotocol/tasks) for MCP 2026-07-28.
//
// A server that has a [TaskStore] may answer a tools/call with a task handle
// (resultType "task") instead of the result, for clients that declared the
// extension. The client polls tasks/get, answers any input the task needs with
// tasks/update, and may ask to stop with tasks/cancel. Earlier protocol
// versions keep the 2025-11-25 task-augmentation behaviour in task.go.

const (
	// ExtensionTasks identifies the tasks extension in capabilities.extensions.
	ExtensionTasks = "io.modelcontextprotocol/tasks"

	// ResultTypeTask marks a result that is a task handle.
	ResultTypeTask = "task"

	methodTasksUpdate = "tasks/update"

	defaultExtTaskTTLMs  = int64(time.Hour / time.Millisecond)
	defaultTaskPollMs    = 1000
	extTaskRunTimeout    = 5 * time.Minute
	maxTaskInputResponse = maxInputRequests
)

// MethodTasksUpdate is the tasks/update method name.
const MethodTasksUpdate = methodTasksUpdate

// TaskMode says whether a tool runs as a task for clients of MCP 2026-07-28
// that support the tasks extension.
type TaskMode int

const (
	// TaskNever (the default) always answers the call directly.
	TaskNever TaskMode = iota
	// TaskPrefer runs the tool as a task for clients that declared the
	// extension, and directly for the others.
	TaskPrefer
	// TaskRequire runs the tool as a task, and answers clients that did not
	// declare the extension with -32021 (missing required client capability).
	TaskRequire
)

// WithTask sets whether the tool runs as a task. It needs a [TaskStore]
// (see [WithTaskStore]) and applies to MCP 2026-07-28 requests.
func WithTask(mode TaskMode) ToolOption {
	return func(t *Tool) { t.TaskMode = mode }
}

// TaskState is a task as the extension puts it on the wire: the handle in a
// tools/call result (ResultType "task") and the DetailedTask in tasks/get.
// Fields beyond the common ones are set by status: InputRequests when
// input_required, Result when completed, Error when failed.
type TaskState struct {
	ResultType     string                  `json:"resultType"`
	TaskID         string                  `json:"taskId"`
	Status         TaskStatus              `json:"status"`
	StatusMessage  string                  `json:"statusMessage,omitempty"`
	CreatedAt      string                  `json:"createdAt"`
	LastUpdatedAt  string                  `json:"lastUpdatedAt"`
	TTLMs          *int64                  `json:"ttlMs"`
	PollIntervalMs int                     `json:"pollIntervalMs,omitempty"`
	InputRequests  map[string]InputRequest `json:"inputRequests,omitempty"`
	Result         *CallToolResult         `json:"result,omitempty"`
	Error          *JSONRPCError           `json:"error,omitempty"`
	Meta           map[string]any          `json:"_meta,omitempty"`
}

// UpdateTaskParams is the payload of tasks/update.
type UpdateTaskParams struct {
	TaskID         string                     `json:"taskId"`
	InputResponses map[string]json.RawMessage `json:"inputResponses"`
	Meta           map[string]any             `json:"_meta,omitempty"`
}

// extTask is the extra state of a task created through the extension.
type extTask struct {
	owner     string
	created   time.Time
	ttlMs     *int64
	requests  map[string]InputRequest    // outstanding input requests
	answered  map[string]bool            // keys answered at any time (keys never repeat)
	responses map[string]json.RawMessage // every answer received
	wake      chan struct{}              // signals the runner that answers arrived
	failure   *JSONRPCError
}

var (
	errTaskKeyReused = errors.New("input request key reused within a task")
	errTaskNotInput  = errors.New("task is not waiting for input")
)

// callerKey identifies who is calling, so a task is only reachable by whoever
// created it. It is empty for unauthenticated callers.
func callerKey(ctx context.Context) string {
	sub := ""
	if ai := AuthInfoFromCtx(ctx); ai != nil {
		sub = ai.Subject
	}
	tenant := TenantIDFromCtx(ctx)
	if sub == "" && tenant == "" {
		return ""
	}
	return tenant + "\x00" + sub
}

// sweepExpiredLocked drops extension tasks whose TTL has elapsed. The caller
// holds ts.mu for writing.
func (ts *TaskStore) sweepExpiredLocked() {
	now := ts.now()
	for id, it := range ts.tasks {
		if it.ext != nil && it.ext.ttlMs != nil &&
			now.After(it.ext.created.Add(time.Duration(*it.ext.ttlMs)*time.Millisecond)) {
			if it.cancelFn != nil {
				it.cancelFn()
			}
			delete(ts.tasks, id)
		}
	}
}

// submitExt creates a working extension task.
func (ts *TaskStore) submitExt(owner string) (TaskState, string, error) {
	id := ts.GenerateID()
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.sweepExpiredLocked()
	if ts.maxTasks > 0 && len(ts.tasks) >= ts.maxTasks {
		return TaskState{}, "", errTaskLimitExceeded
	}
	now := ts.now()
	ttl := defaultExtTaskTTLMs
	stamp := now.UTC().Format(time.RFC3339)
	it := &internalTask{
		task: Task{TaskID: id, Status: TaskStatusWorking, CreatedAt: stamp, LastUpdatedAt: stamp},
		ext: &extTask{
			owner: owner, created: now, ttlMs: &ttl,
			answered: map[string]bool{}, responses: map[string]json.RawMessage{},
			wake: make(chan struct{}, 1),
		},
	}
	ts.tasks[id] = it
	return it.stateLocked(), id, nil
}

// stateLocked renders the task as its wire form. The caller holds ts.mu.
func (it *internalTask) stateLocked() TaskState {
	st := TaskState{
		ResultType:     ResultTypeComplete,
		TaskID:         it.task.TaskID,
		Status:         it.task.Status,
		CreatedAt:      it.task.CreatedAt,
		LastUpdatedAt:  it.task.LastUpdatedAt,
		PollIntervalMs: defaultTaskPollMs,
	}
	if it.task.StatusMessage != nil {
		st.StatusMessage = *it.task.StatusMessage
	}
	if e := it.ext; e != nil {
		st.TTLMs = e.ttlMs
		switch it.task.Status {
		case TaskStatusInputRequired:
			st.InputRequests = make(map[string]InputRequest, len(e.requests))
			for k, v := range e.requests {
				st.InputRequests[k] = v
			}
		case TaskStatusCompleted:
			st.Result = it.result
		case TaskStatusFailed:
			st.Error = e.failure
		}
	}
	return st
}

// extState returns the wire state of an extension task the caller may see.
// Unknown, foreign and expired tasks look the same, so ids cannot be probed.
func (ts *TaskStore) extState(id, caller string) (TaskState, error) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	it, ok := ts.tasks[id]
	if !ok || it.ext == nil || (it.ext.owner != "" && it.ext.owner != caller) {
		return TaskState{}, errTaskNotFound
	}
	if it.ext.ttlMs != nil && ts.now().After(it.ext.created.Add(time.Duration(*it.ext.ttlMs)*time.Millisecond)) {
		delete(ts.tasks, id)
		return TaskState{}, errTaskNotFound
	}
	return it.stateLocked(), nil
}

func (ts *TaskStore) touchLocked(it *internalTask) {
	it.task.LastUpdatedAt = ts.now().UTC().Format(time.RFC3339)
}

// requireInput moves a working task to input_required with the given requests.
func (ts *TaskStore) requireInput(id string, reqs map[string]InputRequest) error {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	it, ok := ts.tasks[id]
	if !ok || it.ext == nil {
		return errTaskNotFound
	}
	if it.task.Status != TaskStatusWorking {
		return fmt.Errorf("%w: cannot transition from %s to %s", errTaskInvalidTransit, it.task.Status, TaskStatusInputRequired)
	}
	for k := range reqs {
		if it.ext.answered[k] {
			return fmt.Errorf("%w: %q", errTaskKeyReused, k)
		}
	}
	it.ext.requests = make(map[string]InputRequest, len(reqs))
	for k, v := range reqs {
		it.ext.requests[k] = v
	}
	it.task.Status = TaskStatusInputRequired
	ts.touchLocked(it)
	return nil
}

// provideInput records answers for outstanding keys and ignores the rest, as
// the spec asks. It wakes the task's runner once nothing is outstanding.
func (ts *TaskStore) provideInput(id, caller string, responses map[string]json.RawMessage) error {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	it, ok := ts.tasks[id]
	if !ok || it.ext == nil || (it.ext.owner != "" && it.ext.owner != caller) {
		return errTaskNotFound
	}
	if it.task.Status != TaskStatusInputRequired {
		return nil // nothing outstanding: late or duplicate answers are ignored
	}
	for k, v := range responses {
		if _, outstanding := it.ext.requests[k]; !outstanding {
			continue
		}
		it.ext.responses[k] = v
		it.ext.answered[k] = true
		delete(it.ext.requests, k)
	}
	ts.touchLocked(it)
	if len(it.ext.requests) == 0 {
		select {
		case it.ext.wake <- struct{}{}:
		default:
		}
	}
	return nil
}

// waitInput blocks until every outstanding request is answered, then returns
// all answers so far and moves the task back to working.
func (ts *TaskStore) waitInput(ctx context.Context, id string) (map[string]json.RawMessage, error) {
	ts.mu.RLock()
	it, ok := ts.tasks[id]
	var wake chan struct{}
	if ok && it.ext != nil {
		wake = it.ext.wake
	}
	ts.mu.RUnlock()
	if wake == nil {
		return nil, errTaskNotFound
	}
	for {
		ts.mu.Lock()
		it, ok := ts.tasks[id]
		if !ok {
			ts.mu.Unlock()
			return nil, errTaskNotFound
		}
		if it.task.Status != TaskStatusInputRequired {
			ts.mu.Unlock()
			return nil, errTaskNotInput // cancelled meanwhile
		}
		if len(it.ext.requests) == 0 {
			it.task.Status = TaskStatusWorking
			ts.touchLocked(it)
			out := make(map[string]json.RawMessage, len(it.ext.responses))
			for k, v := range it.ext.responses {
				out[k] = v
			}
			ts.mu.Unlock()
			return out, nil
		}
		ts.mu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// failExt moves a working task to failed with a JSON-RPC error.
func (ts *TaskStore) failExt(id string, e *JSONRPCError) error {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	it, ok := ts.tasks[id]
	if !ok || it.ext == nil {
		return errTaskNotFound
	}
	if it.task.Status != TaskStatusWorking {
		return fmt.Errorf("%w: cannot transition from %s to %s", errTaskInvalidTransit, it.task.Status, TaskStatusFailed)
	}
	msg := e.Message
	it.task.Status = TaskStatusFailed
	it.task.StatusMessage = &msg
	it.ext.failure = e
	ts.touchLocked(it)
	return nil
}

// cancelExt is the cooperative cancel of tasks/cancel: it signals the work and
// marks a non-terminal task cancelled. Terminal and unknown tasks are left alone.
func (ts *TaskStore) cancelExt(id, caller string) error {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	it, ok := ts.tasks[id]
	if !ok || it.ext == nil || (it.ext.owner != "" && it.ext.owner != caller) {
		return errTaskNotFound
	}
	if it.task.Status != TaskStatusWorking && it.task.Status != TaskStatusInputRequired {
		return nil
	}
	if it.cancelFn != nil {
		it.cancelFn()
	}
	it.task.Status = TaskStatusCancelled
	it.ext.requests = nil
	ts.touchLocked(it)
	return nil
}

// lookupTool finds a tool as CallTool does, honouring session tools and the
// tenant filter. It returns nil when the caller cannot see the tool.
func (s *Server) lookupTool(ctx context.Context, name string) *Tool {
	tool := s.sessionTools.lookup(SubscriberIDFromCtx(ctx), name)
	if tool == nil {
		s.mu.RLock()
		tool = s.tools[name]
		s.mu.RUnlock()
	}
	if tool == nil {
		return nil
	}
	if f := itemFilterFromCtx(ctx); f != nil && !f.AllowTool(tool) {
		return nil
	}
	return tool
}

func clientDeclaresTasks(ctx context.Context) bool {
	rm := RequestMetaFromCtx(ctx)
	if rm == nil {
		return false
	}
	_, ok := rm.ClientCapabilities.Extensions[ExtensionTasks]
	return ok
}

func missingTasksCapability(id any) *JSONRPCResponse {
	resp := NewErrorResponse(id, ErrCodeMissingRequiredClientCapability, "Missing required client capability")
	resp.Error.Data = map[string]any{
		"requiredCapabilities": map[string]any{
			"extensions": map[string]any{ExtensionTasks: map[string]any{}},
		},
	}
	return resp
}

// maybeCreateExtTask answers a stateless tools/call with a task handle when
// the tool and the client call for one. handled is false when the call should
// run directly.
func (s *Server) maybeCreateExtTask(ctx context.Context, req *JSONRPCRequest, params *CallToolParams) (resp *JSONRPCResponse, handled bool) {
	rm := RequestMetaFromCtx(ctx)
	if s.taskStore == nil || rm == nil || !isStatelessVersion(rm.ProtocolVersion) {
		return nil, false
	}
	tool := s.lookupTool(ctx, params.Name)
	if tool == nil || tool.TaskMode == TaskNever {
		return nil, false
	}
	if !clientDeclaresTasks(ctx) {
		if tool.TaskMode == TaskRequire {
			return missingTasksCapability(req.ID), true
		}
		return nil, false
	}

	state, id, err := s.taskStore.submitExt(callerKey(ctx))
	if err != nil {
		return NewErrorResponse(req.ID, ErrCodeInternalError, err.Error()), true
	}
	s.runExtTask(ctx, id, params, rm.ClientCapabilities)
	state.ResultType = ResultTypeTask
	return NewResponse(req.ID, state), true
}

// runExtTask runs the tool in the background. It re-runs the handler after
// each batch of answers, like a multi round-trip retry.
func (s *Server) runExtTask(ctx context.Context, id string, params *CallToolParams, caps ClientCaps) {
	// The request context ends with the response, so keep only what the tool
	// needs: identity, tenancy, and the request metadata.
	bg, cancel := context.WithTimeout(context.Background(), extTaskRunTimeout)
	if sid := SubscriberIDFromCtx(ctx); sid != "" {
		bg = WithSubscriberID(bg, sid)
	}
	if f := itemFilterFromCtx(ctx); f != nil {
		bg = withItemFilter(bg, f)
	}
	if t := TenantIDFromCtx(ctx); t != "" {
		bg = WithTenantID(bg, t)
	}
	if ai := AuthInfoFromCtx(ctx); ai != nil {
		bg = WithAuthInfo(bg, *ai)
	}
	if rm := RequestMetaFromCtx(ctx); rm != nil {
		bg = withRequestMeta(bg, rm)
	}
	bg = WithToolName(bg, params.Name)
	s.taskStore.storeCancelFunc(id, cancel)
	input := []byte(params.Arguments)

	go func() { // #nosec G118 -- intentionally detached from the request context
		defer cancel()
		defer func() {
			if r := recover(); r != nil {
				_ = s.taskStore.failExt(id, &JSONRPCError{Code: ErrCodeInternalError, Message: fmt.Sprintf("panic: %v", r)})
			}
		}()
		runCtx := withResponseMetaHolder(bg)
		for {
			result, err := s.CallTool(runCtx, params.Name, input)
			var ire *InputRequiredError
			if errors.As(err, &ire) {
				if verr := validateTaskInput(ire, caps); verr != nil {
					_ = s.taskStore.failExt(id, &JSONRPCError{Code: ErrCodeInternalError, Message: verr.Error()})
					return
				}
				if rerr := s.taskStore.requireInput(id, ire.Requests); rerr != nil {
					if errors.Is(rerr, errTaskKeyReused) {
						_ = s.taskStore.failExt(id, &JSONRPCError{Code: ErrCodeInternalError, Message: rerr.Error()})
					}
					return
				}
				responses, werr := s.taskStore.waitInput(bg, id)
				if werr != nil {
					if errors.Is(werr, context.DeadlineExceeded) {
						_ = s.taskStore.cancelExt(id, "")
					}
					return
				}
				runCtx = withResponseMetaHolder(withInput(bg, responses, ire.State))
				continue
			}
			if err != nil {
				code := ErrCodeInternalError
				if errors.Is(err, errToolNotFound) {
					code = ErrCodeInvalidParams
				}
				_ = s.taskStore.failExt(id, &JSONRPCError{Code: code, Message: err.Error()})
				return
			}
			if rm := responseMetaFromHolder(runCtx); rm != nil {
				result.Meta = rm
			}
			// A tool error is a completed task whose result has isError set;
			// only a JSON-RPC error fails the task.
			_ = s.taskStore.Complete(id, result)
			return
		}
	}()
}

func validateTaskInput(ire *InputRequiredError, caps ClientCaps) error {
	if len(ire.Requests) == 0 {
		return errors.New("handler asked for input without any request")
	}
	if len(ire.Requests) > maxInputRequests {
		return errors.New("too many input requests")
	}
	for key, r := range ire.Requests {
		if err := checkInputRequest(r, caps); err != nil {
			return fmt.Errorf("input request %q: %w", key, err)
		}
	}
	return nil
}

// handleExtTasks serves tasks/get, tasks/update and tasks/cancel for
// 2026-07-28 requests. tasks/result and tasks/list do not exist there.
func (s *Server) handleExtTasks(ctx context.Context, req *JSONRPCRequest) *JSONRPCResponse {
	if s.taskStore == nil {
		return NewErrorResponse(req.ID, ErrCodeMethodNotFound, "method not found: "+req.Method)
	}
	var params UpdateTaskParams
	if req.Params == nil {
		return NewErrorResponse(req.ID, ErrCodeInvalidParams, "missing params")
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return NewErrorResponse(req.ID, ErrCodeInvalidParams, "invalid params")
	}
	if params.TaskID == "" {
		return NewErrorResponse(req.ID, ErrCodeInvalidParams, "taskId is required")
	}
	caller := callerKey(ctx)
	notFound := func() *JSONRPCResponse {
		return NewErrorResponse(req.ID, ErrCodeInvalidParams, errTaskNotFound.Error())
	}

	switch req.Method {
	case methodTasksGet:
		st, err := s.taskStore.extState(params.TaskID, caller)
		if err != nil {
			return notFound()
		}
		return NewResponse(req.ID, st)
	case methodTasksUpdate:
		if len(params.InputResponses) > maxTaskInputResponse {
			return NewErrorResponse(req.ID, ErrCodeInvalidParams, "too many inputResponses")
		}
		if err := s.taskStore.provideInput(params.TaskID, caller, params.InputResponses); err != nil {
			return notFound()
		}
		return NewResponse(req.ID, struct{}{})
	default: // tasks/cancel
		if err := s.taskStore.cancelExt(params.TaskID, caller); err != nil {
			return notFound()
		}
		return NewResponse(req.ID, struct{}{})
	}
}
