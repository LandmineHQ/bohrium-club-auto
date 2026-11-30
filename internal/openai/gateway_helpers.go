package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/store"
)

func (g *Gateway) runPreflightIfEnabled(ctx context.Context, cli *bohrium.Client, modelID, traceparent string) (status int, errType, code, publicMsg, rawDetail string, ok bool) {
	if g.cfg == nil || !g.cfg.Get().Gateway.PreflightMode {
		return 0, "", "", "", "", true
	}
	allowed, reason, err := cli.SciXBillingPreflight(ctx, modelID, traceparent)
	if err != nil {
		if errors.Is(err, bohrium.ErrSciXUnauthorized) || isAuthErrorText(err.Error()) {
			return http.StatusUnauthorized, "authentication_error", "account_expired", publicMsgAccountExpired, "Billing preflight unauthorized: " + err.Error(), false
		}
		return http.StatusBadGateway, "upstream_error", "billing_unavailable", publicMsgBillingUnavailable, "Billing admission unavailable: " + err.Error(), false
	}
	if !allowed {
		if reason == "" {
			reason = "[insufficient_balance] Insufficient balance"
		}
		return http.StatusPaymentRequired, "insufficient_quota", "insufficient_balance", publicMsgInsufficientBalance, reason, false
	}
	return 0, "", "", "", "", true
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

func writePoolRouteError(w http.ResponseWriter, err error) int {
	if errors.Is(err, ErrEmptyPool) {
		WriteError(w, http.StatusServiceUnavailable, "service_unavailable", "empty_pool", publicMsgEmptyPool)
		return http.StatusServiceUnavailable
	}
	if errors.Is(err, ErrNoHealthyPoolAccount) {
		WriteError(w, http.StatusServiceUnavailable, "service_unavailable", "no_healthy_pool_accounts", publicMsgNoHealthyPool)
		return http.StatusServiceUnavailable
	}
	if errors.Is(err, bohrium.ErrBohriumNotLoggedIn) {
		WriteError(w, http.StatusServiceUnavailable, "authentication_error", "account_unavailable", publicMsgAccountUnavailable)
		return http.StatusServiceUnavailable
	}
	WriteError(w, http.StatusBadGateway, "upstream_error", "routing_error", publicMsgRoutingError)
	return http.StatusBadGateway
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

func extractUpstreamErrorText(body []byte, status int) string {
	var parsed ErrorEnvelope
	if json.Unmarshal(body, &parsed) == nil && parsed.Error.Message != "" {
		return parsed.Error.Message
	}
	s := strings.TrimSpace(string(body))
	if s == "" {
		return fmt.Sprintf("upstream returned HTTP %d", status)
	}
	if len(s) > 240 {
		return s[:240] + "..."
	}
	return s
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
	return typ == "function_call_output"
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
		if typ, _ := turnItems[i]["type"].(string); typ == "function_call_output" {
			if cid, _ := turnItems[i]["call_id"].(string); cid != "" {
				return cid
			}
		}
	}
	return ""
}
