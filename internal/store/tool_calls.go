package store

import (
	"database/sql"
	"strings"
	"time"
)

// Tool calls span two requests: the assistant message carries the call, the next
// request carries its result. The gateway keeps the issued call here so the tool
// span can be emitted once the result shows up, parented to the original step.

// ensureToolCallTable creates the pending-tool-call queue.
func (s *Store) ensureToolCallTable() error {
	if s == nil || s.db == nil {
		return nil
	}
	_, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS gateway_tool_calls (
			session_id TEXT NOT NULL,
			call_id TEXT NOT NULL,
			trace_id TEXT NOT NULL,
			parent_span_id TEXT NOT NULL,
			run_id TEXT NOT NULL DEFAULT '',
			user_id TEXT NOT NULL DEFAULT '',
			name TEXT NOT NULL DEFAULT '',
			arguments TEXT NOT NULL DEFAULT '',
			result TEXT NOT NULL DEFAULT '',
			completed INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL,
			completed_at INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (session_id, call_id)
		)`)
	return err
}

// PendingToolCall is one issued tool call awaiting its result.
type PendingToolCall struct {
	SessionID    string
	CallID       string
	TraceID      string
	ParentSpanID string
	RunID        string
	UserID       string
	Name         string
	Arguments    string
	Result       string
	Completed    bool
	CreatedAt    time.Time
	CompletedAt  time.Time
}

// RegisterToolCall records an issued tool call, ignoring duplicates.
func (s *Store) RegisterToolCall(call PendingToolCall) error {
	if s == nil || s.db == nil {
		return nil
	}
	sessionID := strings.TrimSpace(call.SessionID)
	callID := strings.TrimSpace(call.CallID)
	if sessionID == "" || callID == "" {
		return nil
	}
	createdAt := call.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	_, err := s.db.Exec(`
		INSERT INTO gateway_tool_calls
			(session_id, call_id, trace_id, parent_span_id, run_id, user_id, name, arguments, result, completed, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, '', 0, ?)
		ON CONFLICT(session_id, call_id) DO NOTHING`,
		sessionID, callID, strings.TrimSpace(call.TraceID), strings.TrimSpace(call.ParentSpanID),
		strings.TrimSpace(call.RunID), strings.TrimSpace(call.UserID), strings.TrimSpace(call.Name),
		call.Arguments, createdAt.UTC().UnixMilli())
	return err
}

// CompleteToolCall stores the result and returns the record to report. It reports
// false when the call is unknown or was already completed.
func (s *Store) CompleteToolCall(sessionID, callID, result string, runIDs ...string) (PendingToolCall, bool, error) {
	if s == nil || s.db == nil {
		return PendingToolCall{}, false, nil
	}
	sessionID = strings.TrimSpace(sessionID)
	callID = strings.TrimSpace(callID)
	if sessionID == "" || callID == "" {
		return PendingToolCall{}, false, nil
	}
	var (
		call                   PendingToolCall
		createdAt, completedAt int64
	)
	query := `UPDATE gateway_tool_calls SET result = ?, completed = 1, completed_at = ?
		WHERE session_id = ? AND call_id = ? AND completed = 0`
	args := []any{result, time.Now().UTC().UnixMilli(), sessionID, callID}
	if len(runIDs) > 0 {
		query += ` AND run_id = ?`
		args = append(args, strings.TrimSpace(runIDs[0]))
	}
	query += ` RETURNING session_id, call_id, trace_id, parent_span_id, run_id, user_id, name, arguments, result, created_at, completed_at`
	err := s.db.QueryRow(query, args...).Scan(&call.SessionID, &call.CallID, &call.TraceID, &call.ParentSpanID,
		&call.RunID, &call.UserID, &call.Name, &call.Arguments, &call.Result, &createdAt, &completedAt)
	if err == sql.ErrNoRows {
		return PendingToolCall{}, false, nil
	}
	if err != nil {
		return PendingToolCall{}, false, err
	}
	call.Completed = true
	call.CreatedAt = time.UnixMilli(createdAt).UTC()
	call.CompletedAt = time.UnixMilli(completedAt).UTC()
	return call, true, nil
}

// CompletedToolCallsForRun returns every completed call of one run, oldest first.
// The rows are the durable source of a run's tool spans: the agent tree is rebuilt
// from them at close time, so it survives a restart between the step that issued a
// call and the continuation that supplied its result.
func (s *Store) CompletedToolCallsForRun(sessionID, runID string) ([]PendingToolCall, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	sessionID = strings.TrimSpace(sessionID)
	runID = strings.TrimSpace(runID)
	if sessionID == "" || runID == "" {
		return nil, nil
	}
	rows, err := s.db.Query(`
		SELECT session_id, call_id, trace_id, parent_span_id, run_id, user_id, name, arguments, result, created_at, completed_at
		FROM gateway_tool_calls
		WHERE session_id = ? AND run_id = ? AND completed = 1
		ORDER BY created_at ASC, call_id ASC`, sessionID, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var calls []PendingToolCall
	for rows.Next() {
		var (
			call                   PendingToolCall
			createdAt, completedAt int64
		)
		if err := rows.Scan(&call.SessionID, &call.CallID, &call.TraceID, &call.ParentSpanID,
			&call.RunID, &call.UserID, &call.Name, &call.Arguments, &call.Result, &createdAt, &completedAt); err != nil {
			return nil, err
		}
		call.Completed = true
		call.CreatedAt = time.UnixMilli(createdAt).UTC()
		call.CompletedAt = time.UnixMilli(completedAt).UTC()
		calls = append(calls, call)
	}
	return calls, rows.Err()
}
