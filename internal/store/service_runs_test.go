package store

import (
	"testing"
	"time"
)

func TestServiceRunsLifecycleAndUniqueness(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	base := time.Now().UTC().Truncate(time.Millisecond)
	first := ServiceRun{
		RunID:        "svc-run-1",
		BucketKey:    "pool:key-1",
		APIKeyID:     "key-1",
		AccountID:    "acc-1",
		SessionID:    "sess-1",
		OpenedAt:     base,
		LastUsedAt:   base,
		FlushAt:      base.Add(30 * time.Minute),
		MaxExpiresAt: base.Add(2 * time.Hour),
	}
	created, err := st.CreateOpenServiceRun(first)
	if err != nil || !created {
		t.Fatalf("CreateOpenServiceRun first: created=%v err=%v", created, err)
	}
	// Only one open row per bucket_key is allowed.
	dup := first
	dup.RunID = "svc-run-dup"
	created, err = st.CreateOpenServiceRun(dup)
	if err != nil || created {
		t.Fatalf("duplicate open bucket must be ignored: created=%v err=%v", created, err)
	}

	got, ok, err := st.GetOpenServiceRun("pool:key-1")
	if err != nil || !ok || got.RunID != "svc-run-1" {
		t.Fatalf("GetOpenServiceRun = %+v, ok=%v, err=%v", got, ok, err)
	}

	// TouchServiceRun slides flush_at but caps strictly at max_expires_at.
	touched, err := st.TouchServiceRun("svc-run-1", base.Add(110*time.Minute), base.Add(140*time.Minute))
	if err != nil || !touched {
		t.Fatalf("TouchServiceRun: touched=%v err=%v", touched, err)
	}
	got, _, _ = st.GetServiceRun("svc-run-1")
	if !got.FlushAt.Equal(first.MaxExpiresAt) {
		t.Fatalf("FlushAt = %v, want capped MaxExpiresAt %v", got.FlushAt, first.MaxExpiresAt)
	}

	// Outcome recording retains first owner_request_id and counts statuses accurately.
	if err := st.RecordServiceRunOutcome("svc-run-1", "req-owner", "call-1", "completed", base.Add(1*time.Minute), base.Add(31*time.Minute)); err != nil {
		t.Fatalf("RecordServiceRunOutcome completed: %v", err)
	}
	if err := st.RecordServiceRunOutcome("svc-run-1", "req-second", "call-2", "failed", base.Add(2*time.Minute), base.Add(32*time.Minute)); err != nil {
		t.Fatalf("RecordServiceRunOutcome failed: %v", err)
	}
	if err := st.RecordServiceRunOutcome("svc-run-1", "req-third", "call-3", "cancelled", base.Add(3*time.Minute), base.Add(33*time.Minute)); err != nil {
		t.Fatalf("RecordServiceRunOutcome cancelled: %v", err)
	}
	got, _, _ = st.GetServiceRun("svc-run-1")
	if got.OwnerRequestID != "req-owner" || got.SuccessCount != 1 || got.FailureCount != 1 || got.CancelledCount != 1 || got.LastCallID != "call-3" {
		t.Fatalf("unexpected outcomes: %+v", got)
	}

	// Marking closing frees bucket_key immediately so a replacement bucket can open.
	marked, err := st.MarkServiceRunClosing("svc-run-1", base.Add(4*time.Minute))
	if err != nil || !marked {
		t.Fatalf("MarkServiceRunClosing: marked=%v err=%v", marked, err)
	}
	second := ServiceRun{
		RunID:        "svc-run-2",
		BucketKey:    "pool:key-1",
		APIKeyID:     "key-1",
		AccountID:    "acc-2",
		SessionID:    "sess-2",
		OpenedAt:     base.Add(5 * time.Minute),
		LastUsedAt:   base.Add(5 * time.Minute),
		FlushAt:      base.Add(35 * time.Minute),
		MaxExpiresAt: base.Add(125 * time.Minute),
	}
	created, err = st.CreateOpenServiceRun(second)
	if err != nil || !created {
		t.Fatalf("replacement bucket after closing failed: created=%v err=%v", created, err)
	}

	ids, err := st.ListServiceRunIDs()
	if err != nil || !ids["svc-run-1"] || !ids["svc-run-2"] || len(ids) != 2 {
		t.Fatalf("ListServiceRunIDs = %v, err=%v", ids, err)
	}

	// NextServiceRunFlushAt reports immediate epoch while a closing row exists.
	nextAt, hasNext, err := st.NextServiceRunFlushAt()
	if err != nil || !hasNext || !nextAt.Equal(time.UnixMilli(0).UTC()) {
		t.Fatalf("NextServiceRunFlushAt with closing row = %v, ok=%v, err=%v", nextAt, hasNext, err)
	}

	// ClaimDueServiceRuns returns closing svc-run-1 before svc-run-2 is due.
	due, err := st.ClaimDueServiceRuns(base.Add(10*time.Minute), 10)
	if err != nil || len(due) != 1 || due[0].RunID != "svc-run-1" {
		t.Fatalf("ClaimDueServiceRuns early = %+v, err=%v", due, err)
	}
	if err := st.DeleteServiceRun("svc-run-1"); err != nil {
		t.Fatalf("DeleteServiceRun: %v", err)
	}

	// Now NextServiceRunFlushAt points to svc-run-2's FlushAt.
	nextAt, hasNext, err = st.NextServiceRunFlushAt()
	if err != nil || !hasNext || !nextAt.Equal(second.FlushAt) {
		t.Fatalf("NextServiceRunFlushAt open = %v, ok=%v, want %v (err=%v)", nextAt, hasNext, second.FlushAt, err)
	}

	// Once past FlushAt, ClaimDueServiceRuns transitions svc-run-2 to closing.
	due, err = st.ClaimDueServiceRuns(second.FlushAt, 10)
	if err != nil || len(due) != 1 || due[0].RunID != "svc-run-2" || due[0].State != ServiceRunStateClosing {
		t.Fatalf("ClaimDueServiceRuns at flush = %+v, err=%v", due, err)
	}
	if err := st.DeleteServiceRun("svc-run-2"); err != nil {
		t.Fatalf("DeleteServiceRun second: %v", err)
	}
	if _, hasNext, err := st.NextServiceRunFlushAt(); err != nil || hasNext {
		t.Fatalf("NextServiceRunFlushAt empty: hasNext=%v err=%v", hasNext, err)
	}
}

func TestListActiveOpenRunsForKeyAndFirstRequestID(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	now := time.Now().UTC().Truncate(time.Millisecond)
	oldKey := ScopedSciXSessionID("key-a", "acc-1", "sess-old")
	newKey := ScopedSciXSessionID("key-a", "acc-2", "sess-new")
	staleKey := ScopedSciXSessionID("key-a", "acc-1", "sess-stale")
	otherKey := ScopedSciXSessionID("key-b", "acc-1", "sess-other")

	if _, err := st.SetOpenRun(staleKey, OpenRun{
		APIKeyID: "key-a", AccountID: "acc-1", SessionID: "sess-stale",
		RunID: "run-stale", CallID: "c-stale", ToolCallIDs: []string{"tc-0"},
		StartedAt: now.Add(-3 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetOpenRun(oldKey, OpenRun{
		APIKeyID: "key-a", AccountID: "acc-1", SessionID: "sess-old",
		RunID: "run-old", CallID: "c-old", ToolCallIDs: []string{"tc-1"},
		StartedAt: now.Add(-20 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	if _, err := st.SetOpenRun(newKey, OpenRun{
		APIKeyID: "key-a", AccountID: "acc-2", SessionID: "sess-new",
		RunID: "run-new", CallID: "c-new", ToolCallIDs: []string{"tc-2"},
		StartedAt: now.Add(-5 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetOpenRun(otherKey, OpenRun{
		APIKeyID: "key-b", AccountID: "acc-1", SessionID: "sess-other",
		RunID: "run-other", CallID: "c-other", ToolCallIDs: []string{"tc-3"},
		StartedAt: now.Add(-1 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	runs, err := st.ListActiveOpenRunsForKey("key-a", now.Add(-2*time.Hour), 10)
	if err != nil {
		t.Fatalf("ListActiveOpenRunsForKey: %v", err)
	}
	if len(runs) != 2 || runs[0].RunID != "run-new" || runs[1].RunID != "run-old" {
		t.Fatalf("active open runs = %+v, want [run-new, run-old]", runs)
	}

	// FirstRequestIDForRun returns earliest request and prefers elected photon owner.
	if err := st.RecordGatewayUsage(GatewayUsageRecord{
		ID: "req-1", CreatedAt: now, APIKeyID: "key-a", AccountID: "acc-1",
		RunID: "run-shared", Status: 200, PhotonState: PhotonStatePending,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordGatewayUsage(GatewayUsageRecord{
		ID: "req-2", CreatedAt: now.Add(time.Second), APIKeyID: "key-a", AccountID: "acc-1",
		RunID: "run-shared", Status: 200, PhotonState: PhotonStatePending,
	}); err != nil {
		t.Fatal(err)
	}
	first, err := st.FirstRequestIDForRun("key-a", "run-shared")
	if err != nil || first != "req-1" {
		t.Fatalf("FirstRequestIDForRun = %q, err=%v, want req-1", first, err)
	}
	if err := st.UpdateGatewayUsagePhoton("req-2", "key-a", PhotonStatePriced, 1.5); err != nil {
		t.Fatal(err)
	}
	owner, err := st.FirstRequestIDForRun("key-a", "run-shared")
	if err != nil || owner != "req-2" {
		t.Fatalf("FirstRequestIDForRun after owner election = %q, err=%v, want req-2", owner, err)
	}
	cost, state, ok, err := st.GetPhotonRunObservation("key-a", "run-shared")
	if err != nil || !ok || cost != 1.5 || state != PhotonStatePriced {
		t.Fatalf("GetPhotonRunObservation = (%v, %q, %v, %v)", cost, state, ok, err)
	}
}
