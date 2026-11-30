package openai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"bohrium-club-auto/internal/bohrium"
)

func (g *Gateway) finishResponsesFromResponsesUpstream(ctx context.Context, w http.ResponseWriter, req *ResponsesRequest, model bohrium.SciXModel, decision *RouteDecision, turnItems []map[string]any, effectiveInstr *string, shouldStore bool, upResp *http.Response, start time.Time, tel reqTelemetry, headersCommitted bool) {
	keyID, keyName := apiKeyIdentityFromCtx(ctx)
	ttft := newTTFTTracker(upResp.Body, isSSEContentType(upResp) || req.Stream)
	tel.capture = ttft
	echoModel := g.clientModelID(req.Model, model.ID)
	if req.Stream {
		terminalResp, usage, sErr := pipeResponsesSSE(ctx, w, ttft, req, g.keepaliveInterval(), headersCommitted, echoModel)
		if shouldStore && terminalResp != nil {
			if id, _ := terminalResp["id"].(string); id != "" {
				g.respDir.Save(&StoredResponse{
					ID:                 id,
					PreviousResponseID: req.PreviousResponseID,
					AccountID:          decision.Account.ID,
					SessionHash:        decision.SessionHash,
					Model:              model.ID,
					Instructions:       effectiveInstr,
					InputItems:         turnItems,
					OutputItems:        extractOutputItems(terminalResp),
					Response:           terminalResp,
				})
			}
		}
		status := http.StatusOK
		errStr := ""
		if sErr != nil {
			errStr = sErr.Error()
			status = classifyStreamErrorStatus(ctx)
		}
		g.respDir.RecordRequest(buildLogEntry(keyID, keyName, "/v1/responses", "responses", model.ID, decision, true, status, start, ttft.FirstTokenMs(start), usage, errStr, tel))
		return
	}

	var (
		respMap map[string]any
		err     error
	)
	if isSSEContentType(upResp) {
		stopKA := beginNonStreamJSONKeepalive(ctx, w, g.keepaliveInterval(), headersCommitted)
		respMap, err = AggregateResponsesSSE(ttft, req, model.ID)
		stopKA()
		if err != nil {
			status := classifyStreamErrorStatus(ctx)
			if ctx.Err() == nil {
				writeCommittedJSONError(w, "upstream_error", "stream_aggregate_error", publicMsgStreamInterrupted)
			}
			g.recordFailure(ctx, "/v1/responses", "responses", model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, status, start, err.Error(), tel)
			return
		}
		usage := usageFromResponseMap(respMap)
		tel.OutputText = outputTextFromResponseMap(respMap)
		tel.ToolCalls = toolCallsFromResponseMap(respMap)
		tel.ReasoningText = reasoningTextFromResponseMap(respMap)
		tel.FinishReason = finishReasonFromResponseMap(respMap)
		if shouldStore {
			if id, _ := respMap["id"].(string); id != "" {
				g.respDir.Save(&StoredResponse{
					ID:                 id,
					PreviousResponseID: req.PreviousResponseID,
					AccountID:          decision.Account.ID,
					SessionHash:        decision.SessionHash,
					Model:              model.ID,
					Instructions:       effectiveInstr,
					InputItems:         turnItems,
					OutputItems:        extractOutputItems(respMap),
					Response:           respMap,
				})
			}
		}
		exposeResponseMapModel(respMap, echoModel)
		_ = json.NewEncoder(w).Encode(respMap)
		flushWriter(w)
		g.respDir.RecordRequest(buildLogEntry(keyID, keyName, "/v1/responses", "responses", model.ID, decision, false, http.StatusOK, start, ttft.FirstTokenMs(start), usage, "", tel))
		return
	}

	rawResp, rErr := io.ReadAll(io.LimitReader(ttft, 32*1024*1024))
	if rErr != nil {
		status := classifyStreamErrorStatus(ctx)
		if ctx.Err() == nil {
			if headersCommitted {
				writeCommittedJSONError(w, "upstream_error", "read_error", publicMsgStreamInterrupted)
			} else {
				WriteError(w, http.StatusBadGateway, "upstream_error", "read_error", publicMsgStreamInterrupted)
			}
		}
		g.recordFailure(ctx, "/v1/responses", "responses", model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, status, start, rErr.Error(), tel)
		return
	}
	if err := json.Unmarshal(rawResp, &respMap); err != nil {
		if headersCommitted {
			writeCommittedJSONError(w, "upstream_error", "invalid_upstream_json", publicMsgInvalidUpstreamResp)
		} else {
			WriteError(w, http.StatusBadGateway, "upstream_error", "invalid_upstream_json", publicMsgInvalidUpstreamResp)
		}
		g.recordFailure(ctx, "/v1/responses", "responses", model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, http.StatusBadGateway, start, err.Error(), tel)
		return
	}
	patchClientResponseMeta(respMap, req)
	usage := usageFromResponseMap(respMap)
	tel.OutputText = outputTextFromResponseMap(respMap)
	tel.ToolCalls = toolCallsFromResponseMap(respMap)
	tel.ReasoningText = reasoningTextFromResponseMap(respMap)
	tel.FinishReason = finishReasonFromResponseMap(respMap)
	if shouldStore {
		if id, _ := respMap["id"].(string); id != "" {
			g.respDir.Save(&StoredResponse{
				ID:                 id,
				PreviousResponseID: req.PreviousResponseID,
				AccountID:          decision.Account.ID,
				SessionHash:        decision.SessionHash,
				Model:              model.ID,
				Instructions:       effectiveInstr,
				InputItems:         turnItems,
				OutputItems:        extractOutputItems(respMap),
				Response:           respMap,
			})
		}
	}
	// The stored snapshot above keeps the canonical ID for chaining and settlement; the
	// payload the caller receives names the ID /v1/models published.
	exposeResponseMapModel(respMap, echoModel)
	if headersCommitted {
		_ = json.NewEncoder(w).Encode(respMap)
		flushWriter(w)
	} else {
		WriteJSON(w, http.StatusOK, respMap)
	}

	g.respDir.RecordRequest(buildLogEntry(keyID, keyName, "/v1/responses", "responses", model.ID, decision, false, http.StatusOK, start, ttft.FirstTokenMs(start), usage, "", tel))
}

func (g *Gateway) finishResponsesFromChatUpstream(ctx context.Context, w http.ResponseWriter, req *ResponsesRequest, model bohrium.SciXModel, decision *RouteDecision, turnItems []map[string]any, effectiveInstr *string, shouldStore bool, upResp *http.Response, start time.Time, tel reqTelemetry, headersCommitted bool) {
	keyID, keyName := apiKeyIdentityFromCtx(ctx)
	ttft := newTTFTTracker(upResp.Body, isSSEContentType(upResp) || req.Stream)
	tel.capture = ttft
	respID := RandomID("resp_")
	echoModel := g.clientModelID(req.Model, model.ID)

	if req.Stream {
		finalResp, usage, sErr := streamChatToResponsesSSE(ctx, w, ttft, req, echoModel, respID, g.keepaliveInterval(), headersCommitted)
		tel.OutputText = ttft.OutputText()
		if shouldStore && finalResp != nil && finalResp.Status != "failed" {
			respMap := structToMap(finalResp)
			g.respDir.Save(&StoredResponse{
				ID:                 finalResp.ID,
				PreviousResponseID: req.PreviousResponseID,
				AccountID:          decision.Account.ID,
				SessionHash:        decision.SessionHash,
				Model:              model.ID,
				Instructions:       effectiveInstr,
				InputItems:         turnItems,
				OutputItems:        finalResp.Output,
				Response:           respMap,
			})
		}
		status := http.StatusOK
		errStr := ""
		if sErr != nil {
			errStr = sErr.Error()
			status = classifyStreamErrorStatus(ctx)
		}
		g.respDir.RecordRequest(buildLogEntry(keyID, keyName, "/v1/responses", "chat_completions", model.ID, decision, true, status, start, ttft.FirstTokenMs(start), usage, errStr, tel))
		return
	}

	var (
		chatResp *ChatCompletionResponse
		err      error
	)
	if isSSEContentType(upResp) {
		stopKA := beginNonStreamJSONKeepalive(ctx, w, g.keepaliveInterval(), headersCommitted)
		chatResp, err = AggregateChatSSE(ttft, model.ID)
		stopKA()
		if err != nil {
			status := classifyStreamErrorStatus(ctx)
			if ctx.Err() == nil {
				writeCommittedJSONError(w, "upstream_error", "stream_aggregate_error", publicMsgStreamInterrupted)
			}
			g.recordFailure(ctx, "/v1/responses", "chat_completions", model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, status, start, err.Error(), tel)
			return
		}
		if chatResp.ID != "" && !strings.HasPrefix(chatResp.ID, "resp_") {
			respID = "resp_" + strings.ReplaceAll(chatResp.ID, "-", "")
		}
		openAIResp := ChatResponseToOpenAIResponse(chatResp, req, echoModel, respID)
		tel.OutputText = outputTextFromResponseMap(structToMap(openAIResp))
		tel.ToolCalls = toolCallsFromResponse(chatResp)
		tel.collectChatResponse(chatResp)
		usage := usageFromChat(chatResp.Usage)
		if shouldStore {
			g.respDir.Save(&StoredResponse{
				ID:                 openAIResp.ID,
				PreviousResponseID: req.PreviousResponseID,
				AccountID:          decision.Account.ID,
				SessionHash:        decision.SessionHash,
				Model:              model.ID,
				Instructions:       effectiveInstr,
				InputItems:         turnItems,
				OutputItems:        openAIResp.Output,
				Response:           structToMap(openAIResp),
			})
		}
		_ = json.NewEncoder(w).Encode(openAIResp)
		flushWriter(w)
		g.respDir.RecordRequest(buildLogEntry(keyID, keyName, "/v1/responses", "chat_completions", model.ID, decision, false, http.StatusOK, start, ttft.FirstTokenMs(start), usage, "", tel))
		return
	}

	rawResp, rErr := io.ReadAll(io.LimitReader(ttft, 32*1024*1024))
	if rErr != nil {
		status := classifyStreamErrorStatus(ctx)
		if ctx.Err() == nil {
			if headersCommitted {
				writeCommittedJSONError(w, "upstream_error", "read_error", publicMsgStreamInterrupted)
			} else {
				WriteError(w, http.StatusBadGateway, "upstream_error", "read_error", publicMsgStreamInterrupted)
			}
		}
		g.recordFailure(ctx, "/v1/responses", "chat_completions", model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, status, start, rErr.Error(), tel)
		return
	}
	var direct ChatCompletionResponse
	if err := json.Unmarshal(rawResp, &direct); err != nil {
		if headersCommitted {
			writeCommittedJSONError(w, "upstream_error", "invalid_upstream_json", publicMsgInvalidUpstreamResp)
		} else {
			WriteError(w, http.StatusBadGateway, "upstream_error", "invalid_upstream_json", publicMsgInvalidUpstreamResp)
		}
		g.recordFailure(ctx, "/v1/responses", "chat_completions", model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, http.StatusBadGateway, start, err.Error(), tel)
		return
	}
	chatResp = &direct
	if chatResp.ID != "" && !strings.HasPrefix(chatResp.ID, "resp_") {
		respID = "resp_" + strings.ReplaceAll(chatResp.ID, "-", "")
	}
	openAIResp := ChatResponseToOpenAIResponse(chatResp, req, echoModel, respID)
	tel.OutputText = outputTextFromResponseMap(structToMap(openAIResp))
	tel.ToolCalls = toolCallsFromResponse(chatResp)
	tel.collectChatResponse(chatResp)
	usage := usageFromChat(chatResp.Usage)

	if shouldStore {
		g.respDir.Save(&StoredResponse{
			ID:                 openAIResp.ID,
			PreviousResponseID: req.PreviousResponseID,
			AccountID:          decision.Account.ID,
			SessionHash:        decision.SessionHash,
			Model:              model.ID,
			Instructions:       effectiveInstr,
			InputItems:         turnItems,
			OutputItems:        openAIResp.Output,
			Response:           structToMap(openAIResp),
		})
	}
	if headersCommitted {
		_ = json.NewEncoder(w).Encode(openAIResp)
		flushWriter(w)
	} else {
		WriteJSON(w, http.StatusOK, openAIResp)
	}

	g.respDir.RecordRequest(buildLogEntry(keyID, keyName, "/v1/responses", "chat_completions", model.ID, decision, false, http.StatusOK, start, ttft.FirstTokenMs(start), usage, "", tel))
}
