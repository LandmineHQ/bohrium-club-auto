package openai_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"bohrium-club-auto/internal/store"
)

// TestClientDisconnectRecordsTimingSplit is the end-to-end companion to the unit
// tests: it proves the split reaches SQLite through the real failure path, so the
// console can separate an upstream stall from a caller that hung up. Without it the
// three marks could be computed and then dropped by the recorder.
//
// The caller is cancelled only after the upstream stub has received the request, so
// the attribution under test is never racy: a fixed client timeout would sometimes
// fire before the gateway even called upstream, and the row would correctly report a
// gateway-side cause instead.
//
// The delay-cause value is asserted as a literal because this is the external test
// package; it is the persisted vocabulary the dashboard reads.
func TestClientDisconnectRecordsTimingSplit(t *testing.T) {
	upstreamReached := make(chan struct{}, 1)
	_, gwSrv, st, _, apiKey, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		// Accept the request, then never answer: the incident shape, where the
		// upstream is still prefilling when the caller gives up.
		select {
		case upstreamReached <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-time.After(asyncSettleBudget):
		}
	})

	cancelCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(cancelCtx, http.MethodPost, gwSrv.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"dsflash-high","stream":false,"messages":[{"role":"user","content":"timing split"}]}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")

	done := make(chan struct{})
	go func() {
		defer close(done)
		// A dedicated client keeps this test independent of any connection a
		// previous run left half-open in the shared default pool, and no keep-alive
		// means the cancelled request cannot be silently retried.
		client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		if resp, err := client.Do(req); err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()

	select {
	case <-upstreamReached:
	case <-time.After(asyncSettleBudget):
		t.Fatal("the gateway never called the upstream stub")
	}
	cancel()
	<-done

	// Match the row written for THIS request. The caller cancels before any byte
	// arrives, so it cannot read X-Request-Id off the response; the row is instead
	// identified by the split only a request that reached the handler carries.
	var row *store.GatewayUsageRecord
	deadline := time.Now().Add(asyncSettleBudget)
	for time.Now().Before(deadline) {
		page, err := st.ListGatewayUsageLogs(store.UsageLogsQueryOptions{RangeDays: 1, Page: 1, PageSize: 50})
		if err == nil {
			for i := range page.Items {
				cand := &page.Items[i]
				if cand.Status != 499 || cand.DelayCause == "" {
					continue
				}
				if row == nil || cand.DurationMs < row.DurationMs {
					row = cand
				}
			}
		}
		if row != nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if row == nil {
		t.Fatal("client disconnect was not recorded with a timing split")
	}
	if row.Status != 499 {
		t.Fatalf("status = %d, want 499: the caller disconnected", row.Status)
	}
	if row.UpstreamWaitMs != 0 {
		t.Fatalf("upstream wait = %d, want 0: the upstream never answered", row.UpstreamWaitMs)
	}
	if row.RouterMs <= 0 {
		t.Fatalf("router time = %d, want > 0: the gateway did decode and route", row.RouterMs)
	}
	if row.DelayCause != "upstream_slow" {
		t.Fatalf("delay cause = %q, want %q", row.DelayCause, "upstream_slow")
	}
}
