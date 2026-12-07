package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/desktopcompat"
	"bohrium-club-auto/internal/prompts"
	"bohrium-club-auto/internal/recon"
	"bohrium-club-auto/internal/store"
)

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()

	views, summary := s.buildAccountViews()
	selectedID := strings.TrimSpace(r.URL.Query().Get("accountId"))
	if selectedID == "" && len(views) > 0 {
		selectedID = views[0].ID
	}

	var (
		session          bohrium.SessionStatus
		tasksResp        *bohrium.DailyTasksResponse
		tasksErr         string
		assetsResp       *bohrium.PointsAndCapacity
		assetsErr        string
		clientBenefit    *bohrium.ClientLoginBenefitStatus
		clientBenefitErr string
	)
	if selectedID != "" {
		cli := s.mgr.ForAccount(selectedID)
		session = cli.CheckSession(ctx)
		if session.HasToken {
			if t, err := cli.ListDailyTasks(ctx); err != nil {
				tasksErr = err.Error()
			} else {
				tasksResp = t
			}
			if a, err := s.mgr.RefreshAccountBalance(ctx, selectedID); err != nil {
				assetsErr = err.Error()
			} else {
				assetsResp = a
			}
			if cb, err := cli.PeekClientLoginBenefitStatus(ctx); err != nil {
				clientBenefitErr = err.Error()
			} else {
				clientBenefit = cb
			}
		}
		// Always recompute account views so any nickname/profile/balance sync from CheckSession or RefreshAccountBalance is reflected immediately.
		views, summary = s.buildAccountViews()
	}

	cachedPDFs, customPDFs := s.mgr.Ephemeral().CountCachedPDFs()
	cfg := s.cfg.Get()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                 true,
		"version":            s.version,
		"userAgent":          s.httpCli.UserAgent(),
		"selectedAccountId":  selectedID,
		"accounts":           views,
		"accountSummary":     summary,
		"session":            session,
		"tasks":              tasksResp,
		"tasksError":         tasksErr,
		"assets":             assetsResp,
		"assetsError":        assetsErr,
		"clientBenefit":      clientBenefit,
		"clientBenefitError": clientBenefitErr,
		"scheduler":          s.scheduler.Status(),
		"activeJobs":         s.scheduler.ActiveTaskJobs(),
		"promptStats":        prompts.GetStats(),
		"pdfStats": map[string]int{
			"cached": cachedPDFs,
			"custom": customPDFs,
		},
		"reconDir": cfg.ReconDir,
		"desktop":  s.buildDesktopSettingsView(),
		"logs":     s.store.GetLogs(40),
	})
}

func (s *Server) handleGetTasks(w http.ResponseWriter, r *http.Request) {
	id := s.resolveTargetAccountID(r, "")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "尚未登录任何账号"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	tasks, err := s.mgr.ForAccount(id).ListDailyTasks(ctx)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accountId": id, "data": tasks})
}

func (s *Server) handleGetAssets(w http.ResponseWriter, r *http.Request) {
	id := s.resolveTargetAccountID(r, "")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "尚未登录任何账号"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	assets, err := s.mgr.RefreshAccountBalance(ctx, id)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accountId": id, "data": assets})
}

func (s *Server) handleGetLogs(w http.ResponseWriter, r *http.Request) {
	limit := 80
	if q := r.URL.Query().Get("limit"); q != "" {
		if n, err := strconv.Atoi(q); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	accID := strings.TrimSpace(r.URL.Query().Get("accountId"))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"data": s.store.GetLogsFiltered(accID, limit),
	})
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Get()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"data": map[string]any{
			"userAgent":     cfg.UserAgent,
			"proxyUrl":      cfg.ProxyURL,
			"schedule":      cfg.Schedule,
			"taskDelaySec":  cfg.TaskDelaySec,
			"cancelAfterMs": cfg.CancelAfterMs,
			"reconDir":      cfg.ReconDir,
			"desktop":       s.buildDesktopSettingsView(),
		},
	})
}

func (s *Server) handleUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		UserAgent        *string                `json:"userAgent"`
		ProxyURL         *string                `json:"proxyUrl"`
		TaskDelaySec     *int                   `json:"taskDelaySec"`
		CancelAfterMs    *int                   `json:"cancelAfterMs"`
		Schedule         *config.ScheduleConfig `json:"schedule"`
		DesktopVersion   *string                `json:"desktopVersion"`
		NewAdminPassword string                 `json:"newAdminPassword"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}

	// The desktop version gate runs before any field is written: a version that has
	// not been verified locally must never reach config.json, whatever else the
	// request carries.
	requestedDesktopVersion := ""
	if body.DesktopVersion != nil {
		requestedDesktopVersion = strings.TrimSpace(*body.DesktopVersion)
		if !desktopcompat.IsSelectable(requestedDesktopVersion) {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"ok":    false,
				"error": fmt.Sprintf("桌面客户端版本 %q 尚未通过本地接口核验，不可选择", requestedDesktopVersion),
			})
			return
		}
	}

	pwChanged := false
	updated, err := s.cfg.Update(func(c *config.Config) error {
		if body.UserAgent != nil && strings.TrimSpace(*body.UserAgent) != "" {
			c.UserAgent = strings.TrimSpace(*body.UserAgent)
		}
		if body.ProxyURL != nil {
			c.ProxyURL = strings.TrimSpace(*body.ProxyURL)
		}
		if body.TaskDelaySec != nil && *body.TaskDelaySec >= 0 && *body.TaskDelaySec <= 60 {
			c.TaskDelaySec = *body.TaskDelaySec
		}
		if body.CancelAfterMs != nil && *body.CancelAfterMs >= 100 && *body.CancelAfterMs <= 10000 {
			c.CancelAfterMs = *body.CancelAfterMs
		}
		if body.Schedule != nil {
			if body.Schedule.TimeHHMM != "" && !config.ValidHHMM(body.Schedule.TimeHHMM) {
				return &badInputError{"定时时间格式需为 HH:MM（例如 08:15）"}
			}
			c.Schedule.Enabled = body.Schedule.Enabled
			if body.Schedule.TimeHHMM != "" {
				c.Schedule.TimeHHMM = body.Schedule.TimeHHMM
			}
			if body.Schedule.Timezone != "" {
				c.Schedule.Timezone = body.Schedule.Timezone
			}
			if body.Schedule.JitterMinutes >= 0 && body.Schedule.JitterMinutes <= 720 {
				c.Schedule.JitterMinutes = body.Schedule.JitterMinutes
			}
			c.Schedule.AutoClaim = body.Schedule.AutoClaim
			c.Schedule.AutoRefresh = body.Schedule.AutoRefresh
		}
		if requestedDesktopVersion != "" {
			c.DesktopVersion = requestedDesktopVersion
		}
		if strings.TrimSpace(body.NewAdminPassword) != "" {
			if len(body.NewAdminPassword) < 6 {
				return &badInputError{"新管理员密码至少需要 6 个字符"}
			}
			c.AdminPassword = strings.TrimSpace(body.NewAdminPassword)
			pwChanged = true
		}
		return nil
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	// A desktop version switch changes the catalog tag and the emitted telemetry
	// identity, so a catalog cached under the previous profile must be dropped
	// before the next request is served.
	if requestedDesktopVersion != "" {
		s.mgr.InvalidateSciXCatalogCaches()
		_ = s.store.AppendLog(store.RunLog{
			Trigger: "manual",
			Action:  "desktop_version",
			Success: true,
			Message: fmt.Sprintf("桌面客户端兼容版本切换为 v%s", updated.EffectiveDesktopVersion()),
			Meta:    map[string]any{"desktopVersion": updated.EffectiveDesktopVersion()},
		})
	}

	if pwChanged {
		exp := time.Now().Add(7 * 24 * time.Hour)
		tok := signAdminSession(updated.SessionSecret, passwordFingerprint(updated.AdminPassword), exp)
		http.SetCookie(w, &http.Cookie{
			Name:     adminCookieName,
			Value:    tok,
			Path:     "/",
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
			Expires:  exp,
			MaxAge:   7 * 24 * 3600,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"scheduler": s.scheduler.Status(),
		"desktop":   s.buildDesktopSettingsView(),
		"message":   "配置已保存（修改代理或 UA 需重启服务生效）",
	})
}

func (s *Server) handlePromptCatalog(w http.ResponseWriter, r *http.Request) {
	papers, _ := prompts.Papers()
	cached, custom := s.mgr.Ephemeral().CountCachedPDFs()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"stats":  prompts.GetStats(),
		"cached": cached,
		"custom": custom,
		"papers": papers,
	})
}

func (s *Server) handleReconStatus(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Get()
	opts := recon.NormalizeOptions(recon.Options{OutDir: cfg.ReconDir})
	m, err := recon.LoadManifest(opts.ManifestPath)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":             true,
			"baselineExists": false,
			"manifestPath":   opts.ManifestPath,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"baselineExists": true,
		"manifestPath":   opts.ManifestPath,
		"fetchedAt":      m.FetchedAt,
		"assetCount":     len(m.Assets),
		"totalBytes":     m.TotalBytes,
		"targets":        m.Targets,
		"markers":        m.Markers,
	})
}

func (s *Server) handleReconPull(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Get()
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	start := time.Now()
	manifest, err := recon.TakeSnapshot(ctx, recon.Options{
		OutDir:    cfg.ReconDir,
		UserAgent: cfg.UserAgent,
		ProxyURL:  cfg.ProxyURL,
		MaxAssets: 120,
		DelayMs:   60,
		Tolerant:  true,
	}, true)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	_ = s.store.AppendLog(store.RunLog{
		Trigger:    "manual",
		Action:     "recon",
		Success:    true,
		DurationMs: time.Since(start).Milliseconds(),
		Message:    "已拉取 Bohrium 前端基线快照（资源数: " + strconv.Itoa(len(manifest.Assets)) + "）",
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": manifest})
}

func (s *Server) handleReconDiff(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Get()
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	start := time.Now()
	diff, err := recon.CompareLive(ctx, recon.Options{
		OutDir:    cfg.ReconDir,
		UserAgent: cfg.UserAgent,
		ProxyURL:  cfg.ProxyURL,
		MaxAssets: 120,
		DelayMs:   60,
		Tolerant:  true,
	})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	_ = s.store.AppendLog(store.RunLog{
		Trigger:    "manual",
		Action:     "recon",
		Success:    true,
		DurationMs: time.Since(start).Milliseconds(),
		Message:    diff.Summary,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": diff})
}
