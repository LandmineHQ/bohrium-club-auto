package chromehttp

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"
)

// doPublicURLPinned implements DoPublicURL's HTTPS branch over uTLS. It preserves
// the guarantees the plain-text fetcher established: the hostname is resolved
// once and the dial is pinned to a validated public address, credentials are
// stripped, redirects are returned to the caller, and the response header block
// stays within maxProxyHeaderBytes.
func doPublicURLPinned(req *http.Request, profile *profileTransport, lookup func(context.Context, string) ([]net.IPAddr, error), userAgent, secCHUA, secCHUAPlatform string) (*http.Response, error) {
	if profile == nil {
		return nil, fmt.Errorf("Chrome HTTP transport cannot pin the target address")
	}
	clone, hostname, port, pinned, err := pinPublicTarget(req, lookup)
	if err != nil {
		return nil, err
	}
	applyChromeHeaders(clone, userAgent, secCHUA, secCHUAPlatform)

	// Always dial the first validated address and tunnel to it explicitly, so a
	// proxy cannot re-resolve the hostname into a private address.
	targetAddr := net.JoinHostPort(pinned[0].String(), port)
	conn, err := dialUTLS(clone.Context(), "tcp", targetAddr, profile.proxy, hostname, profile.roots, false)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(60 * time.Second)
	if d, ok := clone.Context().Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)
	resp, err := rawHTTP1Exchange(clone, conn)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	resp.Close = true
	resp.Body = &closeConnBody{ReadCloser: resp.Body, conn: conn, stop: func() bool { return true }}
	return resp, nil
}

// pinPublicTarget validates the request, resolves the hostname once, and returns
// a prepared clone together with the resolved port and validated addresses.
func pinPublicTarget(req *http.Request, lookup func(context.Context, string) ([]net.IPAddr, error)) (*http.Request, string, string, []net.IP, error) {
	if req == nil || req.URL == nil || (req.Method != http.MethodGet && req.Method != http.MethodHead) {
		return nil, "", "", nil, fmt.Errorf("public fetch requires an HTTP GET or HEAD request")
	}
	if lookup == nil {
		return nil, "", "", nil, fmt.Errorf("Chrome HTTP transport cannot pin the target address")
	}
	u := req.URL
	if (u.Scheme != "http" && u.Scheme != "https") || u.Opaque != "" || u.Hostname() == "" || u.User != nil || strings.Contains(u.Hostname(), "%") {
		return nil, "", "", nil, fmt.Errorf("%w: absolute HTTP(S) URL without credentials or scoped hosts required", ErrPublicFetchBlocked)
	}
	hostname := u.Hostname()
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	ips, err := lookup(req.Context(), hostname)
	if err != nil {
		return nil, "", "", nil, err
	}
	pinned := make([]net.IP, 0, len(ips))
	for _, candidate := range ips {
		if publicFetchIP(candidate.IP) {
			pinned = append(pinned, append(net.IP(nil), candidate.IP...))
		}
	}
	if len(pinned) == 0 {
		return nil, "", "", nil, fmt.Errorf("%w: target does not resolve to a public address", ErrPublicFetchBlocked)
	}
	clone := req.Clone(req.Context())
	urlCopy := *clone.URL
	clone.URL = &urlCopy
	clone.URL.Host = net.JoinHostPort(pinned[0].String(), port)
	clone.Host = u.Host
	// Public fetches are anonymous: never forward caller credentials to the
	// target, to a proxy in the tunneled request, or across a redirect.
	for _, header := range []string{"Authorization", "Proxy-Authorization", "Cookie", "Cookie2"} {
		clone.Header.Del(header)
	}
	return clone, hostname, port, pinned, nil
}

// rawHTTP1Exchange writes one HTTP/1.1 request and reads its response over an
// already established connection. It never reuses the socket.
func rawHTTP1Exchange(req *http.Request, conn net.Conn) (*http.Response, error) {
	writer := bufio.NewWriter(conn)
	targetURI := req.URL.RequestURI()
	if targetURI == "" {
		targetURI = "/"
	}
	if _, err := fmt.Fprintf(writer, "%s %s HTTP/1.1\r\nHost: %s\r\n", req.Method, targetURI, req.Host); err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(req.Header))
	for key := range req.Header {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		switch {
		case strings.EqualFold(key, "Host"),
			strings.EqualFold(key, "Proxy-Authorization"),
			strings.EqualFold(key, "Proxy-Connection"),
			strings.EqualFold(key, "Connection"):
			continue
		}
		for _, value := range req.Header[key] {
			if strings.ContainsAny(value, "\r\n") {
				return nil, fmt.Errorf("invalid HTTP header value")
			}
			if _, err := fmt.Fprintf(writer, "%s: %s\r\n", key, value); err != nil {
				return nil, err
			}
		}
	}
	if _, err := io.WriteString(writer, "Connection: close\r\n\r\n"); err != nil {
		return nil, err
	}
	if err := writer.Flush(); err != nil {
		return nil, err
	}
	reader := bufio.NewReader(&headerLimitReader{r: conn, max: maxProxyHeaderBytes})
	resp, err := http.ReadResponse(reader, req)
	if err != nil {
		return nil, err
	}
	resp.Request = req
	return resp, nil
}
