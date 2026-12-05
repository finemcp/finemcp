package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/finemcp/finemcp"
)

var (
	// ErrTaskCancelled is returned when a task ends cancelled.
	ErrTaskCancelled = errors.New("client: task was cancelled")

	// ErrUnexpectedTask is returned when a server answers with a task handle
	// although the client did not declare the tasks extension.
	ErrUnexpectedTask = errors.New("client: server returned a task but the tasks extension was not declared")
)

// taskHandleError carries the task handle of a tools/call that the server
// chose to run as a task. It is internal: CallTool follows it.
type taskHandleError struct{ task *finemcp.TaskState }

func (e *taskHandleError) Error() string { return "client: server returned task " + e.task.TaskID }

// callToolOrTask sends tools/call and returns either the result or, when the
// server answered with a task handle, that handle.
func (c *Client) callToolOrTask(ctx context.Context, params finemcp.CallToolParams) (*finemcp.CallToolResult, *finemcp.TaskState, error) {
	var result finemcp.CallToolResult
	err := c.retryWithInput(ctx, func(responses map[string]json.RawMessage, state string) error {
		p := params
		p.InputResponses, p.RequestState = responses, state
		result = finemcp.CallToolResult{}
		return c.callToolWithHeaders(ctx, p, &result)
	})
	var th *taskHandleError
	if errors.As(err, &th) {
		if _, declared := c.opts.Capabilities.Extensions[finemcp.ExtensionTasks]; !declared {
			return nil, nil, ErrUnexpectedTask
		}
		return nil, th.task, nil
	}
	if err != nil {
		return nil, nil, err
	}
	return &result, nil, nil
}

// CallToolAsync is like CallTool but hands back a task handle when the server
// runs the call as a task, instead of waiting for it. Exactly one of the
// result and the task is non-nil on success. Follow the task with PollTask,
// UpdateTask and StopTask, or let [Client.WaitForTask] do it.
func (c *Client) CallToolAsync(ctx context.Context, params finemcp.CallToolParams) (*finemcp.CallToolResult, *finemcp.TaskState, error) {
	if err := c.requireInit(); err != nil {
		return nil, nil, err
	}
	return c.callToolOrTask(ctx, params)
}

// WaitForTask polls a task to its end and returns the tool result.
func (c *Client) WaitForTask(ctx context.Context, task *finemcp.TaskState) (*finemcp.CallToolResult, error) {
	if err := c.requireInit(); err != nil {
		return nil, err
	}
	return c.awaitTask(ctx, task)
}

// PollTask sends tasks/get and returns the task as the tasks extension reports it
// (including result, error or input requests). [Client.GetTask] serves the
// 2025-11-25 task API.
func (c *Client) PollTask(ctx context.Context, taskID string) (*finemcp.TaskState, error) {
	if err := c.requireInit(); err != nil {
		return nil, err
	}
	var st finemcp.TaskState
	if err := c.call(ctx, finemcp.MethodTasksGet, finemcp.TaskIdParams{TaskID: taskID}, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// UpdateTask sends tasks/update with answers to the task's input requests.
func (c *Client) UpdateTask(ctx context.Context, taskID string, responses map[string]json.RawMessage) error {
	if err := c.requireInit(); err != nil {
		return err
	}
	return c.call(ctx, finemcp.MethodTasksUpdate, finemcp.UpdateTaskParams{TaskID: taskID, InputResponses: responses}, nil)
}

// StopTask sends tasks/cancel to a task of the tasks extension. Cancellation is
// cooperative: the server may still finish the work.
func (c *Client) StopTask(ctx context.Context, taskID string) error {
	if err := c.requireInit(); err != nil {
		return err
	}
	return c.call(ctx, finemcp.MethodTasksCancel, finemcp.TaskIdParams{TaskID: taskID}, nil)
}

// awaitTask polls the task until it ends, answering input requests with the
// client's handlers.
func (c *Client) awaitTask(ctx context.Context, task *finemcp.TaskState) (*finemcp.CallToolResult, error) {
	answered := map[string]bool{}
	st := task
	for {
		switch st.Status {
		case finemcp.TaskStatusCompleted:
			if st.Result == nil {
				return nil, errors.New("client: completed task has no result")
			}
			return st.Result, nil
		case finemcp.TaskStatusFailed:
			if st.Error == nil {
				return nil, errors.New("client: task failed")
			}
			return nil, &ResponseError{Code: st.Error.Code, Message: st.Error.Message, Data: st.Error.Data}
		case finemcp.TaskStatusCancelled:
			return nil, ErrTaskCancelled
		case finemcp.TaskStatusInputRequired:
			// Requests repeat on every poll until answered, and a key is never
			// reused, so answer each key once.
			fresh := map[string]finemcp.InputRequest{}
			for k, r := range st.InputRequests {
				if !answered[k] {
					fresh[k] = r
				}
			}
			if len(fresh) > 0 {
				responses, err := c.fulfillInput(ctx, fresh)
				if err != nil {
					return nil, err
				}
				if err := c.UpdateTask(ctx, st.TaskID, responses); err != nil {
					return nil, err
				}
				for k := range fresh {
					answered[k] = true
				}
			}
		}
		if err := sleepCtx(ctx, c.taskPollDelay(st)); err != nil {
			return nil, err
		}
		next, err := c.PollTask(ctx, st.TaskID)
		if err != nil {
			return nil, err
		}
		st = next
	}
}

// taskPollDelay is how long to wait before the next tasks/get.
func (c *Client) taskPollDelay(st *finemcp.TaskState) time.Duration {
	if d := c.opts.TaskPollInterval; d > 0 {
		return d
	}
	d := time.Duration(st.PollIntervalMs) * time.Millisecond
	switch {
	case d <= 0:
		return time.Second
	case d < 10*time.Millisecond:
		return 10 * time.Millisecond
	case d > 30*time.Second:
		return 30 * time.Second
	}
	return d
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("client: waiting for task: %w", ctx.Err())
	}
}
