package finemcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Tool parameter headers (MCP 2026-07-28, x-mcp-header).
//
// A tool's inputSchema may mark a primitive property with
//
//	"region": {"type": "string", "x-mcp-header": "Region"}
//
// Streamable HTTP clients then mirror the argument's value into an
// "Mcp-Param-Region" request header, so that proxies and gateways can route
// on it without parsing the body. Servers validate that the header and the
// body agree. Headers are visible to every intermediary: never mark a secret.

const (
	// ParamHeaderPrefix is the prefix of every tool parameter header.
	ParamHeaderPrefix = "Mcp-Param-"

	// maxSafeInteger is the largest integer a header-mirrored value may hold
	// (2^53-1), the limit of exact integer representation in JSON numbers.
	maxSafeInteger = 1<<53 - 1

	paramHeaderSchemaKey = "x-mcp-header"
	base64Prefix         = "=?base64?"
	base64Suffix         = "?="
)

// ParamHeader describes one x-mcp-header declaration in a tool's input schema.
type ParamHeader struct {
	// Name is the header name suffix, as declared (e.g. "Region").
	Name string
	// Path locates the argument: successive "properties" keys from the root.
	Path []string
	// Type is the JSON Schema type: "string", "integer" or "boolean".
	Type string
}

// HeaderName returns the full HTTP header name, e.g. "Mcp-Param-Region".
func (p ParamHeader) HeaderName() string {
	return http.CanonicalHeaderKey(ParamHeaderPrefix + p.Name)
}

// ParamHeaders returns the x-mcp-header declarations of a tool input schema
// in declaration-independent (name-sorted) order. It returns an error when a
// declaration is invalid: a name that is empty, not an RFC 9110 token or
// duplicated (ignoring case); a property that is not an integer, string or
// boolean; or an annotation that is not reachable through "properties" keys
// alone (for example under items, $ref, allOf, anyOf, oneOf, not or if).
// A type array such as ["string","null"] is accepted when it names exactly one
// supported type next to optional "null".
func ParamHeaders(schema any) ([]ParamHeader, error) {
	root, ok := normalizeSchema(schema)
	if !ok {
		return nil, nil
	}
	var (
		out  []ParamHeader
		seen = map[string]string{}
	)
	if err := scanParamHeaders(root, nil, true, &out, seen); err != nil {
		return nil, err
	}
	sortParamHeaders(out)
	return out, nil
}

// normalizeSchema turns any JSON-encodable schema value into a generic map.
func normalizeSchema(schema any) (map[string]any, bool) {
	switch v := schema.(type) {
	case nil:
		return nil, false
	case map[string]any:
		return v, true
	}
	b, err := json.Marshal(schema)
	if err != nil {
		return nil, false
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil || m == nil {
		return nil, false
	}
	return m, true
}

// valueKeywords hold instance data, not subschemas; they are never scanned.
var valueKeywords = map[string]bool{"enum": true, "const": true, "default": true, "examples": true}

func scanParamHeaders(node map[string]any, path []string, reachable bool, out *[]ParamHeader, seen map[string]string) error {
	if raw, has := node[paramHeaderSchemaKey]; has {
		if !reachable {
			return errors.New("x-mcp-header is only allowed on properties reachable through \"properties\" keys")
		}
		if len(path) == 0 {
			return errors.New("x-mcp-header cannot annotate the schema root")
		}
		name, _ := raw.(string)
		if err := validateParamHeaderName(name); err != nil {
			return err
		}
		typ, err := paramHeaderType(node["type"])
		if err != nil {
			return fmt.Errorf("x-mcp-header %q: %w", name, err)
		}
		lower := strings.ToLower(name)
		if prev, dup := seen[lower]; dup {
			return fmt.Errorf("x-mcp-header %q duplicates %q (names are case-insensitive)", name, prev)
		}
		seen[lower] = name
		*out = append(*out, ParamHeader{Name: name, Path: append([]string(nil), path...), Type: typ})
	}
	for key, val := range node {
		if valueKeywords[key] {
			continue
		}
		if key == "properties" {
			props, _ := val.(map[string]any)
			for pname, pv := range props {
				child, ok := pv.(map[string]any)
				if !ok {
					continue
				}
				if err := scanParamHeaders(child, append(path[:len(path):len(path)], pname), reachable, out, seen); err != nil {
					return err
				}
			}
			continue
		}
		if err := scanUnreachable(val, out, seen); err != nil {
			return err
		}
	}
	return nil
}

// scanUnreachable walks subschemas that are not reachable through
// "properties" and rejects any x-mcp-header found there.
func scanUnreachable(v any, out *[]ParamHeader, seen map[string]string) error {
	switch t := v.(type) {
	case map[string]any:
		return scanParamHeaders(t, nil, false, out, seen)
	case []any:
		for _, e := range t {
			if err := scanUnreachable(e, out, seen); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateParamHeaderName(name string) error {
	if name == "" {
		return errors.New("x-mcp-header name must be a non-empty string")
	}
	for i := 0; i < len(name); i++ {
		if !isTokenChar(name[i]) {
			return fmt.Errorf("x-mcp-header name %q is not a valid HTTP token", name)
		}
	}
	return nil
}

// isTokenChar reports whether c is an RFC 9110 tchar.
func isTokenChar(c byte) bool {
	switch {
	case c >= '0' && c <= '9', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		return true
	}
	return strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0
}

func paramHeaderType(t any) (string, error) {
	var types []string
	switch v := t.(type) {
	case string:
		types = []string{v}
	case []any:
		for _, e := range v {
			s, ok := e.(string)
			if !ok {
				return "", errors.New("unsupported property type")
			}
			types = append(types, s)
		}
	default:
		return "", errors.New("property must declare type integer, string or boolean")
	}
	found := ""
	for _, s := range types {
		switch s {
		case "null":
		case "string", "integer", "boolean":
			if found != "" && found != s {
				return "", errors.New("property must have a single supported type")
			}
			found = s
		default:
			return "", fmt.Errorf("type %q is not allowed (use integer, string or boolean)", s)
		}
	}
	if found == "" {
		return "", errors.New("property must declare type integer, string or boolean")
	}
	return found, nil
}

func sortParamHeaders(h []ParamHeader) {
	for i := 1; i < len(h); i++ {
		for j := i; j > 0 && strings.ToLower(h[j].Name) < strings.ToLower(h[j-1].Name); j-- {
			h[j], h[j-1] = h[j-1], h[j]
		}
	}
}

// lookupArg follows path through nested argument objects.
func lookupArg(args map[string]any, path []string) (any, bool) {
	var cur any = args
	for _, k := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[k]; !ok {
			return nil, false
		}
	}
	return cur, true
}

// EncodeParamHeaderValue renders an argument value for an Mcp-Param header.
// ok is false when the header must be omitted (absent or null value). It
// returns an error for a value that does not match the declared type or that
// is an integer outside ±(2^53-1).
func EncodeParamHeaderValue(p ParamHeader, v any) (value string, ok bool, err error) {
	if v == nil {
		return "", false, nil
	}
	switch p.Type {
	case "string":
		s, isStr := v.(string)
		if !isStr {
			return "", false, fmt.Errorf("argument for %s must be a string", p.HeaderName())
		}
		return encodeHeaderString(s), true, nil
	case "boolean":
		b, isBool := v.(bool)
		if !isBool {
			return "", false, fmt.Errorf("argument for %s must be a boolean", p.HeaderName())
		}
		return strconv.FormatBool(b), true, nil
	case "integer":
		n, isInt := asSafeInteger(v)
		if !isInt {
			return "", false, fmt.Errorf("argument for %s must be an integer within ±(2^53-1)", p.HeaderName())
		}
		return strconv.FormatInt(n, 10), true, nil
	}
	return "", false, fmt.Errorf("unsupported type %q", p.Type)
}

func asSafeInteger(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		if n != math.Trunc(n) || math.Abs(n) > maxSafeInteger {
			return 0, false
		}
		return int64(n), true
	case json.Number:
		i, err := strconv.ParseInt(n.String(), 10, 64)
		if err != nil || i > maxSafeInteger || i < -maxSafeInteger {
			return 0, false
		}
		return i, true
	case int:
		return asSafeInteger(float64(n))
	case int64:
		if n > maxSafeInteger || n < -maxSafeInteger {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

// encodeHeaderString returns s unchanged when it is safe as a plain header
// value, and as =?base64?<base64 of UTF-8>?= otherwise: for non-ASCII or
// control characters, leading or trailing whitespace, or a value that would
// itself be mistaken for the base64 form.
func encodeHeaderString(s string) string {
	if needsBase64(s) {
		return base64Prefix + base64.StdEncoding.EncodeToString([]byte(s)) + base64Suffix
	}
	return s
}

func needsBase64(s string) bool {
	if s == "" {
		return false
	}
	if s[0] == ' ' || s[0] == '\t' || s[len(s)-1] == ' ' || s[len(s)-1] == '\t' {
		return true
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x20 || c > 0x7e {
			return true
		}
	}
	return isBase64Form(s)
}

func isBase64Form(s string) bool {
	return len(s) >= len(base64Prefix)+len(base64Suffix) &&
		strings.HasPrefix(s, base64Prefix) && strings.HasSuffix(s, base64Suffix)
}

// decodeHeaderString reverses encodeHeaderString. A plain value must hold
// only visible ASCII (interior spaces allowed).
func decodeHeaderString(h string) (string, error) {
	if isBase64Form(h) {
		raw := h[len(base64Prefix) : len(h)-len(base64Suffix)]
		b, err := base64.StdEncoding.DecodeString(raw)
		if err != nil {
			return "", errors.New("invalid base64 value")
		}
		if !utf8.Valid(b) {
			return "", errors.New("base64 value is not valid UTF-8")
		}
		return string(b), nil
	}
	for i := 0; i < len(h); i++ {
		if c := h[i]; c < 0x20 || c > 0x7e {
			return "", errors.New("value has invalid characters (use the =?base64?...?= form)")
		}
	}
	return h, nil
}

// ParamHeaderValues returns the headers a client must send for the given
// tool arguments, keyed by canonical header name. Absent and null arguments
// produce no header.
func ParamHeaderValues(decls []ParamHeader, args map[string]any) (http.Header, error) {
	out := http.Header{}
	for _, d := range decls {
		v, present := lookupArg(args, d.Path)
		if !present {
			continue
		}
		enc, ok, err := EncodeParamHeaderValue(d, v)
		if err != nil {
			return nil, err
		}
		if ok {
			out.Set(d.HeaderName(), enc)
		}
	}
	return out, nil
}

// CheckParamHeaders validates request headers against the tool arguments in
// the body. Every declared parameter must agree exactly: a header without a
// body value, a body value without a header, a repeated or malformed header,
// or a differing value is an error. Integers compare numerically. Mcp-Param
// headers that no declaration mentions are ignored.
func CheckParamHeaders(h http.Header, decls []ParamHeader, args map[string]any) error {
	for _, d := range decls {
		name := d.HeaderName()
		vals := h.Values(name)
		if len(vals) > 1 {
			return fmt.Errorf("%s header appears more than once", name)
		}
		body, present := lookupArg(args, d.Path)
		if present && body == nil {
			present = false
		}
		switch {
		case len(vals) == 0 && !present:
			continue
		case len(vals) == 0:
			return fmt.Errorf("missing %s header", name)
		case !present:
			return fmt.Errorf("%s header is set but the argument is absent", name)
		}
		if err := matchParamHeader(d, vals[0], body); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}

func matchParamHeader(d ParamHeader, header string, body any) error {
	errMismatch := errors.New("header does not match the argument")
	switch d.Type {
	case "string":
		got, err := decodeHeaderString(header)
		if err != nil {
			return err
		}
		if s, ok := body.(string); !ok || s != got {
			return errMismatch
		}
	case "boolean":
		b, ok := body.(bool)
		if !ok || header != strconv.FormatBool(b) {
			return errMismatch
		}
	case "integer":
		want, ok := asSafeInteger(body)
		if !ok {
			return errMismatch
		}
		got, err := strconv.ParseInt(header, 10, 64)
		if err != nil || got != want {
			return errMismatch
		}
	}
	return nil
}

// ToolParamHeaders returns the x-mcp-header declarations of a registered
// tool, or nil when the tool is unknown or declares none.
func (s *Server) ToolParamHeaders(name string) []ParamHeader {
	s.mu.RLock()
	t := s.tools[name]
	s.mu.RUnlock()
	if t == nil {
		return nil
	}
	decls, _ := ParamHeaders(t.InputSchema)
	return decls
}

type ctxKeyRequestHeaders struct{}

// WithRequestHeaders returns a context asking a header-capable transport to
// add h to the HTTP request it sends for this call. Transports without HTTP
// headers ignore it. The client uses it for Mcp-Param headers.
func WithRequestHeaders(ctx context.Context, h http.Header) context.Context {
	if len(h) == 0 {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyRequestHeaders{}, h)
}

// RequestHeadersFromCtx returns the headers set by WithRequestHeaders.
func RequestHeadersFromCtx(ctx context.Context) http.Header {
	h, _ := ctx.Value(ctxKeyRequestHeaders{}).(http.Header)
	return h
}

// ParamHeaderNames returns the Mcp-Param-* header names declared by all
// registered tools, sorted and without duplicates. Browser-based clients can
// only send them cross-origin when CORSOptions.AllowedHeaders lists them, and
// CORS allow-lists cannot use a prefix wildcard:
//
//	transport.CORSOptions{AllowedHeaders: append(transport.DefaultAllowedHeaders(), srv.ParamHeaderNames()...)}
func (s *Server) ParamHeaderNames() []string {
	s.mu.RLock()
	tools := make([]*Tool, 0, len(s.tools))
	for _, t := range s.tools {
		tools = append(tools, t)
	}
	s.mu.RUnlock()

	seen := map[string]bool{}
	var names []string
	for _, t := range tools {
		decls, _ := ParamHeaders(t.InputSchema)
		for _, d := range decls {
			if n := d.HeaderName(); !seen[n] {
				seen[n] = true
				names = append(names, n)
			}
		}
	}
	sort.Strings(names)
	return names
}
