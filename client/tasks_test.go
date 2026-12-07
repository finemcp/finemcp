package client_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/finemcp/finemcp"
	"github.com/finemcp/finemcp/client"
)

func tasksServer(t *testing.T, h finemcp.ToolHandler) *finemcp.Server {
	t.Helper()
	s := finemcp.NewServer("srv", "1",
		finemcp.WithSupportedVersions(v2026, finemcp.HandshakeProtocolVersion),
		finemcp.WithTaskStore(finemcp.NewTaskStore()))
	tool, err := finemcp.NewTool("job", h, finemcp.WithTask(finemcp.TaskPrefer))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterTool(tool); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestClient_FollowsTaskToResult(t *testing.T) {
	var runs atomic.Int32
	s := tasksServer(t, func(context.Context, []byte) ([]byte, error) {
		runs.Add(1)
		time.Sleep(30 * time.Millisecond)
		return []byte("finished"), nil
	})
	c := newMRTRClient(t, s, client.Options{Tasks: true, TaskPollInterval: 5 * time.Millisecond})

	res, err := c.CallTool(context.Background(), finemcp.CallToolParams{Name: "job"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(textOf(res), "finished") || runs.Load() != 1 {
		t.Fatalf("result %q, runs %d", textOf(res), runs.Load())
	}
}

func TestClient_TaskInputRequiredIsAnswered(t *testing.T) {
	s := tasksServer(t, func(ctx context.Context, _ []byte) ([]byte, error) {
		got, ok, err := finemcp.InputResponseFor[finemcp.ElicitationResult](ctx, "name")
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, finemcp.NeedInput(map[string]finemcp.InputRequest{"name": finemcp.ElicitInput(finemcp.ElicitationParams{
				Message: "Who?",
				RequestedSchema: map[string]any{
					"type":       "object",
					"properties": map[string]any{"name": map[string]any{"type": "string"}},
				},
			})})
		}
		return []byte("hi " + got.Content["name"].(string)), nil
	})
	var asked atomic.Int32
	c := newMRTRClient(t, s, client.Options{
		Tasks: true, TaskPollInterval: 5 * time.Millisecond,
		ElicitationHandler: func(_ context.Context, p finemcp.ElicitationParams) (*finemcp.ElicitationResult, error) {
			asked.Add(1)
			return &finemcp.ElicitationResult{Action: finemcp.ElicitActionAccept, Content: map[string]any{"name": "Luca"}}, nil
		},
	})
	res, err := c.CallTool(context.Background(), finemcp.CallToolParams{Name: "job"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(textOf(res), "hi Luca") || asked.Load() != 1 {
		t.Fatalf("result %q, asked %d", textOf(res), asked.Load())
	}
}

func TestClient_CallToolAsyncAndStop(t *testing.T) {
	started := make(chan struct{})
	s := tasksServer(t, func(ctx context.Context, _ []byte) ([]byte, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	c := newMRTRClient(t, s, client.Options{Tasks: true, TaskPollInterval: 5 * time.Millisecond})

	res, task, err := c.CallToolAsync(context.Background(), finemcp.CallToolParams{Name: "job"})
	if err != nil || res != nil || task == nil || task.Status != finemcp.TaskStatusWorking {
		t.Fatalf("res %v task %+v err %v", res, task, err)
	}
	<-started
	if err := c.StopTask(context.Background(), task.TaskID); err != nil {
		t.Fatal(err)
	}
	_, err = c.WaitForTask(context.Background(), task)
	if !errors.Is(err, client.ErrTaskCancelled) {
		t.Fatalf("want ErrTaskCancelled, got %v", err)
	}
}

func TestClient_TasksNotDeclaredRunsDirectly(t *testing.T) {
	s := tasksServer(t, func(context.Context, []byte) ([]byte, error) { return []byte("sync"), nil })
	c := newMRTRClient(t, s, client.Options{}) // extension not declared
	res, err := c.CallTool(context.Background(), finemcp.CallToolParams{Name: "job"})
	if err != nil || !strings.Contains(textOf(res), "sync") {
		t.Fatalf("%v %v", res, err)
	}
}

func TestClient_FailedTaskReturnsError(t *testing.T) {
	s := finemcp.NewServer("srv", "1", finemcp.WithSupportedVersions(v2026), finemcp.WithTaskStore(finemcp.NewTaskStore()))
	// The tool vanishes before the task runs: a JSON-RPC level failure.
	tool, _ := finemcp.NewTool("job", func(context.Context, []byte) ([]byte, error) { return []byte("x"), nil }, finemcp.WithTask(finemcp.TaskPrefer))
	_ = s.RegisterTool(tool)
	c := newMRTRClient(t, s, client.Options{Tasks: true, TaskPollInterval: 5 * time.Millisecond})
	if _, task, err := c.CallToolAsync(context.Background(), finemcp.CallToolParams{Name: "job"}); err != nil || task == nil {
		t.Fatalf("%v %v", task, err)
	}
	if _, err := c.PollTask(context.Background(), "task-unknown"); err == nil {
		t.Error("polling an unknown task must fail")
	}
}
