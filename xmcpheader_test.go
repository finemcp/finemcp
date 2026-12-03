package finemcp

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func schemaWith(props map[string]any) map[string]any {
	return map[string]any{"type": "object", "properties": props}
}

func TestParamHeaders_Valid(t *testing.T) {
	schema := schemaWith(map[string]any{
		"region": map[string]any{"type": "string", "x-mcp-header": "Region"},
		"count":  map[string]any{"type": []any{"integer", "null"}, "x-mcp-header": "Count"},
		"opts": map[string]any{"type": "object", "properties": map[string]any{
			"dry": map[string]any{"type": "boolean", "x-mcp-header": "Dry-Run"},
		}},
		"free": map[string]any{"type": "string"},
	})
	got, err := ParamHeaders(schema)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d declarations: %+v", len(got), got)
	}
	if got[0].Name != "Count" || got[1].Name != "Dry-Run" || got[2].Name != "Region" {
		t.Errorf("unexpected order: %+v", got)
	}
	if p := got[1].Path; len(p) != 2 || p[0] != "opts" || p[1] != "dry" {
		t.Errorf("nested path = %v", p)
	}
	if got[0].HeaderName() != "Mcp-Param-Count" {
		t.Errorf("HeaderName = %q", got[0].HeaderName())
	}
}

func TestParamHeaders_Invalid(t *testing.T) {
	str := func(name string) map[string]any { return map[string]any{"type": "string", "x-mcp-header": name} }
	tests := map[string]map[string]any{
		"empty name":      schemaWith(map[string]any{"a": str("")}),
		"space in name":   schemaWith(map[string]any{"a": str("Bad Name")}),
		"colon in name":   schemaWith(map[string]any{"a": str("A:B")}),
		"non-ascii name":  schemaWith(map[string]any{"a": str("Région")}),
		"case duplicate":  schemaWith(map[string]any{"a": str("Region"), "b": str("REGION")}),
		"number type":     schemaWith(map[string]any{"a": map[string]any{"type": "number", "x-mcp-header": "N"}}),
		"object type":     schemaWith(map[string]any{"a": map[string]any{"type": "object", "x-mcp-header": "O"}}),
		"missing type":    schemaWith(map[string]any{"a": map[string]any{"x-mcp-header": "M"}}),
		"two types":       schemaWith(map[string]any{"a": map[string]any{"type": []any{"string", "integer"}, "x-mcp-header": "T"}}),
		"non-string name": schemaWith(map[string]any{"a": map[string]any{"type": "string", "x-mcp-header": 5}}),
		"under items": schemaWith(map[string]any{"a": map[string]any{"type": "array",
			"items": str("Item")}}),
		"under anyOf": schemaWith(map[string]any{"a": map[string]any{
			"anyOf": []any{str("Any")}}}),
		"under $defs": {"type": "object", "$defs": map[string]any{"x": str("Def")}},
		"on root":     {"type": "string", "x-mcp-header": "Root"},
	}
	for name, schema := range tests {
		if _, err := ParamHeaders(schema); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestParamHeaders_IgnoresValueKeywords(t *testing.T) {
	schema := schemaWith(map[string]any{
		"a": map[string]any{"type": "object", "default": map[string]any{"x-mcp-header": 1}},
	})
	if _, err := ParamHeaders(schema); err != nil {
		t.Errorf("default value must not be scanned: %v", err)
	}
	if got, err := ParamHeaders(nil); got != nil || err != nil {
		t.Errorf("nil schema: %v, %v", got, err)
	}
}

func TestParamHeaderEncoding(t *testing.T) {
	str := ParamHeader{Name: "S", Type: "string"}
	tests := []struct{ in, want string }{
		{"us-west1", "us-west1"},
		{"with space", "with space"},
		{"", ""},
		{" lead", "=?base64?IGxlYWQ=?="},
		{"trail ", "=?base64?dHJhaWwg?="},
		{"héllo", "=?base64?aMOpbGxv?="},
		{"a\nb", "=?base64?YQpi?="},
		{"=?base64?abc?=", "=?base64?PT9iYXNlNjQ/YWJjPz0=?="},
	}
	for _, tc := range tests {
		enc, ok, err := EncodeParamHeaderValue(str, tc.in)
		if err != nil || !ok || enc != tc.want {
			t.Errorf("encode(%q) = %q, %v, %v; want %q", tc.in, enc, ok, err, tc.want)
			continue
		}
		dec, err := decodeHeaderString(enc)
		if err != nil || dec != tc.in {
			t.Errorf("decode(%q) = %q, %v; want %q", enc, dec, err, tc.in)
		}
	}

	if v, ok, _ := EncodeParamHeaderValue(ParamHeader{Type: "boolean"}, true); !ok || v != "true" {
		t.Errorf("bool = %q", v)
	}
	if v, ok, _ := EncodeParamHeaderValue(ParamHeader{Type: "integer"}, float64(42)); !ok || v != "42" {
		t.Errorf("int = %q", v)
	}
	if _, ok, err := EncodeParamHeaderValue(str, nil); ok || err != nil {
		t.Errorf("null must omit the header: ok=%v err=%v", ok, err)
	}
	for _, bad := range []any{1.5, float64(1 << 54), "x"} {
		if _, _, err := EncodeParamHeaderValue(ParamHeader{Type: "integer"}, bad); err == nil {
			t.Errorf("integer %v should be rejected", bad)
		}
	}
	if _, _, err := EncodeParamHeaderValue(str, 5.0); err == nil {
		t.Error("string header with a number argument must error")
	}
}

func TestCheckParamHeaders(t *testing.T) {
	decls := []ParamHeader{
		{Name: "Region", Path: []string{"region"}, Type: "string"},
		{Name: "Count", Path: []string{"count"}, Type: "integer"},
		{Name: "Dry", Path: []string{"opts", "dry"}, Type: "boolean"},
	}
	hdr := func(kv ...string) http.Header {
		h := http.Header{}
		for i := 0; i < len(kv); i += 2 {
			h.Add(kv[i], kv[i+1])
		}
		return h
	}
	args := map[string]any{"region": "eu", "count": float64(3), "opts": map[string]any{"dry": true}}
	good := hdr("Mcp-Param-Region", "eu", "Mcp-Param-Count", "3", "Mcp-Param-Dry", "true", "Mcp-Param-Unknown", "x")
	if err := CheckParamHeaders(good, decls, args); err != nil {
		t.Fatalf("matching headers rejected: %v", err)
	}

	tests := map[string]struct {
		h    http.Header
		args map[string]any
		want string
	}{
		"mismatch":             {hdr("Mcp-Param-Region", "us", "Mcp-Param-Count", "3", "Mcp-Param-Dry", "true"), args, "does not match"},
		"missing header":       {hdr("Mcp-Param-Count", "3", "Mcp-Param-Dry", "true"), args, "missing Mcp-Param-Region"},
		"header no arg":        {hdr("Mcp-Param-Region", "eu", "Mcp-Param-Count", "3", "Mcp-Param-Dry", "true"), map[string]any{"region": "eu", "count": float64(3)}, "argument is absent"},
		"duplicate":            {hdr("Mcp-Param-Region", "eu", "Mcp-Param-Region", "eu", "Mcp-Param-Count", "3", "Mcp-Param-Dry", "true"), args, "more than once"},
		"bad int":              {hdr("Mcp-Param-Region", "eu", "Mcp-Param-Count", "3.0", "Mcp-Param-Dry", "true"), args, "does not match"},
		"bad bool":             {hdr("Mcp-Param-Region", "eu", "Mcp-Param-Count", "3", "Mcp-Param-Dry", "TRUE"), args, "does not match"},
		"bad base64":           {hdr("Mcp-Param-Region", "=?base64?!!!?=", "Mcp-Param-Count", "3", "Mcp-Param-Dry", "true"), args, "base64"},
		"raw non-ascii":        {hdr("Mcp-Param-Region", "é", "Mcp-Param-Count", "3", "Mcp-Param-Dry", "true"), args, "invalid characters"},
		"wrong body type":      {hdr("Mcp-Param-Region", "eu", "Mcp-Param-Count", "3", "Mcp-Param-Dry", "true"), map[string]any{"region": 5.0, "count": float64(3), "opts": map[string]any{"dry": true}}, "does not match"},
		"body null needs none": {hdr("Mcp-Param-Region", "eu", "Mcp-Param-Count", "3"), map[string]any{"region": "eu", "count": float64(3), "opts": map[string]any{"dry": nil}}, ""},
	}
	for name, tc := range tests {
		err := CheckParamHeaders(tc.h, decls, tc.args)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: unexpected error %v", name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: error = %v, want substring %q", name, err, tc.want)
		}
	}

	// Numeric comparison: 007 equals 7.
	if err := CheckParamHeaders(hdr("Mcp-Param-Count", "007"),
		decls[1:2], map[string]any{"count": float64(7)}); err != nil {
		t.Errorf("numeric compare: %v", err)
	}
	// Base64-encoded unicode round trips against the body.
	enc, _, _ := EncodeParamHeaderValue(decls[0], "héllo")
	if err := CheckParamHeaders(hdr("Mcp-Param-Region", enc), decls[:1], map[string]any{"region": "héllo"}); err != nil {
		t.Errorf("base64 compare: %v", err)
	}
}

func TestRegisterTool_RejectsInvalidParamHeader(t *testing.T) {
	s := NewServer("t", "1")
	bad, _ := NewTool("bad", func(_ context.Context, _ []byte) ([]byte, error) { return nil, nil },
		WithInputSchema(schemaWith(map[string]any{"a": map[string]any{"type": "number", "x-mcp-header": "A"}})))
	if err := s.RegisterTool(bad); err == nil || !strings.Contains(err.Error(), "x-mcp-header") {
		t.Errorf("RegisterTool = %v, want x-mcp-header error", err)
	}
	if err := s.RegisterTools(bad); err == nil {
		t.Error("RegisterTools must reject too")
	}
	good, _ := NewTool("good", func(_ context.Context, _ []byte) ([]byte, error) { return nil, nil },
		WithInputSchema(schemaWith(map[string]any{"a": map[string]any{"type": "string", "x-mcp-header": "A"}})))
	if err := s.RegisterTool(good); err != nil {
		t.Fatal(err)
	}
	if got := s.ToolParamHeaders("good"); len(got) != 1 || got[0].Name != "A" {
		t.Errorf("ToolParamHeaders = %+v", got)
	}
	if s.ToolParamHeaders("missing") != nil {
		t.Error("unknown tool must return nil")
	}
}

func TestServerParamHeaderNames(t *testing.T) {
	s := NewServer("t", "1")
	for _, name := range []string{"a", "b"} {
		tool, _ := NewTool(name, func(_ context.Context, _ []byte) ([]byte, error) { return nil, nil },
			WithInputSchema(schemaWith(map[string]any{"r": map[string]any{"type": "string", "x-mcp-header": "Region"}})))
		if err := s.RegisterTool(tool); err != nil {
			t.Fatal(err)
		}
	}
	if got := s.ParamHeaderNames(); len(got) != 1 || got[0] != "Mcp-Param-Region" {
		t.Errorf("ParamHeaderNames = %v", got)
	}
}
