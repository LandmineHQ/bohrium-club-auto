package bohrium

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// The desktop client exposes the first-login benefit as a read-only membership
// surface: it polls client-activity, activate_application_status and info, and
// never posts a claim. The trial membership is granted upstream when the client
// activates, so club-auto reports state only and must not invent a claim call.
const scixMembershipPathPrefix = "/bohrapi/v1/sigma-search/api/v1/scix/membership"

const (
	// clientBenefitReadTimeout bounds each membership read on its own so one slow
	// endpoint cannot starve the others or the dashboard's overview budget.
	clientBenefitReadTimeout = 5 * time.Second
	// clientBenefitCacheTTL keeps the 3-second overview polling from tripling
	// upstream membership traffic while a scheduler job is running.
	clientBenefitCacheTTL = 60 * time.Second
)

// MembershipInfo mirrors the subset of /scix/membership/info shown to operators.
type MembershipInfo struct {
	Display         bool   `json:"display"`
	Level           string `json:"level,omitempty"`
	ExpireDate      string `json:"expireDate,omitempty"`
	Free            bool   `json:"free"`
	PhotonNumber    int    `json:"photonNumber"`
	NextBenefitDate string `json:"nextBenefitDate,omitempty"`
}

// ClientLoginBenefitStatus describes the desktop client first-login benefit as
// reported upstream: whether the account is still eligible for the trial
// membership and whether it has already been granted.
type ClientLoginBenefitStatus struct {
	PersonalAccount         bool            `json:"personalAccount"`
	WithinActivityPeriod    bool            `json:"withinActivityPeriod"`
	FirstLogin              bool            `json:"firstLogin"`
	HasOldActivityLogin     bool            `json:"hasOldActivityLogin"`
	BenefitReceived         bool            `json:"benefitReceived"`
	TrialMembershipReceived bool            `json:"trialMembershipReceived"`
	// GrantStateKnown is false when the activation read failed or omitted the
	// grant flag, so the UI can say "unknown" instead of guessing "not granted".
	GrantStateKnown bool            `json:"grantStateKnown"`
	Eligible        bool            `json:"eligible"`
	Received        bool            `json:"received"`
	Membership      *MembershipInfo `json:"membership"`
	Warnings        []string        `json:"warnings"`
	Reason          string          `json:"reason"`
	CheckedAt       time.Time       `json:"checkedAt"`
}

// GetClientLoginBenefitStatus reads the three membership endpoints the desktop
// client uses. client-activity is authoritative and must succeed; the activation
// and membership-info reads are best-effort and only downgrade the result.
func (c *Client) GetClientLoginBenefitStatus(ctx context.Context) (*ClientLoginBenefitStatus, error) {
	auth := c.store.GetAuth()
	if strings.TrimSpace(auth.Token) == "" {
		return nil, fmt.Errorf("请先登录 Bohrium 账号")
	}

	personalAccount := false
	if claims, err := ParseJWTClaims(auth.Token); err == nil {
		personalAccount = claims.IsPersonalAccountToken()
	}

	q := url.Values{}
	q.Set("channel", DesktopLoginChannel)
	activityCtx, cancelActivity := context.WithTimeout(ctx, clientBenefitReadTimeout)
	activity, err := c.getScixMembership(activityCtx, "/client-activity", q, auth.Token)
	cancelActivity()
	if err != nil {
		return nil, fmt.Errorf("查询客户端首登活动状态失败: %w", err)
	}

	status := &ClientLoginBenefitStatus{
		PersonalAccount:      personalAccount,
		WithinActivityPeriod: asBool(activity["isWithinActivityPeriod"]),
		FirstLogin:           asBool(activity["isFirstLogin"]),
		HasOldActivityLogin:  asBool(activity["hasOldActivityLogin"]),
		Warnings:             []string{},
		CheckedAt:            time.Now().UTC(),
	}

	var (
		wg            sync.WaitGroup
		activation    map[string]any
		activationErr error
		info          map[string]any
		infoErr       error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		rctx, cancel := context.WithTimeout(ctx, clientBenefitReadTimeout)
		defer cancel()
		activation, activationErr = c.getScixMembership(rctx, "/activate_application_status", nil, auth.Token)
	}()
	go func() {
		defer wg.Done()
		rctx, cancel := context.WithTimeout(ctx, clientBenefitReadTimeout)
		defer cancel()
		info, infoErr = c.getScixMembership(rctx, "/info", nil, auth.Token)
	}()
	wg.Wait()

	if activationErr != nil {
		status.Warnings = append(status.Warnings, "客户端激活状态查询失败: "+activationErr.Error())
	} else {
		status.BenefitReceived = asBool(activation["newUserBenefitHasReceived"])
		status.TrialMembershipReceived = asBool(activation["hasReceivedTrialMembership"])
		if _, ok := activation["newUserBenefitHasReceived"]; ok {
			status.GrantStateKnown = true
		} else {
			status.Warnings = append(status.Warnings, "客户端激活状态响应缺少 newUserBenefitHasReceived 字段")
		}
	}

	if infoErr != nil {
		status.Warnings = append(status.Warnings, "会员信息查询失败: "+infoErr.Error())
	} else if len(info) > 0 && asBool(info["display"]) {
		status.Membership = &MembershipInfo{
			Display:         true,
			Level:           strings.TrimSpace(asString(info["level"])),
			ExpireDate:      strings.TrimSpace(asString(info["expireDate"])),
			Free:            asBool(info["isFree"]),
			PhotonNumber:    int(asInt64(info["photonNumber"])),
			NextBenefitDate: strings.TrimSpace(asString(info["nextBenefitDate"])),
		}
	}

	// hasOldActivityLogin only disqualifies the account: it records participation
	// in the retired campaign and proves nothing about the current grant state.
	status.Received = status.BenefitReceived || status.TrialMembershipReceived
	status.Eligible = status.PersonalAccount &&
		status.GrantStateKnown &&
		!status.Received &&
		!status.HasOldActivityLogin &&
		status.WithinActivityPeriod &&
		status.FirstLogin

	switch {
	case status.Received:
		status.Reason = "该账号已获得客户端首登礼包（由桌面客户端首次激活时发放，无法由本程序代领）"
	case !status.PersonalAccount:
		status.Reason = "当前为机构或团队账号，仅个人版账号可获得客户端首登礼包"
	case !status.GrantStateKnown:
		status.Reason = "无法确认客户端激活状态，暂不判定是否已发放"
	case status.HasOldActivityLogin:
		status.Reason = "该账号参与过旧客户端活动，不符合首登礼包条件"
	case !status.WithinActivityPeriod:
		status.Reason = "当前不在客户端首登礼包活动期内"
	case !status.FirstLogin:
		status.Reason = "该账号已非客户端首次登录状态"
	}

	return status, nil
}

// PeekClientLoginBenefitStatus serves a short-lived cached status for polling
// callers (the dashboard overview) and refreshes it otherwise.
func (c *Client) PeekClientLoginBenefitStatus(ctx context.Context) (*ClientLoginBenefitStatus, error) {
	token := strings.TrimSpace(c.store.GetAuth().Token)
	c.benefitMu.Lock()
	if c.benefitCache != nil && c.benefitTokenTag == token && time.Since(c.benefitCachedAt) < clientBenefitCacheTTL {
		cached := *c.benefitCache
		c.benefitMu.Unlock()
		return &cached, nil
	}
	c.benefitMu.Unlock()

	status, err := c.GetClientLoginBenefitStatus(ctx)
	if err != nil {
		return nil, err
	}

	c.benefitMu.Lock()
	c.benefitCache = status
	c.benefitCachedAt = time.Now()
	c.benefitTokenTag = token
	c.benefitMu.Unlock()
	return status, nil
}

// getScixMembership performs one GET against the SciX membership surface and
// returns the `data` object, failing on transport errors and non-zero `code`.
func (c *Client) getScixMembership(ctx context.Context, suffix string, q url.Values, token string) (map[string]any, error) {
	u := c.endpoints.WWWBase + scixMembershipPathPrefix + suffix
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	headers := map[string]string{
		"Authorization": "Bearer " + token,
		"Accept":        "application/json",
		"Origin":        c.endpoints.WWWBase,
		"Referer":       c.endpoints.WWWBase + "/",
	}
	resp, err := c.http.DoJSON(ctx, http.MethodGet, u, nil, headers)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncateText(string(resp.Body), 160))
	}

	var parsed struct {
		Code    int            `json:"code"`
		Data    map[string]any `json:"data"`
		Message string         `json:"message"`
		Msg     string         `json:"msg"`
		Error   struct {
			Msg string `json:"msg"`
		} `json:"error"`
	}
	if err := json.Unmarshal(resp.Body, &parsed); err != nil {
		return nil, fmt.Errorf("解析响应失败 (HTTP %d): %w", resp.StatusCode, err)
	}
	if parsed.Code != 0 {
		msg := nonEmpty(strings.TrimSpace(parsed.Message), strings.TrimSpace(parsed.Msg))
		msg = nonEmpty(msg, strings.TrimSpace(parsed.Error.Msg))
		msg = nonEmpty(msg, truncateText(string(resp.Body), 160))
		return nil, fmt.Errorf("code=%d: %s", parsed.Code, msg)
	}
	if parsed.Data == nil {
		parsed.Data = map[string]any{}
	}
	return parsed.Data, nil
}
