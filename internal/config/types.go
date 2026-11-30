package config

import (
	"strings"
	"time"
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
}

// Quota units reported by the balance endpoint and the key management console.
const (
	QuotaUnitToken  = "TOKEN"
	QuotaUnitPhoton = "PHOTON"
)

// QuotaUnit reports which unit governs this key's quota. Photon quota and token
// quota are mutually exclusive; NormalizeQuotaMode enforces that invariant when
// configuration is loaded, so a key can never be billed in two currencies.
func (k APIKey) QuotaUnit() string {
	switch {
	case k.PhotonQuota > 0:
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
	if k == nil || k.PhotonQuota <= 0 {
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
	// SessionMirror mirrors gateway runs into the account's science-space history
	// the way the desktop host does. Absent means enabled.
	SessionMirror *bool `json:"sessionMirror,omitempty"`
	// SessionTitle issues the auxiliary title-model call on the first turn of a
	// session. Absent means enabled.
	SessionTitle *bool `json:"sessionTitle,omitempty"`
	// Traces uploads one OTLP span packet per served request. Absent means enabled.
	Traces *bool `json:"otlpTraces,omitempty"`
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

// Config holds persisted and environment-overridden application settings.
type Config struct {
	Host            string         `json:"host"`
	Port            int            `json:"port"`
	DataDir         string         `json:"dataDir"`
	AdminPassword   string         `json:"adminPassword"`
	SessionSecret   string         `json:"sessionSecret"`
	UserAgent       string         `json:"userAgent"`
	ProxyURL        string         `json:"proxyUrl"`
	Schedule        ScheduleConfig `json:"schedule"`
	Gateway         GatewayConfig  `json:"gateway"`
	PDFCacheDir     string         `json:"pdfCacheDir"`
	LocalPDFDir     string         `json:"localPdfDir"`
	ReconDir        string         `json:"reconDir"`
	TaskDelaySec    int            `json:"taskDelaySec"`
	CancelAfterMs   int            `json:"cancelAfterMs"`
	MaxPDFSizeBytes int64          `json:"maxPdfSizeBytes"`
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
