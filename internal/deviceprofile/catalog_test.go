package deviceprofile

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

const catalogTestJSON = `{
  "timestamp": "2026-12-07T21:11:45.610Z",
  "versions": [
    {"version": "136.0.7103.9",   "revision": "1440600"},
    {"version": "136.0.7103.113", "revision": "1440670"},
    {"version": "135.0.7049.114", "revision": "1427262"},
    {"version": "135.0.7049.9",   "revision": "1427200"},
    {"version": "133.0.6835.0",   "revision": "1382105"},
    {"version": "132.0.6834.0",   "revision": "1380000"},
    {"version": "137.0.7151.0",   "revision": "1450000"},
    {"version": "136",            "revision": "bogus"},
    {"version": "136.0.7103",     "revision": "bogus"},
    {"version": "136.0.7103.x",   "revision": "bogus"},
    {"version": "136.0.7103.1.2", "revision": "bogus"}
  ]
}`

func TestParseCatalogKeepsNewestBuildPerMajorAndPlatform(t *testing.T) {
	catalog, err := ParseCatalog([]byte(catalogTestJSON))
	if err != nil {
		t.Fatalf("ParseCatalog: %v", err)
	}
	if catalog.Source != CatalogSourceOfficial {
		t.Fatalf("source = %q, want %q", catalog.Source, CatalogSourceOfficial)
	}
	if catalog.Timestamp != "2026-12-07T21:11:45.610Z" {
		t.Fatalf("timestamp = %q", catalog.Timestamp)
	}
	// 133, 135 and 136 are present in the fixture; 137 and 132 are out of range,
	// so the result is three majors times two platforms.
	if len(catalog.Options) != 6 {
		t.Fatalf("option count = %d, want 6 (%+v)", len(catalog.Options), catalog.Options)
	}
	// The newest 136 build must win by numeric comparison, not string order:
	// "136.0.7103.9" > "136.0.7103.113" lexicographically.
	for _, option := range catalog.Options {
		switch {
		case option.Major == 136 && option.Platform == PlatformWindows:
			if option.Version != "136.0.7103.113" || option.Revision != "1440670" {
				t.Fatalf("136/Windows option = %+v, want the numerically newest build", option)
			}
		case option.Major == 136 && option.Platform == PlatformMacOS:
			if option.Version != "136.0.7103.113" {
				t.Fatalf("136/macOS option = %+v", option)
			}
		case option.Major == 135:
			if option.Version != "135.0.7049.114" || option.Revision != "1427262" {
				t.Fatalf("135 option = %+v, want the numerically newest build", option)
			}
		case option.Major == 133:
			if option.Version != "133.0.6835.0" || option.Revision != "1382105" {
				t.Fatalf("133 option = %+v", option)
			}
		default:
			t.Fatalf("unexpected option %+v", option)
		}
		if option.UserAgent != mustUA(t, option.Major, option.Platform) {
			t.Fatalf("option UA = %q, want the reduced canonical UA", option.UserAgent)
		}
	}
}

func TestParseCatalogOrdersNewestMajorFirstAndWindowsBeforeMacOS(t *testing.T) {
	catalog, err := ParseCatalog([]byte(catalogTestJSON))
	if err != nil {
		t.Fatalf("ParseCatalog: %v", err)
	}
	want := []struct {
		major    int
		platform string
	}{
		{136, PlatformWindows},
		{136, PlatformMacOS},
		{135, PlatformWindows},
		{135, PlatformMacOS},
		{133, PlatformWindows},
		{133, PlatformMacOS},
	}
	for i, expected := range want {
		got := catalog.Options[i]
		if got.Major != expected.major || got.Platform != expected.platform {
			t.Fatalf("option[%d] = %d/%s, want %d/%s", i, got.Major, got.Platform, expected.major, expected.platform)
		}
	}
}

func TestParseCatalogNeverPutsTheBuildNumberInTheUserAgent(t *testing.T) {
	catalog, err := ParseCatalog([]byte(catalogTestJSON))
	if err != nil {
		t.Fatalf("ParseCatalog: %v", err)
	}
	for _, option := range catalog.Options {
		if strings.Contains(option.UserAgent, option.Version) && option.Version != "136.0.0.0" {
			// The full build number must never appear verbatim: a real Chrome
			// reports <major>.0.0.0 after UA reduction.
			t.Fatalf("UA %q carries the full CfT build %q", option.UserAgent, option.Version)
		}
		if !strings.Contains(option.UserAgent, "Chrome/"+strconv.Itoa(option.Major)+".0.0.0") {
			t.Fatalf("UA %q does not carry the reduced major version", option.UserAgent)
		}
	}
}

func TestParseCatalogRejectsDocumentWithoutSupportedVersion(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"empty object", `{}`},
		{"empty list", `{"timestamp":"t","versions":[]}`},
		{"only unsupported majors", `{"versions":[{"version":"120.0.1.2","revision":"1"},{"version":"140.0.1.2","revision":"2"}]}`},
		{"only malformed versions", `{"versions":[{"version":"136.0.7103","revision":"1"},{"version":"beta","revision":"2"}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseCatalog([]byte(tc.body)); err == nil {
				t.Fatal("catalog without a supported version was accepted")
			}
		})
	}
}

func TestParseCatalogRejectsMalformedJSON(t *testing.T) {
	if _, err := ParseCatalog([]byte(`{"versions":`)); err == nil {
		t.Fatal("malformed JSON was accepted")
	}
}

func TestFallbackCatalogUsesBuiltInPresetsOnly(t *testing.T) {
	catalog := FallbackCatalog()
	if catalog.Source != CatalogSourceFallback {
		t.Fatalf("source = %q, want %q", catalog.Source, CatalogSourceFallback)
	}
	if catalog.Timestamp != "" {
		t.Fatalf("fallback timestamp = %q, want empty", catalog.Timestamp)
	}
	if len(catalog.Options) != 2 {
		t.Fatalf("fallback option count = %d, want 2", len(catalog.Options))
	}
	seen := map[string]bool{}
	for _, option := range catalog.Options {
		if option.Revision != "" {
			t.Fatalf("fallback option invented a revision: %+v", option)
		}
		if option.Version != "136.0.0.0" {
			t.Fatalf("fallback version = %q, want the preset major", option.Version)
		}
		if err := (Profile{
			PresetID:     "fallback",
			ScreenWidth:  1920,
			ScreenHeight: 1080,
			MemoryGB:     8,
			UserAgent:    option.UserAgent,
		}).Validate(); err != nil {
			t.Fatalf("fallback UA is not accepted by profile validation: %v", err)
		}
		seen[option.Platform] = true
	}
	if !seen[PlatformWindows] || !seen[PlatformMacOS] {
		t.Fatalf("fallback platforms = %v, want Windows and macOS", seen)
	}
}

func TestCatalogContainsUserAgent(t *testing.T) {
	catalog, err := ParseCatalog([]byte(catalogTestJSON))
	if err != nil {
		t.Fatalf("ParseCatalog: %v", err)
	}
	win, err := CanonicalUserAgent(136, PlatformWindows)
	if err != nil {
		t.Fatal(err)
	}
	if !catalog.ContainsUserAgent(win) {
		t.Fatalf("catalog does not contain %q", win)
	}
	// The lookup tolerates surrounding whitespace so a console round trip through
	// a form field still matches; the stored profile is validated separately and
	// cannot keep the whitespace.
	if !catalog.ContainsUserAgent("  " + win + "  ") {
		t.Fatal("catalog did not trim surrounding whitespace")
	}
	// 134 is not listed in the fixture, so its canonical UA must be refused even
	// though its format is valid.
	unlisted, err := CanonicalUserAgent(134, PlatformWindows)
	if err != nil {
		t.Fatal(err)
	}
	if catalog.ContainsUserAgent(unlisted) {
		t.Fatalf("catalog matched %q, which the index does not list", unlisted)
	}
}

func TestCatalogCopyIsDeep(t *testing.T) {
	catalog, err := ParseCatalog([]byte(catalogTestJSON))
	if err != nil {
		t.Fatalf("ParseCatalog: %v", err)
	}
	clone := catalog.Copy()
	clone.Options[0].UserAgent = "mutated"
	if catalog.Options[0].UserAgent == "mutated" {
		t.Fatal("Copy shared the options slice with the original")
	}
}

func TestChromeVersionComparisonIsNumeric(t *testing.T) {
	newer, ok := ParseChromeVersion("136.0.7103.113")
	if !ok {
		t.Fatal("newest version did not parse")
	}
	older, ok := ParseChromeVersion("136.0.7103.9")
	if !ok {
		t.Fatal("older version did not parse")
	}
	if newer.Compare(older) <= 0 {
		t.Fatalf("%s must sort after %s numerically", newer, older)
	}
	if older.Compare(newer) >= 0 {
		t.Fatalf("comparison is not antisymmetric")
	}
	if newer.Compare(newer) != 0 {
		t.Fatal("a version must compare equal to itself")
	}
}

func TestParseChromeVersionRequiresFourNumericParts(t *testing.T) {
	for _, raw := range []string{"", "136", "136.0", "136.0.7103", "136.0.7103.x", "136.0.7103.1.2", "136.0.7103.-1", " 136.0.7103.113", "136.0.7103.113 "} {
		if _, ok := ParseChromeVersion(raw); ok {
			t.Fatalf("%q was accepted as a Chrome version", raw)
		}
	}
	if version, ok := ParseChromeVersion("133.0.6835.0"); !ok || version.String() != "133.0.6835.0" {
		t.Fatalf("valid version round trip = %+v ok=%v", version, ok)
	}
}

func TestValidateChromeVersionRejectsOutOfRangeMajor(t *testing.T) {
	if err := ValidateChromeVersion("136.0.7103.113"); err != nil {
		t.Fatalf("supported version rejected: %v", err)
	}
	if err := ValidateChromeVersion("132.0.6834.0"); err == nil {
		t.Fatal("major below the reviewed range was accepted")
	}
	if err := ValidateChromeVersion("137.0.7151.0"); err == nil {
		t.Fatal("major above the reviewed range was accepted")
	}
	if err := ValidateChromeVersion("136.0.7103"); err == nil {
		t.Fatal("three-part version was accepted")
	}
}

func TestCanonicalUserAgentMatchesRealReducedShape(t *testing.T) {
	win, err := CanonicalUserAgent(136, PlatformWindows)
	if err != nil {
		t.Fatal(err)
	}
	const wantWin = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36"
	if win != wantWin {
		t.Fatalf("Windows UA = %q", win)
	}
	mac, err := CanonicalUserAgent(136, PlatformMacOS)
	if err != nil {
		t.Fatal(err)
	}
	const wantMac = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36"
	if mac != wantMac {
		t.Fatalf("macOS UA = %q", mac)
	}
	if _, err := CanonicalUserAgent(136, "Linux"); err == nil {
		t.Fatal("unsupported platform was accepted")
	}
	if _, err := CanonicalUserAgent(120, PlatformWindows); err == nil {
		t.Fatal("out-of-range major was accepted")
	}
}

func TestSupportedChromeMajorsAreDescending(t *testing.T) {
	majors := SupportedChromeMajors()
	if len(majors) != maxSupportedChromeMajor-minSupportedChromeMajor+1 {
		t.Fatalf("majors = %v", majors)
	}
	for i := 1; i < len(majors); i++ {
		if majors[i] >= majors[i-1] {
			t.Fatalf("majors are not strictly descending: %v", majors)
		}
	}
	for _, major := range majors {
		if !IsSupportedChromeMajor(major) {
			t.Fatalf("major %d reported by SupportedChromeMajors is not accepted", major)
		}
	}
}

func TestCatalogJSONCarriesFullVersionWhileUARemainsReduced(t *testing.T) {
	catalog, err := ParseCatalog([]byte(catalogTestJSON))
	if err != nil {
		t.Fatalf("ParseCatalog: %v", err)
	}
	raw, err := json.Marshal(catalog.Options[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"version"`, `"revision"`, `"platform"`, `"major"`, `"userAgent"`} {
		if !strings.Contains(string(raw), field) {
			t.Fatalf("option JSON is missing %s: %s", field, raw)
		}
	}
}

// mustUA is a test helper that renders the canonical UA or fails the test.
func mustUA(t *testing.T, major int, platform string) string {
	t.Helper()
	ua, err := CanonicalUserAgent(major, platform)
	if err != nil {
		t.Fatalf("CanonicalUserAgent(%d, %s): %v", major, platform, err)
	}
	return ua
}
