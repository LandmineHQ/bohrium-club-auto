package bohrium

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"bohrium-club-auto/internal/chromehttp"
	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/desktopcompat"
	"bohrium-club-auto/internal/deviceprofile"
	"bohrium-club-auto/internal/store"
)

const (
	DefaultClubBaseURL     = "https://club.bohrium.com"
	DefaultPlatformBaseURL = "https://platform.bohrium.com"
	DefaultWWWBaseURL      = "https://www.bohrium.com"
	DefaultSBCloudBaseURL  = "https://sb-cloud.dp.tech"
	DefaultAgentBaseURL    = "https://agent.bohrium.com"
	// DefaultSigmaLLMBaseURL mirrors the default desktop profile's LLM prefix on
	// top of DefaultWWWBaseURL. Runtime requests build that prefix from the active
	// profile, so this constant is only a compile-time reference guarded by
	// TestEndpointConstantsMatchDefaultProfile.
	DefaultSigmaLLMBaseURL = "https://www.bohrium.com/bohrapi/v1/sigma-search/api/v1/scix/llm"
	// DefaultCDNBaseURL hosts the anonymous desktop release feed used by the
	// update probe. Credentials are never sent there.
	DefaultCDNBaseURL = "https://cdn.bohrium.com"

	// DesktopLoginChannel stays on the WeChat QR and third-party OAuth flows.
	// WebLoginChannel is the browser login channel used by OTP and password login.
	DesktopLoginChannel = "scix-desktop"
	WebLoginChannel     = "pc"

	SciXModelCatalogTag   = "shrimp-brain-v2"
	SciXExecutionScenario = "local_agent"

	// SciXClientVersion is the desktop client build whose telemetry contract the
	// gateway reproduces. These identifiers mirror desktopcompat.DefaultProfile()
	// and are kept for callers that need a compile-time value; runtime request
	// builders read the active profile so a selected version is honoured.
	// TestEndpointConstantsMatchDefaultProfile enforces the mirror.
	SciXClientVersion   = "0.11.7"
	SciXExecutionHeader = "x-scix-execution"
	SciXRuntimeHeader   = "x-scix-runtime"
	SciXRuntimeValue    = "scix_local"

	PublisherCommunity        = "bohrium-user-community"
	PlazaGatewayHeader        = "X-Plaza-Daily-Task-Gateway"
	PlazaGatewayProd          = "production"
	HistoryCapabilitiesValue  = "sessionForkHistoryV1"
	DefaultSciSpaceTeamID     = "AgK4D5B8Fdju"
	ShrimpClientSurfaceHeader = "x-shrimp-client-surface"
	ShrimpClientSurfaceValue  = "shrimp-web"

	TaskKeyScienceSpaceWeb    = "bohrium_science_space_web"
	TaskKeyScienceSpaceClient = "bohrium_science_space_client"
	TaskKeyLiteratureReading  = "bohrium_literature_reading"
	TaskKeyAcademicWriting    = "bohrium_academic_writing"
	TaskKeyClientSkipped      = TaskKeyScienceSpaceClient // Deprecated alias retained for backward compatibility
)

// Endpoints allows overriding upstream base URLs (e.g., for httptest unit tests).
type Endpoints struct {
	ClubBase     string
	PlatformBase string
	WWWBase      string
	SBCloudBase  string
	AgentBase    string
	// SigmaLLMBase is an explicit override of the native SciX LLM base URL. It is
	// empty in normal operation so the URL is built from the active desktop
	// profile's prefix; tests set it to a bare httptest URL to keep the short
	// sub-paths (/models, /billing/preflight, /chat/completions).
	SigmaLLMBase string
	CDNBase      string
}

func defaultEndpoints() Endpoints {
	return Endpoints{
		ClubBase:     DefaultClubBaseURL,
		PlatformBase: DefaultPlatformBaseURL,
		WWWBase:      DefaultWWWBaseURL,
		SBCloudBase:  DefaultSBCloudBaseURL,
		AgentBase:    DefaultAgentBaseURL,
		CDNBase:      DefaultCDNBaseURL,
	}
}

// AccountStore abstracts credential, StoreID, and log persistence for a single Bohrium account.
// Both *store.Store (legacy/default) and per-account *store.AccountScope / *store.LoginScope satisfy this interface.
type AccountStore interface {
	GetAuth() store.AuthState
	SetAuth(auth store.AuthState) error
	ClearAuth() error
	AppendLog(entry store.RunLog) error
	StoreID() string
}

// Client interacts with club.bohrium.com, platform.bohrium.com, www.bohrium.com, and sb-cloud.dp.tech
// scoped to a single Bohrium account's credentials and StoreID.
// Note: The deprecated legacy 200-photon check-in endpoint (/bohrapi/v1/account/user/integral_receive)
// is intentionally never implemented or called.
type Client struct {
	http      *chromehttp.Client
	cfg       *config.Manager
	store     AccountStore
	endpoints Endpoints

	catalogMu        sync.RWMutex
	catalogCache     *SciXModelCatalog
	catalogFetchedAt time.Time
	catalogUserID    int64
	// catalogTag records which desktop profile tag produced catalogCache, so a
	// version switch cannot serve the previous model set from the TTL cache.
	catalogTag    string
	sharedCatalog *sharedCatalogCache

	// Short-lived cache for the read-only desktop first-login benefit status.
	benefitMu       sync.Mutex
	benefitCache    *ClientLoginBenefitStatus
	benefitCachedAt time.Time
	benefitTokenTag string

	// Optional override for reader document status polling interval (tests only; defaults to 2s/3s).
	readerPollInterval time.Duration

	// device is the Web fingerprint this account presents: its User-Agent already
	// lives on the http client, and the screen/memory values come from the
	// persisted per-account profile.
	device deviceprofile.Profile
}

// NewClient creates a Bohrium API client bound to the given AccountStore.
func NewClient(httpClient *chromehttp.Client, cfg *config.Manager, st AccountStore) *Client {
	cli := &Client{
		http:      httpClient,
		cfg:       cfg,
		store:     st,
		endpoints: defaultEndpoints(),
	}
	cli.device = cli.resolveDeviceProfile()
	return cli
}

// resolveDeviceProfile reads the account's persisted fingerprint. A store that
// does not implement DeviceProfileStore (older test fakes), or an account whose
// row cannot be read, falls back to the legacy default so a request never fails
// merely because the device is unknown.
func (c *Client) resolveDeviceProfile() deviceprofile.Profile {
	if c == nil {
		return deviceprofile.Default()
	}
	if scoped, ok := c.store.(deviceprofileSource); ok {
		if p, found, err := scoped.DeviceProfile(); err == nil && found {
			return p.Normalize()
		}
	}
	return deviceprofile.LegacyDefault(c.webUserAgent())
}

// webUserAgent reports the browser channel's User-Agent, tolerating a client built
// without one (several tests construct a Bohrium client purely to exercise
// request shaping).
func (c *Client) webUserAgent() string {
	if c == nil || c.http == nil {
		return ""
	}
	return c.http.UserAgent()
}

// deviceprofileSource is the narrowest capability a store must offer for a client
// to learn its account's fingerprint. Both the per-account scope and the login
// scope implement it.
type deviceprofileSource interface {
	DeviceProfile() (deviceprofile.Profile, bool, error)
}

// DeviceProfile reports the device fingerprint this client presents to the Web
// channel. It is a copy, so a caller cannot mutate the client's identity.
func (c *Client) DeviceProfile() deviceprofile.Profile {
	if c == nil {
		return deviceprofile.Profile{}
	}
	return c.device
}

// SetEndpoints overrides upstream base URLs for testing.
func (c *Client) SetEndpoints(ep Endpoints) {
	if ep.ClubBase != "" {
		c.endpoints.ClubBase = strings.TrimRight(ep.ClubBase, "/")
	}
	if ep.PlatformBase != "" {
		c.endpoints.PlatformBase = strings.TrimRight(ep.PlatformBase, "/")
	}
	if ep.WWWBase != "" {
		c.endpoints.WWWBase = strings.TrimRight(ep.WWWBase, "/")
	}
	if ep.SBCloudBase != "" {
		c.endpoints.SBCloudBase = strings.TrimRight(ep.SBCloudBase, "/")
	}
	if ep.AgentBase != "" {
		c.endpoints.AgentBase = strings.TrimRight(ep.AgentBase, "/")
	}
	if ep.SigmaLLMBase != "" {
		c.endpoints.SigmaLLMBase = strings.TrimRight(ep.SigmaLLMBase, "/")
	}
	if ep.CDNBase != "" {
		c.endpoints.CDNBase = strings.TrimRight(ep.CDNBase, "/")
	}
}

// ActiveDesktopProfile resolves the desktop client profile this client must
// reproduce. Every desktop-facing request builder reads it, so a version switch
// in settings takes effect on the next request without a restart.
func (c *Client) ActiveDesktopProfile() desktopcompat.Profile {
	if c == nil || c.cfg == nil {
		return desktopcompat.DefaultProfile()
	}
	return desktopcompat.ResolveOrDefault(c.cfg.Get().DesktopVersion)
}

// sigmaLLMBaseURL returns the base the native SciX LLM sub-paths hang off. An
// explicit SigmaLLMBase override wins so tests can point at a bare httptest
// server; otherwise the prefix comes from the active profile, which is what
// makes sigmaLlmPathPrefix a runtime input rather than a constant.
func (c *Client) sigmaLLMBaseURL(prof desktopcompat.Profile) string {
	if c == nil {
		return prof.SigmaLLMBaseURL(DefaultWWWBaseURL)
	}
	if override := strings.TrimRight(strings.TrimSpace(c.endpoints.SigmaLLMBase), "/"); override != "" {
		return override
	}
	return prof.SigmaLLMBaseURL(c.endpoints.WWWBase)
}

// JWTClaims captures relevant fields decoded from brmToken's payload segment.
type JWTClaims struct {
	UserID           int64
	OrgID            int64
	UserType         int
	IdentityUserType string
	ExpiresAt        time.Time
	Raw              map[string]any
}

// IsPersonalAccountToken reports whether the JWT belongs to a personal account ("bohrVersion")
// rather than an organizational/seat account ("teamVersion" / "seatVersion").
func (j *JWTClaims) IsPersonalAccountToken() bool {
	if j == nil {
		return false
	}
	ut := strings.TrimSpace(j.IdentityUserType)
	if ut == "" {
		return true
	}
	return strings.EqualFold(ut, "bohrVersion")
}

// ParseJWTClaims decodes the payload of a Bohrium JWT (brmToken) without verifying the remote signing key.
func ParseJWTClaims(token string) (*JWTClaims, error) {
	token = CleanToken(token)
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("invalid JWT format: expected 3 segments, got %d", len(parts))
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		// Fallback with standard padding if needed
		padded := parts[1]
		if m := len(padded) % 4; m != 0 {
			padded += strings.Repeat("=", 4-m)
		}
		payloadBytes, err = base64.URLEncoding.DecodeString(padded)
		if err != nil {
			return nil, fmt.Errorf("decode JWT payload: %w", err)
		}
	}
	var raw map[string]any
	if err := json.Unmarshal(payloadBytes, &raw); err != nil {
		return nil, fmt.Errorf("parse JWT payload JSON: %w", err)
	}
	claims := &JWTClaims{Raw: raw}
	if exp := asInt64(raw["exp"]); exp > 0 {
		claims.ExpiresAt = time.Unix(exp, 0).UTC()
	}
	if idObj, ok := raw["identity"].(map[string]any); ok {
		claims.UserID = asInt64(idObj["userId"])
		claims.OrgID = asInt64(idObj["orgId"])
		claims.UserType = int(asInt64(idObj["userType"]))
		claims.IdentityUserType = asString(idObj["userType"])
	}
	if claims.UserID == 0 {
		claims.UserID = asInt64(raw["userId"])
		if claims.UserID == 0 {
			claims.UserID = asInt64(raw["uid"])
		}
	}
	if claims.OrgID == 0 {
		claims.OrgID = asInt64(raw["orgId"])
	}
	return claims, nil
}

// CleanToken normalizes user-pasted cookies/tokens (e.g., strips "Bearer " or "brmToken=" prefix).
func CleanToken(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "Bearer ")
	s = strings.TrimPrefix(s, "bearer ")
	if strings.Contains(s, "brmToken=") {
		for _, part := range strings.Split(s, ";") {
			part = strings.TrimSpace(part)
			if strings.HasPrefix(part, "brmToken=") {
				s = strings.TrimPrefix(part, "brmToken=")
				break
			}
		}
	}
	return strings.Trim(strings.TrimSpace(s), `"'`)
}

func (c *Client) clubHeaders(token string) map[string]string {
	h := map[string]string{
		"Origin":           c.endpoints.ClubBase,
		"Referer":          c.endpoints.ClubBase + "/",
		PlazaGatewayHeader: PlazaGatewayProd,
	}
	if token != "" {
		h["Cookie"] = "brmToken=" + token
	}
	return h
}

func (c *Client) wwwHeaders(token, refererPath string) map[string]string {
	ref := c.endpoints.WWWBase + "/"
	if refererPath != "" {
		ref = c.endpoints.WWWBase + "/" + strings.TrimLeft(refererPath, "/")
	}
	h := map[string]string{
		"Origin":  c.endpoints.WWWBase,
		"Referer": ref,
	}
	if token != "" {
		h["Authorization"] = "Bearer " + token
		h["Cookie"] = "brmToken=" + token
	}
	return h
}

func (c *Client) sbCloudHeaders(token, refererPath string) map[string]string {
	ref := c.endpoints.WWWBase + "/"
	if refererPath != "" {
		ref = c.endpoints.WWWBase + "/" + strings.TrimLeft(refererPath, "/")
	}
	// Note: official frontend explicitly strips x-shrimp-client-surface & Idempotency-Key for brain-cloud (sb-cloud.dp.tech).
	h := map[string]string{
		"Origin":  c.endpoints.WWWBase,
		"Referer": ref,
	}
	if token != "" {
		h["Authorization"] = "Bearer " + token
	}
	return h
}

func newUUIDv4() string {
	return uuid.NewString()
}

func asInt64(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int64:
		return x
	case int:
		return int64(x)
	case json.Number:
		n, _ := x.Int64()
		return n
	case string:
		var n int64
		_, _ = fmt.Sscanf(strings.TrimSpace(x), "%d", &n)
		return n
	default:
		return 0
	}
}

func asFloat64(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int64:
		return float64(x)
	case int:
		return float64(x)
	case json.Number:
		f, _ := x.Float64()
		return f
	case string:
		var f float64
		_, _ = fmt.Sscanf(strings.TrimSpace(x), "%f", &f)
		return f
	default:
		return 0
	}
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func asBool(v any) bool {
	if b, ok := v.(bool); ok {
		return b
	}
	return false
}

func asMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return nil
}

func truncateText(s string, max int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= max {
		return string(r)
	}
	return string(r[:max]) + "..."
}
