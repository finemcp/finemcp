package finemcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

var elicitCaps = map[string]any{"elicitation": map[string]any{}}

func confirmElicit() InputRequest {
	return ElicitInput(ElicitationParams{
		Message: "Delete it?",
		RequestedSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"confirm": map[string]any{"type": "boolean"}},
		},
	})
}

// confirmTool asks for confirmation first, then acts. Its handler counts runs.
func confirmTool(t *testing.T, s *Server, runs *int) {
	t.Helper()
	tool, err := NewTool("delete", func(ctx context.Context, _ []byte) ([]byte, error) {
		*runs++
		got, ok, err := InputResponseFor[ElicitationResult](ctx, "confirm")
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, NeedInputWithState([]byte("step1"), map[string]InputRequest{"confirm": confirmElicit()})
		}
		if string(RequestState(ctx)) != "step1" && len(InputResponses(ctx)) > 0 && RequestState(ctx) != nil {
			return nil, errors.New("unexpected state")
		}
		if !got.Accepted() || got.Content["confirm"] != true {
			return []byte("cancelled"), nil
		}
		return []byte("deleted"), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterTool(tool); err != nil {
		t.Fatal(err)
	}
}

func callParams(caps any, extra map[string]any) map[string]any {
	p := metaParams(v2026, caps, nil)
	p["name"] = "delete"
	for k, v := range extra {
		p[k] = v
	}
	return p
}

func mrtrResult(t *testing.T, resp *JSONRPCResponse) map[string]any {
	t.Helper()
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	b, _ := json.Marshal(resp.Result)
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestMRTR_StatelessRoundTrip(t *testing.T) {
	s := statelessServer()
	var runs int
	confirmTool(t, s, &runs)

	first := mrtrResult(t, call(t, s, "tools/call", callParams(elicitCaps, nil)))
	if first["resultType"] != "input_required" {
		t.Fatalf("resultType = %v", first["resultType"])
	}
	reqs, _ := first["inputRequests"].(map[string]any)
	if r, _ := reqs["confirm"].(map[string]any); r["method"] != "elicitation/create" {
		t.Fatalf("inputRequests = %v", first["inputRequests"])
	}
	state, _ := first["requestState"].(string)
	if state == "" || strings.Contains(state, "step1") {
		t.Fatalf("requestState must be present and opaque, got %q", state)
	}
	if _, cached := first["ttlMs"]; cached {
		t.Error("input_required must not carry cache fields")
	}

	second := mrtrResult(t, call(t, s, "tools/call", callParams(elicitCaps, map[string]any{
		"requestState":   state,
		"inputResponses": map[string]any{"confirm": map[string]any{"action": "accept", "content": map[string]any{"confirm": true}}},
	})))
	if second["resultType"] != "complete" {
		t.Fatalf("second resultType = %v (%v)", second["resultType"], second)
	}
	if b, _ := json.Marshal(second["content"]); !strings.Contains(string(b), "deleted") {
		t.Errorf("content = %s", b)
	}
	if runs != 2 {
		t.Errorf("handler ran %d times, want 2", runs)
	}
}

func TestMRTR_RequiresClientCapability(t *testing.T) {
	s := statelessServer()
	var runs int
	confirmTool(t, s, &runs)
	resp := call(t, s, "tools/call", callParams(map[string]any{}, nil))
	if resp.Error == nil || resp.Error.Code != ErrCodeMissingRequiredClientCapability {
		t.Fatalf("want -32021, got %+v / %+v", resp.Error, resp.Result)
	}
	// The schema requires data.requiredCapabilities so the client knows what to declare.
	b, _ := json.Marshal(resp.Error.Data)
	if !strings.Contains(string(b), `"requiredCapabilities":{"elicitation":{}}`) {
		t.Errorf("error data = %s", b)
	}
}

func TestMRTR_RequestStateIsProtected(t *testing.T) {
	s := statelessServer()
	var runs int
	confirmTool(t, s, &runs)
	other, _ := NewTool("other", func(ctx context.Context, _ []byte) ([]byte, error) { return []byte("x"), nil })
	_ = s.RegisterTool(other)

	state := mrtrResult(t, call(t, s, "tools/call", callParams(elicitCaps, nil)))["requestState"].(string)
	retry := func(name, st string) *JSONRPCResponse {
		p := callParams(elicitCaps, map[string]any{"requestState": st})
		p["name"] = name
		return call(t, s, "tools/call", p)
	}

	for name, tc := range map[string]struct{ tool, state string }{
		"garbage":       {"delete", "not-base64!"},
		"tampered":      {"delete", state[:len(state)-4] + "AAAA"},
		"other tool":    {"other", state},
		"truncated":     {"delete", state[:10]},
		"empty payload": {"delete", "AAAA"},
	} {
		if resp := retry(tc.tool, tc.state); resp.Error == nil || resp.Error.Code != ErrCodeInvalidParams {
			t.Errorf("%s: want invalid params, got %+v", name, resp)
		}
	}

	// A different server key rejects the state, like another deployment would.
	s2 := NewServer("test", "1.0", WithSupportedVersions(v2026), WithRequestStateKey([]byte("another key, long enough")))
	confirmTool(t, s2, new(int))
	p := callParams(elicitCaps, map[string]any{"requestState": state})
	if resp := call(t, s2, "tools/call", p); resp.Error == nil {
		t.Error("state sealed by another key must be rejected")
	}
}

func TestMRTR_SharedKeyAcrossInstances(t *testing.T) {
	key := []byte("shared secret, long enough")
	a := NewServer("a", "1", WithSupportedVersions(v2026), WithRequestStateKey(key))
	b := NewServer("a", "1", WithSupportedVersions(v2026), WithRequestStateKey(key))
	confirmTool(t, a, new(int))
	confirmTool(t, b, new(int))
	state := mrtrResult(t, call(t, a, "tools/call", callParams(elicitCaps, nil)))["requestState"].(string)
	got := mrtrResult(t, call(t, b, "tools/call", callParams(elicitCaps, map[string]any{
		"requestState":   state,
		"inputResponses": map[string]any{"confirm": map[string]any{"action": "accept", "content": map[string]any{"confirm": true}}},
	})))
	if got["resultType"] != "complete" {
		t.Fatalf("instance b rejected a's state: %v", got)
	}
}

func TestMRTR_StateBoundToCaller(t *testing.T) {
	s := statelessServer()
	confirmTool(t, s, new(int))
	alice := WithAuthInfo(context.Background(), AuthInfo{Subject: "alice"})
	bob := WithAuthInfo(context.Background(), AuthInfo{Subject: "bob"})
	do := func(ctx context.Context, extra map[string]any) *JSONRPCResponse {
		resp, err := s.HandleMessage(ctx, jsonrpcReq(1, "tools/call", callParams(elicitCaps, extra)))
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	state := mrtrResult(t, do(alice, nil))["requestState"].(string)
	if resp := do(bob, map[string]any{"requestState": state}); resp.Error == nil {
		t.Error("another caller must not be able to use alice's requestState")
	}
	if resp := do(alice, map[string]any{"requestState": state}); resp.Error != nil {
		t.Errorf("alice's own retry failed: %+v", resp.Error)
	}
}

func TestMRTR_RejectsBadRequests(t *testing.T) {
	s := statelessServer()
	for name, ire := range map[string]error{
		"empty":          NeedInput(nil),
		"unknown method": NeedInput(map[string]InputRequest{"x": {Method: "bogus"}}),
		"bad elicit":     NeedInput(map[string]InputRequest{"x": ElicitInput(ElicitationParams{})}),
		"too many": NeedInput(func() map[string]InputRequest {
			m := map[string]InputRequest{}
			for i := 0; i <= maxInputRequests; i++ {
				m[string(rune('a'+i))] = RootsInput()
			}
			return m
		}()),
	} {
		tool, _ := NewTool("t", func(context.Context, []byte) ([]byte, error) { return nil, ire })
		s2 := statelessServer()
		_ = s2.RegisterTool(tool)
		p := metaParams(v2026, map[string]any{"elicitation": map[string]any{}, "roots": map[string]any{}}, nil)
		p["name"] = "t"
		if resp := call(t, s2, "tools/call", p); resp.Error == nil {
			t.Errorf("%s: want an error, got %+v", name, resp.Result)
		}
	}
	_ = s
}

func TestMRTR_PromptsAndResources(t *testing.T) {
	s := statelessServer()
	p, _ := NewPrompt("ask", func(ctx context.Context, _ map[string]string) ([]PromptMessage, error) {
		if _, ok, _ := InputResponseFor[ElicitationResult](ctx, "q"); !ok {
			return nil, NeedInput(map[string]InputRequest{"q": confirmElicit()})
		}
		return []PromptMessage{{Role: "user", Content: TextContent{Text: "hi"}}}, nil
	})
	_ = s.RegisterPrompt(p)
	_ = s.RegisterResource(&Resource{URI: "file:///x", Name: "x", Handler: func(ctx context.Context, uri string) ([]ResourceContent, error) {
		if _, ok, _ := InputResponseFor[ElicitationResult](ctx, "q"); !ok {
			return nil, NeedInput(map[string]InputRequest{"q": confirmElicit()})
		}
		return []ResourceContent{{URI: uri, Text: strPtr("data")}}, nil
	}})

	answer := map[string]any{"q": map[string]any{"action": "accept", "content": map[string]any{"confirm": true}}}
	for method, params := range map[string]map[string]any{
		"prompts/get":    {"name": "ask"},
		"resources/read": {"uri": "file:///x"},
	} {
		first := metaParams(v2026, elicitCaps, nil)
		for k, v := range params {
			first[k] = v
		}
		if got := mrtrResult(t, call(t, s, method, first))["resultType"]; got != "input_required" {
			t.Errorf("%s: first resultType = %v", method, got)
		}
		retry := metaParams(v2026, elicitCaps, nil)
		for k, v := range params {
			retry[k] = v
		}
		retry["inputResponses"] = answer
		if got := mrtrResult(t, call(t, s, method, retry))["resultType"]; got != "complete" {
			t.Errorf("%s: retry resultType = %v", method, got)
		}
	}
}

func TestMRTR_LegacyFulfilsInProcess(t *testing.T) {
	s := NewServer("t", "1")
	s.initialized.Store(true)
	s.clientCaps.Elicitation = &ElicitationCapability{}
	var runs int
	confirmTool(t, s, &runs)

	var asked []string
	sender := RequestSender(func(_ context.Context, method string, _ any) (*JSONRPCResponse, error) {
		asked = append(asked, method)
		return &JSONRPCResponse{JSONRPC: "2.0", ID: "1", Result: ElicitationResult{
			Action: ElicitActionAccept, Content: map[string]any{"confirm": true},
		}}, nil
	})
	ctx := WithRequestSender(context.Background(), sender)
	resp, err := s.HandleMessage(ctx, jsonrpcReq(1, "tools/call", map[string]any{"name": "delete"}))
	if err != nil || resp.Error != nil {
		t.Fatalf("%v %+v", err, resp)
	}
	b, _ := json.Marshal(resp.Result)
	if !strings.Contains(string(b), "deleted") || runs != 2 || len(asked) != 1 || asked[0] != "elicitation/create" {
		t.Fatalf("result %s, runs %d, asked %v", b, runs, asked)
	}
}

func TestMRTR_LegacyWithoutCapabilityIsToolError(t *testing.T) {
	s := NewServer("t", "1")
	s.initialized.Store(true)
	confirmTool(t, s, new(int))
	resp, err := s.HandleMessage(context.Background(), jsonrpcReq(1, "tools/call", map[string]any{"name": "delete"}))
	if err != nil || resp.Error != nil {
		t.Fatalf("%v %+v", err, resp)
	}
	r, _ := resp.Result.(*CallToolResult)
	if r == nil || !r.IsError {
		t.Fatalf("want a tool error result, got %+v", resp.Result)
	}
}

func TestMRTR_LegacyRoundLimit(t *testing.T) {
	s := NewServer("t", "1")
	s.initialized.Store(true)
	s.clientCaps.Elicitation = &ElicitationCapability{}
	tool, _ := NewTool("loop", func(context.Context, []byte) ([]byte, error) {
		return nil, NeedInput(map[string]InputRequest{"q": confirmElicit()})
	})
	_ = s.RegisterTool(tool)
	sender := RequestSender(func(context.Context, string, any) (*JSONRPCResponse, error) {
		return &JSONRPCResponse{JSONRPC: "2.0", ID: "1", Result: ElicitationResult{Action: ElicitActionCancel}}, nil
	})
	resp, err := s.HandleMessage(WithRequestSender(context.Background(), sender), jsonrpcReq(1, "tools/call", map[string]any{"name": "loop"}))
	if err != nil || resp.Error != nil {
		t.Fatalf("%v %+v", err, resp)
	}
	if r, _ := resp.Result.(*CallToolResult); r == nil || !r.IsError {
		t.Fatalf("an endless input loop must end in a tool error, got %+v", resp.Result)
	}
}

func strPtr(s string) *string { return &s }

func TestWithRequestStateKey_RejectsShortKey(t *testing.T) {
	for _, key := range [][]byte{nil, []byte("short")} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("key %q: want a panic", key)
				}
			}()
			WithRequestStateKey(key)
		}()
	}
}
