package openai_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"bohrium-club-auto/internal/openai"
	"bohrium-club-auto/internal/store"
)

// TestVisionRejectedLocallyIsLabelledClubAuto covers the reported scenario: a
// text-only model receiving an image is stopped by the gateway, and both the
// response and the usage row say so.
func TestVisionRejectedLocallyIsLabelledClubAuto(t *testing.T) {
	_, gwSrv, st, _, apiKey, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-never","object":"chat.completion","choices":[]}`)
	})

	body := `{"model":"dspro-high","messages":[{"role":"user","content":[{"type":"text","text":"describe"},{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}}]}]}`
	req, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", resp.StatusCode, raw)
	}
	var env openai.ErrorEnvelope
	_ = json.Unmarshal(raw, &env)
	if env.Error.Origin != openai.OriginGateway || env.Error.Stage != openai.StageValidate {
		t.Fatalf("origin/stage = %q/%q, want club-auto/validate: %s", env.Error.Origin, env.Error.Stage, raw)
	}
	if env.Error.Code != "unsupported_input_modality" {
		t.Fatalf("code = %v, want unsupported_input_modality", env.Error.Code)
	}
	if env.Error.Param != "messages[0].content[1]" {
		t.Fatalf("param = %v, want messages[0].content[1]", env.Error.Param)
	}
	if !strings.HasPrefix(env.Error.Message, "[club-auto] ") {
		t.Fatalf("message %q must carry the club-auto tag", env.Error.Message)
	}
	requestID := resp.Header.Get("X-Request-Id")
	if requestID == "" || env.Error.RequestID != requestID {
		t.Fatalf("response request id %q must match error.request_id %q", requestID, env.Error.RequestID)
	}
	if got := resp.Header.Get("X-Bohrium-Error-Origin"); got != openai.OriginGateway {
		t.Fatalf("X-Bohrium-Error-Origin = %q, want club-auto", got)
	}

	page, err := st.ListGatewayUsageLogs(store.UsageLogsQueryOptions{RangeDays: 1, Page: 1, PageSize: 10})
	if err != nil || len(page.Items) == 0 {
		t.Fatalf("expected a logged usage row: %v", err)
	}
	row := page.Items[0]
	if row.ID != requestID {
		t.Fatalf("row id %q must equal X-Request-Id %q", row.ID, requestID)
	}
	if row.ErrorOrigin != openai.OriginGateway || row.ErrorStage != openai.StageValidate || row.ErrorCode != "unsupported_input_modality" {
		t.Fatalf("row provenance = %q/%q/%q", row.ErrorOrigin, row.ErrorStage, row.ErrorCode)
	}
	if row.UpstreamStatus != 0 {
		t.Fatalf("locally rejected request must not report an upstream status, got %d", row.UpstreamStatus)
	}

	// The captured evidence must exist and must not contain the image payload.
	ev, ok := st.GetErrorEvent(requestID)
	if !ok {
		t.Fatalf("expected a retained error capture for %s", requestID)
	}
	if !strings.Contains(ev.RequestJSON, "[image:") {
		t.Fatalf("capture should summarize the image: %s", ev.RequestJSON)
	}
	if strings.Contains(ev.RequestJSON, "iVBORw0KGgo") {
		t.Fatalf("capture leaked base64 image data: %s", ev.RequestJSON)
	}
}

// TestUpstreamRejectionIsLabelledUpstream checks that a backend 400 is tagged
// as upstream while keeping the raw reason in the internal log.
func TestUpstreamRejectionIsLabelledUpstream(t *testing.T) {
	_, gwSrv, st, _, apiKey, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"type":"invalid_request_error","message":"image input is not supported for this model"}}`)
	})

	body := `{"model":"dspro-high","messages":[{"role":"user","content":"hi"}]}`
	req, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)

	var env openai.ErrorEnvelope
	_ = json.Unmarshal(raw, &env)
	if env.Error.Origin != openai.OriginUpstream || env.Error.Stage != openai.StageUpstreamResponse {
		t.Fatalf("origin/stage = %q/%q, want upstream/upstream_response: %s", env.Error.Origin, env.Error.Stage, raw)
	}
	if env.Error.UpstreamStatus != http.StatusBadRequest {
		t.Fatalf("upstream_status = %d, want 400", env.Error.UpstreamStatus)
	}
	if !strings.HasPrefix(env.Error.Message, "[upstream] ") {
		t.Fatalf("message %q must carry the upstream tag", env.Error.Message)
	}
	// Client-visible text must stay sanitized even though it is now labelled.
	for _, forbidden := range []string{"bohrium", "scix", "sigma", "http://", "https://"} {
		if strings.Contains(strings.ToLower(string(raw)), forbidden) {
			t.Fatalf("response leaked %q: %s", forbidden, raw)
		}
	}

	var row store.GatewayUsageRecord
	for deadline := time.Now().Add(asyncSettleBudget); time.Now().Before(deadline); {
		page, _ := st.ListGatewayUsageLogs(store.UsageLogsQueryOptions{RangeDays: 1, Page: 1, PageSize: 10})
		if len(page.Items) > 0 {
			row = page.Items[0]
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if row.ErrorOrigin != openai.OriginUpstream || row.ErrorCode != "upstream_invalid_request" || row.UpstreamStatus != http.StatusBadRequest {
		t.Fatalf("row provenance = %q/%q upstream=%d", row.ErrorOrigin, row.ErrorCode, row.UpstreamStatus)
	}
	if !strings.Contains(row.Error, "image input is not supported") {
		t.Fatalf("internal row must keep the raw upstream reason, got %q", row.Error)
	}
}

// TestNativeTerminalFailureRecordsOneRow guards against the duplicate row a
// per-attempt write plus the terminal write used to produce.
func TestNativeTerminalFailureRecordsOneRow(t *testing.T) {
	_, gwSrv, st, _, apiKey, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":{"message":"backend exploded"}}`)
	})

	req, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/images/generations", strings.NewReader(`{"prompt":"draw a cat"}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	_, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
	requestID := resp.Header.Get("X-Request-Id")

	var rows []store.GatewayUsageRecord
	for deadline := time.Now().Add(asyncSettleBudget); time.Now().Before(deadline); {
		rows = rows[:0]
		for _, rec := range st.RecentGatewayUsage(50) {
			if rec.Endpoint == "/v1/images/generations" {
				rows = append(rows, rec)
			}
		}
		if len(rows) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(rows) != 1 {
		t.Fatalf("expected exactly one row for a single-attempt failure, got %d: %+v", len(rows), rows)
	}
	if rows[0].ID != requestID {
		t.Fatalf("row id %q must equal X-Request-Id %q", rows[0].ID, requestID)
	}
	if rows[0].AttemptIndex != 1 || rows[0].ErrorOrigin != openai.OriginUpstream {
		t.Fatalf("unexpected row provenance: %+v", rows[0])
	}
}

// TestUnknownEndpointCarriesProvenance keeps chi's bare 404/405 from bypassing
// the error layer.
func TestUnknownEndpointCarriesProvenance(t *testing.T) {
	_, gwSrv, st, _, apiKey, _ := setupTestGatewayEnv(t, true, nil)

	req, _ := http.NewRequest(http.MethodGet, gwSrv.URL+"/v1/does-not-exist", nil)
	req.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", resp.StatusCode, raw)
	}
	var env openai.ErrorEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("expected an OpenAI envelope, got %q", raw)
	}
	if env.Error.Origin != openai.OriginClient || env.Error.Code != "unsupported_endpoint" {
		t.Fatalf("origin/code = %q/%v", env.Error.Origin, env.Error.Code)
	}
	if resp.Header.Get("X-Request-Id") == "" || env.Error.RequestID == "" {
		t.Fatal("unknown endpoints must still carry a request ID")
	}

	var found bool
	for i := 0; i < 20 && !found; i++ {
		for _, rec := range st.RecentGatewayUsage(20) {
			if rec.ErrorCode == "unsupported_endpoint" {
				found = true
				if !rec.Uncounted {
					t.Fatal("unknown-endpoint rows must not consume key quota")
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !found {
		t.Fatal("unknown endpoint was not recorded")
	}
}

// TestFailedResponseEventIsRecordedAsFailure covers an upstream failure reported
// inside a 200 SSE stream: the caller sees the sanitized event and the log row
// must not claim success.
func TestFailedResponseEventIsRecordedAsFailure(t *testing.T) {
	_, gwSrv, st, _, apiKey, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: response.created\n"+
			`data: {"type":"response.created","response":{"id":"resp_x","object":"response","status":"in_progress","output":[]}}`+"\n\n")
		_, _ = io.WriteString(w, "event: response.failed\n"+
			`data: {"type":"response.failed","response":{"id":"resp_x","object":"response","status":"failed","error":{"code":"server_error","message":"backend exploded"}}}`+"\n\n")
	})

	req, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/responses", strings.NewReader(`{"model":"vision","stream":true,"input":"hi"}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	_, _ = io.ReadAll(resp.Body)

	var row store.GatewayUsageRecord
	for deadline := time.Now().Add(asyncSettleBudget); time.Now().Before(deadline); {
		found := false
		for _, rec := range st.RecentGatewayUsage(20) {
			if rec.Endpoint == "/v1/responses" {
				row, found = rec, true
				break
			}
		}
		if found {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if row.ID == "" {
		t.Fatal("failed response event produced no usage row")
	}
	if row.Status != http.StatusBadGateway || row.ErrorCode != "upstream_error" || row.ErrorOrigin != openai.OriginUpstream {
		t.Fatalf("unexpected row for in-band failure: status=%d origin=%q code=%q", row.Status, row.ErrorOrigin, row.ErrorCode)
	}
}

// produces a visible row without consuming the key's own usage totals.
// TestIngressRejectionIsLoggedButUncounted verifies that a rejected API key now
// produces a visible row without consuming the key's own usage totals.
func TestIngressRejectionIsLoggedButUncounted(t *testing.T) {
	_, gwSrv, st, _, _, _ := setupTestGatewayEnv(t, false, nil)

	req, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"dspro-high","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-brm-wrong-key")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401: %s", resp.StatusCode, raw)
	}
	var env openai.ErrorEnvelope
	_ = json.Unmarshal(raw, &env)
	if env.Error.Origin != openai.OriginClient || env.Error.Code != "invalid_api_key" {
		t.Fatalf("origin/code = %q/%v", env.Error.Origin, env.Error.Code)
	}

	page, err := st.ListGatewayUsageLogs(store.UsageLogsQueryOptions{RangeDays: 1, Page: 1, PageSize: 10})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("expected exactly one ingress row, got %d (%v)", len(page.Items), err)
	}
	row := page.Items[0]
	if row.ErrorOrigin != openai.OriginClient || row.ErrorStage != openai.StageIngress {
		t.Fatalf("row provenance = %q/%q", row.ErrorOrigin, row.ErrorStage)
	}
	if !row.Uncounted {
		t.Fatal("ingress rejection must be marked uncounted so it cannot consume key quota")
	}
	totals, err := st.GatewayKeyUsageSummary(time.Now().UTC(), "Asia/Shanghai")
	if err != nil {
		t.Fatalf("usage summary: %v", err)
	}
	for _, item := range totals {
		if item.RequestCount != 0 {
			t.Fatalf("ingress rejection inflated key totals: %+v", item)
		}
	}
}
