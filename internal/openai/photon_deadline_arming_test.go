package openai

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/chromehttp"
	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/store"
)

// newSettlementArmingFixture builds a gateway whose rounds/finish is accepted while
// the billing ledger still reports no round, so a settlement poll armed after the
// close stays pending and can be observed.
func newSettlementArmingFixture(t *testing.T) (*Gateway, *store.Store, string, *atomic.Int32) {
	t.Helper()
	t.Setenv("BOHRIUM_DATA_DIR", t.TempDir())
	t.Setenv("BOHRIUM_GATEWAY_SESSION_TITLE", "false")
	t.Setenv("BOHRIUM_GATEWAY_SESSION_MIRROR", "false")
	t.Setenv("BOHRIUM_GATEWAY_OTLP_TRACES", "false")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	st, err := store.Open(cfg.Get().DataDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	account, _, err := st.UpsertAccountFromAuth(store.AuthState{
		Token: "arming-token", UserID: 910551, ExpiresAt: time.Now().Add(time.Hour),
	}, "arming")
	if err != nil {
		t.Fatalf("UpsertAccountFromAuth: %v", err)
	}
	var finishes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bohrapi/v1/sigma-search/api/v1/scix/llm/rounds/finish":
			finishes.Add(1)
			_, _ = io.WriteString(w, `{"accepted":true}`)
		case "/bohrapi/v1/sigma-search/api/v1/scix/llm/billing/sessions":
			_, _ = io.WriteString(w, `{"rounds":[]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	httpCli, err := chromehttp.New(chromehttp.Options{})
	if err != nil {
		t.Fatalf("chromehttp.New: %v", err)
	}
	mgr := bohrium.NewManager(httpCli, cfg, st)
	mgr.SetEndpoints(bohrium.Endpoints{WWWBase: srv.URL, AgentBase: srv.URL, SigmaLLMBase: srv.URL})
	gw := NewGateway(cfg, mgr)
	t.Cleanup(gw.Close)
	return gw, st, account.ID, &finishes
}

// TestTrackLeavesDeadlineUnarmed pins the arming rule: a completed request does not
// start its five-minute settlement window, because a tool round stays open until its
// continuation arrives and must not expire while upstream still owns the round.
func TestTrackLeavesDeadlineUnarmed(t *testing.T) {
	gw, st, accountID, _ := newSettlementArmingFixture(t)
	if err := st.RecordGatewayUsage(store.GatewayUsageRecord{
		ID: "req-unarmed", CreatedAt: time.Now().UTC(), APIKeyID: "key-unarmed",
		AccountID: accountID, Model: "dsflash-high", Endpoint: "/v1/chat/completions",
		Status: 200, RunID: "run-unarmed", PhotonState: store.PhotonStatePending,
	}); err != nil {
		t.Fatalf("RecordGatewayUsage: %v", err)
	}
	// An empty session keeps finishRound out of the picture, so the row registered by
	// Track itself is the one under test.
	gw.photon.Track(RequestLogEntry{
		ID: "req-unarmed", APIKeyID: "key-unarmed", AccountID: accountID,
		RunID: "run-unarmed", Status: 200,
	})
	gw.photon.mu.Lock()
	item := gw.photon.pending["req-unarmed"]
	armed := item != nil && !item.Deadline.IsZero()
	gw.photon.mu.Unlock()
	if item == nil {
		t.Fatal("Track did not register the completed request")
	}
	if armed {
		t.Fatalf("Track must register the row without a settlement deadline, got %s", item.Deadline)
	}
}

// TestFinishRoundArmsSettlementWindowAfterClose verifies the window opens only after
// rounds/finish is accepted: the awaiting row is replaced by a poll row whose deadline
// is a full photonDeadline after the acknowledgement, not the remainder of a window
// that started when the request completed.
func TestFinishRoundArmsSettlementWindowAfterClose(t *testing.T) {
	gw, st, accountID, finishes := newSettlementArmingFixture(t)
	if err := st.RecordGatewayUsage(store.GatewayUsageRecord{
		ID: "req-armed", CreatedAt: time.Now().UTC(), APIKeyID: "key-armed",
		AccountID: accountID, Model: "dsflash-high", Endpoint: "/v1/chat/completions",
		Status: 200, RunID: "run-armed", PhotonState: store.PhotonStatePending,
	}); err != nil {
		t.Fatalf("RecordGatewayUsage: %v", err)
	}
	start := time.Now().UTC()
	gw.photon.Track(RequestLogEntry{
		ID: "req-armed", APIKeyID: "key-armed", AccountID: accountID,
		RunID: "run-armed", SessionID: "session-armed", CallID: "call-armed", Status: 200,
	})

	giveUp := time.Now().Add(asyncSettleBudget)
	for finishes.Load() == 0 {
		if time.Now().After(giveUp) {
			t.Fatal("rounds/finish was never called")
		}
		time.Sleep(20 * time.Millisecond)
	}

	var armed *photonPending
	for {
		gw.photon.mu.Lock()
		armed = gw.photon.pending["req-armed"]
		if armed != nil && !armed.Deadline.IsZero() {
			gw.photon.mu.Unlock()
			break
		}
		gw.photon.mu.Unlock()
		if time.Now().After(giveUp) {
			t.Fatalf("finish was acknowledged but no armed settlement poll appeared: %+v", armed)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if armed.Deadline.Before(start.Add(photonDeadline)) {
		t.Fatalf("settlement deadline is only %s after the close, want a full window", armed.Deadline.Sub(start))
	}
	if armed.RunID != "run-armed" || armed.AccountID != accountID || armed.APIKeyID != "key-armed" {
		t.Fatalf("armed poll row lost its run identity: %+v", armed)
	}
}

// TestUnarmedRowsNeverExpire covers both read paths that can expire a row: the retry
// scheduler and the polling pass. Neither may treat a zero deadline as already
// elapsed, and the deadline lookup must not spend an upstream call on an unarmed row.
func TestUnarmedRowsNeverExpire(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("BOHRIUM_DATA_DIR", tmp)
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	st, err := store.Open(tmp)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	account, _, err := st.UpsertAccountFromAuth(store.AuthState{
		Token: "unarmed-token", UserID: 910552, ExpiresAt: time.Now().Add(time.Hour),
	}, "unarmed")
	if err != nil {
		t.Fatalf("UpsertAccountFromAuth: %v", err)
	}
	var lookups atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bohrapi/v1/sigma-search/api/v1/scix/llm/billing/sessions" {
			lookups.Add(1)
			_, _ = io.WriteString(w, `{"rounds":[]}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	httpCli, err := chromehttp.New(chromehttp.Options{})
	if err != nil {
		t.Fatalf("chromehttp.New: %v", err)
	}
	mgr := bohrium.NewManager(httpCli, cfg, st)
	mgr.SetEndpoints(bohrium.Endpoints{WWWBase: srv.URL, AgentBase: srv.URL, SigmaLLMBase: srv.URL})

	if err := st.RecordGatewayUsage(store.GatewayUsageRecord{
		ID: "req-never", CreatedAt: time.Now().UTC(), APIKeyID: "key-never",
		AccountID: account.ID, Model: "dsflash-high", Endpoint: "/v1/chat/completions",
		Status: 200, RunID: "run-never", PhotonState: store.PhotonStatePending,
	}); err != nil {
		t.Fatalf("RecordGatewayUsage: %v", err)
	}
	tracker := newPhotonTracker(mgr, cfg)
	t.Cleanup(tracker.Stop)

	item := &photonPending{
		RequestID: "req-never", APIKeyID: "key-never", AccountID: account.ID, RunID: "run-never",
		Deadline: time.Time{},
	}
	settled := tracker.finalRoundLookup([]*photonPending{item}, time.Now().UTC())
	if len(settled) != 0 {
		t.Fatalf("unarmed row produced a settled result: %+v", settled)
	}
	if got := lookups.Load(); got != 0 {
		t.Fatalf("an unarmed row reached the deadline lookup (%d calls)", got)
	}

	before := time.Now().UTC()
	tracker.scheduleRetry([]*photonPending{item}, before)
	if item.Done {
		t.Fatal("an unarmed row must not be dropped as expired")
	}
	if item.NextAt.Before(before) {
		t.Fatalf("an unarmed row must be rescheduled with backoff, NextAt=%s", item.NextAt)
	}
	if got := lookups.Load(); got != 0 {
		t.Fatalf("scheduleRetry looked up an unarmed row (%d calls)", got)
	}

	// The polling pass reaches billing/sessions, which reports no round at all; the
	// row must survive that as pending rather than being expired.
	tracker.mu.Lock()
	tracker.pending["req-never"] = item
	tracker.mu.Unlock()
	item.NextAt = time.Time{}
	tracker.pollDue()
	if item.Done {
		t.Fatal("pollDue must not expire an unarmed row")
	}
	tracker.mu.Lock()
	_, still := tracker.pending["req-never"]
	tracker.mu.Unlock()
	if !still {
		t.Fatal("pollDue removed an unarmed row")
	}
	logs, err := st.ListGatewayUsageLogs(store.UsageLogsQueryOptions{Page: 1, PageSize: 5})
	if err != nil {
		t.Fatalf("ListGatewayUsageLogs: %v", err)
	}
	for _, row := range logs.Items {
		if row.ID == "req-never" && row.PhotonState != store.PhotonStatePending {
			t.Fatalf("unarmed row was written as %q, want pending", row.PhotonState)
		}
	}
}
