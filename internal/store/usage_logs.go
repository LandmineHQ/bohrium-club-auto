package store

import (
	"fmt"
	"strings"
	"time"
)

// ensureUsageColumns idempotently migrates existing SQLite databases that created
// gateway_usage_logs prior to detailed sub2api-style columns.
func (s *Store) ensureUsageColumns() error {
	rows, err := s.db.Query(`PRAGMA table_info(gateway_usage_logs)`)
	if err != nil {
		return err
	}
	existing := make(map[string]bool)
	for rows.Next() {
		var (
			cid       int
			name, typ string
			notnull   int
			dflt      any
			pk        int
		)
		if rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk) == nil {
			existing[strings.ToLower(name)] = true
		}
	}
	_ = rows.Close()

	migrations := []struct {
		col string
		def string
	}{
		{"requested_model", "TEXT NOT NULL DEFAULT ''"},
		{"reasoning_effort", "TEXT NOT NULL DEFAULT ''"},
		{"bridged", "INTEGER NOT NULL DEFAULT 0"},
		{"session_hash", "TEXT NOT NULL DEFAULT ''"},
		{"request_id", "TEXT NOT NULL DEFAULT ''"},
		{"client_ip", "TEXT NOT NULL DEFAULT ''"},
		{"user_agent", "TEXT NOT NULL DEFAULT ''"},
		{"has_tools", "INTEGER NOT NULL DEFAULT 0"},
		{"has_vision", "INTEGER NOT NULL DEFAULT 0"},
		{"preflight_mode", "TEXT NOT NULL DEFAULT ''"},
		{"sci_master_prompt", "INTEGER NOT NULL DEFAULT 0"},
		{"usage_multiplier", "REAL NOT NULL DEFAULT 0"},
		{"weighted_tokens", "REAL NOT NULL DEFAULT 0"},
		{"first_token_ms", "INTEGER NOT NULL DEFAULT 0"},
		{"upstream_wait_ms", "INTEGER NOT NULL DEFAULT 0"},
		{"first_byte_ms", "INTEGER NOT NULL DEFAULT 0"},
		{"router_ms", "INTEGER NOT NULL DEFAULT 0"},
		{"delay_cause", "TEXT NOT NULL DEFAULT ''"},
		{"run_id", "TEXT NOT NULL DEFAULT ''"},
		{"photon_cost", "REAL"},
		{"photon_state", "TEXT NOT NULL DEFAULT ''"},
		{"photon_currency", "TEXT NOT NULL DEFAULT ''"},
		{"error_origin", "TEXT NOT NULL DEFAULT ''"},
		{"error_stage", "TEXT NOT NULL DEFAULT ''"},
		{"error_code", "TEXT NOT NULL DEFAULT ''"},
		{"upstream_status", "INTEGER NOT NULL DEFAULT 0"},
		{"upstream_code", "TEXT NOT NULL DEFAULT ''"},
		{"request_group", "TEXT NOT NULL DEFAULT ''"},
		{"attempt_index", "INTEGER NOT NULL DEFAULT 0"},
		{"counted", "INTEGER NOT NULL DEFAULT 1"},
	}
	for _, m := range migrations {
		if existing[m.col] {
			continue
		}
		if _, err := s.db.Exec(fmt.Sprintf(`ALTER TABLE gateway_usage_logs ADD COLUMN %s %s`, m.col, m.def)); err != nil {
			return err
		}
	}
	// These indexes reference migrated columns, so they must be created after the ALTERs
	// above: an older database has the table but not the columns, and CREATE INDEX inside
	// the main DDL block would fail there with "no such column" before this runs.
	for _, idx := range []string{
		`CREATE INDEX IF NOT EXISTS idx_usage_origin_created ON gateway_usage_logs(error_origin, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_usage_code_created ON gateway_usage_logs(error_code, created_at DESC)`,
	} {
		if _, err := s.db.Exec(idx); err != nil {
			return err
		}
	}
	return nil
}

// usageSelectColumns lists every column in the exact order scanUsageRecord
// expects. Changing one without the other silently shifts fields into the wrong
// struct members, so keep the two lists side by side when editing either.
const usageSelectColumns = `
	id, created_at, api_key_id, api_key_name, account_id, account_label,
	model, requested_model, reasoning_effort, endpoint, upstream_api, bridged,
	routing_mode, session_hash, request_id, client_ip, user_agent,
	stream, has_tools, has_vision, preflight_mode, sci_master_prompt,
	usage_multiplier, weighted_tokens, status, first_token_ms, duration_ms,
	upstream_wait_ms, first_byte_ms, router_ms, delay_cause,
	prompt_tokens, completion_tokens, reasoning_tokens, cached_tokens, total_tokens, error,
	run_id, COALESCE(photon_cost, -1), photon_state, photon_currency,
	error_origin, error_stage, error_code, upstream_status, upstream_code,
	request_group, attempt_index, counted
`

func scanUsageRecord(scanner interface{ Scan(dest ...any) error }) (GatewayUsageRecord, error) {
	var (
		r                                                        GatewayUsageRecord
		tsSec                                                    int64
		bridged, stream, hasTools, hasVision, sciMasterPromptInt int
		countedInt                                               int
	)
	err := scanner.Scan(
		&r.ID, &tsSec, &r.APIKeyID, &r.APIKeyName, &r.AccountID, &r.AccountLabel,
		&r.Model, &r.RequestedModel, &r.ReasoningEffort, &r.Endpoint, &r.UpstreamAPI, &bridged,
		&r.RoutingMode, &r.SessionHash, &r.RequestID, &r.ClientIP, &r.UserAgent,
		&stream, &hasTools, &hasVision, &r.PreflightMode, &sciMasterPromptInt,
		&r.UsageMultiplier, &r.WeightedTokens, &r.Status, &r.FirstTokenMs, &r.DurationMs,
		&r.UpstreamWaitMs, &r.FirstByteMs, &r.RouterMs, &r.DelayCause,
		&r.PromptTokens, &r.CompletionTokens, &r.ReasoningTokens, &r.CachedTokens, &r.TotalTokens, &r.Error,
		&r.RunID, &r.PhotonCost, &r.PhotonState, &r.PhotonCurrency,
		&r.ErrorOrigin, &r.ErrorStage, &r.ErrorCode, &r.UpstreamStatus, &r.UpstreamCode,
		&r.RequestGroup, &r.AttemptIndex, &countedInt,
	)
	if err != nil {
		return r, err
	}
	r.CreatedAt = time.Unix(tsSec, 0).UTC()
	r.Bridged = bridged != 0
	r.Stream = stream != 0
	r.HasTools = hasTools != 0
	r.HasVision = hasVision != 0
	r.SciMasterPrompt = sciMasterPromptInt != 0
	r.Uncounted = countedInt == 0
	if r.TotalTokens == 0 && (r.PromptTokens > 0 || r.CompletionTokens > 0) {
		r.TotalTokens = r.PromptTokens + r.CompletionTokens
	}
	// -1 is the sentinel for "no photon cost recorded"; expose it as zero so the
	// API never reports a negative photon amount.
	if r.PhotonCost < 0 {
		r.PhotonCost = 0
	}
	if r.WeightedTokens == 0 && r.TotalTokens > 0 {
		mult := r.UsageMultiplier
		if mult <= 0 {
			mult = 1
		}
		r.WeightedTokens = round1(float64(r.TotalTokens) * mult)
	}
	return r, nil
}

// RecordGatewayUsage writes a single OpenAI gateway request record to SQLite.
func (s *Store) RecordGatewayUsage(rec GatewayUsageRecord) error {
	if s == nil || s.db == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now().UTC()
	}
	if rec.ID == "" {
		rec.ID = fmt.Sprintf("u_%d_%s", rec.CreatedAt.UnixNano(), newUUIDv4()[:8])
	}
	if rec.TotalTokens == 0 && (rec.PromptTokens > 0 || rec.CompletionTokens > 0) {
		rec.TotalTokens = rec.PromptTokens + rec.CompletionTokens
	}
	if rec.WeightedTokens == 0 && rec.TotalTokens > 0 {
		mult := rec.UsageMultiplier
		if mult <= 0 {
			mult = 1
		}
		rec.WeightedTokens = round1(float64(rec.TotalTokens) * mult)
	}
	rec.APIKeyID = strings.TrimSpace(rec.APIKeyID)
	if rec.APIKeyID == "" {
		rec.APIKeyID = "default"
	}
	if strings.TrimSpace(rec.APIKeyName) == "" {
		rec.APIKeyName = rec.APIKeyID
	}
	if len(rec.UserAgent) > 256 {
		rec.UserAgent = rec.UserAgent[:256]
	}
	if len(rec.Error) > 512 {
		rec.Error = rec.Error[:512]
	}

	if rec.PhotonState != "" {
		if err := validatePhotonObservation(rec.PhotonState, rec.PhotonCost); err != nil {
			return err
		}
	}
	// Initial known costs use the same transactional accounting path as polling.
	photonState, photonCost := rec.PhotonState, rec.PhotonCost
	if photonStateRank(photonState) > 0 {
		rec.PhotonState, rec.PhotonCost = PhotonStatePending, 0
	}
	rec.RunID = strings.TrimSpace(rec.RunID)
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.Exec(`
		INSERT OR IGNORE INTO gateway_usage_logs (
			id, created_at, api_key_id, api_key_name, account_id, account_label,
			model, requested_model, reasoning_effort, endpoint, upstream_api, bridged,
			routing_mode, session_hash, request_id, client_ip, user_agent,
			stream, has_tools, has_vision, preflight_mode, sci_master_prompt,
			usage_multiplier, weighted_tokens, status, first_token_ms, duration_ms,
			prompt_tokens, completion_tokens, reasoning_tokens, cached_tokens, total_tokens, error,
			run_id, photon_cost, photon_state, photon_currency,
			error_origin, error_stage, error_code, upstream_status, upstream_code,
			request_group, attempt_index, counted, upstream_wait_ms, first_byte_ms, router_ms, delay_cause
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		rec.ID, rec.CreatedAt.UTC().Unix(), rec.APIKeyID, rec.APIKeyName, rec.AccountID, rec.AccountLabel,
		rec.Model, rec.RequestedModel, rec.ReasoningEffort, rec.Endpoint, rec.UpstreamAPI, boolToInt(rec.Bridged),
		rec.RoutingMode, rec.SessionHash, rec.RequestID, rec.ClientIP, rec.UserAgent,
		boolToInt(rec.Stream), boolToInt(rec.HasTools), boolToInt(rec.HasVision), rec.PreflightMode, boolToInt(rec.SciMasterPrompt),
		rec.UsageMultiplier, rec.WeightedTokens, rec.Status, rec.FirstTokenMs, rec.DurationMs,
		rec.PromptTokens, rec.CompletionTokens, rec.ReasoningTokens, rec.CachedTokens, rec.TotalTokens, rec.Error,
		rec.RunID, rec.photonCostArg(), rec.PhotonState, rec.PhotonCurrency,
		rec.ErrorOrigin, rec.ErrorStage, rec.ErrorCode, rec.UpstreamStatus, rec.UpstreamCode,
		rec.RequestGroup, rec.AttemptIndex, boolToInt(!rec.Uncounted),
		rec.UpstreamWaitMs, rec.FirstByteMs, rec.RouterMs, rec.DelayCause,
	)
	if err != nil {
		return err
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if inserted == 0 {
		return tx.Commit()
	}
	if rec.RunID != "" {
		if _, err := tx.Exec(`INSERT INTO gateway_photon_requests (request_id, api_key_id, run_id, account_id, created_at) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(request_id) DO NOTHING`, rec.ID, rec.APIKeyID, rec.RunID, rec.AccountID, rec.CreatedAt.UTC().Unix()); err != nil {
			return err
		}
		var ownerKey, ownerRun, ownerAccount string
		if err := tx.QueryRow(`SELECT api_key_id, run_id, COALESCE(account_id, '') FROM gateway_photon_requests WHERE request_id = ?`, rec.ID).Scan(&ownerKey, &ownerRun, &ownerAccount); err != nil {
			return err
		}
		if ownerKey != rec.APIKeyID || ownerRun != rec.RunID {
			return fmt.Errorf("gateway request ID %q belongs to another billing identity", rec.ID)
		}
		if ownerAccount == "" && strings.TrimSpace(rec.AccountID) != "" {
			if _, err := tx.Exec(`UPDATE gateway_photon_requests SET account_id = ? WHERE request_id = ?`, strings.TrimSpace(rec.AccountID), rec.ID); err != nil {
				return err
			}
		}
	}
	// Rejections decided before routing keep a row but must not accumulate key
	// usage, otherwise rate-limiting a caller would consume its own quota.
	if !rec.Uncounted {
		if _, err := tx.Exec(`
			INSERT INTO gateway_key_usage_totals (api_key_id, request_count, total_tokens, last_used_at)
			VALUES (?, 1, ?, ?)
			ON CONFLICT(api_key_id) DO UPDATE SET
				request_count = request_count + 1,
				total_tokens = total_tokens + excluded.total_tokens,
				last_used_at = MAX(last_used_at, excluded.last_used_at)
		`, rec.APIKeyID, rec.TotalTokens, rec.CreatedAt.UTC().Unix()); err != nil {
			return err
		}
	}
	if photonStateRank(photonState) > 0 {
		if err := updateGatewayUsagePhoton(tx, rec.ID, rec.AccountID, photonState, photonCost); err != nil {
			return err
		}
	} else if rec.RunID != "" {
		// A replay of an already observed run starts out shared immediately.
		if err := updateGatewayUsagePhoton(tx, rec.ID, rec.AccountID, rec.PhotonState, 0); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// PurgeExpiredGatewayUsage removes usage rows older than retentionDays (relative to now).
func (s *Store) PurgeExpiredGatewayUsage(now time.Time, retentionDays int) (int64, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}
	if retentionDays <= 0 {
		retentionDays = 180
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cutoff := now.UTC().AddDate(0, 0, -retentionDays).Unix()

	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`DELETE FROM gateway_usage_logs WHERE created_at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// ClearGatewayUsage deletes analytics history without resetting key quota accounting.
func (s *Store) ClearGatewayUsage() (int64, error) {
	return s.ClearGatewayUsageInTimezone(time.Now().UTC(), "Asia/Shanghai")
}

// ClearGatewayUsageInTimezone durably captures the current-day counters before
// deleting all request logs. Repeating the operation is idempotent per log row.
func (s *Store) ClearGatewayUsageInTimezone(now time.Time, timezone string) (int64, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	dayStart := gatewayDayStart(now, timezone)
	if _, err := tx.Exec(`
		INSERT INTO gateway_key_daily_baselines (api_key_id, day_start, request_count, total_tokens)
		SELECT CASE WHEN api_key_id = '' THEN 'default' ELSE api_key_id END,
		       ?, COUNT(*),
		       COALESCE(SUM(CASE WHEN total_tokens > 0 THEN total_tokens ELSE prompt_tokens + completion_tokens END), 0)
		FROM gateway_usage_logs WHERE created_at >= ? AND counted = 1
		GROUP BY CASE WHEN api_key_id = '' THEN 'default' ELSE api_key_id END
		ON CONFLICT(api_key_id, day_start) DO UPDATE SET
			request_count = request_count + excluded.request_count,
			total_tokens = total_tokens + excluded.total_tokens
	`, dayStart, dayStart); err != nil {
		return 0, err
	}
	res, err := tx.Exec(`DELETE FROM gateway_usage_logs`)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if _, err := tx.Exec(`DELETE FROM gateway_error_events`); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// RecentGatewayUsage returns the latest N usage records from SQLite (newest first).
func (s *Store) RecentGatewayUsage(limit int) []GatewayUsageRecord {
	if s == nil || s.db == nil {
		return nil
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.Query(`SELECT `+usageSelectColumns+` FROM gateway_usage_logs ORDER BY created_at DESC, rowid DESC LIMIT ?`, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()

	out := make([]GatewayUsageRecord, 0, limit)
	for rows.Next() {
		r, err := scanUsageRecord(rows)
		if err != nil {
			continue
		}
		out = append(out, r)
	}
	return out
}

// ListGatewayUsageLogs returns a filtered, paginated slice of detailed usage logs (newest first).
func (s *Store) ListGatewayUsageLogs(opts UsageLogsQueryOptions) (*UsageLogsPage, error) {
	nowUTC := opts.Now
	if nowUTC.IsZero() {
		nowUTC = time.Now().UTC()
	}
	tzName := strings.TrimSpace(opts.Timezone)
	if tzName == "" {
		tzName = "Asia/Shanghai"
	}
	loc, err := time.LoadLocation(tzName)
	if err != nil {
		loc = time.FixedZone("CST", 8*3600)
	}
	nowLocal := nowUTC.In(loc)

	page := opts.Page
	if page < 1 {
		page = 1
	}
	pageSize := opts.PageSize
	if pageSize <= 0 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}

	var (
		clauses []string
		args    []any
	)
	if opts.RangeDays == 1 {
		fromSec := nowLocal.Truncate(time.Hour).Add(-23 * time.Hour).UTC().Unix()
		clauses = append(clauses, "created_at >= ?")
		args = append(args, fromSec)
	} else if opts.RangeDays > 1 {
		y, m, d := nowLocal.Date()
		fromSec := time.Date(y, m, d, 0, 0, 0, 0, loc).AddDate(0, 0, -(opts.RangeDays - 1)).UTC().Unix()
		clauses = append(clauses, "created_at >= ?")
		args = append(args, fromSec)
	}
	if k := strings.TrimSpace(opts.APIKeyID); k != "" {
		clauses = append(clauses, "api_key_id = ?")
		args = append(args, k)
	}
	if m := strings.TrimSpace(opts.Model); m != "" {
		clauses = append(clauses, "model = ?")
		args = append(args, m)
	}
	if a := strings.TrimSpace(opts.AccountID); a != "" {
		clauses = append(clauses, "account_id = ?")
		args = append(args, a)
	}
	switch strings.ToLower(strings.TrimSpace(opts.Status)) {
	case "success":
		clauses = append(clauses, "status >= 200 AND status < 300 AND error = ''")
	case "error":
		clauses = append(clauses, "(status < 200 OR status >= 300 OR error != '')")
	}
	if o := strings.TrimSpace(opts.Origin); o != "" && !strings.EqualFold(o, "all") {
		clauses = append(clauses, "error_origin = ?")
		args = append(args, o)
	}
	if st := strings.TrimSpace(opts.Stage); st != "" && !strings.EqualFold(st, "all") {
		clauses = append(clauses, "error_stage = ?")
		args = append(args, st)
	}
	if code := strings.TrimSpace(opts.Code); code != "" {
		clauses = append(clauses, "error_code = ?")
		args = append(args, code)
	}
	switch strings.ToLower(strings.TrimSpace(opts.Stream)) {
	case "true", "1", "sse":
		clauses = append(clauses, "stream = 1")
	case "false", "0", "json":
		clauses = append(clauses, "stream = 0")
	}
	if q := strings.TrimSpace(opts.Query); q != "" {
		like := "%" + q + "%"
		clauses = append(clauses, `(
			client_ip LIKE ? OR user_agent LIKE ? OR model LIKE ? OR requested_model LIKE ? OR
			api_key_name LIKE ? OR account_label LIKE ? OR request_id LIKE ? OR session_hash LIKE ? OR
			error LIKE ? OR error_code LIKE ? OR error_stage LIKE ? OR error_origin LIKE ?
		)`)
		for i := 0; i < 12; i++ {
			args = append(args, like)
		}
	}

	whereSQL := ""
	if len(clauses) > 0 {
		whereSQL = " WHERE " + strings.Join(clauses, " AND ")
	}

	var total int64
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM gateway_usage_logs`+whereSQL, args...).Scan(&total); err != nil {
		return nil, err
	}

	totalPages := int((total + int64(pageSize) - 1) / int64(pageSize))
	if totalPages == 0 {
		totalPages = 1
	}
	if page > totalPages {
		page = totalPages
	}
	offset := (page - 1) * pageSize

	queryArgs := append(append([]any{}, args...), pageSize, offset)
	rows, err := s.db.Query(
		`SELECT `+usageSelectColumns+` FROM gateway_usage_logs`+whereSQL+` ORDER BY created_at DESC, rowid DESC LIMIT ? OFFSET ?`,
		queryArgs...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]GatewayUsageRecord, 0, pageSize)
	for rows.Next() {
		r, err := scanUsageRecord(rows)
		if err != nil {
			continue
		}
		items = append(items, r)
	}
	return &UsageLogsPage{
		Items:      items,
		Total:      total,
		Page:       page,
		PageSize:   pageSize,
		TotalPages: totalPages,
	}, rows.Err()
}
