package transport_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/finemcp/finemcp"
	"github.com/finemcp/finemcp/client"
	"github.com/finemcp/finemcp/client/transport/streamable"
	"github.com/finemcp/finemcp/transport"
)

const statelessVersion = "2026-07-28"

func statelessTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	s := finemcp.NewServer("test", "1.0",
		finemcp.WithSupportedVersions(statelessVersion, finemcp.HandshakeProtocolVersion))
	tool, _ := finemcp.NewTool("ping", func(_ context.Context, _ []byte) ([]byte, error) {
		return []byte("pong"), nil
	})
	if err := s.RegisterTool(tool); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(transport.StreamableHandler(s))
	t.Cleanup(ts.Close)
	return ts
}

func statelessBody(method string, params map[string]any) string {
	if params == nil {
		params = map[string]any{}
	}
	params["_meta"] = map[string]any{
		finemcp.MetaKeyProtocolVersion:    statelessVersion,
		finemcp.MetaKeyClientCapabilities: map[string]any{},
	}
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	return string(b)
}

func postWithHeaders(t *testing.T, url, body string, hdr map[string]string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func TestStreamable_StatelessNeedsNoSession(t *testing.T) {
	ts := statelessTestServer(t)
	resp, body := postWithHeaders(t, ts.URL, statelessBody("tools/list", nil),
		map[string]string{"Mcp-Method": "tools/list"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	if resp.Header.Get("Mcp-Session-Id") != "" {
		t.Error("stateless response must not set Mcp-Session-Id")
	}
	if !strings.Contains(body, `"resultType":"complete"`) || !strings.Contains(body, `"ping"`) {
		t.Errorf("unexpected body: %s", body)
	}
}

func TestStreamable_StatelessToolCallWithNameHeader(t *testing.T) {
	ts := statelessTestServer(t)
	resp, body := postWithHeaders(t, ts.URL,
		statelessBody("tools/call", map[string]any{"name": "ping"}),
		map[string]string{"Mcp-Method": "tools/call", "Mcp-Name": "ping"})
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "pong") {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
}

func TestStreamable_StatelessHeaderMismatch(t *testing.T) {
	ts := statelessTestServer(t)
	tests := map[string]struct {
		body string
		hdr  map[string]string
	}{
		"missing Mcp-Method":     {statelessBody("tools/list", nil), nil},
		"wrong Mcp-Method":       {statelessBody("tools/list", nil), map[string]string{"Mcp-Method": "prompts/list"}},
		"missing Mcp-Name":       {statelessBody("tools/call", map[string]any{"name": "ping"}), map[string]string{"Mcp-Method": "tools/call"}},
		"wrong Mcp-Name":         {statelessBody("tools/call", map[string]any{"name": "ping"}), map[string]string{"Mcp-Method": "tools/call", "Mcp-Name": "other"}},
		"wrong Mcp-Name for uri": {statelessBody("resources/read", map[string]any{"uri": "file:///a"}), map[string]string{"Mcp-Method": "resources/read", "Mcp-Name": "file:///b"}},
	}
	for name, tc := range tests {
		resp, body := postWithHeaders(t, ts.URL, tc.body, tc.hdr)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", name, resp.StatusCode)
		}
		var env struct {
			Error struct{ Code int } `json:"error"`
		}
		_ = json.Unmarshal([]byte(body), &env)
		if env.Error.Code != finemcp.ErrCodeHeaderMismatch {
			t.Errorf("%s: error code = %d, want %d (body %s)", name, env.Error.Code, finemcp.ErrCodeHeaderMismatch, body)
		}
	}
}

func TestStreamable_HandshakeClientsUnaffectedByHeaders(t *testing.T) {
	ts, _ := newStreamableServer(t)
	resp := postStreamable(t, ts.URL, "", initBody())
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Mcp-Session-Id") == "" {
		t.Fatalf("handshake flow broke: status %d, session %q", resp.StatusCode, resp.Header.Get("Mcp-Session-Id"))
	}
}

func TestStreamable_ClientEndToEnd_Stateless(t *testing.T) {
	ts := statelessTestServer(t)
	c, err := client.New(streamable.New(streamable.Config{URL: ts.URL}),
		client.Options{ProtocolVersion: statelessVersion})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), streamableTestTimeout)
	defer cancel()
	if _, err := c.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if c.NegotiatedVersion() != statelessVersion {
		t.Fatalf("negotiated %q, want %q", c.NegotiatedVersion(), statelessVersion)
	}
	tools, err := c.ListTools(ctx, finemcp.ListParams{})
	if err != nil || len(tools.Tools) != 1 {
		t.Fatalf("ListTools: %v %+v", err, tools)
	}
	res, err := c.CallTool(ctx, finemcp.CallToolParams{Name: "ping"})
	if err != nil || res.IsError {
		t.Fatalf("CallTool: %v %+v", err, res)
	}
	if err := c.Ping(ctx); err != nil {
		t.Fatalf("Ping (discover): %v", err)
	}
}

func TestStreamable_ClientDowngradesAgainstHandshakeServer(t *testing.T) {
	ts, _ := newStreamableServer(t) // supports only 2025 versions
	c, err := client.New(streamable.New(streamable.Config{URL: ts.URL}),
		client.Options{ProtocolVersion: statelessVersion})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), streamableTestTimeout)
	defer cancel()
	if _, err := c.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if c.NegotiatedVersion() != finemcp.ProtocolVersion {
		t.Fatalf("negotiated %q, want downgrade to %q", c.NegotiatedVersion(), finemcp.ProtocolVersion)
	}
	if _, err := c.ListTools(ctx, finemcp.ListParams{}); err != nil {
		t.Fatalf("ListTools after downgrade: %v", err)
	}
}

func progressServer(t *testing.T) *httptest.Server {
	t.Helper()
	s := finemcp.NewServer("test", "1.0",
		finemcp.WithSupportedVersions(statelessVersion, finemcp.HandshakeProtocolVersion))
	var srv = s
	tool, _ := finemcp.NewTool("work", func(ctx context.Context, _ []byte) ([]byte, error) {
		finemcp.ReportProgress(ctx, 1, 2)
		_ = srv.SendLogMessage(ctx, finemcp.LogLevelInfo, "w", "halfway")
		return []byte("done"), nil
	})
	if err := s.RegisterTool(tool); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(transport.StreamableHandler(s))
	t.Cleanup(ts.Close)
	return ts
}

func workBody() string {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{
		"name": "work",
		"_meta": map[string]any{
			finemcp.MetaKeyProtocolVersion:    statelessVersion,
			finemcp.MetaKeyClientCapabilities: map[string]any{},
			finemcp.MetaKeyLogLevel:           "info",
			"progressToken":                   "p1",
		},
	}})
	return string(b)
}

func TestStreamable_StatelessProgressAndLogsStreamOverSSE(t *testing.T) {
	ts := progressServer(t)
	resp, body := postWithHeaders(t, ts.URL, workBody(),
		map[string]string{"Mcp-Method": "tools/call", "Mcp-Name": "work"})
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, body %s", ct, body)
	}
	for _, want := range []string{"notifications/progress", "notifications/message", `"done"`, "resultType"} {
		if !strings.Contains(body, want) {
			t.Errorf("stream is missing %q:\n%s", want, body)
		}
	}
	if strings.LastIndex(body, "notifications/") > strings.LastIndex(body, "resultType") {
		t.Error("the final result must be the last event")
	}
}

func TestStreamable_StatelessPlainJSONWhenSSENotAccepted(t *testing.T) {
	ts := progressServer(t)
	resp, body := postWithHeaders(t, ts.URL, workBody(),
		map[string]string{"Mcp-Method": "tools/call", "Mcp-Name": "work", "Accept": "application/json"})
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type = %q", ct)
	}
	if !strings.Contains(body, `"done"`) {
		t.Errorf("body = %s", body)
	}
}

func TestStreamable_StatelessRequestWithoutNotificationsIsPlainJSON(t *testing.T) {
	ts := statelessTestServer(t)
	resp, _ := postWithHeaders(t, ts.URL, statelessBody("tools/call", map[string]any{"name": "ping"}),
		map[string]string{"Mcp-Method": "tools/call", "Mcp-Name": "ping"})
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("a request that sends no notifications must stay plain JSON, got %q", ct)
	}
}

func TestStreamable_DiscoverAdvertisesListenCapabilities(t *testing.T) {
	ts := statelessTestServer(t)
	_, out := postWithHeaders(t, ts.URL, statelessBody("server/discover", nil),
		map[string]string{"Mcp-Method": "server/discover"})
	var env struct {
		Result struct {
			Capabilities struct {
				Tools struct{ ListChanged bool }
			}
			CacheScope string
		}
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if !env.Result.Capabilities.Tools.ListChanged {
		t.Errorf("discover over Streamable HTTP must advertise tools.listChanged: %s", out)
	}
}

// Streamable HTTP mints a session per initialize, so one server must accept
// several handshake clients (not just the first).
func TestStreamable_MultipleHandshakeClients(t *testing.T) {
	s := finemcp.NewServer("test", "1.0")
	ts := httptest.NewServer(transport.StreamableHandler(s))
	t.Cleanup(ts.Close)

	seen := map[string]bool{}
	for i := 0; i < 3; i++ {
		resp := postStreamable(t, ts.URL, "", initBody())
		sid := resp.Header.Get("Mcp-Session-Id")
		var rpc finemcp.JSONRPCResponse
		if err := json.NewDecoder(resp.Body).Decode(&rpc); err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if rpc.Error != nil {
			t.Fatalf("initialize #%d failed: %v", i, rpc.Error.Message)
		}
		if sid == "" || seen[sid] {
			t.Fatalf("initialize #%d: want a fresh session ID, got %q", i, sid)
		}
		seen[sid] = true
	}
}

// After a handshake the client must send the negotiated version on every
// request (MCP 2025-06-18+), and servers of other SDKs route on it.
func TestStreamable_HandshakeClientSendsProtocolVersionHeader(t *testing.T) {
	s := finemcp.NewServer("test", "1.0")
	var mu sync.Mutex
	seen := map[string]string{}
	h := transport.StreamableHandler(s)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			var m struct{ Method string }
			_ = json.Unmarshal(body, &m)
			mu.Lock()
			seen[m.Method] = r.Header.Get("Mcp-Protocol-Version")
			mu.Unlock()
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)

	c, err := client.New(streamable.New(streamable.Config{URL: ts.URL}), client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if _, err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListTools(context.Background(), finemcp.ListParams{}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if seen["initialize"] != "" {
		t.Errorf("initialize must not carry the header, got %q", seen["initialize"])
	}
	if seen["tools/list"] != finemcp.ProtocolVersion {
		t.Errorf("tools/list sent %q, want %q", seen["tools/list"], finemcp.ProtocolVersion)
	}
}

// tasks/get, tasks/update and tasks/cancel route on Mcp-Name = params.taskId.
func TestStreamable_TasksExtensionOverHTTP(t *testing.T) {
	s := finemcp.NewServer("test", "1.0",
		finemcp.WithSupportedVersions(statelessVersion, finemcp.HandshakeProtocolVersion),
		finemcp.WithTaskStore(finemcp.NewTaskStore()))
	tool, _ := finemcp.NewTool("job", func(context.Context, []byte) ([]byte, error) {
		return []byte("over http"), nil
	}, finemcp.WithTask(finemcp.TaskPrefer))
	_ = s.RegisterTool(tool)
	var mu sync.Mutex
	names := map[string]string{}
	h := transport.StreamableHandler(s)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		names[r.Header.Get("Mcp-Method")] = r.Header.Get("Mcp-Name")
		mu.Unlock()
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)

	c, err := client.New(streamable.New(streamable.Config{URL: ts.URL}), client.Options{
		ProtocolVersion: statelessVersion, Tasks: true, TaskPollInterval: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if _, err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	res, err := c.CallTool(context.Background(), finemcp.CallToolParams{Name: "job"})
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(res.Content[0]); !strings.Contains(got, "over http") {
		t.Fatalf("result = %v", got)
	}
	mu.Lock()
	taskName := names["tasks/get"]
	mu.Unlock()
	if !strings.HasPrefix(taskName, "task-") {
		t.Errorf("tasks/get Mcp-Name = %q, want the task id", taskName)
	}

	// A request without Mcp-Name is rejected.
	body := statelessBody("tasks/get", map[string]any{"taskId": taskName})
	resp := postStreamable(t, ts.URL, "", body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("tasks/get without Mcp-Name: status %d, want 400", resp.StatusCode)
	}
	_ = resp.Body.Close()
}

// A client opens subscriptions/listen over HTTP and receives list-changed
// notifications on it; Close ends the stream.
func TestStreamable_ClientListen(t *testing.T) {
	s := finemcp.NewServer("test", "1.0", finemcp.WithSupportedVersions(statelessVersion, finemcp.HandshakeProtocolVersion))
	ts := httptest.NewServer(transport.StreamableHandler(s))
	t.Cleanup(ts.Close)

	changed := make(chan struct{}, 4)
	promptsChanged := make(chan struct{}, 4)
	c, err := client.New(streamable.New(streamable.Config{URL: ts.URL}), client.Options{
		ProtocolVersion:      statelessVersion,
		OnToolsListChanged:   func() { changed <- struct{}{} },
		OnPromptsListChanged: func() { promptsChanged <- struct{}{} },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if _, err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}

	sub, err := c.Listen(context.Background(), finemcp.SubscriptionFilter{ToolsListChanged: true})
	if err != nil {
		t.Fatal(err)
	}
	if !sub.Agreed.ToolsListChanged || sub.Agreed.PromptsListChanged {
		t.Errorf("agreed = %+v", sub.Agreed)
	}

	tool, _ := finemcp.NewTool("late", func(context.Context, []byte) ([]byte, error) { return nil, nil })
	if err := s.RegisterTool(tool); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-time.After(5 * time.Second):
		t.Fatal("no tools/list_changed on the stream")
	}

	// Prompts were not requested, so none are delivered.
	p, _ := finemcp.NewPrompt("p", func(context.Context, map[string]string) ([]finemcp.PromptMessage, error) { return nil, nil })
	_ = s.RegisterPrompt(p)
	select {
	case <-promptsChanged:
		t.Error("prompts/list_changed delivered without being requested")
	case <-time.After(200 * time.Millisecond):
	}

	if err := sub.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sub.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Done not closed after Close")
	}
	if sub.Err() != nil {
		t.Errorf("Err after Close = %v", sub.Err())
	}

	// The client keeps working, and can listen again.
	if _, err := c.ListTools(context.Background(), finemcp.ListParams{}); err != nil {
		t.Fatal(err)
	}
	again, err := c.Listen(context.Background(), finemcp.SubscriptionFilter{PromptsListChanged: true})
	if err != nil {
		t.Fatal(err)
	}
	_ = again.Close()
}

func TestClient_ListenNeedsStatelessVersion(t *testing.T) {
	s := finemcp.NewServer("test", "1.0")
	ts := httptest.NewServer(transport.StreamableHandler(s))
	t.Cleanup(ts.Close)
	c, _ := client.New(streamable.New(streamable.Config{URL: ts.URL}),
		client.Options{ProtocolVersion: finemcp.HandshakeProtocolVersion})
	t.Cleanup(func() { _ = c.Close() })
	if _, err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Listen(context.Background(), finemcp.SubscriptionFilter{ToolsListChanged: true}); err == nil {
		t.Error("Listen over the handshake protocol must fail")
	}
}
