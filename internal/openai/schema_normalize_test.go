package openai

import (
	"encoding/json"
	"testing"
)

// TestNormalizeToolSchemaMapsNumericTypeTags pins the enum translation the
// upstream requires: a compact numeric tag is rejected verbatim, while the
// matching JSON Schema type name is accepted.
func TestNormalizeToolSchemaMapsNumericTypeTags(t *testing.T) {
	cases := []struct {
		in   any
		want string
	}{
		{float64(1), "string"},
		{float64(2), "number"},
		{float64(3), "integer"},
		{float64(4), "boolean"},
		{float64(5), "array"},
		{float64(6), "object"},
	}
	for _, tc := range cases {
		got := normalizeToolSchema(map[string]any{"type": tc.in})
		if obj, ok := got.(map[string]any); !ok || obj["type"] != tc.want {
			t.Fatalf("type %v normalized to %#v, want %q", tc.in, got, tc.want)
		}
	}
}

// TestNormalizeToolSchemaLeavesUnknownValues pins that a value the enum does not
// name is left for the upstream to judge rather than being invented into a type.
func TestNormalizeToolSchemaLeavesUnknownValues(t *testing.T) {
	for _, value := range []any{float64(0), float64(7), 2.5, float64(-1), "integer", nil} {
		got := normalizeToolSchema(map[string]any{"type": value})
		obj, ok := got.(map[string]any)
		if !ok {
			t.Fatalf("normalize(%v) = %#v, want an object", value, got)
		}
		if obj["type"] != value {
			t.Fatalf("unknown type %v rewritten to %#v", value, obj["type"])
		}
	}
}

func TestNormalizeToolSchemaAcceptsJSONNumberTags(t *testing.T) {
	got := normalizeToolSchema(map[string]any{"type": json.Number("3")})
	if obj := got.(map[string]any); obj["type"] != "integer" {
		t.Fatalf("json.Number tag normalized to %#v, want integer", obj["type"])
	}
	if got := normalizeToolSchema(map[string]any{"type": json.Number("3.5")}); got.(map[string]any)["type"] != json.Number("3.5") {
		t.Fatalf("fractional json.Number tag was rewritten: %#v", got)
	}
}

// TestNormalizeToolSchemaRecursesIntoNestedSchema covers every place a schema may
// carry a type: properties, items, composition keywords, definitions, and
// default/example values that only look like a type.
func TestNormalizeToolSchemaRecursesIntoNestedSchema(t *testing.T) {
	schema := map[string]any{
		"type": float64(6),
		"properties": map[string]any{
			"Path":       map[string]any{"type": float64(1)},
			"ByteOffset": map[string]any{"type": float64(3), "default": float64(3)},
			"steps": map[string]any{
				"type": float64(5),
				"items": map[string]any{
					"type": float64(6),
					"properties": map[string]any{
						"status": map[string]any{"type": float64(1)},
					},
				},
			},
			"union":  map[string]any{"type": []any{float64(1), "null"}},
			"anyOf":  []any{map[string]any{"type": float64(2)}},
			"$defs":  map[string]any{"Flag": map[string]any{"type": float64(4)}},
			"inline": map[string]any{"enum": []any{"a", "b"}},
		},
		"required":             []any{"Path"},
		"additionalProperties": false,
	}

	got, ok := normalizeToolSchema(schema).(map[string]any)
	if !ok {
		t.Fatalf("normalized schema is not an object")
	}
	props := got["properties"].(map[string]any)
	wantTypes := map[string]any{
		"Path":       "string",
		"ByteOffset": "integer",
	}
	for field, want := range wantTypes {
		if typeOf := props[field].(map[string]any)["type"]; typeOf != want {
			t.Fatalf("%s.type = %#v, want %q", field, typeOf, want)
		}
	}
	if props["ByteOffset"].(map[string]any)["default"] != float64(3) {
		t.Fatalf("a non-type field was rewritten: %#v", props["ByteOffset"])
	}
	steps := props["steps"].(map[string]any)
	if steps["type"] != "array" {
		t.Fatalf("steps.type = %#v, want array", steps["type"])
	}
	items := steps["items"].(map[string]any)
	if items["type"] != "object" {
		t.Fatalf("steps.items.type = %#v, want object", items["type"])
	}
	if nested := items["properties"].(map[string]any)["status"].(map[string]any)["type"]; nested != "string" {
		t.Fatalf("steps.items.properties.status.type = %#v, want string", nested)
	}
	union := props["union"].(map[string]any)["type"].([]any)
	if len(union) != 2 || union[0] != "string" || union[1] != "null" {
		t.Fatalf("union type = %#v, want [string null]", union)
	}
	if anyOf := props["anyOf"].([]any)[0].(map[string]any)["type"]; anyOf != "number" {
		t.Fatalf("anyOf type = %#v, want number", anyOf)
	}
	if defined := props["$defs"].(map[string]any)["Flag"].(map[string]any)["type"]; defined != "boolean" {
		t.Fatalf("$defs type = %#v, want boolean", defined)
	}
	if got["required"].([]any)[0] != "Path" || got["additionalProperties"] != false {
		t.Fatalf("non-type keywords changed: %#v", got)
	}
}

// TestNormalizeToolSchemaDoesNotMutateInput keeps the request's decoded tools
// intact for the rest of the conversion.
func TestNormalizeToolSchemaDoesNotMutateInput(t *testing.T) {
	original := map[string]any{"type": float64(6), "properties": map[string]any{"Path": map[string]any{"type": float64(1)}}}
	_ = normalizeToolSchema(original)
	if original["type"] != float64(6) {
		t.Fatalf("input type mutated to %#v", original["type"])
	}
	if original["properties"].(map[string]any)["Path"].(map[string]any)["type"] != float64(1) {
		t.Fatalf("nested input mutated: %#v", original)
	}
}

// TestChatToolsForwardNormalizedSchema covers the /v1/chat/completions outbound
// path, including a legacy `functions` declaration.
func TestChatToolsForwardNormalizedSchema(t *testing.T) {
	var tools []json.RawMessage
	if err := json.Unmarshal([]byte(`[{"type":"function","function":{"name":"read_file","parameters":{"type":6,"properties":{"Path":{"type":1},"ByteOffset":{"type":3}},"required":["Path"]}}}]`), &tools); err != nil {
		t.Fatalf("decode tools: %v", err)
	}
	out := normalizeChatTools(tools, nil)
	if len(out) != 1 {
		t.Fatalf("tools = %d, want 1", len(out))
	}
	params := out[0].(map[string]any)["function"].(map[string]any)["parameters"].(map[string]any)
	assertSchemaTypes(t, params)
}

func TestLegacyFunctionsForwardNormalizedSchema(t *testing.T) {
	var legacy []json.RawMessage
	if err := json.Unmarshal([]byte(`[{"name":"read_file","parameters":{"type":6,"properties":{"ByteOffset":{"type":3}}}}]`), &legacy); err != nil {
		t.Fatalf("decode functions: %v", err)
	}
	out := normalizeChatTools(nil, legacy)
	if len(out) != 1 {
		t.Fatalf("tools = %d, want 1", len(out))
	}
	params := out[0].(map[string]any)["function"].(map[string]any)["parameters"].(map[string]any)
	if params["type"] != "object" {
		t.Fatalf("parameters.type = %#v, want object", params["type"])
	}
	props := params["properties"].(map[string]any)
	if obj, ok := props["ByteOffset"].(map[string]any); !ok || obj["type"] != "integer" {
		t.Fatalf("ByteOffset = %#v, want type integer", props["ByteOffset"])
	}
}

// TestResponsesPlanForwardsNormalizedSchema covers the /v1/responses path: a flat
// function and a namespace member both reach the upstream with named types.
func TestResponsesPlanForwardsNormalizedSchema(t *testing.T) {
	raw := `[
	  {"type":"function","name":"read_file","parameters":{"type":6,"properties":{"Path":{"type":1},"ByteOffset":{"type":3}}}},
	  {"type":"namespace","name":"files","tools":[{"type":"function","name":"stat","parameters":{"type":6,"properties":{"Size":{"type":2},"Flags":{"type":5,"items":{"type":4}}}}}]}
	]`
	var tools []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &tools); err != nil {
		t.Fatalf("decode tools: %v", err)
	}
	plan := newResponsesToolPlan(tools)
	chat := plan.chatTools()
	if len(chat) != 2 {
		t.Fatalf("forwarded tools = %d, want 2", len(chat))
	}
	first := chat[0].(map[string]any)["function"].(map[string]any)["parameters"].(map[string]any)
	assertSchemaTypes(t, first)
	second := chat[1].(map[string]any)["function"].(map[string]any)["parameters"].(map[string]any)
	if second["type"] != "object" {
		t.Fatalf("namespace member parameters.type = %#v, want object", second["type"])
	}
	props := second["properties"].(map[string]any)
	if props["Size"].(map[string]any)["type"] != "number" {
		t.Fatalf("Size.type = %#v, want number", props["Size"])
	}
	flags := props["Flags"].(map[string]any)
	if flags["type"] != "array" || flags["items"].(map[string]any)["type"] != "boolean" {
		t.Fatalf("Flags = %#v, want an array of boolean", flags)
	}
}

func assertSchemaTypes(t *testing.T, params map[string]any) {
	t.Helper()
	if params["type"] != "object" {
		t.Fatalf("parameters.type = %#v, want object", params["type"])
	}
	props, _ := params["properties"].(map[string]any)
	for field, want := range map[string]string{"Path": "string", "ByteOffset": "integer"} {
		obj, ok := props[field].(map[string]any)
		if !ok || obj["type"] != want {
			t.Fatalf("%s = %#v, want type %q", field, props[field], want)
		}
	}
}
