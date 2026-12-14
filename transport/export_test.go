package transport

import (
	"context"
	"net"
	"net/http"

	"github.com/finemcp/finemcp"
)

// StreamableHandlerFor builds the handler StartStreamable serves on addr, so
// tests can exercise the address-dependent defaults without binding a port.
func StreamableHandlerFor(s *finemcp.Server, addr string, opts ...StreamableOption) http.Handler {
	return newStreamableHandler(s, addr, opts)
}

// ServeStreamable is StartStreamable on a listener the caller already bound,
// so tests need not guess a free port.
func ServeStreamable(ctx context.Context, s *finemcp.Server, l net.Listener, opts ...StreamableOption) error {
	return serveStreamable(ctx, s, l, l.Addr().String(), opts)
}
