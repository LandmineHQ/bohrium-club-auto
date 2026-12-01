package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/openai"
)

func TestGatewayBalanceDisplaySettings(t *testing.T) {
	srv, _, password := setupTestServer(t)
	cookie := adminCookie(t, srv, password)
	request := func(method, path, body string, authenticated bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if authenticated {
			req.AddCookie(cookie)
		}
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}
	status := func(currency string, rate float64) {
		t.Helper()
		rec := request(http.MethodGet, "/api/gateway/status", "", true)
		var payload struct {
			Config struct {
				BalanceCurrency string  `json:"balanceCurrency"`
				PhotonPerCNY    float64 `json:"photonPerCny"`
			} `json:"config"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusOK || payload.Config.BalanceCurrency != currency || payload.Config.PhotonPerCNY != rate {
			t.Fatalf("unexpected gateway settings: %d %s", rec.Code, rec.Body.String())
		}
	}
	balance := func(want string) {
		t.Helper()
		key := srv.cfg.Get().Gateway.APIKeys[0]
		req := httptest.NewRequest(http.MethodGet, "/v1/user/balance", nil)
		req.Header.Set("Authorization", "Bearer "+key.Key)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		var payload openai.UserBalanceResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusOK || payload.Balance.String() != want {
			t.Fatalf("balance did not immediately reflect settings: %d %s", rec.Code, rec.Body.String())
		}
	}

	for _, method := range []string{http.MethodGet, http.MethodPut} {
		path := "/api/gateway/status"
		if method == http.MethodPut {
			path = "/api/gateway/settings"
		}
		if rec := request(method, path, `{"balanceCurrency":"CNY","photonPerCny":200}`, false); rec.Code != http.StatusUnauthorized {
			t.Fatalf("unprotected settings: %s %s: %d", method, path, rec.Code)
		}
	}
	status("PHOTON", 100)
	if _, err := srv.cfg.Update(func(c *config.Config) error {
		c.Gateway.APIKeys[0].PhotonQuota = 100
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	balance("100")

	rec := request(http.MethodPut, "/api/gateway/settings", `{"balanceCurrency":" cny ","photonPerCny":200}`, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("save failed: %d %s", rec.Code, rec.Body.String())
	}
	var updated struct {
		Config config.GatewayConfig `json:"config"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.Config.BalanceCurrency != "CNY" || updated.Config.PhotonPerCNY != 200 {
		t.Fatalf("unexpected save response: %+v", updated.Config)
	}
	status("CNY", 200)
	balance("0.50")
	// A partial update keeps the selected currency and changes the live rate.
	if rec := request(http.MethodPut, "/api/gateway/settings", `{"photonPerCny":100}`, true); rec.Code != http.StatusOK {
		t.Fatalf("rate update failed: %s", rec.Body.String())
	}
	balance("1.00")
	if rec := request(http.MethodPut, "/api/gateway/settings", `{"corsOrigins":"https://fixture.invalid"}`, true); rec.Code != http.StatusOK {
		t.Fatalf("unrelated save failed: %s", rec.Body.String())
	}
	status("CNY", 100)

	before, err := os.ReadFile(srv.cfg.Path())
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		`{"balanceCurrency":"USD"}`, `{"balanceCurrency":""}`,
		`{"balanceCurrency":"PHOTON","photonPerCny":0}`,
		`{"photonPerCny":-1}`, `{"photonPerCny":"100"}`,
		`{"photonPerCny":1e999}`, `{"photonPerCny":NaN}`,
	} {
		if rec := request(http.MethodPut, "/api/gateway/settings", body, true); rec.Code != http.StatusBadRequest {
			t.Fatalf("accepted invalid settings %s: %d %s", body, rec.Code, rec.Body.String())
		}
		status("CNY", 100)
		after, err := os.ReadFile(srv.cfg.Path())
		if err != nil || string(after) != string(before) {
			t.Fatalf("invalid save changed persisted config: %v", err)
		}
	}
	reloaded, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Get().Gateway; got.BalanceCurrency != "CNY" || got.PhotonPerCNY != 100 {
		t.Fatalf("settings did not survive reload: %q/%v", got.BalanceCurrency, got.PhotonPerCNY)
	}
	if rec := request(http.MethodPut, "/api/gateway/settings", `{"balanceCurrency":"PHOTON"}`, true); rec.Code != http.StatusOK {
		t.Fatalf("currency reset failed: %s", rec.Body.String())
	}
	status("PHOTON", 100)
	balance("100")
}
