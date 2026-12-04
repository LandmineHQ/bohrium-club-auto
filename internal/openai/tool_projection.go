package openai

import (
	"encoding/json"
	"strings"
)

// responsesNamespaceSep joins a Responses `namespace` container and one of its
// member tools into the single flat function name an OpenAI-compatible upstream
// can declare. Codex dispatches a returned call on the (namespace, name) pair, so
// the response path restores both halves.
const responsesNamespaceSep = "__"

// customToolInputParam is the single freeform argument a projected `custom` tool
// exposes to the upstream model.
const customToolInputParam = "input"

// toolOrigin is the identity a projected upstream function carries for the client.
type toolOrigin struct {
	// Namespace is the container the tool was declared in; empty for a top-level tool.
	Namespace string
	// Name is the tool name the client declared, without the container prefix.
	Name string
	// Custom marks a freeform tool: the client expects a custom_tool_call item
	// carrying freeform text, not JSON arguments.
	Custom bool
	// Internal marks a hosted tool the gateway executes itself: the model may call
	// it, but the call never reaches the client.
	Internal bool
}

// internalWebSearchTool is the flat function name the hosted web search
// declaration is projected onto. Calls to it are answered by the gateway.
const internalWebSearchTool = "web_search"

// internalWebSearchDescription stands in when the client's hosted declaration
// carries no description of its own.
const internalWebSearchDescription = "Search the public web and return ranked results with titles, URLs, and snippets. Use it for facts, news, or documentation that may have changed after your training data."

// internalWebFetchTool is the desktop client's page-reading tool. Its calls are
// executed by club-auto's public-URL fetcher instead of being handed back to a
// caller that has no local implementation of the desktop tool.
const internalWebFetchTool = "web_fetch"

// internalWebFetchDescription stands in when the client's desktop declaration
// carries no description of its own.
const internalWebFetchDescription = "Read specific public HTTP(S) URLs and return their titles and extracted text. Use it for pages or documents found with web_search or supplied by the user."

// projectedTool is one upstream function declaration together with the client
// identity it was projected from.
type projectedTool struct {
	flat        string
	description string
	parameters  any
	strict      bool
	origin      toolOrigin
}

// responsesToolPlan projects the client's Responses `tools` declarations onto the
// flat function tools the SciX upstream accepts and reverses that projection for
// the calls the model returns.
//
// The upstream accepts only `{"type":"function","function":{...}}`. Codex sends
// three other shapes on top of that: `namespace` containers grouping related
// tools (the multi-agent group and MCP servers), freeform `custom` tools, and
// server-hosted tools such as `web_search`. A container forwarded verbatim makes
// the upstream reject the whole request with
// `tools[N].type: unknown variant`, so every declaration either projects onto a
// function tool or is left out of the upstream request.
type responsesToolPlan struct {
	tools  []projectedTool
	byFlat map[string]toolOrigin
}

// newResponsesToolPlan projects one request's tool declarations. A declaration
// that cannot be expressed as a function tool is skipped, and a projected name
// that a top-level tool already claimed keeps the top-level tool, so the plan is
// deterministic for a given request body.
func newResponsesToolPlan(tools []json.RawMessage) *responsesToolPlan {
	plan := &responsesToolPlan{byFlat: make(map[string]toolOrigin, len(tools))}
	claimed := make(map[string]bool, len(tools))
	add := func(flat, description string, parameters any, strict bool, origin toolOrigin) {
		if flat == "" || claimed[flat] {
			return
		}
		claimed[flat] = true
		plan.byFlat[flat] = origin
		plan.tools = append(plan.tools, projectedTool{
			flat:        flat,
			description: description,
			parameters:  parameters,
			strict:      strict,
			origin:      origin,
		})
	}

	// A top-level tool always outranks a name invented while flattening a container
	// or projecting a hosted declaration, whatever order the caller declared them
	// in; the second pass then adds the derived names that are still unclaimed.
	for pass := 0; pass < 2; pass++ {
		for _, raw := range tools {
			decl := decodeResponsesTool(raw)
			if decl == nil {
				continue
			}
			kind, _ := decl["type"].(string)
			topLevel := kind == "function" || kind == "custom"
			if (pass == 0) != topLevel {
				continue
			}
			switch kind {
			case "function":
				fn := decl
				if nested, ok := decl["function"].(map[string]any); ok {
					fn = nested
				}
				name := strings.TrimSpace(toolName(fn))
				if name == internalWebFetchTool && isInternalWebFetchDeclaration(fn) {
					desc := strings.TrimSpace(toolDescription(fn))
					if desc == "" {
						desc = internalWebFetchDescription
					}
					add(internalWebFetchTool, desc, internalWebFetchParameters(), false, toolOrigin{Name: internalWebFetchTool, Internal: true})
					continue
				}
				add(name, strings.TrimSpace(toolDescription(fn)), toolParameters(fn), toolStrict(fn), toolOrigin{Name: name})
			case "custom":
				name := strings.TrimSpace(toolName(decl))
				if name == "" {
					continue
				}
				desc, params := customToolShape(decl)
				add(name, desc, params, false, toolOrigin{Name: name, Custom: true})
			case "namespace":
				container := strings.TrimSpace(toolName(decl))
				if container == "" {
					continue
				}
				containerDesc := strings.TrimSpace(toolDescription(decl))
				members, _ := decl["tools"].([]any)
				for _, rawMember := range members {
					member, ok := rawMember.(map[string]any)
					if !ok {
						continue
					}
					memberKind, _ := member["type"].(string)
					memberName := strings.TrimSpace(toolName(member))
					if memberName == "" {
						continue
					}
					flat := container + responsesNamespaceSep + memberName
					origin := toolOrigin{Namespace: container, Name: memberName}
					switch memberKind {
					case "function":
						add(flat, joinToolDescriptions(containerDesc, toolDescription(member)), toolParameters(member), toolStrict(member), origin)
					case "custom":
						ordr := origin
						ordr.Custom = true
						desc, params := customToolShape(member)
						add(flat, joinToolDescriptions(containerDesc, desc), params, false, ordr)
					}
					// A member that is neither a function nor a freeform tool (a nested
					// container or a hosted tool) cannot be executed by the caller once
					// flattened, so it is left out.
				}
			case "web_search", "web_search_preview":
				// A hosted declaration the gateway answers itself: the model calls it as
				// a function, the loop that runs the turn executes the search, and the
				// call never reaches a client that cannot execute it.
				desc := strings.TrimSpace(toolDescription(decl))
				if desc == "" {
					desc = internalWebSearchDescription
				}
				add(internalWebSearchTool, desc, internalWebSearchParameters(), false, toolOrigin{Name: internalWebSearchTool, Internal: true})
			}
		}
	}
	return plan
}

// internalWebSearchParameters is the argument schema the model sees for the
// gateway-executed web search.
func internalWebSearchParameters() any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"query": map[string]any{
				"type":        "string",
				"description": "The search query. Operators site:, -site:, \"phrase\", lang:, after: and before: are supported.",
			},
		},
		"required":             []any{"query"},
		"additionalProperties": false,
	}
}

// internalWebFetchParameters is the desktop tool's batch-URL contract. The
// standalone DeepSeek-compatible endpoint keeps its singular `url` parameter;
// that is a different interface and is deliberately unchanged.
func internalWebFetchParameters() any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"urls": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "1–100 absolute HTTP(S) URLs without embedded credentials. Batch useful URLs together; duplicates are read once.",
			},
		},
		"required":             []any{"urls"},
		"additionalProperties": false,
	}
}

// isInternalWebFetchDeclaration requires the complete batch-URL schema the
// desktop tool ships (see internal/prompts/data/desktop_tools.json): an object
// whose only property is a non-empty array of strings named `urls`, required and
// closed to extra properties. A caller's own function that happens to be named
// web_fetch, or that carries additional arguments, stays caller-owned.
func isInternalWebFetchDeclaration(fn map[string]any) bool {
	params, ok := toolParameters(fn).(map[string]any)
	if !ok {
		return false
	}
	if kind, _ := params["type"].(string); kind != "object" {
		return false
	}
	if extra, ok := params["additionalProperties"].(bool); !ok || extra {
		return false
	}
	properties, ok := params["properties"].(map[string]any)
	if !ok || len(properties) != 1 {
		return false
	}
	urls, ok := properties["urls"].(map[string]any)
	if !ok {
		return false
	}
	if kind, _ := urls["type"].(string); kind != "array" {
		return false
	}
	items, ok := urls["items"].(map[string]any)
	if !ok {
		return false
	}
	if kind, _ := items["type"].(string); kind != "string" {
		return false
	}
	required, ok := params["required"].([]any)
	if !ok || len(required) != 1 {
		return false
	}
	name, _ := required[0].(string)
	return name == "urls"
}

// hasInternalTools reports whether the request declared a tool the gateway
// executes itself, which is what starts the server-side tool loop.
func (p *responsesToolPlan) hasInternalTools() bool {
	if p == nil {
		return false
	}
	for _, tool := range p.tools {
		if tool.origin.Internal {
			return true
		}
	}
	return false
}

// isInternalToolName reports whether a flat function name belongs to a tool the
// gateway executes itself.
func (p *responsesToolPlan) isInternalToolName(name string) bool {
	origin, ok := p.origin(name)
	return ok && origin.Internal
}

// toolsFromResponsesRequest returns a request's tool declarations; a nil request
// declares none.
func toolsFromResponsesRequest(req *ResponsesRequest) []json.RawMessage {
	if req == nil {
		return nil
	}
	return req.Tools
}

// chatTools renders the plan as OpenAI Chat Completions function tools.
func (p *responsesToolPlan) chatTools() []any {
	if p == nil || len(p.tools) == 0 {
		return nil
	}
	out := make([]any, 0, len(p.tools))
	for _, tool := range p.tools {
		fn := map[string]any{
			"name":       tool.flat,
			"parameters": tool.parameters,
			"strict":     tool.strict,
		}
		if tool.description != "" {
			fn["description"] = tool.description
		}
		out = append(out, map[string]any{"type": "function", "function": fn})
	}
	return out
}

// responsesTools renders the plan as native Responses function tools. A
// gateway-executed tool is left out because this path has no loop to answer it,
// and the caller that declared it cannot execute it either.
func (p *responsesToolPlan) responsesTools() []any {
	if p == nil || len(p.tools) == 0 {
		return nil
	}
	out := make([]any, 0, len(p.tools))
	for _, tool := range p.tools {
		if tool.origin.Internal {
			continue
		}
		item := map[string]any{
			"type":       "function",
			"name":       tool.flat,
			"parameters": tool.parameters,
			"strict":     tool.strict,
		}
		if tool.description != "" {
			item["description"] = tool.description
		}
		out = append(out, item)
	}
	return out
}

// origin resolves the client identity behind a flat upstream function name.
func (p *responsesToolPlan) origin(flat string) (toolOrigin, bool) {
	if p == nil {
		return toolOrigin{}, false
	}
	origin, ok := p.byFlat[strings.TrimSpace(flat)]
	return origin, ok
}

// restoreCallItem rewrites one function_call item the model produced into the
// shape the client declared: a namespaced call keeps its bare name plus the
// `namespace` container, and a projected freeform tool becomes a custom_tool_call
// carrying the freeform text instead of JSON arguments.
func (p *responsesToolPlan) restoreCallItem(item map[string]any) {
	if p == nil || item == nil {
		return
	}
	name, _ := item["name"].(string)
	origin, ok := p.origin(name)
	if !ok || (origin.Namespace == "" && !origin.Custom) {
		return
	}
	if origin.Custom {
		item["type"] = "custom_tool_call"
		item["name"] = origin.Name
		item["input"] = customInputFromArguments(item["arguments"])
		delete(item, "arguments")
		if origin.Namespace != "" {
			item["namespace"] = origin.Namespace
		}
		return
	}
	item["name"] = origin.Name
	item["namespace"] = origin.Namespace
}

// restoreCallName rewrites a name that appears outside the item body, such as the
// `name` field of a response.function_call_arguments.done event.
func (p *responsesToolPlan) restoreCallName(name string) (restored string, origin toolOrigin, ok bool) {
	origin, ok = p.origin(name)
	if !ok || origin.Namespace == "" {
		return name, origin, false
	}
	return origin.Name, origin, true
}

// projectToolChoice normalizes the caller's tool_choice onto the flattened names.
// A choice that names a tool the plan dropped (a hosted tool, for instance) falls
// back to "auto" instead of leaving the upstream with an undeclared name.
func (p *responsesToolPlan) projectToolChoice(raw json.RawMessage, chat bool) any {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var choice string
	if json.Unmarshal(raw, &choice) == nil {
		return choice
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return nil
	}
	kind, _ := obj["type"].(string)
	name := strings.TrimSpace(toolName(obj))
	namespace, _ := obj["namespace"].(string)
	flat := name
	if ns := strings.TrimSpace(namespace); ns != "" && name != "" {
		flat = ns + responsesNamespaceSep + name
	}
	switch kind {
	case "function", "custom":
		origin, ok := p.origin(flat)
		if !ok {
			return "auto"
		}
		// A gateway-executed tool only exists on the path that runs the loop.
		if !chat && origin.Internal {
			return "auto"
		}
	case "web_search", "web_search_preview":
		// A caller that forces the hosted search keeps it: the name it resolves to
		// is the gateway-executed function, not the hosted declaration.
		if !chat || !p.isInternalToolName(internalWebSearchTool) {
			return "auto"
		}
		flat = internalWebSearchTool
	default:
		return "auto"
	}
	if chat {
		return map[string]any{"type": "function", "function": map[string]any{"name": flat}}
	}
	return map[string]any{"type": "function", "name": flat}
}

// projectFunctionCallItem rewrites a replayed history item onto the flat upstream
// names. The client replays what it received, so a namespaced call arrives with
// `namespace` plus a bare name, and a freeform call arrives as a custom_tool_call
// whose `input` is freeform text rather than JSON arguments.
func projectFunctionCallItem(item map[string]any) map[string]any {
	if item == nil {
		return nil
	}
	kind, _ := item["type"].(string)
	if kind == "custom_tool_call_output" {
		// The upstream only knows the projected function call, so its result must
		// travel as the matching function result.
		out := cloneMap(item)
		out["type"] = "function_call_output"
		return out
	}
	if kind != "function_call" && kind != "custom_tool_call" {
		return item
	}
	out := cloneMap(item)
	name := strings.TrimSpace(toolName(out))
	namespace, _ := out["namespace"].(string)
	delete(out, "namespace")
	if ns := strings.TrimSpace(namespace); ns != "" && name != "" {
		name = ns + responsesNamespaceSep + name
	}
	out["name"] = name
	if kind == "custom_tool_call" {
		out["type"] = "function_call"
		out["arguments"] = customArgumentsFromInput(out["input"])
		delete(out, "input")
	}
	return out
}

// restoreResponseObject rewrites every projected call inside one Responses
// payload so the caller reads back the names and item shapes it declared.
func (p *responsesToolPlan) restoreResponseObject(respObj map[string]any) {
	if p == nil || respObj == nil {
		return
	}
	output, _ := respObj["output"].([]any)
	for _, raw := range output {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		p.restoreCallItem(item)
	}
}

// restoreEvent rewrites one upstream Responses SSE frame: the item of an
// output_item event, the snapshot of a lifecycle event, and the name carried by
// a function_call_arguments.done event.
func (p *responsesToolPlan) restoreEvent(ev map[string]any) {
	if p == nil || ev == nil {
		return
	}
	if item, ok := ev["item"].(map[string]any); ok {
		p.restoreCallItem(item)
	}
	if respObj, ok := ev["response"].(map[string]any); ok {
		p.restoreResponseObject(respObj)
	}
	if name, ok := ev["name"].(string); ok && name != "" {
		if restored, origin, found := p.restoreCallName(name); found {
			ev["name"] = restored
			ev["namespace"] = origin.Namespace
		}
	}
}

// decodeResponsesTool decodes one declaration; nil means "not an object".
func decodeResponsesTool(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var decl map[string]any
	if json.Unmarshal(raw, &decl) != nil || decl == nil {
		return nil
	}
	return decl
}

func toolName(obj map[string]any) string {
	name, _ := obj["name"].(string)
	return name
}

func toolDescription(obj map[string]any) string {
	desc, _ := obj["description"].(string)
	return desc
}

func toolParameters(obj map[string]any) any {
	if params, ok := obj["parameters"]; ok && params != nil {
		return normalizeToolSchema(params)
	}
	return map[string]any{"type": "object", "properties": map[string]any{}}
}

func toolStrict(obj map[string]any) bool {
	strict, _ := obj["strict"].(bool)
	return strict
}

func joinToolDescriptions(container, member string) string {
	container = strings.TrimSpace(container)
	member = strings.TrimSpace(member)
	switch {
	case container == "":
		return member
	case member == "":
		return container
	default:
		return container + "\n\n" + member
	}
}

// customToolShape renders a freeform tool as a function with one string argument.
// The grammar a freeform tool may carry cannot cross a Chat Completions boundary,
// so its definition is folded into the argument description where the model can
// still read it.
func customToolShape(decl map[string]any) (description string, parameters any) {
	description = strings.TrimSpace(toolDescription(decl))
	paramDesc := "Freeform text input for this tool."
	if grammar := grammarDefinition(decl["format"]); grammar != "" {
		paramDesc += " The input must follow this grammar:\n" + grammar
	}
	return description, map[string]any{
		"type": "object",
		"properties": map[string]any{
			customToolInputParam: map[string]any{
				"type":        "string",
				"description": paramDesc,
			},
		},
		"required":             []any{customToolInputParam},
		"additionalProperties": false,
	}
}

// grammarDefinition returns the raw grammar body a freeform tool declares.
func grammarDefinition(format any) string {
	obj, ok := format.(map[string]any)
	if !ok {
		return ""
	}
	if typ, _ := obj["type"].(string); typ != "grammar" {
		return ""
	}
	definition, _ := obj["definition"].(string)
	return strings.TrimSpace(definition)
}

// customInputFromArguments recovers the freeform text a projected call carried in
// its JSON arguments.
func customInputFromArguments(arguments any) string {
	switch v := arguments.(type) {
	case nil:
		return ""
	case string:
		var parsed map[string]any
		if json.Unmarshal([]byte(v), &parsed) == nil {
			if text, ok := parsed[customToolInputParam].(string); ok {
				return text
			}
		}
		return v
	default:
		if b, err := json.Marshal(v); err == nil {
			return customInputFromArguments(string(b))
		}
		return ""
	}
}

// customArgumentsFromInput renders freeform text as the JSON arguments the
// upstream function call would carry.
func customArgumentsFromInput(input any) string {
	text, _ := input.(string)
	b, err := json.Marshal(map[string]any{customToolInputParam: text})
	if err != nil {
		return `{"input":""}`
	}
	return string(b)
}
