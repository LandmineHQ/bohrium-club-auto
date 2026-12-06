package store

import (
	"strings"
	"testing"
	"time"
)

// openErrorEventStore opens a throwaway store for evidence-budget tests.
func openErrorEventStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// event builds one evidence row; size controls the stored request body so a
// test can cross a byte budget deterministically.
func event(id string, at time.Time, bodyBytes int) GatewayErrorEvent {
	return GatewayErrorEvent{
		RequestID:   id,
		CreatedAt:   at,
		Origin:      "upstream",
		Stage:       "upstream_response",
		Code:        "upstream_invalid_request",
		RequestJSON: `{"body_excerpt":"` + strings.Repeat("a", bodyBytes) + `"}`,
	}
}

// countErrorEvents reports how many evidence rows exist.
func countErrorEvents(t *testing.T, st *Store) int {
	t.Helper()
	var n int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM gateway_error_events`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

// TestRecordErrorEventKeepsEverythingUnderBudget proves retention alone governs
// eviction while the table fits its byte budget.
func TestRecordErrorEventKeepsEverythingUnderBudget(t *testing.T) {
	st := openErrorEventStore(t)
	now := time.Now().UTC()
	for i, id := range []string{"req_a", "req_b", "req_c"} {
		ev := event(id, now.Add(time.Duration(i)*time.Minute), 1024)
		if err := st.RecordErrorEvent(ev, 14, 20*1024*1024); err != nil {
			t.Fatalf("RecordErrorEvent(%s): %v", id, err)
		}
	}
	if n := countErrorEvents(t, st); n != 3 {
		t.Fatalf("kept %d rows, want all 3 under budget", n)
	}
}

// TestRecordErrorEventEvictsOldestUnderByteBudget proves the byte budget removes
// the oldest evidence first and leaves the new failure's bodies intact.
func TestRecordErrorEventEvictsOldestUnderByteBudget(t *testing.T) {
	st := openErrorEventStore(t)
	now := time.Now().UTC()
	// Each row is a little over 4 KiB; three of them cannot fit a 9 KiB budget.
	for i, id := range []string{"req_old", "req_mid"} {
		if err := st.RecordErrorEvent(event(id, now.Add(time.Duration(i)*time.Minute), 4096), 14, 9*1024); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
	latest := event("req_new", now.Add(3*time.Minute), 4096)
	if err := st.RecordErrorEvent(latest, 14, 9*1024); err != nil {
		t.Fatalf("record newest: %v", err)
	}
	if n := countErrorEvents(t, st); n > 3 || n < 1 {
		t.Fatalf("unexpected surviving row count %d", n)
	}
	if _, ok := st.GetErrorEvent("req_old"); ok {
		t.Fatal("the oldest evidence must be evicted first")
	}
	got, ok := st.GetErrorEvent("req_new")
	if !ok {
		t.Fatal("the failure being recorded must survive")
	}
	if !strings.Contains(got.RequestJSON, strings.Repeat("a", 4096)) {
		t.Fatal("the surviving evidence lost its body")
	}
}

// TestRecordErrorEventExpiresBeforeEvicting proves retention expiry runs before
// the byte budget: an ancient row is dropped for age, not merely for size.
func TestRecordErrorEventExpiresBeforeEvicting(t *testing.T) {
	st := openErrorEventStore(t)
	now := time.Now().UTC()
	if err := st.RecordErrorEvent(event("req_stale", now.AddDate(0, 0, -30), 1024), 14, 20*1024*1024); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordErrorEvent(event("req_live", now, 1024), 14, 20*1024*1024); err != nil {
		t.Fatal(err)
	}
	if _, ok := st.GetErrorEvent("req_stale"); ok {
		t.Fatal("evidence older than the retention window must be purged")
	}
	if _, ok := st.GetErrorEvent("req_live"); !ok {
		t.Fatal("fresh evidence must survive expiry")
	}
}

// TestRecordErrorEventProtectsOversizedCurrentEvent proves a single failure
// larger than the whole budget is still readable: the caller asked for the
// evidence of that failure, so it cannot be the row that gets evicted.
func TestRecordErrorEventProtectsOversizedCurrentEvent(t *testing.T) {
	st := openErrorEventStore(t)
	now := time.Now().UTC()
	if err := st.RecordErrorEvent(event("req_old", now.Add(-time.Minute), 2048), 14, 4096); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordErrorEvent(event("req_huge", now, 64*1024), 14, 4096); err != nil {
		t.Fatal(err)
	}
	if _, ok := st.GetErrorEvent("req_huge"); !ok {
		t.Fatal("an oversized current failure must be protected from eviction")
	}
	if _, ok := st.GetErrorEvent("req_old"); ok {
		t.Fatal("older evidence must be evicted to make room")
	}
}

// TestRecordErrorEventUpsertCountsOnce proves re-recording the same request does
// not double count its bytes or duplicate its row.
func TestRecordErrorEventUpsertCountsOnce(t *testing.T) {
	st := openErrorEventStore(t)
	now := time.Now().UTC()
	if err := st.RecordErrorEvent(event("req_same", now, 4096), 14, 20*1024*1024); err != nil {
		t.Fatal(err)
	}
	updated := event("req_same", now, 2048)
	updated.Code = "upstream_error"
	if err := st.RecordErrorEvent(updated, 14, 20*1024*1024); err != nil {
		t.Fatal(err)
	}
	if n := countErrorEvents(t, st); n != 1 {
		t.Fatalf("rows after upsert = %d, want 1", n)
	}
	got, ok := st.GetErrorEvent("req_same")
	if !ok || got.Code != "upstream_error" {
		t.Fatalf("upsert did not update the row: %+v", got)
	}
	if strings.Contains(got.RequestJSON, strings.Repeat("a", 4096)) {
		t.Fatal("upsert kept the stale body")
	}
}

// TestPurgeExpiredErrorEventsHonoursByteBudget covers the maintenance path: the
// same expiry-then-evict order must apply when no new event is being written,
// and multi-byte text must be measured in bytes rather than characters.
func TestPurgeExpiredErrorEventsHonoursByteBudget(t *testing.T) {
	st := openErrorEventStore(t)
	now := time.Now().UTC()
	// Chinese and emoji content is three and four bytes per character; a
	// character-based budget would undercount it and keep too much.
	ev := event("req_mb", now.Add(-time.Minute), 0)
	ev.RequestJSON = `{"body_excerpt":"` + strings.Repeat("测", 4096) + `"}`
	if err := st.RecordErrorEvent(ev, 14, 20*1024*1024); err != nil {
		t.Fatal(err)
	}
	ev2 := event("req_mb2", now, 0)
	ev2.RequestJSON = `{"body_excerpt":"` + strings.Repeat("测", 4096) + `"}`
	if err := st.RecordErrorEvent(ev2, 14, 20*1024*1024); err != nil {
		t.Fatal(err)
	}
	if n := countErrorEvents(t, st); n != 2 {
		t.Fatalf("rows = %d, want 2", n)
	}
	// Each row is >12 KiB of UTF-8, so a 16 KiB budget keeps only the newest.
	purged, err := st.PurgeExpiredErrorEvents(now, 14, 16*1024)
	if err != nil {
		t.Fatalf("PurgeExpiredErrorEvents: %v", err)
	}
	if purged == 0 {
		t.Fatal("expected the byte budget to purge the older multi-byte row")
	}
	if _, ok := st.GetErrorEvent("req_mb"); ok {
		t.Fatal("the older multi-byte row must be evicted")
	}
	if _, ok := st.GetErrorEvent("req_mb2"); !ok {
		t.Fatal("the newest row must survive")
	}
}

// TestRecordErrorEventIgnoresBlankRequestID keeps the addressability contract.
func TestRecordErrorEventIgnoresBlankRequestID(t *testing.T) {
	st := openErrorEventStore(t)
	if err := st.RecordErrorEvent(GatewayErrorEvent{RequestID: "   "}, 14, 20*1024*1024); err != nil {
		t.Fatalf("blank request id must be a no-op, got %v", err)
	}
	if n := countErrorEvents(t, st); n != 0 {
		t.Fatalf("blank request id stored %d rows", n)
	}
}
