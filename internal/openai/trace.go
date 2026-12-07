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
	"bohrium-club-auto/internal/desktopcompat"
	"bohrium-club-auto/internal/store"
)

// The telemetry identity of a packet comes from the active desktop profile: a
// verified release bump changes only the version attributes, so they are read per
// upload rather than captured in package constants.

// activeDesktopProfile resolves the telemetry identity the gateway reports.
func (p *photonTracker) activeDesktopProfile() desktopcompat.Profile {
	if p == nil || p.cfg == nil {
		return desktopcompat.DefaultProfile()
	}
	return desktopcompat.ResolveOrDefault(p.cfg.Get().DesktopVersion)
}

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
	return buildTracePacketWithProfile(item, userID, desktopcompat.DefaultProfile())
}

// buildTracePacketWithProfile assembles the OTLP envelope using prof's telemetry
// identity.
func buildTracePacketWithProfile(item *photonPending, userID string, prof desktopcompat.Profile) (bohrium.OTLPPacket, traceSpanIDs, bool) {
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

	start, end := traceTimeBounds(item)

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

	packet := wrapTraceSpansWithProfile(spans, prof)
	return packet, traceSpanIDs{TraceID: traceID, StepSpanID: stepSpanID}, true
}

// buildModelCallTracePacket assembles a single-span LLM OTLP envelope for a
// non-primary model call (e.g. summary, title, vision, standard, advanced),
// matching the desktop client's standalone model-call trace without fabricating
// an agent session or workflow step hierarchy.
func buildModelCallTracePacket(item *photonPending, userID string) (bohrium.OTLPPacket, traceSpanIDs, bool) {
	return buildModelCallTracePacketWithProfile(item, userID, desktopcompat.DefaultProfile())
}

// buildModelCallTracePacketWithProfile assembles the LLM span using prof's
// telemetry identity.
func buildModelCallTracePacketWithProfile(item *photonPending, userID string, prof desktopcompat.Profile) (bohrium.OTLPPacket, traceSpanIDs, bool) {
	if item == nil || strings.TrimSpace(item.SessionID) == "" || strings.TrimSpace(item.RunID) == "" {
		return bohrium.OTLPPacket{}, traceSpanIDs{}, false
	}
	traceID, spanID := traceIDs(item.Traceparent)
	if traceID == "" {
		traceID, _ = traceIDs(bohrium.TraceparentForRun(item.RunID))
		if traceID == "" {
			return bohrium.OTLPPacket{}, traceSpanIDs{}, false
		}
	}
	if spanID == "" {
		spanID = randomHex(8)
	}
	start, end := traceTimeBounds(item)
	status := item.FinishStatus
	if status == "" {
		status = "completed"
	}
	statusCode := 1
	if status != "completed" {
		statusCode = 2
	}
	purpose := strings.TrimSpace(item.Purpose)
	if purpose == "" {
		purpose = bohrium.KnownAuxiliaryPurpose(item.Model)
	}
	attrs := []bohrium.OTLPAttribute{
		bohrium.StringAttr("session.id", item.SessionID),
		bohrium.StringAttr("gen_ai.session.id", item.SessionID),
		bohrium.StringAttr("gen_ai.conversation.id", item.SessionID),
	}
	if userID != "" {
		attrs = append(attrs,
			bohrium.StringAttr("gen_ai.user.id", userID),
			bohrium.StringAttr("enduser.id", userID))
	}
	attrs = append(attrs,
		bohrium.StringAttr("scix.root_run_id", item.RunID),
		bohrium.StringAttr("scix.run_id", item.RunID),
	)
	if storeID := strings.TrimSpace(item.StoreID); storeID != "" {
		attrs = append(attrs, bohrium.StringAttr("scix.store_id", storeID))
	}
	if callID := strings.TrimSpace(item.CallID); callID != "" {
		attrs = append(attrs, bohrium.StringAttr("scix.call_id", callID))
	}
	if model := strings.TrimSpace(item.Model); model != "" {
		attrs = append(attrs,
			bohrium.StringAttr("gen_ai.request.model", model),
			bohrium.StringAttr("gen_ai.response.model", model))
	}
	if purpose != "" {
		attrs = append(attrs, bohrium.StringAttr("scix.purpose", purpose))
	}
	if item.HTTPStatus > 0 {
		attrs = append(attrs, bohrium.IntAttr("http.response.status_code", strconv.Itoa(item.HTTPStatus)))
	}
	if item.PromptTokens > 0 {
		attrs = append(attrs, bohrium.IntAttr("gen_ai.usage.input_tokens", strconv.FormatInt(item.PromptTokens, 10)))
	}
	if item.CompletionTokens > 0 {
		attrs = append(attrs, bohrium.IntAttr("gen_ai.usage.output_tokens", strconv.FormatInt(item.CompletionTokens, 10)))
	}
	if total := item.PromptTokens + item.CompletionTokens; total > 0 {
		attrs = append(attrs, bohrium.IntAttr("gen_ai.usage.total_tokens", strconv.FormatInt(total, 10)))
	}
	if item.CachedTokens > 0 {
		attrs = append(attrs, bohrium.IntAttr("gen_ai.usage.cache_read.input_tokens", strconv.FormatInt(item.CachedTokens, 10)))
	}
	attrs = append(attrs, bohrium.StringAttr("scix.status", status))
	attrs = append(attrs, traceMessages(item)...)
	attrs = append(attrs,
		bohrium.StringAttr("openinference.span.kind", "LLM"),
		bohrium.StringAttr("gen_ai.span.kind", "LLM"),
		bohrium.StringAttr("gen_ai.operation.name", "chat"),
		bohrium.StringAttr("scix.source", "client"),
	)
	spanName := "chat"
	if model := strings.TrimSpace(item.Model); model != "" {
		spanName = "chat " + model
	}
	packet := wrapTraceSpansWithProfile([]bohrium.OTLPSpan{{
		TraceID: traceID, SpanID: spanID, Name: spanName, Kind: 1,
		StartTimeUnixNano: nanos(start), EndTimeUnixNano: nanos(end),
		Attributes: attrs, Status: bohrium.OTLPSpanStatus{Code: statusCode},
	}}, prof)
	return packet, traceSpanIDs{TraceID: traceID, StepSpanID: spanID}, true
}

func traceTimeBounds(item *photonPending) (time.Time, time.Time) {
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
	return start, end
}

func wrapTraceSpans(spans []bohrium.OTLPSpan) bohrium.OTLPPacket {
	return wrapTraceSpansWithProfile(spans, desktopcompat.DefaultProfile())
}

// wrapTraceSpansWithProfile emits the desktop host's resource block and scope for
// prof. The report is the only place a client build identity reaches telemetry, so
// switching profiles changes these attributes and nothing else.
func wrapTraceSpansWithProfile(spans []bohrium.OTLPSpan, prof desktopcompat.Profile) bohrium.OTLPPacket {
	attrs := make([]bohrium.OTLPAttribute, 0, 9)
	for _, attr := range prof.OTLPResourceAttrs() {
		attrs = append(attrs, bohrium.StringAttr(attr.Key, attr.Value))
	}
	scopeName, scopeVersion := prof.OTLPScope()
	return bohrium.OTLPPacket{ResourceSpans: []bohrium.OTLPResourceSpans{{
		Resource: bohrium.OTLPResource{Attributes: attrs},
		ScopeSpans: []bohrium.OTLPScopeSpans{{
			Scope: bohrium.OTLPScope{Name: scopeName, Version: scopeVersion},
			Spans: spans,
		}},
	}}}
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
	var (
		packet bohrium.OTLPPacket
		ids    traceSpanIDs
		ok     bool
	)
	prof := p.activeDesktopProfile()
	if item.NonPrimaryModel {
		packet, ids, ok = buildModelCallTracePacketWithProfile(item, userID, prof)
	} else {
		packet, ids, ok = buildTracePacketWithProfile(item, userID, prof)
	}
	if !ok {
		return
	}
	if !item.NonPrimaryModel {
		p.registerToolCalls(item, ids, userID)
	}
	traceparent := item.Traceparent
	if !bohrium.IsValidTraceparent(traceparent) {
		traceparent = "00-" + ids.TraceID + "-" + randomHex(8) + "-01"
	}
	ctx, cancel := context.WithTimeout(p.traceContext(), 20*time.Second)
	defer cancel()
	if err := client.UploadSciXTracePayload(ctx, packet, traceparent); err != nil {
		log.Printf("[trace] run=%s spans upload failed: %v", item.RunID, err)
	}
	if !item.NonPrimaryModel {
		p.reportToolSpans(client, item, prof)
	}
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

// reportToolSpans reports completed calls under the step that issued them. prof
// is captured once by the caller so every span of one run carries the same
// telemetry identity even if the selected desktop version changes mid-run.
func (p *photonTracker) reportToolSpans(client *bohrium.Client, item *photonPending, prof desktopcompat.Profile) {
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
		packet := buildToolSpanPacketWithProfile(call, prof)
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
	return buildToolSpanPacketWithProfile(call, desktopcompat.DefaultProfile())
}

// buildToolSpanPacketWithProfile renders the same TOOL span with prof's telemetry
// identity.
func buildToolSpanPacketWithProfile(call store.PendingToolCall, prof desktopcompat.Profile) bohrium.OTLPPacket {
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
	return wrapTraceSpansWithProfile([]bohrium.OTLPSpan{span}, prof)
}
