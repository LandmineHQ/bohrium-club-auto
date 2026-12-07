package bohrium

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"bohrium-club-auto/internal/chromehttp"
	"bohrium-club-auto/internal/store"
)

const protocolSessionID = "60bf9408-1b07-4b0c-8405-7adc28d930a4"
const protocolRunID = "4863cff9-98d5-4dcf-837c-b9c05d2b0d34"

type protocolAccountStore struct{ auth store.AuthState }

func (s *protocolAccountStore) GetAuth() store.AuthState           { return s.auth }
func (s *protocolAccountStore) SetAuth(auth store.AuthState) error { s.auth = auth; return nil }
func (s *protocolAccountStore) ClearAuth() error                   { s.auth = store.AuthState{}; return nil }
func (s *protocolAccountStore) AppendLog(store.RunLog) error       { return nil }
func (s *protocolAccountStore) StoreID() string                    { return "3bc3a288-f1b9-4c10-962a-8754ea150eae" }

func protocolClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	httpClient, err := chromehttp.New(chromehttp.Options{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	client := NewClient(httpClient, nil, &protocolAccountStore{auth: store.AuthState{Token: "offline-token", UserID: 42}})
	client.SetEndpoints(Endpoints{WWWBase: srv.URL, SigmaLLMBase: srv.URL, AgentBase: srv.URL, PlatformBase: srv.URL})
	return client
}

func assertProtocolNativeHeaders(t *testing.T, r *http.Request) {
	t.Helper()
	if r.Header.Get("Authorization") != "Bearer offline-token" {
		t.Errorf("authorization = %q", r.Header.Get("Authorization"))
	}
	if r.Header.Get("User-Agent") != "" || r.Header.Get("Sec-CH-UA") != "" {
		t.Errorf("browser fingerprint leaked into native request: %v", r.Header)
	}
	if !IsValidTraceparent(r.Header.Get("traceparent")) {
		t.Errorf("traceparent = %q", r.Header.Get("traceparent"))
	}
}

func TestSciXBillingEnvelopeAndNumericVariants(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		wantErr    bool
	}{
		{"bare", `{"rounds":[{"rootRunId":"r","actualAmount":"3","financeOrderId":"9007199254740993","amount":{"status":"2","totalAmount":"3"},"calls":[{"exactAmount":0.125}]}]}`, 200, false},
		{"wrapped", `{"code":"200","data":{"rounds":[{"rootRunId":"r","actualAmount":3,"financeOrderId":9007199254740993,"amount":{"status":2,"totalAmount":3},"calls":[{"exactAmount":"0.125"}]}]}}`, 200, false},
		{"business failure", `{"code":500,"data":{"rounds":[]}}`, 200, true},
		{"http failure", `{"rounds":[]}`, 503, true},
		{"malformed", `{`, 200, true},
		{"fractional settlement", `{"rounds":[{"actualAmount":"1.5"}]}`, 200, true},
		{"missing settled amount", `{"rounds":[{"amount":{"status":2}}]}`, 200, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := protocolClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			rounds, err := client.GetSciXBillingRounds(context.Background(), []string{"r"})
			if (err != nil) != tc.wantErr {
				t.Fatalf("rounds=%+v error=%v", rounds, err)
			}
			if tc.wantErr {
				return
			}
			if len(rounds) != 1 || rounds[0].ActualAmount == nil || *rounds[0].ActualAmount != 3 || rounds[0].FinanceOrderID != 9007199254740993 || !rounds[0].Settled() {
				t.Fatalf("rounds = %+v", rounds)
			}
			if total, ok := rounds[0].PricedTotal(); !ok || total != 0.125 {
				t.Fatalf("price = %v, %v", total, ok)
			}
		})
	}
}

func TestSciXBillingQueryBatchAndEscaping(t *testing.T) {
	ids := []string{" ", "run?x=1&injected=yes", " run-1 ", "run-1"}
	for i := 2; i < 25; i++ {
		ids = append(ids, fmt.Sprintf("run-%d", i))
	}
	client := protocolClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/bohrapi/v1/sigma-search/api/v1/scix/llm/billing/sessions" {
			t.Errorf("request = %s %s", r.Method, r.URL)
		}
		if len(r.URL.Query()) != 1 || r.URL.Query().Get("injected") != "" {
			t.Errorf("query injection: %s", r.URL.RawQuery)
		}
		got := strings.Split(r.URL.Query().Get("rootRunIds"), ",")
		if len(got) != SciXBillingMaxBatch || got[0] != ids[1] || got[1] != "run-1" || got[19] != "run-19" {
			t.Errorf("batch = %v", got)
		}
		if strings.Contains(r.URL.RawQuery, "%2C") {
			t.Errorf("batch separators must be literal commas: %s", r.URL.RawQuery)
		}
		_, _ = io.WriteString(w, `{"rounds":[]}`)
	})
	if _, err := client.GetSciXBillingRounds(context.Background(), ids); err != nil {
		t.Fatal(err)
	}
}

func TestSciXBillingStateAndFinitePricing(t *testing.T) {
	zero, negative := int64(0), int64(-1)
	for _, tc := range []struct {
		name    string
		round   SciXBillingRound
		settled bool
	}{
		{"settled zero", SciXBillingRound{OrderState: "finished", ActualAmount: &zero}, true},
		{"amount alone is not terminal", SciXBillingRound{ActualAmount: &zero}, false},
		{"negative", SciXBillingRound{OrderState: "finished", ActualAmount: &negative}, false},
		{"creating placeholder", SciXBillingRound{OrderState: "creating", ActualAmount: &zero}, false},
		{"open with paid instalment", SciXBillingRound{OrderState: "open", ActualAmount: &zero}, false},
		{"open amount despite actual", SciXBillingRound{OrderState: "open", ActualAmount: &zero, Amount: &SciXBillingAmount{Status: 1, TotalAmount: 7}}, false},
		{"pending amount despite finished label", SciXBillingRound{OrderState: "finished", ActualAmount: &zero, Amount: &SciXBillingAmount{Status: 1, TotalAmount: 7}}, false},
		{"pending amount", SciXBillingRound{Amount: &SciXBillingAmount{Status: 1, TotalAmount: 7}}, false},
		{"settled amount", SciXBillingRound{Amount: &SciXBillingAmount{Status: 2, TotalAmount: 7}}, true},
		{"settled amount zero without actual", SciXBillingRound{Amount: &SciXBillingAmount{Status: 2, TotalAmount: 0}}, true},
		{"conflicting final fields", SciXBillingRound{OrderState: "finished", ActualAmount: &zero, Amount: &SciXBillingAmount{Status: 2, TotalAmount: 7}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.round.Settled() != tc.settled {
				t.Fatalf("Settled(%+v) = %v", tc.round, tc.round.Settled())
			}
		})
	}
	round := SciXBillingRound{Calls: []SciXBillingCall{{ExactAmount: "NaN"}, {ExactAmount: "+Inf"}, {ExactAmount: "-1"}, {ExactAmount: "0.25"}}}
	if total, ok := round.PricedTotal(); !ok || total != 0.25 {
		t.Fatalf("total = %v, %v", total, ok)
	}
	round.Calls = []SciXBillingCall{{ExactAmount: strconv.FormatFloat(math.MaxFloat64, 'g', -1, 64)}, {ExactAmount: strconv.FormatFloat(math.MaxFloat64, 'g', -1, 64)}}
	if total, ok := round.PricedTotal(); ok || total != 0 {
		t.Fatalf("overflow = %v, %v", total, ok)
	}
}

func TestFinishSciXRoundContractAndAcknowledgement(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		wantErr    bool
	}{
		{"bare", `{"accepted":true}`, 200, false},
		{"wrapped", `{"code":"0","data":{"accepted":true}}`, 200, false},
		{"not accepted", `{"accepted":false}`, 200, true},
		{"business failure", `{"code":500,"accepted":true}`, 200, true},
		{"malformed", `{`, 200, true},
		{"http failure", `{"accepted":true}`, 502, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := protocolClient(t, func(w http.ResponseWriter, r *http.Request) {
				assertProtocolNativeHeaders(t, r)
				if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/rounds/finish") {
					t.Errorf("request = %s %s", r.Method, r.URL)
				}
				if !strings.Contains(r.Header.Get("traceparent"), strings.ReplaceAll(protocolRunID, "-", "")) {
					t.Errorf("trace does not match run")
				}
				var payload map[string]any
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Error(err)
				}
				if payload["rootRunId"] != protocolRunID || payload["sessionId"] != protocolSessionID || payload["status"] != "failed" || payload["failedCallId"] != "failed-call" {
					t.Errorf("payload = %v", payload)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			accepted, err := client.FinishSciXRound(context.Background(), protocolRunID, protocolSessionID, "failed-call", "failed")
			if (err != nil) != tc.wantErr || accepted == tc.wantErr {
				t.Fatalf("accepted=%v error=%v", accepted, err)
			}
		})
	}
	if got := TraceparentForRun("00000000-0000-0000-0000-000000000000"); got != "" {
		t.Fatalf("all-zero trace = %q", got)
	}
}

// TestFinishSciXRoundCancelledOmitsFailedCallID pins the field rule upstream
// enforces: a cancelled round that carries failedCallId is rejected with HTTP 400
// "invalid billing finish", so only status "failed" may send it.
func TestFinishSciXRoundCancelledOmitsFailedCallID(t *testing.T) {
	var payload map[string]any
	client := protocolClient(t, func(w http.ResponseWriter, r *http.Request) {
		assertProtocolNativeHeaders(t, r)
		_ = json.NewDecoder(r.Body).Decode(&payload)
		_, _ = io.WriteString(w, `{"accepted":true,"refund":{"status":"none"}}`)
	})
	accepted, err := client.FinishSciXRound(context.Background(), protocolRunID, protocolSessionID, "call-abandoned", "cancelled")
	if err != nil || !accepted {
		t.Fatalf("accepted=%v error=%v", accepted, err)
	}
	if payload["status"] != "cancelled" {
		t.Fatalf("status = %v", payload["status"])
	}
	if value, present := payload["failedCallId"]; present && value != nil {
		t.Fatalf("cancelled round carried failedCallId = %v", value)
	}
}

// TestFinishSciXRoundTreatsFinishConflictAsSettled covers the second half of the
// leak: once a round carries a terminal state upstream, another finish can only
// conflict, and the caller must still release its own marker.
func TestFinishSciXRoundTreatsFinishConflictAsSettled(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		accepted   bool
		wantErr    bool
	}{
		{"terminal conflict", `{"error":{"code":"finish_conflict","message":"billing finish conflicts with saved terminal"}}`, true, false},
		{"unrelated conflict", `{"error":{"code":"concurrent_update","message":"conflict"}}`, false, true},
		{"non JSON conflict", `conflict`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := protocolClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusConflict)
				_, _ = io.WriteString(w, tc.body)
			})
			accepted, err := client.FinishSciXRound(context.Background(), protocolRunID, protocolSessionID, "", "completed")
			if accepted != tc.accepted || (err != nil) != tc.wantErr {
				t.Fatalf("accepted=%v error=%v", accepted, err)
			}
		})
	}
}

func TestSciXMirrorPreservesValidationDetails(t *testing.T) {
	client := protocolClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"Invalid mirror event payload","details":{"fieldErrors":{"workflow":["Unrecognized key: sessionId"]}}}`)
	})
	err := client.MirrorSciXSessionEvent(context.Background(), protocolSessionID, map[string]any{"type": "workflow_terminal"})
	if err == nil || !strings.Contains(err.Error(), "HTTP 400") || !strings.Contains(err.Error(), "Unrecognized key: sessionId") {
		t.Fatalf("mirror validation error = %v", err)
	}
}

func TestSciXMirrorAndTraceAcknowledgements(t *testing.T) {
	for _, tc := range []struct {
		name, body          string
		status              int
		mirrorErr, traceErr bool
	}{
		{"empty success", "", 204, false, false},
		{"success", `{}`, 200, false, false},
		{"business failure", `{"code":"503","message":"not accepted"}`, 200, true, true},
		{"error payload", `{"error":{"message":"rejected"}}`, 200, true, true},
		{"negative acknowledgement", `{"accepted":false}`, 200, true, true},
		{"negative success", `{"code":0,"success":false}`, 200, true, true},
		{"http failure", `{}`, 502, true, true},
		{"partial rejection", `{"partialSuccess":{"rejectedSpans":"1","errorMessage":"invalid span"}}`, 200, false, true},
		{"partial warning", `{"partialSuccess":{"rejectedSpans":"0","errorMessage":"warning"}}`, 200, false, false},
		{"invalid partial", `{"partialSuccess":"invalid"}`, 200, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := protocolClient(t, func(w http.ResponseWriter, r *http.Request) {
				assertProtocolNativeHeaders(t, r)
				if strings.Contains(r.URL.Path, "mirror") && r.Method != http.MethodPut {
					t.Errorf("mirror method = %s", r.Method)
				}
				if strings.Contains(r.URL.Path, "traces") && r.Method != http.MethodPost {
					t.Errorf("trace method = %s", r.Method)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			if err := client.MirrorSciXSession(context.Background(), protocolSessionID, "title", time.Now()); (err != nil) != tc.mirrorErr {
				t.Fatalf("mirror error = %v", err)
			}
			if err := client.MirrorSciXSessionEvent(context.Background(), protocolSessionID, map[string]any{"type": "workflow_started"}); (err != nil) != tc.mirrorErr {
				t.Fatalf("event error = %v", err)
			}
			if err := client.UploadSciXTracePayload(context.Background(), OTLPPacket{}, "invalid"); (err != nil) != tc.traceErr {
				t.Fatalf("trace error = %v", err)
			}
			if err := client.UploadSciXTraceSpans(context.Background(), OTLPPacket{}, ""); (err != nil) != tc.traceErr {
				t.Fatalf("trace spans error = %v", err)
			}
		})
	}
}

func TestSciXBillingPreflightBusinessEnvelope(t *testing.T) {
	for _, tc := range []struct {
		name, body       string
		status           int
		allowed, wantErr bool
	}{
		{"bare", `{"allowed":true}`, 200, true, false},
		{"wrapped", `{"code":0,"data":{"allowed":true}}`, 200, true, false},
		{"business failure", `{"code":500,"allowed":true}`, 200, false, true},
		{"missing decision", `{}`, 200, false, true},
		{"balance failure", `{"code":"BILLING_PHOTON_NOT_ENOUGH"}`, 200, false, false},
		{"http balance failure", `{"error":{"message":"insufficient"}}`, 402, false, false},
		{"http failure", `{}`, 503, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := protocolClient(t, func(w http.ResponseWriter, r *http.Request) {
				assertProtocolNativeHeaders(t, r)
				if r.Header.Get(SciXRuntimeHeader) != SciXRuntimeValue {
					t.Error("missing native runtime")
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			allowed, _, err := client.SciXBillingPreflight(context.Background(), "title", "invalid")
			if allowed != tc.allowed || (err != nil) != tc.wantErr {
				t.Fatalf("allowed=%v error=%v", allowed, err)
			}
		})
	}
}

func TestGenerateSciXTitleCatalogAndPrompt(t *testing.T) {
	question := "标题 \"带引号\"\n第二行"
	traceparent := TraceparentForRun(protocolRunID)
	client := protocolClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"configured-title","max_output_tokens":64}],"session_purposes":{"session-title":{"model":"configured-title"}}}`)
		case "/responses":
			assertProtocolNativeHeaders(t, r)
			if r.URL.Query().Get("tag") != SciXModelCatalogTag || r.Header.Get("traceparent") != traceparent {
				t.Errorf("title request = %s %v", r.URL, r.Header)
			}
			var payload struct {
				Model     string `json:"model"`
				Store     bool   `json:"store"`
				MaxTokens int    `json:"max_output_tokens"`
				Input     []struct {
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"input"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
				return
			}
			if payload.Model != "configured-title" || payload.Store || payload.MaxTokens != 64 {
				t.Errorf("payload = %+v", payload)
			}
			prompt := payload.Input[0].Content[0].Text
			var messages []struct{ Role, Text string }
			if err := json.Unmarshal([]byte(prompt[strings.Index(prompt, "["):]), &messages); err != nil || len(messages) != 1 || messages[0].Text != question {
				t.Errorf("title JSON = %q; decoded=%v error=%v", prompt, messages, err)
			}
			exec, ok := ParseSciXExecutionHeader(r.Header.Get(SciXExecutionHeader))
			if !ok || exec.RunID != protocolRunID || exec.SessionID != protocolSessionID || exec.Purpose != "session-title" {
				t.Errorf("execution = %+v", exec)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"标题\"}\n\n")
		default:
			http.NotFound(w, r)
		}
	})
	title, err := client.GenerateSciXTitle(context.Background(), protocolSessionID, protocolRunID, question, traceparent)
	if err != nil || title != "标题" {
		t.Fatalf("title=%q error=%v", title, err)
	}
}

type protocolErrorReader struct{}

func (protocolErrorReader) Read([]byte) (int, error) { return 0, errors.New("broken stream") }

func TestDecodeTitleStreamRejectsFailure(t *testing.T) {
	for _, reader := range []io.Reader{
		strings.NewReader("data: {\"type\":\"response.failed\",\"response\":{}}\n\n"),
		strings.NewReader("data: {\"error\":{\"message\":\"failed\"}}\n\n"),
		io.MultiReader(strings.NewReader("data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n"), protocolErrorReader{}),
		strings.NewReader("data: [DONE]\n\n"),
	} {
		if title, err := decodeTitleStream(reader); err == nil || title != "" {
			t.Fatalf("title=%q error=%v", title, err)
		}
	}
}

func TestSciXExecutionCanonicalIDsAndTime(t *testing.T) {
	client := NewClient(nil, nil, &protocolAccountStore{})
	incoming, _ := json.Marshal(SciXExecutionPayload{SessionID: " " + strings.ToUpper(protocolSessionID) + " ", RootSessionID: strings.ToUpper(protocolSessionID), RunID: strings.ToUpper(protocolRunID), RootRunID: strings.ToUpper(protocolRunID), CallID: strings.ToUpper(protocolSessionID), SessionCreatedAt: "invalid", StoreID: "foreign-store"})
	header := client.BuildSciXExecutionHeader(SciXExecOptions{
		IncomingHeader:   base64.RawURLEncoding.EncodeToString(incoming),
		RunID:            protocolRunID,
		RootRunID:        protocolRunID,
		SessionCreatedAt: "2026-11-28T18:00:00+08:00",
	})
	exec, ok := ParseSciXExecutionHeader(header)
	if !ok || exec.SessionID != protocolSessionID || exec.RootSessionID != protocolSessionID || exec.RunID != protocolRunID || exec.RootRunID != protocolRunID || exec.StoreID != client.store.StoreID() || exec.SessionCreatedAt != "2026-11-28T10:00:00.000Z" {
		t.Fatalf("execution = %+v", exec)
	}
	// The caller's callId must never survive; the envelope carries a freshly minted
	// canonical id so a foreign value cannot name the round or a failed call.
	if exec.CallID == strings.ToUpper(protocolSessionID) || !isCanonicalUUID(exec.CallID) {
		t.Fatalf("callId was inherited from the caller: %+v", exec)
	}
}

func TestDoSciXLLMRejectsEmptyExecution(t *testing.T) {
	var hits int
	client := protocolClient(t, func(w http.ResponseWriter, r *http.Request) {
		hits++
		_, _ = w.Write([]byte(`{}`))
	})
	// The desktop host has no path that invents an execution envelope, so an empty
	// header must fail locally instead of minting a run upstream never settles.
	if _, err := client.DoSciXLLM(context.Background(), "/chat/completions", []byte(`{}`), true, "", NewTraceparent()); err == nil {
		t.Fatal("empty x-scix-execution must be rejected")
	}
	if hits != 0 {
		t.Fatalf("upstream was called %d time(s) without an execution header", hits)
	}
}

func TestSciXCatalogPrimaryAgentModelAndPurpose(t *testing.T) {
	cat := &SciXModelCatalog{
		Data: []SciXModel{
			{ID: "dspro-high", API: "chat_completions", Presentation: &SciXModelPresentation{Visible: true, Default: true}},
			{ID: "kimi-k3", API: "chat_completions", Presentation: &SciXModelPresentation{Visible: true}},
			{ID: "future-visible", Presentation: &SciXModelPresentation{Visible: true}},
			{ID: "minimal-primary", API: "chat_completions"},
			{ID: "standard", API: "chat_completions", Presentation: &SciXModelPresentation{Visible: false}},
			{ID: "advanced", API: "chat_completions", Presentation: &SciXModelPresentation{Visible: false}},
			{ID: "summary", Hidden: true, Presentation: &SciXModelPresentation{Visible: false}},
			{ID: "title", Hidden: true, Presentation: &SciXModelPresentation{Visible: false}},
			{ID: "vision", Hidden: true, Presentation: &SciXModelPresentation{Visible: false}},
			{ID: "memory-compact", Hidden: true},
			{ID: "custom-summary"},
			{ID: "custom-vision"},
		},
		ImageDescribe: &SciXImageDescribe{Model: "custom-vision"},
		SessionPurposes: map[string]SciXSessionPurpose{
			"session-title":      {Model: "title"},
			"tool-batch-summary": {Model: "custom-summary"},
		},
	}

	wantPrimary := map[string]bool{
		"dspro-high":      true,
		"kimi-k3":         true,
		"future-visible":  true,
		"minimal-primary": true,
		"standard":        false,
		"advanced":        false,
		"summary":         false,
		"title":           false,
		"vision":          false,
		"memory-compact":  false,
		"custom-summary":  false,
		"custom-vision":   false,
	}
	wantPurpose := map[string]string{
		"dspro-high":      "",
		"kimi-k3":         "",
		"future-visible":  "",
		"minimal-primary": "",
		"standard":        "",
		"advanced":        "",
		"summary":         "tool-batch-summary",
		"title":           "session-title",
		"vision":          "read_image",
		"memory-compact":  "",
		"custom-summary":  "tool-batch-summary",
		"custom-vision":   "read_image",
	}

	for _, m := range cat.Data {
		if got := cat.IsPrimaryAgentModel(m); got != wantPrimary[m.ID] {
			t.Errorf("IsPrimaryAgentModel(%q) = %v, want %v", m.ID, got, wantPrimary[m.ID])
		}
		if got := cat.AuxiliaryPurpose(m.ID); got != wantPurpose[m.ID] {
			t.Errorf("AuxiliaryPurpose(%q) = %q, want %q", m.ID, got, wantPurpose[m.ID])
		}
	}
}
