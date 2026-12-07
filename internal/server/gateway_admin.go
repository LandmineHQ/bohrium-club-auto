package server

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/prompts"
)

const maxModelAliasLength = 64

// validateModelAlias rejects aliases that cannot round-trip through URLs, headers, or
// JSON keys, so a saved mapping always stays addressable on /v1/models/{id}.
func validateModelAlias(alias string) error {
	if alias == "" {
		return fmt.Errorf("映射名不能为空")
	}
	if utf8.RuneCountInString(alias) > maxModelAliasLength {
		return fmt.Errorf("映射名不能超过 %d 个字符", maxModelAliasLength)
	}
	if strings.ContainsAny(alias, " \t\r\n/\\?#%") {
		return fmt.Errorf("映射名不能包含空白字符或 / \\ ? # %% 等字符")
	}
	if config.NormalizeModelID(alias) == "" {
		return fmt.Errorf("映射名不能是 scix/ 前缀等无法识别的名称")
	}
	for _, r := range alias {
		if unicode.IsControl(r) {
			return fmt.Errorf("映射名不能包含控制字符")
		}
	}
	return nil
}

func (s *Server) handleGatewayStatus(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	gwCfg := s.cfg.Get().Gateway
	allViews, summary := s.buildAccountViews()
	poolViews, poolTotalEff, _ := s.gateway.Router().PoolSummary()
	bindings, _ := s.store.ListSessionBindings(time.Now().UTC(), 100)

	// Partition non-pooled candidate accounts for the left drag-and-drop column.
	candidates := make([]AccountSummaryView, 0)
	for _, v := range allViews {
		if !v.PoolEnabled {
			candidates = append(candidates, v)
		}
	}

	var (
		catalog    *bohrium.SciXModelCatalog
		catalogErr string
	)
	if len(allViews) > 0 {
		cat, err := s.gateway.ListCatalog(ctx, false)
		if err != nil {
			catalogErr = err.Error()
		} else {
			catalog = cat
		}
	}

	modelEnabled := gwCfg.ModelEnabled
	if modelEnabled == nil {
		modelEnabled = map[string]bool{}
	}
	modelAliases := gwCfg.ModelAliases
	if modelAliases == nil {
		modelAliases = map[string]string{}
	}

	pgPrompts, _ := prompts.PlaygroundPrompts()
	desktopProfile := s.mgr.ActiveDesktopProfile()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"bohriumLoggedIn": len(allViews) > 0,
		"desktopProfile": map[string]any{
			"version":         desktopProfile.Version,
			"label":           desktopProfile.Label,
			"modelCatalogTag": desktopProfile.Protocol.ModelCatalogTag,
			"runtimeValue":    desktopProfile.Protocol.RuntimeValue,
		},
		"config": map[string]any{
			"enabled":                   gwCfg.Enabled,
			"defaultModel":              gwCfg.DefaultModel,
			"allowNoAuth":               gwCfg.AllowNoAuth,
			"corsOrigins":               gwCfg.CORSOrigins,
			"preflightMode":             gwCfg.PreflightMode,
			"sciMasterPrompt":           gwCfg.SciMasterPrompt,
			"analyticsRetentionDays":    gwCfg.AnalyticsRetentionDays,
			"balanceCurrency":           gwCfg.EffectiveBalanceCurrency(),
			"photonPerCny":              gwCfg.EffectivePhotonPerCNY(),
			"errorCapture":              gwCfg.ErrorCaptureMode(),
			"errorCaptureMaxBytes":      gwCfg.ErrorCaptureLimit(),
			"errorCaptureTotalMaxBytes": gwCfg.ErrorCaptureTotalLimit(),
			"errorCaptureTTLDays":       gwCfg.ErrorCaptureTTLDays(),
			"storeId":                   gwCfg.StoreID,
			"apiKeys":                   s.gatewayAPIKeyViews(gwCfg.APIKeys),
			"modelEnabled":              modelEnabled,
			"modelAliases":              modelAliases,
		},
		"pool": map[string]any{
			"pooled":                poolViews,
			"candidates":            candidates,
			"totalEffectiveBalance": poolTotalEff,
			"activeBindingCount":    len(bindings),
			"ttlDays":               7,
		},
		"accounts":          allViews,
		"accountSummary":    summary,
		"bindings":          bindings,
		"catalog":           catalog,
		"catalogError":      catalogErr,
		"stats":             s.gateway.Stats(),
		"playgroundPrompts": pgPrompts,
	})
}

// handleGatewaySetPool atomically updates which accounts belong to the OpenAI routing pool
// and their order (directly backing drag-and-drop pool management).
func (s *Server) handleGatewaySetPool(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AccountIDs []string `json:"accountIds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	if err := s.store.SetPoolMembership(body.AccountIDs); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	// Quickly fetch initial balance for any newly pooled account that has no snapshot yet.
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	s.mgr.RefreshStaleBalances(ctx, 24*time.Hour)

	allViews, summary := s.buildAccountViews()
	poolViews, poolTotalEff, _ := s.gateway.Router().PoolSummary()
	candidates := make([]AccountSummaryView, 0)
	for _, v := range allViews {
		if !v.PoolEnabled {
			candidates = append(candidates, v)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"pool": map[string]any{
			"pooled":                poolViews,
			"candidates":            candidates,
			"totalEffectiveBalance": poolTotalEff,
			"ttlDays":               7,
		},
		"accounts":       allViews,
		"accountSummary": summary,
		"message":        "OpenAI 路由池已更新",
	})
}

func (s *Server) handleGatewayListBindings(w http.ResponseWriter, r *http.Request) {
	bindings, err := s.store.ListSessionBindings(time.Now().UTC(), 200)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"ttlDays":  7,
		"bindings": bindings,
	})
}

func (s *Server) handleGatewayDeleteBinding(w http.ResponseWriter, r *http.Request) {
	hash := pathParam(r, "hash")
	deleted, err := s.store.DeleteSessionBinding(hash)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if !deleted {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "绑定记录不存在"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": true})
}

func (s *Server) handleGatewayClearBindings(w http.ResponseWriter, r *http.Request) {
	n, err := s.store.ClearSessionBindings()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cleared": n})
}

func (s *Server) handleGatewayRefreshModels(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	cat, err := s.gateway.ListCatalog(ctx, true)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": cat})
}

func (s *Server) handleGatewayUpdateModel(w http.ResponseWriter, r *http.Request) {
	rawID := wildcardParam(r, "id")
	// Accept every identity a client may use for this model: the published alias, a
	// `scix/` prefix in any casing, or the canonical ID. All of them resolve to the same
	// canonical settings key so toggles and mappings never fork.
	key := s.gateway.CanonicalModelID(rawID)
	if key == "" {
		key = config.NormalizeModelID(rawID)
	}
	if key == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "模型 ID 不能为空"})
		return
	}
	var body struct {
		Enabled *bool   `json:"enabled"`
		Alias   *string `json:"alias"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || (body.Enabled == nil && body.Alias == nil) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请提供有效的 enabled 布尔值或 alias 字符串"})
		return
	}

	aliasRequested := ""
	aliasVerified := false
	if body.Alias != nil {
		aliasRequested = strings.TrimSpace(*body.Alias)
		if aliasRequested != "" {
			if err := validateModelAlias(aliasRequested); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			if config.NormalizeModelID(aliasRequested) == config.NormalizeModelID(key) {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "映射名不能与原模型 ID 相同"})
				return
			}
			// A published alias must never name another real model (by ID or by display
			// name), otherwise /v1/models advertises an ID that resolves elsewhere.
			ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
			cat, catErr := s.gateway.ListCatalog(ctx, false)
			cancel()
			if catErr == nil && cat != nil {
				aliasVerified = true
				if m, ok := cat.FindModel(key); !ok || config.NormalizeModelID(m.ID) != config.NormalizeModelID(key) {
					writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "模型 " + key + " 不在当前模型目录中"})
					return
				}
				if other, ok := cat.FindModel(aliasRequested); ok && config.NormalizeModelID(other.ID) != config.NormalizeModelID(key) {
					writeJSON(w, http.StatusBadRequest, map[string]any{
						"ok":    false,
						"error": "映射名 " + aliasRequested + " 与已有模型 " + other.ID + " 的名称或 ID 冲突",
					})
					return
				}
			}
		}
	}

	var conflictErr error
	updated, err := s.cfg.Update(func(c *config.Config) error {
		if body.Enabled != nil {
			if c.Gateway.ModelEnabled == nil {
				c.Gateway.ModelEnabled = make(map[string]bool)
			}
			c.Gateway.ModelEnabled[key] = *body.Enabled
		}
		if body.Alias != nil {
			if aliasRequested == "" {
				delete(c.Gateway.ModelAliases, key)
			} else {
				// Re-check ownership against the live config: another admin may have claimed
				// this alias while the catalog request above was in flight.
				for owner, existing := range c.Gateway.ModelAliases {
					if config.NormalizeModelID(owner) == key {
						continue
					}
					if config.NormalizeModelID(existing) == config.NormalizeModelID(aliasRequested) {
						conflictErr = fmt.Errorf("映射名 %s 已被模型 %s 使用", aliasRequested, owner)
						return conflictErr
					}
				}
				if c.Gateway.ModelAliases == nil {
					c.Gateway.ModelAliases = make(map[string]string)
				}
				c.Gateway.ModelAliases[key] = aliasRequested
			}
			c.Gateway.ModelAliases = config.NormalizeModelAliases(c.Gateway.ModelAliases)
		}
		return nil
	})
	if err != nil {
		if conflictErr != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": conflictErr.Error()})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	resp := map[string]any{
		"ok":           true,
		"modelId":      key,
		"alias":        updated.Gateway.ModelAlias(key),
		"modelEnabled": updated.Gateway.ModelEnabled,
		"modelAliases": updated.Gateway.ModelAliases,
	}
	if body.Alias != nil {
		if aliasRequested != "" {
			// aliasVerified=false tells a scripted caller that no catalog was reachable, so
			// the collision check above could not run.
			resp["aliasVerified"] = aliasVerified
			if updated.Gateway.ModelAlias(key) == "" {
				writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "映射名未能保存，请刷新后重试"})
				return
			}
		}
	}
	if body.Enabled != nil {
		resp["enabled"] = *body.Enabled
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleGatewayUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled                   *bool           `json:"enabled"`
		DefaultModel              *string         `json:"defaultModel"`
		AllowNoAuth               *bool           `json:"allowNoAuth"`
		CORSOrigins               *string         `json:"corsOrigins"`
		PreflightMode             *bool           `json:"preflightMode"`
		SciMasterPrompt           *bool           `json:"sciMasterPrompt"`
		AnalyticsRetentionDays    *int            `json:"analyticsRetentionDays"`
		BalanceCurrency           *string         `json:"balanceCurrency"`
		PhotonPerCNY              *float64        `json:"photonPerCny"`
		ErrorCapture              *string         `json:"errorCapture"`
		ErrorCaptureMaxBytes      *int            `json:"errorCaptureMaxBytes"`
		ErrorCaptureTotalMaxBytes *int            `json:"errorCaptureTotalMaxBytes"`
		ErrorCaptureTTLDays       *int            `json:"errorCaptureTTLDays"`
		ModelEnabled              map[string]bool `json:"modelEnabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	updated, err := s.cfg.Update(func(c *config.Config) error {
		if body.Enabled != nil {
			c.Gateway.Enabled = *body.Enabled
		}
		if body.DefaultModel != nil && strings.TrimSpace(*body.DefaultModel) != "" {
			c.Gateway.DefaultModel = strings.TrimSpace(*body.DefaultModel)
		}
		if body.AllowNoAuth != nil {
			c.Gateway.AllowNoAuth = *body.AllowNoAuth
		}
		if body.CORSOrigins != nil {
			c.Gateway.CORSOrigins = strings.TrimSpace(*body.CORSOrigins)
		}
		if body.PreflightMode != nil {
			c.Gateway.PreflightMode = *body.PreflightMode
		}
		if body.SciMasterPrompt != nil {
			c.Gateway.SciMasterPrompt = *body.SciMasterPrompt
		}
		if body.ModelEnabled != nil {
			nextMap := make(map[string]bool, len(body.ModelEnabled))
			for k, v := range body.ModelEnabled {
				nk := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(k), "scix/"))
				if nk != "" {
					nextMap[nk] = v
				}
			}
			c.Gateway.ModelEnabled = nextMap
		}
		if body.AnalyticsRetentionDays != nil {
			d := *body.AnalyticsRetentionDays
			if d < 1 || d > 3650 {
				return &badInputError{"数据保留天数需在 1 ~ 3650 天之间"}
			}
			c.Gateway.AnalyticsRetentionDays = d
		}
		if body.BalanceCurrency != nil {
			currency := strings.ToUpper(strings.TrimSpace(*body.BalanceCurrency))
			switch currency {
			case config.QuotaUnitPhoton, config.QuotaUnitCNY:
				c.Gateway.BalanceCurrency = currency
			default:
				return &badInputError{"余额展示货币需为 PHOTON 或 CNY"}
			}
		}
		if body.PhotonPerCNY != nil {
			rate := *body.PhotonPerCNY
			if rate <= 0 || math.IsNaN(rate) || math.IsInf(rate, 0) {
				return &badInputError{"每 1 元对应光子数必须为大于 0 的有限数值"}
			}
			c.Gateway.PhotonPerCNY = rate
		}
		if body.ErrorCapture != nil {
			mode := strings.ToLower(strings.TrimSpace(*body.ErrorCapture))
			switch mode {
			case "off", "summary", "full":
				c.Gateway.ErrorCapture = mode
			default:
				return &badInputError{"错误取证档位需为 off、summary 或 full"}
			}
		}
		if body.ErrorCaptureMaxBytes != nil {
			n := *body.ErrorCaptureMaxBytes
			if n < config.MinErrorCaptureMaxBytes || n > config.MaxErrorCaptureMaxBytes {
				return &badInputError{"错误取证单次上限需在 64 KiB ~ 64 MiB 之间"}
			}
			c.Gateway.ErrorCaptureMaxBytes = n
		}
		if body.ErrorCaptureTotalMaxBytes != nil {
			n := *body.ErrorCaptureTotalMaxBytes
			if n < config.MinErrorCaptureTotalMaxBytes || n > config.MaxErrorCaptureTotalMaxBytes {
				return &badInputError{"错误取证总容量需在 1 MiB ~ 256 MiB 之间"}
			}
			c.Gateway.ErrorCaptureTotalMaxBytes = n
		}
		if body.ErrorCaptureTTLDays != nil {
			d := *body.ErrorCaptureTTLDays
			if d < 1 || d > 365 {
				return &badInputError{"错误取证保留天数需在 1 ~ 365 天之间"}
			}
			c.Gateway.ErrorCaptureRetentionDays = d
		}
		return nil
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	var purged int64
	if body.AnalyticsRetentionDays != nil {
		purged, _ = s.store.PurgeExpiredGatewayUsage(time.Now().UTC(), updated.Gateway.AnalyticsRetentionDays)
	}
	if body.ErrorCaptureTTLDays != nil || body.ErrorCaptureTotalMaxBytes != nil {
		n, _ := s.store.PurgeExpiredErrorEvents(time.Now().UTC(), updated.Gateway.ErrorCaptureTTLDays(), updated.Gateway.ErrorCaptureTotalLimit())
		purged += n
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"config":  updated.Gateway,
		"purged":  purged,
		"message": "OpenAI 网关配置已保存并立即生效",
	})
}
