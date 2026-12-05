package openai_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/store"
)

// postImageEditJSON posts the desktop client's JSON edit shape.
func postImageEditJSON(t *testing.T, baseURL, key, body string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, baseURL+"/v1/images/edits", strings.NewReader(body))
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
	return resp, readAll(t, resp)
}

// postImageEditMultipart posts the OpenAI multipart edit contract.
func postImageEditMultipart(t *testing.T, baseURL, key, prompt string, images [][]byte, fields map[string]string) (*http.Response, []byte) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if prompt != "" {
		if err := mw.WriteField("prompt", prompt); err != nil {
			t.Fatal(err)
		}
	}
	for name, value := range fields {
		if err := mw.WriteField(name, value); err != nil {
			t.Fatal(err)
		}
	}
	for i, data := range images {
		h := make(textproto.MIMEHeader)
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="image"; filename="ref-%d.png"`, i))
		h.Set("Content-Type", "image/png")
		w, err := mw.CreatePart(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, baseURL+"/v1/images/edits", &buf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp, readAll(t, resp)
}

func readAll(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func pngBytes(t *testing.T) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(testGeneratedPNG)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func imageEditDataURL(t *testing.T) string {
	t.Helper()
	return "data:image/png;base64," + testGeneratedPNG
}

func TestImageEditsMultipartForwardsNativePayload(t *testing.T) {
	png := pngBytes(t)
	_, gwSrv, st, _, apiKey, captured := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/images/edits" {
			t.Errorf("unexpected upstream route %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.URL.RawQuery != "" {
			t.Errorf("image edits must not inherit chat model tags: %s", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"b64_json":"`+testGeneratedPNG+`"}],"size":"1024x1024","output_format":"png"}`)
	})
	resp, raw := postImageEditMultipart(t, gwSrv.URL, apiKey, "add a watermark to the corner", [][]byte{png, png}, map[string]string{"quality": "high"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if created, ok := out["created"].(float64); !ok || created <= 0 {
		t.Fatalf("missing created timestamp: %s", raw)
	}
	data, ok := out["data"].([]any)
	if !ok || len(data) != 1 {
		t.Fatalf("unexpected images payload: %s", raw)
	}
	first, ok := data[0].(map[string]any)
	if !ok || first["b64_json"] != testGeneratedPNG {
		t.Fatalf("unexpected image entry: %s", raw)
	}

	captured.mu.Lock()
	body := captured.body
	headers := captured.headers
	payload := captured.execPayload
	preflight := captured.preflightCount
	modelsHeaders := captured.modelsHeaders
	captured.mu.Unlock()

	// The upstream body is a fixed contract: seven scalar fields plus images.
	if len(body) != 8 {
		t.Fatalf("unexpected fields in native edit payload: %v", body)
	}

	if body["model"] != "gpt-image-2.5-flare" ||
		body["n"] != float64(1) || body["size"] != "auto" || body["background"] != "auto" ||
		body["quality"] != "high" || body["output_format"] != "png" {
		t.Fatalf("unexpected native edit payload: %v", body)
	}
	// The caller's prompt stays at the front; the edit directives are appended.
	prompt, _ := body["prompt"].(string)
	if !strings.HasPrefix(prompt, "add a watermark to the corner\n\n") ||
		!strings.Contains(prompt, "Render quality:") ||
		!strings.Contains(prompt, "Edit the provided source image(s)") ||
		strings.Contains(prompt, "Generate an image from this description.") {
		t.Fatalf("unexpected native edit prompt: %q", prompt)
	}
	if strings.Contains(prompt, "Region edit:") {
		t.Fatalf("a mask directive appeared without a mask: %q", prompt)
	}
	images, ok := body["images"].([]any)
	if !ok || len(images) != 2 {
		t.Fatalf("reference images were not forwarded: %v", body["images"])
	}
	for _, item := range images {
		uri, _ := item.(map[string]any)["image_url"].(string)
		if uri != "data:image/png;base64,"+testGeneratedPNG {
			t.Fatalf("unexpected data URL: %q", uri)
		}
	}
	if payload.Purpose != "generate_image" || payload.RootRunID == "" || payload.RunID == "" || payload.CallID == "" {
		t.Fatalf("edit request lost its run identity: %+v", payload)
	}
	if headers.Get(bohrium.SciXRuntimeHeader) != bohrium.SciXRuntimeValue || !bohrium.IsValidTraceparent(headers.Get("traceparent")) {
		t.Fatalf("missing desktop transport headers: %v", headers)
	}
	if headers.Get("Sec-CH-UA") != "" || strings.Contains(headers.Get("User-Agent"), "Chrome") {
		t.Fatalf("edit request leaked browser headers: %v", headers)
	}
	if preflight != 0 || len(modelsHeaders) != 0 {
		t.Fatalf("edit request used the text catalog or preflight: models=%v preflights=%d", modelsHeaders, preflight)
	}
	logs := st.RecentGatewayUsage(10)
	if len(logs) != 1 || logs[0].Endpoint != "/v1/images/edits" || logs[0].Model != "gpt-image-2.5-flare" || logs[0].RunID == "" {
		t.Fatalf("missing edit accounting: %+v", logs)
	}
}

func TestImageEditsDesktopJSONShape(t *testing.T) {
	_, gwSrv, _, _, apiKey, captured := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/images/edits" {
			t.Errorf("unexpected upstream route %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, `{"data":[{"b64_json":"`+testGeneratedPNG+`"}]}`)
	})
	// The declared media type deliberately disagrees with the bytes: the gateway
	// must trust the sniffed type so the upstream data URL stays coherent.
	body := `{"prompt":"make it blue","quality":"hd","images":[{"image_url":"data:image/jpeg;base64,` + testGeneratedPNG + `"}]}`
	resp, raw := postImageEditJSON(t, gwSrv.URL, apiKey, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
	}
	captured.mu.Lock()
	native := captured.body
	captured.mu.Unlock()
	if native["quality"] != "high" {
		t.Fatalf("legacy quality alias was not mapped: %v", native["quality"])
	}
	images := native["images"].([]any)
	uri := images[0].(map[string]any)["image_url"].(string)
	if !strings.HasPrefix(uri, "data:image/png;base64,") {
		t.Fatalf("declared media type was not replaced by the sniffed one: %q", uri)
	}
}

func TestImageEditsRejectInvalidRequests(t *testing.T) {
	valid := imageEditDataURL(t)
	cases := []struct{ name, body, code string }{
		{"missing prompt", `{"images":[{"image_url":"` + valid + `"}]}`, "invalid_image_request"},
		{"missing images", `{"prompt":"x"}`, "missing_required_parameter"},
		{"null images", `{"prompt":"x","images":null}`, "missing_required_parameter"},
		{"empty images", `{"prompt":"x","images":[]}`, "missing_required_parameter"},
		{"remote URL", `{"prompt":"x","images":[{"image_url":"https://example.invalid/a.png"}]}`, "invalid_image_request"},
		{"not base64", `{"prompt":"x","images":[{"image_url":"data:image/png,abc"}]}`, "invalid_image_request"},
		{"empty payload", `{"prompt":"x","images":[{"image_url":"data:image/png;base64,"}]}`, "invalid_image_request"},
		{"not an image", `{"prompt":"x","images":[{"image_url":"data:image/png;base64,bm90IGFuIGltYWdl"}]}`, "invalid_image_request"},
		{"unknown item field", `{"prompt":"x","images":[{"image_url":"` + valid + `","mask":true}]}`, "invalid_image_request"},
		{"unknown parameter", `{"prompt":"x","images":[{"image_url":"` + valid + `"}],"seed":1}`, "unsupported_parameter"},
		{"mask parameter shape", `{"prompt":"x","images":[{"image_url":"` + valid + `"}],"mask":"m"}`, "invalid_image_request"},
		{"mask media type", `{"prompt":"x","images":[{"image_url":"` + valid + `"}],"mask":"data:image/jpeg;base64,` + testGeneratedPNG + `"}`, "invalid_image_request"},
		{"mask remote URL", `{"prompt":"x","images":[{"image_url":"` + valid + `"}],"mask":"https://example.invalid/m.png"}`, "unsupported_parameter"},
		{"markup parameter", `{"prompt":"x","images":[{"image_url":"` + valid + `"}],"markup":"m"}`, "unsupported_parameter"},
		{"file identifier", `{"prompt":"x","images":[{"image_url":"` + valid + `"}],"file_id":"file-1"}`, "unsupported_parameter"},
		{"image and images", `{"prompt":"x","image":"` + valid + `","images":[{"image_url":"` + valid + `"}]}`, "invalid_image_request"},
		{"multiple images requested", `{"prompt":"x","images":[{"image_url":"` + valid + `"}],"n":2}`, "unsupported_parameter"},
		{"streaming", `{"prompt":"x","images":[{"image_url":"` + valid + `"}],"stream":true}`, "unsupported_parameter"},
		{"transparent background", `{"prompt":"x","images":[{"image_url":"` + valid + `"}],"background":"transparent"}`, "unsupported_parameter"},
		{"webp output", `{"prompt":"x","images":[{"image_url":"` + valid + `"}],"output_format":"webp"}`, "unsupported_parameter"},
		{"blank prompt", `{"prompt":"  ","images":[{"image_url":"` + valid + `"}]}`, "invalid_image_request"},
	}
	var calls atomic.Int32
	_, gwSrv, _, _, apiKey, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, raw := postImageEditJSON(t, gwSrv.URL, apiKey, tc.body)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status=%d want 400 body=%s", resp.StatusCode, raw)
			}
			var envelope struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(raw, &envelope); err != nil {
				t.Fatalf("decode error envelope: %v (%s)", err, raw)
			}
			if envelope.Error.Code != tc.code {
				t.Fatalf("error code = %q, want %q (%s)", envelope.Error.Code, tc.code, raw)
			}
		})
	}
	if calls.Load() != 0 {
		t.Fatalf("invalid edit requests reached upstream %d times", calls.Load())
	}
}

func TestImageEditsRejectMoreThanFiveImages(t *testing.T) {
	valid := imageEditDataURL(t)
	items := make([]string, 6)
	for i := range items {
		items[i] = `{"image_url":"` + valid + `"}`
	}
	body := `{"prompt":"x","images":[` + strings.Join(items, ",") + `]}`
	var calls atomic.Int32
	_, gwSrv, _, _, apiKey, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	})
	resp, _ := postImageEditJSON(t, gwSrv.URL, apiKey, body)
	if resp.StatusCode != http.StatusBadRequest || calls.Load() != 0 {
		t.Fatalf("status=%d calls=%d", resp.StatusCode, calls.Load())
	}
}

func TestImageEditsMultipartRejections(t *testing.T) {
	png := pngBytes(t)
	entries := []struct {
		name   string
		prompt string
		files  [][]byte
		fields map[string]string
	}{
		{"no image", "x", nil, nil},
		{"six images", "x", [][]byte{png, png, png, png, png, png}, nil},
		{"unknown field", "x", [][]byte{png}, map[string]string{"seed": "1"}},
		{"streaming", "x", [][]byte{png}, map[string]string{"stream": "true"}},
		{"markup field", "x", [][]byte{png}, map[string]string{"markup": "x"}},
	}
	var calls atomic.Int32
	_, gwSrv, _, _, apiKey, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	})
	for _, tc := range entries {
		t.Run(tc.name, func(t *testing.T) {
			resp, raw := postImageEditMultipart(t, gwSrv.URL, apiKey, tc.prompt, tc.files, tc.fields)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status=%d want 400 body=%s", resp.StatusCode, raw)
			}
			if code := errorCode(t, raw); code == "" {
				t.Fatalf("missing error code: %s", raw)
			}
		})
	}
	t.Run("mask part with wrong framing", func(t *testing.T) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		_ = mw.WriteField("prompt", "x")
		fw, _ := mw.CreateFormFile("image", "ref.png")
		_, _ = fw.Write(png)
		mw2, _ := mw.CreateFormFile("mask", "mask.png")
		// A JPEG byte stream is not a usable mask: its framing cannot be mapped
		// onto the source image.
		_, _ = mw2.Write([]byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01})
		_ = mw.Close()
		req, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/images/edits", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Authorization", "Bearer "+apiKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw := readAll(t, resp)
		if resp.StatusCode != http.StatusBadRequest || errorCode(t, raw) != "invalid_image_request" {
			t.Fatalf("non-PNG mask not rejected: status=%d body=%s", resp.StatusCode, raw)
		}
	})
	t.Run("duplicate prompt", func(t *testing.T) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		_ = mw.WriteField("prompt", "first")
		_ = mw.WriteField("prompt", "second")
		fw, _ := mw.CreateFormFile("image", "ref.png")
		_, _ = fw.Write(png)
		_ = mw.Close()
		req, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/images/edits", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Authorization", "Bearer "+apiKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw := readAll(t, resp)
		if resp.StatusCode != http.StatusBadRequest || errorCode(t, raw) != "invalid_image_request" {
			t.Fatalf("duplicate field not rejected: status=%d body=%s", resp.StatusCode, raw)
		}
	})
	t.Run("junk image bytes", func(t *testing.T) {
		resp, raw := postImageEditMultipart(t, gwSrv.URL, apiKey, "x", [][]byte{[]byte("not an image at all")}, nil)
		if resp.StatusCode != http.StatusBadRequest || errorCode(t, raw) != "invalid_image_request" {
			t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
		}
	})
	if calls.Load() != 0 {
		t.Fatalf("invalid multipart edits reached upstream %d times", calls.Load())
	}
}

func TestImageEditsProvenance(t *testing.T) {
	_, gwSrv, _, _, apiKey, _ := setupTestGatewayEnv(t, true, nil)
	resp, raw := postImageEditJSON(t, gwSrv.URL, apiKey, `{"prompt":"x"}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
	}
	if origin := resp.Header.Get("X-Bohrium-Error-Origin"); origin != "client" {
		t.Fatalf("origin header = %q", origin)
	}
	if resp.Header.Get("X-Bohrium-Error-Code") == "" || resp.Header.Get("X-Request-Id") == "" {
		t.Fatalf("missing provenance headers: %v", resp.Header)
	}
	var envelope struct {
		Error struct {
			Message string `json:"message"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(envelope.Error.Message, "[client] ") || envelope.Error.Code == "" {
		t.Fatalf("unexpected error envelope: %s", raw)
	}
}

func TestImageEditsMalformedContentType(t *testing.T) {
	_, gwSrv, _, _, apiKey, _ := setupTestGatewayEnv(t, true, nil)
	req, err := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/images/edits", strings.NewReader(`{"prompt":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "multipart/form-data; boundary")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw := readAll(t, resp)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(raw), "Content-Type") {
		t.Fatalf("malformed content type was not explained: status=%d body=%s", resp.StatusCode, raw)
	}
	if code := errorCode(t, raw); code != "invalid_image_request" {
		t.Fatalf("error code = %q", code)
	}
}

func TestImageEditsContentType(t *testing.T) {
	var calls atomic.Int32
	_, gwSrv, _, _, apiKey, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	})
	req, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/images/edits", strings.NewReader(`{"prompt":"x"}`))
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || calls.Load() != 0 {
		t.Fatalf("status=%d calls=%d", resp.StatusCode, calls.Load())
	}
}

func TestImageEditsUpstreamFailureIsSanitized(t *testing.T) {
	_, gwSrv, _, _, apiKey, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"rejected by https://internal.example.invalid/token"}}`)
	})
	resp, raw := postImageEditJSON(t, gwSrv.URL, apiKey, `{"prompt":"x","images":[{"image_url":"`+imageEditDataURL(t)+`"}]}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
	}
	if strings.Contains(string(raw), "internal.example.invalid") {
		t.Fatalf("upstream detail leaked to the caller: %s", raw)
	}
}

func TestImageEditsRejectMalformedUpstream(t *testing.T) {
	for _, upstream := range []string{
		`{"data":[]}`,
		`{"data":[{"b64_json":""}]}`,
		`{"data":[{"b64_json":"not-base64!!"}]}`,
		`{"error":{"message":"boom"}}`,
	} {
		t.Run(upstream, func(t *testing.T) {
			_, gwSrv, _, _, apiKey, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, upstream)
			})
			resp, _ := postImageEditJSON(t, gwSrv.URL, apiKey, `{"prompt":"x","images":[{"image_url":"`+imageEditDataURL(t)+`"}]}`)
			if resp.StatusCode != http.StatusBadGateway {
				t.Fatalf("status=%d want 502", resp.StatusCode)
			}
		})
	}
}

func TestImageEditsQuotaAndModelPolicies(t *testing.T) {
	valid := imageEditDataURL(t)
	body := `{"prompt":"x","images":[{"image_url":"` + valid + `"}]}`
	cases := []struct {
		name       string
		mutate     func(*config.Config)
		wantStatus int
	}{
		{"token-only key", func(cfg *config.Config) {
			for i := range cfg.Gateway.APIKeys {
				cfg.Gateway.APIKeys[i].TokenQuota = 1000
			}
		}, http.StatusForbidden},
		{"key model allowlist", func(cfg *config.Config) {
			for i := range cfg.Gateway.APIKeys {
				cfg.Gateway.APIKeys[i].RestrictModels = true
				cfg.Gateway.APIKeys[i].AllowedModels = []string{"dspro-high"}
			}
		}, http.StatusForbidden},
		{"model disabled", func(cfg *config.Config) {
			cfg.Gateway.ModelEnabled = map[string]bool{"gpt-image-2.5-flare": false}
		}, http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			_, gwSrv, _, _, apiKey, _ := setupTestGatewayEnvWithPolicy(t, true, tc.mutate, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			})
			resp, _ := postImageEditJSON(t, gwSrv.URL, apiKey, body)
			if resp.StatusCode != tc.wantStatus || calls.Load() != 0 {
				t.Fatalf("status=%d want=%d calls=%d", resp.StatusCode, tc.wantStatus, calls.Load())
			}
		})
	}
}

// errorCode extracts the OpenAI error code from a raw error envelope.
func errorCode(t *testing.T, raw []byte) string {
	t.Helper()
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatalf("decode error envelope: %v (%s)", err, raw)
	}
	return envelope.Error.Code
}

type multipartImagePart struct {
	field    string
	filename string
	data     []byte
}

// postImageEditParts posts a multipart edit with fully controlled part names and
// filenames, which the SDK-style helper cannot express.
func postImageEditParts(t *testing.T, baseURL, key, prompt string, parts []multipartImagePart) (*http.Response, []byte) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("prompt", prompt); err != nil {
		t.Fatal(err)
	}
	for _, item := range parts {
		h := make(textproto.MIMEHeader)
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, item.field, item.filename))
		h.Set("Content-Type", "application/octet-stream")
		w, err := mw.CreatePart(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(item.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, baseURL+"/v1/images/edits", &buf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp, readAll(t, resp)
}

func TestImageEditsAcceptsPartNameVariants(t *testing.T) {
	png := pngBytes(t)
	dataURL := []byte(imageEditDataURL(t))
	_, gwSrv, _, _, apiKey, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"data":[{"b64_json":"`+testGeneratedPNG+`"}]}`)
	})
	cases := []struct {
		name  string
		parts []multipartImagePart
	}{
		{"image", []multipartImagePart{{field: "image", filename: "ref.png", data: png}}},
		{"image[]", []multipartImagePart{{field: "image[]", filename: "ref.png", data: png}}},
		{"image[0]", []multipartImagePart{{field: "image[0]", filename: "ref.png", data: png}}},
		{"images", []multipartImagePart{{field: "images", filename: "ref.png", data: png}}},
		{"images[]", []multipartImagePart{{field: "images[]", filename: "ref.png", data: png}}},
		{"image with mask", []multipartImagePart{
			{field: "image", filename: "ref.png", data: png},
			{field: "mask", filename: "mask.png", data: png},
		}},
		{"text data URL", []multipartImagePart{{field: "image", data: dataURL}}},
		{"empty filename bytes", []multipartImagePart{{field: "image", data: png}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, raw := postImageEditParts(t, gwSrv.URL, apiKey, "edit", tc.parts)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
			}
		})
	}
}

func TestImageEditsFailover(t *testing.T) {
	var calls atomic.Int32
	_, gwSrv, st, _, apiKey, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/images/edits" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = io.WriteString(w, `{"error":{"message":"insufficient_balance"}}`)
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
	for _, account := range accounts {
		ids = append(ids, account.ID)
	}
	if err := st.SetPoolMembership(ids); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateAccountBalance(acc.ID, 5000, 0, 0); err != nil {
		t.Fatal(err)
	}
	resp, raw := postImageEditJSON(t, gwSrv.URL, apiKey, `{"prompt":"x","images":[{"image_url":"`+imageEditDataURL(t)+`"}]}`)
	if resp.StatusCode != http.StatusOK || calls.Load() != 2 {
		t.Fatalf("status=%d calls=%d body=%s", resp.StatusCode, calls.Load(), raw)
	}
	logs := st.RecentGatewayUsage(5)
	if len(logs) != 2 || logs[0].RunID == logs[1].RunID || logs[0].AccountID == logs[1].AccountID {
		t.Fatalf("attempts must have isolated billing identities: %+v", logs)
	}
}

func TestImageEditsRedirectRejected(t *testing.T) {
	var reached atomic.Int32
	_, gwSrv, _, _, apiKey, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/images/edits" {
			http.Redirect(w, r, "/forbidden-redirect-target", http.StatusTemporaryRedirect)
			return
		}
		reached.Add(1)
		_, _ = io.WriteString(w, `{"data":[{"b64_json":"`+testGeneratedPNG+`"}]}`)
	})
	resp, raw := postImageEditJSON(t, gwSrv.URL, apiKey, `{"prompt":"x","images":[{"image_url":"`+imageEditDataURL(t)+`"}]}`)
	if resp.StatusCode != http.StatusBadGateway || reached.Load() != 0 {
		t.Fatalf("redirect followed: status=%d reached=%d body=%s", resp.StatusCode, reached.Load(), raw)
	}
}

func TestImageEditsPhotonQuotaExhausted(t *testing.T) {
	_, gwSrv, st, _, apiKey, _ := setupTestGatewayEnvWithPolicy(t, true, func(cfg *config.Config) {
		cfg.Gateway.APIKeys[0].PhotonQuota = 1
	}, nil)
	if err := st.RecordGatewayUsage(store.GatewayUsageRecord{
		ID: "edit-quota", APIKeyID: "env-1", CreatedAt: time.Now().UTC(), RunID: "edit-quota-run",
		Status: http.StatusOK, PhotonState: store.PhotonStateSettled, PhotonCost: 1,
	}); err != nil {
		t.Fatal(err)
	}
	resp, raw := postImageEditJSON(t, gwSrv.URL, apiKey, `{"prompt":"x","images":[{"image_url":"`+imageEditDataURL(t)+`"}]}`)
	if resp.StatusCode != http.StatusTooManyRequests || errorCode(t, raw) != "photon_quota_exceeded" {
		t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
	}
}
