package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/store"
)

const (
	maxRequestBodyBytes       = 32 * 1024 * 1024 // 32 MiB to accommodate multimodal base64 images
	maxFailoverAttempts       = 3
	statusClientClosedRequest = 499 // Nginx / OpenResty convention for caller/CDN disconnects
)

type ctxKey string

const (
	ctxKeyExplicitAccount ctxKey = "bohrium_explicit_account_id"
	ctxKeyAPIKeyID        ctxKey = "bohrium_api_key_id"
	ctxKeyAPIKeyName      ctxKey = "bohrium_api_key_name"
)

// WithExplicitAccountID attaches an internal-only account override (used by Admin Playground).
// External /v1/* callers cannot set this context value and always use the weighted OpenAI routing pool.
func WithExplicitAccountID(ctx context.Context, accountID string) context.Context {
	return context.WithValue(ctx, ctxKeyExplicitAccount, strings.TrimSpace(accountID))
}

// WithCallerKeyIdentity overrides the API key identity recorded in analytics (used by Admin Playground).
func WithCallerKeyIdentity(ctx context.Context, keyID, keyName string) context.Context {
	ctx = context.WithValue(ctx, ctxKeyAPIKeyID, strings.TrimSpace(keyID))
	return context.WithValue(ctx, ctxKeyAPIKeyName, strings.TrimSpace(keyName))
}

func explicitAccountFromCtx(ctx context.Context) string {
	if v, ok := ctx.Value(ctxKeyExplicitAccount).(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func apiKeyScopeFromCtx(ctx context.Context) string {
	if v, ok := ctx.Value(ctxKeyAPIKeyID).(string); ok && strings.TrimSpace(v) != "" {
		return v
	}
	return "default"
}

func apiKeyIdentityFromCtx(ctx context.Context) (string, string) {
	id := apiKeyScopeFromCtx(ctx)
	name := ""
	if v, ok := ctx.Value(ctxKeyAPIKeyName).(string); ok {
		name = strings.TrimSpace(v)
	}
	if name == "" {
		name = id
	}
	return id, name
}

// Gateway exposes full OpenAI-compatible /v1/models, /v1/user/balance, /v1/chat/completions, and /v1/responses endpoints
// backed by a multi-account weighted-balance routing pool over Bohrium desktop client's native Sigma LLM protocol.
type Gateway struct {
	cfg                          *config.Manager
	mgr                          *bohrium.Manager
	router                       *PoolRouter
	respDir                      *ResponseStore
	keyLimiter                   *keyRateLimiter
	photon                       *photonTracker
	keepaliveNanos               atomic.Int64
	preHeaderKeepaliveDelayNanos atomic.Int64
}

// NewGateway constructs a multi-account OpenAI-compatible Bohrium gateway.
func NewGateway(cfg *config.Manager, mgr *bohrium.Manager) *Gateway {
	gw := &Gateway{
		cfg:        cfg,
		mgr:        mgr,
		router:     NewPoolRouter(mgr),
		respDir:    OpenResponseStore(mgr.Store()),
		keyLimiter: newKeyRateLimiter(),
		photon:     newPhotonTracker(mgr, cfg),
	}
	gw.respDir.onRecorded = gw.photon.Track
	gw.photon.ResumePending()
	gw.keepaliveNanos.Store(int64(defaultKeepaliveInterval))
	gw.preHeaderKeepaliveDelayNanos.Store(int64(defaultPreHeaderKeepaliveDelay))
	return gw
}

// Close stops background billing, mirroring and trace work before the store closes.
func (g *Gateway) Close() {
	if g != nil {
		g.photon.Stop()
	}
}

// SetKeepaliveInterval overrides the periodic SSE / non-stream keepalive interval (used in tests).
func (g *Gateway) SetKeepaliveInterval(d time.Duration) {
	g.keepaliveNanos.Store(int64(d))
}

func (g *Gateway) keepaliveInterval() time.Duration {
	return time.Duration(g.keepaliveNanos.Load())
}

// SetPreHeaderKeepaliveDelay overrides the delay before emitting pre-header keepalive (used in tests).
func (g *Gateway) SetPreHeaderKeepaliveDelay(d time.Duration) {
	g.preHeaderKeepaliveDelayNanos.Store(int64(d))
}

func (g *Gateway) preHeaderKeepaliveDelay() time.Duration {
	return time.Duration(g.preHeaderKeepaliveDelayNanos.Load())
}

func classifyStreamErrorStatus(ctx context.Context) int {
	if ctx != nil && ctx.Err() != nil {
		return statusClientClosedRequest
	}
	return http.StatusBadGateway
}

// Router returns the underlying multi-account PoolRouter.
func (g *Gateway) Router() *PoolRouter {
	return g.router
}

// RegisterRoutes mounts all OpenAI /v1/* endpoints onto mux.
func (g *Gateway) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("OPTIONS /v1/", g.handleCORS)
	mux.HandleFunc("GET /v1/models", g.withMiddleware(g.handleListModels))
	mux.HandleFunc("GET /v1/models/{id...}", g.withMiddleware(g.handleGetModel))
	mux.HandleFunc("GET /v1/user/balance", g.withMiddleware(g.handleGetUserBalance))
	mux.HandleFunc("POST /v1/chat/completions", g.withMiddleware(g.handleChatCompletions))
	mux.HandleFunc("POST /v1/responses", g.withMiddleware(g.handleCreateResponse))
	mux.HandleFunc("POST /v1/images/generations", g.withMiddleware(g.handleImageGenerations))
	mux.HandleFunc("POST /v1/search", g.withMiddleware(g.handleSearch))
	mux.HandleFunc("GET /v1/responses/{id}/input_items", g.withMiddleware(g.handleGetResponseInputItems))
	mux.HandleFunc("GET /v1/responses/{id}", g.withMiddleware(g.handleGetResponse))
	mux.HandleFunc("DELETE /v1/responses/{id}", g.withMiddleware(g.handleDeleteResponse))
}

// Stats returns live gateway request & token telemetry for the Web Console.
func (g *Gateway) Stats() StatsSnapshot {
	return g.respDir.Stats()
}

// ListCatalog returns the live Bohrium SciX model catalog (for Web Console & admin API).
func (g *Gateway) ListCatalog(ctx context.Context, forceRefresh bool) (*bohrium.SciXModelCatalog, error) {
	cli, _, err := g.router.SelectCatalogClient(true)
	if err != nil {
		return nil, err
	}
	return cli.GetSciXModelCatalog(ctx, forceRefresh)
}

// Preflight runs Bohrium's /billing/preflight admission check for a model using either a specific account or a pooled account.
func (g *Gateway) Preflight(ctx context.Context, accountID, modelID string) (bool, string, string, error) {
	var (
		cli     *bohrium.Client
		accName string
	)
	if strings.TrimSpace(accountID) != "" {
		acc, ok, err := g.mgr.Store().GetAccount(accountID)
		if err != nil || !ok {
			return false, "", "", fmt.Errorf("账号不存在: %s", accountID)
		}
		cli = g.mgr.ForAccount(acc.ID)
		accName = acc.DisplayName()
	} else {
		c, acc, err := g.router.SelectCatalogClient(false)
		if err != nil {
			return false, "", "", err
		}
		cli = c
		if acc != nil {
			accName = acc.DisplayName()
		}
	}
	resolved, _, err := cli.ResolveSciXModel(ctx, modelID)
	if err != nil {
		return false, "", accName, err
	}
	allowed, reason, err := cli.SciXBillingPreflight(ctx, resolved.ID, bohrium.NewTraceparent())
	return allowed, reason, accName, err
}

func (g *Gateway) applyCORS(w http.ResponseWriter) {
	origins := "*"
	if g.cfg != nil {
		if v := strings.TrimSpace(g.cfg.Get().Gateway.CORSOrigins); v != "" {
			origins = v
		}
	}
	w.Header().Set("Access-Control-Allow-Origin", origins)
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, x-api-key, api-key, OpenAI-Beta, x-scix-execution, x-session-id, traceparent, X-Refresh-Models")
	w.Header().Set("Access-Control-Expose-Headers", "x-request-id, openai-request-id, x-bohrium-routing-mode, x-service-call-id, retry-after")
}

func (g *Gateway) handleCORS(w http.ResponseWriter, r *http.Request) {
	g.applyCORS(w)
	w.WriteHeader(http.StatusNoContent)
}

func (g *Gateway) withMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		g.applyCORS(w)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		gwCfg := g.cfg.Get().Gateway
		if !gwCfg.Enabled {
			WriteError(w, http.StatusServiceUnavailable, "service_unavailable", "gateway_disabled", "OpenAI gateway is disabled in configuration")
			return
		}

		keyID, keyName := "", ""
		if existingID, ok := r.Context().Value(ctxKeyAPIKeyID).(string); ok && strings.TrimSpace(existingID) != "" {
			keyID, keyName = apiKeyIdentityFromCtx(r.Context())
		}
		var (
			callerKey    config.APIKey
			hasKeyPolicy bool
		)
		if keyID == "" {
			candidate := extractAPIKey(r)
			matched, authErr := authenticateAPIKey(candidate, gwCfg.APIKeys, time.Now().UTC())
			if authErr != nil {
				WriteError(w, http.StatusUnauthorized, "authentication_error", authErr.code, authErr.message)
				return
			}
			if matched.ID != "" {
				callerKey = matched
				hasKeyPolicy = true
				keyID, keyName = matched.ID, strings.TrimSpace(matched.Name)
				if keyName == "" {
					keyName = matched.ID
				}
			} else if !gwCfg.AllowNoAuth {
				WriteError(w, http.StatusUnauthorized, "authentication_error", "invalid_api_key", "Invalid or missing API key; provide Authorization: Bearer <sk-brm-...>")
				return
			} else {
				keyID, keyName = "public", "无鉴权访问 (Public)"
			}
		}

		ctx := WithCallerKeyIdentity(r.Context(), keyID, keyName)
		if hasKeyPolicy {
			ctx = withCallerKeyPolicy(ctx, callerKey)
			if !g.enforceKeyQuota(w, r, callerKey) {
				return
			}
			decision := g.keyLimiter.acquire(callerKey.ID, callerKey.RateLimit, callerKey.ConcurrencyLimit, time.Now())
			if !decision.allowed {
				if decision.retryAfter > 0 {
					w.Header().Set("Retry-After", strconv.Itoa(decision.retryAfter))
				}
				WriteError(w, http.StatusTooManyRequests, "rate_limit_error", decision.code, decision.message)
				return
			}
			defer decision.release()
		}
		next(w, r.WithContext(ctx))
	}
}

func extractAPIKey(r *http.Request) string {
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		if len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
			return strings.TrimSpace(auth[7:])
		}
		return auth
	}
	if k := strings.TrimSpace(r.Header.Get("x-api-key")); k != "" {
		return k
	}
	if k := strings.TrimSpace(r.Header.Get("api-key")); k != "" {
		return k
	}
	return ""
}

type modelDisabledError struct {
	modelID string
	msg     string
}

func (e *modelDisabledError) Error() string {
	return e.msg
}

type modelNotFoundError struct {
	modelID string
	msg     string
}

func (e *modelNotFoundError) Error() string {
	return e.msg
}

func (g *Gateway) handleResolveModelError(
	ctx context.Context,
	w http.ResponseWriter,
	endpoint string,
	requestedModel string,
	decision *RouteDecision,
	stream bool,
	start time.Time,
	tel reqTelemetry,
	explicitAcc string,
	mErr error,
) (retryAccount bool, status int, errType, errCode, publicMsg, rawErrMsg string) {
	if ctx.Err() != nil {
		g.recordFailure(ctx, endpoint, "", requestedModel, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, stream, statusClientClosedRequest, start, ctx.Err().Error(), tel)
		return false, statusClientClosedRequest, "", "", "", ctx.Err().Error()
	}
	var notAllowedErr *modelNotAllowedError
	if errors.As(mErr, &notAllowedErr) {
		WriteError(w, http.StatusForbidden, "invalid_request_error", "model_not_allowed", notAllowedErr.Error())
		g.recordFailure(ctx, endpoint, "", requestedModel, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, stream, http.StatusForbidden, start, notAllowedErr.Error(), tel)
		return false, http.StatusForbidden, "invalid_request_error", "model_not_allowed", notAllowedErr.Error(), notAllowedErr.Error()
	}
	var disErr *modelDisabledError
	if errors.As(mErr, &disErr) {
		WriteError(w, http.StatusForbidden, "invalid_request_error", "model_disabled", disErr.Error())
		g.recordFailure(ctx, endpoint, "", requestedModel, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, stream, http.StatusForbidden, start, disErr.Error(), tel)
		return false, http.StatusForbidden, "invalid_request_error", "model_disabled", disErr.Error(), disErr.Error()
	}
	var notFoundErr *modelNotFoundError
	if errors.As(mErr, &notFoundErr) {
		WriteError(w, http.StatusBadRequest, "invalid_request_error", "model_not_found", notFoundErr.Error())
		g.recordFailure(ctx, endpoint, "", requestedModel, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, stream, http.StatusBadRequest, start, notFoundErr.Error(), tel)
		return false, http.StatusBadRequest, "invalid_request_error", "model_not_found", notFoundErr.Error(), notFoundErr.Error()
	}
	if isAuthErrorText(mErr.Error()) {
		if explicitAcc == "" {
			g.markAccountExpired(decision.Account.ID, mErr.Error())
			return true, http.StatusServiceUnavailable, "authentication_error", "account_expired", publicMsgAccountExpired, mErr.Error()
		}
		WriteError(w, http.StatusServiceUnavailable, "authentication_error", "account_expired", publicMsgAccountExpired)
		g.recordFailure(ctx, endpoint, "", requestedModel, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, stream, http.StatusServiceUnavailable, start, mErr.Error(), tel)
		return false, http.StatusServiceUnavailable, "authentication_error", "account_expired", publicMsgAccountExpired, mErr.Error()
	}
	WriteError(w, http.StatusBadGateway, "upstream_error", "catalog_unavailable", publicMsgCatalogUnavailable)
	g.recordFailure(ctx, endpoint, "", requestedModel, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, stream, http.StatusBadGateway, start, mErr.Error(), tel)
	return false, http.StatusBadGateway, "upstream_error", "catalog_unavailable", publicMsgCatalogUnavailable, mErr.Error()
}

// IsModelEnabled reports whether m is active on the OpenAI-compatible gateway.
func (g *Gateway) IsModelEnabled(m bohrium.SciXModel) bool {
	if g.cfg == nil {
		return m.DefaultGatewayEnabled()
	}
	return g.cfg.Get().Gateway.IsModelEnabled(m.ID, m.DefaultGatewayEnabled())
}

func normalizeUniqueStrings(values []string, lower bool) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, raw := range values {
		v := strings.TrimSpace(raw)
		if lower {
			v = strings.ToLower(v)
		}
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

func resolveModelDisplayMetadata(m bohrium.SciXModel) (name, description string) {
	if m.Presentation != nil {
		if n := strings.TrimSpace(m.Presentation.Name); n != "" {
			name = n
		}
		description = strings.TrimSpace(m.Presentation.Description)
	}
	if name == "" {
		name = strings.TrimSpace(m.Name)
	}
	if name == "" {
		name = m.ID
	}
	return name, description
}

func toOpenAIModel(m bohrium.SciXModel) OpenAIModel {
	obj := strings.TrimSpace(m.Object)
	if obj == "" {
		obj = "model"
	}
	ownedBy := strings.TrimSpace(m.OwnedBy)
	if ownedBy == "" {
		ownedBy = "sigma"
	}

	displayName, description := resolveModelDisplayMetadata(m)
	ctxWin := max(0, m.ContextWindow)
	maxOut := max(0, m.MaxOutputTokens)

	inputMods := normalizeUniqueStrings(m.Input, true)
	if len(inputMods) == 0 {
		inputMods = []string{"text"}
	}

	supportedParams := []string{
		"temperature",
		"top_p",
		"max_tokens",
		"max_completion_tokens",
		"stop",
		"presence_penalty",
		"frequency_penalty",
		"seed",
		"logprobs",
		"top_logprobs",
		"logit_bias",
		"response_format",
		"structured_outputs",
		"tools",
		"tool_choice",
		"parallel_tool_calls",
	}

	out := OpenAIModel{
		ID:              m.ID,
		Object:          obj,
		Created:         m.Created,
		OwnedBy:         ownedBy,
		Name:            displayName,
		DisplayName:     displayName,
		Description:     description,
		ContextWindow:   ctxWin,
		ContextLength:   ctxWin,
		MaxModelLen:     ctxWin,
		MaxInputTokens:  ctxWin,
		MaxOutputTokens: maxOut,
		MaxTokens:       maxOut,
		Input:           append([]string(nil), inputMods...),
		Architecture: &OpenAIModelArchitecture{
			Modality:         strings.Join(inputMods, "+") + "->text",
			InputModalities:  append([]string(nil), inputMods...),
			OutputModalities: []string{"text"},
		},
		SupportedEndpointTypes: []string{"openai", "openai-response"},
	}

	if ctxWin > 0 || maxOut > 0 {
		out.Limit = &OpenAIModelLimit{
			Context: ctxWin,
			Output:  maxOut,
		}
		out.TopProvider = &OpenAIModelTopProvider{
			ContextLength:       ctxWin,
			MaxCompletionTokens: maxOut,
			IsModerated:         false,
		}
	}

	if m.SupportsReasoning() {
		supportedParams = append(supportedParams, "reasoning", "reasoning_effort", "include_reasoning")
		defaultEffort := strings.TrimSpace(m.ReasoningEffort)
		efforts := normalizeUniqueStrings(m.ReasoningEfforts, false)
		if len(efforts) == 0 && defaultEffort != "" {
			efforts = []string{defaultEffort}
		}
		out.ReasoningEffort = defaultEffort
		out.ReasoningEfforts = append([]string(nil), efforts...)
		out.Thinking = &OpenAIModelThinking{
			Supported: true,
			Levels:    append([]string(nil), efforts...),
			Default:   defaultEffort,
		}
	}
	out.SupportedParameters = supportedParams

	return out
}

// BuildOpenAIModelList returns the unrestricted administrative model list.
// External handlers use BuildOpenAIModelListForKey to apply the caller's scope.
func (g *Gateway) BuildOpenAIModelList(cat *bohrium.SciXModelCatalog) OpenAIModelList {
	return g.BuildOpenAIModelListForKey(context.Background(), cat)
}

// BuildOpenAIModelListForKey returns only models enabled globally and allowed
// by the authenticated key's optional allowlist.
func (g *Gateway) BuildOpenAIModelListForKey(ctx context.Context, cat *bohrium.SciXModelCatalog) OpenAIModelList {
	list := OpenAIModelList{
		Object: "list",
		Data:   []OpenAIModel{},
	}
	if cat == nil {
		return list
	}
	for _, m := range cat.Data {
		if !g.IsModelEnabled(m) || !keyAllowsModel(ctx, m.ID) {
			continue
		}
		list.Data = append(list.Data, toOpenAIModel(m))
	}
	return list
}

func (g *Gateway) resolveEnabledModel(ctx context.Context, cli *bohrium.Client, requested string) (bohrium.SciXModel, *bohrium.SciXModelCatalog, error) {
	req := strings.TrimSpace(requested)
	cat, err := cli.GetSciXModelCatalog(ctx, false)
	if err != nil {
		return bohrium.SciXModel{}, nil, err
	}

	if req == "" {
		var candidates []string
		if keyDefault := keyDefaultModel(ctx); keyDefault != "" {
			candidates = append(candidates, keyDefault)
		}
		if g.cfg != nil {
			if def := strings.TrimSpace(g.cfg.Get().Gateway.DefaultModel); def != "" {
				candidates = append(candidates, def)
			}
		}
		for _, m := range cat.Data {
			if m.Presentation != nil && m.Presentation.Default {
				candidates = append(candidates, m.ID)
			}
		}
		for _, m := range cat.Data {
			if !m.Hidden {
				candidates = append(candidates, m.ID)
			}
		}
		for _, m := range cat.Data {
			candidates = append(candidates, m.ID)
		}
		for _, cand := range candidates {
			if m, ok := cat.FindModel(cand); ok && g.IsModelEnabled(m) && keyAllowsModel(ctx, m.ID) {
				return m, cat, nil
			}
		}
		return bohrium.SciXModel{}, cat, &modelDisabledError{msg: "no enabled models available in gateway settings"}
	}

	m, ok := cat.FindModel(req)
	if !ok && time.Since(cat.FetchedAt) > 5*time.Second {
		if fresh, rErr := cli.GetSciXModelCatalog(ctx, true); rErr == nil {
			cat = fresh
			m, ok = cat.FindModel(req)
		}
	}
	if !ok {
		return bohrium.SciXModel{}, cat, &modelNotFoundError{
			modelID: requested,
			msg:     fmt.Sprintf("Model %q not found.", requested),
		}
	}
	if !g.IsModelEnabled(m) {
		return bohrium.SciXModel{}, cat, &modelDisabledError{
			modelID: m.ID,
			msg:     fmt.Sprintf("model %q is disabled in gateway settings", m.ID),
		}
	}
	if !keyAllowsModel(ctx, m.ID) {
		return bohrium.SciXModel{}, cat, rejectModelNotAllowed(m.ID)
	}
	return m, cat, nil
}

func (g *Gateway) handleListModels(w http.ResponseWriter, r *http.Request) {
	force := strings.EqualFold(r.Header.Get("X-Refresh-Models"), "true") || r.URL.Query().Get("refresh") == "1"
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	cli, _, err := g.router.SelectCatalogClient(false)
	if err != nil {
		writePoolRouteError(w, err)
		return
	}
	cat, err := cli.GetSciXModelCatalog(ctx, force)
	if err != nil {
		WriteError(w, http.StatusBadGateway, "upstream_error", "catalog_unavailable", publicMsgCatalogUnavailable)
		return
	}
	WriteJSON(w, http.StatusOK, g.BuildOpenAIModelListForKey(r.Context(), cat))
}

func (g *Gateway) handleGetModel(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	cli, _, err := g.router.SelectCatalogClient(false)
	if err != nil {
		writePoolRouteError(w, err)
		return
	}
	m, _, err := g.resolveEnabledModel(ctx, cli, id)
	if err != nil {
		var notAllowedErr *modelNotAllowedError
		if errors.As(err, &notAllowedErr) {
			WriteError(w, http.StatusNotFound, "invalid_request_error", "model_not_allowed", notAllowedErr.Error())
			return
		}
		var disErr *modelDisabledError
		if errors.As(err, &disErr) {
			WriteError(w, http.StatusNotFound, "invalid_request_error", "model_disabled", disErr.Error())
			return
		}
		var notFoundErr *modelNotFoundError
		if errors.As(err, &notFoundErr) {
			WriteError(w, http.StatusNotFound, "invalid_request_error", "model_not_found", notFoundErr.Error())
			return
		}
		WriteError(w, http.StatusBadGateway, "upstream_error", "catalog_unavailable", publicMsgCatalogUnavailable)
		return
	}
	WriteJSON(w, http.StatusOK, toOpenAIModel(m))
}

// BalanceCurrencyInfo matches the balance_infos convention used by OpenAI-compatible gateways.
type BalanceCurrencyInfo struct {
	Currency        string `json:"currency"`
	TotalBalance    string `json:"total_balance"`
	GrantedBalance  string `json:"granted_balance"`
	ToppedUpBalance string `json:"topped_up_balance"`
}

func (g *Gateway) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
	if err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_request_error", "read_error", "Failed to read request body")
		return
	}
	if int64(len(bodyBytes)) > maxRequestBodyBytes {
		WriteError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "payload_too_large", "Request payload exceeds 32 MiB limit")
		return
	}

	var req ChatCompletionRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body: "+err.Error())
		return
	}

	ctx := r.Context()
	isToolCont := isChatToolContinuation(&req)
	sessionHash := computeChatSessionHash(r, &req)
	explicitAcc := explicitAccountFromCtx(ctx)
	excluded := make(map[string]bool)

	baseTel := reqTelemetry{
		RequestedModel:  strings.TrimSpace(req.Model),
		ReasoningEffort: strings.TrimSpace(req.EffectiveReasoningEffort()),
		SessionHash:     sessionHash,
		ClientIP:        extractClientIP(r),
		UserAgent:       strings.TrimSpace(r.Header.Get("User-Agent")),
		HasTools:        len(req.Tools) > 0 || len(req.Functions) > 0,
		HasVision:       chatHasVision(&req),
		PreflightMode:   g.effectivePreflightMode(isToolCont),
		SciMasterPrompt: g.sciMasterPromptEnabled(),
		InputText:       inputTextFromMessages(req.Messages),
		ToolResults:     toolResultsFromMessages(req.Messages),
	}

	var (
		lastStatus    int
		lastErrType   string
		lastErrCode   string
		lastErrMsg    string
		lastRawErrMsg string
	)

	attempts := maxFailoverAttempts
	if explicitAcc != "" {
		attempts = 1
	}

	for attempt := 0; attempt < attempts; attempt++ {
		tel := baseTel
		decision, rErr := g.router.SelectAccount(ctx, RouteRequest{
			APIKeyID:           apiKeyScopeFromCtx(ctx),
			SessionHash:        sessionHash,
			ExplicitAccountID:  explicitAcc,
			ModelHint:          req.Model,
			IsToolContinuation: isToolCont,
			ToolCallID:         lastChatToolCallID(&req),
			ExcludeAccountIDs:  excluded,
		})
		if rErr != nil {
			if attempt > 0 && lastStatus > 0 {
				WriteError(w, lastStatus, lastErrType, lastErrCode, lastErrMsg)
				logMsg := lastRawErrMsg
				if logMsg == "" {
					logMsg = lastErrMsg
				}
				g.recordFailure(ctx, "/v1/chat/completions", "", req.Model, "", "", "", req.Stream, lastStatus, start, logMsg, tel)
				return
			}
			status := writePoolRouteError(w, rErr)
			g.recordFailure(ctx, "/v1/chat/completions", "", req.Model, "", "", "", req.Stream, status, start, rErr.Error(), tel)
			return
		}

		model, _, mErr := g.resolveEnabledModel(ctx, decision.Client, req.Model)
		if mErr != nil {
			retry, stCode, errType, errCode, pubMsg, rawMsg := g.handleResolveModelError(ctx, w, "/v1/chat/completions", req.Model, decision, req.Stream, start, tel, explicitAcc, mErr)
			if retry {
				excluded[decision.Account.ID] = true
				lastStatus, lastErrType, lastErrCode, lastErrMsg, lastRawErrMsg = stCode, errType, errCode, pubMsg, rawMsg
				continue
			}
			return
		}

		upstreamAPI := model.EffectiveAPI()
		tel.Bridged = upstreamAPI != "chat_completions"
		tel.SciMasterPrompt = shouldInjectSciMasterPrompt(model.ID, g.sciMasterPromptEnabled())
		tel.UsageMultiplier = modelUsageMultiplier(model)
		tel.ReasoningEffort = resolveRecordedReasoningEffort(req.EffectiveReasoningEffort(), model, nil)
		if strings.TrimSpace(req.Model) == model.ID {
			tel.RequestedModel = ""
		}

		traceparent := ""
		if attempt == 0 {
			if cand := strings.TrimSpace(r.Header.Get("traceparent")); bohrium.IsValidTraceparent(cand) {
				traceparent = cand
			}
		}
		if traceparent == "" {
			traceparent = bohrium.NewTraceparent()
		}

		if !isToolCont {
			if status, errType, code, pubMsg, rawReason, ok := g.runPreflightIfEnabled(ctx, decision.Client, model.ID, traceparent); !ok {
				if ctx.Err() != nil {
					g.recordFailure(ctx, "/v1/chat/completions", upstreamAPI, model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, req.Stream, statusClientClosedRequest, start, ctx.Err().Error(), tel)
					return
				}
				if status == http.StatusUnauthorized {
					if explicitAcc == "" {
						g.markAccountExpired(decision.Account.ID, rawReason)
						excluded[decision.Account.ID] = true
						lastStatus, lastErrType, lastErrCode, lastErrMsg, lastRawErrMsg = http.StatusServiceUnavailable, "authentication_error", "account_expired", publicMsgAccountExpired, rawReason
						continue
					}
					status = http.StatusServiceUnavailable
				}
				if status == http.StatusPaymentRequired && explicitAcc == "" {
					g.markAccountInsufficient(decision.Account.ID, rawReason)
					excluded[decision.Account.ID] = true
					lastStatus, lastErrType, lastErrCode, lastErrMsg, lastRawErrMsg = status, errType, code, pubMsg, rawReason
					continue
				}
				WriteError(w, status, errType, code, pubMsg)
				g.recordFailure(ctx, "/v1/chat/completions", upstreamAPI, model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, req.Stream, status, start, rawReason, tel)
				return
			}
		}

		var (
			payloadMap map[string]any
			question   string
			subPath    string
			normErr    error
		)
		opts := SciXRequestOptions{
			SciMasterPrompt: g.sciMasterPromptEnabled(),
			ForceStream:     true,
			SessionID:       decision.SciXSessionID,
		}
		if upstreamAPI == "chat_completions" {
			subPath = "/chat/completions"
			payloadMap, question, normErr = NormalizeChatRequestForSciX(&req, model, opts)
		} else {
			subPath = "/responses"
			payloadMap, question, normErr = ChatToResponsesRequest(&req, model, opts)
		}
		if normErr != nil {
			WriteError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", normErr.Error())
			g.recordFailure(ctx, "/v1/chat/completions", upstreamAPI, model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, req.Stream, http.StatusBadRequest, start, normErr.Error(), tel)
			return
		}
		tel.ReasoningEffort = resolveRecordedReasoningEffort(req.EffectiveReasoningEffort(), model, payloadMap)
		payloadBytes, err := json.Marshal(payloadMap)
		if err != nil {
			WriteError(w, http.StatusInternalServerError, "server_error", "marshal_error", publicMsgMarshalError)
			g.recordFailure(ctx, "/v1/chat/completions", upstreamAPI, model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, req.Stream, http.StatusInternalServerError, start, err.Error(), tel)
			return
		}

		execHdr := decision.Client.BuildSciXExecutionHeader(bohrium.SciXExecOptions{
			IncomingHeader:   r.Header.Get(bohrium.SciXExecutionHeader),
			SessionID:        decision.SciXSessionID,
			RootSessionID:    decision.SciXSessionID,
			RunID:            decision.SciXRunID,
			RootRunID:        decision.SciXRunID,
			SessionCreatedAt: decision.SessionCreatedAt,
			Question:         question,
			ToolCallID:       lastChatToolCallID(&req),
			ModelID:          model.ID,
		})
		tel.RunID, tel.SessionID, tel.CallID = executionIDs(execHdr, decision.SciXRunID)
		tel.Traceparent = traceparent
		tel.TitlePrompt = tel.InputText
		if tel.TitlePrompt == "" {
			tel.TitlePrompt = question
		}
		// Track the SciX session itself so direct requests only generate one title.
		if isNew, err := g.scixSessionNew(ctx, decision.Account.ID, tel.SessionID); err == nil && isNew {
			tel.FirstTurn = true
		}

		preKA := startPreHeaderKeepalive(ctx, w, req.Stream, decision.Mode, g.preHeaderKeepaliveDelay(), g.keepaliveInterval())
		upResp, err := decision.Client.DoSciXLLM(ctx, subPath, payloadBytes, true, execHdr, traceparent)
		headersCommitted := preKA.Stop()
		if err != nil {
			status := classifyStreamErrorStatus(ctx)
			if ctx.Err() == nil {
				if headersCommitted {
					if req.Stream {
						writeCommittedChatSSEError(w, "upstream_error", "upstream_transport_error", publicMsgUpstreamTransport)
					} else {
						writeCommittedJSONError(w, "upstream_error", "upstream_transport_error", publicMsgUpstreamTransport)
					}
				} else {
					WriteError(w, http.StatusBadGateway, "upstream_error", "upstream_transport_error", publicMsgUpstreamTransport)
				}
			}
			g.recordFailure(ctx, "/v1/chat/completions", upstreamAPI, model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, req.Stream, status, start, err.Error(), tel)
			return
		}
		tel.RequestID = extractUpstreamRequestID(upResp)

		if upResp.StatusCode < 200 || upResp.StatusCode >= 300 {
			errBody, _ := io.ReadAll(io.LimitReader(upResp.Body, 256*1024))
			_ = upResp.Body.Close()

			// Pre-first-byte failover on account auth expiry (401) or photon exhaustion (402 / insufficient_balance).
			if explicitAcc == "" && shouldFailoverUpstreamStatus(upResp.StatusCode, errBody) {
				errTxt := extractUpstreamErrorText(errBody, upResp.StatusCode)
				if upResp.StatusCode == http.StatusUnauthorized {
					g.markAccountExpired(decision.Account.ID, errTxt)
					lastStatus, lastErrType, lastErrCode, lastErrMsg, lastRawErrMsg = http.StatusUnauthorized, "authentication_error", "account_expired", publicMsgAccountExpired, errTxt
				} else {
					g.markAccountInsufficient(decision.Account.ID, errTxt)
					lastStatus, lastErrType, lastErrCode, lastErrMsg, lastRawErrMsg = http.StatusPaymentRequired, "insufficient_quota", "insufficient_balance", publicMsgInsufficientBalance, errTxt
				}
				if !headersCommitted {
					excluded[decision.Account.ID] = true
					continue
				}
			}

			if headersCommitted {
				errType, code, pubMsg, rawDetail := extractCommittedErrorParts(upResp.StatusCode, errBody)
				if req.Stream {
					writeCommittedChatSSEError(w, errType, code, pubMsg)
				} else {
					writeCommittedJSONError(w, errType, code, pubMsg)
				}
				g.recordFailure(ctx, "/v1/chat/completions", upstreamAPI, model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, req.Stream, upResp.StatusCode, start, rawDetail, tel)
				return
			}

			copyUpstreamRequestID(w, upResp)
			rawDetail := forwardUpstreamError(w, upResp.StatusCode, errBody)
			g.recordFailure(ctx, "/v1/chat/completions", upstreamAPI, model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, req.Stream, upResp.StatusCode, start, rawDetail, tel)
			return
		}

		// Upstream returned 2xx: commit response to client (no failover after first byte).
		defer upResp.Body.Close()
		if !headersCommitted {
			copyUpstreamRequestID(w, upResp)
			w.Header().Set("X-Bohrium-Routing-Mode", decision.Mode)
		}

		if upstreamAPI == "chat_completions" {
			g.finishChatFromChatUpstream(ctx, w, &req, model, decision, upResp, start, tel, headersCommitted)
		} else {
			g.finishChatFromResponsesUpstream(ctx, w, &req, model, decision, upResp, start, tel, headersCommitted)
		}
		return
	}

	WriteError(w, lastStatus, lastErrType, lastErrCode, lastErrMsg)
	logMsg := lastRawErrMsg
	if logMsg == "" {
		logMsg = lastErrMsg
	}
	g.recordFailure(ctx, "/v1/chat/completions", "", req.Model, "", "", "", req.Stream, lastStatus, start, logMsg, baseTel)
}

func (g *Gateway) finishChatFromChatUpstream(ctx context.Context, w http.ResponseWriter, req *ChatCompletionRequest, model bohrium.SciXModel, decision *RouteDecision, upResp *http.Response, start time.Time, tel reqTelemetry, headersCommitted bool) {
	keyID, keyName := apiKeyIdentityFromCtx(ctx)
	ttft := newTTFTTracker(upResp.Body, isSSEContentType(upResp) || req.Stream)
	tel.capture = ttft
	if req.Stream {
		usage, sErr := pipeChatSSE(ctx, w, ttft, g.keepaliveInterval(), headersCommitted, req.StreamOptions == nil || req.StreamOptions.IncludeUsage)
		tel.OutputText = ttft.OutputText()
		tel.ToolCalls = mergeToolCalls(tel.ToolCalls, ttft.ToolCalls())
		status := http.StatusOK
		errStr := ""
		if sErr != nil {
			errStr = sErr.Error()
			status = classifyStreamErrorStatus(ctx)
		}
		g.respDir.RecordRequest(buildLogEntry(keyID, keyName, "/v1/chat/completions", "chat_completions", model.ID, decision, true, status, start, ttft.FirstTokenMs(start), usage, errStr, tel))
		return
	}

	var (
		parsed *ChatCompletionResponse
		err    error
	)
	if isSSEContentType(upResp) {
		stopKA := beginNonStreamJSONKeepalive(ctx, w, g.keepaliveInterval(), headersCommitted)
		parsed, err = AggregateChatSSE(ttft, model.ID)
		stopKA()
		if err != nil {
			status := classifyStreamErrorStatus(ctx)
			if ctx.Err() == nil {
				writeCommittedJSONError(w, "upstream_error", "stream_aggregate_error", publicMsgStreamInterrupted)
			}
			g.recordFailure(ctx, "/v1/chat/completions", "chat_completions", model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, status, start, err.Error(), tel)
			return
		}
		var usage UsageMetrics
		if parsed != nil && parsed.Usage != nil {
			usage = usageFromChat(parsed.Usage)
		}
		if parsed != nil && len(parsed.Choices) > 0 {
			if text, ok := parsed.Choices[0].Message.Content.(string); ok {
				tel.OutputText = text
			}
			tel.ToolCalls = mergeToolCalls(toolCallsFromResponse(parsed), ttft.ToolCalls())
			tel.collectChatResponse(parsed)
		}
		_ = json.NewEncoder(w).Encode(parsed)
		flushWriter(w)
		g.respDir.RecordRequest(buildLogEntry(keyID, keyName, "/v1/chat/completions", "chat_completions", model.ID, decision, false, http.StatusOK, start, ttft.FirstTokenMs(start), usage, "", tel))
		return
	}

	rawResp, rErr := io.ReadAll(io.LimitReader(ttft, 32*1024*1024))
	if rErr != nil {
		status := classifyStreamErrorStatus(ctx)
		if ctx.Err() == nil {
			if headersCommitted {
				writeCommittedJSONError(w, "upstream_error", "read_error", publicMsgStreamInterrupted)
			} else {
				WriteError(w, http.StatusBadGateway, "upstream_error", "read_error", publicMsgStreamInterrupted)
			}
		}
		g.recordFailure(ctx, "/v1/chat/completions", "chat_completions", model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, status, start, rErr.Error(), tel)
		return
	}
	var direct ChatCompletionResponse
	if uErr := json.Unmarshal(rawResp, &direct); uErr != nil {
		if headersCommitted {
			writeCommittedJSONError(w, "upstream_error", "invalid_upstream_json", publicMsgInvalidUpstreamResp)
		} else {
			WriteError(w, http.StatusBadGateway, "upstream_error", "invalid_upstream_json", publicMsgInvalidUpstreamResp)
		}
		g.recordFailure(ctx, "/v1/chat/completions", "chat_completions", model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, http.StatusBadGateway, start, uErr.Error(), tel)
		return
	}
	parsed = &direct

	var usage UsageMetrics
	if parsed != nil && parsed.Usage != nil {
		usage = usageFromChat(parsed.Usage)
	}
	if parsed != nil && len(parsed.Choices) > 0 {
		if text, ok := parsed.Choices[0].Message.Content.(string); ok {
			tel.OutputText = text
		}
		tel.ToolCalls = mergeToolCalls(toolCallsFromResponse(parsed), ttft.ToolCalls())
		tel.collectChatResponse(parsed)
	}
	if headersCommitted {
		_ = json.NewEncoder(w).Encode(parsed)
		flushWriter(w)
	} else {
		WriteJSON(w, http.StatusOK, parsed)
	}

	g.respDir.RecordRequest(buildLogEntry(keyID, keyName, "/v1/chat/completions", "chat_completions", model.ID, decision, false, http.StatusOK, start, ttft.FirstTokenMs(start), usage, "", tel))
}

func (g *Gateway) finishChatFromResponsesUpstream(ctx context.Context, w http.ResponseWriter, req *ChatCompletionRequest, model bohrium.SciXModel, decision *RouteDecision, upResp *http.Response, start time.Time, tel reqTelemetry, headersCommitted bool) {
	keyID, keyName := apiKeyIdentityFromCtx(ctx)
	ttft := newTTFTTracker(upResp.Body, isSSEContentType(upResp) || req.Stream)
	tel.capture = ttft
	if req.Stream {
		includeUsage := req.StreamOptions == nil || req.StreamOptions.IncludeUsage
		usage, sErr := streamResponsesToChatSSE(ctx, w, ttft, model.ID, includeUsage, g.keepaliveInterval(), headersCommitted)
		status := http.StatusOK
		errStr := ""
		if sErr != nil {
			errStr = sErr.Error()
			status = classifyStreamErrorStatus(ctx)
		}
		g.respDir.RecordRequest(buildLogEntry(keyID, keyName, "/v1/chat/completions", "responses", model.ID, decision, true, status, start, ttft.FirstTokenMs(start), usage, errStr, tel))
		return
	}

	var (
		respMap map[string]any
		err     error
	)
	if isSSEContentType(upResp) {
		stopKA := beginNonStreamJSONKeepalive(ctx, w, g.keepaliveInterval(), headersCommitted)
		respMap, err = AggregateResponsesSSE(ttft, nil, model.ID)
		stopKA()
		if err != nil {
			status := classifyStreamErrorStatus(ctx)
			if ctx.Err() == nil {
				writeCommittedJSONError(w, "upstream_error", "stream_aggregate_error", publicMsgStreamInterrupted)
			}
			g.recordFailure(ctx, "/v1/chat/completions", "responses", model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, status, start, err.Error(), tel)
			return
		}
		chatResp := OpenAIResponseToChatResponse(respMap, model.ID)
		tel.OutputText = outputTextFromResponseMap(respMap)
		tel.ToolCalls = toolCallsFromResponseMap(respMap)
		tel.ReasoningText = reasoningTextFromResponseMap(respMap)
		tel.FinishReason = finishReasonFromResponseMap(respMap)
		usage := usageFromChat(chatResp.Usage)
		_ = json.NewEncoder(w).Encode(chatResp)
		flushWriter(w)
		g.respDir.RecordRequest(buildLogEntry(keyID, keyName, "/v1/chat/completions", "responses", model.ID, decision, false, http.StatusOK, start, ttft.FirstTokenMs(start), usage, "", tel))
		return
	}

	rawResp, rErr := io.ReadAll(io.LimitReader(ttft, 32*1024*1024))
	if rErr != nil {
		status := classifyStreamErrorStatus(ctx)
		if ctx.Err() == nil {
			if headersCommitted {
				writeCommittedJSONError(w, "upstream_error", "read_error", publicMsgStreamInterrupted)
			} else {
				WriteError(w, http.StatusBadGateway, "upstream_error", "read_error", publicMsgStreamInterrupted)
			}
		}
		g.recordFailure(ctx, "/v1/chat/completions", "responses", model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, status, start, rErr.Error(), tel)
		return
	}
	if err := json.Unmarshal(rawResp, &respMap); err != nil {
		if headersCommitted {
			writeCommittedJSONError(w, "upstream_error", "invalid_upstream_json", publicMsgInvalidUpstreamResp)
		} else {
			WriteError(w, http.StatusBadGateway, "upstream_error", "invalid_upstream_json", publicMsgInvalidUpstreamResp)
		}
		g.recordFailure(ctx, "/v1/chat/completions", "responses", model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, http.StatusBadGateway, start, err.Error(), tel)
		return
	}
	chatResp := OpenAIResponseToChatResponse(respMap, model.ID)
	tel.OutputText = outputTextFromResponseMap(respMap)
	tel.ToolCalls = toolCallsFromResponseMap(respMap)
	tel.ReasoningText = reasoningTextFromResponseMap(respMap)
	tel.FinishReason = finishReasonFromResponseMap(respMap)
	usage := usageFromChat(chatResp.Usage)
	if headersCommitted {
		_ = json.NewEncoder(w).Encode(chatResp)
		flushWriter(w)
	} else {
		WriteJSON(w, http.StatusOK, chatResp)
	}

	g.respDir.RecordRequest(buildLogEntry(keyID, keyName, "/v1/chat/completions", "responses", model.ID, decision, false, http.StatusOK, start, ttft.FirstTokenMs(start), usage, "", tel))
}

func (g *Gateway) handleCreateResponse(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
	if err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_request_error", "read_error", "Failed to read request body")
		return
	}
	if int64(len(bodyBytes)) > maxRequestBodyBytes {
		WriteError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "payload_too_large", "Request payload exceeds 32 MiB limit")
		return
	}

	var req ResponsesRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body: "+err.Error())
		return
	}
	if req.Background != nil && *req.Background {
		WriteError(w, http.StatusBadRequest, "invalid_request_error", "unsupported_parameter", "background=true is not supported; use synchronous streaming or non-streaming requests")
		return
	}

	turnItems, err := ParseResponsesInputItems(req.Input, g.respDir)
	if err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_request_error", "invalid_input", err.Error())
		return
	}

	var (
		allItems        []map[string]any
		prevRootID      string
		prevAccountID   string
		prevSessionHash string
	)
	effectiveInstr := req.Instructions
	if strings.TrimSpace(req.PreviousResponseID) != "" {
		prevItems, prevInstr, rootID, accID, sessHash, found := g.respDir.BuildChainItems(strings.TrimSpace(req.PreviousResponseID))
		if !found {
			WriteError(w, http.StatusNotFound, "invalid_request_error", "previous_response_not_found", fmt.Sprintf("previous_response_id %q was not found", req.PreviousResponseID))
			return
		}
		allItems = append(allItems, prevItems...)
		prevRootID = rootID
		prevAccountID = accID
		prevSessionHash = sessHash
		if effectiveInstr == nil && prevInstr != nil {
			effectiveInstr = prevInstr
		}
	}
	allItems = append(allItems, turnItems...)

	if len(allItems) == 0 && (effectiveInstr == nil || strings.TrimSpace(*effectiveInstr) == "") {
		WriteError(w, http.StatusBadRequest, "invalid_request_error", "missing_required_parameter", "Responses API requires input or instructions")
		return
	}

	ctx := r.Context()
	isToolCont := isResponsesToolContinuation(turnItems)
	toolCallID := lastResponsesToolCallID(turnItems)
	sessionHash := computeResponsesSessionHash(r, &req, allItems, prevRootID, prevSessionHash)
	explicitAcc := explicitAccountFromCtx(ctx)
	shouldStore := req.Store == nil || *req.Store
	excluded := make(map[string]bool)

	reqEffort := ""
	if req.Reasoning != nil && req.Reasoning.Effort != nil {
		reqEffort = strings.TrimSpace(*req.Reasoning.Effort)
	}
	baseTel := reqTelemetry{
		RequestedModel:  strings.TrimSpace(req.Model),
		ReasoningEffort: reqEffort,
		SessionHash:     sessionHash,
		ClientIP:        extractClientIP(r),
		UserAgent:       strings.TrimSpace(r.Header.Get("User-Agent")),
		HasTools:        len(req.Tools) > 0,
		HasVision:       responsesHasVision(allItems),
		PreflightMode:   g.effectivePreflightMode(isToolCont),
		SciMasterPrompt: g.sciMasterPromptEnabled(),
		InputText:       inputTextFromResponseItems(allItems),
		ToolResults:     toolResultsFromResponseItems(turnItems),
	}

	var (
		lastStatus    int
		lastErrType   string
		lastErrCode   string
		lastErrMsg    string
		lastRawErrMsg string
	)

	attempts := maxFailoverAttempts
	if explicitAcc != "" {
		attempts = 1
	}

	for attempt := 0; attempt < attempts; attempt++ {
		tel := baseTel
		decision, rErr := g.router.SelectAccount(ctx, RouteRequest{
			APIKeyID:            apiKeyScopeFromCtx(ctx),
			SessionHash:         sessionHash,
			ExplicitAccountID:   explicitAcc,
			PrevRespAccountID:   prevAccountID,
			PrevRespSessionHash: prevSessionHash,
			ModelHint:           req.Model,
			IsToolContinuation:  isToolCont,
			ToolCallID:          toolCallID,
			ExcludeAccountIDs:   excluded,
		})
		if rErr != nil {
			if attempt > 0 && lastStatus > 0 {
				WriteError(w, lastStatus, lastErrType, lastErrCode, lastErrMsg)
				logMsg := lastRawErrMsg
				if logMsg == "" {
					logMsg = lastErrMsg
				}
				g.recordFailure(ctx, "/v1/responses", "", req.Model, "", "", "", req.Stream, lastStatus, start, logMsg, tel)
				return
			}
			status := writePoolRouteError(w, rErr)
			g.recordFailure(ctx, "/v1/responses", "", req.Model, "", "", "", req.Stream, status, start, rErr.Error(), tel)
			return
		}

		model, _, mErr := g.resolveEnabledModel(ctx, decision.Client, req.Model)
		if mErr != nil {
			retry, stCode, errType, errCode, pubMsg, rawMsg := g.handleResolveModelError(ctx, w, "/v1/responses", req.Model, decision, req.Stream, start, tel, explicitAcc, mErr)
			if retry {
				excluded[decision.Account.ID] = true
				lastStatus, lastErrType, lastErrCode, lastErrMsg, lastRawErrMsg = stCode, errType, errCode, pubMsg, rawMsg
				continue
			}
			return
		}

		upstreamAPI := model.EffectiveAPI()
		tel.Bridged = upstreamAPI != "responses"
		tel.SciMasterPrompt = shouldInjectSciMasterPrompt(model.ID, g.sciMasterPromptEnabled())
		tel.UsageMultiplier = modelUsageMultiplier(model)
		tel.ReasoningEffort = resolveRecordedReasoningEffort(reqEffort, model, nil)
		if strings.TrimSpace(req.Model) == model.ID {
			tel.RequestedModel = ""
		}

		traceparent := ""
		if attempt == 0 {
			if cand := strings.TrimSpace(r.Header.Get("traceparent")); bohrium.IsValidTraceparent(cand) {
				traceparent = cand
			}
		}
		if traceparent == "" {
			traceparent = bohrium.NewTraceparent()
		}

		if !isToolCont {
			if status, errType, code, pubMsg, rawReason, ok := g.runPreflightIfEnabled(ctx, decision.Client, model.ID, traceparent); !ok {
				if ctx.Err() != nil {
					g.recordFailure(ctx, "/v1/responses", upstreamAPI, model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, req.Stream, statusClientClosedRequest, start, ctx.Err().Error(), tel)
					return
				}
				if status == http.StatusUnauthorized {
					if explicitAcc == "" {
						g.markAccountExpired(decision.Account.ID, rawReason)
						excluded[decision.Account.ID] = true
						lastStatus, lastErrType, lastErrCode, lastErrMsg, lastRawErrMsg = http.StatusServiceUnavailable, "authentication_error", "account_expired", publicMsgAccountExpired, rawReason
						continue
					}
					status = http.StatusServiceUnavailable
				}
				if status == http.StatusPaymentRequired && explicitAcc == "" {
					g.markAccountInsufficient(decision.Account.ID, rawReason)
					excluded[decision.Account.ID] = true
					lastStatus, lastErrType, lastErrCode, lastErrMsg, lastRawErrMsg = status, errType, code, pubMsg, rawReason
					continue
				}
				WriteError(w, status, errType, code, pubMsg)
				g.recordFailure(ctx, "/v1/responses", upstreamAPI, model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, req.Stream, status, start, rawReason, tel)
				return
			}
		}

		var (
			payloadMap map[string]any
			question   string
			subPath    string
			normErr    error
		)
		opts := SciXRequestOptions{
			SciMasterPrompt: g.sciMasterPromptEnabled(),
			ForceStream:     true,
			SessionID:       decision.SciXSessionID,
		}
		if upstreamAPI == "responses" {
			subPath = "/responses"
			payloadMap, question, normErr = NormalizeResponsesRequestForSciX(&req, model, allItems, effectiveInstr, opts)
		} else {
			subPath = "/chat/completions"
			payloadMap, question, normErr = ResponsesToChatRequest(&req, model, allItems, effectiveInstr, opts)
		}
		if normErr != nil {
			WriteError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", normErr.Error())
			g.recordFailure(ctx, "/v1/responses", upstreamAPI, model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, req.Stream, http.StatusBadRequest, start, normErr.Error(), tel)
			return
		}
		tel.ReasoningEffort = resolveRecordedReasoningEffort(reqEffort, model, payloadMap)
		payloadBytes, err := json.Marshal(payloadMap)
		if err != nil {
			WriteError(w, http.StatusInternalServerError, "server_error", "marshal_error", publicMsgMarshalError)
			g.recordFailure(ctx, "/v1/responses", upstreamAPI, model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, req.Stream, http.StatusInternalServerError, start, err.Error(), tel)
			return
		}

		execHdr := decision.Client.BuildSciXExecutionHeader(bohrium.SciXExecOptions{
			IncomingHeader:   r.Header.Get(bohrium.SciXExecutionHeader),
			SessionID:        decision.SciXSessionID,
			RootSessionID:    decision.SciXSessionID,
			RunID:            decision.SciXRunID,
			RootRunID:        decision.SciXRunID,
			SessionCreatedAt: decision.SessionCreatedAt,
			Question:         question,
			ToolCallID:       toolCallID,
			ModelID:          model.ID,
		})
		tel.RunID, tel.SessionID, tel.CallID = executionIDs(execHdr, decision.SciXRunID)
		tel.Traceparent = traceparent
		tel.TitlePrompt = tel.InputText
		if tel.TitlePrompt == "" {
			tel.TitlePrompt = question
		}
		// Track the SciX session itself so direct requests only generate one title.
		if isNew, err := g.scixSessionNew(ctx, decision.Account.ID, tel.SessionID); err == nil && isNew {
			tel.FirstTurn = true
		}

		preKA := startPreHeaderKeepalive(ctx, w, req.Stream, decision.Mode, g.preHeaderKeepaliveDelay(), g.keepaliveInterval())
		upResp, err := decision.Client.DoSciXLLM(ctx, subPath, payloadBytes, true, execHdr, traceparent)
		headersCommitted := preKA.Stop()
		if err != nil {
			status := classifyStreamErrorStatus(ctx)
			if ctx.Err() == nil {
				if headersCommitted {
					if req.Stream {
						writeCommittedResponsesSSEError(w, &req, model.ID, "upstream_error", "upstream_transport_error", publicMsgUpstreamTransport)
					} else {
						writeCommittedJSONError(w, "upstream_error", "upstream_transport_error", publicMsgUpstreamTransport)
					}
				} else {
					WriteError(w, http.StatusBadGateway, "upstream_error", "upstream_transport_error", publicMsgUpstreamTransport)
				}
			}
			g.recordFailure(ctx, "/v1/responses", upstreamAPI, model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, req.Stream, status, start, err.Error(), tel)
			return
		}
		tel.RequestID = extractUpstreamRequestID(upResp)

		if upResp.StatusCode < 200 || upResp.StatusCode >= 300 {
			errBody, _ := io.ReadAll(io.LimitReader(upResp.Body, 256*1024))
			_ = upResp.Body.Close()

			if explicitAcc == "" && shouldFailoverUpstreamStatus(upResp.StatusCode, errBody) {
				errTxt := extractUpstreamErrorText(errBody, upResp.StatusCode)
				if upResp.StatusCode == http.StatusUnauthorized {
					g.markAccountExpired(decision.Account.ID, errTxt)
					lastStatus, lastErrType, lastErrCode, lastErrMsg, lastRawErrMsg = http.StatusUnauthorized, "authentication_error", "account_expired", publicMsgAccountExpired, errTxt
				} else {
					g.markAccountInsufficient(decision.Account.ID, errTxt)
					lastStatus, lastErrType, lastErrCode, lastErrMsg, lastRawErrMsg = http.StatusPaymentRequired, "insufficient_quota", "insufficient_balance", publicMsgInsufficientBalance, errTxt
				}
				if !headersCommitted {
					excluded[decision.Account.ID] = true
					continue
				}
			}

			if headersCommitted {
				errType, code, pubMsg, rawDetail := extractCommittedErrorParts(upResp.StatusCode, errBody)
				if req.Stream {
					writeCommittedResponsesSSEError(w, &req, model.ID, errType, code, pubMsg)
				} else {
					writeCommittedJSONError(w, errType, code, pubMsg)
				}
				g.recordFailure(ctx, "/v1/responses", upstreamAPI, model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, req.Stream, upResp.StatusCode, start, rawDetail, tel)
				return
			}

			copyUpstreamRequestID(w, upResp)
			rawDetail := forwardUpstreamError(w, upResp.StatusCode, errBody)
			g.recordFailure(ctx, "/v1/responses", upstreamAPI, model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, req.Stream, upResp.StatusCode, start, rawDetail, tel)
			return
		}

		defer upResp.Body.Close()
		if !headersCommitted {
			copyUpstreamRequestID(w, upResp)
			w.Header().Set("X-Bohrium-Routing-Mode", decision.Mode)
		}

		if upstreamAPI == "responses" {
			g.finishResponsesFromResponsesUpstream(ctx, w, &req, model, decision, turnItems, effectiveInstr, shouldStore, upResp, start, tel, headersCommitted)
		} else {
			g.finishResponsesFromChatUpstream(ctx, w, &req, model, decision, turnItems, effectiveInstr, shouldStore, upResp, start, tel, headersCommitted)
		}
		return
	}

	WriteError(w, lastStatus, lastErrType, lastErrCode, lastErrMsg)
	logMsg := lastRawErrMsg
	if logMsg == "" {
		logMsg = lastErrMsg
	}
	g.recordFailure(ctx, "/v1/responses", "", req.Model, "", "", "", req.Stream, lastStatus, start, logMsg, baseTel)
}

func (g *Gateway) finishResponsesFromResponsesUpstream(ctx context.Context, w http.ResponseWriter, req *ResponsesRequest, model bohrium.SciXModel, decision *RouteDecision, turnItems []map[string]any, effectiveInstr *string, shouldStore bool, upResp *http.Response, start time.Time, tel reqTelemetry, headersCommitted bool) {
	keyID, keyName := apiKeyIdentityFromCtx(ctx)
	ttft := newTTFTTracker(upResp.Body, isSSEContentType(upResp) || req.Stream)
	tel.capture = ttft
	if req.Stream {
		terminalResp, usage, sErr := pipeResponsesSSE(ctx, w, ttft, req, g.keepaliveInterval(), headersCommitted)
		if shouldStore && terminalResp != nil {
			if id, _ := terminalResp["id"].(string); id != "" {
				g.respDir.Save(&StoredResponse{
					ID:                 id,
					PreviousResponseID: req.PreviousResponseID,
					AccountID:          decision.Account.ID,
					SessionHash:        decision.SessionHash,
					Model:              model.ID,
					Instructions:       effectiveInstr,
					InputItems:         turnItems,
					OutputItems:        extractOutputItems(terminalResp),
					Response:           terminalResp,
				})
			}
		}
		status := http.StatusOK
		errStr := ""
		if sErr != nil {
			errStr = sErr.Error()
			status = classifyStreamErrorStatus(ctx)
		}
		g.respDir.RecordRequest(buildLogEntry(keyID, keyName, "/v1/responses", "responses", model.ID, decision, true, status, start, ttft.FirstTokenMs(start), usage, errStr, tel))
		return
	}

	var (
		respMap map[string]any
		err     error
	)
	if isSSEContentType(upResp) {
		stopKA := beginNonStreamJSONKeepalive(ctx, w, g.keepaliveInterval(), headersCommitted)
		respMap, err = AggregateResponsesSSE(ttft, req, model.ID)
		stopKA()
		if err != nil {
			status := classifyStreamErrorStatus(ctx)
			if ctx.Err() == nil {
				writeCommittedJSONError(w, "upstream_error", "stream_aggregate_error", publicMsgStreamInterrupted)
			}
			g.recordFailure(ctx, "/v1/responses", "responses", model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, status, start, err.Error(), tel)
			return
		}
		usage := usageFromResponseMap(respMap)
		tel.OutputText = outputTextFromResponseMap(respMap)
		tel.ToolCalls = toolCallsFromResponseMap(respMap)
		tel.ReasoningText = reasoningTextFromResponseMap(respMap)
		tel.FinishReason = finishReasonFromResponseMap(respMap)
		if shouldStore {
			if id, _ := respMap["id"].(string); id != "" {
				g.respDir.Save(&StoredResponse{
					ID:                 id,
					PreviousResponseID: req.PreviousResponseID,
					AccountID:          decision.Account.ID,
					SessionHash:        decision.SessionHash,
					Model:              model.ID,
					Instructions:       effectiveInstr,
					InputItems:         turnItems,
					OutputItems:        extractOutputItems(respMap),
					Response:           respMap,
				})
			}
		}
		_ = json.NewEncoder(w).Encode(respMap)
		flushWriter(w)
		g.respDir.RecordRequest(buildLogEntry(keyID, keyName, "/v1/responses", "responses", model.ID, decision, false, http.StatusOK, start, ttft.FirstTokenMs(start), usage, "", tel))
		return
	}

	rawResp, rErr := io.ReadAll(io.LimitReader(ttft, 32*1024*1024))
	if rErr != nil {
		status := classifyStreamErrorStatus(ctx)
		if ctx.Err() == nil {
			if headersCommitted {
				writeCommittedJSONError(w, "upstream_error", "read_error", publicMsgStreamInterrupted)
			} else {
				WriteError(w, http.StatusBadGateway, "upstream_error", "read_error", publicMsgStreamInterrupted)
			}
		}
		g.recordFailure(ctx, "/v1/responses", "responses", model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, status, start, rErr.Error(), tel)
		return
	}
	if err := json.Unmarshal(rawResp, &respMap); err != nil {
		if headersCommitted {
			writeCommittedJSONError(w, "upstream_error", "invalid_upstream_json", publicMsgInvalidUpstreamResp)
		} else {
			WriteError(w, http.StatusBadGateway, "upstream_error", "invalid_upstream_json", publicMsgInvalidUpstreamResp)
		}
		g.recordFailure(ctx, "/v1/responses", "responses", model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, http.StatusBadGateway, start, err.Error(), tel)
		return
	}
	patchClientResponseMeta(respMap, req)
	usage := usageFromResponseMap(respMap)
	tel.OutputText = outputTextFromResponseMap(respMap)
	tel.ToolCalls = toolCallsFromResponseMap(respMap)
	tel.ReasoningText = reasoningTextFromResponseMap(respMap)
	tel.FinishReason = finishReasonFromResponseMap(respMap)
	if shouldStore {
		if id, _ := respMap["id"].(string); id != "" {
			g.respDir.Save(&StoredResponse{
				ID:                 id,
				PreviousResponseID: req.PreviousResponseID,
				AccountID:          decision.Account.ID,
				SessionHash:        decision.SessionHash,
				Model:              model.ID,
				Instructions:       effectiveInstr,
				InputItems:         turnItems,
				OutputItems:        extractOutputItems(respMap),
				Response:           respMap,
			})
		}
	}
	if headersCommitted {
		_ = json.NewEncoder(w).Encode(respMap)
		flushWriter(w)
	} else {
		WriteJSON(w, http.StatusOK, respMap)
	}

	g.respDir.RecordRequest(buildLogEntry(keyID, keyName, "/v1/responses", "responses", model.ID, decision, false, http.StatusOK, start, ttft.FirstTokenMs(start), usage, "", tel))
}

func (g *Gateway) finishResponsesFromChatUpstream(ctx context.Context, w http.ResponseWriter, req *ResponsesRequest, model bohrium.SciXModel, decision *RouteDecision, turnItems []map[string]any, effectiveInstr *string, shouldStore bool, upResp *http.Response, start time.Time, tel reqTelemetry, headersCommitted bool) {
	keyID, keyName := apiKeyIdentityFromCtx(ctx)
	ttft := newTTFTTracker(upResp.Body, isSSEContentType(upResp) || req.Stream)
	tel.capture = ttft
	respID := RandomID("resp_")

	if req.Stream {
		finalResp, usage, sErr := streamChatToResponsesSSE(ctx, w, ttft, req, model.ID, respID, g.keepaliveInterval(), headersCommitted)
		tel.OutputText = ttft.OutputText()
		if shouldStore && finalResp != nil && finalResp.Status != "failed" {
			respMap := structToMap(finalResp)
			g.respDir.Save(&StoredResponse{
				ID:                 finalResp.ID,
				PreviousResponseID: req.PreviousResponseID,
				AccountID:          decision.Account.ID,
				SessionHash:        decision.SessionHash,
				Model:              model.ID,
				Instructions:       effectiveInstr,
				InputItems:         turnItems,
				OutputItems:        finalResp.Output,
				Response:           respMap,
			})
		}
		status := http.StatusOK
		errStr := ""
		if sErr != nil {
			errStr = sErr.Error()
			status = classifyStreamErrorStatus(ctx)
		}
		g.respDir.RecordRequest(buildLogEntry(keyID, keyName, "/v1/responses", "chat_completions", model.ID, decision, true, status, start, ttft.FirstTokenMs(start), usage, errStr, tel))
		return
	}

	var (
		chatResp *ChatCompletionResponse
		err      error
	)
	if isSSEContentType(upResp) {
		stopKA := beginNonStreamJSONKeepalive(ctx, w, g.keepaliveInterval(), headersCommitted)
		chatResp, err = AggregateChatSSE(ttft, model.ID)
		stopKA()
		if err != nil {
			status := classifyStreamErrorStatus(ctx)
			if ctx.Err() == nil {
				writeCommittedJSONError(w, "upstream_error", "stream_aggregate_error", publicMsgStreamInterrupted)
			}
			g.recordFailure(ctx, "/v1/responses", "chat_completions", model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, status, start, err.Error(), tel)
			return
		}
		if chatResp.ID != "" && !strings.HasPrefix(chatResp.ID, "resp_") {
			respID = "resp_" + strings.ReplaceAll(chatResp.ID, "-", "")
		}
		openAIResp := ChatResponseToOpenAIResponse(chatResp, req, model.ID, respID)
		tel.OutputText = outputTextFromResponseMap(structToMap(openAIResp))
		tel.ToolCalls = toolCallsFromResponse(chatResp)
		tel.collectChatResponse(chatResp)
		usage := usageFromChat(chatResp.Usage)
		if shouldStore {
			g.respDir.Save(&StoredResponse{
				ID:                 openAIResp.ID,
				PreviousResponseID: req.PreviousResponseID,
				AccountID:          decision.Account.ID,
				SessionHash:        decision.SessionHash,
				Model:              model.ID,
				Instructions:       effectiveInstr,
				InputItems:         turnItems,
				OutputItems:        openAIResp.Output,
				Response:           structToMap(openAIResp),
			})
		}
		_ = json.NewEncoder(w).Encode(openAIResp)
		flushWriter(w)
		g.respDir.RecordRequest(buildLogEntry(keyID, keyName, "/v1/responses", "chat_completions", model.ID, decision, false, http.StatusOK, start, ttft.FirstTokenMs(start), usage, "", tel))
		return
	}

	rawResp, rErr := io.ReadAll(io.LimitReader(ttft, 32*1024*1024))
	if rErr != nil {
		status := classifyStreamErrorStatus(ctx)
		if ctx.Err() == nil {
			if headersCommitted {
				writeCommittedJSONError(w, "upstream_error", "read_error", publicMsgStreamInterrupted)
			} else {
				WriteError(w, http.StatusBadGateway, "upstream_error", "read_error", publicMsgStreamInterrupted)
			}
		}
		g.recordFailure(ctx, "/v1/responses", "chat_completions", model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, status, start, rErr.Error(), tel)
		return
	}
	var direct ChatCompletionResponse
	if err := json.Unmarshal(rawResp, &direct); err != nil {
		if headersCommitted {
			writeCommittedJSONError(w, "upstream_error", "invalid_upstream_json", publicMsgInvalidUpstreamResp)
		} else {
			WriteError(w, http.StatusBadGateway, "upstream_error", "invalid_upstream_json", publicMsgInvalidUpstreamResp)
		}
		g.recordFailure(ctx, "/v1/responses", "chat_completions", model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, http.StatusBadGateway, start, err.Error(), tel)
		return
	}
	chatResp = &direct
	if chatResp.ID != "" && !strings.HasPrefix(chatResp.ID, "resp_") {
		respID = "resp_" + strings.ReplaceAll(chatResp.ID, "-", "")
	}
	openAIResp := ChatResponseToOpenAIResponse(chatResp, req, model.ID, respID)
	tel.OutputText = outputTextFromResponseMap(structToMap(openAIResp))
	tel.ToolCalls = toolCallsFromResponse(chatResp)
	tel.collectChatResponse(chatResp)
	usage := usageFromChat(chatResp.Usage)

	if shouldStore {
		g.respDir.Save(&StoredResponse{
			ID:                 openAIResp.ID,
			PreviousResponseID: req.PreviousResponseID,
			AccountID:          decision.Account.ID,
			SessionHash:        decision.SessionHash,
			Model:              model.ID,
			Instructions:       effectiveInstr,
			InputItems:         turnItems,
			OutputItems:        openAIResp.Output,
			Response:           structToMap(openAIResp),
		})
	}
	if headersCommitted {
		_ = json.NewEncoder(w).Encode(openAIResp)
		flushWriter(w)
	} else {
		WriteJSON(w, http.StatusOK, openAIResp)
	}

	g.respDir.RecordRequest(buildLogEntry(keyID, keyName, "/v1/responses", "chat_completions", model.ID, decision, false, http.StatusOK, start, ttft.FirstTokenMs(start), usage, "", tel))
}

func (g *Gateway) handleGetResponse(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	rec, ok := g.respDir.Get(id)
	if !ok || rec.Response == nil {
		WriteError(w, http.StatusNotFound, "invalid_request_error", "response_not_found", fmt.Sprintf("Response %q not found", id))
		return
	}
	WriteJSON(w, http.StatusOK, rec.Response)
}

func (g *Gateway) handleDeleteResponse(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if !g.respDir.Delete(id) {
		WriteError(w, http.StatusNotFound, "invalid_request_error", "response_not_found", fmt.Sprintf("Response %q not found", id))
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"id":      id,
		"object":  "response.deleted",
		"deleted": true,
	})
}

func (g *Gateway) handleGetResponseInputItems(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	rec, ok := g.respDir.Get(id)
	if !ok {
		WriteError(w, http.StatusNotFound, "invalid_request_error", "response_not_found", fmt.Sprintf("Response %q not found", id))
		return
	}
	items := rec.InputItems
	if items == nil {
		items = []map[string]any{}
	}
	firstID := ""
	lastID := ""
	if len(items) > 0 {
		firstID, _ = items[0]["id"].(string)
		lastID, _ = items[len(items)-1]["id"].(string)
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"object":   "list",
		"data":     items,
		"first_id": firstID,
		"last_id":  lastID,
		"has_more": false,
	})
}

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
	PreflightMode   string // "preflight" | "tool_skip" | "disabled"
	SciMasterPrompt bool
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
		Traceparent:      tel.Traceparent,
		InputText:        tel.InputText,
		ToolCalls:        tel.ToolCalls,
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

func (g *Gateway) recordFailure(ctx context.Context, endpoint, upstreamAPI, model, accID, accLabel, routeMode string, stream bool, status int, start time.Time, errMsg string, tel reqTelemetry) {
	keyID, keyName := apiKeyIdentityFromCtx(ctx)
	reqModel := tel.RequestedModel
	if reqModel == model {
		reqModel = ""
	}
	tel.RequestedModel = reqModel
	entry := buildLogEntry(keyID, keyName, endpoint, upstreamAPI, model, nil, stream, status, start, 0, UsageMetrics{}, errMsg, tel)
	entry.AccountID = accID
	entry.AccountLabel = accLabel
	entry.RoutingMode = routeMode
	g.respDir.RecordRequest(entry)
}

func (g *Gateway) effectivePreflightMode(isToolCont bool) string {
	if g.cfg == nil || !g.cfg.Get().Gateway.PreflightMode {
		return "disabled"
	}
	if isToolCont {
		return "tool_skip"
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

// ttftTrackingReader wraps an upstream response body to measure time-to-first-token (TTFT),
// ignoring Bohrium SSE `: heartbeat` comments and leading whitespace.
type ttftTrackingReader struct {
	r            io.Reader
	isSSE        bool
	recorded     bool
	firstTokenAt time.Time
	linePrefix   []byte
	lineBuf      []byte
	out          strings.Builder
	reasoning    strings.Builder
	finishReason string
	tools        map[int]*ToolCallRecord
	toolOrder    []int
}

func newTTFTTracker(r io.Reader, isSSE bool) *ttftTrackingReader {
	return &ttftTrackingReader{
		r:          r,
		isSSE:      isSSE,
		linePrefix: make([]byte, 0, 16),
	}
}

func (t *ttftTrackingReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if n > 0 && t.isSSE {
		t.collect(p[:n])
	}
	if n > 0 && !t.recorded {
		if !t.isSSE {
			if len(bytes.TrimSpace(p[:n])) > 0 {
				t.firstTokenAt = time.Now()
				t.recorded = true
			}
		} else {
			for _, b := range p[:n] {
				if b == '\n' {
					t.linePrefix = t.linePrefix[:0]
					continue
				}
				if b == '\r' {
					continue
				}
				if len(t.linePrefix) < 16 {
					t.linePrefix = append(t.linePrefix, b)
				}
				trimmed := bytes.TrimLeft(t.linePrefix, " \t")
				if bytes.HasPrefix(trimmed, []byte("data:")) {
					t.firstTokenAt = time.Now()
					t.recorded = true
					break
				}
			}
		}
	}
	return n, err
}

// collect accumulates assistant text from SSE frames so telemetry can report the
// same gen_ai.output.messages the desktop client records.
func (t *ttftTrackingReader) collect(chunk []byte) {
	for _, b := range chunk {
		if b != '\n' {
			t.lineBuf = append(t.lineBuf, b)
			continue
		}
		line := bytes.TrimSpace(t.lineBuf)
		t.lineBuf = t.lineBuf[:0]
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
			continue
		}
		var ev struct {
			Type        string         `json:"type"`
			Delta       string         `json:"delta"`
			OutputIndex int            `json:"output_index"`
			Arguments   string         `json:"arguments"`
			Item        map[string]any `json:"item"`
			Response    map[string]any `json:"response"`
			Choices     []struct {
				FinishReason string `json:"finish_reason"`
				Delta        struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
					ToolCalls        []struct {
						Index    *int   `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal(payload, &ev) != nil {
			continue
		}
		switch ev.Type {
		case "response.output_item.added", "response.output_item.done":
			if ev.Item["type"] == "function_call" {
				rec := t.toolAt(ev.OutputIndex)
				if id, _ := ev.Item["call_id"].(string); id != "" {
					rec.ID = id
				}
				if name, _ := ev.Item["name"].(string); name != "" {
					rec.Name = name
				}
				if arguments, _ := ev.Item["arguments"].(string); arguments != "" || ev.Type == "response.output_item.done" {
					rec.Arguments = arguments
				}
			}
		case "response.function_call_arguments.delta":
			t.toolAt(ev.OutputIndex).Arguments += ev.Delta
		case "response.function_call_arguments.done":
			t.toolAt(ev.OutputIndex).Arguments = ev.Arguments
		case "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
			t.reasoning.WriteString(ev.Delta)
		case "response.completed", "response.incomplete", "response.failed":
			t.finishReason = finishReasonFromResponseMap(ev.Response)
			if t.reasoning.Len() == 0 {
				t.reasoning.WriteString(reasoningTextFromResponseMap(ev.Response))
			}
			if t.out.Len() == 0 {
				t.out.WriteString(outputTextFromResponseMap(ev.Response))
			}
			for _, call := range toolCallsFromResponseMap(ev.Response) {
				found := false
				for _, rec := range t.tools {
					if rec.ID == call.ID {
						*rec = call
						found = true
						break
					}
				}
				if !found {
					*t.toolAt(-len(t.toolOrder) - 1) = call
				}
			}
		}
		if ev.Type == "response.output_text.delta" && ev.Delta != "" {
			t.out.WriteString(ev.Delta)
			continue
		}
		for _, c := range ev.Choices {
			t.out.WriteString(c.Delta.Content)
			t.reasoning.WriteString(c.Delta.ReasoningContent)
			if c.FinishReason != "" {
				t.finishReason = c.FinishReason
			}
			for _, tc := range c.Delta.ToolCalls {
				idx := 0
				if tc.Index != nil {
					idx = *tc.Index
				}
				if t.tools == nil {
					t.tools = make(map[int]*ToolCallRecord)
				}
				rec, ok := t.tools[idx]
				if !ok {
					rec = &ToolCallRecord{}
					t.tools[idx] = rec
					t.toolOrder = append(t.toolOrder, idx)
				}
				if tc.ID != "" {
					rec.ID = tc.ID
				}
				if tc.Function.Name != "" {
					rec.Name += tc.Function.Name
				}
				rec.Arguments += tc.Function.Arguments
			}
		}
	}
}

func (t *ttftTrackingReader) toolAt(index int) *ToolCallRecord {
	if t.tools == nil {
		t.tools = make(map[int]*ToolCallRecord)
	}
	if t.tools[index] == nil {
		t.tools[index] = &ToolCallRecord{}
		t.toolOrder = append(t.toolOrder, index)
	}
	return t.tools[index]
}

// ToolCalls returns the tool calls accumulated from the SSE stream.
func (t *ttftTrackingReader) ToolCalls() []ToolCallRecord {
	if t == nil || len(t.tools) == 0 {
		return nil
	}
	out := make([]ToolCallRecord, 0, len(t.toolOrder))
	for _, idx := range t.toolOrder {
		rec := t.tools[idx]
		if rec == nil || strings.TrimSpace(rec.ID) == "" {
			continue
		}
		out = append(out, *rec)
	}
	return out
}

// OutputText returns the assistant text seen in the SSE stream.
func (t *ttftTrackingReader) OutputText() string {
	if t == nil {
		return ""
	}
	return strings.TrimSpace(t.out.String())
}

func (t *ttftTrackingReader) FirstTokenMs(start time.Time) int64 {
	if !t.recorded || t.firstTokenAt.IsZero() {
		return 0
	}
	ms := t.firstTokenAt.Sub(start).Milliseconds()
	if ms < 1 {
		return 1
	}
	return ms
}

func copyUpstreamRequestID(w http.ResponseWriter, resp *http.Response) {
	for _, h := range []string{"X-Request-Id", "Openai-Request-Id"} {
		if v := strings.TrimSpace(resp.Header.Get(h)); v != "" {
			w.Header().Set(h, v)
		}
	}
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
