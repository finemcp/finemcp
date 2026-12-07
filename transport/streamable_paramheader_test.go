package transport_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/finemcp/finemcp"
	"github.com/finemcp/finemcp/client"
	"github.com/finemcp/finemcp/client/transport/streamable"
	"github.com/finemcp/finemcp/transport"
)

var regionSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"region": map[string]any{"type": "string", "x-mcp-header": "Region"},
		"count":  map[string]any{"type": "integer", "x-mcp-header": "Count"},
	},
}

func paramHeaderServer(t *testing.T) (*finemcp.Server, *httptest.Server) {
	t.Helper()
	s := finemcp.NewServer("test", "1.0",
		finemcp.WithSupportedVersions(statelessVersion, finemcp.HandshakeProtocolVersion))
	tool, err := finemcp.NewTool("deploy", func(_ context.Context, in []byte) ([]byte, error) {
		return []byte("deployed"), nil
	}, finemcp.WithInputSchema(regionSchema))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterTool(tool); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(transport.StreamableHandler(s))
	t.Cleanup(ts.Close)
	return s, ts
}

func TestStreamable_ParamHeaderServerValidation(t *testing.T) {
	_, ts := paramHeaderServer(t)
	body := statelessBody("tools/call", map[string]any{
		"name": "deploy", "arguments": map[string]any{"region": "eu", "count": 3},
	})
	base := map[string]string{"Mcp-Method": "tools/call", "Mcp-Name": "deploy"}
	with := func(kv ...string) map[string]string {
		h := map[string]string{}
		for k, v := range base {
			h[k] = v
		}
		for i := 0; i < len(kv); i += 2 {
			h[kv[i]] = kv[i+1]
		}
		return h
	}

	resp, out := postWithHeaders(t, ts.URL, body, with("Mcp-Param-Region", "eu", "Mcp-Param-Count", "3"))
	if resp.StatusCode != http.StatusOK || !strings.Contains(out, "deployed") {
		t.Fatalf("matching headers: status %d body %s", resp.StatusCode, out)
	}

	for name, hdr := range map[string]map[string]string{
		"missing":  base,
		"mismatch": with("Mcp-Param-Region", "us", "Mcp-Param-Count", "3"),
		"bad int":  with("Mcp-Param-Region", "eu", "Mcp-Param-Count", "three"),
	} {
		resp, out := postWithHeaders(t, ts.URL, body, hdr)
		var env struct {
			ID    int
			Error struct{ Code int }
		}
		_ = json.Unmarshal([]byte(out), &env)
		if resp.StatusCode != http.StatusBadRequest || env.Error.Code != finemcp.ErrCodeHeaderMismatch || env.ID != 1 {
			t.Errorf("%s: status %d, body %s", name, resp.StatusCode, out)
		}
	}
}

func newParamHeaderClient(t *testing.T, ts *httptest.Server, opts client.Options) *client.Client {
	t.Helper()
	opts.ProtocolVersion = statelessVersion
	c, err := client.New(streamable.New(streamable.Config{URL: ts.URL}), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if _, err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestStreamable_ParamHeaderClientSendsHeaders(t *testing.T) {
	_, ts := paramHeaderServer(t)
	c := newParamHeaderClient(t, ts, client.Options{})
	ctx := context.Background()
	if _, err := c.ListTools(ctx, finemcp.ListParams{}); err != nil {
		t.Fatal(err)
	}
	res, err := c.CallTool(ctx, finemcp.CallToolParams{
		Name: "deploy", Arguments: json.RawMessage(`{"region":"héllo wörld","count":7}`),
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if len(res.Content) == 0 {
		t.Error("empty result")
	}
}

func TestStreamable_ParamHeaderClientRetriesAfterSchemaChange(t *testing.T) {
	s, ts := paramHeaderServer(t)
	// A tool without x-mcp-header at first: the client caches no declarations.
	plain, _ := finemcp.NewTool("report", func(_ context.Context, _ []byte) ([]byte, error) {
		return []byte("ok"), nil
	}, finemcp.WithInputSchema(map[string]any{"type": "object", "properties": map[string]any{
		"region": map[string]any{"type": "string"},
	}}))
	if err := s.RegisterTool(plain); err != nil {
		t.Fatal(err)
	}
	c := newParamHeaderClient(t, ts, client.Options{})
	ctx := context.Background()
	if _, err := c.ListTools(ctx, finemcp.ListParams{}); err != nil {
		t.Fatal(err)
	}

	// The server now starts requiring the header.
	if err := s.RemoveTool("report"); err != nil {
		t.Fatal(err)
	}
	changed, _ := finemcp.NewTool("report", func(_ context.Context, _ []byte) ([]byte, error) {
		return []byte("ok"), nil
	}, finemcp.WithInputSchema(map[string]any{"type": "object", "properties": map[string]any{
		"region": map[string]any{"type": "string", "x-mcp-header": "Region"},
	}}))
	if err := s.RegisterTool(changed); err != nil {
		t.Fatal(err)
	}

	if _, err := c.CallTool(ctx, finemcp.CallToolParams{
		Name: "report", Arguments: json.RawMessage(`{"region":"eu"}`),
	}); err != nil {
		t.Fatalf("expected refresh-and-retry to succeed: %v", err)
	}
}

func TestStreamable_ParamHeaderClientDropsInvalidTools(t *testing.T) {
	// A server that serves a tools/list with an invalid declaration.
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var req struct {
			ID     json.RawMessage
			Method string
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		var result any
		switch req.Method {
		case "server/discover":
			result = map[string]any{
				"resultType": "complete", "supportedVersions": []string{statelessVersion},
				"capabilities": map[string]any{"tools": map[string]any{}},
				"serverInfo":   map[string]any{"name": "x", "version": "1"},
			}
		default:
			result = map[string]any{"resultType": "complete", "tools": []any{
				map[string]any{"name": "good", "inputSchema": regionSchema},
				map[string]any{"name": "bad", "inputSchema": map[string]any{"type": "object",
					"properties": map[string]any{"a": map[string]any{"type": "number", "x-mcp-header": "A"}}}},
			}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer srv.Close()

	c := newParamHeaderClient(t, &httptest.Server{URL: srv.URL}, client.Options{})
	res, err := c.ListTools(context.Background(), finemcp.ListParams{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Tools) != 1 || res.Tools[0].Name != "good" {
		t.Errorf("tools = %+v, want only \"good\"", res.Tools)
	}
}

func TestStreamable_ProtocolVersionHeader(t *testing.T) {
	_, ts := paramHeaderServer(t)
	body := statelessBody("tools/list", map[string]any{})
	base := func(v string) map[string]string {
		h := map[string]string{"Mcp-Method": "tools/list"}
		if v != "" {
			h["Mcp-Protocol-Version"] = v
		}
		return h
	}

	for name, tc := range map[string]struct {
		version string
		status  int
	}{
		"matching": {statelessVersion, http.StatusOK},
		"absent":   {"", http.StatusOK},
		"mismatch": {finemcp.HandshakeProtocolVersion, http.StatusBadRequest},
	} {
		resp, out := postWithHeaders(t, ts.URL, body, base(tc.version))
		if resp.StatusCode != tc.status {
			t.Errorf("%s: status %d, want %d, body %s", name, resp.StatusCode, tc.status, out)
		}
		if tc.status == http.StatusBadRequest && !strings.Contains(out, "-32020") {
			t.Errorf("%s: want HeaderMismatch, got %s", name, out)
		}
	}
}

func TestStreamable_ClientSendsProtocolVersionHeader(t *testing.T) {
	s, _ := paramHeaderServer(t)
	var mu sync.Mutex
	seen := map[string]string{}
	h := transport.StreamableHandler(s)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.Header.Get("Mcp-Method")] = r.Header.Get("Mcp-Protocol-Version")
		mu.Unlock()
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)

	c := newParamHeaderClient(t, ts, client.Options{})
	if _, err := c.ListTools(context.Background(), finemcp.ListParams{}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, m := range []string{"server/discover", "tools/list"} {
		if seen[m] != statelessVersion {
			t.Errorf("%s sent Mcp-Protocol-Version %q, want %q", m, seen[m], statelessVersion)
		}
	}
}
