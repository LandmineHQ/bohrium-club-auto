package config

import (
	"math"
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
