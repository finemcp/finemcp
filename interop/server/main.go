// Command server is a finemcp Streamable HTTP server used by the interop
// suite (interop/run.sh) to exercise the official TypeScript and Python MCP
// SDK clients against the 2026-07-28 stateless protocol.
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/finemcp/finemcp"
	"github.com/finemcp/finemcp/transport"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:0", "listen address")
	verbose := flag.Bool("v", false, "log each request")
	flag.Parse()

	s := finemcp.NewServer("finemcp-interop", "0.0.0",
		finemcp.WithSupportedVersions(finemcp.DefaultSupportedVersions()...))

	register := func(name string, schema map[string]any, h finemcp.ToolHandler) {
		t, err := finemcp.NewTool(name, h, finemcp.WithInputSchema(schema))
		if err != nil {
			log.Fatal(err)
		}
		if err := s.RegisterTool(t); err != nil {
			log.Fatal(err)
		}
	}

	register("echo", map[string]any{
		"type":     "object",
		"required": []string{"text"},
		"properties": map[string]any{
			"text":   map[string]any{"type": "string"},
			"region": map[string]any{"type": "string", "x-mcp-header": "Region"},
		},
	}, func(_ context.Context, in []byte) ([]byte, error) { return in, nil })

	register("progress", map[string]any{"type": "object"},
		func(ctx context.Context, _ []byte) ([]byte, error) {
			finemcp.ReportProgress(ctx, 1, 2)
			finemcp.ReportProgress(ctx, 2, 2)
			return []byte("done"), nil
		})

	// confirm needs the user's answer, which a stateless server gets by
	// returning input_required (MRTR) and a client fulfils with its
	// elicitation handler.
	register("confirm", map[string]any{"type": "object"},
		func(ctx context.Context, _ []byte) ([]byte, error) {
			ans, ok, err := finemcp.InputResponseFor[finemcp.ElicitationResult](ctx, "ok")
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, finemcp.NeedInputWithState([]byte("asked"), map[string]finemcp.InputRequest{
					"ok": finemcp.ElicitInput(finemcp.ElicitationParams{
						Message: "Proceed?",
						RequestedSchema: map[string]any{
							"type":       "object",
							"properties": map[string]any{"proceed": map[string]any{"type": "boolean"}},
						},
					}),
				})
			}
			if string(finemcp.RequestState(ctx)) != "asked" {
				return nil, fmt.Errorf("request state not echoed: %q", finemcp.RequestState(ctx))
			}
			if !ans.Accepted() || ans.Content["proceed"] != true {
				return []byte("declined"), nil
			}
			return []byte("confirmed"), nil
		})

	// roots and sample exercise the other two input request kinds.
	register("roots", map[string]any{"type": "object"},
		func(ctx context.Context, _ []byte) ([]byte, error) {
			got, ok, err := finemcp.InputResponseFor[finemcp.ListRootsResult](ctx, "r")
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, finemcp.NeedInput(map[string]finemcp.InputRequest{"r": finemcp.RootsInput()})
			}
			uris := make([]string, 0, len(got.Roots))
			for _, r := range got.Roots {
				uris = append(uris, r.URI)
			}
			return []byte(strings.Join(uris, ",")), nil
		})

	register("sample", map[string]any{"type": "object"},
		func(ctx context.Context, _ []byte) ([]byte, error) {
			got, ok, err := finemcp.InputResponseFor[finemcp.CreateMessageResult](ctx, "s")
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, finemcp.NeedInput(map[string]finemcp.InputRequest{"s": finemcp.SampleInput(finemcp.CreateMessageParams{
					Messages:  []finemcp.SamplingMessage{{Role: "user", Content: finemcp.TextContent{Text: "say hi"}}},
					MaxTokens: 16,
				})})
			}
			return []byte(got.Model), nil
		})

	// touch registers a new tool, which raises tools/list_changed for clients
	// holding a subscriptions/listen stream.
	var touched int
	register("touch", map[string]any{"type": "object"},
		func(context.Context, []byte) ([]byte, error) {
			touched++
			t, err := finemcp.NewTool(fmt.Sprintf("extra-%d", touched),
				func(context.Context, []byte) ([]byte, error) { return nil, nil })
			if err != nil {
				return nil, err
			}
			return []byte("touched"), s.RegisterTool(t)
		})

	// version reports the protocol version the request arrived under, so a
	// client that silently fell back to the handshake is caught.
	register("version", map[string]any{"type": "object"},
		func(ctx context.Context, _ []byte) ([]byte, error) {
			if rm := finemcp.RequestMetaFromCtx(ctx); rm != nil {
				return []byte(rm.ProtocolVersion), nil
			}
			return []byte("handshake"), nil
		})

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("http://%s/\n", ln.Addr())
	h := http.Handler(transport.StreamableHandler(s, transport.WithStreamableLoopbackProtection()))
	if *verbose {
		inner := h
		h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			if len(body) > 300 {
				body = body[:300]
			}
			// #nosec G706 -- debug logging in a test fixture, fields are quoted
			log.Printf("%q %q Mcp-Method=%q Session=%q body=%q", r.Method, r.URL.Path,
				r.Header.Get("Mcp-Method"), r.Header.Get("Mcp-Session-Id"), body)
			inner.ServeHTTP(w, r)
		})
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.Serve(ln))
}
