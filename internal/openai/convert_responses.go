package openai

import (
	"encoding/json"
	"fmt"
	"strings"

	"bohrium-club-auto/internal/bohrium"
)

// ParseResponsesInputItems normalizes a Responses API `input` (string or array of items)
// into a slice of canonical item maps, resolving any `item_reference` entries via store.
func ParseResponsesInputItems(raw json.RawMessage, rs *ResponseStore) ([]map[string]any, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	// Case 1: shorthand string input
	if strings.HasPrefix(trimmed, `"`) {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return nil, fmt.Errorf("invalid input string: %w", err)
		}
		return []map[string]any{{
			"type": "message",
			"role": "user",
			"content": []map[string]any{{
				"type": "input_text",
				"text": text,
			}},
		}}, nil
	}
	// Case 2: array of input items
	var arr []map[string]any
	if err := json.Unmarshal(raw, &arr); err != nil {
		return nil, fmt.Errorf("input must be a string or an array of input items: %w", err)
	}
	out := make([]map[string]any, 0, len(arr))
	for _, item := range arr {
		if item == nil {
			continue
		}
		typ, _ := item["type"].(string)
		if typ == "item_reference" {
			refID, _ := item["id"].(string)
			if rs != nil && refID != "" {
				if resolved, ok := rs.FindItemByID(refID); ok {
					out = append(out, resolved)
				}
			}
			continue
		}
		if typ == "" {
			if _, hasRole := item["role"]; hasRole {
				cp := cloneMap(item)
				cp["type"] = "message"
				out = append(out, cp)
				continue
			}
		}
		out = append(out, item)
	}
	return out, nil
}

// NormalizeResponsesRequestForSciX builds the exact stateless payload for Bohrium's native /api/v1/scix/llm/responses endpoint,
// matching brain.mjs (system/developer instruction placed as input[0], store=false, prompt_cache_key, stream=true).
func NormalizeResponsesRequestForSciX(req *ResponsesRequest, model bohrium.SciXModel, allInputItems []map[string]any, effectiveInstructions *string, opts SciXRequestOptions) (map[string]any, string, error) {
	if req.Background != nil && *req.Background {
		return nil, "", invalidRequest("unsupported_parameter", "background", "background mode is not supported")
	}

	instructionRole := "system"
	if model.SupportsReasoning() {
		// Mirrors brain.mjs convertResponsesMessages: model.reasoning && supportsDeveloperRole !== false ? "developer" : "system"
		instructionRole = "developer"
	}

	var leadingSysParts []string
	if effectiveInstructions != nil && strings.TrimSpace(*effectiveInstructions) != "" {
		leadingSysParts = append(leadingSysParts, strings.TrimSpace(*effectiveInstructions))
	}

	normalizedInput := make([]map[string]any, 0, len(allInputItems)+1)
	question := ""
	hasImage := false
	imagePartPath := ""
	// Tools are forwarded under flat names, so replayed calls must carry the same
	// flat names instead of the client's namespace pairing.
	plan := newResponsesToolPlan(req.Tools)

	for idx, item := range allInputItems {
		typ, _ := item["type"].(string)
		switch typ {
		case "message", "":
			role, _ := item["role"].(string)
			roleLower := strings.ToLower(strings.TrimSpace(role))
			if roleLower == "" {
				roleLower = "user"
			}
			if (roleLower == "system" || roleLower == "developer") && len(normalizedInput) == 0 {
				if txt := strings.TrimSpace(flattenContentToText(item["content"])); txt != "" {
					leadingSysParts = append(leadingSysParts, txt)
				}
				continue
			}
			parts, textVal, imgFound := normalizeResponsesMessageContent(item["content"], roleLower)
			if imgFound {
				hasImage = true
				imagePartPath = contentImagePartPath("input", idx, item["content"])
			}
			if roleLower == "user" && textVal != "" {
				question = textVal
			}
			normalizedInput = append(normalizedInput, map[string]any{
				"type":    "message",
				"role":    roleLower,
				"content": parts,
			})
		default:
			// function_call, function_call_output, custom_tool_call, reasoning, etc.
			normalizedInput = append(normalizedInput, projectFunctionCallItem(cloneMap(item)))
		}
	}

	if hasImage && len(model.Input) > 0 && !model.SupportsImage() {
		return nil, "", invalidRequest("unsupported_input_modality", imagePartPath, fmt.Sprintf("model %q does not support image inputs; use kimi-k3, kimi-k3.1-pro, advanced, or vision", model.ID))
	}

	callerSysText := strings.Join(leadingSysParts, "\n\n")
	if question == "" && callerSysText != "" {
		question = callerSysText
	}
	finalSysText := callerSysText
	if shouldInjectSciMasterPrompt(model.ID, opts.SciMasterPrompt) {
		finalSysText = prependSciMasterText(finalSysText)
	}
	if strings.TrimSpace(finalSysText) != "" {
		sysItem := map[string]any{
			"role":    instructionRole,
			"content": finalSysText,
		}
		normalizedInput = append([]map[string]any{sysItem}, normalizedInput...)
	}

	upstreamStream := req.Stream || opts.ForceStream
	payload := map[string]any{
		"model":  model.ID,
		"input":  normalizedInput,
		"stream": upstreamStream,
		"store":  false, // Bohrium SciX Responses enforces stateless requests
	}
	if req.MaxOutputTokens != nil && *req.MaxOutputTokens > 0 {
		maxOut := *req.MaxOutputTokens
		if maxOut < 16 {
			maxOut = 16
		}
		payload["max_output_tokens"] = maxOut
	}
	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		payload["top_p"] = *req.TopP
	}
	if req.PresencePenalty != nil {
		payload["presence_penalty"] = *req.PresencePenalty
	}
	if req.FrequencyPenalty != nil {
		payload["frequency_penalty"] = *req.FrequencyPenalty
	}
	if req.TopLogprobs != nil {
		payload["top_logprobs"] = *req.TopLogprobs
	}
	if req.ParallelToolCalls != nil {
		payload["parallel_tool_calls"] = *req.ParallelToolCalls
	}
	if req.MaxToolCalls != nil {
		payload["max_tool_calls"] = *req.MaxToolCalls
	}
	if len(req.Tools) > 0 {
		payload["tools"] = plan.responsesTools()
	}
	if len(req.ToolChoice) > 0 && string(req.ToolChoice) != "null" {
		if tc := plan.projectToolChoice(req.ToolChoice, false); tc != nil {
			payload["tool_choice"] = tc
		}
	}
	if req.Reasoning != nil {
		rObj := map[string]any{}
		if req.Reasoning.Effort != nil {
			if effort := model.ClampReasoningEffort(*req.Reasoning.Effort); effort != "" {
				rObj["effort"] = effort
			}
		}
		if req.Reasoning.Summary != nil && *req.Reasoning.Summary != "" {
			rObj["summary"] = *req.Reasoning.Summary
		}
		if len(rObj) > 0 {
			payload["reasoning"] = rObj
		}
	}
	if req.Text != nil {
		tObj := map[string]any{}
		if len(req.Text.Format) > 0 && string(req.Text.Format) != "null" {
			tObj["format"] = req.Text.Format
		}
		if req.Text.Verbosity != nil && *req.Text.Verbosity != "" {
			tObj["verbosity"] = *req.Text.Verbosity
		}
		if len(tObj) > 0 {
			payload["text"] = tObj
		}
	}
	if req.Truncation != "" {
		payload["truncation"] = req.Truncation
	}
	if cacheKey := clampCacheKey(req.PromptCacheKey); cacheKey != "" {
		payload["prompt_cache_key"] = cacheKey
	} else if cacheKey := clampCacheKey(opts.SessionID); cacheKey != "" {
		payload["prompt_cache_key"] = cacheKey
	}
	if req.PromptCacheRet != "" {
		payload["prompt_cache_retention"] = req.PromptCacheRet
	}
	if req.User != "" {
		payload["user"] = req.User
	}
	if len(req.Include) > 0 {
		payload["include"] = req.Include
	}
	return payload, question, nil
}

// ResponsesToChatRequest bridges an OpenAI /v1/responses request to Bohrium's native /api/v1/scix/llm/chat/completions
// for chat_completions-native models (dspro-high, dsflash-high, kimi-k3, kimi-k3.1-pro, standard, advanced).
func ResponsesToChatRequest(req *ResponsesRequest, model bohrium.SciXModel, allInputItems []map[string]any, effectiveInstructions *string, opts SciXRequestOptions) (map[string]any, string, error) {
	if req.Background != nil && *req.Background {
		return nil, "", invalidRequest("unsupported_parameter", "background", "background mode is not supported")
	}

	messages := make([]map[string]any, 0, len(allInputItems)+1)
	question := ""
	hasImage := false
	imagePartPath := ""
	// Tools reach this upstream as flat functions, so replayed calls and tool
	// choices are projected onto the same flat names.
	plan := newResponsesToolPlan(req.Tools)

	if effectiveInstructions != nil && *effectiveInstructions != "" {
		messages = append(messages, map[string]any{
			"role":    "system",
			"content": *effectiveInstructions,
		})
	}

	var pendingReasoning string
	var pendingAssistant *map[string]any

	flushAssistant := func() {
		if pendingAssistant != nil {
			messages = append(messages, *pendingAssistant)
			pendingAssistant = nil
		}
	}

	for idx, item := range allInputItems {
		typ, _ := item["type"].(string)
		if typ == "" {
			if _, ok := item["role"]; ok {
				typ = "message"
			}
		}
		// A freeform call the client replays arrives as custom_tool_call; the
		// upstream only knows the projected function call for the same tool.
		if typ == "custom_tool_call" {
			item = projectFunctionCallItem(item)
			typ = "function_call"
		} else if typ == "function_call" {
			item = projectFunctionCallItem(item)
		}
		if typ == "custom_tool_call_output" {
			typ = "function_call_output"
		}

		switch typ {
		case "reasoning":
			txt := extractReasoningItemText(item)
			if txt != "" {
				if pendingReasoning != "" {
					pendingReasoning += "\n"
				}
				pendingReasoning += txt
			}

		case "message":
			role, _ := item["role"].(string)
			role = strings.ToLower(strings.TrimSpace(role))
			if role == "" {
				role = "user"
			}
			if role == "developer" {
				role = "system"
			}
			chatContent, plainText, imgFound := responsesContentToChatContent(item["content"])
			if imgFound {
				hasImage = true
				imagePartPath = contentImagePartPath("input", idx, item["content"])
			}
			if role == "assistant" {
				flushAssistant()
				m := map[string]any{
					"role":    "assistant",
					"content": chatContent,
				}
				if pendingReasoning != "" {
					m["reasoning_content"] = pendingReasoning
					pendingReasoning = ""
				}
				pendingAssistant = &m
			} else {
				flushAssistant()
				pendingReasoning = ""
				if role == "user" && plainText != "" {
					question = plainText
				}
				messages = append(messages, map[string]any{
					"role":    role,
					"content": chatContent,
				})
			}

		case "function_call":
			callID, _ := item["call_id"].(string)
			if callID == "" {
				callID, _ = item["id"].(string)
			}
			if callID == "" {
				callID = RandomID("call_")
			}
			name, _ := item["name"].(string)
			argsStr := ""
			switch a := item["arguments"].(type) {
			case string:
				argsStr = a
			default:
				if b, err := json.Marshal(a); err == nil {
					argsStr = string(b)
				}
			}
			tc := map[string]any{
				"id":   callID,
				"type": "function",
				"function": map[string]any{
					"name":      name,
					"arguments": argsStr,
				},
			}
			if pendingAssistant == nil {
				m := map[string]any{
					"role":       "assistant",
					"content":    nil,
					"tool_calls": []map[string]any{tc},
				}
				if pendingReasoning != "" {
					m["reasoning_content"] = pendingReasoning
					pendingReasoning = ""
				}
				pendingAssistant = &m
			} else {
				existing, _ := (*pendingAssistant)["tool_calls"].([]map[string]any)
				(*pendingAssistant)["tool_calls"] = append(existing, tc)
			}

		case "function_call_output":
			flushAssistant()
			pendingReasoning = ""
			callID, _ := item["call_id"].(string)
			outputText, toolImages := extractFunctionCallOutput(item["output"])
			messages = append(messages, map[string]any{
				"role":         "tool",
				"tool_call_id": callID,
				"content":      outputText,
			})
			if len(toolImages) > 0 {
				hasImage = true
				imagePartPath = fmt.Sprintf("input[%d].output", idx)
				parts := make([]map[string]any, 0, len(toolImages)+1)
				parts = append(parts, map[string]any{
					"type": "text",
					"text": "Attached image(s) from tool output:",
				})
				for _, u := range toolImages {
					parts = append(parts, map[string]any{
						"type":      "image_url",
						"image_url": map[string]any{"url": u},
					})
				}
				messages = append(messages, map[string]any{
					"role":    "user",
					"content": parts,
				})
			}
		}
	}
	flushAssistant()

	if len(messages) == 0 {
		return nil, "", invalidRequest("missing_required_parameter", "input", "input or instructions is required")
	}
	if hasImage && len(model.Input) > 0 && !model.SupportsImage() {
		return nil, "", invalidRequest("unsupported_input_modality", imagePartPath, fmt.Sprintf("model %q does not support image inputs; use kimi-k3, kimi-k3.1-pro, advanced, or vision", model.ID))
	}
	if question == "" && effectiveInstructions != nil {
		question = *effectiveInstructions
	}

	messages = injectSciMasterIntoChatMessages(messages, model.ID, opts.SciMasterPrompt)

	upstreamStream := req.Stream || opts.ForceStream
	payload := map[string]any{
		"model":    model.ID,
		"messages": messages,
		"stream":   upstreamStream,
	}
	if upstreamStream {
		payload["stream_options"] = map[string]any{"include_usage": true}
	}
	if req.MaxOutputTokens != nil && *req.MaxOutputTokens > 0 {
		payload["max_tokens"] = *req.MaxOutputTokens
	}
	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		payload["top_p"] = *req.TopP
	}
	if req.PresencePenalty != nil {
		payload["presence_penalty"] = *req.PresencePenalty
	}
	if req.FrequencyPenalty != nil {
		payload["frequency_penalty"] = *req.FrequencyPenalty
	}
	if req.User != "" {
		payload["user"] = req.User
	}

	// Convert Responses tools -> Chat Completions tools. A declaration the plan
	// cannot express (a hosted or nested container) is not forwarded at all, so
	// the tool-dependent switches below follow the projected set, not the request.
	chatTools := plan.chatTools()
	if len(chatTools) > 0 {
		payload["tools"] = chatTools
	}
	if len(req.ToolChoice) > 0 && string(req.ToolChoice) != "null" {
		if tc := plan.projectToolChoice(req.ToolChoice, true); tc != nil {
			payload["tool_choice"] = tc
		}
	}
	if req.ParallelToolCalls != nil && len(chatTools) > 0 {
		payload["parallel_tool_calls"] = *req.ParallelToolCalls
	}

	// Convert reasoning.effort -> reasoning_effort
	if req.Reasoning != nil && req.Reasoning.Effort != nil {
		if effort := model.ClampReasoningEffort(*req.Reasoning.Effort); effort != "" {
			payload["reasoning_effort"] = effort
		}
	}

	// Convert text.format -> response_format
	if req.Text != nil && len(req.Text.Format) > 0 && string(req.Text.Format) != "null" {
		if rf := responsesTextFormatToChatResponseFormat(req.Text.Format); rf != nil {
			payload["response_format"] = rf
		}
	}

	return payload, question, nil
}
