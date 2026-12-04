package openai

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/store"
)

// runPreflightIfEnabled performs the upstream billing admission check. A nil
// return means the request may proceed; a non-nil error is classified with
// origin "upstream" and stage "preflight".
func (g *Gateway) runPreflightIfEnabled(ctx context.Context, cli *bohrium.Client, modelID, traceparent string) *GatewayError {
	if g.cfg == nil || !g.cfg.Get().Gateway.PreflightMode {
		return nil
	}
	allowed, reason, err := cli.SciXBillingPreflight(ctx, modelID, traceparent)
	if err != nil {
		if errors.Is(err, bohrium.ErrSciXUnauthorized) || isAuthErrorText(err.Error()) {
			return newGatewayError("account_expired").
				WithDetail("billing preflight unauthorized: " + err.Error()).
				WithUpstream(UpstreamFailure{Status: http.StatusUnauthorized, Detail: err.Error()})
		}
		return newGatewayError("billing_unavailable").
			WithDetail("billing admission unavailable: " + err.Error())
	}
	if !allowed {
		if reason == "" {
			reason = "[insufficient_balance] Insufficient balance"
		}
		return newGatewayError("insufficient_balance").
			WithDetail(reason).
			WithUpstream(UpstreamFailure{Status: http.StatusPaymentRequired, Code: "insufficient_balance", Detail: reason})
	}
	return nil
}

// eAccountExpired promotes an upstream rejection to the account-expiry error
// while keeping the upstream diagnostics attached.
func eAccountExpired(up *GatewayError) *GatewayError {
	e := newGatewayError("account_expired")
	if up != nil {
		e.Detail = up.DetailText()
		if up.Upstream != nil {
			copied := *up.Upstream
			e.Upstream = &copied
		}
	}
	return e
}

// eInsufficientBalance promotes an upstream rejection to a photon-quota error.
func eInsufficientBalance(up *GatewayError) *GatewayError {
	e := newGatewayError("insufficient_balance")
	if up != nil {
		e.Detail = up.DetailText()
		if up.Upstream != nil {
			copied := *up.Upstream
			e.Upstream = &copied
		} else {
			e.Upstream = &UpstreamFailure{Status: http.StatusPaymentRequired}
		}
	}
	return e
}

// committedFormat picks the writer shape after headers may already be sent.
func committedFormat(committed, stream bool) failFormat {
	if !committed {
		return failJSON
	}
	if stream {
		return failChatSSE
	}
	return failCommittedJSON
}

// committedOrFreshJSON picks the writer shape for buffered JSON bodies.
func committedOrFreshJSON(committed bool) failFormat {
	if committed {
		return failCommittedJSON
	}
	return failJSON
}

// classifiedFailure returns the registry row a typed failure carries. A failure
// raised deep inside a spliced stream travels as an error value, and only this
// extraction keeps the caller's envelope, the usage row, and the process log on
// the same origin, stage, and code.
func classifiedFailure(err error) *GatewayError {
	var e *GatewayError
	if errors.As(err, &e) {
		return e
	}
	return nil
}

// streamFailure classifies a mid-stream read/aggregation failure.
func streamFailure(ctx context.Context, err error) *GatewayError {
	if ctx != nil && ctx.Err() != nil {
		return newGatewayError("client_disconnected").WithDetail(ctx.Err().Error())
	}
	if e := classifiedFailure(err); e != nil {
		return e
	}
	var inband *inbandUpstreamError
	if errors.As(err, &inband) {
		return newGatewayError("upstream_error").WithDetail(inband.detail)
	}
	msg := "stream interrupted"
	if err != nil {
		msg = err.Error()
	}
	return newGatewayError("upstream_read_error").WithDetail(msg)
}

// responseFailure classifies a buffered-response failure. A caller that already
// disconnected outranks the upstream symptom: recording it as 502 would blame
// the model service for a client-side cancellation.
func responseFailure(ctx context.Context, code string, err error) *GatewayError {
	if ctx != nil && ctx.Err() != nil {
		return newGatewayError("client_disconnected").WithDetail(ctx.Err().Error())
	}
	if e := classifiedFailure(err); e != nil {
		return e
	}
	var inband *inbandUpstreamError
	if errors.As(err, &inband) {
		return newGatewayError("upstream_error").WithDetail(inband.detail)
	}
	e := newGatewayError(code)
	if err != nil {
		e.WithDetail(err.Error())
	}
	return e
}

// classifyTransportError distinguishes DNS, TLS, timeout, and generic
// connection failures so the log names the actual fault.
func classifyTransportError(err error) *GatewayError {
	if err == nil {
		return newGatewayError("upstream_transport_error")
	}
	var dnsErr *net.DNSError
	switch {
	case errors.As(err, &dnsErr):
		return newGatewayError("upstream_dns_error").WithDetail(err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return newGatewayError("upstream_timeout").WithDetail(err.Error())
	}
	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "tls") || strings.Contains(lower, "certificate"):
		return newGatewayError("upstream_tls_error").WithDetail(err.Error())
	case strings.Contains(lower, "timeout") || strings.Contains(lower, "timed out"):
		return newGatewayError("upstream_timeout").WithDetail(err.Error())
	}
	return newGatewayError("upstream_transport_error").WithDetail(err.Error())
}

// normalizeRequestError classifies a request-normalization failure: typed
// validators keep their specific code, everything else is a translation fault.
func normalizeRequestError(err error) *GatewayError {
	if err == nil {
		return newGatewayError("protocol_translation_failed")
	}
	var validation *requestValidationError
	if errors.As(err, &validation) {
		e := newGatewayError(validation.code)
		e.WithDetail(validation.msg).WithParam(validation.param)
		if validation.msg != "" {
			e.WithMessage(validation.msg)
		}
		return e
	}
	// Unexpected translator faults keep the registry wording on the wire; the raw
	// Go error stays in the internal detail field.
	return newGatewayError("protocol_translation_failed").WithDetail(err.Error())
}

func (g *Gateway) markAccountInsufficient(accountID, reason string) {
	coolUntil := time.Now().UTC().Add(30 * time.Minute)
	_ = g.mgr.Store().UpdateAccountHealth(accountID, "insufficient", reason, coolUntil)
	go func(id string) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, _ = g.mgr.RefreshAccountBalance(ctx, id)
	}(accountID)
}

func (g *Gateway) markAccountExpired(accountID, reason string) {
	_ = g.mgr.Store().UpdateAccountHealth(accountID, "expired", reason, time.Time{})
}

// poolRouteError classifies a router admission failure. These are decisions of
// the gateway itself, never of the caller or the upstream model service.
func poolRouteError(err error) *GatewayError {
	switch {
	case errors.Is(err, ErrEmptyPool):
		return newGatewayError("empty_pool")
	case errors.Is(err, ErrNoHealthyPoolAccount):
		return newGatewayError("no_healthy_pool_accounts")
	case errors.Is(err, bohrium.ErrBohriumNotLoggedIn):
		return newGatewayError("account_unavailable")
	}
	e := newGatewayError("routing_error")
	if err != nil {
		e.WithDetail(err.Error())
	}
	return e
}

func shouldFailoverUpstreamStatus(status int, body []byte) bool {
	if status == http.StatusUnauthorized || status == http.StatusPaymentRequired {
		return true
	}
	lower := strings.ToLower(string(body))
	return strings.Contains(lower, "insufficient_balance") || strings.Contains(string(body), "BILLING_PHOTON_NOT_ENOUGH")
}

func isAuthErrorText(msg string) bool {
	l := strings.ToLower(msg)
	return strings.Contains(l, "http 401") || strings.Contains(l, "unauthorized") || strings.Contains(l, "not logged in")
}

func isChatToolContinuation(req *ChatCompletionRequest) bool {
	if req == nil || len(req.Messages) == 0 {
		return false
	}
	lastRole := strings.ToLower(strings.TrimSpace(req.Messages[len(req.Messages)-1].Role))
	return lastRole == "tool" || lastRole == "function"
}

func isResponsesToolContinuation(turnItems []map[string]any) bool {
	if len(turnItems) == 0 {
		return false
	}
	typ, _ := turnItems[len(turnItems)-1]["type"].(string)
	return typ == "function_call_output" || typ == "custom_tool_call_output"
}

// scixSessionNew records the session id and reports whether it is new to us.
func (g *Gateway) scixSessionNew(ctx context.Context, accountID, sessionID string) (bool, error) {
	if g == nil || g.mgr == nil || g.mgr.Store() == nil {
		return false, nil
	}
	return g.mgr.Store().MarkSciXSession(store.ScopedSciXSessionID(apiKeyScopeFromCtx(ctx), accountID, sessionID))
}

func (g *Gateway) sciMasterPromptEnabled() bool {
	if g.cfg == nil {
		return true
	}
	return g.cfg.Get().Gateway.SciMasterPrompt
}

func extractExplicitSessionKey(r *http.Request, promptCacheKey string) string {
	if sid := strings.TrimSpace(r.Header.Get("x-session-id")); sid != "" {
		return "hdr:" + sid
	}
	if p, ok := bohrium.ParseSciXExecutionHeader(r.Header.Get(bohrium.SciXExecutionHeader)); ok {
		if p.RootSessionID != "" {
			return "scix:" + p.RootSessionID
		}
		if p.SessionID != "" {
			return "scix:" + p.SessionID
		}
	}
	if k := strings.TrimSpace(promptCacheKey); k != "" {
		return "pck:" + k
	}
	return ""
}

func computeChatSessionHash(r *http.Request, req *ChatCompletionRequest) string {
	apiScope := apiKeyScopeFromCtx(r.Context())
	explicit := extractExplicitSessionKey(r, req.PromptCacheKey)
	var firstSys, firstUser string
	for _, m := range req.Messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if (role == "system" || role == "developer") && firstSys == "" {
			firstSys = strings.TrimSpace(flattenContentToText(m.Content))
		}
		if role == "user" && firstUser == "" {
			firstUser = strings.TrimSpace(flattenContentToText(m.Content))
			break
		}
	}
	return ComputeSessionHash(apiScope, explicit, firstSys, firstUser, req.User)
}

func computeResponsesSessionHash(r *http.Request, req *ResponsesRequest, allItems []map[string]any, prevRootID, prevSessionHash string) string {
	if strings.TrimSpace(prevSessionHash) != "" {
		return strings.TrimSpace(prevSessionHash)
	}
	apiScope := apiKeyScopeFromCtx(r.Context())
	explicit := extractExplicitSessionKey(r, req.PromptCacheKey)
	if explicit == "" && strings.TrimSpace(prevRootID) != "" {
		explicit = "resp-chain:" + strings.TrimSpace(prevRootID)
	}
	var firstSys, firstUser string
	if req.Instructions != nil {
		firstSys = strings.TrimSpace(*req.Instructions)
	}
	for _, it := range allItems {
		typ, _ := it["type"].(string)
		role, _ := it["role"].(string)
		if (typ == "message" || typ == "") && strings.EqualFold(role, "user") {
			if txt := strings.TrimSpace(flattenContentToText(it["content"])); txt != "" {
				firstUser = txt
				break
			}
		}
	}
	return ComputeSessionHash(apiScope, explicit, firstSys, firstUser, req.User)
}

func lastChatToolCallID(req *ChatCompletionRequest) string {
	if req == nil || len(req.Messages) == 0 {
		return ""
	}
	last := req.Messages[len(req.Messages)-1]
	role := strings.ToLower(strings.TrimSpace(last.Role))
	if role == "tool" || role == "function" {
		if last.ToolCallID != "" {
			return last.ToolCallID
		}
		if last.Name != "" {
			return "call_" + last.Name
		}
	}
	return ""
}

func lastResponsesToolCallID(turnItems []map[string]any) string {
	for i := len(turnItems) - 1; i >= 0; i-- {
		typ, _ := turnItems[i]["type"].(string)
		if typ != "function_call_output" && typ != "custom_tool_call_output" {
			continue
		}
		if cid, _ := turnItems[i]["call_id"].(string); cid != "" {
			return cid
		}
	}
	return ""
}
