package openai

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/store"
)

// newBalanceRefreshTracker builds a tracker whose clock, sampling draw and live
// balance call are all injected, so window behaviour is verified deterministically
// and without any upstream request.
func newBalanceRefreshTracker(t *testing.T) (*photonTracker, *store.Store, *int32) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var calls int32
	p := &photonTracker{
		store:              st,
		pending:            make(map[string]*photonPending),
		finishedRuns:       make(map[string]time.Time),
		closingRuns:        make(map[string]time.Time),
		attachedInFlight:   make(map[string]int),
		attachedDone:       make(map[string]chan struct{}),
		closingServiceRuns: make(map[string]bool),
		serviceRetryAfter:  make(map[string]time.Time),
		roundTails:         make(map[string]chan struct{}),
		runSteps:           make(map[string]int),
		stop:               make(chan struct{}),
		wake:               make(chan struct{}, 1),
		ctx:                context.Background(),
		balanceRefreshMin:  3 * time.Minute,
		balanceRefreshMax:  10 * time.Minute,
		balanceSample:      0.25,
		refreshLiveBalance: func(ctx context.Context, accountID string) (*bohrium.PointsAndCapacity, error) {
			atomic.AddInt32(&calls, 1)
			return &bohrium.PointsAndCapacity{}, nil
		},
	}
	return p, st, &calls
}

func seedTrackerAccount(t *testing.T, st *store.Store) store.Account {
	t.Helper()
	acc, _, err := st.UpsertAccountFromAuth(store.AuthState{Token: "token", UserID: 3001}, "")
	if err != nil {
		t.Fatalf("seed account: %v", err)
	}
	if err := st.UpdateAccountBalance(acc.ID, 100, 0, 0); err != nil {
		t.Fatalf("seed balance: %v", err)
	}
	return *acc
}

// TestBalanceRefreshDelayStaysInsideWindow pins the 3-10 minute bounds without
// waiting for real time.
func TestBalanceRefreshDelayStaysInsideWindow(t *testing.T) {
	p, _, _ := newBalanceRefreshTracker(t)
	p.randFloat = func() float64 { return 0 }
	if got := p.balanceRefreshDelay(); got != 3*time.Minute {
		t.Fatalf("lower bound delay = %v, want 3m", got)
	}
	p.randFloat = func() float64 { return 0.999999 }
	got := p.balanceRefreshDelay()
	if got < 3*time.Minute || got >= 10*time.Minute {
		t.Fatalf("upper bound delay = %v, want [3m,10m)", got)
	}
}

// TestBalanceRefreshWindowMergesSettlements proves a later settlement does not
// push the due time back.
func TestBalanceRefreshWindowMergesSettlements(t *testing.T) {
	p, st, _ := newBalanceRefreshTracker(t)
	acc := seedTrackerAccount(t, st)
	now := time.Now().UTC()
	p.now = func() time.Time { return now }
	p.randFloat = func() float64 { return 0 }

	p.armBalanceRefreshWindow(acc.ID)
	first, ok, err := st.NextBalanceRefreshDueAt()
	if err != nil || !ok {
		t.Fatalf("first due: ok=%v err=%v", ok, err)
	}
	p.armBalanceRefreshWindow(acc.ID)
	second, ok, err := st.NextBalanceRefreshDueAt()
	if err != nil || !ok {
		t.Fatalf("second due: ok=%v err=%v", ok, err)
	}
	if !second.Equal(first) {
		t.Fatalf("a settlement inside the window moved its due time: %v -> %v", first, second)
	}
}

// TestBalanceRefreshDoesNotQueryBeforeDue pins that an open window is inert.
func TestBalanceRefreshDoesNotQueryBeforeDue(t *testing.T) {
	p, st, calls := newBalanceRefreshTracker(t)
	acc := seedTrackerAccount(t, st)
	now := time.Now().UTC()
	p.now = func() time.Time { return now }
	p.randFloat = func() float64 { return 0 }
	p.armBalanceRefreshWindow(acc.ID)

	p.flushDueBalanceRefreshWindows(now.Add(time.Minute))
	if got := atomic.LoadInt32(calls); got != 0 {
		t.Fatalf("a pending window produced %d queries", got)
	}
	if _, ok, err := st.NextBalanceRefreshDueAt(); err != nil || !ok {
		t.Fatalf("early flush consumed the window: ok=%v err=%v", ok, err)
	}
}

// TestBalanceRefreshMissedSampleIsDiscarded covers the 25% branch and the
// once-only consumption of a due window.
func TestBalanceRefreshMissedSampleIsDiscarded(t *testing.T) {
	p, st, calls := newBalanceRefreshTracker(t)
	acc := seedTrackerAccount(t, st)
	now := time.Now().UTC()
	p.now = func() time.Time { return now }
	p.randFloat = func() float64 { return 0 }
	p.armBalanceRefreshWindow(acc.ID)

	// 0.9 is outside the 0.25 sample rate: the window is spent without a query.
	p.randFloat = func() float64 { return 0.9 }
	p.flushDueBalanceRefreshWindows(now.Add(20 * time.Minute))
	if got := atomic.LoadInt32(calls); got != 0 {
		t.Fatalf("unselected window produced %d queries", got)
	}
	if _, ok, err := st.NextBalanceRefreshDueAt(); err != nil || ok {
		t.Fatalf("spent window must be gone: ok=%v err=%v", ok, err)
	}
}

// TestBalanceRefreshSelectedSampleQueriesOnce covers the selected branch and
// proves a window cannot be consumed twice.
func TestBalanceRefreshSelectedSampleQueriesOnce(t *testing.T) {
	p, st, calls := newBalanceRefreshTracker(t)
	acc := seedTrackerAccount(t, st)
	now := time.Now().UTC()
	p.now = func() time.Time { return now }
	p.randFloat = func() float64 { return 0 }
	p.armBalanceRefreshWindow(acc.ID)

	// The first draw selects the sample; any later draw must not matter because
	// the window is already claimed.
	var mu sync.Mutex
	draws := 0
	p.randFloat = func() float64 {
		mu.Lock()
		defer mu.Unlock()
		draws++
		return 0.1
	}
	p.flushDueBalanceRefreshWindows(now.Add(20 * time.Minute))
	p.flushDueBalanceRefreshWindows(now.Add(21 * time.Minute))
	p.workers.Wait()
	if got := atomic.LoadInt32(calls); got != 1 {
		t.Fatalf("selected window produced %d queries, want 1", got)
	}
}

// TestBalanceRefreshFailureKeepsSettlement proves a failed live query cannot
// alter the recorded bill.
func TestBalanceRefreshFailureKeepsSettlement(t *testing.T) {
	p, st, _ := newBalanceRefreshTracker(t)
	acc := seedTrackerAccount(t, st)
	if err := st.RecordGatewayUsage(store.GatewayUsageRecord{
		ID: "req-1", APIKeyID: "key", AccountID: acc.ID, RunID: "run-1", Model: "dsflash-high", Status: 200,
	}); err != nil {
		t.Fatalf("record usage: %v", err)
	}
	if err := st.UpdateGatewayUsagePhotonForAccount("req-1", "key", acc.ID, store.PhotonStateSettled, 12); err != nil {
		t.Fatalf("settle: %v", err)
	}
	now := time.Now().UTC()
	p.now = func() time.Time { return now }
	p.randFloat = func() float64 { return 0 }
	p.armBalanceRefreshWindow(acc.ID)

	p.refreshLiveBalance = func(ctx context.Context, accountID string) (*bohrium.PointsAndCapacity, error) {
		return nil, errors.New("upstream unavailable")
	}
	p.flushDueBalanceRefreshWindows(now.Add(20 * time.Minute))
	p.workers.Wait()

	cost, state, ok, err := st.GetPhotonRunObservation("key", "run-1")
	if err != nil || !ok {
		t.Fatalf("settlement observation: ok=%v err=%v", ok, err)
	}
	if state != store.PhotonStateSettled || cost != 12 {
		t.Fatalf("a failed balance query changed the settlement: cost=%v state=%s", cost, state)
	}
	got, _, err := st.GetAccount(acc.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got.EffectiveBalance() != 88 {
		t.Fatalf("estimate = %v, want 88", got.EffectiveBalance())
	}
}
