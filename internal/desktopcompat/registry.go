package desktopcompat

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
)

//go:embed data/profiles.json
var embeddedProfiles []byte

// Registry is the merged, validated set of desktop client profiles.
type Registry struct {
	defaultVersion string
	profiles       []Profile
	byVersion      map[string]Profile
}

// rawLayer and rawProfile use pointer fields so an omitted key inherits the
// base layer while an explicit zero value (e.g. false, 0, "") can still be
// expressed. Without pointers a profile could never clear an inherited value.
type rawLayer struct {
	Protocol  *rawProtocol  `json:"protocol"`
	Telemetry *rawTelemetry `json:"telemetry"`
	Updater   *rawUpdater   `json:"updater"`
}

type rawProfile struct {
	Version   string        `json:"version"`
	Label     *string       `json:"label"`
	Status    *string       `json:"status"`
	Notes     *string       `json:"notes"`
	Protocol  *rawProtocol  `json:"protocol"`
	Telemetry *rawTelemetry `json:"telemetry"`
	Updater   *rawUpdater   `json:"updater"`
}

type rawDocument struct {
	DefaultVersion string       `json:"defaultVersion"`
	Base           rawLayer     `json:"base"`
	Profiles       []rawProfile `json:"profiles"`
}

type rawProtocol struct {
	LoginChannel           *string `json:"loginChannel"`
	RuntimeHeader          *string `json:"runtimeHeader"`
	RuntimeValue           *string `json:"runtimeValue"`
	ExecutionHeader        *string `json:"executionHeader"`
	ExecutionVersion       *int    `json:"executionVersion"`
	ExecutionScenario      *string `json:"executionScenario"`
	ServiceExecutionHeader *string `json:"serviceExecutionHeader"`
	MirrorRequestIDHeader  *string `json:"mirrorRequestIdHeader"`
	ModelCatalogTag        *string `json:"modelCatalogTag"`
	SigmaLLMPathPrefix     *string `json:"sigmaLlmPathPrefix"`
	SigmaSearchPathPrefix  *string `json:"sigmaSearchPathPrefix"`
	MembershipPathPrefix   *string `json:"membershipPathPrefix"`
	BillingSessionsPath    *string `json:"billingSessionsPath"`
	FinishRoundPath        *string `json:"finishRoundPath"`
	MirrorPathPrefix       *string `json:"mirrorPathPrefix"`
	TracesPath             *string `json:"tracesPath"`
	BillingMaxBatch        *int    `json:"billingMaxBatch"`
	BillingPlatformHeader  *string `json:"billingPlatformHeader"`
	BillingPlatformValue   *string `json:"billingPlatformValue"`
	DefaultDesktopModel    *string `json:"defaultDesktopModel"`
	DesktopToolSet         *string `json:"desktopToolSet"`
	DesktopPromptSet       *string `json:"desktopPromptSet"`
}

type rawTelemetry struct {
	ServiceName           *string `json:"serviceName"`
	ServiceVersion        *string `json:"serviceVersion"`
	ServiceNamespace      *string `json:"serviceNamespace"`
	AppVersion            *string `json:"appVersion"`
	AppBuild              *string `json:"appBuild"`
	DeploymentEnvironment *string `json:"deploymentEnvironment"`
	ServiceFeature        *string `json:"serviceFeature"`
	InstrumentationSDK    *string `json:"instrumentationSdk"`
	ScopeName             *string `json:"scopeName"`
	ScopeVersion          *string `json:"scopeVersion"`
}

type rawUpdater struct {
	EndpointPath *string `json:"endpointPath"`
	ReleasesPath *string `json:"releasesPath"`
	Target       *string `json:"target"`
	Arch         *string `json:"arch"`
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func intOr(p *int, fallback int) int {
	if p == nil {
		return fallback
	}
	return *p
}

// overlayProtocol copies every present field onto dst.
func overlayProtocol(dst *ProtocolSpec, src *rawProtocol) {
	if src == nil {
		return
	}
	set := func(target *string, value *string) {
		if value != nil {
			*target = *value
		}
	}
	set(&dst.LoginChannel, src.LoginChannel)
	set(&dst.RuntimeHeader, src.RuntimeHeader)
	set(&dst.RuntimeValue, src.RuntimeValue)
	set(&dst.ExecutionHeader, src.ExecutionHeader)
	if src.ExecutionVersion != nil {
		dst.ExecutionVersion = *src.ExecutionVersion
	}
	set(&dst.ExecutionScenario, src.ExecutionScenario)
	set(&dst.ServiceExecutionHeader, src.ServiceExecutionHeader)
	set(&dst.MirrorRequestIDHeader, src.MirrorRequestIDHeader)
	set(&dst.ModelCatalogTag, src.ModelCatalogTag)
	set(&dst.SigmaLLMPathPrefix, src.SigmaLLMPathPrefix)
	set(&dst.SigmaSearchPathPrefix, src.SigmaSearchPathPrefix)
	set(&dst.MembershipPathPrefix, src.MembershipPathPrefix)
	set(&dst.BillingSessionsPath, src.BillingSessionsPath)
	set(&dst.FinishRoundPath, src.FinishRoundPath)
	set(&dst.MirrorPathPrefix, src.MirrorPathPrefix)
	set(&dst.TracesPath, src.TracesPath)
	if src.BillingMaxBatch != nil {
		dst.BillingMaxBatch = *src.BillingMaxBatch
	}
	set(&dst.BillingPlatformHeader, src.BillingPlatformHeader)
	set(&dst.BillingPlatformValue, src.BillingPlatformValue)
	set(&dst.DefaultDesktopModel, src.DefaultDesktopModel)
	set(&dst.DesktopToolSet, src.DesktopToolSet)
	set(&dst.DesktopPromptSet, src.DesktopPromptSet)
}

func overlayTelemetry(dst *TelemetrySpec, src *rawTelemetry) {
	if src == nil {
		return
	}
	set := func(target *string, value *string) {
		if value != nil {
			*target = *value
		}
	}
	set(&dst.ServiceName, src.ServiceName)
	set(&dst.ServiceVersion, src.ServiceVersion)
	set(&dst.ServiceNamespace, src.ServiceNamespace)
	set(&dst.AppVersion, src.AppVersion)
	set(&dst.AppBuild, src.AppBuild)
	set(&dst.DeploymentEnvironment, src.DeploymentEnvironment)
	set(&dst.ServiceFeature, src.ServiceFeature)
	set(&dst.InstrumentationSDK, src.InstrumentationSDK)
	set(&dst.ScopeName, src.ScopeName)
	set(&dst.ScopeVersion, src.ScopeVersion)
}

func overlayUpdater(dst *UpdaterSpec, src *rawUpdater) {
	if src == nil {
		return
	}
	set := func(target *string, value *string) {
		if value != nil {
			*target = *value
		}
	}
	set(&dst.EndpointPath, src.EndpointPath)
	set(&dst.ReleasesPath, src.ReleasesPath)
	set(&dst.Target, src.Target)
	set(&dst.Arch, src.Arch)
}

// LoadRegistryFromBytes parses and validates a registry document. The embedded
// registry is loaded through this function at init time, so a malformed data
// file fails the same way in tests as in production.
func LoadRegistryFromBytes(raw []byte) (*Registry, error) {
	var doc rawDocument
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("parse desktop profiles: %w", err)
	}

	base := Profile{}
	overlayProtocol(&base.Protocol, doc.Base.Protocol)
	overlayTelemetry(&base.Telemetry, doc.Base.Telemetry)
	overlayUpdater(&base.Updater, doc.Base.Updater)

	if len(doc.Profiles) == 0 {
		return nil, fmt.Errorf("desktop profiles: at least one profile is required")
	}

	reg := &Registry{
		defaultVersion: strings.TrimSpace(doc.DefaultVersion),
		profiles:       make([]Profile, 0, len(doc.Profiles)),
		byVersion:      make(map[string]Profile, len(doc.Profiles)),
	}
	for _, entry := range doc.Profiles {
		version := strings.TrimSpace(entry.Version)
		if version == "" {
			return nil, fmt.Errorf("desktop profiles: a profile entry has no version")
		}
		merged := base
		merged.Version = version
		merged.Label = str(entry.Label)
		merged.Status = str(entry.Status)
		merged.Notes = str(entry.Notes)
		overlayProtocol(&merged.Protocol, entry.Protocol)
		overlayTelemetry(&merged.Telemetry, entry.Telemetry)
		overlayUpdater(&merged.Updater, entry.Updater)

		if merged.Label == "" {
			merged.Label = "v" + version
		}
		if merged.Status == "" {
			merged.Status = StatusRetired
		}
		// The three reported version fields default to the profile's own build
		// identity, which is the only thing that changes in a routine release.
		if merged.Telemetry.ServiceVersion == "" {
			merged.Telemetry.ServiceVersion = version
		}
		if merged.Telemetry.AppVersion == "" {
			merged.Telemetry.AppVersion = merged.Telemetry.ServiceVersion
		}
		if merged.Telemetry.AppBuild == "" {
			merged.Telemetry.AppBuild = merged.Telemetry.ServiceVersion
		}

		if err := validateProfile(merged); err != nil {
			return nil, err
		}
		if _, exists := reg.byVersion[merged.Version]; exists {
			return nil, fmt.Errorf("desktop profiles: duplicate version %q", merged.Version)
		}
		reg.profiles = append(reg.profiles, merged)
		reg.byVersion[merged.Version] = merged
	}

	// Newest first, so the console and CLI never present an older build as the
	// recommended choice. Versions that fail SemVer sorting keep registry order.
	sort.SliceStable(reg.profiles, func(i, j int) bool {
		return CompareVersions(reg.profiles[i].Version, reg.profiles[j].Version) > 0
	})

	if reg.defaultVersion == "" {
		for _, p := range reg.profiles {
			if p.Selectable() {
				reg.defaultVersion = p.Version
				break
			}
		}
	}
	def, ok := reg.byVersion[reg.defaultVersion]
	if reg.defaultVersion == "" || !ok {
		return nil, fmt.Errorf("desktop profiles: defaultVersion %q is not a registered profile", doc.DefaultVersion)
	}
	if !def.Selectable() {
		return nil, fmt.Errorf("desktop profiles: defaultVersion %q must be verified, got %q", def.Version, def.Status)
	}
	return reg, nil
}

var (
	defaultRegistryOnce sync.Once
	defaultRegistry     *Registry
	defaultRegistryErr  error
)

func mustDefaultRegistry() *Registry {
	defaultRegistryOnce.Do(func() {
		defaultRegistry, defaultRegistryErr = LoadRegistryFromBytes(embeddedProfiles)
	})
	if defaultRegistryErr != nil {
		// The embedded registry ships with the binary, so a failure here is a
		// release defect rather than a runtime condition: refuse to start with a
		// half-understood request surface.
		panic("desktopcompat: embedded profile registry is invalid: " + defaultRegistryErr.Error())
	}
	return defaultRegistry
}

// DefaultVersion is the newest verified desktop client version.
func DefaultVersion() string {
	return mustDefaultRegistry().DefaultVersion()
}

// DefaultProfile is the profile a fresh installation starts with.
func DefaultProfile() Profile {
	return mustDefaultRegistry().DefaultProfile()
}

// AllProfiles lists every registered profile, newest first.
func AllProfiles() []Profile {
	return mustDefaultRegistry().AllProfiles()
}

// SelectableProfiles lists the profiles an operator may activate, newest first.
func SelectableProfiles() []Profile {
	return mustDefaultRegistry().SelectableProfiles()
}

// IsSelectable reports whether version names a verified profile.
func IsSelectable(version string) bool {
	return mustDefaultRegistry().IsSelectable(version)
}

// ResolveVerified returns the profile for version when it exists and is
// verified.
func ResolveVerified(version string) (Profile, bool) {
	return mustDefaultRegistry().ResolveVerified(version)
}

// ResolveOrDefault returns the verified profile for version, falling back to
// the default profile for an empty, unknown, or unverified version.
func ResolveOrDefault(version string) Profile {
	return mustDefaultRegistry().ResolveOrDefault(version)
}

// Lookup returns the profile registered under version, whether or not it is
// selectable, so maintenance commands can diff a retired profile.
func Lookup(version string) (Profile, bool) {
	return mustDefaultRegistry().Lookup(version)
}

// PreviousSelectable returns the newest verified profile older than version.
func PreviousSelectable(version string) (Profile, bool) {
	return mustDefaultRegistry().PreviousSelectable(version)
}

// DefaultVersion returns the registry's default version.
func (r *Registry) DefaultVersion() string {
	if r == nil {
		return ""
	}
	return r.defaultVersion
}

// DefaultProfile returns the registry's default profile.
func (r *Registry) DefaultProfile() Profile {
	if r == nil {
		return Profile{}
	}
	return r.byVersion[r.defaultVersion]
}

// AllProfiles lists every profile, newest first.
func (r *Registry) AllProfiles() []Profile {
	if r == nil {
		return nil
	}
	return append([]Profile(nil), r.profiles...)
}

// SelectableProfiles lists the verified profiles, newest first.
func (r *Registry) SelectableProfiles() []Profile {
	if r == nil {
		return nil
	}
	out := make([]Profile, 0, len(r.profiles))
	for _, p := range r.profiles {
		if p.Selectable() {
			out = append(out, p)
		}
	}
	return out
}

// Lookup returns the profile registered under version, selectable or not.
func (r *Registry) Lookup(version string) (Profile, bool) {
	if r == nil {
		return Profile{}, false
	}
	p, ok := r.byVersion[strings.TrimSpace(version)]
	return p, ok
}

// IsSelectable reports whether version names a verified profile.
func (r *Registry) IsSelectable(version string) bool {
	_, ok := r.ResolveVerified(version)
	return ok
}

// ResolveVerified returns the profile for version when it is verified.
func (r *Registry) ResolveVerified(version string) (Profile, bool) {
	p, ok := r.Lookup(version)
	if !ok || !p.Selectable() {
		return Profile{}, false
	}
	return p, true
}

// ResolveOrDefault returns the verified profile for version, or the default.
func (r *Registry) ResolveOrDefault(version string) Profile {
	if p, ok := r.ResolveVerified(version); ok {
		return p
	}
	return r.DefaultProfile()
}

// PreviousSelectable returns the newest verified profile older than version.
func (r *Registry) PreviousSelectable(version string) (Profile, bool) {
	if r == nil {
		return Profile{}, false
	}
	for _, p := range r.profiles {
		if !p.Selectable() {
			continue
		}
		if p.Version == strings.TrimSpace(version) {
			continue
		}
		if CompareVersions(p.Version, version) < 0 {
			return p, true
		}
	}
	return Profile{}, false
}
