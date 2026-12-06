package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/store"
)

func TestGatewayKeyPolicyAdminLifecycle(t *testing.T) {
	srv, st, password := setupTestServer(t)
	doAdmin := func(method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var reader *bytes.Reader
		if body == nil {
			reader = bytes.NewReader(nil)
		} else {
			raw, _ := json.Marshal(body)
			reader = bytes.NewReader(raw)
		}
		req := httptest.NewRequest(method, path, reader)
		req.Header.Set("X-Admin-Password", password)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	unauth := httptest.NewRecorder()
	srv.Handler().ServeHTTP(unauth, httptest.NewRequest(http.MethodGet, "/api/gateway/keys", nil))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected key list to require admin, got %d", unauth.Code)
	}

	expiresAt := time.Now().UTC().Add(30 * 24 * time.Hour).Format(time.RFC3339)
	createdRec := doAdmin(http.MethodPost, "/api/gateway/keys", map[string]any{
		"name": "Codex isolated", "enabled": true, "defaultModel": "scix/dsflash-high",
		"restrictModels": true, "allowedModels": []string{"scix/dsflash-high", "DSFLASH-HIGH", "vision"},
		"rateLimit": 60, "concurrencyLimit": 3, "expiresAt": expiresAt,
		"tokenQuota": 10000, "dailyTokenQuota": 500,
	})
	if createdRec.Code != http.StatusOK {
		t.Fatalf("create key: status=%d body=%s", createdRec.Code, createdRec.Body.String())
	}
	var created struct {
		OK  bool              `json:"ok"`
		Key gatewayAPIKeyView `json:"key"`
	}
	if err := json.Unmarshal(createdRec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	key := created.Key
	if key.ID == "" || !strings.HasPrefix(key.Key, "sk-brm-") || key.Status != "active" || key.UpdatedAt == "" {
		t.Fatalf("unexpected created key: %+v", key)
	}
	if key.DefaultModel != "dsflash-high" || len(key.AllowedModels) != 2 || key.AllowedModels[0] != "dsflash-high" || key.AllowedModels[1] != "vision" {
		t.Fatalf("expected normalized deduplicated model policy, got %+v", key.APIKey)
	}
	if key.RateLimit != 60 || key.ConcurrencyLimit != 3 || key.TokenQuota != 10000 || key.DailyTokenQuota != 500 || key.ExpiresAt == "" {
		t.Fatalf("policy fields not persisted: %+v", key.APIKey)
	}

	now := time.Now().UTC()
	for _, rec := range []store.GatewayUsageRecord{
		{ID: "admin_key_today", CreatedAt: now, APIKeyID: key.ID, TotalTokens: 400, Status: 200},
		{ID: "admin_key_old", CreatedAt: now.AddDate(0, 0, -2), APIKeyID: key.ID, TotalTokens: 100, Status: 200},
	} {
		if err := st.RecordGatewayUsage(rec); err != nil {
			t.Fatal(err)
		}
	}
	listRec := doAdmin(http.MethodGet, "/api/gateway/keys", nil)
	var list struct {
		APIKeys []gatewayAPIKeyView `json:"apiKeys"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	var current *gatewayAPIKeyView
	for i := range list.APIKeys {
		if list.APIKeys[i].ID == key.ID {
			current = &list.APIKeys[i]
			break
		}
	}
	if current == nil || current.RequestCount != 2 || current.TotalTokens != 500 || current.TodayTokens != 400 || current.LastUsedAt == nil {
		t.Fatalf("unexpected key usage view: %+v", current)
	}
	if current.RemainingQuota == nil || *current.RemainingQuota != 9500 || current.RemainingDailyQuota == nil || *current.RemainingDailyQuota != 100 {
		t.Fatalf("unexpected remaining quota: %+v", current)
	}

	patchRec := doAdmin(http.MethodPatch, "/api/gateway/keys/"+key.ID, map[string]any{
		"enabled": false, "expiresAt": "", "rateLimit": 0, "tokenQuota": 0,
	})
	if patchRec.Code != http.StatusOK || !strings.Contains(patchRec.Body.String(), `"status":"disabled"`) || !strings.Contains(patchRec.Body.String(), `"rateLimit":0`) {
		t.Fatalf("patch key: status=%d body=%s", patchRec.Code, patchRec.Body.String())
	}
	persisted := srv.cfg.Get().Gateway.APIKeys
	var stored config.APIKey
	for _, item := range persisted {
		if item.ID == key.ID {
			stored = item
		}
	}
	if stored.ExpiresAt != "" || stored.TokenQuota != 0 || stored.Enabled {
		t.Fatalf("explicit zero/empty patch did not clear fields: %+v", stored)
	}

	rotateRec := doAdmin(http.MethodPost, "/api/gateway/keys/"+key.ID+"/regenerate", nil)
	var rotated struct {
		Key gatewayAPIKeyView `json:"key"`
	}
	if err := json.Unmarshal(rotateRec.Body.Bytes(), &rotated); err != nil {
		t.Fatal(err)
	}
	if rotateRec.Code != http.StatusOK || rotated.Key.ID != key.ID || rotated.Key.Key == key.Key || rotated.Key.TokenQuota != 0 {
		t.Fatalf("unexpected rotation result: status=%d key=%+v", rotateRec.Code, rotated.Key)
	}

	badRec := doAdmin(http.MethodPatch, "/api/gateway/keys/"+key.ID, map[string]any{"dailyTokenQuota": -1})
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected negative quota rejection, got %d", badRec.Code)
	}
	emptyModelsRec := doAdmin(http.MethodPatch, "/api/gateway/keys/"+key.ID, map[string]any{"restrictModels": true, "allowedModels": []string{}})
	if emptyModelsRec.Code != http.StatusBadRequest {
		t.Fatalf("expected empty active model whitelist rejection, got %d", emptyModelsRec.Code)
	}
	missingRec := doAdmin(http.MethodPatch, "/api/gateway/keys/key_missing", map[string]any{"name": "missing"})
	if missingRec.Code != http.StatusNotFound {
		t.Fatalf("expected missing key 404, got %d", missingRec.Code)
	}
	deleteRec := doAdmin(http.MethodDelete, "/api/gateway/keys/"+key.ID, nil)
	if deleteRec.Code != http.StatusOK || !strings.Contains(deleteRec.Body.String(), `"deleted":true`) {
		t.Fatalf("delete key: status=%d body=%s", deleteRec.Code, deleteRec.Body.String())
	}
	total, _, err := st.GatewayKeyUsageForAdmission(key.ID, now, "Asia/Shanghai")
	if err != nil || total != 500 {
		t.Fatalf("deleting key must preserve audit counters, total=%d err=%v", total, err)
	}
}

func TestGatewayAPIKeyQuotaModesAreMutuallyExclusive(t *testing.T) {
	now := time.Now().UTC()

	// Switching to photon quota clears token quotas in the same mutation.
	switching := config.APIKey{ID: "k1", Name: "k1", TokenQuota: 1000, DailyTokenQuota: 500}
	photon := int64(50)
	if err := applyGatewayAPIKeyRequest(&switching, gatewayAPIKeyRequest{PhotonQuota: &photon}, now); err != nil {
		t.Fatalf("apply photon quota: %v", err)
	}
	if switching.PhotonQuota != 50 || switching.TokenQuota != 0 || switching.DailyTokenQuota != 0 {
		t.Fatalf("photon switch must clear token quotas: %+v", switching)
	}
	if switching.QuotaUnit() != config.QuotaUnitPhoton {
		t.Fatalf("unit = %q, want PHOTON", switching.QuotaUnit())
	}

	// Adding a token quota while a photon quota is active must be rejected.
	token := int64(1000)
	conflict := config.APIKey{ID: "k2", Name: "k2", PhotonQuota: 50}
	if err := applyGatewayAPIKeyRequest(&conflict, gatewayAPIKeyRequest{TokenQuota: &token}, now); err == nil {
		t.Fatal("expected mutual exclusion error when adding token quota to a photon-limited key")
	}

	// Negative photon quota is rejected.
	negative := int64(-1)
	if err := applyGatewayAPIKeyRequest(&config.APIKey{ID: "k3", Name: "k3"}, gatewayAPIKeyRequest{PhotonQuota: &negative}, now); err == nil {
		t.Fatal("expected error for negative photon quota")
	}

	// Clearing the photon quota returns the key to unlimited mode.
	zero := int64(0)
	cleared := config.APIKey{ID: "k4", Name: "k4", PhotonQuota: 50}
	if err := applyGatewayAPIKeyRequest(&cleared, gatewayAPIKeyRequest{PhotonQuota: &zero}, now); err != nil {
		t.Fatalf("clear photon quota: %v", err)
	}
	if cleared.QuotaUnit() != "" {
		t.Fatalf("cleared key unit = %q, want unlimited", cleared.QuotaUnit())
	}

	for _, request := range []gatewayAPIKeyRequest{
		{PhotonQuota: &photon, TokenQuota: &token},
		{PhotonQuota: &photon, DailyTokenQuota: &token},
	} {
		key := config.APIKey{ID: "mixed", TokenQuota: 10}
		if err := applyGatewayAPIKeyRequest(&key, request, now); err == nil || !strings.Contains(err.Error(), "互斥") {
			t.Fatalf("simultaneously submitted quota units must be rejected: %v", err)
		}
		if key.PhotonQuota != 0 || key.TokenQuota != 10 {
			t.Fatalf("rejected conflict mutated key: %+v", key)
		}
	}
	toToken := config.APIKey{PhotonQuota: 50}
	if err := applyGatewayAPIKeyRequest(&toToken, gatewayAPIKeyRequest{PhotonQuota: &zero, TokenQuota: &token}, now); err != nil {
		t.Fatalf("explicit switch to tokens: %v", err)
	}
	if toToken.QuotaUnit() != config.QuotaUnitToken || toToken.PhotonQuota != 0 || toToken.TokenQuota != token {
		t.Fatalf("wrong switched quota: %+v", toToken)
	}

	// A daily-only photon limit is still photon mode, so it must also block a
	// token limit and require the daily dimension to be cleared on a switch.
	dailyPhoton := int64(20)
	dailyOnly := config.APIKey{ID: "k5", Name: "k5"}
	if err := applyGatewayAPIKeyRequest(&dailyOnly, gatewayAPIKeyRequest{DailyPhotonQuota: &dailyPhoton}, now); err != nil {
		t.Fatalf("apply daily photon quota: %v", err)
	}
	if dailyOnly.DailyPhotonQuota != 20 || dailyOnly.QuotaUnit() != config.QuotaUnitPhoton {
		t.Fatalf("daily-only photon quota was not applied: %+v", dailyOnly)
	}
	if err := applyGatewayAPIKeyRequest(&dailyOnly, gatewayAPIKeyRequest{DailyTokenQuota: &token}, now); err == nil {
		t.Fatal("expected mutual exclusion error when adding a daily token quota to a daily photon key")
	}
	// Zeroing only the total dimension would leave a mixed key, so the switch
	// has to clear both photon dimensions explicitly. The admin handler rolls a
	// rejected mutation back through the config clone; this direct call reports
	// the mixed state only.
	if err := applyGatewayAPIKeyRequest(&dailyOnly, gatewayAPIKeyRequest{PhotonQuota: &zero, TokenQuota: &token}, now); err == nil {
		t.Fatal("expected mixed quota error when the daily photon limit is left set")
	}
	if err := applyGatewayAPIKeyRequest(&dailyOnly, gatewayAPIKeyRequest{PhotonQuota: &zero, DailyPhotonQuota: &zero, TokenQuota: &token}, now); err != nil {
		t.Fatalf("explicit daily photon switch to tokens: %v", err)
	}
	if dailyOnly.QuotaUnit() != config.QuotaUnitToken || dailyOnly.DailyPhotonQuota != 0 || dailyOnly.PhotonQuota != 0 || dailyOnly.TokenQuota != token {
		t.Fatalf("wrong switched daily-only quota: %+v", dailyOnly)
	}

	negativeDaily := int64(-1)
	if err := applyGatewayAPIKeyRequest(&config.APIKey{ID: "k6", Name: "k6"}, gatewayAPIKeyRequest{DailyPhotonQuota: &negativeDaily}, now); err == nil {
		t.Fatal("expected error for negative daily photon quota")
	}
}

func TestGatewayKeyDailyPhotonQuotaAdminLifecycle(t *testing.T) {
	srv, st, password := setupTestServer(t)
	doAdmin := func(method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var reader *bytes.Reader
		if body == nil {
			reader = bytes.NewReader(nil)
		} else {
			raw, _ := json.Marshal(body)
			reader = bytes.NewReader(raw)
		}
		req := httptest.NewRequest(method, path, reader)
		req.Header.Set("X-Admin-Password", password)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	createdRec := doAdmin(http.MethodPost, "/api/gateway/keys", map[string]any{
		"name": "daily photon", "photonQuota": 100, "dailyPhotonQuota": 10,
	})
	if createdRec.Code != http.StatusOK {
		t.Fatalf("create key: status=%d body=%s", createdRec.Code, createdRec.Body.String())
	}
	var created struct {
		Key gatewayAPIKeyView `json:"key"`
	}
	if err := json.Unmarshal(createdRec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	key := created.Key
	if key.PhotonQuota != 100 || key.DailyPhotonQuota != 10 || key.QuotaUnit != config.QuotaUnitPhoton {
		t.Fatalf("daily photon quota not persisted: %+v", key.APIKey)
	}
	if key.RemainingPhotonQuota == nil || *key.RemainingPhotonQuota != 100 || key.RemainingDailyPhoton == nil || *key.RemainingDailyPhoton != 10 {
		t.Fatalf("unexpected initial photon remaining: %+v", key)
	}

	now := time.Now().UTC()
	for _, rec := range []store.GatewayUsageRecord{
		{ID: "daily_photon_owner", CreatedAt: now, APIKeyID: key.ID, RunID: "run_daily_photon", PhotonState: store.PhotonStatePending, Status: 200},
		{ID: "daily_photon_cont", CreatedAt: now, APIKeyID: key.ID, RunID: "run_daily_photon", PhotonState: store.PhotonStatePending, Status: 200},
	} {
		if err := st.RecordGatewayUsage(rec); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.UpdateGatewayUsagePhoton("daily_photon_owner", key.ID, store.PhotonStatePriced, 4); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateGatewayUsagePhoton("daily_photon_cont", key.ID, store.PhotonStateSettled, 4); err != nil {
		t.Fatal(err)
	}

	listView := func() gatewayAPIKeyView {
		t.Helper()
		rec := doAdmin(http.MethodGet, "/api/gateway/keys", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("list keys: status=%d body=%s", rec.Code, rec.Body.String())
		}
		var list struct {
			APIKeys []gatewayAPIKeyView `json:"apiKeys"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
			t.Fatal(err)
		}
		for _, item := range list.APIKeys {
			if item.ID == key.ID {
				return item
			}
		}
		t.Fatalf("key %s missing from list", key.ID)
		return gatewayAPIKeyView{}
	}

	view := listView()
	if view.TodayPhotons != 4 || view.Status != "active" {
		t.Fatalf("unexpected partial daily usage: %+v", view)
	}
	if view.RemainingDailyPhoton == nil || *view.RemainingDailyPhoton != 6 {
		t.Fatalf("remaining daily photons = %v, want 6", view.RemainingDailyPhoton)
	}

	// A run settled twice still counts once, and a full daily budget must flip
	// the derived status without touching the lifetime dimension.
	for i := 0; i < 2; i++ {
		if err := st.UpdateGatewayUsagePhoton("daily_photon_cont", key.ID, store.PhotonStateSettled, 10); err != nil {
			t.Fatal(err)
		}
	}
	view = listView()
	if view.TodayPhotons != 10 || view.PhotonUsed != 10 || view.Status != "quota_exhausted" {
		t.Fatalf("unexpected exhausted daily usage: %+v", view)
	}
	if view.RemainingDailyPhoton == nil || *view.RemainingDailyPhoton != 0 {
		t.Fatalf("remaining daily photons = %v, want 0", view.RemainingDailyPhoton)
	}
	if view.RemainingPhotonQuota == nil || *view.RemainingPhotonQuota != 90 {
		t.Fatalf("remaining lifetime photons = %v, want 90", view.RemainingPhotonQuota)
	}

	badRec := doAdmin(http.MethodPatch, "/api/gateway/keys/"+key.ID, map[string]any{"dailyPhotonQuota": -1})
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected negative daily photon rejection, got %d body=%s", badRec.Code, badRec.Body.String())
	}

	for _, mixed := range []map[string]any{
		{"dailyPhotonQuota": 5, "tokenQuota": 1000},
		{"dailyPhotonQuota": 5, "dailyTokenQuota": 500},
	} {
		rec := doAdmin(http.MethodPatch, "/api/gateway/keys/"+key.ID, mixed)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected mixed quota rejection for %v, got %d body=%s", mixed, rec.Code, rec.Body.String())
		}
	}
	stored := srv.cfg.Get().Gateway.APIKeys
	for _, item := range stored {
		if item.ID == key.ID && (item.PhotonQuota != 100 || item.DailyPhotonQuota != 10 || item.TokenQuota != 0 || item.DailyTokenQuota != 0) {
			t.Fatalf("rejected patch mutated quotas: %+v", item)
		}
	}

	switchRec := doAdmin(http.MethodPatch, "/api/gateway/keys/"+key.ID, map[string]any{
		"photonQuota": 0, "dailyPhotonQuota": 0, "tokenQuota": 1000,
	})
	if switchRec.Code != http.StatusOK {
		t.Fatalf("switch to tokens: status=%d body=%s", switchRec.Code, switchRec.Body.String())
	}
	for _, item := range srv.cfg.Get().Gateway.APIKeys {
		if item.ID == key.ID {
			if item.PhotonQuota != 0 || item.DailyPhotonQuota != 0 || item.TokenQuota != 1000 || item.QuotaUnit() != config.QuotaUnitToken {
				t.Fatalf("token switch left a mixed quota: %+v", item)
			}
		}
	}
	if v := listView(); v.RemainingDailyPhoton != nil || v.RemainingPhotonQuota != nil {
		t.Fatalf("token key still reports photon remaining: %+v", v)
	}

	dailyOnlyRec := doAdmin(http.MethodPost, "/api/gateway/keys", map[string]any{
		"name": "daily only", "dailyPhotonQuota": 5,
	})
	if dailyOnlyRec.Code != http.StatusOK {
		t.Fatalf("create daily-only key: status=%d body=%s", dailyOnlyRec.Code, dailyOnlyRec.Body.String())
	}
	var dailyOnly struct {
		Key gatewayAPIKeyView `json:"key"`
	}
	if err := json.Unmarshal(dailyOnlyRec.Body.Bytes(), &dailyOnly); err != nil {
		t.Fatal(err)
	}
	if dailyOnly.Key.QuotaUnit != config.QuotaUnitPhoton || dailyOnly.Key.DailyPhotonQuota != 5 {
		t.Fatalf("daily-only key is not photon mode: %+v", dailyOnly.Key.APIKey)
	}
	if dailyOnly.Key.RemainingPhotonQuota != nil || dailyOnly.Key.RemainingDailyPhoton == nil || *dailyOnly.Key.RemainingDailyPhoton != 5 {
		t.Fatalf("daily-only key must report only the daily dimension: %+v", dailyOnly.Key)
	}
}
