package openai

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/store"
)

func TestUserBalancePhotonQuotaMode(t *testing.T) {
	key := config.APIKey{ID: "key_photon", Name: "photon", Enabled: true, PhotonQuota: 100}
	resp := buildUserBalanceResponse(key, 0, 0, 30, 999, 100, time.Now().UTC())

	if resp.Unit != config.QuotaUnitCNY || resp.Currency != config.QuotaUnitCNY {
		t.Fatalf("unit/currency = %q/%q, want CNY", resp.Unit, resp.Currency)
	}
	if resp.Unlimited {
		t.Fatal("photon quota key must not be unlimited")
	}
	// 70 remaining photons at the default rate of 100 photons per CNY.
	if resp.Balance != 0.70 {
		t.Fatalf("balance = %v, want 0.70", resp.Balance)
	}
	if resp.PoolTotal != 9.99 {
		t.Fatalf("pool_total = %v, want 9.99", resp.PoolTotal)
	}
	if resp.Quota.Unit != config.QuotaUnitPhoton || resp.Quota.PhotonLimit != 100 ||
		resp.Quota.PhotonUsed != 30 || resp.Quota.PhotonRemaining != 70 {
		t.Fatalf("unexpected photon quota view: %+v", resp.Quota)
	}
	if len(resp.BalanceInfos) != 1 {
		t.Fatalf("unexpected balance_infos: %+v", resp.BalanceInfos)
	}
	if info := resp.BalanceInfos[0]; info.Currency != config.QuotaUnitCNY ||
		info.TotalBalance != "0.70" || info.GrantedBalance != "1.00" || info.ToppedUpBalance != "0.00" {
		t.Fatalf("unexpected balance_infos entry: %+v", info)
	}
	if !resp.IsAvailable {
		t.Fatal("key with remaining photon quota must be available")
	}
}

func TestUserBalancePhotonQuotaExhausted(t *testing.T) {
	key := config.APIKey{ID: "key_photon", Enabled: true, PhotonQuota: 10}
	resp := buildUserBalanceResponse(key, 0, 0, 10, 500, 100, time.Now().UTC())
	if resp.Balance != 0 || resp.IsAvailable {
		t.Fatalf("exhausted photon quota must report 0/unavailable: balance=%v available=%v", resp.Balance, resp.IsAvailable)
	}
}

func TestUserBalanceUnlimitedReportsPoolTotal(t *testing.T) {
	key := config.APIKey{ID: "key_unlimited", Name: "unlimited", Enabled: true}
	resp := buildUserBalanceResponse(key, 0, 0, 0, 2468.75, 100, time.Now().UTC())

	if !resp.Unlimited {
		t.Fatal("key without limits must be unlimited")
	}
	if resp.Unit != config.QuotaUnitCNY || resp.Currency != config.QuotaUnitCNY {
		t.Fatalf("unit/currency = %q/%q, want CNY", resp.Unit, resp.Currency)
	}
	// 2468.75 photons round up to whole cents: 24.69 CNY.
	if resp.Balance != 24.69 || resp.PoolTotal != 24.69 {
		t.Fatalf("balance/pool = %v/%v, want 24.69", resp.Balance, resp.PoolTotal)
	}
	if len(resp.BalanceInfos) != 1 || resp.BalanceInfos[0].TotalBalance != "24.69" ||
		resp.BalanceInfos[0].Currency != config.QuotaUnitCNY {
		t.Fatalf("unexpected balance_infos: %+v", resp.BalanceInfos)
	}
}

func TestUserBalanceTokenModeUnchanged(t *testing.T) {
	key := config.APIKey{ID: "key_token", Enabled: true, TokenQuota: 10000, DailyTokenQuota: 1000}
	resp := buildUserBalanceResponse(key, 2500, 300, 42, 1000, 100, time.Now().UTC())

	if resp.Unit != config.QuotaUnitToken || resp.Currency != config.QuotaUnitToken {
		t.Fatalf("unit/currency = %q/%q, want TOKEN", resp.Unit, resp.Currency)
	}
	if resp.Balance != 700 {
		t.Fatalf("balance = %v, want 700 (min of total and daily remaining)", resp.Balance)
	}
	if resp.Quota.Limit != 10000 || resp.Quota.Used != 2500 || resp.Quota.DailyLimit != 1000 || resp.Quota.DailyUsed != 300 {
		t.Fatalf("unexpected token quota view: %+v", resp.Quota)
	}
	if info := resp.BalanceInfos[0]; info.Currency != config.QuotaUnitToken || info.TotalBalance != "700" {
		t.Fatalf("token balance_infos must stay integer tokens: %+v", info)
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
	unlimited := config.APIKey{}
	if got := unlimited.QuotaUnit(); got != "" {
		t.Fatalf("unlimited key unit = %q, want empty", got)
	}
}

func TestUserBalancePhotonRoundingAndTokenDailyLimits(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		used float64
		want float64
	}{
		{99.01, 0.01}, // 0.99 photons round up to one cent
		{99.99, 0.01}, // a sub-cent remainder still shows a cent
		{55, 0.45},    // an exact amount is not rounded up
		{0, 1.00},
	} {
		resp := buildUserBalanceResponse(config.APIKey{Enabled: true, PhotonQuota: 100}, 0, 0, tc.used, 0, 100, now)
		if resp.Balance != tc.want || !resp.IsAvailable {
			t.Fatalf("photon remaining after %v used = %+v, want %v", tc.used, resp, tc.want)
		}
	}
	for _, tc := range []struct {
		key          config.APIKey
		total, daily int64
		want         int64
	}{
		{config.APIKey{Enabled: true, DailyTokenQuota: 100}, 1000, 40, 60},
		{config.APIKey{Enabled: true, TokenQuota: 100, DailyTokenQuota: 1000}, 80, 1, 20},
		{config.APIKey{Enabled: true, TokenQuota: 100}, 101, 0, 0},
	} {
		resp := buildUserBalanceResponse(tc.key, tc.total, tc.daily, 9999, 9999, 100, now)
		if resp.Balance != float64(tc.want) || resp.IsAvailable != (tc.want > 0) || resp.Unit != config.QuotaUnitToken {
			t.Fatalf("token balance = %+v, want %d", resp, tc.want)
		}
	}
}

func TestPhotonsToCNYConversion(t *testing.T) {
	for _, tc := range []struct {
		name     string
		photons  float64
		perCNY   float64
		want     float64
		wantText string
	}{
		{"default rate", 70, 100, 0.70, "0.70"},
		{"exact amount", 45, 100, 0.45, "0.45"},
		{"whole yuan", 100, 100, 1, "1.00"},
		{"one and a half yuan", 150, 100, 1.5, "1.50"},
		{"fractional cent rounds up", 87.5, 100, 0.88, "0.88"},
		{"sub-cent remainder shows a cent", 0.0001, 100, 0.01, "0.01"},
		{"configured rate", 70, 200, 0.35, "0.35"},
		{"exact with odd rate", 45, 3, 15, "15.00"},
		{"no overshoot with odd rate", 1, 3, 0.34, "0.34"},
		{"zero photons", 0, 100, 0, "0.00"},
		{"negative photons", -5, 100, 0, "0.00"},
		{"zero rate falls back", 70, 0, 0.70, "0.70"},
		{"negative rate falls back", 70, -5, 0.70, "0.70"},
	} {
		got := photonsToCNY(tc.photons, tc.perCNY)
		if got != tc.want {
			t.Errorf("%s: photonsToCNY(%v, %v) = %v, want %v", tc.name, tc.photons, tc.perCNY, got, tc.want)
		}
		if text := formatCNY(got); text != tc.wantText {
			t.Errorf("%s: formatCNY(%v) = %q, want %q", tc.name, got, text, tc.wantText)
		}
	}
}

func TestUserBalanceHonorsConfiguredRate(t *testing.T) {
	now := time.Now().UTC()
	key := config.APIKey{Enabled: true, PhotonQuota: 200}

	resp := buildUserBalanceResponse(key, 0, 0, 0, 0, 200, now)
	if resp.Balance != 1.00 || resp.BalanceInfos[0].TotalBalance != "1.00" || resp.BalanceInfos[0].GrantedBalance != "1.00" {
		t.Fatalf("200 photons per CNY must report 1.00: %+v", resp)
	}

	fallback := buildUserBalanceResponse(key, 0, 0, 0, 0, config.GatewayConfig{}.EffectivePhotonPerCNY(), now)
	if fallback.Balance != 2.00 || fallback.BalanceInfos[0].TotalBalance != "2.00" {
		t.Fatalf("invalid rate must fall back to %d photons per CNY: %+v", config.DefaultPhotonPerCNY, fallback)
	}
}

func TestUserBalanceCNYJSONShape(t *testing.T) {
	key := config.APIKey{ID: "key_photon", Enabled: true, PhotonQuota: 100}
	body, err := json.Marshal(buildUserBalanceResponse(key, 0, 0, 30, 999, 100, time.Now().UTC()))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"balance":0.7,"currency":"CNY"`, `"unit":"CNY"`, `"total_balance":"0.70"`, `"granted_balance":"1.00"`, `"photon_remaining":70`} {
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
	// 0.75 photons left of the key's own quota: one cent in CNY, still available.
	if got := balance(); got.APIKeyID != "key-a" || got.Balance != 0.01 || got.Quota.PhotonUsed != 2.25 || !got.IsAvailable {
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
	if got := balance(); got.Balance != 0 || got.IsAvailable || got.Quota.PhotonUsed != 3 {
		t.Fatalf("exhausted balance must remain readable: %+v", got)
	}
}
