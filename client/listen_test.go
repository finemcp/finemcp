package client_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/finemcp/finemcp"
	"github.com/finemcp/finemcp/client"
)

func listenServer() *finemcp.Server {
	return finemcp.NewServer("srv", "1",
		finemcp.WithSupportedVersions(v2026, finemcp.HandshakeProtocolVersion),
		finemcp.WithResourceSubscriptions())
}

func TestClient_ListenDeliversRequestedNotifications(t *testing.T) {
	s := listenServer()
	tools := make(chan struct{}, 4)
	prompts := make(chan struct{}, 4)
	c := newMRTRClient(t, s, client.Options{
		OnToolsListChanged:   func() { tools <- struct{}{} },
		OnPromptsListChanged: func() { prompts <- struct{}{} },
	})

	sub, err := c.Listen(context.Background(), finemcp.SubscriptionFilter{ToolsListChanged: true})
	if err != nil {
		t.Fatal(err)
	}
	if !sub.Agreed.ToolsListChanged || sub.Agreed.PromptsListChanged {
		t.Errorf("agreed = %+v", sub.Agreed)
	}

	tool, _ := finemcp.NewTool("late", func(context.Context, []byte) ([]byte, error) { return nil, nil })
	_ = s.RegisterTool(tool)
	select {
	case <-tools:
	case <-time.After(5 * time.Second):
		t.Fatal("no tools/list_changed")
	}
	p, _ := finemcp.NewPrompt("p", func(context.Context, map[string]string) ([]finemcp.PromptMessage, error) { return nil, nil })
	_ = s.RegisterPrompt(p)
	select {
	case <-prompts:
		t.Error("prompts/list_changed delivered although not requested")
	case <-time.After(150 * time.Millisecond):
	}

	if err := sub.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sub.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Done not closed")
	}
	if sub.Err() != nil {
		t.Errorf("Err = %v", sub.Err())
	}
	if err := sub.Close(); err != nil { // idempotent
		t.Errorf("second Close = %v", err)
	}
}

func TestClient_ListenResourceSubscription(t *testing.T) {
	s := listenServer()
	res := &finemcp.Resource{URI: "file:///a", Name: "a", Handler: func(context.Context, string) ([]finemcp.ResourceContent, error) { return nil, nil }}
	_ = s.RegisterResource(res)
	updated := make(chan string, 4)
	c := newMRTRClient(t, s, client.Options{OnResourceUpdated: func(uri string) { updated <- uri }})

	sub, err := c.Listen(context.Background(), finemcp.SubscriptionFilter{ResourceSubscriptions: []string{"file:///a", "file:///unknown"}})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	s.NotifyResourceUpdated("file:///a")
	select {
	case uri := <-updated:
		if uri != "file:///a" {
			t.Errorf("uri = %q", uri)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no resources/updated")
	}
}

func listenClient(t *testing.T, tr *inprocTransport) *client.Client {
	t.Helper()
	c, err := client.New(tr, client.Options{ProtocolVersion: v2026})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if _, err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestClient_ListenServerError(t *testing.T) {
	tr := newInproc(listenServer())
	tr.failListen = true
	c := listenClient(t, tr)
	_, err := c.Listen(context.Background(), finemcp.SubscriptionFilter{ToolsListChanged: true})
	var re *client.ResponseError
	if !errors.As(err, &re) || re.Code != finemcp.ErrCodeInvalidRequest {
		t.Fatalf("want the server's error, got %v", err)
	}
}

func TestClient_ListenCancelledWhileConnecting(t *testing.T) {
	tr := newInproc(listenServer())
	tr.dropListen = true // never acknowledged
	c := listenClient(t, tr)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := c.Listen(ctx, finemcp.SubscriptionFilter{ToolsListChanged: true})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want a deadline error, got %v", err)
	}
}

func TestClient_ListenOnClosedClient(t *testing.T) {
	s := listenServer()
	c := newMRTRClient(t, s, client.Options{})
	_ = c.Close()
	if _, err := c.Listen(context.Background(), finemcp.SubscriptionFilter{ToolsListChanged: true}); err == nil {
		t.Error("Listen on a closed client must fail")
	}
}

func TestClient_ListenNeedsHandshakeFreeVersion(t *testing.T) {
	s := listenServer()
	c, err := client.New(newInproc(s), client.Options{ProtocolVersion: finemcp.HandshakeProtocolVersion})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Listen(context.Background(), finemcp.SubscriptionFilter{ToolsListChanged: true}); err == nil {
		t.Error("Listen needs 2026-07-28")
	}
}
