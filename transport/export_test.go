package transport

import (
	"net/http"

	"github.com/finemcp/finemcp"
)

// StreamableHandlerFor builds the handler StartStreamable serves on addr, so
// tests can exercise the address-dependent defaults without binding a port.
func StreamableHandlerFor(s *finemcp.Server, addr string, opts ...StreamableOption) http.Handler {
	return newStreamableHandler(s, addr, opts)
}
