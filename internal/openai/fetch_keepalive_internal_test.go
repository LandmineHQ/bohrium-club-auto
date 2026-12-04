package openai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"bohrium-club-auto/internal/webfetch"
)

// slowPageFetch stands in for a page load that outlives the keepalive delay, so
// the handler's committed-response branch is exercised without any network.
func slowPageFetch(delay time.Duration) func(context.Context, webPageFetcher, string) (deepSeekFetchResponse, int, error) {
	return func(ctx context.Context, _ webPageFetcher, _ string) (deepSeekFetchResponse, int, error) {
		select {
		case <-ctx.Done():
			return deepSeekFetchResponse{}, 0, ctx.Err()
		case <-time.After(delay):
		}
		return deepSeekFetchResponse{Title: "Slow page", Content: "# Body"}, http.StatusOK, nil
	}
}

func stubPageFetch(t *testing.T, fn func(context.Context, webPageFetcher, string) (deepSeekFetchResponse, int, error)) {
	t.Helper()
	original := webPageFetchFunc
	t.Cleanup(func() { webPageFetchFunc = original })
	webPageFetchFunc = fn
}

func fetchRequest(t *testing.T, ctx context.Context) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/tools/fetch",
		strings.NewReader(`{"url":"https://example.org/article"}`)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	return req
}

// fetchTestServer serves the fetch handler over real HTTP so status-line and
// keepalive behaviour are observed as a caller sees them; a ResponseRecorder
// records an informational 103 as the response status and would hide it.
type fetchTestResult struct {
	status  int
	header  http.Header
	body    string
	elapsed time.Duration
}

func serveFetchOverHTTP(t *testing.T, gw *Gateway, requestBody string) fetchTestResult {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gw.handleDeepSeekFetch(w, r)
	}))
	t.Cleanup(srv.Close)
	start := time.Now()
	resp, err := http.Post(srv.URL, "application/json", strings.NewReader(requestBody))
	if err != nil {
		t.Fatalf("post fetch: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read fetch body: %v", err)
	}
	return fetchTestResult{status: resp.StatusCode, header: resp.Header, body: string(raw), elapsed: time.Since(start)}
}

// TestFetchEndpointKeepsConnectionAliveBeforeSlowPage covers the reason the
// keepalive exists: a synchronous handler that writes nothing while a page is
// fetched is aborted by the caller or an intermediary. The fetch endpoint must
// send an informational response early, then one ordinary 200 JSON document.
func TestFetchEndpointKeepsConnectionAliveBeforeSlowPage(t *testing.T) {
	gw, _, _, _ := newBillingReviewGateway(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("fetch must not reach the account upstream: %s", r.URL.Path)
	})
	gw.SetPreHeaderKeepaliveDelay(10 * time.Millisecond)
	gw.SetKeepaliveInterval(5 * time.Millisecond)
	stubPageFetch(t, slowPageFetch(120*time.Millisecond))

	got := serveFetchOverHTTP(t, gw, `{"url":"https://example.org/article"}`)

	if got.status != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", got.status, got.body)
	}
	if got.elapsed < 120*time.Millisecond {
		t.Fatalf("test did not wait for the fetch: %s", got.elapsed)
	}
	var page deepSeekFetchResponse
	if err := json.Unmarshal([]byte(got.body), &page); err != nil {
		t.Fatalf("body is not one JSON document: %v in %q", err, truncateText(got.body, 120))
	}
	if page.Title != "Slow page" || page.Content != "# Body" {
		t.Fatalf("unexpected page payload: %+v", page)
	}
}

// TestFetchEndpointSlowFailureKeepsRealStatus verifies what a caller receives
// when a transport failure surfaces only after the keepalive window: the real
// error status and envelope, never a 200 that wraps an error object.
func TestFetchEndpointSlowFailureKeepsRealStatus(t *testing.T) {
	gw, _, _, _ := newBillingReviewGateway(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("fetch must not reach the account upstream: %s", r.URL.Path)
	})
	gw.SetPreHeaderKeepaliveDelay(10 * time.Millisecond)
	gw.SetKeepaliveInterval(5 * time.Millisecond)
	stubPageFetch(t, func(context.Context, webPageFetcher, string) (deepSeekFetchResponse, int, error) {
		time.Sleep(80 * time.Millisecond)
		return deepSeekFetchResponse{}, http.StatusTooManyRequests, &webFetchHTTPError{
			Status: http.StatusTooManyRequests, Header: http.Header{}, Body: []byte(`{"error":"slow down"}`),
		}
	})

	got := serveFetchOverHTTP(t, gw, `{"url":"https://example.org/article"}`)

	if got.status != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want the target's 429: %s", got.status, got.body)
	}
	var env ErrorEnvelope
	if err := json.Unmarshal([]byte(got.body), &env); err != nil {
		t.Fatalf("body is not an error envelope: %v in %q", err, got.body)
	}
	if env.Error.Origin != OriginUpstream || env.Error.Stage == "" || env.Error.Code == nil {
		t.Fatalf("rejection lost its provenance: %+v", env.Error)
	}
	if got.header.Get("X-Bohrium-Error-Code") == "" {
		t.Fatal("a fresh error response must keep the provenance headers")
	}
}

// TestFetchEndpointCancellationStaysSilent keeps a caller that gave up from
// receiving a body or a misleading upstream label.
func TestFetchEndpointCancellationStaysSilent(t *testing.T) {
	gw, _, _, _ := newBillingReviewGateway(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("fetch must not reach the account upstream: %s", r.URL.Path)
	})
	gw.SetPreHeaderKeepaliveDelay(5 * time.Millisecond)
	gw.SetKeepaliveInterval(5 * time.Millisecond)
	stubPageFetch(t, func(ctx context.Context, _ webPageFetcher, _ string) (deepSeekFetchResponse, int, error) {
		<-ctx.Done()
		return deepSeekFetchResponse{}, 0, ctx.Err()
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gw.handleDeepSeekFetch(w, r)
	}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, strings.NewReader(`{"url":"https://example.org/article"}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		// The caller cancelled its own request; a transport error here is the
		// expected outcome and means no response body was delivered at all.
		return
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if strings.Contains(strings.ToLower(string(body)), "upstream") {
		t.Fatalf("a caller disconnect must not be labelled upstream: %s", body)
	}
}

// TestFetchEndpointTimeoutReturns504 verifies the status a caller receives for a
// fetch that exhausts its deadline after the keepalive window: 504, not a 200
// body carrying a timeout.
func TestFetchEndpointTimeoutReturns504(t *testing.T) {
	gw, _, _, _ := newBillingReviewGateway(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("fetch must not reach the account upstream: %s", r.URL.Path)
	})
	gw.SetPreHeaderKeepaliveDelay(10 * time.Millisecond)
	gw.SetKeepaliveInterval(5 * time.Millisecond)
	stubPageFetch(t, func(context.Context, webPageFetcher, string) (deepSeekFetchResponse, int, error) {
		time.Sleep(80 * time.Millisecond)
		return deepSeekFetchResponse{}, 0, &webfetch.FetchError{Kind: webfetch.ErrorTimeout, Err: context.DeadlineExceeded}
	})

	got := serveFetchOverHTTP(t, gw, `{"url":"https://example.org/article"}`)

	if got.status != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504: %s", got.status, got.body)
	}
	if code := got.header.Get("X-Bohrium-Error-Code"); code != "fetch_timeout" {
		t.Fatalf("X-Bohrium-Error-Code = %q, want fetch_timeout", code)
	}
	var env ErrorEnvelope
	if err := json.Unmarshal([]byte(got.body), &env); err != nil {
		t.Fatalf("body is not an error envelope: %v in %q", err, got.body)
	}
	if code, _ := env.Error.Code.(string); code != "fetch_timeout" {
		t.Fatalf("code = %v, want fetch_timeout: %+v", env.Error.Code, env.Error)
	}
	if env.Error.Origin != OriginUpstream {
		t.Fatalf("origin = %q, want upstream", env.Error.Origin)
	}
	if !strings.HasPrefix(env.Error.Message, "[upstream] ") {
		t.Fatalf("message = %q, want the [upstream] prefix", env.Error.Message)
	}
}

// TestFetchEndpointBlockedURLKeepsStatus verifies that a fast rejection still
// reaches the caller as an error envelope with its own classification.
func TestFetchEndpointBlockedURLKeepsStatus(t *testing.T) {
	gw, _, _, _ := newBillingReviewGateway(t, func(w http.ResponseWriter, r *http.Request) {})
	gw.SetPreHeaderKeepaliveDelay(10 * time.Millisecond)
	stubPageFetch(t, func(context.Context, webPageFetcher, string) (deepSeekFetchResponse, int, error) {
		return deepSeekFetchResponse{}, 0, &webfetch.FetchError{Kind: webfetch.ErrorBlockedURL}
	})

	resp := httptest.NewRecorder()
	gw.handleDeepSeekFetch(resp, fetchRequest(t, context.Background()))

	if resp.Code == http.StatusOK {
		t.Fatalf("a rejected fetch must not be reported as 200: %s", resp.Body.String())
	}
	var env ErrorEnvelope
	if err := json.Unmarshal(resp.Body.Bytes(), &env); err != nil {
		t.Fatalf("expected an OpenAI error envelope, got %q", resp.Body.String())
	}
	if code, _ := env.Error.Code.(string); code != "search_invalid_request" {
		t.Fatalf("blocked URL was classified as %v: %+v", env.Error.Code, env.Error)
	}
	if env.Error.Origin != OriginClient && env.Error.Origin != OriginGateway {
		t.Fatalf("blocked URL came from the wrong layer: %+v", env.Error)
	}
}
