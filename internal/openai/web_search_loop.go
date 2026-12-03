package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"

	"bohrium-club-auto/internal/bohrium"
)

const (
	// maxInternalToolRounds bounds how many upstream model calls one turn may spend
	// answering calls the gateway executes itself. The last call is made without the
	// internal tool on offer, so the turn always ends with an answer.
	maxInternalToolRounds = 3
	// internalToolResultCount is how many web results one internal search returns.
	internalToolResultCount = 8
	// internalToolSearchTimeout bounds one internal search so a slow provider cannot
	// hold the caller's turn open.
	internalToolSearchTimeout = 90 * time.Second
	// internalToolMaxArguments bounds the arguments a projected call may carry before
	// the gateway stops trusting them.
	internalToolMaxArguments = 64 * 1024
)

// internalToolCall is one call the model issued for a tool the gateway executes
// instead of the caller.
type internalToolCall struct {
	index     int
	callID    string
	name      string
	arguments string
}

// internalToolLoop turns one upstream stream into the stream the caller reads,
// splicing further upstream calls into it: a call to a gateway-executed tool is
// answered internally, its result is appended to the conversation, and the turn
// continues until the model answers. Everything the caller is entitled to see —
// text, reasoning, and the caller's own tool calls — passes through as it
// arrives, so a turn that never searches streams exactly as before.
type internalToolLoop struct {
	decision  *RouteDecision
	plan      *responsesToolPlan
	payload   map[string]any
	subPath   string
	trace     string
	execution bohrium.SciXExecOptions
	// onSend records each follow-up upstream request for error capture.
	onSend func(payload []byte, execution string)
	// search answers one internal call; it is a field so tests can script results.
	search func(ctx context.Context, call internalToolCall) string
}

// start wraps the upstream body so the finish path reads one well-formed stream
// that already contains every spliced round.
func (l *internalToolLoop) start(ctx context.Context, body io.ReadCloser, isSSE bool) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		if err := l.run(ctx, pw, body, isSSE); err != nil {
			_ = pw.CloseWithError(err)
		}
	}()
	return pr
}

// run drives the loop: read one round, answer its internal calls, ask again.
func (l *internalToolLoop) run(ctx context.Context, w io.Writer, body io.ReadCloser, isSSE bool) error {
	cur, curIsSSE := body, isSSE
	for round := 0; ; round++ {
		filter := &chatRoundFilter{plan: l.plan, internal: make(map[int]*internalToolCall), external: make(map[int]bool)}
		reader, err := chatRoundReader(cur, curIsSSE)
		if err != nil {
			_ = cur.Close()
			return err
		}
		if err := filter.pump(w, reader); err != nil {
			_ = cur.Close()
			return err
		}
		_ = cur.Close()

		calls := filter.answerable()
		if len(calls) == 0 {
			return filter.finish(w)
		}
		results := make([]string, len(calls))
		for i, call := range calls {
			results[i] = l.answer(ctx, call)
		}
		if round+1 >= maxInternalToolRounds {
			// Out of rounds: stop offering the tool so this call answers the turn.
			l.dropInternalTools()
		}
		l.appendResults(calls, results, filter.text.String())
		next, nextIsSSE, err := l.send(ctx)
		if err != nil {
			return err
		}
		cur, curIsSSE = next, nextIsSSE
	}
}

// answer executes one internal call.
func (l *internalToolLoop) answer(ctx context.Context, call internalToolCall) string {
	if l.search != nil {
		return l.search(ctx, call)
	}
	return l.runInternalWebSearch(ctx, call)
}

// send issues one follow-up upstream call inside the same admitted round.
func (l *internalToolLoop) send(ctx context.Context) (io.ReadCloser, bool, error) {
	payloadBytes, err := json.Marshal(l.payload)
	if err != nil {
		return nil, false, fmt.Errorf("marshal follow-up payload: %w", err)
	}
	// Each round is a fresh call inside the same admitted run.
	opts := l.execution
	opts.ToolCallID = bohrium.NewCanonicalUUID()
	execution := l.decision.Client.BuildSciXExecutionHeader(opts)
	if l.onSend != nil {
		l.onSend(payloadBytes, execution)
	}
	resp, err := l.decision.Client.DoSciXLLM(ctx, l.subPath, payloadBytes, true, execution, l.trace)
	if err != nil {
		return nil, false, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
		_ = resp.Body.Close()
		return nil, false, fmt.Errorf("follow-up upstream call was rejected: %s", classifyUpstreamError(resp.StatusCode, detail).DetailText())
	}
	return resp.Body, isSSEContentType(resp), nil
}

// appendResults adds the assistant call and its results to the upstream
// conversation.
func (l *internalToolLoop) appendResults(calls []internalToolCall, results []string, text string) {
	messages := chatMessagesOf(l.payload)
	toolCalls := make([]map[string]any, 0, len(calls))
	for _, call := range calls {
		toolCalls = append(toolCalls, map[string]any{
			"id":   call.callID,
			"type": "function",
			"function": map[string]any{
				"name":      call.name,
				"arguments": call.arguments,
			},
		})
	}
	assistant := map[string]any{"role": "assistant", "tool_calls": toolCalls}
	if trimmed := strings.TrimSpace(text); trimmed != "" {
		assistant["content"] = trimmed
	} else {
		assistant["content"] = nil
	}
	messages = append(messages, assistant)
	for i, call := range calls {
		messages = append(messages, map[string]any{
			"role":         "tool",
			"tool_call_id": call.callID,
			"content":      results[i],
		})
	}
	l.payload["messages"] = messages
}

// dropInternalTools removes the gateway-executed tools from the forwarded set so
// the model cannot ask for one more search, and stops a forced choice from naming
// a tool the upstream no longer knows.
func (l *internalToolLoop) dropInternalTools() {
	tools, _ := l.payload["tools"].([]any)
	kept := make([]any, 0, len(tools))
	for _, raw := range tools {
		item, ok := raw.(map[string]any)
		if !ok {
			kept = append(kept, raw)
			continue
		}
		fn, _ := item["function"].(map[string]any)
		name, _ := fn["name"].(string)
		if l.plan.isInternalToolName(name) {
			continue
		}
		kept = append(kept, raw)
	}
	if choice, ok := l.payload["tool_choice"].(map[string]any); ok {
		fn, _ := choice["function"].(map[string]any)
		if name, _ := fn["name"].(string); name != "" && l.plan.isInternalToolName(name) {
			l.payload["tool_choice"] = "auto"
		}
	}
	if len(kept) == 0 {
		delete(l.payload, "tools")
		delete(l.payload, "tool_choice")
		delete(l.payload, "parallel_tool_calls")
		return
	}
	l.payload["tools"] = kept
}

// chatMessagesOf returns the payload's message list, tolerating either slice
// shape so a follow-up never replaces the conversation by accident.
func chatMessagesOf(payload map[string]any) []map[string]any {
	switch messages := payload["messages"].(type) {
	case []map[string]any:
		return messages
	case []any:
		out := make([]map[string]any, 0, len(messages))
		for _, raw := range messages {
			if message, ok := raw.(map[string]any); ok {
				out = append(out, message)
			}
		}
		return out
	}
	return nil
}

// chatRoundFilter forwards one upstream round while withholding the frames of the
// calls the gateway answers itself.
type chatRoundFilter struct {
	plan     *responsesToolPlan
	internal map[int]*internalToolCall
	external map[int]bool
	text     strings.Builder
	// terminal frames of this round, held until the loop knows whether the turn
	// continues
	terminal []string
	usage    []string
}

// pump reads one upstream stream and writes everything the caller may see.
func (f *chatRoundFilter) pump(w io.Writer, body io.Reader) error {
	sc := newSSEScanner(body)
	var dataLines []string
	flush := func() error {
		if len(dataLines) == 0 {
			return nil
		}
		payload := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]
		if payload == "[DONE]" {
			return nil
		}
		out, keep, err := f.filterFrame(payload)
		if err != nil {
			return err
		}
		if !keep {
			return nil
		}
		_, werr := io.WriteString(w, "data: "+out+"\n\n")
		return werr
	}
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			if err := flush(); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := flush(); err != nil {
		return err
	}
	return sc.Err()
}

// filterFrame decides what one upstream chunk contributes to the caller's stream.
func (f *chatRoundFilter) filterFrame(payload string) (string, bool, error) {
	var chunk ChatCompletionChunk
	if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
		// Not a chat chunk: forward it untouched rather than guess.
		return payload, true, nil
	}
	if chunk.Usage != nil && len(chunk.Choices) == 0 {
		f.usage = append(f.usage, payload)
		return "", false, nil
	}
	if len(chunk.Choices) == 0 {
		return payload, true, nil
	}
	choice := &chunk.Choices[0]
	if content := choice.Delta.Content; content != nil {
		f.text.WriteString(*content)
	}
	rewritten := false
	if len(choice.Delta.ToolCalls) > 0 {
		kept := make([]ChatToolCall, 0, len(choice.Delta.ToolCalls))
		for _, call := range choice.Delta.ToolCalls {
			index := 0
			if call.Index != nil {
				index = *call.Index
			}
			if f.collect(index, call) {
				rewritten = true
				continue
			}
			kept = append(kept, call)
		}
		choice.Delta.ToolCalls = kept
	}
	if choice.FinishReason != nil && *choice.FinishReason != "" {
		raw := payload
		if rewritten {
			if b, err := json.Marshal(chunk); err == nil {
				raw = string(b)
			}
		}
		f.terminal = append(f.terminal, raw)
		return "", false, nil
	}
	if rewritten {
		if len(choice.Delta.ToolCalls) == 0 && choice.Delta.Content == nil && choice.Delta.ReasoningContent == nil {
			return "", false, nil
		}
		if b, err := json.Marshal(chunk); err == nil {
			return string(b), true, nil
		}
	}
	return payload, true, nil
}

// collect records one tool-call delta and reports whether the caller must not see
// it because the gateway answers that tool itself.
func (f *chatRoundFilter) collect(index int, call ChatToolCall) bool {
	if state, seen := f.internal[index]; seen {
		if state == nil {
			return false
		}
		if call.ID != "" && state.callID == "" {
			state.callID = call.ID
		}
		if len(state.arguments) < internalToolMaxArguments {
			state.arguments += call.Function.Arguments
		}
		return true
	}
	if f.external[index] {
		return false
	}
	if call.Function.Name != "" && f.plan.isInternalToolName(call.Function.Name) {
		state := &internalToolCall{index: index, callID: call.ID, name: call.Function.Name}
		if len(call.Function.Arguments) <= internalToolMaxArguments {
			state.arguments = call.Function.Arguments
		}
		f.internal[index] = state
		return true
	}
	f.external[index] = true
	return false
}

// answerable lists the internal calls of this round in the order the model made
// them, with a call id the upstream will accept back.
func (f *chatRoundFilter) answerable() []internalToolCall {
	if len(f.internal) == 0 {
		return nil
	}
	calls := make([]internalToolCall, 0, len(f.internal))
	for _, state := range f.internal {
		if state == nil {
			continue
		}
		if strings.TrimSpace(state.callID) == "" {
			state.callID = RandomID("call_")
		}
		if strings.TrimSpace(state.arguments) == "" {
			state.arguments = "{}"
		}
		calls = append(calls, *state)
	}
	sort.Slice(calls, func(i, j int) bool { return calls[i].index < calls[j].index })
	return calls
}

// finish closes the caller's stream with this round's terminal frames.
func (f *chatRoundFilter) finish(w io.Writer) error {
	for _, frame := range f.terminal {
		if _, err := io.WriteString(w, "data: "+frame+"\n\n"); err != nil {
			return err
		}
	}
	for _, frame := range f.usage {
		if _, err := io.WriteString(w, "data: "+frame+"\n\n"); err != nil {
			return err
		}
	}
	_, err := io.WriteString(w, "data: [DONE]\n\n")
	return err
}

// chatRoundReader accepts both upstream framings: an event stream is read as it
// arrives, while a single JSON completion is rendered as the equivalent stream so
// the loop has one shape to handle.
func chatRoundReader(body io.ReadCloser, isSSE bool) (io.Reader, error) {
	if body == nil {
		return strings.NewReader("data: [DONE]\n\n"), nil
	}
	if isSSE {
		return body, nil
	}
	return renderChatJSONAsSSE(body)
}

// renderChatJSONAsSSE rewrites one non-streaming chat completion into the chunks
// an equivalent stream would have carried.
func renderChatJSONAsSSE(body io.ReadCloser) (io.Reader, error) {
	raw, err := io.ReadAll(io.LimitReader(body, 32*1024*1024))
	if err != nil {
		return nil, err
	}
	var resp ChatCompletionResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("unexpected upstream body: %w", err)
	}
	var frames []string
	emit := func(delta ChatCompletionDelta, finish *string, usage *ChatUsage) {
		chunk := ChatCompletionChunk{
			ID: resp.ID, Object: "chat.completion.chunk", Created: resp.Created, Model: resp.Model,
			Choices: []ChatCompletionChunkChoice{{Index: 0, Delta: delta, FinishReason: finish}},
			Usage:   usage,
		}
		if b, err := json.Marshal(chunk); err == nil {
			frames = append(frames, "data: "+string(b)+"\n\n")
		}
	}
	if len(resp.Choices) == 0 {
		finish := "stop"
		emit(ChatCompletionDelta{}, &finish, resp.Usage)
	} else {
		choice := resp.Choices[0]
		delta := ChatCompletionDelta{Role: "assistant"}
		if text, ok := choice.Message.Content.(string); ok && text != "" {
			delta.Content = &text
		}
		if choice.Message.ReasoningContent != nil && *choice.Message.ReasoningContent != "" {
			delta.ReasoningContent = choice.Message.ReasoningContent
		}
		if len(choice.Message.ToolCalls) > 0 {
			calls := make([]ChatToolCall, 0, len(choice.Message.ToolCalls))
			for i, call := range choice.Message.ToolCalls {
				pos := i
				calls = append(calls, ChatToolCall{
					Index:    &pos,
					ID:       call.ID,
					Type:     "function",
					Function: ChatToolCallFunction{Name: call.Function.Name, Arguments: call.Function.Arguments},
				})
			}
			emit(ChatCompletionDelta{Role: "assistant", Content: delta.Content, ToolCalls: calls}, nil, nil)
		} else {
			emit(delta, nil, nil)
		}
		finish := choice.FinishReason
		if finish == "" {
			if len(choice.Message.ToolCalls) > 0 {
				finish = "tool_calls"
			} else {
				finish = "stop"
			}
		}
		emit(ChatCompletionDelta{}, &finish, resp.Usage)
	}
	frames = append(frames, "data: [DONE]\n\n")
	return strings.NewReader(strings.Join(frames, "")), nil
}

// searchQuery extracts the query a projected web search call carries.
func searchQuery(arguments string) string {
	trimmed := strings.TrimSpace(arguments)
	if trimmed == "" {
		return ""
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(trimmed), &args); err != nil {
		return ""
	}
	for _, key := range []string{"query", "q", "search_query"} {
		if value, ok := args[key].(string); ok {
			if query := strings.TrimSpace(value); query != "" {
				return query
			}
		}
	}
	return ""
}

// webSearchResult is the compact, model-readable shape an internal search returns.
type webSearchResult struct {
	Title   string `json:"title,omitempty"`
	URL     string `json:"url"`
	Snippet string `json:"snippet,omitempty"`
	Summary string `json:"summary,omitempty"`
	Date    string `json:"date,omitempty"`
}

// runInternalWebSearch answers one web search call through the same desktop
// search transport the public tool endpoints use.
func (l *internalToolLoop) runInternalWebSearch(ctx context.Context, call internalToolCall) string {
	query := searchQuery(call.arguments)
	if query == "" {
		return internalToolError("invalid_tool_arguments", `the call needs a non-empty "query" string`)
	}
	request, err := bohrium.AdaptSciXSearchCount(bohrium.SciXSearchRequest{
		Query: query, Type: "web", Location: "cn",
	}, internalToolResultCount)
	if err != nil {
		return internalToolError("invalid_tool_arguments", "the search query was rejected; shorten it and retry")
	}
	execution := l.decision.Client.BuildSciXExecutionHeader(bohrium.SciXExecOptions{
		IncomingHeader:   l.execution.IncomingHeader,
		SessionID:        l.execution.SessionID,
		RootSessionID:    l.execution.RootSessionID,
		RunID:            l.execution.RunID,
		RootRunID:        l.execution.RootRunID,
		SessionCreatedAt: l.execution.SessionCreatedAt,
		Purpose:          "web_search",
		Question:         query,
		ModelID:          "web-search",
		ToolCallID:       call.callID,
	})
	searchCtx, cancel := context.WithTimeout(ctx, internalToolSearchTimeout)
	defer cancel()
	result, err := l.decision.Client.DoSciXSearch(searchCtx, request, execution, l.trace)
	if err != nil {
		if ctx.Err() != nil {
			return internalToolError("cancelled", "the search was cancelled")
		}
		log.Printf("[search] internal web search failed: %v", err)
		return internalToolError("search_unavailable", "web search is temporarily unavailable; answer from your own knowledge and mention that the results may be incomplete")
	}
	if result == nil || len(result.Sources) == 0 {
		return `{"query":` + strconv.Quote(query) + `,"results":[]}`
	}
	items := make([]webSearchResult, 0, len(result.Sources))
	for _, source := range result.Sources {
		items = append(items, webSearchResult{
			Title:   strings.TrimSpace(source.Title),
			URL:     strings.TrimSpace(source.URL),
			Snippet: truncateRunes(strings.TrimSpace(source.Excerpt), 200),
			Summary: truncateRunes(strings.TrimSpace(source.Abstract), 600),
			Date:    parseSearchDate(source.PublicationDate),
		})
	}
	body, err := json.Marshal(map[string]any{"query": query, "results": items})
	if err != nil {
		return internalToolError("search_unavailable", "the search result could not be read")
	}
	return string(body)
}

// internalToolError renders a tool failure the model can reason about without
// exposing upstream detail to the caller.
func internalToolError(code, message string) string {
	body, err := json.Marshal(map[string]any{"error": code, "message": message})
	if err != nil {
		return `{"error":"search_unavailable"}`
	}
	return string(body)
}
