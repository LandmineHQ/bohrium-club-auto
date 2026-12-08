package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"bohrium-club-auto/internal/deviceprofile"
)

const accountColumns = `
	id, user_id, org_id, user_type, label, nickname, phone, email, avatar,
	token, login_method, club_bound, expires_at, last_login_at, last_refresh_at,
	store_id, pool_enabled, pool_order, checkin_enabled,
	photon_balance, org_balance, wallet_balance_cny, balance_updated_at,
	effective_balance, balance_estimated_at,
	health_status, cooldown_until, last_error,
	last_scheduled_day, last_run_at, last_run_summary,
	device_profile_json,
	created_at, updated_at
`

func scanAccount(scanner interface{ Scan(dest ...any) error }) (*Account, error) {
	var (
		a                                                                         Account
		clubBound, poolEnabled, checkinEnabled                                    int
		expSec, loginSec, refreshSec, balSec, coolSec, runSec, createdSec, updSec int64
		deviceJSON                                                                string
		estimateJSON                                                              sql.NullFloat64
		estimatedSec                                                              int64
	)
	err := scanner.Scan(
		&a.ID, &a.UserID, &a.OrgID, &a.UserType, &a.Label, &a.Nickname, &a.Phone, &a.Email, &a.Avatar,
		&a.Token, &a.LoginMethod, &clubBound, &expSec, &loginSec, &refreshSec,
		&a.StoreID, &poolEnabled, &a.PoolOrder, &checkinEnabled,
		&a.PhotonBalance, &a.OrgBalance, &a.WalletBalanceCNY, &balSec,
		&estimateJSON, &estimatedSec,
		&a.HealthStatus, &coolSec, &a.LastError,
		&a.LastScheduledDay, &runSec, &a.LastRunSummary,
		&deviceJSON,
		&createdSec, &updSec,
	)
	if err != nil {
		return nil, err
	}
	a.ClubBound = clubBound != 0
	a.PoolEnabled = poolEnabled != 0
	a.CheckinEnabled = checkinEnabled != 0
	a.ExpiresAt = fromUnix(expSec)
	a.LastLoginAt = fromUnix(loginSec)
	a.LastRefreshAt = fromUnix(refreshSec)
	a.BalanceUpdatedAt = fromUnix(balSec)
	if estimateJSON.Valid {
		value := estimateJSON.Float64
		a.EffectiveBalanceEstimate = &value
	}
	a.BalanceEstimatedAt = fromUnix(estimatedSec)
	a.CooldownUntil = fromUnix(coolSec)
	a.LastRunAt = fromUnix(runSec)
	a.CreatedAt = fromUnix(createdSec)
	a.UpdatedAt = fromUnix(updSec)
	if a.HealthStatus == "" {
		a.HealthStatus = "active"
	}
	profile, err := decodeDeviceProfile(deviceJSON)
	if err != nil {
		return nil, fmt.Errorf("account %s device profile: %w", a.ID, err)
	}
	a.DeviceProfile = profile
	return &a, nil
}

// decodeDeviceProfile parses the stored profile column. A corrupt value is
// reported as an error rather than replaced with a random profile: silently
// assigning new hardware to an existing account would defeat the purpose of
// persisting it.
func decodeDeviceProfile(raw string) (deviceprofile.Profile, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		// The column is filled during migration; an empty value here means the row
		// was written outside the normal path. Fall back to the legacy default so
		// the account stays usable without inventing a new fingerprint.
		return deviceprofile.LegacyDefault(""), nil
	}
	var p deviceprofile.Profile
	if err := json.Unmarshal([]byte(trimmed), &p); err != nil {
		return deviceprofile.Profile{}, fmt.Errorf("invalid device profile JSON: %w", err)
	}
	if p.IsZero() {
		return deviceprofile.LegacyDefault(""), nil
	}
	return p.Normalize(), nil
}

func encodeDeviceProfile(p deviceprofile.Profile) (string, error) {
	if p.IsZero() {
		p = deviceprofile.LegacyDefault("")
	}
	encoded, err := json.Marshal(p.Normalize())
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

// ListAccounts returns all stored accounts ordered by pool status, pool order, and creation time.
func (s *Store) ListAccounts() ([]Account, error) {
	rows, err := s.db.Query(`SELECT ` + accountColumns + ` FROM accounts ORDER BY pool_enabled DESC, pool_order ASC, created_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Account, 0)
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

// ListPoolAccounts returns accounts that have been explicitly dragged into the OpenAI routing pool.
func (s *Store) ListPoolAccounts() ([]Account, error) {
	rows, err := s.db.Query(`SELECT ` + accountColumns + ` FROM accounts WHERE pool_enabled = 1 ORDER BY pool_order ASC, created_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Account, 0)
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

// GetAccount fetches a single account by internal ID.
func (s *Store) GetAccount(id string) (*Account, bool, error) {
	row := s.db.QueryRow(`SELECT `+accountColumns+` FROM accounts WHERE id = ?`, strings.TrimSpace(id))
	a, err := scanAccount(row)
	if isErrNoRows(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return a, true, nil
}

// GetAccountByUserID fetches an account by its Bohrium numeric UID.
func (s *Store) GetAccountByUserID(uid int64) (*Account, bool, error) {
	row := s.db.QueryRow(`SELECT `+accountColumns+` FROM accounts WHERE user_id = ?`, uid)
	a, err := scanAccount(row)
	if isErrNoRows(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return a, true, nil
}

// UpsertAccountFromAuth inserts a brand-new Bohrium account (with PoolEnabled=false and a fresh UUIDv4 StoreID)
// or refreshes credentials of an existing account matching auth.UserID while preserving pool/check-in settings.
// A brand-new account receives a randomly chosen device profile.
func (s *Store) UpsertAccountFromAuth(auth AuthState, defaultLabel string) (*Account, bool, error) {
	return s.upsertAccountInternal(auth, defaultLabel, "", deviceprofile.Profile{})
}

// UpsertAccountWithProfile is UpsertAccountFromAuth with the device profile a
// login flow already chose. The candidate applies only when the account is new:
// re-authenticating an existing account must keep the profile it has, because the
// device did not change just because the token did.
func (s *Store) UpsertAccountWithProfile(auth AuthState, defaultLabel string, candidate deviceprofile.Profile) (*Account, bool, error) {
	return s.upsertAccountInternal(auth, defaultLabel, "", candidate)
}

func (s *Store) upsertAccountInternal(auth AuthState, defaultLabel, preferredStoreID string, candidate deviceprofile.Profile) (*Account, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	nowSec := now.Unix()
	var existing *Account
	if auth.UserID > 0 {
		row := s.db.QueryRow(`SELECT `+accountColumns+` FROM accounts WHERE user_id = ?`, auth.UserID)
		if a, err := scanAccount(row); err == nil {
			existing = a
		}
	}

	if existing != nil {
		updated, err := s.updateAccountFromAuthLocked(existing, auth, defaultLabel)
		return updated, false, err
	}

	// New account: unique ID, unique StoreID, PoolEnabled=false by default!
	id := ""
	if auth.UserID > 0 {
		id = fmt.Sprintf("acc_u%d", auth.UserID)
	} else {
		id = "acc_" + strings.ReplaceAll(newUUIDv4()[:12], "-", "")
	}
	storeID := strings.TrimSpace(preferredStoreID)
	if storeID == "" {
		storeID = newUUIDv4()
	}
	label := strings.TrimSpace(defaultLabel)
	if auth.LastLoginAt.IsZero() {
		auth.LastLoginAt = now
	}
	// A new account gets the login flow's candidate; when none was supplied
	// (legacy callers, tests) it draws one now. Both paths produce a valid
	// profile, and a draw failure falls back to the documented default rather
	// than leaving the column empty.
	profile := candidate.Normalize()
	if profile.IsZero() {
		drawn, err := deviceprofile.Random()
		if err != nil {
			profile = deviceprofile.Default()
		} else {
			profile = drawn
		}
	}
	if err := profile.Validate(); err != nil {
		return nil, false, fmt.Errorf("new account device profile: %w", err)
	}
	deviceJSON, err := encodeDeviceProfile(profile)
	if err != nil {
		return nil, false, err
	}

	_, err = s.db.Exec(`
		INSERT INTO accounts (
			id, user_id, org_id, user_type, label, nickname, phone, email, avatar,
			token, login_method, club_bound, expires_at, last_login_at, last_refresh_at,
			store_id, pool_enabled, pool_order, checkin_enabled,
			device_profile_json,
			health_status, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, 1, ?, 'active', ?, ?)
	`,
		id, auth.UserID, auth.OrgID, auth.UserType, label, auth.Nickname, auth.Phone, auth.Email, auth.Avatar,
		auth.Token, auth.LoginMethod, boolToInt(auth.ClubBound), toUnix(auth.ExpiresAt), toUnix(auth.LastLoginAt), toUnix(auth.LastRefreshAt),
		storeID, deviceJSON, nowSec, nowSec,
	)
	if err != nil {
		return nil, false, fmt.Errorf("insert account %s: %w", id, err)
	}
	created, _, err := s.GetAccount(id)
	return created, true, err
}

// updateAccountFromAuthLocked applies refreshed credentials to an already persisted account.
// The caller must hold s.mu; only an UPDATE is issued, so a concurrently deleted account can never
// be recreated by a late token-refresh write-back.
func (s *Store) updateAccountFromAuthLocked(existing *Account, auth AuthState, defaultLabel string) (*Account, error) {
	label := existing.Label
	if strings.TrimSpace(defaultLabel) != "" {
		label = strings.TrimSpace(defaultLabel)
	}
	nick := auth.Nickname
	if nick == "" {
		nick = existing.Nickname
	}
	phone := auth.Phone
	if phone == "" {
		phone = existing.Phone
	}
	email := auth.Email
	if email == "" {
		email = existing.Email
	}
	avatar := auth.Avatar
	if avatar == "" {
		avatar = existing.Avatar
	}
	method := auth.LoginMethod
	if method == "" {
		method = existing.LoginMethod
	}
	lastLogin := auth.LastLoginAt
	if lastLogin.IsZero() {
		lastLogin = existing.LastLoginAt
	}
	lastRefresh := auth.LastRefreshAt
	if lastRefresh.IsZero() {
		lastRefresh = existing.LastRefreshAt
	}
	storeID := existing.StoreID
	if storeID == "" {
		storeID = newUUIDv4()
	}

	_, err := s.db.Exec(`
			UPDATE accounts SET
				org_id = ?, user_type = ?, label = ?, nickname = ?, phone = ?, email = ?, avatar = ?,
				token = ?, login_method = ?, club_bound = ?, expires_at = ?, last_login_at = ?, last_refresh_at = ?,
				store_id = ?, health_status = 'active', cooldown_until = 0, last_error = '', updated_at = ?
			WHERE id = ?
		`,
		auth.OrgID, auth.UserType, label, nick, phone, email, avatar,
		auth.Token, method, boolToInt(auth.ClubBound), toUnix(auth.ExpiresAt), toUnix(lastLogin), toUnix(lastRefresh),
		storeID, time.Now().UTC().Unix(), existing.ID,
	)
	if err != nil {
		return nil, fmt.Errorf("update account %s: %w", existing.ID, err)
	}
	updated, _, err := s.GetAccount(existing.ID)
	return updated, err
}

// UpdateAccountSettings updates mutable per-account settings (label, poolEnabled, poolOrder, checkinEnabled).
func (s *Store) UpdateAccountSettings(id string, label *string, poolEnabled *bool, poolOrder *int, checkinEnabled *bool) (*Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	acc, ok, err := s.GetAccount(id)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("账号不存在: %s", id)
	}
	if label != nil {
		acc.Label = strings.TrimSpace(*label)
	}
	if poolEnabled != nil {
		acc.PoolEnabled = *poolEnabled
	}
	if poolOrder != nil {
		acc.PoolOrder = *poolOrder
	}
	if checkinEnabled != nil {
		acc.CheckinEnabled = *checkinEnabled
	}
	_, err = s.db.Exec(`
		UPDATE accounts SET label = ?, pool_enabled = ?, pool_order = ?, checkin_enabled = ?, updated_at = ?
		WHERE id = ?
	`, acc.Label, boolToInt(acc.PoolEnabled), acc.PoolOrder, boolToInt(acc.CheckinEnabled), time.Now().UTC().Unix(), acc.ID)
	if err != nil {
		return nil, err
	}
	updated, _, err := s.GetAccount(acc.ID)
	return updated, err
}

// SetPoolMembership atomically sets which accounts are in the OpenAI routing pool and their display order.
// Accounts not listed in poolIDs are removed from the pool (pool_enabled=0) and will no longer receive OpenAI traffic.
func (s *Store) SetPoolMembership(poolIDs []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	nowSec := time.Now().UTC().Unix()
	if _, err := tx.Exec(`UPDATE accounts SET pool_enabled = 0, pool_order = 0, updated_at = ?`, nowSec); err != nil {
		return err
	}
	seen := make(map[string]bool, len(poolIDs))
	order := 1
	for _, rawID := range poolIDs {
		id := strings.TrimSpace(rawID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if _, err := tx.Exec(`UPDATE accounts SET pool_enabled = 1, pool_order = ?, updated_at = ? WHERE id = ?`, order, nowSec, id); err != nil {
			return err
		}
		order++
	}
	return tx.Commit()
}

// UpdateAccountBalance persists the latest photon/org/wallet balance snapshot for an account.
// If the account was marked insufficient/cooldown and now has spendable balance, health is restored to active.
func (s *Store) UpdateAccountBalance(id string, photon, org, walletCNY float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	nowSec := time.Now().UTC().Unix()
	effective := photon
	if org > 0 {
		effective += org
	}
	if effective > 0 {
		_, err := s.db.Exec(`
			UPDATE accounts SET
				photon_balance = ?, org_balance = ?, wallet_balance_cny = ?, balance_updated_at = ?,
				effective_balance = NULL, balance_estimated_at = 0, balance_consumed = 0,
				health_status = CASE WHEN health_status IN ('insufficient','cooldown') THEN 'active' ELSE health_status END,
				cooldown_until = CASE WHEN health_status IN ('insufficient','cooldown') THEN 0 ELSE cooldown_until END,
				last_error = CASE WHEN health_status IN ('insufficient','cooldown') THEN '' ELSE last_error END,
				updated_at = ?
			WHERE id = ?
		`, photon, org, walletCNY, nowSec, nowSec, id)
		return err
	}
	_, err := s.db.Exec(`
		UPDATE accounts SET
			photon_balance = ?, org_balance = ?, wallet_balance_cny = ?, balance_updated_at = ?,
			effective_balance = NULL, balance_estimated_at = 0, balance_consumed = 0,
			updated_at = ?
		WHERE id = ?
	`, photon, org, walletCNY, nowSec, nowSec, id)
	return err
}

// UpdateAccountHealth marks an account's health status, error note, and optional cooldown window.
func (s *Store) UpdateAccountHealth(id, healthStatus, lastError string, cooldownUntil time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if healthStatus == "" {
		healthStatus = "active"
	}
	_, err := s.db.Exec(`
		UPDATE accounts SET health_status = ?, last_error = ?, cooldown_until = ?, updated_at = ?
		WHERE id = ?
	`, healthStatus, lastError, toUnix(cooldownUntil), time.Now().UTC().Unix(), id)
	return err
}

// UpdateAccountCheckin records the latest daily check-in completion date and summary for an account.
func (s *Store) UpdateAccountCheckin(id, day, summary string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	nowSec := time.Now().UTC().Unix()
	_, err := s.db.Exec(`
		UPDATE accounts SET last_scheduled_day = ?, last_run_at = ?, last_run_summary = ?, updated_at = ?
		WHERE id = ?
	`, day, nowSec, summary, nowSec, id)
	return err
}

// DeleteAccount removes an account and cascades deletion of its session bindings.
func (s *Store) DeleteAccount(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`DELETE FROM accounts WHERE id = ?`, strings.TrimSpace(id))
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("账号不存在: %s", id)
	}
	return nil
}

// AccountBindingCounts returns the number of active (non-expired) session bindings per account ID.
func (s *Store) AccountBindingCounts(now time.Time) (map[string]int, error) {
	rows, err := s.db.Query(`SELECT account_id, COUNT(*) FROM session_bindings WHERE expires_at > ? GROUP BY account_id`, now.UTC().Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]int)
	for rows.Next() {
		var id string
		var cnt int
		if err := rows.Scan(&id, &cnt); err == nil {
			out[id] = cnt
		}
	}
	return out, rows.Err()
}

// AppendLog persists a new run/action log entry and trims old entries beyond maxLogs.
func (s *Store) AppendLog(entry RunLog) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry.Timestamp.IsZero() {
		entry.Timestamp = time.Now().UTC()
	}
	if entry.ID == "" {
		entry.ID = fmt.Sprintf("log_%d_%s", entry.Timestamp.UnixNano(), newUUIDv4()[:6])
	}
	metaBytes := []byte("{}")
	if len(entry.Meta) > 0 {
		if b, err := json.Marshal(entry.Meta); err == nil {
			metaBytes = b
		}
	}
	_, err := s.db.Exec(`
		INSERT OR REPLACE INTO run_logs (
			id, account_id, account_uid, nickname, timestamp, trigger, action,
			task_key, task_title, success, skipped, message, duration_ms, meta_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		entry.ID, entry.AccountID, entry.AccountUID, entry.Nickname, entry.Timestamp.UTC().UnixNano(),
		entry.Trigger, entry.Action, entry.TaskKey, entry.TaskTitle,
		boolToInt(entry.Success), boolToInt(entry.Skipped), entry.Message, entry.DurationMs, string(metaBytes),
	)
	if err != nil {
		return err
	}
	_, _ = s.db.Exec(`DELETE FROM run_logs WHERE id NOT IN (SELECT id FROM run_logs ORDER BY timestamp DESC LIMIT ?)`, maxLogs)
	return nil
}

// GetLogs returns up to limit recent logs across all accounts (newest first).
func (s *Store) GetLogs(limit int) []RunLog {
	return s.GetLogsFiltered("", limit)
}

// GetLogsFiltered returns up to limit recent logs optionally scoped to a single accountID.
func (s *Store) GetLogsFiltered(accountID string, limit int) []RunLog {
	if limit <= 0 || limit > maxLogs {
		limit = 100
	}
	var (
		rows *sql.Rows
		err  error
	)
	if strings.TrimSpace(accountID) != "" {
		rows, err = s.db.Query(`
			SELECT id, account_id, account_uid, nickname, timestamp, trigger, action,
			       task_key, task_title, success, skipped, message, duration_ms, meta_json
			FROM run_logs WHERE account_id = ? ORDER BY timestamp DESC LIMIT ?
		`, strings.TrimSpace(accountID), limit)
	} else {
		rows, err = s.db.Query(`
			SELECT id, account_id, account_uid, nickname, timestamp, trigger, action,
			       task_key, task_title, success, skipped, message, duration_ms, meta_json
			FROM run_logs ORDER BY timestamp DESC LIMIT ?
		`, limit)
	}
	if err != nil {
		return []RunLog{}
	}
	defer rows.Close()

	out := make([]RunLog, 0, limit)
	for rows.Next() {
		var (
			e        RunLog
			tsNano   int64
			succ, sk int
			metaStr  string
		)
		if err := rows.Scan(
			&e.ID, &e.AccountID, &e.AccountUID, &e.Nickname, &tsNano, &e.Trigger, &e.Action,
			&e.TaskKey, &e.TaskTitle, &succ, &sk, &e.Message, &e.DurationMs, &metaStr,
		); err != nil {
			continue
		}
		e.Timestamp = time.Unix(0, tsNano).UTC()
		e.Success = succ != 0
		e.Skipped = sk != 0
		if metaStr != "" && metaStr != "{}" {
			_ = json.Unmarshal([]byte(metaStr), &e.Meta)
		}
		out = append(out, e)
	}
	return out
}
