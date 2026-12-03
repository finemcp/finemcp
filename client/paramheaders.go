package client

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/finemcp/finemcp"
)

// Tool parameter headers (x-mcp-header, MCP 2026-07-28). In stateless mode
// the client remembers each tool's declarations from tools/list and mirrors
// the declared argument values into Mcp-Param-* request headers on tools/call.
// Transports without HTTP headers ignore them.

// paramHeadersFor returns the cached x-mcp-header declarations of a tool.
func (c *Client) paramHeadersFor(tool string) []finemcp.ParamHeader {
	c.paramMu.RLock()
	defer c.paramMu.RUnlock()
	return c.paramHeaders[tool]
}

// filterToolsParamHeaders drops tools whose x-mcp-header declarations are
// invalid (logging a warning) and records the declarations of the rest.
//
// complete is true when tools is the server's entire list (an unpaginated
// result): cached entries for tools no longer listed are then discarded.
func (c *Client) filterToolsParamHeaders(ctx context.Context, tools []finemcp.ToolInfo, complete bool) []finemcp.ToolInfo {
	kept := tools[:0:0]
	c.paramMu.Lock()
	defer c.paramMu.Unlock()
	if c.paramHeaders == nil || complete {
		c.paramHeaders = map[string][]finemcp.ParamHeader{}
	}
	for _, t := range tools {
		decls, err := finemcp.ParamHeaders(t.InputSchema)
		if err != nil {
			if c.opts.Logger != nil {
				c.opts.Logger.WarnContext(ctx, "excluding tool with invalid x-mcp-header",
					slog.String("tool", t.Name), slog.String("error", err.Error()))
			}
			delete(c.paramHeaders, t.Name)
			continue
		}
		if len(decls) > 0 {
			c.paramHeaders[t.Name] = decls
		} else {
			delete(c.paramHeaders, t.Name)
		}
		kept = append(kept, t)
	}
	return kept
}

// withParamHeaders adds the Mcp-Param-* headers for a tool call to ctx.
func (c *Client) withParamHeaders(ctx context.Context, params finemcp.CallToolParams) (context.Context, error) {
	decls := c.paramHeadersFor(params.Name)
	if len(decls) == 0 {
		return ctx, nil
	}
	var args map[string]any
	if len(params.Arguments) > 0 {
		if err := json.Unmarshal(params.Arguments, &args); err != nil {
			return ctx, nil // the server reports malformed arguments
		}
	}
	h, err := finemcp.ParamHeaderValues(decls, args)
	if err != nil {
		return ctx, err
	}
	return finemcp.WithRequestHeaders(ctx, h), nil
}

// isHeaderMismatch reports whether err is a server HeaderMismatch error.
func isHeaderMismatch(err error) bool {
	var re *ResponseError
	return errors.As(err, &re) && re.Code == finemcp.ErrCodeHeaderMismatch
}

// refreshToolParamHeaders re-reads the whole tool list so cached
// declarations match the server again.
func (c *Client) refreshToolParamHeaders(ctx context.Context) error {
	cursor := ""
	for {
		res, err := c.ListTools(ctx, finemcp.ListParams{Cursor: cursor})
		if err != nil {
			return err
		}
		if res.NextCursor == "" {
			return nil
		}
		cursor = res.NextCursor
	}
}
