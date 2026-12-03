package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/webfetch"
)

const (
	webFetchTimeout       = 60 * time.Second
	webSearchDefaultCount = 10
)

type deepSeekSearchRequest struct {
	Query        string  `json:"query"`
	Count        *int    `json:"count,omitempty"`
	NeedContent  bool    `json:"need_content,omitempty"`
	Localization string  `json:"localization,omitempty"`
	OriQuestion  *string `json:"ori_question,omitempty"`
}

type deepSeekSearchResult struct {
	RerankScore float64 `json:"rerank_score"`
	Title       string  `json:"title"`
	URL         string  `json:"url"`
	Snippet     string  `json:"snippet"`
	Summary     string  `json:"summary"`
	Content     string  `json:"content"`
	SiteName    *string `json:"site_name"`
	SiteIcon    *string `json:"site_icon"`
	Date        *string `json:"date"`
	Authority   int     `json:"authority"`
}

type deepSeekSearchResponse struct {
	Results []deepSeekSearchResult `json:"results"`
}

type deepSeekFetchRequest struct {
	URL string `json:"url"`
}

type deepSeekFetchResponse struct {
	Title   string `json:"title"`
	Content string `json:"content"`
}

// searchAcceptedParameters is the complete caller surface of POST
// /v1/tools/search, quoted in every rejection so a model can retry correctly.
var searchAcceptedParameters = []string{"query", "count", "need_content", "localization", "ori_question"}

// fetchAcceptedParameters is the complete caller surface of POST /v1/tools/fetch.
var fetchAcceptedParameters = []string{"url"}

func validateDeepSeekSearchRequest(req deepSeekSearchRequest) (deepSeekSearchRequest, error) {
	if strings.TrimSpace(req.Query) == "" {
		return req, paramError("query",
			`%q must be a non-empty search string of 1-128 Unicode characters; operators site:, -site:, "phrase", lang:, after: and before: are supported.`, "query")
	}
	if n := utf8.RuneCountInString(req.Query); n < 1 || n > 128 {
		return req, paramError("query",
			"%q must be 1-128 Unicode characters (received %d); shorten it and retry.", "query", n)
	}
	if req.Count == nil {
		count := webSearchDefaultCount
		req.Count = &count
	}
	if *req.Count < 1 || *req.Count > 50 {
		return req, paramError("count",
			"%q must be an integer from 1 to 50 (received %d); the search backend returns at most %d results per call.",
			"count", *req.Count, bohrium.SciXSearchMaxResults)
	}
	if req.Localization != "" && net.ParseIP(req.Localization) == nil {
		return req, paramError("localization",
			`%q must be an IPv4 or IPv6 address string such as "203.0.113.10", or omitted. It is accepted for compatibility but not forwarded to the search backend.`, "localization")
	}
	if req.OriQuestion != nil {
		if strings.TrimSpace(*req.OriQuestion) == "" {
			return req, paramError("ori_question",
				"%q must be a non-empty string when provided, or null/omitted.", "ori_question")
		}
		if n := utf8.RuneCountInString(*req.OriQuestion); n > 128 {
			return req, paramError("ori_question",
				"%q must be at most 128 Unicode characters (received %d), or null/omitted.", "ori_question", n)
		}
	}
	return req, nil
}

func sanitizeFetchInput(raw string) string {
	u, err := url.Parse(redactURLString(raw))
	if err != nil {
		return "[invalid-url]"
	}
	u.Fragment = ""
	u.RawFragment = ""
	return u.String()
}

func validateDeepSeekFetchRequest(req deepSeekFetchRequest) (deepSeekFetchRequest, error) {
	if strings.TrimSpace(req.URL) == "" {
		return req, invalidRequest("missing_required_parameter", "url",
			`"url" is required: an absolute http:// or https:// URL with a host, 1-8192 characters, without username/password.`)
	}
	if n := utf8.RuneCountInString(req.URL); n < 1 || n > 8192 {
		return req, paramError("url",
			"%q must be 1-8192 characters (received %d).", "url", n)
	}
	u, err := url.Parse(req.URL)
	if err != nil || u == nil || !u.IsAbs() || (!strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https")) || u.Host == "" || u.Hostname() == "" || u.User != nil {
		return req, paramError("url",
			`%q must be one absolute http:// or https:// URL with a host, 1-8192 characters, and no username/password (for example "https://example.org/article").`, "url")
	}
	return req, nil
}

func (g *Gateway) handleDeepSeekSearch(w http.ResponseWriter, r *http.Request) {
	var input deepSeekSearchRequest
	raw, err := readToolJSONBody(r)
	if err != nil {
		g.fail(w, r.Context(), deepSeekRequestBodyError(err), failOptions{})
		return
	}
	if sc := scopeFrom(r.Context()); sc != nil {
		sc.rememberInbound(r, raw)
	}
	if err := decodeEndpointJSON(raw, &input, "/v1/tools/search", searchAcceptedParameters); err != nil {
		g.fail(w, r.Context(), normalizeRequestError(err), failOptions{})
		return
	}
	if err := rejectNullJSONFields(raw, "count", "need_content", "localization"); err != nil {
		g.fail(w, r.Context(), normalizeRequestError(err), failOptions{})
		return
	}
	if !jsonFieldPresent(raw, "query") {
		g.fail(w, r.Context(), normalizeRequestError(invalidRequest("missing_required_parameter", "query",
			`"query" is required: a search string of 1-128 Unicode characters; operators site:, -site:, "phrase", lang:, after: and before: are supported.`)), failOptions{})
		return
	}
	input, err = validateDeepSeekSearchRequest(input)
	if err != nil {
		g.fail(w, r.Context(), normalizeRequestError(err), failOptions{})
		return
	}
	count := *input.Count
	nativeReq, adaptErr := bohrium.AdaptSciXSearchCount(bohrium.SciXSearchRequest{
		Query: input.Query, Type: "web", Location: "cn",
	}, count)
	if adaptErr != nil {
		g.fail(w, r.Context(), newGatewayError("search_invalid_request").WithDetail(adaptErr.Error()), failOptions{})
		return
	}
	question := input.Query
	if input.OriQuestion != nil {
		question = *input.OriQuestion
	}
	if sc := scopeFrom(r.Context()); sc != nil {
		if payload, err := json.Marshal(struct {
			Query      string `json:"query"`
			Location   string `json:"location"`
			Site       string `json:"site,omitempty"`
			Recency    string `json:"recency,omitempty"`
			NumResults int    `json:"numResults"`
		}{nativeReq.Query, nativeReq.Location, nativeReq.Site, nativeReq.Recency, nativeReq.Limit}); err == nil {
			sc.rememberUpstreamRequest("/scix/search/web_search", payload, "", "")
		}
	}
	g.serveNativeService(w, r, nativeServiceCall{
		Model: "web-search", Question: question, Purpose: "web_search", UpstreamAPI: "search",
		Timeout: 180 * time.Second,
		Invoke: func(ctx context.Context, cli *bohrium.Client, execution, trace string) (*http.Response, error) {
			result, err := cli.DoSciXSearch(ctx, nativeReq, execution, trace)
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				status, code := http.StatusBadGateway, "search_failed"
				var upstream *bohrium.SciXSearchError
				if errors.As(err, &upstream) {
					status, code = upstream.StatusCode, upstream.Code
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
			out := deepSeekSearchResponse{Results: make([]deepSeekSearchResult, 0, len(result.Sources))}
			for _, source := range result.Sources {
				out.Results = append(out.Results, deepSeekResultFromSource(source))
			}
			if input.NeedContent {
				hydrateSearchContent(ctx, g.mgr.WebHTTPClient(), out.Results)
			}
			body, err := json.Marshal(out)
			if err != nil {
				return nil, err
			}
			return nativeSearchResponse(http.StatusOK, body, result), nil
		},
		Decode: func(body []byte) ([]byte, UsageMetrics, error) {
			if !json.Valid(body) {
				return nil, UsageMetrics{}, fmt.Errorf("invalid search response")
			}
			return body, UsageMetrics{}, nil
		},
	})
}

func nativeSearchResponse(status int, body []byte, result *bohrium.SciXSearchResult) *http.Response {
	header := make(http.Header)
	if result != nil {
		header.Set("X-Request-Id", result.RequestID)
		if n := len(result.ServiceCallIDs); n > 0 {
			header.Set("X-Service-Call-Id", result.ServiceCallIDs[n-1])
		}
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(bytes.NewReader(body))}
}

func deepSeekResultFromSource(source bohrium.SciXSearchSource) deepSeekSearchResult {
	snippet := truncateRunes(strings.TrimSpace(source.Excerpt), 200)
	summary := truncateRunes(strings.TrimSpace(source.Abstract), 800)
	if summary == "" {
		summary = truncateRunes(strings.TrimSpace(source.Excerpt), 800)
	}
	var siteName, siteIcon, date *string
	if parsed, err := url.Parse(source.URL); err == nil && parsed.Hostname() != "" {
		host := strings.TrimPrefix(strings.ToLower(parsed.Hostname()), "www.")
		siteName = &host
	}
	if icon := strings.TrimSpace(source.Favicon); icon != "" {
		siteIcon = &icon
	}
	if published := parseSearchDate(source.PublicationDate); published != "" {
		date = &published
	}
	return deepSeekSearchResult{
		RerankScore: 0, Title: source.Title, URL: source.URL, Snippet: snippet,
		Summary: summary, Content: "", SiteName: siteName, SiteIcon: siteIcon,
		Date: date, Authority: -1,
	}
}

func hydrateSearchContent(ctx context.Context, client webPageFetcher, results []deepSeekSearchResult) {
	if client == nil || len(results) == 0 {
		return
	}
	jobs := make(chan int)
	var wg sync.WaitGroup
	workers := 5
	if len(results) < workers {
		workers = len(results)
	}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for index := range jobs {
				fetchCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
				page, _, err := fetchWebPage(fetchCtx, client, results[index].URL)
				cancel()
				if err == nil {
					results[index].Content = truncateRunes(page.Content, 256*1024)
				}
			}
		}()
	}
	for i := range results {
		select {
		case jobs <- i:
		case <-ctx.Done():
			close(jobs)
			wg.Wait()
			return
		}
	}
	close(jobs)
	wg.Wait()
}

func parseSearchDate(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02"} {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return parsed.UTC().Format(time.RFC3339)
		}
	}
	return ""
}

// webPageFetchFunc is the fetch implementation the endpoint uses. It is a
// package variable so tests can exercise a slow page load without reaching the
// network; production code never reassigns it.
var webPageFetchFunc = fetchWebPage

func (g *Gateway) handleDeepSeekFetch(w http.ResponseWriter, r *http.Request) {
	var input deepSeekFetchRequest
	raw, err := readToolJSONBody(r)
	if err != nil {
		g.fail(w, r.Context(), deepSeekRequestBodyError(err), failOptions{})
		return
	}
	if sc := scopeFrom(r.Context()); sc != nil {
		sc.rememberInbound(r, raw)
	}
	if err := decodeEndpointJSON(raw, &input, "/v1/tools/fetch", fetchAcceptedParameters); err != nil {
		g.fail(w, r.Context(), normalizeRequestError(err), failOptions{})
		return
	}
	input, err = validateDeepSeekFetchRequest(input)
	if err != nil {
		g.fail(w, r.Context(), normalizeRequestError(err), failOptions{})
		return
	}
	const model = "web-fetch"
	ctx := r.Context()
	if !keyAllowsModel(ctx, model) {
		g.fail(w, ctx, newGatewayError("model_not_allowed").WithMessage(rejectModelNotAllowed(model).Error()), failOptions{})
		return
	}
	if g.cfg == nil || !g.cfg.Get().Gateway.IsModelEnabled(model, true) {
		g.fail(w, ctx, newGatewayError("model_disabled").WithMessage("The requested service model is disabled."), failOptions{})
		return
	}
	if g.mgr == nil || g.mgr.WebHTTPClient() == nil {
		g.fail(w, ctx, newGatewayError("internal_error").WithDetail("web fetch transport unavailable"), failOptions{})
		return
	}
	safeURL := sanitizeFetchInput(input.URL)
	if sc := scopeFrom(ctx); sc != nil {
		sc.setUpstream("tools/fetch", model)
		// Keep the outbound fetch payload aligned with the desktop tool schema.
		if payload, err := json.Marshal(struct {
			URLs []string `json:"urls"`
		}{[]string{input.URL}}); err == nil {
			sc.rememberUpstreamRequest("web_fetch", payload, "", "")
		}
		sc.setTelemetry(reqTelemetry{
			RequestedModel: model,
			SessionHash:    ComputeSessionHash(apiKeyScopeFromCtx(ctx)+":deepseek:fetch", r.Header.Get("x-session-id"), "", "", RandomID("seed_")),
			ClientIP:       extractClientIP(r), UserAgent: strings.TrimSpace(r.Header.Get("User-Agent")),
			InputText: safeURL, PreflightMode: "not_applicable",
		})
	}
	fetchCtx, cancel := context.WithTimeout(ctx, webFetchTimeout)
	defer cancel()
	// A page fetch sends nothing until the whole document is parsed, so the
	// caller and every intermediary would see a silent connection; keep it alive
	// exactly as the image and search paths do.
	preKA := startPreHeaderKeepalive(fetchCtx, w, false, "", g.preHeaderKeepaliveDelay(), g.keepaliveInterval())
	// A recovered panic in the fetch must not leave the keepalive writing while
	// the recovery handler writes its own response.
	defer preKA.Stop()
	page, status, err := webPageFetchFunc(fetchCtx, g.mgr.WebHTTPClient(), input.URL)
	headersCommitted := preKA.Stop()
	if headersCommitted {
		if sc := scopeFrom(ctx); sc != nil {
			sc.markKeepaliveCommitted()
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			g.fail(w, ctx, newGatewayError("client_disconnected").WithDetail(ctx.Err().Error()), failOptions{Format: nativeFailureFormat(ctx, headersCommitted)})
			return
		}
		var httpErr *webFetchHTTPError
		if errors.As(err, &httpErr) {
			response := &http.Response{StatusCode: httpErr.Status, Header: httpErr.Header}
			if sc := scopeFrom(ctx); sc != nil {
				sc.captureUpstreamResponse(response, httpErr.Body)
			}
			if !headersCommitted {
				copyNativeResponseHeaders(w, httpErr.Header)
			}
			g.fail(w, ctx, classifyWebFetchHTTPError(httpErr), failOptions{Format: nativeFailureFormat(ctx, headersCommitted)})
			return
		}
		if errors.Is(err, context.DeadlineExceeded) {
			g.fail(w, ctx, newGatewayError("upstream_timeout").WithDetail(err.Error()), failOptions{Format: nativeFailureFormat(ctx, headersCommitted)})
			return
		}
		var fetchErr *GatewayError
		switch webfetch.ErrorKindOf(err) {
		case webfetch.ErrorBlockedURL:
			fetchErr = newGatewayError("search_invalid_request").WithParam("url").WithDetail(err.Error())
		case webfetch.ErrorUnsupportedType, webfetch.ErrorSizeLimit, webfetch.ErrorParse, webfetch.ErrorRedirect, webfetch.ErrorRedirectLimit:
			fetchErr = newGatewayError("invalid_upstream_response").WithDetail(err.Error())
		default:
			fetchErr = classifyTransportError(err)
		}
		g.fail(w, ctx, fetchErr, failOptions{Format: nativeFailureFormat(ctx, headersCommitted)})
		return
	}
	body, err := json.Marshal(page)
	if err != nil {
		g.fail(w, ctx, newGatewayError("marshal_error").WithDetail(err.Error()), failOptions{Format: nativeFailureFormat(ctx, headersCommitted)})
		return
	}
	keyID, keyName := apiKeyIdentityFromCtx(ctx)
	tel := reqTelemetry{RequestedModel: model, ClientIP: extractClientIP(r), UserAgent: strings.TrimSpace(r.Header.Get("User-Agent")), InputText: safeURL, PreflightMode: "not_applicable"}
	if sc := scopeFrom(ctx); sc != nil {
		tel = sc.tel
	}
	g.record(scopeFrom(ctx), buildLogEntry(keyID, keyName, "/v1/tools/fetch", "tools/fetch", model, nil, false, status, requestStart(ctx), 0, UsageMetrics{}, "", tel))
	if headersCommitted {
		// The keepalive already sent 200 and the JSON content type; the body
		// continues the same document after its leading whitespace.
		_, _ = w.Write(body)
		flushWriter(w)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func classifyWebFetchHTTPError(fetchErr *webFetchHTTPError) *GatewayError {
	if fetchErr == nil {
		return newGatewayError("search_failed")
	}
	upstream := UpstreamFailure{Status: fetchErr.Status, RequestID: safeUpstreamRequestID(fetchErr.Header.Get("x-request-id"))}
	var e *GatewayError
	switch {
	case fetchErr.Status == http.StatusNotFound || fetchErr.Status == http.StatusGone:
		e = newGatewayError("not_found")
	case fetchErr.Status == http.StatusRequestTimeout || fetchErr.Status == http.StatusGatewayTimeout:
		e = newGatewayError("upstream_timeout")
	case fetchErr.Status == http.StatusTooManyRequests:
		e = newGatewayError("upstream_rate_limited")
	case fetchErr.Status >= 500 && fetchErr.Status <= 599:
		e = newGatewayError("upstream_error")
	default:
		// A target page's 401/402/403/other 4xx is not an API-key, account,
		// model, or billing failure for this gateway. Keep it as a generic
		// fetch-service error while retaining its status for diagnostics.
		e = newGatewayError("search_failed")
	}
	if e.Upstream == nil {
		e.WithUpstream(upstream)
	}
	return e
}

type requestBodyReadError struct{ err error }

func (e *requestBodyReadError) Error() string { return e.err.Error() }
func (e *requestBodyReadError) Unwrap() error { return e.err }

func deepSeekRequestBodyError(err error) *GatewayError {
	var readErr *requestBodyReadError
	if errors.As(err, &readErr) {
		return newGatewayError("read_error").WithDetail(readErr.Error())
	}
	var validation *requestValidationError
	if errors.As(err, &validation) {
		e := newGatewayError(validation.code).WithDetail(validation.msg)
		if validation.msg != "" {
			e.WithMessage(validation.msg)
		}
		return e.WithParam(validation.param)
	}
	return newGatewayError("invalid_json").WithDetail(err.Error())
}

func truncateRunes(value string, max int) string {
	if max <= 0 {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= max {
		return value
	}
	return string(runes[:max])
}

// readToolJSONBody reads the bounded body of a tool endpoint; decoding and
// per-field reporting happen in decodeEndpointJSON.
func readToolJSONBody(r *http.Request) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
	if err != nil {
		return nil, &requestBodyReadError{err: err}
	}
	if len(raw) > maxRequestBodyBytes {
		return nil, &requestValidationError{code: "payload_too_large", msg: "Request payload exceeds 32 MiB limit."}
	}
	return raw, nil
}

func requestStart(ctx context.Context) time.Time {
	if sc := scopeFrom(ctx); sc != nil && !sc.start.IsZero() {
		return sc.start
	}
	return time.Now()
}

type webFetchHTTPError struct {
	Status int
	Header http.Header
	Body   []byte
}

func (e *webFetchHTTPError) Error() string {
	return fmt.Sprintf("web page fetch returned HTTP %d", e.Status)
}

func fetchWebPage(ctx context.Context, client webPageFetcher, rawURL string) (deepSeekFetchResponse, int, error) {
	page, err := webfetch.Fetch(ctx, client, rawURL)
	if err == nil {
		return deepSeekFetchResponse{Title: page.Title, Content: page.Content}, http.StatusOK, nil
	}
	var fetchErr *webfetch.FetchError
	if errors.As(err, &fetchErr) && fetchErr.Kind == webfetch.ErrorHTTPStatus && fetchErr.StatusCode != 0 {
		return deepSeekFetchResponse{}, fetchErr.StatusCode, &webFetchHTTPError{
			Status: fetchErr.StatusCode,
			Header: fetchErr.Headers,
			Body:   fetchErr.Body,
		}
	}
	return deepSeekFetchResponse{}, 0, err
}

type webPageFetcher interface {
	DoPublicURL(*http.Request) (*http.Response, error)
}
