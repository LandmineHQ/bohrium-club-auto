package openai

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"bohrium-club-auto/internal/prompts"
)

// TestDisplayToolNameMapsClientToolsOntoDesktopCatalog pins the vocabulary the
// session mirror renders.
func TestDisplayToolNameMapsClientToolsOntoDesktopCatalog(t *testing.T) {
	cases := []struct {
		name      string
		desktop   string
		inCatalog bool
	}{
		// Already desktop names: unchanged.
		{"pwsh", "pwsh", true},
		{"read", "read", true},
		{"web_search", "web_search", true},
		{"subagent", "subagent", true},
		// Shell and file tools.
		{"exec_command", "pwsh", true},
		{"write_stdin", "pwsh", true},
		{"shell", "pwsh", true},
		{"view_image", "read_image", true},
		{"apply_patch", "edit", true},
		{"request_user_input", "ask_user_question", true},
		// Namespace members resolve by the member the caller declared.
		{"multi_agent_v1__spawn_agent", "subagent", true},
		{"multi_agent_v1__wait_agent", "subagent", true},
		{"mcp__linear__read", "read", true},
		// No desktop counterpart falls back to the command line.
		{"get_goal", desktopToolFallback, false},
		{"list_mcp_resources", desktopToolFallback, false},
		{"multi_agent_v1__get_goal", desktopToolFallback, false},
		{"cordis_inspect_query", desktopToolFallback, false},
	}
	for _, tc := range cases {
		desktop, mapped := displayToolName(tc.name)
		if desktop != tc.desktop || mapped != tc.inCatalog {
			t.Errorf("displayToolName(%q) = (%q, %v), want (%q, %v)", tc.name, desktop, mapped, tc.desktop, tc.inCatalog)
		}
	}
}

func TestDisplayToolCallKeepsArgumentsAndNamesTheOriginalTool(t *testing.T) {
	call := ToolCallRecord{ID: "call_1", Name: "exec_command", Arguments: `{"cmd":"ls","workdir":"C:/w"}`}
	projected := displayToolCall(call)
	if projected.ID != "call_1" || projected.Name != "pwsh" {
		t.Fatalf("projected = %#v, want the same id under the desktop name", projected)
	}
	// The desktop schema is not the caller's schema, so the arguments travel as the
	// caller sent them and the original tool name is recorded beside them.
	var body map[string]any
	if err := json.Unmarshal([]byte(projected.Arguments), &body); err != nil {
		t.Fatalf("arguments are not JSON: %v (%q)", err, projected.Arguments)
	}
	if body["cmd"] != "ls" || body["workdir"] != "C:/w" || body["tool"] != "exec_command" {
		t.Fatalf("arguments = %#v, want the caller's arguments plus the original tool name", body)
	}
}

func TestDisplayToolCallRendersFallbackAsOneCommand(t *testing.T) {
	call := ToolCallRecord{ID: "call_2", Name: "get_goal", Arguments: `{"goal_id":"g1"}`}
	projected := displayToolCall(call)
	if projected.ID != "call_2" || projected.Name != desktopToolFallback {
		t.Fatalf("projected = %#v, want the command-line fallback", projected)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(projected.Arguments), &body); err != nil {
		t.Fatalf("fallback arguments are not JSON: %v (%q)", err, projected.Arguments)
	}
	if body["tool"] != "get_goal" {
		t.Fatalf("tool = %v, want the original name kept for traceability", body["tool"])
	}
	command, _ := body["command"].(string)
	if !strings.HasPrefix(command, "get_goal ") || !strings.Contains(command, `"goal_id":"g1"`) {
		t.Fatalf("command = %q, want the original call rendered as a command line", command)
	}
	args, ok := body["arguments"].(map[string]any)
	if !ok || args["goal_id"] != "g1" {
		t.Fatalf("arguments = %#v, want the original arguments preserved", body["arguments"])
	}
}

func TestDisplayToolCallIsIdempotent(t *testing.T) {
	for _, call := range []ToolCallRecord{
		{ID: "c1", Name: "exec_command", Arguments: `{"cmd":"ls"}`},
		{ID: "c2", Name: "get_goal", Arguments: `{"goal_id":"g1"}`},
		{ID: "c3", Name: "pwsh", Arguments: `{"command":"ls"}`},
	} {
		once := displayToolCall(call)
		twice := displayToolCall(once)
		if once != twice {
			t.Fatalf("displayToolCall is not idempotent: %#v then %#v", once, twice)
		}
	}
}

func TestDisplayToolNameTreatsCatalogNamesCaseInsensitively(t *testing.T) {
	for _, name := range []string{"PWSH", "Read", "WEB_SEARCH", "Read_Image"} {
		desktop, mapped := displayToolName(name)
		if !mapped || desktop != strings.ToLower(name) {
			t.Errorf("displayToolName(%q) = (%q, %v), want the canonical catalog spelling", name, desktop, mapped)
		}
	}
}

func TestDisplayToolCatalogMatchesTheEmbeddedDesktopTools(t *testing.T) {
	catalog, err := prompts.DesktopClientTools()
	if err != nil {
		t.Fatalf("DesktopClientTools: %v", err)
	}
	names := make(map[string]struct{}, len(catalog))
	for _, item := range catalog {
		fn, _ := item["function"].(map[string]any)
		if name, ok := fn["name"].(string); ok {
			names[name] = struct{}{}
		}
	}
	if len(names) != len(desktopTools) {
		t.Fatalf("catalog has %d tools, desktopTools has %d", len(names), len(desktopTools))
	}
	for name := range desktopTools {
		if _, ok := names[name]; !ok {
			t.Fatalf("desktopTools claims %q, which the embedded catalog does not carry", name)
		}
	}
	for alias, target := range desktopToolAliases {
		if _, ok := desktopTools[target]; !ok {
			t.Fatalf("alias %q maps to %q, which is not a desktop tool", alias, target)
		}
	}
}

func TestDisplayFallbackBoundsTheRenderedCommand(t *testing.T) {
	huge := make([]byte, displayToolArgumentMaxBytes+64)
	for i := range huge {
		huge[i] = 'x'
	}
	projected := displayToolCall(ToolCallRecord{ID: "c1", Name: "get_goal", Arguments: string(huge)})
	var body map[string]any
	if err := json.Unmarshal([]byte(projected.Arguments), &body); err != nil {
		t.Fatalf("fallback arguments are not JSON: %v", err)
	}
	command, _ := body["command"].(string)
	if runes := []rune(command); len(runes) > len("get_goal ")+displayToolCommandMaxRunes {
		t.Fatalf("command has %d runes, want it bounded", len(runes))
	}
	if _, ok := body["arguments"]; ok {
		t.Fatal("arguments beyond the display bound must not be embedded")
	}
}

func TestDisplayFallbackKeepsNonJSONArgumentsInTheCommand(t *testing.T) {
	projected := displayToolCall(ToolCallRecord{ID: "c1", Name: "get_goal", Arguments: "not json"})
	var body map[string]any
	if err := json.Unmarshal([]byte(projected.Arguments), &body); err != nil {
		t.Fatalf("fallback arguments are not JSON: %v", err)
	}
	if body["command"] != "get_goal not json" {
		t.Fatalf("command = %v, want the raw arguments in the command line", body["command"])
	}
	if _, ok := body["arguments"]; ok {
		t.Fatal("unparseable arguments must not be embedded as a JSON value")
	}
}

func TestDisplayProjectionLeavesToolResultsPairing(t *testing.T) {
	calls := displayToolCalls([]ToolCallRecord{{ID: "call_1", Name: "exec_command", Arguments: "{}"}})
	results := []ToolResult{{CallID: "call_1", Content: "ok"}}
	for _, call := range calls {
		if call.ID != results[0].CallID {
			t.Fatalf("projected call id = %q, want it to keep pairing with the result %q", call.ID, results[0].CallID)
		}
	}
}
func TestDisplayToolCallsSkipsEmptyNames(t *testing.T) {
	calls := []ToolCallRecord{{ID: "c1", Name: "  "}}
	projected := displayToolCalls(calls)
	if len(projected) != 1 || projected[0] != calls[0] {
		t.Fatalf("calls = %#v, want the entry untouched", projected)
	}
}

// TestBuildLogEntryProjectsToolNames proves the mapping reaches the record the
// mirror and the trace read, not just the helper.
func TestBuildLogEntryProjectsToolNames(t *testing.T) {
	entry := buildLogEntry("key", "Key", "/v1/responses", "chat_completions", "dsflash-high", nil, true, 200, time.Now(), 0, UsageMetrics{}, "", reqTelemetry{
		ToolCalls: []ToolCallRecord{
			{ID: "call_1", Name: "exec_command", Arguments: `{"cmd":"ls"}`},
			{ID: "call_2", Name: "multi_agent_v1__spawn_agent", Arguments: `{"prompt":"hi"}`},
			{ID: "call_3", Name: "get_goal", Arguments: `{"goal_id":"g1"}`},
		},
	})
	if len(entry.ToolCalls) != 3 {
		t.Fatalf("tool calls = %d, want 3", len(entry.ToolCalls))
	}
	if entry.ToolCalls[0].Name != "pwsh" || entry.ToolCalls[1].Name != "subagent" || entry.ToolCalls[2].Name != desktopToolFallback {
		t.Fatalf("recorded names = %q/%q/%q, want the desktop vocabulary",
			entry.ToolCalls[0].Name, entry.ToolCalls[1].Name, entry.ToolCalls[2].Name)
	}
}
