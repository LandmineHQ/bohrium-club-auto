package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"bohrium-club-auto/internal/deviceprofile"
	"bohrium-club-auto/internal/store"
)

// upstreamHits counts the account-scoped upstream calls the console must not make on
// its own. The overview page is served from SQLite, so any hit here while rendering it
// means an automatic query crept back in.
type upstreamHits struct {
	mu       sync.Mutex
	integral int
	tasks    int
	session  int
}

func (h *upstreamHits) record(path string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case path == "/bohrapi/v1/account/user/integral":
		h.integral++
	case path == "/api/plaza/tasks":
		h.tasks++
	case path == "/api/platform/session":
		h.session++
	}
}

func (h *upstreamHits) snapshot() (integral, tasks, session int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.integral, h.tasks, h.session
}

func (h *upstreamHits) reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.integral, h.tasks, h.session = 0, 0, 0
}

// TestOverviewReportsEstimateWithoutUpstream proves the console can present a
// settlement estimate while still reading only SQLite, and that the estimate is
// labelled separately from the live snapshot time.
func TestOverviewReportsEstimateWithoutUpstream(t *testing.T) {
	srv, st, pw := setupTestServer(t)

	hits := &upstreamHits{}
	up := newTransferUpstream(t, map[string]stubProfile{
		transferJWT(8811, 0, 4102444800): {UserID: 8811, Nickname: "估算甲"},
	})
	counting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.record(r.URL.Path)
		up.srv.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(counting.Close)
	srv.mgr.SetEndpoints(transferEndpoints(counting.URL))

	acc := seedHarnessAccount(t, st, 8811, transferJWT(8811, 0, 4102444800), "估算甲", deviceprofile.Default())
	if err := st.UpdateAccountBalance(acc.ID, 200, 50, 0); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}
	// Drive the estimate through the real settlement path: a settled 20-photon
	// round against a 250-photon snapshot leaves 230.
	if err := st.RecordGatewayUsage(store.GatewayUsageRecord{
		ID: "req-est", APIKeyID: "key", AccountID: acc.ID, RunID: "run-est",
		Model: "dsflash-high", Status: 200, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("record usage: %v", err)
	}
	if err := st.UpdateGatewayUsagePhotonForAccount("req-est", "key", acc.ID, store.PhotonStateSettled, 20); err != nil {
		t.Fatalf("settle: %v", err)
	}

	rec := transferDo(srv, pw, http.MethodGet, "/api/overview?accountId="+acc.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/overview: %d %s", rec.Code, rec.Body)
	}
	var overview struct {
		Accounts []struct {
			ID                 string  `json:"id"`
			EffectiveBalance   float64 `json:"effectiveBalance"`
			BalanceEstimated   bool    `json:"balanceEstimated"`
			BalanceEstimatedAt string  `json:"balanceEstimatedAt"`
			BalanceUpdatedAt   string  `json:"balanceUpdatedAt"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &overview); err != nil {
		t.Fatalf("overview payload is not JSON: %v", err)
	}
	if len(overview.Accounts) != 1 {
		t.Fatalf("accounts = %d, want 1: %s", len(overview.Accounts), rec.Body)
	}
	row := overview.Accounts[0]
	if !row.BalanceEstimated {
		t.Fatalf("balanceEstimated = false, want true: %s", rec.Body)
	}
	if row.EffectiveBalance != 230 {
		t.Fatalf("effectiveBalance = %v, want 230", row.EffectiveBalance)
	}
	if row.BalanceEstimatedAt == "" {
		t.Fatalf("balanceEstimatedAt is empty: %s", rec.Body)
	}
	if row.BalanceUpdatedAt == "" {
		t.Fatalf("balanceUpdatedAt is empty: %s", rec.Body)
	}
	if integral, tasks, session := hits.snapshot(); integral != 0 || tasks != 0 || session != 0 {
		t.Fatalf("rendering an estimate reached upstream: integral=%d tasks=%d session=%d", integral, tasks, session)
	}
}

// TestOverviewReadsSnapshotsOnly proves GET /api/overview renders every account from
// SQLite without touching upstream, that the batch balance endpoint is gone, and that the
// per-account manual refresh still works.
func TestOverviewReadsSnapshotsOnly(t *testing.T) {
	srv, st, pw := setupTestServer(t)

	hits := &upstreamHits{}
	up := newTransferUpstream(t, map[string]stubProfile{
		transferJWT(8801, 0, 4102444800): {UserID: 8801, Nickname: "快照甲"},
		transferJWT(8802, 0, 4102444800): {UserID: 8802, Nickname: "快照乙"},
	})
	// Wrap the upstream server so every path is counted before the stub answers.
	counting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.record(r.URL.Path)
		up.srv.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(counting.Close)
	srv.mgr.SetEndpoints(transferEndpoints(counting.URL))

	accA := seedHarnessAccount(t, st, 8801, transferJWT(8801, 0, 4102444800), "快照甲", deviceprofile.Default())
	accB := seedHarnessAccount(t, st, 8802, transferJWT(8802, 0, 4102444800), "快照乙", deviceprofile.Default())

	// The accounts have never been queried, so the list must read as "not queried" rather
	// than reporting zero photons as a fact.
	rec := transferDo(srv, pw, http.MethodGet, "/api/overview?accountId="+accA.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/overview: %d %s", rec.Code, rec.Body)
	}
	var overview struct {
		OK               bool              `json:"ok"`
		SelectedAccount  string            `json:"selectedAccountId"`
		Accounts         []json.RawMessage `json:"accounts"`
		Tasks            json.RawMessage   `json:"tasks"`
		Assets           json.RawMessage   `json:"assets"`
		ClientBenefit    json.RawMessage   `json:"clientBenefit"`
		TasksError       string            `json:"tasksError"`
		AssetsError      string            `json:"assetsError"`
		ClientBenefitErr string            `json:"clientBenefitError"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &overview); err != nil {
		t.Fatalf("overview payload is not JSON: %v", err)
	}
	if !overview.OK || len(overview.Accounts) != 2 {
		t.Fatalf("overview ok=%v accounts=%d, want ok with 2 accounts: %s", overview.OK, len(overview.Accounts), rec.Body)
	}
	if overview.SelectedAccount != accB.ID && overview.SelectedAccount != accA.ID {
		t.Fatalf("selectedAccountId = %q, want one of the seeded accounts", overview.SelectedAccount)
	}
	for name, raw := range map[string]json.RawMessage{
		"tasks":         overview.Tasks,
		"assets":        overview.Assets,
		"clientBenefit": overview.ClientBenefit,
	} {
		if len(raw) != 0 && string(raw) != "null" {
			t.Fatalf("overview %s must be null (snapshots only), got %s", name, raw)
		}
	}
	for name, msg := range map[string]string{
		"tasksError":         overview.TasksError,
		"assetsError":        overview.AssetsError,
		"clientBenefitError": overview.ClientBenefitErr,
	} {
		if msg != "" {
			t.Fatalf("overview %s = %q, want empty: rendering reads only SQLite", name, msg)
		}
	}

	if integral, tasks, session := hits.snapshot(); integral != 0 || tasks != 0 || session != 0 {
		t.Fatalf("GET /api/overview reached upstream: integral=%d tasks=%d session=%d", integral, tasks, session)
	}

	// The batch refresh route is gone; chi answers 404/405 rather than refreshing anyone.
	batch := transferDo(srv, pw, http.MethodPost, "/api/accounts/refresh-balances", nil)
	if batch.Code == http.StatusOK {
		t.Fatalf("POST /api/accounts/refresh-balances still succeeds: %s", batch.Body)
	}

	// A single manual refresh still queries exactly one account.
	hits.reset()
	manual := transferDo(srv, pw, http.MethodPost, "/api/accounts/"+accA.ID+"/refresh-balance", nil)
	if manual.Code != http.StatusOK {
		t.Fatalf("POST /api/accounts/{id}/refresh-balance: %d %s", manual.Code, manual.Body)
	}
	var refreshed struct {
		OK       bool              `json:"ok"`
		Accounts []json.RawMessage `json:"accounts"`
	}
	if err := json.Unmarshal(manual.Body.Bytes(), &refreshed); err != nil {
		t.Fatalf("refresh payload is not JSON: %v", err)
	}
	if !refreshed.OK || len(refreshed.Accounts) != 2 {
		t.Fatalf("manual refresh ok=%v accounts=%d: %s", refreshed.OK, len(refreshed.Accounts), manual.Body)
	}
	if integral, tasks, _ := hits.snapshot(); integral == 0 || tasks != 0 {
		t.Fatalf("manual refresh touched integral=%d tasks=%d, want integral>0 tasks=0", integral, tasks)
	}
}
