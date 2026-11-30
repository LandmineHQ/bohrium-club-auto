package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// StreamResponsesToChatSSE translates a Bohrium native /responses SSE stream into
// standard OpenAI /v1/chat/completions chunks (`chat.completion.chunk` + `[DONE]`).
func StreamResponsesToChatSSE(w http.ResponseWriter, body io.Reader, modelID string, includeUsage bool) (UsageMetrics, error) {
	return streamResponsesToChatSSE(context.Background(), w, body, modelID, includeUsage, defaultKeepaliveInterval, false)
}

func streamResponsesToChatSSE(ctx context.Context, w http.ResponseWriter, body io.Reader, modelID string, includeUsage bool, keepaliveInterval time.Duration, headersCommitted bool) (UsageMetrics, error) {
	if !headersCommitted {
		setSSEHeaders(w)
		flushWriter(w)
	}
	sw := newSyncKeepaliveWriter(w)
	stopKA := startKeepalive(ctx, sw, keepaliveInterval, ": keepalive\n\n")
	defer stopKA()

	chatID := RandomID("chatcmpl-")
	created := time.Now().UTC().Unix()
	sentRole := false
	hasToolCalls := false
	toolIdxByOut := make(map[int]int)
	nextToolIdx := 0
	var usage UsageMetrics
	var finalChatUsage *ChatUsage
	finishReason := "stop"

	emitChunk := func(delta ChatCompletionDelta, fr *string, u *ChatUsage) {
		chunk := ChatCompletionChunk{
			ID:      chatID,
			Object:  "chat.completion.chunk",
			Created: created,
			Model:   modelID,
			Choices: []ChatCompletionChunkChoice{{
				Index:        0,
				Delta:        delta,
				Logprobs:     nil,
				FinishReason: fr,
			}},
			Usage: u,
		}
		b, _ := json.Marshal(chunk)
		_ = sw.writeString("data: " + string(b) + "\n\n")
	}

	ensureRole := func() {
		if !sentRole {
			sentRole = true
			empty := ""
			emitChunk(ChatCompletionDelta{Role: "assistant", Content: &empty}, nil, nil)
		}
	}

	var dataLines []string
	var streamErr error
	processFrame := func() {
		if len(dataLines) == 0 || streamErr != nil {
			return
		}
		payload := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]
		var ev map[string]any
		if json.Unmarshal([]byte(payload), &ev) != nil {
			return
		}
		evType, _ := ev["type"].(string)
		switch evType {
		case "error":
			c := classifyUpstreamError(http.StatusBadGateway, []byte(payload))
			_ = sw.writeString("data: " + string(marshalErrorEnvelopeBytes(c.Type, c.Code, c.PublicMessage)) + "\n\ndata: [DONE]\n\n")
			streamErr = fmt.Errorf("upstream stream error: %s", c.RawDetail)
			return
		case "response.failed":
			errType, errCode, pubMsg, rawDetail := "upstream_error", "upstream_error", publicMsgStreamInterrupted, "upstream response.failed"
			if r, ok := ev["response"].(map[string]any); ok && r["error"] != nil {
				rawB, _ := json.Marshal(map[string]any{"error": r["error"]})
				c := classifyUpstreamError(http.StatusBadGateway, rawB)
				errType, errCode, pubMsg, rawDetail = c.Type, c.Code, c.PublicMessage, c.RawDetail
			}
			_ = sw.writeString("data: " + string(marshalErrorEnvelopeBytes(errType, errCode, pubMsg)) + "\n\ndata: [DONE]\n\n")
			streamErr = fmt.Errorf("upstream stream error: %s", rawDetail)
			return
		case "response.created":
			if r, ok := ev["response"].(map[string]any); ok {
				if id, _ := r["id"].(string); id != "" {
					chatID = id
				}
			}
			ensureRole()
		case "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
			if d, _ := ev["delta"].(string); d != "" {
				ensureRole()
				emitChunk(ChatCompletionDelta{ReasoningContent: &d}, nil, nil)
			}
		case "response.output_text.delta":
			if d, _ := ev["delta"].(string); d != "" {
				ensureRole()
				emitChunk(ChatCompletionDelta{Content: &d}, nil, nil)
			}
		case "response.output_item.added":
			if item, ok := ev["item"].(map[string]any); ok && item["type"] == "function_call" {
				ensureRole()
				hasToolCalls = true
				outIdx := int(asFloat(ev["output_index"]))
				tIdx := nextToolIdx
				nextToolIdx++
				toolIdxByOut[outIdx] = tIdx
				callID, _ := item["call_id"].(string)
				name, _ := item["name"].(string)
				emitChunk(ChatCompletionDelta{
					ToolCalls: []ChatToolCall{{
						Index: &tIdx,
						ID:    callID,
						Type:  "function",
						Function: ChatToolCallFunction{
							Name:      name,
							Arguments: "",
						},
					}},
				}, nil, nil)
			}
		case "response.function_call_arguments.delta":
			if d, _ := ev["delta"].(string); d != "" {
				outIdx := int(asFloat(ev["output_index"]))
				tIdx := toolIdxByOut[outIdx]
				emitChunk(ChatCompletionDelta{
					ToolCalls: []ChatToolCall{{
						Index: &tIdx,
						Function: ChatToolCallFunction{
							Arguments: d,
						},
					}},
				}, nil, nil)
			}
		case "response.completed", "response.incomplete":
			if evType == "response.incomplete" {
				finishReason = "length"
			} else if hasToolCalls {
				finishReason = "tool_calls"
			}
			if r, ok := ev["response"].(map[string]any); ok {
				usage = usageFromResponseMap(r)
				finalChatUsage = chatUsageFromMetrics(usage)
			}
		}
	}

	sc := newSSEScanner(body)
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			processFrame()
			if streamErr != nil {
				return usage, streamErr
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
	processFrame()
	if streamErr != nil {
		return usage, streamErr
	}
	if err := sc.Err(); err != nil {
		return usage, err
	}

	fr := finishReason
	var emitU *ChatUsage
	if includeUsage {
		emitU = finalChatUsage
	}
	emitChunk(ChatCompletionDelta{}, &fr, emitU)
	_ = sw.writeString("data: [DONE]\n\n")
	return usage, nil
}
