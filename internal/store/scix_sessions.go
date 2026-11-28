package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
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
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		)`)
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

// SetOpenRun remembers the run that is still collecting tool results.
func (s *Store) SetOpenRun(sessionID, runID, callID string) error {
	sessionID = strings.TrimSpace(sessionID)
	runID = strings.TrimSpace(runID)
	if s == nil || s.db == nil || sessionID == "" || runID == "" {
		return nil
	}
	now := time.Now().UTC().UnixMilli()
	_, err := s.db.Exec(`
		INSERT INTO gateway_scix_sessions (scix_session_id, open_run_id, open_call_id, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(scix_session_id) DO UPDATE SET
			open_run_id = excluded.open_run_id, open_call_id = excluded.open_call_id, updated_at = excluded.updated_at`,
		sessionID, runID, strings.TrimSpace(callID), now, now)
	return err
}

// PeekOpenRun reads the open run without claiming it.
func (s *Store) PeekOpenRun(sessionID string) (runID, callID string) {
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || s.db == nil || sessionID == "" {
		return "", ""
	}
	_ = s.db.QueryRow(`SELECT open_run_id, open_call_id FROM gateway_scix_sessions WHERE scix_session_id = ?`, sessionID).
		Scan(&runID, &callID)
	return runID, callID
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
	if _, err := tx.Exec(`UPDATE gateway_scix_sessions SET open_run_id = '', open_call_id = '', updated_at = ? WHERE scix_session_id = ?`,
		time.Now().UTC().UnixMilli(), sessionID); err != nil {
		return "", ""
	}
	if err := tx.Commit(); err != nil {
		return "", ""
	}
	return runID, callID
}
