package openai_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"bohrium-club-auto/internal/store"
)

// TestStreamingResponsesFailsOnAnInlineUpstreamError pins the §2.11 rule for the
// /v1/responses stream bridge: an error object inside a 200 stream is a failed
// turn, never an empty completed answer. The bridge used to drop the frame and
// finish with `response.completed` carrying no output.
func TestStreamingResponsesFailsOnAnInlineUpstreamError(t *testing.T) {
	_, gwSrv, st, _, apiKey, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/chat/completions") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, chatSSE(
			chatChunk(`{"role":"assistant","content":"half an answer"}`, ""),
			`{"error":{"code":"upstream_error","message":"the model backend failed"}}`,
		))
	})

	req, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/responses",
		strings.NewReader(`{"model":"dsflash-high","stream":true,"input":"hi"}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/responses: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	stream := string(raw)

	// The status line belongs to the stream, which had already started; the turn
	// itself must be reported as failed.
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("transport status = %d, want 200 with a failed turn: %s", resp.StatusCode, stream)
	}
	if !strings.Contains(stream, "response.failed") {
		t.Fatalf("no response.failed in %s", stream)
	}
	if strings.Contains(stream, `"status":"completed"`) {
		t.Fatalf("an inline upstream error was reported as a completed turn: %s", stream)
	}
	if !strings.Contains(stream, `"code":"upstream_error"`) || !strings.Contains(stream, `"origin":"upstream"`) {
		t.Fatalf("failure event did not carry the upstream provenance: %s", stream)
	}
	if !strings.Contains(stream, "half an answer") {
		t.Fatalf("text streamed before the error was dropped: %s", stream)
	}

	page, err := st.ListGatewayUsageLogs(store.UsageLogsQueryOptions{RangeDays: 1, Page: 1, PageSize: 10})
	if err != nil || len(page.Items) == 0 {
		t.Fatalf("expected a logged usage row: %v", err)
	}
	row := page.Items[0]
	if row.Status == http.StatusOK || row.ErrorCode != "upstream_error" || row.ErrorOrigin != "upstream" {
		t.Fatalf("row = status %d origin %q code %q, want a recorded upstream failure",
			row.Status, row.ErrorOrigin, row.ErrorCode)
	}
}

// TestStreamingResponsesFailsOnAnInlineErrorBeforeAnyContent covers the same rule
// when the upstream fails before it produces anything.
func TestStreamingResponsesFailsOnAnInlineErrorBeforeAnyContent(t *testing.T) {
	_, gwSrv, st, _, apiKey, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/chat/completions") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, chatSSE(`{"error":{"code":"rate_limit_exceeded","message":"slow down"}}`))
	})

	req, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/responses",
		strings.NewReader(`{"model":"dsflash-high","stream":true,"input":"hi"}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/responses: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(raw), "response.failed") {
		t.Fatalf("no response.failed in %s", string(raw))
	}

	page, err := st.ListGatewayUsageLogs(store.UsageLogsQueryOptions{RangeDays: 1, Page: 1, PageSize: 10})
	if err != nil || len(page.Items) == 0 {
		t.Fatalf("expected a logged usage row: %v", err)
	}
	if row := page.Items[0]; row.Status == http.StatusOK || row.ErrorOrigin != "upstream" {
		t.Fatalf("row = status %d origin %q, want a recorded upstream failure", row.Status, row.ErrorOrigin)
	}
}
