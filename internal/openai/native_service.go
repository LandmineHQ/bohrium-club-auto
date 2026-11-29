package openai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"bohrium-club-auto/internal/bohrium"
)

const maxNativeServiceResponseBytes = 64 * 1024 * 1024

// nativeServiceCall describes a standalone, non-streaming tool request. These
// endpoints own their root run: an untrusted incoming execution header must not
// let an image/search request settle an unrelated chat/tool-continuation run.
// They intentionally do not resolve models through the text-only LLM catalog.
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
	return path == "/v1/images/generations" || path == "/v1/search"
}

// serveNativeService shares pool selection, key/model policy, safe failover and
// round-level accounting without pretending these tool calls are chat requests.
func (g *Gateway) serveNativeService(w http.ResponseWriter, r *http.Request, call nativeServiceCall) {
	start := time.Now()
	if !keyAllowsModel(r.Context(), call.Model) {
		WriteError(w, http.StatusForbidden, "invalid_request_error", "model_not_allowed", rejectModelNotAllowed(call.Model).Error())
		return
	}
	if !g.cfg.Get().Gateway.IsModelEnabled(call.Model, true) {
		WriteError(w, http.StatusForbidden, "invalid_request_error", "model_disabled", "The requested service model is disabled.")
		return
	}
	timeout := call.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	scope := apiKeyScopeFromCtx(ctx) + ":native:" + r.URL.Path + ":" + call.Model
	sessionHash := ComputeSessionHash(scope, r.Header.Get("x-session-id"), "", "", bohrium.NewCanonicalUUID())
	baseTel := reqTelemetry{
		RequestedModel: call.Model,
		SessionHash:    sessionHash,
		ClientIP:       extractClientIP(r),
		UserAgent:      strings.TrimSpace(r.Header.Get("User-Agent")),
		InputText:      call.Question,
		PreflightMode:  "not_applicable",
	}
	excluded := make(map[string]bool)
	explicit := explicitAccountFromCtx(ctx)
	attempts := maxFailoverAttempts
	if explicit != "" {
		attempts = 1
	}
	var last *sanitizedUpstreamError
	for attempt := 0; attempt < attempts; attempt++ {
		decision, err := g.router.SelectAccount(ctx, RouteRequest{
			APIKeyID: apiKeyScopeFromCtx(ctx), SessionHash: sessionHash,
			ExplicitAccountID: explicit, ModelHint: call.Model, ExcludeAccountIDs: excluded,
		})
		if err != nil {
			if last != nil {
				WriteError(w, last.Status, last.Type, last.Code, last.PublicMessage)
			} else {
				status := writePoolRouteError(w, err)
				g.recordFailure(ctx, r.URL.Path, call.UpstreamAPI, call.Model, "", "", "", false, status, start, err.Error(), baseTel)
			}
			return
		}
		tel := baseTel
		trace := bohrium.NewTraceparent()
		if incoming := strings.TrimSpace(r.Header.Get("traceparent")); bohrium.IsValidTraceparent(incoming) {
			trace = incoming
		}
		if call.Preflight {
			tel.PreflightMode = g.effectivePreflightMode(false)
			if status, typ, code, msg, raw, ok := g.runPreflightIfEnabled(ctx, decision.Client, call.Model, trace); !ok {
				c := sanitizedUpstreamError{Status: status, Type: typ, Code: code, PublicMessage: msg, RawDetail: raw}
				if status == http.StatusUnauthorized && explicit == "" {
					g.markAccountExpired(decision.Account.ID, raw)
					c.Status = http.StatusServiceUnavailable
				} else if status == http.StatusPaymentRequired && explicit == "" {
					g.markAccountInsufficient(decision.Account.ID, raw)
				} else {
					WriteError(w, c.Status, c.Type, c.Code, c.PublicMessage)
					g.recordFailure(ctx, r.URL.Path, call.UpstreamAPI, call.Model, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, c.Status, start, raw, tel)
					return
				}
				excluded[decision.Account.ID] = true
				last = &c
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
		resp, err := call.Invoke(ctx, decision.Client, execution, trace)
		if err != nil {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			status, code, msg := http.StatusBadGateway, "upstream_transport_error", publicMsgUpstreamTransport
			logStatus := status
			if ctx.Err() != nil {
				if errors.Is(r.Context().Err(), context.Canceled) {
					logStatus = statusClientClosedRequest
				} else {
					status, logStatus, code, msg = http.StatusGatewayTimeout, http.StatusGatewayTimeout, "upstream_timeout", "Upstream service timed out; please retry shortly."
				}
			}
			g.recordFailure(ctx, r.URL.Path, call.UpstreamAPI, call.Model, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, logStatus, start, err.Error(), tel)
			if r.Context().Err() == nil {
				WriteError(w, status, "upstream_error", code, msg)
			}
			return // A transport failure may already have incurred cost; never replay it.
		}
		if resp == nil || resp.Body == nil {
			g.recordFailure(ctx, r.URL.Path, call.UpstreamAPI, call.Model, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, http.StatusBadGateway, start, "missing service response", tel)
			WriteError(w, http.StatusBadGateway, "upstream_error", "invalid_upstream_response", publicMsgInvalidUpstreamResp)
			return
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxNativeServiceResponseBytes+1))
		_ = resp.Body.Close()
		if readErr != nil || len(raw) > maxNativeServiceResponseBytes || ctx.Err() != nil {
			detail := "service response exceeds 64 MiB"
			if readErr != nil {
				detail = readErr.Error()
			}
			status, logStatus, code, msg := http.StatusBadGateway, http.StatusBadGateway, "invalid_upstream_response", publicMsgInvalidUpstreamResp
			if ctx.Err() != nil {
				detail = ctx.Err().Error()
				if errors.Is(r.Context().Err(), context.Canceled) {
					logStatus = statusClientClosedRequest
				} else {
					status, logStatus, code, msg = http.StatusGatewayTimeout, http.StatusGatewayTimeout, "upstream_timeout", "Upstream service timed out; please retry shortly."
				}
			}
			g.recordFailure(ctx, r.URL.Path, call.UpstreamAPI, call.Model, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, logStatus, start, detail, tel)
			if r.Context().Err() == nil {
				WriteError(w, status, "upstream_error", code, msg)
			}
			return
		}
		tel.RequestID = strings.TrimSpace(resp.Header.Get("x-request-id"))
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			c := classifyUpstreamError(resp.StatusCode, raw)
			providerError := r.URL.Path == "/v1/search" && resp.Header.Get("X-Native-Search-Provider-Error") == "1"
			if providerError && (c.InsufficientBalance || c.Status == http.StatusUnauthorized || c.Status == http.StatusForbidden) {
				c = sanitizedUpstreamError{Status: http.StatusBadGateway, Type: "upstream_error", Code: "search_provider_error", PublicMessage: "Search provider is temporarily unavailable; please retry shortly.", RawDetail: c.RawDetail}
			}
			// Each submitted account attempt is recorded and settled independently;
			// a provider fallback inside a search stays within this same root run.
			g.recordFailure(ctx, r.URL.Path, call.UpstreamAPI, call.Model, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, c.Status, start, c.RawDetail, tel)
			if explicit == "" && (resp.StatusCode == http.StatusUnauthorized || c.InsufficientBalance) {
				if resp.StatusCode == http.StatusUnauthorized {
					g.markAccountExpired(decision.Account.ID, c.RawDetail)
					c.Status = http.StatusServiceUnavailable
				} else {
					g.markAccountInsufficient(decision.Account.ID, c.RawDetail)
				}
				excluded[decision.Account.ID] = true
				last = &c
				continue
			}
			copyNativeResponseHeaders(w, resp.Header)
			WriteError(w, c.Status, c.Type, c.Code, c.PublicMessage)
			return
		}
		body, usage, decodeErr := call.Decode(raw)
		if decodeErr != nil {
			g.recordFailure(ctx, r.URL.Path, call.UpstreamAPI, call.Model, decision.Account.ID, decision.Account.DisplayName(), decision.Mode, false, http.StatusBadGateway, start, decodeErr.Error(), tel)
			WriteError(w, http.StatusBadGateway, "upstream_error", "invalid_upstream_response", publicMsgInvalidUpstreamResp)
			return
		}
		keyID, keyName := apiKeyIdentityFromCtx(ctx)
		g.respDir.RecordRequest(buildLogEntry(keyID, keyName, r.URL.Path, call.UpstreamAPI, call.Model, decision, false, http.StatusOK, start, 0, usage, "", tel))
		copyNativeResponseHeaders(w, resp.Header)
		w.Header().Set("X-Bohrium-Routing-Mode", decision.Mode)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
		return
	}
	if last != nil {
		WriteError(w, last.Status, last.Type, last.Code, last.PublicMessage)
	}
}

func copyNativeResponseHeaders(w http.ResponseWriter, h http.Header) {
	for _, name := range []string{"Retry-After", "Openai-Request-Id", "X-Request-Id", "X-Service-Call-Id"} {
		if v := strings.TrimSpace(h.Get(name)); v != "" && len(v) <= 512 && !strings.ContainsAny(v, "\r\n") {
			w.Header().Set(name, v)
		}
	}
}
