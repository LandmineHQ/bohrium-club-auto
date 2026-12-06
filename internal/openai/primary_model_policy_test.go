package openai

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/chromehttp"
	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/store"
)

type primaryPolicyHarness struct {
	gw      *Gateway
	srv     *httptest.Server
	store   *store.Store
	cfg     *config.Manager
	apiKey  string
	accA    store.Account
	accB    store.Account
	mu      sync.Mutex
	llmReqs         []capturedLLMCall
	mirrors         []string
	titles          int
	preflights      int
	finishes        []map[string]any
	traces          []bohrium.OTLPPacket
	fail402 map[string]bool
	emitToolCallFor map[string]bool
}

type capturedLLMCall struct {
	Path    string
	Body    map[string]any
	Exec    bohrium.SciXExecutionPayload
	Account string
}

func newPrimaryPolicyHarness(t *testing.T) *primaryPolicyHarness {
	t.Helper()
	h := &primaryPolicyHarness{
		apiKey:          "sk-brm-primary-policy",
		fail402:         map[string]bool{},
		emitToolCallFor: map[string]bool{},
	}

	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		switch {
		case r.URL.Path == "/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"object": "list",
				"data": [
					{"id":"dspro-high","name":"DeepSeek-V4-Pro","api":"chat_completions","context_window":1000000,"max_output_tokens":384000,"input":["text"],"reasoning_effort":"high","reasoning_efforts":["low","high","max"],"presentation":{"visible":true,"name":"DeepSeek-V4-Pro","default":true,"usageMultiplier":1}},
					{"id":"standard","name":"标准","api":"chat_completions","context_window":1000000,"max_output_tokens":384000,"input":["text"],"presentation":{"visible":false,"sortOrder":0}},
					{"id":"summary","name":"工具批次摘要","hidden":true,"context_window":128000,"max_output_tokens":512,"input":["text"],"presentation":{"visible":false,"sortOrder":0}},
					{"id":"custom-summary","name":"扩展摘要","context_window":128000,"max_output_tokens":512,"input":["text"]},
					{"id":"title","name":"标题","hidden":true,"context_window":128000,"max_output_tokens":256,"input":["text"],"presentation":{"visible":false,"sortOrder":0}},
					{"id":"vision","name":"读图","hidden":true,"context_window":1050000,"max_output_tokens":128000,"input":["text","image"],"reasoning_effort":"high","reasoning_efforts":["low","high"],"presentation":{"visible":false,"sortOrder":0}}
				],
				"image_describe": {"model":"vision","reasoning_effort":"low"},
				"session_purposes": {
					"session-title": {"model":"title"},
					"tool-batch-summary": {"model":"custom-summary"}
				}
			}`)
		case r.URL.Path == "/billing/preflight":
			h.mu.Lock()
			h.preflights++
			reject := h.fail402[auth]
			h.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if reject {
				w.WriteHeader(http.StatusPaymentRequired)
				_, _ = io.WriteString(w, `{"error":{"code":"insufficient_balance","message":"Insufficient balance"}}`)
				return
			}
			_, _ = io.WriteString(w, `{"allowed":true}`)
		case r.URL.Path == "/chat/completions" || r.URL.Path == "/responses":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			exec, _ := bohrium.ParseSciXExecutionHeader(r.Header.Get(bohrium.SciXExecutionHeader))
			modelID, _ := body["model"].(string)
			h.mu.Lock()
			if exec.Purpose == "session-title" && modelID == "title" && isGeneratedTitlePrompt(body) {
				h.titles++
			} else {
				h.llmReqs = append(h.llmReqs, capturedLLMCall{Path: r.URL.Path, Body: body, Exec: exec, Account: auth})
			}
			emitTool := h.emitToolCallFor[modelID]
			h.mu.Unlock()

			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			if r.URL.Path == "/chat/completions" {
				if emitTool {
					_, _ = io.WriteString(w, `data: {"id":"c_tc","object":"chat.completion.chunk","created":1700000000,"model":"`+modelID+`","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_ephem_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":12,"completion_tokens":5,"total_tokens":17}}`+"\n\n")
				} else {
					_, _ = io.WriteString(w, `data: {"id":"c_ok","object":"chat.completion.chunk","created":1700000000,"model":"`+modelID+`","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":4,"total_tokens":16}}`+"\n\n")
				}
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
				return
			}
			_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n")
			_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_ok\",\"object\":\"response\",\"model\":\""+modelID+"\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}],\"usage\":{\"input_tokens\":10,\"output_tokens\":3,\"total_tokens\":13}}}\n\n")
		case strings.Contains(r.URL.Path, "/api/v1/scix-local-mirror/"):
			h.mu.Lock()
			h.mirrors = append(h.mirrors, r.URL.Path)
			h.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"accepted":true}`)
		case r.URL.Path == "/bohrapi/v1/sigma-search/api/v1/scix/llm/rounds/finish":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			h.mu.Lock()
			h.finishes = append(h.finishes, body)
			h.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"accepted":true}`)
		case r.URL.Path == "/bohrapi/v1/sigma-search/api/v1/scix/llm/billing/sessions":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"rounds":[]}`)
		case r.URL.Path == "/api/v1/scix-local-traces":
			var pkt bohrium.OTLPPacket
			_ = json.NewDecoder(r.Body).Decode(&pkt)
			h.mu.Lock()
			h.traces = append(h.traces, pkt)
			h.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"accepted":true}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(upSrv.Close)

	tmp := t.TempDir()
	t.Setenv("BOHRIUM_DATA_DIR", tmp)
	t.Setenv("BOHRIUM_API_KEYS", h.apiKey)
	t.Setenv("BOHRIUM_ADMIN_PASSWORD", "testpass123")
	t.Setenv("BOHRIUM_GATEWAY_SCIMASTER_PROMPT", "true")
	t.Setenv("BOHRIUM_GATEWAY_SESSION_MIRROR", "true")
	t.Setenv("BOHRIUM_GATEWAY_SESSION_TITLE", "true")
	t.Setenv("BOHRIUM_GATEWAY_OTLP_TRACES", "true")

	cfgMgr, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if _, err := cfgMgr.Update(func(c *config.Config) error {
		if c.Gateway.ModelEnabled == nil {
			c.Gateway.ModelEnabled = map[string]bool{}
		}
		// Explicitly enable client-hidden "standard" to verify it stays non-primary.
		c.Gateway.ModelEnabled["standard"] = true
		return nil
	}); err != nil {
		t.Fatalf("cfg.Update: %v", err)
	}

	st, err := store.Open(tmp)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	accA, _, err := st.UpsertAccountFromAuth(store.AuthState{Token: "tok-a", UserID: 950001, Nickname: "AccA", ExpiresAt: time.Now().Add(24 * time.Hour)}, "AccA")
	if err != nil {
		t.Fatal(err)
	}
	accB, _, err := st.UpsertAccountFromAuth(store.AuthState{Token: "tok-b", UserID: 950002, Nickname: "AccB", ExpiresAt: time.Now().Add(24 * time.Hour)}, "AccB")
	if err != nil {
		t.Fatal(err)
	}
	_ = st.UpdateAccountBalance(accA.ID, 1000, 0, 0)
	_ = st.UpdateAccountBalance(accB.ID, 1000, 0, 0)
	_ = st.SetPoolMembership([]string{accA.ID, accB.ID})

	httpCli, err := chromehttp.New(chromehttp.Options{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	mgr := bohrium.NewManager(httpCli, cfgMgr, st)
	mgr.SetEndpoints(bohrium.Endpoints{AgentBase: upSrv.URL, WWWBase: upSrv.URL, SigmaLLMBase: upSrv.URL})
	gw := NewGateway(cfgMgr, mgr)
	t.Cleanup(gw.Close)
	mux := http.NewServeMux()
	gw.RegisterRoutes(mux)
	gwSrv := httptest.NewServer(mux)
	t.Cleanup(gwSrv.Close)

	h.gw = gw
	h.srv = gwSrv
	h.store = st
	h.cfg = cfgMgr
	h.accA = *accA
	h.accB = *accB
	return h
}

func isGeneratedTitlePrompt(body map[string]any) bool {
	if instr, _ := body["instructions"].(string); strings.Contains(instr, "Create a concise title") {
		return true
	}
	return false
}

func (h *primaryPolicyHarness) post(t *testing.T, path, body string, headers map[string]string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, h.srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+h.apiKey)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(raw)
}

func (h *primaryPolicyHarness) waitFinishesAndTraces(t *testing.T, wantFinishes, wantTraces int) {
	t.Helper()
	deadline := time.Now().Add(asyncSettleBudget)
	for {
		h.mu.Lock()
		nf, nt := len(h.finishes), len(h.traces)
		h.mu.Unlock()
		if nf >= wantFinishes && nt >= wantTraces {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for finishes=%d/%d traces=%d/%d", nf, wantFinishes, nt, wantTraces)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func spanAttrValue(span bohrium.OTLPSpan, key string) string {
	for _, attr := range span.Attributes {
		if attr.Key != key {
			continue
		}
		if attr.Value.StringValue != nil {
			return *attr.Value.StringValue
		}
		if attr.Value.IntValue != nil {
			return *attr.Value.IntValue
		}
	}
	return ""
}

func hasSciMasterInPayload(body map[string]any) bool {
	raw, _ := json.Marshal(body)
	return strings.Contains(string(raw), "You are SciMaster")
}

func TestNonPrimaryModelsSkipSciMasterSessionAndBindingsButSettleAndEmitLLMTrace(t *testing.T) {
	cases := []struct {
		name        string
		endpoint    string
		model       string
		wantPurpose string
	}{
		{"summary via chat", "/v1/chat/completions", "summary", "tool-batch-summary"},
		{"summary via responses", "/v1/responses", "summary", "tool-batch-summary"},
		{"catalog session-purpose model", "/v1/responses", "custom-summary", "tool-batch-summary"},
		{"title auxiliary", "/v1/responses", "title", "session-title"},
		{"vision auxiliary", "/v1/responses", "vision", "read_image"},
		{"client-hidden standard", "/v1/chat/completions", "standard", "agent"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newPrimaryPolicyHarness(t)
			var payload string
			if tc.endpoint == "/v1/chat/completions" {
				payload = `{"model":"` + tc.model + `","stream":false,"messages":[{"role":"user","content":"summarize tool outputs"}]}`
			} else {
				payload = `{"model":"` + tc.model + `","stream":false,"input":"summarize tool outputs"}`
			}
			resp, raw := h.post(t, tc.endpoint, payload, nil)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
			}
			if got := resp.Header.Get("X-Bohrium-Routing-Mode"); got != "ephemeral" {
				t.Fatalf("X-Bohrium-Routing-Mode = %q, want ephemeral", got)
			}
			h.waitFinishesAndTraces(t, 1, 1)

			// 1. No SciMaster prompt injected and correct execution purpose sent.
			h.mu.Lock()
			if len(h.llmReqs) != 1 {
				h.mu.Unlock()
				t.Fatalf("expected 1 LLM request, got %d", len(h.llmReqs))
			}
			llm := h.llmReqs[0]
			mirrors := append([]string(nil), h.mirrors...)
			titles := h.titles
			finishes := append([]map[string]any(nil), h.finishes...)
			traces := append([]bohrium.OTLPPacket(nil), h.traces...)
			h.mu.Unlock()

			if hasSciMasterInPayload(llm.Body) {
				t.Fatalf("model %q must not inject SciMaster prompt: %+v", tc.model, llm.Body)
			}
			if llm.Exec.Purpose != tc.wantPurpose {
				t.Fatalf("model %q purpose = %q, want %q", tc.model, llm.Exec.Purpose, tc.wantPurpose)
			}

			// 2. Zero mirror calls, zero title generation calls, zero SQLite bindings.
			if len(mirrors) != 0 {
				t.Fatalf("model %q must not mirror session, got %v", tc.model, mirrors)
			}
			if titles != 0 {
				t.Fatalf("model %q must not invoke GenerateSciXTitle, got %d", tc.model, titles)
			}
			bindings, err := h.store.ListSessionBindings(time.Now().UTC(), 50)
			if err != nil {
				t.Fatal(err)
			}
			if len(bindings) != 0 {
				t.Fatalf("model %q must not write session_bindings, got %+v", tc.model, bindings)
			}

			// 3. Usage row records SciMasterPrompt=false, ephemeral mode, empty session hash.
			recs := h.store.RecentGatewayUsage(5)
			if len(recs) != 1 {
				t.Fatalf("expected 1 usage record, got %d", len(recs))
			}
			if recs[0].SciMasterPrompt || recs[0].RoutingMode != "ephemeral" || recs[0].SessionHash != "" {
				t.Fatalf("unexpected usage row: sci=%v mode=%q hash=%q", recs[0].SciMasterPrompt, recs[0].RoutingMode, recs[0].SessionHash)
			}

			// 4. Standalone billing round still settled via rounds/finish.
			if len(finishes) != 1 || finishes[0]["rootRunId"] != llm.Exec.RootRunID || finishes[0]["status"] != "completed" {
				t.Fatalf("unexpected rounds/finish: %+v (want run %s)", finishes, llm.Exec.RootRunID)
			}

			// 5. OTLP trace emits a single LLM span ("chat <model>"), never the 3-span agent envelope.
			spans := traces[0].ResourceSpans[0].ScopeSpans[0].Spans
			if len(spans) != 1 {
				t.Fatalf("expected 1 single LLM span, got %d: %+v", len(spans), spans)
			}
			sp := spans[0]
			if sp.Name != "chat "+tc.model {
				t.Fatalf("span name = %q, want %q", sp.Name, "chat "+tc.model)
			}
			if got := spanAttrValue(sp, "openinference.span.kind"); got != "LLM" {
				t.Fatalf("openinference.span.kind = %q, want LLM", got)
			}
			if got := spanAttrValue(sp, "gen_ai.operation.name"); got != "chat" {
				t.Fatalf("gen_ai.operation.name = %q, want chat", got)
			}
			if got := spanAttrValue(sp, "gen_ai.request.model"); got != tc.model {
				t.Fatalf("gen_ai.request.model = %q, want %q", got, tc.model)
			}
			if got := spanAttrValue(sp, "scix.purpose"); got != tc.wantPurpose {
				t.Fatalf("scix.purpose = %q, want %q", got, tc.wantPurpose)
			}
		})
	}
}

func TestNonPrimaryModelWithSharedSessionIDDoesNotTouchPrimaryBindingOrMirror(t *testing.T) {
	h := newPrimaryPolicyHarness(t)
	hdr := map[string]string{"x-session-id": "shared-session-42"}

	// 1. Primary visible model binds session, injects SciMaster, generates title, mirrors session, and emits 3-span agent trace.
	r1, b1 := h.post(t, "/v1/chat/completions", `{"model":"dspro-high","stream":false,"messages":[{"role":"user","content":"hello primary"}]}`, hdr)
	if r1.StatusCode != http.StatusOK || r1.Header.Get("X-Bohrium-Routing-Mode") != "new_bind" {
		t.Fatalf("primary turn failed: %d mode=%q body=%s", r1.StatusCode, r1.Header.Get("X-Bohrium-Routing-Mode"), b1)
	}
	h.waitFinishesAndTraces(t, 1, 1)

	bindingsBefore, err := h.store.ListSessionBindings(time.Now().UTC(), 10)
	if err != nil || len(bindingsBefore) != 1 {
		t.Fatalf("expected 1 primary binding, got %+v err=%v", bindingsBefore, err)
	}
	primaryBinding := bindingsBefore[0]
	h.mu.Lock()
	primaryReq := h.llmReqs[0]
	mirrorsBefore := len(h.mirrors)
	titlesBefore := h.titles
	primarySpans := h.traces[0].ResourceSpans[0].ScopeSpans[0].Spans
	h.mu.Unlock()
	if !hasSciMasterInPayload(primaryReq.Body) {
		t.Fatalf("primary model dspro-high must inject SciMaster")
	}
	if mirrorsBefore == 0 || titlesBefore != 1 {
		t.Fatalf("expected primary model to mirror and generate title: mirrors=%d titles=%d", mirrorsBefore, titlesBefore)
	}
	if len(primarySpans) != 3 || primarySpans[0].Name != "enter_ai_application_system" {
		t.Fatalf("expected 3-span agent trace for primary model, got %+v", primarySpans)
	}

	// 2. Calling summary with the EXACT SAME x-session-id must stay detached and leave the binding untouched.
	r2, b2 := h.post(t, "/v1/chat/completions", `{"model":"summary","stream":false,"messages":[{"role":"user","content":"summarize tools"}]}`, hdr)
	if r2.StatusCode != http.StatusOK || r2.Header.Get("X-Bohrium-Routing-Mode") != "ephemeral" {
		t.Fatalf("summary turn failed: %d mode=%q body=%s", r2.StatusCode, r2.Header.Get("X-Bohrium-Routing-Mode"), b2)
	}
	h.waitFinishesAndTraces(t, 2, 2)

	bindingsAfter, err := h.store.ListSessionBindings(time.Now().UTC(), 10)
	if err != nil || len(bindingsAfter) != 1 {
		t.Fatalf("expected still 1 binding, got %+v err=%v", bindingsAfter, err)
	}
	if bindingsAfter[0].AccountID != primaryBinding.AccountID ||
		bindingsAfter[0].SciXSessionID != primaryBinding.SciXSessionID ||
		bindingsAfter[0].HitCount != primaryBinding.HitCount ||
		bindingsAfter[0].ModelHint != primaryBinding.ModelHint {
		t.Fatalf("summary mutated primary session binding: before=%+v after=%+v", primaryBinding, bindingsAfter[0])
	}

	h.mu.Lock()
	summaryReq := h.llmReqs[1]
	mirrorsAfter := len(h.mirrors)
	titlesAfter := h.titles
	summarySpans := h.traces[1].ResourceSpans[0].ScopeSpans[0].Spans
	h.mu.Unlock()
	if summaryReq.Exec.SessionID == primaryBinding.SciXSessionID {
		t.Fatalf("summary reused primary SciXSessionID %s instead of an ephemeral session", primaryBinding.SciXSessionID)
	}
	if mirrorsAfter != mirrorsBefore || titlesAfter != titlesBefore {
		t.Fatalf("summary triggered mirror/title: mirrors %d->%d titles %d->%d", mirrorsBefore, mirrorsAfter, titlesBefore, titlesAfter)
	}
	if len(summarySpans) != 1 || summarySpans[0].Name != "chat summary" {
		t.Fatalf("expected single LLM span for summary, got %+v", summarySpans)
	}
}

func TestDisabledSummaryFailureDoesNotMislabelSciMasterOrCreateBinding(t *testing.T) {
	h := newPrimaryPolicyHarness(t)
	if _, err := h.cfg.Update(func(c *config.Config) error {
		c.Gateway.ModelEnabled["summary"] = false
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ path, body string }{
		{"/v1/chat/completions", `{"model":"summary","stream":false,"messages":[{"role":"user","content":"hi"}]}`},
		{"/v1/responses", `{"model":"summary","stream":false,"input":"hi"}`},
	} {
		resp, raw := h.post(t, tc.path, tc.body, nil)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s: expected 403 model_disabled, got %d %s", tc.path, resp.StatusCode, raw)
		}
	}

	for _, rec := range h.store.RecentGatewayUsage(10) {
		if rec.SciMasterPrompt {
			t.Fatalf("failed summary request mislabeled SciMasterPrompt=true: %+v", rec)
		}
	}
	bindings, err := h.store.ListSessionBindings(time.Now().UTC(), 10)
	if err != nil || len(bindings) != 0 {
		t.Fatalf("rejected summary must not create bindings, got %+v err=%v", bindings, err)
	}
}

func TestNonPrimaryModelWithToolCallsSettlesImmediatelyAndFailoverStaysEphemeral(t *testing.T) {
	h := newPrimaryPolicyHarness(t)
	// Force weighted sampling to try AccA first so the 402 -> AccB failover is deterministic.
	_ = h.store.UpdateAccountBalance(h.accA.ID, 1000, 0, 0)
	_ = h.store.UpdateAccountBalance(h.accB.ID, 0, 0, 0)
	h.mu.Lock()
	h.emitToolCallFor["standard"] = true
	h.fail402["Bearer tok-a"] = true
	h.mu.Unlock()

	resp, raw := h.post(t, "/v1/chat/completions", `{"model":"standard","stream":false,"messages":[{"role":"user","content":"call lookup"}]}`, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected failover success, got %d %s", resp.StatusCode, raw)
	}
	if got := resp.Header.Get("X-Bohrium-Routing-Mode"); got != "ephemeral" {
		t.Fatalf("X-Bohrium-Routing-Mode = %q, want ephemeral", got)
	}
	// Even though the response carried tool_calls, the ephemeral run must settle immediately
	// instead of holding an unreachable open_runs slot.
	h.waitFinishesAndTraces(t, 1, 1)

	h.mu.Lock()
	preflights := h.preflights
	llmAcc := ""
	if len(h.llmReqs) > 0 {
		llmAcc = h.llmReqs[0].Account
	}
	h.mu.Unlock()
	if preflights != 2 || llmAcc != "Bearer tok-b" {
		t.Fatalf("expected deterministic 402 failover AccA->AccB, got preflights=%d account=%q", preflights, llmAcc)
	}

	bindings, err := h.store.ListSessionBindings(time.Now().UTC(), 10)
	if err != nil || len(bindings) != 0 {
		t.Fatalf("ephemeral failover must not write session_bindings, got %+v err=%v", bindings, err)
	}
}
