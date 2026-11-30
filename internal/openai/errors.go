package openai

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
)

// Client-facing OpenAI-compatible error messages.
// All upstream URLs, IPs, ports, service/brand names (e.g. Bohrium/SciX/Sigma/LiteLLM),
// and raw upstream payloads are stripped before reaching /v1/* callers and retained only
// in internal server logs and gateway_usage_logs.
const (
	publicMsgCatalogUnavailable  = "Model catalog is temporarily unavailable; please retry shortly."
	publicMsgAccountExpired      = "Upstream account credentials have expired; please retry shortly."
	publicMsgInsufficientBalance = "Insufficient account balance to complete this request."
	publicMsgBillingUnavailable  = "Upstream billing check is temporarily unavailable; please retry shortly."
	publicMsgUpstreamTransport   = "Upstream model service connection failed; please retry shortly."
	publicMsgStreamInterrupted   = "Upstream response stream was interrupted; please retry shortly."
	publicMsgInvalidUpstreamResp = "Upstream model service returned an invalid response; please retry shortly."
	publicMsgMarshalError        = "Failed to prepare request payload."
	publicMsgStoreError          = "Internal storage error."
	publicMsgRoutingError        = "Service is temporarily unable to route the request."
	publicMsgEmptyPool           = "No active accounts are configured in the routing pool."
	publicMsgNoHealthyPool       = "No healthy accounts are currently available in the routing pool."
	publicMsgAccountUnavailable  = "No authenticated upstream account is currently available."
)

// containsAny reports whether s contains any of the needles.
func containsAny(s string, needles ...string) bool {
	for _, n := range needles {
		if strings.Contains(s, n) {
			return true
		}
	}
	return false
}

// inbandUpstreamError marks a failure the upstream reported inside a 200 stream
// (an `error` chunk or a response.failed event) rather than as an HTTP status.
type inbandUpstreamError struct{ detail string }

func (e *inbandUpstreamError) Error() string { return "upstream error event: " + e.detail }

func newInbandUpstreamError(detail string) error {
	return &inbandUpstreamError{detail: strings.TrimSpace(detail)}
}

// classifyUpstreamError converts a non-2xx upstream response into a classified
// gateway error. Origin and stage come from errRegistry, so the failure is
// labelled "upstream" no matter which handler observes it.
func classifyUpstreamError(status int, body []byte) *GatewayError {
	rawDetail := extractUpstreamErrorText(body, status)
	trimmed := strings.TrimSpace(string(body))
	lower := strings.ToLower(trimmed)

	var parsed ErrorEnvelope
	_ = json.Unmarshal(body, &parsed)
	parsedMsg := strings.TrimSpace(parsed.Error.Message)
	combined := lower + " " + strings.ToLower(parsedMsg)

	var e *GatewayError
	switch {
	case status == http.StatusPaymentRequired ||
		strings.Contains(combined, "insufficient_balance") ||
		strings.Contains(trimmed, "BILLING_PHOTON_NOT_ENOUGH") ||
		strings.Contains(parsedMsg, "BILLING_PHOTON_NOT_ENOUGH"):
		e = newGatewayError("insufficient_balance")

	case (status == http.StatusBadRequest || status == http.StatusRequestEntityTooLarge || status == http.StatusUnprocessableEntity) &&
		containsAny(combined, "context_length_exceeded", "maximum context length", "too many tokens", "prompt is too long", "token limit"):
		e = newGatewayError("context_length_exceeded")

	case (status == http.StatusBadRequest || status == http.StatusForbidden) &&
		containsAny(combined, "content_filter", "content_policy", "content management policy", "content safety"):
		e = newGatewayError("content_policy_violation")

	case status == http.StatusTooManyRequests || strings.Contains(combined, "rate_limit"):
		e = newGatewayError("upstream_rate_limited")

	default:
		switch status {
		case http.StatusUnauthorized:
			e = newGatewayError("upstream_auth_error")
		case http.StatusForbidden:
			e = newGatewayError("upstream_forbidden")
		case http.StatusNotFound:
			e = newGatewayError("not_found")
		case http.StatusRequestEntityTooLarge:
			e = newGatewayError("upstream_payload_too_large")
		case http.StatusBadRequest, http.StatusUnprocessableEntity:
			// Preserve 422 so callers that distinguish it keep working.
			e = newGatewayError("upstream_invalid_request").WithStatus(status)
		case http.StatusRequestTimeout, http.StatusGatewayTimeout:
			e = newGatewayError("upstream_timeout")
		case http.StatusServiceUnavailable:
			e = newGatewayError("upstream_unavailable")
		default:
			e = newGatewayError("upstream_error")
		}
	}

	var codeStr string
	switch c := parsed.Error.Code.(type) {
	case string:
		codeStr = strings.TrimSpace(c)
	case nil:
	default:
		codeStr = strings.TrimSpace(strings.Trim(strings.TrimSpace(toStringValue(c)), `"`))
	}
	e.Detail = rawDetail
	e.WithUpstream(UpstreamFailure{
		Status: status,
		Type:   strings.TrimSpace(parsed.Error.Type),
		Code:   codeStr,
		Detail: rawDetail,
	})
	return e
}

func toStringValue(v any) string {
	if b, err := json.Marshal(v); err == nil {
		return string(b)
	}
	return ""
}

// publicUpstreamMessage returns an upstream message only when it carries no
// errorDetailMap renders an error detail as a JSON object for SSE payloads.
func errorDetailMap(d ErrorDetail) map[string]any {
	m := map[string]any{
		"type":    d.Type,
		"code":    d.Code,
		"message": d.Message,
		"param":   d.Param,
		"origin":  d.Origin,
		"stage":   d.Stage,
	}
	if d.RequestID != "" {
		m["request_id"] = d.RequestID
	}
	if d.UpstreamStatus != 0 {
		m["upstream_status"] = d.UpstreamStatus
	}
	return m
}

// sanitizeStreamErrorDetailMap converts an inline upstream error object into the
// client-facing error detail, keeping the classified origin visible mid-stream.
func sanitizeStreamErrorDetailMap(rawErr any) (map[string]any, string) {
	b, _ := json.Marshal(ErrorEnvelope{Error: ErrorDetail{Message: ""}})
	if rawErr != nil {
		b, _ = json.Marshal(map[string]any{"error": rawErr})
	}
	c := classifyUpstreamError(http.StatusBadGateway, b)
	detail := c.publicDetail()
	return map[string]any{
		"type":            detail.Type,
		"code":            detail.Code,
		"message":         detail.Message,
		"param":           nil,
		"origin":          detail.Origin,
		"stage":           detail.Stage,
		"upstream_status": detail.UpstreamStatus,
	}, c.Detail
}

// marshalErrorEnvelopeBytes renders a classified error as an OpenAI envelope.
func marshalErrorEnvelopeBytes(e *GatewayError) []byte {
	if e == nil {
		e = newGatewayError("internal_error")
	}
	b, _ := json.Marshal(ErrorEnvelope{Error: e.publicDetail()})
	return b
}

// parseInlineChatError recognizes a chat-completions body that carries only an
// error object instead of choices.
func parseInlineChatError(data string) (*GatewayError, bool) {
	var probe struct {
		Choices []json.RawMessage `json:"choices"`
		Error   json.RawMessage   `json:"error"`
	}
	if json.Unmarshal([]byte(data), &probe) != nil {
		return nil, false
	}
	errRaw := strings.TrimSpace(string(probe.Error))
	if errRaw == "" || errRaw == "null" || len(probe.Choices) > 0 {
		return nil, false
	}
	return classifyUpstreamError(http.StatusBadGateway, []byte(data)), true
}

// extractUpstreamErrorText returns the human-readable upstream reason used in
// internal logs.
func extractUpstreamErrorText(body []byte, status int) string {
	var parsed ErrorEnvelope
	if json.Unmarshal(body, &parsed) == nil && parsed.Error.Message != "" {
		return parsed.Error.Message
	}
	s := strings.TrimSpace(string(body))
	if s == "" {
		return upstreamStatusText(status)
	}
	if len(s) > 240 {
		return s[:240] + "..."
	}
	return s
}

func upstreamStatusText(status int) string {
	return "upstream returned HTTP " + strconv.Itoa(status)
}
