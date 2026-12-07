package openai_test

import (
	"fmt"
	"net"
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
// The caller is aborted only after the upstream stub has received the request, so
// the attribution under test is never racy: a fixed client timeout would sometimes
// fire before the gateway even called upstream, and the row would correctly report a
// gateway-side cause instead.
//
// The abort is a TCP RST (SetLinger(0) then Close) rather than cancelling an
// http.Client request context. Cancelling a transport context only closes the
// client's local socket; on loopback the resulting FIN can sit behind data the
// server's kernel has already buffered, so the server may keep writing successfully
// for longer than the keepalive interval and never observe the hang-up. A RST makes
// the next server-side read or write fail deterministically, which is the condition
// this test is meant to pin down: "the caller is gone, and the gateway must record
// why it stopped waiting".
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

	conn, err := net.Dial("tcp", strings.TrimPrefix(gwSrv.URL, "http://"))
	if err != nil {
		t.Fatalf("dial gateway: %v", err)
	}
	body := `{"model":"dsflash-high","stream":false,"messages":[{"role":"user","content":"timing split"}]}`
	reqText := fmt.Sprintf("POST /v1/chat/completions HTTP/1.1\r\n"+
		"Host: %s\r\n"+
		"Authorization: Bearer %s\r\n"+
		"Content-Type: application/json\r\n"+
		"Content-Length: %d\r\n"+
		"Connection: close\r\n\r\n%s",
		strings.TrimPrefix(gwSrv.URL, "http://"), apiKey, len(body), body)
	if _, err := conn.Write([]byte(reqText)); err != nil {
		_ = conn.Close()
		t.Fatalf("write request: %v", err)
	}

	select {
	case <-upstreamReached:
	case <-time.After(asyncSettleBudget):
		_ = conn.Close()
		t.Fatal("the gateway never called the upstream stub")
	}

	// Abort with a RST so the gateway's next read or write observes the hang-up
	// instead of a FIN that the kernel can hide behind buffered writes.
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetLinger(0)
	}
	_ = conn.Close()

	// Match the row written for THIS request. The caller aborts before any byte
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
