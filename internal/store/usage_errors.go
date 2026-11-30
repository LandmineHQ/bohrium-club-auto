package store

import (
	"strings"
	"time"
)

// RecordErrorEvent persists the diagnostic artifacts of one failed request.
// A blank request ID is rejected because the event must stay addressable from
// its gateway_usage_logs row.
func (s *Store) RecordErrorEvent(ev GatewayErrorEvent) error {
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
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`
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
	)
	return err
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

// maxErrorEventRows bounds how many failed-request captures are retained. Time
// based retention alone would let a busy key accumulate evidence indefinitely.
const maxErrorEventRows = 20000

// PurgeExpiredErrorEvents removes artifacts older than retentionDays and trims
// the table to the newest maxErrorEventRows rows.
func (s *Store) PurgeExpiredErrorEvents(now time.Time, retentionDays int) (int64, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}
	if retentionDays <= 0 {
		retentionDays = 14
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cutoff := now.UTC().AddDate(0, 0, -retentionDays).Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`DELETE FROM gateway_error_events WHERE created_at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	trimmed, err := s.db.Exec(`
		DELETE FROM gateway_error_events WHERE request_id NOT IN (
			SELECT request_id FROM gateway_error_events ORDER BY created_at DESC LIMIT ?
		)`, maxErrorEventRows)
	if err != nil {
		return n, err
	}
	if extra, err := trimmed.RowsAffected(); err == nil {
		n += extra
	}
	return n, nil
}
