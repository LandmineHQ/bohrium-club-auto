package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestErrorRegistryIsSelfConsistent guards the classification table: every code
// must carry a valid origin, stage, HTTP status, OpenAI type, and message.
func TestErrorRegistryIsSelfConsistent(t *testing.T) {
	validOrigins := map[string]bool{OriginClient: true, OriginGateway: true, OriginUpstream: true}
	validStages := map[string]bool{
		StageIngress: true, StageDecode: true, StageAdmission: true, StageModel: true,
		StageValidate: true, StageTranslate: true, StageCatalog: true, StagePreflight: true,
		StageTransport: true, StageUpstreamResponse: true, StageStream: true,
		StageStorage: true, StageInternal: true,
	}
	for code, spec := range errRegistry {
		if strings.TrimSpace(code) == "" {
			t.Fatal("registry contains an empty code")
		}
		if !validOrigins[spec.origin] {
			t.Fatalf("%s: invalid origin %q", code, spec.origin)
		}
		if !validStages[spec.stage] {
			t.Fatalf("%s: invalid stage %q", code, spec.stage)
		}
		if spec.status < 400 || spec.status > 599 {
			t.Fatalf("%s: status %d is not an error status", code, spec.status)
		}
		if strings.TrimSpace(spec.typ) == "" || strings.TrimSpace(spec.message) == "" {
			t.Fatalf("%s: type or message is empty", code)
		}
	}
	for _, code := range []string{"unsupported_input_modality", "empty_pool", "upstream_transport_error", "invalid_api_key"} {
		if _, ok := errRegistry[code]; !ok {
			t.Fatalf("registry is missing %q", code)
		}
	}
}

// TestPublicErrorCarriesOriginTag checks the client-facing message prefix, the
// machine-readable origin/stage pair, and the localized param.
func TestPublicErrorCarriesOriginTag(t *testing.T) {
	cases := []struct {
		code       string
		wantOrigin string
		wantPrefix string
	}{
		{"unsupported_input_modality", OriginGateway, "[club-auto] "},
		{"invalid_api_key", OriginClient, "[client] "},
		{"upstream_invalid_request", OriginUpstream, "[upstream] "},
		{"empty_pool", OriginGateway, "[club-auto] "},
	}
	for _, tc := range cases {
		e := newGatewayError(tc.code).WithParam("messages[0].content[1]")
		if e.Origin != tc.wantOrigin {
			t.Fatalf("%s: origin = %q, want %q", tc.code, e.Origin, tc.wantOrigin)
		}
		msg := e.PublicMessage()
		if !strings.HasPrefix(msg, tc.wantPrefix) {
			t.Fatalf("%s: message %q must start with %q", tc.code, msg, tc.wantPrefix)
		}
		if !strings.Contains(msg, "messages[0].content[1]") {
			t.Fatalf("%s: message %q lost the offending param", tc.code, msg)
		}
	}
}

// TestInboundCaptureRedactsImagePayloads ensures failed-request evidence never
// stores image bytes or credentials.
func TestInboundCaptureRedactsImagePayloads(t *testing.T) {
	body := `{
		"model":"dspro-high",
		"messages":[{"role":"user","content":[
			{"type":"text","text":"describe"},
			{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgoAAAANSUhEUg=="}}
		]}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer sk-brm-secret-value")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "provenance-test")

	cap := buildInboundCapture(req, []byte(body), captureFull, defaultCaptureMaxBytes)
	if cap == nil || cap.Parsed == nil {
		t.Fatal("expected a parsed capture")
	}
	if len(cap.Parsed.Images) != 1 || cap.Parsed.Images[0].Path != "messages[0].content[1]" || cap.Parsed.Images[0].Kind != "data_url" {
		t.Fatalf("unexpected image summary: %+v", cap.Parsed.Images)
	}
	if !cap.AuthPresent {
		t.Fatal("capture must record that credentials were present without storing them")
	}
	raw, err := json.Marshal(cap)
	if err != nil {
		t.Fatalf("marshal capture: %v", err)
	}
	text := string(raw)
	if strings.Contains(text, "iVBORw0KGgo") {
		t.Fatalf("capture leaked image bytes: %s", text)
	}
	if strings.Contains(text, "sk-brm-secret-value") {
		t.Fatalf("capture leaked the API key: %s", text)
	}
	if !strings.Contains(text, "[image:") {
		t.Fatalf("capture should summarize the image: %s", text)
	}
}

// TestInboundCaptureSurvivesInvalidJSON keeps evidence for decode-stage failures.
func TestInboundCaptureSurvivesInvalidJSON(t *testing.T) {
	body := `{"model":"dspro-high","messages":[`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	cap := buildInboundCapture(req, []byte(body), captureFull, defaultCaptureMaxBytes)
	if cap == nil {
		t.Fatal("expected a capture for an unparsable body")
	}
	if cap.Parsed != nil {
		t.Fatal("an unparsable body must not produce a parsed shape")
	}
	if !strings.Contains(cap.BodyExcerpt, "dspro-high") {
		t.Fatalf("full capture must keep a redacted excerpt, got %q", cap.BodyExcerpt)
	}
	if cap.BodySHA256 == "" || cap.BodyBytes == 0 {
		t.Fatalf("capture must fingerprint the body: %+v", cap)
	}
}

// TestCaptureOffStoresNothing honours the opt-out policy.
func TestCaptureOffStoresNothing(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"x"}`))
	if cap := buildInboundCapture(req, []byte(`{"model":"x"}`), captureOff, defaultCaptureMaxBytes); cap != nil {
		t.Fatalf("capture policy off must store nothing, got %+v", cap)
	}
}

// TestCaptureRedactsNestedAndRawBinaryShapes covers payloads that key-based
// redaction alone would store verbatim: data URIs under non-image keys, base64
// blobs, an unparsable body, and credential query parameters.
func TestCaptureRedactsNestedAndRawBinaryShapes(t *testing.T) {
	const encoded = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="
	cases := []struct {
		name string
		body string
	}{
		{"image part", `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + encoded + `"}}]}]}`},
		{"input_file file_data", `{"input":[{"type":"input_file","file_data":"data:application/pdf;base64,` + encoded + `"}]}`},
		{"source data", `{"input":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + encoded + `"}}]}`},
		{"b64_json", `{"data":[{"b64_json":"` + encoded + `"}]}`},
		{"tool content", `{"messages":[{"role":"tool","tool_call_id":"call_1","content":"data:image/png;base64,` + encoded + `"}]}`},
		{"unparsable body", `{"messages":[{"role":"user","content":"data:image/png;base64,` + encoded + `"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			cap := buildInboundCapture(req, []byte(tc.body), captureFull, defaultCaptureMaxBytes)
			if cap == nil {
				t.Fatal("expected a capture")
			}
			raw, err := json.Marshal(cap)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			text := string(raw)
			if strings.Contains(text, encoded[:48]) {
				t.Fatalf("%s: captured inline binary payload: %s", tc.name, text)
			}
			if !strings.Contains(text, "[") {
				t.Fatalf("%s: expected a redaction marker: %s", tc.name, text)
			}
		})
	}
}

// TestCaptureRedactsCredentialQueryParams keeps API keys out of the evidence.
func TestCaptureRedactsCredentialQueryParams(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions?api_key=sk-brm-secret&model=x&token=abc", strings.NewReader(`{"model":"x"}`))
	cap := buildInboundCapture(req, []byte(`{"model":"x"}`), captureFull, defaultCaptureMaxBytes)
	if cap == nil {
		t.Fatal("expected a capture")
	}
	if strings.Contains(cap.Query, "sk-brm-secret") || strings.Contains(cap.Query, "abc") {
		t.Fatalf("query leaked credentials: %q", cap.Query)
	}
	if !strings.Contains(cap.Query, "model=x") {
		t.Fatalf("query lost harmless parameters: %q", cap.Query)
	}
}

func TestCaptureRedactsCredentialsEmbeddedInURLValues(t *testing.T) {
	body := `{"url":"https://public.example/page?token=secret&safe=ok","nested":"https://public.example/?api%5Fkey=hidden","redirect":"https://public.example/?safe=x;token=semicolon-secret&next=https%3A%2F%2Fevil.example%2F%3Ftoken%3Dnested-secret"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/tools/fetch", strings.NewReader(body))
	cap := buildInboundCapture(req, []byte(body), captureFull, defaultCaptureMaxBytes)
	if cap == nil {
		t.Fatal("expected a capture")
	}
	if strings.Contains(cap.BodyExcerpt, "secret") || strings.Contains(cap.BodyExcerpt, "hidden") || strings.Contains(cap.BodyExcerpt, "nested-secret") || strings.Contains(cap.BodyExcerpt, "semicolon-secret") {
		t.Fatalf("URL credentials leaked in capture: %q", cap.BodyExcerpt)
	}
	if !strings.Contains(cap.BodyExcerpt, "safe") || !strings.Contains(cap.BodyExcerpt, "redacted") {
		t.Fatalf("URL redaction lost safe query or marker: %q", cap.BodyExcerpt)
	}
	upstream, _ := upstreamExcerpt([]byte(`upstream failed at https://public.example/?token=secret`))
	if strings.Contains(upstream, "secret") {
		t.Fatalf("credential leaked from raw upstream excerpt: %q", upstream)
	}
	userinfo := redactStringValue("https://user:password@public.example/page")
	if strings.Contains(userinfo, "password") || strings.Contains(userinfo, "user") {
		t.Fatalf("URL userinfo leaked: %q", userinfo)
	}
}

// TestEvidenceKeepsBodiesAboveLegacyCap locks the regression that motivated the
// 20 MiB default: a conversation whose redacted body and upstream payload both
// exceed the old 256 KiB ceiling must still store both. Per-string redaction caps
// any single value at 512 bytes, so the volume here comes from item count, which
// is exactly the shape of a long tool-using run.
func TestEvidenceKeepsBodiesAboveLegacyCap(t *testing.T) {
	const sentinel = "LAST_TOOL_OUTPUT_KEEP"
	// 900 tool results with 400-character outputs redact to well over 256 KiB
	// while staying far below the 20 MiB default.
	const items = 900
	// Filler must contain spaces: a long run of one alphanumeric character
	// matches the inline-base64 redaction and would be elided instead of kept.
	output := strings.Repeat("result ok ", 40)
	var body strings.Builder
	body.WriteString(`{"model":"kimi-k3.1-pro","input":[`)
	for i := 0; i < items; i++ {
		if i > 0 {
			body.WriteString(",")
		}
		item := output
		if i == items-1 {
			item = sentinel + " " + output
		}
		fmt.Fprintf(&body, `{"type":"function_call_output","call_id":"call_%d","output":%q}`, i, item)
	}
	body.WriteString(`]}`)
	inboundBody := body.String()
	upstreamPayload := strings.Replace(inboundBody, `"input"`, `"messages"`, 1)

	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(inboundBody))
	req.Header.Set("Content-Type", "application/json")
	inbound := buildInboundCapture(req, []byte(inboundBody), captureFull, defaultCaptureMaxBytes)
	upReq := newUpstreamRequestCapture("/chat/completions", []byte(upstreamPayload), "", "", captureFull, defaultCaptureMaxBytes)
	upResp := &upstreamResponseCapture{Status: 400, BodyExcerpt: `{"error":{"code":"invalid_request"}}`}
	attempts := []attemptRecord{{Attempt: 1, Origin: OriginUpstream, Stage: StageUpstreamResponse, Code: "upstream_invalid_request"}}
	if inbound == nil || upReq == nil {
		t.Fatal("expected both captures")
	}
	if inbound.Truncated || upReq.Truncated {
		t.Fatalf("the redacted bodies must fit the default per-capture limit (inbound=%v upstream=%v)", inbound.Truncated, upReq.Truncated)
	}

	reqJSON, upReqJSON, upRespJSON, chainJSON := marshalEvidence(inbound, upReq, upResp, attempts)
	total := len(reqJSON) + len(upReqJSON) + len(upRespJSON) + len(chainJSON)
	if total <= 256*1024 {
		t.Fatalf("evidence total %d must exceed the legacy 256 KiB ceiling for this case", total)
	}
	if reqJSON == "" || upReqJSON == "" || upRespJSON == "" || chainJSON == "" {
		t.Fatal("every evidence document must survive serialization")
	}
	if inbound.BodyExcerpt == "" || upReq.PayloadExcerpt == "" || upResp.BodyExcerpt == "" {
		t.Fatal("serialization must not clear excerpts")
	}
	if !strings.Contains(upReq.PayloadExcerpt, sentinel) {
		t.Fatal("the last tool output must remain retrievable from the upstream payload")
	}
	if !strings.Contains(inbound.BodyExcerpt, sentinel) {
		t.Fatal("the last tool output must remain retrievable from the caller body")
	}
	for name, doc := range map[string]string{"request": reqJSON, "upstream_request": upReqJSON, "upstream_response": upRespJSON} {
		if !json.Valid([]byte(doc)) {
			t.Fatalf("%s evidence is not valid JSON", name)
		}
	}
}

// TestCapturePerExcerptLimitIsIndependent pins the two-excerpt model: each
// excerpt is bounded only by its own limit, so a large upstream payload can
// never empty the caller body (or the reverse).
func TestCapturePerExcerptLimitIsIndependent(t *testing.T) {
	const limit = 8192
	// Redaction caps each string at 512 bytes, so the document is grown by item
	// count until it is comfortably larger than the limit under test.
	var body strings.Builder
	body.WriteString(`{"model":"m","messages":[`)
	for i := 0; i < 60; i++ {
		if i > 0 {
			body.WriteString(",")
		}
		fmt.Fprintf(&body, `{"role":"tool","tool_call_id":"call_%d","content":%q}`, i, strings.Repeat("tool output ", 30))
	}
	body.WriteString(`]}`)
	payload := body.String()

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(payload))
	inbound := buildInboundCapture(req, []byte(payload), captureFull, limit)
	upReq := newUpstreamRequestCapture("/chat/completions", []byte(payload), "", "", captureFull, limit)
	if inbound == nil || upReq == nil {
		t.Fatal("expected both captures")
	}
	for name, excerpt := range map[string]string{"inbound": inbound.BodyExcerpt, "upstream": upReq.PayloadExcerpt} {
		if excerpt == "" {
			t.Fatalf("%s excerpt was dropped instead of bounded", name)
		}
		if len(excerpt) > limit+128 {
			t.Fatalf("%s excerpt %d bytes exceeds limit %d", name, len(excerpt), limit)
		}
	}
	if !inbound.Truncated || !upReq.Truncated {
		t.Fatalf("both captures must report truncation (inbound=%v upstream=%v)", inbound.Truncated, upReq.Truncated)
	}
}

// TestInbandUpstreamErrorsAreClassified ensures a failure reported inside a 200
// stream is labelled upstream rather than as a generic aggregation fault.
func TestInbandUpstreamErrorsAreClassified(t *testing.T) {
	err := newInbandUpstreamError("model refused the request")
	if e := streamFailure(context.Background(), err); e.Code != "upstream_error" || e.Origin != OriginUpstream {
		t.Fatalf("streamFailure = %s/%s", e.Origin, e.Code)
	}
	if e := responseFailure(context.Background(), "stream_aggregate_error", err); e.Code != "upstream_error" {
		t.Fatalf("responseFailure = %s", e.Code)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if e := responseFailure(cancelled, "stream_aggregate_error", err); e.Code != "client_disconnected" {
		t.Fatalf("cancellation must outrank an in-band error, got %s", e.Code)
	}
}
