package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
)

// ScopedSciXSessionID isolates local conversation state by caller and upstream
// account without changing the canonical session ID sent to SciX.
func ScopedSciXSessionID(apiKeyID, accountID, sessionID string) string {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(apiKeyID) + "\x00" + strings.TrimSpace(accountID) + "\x00" + sessionID))
	return "scoped_" + hex.EncodeToString(sum[:])
}

// SciX sessions are the billing/title unit. The desktop client creates one per
// conversation; the gateway records each id it has served so the auxiliary title
// call runs once per session instead of once per HTTP request.
func (s *Store) ensureSciXSessionTable() error {
	if s == nil || s.db == nil {
		return nil
	}
	_, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS gateway_scix_sessions (
			scix_session_id TEXT PRIMARY KEY,
			title TEXT NOT NULL DEFAULT '',
			open_run_id TEXT NOT NULL DEFAULT '',
			open_call_id TEXT NOT NULL DEFAULT '',
			open_tool_call_ids TEXT NOT NULL DEFAULT '[]',
			open_run_at INTEGER NOT NULL DEFAULT 0,
			open_account_id TEXT NOT NULL DEFAULT '',
			open_api_key_id TEXT NOT NULL DEFAULT '',
			open_session_id TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		)`)
	if err != nil {
		return err
	}
	// Older databases predate the open-round columns that let a continuation find
	// its round and let the sweep settle an abandoned one.
	rows, err := s.db.Query(`PRAGMA table_info(gateway_scix_sessions)`)
	if err != nil {
		return err
	}
	columns := make(map[string]bool)
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, kind string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &kind, &notNull, &defaultValue, &primaryKey); err != nil {
			rows.Close()
			return err
		}
		columns[name] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, column := range []struct{ name, definition string }{
		{"open_tool_call_ids", "TEXT NOT NULL DEFAULT '[]'"},
		{"open_run_at", "INTEGER NOT NULL DEFAULT 0"},
		{"open_account_id", "TEXT NOT NULL DEFAULT ''"},
		{"open_api_key_id", "TEXT NOT NULL DEFAULT ''"},
		{"open_session_id", "TEXT NOT NULL DEFAULT ''"},
	} {
		if columns[column.name] {
			continue
		}
		if _, err := s.db.Exec(`ALTER TABLE gateway_scix_sessions ADD COLUMN ` + column.name + ` ` + column.definition); err != nil {
			return err
		}
	}
	// Legacy markers have no recoverable settlement identity and cannot be resumed.
	if _, err := s.db.Exec(`UPDATE gateway_scix_sessions SET open_run_id = '', open_call_id = '',
		open_tool_call_ids = '[]', open_run_at = 0,
		open_account_id = '', open_api_key_id = '', open_session_id = ''
		WHERE open_run_id <> '' AND open_session_id = ''`); err != nil {
		return err
	}
	_, err = s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_scix_sessions_open_key ON gateway_scix_sessions(open_api_key_id, updated_at DESC)`)
	return err
}

// MarkSciXSession records a session id and reports whether this is its first use.
func (s *Store) MarkSciXSession(sessionID string) (isNew bool, err error) {
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || s.db == nil || sessionID == "" {
		return false, nil
	}
	now := time.Now().UTC().UnixMilli()
	res, err := s.db.Exec(`
		INSERT INTO gateway_scix_sessions (scix_session_id, title, created_at, updated_at)
		VALUES (?, '', ?, ?)
		ON CONFLICT(scix_session_id) DO NOTHING`, sessionID, now, now)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

// SetSciXSessionTitle stores the generated title for a session.
func (s *Store) SetSciXSessionTitle(sessionID, title string) error {
	sessionID = strings.TrimSpace(sessionID)
	title = strings.TrimSpace(title)
	if s == nil || s.db == nil || sessionID == "" || title == "" {
		return nil
	}
	_, err := s.db.Exec(`
		UPDATE gateway_scix_sessions SET title = ?, updated_at = ? WHERE scix_session_id = ?`,
		title, time.Now().UTC().UnixMilli(), sessionID)
	return err
}

// SciXSessionTitle returns the stored title for a session, if any.
func (s *Store) SciXSessionTitle(sessionID string) (string, error) {
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || s.db == nil || sessionID == "" {
		return "", nil
	}
	var title string
	err := s.db.QueryRow(`SELECT title FROM gateway_scix_sessions WHERE scix_session_id = ?`, sessionID).Scan(&title)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return title, err
}

// OpenRun describes the round that is still collecting tool results. SessionKey is
// the scoped row key; SessionID is the upstream session ID used for settlement.
type OpenRun struct {
	SessionKey  string
	APIKeyID    string
	AccountID   string
	SessionID   string
	RunID       string
	CallID      string
	ToolCallIDs []string
	StartedAt   time.Time
}

// SetOpenRun records a pending batch without replacing another round's marker.
// It reports false when another round already occupies the session slot.
func (s *Store) SetOpenRun(sessionKey string, run OpenRun) (bool, error) {
	sessionKey = strings.TrimSpace(sessionKey)
	runID := strings.TrimSpace(run.RunID)
	if s == nil || s.db == nil || sessionKey == "" || runID == "" {
		return false, nil
	}
	ids, _ := json.Marshal(cleanToolCallIDs(run.ToolCallIDs))
	now := time.Now().UTC().UnixMilli()
	started := run.StartedAt
	if started.IsZero() {
		started = time.Now().UTC()
	}
	result, err := s.db.Exec(`
		INSERT INTO gateway_scix_sessions
			(scix_session_id, open_run_id, open_call_id, open_tool_call_ids, open_run_at,
			 open_account_id, open_api_key_id, open_session_id, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(scix_session_id) DO UPDATE SET
			open_run_id = excluded.open_run_id, open_call_id = excluded.open_call_id,
			open_tool_call_ids = excluded.open_tool_call_ids, open_run_at = excluded.open_run_at,
			open_account_id = excluded.open_account_id, open_api_key_id = excluded.open_api_key_id,
			open_session_id = excluded.open_session_id, updated_at = excluded.updated_at
		WHERE gateway_scix_sessions.open_run_id = '' OR gateway_scix_sessions.open_run_id = excluded.open_run_id`,
		sessionKey, runID, strings.TrimSpace(run.CallID), string(ids), started.UTC().UnixMilli(),
		strings.TrimSpace(run.AccountID), strings.TrimSpace(run.APIKeyID), strings.TrimSpace(run.SessionID), now, now)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed == 1, err
}

func cleanToolCallIDs(ids []string) []string {
	out := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// OwnsToolCall reports whether the recorded round issued the given tool call.
func (r OpenRun) OwnsToolCall(callID string) bool {
	callID = strings.TrimSpace(callID)
	if callID == "" || len(r.ToolCallIDs) == 0 {
		return false
	}
	for _, id := range r.ToolCallIDs {
		if id == callID {
			return true
		}
	}
	return false
}

// OwnsAnyToolCall reports whether the recorded round issued any of the given calls,
// which is how a request that answers a tool batch is matched to its round no matter
// where the answers sit in the conversation.
func (r OpenRun) OwnsAnyToolCall(callIDs []string) bool {
	for _, id := range callIDs {
		if r.OwnsToolCall(id) {
			return true
		}
	}
	return false
}

// PeekOpenRunMeta reads the open round without claiming it, including when it started.
func (s *Store) PeekOpenRunMeta(sessionKey string) (OpenRun, error) {
	sessionKey = strings.TrimSpace(sessionKey)
	if s == nil || s.db == nil || sessionKey == "" {
		return OpenRun{}, nil
	}
	var (
		run     OpenRun
		rawIDs  string
		started int64
	)
	err := s.db.QueryRow(`SELECT open_run_id, open_call_id, open_tool_call_ids, open_run_at,
		open_account_id, open_api_key_id, open_session_id
		FROM gateway_scix_sessions WHERE scix_session_id = ?`, sessionKey).
		Scan(&run.RunID, &run.CallID, &rawIDs, &started, &run.AccountID, &run.APIKeyID, &run.SessionID)
	if err == sql.ErrNoRows {
		return OpenRun{}, nil
	}
	if err != nil {
		return OpenRun{}, err
	}
	run.SessionKey = sessionKey
	run.RunID = strings.TrimSpace(run.RunID)
	run.CallID = strings.TrimSpace(run.CallID)
	run.AccountID = strings.TrimSpace(run.AccountID)
	run.APIKeyID = strings.TrimSpace(run.APIKeyID)
	run.SessionID = strings.TrimSpace(run.SessionID)
	if rawIDs != "" {
		if err := json.Unmarshal([]byte(rawIDs), &run.ToolCallIDs); err != nil {
			return OpenRun{}, err
		}
	}
	if started > 0 {
		run.StartedAt = time.UnixMilli(started).UTC()
	}
	return run, nil
}

// PeekOpenRun reads the open run without claiming it.
func (s *Store) PeekOpenRun(sessionID string) (runID, callID string) {
	run, _ := s.PeekOpenRunMeta(sessionID)
	return run.RunID, run.CallID
}

// ClearOpenRun drops a round marker only while it still points at runID, so a
// concurrent request that recorded a newer round keeps its marker.
func (s *Store) ClearOpenRun(sessionKey, runID string) error {
	sessionKey = strings.TrimSpace(sessionKey)
	runID = strings.TrimSpace(runID)
	if s == nil || s.db == nil || sessionKey == "" || runID == "" {
		return nil
	}
	_, err := s.db.Exec(`UPDATE gateway_scix_sessions SET open_run_id = '', open_call_id = '',
		open_tool_call_ids = '[]', open_run_at = 0,
		open_account_id = '', open_api_key_id = '', open_session_id = '', updated_at = ?
		WHERE scix_session_id = ? AND open_run_id = ?`, time.Now().UTC().UnixMilli(), sessionKey, runID)
	return err
}

const maxStaleOpenRunsPerQuery = 8

// ListStaleOpenRuns returns rounds whose tool batch stayed unanswered long enough
// to be treated as abandoned, regardless of whether the session sees new traffic.
func (s *Store) ListStaleOpenRuns(before time.Time, afterSessionKey string) ([]OpenRun, error) {
	if s == nil || s.db == nil || before.IsZero() {
		return nil, nil
	}
	rows, err := s.db.Query(`SELECT scix_session_id, open_run_id, open_call_id, open_tool_call_ids,
		open_run_at, open_account_id, open_api_key_id, open_session_id
		FROM gateway_scix_sessions WHERE open_run_id <> '' AND open_run_at > 0 AND open_run_at < ?
		AND scix_session_id > ? ORDER BY scix_session_id LIMIT ?`,
		before.UTC().UnixMilli(), strings.TrimSpace(afterSessionKey), maxStaleOpenRunsPerQuery)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OpenRun
	for rows.Next() {
		var (
			run     OpenRun
			rawIDs  string
			started int64
		)
		if err := rows.Scan(&run.SessionKey, &run.RunID, &run.CallID, &rawIDs, &started,
			&run.AccountID, &run.APIKeyID, &run.SessionID); err != nil {
			return nil, err
		}
		if rawIDs != "" {
			if err := json.Unmarshal([]byte(rawIDs), &run.ToolCallIDs); err != nil {
				return nil, err
			}
		}
		if started > 0 {
			run.StartedAt = time.UnixMilli(started).UTC()
		}
		out = append(out, run)
	}
	return out, rows.Err()
}

// ListActiveOpenRunsForKey returns non-stale open Chat/Responses tool rounds for
// an API key, ordered most-recently-updated first so standalone service calls can
// attach to an active turn on the same key before opening a separate bucket.
func (s *Store) ListActiveOpenRunsForKey(apiKeyID string, minStartedAt time.Time, limit int) ([]OpenRun, error) {
	apiKeyID = strings.TrimSpace(apiKeyID)
	if apiKeyID == "" {
		apiKeyID = "default"
	}
	if s == nil || s.db == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = 16
	}
	minMs := int64(1)
	if !minStartedAt.IsZero() && minStartedAt.UTC().UnixMilli() > minMs {
		minMs = minStartedAt.UTC().UnixMilli()
	}
	rows, err := s.db.Query(`SELECT scix_session_id, open_run_id, open_call_id, open_tool_call_ids,
		open_run_at, open_account_id, open_api_key_id, open_session_id
		FROM gateway_scix_sessions
		WHERE open_api_key_id = ?
		  AND open_run_id <> ''
		  AND open_session_id <> ''
		  AND open_account_id <> ''
		  AND open_run_at >= ?
		ORDER BY updated_at DESC, open_run_at DESC
		LIMIT ?`,
		apiKeyID, minMs, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OpenRun
	for rows.Next() {
		var (
			run     OpenRun
			rawIDs  string
			started int64
		)
		if err := rows.Scan(&run.SessionKey, &run.RunID, &run.CallID, &rawIDs, &started,
			&run.AccountID, &run.APIKeyID, &run.SessionID); err != nil {
			return nil, err
		}
		run.RunID = strings.TrimSpace(run.RunID)
		run.CallID = strings.TrimSpace(run.CallID)
		run.AccountID = strings.TrimSpace(run.AccountID)
		run.APIKeyID = strings.TrimSpace(run.APIKeyID)
		run.SessionID = strings.TrimSpace(run.SessionID)
		if rawIDs != "" {
			if err := json.Unmarshal([]byte(rawIDs), &run.ToolCallIDs); err != nil {
				return nil, err
			}
		}
		if started > 0 {
			run.StartedAt = time.UnixMilli(started).UTC()
		}
		out = append(out, run)
	}
	return out, rows.Err()
}

// TakeOpenRun atomically returns and clears the session's open run, if any.
func (s *Store) TakeOpenRun(sessionID string) (runID, callID string) {
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || s.db == nil || sessionID == "" {
		return "", ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return "", ""
	}
	defer func() { _ = tx.Rollback() }()
	if err := tx.QueryRow(`SELECT open_run_id, open_call_id FROM gateway_scix_sessions WHERE scix_session_id = ?`, sessionID).
		Scan(&runID, &callID); err != nil {
		return "", ""
	}
	if _, err := tx.Exec(`UPDATE gateway_scix_sessions SET open_run_id = '', open_call_id = '',
		open_tool_call_ids = '[]', open_run_at = 0,
		open_account_id = '', open_api_key_id = '', open_session_id = '', updated_at = ? WHERE scix_session_id = ?`,
		time.Now().UTC().UnixMilli(), sessionID); err != nil {
		return "", ""
	}
	if err := tx.Commit(); err != nil {
		return "", ""
	}
	return runID, callID
}
