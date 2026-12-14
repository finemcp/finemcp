package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/finemcp/finemcp"
)

// ── Options ─────────────────────────────────────────────────────────

// StreamableOption configures the Streamable HTTP handler.
type StreamableOption func(*streamableHandler)

// WithStreamableKeepAlive sets the interval for SSE keepalive comments on
// GET streams. Set to 0 to disable. Default: 30s.
func WithStreamableKeepAlive(d time.Duration) StreamableOption {
	return func(h *streamableHandler) { h.keepAlive = d }
}

// WithStreamableMaxBody sets the maximum allowed size (in bytes) for incoming
// JSON-RPC request bodies. Default: 4 MB.
func WithStreamableMaxBody(n int64) StreamableOption {
	return func(h *streamableHandler) { h.maxBodySize = n }
}

// WithStreamableSessionTimeout sets the idle timeout for sessions. Sessions
// with no activity (POST, GET, DELETE) within this duration are automatically
// terminated and cleaned up. Set to 0 to disable. Default: 10 minutes.
func WithStreamableSessionTimeout(d time.Duration) StreamableOption {
	return func(h *streamableHandler) { h.sessionTimeout = d }
}

// WithStreamableGETBufferSize sets the per-stream channel buffer size for GET
// SSE connections. If notification throughput is high or clients are slow
// readers, increase this value. Values ≤ 0 are ignored and the default of 64
// is retained. Default: 64.
func WithStreamableGETBufferSize(n int) StreamableOption {
	return func(h *streamableHandler) {
		if n > 0 {
			h.getBufferSize = n
		}
	}
}

// WithStreamableOriginValidator sets a function that validates the Origin header
// on incoming requests. The function receives the Origin value and returns true
// if the origin is allowed.
//
// Without this option all origins are accepted, with one exception: a server
// started by StartStreamable on a loopback or wildcard address rejects
// non-loopback origins by default (see StartStreamable). Passing this option
// replaces that default; a nil fn, like func(string) bool { return true },
// accepts every origin there.
//
// Security: The MCP spec requires servers to validate Origin headers to prevent
// DNS rebinding attacks. Note that requests without an Origin header are always
// allowed, as non-browser clients (CLIs, SDKs) legitimately omit it.
func WithStreamableOriginValidator(fn func(origin string) bool) StreamableOption {
	return func(h *streamableHandler) { h.originValidator, h.originExplicit = fn, true }
}

// WithStreamableLoopbackProtection applies the loopback default of
// StartStreamable (see there) to a handler built with StreamableHandler, which
// cannot know where it is served. Use it when you mount the handler on your own
// http.Server for a local or development server: non-loopback Origin and Host
// headers are rejected, origins from WithStreamableCORS and hosts from
// WithStreamableAllowedHosts are accepted, and WithStreamableOriginValidator
// still replaces it. Do not use it on a server reached under a public name
// unless you list that name with WithStreamableAllowedHosts.
func WithStreamableLoopbackProtection() StreamableOption {
	return func(h *streamableHandler) { h.forceProtect = true }
}

// WithStreamableAllowedHosts adds Host header names, without port, that the
// loopback default accepts besides localhost and loopback IPs. Use it when a
// reverse proxy or tunnel on the same machine forwards its public name as Host.
// It has no effect when the default is off.
func WithStreamableAllowedHosts(hosts ...string) StreamableOption {
	return func(h *streamableHandler) {
		for _, host := range hosts {
			h.allowedHosts = append(h.allowedHosts, strings.ToLower(strings.TrimSuffix(host, ".")))
		}
	}
}

// ── Session ─────────────────────────────────────────────────────────

// streamableSession represents a single Streamable HTTP client session.
//
// Notification delivery follows at-most-once semantics: notifications are
// sent to exactly one open GET SSE stream. If no streams are open, or all
// streams have full buffers, the notification is silently dropped. Clients
// must reconcile state by re-fetching after receiving list-changed events.
type streamableSession struct {
	id         string
	done       chan struct{} // closed when session is terminated
	closeOnce  sync.Once
	mu         sync.Mutex               // protects getStreams
	getStreams []*getStream             // active GET SSE streams
	idleTimer  *time.Timer              // nil when session timeout is disabled
	pending    *finemcp.PendingRequests // tracks server-to-client requests
}

// getStream represents a single GET SSE connection within a session.
type getStream struct {
	events chan []byte
	done   chan struct{}
}

// close terminates the session and all its GET streams.
func (s *streamableSession) close() {
	s.closeOnce.Do(func() {
		if s.idleTimer != nil {
			s.idleTimer.Stop()
		}
		if s.pending != nil {
			s.pending.CloseAll()
		}
		close(s.done)
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, gs := range s.getStreams {
			select {
			case <-gs.done:
			default:
				close(gs.done)
			}
		}
	})
}

// addGetStream registers a new GET SSE stream and returns it.
func (s *streamableSession) addGetStream(bufSize int) *getStream {
	gs := &getStream{
		events: make(chan []byte, bufSize),
		done:   make(chan struct{}),
	}
	s.mu.Lock()
	s.getStreams = append(s.getStreams, gs)
	s.mu.Unlock()
	return gs
}

// removeGetStream removes a GET stream from the session.
func (s *streamableSession) removeGetStream(gs *getStream) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, g := range s.getStreams {
		if g == gs {
			last := len(s.getStreams) - 1
			s.getStreams[i] = s.getStreams[last]
			s.getStreams[last] = nil // clear for GC
			s.getStreams = s.getStreams[:last]
			return
		}
	}
}

// sendToOneGetStream sends data to exactly one GET stream (round-robin is not
// required — the spec says the server must send each message on only one stream).
// Returns false if there are no active GET streams.
func (s *streamableSession) sendToOneGetStream(data []byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, gs := range s.getStreams {
		select {
		case gs.events <- data:
			return true
		case <-gs.done:
			continue
		default:
			// This stream's buffer is full; try next.
			continue
		}
	}
	return false
}

// ── Handler ─────────────────────────────────────────────────────────

// streamableHandler implements the MCP Streamable HTTP transport (spec 2025-03-26).
type streamableHandler struct {
	server          *finemcp.Server
	keepAlive       time.Duration
	maxBodySize     int64
	sessionTimeout  time.Duration
	getBufferSize   int
	originValidator func(origin string) bool
	originExplicit  bool // WithStreamableOriginValidator was given, even with nil
	forceProtect    bool // WithStreamableLoopbackProtection
	hostGuard       bool // reject non-loopback Host headers (loopback default)
	allowedHosts    []string
	corsOpts        *CORSOptions
	sessions        sync.Map // sessionID -> *streamableSession
}

// StreamableHandler returns an http.Handler that implements the MCP Streamable
// HTTP transport as defined in the MCP specification revision 2025-03-26.
//
// The handler serves a single endpoint that supports:
//   - POST — client sends JSON-RPC messages; server responds with JSON or SSE stream
//   - GET  — client opens an SSE stream for server-initiated messages
//   - DELETE — client terminates its session
//
// Session lifecycle:
//  1. Client POSTs an "initialize" request (no session ID required).
//  2. Server responds with InitializeResult + Mcp-Session-Id header.
//  3. Client includes Mcp-Session-Id on all subsequent requests.
//  4. Client may GET to open an SSE stream for server-initiated notifications.
//  5. Client DELETEs to terminate the session.
//
// Usage:
//
//	mux.Handle("/mcp", transport.StreamableHandler(server))
//	// or standalone:
//	transport.StartStreamable(ctx, server, ":8080")
func StreamableHandler(s *finemcp.Server, opts ...StreamableOption) http.Handler {
	return newStreamableHandler(s, "", opts)
}

// newStreamableHandler builds the handler once. addr is the address the server
// listens on, or "" when unknown (StreamableHandler); on a loopback addr it
// installs the default origin validator unless one was set explicitly.
func newStreamableHandler(s *finemcp.Server, addr string, opts []StreamableOption) http.Handler {
	h := &streamableHandler{
		server:         s,
		keepAlive:      30 * time.Second,
		sessionTimeout: 10 * time.Minute,
		getBufferSize:  64,
	}
	for _, opt := range opts {
		opt(h)
	}
	kind := classifyListenAddr(addr)
	if kind == bindOther && h.forceProtect {
		kind = bindLoopback
	}
	if !h.originExplicit && kind != bindOther {
		h.originValidator = loopbackOriginValidator(h.corsOpts)
		// A loopback bind has one legitimate set of Host names. A wildcard bind
		// may be a deployment behind a proxy with any public Host, so only the
		// Origin is checked there.
		h.hostGuard = kind == bindLoopback
	}
	var handler http.Handler = h
	if h.corsOpts != nil {
		handler = CORS(handler, *h.corsOpts)
	}
	return handler
}

// StartStreamable starts a standalone HTTP server with the Streamable HTTP handler.
// It blocks until ctx is cancelled and then gracefully shuts down.
// The returned error is non-nil if listening fails or graceful shutdown does not
// complete within the 5-second shutdown timeout.
//
// An empty addr listens on ":http", like http.Server.
//
// When the server is bound to a loopback address (localhost, *.localhost,
// 127.0.0.0/8 or ::1) or a wildcard one (":8080", "0.0.0.0:8080", "[::]:8080",
// which also accept connections on loopback) and WithStreamableOriginValidator
// is not given, requests whose Origin header names a non-loopback host are
// rejected with 403. This blocks DNS-rebinding attacks from web pages against
// a local server. Origins listed in WithStreamableCORS are accepted as well,
// because a CORS allow-list only sets response headers and rejects nothing
// itself; a sole "*" there accepts every origin and so turns the Origin check
// off. Requests with no Origin header are unaffected.
//
// On a loopback bind, requests whose Host header names a non-loopback host are
// rejected too, since a rebound page's same-origin requests may carry no
// Origin; WithStreamableAllowedHosts adds accepted names. Wildcard binds check
// only the Origin, because a deployed server can legitimately be reached under
// any Host. Servers bound to a specific non-loopback address, and handlers
// built with StreamableHandler, validate nothing unless configured.
func StartStreamable(ctx context.Context, s *finemcp.Server, addr string, opts ...StreamableOption) error {
	if addr == "" {
		addr = ":http" // what http.Server.ListenAndServe does
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	return serveStreamable(ctx, s, l, opts)
}

// serveStreamable serves the Streamable HTTP handler on an already bound
// listener until ctx is cancelled. The origin default is judged on the address
// the listener is actually bound to, so a host name that resolves to loopback
// is protected as well.
func serveStreamable(ctx context.Context, s *finemcp.Server, l net.Listener, opts []StreamableOption) error {
	addr := l.Addr().String()
	srv := &http.Server{
		Addr:              addr,
		Handler:           newStreamableHandler(s, addr, opts),
		ReadHeaderTimeout: 10 * time.Second, // mitigate Slowloris-style attacks
	}
	serveFailed := make(chan struct{})
	shutdownErr := make(chan error, 1)
	go func() { // #nosec G118 -- shutdown goroutine must outlive request context
		select {
		case <-ctx.Done():
		case <-serveFailed:
			return // Serve failed; nothing to shut down.
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shutdownErr <- srv.Shutdown(shutdownCtx)
	}()
	if err := srv.Serve(l); err != nil && err != http.ErrServerClosed {
		close(serveFailed)
		return err
	}
	// Return the shutdown error (nil on clean shutdown, non-nil on timeout).
	return <-shutdownErr
}

type bindKind int

const (
	bindOther    bindKind = iota // a specific non-loopback address, or unknown
	bindLoopback                 // localhost, 127.0.0.0/8, ::1
	bindWildcard                 // all interfaces: ":8080", "0.0.0.0:8080", "[::]:8080"
)

// classifyListenAddr says what kind of address a server listens on.
func classifyListenAddr(addr string) bindKind {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return bindOther
	}
	if host == "" {
		return bindWildcard
	}
	if ip := net.ParseIP(strings.SplitN(host, "%", 2)[0]); ip != nil && ip.IsUnspecified() {
		return bindWildcard
	}
	if isLoopbackHost(host) {
		return bindLoopback
	}
	return bindOther
}

// loopbackOriginValidator accepts loopback origins and, when CORS is
// configured, the origins its allow-list names.
func loopbackOriginValidator(cors *CORSOptions) func(string) bool {
	var allowed []string
	if cors != nil {
		allowed = append(allowed, cors.AllowedOrigins...)
	}
	return func(origin string) bool {
		u, err := url.Parse(origin)
		if err == nil && isLoopbackHost(u.Hostname()) {
			return true
		}
		// Same wildcard rule as CORS(): "*" counts only as the sole entry.
		if len(allowed) == 1 && allowed[0] == "*" {
			return true
		}
		for _, a := range allowed {
			if a == origin {
				return true
			}
		}
		return false
	}
}

// hostAllowed reports whether the loopback Host guard accepts host. An empty
// Host (HTTP/1.0) is accepted: browsers always send one.
func (h *streamableHandler) hostAllowed(host string) bool {
	if host == "" || isLoopbackHost(host) {
		return true
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, a := range h.allowedHosts {
		if a == host {
			return true
		}
	}
	return false
}

// hostnameOf returns the host part of a Host header value, without port or
// IPv6 brackets.
func hostnameOf(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return h
	}
	return strings.Trim(hostport, "[]")
}

// isLoopbackHost reports whether host is localhost, a *.localhost name
// (RFC 6761), or a loopback IP address.
func isLoopbackHost(host string) bool {
	host, _, _ = strings.Cut(host, "%") // drop an IPv6 zone such as ::1%lo0
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

const (
	headerSessionID   = "Mcp-Session-Id"
	headerContentType = "Content-Type"
)

// ServeHTTP routes requests based on HTTP method.
func (h *streamableHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Host validation: a DNS-rebound page's same-origin GET carries no Origin
	// header, but its Host header still names the attacker's domain.
	if h.hostGuard && !h.hostAllowed(hostnameOf(r.Host)) {
		http.Error(w, "host not allowed", http.StatusForbidden)
		return
	}
	// Origin validation (MCP spec security requirement).
	if h.originValidator != nil {
		origin := r.Header.Get("Origin")
		if origin != "" && !h.originValidator(origin) {
			http.Error(w, "origin not allowed", http.StatusForbidden)
			return
		}
	}

	switch r.Method {
	case http.MethodPost:
		h.handlePost(w, r)
	case http.MethodGet:
		h.handleGet(w, r)
	case http.MethodDelete:
		h.handleDelete(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// ── POST ────────────────────────────────────────────────────────────

// handlePost processes POST requests containing JSON-RPC messages.
func (h *streamableHandler) handlePost(w http.ResponseWriter, r *http.Request) {
	// Validate Content-Type (MCP spec requires "application/json").
	// Use mime.ParseMediaType for correct handling of parameters like
	// charset while rejecting unrelated types (e.g., application/jsonl).
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get(headerContentType))
	if mediaType != "application/json" {
		http.Error(w, "unsupported content type", http.StatusUnsupportedMediaType)
		return
	}

	// Validate Accept header.
	// Use case-insensitive comparison per RFC 7231 §3.1.1.1.
	// An empty Accept header means the client accepts any media type.
	if accept := strings.ToLower(r.Header.Get("Accept")); accept != "" &&
		!strings.Contains(accept, "application/json") &&
		!strings.Contains(accept, "text/event-stream") &&
		!strings.Contains(accept, "*/*") {
		http.Error(w, "not acceptable", http.StatusNotAcceptable)
		return
	}

	maxSize := h.maxBodySize
	if maxSize <= 0 {
		maxSize = defaultMaxBodySize
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxSize)
	defer func() { _ = r.Body.Close() }()

	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}

	if len(body) == 0 {
		http.Error(w, "empty request body", http.StatusBadRequest)
		return
	}

	// MCP 2026-07-28 requests carry their own protocol metadata and need no
	// session: validate the routing headers and process them statelessly.
	if peek, ok := peekStateless(body); ok {
		h.handleStatelessPost(w, r, body, peek)
		return
	}

	// Detect whether this is an initialize request (no session required).
	isInit := h.isInitializeRequest(body)

	// Session validation: all non-initialize requests require a valid session.
	var session *streamableSession
	sessionID := r.Header.Get(headerSessionID)

	if isInit {
		// Initialize creates a new session. A repeated initialize from the same
		// client creates a separate session; the previous session remains until
		// it is explicitly DELETEd or expires via idle timeout.
		session, err = h.createSession()
		if err != nil {
			http.Error(w, "failed to create session", http.StatusInternalServerError)
			return
		}
	} else {
		if sessionID == "" {
			http.Error(w, "missing Mcp-Session-Id header", http.StatusBadRequest)
			return
		}
		sessionVal, ok := h.sessions.Load(sessionID)
		if !ok {
			http.Error(w, "unknown or expired session", http.StatusNotFound)
			return
		}
		session = sessionVal.(*streamableSession)
	}

	// Guard against using a session that was concurrently closed
	// (e.g., by idle timeout or DELETE) between the map lookup and here.
	select {
	case <-session.done:
		http.Error(w, "session terminated", http.StatusNotFound)
		return
	default:
	}

	// Reset session idle timer on activity.
	h.resetSessionTimer(session)

	// Check if this POST is a response to a server-initiated request.
	// Handled before building the handler context to avoid unnecessary allocations.
	if finemcp.IsResponse(body) {
		if session.pending != nil {
			session.pending.Deliver(body)
		}
		w.WriteHeader(http.StatusAccepted)
		return
	}

	// Build context with notification sender and subscriber ID.
	// The per-request sender delegates to sendNotification, which is the
	// same logic used by the session-level sender registered in createSession.
	ctx := finemcp.WithNotificationSender(r.Context(), func(n *finemcp.JSONRPCNotification) {
		sendNotification(session, n)
	})
	ctx = finemcp.WithSubscriberID(ctx, session.id)
	if session.pending != nil {
		ctx = finemcp.WithRequestSender(ctx, session.pending.Send)
	}

	// Process the JSON-RPC message.
	resp, handleErr := h.server.HandleMessage(ctx, body)
	if handleErr != nil {
		// If this was an initialize request, the session was already stored in
		// the map but the client will never learn its ID. Clean up to avoid
		// an orphaned session that lingers until idle timeout.
		if isInit {
			h.sessions.Delete(session.id)
			session.close()
			h.server.RemoveSender(session.id)
		}
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	// Notification: no JSON-RPC response expected.
	if resp == nil {
		// Defense-in-depth: if this was somehow classified as an init but
		// yielded no response (e.g., sent as a notification), clean up the
		// orphaned session. In normal flow isInitializeRequest requires an
		// "id" field so this path should not be reached for init.
		if isInit {
			h.sessions.Delete(session.id)
			session.close()
			h.server.RemoveSender(session.id)
		}
		w.WriteHeader(http.StatusAccepted)
		return
	}

	// Response: return as JSON with session ID header.
	data, err := json.Marshal(resp)
	if err != nil {
		http.Error(w, "failed to encode response", http.StatusInternalServerError)
		return
	}

	if isInit {
		w.Header().Set(headerSessionID, session.id)
	}
	w.Header().Set(headerContentType, "application/json")
	// Write error is intentionally ignored — headers are already sent so
	// there is no way to communicate a failure to the client.
	_, _ = w.Write(data)
}

// Routing headers required on MCP 2026-07-28 POST requests.
const (
	headerProtocolVersion = "Mcp-Protocol-Version"
	headerMcpMethod       = "Mcp-Method"
	headerMcpName         = "Mcp-Name"
)

// statelessPeek holds the fields of a stateless request needed to validate
// its routing headers.
type statelessPeek struct {
	method  string
	name    string // params.name (tools/call, prompts/get) or params.uri (resources/read)
	hasID   bool
	version string          // io.modelcontextprotocol/protocolVersion from _meta
	id      json.RawMessage // request id, echoed in header-mismatch errors
	args    json.RawMessage // params.arguments (tools/call)
}

// peekStateless reports whether body is a JSON-RPC request that carries
// io.modelcontextprotocol/protocolVersion (>= 2026-07-28) in params._meta.
func peekStateless(body []byte) (statelessPeek, bool) {
	var p struct {
		Method string           `json:"method"`
		ID     *json.RawMessage `json:"id"`
		Params struct {
			Name      string          `json:"name"`
			URI       string          `json:"uri"`
			TaskID    string          `json:"taskId"`
			Arguments json.RawMessage `json:"arguments"`
			Meta      struct {
				Version string `json:"io.modelcontextprotocol/protocolVersion"`
			} `json:"_meta"`
		} `json:"params"`
	}
	if err := json.Unmarshal(body, &p); err != nil || p.Method == "" {
		return statelessPeek{}, false
	}
	if !finemcp.IsStatelessVersion(p.Params.Meta.Version) {
		return statelessPeek{}, false
	}
	name := p.Params.Name
	switch p.Method {
	case "resources/read":
		name = p.Params.URI
	case "tasks/get", "tasks/update", "tasks/cancel":
		name = p.Params.TaskID
	}
	return statelessPeek{method: p.Method, name: name, version: p.Params.Meta.Version, hasID: p.ID != nil, id: idOrNil(p.ID), args: p.Params.Arguments}, true
}

func idOrNil(id *json.RawMessage) json.RawMessage {
	if id == nil {
		return nil
	}
	return *id
}

// nameHeaderMethods lists the methods whose target must be echoed in Mcp-Name.
var nameHeaderMethods = map[string]bool{
	"tools/call":     true,
	"prompts/get":    true,
	"resources/read": true,
	"tasks/get":      true,
	"tasks/update":   true,
	"tasks/cancel":   true,
}

// checkStatelessHeaders validates Mcp-Method and Mcp-Name against the body.
// It returns a description of the first problem, or "" when the headers match.
func checkStatelessHeaders(r *http.Request, p statelessPeek) string {
	// The protocol version header is cross-checked against the body's _meta.
	// It is optional here: the body is authoritative, and other SDKs send both.
	if got := r.Header.Get(headerProtocolVersion); got != "" && got != p.version {
		return headerProtocolVersion + " header does not match the request protocolVersion"
	}
	if got := r.Header.Get(headerMcpMethod); got != p.method {
		if got == "" {
			return "missing " + headerMcpMethod + " header"
		}
		return headerMcpMethod + " header does not match the request method"
	}
	if nameHeaderMethods[p.method] {
		got := r.Header.Get(headerMcpName)
		if got == "" {
			return "missing " + headerMcpName + " header"
		}
		if got != p.name {
			return headerMcpName + " header does not match the request target"
		}
	}
	return ""
}

// checkParamHeaders validates the Mcp-Param-* headers of a tools/call against
// the arguments in the body (x-mcp-header). It returns "" when they agree or
// the tool declares none.
func (h *streamableHandler) checkParamHeaders(r *http.Request, p statelessPeek) string {
	if p.method != "tools/call" {
		return ""
	}
	decls := h.server.ToolParamHeaders(p.name)
	if len(decls) == 0 {
		return ""
	}
	var args map[string]any
	if len(p.args) > 0 {
		if err := json.Unmarshal(p.args, &args); err != nil {
			return "" // malformed arguments are reported by the dispatcher
		}
	}
	if err := finemcp.CheckParamHeaders(r.Header, decls, args); err != nil {
		return err.Error()
	}
	return ""
}

// handleStatelessPost serves an MCP 2026-07-28 POST: no session, routing
// headers validated, response returned as a single JSON body.
func (h *streamableHandler) handleStatelessPost(w http.ResponseWriter, r *http.Request, body []byte, p statelessPeek) {
	msg := checkStatelessHeaders(r, p)
	if msg == "" {
		msg = h.checkParamHeaders(r, p)
	}
	if msg != "" {
		var id any
		if p.id != nil {
			id = p.id
		}
		resp := finemcp.NewErrorResponse(id, finemcp.ErrCodeHeaderMismatch, msg)
		data, err := json.Marshal(resp)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		w.Header().Set(headerContentType, "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write(data)
		return
	}

	// Every stateless POST can be answered on a stream, so the server may
	// advertise subscriptions/listen support.
	ctx := finemcp.WithLongLivedRequests(r.Context())
	if p.hasID && (p.method == "subscriptions/listen" || acceptsEventStream(r)) {
		h.serveStream(w, r, body)
		return
	}

	resp, err := h.server.HandleMessage(ctx, body)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if resp == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeJSONResponse(w, resp)
}

// writeJSONResponse writes a JSON-RPC response as a single JSON body. Errors
// carry an HTTP error status: 404 for an unknown method, 500 for an internal
// error, 400 otherwise.
func writeJSONResponse(w http.ResponseWriter, resp *finemcp.JSONRPCResponse) {
	data, err := json.Marshal(resp)
	if err != nil {
		http.Error(w, "failed to encode response", http.StatusInternalServerError)
		return
	}
	w.Header().Set(headerContentType, "application/json")
	if resp.Error != nil {
		status := http.StatusBadRequest
		switch resp.Error.Code {
		case finemcp.ErrCodeMethodNotFound:
			status = http.StatusNotFound
		case finemcp.ErrCodeInternalError:
			status = http.StatusInternalServerError // server fault: retryable by gateways
		}
		w.WriteHeader(status)
	}
	_, _ = w.Write(data)
}

// acceptsEventStream reports whether the client accepts a text/event-stream
// response.
func acceptsEventStream(r *http.Request) bool {
	for _, v := range r.Header.Values("Accept") {
		if strings.Contains(v, "text/event-stream") {
			return true
		}
	}
	return false
}

// serveStream serves a stateless request whose response may be a stream. The
// stream starts lazily, on the first notification the handler sends (progress,
// log messages, or for subscriptions/listen the acknowledgement); a request
// that sends none is answered with a plain JSON body. Once the stream is open
// every notification is written as an event and the final result follows as
// the last event. For subscriptions/listen the stream stays open until the
// client disconnects, which cancels the subscription. Errors raised before
// the stream starts (bad params, auth, unsupported version) are returned as
// an ordinary HTTP error response.
func (h *streamableHandler) serveStream(w http.ResponseWriter, r *http.Request, body []byte) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	var (
		mu      sync.Mutex // serialises writes to w
		started bool
		closed  bool
	)
	// start writes the SSE headers once, just before the first event. Callers
	// must hold mu.
	start := func() {
		if started {
			return
		}
		started = true
		hdr := w.Header()
		hdr.Set(headerContentType, "text/event-stream")
		hdr.Set("Cache-Control", "no-cache")
		hdr.Set("X-Accel-Buffering", "no")
		if r.ProtoMajor == 1 {
			hdr.Set("Connection", "keep-alive")
		}
		w.WriteHeader(http.StatusOK)
	}
	writeEvent := func(v any) {
		data, err := json.Marshal(v)
		if err != nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if closed {
			return
		}
		start()
		if _, err := fmt.Fprintf(w, "event: message\ndata: %s\n\n", data); err != nil {
			return
		}
		flusher.Flush()
	}

	ctx := finemcp.WithLongLivedRequests(r.Context())
	ctx = finemcp.WithNotificationSender(ctx, func(n *finemcp.JSONRPCNotification) { writeEvent(n) })
	// A request on this path also needs ReportProgress and SendLogMessage to
	// reach the open stream; the sender above provides both.

	if h.keepAlive > 0 {
		ticker := time.NewTicker(h.keepAlive)
		defer ticker.Stop()
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					mu.Lock()
					if started && !closed {
						if _, err := fmt.Fprint(w, ": keepalive\n\n"); err == nil {
							flusher.Flush()
						}
					}
					mu.Unlock()
				}
			}
		}()
	}

	resp, err := h.server.HandleMessage(ctx, body)

	mu.Lock()
	defer mu.Unlock()
	closed = true
	switch {
	case err != nil:
		if !started {
			http.Error(w, "internal error", http.StatusInternalServerError)
		}
	case resp == nil:
		if !started {
			w.WriteHeader(http.StatusAccepted)
		}
	case !started:
		writeJSONResponse(w, resp) // failed before the stream began
	case ctx.Err() == nil:
		// Graceful end initiated by the server: send the final result.
		if data, merr := json.Marshal(resp); merr == nil {
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", data)
			flusher.Flush()
		}
	}
}

// isInitializeRequest peeks at the JSON to detect if this is an "initialize"
// method call (a JSON-RPC *request*, not a notification). It requires both
// "method":"initialize" and a non-absent "id" field. An initialize
// notification (no ID) must not trigger session creation — doing so would
// create an orphaned session the client can never use.
func (h *streamableHandler) isInitializeRequest(body []byte) bool {
	var peek struct {
		Method string           `json:"method"`
		ID     *json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal(body, &peek); err != nil {
		return false
	}
	return peek.Method == "initialize" && peek.ID != nil
}

// sendNotification marshals a JSON-RPC notification and delivers it to an open
// GET SSE stream on the session. If no stream is open or all stream buffers are
// full, the notification is silently dropped.
//
// This is an intentional design trade-off: dropping is preferred over blocking
// (which could stall the server) or closing the session (which is disruptive).
// Clients are expected to reconcile state by re-fetching (e.g., tools/list)
// after receiving a list-changed notification, so a single dropped notification
// does not cause permanent inconsistency — the next successful notification
// will trigger the reconciliation.
func sendNotification(session *streamableSession, n *finemcp.JSONRPCNotification) {
	data, err := json.Marshal(n)
	if err != nil {
		return
	}
	session.sendToOneGetStream(data)
}

// createSession generates a new session and registers its notification sender.
func (h *streamableHandler) createSession() (*streamableSession, error) {
	id, err := generateSessionID()
	if err != nil {
		return nil, fmt.Errorf("generate session ID: %w", err)
	}

	session := &streamableSession{
		id:   id,
		done: make(chan struct{}),
	}

	// Set up pending-request tracking for server-to-client requests
	// (e.g. sampling/createMessage). Outgoing requests are delivered via
	// the session's GET SSE stream; responses arrive as POST requests.
	session.pending = finemcp.NewPendingRequests(func(data []byte) error {
		if !session.sendToOneGetStream(data) {
			return fmt.Errorf("no active GET stream for session %s", id)
		}
		return nil
	})

	// Register a notification sender for this session.
	// Uses the shared sendNotification helper so that both the session-level
	// sender and the per-request sender in handlePost have identical logic.
	sender := func(n *finemcp.JSONRPCNotification) {
		sendNotification(session, n)
	}

	if err := h.server.AddSender(id, sender); err != nil {
		session.close()
		return nil, fmt.Errorf("register sender: %w", err)
	}

	h.sessions.Store(id, session)

	// Arm the idle timer *after* storing in the map. A concurrent POST that
	// arrives between Store and AfterFunc will call resetSessionTimer, see
	// idleTimer == nil, and return harmlessly — the timer will be armed
	// moments later with the full timeout period. Arming after Store avoids
	// a theoretical orphan: if the timer fired before Store (with an
	// absurdly short timeout), LoadAndDelete would miss the session.
	if h.sessionTimeout > 0 {
		session.idleTimer = time.AfterFunc(h.sessionTimeout, func() {
			defer func() {
				if r := recover(); r != nil {
					// Swallow panic during session cleanup to avoid crashing
					// the timer goroutine. The session is already being torn down.
					_ = r
				}
			}()
			if _, loaded := h.sessions.LoadAndDelete(id); !loaded {
				return // Already deleted (e.g., by explicit DELETE).
			}
			session.close()
			h.server.RemoveSender(id)
			h.server.UnsubscribeAll(id)
			h.server.RemoveSessionTools(id)
		})
	}

	return session, nil
}

// resetSessionTimer resets the idle timeout for a session.
//
// Note: there is a benign TOCTOU race between the session.done check and
// the Reset call — the timer callback could fire in between. This is safe
// because the callback guards with LoadAndDelete: if Reset restarts a
// timer whose callback already ran, the second callback invocation will
// see !loaded and return immediately.
func (h *streamableHandler) resetSessionTimer(session *streamableSession) {
	if h.sessionTimeout <= 0 || session.idleTimer == nil {
		return
	}
	// Guard against resetting a timer for a session that was concurrently
	// closed between the caller's map lookup and this call.
	select {
	case <-session.done:
		return
	default:
	}
	session.idleTimer.Reset(h.sessionTimeout)
}

// ── GET ─────────────────────────────────────────────────────────────

// handleGet opens an SSE stream for server-initiated messages.
func (h *streamableHandler) handleGet(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	// Validate Accept header (MCP spec requires text/event-stream for GET).
	// An empty Accept header is treated as accepting any media type.
	if accept := strings.ToLower(r.Header.Get("Accept")); accept != "" &&
		!strings.Contains(accept, "text/event-stream") &&
		!strings.Contains(accept, "*/*") {
		http.Error(w, "not acceptable", http.StatusNotAcceptable)
		return
	}

	sessionID := r.Header.Get(headerSessionID)
	if sessionID == "" {
		http.Error(w, "missing Mcp-Session-Id header", http.StatusBadRequest)
		return
	}

	sessionVal, ok := h.sessions.Load(sessionID)
	if !ok {
		http.Error(w, "unknown or expired session", http.StatusNotFound)
		return
	}
	session := sessionVal.(*streamableSession)

	// Guard against a session closed concurrently (idle timeout / DELETE).
	select {
	case <-session.done:
		http.Error(w, "session terminated", http.StatusNotFound)
		return
	default:
	}

	// Reset session idle timer on activity.
	h.resetSessionTimer(session)

	// Register this GET connection as a stream within the session.
	// On exit (client disconnect, session.done, or SSE write error),
	// removeGetStream cleans up. If session.close() runs concurrently,
	// it first closes session.done (causing the select loop below to
	// return), then closes each getStream.done as a safety net.
	gs := session.addGetStream(h.getBufferSize)
	defer session.removeGetStream(gs)

	// Set SSE headers.
	w.Header().Set(headerContentType, "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	// Connection: keep-alive is meaningful only for HTTP/1.x; HTTP/2+
	// prohibits connection-specific headers (RFC 9113 §8.2.2).
	if r.ProtoMajor == 1 {
		w.Header().Set("Connection", "keep-alive")
	}
	flusher.Flush()

	ctx := r.Context()

	var ticker *time.Ticker
	var tickCh <-chan time.Time
	if h.keepAlive > 0 {
		ticker = time.NewTicker(h.keepAlive)
		defer ticker.Stop()
		tickCh = ticker.C
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-session.done:
			return
		case data := <-gs.events:
			if _, err := fmt.Fprintf(w, "event: message\ndata: %s\n\n", data); err != nil {
				return // Client disconnected.
			}
			flusher.Flush()
		case <-tickCh:
			if _, err := fmt.Fprintf(w, ": keepalive\n\n"); err != nil {
				return // Client disconnected.
			}
			flusher.Flush()
		}
	}
}

// ── DELETE ──────────────────────────────────────────────────────────

// handleDelete terminates a client session.
func (h *streamableHandler) handleDelete(w http.ResponseWriter, r *http.Request) {
	sessionID := r.Header.Get(headerSessionID)
	if sessionID == "" {
		http.Error(w, "missing Mcp-Session-Id header", http.StatusBadRequest)
		return
	}

	sessionVal, ok := h.sessions.LoadAndDelete(sessionID)
	if !ok {
		http.Error(w, "unknown or expired session", http.StatusNotFound)
		return
	}
	session := sessionVal.(*streamableSession)

	// Clean up: close session, remove sender, unsubscribe all resources.
	session.close()
	h.server.RemoveSender(sessionID)
	h.server.UnsubscribeAll(sessionID)
	h.server.RemoveSessionTools(sessionID)

	w.WriteHeader(http.StatusOK)
}
