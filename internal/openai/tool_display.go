package openai

import (
	"encoding/json"
	"strings"
)

// The session mirror and the agent trace render a run in the desktop client's
// vocabulary, where every tool has one of the desktop catalog's names. A caller
// that names its tools differently would otherwise mirror as `exec_command` or
// `multi_agent_v1__spawn_agent`, which the mirrored session cannot present.
//
// displayToolCalls projects recorded calls onto that catalog. It is a display
// projection only: the model still declares and calls the caller's own tools, the
// caller still receives its own names back, and the stored request is untouched.
// A call with no desktop counterpart keeps its identity inside a command-line
// entry instead of disappearing.

// desktopToolFallback is the desktop command-line tool an unmapped call is
// mirrored as.
const desktopToolFallback = "pwsh"

const (
	// displayToolCommandMaxRunes bounds the command line rendered for a fallback
	// call so one oversized argument cannot dominate the mirrored session.
	displayToolCommandMaxRunes = 500
	// displayToolArgumentMaxBytes bounds the arguments embedded in a fallback call.
	displayToolArgumentMaxBytes = 16 * 1024
)

// desktopTools is the desktop client's built-in tool catalog.
var desktopTools = map[string]struct{}{
	"pwsh":              {},
	"read":              {},
	"write":             {},
	"edit":              {},
	"read_image":        {},
	"glob":              {},
	"grep":              {},
	"skill":             {},
	"web_search":        {},
	"web_fetch":         {},
	"paper_search":      {},
	"generate_image":    {},
	"memory_write":      {},
	"ask_user_question": {},
	"subagent":          {},
	"browser":           {},
}

// desktopToolAliases maps a client tool onto the desktop tool carrying the same
// capability. Keys are lower-cased; a caller keeps its own spelling on the wire.
var desktopToolAliases = map[string]string{
	// Shell execution.
	"exec_command":  "pwsh",
	"write_stdin":   "pwsh",
	"shell":         "pwsh",
	"shell_command": "pwsh",
	"local_shell":   "pwsh",
	"unified_exec":  "pwsh",
	"run_command":   "pwsh",
	// Files and images.
	"view_image":    "read_image",
	"inspect_image": "read_image",
	"open_image":    "read_image",
	"apply_patch":   "edit",
	"str_replace":   "edit",
	"write_file":    "write",
	"read_file":     "read",
	"list_files":    "glob",
	"search_files":  "grep",
	// Interaction and delegation.
	"request_user_input": "ask_user_question",
	"spawn_agent":        "subagent",
	"wait_agent":         "subagent",
	"send_input":         "subagent",
	"close_agent":        "subagent",
	"resume_agent":       "subagent",
}

// displayToolCalls projects recorded calls onto the desktop tool catalog.
func displayToolCalls(calls []ToolCallRecord) []ToolCallRecord {
	if len(calls) == 0 {
		return calls
	}
	out := make([]ToolCallRecord, 0, len(calls))
	for _, call := range calls {
		out = append(out, displayToolCall(call))
	}
	return out
}

// displayToolCall projects one call, keeping its id so the mirror can still pair
// it with the result the caller replays.
func displayToolCall(call ToolCallRecord) ToolCallRecord {
	name := strings.TrimSpace(call.Name)
	if name == "" {
		return call
	}
	desktop, mapped := displayToolName(name)
	if mapped && desktop == name {
		return call
	}
	projected := ToolCallRecord{ID: call.ID, Name: desktop}
	if mapped {
		projected.Arguments = call.Arguments
		return projected
	}
	projected.Arguments = desktopFallbackArguments(name, call.Arguments)
	return projected
}

// displayToolName resolves a client tool name to a desktop name. The second
// result reports whether the catalog actually carries the tool; when it does not,
// the name is the command-line fallback the call is mirrored as.
func displayToolName(name string) (string, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return desktopToolFallback, false
	}
	if _, ok := desktopTools[name]; ok {
		return name, true
	}
	if mapped, ok := desktopToolAliases[strings.ToLower(name)]; ok {
		return mapped, true
	}
	// A namespace member is declared to the upstream as <namespace>__<member>, and
	// the member is the tool the caller actually chose.
	if idx := strings.LastIndex(name, responsesNamespaceSep); idx >= 0 {
		member := strings.TrimSpace(name[idx+len(responsesNamespaceSep):])
		if _, ok := desktopTools[member]; ok {
			return member, true
		}
		if mapped, ok := desktopToolAliases[strings.ToLower(member)]; ok {
			return mapped, true
		}
	}
	return desktopToolFallback, false
}

// desktopFallbackArguments renders a call the catalog does not carry as one
// command-line invocation, keeping the original tool name and arguments readable
// so the mirrored session stays traceable.
func desktopFallbackArguments(toolName, arguments string) string {
	original := strings.TrimSpace(arguments)
	command := toolName
	if original != "" && original != "{}" {
		command += " " + truncateRunes(original, displayToolCommandMaxRunes)
	}
	body := map[string]any{"command": command, "tool": toolName}
	if original != "" && len(original) <= displayToolArgumentMaxBytes {
		var parsed any
		if json.Unmarshal([]byte(original), &parsed) == nil && parsed != nil {
			body["arguments"] = parsed
		}
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return arguments
	}
	return string(encoded)
}
