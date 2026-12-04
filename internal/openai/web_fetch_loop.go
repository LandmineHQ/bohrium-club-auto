package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"bohrium-club-auto/internal/webfetch"
)

const (
	// internalToolMaxURLs is the desktop tool's own batch ceiling.
	internalToolMaxURLs = 100
	// internalToolFetchWorkers bounds how many pages one batch reads at once, so a
	// long list cannot open a hundred sockets to unrelated hosts.
	internalToolFetchWorkers = 5
	// internalToolFetchChars bounds one page in a model-facing tool result. A full
	// article would otherwise consume the context the next round needs, and a batch
	// of a hundred would not fit at all. The standalone /v1/tools/fetch endpoint
	// keeps returning the whole extracted document.
	internalToolFetchChars = 64 * 1024
	// internalToolMaxURLRunes matches the documented per-URL limit.
	internalToolMaxURLRunes = 8192
	// A turn that reads the web is bounded as a whole: the per-call limits above
	// cannot stop a model from issuing several calls, or several rounds of them.
	internalToolMaxFetchCalls  = 8
	internalToolMaxFetchURLs   = 200
	internalToolMaxFetchResult = 256 * 1024
	internalToolFetchDeadline  = 4 * time.Minute
)

// internalFetchBudget bounds the pages one turn reads, across calls and rounds.
// It is a zero value usable budget: the deadline is set on first use.
type internalFetchBudget struct {
	mu       sync.Mutex
	deadline time.Time
	calls    int
	urls     int
	chars    int
}

// admitCall reserves one gateway-executed fetch call and returns the deadline the
// turn's reading must finish by.
func (b *internalFetchBudget) admitCall(now time.Time) (time.Time, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.deadline.IsZero() {
		b.deadline = now.Add(internalToolFetchDeadline)
	}
	if !now.Before(b.deadline) {
		return b.deadline, "this turn has spent its web-reading time; answer from the pages you already have"
	}
	if b.calls >= internalToolMaxFetchCalls {
		return b.deadline, fmt.Sprintf("this turn already read web pages %d times; answer from the pages you already have", b.calls)
	}
	b.calls++
	if b.urls >= internalToolMaxFetchURLs {
		return b.deadline, fmt.Sprintf("this turn already read %d pages; answer from the pages you already have", b.urls)
	}
	return b.deadline, ""
}

// admitURLs reserves as many of the requested URLs as the turn still allows and
// reports how many may be read.
func (b *internalFetchBudget) admitURLs(requested int) (int, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	remaining := internalToolMaxFetchURLs - b.urls
	if remaining <= 0 {
		return 0, fmt.Sprintf("this turn already read %d pages; answer from the pages you already have", b.urls)
	}
	allowed := requested
	if allowed > remaining {
		allowed = remaining
	}
	b.urls += allowed
	return allowed, ""
}

// admitChars reserves room for one page's model-facing text and reports the cap
// that page must respect.
func (b *internalFetchBudget) admitChars() (int, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	remaining := internalToolMaxFetchResult - b.chars
	if remaining <= 0 {
		return 0, "this turn has returned as much page text as it can carry; answer from the pages you already have"
	}
	if remaining > internalToolFetchChars {
		remaining = internalToolFetchChars
	}
	b.chars += remaining
	return remaining, ""
}

// webFetchResult is one page in a model-readable batch result.
type webFetchResult struct {
	URL       string `json:"url"`
	Title     string `json:"title,omitempty"`
	Content   string `json:"content,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
	Note      string `json:"note,omitempty"`
	Error     string `json:"error,omitempty"`
	Message   string `json:"message,omitempty"`
}

// runInternalWebFetch answers one web_fetch call through club-auto's own public
// URL fetcher.
//
// The point of running the call here is that the caller declared a tool it cannot
// execute: the desktop tool it came from reads a page locally and leaves the text
// in a file, which an HTTP client cannot do. Answering in the gateway removes a
// client round trip, and a failure becomes a page-level result the model can route
// around instead of an aborted turn.
func (l *internalToolLoop) runInternalWebFetch(ctx context.Context, call internalToolCall) string {
	urls, err := webFetchArguments(call.arguments)
	if err != nil {
		return internalToolError("invalid_tool_arguments", err.Error())
	}
	if l.fetch == nil && l.fetchPage == nil {
		return internalToolError("fetch_unavailable", "web fetch is not configured on this gateway; answer from the sources you already have")
	}
	deadline, refusal := l.fetchBudget.admitCall(time.Now())
	if refusal != "" {
		return internalToolError("fetch_budget_exhausted", refusal)
	}
	allowed, refusal := l.fetchBudget.admitURLs(len(urls))
	if allowed == 0 {
		return internalToolError("fetch_budget_exhausted", refusal)
	}
	deferred := urls[allowed:]
	urls = urls[:allowed]
	if !deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}

	results := make([]webFetchResult, 0, len(urls)+len(deferred))
	pages := make([]webFetchResult, len(urls))
	jobs := make(chan int)
	var wg sync.WaitGroup
	workers := internalToolFetchWorkers
	if len(urls) < workers {
		workers = len(urls)
	}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for index := range jobs {
				pages[index] = l.fetchOne(ctx, urls[index])
			}
		}()
	}
	cancelled := false
	for i := range urls {
		select {
		case jobs <- i:
		case <-ctx.Done():
			close(jobs)
			wg.Wait()
			cancelled = true
		}
		if cancelled {
			break
		}
	}
	if !cancelled {
		close(jobs)
		wg.Wait()
	}
	for j := range pages {
		if pages[j].URL == "" {
			pages[j] = webFetchResult{URL: urls[j], Error: "cancelled", Message: "the fetch was cancelled"}
		}
	}
	results = append(results, pages...)
	for _, rawURL := range deferred {
		results = append(results, webFetchResult{
			URL:     rawURL,
			Error:   "fetch_budget_exhausted",
			Message: refusal,
		})
	}
	return marshalWebFetchResults(results, cancelled)
}

// fetchOne reads one page and converts its outcome into a model-readable entry.
func (l *internalToolLoop) fetchOne(ctx context.Context, rawURL string) webFetchResult {
	fetchCtx, cancel := context.WithTimeout(ctx, webFetchTimeout)
	defer cancel()
	page, _, err := l.fetchPageFor()(fetchCtx, l.fetch, rawURL)
	if err != nil {
		if ctx.Err() != nil {
			return webFetchResult{URL: rawURL, Error: "cancelled", Message: "the fetch was cancelled"}
		}
		// Detail stays in the server log. The model receives the registered code
		// and its fixed sentence, which cannot carry a host, address, or body.
		classified := fetchErrorFor(err)
		if webfetch.ErrorKindOf(err) == webfetch.ErrorBlockedURL {
			// The model chose this target, so a blocked address is a page-level
			// failure with the tool's own vocabulary, not a caller-side rejection.
			classified = newGatewayError("fetch_blocked_url").WithDetail(err.Error())
		}
		log.Printf("[fetch] internal web fetch failed: %v", err)
		return webFetchResult{URL: rawURL, Error: classified.Code, Message: classified.Message}
	}
	limit, refusal := l.fetchBudget.admitChars()
	if limit == 0 {
		return webFetchResult{URL: rawURL, Error: "fetch_budget_exhausted", Message: refusal}
	}
	content, truncated := truncateRunesFlag(page.Content, limit)
	result := webFetchResult{URL: rawURL, Title: strings.TrimSpace(page.Title), Content: content, Truncated: truncated}
	if truncated {
		result.Note = fmt.Sprintf("content truncated to %d characters; read a narrower URL or search inside the page for the remainder", limit)
	}
	return result
}

// fetchPageFor returns the injected reader in tests, or the package-level reader
// the public endpoint also uses, so one seam covers both call paths.
func (l *internalToolLoop) fetchPageFor() func(context.Context, webPageFetcher, string) (deepSeekFetchResponse, int, error) {
	if l.fetchPage != nil {
		return l.fetchPage
	}
	return webPageFetchFunc
}

// webFetchArguments validates a call against the desktop tool's contract: one
// non-empty `urls` array of at most a hundred absolute HTTP(S) URLs without
// credentials, deduplicated in the order the model listed them.
func webFetchArguments(arguments string) ([]string, error) {
	trimmed := strings.TrimSpace(arguments)
	if trimmed == "" {
		trimmed = "{}"
	}
	var args struct {
		URLs json.RawMessage `json:"urls"`
	}
	if err := json.Unmarshal([]byte(trimmed), &args); err != nil {
		return nil, fmt.Errorf(`the call needs a "urls" array of absolute HTTP(S) URLs`)
	}
	if len(args.URLs) == 0 || string(args.URLs) == "null" {
		return nil, fmt.Errorf(`the call needs a "urls" array with at least one absolute HTTP(S) URL`)
	}
	var raw []any
	if err := json.Unmarshal(args.URLs, &raw); err != nil {
		return nil, fmt.Errorf(`"urls" must be an array of absolute HTTP(S) URL strings`)
	}
	if len(raw) > internalToolMaxURLs {
		return nil, fmt.Errorf(`"urls" holds %d entries; pass at most %d URLs per call`, len(raw), internalToolMaxURLs)
	}
	seen := make(map[string]bool, len(raw))
	urls := make([]string, 0, len(raw))
	for _, item := range raw {
		value, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf(`"urls" must contain only strings`)
		}
		value = strings.TrimSpace(value)
		if value == "" {
			return nil, fmt.Errorf(`"urls" must not contain an empty entry`)
		}
		if utf8.RuneCountInString(value) > internalToolMaxURLRunes {
			return nil, fmt.Errorf(`a URL exceeds %d characters; shorten it`, internalToolMaxURLRunes)
		}
		if !isPublicHTTPURL(value) {
			return nil, fmt.Errorf(`each entry of "urls" must be one absolute http:// or https:// URL with a host and no credentials`)
		}
		if seen[value] {
			continue
		}
		seen[value] = true
		urls = append(urls, value)
	}
	if len(urls) == 0 {
		return nil, fmt.Errorf(`the call needs a "urls" array with at least one absolute HTTP(S) URL`)
	}
	return urls, nil
}

// isPublicHTTPURL applies the same shape rule as the public fetch tool before any
// request is made; the address-level policy still runs inside the transport.
func isPublicHTTPURL(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if !strings.EqualFold(parsed.Scheme, "http") && !strings.EqualFold(parsed.Scheme, "https") {
		return false
	}
	return parsed.Host != "" && parsed.Hostname() != "" && parsed.User == nil
}

// marshalWebFetchResults renders the batch. Only a cancelled batch is sorted,
// because unfinished entries are filled in after the workers stop and the order
// no longer reflects the model's list.
func marshalWebFetchResults(results []webFetchResult, cancelled bool) string {
	if cancelled {
		sort.SliceStable(results, func(i, j int) bool { return results[i].URL < results[j].URL })
	}
	body, err := json.Marshal(map[string]any{"results": results})
	if err != nil {
		return internalToolError("fetch_unavailable", "the fetch result could not be read")
	}
	return string(body)
}

// truncateRunesFlag bounds a string and reports whether it was shortened.
func truncateRunesFlag(value string, max int) (string, bool) {
	if max <= 0 {
		return "", value != ""
	}
	if utf8.RuneCountInString(value) <= max {
		return value, false
	}
	runes := []rune(value)
	return string(runes[:max]), true
}
