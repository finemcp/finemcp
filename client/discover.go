package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/finemcp/finemcp"
)

// errDiscoverUnavailable signals that the server cannot be used statelessly
// (it lacks server/discover, or does not list the requested version), so the
// client should fall back to the initialize handshake.
var errDiscoverUnavailable = errors.New("client: server/discover not available")

// Discover sends a server/discover request (MCP 2026-07-28) and returns the
// server's supported versions, capabilities, identity and cache hints.
func (c *Client) Discover(ctx context.Context) (*finemcp.DiscoverResult, error) {
	if err := c.requireInit(); err != nil {
		return nil, err
	}
	var result finemcp.DiscoverResult
	if err := c.call(ctx, finemcp.MethodServerDiscover, struct{}{}, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// initializeStateless discovers the server and, when it supports the
// requested protocol version, switches the client to stateless mode.
func (c *Client) initializeStateless(ctx context.Context) (*finemcp.InitializeResult, error) {
	var d finemcp.DiscoverResult
	if err := c.callDirect(ctx, finemcp.MethodServerDiscover, struct{}{}, &d); err != nil {
		// Servers that predate server/discover answer with an RPC error, or
		// reject the session-less request at the HTTP layer. Either way the
		// handshake is the way forward; only a cancelled context is final.
		if ctx.Err() != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %v", errDiscoverUnavailable, err)
	}
	if !slices.Contains(d.SupportedVersions, c.opts.ProtocolVersion) {
		// Downgrade: the initialize handshake lets the server pick a version
		// it supports.
		return nil, errDiscoverUnavailable
	}
	c.applyDiscover(&d)
	return &finemcp.InitializeResult{
		ProtocolVersion: c.opts.ProtocolVersion,
		Capabilities:    d.Capabilities,
		ServerInfo:      d.ServerInfo,
		Instructions:    d.Instructions,
	}, nil
}

// applyDiscover records a discover result as the client's session state.
func (c *Client) applyDiscover(d *finemcp.DiscoverResult) {
	if d.ServerInfo.Name == "" {
		// Other SDKs carry the server identity only in result _meta.
		if raw, ok := d.Meta[finemcp.MetaKeyServerInfo]; ok {
			if b, err := json.Marshal(raw); err == nil {
				_ = json.Unmarshal(b, &d.ServerInfo)
			}
		}
	}
	c.sessionMu.Lock()
	c.serverInfo = d.ServerInfo
	c.serverCaps = d.Capabilities
	c.negotiatedVer = c.opts.ProtocolVersion
	c.instructions = d.Instructions
	c.sessionMu.Unlock()
	c.stateless.Store(true)
	c.initialized.Store(true)
}

// rediscoverSession refreshes session state after a reconnect. The read loop
// is not running during reconnection, so it sends and receives directly.
func (c *Client) rediscoverSession(ctx context.Context) error {
	params, err := c.outboundParams(ctx, finemcp.MethodServerDiscover, struct{}{})
	if err != nil {
		return fmt.Errorf("prepare discover request: %w", err)
	}
	c.mu.Lock()
	c.idSeq++
	id := fmt.Sprintf("c-%d", c.idSeq)
	c.mu.Unlock()

	data, err := json.Marshal(struct {
		JSONRPC string `json:"jsonrpc"`
		ID      string `json:"id"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{"2.0", id, finemcp.MethodServerDiscover, params})
	if err != nil {
		return fmt.Errorf("marshal discover request: %w", err)
	}
	if err := c.transport.Send(ctx, data); err != nil {
		return fmt.Errorf("send discover request: %w", err)
	}
	respData, err := c.transport.Receive(ctx)
	if err != nil {
		return fmt.Errorf("receive discover response: %w", err)
	}
	var resp finemcp.JSONRPCResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return fmt.Errorf("unmarshal discover response: %w", err)
	}
	if resp.Error != nil {
		return fmt.Errorf("discover error: code=%d, message=%s", resp.Error.Code, resp.Error.Message)
	}
	raw, err := json.Marshal(resp.Result)
	if err != nil {
		return fmt.Errorf("marshal discover result: %w", err)
	}
	var d finemcp.DiscoverResult
	if err := json.Unmarshal(raw, &d); err != nil {
		return fmt.Errorf("unmarshal discover result: %w", err)
	}
	if !slices.Contains(d.SupportedVersions, c.opts.ProtocolVersion) {
		return fmt.Errorf("%w: requested %s, server supports %v",
			ErrUnsupportedProtocolVersion, c.opts.ProtocolVersion, d.SupportedVersions)
	}
	c.applyDiscover(&d)
	return nil
}

// outboundParams prepares request params for sending. It injects the
// per-request _meta keys of MCP 2026-07-28 (once the client is stateless, or
// for the server/discover request that establishes statelessness) and the
// W3C trace context when propagation is enabled.
func (c *Client) outboundParams(ctx context.Context, method string, params any) (any, error) {
	useMeta := c.stateless.Load() ||
		(method == finemcp.MethodServerDiscover && finemcp.IsStatelessVersion(c.opts.ProtocolVersion))
	if !useMeta {
		if c.shouldPropagateTrace() {
			return marshalWithMeta(ctx, params, true)
		}
		return params, nil
	}

	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	m := map[string]any{}
	if params != nil && string(raw) != "null" {
		if err := json.Unmarshal(raw, &m); err != nil {
			return json.RawMessage(raw), nil // not a JSON object; leave untouched
		}
	}
	meta, _ := m["_meta"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
	}
	setDefaultMeta(meta, finemcp.MetaKeyProtocolVersion, c.opts.ProtocolVersion)
	setDefaultMeta(meta, finemcp.MetaKeyClientCapabilities, c.opts.Capabilities)
	setDefaultMeta(meta, finemcp.MetaKeyClientInfo, c.opts.ClientInfo)
	if lvl := c.logLevel.Load(); lvl != nil {
		setDefaultMeta(meta, finemcp.MetaKeyLogLevel, string(*lvl))
	}
	if c.shouldPropagateTrace() {
		injectTraceContext(ctx, meta)
	}
	m["_meta"] = meta
	return m, nil
}

func setDefaultMeta(meta map[string]any, key string, v any) {
	if _, ok := meta[key]; !ok {
		meta[key] = v
	}
}

// inputRequiredError is the not-final result of a call that needs client
// input. It matches ErrInputRequired so callers that do not handle input
// still see the sentinel.
type inputRequiredError struct {
	requests map[string]finemcp.InputRequest
	state    string
}

func (e *inputRequiredError) Error() string { return ErrInputRequired.Error() + ": input_required" }
func (e *inputRequiredError) Unwrap() error { return ErrInputRequired }

// checkResultType rejects results that are not final. A missing resultType
// means "complete", which keeps results from pre-2026-07-28 servers working.
func checkResultType(result any) error {
	m, ok := result.(map[string]any)
	if !ok {
		return nil
	}
	rt, _ := m["resultType"].(string)
	if rt == "" || rt == finemcp.ResultTypeComplete {
		return nil
	}
	if rt == finemcp.ResultTypeTask {
		raw, err := json.Marshal(m)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInputRequired, err)
		}
		var st finemcp.TaskState
		if err := json.Unmarshal(raw, &st); err != nil || st.TaskID == "" {
			return fmt.Errorf("client: malformed task handle: %v", err)
		}
		return &taskHandleError{task: &st}
	}
	if rt != finemcp.ResultTypeInputRequired {
		return fmt.Errorf("%w: resultType=%q", ErrInputRequired, rt)
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInputRequired, err)
	}
	var in struct {
		InputRequests map[string]finemcp.InputRequest `json:"inputRequests"`
		RequestState  string                          `json:"requestState"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return fmt.Errorf("%w: malformed input_required result: %v", ErrInputRequired, err)
	}
	if len(in.InputRequests) == 0 && in.RequestState == "" {
		return fmt.Errorf("%w: input_required without inputRequests or requestState", ErrInputRequired)
	}
	return &inputRequiredError{requests: in.InputRequests, state: in.RequestState}
}
