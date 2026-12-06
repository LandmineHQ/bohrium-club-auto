package openai_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/store"
)

func postNative(t *testing.T, base, path, key, body string) (*http.Response, string) {
	t.Helper()
	r, err := http.NewRequest(http.MethodPost, base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+key)
	r.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(raw)
}

func TestSearchEndpointContract(t *testing.T) {
	gw, srv, st, _, key, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bohrapi/v1/sigma-search/api/v1/scix/search/glm/api/paas/v4/web_search" {
			t.Errorf("unexpected route %s", r.URL.Path)
			w.WriteHeader(404)
			return
		}
		if r.Header.Get("Authorization") != "Bearer fake-brm-jwt-token" {
			t.Error("missing routed credentials")
		}
		if r.Header.Get(bohrium.SciXExecutionHeader) != "" || r.Header.Get(bohrium.SciXRuntimeHeader) != "" {
			t.Error("search must not inherit LLM headers")
		}
		raw, err := base64.RawURLEncoding.DecodeString(r.Header.Get("x-scix-service-execution"))
		if err != nil {
			t.Fatal(err)
		}
		var execution map[string]string
		if err := json.Unmarshal(raw, &execution); err != nil || len(execution) != 5 {
			t.Errorf("invalid service envelope: %s", raw)
		}
		for _, field := range []string{"rootSessionId", "sessionId", "rootRunId", "runId", "toolCallId"} {
			if execution[field] == "" {
				t.Errorf("missing %s", field)
			}
		}
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		if payload["search_query"] != "quantum" || payload["count"] != float64(10) {
			t.Errorf("bad upstream search body: %v", payload)
		}
		w.Header().Set("X-Service-Call-Id", "search-call-123")
		w.Header().Set("X-Request-Id", "search-request-123")
		_, _ = io.WriteString(w, `{"search_result":[{"link":"https://arxiv.org/abs/1234","title":"Paper","content":"A result","publish_date":"2026-11-26","icon":"https://arxiv.org/favicon.ico"}]}`)
	})
	resp, raw := postNative(t, srv.URL, "/v1/tools/search", key, `{"query":"quantum","count":2}`)
	if resp.StatusCode != 200 {
		t.Fatalf("search status %d: %s", resp.StatusCode, raw)
	}
	var out struct {
		Results []struct {
			RerankScore float64 `json:"rerank_score"`
			Title       string  `json:"title"`
			URL         string  `json:"url"`
			Snippet     string  `json:"snippet"`
			Summary     string  `json:"summary"`
			Content     string  `json:"content"`
			SiteName    *string `json:"site_name"`
			SiteIcon    *string `json:"site_icon"`
			Date        *string `json:"date"`
			Authority   int     `json:"authority"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Results) != 1 || out.Results[0].Title != "Paper" || out.Results[0].URL != "https://arxiv.org/abs/1234" || out.Results[0].Snippet != "A result" || out.Results[0].Content != "" || out.Results[0].SiteName == nil || *out.Results[0].SiteName != "arxiv.org" || out.Results[0].SiteIcon == nil || out.Results[0].Date == nil || *out.Results[0].Date != "2026-11-26T00:00:00Z" || out.Results[0].Authority != -1 {
		t.Fatalf("unexpected DeepSeek-compatible result: %s", raw)
	}
	if resp.Header.Get("X-Service-Call-Id") != "search-call-123" {
		t.Error("lost service call ID")
	}
	logs := st.RecentGatewayUsage(5)
	if len(logs) != 1 || logs[0].Endpoint != "/v1/tools/search" || logs[0].Model != "web-search" || logs[0].TotalTokens != 0 || logs[0].RunID == "" || logs[0].PhotonState == "" {
		t.Fatalf("missing service accounting: %+v", logs)
	}
	if gw.Stats().TotalRequests != 1 {
		t.Error("search was not included in gateway metrics")
	}
}

func TestSearchEndpointValidation(t *testing.T) {
	var calls atomic.Int32
	_, srv, _, _, key, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(500) })
	for _, body := range []string{`{}`, `null`, `[]`, `{"query":""}`, `{"query":"   "}`, `{"query":"a","count":0}`, `{"query":"a","count":51}`, `{"query":"a","count":1.5}`, `{"query":"a","localization":"not-an-ip"}`, `{"query":"a","ori_question":""}`, `{"query":"a","url":"http://example.com"}`, `{"query":"a"} {}`} {
		t.Run(body, func(t *testing.T) {
			resp, raw := postNative(t, srv.URL, "/v1/tools/search", key, body)
			if resp.StatusCode != 400 {
				t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
			}
		})
	}
	if calls.Load() != 0 {
		t.Fatalf("invalid requests reached upstream %d times", calls.Load())
	}
}

func TestNativeServiceQuotaPolicies(t *testing.T) {
	for _, path := range []string{"/v1/images/generations", "/v1/tools/search", "/v1/tools/fetch"} {
		for _, mode := range []string{"tokens", "photons"} {
			t.Run(path+mode, func(t *testing.T) {
				var calls atomic.Int32
				_, srv, st, _, key, _ := setupTestGatewayEnvWithPolicy(t, true, func(c *config.Config) {
					if mode == "tokens" {
						c.Gateway.APIKeys[0].TokenQuota = 100
					} else {
						c.Gateway.APIKeys[0].PhotonQuota = 1
					}
				}, func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(500) })
				if mode == "photons" {
					if err := st.RecordGatewayUsage(store.GatewayUsageRecord{ID: "quota-native", APIKeyID: "env-1", CreatedAt: time.Now().UTC(), RunID: "quota-native-run", Status: 200, PhotonState: store.PhotonStateSettled, PhotonCost: 1}); err != nil {
						t.Fatal(err)
					}
				}
				body := `{"prompt":"test"}`
				if path == "/v1/tools/search" {
					body = `{"query":"test"}`
				} else if path == "/v1/tools/fetch" {
					body = `{"url":"https://example.org"}`
				}
				resp, raw := postNative(t, srv.URL, path, key, body)
				status, code := 403, "quota_unit_not_supported"
				if mode == "photons" {
					status, code = 429, "photon_quota_exceeded"
				}
				if resp.StatusCode != status || !strings.Contains(raw, code) {
					t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
				}
				if calls.Load() != 0 {
					t.Error("quota rejection reached upstream")
				}
			})
		}
	}
}

func TestNativeServiceRateAndModelPolicies(t *testing.T) {
	_, srv, _, _, key, _ := setupTestGatewayEnvWithPolicy(t, true, func(c *config.Config) {
		c.Gateway.APIKeys[0].RateLimit = 1
		c.Gateway.APIKeys[0].RestrictModels = true
		c.Gateway.APIKeys[0].AllowedModels = []string{"paper-search"}
	}, nil)
	resp, raw := postNative(t, srv.URL, "/v1/tools/search", key, `{"query":"test"}`)
	if resp.StatusCode != 403 || !strings.Contains(raw, "model_not_allowed") {
		t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
	}
	resp, raw = postNative(t, srv.URL, "/v1/tools/search", key, `{"query":"test"}`)
	if resp.StatusCode != 429 || !strings.Contains(raw, "rate_limit_exceeded") {
		t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
	}
}

func TestImageServiceFailoverAndSanitizedErrors(t *testing.T) {
	var calls atomic.Int32
	_, srv, st, _, key, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/images/generations" {
			w.WriteHeader(404)
			return
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(402)
			_, _ = io.WriteString(w, `{"error":{"message":"insufficient_balance https://secret.upstream.local/token"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"data":[{"b64_json":"`+testGeneratedPNG+`"}]}`)
	})
	acc, _, err := st.UpsertAccountFromAuth(store.AuthState{Token: "second-token", UserID: 100002, ExpiresAt: time.Now().Add(time.Hour)}, "Second")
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
	if err := st.UpdateAccountBalance(acc.ID, 5000, 0, 0); err != nil {
		t.Fatal(err)
	}
	resp, raw := postNative(t, srv.URL, "/v1/images/generations", key, `{"prompt":"test"}`)
	if resp.StatusCode != 200 || calls.Load() != 2 {
		t.Fatalf("status=%d calls=%d body=%s", resp.StatusCode, calls.Load(), raw)
	}
	logs := st.RecentGatewayUsage(5)
	if len(logs) != 2 || logs[0].RunID == logs[1].RunID || logs[0].AccountID == logs[1].AccountID {
		t.Fatalf("attempts must have isolated billing identities: %+v", logs)
	}
}

func TestNativeImageRedirectRejected(t *testing.T) {
	var reached atomic.Int32
	_, srv, _, _, key, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/images/generations" {
			http.Redirect(w, r, "/forbidden-redirect-target", http.StatusTemporaryRedirect)
			return
		}
		reached.Add(1)
		_, _ = io.WriteString(w, `{"data":[{"b64_json":"`+testGeneratedPNG+`"}]}`)
	})
	resp, raw := postNative(t, srv.URL, "/v1/images/generations", key, `{"prompt":"test"}`)
	if resp.StatusCode != 502 || reached.Load() != 0 {
		t.Fatalf("redirect followed: status=%d reached=%d body=%s", resp.StatusCode, reached.Load(), raw)
	}
}

func TestSearchProviderQuotaDoesNotCoolAccount(t *testing.T) {
	var calls atomic.Int32
	_, srv, st, _, key, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("X-Search-Upstream", "1")
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = io.WriteString(w, `{"error":{"code":"insufficient_balance","message":"provider quota exhausted"}}`)
	})
	resp, raw := postNative(t, srv.URL, "/v1/tools/search", key, `{"query":"test"}`)
	if resp.StatusCode != http.StatusBadGateway || calls.Load() != 2 {
		t.Fatalf("provider failure was retried across providers unexpectedly: status=%d calls=%d body=%s", resp.StatusCode, calls.Load(), raw)
	}
	accounts, _ := st.ListAccounts()
	if len(accounts) != 1 || accounts[0].HealthStatus != "active" || !accounts[0].CooldownUntil.IsZero() {
		t.Fatalf("supplier quota changed account health: %+v", accounts)
	}
}

func TestNativeImageCancellationSettlesCancelled(t *testing.T) {
	started := make(chan struct{}, 1)
	finished := make(chan string, 1)
	billing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/rounds/finish") {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			status, _ := body["status"].(string)
			select {
			case finished <- status:
			default:
			}
			_, _ = io.WriteString(w, `{"accepted":true}`)
			return
		}
		_, _ = io.WriteString(w, `{"code":0,"data":{"rounds":[]}}`)
	}))
	defer billing.Close()
	release := make(chan struct{})
	gw, srv, st, mgr, key, _ := setupTestGatewayEnvWithPolicy(t, true, func(c *config.Config) {
		off := false
		c.Gateway.SessionMirror, c.Gateway.Traces = &off, &off
	}, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[`)
		w.(http.Flusher).Flush()
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	})
	gw.SetServiceRunTimings(80*time.Millisecond, time.Second)
	t.Cleanup(func() { close(release) })
	mgr.SetEndpoints(bohrium.Endpoints{WWWBase: billing.URL})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/images/generations", strings.NewReader(`{"prompt":"test"}`))
	r.Header.Set("Authorization", "Bearer "+key)
	done := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(r)
		if resp != nil {
			_ = resp.Body.Close()
		}
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(asyncSettleBudget):
		t.Fatal("upstream did not start")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(asyncSettleBudget):
		t.Fatal("client did not cancel")
	}
	select {
	case status := <-finished:
		if status != "cancelled" {
			t.Fatalf("finish status = %q", status)
		}
	case <-time.After(asyncSettleBudget):
		t.Fatal("cancelled run was not settled")
	}
	logs := st.RecentGatewayUsage(2)
	if len(logs) != 1 || logs[0].Status != 499 {
		t.Fatalf("cancelled body read not recorded as 499: %+v", logs)
	}
}

func TestNativeImageOwnsSettlementRun(t *testing.T) {
	finished := make(chan map[string]any, 1)
	billing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/rounds/finish") {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			select {
			case finished <- body:
			default:
			}
			_, _ = io.WriteString(w, `{"accepted":true}`)
			return
		}
		_, _ = io.WriteString(w, `{"code":0,"data":{"rounds":[]}}`)
	}))
	defer billing.Close()
	gw, srv, _, mgr, key, captured := setupTestGatewayEnvWithPolicy(t, true, func(c *config.Config) { off := false; c.Gateway.SessionMirror = &off; c.Gateway.Traces = &off }, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"data":[{"b64_json":"`+testGeneratedPNG+`"}]}`)
	})
	gw.SetServiceRunTimings(80*time.Millisecond, time.Second)
	mgr.SetEndpoints(bohrium.Endpoints{WWWBase: billing.URL})
	r, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/images/generations", strings.NewReader(`{"prompt":"test"}`))
	r.Header.Set("Authorization", "Bearer "+key)
	incoming := bohrium.SciXExecutionPayload{RunID: bohrium.NewCanonicalUUID(), RootRunID: bohrium.NewCanonicalUUID(), SessionID: bohrium.NewCanonicalUUID()}
	b, _ := json.Marshal(incoming)
	r.Header.Set(bohrium.SciXExecutionHeader, base64.RawURLEncoding.EncodeToString(b))
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	captured.mu.Lock()
	actual := captured.execPayload
	captured.mu.Unlock()
	if actual.RootRunID == incoming.RootRunID || actual.SessionID == incoming.SessionID {
		t.Error("standalone service adopted an untrusted chat run")
	}
	select {
	case body := <-finished:
		if body["rootRunId"] != actual.RootRunID {
			t.Fatalf("settled wrong run: %v expected %s", body, actual.RootRunID)
		}
	case <-time.After(asyncSettleBudget):
		t.Fatal("native image root run was not settled")
	}
}
