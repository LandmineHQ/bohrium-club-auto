package openai_test

import (
	"bytes"
	"context"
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

	"bohrium-club-auto/internal/openai"
	"bohrium-club-auto/internal/store"
)

// onePixelPNG is a real 1x1 PNG, so the edit endpoint's magic-byte sniffing and
// the response decoder both see a supported image.
const onePixelPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="

// Keepalive timings used by these tests. The upstream delay is deliberately an
// order of magnitude above the keepalive delay so a loaded machine cannot make a
// working keepalive look late.
const (
	testKeepaliveDelay = 80 * time.Millisecond
	testUpstreamDelay  = 2 * time.Second
	testHeaderDeadline = testUpstreamDelay / 2
)

func referenceImageBytes(t *testing.T) []byte {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(onePixelPNG)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestNativeEndpointsKeepCallerAliveDuringSlowUpstream covers the failure mode
// that broke image edits: a synchronous service that answers only after tens of
// seconds forced the caller (or its CDN) to abort a connection it had heard
// nothing on. Every native service endpoint must commit HTTP 200 plus a
// JSON-legal whitespace byte while the upstream is still working.
func TestNativeEndpointsKeepCallerAliveDuringSlowUpstream(t *testing.T) {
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
				time.Sleep(testUpstreamDelay)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.upstream)
			})
			gw.SetPreHeaderKeepaliveDelay(testKeepaliveDelay)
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
			if headersAt >= testHeaderDeadline {
				t.Fatalf("headers arrived after %s: the caller waited for the upstream with no keepalive", headersAt)
			}
			if bodyAt < testUpstreamDelay {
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

// TestNativeEndpointsProtectTheResponseBodyRead covers the second silent window:
// a service may send its 200 headers early and then spend the whole generation
// time producing the body. A keepalive that stopped at the headers would leave
// that window unprotected.
func TestNativeEndpointsProtectTheResponseBodyRead(t *testing.T) {
	gw, srv, _, _, apiKey, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		time.Sleep(testUpstreamDelay)
		_, _ = io.WriteString(w, `{"created":1700000000,"data":[{"b64_json":"`+onePixelPNG+`"}]}`)
	})
	gw.SetPreHeaderKeepaliveDelay(testKeepaliveDelay)
	gw.SetKeepaliveInterval(40 * time.Millisecond)

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/images/generations", strings.NewReader(`{"prompt":"draw a cat"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")

	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	type readResult struct {
		chunk []byte
		err   error
	}
	first := make(chan readResult, 1)
	go func() {
		buf := make([]byte, 4096)
		n, rerr := resp.Body.Read(buf)
		first <- readResult{chunk: buf[:n], err: rerr}
	}()

	var heard readResult
	select {
	case heard = <-first:
	case <-time.After(testHeaderDeadline):
		t.Fatalf("no byte arrived within %s while the upstream was still producing the body: the body read is unprotected", testHeaderDeadline)
	}
	heardAt := time.Since(start)
	if heard.err != nil {
		t.Fatalf("first body read failed: %v", heard.err)
	}
	if len(heard.chunk) == 0 {
		t.Fatal("first body read returned no bytes")
	}
	if heardAt >= testUpstreamDelay/2 {
		t.Fatalf("first byte of the body arrived after %s: that is the upstream payload, not a keepalive", heardAt)
	}

	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	total := time.Since(start)
	if total < testUpstreamDelay {
		t.Fatalf("body completed after %s, before the upstream wrote it", total)
	}
	body := strings.TrimLeft(string(heard.chunk)+string(rest), " ")
	var decoded map[string]any
	if err := json.Unmarshal([]byte(body), &decoded); err != nil {
		t.Fatalf("keepalive bytes and payload are not one JSON document: %v in %q", err, body)
	}
	if _, ok := decoded["data"]; !ok {
		t.Fatalf("missing image payload: %s", body)
	}
}

// TestNativeCommittedRejectionKeepsBodyShape pins the client contract once the
// keepalive has committed: the status is 200, so the failure has to be readable
// from the body, with the same provenance the caller would get from a 4xx.
func TestNativeCommittedRejectionKeepsBodyShape(t *testing.T) {
	gw, srv, st, _, apiKey, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(500 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"bad prompt"}}`)
	})
	gw.SetPreHeaderKeepaliveDelay(testKeepaliveDelay)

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
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("a committed response keeps 200, got %d: %s", resp.StatusCode, raw)
	}
	body := strings.TrimLeft(string(raw), " ")
	var env openai.ErrorEnvelope
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		t.Fatalf("committed body is not an error envelope: %v in %q", err, body)
	}
	if env.Error.Origin != openai.OriginUpstream || env.Error.Stage == "" || fmt.Sprint(env.Error.Code) == "" || env.Error.RequestID == "" {
		t.Fatalf("committed rejection lost its provenance: %+v", env.Error)
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatal(err)
	}
	if _, ok := payload["data"]; ok {
		t.Fatal("committed rejection must not claim a data payload")
	}
	// The usage row keeps the upstream's own status so analytics stay truthful.
	logs := st.RecentGatewayUsage(5)
	if len(logs) != 1 || logs[0].Status != http.StatusBadRequest || logs[0].UpstreamStatus != http.StatusBadRequest {
		t.Fatalf("committed rejection was not recorded with the upstream status: %+v", logs)
	}
}

// TestNativeCommittedRejectionRefusesFailover proves the status line is not
// retried once it is on the wire, and that a late 401 still retires the account
// from the pool so the next caller does not pay the same delay again.
func TestNativeCommittedRejectionRefusesFailover(t *testing.T) {
	var calls atomic.Int32
	gw, srv, st, _, apiKey, _ := setupTestGatewayEnvWithPolicy(t, false, nil, func(w http.ResponseWriter, r *http.Request) {
		// Settlement and catalog calls also reach this handler; only count the
		// image call itself, which is what a failover would repeat.
		if strings.Contains(r.URL.Path, "images/") {
			calls.Add(1)
		}
		time.Sleep(400 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"message":"token expired"}}`)
	})
	gw.SetPreHeaderKeepaliveDelay(testKeepaliveDelay)
	first, _, err := st.UpsertAccountFromAuth(store.AuthState{
		Token: "tok-primary", UserID: 700001, Nickname: "Primary", ExpiresAt: time.Now().Add(time.Hour),
	}, "Primary")
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := st.UpsertAccountFromAuth(store.AuthState{
		Token: "tok-secondary", UserID: 700002, Nickname: "Secondary", ExpiresAt: time.Now().Add(time.Hour),
	}, "Secondary")
	if err != nil {
		t.Fatal(err)
	}
	_ = st.UpdateAccountBalance(first.ID, 5000, 0, 0)
	_ = st.UpdateAccountBalance(second.ID, 5000, 0, 0)
	if err := st.SetPoolMembership([]string{first.ID, second.ID}); err != nil {
		t.Fatal(err)
	}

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
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want a committed 200: %s", resp.StatusCode, raw)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream was called %d times: a committed response must not fail over", got)
	}
	var escalated bool
	for _, acc := range []string{first.ID, second.ID} {
		if a, ok, err := st.GetAccount(acc); err == nil && ok && a.HealthStatus == "expired" {
			escalated = true
		}
	}
	if !escalated {
		t.Fatal("a late 401 did not retire the account from the pool")
	}
}

// TestNativeEditMultipartSurvivesSlowUpstream covers the OpenAI multipart form,
// which is the contract real clients send for edits.
func TestNativeEditMultipartSurvivesSlowUpstream(t *testing.T) {
	gw, srv, _, _, apiKey, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(testUpstreamDelay)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"created":1700000000,"data":[{"b64_json":"`+onePixelPNG+`"}]}`)
	})
	gw.SetPreHeaderKeepaliveDelay(testKeepaliveDelay)
	gw.SetKeepaliveInterval(40 * time.Millisecond)

	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	if err := mw.WriteField("prompt", "make it blue"); err != nil {
		t.Fatal(err)
	}
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", `form-data; name="image"; filename="reference.png"`)
	header.Set("Content-Type", "image/png")
	part, err := mw.CreatePart(header)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(referenceImageBytes(t)); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/images/edits", bytes.NewReader(form.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", mw.FormDataContentType())

	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	headersAt := time.Since(start)
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.StatusCode, raw)
	}
	if headersAt >= testHeaderDeadline {
		t.Fatalf("multipart edit waited %s for headers with no keepalive", headersAt)
	}
	if !strings.HasPrefix(string(raw), " ") {
		t.Fatalf("keepalive byte missing before the body: %q", raw)
	}
}

// TestNativeClientDisconnectDuringKeepaliveStaysSilent keeps a caller that gave
// up from being handed an error it never asked for, and still records the 499.
func TestNativeClientDisconnectDuringKeepaliveStaysSilent(t *testing.T) {
	gw, srv, st, _, apiKey, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(asyncSettleBudget):
		}
	})
	gw.SetPreHeaderKeepaliveDelay(testKeepaliveDelay)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/images/generations", strings.NewReader(`{"prompt":"draw a cat"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")

	done := make(chan struct{})
	committed := make(chan struct{}, 1)
	var received []byte
	go func() {
		defer close(done)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return
		}
		// Response headers arrive once the keepalive commits; only then is a hang
		// up meaningful.
		committed <- struct{}{}
		received, _ = io.ReadAll(io.LimitReader(resp.Body, 64))
		_ = resp.Body.Close()
	}()
	select {
	case <-committed:
	case <-time.After(asyncSettleBudget):
		t.Fatal("the keepalive never committed, so nothing was there to disconnect from")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(asyncSettleBudget):
		t.Fatal("client did not return after cancelling")
	}
	if strings.Contains(string(received), "error") {
		t.Fatalf("a disconnected caller must not receive an error body: %q", received)
	}
	deadline := time.Now().Add(asyncSettleBudget)
	for {
		logs := st.RecentGatewayUsage(2)
		if len(logs) == 1 {
			if logs[0].Status != 499 || logs[0].ErrorOrigin != store.ErrorOriginClient {
				t.Fatalf("client disconnect recorded as %d/%s", logs[0].Status, logs[0].ErrorOrigin)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("client disconnect was not recorded: %+v", logs)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestNativeFastRejectionKeepsStatusAndRetryAfter guards the tradeoff of the
// keepalive: a quick rejection still arrives with its real status and backoff.
func TestNativeFastRejectionKeepsStatusAndRetryAfter(t *testing.T) {
	gw, srv, st, _, apiKey, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"slow down"}}`)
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
	var env openai.ErrorEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("expected a plain error envelope, got %q", raw)
	}
	if env.Error.Origin == "" || env.Error.RequestID == "" {
		t.Fatalf("unexpected provenance: %+v", env.Error)
	}
	if resp.Header.Get("Retry-After") != "7" {
		t.Fatalf("uncommitted rejection lost Retry-After: %v", resp.Header)
	}
	if requestID := resp.Header.Get("X-Request-Id"); requestID == "" || env.Error.RequestID != requestID {
		t.Fatalf("request ID mismatch: header=%q body=%q", requestID, env.Error.RequestID)
	}
	_ = st
}
