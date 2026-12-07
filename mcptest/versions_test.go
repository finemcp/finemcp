package mcptest_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/finemcp/finemcp"
	"github.com/finemcp/finemcp/mcptest"
)

func echoOpts(t *testing.T) []mcptest.Option {
	t.Helper()
	res, err := finemcp.NewResource("file:///hello", "hello",
		func(_ context.Context, uri string) ([]finemcp.ResourceContent, error) {
			return []finemcp.ResourceContent{finemcp.NewTextResourceContent(uri, "world")}, nil
		}, finemcp.WithResourceMimeType("text/plain"))
	if err != nil {
		t.Fatal(err)
	}
	return []mcptest.Option{
		mcptest.WithTool("echo", func(_ context.Context, in []byte) ([]byte, error) { return in, nil }),
		mcptest.WithResource(res),
	}
}

// The same assertions must hold on both protocol versions: the request
// helpers hide the difference between the handshake and per-request _meta.
func TestRunVersions_SameBehaviour(t *testing.T) {
	t.Parallel()
	mcptest.RunVersions(t, func(t *testing.T, newServer func(...mcptest.Option) *mcptest.Server) {
		ts := newServer(echoOpts(t)...)
		if ts.Version() == mcptest.StatelessProtocolVersion {
			// no Initialize on the stateless protocol
		} else {
			mcptest.AssertNoError(t, ts.Initialize(t))
		}

		list := ts.ListTools(t)
		mcptest.AssertToolCount(t, list, 1)
		mcptest.AssertToolResult(t, ts.CallTool(t, "echo", json.RawMessage(`{"a":1}`)), `{"a":1}`)
		mcptest.AssertResourceText(t, ts.ReadResource(t, "file:///hello"), "world")

		if ts.Version() == mcptest.StatelessProtocolVersion {
			mcptest.AssertResultType(t, list, finemcp.ResultTypeComplete)
		}
	})
}

func TestRunVersions_CoversBothVersions(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	mcptest.RunVersions(t, func(t *testing.T, newServer func(...mcptest.Option) *mcptest.Server) {
		seen[newServer().Version()] = true
	})
	for _, v := range mcptest.ProtocolVersions() {
		if !seen[v] {
			t.Errorf("version %s not exercised", v)
		}
	}
}

func TestWithProtocolVersion_StatelessNeedsNoInitialize(t *testing.T) {
	t.Parallel()
	ts := mcptest.NewServer(t, append(echoOpts(t), mcptest.WithProtocolVersion(mcptest.StatelessProtocolVersion))...)
	mcptest.AssertResultType(t, ts.ListTools(t), finemcp.ResultTypeComplete)
}

// ── golden fixtures for the 2026-07-28 message shapes ──────────────

var volatile = regexp.MustCompile(`"requestState": "[^"]+"`)

func golden(t *testing.T, name string, resp *finemcp.JSONRPCResponse) {
	t.Helper()
	b, err := json.MarshalIndent(resp, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	b = volatile.ReplaceAll(b, []byte(`"requestState": "<sealed>"`))
	mcptest.GoldenFile(t, filepath.Join("testdata", name+".golden.json"), append(b, '\n'))
}

func TestGolden_StatelessShapes(t *testing.T) {
	t.Parallel()
	confirm, err := finemcp.NewTool("confirm", func(ctx context.Context, _ []byte) ([]byte, error) {
		return nil, finemcp.NeedInput(map[string]finemcp.InputRequest{"roots": finemcp.RootsInput()})
	})
	if err != nil {
		t.Fatal(err)
	}
	opts := append(echoOpts(t), mcptest.WithProtocolVersion(mcptest.StatelessProtocolVersion), mcptest.WithRegisteredTool(confirm))
	ts := mcptest.NewServer(t, opts...)

	golden(t, "discover", ts.Discover(t))
	golden(t, "tools_list", ts.ListTools(t))
	golden(t, "tools_call_complete", ts.CallTool(t, "echo", json.RawMessage(`{"a":1}`)))
	golden(t, "resources_read", ts.ReadResource(t, "file:///hello"))
	golden(t, "unknown_tool", ts.CallTool(t, "nope", nil))

	// A client that declares roots gets an input_required result.
	withRoots := ts.RawCall(t, "tools/call", json.RawMessage(`{"name":"confirm","_meta":{
		"io.modelcontextprotocol/protocolVersion":"2026-07-28",
		"io.modelcontextprotocol/clientCapabilities":{"roots":{}}}}`))
	golden(t, "input_required", withRoots)

	// Without the capability the server cannot ask: -32021.
	golden(t, "missing_capability", ts.CallTool(t, "confirm", nil))

	// Unsupported protocol version: -32022 with supported/requested.
	golden(t, "unsupported_version", ts.RawCall(t, "tools/list", json.RawMessage(`{"_meta":{
		"io.modelcontextprotocol/protocolVersion":"2099-01-01"}}`)))
}

func TestGoldenFile_IgnoresCRLFCheckout(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "crlf.golden")
	if err := os.WriteFile(path, []byte("a\r\nb\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mcptest.GoldenFile(t, path, []byte("a\nb\n"))
}
