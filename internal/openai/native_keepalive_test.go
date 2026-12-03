package openai_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"bohrium-club-auto/internal/openai"
)

// onePixelPNG is a real 1x1 PNG, so the edit endpoint's magic-byte sniffing and
// the response decoder both see a supported image.
const onePixelPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="

// TestNativeEndpointsKeepCallerAliveDuringSlowUpstream covers the failure mode
// that broke image edits: a synchronous service that answers only after tens of
// seconds forced the caller (or its CDN) to abort a connection it had heard
// nothing on. Every native service endpoint must commit HTTP 200 plus a
// JSON-legal whitespace byte while the upstream is still working, then finish
// with exactly one valid JSON document.
func TestNativeEndpointsKeepCallerAliveDuringSlowUpstream(t *testing.T) {
	const (
		upstreamDelay  = 600 * time.Millisecond
		keepaliveDelay = 80 * time.Millisecond
	)

	cases := []struct {
		name     string
		path     string
		body     string
		upstream string
	}{
		{
			name: "images/generations", path: "/v1/images/generations",
			body:     `{"prompt":"draw a cat"}`,
			upstream: `{"created":1700000000,"data":[{"b64_json":"` + onePixelPNG + `"}],"size":"auto","quality":"medium"}`,
		},
		{
			name: "images/edits", path: "/v1/images/edits",
			body:     `{"prompt":"make it blue","images":[{"image_url":"data:image/png;base64,` + onePixelPNG + `"}]}`,
			upstream: `{"created":1700000000,"data":[{"b64_json":"` + onePixelPNG + `"}]}`,
		},
		{
			name: "tools/search", path: "/v1/tools/search",
			body:     `{"query":"quantum error correction","count":2}`,
			upstream: `{"search_result":[{"link":"https://example.org/a","title":"Paper","content":"A result"}]}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gw, srv, _, _, apiKey, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
				time.Sleep(upstreamDelay)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.upstream)
			})
			gw.SetPreHeaderKeepaliveDelay(keepaliveDelay)
			gw.SetKeepaliveInterval(40 * time.Millisecond)

			req, err := http.NewRequest(http.MethodPost, srv.URL+tc.path, strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+apiKey)
			req.Header.Set("Content-Type", "application/json")

			start := time.Now()
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("request failed before headers: %v", err)
			}
			defer resp.Body.Close()
			headersAt := time.Since(start)

			raw, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("reading body: %v", err)
			}
			bodyAt := time.Since(start)

			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", resp.StatusCode, raw)
			}
			// Headers must arrive from the keepalive, well before the upstream answers.
			if headersAt >= upstreamDelay/2 {
				t.Fatalf("headers arrived after %s: the caller waited for the upstream with no keepalive", headersAt)
			}
			if bodyAt < upstreamDelay {
				t.Fatalf("body arrived after %s, before the upstream could answer", bodyAt)
			}
			if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
				t.Fatalf("keepalive committed a non-JSON content type: %q", ct)
			}
			text := string(raw)
			if !strings.HasPrefix(text, " ") {
				t.Fatalf("keepalive byte missing before the body: %q", text)
			}
			var decoded map[string]any
			if err := json.Unmarshal([]byte(strings.TrimLeft(text, " ")), &decoded); err != nil {
				t.Fatalf("committed body is not one JSON document: %v in %q", err, text)
			}
			if len(decoded) == 0 {
				t.Fatalf("unexpected empty payload: %s", text)
			}
		})
	}
}

// TestNativeEndpointsKeepStatusForFastRejection guards the tradeoff of the
// keepalive: a quick upstream rejection still arrives with its real status
// because the keepalive delay has not elapsed yet.
func TestNativeEndpointsKeepStatusForFastRejection(t *testing.T) {
	gw, srv, st, _, apiKey, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"bad prompt"}}`)
	})
	// Longer than the time a fast rejection needs, so headers stay uncommitted.
	gw.SetPreHeaderKeepaliveDelay(2 * time.Second)

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/images/generations", strings.NewReader(`{"prompt":"draw a cat"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want the upstream's 400 (keepalive must not mask fast errors): %s", resp.StatusCode, raw)
	}
	var env openai.ErrorEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("expected an OpenAI error envelope, got %q", raw)
	}
	if env.Error.Origin != openai.OriginUpstream || env.Error.UpstreamStatus != http.StatusBadRequest {
		t.Fatalf("unexpected provenance: %+v", env.Error)
	}
	if requestID := resp.Header.Get("X-Request-Id"); requestID == "" || env.Error.RequestID != requestID {
		t.Fatalf("request ID mismatch: header=%q body=%q", requestID, env.Error.RequestID)
	}
	_ = st
}
