package openai

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log"
	"strconv"
	"strings"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/store"
)

// The desktop client reports each run as an OTLP packet: an ENTRY span, an AGENT
// span and one CHAIN span per step, with gen_ai/openinference attributes. The
// gateway builds the same three spans from the OpenAI-compatible request it just
// served, so the run shows up in the account's trace view with the same schema.

const (
	traceServiceName      = "scix-local-agent"
	traceServiceNamespace = "shrimp"
	traceScopeName        = "scix.agent_trace"
	traceScopeVersion     = "1"
	traceEnvironment      = "prod"
)

// ToolCallRecord is one tool call issued by the assistant.
type ToolCallRecord struct {
	ID        string
	Name      string
	Arguments string
}

// ToolResult is one tool result supplied by the caller on the next request.
type ToolResult struct {
	CallID  string
	Content string
}

// buildTracePacket assembles the OTLP envelope for one served request.
func buildTracePacket(item *photonPending, userID string) (bohrium.OTLPPacket, traceSpanIDs, bool) {
	if item == nil || strings.TrimSpace(item.SessionID) == "" || strings.TrimSpace(item.RunID) == "" {
		return bohrium.OTLPPacket{}, traceSpanIDs{}, false
	}
	traceID, rootSpanID := traceIDs(item.Traceparent)
	if traceID == "" {
		traceID, _ = traceIDs(bohrium.TraceparentForRun(item.RunID))
		if traceID == "" {
			return bohrium.OTLPPacket{}, traceSpanIDs{}, false
		}
	}
	if rootSpanID == "" {
		rootSpanID = randomHex(8)
	}
	agentSpanID := randomHex(8)
	stepSpanID := randomHex(8)

	start := item.CreatedAt
	if start.IsZero() {
		start = time.Now().UTC()
	}
	end := item.EndedAt
	if end.IsZero() {
		end = time.Now().UTC()
	}
	if end.Before(start) {
		end = start
	}

	common := []bohrium.OTLPAttribute{
		bohrium.StringAttr("session.id", item.SessionID),
		bohrium.StringAttr("gen_ai.session.id", item.SessionID),
		bohrium.StringAttr("gen_ai.conversation.id", item.SessionID),
	}
	if userID != "" {
		common = append(common,
			bohrium.StringAttr("gen_ai.user.id", userID),
			bohrium.StringAttr("enduser.id", userID))
	}
	common = append(common,
		bohrium.StringAttr("scix.root_run_id", item.RunID),
		bohrium.StringAttr("scix.run_id", item.RunID),
		bohrium.StringAttr("gen_ai.agent.name", "default"))

	status := item.FinishStatus
	if status == "" {
		status = "completed"
	}
	statusCode := 1
	if status != "completed" {
		statusCode = 2
	}
	messages := traceMessages(item)

	rootAttrs := append([]bohrium.OTLPAttribute{}, common...)
	rootAttrs = append(rootAttrs, bohrium.StringAttr("scix.status", status))
	rootAttrs = append(rootAttrs, messages...)
	rootAttrs = append(rootAttrs,
		bohrium.StringAttr("openinference.span.kind", "ENTRY"),
		bohrium.StringAttr("gen_ai.span.kind", "ENTRY"),
		bohrium.StringAttr("gen_ai.operation.name", "enter"),
		bohrium.StringAttr("scix.source", "client"),
	)

	agentAttrs := append([]bohrium.OTLPAttribute{}, common...)
	agentAttrs = append(agentAttrs, bohrium.StringAttr("scix.status", status))
	agentAttrs = append(agentAttrs, messages...)
	agentAttrs = append(agentAttrs,
		bohrium.StringAttr("openinference.span.kind", "AGENT"),
		bohrium.StringAttr("gen_ai.span.kind", "AGENT"),
		bohrium.StringAttr("gen_ai.operation.name", "invoke_agent"),
		bohrium.StringAttr("scix.source", "client"),
	)

	stepAttrs := append([]bohrium.OTLPAttribute{}, common...)
	stepAttrs = append(stepAttrs,
		bohrium.IntAttr("scix.step", "1"),
		bohrium.StringAttr("openinference.span.kind", "CHAIN"),
		bohrium.StringAttr("gen_ai.span.kind", "STEP"),
		bohrium.StringAttr("gen_ai.operation.name", "react"),
		bohrium.StringAttr("scix.source", "client"),
	)

	startNano := nanos(start)
	endNano := nanos(end)
	spans := []bohrium.OTLPSpan{
		{
			TraceID: traceID, SpanID: rootSpanID, Name: "enter_ai_application_system", Kind: 1,
			StartTimeUnixNano: startNano, EndTimeUnixNano: endNano,
			Attributes: rootAttrs, Status: bohrium.OTLPSpanStatus{Code: statusCode},
		},
		{
			TraceID: traceID, SpanID: agentSpanID, ParentSpanID: rootSpanID, Name: "default", Kind: 1,
			StartTimeUnixNano: startNano, EndTimeUnixNano: endNano,
			Attributes: agentAttrs, Status: bohrium.OTLPSpanStatus{Code: statusCode},
		},
		{
			TraceID: traceID, SpanID: stepSpanID, ParentSpanID: agentSpanID, Name: "Step 1", Kind: 1,
			StartTimeUnixNano: startNano, EndTimeUnixNano: endNano,
			Attributes: stepAttrs, Status: bohrium.OTLPSpanStatus{Code: statusCode},
		},
	}

	packet := bohrium.OTLPPacket{ResourceSpans: []bohrium.OTLPResourceSpans{{
		Resource: bohrium.OTLPResource{Attributes: []bohrium.OTLPAttribute{
			bohrium.StringAttr("service.name", traceServiceName),
			bohrium.StringAttr("service.version", bohrium.SciXClientVersion),
			bohrium.StringAttr("service.namespace", traceServiceNamespace),
			bohrium.StringAttr("scix.app.version", bohrium.SciXClientVersion),
			bohrium.StringAttr("scix.app.build", bohrium.SciXClientVersion),
			bohrium.StringAttr("deployment.environment.name", traceEnvironment),
			bohrium.StringAttr("deployment.environment", traceEnvironment),
			bohrium.StringAttr("acs.arms.service.feature", "genai_app"),
			bohrium.StringAttr("gen_ai.instrumentation.sdk.name", "loongsuite-genai-utils"),
		}},
		ScopeSpans: []bohrium.OTLPScopeSpans{{
			Scope: bohrium.OTLPScope{Name: traceScopeName, Version: traceScopeVersion},
			Spans: spans,
		}},
	}}}
	return packet, traceSpanIDs{TraceID: traceID, StepSpanID: stepSpanID}, true
}

// traceSpanIDs exposes the ids tool spans must reuse.
type traceSpanIDs struct {
	TraceID    string
	StepSpanID string
}

// traceMessages renders the client's gen_ai.* message attributes.
func traceMessages(item *photonPending) []bohrium.OTLPAttribute {
	var attrs []bohrium.OTLPAttribute
	if in := strings.TrimSpace(item.InputText); in != "" {
		payload := []map[string]any{{"parts": []map[string]any{{"content": in}}}}
		if raw, err := json.Marshal(payload); err == nil {
			attrs = append(attrs, bohrium.StringAttr("gen_ai.input.messages", string(raw)))
		}
	}
	if out := strings.TrimSpace(item.OutputText); out != "" {
		payload := []map[string]any{{"finish_reason": "stop", "parts": []map[string]any{{"content": out}}}}
		if raw, err := json.Marshal(payload); err == nil {
			attrs = append(attrs, bohrium.StringAttr("gen_ai.output.messages", string(raw)))
		}
	}
	return attrs
}

// emitTrace uploads the OTLP packet for a settled request.
func (p *photonTracker) emitTrace(client *bohrium.Client, item *photonPending) {
	if client == nil || p == nil || item == nil || !p.tracesEnabled() {
		return
	}
	userID := ""
	if p.store != nil && item.AccountID != "" {
		if acc, ok, err := p.store.GetAccount(item.AccountID); err == nil && ok && acc.UserID != 0 {
			userID = strconv.FormatInt(acc.UserID, 10)
		}
	}
	packet, ids, ok := buildTracePacket(item, userID)
	if !ok {
		return
	}
	p.registerToolCalls(item, ids, userID)
	traceparent := item.Traceparent
	if !bohrium.IsValidTraceparent(traceparent) {
		traceparent = "00-" + ids.TraceID + "-" + randomHex(8) + "-01"
	}
	ctx, cancel := context.WithTimeout(p.traceContext(), 20*time.Second)
	defer cancel()
	if err := client.UploadSciXTracePayload(ctx, packet, traceparent); err != nil {
		log.Printf("[trace] run=%s spans upload failed: %v", item.RunID, err)
	}
	p.reportToolSpans(client, item)
}

func (p *photonTracker) traceContext() context.Context {
	if p != nil && p.ctx != nil {
		return p.ctx
	}
	return context.Background()
}

// tracesEnabled reports whether OTLP trace uploads are enabled.
func (p *photonTracker) tracesEnabled() bool {
	if p == nil || p.cfg == nil {
		return false
	}
	return p.cfg.Get().Gateway.TracesEnabled()
}

// traceIDs derives the trace id and a root span id from a W3C traceparent.
func traceIDs(traceparent string) (traceID, spanID string) {
	traceparent = strings.TrimSpace(traceparent)
	if !bohrium.IsValidTraceparent(traceparent) {
		return "", ""
	}
	parts := strings.Split(traceparent, "-")
	return parts[1], parts[2]
}

func randomHex(n int) string {
	buf := make([]byte, n)
	_, _ = rand.Read(buf)
	if len(buf) > 0 {
		buf[0] |= 1 // OTLP trace and span IDs must never be all zero.
	}
	return hex.EncodeToString(buf)
}

func nanos(t time.Time) string {
	return strconv.FormatInt(t.UTC().UnixNano(), 10)
}

// inputTextFromMessages returns the last user message content, matching what the
// client reports as gen_ai.input.messages for a single-turn request.
func inputTextFromMessages(messages []ChatMessage) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if !strings.EqualFold(strings.TrimSpace(messages[i].Role), "user") {
			continue
		}
		return strings.TrimSpace(traceTextContent(messages[i].Content))
	}
	return ""
}

// registerToolCalls persists correlation before any trace HTTP request can block
// an immediate continuation carrying the tool result.
func (p *photonTracker) registerToolCalls(item *photonPending, ids traceSpanIDs, userID string) {
	if p == nil || p.store == nil || item == nil {
		return
	}
	sessionKey := store.ScopedSciXSessionID(item.APIKeyID, item.AccountID, item.SessionID)
	for _, call := range item.ToolCalls {
		if strings.TrimSpace(call.ID) == "" {
			continue
		}
		if err := p.store.RegisterToolCall(store.PendingToolCall{
			SessionID: sessionKey, CallID: call.ID, TraceID: ids.TraceID,
			ParentSpanID: ids.StepSpanID, RunID: item.RunID, UserID: userID,
			Name: call.Name, Arguments: call.Arguments, CreatedAt: item.EndedAt,
		}); err != nil {
			log.Printf("[trace] run=%s register tool call failed: %v", item.RunID, err)
		}
	}
}

// reportToolSpans reports completed calls under the step that issued them.
func (p *photonTracker) reportToolSpans(client *bohrium.Client, item *photonPending) {
	if p == nil || p.store == nil || client == nil || item == nil {
		return
	}
	sessionKey := store.ScopedSciXSessionID(item.APIKeyID, item.AccountID, item.SessionID)
	for _, res := range item.ToolResults {
		call, ok, err := p.store.CompleteToolCall(sessionKey, res.CallID, res.Content, item.RunID)
		if err != nil {
			log.Printf("[trace] run=%s complete tool call failed: %v", item.RunID, err)
			continue
		}
		if !ok {
			continue
		}
		call.SessionID = item.SessionID
		if !item.CreatedAt.IsZero() {
			call.CompletedAt = item.CreatedAt // The tool result arrived before this generation began.
		}
		packet := buildToolSpanPacket(call)
		ctx, cancel := context.WithTimeout(p.traceContext(), 20*time.Second)
		if err := client.UploadSciXTracePayload(ctx, packet, "00-"+call.TraceID+"-"+randomHex(8)+"-01"); err != nil {
			log.Printf("[trace] run=%s tool span upload failed: %v", item.RunID, err)
		}
		cancel()
	}
}

// buildToolSpanPacket renders a single TOOL span, matching the client's per-tool
// span schema.
func buildToolSpanPacket(call store.PendingToolCall) bohrium.OTLPPacket {
	attrs := []bohrium.OTLPAttribute{
		bohrium.StringAttr("session.id", call.SessionID),
		bohrium.StringAttr("gen_ai.session.id", call.SessionID),
		bohrium.StringAttr("gen_ai.conversation.id", call.SessionID),
	}
	if strings.TrimSpace(call.UserID) != "" {
		attrs = append(attrs,
			bohrium.StringAttr("gen_ai.user.id", call.UserID),
			bohrium.StringAttr("enduser.id", call.UserID))
	}
	attrs = append(attrs,
		bohrium.StringAttr("scix.root_run_id", call.RunID),
		bohrium.StringAttr("scix.run_id", call.RunID),
		bohrium.StringAttr("gen_ai.agent.name", "default"),
		bohrium.StringAttr("gen_ai.tool.name", call.Name),
		bohrium.StringAttr("gen_ai.tool.call.id", call.CallID),
		bohrium.StringAttr("scix.tool_call_id", call.CallID),
		bohrium.StringAttr("gen_ai.tool.call.arguments", call.Arguments),
		bohrium.StringAttr("gen_ai.tool.call.result", call.Result),
		bohrium.StringAttr("openinference.span.kind", "TOOL"),
		bohrium.StringAttr("gen_ai.span.kind", "TOOL"),
		bohrium.StringAttr("gen_ai.operation.name", "execute_tool"),
		bohrium.StringAttr("scix.source", "client"),
	)
	start := call.CreatedAt
	if start.IsZero() {
		start = time.Now().UTC()
	}
	end := call.CompletedAt
	if end.IsZero() {
		end = time.Now().UTC()
	}
	if end.Before(start) {
		end = start
	}
	span := bohrium.OTLPSpan{
		TraceID: call.TraceID, SpanID: randomHex(8), ParentSpanID: call.ParentSpanID,
		Name: call.Name, Kind: 1, StartTimeUnixNano: nanos(start), EndTimeUnixNano: nanos(end),
		Attributes: attrs, Status: bohrium.OTLPSpanStatus{Code: 1},
	}
	return bohrium.OTLPPacket{ResourceSpans: []bohrium.OTLPResourceSpans{{
		Resource: bohrium.OTLPResource{Attributes: []bohrium.OTLPAttribute{
			bohrium.StringAttr("service.name", traceServiceName),
			bohrium.StringAttr("service.version", bohrium.SciXClientVersion),
			bohrium.StringAttr("service.namespace", traceServiceNamespace),
			bohrium.StringAttr("scix.app.version", bohrium.SciXClientVersion),
			bohrium.StringAttr("scix.app.build", bohrium.SciXClientVersion),
			bohrium.StringAttr("deployment.environment.name", traceEnvironment),
			bohrium.StringAttr("deployment.environment", traceEnvironment),
			bohrium.StringAttr("acs.arms.service.feature", "genai_app"),
			bohrium.StringAttr("gen_ai.instrumentation.sdk.name", "loongsuite-genai-utils"),
		}},
		ScopeSpans: []bohrium.OTLPScopeSpans{{
			Scope: bohrium.OTLPScope{Name: traceScopeName, Version: traceScopeVersion},
			Spans: []bohrium.OTLPSpan{span},
		}},
	}}}
}

// toolResultsFromMessages extracts the tool results the caller replays.
func toolResultsFromMessages(messages []ChatMessage) []ToolResult {
	var out []ToolResult
	for _, m := range messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role != "tool" && role != "function" {
			continue
		}
		callID := strings.TrimSpace(m.ToolCallID)
		if callID == "" && role == "function" {
			if name := strings.TrimSpace(m.Name); name != "" {
				callID = "call_" + name
			}
		}
		if callID == "" {
			continue
		}
		out = append(out, ToolResult{CallID: callID, Content: traceTextContent(m.Content)})
	}
	return out
}

// toolCallsFromResponse extracts assistant tool calls from a non-stream response.
func toolCallsFromResponse(resp *ChatCompletionResponse) []ToolCallRecord {
	if resp == nil || len(resp.Choices) == 0 {
		return nil
	}
	var out []ToolCallRecord
	for _, tc := range resp.Choices[0].Message.ToolCalls {
		if strings.TrimSpace(tc.ID) == "" {
			continue
		}
		out = append(out, ToolCallRecord{ID: tc.ID, Name: tc.Function.Name, Arguments: tc.Function.Arguments})
	}
	return out
}

// inputTextFromResponseItems extracts the final user message from Responses input.
func inputTextFromResponseItems(items []map[string]any) string {
	for i := len(items) - 1; i >= 0; i-- {
		if role, _ := items[i]["role"].(string); strings.EqualFold(strings.TrimSpace(role), "user") {
			return strings.TrimSpace(traceTextContent(items[i]["content"]))
		}
	}
	return ""
}

// toolResultsFromResponseItems extracts caller-executed function outputs.
func toolResultsFromResponseItems(items []map[string]any) []ToolResult {
	var out []ToolResult
	for _, item := range items {
		if item["type"] != "function_call_output" {
			continue
		}
		id, _ := item["call_id"].(string)
		if id = strings.TrimSpace(id); id != "" {
			out = append(out, ToolResult{CallID: id, Content: traceTextContent(item["output"])})
		}
	}
	return out
}

// toolCallsFromResponseMap keeps the provider's call_id (not its output item id).
func toolCallsFromResponseMap(resp map[string]any) []ToolCallRecord {
	var out []ToolCallRecord
	for _, item := range traceResponseItems(resp["output"]) {
		if item["type"] != "function_call" {
			continue
		}
		id, _ := item["call_id"].(string)
		if id = strings.TrimSpace(id); id == "" {
			continue
		}
		name, _ := item["name"].(string)
		arguments, _ := item["arguments"].(string)
		out = append(out, ToolCallRecord{ID: id, Name: name, Arguments: arguments})
	}
	return mergeToolCalls(out)
}

// outputTextFromResponseMap renders assistant output while omitting reasoning and
// tool argument payloads, which are separate telemetry fields.
func outputTextFromResponseMap(resp map[string]any) string {
	var parts []string
	for _, item := range traceResponseItems(resp["output"]) {
		if item["type"] != "message" || (item["role"] != nil && item["role"] != "assistant") {
			continue
		}
		if text := traceTextContent(item["content"]); text != "" {
			parts = append(parts, text)
		}
	}
	if len(parts) == 0 {
		text, _ := resp["output_text"].(string)
		return text
	}
	return strings.Join(parts, "\n")
}

func reasoningTextFromResponseMap(resp map[string]any) string {
	var parts []string
	for _, item := range traceResponseItems(resp["output"]) {
		if item["type"] != "reasoning" {
			continue
		}
		content := traceResponseItems(item["content"])
		if len(content) == 0 {
			content = traceResponseItems(item["summary"])
		}
		for _, part := range content {
			if text, ok := part["text"].(string); ok && text != "" {
				parts = append(parts, text)
			}
		}
	}
	return strings.Join(parts, "\n")
}

func finishReasonFromResponseMap(resp map[string]any) string {
	status, _ := resp["status"].(string)
	switch status {
	case "completed":
		if len(toolCallsFromResponseMap(resp)) > 0 {
			return "tool_calls"
		}
		return "stop"
	case "incomplete":
		if details, ok := resp["incomplete_details"].(map[string]any); ok {
			if details["reason"] == "max_output_tokens" {
				return "length"
			}
			if reason, _ := details["reason"].(string); reason != "" {
				return reason
			}
		}
		return "incomplete"
	case "failed":
		return "error"
	}
	return ""
}

func traceResponseItems(value any) []map[string]any {
	switch items := value.(type) {
	case []map[string]any:
		return items
	case []any:
		var out []map[string]any
		for _, raw := range items {
			if item, ok := raw.(map[string]any); ok {
				out = append(out, item)
			}
		}
		return out
	}
	return nil
}

func traceTextContent(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	var parts []string
	for _, item := range traceResponseItems(value) {
		switch item["type"] {
		case nil, "text", "input_text", "output_text":
			if text, ok := item["text"].(string); ok {
				parts = append(parts, text)
			}
		}
	}
	return strings.Join(parts, "\n")
}

// mergeToolCalls concatenates tool calls, keeping the first occurrence of each id.
func mergeToolCalls(sets ...[]ToolCallRecord) []ToolCallRecord {
	seen := make(map[string]struct{})
	var out []ToolCallRecord
	for _, set := range sets {
		for _, call := range set {
			id := strings.TrimSpace(call.ID)
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, call)
		}
	}
	return out
}
