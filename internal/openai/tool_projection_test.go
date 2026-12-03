package openai

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"bohrium-club-auto/internal/bohrium"
)

// codexToolsFixture reproduces the declaration shapes Codex sends: flat
// Responses function tools, a `namespace` container grouping its multi-agent
// tools, and a server-hosted `web_search` tool. The container is what made the
// upstream reject every request with `tools[N].type: unknown variant`.
const codexToolsFixture = `[
  {"type":"function","name":"exec_command","description":"Run a command","parameters":{"type":"object","properties":{"cmd":{"type":"string"}},"required":["cmd"],"additionalProperties":false},"strict":false},
  {"type":"function","function":{"name":"write_stdin","description":"Write to a session","parameters":{"type":"object","properties":{"session_id":{"type":"integer"}}}}},
  {"type":"namespace","name":"multi_agent_v1","description":"Tools for spawning and managing sub-agents.","tools":[
    {"type":"function","name":"spawn_agent","description":"Spawn a sub-agent.","parameters":{"type":"object","properties":{"prompt":{"type":"string"}},"required":["prompt"]},"strict":false},
    {"type":"custom","name":"apply_patch","description":"Apply a patch.","format":{"type":"grammar","syntax":"lark","definition":"start: patch"}}
  ]},
  {"type":"web_search","external_web_access":false}
]`

func decodeToolsFixture(t *testing.T, raw string) []json.RawMessage {
	t.Helper()
	var tools []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &tools); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	return tools
}

func toolNamesOf(t *testing.T, tools []any) []string {
	t.Helper()
	names := make([]string, 0, len(tools))
	for _, raw := range tools {
		item, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("tool declaration is not an object: %#v", raw)
		}
		fn, ok := item["function"].(map[string]any)
		if !ok {
			t.Fatalf("tool declaration has no function body: %#v", item)
		}
		name, _ := fn["name"].(string)
		names = append(names, name)
	}
	return names
}

// TestUpstreamToolsAreNeverAnythingButFunctions pins the invariant the upstream
// enforces: every forwarded declaration is {"type":"function","function":{...}}.
func TestUpstreamToolsAreNeverAnythingButFunctions(t *testing.T) {
	plan := newResponsesToolPlan(decodeToolsFixture(t, codexToolsFixture))
	for _, target := range [][]any{plan.chatTools(), plan.responsesTools()} {
		for _, raw := range target {
			item, ok := raw.(map[string]any)
			if !ok {
				t.Fatalf("declaration is not an object: %#v", raw)
			}
			if item["type"] != "function" {
				t.Fatalf("forwarded tool type = %v, want function", item["type"])
			}
		}
	}
}

func TestNamespaceContainerFlattensToQualifiedFunctionNames(t *testing.T) {
	plan := newResponsesToolPlan(decodeToolsFixture(t, codexToolsFixture))
	got := toolNamesOf(t, plan.chatTools())
	want := []string{"exec_command", "write_stdin", "multi_agent_v1__spawn_agent", "multi_agent_v1__apply_patch", internalWebSearchTool}
	if len(got) != len(want) {
		t.Fatalf("names = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("names = %v, want %v", got, want)
		}
	}
}

func TestHostedWebSearchIsProjectedForTheGatewayToAnswer(t *testing.T) {
	plan := newResponsesToolPlan(decodeToolsFixture(t, codexToolsFixture))
	if !plan.hasInternalTools() {
		t.Fatal("a hosted web_search declaration must start the gateway-side tool loop")
	}
	origin, ok := plan.origin(internalWebSearchTool)
	if !ok || !origin.Internal {
		t.Fatalf("web_search origin = %#v (found=%v), want a gateway-executed tool", origin, ok)
	}
	if !plan.isInternalToolName(internalWebSearchTool) || plan.isInternalToolName("exec_command") {
		t.Fatal("internal tool names must be limited to the hosted declaration")
	}
	// It still reaches the model as a plain function with one query string.
	tools := plan.chatTools()
	fn := tools[len(tools)-1].(map[string]any)["function"].(map[string]any)
	params, _ := fn["parameters"].(map[string]any)
	props, _ := params["properties"].(map[string]any)
	if _, ok := props["query"].(map[string]any); !ok {
		t.Fatalf("web_search parameters = %#v, want a query field", params)
	}
}

func TestDeclaredFunctionWinsOverTheHostedSearchName(t *testing.T) {
	raw := `[
	  {"type":"function","name":"web_search","parameters":{"type":"object"}},
	  {"type":"web_search"}
	]`
	plan := newResponsesToolPlan(decodeToolsFixture(t, raw))
	if plan.hasInternalTools() {
		t.Fatal("a caller function already named web_search keeps the name; the hosted declaration cannot claim it")
	}
}

// TestDeclaredFunctionWinsRegardlessOfDeclarationOrder pins the two-pass rule: a
// caller tool declared after the container or hosted declaration still owns its name.
func TestDeclaredFunctionWinsRegardlessOfDeclarationOrder(t *testing.T) {
	raw := `[
	  {"type":"web_search"},
	  {"type":"namespace","name":"multi_agent_v1","description":"group","tools":[{"type":"function","name":"spawn_agent","parameters":{"type":"object"}}]},
	  {"type":"function","name":"web_search","parameters":{"type":"object"}},
	  {"type":"function","name":"multi_agent_v1__spawn_agent","parameters":{"type":"object"}}
	]`
	plan := newResponsesToolPlan(decodeToolsFixture(t, raw))
	if plan.hasInternalTools() {
		t.Fatal("the caller's own web_search function must win over the hosted declaration")
	}
	origin, ok := plan.origin("multi_agent_v1__spawn_agent")
	if !ok || origin.Namespace != "" {
		t.Fatalf("origin = %#v, want the caller's top-level tool, not the namespace member", origin)
	}
}

// TestResponsesNativeCustomOutputIsProjectedToAFunctionResult covers the replayed
// history of a freeform tool on the responses-native upstream path.
func TestResponsesNativeCustomOutputIsProjectedToAFunctionResult(t *testing.T) {
	req := &ResponsesRequest{
		Model: "advanced",
		Tools: decodeToolsFixture(t, `[{"type":"custom","name":"apply_patch","description":"patch"}]`),
	}
	payload, _, err := NormalizeResponsesRequestForSciX(req, bohrium.SciXModel{ID: "advanced", API: "responses"}, []map[string]any{
		{"type": "message", "role": "user", "content": []map[string]any{{"type": "input_text", "text": "patch it"}}},
		{"type": "custom_tool_call", "call_id": "call_1", "name": "apply_patch", "input": "*** Begin Patch"},
		{"type": "custom_tool_call_output", "call_id": "call_1", "output": "done"},
	}, nil, SciXRequestOptions{})
	if err != nil {
		t.Fatalf("NormalizeResponsesRequestForSciX: %v", err)
	}
	input, _ := payload["input"].([]map[string]any)
	if len(input) != 3 {
		t.Fatalf("input items = %d, want 3", len(input))
	}
	if input[1]["type"] != "function_call" {
		t.Fatalf("replayed call type = %v, want function_call", input[1]["type"])
	}
	if input[2]["type"] != "function_call_output" {
		t.Fatalf("replayed result type = %v, want function_call_output", input[2]["type"])
	}
	if input[2]["call_id"] != "call_1" {
		t.Fatalf("replayed result call_id = %v, want call_1", input[2]["call_id"])
	}
}

// TestResponsesNativePathNeverOffersTheInternalTool pins the split: the
// responses-native upstream path has no loop, so it must not advertise a tool
// whose calls it cannot answer.
func TestResponsesNativePathNeverOffersTheInternalTool(t *testing.T) {
	plan := newResponsesToolPlan(decodeToolsFixture(t, codexToolsFixture))
	for _, raw := range plan.responsesTools() {
		item, _ := raw.(map[string]any)
		if item["name"] == internalWebSearchTool {
			t.Fatal("the responses-native tool list must not carry a gateway-executed tool")
		}
	}
	if got := plan.projectToolChoice(json.RawMessage(`{"type":"web_search"}`), false); got != "auto" {
		t.Fatalf("responses-native hosted tool_choice = %#v, want auto", got)
	}
	if got := plan.projectToolChoice(json.RawMessage(`{"type":"function","name":"web_search"}`), false); got != "auto" {
		t.Fatalf("responses-native internal tool_choice = %#v, want auto", got)
	}
}

func TestNamespaceMemberDescriptionCarriesContainerDescription(t *testing.T) {
	plan := newResponsesToolPlan(decodeToolsFixture(t, codexToolsFixture))
	tools := plan.chatTools()
	fn := tools[2].(map[string]any)["function"].(map[string]any)
	desc, _ := fn["description"].(string)
	if !strings.HasPrefix(desc, "Tools for spawning and managing sub-agents.") || !strings.Contains(desc, "Spawn a sub-agent.") {
		t.Fatalf("description = %q, want container description followed by member description", desc)
	}
}

func TestCustomToolProjectsToOneRequiredStringParameter(t *testing.T) {
	plan := newResponsesToolPlan(decodeToolsFixture(t, codexToolsFixture))
	fn := plan.chatTools()[3].(map[string]any)["function"].(map[string]any)
	params, _ := fn["parameters"].(map[string]any)
	props, _ := params["properties"].(map[string]any)
	input, ok := props[customToolInputParam].(map[string]any)
	if !ok {
		t.Fatalf("custom tool parameters = %#v, want one %q parameter", params, customToolInputParam)
	}
	if input["type"] != "string" {
		t.Fatalf("custom input type = %v, want string", input["type"])
	}
	required, _ := params["required"].([]any)
	if len(required) != 1 || required[0] != customToolInputParam {
		t.Fatalf("required = %#v, want [%q]", required, customToolInputParam)
	}
	if strict, _ := fn["strict"].(bool); strict {
		t.Fatal("a projected freeform tool must not claim strict schema support")
	}
	if desc, _ := input["description"].(string); !strings.Contains(desc, "start: patch") {
		t.Fatalf("input description = %q, want the grammar folded in", desc)
	}
}

func TestNestedChatStyleFunctionIsFlattened(t *testing.T) {
	plan := newResponsesToolPlan(decodeToolsFixture(t, codexToolsFixture))
	fn := plan.chatTools()[1].(map[string]any)["function"].(map[string]any)
	if fn["name"] != "write_stdin" {
		t.Fatalf("name = %v, want write_stdin", fn["name"])
	}
	params, _ := fn["parameters"].(map[string]any)
	if params["type"] != "object" {
		t.Fatalf("parameters = %#v, want the nested schema preserved", params)
	}
}

func TestRestoreNamespacedFunctionCall(t *testing.T) {
	plan := newResponsesToolPlan(decodeToolsFixture(t, codexToolsFixture))
	item := map[string]any{
		"id":        "fc_1",
		"type":      "function_call",
		"call_id":   "call_1",
		"name":      "multi_agent_v1__spawn_agent",
		"arguments": `{"prompt":"hi"}`,
	}
	plan.restoreCallItem(item)
	if item["name"] != "spawn_agent" || item["namespace"] != "multi_agent_v1" {
		t.Fatalf("restored item = %#v, want the bare name plus its container", item)
	}
	if item["type"] != "function_call" {
		t.Fatalf("type = %v, want function_call", item["type"])
	}
	if item["arguments"] != `{"prompt":"hi"}` {
		t.Fatalf("arguments = %v, want them untouched", item["arguments"])
	}
}

func TestRestoreCustomToolCallCarriesFreeformInput(t *testing.T) {
	plan := newResponsesToolPlan(decodeToolsFixture(t, codexToolsFixture))
	item := map[string]any{
		"id":        "fc_2",
		"type":      "function_call",
		"call_id":   "call_2",
		"name":      "multi_agent_v1__apply_patch",
		"arguments": `{"input":"*** Begin Patch\n*** End Patch"}`,
	}
	plan.restoreCallItem(item)
	if item["type"] != "custom_tool_call" {
		t.Fatalf("type = %v, want custom_tool_call", item["type"])
	}
	if item["name"] != "apply_patch" || item["namespace"] != "multi_agent_v1" {
		t.Fatalf("restored item = %#v, want the bare freeform name", item)
	}
	if item["input"] != "*** Begin Patch\n*** End Patch" {
		t.Fatalf("input = %q, want the decoded freeform text", item["input"])
	}
	if _, has := item["arguments"]; has {
		t.Fatal("a custom_tool_call must not keep JSON arguments")
	}
}

func TestRestoreLeavesUndeclaredCallsAlone(t *testing.T) {
	plan := newResponsesToolPlan(decodeToolsFixture(t, codexToolsFixture))
	item := map[string]any{"type": "function_call", "name": "not_declared", "arguments": "{}"}
	plan.restoreCallItem(item)
	if item["name"] != "not_declared" || item["namespace"] != nil {
		t.Fatalf("restored item = %#v, want it untouched", item)
	}
}

func TestRestoreKeepsTopLevelToolWhoseNameContainsSeparator(t *testing.T) {
	raw := `[{"type":"function","name":"multi_agent_v1__spawn_agent","parameters":{"type":"object"}}]`
	plan := newResponsesToolPlan(decodeToolsFixture(t, raw))
	item := map[string]any{"type": "function_call", "name": "multi_agent_v1__spawn_agent", "arguments": "{}"}
	plan.restoreCallItem(item)
	if item["name"] != "multi_agent_v1__spawn_agent" || item["namespace"] != nil {
		t.Fatalf("restored item = %#v, want a top-level name that merely contains the separator", item)
	}
}

func TestCollisionKeepsTheTopLevelTool(t *testing.T) {
	raw := `[
	  {"type":"function","name":"multi_agent_v1__spawn_agent","parameters":{"type":"object"}},
	  {"type":"namespace","name":"multi_agent_v1","description":"group","tools":[{"type":"function","name":"spawn_agent","parameters":{"type":"object"}}]}
	]`
	plan := newResponsesToolPlan(decodeToolsFixture(t, raw))
	if got := toolNamesOf(t, plan.chatTools()); len(got) != 1 || got[0] != "multi_agent_v1__spawn_agent" {
		t.Fatalf("names = %v, want only the top-level declaration", got)
	}
	item := map[string]any{"type": "function_call", "name": "multi_agent_v1__spawn_agent", "arguments": "{}"}
	plan.restoreCallItem(item)
	if item["namespace"] != nil {
		t.Fatalf("restored item = %#v, want the top-level tool's identity", item)
	}
}

func TestProjectToolChoiceOnFlattenedNames(t *testing.T) {
	plan := newResponsesToolPlan(decodeToolsFixture(t, codexToolsFixture))

	namespaced := json.RawMessage(`{"type":"function","name":"spawn_agent","namespace":"multi_agent_v1"}`)
	chatChoice, _ := plan.projectToolChoice(namespaced, true).(map[string]any)
	fn, _ := chatChoice["function"].(map[string]any)
	if fn["name"] != "multi_agent_v1__spawn_agent" {
		t.Fatalf("chat tool_choice = %#v, want the flattened name", chatChoice)
	}
	respChoice, _ := plan.projectToolChoice(namespaced, false).(map[string]any)
	if respChoice["name"] != "multi_agent_v1__spawn_agent" || respChoice["type"] != "function" {
		t.Fatalf("responses tool_choice = %#v, want the flat function name", respChoice)
	}

	memberCustom := json.RawMessage(`{"type":"custom","name":"apply_patch","namespace":"multi_agent_v1"}`)
	choice, _ := plan.projectToolChoice(memberCustom, true).(map[string]any)
	fn, _ = choice["function"].(map[string]any)
	if fn["name"] != "multi_agent_v1__apply_patch" {
		t.Fatalf("namespaced custom tool_choice = %#v, want the projected name", choice)
	}

	// A bare name only resolves when a top-level tool of that name exists, so a
	// freeform tool declared outside a container keeps its own name.
	topLevel := newResponsesToolPlan(decodeToolsFixture(t, `[{"type":"custom","name":"apply_patch","description":"patch"}]`))
	choice, _ = topLevel.projectToolChoice(json.RawMessage(`{"type":"custom","name":"apply_patch"}`), true).(map[string]any)
	fn, _ = choice["function"].(map[string]any)
	if fn["name"] != "apply_patch" {
		t.Fatalf("top-level custom tool_choice = %#v, want apply_patch", choice)
	}
	// A bare name that no declaration owns cannot be honoured.
	if got := plan.projectToolChoice(json.RawMessage(`{"type":"function","name":"apply_patch"}`), true); got != "auto" {
		t.Fatalf("undeclared bare choice = %#v, want auto", got)
	}

	// A choice that names a tool nothing declares cannot be honoured upstream.
	dropped := json.RawMessage(`{"type":"function","name":"apply_patch_preview"}`)
	if got := plan.projectToolChoice(dropped, true); got != "auto" {
		t.Fatalf("undeclared choice = %#v, want auto", got)
	}
	// Forcing the hosted search resolves to the gateway-executed function.
	hosted := json.RawMessage(`{"type":"web_search"}`)
	hostedChoice, _ := plan.projectToolChoice(hosted, true).(map[string]any)
	hostedFn, _ := hostedChoice["function"].(map[string]any)
	if hostedFn["name"] != internalWebSearchTool {
		t.Fatalf("hosted tool_choice = %#v, want the gateway-executed function", hostedChoice)
	}
	if got := plan.projectToolChoice(json.RawMessage(`"required"`), true); got != "required" {
		t.Fatalf("string choice = %#v, want it unchanged", got)
	}
}

func TestReplayedCallsAreProjectedOntoFlatNames(t *testing.T) {
	namespaced := map[string]any{"type": "function_call", "call_id": "call_1", "name": "spawn_agent", "namespace": "multi_agent_v1", "arguments": `{"prompt":"hi"}`}
	out := projectFunctionCallItem(namespaced)
	if out["name"] != "multi_agent_v1__spawn_agent" {
		t.Fatalf("name = %v, want the flat projected name", out["name"])
	}
	if _, has := out["namespace"]; has {
		t.Fatal("the upstream function_call must not carry a namespace field")
	}
	if namespaced["name"] != "spawn_agent" {
		t.Fatal("projecting a replayed call must not mutate the caller's item")
	}

	freeform := map[string]any{"type": "custom_tool_call", "call_id": "call_2", "name": "apply_patch", "input": "*** Begin Patch"}
	out = projectFunctionCallItem(freeform)
	if out["type"] != "function_call" || out["name"] != "apply_patch" {
		t.Fatalf("projected item = %#v, want a function_call for the same tool", out)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(out["arguments"].(string)), &args); err != nil {
		t.Fatalf("arguments = %v, want JSON", out["arguments"])
	}
	if args[customToolInputParam] != "*** Begin Patch" {
		t.Fatalf("arguments = %#v, want the freeform text under %q", args, customToolInputParam)
	}
}

// TestResponsesToChatRequestProjectsCodexTools covers the request the gateway
// actually forwards for a Codex turn.
func TestResponsesToChatRequestProjectsCodexTools(t *testing.T) {
	req := &ResponsesRequest{
		Model: "DeepSeek-V4.1-Flash",
		Tools: decodeToolsFixture(t, codexToolsFixture),
	}
	payload, _, err := ResponsesToChatRequest(req, bohrium.SciXModel{ID: "dsflash-high", API: "chat_completions"}, []map[string]any{
		{"type": "message", "role": "user", "content": []map[string]any{{"type": "input_text", "text": "hi"}}},
		{"type": "function_call", "call_id": "call_1", "name": "spawn_agent", "namespace": "multi_agent_v1", "arguments": "{}"},
		{"type": "function_call_output", "call_id": "call_1", "output": "done"},
	}, nil, SciXRequestOptions{})
	if err != nil {
		t.Fatalf("ResponsesToChatRequest: %v", err)
	}

	tools, _ := payload["tools"].([]any)
	if len(tools) != 5 {
		t.Fatalf("forwarded tools = %d, want 5", len(tools))
	}
	for _, raw := range tools {
		item := raw.(map[string]any)
		if item["type"] != "function" {
			t.Fatalf("forwarded tool type = %v, want function", item["type"])
		}
		if _, ok := item["function"].(map[string]any); !ok {
			t.Fatalf("forwarded tool has no function body: %#v", item)
		}
	}

	messages, _ := payload["messages"].([]map[string]any)
	var replayed string
	for _, msg := range messages {
		calls, _ := msg["tool_calls"].([]map[string]any)
		for _, call := range calls {
			fn, _ := call["function"].(map[string]any)
			replayed, _ = fn["name"].(string)
		}
	}
	if replayed != "multi_agent_v1__spawn_agent" {
		t.Fatalf("replayed call name = %q, want the flat projected name", replayed)
	}
}

// TestChatResponseToOpenAIResponseRestoresNamespacedCall covers the non-streaming
// reply a Codex turn receives for a namespaced call.
func TestChatResponseToOpenAIResponseRestoresNamespacedCall(t *testing.T) {
	req := &ResponsesRequest{Tools: decodeToolsFixture(t, codexToolsFixture)}
	chatResp := &ChatCompletionResponse{
		ID:      "chatcmpl-1",
		Created: 1700000000,
		Choices: []ChatCompletionChoice{{
			Index: 0,
			Message: ChatMessage{
				Role: "assistant",
				ToolCalls: []ChatToolCall{{
					ID:   "call_1",
					Type: "function",
					Function: ChatToolCallFunction{
						Name:      "multi_agent_v1__spawn_agent",
						Arguments: `{"prompt":"hi"}`,
					},
				}},
			},
			FinishReason: "tool_calls",
		}},
	}
	resp := ChatResponseToOpenAIResponse(chatResp, req, "dsflash-high", "resp_1")
	if len(resp.Output) != 1 {
		t.Fatalf("output items = %d, want 1", len(resp.Output))
	}
	item := resp.Output[0]
	if item["name"] != "spawn_agent" || item["namespace"] != "multi_agent_v1" {
		t.Fatalf("item = %#v, want the client's namespaced call", item)
	}
}

func TestStreamChatToResponsesRestoresNamespacedCall(t *testing.T) {
	req := &ResponsesRequest{Stream: true, Tools: decodeToolsFixture(t, codexToolsFixture)}
	body := strings.Join([]string{
		`data: {"id":"s1","object":"chat.completion.chunk","created":1700000001,"model":"dsflash-high","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"multi_agent_v1__spawn_agent","arguments":"{\"prompt\":"}}]},"finish_reason":null}]}`,
		`data: {"id":"s1","object":"chat.completion.chunk","created":1700000001,"model":"dsflash-high","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"hi\"}"}}]},"finish_reason":null}]}`,
		`data: {"id":"s1","object":"chat.completion.chunk","created":1700000001,"model":"dsflash-high","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`,
		`data: [DONE]`,
		``,
	}, "\n\n")

	rec := httptest.NewRecorder()
	if _, _, err := streamChatToResponsesSSE(t.Context(), rec, strings.NewReader(body), req, "dsflash-high", "resp_1", 0, true); err != nil {
		t.Fatalf("streamChatToResponsesSSE: %v", err)
	}

	var done map[string]any
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err != nil {
			continue
		}
		if ev["type"] != "response.output_item.done" {
			continue
		}
		item, _ := ev["item"].(map[string]any)
		if item["type"] == "function_call" {
			done = item
		}
	}
	if done == nil {
		t.Fatalf("no function_call output_item.done frame in %s", rec.Body.String())
	}
	if done["name"] != "spawn_agent" || done["namespace"] != "multi_agent_v1" {
		t.Fatalf("done item = %#v, want the client's namespaced call", done)
	}
	if done["arguments"] != `{"prompt":"hi"}` {
		t.Fatalf("arguments = %v, want the assembled arguments", done["arguments"])
	}
}

func TestPipeResponsesRestoresNamespacedCall(t *testing.T) {
	req := &ResponsesRequest{Stream: true, Tools: decodeToolsFixture(t, codexToolsFixture)}
	body := strings.Join([]string{
		`event: response.output_item.added`,
		`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","status":"in_progress","call_id":"call_1","name":"multi_agent_v1__spawn_agent","arguments":""}}`,
		``,
		`event: response.completed`,
		`data: {"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","output":[{"id":"fc_1","type":"function_call","status":"completed","call_id":"call_1","name":"multi_agent_v1__spawn_agent","arguments":"{}"}]}}`,
		``,
		``,
	}, "\n")

	rec := httptest.NewRecorder()
	if _, _, err := pipeResponsesSSE(t.Context(), rec, strings.NewReader(body), req, 0, true, ""); err != nil {
		t.Fatalf("pipeResponsesSSE: %v", err)
	}

	out := rec.Body.String()
	if strings.Contains(out, "multi_agent_v1__spawn_agent") {
		t.Fatalf("projected name leaked to the client: %s", out)
	}
	if !strings.Contains(out, `"name":"spawn_agent"`) || !strings.Contains(out, `"namespace":"multi_agent_v1"`) {
		t.Fatalf("restored call missing from the forwarded frames: %s", out)
	}
}
