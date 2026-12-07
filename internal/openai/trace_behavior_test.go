package openai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/chromehttp"
	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/store"
)

const traceTestSession = "60bf9408-1b07-4b0c-8405-7adc28d930a4"
const traceTestRun = "4863cff9-98d5-4dcf-837c-b9c05d2b0d34"

func TestTraceIDsRejectInvalidW3CContext(t *testing.T) {
	valid := "00-4863cff998d54dcf837cb9c05d2b0d34-b49923626e808715-01"
	for _, raw := range []string{
		"", "ff-4863cff998d54dcf837cb9c05d2b0d34-b49923626e808715-01",
		"00-00000000000000000000000000000000-b49923626e808715-01",
		"00-4863cff998d54dcf837cb9c05d2b0d34-0000000000000000-01",
		"00-zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz-b49923626e808715-01",
		"00-4863cff998d54dcf837cb9c05d2b0d34-b49923626e808715-zz",
	} {
		if traceID, spanID := traceIDs(raw); traceID != "" || spanID != "" {
			t.Fatalf("traceIDs(%q) = %q %q", raw, traceID, spanID)
		}
	}
	if traceID, spanID := traceIDs(" " + valid + " "); traceID != "4863cff998d54dcf837cb9c05d2b0d34" || spanID != "b49923626e808715" {
		t.Fatalf("valid ids = %q %q", traceID, spanID)
	}
}

func TestBuildTracePacketFallbackStatusAndTime(t *testing.T) {
	start := time.Now().UTC()
	item := &photonPending{SessionID: traceTestSession, RunID: strings.ToUpper(traceTestRun), Traceparent: "invalid", CreatedAt: start, EndedAt: start.Add(-time.Second), FinishStatus: "failed"}
	packet, ids, ok := buildTracePacket(item, "")
	if !ok || ids.TraceID != strings.ReplaceAll(traceTestRun, "-", "") {
		t.Fatalf("trace = %+v, %v", ids, ok)
	}
	for _, span := range packet.ResourceSpans[0].ScopeSpans[0].Spans {
		if span.Status.Code != 2 || span.StartTimeUnixNano != span.EndTimeUnixNano || len(span.SpanID) != 16 || span.SpanID == strings.Repeat("0", 16) {
			t.Fatalf("invalid span: %+v", span)
		}
	}
	item.RunID = "malformed-run"
	if _, _, ok := buildTracePacket(item, ""); ok {
		t.Fatal("malformed run generated an invalid OTLP trace")
	}
}

func TestResponsesTraceParsers(t *testing.T) {
	var req struct {
		Input []map[string]any `json:"input"`
	}
	if err := json.Unmarshal([]byte(`{"input":[
		{"role":"system","content":"system should not be input"},
		{"role":"user","content":"older"},
		{"type":"message","role":"user","content":[{"type":"input_text","text":"last question"},{"type":"input_image","image_url":"secret"}]},
		{"type":"function_call_output","call_id":"call_1","output":"result 1"},
		{"type":"function_call_output","call_id":"call_2","output":[{"type":"input_text","text":"result 2"}]},
		{"type":"function_call_output","id":"item_is_not_call_id","output":"ignored"}
	]}`), &req); err != nil {
		t.Fatal(err)
	}
	if got := inputTextFromResponseItems(req.Input); got != "last question" {
		t.Fatalf("input = %q", got)
	}
	results := toolResultsFromResponseItems(req.Input)
	if len(results) != 2 || results[0] != (ToolResult{CallID: "call_1", Content: "result 1"}) || results[1].Content != "result 2" {
		t.Fatalf("results = %+v", results)
	}
	var resp map[string]any
	if err := json.Unmarshal([]byte(`{"output":[
		{"type":"reasoning","content":[{"type":"output_text","text":"private reasoning"}]},
		{"type":"function_call","id":"fc_item","call_id":"call_1","name":"weather","arguments":"{\"city\":\"Paris\"}"},
		{"type":"function_call","id":"fc_no_call_id","name":"ignored","arguments":"{}"},
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Answer"}]}
	]}`), &resp); err != nil {
		t.Fatal(err)
	}
	calls := toolCallsFromResponseMap(resp)
	if len(calls) != 1 || calls[0].ID != "call_1" || calls[0].Name != "weather" || calls[0].Arguments != `{"city":"Paris"}` {
		t.Fatalf("calls = %+v", calls)
	}
	if got := outputTextFromResponseMap(resp); got != "Answer" {
		t.Fatalf("output = %q", got)
	}
	if got := outputTextFromResponseMap(map[string]any{"output_text": "sdk convenience"}); got != "sdk convenience" {
		t.Fatalf("output_text = %q", got)
	}
	if got := inputTextFromResponseItems([]map[string]any{{"role": "user", "content": "old"}, {"role": "user", "content": []any{map[string]any{"type": "input_image", "image_url": "image"}}}}); got != "" {
		t.Fatalf("image-only user input leaked earlier message: %q", got)
	}
}

func TestChatTraceParsersUseLatestUserAndTypedParts(t *testing.T) {
	messages := []ChatMessage{{Role: "user", Content: "old"}, {Role: "user", Content: []map[string]any{{"type": "text", "text": "question"}}}, {Role: "tool", ToolCallID: "call_1", Content: []map[string]any{{"type": "text", "text": "result"}}}}
	if got := inputTextFromMessages(messages); got != "question" {
		t.Fatalf("input = %q", got)
	}
	if results := toolResultsFromMessages(messages); len(results) != 1 || results[0].Content != "result" {
		t.Fatalf("results = %+v", results)
	}
	messages = append(messages, ChatMessage{Role: "user", Content: []any{map[string]any{"type": "image_url", "image_url": "image"}}})
	if got := inputTextFromMessages(messages); got != "" {
		t.Fatalf("image-only user input leaked earlier message: %q", got)
	}
}

func TestToolSpanUsesRecordedExecutionInterval(t *testing.T) {
	start := time.Now().UTC().Add(-3 * time.Second)
	call := store.PendingToolCall{SessionID: traceTestSession, RunID: traceTestRun, CallID: "call_1", TraceID: strings.ReplaceAll(traceTestRun, "-", ""), ParentSpanID: "34f5d94c5ca6c105", Name: "weather", CreatedAt: start, CompletedAt: start.Add(2 * time.Second)}
	packet := buildToolSpanPacket(call)
	span := packet.ResourceSpans[0].ScopeSpans[0].Spans[0]
	if span.StartTimeUnixNano != nanos(start) || span.EndTimeUnixNano != nanos(start.Add(2*time.Second)) {
		t.Fatalf("interval = %s..%s", span.StartTimeUnixNano, span.EndTimeUnixNano)
	}
}

func traceTestTracker(t *testing.T, handler http.HandlerFunc) (*photonTracker, *bohrium.Client, string) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("BOHRIUM_DATA_DIR", tmp)
	t.Setenv("BOHRIUM_GATEWAY_OTLP_TRACES", "true")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(tmp)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	account, _, err := st.UpsertAccountFromAuth(store.AuthState{Token: "offline-token", UserID: 42, ExpiresAt: time.Now().Add(time.Hour)}, "offline")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	httpClient, err := chromehttp.New(chromehttp.Options{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	mgr := bohrium.NewManager(httpClient, cfg, st)
	mgr.SetEndpoints(bohrium.Endpoints{AgentBase: srv.URL, WWWBase: srv.URL, SigmaLLMBase: srv.URL})
	tracker := newPhotonTracker(mgr, cfg)
	t.Cleanup(tracker.Stop)
	return tracker, mgr.ForAccount(account.ID), account.ID
}

func TestEmitTraceRegistersCallsBeforeHTTP(t *testing.T) {
	var tracker *photonTracker
	var accountID string
	var registered atomic.Bool
	tracker, client, accountID := traceTestTracker(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, ok, err := tracker.store.CompleteToolCall(store.ScopedSciXSessionID("key", accountID, traceTestSession), "call_1", "result", traceTestRun)
		if err != nil {
			t.Error(err)
		}
		registered.Store(ok)
		_, _ = io.WriteString(w, `{}`)
	})
	tracker.emitTrace(client, &photonPending{APIKeyID: "key", AccountID: accountID, SessionID: traceTestSession, RunID: traceTestRun, ToolCalls: []ToolCallRecord{{ID: "call_1", Name: "weather"}}, EndedAt: time.Now().UTC()})
	if !registered.Load() {
		t.Fatal("tool call was not persisted before trace upload")
	}
	tracker.emitTrace(client, nil)
}

func TestToolSpansAreIsolatedByKeyAccountAndRun(t *testing.T) {
	var mu sync.Mutex
	var uploaded []bohrium.OTLPPacket
	tracker, client, accountID := traceTestTracker(t, func(w http.ResponseWriter, r *http.Request) {
		var packet bohrium.OTLPPacket
		if err := json.NewDecoder(r.Body).Decode(&packet); err != nil {
			t.Error(err)
		}
		mu.Lock()
		uploaded = append(uploaded, packet)
		mu.Unlock()
		_, _ = io.WriteString(w, `{}`)
	})
	toolSpanCount := func(packet bohrium.OTLPPacket) int {
		n := 0
		for _, span := range packet.ResourceSpans[0].ScopeSpans[0].Spans {
			if traceAttrValue(span.Attributes, "gen_ai.span.kind") == "TOOL" {
				n++
			}
		}
		return n
	}

	// A registered call is completed by a request that belongs to the same run only.
	seed := &photonPending{APIKeyID: "key-a", AccountID: accountID, SessionID: traceTestSession, RunID: traceTestRun, StepIndex: 1, ToolCalls: []ToolCallRecord{{ID: "call_1", Name: "weather"}}}
	tracker.emitTrace(client, seed)
	for _, change := range []func(*photonPending){func(i *photonPending) { i.APIKeyID = "key-b" }, func(i *photonPending) { i.AccountID = "other-account" }, func(i *photonPending) { i.RunID = "another-run" }} {
		other := *seed
		other.ToolCalls = nil
		other.ToolResults = []ToolResult{{CallID: "call_1", Content: "result"}}
		change(&other)
		before := len(uploaded)
		tracker.emitTrace(client, &other)
		mu.Lock()
		for _, packet := range uploaded[before:] {
			if n := toolSpanCount(packet); n != 0 {
				t.Fatalf("foreign key/account/run completed tool call: %d tool span(s)", n)
			}
		}
		mu.Unlock()
	}

	mu.Lock()
	before := len(uploaded)
	mu.Unlock()
	continuing := *seed
	continuing.ToolCalls = nil
	continuing.ToolResults = []ToolResult{{CallID: "call_1", Content: "result"}}
	tracker.emitTrace(client, &continuing)
	mu.Lock()
	newPackets := uploaded[before:]
	mu.Unlock()
	if len(newPackets) != 1 {
		t.Fatalf("uploads=%d, want one packet for the run", len(newPackets))
	}
	if n := toolSpanCount(newPackets[0]); n != 1 {
		t.Fatalf("tool spans = %d, want 1", n)
	}
	spans := newPackets[0].ResourceSpans[0].ScopeSpans[0].Spans
	wantStep := derivedSpanID(runTraceID(traceTestRun), "step-1")
	for _, span := range spans {
		if traceAttrValue(span.Attributes, "gen_ai.span.kind") != "TOOL" {
			continue
		}
		if span.ParentSpanID != wantStep {
			t.Fatalf("tool parent = %q, want the issuing step %q", span.ParentSpanID, wantStep)
		}
		if got := traceAttrValue(span.Attributes, "session.id"); got != traceTestSession {
			t.Fatalf("local namespace leaked to upstream: %q", got)
		}
	}
}

func TestTraceContextUsesTrackerCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	tracker := &photonTracker{ctx: ctx}
	cancel()
	if tracker.traceContext().Err() != context.Canceled {
		t.Fatal("trace context did not inherit tracker cancellation")
	}
}
