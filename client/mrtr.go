package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/finemcp/finemcp"
)

// retryWithInput runs send and, while the server answers input_required,
// fulfils the requested input with the client's handlers and sends the call
// again with the responses and the echoed requestState (MCP 2026-07-28 multi
// round-trip requests).
func (c *Client) retryWithInput(ctx context.Context, send func(responses map[string]json.RawMessage, state string) error) error {
	var responses map[string]json.RawMessage
	var state string
	for round := 0; ; round++ {
		err := send(responses, state)
		var ire *inputRequiredError
		if !errors.As(err, &ire) {
			return err
		}
		if round >= c.opts.MaxInputRounds {
			return fmt.Errorf("%w: still incomplete after %d input rounds", ErrInputRequired, round)
		}
		var ferr error
		if responses, ferr = c.fulfillInput(ctx, ire.requests); ferr != nil {
			return ferr
		}
		state = ire.state
	}
}

// fulfillInput answers each input request with the matching handler.
func (c *Client) fulfillInput(ctx context.Context, reqs map[string]finemcp.InputRequest) (map[string]json.RawMessage, error) {
	keys := make([]string, 0, len(reqs))
	for k := range reqs {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	out := make(map[string]json.RawMessage, len(reqs))
	for _, key := range keys {
		r := reqs[key]
		var res any
		var err error
		switch r.Method {
		case finemcp.MethodElicitationCreate:
			res, err = handleInput(ctx, r, c.opts.ElicitationHandler != nil,
				func(ctx context.Context, p finemcp.ElicitationParams) (*finemcp.ElicitationResult, error) {
					return c.opts.ElicitationHandler(ctx, p)
				})
		case finemcp.MethodSamplingCreateMessage:
			res, err = handleInput(ctx, r, c.opts.SamplingHandler != nil,
				func(ctx context.Context, p finemcp.CreateMessageParams) (*finemcp.CreateMessageResult, error) {
					return c.opts.SamplingHandler(ctx, p)
				})
		case finemcp.MethodRootsList:
			if c.opts.RootsHandler == nil {
				err = errNoInputHandler
			} else {
				res, err = c.opts.RootsHandler(ctx)
			}
		default:
			err = fmt.Errorf("unsupported input request method %q", r.Method)
		}
		if err != nil {
			return nil, fmt.Errorf("%w: input %q (%s): %v", ErrInputRequired, key, r.Method, err)
		}
		b, err := json.Marshal(res)
		if err != nil {
			return nil, fmt.Errorf("client: encode input response %q: %w", key, err)
		}
		out[key] = b
	}
	return out, nil
}

var errNoInputHandler = errors.New("no handler configured")

func handleInput[P, R any](ctx context.Context, r finemcp.InputRequest, have bool, h func(context.Context, P) (*R, error)) (*R, error) {
	if !have {
		return nil, errNoInputHandler
	}
	var p P
	if err := json.Unmarshal(r.Params, &p); err != nil {
		return nil, fmt.Errorf("invalid params: %w", err)
	}
	return h(ctx, p)
}
