package bohrium

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"

	"bohrium-club-auto/internal/store"
)

// StartWeChatQR fetches a fresh WeChat Official Account QR code for remote server-side login.
func (c *Client) StartWeChatQR(ctx context.Context) (*WeChatQRResponse, error) {
	u := c.endpoints.PlatformBase + "/api/account/wechat/login_qrcode?refer=%7B%7D"
	resp, err := c.http.DoJSON(ctx, http.MethodGet, u, nil, map[string]string{
		"Origin":  c.endpoints.PlatformBase,
		"Referer": c.endpoints.PlatformBase + "/login",
	})
	if err != nil {
		return nil, fmt.Errorf("request wechat qrcode: %w", err)
	}
	data, err := parseWeChatResponse(resp.StatusCode, resp.Body, "获取微信登录二维码")
	if err != nil {
		return nil, err
	}
	sceneID := strings.TrimSpace(asString(data["sceneId"]))
	qrCode := strings.TrimSpace(asString(data["qrCode"]))
	if sceneID == "" || qrCode == "" {
		return nil, fmt.Errorf("微信登录二维码响应缺少 sceneId 或二维码地址")
	}
	return &WeChatQRResponse{
		SceneID:   sceneID,
		QRCodeURL: qrCode,
	}, nil
}

// PollWeChatQR polls check_login_status for a sceneId and completes login once a brmToken is issued.
func (c *Client) PollWeChatQR(ctx context.Context, sceneID string) (*WeChatPollResult, error) {
	sceneID = strings.TrimSpace(sceneID)
	if sceneID == "" {
		return nil, fmt.Errorf("sceneId is required")
	}

	devB64 := c.deviceInfoB64()

	q := url.Values{}
	q.Set("sceneId", sceneID)
	q.Set("channel", c.ActiveDesktopProfile().Protocol.LoginChannel)
	q.Set("device", devB64)
	u := c.endpoints.PlatformBase + "/api/account/wechat/qr_code/check_login_status?" + q.Encode()

	resp, err := c.http.DoJSON(ctx, http.MethodGet, u, nil, map[string]string{
		"Origin":  c.endpoints.PlatformBase,
		"Referer": c.ActiveDesktopProfile().PlatformDesktopReferer(c.endpoints.PlatformBase),
	})
	if err != nil {
		return nil, fmt.Errorf("poll wechat qr status: %w", err)
	}
	data, err := parseWeChatResponse(resp.StatusCode, resp.Body, "查询微信登录状态")
	if err != nil {
		return nil, err
	}
	status := asString(data["status"])
	regOrLogin := asString(data["regOrLogin"])

	token := extractTokenFromResponse(resp.Headers, data)
	if token != "" {
		auth, err := c.CompleteLogin(ctx, token, "wechat_qr")
		if err != nil {
			return nil, err
		}
		return &WeChatPollResult{
			Status:     "logged_in",
			RegOrLogin: regOrLogin,
			LoggedIn:   true,
			Auth:       auth,
		}, nil
	}

	result := &WeChatPollResult{
		Status:     status,
		RegOrLogin: regOrLogin,
		LoggedIn:   false,
	}
	if status == "binding" {
		openID := strings.TrimSpace(asString(data["openId"]))
		unionID := strings.TrimSpace(asString(data["unionId"]))
		if openID == "" || unionID == "" {
			return nil, fmt.Errorf("微信扫码需要绑定手机号，但上游未返回完整的绑定身份，请重新获取二维码")
		}
		result.BindingIdentity = &WeChatBindingIdentity{OpenID: openID, UnionID: unionID}
	}
	if status == "" {
		return nil, fmt.Errorf("上游未返回有效的微信扫码状态，请重新获取二维码")
	}
	return result, nil
}

// GetOAuthURL fetches the official third-party OAuth authorization URL from platform.bohrium.com.
func (c *Client) GetOAuthURL(ctx context.Context, provider string) (*OAuthURLResponse, error) {
	name, typeCode, _, redirectURL, err := resolveOAuthProvider(provider)
	if err != nil {
		return nil, err
	}
	if name == "apple" {
		q := url.Values{}
		q.Set("response_type", "code")
		q.Set("response_mode", "query")
		q.Set("client_id", "com.bohrium.login")
		q.Set("redirect_uri", c.endpoints.PlatformBase+"/auth-code")
		q.Set("locale", "zh_CN")
		return &OAuthURLResponse{
			Provider:    name,
			TypeCode:    typeCode,
			AuthURL:     "https://appleid.apple.com/auth/authorize?" + q.Encode(),
			RedirectURI: c.endpoints.PlatformBase + "/auth-code",
		}, nil
	}

	u := fmt.Sprintf("%s/api/account/oauth_url?type=%d", c.endpoints.PlatformBase, typeCode)
	resp, err := c.http.DoJSON(ctx, http.MethodGet, u, nil, map[string]string{
		"Origin":  c.endpoints.PlatformBase,
		"Referer": c.endpoints.PlatformBase + "/login",
	})
	if err != nil {
		return nil, fmt.Errorf("获取 %s 登录授权链接失败: %w", name, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("获取 %s 登录链接 HTTP %d: %s", name, resp.StatusCode, truncateText(string(resp.Body), 180))
	}
	var env struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			URL string `json:"url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(resp.Body, &env); err != nil {
		return nil, fmt.Errorf("解析 oauth_url 响应失败: %w", err)
	}
	if env.Code != 0 || env.Data.URL == "" {
		return nil, fmt.Errorf("oauth_url 错误 (code=%d): %s", env.Code, env.Msg)
	}
	return &OAuthURLResponse{
		Provider:    name,
		TypeCode:    typeCode,
		AuthURL:     env.Data.URL,
		RedirectURI: redirectURL,
	}, nil
}

// VerifyOAuthCallback exchanges an OAuth callback URL (or raw authorization code) via POST /api/oauth/verify.
func (c *Client) VerifyOAuthCallback(ctx context.Context, provider, callbackInput string) (*store.AuthState, error) {
	name, typeCode, isOversea, redirectURL, err := resolveOAuthProvider(provider)
	if err != nil {
		return nil, err
	}
	raw := strings.TrimSpace(callbackInput)
	if raw == "" {
		return nil, fmt.Errorf("请粘贴授权回调完整 URL 或授权码 code")
	}

	code := raw
	state := ""
	// Parse callback URL if user pasted the redirected browser address bar URL.
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") || strings.Contains(raw, "code=") || strings.Contains(raw, "token=") {
		parseTarget := raw
		if !strings.HasPrefix(parseTarget, "http://") && !strings.HasPrefix(parseTarget, "https://") {
			parseTarget = "https://placeholder.local/?" + strings.TrimLeft(parseTarget, "?")
		}
		if u, err := url.Parse(parseTarget); err == nil {
			q := u.Query()
			// Some OAuth flows (e.g. CARSI/PKU) redirect directly with ?token=<jwt>
			if directTok := CleanToken(q.Get("token")); strings.Count(directTok, ".") == 2 {
				return c.CompleteLogin(ctx, directTok, "oauth_"+name)
			}
			if cVal := strings.TrimSpace(q.Get("code")); cVal != "" {
				code = cVal
			} else if tVal := strings.TrimSpace(q.Get("ticket")); tVal != "" {
				code = tVal
			}
			state = strings.TrimSpace(q.Get("state"))
		}
	}

	payload := map[string]any{
		"type":         typeCode,
		"method":       "oauth-code",
		"code":         code,
		"businessLine": "bohrium",
		"isOversea":    isOversea,
		"channel":      c.ActiveDesktopProfile().Protocol.LoginChannel,
		"refer":        map[string]any{},
	}
	if state != "" {
		payload["state"] = state
	}
	if redirectURL != "" {
		payload["redirectUrl"] = redirectURL
	}

	resp, err := c.http.DoJSON(ctx, http.MethodPost, c.endpoints.PlatformBase+"/api/oauth/verify", payload, map[string]string{
		"Origin":  c.endpoints.PlatformBase,
		"Referer": c.ActiveDesktopProfile().PlatformDesktopReferer(c.endpoints.PlatformBase),
	})
	if err != nil {
		return nil, fmt.Errorf("OAuth 验证请求失败: %w", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(resp.Body, &parsed); err != nil {
		return nil, fmt.Errorf("解析 OAuth 验证响应失败 (HTTP %d): %s", resp.StatusCode, truncateText(string(resp.Body), 180))
	}
	if codeNum := int(asInt64(parsed["code"])); codeNum != 0 {
		msg := asString(parsed["msg"])
		if msg == "" {
			msg = asString(asMap(parsed["error"])["msg"])
		}
		if msg == "" {
			msg = asString(parsed["message"])
		}
		return nil, fmt.Errorf("%s OAuth 登录失败 (code=%d): %s", name, codeNum, nonEmpty(msg, truncateText(string(resp.Body), 160)))
	}
	tok := extractTokenFromResponse(resp.Headers, asMap(parsed["data"]))
	if tok == "" {
		return nil, fmt.Errorf("%s 授权成功但未返回登录态（可能需在官网先完成手机号绑定），请改用微信扫码或导入 brmToken", name)
	}
	return c.CompleteLogin(ctx, tok, "oauth_"+name)
}

// SendVerifyCode sends a phone SMS or email OTP verification code via platform.bohrium.com.
// When the user completes Tencent Cloud Captcha in the UI, proof carries (ticket, randStr, captchaAppId).
func (c *Client) SendVerifyCode(ctx context.Context, kind, target, countryCode string, isOversea bool, captcha *CaptchaProof) error {
	kind = strings.ToLower(strings.TrimSpace(kind))
	target = strings.TrimSpace(target)
	if target == "" {
		return fmt.Errorf("请输入手机号或邮箱")
	}
	headers := c.platformHeaders(isOversea)

	var (
		endpoint string
		payload  map[string]any
	)
	switch kind {
	case "phone":
		phone := normalizePhone(target, countryCode)
		endpoint = "/api/account/code/send_by_phone_v3"
		payload = map[string]any{
			"phone":          phone,
			"channel":        WebLoginChannel,
			"sceneType":      2,
			"tokenKey":       "",
			"Version":        "v2",
			"captchaSceneId": "1cg9xwt4",
			"businessLine":   "bohrium",
		}
	case "email":
		endpoint = "/api/account/code/send_by_email_v3"
		payload = map[string]any{
			"email":        target,
			"channel":      WebLoginChannel,
			"sceneType":    2,
			"tokenKey":     "",
			"businessLine": "bohrium",
			"isOversea":    isOversea,
		}
	default:
		return fmt.Errorf("不支持的验证码类型: %s（支持 phone / email）", kind)
	}
	hasProof := applyCaptchaProof(payload, captcha)

	resp, err := c.http.DoJSON(ctx, http.MethodPost, c.endpoints.PlatformBase+endpoint, payload, headers)
	if err != nil {
		log.Printf("[auth] send_code kind=%s target=%s oversea=%v err=%v", kind, maskLoginTarget(target), isOversea, err)
		return fmt.Errorf("发送验证码请求失败: %w", err)
	}
	bodyPreview := truncateText(string(resp.Body), 240)
	var parsed map[string]any
	if uErr := json.Unmarshal(resp.Body, &parsed); uErr != nil {
		log.Printf("[auth] send_code kind=%s target=%s oversea=%v http=%d non-json body=%s", kind, maskLoginTarget(target), isOversea, resp.StatusCode, bodyPreview)
		if isAliyunWAFResponse(resp.Body) {
			c.appendAuthLog("send_code", false, fmt.Sprintf("发送%s验证码被上游阿里云 WAF 拦截 (%s, HTTP %d)", kind, maskLoginTarget(target), resp.StatusCode))
			return wafBlockedErr("发送验证码")
		}
		c.appendAuthLog("send_code", false, fmt.Sprintf("发送%s验证码异常 (%s, HTTP %d): 非 JSON 响应 %s", kind, maskLoginTarget(target), resp.StatusCode, truncateText(string(resp.Body), 120)))
		return fmt.Errorf("发送验证码响应异常 (HTTP %d): %s", resp.StatusCode, truncateText(string(resp.Body), 140))
	}
	rawCode, hasCode := parsed["code"]
	codeNum := int(asInt64(rawCode))
	log.Printf("[auth] send_code kind=%s target=%s oversea=%v hasProof=%v http=%d hasCode=%v code=%d body=%s",
		kind, maskLoginTarget(target), isOversea, hasProof, resp.StatusCode, hasCode, codeNum, bodyPreview)

	if !hasCode || codeNum != 0 || resp.StatusCode != http.StatusOK {
		msg := extractPlatformErrMsg(parsed, resp.Body)
		c.appendAuthLog("send_code", false, fmt.Sprintf("发送%s验证码失败 (%s, HTTP %d, code=%d): %s", kind, maskLoginTarget(target), resp.StatusCode, codeNum, msg))
		if !hasProof && (strings.Contains(strings.ToLower(msg+string(resp.Body)), "captcha") || strings.Contains(msg, "验证")) {
			return fmt.Errorf("发送验证码需要先完成人机图形验证，请在界面中点击「获取验证码」并完成腾讯验证弹窗")
		}
		if codeNum == 180041 {
			return fmt.Errorf("发送验证码频次过高 (code=180041)，请稍后再试")
		}
		return fmt.Errorf("发送验证码失败 (HTTP %d, code=%d): %s", resp.StatusCode, codeNum, msg)
	}
	c.appendAuthLog("send_code", true, fmt.Sprintf("已请求发送%s验证码 (%s, oversea=%v, HTTP %d, resp=%s)", kind, maskLoginTarget(target), isOversea, resp.StatusCode, truncateText(string(resp.Body), 140)))
	return nil
}

// LoginWithCode logs in using a phone SMS code or email verification code.
func (c *Client) LoginWithCode(ctx context.Context, kind, target, countryCode, code string, isOversea bool) (*store.AuthState, error) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	target = strings.TrimSpace(target)
	code = strings.TrimSpace(code)
	if target == "" || code == "" {
		return nil, fmt.Errorf("账号与验证码均不能为空")
	}
	headers := c.platformHeaders(isOversea)

	var (
		endpoint string
		payload  map[string]any
		method   string
	)
	switch kind {
	case "phone":
		endpoint = "/api/account/v2/login/phone_code"
		method = "phone_code"
		payload = map[string]any{
			"phone":        normalizePhone(target, countryCode),
			"phoneCode":    code,
			"businessLine": "bohrium",
			"refer":        map[string]any{},
			"autoRegist":   true,
			"channel":      WebLoginChannel,
			"device":       c.deviceInfoB64(),
		}
	case "email":
		endpoint = "/api/account/v2/login/email_code"
		method = "email_code"
		payload = map[string]any{
			"email":        target,
			"code":         code,
			"ext":          platformAESExt,
			"businessLine": "bohrium",
			"refer":        map[string]any{},
			"channel":      WebLoginChannel,
			"device":       c.deviceInfoB64(),
		}
	default:
		return nil, fmt.Errorf("不支持的验证码登录类型: %s", kind)
	}

	resp, err := c.http.DoJSON(ctx, http.MethodPost, c.endpoints.PlatformBase+endpoint, payload, headers)
	if err != nil {
		return nil, fmt.Errorf("验证码登录请求失败: %w", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(resp.Body, &parsed); err != nil {
		if isAliyunWAFResponse(resp.Body) {
			c.appendAuthLog("login_code", false, fmt.Sprintf("验证码登录被上游阿里云 WAF 拦截 (%s, HTTP %d)", maskLoginTarget(target), resp.StatusCode))
			return nil, wafBlockedErr("验证码登录")
		}
		return nil, fmt.Errorf("解析验证码登录响应失败 (HTTP %d): %s", resp.StatusCode, truncateText(string(resp.Body), 140))
	}
	rawCode, hasCode := parsed["code"]
	codeNum := int(asInt64(rawCode))
	if !hasCode || codeNum != 0 || resp.StatusCode != http.StatusOK {
		msg := extractPlatformErrMsg(parsed, resp.Body)
		return nil, fmt.Errorf("验证码登录失败 (code=%d): %s", codeNum, msg)
	}
	tok := extractTokenFromResponse(resp.Headers, asMap(parsed["data"]))
	if tok == "" {
		return nil, fmt.Errorf("登录响应未返回 brmToken")
	}
	return c.CompleteLogin(ctx, tok, method)
}

// LoginWithPassword logs in via /api/account/v3/login.
// When captcha proof (ticket + randStr) is provided by the user completing Tencent Cloud Captcha in the UI,
// it is forwarded directly; otherwise /api/captcha/check_user is consulted and non-exempt accounts are asked
// to complete interactive verification.
func (c *Client) LoginWithPassword(ctx context.Context, account, password string, captcha *CaptchaProof) (*store.AuthState, error) {
	account = strings.TrimSpace(account)
	if account == "" || password == "" {
		return nil, fmt.Errorf("account and password are required")
	}
	headers := c.platformHeaders(false)
	hasProof := captcha != nil && strings.TrimSpace(captcha.Ticket) != "" && strings.TrimSpace(captcha.RandStr) != ""
	if !hasProof {
		checkResp, err := c.http.DoJSON(ctx, http.MethodPost, c.endpoints.PlatformBase+"/api/captcha/check_user", map[string]any{
			"account": account,
		}, headers)
		if err != nil {
			return nil, fmt.Errorf("check captcha requirement: %w", err)
		}
		var checkBody map[string]any
		_ = json.Unmarshal(checkResp.Body, &checkBody)
		if !asBool(asMap(checkBody["data"])["skip"]) {
			return nil, fmt.Errorf("该账号登录需要先完成人机图形验证，请在界面中完成腾讯验证弹窗后重试")
		}
	}

	encPW, err := EncryptPlatformPassword(password)
	if err != nil {
		return nil, fmt.Errorf("encrypt password: %w", err)
	}
	payload := map[string]any{
		"account":      account,
		"password":     encPW,
		"ext":          platformAESExt,
		"businessLine": "bohrium",
		"refer":        map[string]any{},
		"channel":      WebLoginChannel,
		"device":       c.deviceInfoB64(),
	}
	applyCaptchaProof(payload, captcha)

	loginResp, err := c.http.DoJSON(ctx, http.MethodPost, c.endpoints.PlatformBase+"/api/account/v3/login", payload, headers)
	if err != nil {
		return nil, fmt.Errorf("password login request: %w", err)
	}
	var loginBody map[string]any
	if err := json.Unmarshal(loginResp.Body, &loginBody); err != nil {
		if isAliyunWAFResponse(loginResp.Body) {
			c.appendAuthLog("login_password", false, fmt.Sprintf("密码登录被上游阿里云 WAF 拦截 (%s, HTTP %d)", maskLoginTarget(account), loginResp.StatusCode))
			return nil, wafBlockedErr("密码登录")
		}
		return nil, fmt.Errorf("parse login response: %w", err)
	}
	if int(asInt64(loginBody["code"])) != 0 {
		msg := asString(loginBody["msg"])
		if msg == "" {
			msg = asString(asMap(loginBody["error"])["msg"])
		}
		if msg == "" {
			msg = asString(loginBody["error"])
		}
		return nil, fmt.Errorf("登录失败 (code=%d): %s", asInt64(loginBody["code"]), nonEmpty(msg, truncateText(string(loginResp.Body), 140)))
	}
	token := extractTokenFromResponse(loginResp.Headers, asMap(loginBody["data"]))
	if token == "" {
		return nil, fmt.Errorf("登录响应未返回 brmToken，请改用微信扫码登录")
	}
	return c.CompleteLogin(ctx, token, "password")
}

// ImportToken validates and saves a manually imported brmToken cookie/JWT.
func (c *Client) ImportToken(ctx context.Context, rawToken string) (*store.AuthState, error) {
	token := CleanToken(rawToken)
	if token == "" {
		return nil, fmt.Errorf("brmToken 不能为空")
	}
	return c.CompleteLogin(ctx, token, "manual_token")
}
