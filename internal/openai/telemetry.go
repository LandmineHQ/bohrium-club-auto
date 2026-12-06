package openai

import (
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/store"
)

type reqTelemetry struct {
	RequestedModel  string
	ReasoningEffort string
	Bridged         bool
	SessionHash     string
	RequestID       string
	ClientIP        string
	UserAgent       string
	HasTools        bool
	HasVision       bool
	PreflightMode   string // "preflight" | "turn_skip" | "disabled"
	SciMasterPrompt bool
	NonPrimaryModel bool
	Purpose         string
	StoreID         string
	UsageMultiplier float64
	RunID           string
	SessionID       string
	CallID          string
	FirstTurn       bool
	TitlePrompt     string
	Traceparent     string
	InputText       string
	OutputText      string
	ReasoningText   string
	FinishReason    string
	ToolCalls       []ToolCallRecord
	ToolResults     []ToolResult
	RunSettlement   runSettlementMode
	capture         *ttftTrackingReader
}

func (tel *reqTelemetry) collectChatResponse(resp *ChatCompletionResponse) {
	if resp == nil || len(resp.Choices) == 0 {
		return
	}
	tel.FinishReason = resp.Choices[0].FinishReason
	if reasoning := resp.Choices[0].Message.ReasoningContent; reasoning != nil {
		tel.ReasoningText = *reasoning
	}
}

func (tel reqTelemetry) collected() reqTelemetry {
	if tel.capture != nil {
		if tel.OutputText == "" {
			tel.OutputText = tel.capture.OutputText()
		}
		if tel.ReasoningText == "" {
			tel.ReasoningText = tel.capture.reasoning.String()
		}
		if tel.FinishReason == "" {
			tel.FinishReason = tel.capture.finishReason
		}
		tel.ToolCalls = mergeToolCalls(tel.ToolCalls, tel.capture.ToolCalls())
	}
	return tel
}

func buildLogEntry(keyID, keyName, endpoint, upstreamAPI, modelID string, decision *RouteDecision, stream bool, status int, start time.Time, firstTokenMs int64, usage UsageMetrics, errStr string, tel reqTelemetry) RequestLogEntry {
	tel = tel.collected()
	// The mirror and the agent trace render this run in the desktop client's tool
	// vocabulary, so the recorded names are projected before they leave the gateway.
	toolCalls := displayToolCalls(tel.ToolCalls)
	accID := ""
	accLabel := ""
	routeMode := ""
	if decision != nil {
		accID = decision.Account.ID
		accLabel = decision.Account.DisplayName()
		routeMode = decision.Mode
	}
	return RequestLogEntry{
		APIKeyID:         keyID,
		APIKeyName:       keyName,
		Endpoint:         endpoint,
		UpstreamAPI:      upstreamAPI,
		Bridged:          tel.Bridged,
		Model:            modelID,
		RequestedModel:   tel.RequestedModel,
		ReasoningEffort:  tel.ReasoningEffort,
		AccountID:        accID,
		AccountLabel:     accLabel,
		RoutingMode:      routeMode,
		SessionHash:      tel.SessionHash,
		RequestID:        tel.RequestID,
		ClientIP:         tel.ClientIP,
		UserAgent:        tel.UserAgent,
		Stream:           stream,
		HasTools:         tel.HasTools,
		HasVision:        tel.HasVision,
		PreflightMode:    tel.PreflightMode,
		SciMasterPrompt:  tel.SciMasterPrompt,
		NonPrimaryModel:  tel.NonPrimaryModel,
		Purpose:          tel.Purpose,
		StoreID:          tel.StoreID,
		UsageMultiplier:  tel.UsageMultiplier,
		Status:           status,
		FirstTokenMs:     firstTokenMs,
		DurationMs:       time.Since(start).Milliseconds(),
		PromptTokens:     usage.PromptTokens,
		CompletionTokens: usage.CompletionTokens,
		ReasoningTokens:  usage.ReasoningTokens,
		CachedTokens:     usage.CachedTokens,
		RunID:            tel.RunID,
		SessionID:        tel.SessionID,
		CallID:           tel.CallID,
		FirstTurn:        tel.FirstTurn,
		TitlePrompt:      tel.TitlePrompt,
		RunSettlement:    tel.RunSettlement,
		Traceparent:      tel.Traceparent,
		InputText:        tel.InputText,
		ToolCalls:        toolCalls,
		ToolResults:      tel.ToolResults,
		OutputText:       tel.OutputText,
		ReasoningText:    tel.ReasoningText,
		FinishReason:     tel.FinishReason,
		CreatedAt:        start.UTC(),
		EndedAt:          time.Now().UTC(),
		PhotonState:      photonStateForTelemetry(tel.RunID),
		Error:            errStr,
	}
}

// applyTimingSplit stamps the stage timings and their derived verdict onto a row
// during the failure path, where the scope still holds the marks.
func (sc *requestScope) applyTimingSplit(entry *RequestLogEntry) {
	if sc == nil || entry == nil {
		return
	}
	routerMs, upstreamWaitMs, firstByteMs := sc.timingSplit()
	entry.RouterMs = routerMs
	entry.UpstreamWaitMs = upstreamWaitMs
	entry.FirstByteMs = firstByteMs
	entry.DelayCause = delayCause(sc, entry.Status, entry.DurationMs)
}

// photonStateForTelemetry marks generation rows as awaiting cost resolution, so
// "pending" is distinguishable from "unknown" and from a genuine zero.
func photonStateForTelemetry(runID string) string {
	if strings.TrimSpace(runID) == "" {
		return ""
	}
	return store.PhotonStatePending
}

// executionRunID returns the runId actually sent upstream: callers that provide
// their own x-scix-execution keep their IDs, so the persisted runId must match the
// header rather than the router's default.
func executionRunID(header, fallback string) string {
	runID, _, _ := executionIDs(header, fallback)
	return runID
}

// executionIDs returns the identifiers actually sent upstream. Callers that
// supply their own x-scix-execution keep their values, so persisted telemetry and
// the settling call must both use the header rather than the router default.
func executionIDs(header, fallbackRunID string) (runID, sessionID, callID string) {
	if payload, ok := bohrium.ParseSciXExecutionHeader(header); ok {
		runID = strings.TrimSpace(payload.RootRunID)
		if runID == "" {
			runID = strings.TrimSpace(payload.RunID)
		}
		sessionID = strings.TrimSpace(payload.SessionID)
		if sessionID == "" {
			sessionID = strings.TrimSpace(payload.RootSessionID)
		}
		callID = strings.TrimSpace(payload.CallID)
	}
	if runID == "" {
		runID = strings.TrimSpace(fallbackRunID)
	}
	return runID, sessionID, callID
}

// executionContextMeta reads the purpose and storeId carried on the outbound
// x-scix-execution header so single-span LLM traces mirror the wire metadata.
func executionContextMeta(header string) (purpose, storeID string) {
	if payload, ok := bohrium.ParseSciXExecutionHeader(header); ok {
		return strings.TrimSpace(payload.Purpose), strings.TrimSpace(payload.StoreID)
	}
	return "", ""
}

// effectivePreflightMode labels how admission was handled for one upstream call.
// "preflight" means this call opened a turn and was admitted, "turn_skip" means it
// continued a turn that was already admitted, and "disabled" means the switch is off.
func (g *Gateway) effectivePreflightMode(continuedTurn bool) string {
	if g.cfg == nil || !g.cfg.Get().Gateway.PreflightMode {
		return "disabled"
	}
	if continuedTurn {
		return "turn_skip"
	}
	return "preflight"
}

func modelUsageMultiplier(m bohrium.SciXModel) float64 {
	if m.Presentation != nil && m.Presentation.UsageMultiplier > 0 {
		return m.Presentation.UsageMultiplier
	}
	return 1
}

func resolveRecordedReasoningEffort(requested string, model bohrium.SciXModel, payloadMap map[string]any) string {
	if payloadMap != nil {
		if s, ok := payloadMap["reasoning_effort"].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
		if rm, ok := payloadMap["reasoning"].(map[string]any); ok {
			if s, ok := rm["effort"].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	req := strings.ToLower(strings.TrimSpace(requested))
	if req == "none" || req == "off" {
		return req
	}
	if req != "" {
		if c := model.ClampReasoningEffort(req); c != "" {
			return c
		}
		return req
	}
	return strings.TrimSpace(model.ReasoningEffort)
}

func extractClientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		if idx := strings.IndexByte(xff, ','); idx >= 0 {
			xff = xff[:idx]
		}
		if ip := strings.TrimSpace(xff); ip != "" {
			return ip
		}
	}
	if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
		return xri
	}
	if host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr)); err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func extractUpstreamRequestID(resp *http.Response) string {
	if resp == nil {
		return ""
	}
	for _, h := range []string{"X-Request-Id", "Openai-Request-Id", "X-Litellm-Call-Id"} {
		if v := strings.TrimSpace(resp.Header.Get(h)); v != "" {
			return v
		}
	}
	return ""
}

func contentHasVision(content any) bool {
	parts, ok := content.([]any)
	if !ok {
		return false
	}
	for _, p := range parts {
		pm, ok := p.(map[string]any)
		if !ok {
			continue
		}
		typ := strings.ToLower(strings.TrimSpace(fmt.Sprint(pm["type"])))
		if typ == "image_url" || typ == "input_image" || typ == "image" {
			return true
		}
	}
	return false
}

func chatHasVision(req *ChatCompletionRequest) bool {
	if req == nil {
		return false
	}
	for _, m := range req.Messages {
		if contentHasVision(m.Content) {
			return true
		}
	}
	return false
}

func responsesHasVision(items []map[string]any) bool {
	for _, it := range items {
		typ := strings.ToLower(strings.TrimSpace(fmt.Sprint(it["type"])))
		if typ == "input_image" || typ == "image_url" || typ == "image" {
			return true
		}
		if contentHasVision(it["content"]) {
			return true
		}
	}
	return false
}
