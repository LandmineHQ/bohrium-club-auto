package store

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func (s *Store) initSchema() error {
	const ddl = `
CREATE TABLE IF NOT EXISTS meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS accounts (
    id                 TEXT PRIMARY KEY,
    user_id            INTEGER NOT NULL UNIQUE,
    org_id             INTEGER NOT NULL DEFAULT 0,
    user_type          INTEGER NOT NULL DEFAULT 0,
    label              TEXT NOT NULL DEFAULT '',
    nickname           TEXT NOT NULL DEFAULT '',
    phone              TEXT NOT NULL DEFAULT '',
    email              TEXT NOT NULL DEFAULT '',
    avatar             TEXT NOT NULL DEFAULT '',
    token              TEXT NOT NULL,
    login_method       TEXT NOT NULL DEFAULT '',
    club_bound         INTEGER NOT NULL DEFAULT 0,
    expires_at         INTEGER NOT NULL DEFAULT 0,
    last_login_at      INTEGER NOT NULL DEFAULT 0,
    last_refresh_at    INTEGER NOT NULL DEFAULT 0,
    store_id           TEXT NOT NULL,
    pool_enabled       INTEGER NOT NULL DEFAULT 0,
    pool_order         INTEGER NOT NULL DEFAULT 0,
    checkin_enabled    INTEGER NOT NULL DEFAULT 1,
    photon_balance     REAL NOT NULL DEFAULT 0,
    org_balance        REAL NOT NULL DEFAULT 0,
    wallet_balance_cny REAL NOT NULL DEFAULT 0,
    balance_updated_at INTEGER NOT NULL DEFAULT 0,
    health_status      TEXT NOT NULL DEFAULT 'active',
    cooldown_until     INTEGER NOT NULL DEFAULT 0,
    last_error         TEXT NOT NULL DEFAULT '',
    last_scheduled_day TEXT NOT NULL DEFAULT '',
    last_run_at        INTEGER NOT NULL DEFAULT 0,
    last_run_summary   TEXT NOT NULL DEFAULT '',
    created_at         INTEGER NOT NULL,
    updated_at         INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS session_bindings (
    session_hash       TEXT PRIMARY KEY,
    account_id         TEXT NOT NULL,
    scix_session_id    TEXT NOT NULL,
    scix_run_id        TEXT NOT NULL DEFAULT '',
    session_created_at TEXT NOT NULL,
    model_hint         TEXT NOT NULL DEFAULT '',
    hit_count          INTEGER NOT NULL DEFAULT 1,
    created_at         INTEGER NOT NULL,
    last_used_at       INTEGER NOT NULL,
    expires_at         INTEGER NOT NULL,
    FOREIGN KEY(account_id) REFERENCES accounts(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_session_bindings_expires ON session_bindings(expires_at);
CREATE INDEX IF NOT EXISTS idx_session_bindings_account ON session_bindings(account_id);

CREATE TABLE IF NOT EXISTS responses (
    id                   TEXT PRIMARY KEY,
    previous_response_id TEXT NOT NULL DEFAULT '',
    account_id           TEXT NOT NULL DEFAULT '',
    session_hash         TEXT NOT NULL DEFAULT '',
    model                TEXT NOT NULL,
    instructions         TEXT,
    input_items_json     TEXT NOT NULL,
    output_items_json    TEXT NOT NULL,
    response_json        TEXT NOT NULL,
    created_at           INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_responses_created ON responses(created_at);

CREATE TABLE IF NOT EXISTS run_logs (
    id          TEXT PRIMARY KEY,
    account_id  TEXT NOT NULL DEFAULT '',
    account_uid INTEGER NOT NULL DEFAULT 0,
    nickname    TEXT NOT NULL DEFAULT '',
    timestamp   INTEGER NOT NULL,
    trigger     TEXT NOT NULL,
    action      TEXT NOT NULL,
    task_key    TEXT NOT NULL DEFAULT '',
    task_title  TEXT NOT NULL DEFAULT '',
    success     INTEGER NOT NULL DEFAULT 0,
    skipped     INTEGER NOT NULL DEFAULT 0,
    message     TEXT NOT NULL DEFAULT '',
    duration_ms INTEGER NOT NULL DEFAULT 0,
    meta_json   TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX IF NOT EXISTS idx_run_logs_ts ON run_logs(timestamp DESC);
CREATE INDEX IF NOT EXISTS idx_run_logs_acc ON run_logs(account_id, timestamp DESC);

CREATE TABLE IF NOT EXISTS gateway_usage_logs (
    id                TEXT PRIMARY KEY,
    created_at        INTEGER NOT NULL,
    api_key_id        TEXT NOT NULL DEFAULT '',
    api_key_name      TEXT NOT NULL DEFAULT '',
    account_id        TEXT NOT NULL DEFAULT '',
    account_label     TEXT NOT NULL DEFAULT '',
    model             TEXT NOT NULL DEFAULT '',
    requested_model   TEXT NOT NULL DEFAULT '',
    reasoning_effort  TEXT NOT NULL DEFAULT '',
    endpoint          TEXT NOT NULL DEFAULT '',
    upstream_api      TEXT NOT NULL DEFAULT '',
    bridged           INTEGER NOT NULL DEFAULT 0,
    routing_mode      TEXT NOT NULL DEFAULT '',
    session_hash      TEXT NOT NULL DEFAULT '',
    request_id        TEXT NOT NULL DEFAULT '',
    client_ip         TEXT NOT NULL DEFAULT '',
    user_agent        TEXT NOT NULL DEFAULT '',
    stream            INTEGER NOT NULL DEFAULT 0,
    has_tools         INTEGER NOT NULL DEFAULT 0,
    has_vision        INTEGER NOT NULL DEFAULT 0,
    preflight_mode    TEXT NOT NULL DEFAULT '',
    sci_master_prompt INTEGER NOT NULL DEFAULT 0,
    usage_multiplier  REAL NOT NULL DEFAULT 0,
    weighted_tokens   REAL NOT NULL DEFAULT 0,
    status            INTEGER NOT NULL DEFAULT 0,
    first_token_ms    INTEGER NOT NULL DEFAULT 0,
    duration_ms       INTEGER NOT NULL DEFAULT 0,
    router_ms         INTEGER NOT NULL DEFAULT 0,
    upstream_wait_ms  INTEGER NOT NULL DEFAULT 0,
    first_byte_ms     INTEGER NOT NULL DEFAULT 0,
    delay_cause       TEXT NOT NULL DEFAULT '',
    prompt_tokens     INTEGER NOT NULL DEFAULT 0,
    completion_tokens INTEGER NOT NULL DEFAULT 0,
    reasoning_tokens  INTEGER NOT NULL DEFAULT 0,
    cached_tokens     INTEGER NOT NULL DEFAULT 0,
    total_tokens      INTEGER NOT NULL DEFAULT 0,
    error             TEXT NOT NULL DEFAULT '',
    error_origin      TEXT NOT NULL DEFAULT '',
    error_stage       TEXT NOT NULL DEFAULT '',
    error_code        TEXT NOT NULL DEFAULT '',
    upstream_status   INTEGER NOT NULL DEFAULT 0,
    upstream_code     TEXT NOT NULL DEFAULT '',
    request_group     TEXT NOT NULL DEFAULT '',
    attempt_index     INTEGER NOT NULL DEFAULT 0,
    counted           INTEGER NOT NULL DEFAULT 1
);
CREATE INDEX IF NOT EXISTS idx_usage_created ON gateway_usage_logs(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_usage_key_created ON gateway_usage_logs(api_key_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_usage_model_created ON gateway_usage_logs(model, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_usage_account_created ON gateway_usage_logs(account_id, created_at DESC);

CREATE TABLE IF NOT EXISTS gateway_error_events (
    request_id             TEXT PRIMARY KEY,
    created_at             INTEGER NOT NULL,
    origin                 TEXT NOT NULL DEFAULT '',
    stage                  TEXT NOT NULL DEFAULT '',
    code                   TEXT NOT NULL DEFAULT '',
    request_json           TEXT NOT NULL DEFAULT '',
    upstream_request_json  TEXT NOT NULL DEFAULT '',
    upstream_response_text TEXT NOT NULL DEFAULT '',
    attempt_chain_json     TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_error_events_created ON gateway_error_events(created_at DESC);

CREATE TABLE IF NOT EXISTS gateway_key_usage_totals (
    api_key_id    TEXT PRIMARY KEY,
    request_count INTEGER NOT NULL DEFAULT 0,
    total_tokens  INTEGER NOT NULL DEFAULT 0,
    last_used_at  INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS gateway_key_daily_baselines (
    api_key_id    TEXT NOT NULL,
    day_start     INTEGER NOT NULL,
    request_count INTEGER NOT NULL DEFAULT 0,
    total_tokens  INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (api_key_id, day_start)
);

CREATE TABLE IF NOT EXISTS gateway_photon_runs (
    api_key_id   TEXT NOT NULL DEFAULT '',
    run_id       TEXT NOT NULL,
    request_id   TEXT NOT NULL DEFAULT '',
    cost         REAL NOT NULL DEFAULT 0,
    photon_state TEXT NOT NULL DEFAULT 'settled',
    created_at   INTEGER NOT NULL DEFAULT 0,
    updated_at   INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (api_key_id, run_id)
);
-- Billing identities outlive analytics rows, including explicit history clears.
CREATE TABLE IF NOT EXISTS gateway_photon_requests (
    request_id TEXT PRIMARY KEY,
    api_key_id TEXT NOT NULL,
    run_id     TEXT NOT NULL,
    created_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS gateway_key_photon_totals (
    api_key_id   TEXT PRIMARY KEY,
    photon_total REAL NOT NULL DEFAULT 0,
    updated_at   INTEGER NOT NULL DEFAULT 0
);
`
	if _, err := s.db.Exec(ddl); err != nil {
		return fmt.Errorf("init sqlite schema: %w", err)
	}
	if err := s.ensureSciXSessionTable(); err != nil {
		return err
	}
	if err := s.ensureServiceRunTable(); err != nil {
		return err
	}
	if err := s.ensureToolCallTable(); err != nil {
		return err
	}
	if err := s.ensureUsageColumns(); err != nil {
		return fmt.Errorf("migrate gateway_usage_logs columns: %w", err)
	}
	if err := s.backfillGatewayKeyUsageTotals(); err != nil {
		return fmt.Errorf("backfill gateway key usage totals: %w", err)
	}
	// The column exists before the accounting migration, because that migration
	// reads and writes it, and again afterwards, because its legacy rebuild
	// branch recreates gateway_photon_runs from an older table shape. Both calls
	// are idempotent.
	if err := s.ensurePhotonLedgerColumns(); err != nil {
		return fmt.Errorf("migrate gateway photon ledger columns: %w", err)
	}
	if err := s.migrateGatewayPhotonAccounting(); err != nil {
		return fmt.Errorf("migrate gateway photon accounting: %w", err)
	}
	if err := s.ensurePhotonLedgerColumns(); err != nil {
		return fmt.Errorf("migrate gateway photon ledger columns: %w", err)
	}
	if err := s.backfillPhotonLedgerTimestamps(); err != nil {
		return fmt.Errorf("backfill gateway photon ledger timestamps: %w", err)
	}
	return nil
}

// migrateLegacyFiles performs a one-time lossless import of legacy data/state.json and data/responses.json.
// Migrated legacy accounts always start with PoolEnabled=false (requiring explicit opt-in into the OpenAI pool).
func (s *Store) migrateLegacyFiles(dataDir string) error {
	var done string
	err := s.db.QueryRow(`SELECT value FROM meta WHERE key = 'migrated_legacy_v1'`).Scan(&done)
	if err == nil && done == "1" {
		return nil
	}

	var migratedAccID string
	legacyStatePath := filepath.Join(dataDir, "state.json")
	if raw, rErr := os.ReadFile(legacyStatePath); rErr == nil && len(raw) > 0 {
		var legacy struct {
			Auth             AuthState `json:"auth"`
			LastScheduledDay string    `json:"lastScheduledDay"`
			LastRunAt        time.Time `json:"lastRunAt"`
			LastRunSummary   string    `json:"lastRunSummary"`
			Logs             []RunLog  `json:"logs"`
		}
		if json.Unmarshal(raw, &legacy) == nil {
			if strings.TrimSpace(legacy.Auth.Token) != "" {
				// Preserve legacy gateway.storeId if available in data/config.json.
				legacyStoreID := readLegacyStoreID(filepath.Join(dataDir, "config.json"))
				acc, _, uErr := s.upsertAccountInternal(legacy.Auth, "", legacyStoreID)
				if uErr == nil && acc != nil {
					migratedAccID = acc.ID
					if legacy.LastScheduledDay != "" || !legacy.LastRunAt.IsZero() {
						_, _ = s.db.Exec(
							`UPDATE accounts SET last_scheduled_day = ?, last_run_at = ?, last_run_summary = ? WHERE id = ?`,
							legacy.LastScheduledDay, toUnix(legacy.LastRunAt), legacy.LastRunSummary, acc.ID,
						)
					}
				}
			}
			// Import legacy run logs (oldest -> newest so timestamps stay intact).
			for i := len(legacy.Logs) - 1; i >= 0; i-- {
				entry := legacy.Logs[i]
				if entry.AccountID == "" && migratedAccID != "" {
					entry.AccountID = migratedAccID
					entry.AccountUID = legacy.Auth.UserID
					entry.Nickname = legacy.Auth.Nickname
				}
				_ = s.AppendLog(entry)
			}
		}
	}

	legacyRespPath := filepath.Join(dataDir, "responses.json")
	if raw, rErr := os.ReadFile(legacyRespPath); rErr == nil && len(raw) > 0 {
		var disk struct {
			Order   []string                   `json:"order"`
			Records map[string]*ResponseRecord `json:"records"`
		}
		if json.Unmarshal(raw, &disk) == nil && len(disk.Records) > 0 {
			for _, id := range disk.Order {
				rec := disk.Records[id]
				if rec == nil || rec.ID == "" {
					continue
				}
				if rec.AccountID == "" && migratedAccID != "" {
					rec.AccountID = migratedAccID
				}
				_ = s.SaveResponse(rec)
			}
		}
	}

	_, _ = s.db.Exec(`INSERT OR REPLACE INTO meta(key, value) VALUES ('migrated_legacy_v1', '1')`)
	return nil
}

func readLegacyStoreID(cfgPath string) string {
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return ""
	}
	var partial struct {
		Gateway struct {
			StoreID string `json:"storeId"`
		} `json:"gateway"`
	}
	if json.Unmarshal(raw, &partial) == nil {
		return strings.TrimSpace(partial.Gateway.StoreID)
	}
	return ""
}
