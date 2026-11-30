package openai

import (
	"encoding/json"
)

func normalizeChatTools(tools []json.RawMessage, legacyFuncs []json.RawMessage) []any {
	out := make([]any, 0, len(tools)+len(legacyFuncs))
	for _, raw := range tools {
		var m map[string]any
		if json.Unmarshal(raw, &m) == nil && m != nil {
			if m["type"] == "function" {
				if fn, ok := m["function"].(map[string]any); ok {
					if _, hasStrict := fn["strict"]; !hasStrict {
						fn["strict"] = false // Mirrors brain.mjs convertTools$2 default strict: false
					}
				}
			}
			out = append(out, m)
		}
	}
	for _, raw := range legacyFuncs {
		var fn map[string]any
		if json.Unmarshal(raw, &fn) == nil && fn != nil {
			if _, hasStrict := fn["strict"]; !hasStrict {
				fn["strict"] = false
			}
			out = append(out, map[string]any{
				"type":     "function",
				"function": fn,
			})
		}
	}
	return out
}

func normalizeChatToolChoice(toolChoice, legacyFuncCall json.RawMessage) any {
	if len(toolChoice) > 0 && string(toolChoice) != "null" {
		var v any
		if json.Unmarshal(toolChoice, &v) == nil {
			return v
		}
	}
	if len(legacyFuncCall) > 0 && string(legacyFuncCall) != "null" {
		var s string
		if json.Unmarshal(legacyFuncCall, &s) == nil {
			return s
		}
		var obj map[string]any
		if json.Unmarshal(legacyFuncCall, &obj) == nil {
			if name, ok := obj["name"].(string); ok && name != "" {
				return map[string]any{
					"type":     "function",
					"function": map[string]any{"name": name},
				}
			}
		}
	}
	return nil
}

func normalizeResponsesTools(tools []json.RawMessage) []any {
	out := make([]any, 0, len(tools))
	for _, raw := range tools {
		var m map[string]any
		if json.Unmarshal(raw, &m) != nil || m == nil {
			continue
		}
		// Flatten chat-completions style {type:"function", function:{name,...}} if passed to /v1/responses
		if m["type"] == "function" {
			if fn, ok := m["function"].(map[string]any); ok {
				flat := map[string]any{"type": "function"}
				for k, v := range fn {
					flat[k] = v
				}
				if _, hasStrict := flat["strict"]; !hasStrict {
					flat["strict"] = false
				}
				out = append(out, flat)
				continue
			}
			if _, hasStrict := m["strict"]; !hasStrict {
				m["strict"] = false
			}
		}
		out = append(out, m)
	}
	return out
}

func responsesToolsToChatTools(tools []json.RawMessage) []any {
	out := make([]any, 0, len(tools))
	for _, raw := range tools {
		var m map[string]any
		if json.Unmarshal(raw, &m) != nil || m == nil {
			continue
		}
		typ, _ := m["type"].(string)
		if typ == "function" {
			if fn, hasNested := m["function"].(map[string]any); hasNested {
				if _, hasStrict := fn["strict"]; !hasStrict {
					fn["strict"] = false
				}
				out = append(out, m)
				continue
			}
			fn := map[string]any{}
			if name, ok := m["name"]; ok {
				fn["name"] = name
			}
			if desc, ok := m["description"]; ok {
				fn["description"] = desc
			}
			if params, ok := m["parameters"]; ok {
				fn["parameters"] = params
			}
			if strict, ok := m["strict"]; ok {
				fn["strict"] = strict
			} else {
				fn["strict"] = false
			}
			out = append(out, map[string]any{
				"type":     "function",
				"function": fn,
			})
		} else {
			out = append(out, m)
		}
	}
	return out
}

func responsesToolChoiceToChatToolChoice(raw json.RawMessage) any {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return nil
	}
	if m["type"] == "function" {
		if _, hasNested := m["function"].(map[string]any); hasNested {
			return m
		}
		if name, ok := m["name"].(string); ok && name != "" {
			return map[string]any{
				"type":     "function",
				"function": map[string]any{"name": name},
			}
		}
	}
	return m
}

func responsesTextFormatToChatResponseFormat(raw json.RawMessage) any {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return nil
	}
	typ, _ := m["type"].(string)
	switch typ {
	case "text":
		return map[string]any{"type": "text"}
	case "json_object":
		return map[string]any{"type": "json_object"}
	case "json_schema":
		js := map[string]any{}
		for _, k := range []string{"name", "description", "schema", "strict"} {
			if v, ok := m[k]; ok {
				js[k] = v
			}
		}
		return map[string]any{
			"type":        "json_schema",
			"json_schema": js,
		}
	default:
		return nil
	}
}

func chatToolsToResponsesTools(tools, legacyFuncs []json.RawMessage) []any {
	chatTools := normalizeChatTools(tools, legacyFuncs)
	out := make([]any, 0, len(chatTools))
	for _, item := range chatTools {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if m["type"] == "function" {
			if fn, ok := m["function"].(map[string]any); ok {
				flat := map[string]any{"type": "function"}
				for k, v := range fn {
					flat[k] = v
				}
				out = append(out, flat)
				continue
			}
		}
		out = append(out, m)
	}
	return out
}

func chatToolChoiceToResponsesToolChoice(toolChoice, legacyFuncCall json.RawMessage) any {
	tc := normalizeChatToolChoice(toolChoice, legacyFuncCall)
	if tc == nil {
		return nil
	}
	if s, ok := tc.(string); ok {
		return s
	}
	if m, ok := tc.(map[string]any); ok {
		if m["type"] == "function" {
			if fn, ok := m["function"].(map[string]any); ok {
				if name, ok := fn["name"].(string); ok {
					return map[string]any{"type": "function", "name": name}
				}
			}
		}
		return m
	}
	return tc
}

func chatResponseFormatToResponsesTextFormat(raw json.RawMessage) any {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return nil
	}
	typ, _ := m["type"].(string)
	switch typ {
	case "text", "json_object":
		return map[string]any{"type": typ}
	case "json_schema":
		out := map[string]any{"type": "json_schema"}
		if js, ok := m["json_schema"].(map[string]any); ok {
			for k, v := range js {
				out[k] = v
			}
		}
		return out
	default:
		return nil
	}
}

func cloneMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func asFloat(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case json.Number:
		f, _ := x.Float64()
		return f
	default:
		return 0
	}
}
