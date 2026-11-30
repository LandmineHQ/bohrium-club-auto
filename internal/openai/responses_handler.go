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

	var req ResponsesRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body: "+err.Error())
		return
	}
	if req.Background != nil && *req.Background {
		WriteError(w, http.StatusBadRequest, "invalid_request_error", "unsupported_parameter", "background=true is not supported; use synchronous streaming or non-streaming requests")
		return
	}

	turnItems, err := ParseResponsesInputItems(req.Input, g.respDir)
	if err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_request_error", "invalid_input", err.Error())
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
			WriteError(w, http.StatusNotFound, "invalid_request_error", "previous_response_not_found", fmt.Sprintf("previous_response_id %q was not found", req.PreviousResponseID))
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
		WriteError(w, http.StatusBadRequest, "invalid_request_error", "missing_required_parameter", "Responses API requires input or instructions")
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
		SciMasterPrompt: g.sciMasterPromptEnabled(),
		InputText:       inputTextFromResponseItems(allItems),
		ToolResults:     toolResultsFromResponseItems(turnItems),
	}

	// Function outputs can sit anywhere in the input, so the router keeps the round a
	// request answers and admission is read from that decision.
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
		})
		if rErr != nil {
			if attempt > 0 && lastStatus > 0 {
				WriteError(w, lastStatus, lastErrType, lastErrCode, lastErrMsg)
				logMsg := lastRawErrMsg
				if logMsg == "" {
					logMsg = lastErrMsg
				}
				g.recordFailure(ctx, "/v1/responses", "", req.Model, "", "", "", req.Stream, lastStatus, start, logMsg, tel)
				return
			}
			status := writePoolRouteError(w, rErr)
			g.recordFailure(ctx, "/v1/responses", "", req.Model, "", "", "", req.Stream, status, start, rErr.Error(), tel)
			return
		}

		// One billing admission per user turn: the round that issued function calls
		// is already admitted, so its later steps are forwarded without another preflight.
		continuedTurn := isToolCont || decision.ContinuedRun
		tel.PreflightMode = g.effectivePreflightMode(continuedTurn)

		model, _, mErr := g.resolveEnabledModel(ctx, decision.Client, req.Model)
		if mErr != nil {
			retry, stCode, errType, errCode, pubMsg, rawMsg := g.handleResolveModelError(ctx, w, "/v1/responses", req.Model, decision, req.Stream, start, tel, explicitAcc, mErr)
			if retry {
				excluded[decision.Account.ID] = true
				lastStatus, lastErrType, lastErrCode, lastErrMsg, lastRawErrMsg = stCode, errType, errCode, pubMsg, rawMsg
				continue
			}
			return
		}

		upstreamAPI := model.EffectiveAPI()
		tel.Bridged = upstreamAPI != "responses"
		tel.SciMasterPrompt = shouldInjectSciMasterPrompt(model.ID, g.sciMasterPromptEnabled())
		tel.UsageMultiplier = modelUsageMultiplier(model)
		tel.ReasoningEffort = resolveRecordedReasoningEffort(reqEffort, model, nil)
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
					g.recordFailure(ctx, "/v1/responses", upstreamAPI, model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, req.Stream, statusClientClosedRequest, start, ctx.Err().Error(), tel)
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
				g.recordFailure(ctx, "/v1/responses", upstreamAPI, model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, req.Stream, status, start, rawReason, tel)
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
		if upstreamAPI == "responses" {
			subPath = "/responses"
			payloadMap, question, normErr = NormalizeResponsesRequestForSciX(&req, model, allItems, effectiveInstr, opts)
		} else {
			subPath = "/chat/completions"
			payloadMap, question, normErr = ResponsesToChatRequest(&req, model, allItems, effectiveInstr, opts)
		}
		if normErr != nil {
			WriteError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", normErr.Error())
			g.recordFailure(ctx, "/v1/responses", upstreamAPI, model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, req.Stream, http.StatusBadRequest, start, normErr.Error(), tel)
			return
		}
		tel.ReasoningEffort = resolveRecordedReasoningEffort(reqEffort, model, payloadMap)
		payloadBytes, err := json.Marshal(payloadMap)
		if err != nil {
			WriteError(w, http.StatusInternalServerError, "server_error", "marshal_error", publicMsgMarshalError)
			g.recordFailure(ctx, "/v1/responses", upstreamAPI, model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, req.Stream, http.StatusInternalServerError, start, err.Error(), tel)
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
			ToolCallID:       toolCallID,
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
						writeCommittedResponsesSSEError(w, &req, g.exposedModelID(model.ID), "upstream_error", "upstream_transport_error", publicMsgUpstreamTransport)
					} else {
						writeCommittedJSONError(w, "upstream_error", "upstream_transport_error", publicMsgUpstreamTransport)
					}
				} else {
					WriteError(w, http.StatusBadGateway, "upstream_error", "upstream_transport_error", publicMsgUpstreamTransport)
				}
			}
			g.recordFailure(ctx, "/v1/responses", upstreamAPI, model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, req.Stream, status, start, err.Error(), tel)
			return
		}
		tel.RequestID = extractUpstreamRequestID(upResp)

		if upResp.StatusCode < 200 || upResp.StatusCode >= 300 {
			errBody, _ := io.ReadAll(io.LimitReader(upResp.Body, 256*1024))
			_ = upResp.Body.Close()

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
					writeCommittedResponsesSSEError(w, &req, g.exposedModelID(model.ID), errType, code, pubMsg)
				} else {
					writeCommittedJSONError(w, errType, code, pubMsg)
				}
				g.recordFailure(ctx, "/v1/responses", upstreamAPI, model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, req.Stream, upResp.StatusCode, start, rawDetail, tel)
				return
			}

			copyUpstreamRequestID(w, upResp)
			rawDetail := forwardUpstreamError(w, upResp.StatusCode, errBody)
			g.recordFailure(ctx, "/v1/responses", upstreamAPI, model.ID, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, req.Stream, upResp.StatusCode, start, rawDetail, tel)
			return
		}

		defer upResp.Body.Close()
		if !headersCommitted {
			copyUpstreamRequestID(w, upResp)
			w.Header().Set("X-Bohrium-Routing-Mode", decision.Mode)
		}

		if upstreamAPI == "responses" {
			g.finishResponsesFromResponsesUpstream(ctx, w, &req, model, decision, turnItems, effectiveInstr, shouldStore, upResp, start, tel, headersCommitted)
		} else {
			g.finishResponsesFromChatUpstream(ctx, w, &req, model, decision, turnItems, effectiveInstr, shouldStore, upResp, start, tel, headersCommitted)
		}
		return
	}

	WriteError(w, lastStatus, lastErrType, lastErrCode, lastErrMsg)
	logMsg := lastRawErrMsg
	if logMsg == "" {
		logMsg = lastErrMsg
	}
	g.recordFailure(ctx, "/v1/responses", "", req.Model, "", "", "", req.Stream, lastStatus, start, logMsg, baseTel)
}

func (g *Gateway) handleGetResponse(w http.ResponseWriter, r *http.Request) {
	id := pathParam(r, "id")
	rec, ok := g.respDir.Get(id)
	if !ok || rec.Response == nil {
		WriteError(w, http.StatusNotFound, "invalid_request_error", "response_not_found", fmt.Sprintf("Response %q not found", id))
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
		WriteError(w, http.StatusNotFound, "invalid_request_error", "response_not_found", fmt.Sprintf("Response %q not found", id))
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
		WriteError(w, http.StatusNotFound, "invalid_request_error", "response_not_found", fmt.Sprintf("Response %q not found", id))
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
