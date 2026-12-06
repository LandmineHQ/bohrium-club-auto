package openai

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/store"
)

func TestUserBalancePhotonQuotaMode(t *testing.T) {
	key := config.APIKey{ID: "key_photon", Name: "photon", Enabled: true, PhotonQuota: 100}
	resp := buildUserBalanceResponse(key, 0, 0, 30, 0, 999.75, config.GatewayConfig{BalanceCurrency: "CNY"}, time.Now().UTC())
	if resp.Unit != config.QuotaUnitCNY || resp.Currency != config.QuotaUnitCNY || resp.Balance != "0.70" || resp.Unlimited || !resp.IsAvailable {
		t.Fatalf("unexpected CNY balance: %+v", resp)
	}
	if resp.PoolTotal != 999 || resp.PoolUnit != config.QuotaUnitPhoton {
		t.Fatalf("pool must retain its original photon units: %+v", resp)
	}
	if resp.Quota.Unit != config.QuotaUnitPhoton || resp.Quota.PhotonLimit != 100 || resp.Quota.PhotonUsed != 30 || resp.Quota.PhotonRemaining != 70 {
		t.Fatalf("unexpected photon quota view: %+v", resp.Quota)
	}
	want := BalanceCurrencyInfo{Currency: "CNY", TotalBalance: "0.70", GrantedBalance: "1.00", ToppedUpBalance: "0.00"}
	if len(resp.BalanceInfos) != 1 || resp.BalanceInfos[0] != want {
		t.Fatalf("balance_infos = %+v, want %+v", resp.BalanceInfos, want)
	}
}

func TestUserBalanceCurrencySelection(t *testing.T) {
	for _, tc := range []struct {
		name     string
		key      config.APIKey
		gateway  config.GatewayConfig
		pool     float64
		want     string
		currency string
	}{
		{"legacy photon", config.APIKey{PhotonQuota: 100}, config.GatewayConfig{}, 100, "70", "PHOTON"},
		{"legacy unlimited", config.APIKey{}, config.GatewayConfig{}, 2468.75, "2468", "PHOTON"},
		{"explicit photon", config.APIKey{PhotonQuota: 100}, config.GatewayConfig{BalanceCurrency: "PHOTON"}, 100, "70", "PHOTON"},
		{"CNY photon", config.APIKey{PhotonQuota: 100}, config.GatewayConfig{BalanceCurrency: "CNY"}, 100, "0.70", "CNY"},
		{"CNY unlimited", config.APIKey{}, config.GatewayConfig{BalanceCurrency: "CNY"}, 2468.75, "24.69", "CNY"},
		{"custom rate unlimited", config.APIKey{}, config.GatewayConfig{BalanceCurrency: "CNY", PhotonPerCNY: 200}, 100, "0.50", "CNY"},
		{"token overrides CNY", config.APIKey{TokenQuota: 10000, DailyTokenQuota: 1000}, config.GatewayConfig{BalanceCurrency: "CNY", PhotonPerCNY: 200}, 1000, "700", "TOKEN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.key.Enabled = true
			resp := buildUserBalanceResponse(tc.key, 2500, 300, 30, 0, tc.pool, tc.gateway, time.Now().UTC())
			if resp.Balance.String() != tc.want || resp.Currency != tc.currency || resp.Unit != tc.currency || !resp.IsAvailable {
				t.Fatalf("unexpected response: %+v", resp)
			}
			if len(resp.BalanceInfos) != 1 || resp.BalanceInfos[0].Currency != tc.currency || resp.BalanceInfos[0].TotalBalance != tc.want {
				t.Fatalf("unexpected balance_infos: %+v", resp.BalanceInfos)
			}
		})
	}
}

func TestUserBalancePhotonRoundingAndExhaustion(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int64
		used  float64
		rate  float64
		want  string
	}{
		{"fractional photon", 100, 99.01, 100, "0.01"},
		{"sub-cent remainder", 100, 99.99, 100, "0.01"},
		{"exact amount", 100, 55, 100, "0.45"},
		{"whole yuan", 100, 0, 100, "1.00"},
		{"decimal subtraction", 1, 0.7, 10, "0.03"},
		{"exhausted", 100, 100, 100, "0.00"},
		{"overdrawn", 100, 101, 100, "0.00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := config.APIKey{Enabled: true, PhotonQuota: tc.limit}
			resp := buildUserBalanceResponse(key, 0, 0, tc.used, 0, 0, config.GatewayConfig{BalanceCurrency: "CNY", PhotonPerCNY: tc.rate}, time.Now().UTC())
			if resp.Balance.String() != tc.want || resp.IsAvailable != (tc.used < float64(tc.limit)) {
				t.Fatalf("unexpected response: %+v", resp)
			}
		})
	}
}

func TestPhotonAmountToCNY(t *testing.T) {
	for _, tc := range []struct {
		name    string
		photons float64
		rate    float64
		want    string
	}{
		{"default rate", 70, 100, "0.70"},
		{"fractional cent rounds up", 87.5, 100, "0.88"},
		{"positive remainder", 1e-12, 100, "0.01"},
		{"configured rate", 70, 200, "0.35"},
		{"exact odd rate", 1.11, 3, "0.37"},
		{"odd rate rounds up", 1, 3, "0.34"},
		{"just above cent", 1.0000000005, 100, "0.02"},
		{"large value", 1e15 + 1, 100, "10000000000000.01"},
		{"small rate", 1, 1e-6, "1000000.00"},
		{"large rate", 1, 1e9, "0.01"},
		{"zero photons", 0, 100, "0.00"},
		{"negative photons", -5, 100, "0.00"},
		{"zero rate fallback", 70, 0, "0.70"},
		{"negative rate fallback", 70, -5, "0.70"},
		{"NaN rate fallback", 70, math.NaN(), "0.70"},
		{"infinite rate fallback", 70, math.Inf(1), "0.70"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := photonAmountToCNY(photonDecimal(tc.photons), config.GatewayConfig{PhotonPerCNY: tc.rate})
			if got.String() != tc.want {
				t.Fatalf("amount(%v, %v) = %s, want %s", tc.photons, tc.rate, got, tc.want)
			}
		})
	}
}

func TestUserBalanceTinyRateProducesValidJSON(t *testing.T) {
	key := config.APIKey{Enabled: true, PhotonQuota: 100}
	resp := buildUserBalanceResponse(key, 0, 0, 0, 0, 0, config.GatewayConfig{BalanceCurrency: "CNY", PhotonPerCNY: 1e-305}, time.Now().UTC())
	want := "1" + strings.Repeat("0", 307) + ".00"
	if resp.Balance.String() != want || resp.BalanceInfos[0].TotalBalance != want {
		t.Fatalf("unexpected tiny-rate conversion: %+v", resp)
	}
	if body, err := json.Marshal(resp); err != nil || !json.Valid(body) {
		t.Fatalf("invalid JSON: %s, %v", body, err)
	}
}

func TestUserBalanceTokenPrecisionAndDailyLimits(t *testing.T) {
	for _, tc := range []struct {
		key          config.APIKey
		total, daily int64
		want         int64
	}{
		{config.APIKey{DailyTokenQuota: 100}, 1000, 40, 60},
		{config.APIKey{TokenQuota: 100, DailyTokenQuota: 1000}, 80, 1, 20},
		{config.APIKey{TokenQuota: 100}, 101, 0, 0},
		{config.APIKey{TokenQuota: 1<<53 + 1}, 0, 0, 1<<53 + 1},
		{config.APIKey{TokenQuota: math.MaxInt64}, 0, 0, math.MaxInt64},
	} {
		tc.key.Enabled = true
		resp := buildUserBalanceResponse(tc.key, tc.total, tc.daily, 0, 0, 1000.75, config.GatewayConfig{BalanceCurrency: "CNY"}, time.Now().UTC())
		want := strconv.FormatInt(tc.want, 10)
		if resp.Balance.String() != want || resp.BalanceInfos[0].TotalBalance != want || resp.Currency != "TOKEN" || resp.IsAvailable != (tc.want > 0) || resp.PoolTotal != 1000 || resp.PoolUnit != "PHOTON" {
			t.Fatalf("token response changed: %+v", resp)
		}
		body, err := json.Marshal(resp)
		if err != nil || !strings.Contains(string(body), `"balance":`+want+`,`) {
			t.Fatalf("token integer was not preserved: %s, %v", body, err)
		}
	}
}

func TestQuotaUnitIsExclusive(t *testing.T) {
	photon := config.APIKey{PhotonQuota: 5, TokenQuota: 100}
	if got := photon.QuotaUnit(); got != config.QuotaUnitPhoton {
		t.Fatalf("photon quota must win before normalization: %q", got)
	}
	photon.NormalizeQuotaMode()
	if photon.TokenQuota != 0 || photon.DailyTokenQuota != 0 {
		t.Fatalf("normalize must clear token quotas: %+v", photon)
	}
	if got := (config.APIKey{}).QuotaUnit(); got != "" {
		t.Fatalf("unlimited key unit = %q, want empty", got)
	}
}

func TestUserBalanceCNYJSONShape(t *testing.T) {
	key := config.APIKey{Enabled: true, PhotonQuota: 100}
	body, err := json.Marshal(buildUserBalanceResponse(key, 0, 0, 30, 0, 999, config.GatewayConfig{BalanceCurrency: "CNY"}, time.Now().UTC()))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"balance":0.70,"currency":"CNY"`, `"unit":"CNY"`, `"total_balance":"0.70"`, `"granted_balance":"1.00"`, `"photon_remaining":70`, `"pool_unit":"PHOTON"`} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("balance JSON missing %q: %s", want, body)
		}
	}
}

func TestPhotonQuotaAndBalanceUseOnlyAuthenticatedKey(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BOHRIUM_DATA_DIR", dir)
	t.Setenv("BOHRIUM_ADMIN_PASSWORD", "test-password")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Update(func(c *config.Config) error {
		c.Gateway.BalanceCurrency = "CNY"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	g := &Gateway{cfg: cfg, mgr: bohrium.NewManager(nil, cfg, st)}
	key := config.APIKey{ID: "key-a", Name: "A", Enabled: true, PhotonQuota: 3}
	for _, rec := range []store.GatewayUsageRecord{
		{ID: "a", APIKeyID: key.ID, RunID: "run", PhotonState: store.PhotonStatePriced, PhotonCost: 2.25},
		{ID: "b", APIKeyID: "key-b", RunID: "run", PhotonState: store.PhotonStateSettled, PhotonCost: 100},
	} {
		if err := st.RecordGatewayUsage(rec); err != nil {
			t.Fatal(err)
		}
	}
	balance := func() UserBalanceResponse {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v1/user/balance", nil)
		req = req.WithContext(withCallerKeyPolicy(req.Context(), key))
		rec := httptest.NewRecorder()
		g.handleGetUserBalance(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("balance failed: %d %s", rec.Code, rec.Body.String())
		}
		var resp UserBalanceResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}
	if got := balance(); got.APIKeyID != "key-a" || got.Balance != "0.01" || got.Quota.PhotonUsed != 2.25 || !got.IsAvailable {
		t.Fatalf("balance leaked another key's usage: %+v", got)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	if !g.enforceKeyQuota(httptest.NewRecorder(), req, key) {
		t.Fatal("another key's usage exhausted current key")
	}
	if err := st.UpdateGatewayUsagePhoton("a", "key-b", store.PhotonStateSettled, 3); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	if g.enforceKeyQuota(rec, req, key) || rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "photon_quota_exceeded") {
		t.Fatalf("exhausted photon quota was admitted: %d %s", rec.Code, rec.Body.String())
	}
	if got := balance(); got.Balance != "0.00" || got.IsAvailable || got.Quota.PhotonUsed != 3 {
		t.Fatalf("exhausted balance must remain readable: %+v", got)
	}
}

func TestUserBalancePhotonDailyDimension(t *testing.T) {
	for _, tc := range []struct {
		name         string
		key          config.APIKey
		photonUsed   float64
		dailyUsed    float64
		currency     string
		wantBalance  string
		wantGranted  string
		wantTotalRem float64
		wantDailyRem float64
		wantAvail    bool
	}{
		{
			name:       "daily is tighter",
			key:        config.APIKey{PhotonQuota: 100, DailyPhotonQuota: 50},
			photonUsed: 30, dailyUsed: 40,
			currency: "PHOTON", wantBalance: "10", wantGranted: "100",
			wantTotalRem: 70, wantDailyRem: 10, wantAvail: true,
		},
		{
			name:       "total is tighter",
			key:        config.APIKey{PhotonQuota: 100, DailyPhotonQuota: 50},
			photonUsed: 95, dailyUsed: 5,
			currency: "PHOTON", wantBalance: "5", wantGranted: "100",
			wantTotalRem: 5, wantDailyRem: 45, wantAvail: true,
		},
		{
			name:       "daily exhausted",
			key:        config.APIKey{PhotonQuota: 100, DailyPhotonQuota: 50},
			photonUsed: 10, dailyUsed: 50,
			currency: "PHOTON", wantBalance: "0", wantGranted: "100",
			wantTotalRem: 90, wantDailyRem: 0, wantAvail: false,
		},
		{
			name:       "daily only grants the daily limit",
			key:        config.APIKey{DailyPhotonQuota: 20},
			photonUsed: 999, dailyUsed: 4,
			currency: "PHOTON", wantBalance: "16", wantGranted: "20",
			wantTotalRem: -1, wantDailyRem: 16, wantAvail: true,
		},
		{
			name:       "total only leaves the daily dimension disabled",
			key:        config.APIKey{PhotonQuota: 100},
			photonUsed: 30, dailyUsed: 0,
			currency: "PHOTON", wantBalance: "70", wantGranted: "100",
			wantTotalRem: 70, wantDailyRem: -1, wantAvail: true,
		},
		{
			name:       "daily is tighter in CNY",
			key:        config.APIKey{PhotonQuota: 100, DailyPhotonQuota: 50},
			photonUsed: 30, dailyUsed: 40,
			currency: "CNY", wantBalance: "0.10", wantGranted: "1.00",
			wantTotalRem: 70, wantDailyRem: 10, wantAvail: true,
		},
		{
			name:       "fractional usage keeps exact cents",
			key:        config.APIKey{DailyPhotonQuota: 1},
			photonUsed: 0, dailyUsed: 0.7,
			currency: "CNY", wantBalance: "0.01", wantGranted: "0.01",
			wantTotalRem: -1, wantDailyRem: 0.3, wantAvail: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.key.Enabled = true
			resp := buildUserBalanceResponse(tc.key, 0, 0, tc.photonUsed, tc.dailyUsed, 0,
				config.GatewayConfig{BalanceCurrency: tc.currency}, time.Now().UTC())
			if resp.Balance.String() != tc.wantBalance || resp.BalanceInfos[0].GrantedBalance != tc.wantGranted {
				t.Fatalf("balance = %s granted = %s, want %s / %s", resp.Balance, resp.BalanceInfos[0].GrantedBalance, tc.wantBalance, tc.wantGranted)
			}
			if resp.IsAvailable != tc.wantAvail || resp.Unlimited {
				t.Fatalf("availability = %v unlimited = %v, want %v / false", resp.IsAvailable, resp.Unlimited, tc.wantAvail)
			}
			if resp.Quota.PhotonRemaining != tc.wantTotalRem || resp.Quota.PhotonDailyRemain != tc.wantDailyRem {
				t.Fatalf("quota view = %+v, want total %v daily %v", resp.Quota, tc.wantTotalRem, tc.wantDailyRem)
			}
			if resp.Quota.PhotonDailyLimit != tc.key.DailyPhotonQuota || resp.Quota.PhotonDailyUsed != tc.dailyUsed {
				t.Fatalf("daily fields missing: %+v", resp.Quota)
			}
			// A disabled dimension must keep limit 0 while its remaining reports
			// -1, so clients cannot read "not limited" as "nothing left".
			if resp.Quota.PhotonLimit != tc.key.PhotonQuota {
				t.Fatalf("photon_limit = %d, want %d (disabled dimension stays 0)", resp.Quota.PhotonLimit, tc.key.PhotonQuota)
			}
			if tc.key.PhotonQuota == 0 && resp.Quota.PhotonRemaining != -1 {
				t.Fatalf("disabled total dimension must report remaining -1, got %v", resp.Quota.PhotonRemaining)
			}
			if tc.key.DailyPhotonQuota == 0 && resp.Quota.PhotonDailyRemain != -1 {
				t.Fatalf("disabled daily dimension must report remaining -1, got %v", resp.Quota.PhotonDailyRemain)
			}
		})
	}
}
