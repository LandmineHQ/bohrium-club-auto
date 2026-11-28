package openai

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/chromehttp"
	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/store"
)

func TestPhotonCostFromRoundStates(t *testing.T) {
	settled := int64(25)
	amount := &bohrium.SciXBillingAmount{Status: 2, TotalAmount: 25}
	cases := []struct {
		name     string
		round    bohrium.SciXBillingRound
		wantCost float64
		wantStat string
	}{
		{
			name:     "settled via actualAmount",
			round:    bohrium.SciXBillingRound{ActualAmount: &settled},
			wantCost: 25,
			wantStat: store.PhotonStateSettled,
		},
		{
			name:     "settled via amount status 2",
			round:    bohrium.SciXBillingRound{Amount: amount},
			wantCost: 25,
			wantStat: store.PhotonStateSettled,
		},
		{
			name: "priced estimate from calls",
			round: bohrium.SciXBillingRound{Calls: []bohrium.SciXBillingCall{
				{ExactAmount: "0.008600000000000000"},
				{ExactAmount: "0.500000000000000000"},
			}},
			wantCost: 0.5086,
			wantStat: store.PhotonStatePriced,
		},
		{
			name:     "no pricing yet",
			round:    bohrium.SciXBillingRound{},
			wantCost: 0,
			wantStat: "",
		},
		{
			name:     "open order is not settled",
			round:    bohrium.SciXBillingRound{Amount: &bohrium.SciXBillingAmount{Status: 1, TotalAmount: 3}},
			wantCost: 0,
			wantStat: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cost, state := photonCostFromRound(tc.round)
			if state != tc.wantStat {
				t.Fatalf("state = %q, want %q", state, tc.wantStat)
			}
			if diff := cost - tc.wantCost; diff > 1e-9 || diff < -1e-9 {
				t.Fatalf("cost = %v, want %v", cost, tc.wantCost)
			}
		})
	}
}

// TestPhotonTrackerResolvesSettledCost verifies the end-to-end path: a recorded
// request row is resolved through the billing endpoint and the durable per-key
// photon total follows the settled integer.
func TestPhotonTrackerResolvesSettledCost(t *testing.T) {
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

	account, _, err := st.UpsertAccountFromAuth(store.AuthState{
		Token: "billing-test-token", UserID: 910001, Nickname: "BillingTest",
		ExpiresAt: time.Now().Add(48 * time.Hour),
	}, "billing")
	if err != nil {
		t.Fatalf("UpsertAccountFromAuth: %v", err)
	}

	var (
		mu    sync.Mutex
		asked []string
	)
	billing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bohrapi/v1/sigma-search/api/v1/scix/llm/billing/sessions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		mu.Lock()
		asked = append(asked, r.URL.Query().Get("rootRunIds"))
		mu.Unlock()
		if got := r.Header.Get("Authorization"); got != "Bearer billing-test-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		amount := 25
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"rounds": []map[string]any{{
				"rootRunId":    "run-photon-1",
				"sceneType":    bohrium.SciXBillingSceneTypeRound,
				"orderState":   "finished",
				"actualAmount": amount,
				"amount":       map[string]any{"status": 2, "totalAmount": amount},
			}}},
		})
	}))
	defer billing.Close()

	httpCli, err := chromehttp.New(chromehttp.Options{})
	if err != nil {
		t.Fatalf("chromehttp.New: %v", err)
	}
	mgr := bohrium.NewManager(httpCli, cfgMgr, st)
	mgr.SetEndpoints(bohrium.Endpoints{AgentBase: billing.URL, WWWBase: billing.URL})
	gw := NewGateway(cfgMgr, mgr)
	t.Cleanup(gw.photon.Stop)

	if err := st.RecordGatewayUsage(store.GatewayUsageRecord{
		ID: "req-photon-1", CreatedAt: time.Now().UTC(), APIKeyID: "key-photon",
		APIKeyName: "photon", AccountID: account.ID, AccountLabel: "billing",
		Model: "dsflash-high", Endpoint: "/v1/chat/completions", Status: 200,
		RunID: "run-photon-1", PhotonState: store.PhotonStatePending,
	}); err != nil {
		t.Fatalf("RecordGatewayUsage: %v", err)
	}

	gw.photon.Track(RequestLogEntry{
		ID: "req-photon-1", APIKeyID: "key-photon", AccountID: account.ID,
		RunID: "run-photon-1", Status: 200, Endpoint: "/v1/chat/completions",
	})

	deadline := time.Now().Add(5 * time.Second)
	for {
		used, err := st.GatewayKeyPhotonUsageForAdmission("key-photon")
		if err != nil {
			t.Fatalf("GatewayKeyPhotonUsageForAdmission: %v", err)
		}
		if used == 25 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("photon total = %v, want 25", used)
		}
		time.Sleep(50 * time.Millisecond)
	}

	mu.Lock()
	polls := len(asked)
	first := ""
	if polls > 0 {
		first = asked[0]
	}
	mu.Unlock()
	if polls == 0 {
		t.Fatal("billing endpoint was never queried")
	}
	if first != "run-photon-1" {
		t.Fatalf("rootRunIds query = %q, want run-photon-1", first)
	}

	page, err := st.ListGatewayUsageLogs(store.UsageLogsQueryOptions{Page: 1, PageSize: 10})
	if err != nil {
		t.Fatalf("ListGatewayUsageLogs: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].PhotonState != store.PhotonStateSettled || page.Items[0].PhotonCost != 25 {
		t.Fatalf("persisted photon row = %+v", page.Items)
	}
}

// TestPhotonTrackerKeepsUnknownWhenBillingHasNoRound guards against recording a
// free request when the billing round is simply missing.
func TestPhotonTrackerKeepsUnknownWhenBillingHasNoRound(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("BOHRIUM_DATA_DIR", tmp)
	cfgMgr, _ := config.Load()
	st, err := store.Open(tmp)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	account, _, err := st.UpsertAccountFromAuth(store.AuthState{
		Token: "billing-test-token", UserID: 910002, Nickname: "BillingTest2",
		ExpiresAt: time.Now().Add(48 * time.Hour),
	}, "billing2")
	if err != nil {
		t.Fatalf("UpsertAccountFromAuth: %v", err)
	}
	billing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"code":0,"data":{"rounds":[]}}`)
	}))
	defer billing.Close()
	httpCli, _ := chromehttp.New(chromehttp.Options{})
	mgr := bohrium.NewManager(httpCli, cfgMgr, st)
	mgr.SetEndpoints(bohrium.Endpoints{AgentBase: billing.URL, WWWBase: billing.URL})
	gw := NewGateway(cfgMgr, mgr)
	t.Cleanup(gw.photon.Stop)

	if err := st.RecordGatewayUsage(store.GatewayUsageRecord{
		ID: "req-unknown", CreatedAt: time.Now().UTC(), APIKeyID: "key-unknown",
		AccountID: account.ID, Model: "dsflash-high", Endpoint: "/v1/chat/completions",
		Status: 200, RunID: "run-missing", PhotonState: store.PhotonStatePending,
	}); err != nil {
		t.Fatalf("RecordGatewayUsage: %v", err)
	}
	gw.photon.Track(RequestLogEntry{
		ID: "req-unknown", APIKeyID: "key-unknown", AccountID: account.ID,
		RunID: "run-missing", Status: 200,
	})
	time.Sleep(300 * time.Millisecond)
	used, err := st.GatewayKeyPhotonUsageForAdmission("key-unknown")
	if err != nil {
		t.Fatalf("GatewayKeyPhotonUsageForAdmission: %v", err)
	}
	if used != 0 {
		t.Fatalf("unknown photon cost must not be counted, got %v", used)
	}
}

// TestPhotonTrackerKeepsPricedAfterDeadline guards the state machine: once an
// estimate exists, giving up polling must not downgrade it to "unknown".
func TestPhotonTrackerKeepsPricedAfterDeadline(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("BOHRIUM_DATA_DIR", tmp)
	st, err := store.Open(tmp)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if err := st.RecordGatewayUsage(store.GatewayUsageRecord{
		ID: "req-deadline", CreatedAt: time.Now().UTC(), APIKeyID: "key-deadline",
		Model: "dsflash-high", Endpoint: "/v1/chat/completions", Status: 200,
		RunID: "run-deadline", PhotonState: store.PhotonStatePending,
	}); err != nil {
		t.Fatalf("RecordGatewayUsage: %v", err)
	}

	tracker := newPhotonTracker(nil, nil)
	tracker.store = st
	item := &photonPending{
		RequestID: "req-deadline", APIKeyID: "key-deadline", RunID: "run-deadline",
		Deadline: time.Now().Add(-time.Second), LastCost: 0.125,
	}
	tracker.scheduleRetry([]*photonPending{item}, time.Now().UTC())

	page, err := st.ListGatewayUsageLogs(store.UsageLogsQueryOptions{Page: 1, PageSize: 5})
	if err != nil {
		t.Fatalf("ListGatewayUsageLogs: %v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("rows = %d, want 1", len(page.Items))
	}
	if page.Items[0].PhotonState != store.PhotonStatePriced || page.Items[0].PhotonCost != 0.125 {
		t.Fatalf("deadline must preserve priced estimate, got state=%q cost=%v",
			page.Items[0].PhotonState, page.Items[0].PhotonCost)
	}

	// A request with no estimate at all becomes unknown, never zero-as-known.
	if err := st.RecordGatewayUsage(store.GatewayUsageRecord{
		ID: "req-deadline-empty", CreatedAt: time.Now().UTC(), APIKeyID: "key-deadline",
		Model: "dsflash-high", Endpoint: "/v1/chat/completions", Status: 200,
		RunID: "run-deadline-empty", PhotonState: store.PhotonStatePending,
	}); err != nil {
		t.Fatalf("RecordGatewayUsage: %v", err)
	}
	empty := &photonPending{
		RequestID: "req-deadline-empty", APIKeyID: "key-deadline", RunID: "run-deadline-empty",
		Deadline: time.Now().Add(-time.Second),
	}
	tracker.scheduleRetry([]*photonPending{empty}, time.Now().UTC())
	page, err = st.ListGatewayUsageLogs(store.UsageLogsQueryOptions{Page: 1, PageSize: 5})
	if err != nil {
		t.Fatalf("ListGatewayUsageLogs: %v", err)
	}
	for _, row := range page.Items {
		if row.ID == "req-deadline-empty" && row.PhotonState != store.PhotonStateUnknown {
			t.Fatalf("no-estimate row state = %q, want unknown", row.PhotonState)
		}
	}
}

// TestPhotonTrackerFinishesRoundAndSettles verifies the gateway closes a billed
// round with the exact native payload and then records the settled integer.
func TestPhotonTrackerFinishesRoundAndSettles(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("BOHRIUM_DATA_DIR", tmp)
	cfgMgr, _ := config.Load()
	st, err := store.Open(tmp)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	account, _, err := st.UpsertAccountFromAuth(store.AuthState{
		Token: "finish-token", UserID: 910003, Nickname: "Finish", ExpiresAt: time.Now().Add(48 * time.Hour),
	}, "finish")
	if err != nil {
		t.Fatalf("UpsertAccountFromAuth: %v", err)
	}

	var (
		mu          sync.Mutex
		finishBody  map[string]any
		finishPath  string
		finishCalls int
		settled     bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/bohrapi/v1/sigma-search/api/v1/scix/llm/rounds/finish":
			finishCalls++
			finishPath = r.URL.Path
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &finishBody)
			settled = true
			_, _ = io.WriteString(w, `{"accepted":true,"refund":{"status":"none"}}`)
		case "/bohrapi/v1/sigma-search/api/v1/scix/llm/billing/sessions":
			if settled {
				_, _ = io.WriteString(w, `{"rounds":[{"rootRunId":"run-finish","sceneType":12,"orderState":"finished","financeOrderId":53246001,"actualAmount":1,"amount":{"status":2,"totalAmount":1},"settlements":[{"actualAmount":1,"state":"paid"}]}]}`)
				return
			}
			_, _ = io.WriteString(w, `{"rounds":[{"rootRunId":"run-finish","sceneType":12,"orderState":"creating","calls":[{"exactAmount":"0.017400000000000000","state":"priced"}]}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	httpCli, _ := chromehttp.New(chromehttp.Options{})
	mgr := bohrium.NewManager(httpCli, cfgMgr, st)
	mgr.SetEndpoints(bohrium.Endpoints{AgentBase: srv.URL, WWWBase: srv.URL})
	gw := NewGateway(cfgMgr, mgr)
	t.Cleanup(gw.photon.Stop)

	if err := st.RecordGatewayUsage(store.GatewayUsageRecord{
		ID: "req-finish", CreatedAt: time.Now().UTC(), APIKeyID: "key-finish",
		AccountID: account.ID, Model: "dsflash-high", Endpoint: "/v1/chat/completions",
		Status: 200, RunID: "run-finish", PhotonState: store.PhotonStatePending,
	}); err != nil {
		t.Fatalf("RecordGatewayUsage: %v", err)
	}
	gw.photon.Track(RequestLogEntry{
		ID: "req-finish", APIKeyID: "key-finish", AccountID: account.ID,
		RunID: "run-finish", SessionID: "session-finish", CallID: "call-finish",
		Status: 200,
	})

	deadline := time.Now().Add(6 * time.Second)
	for {
		used, _ := st.GatewayKeyPhotonUsageForAdmission("key-finish")
		if used == 1 {
			break
		}
		if time.Now().After(deadline) {
			mu.Lock()
			calls, body := finishCalls, finishBody
			mu.Unlock()
			t.Fatalf("photon total never settled; finishCalls=%d body=%v", calls, body)
		}
		time.Sleep(50 * time.Millisecond)
	}

	mu.Lock()
	calls, body, path := finishCalls, finishBody, finishPath
	mu.Unlock()
	if calls != 1 {
		t.Fatalf("rounds/finish called %d times, want 1", calls)
	}
	if path != "/bohrapi/v1/sigma-search/api/v1/scix/llm/rounds/finish" {
		t.Fatalf("unexpected finish path %q", path)
	}
	if body["rootRunId"] != "run-finish" || body["sessionId"] != "session-finish" || body["status"] != "completed" {
		t.Fatalf("unexpected finish payload: %v", body)
	}
	if v, ok := body["failedCallId"]; !ok || v != nil {
		t.Fatalf("failedCallId must be null on success, got %v", v)
	}

	page, _ := st.ListGatewayUsageLogs(store.UsageLogsQueryOptions{Page: 1, PageSize: 5})
	if len(page.Items) != 1 || page.Items[0].PhotonState != store.PhotonStateSettled || page.Items[0].PhotonCost != 1 {
		t.Fatalf("row after settle = %+v", page.Items)
	}
}

// TestPhotonTrackerGeneratesTitleOnFirstTurn verifies the gateway mirrors the
// client flow: a first-turn request issues the title-model call before settling.
func TestPhotonTrackerGeneratesTitleOnFirstTurn(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("BOHRIUM_DATA_DIR", tmp)
	t.Setenv("BOHRIUM_GATEWAY_SESSION_TITLE", "true")
	cfgMgr, _ := config.Load()
	st, err := store.Open(tmp)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	account, _, err := st.UpsertAccountFromAuth(store.AuthState{
		Token: "title-token", UserID: 910004, Nickname: "Title", ExpiresAt: time.Now().Add(48 * time.Hour),
	}, "title")
	if err != nil {
		t.Fatalf("UpsertAccountFromAuth: %v", err)
	}

	var (
		mu       sync.Mutex
		order    []string
		titleBdy map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/models":
			_, _ = io.WriteString(w, `{"object":"list","data":[
				{"id":"title","name":"标题","hidden":true,"context_window":128000,"max_output_tokens":256,"owned_by":"sigma"},
				{"id":"dsflash-high","name":"Flash","api":"chat_completions","context_window":1000000,"max_output_tokens":384000,"owned_by":"sigma"}
			],"session_purposes":{"session-title":{"model":"title"}}}`)
		case r.URL.Path == "/responses":
			body, _ := io.ReadAll(r.Body)
			var parsed map[string]any
			_ = json.Unmarshal(body, &parsed)
			mu.Lock()
			order = append(order, "title")
			titleBdy = parsed
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"标题文本\"}\n\n")
			_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{}}\n\n")
		case r.URL.Path == "/chat/completions":
			body, _ := io.ReadAll(r.Body)
			var parsed map[string]any
			_ = json.Unmarshal(body, &parsed)
			mu.Lock()
			order = append(order, "main")
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"标题文本\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case r.URL.Path == "/bohrapi/v1/sigma-search/api/v1/scix/llm/rounds/finish":
			mu.Lock()
			order = append(order, "finish")
			mu.Unlock()
			_, _ = io.WriteString(w, `{"accepted":true,"refund":{"status":"none"}}`)
		case r.URL.Path == "/bohrapi/v1/sigma-search/api/v1/scix/llm/billing/sessions":
			mu.Lock()
			done := len(order) > 0 && order[len(order)-1] == "finish"
			mu.Unlock()
			if done {
				_, _ = io.WriteString(w, `{"rounds":[{"rootRunId":"run-title","sceneType":12,"orderState":"finished","actualAmount":2,"amount":{"status":2,"totalAmount":2}}]}`)
				return
			}
			_, _ = io.WriteString(w, `{"rounds":[{"rootRunId":"run-title","sceneType":12,"orderState":"creating","calls":[{"exactAmount":"0.1","state":"priced"}]}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	httpCli, _ := chromehttp.New(chromehttp.Options{})
	mgr := bohrium.NewManager(httpCli, cfgMgr, st)
	mgr.SetEndpoints(bohrium.Endpoints{AgentBase: srv.URL, WWWBase: srv.URL, SigmaLLMBase: srv.URL})
	gw := NewGateway(cfgMgr, mgr)
	t.Cleanup(gw.photon.Stop)

	if err := st.RecordGatewayUsage(store.GatewayUsageRecord{
		ID: "req-title", CreatedAt: time.Now().UTC(), APIKeyID: "key-title",
		AccountID: account.ID, Model: "dsflash-high", Endpoint: "/v1/chat/completions",
		Status: 200, RunID: "run-title", PhotonState: store.PhotonStatePending,
	}); err != nil {
		t.Fatalf("RecordGatewayUsage: %v", err)
	}
	gw.photon.Track(RequestLogEntry{
		ID: "req-title", APIKeyID: "key-title", AccountID: account.ID,
		RunID: "run-title", SessionID: "session-title", CallID: "call-main",
		Status: 200, FirstTurn: true, TitlePrompt: "请只回复OK",
	})

	deadline := time.Now().Add(8 * time.Second)
	for {
		used, _ := st.GatewayKeyPhotonUsageForAdmission("key-title")
		if used == 2 {
			break
		}
		if time.Now().After(deadline) {
			mu.Lock()
			seq := append([]string(nil), order...)
			mu.Unlock()
			t.Fatalf("never settled; order=%v", seq)
		}
		time.Sleep(50 * time.Millisecond)
	}

	mu.Lock()
	seq := append([]string(nil), order...)
	body := titleBdy
	mu.Unlock()
	if len(seq) < 2 {
		t.Fatalf("expected title and finish calls, got %v", seq)
	}
	sawTitle, sawFinish, titleBeforeFinish := false, false, false
	for _, s := range seq {
		switch s {
		case "title":
			if !sawFinish {
				titleBeforeFinish = true
			}
			sawTitle = true
		case "finish":
			sawFinish = true
		}
	}
	if !sawTitle || !sawFinish || !titleBeforeFinish {
		t.Fatalf("expected title then finish, got %v", seq)
	}
	if body == nil || body["model"] != "title" {
		t.Fatalf("title payload = %v", body)
	}
	if _, ok := body["max_output_tokens"]; !ok {
		t.Fatalf("title payload must use max_output_tokens: %v", body)
	}
	if _, ok := body["instructions"]; !ok {
		t.Fatalf("title payload must carry instructions: %v", body)
	}
}

// TestPhotonTrackerReportsCancelledOnClientDisconnect verifies a caller abort is
// reported as cancelled while real model errors stay failed.
func TestPhotonTrackerReportsCancelledOnClientDisconnect(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   string
	}{
		{"client disconnect", 499, "cancelled"},
		{"model error", 502, "failed"},
		{"success", 200, "completed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
				Token: "cancel-token", UserID: 910005, Nickname: "Cancel", ExpiresAt: time.Now().Add(48 * time.Hour),
			}, "cancel")
			if err != nil {
				t.Fatalf("UpsertAccountFromAuth: %v", err)
			}
			var (
				mu     sync.Mutex
				status string
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/bohrapi/v1/sigma-search/api/v1/scix/llm/rounds/finish":
					var body map[string]any
					_ = json.NewDecoder(r.Body).Decode(&body)
					mu.Lock()
					status, _ = body["status"].(string)
					mu.Unlock()
					_, _ = io.WriteString(w, `{"accepted":true}`)
				default:
					_, _ = io.WriteString(w, `{"rounds":[]}`)
				}
			}))
			defer srv.Close()

			httpCli, _ := chromehttp.New(chromehttp.Options{})
			mgr := bohrium.NewManager(httpCli, cfgMgr, st)
			mgr.SetEndpoints(bohrium.Endpoints{AgentBase: srv.URL, WWWBase: srv.URL, SigmaLLMBase: srv.URL})
			gw := NewGateway(cfgMgr, mgr)
			t.Cleanup(gw.photon.Stop)

			if err := st.RecordGatewayUsage(store.GatewayUsageRecord{
				ID: "req-cancel", CreatedAt: time.Now().UTC(), APIKeyID: "key-cancel",
				AccountID: account.ID, Model: "dsflash-high", Endpoint: "/v1/chat/completions",
				Status: tc.status, RunID: "run-cancel", PhotonState: store.PhotonStatePending,
			}); err != nil {
				t.Fatalf("RecordGatewayUsage: %v", err)
			}
			gw.photon.Track(RequestLogEntry{
				ID: "req-cancel", APIKeyID: "key-cancel", AccountID: account.ID,
				RunID: "run-cancel", SessionID: "session-cancel", CallID: "call-cancel", Status: tc.status,
			})

			deadline := time.Now().Add(5 * time.Second)
			for {
				mu.Lock()
				got := status
				mu.Unlock()
				if got != "" {
					if got != tc.want {
						t.Fatalf("finish status = %q, want %q", got, tc.want)
					}
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("rounds/finish never called for status %d", tc.status)
				}
				time.Sleep(50 * time.Millisecond)
			}
		})
	}
}
