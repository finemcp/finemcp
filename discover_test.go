package finemcp

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func discover(t *testing.T, s *Server) (DiscoverResult, map[string]json.RawMessage) {
	t.Helper()
	resp, err := s.HandleMessage(context.Background(), jsonrpcReq(1, "server/discover", nil))
	if err != nil {
		t.Fatalf("server/discover: %v", err)
	}
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	encoded, err := json.Marshal(resp.Result)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	var res DiscoverResult
	if err := json.Unmarshal(encoded, &res); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(encoded, &raw)
	return res, raw
}

func TestServerDiscover_WorksBeforeInitialize(t *testing.T) {
	s := NewServer("test", "1.0", WithInstructions("hello"))
	res, raw := discover(t, s)

	if res.ResultType != ResultTypeComplete {
		t.Errorf("resultType = %q, want %q", res.ResultType, ResultTypeComplete)
	}
	if res.ServerInfo.Name != "test" || res.ServerInfo.Version != "1.0" {
		t.Errorf("serverInfo = %+v", res.ServerInfo)
	}
	if res.Instructions != "hello" {
		t.Errorf("instructions = %q", res.Instructions)
	}
	if len(res.SupportedVersions) == 0 || res.SupportedVersions[0] != ProtocolVersion {
		t.Errorf("supportedVersions = %v", res.SupportedVersions)
	}
	if res.CacheScope != CacheScopePublic {
		t.Errorf("cacheScope = %q", res.CacheScope)
	}
	for _, k := range []string{"ttlMs", "cacheScope", "resultType"} {
		if _, ok := raw[k]; !ok {
			t.Errorf("result missing required field %q", k)
		}
	}
	if s.initialized.Load() {
		t.Error("server/discover must not initialize the server")
	}
}

func TestServerDiscover_TTLOption(t *testing.T) {
	res, _ := discover(t, NewServer("t", "1", WithCacheTTL(90*time.Second)))
	if res.TTLMs != 90000 {
		t.Errorf("ttlMs = %d, want 90000", res.TTLMs)
	}
	res, _ = discover(t, NewServer("t", "1", WithCacheTTL(-time.Second)))
	if res.TTLMs != 0 {
		t.Errorf("negative TTL: ttlMs = %d, want 0", res.TTLMs)
	}
}

// Tasks are a core capability up to 2025-11-25 and an extension from
// 2026-07-28, so discover advertises the extension only.
func TestServerDiscover_AdvertisesTasksAsExtension(t *testing.T) {
	s := NewServer("t", "1", WithTaskStore(NewTaskStore()))
	res, _ := discover(t, s)
	if res.Capabilities.Tasks != nil {
		t.Error("discover must not advertise the 2025-11-25 tasks capability")
	}
	if _, ok := res.Capabilities.Extensions[ExtensionTasks]; !ok {
		t.Errorf("extensions = %v, want %s", res.Capabilities.Extensions, ExtensionTasks)
	}
}

func TestServerDiscover_SupportedVersionsIsCopy(t *testing.T) {
	s := NewServer("t", "1")
	res, _ := discover(t, s)
	res.SupportedVersions[0] = "mutated"
	if s.supportedVersions[0] == "mutated" {
		t.Error("discover leaked the server's internal version slice")
	}
}

func TestErrorCodes_ReservedRange(t *testing.T) {
	for name, c := range map[string]int{
		"HeaderMismatch":                  ErrCodeHeaderMismatch,
		"MissingRequiredClientCapability": ErrCodeMissingRequiredClientCapability,
		"UnsupportedProtocolVersion":      ErrCodeUnsupportedProtocolVersion,
	} {
		if c > -32020 || c < -32099 {
			t.Errorf("%s = %d outside reserved range -32020..-32099", name, c)
		}
	}
}

func TestServerCapabilities_ExtensionsField(t *testing.T) {
	b, _ := json.Marshal(ServerCapabilities{Extensions: map[string]any{"io.modelcontextprotocol/tasks": map[string]any{}}})
	if string(b) != `{"extensions":{"io.modelcontextprotocol/tasks":{}}}` {
		t.Errorf("got %s", b)
	}
	b, _ = json.Marshal(ServerCapabilities{})
	if string(b) != `{}` {
		t.Errorf("empty caps = %s, want {}", b)
	}
}
