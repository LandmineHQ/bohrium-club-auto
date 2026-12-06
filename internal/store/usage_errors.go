package store

import (
	"database/sql"
	"strings"
	"time"
)

// maxErrorEventRows bounds how many failed-request captures are retained. Time
// based retention alone would let a busy key accumulate evidence indefinitely.
const maxErrorEventRows = 20000

// unresolvedErrorCaptureTTL is used when a caller passes a non-positive window,
// so evidence can never become permanent through a zero-value configuration.
const unresolvedErrorCaptureTTL = 14

// errorEventBytesExpr is the logical byte size of one stored evidence row. CAST
// to BLOB makes length() count bytes rather than UTF-8 characters, so a
// multi-byte body cannot outgrow the configured budget.
const errorEventBytesExpr = `
	length(CAST(request_id AS BLOB)) +
	length(CAST(origin AS BLOB)) +
	length(CAST(stage AS BLOB)) +
	length(CAST(code AS BLOB)) +
	length(CAST(request_json AS BLOB)) +
	length(CAST(upstream_request_json AS BLOB)) +
	length(CAST(upstream_response_text AS BLOB)) +
	length(CAST(attempt_chain_json AS BLOB))`

// RecordErrorEvent persists the diagnostic artifacts of one failed request and
// then keeps the evidence table inside its two limits. Retention expiry runs
// first; whatever still exceeds the byte budget is removed oldest-first, so the
// failure being recorded always survives even when it alone is larger than the
// whole budget. A blank request ID is rejected because the event must stay
// addressable from its gateway_usage_logs row.
func (s *Store) RecordErrorEvent(ev GatewayErrorEvent, retentionDays, totalBytes int) error {
	if s == nil || s.db == nil {
		return nil
	}
	ev.RequestID = strings.TrimSpace(ev.RequestID)
	if ev.RequestID == "" {
		return nil
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now().UTC()
	}
	if retentionDays <= 0 {
		retentionDays = unresolvedErrorCaptureTTL
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`
		INSERT INTO gateway_error_events (
			request_id, created_at, origin, stage, code,
			request_json, upstream_request_json, upstream_response_text, attempt_chain_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(request_id) DO UPDATE SET
			origin = excluded.origin,
			stage = excluded.stage,
			code = excluded.code,
			request_json = excluded.request_json,
			upstream_request_json = excluded.upstream_request_json,
			upstream_response_text = excluded.upstream_response_text,
			attempt_chain_json = excluded.attempt_chain_json
	`,
		ev.RequestID, ev.CreatedAt.UTC().Unix(), ev.Origin, ev.Stage, ev.Code,
		ev.RequestJSON, ev.UpstreamRequestJSON, ev.UpstreamResponseText, ev.AttemptChainJSON,
	); err != nil {
		return err
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -retentionDays).Unix()
	if _, err := deleteExpiredErrorEvents(tx, cutoff); err != nil {
		return err
	}
	if _, err := trimErrorEventRows(tx); err != nil {
		return err
	}
	if _, err := trimErrorEventBytes(tx, totalBytes, ev.RequestID); err != nil {
		return err
	}
	return tx.Commit()
}

// GetErrorEvent returns the stored artifacts for a request, if retained.
func (s *Store) GetErrorEvent(requestID string) (*GatewayErrorEvent, bool) {
	if s == nil || s.db == nil {
		return nil, false
	}
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return nil, false
	}
	var (
		ev GatewayErrorEvent
		ts int64
	)
	err := s.db.QueryRow(`
		SELECT request_id, created_at, origin, stage, code,
		       request_json, upstream_request_json, upstream_response_text, attempt_chain_json
		FROM gateway_error_events WHERE request_id = ?
	`, requestID).Scan(
		&ev.RequestID, &ts, &ev.Origin, &ev.Stage, &ev.Code,
		&ev.RequestJSON, &ev.UpstreamRequestJSON, &ev.UpstreamResponseText, &ev.AttemptChainJSON,
	)
	if err != nil {
		return nil, false
	}
	ev.CreatedAt = time.Unix(ts, 0).UTC()
	return &ev, true
}

// PurgeExpiredErrorEvents removes artifacts older than retentionDays, trims the
// table to the newest maxErrorEventRows rows, and then enforces the byte budget
// oldest-first. A non-positive totalBytes skips the byte budget; the scheduler
// and the admin API always pass the configured value.
func (s *Store) PurgeExpiredErrorEvents(now time.Time, retentionDays, totalBytes int) (int64, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}
	if retentionDays <= 0 {
		retentionDays = unresolvedErrorCaptureTTL
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cutoff := now.UTC().AddDate(0, 0, -retentionDays).Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	removed := int64(0)
	n, err := deleteExpiredErrorEvents(tx, cutoff)
	if err != nil {
		return removed, err
	}
	removed += n
	if n, err = trimErrorEventRows(tx); err != nil {
		return removed, err
	}
	removed += n
	if n, err = trimErrorEventBytes(tx, totalBytes, ""); err != nil {
		return removed, err
	}
	removed += n
	if err := tx.Commit(); err != nil {
		return removed, err
	}
	return removed, nil
}

// deleteExpiredErrorEvents drops rows older than the retention cutoff.
func deleteExpiredErrorEvents(tx *sql.Tx, cutoff int64) (int64, error) {
	res, err := tx.Exec(`DELETE FROM gateway_error_events WHERE created_at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// trimErrorEventRows keeps the newest maxErrorEventRows rows.
func trimErrorEventRows(tx *sql.Tx) (int64, error) {
	res, err := tx.Exec(`
		DELETE FROM gateway_error_events WHERE request_id NOT IN (
			SELECT request_id FROM gateway_error_events ORDER BY created_at DESC LIMIT ?
		)`, maxErrorEventRows)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// trimErrorEventBytes brings the table under totalBytes by removing the oldest
// evidence first. protectedID, when set, is never evicted: the failure being
// recorded must remain readable even if it is the largest row in the table.
// Sizes are collected before the delete because the pool holds a single
// connection and a write issued while rows are open would deadlock.
func trimErrorEventBytes(tx *sql.Tx, totalBytes int, protectedID string) (int64, error) {
	if totalBytes <= 0 {
		return 0, nil
	}
	var used int64
	if err := tx.QueryRow(`SELECT COALESCE(SUM(` + errorEventBytesExpr + `), 0) FROM gateway_error_events`).Scan(&used); err != nil {
		return 0, err
	}
	if used <= int64(totalBytes) {
		return 0, nil
	}
	rows, err := tx.Query(`SELECT request_id, ` + errorEventBytesExpr + ` AS bytes FROM gateway_error_events ORDER BY created_at ASC, request_id ASC`)
	if err != nil {
		return 0, err
	}
	candidates := make([]int64, 0, 32)
	for rows.Next() {
		var (
			id  string
			val int64
		)
		if err := rows.Scan(&id, &val); err != nil {
			_ = rows.Close()
			return 0, err
		}
		if protectedID != "" && id == protectedID {
			continue
		}
		candidates = append(candidates, val)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	victims := 0
	for _, size := range candidates {
		if used <= int64(totalBytes) {
			break
		}
		used -= size
		victims++
	}
	if victims == 0 {
		return 0, nil
	}
	res, err := tx.Exec(`
		DELETE FROM gateway_error_events WHERE request_id IN (
			SELECT request_id FROM gateway_error_events
			WHERE request_id <> ?
			ORDER BY created_at ASC, request_id ASC
			LIMIT ?
		)`, protectedID, victims)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}
