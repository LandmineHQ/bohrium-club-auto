package bohrium

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"bohrium-club-auto/internal/chromehttp"
	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/store"
)

func weChatTestClient(t *testing.T, handler http.HandlerFunc) (*Client, *store.Store) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("BOHRIUM_DATA_DIR", tmp)
	t.Setenv("BOHRIUM_ADMIN_PASSWORD", "wechat-test-admin")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(tmp)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	upstream := httptest.NewServer(handler)
	t.Cleanup(upstream.Close)
	httpClient, err := chromehttp.New(chromehttp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	cli := NewClient(httpClient, cfg, st)
	cli.SetEndpoints(Endpoints{PlatformBase: upstream.URL, WWWBase: upstream.URL, ClubBase: upstream.URL})
	return cli, st
}

func assertWeChatChromeHeaders(t *testing.T, r *http.Request) {
	t.Helper()
	if !strings.Contains(r.UserAgent(), "Chrome/") {
		t.Errorf("missing Chrome UA: %q", r.UserAgent())
	}
	for _, name := range []string{"Sec-CH-UA", "Sec-CH-UA-Mobile", "Sec-CH-UA-Platform", "Accept-Language", "Origin", "Referer"} {
		if r.Header.Get(name) == "" {
			t.Errorf("missing %s on %s", name, r.URL.Path)
		}
	}
}

func TestWeChatBindingPollAndBusinessErrors(t *testing.T) {
	cases := []struct {
		name, body, status string
		wantError          bool
	}{
		{"waiting", `{"code":0,"data":{"status":"waiting"}}`, "waiting", false},
		{"binding", `{"code":0,"data":{"status":"binding","openId":"fixture-open","unionId":"fixture-union-1234"}}`, "binding", false},
		{"expired", `{"code":0,"data":{"status":"expired"}}`, "expired", false},
		{"confirmed_without_token", `{"code":0,"data":{"status":"confirmed"}}`, "confirmed", false},
		{"business_failure", `{"code":180001,"message":"scene rejected","data":{"status":"waiting"}}`, "", true},
		{"missing_code", `{"data":{"status":"waiting"}}`, "", true},
		{"numeric_status", `{"code":0,"data":{"status":1}}`, "", true},
		{"missing_identity", `{"code":0,"data":{"status":"binding","openId":"fixture-open"}}`, "", true},
		{"wrong_data_shape", `{"code":0,"data":[]}`, "", true},
		{"invalid_json", `<html>upstream error</html>`, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cli, st := weChatTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				assertWeChatChromeHeaders(t, r)
				if r.URL.Query().Get("sceneId") != "scene-fixture" || r.URL.Query().Get("channel") != DesktopLoginChannel {
					t.Errorf("unexpected poll query: %v", r.URL.Query())
				}
				_, _ = w.Write([]byte(tc.body))
			})
			res, err := cli.PollWeChatQR(context.Background(), "scene-fixture")
			if (err != nil) != tc.wantError {
				t.Fatalf("res=%+v err=%v wantError=%v", res, err, tc.wantError)
			}
			if err != nil {
				return
			}
			if res.Status != tc.status || res.LoggedIn {
				t.Fatalf("unexpected result: %+v", res)
			}
			if tc.status == "binding" {
				if res.BindingIdentity == nil || res.BindingIdentity.OpenID != "fixture-open" || res.BindingIdentity.UnionID != "fixture-union-1234" {
					t.Fatalf("binding identity was lost: %+v", res)
				}
				encoded, _ := json.Marshal(res)
				if strings.Contains(string(encoded), "fixture-open") || strings.Contains(string(encoded), "fixture-union") {
					t.Fatal("binding identity exposed through JSON")
				}
			}
			accounts, err := st.ListAccounts()
			if err != nil || len(accounts) != 0 {
				t.Fatalf("poll persisted an unauthenticated account: %v %v", accounts, err)
			}
		})
	}
}

func TestWeChatBindingSMSContract(t *testing.T) {
	calls := 0
	cli, _ := weChatTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		assertWeChatChromeHeaders(t, r)
		if r.Method != http.MethodPost || r.URL.Path != "/api/account/code/send_by_phone_v3" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		// WeChat phone binding SMS omits tokenKey.
		want := map[string]any{"phone": "+8613800000000", "channel": DesktopLoginChannel, "sceneType": float64(2), "Version": "v2", "captchaSceneId": "1cg9xwt4", "businessLine": "bohrium", "ticket": "captcha-fixture", "randStr": "rand-fixture", "captchaAppId": float64(DefaultTencentCaptchaAppID)}
		if !reflect.DeepEqual(payload, want) {
			t.Errorf("binding SMS differs from recon contract: got %#v want %#v", payload, want)
		}
		if ref := r.Header.Get("Referer"); !strings.Contains(ref, "channel="+DesktopLoginChannel) {
			t.Errorf("binding SMS must keep the desktop login origin, got Referer=%q", ref)
		}
		// The official sender does not require response.data.
		_, _ = w.Write([]byte(`{"code":0}`))
	})
	ctx := context.Background()
	if err := cli.SendWeChatBindingCode(ctx, "13800000000", "86", nil); err == nil || calls != 0 {
		t.Fatal("SMS sent without interactive captcha proof")
	}
	if err := cli.SendWeChatBindingCode(ctx, "13800000000", "86", &CaptchaProof{Ticket: "captcha-fixture"}); err == nil || calls != 0 {
		t.Fatal("SMS sent with incomplete captcha proof")
	}
	proof := &CaptchaProof{Ticket: "captcha-fixture", RandStr: "rand-fixture", CaptchaAppID: DefaultTencentCaptchaAppID}
	if err := cli.SendWeChatBindingCode(ctx, "13800000000", "86", proof); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("unexpected SMS requests: %d", calls)
	}
}

func TestWeChatPhoneBindingNativeContractAndPersistence(t *testing.T) {
	token := makeTestJWT(99881, 99882, time.Now().Add(24*time.Hour))
	bindCalls := 0
	cli, st := weChatTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/account/wechat/regist_and_bind":
			bindCalls++
			assertWeChatChromeHeaders(t, r)
			if r.Method != http.MethodPut {
				t.Errorf("method=%s want PUT", r.Method)
			}
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			assertExactJSONKeys(t, "wechat binding", payload, []string{"openId", "unionId", "nickName", "phone", "phoneCode", "channel", "refer", "businessLine", "device"})
			if payload["openId"] != "fixture-open" || payload["unionId"] != "fixture-union-1234" || payload["nickName"] != "微信用户1234" || payload["phone"] != "+8613800000000" || payload["phoneCode"] != "123456" || payload["channel"] != DesktopLoginChannel || payload["businessLine"] != "bohrium" {
				t.Errorf("unexpected binding contract: %#v", payload)
			}
			if ref := r.Header.Get("Referer"); !strings.Contains(ref, "channel="+DesktopLoginChannel) {
				t.Errorf("wechat binding must keep the desktop login origin, got Referer=%q", ref)
			}
			device, err := base64.StdEncoding.DecodeString(asString(payload["device"]))
			if err != nil {
				t.Error(err)
			}
			var dev map[string]any
			_ = json.Unmarshal(device, &dev)
			assertExactJSONKeys(t, "binding device", dev, []string{"userAgent", "screenInfo", "memory"})
			assertExactJSONKeys(t, "binding screen", asMap(dev["screenInfo"]), []string{"with", "height"})
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"token": token, "regOrLogin": "login"}})
		case "/bohrapi/v1/account/info":
			_, _ = w.Write([]byte(`{"code":0,"data":{"userId":99881,"weChatNickname":"Bound user"}}`))
		case "/api/platform/session":
			_, _ = w.Write([]byte(`{"logged_in":true,"binding":{"nickname":"Bound user"}}`))
		case "/bohrapi/v1/sigma-search/api/v1/scix/membership/client-activity":
			_, _ = w.Write([]byte(`{"code":0,"data":{"newUserBenefitWithinPeriod":false,"newUserBenefitFirstLogin":false}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	identity := WeChatBindingIdentity{OpenID: "fixture-open", UnionID: "fixture-union-1234"}
	if _, err := cli.BindWeChatPhone(context.Background(), identity, "13800000000", "86", "12"); err == nil || bindCalls != 0 {
		t.Fatal("invalid SMS code reached upstream")
	}
	auth, err := cli.BindWeChatPhone(context.Background(), identity, "13800000000", "86", "123456")
	if err != nil {
		t.Fatal(err)
	}
	if auth.UserID != 99881 || auth.LoginMethod != "wechat_qr" {
		t.Fatalf("unexpected auth: %+v", auth)
	}
	accounts, err := st.ListAccounts()
	if err != nil || len(accounts) != 1 || accounts[0].Token != token || accounts[0].PoolEnabled || accounts[0].StoreID == "" {
		t.Fatalf("binding did not persist isolated opt-in account: %+v %v", accounts, err)
	}
}

func TestWeChatBindingFailuresDoNotCreateAccounts(t *testing.T) {
	for _, body := range []string{`{"code":180014}`, `{"code":180023}`, `{"code":1900003}`, `{"code":0,"data":{"status":"binding"}}`} {
		t.Run(body, func(t *testing.T) {
			cli, st := weChatTestClient(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) })
			if _, err := cli.BindWeChatPhone(context.Background(), WeChatBindingIdentity{OpenID: "fixture-open", UnionID: "fixture-union"}, "13800000000", "86", "123456"); err == nil {
				t.Fatal("unsuccessful binding accepted")
			}
			accounts, err := st.ListAccounts()
			if err != nil || len(accounts) != 0 {
				t.Fatalf("failed binding created account: %+v %v", accounts, err)
			}
		})
	}
}
