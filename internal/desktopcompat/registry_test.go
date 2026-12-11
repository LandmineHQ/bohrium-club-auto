package desktopcompat

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestEmbeddedRegistryLoads(t *testing.T) {
	profiles := AllProfiles()
	if len(profiles) < 3 {
		t.Fatalf("expected at least three registered profiles, got %d", len(profiles))
	}
	if got := DefaultVersion(); got != "0.11.7" {
		t.Fatalf("DefaultVersion() = %q, want 0.11.7", got)
	}
	if got := DefaultProfile().Version; got != "0.11.7" {
		t.Fatalf("DefaultProfile().Version = %q, want 0.11.7", got)
	}
}

func TestSelectableProfilesDescending(t *testing.T) {
	selectable := SelectableProfiles()
	if len(selectable) < 3 {
		t.Fatalf("expected at least three selectable profiles, got %d", len(selectable))
	}
	for i := 1; i < len(selectable); i++ {
		if CompareVersions(selectable[i-1].Version, selectable[i].Version) <= 0 {
			t.Fatalf("selectable profiles are not newest-first: %q before %q",
				selectable[i-1].Version, selectable[i].Version)
		}
	}
	if selectable[0].Version != "0.11.7" || selectable[1].Version != "0.11.0" || selectable[2].Version != "0.10.26" {
		t.Fatalf("unexpected selectable order: %v, %v, %v", selectable[0].Version, selectable[1].Version, selectable[2].Version)
	}
	for _, p := range selectable {
		if p.Status != StatusVerified {
			t.Fatalf("profile %s is selectable with status %q", p.Version, p.Status)
		}
	}
}

func TestUnverifiedVersionsAreNeverSelectable(t *testing.T) {
	for _, version := range []string{"0.12.0", "9.9.9", "", "0.11", "latest"} {
		if IsSelectable(version) {
			t.Fatalf("IsSelectable(%q) = true, want false", version)
		}
		if _, ok := ResolveVerified(version); ok {
			t.Fatalf("ResolveVerified(%q) succeeded, want failure", version)
		}
		if got := ResolveOrDefault(version).Version; got != DefaultVersion() {
			t.Fatalf("ResolveOrDefault(%q) = %q, want default %q", version, got, DefaultVersion())
		}
	}
	if !IsSelectable("0.10.26") || !IsSelectable("0.11.0") || !IsSelectable("0.11.7") {
		t.Fatal("verified profiles must be selectable")
	}
}

func TestPreviousSelectable(t *testing.T) {
	prev, ok := PreviousSelectable("0.11.7")
	if !ok {
		t.Fatal("expected a previous selectable profile")
	}
	if prev.Version != "0.11.0" {
		t.Fatalf("PreviousSelectable(0.11.7) = %q, want 0.11.0", prev.Version)
	}
	prev, ok = PreviousSelectable("0.11.0")
	if !ok {
		t.Fatal("expected a previous selectable profile for 0.11.0")
	}
	if prev.Version != "0.10.26" {
		t.Fatalf("PreviousSelectable(0.11.0) = %q, want 0.10.26", prev.Version)
	}
	if _, ok := PreviousSelectable("0.10.26"); ok {
		t.Fatal("0.10.26 must not have a previous selectable profile")
	}
}

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"0.10.26", "0.11.0", -1},
		{"0.11.0", "0.11.1", -1},
		{"0.11.0", "0.11.0", 0},
		{"0.11.1", "0.11.0", 1},
		{"0.11.0-beta.1", "0.11.0", -1},
		{"0.11.0", "0.11.0-beta.1", 1},
		{"0.11.0-alpha.1", "0.11.0-beta.1", -1},
		{"0.11.0-beta.2", "0.11.0-beta.10", -1},
		{"0.9.9", "0.10.0", -1},
	}
	for _, tc := range cases {
		got := CompareVersions(tc.a, tc.b)
		if sign(got) != tc.want {
			t.Fatalf("CompareVersions(%q, %q) = %d, want sign %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func sign(v int) int {
	switch {
	case v < 0:
		return -1
	case v > 0:
		return 1
	default:
		return 0
	}
}

func TestParseSemVer(t *testing.T) {
	nums, pre, ok := ParseSemVer("v0.11.0")
	if !ok || nums != [3]int{0, 11, 0} || pre != "" {
		t.Fatalf("ParseSemVer(v0.11.0) = %v, %q, %v", nums, pre, ok)
	}
	if _, _, ok := ParseSemVer("0.11"); ok {
		t.Fatal("two-component version must be rejected")
	}
	if _, _, ok := ParseSemVer("x.y.z"); ok {
		t.Fatal("non-numeric version must be rejected")
	}
}

// TestVerifiedProfilesShareOneProtocol is the invariant the registry exists for:
// a routine release bump changes only the build identity, never the request
// surface. If this ever fails, the new profile genuinely needs its own protocol
// overrides and the caller should treat it as a contract change.
func TestVerifiedProfilesShareOneProtocol(t *testing.T) {
	for _, pair := range [][2]string{{"0.10.26", "0.11.0"}, {"0.11.0", "0.11.7"}} {
		from, ok := ResolveVerified(pair[0])
		if !ok {
			t.Fatalf("%s must be verified", pair[0])
		}
		to, ok := ResolveVerified(pair[1])
		if !ok {
			t.Fatalf("%s must be verified", pair[1])
		}
		diffs := DiffProfiles(from, to)
		want := map[string]bool{
			"version":                  true,
			"telemetry.serviceVersion": true,
			"telemetry.appVersion":     true,
			"telemetry.appBuild":       true,
		}
		if len(diffs) != len(want) {
			t.Fatalf("%s -> %s: expected only build-identity differences, got %d: %+v", pair[0], pair[1], len(diffs), diffs)
		}
		for _, d := range diffs {
			if !want[d.Path] {
				t.Fatalf("%s -> %s: unexpected protocol difference at %q: %q -> %q", pair[0], pair[1], d.Path, d.From, d.To)
			}
			delete(want, d.Path)
		}
		if len(want) != 0 {
			t.Fatalf("%s -> %s: missing expected differences: %v", pair[0], pair[1], want)
		}
	}
}

func TestDiffProfilesVersionFieldsCarryBuildIdentity(t *testing.T) {
	for _, pair := range [][2]string{{"0.10.26", "0.11.0"}, {"0.11.0", "0.11.7"}} {
		from := ResolveOrDefault(pair[0])
		to := ResolveOrDefault(pair[1])
		for _, d := range DiffProfiles(from, to) {
			switch d.Path {
			case "telemetry.serviceVersion", "telemetry.appVersion", "telemetry.appBuild":
				if d.From != pair[0] || d.To != pair[1] {
					t.Fatalf("%s = %q -> %q, want %s -> %s", d.Path, d.From, d.To, pair[0], pair[1])
				}
			}
		}
	}
}

func TestPipelineUsesProfileValues(t *testing.T) {
	prof := DefaultProfile()
	if got, want := prof.ModelsURL("https://example.test/llm"), "https://example.test/llm/models?tag=shrimp-brain-v2"; got != want {
		t.Fatalf("ModelsURL = %q, want %q", got, want)
	}
	if got, want := prof.LLMURL("https://example.test/llm", "/chat/completions"), "https://example.test/llm/chat/completions?tag=shrimp-brain-v2"; got != want {
		t.Fatalf("LLMURL = %q, want %q", got, want)
	}
	if got, want := prof.LLMURL("https://example.test/llm", "images/generations"), "https://example.test/llm/images/generations"; got != want {
		t.Fatalf("LLMURL(images) = %q, want %q", got, want)
	}
	if got, want := prof.BillingSessionsURL("https://www.test", "a,b"), "https://www.test/bohrapi/v1/sigma-search/api/v1/scix/llm/billing/sessions?rootRunIds=a,b"; got != want {
		t.Fatalf("BillingSessionsURL = %q, want %q", got, want)
	}
	if got, want := prof.FinishRoundURL("https://www.test"), "https://www.test/bohrapi/v1/sigma-search/api/v1/scix/llm/rounds/finish"; got != want {
		t.Fatalf("FinishRoundURL = %q, want %q", got, want)
	}
	if got, want := prof.SearchURL("https://www.test", "serper", "/search"), "https://www.test/bohrapi/v1/sigma-search/api/v1/scix/search/serper/search"; got != want {
		t.Fatalf("SearchURL = %q, want %q", got, want)
	}
	if got, want := prof.MirrorURL("https://agent.test", "/sessions/x/events"), "https://agent.test/api/v1/scix-local-mirror/sessions/x/events"; got != want {
		t.Fatalf("MirrorURL = %q, want %q", got, want)
	}
	if got, want := prof.TracesURL("https://agent.test"), "https://agent.test/api/v1/scix-local-traces"; got != want {
		t.Fatalf("TracesURL = %q, want %q", got, want)
	}
	if got, want := prof.PlatformDesktopReferer("https://platform.test"), "https://platform.test/login?business=Bohrium&channel=scix-desktop"; got != want {
		t.Fatalf("PlatformDesktopReferer = %q, want %q", got, want)
	}
	if got, want := prof.ReleasesURL("https://cdn.test"), "https://cdn.test/scix/desktop/prod/releases.json"; got != want {
		t.Fatalf("ReleasesURL = %q, want %q", got, want)
	}
	updater := prof.UpdaterURL("https://www.test")
	for _, want := range []string{
		"https://www.test/api/scix/updater/prod/latest.json?",
		"current_version=0.11.7",
		"target=windows",
		"arch=x86_64",
	} {
		if !strings.Contains(updater, want) {
			t.Fatalf("UpdaterURL = %q, missing %q", updater, want)
		}
	}
}

func TestOTLPResourceAttrs(t *testing.T) {
	prof := DefaultProfile()
	attrs := prof.OTLPResourceAttrs()
	if len(attrs) != 9 {
		t.Fatalf("expected 9 resource attributes, got %d", len(attrs))
	}
	wantKeys := []string{
		"service.name", "service.version", "service.namespace",
		"scix.app.version", "scix.app.build",
		"deployment.environment.name", "deployment.environment",
		"acs.arms.service.feature", "gen_ai.instrumentation.sdk.name",
	}
	for i, want := range wantKeys {
		if attrs[i].Key != want {
			t.Fatalf("attribute %d = %q, want %q", i, attrs[i].Key, want)
		}
	}
	if attrs[1].Value != "0.11.7" || attrs[3].Value != "0.11.7" || attrs[4].Value != "0.11.7" {
		t.Fatalf("version attributes = %q/%q/%q, want 0.11.7", attrs[1].Value, attrs[3].Value, attrs[4].Value)
	}
	name, version := prof.OTLPScope()
	if name != "scix.agent_trace" || version != "1" {
		t.Fatalf("OTLPScope = %q/%q", name, version)
	}
}

const minimalRegistry = `{
  "defaultVersion": "0.20.0",
  "base": {
    "protocol": {
      "loginChannel": "scix-desktop",
      "runtimeHeader": "x-scix-runtime",
      "runtimeValue": "scix_local",
      "executionHeader": "x-scix-execution",
      "executionVersion": 1,
      "executionScenario": "local_agent",
      "serviceExecutionHeader": "x-scix-service-execution",
      "mirrorRequestIdHeader": "X-Scix-Request-Id",
      "modelCatalogTag": "shrimp-brain-v2",
      "sigmaLlmPathPrefix": "/bohrapi/v1/sigma-search/api/v1/scix/llm",
      "sigmaSearchPathPrefix": "/bohrapi/v1/sigma-search/api/v1/scix/search",
      "membershipPathPrefix": "/bohrapi/v1/sigma-search/api/v1/scix/membership",
      "billingSessionsPath": "/bohrapi/v1/sigma-search/api/v1/scix/llm/billing/sessions",
      "finishRoundPath": "/bohrapi/v1/sigma-search/api/v1/scix/llm/rounds/finish",
      "mirrorPathPrefix": "/api/v1/scix-local-mirror",
      "tracesPath": "/api/v1/scix-local-traces",
      "billingMaxBatch": 20,
      "billingPlatformHeader": "X-Bohrium-Platform",
      "billingPlatformValue": "web",
      "defaultDesktopModel": "dspro-high",
      "desktopToolSet": "v1",
      "desktopPromptSet": "v1"
    },
    "telemetry": {
      "serviceName": "scix-local-agent",
      "serviceNamespace": "shrimp",
      "deploymentEnvironment": "prod",
      "serviceFeature": "genai_app",
      "instrumentationSdk": "loongsuite-genai-utils",
      "scopeName": "scix.agent_trace",
      "scopeVersion": "1"
    },
    "updater": {
      "endpointPath": "/api/scix/updater/prod/latest.json",
      "releasesPath": "/scix/desktop/prod/releases.json",
      "target": "windows",
      "arch": "x86_64"
    }
  },
  "profiles": [
    {"version": "0.19.0", "status": "verified"},
    {"version": "0.20.0", "status": "verified"}
  ]
}`

func TestLoadRegistryFromBytesDefaultsVersionFieldsToProfileVersion(t *testing.T) {
	reg, err := LoadRegistryFromBytes([]byte(minimalRegistry))
	if err != nil {
		t.Fatalf("LoadRegistryFromBytes: %v", err)
	}
	prof, ok := reg.ResolveVerified("0.20.0")
	if !ok {
		t.Fatal("0.20.0 must be selectable")
	}
	if prof.Telemetry.ServiceVersion != "0.20.0" || prof.Telemetry.AppVersion != "0.20.0" || prof.Telemetry.AppBuild != "0.20.0" {
		t.Fatalf("version fields did not default to the profile version: %+v", prof.Telemetry)
	}
	if prof.Label != "v0.20.0" {
		t.Fatalf("label = %q, want v0.20.0", prof.Label)
	}
	if reg.DefaultVersion() != "0.20.0" {
		t.Fatalf("default version = %q", reg.DefaultVersion())
	}
}

func TestLoadRegistryFromBytesMergesOverrides(t *testing.T) {
	raw := strings.Replace(minimalRegistry,
		`{"version": "0.20.0", "status": "verified"}`,
		`{"version": "0.20.0", "status": "verified", "protocol": {"modelCatalogTag": "shrimp-brain-v3", "executionVersion": 2}, "telemetry": {"appBuild": "build-42"}}`,
		1)
	reg, err := LoadRegistryFromBytes([]byte(raw))
	if err != nil {
		t.Fatalf("LoadRegistryFromBytes: %v", err)
	}
	prof, _ := reg.ResolveVerified("0.20.0")
	if prof.Protocol.ModelCatalogTag != "shrimp-brain-v3" {
		t.Fatalf("catalog tag override did not apply: %q", prof.Protocol.ModelCatalogTag)
	}
	if prof.Protocol.ExecutionVersion != 2 {
		t.Fatalf("execution version override did not apply: %d", prof.Protocol.ExecutionVersion)
	}
	if prof.Telemetry.AppBuild != "build-42" {
		t.Fatalf("app build override did not apply: %q", prof.Telemetry.AppBuild)
	}
	if prof.Telemetry.AppVersion != "0.20.0" {
		t.Fatalf("app version must inherit the profile version: %q", prof.Telemetry.AppVersion)
	}
	// The base layer must stay untouched for other profiles.
	older, _ := reg.ResolveVerified("0.19.0")
	if older.Protocol.ModelCatalogTag != "shrimp-brain-v2" {
		t.Fatalf("base layer was mutated by a profile override: %q", older.Protocol.ModelCatalogTag)
	}
	if got := prof.LLMURL("https://example.test", "responses"); !strings.Contains(got, "tag=shrimp-brain-v3") {
		t.Fatalf("LLMURL did not use the overridden tag: %q", got)
	}
}

func TestLoadRegistryRejectsInvalidDocuments(t *testing.T) {
	cases := map[string]struct {
		mutate func(string) string
	}{
		"invalid semver": {
			mutate: func(s string) string {
				return strings.Replace(s, `{"version": "0.19.0", "status": "verified"}`, `{"version": "0.19", "status": "verified"}`, 1)
			},
		},
		"duplicate version": {
			mutate: func(s string) string {
				return strings.Replace(s, `{"version": "0.19.0", "status": "verified"}`, `{"version": "0.20.0", "status": "verified"}`, 1)
			},
		},
		"default not verified": {
			mutate: func(s string) string {
				return strings.Replace(s, `{"version": "0.20.0", "status": "verified"}`, `{"version": "0.20.0", "status": "retired"}`, 1)
			},
		},
		"default missing": {
			mutate: func(s string) string {
				return strings.Replace(s, `"defaultVersion": "0.20.0"`, `"defaultVersion": "0.99.0"`, 1)
			},
		},
		"missing required field": {
			mutate: func(s string) string {
				return strings.Replace(s, `"modelCatalogTag": "shrimp-brain-v2",`, ``, 1)
			},
		},
		"unknown status": {
			mutate: func(s string) string {
				return strings.Replace(s, `{"version": "0.19.0", "status": "verified"}`, `{"version": "0.19.0", "status": "experimental"}`, 1)
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadRegistryFromBytes([]byte(tc.mutate(minimalRegistry))); err == nil {
				t.Fatal("expected the registry to be rejected")
			}
		})
	}
}

func TestProfileSummaryProjection(t *testing.T) {
	prof := DefaultProfile()
	summary := prof.Summary()
	if summary.Version != prof.Version || !summary.IsDefault || !summary.Selectable {
		t.Fatalf("unexpected summary: %+v", summary)
	}
	if summary.ModelCatalogTag != prof.Protocol.ModelCatalogTag {
		t.Fatalf("summary lost the catalog tag")
	}
	blob, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("marshal summary: %v", err)
	}
	for _, key := range []string{`"version"`, `"selectable"`, `"isDefault"`, `"modelCatalogTag"`, `"serviceVersion"`} {
		if !strings.Contains(string(blob), key) {
			t.Fatalf("summary JSON missing %s: %s", key, blob)
		}
	}
}
