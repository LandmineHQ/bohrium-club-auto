package config

import (
	"math"
	"sort"
	"strings"
	"time"

	"bohrium-club-auto/internal/desktopcompat"
)

// APIKey represents a client API key accepted by the OpenAI-compatible /v1/* gateway.
// Zero-valued limits and an empty ExpiresAt are intentionally unlimited/never-expiring,
// which keeps keys created by older versions backward compatible.
type APIKey struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	Key              string   `json:"key"`
	CreatedAt        string   `json:"createdAt"`
	UpdatedAt        string   `json:"updatedAt,omitempty"`
	Enabled          bool     `json:"enabled"`
	DefaultModel     string   `json:"defaultModel,omitempty"`
	RestrictModels   bool     `json:"restrictModels"`
	AllowedModels    []string `json:"allowedModels,omitempty"`
	RateLimit        int      `json:"rateLimit"`
	ConcurrencyLimit int      `json:"concurrencyLimit"`
	ExpiresAt        string   `json:"expiresAt,omitempty"`
	TokenQuota       int64    `json:"tokenQuota"`
	DailyTokenQuota  int64    `json:"dailyTokenQuota"`
	PhotonQuota      int64    `json:"photonQuota"`
	DailyPhotonQuota int64    `json:"dailyPhotonQuota"`
}

// Balance and quota units reported by the gateway and the key management console.
// CNY is a display currency; quota enforcement and accounting remain in PHOTON.
const (
	QuotaUnitToken  = "TOKEN"
	QuotaUnitPhoton = "PHOTON"
	QuotaUnitCNY    = "CNY"
)

// QuotaUnit reports which unit governs this key's quota. Photon quota and token
// quota are mutually exclusive; NormalizeQuotaMode enforces that invariant when
// configuration is loaded, so a key can never be billed in two currencies.
func (k APIKey) QuotaUnit() string {
	switch {
	case k.PhotonQuota > 0 || k.DailyPhotonQuota > 0:
		return QuotaUnitPhoton
	case k.TokenQuota > 0 || k.DailyTokenQuota > 0:
		return QuotaUnitToken
	default:
		return ""
	}
}

// NormalizeQuotaMode keeps photon quota and token quota mutually exclusive by
// letting photon quota win when both are present in a hand-edited config file.
// Administrator mutations are validated before persistence, so this only guards
// externally modified files.
func (k *APIKey) NormalizeQuotaMode() {
	if k == nil || (k.PhotonQuota <= 0 && k.DailyPhotonQuota <= 0) {
		return
	}
	k.TokenQuota = 0
	k.DailyTokenQuota = 0
}

// AllowsModel reports whether this key may access modelID. The gateway-wide
// enabled/disabled switch is still applied separately.
func (k APIKey) AllowsModel(modelID string) bool {
	if !k.RestrictModels {
		return true
	}
	normalized := NormalizeModelID(modelID)
	for _, allowed := range k.AllowedModels {
		if NormalizeModelID(allowed) == normalized {
			return true
		}
	}
	return false
}

// Expired reports whether the key has reached its optional expiration time.
func (k APIKey) Expired(now time.Time) bool {
	raw := strings.TrimSpace(k.ExpiresAt)
	if raw == "" {
		return false
	}
	expiresAt, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		// Invalid persisted timestamps fail closed rather than silently granting
		// an unlimited key.
		return true
	}
	return !expiresAt.After(now)
}

// NormalizeModelID canonicalizes optional scix/ prefixes and case.
func NormalizeModelID(modelID string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(modelID)), "scix/")
}

// DefaultAnalyticsRetentionDays is the default retention window for OpenAI gateway token usage logs.
const DefaultAnalyticsRetentionDays = 180

// GatewayConfig configures the Bohrium desktop-compatible OpenAI /v1/* API gateway.
type GatewayConfig struct {
	Enabled                bool            `json:"enabled"`
	APIKeys                []APIKey        `json:"apiKeys"`
	DefaultModel           string          `json:"defaultModel"`
	AllowNoAuth            bool            `json:"allowNoAuth"`
	CORSOrigins            string          `json:"corsOrigins"`
	PreflightMode          bool            `json:"preflightMode"`
	SciMasterPrompt        bool            `json:"sciMasterPrompt"`
	AnalyticsRetentionDays int             `json:"analyticsRetentionDays"`
	StoreID                string          `json:"storeId"`
	ModelEnabled           map[string]bool `json:"modelEnabled,omitempty"`
	// ModelAliases maps a canonical SciX model ID to the ID the gateway publishes on
	// /v1/* instead. Requests may use either the alias or the canonical ID, while the
	// upstream call always keeps the canonical ID. Absent or empty disables aliasing.
	ModelAliases map[string]string `json:"modelAliases,omitempty"`
	// SessionMirror mirrors gateway runs into the account's science-space history
	// the way the desktop host does. Absent means enabled.
	SessionMirror *bool `json:"sessionMirror,omitempty"`
	// SessionTitle issues the auxiliary title-model call on the first turn of a
	// session. Absent means enabled.
	SessionTitle *bool `json:"sessionTitle,omitempty"`
	// Traces uploads one OTLP span packet per served request. Absent means enabled.
	Traces *bool `json:"otlpTraces,omitempty"`
	// ErrorCapture selects how much of a failed request is retained: "full"
	// (default, redacted request/upstream bodies), "summary" (structure only),
	// or "off".
	ErrorCapture string `json:"errorCapture,omitempty"`
	// ErrorCaptureMaxBytes caps each stored excerpt (the redacted caller body and
	// the redacted upstream payload are bounded independently). Absent means 20 MiB.
	ErrorCaptureMaxBytes int `json:"errorCaptureMaxBytes,omitempty"`
	// ErrorCaptureTotalMaxBytes is the independent storage budget for all retained
	// evidence. Absent means 20 MiB.
	ErrorCaptureTotalMaxBytes int `json:"errorCaptureTotalMaxBytes,omitempty"`
	// ErrorCaptureRetentionDays purges retained captures. Absent means 14 days.
	ErrorCaptureRetentionDays int `json:"errorCaptureRetentionDays,omitempty"`
	// BalanceCurrency selects PHOTON (default) or CNY for non-token balances.
	BalanceCurrency string `json:"balanceCurrency,omitempty"`
	// PhotonPerCNY is how many photons make 1 CNY on /v1/user/balance. An absent,
	// non-positive, or non-finite rate uses DefaultPhotonPerCNY.
	PhotonPerCNY float64 `json:"photonPerCny"`
}

// DefaultPhotonPerCNY is the default conversion rate of the balance endpoint.
const DefaultPhotonPerCNY = 100

// Bounds for the two independent evidence limits. A capture limit sizes one
// excerpt; a total limit sizes the whole retained evidence table.
const (
	MinErrorCaptureMaxBytes      = 64 * 1024
	MaxErrorCaptureMaxBytes      = 64 * 1024 * 1024
	MinErrorCaptureTotalMaxBytes = 1 * 1024 * 1024
	MaxErrorCaptureTotalMaxBytes = 256 * 1024 * 1024
)

// DefaultErrorCaptureMaxBytes bounds one stored excerpt of a failed request. A
// diagnostic body of a long tool-using conversation routinely exceeds 256 KiB,
// so the historical 256 KiB ceiling discarded exactly the evidence an
// investigation needs.
const DefaultErrorCaptureMaxBytes = 20 * 1024 * 1024

// DefaultErrorCaptureTotalMaxBytes is the default storage budget for the whole
// evidence table, separate from the per-capture limit.
const DefaultErrorCaptureTotalMaxBytes = 20 * 1024 * 1024

// DefaultErrorCaptureRetentionDays bounds how long failed-request captures live.
const DefaultErrorCaptureRetentionDays = 14

// ErrorCaptureMode returns the normalized capture policy. An empty value keeps
// the historical default of storing full redacted evidence for failures.
func (g GatewayConfig) ErrorCaptureMode() string {
	switch strings.ToLower(strings.TrimSpace(g.ErrorCapture)) {
	case "off":
		return "off"
	case "summary":
		return "summary"
	default:
		return "full"
	}
}

// ErrorCaptureLimit returns the per-excerpt capture limit in bytes. The caller
// body and the upstream payload are each bounded by it, so one failed request
// can retain at most twice this amount.
func (g GatewayConfig) ErrorCaptureLimit() int {
	if g.ErrorCaptureMaxBytes > 0 {
		return g.ErrorCaptureMaxBytes
	}
	return DefaultErrorCaptureMaxBytes
}

// ErrorCaptureTotalLimit returns the storage budget shared by all retained
// evidence, in bytes. Retention expiry is applied before this budget is
// enforced, so a budget shortfall only ever removes the oldest evidence.
func (g GatewayConfig) ErrorCaptureTotalLimit() int {
	if g.ErrorCaptureTotalMaxBytes > 0 {
		return g.ErrorCaptureTotalMaxBytes
	}
	return DefaultErrorCaptureTotalMaxBytes
}

// ErrorCaptureTTLDays returns how long failed-request evidence is retained.
func (g GatewayConfig) ErrorCaptureTTLDays() int {
	if g.ErrorCaptureRetentionDays > 0 {
		return g.ErrorCaptureRetentionDays
	}
	return DefaultErrorCaptureRetentionDays
}

// EffectiveBalanceCurrency returns the display currency for non-token balances.
func (g GatewayConfig) EffectiveBalanceCurrency() string {
	if strings.EqualFold(strings.TrimSpace(g.BalanceCurrency), QuotaUnitCNY) {
		return QuotaUnitCNY
	}
	return QuotaUnitPhoton
}

// EffectivePhotonPerCNY returns the rate used to convert photon balances to CNY,
// falling back to DefaultPhotonPerCNY when the configured value is absent,
// non-positive, or not a finite number.
func (g GatewayConfig) EffectivePhotonPerCNY() float64 {
	rate := g.PhotonPerCNY
	if rate <= 0 || math.IsNaN(rate) || math.IsInf(rate, 0) {
		return DefaultPhotonPerCNY
	}
	return rate
}

// TracesEnabled reports whether OTLP trace uploads are enabled.
func (g GatewayConfig) TracesEnabled() bool {
	if g.Traces == nil {
		return true
	}
	return *g.Traces
}

// SessionTitleEnabled reports whether the auxiliary title call is enabled.
func (g GatewayConfig) SessionTitleEnabled() bool {
	if g.SessionTitle == nil {
		return true
	}
	return *g.SessionTitle
}

// SessionMirrorEnabled reports whether mirrored sessions are enabled.
func (g GatewayConfig) SessionMirrorEnabled() bool {
	if g.SessionMirror == nil {
		return true
	}
	return *g.SessionMirror
}

// IsModelEnabled reports whether modelID is enabled for OpenAI /v1/* gateway endpoints,
// falling back to defaultEnabled when no explicit admin override is configured.
func (g GatewayConfig) IsModelEnabled(modelID string, defaultEnabled bool) bool {
	key := NormalizeModelID(modelID)
	if key == "" || len(g.ModelEnabled) == 0 {
		return defaultEnabled
	}
	if v, ok := g.ModelEnabled[key]; ok {
		return v
	}
	return defaultEnabled
}

// ModelAlias returns the ID a canonical model is published and accepted under, or ""
// when the model keeps its own ID. An alias that resolves to the model itself counts
// as disabled so a stale entry can never shadow the real ID.
func (g GatewayConfig) ModelAlias(canonicalID string) string {
	key := NormalizeModelID(canonicalID)
	if key == "" || len(g.ModelAliases) == 0 {
		return ""
	}
	lookup := func(canonical string) string {
		alias := strings.TrimSpace(g.ModelAliases[canonical])
		if alias == "" || NormalizeModelID(alias) == key {
			return ""
		}
		return alias
	}
	if alias := lookup(key); alias != "" {
		return alias
	}
	// Tolerate a hand-edited config whose keys were not normalized yet.
	bestKey, best := "", ""
	for canonical := range g.ModelAliases {
		if NormalizeModelID(canonical) != key {
			continue
		}
		alias := lookup(canonical)
		if alias == "" {
			continue
		}
		if bestKey == "" || canonical < bestKey {
			bestKey, best = canonical, alias
		}
	}
	return best
}

// CanonicalModelID maps a requested alias back to the canonical model ID, preferring
// the lexicographically smallest claim so the result never depends on map order.
func (g GatewayConfig) CanonicalModelID(requested string) string {
	key := NormalizeModelID(requested)
	if key == "" || len(g.ModelAliases) == 0 {
		return ""
	}
	found := ""
	for canonical, alias := range g.ModelAliases {
		if NormalizeModelID(alias) != key {
			continue
		}
		candidate := NormalizeModelID(canonical)
		if candidate == "" || candidate == key {
			continue
		}
		if found == "" || candidate < found {
			found = candidate
		}
	}
	return found
}

// NormalizeModelAliases trims and canonicalizes alias entries and drops the ones that
// are empty, self-referential, or claim an alias another model already owns. Duplicate
// claims resolve to the lexicographically smallest canonical key so a hand-edited file
// and the admin API always agree.
func NormalizeModelAliases(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	type entry struct{ raw, key string }
	entries := make([]entry, 0, len(in))
	for raw := range in {
		if key := NormalizeModelID(raw); key != "" {
			entries = append(entries, entry{raw: raw, key: key})
		}
	}
	// Ties on the normalized key (e.g. a hand-edited "Model" and "model") must break on
	// the raw key: the input order comes from map iteration and would otherwise decide
	// which claim wins on every reload.
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].key != entries[j].key {
			return entries[i].key < entries[j].key
		}
		return entries[i].raw < entries[j].raw
	})
	out := make(map[string]string, len(entries))
	claimed := make(map[string]string, len(entries))
	for _, e := range entries {
		if _, done := out[e.key]; done {
			continue
		}
		alias := strings.TrimSpace(in[e.raw])
		aliasKey := NormalizeModelID(alias)
		if aliasKey == "" || aliasKey == e.key {
			continue
		}
		if owner, taken := claimed[aliasKey]; taken && owner != e.key {
			continue
		}
		claimed[aliasKey] = e.key
		out[e.key] = alias
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// Config holds persisted and environment-overridden application settings.
type Config struct {
	Host          string         `json:"host"`
	Port          int            `json:"port"`
	DataDir       string         `json:"dataDir"`
	AdminPassword string         `json:"adminPassword"`
	SessionSecret string         `json:"sessionSecret"`
	UserAgent     string         `json:"userAgent"`
	ProxyURL      string         `json:"proxyUrl"`
	Schedule      ScheduleConfig `json:"schedule"`
	Gateway       GatewayConfig  `json:"gateway"`
	PDFCacheDir   string         `json:"pdfCacheDir"`
	LocalPDFDir   string         `json:"localPdfDir"`
	// ReconDir is where the frontend snapshot baseline lives.
	ReconDir string `json:"reconDir"`
	// DesktopVersion selects which verified Bohrium desktop client profile the
	// upstream request surface is built from. Only versions present in
	// internal/desktopcompat with status "verified" may be used.
	DesktopVersion  string `json:"desktopVersion"`
	TaskDelaySec    int    `json:"taskDelaySec"`
	CancelAfterMs   int    `json:"cancelAfterMs"`
	MaxPDFSizeBytes int64  `json:"maxPdfSizeBytes"`
}

// EffectiveDesktopVersion returns the verification-gated desktop profile version
// this configuration resolves to. An empty, unknown, or unverified value falls
// back to the registry default, so an out-of-date config file can never widen the
// request surface to an unverified client build.
func (c Config) EffectiveDesktopVersion() string {
	return desktopcompat.ResolveOrDefault(c.DesktopVersion).Version
}

// ScheduleConfig defines the daily automatic execution schedule (Asia/Shanghai).
type ScheduleConfig struct {
	Enabled       bool   `json:"enabled"`
	TimeHHMM      string `json:"timeHHMM"`      // e.g. "08:15" in Timezone
	Timezone      string `json:"timezone"`      // default "Asia/Shanghai"
	JitterMinutes int    `json:"jitterMinutes"` // 0..60 random delay minutes
	AutoClaim     bool   `json:"autoClaim"`
	AutoRefresh   bool   `json:"autoRefresh"`
}
