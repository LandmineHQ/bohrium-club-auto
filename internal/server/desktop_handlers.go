package server

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/desktopcompat"
	"bohrium-club-auto/internal/store"
)

// buildDesktopSettingsView is the console's view of the desktop compatibility
// layer: which profile is active, which profiles an operator may choose, and the
// last read-only upstream probe. It performs no network I/O so the dashboard can
// include it on every poll.
func (s *Server) buildDesktopSettingsView() map[string]any {
	cfg := s.cfg.Get()
	active := s.mgr.ActiveDesktopProfile()

	profiles := make([]map[string]any, 0)
	for _, p := range desktopcompat.SelectableProfiles() {
		profiles = append(profiles, map[string]any{
			"version":         p.Version,
			"label":           p.Label,
			"status":          p.Status,
			"selectable":      true,
			"isDefault":       p.IsDefault(),
			"modelCatalogTag": p.Protocol.ModelCatalogTag,
			"notes":           p.Notes,
		})
	}

	return map[string]any{
		"selectedVersion":  cfg.DesktopVersion,
		"effectiveVersion": active.Version,
		"defaultVersion":   desktopcompat.DefaultVersion(),
		"envOverridden":    s.cfg.DesktopVersionFromEnv(),
		"activeProfile": map[string]any{
			"version":           active.Version,
			"label":             active.Label,
			"modelCatalogTag":   active.Protocol.ModelCatalogTag,
			"runtimeHeader":     active.Protocol.RuntimeHeader,
			"runtimeValue":      active.Protocol.RuntimeValue,
			"executionVersion":  active.Protocol.ExecutionVersion,
			"executionScenario": active.Protocol.ExecutionScenario,
			"loginChannel":      active.Protocol.LoginChannel,
			"serviceVersion":    active.Telemetry.ServiceVersion,
		},
		"profiles": profiles,
		"upstream": s.mgr.GetCachedDesktopUpdateStatus(),
	}
}

// handleGetDesktopVersion reports the active profile without touching upstream.
func (s *Server) handleGetDesktopVersion(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": s.buildDesktopSettingsView()})
}

// handleCheckDesktopUpdate probes the upstream updater surface. It is read-only:
// a newer build is reported for review and never activated here, because
// activation requires a locally verified profile entry.
func (s *Server) handleCheckDesktopUpdate(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	start := time.Now()
	status, err := s.mgr.CheckDesktopUpdate(ctx)
	duration := time.Since(start).Milliseconds()

	message := "上游桌面客户端版本检测完成"
	latest := ""
	if status != nil {
		latest = status.LatestVersion
	}
	switch {
	case err != nil:
		message = "上游桌面客户端版本检测失败: " + err.Error()
	case status != nil && status.ActiveDeprecated:
		message = fmt.Sprintf("当前桌面兼容版本 v%s 已被上游弃用，需核验并切换新版本", status.ActiveVersion)
	case status != nil && status.UpdateAvailable:
		message = fmt.Sprintf("上游已发布 v%s，本地尚未核验，暂不可选择", latest)
	case status != nil && status.Status == bohrium.DesktopUpdateVerifiedNewerAvailable:
		message = fmt.Sprintf("当前为 v%s，上游最新版本 v%s 已通过本地核验，可在设置中切换", status.ActiveVersion, latest)
	case latest != "":
		message = fmt.Sprintf("当前桌面兼容版本与上游一致（v%s）", latest)
	}
	_ = s.store.AppendLog(store.RunLog{
		Trigger:    "manual",
		Action:     "desktop_update",
		Success:    err == nil,
		DurationMs: duration,
		Message:    message,
		Meta: map[string]any{
			"latestVersion": latest,
		},
	})

	payload := map[string]any{
		"ok":     err == nil,
		"data":   s.buildDesktopSettingsView(),
		"result": status,
	}
	if err != nil {
		payload["error"] = err.Error()
		writeJSON(w, http.StatusBadGateway, payload)
		return
	}
	writeJSON(w, http.StatusOK, payload)
}
