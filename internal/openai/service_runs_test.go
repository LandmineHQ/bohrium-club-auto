package openai_test

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/chromehttp"
	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/openai"
	"bohrium-club-auto/internal/store"
)

type capturedServiceExec struct {
	Path      string
	Token     string
	SessionID string
	RunID     string
	CallID    string
}

func decodeAnyServiceExec(t *testing.T, r *http.Request) capturedServiceExec {
	t.Helper()
	out := capturedServiceExec{
		Path:  r.URL.Path,
		Token: strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "),
	}
	if rawHdr := strings.TrimSpace(r.Header.Get("x-scix-service-execution")); rawHdr != "" {
		raw, err := base64.RawURLEncoding.DecodeString(rawHdr)
		if err != nil {
			t.Fatalf("decode x-scix-service-execution: %v", err)
		}
		var m map[string]string
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal x-scix-service-execution: %v", err)
		}
		out.SessionID = m["sessionId"]
		out.RunID = m["rootRunId"]
		out.CallID = m["toolCallId"]
		return out
	}
	if p, ok := bohrium.ParseSciXExecutionHeader(r.Header.Get(bohrium.SciXExecutionHeader)); ok {
		out.SessionID = p.SessionID
		out.RunID = p.RootRunID
		out.CallID = p.CallID
	}
	return out
}

func waitForCondition(t *testing.T, msg string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(asyncSettleBudget)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal(msg)
}

// setupServiceRunEnv builds a full gateway + store + upstream mock where every
// endpoint (including /rounds/finish and /billing/sessions) reaches handler.
func setupServiceRunEnv(t *testing.T, mutate func(*config.Config), handler http.HandlerFunc) (*openai.Gateway, *httptest.Server, *store.Store, string) {
	t.Helper()
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/scix-local-traces"):
			_, _ = io.WriteString(w, `{}`)
		case strings.Contains(r.URL.Path, "/scix-local-mirror/"):
			_, _ = io.WriteString(w, `{"ok":true}`)
		case r.URL.Path == "/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"dsflash-high","name":"DeepSeek-V4.1-Flash","api":"chat_completions","context_window":1000000,"max_output_tokens":384000,"input":["text"],"owned_by":"sigma"}]}`)
		case r.URL.Path == "/billing/preflight":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"allowed":true}`)
		default:
			handler(w, r)
		}
	}))
	t.Cleanup(upSrv.Close)

	tmpDir := t.TempDir()
	apiKey := "sk-brm-service-run-test-key"
	t.Setenv("BOHRIUM_DATA_DIR", tmpDir)
	t.Setenv("BOHRIUM_GATEWAY_ENABLED", "true")
	t.Setenv("BOHRIUM_GATEWAY_SESSION_MIRROR", "false")
	t.Setenv("BOHRIUM_GATEWAY_OTLP_TRACES", "false")
	t.Setenv("BOHRIUM_GATEWAY_SESSION_TITLE", "false")
	t.Setenv("BOHRIUM_API_KEYS", apiKey)

	cfgMgr, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if mutate != nil {
		if _, err := cfgMgr.Update(func(c *config.Config) error {
			mutate(c)
			return nil
		}); err != nil {
			t.Fatalf("config.Update: %v", err)
		}
	}
	st, err := store.Open(tmpDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	acc, _, err := st.UpsertAccountFromAuth(store.AuthState{
		Token:     "fake-brm-jwt-token",
		UserID:    100001,
		Nickname:  "Primary",
		ExpiresAt: time.Now().Add(24 * time.Hour),
	}, "Primary")
	if err != nil {
		t.Fatalf("UpsertAccountFromAuth: %v", err)
	}
	if err := st.SetPoolMembership([]string{acc.ID}); err != nil {
		t.Fatalf("SetPoolMembership: %v", err)
	}
	if err := st.UpdateAccountBalance(acc.ID, 5000, 0, 0); err != nil {
		t.Fatalf("UpdateAccountBalance: %v", err)
	}

	httpCli, err := chromehttp.New(chromehttp.Options{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("chromehttp.New: %v", err)
	}
	mgr := bohrium.NewManager(httpCli, cfgMgr, st)
	mgr.SetEndpoints(bohrium.Endpoints{
		WWWBase:      upSrv.URL,
		SigmaLLMBase: upSrv.URL,
		AgentBase:    upSrv.URL,
	})
	gw := openai.NewGateway(cfgMgr, mgr)
	t.Cleanup(gw.Close)
	gwSrv := httptest.NewServer(gw.Handler())
	t.Cleanup(gwSrv.Close)
	return gw, gwSrv, st, apiKey
}

func TestServiceBucketGroupsMixedSearchAndImageWithDebouncedSettlement(t *testing.T) {
	var (
		mu         sync.Mutex
		calls      []capturedServiceExec
		finishes   []map[string]any
		finishedCh = make(chan map[string]any, 4)
		settled    atomic.Bool
		pricedStep atomic.Int32
	)
	gw, srv, st, key := setupServiceRunEnv(t, nil, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/rounds/finish"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			finishes = append(finishes, body)
			mu.Unlock()
			settled.Store(true)
			finishedCh <- body
			_, _ = io.WriteString(w, `{"accepted":true}`)
		case strings.HasSuffix(r.URL.Path, "/billing/sessions"):
			ids := strings.Split(r.URL.Query().Get("rootRunIds"), ",")
			rounds := make([]map[string]any, 0, len(ids))
			for _, id := range ids {
				if id == "" {
					continue
				}
				if settled.Load() {
					rounds = append(rounds, map[string]any{
						"rootRunId": id, "sceneType": 12, "orderState": "finished",
						"actualAmount": 16, "amount": map[string]any{"status": 2, "totalAmount": 16},
						"calls": []map[string]any{{"exactAmount": "15.25"}},
					})
				} else {
					price := "0.25"
					if pricedStep.Load() >= 3 {
						price = "15.25"
					}
					rounds = append(rounds, map[string]any{
						"rootRunId": id, "sceneType": 12, "orderState": "open",
						"amount": map[string]any{"status": 1, "totalAmount": 0},
						"calls":  []map[string]any{{"exactAmount": price}},
					})
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"rounds": rounds})
		case strings.Contains(r.URL.Path, "/scix/search/"):
			mu.Lock()
			calls = append(calls, decodeAnyServiceExec(t, r))
			mu.Unlock()
			pricedStep.Add(1)
			_, _ = io.WriteString(w, `{"search_result":[{"link":"https://example.org/a","title":"A","content":"Body"}]}`)
		case r.URL.Path == "/images/generations" || r.URL.Path == "/images/edits":
			mu.Lock()
			calls = append(calls, decodeAnyServiceExec(t, r))
			mu.Unlock()
			pricedStep.Add(1)
			_, _ = io.WriteString(w, `{"data":[{"b64_json":"`+testGeneratedPNG+`"}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	gw.SetServiceRunTimings(1200*time.Millisecond, 6*time.Second)

	for _, req := range []struct {
		path string
		body string
	}{
		{"/v1/tools/search", `{"query":"quantum computing"}`},
		{"/v1/tools/search", `{"query":"density functional theory"}`},
		{"/v1/images/generations", `{"prompt":"diagram of a lattice"}`},
		{"/v1/images/edits", `{"prompt":"make background dark","images":[{"image_url":"data:image/png;base64,` + testGeneratedPNG + `"}]}`},
	} {
		resp, raw := postNative(t, srv.URL, req.path, key, req.body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s returned %d: %s", req.path, resp.StatusCode, raw)
		}
	}

	// All 4 mixed service calls must share one sessionId and one rootRunId.
	mu.Lock()
	gotCalls := append([]capturedServiceExec(nil), calls...)
	earlyFinishes := len(finishes)
	mu.Unlock()
	if len(gotCalls) != 4 {
		t.Fatalf("captured %d upstream service calls, want 4", len(gotCalls))
	}
	if earlyFinishes != 0 {
		t.Fatalf("rounds/finish fired %d times during active debounce window, want 0", earlyFinishes)
	}
	runID := gotCalls[0].RunID
	sessionID := gotCalls[0].SessionID
	for i, c := range gotCalls {
		if c.RunID != runID || c.SessionID != sessionID || c.RunID == "" || c.SessionID == "" {
			t.Fatalf("call %d diverged: got (%s, %s), want (%s, %s)", i, c.SessionID, c.RunID, sessionID, runID)
		}
	}

	// Standalone service buckets must not pollute 7-day chat session_bindings.
	if bindings, err := st.ListSessionBindings(time.Now().UTC(), 20); err != nil || len(bindings) != 0 {
		t.Fatalf("service calls created unexpected session_bindings: %+v (err=%v)", bindings, err)
	}

	// While open, priced-only polling updates the key's photon usage for admission.
	waitForCondition(t, "priced estimate did not update before debounce flush", func() bool {
		used, err := st.GatewayKeyPhotonUsageForAdmission("env-1")
		return err == nil && used >= 15.25
	})

	// Once the debounce elapses, rounds/finish fires exactly once and the final
	// settled integer replaces the priced estimate without double-counting.
	select {
	case body := <-finishedCh:
		if body["rootRunId"] != runID || body["sessionId"] != sessionID || body["status"] != "completed" {
			t.Fatalf("unexpected finish payload: %v", body)
		}
	case <-time.After(asyncSettleBudget):
		t.Fatal("debounced service bucket never flushed")
	}

	waitForCondition(t, "settled integer cost was not persisted", func() bool {
		used, err := st.GatewayKeyPhotonUsageForAdmission("env-1")
		return err == nil && used == 16
	})

	logs := st.RecentGatewayUsage(10)
	if len(logs) != 4 {
		t.Fatalf("expected 4 usage rows, got %d", len(logs))
	}
	settledRows, sharedRows := 0, 0
	for _, row := range logs {
		if row.RunID != runID {
			t.Fatalf("row %s has runId %q, want %q", row.ID, row.RunID, runID)
		}
		switch row.PhotonState {
		case store.PhotonStateSettled:
			settledRows++
			if row.PhotonCost != 16 {
				t.Fatalf("owner row cost = %v, want 16", row.PhotonCost)
			}
		case store.PhotonStateShared:
			sharedRows++
			if row.PhotonCost != 0 {
				t.Fatalf("shared row cost = %v, want 0", row.PhotonCost)
			}
		default:
			t.Fatalf("unexpected photon state %q on row %+v", row.PhotonState, row)
		}
	}
	if settledRows != 1 || sharedRows != 3 {
		t.Fatalf("settledRows=%d sharedRows=%d, want 1 and 3", settledRows, sharedRows)
	}
	mu.Lock()
	totalFinishes := len(finishes)
	mu.Unlock()
	if totalFinishes != 1 {
		t.Fatalf("rounds/finish called %d times, want exactly 1", totalFinishes)
	}
}

func TestServiceBucketSlidingDebounceAndHardMaxAgeCap(t *testing.T) {
	var (
		mu         sync.Mutex
		runIDs     []string
		finishedCh = make(chan string, 4)
	)
	gw, srv, _, key := setupServiceRunEnv(t, nil, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/rounds/finish"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if id, _ := body["rootRunId"].(string); id != "" {
				finishedCh <- id
			}
			_, _ = io.WriteString(w, `{"accepted":true}`)
		case strings.HasSuffix(r.URL.Path, "/billing/sessions"):
			_, _ = io.WriteString(w, `{"rounds":[]}`)
		case strings.Contains(r.URL.Path, "/scix/search/"):
			exec := decodeAnyServiceExec(t, r)
			mu.Lock()
			runIDs = append(runIDs, exec.RunID)
			mu.Unlock()
			_, _ = io.WriteString(w, `{"search_result":[]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	// Idle window 900ms, hard cap 2s (load-tolerant margins for CI runners).
	gw.SetServiceRunTimings(900*time.Millisecond, 2*time.Second)

	postSearch := func(q string) {
		t.Helper()
		resp, raw := postNative(t, srv.URL, "/v1/tools/search", key, `{"query":"`+q+`"}`)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("search %q status %d: %s", q, resp.StatusCode, raw)
		}
	}

	postSearch("q1")
	time.Sleep(550 * time.Millisecond)
	postSearch("q2") // slides idle timer past original 900ms
	time.Sleep(550 * time.Millisecond)
	postSearch("q3") // past initial 900ms idle (1.1s+), still well under 2s hard cap

	mu.Lock()
	if len(runIDs) != 3 || runIDs[0] != runIDs[1] || runIDs[0] != runIDs[2] {
		t.Fatalf("sliding window split bucket early: %v", runIDs)
	}
	firstRun := runIDs[0]
	mu.Unlock()

	// Wait past the 800ms hard cap; run1 must settle and the next call must roll over.
	select {
	case closedRun := <-finishedCh:
		if closedRun != firstRun {
			t.Fatalf("settled run %q, want %q", closedRun, firstRun)
		}
	case <-time.After(asyncSettleBudget):
		t.Fatal("hard max age did not flush first bucket")
	}

	postSearch("q4")
	mu.Lock()
	secondRun := runIDs[len(runIDs)-1]
	mu.Unlock()
	if secondRun == firstRun {
		t.Fatalf("call after hard max age reused expired run %q", firstRun)
	}
}

func TestServiceBucketIsolatesAPIKeys(t *testing.T) {
	var (
		mu     sync.Mutex
		runIDs []string
	)
	gw, srv, _, keyA := setupServiceRunEnv(t, func(c *config.Config) {
		c.Gateway.APIKeys = append(c.Gateway.APIKeys, config.APIKey{
			ID: "key-b", Name: "Key B", Key: "sk-brm-key-b-test", Enabled: true,
		})
	}, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/rounds/finish"):
			_, _ = io.WriteString(w, `{"accepted":true}`)
		case strings.HasSuffix(r.URL.Path, "/billing/sessions"):
			_, _ = io.WriteString(w, `{"rounds":[]}`)
		case strings.Contains(r.URL.Path, "/scix/search/"):
			exec := decodeAnyServiceExec(t, r)
			mu.Lock()
			runIDs = append(runIDs, exec.RunID)
			mu.Unlock()
			_, _ = io.WriteString(w, `{"search_result":[]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	gw.SetServiceRunTimings(5*time.Minute, 10*time.Minute)

	respA, rawA := postNative(t, srv.URL, "/v1/tools/search", keyA, `{"query":"alpha"}`)
	if respA.StatusCode != http.StatusOK {
		t.Fatalf("keyA search: %d %s", respA.StatusCode, rawA)
	}
	respB, rawB := postNative(t, srv.URL, "/v1/tools/search", "sk-brm-key-b-test", `{"query":"beta"}`)
	if respB.StatusCode != http.StatusOK {
		t.Fatalf("keyB search: %d %s", respB.StatusCode, rawB)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(runIDs) != 2 || runIDs[0] == runIDs[1] {
		t.Fatalf("distinct API keys shared a service run: %v", runIDs)
	}
}

func TestNativeServiceAttachesToOpenChatToolRound(t *testing.T) {
	var (
		mu          sync.Mutex
		chatCalls   atomic.Int32
		svcCalls    []capturedServiceExec
		finishes    []map[string]any
		finishedCh  = make(chan map[string]any, 4)
		chatRunID   string
		chatSessID  string
		settledRuns = make(map[string]bool)
	)
	gw, srv, st, key := setupServiceRunEnv(t, nil, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/rounds/finish"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			finishes = append(finishes, body)
			if id, _ := body["rootRunId"].(string); id != "" {
				settledRuns[id] = true
			}
			mu.Unlock()
			finishedCh <- body
			_, _ = io.WriteString(w, `{"accepted":true}`)
		case strings.HasSuffix(r.URL.Path, "/billing/sessions"):
			ids := strings.Split(r.URL.Query().Get("rootRunIds"), ",")
			rounds := make([]map[string]any, 0, len(ids))
			mu.Lock()
			for _, id := range ids {
				if id == "" {
					continue
				}
				if settledRuns[id] {
					rounds = append(rounds, map[string]any{
						"rootRunId": id, "sceneType": 12, "orderState": "finished",
						"actualAmount": 11, "amount": map[string]any{"status": 2, "totalAmount": 11},
					})
				} else {
					rounds = append(rounds, map[string]any{
						"rootRunId": id, "sceneType": 12, "orderState": "open",
						"calls": []map[string]any{{"exactAmount": "8.5"}},
					})
				}
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"rounds": rounds})
		case r.URL.Path == "/chat/completions":
			exec := decodeAnyServiceExec(t, r)
			w.Header().Set("Content-Type", "text/event-stream")
			if chatCalls.Add(1) == 1 {
				mu.Lock()
				chatRunID = exec.RunID
				chatSessID = exec.SessionID
				mu.Unlock()
				_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Searching\",\"tool_calls\":[{\"index\":0,\"id\":\"call_mcp_1\",\"type\":\"function\",\"function\":{\"name\":\"search_web\",\"arguments\":\"{\\\"query\\\":\\\"test\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
				return
			}
			_, _ = io.WriteString(w, "data: {\"id\":\"c2\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"All done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		case strings.Contains(r.URL.Path, "/scix/search/"):
			mu.Lock()
			svcCalls = append(svcCalls, decodeAnyServiceExec(t, r))
			mu.Unlock()
			_, _ = io.WriteString(w, `{"search_result":[{"link":"https://example.org/x","title":"X","content":"Y"}]}`)
		case r.URL.Path == "/images/generations":
			mu.Lock()
			svcCalls = append(svcCalls, decodeAnyServiceExec(t, r))
			mu.Unlock()
			_, _ = io.WriteString(w, `{"data":[{"b64_json":"`+testGeneratedPNG+`"}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	gw.SetServiceRunTimings(80*time.Millisecond, time.Second)

	// Turn 1: chat emits a tool call and leaves its round open.
	chatReq1 := `{"model":"dsflash-high","stream":false,"tools":[{"type":"function","function":{"name":"search_web","parameters":{"type":"object"}}}],"messages":[{"role":"user","content":"Search and draw"}]}`
	resp, raw := postNative(t, srv.URL, "/v1/chat/completions", key, chatReq1)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("chat turn 1: %d %s", resp.StatusCode, raw)
	}

	// External MCP calls without x-session-id attach directly to the open Chat run.
	if resp, raw := postNative(t, srv.URL, "/v1/tools/search", key, `{"query":"test"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("attached search: %d %s", resp.StatusCode, raw)
	}
	if resp, raw := postNative(t, srv.URL, "/v1/images/generations", key, `{"prompt":"illustration"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("attached image: %d %s", resp.StatusCode, raw)
	}

	mu.Lock()
	gotSvc := append([]capturedServiceExec(nil), svcCalls...)
	wantRun, wantSess := chatRunID, chatSessID
	mu.Unlock()
	if len(gotSvc) != 2 {
		t.Fatalf("service calls = %d, want 2", len(gotSvc))
	}
	for i, sc := range gotSvc {
		if sc.RunID != wantRun || sc.SessionID != wantSess {
			t.Fatalf("service call %d did not attach to open chat run: got (%s, %s), want (%s, %s)", i, sc.SessionID, sc.RunID, wantSess, wantRun)
		}
	}
	if ids, err := st.ListServiceRunIDs(); err != nil || len(ids) != 0 {
		t.Fatalf("attached calls should not open standalone service buckets: %v (err=%v)", ids, err)
	}
	// Even after the standalone debounce interval, the open Chat round must NOT be
	// closed by the service bucket sweeper.
	time.Sleep(150 * time.Millisecond)
	mu.Lock()
	prematureFinishes := len(finishes)
	mu.Unlock()
	if prematureFinishes != 0 {
		t.Fatalf("open chat round finished prematurely (%d times) before continuation", prematureFinishes)
	}

	// Turn 2: chat continuation answers the tool call and closes the shared round once.
	chatReq2 := `{"model":"dsflash-high","stream":false,"tools":[{"type":"function","function":{"name":"search_web","parameters":{"type":"object"}}}],"messages":[{"role":"user","content":"Search and draw"},{"role":"assistant","content":null,"tool_calls":[{"id":"call_mcp_1","type":"function","function":{"name":"search_web","arguments":"{\"query\":\"test\"}"}}]},{"role":"tool","tool_call_id":"call_mcp_1","content":"ok"}]}`
	if resp, raw := postNative(t, srv.URL, "/v1/chat/completions", key, chatReq2); resp.StatusCode != http.StatusOK {
		t.Fatalf("chat turn 2: %d %s", resp.StatusCode, raw)
	}
	select {
	case finish := <-finishedCh:
		if finish["rootRunId"] != wantRun || finish["status"] != "completed" {
			t.Fatalf("unexpected finish: %v", finish)
		}
	case <-time.After(asyncSettleBudget):
		t.Fatal("chat round never settled after continuation")
	}

	waitForCondition(t, "combined chat+service round never settled", func() bool {
		used, err := st.GatewayKeyPhotonUsageForAdmission("env-1")
		return err == nil && used == 11
	})
	mu.Lock()
	totalFinishes := len(finishes)
	mu.Unlock()
	if totalFinishes != 1 {
		t.Fatalf("rounds/finish count = %d, want 1", totalFinishes)
	}
}

func TestNativeServiceOpenChatAttachmentWaitsForInFlightBeforeFinish(t *testing.T) {
	var (
		chatCalls  atomic.Int32
		imgStarted = make(chan struct{}, 1)
		releaseImg = make(chan struct{})
		finishedCh = make(chan map[string]any, 4)
		mu         sync.Mutex
		chatRunID  string
		searchRun  string
	)
	gw, srv, _, key := setupServiceRunEnv(t, nil, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/rounds/finish"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			finishedCh <- body
			_, _ = io.WriteString(w, `{"accepted":true}`)
		case strings.HasSuffix(r.URL.Path, "/billing/sessions"):
			_, _ = io.WriteString(w, `{"rounds":[]}`)
		case r.URL.Path == "/chat/completions":
			exec := decodeAnyServiceExec(t, r)
			w.Header().Set("Content-Type", "text/event-stream")
			if chatCalls.Add(1) == 1 {
				mu.Lock()
				chatRunID = exec.RunID
				mu.Unlock()
				_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_slow_img\",\"type\":\"function\",\"function\":{\"name\":\"generate_image\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
				return
			}
			_, _ = io.WriteString(w, "data: {\"id\":\"c2\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		case r.URL.Path == "/images/generations":
			select {
			case imgStarted <- struct{}{}:
			default:
			}
			<-releaseImg
			_, _ = io.WriteString(w, `{"data":[{"b64_json":"`+testGeneratedPNG+`"}]}`)
		case strings.Contains(r.URL.Path, "/scix/search/"):
			exec := decodeAnyServiceExec(t, r)
			mu.Lock()
			searchRun = exec.RunID
			mu.Unlock()
			_, _ = io.WriteString(w, `{"search_result":[]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	gw.SetServiceRunTimings(5*time.Minute, 10*time.Minute)

	// Open a Chat tool round.
	chatReq1 := `{"model":"dsflash-high","stream":false,"tools":[{"type":"function","function":{"name":"generate_image","parameters":{"type":"object"}}}],"messages":[{"role":"user","content":"Draw something"}]}`
	if resp, raw := postNative(t, srv.URL, "/v1/chat/completions", key, chatReq1); resp.StatusCode != http.StatusOK {
		t.Fatalf("chat turn 1: %d %s", resp.StatusCode, raw)
	}

	// Start a slow image generation attached to the open Chat round.
	imgDone := make(chan int, 1)
	go func() {
		resp, _ := postNative(t, srv.URL, "/v1/images/generations", key, `{"prompt":"slow render"}`)
		imgDone <- resp.StatusCode
	}()
	select {
	case <-imgStarted:
	case <-time.After(asyncSettleBudget):
		t.Fatal("image generation did not start")
	}

	// While the attached image call is still in flight, Chat turn 2 completes.
	chatReq2 := `{"model":"dsflash-high","stream":false,"tools":[{"type":"function","function":{"name":"generate_image","parameters":{"type":"object"}}}],"messages":[{"role":"user","content":"Draw something"},{"role":"assistant","content":null,"tool_calls":[{"id":"call_slow_img","type":"function","function":{"name":"generate_image","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_slow_img","content":"started"}]}`
	if resp, raw := postNative(t, srv.URL, "/v1/chat/completions", key, chatReq2); resp.StatusCode != http.StatusOK {
		t.Fatalf("chat turn 2: %d %s", resp.StatusCode, raw)
	}

	// rounds/finish must wait for the in-flight image call before closing chatRunID.
	select {
	case premature := <-finishedCh:
		t.Fatalf("rounds/finish fired while attached image call was still in flight: %v", premature)
	case <-time.After(200 * time.Millisecond):
	}

	// A new search arriving while chatRunID is already closing must NOT attach to chatRunID.
	if resp, raw := postNative(t, srv.URL, "/v1/tools/search", key, `{"query":"after closing started"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("search while chat closing: %d %s", resp.StatusCode, raw)
	}
	mu.Lock()
	if searchRun == "" || searchRun == chatRunID {
		t.Fatalf("new search attached to already-closing chat run %q (got %q)", chatRunID, searchRun)
	}
	wantRun := chatRunID
	mu.Unlock()

	// Release the in-flight image call; rounds/finish should now complete promptly.
	close(releaseImg)
	if code := <-imgDone; code != http.StatusOK {
		t.Fatalf("slow image returned %d", code)
	}
	select {
	case body := <-finishedCh:
		if body["rootRunId"] != wantRun || body["status"] != "completed" {
			t.Fatalf("unexpected finish body: %v", body)
		}
	case <-time.After(asyncSettleBudget):
		t.Fatal("chat round did not finish after in-flight image completed")
	}
}

func TestServiceBucketFailoverRetiresBrokenAccountWithAccurateStatus(t *testing.T) {
	for _, tc := range []struct {
		name           string
		priorSuccess   bool
		wantStatus     string
		wantFailedCall bool
	}{
		{"prior success settles completed", true, "completed", false},
		{"zero success settles failed", false, "failed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				acc1Calls  atomic.Int32
				finishedCh = make(chan map[string]any, 4)
			)
			gw, srv, st, key := setupServiceRunEnv(t, nil, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/rounds/finish"):
					var body map[string]any
					_ = json.NewDecoder(r.Body).Decode(&body)
					finishedCh <- body
					_, _ = io.WriteString(w, `{"accepted":true}`)
				case strings.HasSuffix(r.URL.Path, "/billing/sessions"):
					_, _ = io.WriteString(w, `{"rounds":[]}`)
				case strings.Contains(r.URL.Path, "/scix/search/"):
					tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
					if tok == "fake-brm-jwt-token" {
						n := acc1Calls.Add(1)
						if tc.priorSuccess && n == 1 {
							_, _ = io.WriteString(w, `{"search_result":[]}`)
							return
						}
						w.WriteHeader(http.StatusPaymentRequired)
						_, _ = io.WriteString(w, `{"error":{"code":"insufficient_balance","message":"no photons"}}`)
						return
					}
					_, _ = io.WriteString(w, `{"search_result":[{"link":"https://example.org/ok","title":"OK","content":"ok"}]}`)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			})
			// Keep idle debounce long so only retirement triggers rounds/finish.
			gw.SetServiceRunTimings(10*time.Minute, 20*time.Minute)

			acc2, _, err := st.UpsertAccountFromAuth(store.AuthState{
				Token: "second-token", UserID: 200002, ExpiresAt: time.Now().Add(time.Hour),
			}, "Second")
			if err != nil {
				t.Fatal(err)
			}
			accounts, _ := st.ListAccounts()
			ids := make([]string, 0, len(accounts))
			for _, a := range accounts {
				ids = append(ids, a.ID)
			}
			if err := st.SetPoolMembership(ids); err != nil {
				t.Fatal(err)
			}
			for _, a := range accounts {
				if a.ID == acc2.ID {
					_ = st.UpdateAccountBalance(a.ID, 0, 0, 0)
				} else {
					_ = st.UpdateAccountBalance(a.ID, 10000, 0, 0)
				}
			}

			if tc.priorSuccess {
				if resp, raw := postNative(t, srv.URL, "/v1/tools/search", key, `{"query":"first"}`); resp.StatusCode != http.StatusOK {
					t.Fatalf("first search: %d %s", resp.StatusCode, raw)
				}
			}

			// Account 2 has balance 0 while Account 1 has 10000, so PickWeightedByBalance
			// deterministically picks Account 1 first and falls back to Account 2 after 402.
			resp, raw := postNative(t, srv.URL, "/v1/tools/search", key, `{"query":"failover"}`)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("failover search: %d %s", resp.StatusCode, raw)
			}

			select {
			case body := <-finishedCh:
				if body["status"] != tc.wantStatus {
					t.Fatalf("retired bucket status = %v, want %q (body=%v)", body["status"], tc.wantStatus, body)
				}
				fc, _ := body["failedCallId"].(string)
				if tc.wantFailedCall && fc == "" {
					t.Fatalf("expected non-empty failedCallId on failed retirement: %v", body)
				}
				if !tc.wantFailedCall && fc != "" {
					t.Fatalf("unexpected failedCallId %q on %q retirement", fc, tc.wantStatus)
				}
			case <-time.After(asyncSettleBudget):
				t.Fatal("retired broken-account bucket was not settled promptly")
			}
		})
	}
}

func TestServiceBucketSingleFailureDoesNotBreakHealthyBucket(t *testing.T) {
	var (
		mu         sync.Mutex
		calls      atomic.Int32
		runIDs     []string
		finishedCh = make(chan map[string]any, 4)
	)
	gw, srv, _, key := setupServiceRunEnv(t, nil, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/rounds/finish"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			finishedCh <- body
			_, _ = io.WriteString(w, `{"accepted":true}`)
		case strings.HasSuffix(r.URL.Path, "/billing/sessions"):
			_, _ = io.WriteString(w, `{"rounds":[]}`)
		case strings.Contains(r.URL.Path, "/scix/search/"):
			exec := decodeAnyServiceExec(t, r)
			mu.Lock()
			runIDs = append(runIDs, exec.RunID)
			mu.Unlock()
			n := calls.Add(1)
			if n == 2 || n == 3 {
				w.Header().Set("X-Search-Upstream", "1")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"code":"provider_bad_query","retryable":false,"message":"bad query"}}`)
				return
			}
			_, _ = io.WriteString(w, `{"search_result":[]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	gw.SetServiceRunTimings(800*time.Millisecond, 4*time.Second)

	if resp, raw := postNative(t, srv.URL, "/v1/tools/search", key, `{"query":"ok1"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("ok1: %d %s", resp.StatusCode, raw)
	}
	if resp, _ := postNative(t, srv.URL, "/v1/tools/search", key, `{"query":"bad"}`); resp.StatusCode == http.StatusOK {
		t.Fatal("expected failure on 2nd search")
	}
	if resp, raw := postNative(t, srv.URL, "/v1/tools/search", key, `{"query":"ok2"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("ok2: %d %s", resp.StatusCode, raw)
	}

	mu.Lock()
	if len(runIDs) < 3 {
		t.Fatalf("unexpected runIDs: %v", runIDs)
	}
	first := runIDs[0]
	for _, id := range runIDs {
		if id != first {
			t.Fatalf("non-account failure broke healthy bucket: %v", runIDs)
		}
	}
	mu.Unlock()

	select {
	case body := <-finishedCh:
		if body["rootRunId"] != first || body["status"] != "completed" {
			t.Fatalf("unexpected finish: %v", body)
		}
	case <-time.After(asyncSettleBudget):
		t.Fatal("bucket did not settle")
	}
}

func TestServiceBucketPersistsAcrossRestartAndResumesTiming(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("BOHRIUM_DATA_DIR", dataDir)
	t.Setenv("BOHRIUM_GATEWAY_ENABLED", "true")
	t.Setenv("BOHRIUM_GATEWAY_SESSION_MIRROR", "false")
	t.Setenv("BOHRIUM_GATEWAY_OTLP_TRACES", "false")
	t.Setenv("BOHRIUM_GATEWAY_SESSION_TITLE", "false")
	t.Setenv("BOHRIUM_API_KEYS", "sk-brm-restart-key")

	var (
		mu          sync.Mutex
		runIDs      []string
		finishes    []map[string]any
		finishedCh  = make(chan map[string]any, 4)
		settledRuns = make(map[string]bool)
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/rounds/finish"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			finishes = append(finishes, body)
			if id, _ := body["rootRunId"].(string); id != "" {
				settledRuns[id] = true
			}
			mu.Unlock()
			finishedCh <- body
			_, _ = io.WriteString(w, `{"accepted":true}`)
		case strings.HasSuffix(r.URL.Path, "/billing/sessions"):
			ids := strings.Split(r.URL.Query().Get("rootRunIds"), ",")
			rounds := make([]map[string]any, 0, len(ids))
			mu.Lock()
			for _, id := range ids {
				if settledRuns[id] {
					rounds = append(rounds, map[string]any{
						"rootRunId": id, "sceneType": 12, "orderState": "finished",
						"actualAmount": 5, "amount": map[string]any{"status": 2, "totalAmount": 5},
					})
				}
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"rounds": rounds})
		case strings.Contains(r.URL.Path, "/scix/search/"):
			exec := decodeAnyServiceExec(t, r)
			mu.Lock()
			runIDs = append(runIDs, exec.RunID)
			mu.Unlock()
			_, _ = io.WriteString(w, `{"search_result":[]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	openEnv := func() (*openai.Gateway, *httptest.Server, *store.Store) {
		cfg, err := config.Load()
		if err != nil {
			t.Fatalf("config.Load: %v", err)
		}
		st, err := store.Open(dataDir)
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		httpCli, err := chromehttp.New(chromehttp.Options{Timeout: 5 * time.Second})
		if err != nil {
			t.Fatalf("chromehttp.New: %v", err)
		}
		mgr := bohrium.NewManager(httpCli, cfg, st)
		mgr.SetEndpoints(bohrium.Endpoints{WWWBase: upstream.URL, SigmaLLMBase: upstream.URL, AgentBase: upstream.URL})
		gw := openai.NewGateway(cfg, mgr)
		srv := httptest.NewServer(gw.Handler())
		return gw, srv, st
	}

	// Boot 1: seed pooled account, make one search, then shut down cleanly.
	gw1, srv1, st1 := openEnv()
	acc, _, err := st1.UpsertAccountFromAuth(store.AuthState{
		Token: "restart-token", UserID: 300001, ExpiresAt: time.Now().Add(time.Hour),
	}, "RestartAcc")
	if err != nil {
		t.Fatal(err)
	}
	_ = st1.SetPoolMembership([]string{acc.ID})
	_ = st1.UpdateAccountBalance(acc.ID, 1000, 0, 0)

	gw1.SetServiceRunTimings(10*time.Minute, 2*time.Hour)
	if resp, raw := postNative(t, srv1.URL, "/v1/tools/search", "sk-brm-restart-key", `{"query":"before restart"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("before restart: %d %s", resp.StatusCode, raw)
	}
	srv1.Close()
	gw1.Close()
	_ = st1.Close()

	// Graceful close must keep the bucket persisted without calling rounds/finish.
	mu.Lock()
	if len(finishes) != 0 {
		t.Fatalf("graceful close flushed open service bucket prematurely: %v", finishes)
	}
	firstRun := runIDs[0]
	mu.Unlock()

	// Boot 2 (before flush_at): open bucket is reused seamlessly across restart.
	gw2, srv2, st2 := openEnv()
	gw2.SetServiceRunTimings(10*time.Minute, 2*time.Hour)
	if resp, raw := postNative(t, srv2.URL, "/v1/tools/search", "sk-brm-restart-key", `{"query":"after restart"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("after restart: %d %s", resp.StatusCode, raw)
	}
	mu.Lock()
	if len(runIDs) != 2 || runIDs[1] != firstRun {
		t.Fatalf("restart failed to reuse persisted bucket: %v", runIDs)
	}
	mu.Unlock()
	srv2.Close()
	gw2.Close()

	// Test real downtime expiry of an 'open' bucket: create a short-TTL bucket on
	// Boot 2b, shut down immediately while state='open', wait past flush_at while
	// stopped, then boot Boot 3 and verify ResumePending flushes and settles it.
	if err := st2.DeleteServiceRun(firstRun); err != nil {
		t.Fatal(err)
	}
	_ = st2.Close()

	gw2b, srv2b, st2b := openEnv()
	gw2b.SetServiceRunTimings(450*time.Millisecond, 2*time.Hour)
	if resp, raw := postNative(t, srv2b.URL, "/v1/tools/search", "sk-brm-restart-key", `{"query":"short ttl"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("short ttl search: %d %s", resp.StatusCode, raw)
	}
	mu.Lock()
	shortRun := runIDs[len(runIDs)-1]
	mu.Unlock()
	srv2b.Close()
	gw2b.Close()
	if openRun, ok, err := st2b.GetServiceRun(shortRun); err != nil || !ok || openRun.State != store.ServiceRunStateOpen {
		t.Fatalf("expected persisted open bucket across shutdown, got %+v ok=%v err=%v", openRun, ok, err)
	}
	_ = st2b.Close()
	time.Sleep(550 * time.Millisecond)

	// Boot 3 (after flush_at expired during downtime): ResumePending + initial
	// sweep transitions the expired open row to closing, finishes it, and settles.
	gw3, srv3, st3 := openEnv()
	defer func() {
		srv3.Close()
		gw3.Close()
		_ = st3.Close()
	}()

	select {
	case body := <-finishedCh:
		if body["rootRunId"] != shortRun || body["status"] != "completed" {
			t.Fatalf("post-restart flush body = %v, want run %q completed", body, shortRun)
		}
	case <-time.After(asyncSettleBudget):
		t.Fatal("expired open persisted bucket did not flush on restart")
	}

	waitForCondition(t, "post-restart bucket did not resolve settled cost", func() bool {
		used, err := st3.GatewayKeyPhotonUsageForAdmission("env-1")
		return err == nil && used == 5
	})
}

func TestServiceBucketConcurrentBurstSharesSingleRun(t *testing.T) {
	var (
		mu     sync.Mutex
		runIDs []string
	)
	gw, srv, _, key := setupServiceRunEnv(t, nil, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/rounds/finish"):
			_, _ = io.WriteString(w, `{"accepted":true}`)
		case strings.HasSuffix(r.URL.Path, "/billing/sessions"):
			_, _ = io.WriteString(w, `{"rounds":[]}`)
		case strings.Contains(r.URL.Path, "/scix/search/"):
			exec := decodeAnyServiceExec(t, r)
			mu.Lock()
			runIDs = append(runIDs, exec.RunID)
			mu.Unlock()
			time.Sleep(25 * time.Millisecond)
			_, _ = io.WriteString(w, `{"search_result":[]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	gw.SetServiceRunTimings(5*time.Minute, 10*time.Minute)

	const burst = 6
	var wg sync.WaitGroup
	errs := make(chan string, burst)
	for i := 0; i < burst; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, raw := postNative(t, srv.URL, "/v1/tools/search", key, `{"query":"parallel"}`)
			if resp.StatusCode != http.StatusOK {
				errs <- raw
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("parallel search failed: %s", e)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(runIDs) != burst {
		t.Fatalf("captured %d runs, want %d", len(runIDs), burst)
	}
	for i := 1; i < len(runIDs); i++ {
		if runIDs[i] != runIDs[0] {
			t.Fatalf("concurrent burst split across runs: %v", runIDs)
		}
	}
}

func TestNativeServiceOpenChatAttachmentPrefersMatchingSessionHeader(t *testing.T) {
	var (
		mu       sync.Mutex
		chatRuns = make(map[string]string)
		svcRun   string
		chatSeq  atomic.Int32
	)
	gw, srv, _, key := setupServiceRunEnv(t, nil, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/rounds/finish"):
			_, _ = io.WriteString(w, `{"accepted":true}`)
		case strings.HasSuffix(r.URL.Path, "/billing/sessions"):
			_, _ = io.WriteString(w, `{"rounds":[]}`)
		case r.URL.Path == "/chat/completions":
			exec := decodeAnyServiceExec(t, r)
			n := chatSeq.Add(1)
			mu.Lock()
			if n == 1 {
				chatRuns["sess-a"] = exec.RunID
			} else {
				chatRuns["sess-b"] = exec.RunID
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"c\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_hdr\",\"type\":\"function\",\"function\":{\"name\":\"search_web\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
		case strings.Contains(r.URL.Path, "/scix/search/"):
			exec := decodeAnyServiceExec(t, r)
			mu.Lock()
			svcRun = exec.RunID
			mu.Unlock()
			_, _ = io.WriteString(w, `{"search_result":[]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	gw.SetServiceRunTimings(5*time.Minute, 10*time.Minute)

	postWithSession := func(path, sessionID, body string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-session-id", sessionID)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s (%s) status %d: %s", path, sessionID, resp.StatusCode, raw)
		}
	}

	chatBody := `{"model":"dsflash-high","stream":false,"tools":[{"type":"function","function":{"name":"search_web","parameters":{"type":"object"}}}],"messages":[{"role":"user","content":"Find info"}]}`
	postWithSession("/v1/chat/completions", "sess-a", chatBody)
	time.Sleep(10 * time.Millisecond)
	postWithSession("/v1/chat/completions", "sess-b", chatBody)

	// Explicitly naming sess-a must attach to sess-a's open run, not newer sess-b.
	postWithSession("/v1/tools/search", "sess-a", `{"query":"session match"}`)

	mu.Lock()
	defer mu.Unlock()
	if svcRun == "" || svcRun != chatRuns["sess-a"] {
		t.Fatalf("search attached to %q, want sess-a run %q (sess-b=%q)", svcRun, chatRuns["sess-a"], chatRuns["sess-b"])
	}
}

func TestServiceBucketRetiresWhenUpstreamAlreadySettled(t *testing.T) {
	var (
		mu     sync.Mutex
		runIDs []string
	)
	gw, srv, st, key := setupServiceRunEnv(t, nil, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/rounds/finish"):
			_, _ = io.WriteString(w, `{"accepted":true}`)
		case strings.HasSuffix(r.URL.Path, "/billing/sessions"):
			ids := strings.Split(r.URL.Query().Get("rootRunIds"), ",")
			rounds := make([]map[string]any, 0, len(ids))
			for _, id := range ids {
				if id != "" {
					// Simulate upstream having already finalized the round early.
					rounds = append(rounds, map[string]any{
						"rootRunId": id, "sceneType": 12, "orderState": "finished",
						"actualAmount": 3, "amount": map[string]any{"status": 2, "totalAmount": 3},
					})
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"rounds": rounds})
		case strings.Contains(r.URL.Path, "/scix/search/"):
			exec := decodeAnyServiceExec(t, r)
			mu.Lock()
			runIDs = append(runIDs, exec.RunID)
			mu.Unlock()
			_, _ = io.WriteString(w, `{"search_result":[]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	gw.SetServiceRunTimings(10*time.Minute, 20*time.Minute)

	if resp, raw := postNative(t, srv.URL, "/v1/tools/search", key, `{"query":"first"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("first search: %d %s", resp.StatusCode, raw)
	}
	// Priced-only poll observes settled=true and must retire the open bucket so the
	// next call does not reuse an upstream-terminal runId.
	waitForCondition(t, "early-settled bucket was not retired", func() bool {
		ids, err := st.ListServiceRunIDs()
		return err == nil && len(ids) == 0
	})
	if resp, raw := postNative(t, srv.URL, "/v1/tools/search", key, `{"query":"second"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("second search: %d %s", resp.StatusCode, raw)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(runIDs) != 2 || runIDs[0] == runIDs[1] {
		t.Fatalf("second call reused already-settled run: %v", runIDs)
	}
}
