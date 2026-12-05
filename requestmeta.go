package finemcp

import (
	"context"
	"encoding/json"
	"fmt"
)

// Per-request _meta keys introduced by MCP 2026-07-28. They replace the
// state negotiated by the removed initialize handshake.
const (
	metaKeyProtocolVersion    = "io.modelcontextprotocol/protocolVersion"
	metaKeyClientCapabilities = "io.modelcontextprotocol/clientCapabilities"
	metaKeyClientInfo         = "io.modelcontextprotocol/clientInfo"
	metaKeyLogLevel           = "io.modelcontextprotocol/logLevel"
	metaKeyServerInfo         = "io.modelcontextprotocol/serverInfo"
)

// Exported names of the per-request _meta keys, for the client package and
// external consumers.
const (
	MetaKeyProtocolVersion    = metaKeyProtocolVersion
	MetaKeyClientCapabilities = metaKeyClientCapabilities
	MetaKeyClientInfo         = metaKeyClientInfo
	MetaKeyLogLevel           = metaKeyLogLevel
	MetaKeyServerInfo         = metaKeyServerInfo
)

// statelessProtocolVersion is the first protocol version in which requests
// carry their own protocol metadata instead of relying on initialize.
const statelessProtocolVersion = "2026-07-28"

// RequestMeta is the protocol metadata a client attaches to a single request
// (MCP 2026-07-28). Read it in a handler with RequestMetaFromCtx.
type RequestMeta struct {
	// ProtocolVersion is the protocol version the client is speaking.
	ProtocolVersion string
	// ClientCapabilities are the capabilities the client declares for this request.
	ClientCapabilities ClientCaps
	// ClientInfo identifies the client. Optional; nil when not sent.
	ClientInfo *ProcessInfo
	// LogLevel is the minimum severity of log notifications the client wants
	// for this request. Empty means the client wants none.
	LogLevel LogLevel

	hasClientCapabilities bool
}

// RequestMetaFromCtx returns the per-request protocol metadata, or nil when
// the request did not carry io.modelcontextprotocol/protocolVersion.
func RequestMetaFromCtx(ctx context.Context) *RequestMeta {
	v, _ := ctx.Value(ctxKeyRequestMeta).(*RequestMeta)
	return v
}

func withRequestMeta(ctx context.Context, rm *RequestMeta) context.Context {
	return context.WithValue(ctx, ctxKeyRequestMeta, rm)
}

// parseRequestMeta extracts the 2026-07-28 per-request keys from a _meta map.
// It returns (nil, nil) when protocolVersion is absent, which means the request
// follows the handshake-based flow. Unrelated _meta keys are ignored.
func parseRequestMeta(meta map[string]any) (*RequestMeta, error) {
	raw, ok := meta[metaKeyProtocolVersion]
	if !ok {
		return nil, nil
	}
	version, ok := raw.(string)
	if !ok || version == "" {
		return nil, fmt.Errorf("_meta.%s must be a non-empty string", metaKeyProtocolVersion)
	}
	rm := &RequestMeta{ProtocolVersion: version}

	if v, ok := meta[metaKeyClientCapabilities]; ok {
		var caps ClientCaps
		if err := remarshal(v, &caps); err != nil {
			return nil, fmt.Errorf("_meta.%s is invalid", metaKeyClientCapabilities)
		}
		rm.ClientCapabilities = caps
		rm.hasClientCapabilities = true
	}
	if v, ok := meta[metaKeyClientInfo]; ok {
		var info ProcessInfo
		if err := remarshal(v, &info); err != nil {
			return nil, fmt.Errorf("_meta.%s is invalid", metaKeyClientInfo)
		}
		rm.ClientInfo = &info
	}
	if v, ok := meta[metaKeyLogLevel]; ok {
		str, _ := v.(string)
		if !validLogLevels[LogLevel(str)] {
			return nil, fmt.Errorf("_meta.%s is not a valid log level", metaKeyLogLevel)
		}
		rm.LogLevel = LogLevel(str)
	}
	return rm, nil
}

// hasStatelessMeta reports whether request params carry a 2026-07-28 (or
// later) io.modelcontextprotocol/protocolVersion in _meta.
func hasStatelessMeta(params json.RawMessage) bool {
	if len(params) == 0 {
		return false
	}
	var p struct {
		Meta map[string]any `json:"_meta"`
	}
	if json.Unmarshal(params, &p) != nil {
		return false
	}
	v, _ := p.Meta[metaKeyProtocolVersion].(string)
	return v != "" && isStatelessVersion(v)
}

// IsStatelessRequest reports whether a raw JSON-RPC message carries a
// 2026-07-28 (or later) protocolVersion in params._meta. Transports use it to
// route requests that need streaming, such as subscriptions/listen.
func IsStatelessRequest(msg []byte) bool {
	var m struct {
		Params json.RawMessage `json:"params"`
	}
	return json.Unmarshal(msg, &m) == nil && hasStatelessMeta(m.Params)
}

// IsBroadcastNotification reports whether method is a notification the server
// broadcasts to connected clients before MCP 2026-07-28 and delivers only on a
// subscriptions/listen stream from then on.
func IsBroadcastNotification(method string) bool {
	switch method {
	case methodToolsListChanged, methodPromptsListChanged, methodResourcesListChanged, methodResourcesUpdated:
		return true
	}
	return false
}

// remarshal converts a decoded-JSON value into a typed struct.
func remarshal(v any, out any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// IsStatelessVersion reports whether a protocol version (YYYY-MM-DD) uses
// per-request metadata instead of the initialize handshake (MCP 2026-07-28
// and later).
func IsStatelessVersion(v string) bool { return isStatelessVersion(v) }

// isStatelessVersion reports whether a protocol version uses per-request
// metadata rather than the initialize handshake. Versions are YYYY-MM-DD
// strings, so lexical order is chronological.
func isStatelessVersion(v string) bool {
	return v >= statelessProtocolVersion
}

// supportsVersion reports whether the server supports the exact version.
func (s *Server) supportsVersion(v string) bool {
	for _, sv := range s.supportedVersions {
		if sv == v {
			return true
		}
	}
	return false
}

// unsupportedProtocolVersionData is the error data of an
// UnsupportedProtocolVersionError.
type unsupportedProtocolVersionData struct {
	Supported []string `json:"supported"`
	Requested string   `json:"requested"`
}

func (s *Server) unsupportedVersionResponse(id any, requested string) *JSONRPCResponse {
	resp := NewErrorResponse(id, ErrCodeUnsupportedProtocolVersion,
		"unsupported protocol version: "+requested)
	resp.Error.Data = unsupportedProtocolVersionData{
		Supported: append([]string(nil), s.supportedVersions...),
		Requested: requested,
	}
	return resp
}

// cacheableMethods lists the methods whose results must carry ttlMs and
// cacheScope in MCP 2026-07-28 (server/discover builds its own result).
var cacheableMethods = map[string]bool{
	methodToolsList:              true,
	methodPromptsList:            true,
	methodResourcesList:          true,
	methodResourcesRead:          true,
	methodResourcesTemplatesList: true,
}

// decorateResult adds the 2026-07-28 result fields to a successful response:
// resultType on every result, and ttlMs/cacheScope on cacheable ones. Fields
// the handler already set are left alone. A result that cannot be re-encoded
// as a JSON object is returned unchanged.
func (s *Server) decorateResult(method string, resp *JSONRPCResponse) {
	if resp.Error != nil || resp.Result == nil {
		return
	}
	b, err := json.Marshal(resp.Result)
	if err != nil {
		return
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(b, &obj); err != nil || obj == nil {
		return
	}
	setDefault := func(key string, v any) {
		if _, ok := obj[key]; ok {
			return
		}
		if enc, err := json.Marshal(v); err == nil {
			obj[key] = enc
		}
	}
	setDefault("resultType", ResultTypeComplete)
	s.addServerInfoMeta(obj)
	if string(obj["resultType"]) == `"`+ResultTypeInputRequired+`"` {
		// Not a final result: nothing to cache.
		resp.Result = obj
		return
	}
	if cacheableMethods[method] {
		setDefault("ttlMs", s.cacheTTLMs)
		setDefault("cacheScope", s.listCacheScope())
	}
	resp.Result = obj
}

// listCacheScope returns the cacheScope for list and read results. When
// authentication or tenant resolution is configured, results can differ per
// caller, so they must not be cached by shared intermediaries.
func (s *Server) listCacheScope() string {
	if checker, _ := s.authChecker.Load().(AuthChecker); checker != nil {
		return CacheScopePrivate
	}
	if resolver, _ := s.tenantResolver.Load().(TenantResolver); resolver != nil {
		return CacheScopePrivate
	}
	return CacheScopePublic
}

// addServerInfoMeta puts the server's identity into the result's _meta under
// io.modelcontextprotocol/serverInfo, keeping any _meta the handler set.
func (s *Server) addServerInfoMeta(obj map[string]json.RawMessage) {
	meta := map[string]json.RawMessage{}
	if raw, ok := obj["_meta"]; ok {
		if err := json.Unmarshal(raw, &meta); err != nil || meta == nil {
			return // _meta is not an object; leave the result alone
		}
	}
	if _, ok := meta[metaKeyServerInfo]; ok {
		return
	}
	info, err := json.Marshal(s.processInfo())
	if err != nil {
		return
	}
	meta[metaKeyServerInfo] = info
	if enc, err := json.Marshal(meta); err == nil {
		obj["_meta"] = enc
	}
}

// logLevelSeverity orders log levels from least (0) to most severe.
var logLevelSeverity = map[LogLevel]int{
	LogLevelDebug: 0, LogLevelInfo: 1, LogLevelNotice: 2, LogLevelWarning: 3,
	LogLevelError: 4, LogLevelCritical: 5, LogLevelAlert: 6, LogLevelEmergency: 7,
}
