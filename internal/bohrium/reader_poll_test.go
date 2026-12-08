package bohrium

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"bohrium-club-auto/internal/chromehttp"
	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/store"
)

// newReaderPollClient builds a Bohrium client bound to a throwaway SQLite store and a real
// chromehttp client, so the transport behaviour (Chrome headers, timeouts) is exercised rather
// than stubbed. No test in this file reaches the network: every endpoint points at httptest.
func newReaderPollClient(t *testing.T, timeout time.Duration) *Client {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("BOHRIUM_DATA_DIR", tmp)
	cfgMgr, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	st, err := store.Open(tmp)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.SetAuth(store.AuthState{Token: makeTestJWT(1, 2, time.Now().Add(time.Hour))}); err != nil {
		t.Fatalf("SetAuth: %v", err)
	}
	httpCli, err := chromehttp.New(chromehttp.Options{Timeout: timeout})
	if err != nil {
		t.Fatalf("chromehttp.New: %v", err)
	}
	cli := NewClient(httpCli, cfgMgr, st)
	cli.readerPollInterval = 2 * time.Millisecond
	return cli
}

// readerPollServer counts POST and GET requests so a test can assert how many preparations were
// submitted, which is the property that keeps a stuck status from re-preparing on every tick.
type readerPollServer struct {
	mu      sync.Mutex
	posts   int
	gets    int
	postFn  func(post int) (status int, body string)
	getFn   func(get int) (status int, body string)
	delayFn func() time.Duration
}

func (s *readerPollServer) start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.delayFn != nil {
			if d := s.delayFn(); d > 0 {
				select {
				case <-time.After(d):
				case <-r.Context().Done():
					return
				}
			}
		}
		s.mu.Lock()
		var status int
		var body string
		if r.Method == http.MethodPost {
			s.posts++
			if s.postFn != nil {
				status, body = s.postFn(s.posts)
			}
		} else {
			s.gets++
			if s.getFn != nil {
				status, body = s.getFn(s.gets)
			}
		}
		s.mu.Unlock()
		if status == 0 {
			status = http.StatusOK
		}
		if body == "" {
			body = `{"code":0,"data":{"kind":"ready"}}`
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (s *readerPollServer) counts() (posts, gets int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.posts, s.gets
}

// A 200 response carrying a non-zero business code is a rejection. It must consume the
// consecutive-error budget instead of being read as an empty status that keeps polling, and a
// later ready answer must still complete the task.
func TestReaderPollTreatsBusinessErrorAsFailure(t *testing.T) {
	srv := &readerPollServer{
		postFn: func(int) (int, string) { return http.StatusOK, `{"code":0,"data":{"kind":"preparing"}}` },
		getFn: func(get int) (int, string) {
			if get == 1 {
				return http.StatusOK, `{"code":409,"msg":"document preparation is pending"}`
			}
			return http.StatusOK, `{"code":0,"data":{"kind":"ready"}}`
		},
	}
	ts := srv.start(t)
	cli := newReaderPollClient(t, 5*time.Second)
	cli.SetEndpoints(Endpoints{SBCloudBase: ts.URL, WWWBase: ts.URL})

	if err := cli.waitForReaderDocumentReady(context.Background(), "entry-biz", "rev-1"); err != nil {
		t.Fatalf("expected recovery after a business error, got %v", err)
	}
	posts, gets := srv.counts()
	if posts != 1 || gets != 2 {
		t.Fatalf("expected 1 prepare POST + 2 status GETs, got post=%d get=%d", posts, gets)
	}
}

// Repeated business errors are not progress: five in a row must end the wait with the code in
// the message, because an operator needs to tell a rejected request from a slow preparation.
func TestReaderPollStopsAfterRepeatedBusinessErrors(t *testing.T) {
	srv := &readerPollServer{
		postFn: func(int) (int, string) { return http.StatusOK, `{"code":0,"data":{"kind":"preparing"}}` },
		getFn:  func(int) (int, string) { return http.StatusOK, `{"code":500,"msg":"reader unavailable"}` },
	}
	ts := srv.start(t)
	cli := newReaderPollClient(t, 5*time.Second)
	cli.SetEndpoints(Endpoints{SBCloudBase: ts.URL, WWWBase: ts.URL})

	err := cli.waitForReaderDocumentReady(context.Background(), "entry-biz-bad", "rev-1")
	if err == nil || !strings.Contains(err.Error(), "code=500") {
		t.Fatalf("expected a business-error termination naming the code, got %v", err)
	}
	if _, gets := srv.counts(); gets != 5 {
		t.Fatalf("expected exactly 5 status polls before giving up, got %d", gets)
	}
}

// upgrade_required is a policy state, not a signal to resubmit preparation forever. One initial
// prepare plus one upgrade-triggered retry is the whole budget; after that the loop polls GET.
func TestReaderPollDoesNotResubmitPreparationForever(t *testing.T) {
	srv := &readerPollServer{
		postFn: func(int) (int, string) { return http.StatusOK, `{"code":0,"data":{"kind":"upgrade_required"}}` },
		getFn: func(get int) (int, string) {
			if get == 1 {
				return http.StatusOK, `{"code":0,"data":{"kind":"processing"}}`
			}
			return http.StatusOK, `{"code":0,"data":{"kind":"ready"}}`
		},
	}
	ts := srv.start(t)
	cli := newReaderPollClient(t, 5*time.Second)
	cli.SetEndpoints(Endpoints{SBCloudBase: ts.URL, WWWBase: ts.URL})

	if err := cli.waitForReaderDocumentReady(context.Background(), "entry-upgrade", "rev-1"); err != nil {
		t.Fatalf("expected the document to become ready, got %v", err)
	}
	posts, gets := srv.counts()
	if posts != 2 {
		t.Fatalf("expected exactly 2 prepare POSTs, got %d", posts)
	}
	if gets != 2 {
		t.Fatalf("expected the loop to fall back to 2 status GETs, got %d", gets)
	}
}

// An empty or unparsable body is not a status: it must be polled with GET and must not trigger
// another preparation POST.
func TestReaderPollEmptyStatusDoesNotReprepare(t *testing.T) {
	srv := &readerPollServer{
		postFn: func(int) (int, string) { return http.StatusOK, `{"code":0,"data":{}}` },
		getFn: func(get int) (int, string) {
			if get <= 2 {
				return http.StatusOK, `{"code":0,"data":{}}`
			}
			return http.StatusOK, `{"code":0,"data":{"kind":"ready"}}`
		},
	}
	ts := srv.start(t)
	cli := newReaderPollClient(t, 5*time.Second)
	cli.SetEndpoints(Endpoints{SBCloudBase: ts.URL, WWWBase: ts.URL})

	if err := cli.waitForReaderDocumentReady(context.Background(), "entry-empty", ""); err != nil {
		t.Fatalf("expected an empty status to be polled until ready, got %v", err)
	}
	posts, gets := srv.counts()
	if posts != 1 {
		t.Fatalf("expected one preparation POST for an empty status, got %d", posts)
	}
	if gets != 3 {
		t.Fatalf("expected three status GETs, got %d", gets)
	}
}

// The reader waiter must not inherit the short whole-request RPC timeout: a preparation that
// takes several slow responses still completes, because each poll carries its own deadline.
func TestReaderPollSurvivesShortClientTimeout(t *testing.T) {
	srv := &readerPollServer{
		postFn:  func(int) (int, string) { return http.StatusOK, `{"code":0,"data":{"kind":"preparing"}}` },
		delayFn: func() time.Duration { return 80 * time.Millisecond },
		getFn: func(get int) (int, string) {
			if get < 4 {
				return http.StatusOK, `{"code":0,"data":{"kind":"processing"}}`
			}
			return http.StatusOK, `{"code":0,"data":{"kind":"ready"}}`
		},
	}
	ts := srv.start(t)
	cli := newReaderPollClient(t, 25*time.Millisecond)
	cli.SetEndpoints(Endpoints{SBCloudBase: ts.URL, WWWBase: ts.URL})

	if err := cli.waitForReaderDocumentReady(context.Background(), "entry-slow", "rev-1"); err != nil {
		t.Fatalf("expected slow polls to outlive the 25ms RPC timeout, got %v", err)
	}
	posts, gets := srv.counts()
	if posts != 1 || gets != 4 {
		t.Fatalf("expected 1 prepare POST + 4 status GETs, got post=%d get=%d", posts, gets)
	}
}

// A caller deadline still cancels the waiter promptly even when upstream never advances.
func TestReaderPollHonoursCallerDeadline(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"code":0,"data":{"kind":"preparing"}}`))
	}))
	defer srv.Close()

	cli := newReaderPollClient(t, 5*time.Second)
	cli.SetEndpoints(Endpoints{SBCloudBase: srv.URL, WWWBase: srv.URL})

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	started := time.Now()
	err := cli.waitForReaderDocumentReady(ctx, "entry-cancel", "")
	if err != context.DeadlineExceeded {
		t.Fatalf("expected the caller deadline to surface unchanged, got %v", err)
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("expected the caller deadline to stop the loop promptly, took %s", elapsed)
	}
	if hits.Load() == 0 {
		t.Fatalf("expected at least one request before cancellation")
	}
}
