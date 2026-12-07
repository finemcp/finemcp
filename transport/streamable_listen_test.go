package transport_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/finemcp/finemcp"
	"github.com/finemcp/finemcp/transport"
)

type listenEvent struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	ID     any             `json:"id"`
	Result json.RawMessage `json:"result"`
}

func (e listenEvent) subID(t *testing.T) any {
	t.Helper()
	var p struct {
		Meta map[string]any `json:"_meta"`
	}
	if err := json.Unmarshal(e.Params, &p); err != nil {
		t.Fatalf("params: %v", err)
	}
	return p.Meta[finemcp.MetaKeySubscriptionID]
}

// openListen POSTs a subscriptions/listen request and returns the response and
// a channel of decoded SSE events.
func openListen(t *testing.T, url string, id any, notifications any) (*http.Response, <-chan listenEvent, context.CancelFunc) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": id, "method": "subscriptions/listen",
		"params": map[string]any{
			"_meta": map[string]any{
				finemcp.MetaKeyProtocolVersion:    statelessVersion,
				finemcp.MetaKeyClientCapabilities: map[string]any{},
			},
			"notifications": notifications,
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Method", "subscriptions/listen")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	events := make(chan listenEvent, 16)
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		go func() {
			defer close(events)
			sc := bufio.NewScanner(resp.Body)
			for sc.Scan() {
				line := sc.Text()
				if data, ok := strings.CutPrefix(line, "data: "); ok {
					var ev listenEvent
					if json.Unmarshal([]byte(data), &ev) == nil {
						events <- ev
					}
				}
			}
		}()
	} else {
		close(events)
	}
	t.Cleanup(func() { cancel(); _ = resp.Body.Close() })
	return resp, events, cancel
}

func nextEvent(t *testing.T, ch <-chan listenEvent) listenEvent {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("stream closed")
		}
		return ev
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for an event")
	}
	return listenEvent{}
}

func expectNoEvent(t *testing.T, ch <-chan listenEvent) {
	t.Helper()
	select {
	case ev := <-ch:
		t.Fatalf("unexpected event: %+v", ev)
	case <-time.After(150 * time.Millisecond):
	}
}

func listenServer(t *testing.T, opts ...finemcp.ServerOption) (*httptest.Server, *finemcp.Server) {
	t.Helper()
	opts = append([]finemcp.ServerOption{
		finemcp.WithSupportedVersions(statelessVersion, finemcp.HandshakeProtocolVersion),
	}, opts...)
	s := finemcp.NewServer("test", "1.0", opts...)
	ts := httptest.NewServer(transport.StreamableHandler(s))
	t.Cleanup(ts.Close) // blocks until handlers exit, so a leaked listen hangs the test
	return ts, s
}

func TestListen_AckFirstThenFilteredNotifications(t *testing.T) {
	ts, s := listenServer(t)
	_, events, _ := openListen(t, ts.URL, 7, map[string]any{"toolsListChanged": true})

	ack := nextEvent(t, events)
	if ack.Method != "notifications/subscriptions/acknowledged" {
		t.Fatalf("first event = %+v, want acknowledgement", ack)
	}
	if id, _ := ack.subID(t).(float64); id != 7 {
		t.Errorf("ack subscriptionId = %v, want 7", ack.subID(t))
	}
	if !strings.Contains(string(ack.Params), `"toolsListChanged":true`) {
		t.Errorf("ack params = %s", ack.Params)
	}

	s.NotifyPromptsListChanged() // not subscribed
	s.NotifyRootsListChanged()   // never part of listen
	expectNoEvent(t, events)

	s.NotifyToolsListChanged()
	ev := nextEvent(t, events)
	if ev.Method != "notifications/tools/list_changed" {
		t.Fatalf("event = %+v", ev)
	}
	if id, _ := ev.subID(t).(float64); id != 7 {
		t.Errorf("subscriptionId = %v, want 7", ev.subID(t))
	}
}

func TestListen_ResourceUpdates(t *testing.T) {
	ts, s := listenServer(t, finemcp.WithResourceSubscriptions())
	_, events, _ := openListen(t, ts.URL, "listen-1",
		map[string]any{"resourceSubscriptions": []string{"file:///a", "file:///a"}})

	ack := nextEvent(t, events)
	if !strings.Contains(string(ack.Params), `"resourceSubscriptions":["file:///a"]`) {
		t.Errorf("ack must list the agreed URI once, got %s", ack.Params)
	}
	s.NotifyResourceUpdated("file:///other")
	expectNoEvent(t, events)

	s.NotifyResourceUpdated("file:///a")
	ev := nextEvent(t, events)
	if ev.Method != "notifications/resources/updated" || !strings.Contains(string(ev.Params), `"uri":"file:///a"`) {
		t.Fatalf("event = %+v", ev)
	}
	if ev.subID(t) != "listen-1" {
		t.Errorf("subscriptionId = %v", ev.subID(t))
	}
}

func TestListen_ResourceSubscriptionsOmittedWhenDisabled(t *testing.T) {
	ts, _ := listenServer(t) // no WithResourceSubscriptions
	_, events, _ := openListen(t, ts.URL, 1,
		map[string]any{"toolsListChanged": true, "resourceSubscriptions": []string{"file:///a"}})
	ack := nextEvent(t, events)
	if strings.Contains(string(ack.Params), "resourceSubscriptions") {
		t.Errorf("unsupported type must be omitted from the ack: %s", ack.Params)
	}
}

func TestListen_TwoSubscribersIndependent(t *testing.T) {
	ts, s := listenServer(t)
	_, a, _ := openListen(t, ts.URL, 1, map[string]any{"toolsListChanged": true})
	_, b, _ := openListen(t, ts.URL, 1, map[string]any{"promptsListChanged": true})
	nextEvent(t, a)
	nextEvent(t, b)

	s.NotifyToolsListChanged()
	if ev := nextEvent(t, a); ev.Method != "notifications/tools/list_changed" {
		t.Errorf("a got %+v", ev)
	}
	expectNoEvent(t, b)
}

func TestListen_ClientDisconnectEndsSubscription(t *testing.T) {
	ts, s := listenServer(t)
	_, events, cancel := openListen(t, ts.URL, 1, map[string]any{"toolsListChanged": true})
	nextEvent(t, events)

	cancel()
	time.Sleep(100 * time.Millisecond)
	// Must not panic or block after the stream is gone; ts.Close in cleanup
	// proves the handler returned.
	s.NotifyToolsListChanged()
}

func TestListen_InvalidParamsIsHTTPError(t *testing.T) {
	ts, _ := listenServer(t)
	resp, events, _ := openListen(t, ts.URL, 1, nil) // notifications: null
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	if _, ok := <-events; ok {
		t.Error("an error response must not be a stream")
	}
}

func TestListen_RequiresMcpMethodHeader(t *testing.T) {
	ts, _ := listenServer(t)
	body := `{"jsonrpc":"2.0","id":1,"method":"subscriptions/listen","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}},"notifications":{}}}`
	resp, out := postWithHeaders(t, ts.URL, body, nil)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(out, "-32020") {
		t.Errorf("status = %d, body = %s", resp.StatusCode, out)
	}
}

func TestListen_RejectedWithoutStreamingTransport(t *testing.T) {
	s := finemcp.NewServer("test", "1.0", finemcp.WithSupportedVersions(statelessVersion, finemcp.HandshakeProtocolVersion))
	resp, err := s.HandleMessage(context.Background(), []byte(statelessBody("subscriptions/listen",
		map[string]any{"notifications": map[string]any{}})))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Error == nil || resp.Error.Code != finemcp.ErrCodeInvalidRequest {
		t.Fatalf("want -32600 on a non-streaming transport, got %+v", resp.Error)
	}
}

func TestListen_OldSubscribeMethodsRemovedForStateless(t *testing.T) {
	s := finemcp.NewServer("test", "1.0", finemcp.WithResourceSubscriptions(),
		finemcp.WithSupportedVersions(statelessVersion, finemcp.HandshakeProtocolVersion))
	for _, m := range []string{"resources/subscribe", "resources/unsubscribe"} {
		resp, _ := s.HandleMessage(context.Background(), []byte(statelessBody(m, map[string]any{"uri": "file:///a"})))
		if resp.Error == nil || resp.Error.Code != finemcp.ErrCodeMethodNotFound {
			t.Errorf("%s: want -32601, got %+v", m, resp.Error)
		}
	}
}
