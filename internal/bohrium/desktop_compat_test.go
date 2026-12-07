package bohrium

import (
	"testing"

	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/desktopcompat"
)

// desktopCompatClient builds a client bound to a throwaway data dir so the config
// manager can be mutated without touching the shared default.
func desktopCompatClient(t *testing.T) (*Client, *config.Manager) {
	t.Helper()
	t.Setenv("BOHRIUM_DATA_DIR", t.TempDir())
	cfgMgr, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	cli := NewClient(nil, cfgMgr, &protocolAccountStore{})
	return cli, cfgMgr
}

// TestEndpointConstantsMatchDefaultProfile guards the compile-time mirrors of the
// desktop profile. Runtime request builders read the active profile, so these
// constants are only a convenience for callers and tests; if the registry default
// moves without them, a reader would silently see two different answers.
func TestEndpointConstantsMatchDefaultProfile(t *testing.T) {
	prof := desktopcompat.DefaultProfile()
	if prof.Version != desktopcompat.DefaultVersion() {
		t.Fatalf("DefaultProfile().Version = %q, DefaultVersion() = %q", prof.Version, desktopcompat.DefaultVersion())
	}
	cases := []struct {
		name string
		got  string
		want string
	}{
		{"DesktopLoginChannel", DesktopLoginChannel, prof.Protocol.LoginChannel},
		{"SciXModelCatalogTag", SciXModelCatalogTag, prof.Protocol.ModelCatalogTag},
		{"SciXExecutionScenario", SciXExecutionScenario, prof.Protocol.ExecutionScenario},
		{"SciXClientVersion", SciXClientVersion, prof.Version},
		{"SciXExecutionHeader", SciXExecutionHeader, prof.Protocol.ExecutionHeader},
		{"SciXRuntimeHeader", SciXRuntimeHeader, prof.Protocol.RuntimeHeader},
		{"SciXRuntimeValue", SciXRuntimeValue, prof.Protocol.RuntimeValue},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("%s = %q, but desktopcompat.DefaultProfile() carries %q", tc.name, tc.got, tc.want)
		}
	}
	if SciXBillingMaxBatch != prof.Protocol.BillingMaxBatch {
		t.Errorf("SciXBillingMaxBatch = %d, but the default profile carries %d", SciXBillingMaxBatch, prof.Protocol.BillingMaxBatch)
	}
	if WebLoginChannel != "pc" {
		t.Errorf("WebLoginChannel = %q, want pc", WebLoginChannel)
	}
}

// TestActiveDesktopProfileFollowsConfig proves a version switch changes the
// emitted identifiers of a live client without recreating it.
func TestActiveDesktopProfileFollowsConfig(t *testing.T) {
	cli, cfgMgr := desktopCompatClient(t)
	if got := cli.ActiveDesktopProfile().Version; got != desktopcompat.DefaultVersion() {
		t.Fatalf("default ActiveDesktopProfile().Version = %q", got)
	}
	if _, err := cfgMgr.Update(func(c *config.Config) error {
		c.DesktopVersion = "0.10.26"
		return nil
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	prof := cli.ActiveDesktopProfile()
	if prof.Version != "0.10.26" {
		t.Fatalf("after switching, ActiveDesktopProfile().Version = %q, want 0.10.26", prof.Version)
	}
	if prof.Telemetry.ServiceVersion != "0.10.26" || prof.Telemetry.AppVersion != "0.10.26" || prof.Telemetry.AppBuild != "0.10.26" {
		t.Fatalf("switched profile reports %+v", prof.Telemetry)
	}
}

// TestActiveDesktopProfileIgnoresUnverifiedConfig proves the approval gate holds
// even when the stored value bypasses the settings API.
func TestActiveDesktopProfileIgnoresUnverifiedConfig(t *testing.T) {
	cli, cfgMgr := desktopCompatClient(t)
	if _, err := cfgMgr.Update(func(c *config.Config) error {
		c.DesktopVersion = "0.12.0"
		return nil
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if got := cli.ActiveDesktopProfile().Version; got != desktopcompat.DefaultVersion() {
		t.Fatalf("ActiveDesktopProfile().Version = %q for an unverified config value, want %q", got, desktopcompat.DefaultVersion())
	}
}
