package bohrium

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"bohrium-club-auto/internal/chromehttp"
	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/desktopcompat"
	"bohrium-club-auto/internal/store"
)

// probeTestClient builds a native-capable HTTP client for the probe tests.
func probeTestClient(t *testing.T) *chromehttp.Client {
	t.Helper()
	cli, err := chromehttp.New(chromehttp.Options{Timeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("chromehttp.New: %v", err)
	}
	return cli
}

// newDesktopProbeManager builds a Manager over a throwaway data directory so the
// probe's persistence lands in a private SQLite file.
func newDesktopProbeManager(t *testing.T) *Manager {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("BOHRIUM_DATA_DIR", dir)
	cfgMgr, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return NewManager(probeTestClient(t), cfgMgr, st)
}

// TestProbeDesktopUpdateNoContentKeepsActiveVersion covers the 204 answer: the
// caller is already current, so no newer version is advertised.
func TestProbeDesktopUpdateNoContentKeepsActiveVersion(t *testing.T) {
	var gotQuery map[string]string
	var gotUA, gotSecCH, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = map[string]string{
			"current_version": r.URL.Query().Get("current_version"),
			"target":          r.URL.Query().Get("target"),
			"arch":            r.URL.Query().Get("arch"),
		}
		gotUA = r.Header.Get("User-Agent")
		gotSecCH = r.Header.Get("Sec-CH-UA")
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	active := desktopcompat.DefaultProfile()
	st, err := ProbeDesktopUpdate(context.Background(), probeTestClient(t), Endpoints{WWWBase: srv.URL, CDNBase: srv.URL}, active, "")
	if err != nil {
		t.Fatalf("ProbeDesktopUpdate: %v", err)
	}
	if st.Source != DesktopUpdateSourceUpdater {
		t.Fatalf("source = %q", st.Source)
	}
	if st.Status != DesktopUpdateUpToDate || st.UpdateAvailable {
		t.Fatalf("status = %q updateAvailable = %v", st.Status, st.UpdateAvailable)
	}
	if st.LatestVersion != active.Version || st.ProbeVersion != active.Version {
		t.Fatalf("latest = %q probe = %q", st.LatestVersion, st.ProbeVersion)
	}
	if want := active.Version; gotQuery["current_version"] != want {
		t.Fatalf("current_version = %q, want %q", gotQuery["current_version"], want)
	}
	if gotQuery["target"] != active.Updater.Target || gotQuery["arch"] != active.Updater.Arch {
		t.Fatalf("query = %+v", gotQuery)
	}
	// The updater manifest is a native surface: a browser fingerprint here would
	// announce a web client that the desktop host never sends.
	if gotUA != "" || gotSecCH != "" {
		t.Fatalf("native transport leaked browser headers: ua=%q sec-ch-ua=%q", gotUA, gotSecCH)
	}
	if gotAuth != "" {
		t.Fatalf("anonymous probe sent Authorization = %q", gotAuth)
	}
}

// TestProbeDesktopUpdateNormalizesVPrefix keeps a "v0.12.0" manifest from
// producing "vv0.12.0" in the console and from hiding a locally registered
// version behind a prefix mismatch.
func TestProbeDesktopUpdateNormalizesVPrefix(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"v0.12.0","minimum_supported_version":"0.10.0","drop_list":[]}`))
	}))
	defer srv.Close()

	st, err := ProbeDesktopUpdate(context.Background(), probeTestClient(t), Endpoints{WWWBase: srv.URL, CDNBase: srv.URL}, desktopcompat.DefaultProfile(), "")
	if err != nil {
		t.Fatalf("ProbeDesktopUpdate: %v", err)
	}
	if st.LatestVersion != "0.12.0" {
		t.Fatalf("latest = %q, want the bare version", st.LatestVersion)
	}
	if !st.UpdateAvailable || st.Selectable {
		t.Fatalf("updateAvailable = %v selectable = %v", st.UpdateAvailable, st.Selectable)
	}

	// A registered version is recognised even when upstream decorates it with a
	// "v", so a locally verified build is reported as selectable rather than as a
	// pending review.
	registered := &DesktopUpdateStatus{LatestVersion: "v" + desktopcompat.DefaultVersion()}
	reconciled := ReconcileDesktopUpdateStatus(registered, desktopcompat.DefaultProfile())
	if !reconciled.Selectable || reconciled.UpdateAvailable {
		t.Fatalf("reconciled = %+v", reconciled)
	}
	if reconciled.LatestVersion != desktopcompat.DefaultVersion() {
		t.Fatalf("reconciled latest = %q", reconciled.LatestVersion)
	}
}

// TestProbeDesktopUpdateUnverifiedVersionIsNotSelectable is the approval gate: a
// published version newer than every verified profile is reported and refused.
func TestProbeDesktopUpdateUnverifiedVersionIsNotSelectable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"0.12.0","notes":"- test note","pub_date":"2026-01-01T00:00:00Z","minimum_supported_version":"0.10.0","drop_list":[],"platforms":{"windows":{}}}`))
	}))
	defer srv.Close()

	active := desktopcompat.DefaultProfile()
	st, err := ProbeDesktopUpdate(context.Background(), probeTestClient(t), Endpoints{WWWBase: srv.URL, CDNBase: srv.URL}, active, "sk-brm-test-token")
	if err != nil {
		t.Fatalf("ProbeDesktopUpdate: %v", err)
	}
	if st.LatestVersion != "0.12.0" {
		t.Fatalf("latest = %q", st.LatestVersion)
	}
	if !st.UpdateAvailable {
		t.Fatal("a newer unverified version must be reported as available")
	}
	if st.Selectable {
		t.Fatal("an unverified version must never be selectable")
	}
	if st.Status != DesktopUpdateAvailable {
		t.Fatalf("status = %q", st.Status)
	}
	if st.MinimumSupportedVersion != "0.10.0" || st.Notes == "" || st.PubDate == "" {
		t.Fatalf("manifest fields dropped: %+v", st)
	}
	if st.ActiveDeprecated {
		t.Fatal("active version is above the minimum supported version")
	}
}

// TestProbeDesktopUpdateFlagsDroppedActiveVersion covers a withdrawn build: the
// active profile still serves requests but upstream no longer supports it.
func TestProbeDesktopUpdateFlagsDroppedActiveVersion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"0.11.0","minimum_supported_version":"0.11.0","drop_list":["0.10.26"]}`))
	}))
	defer srv.Close()

	active, ok := desktopcompat.ResolveVerified("0.10.26")
	if !ok {
		t.Fatal("0.10.26 must remain a verified profile")
	}
	st, err := ProbeDesktopUpdate(context.Background(), probeTestClient(t), Endpoints{WWWBase: srv.URL, CDNBase: srv.URL}, active, "")
	if err != nil {
		t.Fatalf("ProbeDesktopUpdate: %v", err)
	}
	if st.Status != DesktopUpdateVerifiedNewerAvailable {
		t.Fatalf("status = %q", st.Status)
	}
	if !st.Selectable {
		t.Fatal("the published version is verified locally, so it must be selectable")
	}
	if st.UpdateAvailable {
		t.Fatal("a verified version is an upgrade, not a pending review")
	}
	if !st.ActiveDeprecated {
		t.Fatal("the active version is in drop_list and below the minimum")
	}
}

// TestProbeDesktopUpdateFallsBackToAnonymousReleaseFeed covers the CDN fallback:
// credentials must never travel to the public object store.
func TestProbeDesktopUpdateFallsBackToAnonymousReleaseFeed(t *testing.T) {
	var cdnAuth, cdnPath string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer api.Close()
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cdnAuth = r.Header.Get("Authorization")
		cdnPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"latest":{"version":"0.12.1"}}`))
	}))
	defer cdn.Close()

	active := desktopcompat.DefaultProfile()
	st, err := ProbeDesktopUpdate(context.Background(), probeTestClient(t), Endpoints{WWWBase: api.URL, CDNBase: cdn.URL}, active, "sk-brm-test-token")
	if err != nil {
		t.Fatalf("ProbeDesktopUpdate: %v", err)
	}
	if st.Source != DesktopUpdateSourceReleases {
		t.Fatalf("source = %q", st.Source)
	}
	if st.LatestVersion != "0.12.1" || !st.UpdateAvailable || st.Selectable {
		t.Fatalf("status = %+v", st)
	}
	if cdnAuth != "" {
		t.Fatalf("release feed received Authorization = %q", cdnAuth)
	}
	if cdnPath != active.Updater.ReleasesPath {
		t.Fatalf("release feed path = %q, want %q", cdnPath, active.Updater.ReleasesPath)
	}
}

// TestProbeDesktopUpdateAcceptsBareLatestString covers the string encoding of the
// feed's latest field.
func TestProbeDesktopUpdateAcceptsBareLatestString(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer api.Close()
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"latest":"0.12.2","releases":[]}`))
	}))
	defer cdn.Close()

	st, err := ProbeDesktopUpdate(context.Background(), probeTestClient(t), Endpoints{WWWBase: api.URL, CDNBase: cdn.URL}, desktopcompat.DefaultProfile(), "")
	if err != nil {
		t.Fatalf("ProbeDesktopUpdate: %v", err)
	}
	if st.LatestVersion != "0.12.2" {
		t.Fatalf("latest = %q", st.LatestVersion)
	}
}

// TestProbeDesktopUpdateReportsBothFailures keeps a failed probe visible instead
// of silently presenting the last known state as current.
func TestProbeDesktopUpdateReportsBothFailures(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer api.Close()
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer cdn.Close()

	st, err := ProbeDesktopUpdate(context.Background(), probeTestClient(t), Endpoints{WWWBase: api.URL, CDNBase: cdn.URL}, desktopcompat.DefaultProfile(), "")
	if err == nil {
		t.Fatal("both surfaces failed, so the probe must return an error")
	}
	if st == nil || st.Status != DesktopUpdateFailed || st.Error == "" {
		t.Fatalf("status = %+v", st)
	}
}

// TestReconcileDesktopUpdateStatusRejectsUnparseableVersions keeps a malformed
// manifest from being misreported. CompareVersions orders an unparseable value
// below every release, which without this guard would report "up to date" for a
// garbled latest version and "deprecated" for a garbled minimum.
func TestReconcileDesktopUpdateStatusRejectsUnparseableVersions(t *testing.T) {
	active := desktopcompat.DefaultProfile()

	badLatest := ReconcileDesktopUpdateStatus(&DesktopUpdateStatus{LatestVersion: "0.12"}, active)
	if badLatest.Status != DesktopUpdateFailed || badLatest.Error == "" {
		t.Fatalf("latest 0.12: status=%q error=%q", badLatest.Status, badLatest.Error)
	}
	if badLatest.UpdateAvailable || badLatest.Selectable {
		t.Fatalf("unparseable latest must not be offered: %+v", badLatest)
	}

	badMinimum := ReconcileDesktopUpdateStatus(&DesktopUpdateStatus{
		LatestVersion:           active.Version,
		MinimumSupportedVersion: "0.11",
	}, active)
	if badMinimum.ActiveDeprecated {
		t.Fatal("an unparseable minimum must not mark the active version deprecated")
	}
	if badMinimum.Status != DesktopUpdateFailed || badMinimum.Error == "" {
		t.Fatalf("minimum 0.11: status=%q error=%q", badMinimum.Status, badMinimum.Error)
	}
}

// TestSharedCatalogCacheDropsStaleTagAndGeneration covers the switch race: a
// fetch that started before the invalidation must not repopulate the cache, and a
// catalog built under the previous tag must never be served again.
func TestSharedCatalogCacheDropsStaleTagAndGeneration(t *testing.T) {
	cache := &sharedCatalogCache{}
	oldCat := &SciXModelCatalog{Object: "list"}
	gen := cache.Generation()
	cache.SetIfCurrent(oldCat, "old-tag", gen)
	if got := cache.Get("old-tag"); got == nil {
		t.Fatal("a catalog stored at the current generation must be readable")
	}

	cache.Clear()
	if got := cache.Get("old-tag"); got != nil {
		t.Fatal("Clear must drop the cached catalog")
	}
	// A fetch that captured the pre-clear generation must not write back.
	cache.SetIfCurrent(oldCat, "old-tag", gen)
	if got := cache.Get("old-tag"); got != nil {
		t.Fatal("a stale generation must not repopulate the shared catalog")
	}

	// A fresh fetch under the new tag is stored and served; the old tag is not.
	newCat := &SciXModelCatalog{Object: "list"}
	cache.SetIfCurrent(newCat, "new-tag", cache.Generation())
	if got := cache.Get("new-tag"); got == nil {
		t.Fatal("a catalog stored under the new tag must be readable")
	}
	if got := cache.Get("old-tag"); got != nil {
		t.Fatal("a catalog from a different tag must never be served")
	}
}

// TestReconcileDesktopUpdateStatusClearsStaleAvailability guards the read path: a
// status cached before a local profile was added must stop claiming the version is
// unavailable, and a stale availability flag must clear.
func TestReconcileDesktopUpdateStatusClearsStaleAvailability(t *testing.T) {
	stale := &DesktopUpdateStatus{
		CheckedAt:       time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		ActiveVersion:   "0.10.26",
		LatestVersion:   "0.11.0",
		UpdateAvailable: true,
		Selectable:      false,
	}
	got := ReconcileDesktopUpdateStatus(stale, desktopcompat.ResolveOrDefault("0.11.0"))
	if got.UpdateAvailable {
		t.Fatal("a locally verified version is no longer a pending update")
	}
	if !got.Selectable {
		t.Fatal("a verified version must be selectable")
	}
	if got.Status != DesktopUpdateUpToDate {
		t.Fatalf("status = %q", got.Status)
	}
	if got.ActiveVersion != "0.11.0" || got.DefaultVerifiedVersion != desktopcompat.DefaultVersion() {
		t.Fatalf("derived fields stale: %+v", got)
	}
	// The input must not be mutated: the caller may still hold the decoded copy.
	if !stale.UpdateAvailable || stale.ActiveVersion != "0.10.26" {
		t.Fatalf("input mutated: %+v", stale)
	}
}

// TestReconcileDesktopUpdateStatusMinimumSupportedVersion covers the second
// deprecation signal, independent of drop_list.
func TestReconcileDesktopUpdateStatusMinimumSupportedVersion(t *testing.T) {
	st := &DesktopUpdateStatus{LatestVersion: "0.11.0", MinimumSupportedVersion: "0.11.0"}
	got := ReconcileDesktopUpdateStatus(st, desktopcompat.ResolveOrDefault("0.10.26"))
	if !got.ActiveDeprecated {
		t.Fatal("an active version below the minimum supported version is deprecated")
	}
	if got.Status != DesktopUpdateVerifiedNewerAvailable {
		t.Fatalf("status = %q", got.Status)
	}
}

// TestCheckDesktopUpdatePersistsAndReusesCache covers the manager wrapper: one
// probe is stored, and the cached read reconciles it without network I/O.
func TestCheckDesktopUpdatePersistsAndReusesCache(t *testing.T) {
	mgr := newDesktopProbeManager(t)

	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"0.12.0"}`))
	}))
	defer srv.Close()
	mgr.SetEndpoints(Endpoints{WWWBase: srv.URL, CDNBase: srv.URL})

	if cached := mgr.GetCachedDesktopUpdateStatus(); cached != nil {
		t.Fatalf("expected no cached status, got %+v", cached)
	}
	st, err := mgr.CheckDesktopUpdate(context.Background())
	if err != nil {
		t.Fatalf("CheckDesktopUpdate: %v", err)
	}
	if st.LatestVersion != "0.12.0" || !st.UpdateAvailable || st.Selectable {
		t.Fatalf("status = %+v", st)
	}

	cached := mgr.GetCachedDesktopUpdateStatus()
	if cached == nil || cached.LatestVersion != "0.12.0" {
		t.Fatalf("cached = %+v", cached)
	}
	if cached.CheckedAt.IsZero() {
		t.Fatal("cached status must keep its check time")
	}
	if calls != 1 {
		t.Fatalf("cached read performed network I/O: %d calls", calls)
	}
	// The stored row must be self-describing JSON so an older build can read it.
	raw, ok, err := mgr.Store().GetMeta(DesktopUpdateMetaKey)
	if err != nil || !ok {
		t.Fatalf("meta row missing: ok=%v err=%v", ok, err)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("meta row is not JSON: %v", err)
	}
	if decoded["latestVersion"] != "0.12.0" {
		t.Fatalf("meta row = %s", raw)
	}
}
