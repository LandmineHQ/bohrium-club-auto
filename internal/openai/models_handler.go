package openai

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"bohrium-club-auto/internal/bohrium"
)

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
	// An admin may preflight a model by the alias it is published under, which outranks a
	// display-name match on another model exactly as it does on the request path.
	target := modelID
	if canonical := g.canonicalModelID(modelID); canonical != "" {
		target = canonical
	}
	resolved, _, err := cli.ResolveSciXModel(ctx, target)
	if err != nil && target != modelID {
		resolved, _, err = cli.ResolveSciXModel(ctx, modelID)
	}
	if err != nil {
		return false, "", accName, err
	}
	allowed, reason, err := cli.SciXBillingPreflight(ctx, resolved.ID, bohrium.NewTraceparent())
	return allowed, reason, accName, err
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
		if !g.IsModelEnabled(m) || !g.keyAllowsCatalogModel(ctx, cat, m.ID) {
			continue
		}
		list.Data = append(list.Data, g.toOpenAIModelView(m))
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
			if m, ok := g.findCatalogModel(cat, cand); ok && g.IsModelEnabled(m) && g.keyAllowsCatalogModel(ctx, cat, m.ID) {
				return m, cat, nil
			}
		}
		return bohrium.SciXModel{}, cat, &modelDisabledError{msg: "no enabled models available in gateway settings"}
	}

	// Resolution precedence lives in findCatalogModel: an exact catalog ID wins so a stale
	// alias can never shadow a real model, an exact alias beats the display-name fallback,
	// and only a name the catalog cannot resolve is retried against a refreshed catalog.
	m, ok := g.findCatalogModel(cat, req)
	if !ok && time.Since(cat.FetchedAt) > 5*time.Second {
		if fresh, rErr := cli.GetSciXModelCatalog(ctx, true); rErr == nil {
			cat = fresh
			m, ok = g.findCatalogModel(cat, req)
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
			msg:     fmt.Sprintf("model %q is disabled in gateway settings", g.exposedModelID(m.ID)),
		}
	}
	if !g.keyAllowsCatalogModel(ctx, cat, m.ID) {
		return bohrium.SciXModel{}, cat, rejectModelNotAllowed(g.exposedModelID(m.ID))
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
	id := wildcardParam(r, "id")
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
	WriteJSON(w, http.StatusOK, g.toOpenAIModelView(m))
}

// BalanceCurrencyInfo matches the balance_infos convention used by OpenAI-compatible gateways.
type BalanceCurrencyInfo struct {
	Currency        string `json:"currency"`
	TotalBalance    string `json:"total_balance"`
	GrantedBalance  string `json:"granted_balance"`
	ToppedUpBalance string `json:"topped_up_balance"`
}
