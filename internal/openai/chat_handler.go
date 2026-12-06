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
	sc := scopeFrom(r.Context())
	start := time.Now()
	if sc != nil {
		start = sc.start
	}

	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
	// The caller's upload is not gateway work: stamp its end so a large or
	// slow-uploaded body is not attributed to the gateway's own stage.
	sc.markBodyRead()
	if err != nil {
		g.fail(w, r.Context(), newGatewayError("read_error").WithDetail(err.Error()), failOptions{})
		return
	}
	if int64(len(bodyBytes)) > maxRequestBodyBytes {
		g.fail(w, r.Context(), newGatewayError("payload_too_large"), failOptions{})
		return
	}
	if sc != nil {
		sc.rememberInbound(r, bodyBytes)
	}

	var req ChatCompletionRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		g.fail(w, r.Context(), newGatewayError("invalid_json").WithDetail(err.Error()), failOptions{})
		return
	}

	ctx := r.Context()
	isToolCont := isChatToolContinuation(&req)
	sessionHash := computeChatSessionHash(r, &req)
	explicitAcc := explicitAccountFromCtx(ctx)
	excluded := make(map[string]bool)
	if sc != nil {
		sc.setStream(req.Stream)
	}

	baseTel := reqTelemetry{
		RequestedModel:  strings.TrimSpace(req.Model),
		ReasoningEffort: strings.TrimSpace(req.EffectiveReasoningEffort()),
		SessionHash:     sessionHash,
		ClientIP:        extractClientIP(r),
		UserAgent:       strings.TrimSpace(r.Header.Get("User-Agent")),
		HasTools:        len(req.Tools) > 0 || len(req.Functions) > 0,
		HasVision:       chatHasVision(&req),
		PreflightMode:   g.effectivePreflightMode(isToolCont),
		InputText:       inputTextFromMessages(req.Messages),
		ToolResults:     toolResultsFromMessages(req.Messages),
	}
	// Answers to a tool batch can sit anywhere in the request, so the router keeps
	// the round a request answers and admission is read from that decision.
	answeredCalls := answeredToolCallIDs(baseTel.ToolResults)
	isContinuation := isToolCont || len(answeredCalls) > 0

	if sc != nil {
		sc.setTelemetry(baseTel)
		sc.setUpstream("", strings.TrimSpace(req.Model))
	}

	attempts := maxFailoverAttempts
	if explicitAcc != "" {
		attempts = 1
	}

	var (
		lastErr     *GatewayError
		skipBinding bool
	)

	for attempt := 0; attempt < attempts; attempt++ {
		if sc != nil {
			sc.clearUpstreamResponse()
		}
		attemptStart := time.Now()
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
			DeferBinding:       true,
			SkipSessionBinding: skipBinding,
		})
		if rErr != nil {
			if lastErr != nil {
				g.fail(w, r.Context(), lastErr, failOptions{})
				return
			}
			g.fail(w, r.Context(), poolRouteError(rErr), failOptions{})
			return
		}
		if sc != nil {
			sc.setRoute(decision)
		}

		model, cat, mErr := g.resolveEnabledModel(ctx, decision.Client, req.Model)
		if mErr != nil {
			modelErr, retry := g.classifyModelError(ctx, mErr, explicitAcc, decision)
			if retry {
				excluded[decision.Account.ID] = true
				if sc != nil {
					sc.noteAttempt(modelErr, attemptStart)
				}
				lastErr = modelErr
				continue
			}
			g.fail(w, r.Context(), modelErr, failOptions{})
			return
		}

		decision, primaryAgent, auxPurpose, routeErr := g.finalizeModelRoute(ctx, sc, decision, model, cat, explicitAcc, "", excluded, &tel)
		if routeErr != nil {
			g.fail(w, r.Context(), routeErr, failOptions{})
			return
		}
		if !primaryAgent {
			skipBinding = true
		}

		// One billing admission per user turn: the round that issued tool calls is
		// already admitted, so its later steps are forwarded without another preflight.
		continuedTurn := primaryAgent && (isToolCont || decision.ContinuedRun)
		tel.PreflightMode = g.effectivePreflightMode(continuedTurn)

		upstreamAPI := model.EffectiveAPI()
		tel.Bridged = upstreamAPI != "chat_completions"
		tel.SciMasterPrompt = primaryAgent && g.sciMasterPromptEnabled()
		tel.UsageMultiplier = modelUsageMultiplier(model)
		tel.ReasoningEffort = resolveRecordedReasoningEffort(req.EffectiveReasoningEffort(), model, nil)
		if strings.TrimSpace(req.Model) == model.ID {
			tel.RequestedModel = ""
		}
		if sc != nil {
			sc.setUpstream(upstreamAPI, model.ID)
			sc.setTelemetry(tel)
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
			if pErr := g.runPreflightIfEnabled(ctx, decision.Client, model.ID, traceparent); pErr != nil {
				if ctx.Err() != nil {
					g.fail(w, r.Context(), newGatewayError("client_disconnected").WithDetail(ctx.Err().Error()), failOptions{Format: failSilent})
					return
				}
				if pErr.UpstreamStatus() == http.StatusUnauthorized && explicitAcc == "" {
					g.markAccountExpired(decision.Account.ID, pErr.DetailText())
					excluded[decision.Account.ID] = true
					if sc != nil {
						sc.noteAttempt(pErr, attemptStart)
					}
					lastErr = eAccountExpired(pErr)
					continue
				}
				if pErr.UpstreamStatus() == http.StatusPaymentRequired && explicitAcc == "" {
					g.markAccountInsufficient(decision.Account.ID, pErr.DetailText())
					excluded[decision.Account.ID] = true
					if sc != nil {
						sc.noteAttempt(pErr, attemptStart)
					}
					lastErr = pErr
					continue
				}
				status := pErr.Status
				if status == http.StatusUnauthorized {
					status = http.StatusServiceUnavailable
				}
				g.fail(w, r.Context(), pErr.WithStatus(status), failOptions{})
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
			SciMasterPrompt: tel.SciMasterPrompt,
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
			g.fail(w, r.Context(), normalizeRequestError(normErr), failOptions{})
			return
		}
		tel.ReasoningEffort = resolveRecordedReasoningEffort(req.EffectiveReasoningEffort(), model, payloadMap)
		if sc != nil {
			sc.setTelemetry(tel)
		}
		payloadBytes, err := json.Marshal(payloadMap)
		if err != nil {
			g.fail(w, r.Context(), newGatewayError("marshal_error").WithDetail(err.Error()), failOptions{})
			return
		}

		execHdr := decision.Client.BuildSciXExecutionHeader(bohrium.SciXExecOptions{
			IncomingHeader:   r.Header.Get(bohrium.SciXExecutionHeader),
			SessionID:        decision.SciXSessionID,
			RootSessionID:    decision.SciXSessionID,
			RunID:            decision.SciXRunID,
			RootRunID:        decision.SciXRunID,
			SessionCreatedAt: decision.SessionCreatedAt,
			Purpose:          auxPurpose,
			Question:         question,
			ToolCallID:       lastChatToolCallID(&req),
			ModelID:          model.ID,
		})
		tel.RunID, tel.SessionID, tel.CallID = executionIDs(execHdr, decision.SciXRunID)
		tel.Purpose, tel.StoreID = executionContextMeta(execHdr)
		tel.Traceparent = traceparent
		if primaryAgent {
			tel.TitlePrompt = tel.InputText
			if tel.TitlePrompt == "" {
				tel.TitlePrompt = question
			}
			// Track the SciX session itself so direct requests only generate one title.
			if isNew, err := g.scixSessionNew(ctx, decision.Account.ID, tel.SessionID); err == nil && isNew {
				tel.FirstTurn = true
			}
		}
		if sc != nil {
			sc.rememberUpstreamRequest(subPath, payloadBytes, execHdr, traceparent)
			sc.setTelemetry(tel)
		}

		preKA := startPreHeaderKeepalive(ctx, w, req.Stream, decision.Mode, g.preHeaderKeepaliveDelay(), g.keepaliveInterval())
		// Everything before this point is gateway-side work: decode, routing,
		// preflight admission and payload assembly. The wait that follows belongs
		// to the upstream until it returns headers.
		if sc != nil {
			sc.markUpstreamStart()
		}
		upResp, err := decision.Client.DoSciXLLM(ctx, subPath, payloadBytes, true, execHdr, traceparent)
		// A transport error means no response headers ever arrived, so the
		// upstream wait stays unmarked: the timing split must not claim the
		// upstream answered when it never did.
		if sc != nil && err == nil {
			sc.markUpstreamHeader()
		}
		headersCommitted := preKA.Stop()
		if err != nil {
			if ctx.Err() != nil {
				g.fail(w, r.Context(), newGatewayError("client_disconnected").WithDetail(ctx.Err().Error()), failOptions{Format: failSilent})
				return
			}
			g.fail(w, r.Context(), classifyTransportError(err), failOptions{Format: committedFormat(headersCommitted, req.Stream)})
			return
		}
		tel.RequestID = extractUpstreamRequestID(upResp)
		if sc != nil {
			sc.setTelemetry(tel)
		}

		if upResp.StatusCode < 200 || upResp.StatusCode >= 300 {
			errBody, _ := io.ReadAll(io.LimitReader(upResp.Body, 256*1024))
			_ = upResp.Body.Close()
			if sc != nil {
				sc.captureUpstreamResponse(upResp, errBody)
			}
			// Surface the upstream request ID on rejections too, as main did.
			copyUpstreamRequestID(w, upResp)

			// Pre-first-byte failover on account auth expiry (401) or photon exhaustion (402).
			upErr := classifyUpstreamError(upResp.StatusCode, errBody)
			if explicitAcc == "" && shouldFailoverUpstreamStatus(upResp.StatusCode, errBody) {
				if upResp.StatusCode == http.StatusUnauthorized {
					g.markAccountExpired(decision.Account.ID, upErr.DetailText())
					upErr = eAccountExpired(upErr)
				} else {
					g.markAccountInsufficient(decision.Account.ID, upErr.DetailText())
					upErr = eInsufficientBalance(upErr)
				}
				if !headersCommitted {
					excluded[decision.Account.ID] = true
					if sc != nil {
						sc.noteAttempt(upErr, attemptStart)
					}
					lastErr = upErr
					continue
				}
			}

			g.fail(w, r.Context(), upErr, failOptions{Format: committedFormat(headersCommitted, req.Stream)})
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

	if lastErr == nil {
		lastErr = newGatewayError("routing_error")
	}
	g.fail(w, r.Context(), lastErr, failOptions{})
}

func (g *Gateway) finishChatFromChatUpstream(ctx context.Context, w http.ResponseWriter, req *ChatCompletionRequest, model bohrium.SciXModel, decision *RouteDecision, upResp *http.Response, start time.Time, tel reqTelemetry, headersCommitted bool) {
	sc := scopeFrom(ctx)
	if sc != nil {
		sc.setTelemetry(tel)
	}
	keyID, keyName := apiKeyIdentityFromCtx(ctx)
	ttft := newTTFTTracker(upResp.Body, isSSEContentType(upResp) || req.Stream)
	tel.capture = ttft
	echoModel := g.clientModelID(req.Model, model.ID)
	if req.Stream {
		usage, sErr := pipeChatSSE(ctx, w, ttft, g.keepaliveInterval(), headersCommitted, req.StreamOptions == nil || req.StreamOptions.IncludeUsage, echoModel)
		tel.OutputText = ttft.OutputText()
		tel.ToolCalls = mergeToolCalls(tel.ToolCalls, ttft.ToolCalls())
		if sc != nil {
			sc.setTelemetry(tel)
			sc.setUsage(usage, ttft.FirstTokenMs(start))
		}
		if sErr != nil {
			g.fail(w, ctx, streamFailure(ctx, sErr), failOptions{Format: failSilent})
			return
		}
		g.record(sc, buildLogEntry(keyID, keyName, "/v1/chat/completions", "chat_completions", model.ID, decision, true, http.StatusOK, start, ttft.FirstTokenMs(start), usage, "", tel))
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
			g.fail(w, ctx, responseFailure(ctx, "stream_aggregate_error", err), failOptions{Format: failCommittedJSON})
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
		sc.markSingleShotResponse()
		g.record(sc, buildLogEntry(keyID, keyName, "/v1/chat/completions", "chat_completions", model.ID, decision, false, http.StatusOK, start, ttft.FirstTokenMs(start), usage, "", tel))
		return
	}

	rawResp, rErr := io.ReadAll(io.LimitReader(ttft, 32*1024*1024))
	if rErr != nil {
		g.fail(w, ctx, responseFailure(ctx, "upstream_read_error", rErr), failOptions{Format: committedOrFreshJSON(headersCommitted)})
		return
	}
	var direct ChatCompletionResponse
	if uErr := json.Unmarshal(rawResp, &direct); uErr != nil {
		g.fail(w, ctx, responseFailure(ctx, "invalid_upstream_json", uErr), failOptions{Format: committedOrFreshJSON(headersCommitted)})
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
	sc.markSingleShotResponse()

	g.record(sc, buildLogEntry(keyID, keyName, "/v1/chat/completions", "chat_completions", model.ID, decision, false, http.StatusOK, start, ttft.FirstTokenMs(start), usage, "", tel))
}

func (g *Gateway) finishChatFromResponsesUpstream(ctx context.Context, w http.ResponseWriter, req *ChatCompletionRequest, model bohrium.SciXModel, decision *RouteDecision, upResp *http.Response, start time.Time, tel reqTelemetry, headersCommitted bool) {
	sc := scopeFrom(ctx)
	if sc != nil {
		sc.setTelemetry(tel)
	}
	keyID, keyName := apiKeyIdentityFromCtx(ctx)
	ttft := newTTFTTracker(upResp.Body, isSSEContentType(upResp) || req.Stream)
	tel.capture = ttft
	echoModel := g.clientModelID(req.Model, model.ID)
	if req.Stream {
		includeUsage := req.StreamOptions == nil || req.StreamOptions.IncludeUsage
		echoModel := g.clientModelID(req.Model, model.ID)
		usage, sErr := streamResponsesToChatSSE(ctx, w, ttft, echoModel, includeUsage, g.keepaliveInterval(), headersCommitted)
		if sc != nil {
			sc.setUsage(usage, ttft.FirstTokenMs(start))
		}
		if sErr != nil {
			g.fail(w, ctx, streamFailure(ctx, sErr), failOptions{Format: failSilent})
			return
		}
		g.record(sc, buildLogEntry(keyID, keyName, "/v1/chat/completions", "responses", model.ID, decision, true, http.StatusOK, start, ttft.FirstTokenMs(start), usage, "", tel))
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
			g.fail(w, ctx, responseFailure(ctx, "stream_aggregate_error", err), failOptions{Format: failCommittedJSON})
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
		sc.markSingleShotResponse()
		g.record(sc, buildLogEntry(keyID, keyName, "/v1/chat/completions", "responses", model.ID, decision, false, http.StatusOK, start, ttft.FirstTokenMs(start), usage, "", tel))
		return
	}

	rawResp, rErr := io.ReadAll(io.LimitReader(ttft, 32*1024*1024))
	if rErr != nil {
		g.fail(w, ctx, responseFailure(ctx, "upstream_read_error", rErr), failOptions{Format: committedOrFreshJSON(headersCommitted)})
		return
	}
	if err := json.Unmarshal(rawResp, &respMap); err != nil {
		g.fail(w, ctx, responseFailure(ctx, "invalid_upstream_json", err), failOptions{Format: committedOrFreshJSON(headersCommitted)})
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
	sc.markSingleShotResponse()

	g.record(sc, buildLogEntry(keyID, keyName, "/v1/chat/completions", "responses", model.ID, decision, false, http.StatusOK, start, ttft.FirstTokenMs(start), usage, "", tel))
}
