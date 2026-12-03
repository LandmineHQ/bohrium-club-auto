package bohrium

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// SciXSearchMaxResults is the desktop search tool's supported result limit.
const SciXSearchMaxResults = 10

// SciXSearchRequest is the small, supported subset of the desktop web_search
// and paper_search tools. Location is cn/global for web and en/zh for paper.
// No caller-supplied upstream URL, provider path, or credential is accepted.
type SciXSearchRequest struct {
	Query    string `json:"query"`
	Location string `json:"location,omitempty"`
	Type     string `json:"type,omitempty"`
	Limit    int    `json:"limit,omitempty"`
	Site     string `json:"site,omitempty"`
	Recency  string `json:"recency,omitempty"`
}

// SciXSearchPaper identifies a paper in Bohrium's literature index.
type SciXSearchPaper struct {
	PaperID         string `json:"paperId"`
	PublicationID   int64  `json:"publicationId,omitempty"`
	SEOTitle        string `json:"seoTitle,omitempty"`
	JournalLanguage string `json:"journalLanguage"`
}

// SciXSearchSource mirrors the desktop tool's sources schema. Missing metadata
// stays absent; neither URLs nor publication information are invented.
type SciXSearchSource struct {
	URL             string           `json:"url"`
	Title           string           `json:"title,omitempty"`
	PublicationDate string           `json:"publicationDate,omitempty"`
	Authors         []string         `json:"authors,omitempty"`
	Journal         string           `json:"journal,omitempty"`
	DOI             string           `json:"doi,omitempty"`
	Abstract        string           `json:"abstract,omitempty"`
	Excerpt         string           `json:"excerpt,omitempty"`
	Favicon         string           `json:"favicon,omitempty"`
	Paper           *SciXSearchPaper `json:"paper,omitempty"`
}

// SciXSearchResult retains every observed service call ID, including failed
// provider attempts. They can be billed in the same root run; they are not token
// usage or final photon amounts. The caller owns root-run settlement.
type SciXSearchResult struct {
	Sources        []SciXSearchSource `json:"sources"`
	Service        string             `json:"service"`
	RequestID      string             `json:"request_id,omitempty"`
	ServiceCallIDs []string           `json:"service_call_ids,omitempty"`
}

// SciXSearchError describes either a local argument error or an upstream search
// failure. Terminal gateway admission errors must not trigger provider fallback.
type SciXSearchError struct {
	StatusCode     int
	Code           string
	Message        string
	Retryable      bool
	RetryAfter     string
	Terminal       bool
	ServiceCallIDs []string
}

func (e *SciXSearchError) Error() string { return e.Message }

func (e *SciXSearchError) Is(target error) bool {
	return target == ErrSciXUnauthorized && e.StatusCode == http.StatusUnauthorized
}

// AdaptSciXSearchCount accepts an external result count of 1–50 and maps it to
// the desktop limit. The desktop search contract exposes no pagination, so
// larger counts may return fewer results rather than sending unproven fields.
// All other supported desktop search options are preserved and validated.
func AdaptSciXSearchCount(req SciXSearchRequest, count int) (SciXSearchRequest, error) {
	if count < 1 || count > 50 {
		return req, &SciXSearchError{StatusCode: http.StatusBadRequest, Code: "search_invalid_request", Message: "count must be an integer between 1 and 50", Terminal: true}
	}
	req.Limit = count
	if req.Limit > SciXSearchMaxResults {
		req.Limit = SciXSearchMaxResults
	}
	return ValidateSciXSearchRequest(req)
}

// ValidateSciXSearchRequest applies the desktop tool's supported input contract.
// The returned copy contains normalized type, location, and result count.
func ValidateSciXSearchRequest(req SciXSearchRequest) (SciXSearchRequest, error) {
	req.Query = strings.TrimSpace(req.Query)
	req.Type = strings.ToLower(strings.TrimSpace(req.Type))
	req.Location = strings.ToLower(strings.TrimSpace(req.Location))
	req.Site = strings.ToLower(strings.TrimSpace(req.Site))
	if req.Type == "" {
		req.Type = "web"
	}
	if req.Limit == 0 {
		req.Limit = 5
	}
	invalid := func(message string) (SciXSearchRequest, error) {
		return req, &SciXSearchError{StatusCode: http.StatusBadRequest, Code: "search_invalid_request", Message: message, Terminal: true}
	}
	if req.Query == "" {
		return invalid("query must be non-empty")
	}
	if req.Limit < 1 || req.Limit > SciXSearchMaxResults {
		return invalid("limit must be an integer between 1 and 10")
	}
	switch req.Type {
	case "web":
		if utf8.RuneCountInString(req.Query) > 200 {
			return invalid("web search query must not exceed 200 characters")
		}
		if req.Location == "" {
			req.Location = "cn"
		}
		if req.Location != "cn" && req.Location != "global" {
			return invalid("web search location must be cn or global")
		}
		if req.Recency == "" {
			req.Recency = "noLimit"
		}
		switch req.Recency {
		case "oneDay", "oneWeek", "oneMonth", "oneYear", "noLimit":
		default:
			return invalid("recency must be oneDay, oneWeek, oneMonth, oneYear or noLimit")
		}
		if req.Site != "" {
			u, err := url.Parse("https://" + req.Site)
			if err != nil || u.Host != req.Site || u.Hostname() == "" || u.User != nil || strings.Contains(req.Site, ":") || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
				return invalid("site must be a bare domain name")
			}
		}
	case "paper":
		if req.Site != "" || req.Recency != "" {
			return invalid("site and recency are only supported for web search")
		}
		if req.Location == "" {
			req.Location = "en"
		}
		if req.Location != "en" && req.Location != "zh" {
			return invalid("paper search location must be en or zh")
		}
	default:
		return invalid("search type must be web or paper")
	}
	return req, nil
}

type sciXSearchAttempt struct {
	service string
	path    string
	body    map[string]any
	timeout time.Duration
}

// DoSciXSearch executes Bohrium desktop web and paper search using fixed
// provider routes and fallback order with the five-field service execution header.
func (c *Client) DoSciXSearch(ctx context.Context, input SciXSearchRequest, executionHeader, _ string) (*SciXSearchResult, error) {
	req, err := ValidateSciXSearchRequest(input)
	if err != nil {
		return nil, err
	}
	if c == nil || c.http == nil || c.store == nil {
		return nil, fmt.Errorf("bohrium client is not initialized")
	}
	if strings.TrimSpace(c.store.GetAuth().Token) == "" {
		return nil, ErrBohriumNotLoggedIn
	}
	serviceHeader, err := sciXSearchServiceHeader(executionHeader)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()
	out := &SciXSearchResult{Sources: make([]SciXSearchSource, 0)}
	var lastErr error
	for _, attempt := range sciXSearchAttempts(req) {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		providerCtx, stopProvider := context.WithTimeout(ctx, attempt.timeout)
		payload, requestID, callIDs, sendErr := c.sendSciXSearch(providerCtx, attempt, serviceHeader)
		stopProvider()
		out.ServiceCallIDs = appendSearchCallIDs(out.ServiceCallIDs, callIDs...)
		out.RequestID = requestID
		if sendErr == nil {
			out.Sources, sendErr = sciXSearchSources(attempt.service, payload, req)
			if sendErr == nil {
				out.Service = attempt.service
				return out, nil
			}
		}
		lastErr = sendErr
		var upstreamErr *SciXSearchError
		if errors.As(sendErr, &upstreamErr) && upstreamErr.Terminal {
			upstreamErr.ServiceCallIDs = append([]string(nil), out.ServiceCallIDs...)
			return out, upstreamErr
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("search could not be completed")
	}
	var upstreamErr *SciXSearchError
	if errors.As(lastErr, &upstreamErr) {
		upstreamErr.ServiceCallIDs = append([]string(nil), out.ServiceCallIDs...)
	}
	return out, lastErr
}

func sciXSearchAttempts(req SciXSearchRequest) []sciXSearchAttempt {
	if req.Type == "paper" {
		path := "/rag/pass/keyword"
		body := map[string]any{"words": []string{req.Query}, "question": req.Query, "pageSize": req.Limit, "rerank": 1, "type": 5, "unPublicationIds": []int{2000000}}
		if req.Location == "zh" {
			path = "/articlerag/pass/keyword"
			body["type"], body["classify"] = 3, 0
			delete(body, "unPublicationIds")
		}
		attempts := []sciXSearchAttempt{{"bohrium", path, body, 60 * time.Second}}
		if req.Location == "en" {
			attempts = append(attempts, sciXSearchAttempt{"exa", "/search", map[string]any{"query": req.Query, "type": "auto", "category": "publication", "numResults": req.Limit, "contents": map[string]any{"highlights": true}}, 45 * time.Second})
		}
		return attempts
	}
	attempts := make([]sciXSearchAttempt, 0, 2)
	if req.Location == "cn" {
		attempts = append(attempts, sciXSearchAttempt{"glm", "/api/paas/v4/web_search", map[string]any{"search_query": req.Query, "search_engine": "search_pro_sogou", "search_intent": false, "content_size": "medium", "count": 10, "search_recency_filter": req.Recency}, 75 * time.Second})
	}
	if len(attempts) > 0 && req.Site != "" {
		attempts[0].body["search_domain_filter"] = req.Site
	}
	query := req.Query
	if req.Site != "" {
		query = "(" + req.Query + ") site:" + req.Site
	}
	body := map[string]any{"q": query, "num": req.Limit}
	if period := map[string]string{"oneDay": "d", "oneWeek": "w", "oneMonth": "m", "oneYear": "y"}[req.Recency]; period != "" {
		body["tbs"] = "qdr:" + period
	}
	if req.Location == "cn" {
		body["gl"], body["hl"] = "cn", "zh-cn"
	}
	return append(attempts, sciXSearchAttempt{"serper", "/search", body, 20 * time.Second})
}

func sciXSearchServiceHeader(executionHeader string) (string, error) {
	p, ok := ParseSciXExecutionHeader(executionHeader)
	if !ok || !isCanonicalUUID(p.RootSessionID) || !isCanonicalUUID(p.SessionID) || !isCanonicalUUID(p.RootRunID) || !isCanonicalUUID(p.RunID) {
		return "", &SciXSearchError{StatusCode: http.StatusBadRequest, Code: "service_context_required", Message: "search requires a valid execution context", Terminal: true}
	}
	callID := strings.TrimSpace(p.ToolCallID)
	if callID == "" {
		callID = strings.TrimSpace(p.CallID)
	}
	if callID == "" {
		return "", &SciXSearchError{StatusCode: http.StatusBadRequest, Code: "service_context_required", Message: "search requires a service call identifier", Terminal: true}
	}
	raw, _ := json.Marshal(map[string]string{"rootSessionId": p.RootSessionID, "sessionId": p.SessionID, "rootRunId": p.RootRunID, "runId": p.RunID, "toolCallId": callID})
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func (c *Client) sendSciXSearch(ctx context.Context, attempt sciXSearchAttempt, serviceHeader string) (map[string]any, string, []string, error) {
	body, err := json.Marshal(attempt.body)
	if err != nil {
		return nil, "", nil, err
	}
	// Both service and path come exclusively from sciXSearchAttempts above.
	target := strings.TrimRight(c.endpoints.WWWBase, "/") + "/bohrapi/v1/sigma-search/api/v1/scix/search/" + attempt.service + attempt.path
	ids := make([]string, 0)
	requestID := ""
	var lastErr error
	for number := 1; number <= 3; number++ {
		if err := ctx.Err(); err != nil {
			return nil, requestID, ids, err
		}
		attemptTimeout := 15 * time.Second
		if attempt.service == "glm" {
			attemptTimeout = 70 * time.Second
		}
		tryCtx, stopTry := context.WithTimeout(ctx, attemptTimeout)
		do := func(token string) (*http.Response, error) {
			r, err := http.NewRequestWithContext(tryCtx, http.MethodPost, target, bytes.NewReader(body))
			if err != nil {
				return nil, err
			}
			r.Header.Set("Authorization", "Bearer "+token)
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Accept", "application/json")
			r.Header.Set("x-scix-service-execution", serviceHeader)
			return c.http.DoNativeStreamNoRedirect(r)
		}
		token := strings.TrimSpace(c.store.GetAuth().Token)
		if token == "" {
			stopTry()
			return nil, requestID, ids, ErrBohriumNotLoggedIn
		}
		resp, sendErr := do(token)
		if sendErr == nil && resp.StatusCode == http.StatusUnauthorized && resp.Header.Get("x-search-upstream") != "1" {
			ids = appendSearchCallIDs(ids, resp.Header.Get("x-service-call-id"))
			if refreshed, refreshErr := c.RefreshToken(ctx, "system"); refreshErr == nil && refreshed.Token != "" && refreshed.Token != token {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				_ = resp.Body.Close()
				resp, sendErr = do(refreshed.Token)
			}
		}
		if sendErr != nil {
			stopTry()
			lastErr = &SciXSearchError{StatusCode: http.StatusBadGateway, Code: "search_upstream_error", Message: "search upstream request failed", Retryable: true}
			if ctx.Err() != nil {
				return nil, requestID, ids, ctx.Err()
			}
		} else {
			requestID = resp.Header.Get("x-request-id")
			ids = appendSearchCallIDs(ids, resp.Header.Get("x-service-call-id"))
			raw, readErr := io.ReadAll(io.LimitReader(resp.Body, (8<<20)+1))
			_ = resp.Body.Close()
			stopTry()
			if readErr != nil {
				lastErr = &SciXSearchError{StatusCode: http.StatusBadGateway, Code: "search_invalid_response", Message: "search response could not be read", Retryable: true}
			} else if len(raw) > 8<<20 {
				return nil, requestID, ids, &SciXSearchError{StatusCode: http.StatusBadGateway, Code: "search_invalid_response", Message: "search response exceeded the size limit"}
			} else {
				var payload map[string]any
				if json.Unmarshal(raw, &payload) != nil || payload == nil {
					if resp.StatusCode < 200 || resp.StatusCode >= 300 {
						e := sciXSearchHTTPError(resp, nil)
						lastErr = e
						if e.Terminal || !e.Retryable {
							return nil, requestID, ids, e
						}
					} else {
						lastErr = &SciXSearchError{StatusCode: http.StatusBadGateway, Code: "search_invalid_response", Message: "search returned invalid JSON"}
					}
				} else if resp.StatusCode >= 200 && resp.StatusCode < 300 {
					return payload, requestID, ids, nil
				} else {
					e := sciXSearchHTTPError(resp, payload)
					lastErr = e
					if e.Terminal || !e.Retryable {
						return nil, requestID, ids, e
					}
					if number < 3 {
						if err := waitSciXSearchRetry(ctx, number, resp.Header.Get("Retry-After")); err != nil {
							return nil, requestID, ids, err
						}
						continue
					}
				}
			}
		}
		var e *SciXSearchError
		if !errors.As(lastErr, &e) || !e.Retryable || number == 3 {
			return nil, requestID, ids, lastErr
		}
		if err := waitSciXSearchRetry(ctx, number, e.RetryAfter); err != nil {
			return nil, requestID, ids, err
		}
	}
	return nil, requestID, ids, lastErr
}

func sciXSearchHTTPError(resp *http.Response, payload map[string]any) *SciXSearchError {
	detail, _ := payload["error"].(map[string]any)
	code := searchFirstText(detail, "code")
	if code == "" && detail["code"] != nil {
		code = fmt.Sprint(detail["code"])
	}
	if code == "" {
		code = "search_upstream_error"
	}
	retryable := resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 && resp.StatusCode <= 599
	explicitNoRetry := detail["retryable"] == false
	if explicitNoRetry || code == "1113" {
		retryable = false
	}
	terminal := resp.Header.Get("x-search-upstream") != "1" && (resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode == 402 || explicitNoRetry || code == "search_invalid_request" || code == "service_context_required")
	return &SciXSearchError{StatusCode: resp.StatusCode, Code: code, Message: fmt.Sprintf("search request failed (HTTP %d, %s)", resp.StatusCode, code), Retryable: retryable && !terminal, RetryAfter: resp.Header.Get("Retry-After"), Terminal: terminal}
}

func waitSciXSearchRetry(ctx context.Context, attempt int, retryAfter string) error {
	delay := 500 * time.Millisecond * time.Duration(1<<(attempt-1))
	if seconds, err := strconv.ParseFloat(retryAfter, 64); err == nil && seconds >= 0 {
		if d := time.Duration(seconds * float64(time.Second)); d > delay {
			delay = d
		}
	} else if date, err := http.ParseTime(retryAfter); err == nil && time.Until(date) > delay {
		delay = time.Until(date)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
