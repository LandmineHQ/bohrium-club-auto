package store

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"

	"bohrium-club-auto/internal/deviceprofile"
)

const (
	// SessionBindingTTL is the strict hard upper bound (7 days) for OpenAI session-to-account bindings.
	SessionBindingTTL = 7 * 24 * time.Hour

	maxLogs            = 1000
	maxStoredResponses = 500
)

// AuthState persists a single Bohrium account's login session and JWT metadata.
type AuthState struct {
	Token         string    `json:"token"`
	UserID        int64     `json:"userId"`
	OrgID         int64     `json:"orgId"`
	UserType      int       `json:"userType"`
	Nickname      string    `json:"nickname"`
	Phone         string    `json:"phone,omitempty"`
	Email         string    `json:"email,omitempty"`
	Avatar        string    `json:"avatar,omitempty"`
	ClubBound     bool      `json:"clubBound"`
	ExpiresAt     time.Time `json:"expiresAt"`
	LastLoginAt   time.Time `json:"lastLoginAt"`
	LastRefreshAt time.Time `json:"lastRefreshAt"`
	LoginMethod   string    `json:"loginMethod"` // "wechat_qr" | "oauth_google" | ... | "manual_token" | "password"
}

// Account represents a managed Bohrium account stored in SQLite.
// Newly logged-in accounts default to PoolEnabled=false and must be explicitly added to the OpenAI routing pool.
type Account struct {
	ID               string    `json:"id"`
	UserID           int64     `json:"userId"`
	OrgID            int64     `json:"orgId"`
	UserType         int       `json:"userType"`
	Label            string    `json:"label"`
	Nickname         string    `json:"nickname"`
	Phone            string    `json:"phone,omitempty"`
	Email            string    `json:"email,omitempty"`
	Avatar           string    `json:"avatar,omitempty"`
	Token            string    `json:"token,omitempty"`
	LoginMethod      string    `json:"loginMethod"`
	ClubBound        bool      `json:"clubBound"`
	ExpiresAt        time.Time `json:"expiresAt"`
	LastLoginAt      time.Time `json:"lastLoginAt"`
	LastRefreshAt    time.Time `json:"lastRefreshAt"`
	StoreID          string    `json:"storeId"`
	PoolEnabled      bool      `json:"poolEnabled"`
	PoolOrder        int       `json:"poolOrder"`
	CheckinEnabled   bool      `json:"checkinEnabled"`
	PhotonBalance    float64   `json:"photonBalance"`
	OrgBalance       float64   `json:"orgBalance"`
	WalletBalanceCNY float64   `json:"walletBalanceCny"`
	BalanceUpdatedAt time.Time `json:"balanceUpdatedAt,omitempty"`
	// EffectiveBalanceEstimate is the settlement-adjusted combined photon total.
	// It is only meaningful on top of a real snapshot (BalanceUpdatedAt); a nil
	// value means no settlement has moved the balance since the last live query.
	EffectiveBalanceEstimate *float64  `json:"effectiveBalanceEstimate,omitempty"`
	BalanceEstimatedAt       time.Time `json:"balanceEstimatedAt,omitempty"`
	HealthStatus             string    `json:"healthStatus"` // "active" | "expired" | "insufficient" | "cooldown"
	CooldownUntil            time.Time `json:"cooldownUntil,omitempty"`
	LastError                string    `json:"lastError,omitempty"`
	LastScheduledDay         string    `json:"lastScheduledDay,omitempty"`
	LastRunAt                time.Time `json:"lastRunAt,omitempty"`
	LastRunSummary           string    `json:"lastRunSummary,omitempty"`
	// DeviceProfile is the stable per-account Web fingerprint. It is assigned once
	// at account creation and only changes when an operator saves an edit or asks
	// for a new random profile.
	DeviceProfile deviceprofile.Profile `json:"deviceProfile"`
	CreatedAt     time.Time             `json:"createdAt"`
	UpdatedAt     time.Time             `json:"updatedAt"`
}

// AuthState projects Account credentials into AuthState.
func (a Account) AuthState() AuthState {
	return AuthState{
		Token:         a.Token,
		UserID:        a.UserID,
		OrgID:         a.OrgID,
		UserType:      a.UserType,
		Nickname:      a.Nickname,
		Phone:         a.Phone,
		Email:         a.Email,
		Avatar:        a.Avatar,
		ClubBound:     a.ClubBound,
		ExpiresAt:     a.ExpiresAt,
		LastLoginAt:   a.LastLoginAt,
		LastRefreshAt: a.LastRefreshAt,
		LoginMethod:   a.LoginMethod,
	}
}

// EffectiveBalance returns total spendable photons used for weighted routing.
// When settlements have consumed photons since the last live query, the stored
// estimate of the combined total is authoritative; the personal and organization
// fields stay exactly as the live query returned them, because a settlement does
// not reveal how upstream split the charge between the two buckets.
func (a Account) EffectiveBalance() float64 {
	if a.EffectiveBalanceEstimate != nil && !a.BalanceUpdatedAt.IsZero() {
		return math.Max(0, *a.EffectiveBalanceEstimate)
	}
	total := 0.0
	if a.PhotonBalance > 0 {
		total += a.PhotonBalance
	}
	if a.OrgBalance > 0 {
		total += a.OrgBalance
	}
	return total
}

// BalanceIsEstimate reports whether EffectiveBalance currently comes from local
// settlement accounting rather than a live upstream reading.
func (a Account) BalanceIsEstimate() bool {
	return a.EffectiveBalanceEstimate != nil && !a.BalanceUpdatedAt.IsZero()
}

// DisplayName returns the user-friendly name for UI & logs.
func (a Account) DisplayName() string {
	if s := strings.TrimSpace(a.Label); s != "" {
		return s
	}
	if s := strings.TrimSpace(a.Nickname); s != "" {
		return s
	}
	if a.UserID > 0 {
		return fmt.Sprintf("UID %d", a.UserID)
	}
	return a.ID
}

// IsHealthyForPool reports whether this account is currently eligible to receive OpenAI gateway traffic.
func (a Account) IsHealthyForPool(now time.Time) bool {
	if !a.PoolEnabled || strings.TrimSpace(a.Token) == "" {
		return false
	}
	if a.HealthStatus == "expired" {
		return false
	}
	if !a.ExpiresAt.IsZero() && !a.ExpiresAt.After(now) {
		return false
	}
	if !a.CooldownUntil.IsZero() && a.CooldownUntil.After(now) {
		return false
	}
	return true
}

// Redacted returns a copy of Account with its raw JWT token masked for safe API exposure.
func (a Account) Redacted() Account {
	cp := a
	if len(cp.Token) > 16 {
		cp.Token = cp.Token[:8] + "..." + cp.Token[len(cp.Token)-6:]
	} else if cp.Token != "" {
		cp.Token = "***"
	}
	return cp
}

// RunLog records a single automation action or task execution (optionally tagged to a specific account).
type RunLog struct {
	ID         string         `json:"id"`
	AccountID  string         `json:"accountId,omitempty"`
	AccountUID int64          `json:"accountUid,omitempty"`
	Nickname   string         `json:"nickname,omitempty"`
	Timestamp  time.Time      `json:"timestamp"`
	Trigger    string         `json:"trigger"` // "manual" | "schedule" | "system"
	Action     string         `json:"action"`  // "claim_all" | "claim_one" | "task_run" | "run_all" | "refresh_token" | "login" | "recon"
	TaskKey    string         `json:"taskKey,omitempty"`
	TaskTitle  string         `json:"taskTitle,omitempty"`
	Success    bool           `json:"success"`
	Skipped    bool           `json:"skipped,omitempty"`
	Message    string         `json:"message"`
	DurationMs int64          `json:"durationMs"`
	Meta       map[string]any `json:"meta,omitempty"`
}

// SessionBinding stores a 7-day-TTL OpenAI session-hash to account routing binding in SQLite.
type SessionBinding struct {
	SessionHash      string    `json:"sessionHash"`
	AccountID        string    `json:"accountId"`
	SciXSessionID    string    `json:"scixSessionId"`
	SciXRunID        string    `json:"scixRunId,omitempty"`
	SessionCreatedAt string    `json:"sessionCreatedAt"`
	ModelHint        string    `json:"modelHint,omitempty"`
	HitCount         int64     `json:"hitCount"`
	CreatedAt        time.Time `json:"createdAt"`
	LastUsedAt       time.Time `json:"lastUsedAt"`
	ExpiresAt        time.Time `json:"expiresAt"`

	// Enriched metadata populated when listing bindings for the Web Console.
	AccountLabel    string `json:"accountLabel,omitempty"`
	AccountNickname string `json:"accountNickname,omitempty"`
	AccountUID      int64  `json:"accountUid,omitempty"`
}

// ResponseRecord stores an OpenAI Responses API turn in SQLite, linked to its owning account and session hash.
type ResponseRecord struct {
	ID                 string           `json:"id"`
	PreviousResponseID string           `json:"previous_response_id,omitempty"`
	AccountID          string           `json:"account_id,omitempty"`
	SessionHash        string           `json:"session_hash,omitempty"`
	Model              string           `json:"model"`
	Instructions       *string          `json:"instructions,omitempty"`
	InputItems         []map[string]any `json:"input_items"`
	OutputItems        []map[string]any `json:"output_items"`
	Response           map[string]any   `json:"response"`
	CreatedAt          time.Time        `json:"created_at"`
}

// Store manages thread-safe SQLite persistence for multi-account state, OpenAI session bindings,
// Responses API chains, and execution logs.
type Store struct {
	mu      sync.Mutex
	db      *sql.DB
	dbPath  string
	dataDir string
	// legacyUserAgent is the Web User-Agent accounts created before device
	// profiles existed were already sending. It backfills those rows so an
	// upgrade never changes a live account's fingerprint.
	legacyUserAgent string
}

// Open initializes (or opens) <dataDir>/bohrium.db in WAL mode, creates schema idempotently,
// migrates any legacy single-account state.json / responses.json once, and purges expired bindings.
func Open(dataDir string) (*Store, error) {
	return OpenWithOptions(dataDir, "")
}

// OpenWithOptions is Open with the Web User-Agent that pre-existing accounts were
// already using. Accounts created before device profiles existed are backfilled
// with that value, so an upgrade never changes a live account's fingerprint.
// New accounts still receive a randomly chosen profile from the login path.
func OpenWithOptions(dataDir, legacyUserAgent string) (*Store, error) {
	var dsn, dbPath string
	if strings.TrimSpace(dataDir) == "" {
		dsn = "file::memory:?cache=shared&_pragma=foreign_keys(ON)&_pragma=busy_timeout(5000)"
	} else {
		if err := os.MkdirAll(dataDir, 0o755); err != nil {
			return nil, fmt.Errorf("create store dir: %w", err)
		}
		dbPath = filepath.Join(dataDir, "bohrium.db")
		// Forward slashes keep SQLite URI clean on Windows.
		uriPath := filepath.ToSlash(dbPath)
		dsn = fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_pragma=synchronous(NORMAL)", uriPath)
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", dbPath, err)
	}
	// Single connection serializes writers cleanly in pure-Go SQLite without SQLITE_BUSY contention.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite %s: %w", dbPath, err)
	}
	if dbPath != "" {
		_ = os.Chmod(dbPath, 0o600)
	}

	s := &Store{
		db:              db,
		dbPath:          dbPath,
		dataDir:         dataDir,
		legacyUserAgent: strings.TrimSpace(legacyUserAgent),
	}
	if err := s.initSchema(); err != nil {
		_ = db.Close()
		return nil, err
	}
	if dataDir != "" {
		_ = s.migrateLegacyFiles(dataDir)
	}
	// The legacy JSON import inserts accounts after initSchema has run, so the
	// backfill is applied once more to cover those rows. It only touches rows with
	// an empty profile, so a second pass is harmless.
	if err := s.ensureDeviceProfileColumn(s.legacyUserAgent); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate accounts device profile: %w", err)
	}
	_, _ = s.PurgeExpiredSessionBindings(time.Now().UTC())
	return s, nil
}

// Close cleanly closes the underlying SQLite database handle.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// DBPath returns the SQLite database file path (empty for in-memory stores).
func (s *Store) DBPath() string {
	return s.dbPath
}

func newUUIDv4() string {
	return uuid.NewString()
}

func toUnix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UTC().Unix()
}

func fromUnix(sec int64) time.Time {
	if sec <= 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0).UTC()
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func isErrNoRows(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}
