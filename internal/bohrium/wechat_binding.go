package bohrium

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"bohrium-club-auto/internal/store"
)

// WeChatAPIError preserves the upstream business code without exposing the raw
// authentication response (which can contain a token or a binding identity).
type WeChatAPIError struct {
	Code    int
	Message string
}

func (e *WeChatAPIError) Error() string {
	return fmt.Sprintf("微信认证失败 (code=%d): %s", e.Code, e.Message)
}

func parseWeChatResponse(status int, body []byte, action string) (map[string]any, error) {
	var envelope struct {
		Code    *int            `json:"code"`
		Msg     string          `json:"msg"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		if isAliyunWAFResponse(body) {
			return nil, wafBlockedErr(action)
		}
		return nil, fmt.Errorf("%s失败：上游返回非预期响应 (HTTP %d)", action, status)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("%s失败 (HTTP %d)", action, status)
	}
	if envelope.Code == nil {
		return nil, fmt.Errorf("%s失败：上游响应缺少业务状态码", action)
	}
	if *envelope.Code != 0 {
		message := strings.TrimSpace(nonEmpty(envelope.Msg, envelope.Message))
		if message == "" {
			message = action + "未成功，请重试"
		}
		return nil, &WeChatAPIError{Code: *envelope.Code, Message: truncateText(message, 200)}
	}
	var data map[string]any
	if len(envelope.Data) == 0 || string(envelope.Data) == "null" {
		return nil, nil
	}
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		return nil, fmt.Errorf("%s失败：上游返回的数据格式不正确", action)
	}
	return data, nil
}

// WeChatBindingIdentity comes only from the poll response for a scanned scene.
// It stays on the server; the Web Console receives a short-lived opaque ID.
type WeChatBindingIdentity struct {
	OpenID  string
	UnionID string
}

var weChatPhonePattern = regexp.MustCompile(`^\+[1-9][0-9]{5,14}$`)
var weChatCodePattern = regexp.MustCompile(`^[0-9]{6}$`)

func weChatPhone(target, countryCode string) (string, error) {
	phone := normalizePhone(target, countryCode)
	if !weChatPhonePattern.MatchString(phone) {
		return "", fmt.Errorf("请输入有效的手机号和国家/地区代码")
	}
	return phone, nil
}

// SendWeChatBindingCode follows the binding PhoneForm's SMS contract. In
// particular, tokenKey is absent, and the captcha proof must come from the
// user's interactive Tencent Captcha challenge.
func (c *Client) SendWeChatBindingCode(ctx context.Context, target, countryCode string, proof *CaptchaProof) error {
	phone, err := weChatPhone(target, countryCode)
	if err != nil {
		return err
	}
	payload := map[string]any{
		"phone":          phone,
		"channel":        c.ActiveDesktopProfile().Protocol.LoginChannel,
		"sceneType":      2,
		"Version":        "v2",
		"captchaSceneId": "1cg9xwt4",
		"businessLine":   "bohrium",
	}
	if !applyCaptchaProof(payload, proof) {
		return fmt.Errorf("请先完成人机图形验证后再发送绑定验证码")
	}
	resp, err := c.http.DoJSON(ctx, http.MethodPost, c.endpoints.PlatformBase+"/api/account/code/send_by_phone_v3", payload, c.desktopPlatformHeaders(false))
	if err != nil {
		return fmt.Errorf("发送微信绑定验证码失败: %w", err)
	}
	if _, err := parseWeChatResponse(resp.StatusCode, resp.Body, "发送微信绑定验证码"); err != nil {
		return err
	}
	c.appendAuthLog("wechat_bind_code", true, "已发送微信绑定验证码（"+maskLoginTarget(phone)+"）")
	return nil
}

// BindWeChatPhone verifies the SMS code and binds exactly the identity obtained
// from this QR scene. It never falls back to ordinary phone login or account
// merging. The upstream token is persisted as a WeChat login only on success.
func (c *Client) BindWeChatPhone(ctx context.Context, identity WeChatBindingIdentity, target, countryCode, code string) (*store.AuthState, error) {
	if strings.TrimSpace(identity.OpenID) == "" || strings.TrimSpace(identity.UnionID) == "" {
		return nil, fmt.Errorf("微信绑定身份已失效，请重新扫码")
	}
	phone, err := weChatPhone(target, countryCode)
	if err != nil {
		return nil, err
	}
	code = strings.TrimSpace(code)
	if !weChatCodePattern.MatchString(code) {
		return nil, fmt.Errorf("请输入六位短信验证码")
	}
	union := []rune(identity.UnionID)
	if len(union) > 4 {
		union = union[len(union)-4:]
	}
	payload := map[string]any{
		"openId":       identity.OpenID,
		"unionId":      identity.UnionID,
		"nickName":     "微信用户" + string(union),
		"phone":        phone,
		"phoneCode":    code,
		"channel":      c.ActiveDesktopProfile().Protocol.LoginChannel,
		"refer":        map[string]any{},
		"businessLine": "bohrium",
		"device":       c.deviceInfoB64(),
	}
	resp, err := c.http.DoJSON(ctx, http.MethodPut, c.endpoints.PlatformBase+"/api/account/wechat/regist_and_bind", payload, c.desktopPlatformHeaders(false))
	if err != nil {
		return nil, fmt.Errorf("绑定微信手机号失败: %w", err)
	}
	data, err := parseWeChatResponse(resp.StatusCode, resp.Body, "绑定微信手机号")
	if err != nil {
		if upstream, ok := err.(*WeChatAPIError); ok {
			switch upstream.Code {
			case 180014, 180006:
				upstream.Message = "短信验证码错误，请重新输入"
			case 180023, 180015, 180024:
				upstream.Message = "此账号已绑定其他微信，请使用原绑定账号登录，或先在官网解除绑定后重试"
			case 1900003:
				upstream.Message = "此手机号已注册玻尔账号，请使用该手机号登录或更换手机号"
			case 180026:
				upstream.Message = "账号已被锁定，请十分钟后重试"
			}
		}
		return nil, err
	}
	token := extractTokenFromResponse(resp.Headers, data)
	if token == "" {
		return nil, fmt.Errorf("微信绑定响应未返回登录凭据，请在官网确认绑定结果后重新扫码")
	}
	return c.CompleteLogin(ctx, token, "wechat_qr")
}
