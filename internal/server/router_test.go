package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/store"
)

func TestChiRouterHeadAndAuthGate(t *testing.T) {
	srv, _, pw := setupTestServer(t)
	t.Cleanup(srv.Gateway().Close)

	h := srv.Handler()

	t.Run("public HEAD and GET healthz and SPA", func(t *testing.T) {
		headHealth := httptest.NewRequest(http.MethodHead, "/healthz", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, headHealth)
		if rec.Code != http.StatusOK {
			t.Fatalf("HEAD /healthz status = %d, want 200", rec.Code)
		}

		headRoot := httptest.NewRequest(http.MethodHead, "/", nil)
		recRoot := httptest.NewRecorder()
		h.ServeHTTP(recRoot, headRoot)
		if recRoot.Code != http.StatusOK {
			t.Fatalf("HEAD / status = %d, want 200", recRoot.Code)
		}
		if recRoot.Body.Len() != 0 {
			t.Fatalf("HEAD / returned unexpected body length %d", recRoot.Body.Len())
		}

		getRoot := httptest.NewRequest(http.MethodGet, "/", nil)
		recGetRoot := httptest.NewRecorder()
		h.ServeHTTP(recGetRoot, getRoot)
		if recGetRoot.Code != http.StatusOK || !strings.Contains(recGetRoot.Header().Get("Content-Type"), "text/html") {
			t.Fatalf("GET / unexpected response: code=%d ct=%q", recGetRoot.Code, recGetRoot.Header().Get("Content-Type"))
		}

		for _, method := range []string{http.MethodGet, http.MethodHead} {
			req := httptest.NewRequest(method, "/api/auth/status", nil)
			recAuth := httptest.NewRecorder()
			h.ServeHTTP(recAuth, req)
			if recAuth.Code != http.StatusOK {
				t.Fatalf("%s /api/auth/status status = %d, want 200", method, recAuth.Code)
			}
		}
	})

	t.Run("unmatched api path stays behind admin gate", func(t *testing.T) {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			req := httptest.NewRequest(method, "/api/unknown", nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("unauthenticated %s /api/unknown status = %d, want 401 (body=%s)", method, rec.Code, rec.Body.String())
			}
		}

		authReq := httptest.NewRequest(http.MethodGet, "/api/unknown", nil)
		authReq.Header.Set("X-Admin-Password", pw)
		authRec := httptest.NewRecorder()
		h.ServeHTTP(authRec, authReq)
		if authRec.Code != http.StatusNotFound {
			t.Fatalf("authenticated GET /api/unknown status = %d, want 404", authRec.Code)
		}
	})
}

func TestChiRouterEncodedModelIDAndAccountResolution(t *testing.T) {
	srv, st, pw := setupTestServer(t)
	t.Cleanup(srv.Gateway().Close)

	acc, _, err := st.UpsertAccountFromAuth(store.AuthState{
		Token:     "tok-router-test",
		UserID:    8801,
		OrgID:     8802,
		Nickname:  "RouterTester",
		ExpiresAt: time.Now().Add(24 * time.Hour),
	}, "RouterTester")
	if err != nil {
		t.Fatalf("UpsertAccountFromAuth: %v", err)
	}

	h := srv.Handler()

	// Percent-encoded slash in model ID must be unescaped before updating gateway settings.
	encReq := httptest.NewRequest(http.MethodPatch, "/api/gateway/models/scix%2Fdspro-high", strings.NewReader(`{"enabled":false}`))
	encReq.Header.Set("X-Admin-Password", pw)
	encReq.Header.Set("Content-Type", "application/json")
	encRec := httptest.NewRecorder()
	h.ServeHTTP(encRec, encReq)
	if encRec.Code != http.StatusOK {
		t.Fatalf("PATCH encoded model status = %d, body=%s", encRec.Code, encRec.Body.String())
	}
	var encResp map[string]any
	if err := json.Unmarshal(encRec.Body.Bytes(), &encResp); err != nil {
		t.Fatalf("decode PATCH response: %v", err)
	}
	if encResp["modelId"] != "dspro-high" {
		t.Fatalf("modelId = %v, want %q", encResp["modelId"], "dspro-high")
	}
	modelMap := srv.cfg.Get().Gateway.ModelEnabled
	if v, ok := modelMap["dspro-high"]; !ok || v {
		t.Fatalf("ModelEnabled[dspro-high] = (%v, %v), want (false, true)", v, ok)
	}
	if _, leaked := modelMap["scix%2fdspro-high"]; leaked {
		t.Fatalf("unexpected unescaped miss key stored in ModelEnabled: %+v", modelMap)
	}

	// Literal slash wildcard must also work cleanly.
	rawReq := httptest.NewRequest(http.MethodPatch, "/api/gateway/models/scix/dspro-high", strings.NewReader(`{"enabled":true}`))
	rawReq.Header.Set("X-Admin-Password", pw)
	rawReq.Header.Set("Content-Type", "application/json")
	rawRec := httptest.NewRecorder()
	h.ServeHTTP(rawRec, rawReq)
	if rawRec.Code != http.StatusOK || !srv.cfg.Get().Gateway.ModelEnabled["dspro-high"] {
		t.Fatalf("PATCH wildcard model failed: code=%d enabled=%v", rawRec.Code, srv.cfg.Get().Gateway.ModelEnabled["dspro-high"])
	}

	// Empty model ID returns 400.
	emptyReq := httptest.NewRequest(http.MethodPatch, "/api/gateway/models/", strings.NewReader(`{"enabled":false}`))
	emptyReq.Header.Set("X-Admin-Password", pw)
	emptyReq.Header.Set("Content-Type", "application/json")
	emptyRec := httptest.NewRecorder()
	h.ServeHTTP(emptyRec, emptyReq)
	if emptyRec.Code != http.StatusBadRequest {
		t.Fatalf("PATCH empty model status = %d, want 400", emptyRec.Code)
	}

	// Non-wildcard endpoints under /api/* must not accidentally pick up any chi "*" param.
	sessReq := httptest.NewRequest(http.MethodGet, "/api/bohrium/session", nil)
	sessReq.Header.Set("X-Admin-Password", pw)
	sessRec := httptest.NewRecorder()
	h.ServeHTTP(sessRec, sessReq)
	if sessRec.Code != http.StatusOK {
		t.Fatalf("GET /api/bohrium/session status = %d, body=%s", sessRec.Code, sessRec.Body.String())
	}
	var sessResp struct {
		AccountID string `json:"accountId"`
	}
	if err := json.Unmarshal(sessRec.Body.Bytes(), &sessResp); err != nil {
		t.Fatalf("decode session response: %v", err)
	}
	if sessResp.AccountID != acc.ID {
		t.Fatalf("resolved accountId = %q, want %q", sessResp.AccountID, acc.ID)
	}
}

func TestGatewayPlaygroundForwardsThroughChiRouter(t *testing.T) {
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/scix-local-traces"):
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{}`)
		case strings.Contains(r.URL.Path, "/scix-local-mirror/"):
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"ok":true}`)
		case r.URL.Path == "/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"object":"list",
				"data":[
					{"id":"dspro-high","name":"DeepSeek-V4-Pro","api":"chat_completions","context_window":128000,"max_output_tokens":32000,"input":["text"],"owned_by":"sigma","presentation":{"visible":true,"name":"DeepSeek-V4-Pro","default":true}},
					{"id":"resp-native","name":"Resp-Native","context_window":128000,"max_output_tokens":32000,"input":["text"],"owned_by":"sigma","presentation":{"visible":true,"name":"Resp-Native"}}
				]
			}`)
		case r.URL.Path == "/billing/preflight":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"allowed":true}`)
		case strings.HasSuffix(r.URL.Path, "/rounds/finish"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"accepted":true,"refund":{"status":"none"}}`)
		case strings.HasSuffix(r.URL.Path, "/billing/sessions"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"code":0,"data":{"rounds":[]}}`)
		case r.URL.Path == "/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl_pg_1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"playground chat ok\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl_pg_1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":3,\"total_tokens\":8}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case r.URL.Path == "/responses":
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_pg_1\"}}\n\n")
			_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"playground responses ok\"}\n\n")
			_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_pg_1\",\"object\":\"response\",\"status\":\"completed\",\"output\":[{\"id\":\"msg_pg_1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"playground responses ok\"}]}],\"usage\":{\"input_tokens\":5,\"output_tokens\":3,\"total_tokens\":8}}}\n\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(upSrv.Close)

	srv, st, pw := setupTestServer(t)
	// Registered after setupTestServer so Close runs before store and upstream server shutdown.
	t.Cleanup(srv.Gateway().Close)

	disabled := false
	_, err := srv.cfg.Update(func(c *config.Config) error {
		c.Gateway.SessionMirror = &disabled
		c.Gateway.SessionTitle = &disabled
		c.Gateway.Traces = &disabled
		return nil
	})
	if err != nil {
		t.Fatalf("cfg.Update: %v", err)
	}

	srv.mgr.SetEndpoints(bohrium.Endpoints{
		AgentBase:    upSrv.URL,
		SigmaLLMBase: upSrv.URL,
		WWWBase:      upSrv.URL,
	})

	acc, _, err := st.UpsertAccountFromAuth(store.AuthState{
		Token:     "tok-pg-1",
		UserID:    9901,
		OrgID:     9902,
		Nickname:  "PlaygroundUser",
		ExpiresAt: time.Now().Add(24 * time.Hour),
	}, "Playground")
	if err != nil {
		t.Fatalf("UpsertAccountFromAuth: %v", err)
	}
	_ = st.UpdateAccountBalance(acc.ID, 5000, 0, 1)
	if err := st.SetPoolMembership([]string{acc.ID}); err != nil {
		t.Fatalf("SetPoolMembership: %v", err)
	}

	h := srv.Handler()

	chatReq := httptest.NewRequest(http.MethodPost, "/api/gateway/playground", strings.NewReader(`{
		"endpoint": "chat",
		"model": "dspro-high",
		"prompt": "hello",
		"stream": false
	}`))
	chatReq.Header.Set("X-Admin-Password", pw)
	chatReq.Header.Set("Content-Type", "application/json")
	chatRec := httptest.NewRecorder()
	h.ServeHTTP(chatRec, chatReq)
	if chatRec.Code != http.StatusOK || !strings.Contains(chatRec.Body.String(), "playground chat ok") {
		t.Fatalf("playground chat failed: code=%d body=%s", chatRec.Code, chatRec.Body.String())
	}

	respReq := httptest.NewRequest(http.MethodPost, "/api/gateway/playground", strings.NewReader(`{
		"endpoint": "responses",
		"model": "resp-native",
		"prompt": "hello",
		"stream": false
	}`))
	respReq.Header.Set("X-Admin-Password", pw)
	respReq.Header.Set("Content-Type", "application/json")
	respRec := httptest.NewRecorder()
	h.ServeHTTP(respRec, respReq)
	if respRec.Code != http.StatusOK || !strings.Contains(respRec.Body.String(), "playground responses ok") {
		t.Fatalf("playground responses failed: code=%d body=%s", respRec.Code, respRec.Body.String())
	}
}
