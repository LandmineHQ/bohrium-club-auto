package openai

import (
	"strings"
)

// inputTextFromMessages returns the last user message content, matching what the
// client reports as gen_ai.input.messages for a single-turn request.
func inputTextFromMessages(messages []ChatMessage) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if !strings.EqualFold(strings.TrimSpace(messages[i].Role), "user") {
			continue
		}
		return strings.TrimSpace(traceTextContent(messages[i].Content))
	}
	return ""
}

// toolResultsFromMessages extracts the tool results the caller replays.
func toolResultsFromMessages(messages []ChatMessage) []ToolResult {
	var out []ToolResult
	for _, m := range messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role != "tool" && role != "function" {
			continue
		}
		callID := strings.TrimSpace(m.ToolCallID)
		if callID == "" && role == "function" {
			if name := strings.TrimSpace(m.Name); name != "" {
				callID = "call_" + name
			}
		}
		if callID == "" {
			continue
		}
		out = append(out, ToolResult{CallID: callID, Content: traceTextContent(m.Content)})
	}
	return out
}

// answeredToolCallIDs lists the tool calls a request answers, wherever those answers
// sit in the request, so the router can match them to the round that issued them.
func answeredToolCallIDs(results []ToolResult) []string {
	if len(results) == 0 {
		return nil
	}
	out := make([]string, 0, len(results))
	seen := make(map[string]bool, len(results))
	for _, result := range results {
		id := strings.TrimSpace(result.CallID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// toolCallsFromResponse extracts assistant tool calls from a non-stream response.
func toolCallsFromResponse(resp *ChatCompletionResponse) []ToolCallRecord {
	if resp == nil || len(resp.Choices) == 0 {
		return nil
	}
	var out []ToolCallRecord
	for _, tc := range resp.Choices[0].Message.ToolCalls {
		if strings.TrimSpace(tc.ID) == "" {
			continue
		}
		out = append(out, ToolCallRecord{ID: tc.ID, Name: tc.Function.Name, Arguments: tc.Function.Arguments})
	}
	return out
}

// inputTextFromResponseItems extracts the final user message from Responses input.
func inputTextFromResponseItems(items []map[string]any) string {
	for i := len(items) - 1; i >= 0; i-- {
		if role, _ := items[i]["role"].(string); strings.EqualFold(strings.TrimSpace(role), "user") {
			return strings.TrimSpace(traceTextContent(items[i]["content"]))
		}
	}
	return ""
}

// toolResultsFromResponseItems extracts caller-executed function outputs.
func toolResultsFromResponseItems(items []map[string]any) []ToolResult {
	var out []ToolResult
	for _, item := range items {
		kind, _ := item["type"].(string)
		if kind != "function_call_output" && kind != "custom_tool_call_output" {
			continue
		}
		id, _ := item["call_id"].(string)
		if id = strings.TrimSpace(id); id != "" {
			out = append(out, ToolResult{CallID: id, Content: traceTextContent(item["output"])})
		}
	}
	return out
}

// toolCallsFromResponseMap keeps the provider's call_id (not its output item id).
func toolCallsFromResponseMap(resp map[string]any) []ToolCallRecord {
	var out []ToolCallRecord
	for _, item := range traceResponseItems(resp["output"]) {
		kind, _ := item["type"].(string)
		if kind != "function_call" && kind != "custom_tool_call" {
			continue
		}
		id, _ := item["call_id"].(string)
		if id = strings.TrimSpace(id); id == "" {
			continue
		}
		name, _ := item["name"].(string)
		arguments, _ := item["arguments"].(string)
		if kind == "custom_tool_call" {
			arguments = customArgumentsFromInput(item["input"])
		}
		out = append(out, ToolCallRecord{ID: id, Name: name, Arguments: arguments})
	}
	return mergeToolCalls(out)
}

// outputTextFromResponseMap renders assistant output while omitting reasoning and
// tool argument payloads, which are separate telemetry fields.
func outputTextFromResponseMap(resp map[string]any) string {
	var parts []string
	for _, item := range traceResponseItems(resp["output"]) {
		if item["type"] != "message" || (item["role"] != nil && item["role"] != "assistant") {
			continue
		}
		if text := traceTextContent(item["content"]); text != "" {
			parts = append(parts, text)
		}
	}
	if len(parts) == 0 {
		text, _ := resp["output_text"].(string)
		return text
	}
	return strings.Join(parts, "\n")
}

func reasoningTextFromResponseMap(resp map[string]any) string {
	var parts []string
	for _, item := range traceResponseItems(resp["output"]) {
		if item["type"] != "reasoning" {
			continue
		}
		content := traceResponseItems(item["content"])
		if len(content) == 0 {
			content = traceResponseItems(item["summary"])
		}
		for _, part := range content {
			if text, ok := part["text"].(string); ok && text != "" {
				parts = append(parts, text)
			}
		}
	}
	return strings.Join(parts, "\n")
}

func finishReasonFromResponseMap(resp map[string]any) string {
	status, _ := resp["status"].(string)
	switch status {
	case "completed":
		if len(toolCallsFromResponseMap(resp)) > 0 {
			return "tool_calls"
		}
		return "stop"
	case "incomplete":
		if details, ok := resp["incomplete_details"].(map[string]any); ok {
			if details["reason"] == "max_output_tokens" {
				return "length"
			}
			if reason, _ := details["reason"].(string); reason != "" {
				return reason
			}
		}
		return "incomplete"
	case "failed":
		return "error"
	}
	return ""
}

func traceResponseItems(value any) []map[string]any {
	switch items := value.(type) {
	case []map[string]any:
		return items
	case []any:
		var out []map[string]any
		for _, raw := range items {
			if item, ok := raw.(map[string]any); ok {
				out = append(out, item)
			}
		}
		return out
	}
	return nil
}

func traceTextContent(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	var parts []string
	for _, item := range traceResponseItems(value) {
		switch item["type"] {
		case nil, "text", "input_text", "output_text":
			if text, ok := item["text"].(string); ok {
				parts = append(parts, text)
			}
		}
	}
	return strings.Join(parts, "\n")
}

// mergeToolCalls concatenates tool calls, keeping the first occurrence of each id.
func mergeToolCalls(sets ...[]ToolCallRecord) []ToolCallRecord {
	seen := make(map[string]struct{})
	var out []ToolCallRecord
	for _, set := range sets {
		for _, call := range set {
			id := strings.TrimSpace(call.ID)
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, call)
		}
	}
	return out
}
