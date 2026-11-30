package openai

import (
	"encoding/json"
	"fmt"
	"strings"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/prompts"
)

// SciXRequestOptions controls Bohrium desktop-client protocol fidelity during request normalization.
type SciXRequestOptions struct {
	SciMasterPrompt bool   // prepend Bohrium desktop client's SciMaster system prompt on main agent models
	ForceStream     bool   // always request stream=true from upstream (matching brain.mjs)
	SessionID       string // canonical session UUID used for prompt_cache_key on Responses API
}

func shouldInjectSciMasterPrompt(modelID string, enabled bool) bool {
	if !enabled {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(modelID)) {
	case "title", "summary", "vision":
		// Auxiliary session-purpose / image-describe models use dedicated short prompts in Bohrium desktop client
		// (vision runs with purpose "read_image" and its own system prompt).
		return false
	default:
		return true
	}
}

func prependSciMasterText(existing string) string {
	sci := strings.TrimSpace(prompts.SciMasterSystemPrompt())
	if sci == "" {
		return existing
	}
	trimmed := strings.TrimSpace(existing)
	if trimmed == "" {
		return sci
	}
	// Do not duplicate if the caller (or real Bohrium desktop client) already provided SciMaster.
	if strings.HasPrefix(strings.ToLower(trimmed), "you are scimaster") {
		return existing
	}
	return sci + "\n\n" + existing
}

func injectSciMasterIntoChatMessages(msgs []map[string]any, modelID string, enabled bool) []map[string]any {
	if !shouldInjectSciMasterPrompt(modelID, enabled) {
		return msgs
	}
	sci := strings.TrimSpace(prompts.SciMasterSystemPrompt())
	if sci == "" {
		return msgs
	}
	if len(msgs) > 0 {
		if r, _ := msgs[0]["role"].(string); r == "system" || r == "developer" {
			existing := flattenContentToText(msgs[0]["content"])
			msgs[0]["content"] = prependSciMasterText(existing)
			return msgs
		}
	}
	out := make([]map[string]any, 0, len(msgs)+1)
	out = append(out, map[string]any{
		"role":    "system",
		"content": sci,
	})
	out = append(out, msgs...)
	return out
}

func clampCacheKey(k string) string {
	k = strings.TrimSpace(k)
	if len(k) > 64 {
		return k[:64]
	}
	return k
}

// NormalizeChatRequestForSciX converts an incoming OpenAI /v1/chat/completions request
// into the exact payload shape expected by Bohrium desktop client's /api/v1/scix/llm/chat/completions.
func NormalizeChatRequestForSciX(req *ChatCompletionRequest, model bohrium.SciXModel, opts SciXRequestOptions) (map[string]any, string, error) {
	if len(req.Messages) == 0 {
		return nil, "", invalidRequest("invalid_parameter", "messages", "messages array is required and cannot be empty")
	}
	if req.N != nil && *req.N != 1 {
		return nil, "", invalidRequest("invalid_parameter", "n", "only n=1 is supported")
	}

	outMsgs := make([]map[string]any, 0, len(req.Messages))
	question := ""
	hasImage := false
	imagePartPath := ""

	for i, m := range req.Messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		switch role {
		case "developer":
			// Bohrium desktop client (brain.mjs) sets supportsDeveloperRole: false for chat_completions models.
			role = "system"
		case "function":
			role = "tool"
		}

		msgObj := map[string]any{"role": role}
		if m.Name != "" {
			msgObj["name"] = m.Name
		}

		if role == "tool" {
			tcID := m.ToolCallID
			if tcID == "" && m.Name != "" {
				tcID = "call_" + m.Name
			}
			msgObj["tool_call_id"] = tcID
			msgObj["content"] = flattenContentToText(m.Content)
			outMsgs = append(outMsgs, msgObj)
			continue
		}

		if role == "assistant" {
			if m.Content != nil {
				msgObj["content"] = m.Content
			} else if len(m.ToolCalls) == 0 {
				msgObj["content"] = ""
			}
			if m.ReasoningContent != nil && *m.ReasoningContent != "" {
				msgObj["reasoning_content"] = *m.ReasoningContent
			} else if m.Reasoning != nil && *m.Reasoning != "" {
				msgObj["reasoning_content"] = *m.Reasoning
			}
			if len(m.ToolCalls) > 0 {
				tcs := make([]map[string]any, 0, len(m.ToolCalls))
				for _, tc := range m.ToolCalls {
					typ := tc.Type
					if typ == "" {
						typ = "function"
					}
					tcs = append(tcs, map[string]any{
						"id":   tc.ID,
						"type": typ,
						"function": map[string]any{
							"name":      tc.Function.Name,
							"arguments": tc.Function.Arguments,
						},
					})
				}
				msgObj["tool_calls"] = tcs
			} else if len(m.FunctionCall) > 0 && string(m.FunctionCall) != "null" {
				var fc struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				}
				if json.Unmarshal(m.FunctionCall, &fc) == nil && fc.Name != "" {
					msgObj["tool_calls"] = []map[string]any{{
						"id":   "call_" + fc.Name,
						"type": "function",
						"function": map[string]any{
							"name":      fc.Name,
							"arguments": fc.Arguments,
						},
					}}
				}
			}
			outMsgs = append(outMsgs, msgObj)
			continue
		}

		// system / user
		normContent, contentText, imgFound := normalizeChatContent(m.Content)
		if imgFound {
			hasImage = true
			imagePartPath = contentImagePartPath("messages", i, m.Content)
		}
		if role == "user" && contentText != "" {
			question = contentText
		}
		msgObj["content"] = normContent
		outMsgs = append(outMsgs, msgObj)
	}

	if hasImage && len(model.Input) > 0 && !model.SupportsImage() {
		return nil, "", invalidRequest("unsupported_input_modality", imagePartPath, fmt.Sprintf("model %q does not support image inputs; use a vision-capable model such as kimi-k3, kimi-k3.1-pro, advanced, or vision", model.ID))
	}

	outMsgs = injectSciMasterIntoChatMessages(outMsgs, model.ID, opts.SciMasterPrompt)

	upstreamStream := req.Stream || opts.ForceStream
	payload := map[string]any{
		"model":    model.ID,
		"messages": outMsgs,
		"stream":   upstreamStream,
	}
	if upstreamStream {
		// brain.mjs always requests usage on streaming chat completions; the gateway needs it for quota accounting.
		payload["stream_options"] = map[string]any{"include_usage": true}
	}

	// Bohrium desktop client specifies max_tokens (never both max_tokens & max_completion_tokens).
	maxTok := pickMaxTokens(req.MaxTokens, req.MaxCompletionTokens)
	if maxTok > 0 {
		payload["max_tokens"] = maxTok
	}
	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		payload["top_p"] = *req.TopP
	}
	if len(req.Stop) > 0 && string(req.Stop) != "null" {
		payload["stop"] = req.Stop
	}
	if req.PresencePenalty != nil {
		payload["presence_penalty"] = *req.PresencePenalty
	}
	if req.FrequencyPenalty != nil {
		payload["frequency_penalty"] = *req.FrequencyPenalty
	}
	if req.Seed != nil {
		payload["seed"] = *req.Seed
	}
	if req.Logprobs != nil {
		payload["logprobs"] = *req.Logprobs
	}
	if req.TopLogprobs != nil {
		payload["top_logprobs"] = *req.TopLogprobs
	}
	if len(req.LogitBias) > 0 {
		payload["logit_bias"] = req.LogitBias
	}
	if len(req.ResponseFormat) > 0 && string(req.ResponseFormat) != "null" {
		payload["response_format"] = req.ResponseFormat
	}
	if req.User != "" {
		payload["user"] = req.User
	}

	// Tools (plus legacy functions upgrade)
	tools := normalizeChatTools(req.Tools, req.Functions)
	if len(tools) > 0 {
		payload["tools"] = tools
	}
	if tc := normalizeChatToolChoice(req.ToolChoice, req.FunctionCall); tc != nil {
		payload["tool_choice"] = tc
	}
	if req.ParallelToolCalls != nil && len(tools) > 0 {
		payload["parallel_tool_calls"] = *req.ParallelToolCalls
	}

	if effort := model.ClampReasoningEffort(req.EffectiveReasoningEffort()); effort != "" {
		payload["reasoning_effort"] = effort
	}

	return payload, question, nil
}

// ChatToResponsesRequest bridges an OpenAI /v1/chat/completions request to Bohrium's native /api/v1/scix/llm/responses
// for responses-native models (vision, title, summary, etc.), placing system prompt in input[0] matching brain.mjs.
func ChatToResponsesRequest(req *ChatCompletionRequest, model bohrium.SciXModel, opts SciXRequestOptions) (map[string]any, string, error) {
	if len(req.Messages) == 0 {
		return nil, "", invalidRequest("invalid_parameter", "messages", "messages array is required and cannot be empty")
	}
	if req.N != nil && *req.N != 1 {
		return nil, "", invalidRequest("invalid_parameter", "n", "only n=1 is supported")
	}

	var instructionsParts []string
	inputItems := make([]map[string]any, 0, len(req.Messages))
	question := ""
	hasImage := false
	imagePartPath := ""

	for i, m := range req.Messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		switch role {
		case "system", "developer":
			txt := flattenContentToText(m.Content)
			if txt != "" {
				if len(inputItems) == 0 {
					instructionsParts = append(instructionsParts, txt)
				} else {
					inputItems = append(inputItems, map[string]any{
						"type": "message",
						"role": "developer",
						"content": []map[string]any{{
							"type": "input_text",
							"text": txt,
						}},
					})
				}
			}
		case "user":
			parts, plainText, imgFound := chatContentToResponsesParts(m.Content, "user")
			if imgFound {
				hasImage = true
				imagePartPath = contentImagePartPath("messages", i, m.Content)
			}
			if plainText != "" {
				question = plainText
			}
			inputItems = append(inputItems, map[string]any{
				"type":    "message",
				"role":    "user",
				"content": parts,
			})
		case "assistant":
			txt := flattenContentToText(m.Content)
			if txt != "" {
				inputItems = append(inputItems, map[string]any{
					"type": "message",
					"role": "assistant",
					"content": []map[string]any{{
						"type":        "output_text",
						"text":        txt,
						"annotations": []any{},
					}},
				})
			}
			for _, tc := range m.ToolCalls {
				callID := tc.ID
				if callID == "" {
					callID = RandomID("call_")
				}
				inputItems = append(inputItems, map[string]any{
					"type":      "function_call",
					"call_id":   callID,
					"name":      tc.Function.Name,
					"arguments": tc.Function.Arguments,
				})
			}
		case "tool", "function":
			callID := m.ToolCallID
			if callID == "" && m.Name != "" {
				callID = "call_" + m.Name
			}
			inputItems = append(inputItems, map[string]any{
				"type":    "function_call_output",
				"call_id": callID,
				"output":  flattenContentToText(m.Content),
			})
		}
	}

	if hasImage && len(model.Input) > 0 && !model.SupportsImage() {
		return nil, "", invalidRequest("unsupported_input_modality", imagePartPath, fmt.Sprintf("model %q does not support image inputs", model.ID))
	}

	instructionRole := "system"
	if model.SupportsReasoning() {
		instructionRole = "developer"
	}
	callerSysText := strings.Join(instructionsParts, "\n\n")
	if question == "" && callerSysText != "" {
		question = callerSysText
	}
	finalSysText := callerSysText
	if shouldInjectSciMasterPrompt(model.ID, opts.SciMasterPrompt) {
		finalSysText = prependSciMasterText(finalSysText)
	}
	if strings.TrimSpace(finalSysText) != "" {
		inputItems = append([]map[string]any{{
			"role":    instructionRole,
			"content": finalSysText,
		}}, inputItems...)
	}

	upstreamStream := req.Stream || opts.ForceStream
	payload := map[string]any{
		"model":  model.ID,
		"input":  inputItems,
		"stream": upstreamStream,
		"store":  false,
	}
	if maxTok := pickMaxTokens(req.MaxTokens, req.MaxCompletionTokens); maxTok > 0 {
		if maxTok < 16 {
			maxTok = 16 // OpenAI Responses minimum output token limit (matching brain.mjs OPENAI_RESPONSES_MIN_OUTPUT_TOKENS)
		}
		payload["max_output_tokens"] = maxTok
	}
	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		payload["top_p"] = *req.TopP
	}
	if req.User != "" {
		payload["user"] = req.User
	}
	if cacheKey := clampCacheKey(req.PromptCacheKey); cacheKey != "" {
		payload["prompt_cache_key"] = cacheKey
	} else if cacheKey := clampCacheKey(opts.SessionID); cacheKey != "" {
		payload["prompt_cache_key"] = cacheKey
	}
	if effort := model.ClampReasoningEffort(req.EffectiveReasoningEffort()); effort != "" {
		payload["reasoning"] = map[string]any{"effort": effort}
	}
	if tools := chatToolsToResponsesTools(req.Tools, req.Functions); len(tools) > 0 {
		payload["tools"] = tools
	}
	if tc := chatToolChoiceToResponsesToolChoice(req.ToolChoice, req.FunctionCall); tc != nil {
		payload["tool_choice"] = tc
	}
	if req.ParallelToolCalls != nil {
		payload["parallel_tool_calls"] = *req.ParallelToolCalls
	}
	if len(req.ResponseFormat) > 0 && string(req.ResponseFormat) != "null" {
		if fmtObj := chatResponseFormatToResponsesTextFormat(req.ResponseFormat); fmtObj != nil {
			payload["text"] = map[string]any{"format": fmtObj}
		}
	}

	return payload, question, nil
}
