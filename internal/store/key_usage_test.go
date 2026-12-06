package store

import (
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestGatewayKeyLifetimeUsageSurvivesRetentionPurge(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	for _, rec := range []GatewayUsageRecord{
		{ID: "lifetime_old", CreatedAt: now.AddDate(0, 0, -200), APIKeyID: "key_quota", TotalTokens: 500, Status: 200},
		{ID: "lifetime_today", CreatedAt: now, APIKeyID: "key_quota", TotalTokens: 100, Status: 200},
		{ID: "lifetime_other", CreatedAt: now, APIKeyID: "key_other", TotalTokens: 999, Status: 200},
	} {
		if err := st.RecordGatewayUsage(rec); err != nil {
			t.Fatal(err)
		}
		// A repeated delivery of the same request ID must not double-bill the key.
		if err := st.RecordGatewayUsage(rec); err != nil {
			t.Fatal(err)
		}
	}

	summary, err := st.GatewayKeyUsageSummary(now, "Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	if got := summary["key_quota"]; got.RequestCount != 2 || got.TotalTokens != 600 || got.TodayRequests != 1 || got.TodayTokens != 100 || got.LastUsedAt == nil {
		t.Fatalf("unexpected lifetime summary: %+v", got)
	}
	purged, err := st.PurgeExpiredGatewayUsage(now, 180)
	if err != nil || purged != 1 {
		t.Fatalf("expected one old analytics row purged, purged=%d err=%v", purged, err)
	}
	total, today, err := st.GatewayKeyUsageForAdmission("key_quota", now, "Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	if total != 600 || today != 100 {
		t.Fatalf("retention purge must not reduce lifetime quota: total=%d today=%d", total, today)
	}

	cleared, err := st.ClearGatewayUsageInTimezone(now, "Asia/Shanghai")
	if err != nil || cleared != 2 {
		t.Fatalf("expected two remaining analytics rows cleared, cleared=%d err=%v", cleared, err)
	}
	total, today, err = st.GatewayKeyUsageForAdmission("key_quota", now, "Asia/Shanghai")
	if err != nil || total != 600 || today != 100 {
		t.Fatalf("clearing analytics must preserve quota counters: total=%d today=%d err=%v", total, today, err)
	}
	if err := st.RecordGatewayUsage(GatewayUsageRecord{ID: "lifetime_after_clear", CreatedAt: now, APIKeyID: "key_quota", TotalTokens: 50, Status: 200}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ClearGatewayUsageInTimezone(now, "Asia/Shanghai"); err != nil {
		t.Fatal(err)
	}
	total, today, err = st.GatewayKeyUsageForAdmission("key_quota", now, "Asia/Shanghai")
	if err != nil || total != 650 || today != 150 {
		t.Fatalf("repeated clear must keep baseline and new usage exactly once: total=%d today=%d err=%v", total, today, err)
	}
}

func TestGatewayKeyLifetimeUsageBackfillsLegacyLogs(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	legacyTime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if _, err := st.db.Exec(`INSERT INTO gateway_usage_logs (id, created_at, api_key_id, api_key_name, total_tokens, status) VALUES (?, ?, ?, ?, ?, ?)`,
		"legacy_quota_row", legacyTime.Unix(), "key_legacy", "Legacy", 1234, 200); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`DELETE FROM meta WHERE key = 'gateway_key_usage_totals_backfilled_v1'`); err != nil {
		t.Fatal(err)
	}
	if err := st.backfillGatewayKeyUsageTotals(); err != nil {
		t.Fatal(err)
	}
	total, _, err := st.GatewayKeyUsageForAdmission("key_legacy", time.Now().UTC(), "Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	if total != 1234 {
		t.Fatalf("expected backfilled total 1234, got %d", total)
	}
}

func TestGatewayKeyPhotonUsageTracksDeltasIdempotently(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Now().UTC()
	for _, id := range []string{"photon_req_1", "photon_req_2"} {
		if err := st.RecordGatewayUsage(GatewayUsageRecord{
			ID: id, CreatedAt: now, APIKeyID: "key_photon", Status: 200,
			RunID: "run-" + id, PhotonState: PhotonStatePending,
		}); err != nil {
			t.Fatalf("RecordGatewayUsage(%s): %v", id, err)
		}
	}

	// Priced estimate first, then the settled integer for the same request.
	if err := st.UpdateGatewayUsagePhoton("photon_req_1", "key_photon", PhotonStatePriced, 0.5086); err != nil {
		t.Fatal(err)
	}
	if used, _ := st.GatewayKeyPhotonUsageForAdmission("key_photon"); used != 0.5086 {
		t.Fatalf("priced total = %v, want 0.5086", used)
	}
	if err := st.UpdateGatewayUsagePhoton("photon_req_1", "key_photon", PhotonStateSettled, 1); err != nil {
		t.Fatal(err)
	}
	if used, _ := st.GatewayKeyPhotonUsageForAdmission("key_photon"); used != 1 {
		t.Fatalf("settled total = %v, want 1 (delta, not sum)", used)
	}
	// Re-polling the same settled value must not add anything.
	if err := st.UpdateGatewayUsagePhoton("photon_req_1", "key_photon", PhotonStateSettled, 1); err != nil {
		t.Fatal(err)
	}
	if used, _ := st.GatewayKeyPhotonUsageForAdmission("key_photon"); used != 1 {
		t.Fatalf("repeat settle total = %v, want 1", used)
	}
	if err := st.UpdateGatewayUsagePhoton("photon_req_2", "key_photon", PhotonStateSettled, 25); err != nil {
		t.Fatal(err)
	}
	if used, _ := st.GatewayKeyPhotonUsageForAdmission("key_photon"); used != 26 {
		t.Fatalf("combined total = %v, want 26", used)
	}

	summary, err := st.GatewayKeyUsageSummary(now, "Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	if summary["key_photon"].PhotonTotal != 26 {
		t.Fatalf("summary photon total = %v, want 26", summary["key_photon"].PhotonTotal)
	}

	page, err := st.ListGatewayUsageLogs(UsageLogsQueryOptions{Page: 1, PageSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range page.Items {
		if item.ID == "photon_req_1" && (item.PhotonCost != 1 || item.PhotonState != PhotonStateSettled) {
			t.Fatalf("photon_req_1 row = %+v", item)
		}
	}
}

// TestMarkSciXSessionIsIdempotent verifies the first-turn marker used to trigger
// the auxiliary title call exactly once per conversation.
func TestMarkSciXSessionIsIdempotent(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	sessionID := "60bf9408-1b07-4b0c-8405-7adc28d930a4"
	isNew, err := st.MarkSciXSession(sessionID)
	if err != nil || !isNew {
		t.Fatalf("first mark = %v, %v", isNew, err)
	}
	again, err := st.MarkSciXSession(sessionID)
	if err != nil || again {
		t.Fatalf("second mark = %v, %v", again, err)
	}
	if title, _ := st.SciXSessionTitle(sessionID); title != "" {
		t.Fatalf("unexpected title %q", title)
	}
	if err := st.SetSciXSessionTitle(sessionID, "仅回复OK的简单请求"); err != nil {
		t.Fatalf("SetSciXSessionTitle: %v", err)
	}
	title, err := st.SciXSessionTitle(sessionID)
	if err != nil || title != "仅回复OK的简单请求" {
		t.Fatalf("title = %q, %v", title, err)
	}
	if empty, _ := st.MarkSciXSession(""); empty {
		t.Fatal("empty session must not be recorded")
	}
}

// TestToolCallLifecycle verifies the pending tool call is completed exactly once
// and carries the parent step span for the tool span.
func TestToolCallLifecycle(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	call := PendingToolCall{
		SessionID: "60bf9408-1b07-4b0c-8405-7adc28d930a4",
		CallID:    "call_42", TraceID: "4863cff998d54dcf837cb9c05d2b0d34",
		ParentSpanID: "34f5d94c5ca6c105", RunID: "4863cff9-98d5-4dcf-837c-b9c05d2b0d34",
		UserID: "4748512", Name: "pwsh", Arguments: `{"cmd":"ls"}`,
	}
	if err := st.RegisterToolCall(call); err != nil {
		t.Fatalf("RegisterToolCall: %v", err)
	}
	if err := st.RegisterToolCall(call); err != nil {
		t.Fatalf("duplicate RegisterToolCall: %v", err)
	}
	got, ok, err := st.CompleteToolCall(call.SessionID, call.CallID, "file-a\nfile-b")
	if err != nil || !ok {
		t.Fatalf("CompleteToolCall = %v, %v", ok, err)
	}
	if got.Name != "pwsh" || got.TraceID != call.TraceID || got.ParentSpanID != call.ParentSpanID {
		t.Fatalf("completed call = %+v", got)
	}
	if got.Result != "file-a\nfile-b" {
		t.Fatalf("result = %q", got.Result)
	}
	if _, again, err := st.CompleteToolCall(call.SessionID, call.CallID, "x"); err != nil || again {
		t.Fatalf("second completion must be ignored, got %v %v", again, err)
	}
	if _, unknown, _ := st.CompleteToolCall(call.SessionID, "call_missing", "x"); unknown {
		t.Fatal("unknown call must not complete")
	}
}

// TestPhotonRunCreditedOnce verifies a tool loop (several requests, one run) adds
// the round total to the key exactly once.
func TestPhotonRunCreditedOnce(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	run := "4863cff9-98d5-4dcf-837c-b9c05d2b0d34"
	for _, id := range []string{"req-a", "req-b"} {
		if err := st.RecordGatewayUsage(GatewayUsageRecord{
			ID: id, CreatedAt: time.Now().UTC(), APIKeyID: "key-loop", Model: "dsflash-high",
			Endpoint: "/v1/chat/completions", Status: 200, RunID: run, PhotonState: PhotonStatePending,
		}); err != nil {
			t.Fatalf("RecordGatewayUsage %s: %v", id, err)
		}
	}
	if err := st.UpdateGatewayUsagePhoton("req-a", "key-loop", PhotonStateSettled, 3); err != nil {
		t.Fatalf("settle req-a: %v", err)
	}
	if err := st.UpdateGatewayUsagePhoton("req-b", "key-loop", PhotonStateSettled, 3); err != nil {
		t.Fatalf("settle req-b: %v", err)
	}
	used, err := st.GatewayKeyPhotonUsageForAdmission("key-loop")
	if err != nil {
		t.Fatalf("usage: %v", err)
	}
	if used != 3 {
		t.Fatalf("key photon total = %v, want 3 (round credited once)", used)
	}
	page, err := st.ListGatewayUsageLogs(UsageLogsQueryOptions{Page: 1, PageSize: 5})
	if err != nil {
		t.Fatalf("ListGatewayUsageLogs: %v", err)
	}
	states := map[string]string{}
	for _, item := range page.Items {
		states[item.ID] = item.PhotonState
	}
	if states["req-a"] != PhotonStateSettled || states["req-b"] != PhotonStateShared {
		t.Fatalf("states = %v", states)
	}
}

func TestPhotonRunPricingAndSettlementAreMonotonic(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	for _, id := range []string{"owner", "continuation"} {
		if err := st.RecordGatewayUsage(GatewayUsageRecord{ID: id, APIKeyID: "key", RunID: "run", PhotonState: PhotonStatePending}); err != nil {
			t.Fatal(err)
		}
	}
	for _, update := range []struct {
		id, state string
		cost      float64
		want      float64
	}{
		{"owner", PhotonStatePriced, 0.6, 0.6},
		{"continuation", PhotonStatePriced, 0.6, 0.6},
		{"continuation", PhotonStatePriced, 0.8, 0.8},
		{"owner", PhotonStatePriced, 0.5, 0.8},
		{"continuation", PhotonStateSettled, 1, 1},
		{"owner", PhotonStatePriced, 0.9, 1},
		{"owner", PhotonStateUnknown, 0, 1},
		{"continuation", PhotonStatePending, 0, 1},
		{"continuation", PhotonStateSettled, 1, 1},
	} {
		if err := st.UpdateGatewayUsagePhoton(update.id, "wrong-key", update.state, update.cost); err != nil {
			t.Fatal(err)
		}
		if used, err := st.GatewayKeyPhotonUsageForAdmission("key"); err != nil || used != update.want {
			t.Fatalf("after %+v usage = %v, %v", update, used, err)
		}
	}
	if used, _ := st.GatewayKeyPhotonUsageForAdmission("wrong-key"); used != 0 {
		t.Fatalf("caller argument moved usage to another key: %v", used)
	}
	for _, rec := range st.RecentGatewayUsage(10) {
		if rec.ID == "owner" && (rec.PhotonState != PhotonStateSettled || rec.PhotonCost != 1) {
			t.Fatalf("settlement observed by continuation did not update owner: %+v", rec)
		}
		if rec.ID == "continuation" && (rec.PhotonState != PhotonStateShared || rec.PhotonCost != 0) {
			t.Fatalf("shared request carried cost: %+v", rec)
		}
	}
}

func TestPhotonRunsAreIsolatedByKeyIncludingZeroSettlement(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	for _, key := range []string{"key-a", "key-b"} {
		if err := st.RecordGatewayUsage(GatewayUsageRecord{ID: key, APIKeyID: key, RunID: "client-selected-run", PhotonState: PhotonStateSettled, PhotonCost: 2}); err != nil {
			t.Fatal(err)
		}
		if used, _ := st.GatewayKeyPhotonUsageForAdmission(key); used != 2 {
			t.Fatalf("%s usage = %v, want independent 2", key, used)
		}
	}
	if err := st.UpdateGatewayUsagePhoton("key-a", "key-b", PhotonStateSettled, 0); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateGatewayUsagePhoton("key-a", "key-a", PhotonStatePriced, 4); err != nil {
		t.Fatal(err)
	}
	if used, _ := st.GatewayKeyPhotonUsageForAdmission("key-a"); used != 0 {
		t.Fatalf("zero settlement must remain final: %v", used)
	}
	if used, _ := st.GatewayKeyPhotonUsageForAdmission("key-b"); used != 2 {
		t.Fatalf("refresh changed another key: %v", used)
	}
}

func TestPhotonAccountingSurvivesHistoryClearDuringPolling(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"cleared-owner", "cleared-continuation"} {
		if err := st.RecordGatewayUsage(GatewayUsageRecord{ID: id, APIKeyID: "key", RunID: "run", PhotonState: PhotonStatePending}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.UpdateGatewayUsagePhoton("cleared-owner", "key", PhotonStatePriced, 0.7); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ClearGatewayUsage(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := st.UpdateGatewayUsagePhoton("cleared-continuation", "wrong", PhotonStateSettled, 1); err != nil {
			t.Fatal(err)
		}
	}
	if used, _ := st.GatewayKeyPhotonUsageForAdmission("key"); used != 1 {
		t.Fatalf("cleared request lost or doubled settlement: %v", used)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if used, _ := st.GatewayKeyPhotonUsageForAdmission("key"); used != 1 {
		t.Fatalf("reopen lost cleared usage: %v", used)
	}
}

func TestPhotonAccountingMigratesLegacyLedgerAndLogsOnce(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	_, err = st.db.Exec(`DROP TABLE gateway_photon_runs;
		CREATE TABLE gateway_photon_runs (run_id TEXT PRIMARY KEY, api_key_id TEXT NOT NULL DEFAULT '', request_id TEXT NOT NULL DEFAULT '', cost REAL NOT NULL DEFAULT 0, updated_at INTEGER NOT NULL DEFAULT 0);
		INSERT INTO gateway_photon_runs VALUES ('legacy-run', 'legacy-key', 'legacy-b', 2, 1);
		INSERT INTO gateway_usage_logs (id, created_at, api_key_id, run_id, photon_state, photon_cost) VALUES
			('legacy-a', 1, 'legacy-key', 'legacy-run', 'priced', 0.5),
			('legacy-b', 2, 'legacy-key', 'legacy-run', 'settled', 2),
			('legacy-c', 3, 'new-key', 'same-run', 'priced', 0.75),
			('legacy-d', 4, 'new-key', 'same-run', 'priced', 0.75),
			('legacy-e', 5, 'new-key', '', 'settled', 1);
		INSERT INTO gateway_key_photon_totals VALUES ('legacy-key', 12.5, 1);
		DELETE FROM meta WHERE key = 'gateway_photon_accounting_v2';`)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := st.initSchema(); err != nil {
			t.Fatal(err)
		}
		for key, want := range map[string]float64{"legacy-key": 12, "new-key": 1.75} {
			if used, _ := st.GatewayKeyPhotonUsageForAdmission(key); used != want {
				t.Fatalf("migration %d %s = %v, want %v", i, key, used, want)
			}
		}
	}
	if err := st.UpdateGatewayUsagePhoton("legacy-d", "wrong", PhotonStateSettled, 1); err != nil {
		t.Fatal(err)
	}
	if used, _ := st.GatewayKeyPhotonUsageForAdmission("new-key"); used != 2 {
		t.Fatalf("migrated pricing could not settle: %v", used)
	}
	if err := st.RecordGatewayUsage(GatewayUsageRecord{ID: "other-key-reuses-run", APIKeyID: "other-key", RunID: "legacy-run", PhotonState: PhotonStateSettled, PhotonCost: 2}); err != nil {
		t.Fatal(err)
	}
	if used, _ := st.GatewayKeyPhotonUsageForAdmission("other-key"); used != 2 {
		t.Fatalf("legacy primary key was not migrated: %v", used)
	}
}

func TestPhotonUsageRejectsInvalidAmountsAndResumesAllUnresolvedRows(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	for _, rec := range []GatewayUsageRecord{
		{ID: "priced", APIKeyID: "key", RunID: "r1", PhotonState: PhotonStatePriced, PhotonCost: 0.25},
		{ID: "pending", APIKeyID: "key", RunID: "r2", PhotonState: PhotonStatePending},
	} {
		if err := st.RecordGatewayUsage(rec); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.UpdateGatewayUsagePhoton("missing-request", "key", PhotonStateSettled, 1); err == nil {
		t.Fatal("a missing billing identity must not report a successful write")
	}
	for _, cost := range []float64{-1, math.NaN(), math.Inf(1)} {
		if err := st.UpdateGatewayUsagePhoton("priced", "key", PhotonStateSettled, cost); err == nil {
			t.Fatalf("accepted invalid cost %v", cost)
		}
	}
	recs, err := st.ListPendingPhotonRecords(0)
	if err != nil || len(recs) != 2 {
		t.Fatalf("unbounded recovery = %+v, %v", recs, err)
	}
	if limited, err := st.ListPendingPhotonRecords(1); err != nil || len(limited) != 1 {
		t.Fatalf("bounded recovery = %+v, %v", limited, err)
	}
	var amount any
	if err := st.db.QueryRow(`SELECT photon_cost FROM gateway_usage_logs WHERE id = 'pending'`).Scan(&amount); err != nil || amount != nil {
		t.Fatalf("pending amount must be NULL: %v, %v", amount, err)
	}
}

func TestPhotonRunConcurrentPollsCreditOnce(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	for _, id := range []string{"a", "b"} {
		if err := st.RecordGatewayUsage(GatewayUsageRecord{ID: id, APIKeyID: "key", RunID: "run", PhotonState: PhotonStatePending}); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := "a"
			if i%2 == 0 {
				id = "b"
			}
			if err := st.UpdateGatewayUsagePhoton(id, "key", PhotonStateSettled, 3); err != nil {
				t.Errorf("poll: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if used, _ := st.GatewayKeyPhotonUsageForAdmission("key"); used != 3 {
		t.Fatalf("concurrent usage = %v", used)
	}
}

func TestScopedSessionOpenRunIsClaimedOnce(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	session := ScopedSciXSessionID("key-a", "account-a", "session")
	if session == ScopedSciXSessionID("key-b", "account-a", "session") || session == ScopedSciXSessionID("key-a", "account-b", "session") {
		t.Fatal("session scope did not isolate key/account")
	}
	claimed, err := st.SetOpenRun(session, OpenRun{RunID: "run", CallID: "call", ToolCallIDs: []string{"call_tool"}})
	if err != nil || !claimed {
		t.Fatalf("SetOpenRun claimed=%v err=%v", claimed, err)
	}
	if second, err := st.SetOpenRun(session, OpenRun{RunID: "second", CallID: "second-call", ToolCallIDs: []string{"second-tool"}}); err != nil || second {
		t.Fatalf("second round claimed=%v err=%v", second, err)
	}
	if run, call := st.PeekOpenRun(session); run != "run" || call != "call" {
		t.Fatalf("peek = %q, %q", run, call)
	}
	if open, err := st.PeekOpenRunMeta(session); err != nil || !open.OwnsToolCall("call_tool") || open.OwnsToolCall("other_tool") || open.StartedAt.IsZero() {
		t.Fatalf("open run metadata = %+v (err=%v)", open, err)
	}
	var claims atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if run, call := st.TakeOpenRun(session); run == "run" && call == "call" {
				claims.Add(1)
			}
		}()
	}
	wg.Wait()
	if claims.Load() != 1 {
		t.Fatalf("open run claimed %d times", claims.Load())
	}
}

func TestToolCallConcurrentCompletionIsScopedAndRunAware(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	created := time.Now().UTC().Add(-time.Second).Truncate(time.Millisecond)
	session := ScopedSciXSessionID("key", "account", "session")
	if err := st.RegisterToolCall(PendingToolCall{SessionID: session, CallID: "call", RunID: "run", CreatedAt: created}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.CompleteToolCall(session, "call", "old history", "different-run"); err != nil || ok {
		t.Fatalf("wrong run consumed call: %v, %v", ok, err)
	}
	if _, ok, err := st.CompleteToolCall(ScopedSciXSessionID("other-key", "account", "session"), "call", "cross-key", "run"); err != nil || ok {
		t.Fatalf("wrong key consumed call: %v, %v", ok, err)
	}
	var claims atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			call, ok, err := st.CompleteToolCall(session, "call", "result", "run")
			if err != nil {
				t.Errorf("complete: %v", err)
			} else if ok {
				claims.Add(1)
				if !call.CreatedAt.Equal(created) || !call.CompletedAt.After(call.CreatedAt) {
					t.Errorf("timestamps = %v -> %v", call.CreatedAt, call.CompletedAt)
				}
			}
		}()
	}
	wg.Wait()
	if claims.Load() != 1 {
		t.Fatalf("tool call completed %d times", claims.Load())
	}
}

// TestGatewayKeyDailyPhotonUsageFollowsRunLedger verifies that daily photon
// consumption comes from the per-run ledger, so a tool loop counts once, a later
// day starts from zero, and a request without a billed round still contributes.
func TestGatewayKeyDailyPhotonUsageFollowsRunLedger(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

	for _, rec := range []GatewayUsageRecord{
		{ID: "today-a", CreatedAt: now, APIKeyID: "key-daily", RunID: "run-today", PhotonState: PhotonStatePending, Status: 200},
		{ID: "today-b", CreatedAt: now, APIKeyID: "key-daily", RunID: "run-today", PhotonState: PhotonStatePending, Status: 200},
		{ID: "yesterday", CreatedAt: now.AddDate(0, 0, -1), APIKeyID: "key-daily", RunID: "run-old", PhotonState: PhotonStatePending, Status: 200},
		{ID: "other-key", CreatedAt: now, APIKeyID: "key-other", RunID: "run-other", PhotonState: PhotonStatePending, Status: 200},
	} {
		if err := st.RecordGatewayUsage(rec); err != nil {
			t.Fatalf("RecordGatewayUsage(%s): %v", rec.ID, err)
		}
	}
	// One billed round spread over two requests is charged twice by the tracker;
	// the ledger must keep a single entry for the run.
	if err := st.UpdateGatewayUsagePhoton("today-a", "key-daily", PhotonStatePriced, 1.5); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateGatewayUsagePhoton("today-b", "key-daily", PhotonStateSettled, 3); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateGatewayUsagePhoton("yesterday", "key-daily", PhotonStateSettled, 7); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateGatewayUsagePhoton("other-key", "key-other", PhotonStateSettled, 11); err != nil {
		t.Fatal(err)
	}
	// A priced request outside a billed round still has to reach the daily ledger.
	if err := st.RecordGatewayUsage(GatewayUsageRecord{
		ID: "no-run", CreatedAt: now, APIKeyID: "key-daily", PhotonState: PhotonStateSettled, PhotonCost: 2, Status: 200,
	}); err != nil {
		t.Fatal(err)
	}

	today, err := st.GatewayKeyDailyPhotonUsageForAdmission("key-daily", now, "Asia/Shanghai")
	if err != nil || today != 5 {
		t.Fatalf("today photons = %v, err = %v, want 5", today, err)
	}
	if other, _ := st.GatewayKeyDailyPhotonUsageForAdmission("key-other", now, "Asia/Shanghai"); other != 11 {
		t.Fatalf("other key photons = %v, want 11", other)
	}
	// A day boundary inside the scheduler timezone must reset the counter.
	nextDay := now.AddDate(0, 0, 1)
	if tomorrow, _ := st.GatewayKeyDailyPhotonUsageForAdmission("key-daily", nextDay, "Asia/Shanghai"); tomorrow != 0 {
		t.Fatalf("next-day photons = %v, want 0", tomorrow)
	}
	// The yesterday run is outside today's window but still in the lifetime total.
	if total, _ := st.GatewayKeyPhotonUsageForAdmission("key-daily"); total != 12 {
		t.Fatalf("lifetime photons = %v, want 12", total)
	}

	summary, err := st.GatewayKeyUsageSummary(now, "Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	if got := summary["key-daily"]; got.TodayPhotons != 5 || got.PhotonTotal != 12 {
		t.Fatalf("summary = %+v, want today 5 total 12", got)
	}
}

// TestGatewayKeyDailyPhotonUsageSurvivesHistoryClear verifies that clearing
// analytics keeps the current-day photons and that a late settlement arrives in
// the day it was first observed rather than the day it settled.
func TestGatewayKeyDailyPhotonUsageSurvivesHistoryClear(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	for _, id := range []string{"owner", "continuation"} {
		if err := st.RecordGatewayUsage(GatewayUsageRecord{
			ID: id, CreatedAt: now, APIKeyID: "key", RunID: "run", PhotonState: PhotonStatePending, Status: 200,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.UpdateGatewayUsagePhoton("owner", "key", PhotonStatePriced, 0.7); err != nil {
		t.Fatal(err)
	}
	if cleared, err := st.ClearGatewayUsageInTimezone(now, "Asia/Shanghai"); err != nil || cleared != 2 {
		t.Fatalf("clear = %d, err = %v", cleared, err)
	}
	// The run keeps its observation day even though the settlement is late.
	later := now.AddDate(0, 0, 1)
	for i := 0; i < 2; i++ {
		if err := st.UpdateGatewayUsagePhoton("continuation", "key", PhotonStateSettled, 1); err != nil {
			t.Fatalf("settle %d: %v", i, err)
		}
	}
	if today, _ := st.GatewayKeyDailyPhotonUsageForAdmission("key", now, "Asia/Shanghai"); today != 1 {
		t.Fatalf("photons after clear = %v, want 1", today)
	}
	if tomorrow, _ := st.GatewayKeyDailyPhotonUsageForAdmission("key", later, "Asia/Shanghai"); tomorrow != 0 {
		t.Fatalf("next-day photons = %v, want 0", tomorrow)
	}
	if total, _ := st.GatewayKeyPhotonUsageForAdmission("key"); total != 1 {
		t.Fatalf("lifetime photons = %v, want 1", total)
	}
	// Post-clear usage must accrue on top of the preserved ledger.
	if err := st.RecordGatewayUsage(GatewayUsageRecord{
		ID: "after-clear", CreatedAt: now, APIKeyID: "key", RunID: "run-2", PhotonState: PhotonStateSettled, PhotonCost: 2, Status: 200,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ClearGatewayUsageInTimezone(now, "Asia/Shanghai"); err != nil {
		t.Fatal(err)
	}
	if today, _ := st.GatewayKeyDailyPhotonUsageForAdmission("key", now, "Asia/Shanghai"); today != 3 {
		t.Fatalf("repeated clear photons = %v, want 3", today)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if today, _ := st.GatewayKeyDailyPhotonUsageForAdmission("key", now, "Asia/Shanghai"); today != 3 {
		t.Fatalf("reopened photons = %v, want 3", today)
	}
}

// TestPhotonLedgerMigratesMissingTimestamps verifies that a database created
// before the ledger carried observation times is upgraded idempotently and that
// retained analytics backfill the real day. The construction mirrors a live
// database: the durable lifetime total was already written by the billing path.
func TestPhotonLedgerMigratesMissingTimestamps(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	if _, err := st.db.Exec(`DROP TABLE gateway_photon_runs;
		CREATE TABLE gateway_photon_runs (run_id TEXT PRIMARY KEY, api_key_id TEXT NOT NULL DEFAULT '',
			request_id TEXT NOT NULL DEFAULT '', cost REAL NOT NULL DEFAULT 0, updated_at INTEGER NOT NULL DEFAULT 0);
		INSERT INTO gateway_photon_runs VALUES ('legacy-run', 'key', 'legacy-req', 4, ?);
		DROP TABLE gateway_photon_requests;
		CREATE TABLE gateway_photon_requests (request_id TEXT PRIMARY KEY, api_key_id TEXT NOT NULL, run_id TEXT NOT NULL);
		INSERT INTO gateway_usage_logs (id, created_at, api_key_id, run_id, photon_state, photon_cost) VALUES
			('legacy-req', ?, 'key', 'legacy-run', 'settled', 4);
		INSERT INTO gateway_key_photon_totals (api_key_id, photon_total, updated_at) VALUES ('key', 4, ?);
		DELETE FROM meta WHERE key = 'gateway_photon_accounting_v2';`, now.UnixMilli(), now.Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := st.initSchema(); err != nil {
			t.Fatalf("initSchema %d: %v", i, err)
		}
		if today, err := st.GatewayKeyDailyPhotonUsageForAdmission("key", now, "Asia/Shanghai"); err != nil || today != 4 {
			t.Fatalf("migrated daily %d = %v, err = %v, want 4", i, today, err)
		}
		if total, _ := st.GatewayKeyPhotonUsageForAdmission("key"); total != 4 {
			t.Fatalf("migrated lifetime %d = %v, want 4", i, total)
		}
	}
	// A legacy run with no surviving request falls back to its last update, which
	// is the only time known for it, and never repeats the charge.
	if _, err := st.db.Exec(`INSERT INTO gateway_photon_runs (api_key_id, run_id, request_id, cost, photon_state, updated_at)
		VALUES ('key', 'orphan-run', '', 6, 'settled', ?)`, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := st.backfillPhotonLedgerTimestamps(); err != nil {
		t.Fatal(err)
	}
	if today, _ := st.GatewayKeyDailyPhotonUsageForAdmission("key", now, "Asia/Shanghai"); today != 10 {
		t.Fatalf("orphan run backfill = %v, want 10", today)
	}
	// A non-zero observation time is never rewritten by a later boot.
	if _, err := st.db.Exec(`UPDATE gateway_photon_runs SET created_at = ? WHERE run_id = 'legacy-run'`, now.AddDate(0, 0, -1).Unix()); err != nil {
		t.Fatal(err)
	}
	if err := st.backfillPhotonLedgerTimestamps(); err != nil {
		t.Fatal(err)
	}
	var stamped int64
	if err := st.db.QueryRow(`SELECT created_at FROM gateway_photon_runs WHERE api_key_id = 'key' AND run_id = 'legacy-run'`).Scan(&stamped); err != nil || stamped != now.AddDate(0, 0, -1).Unix() {
		t.Fatalf("existing timestamp = %d, err = %v", stamped, err)
	}
}
