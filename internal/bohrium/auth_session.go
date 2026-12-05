package bohrium

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"bohrium-club-auto/internal/store"
)

// CompleteLogin validates a brmToken, fetches user info & club session (auto-enrolling if needed), and persists AuthState.
func (c *Client) CompleteLogin(ctx context.Context, rawToken, method string) (*store.AuthState, error) {
	token := CleanToken(rawToken)
	claims, err := ParseJWTClaims(token)
	if err != nil {
		return nil, fmt.Errorf("解析 brmToken 失败: %w", err)
	}

	now := time.Now().UTC()
	auth := store.AuthState{
		Token:         token,
		UserID:        claims.UserID,
		OrgID:         claims.OrgID,
		UserType:      claims.UserType,
		ExpiresAt:     claims.ExpiresAt,
		LastLoginAt:   now,
		LastRefreshAt: now,
		LoginMethod:   method,
	}

	// Fetch account profile from www.bohrium.com (/bohrapi/v1/account/info)
	profileOK, explicitNick, _ := c.fetchAccountProfile(ctx, token, &auth)

	// Check club.bohrium.com session & auto-enroll binding if logged in but not yet bound.
	clubInfo, err := c.checkClubSession(ctx, token)
	clubLoggedIn := false
	if err == nil {
		clubLoggedIn = clubInfo.LoggedIn
		applyClubSessionProfile(&auth, clubInfo, explicitNick)
		clubBound := clubInfo.Bound
		if clubLoggedIn && !clubBound {
			if enrollErr := c.enrollClub(ctx, token); enrollErr == nil {
				clubBound = true
			}
		}
		auth.ClubBound = clubBound
	}

	if err := validateResolvedTokenIdentity(&auth, profileOK, clubLoggedIn); err != nil {
		return nil, err
	}

	if err := c.store.SetAuth(auth); err != nil {
		return nil, fmt.Errorf("保存登录状态失败: %w", err)
	}
	_ = c.store.AppendLog(store.RunLog{
		Trigger: "manual",
		Action:  "login",
		Success: true,
		Message: fmt.Sprintf("登录成功（方式: %s，用户: %s / UID %d）", method, nonEmpty(auth.Nickname, "Bohrium用户"), auth.UserID),
	})
	return &auth, nil
}

// PreviewToken validates a pasted brmToken and returns its decoded identity plus any profile
// fields the upstream exposes, without persisting credentials, writing logs, or enrolling the
// account into the community. It is the read-only half of the batch-import confirmation step.
func (c *Client) PreviewToken(ctx context.Context, rawToken string) (*store.AuthState, error) {
	token := CleanToken(rawToken)
	if token == "" {
		return nil, fmt.Errorf("brmToken 不能为空")
	}
	claims, err := ParseJWTClaims(token)
	if err != nil {
		return nil, fmt.Errorf("解析 brmToken 失败: %w", err)
	}
	if !claims.ExpiresAt.IsZero() && !claims.ExpiresAt.After(time.Now()) {
		return nil, fmt.Errorf("brmToken 已于 %s 过期", claims.ExpiresAt.Local().Format(time.RFC3339))
	}
	auth := store.AuthState{
		Token:         token,
		UserID:        claims.UserID,
		OrgID:         claims.OrgID,
		UserType:      claims.UserType,
		ExpiresAt:     claims.ExpiresAt,
		LoginMethod:   "manual_token",
		LastLoginAt:   time.Now().UTC(),
		LastRefreshAt: time.Now().UTC(),
	}
	profileOK, explicitNick, _ := c.fetchAccountProfile(ctx, token, &auth)
	clubLoggedIn := false
	if clubInfo, clubErr := c.checkClubSession(ctx, token); clubErr == nil {
		clubLoggedIn = clubInfo.LoggedIn
		applyClubSessionProfile(&auth, clubInfo, explicitNick)
	}
	if err := validateResolvedTokenIdentity(&auth, profileOK, clubLoggedIn); err != nil {
		return nil, err
	}
	return &auth, nil
}

// validateResolvedTokenIdentity refuses a structurally decodable JWT that no upstream identity
// endpoint confirmed. An unverified token must never overwrite an existing account's credentials;
// a profile lookup or an explicit club logged-in session is sufficient proof.
func validateResolvedTokenIdentity(auth *store.AuthState, profileOK, clubLoggedIn bool) error {
	if auth == nil {
		return fmt.Errorf("brmToken 未能解析出账号信息")
	}
	expired := !auth.ExpiresAt.IsZero() && time.Now().After(auth.ExpiresAt)
	if !profileOK && !clubLoggedIn {
		if expired {
			return fmt.Errorf("brmToken 已于 %s 过期，请重新登录", auth.ExpiresAt.Local().Format(time.RFC3339))
		}
		return fmt.Errorf("brmToken 未通过上游身份校验，请确认 Token 有效")
	}
	if !clubLoggedIn && expired {
		return fmt.Errorf("brmToken 已于 %s 过期，请重新登录", auth.ExpiresAt.Local().Format(time.RFC3339))
	}
	return nil
}

// RefreshToken calls /platform-gateway/v1/account/refresh_token to extend the active JWT session.
func (c *Client) RefreshToken(ctx context.Context, trigger string) (*store.AuthState, error) {
	start := time.Now()
	auth := c.store.GetAuth()
	if auth.Token == "" {
		return nil, fmt.Errorf("尚未登录 Bohrium 账号")
	}

	u := c.endpoints.WWWBase + "/platform-gateway/v1/account/refresh_token"
	resp, err := c.http.DoJSON(ctx, http.MethodPost, u, map[string]any{
		"businessLine": "bohrium",
		"token":        auth.Token,
	}, c.wwwHeaders(auth.Token, ""))
	if err != nil {
		return nil, fmt.Errorf("refresh_token 请求失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("refresh_token HTTP %d: %s", resp.StatusCode, truncateText(string(resp.Body), 200))
	}

	var parsed map[string]any
	if err := json.Unmarshal(resp.Body, &parsed); err != nil {
		return nil, fmt.Errorf("解析 refresh_token 响应失败: %w", err)
	}
	if code := int(asInt64(parsed["code"])); code != 0 {
		return nil, fmt.Errorf("refresh_token 返回错误 code=%d: %s", code, asString(parsed["msg"]))
	}

	newToken := extractTokenFromResponse(resp.Headers, asMap(parsed["data"]))
	if newToken == "" {
		// Some responses return token directly as string in data
		if s, ok := parsed["data"].(string); ok && strings.Count(s, ".") == 2 {
			newToken = CleanToken(s)
		}
	}
	if newToken == "" {
		return nil, fmt.Errorf("refresh_token 响应未包含新 token")
	}

	claims, err := ParseJWTClaims(newToken)
	if err != nil {
		return nil, fmt.Errorf("解析刷新后的 JWT 失败: %w", err)
	}
	auth.Token = newToken
	if claims.UserID > 0 {
		auth.UserID = claims.UserID
	}
	if claims.OrgID > 0 {
		auth.OrgID = claims.OrgID
	}
	if !claims.ExpiresAt.IsZero() {
		auth.ExpiresAt = claims.ExpiresAt
	}
	auth.LastRefreshAt = time.Now().UTC()
	if auth.Nickname == "" {
		_, _, _ = c.fetchAccountProfile(ctx, newToken, &auth)
	}

	if err := c.store.SetAuth(auth); err != nil {
		return nil, err
	}
	_ = c.store.AppendLog(store.RunLog{
		Trigger:    trigger,
		Action:     "refresh_token",
		Success:    true,
		DurationMs: time.Since(start).Milliseconds(),
		Message:    fmt.Sprintf("Token 自动续期成功，新有效期至 %s", auth.ExpiresAt.Local().Format("2006-01-02 15:04:05")),
	})
	return &auth, nil
}

// SyncProfile refreshes the persisted account profile (nickname, avatar, email, phone) from Bohrium upstream APIs.
func (c *Client) SyncProfile(ctx context.Context) (*store.AuthState, bool, error) {
	auth := c.store.GetAuth()
	if auth.Token == "" {
		return nil, false, fmt.Errorf("尚未登录 Bohrium 账号")
	}
	ok, explicitNick, changed := c.fetchAccountProfile(ctx, auth.Token, &auth)
	if !ok || auth.Nickname == "" || !explicitNick {
		if clubInfo, err := c.checkClubSession(ctx, auth.Token); err == nil && clubInfo.LoggedIn {
			if applyClubSessionProfile(&auth, clubInfo, explicitNick) {
				changed = true
			}
			if clubInfo.Bound && !auth.ClubBound {
				auth.ClubBound = true
				changed = true
			}
		}
	}
	if changed {
		if err := c.store.SetAuth(auth); err != nil {
			return &auth, false, err
		}
	}
	return &auth, changed, nil
}

// CheckSession checks whether the currently persisted token is valid on club.bohrium.com
// and automatically backfills missing profile fields (such as nickname) from Bohrium APIs.
func (c *Client) CheckSession(ctx context.Context) SessionStatus {
	auth := c.store.GetAuth()
	st := SessionStatus{
		HasToken: auth.Token != "",
		Auth:     redactedAuth(auth),
	}
	if !auth.ExpiresAt.IsZero() {
		st.ExpiresInSec = int64(time.Until(auth.ExpiresAt).Seconds())
	}
	if auth.Token == "" {
		return st
	}
	clubInfo, err := c.checkClubSession(ctx, auth.Token)
	if err != nil {
		st.Error = err.Error()
		return st
	}
	st.ClubLoggedIn = clubInfo.LoggedIn
	st.ClubBound = clubInfo.Bound
	st.Valid = clubInfo.LoggedIn

	dirty := false
	if clubInfo.LoggedIn && !clubInfo.Bound {
		if c.enrollClub(ctx, auth.Token) == nil {
			st.ClubBound = true
			auth.ClubBound = true
			dirty = true
		}
	} else if clubInfo.Bound && !auth.ClubBound {
		auth.ClubBound = true
		dirty = true
	}

	explicitNick := false
	if clubInfo.LoggedIn && (strings.TrimSpace(auth.Nickname) == "" || (auth.Email == "" && auth.Phone == "")) {
		if _, exp, changed := c.fetchAccountProfile(ctx, auth.Token, &auth); changed {
			dirty = true
			explicitNick = exp
		} else {
			explicitNick = exp
		}
	}
	if clubInfo.LoggedIn && applyClubSessionProfile(&auth, clubInfo, explicitNick) {
		dirty = true
	}
	if dirty {
		_ = c.store.SetAuth(auth)
		st.Auth = redactedAuth(auth)
	}
	return st
}

// RedactedAuth returns AuthState without leaking the full JWT token over APIs.
func (c *Client) RedactedAuth() store.AuthState {
	return redactedAuth(c.store.GetAuth())
}

func redactedAuth(a store.AuthState) store.AuthState {
	out := a
	if len(out.Token) > 16 {
		out.Token = out.Token[:8] + "..." + out.Token[len(out.Token)-6:]
	} else if out.Token != "" {
		out.Token = "***"
	}
	return out
}

type clubSessionInfo struct {
	LoggedIn     bool
	Bound        bool
	ExplicitNick string // binding.nickname (custom Club nickname, nullable upstream)
	FallbackName string // binding.name / binding.platform_username / profile.name / profile.username
	Email        string
	Phone        string
}

func (ci clubSessionInfo) bestNickname() string {
	if s := strings.TrimSpace(ci.ExplicitNick); s != "" {
		return s
	}
	return strings.TrimSpace(ci.FallbackName)
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

// applyAccountInfo maps /bohrapi/v1/account/info's real Bohrium response schema onto auth.
// Bohrium returns nested extend.nickName (custom display name), userName (primary username, e.g. "bohr68859c"),
// weChatNickname, userNameEn, userExtId, and avatarUrl (not top-level name/nickname/avatar).
func applyAccountInfo(auth *store.AuthState, data map[string]any) (explicitNick bool, changed bool) {
	if auth == nil || data == nil {
		return false, false
	}
	if uid := asInt64(data["user_id"]); uid > 0 && auth.UserID == 0 {
		auth.UserID = uid
		changed = true
	}
	if uid := asInt64(data["userId"]); uid > 0 && auth.UserID == 0 {
		auth.UserID = uid
		changed = true
	}
	if oid := asInt64(data["org_id"]); oid > 0 && auth.OrgID == 0 {
		auth.OrgID = oid
		changed = true
	}
	if oid := asInt64(data["orgId"]); oid > 0 && auth.OrgID == 0 {
		auth.OrgID = oid
		changed = true
	}

	ext := asMap(data["extend"])
	nick := ""
	if ext != nil {
		nick = firstNonEmptyString(asString(ext["nickName"]), asString(ext["nickname"]))
	}
	if nick == "" {
		nick = firstNonEmptyString(asString(data["nickName"]), asString(data["nickname"]))
	}
	if nick != "" {
		explicitNick = true
	} else {
		nick = firstNonEmptyString(
			asString(data["userName"]),
			asString(data["name"]),
			asString(data["weChatNickname"]),
			asString(data["userNameEn"]),
			asString(data["userExtId"]),
		)
	}
	if nick != "" && auth.Nickname != nick {
		auth.Nickname = nick
		changed = true
	}
	if phone := strings.TrimSpace(asString(data["phone"])); phone != "" && auth.Phone != phone {
		auth.Phone = phone
		changed = true
	}
	if email := strings.TrimSpace(asString(data["email"])); email != "" && auth.Email != email {
		auth.Email = email
		changed = true
	}
	if avatar := firstNonEmptyString(asString(data["avatarUrl"]), asString(data["avatar"])); avatar != "" && auth.Avatar != avatar {
		auth.Avatar = avatar
		changed = true
	}
	return explicitNick, changed
}

func applyClubSessionProfile(auth *store.AuthState, clubInfo clubSessionInfo, hasExplicitBohriumNick bool) bool {
	if auth == nil {
		return false
	}
	changed := false
	if !hasExplicitBohriumNick && strings.TrimSpace(clubInfo.ExplicitNick) != "" && auth.Nickname != strings.TrimSpace(clubInfo.ExplicitNick) {
		auth.Nickname = strings.TrimSpace(clubInfo.ExplicitNick)
		changed = true
	} else if strings.TrimSpace(auth.Nickname) == "" {
		if n := clubInfo.bestNickname(); n != "" {
			auth.Nickname = n
			changed = true
		}
	}
	if auth.Email == "" && strings.TrimSpace(clubInfo.Email) != "" {
		auth.Email = strings.TrimSpace(clubInfo.Email)
		changed = true
	}
	if auth.Phone == "" && strings.TrimSpace(clubInfo.Phone) != "" {
		auth.Phone = strings.TrimSpace(clubInfo.Phone)
		changed = true
	}
	return changed
}

func (c *Client) fetchAccountProfile(ctx context.Context, token string, auth *store.AuthState) (ok bool, explicitNick bool, changed bool) {
	infoResp, err := c.http.DoJSON(ctx, http.MethodGet, c.endpoints.WWWBase+"/bohrapi/v1/account/info", nil, c.wwwHeaders(token, ""))
	if err != nil || infoResp.StatusCode != http.StatusOK {
		return false, false, false
	}
	var body map[string]any
	if json.Unmarshal(infoResp.Body, &body) != nil || int(asInt64(body["code"])) != 0 {
		return false, false, false
	}
	data := asMap(body["data"])
	if data == nil {
		return false, false, false
	}
	exp, ch := applyAccountInfo(auth, data)
	return true, exp, ch
}

func (c *Client) checkClubSession(ctx context.Context, token string) (clubSessionInfo, error) {
	var info clubSessionInfo
	resp, err := c.http.DoJSON(ctx, http.MethodGet, c.endpoints.ClubBase+"/api/platform/session", nil, c.clubHeaders(token))
	if err != nil {
		return info, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return info, nil
	}
	if resp.StatusCode != http.StatusOK {
		return info, fmt.Errorf("club session HTTP %d", resp.StatusCode)
	}
	var parsed map[string]any
	if err := json.Unmarshal(resp.Body, &parsed); err != nil {
		return info, err
	}
	info.LoggedIn = asBool(parsed["logged_in"])
	binding := asMap(parsed["binding"])
	profile := asMap(parsed["profile"])
	if binding != nil && len(binding) > 0 {
		info.Bound = true
		info.ExplicitNick = strings.TrimSpace(asString(binding["nickname"]))
		info.FallbackName = firstNonEmptyString(
			asString(binding["name"]),
			asString(binding["platform_username"]),
		)
		info.Phone = strings.TrimSpace(asString(binding["bohr_phone"]))
	}
	if profile != nil {
		if info.ExplicitNick == "" {
			info.ExplicitNick = strings.TrimSpace(asString(profile["nickname"]))
		}
		if info.FallbackName == "" {
			info.FallbackName = firstNonEmptyString(
				asString(profile["name"]),
				asString(profile["username"]),
			)
		}
		if info.Email == "" {
			info.Email = strings.TrimSpace(asString(profile["email"]))
		}
		if info.Phone == "" {
			info.Phone = strings.TrimSpace(asString(profile["phone"]))
		}
	}
	return info, nil
}

func (c *Client) enrollClub(ctx context.Context, token string) error {
	resp, err := c.http.DoJSON(ctx, http.MethodPost, c.endpoints.ClubBase+"/api/enroll", map[string]any{}, c.clubHeaders(token))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	return fmt.Errorf("club enroll HTTP %d: %s", resp.StatusCode, truncateText(string(resp.Body), 120))
}
