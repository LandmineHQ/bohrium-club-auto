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
	sc := scopeFrom(ctx)
	if sc != nil {
		sc.setTelemetry(tel)
	}
	keyID, keyName := apiKeyIdentityFromCtx(ctx)
	ttft := newTTFTTracker(upResp.Body, isSSEContentType(upResp) || req.Stream)
	tel.capture = ttft
	echoModel := g.clientModelID(req.Model, model.ID)
	if req.Stream {
		terminalResp, usage, sErr := pipeResponsesSSE(ctx, w, ttft, req, g.keepaliveInterval(), headersCommitted, echoModel)
		if sc != nil {
			sc.setUsage(usage, ttft.FirstTokenMs(start))
		}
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
		if sErr != nil {
			g.fail(w, ctx, streamFailure(ctx, sErr), failOptions{Format: failSilent})
			return
		}
		g.record(sc, buildLogEntry(keyID, keyName, "/v1/responses", "responses", model.ID, decision, true, http.StatusOK, start, ttft.FirstTokenMs(start), usage, "", tel))
		return
	}

	var (
		respMap map[string]any
		err     error
	)
	if isSSEContentType(upResp) {
		failOpts := failOptions{Format: responsesCommittedFormat(headersCommitted, req.Stream)}
		failOpts.ResponsesReq = req
		failOpts.ModelID = model.ID
		stopKA := beginNonStreamJSONKeepalive(ctx, w, g.keepaliveInterval(), headersCommitted)
		respMap, err = AggregateResponsesSSE(ttft, req, model.ID)
		stopKA()
		if err != nil {
			failOpts.Format = failCommittedJSON
			g.fail(w, ctx, responseFailure(ctx, "stream_aggregate_error", err), failOpts)
			return
		}
		// A failed snapshot can arrive inside a 200 stream; record it as a failure
		// instead of reporting success with no output.
		if errObj, has := respMap["error"]; has && errObj != nil {
			failOpts.Format = failCommittedJSON
			g.fail(w, ctx, newGatewayError("upstream_error").WithDetail("upstream reported response.failed"), failOpts)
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
		sc.markSingleShotResponse()
		g.record(sc, buildLogEntry(keyID, keyName, "/v1/responses", "responses", model.ID, decision, false, http.StatusOK, start, ttft.FirstTokenMs(start), usage, "", tel))
		return
	}

	rawResp, rErr := io.ReadAll(io.LimitReader(ttft, 32*1024*1024))
	if rErr != nil {
		g.fail(w, ctx, streamFailure(ctx, rErr), failOptions{Format: committedOrFreshJSON(headersCommitted)})
		return
	}
	if err := json.Unmarshal(rawResp, &respMap); err != nil {
		g.fail(w, ctx, responseFailure(ctx, "invalid_upstream_json", err), failOptions{Format: committedOrFreshJSON(headersCommitted)})
		return
	}
	patchClientResponseMeta(respMap, req)
	newResponsesToolPlan(toolsFromResponsesRequest(req)).restoreResponseObject(respMap)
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
	sc.markSingleShotResponse()

	g.record(sc, buildLogEntry(keyID, keyName, "/v1/responses", "responses", model.ID, decision, false, http.StatusOK, start, ttft.FirstTokenMs(start), usage, "", tel))
}

func (g *Gateway) finishResponsesFromChatUpstream(ctx context.Context, w http.ResponseWriter, req *ResponsesRequest, model bohrium.SciXModel, decision *RouteDecision, turnItems []map[string]any, effectiveInstr *string, shouldStore bool, upResp *http.Response, start time.Time, tel reqTelemetry, headersCommitted bool) {
	sc := scopeFrom(ctx)
	if sc != nil {
		sc.setTelemetry(tel)
	}
	keyID, keyName := apiKeyIdentityFromCtx(ctx)
	ttft := newTTFTTracker(upResp.Body, isSSEContentType(upResp) || req.Stream)
	tel.capture = ttft
	respID := RandomID("resp_")
	echoModel := g.clientModelID(req.Model, model.ID)

	if req.Stream {
		finalResp, usage, sErr := streamChatToResponsesSSE(ctx, w, ttft, req, echoModel, respID, g.keepaliveInterval(), headersCommitted)
		tel.OutputText = ttft.OutputText()
		if sc != nil {
			sc.setTelemetry(tel)
			sc.setUsage(usage, ttft.FirstTokenMs(start))
		}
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
		if sErr != nil {
			g.fail(w, ctx, streamFailure(ctx, sErr), failOptions{Format: failSilent})
			return
		}
		g.record(sc, buildLogEntry(keyID, keyName, "/v1/responses", "chat_completions", model.ID, decision, true, http.StatusOK, start, ttft.FirstTokenMs(start), usage, "", tel))
		return
	}

	var (
		chatResp *ChatCompletionResponse
		err      error
	)
	if isSSEContentType(upResp) {
		failOpts := failOptions{Format: failCommittedJSON, ResponsesReq: req, ModelID: model.ID}
		stopKA := beginNonStreamJSONKeepalive(ctx, w, g.keepaliveInterval(), headersCommitted)
		chatResp, err = AggregateChatSSE(ttft, model.ID)
		stopKA()
		if err != nil {
			g.fail(w, ctx, responseFailure(ctx, "stream_aggregate_error", err), failOpts)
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
		g.record(sc, buildLogEntry(keyID, keyName, "/v1/responses", "chat_completions", model.ID, decision, false, http.StatusOK, start, ttft.FirstTokenMs(start), usage, "", tel))
		return
	}

	rawResp, rErr := io.ReadAll(io.LimitReader(ttft, 32*1024*1024))
	if rErr != nil {
		g.fail(w, ctx, streamFailure(ctx, rErr), failOptions{Format: committedOrFreshJSON(headersCommitted)})
		return
	}
	var direct ChatCompletionResponse
	if err := json.Unmarshal(rawResp, &direct); err != nil {
		g.fail(w, ctx, responseFailure(ctx, "invalid_upstream_json", err), failOptions{Format: committedOrFreshJSON(headersCommitted)})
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
	sc.markSingleShotResponse()

	g.record(sc, buildLogEntry(keyID, keyName, "/v1/responses", "chat_completions", model.ID, decision, false, http.StatusOK, start, ttft.FirstTokenMs(start), usage, "", tel))
}
