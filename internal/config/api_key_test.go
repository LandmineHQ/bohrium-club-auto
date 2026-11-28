package config

import (
	"testing"
	"time"
)

func TestAPIKeyPolicyNormalizationAndExpiration(t *testing.T) {
	for input, want := range map[string]string{
		" dsflash-high ":    "dsflash-high",
		"SCIX/DsFlash-High": "dsflash-high",
		"scix/kimi-k3":      "kimi-k3",
	} {
		if got := NormalizeModelID(input); got != want {
			t.Fatalf("NormalizeModelID(%q)=%q, want %q", input, got, want)
		}
	}
	key := APIKey{RestrictModels: true, AllowedModels: []string{"SCIX/DsFlash-High"}}
	if !key.AllowsModel("dsflash-high") || key.AllowsModel("dspro-high") {
		t.Fatalf("unexpected model allowlist behavior")
	}
	now := time.Now().UTC()
	if (APIKey{}).Expired(now) {
		t.Fatal("empty expiration must never expire")
	}
	if (APIKey{ExpiresAt: "not-a-time"}).Expired(now) != true {
		t.Fatal("invalid persisted expiration must fail closed")
	}
	if !(APIKey{ExpiresAt: now.Add(-time.Second).Format(time.RFC3339)}).Expired(now) {
		t.Fatal("past expiration must be expired")
	}
	if (APIKey{ExpiresAt: now.Add(time.Hour).Format(time.RFC3339)}).Expired(now) {
		t.Fatal("future expiration must remain active")
	}
}

func TestGatewaySidecarConfigSnapshotsAreIndependent(t *testing.T) {
	enabled := true
	src := Config{Gateway: GatewayConfig{SessionMirror: &enabled, SessionTitle: &enabled, Traces: &enabled}}
	cp := cloneConfig(src)
	*cp.Gateway.SessionMirror = false
	*cp.Gateway.SessionTitle = false
	*cp.Gateway.Traces = false
	if !src.Gateway.SessionMirrorEnabled() || !src.Gateway.SessionTitleEnabled() || !src.Gateway.TracesEnabled() {
		t.Fatal("mutating a config snapshot changed the live sidecar switches")
	}
	defaults := cloneConfig(Config{})
	if !defaults.Gateway.SessionMirrorEnabled() || !defaults.Gateway.SessionTitleEnabled() || !defaults.Gateway.TracesEnabled() {
		t.Fatal("omitted sidecar switches must remain enabled")
	}
}
