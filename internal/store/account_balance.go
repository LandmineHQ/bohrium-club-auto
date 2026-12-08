package store

import (
	"database/sql"
	"math"
	"strings"
	"time"
)

// This file owns the local photon estimate that sits between two live balance
// snapshots. `accounts.photon_balance` / `org_balance` / `balance_updated_at`
// always describe the last real upstream query, so the console can keep showing
// the true snapshot time. A settlement event only moves `effective_balance`,
// which is an estimate of the combined spendable total, never a claimed live
// reading, and never a guess at how a charge split between the personal and the
// organization bucket.

// BalanceRefreshWindow is the per-account, post-settlement window during which
// settlements are merged into one candidate for a live balance query.
type BalanceRefreshWindow struct {
	AccountID string
	StartedAt time.Time
	DueAt     time.Time
}

// armBalanceRefreshWindow creates a window only when the account does not
// already have one. A settlement that arrives while a window is open must merge
// into it instead of pushing the due time back, so continuous traffic cannot
// postpone the query indefinitely.
func armBalanceRefreshWindow(tx *sql.Tx, accountID string, now, dueAt time.Time) error {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" || dueAt.IsZero() || !dueAt.After(now) {
		return nil
	}
	_, err := tx.Exec(`
		INSERT INTO account_balance_refresh (account_id, started_at, due_at, last_activity_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(account_id) DO NOTHING`,
		accountID, now.UTC().UnixMilli(), dueAt.UTC().UnixMilli(), now.UTC().UnixMilli())
	return err
}

// ArmBalanceRefreshWindow arms one account's first pending window. The random
// delay is decided by the caller so this package stays deterministic.
func (s *Store) ArmBalanceRefreshWindow(accountID string, now, dueAt time.Time) error {
	if s == nil || s.db == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := armBalanceRefreshWindow(tx, accountID, now, dueAt); err != nil {
		return err
	}
	return tx.Commit()
}

// ListDueBalanceRefreshWindows returns the windows whose due time has passed.
func (s *Store) ListDueBalanceRefreshWindows(now time.Time, limit int) ([]BalanceRefreshWindow, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	query := `SELECT account_id, started_at, due_at
		FROM account_balance_refresh WHERE due_at <= ? ORDER BY due_at ASC`
	args := []any{now.UTC().UnixMilli()}
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]BalanceRefreshWindow, 0)
	for rows.Next() {
		var (
			w                BalanceRefreshWindow
			startedMs, dueMs int64
		)
		if err := rows.Scan(&w.AccountID, &startedMs, &dueMs); err != nil {
			return nil, err
		}
		w.StartedAt = time.UnixMilli(startedMs).UTC()
		w.DueAt = time.UnixMilli(dueMs).UTC()
		out = append(out, w)
	}
	return out, rows.Err()
}

// NextBalanceRefreshDueAt reports the earliest pending due time, so the tracker
// can sleep until then instead of polling the table on every tick.
func (s *Store) NextBalanceRefreshDueAt() (time.Time, bool, error) {
	if s == nil || s.db == nil {
		return time.Time{}, false, nil
	}
	var scanned sql.NullInt64
	if err := s.db.QueryRow(`SELECT MIN(due_at) FROM account_balance_refresh`).Scan(&scanned); err != nil {
		return time.Time{}, false, err
	}
	if !scanned.Valid || scanned.Int64 <= 0 {
		return time.Time{}, false, nil
	}
	return time.UnixMilli(scanned.Int64).UTC(), true, nil
}

// ConsumeBalanceRefreshWindow atomically claims a window that has reached its
// decision. claimed is false when another flush already took it, which is what
// guarantees one window produces at most one live query.
func (s *Store) ConsumeBalanceRefreshWindow(accountID string) (bool, error) {
	if s == nil || s.db == nil || strings.TrimSpace(accountID) == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`DELETE FROM account_balance_refresh WHERE account_id = ?`, strings.TrimSpace(accountID))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// markBalanceWindowObserved is gone: a window is armed only after a numeric bill
// has actually been recorded, so its activity flag can never be stale.

// creditAccountPhotonRun applies one account's share of a billed round.
//
// The API-key ledger in creditPhotonRun stays exactly as it was: it keeps key
// quotas exact and is keyed by (api_key_id, run_id). This second ledger is keyed
// by (account_id, run_id) so two API keys observing the same upstream round
// cannot charge the same account twice, and a request row surviving only in
// gateway_photon_requests still identifies the account that spent the photons.
//
// Only the difference between the newly observed cumulative cost and the cost
// already recorded for that round moves the estimate. A priced observation
// therefore deducts provisionally, a later settled observation applies only the
// revision, and a settled amount lower than its own estimate raises the balance
// back. Unknown, pending and shared observations carry no amount and never
// deduct; a settled zero is a real zero charge and simply contributes nothing.
func creditAccountPhotonRun(tx *sql.Tx, runID, accountID, requestID, state string, cost float64) error {
	accountID = strings.TrimSpace(accountID)
	runID = strings.TrimSpace(runID)
	if accountID == "" || runID == "" || photonStateRank(state) == 0 {
		return nil
	}
	if math.IsNaN(cost) || math.IsInf(cost, 0) {
		return nil
	}
	var previous float64
	var previousState string
	err := tx.QueryRow(`SELECT cost, photon_state FROM gateway_account_photon_runs WHERE account_id = ? AND run_id = ?`,
		accountID, runID).Scan(&previous, &previousState)
	if err != nil && !isErrNoRows(err) {
		return err
	}
	if isErrNoRows(err) {
		previous, previousState = 0, ""
	}
	if photonStateRank(previousState) > photonStateRank(state) {
		state, cost = previousState, previous
	} else if state == PhotonStatePriced && previousState == PhotonStatePriced {
		cost = math.Max(previous, cost)
	}
	if _, err := tx.Exec(`
		INSERT INTO gateway_account_photon_runs (account_id, run_id, request_id, cost, photon_state, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(account_id, run_id) DO UPDATE SET
			cost = excluded.cost, photon_state = excluded.photon_state,
			request_id = CASE WHEN excluded.request_id != '' THEN excluded.request_id ELSE gateway_account_photon_runs.request_id END,
			updated_at = excluded.updated_at`,
		accountID, runID, strings.TrimSpace(requestID), cost, state, time.Now().UTC().UnixMilli()); err != nil {
		return err
	}

	// A numeric observation counts as "the bill exists", whether it is a priced
	// estimate or the final settled amount. The refresh window is armed on that
	// event only, so it can never sample a balance before a bill was recorded.

	// The estimate is only a delta on top of a real snapshot. Without one there is
	// no baseline to subtract from, and inventing a balance here would let the
	// router weight an account that was never queried.
	var (
		photon, org        float64
		snapshotSec        int64
		consumed, estimate sql.NullFloat64
	)
	if err := tx.QueryRow(`SELECT photon_balance, org_balance, balance_updated_at, balance_consumed, effective_balance
		FROM accounts WHERE id = ?`, accountID).Scan(&photon, &org, &snapshotSec, &consumed, &estimate); err != nil {
		if isErrNoRows(err) {
			// A deleted account keeps its ledger row (the round did happen) but has
			// no balance left to adjust.
			return nil
		}
		return err
	}
	if snapshotSec <= 0 {
		return nil
	}
	baseline := math.Max(0, photon) + math.Max(0, org)
	used := consumed.Float64
	if !consumed.Valid {
		used = 0
	}
	used = math.Max(0, used+(cost-previous))
	if used > baseline {
		used = baseline
	}
	next := baseline - used
	var storedEstimate any
	if used > 0 {
		storedEstimate = next
	}
	now := time.Now().UTC()
	if _, err := tx.Exec(`UPDATE accounts SET balance_consumed = ?, effective_balance = ?, balance_estimated_at = ?
		WHERE id = ?`, used, storedEstimate, now.Unix(), accountID); err != nil {
		return err
	}
	return nil
}

// AccountBalanceEstimate returns the stored estimate and its observation time.
// ok is false when no estimate is active, in which case the live snapshot is the
// best available value.
func (s *Store) AccountBalanceEstimate(accountID string) (estimate float64, at time.Time, ok bool, err error) {
	if s == nil || s.db == nil {
		return 0, time.Time{}, false, nil
	}
	var (
		value sql.NullFloat64
		sec   int64
	)
	err = s.db.QueryRow(`SELECT effective_balance, balance_estimated_at FROM accounts WHERE id = ?`,
		strings.TrimSpace(accountID)).Scan(&value, &sec)
	if isErrNoRows(err) {
		return 0, time.Time{}, false, nil
	}
	if err != nil {
		return 0, time.Time{}, false, err
	}
	if !value.Valid {
		return 0, time.Time{}, false, nil
	}
	return value.Float64, fromUnix(sec), true, nil
}
