package openai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"bohrium-club-auto/internal/webfetch"
)

// fetchLoopFixture serves scripted pages so a batch can be exercised without a
// network or the loopback policy.
type fetchLoopFixture struct {
	mu    sync.Mutex
	seen  []string
	pages map[string]deepSeekFetchResponse
	errs  map[string]error
	block func(ctx context.Context)
}

func (f *fetchLoopFixture) read(ctx context.Context, _ webPageFetcher, rawURL string) (deepSeekFetchResponse, int, error) {
	f.mu.Lock()
	f.seen = append(f.seen, rawURL)
	page, ok := f.pages[rawURL]
	err := f.errs[rawURL]
	block := f.block
	f.mu.Unlock()
	if block != nil {
		block(ctx)
		return deepSeekFetchResponse{}, 0, ctx.Err()
	}
	if err != nil {
		return deepSeekFetchResponse{}, 0, err
	}
	if !ok {
		return deepSeekFetchResponse{}, 0, errors.New("unexpected URL")
	}
	return page, http.StatusOK, nil
}

func newFetchLoop(f *fetchLoopFixture) *internalToolLoop {
	return &internalToolLoop{fetch: &fakeWebPageFetcher{}, fetchPage: f.read}
}

func fetchCall(t *testing.T, urls ...string) internalToolCall {
	t.Helper()
	body, err := json.Marshal(map[string]any{"urls": urls})
	if err != nil {
		t.Fatalf("marshal call: %v", err)
	}
	return internalToolCall{callID: "call_fetch_1", name: internalWebFetchTool, arguments: string(body)}
}

func decodeBatch(t *testing.T, raw string) []webFetchResult {
	t.Helper()
	var out struct {
		Results []webFetchResult `json:"results"`
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("decode batch %q: %v", raw, err)
	}
	return out.Results
}

// TestInternalWebFetchReadsEveryURLInOrder covers the batch contract: every unique
// URL is read once and the result keeps the order the model listed.
func TestInternalWebFetchReadsEveryURLInOrder(t *testing.T) {
	fixture := &fetchLoopFixture{
		pages: map[string]deepSeekFetchResponse{
			"https://a.example/one": {Title: "One", Content: "# one"},
			"https://b.example/two": {Title: "Two", Content: "# two"},
		},
	}
	loop := newFetchLoop(fixture)

	raw := loop.runInternalWebFetch(context.Background(), fetchCall(t, "https://a.example/one", "https://b.example/two", "https://a.example/one"))
	results := decodeBatch(t, raw)
	if len(results) != 2 {
		t.Fatalf("results = %d, want 2 (duplicate read once): %s", len(results), raw)
	}
	if results[0].URL != "https://a.example/one" || results[0].Title != "One" || results[0].Content != "# one" {
		t.Fatalf("first result = %+v", results[0])
	}
	if results[1].URL != "https://b.example/two" || results[1].Content != "# two" {
		t.Fatalf("second result = %+v", results[1])
	}
	if len(fixture.seen) != 2 {
		t.Fatalf("reads = %d, want 2: %v", len(fixture.seen), fixture.seen)
	}
}

// TestInternalWebFetchBoundsTheModelFacingContent pins the per-page cap: the
// standalone endpoint keeps the full document, but a tool result must fit in the
// context the next round needs.
func TestInternalWebFetchBoundsTheModelFacingContent(t *testing.T) {
	long := strings.Repeat("x", internalToolFetchChars+10)
	fixture := &fetchLoopFixture{pages: map[string]deepSeekFetchResponse{
		"https://a.example/long": {Title: "Long", Content: long},
	}}
	loop := newFetchLoop(fixture)

	results := decodeBatch(t, loop.runInternalWebFetch(context.Background(), fetchCall(t, "https://a.example/long")))
	if len(results) != 1 {
		t.Fatalf("results = %d, want 1", len(results))
	}
	if !results[0].Truncated {
		t.Fatal("a capped page must be marked truncated")
	}
	if got := len([]rune(results[0].Content)); got != internalToolFetchChars {
		t.Fatalf("content runes = %d, want %d", got, internalToolFetchChars)
	}
	if strings.TrimSpace(results[0].Note) == "" {
		t.Fatal("a truncated page should tell the model how to read the rest")
	}
}

// TestInternalWebFetchRejectsBadArgumentsWithoutNetwork keeps a malformed call
// from opening a socket: the model gets a correction it can act on.
func TestInternalWebFetchRejectsBadArgumentsWithoutNetwork(t *testing.T) {
	cases := []struct {
		name      string
		arguments string
		mentions  string
	}{
		{"missing urls", `{}`, "urls"},
		{"null urls", `{"urls":null}`, "urls"},
		{"empty array", `{"urls":[]}`, "urls"},
		{"non-string entry", `{"urls":[123]}`, "strings"},
		{"empty entry", `{"urls":["  "]}`, "empty"},
		{"relative", `{"urls":["/page"]}`, "http"},
		{"ftp", `{"urls":["ftp://example.org/a"]}`, "http"},
		{"credentials", `{"urls":["https://user:pw@example.org/"]}`, "credentials"},
		{"too many", `{"urls":[` + manyURLs(internalToolMaxURLs+1) + `]}`, "at most"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &fetchLoopFixture{}
			loop := newFetchLoop(fixture)
			raw := loop.runInternalWebFetch(context.Background(), internalToolCall{name: internalWebFetchTool, arguments: tc.arguments})
			var out struct {
				Error   string `json:"error"`
				Message string `json:"message"`
			}
			if err := json.Unmarshal([]byte(raw), &out); err != nil {
				t.Fatalf("decode %q: %v", raw, err)
			}
			if out.Error != "invalid_tool_arguments" {
				t.Fatalf("error = %q, want invalid_tool_arguments (%s)", out.Error, raw)
			}
			if !strings.Contains(strings.ToLower(out.Message), tc.mentions) {
				t.Fatalf("message %q does not mention %q", out.Message, tc.mentions)
			}
			if len(fixture.seen) != 0 {
				t.Fatalf("a rejected call reached the network: %v", fixture.seen)
			}
		})
	}
}

// manyURLs renders a JSON array of distinct URLs.
func manyURLs(n int) string {
	parts := make([]string, 0, n)
	for i := 0; i < n; i++ {
		parts = append(parts, `"https://example.org/page-`+itoa(i)+`"`)
	}
	return strings.Join(parts, ",")
}

func itoa(value int) string {
	if value == 0 {
		return "0"
	}
	var digits []byte
	for value > 0 {
		digits = append([]byte{byte('0' + value%10)}, digits...)
		value /= 10
	}
	return string(digits)
}

// TestInternalWebFetchReportsOnePageFailureWithoutFailingTheBatch keeps a single
// dead link from costing the model every other page.
func TestInternalWebFetchReportsOnePageFailureWithoutFailingTheBatch(t *testing.T) {
	fixture := &fetchLoopFixture{
		pages: map[string]deepSeekFetchResponse{
			"https://ok.example/a": {Title: "A", Content: "alpha"},
		},
		errs: map[string]error{
			"https://gone.example/b": &webfetch.FetchError{Kind: webfetch.ErrorDNS, Err: errors.New("lookup gone.example on 127.0.0.11:53: no such host")},
		},
	}
	loop := newFetchLoop(fixture)

	raw := loop.runInternalWebFetch(context.Background(), fetchCall(t, "https://gone.example/b", "https://ok.example/a"))
	results := decodeBatch(t, raw)
	if len(results) != 2 {
		t.Fatalf("results = %d, want 2: %s", len(results), raw)
	}
	failed := results[0]
	if failed.Error != "fetch_dns_failed" {
		t.Fatalf("failed entry code = %q, want fetch_dns_failed (%s)", failed.Error, raw)
	}
	if strings.Contains(failed.Message, "gone.example") || strings.Contains(failed.Message, "127.0.0.11") || strings.Contains(failed.Message, "lookup") {
		t.Fatalf("the model-facing message leaks transport detail: %q", failed.Message)
	}
	if strings.HasPrefix(failed.Message, "[") {
		t.Fatalf("the model-facing message keeps a provenance prefix: %q", failed.Message)
	}
	if results[1].Content != "alpha" {
		t.Fatalf("the healthy page was lost: %+v", results[1])
	}
}

// TestInternalWebFetchMapsTargetStatus keeps the page's own status visible to the
// model, since a 404 means something different from an unreachable host.
func TestInternalWebFetchMapsTargetStatus(t *testing.T) {
	fixture := &fetchLoopFixture{errs: map[string]error{
		"https://missing.example/page": &webFetchHTTPError{Status: http.StatusNotFound, Header: http.Header{}, Body: []byte("nope")},
	}}
	loop := newFetchLoop(fixture)

	results := decodeBatch(t, loop.runInternalWebFetch(context.Background(), fetchCall(t, "https://missing.example/page")))
	if len(results) != 1 || results[0].Error != "fetch_target_not_found" {
		t.Fatalf("results = %+v, want fetch_target_not_found", results)
	}
	if strings.Contains(results[0].Message, "nope") {
		t.Fatalf("the target body leaked into the tool result: %q", results[0].Message)
	}
}

// TestInternalWebFetchStopsOnCancellation keeps a cancelled turn from starting
// new page reads and tells the model what happened.
func TestInternalWebFetchStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	fixture := &fetchLoopFixture{
		block: func(ctx context.Context) {
			<-ctx.Done()
		},
	}
	loop := newFetchLoop(fixture)
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	raw := loop.runInternalWebFetch(ctx, fetchCall(t, "https://a.example/1", "https://b.example/2", "https://c.example/3"))
	results := decodeBatch(t, raw)
	if len(results) != 3 {
		t.Fatalf("results = %d, want every requested URL accounted for: %s", len(results), raw)
	}
	cancelled := 0
	for _, result := range results {
		if result.Error == "cancelled" {
			cancelled++
			continue
		}
		t.Fatalf("entry after cancellation = %+v", result)
	}
	if cancelled == 0 {
		t.Fatalf("no entry reported the cancellation: %s", raw)
	}
}

// TestInternalWebFetchWithoutTransportIsAToolError keeps a gateway with no web
// transport from pretending the page was empty.
func TestInternalWebFetchWithoutTransportIsAToolError(t *testing.T) {
	loop := &internalToolLoop{}
	raw := loop.runInternalWebFetch(context.Background(), fetchCall(t, "https://a.example/1"))
	if !strings.Contains(raw, "fetch_unavailable") {
		t.Fatalf("result = %q, want fetch_unavailable", raw)
	}
}

// TestInternalLoopDispatchesFetchAndSearch proves one round can carry both
// internal tools and that each call reaches its own executor.
func TestInternalLoopDispatchesFetchAndSearch(t *testing.T) {
	fixture := &fetchLoopFixture{pages: map[string]deepSeekFetchResponse{
		"https://a.example/1": {Title: "A", Content: "alpha"},
	}}
	loop := newFetchLoop(fixture)
	loop.search = func(_ context.Context, call internalToolCall) string {
		return `{"query":"q","results":[]}`
	}

	if got := loop.answer(context.Background(), fetchCall(t, "https://a.example/1")); !strings.Contains(got, "alpha") {
		t.Fatalf("fetch answer = %q", got)
	}
	search := loop.answer(context.Background(), internalToolCall{name: internalWebSearchTool, arguments: `{"query":"q"}`})
	if !strings.Contains(search, `"results":[]`) {
		t.Fatalf("search answer = %q", search)
	}
}
