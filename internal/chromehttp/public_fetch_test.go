package chromehttp

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestDoPublicURLWithProxyRejectsOversizedResponseHeaders(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			t.Error("proxy writer does not support hijacking")
			return
		}
		conn, rw, err := hijacker.Hijack()
		if err != nil {
			t.Errorf("hijack proxy connection: %v", err)
			return
		}
		defer conn.Close()
		_, _ = fmt.Fprint(rw, "HTTP/1.1 200 Connection Established\r\nX-Large: ")
		_, _ = fmt.Fprint(rw, strings.Repeat("a", maxProxyHeaderBytes+4096))
		_, _ = fmt.Fprint(rw, "\r\n\r\n")
		_ = rw.Flush()
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, _ = io.Copy(io.Discard, conn)
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{Proxy: func(*http.Request) (*url.URL, error) { return proxyURL, nil }}
	t.Cleanup(transport.CloseIdleConnections)
	req, err := http.NewRequest(http.MethodGet, "http://origin.example/path", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = doPublicURLWith(req, transport, func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
	}, DefaultChromeUA, DefaultSecCHUA, DefaultSecCHUAPlatform)
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "header") {
		t.Fatalf("oversized response header was not rejected: %v", err)
	}
}
func TestPublicFetchIPRejectsPrivateAndSpecialRanges(t *testing.T) {
	cases := []struct {
		ip      string
		allowed bool
	}{
		{"8.8.8.8", true},
		{"2606:4700:4700::1111", true},
		{"127.0.0.1", false},
		{"10.1.2.3", false},
		{"100.64.0.1", false},
		{"192.0.2.1", false},
		{"192.88.99.1", false},
		{"198.18.0.1", false},
		{"203.0.113.1", false},
		{"::1", false},
		{"::ffff:127.0.0.1", false},
		{"2001:db8::1", false},
		{"2001::1", false},
		{"2002:0808:0808::1", false},
		{"3fff::1", false},
		{"fc00::1", false},
	}
	for _, tc := range cases {
		t.Run(tc.ip, func(t *testing.T) {
			if got := publicFetchIP(net.ParseIP(tc.ip)); got != tc.allowed {
				t.Fatalf("publicFetchIP(%s) = %v, want %v", tc.ip, got, tc.allowed)
			}
		})
	}
}

func TestDoPublicURLWithProxyPinsTargetAndPreservesHost(t *testing.T) {
	const pinned = "93.184.216.34"
	var gotTarget, gotRequestURI, gotHost, gotAuth, gotCookie, gotUA string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			t.Errorf("proxy method = %q, want CONNECT", r.Method)
			return
		}
		gotTarget = r.RequestURI
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			t.Error("proxy writer does not support hijacking")
			return
		}
		conn, rw, err := hijacker.Hijack()
		if err != nil {
			t.Errorf("hijack proxy connection: %v", err)
			return
		}
		defer conn.Close()
		if _, err := fmt.Fprint(rw, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			t.Errorf("write CONNECT response: %v", err)
			return
		}
		if err := rw.Flush(); err != nil {
			t.Errorf("flush CONNECT response: %v", err)
			return
		}
		tunneled, err := http.ReadRequest(bufio.NewReader(rw))
		if err != nil {
			t.Errorf("read tunneled request: %v", err)
			return
		}
		gotRequestURI = tunneled.RequestURI
		gotHost = tunneled.Host
		gotAuth = tunneled.Header.Get("Authorization")
		gotCookie = tunneled.Header.Get("Cookie")
		gotUA = tunneled.Header.Get("User-Agent")
		_, _ = fmt.Fprint(rw, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
		_ = rw.Flush()
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, _ = io.Copy(io.Discard, conn)
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{Proxy: func(*http.Request) (*url.URL, error) { return proxyURL, nil }}
	t.Cleanup(transport.CloseIdleConnections)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://origin.example:8088/path?q=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer never-forward")
	req.Header.Set("Cookie", "session=never-forward")
	lookup := func(_ context.Context, host string) ([]net.IPAddr, error) {
		if host != "origin.example" {
			t.Fatalf("unexpected lookup host: %q", host)
		}
		return []net.IPAddr{{IP: net.ParseIP(pinned)}}, nil
	}
	resp, err := doPublicURLWith(req, transport, lookup, DefaultChromeUA, DefaultSecCHUA, DefaultSecCHUAPlatform)
	if err != nil {
		t.Fatalf("doPublicURLWith: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if string(body) != "ok" {
		t.Fatalf("response body = %q", body)
	}
	if gotTarget != net.JoinHostPort(pinned, "8088") {
		t.Fatalf("proxy CONNECT target = %q, want pinned IP and original port", gotTarget)
	}
	if gotRequestURI != "/path?q=1" {
		t.Fatalf("origin request URI = %q, want origin-form path", gotRequestURI)
	}
	if gotHost != "origin.example:8088" {
		t.Fatalf("Host = %q, want origin.example:8088", gotHost)
	}
	if gotAuth != "" || gotCookie != "" {
		t.Fatalf("credentials forwarded: Authorization=%q Cookie=%q", gotAuth, gotCookie)
	}
	if !strings.Contains(gotUA, "Chrome/") {
		t.Fatalf("Chrome UA missing on public fetch: %q", gotUA)
	}
}
func TestDoPublicURLWithHTTPSUsesTLSInsideProxyTunnel(t *testing.T) {
	firstTunnelByte := make(chan byte, 1)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			t.Errorf("proxy method = %q, want CONNECT", r.Method)
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			t.Error("proxy writer does not support hijacking")
			return
		}
		conn, rw, err := hijacker.Hijack()
		if err != nil {
			t.Errorf("hijack proxy connection: %v", err)
			return
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, _ = fmt.Fprint(rw, "HTTP/1.1 200 Connection Established\r\n\r\n")
		if err := rw.Flush(); err != nil {
			t.Errorf("flush CONNECT response: %v", err)
			return
		}
		first, err := rw.Reader.ReadByte()
		if err != nil {
			t.Errorf("read first tunnel byte: %v", err)
			return
		}
		firstTunnelByte <- first
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{
		Proxy:           func(*http.Request) (*url.URL, error) { return proxyURL, nil },
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // test tunnel protocol; no target certificate is served
	}
	t.Cleanup(transport.CloseIdleConnections)
	req, err := http.NewRequest(http.MethodGet, "https://origin.example/path", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = doPublicURLWith(req, transport, func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
	}, DefaultChromeUA, DefaultSecCHUA, DefaultSecCHUAPlatform)
	select {
	case first := <-firstTunnelByte:
		if first != 0x16 { // TLS handshake record; a plaintext GET starts with 'G'.
			t.Fatalf("first tunnel byte = %#x, want TLS handshake record", first)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("proxy did not observe tunnel traffic")
	}
}

func TestDoPublicURLWithRejectsUnroutableDNSResult(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "https://public.example/", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = doPublicURLWith(req, &http.Transport{}, func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	}, DefaultChromeUA, DefaultSecCHUA, DefaultSecCHUAPlatform)
	if !errors.Is(err, ErrPublicFetchBlocked) {
		t.Fatalf("error = %v, want ErrPublicFetchBlocked", err)
	}
}
