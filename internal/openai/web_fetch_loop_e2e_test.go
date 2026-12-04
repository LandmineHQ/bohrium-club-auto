package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// webFetchLoopRequest is the /v1/responses body a desktop-style client sends when
// it forwards its native tool catalog: web_fetch is a plain function tool whose
// calls only the gateway can answer, because the client has no local
// implementation of the desktop side.
const webFetchLoopRequest = `{
  "model": "chat-model",
  "stream": true,
  "store": false,
  "tool_choice": "auto",
  "input": [{"type":"message","role":"user","content":[{"type":"input_text","text":"summarise https://example.org/report"}]}],
  "tools": [
    {"type":"function","name":"exec_command","description":"Run a command","parameters":{"type":"object","properties":{"cmd":{"type":"string"}},"required":["cmd"],"additionalProperties":false},"strict":false},
    {"type":"function","name":"web_fetch","description":"Read known web pages or PDFs.","parameters":{"type":"object","properties":{"urls":{"type":"array","items":{"type":"string"},"description":"1-100 absolute HTTP(S) URLs"}},"required":["urls"],"additionalProperties":false},"strict":false}
  ]
}`

// chatSSE renders chat-completion chunks as the upstream event stream.
func fetchLoopSSE(chunks ...string) string {
	var out strings.Builder
	for _, chunk := range chunks {
		out.WriteString("data: " + chunk + "\n\n")
	}
	out.WriteString("data: [DONE]\n\n")
	return out.String()
}

func fetchLoopChunk(delta, finish string) string {
	finishJSON := "null"
	if finish != "" {
		finishJSON = `"` + finish + `"`
	}
	return `{"id":"s1","object":"chat.completion.chunk","created":1700000001,"model":"chat-model","choices":[{"index":0,"delta":` + delta + `,"finish_reason":` + finishJSON + `}]}`
}

// TestWebFetchDeclarationStartsTheGatewayLoop proves the desktop declaration is
// recognized as a tool the gateway executes, so a call never reaches the caller
// that declared it.
func TestWebFetchDeclarationStartsTheGatewayLoop(t *testing.T) {
	plan := newResponsesToolPlan(decodeToolsFixture(t, `[
		{"type":"function","name":"web_fetch","description":"Read known web pages or PDFs.","parameters":{"type":"object","properties":{"urls":{"type":"array","items":{"type":"string"}}},"required":["urls"],"additionalProperties":false}}
	]`))

	if !plan.hasInternalTools() {
		t.Fatal("the desktop web_fetch declaration must start the gateway-side tool loop")
	}
	origin, ok := plan.origin(internalWebFetchTool)
	if !ok || !origin.Internal {
		t.Fatalf("web_fetch origin = %#v (found=%v), want a gateway-executed tool", origin, ok)
	}
	if !plan.isInternalToolName(internalWebFetchTool) {
		t.Fatal("web_fetch must be recognized as an internal tool name")
	}

	var fn map[string]any
	for _, raw := range plan.chatTools() {
		candidate := raw.(map[string]any)["function"].(map[string]any)
		if candidate["name"] == internalWebFetchTool {
			fn = candidate
		}
	}
	if fn == nil {
		t.Fatal("web_fetch was dropped from the forwarded tool list")
	}
	params, _ := fn["parameters"].(map[string]any)
	props, _ := params["properties"].(map[string]any)
	if _, ok := props["urls"].(map[string]any); !ok {
		t.Fatalf("web_fetch parameters = %#v, want a urls array", params)
	}
}

// TestCallerOwnedWebFetchFunctionIsNotHijacked keeps a same-named tool with its own
// schema on the caller's side of the boundary.
func TestCallerOwnedWebFetchFunctionIsNotHijacked(t *testing.T) {
	for _, tc := range []struct {
		name   string
		schema string
	}{
		{"singular url", `{"type":"object","properties":{"url":{"type":"string"}},"required":["url"]}`},
		{"extra property", `{"type":"object","properties":{"urls":{"type":"array","items":{"type":"string"}},"mode":{"type":"string"}},"required":["urls"],"additionalProperties":false}`},
		{"open object", `{"type":"object","properties":{"urls":{"type":"array","items":{"type":"string"}}},"required":["urls"]}`},
		{"open additional properties", `{"type":"object","properties":{"urls":{"type":"array","items":{"type":"string"}}},"required":["urls"],"additionalProperties":true}`},
		{"non-string items", `{"type":"object","properties":{"urls":{"type":"array","items":{"type":"integer"}}},"required":["urls"],"additionalProperties":false}`},
		{"not required", `{"type":"object","properties":{"urls":{"type":"array","items":{"type":"string"}}},"additionalProperties":false}`},
		{"extra required", `{"type":"object","properties":{"urls":{"type":"array","items":{"type":"string"}}},"required":["urls","mode"],"additionalProperties":false}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := newResponsesToolPlan(decodeToolsFixture(t, `[
				{"type":"function","name":"web_fetch","description":"my own tool","parameters":`+tc.schema+`}
			]`))

			if plan.hasInternalTools() {
				t.Fatal("a caller function with its own schema must stay caller-executed")
			}
			origin, ok := plan.origin("web_fetch")
			if !ok || origin.Internal {
				t.Fatalf("origin = %#v (found=%v), want a caller-owned tool", origin, ok)
			}
		})
	}
}

// TestResponsesNativePathDropsTheInternalFetch pins the same split that already
// applies to search: a model served by the responses-native endpoint has no loop,
// so it must not be offered a tool whose calls nothing would answer.
func TestResponsesNativePathDropsTheInternalFetch(t *testing.T) {
	plan := newResponsesToolPlan(decodeToolsFixture(t, `[
		{"type":"function","name":"web_fetch","parameters":{"type":"object","properties":{"urls":{"type":"array","items":{"type":"string"}}},"required":["urls"],"additionalProperties":false}}
	]`))
	for _, raw := range plan.responsesTools() {
		if item, _ := raw.(map[string]any); item["name"] == internalWebFetchTool {
			t.Fatal("the responses-native tool list must not carry a gateway-executed tool")
		}
	}
}

// TestWebFetchToolLoopAnswersInternally drives the whole feature through the real
// handler: the model asks for a page, the gateway reads it, the result is appended
// to the conversation, and the caller reads one stream that never mentions the
// internal call.
func TestWebFetchToolLoopAnswersInternally(t *testing.T) {
	var mu sync.Mutex
	var payloads []map[string]any
	upstream := func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/chat/completions") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		payloads = append(payloads, body)
		round := len(payloads)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if round == 1 {
			_, _ = io.WriteString(w, fetchLoopSSE(
				fetchLoopChunk(`{"role":"assistant","content":"Reading the page."}`, ""),
				fetchLoopChunk(`{"tool_calls":[{"index":0,"id":"call_fetch_1","type":"function","function":{"name":"web_fetch","arguments":"{\"urls\":[\"https://example.org/report\"]}"}}]}`, ""),
				fetchLoopChunk(`{}`, "tool_calls"),
			))
			return
		}
		_, _ = io.WriteString(w, fetchLoopSSE(
			fetchLoopChunk(`{"role":"assistant","content":"The report describes a record."}`, ""),
			fetchLoopChunk(`{}`, "stop"),
		))
	}

	gw, accountID, _, _ := newBillingReviewGateway(t, upstream)
	// The loop's own reader is injected so the test never depends on the
	// transport-level public-address policy, which correctly refuses loopback.
	var readURLs []string
	original := webPageFetchFunc
	t.Cleanup(func() { webPageFetchFunc = original })
	webPageFetchFunc = func(_ context.Context, _ webPageFetcher, rawURL string) (deepSeekFetchResponse, int, error) {
		mu.Lock()
		readURLs = append(readURLs, rawURL)
		mu.Unlock()
		return deepSeekFetchResponse{Title: "Annual report", Content: "# Findings\nA record was set."}, http.StatusOK, nil
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(webFetchLoopRequest))
	ctx := WithExplicitAccountID(req.Context(), accountID)
	req = req.WithContext(WithCallerKeyIdentity(ctx, "review-key", "Review"))
	rec := httptest.NewRecorder()
	gw.handleCreateResponse(rec, req)

	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, body)
	}
	if !strings.Contains(body, "The report describes a record.") {
		t.Fatalf("stream lost the model answer: %s", body)
	}
	// The envelope echoes the request's own tool declarations (buildResponseEnvelope),
	// so the assertion has to target a real emitted call item and its argument
	// events, not the echoed declaration list.
	if strings.Contains(body, "\"type\":\"function_call\"") || strings.Contains(body, "response.function_call_arguments") {
		t.Fatalf("the gateway-executed call leaked to the caller: %s", body)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(readURLs) != 1 || readURLs[0] != "https://example.org/report" {
		t.Fatalf("pages read = %v, want the requested URL", readURLs)
	}
	if len(payloads) != 2 {
		t.Fatalf("upstream calls = %d, want the answered round plus the final answer", len(payloads))
	}
	messages, _ := payloads[1]["messages"].([]any)
	var assistantCall, toolResult bool
	for _, raw := range messages {
		message, _ := raw.(map[string]any)
		if calls, ok := message["tool_calls"].([]any); ok && len(calls) > 0 {
			call := calls[0].(map[string]any)
			fn, _ := call["function"].(map[string]any)
			if fn["name"] != "web_fetch" || call["id"] != "call_fetch_1" {
				t.Fatalf("assistant call = %#v, want the internal fetch", call)
			}
			assistantCall = true
		}
		if message["role"] == "tool" {
			if message["tool_call_id"] != "call_fetch_1" {
				t.Fatalf("tool result call id = %v, want call_fetch_1", message["tool_call_id"])
			}
			content := fmt.Sprint(message["content"])
			if !strings.Contains(content, "https://example.org/report") || !strings.Contains(content, "A record was set.") {
				t.Fatalf("tool result = %#v, want the fetched page", message["content"])
			}
			if strings.Contains(content, "[upstream]") {
				t.Fatalf("the tool result carries a provenance prefix: %q", content)
			}
			toolResult = true
		}
	}
	if !assistantCall || !toolResult {
		t.Fatalf("follow-up payload missing the internal call or its result: %#v", messages)
	}
}

// TestWebFetchToolLoopReportsAPageFailure keeps a dead link from failing the turn:
// the model is told which page failed and still answers.
func TestWebFetchToolLoopReportsAPageFailure(t *testing.T) {
	var mu sync.Mutex
	rounds := 0
	upstream := func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/chat/completions") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		mu.Lock()
		rounds++
		round := rounds
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if round == 1 {
			_, _ = io.WriteString(w, fetchLoopSSE(
				fetchLoopChunk(`{"tool_calls":[{"index":0,"id":"call_fetch_2","type":"function","function":{"name":"web_fetch","arguments":"{\"urls\":[\"https://dead.example/page\"]}"}}]}`, ""),
				fetchLoopChunk(`{}`, "tool_calls"),
			))
			return
		}
		_, _ = io.WriteString(w, fetchLoopSSE(
			fetchLoopChunk(`{"role":"assistant","content":"The page is unavailable; here is what I know."}`, ""),
			fetchLoopChunk(`{}`, "stop"),
		))
	}

	gw, accountID, _, _ := newBillingReviewGateway(t, upstream)
	original := webPageFetchFunc
	t.Cleanup(func() { webPageFetchFunc = original })
	webPageFetchFunc = func(context.Context, webPageFetcher, string) (deepSeekFetchResponse, int, error) {
		return deepSeekFetchResponse{}, 0, &webFetchHTTPError{Status: http.StatusNotFound, Header: http.Header{}}
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(webFetchLoopRequest))
	ctx := WithExplicitAccountID(req.Context(), accountID)
	req = req.WithContext(WithCallerKeyIdentity(ctx, "review-key", "Review"))
	rec := httptest.NewRecorder()
	gw.handleCreateResponse(rec, req)

	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, body)
	}
	if !strings.Contains(body, "The page is unavailable") {
		t.Fatalf("the turn did not recover from the failed page: %s", body)
	}
}
