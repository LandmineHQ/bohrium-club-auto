package openai

import (
	"encoding/json"
	"strings"
	"time"
)

// ChatResponseToOpenAIResponse converts a non-streaming Bohrium /chat/completions JSON body
// into a complete OpenAI Responses API `response` object.
func ChatResponseToOpenAIResponse(chatResp *ChatCompletionResponse, req *ResponsesRequest, modelID, respID string) *ResponseObject {
	now := time.Now().UTC().Unix()
	created := chatResp.Created
	if created == 0 {
		created = now
	}
	completedAt := now

	output := make([]map[string]any, 0, 3)
	status := "completed"
	var incomplete *IncompleteDetails

	if len(chatResp.Choices) > 0 {
		ch := chatResp.Choices[0]
		if ch.FinishReason == "length" {
			status = "incomplete"
			incomplete = &IncompleteDetails{Reason: "max_output_tokens"}
		}
		itemStatus := "completed"
		if status == "incomplete" {
			itemStatus = "incomplete"
		}

		// 1. Reasoning item (if reasoning_content present)
		rc := ""
		if ch.Message.ReasoningContent != nil {
			rc = *ch.Message.ReasoningContent
		} else if ch.Message.Reasoning != nil {
			rc = *ch.Message.Reasoning
		}
		if rc != "" {
			output = append(output, map[string]any{
				"id":     RandomID("rs_"),
				"type":   "reasoning",
				"status": itemStatus,
				"content": []map[string]any{{
					"type": "reasoning_text",
					"text": rc,
				}},
				"summary": []any{},
			})
		}

		// 2. Assistant message item
		textContent := flattenContentToText(ch.Message.Content)
		if textContent != "" || len(ch.Message.ToolCalls) == 0 {
			output = append(output, map[string]any{
				"id":     RandomID("msg_"),
				"type":   "message",
				"status": itemStatus,
				"role":   "assistant",
				"content": []map[string]any{{
					"type":        "output_text",
					"text":        textContent,
					"annotations": []any{},
					"logprobs":    []any{},
				}},
			})
		}

		// 3. Function call items
		// The upstream answered with the flat projected name; the client declared
		// namespace containers and freeform tools, so restore both.
		plan := newResponsesToolPlan(toolsFromResponsesRequest(req))
		for _, tc := range ch.Message.ToolCalls {
			callID := tc.ID
			if callID == "" {
				callID = RandomID("call_")
			}
			item := map[string]any{
				"id":        RandomID("fc_"),
				"type":      "function_call",
				"status":    itemStatus,
				"call_id":   callID,
				"name":      tc.Function.Name,
				"arguments": tc.Function.Arguments,
			}
			plan.restoreCallItem(item)
			output = append(output, item)
		}
	}

	var usage *ResponsesUsage
	if chatResp.Usage != nil {
		cached := chatResp.Usage.PromptCacheHitTokens
		var cacheWrite int64
		if chatResp.Usage.PromptTokensDetails != nil {
			if chatResp.Usage.PromptTokensDetails.CachedTokens > 0 {
				cached = chatResp.Usage.PromptTokensDetails.CachedTokens
			}
			cacheWrite = chatResp.Usage.PromptTokensDetails.CacheWriteTokens
		}
		var reasoningTok int64
		if chatResp.Usage.CompletionTokensDetails != nil {
			reasoningTok = chatResp.Usage.CompletionTokensDetails.ReasoningTokens
		}
		usage = &ResponsesUsage{
			InputTokens: chatResp.Usage.PromptTokens,
			InputTokensDetails: ResponsesInputTokenDetails{
				CachedTokens:     cached,
				CacheWriteTokens: cacheWrite,
			},
			OutputTokens: chatResp.Usage.CompletionTokens,
			OutputTokensDetails: ResponsesOutputTokenDetails{
				ReasoningTokens: reasoningTok,
			},
			TotalTokens: chatResp.Usage.TotalTokens,
		}
	}

	return buildResponseEnvelope(respID, modelID, created, &completedAt, status, incomplete, output, usage, req)
}

// OpenAIResponseToChatResponse converts a non-streaming Bohrium /responses JSON body
// into a standard OpenAI /v1/chat/completions response object.
func OpenAIResponseToChatResponse(respMap map[string]any, fallbackModel string) *ChatCompletionResponse {
	id, _ := respMap["id"].(string)
	if id == "" {
		id = RandomID("chatcmpl-")
	}
	model, _ := respMap["model"].(string)
	if model == "" {
		model = fallbackModel
	}
	created := int64(asFloat(respMap["created_at"]))
	if created == 0 {
		created = time.Now().UTC().Unix()
	}

	var textParts []string
	var reasoningParts []string
	var toolCalls []ChatToolCall

	if outArr, ok := respMap["output"].([]any); ok {
		for _, rawItem := range outArr {
			item, ok := rawItem.(map[string]any)
			if !ok {
				continue
			}
			switch item["type"] {
			case "reasoning":
				if txt := extractReasoningItemText(item); txt != "" {
					reasoningParts = append(reasoningParts, txt)
				}
			case "message":
				if contentArr, ok := item["content"].([]any); ok {
					for _, rawPart := range contentArr {
						p, ok := rawPart.(map[string]any)
						if !ok {
							continue
						}
						if t, _ := p["text"].(string); t != "" {
							textParts = append(textParts, t)
						} else if r, _ := p["refusal"].(string); r != "" {
							textParts = append(textParts, r)
						}
					}
				}
			case "function_call":
				idx := len(toolCalls)
				callID, _ := item["call_id"].(string)
				if callID == "" {
					callID, _ = item["id"].(string)
				}
				name, _ := item["name"].(string)
				args, _ := item["arguments"].(string)
				toolCalls = append(toolCalls, ChatToolCall{
					Index: &idx,
					ID:    callID,
					Type:  "function",
					Function: ChatToolCallFunction{
						Name:      name,
						Arguments: args,
					},
				})
			}
		}
	}

	finishReason := "stop"
	if len(toolCalls) > 0 {
		finishReason = "tool_calls"
	} else if st, _ := respMap["status"].(string); st == "incomplete" {
		finishReason = "length"
	}

	msg := ChatMessage{
		Role:      "assistant",
		Content:   strings.Join(textParts, ""),
		ToolCalls: toolCalls,
	}
	if len(reasoningParts) > 0 {
		rc := strings.Join(reasoningParts, "\n")
		msg.ReasoningContent = &rc
	}

	var usage *ChatUsage
	if uMap, ok := respMap["usage"].(map[string]any); ok {
		inTok := int64(asFloat(uMap["input_tokens"]))
		outTok := int64(asFloat(uMap["output_tokens"]))
		totTok := int64(asFloat(uMap["total_tokens"]))
		if totTok == 0 {
			totTok = inTok + outTok
		}
		var cached, cacheWrite, reasoningTok int64
		if inDet, ok := uMap["input_tokens_details"].(map[string]any); ok {
			cached = int64(asFloat(inDet["cached_tokens"]))
			cacheWrite = int64(asFloat(inDet["cache_write_tokens"]))
		}
		if outDet, ok := uMap["output_tokens_details"].(map[string]any); ok {
			reasoningTok = int64(asFloat(outDet["reasoning_tokens"]))
		}
		usage = &ChatUsage{
			PromptTokens:     inTok,
			CompletionTokens: outTok,
			TotalTokens:      totTok,
			PromptTokensDetails: &PromptTokensDetails{
				CachedTokens:     cached,
				CacheWriteTokens: cacheWrite,
			},
			CompletionTokensDetails: &CompletionTokensDetails{
				ReasoningTokens: reasoningTok,
			},
		}
	}

	return &ChatCompletionResponse{
		ID:      id,
		Object:  "chat.completion",
		Created: created,
		Model:   model,
		Choices: []ChatCompletionChoice{{
			Index:        0,
			Message:      msg,
			Logprobs:     nil,
			FinishReason: finishReason,
		}},
		Usage: usage,
	}
}

func buildResponseEnvelope(respID, modelID string, created int64, completedAt *int64, status string, incomplete *IncompleteDetails, output []map[string]any, usage *ResponsesUsage, req *ResponsesRequest) *ResponseObject {
	if output == nil {
		output = []map[string]any{}
	}
	parallel := true
	if req != nil && req.ParallelToolCalls != nil {
		parallel = *req.ParallelToolCalls
	}
	temp := 1.0
	if req != nil && req.Temperature != nil {
		temp = *req.Temperature
	}
	topP := 1.0
	if req != nil && req.TopP != nil {
		topP = *req.TopP
	}
	store := true
	if req != nil && req.Store != nil {
		store = *req.Store
	}
	truncation := "disabled"
	if req != nil && req.Truncation != "" {
		truncation = req.Truncation
	}
	serviceTier := "default"
	if req != nil && req.ServiceTier != "" {
		serviceTier = req.ServiceTier
	}

	reasoningMap := map[string]any{"effort": nil, "summary": nil}
	if req != nil && req.Reasoning != nil {
		if req.Reasoning.Effort != nil {
			reasoningMap["effort"] = *req.Reasoning.Effort
		}
		if req.Reasoning.Summary != nil {
			reasoningMap["summary"] = *req.Reasoning.Summary
		}
	}

	textMap := map[string]any{
		"format":    map[string]any{"type": "text"},
		"verbosity": nil,
	}
	if req != nil && req.Text != nil {
		if len(req.Text.Format) > 0 && string(req.Text.Format) != "null" {
			var parsed any
			if json.Unmarshal(req.Text.Format, &parsed) == nil {
				textMap["format"] = parsed
			}
		}
		if req.Text.Verbosity != nil {
			textMap["verbosity"] = *req.Text.Verbosity
		}
	}

	var toolChoice any = "auto"
	if req != nil && len(req.ToolChoice) > 0 && string(req.ToolChoice) != "null" {
		var parsed any
		if json.Unmarshal(req.ToolChoice, &parsed) == nil {
			toolChoice = parsed
		}
	}

	toolsList := make([]any, 0)
	if req != nil && len(req.Tools) > 0 {
		for _, raw := range req.Tools {
			var parsed any
			if json.Unmarshal(raw, &parsed) == nil {
				toolsList = append(toolsList, parsed)
			}
		}
	}

	metadata := map[string]any{}
	if req != nil && req.Metadata != nil {
		metadata = req.Metadata
	}

	var prevID *string
	if req != nil && req.PreviousResponseID != "" {
		p := req.PreviousResponseID
		prevID = &p
	}
	var userPtr *string
	if req != nil && req.User != "" {
		u := req.User
		userPtr = &u
	}
	var cacheKeyPtr *string
	if req != nil && req.PromptCacheKey != "" {
		k := req.PromptCacheKey
		cacheKeyPtr = &k
	}
	var instrPtr *string
	var maxOutPtr *int
	var maxToolsPtr *int
	if req != nil {
		instrPtr = req.Instructions
		maxOutPtr = req.MaxOutputTokens
		maxToolsPtr = req.MaxToolCalls
	}

	return &ResponseObject{
		ID:                 respID,
		Object:             "response",
		CreatedAt:          created,
		CompletedAt:        completedAt,
		Status:             status,
		Error:              nil,
		IncompleteDetails:  incomplete,
		Instructions:       instrPtr,
		MaxOutputTokens:    maxOutPtr,
		MaxToolCalls:       maxToolsPtr,
		Model:              modelID,
		Output:             output,
		ParallelToolCalls:  parallel,
		PreviousResponseID: prevID,
		Reasoning:          reasoningMap,
		Store:              store,
		Background:         false,
		Temperature:        temp,
		TopP:               topP,
		TopLogprobs:        0,
		PresencePenalty:    0,
		FrequencyPenalty:   0,
		Text:               textMap,
		ToolChoice:         toolChoice,
		Tools:              toolsList,
		Truncation:         truncation,
		Usage:              usage,
		User:               userPtr,
		Metadata:           metadata,
		ServiceTier:        serviceTier,
		PromptCacheKey:     cacheKeyPtr,
	}
}
