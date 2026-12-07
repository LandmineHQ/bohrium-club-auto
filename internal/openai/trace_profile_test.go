package openai

import (
	"testing"

	"bohrium-club-auto/internal/config"
)

// TestTraceResourceAttrsFollowDesktopProfile guards the telemetry identity: the
// packet's version attributes must track the active desktop profile instead of a
// compile-time constant, so selecting a verified profile changes them together.
func TestTraceResourceAttrsFollowDesktopProfile(t *testing.T) {
	t.Setenv("BOHRIUM_DATA_DIR", t.TempDir())
	cfgMgr, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	tracker := &photonTracker{cfg: cfgMgr}

	assertIdentity := func(want string) {
		t.Helper()
		prof := tracker.activeDesktopProfile()
		if prof.Version != want {
			t.Fatalf("profile version = %q, want %q", prof.Version, want)
		}
		rs := wrapTraceSpansWithProfile(nil, prof).ResourceSpans[0].Resource
		for _, key := range []string{"service.version", "scix.app.version", "scix.app.build"} {
			if got := traceAttrValue(rs.Attributes, key); got != want {
				t.Fatalf("%s = %q, want %q", key, got, want)
			}
		}
		if got := traceAttrValue(rs.Attributes, "service.name"); got != "scix-local-agent" {
			t.Fatalf("service.name = %q", got)
		}
		scopes := wrapTraceSpansWithProfile(nil, prof).ResourceSpans[0].ScopeSpans
		if len(scopes) != 1 || scopes[0].Scope.Name != "scix.agent_trace" {
			t.Fatalf("scope = %+v", scopes)
		}
	}

	assertIdentity("0.11.0")

	if _, err := cfgMgr.Update(func(c *config.Config) error {
		c.DesktopVersion = "0.10.26"
		return nil
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	assertIdentity("0.10.26")

	if _, err := cfgMgr.Update(func(c *config.Config) error {
		c.DesktopVersion = "0.11.0"
		return nil
	}); err != nil {
		t.Fatalf("Update back: %v", err)
	}
	assertIdentity("0.11.0")
}
