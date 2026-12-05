package openai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// StreamChatToResponsesSSE translates Bohrium's /chat/completions SSE stream in real time into
// the full official OpenAI Responses API SSE event sequence (response.created, response.in_progress,
// reasoning/message/function_call output items + deltas + done, response.completed/incomplete).
func StreamChatToResponsesSSE(w http.ResponseWriter, body io.Reader, req *ResponsesRequest, modelID, respID string) (*ResponseObject, UsageMetrics, error) {
	return streamChatToResponsesSSE(context.Background(), w, body, req, modelID, respID, defaultKeepaliveInterval, false)
}

func streamChatToResponsesSSE(ctx context.Context, w http.ResponseWriter, body io.Reader, req *ResponsesRequest, modelID, respID string, keepaliveInterval time.Duration, headersCommitted bool) (*ResponseObject, UsageMetrics, error) {
	if !headersCommitted {
		setSSEHeaders(w)
		flushWriter(w)
		markCallerByteFromCtx(ctx)
	}
	sw := newSyncKeepaliveWriter(w)
	stopKA := startKeepalive(ctx, sw, keepaliveInterval, ": keepalive\n\n")
	defer stopKA()

	now := time.Now().UTC().Unix()
	seq := 0
	sendEv := func(evType string, body map[string]any) {
		body["type"] = evType
		body["sequence_number"] = seq
		seq++
		b, _ := json.Marshal(body)
		_ = sw.writeString(formatSSEEvent(evType, b))
		markPayloadFromCtx(ctx)
	}

	// Emit response.created & response.in_progress
	initialResp := buildResponseEnvelope(respID, modelID, now, nil, "in_progress", nil, []map[string]any{}, nil, req)
	sendEv("response.created", map[string]any{"response": initialResp})
	sendEv("response.in_progress", map[string]any{"response": initialResp})

	nextOutputIdx := 0
	var completedOutputs []map[string]any

	// Reasoning state
	reasoningOpen := false
	reasoningOutputIdx := -1
	reasoningItemID := ""
	var reasoningBuf strings.Builder

	// Message text state
	msgOpen := false
	msgOutputIdx := -1
	msgItemID := ""
	var msgBuf strings.Builder

	// Tool call state (indexed by chat delta tool_calls[i].index)
	type tcState struct {
		outputIdx int
		itemID    string
		callID    string
		name      string
		origin    toolOrigin
		custom    bool
		argsBuf   strings.Builder
		closed    bool
	}
	toolCalls := make(map[int]*tcState)
	var toolOrder []int
	// The upstream answers with the flat projected tool name; the client declared
	// namespace containers and freeform tools, so restore them on the way out.
	plan := newResponsesToolPlan(toolsFromResponsesRequest(req))
	openItemType := func(custom bool) string {
		if custom {
			return "custom_tool_call"
		}
		return "function_call"
	}

	closeReasoning := func(itemStatus string) {
		if !reasoningOpen {
			return
		}
		reasoningOpen = false
		fullText := reasoningBuf.String()
		sendEv("response.reasoning_text.done", map[string]any{
			"item_id":       reasoningItemID,
			"output_index":  reasoningOutputIdx,
			"content_index": 0,
			"text":          fullText,
		})
		part := map[string]any{"type": "reasoning_text", "text": fullText}
		sendEv("response.content_part.done", map[string]any{
			"item_id":       reasoningItemID,
			"output_index":  reasoningOutputIdx,
			"content_index": 0,
			"part":          part,
		})
		item := map[string]any{
			"id":      reasoningItemID,
			"type":    "reasoning",
			"status":  itemStatus,
			"content": []map[string]any{part},
			"summary": []any{},
		}
		sendEv("response.output_item.done", map[string]any{
			"output_index": reasoningOutputIdx,
			"item":         item,
		})
		completedOutputs = append(completedOutputs, item)
	}

	closeMessage := func(itemStatus string) {
		if !msgOpen {
			return
		}
		msgOpen = false
		fullText := msgBuf.String()
		sendEv("response.output_text.done", map[string]any{
			"item_id":       msgItemID,
			"output_index":  msgOutputIdx,
			"content_index": 0,
			"text":          fullText,
			"logprobs":      []any{},
		})
		part := map[string]any{
			"type":        "output_text",
			"text":        fullText,
			"annotations": []any{},
			"logprobs":    []any{},
		}
		sendEv("response.content_part.done", map[string]any{
			"item_id":       msgItemID,
			"output_index":  msgOutputIdx,
			"content_index": 0,
			"part":          part,
		})
		item := map[string]any{
			"id":      msgItemID,
			"type":    "message",
			"status":  itemStatus,
			"role":    "assistant",
			"content": []map[string]any{part},
		}
		sendEv("response.output_item.done", map[string]any{
			"output_index": msgOutputIdx,
			"item":         item,
		})
		completedOutputs = append(completedOutputs, item)
	}

	closeToolCalls := func(itemStatus string) {
		sort.Ints(toolOrder)
		for _, idx := range toolOrder {
			st := toolCalls[idx]
			if st == nil || st.closed {
				continue
			}
			st.closed = true
			args := st.argsBuf.String()
			if st.custom {
				// A freeform tool carries text, not a JSON argument object; the
				// projection wrapped it in {"input": "..."} for the upstream.
				input := customInputFromArguments(args)
				sendEv("response.custom_tool_call_input.done", map[string]any{
					"item_id":      st.itemID,
					"output_index": st.outputIdx,
					"input":        input,
				})
				item := map[string]any{
					"id":      st.itemID,
					"type":    "custom_tool_call",
					"status":  itemStatus,
					"call_id": st.callID,
					"name":    st.origin.Name,
					"input":   input,
				}
				if st.origin.Namespace != "" {
					item["namespace"] = st.origin.Namespace
				}
				sendEv("response.output_item.done", map[string]any{
					"output_index": st.outputIdx,
					"item":         item,
				})
				completedOutputs = append(completedOutputs, item)
				continue
			}
			name := st.name
			argsDone := map[string]any{
				"item_id":      st.itemID,
				"output_index": st.outputIdx,
				"name":         name,
				"arguments":    args,
			}
			item := map[string]any{
				"id":        st.itemID,
				"type":      "function_call",
				"status":    itemStatus,
				"call_id":   st.callID,
				"name":      name,
				"arguments": args,
			}
			if st.origin.Namespace != "" {
				argsDone["name"] = st.origin.Name
				argsDone["namespace"] = st.origin.Namespace
				item["name"] = st.origin.Name
				item["namespace"] = st.origin.Namespace
			}
			sendEv("response.function_call_arguments.done", argsDone)
			sendEv("response.output_item.done", map[string]any{
				"output_index": st.outputIdx,
				"item":         item,
			})
			completedOutputs = append(completedOutputs, item)
		}
	}

	var usage UsageMetrics
	var respUsage *ResponsesUsage
	finishReason := "stop"
	// inband records a failure the upstream reported inside its 200 stream. Such a
	// turn must fail; completing it would hand the caller an empty answer as if the
	// model had finished.
	var inband *GatewayError

	sc := newSSEScanner(body)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, ":") || !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		var chunk ChatCompletionChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue
		}
		if chunk.Usage != nil {
			usage = usageFromChat(chunk.Usage)
			respUsage = responsesUsageFromChat(chunk.Usage)
		}
		if len(chunk.Choices) == 0 {
			// A chunk without choices is either usage-only or an error object the
			// upstream could only report in band.
			if classified, isErr := parseInlineChatError(data); isErr {
				inband = classified
				break
			}
			continue
		}
		ch := chunk.Choices[0]
		if ch.FinishReason != nil && *ch.FinishReason != "" {
			finishReason = *ch.FinishReason
		}

		// 1. Reasoning delta
		if ch.Delta.ReasoningContent != nil && *ch.Delta.ReasoningContent != "" {
			if !reasoningOpen {
				reasoningOpen = true
				reasoningOutputIdx = nextOutputIdx
				nextOutputIdx++
				reasoningItemID = RandomID("rs_")
				sendEv("response.output_item.added", map[string]any{
					"output_index": reasoningOutputIdx,
					"item": map[string]any{
						"id":      reasoningItemID,
						"type":    "reasoning",
						"status":  "in_progress",
						"content": []any{},
						"summary": []any{},
					},
				})
				sendEv("response.content_part.added", map[string]any{
					"item_id":       reasoningItemID,
					"output_index":  reasoningOutputIdx,
					"content_index": 0,
					"part":          map[string]any{"type": "reasoning_text", "text": ""},
				})
			}
			delta := *ch.Delta.ReasoningContent
			reasoningBuf.WriteString(delta)
			sendEv("response.reasoning_text.delta", map[string]any{
				"item_id":       reasoningItemID,
				"output_index":  reasoningOutputIdx,
				"content_index": 0,
				"delta":         delta,
			})
		}

		// 2. Text content delta
		if ch.Delta.Content != nil && *ch.Delta.Content != "" {
			if reasoningOpen {
				closeReasoning("completed")
			}
			if !msgOpen {
				msgOpen = true
				msgOutputIdx = nextOutputIdx
				nextOutputIdx++
				msgItemID = RandomID("msg_")
				sendEv("response.output_item.added", map[string]any{
					"output_index": msgOutputIdx,
					"item": map[string]any{
						"id":      msgItemID,
						"type":    "message",
						"status":  "in_progress",
						"role":    "assistant",
						"content": []any{},
					},
				})
				sendEv("response.content_part.added", map[string]any{
					"item_id":       msgItemID,
					"output_index":  msgOutputIdx,
					"content_index": 0,
					"part": map[string]any{
						"type":        "output_text",
						"text":        "",
						"annotations": []any{},
						"logprobs":    []any{},
					},
				})
			}
			delta := *ch.Delta.Content
			msgBuf.WriteString(delta)
			sendEv("response.output_text.delta", map[string]any{
				"item_id":       msgItemID,
				"output_index":  msgOutputIdx,
				"content_index": 0,
				"delta":         delta,
				"logprobs":      []any{},
			})
		}

		// 3. Tool call deltas
		if len(ch.Delta.ToolCalls) > 0 {
			if reasoningOpen {
				closeReasoning("completed")
			}
			if msgOpen {
				closeMessage("completed")
			}
			for i, tc := range ch.Delta.ToolCalls {
				idx := i
				if tc.Index != nil {
					idx = *tc.Index
				}
				st, exists := toolCalls[idx]
				if !exists {
					callID := tc.ID
					if callID == "" {
						callID = RandomID("call_")
					}
					origin, _ := plan.origin(tc.Function.Name)
					st = &tcState{
						outputIdx: nextOutputIdx,
						itemID:    RandomID("fc_"),
						callID:    callID,
						name:      tc.Function.Name,
						origin:    origin,
						custom:    origin.Custom,
					}
					nextOutputIdx++
					toolCalls[idx] = st
					toolOrder = append(toolOrder, idx)
					added := map[string]any{
						"id":      st.itemID,
						"type":    openItemType(st.custom),
						"status":  "in_progress",
						"call_id": st.callID,
						"name":    st.name,
					}
					if st.origin.Namespace != "" {
						added["name"] = st.origin.Name
						added["namespace"] = st.origin.Namespace
					}
					if st.custom {
						added["input"] = ""
					} else {
						added["arguments"] = ""
					}
					sendEv("response.output_item.added", map[string]any{
						"output_index": st.outputIdx,
						"item":         added,
					})
				} else {
					if tc.ID != "" && st.callID == "" {
						st.callID = tc.ID
					}
					if tc.Function.Name != "" && st.name == "" {
						st.name = tc.Function.Name
						if origin, ok := plan.origin(st.name); ok {
							st.origin = origin
						}
					}
				}
				if tc.Function.Arguments != "" {
					st.argsBuf.WriteString(tc.Function.Arguments)
					if !st.custom {
						sendEv("response.function_call_arguments.delta", map[string]any{
							"item_id":      st.itemID,
							"output_index": st.outputIdx,
							"delta":        tc.Function.Arguments,
						})
					}
				}
			}
		}
	}

	// failTurn reports the terminal failure event and hands the cause back so the
	// caller records the same failure instead of a completed turn.
	failTurn := func(cause error, detail ErrorDetail) (*ResponseObject, UsageMetrics, error) {
		failedAt := time.Now().UTC().Unix()
		failedResp := buildResponseEnvelope(respID, modelID, now, &failedAt, "failed", nil, completedOutputs, respUsage, req)
		failedResp.Error = &detail
		sendEv("response.failed", map[string]any{"response": failedResp})
		return failedResp, usage, cause
	}

	if inband != nil {
		// The upstream answered 200 and then reported the failure in band.
		return failTurn(newInbandUpstreamError(inband.DetailText()), inband.publicDetail())
	}
	if err := sc.Err(); err != nil {
		// A failure the turn's own loop classified keeps its registry row; an
		// unclassified read fault stays a generic interrupted stream.
		detail := ErrorDetail{Message: publicMsgStreamInterrupted, Type: "server_error", Code: "stream_error"}
		if e := classifiedFailure(err); e != nil {
			detail = e.publicDetail()
		}
		return failTurn(err, detail)
	}

	status := "completed"
	itemStatus := "completed"
	var incomplete *IncompleteDetails
	if finishReason == "length" {
		status = "incomplete"
		itemStatus = "incomplete"
		incomplete = &IncompleteDetails{Reason: "max_output_tokens"}
	}

	closeReasoning(itemStatus)
	closeMessage(itemStatus)
	closeToolCalls(itemStatus)

	completedAt := time.Now().UTC().Unix()
	finalResp := buildResponseEnvelope(respID, modelID, now, &completedAt, status, incomplete, completedOutputs, respUsage, req)
	terminalEv := "response.completed"
	if status == "incomplete" {
		terminalEv = "response.incomplete"
	}
	sendEv(terminalEv, map[string]any{"response": finalResp})
	return finalResp, usage, nil
}
