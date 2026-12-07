// Package desktopcompat centralizes the Bohrium desktop client's version
// identifiers and protocol surface.
//
// The desktop client's cloud contract has been stable across releases while its
// build identity changes on every release. Instead of scattering version strings
// across request builders, each verified client build becomes a data entry in
// data/profiles.json: a shared "base" layer holds everything the client sends,
// and a profile only records the fields that differ from that base. Selecting a
// profile in settings therefore changes the emitted identifiers without touching
// any call site.
package desktopcompat

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// ProfileStatus marks whether a client build has been verified against this
// repository's request surface. Only verified profiles may be selected.
const (
	StatusVerified = "verified"
	StatusRetired  = "retired"
)

// ProtocolSpec is the request surface the desktop client speaks: header names,
// channel identifiers, catalog tag, and the path prefixes of the native SciX
// endpoints. These paths are appended to the configured base URLs, so a profile
// never hardcodes a host.
type ProtocolSpec struct {
	LoginChannel string `json:"loginChannel"`

	RuntimeHeader string `json:"runtimeHeader"`
	RuntimeValue  string `json:"runtimeValue"`

	ExecutionHeader   string `json:"executionHeader"`
	ExecutionVersion  int    `json:"executionVersion"`
	ExecutionScenario string `json:"executionScenario"`

	ServiceExecutionHeader string `json:"serviceExecutionHeader"`
	MirrorRequestIDHeader  string `json:"mirrorRequestIdHeader"`

	ModelCatalogTag string `json:"modelCatalogTag"`

	SigmaLLMPathPrefix    string `json:"sigmaLlmPathPrefix"`
	SigmaSearchPathPrefix string `json:"sigmaSearchPathPrefix"`
	MembershipPathPrefix  string `json:"membershipPathPrefix"`
	BillingSessionsPath   string `json:"billingSessionsPath"`
	FinishRoundPath       string `json:"finishRoundPath"`
	MirrorPathPrefix      string `json:"mirrorPathPrefix"`
	TracesPath            string `json:"tracesPath"`
	BillingMaxBatch       int    `json:"billingMaxBatch"`
	BillingPlatformHeader string `json:"billingPlatformHeader"`
	BillingPlatformValue  string `json:"billingPlatformValue"`
	DefaultDesktopModel   string `json:"defaultDesktopModel"`
	DesktopToolSet        string `json:"desktopToolSet"`
	DesktopPromptSet      string `json:"desktopPromptSet"`
}

// TelemetrySpec is the OTLP resource identity the desktop host reports. The
// three version fields default to the profile's own version so a plain release
// bump needs no telemetry edit; a release that reports a different build label
// can still override them individually.
type TelemetrySpec struct {
	ServiceName           string `json:"serviceName"`
	ServiceVersion        string `json:"serviceVersion"`
	ServiceNamespace      string `json:"serviceNamespace"`
	AppVersion            string `json:"appVersion"`
	AppBuild              string `json:"appBuild"`
	DeploymentEnvironment string `json:"deploymentEnvironment"`
	ServiceFeature        string `json:"serviceFeature"`
	InstrumentationSDK    string `json:"instrumentationSdk"`
	ScopeName             string `json:"scopeName"`
	ScopeVersion          string `json:"scopeVersion"`
}

// UpdaterSpec describes how the desktop client asks for its own updates. It is
// used only by the read-only update probe; no download or install path exists.
type UpdaterSpec struct {
	EndpointPath string `json:"endpointPath"`
	ReleasesPath string `json:"releasesPath"`
	Target       string `json:"target"`
	Arch         string `json:"arch"`
}

// Profile is one verified desktop client build.
type Profile struct {
	Version   string        `json:"version"`
	Label     string        `json:"label"`
	Status    string        `json:"status"`
	Notes     string        `json:"notes,omitempty"`
	Protocol  ProtocolSpec  `json:"protocol"`
	Telemetry TelemetrySpec `json:"telemetry"`
	Updater   UpdaterSpec   `json:"updater"`
}

// Selectable reports whether an operator may choose this profile. Retired
// profiles stay in the registry for reference but cannot be activated.
func (p Profile) Selectable() bool {
	return p.Status == StatusVerified
}

// IsDefault reports whether this profile is the registry default.
func (p Profile) IsDefault() bool {
	return p.Version == DefaultVersion()
}

// ProfileSummary is the projection served to the console and the CLI. It
// deliberately omits nothing an operator needs to compare two profiles.
type ProfileSummary struct {
	Version         string `json:"version"`
	Label           string `json:"label"`
	Status          string `json:"status"`
	Notes           string `json:"notes,omitempty"`
	Selectable      bool   `json:"selectable"`
	IsDefault       bool   `json:"isDefault"`
	ModelCatalogTag string `json:"modelCatalogTag"`
	RuntimeHeader   string `json:"runtimeHeader"`
	RuntimeValue    string `json:"runtimeValue"`
	LoginChannel    string `json:"loginChannel"`
	ServiceVersion  string `json:"serviceVersion"`
}

// Summary projects a profile for the console.
func (p Profile) Summary() ProfileSummary {
	return ProfileSummary{
		Version:         p.Version,
		Label:           p.Label,
		Status:          p.Status,
		Notes:           p.Notes,
		Selectable:      p.Selectable(),
		IsDefault:       p.IsDefault(),
		ModelCatalogTag: p.Protocol.ModelCatalogTag,
		RuntimeHeader:   p.Protocol.RuntimeHeader,
		RuntimeValue:    p.Protocol.RuntimeValue,
		LoginChannel:    p.Protocol.LoginChannel,
		ServiceVersion:  p.Telemetry.ServiceVersion,
	}
}

// ResourceAttr is one OTLP resource attribute.
type ResourceAttr struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// FieldDiff is one differing field between two profiles. Path uses dotted
// notation into the profile JSON so a maintainer can locate it directly.
type FieldDiff struct {
	Path string `json:"path"`
	From string `json:"from"`
	To   string `json:"to"`
}

// NormalizeVersion canonicalises a version string as it arrives from upstream:
// surrounding whitespace is removed and a single leading "v" or "V" is dropped,
// so "v0.12.0" and "0.12.0" resolve to the same profile. The registry stores
// bare MAJOR.MINOR.PATCH strings, and every display site adds its own "v".
func NormalizeVersion(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if s[0] == 'v' || s[0] == 'V' {
		return strings.TrimSpace(s[1:])
	}
	return s
}

// ParseSemVer splits a plain MAJOR.MINOR.PATCH string, returning the numeric
// triple and the pre-release suffix (empty for a release).
func ParseSemVer(raw string) (nums [3]int, prerelease string, ok bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nums, "", false
	}
	// A leading "v" is tolerated so a label can be passed by mistake.
	s = strings.TrimPrefix(strings.TrimPrefix(s, "v"), "V")
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		s = s[:idx]
	}
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		prerelease = s[idx+1:]
		s = s[:idx]
		if prerelease == "" {
			return nums, "", false
		}
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return nums, "", false
	}
	for i, part := range parts {
		if part == "" {
			return nums, "", false
		}
		for _, r := range part {
			if r < '0' || r > '9' {
				return nums, "", false
			}
		}
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return nums, "", false
		}
		nums[i] = n
	}
	return nums, prerelease, true
}

// CompareVersions orders two version strings: negative when a < b, positive when
// a > b, and zero when equal. A pre-release sorts before its release, and
// pre-release identifiers compare field by field with numeric fields ordered
// numerically, per semantic versioning.
func CompareVersions(a, b string) int {
	an, ap, aok := ParseSemVer(a)
	bn, bp, bok := ParseSemVer(b)
	switch {
	case !aok && !bok:
		return strings.Compare(strings.TrimSpace(a), strings.TrimSpace(b))
	case !aok:
		return -1
	case !bok:
		return 1
	}
	for i := 0; i < 3; i++ {
		if an[i] != bn[i] {
			if an[i] < bn[i] {
				return -1
			}
			return 1
		}
	}
	if ap == bp {
		return 0
	}
	if ap == "" {
		return 1
	}
	if bp == "" {
		return -1
	}
	return comparePrerelease(ap, bp)
}

func comparePrerelease(a, b string) int {
	aParts := strings.Split(a, ".")
	bParts := strings.Split(b, ".")
	for i := 0; i < len(aParts) && i < len(bParts); i++ {
		ap, bp := aParts[i], bParts[i]
		an, aErr := strconv.Atoi(ap)
		bn, bErr := strconv.Atoi(bp)
		switch {
		case aErr == nil && bErr == nil:
			if an != bn {
				if an < bn {
					return -1
				}
				return 1
			}
		case aErr == nil:
			// Numeric identifiers always have lower precedence than alphanumeric.
			return -1
		case bErr == nil:
			return 1
		default:
			if c := strings.Compare(ap, bp); c != 0 {
				return c
			}
		}
	}
	switch {
	case len(aParts) < len(bParts):
		return -1
	case len(aParts) > len(bParts):
		return 1
	}
	return 0
}

// DiffProfiles lists every field that differs between two profiles, in a stable
// order. A release that only changes its build identity yields four entries:
// version, telemetry.serviceVersion, telemetry.appVersion, telemetry.appBuild.
func DiffProfiles(from, to Profile) []FieldDiff {
	var out []FieldDiff
	add := func(path, a, b string) {
		if a != b {
			out = append(out, FieldDiff{Path: path, From: a, To: b})
		}
	}
	addInt := func(path string, a, b int) {
		if a != b {
			out = append(out, FieldDiff{Path: path, From: strconv.Itoa(a), To: strconv.Itoa(b)})
		}
	}

	add("version", from.Version, to.Version)

	add("protocol.loginChannel", from.Protocol.LoginChannel, to.Protocol.LoginChannel)
	add("protocol.runtimeHeader", from.Protocol.RuntimeHeader, to.Protocol.RuntimeHeader)
	add("protocol.runtimeValue", from.Protocol.RuntimeValue, to.Protocol.RuntimeValue)
	add("protocol.executionHeader", from.Protocol.ExecutionHeader, to.Protocol.ExecutionHeader)
	addInt("protocol.executionVersion", from.Protocol.ExecutionVersion, to.Protocol.ExecutionVersion)
	add("protocol.executionScenario", from.Protocol.ExecutionScenario, to.Protocol.ExecutionScenario)
	add("protocol.serviceExecutionHeader", from.Protocol.ServiceExecutionHeader, to.Protocol.ServiceExecutionHeader)
	add("protocol.mirrorRequestIdHeader", from.Protocol.MirrorRequestIDHeader, to.Protocol.MirrorRequestIDHeader)
	add("protocol.modelCatalogTag", from.Protocol.ModelCatalogTag, to.Protocol.ModelCatalogTag)
	add("protocol.sigmaLlmPathPrefix", from.Protocol.SigmaLLMPathPrefix, to.Protocol.SigmaLLMPathPrefix)
	add("protocol.sigmaSearchPathPrefix", from.Protocol.SigmaSearchPathPrefix, to.Protocol.SigmaSearchPathPrefix)
	add("protocol.membershipPathPrefix", from.Protocol.MembershipPathPrefix, to.Protocol.MembershipPathPrefix)
	add("protocol.billingSessionsPath", from.Protocol.BillingSessionsPath, to.Protocol.BillingSessionsPath)
	add("protocol.finishRoundPath", from.Protocol.FinishRoundPath, to.Protocol.FinishRoundPath)
	add("protocol.mirrorPathPrefix", from.Protocol.MirrorPathPrefix, to.Protocol.MirrorPathPrefix)
	add("protocol.tracesPath", from.Protocol.TracesPath, to.Protocol.TracesPath)
	addInt("protocol.billingMaxBatch", from.Protocol.BillingMaxBatch, to.Protocol.BillingMaxBatch)
	add("protocol.billingPlatformHeader", from.Protocol.BillingPlatformHeader, to.Protocol.BillingPlatformHeader)
	add("protocol.billingPlatformValue", from.Protocol.BillingPlatformValue, to.Protocol.BillingPlatformValue)
	add("protocol.defaultDesktopModel", from.Protocol.DefaultDesktopModel, to.Protocol.DefaultDesktopModel)
	add("protocol.desktopToolSet", from.Protocol.DesktopToolSet, to.Protocol.DesktopToolSet)
	add("protocol.desktopPromptSet", from.Protocol.DesktopPromptSet, to.Protocol.DesktopPromptSet)

	add("telemetry.serviceName", from.Telemetry.ServiceName, to.Telemetry.ServiceName)
	add("telemetry.serviceVersion", from.Telemetry.ServiceVersion, to.Telemetry.ServiceVersion)
	add("telemetry.serviceNamespace", from.Telemetry.ServiceNamespace, to.Telemetry.ServiceNamespace)
	add("telemetry.appVersion", from.Telemetry.AppVersion, to.Telemetry.AppVersion)
	add("telemetry.appBuild", from.Telemetry.AppBuild, to.Telemetry.AppBuild)
	add("telemetry.deploymentEnvironment", from.Telemetry.DeploymentEnvironment, to.Telemetry.DeploymentEnvironment)
	add("telemetry.serviceFeature", from.Telemetry.ServiceFeature, to.Telemetry.ServiceFeature)
	add("telemetry.instrumentationSdk", from.Telemetry.InstrumentationSDK, to.Telemetry.InstrumentationSDK)
	add("telemetry.scopeName", from.Telemetry.ScopeName, to.Telemetry.ScopeName)
	add("telemetry.scopeVersion", from.Telemetry.ScopeVersion, to.Telemetry.ScopeVersion)

	add("updater.endpointPath", from.Updater.EndpointPath, to.Updater.EndpointPath)
	add("updater.releasesPath", from.Updater.ReleasesPath, to.Updater.ReleasesPath)
	add("updater.target", from.Updater.Target, to.Updater.Target)
	add("updater.arch", from.Updater.Arch, to.Updater.Arch)

	sort.SliceStable(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// validateProfile checks a merged profile for the fields a request builder
// depends on. A missing value here would silently emit a malformed request, so
// the registry refuses to load instead.
func validateProfile(p Profile) error {
	if _, _, ok := ParseSemVer(p.Version); !ok {
		return fmt.Errorf("profile %q: version is not a MAJOR.MINOR.PATCH string", p.Version)
	}
	if p.Status != StatusVerified && p.Status != StatusRetired {
		return fmt.Errorf("profile %s: unknown status %q", p.Version, p.Status)
	}
	if strings.TrimSpace(p.Label) == "" {
		return fmt.Errorf("profile %s: label is required", p.Version)
	}
	requiredProtocol := map[string]string{
		"loginChannel":           p.Protocol.LoginChannel,
		"runtimeHeader":          p.Protocol.RuntimeHeader,
		"runtimeValue":           p.Protocol.RuntimeValue,
		"executionHeader":        p.Protocol.ExecutionHeader,
		"executionScenario":      p.Protocol.ExecutionScenario,
		"serviceExecutionHeader": p.Protocol.ServiceExecutionHeader,
		"mirrorRequestIdHeader":  p.Protocol.MirrorRequestIDHeader,
		"modelCatalogTag":        p.Protocol.ModelCatalogTag,
		"sigmaLlmPathPrefix":     p.Protocol.SigmaLLMPathPrefix,
		"sigmaSearchPathPrefix":  p.Protocol.SigmaSearchPathPrefix,
		"membershipPathPrefix":   p.Protocol.MembershipPathPrefix,
		"billingSessionsPath":    p.Protocol.BillingSessionsPath,
		"finishRoundPath":        p.Protocol.FinishRoundPath,
		"mirrorPathPrefix":       p.Protocol.MirrorPathPrefix,
		"tracesPath":             p.Protocol.TracesPath,
		"billingPlatformHeader":  p.Protocol.BillingPlatformHeader,
		"billingPlatformValue":   p.Protocol.BillingPlatformValue,
		"defaultDesktopModel":    p.Protocol.DefaultDesktopModel,
	}
	for name, value := range requiredProtocol {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("profile %s: protocol.%s is required", p.Version, name)
		}
	}
	if p.Protocol.ExecutionVersion < 1 {
		return fmt.Errorf("profile %s: protocol.executionVersion must be >= 1", p.Version)
	}
	if p.Protocol.BillingMaxBatch < 1 {
		return fmt.Errorf("profile %s: protocol.billingMaxBatch must be >= 1", p.Version)
	}
	requiredTelemetry := map[string]string{
		"serviceName":           p.Telemetry.ServiceName,
		"serviceVersion":        p.Telemetry.ServiceVersion,
		"serviceNamespace":      p.Telemetry.ServiceNamespace,
		"appVersion":            p.Telemetry.AppVersion,
		"appBuild":              p.Telemetry.AppBuild,
		"deploymentEnvironment": p.Telemetry.DeploymentEnvironment,
		"serviceFeature":        p.Telemetry.ServiceFeature,
		"instrumentationSdk":    p.Telemetry.InstrumentationSDK,
		"scopeName":             p.Telemetry.ScopeName,
		"scopeVersion":          p.Telemetry.ScopeVersion,
	}
	for name, value := range requiredTelemetry {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("profile %s: telemetry.%s is required", p.Version, name)
		}
	}
	requiredUpdater := map[string]string{
		"endpointPath": p.Updater.EndpointPath,
		"releasesPath": p.Updater.ReleasesPath,
		"target":       p.Updater.Target,
		"arch":         p.Updater.Arch,
	}
	for name, value := range requiredUpdater {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("profile %s: updater.%s is required", p.Version, name)
		}
	}
	return nil
}
