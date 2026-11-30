package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func adminCookie(t *testing.T, srv *Server, password string) *http.Cookie {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"password": password})
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin login failed: %d %s", rec.Code, rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("admin login returned no cookie")
	}
	return cookies[0]
}

func TestGatewayModelAliasAdminUpdate(t *testing.T) {
	srv, _, pw := setupTestServer(t)
	cookie := adminCookie(t, srv, pw)

	patch := func(body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPatch, "/api/gateway/models/dsflash-high", bytes.NewReader([]byte(body)))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		var payload map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &payload)
		return rec.Code, payload
	}

	// 1. An alias is persisted and reported back.
	code, payload := patch(`{"alias":"DeepSeek-V4.1-Flash"}`)
	if code != http.StatusOK {
		t.Fatalf("set alias = %d %+v", code, payload)
	}
	if payload["alias"] != "DeepSeek-V4.1-Flash" {
		t.Fatalf("response alias = %+v", payload["alias"])
	}
	aliases, _ := payload["modelAliases"].(map[string]any)
	if aliases["dsflash-high"] != "DeepSeek-V4.1-Flash" {
		t.Fatalf("modelAliases = %+v", payload["modelAliases"])
	}

	// 2. Status exposes the mapping to the console.
	statusReq := httptest.NewRequest(http.MethodGet, "/api/gateway/status", nil)
	statusReq.AddCookie(cookie)
	statusRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(statusRec, statusReq)
	if statusRec.Code != http.StatusOK {
		t.Fatalf("status = %d %s", statusRec.Code, statusRec.Body.String())
	}
	var status struct {
		Config struct {
			ModelAliases map[string]string `json:"modelAliases"`
		} `json:"config"`
	}
	if err := json.Unmarshal(statusRec.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if status.Config.ModelAliases["dsflash-high"] != "DeepSeek-V4.1-Flash" {
		t.Fatalf("status modelAliases = %+v", status.Config.ModelAliases)
	}

	// 3. Invalid aliases are rejected with actionable errors.
	for _, tc := range []struct {
		name string
		body string
	}{
		{"empty body", `{}`},
		{"same as model id", `{"alias":"DSFlash-High"}`},
		{"contains path separator", `{"alias":"deepseek/v4"}`},
		{"contains whitespace", `{"alias":"deepseek v4"}`},
		{"too long", `{"alias":"` + string(bytes.Repeat([]byte("a"), 65)) + `"}`},
	} {
		if code, payload := patch(tc.body); code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d %+v, want 400", tc.name, code, payload)
		}
	}

	// 4. An empty alias clears the mapping.
	code, payload = patch(`{"alias":""}`)
	if code != http.StatusOK {
		t.Fatalf("clear alias = %d %+v", code, payload)
	}
	if payload["alias"] != "" {
		t.Fatalf("cleared alias = %+v", payload["alias"])
	}
	if aliases, _ := payload["modelAliases"].(map[string]any); len(aliases) != 0 {
		t.Fatalf("modelAliases after clear = %+v", aliases)
	}

	// 5. The enable toggle keeps working through the same endpoint.
	code, payload = patch(`{"enabled":false}`)
	if code != http.StatusOK || payload["enabled"] != false {
		t.Fatalf("toggle enabled = %d %+v", code, payload)
	}
}

// TestGatewayModelAliasAdminResolvesPublishedID proves the endpoint accepts the identity
// the gateway publishes for a model, so a mapping and its toggle land on the same
// canonical settings key.
func TestGatewayModelAliasAdminResolvesPublishedID(t *testing.T) {
	srv, _, pw := setupTestServer(t)
	cookie := adminCookie(t, srv, pw)

	patchModel := func(modelID, body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPatch, "/api/gateway/models/"+modelID, bytes.NewReader([]byte(body)))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		var payload map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &payload)
		return rec.Code, payload
	}

	if code, payload := patchModel("dsflash-high", `{"alias":"flash-pub"}`); code != http.StatusOK {
		t.Fatalf("set alias = %d %+v", code, payload)
	}

	// Disabling through the published ID must store the canonical key.
	code, payload := patchModel("flash-pub", `{"enabled":false}`)
	if code != http.StatusOK {
		t.Fatalf("toggle by published id = %d %+v", code, payload)
	}
	if payload["modelId"] != "dsflash-high" {
		t.Fatalf("modelId = %v, want dsflash-high", payload["modelId"])
	}
	enabled, _ := payload["modelEnabled"].(map[string]any)
	if enabled["dsflash-high"] != false {
		t.Fatalf("modelEnabled = %+v, want dsflash-high=false", enabled)
	}
	if _, leaked := enabled["flash-pub"]; leaked {
		t.Fatalf("toggle keyed the published ID: %+v", enabled)
	}

	// Clearing through a `scix/`-prefixed ID in upper case must still clear it.
	req := httptest.NewRequest(http.MethodPatch, "/api/gateway/models/SCIX/dsflash-high", bytes.NewReader([]byte(`{"alias":""}`)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear with upper-case prefixed id = %d %s", rec.Code, rec.Body.String())
	}
	if got := srv.cfg.Get().Gateway.ModelAlias("dsflash-high"); got != "" {
		t.Fatalf("alias survived clear: %q", got)
	}
}

// TestGatewayModelAliasAdminRejectsDuplicateClaim proves two models cannot claim the same
// published ID, and that the loser of a race gets an explicit conflict instead of a 200
// that silently dropped the write.
func TestGatewayModelAliasAdminRejectsDuplicateClaim(t *testing.T) {
	srv, _, pw := setupTestServer(t)
	cookie := adminCookie(t, srv, pw)

	patchModel := func(modelID, body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPatch, "/api/gateway/models/"+modelID, bytes.NewReader([]byte(body)))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		var payload map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &payload)
		return rec.Code, payload
	}

	if code, payload := patchModel("dsflash-high", `{"alias":"shared-pub"}`); code != http.StatusOK {
		t.Fatalf("first claim = %d %+v", code, payload)
	}
	code, payload := patchModel("kimi-k3", `{"alias":"SHARED-PUB"}`)
	if code != http.StatusConflict {
		t.Fatalf("duplicate claim = %d %+v, want 409", code, payload)
	}
	if got := srv.cfg.Get().Gateway.ModelAlias("kimi-k3"); got != "" {
		t.Fatalf("conflicting claim was persisted: %q", got)
	}
	if got := srv.cfg.Get().Gateway.ModelAlias("dsflash-high"); got != "shared-pub" {
		t.Fatalf("original claim was disturbed: %q", got)
	}

	// An alias that normalizes to nothing is rejected instead of published unaddressable.
	if code, payload := patchModel("dsflash-high", `{"alias":"scix/"}`); code != http.StatusBadRequest {
		t.Fatalf("unresolvable alias = %d %+v, want 400", code, payload)
	}
}
