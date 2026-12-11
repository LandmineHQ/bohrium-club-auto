package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/desktopcompat"
)

// doAdmin issues an authenticated request against the admin API.
func doAdmin(t *testing.T, srv *Server, cookie *http.Cookie, method, path, payload string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if payload == "" {
		reader = bytes.NewReader(nil)
	} else {
		reader = bytes.NewReader([]byte(payload))
	}
	req := httptest.NewRequest(method, path, reader)
	req.AddCookie(cookie)
	if payload != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

// desktopView decodes the "desktop" object of a settings or overview response.
func desktopView(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var envelope struct {
		Data struct {
			Desktop map[string]any `json:"desktop"`
		} `json:"data"`
		Desktop map[string]any `json:"desktop"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if envelope.Data.Desktop != nil {
		return envelope.Data.Desktop
	}
	return envelope.Desktop
}

// TestDesktopEndpointsRequireAdmin keeps the desktop surface inside the admin
// gate: it reports which upstream contract the service reproduces, which is
// operational information rather than public health data.
func TestDesktopEndpointsRequireAdmin(t *testing.T) {
	srv, _, _ := setupTestServer(t)

	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/desktop/version"},
		{http.MethodPost, "/api/desktop/check-update"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s: code = %d, want 401", tc.method, tc.path, rec.Code)
		}
	}
}

// TestDesktopVersionSettingsExposeSelectableProfiles covers the read path: the
// console sees the active profile, the default, and exactly the verified set.
func TestDesktopVersionSettingsExposeSelectableProfiles(t *testing.T) {
	srv, _, pw := setupTestServer(t)
	cookie := adminCookie(t, srv, pw)

	rec := doAdmin(t, srv, cookie, http.MethodGet, "/api/settings", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/settings: %d %s", rec.Code, rec.Body.String())
	}
	view := desktopView(t, rec.Body.Bytes())
	if view == nil {
		t.Fatal("settings response carries no desktop view")
	}
	if got := view["effectiveVersion"]; got != desktopcompat.DefaultVersion() {
		t.Fatalf("effectiveVersion = %v, want %s", got, desktopcompat.DefaultVersion())
	}
	if got := view["defaultVersion"]; got != desktopcompat.DefaultVersion() {
		t.Fatalf("defaultVersion = %v", got)
	}
	if overridden, _ := view["envOverridden"].(bool); overridden {
		t.Fatal("envOverridden must be false when no environment variable is set")
	}

	rawProfiles, ok := view["profiles"].([]any)
	if !ok || len(rawProfiles) == 0 {
		t.Fatalf("profiles = %T %v", view["profiles"], view["profiles"])
	}
	selectable := map[string]bool{}
	for _, raw := range rawProfiles {
		entry, _ := raw.(map[string]any)
		version, _ := entry["version"].(string)
		flag, _ := entry["selectable"].(bool)
		selectable[version] = flag
	}
	for _, want := range []string{"0.11.7", "0.11.0", "0.10.26"} {
		if !selectable[want] {
			t.Fatalf("%s must be selectable, got %v", want, selectable)
		}
	}
	if _, present := selectable["0.12.0"]; present {
		t.Fatal("an unregistered version must not appear in the selectable list")
	}

	// The dedicated endpoint reports the same view without probing upstream.
	recVersion := doAdmin(t, srv, cookie, http.MethodGet, "/api/desktop/version", "")
	if recVersion.Code != http.StatusOK {
		t.Fatalf("GET /api/desktop/version: %d %s", recVersion.Code, recVersion.Body.String())
	}
	var envelope struct {
		OK   bool           `json:"ok"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(recVersion.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode /api/desktop/version: %v", err)
	}
	if !envelope.OK || envelope.Data["effectiveVersion"] != desktopcompat.DefaultVersion() {
		t.Fatalf("unexpected /api/desktop/version payload: %s", recVersion.Body.String())
	}
}

// TestDesktopVersionSwitchIsHotApplied covers the switch path: a verified profile
// is stored and takes effect on the running manager immediately.
func TestDesktopVersionSwitchIsHotApplied(t *testing.T) {
	srv, _, pw := setupTestServer(t)
	cookie := adminCookie(t, srv, pw)

	if got := srv.mgr.ActiveDesktopProfile().Version; got != desktopcompat.DefaultVersion() {
		t.Fatalf("initial active profile = %s", got)
	}

	rec := doAdmin(t, srv, cookie, http.MethodPut, "/api/settings", `{"desktopVersion":"0.10.26"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/settings: %d %s", rec.Code, rec.Body.String())
	}
	if got := srv.mgr.ActiveDesktopProfile().Version; got != "0.10.26" {
		t.Fatalf("active profile after switch = %s, want 0.10.26", got)
	}
	if got := srv.cfg.Get().DesktopVersion; got != "0.10.26" {
		t.Fatalf("persisted desktopVersion = %s", got)
	}

	// An unverified version is refused even after a successful switch, and the
	// refusal leaves the persisted and active values untouched.
	recBad := doAdmin(t, srv, cookie, http.MethodPut, "/api/settings", `{"desktopVersion":"0.12.0"}`)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("unverified switch: code = %d, body = %s", recBad.Code, recBad.Body.String())
	}
	if got := srv.cfg.Get().DesktopVersion; got != "0.10.26" {
		t.Fatalf("refused request mutated persisted version: %s", got)
	}
	if got := srv.mgr.ActiveDesktopProfile().Version; got != "0.10.26" {
		t.Fatalf("refused request mutated active profile: %s", got)
	}
}

// TestDesktopCheckUpdateNeverActivatesNewerVersion is the approval gate end to end:
// detecting a newer upstream build reports it and still refuses to select it.
func TestDesktopCheckUpdateNeverActivatesNewerVersion(t *testing.T) {
	srv, _, pw := setupTestServer(t)
	cookie := adminCookie(t, srv, pw)

	if rec := doAdmin(t, srv, cookie, http.MethodPut, "/api/settings", `{"desktopVersion":"0.10.26"}`); rec.Code != http.StatusOK {
		t.Fatalf("switch to 0.10.26: %d %s", rec.Code, rec.Body.String())
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"0.12.0","minimum_supported_version":"0.10.0","drop_list":[]}`))
	}))
	defer upstream.Close()
	srv.mgr.SetEndpoints(bohrium.Endpoints{WWWBase: upstream.URL, CDNBase: upstream.URL})

	rec := doAdmin(t, srv, cookie, http.MethodPost, "/api/desktop/check-update", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/desktop/check-update: %d %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		OK     bool                         `json:"ok"`
		Result *bohrium.DesktopUpdateStatus `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode check-update: %v", err)
	}
	if !payload.OK || payload.Result == nil {
		t.Fatalf("unexpected check-update payload: %s", rec.Body.String())
	}
	if payload.Result.LatestVersion != "0.12.0" || !payload.Result.UpdateAvailable {
		t.Fatalf("probe result = %+v", payload.Result)
	}
	if payload.Result.Selectable {
		t.Fatal("an unverified upstream version must never be reported as selectable")
	}

	// The cached status is visible on the settings read path without new I/O.
	recSettings := doAdmin(t, srv, cookie, http.MethodGet, "/api/settings", "")
	view := desktopView(t, recSettings.Body.Bytes())
	cached, ok := view["upstream"].(map[string]any)
	if !ok {
		t.Fatalf("settings view carries no cached upstream status: %v", view["upstream"])
	}
	if cached["latestVersion"] != "0.12.0" || cached["selectable"] != false {
		t.Fatalf("cached upstream = %+v", cached)
	}

	// And the detected version still cannot be activated.
	recBad := doAdmin(t, srv, cookie, http.MethodPut, "/api/settings", `{"desktopVersion":"0.12.0"}`)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("activating a detected but unverified version: code = %d", recBad.Code)
	}
	if got := srv.mgr.ActiveDesktopProfile().Version; got != "0.10.26" {
		t.Fatalf("active profile = %s after refused activation", got)
	}
}

// TestHealthzContractUnchangedAfterDesktopWork re-checks the public health
// contract, since the desktop surface was added to the same router.
func TestHealthzContractUnchangedAfterDesktopWork(t *testing.T) {
	srv, _, _ := setupTestServer(t)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/healthz code = %d", rec.Code)
	}
	var health map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil {
		t.Fatalf("/healthz: %v", err)
	}
	if len(health) != 4 {
		t.Fatalf("/healthz keys = %v", health)
	}
	for _, key := range []string{"ok", "uptimeSec", "userAgent", "version"} {
		if _, present := health[key]; !present {
			t.Fatalf("/healthz missing %q: %v", key, health)
		}
	}
	lower := bytes.ToLower(rec.Body.Bytes())
	for _, leaked := range []string{"bohrium", "club-auto"} {
		if bytes.Contains(lower, []byte(leaked)) {
			t.Fatalf("/healthz leaked %q: %s", leaked, rec.Body.String())
		}
	}
}
