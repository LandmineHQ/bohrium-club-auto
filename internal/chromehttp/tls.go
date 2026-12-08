package chromehttp

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	utls "github.com/refraction-networking/utls"
	"golang.org/x/net/http2"
)

// Security note: this file reproduces the TLS ClientHello of the two upstream
// clients this service impersonates. uTLS parrots the handshake bytes only; it is
// not a browser runtime. Everything after the handshake (HTTP/2 SETTINGS, header
// ordering, timing, TCP/IP options) still comes from Go, so the result is a
// closer — not an identical — fingerprint. Byte-level parity with Chrome, or with
// scix.exe, is not claimed: no TLS capture of the official desktop client exists
// in this repository.

// webClientHelloName labels the Chrome preset used for every browser-channel
// request. uTLS v1.8.2 tops out at Chrome 133. Chrome 133–136 share the same TLS
// ClientHello shape and differ mainly in HTTP/2 settings, so this remains the
// closest reviewed preset even though the per-account device profile may advertise
// another major in the same range.
//
// The UA a profile selects and this hello are related but not equivalent: choosing
// Chrome 133 versus 136 changes the UA, Sec-CH-UA and Sec-CH-UA-Platform that the
// Web channel sends, not the ClientHello below. No per-version parity with a real
// browser is claimed, and widening the selectable majors requires re-reviewing this
// preset rather than only editing the UA catalog.
const webClientHelloName = "chrome-133"

// nativeClientHelloName labels the hand-built reqwest/rustls-style hello. The
// label is deliberately not a Chrome name: reqwest's rustls backend sends no
// GREASE values and orders extensions differently, so calling it Chrome would
// misdescribe what goes on the wire.
const nativeClientHelloName = "reqwest-rustls"

// tlsConn is a uTLS connection that also exposes the handshake in the standard
// library's representation. The HTTP/2 path needs only net.Conn — x/net/http2
// accepts any connection — but net/http reads ConnectionState for HTTP/1.1 and
// for its trace hooks.
type tlsConn struct {
	*utls.UConn
	state tls.ConnectionState
}

// ConnectionState reports the completed handshake in the standard library's
// representation.
func (c *tlsConn) ConnectionState() tls.ConnectionState { return c.state }

// HandshakeContext is a no-op because dialUTLS has already completed the
// handshake. net/http calls it whenever the dialer returns a connection with
// this method, and a second handshake would fail.
func (c *tlsConn) HandshakeContext(context.Context) error { return nil }

func newTLSConn(conn *utls.UConn) (*tlsConn, error) {
	s := conn.ConnectionState()
	if !s.HandshakeComplete {
		return nil, fmt.Errorf("uTLS handshake did not complete")
	}
	return &tlsConn{UConn: conn, state: tls.ConnectionState{
		Version:                     s.Version,
		HandshakeComplete:           s.HandshakeComplete,
		DidResume:                   s.DidResume,
		CipherSuite:                 s.CipherSuite,
		NegotiatedProtocol:          s.NegotiatedProtocol,
		NegotiatedProtocolIsMutual:  s.NegotiatedProtocolIsMutual,
		ServerName:                  s.ServerName,
		PeerCertificates:            s.PeerCertificates,
		VerifiedChains:              s.VerifiedChains,
		SignedCertificateTimestamps: s.SignedCertificateTimestamps,
		OCSPResponse:                s.OCSPResponse,
	}}, nil
}

// reqwestClientHelloSpec builds the ClientHello reqwest emits when its rustls
// backend drives a modern provider: no GREASE, X25519 then the NIST curves, TLS
// 1.3 offered before 1.2, and ALPN offering h2 then http/1.1. The ordering
// follows rustls' defaults. This is a documented approximation of that stack, not
// a capture of scix.exe.
func reqwestClientHelloSpec() *utls.ClientHelloSpec {
	return &utls.ClientHelloSpec{
		TLSVersMin: utls.VersionTLS12,
		TLSVersMax: utls.VersionTLS13,
		CipherSuites: []uint16{
			utls.TLS_AES_128_GCM_SHA256,
			utls.TLS_AES_256_GCM_SHA384,
			utls.TLS_CHACHA20_POLY1305_SHA256,
			utls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
			utls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
			utls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305,
			utls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			utls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
			utls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305,
		},
		CompressionMethods: []byte{0},
		Extensions: []utls.TLSExtension{
			&utls.SNIExtension{},
			&utls.ExtendedMasterSecretExtension{},
			&utls.RenegotiationInfoExtension{Renegotiation: utls.RenegotiateOnceAsClient},
			&utls.SupportedCurvesExtension{Curves: []utls.CurveID{
				utls.X25519, utls.CurveP256, utls.CurveP384,
			}},
			&utls.SupportedPointsExtension{SupportedPoints: []byte{0}},
			&utls.SignatureAlgorithmsExtension{SupportedSignatureAlgorithms: []utls.SignatureScheme{
				utls.ECDSAWithP256AndSHA256,
				utls.ECDSAWithP384AndSHA384,
				utls.ECDSAWithP521AndSHA512,
				utls.PSSWithSHA256,
				utls.PSSWithSHA384,
				utls.PSSWithSHA512,
				utls.PKCS1WithSHA256,
				utls.PKCS1WithSHA384,
				utls.PKCS1WithSHA512,
				utls.Ed25519,
			}},
			&utls.SessionTicketExtension{},
			&utls.KeyShareExtension{KeyShares: []utls.KeyShare{
				{Group: utls.X25519},
				{Group: utls.CurveP256},
			}},
			&utls.PSKKeyExchangeModesExtension{Modes: []uint8{utls.PskModeDHE}},
			&utls.SupportedVersionsExtension{Versions: []uint16{
				utls.VersionTLS13, utls.VersionTLS12,
			}},
			&utls.ALPNExtension{AlpnProtocols: []string{"h2", "http/1.1"}},
			&utls.StatusRequestExtension{},
			&utls.SCTExtension{},
		},
	}
}

// handshakeSpec selects the preset for a channel and, for the native channel,
// returns an installer for the custom hello.
func handshakeSpec(native bool) (utls.ClientHelloID, func(*utls.UConn) error) {
	if !native {
		return utls.HelloChrome_133, nil
	}
	return utls.HelloCustom, func(c *utls.UConn) error {
		return c.ApplyPreset(reqwestClientHelloSpec())
	}
}

// dialUTLS opens a TCP connection to addr — directly or through proxyURL — and
// completes a uTLS handshake for serverName. The returned connection carries the
// negotiated ALPN and is ready for application data.
func dialUTLS(ctx context.Context, network, addr string, proxyURL *url.URL, serverName string, roots *x509.CertPool, native bool) (*tlsConn, error) {
	raw, err := dialUnderProxy(ctx, network, addr, proxyURL)
	if err != nil {
		return nil, err
	}
	return handshakeRaw(ctx, raw, serverName, roots, native)
}

// handshakeRaw performs the uTLS handshake over an already dialed socket. A
// handshake failure closes the socket so a failed attempt never leaves a half-open
// connection behind.
func handshakeRaw(ctx context.Context, raw net.Conn, serverName string, roots *x509.CertPool, native bool) (*tlsConn, error) {
	helloID, prepare := handshakeSpec(native)
	conn := utls.UClient(raw, &utls.Config{
		ServerName:         serverName,
		RootCAs:            roots,
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: false,
	}, helloID)
	if prepare != nil {
		if err := prepare(conn); err != nil {
			_ = raw.Close()
			return nil, fmt.Errorf("prepare native ClientHello: %w", err)
		}
	}
	stopCancel := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer stopCancel()
	if d, ok := ctx.Deadline(); ok {
		_ = raw.SetDeadline(d)
	}
	if err := conn.HandshakeContext(ctx); err != nil {
		_ = raw.Close()
		return nil, err
	}
	_ = raw.SetDeadline(time.Time{})
	adapted, err := newTLSConn(conn)
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	return adapted, nil
}

// dialUnderProxy resolves the TCP hop for addr, tunnelling through an HTTP(S) or
// SOCKS5 proxy when one is configured, and returns a plain unencrypted stream.
func dialUnderProxy(ctx context.Context, network, addr string, proxyURL *url.URL) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	if proxyURL == nil {
		return dialer.DialContext(ctx, network, addr)
	}
	switch strings.ToLower(proxyURL.Scheme) {
	case "http", "https":
		return dialHTTPProxyTunnel(ctx, dialer, proxyURL, addr)
	case "socks5", "socks5h":
		return dialSOCKS5Proxy(ctx, dialer, proxyURL, addr)
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q", proxyURL.Scheme)
	}
}

func proxyPort(proxyURL *url.URL) string {
	if p := proxyURL.Port(); p != "" {
		return p
	}
	if strings.EqualFold(proxyURL.Scheme, "https") {
		return "443"
	}
	return "80"
}

// dialHTTPProxyTunnel establishes a CONNECT tunnel to targetAddr. An https proxy
// is itself wrapped in TLS by the standard library, because the proxy hop is
// infrastructure rather than the impersonated upstream origin.
func dialHTTPProxyTunnel(ctx context.Context, dialer *net.Dialer, proxyURL *url.URL, targetAddr string) (net.Conn, error) {
	proxyHost := proxyURL.Hostname()
	if proxyHost == "" {
		return nil, fmt.Errorf("proxy URL is missing a host")
	}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(proxyHost, proxyPort(proxyURL)))
	if err != nil {
		return nil, err
	}
	stopCancel := context.AfterFunc(ctx, func() { _ = conn.Close() })
	if strings.EqualFold(proxyURL.Scheme, "https") {
		proxyTLS := tls.Client(conn, &tls.Config{ServerName: proxyHost, MinVersion: tls.VersionTLS12})
		if err := proxyTLS.HandshakeContext(ctx); err != nil {
			stopCancel()
			_ = conn.Close()
			return nil, fmt.Errorf("proxy TLS handshake: %w", err)
		}
		conn = proxyTLS
	}
	tunnelConn, err := writeConnectTunnel(ctx, conn, proxyURL, targetAddr)
	if err != nil {
		stopCancel()
		_ = conn.Close()
		return nil, err
	}
	return &proxyTunnel{Conn: tunnelConn, onClose: stopCancel}, nil
}

// SOCKS5 constants (RFC 1928 / RFC 1929).
const (
	socks5Version      = 0x05
	socks5AuthNone     = 0x00
	socks5AuthPassword = 0x02
	socks5CmdConnect   = 0x01
	socks5AtypIPv4     = 0x01
	socks5AtypDomain   = 0x03
	socks5AtypIPv6     = 0x04
)

// dialSOCKS5Proxy connects to targetAddr through a SOCKS5 proxy, including
// username/password authentication when the proxy URL carries credentials. A
// hostname target is sent as a domain, so the proxy performs the resolution.
func dialSOCKS5Proxy(ctx context.Context, dialer *net.Dialer, proxyURL *url.URL, targetAddr string) (net.Conn, error) {
	conn, err := dialer.DialContext(ctx, "tcp", proxyURL.Host)
	if err != nil {
		return nil, err
	}
	stopCancel := context.AfterFunc(ctx, func() { _ = conn.Close() })
	fail := func(err error) (net.Conn, error) {
		stopCancel()
		_ = conn.Close()
		return nil, err
	}
	if d, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(d)
	}

	methods := []byte{socks5AuthNone}
	if proxyURL.User != nil {
		methods = append(methods, socks5AuthPassword)
	}
	if _, err := conn.Write(append([]byte{socks5Version, byte(len(methods))}, methods...)); err != nil {
		return fail(err)
	}
	reply := make([]byte, 2)
	if _, err := io.ReadFull(conn, reply); err != nil {
		return fail(err)
	}
	if reply[0] != socks5Version {
		return fail(fmt.Errorf("SOCKS5 proxy returned version %d", reply[0]))
	}
	switch reply[1] {
	case socks5AuthNone:
	case socks5AuthPassword:
		user := proxyURL.User.Username()
		pass, _ := proxyURL.User.Password()
		if len(user) > 255 || len(pass) > 255 {
			return fail(fmt.Errorf("SOCKS5 credentials exceed 255 bytes"))
		}
		auth := []byte{0x01, byte(len(user))}
		auth = append(auth, user...)
		auth = append(auth, byte(len(pass)))
		auth = append(auth, pass...)
		if _, err := conn.Write(auth); err != nil {
			return fail(err)
		}
		if _, err := io.ReadFull(conn, reply); err != nil {
			return fail(err)
		}
		if reply[1] != 0x00 {
			return fail(fmt.Errorf("SOCKS5 authentication rejected"))
		}
	default:
		return fail(fmt.Errorf("SOCKS5 proxy requires an unsupported auth method %d", reply[1]))
	}

	host, portStr, err := net.SplitHostPort(targetAddr)
	if err != nil {
		return fail(err)
	}
	port, err := net.LookupPort("tcp", portStr)
	if err != nil {
		return fail(err)
	}
	request := []byte{socks5Version, socks5CmdConnect, 0x00}
	if ip := net.ParseIP(host); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			request = append(request, socks5AtypIPv4)
			request = append(request, v4...)
		} else {
			request = append(request, socks5AtypIPv6)
			request = append(request, ip.To16()...)
		}
	} else {
		if len(host) > 255 {
			return fail(fmt.Errorf("SOCKS5 target hostname exceeds 255 bytes"))
		}
		request = append(request, socks5AtypDomain, byte(len(host)))
		request = append(request, host...)
	}
	request = binary.BigEndian.AppendUint16(request, uint16(port))
	if _, err := conn.Write(request); err != nil {
		return fail(err)
	}

	header := make([]byte, 4)
	if _, err := io.ReadFull(conn, header); err != nil {
		return fail(err)
	}
	if header[0] != socks5Version || header[1] != 0x00 {
		return fail(fmt.Errorf("SOCKS5 connect failed with reply %d", header[1]))
	}
	var skip int
	switch header[3] {
	case socks5AtypIPv4:
		skip = 4
	case socks5AtypIPv6:
		skip = 16
	case socks5AtypDomain:
		length := make([]byte, 1)
		if _, err := io.ReadFull(conn, length); err != nil {
			return fail(err)
		}
		skip = int(length[0])
	default:
		return fail(fmt.Errorf("SOCKS5 proxy returned an unknown address type %d", header[3]))
	}
	if _, err := io.ReadFull(conn, make([]byte, skip+2)); err != nil {
		return fail(err)
	}
	_ = conn.SetDeadline(time.Time{})
	return &proxyTunnel{Conn: conn, onClose: stopCancel}, nil
}

// proxyTunnel closes the socket when the request context ends.
type proxyTunnel struct {
	net.Conn
	onClose func() bool
}

func (t *proxyTunnel) Close() error {
	if t.onClose != nil {
		t.onClose()
	}
	return t.Conn.Close()
}

// writeConnectTunnel issues an HTTP CONNECT for targetAddr over an already
// established (and, for an https proxy, encrypted) proxy connection. It returns
// a connection carrying the raw tunnel bytes, including any bytes the proxy
// already sent after its response headers.
func writeConnectTunnel(ctx context.Context, conn net.Conn, proxyURL *url.URL, targetAddr string) (net.Conn, error) {
	deadline := time.Now().Add(60 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)
	writer := bufio.NewWriter(conn)
	if _, err := fmt.Fprintf(writer, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n", targetAddr, targetAddr); err != nil {
		return nil, err
	}
	if proxyURL.User != nil {
		password, _ := proxyURL.User.Password()
		credentials := base64.StdEncoding.EncodeToString([]byte(proxyURL.User.Username() + ":" + password))
		if _, err := fmt.Fprintf(writer, "Proxy-Authorization: Basic %s\r\n", credentials); err != nil {
			return nil, err
		}
	}
	if _, err := io.WriteString(writer, "\r\n"); err != nil {
		return nil, err
	}
	if err := writer.Flush(); err != nil {
		return nil, err
	}
	reader := bufio.NewReader(&headerLimitReader{r: conn, max: maxProxyHeaderBytes})
	resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: targetAddr}})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		if resp.Body != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxProxyErrorBytes))
			_ = resp.Body.Close()
		}
		return nil, fmt.Errorf("proxy CONNECT failed with status %d", resp.StatusCode)
	}
	// A successful CONNECT response leaves the tunnel open; its body is the
	// tunnel itself, so it must not be read or closed here. Any bytes already
	// buffered belong to the tunnel and are replayed.
	_ = conn.SetDeadline(time.Time{})
	if reader.Buffered() > 0 {
		return &bufferedConn{Conn: conn, reader: reader}, nil
	}
	return conn, nil
}

// profileTransport routes each request over a transport matching its protocol
// and channel: HTTPS goes through uTLS and then HTTP/2 or HTTP/1.1 according to
// the negotiated ALPN, while cleartext HTTP stays on a standard transport so
// proxies keep working.
type profileTransport struct {
	native bool
	proxy  *url.URL
	// roots is nil in production, letting uTLS use the system trust store. Tests
	// inject a private CA here.
	roots *x509.CertPool
	h1    *http.Transport
	h2    *http2.Transport
	conns *h2ConnPool
}

func newProfileTransport(native bool, proxyURL string, roots *x509.CertPool) (*profileTransport, error) {
	var parsed *url.URL
	if p := strings.TrimSpace(proxyURL); p != "" {
		u, err := url.Parse(p)
		if err != nil {
			return nil, fmt.Errorf("invalid proxy URL %q: %w", p, err)
		}
		parsed = u
	}
	pt := &profileTransport{
		native: native,
		proxy:  parsed,
		roots:  roots,
		conns:  newH2ConnPool(),
	}
	dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	h1 := &http.Transport{
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DialContext:           dialer.DialContext,
	}
	// Cleartext requests still honour an HTTP(S) proxy; an HTTPS origin reaches
	// the proxy through dialUTLS instead.
	if parsed != nil && (strings.EqualFold(parsed.Scheme, "http") || strings.EqualFold(parsed.Scheme, "https")) {
		h1.Proxy = http.ProxyURL(parsed)
	}
	pt.h1 = h1
	pt.h2 = &http2.Transport{AllowHTTP: false}
	return pt, nil
}

// RoundTrip implements http.RoundTripper.
func (t *profileTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, fmt.Errorf("nil request or URL")
	}
	if !strings.EqualFold(req.URL.Scheme, "https") {
		return t.h1.RoundTrip(req)
	}
	addr, serverName, err := requestHostPort(req)
	if err != nil {
		return nil, err
	}
	key := t.poolKey(addr)
	// At most a few passes: a pooled connection can be retired by the peer between
	// the CanTakeNewRequest check and the write, in which case the request is
	// replayed on a fresh connection. The bound keeps a persistently failing origin
	// from looping forever.
	const maxAttempts = 3
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if cc := t.conns.get(key); cc != nil {
			resp, err := cc.RoundTrip(req)
			if err == nil {
				return resp, nil
			}
			// Retire the pooled connection so later requests dial a fresh one. The
			// pool detaches it without closing it: http2 tracks in-flight streams and
			// closes the connection itself once they finish, so a concurrent request
			// still using it is never cut off mid-stream.
			t.conns.retire(key, cc)
			continue
		}
		// No published connection for this origin. Exactly one goroutine dials and
		// the rest wait for its result: several simultaneous uTLS handshakes to one
		// host are what produced "tls: first record does not look like a TLS
		// handshake" for the concurrent asset queries.
		wait, leader := t.conns.beginDial(key)
		if !leader {
			if err := waitForDial(req.Context(), wait); err != nil {
				return nil, err
			}
			continue
		}
		conn, dialErr := dialUTLS(req.Context(), "tcp", addr, t.proxy, serverName, t.roots, t.native)
		if dialErr != nil {
			t.conns.endDial(key)
			return nil, dialErr
		}
		if conn.state.NegotiatedProtocol != "h2" {
			t.conns.endDial(key)
			return t.roundTripOnConn(req, conn)
		}
		cc, err := t.h2.NewClientConn(conn)
		if err != nil {
			_ = conn.Close()
			t.conns.endDial(key)
			return nil, err
		}
		t.conns.publish(key, cc)
		// Broadcast only after the connection is published, so a waiter that wakes
		// up always finds either this connection or an empty pool to retry against.
		t.conns.endDial(key)
		resp, err := cc.RoundTrip(req)
		if err != nil {
			t.conns.retire(key, cc)
		}
		return resp, err
	}
	return nil, fmt.Errorf("no usable HTTP/2 connection to %s after %d attempts", serverName, maxAttempts)
}

// waitForDial blocks until the origin's in-flight dial finishes or ctx expires.
func waitForDial(ctx context.Context, wait <-chan struct{}) error {
	select {
	case <-wait:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// roundTripOnConn performs one HTTP/1.1 exchange over an already handshaken uTLS
// connection. It must hand the connection to DialTLSContext rather than
// DialContext: for an https request, net/http would otherwise wrap the
// connection in a second TLS handshake and the server would see record bytes as a
// malformed request.
func (t *profileTransport) roundTripOnConn(req *http.Request, conn *tlsConn) (*http.Response, error) {
	var mu sync.Mutex
	used := false
	h1 := &http.Transport{
		// An empty (non-nil) map stops net/http from installing its bundled HTTP/2
		// support, which is what makes the HTTP/1.1 path deterministic even though
		// the connection reports a negotiated protocol.
		TLSNextProto:      map[string]func(string, *tls.Conn) http.RoundTripper{},
		DisableKeepAlives: true,
		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			mu.Lock()
			defer mu.Unlock()
			if !used {
				used = true
				return conn, nil
			}
			return dialUTLS(ctx, network, addr, t.proxy, req.URL.Hostname(), t.roots, t.native)
		},
	}
	resp, err := h1.RoundTrip(req)
	if err != nil {
		_ = conn.Close()
		h1.CloseIdleConnections()
		return nil, err
	}
	resp.Body = &closeConnBody{ReadCloser: resp.Body, conn: conn, stop: func() bool { return true }}
	return resp, nil
}

func (t *profileTransport) poolKey(addr string) string {
	if t.native {
		return "native|" + addr
	}
	return "web|" + addr
}

// CloseIdleConnections releases pooled HTTP/1.1 and HTTP/2 connections.
func (t *profileTransport) CloseIdleConnections() {
	if t.h1 != nil {
		t.h1.CloseIdleConnections()
	}
	if t.h2 != nil {
		t.h2.CloseIdleConnections()
	}
	if t.conns != nil {
		t.conns.closeAll()
	}
}

// h2ConnPool keeps one HTTP/2 client connection per origin. Publication and
// dialling are both serialized per origin: a burst of requests against a cold pool
// must produce one handshake, not one per request.
type h2ConnPool struct {
	mu      sync.Mutex
	conns   map[string]*http2.ClientConn
	dialing map[string]chan struct{}
}

func newH2ConnPool() *h2ConnPool {
	return &h2ConnPool{
		conns:   make(map[string]*http2.ClientConn),
		dialing: make(map[string]chan struct{}),
	}
}

func (p *h2ConnPool) get(key string) *http2.ClientConn {
	p.mu.Lock()
	defer p.mu.Unlock()
	cc := p.conns[key]
	if cc == nil {
		return nil
	}
	// Reserve the stream slot, don't merely ask whether one exists. A connection
	// published before its first SETTINGS frame can answer CanTakeNewRequest
	// "no" for a moment; checking without reserving let a waiter fall through to
	// its own dial and race a second handshake. The reservation is consumed by
	// the next RoundTrip, so a caller that does not send here must hand it back.
	if cc.ReserveNewRequest() {
		return cc
	}
	// Detach only. A connection that cannot take a new request may still be
	// draining streams started earlier, and closing it here would abort them.
	delete(p.conns, key)
	return nil
}

// beginDial claims the right to dial key. A single caller becomes the leader and
// must call endDial; every other caller receives the channel that closes when the
// leader finishes.
func (p *h2ConnPool) beginDial(key string) (<-chan struct{}, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if wait, ok := p.dialing[key]; ok {
		return wait, false
	}
	wait := make(chan struct{})
	p.dialing[key] = wait
	return wait, true
}

// endDial releases the dial slot and wakes every waiter.
func (p *h2ConnPool) endDial(key string) {
	p.mu.Lock()
	wait, ok := p.dialing[key]
	if ok {
		delete(p.dialing, key)
	}
	p.mu.Unlock()
	if ok {
		close(wait)
	}
}

// publish installs the freshly dialled connection for key. Only the dial leader
// calls it, so the incumbent, when present, is already unable to take requests.
func (p *h2ConnPool) publish(key string, cc *http2.ClientConn) {
	p.mu.Lock()
	old := p.conns[key]
	p.conns[key] = cc
	p.mu.Unlock()
	if old != nil && old != cc {
		_ = old.Close()
	}
}

// retire detaches cc from the pool after a failed request. It does not close the
// connection: other goroutines may still hold a reference and have streams in
// flight, and closing it is what produced "client connection force closed via
// ClientConn.Close" for every concurrent asset query.
func (p *h2ConnPool) retire(key string, cc *http2.ClientConn) {
	p.mu.Lock()
	if p.conns[key] == cc {
		delete(p.conns, key)
	}
	p.mu.Unlock()
}

func (p *h2ConnPool) closeAll() {
	p.mu.Lock()
	all := p.conns
	p.conns = make(map[string]*http2.ClientConn)
	p.mu.Unlock()
	for _, cc := range all {
		_ = cc.Close()
	}
}

// requestHostPort derives the dial address and TLS server name for a request.
func requestHostPort(req *http.Request) (addr, serverName string, err error) {
	u := req.URL
	if u.Hostname() == "" {
		return "", "", fmt.Errorf("request URL is missing a host")
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	serverName = u.Hostname()
	return net.JoinHostPort(serverName, port), serverName, nil
}
