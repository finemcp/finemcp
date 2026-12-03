package finemcp

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
)

// MCP 2026-07-28 subscriptions: a client opens one long-lived
// subscriptions/listen request and receives list-changed and resource-updated
// notifications on its response stream.
const (
	methodSubscriptionsListen       = "subscriptions/listen"
	methodSubscriptionsAcknowledged = "notifications/subscriptions/acknowledged"
	metaKeySubscriptionID           = "io.modelcontextprotocol/subscriptionId"
)

// Exported names for the client package and external consumers.
const (
	MethodSubscriptionsListen       = methodSubscriptionsListen
	MethodSubscriptionsAcknowledged = methodSubscriptionsAcknowledged
	MetaKeySubscriptionID           = metaKeySubscriptionID
)

// SubscriptionFilter selects the notifications a subscriptions/listen stream
// delivers. Omitted fields mean "not subscribed".
type SubscriptionFilter struct {
	ToolsListChanged      bool     `json:"toolsListChanged,omitempty"`
	PromptsListChanged    bool     `json:"promptsListChanged,omitempty"`
	ResourcesListChanged  bool     `json:"resourcesListChanged,omitempty"`
	ResourceSubscriptions []string `json:"resourceSubscriptions,omitempty"`
}

// WithLongLivedRequests marks ctx as belonging to a transport that can hold a
// request's response open, such as an SSE stream. Only such transports may
// serve subscriptions/listen; the others reject it. Transports call this on
// the context they pass to [Server.HandleMessage], together with
// [WithNotificationSender] delivering to the open stream.
func WithLongLivedRequests(ctx context.Context) context.Context {
	return context.WithValue(ctx, ctxKeyLongLived, true)
}

func longLivedFromCtx(ctx context.Context) bool {
	v, _ := ctx.Value(ctxKeyLongLived).(bool)
	return v
}

var listenSeq atomic.Uint64

// handleSubscriptionsListen serves subscriptions/listen. It sends the
// acknowledgement, then holds the request open delivering notifications until
// the request context ends (client disconnect or cancellation), and finally
// returns the graceful-end result.
func (s *Server) handleSubscriptionsListen(ctx context.Context, req *JSONRPCRequest) (*JSONRPCResponse, error) {
	rm := RequestMetaFromCtx(ctx)
	if rm == nil || !isStatelessVersion(rm.ProtocolVersion) {
		return NewErrorResponse(req.ID, ErrCodeMethodNotFound, "method not found: "+req.Method), nil
	}
	sender := NotificationSenderFromCtx(ctx)
	if !longLivedFromCtx(ctx) || sender == nil {
		return NewErrorResponse(req.ID, ErrCodeInvalidRequest,
			"subscriptions/listen requires a transport that supports streaming responses"), nil
	}
	if req.IsNotification() || req.ID == nil {
		return NewErrorResponse(req.ID, ErrCodeInvalidRequest, "subscriptions/listen must be a request"), nil
	}

	var params struct {
		Notifications *SubscriptionFilter `json:"notifications"`
	}
	if req.Params == nil {
		return NewErrorResponse(req.ID, ErrCodeInvalidParams, "missing params"), nil
	}
	if err := json.Unmarshal(req.Params, &params); err != nil || params.Notifications == nil {
		return NewErrorResponse(req.ID, ErrCodeInvalidParams, "params.notifications is required"), nil
	}

	agreed := s.agreedFilter(ctx, *params.Notifications)

	key := fmt.Sprintf("listen-%d", listenSeq.Add(1))
	subMeta := map[string]any{metaKeySubscriptionID: req.ID}

	// Notifications raised while the acknowledgement is being sent wait on
	// the gate, so the acknowledgement is always the first message.
	var gate sync.Mutex
	gate.Lock()
	deliver := func(n *JSONRPCNotification) {
		gate.Lock()
		gate.Unlock() //nolint:staticcheck // wait for the acknowledgement
		sender(tagNotification(n, subMeta))
	}
	filtered := func(n *JSONRPCNotification) {
		switch n.Method {
		case methodToolsListChanged:
			if !agreed.ToolsListChanged {
				return
			}
		case methodPromptsListChanged:
			if !agreed.PromptsListChanged {
				return
			}
		case methodResourcesListChanged:
			if !agreed.ResourcesListChanged {
				return
			}
		case methodResourcesUpdated:
			// Already routed by URI through Subscribe.
		default:
			return // roots/list_changed and anything else is not part of listen
		}
		deliver(n)
	}

	if err := s.AddSender(key, filtered); err != nil {
		gate.Unlock()
		return NewErrorResponse(req.ID, ErrCodeInternalError, err.Error()), nil
	}
	defer s.RemoveSender(key)
	for _, uri := range agreed.ResourceSubscriptions {
		if err := s.Subscribe(key, uri, filtered); err != nil {
			gate.Unlock()
			return NewErrorResponse(req.ID, ErrCodeInternalError, err.Error()), nil
		}
	}
	defer s.UnsubscribeAll(key)

	sender(&JSONRPCNotification{
		JSONRPC: jsonrpcVersion,
		Method:  methodSubscriptionsAcknowledged,
		Params: map[string]any{
			"_meta":         subMeta,
			"notifications": agreed,
		},
	})
	gate.Unlock()

	<-ctx.Done()

	return NewResponse(req.ID, map[string]any{
		"resultType": ResultTypeComplete,
		"_meta":      subMeta,
	}), nil
}

// agreedFilter returns the subset of the requested filter this server honors
// for the caller. Resource subscriptions need WithResourceSubscriptions, and
// URIs hidden from the caller's tenant are dropped, as resources/subscribe
// reports them as not found.
func (s *Server) agreedFilter(ctx context.Context, want SubscriptionFilter) SubscriptionFilter {
	agreed := SubscriptionFilter{
		ToolsListChanged:     want.ToolsListChanged,
		PromptsListChanged:   want.PromptsListChanged,
		ResourcesListChanged: want.ResourcesListChanged,
	}
	if !s.enableSubs {
		return agreed
	}
	f := itemFilterFromCtx(ctx)
	seen := make(map[string]bool, len(want.ResourceSubscriptions))
	for _, uri := range want.ResourceSubscriptions {
		if uri == "" || seen[uri] {
			continue
		}
		seen[uri] = true
		if f != nil && !s.resourceVisible(f, uri) {
			continue
		}
		agreed.ResourceSubscriptions = append(agreed.ResourceSubscriptions, uri)
	}
	return agreed
}

// resourceVisible reports whether the tenant filter allows the resource or the
// template that would serve uri.
func (s *Server) resourceVisible(f *ItemFilter, uri string) bool {
	s.mu.RLock()
	resource := s.resources[uri]
	s.mu.RUnlock()
	if resource != nil {
		return f.AllowResource(resource)
	}
	if tmpl := s.findTemplateForURI(uri); tmpl != nil {
		return f.AllowResourceTemplate(tmpl)
	}
	return true
}

// tagNotification returns a copy of n whose params carry subMeta under _meta.
func tagNotification(n *JSONRPCNotification, subMeta map[string]any) *JSONRPCNotification {
	params := map[string]any{"_meta": subMeta}
	switch p := n.Params.(type) {
	case nil:
	case ResourceUpdatedParams:
		params["uri"] = p.URI
	default:
		if raw, err := json.Marshal(p); err == nil {
			var m map[string]any
			if json.Unmarshal(raw, &m) == nil {
				for k, v := range m {
					params[k] = v
				}
				params["_meta"] = subMeta
			}
		}
	}
	return &JSONRPCNotification{JSONRPC: n.JSONRPC, Method: n.Method, Params: params}
}
