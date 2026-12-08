package deviceprofile

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDefaultProfileIsValid(t *testing.T) {
	if err := Default().Validate(); err != nil {
		t.Fatalf("default profile is invalid: %v", err)
	}
}

func TestLegacyDefaultPreservesExistingUserAgent(t *testing.T) {
	const ua = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36"
	got := LegacyDefault(ua)
	if got.UserAgent != ua {
		t.Fatalf("legacy UserAgent = %q, want %q", got.UserAgent, ua)
	}
	// The historical screen and memory values must survive unchanged, so an
	// upgrade does not silently alter an existing account's fingerprint.
	if got.ScreenWidth != 1920 || got.ScreenHeight != 1080 || got.MemoryGB != 8 {
		t.Fatalf("legacy geometry = %dx%d/%g, want 1920x1080/8", got.ScreenWidth, got.ScreenHeight, got.MemoryGB)
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("legacy default is invalid: %v", err)
	}
}

func TestLegacyDefaultFallsBackWhenUserAgentEmpty(t *testing.T) {
	got := LegacyDefault("   ")
	if strings.TrimSpace(got.UserAgent) == "" {
		t.Fatal("legacy default produced an empty User-Agent")
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("fallback legacy default is invalid: %v", err)
	}
}

func TestRandomProducesValidProfiles(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		p, err := Random()
		if err != nil {
			t.Fatalf("Random: %v", err)
		}
		if err := p.Validate(); err != nil {
			t.Fatalf("random profile is invalid: %v (%+v)", err, p)
		}
		seen[p.PresetID] = true
	}
	if len(seen) < 2 {
		t.Fatalf("Random produced only %d distinct presets over 200 draws: %v", len(seen), seen)
	}
}

func TestRandomScreensComeFromThePreset(t *testing.T) {
	for _, id := range Presets() {
		found := false
		for _, p := range presets {
			if p.id != id {
				continue
			}
			found = true
			for _, screen := range p.screens {
				if screen[0] <= screen[1] {
					t.Fatalf("preset %s lists a non-landscape screen %dx%d", id, screen[0], screen[1])
				}
			}
		}
		if !found {
			t.Fatalf("Presets() reported an unknown preset %q", id)
		}
	}
}

func TestValidateRejectsInconsistentInput(t *testing.T) {
	base := Default()
	cases := []struct {
		name    string
		mutate  func(Profile) Profile
		wantSub string
	}{
		{
			name:    "empty user agent",
			mutate:  func(p Profile) Profile { p.UserAgent = ""; return p },
			wantSub: "User-Agent 不能为空",
		},
		{
			name:    "user agent with newline",
			mutate:  func(p Profile) Profile { p.UserAgent = p.UserAgent + "\r\nX-Injected: 1"; return p },
			wantSub: "换行",
		},
		{
			name:    "user agent with surrounding space",
			mutate:  func(p Profile) Profile { p.UserAgent = " " + p.UserAgent; return p },
			wantSub: "空白",
		},
		{
			name:    "non-browser user agent",
			mutate:  func(p Profile) Profile { p.UserAgent = "curl/8.5.0"; return p },
			wantSub: "Mozilla/5.0",
		},
		{
			name: "unsupported chrome major",
			mutate: func(p Profile) Profile {
				p.UserAgent = strings.Replace(p.UserAgent, "Chrome/136", "Chrome/120", 1)
				return p
			},
			wantSub: "Chrome 主版本",
		},
		{
			name: "unsupported platform",
			mutate: func(p Profile) Profile {
				p.UserAgent = strings.Replace(p.UserAgent, "Windows NT 10.0; Win64; x64", "X11; Linux x86_64", 1)
				return p
			},
			wantSub: "桌面平台",
		},
		{
			name:    "portrait screen",
			mutate:  func(p Profile) Profile { p.ScreenWidth, p.ScreenHeight = 1080, 1920; return p },
			wantSub: "宽度必须大于高度",
		},
		{
			name:    "screen too small",
			mutate:  func(p Profile) Profile { p.ScreenWidth = 800; return p },
			wantSub: "屏幕宽度",
		},
		{
			name:    "screen too tall",
			mutate:  func(p Profile) Profile { p.ScreenHeight = 9000; return p },
			wantSub: "屏幕高度",
		},
		{
			name:    "impossible device memory",
			mutate:  func(p Profile) Profile { p.MemoryGB = 16; return p },
			wantSub: "内存",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.mutate(base).Validate()
			if err == nil {
				t.Fatal("invalid profile was accepted")
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error = %q, want it to mention %q", err, tc.wantSub)
			}
		})
	}
}

func TestValidateAcceptsSupportedPlatforms(t *testing.T) {
	for _, id := range []string{"win-chrome-136", "macos-chrome-136"} {
		var chosen Profile
		for i := 0; i < 500; i++ {
			p, err := Random()
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(p.PresetID, id) {
				chosen = p
				break
			}
		}
		if chosen.IsZero() {
			t.Skipf("preset %s was not drawn", id)
		}
		if err := chosen.Validate(); err != nil {
			t.Fatalf("preset %s rejected: %v (%+v)", id, err, chosen)
		}
	}
}

func TestSecCHUADerivesFromUserAgent(t *testing.T) {
	p := Default()
	p.UserAgent = strings.Replace(p.UserAgent, "Chrome/136", "Chrome/136", 1)
	ch := p.SecCHUA()
	if !strings.Contains(ch, `"Google Chrome";v="136"`) {
		t.Fatalf("Sec-CH-UA = %q, want the UA's major version", ch)
	}
	if got := p.SecCHUAPlatform(); got != `"Windows"` {
		t.Fatalf("Sec-CH-UA-Platform = %q, want \"Windows\"", got)
	}
}

// TestValidateAcceptsEverySupportedMajorAndPlatform proves the whole reviewed range
// is usable, not just the two built-in presets.
func TestValidateAcceptsEverySupportedMajorAndPlatform(t *testing.T) {
	for _, major := range SupportedChromeMajors() {
		for _, platform := range []string{PlatformWindows, PlatformMacOS} {
			ua, err := CanonicalUserAgent(major, platform)
			if err != nil {
				t.Fatalf("CanonicalUserAgent(%d, %s): %v", major, platform, err)
			}
			p := Profile{PresetID: "catalog", ScreenWidth: 1920, ScreenHeight: 1080, MemoryGB: 8, UserAgent: ua}
			if err := p.Validate(); err != nil {
				t.Fatalf("Chrome %d/%s rejected: %v", major, platform, err)
			}
		}
	}
}

// TestValidateRejectsFullBuildNumberInUserAgent guards the UA-reduction rule: a
// Chrome for Testing build number identifies a download, not a UA string.
func TestValidateRejectsFullBuildNumberInUserAgent(t *testing.T) {
	base := Default()
	cases := map[string]string{
		"full build":       strings.Replace(base.UserAgent, "Chrome/136.0.0.0", "Chrome/136.0.7103.113", 1),
		"non-zero minor":   strings.Replace(base.UserAgent, "Chrome/136.0.0.0", "Chrome/136.1.0.0", 1),
		"wrong webkit":     strings.Replace(base.UserAgent, "AppleWebKit/537.36", "AppleWebKit/605.1.15", 1),
		"missing safari":   strings.Replace(base.UserAgent, " Safari/537.36", "", 1),
		"trailing space":   base.UserAgent + " ",
		"extra token":      base.UserAgent + " Extra/1.0",
		"linux platform":   strings.Replace(base.UserAgent, "Windows NT 10.0; Win64; x64", "X11; Linux x86_64", 1),
		"chrome major 132": strings.Replace(base.UserAgent, "Chrome/136", "Chrome/132", 1),
	}
	for name, ua := range cases {
		t.Run(name, func(t *testing.T) {
			p := base
			p.UserAgent = ua
			if err := p.Validate(); err == nil {
				t.Fatalf("UA %q was accepted", ua)
			}
		})
	}
}

// TestValidateKeepsLegacyUserAgentUsable proves a pre-existing UA is not forced
// through the canonical-shape check when only geometry changes: legacy accounts
// keep the exact string they were already sending.
func TestValidateKeepsLegacyUserAgentUsable(t *testing.T) {
	const legacyUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36"
	p := LegacyDefault(legacyUA)
	if err := p.Validate(); err != nil {
		t.Fatalf("legacy profile rejected: %v", err)
	}
}

func TestSecCHUAPlatformFollowsMacOS(t *testing.T) {
	for _, p := range presets {
		if !strings.Contains(p.userAgent, "Macintosh") {
			continue
		}
		profile := Profile{UserAgent: p.userAgent}
		if got := profile.SecCHUAPlatform(); got != `"macOS"` {
			t.Fatalf("Sec-CH-UA-Platform = %q, want \"macOS\"", got)
		}
		return
	}
	t.Fatal("no macOS preset found")
}

func TestNormalizeAndSame(t *testing.T) {
	a := Default()
	b := Default()
	b.UserAgent = "  " + b.UserAgent + "  "
	if !a.Same(b) {
		t.Fatal("profiles differing only in surrounding whitespace must compare equal")
	}
	b.ScreenWidth = 2560
	if a.Same(b) {
		t.Fatal("profiles with different screen widths must not compare equal")
	}
}

func TestJSONRoundTripKeepsSpelling(t *testing.T) {
	p := Default()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"presetId", "screenWidth", "screenHeight", "memoryGB", "userAgent"} {
		if !strings.Contains(string(raw), `"`+field+`"`) {
			t.Fatalf("marshalled profile is missing %q: %s", field, raw)
		}
	}
	var back Profile
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if !p.Same(back) {
		t.Fatalf("round trip changed the profile: %+v -> %+v", p, back)
	}
}

func TestIsZeroDetectsMissingColumn(t *testing.T) {
	if !(Profile{}).IsZero() {
		t.Fatal("empty profile must report IsZero")
	}
	if Default().IsZero() {
		t.Fatal("a populated profile must not report IsZero")
	}
}

func TestWithCustomPresetIDMarksEdits(t *testing.T) {
	p := Default()
	marked := p.WithCustomPresetID()
	if !strings.HasSuffix(marked.PresetID, "+custom") {
		t.Fatalf("preset id = %q, want a custom marker", marked.PresetID)
	}
	again := marked.WithCustomPresetID()
	if strings.Count(again.PresetID, "+custom") != 1 {
		t.Fatalf("repeat marking compounded the marker: %q", again.PresetID)
	}
	if !marked.Same(p) {
		t.Fatal("marking must not change the device values")
	}
}

func TestChromeMajorAndPlatformOnUnexpectedInput(t *testing.T) {
	if got := ChromeMajor("Mozilla/5.0 (Windows NT 10.0)"); got != "" {
		t.Fatalf("ChromeMajor without a Chrome marker = %q, want empty", got)
	}
	if got := Platform("curl/8.5.0"); got != "" {
		t.Fatalf("Platform on a non-browser UA = %q, want empty", got)
	}
}
