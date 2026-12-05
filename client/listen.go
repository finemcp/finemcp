package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/finemcp/finemcp"
)

// Subscription is an open subscriptions/listen stream (MCP 2026-07-28). The
// notifications it carries are delivered through the client's
// OnToolsListChanged, OnPromptsListChanged, OnResourcesListChanged and
// OnResourceUpdated options.
type Subscription struct {
	// Agreed is the part of the requested filter the server agreed to honour.
	Agreed finemcp.SubscriptionFilter

	id        string
	c         *Client
	cancel    context.CancelFunc
	done      chan struct{}
	closeOnce sync.Once

	mu  sync.Mutex
	err error
}

// Done is closed when the stream ends: the server closed it, the connection
// dropped, or Close was called.
func (s *Subscription) Done() <-chan struct{} { return s.done }

// Err reports why the stream ended once Done is closed. It is nil for a
// graceful end by the server or by Close.
func (s *Subscription) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Close ends the stream. On a transport that shares one channel (stdio) it
// tells the server with notifications/cancelled; on HTTP it drops the response
// stream.
func (s *Subscription) Close() error {
	s.closeOnce.Do(func() {
		_ = s.c.notify(context.Background(), "notifications/cancelled", map[string]any{
			"requestId": s.id, "reason": "client closed the subscription",
		})
		s.cancel()
	})
	<-s.done
	return nil
}

// Listen opens a subscriptions/listen stream for the notifications in filter
// and returns once the server has acknowledged it. It needs protocol version
// 2026-07-28 (set Options.ProtocolVersion). The stream lives until the
// returned Subscription is closed, ctx is only used while connecting.
func (c *Client) Listen(ctx context.Context, filter finemcp.SubscriptionFilter) (*Subscription, error) {
	if err := c.requireInit(); err != nil {
		return nil, err
	}
	if !c.stateless.Load() {
		return nil, errors.New("client: subscriptions/listen needs protocol version 2026-07-28")
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, ErrClosed
	}
	c.idSeq++
	id := fmt.Sprintf("c-%d", c.idSeq)
	ch := make(chan *finemcp.JSONRPCResponse, 1)
	ack := make(chan finemcp.SubscriptionFilter, 1)
	c.pending[id] = ch
	if c.listens == nil {
		c.listens = map[string]chan finemcp.SubscriptionFilter{}
	}
	c.listens[id] = ack
	c.mu.Unlock()
	forget := func() {
		c.mu.Lock()
		delete(c.pending, id)
		delete(c.listens, id)
		c.mu.Unlock()
	}

	params, err := c.outboundParams(ctx, finemcp.MethodSubscriptionsListen,
		map[string]any{"notifications": filter})
	if err != nil {
		forget()
		return nil, fmt.Errorf("client: prepare params: %w", err)
	}
	data, err := json.Marshal(struct {
		JSONRPC string `json:"jsonrpc"`
		ID      string `json:"id"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{"2.0", id, finemcp.MethodSubscriptionsListen, params})
	if err != nil {
		forget()
		return nil, fmt.Errorf("client: marshal request: %w", err)
	}

	// The stream outlives the caller's ctx, so the request is sent on its own
	// context, which Close cancels.
	sctx, cancel := context.WithCancel(c.readCtx)
	if err := c.transport.Send(sctx, data); err != nil {
		cancel()
		forget()
		return nil, fmt.Errorf("client: send subscriptions/listen: %w", err)
	}

	sub := &Subscription{id: id, c: c, cancel: cancel, done: make(chan struct{})}
	select {
	case sub.Agreed = <-ack:
	case resp := <-ch: // an error, or the stream ended before the acknowledgement
		cancel()
		forget()
		if resp == nil {
			return nil, ErrClosed
		}
		if resp.Error != nil {
			return nil, &ResponseError{Code: resp.Error.Code, Message: resp.Error.Message, Data: resp.Error.Data}
		}
		return nil, errors.New("client: subscription ended before it was acknowledged")
	case <-ctx.Done():
		cancel()
		forget()
		return nil, fmt.Errorf("client: waiting for acknowledgement: %w", ctx.Err())
	}

	go func() {
		defer close(sub.done)
		defer forget()
		defer cancel()
		select {
		case resp := <-ch:
			if resp == nil {
				sub.setErr(ErrClosed)
			} else if resp.Error != nil {
				sub.setErr(&ResponseError{Code: resp.Error.Code, Message: resp.Error.Message, Data: resp.Error.Data})
			}
		case <-sctx.Done(): // Close, or the client shut down
		}
	}()
	return sub, nil
}

func (s *Subscription) setErr(err error) {
	s.mu.Lock()
	s.err = err
	s.mu.Unlock()
}

// handleListenAck routes a notifications/subscriptions/acknowledged to the
// Listen call waiting for it.
func (c *Client) handleListenAck(params json.RawMessage) {
	var p struct {
		Meta          map[string]any             `json:"_meta"`
		Notifications finemcp.SubscriptionFilter `json:"notifications"`
	}
	if json.Unmarshal(params, &p) != nil {
		return
	}
	id := fmt.Sprint(p.Meta[finemcp.MetaKeySubscriptionID])
	c.mu.Lock()
	ack := c.listens[id]
	c.mu.Unlock()
	if ack == nil {
		return
	}
	select {
	case ack <- p.Notifications:
	default:
	}
}
