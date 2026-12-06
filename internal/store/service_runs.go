package store

import (
	"database/sql"
	"strings"
	"time"
)

// Service run lifecycle states persisted in gateway_service_runs.
const (
	ServiceRunStateOpen    = "open"
	ServiceRunStateClosing = "closing"
)

// ServiceRun represents one debounced billing bucket shared by standalone native
// service calls (/v1/tools/search, /v1/images/generations, /v1/images/edits) for
// an API key. Rows persist across restarts so open buckets resume timing and
// expired or closing buckets are guaranteed to settle.
type ServiceRun struct {
	RunID          string
	BucketKey      string
	APIKeyID       string
	AccountID      string
	SessionID      string
	SessionCreated string
	State          string
	OpenedAt       time.Time
	LastUsedAt     time.Time
	FlushAt        time.Time
	MaxExpiresAt   time.Time
	SuccessCount   int
	FailureCount   int
	CancelledCount int
	LastCallID     string
	OwnerRequestID string
	UpdatedAt      time.Time
}

func (s *Store) ensureServiceRunTable() error {
	if s == nil || s.db == nil {
		return nil
	}
	const ddl = `
CREATE TABLE IF NOT EXISTS gateway_service_runs (
	run_id           TEXT PRIMARY KEY,
	bucket_key       TEXT NOT NULL,
	api_key_id       TEXT NOT NULL,
	account_id       TEXT NOT NULL,
	session_id       TEXT NOT NULL,
	session_created  TEXT NOT NULL,
	state            TEXT NOT NULL DEFAULT 'open',
	opened_at        INTEGER NOT NULL,
	last_used_at     INTEGER NOT NULL,
	flush_at         INTEGER NOT NULL,
	max_expires_at   INTEGER NOT NULL,
	success_count    INTEGER NOT NULL DEFAULT 0,
	failure_count    INTEGER NOT NULL DEFAULT 0,
	cancelled_count  INTEGER NOT NULL DEFAULT 0,
	last_call_id     TEXT NOT NULL DEFAULT '',
	owner_request_id TEXT NOT NULL DEFAULT '',
	updated_at       INTEGER NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_service_runs_open_bucket
	ON gateway_service_runs(bucket_key) WHERE state = 'open';
CREATE INDEX IF NOT EXISTS idx_service_runs_flush
	ON gateway_service_runs(state, flush_at);
CREATE INDEX IF NOT EXISTS idx_service_runs_key_state
	ON gateway_service_runs(api_key_id, state);
`
	_, err := s.db.Exec(ddl)
	return err
}

const serviceRunSelectColumns = `
	run_id, bucket_key, api_key_id, account_id, session_id, session_created, state,
	opened_at, last_used_at, flush_at, max_expires_at,
	success_count, failure_count, cancelled_count, last_call_id, owner_request_id, updated_at
`

func scanServiceRun(scanner interface{ Scan(dest ...any) error }) (ServiceRun, error) {
	var (
		r                                        ServiceRun
		openedMs, usedMs, flushMs, maxMs, updMs  int64
	)
	err := scanner.Scan(
		&r.RunID, &r.BucketKey, &r.APIKeyID, &r.AccountID, &r.SessionID, &r.SessionCreated, &r.State,
		&openedMs, &usedMs, &flushMs, &maxMs,
		&r.SuccessCount, &r.FailureCount, &r.CancelledCount, &r.LastCallID, &r.OwnerRequestID, &updMs,
	)
	if err != nil {
		return ServiceRun{}, err
	}
	r.RunID = strings.TrimSpace(r.RunID)
	r.BucketKey = strings.TrimSpace(r.BucketKey)
	r.APIKeyID = strings.TrimSpace(r.APIKeyID)
	r.AccountID = strings.TrimSpace(r.AccountID)
	r.SessionID = strings.TrimSpace(r.SessionID)
	r.SessionCreated = strings.TrimSpace(r.SessionCreated)
	r.State = strings.TrimSpace(r.State)
	r.LastCallID = strings.TrimSpace(r.LastCallID)
	r.OwnerRequestID = strings.TrimSpace(r.OwnerRequestID)
	if openedMs > 0 {
		r.OpenedAt = time.UnixMilli(openedMs).UTC()
	}
	if usedMs > 0 {
		r.LastUsedAt = time.UnixMilli(usedMs).UTC()
	}
	if flushMs > 0 {
		r.FlushAt = time.UnixMilli(flushMs).UTC()
	}
	if maxMs > 0 {
		r.MaxExpiresAt = time.UnixMilli(maxMs).UTC()
	}
	if updMs > 0 {
		r.UpdatedAt = time.UnixMilli(updMs).UTC()
	}
	return r, nil
}

// GetOpenServiceRun returns the currently open debounced service bucket for bucketKey, if any.
func (s *Store) GetOpenServiceRun(bucketKey string) (*ServiceRun, bool, error) {
	bucketKey = strings.TrimSpace(bucketKey)
	if s == nil || s.db == nil || bucketKey == "" {
		return nil, false, nil
	}
	row := s.db.QueryRow(`SELECT `+serviceRunSelectColumns+` FROM gateway_service_runs WHERE bucket_key = ? AND state = ? LIMIT 1`,
		bucketKey, ServiceRunStateOpen)
	run, err := scanServiceRun(row)
	if isErrNoRows(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &run, true, nil
}

// GetServiceRun fetches one persisted service run by its runID regardless of state.
func (s *Store) GetServiceRun(runID string) (*ServiceRun, bool, error) {
	runID = strings.TrimSpace(runID)
	if s == nil || s.db == nil || runID == "" {
		return nil, false, nil
	}
	row := s.db.QueryRow(`SELECT `+serviceRunSelectColumns+` FROM gateway_service_runs WHERE run_id = ?`, runID)
	run, err := scanServiceRun(row)
	if isErrNoRows(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &run, true, nil
}

// CreateOpenServiceRun inserts a new open service bucket. It reports created=false
// when another open row already occupies the same bucket_key.
func (s *Store) CreateOpenServiceRun(run ServiceRun) (bool, error) {
	run.RunID = strings.TrimSpace(run.RunID)
	run.BucketKey = strings.TrimSpace(run.BucketKey)
	run.APIKeyID = strings.TrimSpace(run.APIKeyID)
	if run.APIKeyID == "" {
		run.APIKeyID = "default"
	}
	run.AccountID = strings.TrimSpace(run.AccountID)
	run.SessionID = strings.TrimSpace(run.SessionID)
	if s == nil || s.db == nil || run.RunID == "" || run.BucketKey == "" || run.AccountID == "" || run.SessionID == "" {
		return false, nil
	}
	now := time.Now().UTC()
	if run.OpenedAt.IsZero() {
		run.OpenedAt = now
	}
	if run.LastUsedAt.IsZero() {
		run.LastUsedAt = run.OpenedAt
	}
	if run.MaxExpiresAt.IsZero() {
		run.MaxExpiresAt = run.OpenedAt.Add(2 * time.Hour)
	}
	if run.FlushAt.IsZero() || run.FlushAt.After(run.MaxExpiresAt) {
		run.FlushAt = run.MaxExpiresAt
	}
	if run.SessionCreated == "" {
		run.SessionCreated = run.OpenedAt.UTC().Format("2006-01-02T15:04:05.000Z")
	}
	if run.UpdatedAt.IsZero() {
		run.UpdatedAt = now
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`
		INSERT OR IGNORE INTO gateway_service_runs (
			run_id, bucket_key, api_key_id, account_id, session_id, session_created, state,
			opened_at, last_used_at, flush_at, max_expires_at,
			success_count, failure_count, cancelled_count, last_call_id, owner_request_id, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		run.RunID, run.BucketKey, run.APIKeyID, run.AccountID, run.SessionID, run.SessionCreated, ServiceRunStateOpen,
		run.OpenedAt.UTC().UnixMilli(), run.LastUsedAt.UTC().UnixMilli(), run.FlushAt.UTC().UnixMilli(), run.MaxExpiresAt.UTC().UnixMilli(),
		run.SuccessCount, run.FailureCount, run.CancelledCount, strings.TrimSpace(run.LastCallID), strings.TrimSpace(run.OwnerRequestID), run.UpdatedAt.UTC().UnixMilli(),
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// TouchServiceRun slides flush_at (capped at max_expires_at) for an open service bucket.
func (s *Store) TouchServiceRun(runID string, now, flushAt time.Time) (bool, error) {
	runID = strings.TrimSpace(runID)
	if s == nil || s.db == nil || runID == "" {
		return false, nil
	}
	nowMs := now.UTC().UnixMilli()
	flushMs := flushAt.UTC().UnixMilli()
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`
		UPDATE gateway_service_runs
		SET last_used_at = MAX(last_used_at, ?),
		    flush_at = MIN(max_expires_at, MAX(flush_at, ?)),
		    updated_at = ?
		WHERE run_id = ? AND state = ?`,
		nowMs, flushMs, nowMs, runID, ServiceRunStateOpen)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// RecordServiceRunOutcome updates outcome counters and owner metadata for a service
// run. On "completed", an open bucket's flush deadline slides forward up to max_expires_at.
func (s *Store) RecordServiceRunOutcome(runID, requestID, callID, status string, now, flushAt time.Time) error {
	runID = strings.TrimSpace(runID)
	if s == nil || s.db == nil || runID == "" {
		return nil
	}
	requestID = strings.TrimSpace(requestID)
	callID = strings.TrimSpace(callID)
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowMs := now.UTC().UnixMilli()
	var succInc, failInc, cancelInc int
	switch strings.TrimSpace(status) {
	case "completed":
		succInc = 1
	case "cancelled":
		cancelInc = 1
	default:
		failInc = 1
	}
	slideFlush := 0
	flushMs := int64(0)
	if succInc > 0 && !flushAt.IsZero() {
		slideFlush = 1
		flushMs = flushAt.UTC().UnixMilli()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`
		UPDATE gateway_service_runs
		SET success_count = success_count + ?,
		    failure_count = failure_count + ?,
		    cancelled_count = cancelled_count + ?,
		    last_call_id = CASE WHEN ? != '' THEN ? ELSE last_call_id END,
		    owner_request_id = CASE WHEN owner_request_id = '' AND ? != '' THEN ? ELSE owner_request_id END,
		    last_used_at = MAX(last_used_at, ?),
		    flush_at = CASE WHEN ? = 1 AND state = ? THEN MIN(max_expires_at, MAX(flush_at, ?)) ELSE flush_at END,
		    updated_at = ?
		WHERE run_id = ?`,
		succInc, failInc, cancelInc,
		callID, callID,
		requestID, requestID,
		nowMs,
		slideFlush, ServiceRunStateOpen, flushMs,
		nowMs, runID)
	return err
}

// MarkServiceRunClosing atomically transitions an open bucket into the closing state,
// releasing the bucket_key slot so a fresh bucket can open immediately while settlement finishes.
func (s *Store) MarkServiceRunClosing(runID string, now time.Time) (bool, error) {
	runID = strings.TrimSpace(runID)
	if s == nil || s.db == nil || runID == "" {
		return false, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`
		UPDATE gateway_service_runs
		SET state = ?, updated_at = ?
		WHERE run_id = ? AND state = ?`,
		ServiceRunStateClosing, now.UTC().UnixMilli(), runID, ServiceRunStateOpen)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ClaimDueServiceRuns transitions every open bucket whose idle debounce or hard
// lifetime cap has elapsed into closing state, and returns closing buckets ready for settlement.
func (s *Store) ClaimDueServiceRuns(now time.Time, limit int) ([]ServiceRun, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if limit <= 0 {
		limit = 32
	}
	nowMs := now.UTC().UnixMilli()
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`
		UPDATE gateway_service_runs
		SET state = ?, updated_at = ?
		WHERE state = ? AND (flush_at <= ? OR max_expires_at <= ?)`,
		ServiceRunStateClosing, nowMs, ServiceRunStateOpen, nowMs, nowMs); err != nil {
		return nil, err
	}
	rows, err := tx.Query(`SELECT `+serviceRunSelectColumns+` FROM gateway_service_runs
		WHERE state = ? ORDER BY flush_at ASC LIMIT ?`, ServiceRunStateClosing, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ServiceRun, 0)
	for rows.Next() {
		run, err := scanServiceRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, run)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

// DeleteServiceRun removes a persisted service bucket after settlement completes.
func (s *Store) DeleteServiceRun(runID string) error {
	runID = strings.TrimSpace(runID)
	if s == nil || s.db == nil || runID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM gateway_service_runs WHERE run_id = ?`, runID)
	return err
}

// NextServiceRunFlushAt returns the earliest flush deadline among persisted service
// runs. If any row is already closing, it returns the epoch so callers flush promptly.
func (s *Store) NextServiceRunFlushAt() (time.Time, bool, error) {
	if s == nil || s.db == nil {
		return time.Time{}, false, nil
	}
	var closingCount int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM gateway_service_runs WHERE state = ?`, ServiceRunStateClosing).Scan(&closingCount); err != nil {
		return time.Time{}, false, err
	}
	if closingCount > 0 {
		return time.UnixMilli(0).UTC(), true, nil
	}
	var nextMs sql.NullInt64
	err := s.db.QueryRow(`SELECT MIN(MIN(flush_at, max_expires_at)) FROM gateway_service_runs WHERE state = ?`, ServiceRunStateOpen).Scan(&nextMs)
	if err != nil || !nextMs.Valid {
		return time.Time{}, false, err
	}
	return time.UnixMilli(nextMs.Int64).UTC(), true, nil
}

// ListServiceRunIDs returns every run_id currently persisted in gateway_service_runs.
func (s *Store) ListServiceRunIDs() (map[string]bool, error) {
	out := make(map[string]bool)
	if s == nil || s.db == nil {
		return out, nil
	}
	rows, err := s.db.Query(`SELECT run_id FROM gateway_service_runs`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if id = strings.TrimSpace(id); id != "" {
			out[id] = true
		}
	}
	return out, rows.Err()
}
