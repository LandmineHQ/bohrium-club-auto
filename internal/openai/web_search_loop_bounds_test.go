package openai_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// These tests pin the loop's hard bounds and the round shapes it must not splice.
// They drive the real handler chain, so a regression shows up as a wrong stream or
// an extra paid upstream call rather than as a unit-level mismatch.

// searchCounter serves one search result and counts how many searches were run.
func searchCounter(count *int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/scix/search/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		*count++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"search_result":[{"link":"https://example.org/a","title":"A","content":"a"}]}`)
	}
}

func postResponses(t *testing.T, url, apiKey string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url+"/v1/responses", strings.NewReader(webSearchRequest))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/responses: %v", err)
	}
	defer resp.Body.Close()
	stream, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(stream)
}

// TestWebSearchToolLoopStopsAtItsHardCap proves an upstream that never stops asking
// for a search cannot extend the turn: after the budget it is withheld and the turn
// still closes with one terminal event.
func TestWebSearchToolLoopStopsAtItsHardCap(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	searches := 0
	_, gwSrv, apiKey, _ := setupTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/scix/search/") {
			mu.Lock()
			searches++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"search_result":[{"link":"https://example.org/a","title":"A","content":"a"}]}`)
			return
		}
		if !strings.Contains(r.URL.Path, "/chat/completions") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		mu.Lock()
		calls++
		round := calls
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		// Always ask for another search, whether or not the tool is still offered.
		_, _ = io.WriteString(w, chatSSE(
			chatChunk(fmt.Sprintf(`{"tool_calls":[{"index":0,"id":"call_%d","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"again\"}"}}]}`, round), ""),
			chatChunk(`{}`, "tool_calls"),
			chatUsageChunk(),
		))
	})

	status, stream := postResponses(t, gwSrv.URL, apiKey)
	if status != http.StatusOK {
		t.Fatalf("status = %d: %s", status, stream)
	}
	if !strings.Contains(stream, "response.completed") {
		t.Fatalf("stream did not close with a terminal event: %s", stream)
	}
	if strings.Contains(stream, `"name":"web_search"`) {
		t.Fatalf("the gateway's own call leaked to the caller: %s", stream)
	}
	mu.Lock()
	defer mu.Unlock()
	// maxInternalToolRounds (3) search rounds plus the forced answer round.
	if calls != 4 {
		t.Fatalf("upstream calls = %d, want the bounded 4", calls)
	}
	if searches != 3 {
		t.Fatalf("searches = %d, want one per answered round", searches)
	}
}

// TestWebSearchToolLoopLeavesMixedRoundsToTheCaller proves a round that also holds a
// caller-owned call is finished rather than spliced: answering the gateway's call
// there would hand back an answer produced before the caller's tool ran.
func TestWebSearchToolLoopLeavesMixedRoundsToTheCaller(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	searches := 0
	_, gwSrv, apiKey, _ := setupTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/scix/search/") {
			mu.Lock()
			searches++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"search_result":[]}`)
			return
		}
		if !strings.Contains(r.URL.Path, "/chat/completions") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		mu.Lock()
		calls++
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, chatSSE(
			chatChunk(`{"tool_calls":[{"index":0,"id":"call_exec","type":"function","function":{"name":"exec_command","arguments":"{\"cmd\":\"ls\"}"}}]}`, ""),
			chatChunk(`{"tool_calls":[{"index":1,"id":"call_search","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"x\"}"}}]}`, ""),
			chatChunk(`{}`, "tool_calls"),
		))
	})

	status, stream := postResponses(t, gwSrv.URL, apiKey)
	if status != http.StatusOK {
		t.Fatalf("status = %d: %s", status, stream)
	}
	if !strings.Contains(stream, `"name":"exec_command"`) {
		t.Fatalf("the caller's own call was not delivered: %s", stream)
	}
	if strings.Contains(stream, `"name":"web_search"`) {
		t.Fatalf("the gateway's own call leaked: %s", stream)
	}
	if !strings.Contains(stream, "response.completed") {
		t.Fatalf("the round did not close normally: %s", stream)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 || searches != 0 {
		t.Fatalf("upstream calls = %d searches = %d, want the round left to the caller", calls, searches)
	}
}

// TestWebSearchToolLoopClassifiesACallWhoseNameArrivesLate proves the loop does not
// mistake a name-less first delta for a caller call.
func TestWebSearchToolLoopClassifiesACallWhoseNameArrivesLate(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	searches := 0
	_, gwSrv, apiKey, _ := setupTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/scix/search/") {
			mu.Lock()
			searches++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"search_result":[{"link":"https://example.org/a","title":"A","content":"a"}]}`)
			return
		}
		if !strings.Contains(r.URL.Path, "/chat/completions") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		mu.Lock()
		calls++
		round := calls
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if round == 1 {
			_, _ = io.WriteString(w, chatSSE(
				chatChunk(`{"tool_calls":[{"index":0,"id":"call_search","type":"function","function":{"arguments":""}}]}`, ""),
				chatChunk(`{"tool_calls":[{"index":0,"function":{"name":"web_search","arguments":"{\"query\":\"late\"}"}}]}`, ""),
				chatChunk(`{}`, "tool_calls"),
			))
			return
		}
		_, _ = io.WriteString(w, chatSSE(
			chatChunk(`{"role":"assistant","content":"answered after a late name"}`, ""),
			chatChunk(`{}`, "stop"),
		))
	})

	status, stream := postResponses(t, gwSrv.URL, apiKey)
	if status != http.StatusOK {
		t.Fatalf("status = %d: %s", status, stream)
	}
	if !strings.Contains(stream, "answered after a late name") {
		t.Fatalf("stream = %s, want the answered turn", stream)
	}
	if strings.Contains(stream, `"name":"web_search"`) {
		t.Fatalf("the gateway's own call leaked: %s", stream)
	}
	mu.Lock()
	defer mu.Unlock()
	if searches != 1 || calls != 2 {
		t.Fatalf("searches = %d calls = %d, want the late-named call answered", searches, calls)
	}
}

// TestWebSearchToolLoopFailsOnAnInlineUpstreamError proves a failure reported inside
// a 200 stream is surfaced as a failure instead of a completed empty answer.
func TestWebSearchToolLoopFailsOnAnInlineUpstreamError(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	_, gwSrv, apiKey, _ := setupTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/scix/search/") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"search_result":[{"link":"https://example.org/a","title":"A","content":"a"}]}`)
			return
		}
		if !strings.Contains(r.URL.Path, "/chat/completions") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		mu.Lock()
		calls++
		round := calls
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if round == 1 {
			_, _ = io.WriteString(w, chatSSE(
				chatChunk(`{"tool_calls":[{"index":0,"id":"call_s","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"q\"}"}}]}`, ""),
				chatChunk(`{}`, "tool_calls"),
			))
			return
		}
		_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"boom\",\"code\":\"upstream_error\"}}\n\ndata: [DONE]\n\n")
	})

	status, stream := postResponses(t, gwSrv.URL, apiKey)
	if status != http.StatusOK {
		t.Fatalf("status = %d: %s", status, stream)
	}
	if !strings.Contains(stream, "response.failed") {
		t.Fatalf("stream = %s, want a failed turn", stream)
	}
	if strings.Contains(stream, `"status":"completed"`) {
		t.Fatalf("an inline upstream error was reported as completed: %s", stream)
	}
}

// TestWebSearchToolLoopReportsEveryRoundUsage proves the caller is told what the
// whole turn cost, not just its last round.
func TestWebSearchToolLoopReportsEveryRoundUsage(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	_, gwSrv, apiKey, _ := setupTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/scix/search/") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"search_result":[{"link":"https://example.org/a","title":"A","content":"a"}]}`)
			return
		}
		if !strings.Contains(r.URL.Path, "/chat/completions") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		mu.Lock()
		calls++
		round := calls
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if round == 1 {
			_, _ = io.WriteString(w, chatSSE(
				chatChunk(`{"tool_calls":[{"index":0,"id":"call_s","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"q\"}"}}]}`, ""),
				chatChunk(`{}`, "tool_calls"),
				`{"id":"s1","object":"chat.completion.chunk","created":1700000001,"model":"dsflash-high","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110}}`,
			))
			return
		}
		_, _ = io.WriteString(w, chatSSE(
			chatChunk(`{"role":"assistant","content":"done"}`, ""),
			chatChunk(`{}`, "stop"),
			`{"id":"s1","object":"chat.completion.chunk","created":1700000001,"model":"dsflash-high","choices":[],"usage":{"prompt_tokens":20,"completion_tokens":5,"total_tokens":25}}`,
		))
	})

	status, stream := postResponses(t, gwSrv.URL, apiKey)
	if status != http.StatusOK {
		t.Fatalf("status = %d: %s", status, stream)
	}
	var completed map[string]any
	for _, line := range strings.Split(stream, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev map[string]any
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) != nil {
			continue
		}
		if ev["type"] == "response.completed" {
			completed, _ = ev["response"].(map[string]any)
		}
	}
	if completed == nil {
		t.Fatalf("no response.completed in %s", stream)
	}
	usage, _ := completed["usage"].(map[string]any)
	if got := int(asFloatTest(usage["total_tokens"])); got != 135 {
		t.Fatalf("total_tokens = %d, want both rounds summed (110+25)", got)
	}
}

func asFloatTest(value any) float64 {
	number, _ := value.(float64)
	return number
}
