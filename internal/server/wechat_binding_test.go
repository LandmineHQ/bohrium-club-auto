package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"bohrium-club-auto/internal/bohrium"
)

func TestWeChatBindingSessionsIsolationExpiryAndRetry(t *testing.T) {
	var sessions weChatBindingSessions
	now := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	a := bohrium.WeChatBindingIdentity{OpenID: "open-a", UnionID: "union-a"}
	b := bohrium.WeChatBindingIdentity{OpenID: "open-b", UnionID: "union-b"}
	idA, expiry, err := sessions.remember("scene-a", a, now)
	if err != nil {
		t.Fatal(err)
	}
	again, againExpiry, err := sessions.remember("scene-a", a, now.Add(time.Minute))
	if err != nil || again != idA || !againExpiry.Equal(expiry) {
		t.Fatal("repeated polls extended binding hard TTL or changed identity")
	}
	idB, _, err := sessions.remember("scene-b", b, now)
	if err != nil || idA == idB {
		t.Fatal("different scenes share a binding reference")
	}
	got, status := sessions.lookup(idB, now, false)
	if status != 200 || got != b {
		t.Fatalf("scene B resolved to wrong identity: %+v %d", got, status)
	}
	if _, status = sessions.lookup(idA, now, true); status != 200 {
		t.Fatal(status)
	}
	if _, status = sessions.lookup(idA, now, true); status != 409 {
		t.Fatal("overlapping completion was not rejected")
	}
	sessions.finish(idA, false)
	if _, status = sessions.lookup(idA, now, true); status != 200 {
		t.Fatal("failed completion cannot be retried")
	}
	sessions.finish(idA, true)
	if _, status = sessions.lookup(idA, now, false); status != 410 {
		t.Fatal("completed binding can be replayed")
	}
	if _, status = sessions.lookup(idB, expiry, false); status != 410 {
		t.Fatal("binding did not expire at hard TTL")
	}
	var restarted weChatBindingSessions
	if _, status = restarted.lookup(idB, now, false); status != 410 {
		t.Fatal("binding context survived restart unexpectedly")
	}
}

func TestWeChatBindingSessionsCapacityIsBounded(t *testing.T) {
	var sessions weChatBindingSessions
	now := time.Now().UTC()
	for i := 0; i < maxWeChatBindings; i++ {
		if _, _, err := sessions.remember(fmt.Sprint(i), bohrium.WeChatBindingIdentity{OpenID: fmt.Sprint(i), UnionID: "u"}, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := sessions.remember("overflow", bohrium.WeChatBindingIdentity{}, now); err == nil {
		t.Fatal("unbounded binding identity storage")
	}
	if _, _, err := sessions.remember("new", bohrium.WeChatBindingIdentity{}, now.Add(weChatBindingTTL)); err != nil {
		t.Fatal("expired bindings were not purged")
	}
}

func weChatAdminRequest(srv *Server, pw, method, path string, body any) *httptest.ResponseRecorder {
	encoded, _ := json.Marshal(body)
	req := httptest.NewRequest(method, path, bytes.NewReader(encoded))
	req.Header.Set("Content-Type", "application/json")
	if pw != "" {
		req.Header.Set("X-Admin-Password", pw)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func weChatServerTestJWT(uid int64) string {
	payload := fmt.Sprintf(`{"exp":4102444800,"identity":{"userId":%d,"orgId":0,"userType":"bohrVersion"}}`, uid)
	return "eyJhbGciOiJIUzI1NiJ9." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".fixture-signature"
}

func TestWeChatBindingAdminAPIEndToEnd(t *testing.T) {
	srv, st, pw := setupTestServer(t)
	var mu sync.Mutex
	var bindings []map[string]any
	smsCalls := 0
	tokenA, tokenB := weChatServerTestJWT(701), weChatServerTestJWT(702)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/account/wechat/qr_code/check_login_status":
			scene := r.URL.Query().Get("sceneId")
			if scene != "a" && scene != "b" {
				t.Errorf("unexpected scene %q", scene)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"status": "binding", "openId": "openid-" + scene, "unionId": "unionid-" + scene}})
		case "/api/account/code/send_by_phone_v3":
			mu.Lock()
			smsCalls++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"code":0,"data":null}`))
		case "/api/account/wechat/regist_and_bind":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			bindings = append(bindings, body)
			mu.Unlock()
			if body["phoneCode"] == "000000" {
				_, _ = w.Write([]byte(`{"code":180014}`))
				return
			}
			open := fmt.Sprint(body["openId"])
			tok := tokenA
			if open == "openid-b" {
				tok = tokenB
			}
			if body["unionId"] != "unionid-"+strings.TrimPrefix(open, "openid-") {
				t.Errorf("binding mixed identities: %#v", body)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"token": tok}})
		case "/api/platform/session":
			_, _ = w.Write([]byte(`{"logged_in":true,"binding":{"nickname":"WeChat fixture"}}`))
		case "/bohrapi/v1/account/info":
			_, _ = w.Write([]byte(`{"code":0,"data":{"weChatNickname":"WeChat fixture"}}`))
		case "/bohrapi/v1/sigma-search/api/v1/scix/membership/client-activity":
			_, _ = w.Write([]byte(`{"code":0,"data":{"newUserBenefitWithinPeriod":false,"newUserBenefitFirstLogin":false}}`))
		default:
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		}
	}))
	defer upstream.Close()
	srv.mgr.SetEndpoints(bohrium.Endpoints{PlatformBase: upstream.URL, WWWBase: upstream.URL, ClubBase: upstream.URL})
	for _, path := range []string{"/api/bohrium/wechat/binding/code", "/api/bohrium/wechat/binding/complete"} {
		if rec := weChatAdminRequest(srv, "", http.MethodPost, path, nil); rec.Code != 401 {
			t.Fatalf("unprotected %s: %d", path, rec.Code)
		}
	}
	poll := func(scene string) string {
		rec := weChatAdminRequest(srv, pw, http.MethodGet, "/api/bohrium/wechat/poll?sceneId="+scene, nil)
		if rec.Code != 200 {
			t.Fatalf("poll: %d %s", rec.Code, rec.Body)
		}
		if strings.Contains(rec.Body.String(), "openid-") || strings.Contains(rec.Body.String(), "unionid-") {
			t.Fatal("WeChat identity leaked to browser")
		}
		var body struct {
			Data struct {
				Status    string    `json:"status"`
				BindingID string    `json:"bindingId"`
				ExpiresAt time.Time `json:"bindingExpiresAt"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.Data.Status != "binding" || body.Data.BindingID == "" || body.Data.ExpiresAt.IsZero() {
			t.Fatalf("missing binding continuation: %s", rec.Body)
		}
		return body.Data.BindingID
	}
	idA, idB := poll("a"), poll("b")
	if idA == idB {
		t.Fatal("QR scenes share binding references")
	}
	if again := poll("a"); again != idA {
		t.Fatal("poll replaced a pending binding")
	}
	codeBody := map[string]any{"bindingId": idA, "target": "13800000000", "countryCode": "86", "ticket": "proof", "randStr": "rand", "captchaAppId": 194611140}
	if rec := weChatAdminRequest(srv, pw, http.MethodPost, "/api/bohrium/wechat/binding/code", codeBody); rec.Code != 200 {
		t.Fatalf("SMS: %d %s", rec.Code, rec.Body)
	}
	complete := func(id, target, code string) *httptest.ResponseRecorder {
		return weChatAdminRequest(srv, pw, http.MethodPost, "/api/bohrium/wechat/binding/complete", map[string]any{"bindingId": id, "target": target, "countryCode": "86", "code": code, "label": "bound fixture"})
	}
	if rec := complete(idA, "13800000000", "000000"); rec.Code != 400 || !strings.Contains(rec.Body.String(), "验证码错误") {
		t.Fatalf("wrong code hidden: %d %s", rec.Code, rec.Body)
	}
	accounts, err := st.ListAccounts()
	if err != nil || len(accounts) != 0 {
		t.Fatal("failed binding persisted an account")
	}
	for _, attempt := range []struct{ id, target string }{{idB, "13900000000"}, {idA, "13800000000"}} {
		rec := complete(attempt.id, attempt.target, "123456")
		if rec.Code != 200 {
			t.Fatalf("complete: %d %s", rec.Code, rec.Body)
		}
		for _, secret := range []string{tokenA, tokenB, "openid-a", "openid-b", "unionid-a", "unionid-b"} {
			if strings.Contains(rec.Body.String(), secret) {
				t.Fatal("binding completion leaked credential or identity")
			}
		}
	}
	if rec := complete(idA, "13800000000", "123456"); rec.Code != 410 {
		t.Fatal("completed binding was not consumed")
	}
	if rec := complete("forged", "13800000000", "123456"); rec.Code != 410 {
		t.Fatal("forged binding reference accepted")
	}
	accounts, err = st.ListAccounts()
	if err != nil || len(accounts) != 2 {
		t.Fatalf("accounts=%+v err=%v", accounts, err)
	}
	if accounts[0].StoreID == "" || accounts[0].StoreID == accounts[1].StoreID {
		t.Fatal("accounts lost StoreID isolation")
	}
	for _, acc := range accounts {
		if acc.PoolEnabled || acc.LoginMethod != "wechat_qr" {
			t.Fatalf("unexpected account defaults: %+v", acc)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if smsCalls != 1 || len(bindings) != 3 {
		t.Fatalf("unexpected upstream calls: SMS=%d bindings=%d", smsCalls, len(bindings))
	}
	if bindings[0]["openId"] != "openid-a" || bindings[1]["openId"] != "openid-b" || bindings[2]["openId"] != "openid-a" {
		t.Fatalf("cross-scene binding: %#v", bindings)
	}
}
