package openai

import (
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/store"
)

// spanNames lists span names for failure messages.
func spanNames(spans []bohrium.OTLPSpan) []string {
	out := make([]string, 0, len(spans))
	for _, span := range spans {
		out = append(out, span.Name)
	}
	return out
}

// TestBuildTracePacketIsStepAware pins the step numbering of the agent tree: the
// packet names its step span from item.StepIndex instead of always emitting "Step 1",
// and every id is derived from the run trace so a later packet repeats them.
func TestBuildTracePacketIsStepAware(t *testing.T) {
	start := time.Date(2026, 11, 28, 7, 0, 0, 0, time.UTC)
	item := &photonPending{
		SessionID: traceTestSession, RunID: traceTestRun, StepIndex: 3,
		CreatedAt: start, EndedAt: start.Add(time.Second), FinishStatus: "completed",
	}
	packet, ids, ok := buildTracePacket(item, "")
	if !ok {
		t.Fatal("packet not built")
	}
	spans := packet.ResourceSpans[0].ScopeSpans[0].Spans
	if len(spans) != 3 {
		t.Fatalf("spans = %d, want 3", len(spans))
	}
	if spans[2].Name != "Step 3" {
		t.Fatalf("step span name = %q, want Step 3", spans[2].Name)
	}
	if got := traceAttrValue(spans[2].Attributes, "scix.step"); got != "3" {
		t.Fatalf("scix.step = %q, want 3", got)
	}
	traceID := runTraceID(traceTestRun)
	if ids.TraceID != traceID || spans[0].TraceID != traceID {
		t.Fatalf("trace id = %q / %q, want the run trace %q", ids.TraceID, spans[0].TraceID, traceID)
	}
	if spans[2].ParentSpanID != spans[1].SpanID || spans[1].ParentSpanID != spans[0].SpanID {
		t.Fatalf("parent chain broken: %+v", spans)
	}
	if ids.StepSpanID != derivedSpanID(traceID, "step-3") {
		t.Fatalf("step span id = %q, want the derived step-3 id", ids.StepSpanID)
	}
	// The same step must resolve to the same ids in a later packet of the run.
	again, againIDs, ok := buildTracePacket(item, "")
	if !ok {
		t.Fatal("second packet not built")
	}
	if againIDs.StepSpanID != ids.StepSpanID || again.ResourceSpans[0].ScopeSpans[0].Spans[1].SpanID != spans[1].SpanID {
		t.Fatal("run tree ids are not reproducible across packets")
	}
}

// TestRunTreeParentsToolsToTheirOwnStep covers the multi-step case: a call issued by
// step 1 must stay parented to step 1 when step 2's continuation carries its result,
// and that close must upload one packet containing both the step span and the tool span.
func TestRunTreeParentsToolsToTheirOwnStep(t *testing.T) {
	var mu sync.Mutex
	var packets []bohrium.OTLPPacket
	tracker, client, accountID := traceTestTracker(t, func(w http.ResponseWriter, r *http.Request) {
		var packet bohrium.OTLPPacket
		if err := json.NewDecoder(r.Body).Decode(&packet); err != nil {
			t.Error(err)
		}
		mu.Lock()
		packets = append(packets, packet)
		mu.Unlock()
		_, _ = io.WriteString(w, `{}`)
	})
	sessionKey := store.ScopedSciXSessionID("key-step", accountID, traceTestSession)

	issued := &photonPending{
		APIKeyID: "key-step", AccountID: accountID, SessionID: traceTestSession,
		RunID: traceTestRun, StepIndex: 1, CreatedAt: time.Now().UTC(),
		ToolCalls: []ToolCallRecord{{ID: "call_step1", Name: "pwsh", Arguments: `{"cmd":"ls"}`}},
	}
	tracker.emitTrace(client, issued)
	if stored, err := tracker.store.CompletedToolCallsForRun(sessionKey, traceTestRun); err != nil {
		t.Fatalf("CompletedToolCallsForRun: %v", err)
	} else if len(stored) != 0 {
		t.Fatalf("an unanswered call was reported as completed: %+v", stored)
	}

	// The continuation of step 2 supplies the result of the step-1 call.
	followUp := &photonPending{
		APIKeyID: "key-step", AccountID: accountID, SessionID: traceTestSession,
		RunID: traceTestRun, StepIndex: 2, CreatedAt: time.Now().UTC(),
		ToolResults: []ToolResult{{CallID: "call_step1", Content: "file-a"}},
	}
	tracker.emitTrace(client, followUp)

	mu.Lock()
	captured := append([]bohrium.OTLPPacket{}, packets...)
	mu.Unlock()
	if len(captured) != 2 {
		t.Fatalf("uploads = %d, want one per close", len(captured))
	}
	last := captured[1]
	spans := last.ResourceSpans[0].ScopeSpans[0].Spans
	byName := make(map[string]bohrium.OTLPSpan, len(spans))
	for _, span := range spans {
		byName[span.Name] = span
	}
	step2, ok := byName["Step 2"]
	if !ok {
		t.Fatalf("packet has no Step 2 span: %v", spanNames(spans))
	}
	agentSpan, ok := byName["default"]
	if !ok {
		t.Fatalf("packet has no agent span: %v", spanNames(spans))
	}
	if step2.ParentSpanID != agentSpan.SpanID {
		t.Fatalf("Step 2 parent = %q, want the agent span %q", step2.ParentSpanID, agentSpan.SpanID)
	}
	if got := traceAttrValue(step2.Attributes, "scix.step"); got != "2" {
		t.Fatalf("scix.step = %q, want 2", got)
	}

	traceID := runTraceID(traceTestRun)
	step1Span := derivedSpanID(traceID, "step-1")
	var toolSpans []bohrium.OTLPSpan
	for _, span := range spans {
		if traceAttrValue(span.Attributes, "gen_ai.span.kind") == "TOOL" {
			toolSpans = append(toolSpans, span)
		}
	}
	if len(toolSpans) != 1 {
		t.Fatalf("tool spans = %d, want 1: %v", len(toolSpans), spanNames(spans))
	}
	if toolSpans[0].ParentSpanID != step1Span {
		t.Fatalf("tool parent = %q, want the issuing step %q", toolSpans[0].ParentSpanID, step1Span)
	}
	if toolSpans[0].TraceID != traceID {
		t.Fatalf("tool trace id = %q, want the run trace %q", toolSpans[0].TraceID, traceID)
	}
	if got := traceAttrValue(toolSpans[0].Attributes, "gen_ai.tool.call.result"); got != "file-a" {
		t.Fatalf("tool result = %q", got)
	}
}

// TestNonPrimaryModelStillSingleSpanPacket guards the auxiliary path: an auxiliary
// model call keeps one standalone LLM span carrying its purpose, is never merged into
// an agent tree, and never registers tool correlations.
func TestNonPrimaryModelStillSingleSpanPacket(t *testing.T) {
	var mu sync.Mutex
	var packets []bohrium.OTLPPacket
	tracker, client, accountID := traceTestTracker(t, func(w http.ResponseWriter, r *http.Request) {
		var packet bohrium.OTLPPacket
		if err := json.NewDecoder(r.Body).Decode(&packet); err != nil {
			t.Error(err)
		}
		mu.Lock()
		packets = append(packets, packet)
		mu.Unlock()
		_, _ = io.WriteString(w, `{}`)
	})
	item := &photonPending{
		APIKeyID: "key-aux", AccountID: accountID, SessionID: traceTestSession,
		RunID: traceTestRun, NonPrimaryModel: true, Model: "summary", Purpose: "session-title",
		CreatedAt: time.Now().UTC(), StepIndex: 4,
		ToolCalls: []ToolCallRecord{{ID: "call_aux", Name: "pwsh"}},
	}
	tracker.emitTrace(client, item)

	mu.Lock()
	captured := append([]bohrium.OTLPPacket{}, packets...)
	mu.Unlock()
	if len(captured) != 1 {
		t.Fatalf("auxiliary uploads = %d, want exactly 1", len(captured))
	}
	spans := captured[0].ResourceSpans[0].ScopeSpans[0].Spans
	if len(spans) != 1 {
		t.Fatalf("auxiliary spans = %d, want 1: %v", len(spans), spanNames(spans))
	}
	if spans[0].Name != "chat summary" {
		t.Fatalf("auxiliary span name = %q, want chat summary", spans[0].Name)
	}
	if got := traceAttrValue(spans[0].Attributes, "scix.purpose"); got != "session-title" {
		t.Fatalf("auxiliary purpose = %q", got)
	}
	if got := traceAttrValue(spans[0].Attributes, "gen_ai.span.kind"); got != "LLM" {
		t.Fatalf("auxiliary span kind = %q", got)
	}
	stored, err := tracker.store.CompletedToolCallsForRun(
		store.ScopedSciXSessionID("key-aux", accountID, traceTestSession), traceTestRun)
	if err != nil {
		t.Fatalf("CompletedToolCallsForRun: %v", err)
	}
	if len(stored) != 0 {
		t.Fatalf("auxiliary call was registered as a tool correlation: %+v", stored)
	}
}
