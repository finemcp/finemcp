package middleware_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/finemcp/finemcp"
)

// compositionResult runs a call against a tool with the given input schema and
// returns the raw result JSON.
func compositionResult(t *testing.T, schema map[string]any, args string) string {
	t.Helper()
	tool, err := finemcp.NewTool("c", passHandler, finemcp.WithInputSchema(schema))
	if err != nil {
		t.Fatal(err)
	}
	resp := initAndCall(t, tool, args)
	if resp.Error != nil {
		t.Fatalf("protocol error: %s", resp.Error.Message)
	}
	raw, _ := json.Marshal(resp.Result)
	return string(raw)
}

func rejected(res string) bool { return strings.Contains(res, `"isError":true`) }

func obj(kv ...any) map[string]any {
	m := map[string]any{}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i].(string)] = kv[i+1]
	}
	return m
}

func TestValidation_AnyOf(t *testing.T) {
	t.Parallel()
	schema := obj("type", "object", "properties", obj(
		"v", obj("anyOf", []any{obj("type", "string"), obj("type", "integer")})))
	if rejected(compositionResult(t, schema, `{"v":"x"}`)) || rejected(compositionResult(t, schema, `{"v":3}`)) {
		t.Error("string and integer must satisfy anyOf")
	}
	if !rejected(compositionResult(t, schema, `{"v":true}`)) {
		t.Error("boolean must fail anyOf")
	}
}

func TestValidation_OneOfExactlyOne(t *testing.T) {
	t.Parallel()
	schema := obj("type", "object", "properties", obj(
		"v", obj("oneOf", []any{
			obj("type", "number", "minimum", 0),
			obj("type", "number", "maximum", 10),
		})))
	if rejected(compositionResult(t, schema, `{"v":-5}`)) {
		t.Error("-5 matches exactly one branch")
	}
	if !rejected(compositionResult(t, schema, `{"v":5}`)) {
		t.Error("5 matches both branches and must fail oneOf")
	}
}

func TestValidation_AllOfAndNot(t *testing.T) {
	t.Parallel()
	schema := obj("type", "object", "properties", obj(
		"v", obj("allOf", []any{obj("type", "string", "minLength", 2), obj("not", obj("enum", []any{"bad"}))})))
	if rejected(compositionResult(t, schema, `{"v":"ok"}`)) {
		t.Error("ok should pass")
	}
	if !rejected(compositionResult(t, schema, `{"v":"a"}`)) {
		t.Error("too short must fail allOf")
	}
	if !rejected(compositionResult(t, schema, `{"v":"bad"}`)) {
		t.Error("excluded value must fail not")
	}
}

func TestValidation_Const(t *testing.T) {
	t.Parallel()
	schema := obj("type", "object", "properties", obj("kind", obj("const", "circle")))
	if rejected(compositionResult(t, schema, `{"kind":"circle"}`)) {
		t.Error("matching const must pass")
	}
	if !rejected(compositionResult(t, schema, `{"kind":"square"}`)) {
		t.Error("different const must fail")
	}
}

func TestValidation_RootLevelComposition(t *testing.T) {
	t.Parallel()
	schema := obj("type", "object", "properties", obj("a", obj("type", "string"), "b", obj("type", "string")),
		"anyOf", []any{obj("required", []any{"a"}), obj("required", []any{"b"})})
	if rejected(compositionResult(t, schema, `{"b":"x"}`)) {
		t.Error("b alone satisfies anyOf")
	}
	if !rejected(compositionResult(t, schema, `{}`)) {
		t.Error("neither a nor b must fail the root anyOf")
	}
}

func TestValidation_CircularCompositionTerminates(t *testing.T) {
	t.Parallel()
	schema := obj("type", "object",
		"$defs", obj("A", obj("allOf", []any{obj("$ref", "#/$defs/A")})),
		"properties", obj("v", obj("$ref", "#/$defs/A")))
	res := compositionResult(t, schema, `{"v":1}`)
	if !rejected(res) || !strings.Contains(res, "too complex") {
		t.Errorf("cyclic allOf must be rejected as too complex, got %s", res)
	}
}

func TestComposition_BooleanSchemas(t *testing.T) {
	prop := func(schema map[string]any) map[string]any {
		return obj("type", "object", "properties", obj("v", schema))
	}
	tests := map[string]struct {
		schema map[string]any
		valid  bool
	}{
		"anyOf true":        {obj("anyOf", []any{true}), true},
		"anyOf false":       {obj("anyOf", []any{false}), false},
		"oneOf true,false":  {obj("oneOf", []any{true, false}), true},
		"oneOf true,true":   {obj("oneOf", []any{true, true}), false},
		"not false":         {obj("not", false), true},
		"not true":          {obj("not", true), false},
		"allOf true,string": {obj("allOf", []any{true, obj("type", "string")}), true},
	}
	for name, tc := range tests {
		res := compositionResult(t, prop(tc.schema), `{"v":"x"}`)
		if rejected(res) == tc.valid {
			t.Errorf("%s: valid=%v but result=%s", name, tc.valid, res)
		}
	}
}
