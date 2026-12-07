package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/finemcp/finemcp"
	"github.com/finemcp/finemcp/client"
)

const v2026 = "2026-07-28"

// inprocTransport connects a client to a real finemcp.Server in-process.
// hook may answer a request itself; return handled=false to fall through.
type inprocTransport struct {
	srv *finemcp.Server
	// dropListen swallows subscriptions/listen requests (a server that never
	// acknowledges); failListen answers them with an error.
	dropListen bool
	failListen bool
	hook       func(method string) (result any, rpcErr *finemcp.JSONRPCError, handled bool)
	initParams json.RawMessage // params of the last initialize request

	mu   sync.Mutex
	sent []json.RawMessage
	hdrs []http.Header // per sent message: headers requested via context
	in   chan []byte
}

func newInproc(srv *finemcp.Server) *inprocTransport {
	return &inprocTransport{srv: srv, in: make(chan []byte, 64)}
}

func (tr *inprocTransport) Start(context.Context) error { return nil }
func (tr *inprocTransport) Close() error                { return nil }

func (tr *inprocTransport) Receive(ctx context.Context) ([]byte, error) {
	select {
	case b := <-tr.in:
		return b, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (tr *inprocTransport) Send(ctx context.Context, data []byte) error {
	tr.mu.Lock()
	tr.sent = append(tr.sent, append(json.RawMessage(nil), data...))
	tr.hdrs = append(tr.hdrs, finemcp.RequestHeadersFromCtx(ctx))
	tr.mu.Unlock()

	var req finemcp.JSONRPCRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return err
	}
	if req.Method == finemcp.MethodInitialize {
		tr.initParams = req.Params
	}
	if req.Method == finemcp.MethodSubscriptionsListen && !req.IsNotification() && tr.dropListen {
		return nil
	}
	if req.Method == finemcp.MethodSubscriptionsListen && !req.IsNotification() && tr.failListen {
		b, _ := json.Marshal(finemcp.NewErrorResponse(req.ID, finemcp.ErrCodeInvalidRequest, "no streaming here"))
		tr.in <- b
		return nil
	}
	if req.Method == finemcp.MethodSubscriptionsListen && !req.IsNotification() {
		// A listen request holds its response open; run it beside the client.
		lctx := finemcp.WithLongLivedRequests(finemcp.WithNotificationSender(ctx, func(n *finemcp.JSONRPCNotification) {
			if b, err := json.Marshal(n); err == nil {
				tr.in <- b
			}
		}))
		go func() {
			resp, err := tr.srv.HandleMessage(lctx, data)
			if err != nil || resp == nil || lctx.Err() != nil {
				return // cancelled by the client: no result is delivered
			}
			if b, err := json.Marshal(resp); err == nil {
				tr.in <- b
			}
		}()
		return nil
	}
	var resp *finemcp.JSONRPCResponse
	if tr.hook != nil && !req.IsNotification() {
		if res, rerr, ok := tr.hook(req.Method); ok {
			resp = &finemcp.JSONRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: res, Error: rerr}
		}
	}
	if resp == nil {
		var err error
		if resp, err = tr.srv.HandleMessage(ctx, data); err != nil {
			return err
		}
	}
	if resp != nil {
		b, err := json.Marshal(resp)
		if err != nil {
			return err
		}
		tr.in <- b
	}
	return nil
}

// methods returns the methods of all requests sent so far.
func (tr *inprocTransport) methods() []string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	var out []string
	for _, raw := range tr.sent {
		var r struct{ Method string }
		_ = json.Unmarshal(raw, &r)
		out = append(out, r.Method)
	}
	return out
}

// lastParams returns the params of the last request with the given method.
func (tr *inprocTransport) lastParams(t *testing.T, method string) map[string]any {
	t.Helper()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	for i := len(tr.sent) - 1; i >= 0; i-- {
		var r struct {
			Method string
			Params map[string]any
		}
		_ = json.Unmarshal(tr.sent[i], &r)
		if r.Method == method {
			return r.Params
		}
	}
	t.Fatalf("no %s request was sent", method)
	return nil
}

func has(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

func statelessSrv() *finemcp.Server {
	return finemcp.NewServer("srv", "9.9", finemcp.WithSupportedVersions(v2026, finemcp.HandshakeProtocolVersion),
		finemcp.WithInstructions("be nice"))
}

func newStatelessClient(t *testing.T, tr client.Transport) *client.Client {
	t.Helper()
	c, err := client.New(tr, client.Options{ProtocolVersion: v2026,
		ClientInfo: finemcp.ProcessInfo{Name: "tc", Version: "1"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestStatelessClient_InitializeUsesDiscover(t *testing.T) {
	tr := newInproc(statelessSrv())
	c := newStatelessClient(t, tr)

	res, err := c.Initialize(context.Background())
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if res.ProtocolVersion != v2026 || c.NegotiatedVersion() != v2026 {
		t.Errorf("version = %q / %q", res.ProtocolVersion, c.NegotiatedVersion())
	}
	if c.ServerInfo().Name != "srv" || c.Instructions() != "be nice" {
		t.Errorf("server info = %+v, instructions = %q", c.ServerInfo(), c.Instructions())
	}
	m := tr.methods()
	if has(m, "initialize") || has(m, "notifications/initialized") {
		t.Errorf("stateless client must not run the handshake, sent %v", m)
	}
	if !has(m, "server/discover") {
		t.Errorf("sent %v, want server/discover", m)
	}
}

func TestStatelessClient_RequestsCarryMeta(t *testing.T) {
	tr := newInproc(statelessSrv())
	c := newStatelessClient(t, tr)
	if _, err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListTools(context.Background(), finemcp.ListParams{}); err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	meta, _ := tr.lastParams(t, "tools/list")["_meta"].(map[string]any)
	if meta[finemcp.MetaKeyProtocolVersion] != v2026 {
		t.Errorf("_meta = %v", meta)
	}
	if _, ok := meta[finemcp.MetaKeyClientCapabilities]; !ok {
		t.Error("_meta missing clientCapabilities")
	}
	info, _ := meta[finemcp.MetaKeyClientInfo].(map[string]any)
	if info["name"] != "tc" {
		t.Errorf("clientInfo = %v", info)
	}
}

func TestStatelessClient_PingUsesDiscover(t *testing.T) {
	tr := newInproc(statelessSrv())
	c := newStatelessClient(t, tr)
	if _, err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := c.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if has(tr.methods(), "ping") {
		t.Error("ping was removed in 2026-07-28 and must not be sent")
	}
}

func TestStatelessClient_DiscoverMethod(t *testing.T) {
	tr := newInproc(statelessSrv())
	c := newStatelessClient(t, tr)
	if _, err := c.Discover(context.Background()); !errors.Is(err, client.ErrNotInitialized) {
		t.Errorf("Discover before Initialize: %v", err)
	}
	if _, err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	d, err := c.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if d.ResultType != "complete" || !has(d.SupportedVersions, v2026) {
		t.Errorf("discover = %+v", d)
	}
}

func TestStatelessClient_FallsBackWhenDiscoverMissing(t *testing.T) {
	tr := newInproc(finemcp.NewServer("old", "1"))
	tr.hook = func(method string) (any, *finemcp.JSONRPCError, bool) {
		if method == "server/discover" {
			return nil, &finemcp.JSONRPCError{Code: finemcp.ErrCodeMethodNotFound, Message: "method not found"}, true
		}
		return nil, nil, false
	}
	c := newStatelessClient(t, tr)
	if _, err := c.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if c.NegotiatedVersion() != finemcp.HandshakeProtocolVersion {
		t.Errorf("negotiated %q, want %q", c.NegotiatedVersion(), finemcp.HandshakeProtocolVersion)
	}
	if !has(tr.methods(), "initialize") {
		t.Errorf("expected handshake fallback, sent %v", tr.methods())
	}
	if _, err := c.ListTools(context.Background(), finemcp.ListParams{}); err != nil {
		t.Fatal(err)
	}
	if _, has := tr.lastParams(t, "tools/list")["_meta"]; has {
		t.Error("a client that fell back to the handshake must not send per-request _meta")
	}
}

func TestStatelessClient_DowngradesWhenVersionUnsupported(t *testing.T) {
	// Server answers discover but lists only 2025 versions.
	tr := newInproc(finemcp.NewServer("srv", "1"))
	c := newStatelessClient(t, tr)
	if _, err := c.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if c.NegotiatedVersion() != finemcp.ProtocolVersion {
		t.Errorf("negotiated %q, want downgrade to %q", c.NegotiatedVersion(), finemcp.ProtocolVersion)
	}
}

func TestStatelessClient_InputRequiredResult(t *testing.T) {
	tr := newInproc(statelessSrv())
	tr.hook = func(method string) (any, *finemcp.JSONRPCError, bool) {
		if method == "tools/call" {
			return map[string]any{"resultType": "input_required", "inputRequests": map[string]any{}}, nil, true
		}
		return nil, nil, false
	}
	c := newStatelessClient(t, tr)
	if _, err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, err := c.CallTool(context.Background(), finemcp.CallToolParams{Name: "x"})
	if !errors.Is(err, client.ErrInputRequired) {
		t.Fatalf("err = %v, want ErrInputRequired", err)
	}
}

func TestClient_HandshakeVersionUnchanged(t *testing.T) {
	tr := newInproc(finemcp.NewServer("srv", "1"))
	c, err := client.New(tr, client.Options{ProtocolVersion: finemcp.HandshakeProtocolVersion})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	if has(tr.methods(), "server/discover") {
		t.Error("a client pinned to a handshake version must not discover")
	}
	if err := c.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !has(tr.methods(), "ping") {
		t.Error("handshake client should still send ping")
	}
}

func TestStatelessClient_SetLogLevelTravelsInMeta(t *testing.T) {
	tr := newInproc(statelessSrv())
	c := newStatelessClient(t, tr)
	if _, err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := c.SetLogLevel(context.Background(), finemcp.LogLevelWarning); err != nil {
		t.Fatalf("SetLogLevel: %v", err)
	}
	if has(tr.methods(), "logging/setLevel") {
		t.Error("logging/setLevel was removed in 2026-07-28 and must not be sent")
	}
	if _, err := c.ListTools(context.Background(), finemcp.ListParams{}); err != nil {
		t.Fatal(err)
	}
	meta, _ := tr.lastParams(t, "tools/list")["_meta"].(map[string]any)
	if meta[finemcp.MetaKeyLogLevel] != "warning" {
		t.Errorf("_meta = %v", meta)
	}
}

func TestStatelessClient_OptionsLogLevel(t *testing.T) {
	tr := newInproc(statelessSrv())
	c, err := client.New(tr, client.Options{ProtocolVersion: v2026, LogLevel: finemcp.LogLevelInfo})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListTools(context.Background(), finemcp.ListParams{}); err != nil {
		t.Fatal(err)
	}
	meta, _ := tr.lastParams(t, "tools/list")["_meta"].(map[string]any)
	if meta[finemcp.MetaKeyLogLevel] != "info" {
		t.Errorf("_meta = %v", meta)
	}
}

// dropTransport wraps inprocTransport so a test can simulate a lost connection.
type dropTransport struct {
	*inprocTransport
	drop chan error
}

func (d *dropTransport) Receive(ctx context.Context) ([]byte, error) {
	select {
	case b := <-d.in:
		return b, nil
	case err := <-d.drop:
		return nil, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestStatelessClient_ReconnectRediscovers(t *testing.T) {
	tr := &dropTransport{inprocTransport: newInproc(statelessSrv()), drop: make(chan error, 1)}
	reconnected := make(chan struct{}, 1)
	c, err := client.New(tr, client.Options{
		ProtocolVersion: v2026,
		Reconnect: &client.ReconnectConfig{
			Enabled:       true,
			MaxRetries:    3,
			Strategy:      client.NoBackoff(),
			OnReconnected: func() { reconnected <- struct{}{} },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	ctx := context.Background()
	if _, err := c.Initialize(ctx); err != nil {
		t.Fatal(err)
	}

	tr.drop <- io.ErrUnexpectedEOF
	select {
	case <-reconnected:
	case <-time.After(5 * time.Second):
		t.Fatal("client did not reconnect")
	}

	discovers := 0
	for _, m := range tr.methods() {
		switch m {
		case "server/discover":
			discovers++
		case "initialize":
			t.Error("a stateless client must not run the initialize handshake on reconnect")
		}
	}
	if discovers != 2 {
		t.Errorf("server/discover sent %d times, want 2 (initial + reconnect)", discovers)
	}
	if _, err := c.ListTools(ctx, finemcp.ListParams{}); err != nil {
		t.Fatalf("ListTools after reconnect: %v", err)
	}
	if c.NegotiatedVersion() != v2026 {
		t.Errorf("version after reconnect = %q", c.NegotiatedVersion())
	}
}

func TestStatelessClient_NotificationsCarryMeta(t *testing.T) {
	tr := newInproc(statelessSrv())
	c := newStatelessClient(t, tr)
	if _, err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := c.Notify(context.Background(), "notifications/custom", map[string]any{"k": "v"}); err != nil {
		t.Fatal(err)
	}
	p := tr.lastParams(t, "notifications/custom")
	meta, _ := p["_meta"].(map[string]any)
	if meta[finemcp.MetaKeyProtocolVersion] != v2026 {
		t.Errorf("notification _meta = %v, want protocolVersion %s", meta, v2026)
	}
	if p["k"] != "v" {
		t.Errorf("notification params were not preserved: %v", p)
	}
}

var headerToolSchema = map[string]any{"type": "object", "properties": map[string]any{
	"region": map[string]any{"type": "string", "x-mcp-header": "Region"},
}}

func headerSrv(t *testing.T) *finemcp.Server {
	t.Helper()
	s := statelessSrv()
	tool, _ := finemcp.NewTool("deploy", func(_ context.Context, _ []byte) ([]byte, error) {
		return []byte("ok"), nil
	}, finemcp.WithInputSchema(headerToolSchema))
	if err := s.RegisterTool(tool); err != nil {
		t.Fatal(err)
	}
	return s
}

// headersOf returns the context headers of the last sent message for method.
func (tr *inprocTransport) headersOf(method string) http.Header {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	for i := len(tr.sent) - 1; i >= 0; i-- {
		var r struct{ Method string }
		_ = json.Unmarshal(tr.sent[i], &r)
		if r.Method == method {
			return tr.hdrs[i]
		}
	}
	return nil
}

func TestStatelessClient_CallToolSendsParamHeaders(t *testing.T) {
	tr := newInproc(headerSrv(t))
	c := newStatelessClient(t, tr)
	ctx := context.Background()
	if _, err := c.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListTools(ctx, finemcp.ListParams{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CallTool(ctx, finemcp.CallToolParams{Name: "deploy", Arguments: json.RawMessage(`{"region":"eu"}`)}); err != nil {
		t.Fatal(err)
	}
	if got := tr.headersOf("tools/call").Get("Mcp-Param-Region"); got != "eu" {
		t.Errorf("Mcp-Param-Region = %q, want eu", got)
	}
	// A bad argument type is reported before anything is sent.
	if _, err := c.CallTool(ctx, finemcp.CallToolParams{Name: "deploy", Arguments: json.RawMessage(`{"region":5}`)}); err == nil {
		t.Error("a non-string argument for a string header must fail")
	}
}

func TestStatelessClient_CallToolRetriesOnHeaderMismatch(t *testing.T) {
	tr := newInproc(headerSrv(t))
	failed := false
	tr.hook = func(method string) (any, *finemcp.JSONRPCError, bool) {
		if method == "tools/call" && !failed {
			failed = true
			return nil, &finemcp.JSONRPCError{Code: finemcp.ErrCodeHeaderMismatch, Message: "stale"}, true
		}
		return nil, nil, false
	}
	c := newStatelessClient(t, tr)
	ctx := context.Background()
	if _, err := c.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CallTool(ctx, finemcp.CallToolParams{Name: "deploy", Arguments: json.RawMessage(`{"region":"eu"}`)}); err != nil {
		t.Fatalf("expected a retry after HeaderMismatch: %v", err)
	}
	m := tr.methods()
	calls, lists := 0, 0
	for _, x := range m {
		switch x {
		case "tools/call":
			calls++
		case "tools/list":
			lists++
		}
	}
	if calls != 2 || lists < 1 {
		t.Errorf("sent %v; want 2 tools/call and a tools/list refresh", m)
	}
}

func TestStatelessClient_HeaderMismatchTwiceIsReported(t *testing.T) {
	tr := newInproc(headerSrv(t))
	tr.hook = func(method string) (any, *finemcp.JSONRPCError, bool) {
		if method == "tools/call" {
			return nil, &finemcp.JSONRPCError{Code: finemcp.ErrCodeHeaderMismatch, Message: "still wrong"}, true
		}
		return nil, nil, false
	}
	c := newStatelessClient(t, tr)
	if _, err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, err := c.CallTool(context.Background(), finemcp.CallToolParams{Name: "deploy", Arguments: json.RawMessage(`{"region":"eu"}`)})
	var re *client.ResponseError
	if !errors.As(err, &re) || re.Code != finemcp.ErrCodeHeaderMismatch {
		t.Errorf("err = %v, want the HeaderMismatch error after one retry", err)
	}
}

func TestStatelessClient_ListToolsDropsInvalidAndPrunes(t *testing.T) {
	tr := newInproc(statelessSrv())
	tools := []any{
		map[string]any{"name": "good", "inputSchema": headerToolSchema},
		map[string]any{"name": "bad", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"n": map[string]any{"type": "number", "x-mcp-header": "N"}}}},
	}
	tr.hook = func(method string) (any, *finemcp.JSONRPCError, bool) {
		if method == "tools/list" {
			return map[string]any{"resultType": "complete", "tools": tools}, nil, true
		}
		return nil, nil, false
	}
	c := newStatelessClient(t, tr)
	ctx := context.Background()
	if _, err := c.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	res, err := c.ListTools(ctx, finemcp.ListParams{})
	if err != nil || len(res.Tools) != 1 || res.Tools[0].Name != "good" {
		t.Fatalf("tools = %+v, err %v", res.Tools, err)
	}
	// "good" disappears from the server: its declarations must be forgotten.
	tools = nil
	if res, err = c.ListTools(ctx, finemcp.ListParams{}); err != nil || len(res.Tools) != 0 {
		t.Fatalf("tools = %+v, err %v", res.Tools, err)
	}
}

// A default client speaks 2026-07-28: it discovers instead of initializing.
func TestClient_DefaultUsesStatelessProtocol(t *testing.T) {
	tr := newInproc(finemcp.NewServer("srv", "1"))
	c, err := client.New(tr, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.NegotiatedVersion() != v2026 {
		t.Errorf("negotiated %q, want %q", c.NegotiatedVersion(), v2026)
	}
	if has(tr.methods(), "initialize") {
		t.Errorf("default client must not run the handshake against a stateless server, sent %v", tr.methods())
	}
}

// Against a server without server/discover the fallback asks for the newest
// handshake version, never the stateless one.
func TestClient_FallbackInitializeAsksForHandshakeVersion(t *testing.T) {
	tr := newInproc(finemcp.NewServer("old", "1"))
	tr.hook = func(method string) (any, *finemcp.JSONRPCError, bool) {
		if method == "server/discover" {
			return nil, &finemcp.JSONRPCError{Code: finemcp.ErrCodeMethodNotFound, Message: "method not found"}, true
		}
		return nil, nil, false
	}
	c, err := client.New(tr, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	var p finemcp.InitializeParams
	if err := json.Unmarshal(tr.initParams, &p); err != nil {
		t.Fatal(err)
	}
	if p.ProtocolVersion != finemcp.HandshakeProtocolVersion {
		t.Errorf("initialize asked for %q, want %q", p.ProtocolVersion, finemcp.HandshakeProtocolVersion)
	}
}

// resources/subscribe does not exist on 2026-07-28: say so instead of sending
// a request that fails with method-not-found.
func TestClient_SubscribeResourceNeedsHandshake(t *testing.T) {
	tr := newInproc(finemcp.NewServer("srv", "1"))
	c, err := client.New(tr, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	for name, fn := range map[string]func(context.Context, finemcp.SubscribeParams) error{
		"subscribe":   c.SubscribeResource,
		"unsubscribe": c.UnsubscribeResource,
	} {
		err := fn(context.Background(), finemcp.SubscribeParams{URI: "file:///x"})
		if !errors.Is(err, client.ErrSubscribeStateless) {
			t.Errorf("%s: want an error pointing at Listen, got %v", name, err)
		}
		if has(tr.methods(), "resources/"+name) {
			t.Errorf("%s: request must not be sent", name)
		}
	}
}

// When discovery fails and the handshake fails too, the discover failure
// stays visible: an auth or outage error must not be hidden by the fallback.
func TestClient_InitializeErrorKeepsDiscoverCause(t *testing.T) {
	tr := newInproc(finemcp.NewServer("srv", "1"))
	tr.hook = func(method string) (any, *finemcp.JSONRPCError, bool) {
		switch method {
		case "server/discover":
			return nil, &finemcp.JSONRPCError{Code: -32000, Message: "gateway says no"}, true
		case "initialize":
			return nil, &finemcp.JSONRPCError{Code: -32001, Message: "still no"}, true
		}
		return nil, nil, false
	}
	c, err := client.New(tr, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, err = c.Initialize(context.Background())
	if err == nil || !strings.Contains(err.Error(), "still no") || !strings.Contains(err.Error(), "gateway says no") {
		t.Fatalf("want both failures in the error, got %v", err)
	}
}

type handshakeOnlyTransport struct{ *inprocTransport }

func (handshakeOnlyTransport) HandshakeOnly() bool { return true }

// A transport that cannot carry 2026-07-28 keeps a default client on the
// handshake; an explicit ProtocolVersion still wins.
func TestClient_HandshakeOnlyTransportDefaultsToHandshake(t *testing.T) {
	inproc := newInproc(finemcp.NewServer("srv", "1"))
	c, err := client.New(handshakeOnlyTransport{inproc}, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	if has(inproc.methods(), "server/discover") || c.NegotiatedVersion() != finemcp.HandshakeProtocolVersion {
		t.Errorf("want handshake, sent %v, negotiated %q", inproc.methods(), c.NegotiatedVersion())
	}
}

// The discover failure behind a failed handshake stays inspectable.
func TestClient_InitializeErrorWrapsDiscoverCause(t *testing.T) {
	tr := newInproc(finemcp.NewServer("srv", "1"))
	tr.hook = func(method string) (any, *finemcp.JSONRPCError, bool) {
		switch method {
		case "server/discover":
			return nil, &finemcp.JSONRPCError{Code: 4031, Message: "forbidden"}, true
		case "initialize":
			return nil, &finemcp.JSONRPCError{Code: -32001, Message: "no"}, true
		}
		return nil, nil, false
	}
	c, err := client.New(tr, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, err = c.Initialize(context.Background())
	if !hasResponseCode(err, 4031) {
		t.Fatalf("discover's *ResponseError (4031) not reachable in %v", err)
	}
}

// hasResponseCode walks an error tree for a *client.ResponseError with code.
func hasResponseCode(err error, code int) bool {
	if err == nil {
		return false
	}
	if r, ok := err.(*client.ResponseError); ok && r.Code == code {
		return true
	}
	switch u := err.(type) {
	case interface{ Unwrap() []error }:
		for _, e := range u.Unwrap() {
			if hasResponseCode(e, code) {
				return true
			}
		}
	case interface{ Unwrap() error }:
		return hasResponseCode(u.Unwrap(), code)
	}
	return false
}
