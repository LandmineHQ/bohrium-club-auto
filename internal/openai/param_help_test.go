package openai_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// parameterRejection mirrors the caller-facing half of the OpenAI error envelope
// that a model uses to fix its own request.
type parameterRejection struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Param   string `json:"param"`
	Message string `json:"message"`
}

func decodeRejection(t *testing.T, body []byte) parameterRejection {
	t.Helper()
	var envelope struct {
		Error parameterRejection `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decode error envelope: %v (%s)", err, body)
	}
	return envelope.Error
}

// TestParameterRejectionsTeachAcceptedValues covers the four non-text service
// endpoints: every parameter rejection must name the field and enumerate what
// would be accepted, so an autonomous caller can retry without documentation.
func TestParameterRejectionsTeachAcceptedValues(t *testing.T) {
	validImage := imageEditDataURL(t)
	generationBody := func(extra string) string { return `{"prompt":"a red cube"` + extra + `}` }
	editBody := func(extra string) string {
		return `{"prompt":"make it blue","images":[{"image_url":"` + validImage + `"}]` + extra + `}`
	}

	_, srv, _, _, key, _ := setupTestGatewayEnv(t, true, nil)

	cases := []struct {
		name         string
		path         string
		body         string
		wantCode     string
		wantParam    string
		mustMention  []string
		mustNotMatch []string
	}{
		{
			name: "search unknown parameter lists accepted fields",
			path: "/v1/tools/search", body: `{"query":"golang","seed":7}`,
			wantCode: "unsupported_parameter", wantParam: "seed",
			mustMention: []string{"query", "count", "need_content", "localization", "ori_question"},
		},
		{
			name: "search count states range and backend cap",
			path: "/v1/tools/search", body: `{"query":"golang","count":99}`,
			wantCode: "invalid_request_parameter", wantParam: "count",
			mustMention: []string{"1 to 50", "at most 10"},
		},
		{
			name: "search query length",
			path: "/v1/tools/search", body: `{"query":"` + strings.Repeat("x", 129) + `"}`,
			wantCode: "invalid_request_parameter", wantParam: "query",
			mustMention: []string{"1-128"},
		},
		{
			name: "search localization format",
			path: "/v1/tools/search", body: `{"query":"golang","localization":"here"}`,
			wantCode: "invalid_request_parameter", wantParam: "localization",
			mustMention: []string{"IPv4 or IPv6"},
		},
		{
			name: "search null count suggests omission",
			path: "/v1/tools/search", body: `{"query":"golang","count":null}`,
			wantCode: "invalid_request_parameter", wantParam: "count",
			mustMention: []string{"must not be null", "omit"},
		},
		{
			name: "fetch unknown parameter lists url",
			path: "/v1/tools/fetch", body: `{"url":"https://example.org","depth":2}`,
			wantCode: "unsupported_parameter", wantParam: "depth",
			mustMention: []string{"url", "accepted parameters"},
		},
		{
			name: "fetch rejects non-http scheme",
			path: "/v1/tools/fetch", body: `{"url":"ftp://example.org/file"}`,
			wantCode: "invalid_request_parameter", wantParam: "url",
			mustMention: []string{"http:// or https://", "host"},
		},
		{
			name: "fetch requires url",
			path: "/v1/tools/fetch", body: `{}`,
			wantCode: "missing_required_parameter", wantParam: "url",
			mustMention: []string{"required", "1-8192"},
		},
		{
			name: "image generation unknown parameter",
			path: "/v1/images/generations", body: generationBody(`,"seed":7`),
			wantCode: "unsupported_parameter", wantParam: "seed",
			mustMention: []string{"prompt", "model", "size", "quality", "output_format", "safety_identifier"},
		},
		{
			name: "image generation size shape is explained",
			path: "/v1/images/generations", body: generationBody(`,"size":"square"`),
			wantCode: "invalid_image_request", wantParam: "size",
			mustMention: []string{"WIDTHxHEIGHT", "1024x1024"},
		},
		{
			name: "image generation output format options",
			path: "/v1/images/generations", body: generationBody(`,"output_format":"webp"`),
			wantCode: "unsupported_parameter", wantParam: "output_format",
			mustMention: []string{"png", "jpeg", "webp, gif and svg are not supported"},
		},
		{
			name: "image generation n must be one",
			path: "/v1/images/generations", body: generationBody(`,"n":2`),
			wantCode: "unsupported_parameter", wantParam: "n",
			mustMention: []string{"must be 1", "one request per image"},
		},
		{
			name: "image generation quality enumerates levels",
			path: "/v1/images/generations", body: generationBody(`,"quality":"ultra"`),
			wantCode: "invalid_image_request", wantParam: "quality",
			mustMention: []string{"low", "medium", "high", "auto", "standard=medium"},
		},
		{
			name: "image generation model enumerates ids",
			path: "/v1/images/generations", body: generationBody(`,"model":"dall-e-3"`),
			wantCode: "invalid_image_request", wantParam: "model",
			mustMention: []string{"standard", "fine", "gpt-image-2.5-flare", "gpt-image-2.5-sunburst"},
		},
		{
			name: "image generation complexity enumerates levels",
			path: "/v1/images/generations", body: generationBody(`,"complexity":"ultra"`),
			wantCode: "invalid_image_request", wantParam: "complexity",
			mustMention: []string{"low, medium, high"},
		},
		{
			name: "image edit requires an images array",
			path: "/v1/images/edits", body: `{"prompt":"make it blue"}`,
			wantCode: "missing_required_parameter", wantParam: "images",
			mustMention: []string{"1-5", "image_url"},
		},
		{
			name: "image edit mask shape is explained",
			path: "/v1/images/edits", body: editBody(`,"mask":"m"`),
			wantCode: "invalid_image_request", wantParam: "mask",
			mustMention: []string{"image/png;base64"},
		},
		{
			name:     "image edit data URL shape is explained",
			path:     "/v1/images/edits",
			body:     `{"prompt":"make it blue","images":[{"image_url":"https://example.org/a.png"}]}`,
			wantCode: "invalid_image_request", wantParam: "images[0]",
			mustMention: []string{"data:image/png;base64", "png, jpeg, webp, gif"},
		},
		{
			name: "image generation does not leak decoder internals",
			path: "/v1/images/generations", body: `{"prompt":"x","n":"two"}`,
			wantCode: "invalid_image_request", wantParam: "n",
			mustMention:  []string{"integer 1"},
			mustNotMatch: []string{"json:", "Go struct", "unmarshal"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, raw := postNative(t, srv.URL, tc.path, key, tc.body)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status=%d want 400 body=%s", resp.StatusCode, raw)
			}
			got := decodeRejection(t, []byte(raw))
			if got.Type != "invalid_request_error" {
				t.Errorf("type = %q, want invalid_request_error (%s)", got.Type, raw)
			}
			if got.Code != tc.wantCode {
				t.Errorf("code = %q, want %q (%s)", got.Code, tc.wantCode, raw)
			}
			if got.Param != tc.wantParam {
				t.Errorf("param = %q, want %q (%s)", got.Param, tc.wantParam, raw)
			}
			for _, want := range tc.mustMention {
				if !strings.Contains(got.Message, want) {
					t.Errorf("message %q does not mention %q", got.Message, want)
				}
			}
			for _, forbidden := range tc.mustNotMatch {
				if strings.Contains(got.Message, forbidden) {
					t.Errorf("message %q leaks decoder detail %q", got.Message, forbidden)
				}
			}
			if !strings.HasPrefix(got.Message, "[client] ") {
				t.Errorf("message must stay provenance-tagged: %q", got.Message)
			}
		})
	}
}

// TestParameterRejectionEdgeCases covers the paths a naive self-describing
// message gets wrong: encode/decode boundaries, caller-controlled size, and the
// multipart branch that the table test above does not reach.
func TestParameterRejectionEdgeCases(t *testing.T) {
	_, srv, _, _, key, _ := setupTestGatewayEnv(t, true, nil)

	t.Run("missing query is a missing parameter", func(t *testing.T) {
		resp, raw := postNative(t, srv.URL, "/v1/tools/search", key, `{}`)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
		}
		got := decodeRejection(t, []byte(raw))
		if got.Code != "missing_required_parameter" || got.Param != "query" {
			t.Fatalf("code=%q param=%q (%s)", got.Code, got.Param, raw)
		}
		if !strings.Contains(got.Message, `"query" is required`) {
			t.Fatalf("message = %q", got.Message)
		}
	})

	t.Run("blank query is an invalid value", func(t *testing.T) {
		resp, raw := postNative(t, srv.URL, "/v1/tools/search", key, `{"query":"   "}`)
		got := decodeRejection(t, []byte(raw))
		if resp.StatusCode != http.StatusBadRequest || got.Code != "invalid_request_parameter" || got.Param != "query" {
			t.Fatalf("status=%d code=%q param=%q (%s)", resp.StatusCode, got.Code, got.Param, raw)
		}
	})

	t.Run("malformed bodies keep the accepted list", func(t *testing.T) {
		for _, tc := range []struct {
			body        string
			wantMessage string
		}{
			{`null`, "query, count, need_content, localization, ori_question"},
			{`[]`, "query, count, need_content, localization, ori_question"},
			{`{"query":"x"} {}`, "exactly one JSON object"},
		} {
			resp, raw := postNative(t, srv.URL, "/v1/tools/search", key, tc.body)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("%s: status=%d body=%s", tc.body, resp.StatusCode, raw)
			}
			got := decodeRejection(t, []byte(raw))
			if got.Code != "invalid_json" || got.Param != "" {
				t.Fatalf("%s: code=%q param=%q (%s)", tc.body, got.Code, got.Param, raw)
			}
			if !strings.Contains(got.Message, tc.wantMessage) {
				t.Fatalf("%s: message = %q", tc.body, got.Message)
			}
		}
	})

	t.Run("field name case is still matched", func(t *testing.T) {
		// encoding/json matches field names case-insensitively, so a caller that
		// capitalizes a known field must not be rejected as an unknown parameter.
		resp, raw := postNative(t, srv.URL, "/v1/tools/search", key, `{"Query":"golang"}`)
		if resp.StatusCode == http.StatusBadRequest {
			t.Fatalf("case-insensitive field was rejected: %s", raw)
		}
	})

	t.Run("oversized parameter name is bounded", func(t *testing.T) {
		body := `{"` + strings.Repeat("k", 200000) + `":1,"query":"x"}`
		resp, raw := postNative(t, srv.URL, "/v1/tools/search", key, body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("status=%d", resp.StatusCode)
		}
		got := decodeRejection(t, []byte(raw))
		if len(got.Message) > 2*1024 {
			t.Fatalf("message grew to %d bytes", len(got.Message))
		}
		if len(got.Param) > 256 {
			t.Fatalf("param grew to %d bytes", len(got.Param))
		}
		if len(raw) > 8*1024 {
			t.Fatalf("response grew to %d bytes", len(raw))
		}
	})

	t.Run("echoed values are rune safe", func(t *testing.T) {
		resp, raw := postNative(t, srv.URL, "/v1/images/generations", key,
			`{"prompt":"x","size":"aaaaaaaaaaaaaaaaaaaaaa世bbbbbbbbbbbbbbbbbbbb"}`)
		got := decodeRejection(t, []byte(raw))
		if resp.StatusCode != http.StatusBadRequest || got.Code != "invalid_image_request" {
			t.Fatalf("status=%d code=%q (%s)", resp.StatusCode, got.Code, raw)
		}
		if !strings.Contains(got.Message, "世") || strings.Contains(got.Message, `\xe4`) {
			t.Fatalf("truncation split a rune: %q", got.Message)
		}
	})

	t.Run("multipart mask rejection is quoted once", func(t *testing.T) {
		resp, raw := postImageEditMultipart(t, srv.URL, key, "recolor", [][]byte{pngBytes(t)}, map[string]string{"mask": "m"})
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
		}
		got := decodeRejection(t, raw)
		if got.Code != "invalid_image_request" || got.Param != "mask" {
			t.Fatalf("code=%q param=%q (%s)", got.Code, got.Param, raw)
		}
		if strings.Contains(got.Message, `""mask""`) || strings.Contains(got.Message, `""`) {
			t.Fatalf("doubled quotes: %q", got.Message)
		}
		if !strings.Contains(got.Message, `"mask" must be a PNG file part`) {
			t.Fatalf("message = %q", got.Message)
		}
	})

	t.Run("count rejection names the real cap", func(t *testing.T) {
		_, raw := postNative(t, srv.URL, "/v1/tools/search", key, `{"query":"x","count":51}`)
		got := decodeRejection(t, []byte(raw))
		if !strings.Contains(got.Message, "at most 10 results") {
			t.Fatalf("message = %q", got.Message)
		}
	})
}
