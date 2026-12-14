package transport_test

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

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

// Wildcard binds also accept loopback connections, so they get the Origin
// check, but not the Host check: a deployment may be reached under any Host.
func TestOriginDefault_WildcardBind(t *testing.T) {
	t.Parallel()
	for _, addr := range []string{":8080", "0.0.0.0:8080", "[::]:8080"} {
		url := originServer(t, addr)
		if got := postInit(t, url, "https://evil.example.com"); got != http.StatusForbidden {
			t.Errorf("addr %q: foreign origin status = %d, want 403", addr, got)
		}
		if got := postInit(t, url, "http://localhost:3000"); got != http.StatusOK {
			t.Errorf("addr %q: loopback origin status = %d, want 200", addr, got)
		}
		if got := postInit(t, url, ""); got != http.StatusOK {
			t.Errorf("addr %q: no origin status = %d, want 200", addr, got)
		}
		if got := postInitHost(t, url, "mcp.example.com"); got != http.StatusOK {
			t.Errorf("addr %q: public Host status = %d, want 200 (no Host check off loopback)", addr, got)
		}
	}
}

func TestOriginDefault_NotAppliedElsewhere(t *testing.T) {
	t.Parallel()
	for _, addr := range []string{"", "example.com:8080", "10.0.0.5:8080"} {
		if got := postInit(t, originServer(t, addr), "https://evil.example.com"); got != http.StatusOK {
			t.Errorf("addr %q: status = %d, want 200 (no default here)", addr, got)
		}
	}
}

// A real server on a bound loopback listener applies the default end to end,
// including the Host check (httptest clients send Host: 127.0.0.1:port).
func TestServeStreamable_AppliesLoopbackDefault(t *testing.T) {
	t.Parallel()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot listen on loopback: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- transport.ServeStreamable(ctx, finemcp.NewServer("test", "1.0"), l) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("serve: %v", err)
		}
	})
	url := "http://" + l.Addr().String()
	if got := postInit(t, url, "https://evil.example.com"); got != http.StatusForbidden {
		t.Errorf("foreign origin: status = %d, want 403", got)
	}
	if got := postInit(t, url, ""); got != http.StatusOK {
		t.Errorf("no origin: status = %d, want 200", got)
	}
}

func postInitHost(t *testing.T, url, host string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(initBody()))
	req.Host = host
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

// A rebound page's same-origin requests may carry no Origin, but their Host
// still names the attacker's domain.
func TestLoopbackDefault_RejectsForeignHost(t *testing.T) {
	t.Parallel()
	url := originServer(t, "127.0.0.1:8080")
	for _, host := range []string{"localhost:8080", "127.0.0.1", "[::1]:8080", "app.localhost"} {
		if got := postInitHost(t, url, host); got != http.StatusOK {
			t.Errorf("Host %q: status = %d, want 200", host, got)
		}
	}
	for _, host := range []string{"evil.example.com", "evil.example.com:8080", "localhost.evil.com"} {
		if got := postInitHost(t, url, host); got != http.StatusForbidden {
			t.Errorf("Host %q: status = %d, want 403", host, got)
		}
	}
	// No Host check off loopback or with an explicit validator.
	if got := postInitHost(t, originServer(t, "10.0.0.5:8080"), "evil.example.com"); got != http.StatusOK {
		t.Errorf("non-loopback bind: status = %d, want 200", got)
	}
	open := originServer(t, "127.0.0.1:8080", transport.WithStreamableOriginValidator(func(string) bool { return true }))
	if got := postInitHost(t, open, "evil.example.com"); got != http.StatusOK {
		t.Errorf("explicit validator: status = %d, want 200", got)
	}
}

// CORS() treats "*" as a wildcard only as the sole entry; the default must agree.
func TestLoopbackDefault_CORSWildcardRule(t *testing.T) {
	t.Parallel()
	sole := originServer(t, "127.0.0.1:8080", transport.WithStreamableCORS(transport.CORSOptions{AllowedOrigins: []string{"*"}}))
	if got := postInit(t, sole, "https://anywhere.example.com"); got != http.StatusOK {
		t.Errorf("sole wildcard: status = %d, want 200", got)
	}
	mixed := originServer(t, "127.0.0.1:8080", transport.WithStreamableCORS(transport.CORSOptions{
		AllowedOrigins: []string{"*", "https://a.example.com"},
	}))
	if got := postInit(t, mixed, "https://anywhere.example.com"); got != http.StatusForbidden {
		t.Errorf("wildcard among others: status = %d, want 403", got)
	}
	if got := postInit(t, mixed, "https://a.example.com"); got != http.StatusOK {
		t.Errorf("listed origin: status = %d, want 200", got)
	}
}

func TestLoopbackDefault_IPv6Zone(t *testing.T) {
	t.Parallel()
	if got := postInit(t, originServer(t, "[::1%lo0]:8080"), "https://evil.example.com"); got != http.StatusForbidden {
		t.Errorf("zoned bind address: status = %d, want 403", got)
	}
	if got := postInit(t, originServer(t, "127.0.0.1:8080"), "http://[::1%25lo0]:3000"); got != http.StatusOK {
		t.Errorf("zoned loopback origin: status = %d, want 200", got)
	}
}

func TestLoopbackDefault_AllowedHosts(t *testing.T) {
	t.Parallel()
	url := originServer(t, "127.0.0.1:8080", transport.WithStreamableAllowedHosts("mcp.example.com"))
	for _, host := range []string{"mcp.example.com", "MCP.Example.com:443", "mcp.example.com."} {
		if got := postInitHost(t, url, host); got != http.StatusOK {
			t.Errorf("Host %q: status = %d, want 200", host, got)
		}
	}
	if got := postInitHost(t, url, "evil.example.com"); got != http.StatusForbidden {
		t.Errorf("unlisted Host: status = %d, want 403", got)
	}
	if got := postInit(t, url, "https://evil.example.com"); got != http.StatusForbidden {
		t.Errorf("allowed hosts must not loosen the Origin check: status = %d, want 403", got)
	}
}

// WithStreamableOriginValidator(nil) keeps its documented meaning: no checking.
func TestOriginDefault_ExplicitNilValidatorDisablesIt(t *testing.T) {
	t.Parallel()
	url := originServer(t, "127.0.0.1:8080", transport.WithStreamableOriginValidator(nil))
	if got := postInit(t, url, "https://evil.example.com"); got != http.StatusOK {
		t.Errorf("origin: status = %d, want 200", got)
	}
	if got := postInitHost(t, url, "evil.example.com"); got != http.StatusOK {
		t.Errorf("Host: status = %d, want 200", got)
	}
}

// An HTTP/1.0 request may have no Host header; browsers never omit it.
func TestLoopbackDefault_EmptyHostAccepted(t *testing.T) {
	t.Parallel()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot listen on loopback: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- transport.ServeStreamable(ctx, finemcp.NewServer("test", "1.0"), l) }()
	t.Cleanup(func() { cancel(); <-done })

	c, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	body := initBody()
	_, _ = c.Write([]byte("POST / HTTP/1.0\r\nContent-Type: application/json\r\nAccept: application/json, text/event-stream\r\nContent-Length: " +
		strconv.Itoa(len(body)) + "\r\n\r\n" + body))
	status, err := bufio.NewReader(c).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(status, " 200 ") {
		t.Errorf("status line = %q, want 200", strings.TrimSpace(status))
	}
}

// The default is judged on the bound address, so a real wildcard listener is
// protected without the caller naming it.
func TestServeStreamable_WildcardListener(t *testing.T) {
	t.Parallel()
	l, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Skipf("cannot listen on all interfaces: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- transport.ServeStreamable(ctx, finemcp.NewServer("test", "1.0"), l) }()
	t.Cleanup(func() { cancel(); <-done })

	url := "http://127.0.0.1:" + strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	if got := postInit(t, url, "https://evil.example.com"); got != http.StatusForbidden {
		t.Errorf("foreign origin: status = %d, want 403", got)
	}
	if got := postInit(t, url, ""); got != http.StatusOK {
		t.Errorf("no origin: status = %d, want 200", got)
	}
}

// StreamableHandler cannot know its bind address; the option opts it in.
func TestStreamableHandler_LoopbackProtectionOption(t *testing.T) {
	t.Parallel()
	url := originServer(t, "", transport.WithStreamableLoopbackProtection())
	if got := postInit(t, url, "https://evil.example.com"); got != http.StatusForbidden {
		t.Errorf("foreign origin: status = %d, want 403", got)
	}
	if got := postInitHost(t, url, "evil.example.com"); got != http.StatusForbidden {
		t.Errorf("foreign Host: status = %d, want 403", got)
	}
	if got := postInit(t, url, ""); got != http.StatusOK {
		t.Errorf("no origin: status = %d, want 200", got)
	}
	// Extension options and an explicit validator still apply.
	ext := originServer(t, "", transport.WithStreamableLoopbackProtection(),
		transport.WithStreamableAllowedHosts("mcp.example.com"),
		transport.WithStreamableCORS(transport.CORSOptions{AllowedOrigins: []string{"https://app.example.com"}}))
	if got := postInitHost(t, ext, "mcp.example.com"); got != http.StatusOK {
		t.Errorf("allowed Host: status = %d, want 200", got)
	}
	if got := postInit(t, ext, "https://app.example.com"); got != http.StatusOK {
		t.Errorf("CORS origin: status = %d, want 200", got)
	}
	open := originServer(t, "", transport.WithStreamableLoopbackProtection(),
		transport.WithStreamableOriginValidator(func(string) bool { return true }))
	if got := postInit(t, open, "https://evil.example.com"); got != http.StatusOK {
		t.Errorf("explicit validator: status = %d, want 200", got)
	}
}
