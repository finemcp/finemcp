package finemcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

const v2026 = "2026-07-28"

func statelessServer() *Server {
	return NewServer("test", "1.0",
		WithSupportedVersions(v2026, HandshakeProtocolVersion))
}

func metaParams(version any, caps any, extra map[string]any) map[string]any {
	m := map[string]any{}
	if version != nil {
		m[MetaKeyProtocolVersion] = version
	}
	if caps != nil {
		m[MetaKeyClientCapabilities] = caps
	}
	return map[string]any{"_meta": m}
}

func call(t *testing.T, s *Server, method string, params any) *JSONRPCResponse {
	t.Helper()
	resp, err := s.HandleMessage(context.Background(), jsonrpcReq(1, method, params))
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	return resp
}

func TestRequestMeta_StatelessRequestNeedsNoInitialize(t *testing.T) {
	s := statelessServer()
	resp := call(t, s, "tools/list", metaParams(v2026, map[string]any{}, nil))
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	if s.initialized.Load() {
		t.Error("stateless request must not initialize the server")
	}
}

func TestRequestMeta_WithoutMetaStillRequiresInitialize(t *testing.T) {
	resp := call(t, statelessServer(), "tools/list", nil)
	if resp.Error == nil || resp.Error.Code != ErrCodeInvalidRequest {
		t.Fatalf("want not-initialized error, got %+v", resp.Error)
	}
}

func TestRequestMeta_UnsupportedVersion(t *testing.T) {
	s := NewServer("test", "1.0", WithSupportedVersions(HandshakeProtocolVersion)) // no 2026-07-28
	resp := call(t, s, "tools/list", metaParams(v2026, map[string]any{}, nil))
	if resp.Error == nil || resp.Error.Code != ErrCodeUnsupportedProtocolVersion {
		t.Fatalf("want -32022, got %+v", resp.Error)
	}
	data, _ := json.Marshal(resp.Error.Data)
	var d struct {
		Supported []string `json:"supported"`
		Requested string   `json:"requested"`
	}
	if err := json.Unmarshal(data, &d); err != nil {
		t.Fatal(err)
	}
	if d.Requested != v2026 || len(d.Supported) == 0 {
		t.Errorf("error data = %s", data)
	}
	if s.initialized.Load() {
		t.Error("rejected request must not initialize the server")
	}
}

func TestRequestMeta_UnsupportedVersionRejectedEvenWhenInitialized(t *testing.T) {
	s := initServer(t)
	resp := call(t, s, "tools/list", metaParams("1999-01-01", map[string]any{}, nil))
	if resp.Error == nil || resp.Error.Code != ErrCodeUnsupportedProtocolVersion {
		t.Fatalf("want -32022, got %+v", resp.Error)
	}
}

func TestRequestMeta_DiscoverExemptFromVersionCheck(t *testing.T) {
	s := NewServer("test", "1.0")
	resp := call(t, s, "server/discover", metaParams(v2026, nil, nil))
	if resp.Error != nil {
		t.Fatalf("discover must work as a probe, got %+v", resp.Error)
	}
}

func TestRequestMeta_StatelessVersionRequiresCapabilities(t *testing.T) {
	resp := call(t, statelessServer(), "tools/list", metaParams(v2026, nil, nil))
	if resp.Error == nil || resp.Error.Code != ErrCodeInvalidParams {
		t.Fatalf("want -32602, got %+v", resp.Error)
	}
}

func TestRequestMeta_MalformedValues(t *testing.T) {
	s := statelessServer()
	for name, p := range map[string]any{
		"version not string": metaParams(42, map[string]any{}, nil),
		"empty version":      metaParams("", map[string]any{}, nil),
		"caps not object":    metaParams(v2026, "nope", nil),
	} {
		resp := call(t, s, "tools/list", p)
		if resp.Error == nil || resp.Error.Code != ErrCodeInvalidParams {
			t.Errorf("%s: want -32602, got %+v", name, resp.Error)
		}
	}
}

func TestRequestMeta_ExposedToHandlers(t *testing.T) {
	s := statelessServer()
	var got *RequestMeta
	tool, err := NewTool("probe", func(ctx context.Context, _ []byte) ([]byte, error) {
		got = RequestMetaFromCtx(ctx)
		return []byte(`"ok"`), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterTool(tool); err != nil {
		t.Fatal(err)
	}
	params := map[string]any{
		"name": "probe",
		"_meta": map[string]any{
			MetaKeyProtocolVersion:    v2026,
			MetaKeyClientCapabilities: map[string]any{"sampling": map[string]any{}},
			MetaKeyClientInfo:         map[string]any{"name": "c", "version": "9"},
		},
	}
	if resp := call(t, s, "tools/call", params); resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	if got == nil || got.ProtocolVersion != v2026 {
		t.Fatalf("RequestMeta = %+v", got)
	}
	if got.ClientCapabilities.Sampling == nil {
		t.Error("sampling capability lost")
	}
	if got.ClientInfo == nil || got.ClientInfo.Name != "c" {
		t.Errorf("clientInfo = %+v", got.ClientInfo)
	}
}

func TestRequestMeta_DoesNotMutateServerState(t *testing.T) {
	s := statelessServer()
	call(t, s, "tools/list", metaParams(v2026, map[string]any{"sampling": map[string]any{}}, nil))
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.clientCaps.Sampling != nil || s.negotiatedVersion != "" {
		t.Error("per-request metadata leaked into server-wide state")
	}
}

func TestRequestMeta_OlderVersionInMetaUsesHandshake(t *testing.T) {
	s := statelessServer()
	resp := call(t, s, "tools/list", metaParams(HandshakeProtocolVersion, nil, nil))
	if resp.Error == nil || resp.Error.Code != ErrCodeInvalidRequest {
		t.Fatalf("2025 version in _meta must still need initialize, got %+v", resp.Error)
	}
}

func resultMap(t *testing.T, resp *JSONRPCResponse) map[string]json.RawMessage {
	t.Helper()
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	b, err := json.Marshal(resp.Result)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestResultDecoration_CacheableMethods(t *testing.T) {
	s := NewServer("test", "1.0",
		WithSupportedVersions(v2026, HandshakeProtocolVersion), WithCacheTTL(30*time.Second))
	p := metaParams(v2026, map[string]any{}, nil)
	for _, method := range []string{"tools/list", "prompts/list", "resources/list", "resources/templates/list"} {
		m := resultMap(t, call(t, s, method, p))
		if string(m["resultType"]) != `"complete"` {
			t.Errorf("%s: resultType = %s", method, m["resultType"])
		}
		if string(m["ttlMs"]) != "30000" {
			t.Errorf("%s: ttlMs = %s", method, m["ttlMs"])
		}
		if string(m["cacheScope"]) != `"public"` {
			t.Errorf("%s: cacheScope = %s", method, m["cacheScope"])
		}
	}
}

func TestResultDecoration_ResourcesRead(t *testing.T) {
	s := NewServer("test", "1.0", WithSupportedVersions(v2026, HandshakeProtocolVersion))
	r, err := NewResource("file:///a.txt", "a", func(ctx context.Context, uri string) ([]ResourceContent, error) {
		text := "hi"
		return []ResourceContent{{URI: uri, Text: &text}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterResource(r); err != nil {
		t.Fatal(err)
	}
	p := metaParams(v2026, map[string]any{}, nil)
	p["uri"] = "file:///a.txt"
	m := resultMap(t, call(t, s, "resources/read", p))
	for _, k := range []string{"resultType", "ttlMs", "cacheScope"} {
		if _, ok := m[k]; !ok {
			t.Errorf("resources/read missing %s", k)
		}
	}
}

func TestResultDecoration_NonCacheableOnlyGetsResultType(t *testing.T) {
	s := NewServer("test", "1.0", WithSupportedVersions(v2026, HandshakeProtocolVersion))
	tool, _ := NewTool("echo", func(ctx context.Context, _ []byte) ([]byte, error) { return []byte(`"x"`), nil })
	_ = s.RegisterTool(tool)
	p := metaParams(v2026, map[string]any{}, nil)
	p["name"] = "echo"
	m := resultMap(t, call(t, s, "tools/call", p))
	if string(m["resultType"]) != `"complete"` {
		t.Errorf("resultType = %s", m["resultType"])
	}
	if _, ok := m["ttlMs"]; ok {
		t.Error("tools/call must not carry ttlMs")
	}
}

func TestResultDecoration_NotAppliedToHandshakeClients(t *testing.T) {
	s := initServer(t)
	m := resultMap(t, call(t, s, "tools/list", nil))
	for _, k := range []string{"resultType", "ttlMs", "cacheScope"} {
		if _, ok := m[k]; ok {
			t.Errorf("2025 client got 2026-only field %q", k)
		}
	}
}

func TestResultDecoration_ErrorsUntouched(t *testing.T) {
	s := NewServer("test", "1.0", WithSupportedVersions(v2026, HandshakeProtocolVersion))
	p := metaParams(v2026, map[string]any{}, nil)
	p["name"] = "missing"
	resp := call(t, s, "tools/call", p)
	if resp.Error == nil || resp.Result != nil {
		t.Fatalf("want plain error, got %+v", resp)
	}
}

func TestResultDecoration_PrivateScopeWhenAuthConfigured(t *testing.T) {
	s := NewServer("test", "1.0", WithSupportedVersions(v2026, HandshakeProtocolVersion))
	s.SetAuthChecker(func(ctx context.Context) error { return nil })
	m := resultMap(t, call(t, s, "tools/list", metaParams(v2026, map[string]any{}, nil)))
	if string(m["cacheScope"]) != `"private"` {
		t.Errorf("cacheScope = %s, want private", m["cacheScope"])
	}
}

func TestResultDecoration_ServerInfoInMeta(t *testing.T) {
	s := NewServer("srv", "3.1", WithSupportedVersions(v2026, HandshakeProtocolVersion))
	m := resultMap(t, call(t, s, "tools/list", metaParams(v2026, map[string]any{}, nil)))
	var meta map[string]struct{ Name, Version string }
	if err := json.Unmarshal(m["_meta"], &meta); err != nil {
		t.Fatalf("_meta: %v (%s)", err, m["_meta"])
	}
	if got := meta[MetaKeyServerInfo]; got.Name != "srv" || got.Version != "3.1" {
		t.Errorf("serverInfo = %+v", got)
	}
}

func TestResultDecoration_ServerInfoKeepsHandlerMeta(t *testing.T) {
	s := NewServer("srv", "1", WithSupportedVersions(v2026, HandshakeProtocolVersion))
	tool, _ := NewTool("t", func(ctx context.Context, _ []byte) ([]byte, error) {
		SetResponseMeta(ctx, "custom", "yes")
		return []byte(`"x"`), nil
	})
	_ = s.RegisterTool(tool)
	p := metaParams(v2026, map[string]any{}, nil)
	p["name"] = "t"
	m := resultMap(t, call(t, s, "tools/call", p))
	var meta map[string]any
	_ = json.Unmarshal(m["_meta"], &meta)
	if meta["custom"] != "yes" {
		t.Errorf("handler _meta lost: %v", meta)
	}
	if _, ok := meta[MetaKeyServerInfo]; !ok {
		t.Errorf("serverInfo missing: %v", meta)
	}
}

func TestRequestMeta_PingAndSetLevelRemovedForStatelessOnly(t *testing.T) {
	s := statelessServer()
	for _, method := range []string{"ping", "logging/setLevel"} {
		p := metaParams(v2026, map[string]any{}, nil)
		p["level"] = "info"
		resp := call(t, s, method, p)
		if resp.Error == nil || resp.Error.Code != ErrCodeMethodNotFound {
			t.Errorf("%s (stateless): want -32601, got %+v", method, resp.Error)
		}
	}
	// A handshake client on the same server still has both.
	init := call(t, s, "initialize", map[string]any{
		"protocolVersion": ProtocolVersion, "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "c", "version": "1"},
	})
	if init.Error != nil {
		t.Fatal(init.Error)
	}
	if resp := call(t, s, "ping", nil); resp.Error != nil {
		t.Errorf("ping for handshake client: %+v", resp.Error)
	}
}

func TestRequestMeta_InvalidLogLevel(t *testing.T) {
	p := metaParams(v2026, map[string]any{}, nil)
	p["_meta"].(map[string]any)[MetaKeyLogLevel] = "loud"
	resp := call(t, statelessServer(), "tools/list", p)
	if resp.Error == nil || resp.Error.Code != ErrCodeInvalidParams {
		t.Fatalf("want -32602, got %+v", resp.Error)
	}
}

func TestSendLogMessage_PerRequestLevel(t *testing.T) {
	s := statelessServer()
	tool, _ := NewTool("log", func(ctx context.Context, _ []byte) ([]byte, error) {
		for _, l := range []LogLevel{LogLevelDebug, LogLevelWarning, LogLevelError} {
			if err := s.SendLogMessage(ctx, l, "t", "msg-"+string(l)); err != nil {
				return nil, err
			}
		}
		return []byte(`"ok"`), nil
	})
	_ = s.RegisterTool(tool)

	run := func(level any) []LogLevel {
		var got []LogLevel
		ctx := WithNotificationSender(context.Background(), func(n *JSONRPCNotification) {
			if n.Method == "notifications/message" {
				got = append(got, n.Params.(LogMessageParams).Level)
			}
		})
		p := metaParams(v2026, map[string]any{}, nil)
		p["name"] = "log"
		if level != nil {
			p["_meta"].(map[string]any)[MetaKeyLogLevel] = level
		}
		resp, err := s.HandleMessage(ctx, jsonrpcReq(1, "tools/call", p))
		if err != nil || resp.Error != nil {
			t.Fatalf("call: %v %+v", err, resp)
		}
		return got
	}

	if got := run(nil); len(got) != 0 {
		t.Errorf("no logLevel: want no log messages, got %v", got)
	}
	if got := run("warning"); len(got) != 2 || got[0] != LogLevelWarning || got[1] != LogLevelError {
		t.Errorf("warning: got %v", got)
	}
	if got := run("debug"); len(got) != 3 {
		t.Errorf("debug: got %v", got)
	}
}

func TestToolInfo_OutputSchema(t *testing.T) {
	s := NewServer("test", "1.0")
	out := map[string]any{"type": "object", "properties": map[string]any{"n": map[string]any{"type": "integer"}}}
	withOut, _ := NewTool("a", func(context.Context, []byte) ([]byte, error) { return []byte(`"x"`), nil }, WithOutputSchema(out))
	plain, _ := NewTool("b", func(context.Context, []byte) ([]byte, error) { return []byte(`"x"`), nil })
	_ = s.RegisterTool(withOut)
	_ = s.RegisterTool(plain)

	if got := toolToInfo(withOut); got.OutputSchema == nil {
		t.Error("outputSchema not advertised")
	}
	b, _ := json.Marshal(toolToInfo(plain))
	if strings.Contains(string(b), "outputSchema") {
		t.Errorf("tool without outputSchema must omit the field: %s", b)
	}
}

func TestStatelessCapabilitiesGateSamplingAndElicitation(t *testing.T) {
	var samplingErr, elicitErr error
	s := NewServer("t", "1", WithSupportedVersions("2026-07-28", HandshakeProtocolVersion))
	tool, _ := NewTool("probe", func(ctx context.Context, _ []byte) ([]byte, error) {
		_, samplingErr = s.CreateMessage(ctx, CreateMessageParams{})
		_, elicitErr = s.ElicitUser(ctx, ElicitationParams{Message: "m"})
		return []byte("ok"), nil
	})
	if err := s.RegisterTool(tool); err != nil {
		t.Fatal(err)
	}
	call := func(caps string) {
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"probe","_meta":{` +
			`"io.modelcontextprotocol/protocolVersion":"2026-07-28",` +
			`"io.modelcontextprotocol/clientCapabilities":` + caps + `}}}`
		if _, err := s.HandleMessage(context.Background(), []byte(body)); err != nil {
			t.Fatal(err)
		}
	}

	// No initialize ever ran: a stateless request must be judged by its own
	// capabilities, not rejected as "not initialized".
	call(`{}`)
	if !errors.Is(samplingErr, errSamplingNotSupported) || !errors.Is(elicitErr, errElicitationNotSupported) {
		t.Errorf("without capabilities: sampling=%v elicitation=%v", samplingErr, elicitErr)
	}
	call(`{"sampling":{},"elicitation":{}}`)
	if errors.Is(samplingErr, errNotInitializedYet) || errors.Is(samplingErr, errSamplingNotSupported) ||
		errors.Is(elicitErr, errNotInitializedYet) || errors.Is(elicitErr, errElicitationNotSupported) {
		t.Errorf("with capabilities the gate must pass: sampling=%v elicitation=%v", samplingErr, elicitErr)
	}
}

func TestStatelessRequestsAreNotTrackedByID(t *testing.T) {
	s := NewServer("t", "1", WithSupportedVersions("2026-07-28", HandshakeProtocolVersion))
	var during int
	tool, _ := NewTool("probe", func(_ context.Context, _ []byte) ([]byte, error) {
		s.requestsMu.Lock()
		during = len(s.requests)
		s.requestsMu.Unlock()
		return []byte("ok"), nil
	})
	if err := s.RegisterTool(tool); err != nil {
		t.Fatal(err)
	}
	body := `{"jsonrpc":"2.0","id":"c-1","method":"tools/call","params":{"name":"probe","_meta":{` +
		`"io.modelcontextprotocol/protocolVersion":"2026-07-28",` +
		`"io.modelcontextprotocol/clientCapabilities":{}}}}`
	if _, err := s.HandleMessage(context.Background(), []byte(body)); err != nil {
		t.Fatal(err)
	}
	if during != 0 {
		t.Errorf("a stateless request was tracked by its client-chosen id (%d tracked); ids from different clients collide", during)
	}
}
