package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"bohrium-club-auto/internal/bohrium"
)

// handleSearch is a documented extension, not an OpenAI-hosted web_search tool.
// It executes the same fixed provider routes as the desktop tools; it never
// accepts an arbitrary proxy target and does not run an LLM/tool loop.
func (g *Gateway) handleSearch(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
	if err != nil {
		g.fail(w, r.Context(), newGatewayError("read_error").WithDetail(err.Error()), failOptions{})
		return
	}
	if len(raw) > maxRequestBodyBytes {
		g.fail(w, r.Context(), newGatewayError("payload_too_large"), failOptions{})
		return
	}
	if sc := scopeFrom(r.Context()); sc != nil {
		sc.rememberInbound(r, raw)
	}
	var input struct {
		Query      string `json:"query"`
		Type       string `json:"type,omitempty"`
		Location   string `json:"location,omitempty"`
		Site       string `json:"site,omitempty"`
		Recency    string `json:"recency,omitempty"`
		Limit      *int   `json:"limit,omitempty"`
		NumResults *int   `json:"numResults,omitempty"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&input); err != nil {
		g.fail(w, r.Context(), newGatewayError("invalid_json").WithMessage("Invalid search request: "+err.Error()).WithDetail(err.Error()), failOptions{})
		return
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		g.fail(w, r.Context(), newGatewayError("invalid_json").WithMessage("Request must contain exactly one JSON object"), failOptions{})
		return
	}
	if input.Limit != nil && input.NumResults != nil && *input.Limit != *input.NumResults {
		g.fail(w, r.Context(), newGatewayError("search_invalid_request").
			WithMessage("limit and numResults must agree when both are supplied"), failOptions{})
		return
	}
	limit := 5
	if input.NumResults != nil {
		limit = *input.NumResults
	}
	if input.Limit != nil {
		limit = *input.Limit
	}
	if limit < 1 || limit > 10 {
		g.fail(w, r.Context(), newGatewayError("search_invalid_request").
			WithParam("limit").
			WithMessage("limit must be an integer between 1 and 10"), failOptions{})
		return
	}
	req, err := bohrium.ValidateSciXSearchRequest(bohrium.SciXSearchRequest{
		Query: input.Query, Type: input.Type, Location: input.Location,
		Site: input.Site, Recency: input.Recency, Limit: limit,
	})
	if err != nil {
		g.fail(w, r.Context(), newGatewayError("search_invalid_request").WithMessage(err.Error()).WithDetail(err.Error()), failOptions{})
		return
	}
	model, purpose := "web-search", "web_search"
	if req.Type == "paper" {
		model, purpose = "paper-search", "paper_search"
	}
	if sc := scopeFrom(r.Context()); sc != nil {
		if payload, mErr := json.Marshal(req); mErr == nil {
			sc.rememberUpstreamRequest("/scix/search", payload, "", "")
		}
	}
	g.serveNativeService(w, r, nativeServiceCall{
		Model: model, Question: req.Query, Purpose: purpose, UpstreamAPI: "search", Timeout: 180 * time.Second,
		Invoke: func(ctx context.Context, cli *bohrium.Client, execution, trace string) (*http.Response, error) {
			result, err := cli.DoSciXSearch(ctx, req, execution, trace)
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				status, code := http.StatusBadGateway, "search_failed"
				var upstream *bohrium.SciXSearchError
				if errors.As(err, &upstream) {
					status, code = upstream.StatusCode, upstream.Code
					// Supplier credential failures are not account credential
					// failures and must not evict a healthy pooled account.
					if !upstream.Terminal && (status == http.StatusUnauthorized || status == http.StatusForbidden) {
						status = http.StatusBadGateway
					}
				}
				body, _ := json.Marshal(map[string]any{"error": map[string]any{"code": code, "message": err.Error()}})
				response := nativeSearchResponse(status, body, result)
				if upstream != nil {
					response.Header.Set("Retry-After", upstream.RetryAfter)
					if !upstream.Terminal {
						response.Header.Set("X-Native-Search-Provider-Error", "1")
					}
				}
				return response, nil
			}
			if result == nil {
				return nil, fmt.Errorf("search returned no result")
			}
			body, err := json.Marshal(map[string]any{
				"object": "search", "created": time.Now().Unix(), "query": req.Query,
				"type": req.Type, "location": req.Location, "provider": result.Service,
				"sources": result.Sources, "service_call_ids": result.ServiceCallIDs,
			})
			if err != nil {
				return nil, err
			}
			return nativeSearchResponse(http.StatusOK, body, result), nil
		},
		Decode: func(raw []byte) ([]byte, UsageMetrics, error) {
			if !json.Valid(raw) {
				return nil, UsageMetrics{}, fmt.Errorf("invalid search result")
			}
			return raw, UsageMetrics{}, nil // Search service charges are not tokens.
		},
	})
}

func nativeSearchResponse(status int, body []byte, result *bohrium.SciXSearchResult) *http.Response {
	h := make(http.Header)
	if result != nil {
		h.Set("X-Request-Id", result.RequestID)
		if n := len(result.ServiceCallIDs); n > 0 {
			h.Set("X-Service-Call-Id", result.ServiceCallIDs[n-1])
		}
	}
	return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(bytes.NewReader(body))}
}
