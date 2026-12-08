package chromehttp

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"bohrium-club-auto/internal/deviceprofile"
)

func TestChromeHeadersInjected(t *testing.T) {
	var (
		mu                                               sync.Mutex
		gotUA, gotSecCH, gotMobile, gotPlatform, gotLang string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotUA = r.Header.Get("User-Agent")
		gotSecCH = r.Header.Get("Sec-CH-UA")
		gotMobile = r.Header.Get("Sec-CH-UA-Mobile")
		gotPlatform = r.Header.Get("Sec-CH-UA-Platform")
		gotLang = r.Header.Get("Accept-Language")
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	cli, err := New(Options{})
	if err != nil {
		t.Fatalf("New client: %v", err)
	}
	if _, err := cli.DoJSON(context.Background(), http.MethodGet, srv.URL, nil, nil); err != nil {
		t.Fatalf("DoJSON: %v", err)
	}

	mu.Lock()
	ua, secCH, mobile, platform, lang := gotUA, gotSecCH, gotMobile, gotPlatform, gotLang
	mu.Unlock()

	if strings.Contains(ua, "Go-http-client") {
		t.Fatalf("leaked Go default User-Agent: %q", ua)
	}
	if !strings.Contains(ua, "Chrome/") || !strings.Contains(ua, "Safari/537.36") {
		t.Fatalf("expected Chrome UA, got %q", ua)
	}
	if !strings.Contains(secCH, "Google Chrome") {
		t.Fatalf("expected Sec-CH-UA with Google Chrome, got %q", secCH)
	}
	if mobile != "?0" || platform != `"Windows"` || lang == "" {
		t.Fatalf("unexpected CH/lang headers: mobile=%q platform=%q lang=%q", mobile, platform, lang)
	}
}

func TestCustomChromeUADerivesSecCH(t *testing.T) {
	cli, err := New(Options{
		UserAgent: "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/142.0.0.0 Safari/537.36",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if !strings.Contains(cli.secCHUA, `v="142"`) {
		t.Fatalf("expected Sec-CH-UA major version 142, got %q", cli.secCHUA)
	}
}

// recordedHeaders captures what one channel actually put on the wire.
type recordedHeaders struct {
	mu       sync.Mutex
	ua       string
	secCH    string
	platform string
	lang     string
}

func (r *recordedHeaders) set(req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ua = req.Header.Get("User-Agent")
	r.secCH = req.Header.Get("Sec-CH-UA")
	r.platform = req.Header.Get("Sec-CH-UA-Platform")
	r.lang = req.Header.Get("Accept-Language")
}

func (r *recordedHeaders) snapshot() recordedHeaders {
	r.mu.Lock()
	defer r.mu.Unlock()
	return recordedHeaders{ua: r.ua, secCH: r.secCH, platform: r.platform, lang: r.lang}
}

func newHeaderRecordingServer(t *testing.T, seen *recordedHeaders) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.set(r)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestWithProfileSendsMatchingPlatform proves a macOS profile is not announced to
// upstream as Windows: the Client Hints platform is derived from the profile, not
// from a package constant, on both the buffered and the streaming Web channel.
func TestWithProfileSendsMatchingPlatform(t *testing.T) {
	macUA, err := deviceprofile.CanonicalUserAgent(136, deviceprofile.PlatformMacOS)
	if err != nil {
		t.Fatalf("CanonicalUserAgent: %v", err)
	}
	for _, channel := range []string{"DoJSON", "DoStream"} {
		t.Run(channel, func(t *testing.T) {
			var seen recordedHeaders
			srv := newHeaderRecordingServer(t, &seen)

			base, err := New(Options{})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if got := base.SecCHUAPlatform(); got != `"Windows"` {
				t.Fatalf("base platform = %q, want \"Windows\"", got)
			}
			mac := base.WithProfile(deviceprofile.Profile{UserAgent: macUA})
			if got := mac.SecCHUAPlatform(); got != `"macOS"` {
				t.Fatalf("profile platform = %q, want \"macOS\"", got)
			}

			switch channel {
			case "DoJSON":
				if _, err := mac.DoJSON(context.Background(), http.MethodGet, srv.URL, nil, nil); err != nil {
					t.Fatalf("DoJSON: %v", err)
				}
			case "DoStream":
				req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := mac.DoStream(req)
				if err != nil {
					t.Fatalf("DoStream: %v", err)
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}

			got := seen.snapshot()
			if got.ua != macUA {
				t.Fatalf("User-Agent = %q, want the macOS profile UA", got.ua)
			}
			if got.platform != `"macOS"` {
				t.Fatalf("Sec-CH-UA-Platform = %q, want \"macOS\"", got.platform)
			}
			if !strings.Contains(got.secCH, `v="136"`) {
				t.Fatalf("Sec-CH-UA = %q, want the profile major", got.secCH)
			}
			// The profile clone must not have mutated the shared client.
			if base.SecCHUA() != DefaultSecCHUA || base.UserAgent() != DefaultChromeUA {
				t.Fatal("WithProfile mutated the receiver")
			}
		})
	}
}

// TestNativeChannelSendsNoBrowserHints guards the desktop channel: it must not
// gain a Chrome UA or Client Hints just because the Web channel now derives them
// from a profile.
func TestNativeChannelSendsNoBrowserHints(t *testing.T) {
	var seen recordedHeaders
	srv := newHeaderRecordingServer(t, &seen)
	cli, err := New(Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := cli.DoNative(req)
	if err != nil {
		t.Fatalf("DoNative: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	got := seen.snapshot()
	if got.ua != "" {
		t.Fatalf("native User-Agent = %q, want none", got.ua)
	}
	if got.secCH != "" || got.platform != "" || got.lang != "" {
		t.Fatalf("native request leaked browser hints: secCH=%q platform=%q lang=%q", got.secCH, got.platform, got.lang)
	}
}

func TestDoTransferBypassesShortRPCTimeout(t *testing.T) {
	var (
		mu  sync.Mutex
		uas = map[string]string{}
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		uas[r.URL.Path] = r.Header.Get("User-Agent")
		mu.Unlock()
		select {
		case <-time.After(120 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("uploaded-ok"))
	}))
	defer srv.Close()

	cli, err := New(Options{Timeout: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Standard DoRaw enforces short RPC Timeout (50ms) -> should fail with timeout
	if _, err := cli.DoRaw(context.Background(), http.MethodPost, srv.URL+"/rpc", []byte("payload"), nil); err == nil {
		t.Fatalf("expected DoRaw to time out with 50ms RPC timeout")
	}

	// DoTransfer does not enforce short RPC Timeout -> should succeed and keep Chrome UA
	resp, err := cli.DoTransfer(context.Background(), http.MethodPost, srv.URL+"/transfer", []byte("payload"), nil)
	if err != nil {
		t.Fatalf("DoTransfer failed unexpectedly: %v", err)
	}
	if resp.StatusCode != http.StatusOK || string(resp.Body) != "uploaded-ok" {
		t.Fatalf("unexpected DoTransfer response: status=%d body=%q", resp.StatusCode, string(resp.Body))
	}
	mu.Lock()
	gotUA := uas["/transfer"]
	mu.Unlock()
	if !strings.Contains(gotUA, "Chrome/") {
		t.Fatalf("expected Chrome UA on DoTransfer, got %q", gotUA)
	}
}

// TestDoJSONNoTimeoutOutlivesRPCDeadline pins the reason the reader poller uses its own method:
// the short RPC timeout must still abort DoJSON, while DoJSONNoTimeout completes the same slow
// response under a caller deadline. It also checks that the no-timeout path keeps the Chrome
// header set and that a parent context deadline still stops it.
func TestDoJSONNoTimeoutOutlivesRPCDeadline(t *testing.T) {
	var (
		mu  sync.Mutex
		uas = map[string]string{}
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		uas[r.URL.Path] = r.Header.Get("User-Agent")
		mu.Unlock()
		select {
		case <-time.After(120 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":0,"data":{"kind":"ready"}}`))
	}))
	defer srv.Close()

	cli, err := New(Options{Timeout: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if _, err := cli.DoJSON(context.Background(), http.MethodGet, srv.URL+"/rpc", nil, nil); err == nil {
		t.Fatalf("expected DoJSON to time out with the 50ms RPC timeout")
	}

	resp, err := cli.DoJSONNoTimeout(context.Background(), http.MethodGet, srv.URL+"/poll", nil, nil)
	if err != nil {
		t.Fatalf("DoJSONNoTimeout failed unexpectedly: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(resp.Body), `"ready"`) {
		t.Fatalf("unexpected DoJSONNoTimeout response: status=%d body=%q", resp.StatusCode, string(resp.Body))
	}
	mu.Lock()
	gotUA := uas["/poll"]
	mu.Unlock()
	if !strings.Contains(gotUA, "Chrome/") {
		t.Fatalf("expected Chrome UA on DoJSONNoTimeout, got %q", gotUA)
	}

	// A caller deadline must still bound the no-timeout path: this is the only cancellation
	// authority left once Client.Timeout is absent.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := cli.DoJSONNoTimeout(ctx, http.MethodGet, srv.URL+"/bounded", nil, nil); err == nil {
		t.Fatalf("expected DoJSONNoTimeout to respect the caller context deadline")
	}
}
