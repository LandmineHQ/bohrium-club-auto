package openai

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/store"
)

func traceAttrValue(attrs []bohrium.OTLPAttribute, key string) string {
	for _, a := range attrs {
		if a.Key != key {
			continue
		}
		if a.Value.StringValue != nil {
			return *a.Value.StringValue
		}
		if a.Value.IntValue != nil {
			return *a.Value.IntValue
		}
	}
	return ""
}

// TestBuildTracePacketMatchesClientShape locks the OTLP envelope to the desktop
// client's schema: one ENTRY span, one AGENT span and one STEP span sharing the
// round trace id.
func TestBuildTracePacketMatchesClientShape(t *testing.T) {
	start := time.Date(2026, 11, 28, 7, 0, 0, 0, time.UTC)
	item := &photonPending{
		SessionID:    "60bf9408-1b07-4b0c-8405-7adc28d930a4",
		RunID:        "4863cff9-98d5-4dcf-837c-b9c05d2b0d34",
		CreatedAt:    start,
		EndedAt:      start.Add(2500 * time.Millisecond),
		Traceparent:  "00-4863cff998d54dcf837cb9c05d2b0d34-b49923626e808715-01",
		InputText:    "请只回复OK",
		OutputText:   "OK",
		FinishStatus: "completed",
	}
	packet, ids, ok := buildTracePacket(item, "4748512")
	if !ok {
		t.Fatal("packet not built")
	}
	if len(packet.ResourceSpans) != 1 {
		t.Fatalf("resourceSpans = %d", len(packet.ResourceSpans))
	}
	rs := packet.ResourceSpans[0]
	if got := traceAttrValue(rs.Resource.Attributes, "service.name"); got != "scix-local-agent" {
		t.Fatalf("service.name = %q", got)
	}
	if len(rs.ScopeSpans) != 1 || rs.ScopeSpans[0].Scope.Name != "scix.agent_trace" {
		t.Fatalf("scope = %+v", rs.ScopeSpans)
	}
	spans := rs.ScopeSpans[0].Spans
	if len(spans) != 3 {
		t.Fatalf("spans = %d, want 3", len(spans))
	}
	wantNames := []string{"enter_ai_application_system", "default", "Step 1"}
	for i, want := range wantNames {
		if spans[i].Name != want {
			t.Fatalf("span[%d] name = %q, want %q", i, spans[i].Name, want)
		}
		if spans[i].TraceID != "4863cff998d54dcf837cb9c05d2b0d34" {
			t.Fatalf("span[%d] traceId = %q", i, spans[i].TraceID)
		}
		if spans[i].Status.Code != 1 || spans[i].Kind != 1 {
			t.Fatalf("span[%d] status/kind = %+v/%d", i, spans[i].Status, spans[i].Kind)
		}
	}
	if spans[0].ParentSpanID != "" || spans[1].ParentSpanID != spans[0].SpanID || spans[2].ParentSpanID != spans[1].SpanID {
		t.Fatalf("parent chain broken: %+v", spans)
	}
	if got := traceAttrValue(spans[0].Attributes, "openinference.span.kind"); got != "ENTRY" {
		t.Fatalf("root kind attr = %q", got)
	}
	if got := traceAttrValue(spans[1].Attributes, "gen_ai.operation.name"); got != "invoke_agent" {
		t.Fatalf("agent operation = %q", got)
	}
	if got := traceAttrValue(spans[2].Attributes, "gen_ai.span.kind"); got != "STEP" {
		t.Fatalf("step kind attr = %q", got)
	}
	if got := traceAttrValue(spans[2].Attributes, "scix.step"); got != "1" {
		t.Fatalf("scix.step = %q", got)
	}
	if got := traceAttrValue(spans[0].Attributes, "gen_ai.input.messages"); !strings.Contains(got, "请只回复OK") {
		t.Fatalf("input messages = %q", got)
	}
	if got := traceAttrValue(spans[0].Attributes, "gen_ai.output.messages"); !strings.Contains(got, "OK") {
		t.Fatalf("output messages = %q", got)
	}
	if got := traceAttrValue(spans[1].Attributes, "gen_ai.user.id"); got != "4748512" {
		t.Fatalf("user id = %q", got)
	}
	if spans[0].StartTimeUnixNano != nanos(start) || spans[0].EndTimeUnixNano != nanos(start.Add(2500*time.Millisecond)) {
		t.Fatalf("timing = %s..%s", spans[0].StartTimeUnixNano, spans[0].EndTimeUnixNano)
	}
	if got := traceAttrValue(spans[0].Attributes, "scix.run_id"); got != item.RunID {
		t.Fatalf("scix.run_id = %q", got)
	}
	if ids.TraceID != "4863cff998d54dcf837cb9c05d2b0d34" || ids.StepSpanID != spans[2].SpanID {
		t.Fatalf("ids = %+v", ids)
	}
}

// TestBuildToolSpanPacket covers the per-tool span the client emits under a step.
func TestBuildToolSpanPacket(t *testing.T) {
	call := store.PendingToolCall{
		SessionID: "60bf9408-1b07-4b0c-8405-7adc28d930a4",
		CallID:    "call_42", TraceID: "4863cff998d54dcf837cb9c05d2b0d34",
		ParentSpanID: "34f5d94c5ca6c105", RunID: "4863cff9-98d5-4dcf-837c-b9c05d2b0d34",
		UserID: "4748512", Name: "pwsh", Arguments: `{"cmd":"ls"}`, Result: "file-a",
	}
	packet := buildToolSpanPacket(call)
	spans := packet.ResourceSpans[0].ScopeSpans[0].Spans
	if len(spans) != 1 {
		t.Fatalf("spans = %d", len(spans))
	}
	span := spans[0]
	if span.Name != "pwsh" || span.Kind != 1 || span.ParentSpanID != call.ParentSpanID {
		t.Fatalf("span = %+v", span)
	}
	if span.TraceID != call.TraceID {
		t.Fatalf("traceId = %q", span.TraceID)
	}
	for key, want := range map[string]string{
		"gen_ai.tool.name":           "pwsh",
		"gen_ai.tool.call.id":        "call_42",
		"scix.tool_call_id":          "call_42",
		"gen_ai.tool.call.arguments": `{"cmd":"ls"}`,
		"gen_ai.tool.call.result":    "file-a",
		"openinference.span.kind":    "TOOL",
		"gen_ai.span.kind":           "TOOL",
		"gen_ai.operation.name":      "execute_tool",
		"scix.source":                "client",
		"gen_ai.user.id":             "4748512",
	} {
		if got := traceAttrValue(span.Attributes, key); got != want {
			t.Fatalf("%s = %q, want %q", key, got, want)
		}
	}
}

// TestAggregateChatSSEKeepsToolCalls guards the tool-call capture used by traces.
func TestAggregateChatSSEKeepsToolCalls(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":""}}]},"finish_reason":null}]}`,
		`data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":\"Paris\"}"}}]},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")
	parsed, err := AggregateChatSSE(strings.NewReader(stream), "dsflash-high")
	if err != nil {
		t.Fatalf("AggregateChatSSE: %v", err)
	}
	calls := toolCallsFromResponse(parsed)
	if len(calls) != 1 || calls[0].ID != "call_1" || calls[0].Name != "get_weather" {
		t.Fatalf("calls = %+v", calls)
	}
}

// TestToolResultsFromMessagesParsesToolContinuation guards the parse used to close
// the pending tool call and emit its span.
func TestToolResultsFromMessagesParsesToolContinuation(t *testing.T) {
	raw := `{"model":"dsflash-high","messages":[
		{"role":"user","content":"Call get_weather."},
		{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"call_1","content":"{\"tempC\":21}"}
	]}`
	var req ChatCompletionRequest
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	results := toolResultsFromMessages(req.Messages)
	if len(results) != 1 || results[0].CallID != "call_1" {
		t.Fatalf("results = %+v", results)
	}
	if !strings.Contains(results[0].Content, "tempC") {
		t.Fatalf("content = %q", results[0].Content)
	}
}
