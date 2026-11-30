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

func (g *Gateway) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
	if err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_request_error", "read_error", "Failed to read request body")
		return
	}
	if int64(len(bodyBytes)) > maxRequestBodyBytes {
		WriteError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "payload_too_large", "Request payload exceeds 32 MiB limit")
		return
	}

	var req ChatCompletionRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body: "+err.Error())
		return
	}

	ctx := r.Context()
	isToolCont := isChatToolContinuation(&req)
	sessionHash := computeChatSessionHash(r, &req)
	explicitAcc := explicitAccountFromCtx(ctx)
	excluded := make(map[string]bool)

	baseTel := reqTelemetry{
		RequestedModel:  strings.TrimSpace(req.Model),
		ReasoningEffort: strings.TrimSpace(req.EffectiveReasoningEffort()),
		SessionHash:     sessionHash,
		ClientIP:        extractClientIP(r),
		UserAgent:       strings.TrimSpace(r.Header.Get("User-Agent")),
		HasTools:        len(req.Tools) > 0 || len(req.Functions) > 0,
		HasVision:       chatHasVision(&req),
		PreflightMode:   g.effectivePreflightMode(isToolCont),
		SciMasterPrompt: g.sciMasterPromptEnabled(),
		InputText:       inputTextFromMessages(req.Messages),
		ToolResults:     toolResultsFromMessages(req.Messages),
	}

	// Answers to a tool batch can sit anywhere in the request, so the router keeps
	// the round a request answers and admission is read from that decision.
	answeredCalls := answeredToolCallIDs(baseTel.ToolResults)
	isContinuation := isToolCont || len(answeredCalls) > 0

	var (
		lastStatus    int
		lastErrType   string
		lastErrCode   string
		lastErrMsg    string
		lastRawErrMsg string
	)

	attempts := maxFailoverAttempts
	if explicitAcc != "" {
		attempts = 1
	}

	for attempt := 0; attempt < attempts; attempt++ {
		tel := baseTel
		decision, rErr := g.router.SelectAccount(ctx, RouteRequest{
			APIKeyID:           apiKeyScopeFromCtx(ctx),
			SessionHash:        sessionHash,
			ExplicitAccountID:  explicitAcc,
			ModelHint:          g.canonicalHint(req.Model),
			IsToolContinuation: isContinuation,
			ToolCallID:         lastChatToolCallID(&req),
			ToolCallIDs:        answeredCalls,
			ExcludeAccountIDs:  excluded,
		})
		if rErr != nil {
			if attempt > 0 && lastStatus > 0 {
				WriteError(w, lastStatus, lastErrType, lastErrCode, lastErrMsg)
				logMsg := lastRawErrMsg
				if logMsg == "" {
					logMsg = lastErrMsg
				}
				g.recordFailure(ctx, "/v1/chat/completions", "", req.Model, "", "", "", req.Stream, lastStatus, start, logMsg, tel)
				return
			}
			status := writePoolRouteError(w, rErr)
			g.recordFailure(ctx, "/v1/chat/completions", "", req.Model, "", "", "", req.Stream, status, start, rErr.Error(), tel)
			return
		}

		// One billing admission per user turn: the round that issued tool calls is
		// already admitted, so its later steps are forwarded without another preflight.
		continuedTurn := isToolCont || decision.ContinuedRun
		tel.PreflightMode = g.effectivePreflightMode(continuedTurn)

		model, _, mErr := g.resolveEnabledModel(ctx, decision.Client, req.Model)
		if mErr != nil {
			retry, stCode, errType, errCode, pubMsg, rawMsg := g.handleResolveModelError(ctx, w, "/v1/chat/completions", req.Model, decision, req.Stream, start, tel, explicitAcc, mErr)
			if retry {
				excluded[decision.Account.ID] = true
				lastStatus, lastErrType, lastErrCode, lastErrMsg, lastRawErrMsg = stCode, errType, errCode, pubMsg, rawMsg
				continue
			}
			return
		}

		upstreamAPI := model.EffectiveAPI()
		tel.Bridged = upstreamAPI != "chat_completions"
		tel.SciMasterPrompt = shouldInjectSciMasterPrompt(model.ID, g.sciMasterPromptEnabled())
		tel.UsageMultiplier = modelUsageMultiplier(model)
		tel.ReasoningEffort = resolveRecordedReasoningEffort(req.EffectiveReasoningEffort(), model, nil)
		if strings.TrimSpace(req.Model) == model.ID {
			tel.RequestedModel = ""
		}

		traceparent := ""
		if attempt == 0 {
			if cand := strings.TrimSpace(r.Header.Get("traceparent")); bohrium.IsValidTraceparent(cand) {
				traceparent = cand
			}
		}
		if traceparent == "" {
			traceparent = bohrium.NewTraceparent()
		}

		if !continuedTurn {
			if status, errType, code, pubMsg, rawReason, ok := g.runPreflightIfEnabled(ctx, decision.Client, model.ID, traceparent); !ok {
				if ctx.Err() != nil {
					g.recordFailure(ctx, "/v1/chat/completions", upstreamAPI, model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, req.Stream, statusClientClosedRequest, start, ctx.Err().Error(), tel)
					return
				}
				if status == http.StatusUnauthorized {
					if explicitAcc == "" {
						g.markAccountExpired(decision.Account.ID, rawReason)
						excluded[decision.Account.ID] = true
						lastStatus, lastErrType, lastErrCode, lastErrMsg, lastRawErrMsg = http.StatusServiceUnavailable, "authentication_error", "account_expired", publicMsgAccountExpired, rawReason
						continue
					}
					status = http.StatusServiceUnavailable
				}
				if status == http.StatusPaymentRequired && explicitAcc == "" {
					g.markAccountInsufficient(decision.Account.ID, rawReason)
					excluded[decision.Account.ID] = true
					lastStatus, lastErrType, lastErrCode, lastErrMsg, lastRawErrMsg = status, errType, code, pubMsg, rawReason
					continue
				}
				WriteError(w, status, errType, code, pubMsg)
				g.recordFailure(ctx, "/v1/chat/completions", upstreamAPI, model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, req.Stream, status, start, rawReason, tel)
				return
			}
		}

		var (
			payloadMap map[string]any
			question   string
			subPath    string
			normErr    error
		)
		opts := SciXRequestOptions{
			SciMasterPrompt: g.sciMasterPromptEnabled(),
			ForceStream:     true,
			SessionID:       decision.SciXSessionID,
		}
		if upstreamAPI == "chat_completions" {
			subPath = "/chat/completions"
			payloadMap, question, normErr = NormalizeChatRequestForSciX(&req, model, opts)
		} else {
			subPath = "/responses"
			payloadMap, question, normErr = ChatToResponsesRequest(&req, model, opts)
		}
		if normErr != nil {
			WriteError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", normErr.Error())
			g.recordFailure(ctx, "/v1/chat/completions", upstreamAPI, model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, req.Stream, http.StatusBadRequest, start, normErr.Error(), tel)
			return
		}
		tel.ReasoningEffort = resolveRecordedReasoningEffort(req.EffectiveReasoningEffort(), model, payloadMap)
		payloadBytes, err := json.Marshal(payloadMap)
		if err != nil {
			WriteError(w, http.StatusInternalServerError, "server_error", "marshal_error", publicMsgMarshalError)
			g.recordFailure(ctx, "/v1/chat/completions", upstreamAPI, model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, req.Stream, http.StatusInternalServerError, start, err.Error(), tel)
			return
		}

		execHdr := decision.Client.BuildSciXExecutionHeader(bohrium.SciXExecOptions{
			IncomingHeader:   r.Header.Get(bohrium.SciXExecutionHeader),
			SessionID:        decision.SciXSessionID,
			RootSessionID:    decision.SciXSessionID,
			RunID:            decision.SciXRunID,
			RootRunID:        decision.SciXRunID,
			SessionCreatedAt: decision.SessionCreatedAt,
			Question:         question,
			ToolCallID:       lastChatToolCallID(&req),
			ModelID:          model.ID,
		})
		tel.RunID, tel.SessionID, tel.CallID = executionIDs(execHdr, decision.SciXRunID)
		tel.Traceparent = traceparent
		tel.TitlePrompt = tel.InputText
		if tel.TitlePrompt == "" {
			tel.TitlePrompt = question
		}
		// Track the SciX session itself so direct requests only generate one title.
		if isNew, err := g.scixSessionNew(ctx, decision.Account.ID, tel.SessionID); err == nil && isNew {
			tel.FirstTurn = true
		}

		preKA := startPreHeaderKeepalive(ctx, w, req.Stream, decision.Mode, g.preHeaderKeepaliveDelay(), g.keepaliveInterval())
		upResp, err := decision.Client.DoSciXLLM(ctx, subPath, payloadBytes, true, execHdr, traceparent)
		headersCommitted := preKA.Stop()
		if err != nil {
			status := classifyStreamErrorStatus(ctx)
			if ctx.Err() == nil {
				if headersCommitted {
					if req.Stream {
						writeCommittedChatSSEError(w, "upstream_error", "upstream_transport_error", publicMsgUpstreamTransport)
					} else {
						writeCommittedJSONError(w, "upstream_error", "upstream_transport_error", publicMsgUpstreamTransport)
					}
				} else {
					WriteError(w, http.StatusBadGateway, "upstream_error", "upstream_transport_error", publicMsgUpstreamTransport)
				}
			}
			g.recordFailure(ctx, "/v1/chat/completions", upstreamAPI, model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, req.Stream, status, start, err.Error(), tel)
			return
		}
		tel.RequestID = extractUpstreamRequestID(upResp)

		if upResp.StatusCode < 200 || upResp.StatusCode >= 300 {
			errBody, _ := io.ReadAll(io.LimitReader(upResp.Body, 256*1024))
			_ = upResp.Body.Close()

			// Pre-first-byte failover on account auth expiry (401) or photon exhaustion (402 / insufficient_balance).
			if explicitAcc == "" && shouldFailoverUpstreamStatus(upResp.StatusCode, errBody) {
				errTxt := extractUpstreamErrorText(errBody, upResp.StatusCode)
				if upResp.StatusCode == http.StatusUnauthorized {
					g.markAccountExpired(decision.Account.ID, errTxt)
					lastStatus, lastErrType, lastErrCode, lastErrMsg, lastRawErrMsg = http.StatusUnauthorized, "authentication_error", "account_expired", publicMsgAccountExpired, errTxt
				} else {
					g.markAccountInsufficient(decision.Account.ID, errTxt)
					lastStatus, lastErrType, lastErrCode, lastErrMsg, lastRawErrMsg = http.StatusPaymentRequired, "insufficient_quota", "insufficient_balance", publicMsgInsufficientBalance, errTxt
				}
				if !headersCommitted {
					excluded[decision.Account.ID] = true
					continue
				}
			}

			if headersCommitted {
				errType, code, pubMsg, rawDetail := extractCommittedErrorParts(upResp.StatusCode, errBody)
				if req.Stream {
					writeCommittedChatSSEError(w, errType, code, pubMsg)
				} else {
					writeCommittedJSONError(w, errType, code, pubMsg)
				}
				g.recordFailure(ctx, "/v1/chat/completions", upstreamAPI, model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, req.Stream, upResp.StatusCode, start, rawDetail, tel)
				return
			}

			copyUpstreamRequestID(w, upResp)
			rawDetail := forwardUpstreamError(w, upResp.StatusCode, errBody)
			g.recordFailure(ctx, "/v1/chat/completions", upstreamAPI, model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, req.Stream, upResp.StatusCode, start, rawDetail, tel)
			return
		}

		// Upstream returned 2xx: commit response to client (no failover after first byte).
		defer upResp.Body.Close()
		if !headersCommitted {
			copyUpstreamRequestID(w, upResp)
			w.Header().Set("X-Bohrium-Routing-Mode", decision.Mode)
		}

		if upstreamAPI == "chat_completions" {
			g.finishChatFromChatUpstream(ctx, w, &req, model, decision, upResp, start, tel, headersCommitted)
		} else {
			g.finishChatFromResponsesUpstream(ctx, w, &req, model, decision, upResp, start, tel, headersCommitted)
		}
		return
	}

	WriteError(w, lastStatus, lastErrType, lastErrCode, lastErrMsg)
	logMsg := lastRawErrMsg
	if logMsg == "" {
		logMsg = lastErrMsg
	}
	g.recordFailure(ctx, "/v1/chat/completions", "", req.Model, "", "", "", req.Stream, lastStatus, start, logMsg, baseTel)
}

func (g *Gateway) finishChatFromChatUpstream(ctx context.Context, w http.ResponseWriter, req *ChatCompletionRequest, model bohrium.SciXModel, decision *RouteDecision, upResp *http.Response, start time.Time, tel reqTelemetry, headersCommitted bool) {
	keyID, keyName := apiKeyIdentityFromCtx(ctx)
	ttft := newTTFTTracker(upResp.Body, isSSEContentType(upResp) || req.Stream)
	tel.capture = ttft
	echoModel := g.clientModelID(req.Model, model.ID)
	if req.Stream {
		usage, sErr := pipeChatSSE(ctx, w, ttft, g.keepaliveInterval(), headersCommitted, req.StreamOptions == nil || req.StreamOptions.IncludeUsage, echoModel)
		tel.OutputText = ttft.OutputText()
		tel.ToolCalls = mergeToolCalls(tel.ToolCalls, ttft.ToolCalls())
		status := http.StatusOK
		errStr := ""
		if sErr != nil {
			errStr = sErr.Error()
			status = classifyStreamErrorStatus(ctx)
		}
		g.respDir.RecordRequest(buildLogEntry(keyID, keyName, "/v1/chat/completions", "chat_completions", model.ID, decision, true, status, start, ttft.FirstTokenMs(start), usage, errStr, tel))
		return
	}

	var (
		parsed *ChatCompletionResponse
		err    error
	)
	if isSSEContentType(upResp) {
		stopKA := beginNonStreamJSONKeepalive(ctx, w, g.keepaliveInterval(), headersCommitted)
		parsed, err = AggregateChatSSE(ttft, model.ID)
		stopKA()
		if err != nil {
			status := classifyStreamErrorStatus(ctx)
			if ctx.Err() == nil {
				writeCommittedJSONError(w, "upstream_error", "stream_aggregate_error", publicMsgStreamInterrupted)
			}
			g.recordFailure(ctx, "/v1/chat/completions", "chat_completions", model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, status, start, err.Error(), tel)
			return
		}
		var usage UsageMetrics
		if parsed != nil && parsed.Usage != nil {
			usage = usageFromChat(parsed.Usage)
		}
		if parsed != nil && len(parsed.Choices) > 0 {
			if text, ok := parsed.Choices[0].Message.Content.(string); ok {
				tel.OutputText = text
			}
			tel.ToolCalls = mergeToolCalls(toolCallsFromResponse(parsed), ttft.ToolCalls())
			tel.collectChatResponse(parsed)
		}
		if parsed != nil {
			exposeParsedChatModel(parsed, echoModel)
		}
		_ = json.NewEncoder(w).Encode(parsed)
		flushWriter(w)
		g.respDir.RecordRequest(buildLogEntry(keyID, keyName, "/v1/chat/completions", "chat_completions", model.ID, decision, false, http.StatusOK, start, ttft.FirstTokenMs(start), usage, "", tel))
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
		g.recordFailure(ctx, "/v1/chat/completions", "chat_completions", model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, status, start, rErr.Error(), tel)
		return
	}
	var direct ChatCompletionResponse
	if uErr := json.Unmarshal(rawResp, &direct); uErr != nil {
		if headersCommitted {
			writeCommittedJSONError(w, "upstream_error", "invalid_upstream_json", publicMsgInvalidUpstreamResp)
		} else {
			WriteError(w, http.StatusBadGateway, "upstream_error", "invalid_upstream_json", publicMsgInvalidUpstreamResp)
		}
		g.recordFailure(ctx, "/v1/chat/completions", "chat_completions", model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, http.StatusBadGateway, start, uErr.Error(), tel)
		return
	}
	parsed = &direct

	var usage UsageMetrics
	if parsed != nil && parsed.Usage != nil {
		usage = usageFromChat(parsed.Usage)
	}
	if parsed != nil && len(parsed.Choices) > 0 {
		if text, ok := parsed.Choices[0].Message.Content.(string); ok {
			tel.OutputText = text
		}
		tel.ToolCalls = mergeToolCalls(toolCallsFromResponse(parsed), ttft.ToolCalls())
		tel.collectChatResponse(parsed)
	}
	if headersCommitted {
		_ = json.NewEncoder(w).Encode(parsed)
		flushWriter(w)
	} else {
		WriteJSON(w, http.StatusOK, parsed)
	}

	g.respDir.RecordRequest(buildLogEntry(keyID, keyName, "/v1/chat/completions", "chat_completions", model.ID, decision, false, http.StatusOK, start, ttft.FirstTokenMs(start), usage, "", tel))
}

func (g *Gateway) finishChatFromResponsesUpstream(ctx context.Context, w http.ResponseWriter, req *ChatCompletionRequest, model bohrium.SciXModel, decision *RouteDecision, upResp *http.Response, start time.Time, tel reqTelemetry, headersCommitted bool) {
	keyID, keyName := apiKeyIdentityFromCtx(ctx)
	ttft := newTTFTTracker(upResp.Body, isSSEContentType(upResp) || req.Stream)
	tel.capture = ttft
	echoModel := g.clientModelID(req.Model, model.ID)
	if req.Stream {
		includeUsage := req.StreamOptions == nil || req.StreamOptions.IncludeUsage
		usage, sErr := streamResponsesToChatSSE(ctx, w, ttft, echoModel, includeUsage, g.keepaliveInterval(), headersCommitted)
		status := http.StatusOK
		errStr := ""
		if sErr != nil {
			errStr = sErr.Error()
			status = classifyStreamErrorStatus(ctx)
		}
		g.respDir.RecordRequest(buildLogEntry(keyID, keyName, "/v1/chat/completions", "responses", model.ID, decision, true, status, start, ttft.FirstTokenMs(start), usage, errStr, tel))
		return
	}

	var (
		respMap map[string]any
		err     error
	)
	if isSSEContentType(upResp) {
		stopKA := beginNonStreamJSONKeepalive(ctx, w, g.keepaliveInterval(), headersCommitted)
		respMap, err = AggregateResponsesSSE(ttft, nil, model.ID)
		stopKA()
		if err != nil {
			status := classifyStreamErrorStatus(ctx)
			if ctx.Err() == nil {
				writeCommittedJSONError(w, "upstream_error", "stream_aggregate_error", publicMsgStreamInterrupted)
			}
			g.recordFailure(ctx, "/v1/chat/completions", "responses", model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, status, start, err.Error(), tel)
			return
		}
		chatResp := OpenAIResponseToChatResponse(respMap, model.ID)
		tel.OutputText = outputTextFromResponseMap(respMap)
		tel.ToolCalls = toolCallsFromResponseMap(respMap)
		tel.ReasoningText = reasoningTextFromResponseMap(respMap)
		tel.FinishReason = finishReasonFromResponseMap(respMap)
		usage := usageFromChat(chatResp.Usage)
		exposeParsedChatModel(chatResp, echoModel)
		_ = json.NewEncoder(w).Encode(chatResp)
		flushWriter(w)
		g.respDir.RecordRequest(buildLogEntry(keyID, keyName, "/v1/chat/completions", "responses", model.ID, decision, false, http.StatusOK, start, ttft.FirstTokenMs(start), usage, "", tel))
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
		g.recordFailure(ctx, "/v1/chat/completions", "responses", model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, status, start, rErr.Error(), tel)
		return
	}
	if err := json.Unmarshal(rawResp, &respMap); err != nil {
		if headersCommitted {
			writeCommittedJSONError(w, "upstream_error", "invalid_upstream_json", publicMsgInvalidUpstreamResp)
		} else {
			WriteError(w, http.StatusBadGateway, "upstream_error", "invalid_upstream_json", publicMsgInvalidUpstreamResp)
		}
		g.recordFailure(ctx, "/v1/chat/completions", "responses", model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, http.StatusBadGateway, start, err.Error(), tel)
		return
	}
	chatResp := OpenAIResponseToChatResponse(respMap, model.ID)
	tel.OutputText = outputTextFromResponseMap(respMap)
	tel.ToolCalls = toolCallsFromResponseMap(respMap)
	tel.ReasoningText = reasoningTextFromResponseMap(respMap)
	tel.FinishReason = finishReasonFromResponseMap(respMap)
	usage := usageFromChat(chatResp.Usage)
	exposeParsedChatModel(chatResp, echoModel)
	if headersCommitted {
		_ = json.NewEncoder(w).Encode(chatResp)
		flushWriter(w)
	} else {
		WriteJSON(w, http.StatusOK, chatResp)
	}

	g.respDir.RecordRequest(buildLogEntry(keyID, keyName, "/v1/chat/completions", "responses", model.ID, decision, false, http.StatusOK, start, ttft.FirstTokenMs(start), usage, "", tel))
}
