package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/deviceprofile"
	"bohrium-club-auto/internal/store"
)

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"version":   s.version,
		"uptimeSec": int64(time.Since(s.startedAt).Seconds()),
		"userAgent": s.httpCli.UserAgent(),
	})
}

func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"authenticated": s.isAdminAuthenticated(r),
		"version":       s.version,
	})
}

func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if !s.limiter.allow(ip) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"ok":    false,
			"error": "尝试次数过多，请 5 分钟后再试",
		})
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	cfg := s.cfg.Get()
	if !verifyPasswordConstantTime(body.Password, cfg.AdminPassword) {
		s.limiter.recordFailure(ip)
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"ok":    false,
			"error": "密码错误",
		})
		return
	}
	s.limiter.reset(ip)
	exp := time.Now().Add(7 * 24 * time.Hour)
	token := signAdminSession(cfg.SessionSecret, passwordFingerprint(cfg.AdminPassword), exp)
	http.SetCookie(w, &http.Cookie{
		Name:     adminCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Expires:  exp,
		MaxAge:   7 * 24 * 3600,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "authenticated": true})
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     adminCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleBohriumSession(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	id := s.resolveTargetAccountID(r, "")
	var session bohrium.SessionStatus
	if id != "" {
		session = s.mgr.ForAccount(id).CheckSession(ctx)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"accountId": id,
		"session":   session,
	})
}

func (s *Server) handleWeChatQR(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	// Reserve the device before asking upstream for a QR code, so the code is
	// issued from the same device that will poll and complete the login. A draw
	// failure is not worth failing the login for: fall back to the shared default
	// and let the scene table stay empty, which makes every later step fall back
	// the same way.
	candidate, drawErr := deviceprofile.Random()
	cli := s.mgr.Ephemeral()
	if drawErr == nil {
		cli = s.mgr.EphemeralWithProfile(candidate)
	}
	qr, err := cli.StartWeChatQR(ctx)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if drawErr == nil {
		if err := s.weChatScenes.remember(qr.SceneID, candidate, time.Now().UTC()); err != nil {
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"ok": false, "error": err.Error()})
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": qr})
}

func (s *Server) handleWeChatPoll(w http.ResponseWriter, r *http.Request) {
	sceneID := strings.TrimSpace(r.URL.Query().Get("sceneId"))
	label := r.URL.Query().Get("label")
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	cli, scope := s.mgr.ForLogin(label)
	if candidate, ok := s.weChatScenes.lookup(sceneID, time.Now().UTC()); ok {
		cli, scope = s.mgr.ForLoginWithProfile(label, candidate)
	}
	res, err := cli.PollWeChatQR(ctx, sceneID)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if res.BindingIdentity != nil {
		id, expiresAt, err := s.weChatBindings.remember(sceneID, *res.BindingIdentity, time.Now().UTC())
		if err != nil {
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		res.BindingID = id
		res.BindingExpiresAt = &expiresAt
	}
	var addedAcc *store.Account
	var isNew bool
	if res.LoggedIn {
		s.weChatScenes.forget(sceneID)
		if acc, created := scope.Result(); acc != nil {
			balCtx, bCancel := context.WithTimeout(ctx, 8*time.Second)
			_, _ = s.mgr.RefreshAccountBalance(balCtx, acc.ID)
			bCancel()
			if fresh, ok, _ := s.store.GetAccount(acc.ID); ok && fresh != nil {
				cp := fresh.Redacted()
				addedAcc = &cp
			} else {
				cp := acc.Redacted()
				addedAcc = &cp
			}
			isNew = created
		}
		if res.Auth != nil {
			redacted := cli.RedactedAuth()
			res.Auth = &redacted
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"data":    res,
		"account": addedAcc,
		"isNew":   isNew,
	})
}

func (s *Server) handleOAuthURL(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Provider string `json:"provider"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	res, err := s.mgr.Ephemeral().GetOAuthURL(ctx, body.Provider)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": res})
}

func (s *Server) handleOAuthVerify(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Provider      string `json:"provider"`
		CallbackInput string `json:"callbackInput"`
		Label         string `json:"label"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	cli, scope := s.mgr.ForLogin(body.Label)
	if _, err := cli.VerifyOAuthCallback(ctx, body.Provider, body.CallbackInput); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.finalizeLoginResponse(ctx, w, scope)
}

func (s *Server) handlePrepareCaptcha(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Scene   string `json:"scene"`   // "otp" | "password"
		Account string `json:"account"` // optional, used by password scene for /api/captcha/check_user
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	res, err := s.mgr.Ephemeral().PrepareCaptcha(ctx, body.Scene, body.Account)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": res})
}

func (s *Server) handleSendCode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Kind         string `json:"kind"`
		Target       string `json:"target"`
		CountryCode  string `json:"countryCode"`
		IsOversea    bool   `json:"isOversea"`
		Ticket       string `json:"ticket"`
		RandStr      string `json:"randStr"`
		CaptchaAppID int64  `json:"captchaAppId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	var proof *bohrium.CaptchaProof
	if strings.TrimSpace(body.Ticket) != "" && strings.TrimSpace(body.RandStr) != "" {
		proof = &bohrium.CaptchaProof{
			Ticket:       body.Ticket,
			RandStr:      body.RandStr,
			CaptchaAppID: body.CaptchaAppID,
		}
	}
	if err := s.mgr.Ephemeral().SendVerifyCode(ctx, body.Kind, body.Target, body.CountryCode, body.IsOversea, proof); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "验证码已发送"})
}

func (s *Server) handleCodeLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Kind        string `json:"kind"`
		Target      string `json:"target"`
		CountryCode string `json:"countryCode"`
		IsOversea   bool   `json:"isOversea"`
		Code        string `json:"code"`
		Label       string `json:"label"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	cli, scope := s.mgr.ForLogin(body.Label)
	if _, err := cli.LoginWithCode(ctx, body.Kind, body.Target, body.CountryCode, body.Code, body.IsOversea); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.finalizeLoginResponse(ctx, w, scope)
}

func (s *Server) handleImportToken(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token string `json:"token"`
		Label string `json:"label"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	cli, scope := s.mgr.ForLogin(body.Label)
	if _, err := cli.ImportToken(ctx, body.Token); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.finalizeLoginResponse(ctx, w, scope)
}

func (s *Server) handlePasswordLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Account      string `json:"account"`
		Password     string `json:"password"`
		Label        string `json:"label"`
		Ticket       string `json:"ticket"`
		RandStr      string `json:"randStr"`
		CaptchaAppID int64  `json:"captchaAppId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	var proof *bohrium.CaptchaProof
	if strings.TrimSpace(body.Ticket) != "" && strings.TrimSpace(body.RandStr) != "" {
		proof = &bohrium.CaptchaProof{
			Ticket:       body.Ticket,
			RandStr:      body.RandStr,
			CaptchaAppID: body.CaptchaAppID,
		}
	}
	cli, scope := s.mgr.ForLogin(body.Label)
	if _, err := cli.LoginWithPassword(ctx, body.Account, body.Password, proof); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.finalizeLoginResponse(ctx, w, scope)
}

func (s *Server) handleBohriumLogout(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AccountID string `json:"accountId"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	id := s.resolveTargetAccountID(r, body.AccountID)
	if id == "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	if err := s.mgr.DeleteAccount(id); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	_ = s.store.AppendLog(store.RunLog{
		Trigger: "manual",
		Action:  "logout",
		Success: true,
		Message: "已清除账号登录凭据: " + id,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
