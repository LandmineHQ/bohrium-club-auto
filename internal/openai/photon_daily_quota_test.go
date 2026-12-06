package openai_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/openai"
	"bohrium-club-auto/internal/store"
)

// TestPerKeyDailyPhotonQuota verifies that a daily photon limit is enforced on
// its own and alongside a lifetime limit, and that a rejection never consumes
// the key's own quota.
func TestPerKeyDailyPhotonQuota(t *testing.T) {
	for _, tc := range []struct {
		name       string
		total      int64
		daily      int64
		used       float64
		wantCode   string
		wantStatus int
	}{
		{name: "daily only", daily: 2, used: 2, wantCode: "daily_photon_quota_exceeded", wantStatus: http.StatusTooManyRequests},
		{name: "daily before total", total: 100, daily: 2, used: 2, wantCode: "daily_photon_quota_exceeded", wantStatus: http.StatusTooManyRequests},
		{name: "total before daily", total: 2, daily: 100, used: 2, wantCode: "photon_quota_exceeded", wantStatus: http.StatusTooManyRequests},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, gwSrv, st, _, apiKey, _ := setupTestGatewayEnvWithPolicy(t, true, func(cfg *config.Config) {
				for i := range cfg.Gateway.APIKeys {
					cfg.Gateway.APIKeys[i].PhotonQuota = tc.total
					cfg.Gateway.APIKeys[i].DailyPhotonQuota = tc.daily
				}
			}, nil)
			if err := st.RecordGatewayUsage(store.GatewayUsageRecord{
				ID: "photon_quota_" + tc.name, CreatedAt: time.Now().UTC(), APIKeyID: "env-1",
				RunID: "run-photon-" + tc.name, PhotonState: store.PhotonStateSettled, PhotonCost: tc.used, Status: 200,
			}); err != nil {
				t.Fatal(err)
			}
			req, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"dsflash-high","messages":[{"role":"user","content":"over quota"}]}`))
			req.Header.Set("Authorization", "Bearer "+apiKey)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			envelope := decodeOpenAIError(t, resp)
			if resp.StatusCode != tc.wantStatus || envelope.Error.Code != tc.wantCode || envelope.Error.Origin != "client" {
				t.Fatalf("expected %s, got status=%d envelope=%+v", tc.wantCode, resp.StatusCode, envelope)
			}

			// A rejected request must not be charged to the key it was rejected for.
			dailyUsed, err := st.GatewayKeyDailyPhotonUsageForAdmission("env-1", time.Now().UTC(), "Asia/Shanghai")
			if err != nil || dailyUsed != tc.used {
				t.Fatalf("rejection changed daily usage to %v (err=%v), want %v", dailyUsed, err, tc.used)
			}
			lifetime, err := st.GatewayKeyPhotonUsageForAdmission("env-1")
			if err != nil || lifetime != tc.used {
				t.Fatalf("rejection changed lifetime usage to %v (err=%v), want %v", lifetime, err, tc.used)
			}

			balanceReq, _ := http.NewRequest(http.MethodGet, gwSrv.URL+"/v1/user/balance", nil)
			balanceReq.Header.Set("Authorization", "Bearer "+apiKey)
			balanceResp, err := http.DefaultClient.Do(balanceReq)
			if err != nil {
				t.Fatal(err)
			}
			var balance openai.UserBalanceResponse
			_ = json.NewDecoder(balanceResp.Body).Decode(&balance)
			balanceResp.Body.Close()
			if balanceResp.StatusCode != http.StatusOK || balance.Balance != "0" || balance.IsAvailable {
				t.Fatalf("expected readable exhausted balance, got status=%d balance=%+v", balanceResp.StatusCode, balance)
			}
			if balance.Quota.PhotonDailyLimit != tc.daily || balance.Quota.PhotonDailyUsed != tc.used {
				t.Fatalf("unexpected daily photon quota view: %+v", balance.Quota)
			}
			wantDailyRemaining := float64(tc.daily) - tc.used
			if wantDailyRemaining < 0 {
				wantDailyRemaining = 0
			}
			if balance.Quota.PhotonDailyRemain != wantDailyRemaining {
				t.Fatalf("daily remaining = %v, want %v", balance.Quota.PhotonDailyRemain, wantDailyRemaining)
			}
		})
	}
}

// TestDailyPhotonQuotaAdmitsBelowLimit verifies that a key below its daily
// photon limit still reaches the upstream.
func TestDailyPhotonQuotaAdmitsBelowLimit(t *testing.T) {
	_, gwSrv, st, _, apiKey, _ := setupTestGatewayEnvWithPolicy(t, true, func(cfg *config.Config) {
		for i := range cfg.Gateway.APIKeys {
			cfg.Gateway.APIKeys[i].DailyPhotonQuota = 10
		}
	}, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"id":"photon-under","object":"chat.completion.chunk","created":1700000000,"model":"dsflash-high","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	})
	if err := st.RecordGatewayUsage(store.GatewayUsageRecord{
		ID: "photon_under", CreatedAt: time.Now().UTC(), APIKeyID: "env-1",
		RunID: "run-photon-under", PhotonState: store.PhotonStateSettled, PhotonCost: 9, Status: 200,
	}); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"dsflash-high","messages":[{"role":"user","content":"under quota"}]}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected admitted request, got %d", resp.StatusCode)
	}
}
