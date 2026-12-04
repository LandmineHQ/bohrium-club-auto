package openai_test

import (
	"net/http"
	"strings"
	"testing"
)

// TestFetchEndpointParameterContract pins the caller surface of POST
// /v1/tools/fetch to the documented DeepSeek contract: exactly one property,
// `url`, a string of 1-8192 characters naming an absolute http:// or https://
// URL with a host and no credentials. Every other shape is rejected with a code
// and a field name the caller can act on, and the message enumerates the one
// accepted parameter so a model can correct itself without documentation.
func TestFetchEndpointParameterContract(t *testing.T) {
	_, srv, _, _, key, _ := setupTestGatewayEnv(t, true, nil)

	cases := []struct {
		name        string
		body        string
		wantCode    string
		wantParam   string
		mustMention []string
	}{
		{
			name: "missing url", body: `{}`,
			wantCode: "missing_required_parameter", wantParam: "url",
			mustMention: []string{"url", "http://", "https://"},
		},
		{
			name: "empty url", body: `{"url":""}`,
			wantCode: "missing_required_parameter", wantParam: "url",
			mustMention: []string{"url"},
		},
		{
			name: "null url", body: `{"url":null}`,
			wantCode: "missing_required_parameter", wantParam: "url",
			mustMention: []string{"url"},
		},
		{
			name: "numeric url", body: `{"url":123}`,
			wantCode: "invalid_request_parameter", wantParam: "url",
			mustMention: []string{"url", "a string"},
		},
		{
			name: "boolean url", body: `{"url":true}`,
			wantCode: "invalid_request_parameter", wantParam: "url",
			mustMention: []string{"url", "a string"},
		},
		{
			name: "object url", body: `{"url":{}}`,
			wantCode: "invalid_request_parameter", wantParam: "url",
			mustMention: []string{"url", "a string"},
		},
		{
			name: "array url", body: `{"url":["https://example.org/"]}`,
			wantCode: "invalid_request_parameter", wantParam: "url",
			mustMention: []string{"url"},
		},
		{
			name: "relative url", body: `{"url":"/article"}`,
			wantCode: "invalid_request_parameter", wantParam: "url",
			mustMention: []string{"absolute", "http://"},
		},
		{
			name: "schemeless host", body: `{"url":"example.org/article"}`,
			wantCode: "invalid_request_parameter", wantParam: "url",
			mustMention: []string{"absolute"},
		},
		{
			name: "non-http scheme", body: `{"url":"ftp://example.org/x"}`,
			wantCode: "invalid_request_parameter", wantParam: "url",
			mustMention: []string{"http://", "https://"},
		},
		{
			name: "file scheme", body: `{"url":"file:///etc/passwd"}`,
			wantCode: "invalid_request_parameter", wantParam: "url",
			mustMention: []string{"http://", "https://"},
		},
		{
			name: "credentials in url", body: `{"url":"https://user:pw@example.org/"}`,
			wantCode: "invalid_request_parameter", wantParam: "url",
			mustMention: []string{"username/password"},
		},
		{
			name: "url without host", body: `{"url":"https:///article"}`,
			wantCode: "invalid_request_parameter", wantParam: "url",
			mustMention: []string{"host"},
		},
		{
			name: "url beyond the documented length", body: `{"url":"https://example.org/` + strings.Repeat("a", 8200) + `"}`,
			wantCode: "invalid_request_parameter", wantParam: "url",
			mustMention: []string{"8192"},
		},
		{
			name: "unknown parameter", body: `{"url":"https://example.org/","depth":2}`,
			wantCode: "unsupported_parameter", wantParam: "depth",
			mustMention: []string{"url", "accepted parameters"},
		},
		{
			name: "json null body", body: `null`,
			wantCode: "invalid_json", wantParam: "",
			mustMention: []string{"JSON object", "url"},
		},
		{
			name: "json array body", body: `[]`,
			wantCode: "invalid_json", wantParam: "",
			mustMention: []string{"JSON object"},
		},
		{
			name: "two json objects", body: `{"url":"https://a.example/"}{"url":"https://b.example/"}`,
			wantCode: "invalid_json", wantParam: "",
			mustMention: []string{"exactly one"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, raw := postNative(t, srv.URL, "/v1/tools/fetch", key, tc.body)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status=%d want 400 body=%s", resp.StatusCode, raw)
			}
			got := decodeRejection(t, []byte(raw))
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
			for _, forbidden := range []string{"json:", "Go struct", "unmarshal"} {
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
