package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"bohrium-club-auto/internal/deviceprofile"
	"bohrium-club-auto/internal/store"
)

const deviceTestUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36"

func seedDeviceTestAccount(t *testing.T, st *store.Store, uid int64, ua string) *store.Account {
	t.Helper()
	acc, _, err := st.UpsertAccountWithProfile(store.AuthState{
		Token:       weChatServerTestJWT(uid),
		UserID:      uid,
		Nickname:    "device-fixture",
		LoginMethod: "manual_token",
	}, "", deviceprofile.LegacyDefault(ua))
	if err != nil {
		t.Fatalf("seed account %d: %v", uid, err)
	}
	return acc
}

// useCatalogStub points the server at a loopback Chrome version index so no device
// test ever reaches the public one.
func useCatalogStub(t *testing.T, srv *Server) *catalogStub {
	t.Helper()
	stub := newCatalogStub(t)
	srv.chromeCatalogURL = stub.server.URL
	return stub
}

func decodeDeviceAccount(t *testing.T, body []byte) deviceprofile.Profile {
	t.Helper()
	var resp struct {
		OK      bool          `json:"ok"`
		Account store.Account `json:"account"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode response: %v (%s)", err, body)
	}
	if !resp.OK {
		t.Fatalf("response not ok: %s", body)
	}
	return resp.Account.DeviceProfile
}

func TestAccountDeviceProfileUpdateEndpoint(t *testing.T) {
	srv, st, pw := setupTestServer(t)
	useCatalogStub(t, srv)
	acc := seedDeviceTestAccount(t, st, 9101, deviceTestUA)
	// Capture the routing state before the edit so the assertion below can prove
	// the device save left it untouched, rather than testing account defaults.
	flagsBefore, ok, err := st.GetAccount(acc.ID)
	if err != nil || !ok || flagsBefore == nil {
		t.Fatalf("read pre-save account: ok=%v err=%v", ok, err)
	}
	// Warm the cached client so invalidation is observable end to end.
	if got := srv.mgr.ForAccount(acc.ID).DeviceProfile().UserAgent; got != deviceTestUA {
		t.Fatalf("pre-edit cached User-Agent = %q", got)
	}

	macUA := "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36"
	body := map[string]any{
		"presetId":     "macos-chrome-136",
		"screenWidth":  2560,
		"screenHeight": 1440,
		"memoryGB":     8,
		"userAgent":    macUA,
	}
	rec := weChatAdminRequest(srv, pw, http.MethodPut, "/api/accounts/"+acc.ID+"/device-profile", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("update: %d %s", rec.Code, rec.Body)
	}
	saved := decodeDeviceAccount(t, rec.Body.Bytes())
	if saved.ScreenWidth != 2560 || saved.ScreenHeight != 1440 || saved.UserAgent != macUA {
		t.Fatalf("response profile = %+v", saved)
	}

	persisted, ok, err := st.DeviceProfileForAccount(acc.ID)
	if err != nil || !ok {
		t.Fatalf("read back: ok=%v err=%v", ok, err)
	}
	if !persisted.Same(saved) {
		t.Fatalf("persisted = %+v, want %+v", persisted, saved)
	}

	// The cached client must have been dropped, so the next lookup presents the
	// edited User-Agent instead of the one it was built with.
	edited := srv.mgr.ForAccount(acc.ID)
	if got := edited.DeviceProfile().UserAgent; got != macUA {
		t.Fatalf("post-edit User-Agent = %q, want %q", got, macUA)
	}
	// The Client Hints platform follows the profile, so a macOS UA cannot keep
	// announcing Windows.
	if got := edited.DeviceProfile().SecCHUAPlatform(); got != `"macOS"` {
		t.Fatalf("Sec-CH-UA-Platform = %q, want \"macOS\"", got)
	}

	// A device save must not disturb routing or check-in state.
	fresh, ok, err := st.GetAccount(acc.ID)
	if err != nil || !ok || fresh == nil {
		t.Fatalf("reload account: ok=%v err=%v", ok, err)
	}
	if fresh.PoolEnabled != flagsBefore.PoolEnabled ||
		fresh.CheckinEnabled != flagsBefore.CheckinEnabled ||
		fresh.PoolOrder != flagsBefore.PoolOrder {
		t.Fatalf("device save changed routing flags: pool=%v/%v checkin=%v/%v order=%d/%d",
			flagsBefore.PoolEnabled, fresh.PoolEnabled,
			flagsBefore.CheckinEnabled, fresh.CheckinEnabled,
			flagsBefore.PoolOrder, fresh.PoolOrder)
	}
	if fresh.StoreID != flagsBefore.StoreID {
		t.Fatalf("device save rotated storeId: %q -> %q", flagsBefore.StoreID, fresh.StoreID)
	}
	if fresh.Token != flagsBefore.Token {
		t.Fatal("device save changed the account token")
	}
	if stored, _, _ := st.DeviceProfileForAccount(acc.ID); stored.PresetID == "" {
		t.Fatal("preset id was dropped")
	}
}

func TestAccountDeviceProfileUpdateRejectsInvalidInput(t *testing.T) {
	srv, st, pw := setupTestServer(t)
	useCatalogStub(t, srv)
	acc := seedDeviceTestAccount(t, st, 9102, deviceTestUA)
	path := "/api/accounts/" + acc.ID + "/device-profile"

	cases := []struct {
		name string
		body any
	}{
		{"width out of range", map[string]any{"presetId": "custom", "screenWidth": 100, "screenHeight": 1080, "memoryGB": 8, "userAgent": deviceTestUA}},
		{"portrait orientation", map[string]any{"presetId": "custom", "screenWidth": 1080, "screenHeight": 1920, "memoryGB": 8, "userAgent": deviceTestUA}},
		{"unsupported memory", map[string]any{"presetId": "custom", "screenWidth": 1920, "screenHeight": 1080, "memoryGB": 16, "userAgent": deviceTestUA}},
		{"empty user agent", map[string]any{"presetId": "custom", "screenWidth": 1920, "screenHeight": 1080, "memoryGB": 8, "userAgent": "  "}},
		{"wrong chrome major", map[string]any{"presetId": "custom", "screenWidth": 1920, "screenHeight": 1080, "memoryGB": 8, "userAgent": "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"}},
		{"mobile user agent", map[string]any{"presetId": "custom", "screenWidth": 1920, "screenHeight": 1080, "memoryGB": 8, "userAgent": "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 Chrome/136.0.0.0 Safari/604.1"}},
		{"unknown field", map[string]any{"presetId": "custom", "screenWidth": 1920, "screenHeight": 1080, "memoryGB": 8, "userAgent": deviceTestUA, "storeId": "hijack"}},
		// The UA below is canonical for a supported major, but the loopback index
		// lists only 133 and 136, so 135 may not be introduced by a direct API call.
		{"valid but unlisted version", map[string]any{"presetId": "custom", "screenWidth": 1920, "screenHeight": 1080, "memoryGB": 8, "userAgent": "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/135.0.0.0 Safari/537.36"}},
		// A full build number would be a UA no real Chrome sends.
		{"full build number", map[string]any{"presetId": "custom", "screenWidth": 1920, "screenHeight": 1080, "memoryGB": 8, "userAgent": "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.7103.113 Safari/537.36"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := weChatAdminRequest(srv, pw, http.MethodPut, path, tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (%s)", rec.Code, rec.Body)
			}
		})
	}

	// Nothing above may have been written: the account keeps its original profile.
	persisted, _, err := st.DeviceProfileForAccount(acc.ID)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if persisted.UserAgent != deviceTestUA || persisted.ScreenWidth != 1920 {
		t.Fatalf("rejected input mutated the profile: %+v", persisted)
	}
}

// TestAccountDeviceProfileGeometryEditKeepsUnlistedUserAgent proves an operator can
// still adjust screen and memory while the catalog is unreachable, as long as the
// stored UA is left exactly as it is.
func TestAccountDeviceProfileGeometryEditKeepsUnlistedUserAgent(t *testing.T) {
	srv, st, pw := setupTestServer(t)
	stub := newCatalogStub(t)
	stub.set(http.StatusInternalServerError, `{}`)
	srv.chromeCatalogURL = stub.server.URL
	acc := seedDeviceTestAccount(t, st, 9105, deviceTestUA)

	body := map[string]any{
		"presetId":     "win-chrome-136",
		"screenWidth":  2560,
		"screenHeight": 1440,
		"memoryGB":     4,
		"userAgent":    deviceTestUA,
	}
	rec := weChatAdminRequest(srv, pw, http.MethodPut, "/api/accounts/"+acc.ID+"/device-profile", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("geometry edit with unreachable catalog = %d (%s)", rec.Code, rec.Body)
	}
	saved := decodeDeviceAccount(t, rec.Body.Bytes())
	if saved.UserAgent != deviceTestUA || saved.ScreenWidth != 2560 || saved.MemoryGB != 4 {
		t.Fatalf("saved profile = %+v", saved)
	}
}

func TestAccountDeviceProfileMissingAccount(t *testing.T) {
	srv, _, pw := setupTestServer(t)
	useCatalogStub(t, srv)
	body := map[string]any{"presetId": "custom", "screenWidth": 1920, "screenHeight": 1080, "memoryGB": 8, "userAgent": deviceTestUA}
	if rec := weChatAdminRequest(srv, pw, http.MethodPut, "/api/accounts/acc_missing/device-profile", body); rec.Code != http.StatusNotFound {
		t.Fatalf("PUT missing account = %d, want 404 (%s)", rec.Code, rec.Body)
	}
	if rec := weChatAdminRequest(srv, pw, http.MethodPost, "/api/accounts/acc_missing/device-profile/randomize", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("randomize missing account = %d, want 404 (%s)", rec.Code, rec.Body)
	}
}

// TestAccountDeviceProfileRandomizeIsPreviewOnly is the core semantic check: the
// dice button returns a candidate without touching the account, the cached client,
// or updated_at, and only a subsequent save applies it.
func TestAccountDeviceProfileRandomizeIsPreviewOnly(t *testing.T) {
	srv, st, pw := setupTestServer(t)
	useCatalogStub(t, srv)
	acc := seedDeviceTestAccount(t, st, 9103, deviceTestUA)
	// deviceprofile.Random only ever draws memory 8, so seeding memory 4 makes the
	// "candidate differs" assertion deterministic.
	if _, err := st.UpdateAccountDeviceProfile(acc.ID, deviceprofile.Profile{
		PresetID: "legacy", ScreenWidth: 1512, ScreenHeight: 982,
		MemoryGB: 4, UserAgent: deviceTestUA,
	}); err != nil {
		t.Fatalf("seed profile: %v", err)
	}
	// Non-default money and an existing session binding give the isolation
	// assertions below something that a stray write would actually move.
	if err := st.UpdateAccountBalance(acc.ID, 321, 45, 6.75); err != nil {
		t.Fatalf("seed balance: %v", err)
	}
	const deviceTestSessionHash = "device-profile-session"
	if err := st.UpsertSessionBinding(store.SessionBinding{
		SessionHash: deviceTestSessionHash,
		AccountID:   acc.ID,
	}); err != nil {
		t.Fatalf("seed session binding: %v", err)
	}
	// Warm the cached client before taking the baseline: building it is the only
	// step here that could touch the account row, and the assertions below must
	// compare against the state the preview actually starts from.
	beforeClient := srv.mgr.ForAccount(acc.ID)
	beforeUA := beforeClient.DeviceProfile().UserAgent
	beforeProfile, _, err := st.DeviceProfileForAccount(acc.ID)
	if err != nil {
		t.Fatalf("read before: %v", err)
	}
	beforeAccount, ok, err := st.GetAccount(acc.ID)
	if err != nil || !ok || beforeAccount == nil {
		t.Fatalf("read account before: ok=%v err=%v", ok, err)
	}
	if beforeAccount.PhotonBalance == 0 || beforeAccount.OrgBalance == 0 {
		t.Fatalf("seeded balances did not persist: %+v", beforeAccount)
	}
	beforeBinding, found, err := st.GetSessionBinding(deviceTestSessionHash, time.Now())
	if err != nil || !found || beforeBinding == nil {
		t.Fatalf("read binding before: found=%v err=%v", found, err)
	}

	rec := weChatAdminRequest(srv, pw, http.MethodPost, "/api/accounts/"+acc.ID+"/device-profile/randomize", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("randomize: %d %s", rec.Code, rec.Body)
	}
	var resp struct {
		OK           bool                  `json:"ok"`
		Profile      deviceprofile.Profile `json:"profile"`
		Persisted    bool                  `json:"persisted"`
		RequiresSave bool                  `json:"requiresSave"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode randomize response: %v (%s)", err, rec.Body)
	}
	if !resp.OK || resp.Persisted || !resp.RequiresSave {
		t.Fatalf("randomize envelope = %+v, want an unsaved candidate", resp)
	}
	if err := resp.Profile.Validate(); err != nil {
		t.Fatalf("candidate profile is invalid: %v (%+v)", err, resp.Profile)
	}
	if resp.Profile.MemoryGB == beforeProfile.MemoryGB {
		t.Fatalf("candidate memory %g equals the seeded 4 GB draw", resp.Profile.MemoryGB)
	}

	// Nothing may have been persisted or applied.
	afterProfile, _, err := st.DeviceProfileForAccount(acc.ID)
	if err != nil {
		t.Fatalf("read after: %v", err)
	}
	if !afterProfile.Same(beforeProfile) {
		t.Fatalf("randomize mutated the stored profile: %+v -> %+v", beforeProfile, afterProfile)
	}
	afterAccount, ok, err := st.GetAccount(acc.ID)
	if err != nil || !ok || afterAccount == nil {
		t.Fatalf("read account after: ok=%v err=%v", ok, err)
	}
	if !afterAccount.UpdatedAt.Equal(beforeAccount.UpdatedAt) {
		t.Fatalf("randomize changed updated_at: %v -> %v", beforeAccount.UpdatedAt, afterAccount.UpdatedAt)
	}
	afterClient := srv.mgr.ForAccount(acc.ID)
	if afterClient != beforeClient {
		t.Fatal("randomize rebuilt the cached client")
	}
	if got := afterClient.DeviceProfile().UserAgent; got != beforeUA {
		t.Fatalf("randomize changed the cached User-Agent: %q -> %q", beforeUA, got)
	}
	if got := afterClient.DeviceProfile().SecCHUAPlatform(); got != beforeClient.DeviceProfile().SecCHUAPlatform() {
		t.Fatalf("randomize changed the client platform hint: %q", got)
	}
	assertDeviceTestMoneyAndBinding(t, st, beforeAccount, beforeBinding)

	// Saving the candidate is what applies it. updated_at has one-second
	// resolution, so wait for a later second rather than depending on where in
	// the current second the test happens to run.
	now := time.Now()
	time.Sleep(time.Until(now.Truncate(time.Second).Add(1100 * time.Millisecond)))
	saveBody := map[string]any{
		"presetId":     resp.Profile.PresetID,
		"screenWidth":  resp.Profile.ScreenWidth,
		"screenHeight": resp.Profile.ScreenHeight,
		"memoryGB":     resp.Profile.MemoryGB,
		"userAgent":    resp.Profile.UserAgent,
	}
	saveRec := weChatAdminRequest(srv, pw, http.MethodPut, "/api/accounts/"+acc.ID+"/device-profile", saveBody)
	if saveRec.Code != http.StatusOK {
		t.Fatalf("save candidate: %d %s", saveRec.Code, saveRec.Body)
	}
	saved := decodeDeviceAccount(t, saveRec.Body.Bytes())
	if !saved.Same(resp.Profile) {
		t.Fatalf("saved profile = %+v, want %+v", saved, resp.Profile)
	}
	if got := srv.mgr.ForAccount(acc.ID); got == beforeClient {
		t.Fatal("save did not rebuild the cached client")
	} else if got.DeviceProfile().UserAgent != resp.Profile.UserAgent {
		t.Fatalf("saved client UA = %q, want %q", got.DeviceProfile().UserAgent, resp.Profile.UserAgent)
	}

	// The save is scoped to the device identity: timestamps move, money and
	// routing bindings do not.
	savedAccount, ok, err := st.GetAccount(acc.ID)
	if err != nil || !ok || savedAccount == nil {
		t.Fatalf("read account after save: ok=%v err=%v", ok, err)
	}
	if !savedAccount.UpdatedAt.After(beforeAccount.UpdatedAt) {
		t.Fatalf("save did not advance updated_at: %v -> %v", beforeAccount.UpdatedAt, savedAccount.UpdatedAt)
	}
	assertDeviceTestMoneyAndBinding(t, st, beforeAccount, beforeBinding)
}

// assertDeviceTestMoneyAndBinding proves a device edit did not touch balances or an
// existing session routing binding.
func assertDeviceTestMoneyAndBinding(
	t *testing.T,
	st *store.Store,
	want *store.Account,
	wantBinding *store.SessionBinding,
) {
	t.Helper()
	account, ok, err := st.GetAccount(want.ID)
	if err != nil || !ok || account == nil {
		t.Fatalf("read account: ok=%v err=%v", ok, err)
	}
	if account.PhotonBalance != want.PhotonBalance ||
		account.OrgBalance != want.OrgBalance ||
		account.WalletBalanceCNY != want.WalletBalanceCNY {
		t.Fatalf("balances changed: %g/%g/%g -> %g/%g/%g",
			want.PhotonBalance, want.OrgBalance, want.WalletBalanceCNY,
			account.PhotonBalance, account.OrgBalance, account.WalletBalanceCNY)
	}
	binding, found, err := st.GetSessionBinding(wantBinding.SessionHash, time.Now())
	if err != nil || !found || binding == nil {
		t.Fatalf("session binding disappeared: found=%v err=%v", found, err)
	}
	if binding.AccountID != wantBinding.AccountID ||
		binding.SciXSessionID != wantBinding.SciXSessionID ||
		!binding.ExpiresAt.Equal(wantBinding.ExpiresAt) {
		t.Fatalf("session binding changed: %+v -> %+v", wantBinding, binding)
	}
}

func TestAccountDeviceProfileRequiresAdmin(t *testing.T) {
	srv, st, _ := setupTestServer(t)
	useCatalogStub(t, srv)
	acc := seedDeviceTestAccount(t, st, 9104, deviceTestUA)
	body := map[string]any{"presetId": "custom", "screenWidth": 1920, "screenHeight": 1080, "memoryGB": 8, "userAgent": deviceTestUA}
	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPut, "/api/accounts/" + acc.ID + "/device-profile", body},
		{http.MethodPost, "/api/accounts/" + acc.ID + "/device-profile/randomize", nil},
		{http.MethodGet, "/api/device-profile/chrome-versions", nil},
	} {
		rec := weChatAdminRequest(srv, "", tc.method, tc.path, tc.body)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s without admin = %d, want 401", tc.method, tc.path, rec.Code)
		}
		if strings.Contains(rec.Body.String(), deviceTestUA) {
			t.Fatal("unauthenticated response leaked the device profile")
		}
	}
}
