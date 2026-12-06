package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/openai"
	"bohrium-club-auto/internal/prompts"
	"bohrium-club-auto/internal/store"
)

func (s *Server) handleGatewayAnalytics(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Get()
	retDays := cfg.Gateway.AnalyticsRetentionDays
	if retDays <= 0 {
		retDays = config.DefaultAnalyticsRetentionDays
	}

	rangeDays := 30
	if raw := strings.TrimSpace(r.URL.Query().Get("days")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 && n <= 3650 {
			rangeDays = n
		}
	}
	granularity := strings.TrimSpace(r.URL.Query().Get("granularity"))
	apiKeyID := strings.TrimSpace(r.URL.Query().Get("apiKeyId"))
	model := strings.TrimSpace(r.URL.Query().Get("model"))
	accountID := strings.TrimSpace(r.URL.Query().Get("accountId"))

	analytics, err := s.store.QueryGatewayAnalytics(store.UsageQueryOptions{
		RangeDays:   rangeDays,
		Granularity: granularity,
		APIKeyID:    apiKeyID,
		Model:       model,
		AccountID:   accountID,
		Timezone:    cfg.Schedule.Timezone,
		Now:         time.Now().UTC(),
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	// Merge currently configured API keys so users can filter/see names cleanly even before or after renames.
	keyNameMap := make(map[string]string, len(cfg.Gateway.APIKeys)+2)
	keyNameMap["playground"] = "控制台调试"
	keyNameMap["public"] = "无鉴权访问 (Public)"
	seenKeys := make(map[string]bool, len(analytics.AvailableKeys)+len(cfg.Gateway.APIKeys))
	for _, k := range cfg.Gateway.APIKeys {
		if strings.TrimSpace(k.Name) != "" {
			keyNameMap[k.ID] = strings.TrimSpace(k.Name)
		}
	}
	for i := range analytics.AvailableKeys {
		id := analytics.AvailableKeys[i].ID
		seenKeys[id] = true
		if n, ok := keyNameMap[id]; ok {
			analytics.AvailableKeys[i].Name = n
		}
	}
	for _, k := range cfg.Gateway.APIKeys {
		if !seenKeys[k.ID] {
			name := strings.TrimSpace(k.Name)
			if name == "" {
				name = k.ID
			}
			analytics.AvailableKeys = append(analytics.AvailableKeys, store.FilterOption{ID: k.ID, Name: name})
			seenKeys[k.ID] = true
		}
	}
	for i := range analytics.ByKey {
		if n, ok := keyNameMap[analytics.ByKey[i].ID]; ok {
			analytics.ByKey[i].Name = n
		}
	}
	for i := range analytics.ByKeyModel {
		if n, ok := keyNameMap[analytics.ByKeyModel[i].APIKeyID]; ok {
			analytics.ByKeyModel[i].APIKeyName = n
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                     true,
		"analyticsRetentionDays": retDays,
		"analytics":              analytics,
	})
}

func (s *Server) handleGatewayAnalyticsLogs(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Get()
	q := r.URL.Query()
	rangeDays := 30
	if raw := strings.TrimSpace(q.Get("days")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 && n <= 3650 {
			rangeDays = n
		}
	}
	page, _ := strconv.Atoi(q.Get("page"))
	pageSize, _ := strconv.Atoi(q.Get("pageSize"))

	res, err := s.store.ListGatewayUsageLogs(store.UsageLogsQueryOptions{
		RangeDays: rangeDays,
		APIKeyID:  strings.TrimSpace(q.Get("apiKeyId")),
		Model:     strings.TrimSpace(q.Get("model")),
		AccountID: strings.TrimSpace(q.Get("accountId")),
		Status:    strings.TrimSpace(q.Get("status")),
		Stream:    strings.TrimSpace(q.Get("stream")),
		Origin:    strings.TrimSpace(q.Get("origin")),
		Stage:     strings.TrimSpace(q.Get("stage")),
		Code:      strings.TrimSpace(q.Get("code")),
		Query:     strings.TrimSpace(q.Get("q")),
		Timezone:  cfg.Schedule.Timezone,
		Now:       time.Now().UTC(),
		Page:      page,
		PageSize:  pageSize,
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	// Map current API key names so renamed keys display consistently.
	keyNameMap := map[string]string{
		"playground": "控制台调试",
		"public":     "无鉴权访问 (Public)",
	}
	for _, k := range cfg.Gateway.APIKeys {
		if strings.TrimSpace(k.Name) != "" {
			keyNameMap[k.ID] = strings.TrimSpace(k.Name)
		}
	}
	for i := range res.Items {
		if n, ok := keyNameMap[res.Items[i].APIKeyID]; ok {
			res.Items[i].APIKeyName = n
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"items":      res.Items,
		"total":      res.Total,
		"page":       res.Page,
		"pageSize":   res.PageSize,
		"totalPages": res.TotalPages,
	})
}

// handleGatewayErrorEvent returns the retained diagnostics (request snapshot,
// upstream payload/response, failover chain) for one failed gateway request.
func (s *Server) handleGatewayErrorEvent(w http.ResponseWriter, r *http.Request) {
	requestID := pathParam(r, "requestId")
	ev, ok := s.gateway.ErrorEvent(requestID)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"ok":    false,
			"error": "该请求未留存错误详情（可能未失败、已过保留期或被清理）",
		})
		return
	}
	rawJSON := func(s string) any {
		if s == "" {
			return nil
		}
		var v any
		if json.Unmarshal([]byte(s), &v) != nil {
			return s
		}
		return v
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"event": map[string]any{
			"requestId": ev.RequestID,
			"createdAt": ev.CreatedAt,
			"origin":    ev.Origin,
			"stage":     ev.Stage,
			"code":      ev.Code,
		},
		"request":          rawJSON(ev.RequestJSON),
		"upstreamRequest":  rawJSON(ev.UpstreamRequestJSON),
		"upstreamResponse": rawJSON(ev.UpstreamResponseText),
		"attempts":         rawJSON(ev.AttemptChainJSON),
	})
}

func (s *Server) handleGatewayPurgeAnalytics(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ClearAll bool `json:"clearAll"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	var (
		purged int64
		err    error
	)
	if body.ClearAll {
		purged, err = s.store.ClearGatewayUsageInTimezone(time.Now().UTC(), s.cfg.Get().Schedule.Timezone)
	} else {
		retDays := s.cfg.Get().Gateway.AnalyticsRetentionDays
		if retDays <= 0 {
			retDays = config.DefaultAnalyticsRetentionDays
		}
		purged, err = s.store.PurgeExpiredGatewayUsage(time.Now().UTC(), retDays)
		if err == nil {
			capDays := s.cfg.Get().Gateway.ErrorCaptureRetentionDays
			if capDays <= 0 {
				capDays = config.DefaultErrorCaptureRetentionDays
			}
			_, _ = s.store.PurgeExpiredErrorEvents(time.Now().UTC(), capDays, s.cfg.Get().Gateway.ErrorCaptureTotalLimit())
		}
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"purged": purged,
	})
}

func (s *Server) handleGatewayPreflight(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AccountID string `json:"accountId"`
		Model     string `json:"model"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	allowed, reason, accName, err := s.gateway.Preflight(ctx, body.AccountID, body.Model)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"allowed":     allowed,
		"reason":      reason,
		"accountName": accName,
	})
}

// handleGatewayPlayground lets an authenticated admin test /v1/chat/completions or /v1/responses
// directly from the Web Console using either automatic pool routing or an explicit account override.
func (s *Server) handleGatewayPlayground(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AccountID       string `json:"accountId"` // empty = automatic weighted pool routing
		Endpoint        string `json:"endpoint"`  // "chat" | "responses"
		Model           string `json:"model"`
		Prompt          string `json:"prompt"`
		System          string `json:"system"`
		ReasoningEffort string `json:"reasoningEffort"`
		Stream          bool   `json:"stream"`
		MaxTokens       int    `json:"maxTokens"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	if strings.TrimSpace(body.Prompt) == "" {
		if rnd, pErr := prompts.RandomPlaygroundPrompt(); pErr == nil && rnd != "" {
			body.Prompt = rnd
		} else {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请输入测试提示词"})
			return
		}
	}
	if body.MaxTokens <= 0 {
		body.MaxTokens = 4096
	}

	var (
		targetPath string
		reqPayload map[string]any
	)
	if strings.EqualFold(body.Endpoint, "responses") {
		targetPath = "/v1/responses"
		reqPayload = map[string]any{
			"model":             body.Model,
			"input":             body.Prompt,
			"stream":            body.Stream,
			"max_output_tokens": body.MaxTokens,
		}
		if strings.TrimSpace(body.System) != "" {
			reqPayload["instructions"] = strings.TrimSpace(body.System)
		}
		if strings.TrimSpace(body.ReasoningEffort) != "" {
			reqPayload["reasoning"] = map[string]any{"effort": strings.TrimSpace(body.ReasoningEffort)}
		}
	} else {
		targetPath = "/v1/chat/completions"
		msgs := make([]map[string]any, 0, 2)
		if strings.TrimSpace(body.System) != "" {
			msgs = append(msgs, map[string]any{"role": "system", "content": strings.TrimSpace(body.System)})
		}
		msgs = append(msgs, map[string]any{"role": "user", "content": body.Prompt})
		reqPayload = map[string]any{
			"model":      body.Model,
			"messages":   msgs,
			"stream":     body.Stream,
			"max_tokens": body.MaxTokens,
		}
		if strings.TrimSpace(body.ReasoningEffort) != "" {
			reqPayload["reasoning_effort"] = strings.TrimSpace(body.ReasoningEffort)
		}
	}

	b, _ := json.Marshal(reqPayload)
	subCtx := context.WithValue(r.Context(), chi.RouteCtxKey, nil)
	subCtx = openai.WithCallerKeyIdentity(subCtx, "playground", "控制台调试")
	// The console is admin-authenticated, so failures may carry internal detail
	// that external /v1/* callers never receive.
	subCtx = openai.WithExposeDebug(subCtx)
	if strings.TrimSpace(body.AccountID) != "" {
		subCtx = openai.WithExplicitAccountID(subCtx, body.AccountID)
	}
	subReq, err := http.NewRequestWithContext(subCtx, http.MethodPost, targetPath, bytes.NewReader(b))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	subReq.RemoteAddr = r.RemoteAddr
	subReq.Header.Set("Content-Type", "application/json")
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		subReq.Header.Set("X-Forwarded-For", xff)
	}
	if xri := r.Header.Get("X-Real-IP"); xri != "" {
		subReq.Header.Set("X-Real-IP", xri)
	}
	if ua := r.Header.Get("User-Agent"); ua != "" {
		subReq.Header.Set("User-Agent", ua)
	} else {
		subReq.Header.Set("User-Agent", "Bohrium-Console-Playground")
	}
	gwCfg := s.cfg.Get().Gateway
	for _, k := range gwCfg.APIKeys {
		if k.Enabled && k.Key != "" {
			subReq.Header.Set("Authorization", "Bearer "+k.Key)
			break
		}
	}
	s.router.ServeHTTP(w, subReq)
}
