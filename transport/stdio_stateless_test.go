package transport_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/finemcp/finemcp"
	"github.com/finemcp/finemcp/transport"
)

// The stdio transport carries MCP 2026-07-28 requests unchanged: no
// initialize, per-request _meta, and multi round-trip requests for input.
func TestStdio_Stateless(t *testing.T) {
	s := finemcp.NewServer("stdio", "1", finemcp.WithSupportedVersions(statelessVersion, finemcp.HandshakeProtocolVersion))
	tool, _ := finemcp.NewTool("ask", func(ctx context.Context, _ []byte) ([]byte, error) {
		if _, ok, _ := finemcp.InputResponseFor[finemcp.ElicitationResult](ctx, "q"); !ok {
			return nil, finemcp.NeedInput(map[string]finemcp.InputRequest{"q": finemcp.ElicitInput(finemcp.ElicitationParams{
				Message:         "ok?",
				RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "boolean"}}},
			})})
		}
		return []byte("answered"), nil
	})
	_ = s.RegisterTool(tool)

	meta := `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{"elicitation":{}},"io.modelcontextprotocol/clientInfo":{"name":"c","version":"1"}}`
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{` + meta + `}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ask",` + meta + `}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ask","inputResponses":{"q":{"action":"accept","content":{"a":true}}},` + meta + `}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := transport.NewStdioTransport(s, strings.NewReader(in), &out).Run(ctx); err != nil && err != io.EOF {
		t.Fatal(err)
	}

	got := map[float64]map[string]any{}
	sc := bufio.NewScanner(&out)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("bad line %q: %v", sc.Text(), err)
		}
		if id, ok := m["id"].(float64); ok {
			got[id] = m
		}
	}
	result := func(id float64) map[string]any {
		r, _ := got[id]["result"].(map[string]any)
		if r == nil {
			t.Fatalf("response %v = %v", id, got[id])
		}
		return r
	}
	if r := result(1); r["resultType"] != "complete" || r["supportedVersions"] == nil {
		t.Errorf("discover = %v", r)
	}
	if r := result(2); r["resultType"] != "input_required" {
		t.Errorf("first call = %v", r)
	}
	if r := result(3); r["resultType"] != "complete" || !strings.Contains(sc.Text()+toJSON(r), "answered") {
		t.Errorf("retry = %v", r)
	}
}

func toJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

// subscriptions/listen over stdio: acknowledged first, then notifications,
// other requests keep working meanwhile, and the stream ends on
// notifications/cancelled.
func TestStdio_SubscriptionsListen(t *testing.T) {
	s := finemcp.NewServer("stdio", "1", finemcp.WithSupportedVersions(statelessVersion, finemcp.HandshakeProtocolVersion))
	tool, _ := finemcp.NewTool("t", func(context.Context, []byte) ([]byte, error) { return []byte("x"), nil })
	_ = s.RegisterTool(tool)

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	go func() { done <- transport.NewStdioTransport(s, inR, outW).Run(ctx); _ = outW.Close() }()

	lines := make(chan map[string]any, 16)
	go func() {
		sc := bufio.NewScanner(outR)
		for sc.Scan() {
			var m map[string]any
			if json.Unmarshal(sc.Bytes(), &m) == nil {
				lines <- m
			}
		}
		close(lines)
	}()
	next := func() map[string]any {
		select {
		case m := <-lines:
			return m
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for a message")
			return nil
		}
	}
	send := func(s string) { _, _ = io.WriteString(inW, s+"\n") }

	meta := `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{},"io.modelcontextprotocol/clientInfo":{"name":"c","version":"1"}}`
	send(`{"jsonrpc":"2.0","id":7,"method":"subscriptions/listen","params":{"notifications":{"toolsListChanged":true},` + meta + `}}`)
	ack := next()
	if ack["method"] != "notifications/subscriptions/acknowledged" {
		t.Fatalf("first message = %v, want the acknowledgement", ack)
	}
	if id := ack["params"].(map[string]any)["_meta"].(map[string]any)["io.modelcontextprotocol/subscriptionId"]; id != float64(7) {
		t.Errorf("subscriptionId = %v", id)
	}

	// The stream is open, yet another request is answered.
	send(`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"t",` + meta + `}}`)
	if m := next(); m["id"] != float64(8) {
		t.Fatalf("tools/call response = %v", m)
	}

	// A list change reaches the stream, tagged with the subscription id.
	tool2, _ := finemcp.NewTool("t2", func(context.Context, []byte) ([]byte, error) { return nil, nil })
	_ = s.RegisterTool(tool2)
	n := next()
	if n["method"] != "notifications/tools/list_changed" {
		t.Fatalf("want tools/list_changed, got %v", n)
	}

	// Cancelling ends the stream; a client-cancelled stream gets no result.
	send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":7}}`)
	send(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"t",` + meta + `}}`)
	if m := next(); m["id"] != float64(9) {
		t.Fatalf("after cancel, next message = %v (a cancelled stream must send no result)", m)
	}
	_ = inW.Close()
	if err := <-done; err != nil && err != io.EOF {
		t.Fatal(err)
	}
}

// Closing stdin while a stream is open ends it gracefully, with a result.
func TestStdio_ListenEndsGracefullyOnEOF(t *testing.T) {
	s := finemcp.NewServer("stdio", "1", finemcp.WithSupportedVersions(statelessVersion, finemcp.HandshakeProtocolVersion))
	meta := `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{},"io.modelcontextprotocol/clientInfo":{"name":"c","version":"1"}}`
	in := `{"jsonrpc":"2.0","id":"a","method":"subscriptions/listen","params":{"notifications":{"toolsListChanged":true},` + meta + `}}` + "\n"
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := transport.NewStdioTransport(s, strings.NewReader(in), &out).Run(ctx); err != nil && err != io.EOF {
		t.Fatal(err)
	}
	var sawAck, sawResult bool
	sc := bufio.NewScanner(&out)
	for sc.Scan() {
		var m map[string]any
		_ = json.Unmarshal(sc.Bytes(), &m)
		if m["method"] == "notifications/subscriptions/acknowledged" {
			sawAck = true
		}
		if r, ok := m["result"].(map[string]any); ok && m["id"] == "a" {
			sawResult = r["_meta"].(map[string]any)["io.modelcontextprotocol/subscriptionId"] == "a"
		}
	}
	if !sawAck || !sawResult {
		t.Errorf("ack %v, graceful result %v\n%s", sawAck, sawResult, out.String())
	}
}
