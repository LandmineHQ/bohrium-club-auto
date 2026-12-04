package openai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"bohrium-club-auto/internal/webfetch"
)

// searchLoopRequest is the same hosted-search declaration the public /v1/responses
// fixture uses, kept local to this package so the shared loop can be driven here.
const searchLoopRequest = `{
  "model": "chat-model",
  "stream": true,
  "store": false,
  "tool_choice": "auto",
  "input": [{"type":"message","role":"user","content":[{"type":"input_text","text":"latest Go release?"}]}],
  "tools": [{"type":"web_search"}]
}`

// chatUsageTerminalChunk renders a usage report on the same chunk that carries
// finish_reason, which is the shape the loop used to drop.
func chatUsageTerminalChunk(prompt, completion int64) string {
	total := prompt + completion
	return `{"id":"s1","object":"chat.completion.chunk","created":1700000001,"model":"chat-model",` +
		`"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":` + itoa64(prompt) + `,"completion_tokens":` + itoa64(completion) + `,"total_tokens":` + itoa64(total) + `}}`
}

func itoa64(value int64) string {
	body, _ := json.Marshal(value)
	return string(body)
}

// TestToolLoopCountsUsageOnTheTerminalChunk pins the shared accounting rule: an
// upstream that reports usage only on the finish_reason chunk must still be
// metered, in the stream the caller reads and in the recorded row.
func TestToolLoopCountsUsageOnTheTerminalChunk(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"fetch", webFetchLoopRequest},
		{"search", searchLoopRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rounds := 0
			upstream := func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/scix/search/") {
					_, _ = w.Write([]byte(`{"search_result":[]}`))
					return
				}
				if !strings.Contains(r.URL.Path, "/chat/completions") {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				rounds++
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
				w.WriteHeader(http.StatusOK)
				if rounds == 1 {
					tool := internalWebFetchTool
					if tc.name == "search" {
						tool = internalWebSearchTool
					}
					call := `{"tool_calls":[{"index":0,"id":"call_internal_1","type":"function","function":{"name":"` + tool + `","arguments":` +
						quoteArguments(tool) + `}}]}`
					_, _ = w.Write([]byte(fetchLoopSSE(
						fetchLoopChunk(call, ""),
						`{"id":"s1","object":"chat.completion.chunk","created":1700000001,"model":"chat-model",`+
							`"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],`+
							`"usage":{"prompt_tokens":11,"completion_tokens":3,"total_tokens":14}}`,
					)))
					return
				}
				_, _ = w.Write([]byte(fetchLoopSSE(
					fetchLoopChunk(`{"role":"assistant","content":"answered"}`, ""),
					chatUsageTerminalChunk(17, 5),
				)))
			}

			gw, accountID, entries, _ := newBillingReviewGateway(t, upstream)
			original := webPageFetchFunc
			t.Cleanup(func() { webPageFetchFunc = original })
			webPageFetchFunc = func(context.Context, webPageFetcher, string) (deepSeekFetchResponse, int, error) {
				return deepSeekFetchResponse{Title: "page", Content: "text"}, http.StatusOK, nil
			}

			rec := postResponses(t, gw, accountID, tc.body)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
			}
			stream := rec.Body.String()
			// Round 1 reported 14 tokens, round 2 reported 22: the turn's usage
			// frame carries 36, and the held terminal frame must not repeat either
			// partial report.
			if !strings.Contains(stream, `"total_tokens":36`) {
				t.Fatalf("stream usage = %s, want the summed total of both rounds", stream)
			}
			entry := nextReviewEntry(t, entries)
			if entry.PromptTokens != 28 || entry.CompletionTokens != 8 {
				t.Fatalf("recorded usage = prompt %d completion %d, want 28/8", entry.PromptTokens, entry.CompletionTokens)
			}
		})
	}
}

func quoteArguments(tool string) string {
	if tool == internalWebFetchTool {
		return `"{\"urls\":[\"https://example.org/report\"]}"`
	}
	return `"{\"query\":\"go\"}"`
}

func postResponses(t *testing.T, gw *Gateway, accountID, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	ctx := WithExplicitAccountID(req.Context(), accountID)
	req = req.WithContext(WithCallerKeyIdentity(ctx, "review-key", "Review"))
	rec := httptest.NewRecorder()
	gw.handleCreateResponse(rec, req)
	return rec
}

// TestToolLoopKeepsClassifiedFailureProvenance covers the follow-up call: a
// rejected second model call must reach the caller as its registered row, not as
// an anonymous interrupted stream.
func TestToolLoopKeepsClassifiedFailureProvenance(t *testing.T) {
	rounds := 0
	upstream := func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/chat/completions") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		rounds++
		if rounds > 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":"backend_down","message":"internal host 10.1.2.3:9000 refused the connection"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(fetchLoopSSE(
			fetchLoopChunk(`{"tool_calls":[{"index":0,"id":"call_fetch_1","type":"function","function":{"name":"web_fetch","arguments":"{\"urls\":[\"https://example.org/report\"]}"}}]}`, ""),
			fetchLoopChunk(`{}`, "tool_calls"),
		)))
	}

	gw, accountID, entries, _ := newBillingReviewGateway(t, upstream)
	original := webPageFetchFunc
	t.Cleanup(func() { webPageFetchFunc = original })
	webPageFetchFunc = func(context.Context, webPageFetcher, string) (deepSeekFetchResponse, int, error) {
		return deepSeekFetchResponse{Title: "page", Content: "text"}, http.StatusOK, nil
	}

	rec := postResponses(t, gw, accountID, webFetchLoopRequest)
	stream := rec.Body.String()
	if !strings.Contains(stream, "response.failed") {
		t.Fatalf("no response.failed: %s", stream)
	}
	if !strings.Contains(stream, `"code":"upstream_unavailable"`) || !strings.Contains(stream, `"origin":"upstream"`) {
		t.Fatalf("failure event lost the classified row: %s", stream)
	}
	if !strings.Contains(stream, "[upstream] ") {
		t.Fatalf("message lost its provenance prefix: %s", stream)
	}
	// The upstream's own text, which names an internal host, must never travel.
	if strings.Contains(stream, "10.1.2.3") || strings.Contains(stream, "backend_down") {
		t.Fatalf("raw upstream detail leaked to the caller: %s", stream)
	}

	entry := nextReviewEntry(t, entries)
	if entry.ErrorOrigin != "upstream" || entry.ErrorCode != "upstream_unavailable" || entry.Status == http.StatusOK {
		t.Fatalf("row = status %d origin %q code %q", entry.Status, entry.ErrorOrigin, entry.ErrorCode)
	}
}

// TestToolLoopClassifiesAnInlineError mid-stream proves the same rule when the
// upstream answers 200 and reports the failure in band.
func TestToolLoopKeepsInlineErrorProvenance(t *testing.T) {
	rounds := 0
	upstream := func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/chat/completions") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		rounds++
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if rounds > 1 {
			_, _ = w.Write([]byte(fetchLoopSSE(
				`{"error":{"code":"backend_error","message":"tenant 10.9.9.9 worker crashed"}}`,
			)))
			return
		}
		_, _ = w.Write([]byte(fetchLoopSSE(
			fetchLoopChunk(`{"tool_calls":[{"index":0,"id":"call_fetch_1","type":"function","function":{"name":"web_fetch","arguments":"{\"urls\":[\"https://example.org/report\"]}"}}]}`, ""),
			fetchLoopChunk(`{}`, "tool_calls"),
		)))
	}

	gw, accountID, _, _ := newBillingReviewGateway(t, upstream)
	original := webPageFetchFunc
	t.Cleanup(func() { webPageFetchFunc = original })
	webPageFetchFunc = func(context.Context, webPageFetcher, string) (deepSeekFetchResponse, int, error) {
		return deepSeekFetchResponse{Title: "page", Content: "text"}, http.StatusOK, nil
	}

	stream := postResponses(t, gw, accountID, webFetchLoopRequest).Body.String()
	if !strings.Contains(stream, `"code":"upstream_error"`) || !strings.Contains(stream, `"origin":"upstream"`) {
		t.Fatalf("inline failure lost its classified row: %s", stream)
	}
	if strings.Contains(stream, `"code":"stream_error"`) {
		t.Fatalf("inline failure degraded to an anonymous stream error: %s", stream)
	}
	if strings.Contains(stream, "10.9.9.9") {
		t.Fatalf("inline upstream detail leaked to the caller: %s", stream)
	}
}

// TestBlockedFetchTargetIsInternalToolFailure pins the vocabulary of a page the
// gateway refuses to open: the model chose the target, so the tool reports a
// fetch-level block rather than a caller-side invalid request.
func TestBlockedFetchTargetIsInternalToolFailure(t *testing.T) {
	fixture := &fetchLoopFixture{errs: map[string]error{
		"https://private.example/page": &webfetch.FetchError{Kind: webfetch.ErrorBlockedURL},
	}}
	loop := newFetchLoop(fixture)

	results := decodeBatch(t, loop.runInternalWebFetch(context.Background(), fetchCall(t, "https://private.example/page")))
	if len(results) != 1 || results[0].Error != "fetch_blocked_url" {
		t.Fatalf("results = %+v, want fetch_blocked_url", results)
	}
	if strings.Contains(results[0].Message, "private.example") {
		t.Fatalf("the blocked host leaked into the tool result: %q", results[0].Message)
	}
}

// TestOversizeToolArgumentsAreRefusedWithoutForwarding keeps the argument buffer
// a hard bound: a call past the limit gets a fixed tool error and never reaches
// the next upstream request with its oversized body.
func TestOversizeToolArgumentsAreRefusedWithoutForwarding(t *testing.T) {
	state := &internalToolCall{index: 0}
	mergeToolCallDelta(state, ChatToolCall{ID: "call_1", Function: ChatToolCallFunction{Name: internalWebFetchTool, Arguments: `{"urls":["https://example.org/"`}})
	mergeToolCallDelta(state, ChatToolCall{Function: ChatToolCallFunction{Arguments: strings.Repeat("a", internalToolMaxArguments)}})
	mergeToolCallDelta(state, ChatToolCall{Function: ChatToolCallFunction{Arguments: strings.Repeat("b", 128)}})
	if !state.oversize {
		t.Fatal("a call past the argument limit was not marked oversize")
	}
	if len(state.arguments) > internalToolMaxArguments {
		t.Fatalf("argument buffer = %d bytes, want at most %d", len(state.arguments), internalToolMaxArguments)
	}

	loop := &internalToolLoop{fetch: &fakeWebPageFetcher{}, fetchPage: func(context.Context, webPageFetcher, string) (deepSeekFetchResponse, int, error) {
		t.Fatal("an oversize call reached the page reader")
		return deepSeekFetchResponse{}, 0, nil
	}}
	answer := loop.answer(context.Background(), *state)
	if !strings.Contains(answer, "invalid_tool_arguments") {
		t.Fatalf("answer = %q, want invalid_tool_arguments", answer)
	}
}

// TestFetchBatchIsBoundedPerTurn proves the per-call ceiling cannot be escaped by
// issuing several calls: the turn's own budget stops the extra pages and reports
// every unread URL instead of silently dropping it.
func TestFetchBatchIsBoundedPerTurn(t *testing.T) {
	fixture := &fetchLoopFixture{pages: map[string]deepSeekFetchResponse{}}
	for i := 0; i < internalToolMaxURLs; i++ {
		fixture.pages["https://a.example/"+itoa(i)] = deepSeekFetchResponse{Title: "page", Content: "body"}
	}
	loop := newFetchLoop(fixture)

	urls := make([]string, 0, internalToolMaxURLs)
	for i := 0; i < internalToolMaxURLs; i++ {
		urls = append(urls, "https://a.example/"+itoa(i))
	}
	first := decodeBatch(t, loop.runInternalWebFetch(context.Background(), fetchCall(t, urls...)))
	if len(first) != internalToolMaxURLs {
		t.Fatalf("first batch = %d results, want %d", len(first), internalToolMaxURLs)
	}
	second := decodeBatch(t, loop.runInternalWebFetch(context.Background(), fetchCall(t, urls...)))
	refused := 0
	for _, result := range second {
		if result.Error == "fetch_budget_exhausted" {
			refused++
		}
	}
	if refused == 0 {
		t.Fatalf("the turn read a second full batch: %+v", second[0])
	}
	if len(fixture.seen) > internalToolMaxFetchURLs {
		t.Fatalf("pages read = %d, want at most %d", len(fixture.seen), internalToolMaxFetchURLs)
	}
}
