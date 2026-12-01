package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/chromehttp"
	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/store"
)

func newBillingReviewGateway(t *testing.T, upstream http.HandlerFunc) (*Gateway, string, <-chan RequestLogEntry, <-chan map[string]any) {
	t.Helper()
	return newBillingReviewGatewayWithFinish(t, upstream, nil)
}

func newBillingReviewGatewayWithFinish(t *testing.T, upstream, onFinish http.HandlerFunc) (*Gateway, string, <-chan RequestLogEntry, <-chan map[string]any) {
	t.Helper()
	return newBillingReviewGatewayWithHooks(t, upstream, onFinish, nil)
}

// newBillingReviewGatewayWithHooks also counts billing admissions when preflights
// is not nil, which lets a test assert the per-turn admission cadence.
func newBillingReviewGatewayWithHooks(t *testing.T, upstream, onFinish http.HandlerFunc, preflights *atomic.Int32) (*Gateway, string, <-chan RequestLogEntry, <-chan map[string]any) {
	t.Helper()
	t.Setenv("BOHRIUM_DATA_DIR", t.TempDir())
	t.Setenv("BOHRIUM_GATEWAY_SESSION_TITLE", "false")
	t.Setenv("BOHRIUM_GATEWAY_SESSION_MIRROR", "false")
	t.Setenv("BOHRIUM_GATEWAY_OTLP_TRACES", "false")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(cfg.Get().DataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	acc, _, err := st.UpsertAccountFromAuth(store.AuthState{
		Token: "review-token", UserID: 919191, ExpiresAt: time.Now().Add(time.Hour),
	}, "review")
	if err != nil {
		t.Fatal(err)
	}
	finishes := make(chan map[string]any, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"chat-model","api":"chat_completions"},{"id":"responses-model"},{"id":"title","max_output_tokens":256}],"session_purposes":{"session-title":{"model":"title"}}}`)
		case "/billing/preflight":
			if preflights != nil {
				preflights.Add(1)
			}
			_, _ = io.WriteString(w, `{"allowed":true}`)
		case "/bohrapi/v1/sigma-search/api/v1/scix/llm/billing/sessions":
			_, _ = io.WriteString(w, `{"rounds":[]}`)
		case "/bohrapi/v1/sigma-search/api/v1/scix/llm/rounds/finish":
			if onFinish != nil {
				onFinish(w, r)
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			finishes <- body
			_, _ = io.WriteString(w, `{"accepted":true}`)
		default:
			upstream(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	httpClient, err := chromehttp.New(chromehttp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	mgr := bohrium.NewManager(httpClient, cfg, st)
	mgr.SetEndpoints(bohrium.Endpoints{WWWBase: srv.URL, AgentBase: srv.URL, SigmaLLMBase: srv.URL})
	gw := NewGateway(cfg, mgr)
	t.Cleanup(gw.Close)
	recorded := make(chan RequestLogEntry, 10)
	gw.respDir.onRecorded = func(entry RequestLogEntry) {
		gw.photon.Track(entry)
		recorded <- entry
	}
	return gw, acc.ID, recorded, finishes
}

func reviewRequest(t *testing.T, gw *Gateway, accountID, endpoint string, body map[string]any) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(string(raw)))
	req.Header.Set("x-session-id", "review-session")
	ctx := WithExplicitAccountID(req.Context(), accountID)
	req = req.WithContext(WithCallerKeyIdentity(ctx, "review-key", "Review"))
	w := httptest.NewRecorder()
	if endpoint == "/v1/responses" {
		gw.handleCreateResponse(w, req)
	} else {
		gw.handleChatCompletions(w, req)
	}
	if w.Code != http.StatusOK {
		t.Fatalf("%s returned %d: %s", endpoint, w.Code, w.Body.String())
	}
}

func nextReviewEntry(t *testing.T, entries <-chan RequestLogEntry) RequestLogEntry {
	t.Helper()
	select {
	case entry := <-entries:
		return entry
	case <-time.After(asyncSettleBudget):
		t.Fatal("request was not recorded")
		return RequestLogEntry{}
	}
}

func TestBillingToolLoopAcrossProtocols(t *testing.T) {
	for _, endpoint := range []string{"/v1/chat/completions", "/v1/responses"} {
		for _, model := range []string{"chat-model", "responses-model"} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/stream=%v", endpoint, model, stream), func(t *testing.T) {
					var calls atomic.Int32
					gw, accountID, entries, finishes := newBillingReviewGateway(t, func(w http.ResponseWriter, r *http.Request) {
						first := calls.Add(1) == 1
						w.Header().Set("Content-Type", "text/event-stream")
						if r.URL.Path == "/chat/completions" {
							if first {
								_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Planning\",\"tool_calls\":[{\"index\":0,\"id\":\"call_review\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
							} else {
								_, _ = io.WriteString(w, "data: {\"id\":\"c2\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
							}
							return
						}
						if first {
							_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"Planning\"}\n\ndata: {\"type\":\"response.output_item.added\",\"output_index\":1,\"item\":{\"id\":\"fc_review\",\"type\":\"function_call\",\"call_id\":\"call_review\",\"name\":\"lookup\",\"arguments\":\"\"}}\n\ndata: {\"type\":\"response.function_call_arguments.delta\",\"output_index\":1,\"delta\":\"{}\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_review_1\",\"object\":\"response\",\"status\":\"completed\",\"output\":[{\"id\":\"fc_review\",\"type\":\"function_call\",\"call_id\":\"call_review\",\"name\":\"lookup\",\"arguments\":\"{}\"}]}}\n\n")
						} else {
							_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"Done\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_review_2\",\"object\":\"response\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Done\"}]}]}}\n\n")
						}
					})
					body := map[string]any{"model": model, "stream": stream}
					if endpoint == "/v1/responses" {
						body["input"] = "Find a record"
					} else {
						body["messages"] = []map[string]any{{"role": "user", "content": "Find a record"}}
					}
					reviewRequest(t, gw, accountID, endpoint, body)
					first := nextReviewEntry(t, entries)
					if first.InputText != "Find a record" || first.OutputText != "Planning" || len(first.ToolCalls) != 1 || first.ToolCalls[0].ID != "call_review" {
						t.Fatalf("first-turn telemetry: %+v", first)
					}
					// The mirror renders the call in the desktop vocabulary, so an
					// unknown tool becomes a command line that still names it.
					if first.ToolCalls[0].Name != desktopToolFallback || !strings.Contains(first.ToolCalls[0].Arguments, `"tool":"lookup"`) {
						t.Fatalf("first-turn tool call: %+v", first.ToolCalls[0])
					}
					select {
					case finish := <-finishes:
						t.Fatalf("tool round closed before continuation: %v", finish)
					default:
					}
					if endpoint == "/v1/responses" {
						body["input"] = []map[string]any{
							{"role": "user", "content": "Find a record"},
							{"type": "function_call", "call_id": "call_review", "name": "lookup", "arguments": "{}"},
							{"type": "function_call_output", "call_id": "call_review", "output": "found"},
						}
					} else {
						body["messages"] = []map[string]any{
							{"role": "user", "content": "Find a record"},
							{"role": "assistant", "tool_calls": []map[string]any{{"id": "call_review", "type": "function", "function": map[string]any{"name": "lookup", "arguments": "{}"}}}},
							{"role": "tool", "tool_call_id": "call_review", "content": "found"},
						}
					}
					reviewRequest(t, gw, accountID, endpoint, body)
					second := nextReviewEntry(t, entries)
					if second.RunID != first.RunID || second.SessionID != first.SessionID || second.OutputText != "Done" || len(second.ToolResults) != 1 {
						t.Fatalf("continuation did not reuse round or telemetry: first=%+v second=%+v", first, second)
					}
					select {
					case finish := <-finishes:
						if finish["rootRunId"] != first.RunID || finish["status"] != "completed" {
							t.Fatalf("finish = %v", finish)
						}
					case <-time.After(asyncSettleBudget):
						t.Fatal("completed tool round was never closed")
					}
				})
			}
		}
	}
}

// recordSyntheticFailure mirrors a background review settling a request that has
// no live scope, exercising the same funnel production failures use.
func recordSyntheticFailure(gw *Gateway, ctx context.Context, endpoint, upstreamAPI, model, accID, accLabel, routeMode string, stream bool, status int, start time.Time, errMsg string, tel reqTelemetry) {
	keyID, keyName := apiKeyIdentityFromCtx(ctx)
	sc := &requestScope{
		gw: gw, id: RandomID("req_"), endpoint: endpoint, start: start,
		stream: stream, model: model, upstreamAPI: upstreamAPI,
		accountID: accID, accountLbl: accLabel, routingMode: routeMode,
		keyID: keyID, keyName: keyName, tel: tel, counted: true,
	}
	var e *GatewayError
	switch {
	case status == statusClientClosedRequest:
		e = newGatewayError("client_disconnected").WithDetail(errMsg)
	case status >= 500:
		e = newGatewayError("upstream_error").WithDetail(errMsg)
	default:
		e = newGatewayError("upstream_error").WithStatus(status).WithDetail(errMsg)
	}
	detail := e.publicDetail()
	detail.RequestID = sc.id
	gw.recordFailureScope(ctx, sc, e, detail)
}

func TestGatewayFailureRetainsSettlementContext(t *testing.T) {
	for _, status := range []int{statusClientClosedRequest, http.StatusBadGateway} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			gw, accountID, entries, finishes := newBillingReviewGateway(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusBadGateway)
			})
			tel := reqTelemetry{RunID: bohrium.NewCanonicalUUID(), SessionID: bohrium.NewCanonicalUUID(), CallID: bohrium.NewCanonicalUUID()}
			ctx := WithCallerKeyIdentity(context.Background(), "review-key", "Review")
			start := time.Now().Add(-time.Second)
			recordSyntheticFailure(gw, ctx, "/v1/chat/completions", "chat_completions", "chat-model", accountID, "Review", "direct", true, status, start, "interrupted", tel)
			entry := nextReviewEntry(t, entries)
			if entry.SessionID != tel.SessionID || entry.CallID != tel.CallID || entry.PhotonState != store.PhotonStatePending || !entry.CreatedAt.Equal(start) {
				t.Fatalf("failure lost billing context: %+v", entry)
			}
			select {
			case finish := <-finishes:
				want := "failed"
				if status == statusClientClosedRequest {
					want = "cancelled"
				}
				// Upstream accepts failedCallId only for status "failed"; a cancelled
				// round carrying one is rejected as an invalid billing finish.
				wantFailedCall := any(tel.CallID)
				if want == "cancelled" {
					wantFailedCall = nil
				}
				if finish["status"] != want || finish["failedCallId"] != wantFailedCall {
					t.Fatalf("finish = %v, want status %s failedCallId %v", finish, want, wantFailedCall)
				}
			case <-time.After(asyncSettleBudget):
				t.Fatal("failed request never finished its round")
			}
		})
	}
}

func TestPhotonTrackerOrdersTitleBeforeContinuationFinish(t *testing.T) {
	titleStarted := make(chan struct{})
	releaseTitle := make(chan struct{})
	defer func() {
		select {
		case <-releaseTitle:
		default:
			close(releaseTitle)
		}
	}()
	gw, accountID, _, finishes := newBillingReviewGateway(t, func(w http.ResponseWriter, r *http.Request) {
		close(titleStarted)
		select {
		case <-releaseTitle:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"Review title\"}\n\n")
	})
	if _, err := gw.cfg.Update(func(cfg *config.Config) error {
		enabled := true
		cfg.Gateway.SessionTitle = &enabled
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	runID, sessionID := bohrium.NewCanonicalUUID(), bohrium.NewCanonicalUUID()
	gw.respDir.RecordRequest(RequestLogEntry{
		ID: "title-first", APIKeyID: "review-key", AccountID: accountID, Status: http.StatusOK,
		RunID: runID, SessionID: sessionID, FirstTurn: true, TitlePrompt: "Find a record",
		ToolCalls: []ToolCallRecord{{ID: "call_review", Name: "lookup", Arguments: "{}"}},
	})
	select {
	case <-titleStarted:
	case <-time.After(asyncSettleBudget):
		t.Fatal("title call never started")
	}
	gw.respDir.RecordRequest(RequestLogEntry{
		ID: "title-last", APIKeyID: "review-key", AccountID: accountID, Status: http.StatusOK,
		RunID: runID, SessionID: sessionID, ToolResults: []ToolResult{{CallID: "call_review", Content: "found"}},
	})
	select {
	case finish := <-finishes:
		t.Fatalf("round closed before the title finished: %v", finish)
	case <-time.After(100 * time.Millisecond):
	}
	close(releaseTitle)
	select {
	case finish := <-finishes:
		if finish["rootRunId"] != runID || finish["status"] != "completed" {
			t.Fatalf("finish = %v", finish)
		}
	case <-time.After(asyncSettleBudget):
		t.Fatal("continuation never closed its round after the title finished")
	}
}

func TestInterleavedRequestKeepsPendingToolRound(t *testing.T) {
	var calls atomic.Int32
	gw, accountID, entries, finishes := newBillingReviewGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		switch calls.Add(1) {
		case 1:
			_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"Planning\"}\n\ndata: {\"type\":\"response.output_item.added\",\"output_index\":1,\"item\":{\"id\":\"fc_keep\",\"type\":\"function_call\",\"call_id\":\"call_keep\",\"name\":\"lookup\",\"arguments\":\"\"}}\n\ndata: {\"type\":\"response.function_call_arguments.delta\",\"output_index\":1,\"delta\":\"{}\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_keep_1\",\"object\":\"response\",\"status\":\"completed\",\"output\":[{\"id\":\"fc_keep\",\"type\":\"function_call\",\"call_id\":\"call_keep\",\"name\":\"lookup\",\"arguments\":\"{}\"}]}}\n\n")
		case 2:
			// An auxiliary request (the reviewer) that is not a tool continuation.
			_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"{\\\"risk\\\":\\\"low\\\",\\\"decision\\\":\\\"allow\\\"}\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_aux\",\"object\":\"response\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"allow\"}]}]}}\n\n")
		default:
			_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"Done\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_keep_2\",\"object\":\"response\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Done\"}]}]}}\n\n")
		}
	})

	reviewRequest(t, gw, accountID, "/v1/responses", map[string]any{"model": "responses-model", "input": "Find a record"})
	first := nextReviewEntry(t, entries)
	if len(first.ToolCalls) != 1 {
		t.Fatalf("first turn did not issue a tool call: %+v", first)
	}

	reviewRequest(t, gw, accountID, "/v1/responses", map[string]any{"model": "responses-model", "input": "Review the pending call"})
	auxiliary := nextReviewEntry(t, entries)
	if auxiliary.RunID == first.RunID {
		t.Fatalf("auxiliary request reused the pending round: %+v", auxiliary)
	}
	sessionKey := store.ScopedSciXSessionID("review-key", accountID, first.SessionID)
	if openRun, _ := gw.mgr.Store().PeekOpenRun(sessionKey); openRun != first.RunID {
		t.Fatalf("pending round marker = %q, want %q", openRun, first.RunID)
	}

	reviewRequest(t, gw, accountID, "/v1/responses", map[string]any{
		"model": "responses-model",
		"input": []map[string]any{
			{"role": "user", "content": "Find a record"},
			{"type": "function_call", "call_id": "call_keep", "name": "lookup", "arguments": "{}"},
			{"type": "function_call_output", "call_id": "call_keep", "output": "found"},
		},
	})
	continuation := nextReviewEntry(t, entries)
	if continuation.RunID != first.RunID || continuation.SessionID != first.SessionID {
		t.Fatalf("continuation lost its round: first=%+v continuation=%+v", first, continuation)
	}

	deadline := time.After(asyncSettleBudget)
	for {
		select {
		case finish := <-finishes:
			if finish["rootRunId"] == first.RunID {
				if finish["status"] != "completed" {
					t.Fatalf("pending round was settled as %v: %v", finish["status"], finish)
				}
				return
			}
		case <-deadline:
			t.Fatal("continuation round was never settled")
		}
	}
}

func TestPhotonTrackerResumePreservesKnownCost(t *testing.T) {
	gw, accountID, _, _ := newBillingReviewGateway(t, func(w http.ResponseWriter, r *http.Request) {})
	if err := gw.mgr.Store().RecordGatewayUsage(store.GatewayUsageRecord{
		ID: "resume-priced", APIKeyID: "review-key", AccountID: accountID, RunID: "review-run",
		PhotonState: store.PhotonStatePriced, PhotonCost: 0.25,
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 501; i++ {
		if err := gw.mgr.Store().RecordGatewayUsage(store.GatewayUsageRecord{
			ID: fmt.Sprintf("resume-pending-%d", i), APIKeyID: "review-key", AccountID: accountID,
			RunID: bohrium.NewCanonicalUUID(), PhotonState: store.PhotonStatePending,
		}); err != nil {
			t.Fatal(err)
		}
	}
	tracker := newPhotonTracker(gw.mgr, gw.cfg)
	defer tracker.Stop()
	tracker.ResumePending()
	tracker.mu.Lock()
	item := tracker.pending["resume-priced"]
	known := item != nil && item.LastCost == 0.25 && item.LastState == store.PhotonStatePriced
	recovered := len(tracker.pending)
	tracker.mu.Unlock()
	if !known {
		t.Fatal("resume lost persisted cost or state")
	}
	if recovered != 502 {
		t.Fatalf("resumed %d unresolved requests, want 502", recovered)
	}
}

func TestPhotonTrackerPreservesZeroPricingAtDeadline(t *testing.T) {
	gw, accountID, _, _ := newBillingReviewGateway(t, func(w http.ResponseWriter, r *http.Request) {})
	if err := gw.mgr.Store().RecordGatewayUsage(store.GatewayUsageRecord{
		ID: "review-priced", APIKeyID: "review-key", AccountID: accountID, RunID: "review-run", PhotonState: store.PhotonStatePriced,
	}); err != nil {
		t.Fatal(err)
	}
	tracker := newPhotonTracker(gw.mgr, gw.cfg)
	defer tracker.Stop()
	item := &photonPending{RequestID: "review-priced", APIKeyID: "review-key", RunID: "review-run", LastState: store.PhotonStatePriced, Deadline: time.Now().Add(-time.Second)}
	tracker.scheduleRetry([]*photonPending{item}, time.Now())
	page, err := gw.mgr.Store().ListGatewayUsageLogs(store.UsageLogsQueryOptions{Page: 1, PageSize: 10})
	if err != nil || len(page.Items) != 1 || page.Items[0].PhotonState != store.PhotonStatePriced {
		t.Fatalf("zero-priced row degraded at deadline: page=%+v error=%v", page, err)
	}
}
