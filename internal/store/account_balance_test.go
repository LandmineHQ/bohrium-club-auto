package store

import (
	"database/sql"
	"math"
	"path/filepath"
	"testing"
	"time"
)

// seedBalanceAccount creates one account with a real snapshot, which is the
// precondition for any settlement estimate to apply.
func seedBalanceAccount(t *testing.T, st *Store, uid int64, photon, org float64) *Account {
	t.Helper()
	acc := seedAccount(t, st, uid)
	if err := st.UpdateAccountBalance(acc.ID, photon, org, 0); err != nil {
		t.Fatalf("seed balance: %v", err)
	}
	updated, ok, err := st.GetAccount(acc.ID)
	if err != nil || !ok {
		t.Fatalf("reload seeded account: ok=%v err=%v", ok, err)
	}
	return updated
}

// recordRun writes the request row a settlement belongs to.
func recordRun(t *testing.T, st *Store, requestID, keyID, accountID, runID string) {
	t.Helper()
	if err := st.RecordGatewayUsage(GatewayUsageRecord{
		ID: requestID, APIKeyID: keyID, AccountID: accountID, RunID: runID,
		Model: "dsflash-high", Status: 200, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("record usage %s: %v", requestID, err)
	}
}

func assertClose(t *testing.T, label string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-9 {
		t.Fatalf("%s = %v, want %v", label, got, want)
	}
}

// TestSettlementEstimateRequiresSnapshot pins the rule that a local deduction can
// only be a delta on a real reading: without one, the balance must stay unknown.
func TestSettlementEstimateRequiresSnapshot(t *testing.T) {
	st := newTestStore(t)
	acc := seedAccount(t, st, 2001)
	recordRun(t, st, "req-1", "key", acc.ID, "run-1")

	if err := st.UpdateGatewayUsagePhotonForAccount("req-1", "key", acc.ID, PhotonStatePriced, 5); err != nil {
		t.Fatalf("priced observation: %v", err)
	}
	got, ok, err := st.GetAccount(acc.ID)
	if err != nil || !ok {
		t.Fatalf("reload account: ok=%v err=%v", ok, err)
	}
	if got.EffectiveBalanceEstimate != nil {
		t.Fatalf("estimate must stay unset without a snapshot, got %v", *got.EffectiveBalanceEstimate)
	}
	if got.BalanceIsEstimate() {
		t.Fatal("a never-queried account must not report an estimate")
	}
	assertClose(t, "photon", got.PhotonBalance, 0)
	assertClose(t, "org", got.OrgBalance, 0)
}

// TestSettlementEstimateAppliesOnlyIncrements walks the priced -> priced ->
// settled correction sequence for a single round.
func TestSettlementEstimateAppliesOnlyIncrements(t *testing.T) {
	st := newTestStore(t)
	acc := seedBalanceAccount(t, st, 2002, 100, 50)
	snapshotAt := acc.BalanceUpdatedAt
	recordRun(t, st, "req-1", "key", acc.ID, "run-1")

	steps := []struct {
		state string
		cost  float64
		want  float64
	}{
		{PhotonStatePriced, 5, 145},
		{PhotonStatePriced, 8, 142},  // only the +3 revision is deducted
		{PhotonStateSettled, 6, 144}, // settlement revises the estimate downwards
	}
	for i, step := range steps {
		if err := st.UpdateGatewayUsagePhotonForAccount("req-1", "key", acc.ID, step.state, step.cost); err != nil {
			t.Fatalf("step %d (%s): %v", i, step.state, err)
		}
		got, ok, err := st.GetAccount(acc.ID)
		if err != nil || !ok {
			t.Fatalf("reload after step %d: ok=%v err=%v", i, ok, err)
		}
		assertClose(t, "effective estimate", got.EffectiveBalance(), step.want)
		if !got.BalanceUpdatedAt.Equal(snapshotAt) {
			t.Fatalf("step %d moved the live snapshot time: %v -> %v", i, snapshotAt, got.BalanceUpdatedAt)
		}
		assertClose(t, "personal snapshot", got.PhotonBalance, 100)
		assertClose(t, "org snapshot", got.OrgBalance, 50)
		if !got.BalanceIsEstimate() {
			t.Fatalf("step %d must report an estimate", i)
		}
	}
}

// TestSettlementEstimateDeduplicatesAcrossKeys proves the account ledger, not the
// per-key ledger, decides what one account has already been charged.
func TestSettlementEstimateDeduplicatesAcrossKeys(t *testing.T) {
	st := newTestStore(t)
	acc := seedBalanceAccount(t, st, 2003, 100, 0)
	recordRun(t, st, "req-a", "key-a", acc.ID, "run-shared")
	recordRun(t, st, "req-b", "key-b", acc.ID, "run-shared")

	if err := st.UpdateGatewayUsagePhotonForAccount("req-a", "key-a", acc.ID, PhotonStateSettled, 8); err != nil {
		t.Fatalf("first settlement: %v", err)
	}
	if err := st.UpdateGatewayUsagePhotonForAccount("req-b", "key-b", acc.ID, PhotonStateSettled, 8); err != nil {
		t.Fatalf("second settlement: %v", err)
	}
	got, _, err := st.GetAccount(acc.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	assertClose(t, "effective estimate", got.EffectiveBalance(), 92)
}

// TestSettlementEstimateIgnoresNonAmountStates pins that only a real amount moves
// the balance; unknown is not zero.
func TestSettlementEstimateIgnoresNonAmountStates(t *testing.T) {
	st := newTestStore(t)
	acc := seedBalanceAccount(t, st, 2004, 100, 0)
	recordRun(t, st, "req-1", "key", acc.ID, "run-1")

	for _, state := range []string{PhotonStateUnknown, PhotonStatePending} {
		if err := st.UpdateGatewayUsagePhotonForAccount("req-1", "key", acc.ID, state, 7); err != nil {
			t.Fatalf("%s observation: %v", state, err)
		}
	}
	got, _, err := st.GetAccount(acc.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got.EffectiveBalanceEstimate != nil {
		t.Fatalf("non-amount states must not create an estimate, got %v", *got.EffectiveBalanceEstimate)
	}
	assertClose(t, "effective balance", got.EffectiveBalance(), 100)
}

// TestSettlementEstimateClampsAndResets covers the floor at zero and the reset a
// fresh live reading performs.
func TestSettlementEstimateClampsAndResets(t *testing.T) {
	st := newTestStore(t)
	acc := seedBalanceAccount(t, st, 2005, 100, 0)
	recordRun(t, st, "req-1", "key", acc.ID, "run-1")

	if err := st.UpdateGatewayUsagePhotonForAccount("req-1", "key", acc.ID, PhotonStateSettled, 1000); err != nil {
		t.Fatalf("oversized settlement: %v", err)
	}
	got, _, err := st.GetAccount(acc.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	assertClose(t, "clamped estimate", got.EffectiveBalance(), 0)

	if err := st.UpdateAccountBalance(acc.ID, 200, 0, 0); err != nil {
		t.Fatalf("fresh snapshot: %v", err)
	}
	got, _, err = st.GetAccount(acc.ID)
	if err != nil {
		t.Fatalf("reload after refresh: %v", err)
	}
	if got.EffectiveBalanceEstimate != nil || got.BalanceIsEstimate() {
		t.Fatal("a live query must clear the estimate")
	}
	assertClose(t, "refreshed effective balance", got.EffectiveBalance(), 200)
	var consumed float64
	if err := st.db.QueryRow(`SELECT balance_consumed FROM accounts WHERE id = ?`, acc.ID).Scan(&consumed); err != nil {
		t.Fatalf("read consumed: %v", err)
	}
	assertClose(t, "consumed reset", consumed, 0)
}

// TestSettlementEstimateSurvivesAnalyticsClear proves the request identity keeps
// the account attribution after the analytics row is gone.
func TestSettlementEstimateSurvivesAnalyticsClear(t *testing.T) {
	st := newTestStore(t)
	acc := seedBalanceAccount(t, st, 2006, 100, 0)
	recordRun(t, st, "req-1", "key", acc.ID, "run-1")

	if err := st.UpdateGatewayUsagePhotonForAccount("req-1", "key", acc.ID, PhotonStatePriced, 10); err != nil {
		t.Fatalf("priced observation: %v", err)
	}
	if _, err := st.db.Exec(`DELETE FROM gateway_usage_logs`); err != nil {
		t.Fatalf("clear analytics: %v", err)
	}
	// The analytics row is gone but the persisted billing identity still names the
	// request and its account, so the final settlement lands on the right balance.
	if err := st.UpdateGatewayUsagePhotonForAccount("req-1", "key", "", PhotonStateSettled, 12); err != nil {
		t.Fatalf("settlement without analytics row: %v", err)
	}
	got, _, err := st.GetAccount(acc.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	assertClose(t, "effective estimate", got.EffectiveBalance(), 88)
}

// TestBalanceRefreshWindowIsSingleAndConsumable pins the one-window rule.
func TestBalanceRefreshWindowIsSingleAndConsumable(t *testing.T) {
	st := newTestStore(t)
	acc := seedAccount(t, st, 2007)
	now := time.Now().UTC()
	first := now.Add(5 * time.Minute)

	if err := st.ArmBalanceRefreshWindow(acc.ID, now, first); err != nil {
		t.Fatalf("arm: %v", err)
	}
	if err := st.ArmBalanceRefreshWindow(acc.ID, now, now.Add(9*time.Minute)); err != nil {
		t.Fatalf("re-arm: %v", err)
	}
	dueAt, ok, err := st.NextBalanceRefreshDueAt()
	if err != nil || !ok {
		t.Fatalf("next due: ok=%v err=%v", ok, err)
	}
	// The stored due time has millisecond resolution.
	if dueAt.Sub(first) > time.Millisecond || first.Sub(dueAt) > time.Millisecond {
		t.Fatalf("due time moved on re-arm: %v -> %v", first, dueAt)
	}

	if windows, err := st.ListDueBalanceRefreshWindows(now.Add(time.Minute), 0); err != nil || len(windows) != 0 {
		t.Fatalf("a pending window must not be due early: %d err=%v", len(windows), err)
	}
	windows, err := st.ListDueBalanceRefreshWindows(now.Add(6*time.Minute), 0)
	if err != nil || len(windows) != 1 {
		t.Fatalf("due windows = %d, err=%v", len(windows), err)
	}
	claimed, err := st.ConsumeBalanceRefreshWindow(acc.ID)
	if err != nil || !claimed {
		t.Fatalf("first claim = %v, err=%v", claimed, err)
	}
	claimed, err = st.ConsumeBalanceRefreshWindow(acc.ID)
	if err != nil || claimed {
		t.Fatalf("second claim = %v, err=%v", claimed, err)
	}
	if _, ok, err := st.NextBalanceRefreshDueAt(); err != nil || ok {
		t.Fatalf("window must be gone: ok=%v err=%v", ok, err)
	}
}

// TestOpenMigratesAccountBalanceColumns guards the upgrade path for a database
// created before settlement estimates existed.
func TestOpenMigratesAccountBalanceColumns(t *testing.T) {
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "bohrium.db")
	raw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	const legacyDDL = `
CREATE TABLE accounts (
    id TEXT PRIMARY KEY, user_id INTEGER NOT NULL UNIQUE, org_id INTEGER NOT NULL DEFAULT 0,
    user_type INTEGER NOT NULL DEFAULT 0, label TEXT NOT NULL DEFAULT '', nickname TEXT NOT NULL DEFAULT '',
    phone TEXT NOT NULL DEFAULT '', email TEXT NOT NULL DEFAULT '', avatar TEXT NOT NULL DEFAULT '',
    token TEXT NOT NULL, login_method TEXT NOT NULL DEFAULT '', club_bound INTEGER NOT NULL DEFAULT 0,
    expires_at INTEGER NOT NULL DEFAULT 0, last_login_at INTEGER NOT NULL DEFAULT 0,
    last_refresh_at INTEGER NOT NULL DEFAULT 0, store_id TEXT NOT NULL,
    pool_enabled INTEGER NOT NULL DEFAULT 0, pool_order INTEGER NOT NULL DEFAULT 0,
    checkin_enabled INTEGER NOT NULL DEFAULT 1, photon_balance REAL NOT NULL DEFAULT 0,
    org_balance REAL NOT NULL DEFAULT 0, wallet_balance_cny REAL NOT NULL DEFAULT 0,
    balance_updated_at INTEGER NOT NULL DEFAULT 0, health_status TEXT NOT NULL DEFAULT 'active',
    cooldown_until INTEGER NOT NULL DEFAULT 0, last_error TEXT NOT NULL DEFAULT '',
    last_scheduled_day TEXT NOT NULL DEFAULT '', last_run_at INTEGER NOT NULL DEFAULT 0,
    last_run_summary TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL
);
CREATE TABLE gateway_photon_requests (
    request_id TEXT PRIMARY KEY, api_key_id TEXT NOT NULL, run_id TEXT NOT NULL, created_at INTEGER NOT NULL DEFAULT 0
);
`
	if _, err := raw.Exec(legacyDDL); err != nil {
		_ = raw.Close()
		t.Fatalf("create legacy schema: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	st, err := Open(dataDir)
	if err != nil {
		t.Fatalf("Open must migrate the pre-estimate schema: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	for _, col := range []string{"effective_balance", "balance_estimated_at", "balance_consumed"} {
		exists, err := st.columnExists("accounts", col)
		if err != nil || !exists {
			t.Fatalf("accounts.%s missing after migration (err=%v)", col, err)
		}
	}
	exists, err := st.columnExists("gateway_photon_requests", "account_id")
	if err != nil || !exists {
		t.Fatalf("gateway_photon_requests.account_id missing after migration (err=%v)", err)
	}
}
