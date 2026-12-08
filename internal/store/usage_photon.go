package store

import (
	"database/sql"
	"fmt"
	"math"
	"strings"
	"time"
)

// GatewayKeyPhotonUsageForAdmission returns the durable photon consumption used
// by photon quota admission.
func (s *Store) GatewayKeyPhotonUsageForAdmission(apiKeyID string) (float64, error) {
	if s == nil || s.db == nil || strings.TrimSpace(apiKeyID) == "" {
		return 0, nil
	}
	var total float64
	err := s.db.QueryRow(`SELECT COALESCE(photon_total, 0) FROM gateway_key_photon_totals WHERE api_key_id = ?`, apiKeyID).Scan(&total)
	if err != nil && !isErrNoRows(err) {
		return 0, err
	}
	return total, nil
}

// GatewayKeyDailyPhotonUsageForAdmission returns the photon consumption of the
// current scheduler-timezone calendar day, read from the durable per-run billing
// ledger so a history clear or a restart cannot lose or duplicate it.
func (s *Store) GatewayKeyDailyPhotonUsageForAdmission(apiKeyID string, now time.Time, timezone string) (float64, error) {
	apiKeyID = strings.TrimSpace(apiKeyID)
	if s == nil || s.db == nil || apiKeyID == "" {
		return 0, nil
	}
	daily, err := s.gatewayDailyUsage(now, timezone, apiKeyID)
	if err != nil {
		return 0, err
	}
	return daily[apiKeyID].photons, nil
}

// UpdateGatewayUsagePhoton records the strongest observation of a billed round.
// The stored request determines ownership; apiKeyID is kept for caller compatibility
// and must never move an existing request's costs to another key.
//
// accountID is the account that actually spent the photons. It is persisted with
// the request identity so a settlement arriving after the analytics row was
// cleared still lands on the right account's balance estimate. An empty value
// falls back to the recorded owner.
func (s *Store) UpdateGatewayUsagePhoton(requestID, apiKeyID, state string, cost float64) error {
	return s.UpdateGatewayUsagePhotonForAccount(requestID, apiKeyID, "", state, cost)
}

// UpdateGatewayUsagePhotonForAccount is UpdateGatewayUsagePhoton with the routing
// owner supplied by the caller that observed the round.
func (s *Store) UpdateGatewayUsagePhotonForAccount(requestID, apiKeyID, accountID, state string, cost float64) error {
	if s == nil || s.db == nil || strings.TrimSpace(requestID) == "" {
		return nil
	}
	if strings.TrimSpace(state) == "" {
		state = PhotonStatePriced
	}
	if err := validatePhotonObservation(state, cost); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := updateGatewayUsagePhoton(tx, requestID, accountID, state, cost); err != nil {
		return err
	}
	return tx.Commit()
}

func validatePhotonObservation(state string, cost float64) error {
	switch state {
	case PhotonStatePending, PhotonStateUnknown, PhotonStateShared:
		return nil
	case PhotonStatePriced, PhotonStateSettled:
		if cost >= 0 && !math.IsNaN(cost) && !math.IsInf(cost, 0) {
			return nil
		}
		return fmt.Errorf("invalid photon cost: %v", cost)
	default:
		return fmt.Errorf("invalid photon state: %q", state)
	}
}

func photonStateRank(state string) int {
	switch state {
	case PhotonStatePriced:
		return 1
	case PhotonStateSettled:
		return 2
	default:
		return 0
	}
}

func updateGatewayUsagePhoton(tx *sql.Tx, requestID, accountID, state string, cost float64) error {
	return updateGatewayUsagePhotonTx(tx, requestID, accountID, state, cost, true)
}

// updateGatewayUsagePhotonTx is updateGatewayUsagePhoton with the account-balance
// side effect made optional. The one-time migration replay refreshes the key
// ledger exactly as before but must never retroactively subtract a historical
// charge from an account's current snapshot.
func updateGatewayUsagePhotonTx(tx *sql.Tx, requestID, accountID, state string, cost float64, creditAccount bool) error {
	var keyID, runID, previousState, ownerAccount string
	var previous float64
	var createdAt int64
	err := tx.QueryRow(`SELECT api_key_id, run_id, COALESCE(photon_cost, 0), photon_state, created_at, COALESCE(account_id, '') FROM gateway_usage_logs WHERE id = ?`, requestID).
		Scan(&keyID, &runID, &previous, &previousState, &createdAt, &ownerAccount)
	if isErrNoRows(err) {
		// Analytics may be cleared while the asynchronous bill is still pending.
		err = tx.QueryRow(`SELECT api_key_id, run_id, created_at, COALESCE(account_id, '') FROM gateway_photon_requests WHERE request_id = ?`, requestID).
			Scan(&keyID, &runID, &createdAt, &ownerAccount)
	}
	if err != nil {
		return fmt.Errorf("find gateway billing request %q: %w", requestID, err)
	}
	if accountID = strings.TrimSpace(accountID); accountID == "" {
		accountID = strings.TrimSpace(ownerAccount)
	}
	if accountID != "" {
		// Lock the request to the account that first observed it. A replay from a
		// different account must not move the charge onto another balance.
		if _, err := tx.Exec(`UPDATE gateway_photon_requests SET account_id = ? WHERE request_id = ? AND COALESCE(account_id, '') = ''`,
			accountID, requestID); err != nil {
			return err
		}
	}
	keyID = strings.TrimSpace(keyID)
	if keyID == "" {
		keyID = "default"
	}
	runID = strings.TrimSpace(runID)
	if runID == "" && photonStateRank(state) > 0 {
		// A request outside a billed round still needs a ledger identity so its
		// daily photon cost survives an analytics clear. The prefix keeps it
		// distinguishable from a canonical UUID run ID.
		runID = requestChargeID(requestID)
	}
	if runID != "" {
		if photonStateRank(state) > 0 {
			return creditPhotonRun(tx, runID, keyID, requestID, accountID, state, cost, createdAt, creditAccount)
		}
		var owner string
		err := tx.QueryRow(`SELECT request_id FROM gateway_photon_runs WHERE api_key_id = ? AND run_id = ?`, keyID, runID).Scan(&owner)
		if err == nil {
			// A late timeout/pending response cannot undo a priced or settled run.
			if owner == requestID {
				return nil
			}
			_, err = tx.Exec(`UPDATE gateway_usage_logs SET photon_cost = 0, photon_state = ?, photon_currency = 'PHOTON' WHERE id = ?`, PhotonStateShared, requestID)
			return err
		}
		if !isErrNoRows(err) {
			return err
		}
	}
	if previousState == PhotonStateShared || photonStateRank(previousState) > photonStateRank(state) {
		return nil
	}
	if previousState == PhotonStatePriced && state == PhotonStatePriced {
		cost = math.Max(previous, cost)
	}
	if photonStateRank(previousState) == 0 {
		previous = 0
	}
	var amount any
	if photonStateRank(state) > 0 {
		amount = cost
	} else {
		cost = 0
		if state == PhotonStateShared {
			amount = 0
		}
	}
	if _, err := tx.Exec(`UPDATE gateway_usage_logs SET photon_cost = ?, photon_state = ?, photon_currency = 'PHOTON' WHERE id = ?`, amount, state, requestID); err != nil {
		return err
	}
	return addKeyPhotonDelta(tx, keyID, cost-previous)
}

// requestChargeID is the ledger identity of a priced request that carries no
// billed round, so per-run daily accounting also covers pre-run records.
func requestChargeID(requestID string) string {
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return ""
	}
	return "request:" + requestID
}

func addKeyPhotonDelta(tx *sql.Tx, keyID string, delta float64) error {
	if delta == 0 {
		return nil
	}
	_, err := tx.Exec(`
		INSERT INTO gateway_key_photon_totals (api_key_id, photon_total, updated_at)
		VALUES (?, MAX(0, ?), ?)
		ON CONFLICT(api_key_id) DO UPDATE SET
			photon_total = MAX(0, photon_total + ?), updated_at = excluded.updated_at`,
		keyID, delta, time.Now().UTC().Unix(), delta)
	return err
}

// FirstRequestIDForRun returns the established billing owner request ID for
// (apiKeyID, runID), or the earliest recorded request ID for that run if billing
// has not elected an owner yet.
func (s *Store) FirstRequestIDForRun(apiKeyID, runID string) (string, error) {
	if s == nil || s.db == nil {
		return "", nil
	}
	apiKeyID = strings.TrimSpace(apiKeyID)
	if apiKeyID == "" {
		apiKeyID = "default"
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return "", nil
	}
	var reqID string
	err := s.db.QueryRow(`SELECT request_id FROM gateway_photon_runs WHERE api_key_id = ? AND run_id = ?`, apiKeyID, runID).Scan(&reqID)
	if err == nil && strings.TrimSpace(reqID) != "" {
		return strings.TrimSpace(reqID), nil
	}
	if err != nil && !isErrNoRows(err) {
		return "", err
	}
	err = s.db.QueryRow(`SELECT request_id FROM gateway_photon_requests WHERE api_key_id = ? AND run_id = ? ORDER BY rowid ASC LIMIT 1`, apiKeyID, runID).Scan(&reqID)
	if isErrNoRows(err) {
		return "", nil
	}
	return strings.TrimSpace(reqID), err
}

// GetPhotonRunObservation returns the persisted cost and state for (apiKeyID, runID), if any.
func (s *Store) GetPhotonRunObservation(apiKeyID, runID string) (cost float64, state string, ok bool, err error) {
	if s == nil || s.db == nil {
		return 0, "", false, nil
	}
	apiKeyID = strings.TrimSpace(apiKeyID)
	if apiKeyID == "" {
		apiKeyID = "default"
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return 0, "", false, nil
	}
	err = s.db.QueryRow(`SELECT cost, photon_state FROM gateway_photon_runs WHERE api_key_id = ? AND run_id = ?`, apiKeyID, runID).Scan(&cost, &state)
	if isErrNoRows(err) {
		return 0, "", false, nil
	}
	if err != nil {
		return 0, "", false, err
	}
	return cost, strings.TrimSpace(state), true, nil
}

// ListPendingPhotonRecords returns recent generation rows whose photon cost has
// not been resolved yet, so a restarted gateway can resume polling instead of
// leaving them pending forever.
func (s *Store) ListPendingPhotonRecords(limit int) ([]GatewayUsageRecord, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	query := `SELECT ` + usageSelectColumns + ` FROM gateway_usage_logs
		WHERE photon_state IN ('` + PhotonStatePending + `', '` + PhotonStatePriced + `') AND run_id != ''
		ORDER BY created_at ASC`
	var args []any
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]GatewayUsageRecord, 0)
	for rows.Next() {
		rec, err := scanUsageRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// ensurePhotonLedgerColumns adds the billing timestamps that daily photon quotas
// rely on, then indexes them. It is idempotent so every boot can run it.
func (s *Store) ensurePhotonLedgerColumns() error {
	for _, table := range []string{"gateway_photon_runs", "gateway_photon_requests"} {
		rows, err := s.db.Query(`PRAGMA table_info(` + table + `)`)
		if err != nil {
			return err
		}
		exists := false
		for rows.Next() {
			var (
				cid       int
				name, typ string
				nn, pk    int
				dflt      any
			)
			if rows.Scan(&cid, &name, &typ, &nn, &dflt, &pk) == nil && strings.EqualFold(name, "created_at") {
				exists = true
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
		if exists {
			continue
		}
		if _, err := s.db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN created_at INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	_, err := s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_photon_runs_key_created ON gateway_photon_runs(api_key_id, created_at)`)
	return err
}

// backfillPhotonLedgerTimestamps gives pre-existing billing rows the observation
// time they would have been written with today. Retained analytics are the
// authoritative source; a run with no surviving request falls back to its last
// update, so daily accounting starts from the moment actually known.
func (s *Store) backfillPhotonLedgerTimestamps() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`
		UPDATE gateway_photon_requests SET created_at = COALESCE((
			SELECT l.created_at FROM gateway_usage_logs l WHERE l.id = gateway_photon_requests.request_id
		), 0) WHERE created_at = 0`); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		UPDATE gateway_photon_runs SET created_at = COALESCE(NULLIF(created_at, 0), (
			SELECT r.created_at FROM gateway_photon_requests r
			WHERE r.api_key_id = gateway_photon_runs.api_key_id AND r.request_id = gateway_photon_runs.request_id
		), (
			SELECT MIN(l.created_at) FROM gateway_usage_logs l
			WHERE l.api_key_id = gateway_photon_runs.api_key_id AND l.run_id = gateway_photon_runs.run_id
		), CASE WHEN updated_at > 1000000000000 THEN updated_at / 1000 ELSE updated_at END)
		WHERE created_at = 0`); err != nil {
		return err
	}
	return tx.Commit()
}

// migrateGatewayPhotonAccounting upgrades the original run-only primary key and
// imports retained observations exactly once. Usage outside retention is preserved
// as the durable total minus the old retained contribution.
func (s *Store) migrateGatewayPhotonAccounting() error {
	if _, err := s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_usage_key_run ON gateway_usage_logs(api_key_id, run_id)`); err != nil {
		return err
	}
	rows, err := s.db.Query(`PRAGMA table_info(gateway_photon_runs)`)
	if err != nil {
		return err
	}
	var keyPK, runPK int
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &pk); err != nil {
			_ = rows.Close()
			return err
		}
		if name == "api_key_id" {
			keyPK = pk
		} else if name == "run_id" {
			runPK = pk
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if keyPK != 1 || runPK != 2 {
		if _, err := tx.Exec(`ALTER TABLE gateway_photon_runs RENAME TO gateway_photon_runs_legacy;
			CREATE TABLE gateway_photon_runs (
				api_key_id TEXT NOT NULL DEFAULT '', run_id TEXT NOT NULL,
				request_id TEXT NOT NULL DEFAULT '', cost REAL NOT NULL DEFAULT 0,
				photon_state TEXT NOT NULL DEFAULT 'settled', created_at INTEGER NOT NULL DEFAULT 0,
				updated_at INTEGER NOT NULL DEFAULT 0,
				PRIMARY KEY (api_key_id, run_id));
			INSERT INTO gateway_photon_runs (api_key_id, run_id, request_id, cost, updated_at)
				SELECT CASE WHEN TRIM(api_key_id) = '' THEN 'default' ELSE TRIM(api_key_id) END,
					TRIM(run_id), request_id, MAX(0, cost), updated_at FROM gateway_photon_runs_legacy;
			DROP TABLE gateway_photon_runs_legacy;`); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_photon_runs_key_created ON gateway_photon_runs(api_key_id, created_at)`); err != nil {
		return err
	}
	var done string
	err = tx.QueryRow(`SELECT value FROM meta WHERE key = 'gateway_photon_accounting_v2'`).Scan(&done)
	if err == nil && done == "1" {
		return tx.Commit()
	}
	if err != nil && !isErrNoRows(err) {
		return err
	}
	if _, err := tx.Exec(`UPDATE gateway_usage_logs SET api_key_id = CASE WHEN TRIM(api_key_id) = '' THEN 'default' ELSE TRIM(api_key_id) END,
		run_id = TRIM(run_id);
		INSERT OR IGNORE INTO gateway_photon_requests (request_id, api_key_id, run_id, account_id, created_at)
		SELECT id, api_key_id, run_id, account_id, created_at FROM gateway_usage_logs WHERE run_id != '';`); err != nil {
		return err
	}
	readTotals := func(query string) (map[string]float64, error) {
		rows, err := tx.Query(query)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := make(map[string]float64)
		for rows.Next() {
			var key string
			var amount float64
			if err := rows.Scan(&key, &amount); err != nil {
				return nil, err
			}
			out[key] = amount
		}
		return out, rows.Err()
	}
	const retainedTotals = `SELECT api_key_id, COALESCE(SUM(MAX(0, photon_cost)), 0) FROM gateway_usage_logs
		WHERE photon_state IN ('priced', 'settled') GROUP BY api_key_id`
	previousRetained, err := readTotals(retainedTotals)
	if err != nil {
		return err
	}
	previousTotals, err := readTotals(`SELECT api_key_id, photon_total FROM gateway_key_photon_totals`)
	if err != nil {
		return err
	}
	observations, err := tx.Query(`SELECT id, photon_state, COALESCE(photon_cost, 0) FROM gateway_usage_logs
		WHERE photon_state IN ('priced', 'settled') ORDER BY created_at ASC, rowid ASC`)
	if err != nil {
		return err
	}
	type observation struct {
		id, state string
		cost      float64
	}
	var records []observation
	for observations.Next() {
		var rec observation
		if err := observations.Scan(&rec.id, &rec.state, &rec.cost); err != nil {
			_ = observations.Close()
			return err
		}
		if err := validatePhotonObservation(rec.state, rec.cost); err != nil {
			_ = observations.Close()
			return err
		}
		records = append(records, rec)
	}
	if err := observations.Err(); err != nil {
		_ = observations.Close()
		return err
	}
	_ = observations.Close()
	for _, rec := range records {
		// Replaying retained history refreshes the key ledger exactly as before. It
		// deliberately does not move any account balance: a historical row must never
		// retroactively subtract from an account's snapshot at boot.
		if err := updateGatewayUsagePhotonTx(tx, rec.id, "", rec.state, rec.cost, false); err != nil {
			return err
		}
	}
	currentRetained, err := readTotals(retainedTotals)
	if err != nil {
		return err
	}
	for key := range previousRetained {
		if _, ok := currentRetained[key]; !ok {
			currentRetained[key] = 0
		}
	}
	for key, amount := range currentRetained {
		total := math.Max(0, previousTotals[key]-previousRetained[key]) + amount
		if _, err := tx.Exec(`INSERT INTO gateway_key_photon_totals (api_key_id, photon_total, updated_at) VALUES (?, ?, ?)
			ON CONFLICT(api_key_id) DO UPDATE SET photon_total = excluded.photon_total, updated_at = excluded.updated_at`,
			key, total, time.Now().UTC().Unix()); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO meta(key, value) VALUES ('gateway_photon_accounting_v2', '1')`); err != nil {
		return err
	}
	return tx.Commit()
}

// creditPhotonRun owns both the durable delta and the single request carrying it.
// Any request may observe settlement, including one whose owner log was purged.
func creditPhotonRun(tx *sql.Tx, runID, keyID, requestID, accountID, state string, cost float64, createdAt int64, creditAccount bool) error {
	var owner, previousState string
	var previous float64
	err := tx.QueryRow(`SELECT request_id, cost, photon_state FROM gateway_photon_runs WHERE api_key_id = ? AND run_id = ?`, keyID, runID).
		Scan(&owner, &previous, &previousState)
	if err != nil && !isErrNoRows(err) {
		return err
	}
	if isErrNoRows(err) {
		owner = requestID
	} else if photonStateRank(previousState) > photonStateRank(state) {
		state, cost = previousState, previous
	} else if state == PhotonStatePriced && previousState == PhotonStatePriced {
		cost = math.Max(previous, cost)
	}
	// A round keeps the timestamp of its first observation: a late continuation
	// must never move an already counted round into another calendar day.
	if _, err := tx.Exec(`
		INSERT INTO gateway_photon_runs (api_key_id, run_id, request_id, cost, photon_state, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(api_key_id, run_id) DO UPDATE SET
			cost = excluded.cost, photon_state = excluded.photon_state, updated_at = excluded.updated_at,
			created_at = CASE WHEN gateway_photon_runs.created_at > 0 THEN gateway_photon_runs.created_at ELSE excluded.created_at END`,
		keyID, runID, owner, cost, state, createdAt, time.Now().UTC().UnixMilli()); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE gateway_usage_logs SET photon_cost = ?, photon_state = ?, photon_currency = 'PHOTON' WHERE id = ? AND api_key_id = ?`,
		cost, state, owner, keyID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE gateway_usage_logs SET photon_cost = 0, photon_state = ?, photon_currency = 'PHOTON'
		WHERE api_key_id = ? AND run_id = ? AND id != ?`, PhotonStateShared, keyID, runID, owner); err != nil {
		return err
	}
	if err := addKeyPhotonDelta(tx, keyID, cost-previous); err != nil {
		return err
	}
	if !creditAccount {
		return nil
	}
	return creditAccountPhotonRun(tx, runID, accountID, owner, state, cost)
}
