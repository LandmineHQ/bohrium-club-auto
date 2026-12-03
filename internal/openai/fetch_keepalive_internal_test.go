package openai

import (
	"context"
	"encoding/json"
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
	stubPageFetch(t, slowPageFetch(120*time.Millisecond))

	rec := httptest.NewRecorder()
	start := time.Now()
	gw.handleDeepSeekFetch(rec, fetchRequest(t, context.Background()))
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
	var page deepSeekFetchResponse
	if err := json.Unmarshal([]byte(strings.TrimLeft(raw, " ")), &page); err != nil {
		t.Fatalf("committed body is not one JSON document: %v in %q", err, truncateText(raw, 120))
	}
	if page.Title != "Slow page" || page.Content != "# Body" {
		t.Fatalf("unexpected page payload: %+v", page)
	}
}

// TestFetchEndpointCommittedErrorKeepsProvenance pins what a caller receives when
// the rejection arrives only after the status line was already sent.
func TestFetchEndpointCommittedErrorKeepsProvenance(t *testing.T) {
	gw, _, _, _ := newBillingReviewGateway(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("fetch must not reach the account upstream: %s", r.URL.Path)
	})
	gw.SetPreHeaderKeepaliveDelay(10 * time.Millisecond)
	stubPageFetch(t, func(context.Context, webPageFetcher, string) (deepSeekFetchResponse, int, error) {
		time.Sleep(80 * time.Millisecond)
		return deepSeekFetchResponse{}, http.StatusTooManyRequests, &webFetchHTTPError{
			Status: http.StatusTooManyRequests, Header: http.Header{}, Body: []byte(`{"error":"slow down"}`),
		}
	})

	rec := httptest.NewRecorder()
	gw.handleDeepSeekFetch(rec, fetchRequest(t, context.Background()))

	if rec.Code != http.StatusOK {
		t.Fatalf("a committed response keeps 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if !rec.Flushed {
		t.Fatal("keepalive never committed, so this case did not exercise the committed path")
	}
	body := strings.TrimLeft(rec.Body.String(), " ")
	var env ErrorEnvelope
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		t.Fatalf("committed body is not an error envelope: %v in %q", err, body)
	}
	// The request ID comes from requestScopeMiddleware, which this handler-level
	// test bypasses; the end-to-end test covers it.
	if env.Error.Origin != OriginUpstream || env.Error.Stage == "" || env.Error.Code == nil {
		t.Fatalf("committed rejection lost its provenance: %+v", env.Error)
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

	ctx, cancel := context.WithCancel(context.Background())
	rec := httptest.NewRecorder()
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	gw.handleDeepSeekFetch(rec, fetchRequest(t, ctx))

	if !rec.Flushed {
		t.Fatal("keepalive never committed, so this case did not exercise the silent path")
	}
	if body := strings.TrimSpace(rec.Body.String()); body != "" {
		t.Fatalf("a disconnected caller must receive no body: %q", body)
	}
	if strings.Contains(strings.ToLower(rec.Body.String()), "upstream") {
		t.Fatalf("a caller disconnect must not be labelled upstream: %s", rec.Body.String())
	}
}

// TestFetchEndpointBlockedURLKeepsStatus verifies that a fast rejection still
// reaches the caller as an error envelope with its own classification instead of
// a committed 200.
func TestFetchEndpointBlockedURLKeepsStatus(t *testing.T) {
	gw, _, _, _ := newBillingReviewGateway(t, func(w http.ResponseWriter, r *http.Request) {})
	gw.SetPreHeaderKeepaliveDelay(10 * time.Millisecond)
	stubPageFetch(t, func(context.Context, webPageFetcher, string) (deepSeekFetchResponse, int, error) {
		return deepSeekFetchResponse{}, 0, &webfetch.FetchError{Kind: webfetch.ErrorBlockedURL}
	})

	rec := httptest.NewRecorder()
	gw.handleDeepSeekFetch(rec, fetchRequest(t, context.Background()))

	if rec.Code == http.StatusOK {
		t.Fatalf("a rejected fetch must not be reported as 200: %s", rec.Body.String())
	}
	var env ErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("expected an OpenAI error envelope, got %q", rec.Body.String())
	}
	if code, _ := env.Error.Code.(string); code != "search_invalid_request" {
		t.Fatalf("blocked URL was classified as %v: %+v", env.Error.Code, env.Error)
	}
	if env.Error.Origin != OriginClient && env.Error.Origin != OriginGateway {
		t.Fatalf("blocked URL came from the wrong layer: %+v", env.Error)
	}
}
