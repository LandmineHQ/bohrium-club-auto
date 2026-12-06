package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"bohrium-club-auto/internal/config"
)

// gatewaySettingsResponse mirrors the subset of the settings response these
// tests assert on.
type gatewaySettingsResponse struct {
	OK     bool                 `json:"ok"`
	Config config.GatewayConfig `json:"config"`
	Error  string               `json:"error"`
}

// TestErrorCaptureLimitsAdminSettings covers the two independent evidence limits:
// the status view reports both, a partial update changes only the field it names,
// and an out-of-range value is rejected without touching the persisted file.
func TestErrorCaptureLimitsAdminSettings(t *testing.T) {
	srv, _, password := setupTestServer(t)
	cookie := adminCookie(t, srv, password)
	call := func(method, path, body string, authenticated bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if authenticated {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}
	settings := func() (int, config.GatewayConfig) {
		t.Helper()
		rec := call(http.MethodPut, "/api/gateway/settings", `{}`, true)
		var payload gatewaySettingsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode settings: %v (%s)", err, rec.Body.String())
		}
		return rec.Code, payload.Config
	}

	// The defaults are surfaced on the status endpoint and on a no-op save.
	rec := call(http.MethodGet, "/api/gateway/status", "", true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status failed: %d %s", rec.Code, rec.Body.String())
	}
	var status struct {
		Config struct {
			ErrorCapture              string `json:"errorCapture"`
			ErrorCaptureMaxBytes      int    `json:"errorCaptureMaxBytes"`
			ErrorCaptureTotalMaxBytes int    `json:"errorCaptureTotalMaxBytes"`
			ErrorCaptureTTLDays       int    `json:"errorCaptureTTLDays"`
		} `json:"config"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode status: %v (%s)", err, rec.Body.String())
	}
	if status.Config.ErrorCapture != "full" {
		t.Fatalf("status errorCapture = %q", status.Config.ErrorCapture)
	}
	if status.Config.ErrorCaptureMaxBytes != 20*1024*1024 {
		t.Fatalf("status errorCaptureMaxBytes = %d", status.Config.ErrorCaptureMaxBytes)
	}
	if status.Config.ErrorCaptureTotalMaxBytes != 20*1024*1024 {
		t.Fatalf("status errorCaptureTotalMaxBytes = %d", status.Config.ErrorCaptureTotalMaxBytes)
	}
	if status.Config.ErrorCaptureTTLDays != 14 {
		t.Fatalf("status errorCaptureTTLDays = %d", status.Config.ErrorCaptureTTLDays)
	}

	// Both fields accept an in-range update.
	code, cfg := settings()
	if code != http.StatusOK {
		t.Fatalf("baseline save failed: %d", code)
	}
	if cfg.ErrorCaptureMaxBytes != 20*1024*1024 || cfg.ErrorCaptureTotalMaxBytes != 20*1024*1024 {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	rec = call(http.MethodPut, "/api/gateway/settings", `{"errorCaptureMaxBytes":8388608,"errorCaptureTotalMaxBytes":4194304}`, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("limit update failed: %d %s", rec.Code, rec.Body.String())
	}
	var payload gatewaySettingsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Config.ErrorCaptureMaxBytes != 8388608 || payload.Config.ErrorCaptureTotalMaxBytes != 4194304 {
		t.Fatalf("saved limits = %d/%d", payload.Config.ErrorCaptureMaxBytes, payload.Config.ErrorCaptureTotalMaxBytes)
	}

	// A partial update touches only the named limit.
	rec = call(http.MethodPut, "/api/gateway/settings", `{"errorCaptureTotalMaxBytes":2097152}`, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("partial update failed: %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Config.ErrorCaptureMaxBytes != 8388608 {
		t.Fatalf("partial update reset the per-capture limit to %d", payload.Config.ErrorCaptureMaxBytes)
	}
	if payload.Config.ErrorCaptureTotalMaxBytes != 2097152 {
		t.Fatalf("partial update ignored the total limit: %d", payload.Config.ErrorCaptureTotalMaxBytes)
	}

	// Out-of-range input is rejected and must not reach the config file.
	before, err := os.ReadFile(srv.cfg.Path())
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		`{"errorCaptureMaxBytes":1024}`,
		`{"errorCaptureMaxBytes":67108865}`,
		`{"errorCaptureTotalMaxBytes":0}`,
		`{"errorCaptureTotalMaxBytes":268435457}`,
		`{"errorCaptureMaxBytes":1024,"errorCaptureTotalMaxBytes":2097152}`,
		`{"errorCaptureMaxBytes":8388608,"errorCaptureTotalMaxBytes":0}`,
	} {
		if rec := call(http.MethodPut, "/api/gateway/settings", body, true); rec.Code != http.StatusBadRequest {
			t.Fatalf("accepted invalid settings %s: %d %s", body, rec.Code, rec.Body.String())
		}
		after, err := os.ReadFile(srv.cfg.Path())
		if err != nil || string(after) != string(before) {
			t.Fatalf("invalid settings %s changed the persisted config: %v", body, err)
		}
	}

	// The saved values survive a reload.
	reloaded, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	got := reloaded.Get().Gateway
	if got.ErrorCaptureMaxBytes != 8388608 || got.ErrorCaptureTotalMaxBytes != 2097152 {
		t.Fatalf("reloaded limits = %d/%d", got.ErrorCaptureMaxBytes, got.ErrorCaptureTotalMaxBytes)
	}
}

// TestErrorCaptureSettingsStayAdminOnly keeps the provenance contract: evidence
// settings are only reachable through the admin-protected route group.
func TestErrorCaptureSettingsStayAdminOnly(t *testing.T) {
	srv, _, _ := setupTestServer(t)
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/gateway/status", ""},
		{http.MethodPut, "/api/gateway/settings", `{"errorCaptureTotalMaxBytes":2097152}`},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s without admin cookie = %d", tc.method, tc.path, rec.Code)
		}
	}
}
