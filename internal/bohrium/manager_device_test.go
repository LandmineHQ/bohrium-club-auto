package bohrium

import (
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"testing"

	"bohrium-club-auto/internal/chromehttp"
	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/deviceprofile"
	"bohrium-club-auto/internal/store"
)

const testDeviceUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36"

// newDeviceTestManager builds a Manager backed by a real SQLite store so the
// device-profile wiring is exercised end to end rather than against a stub.
func newDeviceTestManager(t *testing.T) (*Manager, *store.Store) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "data")
	// config.Load() writes a first-boot config.json (with a generated admin
	// password and session secret) into BOHRIUM_DATA_DIR. Point it at the test's
	// own temporary directory so a test run never leaves credentials in the
	// source tree, and pin the secrets so the file content is deterministic.
	t.Setenv("BOHRIUM_DATA_DIR", dir)
	t.Setenv("BOHRIUM_ADMIN_PASSWORD", "device-test-admin-password")
	t.Setenv("BOHRIUM_SESSION_SECRET", "device-test-session-secret")

	st, err := store.OpenWithOptions(dir, testDeviceUA)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	httpCli, err := chromehttp.New(chromehttp.Options{UserAgent: testDeviceUA})
	if err != nil {
		t.Fatalf("build http client: %v", err)
	}
	cfgMgr, err := config.Load()
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	return NewManager(httpCli, cfgMgr, st), st
}

func seedDeviceAccount(t *testing.T, st *store.Store, uid int64) *store.Account {
	t.Helper()
	acc, created, err := st.UpsertAccountFromAuth(store.AuthState{
		Token:  "device-test-token",
		UserID: uid,
	}, "")
	if err != nil {
		t.Fatalf("seed account %d: %v", uid, err)
	}
	if !created {
		t.Fatalf("account %d was not created", uid)
	}
	return acc
}

// TestForAccountUsesPersistedProfile proves each account's client presents that
// account's device, so two accounts never share a fingerprint.
func TestForAccountUsesPersistedProfile(t *testing.T) {
	mgr, st := newDeviceTestManager(t)
	a := seedDeviceAccount(t, st, 2001)
	b := seedDeviceAccount(t, st, 2002)

	// Pin distinct profiles so the assertion cannot pass by coincidence.
	if _, err := st.UpdateAccountDeviceProfile(a.ID, deviceprofile.Profile{
		PresetID: "win-chrome-136+custom", ScreenWidth: 1920, ScreenHeight: 1080,
		MemoryGB: 8, UserAgent: testDeviceUA,
	}); err != nil {
		t.Fatalf("pin A: %v", err)
	}
	if _, err := st.UpdateAccountDeviceProfile(b.ID, deviceprofile.Profile{
		PresetID: "win-chrome-136+custom", ScreenWidth: 2560, ScreenHeight: 1440,
		MemoryGB: 4, UserAgent: testDeviceUA,
	}); err != nil {
		t.Fatalf("pin B: %v", err)
	}

	cliA := mgr.ForAccount(a.ID)
	cliB := mgr.ForAccount(b.ID)
	if cliA == cliB {
		t.Fatal("two accounts shared one client")
	}
	if !cliA.device.Same(deviceprofile.Profile{ScreenWidth: 1920, ScreenHeight: 1080, MemoryGB: 8, UserAgent: testDeviceUA}) {
		t.Fatalf("account A device = %+v", cliA.device)
	}
	if !cliB.device.Same(deviceprofile.Profile{ScreenWidth: 2560, ScreenHeight: 1440, MemoryGB: 4, UserAgent: testDeviceUA}) {
		t.Fatalf("account B device = %+v", cliB.device)
	}
	// The Web client each one holds must agree, since that is what actually travels.
	if cliA.http.UserAgent() != testDeviceUA || cliB.http.UserAgent() != testDeviceUA {
		t.Fatal("account clients do not present the configured User-Agent")
	}
}

// TestForAccountCachesClient proves the gateway's hot path returns the same client
// without re-reading the database.
func TestForAccountCachesClient(t *testing.T) {
	mgr, st := newDeviceTestManager(t)
	acc := seedDeviceAccount(t, st, 2003)
	first := mgr.ForAccount(acc.ID)
	second := mgr.ForAccount(acc.ID)
	if first != second {
		t.Fatal("ForAccount rebuilt the client on a cache hit")
	}
}

// TestInvalidatePicksUpEditedProfile proves an operator edit takes effect on the
// next request without touching other accounts.
func TestInvalidatePicksUpEditedProfile(t *testing.T) {
	mgr, st := newDeviceTestManager(t)
	edited := seedDeviceAccount(t, st, 2004)
	untouched := seedDeviceAccount(t, st, 2005)

	before := mgr.ForAccount(edited.ID)
	otherBefore := mgr.ForAccount(untouched.ID)

	if _, err := st.UpdateAccountDeviceProfile(edited.ID, deviceprofile.Profile{
		PresetID: "win-chrome-136+custom", ScreenWidth: 1680, ScreenHeight: 1050,
		MemoryGB: 4, UserAgent: testDeviceUA,
	}); err != nil {
		t.Fatalf("update profile: %v", err)
	}
	// Without invalidation the cached client still reports the old geometry, which
	// is exactly why the handler must call InvalidateAccountClient.
	if mgr.ForAccount(edited.ID) != before {
		t.Fatal("cache was dropped without an invalidation")
	}
	mgr.InvalidateAccountClient(edited.ID)

	after := mgr.ForAccount(edited.ID)
	if after == before {
		t.Fatal("invalidation did not rebuild the client")
	}
	if after.device.ScreenWidth != 1680 || after.device.MemoryGB != 4 {
		t.Fatalf("rebuilt client device = %+v, want the edited profile", after.device)
	}
	// The unrelated account keeps its client.
	if mgr.ForAccount(untouched.ID) != otherBefore {
		t.Fatal("invalidating one account rebuilt another")
	}
}

// TestDeviceInfoBlobMatchesPersistedProfile proves the login `device` payload
// carries the account's own values while keeping the upstream field spelling.
func TestDeviceInfoBlobMatchesPersistedProfile(t *testing.T) {
	mgr, st := newDeviceTestManager(t)
	acc := seedDeviceAccount(t, st, 2006)
	if _, err := st.UpdateAccountDeviceProfile(acc.ID, deviceprofile.Profile{
		PresetID: "win-chrome-136+custom", ScreenWidth: 2880, ScreenHeight: 1800,
		MemoryGB: 8, UserAgent: testDeviceUA,
	}); err != nil {
		t.Fatalf("update: %v", err)
	}
	mgr.InvalidateAccountClient(acc.ID)
	cli := mgr.ForAccount(acc.ID)

	raw, err := base64.StdEncoding.DecodeString(cli.deviceInfoB64())
	if err != nil {
		t.Fatalf("device blob is not base64: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("device blob is not JSON: %v", err)
	}
	if len(payload) != 3 {
		t.Fatalf("device blob has %d keys, want exactly userAgent/screenInfo/memory: %v", len(payload), payload)
	}
	if payload["userAgent"] != testDeviceUA {
		t.Fatalf("userAgent = %v", payload["userAgent"])
	}
	if payload["memory"] != float64(8) {
		t.Fatalf("memory = %v, want 8", payload["memory"])
	}
	screen, ok := payload["screenInfo"].(map[string]any)
	if !ok {
		t.Fatalf("screenInfo is not an object: %v", payload["screenInfo"])
	}
	// The upstream contract spells the width field "with"; correcting it would
	// break the login request.
	if _, ok := screen["with"]; !ok {
		t.Fatalf("screenInfo is missing the \"with\" field: %v", screen)
	}
	if _, ok := screen["width"]; ok {
		t.Fatalf("screenInfo introduced a \"width\" field: %v", screen)
	}
	if screen["with"] != float64(2880) || screen["height"] != float64(1800) {
		t.Fatalf("screenInfo = %v, want with=2880 height=1800", screen)
	}
}

// TestEphemeralWithProfilePresentsReservedDevice proves a QR flow can pin the
// device it will later assign to the new account.
func TestEphemeralWithProfilePresentsReservedDevice(t *testing.T) {
	mgr, _ := newDeviceTestManager(t)
	pinned := deviceprofile.Profile{
		PresetID: "win-chrome-136", ScreenWidth: 1366, ScreenHeight: 768,
		MemoryGB: 4, UserAgent: testDeviceUA,
	}
	cli := mgr.EphemeralWithProfile(pinned)
	if !cli.device.Same(pinned) {
		t.Fatalf("ephemeral device = %+v, want %+v", cli.device, pinned)
	}
	if cli.http.UserAgent() != testDeviceUA {
		t.Fatalf("ephemeral User-Agent = %q", cli.http.UserAgent())
	}
}

// TestForLoginWithProfileAssignsCandidate proves the login path persists the
// reserved profile rather than drawing a second one.
func TestForLoginWithProfileAssignsCandidate(t *testing.T) {
	mgr, st := newDeviceTestManager(t)
	pinned := deviceprofile.Profile{
		PresetID: "win-chrome-136", ScreenWidth: 1600, ScreenHeight: 900,
		MemoryGB: 8, UserAgent: testDeviceUA,
	}
	cli, scope := mgr.ForLoginWithProfile("pinned", pinned)
	if !cli.device.Same(pinned) {
		t.Fatalf("login client device = %+v, want the candidate", cli.device)
	}
	if err := scope.SetAuth(store.AuthState{Token: "pinned-login", UserID: 2007}); err != nil {
		t.Fatalf("set auth: %v", err)
	}
	saved, ok, err := st.GetAccount("acc_u2007")
	if err != nil || !ok {
		t.Fatalf("reload: ok=%v err=%v", ok, err)
	}
	if saved.DeviceProfile.ScreenWidth != 1600 || saved.DeviceProfile.MemoryGB != 8 {
		t.Fatalf("persisted device = %+v, want the candidate", saved.DeviceProfile)
	}
}

// TestWithProfileDoesNotMutateBase proves a profile clone leaves the shared client
// untouched, which is what keeps concurrent accounts from overwriting each other.
func TestWithProfileDoesNotMutateBase(t *testing.T) {
	base, err := chromehttp.New(chromehttp.Options{UserAgent: testDeviceUA})
	if err != nil {
		t.Fatal(err)
	}
	other := deviceprofile.Profile{
		PresetID: "macos-chrome-136", ScreenWidth: 2560, ScreenHeight: 1440, MemoryGB: 8,
		UserAgent: "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36",
	}
	clone := base.WithProfile(other)
	if base.UserAgent() != testDeviceUA {
		t.Fatalf("base client User-Agent changed to %q", base.UserAgent())
	}
	if clone.UserAgent() != other.UserAgent {
		t.Fatalf("clone User-Agent = %q, want %q", clone.UserAgent(), other.UserAgent)
	}
	// The clone's Client Hints must follow its own User-Agent platform.
	if clone.SecCHUA() == "" {
		t.Fatal("clone has no Sec-CH-UA")
	}
	if clone.SecCHUA() != base.SecCHUA() {
		t.Fatalf("both presets advertise the same Chrome major, so Sec-CH-UA should match: %q vs %q", clone.SecCHUA(), base.SecCHUA())
	}
}
