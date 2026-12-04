package openai

import (
	"encoding/json"
	"math"
)

// schemaTypeNames maps the compact numeric type tags some clients put in a tool
// schema onto the JSON Schema type names the upstream validates. The tags follow
// the client's internal schema enum (1 string, 2 number, 3 integer, 4 boolean,
// 5 array, 6 object); forwarding one verbatim makes the upstream reject the
// whole request with `... /properties/<field>/type: 3 is not valid`.
var schemaTypeNames = map[int64]string{
	1: "string",
	2: "number",
	3: "integer",
	4: "boolean",
	5: "array",
	6: "object",
}

// normalizeToolSchema rewrites a tool parameter schema into the JSON Schema
// dialect the upstream validates. Only `type` values carrying a numeric enum tag
// are rewritten; standard type names, union type arrays, and every other keyword
// are preserved. The input is never modified: maps and slices are copied because
// a request's decoded tools are also read by the caller-side projection.
func normalizeToolSchema(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			if k == "type" {
				if name, ok := schemaTypeName(item); ok {
					out[k] = name
					continue
				}
				// A union type carries its members as bare values, so each one
				// is translated without needing its own `type` key.
				if members, ok := item.([]any); ok {
					out[k] = normalizeSchemaTypeUnion(members)
					continue
				}
			}
			out[k] = normalizeToolSchema(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = normalizeToolSchema(item)
		}
		return out
	default:
		return value
	}
}

// normalizeSchemaTypeUnion translates the members of a union `type` array while
// leaving every member the enum does not name untouched.
func normalizeSchemaTypeUnion(members []any) []any {
	out := make([]any, len(members))
	for i, member := range members {
		if name, ok := schemaTypeName(member); ok {
			out[i] = name
			continue
		}
		out[i] = normalizeToolSchema(member)
	}
	return out
}

// schemaTypeName resolves one numeric enum tag, accepting only integral values
// that name a known JSON Schema type.
func schemaTypeName(value any) (string, bool) {
	var tag int64
	switch t := value.(type) {
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) || t != math.Trunc(t) || t < math.MinInt64 || t > math.MaxInt64 {
			return "", false
		}
		tag = int64(t)
	case int:
		tag = int64(t)
	case int64:
		tag = t
	case json.Number:
		parsed, err := t.Int64()
		if err != nil {
			return "", false
		}
		tag = parsed
	default:
		return "", false
	}
	name, ok := schemaTypeNames[tag]
	return name, ok
}

func normalizeChatTools(tools []json.RawMessage, legacyFuncs []json.RawMessage) []any {
	out := make([]any, 0, len(tools)+len(legacyFuncs))
	for _, raw := range tools {
		var m map[string]any
		if json.Unmarshal(raw, &m) == nil && m != nil {
			// Chat Completions defines function tools only, and the upstream rejects
			// every other declaration outright.
			if m["type"] != "function" {
				continue
			}
			if fn, ok := m["function"].(map[string]any); ok {
				if _, hasStrict := fn["strict"]; !hasStrict {
					fn["strict"] = false // Mirrors brain.mjs convertTools$2 default strict: false
				}
				if params, hasParams := fn["parameters"]; hasParams && params != nil {
					fn["parameters"] = normalizeToolSchema(params)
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
			if params, hasParams := fn["parameters"]; hasParams && params != nil {
				fn["parameters"] = normalizeToolSchema(params)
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
		if m["type"] != "function" {
			// Chat Completions defines function tools only, and a Responses
			// upstream rejects every other declaration outright.
			continue
		}
		if fn, ok := m["function"].(map[string]any); ok {
			flat := map[string]any{"type": "function"}
			for k, v := range fn {
				flat[k] = v
			}
			out = append(out, flat)
			continue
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
