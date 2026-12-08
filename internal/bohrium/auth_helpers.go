package bohrium

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"bohrium-club-auto/internal/deviceprofile"
	"bohrium-club-auto/internal/store"
)

// Exact AES-128-CBC key/IV extracted from platform.bohrium.com login bundle.
const (
	platformAESKey = "pxQ$|2ydTBu<5@+P"
	platformAESExt = "eyJlbmNyeXB0X3R5cGUiOiJhZXMifQ==" // base64({"encrypt_type":"aes"})

	// DefaultTencentCaptchaAppID matches platform.bohrium.com's production web Tencent Cloud Captcha AppID.
	DefaultTencentCaptchaAppID int64 = 194611140
)

// CaptchaPrepareResult provides Tencent Cloud Captcha widget initialization metadata
// fetched from platform.bohrium.com so the user can manually complete verification in the UI.
type CaptchaPrepareResult struct {
	Skip         bool   `json:"skip"`
	CaptchaAppID string `json:"captchaAppId"`
	AidEncrypted string `json:"aidEncrypted,omitempty"`
}

// CaptchaProof carries the user-completed Tencent Cloud Captcha verification ticket and randStr.
type CaptchaProof struct {
	Ticket       string `json:"ticket,omitempty"`
	RandStr      string `json:"randStr,omitempty"`
	CaptchaAppID int64  `json:"captchaAppId,omitempty"`
}

// WeChatQRResponse is returned when requesting a remote WeChat Official Account QR code.
type WeChatQRResponse struct {
	SceneID   string `json:"sceneId"`
	QRCodeURL string `json:"qrCodeUrl"`
}

// WeChatPollResult represents a single poll of check_login_status.
type WeChatPollResult struct {
	Status           string                 `json:"status"` // "waiting" | "scanned" | "binding" | "confirmed" | "expired" | "logged_in"
	RegOrLogin       string                 `json:"regOrLogin,omitempty"`
	LoggedIn         bool                   `json:"loggedIn"`
	Auth             *store.AuthState       `json:"auth,omitempty"`
	RawMessage       string                 `json:"rawMessage,omitempty"`
	BindingID        string                 `json:"bindingId,omitempty"`
	BindingExpiresAt *time.Time             `json:"bindingExpiresAt,omitempty"`
	BindingIdentity  *WeChatBindingIdentity `json:"-"`
}

// SessionStatus summarizes live Bohrium login and club binding state.
type SessionStatus struct {
	HasToken     bool            `json:"hasToken"`
	Valid        bool            `json:"valid"`
	ClubLoggedIn bool            `json:"clubLoggedIn"`
	ClubBound    bool            `json:"clubBound"`
	ExpiresInSec int64           `json:"expiresInSec"`
	Auth         store.AuthState `json:"auth"`
	Error        string          `json:"error,omitempty"`
}

// EncryptPlatformPassword reproduces platform.bohrium.com's double-base64 AES-128-CBC encryption.
func EncryptPlatformPassword(plaintext string) (string, error) {
	key := []byte(platformAESKey)
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	padded := pkcs7Pad([]byte(plaintext), aes.BlockSize)
	ciphertext := make([]byte, len(padded))
	mode := cipher.NewCBCEncrypter(block, key)
	mode.CryptBlocks(ciphertext, padded)
	first := base64.StdEncoding.EncodeToString(ciphertext)
	second := base64.StdEncoding.EncodeToString([]byte(first))
	return second, nil
}

func pkcs7Pad(src []byte, blockSize int) []byte {
	padLen := blockSize - (len(src) % blockSize)
	padding := bytes.Repeat([]byte{byte(padLen)}, padLen)
	return append(src, padding...)
}

// OAuthURLResponse describes an upstream OAuth authorize URL for Google/Apple/CARSI/Feishu/PKU.
type OAuthURLResponse struct {
	Provider    string `json:"provider"`
	TypeCode    int    `json:"typeCode"`
	AuthURL     string `json:"authUrl"`
	RedirectURI string `json:"redirectUri,omitempty"`
}

func resolveOAuthProvider(provider string) (name string, typeCode int, isOversea bool, redirectURL string, err error) {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "google":
		return "google", 4, true, "", nil
	case "apple":
		return "apple", 3, true, DefaultPlatformBaseURL + "/auth-code", nil
	case "carsi":
		return "carsi", 6, false, "", nil
	case "feishu", "lark":
		return "feishu", 40001, false, "", nil
	case "pku":
		return "pku", 11, false, "", nil
	default:
		return "", 0, false, "", fmt.Errorf("不支持的第三方登录方式: %s（支持 google / apple / carsi / feishu / pku）", provider)
	}
}

func (c *Client) deviceInfoB64() string {
	// The upstream field is spelled "with", not "width"; that spelling is part of
	// the login contract and must not be corrected.
	profile := c.device
	if profile.IsZero() {
		profile = deviceprofile.LegacyDefault(c.webUserAgent())
	}
	devicePayload := map[string]any{
		"userAgent": profile.UserAgent,
		"screenInfo": map[string]int{
			"with":   profile.ScreenWidth,
			"height": profile.ScreenHeight,
		},
		"memory": profile.MemoryGB,
	}
	devJSON, _ := json.Marshal(devicePayload)
	return base64.StdEncoding.EncodeToString(devJSON)
}

// platformHeaders builds the Web login headers shared by OTP, password, captcha
// preparation, and the WeChat phone-binding form.
func (c *Client) platformHeaders(isOversea bool) map[string]string {
	lang := "zh-cn"
	if isOversea {
		lang = "en-us"
	}
	return map[string]string{
		"Origin":           c.endpoints.PlatformBase,
		"Referer":          c.endpoints.PlatformBase + "/login",
		"Content-Language": lang,
	}
}

// desktopPlatformHeaders keeps the WeChat QR and phone-binding requests on the
// desktop login origin; OTP and password login use platformHeaders instead.
func (c *Client) desktopPlatformHeaders(isOversea bool) map[string]string {
	headers := c.platformHeaders(isOversea)
	headers["Referer"] = c.ActiveDesktopProfile().PlatformDesktopReferer(c.endpoints.PlatformBase)
	return headers
}

func maskLoginTarget(target string) string {
	t := strings.TrimSpace(target)
	if idx := strings.IndexByte(t, '@'); idx > 0 {
		local := t[:idx]
		dom := t[idx:]
		if len(local) <= 2 {
			return local[:1] + "***" + dom
		}
		return local[:2] + "***" + dom
	}
	if len(t) > 6 {
		return t[:3] + "****" + t[len(t)-3:]
	}
	return "***"
}

// PrepareCaptcha fetches Tencent Cloud Captcha widget parameters from platform.bohrium.com
// so the user can complete interactive human verification in the Web Console.
// For scene="password", it first queries /api/captcha/check_user and sets Skip=true when exempt.
func (c *Client) PrepareCaptcha(ctx context.Context, scene, account string) (*CaptchaPrepareResult, error) {
	headers := c.platformHeaders(false)
	appIDStr := fmt.Sprintf("%d", DefaultTencentCaptchaAppID)

	if strings.EqualFold(strings.TrimSpace(scene), "password") && strings.TrimSpace(account) != "" {
		checkResp, err := c.http.DoJSON(ctx, http.MethodPost, c.endpoints.PlatformBase+"/api/captcha/check_user", map[string]any{
			"account": strings.TrimSpace(account),
		}, headers)
		if err == nil && checkResp.StatusCode == http.StatusOK {
			var checkBody map[string]any
			if json.Unmarshal(checkResp.Body, &checkBody) == nil && asBool(asMap(checkBody["data"])["skip"]) {
				return &CaptchaPrepareResult{
					Skip:         true,
					CaptchaAppID: appIDStr,
				}, nil
			}
		}
	}

	resp, err := c.http.DoJSON(ctx, http.MethodPost, c.endpoints.PlatformBase+"/api/captcha/encrypt_appid", map[string]any{
		"captchaAppId": DefaultTencentCaptchaAppID,
	}, headers)
	if err != nil {
		return nil, fmt.Errorf("获取图形验证码初始化参数失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("encrypt_appid HTTP %d: %s", resp.StatusCode, truncateText(string(resp.Body), 180))
	}
	var parsed map[string]any
	if err := json.Unmarshal(resp.Body, &parsed); err != nil {
		if isAliyunWAFResponse(resp.Body) {
			return nil, wafBlockedErr("初始化图形验证码")
		}
		return nil, fmt.Errorf("解析 encrypt_appid 响应失败: %w", err)
	}
	if codeNum := int(asInt64(parsed["code"])); codeNum != 0 {
		msg := extractPlatformErrMsg(parsed, resp.Body)
		return nil, fmt.Errorf("初始化图形验证码失败 (code=%d): %s", codeNum, msg)
	}
	signAppID := asString(asMap(parsed["data"])["signAppIdStr"])
	if signAppID == "" {
		return nil, fmt.Errorf("encrypt_appid 响应未包含 signAppIdStr")
	}
	return &CaptchaPrepareResult{
		Skip:         false,
		CaptchaAppID: appIDStr,
		AidEncrypted: signAppID,
	}, nil
}

func isAliyunWAFResponse(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	low := strings.ToLower(string(body))
	return strings.Contains(low, "aliyun_waf") ||
		strings.Contains(low, `id="renderdata"`) ||
		strings.Contains(low, "acw_sc__v2") ||
		strings.Contains(low, "interfaceacting.js")
}

func wafBlockedErr(action string) error {
	return fmt.Errorf("%s被上游阿里云 WAF 拦截，后端直连无法通过官网浏览器环境校验；请点击「打开官方登录页」在浏览器完成登录后，复制 Cookie 中的 brmToken 粘贴到「导入 Token」页签，或改用微信扫码 / 第三方 OAuth 登录", action)
}

func extractPlatformErrMsg(parsed map[string]any, raw []byte) string {
	for _, cand := range []string{
		asString(parsed["message"]),
		asString(parsed["msg"]),
		asString(asMap(parsed["error"])["msg"]),
		asString(asMap(parsed["error"])["message"]),
		asString(parsed["error"]),
	} {
		if strings.TrimSpace(cand) != "" {
			return strings.TrimSpace(cand)
		}
	}
	return truncateText(string(raw), 160)
}

func applyCaptchaProof(payload map[string]any, proof *CaptchaProof) bool {
	if proof == nil {
		return false
	}
	ticket := strings.TrimSpace(proof.Ticket)
	randStr := strings.TrimSpace(proof.RandStr)
	if ticket == "" || randStr == "" {
		return false
	}
	appID := proof.CaptchaAppID
	if appID <= 0 {
		appID = DefaultTencentCaptchaAppID
	}
	payload["ticket"] = ticket
	payload["randStr"] = randStr
	payload["captchaAppId"] = appID
	return true
}

func (c *Client) appendAuthLog(action string, success bool, msg string) {
	if c.store == nil {
		return
	}
	_ = c.store.AppendLog(store.RunLog{
		Trigger: "manual",
		Action:  action,
		Success: success,
		Message: msg,
	})
}

func normalizePhone(phone, countryCode string) string {
	p := strings.TrimSpace(phone)
	if strings.HasPrefix(p, "+") {
		return p
	}
	cc := strings.TrimLeft(strings.TrimSpace(countryCode), "+")
	if cc == "" {
		cc = "86"
	}
	return "+" + cc + p
}

func extractTokenFromResponse(headers http.Header, data map[string]any) string {
	for _, key := range []string{"token", "brmToken", "accessToken", "access_token"} {
		if v := CleanToken(asString(data[key])); strings.Count(v, ".") == 2 {
			return v
		}
	}
	for _, sc := range headers.Values("Set-Cookie") {
		for _, part := range strings.Split(sc, ";") {
			part = strings.TrimSpace(part)
			if strings.HasPrefix(part, "brmToken=") {
				if tok := CleanToken(strings.TrimPrefix(part, "brmToken=")); strings.Count(tok, ".") == 2 {
					return tok
				}
			}
		}
	}
	return ""
}

func nonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
