package client_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/finemcp/finemcp"
	"github.com/finemcp/finemcp/client"
)

func mrtrServer(t *testing.T, runs *atomic.Int32) *finemcp.Server {
	t.Helper()
	s := finemcp.NewServer("srv", "1", finemcp.WithSupportedVersions(v2026, finemcp.HandshakeProtocolVersion))
	tool, err := finemcp.NewTool("delete", func(ctx context.Context, _ []byte) ([]byte, error) {
		runs.Add(1)
		got, ok, err := finemcp.InputResponseFor[finemcp.ElicitationResult](ctx, "confirm")
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, finemcp.NeedInputWithState([]byte("s"), map[string]finemcp.InputRequest{
				"confirm": finemcp.ElicitInput(finemcp.ElicitationParams{
					Message: "Delete it?",
					RequestedSchema: map[string]any{
						"type":       "object",
						"properties": map[string]any{"confirm": map[string]any{"type": "boolean"}},
					},
				}),
			})
		}
		if string(finemcp.RequestState(ctx)) != "s" {
			return nil, errors.New("request state was not echoed")
		}
		if !got.Accepted() {
			return []byte("cancelled"), nil
		}
		return []byte("deleted"), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterTool(tool); err != nil {
		t.Fatal(err)
	}
	return s
}

func newMRTRClient(t *testing.T, s *finemcp.Server, opts client.Options) *client.Client {
	t.Helper()
	opts.ProtocolVersion = v2026
	c, err := client.New(newInproc(s), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if _, err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestClient_AutoFulfilsInputRequired(t *testing.T) {
	var runs atomic.Int32
	var asked []finemcp.ElicitationParams
	c := newMRTRClient(t, mrtrServer(t, &runs), client.Options{
		ElicitationHandler: func(_ context.Context, p finemcp.ElicitationParams) (*finemcp.ElicitationResult, error) {
			asked = append(asked, p)
			return &finemcp.ElicitationResult{Action: finemcp.ElicitActionAccept, Content: map[string]any{"confirm": true}}, nil
		},
	})

	res, err := c.CallTool(context.Background(), finemcp.CallToolParams{Name: "delete"})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError || !strings.Contains(textOf(res), "deleted") {
		t.Fatalf("result = %+v", res)
	}
	if len(asked) != 1 || asked[0].Message != "Delete it?" {
		t.Errorf("handler asked %+v", asked)
	}
	if runs.Load() != 2 {
		t.Errorf("tool ran %d times, want 2", runs.Load())
	}
}

func TestClient_InputRequiredWithoutHandler(t *testing.T) {
	var runs atomic.Int32
	// The client declares elicitation so the server asks; it just has no handler.
	c := newMRTRClient(t, mrtrServer(t, &runs), client.Options{
		Capabilities: finemcp.ClientCaps{Elicitation: &finemcp.ElicitationCapability{}},
	})
	_, err := c.CallTool(context.Background(), finemcp.CallToolParams{Name: "delete"})
	if !errors.Is(err, client.ErrInputRequired) {
		t.Fatalf("want ErrInputRequired, got %v", err)
	}
}

func TestClient_InputRoundLimit(t *testing.T) {
	s := finemcp.NewServer("srv", "1", finemcp.WithSupportedVersions(v2026))
	tool, _ := finemcp.NewTool("forever", func(context.Context, []byte) ([]byte, error) {
		return nil, finemcp.NeedInput(map[string]finemcp.InputRequest{"r": finemcp.RootsInput()})
	})
	_ = s.RegisterTool(tool)
	var calls atomic.Int32
	c := newMRTRClient(t, s, client.Options{
		MaxInputRounds: 3,
		RootsHandler: func(context.Context) (*finemcp.ListRootsResult, error) {
			calls.Add(1)
			return &finemcp.ListRootsResult{Roots: []finemcp.RootInfo{{URI: "file:///w"}}}, nil
		},
	})
	_, err := c.CallTool(context.Background(), finemcp.CallToolParams{Name: "forever"})
	if !errors.Is(err, client.ErrInputRequired) {
		t.Fatalf("want ErrInputRequired, got %v", err)
	}
	if calls.Load() != 3 {
		t.Errorf("roots handler ran %d times, want 3", calls.Load())
	}
}

func TestClient_InputHandlerErrorAborts(t *testing.T) {
	var runs atomic.Int32
	c := newMRTRClient(t, mrtrServer(t, &runs), client.Options{
		ElicitationHandler: func(context.Context, finemcp.ElicitationParams) (*finemcp.ElicitationResult, error) {
			return nil, errors.New("user closed the dialog")
		},
	})
	_, err := c.CallTool(context.Background(), finemcp.CallToolParams{Name: "delete"})
	if err == nil || !strings.Contains(err.Error(), "user closed the dialog") {
		t.Fatalf("want the handler's error, got %v", err)
	}
	if runs.Load() != 1 {
		t.Errorf("tool ran %d times, want 1", runs.Load())
	}
}

func textOf(res *finemcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(finemcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}
