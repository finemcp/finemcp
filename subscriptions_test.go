package finemcp

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"
)

type collector struct {
	mu   sync.Mutex
	msgs []*JSONRPCNotification
}

func (c *collector) send(n *JSONRPCNotification) {
	c.mu.Lock()
	c.msgs = append(c.msgs, n)
	c.mu.Unlock()
}

func (c *collector) methods() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.msgs))
	for i, m := range c.msgs {
		out[i] = m.Method
	}
	return out
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func listenBody(id int, filter string) []byte {
	b, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": id, "method": MethodSubscriptionsListen,
		"params": json.RawMessage(`{"notifications":` + filter + `,"_meta":{` +
			`"io.modelcontextprotocol/protocolVersion":"2026-07-28",` +
			`"io.modelcontextprotocol/clientCapabilities":{}}}`),
	})
	return b
}

func TestSubscriptionsListen_AckThenFilteredNotifications(t *testing.T) {
	s := NewServer("t", "1", WithSupportedVersions("2026-07-28", HandshakeProtocolVersion), WithResourceSubscriptions())
	col := &collector{}
	ctx, cancel := context.WithCancel(context.Background())
	ctx = WithNotificationSender(WithLongLivedRequests(ctx), col.send)

	done := make(chan *JSONRPCResponse, 1)
	go func() {
		resp, _ := s.HandleMessage(ctx, listenBody(7,
			`{"toolsListChanged":true,"resourceSubscriptions":["file:///a"]}`))
		done <- resp
	}()
	waitFor(t, "acknowledgement", func() bool { return len(col.methods()) == 1 })
	if m := col.methods()[0]; m != MethodSubscriptionsAcknowledged {
		t.Fatalf("first message = %q, want the acknowledgement", m)
	}

	s.NotifyToolsListChanged()
	s.NotifyPromptsListChanged() // not requested: filtered out
	s.NotifyRootsListChanged()   // never part of listen
	s.NotifyResourceUpdated("file:///a")
	s.NotifyResourceUpdated("file:///other") // not subscribed
	waitFor(t, "two notifications", func() bool { return len(col.methods()) >= 3 })
	time.Sleep(20 * time.Millisecond)
	got := col.methods()
	if len(got) != 3 || got[1] != methodToolsListChanged || got[2] != methodResourcesUpdated {
		t.Fatalf("notifications = %v", got)
	}
	// Every message is tagged with the subscription id (the request id).
	col.mu.Lock()
	raw, _ := json.Marshal(col.msgs[1].Params)
	col.mu.Unlock()
	var p struct {
		Meta map[string]any `json:"_meta"`
	}
	_ = json.Unmarshal(raw, &p)
	if p.Meta[metaKeySubscriptionID] != float64(7) {
		t.Errorf("_meta = %v, want subscriptionId 7", p.Meta)
	}

	cancel()
	select {
	case resp := <-done:
		if resp == nil || resp.Error != nil {
			t.Errorf("final response = %+v", resp)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("listen did not end after the context was cancelled")
	}
	s.NotifyToolsListChanged()
	time.Sleep(10 * time.Millisecond)
	if n := len(col.methods()); n != 3 {
		t.Errorf("notification delivered after the subscription ended (%d messages)", n)
	}
}

func TestSubscriptionsListen_Rejections(t *testing.T) {
	s := NewServer("t", "1", WithSupportedVersions("2026-07-28", HandshakeProtocolVersion))
	col := &collector{}
	streaming := WithNotificationSender(WithLongLivedRequests(context.Background()), col.send)

	errCode := func(ctx context.Context, body []byte) int {
		resp, err := s.HandleMessage(ctx, body)
		if err != nil || resp == nil || resp.Error == nil {
			t.Fatalf("expected an error response, got %+v (%v)", resp, err)
		}
		return resp.Error.Code
	}
	if c := errCode(context.Background(), listenBody(1, `{"toolsListChanged":true}`)); c != ErrCodeInvalidRequest {
		t.Errorf("non-streaming transport: code %d, want %d", c, ErrCodeInvalidRequest)
	}
	if c := errCode(streaming, listenBody(1, `null`)); c != ErrCodeInvalidParams {
		t.Errorf("missing notifications: code %d, want %d", c, ErrCodeInvalidParams)
	}
	legacy := []byte(`{"jsonrpc":"2.0","id":1,"method":"subscriptions/listen","params":{"notifications":{}}}`)
	// Without stateless _meta the request is a handshake-style request, which
	// the uninitialized server refuses.
	if c := errCode(streaming, legacy); c != ErrCodeInvalidRequest {
		t.Errorf("without stateless _meta: code %d, want %d", c, ErrCodeInvalidRequest)
	}
}

func TestSubscriptionsListen_ResourceSubscriptionsNeedOption(t *testing.T) {
	s := NewServer("t", "1", WithSupportedVersions("2026-07-28", HandshakeProtocolVersion)) // no WithResourceSubscriptions
	col := &collector{}
	ctx, cancel := context.WithCancel(WithNotificationSender(WithLongLivedRequests(context.Background()), col.send))
	defer cancel()
	go func() { _, _ = s.HandleMessage(ctx, listenBody(1, `{"resourceSubscriptions":["file:///a"]}`)) }()
	waitFor(t, "acknowledgement", func() bool { return len(col.methods()) == 1 })
	col.mu.Lock()
	raw, _ := json.Marshal(col.msgs[0].Params)
	col.mu.Unlock()
	var p struct {
		Notifications SubscriptionFilter `json:"notifications"`
	}
	_ = json.Unmarshal(raw, &p)
	if len(p.Notifications.ResourceSubscriptions) != 0 {
		t.Errorf("agreed filter = %+v; resource subscriptions must be omitted when disabled", p.Notifications)
	}
}

func TestIsStatelessVersion(t *testing.T) {
	for v, want := range map[string]bool{"2025-11-25": false, "2026-07-27": false, "2026-07-28": true, "2027-01-01": true} {
		if IsStatelessVersion(v) != want {
			t.Errorf("IsStatelessVersion(%q) = %v", v, !want)
		}
	}
}

func TestParamHeaderValuesAndContextHeaders(t *testing.T) {
	decls := []ParamHeader{
		{Name: "Region", Path: []string{"region"}, Type: "string"},
		{Name: "Count", Path: []string{"n"}, Type: "integer"},
		{Name: "Skip", Path: []string{"skip"}, Type: "string"},
	}
	h, err := ParamHeaderValues(decls, map[string]any{"region": "eu", "n": 5, "skip": nil})
	if err != nil {
		t.Fatal(err)
	}
	if h.Get("Mcp-Param-Region") != "eu" || h.Get("Mcp-Param-Count") != "5" || h.Get("Mcp-Param-Skip") != "" {
		t.Errorf("headers = %v", h)
	}
	if _, err := ParamHeaderValues(decls, map[string]any{"n": "five"}); err == nil {
		t.Error("a non-integer argument for an integer header must error")
	}

	ctx := WithRequestHeaders(context.Background(), h)
	if RequestHeadersFromCtx(ctx).Get("Mcp-Param-Region") != "eu" {
		t.Error("headers lost in context")
	}
	if RequestHeadersFromCtx(WithRequestHeaders(context.Background(), http.Header{})) != nil {
		t.Error("empty headers must not be stored")
	}
}

func TestAsSafeInteger(t *testing.T) {
	ok := []any{float64(3), 3, int64(3), json.Number("3")}
	for _, v := range ok {
		if n, good := asSafeInteger(v); !good || n != 3 {
			t.Errorf("asSafeInteger(%T %v) = %d, %v", v, v, n, good)
		}
	}
	bad := []any{1.5, float64(1 << 54), int64(1 << 54), json.Number("9007199254740993"), json.Number("x"), "3", nil}
	for _, v := range bad {
		if _, good := asSafeInteger(v); good {
			t.Errorf("asSafeInteger(%T %v) should be rejected", v, v)
		}
	}
}

func TestParamHeaders_AcceptsNonMapSchemas(t *testing.T) {
	raw := json.RawMessage(`{"type":"object","properties":{"r":{"type":"string","x-mcp-header":"R"}}}`)
	got, err := ParamHeaders(raw)
	if err != nil || len(got) != 1 || got[0].Name != "R" {
		t.Errorf("RawMessage schema: %+v, %v", got, err)
	}
	if got, err := ParamHeaders(make(chan int)); got != nil || err != nil {
		t.Errorf("unmarshalable schema must be ignored: %+v, %v", got, err)
	}
	if got, err := ParamHeaders("not a schema"); got != nil || err != nil {
		t.Errorf("scalar schema must be ignored: %+v, %v", got, err)
	}
}
