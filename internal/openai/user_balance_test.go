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
	resp := buildUserBalanceResponse(key, 0, 0, 30, 999, time.Now().UTC())

	if resp.Unit != config.QuotaUnitPhoton || resp.Currency != config.QuotaUnitPhoton {
		t.Fatalf("unit/currency = %q/%q, want PHOTON", resp.Unit, resp.Currency)
	}
	if resp.Unlimited {
		t.Fatal("photon quota key must not be unlimited")
	}
	if resp.Balance != 70 {
		t.Fatalf("balance = %d, want 70", resp.Balance)
	}
	if resp.Quota.PhotonLimit != 100 || resp.Quota.PhotonUsed != 30 || resp.Quota.PhotonRemaining != 70 {
		t.Fatalf("unexpected photon quota view: %+v", resp.Quota)
	}
	if len(resp.BalanceInfos) != 1 || resp.BalanceInfos[0].Currency != config.QuotaUnitPhoton || resp.BalanceInfos[0].TotalBalance != "70" {
		t.Fatalf("unexpected balance_infos: %+v", resp.BalanceInfos)
	}
	if !resp.IsAvailable {
		t.Fatal("key with remaining photon quota must be available")
	}
}

func TestUserBalancePhotonQuotaExhausted(t *testing.T) {
	key := config.APIKey{ID: "key_photon", Enabled: true, PhotonQuota: 10}
	resp := buildUserBalanceResponse(key, 0, 0, 10, 500, time.Now().UTC())
	if resp.Balance != 0 || resp.IsAvailable {
		t.Fatalf("exhausted photon quota must report 0/unavailable: balance=%d available=%v", resp.Balance, resp.IsAvailable)
	}
}

func TestUserBalanceUnlimitedReportsPoolTotal(t *testing.T) {
	key := config.APIKey{ID: "key_unlimited", Name: "unlimited", Enabled: true}
	resp := buildUserBalanceResponse(key, 0, 0, 0, 2468.75, time.Now().UTC())

	if !resp.Unlimited {
		t.Fatal("key without limits must be unlimited")
	}
	if resp.Unit != config.QuotaUnitPhoton || resp.Currency != config.QuotaUnitPhoton {
		t.Fatalf("unit/currency = %q/%q, want PHOTON", resp.Unit, resp.Currency)
	}
	if resp.Balance != 2468 || resp.PoolTotal != 2468 {
		t.Fatalf("balance/pool = %d/%d, want 2468", resp.Balance, resp.PoolTotal)
	}
	if len(resp.BalanceInfos) != 1 || resp.BalanceInfos[0].TotalBalance != "2468" {
		t.Fatalf("unexpected balance_infos: %+v", resp.BalanceInfos)
	}
}

func TestUserBalanceTokenModeUnchanged(t *testing.T) {
	key := config.APIKey{ID: "key_token", Enabled: true, TokenQuota: 10000, DailyTokenQuota: 1000}
	resp := buildUserBalanceResponse(key, 2500, 300, 42, 1000, time.Now().UTC())

	if resp.Unit != config.QuotaUnitToken || resp.Currency != config.QuotaUnitToken {
		t.Fatalf("unit/currency = %q/%q, want TOKEN", resp.Unit, resp.Currency)
	}
	if resp.Balance != 700 {
		t.Fatalf("balance = %d, want 700 (min of total and daily remaining)", resp.Balance)
	}
	if resp.Quota.Limit != 10000 || resp.Quota.Used != 2500 || resp.Quota.DailyLimit != 1000 || resp.Quota.DailyUsed != 300 {
		t.Fatalf("unexpected token quota view: %+v", resp.Quota)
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
	for _, used := range []float64{99.01, 99.99} {
		resp := buildUserBalanceResponse(config.APIKey{Enabled: true, PhotonQuota: 100}, 0, 0, used, 0, now)
		if resp.Balance != 1 || !resp.IsAvailable {
			t.Fatalf("fractional remainder must round up: %+v", resp)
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
		resp := buildUserBalanceResponse(tc.key, tc.total, tc.daily, 9999, 9999, now)
		if resp.Balance != tc.want || resp.IsAvailable != (tc.want > 0) || resp.Unit != config.QuotaUnitToken {
			t.Fatalf("token balance = %+v, want %d", resp, tc.want)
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
	if got := balance(); got.APIKeyID != "key-a" || got.Balance != 1 || got.Quota.PhotonUsed != 2.25 || !got.IsAvailable {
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
