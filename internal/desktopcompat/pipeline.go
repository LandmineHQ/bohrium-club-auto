package desktopcompat

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// This file is the single place where a profile becomes an actual request. Every
// caller passes its own base URL so tests can point the profile at a local
// server while the profile itself never names a host.

func joinBase(base, path string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(base), "/")
	if path == "" {
		return trimmed
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return trimmed + path
}

// SigmaLLMBaseURL returns the production base URL of the native SciX LLM
// gateway for a host, i.e. host plus the profile's LLM path prefix. Callers that
// keep a base URL which already contains the prefix (the default configuration)
// use their own value unchanged.
func (p Profile) SigmaLLMBaseURL(wwwBase string) string {
	return joinBase(wwwBase, p.Protocol.SigmaLLMPathPrefix)
}

// ModelsURL is the catalog request the desktop client issues before a session.
func (p Profile) ModelsURL(sigmaLLMBase string) string {
	u := joinBase(sigmaLLMBase, "/models")
	q := url.Values{}
	q.Set("tag", p.Protocol.ModelCatalogTag)
	return u + "?" + q.Encode()
}

// ApplyCatalogHeaders stamps the catalog request. The catalog is a native
// endpoint: it carries no browser fingerprint headers.
func (p Profile) ApplyCatalogHeaders(req *http.Request, token, traceparent string) {
	if req == nil {
		return
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", "application/json")
	if traceparent != "" {
		req.Header.Set("traceparent", traceparent)
	}
	req.Header.Set(p.Protocol.RuntimeHeader, p.Protocol.RuntimeValue)
}

// PreflightURL is the per-turn admission check.
func (p Profile) PreflightURL(sigmaLLMBase string) string {
	return joinBase(sigmaLLMBase, "/billing/preflight")
}

// ApplyPreflightHeaders stamps the admission request.
func (p Profile) ApplyPreflightHeaders(req *http.Request, token, traceparent string) {
	if req == nil {
		return
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if traceparent != "" {
		req.Header.Set("traceparent", traceparent)
	}
	req.Header.Set(p.Protocol.RuntimeHeader, p.Protocol.RuntimeValue)
}

// LLMURL is one native model call. The desktop client tags completions and
// responses with the catalog tag so the server resolves the same model set.
func (p Profile) LLMURL(sigmaLLMBase, subPath string) string {
	clean := strings.TrimLeft(strings.TrimSpace(subPath), "/")
	target := joinBase(sigmaLLMBase, "/"+clean)
	switch clean {
	case "chat/completions", "responses":
		if !strings.Contains(target, "?") {
			q := url.Values{}
			q.Set("tag", p.Protocol.ModelCatalogTag)
			target += "?" + q.Encode()
		}
	}
	return target
}

// ApplyLLMHeaders stamps a native model call.
func (p Profile) ApplyLLMHeaders(req *http.Request, token, execHeader, traceparent string, stream bool) {
	if req == nil {
		return
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	if traceparent != "" {
		req.Header.Set("traceparent", traceparent)
	}
	if execHeader != "" {
		req.Header.Set(p.Protocol.ExecutionHeader, execHeader)
	}
	req.Header.Set(p.Protocol.RuntimeHeader, p.Protocol.RuntimeValue)
}

// SearchURL is one hosted search call. service and subPath come only from the
// fixed attempt table, never from caller input.
func (p Profile) SearchURL(wwwBase, service, subPath string) string {
	return joinBase(wwwBase, p.Protocol.SigmaSearchPathPrefix) + "/" + strings.TrimLeft(service, "/") + subPath
}

// ApplySearchHeaders stamps a hosted search call.
func (p Profile) ApplySearchHeaders(req *http.Request, token, serviceHeader string) {
	if req == nil {
		return
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if serviceHeader != "" {
		req.Header.Set(p.Protocol.ServiceExecutionHeader, serviceHeader)
	}
}

// BillingSessionsURL queries the settlement state of up to BillingMaxBatch runs.
// joinedRunIDs must already be escaped and comma-joined: upstream rejects a
// percent-encoded separator.
func (p Profile) BillingSessionsURL(wwwBase, joinedRunIDs string) string {
	return joinBase(wwwBase, p.Protocol.BillingSessionsPath) + "?rootRunIds=" + joinedRunIDs
}

// BillingSessionsHeaders are the headers of the settlement query. It is a web
// surface (the desktop host and the web app share it), so it identifies itself
// as the web platform rather than the desktop runtime.
func (p Profile) BillingSessionsHeaders(token string) map[string]string {
	h := map[string]string{
		p.Protocol.BillingPlatformHeader: p.Protocol.BillingPlatformValue,
		"Accept":                         "application/json",
	}
	if token != "" {
		h["Authorization"] = "Bearer " + token
	}
	return h
}

// FinishRoundURL closes a billed round.
func (p Profile) FinishRoundURL(wwwBase string) string {
	return joinBase(wwwBase, p.Protocol.FinishRoundPath)
}

// ApplyFinishRoundHeaders stamps the round settlement request.
func (p Profile) ApplyFinishRoundHeaders(req *http.Request, token, traceparent string) {
	if req == nil {
		return
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if traceparent != "" {
		req.Header.Set("traceparent", traceparent)
	}
}

// MirrorURL addresses the session mirror outbox. suffix is appended verbatim
// after the mirror prefix, e.g. "/sessions/<id>/events".
func (p Profile) MirrorURL(agentBase, suffix string) string {
	return joinBase(agentBase, p.Protocol.MirrorPathPrefix+suffix)
}

// ApplyMirrorHeaders stamps one mirror write.
func (p Profile) ApplyMirrorHeaders(req *http.Request, token, traceparent, requestID string) {
	if req == nil {
		return
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if traceparent != "" {
		req.Header.Set("traceparent", traceparent)
	}
	if requestID != "" {
		req.Header.Set(p.Protocol.MirrorRequestIDHeader, requestID)
	}
}

// TracesURL is the OTLP/HTTP collector the desktop host posts spans to.
func (p Profile) TracesURL(agentBase string) string {
	return joinBase(agentBase, p.Protocol.TracesPath)
}

// ApplyTraceHeaders stamps one OTLP upload.
func (p Profile) ApplyTraceHeaders(req *http.Request, token, traceparent string) {
	if req == nil {
		return
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if traceparent != "" {
		req.Header.Set("traceparent", traceparent)
	}
}

// MembershipURL is one read of the desktop first-login benefit surface.
func (p Profile) MembershipURL(wwwBase, suffix string, q url.Values) string {
	target := joinBase(wwwBase, p.Protocol.MembershipPathPrefix) + suffix
	if len(q) > 0 {
		target += "?" + q.Encode()
	}
	return target
}

// PlatformDesktopReferer is the Referer the desktop channel sends on login
// requests. It must stay free of tracking parameters.
func (p Profile) PlatformDesktopReferer(platformBase string) string {
	return joinBase(platformBase, "/login") + "?business=Bohrium&channel=" + url.QueryEscape(p.Protocol.LoginChannel)
}

// UpdaterURL is the desktop updater manifest request, including the three
// placeholder values the installer substitutes at runtime.
func (p Profile) UpdaterURL(wwwBase string) string {
	q := url.Values{}
	q.Set("current_version", p.Version)
	q.Set("target", p.Updater.Target)
	q.Set("arch", p.Updater.Arch)
	return joinBase(wwwBase, p.Updater.EndpointPath) + "?" + q.Encode()
}

// ReleasesURL is the anonymous release feed used when the updater manifest is
// not reachable without credentials. It is a public object store, so callers
// must not attach an Authorization header.
func (p Profile) ReleasesURL(cdnBase string) string {
	return joinBase(cdnBase, p.Updater.ReleasesPath)
}

// OTLPResourceAttrs is the resource block of the trace packet, in the exact
// order the desktop host emits it.
func (p Profile) OTLPResourceAttrs() []ResourceAttr {
	return []ResourceAttr{
		{Key: "service.name", Value: p.Telemetry.ServiceName},
		{Key: "service.version", Value: p.Telemetry.ServiceVersion},
		{Key: "service.namespace", Value: p.Telemetry.ServiceNamespace},
		{Key: "scix.app.version", Value: p.Telemetry.AppVersion},
		{Key: "scix.app.build", Value: p.Telemetry.AppBuild},
		{Key: "deployment.environment.name", Value: p.Telemetry.DeploymentEnvironment},
		{Key: "deployment.environment", Value: p.Telemetry.DeploymentEnvironment},
		{Key: "acs.arms.service.feature", Value: p.Telemetry.ServiceFeature},
		{Key: "gen_ai.instrumentation.sdk.name", Value: p.Telemetry.InstrumentationSDK},
	}
}

// OTLPScope is the instrumentation scope of the trace packet.
func (p Profile) OTLPScope() (name, version string) {
	return p.Telemetry.ScopeName, p.Telemetry.ScopeVersion
}

// BillingBatchSize is the per-request settlement batch limit, guarded against a
// misconfigured profile.
func (p Profile) BillingBatchSize() int {
	if p.Protocol.BillingMaxBatch > 0 {
		return p.Protocol.BillingMaxBatch
	}
	return 20
}

// ExecutionDefaults are the values an x-scix-execution envelope is stamped with
// before any caller metadata is merged in.
func (p Profile) ExecutionDefaults() (version int, scenario string) {
	v := p.Protocol.ExecutionVersion
	if v < 1 {
		v = 1
	}
	s := strings.TrimSpace(p.Protocol.ExecutionScenario)
	if s == "" {
		s = "local_agent"
	}
	return v, s
}

// DescribeVersion renders a profile version for logs, e.g. "v0.11.0".
func DescribeVersion(version string) string {
	v := strings.TrimSpace(version)
	if v == "" {
		return "unknown"
	}
	if strings.HasPrefix(v, "v") || strings.HasPrefix(v, "V") {
		return v
	}
	return "v" + v
}

// FormatDiff renders one field difference for the CLI.
func FormatDiff(d FieldDiff) string {
	return padRight(d.Path, 36) + padRight(d.From, 24) + d.To
}

func padRight(s string, width int) string {
	if len(s) >= width {
		return s + " "
	}
	return s + strings.Repeat(" ", width-len(s))
}

// FormatInt is a small helper shared by the CLI tables.
func FormatInt(v int) string { return strconv.Itoa(v) }
