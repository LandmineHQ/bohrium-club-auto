package chromehttp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"bohrium-club-auto/internal/deviceprofile"
)

// DefaultChromeUA mimics a current stable Desktop Chrome browser on Windows 10/11.
const (
	DefaultChromeUA        = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36"
	DefaultSecCHUA         = `"Chromium";v="136", "Google Chrome";v="136", "Not.A/Brand";v="99"`
	DefaultSecCHUAMobile   = "?0"
	DefaultSecCHUAPlatform = `"Windows"`
	DefaultAcceptLanguage  = "zh-CN,zh;q=0.9,en;q=0.8"
)

// ErrPublicFetchBlocked indicates that a public URL failed the target allowlist.
var ErrPublicFetchBlocked = errors.New("public fetch target blocked")

// Options configures a Chrome-emulating HTTP client.
type Options struct {
	UserAgent string
	ProxyURL  string
	Timeout   time.Duration
	// RootCAs overrides the trust store. It is nil in production, where the
	// system pool must be used; tests inject a private CA here.
	RootCAs *x509.CertPool
}

// Client wraps net/http.Client and automatically injects realistic Chrome browser headers
// on web requests, while also providing native (non-browser) HTTP transports for desktop
// protocol endpoints (such as Bohrium SciX /scix/llm/*) that should not send Chrome headers.
type Client struct {
	httpClient         *http.Client
	streamClient       *http.Client
	nativeClient       *http.Client
	nativeStreamClient *http.Client
	userAgent          string
	secCHUA            string
	// secCHUAPlatform is the quoted Sec-CH-UA-Platform value. It is kept beside
	// the UA so a macOS profile cannot keep announcing "Windows" in Client Hints.
	secCHUAPlatform string
	proxyURL        string
	// transports keeps the four channel transports so idle connections can be
	// released and so a profile-specific clone can share them.
	transports [4]*profileTransport
}

// nativeTransport forwards requests without browser Sec-CH-UA / Accept-Language / Chrome UA headers,
// and suppresses Go's default "Go-http-client/1.1" User-Agent (matching Rust reqwest in scix.exe).
type nativeTransport struct {
	base http.RoundTripper
}

func (t *nativeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if _, exists := clone.Header["User-Agent"]; !exists {
		// Empty slice tells Go's net/http transport to omit the User-Agent header completely.
		clone.Header["User-Agent"] = []string{}
	}
	return t.base.RoundTrip(clone)
}

// chromeTransport wraps an http.RoundTripper to enforce Chrome headers.
type chromeTransport struct {
	base            http.RoundTripper
	userAgent       string
	secCHUA         string
	secCHUAPlatform string
}

func (t *chromeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	applyChromeHeaders(clone, t.userAgent, t.secCHUA, t.secCHUAPlatform)
	return t.base.RoundTrip(clone)
}

func applyChromeHeaders(req *http.Request, userAgent, secCHUA, secCHUAPlatform string) {
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	if secCHUAPlatform == "" {
		secCHUAPlatform = DefaultSecCHUAPlatform
	}
	ua := req.Header.Get("User-Agent")
	if ua == "" || strings.HasPrefix(ua, "Go-http-client") {
		req.Header.Set("User-Agent", userAgent)
	}
	if req.Header.Get("Accept-Language") == "" {
		req.Header.Set("Accept-Language", DefaultAcceptLanguage)
	}
	if req.Header.Get("Sec-CH-UA") == "" {
		req.Header.Set("Sec-CH-UA", secCHUA)
	}
	if req.Header.Get("Sec-CH-UA-Mobile") == "" {
		req.Header.Set("Sec-CH-UA-Mobile", DefaultSecCHUAMobile)
	}
	if req.Header.Get("Sec-CH-UA-Platform") == "" {
		req.Header.Set("Sec-CH-UA-Platform", secCHUAPlatform)
	}
}

// New creates a new Chrome-emulating HTTP client.
func New(opts Options) (*Client, error) {
	ua := strings.TrimSpace(opts.UserAgent)
	if ua == "" {
		ua = DefaultChromeUA
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}

	proxy := strings.TrimSpace(opts.ProxyURL)
	secCH := deriveSecCHUA(ua)
	platform := deriveSecCHUAPlatform(ua)

	webTr, err := newProfileTransport(false, proxy, opts.RootCAs)
	if err != nil {
		return nil, err
	}
	webStreamTr, err := newProfileTransport(false, proxy, opts.RootCAs)
	if err != nil {
		return nil, err
	}
	nativeTr, err := newProfileTransport(true, proxy, opts.RootCAs)
	if err != nil {
		return nil, err
	}
	nativeStreamTr, err := newProfileTransport(true, proxy, opts.RootCAs)
	if err != nil {
		return nil, err
	}

	return &Client{
		httpClient: &http.Client{
			Transport: &chromeTransport{base: webTr, userAgent: ua, secCHUA: secCH, secCHUAPlatform: platform},
			Timeout:   timeout,
		},
		streamClient: &http.Client{
			Transport: &chromeTransport{base: webStreamTr, userAgent: ua, secCHUA: secCH, secCHUAPlatform: platform},
			Timeout:   0, // Streaming requests rely on request context
		},
		nativeClient: &http.Client{
			Transport: &nativeTransport{base: nativeTr},
			Timeout:   timeout,
		},
		nativeStreamClient: &http.Client{
			Transport: &nativeTransport{base: nativeStreamTr},
			Timeout:   0,
		},
		userAgent:       ua,
		secCHUA:         secCH,
		secCHUAPlatform: platform,
		proxyURL:        proxy,
		transports:      [4]*profileTransport{webTr, webStreamTr, nativeTr, nativeStreamTr},
	}, nil
}

func deriveSecCHUA(ua string) string {
	// Extract major Chrome version if present in UA string, e.g. Chrome/136.0.0.0
	idx := strings.Index(ua, "Chrome/")
	if idx < 0 {
		return DefaultSecCHUA
	}
	rest := ua[idx+len("Chrome/"):]
	major := ""
	for i := 0; i < len(rest); i++ {
		if rest[i] >= '0' && rest[i] <= '9' {
			major += string(rest[i])
		} else {
			break
		}
	}
	if major == "" {
		return DefaultSecCHUA
	}
	return fmt.Sprintf(`"Chromium";v="%s", "Google Chrome";v="%s", "Not.A/Brand";v="99"`, major, major)
}

// UserAgent returns the active Chrome User-Agent string.
func (c *Client) UserAgent() string {
	return c.userAgent
}

// SecCHUA returns the Sec-CH-UA value derived from the active User-Agent.
func (c *Client) SecCHUA() string {
	return c.secCHUA
}

// SecCHUAPlatform returns the quoted Sec-CH-UA-Platform value the Web channel
// sends, which follows the profile's platform rather than a fixed constant.
func (c *Client) SecCHUAPlatform() string {
	return c.secCHUAPlatform
}

// deriveSecCHUAPlatform infers the quoted platform from a UA string. An unknown UA
// falls back to Windows, matching the default desktop profile.
func deriveSecCHUAPlatform(ua string) string {
	platform := deviceprofile.Platform(ua)
	if platform == "" {
		return DefaultSecCHUAPlatform
	}
	return `"` + platform + `"`
}

// WithProfile returns a copy of this client whose Web channel presents the given
// device profile. The underlying transports — and therefore the connection pools
// — are shared, so switching profiles costs no new sockets and never mutates the
// receiver. Per-account callers use this instead of changing a shared client,
// which would let two accounts overwrite each other's User-Agent.
func (c *Client) WithProfile(p deviceprofile.Profile) *Client {
	if c == nil {
		return nil
	}
	ua := strings.TrimSpace(p.UserAgent)
	if ua == "" {
		ua = c.userAgent
	}
	secCH := p.SecCHUA()
	platform := p.SecCHUAPlatform()
	clone := &Client{
		httpClient: &http.Client{
			Transport: &chromeTransport{base: c.transports[0], userAgent: ua, secCHUA: secCH, secCHUAPlatform: platform},
			Timeout:   c.httpClient.Timeout,
			// Redirect policy and cookie jar belong to the caller's client shape;
			// copy them so a profile clone behaves identically.
			CheckRedirect: c.httpClient.CheckRedirect,
			Jar:           c.httpClient.Jar,
		},
		streamClient: &http.Client{
			Transport:     &chromeTransport{base: c.transports[1], userAgent: ua, secCHUA: secCH, secCHUAPlatform: platform},
			Timeout:       c.streamClient.Timeout,
			CheckRedirect: c.streamClient.CheckRedirect,
			Jar:           c.streamClient.Jar,
		},
		userAgent:       ua,
		secCHUA:         secCH,
		secCHUAPlatform: platform,
		proxyURL:        c.proxyURL,
		transports:      c.transports,
	}
	// The desktop channel keeps its shared transports; only the browser-facing
	// headers change with a device profile.
	clone.nativeClient = &http.Client{
		Transport:     &nativeTransport{base: c.transports[2]},
		Timeout:       c.nativeClient.Timeout,
		CheckRedirect: c.nativeClient.CheckRedirect,
	}
	clone.nativeStreamClient = &http.Client{
		Transport:     &nativeTransport{base: c.transports[3]},
		Timeout:       c.nativeStreamClient.Timeout,
		CheckRedirect: c.nativeStreamClient.CheckRedirect,
	}
	return clone
}

// DeviceProfile reports the Web User-Agent this client presents. Screen and
// memory are not part of an HTTP client; they live on the account's persisted
// deviceprofile.Profile and are read from the store. This accessor exists so a
// caller that only holds a Client can still confirm which UA is in effect.
func (c *Client) DeviceProfile() deviceprofile.Profile {
	if c == nil {
		return deviceprofile.Default()
	}
	return deviceprofile.Profile{UserAgent: c.userAgent}
}

// ProxyURL returns the configured proxy URL, if any.
func (c *Client) ProxyURL() string {
	return c.proxyURL
}

// HTTPClient exposes the underlying *http.Client (still using chromeTransport).
func (c *Client) HTTPClient() *http.Client {
	return c.httpClient
}

// Do executes an HTTP request using the Chrome transport.
func (c *Client) Do(req *http.Request) (*http.Response, error) {
	return c.httpClient.Do(req)
}

// DoStream executes an HTTP request without a total body timeout (suitable for long-lived SSE streams).
// Callers are responsible for closing resp.Body and cancelling req.Context().
func (c *Client) DoStream(req *http.Request) (*http.Response, error) {
	return c.streamClient.Do(req)
}

// DoNative executes an HTTP request without Chrome browser headers (and without Go's default User-Agent),
// matching Bohrium desktop client's Rust reqwest transport for /scix/llm/* endpoints.
func (c *Client) DoNative(req *http.Request) (*http.Response, error) {
	return c.nativeClient.Do(req)
}

// maxProxyHeaderBytes also bounds direct public-fetch responses through the
// transport's MaxResponseHeaderBytes setting.
const maxProxyHeaderBytes = 64 << 10

// DoPublicURL issues a Chrome-fingerprinted request to a public HTTP(S) URL.
// DNS is resolved and pinned before dialing; redirects are returned to the caller
// so each destination can be validated independently.
func (c *Client) DoPublicURL(req *http.Request) (*http.Response, error) {
	if c == nil {
		return nil, fmt.Errorf("Chrome HTTP transport is unavailable")
	}
	base, ok := c.streamClient.Transport.(*chromeTransport)
	if !ok {
		return nil, fmt.Errorf("Chrome HTTP transport is unavailable")
	}
	profile, ok := base.base.(*profileTransport)
	if !ok {
		return nil, fmt.Errorf("Chrome HTTP transport cannot pin the target address")
	}
	if req != nil && req.URL != nil && req.URL.Scheme == "https" {
		// HTTPS needs a pinned uTLS handshake, which the plain transport cannot
		// express: its TLS stack would send Go's ClientHello instead.
		return doPublicURLPinned(req, profile, net.DefaultResolver.LookupIPAddr, c.userAgent, c.secCHUA, c.secCHUAPlatform)
	}
	// Cleartext HTTP has no TLS handshake to shape, so the plain pinning path is
	// both correct and simpler.
	return doPublicURLWith(req, profile.h1, net.DefaultResolver.LookupIPAddr, c.userAgent, c.secCHUA, c.secCHUAPlatform)
}

// doPublicURLWith is DoPublicURL with an injectable resolver so tests can prove
// address pinning deterministically.
func doPublicURLWith(req *http.Request, transport *http.Transport, lookup func(context.Context, string) ([]net.IPAddr, error), userAgent, secCHUA, secCHUAPlatform string) (*http.Response, error) {
	if req == nil || req.URL == nil || (req.Method != http.MethodGet && req.Method != http.MethodHead) {
		return nil, fmt.Errorf("public fetch requires an HTTP GET or HEAD request")
	}
	if transport == nil || lookup == nil {
		return nil, fmt.Errorf("Chrome HTTP transport cannot pin the target address")
	}
	u := req.URL
	if (u.Scheme != "http" && u.Scheme != "https") || u.Opaque != "" || u.Hostname() == "" || u.User != nil || strings.Contains(u.Hostname(), "%") {
		return nil, fmt.Errorf("%w: absolute HTTP(S) URL without credentials or scoped hosts required", ErrPublicFetchBlocked)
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
		return nil, err
	}
	pinned := make([]net.IP, 0, len(ips))
	for _, candidate := range ips {
		if publicFetchIP(candidate.IP) {
			pinned = append(pinned, append(net.IP(nil), candidate.IP...))
		}
	}
	if len(pinned) == 0 {
		return nil, fmt.Errorf("%w: target does not resolve to a public address", ErrPublicFetchBlocked)
	}
	clone := req.Clone(req.Context())
	urlCopy := *clone.URL
	clone.URL = &urlCopy
	originalHost := u.Host
	var proxyURL *url.URL
	if transport.Proxy != nil {
		proxyURL, err = transport.Proxy(clone)
		if err != nil {
			return nil, err
		}
	}
	pinnedTransport := transport.Clone()
	pinnedTransport.ResponseHeaderTimeout = 60 * time.Second
	pinnedTransport.MaxResponseHeaderBytes = maxProxyHeaderBytes
	pinnedIP := pinned[0].String()
	pinnedHost := net.JoinHostPort(pinnedIP, port)
	clone.URL.Host = pinnedHost
	clone.Host = originalHost
	// Public fetches are anonymous: never forward caller credentials to the
	// target, to a proxy in the tunneled request, or across a redirect.
	for _, header := range []string{"Authorization", "Proxy-Authorization", "Cookie", "Cookie2"} {
		clone.Header.Del(header)
	}
	var targetTLSConfig *tls.Config
	if clone.URL.Scheme == "https" {
		if pinnedTransport.TLSClientConfig != nil {
			targetTLSConfig = pinnedTransport.TLSClientConfig.Clone()
		} else {
			targetTLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		targetTLSConfig.ServerName = hostname
	}
	if proxyURL != nil {
		// net/http builds an HTTP proxy's absolute-URI from req.Host, so the
		// proxy would resolve the hostname itself. Tunnel through CONNECT to the
		// already-validated IP instead, which keeps DNS pinning intact for both
		// schemes and still lets the origin see its original Host and TLS SNI.
		proxyCopy := *proxyURL
		applyChromeHeaders(clone, userAgent, secCHUA, secCHUAPlatform)
		return doPinnedProxyRequest(clone, &proxyCopy, net.JoinHostPort(pinnedIP, port), targetTLSConfig)
	}
	dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	pinnedTransport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		dialHost, dialPort, splitErr := net.SplitHostPort(address)
		if splitErr != nil || dialPort != port || !strings.EqualFold(dialHost, pinnedIP) {
			return nil, fmt.Errorf("refusing unpinned public fetch dial")
		}
		var lastErr error
		for _, ip := range pinned {
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		return nil, lastErr
	}
	if targetTLSConfig != nil {
		pinnedTransport.TLSClientConfig = targetTLSConfig
	}
	chrome := &chromeTransport{base: pinnedTransport, userAgent: userAgent, secCHUA: secCHUA, secCHUAPlatform: secCHUAPlatform}
	client := &http.Client{
		Transport: chrome,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(clone)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		pinnedTransport.CloseIdleConnections()
		return nil, err
	}
	if resp == nil || resp.Body == nil {
		pinnedTransport.CloseIdleConnections()
		return resp, nil
	}
	resp.Body = &closeIdleBody{ReadCloser: resp.Body, transport: pinnedTransport}
	return resp, nil
}

// doPinnedProxyRequest sends one anonymous request through an HTTP(S) proxy
// using CONNECT to targetAddr, which is already a validated public IP:port.
// The origin request keeps its original Host header and, for HTTPS, its original
// TLS server name. Both the CONNECT response and the origin response headers are
// read under one bounded budget.
func doPinnedProxyRequest(req *http.Request, proxyURL *url.URL, targetAddr string, targetTLS *tls.Config) (*http.Response, error) {
	if proxyURL.Scheme != "http" && proxyURL.Scheme != "https" {
		return nil, fmt.Errorf("unsupported proxy scheme for pinned public fetch")
	}
	proxyHost := proxyURL.Hostname()
	proxyPort := proxyURL.Port()
	if proxyPort == "" {
		if proxyURL.Scheme == "https" {
			proxyPort = "443"
		} else {
			proxyPort = "80"
		}
	}
	dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	conn, err := dialer.DialContext(req.Context(), "tcp", net.JoinHostPort(proxyHost, proxyPort))
	if err != nil {
		return nil, err
	}
	stopCancel := context.AfterFunc(req.Context(), func() { _ = conn.Close() })
	closeOnError := func() {
		stopCancel()
		_ = conn.Close()
	}
	if proxyURL.Scheme == "https" {
		tlsConn := tls.Client(conn, &tls.Config{ServerName: proxyHost, MinVersion: tls.VersionTLS12})
		handshakeErr := tlsConn.HandshakeContext(req.Context())
		if handshakeErr != nil {
			closeOnError()
			return nil, handshakeErr
		}
		conn = tlsConn
	}
	deadline := time.Now().Add(60 * time.Second)
	if ctxDeadline, ok := req.Context().Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = conn.SetDeadline(deadline)
	writer := bufio.NewWriter(conn)
	if _, err := fmt.Fprintf(writer, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n", targetAddr, targetAddr); err != nil {
		closeOnError()
		return nil, err
	}
	if proxyURL.User != nil {
		password, _ := proxyURL.User.Password()
		credentials := base64.StdEncoding.EncodeToString([]byte(proxyURL.User.Username() + ":" + password))
		if _, err := fmt.Fprintf(writer, "Proxy-Authorization: Basic %s\r\n", credentials); err != nil {
			closeOnError()
			return nil, err
		}
	}
	if _, err := io.WriteString(writer, "\r\n"); err != nil {
		closeOnError()
		return nil, err
	}
	if err := writer.Flush(); err != nil {
		closeOnError()
		return nil, err
	}
	limited := &headerLimitReader{r: conn, max: maxProxyHeaderBytes}
	reader := bufio.NewReader(limited)
	connectResp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: targetAddr}})
	if err != nil {
		closeOnError()
		return nil, err
	}
	if connectResp.StatusCode < 200 || connectResp.StatusCode > 299 {
		if connectResp.Body != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(connectResp.Body, maxProxyErrorBytes))
			_ = connectResp.Body.Close()
		}
		closeOnError()
		return nil, fmt.Errorf("public fetch proxy CONNECT failed with status %d", connectResp.StatusCode)
	}
	// A successful CONNECT response leaves the tunnel open; its body is the
	// tunnel itself, so it must not be read or closed here.
	if targetTLS != nil {
		_ = conn.SetDeadline(deadline)
		tlsConn := tls.Client(&bufferedConn{Conn: conn, reader: reader}, targetTLS)
		if err := tlsConn.HandshakeContext(req.Context()); err != nil {
			closeOnError()
			return nil, err
		}
		conn = tlsConn
		limited = &headerLimitReader{r: conn, max: maxProxyHeaderBytes}
		reader = bufio.NewReader(limited)
	}
	targetURI := req.URL.RequestURI()
	if targetURI == "" {
		targetURI = "/"
	}
	writer.Reset(conn)
	if _, err := fmt.Fprintf(writer, "%s %s HTTP/1.1\r\nHost: %s\r\n", req.Method, targetURI, req.Host); err != nil {
		closeOnError()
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
				closeOnError()
				return nil, fmt.Errorf("invalid HTTP header value")
			}
			if _, err := fmt.Fprintf(writer, "%s: %s\r\n", key, value); err != nil {
				closeOnError()
				return nil, err
			}
		}
	}
	if _, err := io.WriteString(writer, "Connection: close\r\n\r\n"); err != nil {
		closeOnError()
		return nil, err
	}
	if err := writer.Flush(); err != nil {
		closeOnError()
		return nil, err
	}
	_ = conn.SetDeadline(deadline)
	response, err := http.ReadResponse(reader, req)
	if err != nil {
		closeOnError()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	response.Request = req
	response.Close = true
	response.Body = &closeConnBody{ReadCloser: response.Body, conn: conn, stop: stopCancel}
	return response, nil
}

// headerLimitReader fails once more than max bytes have passed before the
// terminating blank line, so an oversized header block never reaches the parser.
type headerLimitReader struct {
	r        io.Reader
	max      int64
	read     int64
	complete bool
	window   [4]byte
	windowN  int
}

func (r *headerLimitReader) Read(p []byte) (int, error) {
	if r.complete {
		return r.r.Read(p)
	}
	if r.read >= r.max {
		return 0, fmt.Errorf("response headers exceed %d bytes", r.max)
	}
	remaining := r.max - r.read
	if int64(len(p)) > remaining {
		p = p[:int(remaining)]
	}
	n, err := r.r.Read(p)
	for _, b := range p[:n] {
		r.read++
		if r.windowN < len(r.window) {
			r.window[r.windowN] = b
			r.windowN++
		} else {
			copy(r.window[:], r.window[1:])
			r.window[len(r.window)-1] = b
		}
		if r.windowN == len(r.window) && r.window == [4]byte{'\r', '\n', '\r', '\n'} {
			r.complete = true
		}
	}
	return n, err
}

// bufferedConn replays bytes already read while parsing the CONNECT response
// before continuing with the socket, which TLS needs for an exact stream.
type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

// closeConnBody closes the tunneled connection when the body is closed.
type closeConnBody struct {
	io.ReadCloser
	conn net.Conn
	stop func() bool
}

func (b *closeConnBody) Close() error {
	err := b.ReadCloser.Close()
	b.stop()
	_ = b.conn.Close()
	return err
}

const maxProxyErrorBytes = 4 << 10

type closeIdleBody struct {
	io.ReadCloser
	transport *http.Transport
}

func (b *closeIdleBody) Close() error {
	err := b.ReadCloser.Close()
	b.transport.CloseIdleConnections()
	return err
}
func publicFetchIP(ip net.IP) bool {
	if ip == nil || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	blocked := []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
		"2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20", "fc00::/7", "fe80::/10", "ff00::/8",
	}
	for _, block := range blocked {
		_, subnet, _ := net.ParseCIDR(block)
		if subnet.Contains(ip) {
			return false
		}
	}
	if ip.To4() == nil {
		// Only globally routable IPv6 unicast is accepted; this excludes NAT64,
		// ULA, link-local, translation, and other non-global address ranges.
		_, global, _ := net.ParseCIDR("2000::/3")
		return global.Contains(ip)
	}
	return true
}

// DoStreamNoRedirect uses the Chrome-header transport without a fixed total
// timeout and rejects redirects. Callers should bound the request with context.
func (c *Client) DoStreamNoRedirect(req *http.Request) (*http.Response, error) {
	cli := *c.streamClient
	cli.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	return cli.Do(req)
}

// DoNativeStream executes a streaming HTTP request without Chrome browser headers or total body timeout.
func (c *Client) DoNativeStream(req *http.Request) (*http.Response, error) {
	return c.nativeStreamClient.Do(req)
}

// DoNativeStreamNoRedirect preserves the desktop tools' redirect:error policy.
// A per-call copy avoids mutating a shared client while concurrent calls run.
func (c *Client) DoNativeStreamNoRedirect(req *http.Request) (*http.Response, error) {
	cli := *c.nativeStreamClient
	cli.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	return cli.Do(req)
}

// Response holds a fully read HTTP response.
type Response struct {
	StatusCode  int
	Headers     http.Header
	Body        []byte
	FinalURL    string
	ContentType string
}

// DoJSON sends an optional JSON payload and reads the response bytes.
func (c *Client) DoJSON(ctx context.Context, method, rawURL string, payload any, headers map[string]string) (*Response, error) {
	var bodyReader io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("marshal request payload: %w", err)
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		return nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json, text/plain, */*")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return c.execAndRead(c.httpClient, req, 16*1024*1024)
}

// DoJSONNoTimeout sends an optional JSON payload and reads the response bytes through the
// no-deadline transport. It is identical to DoJSON in headers, Accept, Content-Type, and the
// 16 MiB response cap; only the http.Client.Timeout is absent, so a status-polling loop that
// legitimately outlives Options.Timeout keeps running. Every caller therefore owns its own
// bounds: pass a context carrying the per-request deadline, and bound the loop as well, because
// this method will not stop an endless sequence of short requests.
func (c *Client) DoJSONNoTimeout(ctx context.Context, method, rawURL string, payload any, headers map[string]string) (*Response, error) {
	var bodyReader io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("marshal request payload: %w", err)
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		return nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json, text/plain, */*")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return c.execAndRead(c.streamClient, req, 16*1024*1024)
}

// DoRaw sends a raw byte body and reads the response using the standard RPC timeout client.
func (c *Client) DoRaw(ctx context.Context, method, rawURL string, body []byte, headers map[string]string) (*Response, error) {
	return c.doRawWithClient(ctx, c.httpClient, method, rawURL, body, headers)
}

// DoTransfer sends/receives large binary payloads (e.g. multi-MB PDF upload/download) without
// the short RPC Client.Timeout cap. Active transfers are not killed mid-flight; instead,
// streamClient enforces TLSHandshakeTimeout (15s), ResponseHeaderTimeout (3m after body upload),
// and caller ctx cancellation.
func (c *Client) DoTransfer(ctx context.Context, method, rawURL string, body []byte, headers map[string]string) (*Response, error) {
	return c.doRawWithClient(ctx, c.streamClient, method, rawURL, body, headers)
}

func (c *Client) doRawWithClient(ctx context.Context, client *http.Client, method, rawURL string, body []byte, headers map[string]string) (*Response, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return c.execAndRead(client, req, 64*1024*1024)
}

func (c *Client) execAndRead(client *http.Client, req *http.Request, maxBytes int64) (*Response, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	limited := io.LimitReader(resp.Body, maxBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("response exceeds limit (%d bytes) for %s", maxBytes, req.URL.String())
	}

	finalURL := req.URL.String()
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	return &Response{
		StatusCode:  resp.StatusCode,
		Headers:     resp.Header.Clone(),
		Body:        data,
		FinalURL:    finalURL,
		ContentType: resp.Header.Get("Content-Type"),
	}, nil
}
