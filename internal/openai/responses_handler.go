package openai

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"bohrium-club-auto/internal/bohrium"
)

func (g *Gateway) handleCreateResponse(w http.ResponseWriter, r *http.Request) {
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

	var req ResponsesRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		g.fail(w, r.Context(), newGatewayError("invalid_json").WithDetail(err.Error()), failOptions{})
		return
	}
	if sc != nil {
		sc.setStream(req.Stream)
	}
	if req.Background != nil && *req.Background {
		g.fail(w, r.Context(), newGatewayError("unsupported_parameter").
			WithParam("background").
			WithMessage("background=true is not supported; use synchronous streaming or non-streaming requests"), failOptions{})
		return
	}

	turnItems, err := ParseResponsesInputItems(req.Input, g.respDir)
	if err != nil {
		g.fail(w, r.Context(), newGatewayError("invalid_input").WithParam("input").WithMessage(err.Error()).WithDetail(err.Error()), failOptions{})
		return
	}

	var (
		allItems        []map[string]any
		prevRootID      string
		prevAccountID   string
		prevSessionHash string
	)
	effectiveInstr := req.Instructions
	if strings.TrimSpace(req.PreviousResponseID) != "" {
		prevItems, prevInstr, rootID, accID, sessHash, found := g.respDir.BuildChainItems(strings.TrimSpace(req.PreviousResponseID))
		if !found {
			g.fail(w, r.Context(), newGatewayError("previous_response_not_found").
				WithParam("previous_response_id").
				WithMessage(fmt.Sprintf("previous_response_id %q was not found", req.PreviousResponseID)), failOptions{})
			return
		}
		allItems = append(allItems, prevItems...)
		prevRootID = rootID
		prevAccountID = accID
		prevSessionHash = sessHash
		if effectiveInstr == nil && prevInstr != nil {
			effectiveInstr = prevInstr
		}
	}
	allItems = append(allItems, turnItems...)

	if len(allItems) == 0 && (effectiveInstr == nil || strings.TrimSpace(*effectiveInstr) == "") {
		g.fail(w, r.Context(), newGatewayError("missing_required_parameter").
			WithMessage("Responses API requires input or instructions"), failOptions{})
		return
	}

	ctx := r.Context()
	isToolCont := isResponsesToolContinuation(turnItems)
	toolCallID := lastResponsesToolCallID(turnItems)
	sessionHash := computeResponsesSessionHash(r, &req, allItems, prevRootID, prevSessionHash)
	explicitAcc := explicitAccountFromCtx(ctx)
	shouldStore := req.Store == nil || *req.Store
	excluded := make(map[string]bool)

	reqEffort := ""
	if req.Reasoning != nil && req.Reasoning.Effort != nil {
		reqEffort = strings.TrimSpace(*req.Reasoning.Effort)
	}
	baseTel := reqTelemetry{
		RequestedModel:  strings.TrimSpace(req.Model),
		ReasoningEffort: reqEffort,
		SessionHash:     sessionHash,
		ClientIP:        extractClientIP(r),
		UserAgent:       strings.TrimSpace(r.Header.Get("User-Agent")),
		HasTools:        len(req.Tools) > 0,
		HasVision:       responsesHasVision(allItems),
		PreflightMode:   g.effectivePreflightMode(isToolCont),
		InputText:       inputTextFromResponseItems(allItems),
		ToolResults:     toolResultsFromResponseItems(turnItems),
	}
	// Function outputs can sit anywhere in the input, so the router keeps the round a
	// request answers and admission is read from that decision.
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
			APIKeyID:            apiKeyScopeFromCtx(ctx),
			SessionHash:         sessionHash,
			ExplicitAccountID:   explicitAcc,
			PrevRespAccountID:   prevAccountID,
			PrevRespSessionHash: prevSessionHash,
			ModelHint:           g.canonicalHint(req.Model),
			IsToolContinuation:  isContinuation,
			ToolCallID:          toolCallID,
			ToolCallIDs:         answeredCalls,
			ExcludeAccountIDs:   excluded,
			DeferBinding:        true,
			SkipSessionBinding:  skipBinding,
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

		decision, primaryAgent, auxPurpose, routeErr := g.finalizeModelRoute(ctx, sc, decision, model, cat, explicitAcc, prevAccountID, excluded, &tel)
		if routeErr != nil {
			g.fail(w, r.Context(), routeErr, failOptions{})
			return
		}
		if !primaryAgent {
			skipBinding = true
		}

		// One billing admission per user turn: the round that issued function calls
		// is already admitted, so its later steps are forwarded without another preflight.
		continuedTurn := primaryAgent && (isToolCont || decision.ContinuedRun)
		tel.PreflightMode = g.effectivePreflightMode(continuedTurn)

		upstreamAPI := model.EffectiveAPI()
		tel.Bridged = upstreamAPI != "responses"
		tel.SciMasterPrompt = primaryAgent && g.sciMasterPromptEnabled()
		tel.UsageMultiplier = modelUsageMultiplier(model)
		tel.ReasoningEffort = resolveRecordedReasoningEffort(reqEffort, model, nil)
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
		if upstreamAPI == "responses" {
			subPath = "/responses"
			payloadMap, question, normErr = NormalizeResponsesRequestForSciX(&req, model, allItems, effectiveInstr, opts)
		} else {
			subPath = "/chat/completions"
			payloadMap, question, normErr = ResponsesToChatRequest(&req, model, allItems, effectiveInstr, opts)
		}
		if normErr != nil {
			g.fail(w, r.Context(), normalizeRequestError(normErr), failOptions{})
			return
		}
		tel.ReasoningEffort = resolveRecordedReasoningEffort(reqEffort, model, payloadMap)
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
			ToolCallID:       toolCallID,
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
			g.fail(w, r.Context(), classifyTransportError(err), responsesFailOptions(headersCommitted, req.Stream, &req, g.clientModelID(req.Model, model.ID)))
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

			// Echo the ID the caller used so an aliased model stays consistent.
			g.fail(w, r.Context(), upErr, responsesFailOptions(headersCommitted, req.Stream, &req, g.clientModelID(req.Model, model.ID)))
			return
		}

		// body tracks the stream actually read below, including the spliced loop
		// stream, so the close releases the pipe as well as the upstream body.
		body := upResp.Body
		defer func() { _ = body.Close() }()
		if !headersCommitted {
			copyUpstreamRequestID(w, upResp)
			w.Header().Set("X-Bohrium-Routing-Mode", decision.Mode)
		}

		// A declaration the gateway executes itself keeps the turn internal: the
		// model's call is answered here, so the caller only ever reads one stream.
		if loopPlan := newResponsesToolPlan(req.Tools); upstreamAPI != "responses" && loopPlan.hasInternalTools() {
			loop := &internalToolLoop{
				decision: decision,
				plan:     loopPlan,
				payload:  payloadMap,
				subPath:  subPath,
				trace:    traceparent,
				fetch:    g.mgr.WebHTTPClient(),
				execution: bohrium.SciXExecOptions{
					IncomingHeader:   r.Header.Get(bohrium.SciXExecutionHeader),
					SessionID:        decision.SciXSessionID,
					RootSessionID:    decision.SciXSessionID,
					RunID:            decision.SciXRunID,
					RootRunID:        decision.SciXRunID,
					SessionCreatedAt: decision.SessionCreatedAt,
					Purpose:          tel.Purpose,
					Question:         question,
					ModelID:          model.ID,
					ToolCallID:       toolCallID,
				},
				onSend: func(payload []byte, execution string) {
					if sc != nil {
						sc.rememberUpstreamRequest(subPath, payload, execution, traceparent)
					}
				},
			}
			// The spliced stream is always an event stream, whatever the upstream
			// framing was, so the finish path reads it the same way.
			body = loop.start(ctx, body, isSSEContentType(upResp))
			upResp.Body = body
			upResp.Header.Set("Content-Type", "text/event-stream; charset=utf-8")
		}

		if upstreamAPI == "responses" {
			g.finishResponsesFromResponsesUpstream(ctx, w, &req, model, decision, turnItems, effectiveInstr, shouldStore, upResp, start, tel, headersCommitted)
		} else {
			g.finishResponsesFromChatUpstream(ctx, w, &req, model, decision, turnItems, effectiveInstr, shouldStore, upResp, start, tel, headersCommitted)
		}
		return
	}

	if lastErr == nil {
		lastErr = newGatewayError("routing_error")
	}
	g.fail(w, r.Context(), lastErr, failOptions{})
}

// responsesCommittedFormat picks the writer shape for /v1/responses, which uses
// the response.failed event instead of a chat-style SSE error chunk.
func responsesCommittedFormat(committed, stream bool) failFormat {
	if !committed {
		return failJSON
	}
	if stream {
		return failResponsesSSE
	}
	return failCommittedJSON
}

// responsesFailOptions builds the writer options, keeping the caller's request
// and the published model ID on committed stream failures so the synthesized
// response.failed event mirrors what the caller sent.
func responsesFailOptions(committed, stream bool, req *ResponsesRequest, modelID string) failOptions {
	opts := failOptions{Format: responsesCommittedFormat(committed, stream)}
	if opts.Format == failResponsesSSE {
		opts.ResponsesReq = req
		opts.ModelID = modelID
	}
	return opts
}

func (g *Gateway) handleGetResponse(w http.ResponseWriter, r *http.Request) {
	id := pathParam(r, "id")
	rec, ok := g.respDir.Get(id)
	if !ok || rec.Response == nil {
		g.fail(w, r.Context(), newGatewayError("response_not_found").WithMessage(fmt.Sprintf("Response %q not found", id)), failOptions{})
		return
	}
	// The record stores the canonical model; a client that reads it back must keep seeing
	// the same published ID that GET /v1/models advertises.
	exposeResponseMapModel(rec.Response, g.exposedModelID(rec.Model))
	WriteJSON(w, http.StatusOK, rec.Response)
}

func (g *Gateway) handleDeleteResponse(w http.ResponseWriter, r *http.Request) {
	id := pathParam(r, "id")
	if !g.respDir.Delete(id) {
		g.fail(w, r.Context(), newGatewayError("response_not_found").WithMessage(fmt.Sprintf("Response %q not found", id)), failOptions{})
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"id":      id,
		"object":  "response.deleted",
		"deleted": true,
	})
}

func (g *Gateway) handleGetResponseInputItems(w http.ResponseWriter, r *http.Request) {
	id := pathParam(r, "id")
	rec, ok := g.respDir.Get(id)
	if !ok {
		g.fail(w, r.Context(), newGatewayError("response_not_found").WithMessage(fmt.Sprintf("Response %q not found", id)), failOptions{})
		return
	}
	items := rec.InputItems
	if items == nil {
		items = []map[string]any{}
	}
	firstID := ""
	lastID := ""
	if len(items) > 0 {
		firstID, _ = items[0]["id"].(string)
		lastID, _ = items[len(items)-1]["id"].(string)
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"object":   "list",
		"data":     items,
		"first_id": firstID,
		"last_id":  lastID,
		"has_more": false,
	})
}
