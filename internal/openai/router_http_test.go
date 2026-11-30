package openai_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestV1RouterHTTPParity(t *testing.T) {
	_, gwMuxSrv, apiKey, _ := setupTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl_router_1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl_router_1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":1,\"total_tokens\":5}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	// Test direct chi Gateway.Handler() routing as well as http.ServeMux RegisterRoutes wiring.
	gw, _, _, _, key2, _ := setupTestGatewayEnv(t, true, nil)
	chiSrv := httptest.NewServer(gw.Handler())
	t.Cleanup(chiSrv.Close)

	doReq := func(baseURL, method, rawPath, authKey string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, baseURL+rawPath, nil)
		if err != nil {
			t.Fatalf("NewRequest(%s %s): %v", method, rawPath, err)
		}
		if authKey != "" {
			req.Header.Set("Authorization", "Bearer "+authKey)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do(%s %s): %v", method, rawPath, err)
		}
		return resp
	}

	t.Run("CORS OPTIONS and unknown route status codes", func(t *testing.T) {
		for _, path := range []string{"/v1/chat/completions", "/v1/models", "/v1/unknown", "/v1/", "/v1"} {
			resp := doReq(chiSrv.URL, http.MethodOptions, path, "")
			resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				t.Fatalf("OPTIONS %s status = %d, want 204", path, resp.StatusCode)
			}
			if resp.Header.Get("Access-Control-Allow-Origin") == "" {
				t.Fatalf("OPTIONS %s missing CORS header", path)
			}
		}

		unknownResp := doReq(chiSrv.URL, http.MethodGet, "/v1/unknown", "")
		unknownResp.Body.Close()
		if unknownResp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET /v1/unknown status = %d, want 404", unknownResp.StatusCode)
		}
		if unknownResp.Header.Get("Access-Control-Allow-Origin") == "" {
			t.Fatalf("GET /v1/unknown missing CORS header")
		}

		methodResp := doReq(chiSrv.URL, http.MethodDelete, "/v1/models", "")
		methodResp.Body.Close()
		if methodResp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("DELETE /v1/models status = %d, want 405", methodResp.StatusCode)
		}
		if methodResp.Header.Get("Access-Control-Allow-Origin") == "" {
			t.Fatalf("DELETE /v1/models missing CORS header")
		}
	})

	t.Run("HEAD parity and URL-encoded model lookup", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			baseURL string
			key     string
		}{
			{name: "chi", baseURL: chiSrv.URL, key: key2},
			{name: "mux", baseURL: gwMuxSrv.URL, key: apiKey},
		} {
			for _, path := range []string{"/v1/models", "/v1/user/balance"} {
				resp := doReq(tc.baseURL, http.MethodHead, path, tc.key)
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("[%s] HEAD %s status = %d, want 200", tc.name, path, resp.StatusCode)
				}
			}

			for _, path := range []string{"/v1/models/scix%2Fdspro-high", "/v1/models/scix/dspro-high"} {
				resp := doReq(tc.baseURL, http.MethodGet, path, tc.key)
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("[%s] GET %s status = %d, body=%s", tc.name, path, resp.StatusCode, string(body))
				}
				var m struct {
					ID string `json:"id"`
				}
				if err := json.Unmarshal(body, &m); err != nil || m.ID != "dspro-high" {
					t.Fatalf("[%s] GET %s decoded id=%q err=%v body=%s", tc.name, path, m.ID, err, string(body))
				}
			}

			// Verify a double-encoded slash is decoded once and rejected as not found.
			doubleEnc := doReq(tc.baseURL, http.MethodGet, "/v1/models/scix%252Fdspro-high", tc.key)
			doubleEnc.Body.Close()
			if doubleEnc.StatusCode != http.StatusNotFound {
				t.Fatalf("[%s] GET double-encoded model status = %d, want 404", tc.name, doubleEnc.StatusCode)
			}
		}
	})

	t.Run("escaped response ID across GET HEAD input_items and DELETE", func(t *testing.T) {
		createReq, err := http.NewRequest(http.MethodPost, gwMuxSrv.URL+"/v1/responses", strings.NewReader(`{
			"model":"dspro-high",
			"input":"hello",
			"stream":false
		}`))
		if err != nil {
			t.Fatalf("NewRequest POST /v1/responses: %v", err)
		}
		createReq.Header.Set("Authorization", "Bearer "+apiKey)
		createReq.Header.Set("Content-Type", "application/json")
		createResp, err := http.DefaultClient.Do(createReq)
		if err != nil {
			t.Fatalf("POST /v1/responses: %v", err)
		}
		createBody, _ := io.ReadAll(createResp.Body)
		createResp.Body.Close()
		if createResp.StatusCode != http.StatusOK {
			t.Fatalf("POST /v1/responses status = %d, body=%s", createResp.StatusCode, string(createBody))
		}
		var created struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(createBody, &created); err != nil || created.ID == "" {
			t.Fatalf("decode created response id: err=%v body=%s", err, string(createBody))
		}

		// Force percent-encoding of "_" -> "%5F" so chi uses r.URL.RawPath.
		escapedID := strings.ReplaceAll(url.PathEscape(created.ID), "_", "%5F")

		getResp := doReq(gwMuxSrv.URL, http.MethodGet, "/v1/responses/"+escapedID, apiKey)
		getResp.Body.Close()
		if getResp.StatusCode != http.StatusOK {
			t.Fatalf("GET /v1/responses/%s status = %d, want 200", escapedID, getResp.StatusCode)
		}

		headResp := doReq(gwMuxSrv.URL, http.MethodHead, "/v1/responses/"+escapedID, apiKey)
		headResp.Body.Close()
		if headResp.StatusCode != http.StatusOK {
			t.Fatalf("HEAD /v1/responses/%s status = %d, want 200", escapedID, headResp.StatusCode)
		}

		itemsResp := doReq(gwMuxSrv.URL, http.MethodGet, "/v1/responses/"+escapedID+"/input_items", apiKey)
		itemsResp.Body.Close()
		if itemsResp.StatusCode != http.StatusOK {
			t.Fatalf("GET /v1/responses/%s/input_items status = %d, want 200", escapedID, itemsResp.StatusCode)
		}

		delResp := doReq(gwMuxSrv.URL, http.MethodDelete, "/v1/responses/"+escapedID, apiKey)
		delResp.Body.Close()
		if delResp.StatusCode != http.StatusOK {
			t.Fatalf("DELETE /v1/responses/%s status = %d, want 200", escapedID, delResp.StatusCode)
		}
	})
}
