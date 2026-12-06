package store

import (
	"strings"
	"time"
)

// GatewayKeyUsageSummary combines durable all-time counters with the retained
// local-calendar-day rows used for daily quota enforcement.
func (s *Store) GatewayKeyUsageSummary(now time.Time, timezone string) (map[string]GatewayKeyUsage, error) {
	out := make(map[string]GatewayKeyUsage)
	if s == nil || s.db == nil {
		return out, nil
	}
	rows, err := s.db.Query(`SELECT api_key_id, request_count, total_tokens, last_used_at FROM gateway_key_usage_totals`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var keyID string
		var requests, tokens, lastSec int64
		if err := rows.Scan(&keyID, &requests, &tokens, &lastSec); err != nil {
			_ = rows.Close()
			return nil, err
		}
		u := GatewayKeyUsage{APIKeyID: keyID, RequestCount: requests, TotalTokens: tokens}
		if lastSec > 0 {
			t := time.Unix(lastSec, 0).UTC()
			u.LastUsedAt = &t
		}
		out[keyID] = u
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	daily, err := s.gatewayDailyUsage(now, timezone, "")
	if err != nil {
		return nil, err
	}
	for keyID, counter := range daily {
		u := out[keyID]
		u.APIKeyID = keyID
		u.TodayRequests = counter.requests
		u.TodayTokens = counter.tokens
		u.TodayPhotons = counter.photons
		out[keyID] = u
	}

	photonRows, err := s.db.Query(`SELECT api_key_id, COALESCE(photon_total, 0) FROM gateway_key_photon_totals`)
	if err != nil {
		return nil, err
	}
	for photonRows.Next() {
		var keyID string
		var total float64
		if err := photonRows.Scan(&keyID, &total); err != nil {
			_ = photonRows.Close()
			return nil, err
		}
		u := out[keyID]
		u.APIKeyID = keyID
		u.PhotonTotal = total
		out[keyID] = u
	}
	if err := photonRows.Err(); err != nil {
		_ = photonRows.Close()
		return nil, err
	}
	_ = photonRows.Close()
	return out, nil
}

// GatewayKeyUsageForAdmission returns durable total usage and retained daily
// usage without loading individual request rows.
func (s *Store) GatewayKeyUsageForAdmission(apiKeyID string, now time.Time, timezone string) (totalTokens, todayTokens int64, err error) {
	if s == nil || s.db == nil || strings.TrimSpace(apiKeyID) == "" {
		return 0, 0, nil
	}
	if err = s.db.QueryRow(`SELECT COALESCE(total_tokens, 0) FROM gateway_key_usage_totals WHERE api_key_id = ?`, apiKeyID).Scan(&totalTokens); err != nil && !isErrNoRows(err) {
		return 0, 0, err
	}
	daily, err := s.gatewayDailyUsage(now, timezone, apiKeyID)
	if err != nil {
		return 0, 0, err
	}
	todayTokens = daily[apiKeyID].tokens
	return totalTokens, todayTokens, nil
}

// gatewayDailyPhotonUsage reads daily photon consumption from the durable per-run
// billing ledger. Each run appears once with its strongest observation, so tool
// loops, repeated priced refreshes, and a history clear cannot double count.
func (s *Store) gatewayDailyPhotonUsage(now time.Time, timezone, apiKeyID string) (map[string]float64, error) {
	out := make(map[string]float64)
	dayStart := gatewayDayStart(now, timezone)
	query := `
		SELECT api_key_id, COALESCE(SUM(MAX(0, cost)), 0) FROM gateway_photon_runs
		WHERE created_at >= ? AND photon_state IN ('` + PhotonStatePriced + `', '` + PhotonStateSettled + `')`
	args := []any{dayStart}
	if apiKeyID != "" {
		query += ` AND api_key_id = ?`
		args = append(args, apiKeyID)
	}
	query += ` GROUP BY api_key_id`
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var keyID string
		var photons float64
		if err := rows.Scan(&keyID, &photons); err != nil {
			return nil, err
		}
		if strings.TrimSpace(keyID) == "" {
			keyID = "default"
		}
		out[keyID] += photons
	}
	return out, rows.Err()
}

func gatewayDayStart(now time.Time, timezone string) int64 {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if strings.TrimSpace(timezone) == "" {
		timezone = "Asia/Shanghai"
	}
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		loc = time.FixedZone("CST", 8*3600)
	}
	y, m, d := now.In(loc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, loc).UTC().Unix()
}

// gatewayDailyUsage combines the retained current-day logs with the durable
// baseline captured before an administrator clears analytics history. Photon
// usage comes from the durable per-run ledger instead, because a round priced or
// settled after a history clear has no log row left to aggregate.
func (s *Store) gatewayDailyUsage(now time.Time, timezone, apiKeyID string) (map[string]gatewayDailyCounter, error) {
	out := make(map[string]gatewayDailyCounter)
	dayStart := gatewayDayStart(now, timezone)
	baselineQuery := `SELECT api_key_id, request_count, total_tokens FROM gateway_key_daily_baselines WHERE day_start = ?`
	baselineArgs := []any{dayStart}
	if apiKeyID != "" {
		baselineQuery += ` AND api_key_id = ?`
		baselineArgs = append(baselineArgs, apiKeyID)
	}
	baselineRows, err := s.db.Query(baselineQuery, baselineArgs...)
	if err != nil {
		return nil, err
	}
	for baselineRows.Next() {
		var keyID string
		var counter gatewayDailyCounter
		if err := baselineRows.Scan(&keyID, &counter.requests, &counter.tokens); err != nil {
			_ = baselineRows.Close()
			return nil, err
		}
		out[keyID] = counter
	}
	if err := baselineRows.Err(); err != nil {
		_ = baselineRows.Close()
		return nil, err
	}
	_ = baselineRows.Close()

	logQuery := `
		SELECT api_key_id, COUNT(*),
		       COALESCE(SUM(CASE WHEN total_tokens > 0 THEN total_tokens ELSE prompt_tokens + completion_tokens END), 0)
		FROM gateway_usage_logs WHERE created_at >= ? AND counted = 1`
	logArgs := []any{dayStart}
	if apiKeyID != "" {
		logQuery += ` AND api_key_id = ?`
		logArgs = append(logArgs, apiKeyID)
	}
	logQuery += ` GROUP BY api_key_id`
	logRows, err := s.db.Query(logQuery, logArgs...)
	if err != nil {
		return nil, err
	}
	defer logRows.Close()
	for logRows.Next() {
		var keyID string
		var counter gatewayDailyCounter
		if err := logRows.Scan(&keyID, &counter.requests, &counter.tokens); err != nil {
			return nil, err
		}
		if strings.TrimSpace(keyID) == "" {
			keyID = "default"
		}
		baseline := out[keyID]
		baseline.requests += counter.requests
		baseline.tokens += counter.tokens
		out[keyID] = baseline
	}
	if err := logRows.Err(); err != nil {
		return nil, err
	}
	dailyPhotons, err := s.gatewayDailyPhotonUsage(now, timezone, apiKeyID)
	if err != nil {
		return nil, err
	}
	for keyID, photons := range dailyPhotons {
		counter := out[keyID]
		counter.photons += photons
		out[keyID] = counter
	}
	return out, nil
}

// backfillGatewayKeyUsageTotals imports pre-existing analytics exactly once.
// Subsequent writes use transactional upserts, so retention purges never reduce
// the lifetime token balance used for quota admission.
func (s *Store) backfillGatewayKeyUsageTotals() error {
	var done string
	err := s.db.QueryRow(`SELECT value FROM meta WHERE key = 'gateway_key_usage_totals_backfilled_v1'`).Scan(&done)
	if err == nil && done == "1" {
		return nil
	}
	if err != nil && !isErrNoRows(err) {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.Exec(`
		INSERT INTO gateway_key_usage_totals (api_key_id, request_count, total_tokens, last_used_at)
		SELECT CASE WHEN api_key_id = '' THEN 'default' ELSE api_key_id END,
		       COUNT(*),
		       COALESCE(SUM(CASE WHEN total_tokens > 0 THEN total_tokens ELSE prompt_tokens + completion_tokens END), 0),
		       COALESCE(MAX(created_at), 0)
		FROM gateway_usage_logs GROUP BY CASE WHEN api_key_id = '' THEN 'default' ELSE api_key_id END
		ON CONFLICT(api_key_id) DO NOTHING`)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT OR REPLACE INTO meta(key, value) VALUES ('gateway_key_usage_totals_backfilled_v1', '1')`); err != nil {
		return err
	}
	return tx.Commit()
}
