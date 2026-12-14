package transport_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/finemcp/finemcp"
	"github.com/finemcp/finemcp/transport"
)

func originServer(t *testing.T, addr string, opts ...transport.StreamableOption) string {
	t.Helper()
	ts := httptest.NewServer(transport.StreamableHandlerFor(finemcp.NewServer("test", "1.0"), addr, opts...))
	t.Cleanup(ts.Close)
	return ts.URL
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

func TestLoopbackOriginDefault(t *testing.T) {
	t.Parallel()
	url := originServer(t, "127.0.0.1:8080")

	for _, origin := range []string{
		"", "http://localhost:3000", "http://127.0.0.1", "http://[::1]:8080",
		"http://app.localhost:3000", "http://localhost.:3000", "http://LOCALHOST",
	} {
		if got := postInit(t, url, origin); got != http.StatusOK {
			t.Errorf("origin %q: status = %d, want 200", origin, got)
		}
	}
	for _, origin := range []string{
		"https://evil.example.com", "http://localhost.evil.com", "http://127.0.0.1.evil.com",
		"http://evillocalhost", "null", "not a url",
	} {
		if got := postInit(t, url, origin); got != http.StatusForbidden {
			t.Errorf("origin %q: status = %d, want 403", origin, got)
		}
	}
}

func TestLoopbackOriginDefault_AddressForms(t *testing.T) {
	t.Parallel()
	for _, addr := range []string{"localhost:8080", "[::1]:8080", "127.0.0.2:0", "dev.localhost:1"} {
		if got := postInit(t, originServer(t, addr), "https://evil.example.com"); got != http.StatusForbidden {
			t.Errorf("addr %q: foreign origin status = %d, want 403", addr, got)
		}
	}
}

func TestLoopbackOriginDefault_ExplicitValidatorWins(t *testing.T) {
	t.Parallel()
	url := originServer(t, "127.0.0.1:8080", transport.WithStreamableOriginValidator(func(string) bool { return true }))
	if got := postInit(t, url, "https://evil.example.com"); got != http.StatusOK {
		t.Errorf("allow-all validator: status = %d, want 200", got)
	}
}

// A CORS allow-list only sets response headers, so on a loopback bind the
// default must still reject origins it does not list.
func TestLoopbackOriginDefault_WithCORS(t *testing.T) {
	t.Parallel()
	url := originServer(t, "127.0.0.1:8080", transport.WithStreamableCORS(transport.CORSOptions{
		AllowedOrigins: []string{"https://app.example.com"},
	}))
	if got := postInit(t, url, "https://app.example.com"); got != http.StatusOK {
		t.Errorf("CORS-allowed origin: status = %d, want 200", got)
	}
	if got := postInit(t, url, "http://localhost:3000"); got != http.StatusOK {
		t.Errorf("loopback origin: status = %d, want 200", got)
	}
	if got := postInit(t, url, "https://evil.example.com"); got != http.StatusForbidden {
		t.Errorf("origin outside the CORS list: status = %d, want 403", got)
	}
}

func TestLoopbackOriginDefault_NotAppliedElsewhere(t *testing.T) {
	t.Parallel()
	for _, addr := range []string{"", ":8080", "0.0.0.0:8080", "example.com:8080"} {
		if got := postInit(t, originServer(t, addr), "https://evil.example.com"); got != http.StatusOK {
			t.Errorf("addr %q: status = %d, want 200 (no default off loopback)", addr, got)
		}
	}
}

// StartStreamable must pass its address to the handler it serves.
func TestStartStreamable_AppliesLoopbackDefault(t *testing.T) {
	t.Parallel()
	for attempt := 0; attempt < 5; attempt++ {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Skipf("cannot listen on loopback: %v", err)
		}
		port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
		_ = l.Close()

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- transport.StartStreamable(ctx, finemcp.NewServer("test", "1.0"), net.JoinHostPort("127.0.0.1", port))
		}()
		url := "http://127.0.0.1:" + port
		ready := false
		for i := 0; i < 100 && !ready; i++ {
			select {
			case <-done: // lost the port to someone else; pick another
				i = 100
			default:
				if c, err := net.DialTimeout("tcp", "127.0.0.1:"+port, 100*time.Millisecond); err == nil {
					_ = c.Close()
					ready = true
				} else {
					time.Sleep(20 * time.Millisecond)
				}
			}
		}
		if !ready {
			cancel()
			continue
		}
		defer func() { cancel(); <-done }()
		if got := postInit(t, url, "https://evil.example.com"); got != http.StatusForbidden {
			t.Errorf("foreign origin: status = %d, want 403", got)
		}
		if got := postInit(t, url, ""); got != http.StatusOK {
			t.Errorf("no origin: status = %d, want 200", got)
		}
		return
	}
	t.Skip("could not start a server on a free loopback port")
}
