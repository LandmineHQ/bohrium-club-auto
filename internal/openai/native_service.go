package openai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"bohrium-club-auto/internal/bohrium"
)

const maxNativeServiceResponseBytes = 64 * 1024 * 1024

// nativeServiceCall describes a standalone, non-streaming tool request. These
// endpoints ignore untrusted incoming execution headers so callers cannot
// hijack or settle an unrelated chat run; instead, the gateway either attaches
// the call to an active open Chat/Responses tool round on the same API key or
// groups it into the key's debounced service billing bucket. They intentionally
// do not resolve models through the text-only LLM catalog.
type nativeServiceCall struct {
	Model       string
	Question    string
	Purpose     string
	UpstreamAPI string
	Preflight   bool
	Timeout     time.Duration
	Invoke      func(context.Context, *bohrium.Client, string, string) (*http.Response, error)
	Decode      func([]byte) ([]byte, UsageMetrics, error)
}

func isNativeServiceEndpoint(path string) bool {
	return path == "/v1/images/generations" || path == "/v1/images/edits" || path == "/v1/tools/search" || path == "/v1/tools/fetch"
}

// serveNativeService shares pool selection, key/model policy, safe failover and
// round-level accounting without pretending these tool calls are chat requests.
func (g *Gateway) serveNativeService(w http.ResponseWriter, r *http.Request, call nativeServiceCall) {
	sc := scopeFrom(r.Context())
	start := time.Now()
	if sc != nil {
		start = sc.start
		sc.setUpstream(call.UpstreamAPI, call.Model)
	}
	ctx := r.Context()
	if !keyAllowsModel(ctx, call.Model) {
		g.fail(w, ctx, newGatewayError("model_not_allowed").WithMessage(rejectModelNotAllowed(call.Model).Error()), failOptions{})
		return
	}
	if !g.cfg.Get().Gateway.IsModelEnabled(call.Model, true) {
		g.fail(w, ctx, newGatewayError("model_disabled").WithMessage("The requested service model is disabled."), failOptions{})
		return
	}
	timeout := call.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// noteCommitted records on the request scope that the status line is already
	// on the wire, which is what makes a later failure unable to choose its own.
	noteCommitted := func(v bool) bool {
		if v && sc != nil {
			sc.markKeepaliveCommitted()
		}
		return v
	}
	apiKeyID := apiKeyScopeFromCtx(reqCtx)
	explicitSessionID := strings.TrimSpace(r.Header.Get("x-session-id"))
	baseTel := reqTelemetry{
		RequestedModel: call.Model,
		ClientIP:       extractClientIP(r),
		UserAgent:      strings.TrimSpace(r.Header.Get("User-Agent")),
		InputText:      call.Question,
		PreflightMode:  "not_applicable",
	}
	if sc != nil {
		sc.setTelemetry(baseTel)
	}
	excluded := make(map[string]bool)
	explicit := explicitAccountFromCtx(reqCtx)
	attempts := maxFailoverAttempts
	if explicit != "" {
		attempts = 1
	}
	var lastErr *GatewayError
	// pending holds a superseded attempt whose row is flushed at the next
	// iteration, so its run still records/settles while the terminal attempt is
	// recorded exactly once by fail. activeLease holds the in-flight attachment
	// guard until the attempt's usage row has been persisted.
	var (
		pending      *GatewayError
		pendingStart time.Time
		activeLease  *nativeRunLease
	)
	releaseLease := func() {
		if activeLease != nil {
			activeLease.release()
			activeLease = nil
		}
	}
	defer func() {
		releaseLease()
	}()
	for attempt := 0; attempt < attempts; attempt++ {
		if pending != nil {
			g.recordNativeAttempt(sc, pending, pendingStart)
			pending = nil
		}
		releaseLease()
		if sc != nil {
			sc.clearUpstreamResponse()
			sc.setTelemetry(baseTel)
		}
		attemptStart := time.Now()
		lease, err := g.acquireNativeRun(reqCtx, apiKeyID, explicitSessionID, explicit, excluded)
		if err != nil {
			// A superseded attempt was already flushed as its own row, so the
			// terminal failure here is the routing error, not that attempt.
			g.fail(w, ctx, poolRouteError(err), failOptions{})
			return
		}
		activeLease = lease
		decision := lease.decision
		if sc != nil {
			sc.setRoute(decision)
		}
		tel := baseTel
		tel.SessionHash = decision.SessionHash
		tel.RunSettlement = lease.mode
		trace := bohrium.NewTraceparent()
		if incoming := strings.TrimSpace(r.Header.Get("traceparent")); bohrium.IsValidTraceparent(incoming) {
			trace = incoming
		}
		if call.Preflight {
			tel.PreflightMode = g.effectivePreflightMode(false)
			if pErr := g.runPreflightIfEnabled(reqCtx, decision.Client, call.Model, trace); pErr != nil {
				if pErr.UpstreamStatus() == http.StatusUnauthorized && explicit == "" {
					g.markAccountExpired(decision.Account.ID, pErr.DetailText())
					lastErr = eAccountExpired(pErr)
					activeLease.retire()
				} else if pErr.UpstreamStatus() == http.StatusPaymentRequired && explicit == "" {
					g.markAccountInsufficient(decision.Account.ID, pErr.DetailText())
					lastErr = eInsufficientBalance(pErr)
					activeLease.retire()
				} else {
					g.fail(w, ctx, pErr, failOptions{})
					return
				}
				excluded[decision.Account.ID] = true
				if sc != nil {
					sc.noteAttempt(lastErr, attemptStart)
				}
				continue
			}
		}
		execution := decision.Client.BuildSciXExecutionHeader(bohrium.SciXExecOptions{
			SessionID: decision.SciXSessionID, RootSessionID: decision.SciXSessionID,
			RunID: decision.SciXRunID, RootRunID: decision.SciXRunID,
			SessionCreatedAt: decision.SessionCreatedAt, Purpose: call.Purpose,
			Question: call.Question, ModelID: call.Model, ToolCallID: bohrium.NewCanonicalUUID(),
		})
		tel.RunID, tel.SessionID, tel.CallID = executionIDs(execution, decision.SciXRunID)
		tel.Traceparent = trace
		tel.Bridged = false
		if sc != nil {
			sc.setTelemetry(tel)
			sc.setUpstreamExecution(execution, trace)
		}
		// An image generation or edit runs for tens of seconds before any body
		// byte exists, so the caller, its CDN, and any reverse proxy see a silent
		// connection and abort it. Commit 200 with a JSON-legal whitespace byte
		// once the delay expires and keep it alive until the upstream answers.
		preKA := startPreHeaderKeepalive(reqCtx, w, false, decision.Mode, g.preHeaderKeepaliveDelay(), g.keepaliveInterval())
		// A recovered panic in Invoke must not leave this goroutine writing while
		// the recovery handler writes its own response.
		defer preKA.Stop()
		// Native service calls (image generation, search, fetch) share the same
		// attribution vocabulary: mark the upstream call and, once Invoke returns
		// headers, the header arrival, so their rows are not left unexplained.
		if sc != nil {
			sc.markUpstreamStart()
		}
		resp, err := call.Invoke(reqCtx, decision.Client, execution, trace)
		if sc != nil && err == nil {
			sc.markUpstreamHeader()
		}
		committed := noteCommitted(preKA.Stop())
		if err != nil {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			e := classifyTransportError(err)
			if reqCtx.Err() != nil {
				if errors.Is(ctx.Err(), context.Canceled) {
					e = newGatewayError("client_disconnected").WithDetail(ctx.Err().Error())
				} else {
					e = newGatewayError("upstream_timeout").WithDetail(reqCtx.Err().Error())
				}
			}
			g.fail(w, ctx, e, failOptions{Format: nativeFailureFormat(ctx, committed)})
			return // A transport failure may already have incurred cost; never replay it.
		}
		if resp == nil || resp.Body == nil {
			g.fail(w, ctx, newGatewayError("invalid_upstream_response").WithDetail("missing service response"), failOptions{Format: nativeFailureFormat(ctx, committed)})
			return
		}
		success := resp.StatusCode >= 200 && resp.StatusCode < 300
		// On a 2xx the body is the payload that takes tens of seconds to produce,
		// so the read needs the same protection as the header wait. The status is
		// already known to be 2xx here, so committing it cannot hide a rejection.
		stopBody := func() {}
		if success {
			if committed {
				stopBody = beginNonStreamJSONKeepalive(reqCtx, w, g.keepaliveInterval(), true)
			} else {
				bodyKA := startPreHeaderKeepalive(reqCtx, w, false, decision.Mode, g.preHeaderKeepaliveDelay(), g.keepaliveInterval())
				defer bodyKA.Stop()
				stopBody = func() { committed = committed || noteCommitted(bodyKA.Stop()) }
			}
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxNativeServiceResponseBytes+1))
		stopBody()
		_ = resp.Body.Close()
		if readErr != nil || len(raw) > maxNativeServiceResponseBytes || reqCtx.Err() != nil {
			detail := "service response exceeds 64 MiB"
			if readErr != nil {
				detail = readErr.Error()
			}
			e := newGatewayError("invalid_upstream_response").WithDetail(detail)
			if reqCtx.Err() != nil {
				detail = reqCtx.Err().Error()
				if errors.Is(ctx.Err(), context.Canceled) {
					e = newGatewayError("client_disconnected").WithDetail(detail)
				} else {
					e = newGatewayError("upstream_timeout").WithDetail(detail)
				}
			}
			g.fail(w, ctx, e, failOptions{Format: nativeFailureFormat(ctx, committed)})
			return
		}
		tel.RequestID = strings.TrimSpace(resp.Header.Get("x-request-id"))
		if sc != nil {
			sc.setTelemetry(tel)
		}
		if !success {
			if sc != nil {
				sc.captureUpstreamResponse(resp, raw)
			}
			c := classifyUpstreamError(resp.StatusCode, raw)
			providerError := r.URL.Path == "/v1/tools/search" && resp.Header.Get("X-Native-Search-Provider-Error") == "1"
			if providerError && (c.Code == "insufficient_balance" ||
				c.Status == http.StatusUnauthorized || c.Status == http.StatusForbidden) {
				c = newGatewayError("search_provider_error").WithDetail(c.DetailText())
			}
			unauthorized := resp.StatusCode == http.StatusUnauthorized
			failoverable := unauthorized || c.Code == "insufficient_balance"
			// Account health is retired before the commit check, as the chat path
			// does: a 401/402 that arrives after the caller already has bytes must
			// still remove the account from the pool. Only the transparent retry
			// depends on the caller having received nothing.
			if explicit == "" && failoverable {
				if unauthorized {
					g.markAccountExpired(decision.Account.ID, c.DetailText())
					c = eAccountExpired(c)
				} else {
					g.markAccountInsufficient(decision.Account.ID, c.DetailText())
					c = eInsufficientBalance(c)
				}
				activeLease.retire()
			}
			// A superseded attempt is flushed as its own row on the next iteration
			// so its run still settles; the final attempt is recorded once by fail.
			// Failover is only possible while the caller still has no bytes: once
			// the keepalive committed 200, the answer has to come from this attempt.
			if committed {
				g.fail(w, ctx, c, failOptions{Format: failCommittedJSON})
				return
			}
			if explicit == "" && failoverable {
				excluded[decision.Account.ID] = true
				lastErr = c
				pending, pendingStart = c, attemptStart
				continue
			}
			copyNativeResponseHeaders(w, resp.Header)
			g.fail(w, ctx, c, failOptions{})
			return
		}
		body, usage, decodeErr := call.Decode(raw)
		if decodeErr != nil {
			// A 2xx whose body does not decode is still evidence: keep the status,
			// request id and a redacted excerpt so the failure row proves what the
			// upstream actually sent instead of only naming a decode error.
			if sc != nil {
				sc.captureUpstreamResponse(resp, raw)
			}
			e := newGatewayError("invalid_upstream_response").WithDetail(decodeErr.Error())
			e.WithUpstream(UpstreamFailure{Status: resp.StatusCode, RequestID: tel.RequestID})
			g.fail(w, ctx, e, failOptions{Format: nativeFailureFormat(ctx, committed)})
			return
		}
		keyID, keyName := apiKeyIdentityFromCtx(ctx)
		if committed {
			// The status line and JSON content type were sent with the keepalive;
			// the body continues the same document after the leading whitespace.
			_, _ = w.Write(body)
			flushWriter(w)
		} else {
			copyNativeResponseHeaders(w, resp.Header)
			w.Header().Set("X-Bohrium-Routing-Mode", decision.Mode)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
		}
		// The split must be stamped after the write, otherwise durationMs stops at
		// the upstream body and the row claims the caller never received a byte.
		sc.markSingleShotResponse()
		g.record(sc, buildLogEntry(keyID, keyName, r.URL.Path, call.UpstreamAPI, call.Model, decision, false, http.StatusOK, start, 0, usage, "", tel))
		return
	}
	if lastErr == nil {
		lastErr = newGatewayError("routing_error")
	}
	// Reaching here means no attempt ever wrote a byte: every committing branch
	// returns, and a committed success returns above. Failover therefore still
	// owns the status line.
	g.fail(w, ctx, lastErr, failOptions{})
}

// nativeFailureFormat keeps a committed keepalive response from trying to reset
// its status line: once HTTP 200 and the leading whitespace byte are on the
// wire, only the body can carry the error. A caller that already went away gets
// no body at all and is only recorded.
func nativeFailureFormat(ctx context.Context, headersCommitted bool) failFormat {
	if ctx != nil && ctx.Err() != nil {
		return failSilent
	}
	return committedOrFreshJSON(headersCommitted)
}

// recordNativeAttempt persists one superseded account attempt without ending the
// request, so the failover chain stays auditable and the attempt's run settles.
// Superseded attempts are not caller requests, so they never count towards the
// key's request totals.
func (g *Gateway) recordNativeAttempt(sc *requestScope, e *GatewayError, started time.Time) {
	if sc == nil || e == nil {
		return
	}
	sc.noteAttempt(e, started)
	if g == nil || g.respDir == nil {
		return
	}
	keyID, keyName := sc.keyID, sc.keyName
	entry := buildLogEntry(keyID, keyName, sc.endpoint, sc.upstreamAPI, sc.model, nil, false, e.Status, sc.start, 0, UsageMetrics{}, e.DetailText(), sc.tel)
	entry.ID = sc.id + "-" + strconv.Itoa(len(sc.attempts))
	entry.RequestGroup = sc.id
	entry.AccountID = sc.accountID
	entry.AccountLabel = sc.accountLbl
	entry.RoutingMode = sc.routingMode
	entry.ErrorOrigin = e.Origin
	entry.ErrorStage = e.Stage
	entry.ErrorCode = e.Code
	entry.UpstreamStatus = e.UpstreamStatus()
	entry.UpstreamCode = e.UpstreamCode()
	entry.AttemptIndex = len(sc.attempts)
	entry.Uncounted = true
	g.respDir.RecordRequest(entry)
}

func copyNativeResponseHeaders(w http.ResponseWriter, h http.Header) {
	if v := strings.TrimSpace(h.Get("Retry-After")); v != "" && len(v) <= 512 && !strings.ContainsAny(v, "\r\n") {
		w.Header().Set("Retry-After", v)
	}
	// Upstream request and service-call IDs are opaque tokens; anything that is
	// not a bare identifier could carry a URL, host, or supplier name.
	for _, name := range []string{"Openai-Request-Id", "X-Request-Id"} {
		if v := safeUpstreamRequestID(h.Get(name)); v != "" {
			w.Header().Set("X-Upstream-Request-Id", v)
			break
		}
	}
	if v := safeUpstreamRequestID(h.Get("X-Service-Call-Id")); v != "" {
		w.Header().Set("X-Service-Call-Id", v)
	}
}
