package config

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
)

func TestEffectivePhotonPerCNY(t *testing.T) {
	for _, tc := range []struct {
		name string
		gw   GatewayConfig
		want float64
	}{
		{"absent uses the default", GatewayConfig{}, DefaultPhotonPerCNY},
		{"configured rate wins", GatewayConfig{PhotonPerCNY: 200}, 200},
		{"fractional rate wins", GatewayConfig{PhotonPerCNY: 7.5}, 7.5},
		{"zero falls back", GatewayConfig{PhotonPerCNY: 0}, DefaultPhotonPerCNY},
		{"negative falls back", GatewayConfig{PhotonPerCNY: -5}, DefaultPhotonPerCNY},
		{"NaN falls back", GatewayConfig{PhotonPerCNY: math.NaN()}, DefaultPhotonPerCNY},
		{"Inf falls back", GatewayConfig{PhotonPerCNY: math.Inf(1)}, DefaultPhotonPerCNY},
	} {
		if got := tc.gw.EffectivePhotonPerCNY(); got != tc.want {
			t.Errorf("%s: EffectivePhotonPerCNY() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestEffectiveBalanceCurrency(t *testing.T) {
	for _, tc := range []struct {
		input, want string
	}{
		{"", QuotaUnitPhoton},
		{"PHOTON", QuotaUnitPhoton},
		{"CNY", QuotaUnitCNY},
		{" cny ", QuotaUnitCNY},
		{"USD", QuotaUnitPhoton},
	} {
		if got := (GatewayConfig{BalanceCurrency: tc.input}).EffectiveBalanceCurrency(); got != tc.want {
			t.Errorf("currency %q = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestBalanceDisplaySettingsPersistence(t *testing.T) {
	for _, tc := range []struct {
		name, gateway, currency string
		rate                    float64
	}{
		{"legacy config", `{}`, QuotaUnitPhoton, 100},
		{"CNY custom rate", `{"balanceCurrency":" cny ","photonPerCny":200}`, QuotaUnitCNY, 200},
		{"explicit photon", `{"balanceCurrency":"PHOTON","photonPerCny":75.5}`, QuotaUnitPhoton, 75.5},
		{"fallback settings", `{"balanceCurrency":"USD","photonPerCny":-3}`, QuotaUnitPhoton, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("BOHRIUM_DATA_DIR", dir)
			t.Setenv("BOHRIUM_ADMIN_PASSWORD", "fixture-password")
			path := filepath.Join(dir, "config.json")
			if err := os.WriteFile(path, []byte(`{"gateway":`+tc.gateway+`}`), 0o600); err != nil {
				t.Fatal(err)
			}
			manager, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			check := func(gateway GatewayConfig) {
				t.Helper()
				if gateway.BalanceCurrency != tc.currency || gateway.PhotonPerCNY != tc.rate {
					t.Fatalf("settings = %q/%v, want %q/%v", gateway.BalanceCurrency, gateway.PhotonPerCNY, tc.currency, tc.rate)
				}
			}
			check(manager.Get().Gateway)
			// Unrelated admin saves must retain the loaded display settings.
			updated, err := manager.Update(func(c *Config) error {
				c.Gateway.DefaultModel = "fixture-model"
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			check(updated.Gateway)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var saved Config
			if err := json.Unmarshal(raw, &saved); err != nil {
				t.Fatal(err)
			}
			check(saved.Gateway)
			reloaded, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			check(reloaded.Get().Gateway)
		})
	}
}

func TestBalanceDisplaySettingsRejectMalformedConfig(t *testing.T) {
	for _, gateway := range []string{
		`{"balanceCurrency":42}`,
		`{"photonPerCny":"100"}`,
		`{"photonPerCny":1e999}`,
		`{"photonPerCny":NaN}`,
	} {
		dir := t.TempDir()
		t.Setenv("BOHRIUM_DATA_DIR", dir)
		if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"gateway":`+gateway+`}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(); err == nil {
			t.Errorf("Load accepted malformed settings: %s", gateway)
		}
	}
}

func TestPhotonPerCNYDefaultsAndRepair(t *testing.T) {
	cfg := defaultConfig(t.TempDir())
	if cfg.Gateway.PhotonPerCNY != DefaultPhotonPerCNY {
		t.Fatalf("defaultConfig rate = %v, want %v", cfg.Gateway.PhotonPerCNY, DefaultPhotonPerCNY)
	}

	// A hand-edited or legacy config carries no usable rate; loading must repair it
	// so an upgrade keeps reporting a meaningful CNY balance.
	for _, invalid := range []float64{0, -3, math.NaN()} {
		cfg.Gateway.PhotonPerCNY = invalid
		fillMissingDefaults(&cfg, t.TempDir())
		if cfg.Gateway.PhotonPerCNY != DefaultPhotonPerCNY {
			t.Fatalf("fillMissingDefaults left rate %v for invalid input %v", cfg.Gateway.PhotonPerCNY, invalid)
		}
	}

	cfg.Gateway.PhotonPerCNY = 50
	fillMissingDefaults(&cfg, t.TempDir())
	if cfg.Gateway.PhotonPerCNY != 50 {
		t.Fatalf("fillMissingDefaults overwrote a valid rate: %v", cfg.Gateway.PhotonPerCNY)
	}
}
