package chromehttp

import (
	"context"
	"crypto/x509"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	utls "github.com/refraction-networking/utls"
)

// trustedPool returns a certificate pool containing the test server's CA.
func trustedPool(t *testing.T, srv *httptest.Server) *x509.CertPool {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	return pool
}

// rawHelloRecorder terminates TLS just far enough to read the ClientHello bytes,
// then closes the connection. Parsing those bytes is the only way to assert on
// GREASE extensions and cipher-suite ordering.
type rawHelloRecorder struct {
	mu     sync.Mutex
	hellos [][]byte
	ln     net.Listener
	wg     sync.WaitGroup
}

func startRawHelloRecorder(t *testing.T) *rawHelloRecorder {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &rawHelloRecorder{ln: ln}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go r.capture(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		r.wg.Wait()
	})
	return r
}

func (r *rawHelloRecorder) capture(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	header := make([]byte, 5)
	if _, err := io.ReadFull(conn, header); err != nil {
		return
	}
	if header[0] != 0x16 { // handshake record
		return
	}
	length := int(binary.BigEndian.Uint16(header[3:5]))
	if length <= 0 || length > 1<<16 {
		return
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(conn, body); err != nil {
		return
	}
	r.mu.Lock()
	r.hellos = append(r.hellos, body)
	r.mu.Unlock()
}

func (r *rawHelloRecorder) addr() string { return r.ln.Addr().String() }

func (r *rawHelloRecorder) last() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.hellos) == 0 {
		return nil
	}
	return r.hellos[len(r.hellos)-1]
}

// dialAndRecord opens a uTLS connection to recorder and returns the captured
// ClientHello. The handshake itself is expected to fail (the recorder does not
// complete it), which is fine: the bytes are sent first.
func dialAndRecord(t *testing.T, recorder *rawHelloRecorder, native bool) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = dialUTLS(ctx, "tcp", recorder.addr(), nil, "recorder.test", nil, native)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if h := recorder.last(); h != nil {
			return h
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("no ClientHello captured")
	return nil
}

// parsedHello is the subset of the ClientHello these tests assert on.
type parsedHello struct {
	cipherSuites []uint16
	extensions   []uint16
}

// parseClientHello decodes a TLS handshake record body into the fields that
// distinguish the presets.
func parseClientHello(t *testing.T, body []byte) parsedHello {
	t.Helper()
	// handshake header: type(1) length(3)
	if len(body) < 4 || body[0] != 0x01 {
		t.Fatalf("not a ClientHello: % x", body[:min(4, len(body))])
	}
	rest := body[4:]
	// legacy_version(2) + random(32)
	if len(rest) < 34 {
		t.Fatal("truncated ClientHello")
	}
	rest = rest[34:]
	// session_id
	if len(rest) < 1 {
		t.Fatal("truncated session id")
	}
	sidLen := int(rest[0])
	if len(rest) < 1+sidLen {
		t.Fatal("truncated session id body")
	}
	rest = rest[1+sidLen:]
	// cipher_suites
	if len(rest) < 2 {
		t.Fatal("truncated cipher suites")
	}
	csLen := int(binary.BigEndian.Uint16(rest[0:2]))
	if len(rest) < 2+csLen {
		t.Fatal("truncated cipher suite list")
	}
	cs := rest[2 : 2+csLen]
	var suites []uint16
	for i := 0; i+1 < len(cs); i += 2 {
		suites = append(suites, binary.BigEndian.Uint16(cs[i:i+2]))
	}
	rest = rest[2+csLen:]
	// compression_methods
	if len(rest) < 1 {
		t.Fatal("truncated compression methods")
	}
	cmLen := int(rest[0])
	if len(rest) < 1+cmLen {
		t.Fatal("truncated compression method list")
	}
	rest = rest[1+cmLen:]
	// extensions
	var exts []uint16
	if len(rest) >= 2 {
		extLen := int(binary.BigEndian.Uint16(rest[0:2]))
		if len(rest) >= 2+extLen {
			ext := rest[2 : 2+extLen]
			for i := 0; i+3 < len(ext); {
				id := binary.BigEndian.Uint16(ext[i : i+2])
				l := int(binary.BigEndian.Uint16(ext[i+2 : i+4]))
				exts = append(exts, id)
				i += 4 + l
			}
		}
	}
	return parsedHello{cipherSuites: suites, extensions: exts}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func containsGREASE(values []uint16) bool {
	for _, v := range values {
		if v&0x0f0f == 0x0a0a {
			return true
		}
	}
	return false
}

func equalUint16(a, b []uint16) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestChannelsSendDifferentClientHellos is the central assertion of this change:
// the browser and desktop channels must differ in the handshake itself, not only
// in the User-Agent string.
func TestChannelsSendDifferentClientHellos(t *testing.T) {
	recorder := startRawHelloRecorder(t)
	web := parseClientHello(t, dialAndRecord(t, recorder, false))
	native := parseClientHello(t, dialAndRecord(t, recorder, true))

	if len(web.cipherSuites) == 0 || len(native.cipherSuites) == 0 {
		t.Fatal("no cipher suites parsed")
	}
	if equalUint16(web.cipherSuites, native.cipherSuites) {
		t.Fatalf("both channels offered the same cipher suites: %v", web.cipherSuites)
	}
	// Chrome's preset leads with a GREASE placeholder; the rustls-style hello
	// deliberately has none.
	if !containsGREASE(web.cipherSuites) {
		t.Errorf("web channel lost its GREASE cipher suite: %v", web.cipherSuites)
	}
	if containsGREASE(native.cipherSuites) {
		t.Errorf("native channel must not send GREASE cipher suites, got %v", native.cipherSuites)
	}
	// The extension sets must also differ, because rustls omits several
	// Chromium-only extensions.
	if equalUint16(web.extensions, native.extensions) {
		t.Fatalf("both channels sent the same extensions: %v", web.extensions)
	}
	if containsGREASE(native.extensions) {
		t.Errorf("native channel must not send GREASE extensions, got %v", native.extensions)
	}
}

// TestWebChannelNegotiatesHTTP2 proves the browser channel really reaches HTTP/2
// over a uTLS handshake, which the standard library's TLS stack cannot do on its
// own once a custom handshake is involved.
func TestWebChannelNegotiatesHTTP2(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Proto)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	client := newTestClient(t, srv, false, false)
	resp, err := client.Do(mustRequest(t, srv.URL))
	if err != nil {
		t.Fatalf("web request: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.ProtoMajor != 2 {
		t.Fatalf("web channel used %s, want HTTP/2", resp.Proto)
	}
	if strings.TrimSpace(string(body)) != "HTTP/2.0" {
		t.Fatalf("server observed %q, want HTTP/2.0", string(body))
	}
}

// TestNativeChannelNegotiatesHTTP2 proves the desktop channel keeps HTTP/2 as
// well, so the rustls-style hello did not cost the protocol version.
func TestNativeChannelNegotiatesHTTP2(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Proto)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	client := newTestClient(t, srv, true, false)
	resp, err := client.DoNative(mustRequest(t, srv.URL))
	if err != nil {
		t.Fatalf("native request: %v", err)
	}
	defer resp.Body.Close()
	if resp.ProtoMajor != 2 {
		t.Fatalf("native channel used %s, want HTTP/2", resp.Proto)
	}
}

// TestWebChannelFallsBackToHTTP1 proves ALPN is honoured rather than assumed: a
// server that only offers HTTP/1.1 must receive an HTTP/1.1 request.
func TestWebChannelFallsBackToHTTP1(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Proto)
	}))
	defer srv.Close()

	client := newTestClient(t, srv, false, false)
	resp, err := client.Do(mustRequest(t, srv.URL))
	if err != nil {
		t.Fatalf("web request: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.ProtoMajor != 1 {
		t.Fatalf("web channel used %s, want HTTP/1.1", resp.Proto)
	}
	if strings.TrimSpace(string(body)) != "HTTP/1.1" {
		t.Fatalf("server observed %q, want HTTP/1.1", string(body))
	}
}

// TestUntrustedCertificateIsRejected proves certificate verification survived the
// rewrite: a certificate outside the trust store must fail the handshake.
func TestUntrustedCertificateIsRejected(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()

	client := newTestClient(t, srv, false, true /* skip roots */)
	if _, err := client.Do(mustRequest(t, srv.URL)); err == nil {
		t.Fatal("untrusted certificate was accepted")
	}
}

// TestTrustedPrivateCAIsAccepted is the positive counterpart, so the failure above
// is about verification and not about an unusable transport.
func TestTrustedPrivateCAIsAccepted(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()

	client := newTestClient(t, srv, false, false)
	resp, err := client.Do(mustRequest(t, srv.URL))
	if err != nil {
		t.Fatalf("trusted server rejected: %v", err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatal(err)
	}
}

// TestStreamCancellationClosesConnection proves a cancelled stream request stops
// the exchange instead of hanging until the server ends it.
func TestStreamCancellationClosesConnection(t *testing.T) {
	started := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	tr, err := newProfileTransport(false, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	tr.roots = trustedPool(t, srv)
	client := &Client{
		streamClient: &http.Client{
			Transport: &chromeTransport{base: tr, userAgent: DefaultChromeUA, secCHUA: DefaultSecCHUA},
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.DoStream(req)
	if err != nil {
		t.Fatalf("stream request: %v", err)
	}
	defer resp.Body.Close()
	<-started
	cancel()
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled stream did not close")
	}
}

// TestCleartextProxyReceivesAbsoluteURI proves cleartext requests still travel
// through an HTTP proxy, so adding uTLS did not silently disable proxying.
func TestCleartextProxyReceivesAbsoluteURI(t *testing.T) {
	var gotURI string
	var mu sync.Mutex
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotURI = r.RequestURI
		mu.Unlock()
		_, _ = io.WriteString(w, "through-proxy")
	}))
	defer proxy.Close()

	tr, err := newProfileTransport(false, proxy.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &Client{
		httpClient: &http.Client{
			Transport: &chromeTransport{base: tr, userAgent: DefaultChromeUA, secCHUA: DefaultSecCHUA},
			Timeout:   5 * time.Second,
		},
	}
	req, err := http.NewRequest(http.MethodGet, "http://origin.example/path", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("proxied cleartext request: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "through-proxy" {
		t.Fatalf("body = %q", body)
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.HasPrefix(gotURI, "http://origin.example/") {
		t.Fatalf("proxy saw %q, want an absolute URI", gotURI)
	}
}

// TestHTTPSProxyTunnelCarriesUTLS proves an HTTPS origin reached through an
// HTTP proxy still presents the uTLS ClientHello rather than Go's.
func TestHTTPSProxyTunnelCarriesUTLS(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "tunneled")
	}))
	defer srv.Close()

	// A CONNECT-capable proxy that dials the target directly.
	var sawConnect string
	var mu sync.Mutex
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT required", http.StatusMethodNotAllowed)
			return
		}
		mu.Lock()
		sawConnect = r.RequestURI
		mu.Unlock()
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijack unsupported", http.StatusInternalServerError)
			return
		}
		upstream, err := net.Dial("tcp", r.RequestURI)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		clientConn, rw, err := hijacker.Hijack()
		if err != nil {
			_ = upstream.Close()
			return
		}
		_, _ = rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		_ = rw.Flush()
		go func() {
			_, _ = io.Copy(upstream, rw)
			_ = upstream.Close()
		}()
		_, _ = io.Copy(clientConn, upstream)
		_ = clientConn.Close()
	}))
	defer proxy.Close()

	tr, err := newProfileTransport(false, proxy.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	tr.roots = trustedPool(t, srv)
	client := &Client{
		httpClient: &http.Client{
			Transport: &chromeTransport{base: tr, userAgent: DefaultChromeUA, secCHUA: DefaultSecCHUA},
			Timeout:   10 * time.Second,
		},
	}
	resp, err := client.Do(mustRequest(t, srv.URL))
	if err != nil {
		t.Fatalf("tunneled request: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "tunneled" {
		t.Fatalf("body = %q", body)
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(sawConnect, "127.0.0.1") {
		t.Fatalf("proxy saw CONNECT %q", sawConnect)
	}
}

// TestColdPoolConcurrentRequestsShareSingleConnection covers the failure mode that
// silently zeroed every asset reading: GetPointsAndCapacity fires a burst of
// requests at one origin against an empty pool. Each goroutine used to dial its own
// connection and then close the previous one on insert, so most of the burst failed
// with "http2: client connection force closed via ClientConn.Close" or a bad TLS
// record. The invariant is that the burst shares one handshake and every request
// succeeds.
func TestColdPoolConcurrentRequestsShareSingleConnection(t *testing.T) {
	var connections atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Proto)
	}))
	srv.EnableHTTP2 = true
	// net/http exposes no "handshake complete" state, so count accepted TCP
	// connections instead. With EnableHTTP2 every accepted connection performs a
	// TLS handshake, so one connection means one handshake. http2 may open a second
	// connection only if the first stops accepting streams, which is exactly the
	// regression this test guards against.
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	srv.StartTLS()
	defer srv.Close()

	client := newTestClient(t, srv, false, false)
	const burst = 8

	var wg sync.WaitGroup
	errs := make(chan error, burst)
	protos := make([]int, burst)
	for i := 0; i < burst; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			resp, err := client.Do(mustRequest(t, srv.URL+"/asset/"+strconv.Itoa(idx)))
			if err != nil {
				errs <- fmt.Errorf("request %d: %w", idx, err)
				return
			}
			defer resp.Body.Close()
			_, _ = io.Copy(io.Discard, resp.Body)
			protos[idx] = resp.ProtoMajor
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if t.Failed() {
		t.Fatalf("concurrent burst failed; connections=%d", connections.Load())
	}
	for idx, major := range protos {
		if major != 2 {
			t.Fatalf("request %d used HTTP/%d, want HTTP/2", idx, major)
		}
	}
	if got := connections.Load(); got != 1 {
		t.Fatalf("cold-pool burst opened %d TCP connections, want 1", got)
	}
}

func mustRequest(t *testing.T, rawURL string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

// newTestClient builds a Client wired to one profile transport, trusting the test
// server's certificate unless skipRoots asks for the production trust store.
func newTestClient(t *testing.T, srv *httptest.Server, native, skipRoots bool) *Client {
	t.Helper()
	tr, err := newProfileTransport(native, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !skipRoots {
		tr.roots = trustedPool(t, srv)
	}
	if native {
		cli := &http.Client{
			Transport: &nativeTransport{base: tr},
			Timeout:   10 * time.Second,
		}
		return &Client{nativeClient: cli, nativeStreamClient: cli}
	}
	cli := &http.Client{
		Transport: &chromeTransport{base: tr, userAgent: DefaultChromeUA, secCHUA: DefaultSecCHUA},
		Timeout:   10 * time.Second,
	}
	return &Client{httpClient: cli, streamClient: cli}
}

var _ = utls.HelloChrome_133
