package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"bohrium-club-auto/internal/chromehttp"
	"bohrium-club-auto/internal/desktopcompat"
)

// Manager provides thread-safe access and atomic persistence for Config.
type Manager struct {
	mu              sync.RWMutex
	cfg             Config
	path            string
	firstBootPW     string
	firstBootAPIKey string
	// desktopVersionFromEnv records that BOHRIUM_DESKTOP_VERSION supplied the
	// effective version, so the console can explain why the dropdown appears
	// pinned instead of silently ignoring an operator's edit.
	desktopVersionFromEnv bool
}

// Load reads config from <dataDir>/config.json (creating defaults on first boot)
// and applies environment variable overrides.
func Load() (*Manager, error) {
	dataDir := envOr("BOHRIUM_DATA_DIR", "data")
	absDataDir, err := filepath.Abs(dataDir)
	if err != nil {
		absDataDir = dataDir
	}
	if err := os.MkdirAll(absDataDir, 0o755); err != nil {
		return nil, fmt.Errorf("create data dir %s: %w", absDataDir, err)
	}

	cfgPath := filepath.Join(absDataDir, "config.json")
	cfg := defaultConfig(absDataDir)
	firstBoot := false

	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("read config %s: %w", cfgPath, err)
		}
		firstBoot = true
	} else {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return nil, fmt.Errorf("parse config %s: %w", cfgPath, err)
		}
		fillMissingDefaults(&cfg, absDataDir)
	}

	// Environment overrides (take precedence for container/server deployment).
	if v := strings.TrimSpace(os.Getenv("BOHRIUM_HOST")); v != "" {
		cfg.Host = v
	}
	if v := strings.TrimSpace(os.Getenv("BOHRIUM_PORT")); v != "" {
		if p, err := strconv.Atoi(v); err == nil && p > 0 && p <= 65535 {
			cfg.Port = p
		}
	}
	cfg.DataDir = absDataDir

	if v := strings.TrimSpace(os.Getenv("BOHRIUM_ADMIN_PASSWORD")); v != "" {
		cfg.AdminPassword = v
	} else if v := strings.TrimSpace(os.Getenv("ADMIN_PASSWORD")); v != "" {
		cfg.AdminPassword = v
	}
	if v := strings.TrimSpace(os.Getenv("BOHRIUM_SESSION_SECRET")); v != "" {
		cfg.SessionSecret = v
	}
	if v := strings.TrimSpace(os.Getenv("BOHRIUM_USER_AGENT")); v != "" {
		cfg.UserAgent = v
	}
	if v := strings.TrimSpace(os.Getenv("BOHRIUM_PROXY")); v != "" {
		cfg.ProxyURL = v
	} else if cfg.ProxyURL == "" {
		for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
			if p := strings.TrimSpace(os.Getenv(k)); p != "" {
				cfg.ProxyURL = p
				break
			}
		}
	}
	if v := strings.TrimSpace(os.Getenv("BOHRIUM_SCHEDULE_ENABLED")); v != "" {
		cfg.Schedule.Enabled = parseBool(v, cfg.Schedule.Enabled)
	}
	if v := strings.TrimSpace(os.Getenv("BOHRIUM_SCHEDULE_TIME")); v != "" {
		if ValidHHMM(v) {
			cfg.Schedule.TimeHHMM = v
		}
	}
	if v := strings.TrimSpace(os.Getenv("BOHRIUM_SCHEDULE_TZ")); v != "" {
		cfg.Schedule.Timezone = v
	}
	if v := strings.TrimSpace(os.Getenv("BOHRIUM_RECON_DIR")); v != "" {
		cfg.ReconDir = v
	}
	desktopVersionFromEnv := false
	if v := strings.TrimSpace(os.Getenv("BOHRIUM_DESKTOP_VERSION")); v != "" {
		// The desktop version selects which client build's request surface is
		// reproduced, so an unverified value is refused here exactly as it is in
		// the settings API and the console dropdown.
		if desktopcompat.IsSelectable(v) {
			cfg.DesktopVersion = v
			desktopVersionFromEnv = true
		} else {
			log.Printf("[config] ignoring unverified BOHRIUM_DESKTOP_VERSION=%q; using %s", v, cfg.EffectiveDesktopVersion())
		}
	}
	if v := strings.TrimSpace(os.Getenv("BOHRIUM_GATEWAY_ENABLED")); v != "" {
		cfg.Gateway.Enabled = parseBool(v, cfg.Gateway.Enabled)
	}
	if v := strings.TrimSpace(os.Getenv("BOHRIUM_GATEWAY_DEFAULT_MODEL")); v != "" {
		cfg.Gateway.DefaultModel = v
	}
	if v := strings.TrimSpace(os.Getenv("BOHRIUM_GATEWAY_ALLOW_NO_AUTH")); v != "" {
		cfg.Gateway.AllowNoAuth = parseBool(v, cfg.Gateway.AllowNoAuth)
	}
	if v := strings.TrimSpace(os.Getenv("BOHRIUM_GATEWAY_CORS_ORIGINS")); v != "" {
		cfg.Gateway.CORSOrigins = v
	}
	if v := strings.TrimSpace(os.Getenv("BOHRIUM_GATEWAY_PREFLIGHT")); v != "" {
		cfg.Gateway.PreflightMode = parseBool(v, cfg.Gateway.PreflightMode)
	}
	if v := strings.TrimSpace(os.Getenv("BOHRIUM_GATEWAY_SESSION_MIRROR")); v != "" {
		enabled := !strings.EqualFold(v, "false") && v != "0"
		cfg.Gateway.SessionMirror = &enabled
	}
	if v := strings.TrimSpace(os.Getenv("BOHRIUM_GATEWAY_OTLP_TRACES")); v != "" {
		enabled := !strings.EqualFold(v, "false") && v != "0"
		cfg.Gateway.Traces = &enabled
	}
	if v := strings.TrimSpace(os.Getenv("BOHRIUM_GATEWAY_SESSION_TITLE")); v != "" {
		enabled := !strings.EqualFold(v, "false") && v != "0"
		cfg.Gateway.SessionTitle = &enabled
	}
	if v := strings.TrimSpace(os.Getenv("BOHRIUM_GATEWAY_SCIMASTER_PROMPT")); v != "" {
		cfg.Gateway.SciMasterPrompt = parseBool(v, cfg.Gateway.SciMasterPrompt)
	}
	if v := strings.TrimSpace(os.Getenv("BOHRIUM_GATEWAY_RETENTION_DAYS")); v != "" {
		if d, err := strconv.Atoi(v); err == nil && d >= 1 && d <= 3650 {
			cfg.Gateway.AnalyticsRetentionDays = d
		}
	}
	if v := strings.TrimSpace(os.Getenv("BOHRIUM_API_KEYS")); v != "" {
		var envKeys []APIKey
		nowISO := time.Now().UTC().Format(time.RFC3339)
		for i, part := range strings.Split(v, ",") {
			k := strings.TrimSpace(part)
			if k == "" {
				continue
			}
			envKeys = append(envKeys, APIKey{
				ID:        fmt.Sprintf("env-%d", i+1),
				Name:      fmt.Sprintf("ENV Key #%d", i+1),
				Key:       k,
				CreatedAt: nowISO,
				Enabled:   true,
			})
		}
		if len(envKeys) > 0 {
			cfg.Gateway.APIKeys = envKeys
		}
	}

	generatedPW := ""
	if strings.TrimSpace(cfg.AdminPassword) == "" {
		cfg.AdminPassword = randomHex(12)
		generatedPW = cfg.AdminPassword
	}
	if strings.TrimSpace(cfg.SessionSecret) == "" {
		cfg.SessionSecret = randomHex(32)
	}
	configMutated := false
	generatedAPIKey := ""
	if strings.TrimSpace(cfg.Gateway.StoreID) == "" {
		cfg.Gateway.StoreID = NewUUIDv4()
		configMutated = true
	}
	if len(cfg.Gateway.APIKeys) == 0 {
		key := GenerateAPIKey()
		cfg.Gateway.APIKeys = []APIKey{{
			ID:        "key_" + randomHex(6),
			Name:      "Default Key",
			Key:       key,
			CreatedAt: time.Now().UTC().Format(time.RFC3339),
			Enabled:   true,
		}}
		generatedAPIKey = key
		configMutated = true
	}

	if err := os.MkdirAll(cfg.PDFCacheDir, 0o755); err != nil {
		return nil, fmt.Errorf("create pdf cache dir: %w", err)
	}
	if err := os.MkdirAll(cfg.LocalPDFDir, 0o755); err != nil {
		return nil, fmt.Errorf("create local pdf dir: %w", err)
	}

	m := &Manager{
		cfg:                   cfg,
		path:                  cfgPath,
		firstBootPW:           generatedPW,
		firstBootAPIKey:       generatedAPIKey,
		desktopVersionFromEnv: desktopVersionFromEnv,
	}
	if firstBoot || generatedPW != "" || configMutated {
		if err := m.saveLocked(); err != nil {
			return nil, fmt.Errorf("save initial config: %w", err)
		}
	}
	return m, nil
}

func defaultConfig(dataDir string) Config {
	return Config{
		Host:            "0.0.0.0",
		Port:            8788,
		DataDir:         dataDir,
		UserAgent:       chromehttp.DefaultChromeUA,
		PDFCacheDir:     filepath.Join(dataDir, "pdfs"),
		LocalPDFDir:     filepath.Join(dataDir, "custom_pdfs"),
		ReconDir:        filepath.Join("recon", "bohrium-web"),
		DesktopVersion:  desktopcompat.DefaultVersion(),
		TaskDelaySec:    3,
		CancelAfterMs:   450,
		MaxPDFSizeBytes: 25 * 1024 * 1024,
		Schedule: ScheduleConfig{
			Enabled:       true,
			TimeHHMM:      "08:15",
			Timezone:      "Asia/Shanghai",
			JitterMinutes: 15,
			AutoClaim:     true,
			AutoRefresh:   true,
		},
		Gateway: GatewayConfig{
			Enabled:                   true,
			DefaultModel:              "dspro-high",
			AllowNoAuth:               false,
			CORSOrigins:               "*",
			PreflightMode:             true,
			SciMasterPrompt:           true,
			AnalyticsRetentionDays:    DefaultAnalyticsRetentionDays,
			PhotonPerCNY:              DefaultPhotonPerCNY,
			ErrorCapture:              "full",
			ErrorCaptureMaxBytes:      DefaultErrorCaptureMaxBytes,
			ErrorCaptureTotalMaxBytes: DefaultErrorCaptureTotalMaxBytes,
			ErrorCaptureRetentionDays: DefaultErrorCaptureRetentionDays,
		},
	}
}

func fillMissingDefaults(cfg *Config, dataDir string) {
	def := defaultConfig(dataDir)
	if cfg.Host == "" {
		cfg.Host = def.Host
	}
	if cfg.Port <= 0 || cfg.Port > 65535 {
		cfg.Port = def.Port
	}
	if cfg.UserAgent == "" {
		cfg.UserAgent = def.UserAgent
	}
	if cfg.PDFCacheDir == "" {
		cfg.PDFCacheDir = def.PDFCacheDir
	}
	if cfg.LocalPDFDir == "" {
		cfg.LocalPDFDir = def.LocalPDFDir
	}
	if cfg.ReconDir == "" {
		cfg.ReconDir = def.ReconDir
	}
	// A hand-edited config.json may name a version this build has not verified.
	// Refuse it here so the request surface never drifts from an approved profile.
	if !desktopcompat.IsSelectable(cfg.DesktopVersion) {
		if strings.TrimSpace(cfg.DesktopVersion) != "" {
			log.Printf("[config] desktopVersion %q is not a verified profile; using %s", cfg.DesktopVersion, def.DesktopVersion)
		}
		cfg.DesktopVersion = def.DesktopVersion
	}
	if cfg.TaskDelaySec <= 0 {
		cfg.TaskDelaySec = def.TaskDelaySec
	}
	if cfg.CancelAfterMs <= 0 {
		cfg.CancelAfterMs = def.CancelAfterMs
	}
	if cfg.MaxPDFSizeBytes <= 0 {
		cfg.MaxPDFSizeBytes = def.MaxPDFSizeBytes
	}
	if !ValidHHMM(cfg.Schedule.TimeHHMM) {
		cfg.Schedule.TimeHHMM = def.Schedule.TimeHHMM
	}
	if cfg.Schedule.Timezone == "" {
		cfg.Schedule.Timezone = def.Schedule.Timezone
	}
	// Existing config files created before the OpenAI gateway was added won't have DefaultModel/StoreID set.
	if cfg.Gateway.DefaultModel == "" && cfg.Gateway.StoreID == "" && len(cfg.Gateway.APIKeys) == 0 {
		cfg.Gateway.Enabled = def.Gateway.Enabled
		cfg.Gateway.PreflightMode = def.Gateway.PreflightMode
		cfg.Gateway.SciMasterPrompt = def.Gateway.SciMasterPrompt
	}
	if strings.TrimSpace(cfg.Gateway.DefaultModel) == "" {
		cfg.Gateway.DefaultModel = def.Gateway.DefaultModel
	}
	if strings.TrimSpace(cfg.Gateway.CORSOrigins) == "" {
		cfg.Gateway.CORSOrigins = def.Gateway.CORSOrigins
	}
	if cfg.Gateway.AnalyticsRetentionDays <= 0 {
		cfg.Gateway.AnalyticsRetentionDays = DefaultAnalyticsRetentionDays
	}
	cfg.Gateway.BalanceCurrency = cfg.Gateway.EffectiveBalanceCurrency()
	cfg.Gateway.PhotonPerCNY = cfg.Gateway.EffectivePhotonPerCNY()
	switch strings.ToLower(strings.TrimSpace(cfg.Gateway.ErrorCapture)) {
	case "off", "summary", "full":
		cfg.Gateway.ErrorCapture = strings.ToLower(strings.TrimSpace(cfg.Gateway.ErrorCapture))
	default:
		cfg.Gateway.ErrorCapture = "full"
	}
	// Both evidence limits are clamped independently: an explicit legacy value
	// inside the allowed range is preserved, while a hand-edited outlier cannot
	// disable capture or blow up the database.
	if cfg.Gateway.ErrorCaptureMaxBytes <= 0 {
		cfg.Gateway.ErrorCaptureMaxBytes = DefaultErrorCaptureMaxBytes
	}
	cfg.Gateway.ErrorCaptureMaxBytes = clampInt(cfg.Gateway.ErrorCaptureMaxBytes, MinErrorCaptureMaxBytes, MaxErrorCaptureMaxBytes)
	if cfg.Gateway.ErrorCaptureTotalMaxBytes <= 0 {
		cfg.Gateway.ErrorCaptureTotalMaxBytes = DefaultErrorCaptureTotalMaxBytes
	}
	cfg.Gateway.ErrorCaptureTotalMaxBytes = clampInt(cfg.Gateway.ErrorCaptureTotalMaxBytes, MinErrorCaptureTotalMaxBytes, MaxErrorCaptureTotalMaxBytes)
	if cfg.Gateway.ErrorCaptureRetentionDays <= 0 {
		cfg.Gateway.ErrorCaptureRetentionDays = DefaultErrorCaptureRetentionDays
	}
	for i := range cfg.Gateway.APIKeys {
		cfg.Gateway.APIKeys[i].NormalizeQuotaMode()
	}
	cfg.Gateway.ModelAliases = NormalizeModelAliases(cfg.Gateway.ModelAliases)
}

func cloneConfig(src Config) Config {
	cp := src
	cloneBool := func(value *bool) *bool {
		if value == nil {
			return nil
		}
		copy := *value
		return &copy
	}
	cp.Gateway.SessionMirror = cloneBool(src.Gateway.SessionMirror)
	cp.Gateway.SessionTitle = cloneBool(src.Gateway.SessionTitle)
	cp.Gateway.Traces = cloneBool(src.Gateway.Traces)
	if src.Gateway.APIKeys != nil {
		cp.Gateway.APIKeys = make([]APIKey, len(src.Gateway.APIKeys))
		for i, key := range src.Gateway.APIKeys {
			cp.Gateway.APIKeys[i] = key
			cp.Gateway.APIKeys[i].AllowedModels = append([]string(nil), key.AllowedModels...)
		}
	}
	if src.Gateway.ModelEnabled != nil {
		cp.Gateway.ModelEnabled = make(map[string]bool, len(src.Gateway.ModelEnabled))
		for k, v := range src.Gateway.ModelEnabled {
			cp.Gateway.ModelEnabled[k] = v
		}
	}
	if src.Gateway.ModelAliases != nil {
		cp.Gateway.ModelAliases = make(map[string]string, len(src.Gateway.ModelAliases))
		for k, v := range src.Gateway.ModelAliases {
			cp.Gateway.ModelAliases[k] = v
		}
	}
	return cp
}

// Get returns a snapshot copy of the current configuration.
func (m *Manager) Get() Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return cloneConfig(m.cfg)
}

// Path returns the config.json file path.
func (m *Manager) Path() string {
	return m.path
}

// GeneratedPassword returns the password generated on first boot (empty if pre-configured).
func (m *Manager) GeneratedPassword() string {
	return m.firstBootPW
}

// GeneratedAPIKey returns the default OpenAI gateway API key generated on first boot/upgrade.
func (m *Manager) GeneratedAPIKey() string {
	return m.firstBootAPIKey
}

// DesktopVersionFromEnv reports whether BOHRIUM_DESKTOP_VERSION supplied the
// active desktop profile version instead of the persisted setting.
func (m *Manager) DesktopVersionFromEnv() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.desktopVersionFromEnv
}

// GenerateAPIKey creates a new random sk-brm-... API key.
func GenerateAPIKey() string {
	return "sk-brm-" + randomHex(24)
}

// NewUUIDv4 returns a canonical lowercase RFC 4122 UUIDv4 string.
func NewUUIDv4() string {
	return uuid.NewString()
}

// Update mutates the config via fn and atomically persists it to disk.
func (m *Manager) Update(fn func(*Config) error) (Config, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	next := cloneConfig(m.cfg)
	if err := fn(&next); err != nil {
		return cloneConfig(m.cfg), err
	}
	m.cfg = next
	if err := m.saveLocked(); err != nil {
		return cloneConfig(m.cfg), err
	}
	return cloneConfig(m.cfg), nil
}

func (m *Manager) saveLocked() error {
	data, err := json.MarshalIndent(m.cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.path)
}

// clampInt bounds v to [low, high]; a reversed range returns low so a
// misconfigured constant can never widen a limit.
func clampInt(v, low, high int) int {
	if high < low {
		return low
	}
	if v < low {
		return low
	}
	if v > high {
		return high
	}
	return v
}

// ValidHHMM checks whether s matches "HH:MM" in 24-hour format.
func ValidHHMM(s string) bool {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 2 || len(parts[0]) != 2 || len(parts[1]) != 2 {
		return false
	}
	h, err1 := strconv.Atoi(parts[0])
	min, err2 := strconv.Atoi(parts[1])
	return err1 == nil && err2 == nil && h >= 0 && h <= 23 && min >= 0 && min <= 59
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func parseBool(s string, fallback bool) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("crypto/rand failed: %v", err))
	}
	return hex.EncodeToString(b)
}
