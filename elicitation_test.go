package finemcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// testElicitParams returns valid form-mode params asking for a single string.
func testElicitParams(message string) ElicitationParams {
	return ElicitationParams{
		Message: message,
		RequestedSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"name": map[string]any{"type": "string"}},
		},
	}
}

func TestElicitUser_Success(t *testing.T) {
	s := NewServer("test", "1.0.0")
	s.initialized.Store(true)
	s.clientCaps.Elicitation = &ElicitationCapability{}

	mockSender := RequestSender(func(ctx context.Context, method string, params any) (*JSONRPCResponse, error) {
		if method != "elicitation/create" {
			t.Errorf("expected method elicitation/create, got %s", method)
		}

		result := ElicitationResult{
			Action:  ElicitActionAccept,
			Content: map[string]any{"name": "user input"},
		}

		return &JSONRPCResponse{
			JSONRPC: "2.0",
			ID:      "1",
			Result:  result,
		}, nil
	})

	ctx := WithRequestSender(context.Background(), mockSender)

	params := testElicitParams("Enter your name:")

	result, err := s.ElicitUser(ctx, params)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	if !result.Accepted() || result.Content["name"] != "user input" {
		t.Errorf("expected accepted result with name 'user input', got %+v", result)
	}
}

func TestElicitUser_Cancelled(t *testing.T) {
	s := NewServer("test", "1.0.0")
	s.initialized.Store(true)
	s.clientCaps.Elicitation = &ElicitationCapability{}

	mockSender := RequestSender(func(ctx context.Context, method string, params any) (*JSONRPCResponse, error) {
		return &JSONRPCResponse{
			JSONRPC: "2.0",
			ID:      "1",
			Result: ElicitationResult{
				Action: ElicitActionCancel,
			},
		}, nil
	})

	ctx := WithRequestSender(context.Background(), mockSender)

	result, err := s.ElicitUser(ctx, testElicitParams("test"))
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	if result.Action != ElicitActionCancel {
		t.Error("expected cancelled to be true")
	}
}

func TestElicitUser_NotInitialized(t *testing.T) {
	s := NewServer("test", "1.0.0")
	// Don't initialize

	ctx := context.Background()
	_, err := s.ElicitUser(ctx, testElicitParams("test"))
	if err != errNotInitializedYet {
		t.Errorf("expected errNotInitializedYet, got %v", err)
	}
}

func TestElicitUser_NotSupported(t *testing.T) {
	s := NewServer("test", "1.0.0")
	s.initialized.Store(true)
	// Don't set Elicitation capability

	ctx := context.Background()
	_, err := s.ElicitUser(ctx, testElicitParams("test"))
	if err != errElicitationNotSupported {
		t.Errorf("expected errElicitationNotSupported, got %v", err)
	}
}

func TestElicitUser_NoRequestSender(t *testing.T) {
	s := NewServer("test", "1.0.0")
	s.initialized.Store(true)
	s.clientCaps.Elicitation = &ElicitationCapability{}

	ctx := context.Background()
	_, err := s.ElicitUser(ctx, testElicitParams("test"))
	if err != errNoRequestSender {
		t.Errorf("expected errNoRequestSender, got %v", err)
	}
}

func TestElicitUser_EmptyPrompt(t *testing.T) {
	s := NewServer("test", "1.0.0")
	s.initialized.Store(true)
	s.clientCaps.Elicitation = &ElicitationCapability{}

	mockSender := RequestSender(func(ctx context.Context, method string, params any) (*JSONRPCResponse, error) {
		t.Fatal("sender should not be called for empty prompt")
		return nil, nil
	})

	ctx := WithRequestSender(context.Background(), mockSender)

	_, err := s.ElicitUser(ctx, ElicitationParams{})
	if err == nil || err.Error() != "message must not be empty" {
		t.Errorf("expected 'message must not be empty' error, got %v", err)
	}
}

func TestElicitUser_ClientError(t *testing.T) {
	s := NewServer("test", "1.0.0")
	s.initialized.Store(true)
	s.clientCaps.Elicitation = &ElicitationCapability{}

	mockSender := RequestSender(func(ctx context.Context, method string, params any) (*JSONRPCResponse, error) {
		return &JSONRPCResponse{
			JSONRPC: "2.0",
			ID:      "1",
			Error: &JSONRPCError{
				Code:    -32000,
				Message: "user cancelled",
			},
		}, nil
	})

	ctx := WithRequestSender(context.Background(), mockSender)

	_, err := s.ElicitUser(ctx, testElicitParams("test"))
	if err == nil {
		t.Fatal("expected error for client error response")
	}

	want := "client returned error: user cancelled (code -32000)"
	if err.Error() != want {
		t.Errorf("expected %q, got %q", want, err.Error())
	}
}

func TestElicitUser_TransportError(t *testing.T) {
	s := NewServer("test", "1.0.0")
	s.initialized.Store(true)
	s.clientCaps.Elicitation = &ElicitationCapability{}

	mockSender := RequestSender(func(ctx context.Context, method string, params any) (*JSONRPCResponse, error) {
		return nil, errors.New("transport failed")
	})

	ctx := WithRequestSender(context.Background(), mockSender)

	_, err := s.ElicitUser(ctx, testElicitParams("test"))
	if err == nil {
		t.Fatal("expected error for transport failure")
	}
}

func TestElicitationParams_Validate(t *testing.T) {
	good := testElicitParams("m")
	noProps := ElicitationParams{Message: "m", RequestedSchema: map[string]any{"type": "object"}}
	notObject := ElicitationParams{Message: "m", RequestedSchema: map[string]any{"type": "string", "properties": map[string]any{}}}
	for name, tc := range map[string]struct {
		p       ElicitationParams
		wantErr bool
	}{
		"form ok":        {good, false},
		"explicit form":  {ElicitationParams{Mode: ElicitModeForm, Message: "m", RequestedSchema: good.RequestedSchema}, false},
		"no message":     {ElicitationParams{RequestedSchema: good.RequestedSchema}, true},
		"no schema":      {ElicitationParams{Message: "m"}, true},
		"no properties":  {noProps, true},
		"schema not obj": {notObject, true},
		"typed props": {ElicitationParams{Message: "m", RequestedSchema: map[string]any{
			"type":       "object",
			"properties": map[string]map[string]string{"a": {"type": "string"}},
		}}, false},
		"url ok":       {ElicitationParams{Mode: ElicitModeURL, Message: "m", URL: "https://example.com/auth"}, false},
		"url missing":  {ElicitationParams{Mode: ElicitModeURL, Message: "m"}, true},
		"unknown mode": {ElicitationParams{Mode: "x", Message: "m"}, true},
	} {
		if err := tc.p.validate(); (err != nil) != tc.wantErr {
			t.Errorf("%s: err = %v, wantErr %v", name, err, tc.wantErr)
		}
	}
}

// The wire shape must match the MCP schema (message/requestedSchema in,
// action/content out) so other SDKs can answer.
func TestElicitation_WireShape(t *testing.T) {
	b, _ := json.Marshal(testElicitParams("hi"))
	for _, want := range []string{`"message":"hi"`, `"requestedSchema":{`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("params %s missing %s", b, want)
		}
	}
	var r ElicitationResult
	if err := json.Unmarshal([]byte(`{"action":"accept","content":{"name":"x"}}`), &r); err != nil || !r.Accepted() || r.Content["name"] != "x" {
		t.Fatalf("decode: %+v, %v", r, err)
	}
}

func TestElicitationCapability_SupportsMode(t *testing.T) {
	yes := &struct{}{}
	for name, tc := range map[string]struct {
		c         *ElicitationCapability
		form, url bool
	}{
		"nil":       {nil, false, false},
		"empty":     {&ElicitationCapability{}, true, false},
		"form only": {&ElicitationCapability{Form: yes}, true, false},
		"url only":  {&ElicitationCapability{URL: yes}, false, true},
		"both":      {&ElicitationCapability{Form: yes, URL: yes}, true, true},
	} {
		if got := tc.c.supportsMode(""); got != tc.form {
			t.Errorf("%s: form = %v, want %v", name, got, tc.form)
		}
		if got := tc.c.supportsMode(ElicitModeURL); got != tc.url {
			t.Errorf("%s: url = %v, want %v", name, got, tc.url)
		}
	}
}
