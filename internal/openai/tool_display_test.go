package openai

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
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

func TestDisplayToolCallKeepsIDAndArgumentsForMappedTools(t *testing.T) {
	call := ToolCallRecord{ID: "call_1", Name: "exec_command", Arguments: `{"cmd":"ls","workdir":"C:/w"}`}
	projected := displayToolCall(call)
	if projected.ID != "call_1" || projected.Name != "pwsh" {
		t.Fatalf("projected = %#v, want the same id under the desktop name", projected)
	}
	if projected.Arguments != call.Arguments {
		t.Fatalf("arguments = %q, want them untouched for a mapped tool", projected.Arguments)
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
