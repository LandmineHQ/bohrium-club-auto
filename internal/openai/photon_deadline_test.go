package openai

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/chromehttp"
	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/store"
)

// TestDeadlineResolvesSettledZeroInsteadOfUnknown is the regression test for the
// zero-cost cancellation incident. A cancelled round whose billing appears only
// after a row's polling deadline must still be written as settled-at-zero: the
// upstream confirmed it charged nothing, and recording "unknown" reports missing
// billing where none is missing.
func TestDeadlineResolvesSettledZeroInsteadOfUnknown(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("BOHRIUM_DATA_DIR", tmp)
	t.Setenv("BOHRIUM_GATEWAY_SESSION_TITLE", "false")
	cfgMgr, _ := config.Load()
	st, err := store.Open(tmp)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	account, _, err := st.UpsertAccountFromAuth(store.AuthState{
		Token: "zero-token", UserID: 910777, Nickname: "Zero", ExpiresAt: time.Now().Add(48 * time.Hour),
	}, "zero")
	if err != nil {
		t.Fatalf("UpsertAccountFromAuth: %v", err)
	}

	// billing/sessions answers with a settled zero round, which is exactly what the
	// upstream returned for the reported cancelled runs.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/bohrapi/v1/sigma-search/api/v1/scix/llm/billing/sessions":
			// The fixture is a synthetic ledger body: it records the shape of a
			// settled zero round without embedding any real token, host, or run ID.
			rounds, readErr := os.ReadFile(filepath.Join("testdata", "billing_settled_zero.json"))
			if readErr != nil {
				t.Errorf("read billing fixture: %v", readErr)
			}
			_, _ = w.Write([]byte(`{"rounds":[`))
			_, _ = w.Write(rounds)
			_, _ = w.Write([]byte(`]}`))
		default:
			_, _ = io.WriteString(w, `{"rounds":[]}`)
		}
	}))
	defer srv.Close()

	httpCli, _ := chromehttp.New(chromehttp.Options{Timeout: 5 * time.Second})
	mgr := bohrium.NewManager(httpCli, cfgMgr, st)
	mgr.SetEndpoints(bohrium.Endpoints{AgentBase: srv.URL, WWWBase: srv.URL, SigmaLLMBase: srv.URL})
	gw := NewGateway(cfgMgr, mgr)
	t.Cleanup(gw.photon.Stop)

	if err := st.RecordGatewayUsage(store.GatewayUsageRecord{
		ID: "req-zero", CreatedAt: time.Now().UTC(), APIKeyID: "key-zero",
		AccountID: account.ID, Model: "dsflash-high", Endpoint: "/v1/chat/completions",
		Status: statusClientClosedRequest, RunID: "run-zero", PhotonState: store.PhotonStatePending,
	}); err != nil {
		t.Fatalf("RecordGatewayUsage: %v", err)
	}

	// Drive the deadline path directly: this is the branch that previously wrote
	// "unknown" without asking upstream one last time.
	item := &photonPending{
		RequestID: "req-zero", APIKeyID: "key-zero", AccountID: account.ID,
		RunID: "run-zero", LastState: store.PhotonStatePending,
		Deadline: time.Now().Add(-time.Second),
	}
	gw.photon.scheduleRetry([]*photonPending{item}, time.Now())

	page, err := st.ListGatewayUsageLogs(store.UsageLogsQueryOptions{Page: 1, PageSize: 10})
	if err != nil {
		t.Fatalf("ListGatewayUsageLogs: %v", err)
	}
	var row *store.GatewayUsageRecord
	for i := range page.Items {
		if page.Items[i].ID == "req-zero" {
			row = &page.Items[i]
			break
		}
	}
	if row == nil {
		t.Fatalf("req-zero row missing from usage logs")
	}
	if row.PhotonState != store.PhotonStateSettled {
		t.Fatalf("photon state = %q, want %q (a settled zero charge is known, not unknown)", row.PhotonState, store.PhotonStateSettled)
	}
	if row.PhotonCost != 0 {
		t.Fatalf("photon cost = %v, want 0", row.PhotonCost)
	}
}
