package openai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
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

// TestFetchEndpointKeepaliveCommitsBeforeSlowPage covers the case that made slow
// image edits fail: a synchronous handler that writes nothing until the upstream
// answers is aborted by the caller. The fetch endpoint must send HTTP 200 and a
// JSON-legal whitespace byte early, then continue with one valid JSON document.
func TestFetchEndpointKeepaliveCommitsBeforeSlowPage(t *testing.T) {
	gw, _, _, _ := newBillingReviewGateway(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("fetch must not reach the account upstream: %s", r.URL.Path)
	})
	gw.SetPreHeaderKeepaliveDelay(10 * time.Millisecond)
	gw.SetKeepaliveInterval(5 * time.Millisecond)

	original := webPageFetchFunc
	t.Cleanup(func() { webPageFetchFunc = original })
	webPageFetchFunc = slowPageFetch(120 * time.Millisecond)

	req := httptest.NewRequest(http.MethodPost, "/v1/tools/fetch",
		strings.NewReader(`{"url":"https://example.org/article"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	start := time.Now()
	gw.handleDeepSeekFetch(rec, req)
	elapsed := time.Since(start)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if elapsed < 120*time.Millisecond {
		t.Fatalf("test did not wait for the fetch: %s", elapsed)
	}
	raw := rec.Body.String()
	if !strings.HasPrefix(raw, " ") {
		t.Fatalf("keepalive byte missing before the body: %q", truncateText(raw, 32))
	}
	if !rec.Flushed {
		t.Fatal("keepalive response was never flushed to the caller")
	}
	trimmed := strings.TrimLeft(raw, " ")
	var page deepSeekFetchResponse
	if err := json.Unmarshal([]byte(trimmed), &page); err != nil {
		t.Fatalf("committed body is not one JSON document: %v in %q", err, truncateText(raw, 120))
	}
	if page.Title != "Slow page" || page.Content != "# Body" {
		t.Fatalf("unexpected page payload: %+v", page)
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

	original := webPageFetchFunc
	t.Cleanup(func() { webPageFetchFunc = original })
	webPageFetchFunc = func(ctx context.Context, _ webPageFetcher, _ string) (deepSeekFetchResponse, int, error) {
		<-ctx.Done()
		return deepSeekFetchResponse{}, 0, ctx.Err()
	}

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/v1/tools/fetch",
		strings.NewReader(`{"url":"https://example.org/article"}`)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	gw.handleDeepSeekFetch(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("a committed keepalive keeps its 200 status line, got %d", rec.Code)
	}
	if strings.Contains(strings.ToLower(rec.Body.String()), "[upstream]") {
		t.Fatalf("a caller disconnect must not be labelled upstream: %s", rec.Body.String())
	}
}

// TestFetchEndpointBlockedURLKeepsStatus verifies that a fast rejection still
// reaches the caller as an error envelope instead of a committed 200.
func TestFetchEndpointBlockedURLKeepsStatus(t *testing.T) {
	var fetchErr error = &FetchErrorStub{}
	gw, _, _, _ := newBillingReviewGateway(t, func(w http.ResponseWriter, r *http.Request) {})
	gw.SetPreHeaderKeepaliveDelay(10 * time.Millisecond)

	original := webPageFetchFunc
	t.Cleanup(func() { webPageFetchFunc = original })
	webPageFetchFunc = func(context.Context, webPageFetcher, string) (deepSeekFetchResponse, int, error) {
		return deepSeekFetchResponse{}, 0, fetchErr
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/tools/fetch",
		strings.NewReader(`{"url":"https://example.org/article"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	gw.handleDeepSeekFetch(rec, req)

	if rec.Code == http.StatusOK {
		t.Fatalf("a rejected fetch must not be reported as 200: %s", rec.Body.String())
	}
	var env ErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("expected an OpenAI error envelope, got %q", rec.Body.String())
	}
	if env.Error.Origin == "" {
		t.Fatalf("rejection lost its provenance: %+v", env.Error)
	}
}

// FetchErrorStub is an opaque transport-style failure for the blocked-URL case.
type FetchErrorStub struct{}

func (e *FetchErrorStub) Error() string { return "blocked by test" }
