package webfetch

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

type responseSpec struct {
	status int
	header http.Header
	body   string
	err    error
}

type fakeFetcher struct {
	t          *testing.T
	responses  []responseSpec
	requests   []*http.Request
	callNumber int
}

func (f *fakeFetcher) DoPublicURL(req *http.Request) (*http.Response, error) {
	f.t.Helper()
	f.requests = append(f.requests, req)
	if f.callNumber >= len(f.responses) {
		f.t.Fatalf("unexpected fetch call %d for %s", f.callNumber+1, req.URL)
	}
	spec := f.responses[f.callNumber]
	f.callNumber++
	if spec.err != nil {
		return nil, spec.err
	}
	header := spec.header.Clone()
	if header == nil {
		header = make(http.Header)
	}
	return &http.Response{
		StatusCode: spec.status,
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(spec.body)),
		Request:    req,
	}, nil
}

func noWait(_ context.Context, d time.Duration) error { return nil }

func testConfig(maxBytes int64, attempts int) fetchConfig {
	return fetchConfig{maxBytes: maxBytes, attempts: attempts, backoff: time.Millisecond, sleep: noWait}
}

func TestFetchHTMLExtractsReadableMarkdownAndTitle(t *testing.T) {
	body := `<!doctype html><html><head><title>Page &amp; Title</title><style>.x{}</style></head><body>
<nav>nav must disappear</nav><header>header must disappear</header>
<main><h1>Main heading</h1><p>Hello <em>bright</em> <strong>world</strong>; <a href="/guide?a=1&amp;b=2">read this</a>.</p>
<ol start="3"><li>First</li><li>Second</li></ol><pre><code class="language-go">fmt.Println("hello")
</code></pre></main><footer>footer must disappear</footer>
<script>secret()</script></body></html>`
	fetcher := &fakeFetcher{t: t, responses: []responseSpec{{status: http.StatusOK, header: http.Header{"Content-Type": {"text/html; charset=utf-8"}}, body: body}}}
	page, err := fetch(context.Background(), fetcher, "https://example.test/article", testConfig(4096, 1))
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if page.Title != "Page & Title" {
		t.Fatalf("title = %q", page.Title)
	}
	for _, want := range []string{"# Main heading", "*bright*", "**world**", "[read this](https://example.test/guide?a=1&b=2)", "3. First", "4. Second", "```go", `fmt.Println("hello")`} {
		if !strings.Contains(page.Content, want) {
			t.Errorf("content missing %q:\n%s", want, page.Content)
		}
	}
	for _, unwanted := range []string{"nav must disappear", "header must disappear", "footer must disappear", "secret()", ".x{}"} {
		if strings.Contains(page.Content, unwanted) {
			t.Errorf("content includes hidden text %q:\n%s", unwanted, page.Content)
		}
	}
}

func TestFetchMarkdownPlainTextAndMissingContentType(t *testing.T) {
	cases := []struct {
		name        string
		contentType string
		body        string
		wantTitle   string
		wantContent string
	}{
		{"markdown", "text/markdown", "# Heading\n\nSome **text**.", "Heading", "# Heading\n\nSome **text**."},
		{"plain", "text/plain; charset=utf-8", "  first line\r\n\r\nsecond line  ", "", "first line\n\nsecond line"},
		{"sniffed html", "", "<html><head><title>Sniffed</title></head><body><p>visible</p></body></html>", "Sniffed", "visible"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			headers := make(http.Header)
			if tc.contentType != "" {
				headers.Set("Content-Type", tc.contentType)
			}
			fetcher := &fakeFetcher{t: t, responses: []responseSpec{{status: http.StatusOK, header: headers, body: tc.body}}}
			page, err := fetch(context.Background(), fetcher, "https://example.test/page", testConfig(4096, 1))
			if err != nil {
				t.Fatalf("fetch: %v", err)
			}
			if page.Title != tc.wantTitle || page.Content != tc.wantContent {
				t.Fatalf("page = %#v, want title %q and content %q", page, tc.wantTitle, tc.wantContent)
			}
		})
	}
}

func TestFetchRetriesOnlySelectedStatusCodes(t *testing.T) {
	for _, tc := range []struct {
		status int
		retry  bool
	}{
		{http.StatusRequestTimeout, true},
		{http.StatusTooManyRequests, true},
		{http.StatusBadGateway, true},
		{http.StatusInternalServerError, true},
		{http.StatusPaymentRequired, false},
		{http.StatusUnauthorized, false},
		{http.StatusBadRequest, false},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			first := responseSpec{status: tc.status, header: http.Header{"X-Evidence": {"first"}}, body: "failed"}
			responses := []responseSpec{first, {status: http.StatusOK, header: http.Header{"Content-Type": {"text/plain"}}, body: "done"}}
			fetcher := &fakeFetcher{t: t, responses: responses}
			page, err := fetch(context.Background(), fetcher, "https://example.test/", testConfig(100, 2))
			if tc.retry {
				if err != nil || page.Content != "done" || fetcher.callNumber != 2 {
					t.Fatalf("retry expected success, page=%#v calls=%d err=%v", page, fetcher.callNumber, err)
				}
				return
			}
			if err == nil || fetcher.callNumber != 1 {
				t.Fatalf("status %d unexpectedly retried or succeeded: calls=%d err=%v", tc.status, fetcher.callNumber, err)
			}
			var fetchErr *FetchError
			if !errors.As(err, &fetchErr) || fetchErr.StatusCode != tc.status || fetchErr.Kind != ErrorHTTPStatus || string(fetchErr.Body) != "failed" || fetchErr.Headers.Get("X-Evidence") != "first" {
				t.Fatalf("missing bounded response evidence: %#v", fetchErr)
			}
		})
	}
}

func TestFetchBoundsRedirectsAndValidatesTargets(t *testing.T) {
	fetcher := &fakeFetcher{t: t, responses: []responseSpec{{status: http.StatusFound, header: http.Header{"Location": {"file:///etc/passwd"}}}}}
	_, err := fetch(context.Background(), fetcher, "https://example.test/start", testConfig(100, 1))
	if err == nil || ErrorKindOf(err) != ErrorBlockedURL || fetcher.callNumber != 1 {
		t.Fatalf("invalid redirect target was not blocked: calls=%d err=%v", fetcher.callNumber, err)
	}

	responses := make([]responseSpec, 7)
	for i := range responses {
		responses[i] = responseSpec{status: http.StatusTemporaryRedirect, header: http.Header{"Location": {"/again"}}}
	}
	fetcher = &fakeFetcher{t: t, responses: responses}
	_, err = fetch(context.Background(), fetcher, "https://example.test/start", testConfig(100, 1))
	if err == nil || ErrorKindOf(err) != ErrorRedirectLimit || fetcher.callNumber != maxRedirects+1 {
		t.Fatalf("redirect cap not enforced: calls=%d err=%v", fetcher.callNumber, err)
	}
}

func TestFetchAcceptsAnyContentType(t *testing.T) {
	cases := []struct {
		name        string
		contentType string
		body        string
		wantTitle   string
		wantContent []string
	}{
		{"json api", "application/json", `{"results":[{"doi":"10.1017/jog.2025.10056"}]}`, "", []string{"\"results\"", "10.1017/jog.2025.10056"}},
		{"json with charset", "application/json; charset=utf-8", `{"title":"nested"}`, "", []string{"\"title\"", "nested"}},
		{"json error document", "application/problem+json", `{"error":{"code":"rate_limited"}}`, "", []string{"\"error\"", "rate_limited"}},
		{"rss feed", "application/rss+xml", `<?xml version="1.0"?><rss><channel><title>Feed</title></channel></rss>`, "", []string{"<rss>", "Feed"}},
		{"xml", "text/xml", `<?xml version="1.0"?><works><title>Paper</title></works>`, "", []string{"<works>", "Paper"}},
		{"source file", "application/x-rust", "pub fn main() {}\npub fn other() {}", "", []string{"pub fn main()"}},
		{"octet stream", "application/octet-stream", "plain payload", "", []string{"plain payload"}},
		{"docx container", "application/vnd.openxmlformats-officedocument.wordprocessingml.document", "PK\x03\x04zip-ish", "", []string{"PK"}},
		{"missing content type text", "", "just text", "", []string{"just text"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			headers := make(http.Header)
			if tc.contentType != "" {
				headers.Set("Content-Type", tc.contentType)
			}
			fetcher := &fakeFetcher{t: t, responses: []responseSpec{{status: http.StatusOK, header: headers, body: tc.body}}}
			page, err := fetch(context.Background(), fetcher, "https://example.test/page", testConfig(1<<20, 1))
			if err != nil {
				t.Fatalf("fetch: %v", err)
			}
			if page.Title != tc.wantTitle {
				t.Fatalf("title = %q, want %q", page.Title, tc.wantTitle)
			}
			for _, want := range tc.wantContent {
				if !strings.Contains(page.Content, want) {
					t.Fatalf("content %q missing %q", page.Content, want)
				}
			}
		})
	}
}

func TestFetchAcceptsHTMLAndJSONTitle(t *testing.T) {
	html := `<!doctype html><html><head><title>Article</title></head><body><article><h1>Heading</h1><p>Body text.</p></article></body></html>`
	fetcher := &fakeFetcher{t: t, responses: []responseSpec{{status: http.StatusOK, header: http.Header{"Content-Type": {"text/html"}}, body: html}}}
	page, err := fetch(context.Background(), fetcher, "https://example.test/page", testConfig(1<<20, 1))
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if page.Title != "Article" || !strings.Contains(page.Content, "# Heading") || !strings.Contains(page.Content, "Body text.") {
		t.Fatalf("page = %#v", page)
	}

	fetcher = &fakeFetcher{t: t, responses: []responseSpec{{status: http.StatusOK, header: http.Header{"Content-Type": {"application/json"}}, body: `{"title":"API title","content":"body"}`}}}
	page, err = fetch(context.Background(), fetcher, "https://example.test/api", testConfig(1<<20, 1))
	if err != nil {
		t.Fatalf("json fetch: %v", err)
	}
	if !strings.Contains(page.Content, "\"title\"") || !strings.Contains(page.Content, "API title") || page.Content == "" {
		t.Fatalf("json page = %#v", page)
	}
}

func TestFetchKeepsInvalidUTF8Safe(t *testing.T) {
	fetcher := &fakeFetcher{t: t, responses: []responseSpec{{status: http.StatusOK, header: http.Header{"Content-Type": {"application/octet-stream"}}, body: "caf\xe9"}}}
	page, err := fetch(context.Background(), fetcher, "https://example.test/binary", testConfig(1<<20, 1))
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if !strings.Contains(page.Content, "caf") {
		t.Fatalf("page = %#v", page)
	}
}

func TestFetchContextCancellationStopsBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	fetcher := &fakeFetcher{t: t, responses: []responseSpec{{status: http.StatusServiceUnavailable, body: "later"}}}
	cfg := testConfig(100, 3)
	cfg.sleep = func(ctx context.Context, _ time.Duration) error {
		cancel()
		return ctx.Err()
	}
	_, err := fetch(ctx, fetcher, "https://example.test/", cfg)
	if err == nil || ErrorKindOf(err) != ErrorCanceled || fetcher.callNumber != 1 {
		t.Fatalf("cancellation not honored: calls=%d err=%v", fetcher.callNumber, err)
	}
}

func TestHTMLExtractionBoundsPathologicalStructure(t *testing.T) {
	const paragraphs = 12000
	var input strings.Builder
	for i := 0; i < paragraphs; i++ {
		input.WriteString("<p>x</p>")
	}
	page, err := extract([]byte(input.String()), "text/html", mustURL(t, "https://example.test/"))
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Content) > maxMarkdownOutputBytes {
		t.Fatalf("paragraph output exceeded cap: %d", len(page.Content))
	}

	const depth = 50000
	input.Reset()
	for i := 0; i < depth; i++ {
		input.WriteString("<ul><li>")
	}
	input.WriteString("x")
	page, err = extract([]byte(input.String()), "text/html", mustURL(t, "https://example.test/"))
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Content) > maxMarkdownOutputBytes {
		t.Fatalf("nested-list output exceeded cap: %d", len(page.Content))
	}
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestFetchBoundsResponseSize(t *testing.T) {
	fetcher := &fakeFetcher{t: t, responses: []responseSpec{{status: http.StatusOK, header: http.Header{"Content-Type": {"text/plain"}}, body: "12345"}}}
	_, err := fetch(context.Background(), fetcher, "https://example.test/", testConfig(4, 1))
	if err == nil || ErrorKindOf(err) != ErrorSizeLimit {
		t.Fatalf("size error = %v", err)
	}
	var sizeErr *FetchError
	if !errors.As(err, &sizeErr) || len(sizeErr.Body) > maxEvidenceBodyBytes {
		t.Fatalf("size evidence not bounded: %#v", sizeErr)
	}
}
