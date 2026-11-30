package openai_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"bohrium-club-auto/internal/config"
)

// The fixture catalog publishes these display names:
//
//	dspro-high  -> DeepSeek-V4-Pro
//	dsflash-high-> DeepSeek-V4.1-Flash
//	kimi-k3     -> Kimi-K3
//
// Every alias below is deliberately unrelated to a display name unless the test is
// specifically about that collision, because the gateway's display-name fallback would
// otherwise resolve the request even without any alias support.
const aliasFlashPublic = "flash-pub"

// aliasEchoUpstream answers the way Bohrium does: it echoes whatever model ID the gateway
// sent, in both the JSON and the SSE shape, and for both native upstream APIs.
func aliasEchoUpstream(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	model, _ := body["model"].(string)
	stream, _ := body["stream"].(bool)
	quoted := fmt.Sprintf("%q", model)

	if strings.HasSuffix(r.URL.Path, "/responses") {
		payload := fmt.Sprintf(`{"id":"resp_up","object":"response","created":1700000000,"model":%s,"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"OK"}]}],"usage":{"input_tokens":5,"output_tokens":1,"total_tokens":6}}`, quoted)
		w.Header().Set("Content-Type", "application/json")
		if !stream {
			_, _ = io.WriteString(w, payload)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `event: response.created`+"\n"+`data: {"type":"response.created","response":{"id":"resp_up","object":"response","model":`+quoted+`,"status":"in_progress"}}`+"\n\n")
		_, _ = io.WriteString(w, `event: response.completed`+"\n"+`data: {"type":"response.completed","response":`+payload+`}`+"\n\n")
		return
	}

	if !stream {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, fmt.Sprintf(`{"id":"c_up","object":"chat.completion","created":1700000000,"model":%s,"choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`, quoted))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, `data: {"id":"c_up","object":"chat.completion.chunk","created":1700000000,"model":`+quoted+`,"choices":[{"index":0,"delta":{"role":"assistant","content":"OK"},"finish_reason":null}]}`+"\n\n")
	_, _ = io.WriteString(w, `data: {"id":"c_up","object":"chat.completion.chunk","created":1700000000,"model":`+quoted+`,"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`+"\n\n")
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
}

func withAliases(pairs map[string]string) func(*config.Config) {
	return func(cfg *config.Config) {
		cfg.Gateway.ModelAliases = map[string]string{}
		for canonical, alias := range pairs {
			cfg.Gateway.ModelAliases[canonical] = alias
		}
	}
}

// aliasRequest performs a request against the gateway and returns status plus raw body.
func aliasRequest(t *testing.T, base, apiKey, path, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, base+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

// aliasGet performs a GET against the gateway and returns status plus raw body.
func aliasGet(t *testing.T, base, apiKey, path string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, base+path, nil)
	req.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

// aliasSSEModels collects every model identity a streamed response carries.
func aliasSSEModels(t *testing.T, raw string) map[string]bool {
	t.Helper()
	seen := map[string]bool{}
	for _, line := range strings.Split(raw, "\n") {
		payload := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "data:"))
		if payload == "" || payload == "[DONE]" || !strings.HasPrefix(strings.TrimSpace(line), "data:") {
			continue
		}
		var obj map[string]any
		if json.Unmarshal([]byte(payload), &obj) != nil {
			continue
		}
		if m, ok := obj["model"].(string); ok {
			seen[m] = true
		}
		if respObj, ok := obj["response"].(map[string]any); ok {
			if m, ok := respObj["model"].(string); ok {
				seen[m] = true
			}
		}
	}
	return seen
}

// TestModelAliasIsPublishedAndCallsCanonicalUpstream proves the alias is the ID clients
// see and read back, while the upstream call and the canonical ID keep working.
func TestModelAliasIsPublishedAndCallsCanonicalUpstream(t *testing.T) {
	_, gwSrv, _, _, apiKey, capUp := setupTestGatewayEnvWithPolicy(t, true, withAliases(map[string]string{
		"dsflash-high": aliasFlashPublic,
	}), aliasEchoUpstream)

	// 1. The list publishes the alias instead of the canonical ID.
	code, raw := aliasGet(t, gwSrv.URL, apiKey, "/v1/models")
	if code != http.StatusOK {
		t.Fatalf("GET /v1/models = %d %s", code, raw)
	}
	var list struct {
		Data []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		t.Fatalf("decode model list: %v", err)
	}
	var aliasedName string
	canonicalPublished := false
	for _, item := range list.Data {
		switch item.ID {
		case aliasFlashPublic:
			aliasedName = item.Name
		case "dsflash-high":
			canonicalPublished = true
		}
	}
	if aliasedName != "DeepSeek-V4.1-Flash" || canonicalPublished {
		t.Fatalf("model list must publish only the alias with the catalog name: name=%q canonical=%v", aliasedName, canonicalPublished)
	}

	// 2. The alias is addressable as a single model.
	code, raw = aliasGet(t, gwSrv.URL, apiKey, "/v1/models/"+aliasFlashPublic)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/models/{alias} = %d %s", code, raw)
	}
	var single struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal([]byte(raw), &single)
	if single.ID != aliasFlashPublic {
		t.Fatalf("GET /v1/models/{alias} id = %q, want %q", single.ID, aliasFlashPublic)
	}

	// 3. Chat by alias: upstream keeps the canonical ID, the caller reads the alias back.
	code, raw = aliasRequest(t, gwSrv.URL, apiKey, "/v1/chat/completions",
		`{"model":"`+aliasFlashPublic+`","stream":false,"messages":[{"role":"user","content":"hi"}]}`)
	if code != http.StatusOK {
		t.Fatalf("chat by alias = %d %s", code, raw)
	}
	capUp.mu.Lock()
	upstreamModel, _ := capUp.body["model"].(string)
	capUp.mu.Unlock()
	if upstreamModel != "dsflash-high" {
		t.Fatalf("upstream model = %q, want canonical dsflash-high", upstreamModel)
	}
	var chatObj struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal([]byte(raw), &chatObj)
	if chatObj.Model != aliasFlashPublic {
		t.Fatalf("non-streaming chat echoed model %q, want %q", chatObj.Model, aliasFlashPublic)
	}

	// 4. Streaming chat chunks carry the alias too.
	code, raw = aliasRequest(t, gwSrv.URL, apiKey, "/v1/chat/completions",
		`{"model":"`+aliasFlashPublic+`","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if code != http.StatusOK {
		t.Fatalf("stream by alias = %d %s", code, raw)
	}
	if seen := aliasSSEModels(t, raw); len(seen) != 1 || !seen[aliasFlashPublic] {
		t.Fatalf("streaming chat chunk models = %v, want only %q", seen, aliasFlashPublic)
	}

	// 5. The canonical ID stays callable and keeps naming itself.
	code, raw = aliasRequest(t, gwSrv.URL, apiKey, "/v1/chat/completions",
		`{"model":"dsflash-high","stream":false,"messages":[{"role":"user","content":"hi"}]}`)
	if code != http.StatusOK {
		t.Fatalf("chat by canonical id = %d %s", code, raw)
	}
	_ = json.Unmarshal([]byte(raw), &chatObj)
	if chatObj.Model != "dsflash-high" {
		t.Fatalf("canonical request echoed model %q, want dsflash-high", chatObj.Model)
	}
}

// TestModelAliasEchoesAcrossBridgedProtocols covers the cross-protocol paths where the
// gateway builds the payload itself instead of relaying upstream frames.
func TestModelAliasEchoesAcrossBridgedProtocols(t *testing.T) {
	_, gwSrv, _, _, apiKey, _ := setupTestGatewayEnvWithPolicy(t, true, func(cfg *config.Config) {
		withAliases(map[string]string{
			"dsflash-high": aliasFlashPublic,
			"vision":       "read-image",
		})(cfg)
		// vision is hidden by default; enable it so its native /responses path is exercised.
		cfg.Gateway.ModelEnabled = map[string]bool{"vision": true}
	}, aliasEchoUpstream)

	// Chat-native model reached through /v1/responses (bridged to upstream chat).
	code, raw := aliasRequest(t, gwSrv.URL, apiKey, "/v1/responses",
		`{"model":"`+aliasFlashPublic+`","stream":false,"input":"hi"}`)
	if code != http.StatusOK {
		t.Fatalf("responses non-stream by alias = %d %s", code, raw)
	}
	var respObj struct {
		ID    string `json:"id"`
		Model string `json:"model"`
	}
	_ = json.Unmarshal([]byte(raw), &respObj)
	if respObj.Model != aliasFlashPublic {
		t.Fatalf("bridged responses echoed model %q, want %q", respObj.Model, aliasFlashPublic)
	}

	code, raw = aliasRequest(t, gwSrv.URL, apiKey, "/v1/responses",
		`{"model":"`+aliasFlashPublic+`","stream":true,"input":"hi"}`)
	if code != http.StatusOK {
		t.Fatalf("responses stream by alias = %d %s", code, raw)
	}
	if seen := aliasSSEModels(t, raw); len(seen) != 1 || !seen[aliasFlashPublic] {
		t.Fatalf("bridged responses stream models = %v, want only %q", seen, aliasFlashPublic)
	}

	// Responses-native model relayed straight from upstream /responses.
	code, raw = aliasRequest(t, gwSrv.URL, apiKey, "/v1/responses",
		`{"model":"read-image","stream":false,"input":"hi"}`)
	if code != http.StatusOK {
		t.Fatalf("native responses by alias = %d %s", code, raw)
	}
	_ = json.Unmarshal([]byte(raw), &respObj)
	if respObj.Model != "read-image" {
		t.Fatalf("native responses echoed model %q, want read-image", respObj.Model)
	}

	code, raw = aliasRequest(t, gwSrv.URL, apiKey, "/v1/responses",
		`{"model":"read-image","stream":true,"input":"hi"}`)
	if code != http.StatusOK {
		t.Fatalf("native responses stream by alias = %d %s", code, raw)
	}
	if seen := aliasSSEModels(t, raw); len(seen) != 1 || !seen["read-image"] {
		t.Fatalf("native responses stream models = %v, want only read-image", seen)
	}

	// A stored response read back later still names the published ID.
	code, raw = aliasGet(t, gwSrv.URL, apiKey, "/v1/responses/"+respObj.ID)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/responses/{id} = %d %s", code, raw)
	}
	var stored struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal([]byte(raw), &stored)
	if stored.Model != "read-image" {
		t.Fatalf("stored response model = %q, want read-image", stored.Model)
	}
}

// TestModelAliasBeatsDisplayNameFallback proves an exact alias outranks the catalog's
// display-name matching, so a published ID never resolves to a different model. The alias
// here is dspro-high's display name, which the catalog would otherwise match first.
func TestModelAliasBeatsDisplayNameFallback(t *testing.T) {
	_, gwSrv, _, _, apiKey, capUp := setupTestGatewayEnvWithPolicy(t, true, withAliases(map[string]string{
		"kimi-k3": "DeepSeek-V4-Pro",
	}), aliasEchoUpstream)

	code, raw := aliasRequest(t, gwSrv.URL, apiKey, "/v1/chat/completions",
		`{"model":"DeepSeek-V4-Pro","stream":false,"messages":[{"role":"user","content":"hi"}]}`)
	if code != http.StatusOK {
		t.Fatalf("chat by alias shadowing a display name = %d %s", code, raw)
	}
	capUp.mu.Lock()
	upstreamModel, _ := capUp.body["model"].(string)
	capUp.mu.Unlock()
	if upstreamModel != "kimi-k3" {
		t.Fatalf("published alias resolved to %q, want kimi-k3", upstreamModel)
	}
}

// TestCanonicalModelIDOutranksCollidingAlias proves the documented precedence for a
// hand-edited config where an alias reuses another model's canonical ID: the real model
// keeps that ID and the stale alias cannot hijack it.
func TestCanonicalModelIDOutranksCollidingAlias(t *testing.T) {
	_, gwSrv, _, _, apiKey, capUp := setupTestGatewayEnvWithPolicy(t, true, withAliases(map[string]string{
		"kimi-k3": "dsflash-high",
	}), aliasEchoUpstream)

	code, raw := aliasRequest(t, gwSrv.URL, apiKey, "/v1/chat/completions",
		`{"model":"dsflash-high","stream":false,"messages":[{"role":"user","content":"hi"}]}`)
	if code != http.StatusOK {
		t.Fatalf("chat by canonical id = %d %s", code, raw)
	}
	capUp.mu.Lock()
	upstreamModel, _ := capUp.body["model"].(string)
	capUp.mu.Unlock()
	if upstreamModel != "dsflash-high" {
		t.Fatalf("canonical id resolved to %q, want dsflash-high", upstreamModel)
	}
}

// TestModelAliasAsDefaultModel proves the configured default model may be given either as
// the canonical ID or as the ID the gateway publishes.
func TestModelAliasAsDefaultModel(t *testing.T) {
	_, gwSrv, _, _, apiKey, capUp := setupTestGatewayEnvWithPolicy(t, true, func(cfg *config.Config) {
		withAliases(map[string]string{"dsflash-high": aliasFlashPublic})(cfg)
		cfg.Gateway.DefaultModel = aliasFlashPublic
	}, aliasEchoUpstream)

	code, raw := aliasRequest(t, gwSrv.URL, apiKey, "/v1/chat/completions",
		`{"stream":false,"messages":[{"role":"user","content":"hi"}]}`)
	if code != http.StatusOK {
		t.Fatalf("model-less request = %d %s", code, raw)
	}
	capUp.mu.Lock()
	upstreamModel, _ := capUp.body["model"].(string)
	capUp.mu.Unlock()
	if upstreamModel != "dsflash-high" {
		t.Fatalf("default model %q resolved to upstream %q, want dsflash-high", aliasFlashPublic, upstreamModel)
	}
}

// TestModelAliasSatisfiesCanonicalKeyAllowlist proves a key restricted to the canonical
// ID still admits callers that send the published alias.
func TestModelAliasSatisfiesCanonicalKeyAllowlist(t *testing.T) {
	_, gwSrv, _, _, apiKey, _ := setupTestGatewayEnvWithPolicy(t, true, func(cfg *config.Config) {
		withAliases(map[string]string{"dsflash-high": aliasFlashPublic})(cfg)
		cfg.Gateway.APIKeys = []config.APIKey{{
			ID: "alias-key", Name: "Alias Key", Key: "sk-brm-test-key-001", Enabled: true,
			RestrictModels: true, AllowedModels: []string{"dsflash-high"},
		}}
	}, aliasEchoUpstream)

	code, raw := aliasRequest(t, gwSrv.URL, apiKey, "/v1/chat/completions",
		`{"model":"`+aliasFlashPublic+`","stream":false,"messages":[{"role":"user","content":"hi"}]}`)
	if code != http.StatusOK {
		t.Fatalf("alias was rejected by a canonical-only allowlist: %d %s", code, raw)
	}

	code, raw = aliasRequest(t, gwSrv.URL, apiKey, "/v1/chat/completions",
		`{"model":"kimi-k3","stream":false,"messages":[{"role":"user","content":"hi"}]}`)
	if code != http.StatusForbidden {
		t.Fatalf("disallowed model returned %d %s, want 403", code, raw)
	}
}

// TestModelAliasCannotWidenKeyAllowlist proves a published ID only widens a key allowlist
// for the model it belongs to: an alias that also names another model's canonical ID must
// not admit that other model.
func TestModelAliasCannotWidenKeyAllowlist(t *testing.T) {
	_, gwSrv, _, _, apiKey, _ := setupTestGatewayEnvWithPolicy(t, true, func(cfg *config.Config) {
		// Equivalent to a hand-edited config: kimi-k3 published under dsflash-high's ID.
		withAliases(map[string]string{"kimi-k3": "dsflash-high"})(cfg)
		cfg.Gateway.APIKeys = []config.APIKey{{
			ID: "alias-key", Name: "Alias Key", Key: "sk-brm-test-key-001", Enabled: true,
			RestrictModels: true, AllowedModels: []string{"dsflash-high"},
		}}
	}, aliasEchoUpstream)

	code, raw := aliasRequest(t, gwSrv.URL, apiKey, "/v1/chat/completions",
		`{"model":"kimi-k3","stream":false,"messages":[{"role":"user","content":"hi"}]}`)
	if code != http.StatusForbidden {
		t.Fatalf("allowlist leaked across models: kimi-k3 returned %d %s, want 403", code, raw)
	}

	code, raw = aliasRequest(t, gwSrv.URL, apiKey, "/v1/chat/completions",
		`{"model":"dsflash-high","stream":false,"messages":[{"role":"user","content":"hi"}]}`)
	if code != http.StatusOK {
		t.Fatalf("allowlisted canonical model rejected: %d %s", code, raw)
	}
}
