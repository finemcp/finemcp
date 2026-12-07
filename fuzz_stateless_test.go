package finemcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func fuzzServer() *Server {
	s := statelessServer()
	tool, _ := NewTool("echo", func(ctx context.Context, in []byte) ([]byte, error) { return in, nil })
	_ = s.RegisterTool(tool)
	return s
}

// FuzzHandleMessage feeds arbitrary bytes to the dispatcher: it must never
// panic and any response must re-encode as JSON.
func FuzzHandleMessage(f *testing.F) {
	f.Add([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`))
	f.Add([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","requestState":"AAAA","inputResponses":{"a":{}},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{"roots":{}}}}}`))
	f.Add([]byte(`{"jsonrpc":"2.0","id":1,"method":"tasks/get","params":{"taskId":"x","_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`))
	f.Add([]byte(`{"jsonrpc":"2.0","id":1,"method":"subscriptions/listen","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":5}}}`))
	s := fuzzServer()
	f.Fuzz(func(t *testing.T, data []byte) {
		resp, _ := s.HandleMessage(context.Background(), data)
		if resp != nil {
			if _, err := json.Marshal(resp); err != nil {
				t.Fatalf("response not encodable: %v", err)
			}
		}
	})
}

// FuzzParseRequestMeta checks _meta parsing never panics on arbitrary JSON.
func FuzzParseRequestMeta(f *testing.F) {
	f.Add(`{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/logLevel":"info"}`)
	f.Add(`{"io.modelcontextprotocol/protocolVersion":[],"io.modelcontextprotocol/clientCapabilities":7}`)
	f.Fuzz(func(t *testing.T, raw string) {
		var m map[string]any
		if json.Unmarshal([]byte(raw), &m) != nil {
			return
		}
		_, _ = parseRequestMeta(m)
	})
}

// FuzzOpenState checks arbitrary tokens never open and never panic.
func FuzzOpenState(f *testing.F) {
	s := fuzzServer()
	good, _ := s.sealState([]byte("scope"), []byte(`"x"`))
	f.Add(good, "scope")
	f.Add("", "")
	f.Add(strings.Repeat("A", 100), "scope")
	f.Fuzz(func(t *testing.T, token, scope string) {
		data, err := s.openState([]byte(scope), token)
		if err == nil && !(token == good && scope == "scope") {
			// Only a token we minted for this scope may open; a mutated
			// token that still opens would mean authentication is broken.
			t.Fatalf("forged token opened: %q -> %q", token, data)
		}
	})
}

func TestRequestState_RejectsTamperAndWrongScope(t *testing.T) {
	s := fuzzServer()
	tok, err := s.sealState([]byte("a"), []byte(`"v"`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.openState([]byte("b"), tok); err == nil {
		t.Fatal("token opened under a different scope")
	}
	for i := range tok {
		b := []byte(tok)
		if b[i] == 'A' {
			b[i] = 'B'
		} else {
			b[i] = 'A'
		}
		if _, err := s.openState([]byte("a"), string(b)); err == nil {
			t.Fatalf("tampered token (byte %d) opened", i)
		}
	}
	other := NewServer("o", "1", WithRequestStateKey([]byte("0123456789abcdef0123456789abcdef")))
	if _, err := other.openState([]byte("a"), tok); err == nil {
		t.Fatal("token opened under a different key")
	}
}
