package finemcp

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
)

var taskCaps = map[string]any{"extensions": map[string]any{ExtensionTasks: map[string]any{}}}

func extTaskServer(t *testing.T, mode TaskMode, h ToolHandler) *Server {
	t.Helper()
	s := NewServer("t", "1", WithSupportedVersions(v2026, HandshakeProtocolVersion), WithTaskStore(NewTaskStore()))
	tool, err := NewTool("job", h, WithTask(mode))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterTool(tool); err != nil {
		t.Fatal(err)
	}
	return s
}

func extTaskCall(t *testing.T, s *Server, ctx context.Context, method string, caps any, p map[string]any) *JSONRPCResponse {
	t.Helper()
	params := metaParams(v2026, caps, nil)
	for k, v := range p {
		params[k] = v
	}
	resp, err := s.HandleMessage(ctx, jsonrpcReq(1, method, params))
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func pollTask(t *testing.T, s *Server, id string, until func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		m := mrtrResult(t, extTaskCall(t, s, context.Background(), "tasks/get", taskCaps, map[string]any{"taskId": id}))
		if until(m) {
			return m
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out waiting for the task")
	return nil
}

func TestTaskExt_CreateAndPoll(t *testing.T) {
	release := make(chan struct{})
	s := extTaskServer(t, TaskPrefer, func(context.Context, []byte) ([]byte, error) {
		<-release
		return []byte("done"), nil
	})

	handle := mrtrResult(t, extTaskCall(t, s, context.Background(), "tools/call", taskCaps, map[string]any{"name": "job"}))
	if handle["resultType"] != "task" || handle["status"] != "working" {
		t.Fatalf("handle = %v", handle)
	}
	for _, f := range []string{"taskId", "createdAt", "lastUpdatedAt", "ttlMs", "pollIntervalMs"} {
		if _, ok := handle[f]; !ok {
			t.Errorf("handle lacks %s: %v", f, handle)
		}
	}
	id := handle["taskId"].(string)

	if got := pollTask(t, s, id, func(m map[string]any) bool { return true }); got["status"] != "working" || got["resultType"] != "complete" {
		t.Errorf("working poll = %v", got)
	}
	close(release)
	done := pollTask(t, s, id, func(m map[string]any) bool { return m["status"] == "completed" })
	b, _ := json.Marshal(done["result"])
	if !strings.Contains(string(b), "done") {
		t.Errorf("result = %s", b)
	}
	if _, has := done["inputRequests"]; has {
		t.Error("completed task must not carry inputRequests")
	}
}

func TestTaskExt_ClientWithoutExtension(t *testing.T) {
	prefer := extTaskServer(t, TaskPrefer, func(context.Context, []byte) ([]byte, error) { return []byte("sync"), nil })
	got := mrtrResult(t, extTaskCall(t, prefer, context.Background(), "tools/call", map[string]any{}, map[string]any{"name": "job"}))
	if got["resultType"] != "complete" {
		t.Errorf("TaskPrefer without the extension must answer directly, got %v", got)
	}

	require := extTaskServer(t, TaskRequire, func(context.Context, []byte) ([]byte, error) { return nil, nil })
	resp := extTaskCall(t, require, context.Background(), "tools/call", map[string]any{}, map[string]any{"name": "job"})
	if resp.Error == nil || resp.Error.Code != ErrCodeMissingRequiredClientCapability {
		t.Fatalf("want -32021, got %+v", resp)
	}
	b, _ := json.Marshal(resp.Error.Data)
	if !strings.Contains(string(b), ExtensionTasks) {
		t.Errorf("error data must name the extension: %s", b)
	}
}

func TestTaskExt_ToolErrorCompletes_JSONRPCErrorFails(t *testing.T) {
	// A tool that reports a tool-level error is a completed task with isError.
	s := extTaskServer(t, TaskPrefer, func(context.Context, []byte) ([]byte, error) { return nil, context.DeadlineExceeded })
	id := mrtrResult(t, extTaskCall(t, s, context.Background(), "tools/call", taskCaps, map[string]any{"name": "job"}))["taskId"].(string)
	done := pollTask(t, s, id, func(m map[string]any) bool { return m["status"] == "completed" || m["status"] == "failed" })
	if done["status"] != "completed" {
		t.Fatalf("a tool error must complete the task, got %v", done)
	}
	if res, _ := done["result"].(map[string]any); res["isError"] != true {
		t.Errorf("result = %v", done["result"])
	}
}

func TestTaskExt_InputRequiredAndUpdate(t *testing.T) {
	runs := 0
	s := extTaskServer(t, TaskPrefer, func(ctx context.Context, _ []byte) ([]byte, error) {
		runs++
		ans, ok, err := InputResponseFor[ElicitationResult](ctx, "name")
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, NeedInput(map[string]InputRequest{"name": confirmElicit()})
		}
		return []byte("hello " + ans.Action), nil
	})
	caps := map[string]any{"elicitation": map[string]any{}, "extensions": map[string]any{ExtensionTasks: map[string]any{}}}
	id := mrtrResult(t, extTaskCall(t, s, context.Background(), "tools/call", caps, map[string]any{"name": "job"}))["taskId"].(string)

	waiting := pollTask(t, s, id, func(m map[string]any) bool { return m["status"] == "input_required" })
	reqs, _ := waiting["inputRequests"].(map[string]any)
	if r, _ := reqs["name"].(map[string]any); r["method"] != "elicitation/create" {
		t.Fatalf("inputRequests = %v", waiting["inputRequests"])
	}

	// Unknown keys are ignored and the task keeps waiting.
	extTaskCall(t, s, context.Background(), "tasks/update", taskCaps, map[string]any{
		"taskId": id, "inputResponses": map[string]any{"nope": map[string]any{"action": "accept"}},
	})
	if got := pollTask(t, s, id, func(map[string]any) bool { return true }); got["status"] != "input_required" {
		t.Errorf("an unknown key must not advance the task, status = %v", got["status"])
	}

	ack := mrtrResult(t, extTaskCall(t, s, context.Background(), "tasks/update", taskCaps, map[string]any{
		"taskId": id, "inputResponses": map[string]any{"name": map[string]any{"action": "accept", "content": map[string]any{"confirm": true}}},
	}))
	if ack["resultType"] != "complete" {
		t.Errorf("ack = %v", ack)
	}
	done := pollTask(t, s, id, func(m map[string]any) bool { return m["status"] == "completed" })
	if b, _ := json.Marshal(done["result"]); !strings.Contains(string(b), "hello accept") {
		t.Errorf("result = %s", b)
	}
	if runs != 2 {
		t.Errorf("handler ran %d times, want 2", runs)
	}
}

func TestTaskExt_ReusedKeyFailsTask(t *testing.T) {
	s := extTaskServer(t, TaskPrefer, func(ctx context.Context, _ []byte) ([]byte, error) {
		// Asks again under a key that was already answered.
		return nil, NeedInput(map[string]InputRequest{"k": confirmElicit()})
	})
	caps := map[string]any{"elicitation": map[string]any{}, "extensions": map[string]any{ExtensionTasks: map[string]any{}}}
	id := mrtrResult(t, extTaskCall(t, s, context.Background(), "tools/call", caps, map[string]any{"name": "job"}))["taskId"].(string)
	pollTask(t, s, id, func(m map[string]any) bool { return m["status"] == "input_required" })
	extTaskCall(t, s, context.Background(), "tasks/update", caps, map[string]any{
		"taskId": id, "inputResponses": map[string]any{"k": map[string]any{"action": "accept", "content": map[string]any{"confirm": true}}},
	})
	failed := pollTask(t, s, id, func(m map[string]any) bool { return m["status"] == "failed" })
	if e, _ := failed["error"].(map[string]any); e == nil || !strings.Contains(e["message"].(string), "reused") {
		t.Errorf("error = %v", failed["error"])
	}
}

func TestTaskExt_Cancel(t *testing.T) {
	started := make(chan struct{})
	s := extTaskServer(t, TaskPrefer, func(ctx context.Context, _ []byte) ([]byte, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	id := mrtrResult(t, extTaskCall(t, s, context.Background(), "tools/call", taskCaps, map[string]any{"name": "job"}))["taskId"].(string)
	<-started
	if ack := mrtrResult(t, extTaskCall(t, s, context.Background(), "tasks/cancel", taskCaps, map[string]any{"taskId": id})); ack["resultType"] != "complete" {
		t.Errorf("ack = %v", ack)
	}
	pollTask(t, s, id, func(m map[string]any) bool { return m["status"] == "cancelled" })
	// Cancelling a terminal task is still acknowledged.
	if resp := extTaskCall(t, s, context.Background(), "tasks/cancel", taskCaps, map[string]any{"taskId": id}); resp.Error != nil {
		t.Errorf("second cancel: %+v", resp.Error)
	}
}

func TestTaskExt_RemovedAndUnknown(t *testing.T) {
	s := extTaskServer(t, TaskPrefer, func(context.Context, []byte) ([]byte, error) { return nil, nil })
	for _, m := range []string{"tasks/result", "tasks/list"} {
		if resp := extTaskCall(t, s, context.Background(), m, taskCaps, map[string]any{"taskId": "x"}); resp.Error == nil || resp.Error.Code != ErrCodeMethodNotFound {
			t.Errorf("%s: want method not found, got %+v", m, resp)
		}
	}
	for _, m := range []string{"tasks/get", "tasks/update", "tasks/cancel"} {
		if resp := extTaskCall(t, s, context.Background(), m, taskCaps, map[string]any{"taskId": "task-nope", "inputResponses": map[string]any{}}); resp.Error == nil || resp.Error.Code != ErrCodeInvalidParams {
			t.Errorf("%s unknown id: want invalid params, got %+v", m, resp)
		}
	}
}

func TestTaskExt_OwnedByCaller(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	s := extTaskServer(t, TaskPrefer, func(context.Context, []byte) ([]byte, error) { <-release; return nil, nil })
	alice := WithAuthInfo(context.Background(), AuthInfo{Subject: "alice"})
	bob := WithAuthInfo(context.Background(), AuthInfo{Subject: "bob"})
	id := mrtrResult(t, extTaskCall(t, s, alice, "tools/call", taskCaps, map[string]any{"name": "job"}))["taskId"].(string)

	for _, m := range []string{"tasks/get", "tasks/update", "tasks/cancel"} {
		p := map[string]any{"taskId": id, "inputResponses": map[string]any{}}
		if resp := extTaskCall(t, s, bob, m, taskCaps, p); resp.Error == nil {
			t.Errorf("%s: bob must not reach alice's task", m)
		}
	}
	if resp := extTaskCall(t, s, alice, "tasks/get", taskCaps, map[string]any{"taskId": id}); resp.Error != nil {
		t.Errorf("alice: %+v", resp.Error)
	}
}

func TestTaskExt_DiscoverAdvertisesExtension(t *testing.T) {
	s := extTaskServer(t, TaskPrefer, func(context.Context, []byte) ([]byte, error) { return nil, nil })
	m := mrtrResult(t, extTaskCall(t, s, context.Background(), "server/discover", nil, nil))
	caps, _ := m["capabilities"].(map[string]any)
	if _, ok := caps["tasks"]; ok {
		t.Error("the 2025 tasks capability must not be advertised under 2026-07-28")
	}
	ext, _ := caps["extensions"].(map[string]any)
	if _, ok := ext[ExtensionTasks]; !ok {
		t.Errorf("extensions = %v", caps["extensions"])
	}
}

func TestTaskExt_ExpiredTaskIsGone(t *testing.T) {
	now := time.Now()
	store := NewTaskStore(withTaskClock(func() time.Time { return now }))
	s := NewServer("t", "1", WithSupportedVersions(v2026), WithTaskStore(store))
	tool, _ := NewTool("job", func(context.Context, []byte) ([]byte, error) { return []byte("x"), nil }, WithTask(TaskPrefer))
	_ = s.RegisterTool(tool)
	id := mrtrResult(t, extTaskCall(t, s, context.Background(), "tools/call", taskCaps, map[string]any{"name": "job"}))["taskId"].(string)
	pollTask(t, s, id, func(m map[string]any) bool { return m["status"] == "completed" })

	now = now.Add(2 * time.Hour)
	if resp := extTaskCall(t, s, context.Background(), "tasks/get", taskCaps, map[string]any{"taskId": id}); resp.Error == nil {
		t.Error("a task past its ttlMs must be gone")
	}
}

func TestTaskExt_LegacyHandlersIgnoreExtensionTasks(t *testing.T) {
	store := NewTaskStore()
	s := NewServer("t", "1", WithSupportedVersions(v2026, HandshakeProtocolVersion), WithTaskStore(store))
	_, id, err := store.submitExt("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(id); err == nil {
		t.Error("legacy Get must not see extension tasks")
	}
	if got := store.List(); len(got) != 0 {
		t.Errorf("legacy List must skip extension tasks, got %v", got)
	}
	_ = s
}

// Many tasks asking for input, polled, answered and cancelled concurrently.
// Run with -race.
func TestTaskExt_Concurrent(t *testing.T) {
	s := extTaskServer(t, TaskPrefer, func(ctx context.Context, _ []byte) ([]byte, error) {
		ans, ok, _ := InputResponseFor[ElicitationResult](ctx, "k")
		if !ok {
			return nil, NeedInput(map[string]InputRequest{"k": confirmElicit()})
		}
		return []byte(ans.Action), nil
	})
	caps := map[string]any{"elicitation": map[string]any{}, "extensions": map[string]any{ExtensionTasks: map[string]any{}}}
	answer := map[string]any{"k": map[string]any{"action": "accept", "content": map[string]any{"confirm": true}}}

	const n = 40
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := mrtrResult(t, extTaskCall(t, s, context.Background(), "tools/call", caps, map[string]any{"name": "job"}))["taskId"].(string)
			waitUntil := time.Now().Add(5 * time.Second)
			for time.Now().Before(waitUntil) {
				st := mrtrResult(t, extTaskCall(t, s, context.Background(), "tasks/get", caps, map[string]any{"taskId": id}))
				if st["status"] == "input_required" {
					break
				}
				time.Sleep(time.Millisecond)
			}
			if i%4 == 0 {
				extTaskCall(t, s, context.Background(), "tasks/cancel", caps, map[string]any{"taskId": id})
				return
			}
			// Answer twice from two goroutines: the second must be ignored.
			var inner sync.WaitGroup
			for j := 0; j < 2; j++ {
				inner.Add(1)
				go func() {
					defer inner.Done()
					extTaskCall(t, s, context.Background(), "tasks/update", caps, map[string]any{"taskId": id, "inputResponses": answer})
				}()
			}
			inner.Wait()
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				st := mrtrResult(t, extTaskCall(t, s, context.Background(), "tasks/get", caps, map[string]any{"taskId": id}))
				if st["status"] == "completed" {
					return
				}
				time.Sleep(time.Millisecond)
			}
			t.Errorf("task %d did not complete", i)
		}(i)
	}
	wg.Wait()
}

func TestTaskExt_StoreLimit(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	s := NewServer("t", "1", WithSupportedVersions(v2026), WithTaskStore(NewTaskStore(WithMaxTasks(2))))
	tool, _ := NewTool("job", func(context.Context, []byte) ([]byte, error) { <-release; return nil, nil }, WithTask(TaskPrefer))
	_ = s.RegisterTool(tool)
	for i := 0; i < 2; i++ {
		if resp := extTaskCall(t, s, context.Background(), "tools/call", taskCaps, map[string]any{"name": "job"}); resp.Error != nil {
			t.Fatalf("task %d: %+v", i, resp.Error)
		}
	}
	if resp := extTaskCall(t, s, context.Background(), "tools/call", taskCaps, map[string]any{"name": "job"}); resp.Error == nil {
		t.Error("a full store must refuse new tasks")
	}
}
