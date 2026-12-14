package transport_test

import (
	"context"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/finemcp/finemcp"
	"github.com/finemcp/finemcp/transport"
)

// startStreamable runs StartStreamable on a free port of host and returns the
// port once the server accepts connections.
func startStreamable(t *testing.T, host string, opts ...transport.StreamableOption) string {
	t.Helper()
	l, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		t.Skipf("cannot listen on %s: %v", host, err)
	}
	port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	_ = l.Close()
	addr := net.JoinHostPort(host, port)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- transport.StartStreamable(ctx, finemcp.NewServer("test", "1.0"), addr, opts...) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("StartStreamable did not stop")
		}
	})
	target := net.JoinHostPort("127.0.0.1", port)
	for i := 0; i < 100; i++ {
		c, err := net.DialTimeout("tcp", target, 100*time.Millisecond)
		if err == nil {
			_ = c.Close()
			return "http://" + target
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("server on %s did not start", addr)
	return ""
}

func postInit(t *testing.T, url, origin string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(initBody()))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

func TestStartStreamable_LoopbackRejectsForeignOrigin(t *testing.T) {
	t.Parallel()
	url := startStreamable(t, "127.0.0.1")
	if got := postInit(t, url, "https://evil.example.com"); got != http.StatusForbidden {
		t.Errorf("foreign origin: status = %d, want 403", got)
	}
	for _, origin := range []string{"", "http://localhost:3000", "http://127.0.0.1", "http://[::1]:8080"} {
		if got := postInit(t, url, origin); got == http.StatusForbidden {
			t.Errorf("origin %q was rejected", origin)
		}
	}
}

func TestStartStreamable_LoopbackDefaultLookalikeHosts(t *testing.T) {
	t.Parallel()
	url := startStreamable(t, "127.0.0.1")
	for _, origin := range []string{"http://localhost.evil.com", "http://127.0.0.1.evil.com", "null", "not a url"} {
		if got := postInit(t, url, origin); got != http.StatusForbidden {
			t.Errorf("origin %q: status = %d, want 403", origin, got)
		}
	}
}

func TestStartStreamable_ExplicitValidatorOverridesDefault(t *testing.T) {
	t.Parallel()
	url := startStreamable(t, "127.0.0.1", transport.WithStreamableOriginValidator(func(string) bool { return true }))
	if got := postInit(t, url, "https://evil.example.com"); got == http.StatusForbidden {
		t.Error("explicit allow-all validator must replace the loopback default")
	}
}

func TestStartStreamable_CORSDisablesDefault(t *testing.T) {
	t.Parallel()
	url := startStreamable(t, "127.0.0.1", transport.WithStreamableCORS(transport.CORSOptions{
		AllowedOrigins: []string{"https://app.example.com"},
	}))
	if got := postInit(t, url, "https://app.example.com"); got == http.StatusForbidden {
		t.Error("an origin allowed by CORS must not be rejected by the default validator")
	}
}

func TestStartStreamable_NonLoopbackBindKeepsOpenDefault(t *testing.T) {
	t.Parallel()
	url := startStreamable(t, "0.0.0.0")
	if got := postInit(t, url, "https://evil.example.com"); got == http.StatusForbidden {
		t.Error("a server bound to all interfaces validates no origin unless configured")
	}
}
