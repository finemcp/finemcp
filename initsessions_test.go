package finemcp

import (
	"context"
	"encoding/json"
	"testing"
)

func initReq(version string) *JSONRPCRequest {
	p, _ := json.Marshal(map[string]any{
		"protocolVersion": version,
		"capabilities":    map[string]any{"sampling": map[string]any{}},
		"clientInfo":      map[string]any{"name": "c", "version": "1"},
	})
	return &JSONRPCRequest{JSONRPC: "2.0", ID: 1, Method: "initialize", Params: p}
}

func TestInitialize_PerSession(t *testing.T) {
	s := NewServer("t", "1")
	a := WithSubscriberID(context.Background(), "a")
	b := WithSubscriberID(context.Background(), "b")

	for _, ctx := range []context.Context{a, b} {
		resp, _ := s.handleRequest(ctx, initReq(ProtocolVersion))
		if resp.Error != nil {
			t.Fatalf("first initialize on a session failed: %v", resp.Error.Message)
		}
	}
	if resp, _ := s.handleRequest(a, initReq(ProtocolVersion)); resp.Error == nil {
		t.Fatal("second initialize on the same session must fail")
	}

	// Disconnecting frees the session ID.
	s.RemoveSender("a")
	if resp, _ := s.handleRequest(a, initReq(ProtocolVersion)); resp.Error != nil {
		t.Fatalf("initialize after RemoveSender failed: %v", resp.Error.Message)
	}
}

func TestInitialize_LaterSessionDoesNotOverwriteSharedState(t *testing.T) {
	s := NewServer("t", "1", WithSupportedVersions("2025-11-25", "2025-03-26"))
	first, _ := s.handleRequest(WithSubscriberID(context.Background(), "a"), initReq("2025-11-25"))
	if first.Error != nil {
		t.Fatal(first.Error.Message)
	}
	want := s.NegotiatedVersion()

	if resp, _ := s.handleRequest(WithSubscriberID(context.Background(), "b"), initReq("2025-03-26")); resp.Error != nil {
		t.Fatal(resp.Error.Message)
	}
	if got := s.NegotiatedVersion(); got != want {
		t.Fatalf("negotiated version changed from %q to %q", want, got)
	}
}

func TestInitialize_NoSessionIDAllowsOne(t *testing.T) {
	s := NewServer("t", "1")
	if resp, _ := s.handleRequest(context.Background(), initReq(ProtocolVersion)); resp.Error != nil {
		t.Fatal(resp.Error.Message)
	}
	if resp, _ := s.handleRequest(context.Background(), initReq(ProtocolVersion)); resp.Error == nil {
		t.Fatal("second initialize without a session ID must fail")
	}
}
