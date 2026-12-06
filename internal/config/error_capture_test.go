package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestErrorCaptureDefaults pins the two independent 20 MiB defaults.
func TestErrorCaptureDefaults(t *testing.T) {
	cfg := defaultConfig(t.TempDir())
	if cfg.Gateway.ErrorCaptureMaxBytes != 20*1024*1024 {
		t.Fatalf("default per-capture limit = %d", cfg.Gateway.ErrorCaptureMaxBytes)
	}
	if cfg.Gateway.ErrorCaptureTotalMaxBytes != 20*1024*1024 {
		t.Fatalf("default total limit = %d", cfg.Gateway.ErrorCaptureTotalMaxBytes)
	}
	if got := cfg.Gateway.ErrorCaptureLimit(); got != 20*1024*1024 {
		t.Fatalf("ErrorCaptureLimit = %d", got)
	}
	if got := cfg.Gateway.ErrorCaptureTotalLimit(); got != 20*1024*1024 {
		t.Fatalf("ErrorCaptureTotalLimit = %d", got)
	}
}

// TestErrorCaptureLegacyConfigIsPreserved proves an explicit older value inside
// the allowed range survives loading instead of being silently raised.
func TestErrorCaptureLegacyConfigIsPreserved(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BOHRIUM_DATA_DIR", dir)
	t.Setenv("BOHRIUM_ADMIN_PASSWORD", "fixture-password")
	raw := `{"gateway":{"errorCapture":"full","errorCaptureMaxBytes":262144,"errorCaptureRetentionDays":7}}`
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	got := mgr.Get().Gateway
	if got.ErrorCaptureMaxBytes != 262144 {
		t.Fatalf("explicit legacy per-capture limit = %d, want 262144", got.ErrorCaptureMaxBytes)
	}
	if got.ErrorCaptureTotalMaxBytes != DefaultErrorCaptureTotalMaxBytes {
		t.Fatalf("absent total limit = %d, want default", got.ErrorCaptureTotalMaxBytes)
	}
	if got.ErrorCaptureTTLDays() != 7 {
		t.Fatalf("explicit retention = %d", got.ErrorCaptureTTLDays())
	}
}

// TestErrorCaptureLimitsAreRepaired keeps a zero or out-of-range hand-edited
// value from disabling capture or exhausting the disk.
func TestErrorCaptureLimitsAreRepaired(t *testing.T) {
	cases := []struct {
		name             string
		maxBytes, total  int
		wantMax, wantTot int
	}{
		{"zero", 0, 0, DefaultErrorCaptureMaxBytes, DefaultErrorCaptureTotalMaxBytes},
		{"negative", -5, -5, DefaultErrorCaptureMaxBytes, DefaultErrorCaptureTotalMaxBytes},
		{"below floor", 1024, 1024, MinErrorCaptureMaxBytes, MinErrorCaptureTotalMaxBytes},
		{"above ceiling", 512 * 1024 * 1024, 1024 * 1024 * 1024, MaxErrorCaptureMaxBytes, MaxErrorCaptureTotalMaxBytes},
		{"inside range", 8 * 1024 * 1024, 32 * 1024 * 1024, 8 * 1024 * 1024, 32 * 1024 * 1024},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := defaultConfig(t.TempDir())
			cfg.Gateway.ErrorCaptureMaxBytes = tc.maxBytes
			cfg.Gateway.ErrorCaptureTotalMaxBytes = tc.total
			fillMissingDefaults(&cfg, t.TempDir())
			if cfg.Gateway.ErrorCaptureMaxBytes != tc.wantMax {
				t.Fatalf("per-capture limit = %d, want %d", cfg.Gateway.ErrorCaptureMaxBytes, tc.wantMax)
			}
			if cfg.Gateway.ErrorCaptureTotalMaxBytes != tc.wantTot {
				t.Fatalf("total limit = %d, want %d", cfg.Gateway.ErrorCaptureTotalMaxBytes, tc.wantTot)
			}
		})
	}
}

// TestErrorCaptureTotalLimitFallsBack covers a GatewayConfig built by hand, as
// tests and older call sites do.
func TestErrorCaptureTotalLimitFallsBack(t *testing.T) {
	if got := (GatewayConfig{}).ErrorCaptureTotalLimit(); got != DefaultErrorCaptureTotalMaxBytes {
		t.Fatalf("zero total limit = %d", got)
	}
	if got := (GatewayConfig{ErrorCaptureTotalMaxBytes: 4096}).ErrorCaptureTotalLimit(); got != 4096 {
		t.Fatalf("explicit total limit = %d", got)
	}
}

// TestErrorCaptureTotalMaxBytesRoundTrips pins the JSON field name the admin UI
// and operators rely on.
func TestErrorCaptureTotalMaxBytesRoundTrips(t *testing.T) {
	raw, err := json.Marshal(GatewayConfig{ErrorCaptureTotalMaxBytes: 12345})
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["errorCaptureTotalMaxBytes"] != float64(12345) {
		t.Fatalf("marshalled gateway config = %s", raw)
	}
}
