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

// chatSSE renders chat-completion chunks as the upstream event stream.
func chatSSE(chunks ...string) string {
	var out strings.Builder
	for _, chunk := range chunks {
		out.WriteString("data: " + chunk + "\n\n")
	}
	out.WriteString("data: [DONE]\n\n")
	return out.String()
}

func chatChunk(delta string, finish string) string {
	finishJSON := "null"
	if finish != "" {
		finishJSON = `"` + finish + `"`
	}
	return `{"id":"s1","object":"chat.completion.chunk","created":1700000001,"model":"dsflash-high","choices":[{"index":0,"delta":` + delta + `,"finish_reason":` + finishJSON + `}]}`
}

func chatUsageChunk() string {
	return `{"id":"s1","object":"chat.completion.chunk","created":1700000001,"model":"dsflash-high","choices":[],"usage":{"prompt_tokens":30,"completion_tokens":9,"total_tokens":39}}`
}

// webSearchRequest is the /v1/responses body Codex sends when web search is on:
// a caller tool plus the hosted declaration the gateway has to answer itself.
const webSearchRequest = `{
  "model": "DeepSeek-V4.1-Flash",
  "stream": true,
  "store": false,
  "tool_choice": "auto",
  "input": [{"type":"message","role":"user","content":[{"type":"input_text","text":"what is the latest Go release?"}]}],
  "tools": [
    {"type":"function","name":"exec_command","description":"Run a command","parameters":{"type":"object","properties":{"cmd":{"type":"string"}},"required":["cmd"],"additionalProperties":false},"strict":false},
    {"type":"web_search","external_web_access":false}
  ]
}`

// searchUpstream serves the desktop search contract the gateway calls internally.
func searchUpstream(results string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/scix/search/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("x-request-id", "search-request")
		_, _ = io.WriteString(w, `{"search_result":`+results+`}`)
	}
}

// TestWebSearchToolLoopAnswersInternally covers the whole feature: the model asks
// for a hosted search, the gateway runs it, appends the result, and the caller
// reads one stream that never mentions the internal tool.
func TestWebSearchToolLoopAnswersInternally(t *testing.T) {
	var mu sync.Mutex
	var payloads []map[string]any
	searchHandler := searchUpstream(`[
		{"link":"https://go.dev/doc/devel/release","title":"Go release history","content":"The latest release is documented here.","publish_date":"2026-02-01","icon":"https://go.dev/icon.png"},
		{"link":"javascript:alert(1)","title":"discarded"}
	]`)

	_, gwSrv, apiKey, _ := setupTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/scix/search/") {
			searchHandler(w, r)
			return
		}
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
			_, _ = io.WriteString(w, chatSSE(
				chatChunk(`{"role":"assistant","content":"Let me look that up."}`, ""),
				chatChunk(`{"tool_calls":[{"index":0,"id":"call_search_1","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"latest Go release\"}"}}]}`, ""),
				chatChunk(`{}`, "tool_calls"),
				chatUsageChunk(),
			))
			return
		}
		_, _ = io.WriteString(w, chatSSE(
			chatChunk(`{"role":"assistant","content":"Go 1.26 is the latest release."}`, ""),
			chatChunk(`{}`, "stop"),
			chatUsageChunk(),
		))
	})

	req, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/responses", strings.NewReader(webSearchRequest))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/responses: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d: %s", resp.StatusCode, string(raw))
	}
	stream, _ := io.ReadAll(resp.Body)
	text := string(stream)

	if !strings.Contains(text, "Let me look that up.") || !strings.Contains(text, "Go 1.26 is the latest release.") {
		t.Fatalf("stream lost model text: %s", text)
	}
	if strings.Contains(text, `"name":"web_search"`) || strings.Contains(text, "function_call") {
		t.Fatalf("the gateway-executed call leaked to the caller: %s", text)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(payloads) != 2 {
		t.Fatalf("upstream calls = %d, want 2", len(payloads))
	}
	messages, _ := payloads[1]["messages"].([]any)
	var assistantCall, toolResult bool
	for _, raw := range messages {
		message, _ := raw.(map[string]any)
		if calls, ok := message["tool_calls"].([]any); ok && len(calls) > 0 {
			call := calls[0].(map[string]any)
			fn, _ := call["function"].(map[string]any)
			if fn["name"] != "web_search" || call["id"] != "call_search_1" {
				t.Fatalf("assistant call = %#v, want the internal search", call)
			}
			assistantCall = true
		}
		if message["role"] == "tool" {
			if !strings.Contains(fmt.Sprint(message["content"]), "https://go.dev/doc/devel/release") {
				t.Fatalf("tool result = %#v, want the search sources", message["content"])
			}
			if message["tool_call_id"] != "call_search_1" {
				t.Fatalf("tool result call id = %v, want call_search_1", message["tool_call_id"])
			}
			toolResult = true
		}
	}
	if !assistantCall || !toolResult {
		t.Fatalf("follow-up payload missing the internal call or its result: %#v", messages)
	}
	if strings.Contains(fmt.Sprint(payloads[1]), "javascript:alert(1)") {
		t.Fatal("a non-http search hit was forwarded to the model")
	}
}

// TestWebSearchToolLoopAnswersWhenSearchFails keeps the turn useful when the
// search provider is down: the model is told so and still answers.
func TestWebSearchToolLoopAnswersWhenSearchFails(t *testing.T) {
	var mu sync.Mutex
	rounds := 0
	_, gwSrv, apiKey, _ := setupTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/scix/search/") {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, `{"error":{"code":"provider_down"}}`)
			return
		}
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
			_, _ = io.WriteString(w, chatSSE(
				chatChunk(`{"tool_calls":[{"index":0,"id":"call_search_2","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"go\"}"}}]}`, ""),
				chatChunk(`{}`, "tool_calls"),
			))
			return
		}
		_, _ = io.WriteString(w, chatSSE(
			chatChunk(`{"role":"assistant","content":"I could not search; here is what I know."}`, ""),
			chatChunk(`{}`, "stop"),
		))
	})

	req, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/responses", strings.NewReader(webSearchRequest))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/responses: %v", err)
	}
	defer resp.Body.Close()
	stream, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.StatusCode, string(stream))
	}
	if !strings.Contains(string(stream), "I could not search") {
		t.Fatalf("stream = %s, want the answer despite the failed search", string(stream))
	}
}

// TestWebSearchToolLoopStopsOfferingTheTool proves the loop cannot run forever:
// the last upstream call is made without the internal tool on offer.
func TestWebSearchToolLoopStopsOfferingTheTool(t *testing.T) {
	var mu sync.Mutex
	var toolNamesPerCall [][]string
	_, gwSrv, apiKey, _ := setupTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/scix/search/") {
			searchUpstream(`[{"link":"https://example.org/a","title":"A","content":"a"}]`)(w, r)
			return
		}
		if !strings.Contains(r.URL.Path, "/chat/completions") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		var names []string
		tools, _ := body["tools"].([]any)
		for _, raw := range tools {
			item, _ := raw.(map[string]any)
			fn, _ := item["function"].(map[string]any)
			name, _ := fn["name"].(string)
			names = append(names, name)
		}
		mu.Lock()
		toolNamesPerCall = append(toolNamesPerCall, names)
		call := len(toolNamesPerCall)
		hasSearch := false
		for _, name := range names {
			if name == "web_search" {
				hasSearch = true
			}
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if hasSearch {
			_, _ = io.WriteString(w, chatSSE(
				chatChunk(fmt.Sprintf(`{"tool_calls":[{"index":0,"id":"call_%d","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"again\"}"}}]}`, call), ""),
				chatChunk(`{}`, "tool_calls"),
			))
			return
		}
		_, _ = io.WriteString(w, chatSSE(
			chatChunk(`{"role":"assistant","content":"answered without searching"}`, ""),
			chatChunk(`{}`, "stop"),
		))
	})

	req, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/responses", strings.NewReader(webSearchRequest))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/responses: %v", err)
	}
	defer resp.Body.Close()
	stream, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.StatusCode, string(stream))
	}
	if !strings.Contains(string(stream), "answered without searching") {
		t.Fatalf("stream = %s, want a final answer", string(stream))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(toolNamesPerCall) != 4 {
		t.Fatalf("upstream calls = %d, want 3 search rounds plus the forced answer", len(toolNamesPerCall))
	}
	last := toolNamesPerCall[len(toolNamesPerCall)-1]
	for _, name := range last {
		if name == "web_search" {
			t.Fatalf("the last call still offered the internal tool: %v", last)
		}
	}
}
