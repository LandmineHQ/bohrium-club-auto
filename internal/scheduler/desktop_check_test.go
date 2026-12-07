package scheduler

import (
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

// newDesktopCheckScheduler builds a scheduler with no accounts, so tick() reaches
// the version probe and then returns before any task scheduling.
func newDesktopCheckScheduler(t *testing.T, handler http.HandlerFunc) (*Scheduler, *bohrium.Manager, *int32) {
	t.Helper()
	t.Setenv("BOHRIUM_DATA_DIR", t.TempDir())
	cfgMgr, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	httpCli, err := chromehttp.New(chromehttp.Options{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("chromehttp.New: %v", err)
	}
	mgr := bohrium.NewManager(httpCli, cfgMgr, st)

	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	mgr.SetEndpoints(bohrium.Endpoints{WWWBase: srv.URL, CDNBase: srv.URL})

	sched := New(mgr, cfgMgr, st)
	// Start() is never called, so Stop() would block on doneCh; each test waits
	// for the probe goroutine to persist its result before the store closes.
	t.Cleanup(func() { _ = st.Close() })
	return sched, mgr, &calls
}

// waitDesktopStatus polls the cache until a probe result appears.
func waitDesktopStatus(t *testing.T, mgr *bohrium.Manager) *bohrium.DesktopUpdateStatus {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if st := mgr.GetCachedDesktopUpdateStatus(); st != nil {
			return st
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("tick() did not persist a desktop update status")
	return nil
}

// TestTickProbesDesktopUpdateAtMostOncePerInterval guards the background version
// probe: the scheduler must learn about a newer upstream client without polling a
// release feed on every 30-second tick.
func TestTickProbesDesktopUpdateAtMostOncePerInterval(t *testing.T) {
	sched, mgr, calls := newDesktopCheckScheduler(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"0.12.0"}`))
	})

	sched.tick()
	status := waitDesktopStatus(t, mgr)
	if status.LatestVersion != "0.12.0" {
		t.Fatalf("latest = %q", status.LatestVersion)
	}
	if !status.UpdateAvailable || status.Selectable {
		t.Fatalf("a newer unverified version must be reported but not selectable: %+v", status)
	}
	if got := atomic.LoadInt32(calls); got != 1 {
		t.Fatalf("probe calls after first tick = %d, want 1", got)
	}

	// A second tick inside the interval must not probe again.
	sched.tick()
	time.Sleep(150 * time.Millisecond)
	if got := atomic.LoadInt32(calls); got != 1 {
		t.Fatalf("probe calls after second tick = %d, want 1 (6h gate)", got)
	}
}

// TestDesktopCheckSeedsFromCachedStatus covers the restart path: a cached status
// from a recent manual check suppresses the first background probe.
func TestDesktopCheckSeedsFromCachedStatus(t *testing.T) {
	sched, mgr, calls := newDesktopCheckScheduler(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"0.12.0"}`))
	})

	// Simulate a manual check that has just finished.
	if _, err := mgr.CheckDesktopUpdate(t.Context()); err != nil {
		t.Fatalf("CheckDesktopUpdate: %v", err)
	}
	if got := atomic.LoadInt32(calls); got != 1 {
		t.Fatalf("manual probe calls = %d, want 1", got)
	}

	sched.tick()
	time.Sleep(150 * time.Millisecond)
	if got := atomic.LoadInt32(calls); got != 1 {
		t.Fatalf("first tick re-probed despite a fresh cached status: %d calls", got)
	}
}
