package openai_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// strictSciXUpstream behaves like the SciX LLM upstream: it deserializes tools
// into a schema that accepts only function declarations and rejects the whole
// request otherwise.
func strictSciXUpstream(t *testing.T, seen *[]map[string]any) http.HandlerFunc {
	t.Helper()
	var mu sync.Mutex
	return func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/chat/completions") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode upstream body: %v", err)
		}
		tools, _ := body["tools"].([]any)
		mu.Lock()
		*seen = append(*seen, body)
		mu.Unlock()
		for i, raw := range tools {
			item, _ := raw.(map[string]any)
			if item["type"] != "function" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = io.WriteString(w, `{"error":{"code":"invalid_request_error","message":"Failed to deserialize the JSON body into the target type: tools[`+
					strconv.Itoa(i)+`].type: unknown variant, expected `+"`function`"+`","type":"invalid_request_error"}}`)
				return
			}
			if _, ok := item["function"].(map[string]any); !ok {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"code":"invalid_request_error","message":"tools[`+strconv.Itoa(i)+`]: missing field `+"`function`"+`"}}`)
				return
			}
		}

		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, ": heartbeat\n\n")
		_, _ = io.WriteString(w, `data: {"id":"s1","object":"chat.completion.chunk","created":1700000001,"model":"dsflash-high","choices":[{"index":0,"delta":{"role":"assistant","content":"hi there"},"finish_reason":null}]}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"id":"s1","object":"chat.completion.chunk","created":1700000001,"model":"dsflash-high","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":4,"total_tokens":15}}`+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var digits []byte
	for v > 0 {
		digits = append([]byte{byte('0' + v%10)}, digits...)
		v /= 10
	}
	return string(digits)
}

// codexCaptureBody mirrors the envelope Codex CLI 0.172 sends to /v1/responses,
// including the `namespace` container and the hosted `web_search` declaration
// that used to make the upstream reject every request.
const codexCaptureBody = `{
  "model": "DeepSeek-V4.1-Flash",
  "stream": true,
  "store": false,
  "include": ["reasoning.encrypted_content"],
  "tool_choice": "auto",
  "parallel_tool_calls": true,
  "input": [{"type":"message","role":"user","content":[{"type":"input_text","text":"say hi"}]}],
  "tools": [
    {"type":"function","name":"exec_command","description":"Run a command","parameters":{"type":"object","properties":{"cmd":{"type":"string"}},"required":["cmd"],"additionalProperties":false},"strict":false},
    {"type":"function","name":"write_stdin","description":"Write to a session","parameters":{"type":"object","properties":{"session_id":{"type":"integer"}},"additionalProperties":false},"strict":false},
    {"type":"namespace","name":"multi_agent_v1","description":"Tools for spawning and managing sub-agents.","tools":[
      {"type":"function","name":"spawn_agent","description":"Spawn a sub-agent.","parameters":{"type":"object","properties":{"prompt":{"type":"string"}},"required":["prompt"],"additionalProperties":false},"strict":false},
      {"type":"function","name":"wait_agent","description":"Wait for an agent.","parameters":{"type":"object","properties":{"target":{"type":"string"}},"required":["target"],"additionalProperties":false},"strict":false}
    ]},
    {"type":"web_search","external_web_access":false}
  ]
}`

func TestCodexNativeToolsAreAcceptedByStrictUpstream(t *testing.T) {
	var seen []map[string]any
	_, gwSrv, apiKey, _ := setupTestGateway(t, strictSciXUpstream(t, &seen))

	req, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/responses", strings.NewReader(codexCaptureBody))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "codex-tui/0.172.0 (Windows 10.0.26300; x86_64)")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/responses: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 200: %s", resp.StatusCode, string(raw))
	}
	stream, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(stream), "hi there") {
		t.Fatalf("stream carried no assistant text: %s", string(stream))
	}

	if len(seen) != 1 {
		t.Fatalf("upstream saw %d requests, want 1", len(seen))
	}
	var names []string
	tools, _ := seen[0]["tools"].([]any)
	for _, raw := range tools {
		item := raw.(map[string]any)
		fn := item["function"].(map[string]any)
		name, _ := fn["name"].(string)
		names = append(names, name)
	}
	want := []string{"exec_command", "write_stdin", "multi_agent_v1__spawn_agent", "multi_agent_v1__wait_agent", "web_search"}
	if len(names) != len(want) {
		t.Fatalf("forwarded tools = %v, want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("forwarded tools = %v, want %v", names, want)
		}
	}
}
