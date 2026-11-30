package openai_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/config"
)

const testGeneratedPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a4i8AAAAASUVORK5CYII="

func postImageGeneration(t *testing.T, baseURL, key, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, baseURL+"/v1/images/generations", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestImageGenerationsNativeContract(t *testing.T) {
	cases := []struct {
		name         string
		body         string
		model        string
		quality      string
		outputFormat string
		omitCreated  bool
	}{
		{name: "desktop defaults", body: `{"prompt":"Draw a blue molecule"}`, model: "gpt-image-2.5-flare", quality: "medium", outputFormat: "png", omitCreated: true},
		{name: "fine native model", body: `{"prompt":"Draw a blue molecule","model":"gpt-image-2.5-sunburst","n":1,"size":"auto","quality":"high","background":"auto","output_format":"jpeg","response_format":"b64_json"}`, model: "gpt-image-2.5-sunburst", quality: "high", outputFormat: "jpeg"},
		{name: "standard alias", body: `{"prompt":"Draw a blue molecule","model":"standard"}`, model: "gpt-image-2.5-flare", quality: "medium", outputFormat: "png"},
		{name: "fine alias", body: `{"prompt":"Draw a blue molecule","model":"fine"}`, model: "gpt-image-2.5-sunburst", quality: "medium", outputFormat: "png"},
		{name: "compat no-op fields", body: `{"prompt":"Draw a blue molecule","quality":"hd","stream":false,"user":"u-1","safety_identifier":"s-1"}`, model: "gpt-image-2.5-flare", quality: "high", outputFormat: "png"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, gwSrv, _, _, apiKey, captured := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/images/generations" {
					t.Errorf("unexpected native request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if r.URL.RawQuery != "" {
					t.Errorf("image generation must not inherit chat model tags: %s", r.URL.RawQuery)
				}
				w.Header().Set("Content-Type", "application/json")
				out := map[string]any{
					"data": []map[string]any{{"b64_json": testGeneratedPNG, "revised_prompt": "A blue molecule on white"}},
					"size": "1024x1024", "quality": tc.quality, "output_format": tc.outputFormat,
					"usage": map[string]any{"input_tokens": 8, "output_tokens": 5, "total_tokens": 13, "input_tokens_details": map[string]any{"text_tokens": 2, "image_tokens": 6, "cached_tokens": 1}},
				}
				if !tc.omitCreated {
					out["created"] = int64(1700000000)
				}
				_ = json.NewEncoder(w).Encode(out)
			})

			resp := postImageGeneration(t, gwSrv.URL, apiKey, tc.body)
			defer resp.Body.Close()
			var out map[string]any
			if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("image generation failed: status=%d body=%v", resp.StatusCode, out)
			}
			created, ok := out["created"].(float64)
			if !ok || created <= 0 || (!tc.omitCreated && created != 1700000000) {
				t.Fatalf("unexpected created timestamp: %v", out["created"])
			}
			data, ok := out["data"].([]any)
			if !ok || len(data) != 1 {
				t.Fatalf("missing image data: %v", out)
			}
			image, ok := data[0].(map[string]any)
			if !ok || image["b64_json"] != testGeneratedPNG || image["revised_prompt"] != "A blue molecule on white" {
				t.Fatalf("native image fields were lost: %v", data)
			}
			usage, ok := out["usage"].(map[string]any)
			if !ok || usage["total_tokens"] != float64(13) {
				t.Fatalf("native image usage was lost: %v", out["usage"])
			}
			details, ok := usage["input_tokens_details"].(map[string]any)
			if !ok || details["image_tokens"] != float64(6) || out["size"] != "1024x1024" || out["output_format"] != tc.outputFormat {
				t.Fatalf("native image metadata was lost: %v", out)
			}

			captured.mu.Lock()
			defer captured.mu.Unlock()
			if captured.path != "/images/generations" || captured.auth != "Bearer fake-brm-jwt-token" {
				t.Fatalf("wrong image upstream or credentials: path=%q auth=%q", captured.path, captured.auth)
			}
			if captured.headers.Get("Content-Type") != "application/json" || captured.headers.Get("Accept") != "application/json" {
				t.Fatalf("wrong image content negotiation: %v", captured.headers)
			}
			if captured.headers.Get(bohrium.SciXRuntimeHeader) != bohrium.SciXRuntimeValue || !bohrium.IsValidTraceparent(captured.traceparent) {
				t.Fatalf("missing native execution headers: %v", captured.headers)
			}
			if captured.headers.Get("Sec-CH-UA") != "" || strings.Contains(captured.headers.Get("User-Agent"), "Go-http-client") || strings.Contains(captured.headers.Get("User-Agent"), "Chrome") {
				t.Fatalf("image request did not use desktop transport: %v", captured.headers)
			}
			if captured.execPayload.Purpose != "generate_image" || captured.execPayload.StoreID == "" || captured.execPayload.RootRunID == "" || captured.execPayload.RunID == "" || captured.execPayload.CallID == "" {
				t.Fatalf("missing image run ownership: %+v", captured.execPayload)
			}
			if captured.preflightCount != 0 {
				t.Fatalf("image generation added an unproven LLM preflight: %d", captured.preflightCount)
			}
			if len(captured.modelsHeaders) != 0 {
				t.Fatalf("image generation queried the text model catalog: %v", captured.modelsHeaders)
			}
			want := map[string]any{
				"model": tc.model, "prompt": "Draw a blue molecule", "n": float64(1),
				"size": "auto", "quality": tc.quality, "background": "auto", "output_format": tc.outputFormat,
			}
			if len(captured.body) != len(want) {
				t.Fatalf("unexpected fields in native image payload: %v", captured.body)
			}
			for key, value := range want {
				if captured.body[key] != value {
					t.Errorf("native image payload %s=%v, want %v", key, captured.body[key], value)
				}
			}
		})
	}
}

func TestImageGenerationsRejectUnsupportedRequests(t *testing.T) {
	var calls atomic.Int64
	_, gwSrv, _, _, apiKey, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/images/generations" {
			calls.Add(1)
		}
		w.WriteHeader(http.StatusInternalServerError)
	})
	cases := []struct {
		name string
		body string
	}{
		{"missing prompt", `{}`},
		{"blank prompt", `{"prompt":"  "}`},
		{"null prompt", `{"prompt":null}`},
		{"wrong prompt type", `{"prompt":42}`},
		{"unknown model", `{"prompt":"draw","model":"gpt-image-1"}`},
		{"empty model", `{"prompt":"draw","model":""}`},
		{"null model", `{"prompt":"draw","model":null}`},
		{"multiple images", `{"prompt":"draw","n":2}`},
		{"zero images", `{"prompt":"draw","n":0}`},
		{"fractional count", `{"prompt":"draw","n":1.5}`},
		{"wrong count type", `{"prompt":"draw","n":"1"}`},
		{"explicit dimensions", `{"prompt":"draw","size":"1024x1024"}`},
		{"transparent background", `{"prompt":"draw","background":"transparent"}`},
		{"unsupported format", `{"prompt":"draw","output_format":"webp"}`},
		{"URL output", `{"prompt":"draw","response_format":"url"}`},
		{"stream option", `{"prompt":"draw","stream":true}`},
		{"detail option", `{"prompt":"draw","detail":"fine"}`},
		{"reference images", `{"prompt":"draw","images":[]}`},
		{"unknown option", `{"prompt":"draw","seed":123}`},
		{"null optional", `{"prompt":"draw","quality":null}`},
		{"null object", `null`},
		{"array body", `[]`},
		{"invalid JSON", `{`},
		{"multiple JSON objects", `{"prompt":"draw"} {}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := postImageGeneration(t, gwSrv.URL, apiKey, tc.body)
			envelope := decodeOpenAIError(t, resp)
			if resp.StatusCode != http.StatusBadRequest || envelope.Error.Type != "invalid_request_error" || envelope.Error.Message == "" {
				t.Fatalf("expected a structured validation error, got status=%d body=%+v", resp.StatusCode, envelope)
			}
		})
	}
	if calls.Load() != 0 {
		t.Fatalf("invalid image requests reached generation upstream %d times", calls.Load())
	}
}

func TestImageGenerationsBodyLimit(t *testing.T) {
	_, gwSrv, _, _, apiKey, _ := setupTestGatewayEnv(t, true, nil)
	body := `{"prompt":"` + strings.Repeat("x", 32*1024*1024) + `"}`
	resp := postImageGeneration(t, gwSrv.URL, apiKey, body)
	envelope := decodeOpenAIError(t, resp)
	if resp.StatusCode != http.StatusRequestEntityTooLarge || envelope.Error.Code != "payload_too_large" {
		t.Fatalf("expected image body size rejection, got status=%d body=%+v", resp.StatusCode, envelope)
	}
}

func TestImageGenerationsRejectMalformedUpstream(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"invalid JSON", `{`},
		{"no image", `{"created":1700000000,"data":[]}`},
		{"null image", `{"data":[null]}`},
		{"URL only", `{"data":[{"url":"https://example.invalid/image.png"}]}`},
		{"empty base64", `{"data":[{"b64_json":""}]}`},
		{"invalid base64", `{"data":[{"b64_json":"not-base64!!"}]}`},
		{"wrong base64 type", `{"data":[{"b64_json":123}]}`},
		{"error on success", `{"data":[{"b64_json":"` + testGeneratedPNG + `"}],"error":{"message":"hidden internal details"}}`},
		{"invalid created", `{"created":"yesterday","data":[{"b64_json":"` + testGeneratedPNG + `"}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, gwSrv, _, _, apiKey, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.body)
			})
			resp := postImageGeneration(t, gwSrv.URL, apiKey, `{"prompt":"draw"}`)
			envelope := decodeOpenAIError(t, resp)
			if resp.StatusCode != http.StatusBadGateway || envelope.Error.Message == "" {
				t.Fatalf("expected invalid upstream response error, got status=%d body=%+v", resp.StatusCode, envelope)
			}
			if strings.Contains(envelope.Error.Message, "example.invalid") || strings.Contains(envelope.Error.Message, "hidden internal details") {
				t.Fatalf("upstream image details were exposed: %+v", envelope)
			}
		})
	}
}

func TestImageGenerationsAuthentication(t *testing.T) {
	_, gwSrv, _, _, _, _ := setupTestGatewayEnv(t, true, nil)
	for _, key := range []string{"", "sk-invalid"} {
		resp := postImageGeneration(t, gwSrv.URL, key, `{"prompt":"draw"}`)
		envelope := decodeOpenAIError(t, resp)
		if resp.StatusCode != http.StatusUnauthorized || envelope.Error.Type != "authentication_error" {
			t.Fatalf("expected API key authentication, got status=%d body=%+v", resp.StatusCode, envelope)
		}
	}
}

func TestImageGenerationsQuotaModes(t *testing.T) {
	cases := []struct {
		name       string
		mutate     func(*config.Config)
		wantStatus int
	}{
		{name: "total token quota is rejected", wantStatus: http.StatusForbidden, mutate: func(cfg *config.Config) {
			for i := range cfg.Gateway.APIKeys {
				cfg.Gateway.APIKeys[i].TokenQuota = 100000
			}
		}},
		{name: "daily token quota is rejected", wantStatus: http.StatusForbidden, mutate: func(cfg *config.Config) {
			for i := range cfg.Gateway.APIKeys {
				cfg.Gateway.APIKeys[i].DailyTokenQuota = 100000
			}
		}},
		{name: "photon quota and canonical model permission", wantStatus: http.StatusOK, mutate: func(cfg *config.Config) {
			for i := range cfg.Gateway.APIKeys {
				cfg.Gateway.APIKeys[i].PhotonQuota = 100000
				cfg.Gateway.APIKeys[i].RestrictModels = true
				cfg.Gateway.APIKeys[i].AllowedModels = []string{"gpt-image-2.5-flare"}
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int64
			_, gwSrv, _, _, apiKey, captured := setupTestGatewayEnvWithPolicy(t, true, tc.mutate, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/images/generations" {
					calls.Add(1)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"data":[{"b64_json":"`+testGeneratedPNG+`"}]}`)
			})
			resp := postImageGeneration(t, gwSrv.URL, apiKey, `{"prompt":"draw","model":"standard"}`)
			if resp.StatusCode != tc.wantStatus {
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				t.Fatalf("unexpected quota-mode result: status=%d want=%d body=%s", resp.StatusCode, tc.wantStatus, body)
			}
			if tc.wantStatus == http.StatusForbidden {
				envelope := decodeOpenAIError(t, resp)
				if envelope.Error.Code != "quota_unit_not_supported" || calls.Load() != 0 {
					t.Fatalf("token quota key reached image service: calls=%d error=%+v", calls.Load(), envelope)
				}
			} else {
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if calls.Load() != 1 {
					t.Fatalf("photon-quota image request count=%d, want 1", calls.Load())
				}
			}
			captured.mu.Lock()
			defer captured.mu.Unlock()
			if captured.preflightCount != 0 || len(captured.modelsHeaders) != 0 {
				t.Fatalf("image quota handling queried a text catalog or preflight: models=%v preflights=%d", captured.modelsHeaders, captured.preflightCount)
			}
		})
	}
}

func TestImageGenerationsHonorsModelPolicy(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*config.Config)
	}{
		{name: "key model allowlist", mutate: func(cfg *config.Config) {
			for i := range cfg.Gateway.APIKeys {
				cfg.Gateway.APIKeys[i].RestrictModels = true
				cfg.Gateway.APIKeys[i].AllowedModels = []string{"dspro-high"}
			}
		}},
		{name: "global model switch", mutate: func(cfg *config.Config) {
			cfg.Gateway.ModelEnabled = map[string]bool{"gpt-image-2.5-flare": false}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int64
			_, gwSrv, _, _, apiKey, _ := setupTestGatewayEnvWithPolicy(t, true, tc.mutate, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/images/generations" {
					calls.Add(1)
				}
				w.WriteHeader(http.StatusInternalServerError)
			})
			resp := postImageGeneration(t, gwSrv.URL, apiKey, `{"prompt":"draw","model":"standard"}`)
			envelope := decodeOpenAIError(t, resp)
			if resp.StatusCode != http.StatusForbidden || envelope.Error.Message == "" || calls.Load() != 0 {
				t.Fatalf("image request bypassed model policy: status=%d calls=%d body=%+v", resp.StatusCode, calls.Load(), envelope)
			}
		})
	}
}

func TestImageGenerationsDropUnknownUpstreamFields(t *testing.T) {
	_, gwSrv, _, _, apiKey, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"created":null,`+
			`"data":[{"b64_json":"`+testGeneratedPNG+`","url":"https://internal.example.invalid/x.png","request_id":"secret"}],`+
			`"upstream_secret":"hidden","size":"1024x1024","output_format":"png"}`)
	})
	resp := postImageGeneration(t, gwSrv.URL, apiKey, `{"prompt":"draw"}`)
	raw := readAll(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if created, ok := out["created"].(float64); !ok || created <= 0 {
		t.Fatalf("null created was not replaced: %s", raw)
	}
	if _, leaked := out["upstream_secret"]; leaked {
		t.Fatalf("unknown upstream field was forwarded: %s", raw)
	}
	data, ok := out["data"].([]any)
	if !ok || len(data) != 1 {
		t.Fatalf("unexpected image data: %s", raw)
	}
	entry, ok := data[0].(map[string]any)
	if !ok || len(entry) != 1 || entry["b64_json"] != testGeneratedPNG {
		t.Fatalf("unknown image fields were forwarded: %s", raw)
	}
	if out["size"] != "1024x1024" || out["output_format"] != "png" {
		t.Fatalf("documented metadata was dropped: %s", raw)
	}
	if strings.Contains(string(raw), "internal.example.invalid") {
		t.Fatalf("upstream URL leaked: %s", raw)
	}
}
