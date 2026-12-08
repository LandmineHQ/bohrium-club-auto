package store

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"bohrium-club-auto/internal/deviceprofile"
)

const testLegacyUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36"

func newTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func seedAccount(t *testing.T, st *Store, uid int64) *Account {
	t.Helper()
	acc, created, err := st.UpsertAccountFromAuth(AuthState{
		Token:  "token-for-device-profile-test",
		UserID: uid,
	}, "")
	if err != nil {
		t.Fatalf("seed account %d: %v", uid, err)
	}
	if !created {
		t.Fatalf("seed account %d was not created", uid)
	}
	return acc
}

// TestNewAccountReceivesRandomProfile proves account creation assigns a valid
// profile and persists it, which is what makes the fingerprint stable later.
func TestNewAccountReceivesRandomProfile(t *testing.T) {
	st := newTestStore(t)
	acc := seedAccount(t, st, 1001)
	if err := acc.DeviceProfile.Validate(); err != nil {
		t.Fatalf("new account profile is invalid: %v (%+v)", err, acc.DeviceProfile)
	}
	stored, ok, err := st.DeviceProfileForAccount(acc.ID)
	if err != nil {
		t.Fatalf("read profile: %v", err)
	}
	if !ok {
		t.Fatal("profile not found for an existing account")
	}
	if !stored.Same(acc.DeviceProfile) {
		t.Fatalf("stored profile %+v differs from the account's %+v", stored, acc.DeviceProfile)
	}
}

// TestReauthenticationKeepsProfile is the core stability guarantee: a token
// refresh or a second login must not silently re-roll the device.
func TestReauthenticationKeepsProfile(t *testing.T) {
	st := newTestStore(t)
	acc := seedAccount(t, st, 1002)
	before := acc.DeviceProfile

	// Re-authenticate the same UID through a fresh login scope, which draws its own
	// candidate. The existing profile must win.
	scope := st.ForLogin("renamed")
	if err := scope.SetAuth(AuthState{Token: "refreshed-token", UserID: 1002, Nickname: "someone"}); err != nil {
		t.Fatalf("re-auth: %v", err)
	}
	reloaded, ok, err := st.GetAccount(acc.ID)
	if err != nil || !ok {
		t.Fatalf("reload account: ok=%v err=%v", ok, err)
	}
	if !reloaded.DeviceProfile.Same(before) {
		t.Fatalf("re-authentication changed the profile: %+v -> %+v", before, reloaded.DeviceProfile)
	}
	if reloaded.Token != "refreshed-token" {
		t.Fatal("re-authentication did not update the token")
	}
}

// TestLoginScopeCandidateIsUsedForNewAccounts proves the scope's candidate is
// what a new account receives, so a QR flow can pin one device across polls.
func TestLoginScopeCandidateIsUsedForNewAccounts(t *testing.T) {
	st := newTestStore(t)
	candidate := deviceprofile.Profile{
		PresetID:     "win-chrome-136",
		ScreenWidth:  2560,
		ScreenHeight: 1440,
		MemoryGB:     8,
		UserAgent:    testLegacyUA,
	}
	scope := st.ForLoginWithProfile("pinned", candidate)
	if err := scope.SetAuth(AuthState{Token: "pinned-token", UserID: 1003}); err != nil {
		t.Fatalf("login: %v", err)
	}
	acc, created := scope.Result()
	if acc == nil || !created {
		t.Fatalf("scope did not report a new account: %+v created=%v", acc, created)
	}
	if acc.DeviceProfile.ScreenWidth != 2560 || acc.DeviceProfile.ScreenHeight != 1440 {
		t.Fatalf("new account profile = %+v, want the scope candidate", acc.DeviceProfile)
	}
}

// TestUpdateProfilePersistsAndIsolatesAccounts proves a save affects exactly one
// account.
func TestUpdateProfilePersistsAndIsolatesAccounts(t *testing.T) {
	st := newTestStore(t)
	a := seedAccount(t, st, 1004)
	b := seedAccount(t, st, 1005)
	bBefore := b.DeviceProfile

	edited := deviceprofile.Profile{
		PresetID:     "win-chrome-136+custom",
		ScreenWidth:  1680,
		ScreenHeight: 1050,
		MemoryGB:     4,
		UserAgent:    testLegacyUA,
	}
	updated, err := st.UpdateAccountDeviceProfile(a.ID, edited)
	if err != nil {
		t.Fatalf("update profile: %v", err)
	}
	if updated.DeviceProfile.ScreenWidth != 1680 || updated.DeviceProfile.MemoryGB != 4 {
		t.Fatalf("update did not apply: %+v", updated.DeviceProfile)
	}

	// The change survives a re-read.
	reread, ok, err := st.GetAccount(a.ID)
	if err != nil || !ok {
		t.Fatalf("reload: ok=%v err=%v", ok, err)
	}
	if reread.DeviceProfile.ScreenWidth != 1680 {
		t.Fatalf("stored width = %d, want 1680", reread.DeviceProfile.ScreenWidth)
	}

	// The other account is untouched.
	other, ok, err := st.GetAccount(b.ID)
	if err != nil || !ok {
		t.Fatalf("reload other: ok=%v err=%v", ok, err)
	}
	if !other.DeviceProfile.Same(bBefore) {
		t.Fatalf("editing account A changed account B: %+v -> %+v", bBefore, other.DeviceProfile)
	}
}

// TestUpdateProfileRejectsInvalidInput proves the store refuses values the API
// would refuse, so a caller cannot bypass validation by going through a lower
// layer.
func TestUpdateProfileRejectsInvalidInput(t *testing.T) {
	st := newTestStore(t)
	acc := seedAccount(t, st, 1006)
	before := acc.DeviceProfile

	bad := deviceprofile.Profile{
		PresetID:     "manual",
		ScreenWidth:  1080,
		ScreenHeight: 1920,
		MemoryGB:     8,
		UserAgent:    testLegacyUA,
	}
	if _, err := st.UpdateAccountDeviceProfile(acc.ID, bad); err == nil {
		t.Fatal("portrait screen was accepted")
	}
	reread, _, _ := st.GetAccount(acc.ID)
	if !reread.DeviceProfile.Same(before) {
		t.Fatal("a rejected update still modified the stored profile")
	}
}

// TestUpdateProfileUnknownAccountReportsMissing proves a missing account is not
// silently treated as success.
func TestUpdateProfileUnknownAccountReportsMissing(t *testing.T) {
	st := newTestStore(t)
	if _, err := st.UpdateAccountDeviceProfile("acc_does_not_exist", deviceprofile.Default()); err == nil {
		t.Fatal("updating a missing account succeeded")
	}
	if _, ok, err := st.DeviceProfileForAccount("acc_does_not_exist"); err != nil || ok {
		t.Fatalf("missing account lookup: ok=%v err=%v", ok, err)
	}
}

// TestDrawnProfilePersistsOnlyWhenSaved proves the random draw is a candidate: the
// store changes only when an explicit update hands it over, which is the same path
// the admin PUT uses.
func TestDrawnProfilePersistsOnlyWhenSaved(t *testing.T) {
	st := newTestStore(t)
	acc := seedAccount(t, st, 1007)
	// Force a known starting profile so the comparison is meaningful even if the
	// random draw happens to match the original.
	if _, err := st.UpdateAccountDeviceProfile(acc.ID, deviceprofile.Profile{
		PresetID:     "win-chrome-136",
		ScreenWidth:  1366,
		ScreenHeight: 768,
		MemoryGB:     4,
		UserAgent:    testLegacyUA,
	}); err != nil {
		t.Fatalf("seed profile: %v", err)
	}
	seeded, _, err := st.DeviceProfileForAccount(acc.ID)
	if err != nil {
		t.Fatalf("read seeded profile: %v", err)
	}
	candidate, err := deviceprofile.Random()
	if err != nil {
		t.Fatalf("draw: %v", err)
	}
	if err := candidate.Validate(); err != nil {
		t.Fatalf("drawn profile is invalid: %v", err)
	}
	// Drawing alone must not touch the account.
	if stored, _, err := st.DeviceProfileForAccount(acc.ID); err != nil || !stored.Same(seeded) {
		t.Fatalf("drawing changed the stored profile: %+v (err=%v)", stored, err)
	}
	saved, err := st.UpdateAccountDeviceProfile(acc.ID, candidate)
	if err != nil {
		t.Fatalf("save candidate: %v", err)
	}
	if !saved.DeviceProfile.Same(candidate) {
		t.Fatalf("saved profile = %+v, want %+v", saved.DeviceProfile, candidate)
	}
	// A 4 GB / 1366x768 profile cannot come back from the preset table, which is
	// the only source Random draws from, so the change is guaranteed observable.
	if saved.DeviceProfile.ScreenWidth == 1366 && saved.DeviceProfile.MemoryGB == 4 {
		t.Fatalf("save returned the seeded profile unchanged: %+v", saved.DeviceProfile)
	}
}

// TestLegacyDatabaseBackfillsExistingAccounts proves an upgrade does not change a
// live account's fingerprint: rows predating the column receive the values they
// were already sending.
func TestLegacyDatabaseBackfillsExistingAccounts(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "legacy")
	st, err := OpenWithOptions(dir, testLegacyUA)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	acc := seedAccount(t, st, 1008)
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	st2, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	// Simulate the pre-upgrade shape: the row has no profile yet.
	if _, err := st2.db.Exec(`UPDATE accounts SET device_profile_json = '' WHERE id = ?`, acc.ID); err != nil {
		t.Fatalf("clear column: %v", err)
	}
	if err := st2.Close(); err != nil {
		t.Fatalf("close again: %v", err)
	}

	st3, err := OpenWithOptions(dir, testLegacyUA)
	if err != nil {
		t.Fatalf("reopen with legacy UA: %v", err)
	}
	defer st3.Close()
	reloaded, ok, err := st3.GetAccount(acc.ID)
	if err != nil || !ok {
		t.Fatalf("reload: ok=%v err=%v", ok, err)
	}
	if reloaded.DeviceProfile.UserAgent != testLegacyUA {
		t.Fatalf("backfilled User-Agent = %q, want %q", reloaded.DeviceProfile.UserAgent, testLegacyUA)
	}
	if reloaded.DeviceProfile.ScreenWidth != 1920 || reloaded.DeviceProfile.ScreenHeight != 1080 || reloaded.DeviceProfile.MemoryGB != 8 {
		t.Fatalf("backfilled geometry = %dx%d/%g, want 1920x1080/8",
			reloaded.DeviceProfile.ScreenWidth, reloaded.DeviceProfile.ScreenHeight, reloaded.DeviceProfile.MemoryGB)
	}
}

// TestProfileSurvivesReopen proves the persisted value is read back unchanged, so
// a restart does not re-roll it.
func TestProfileSurvivesReopen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "stable")
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	acc := seedAccount(t, st, 1009)
	chosen := deviceprofile.Profile{
		PresetID:     "win-chrome-136+custom",
		ScreenWidth:  1440,
		ScreenHeight: 900,
		MemoryGB:     4,
		UserAgent:    testLegacyUA,
	}
	if _, err := st.UpdateAccountDeviceProfile(acc.ID, chosen); err != nil {
		t.Fatalf("update: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	st2, err := OpenWithOptions(dir, testLegacyUA)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st2.Close()
	reloaded, ok, err := st2.GetAccount(acc.ID)
	if err != nil || !ok {
		t.Fatalf("reload: ok=%v err=%v", ok, err)
	}
	if !reloaded.DeviceProfile.Same(chosen) {
		t.Fatalf("profile after reopen = %+v, want %+v", reloaded.DeviceProfile, chosen)
	}
}

// TestCorruptProfileColumnIsReported proves a damaged column surfaces as an error
// instead of being replaced by a fresh random profile.
func TestCorruptProfileColumnIsReported(t *testing.T) {
	st := newTestStore(t)
	acc := seedAccount(t, st, 1010)
	if _, err := st.db.Exec(`UPDATE accounts SET device_profile_json = '{not json' WHERE id = ?`, acc.ID); err != nil {
		t.Fatalf("corrupt column: %v", err)
	}
	if _, _, err := st.DeviceProfileForAccount(acc.ID); err == nil {
		t.Fatal("corrupt device profile JSON was not reported")
	}
	if _, ok, err := st.GetAccount(acc.ID); err == nil || ok {
		t.Fatalf("GetAccount hid the corruption: ok=%v err=%v", ok, err)
	}
}

// TestProfileColumnIsMigratedOnExistingDatabase proves the ALTER TABLE path works
// on a database created before the column existed.
func TestProfileColumnIsMigratedOnExistingDatabase(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pre-upgrade")
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	// Remove the column entirely to reproduce a pre-upgrade table.
	if _, err := st.db.Exec(`ALTER TABLE accounts DROP COLUMN device_profile_json`); err != nil {
		t.Skipf("SQLite build cannot drop a column: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	upgraded, err := OpenWithOptions(dir, testLegacyUA)
	if err != nil {
		t.Fatalf("reopen after drop: %v", err)
	}
	defer upgraded.Close()
	acc, created, err := upgraded.UpsertAccountFromAuth(AuthState{Token: "post-upgrade", UserID: 1011}, "")
	if err != nil {
		t.Fatalf("insert after migration: %v", err)
	}
	if !created {
		t.Fatal("account was not created after migration")
	}
	if err := acc.DeviceProfile.Validate(); err != nil {
		t.Fatalf("post-migration profile invalid: %v", err)
	}
}

// TestProfileJSONShape mirrors the wire contract the login blob relies on.
func TestProfileJSONShape(t *testing.T) {
	p := deviceprofile.Default()
	raw, err := EncodeDeviceProfileJSON(p)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"userAgent", "screenWidth", "screenHeight", "memoryGB", "presetId"} {
		if _, ok := decoded[field]; !ok {
			t.Fatalf("encoded profile is missing %q: %s", field, raw)
		}
	}
	back, err := DecodeDeviceProfileJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !back.Same(p) {
		t.Fatalf("decode(encode(%+v)) = %+v", p, back)
	}
}
