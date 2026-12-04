package openai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type fakeWebPageFetcher struct {
	responses []*http.Response
	requests  []*http.Request
}

func (f *fakeWebPageFetcher) DoPublicURL(r *http.Request) (*http.Response, error) {
	f.requests = append(f.requests, r)
	if len(f.responses) == 0 {
		return nil, io.EOF
	}
	resp := f.responses[0]
	f.responses = f.responses[1:]
	return resp, nil
}

func TestValidateDeepSeekToolInputs(t *testing.T) {
	cases := []struct {
		name  string
		input deepSeekFetchRequest
		ok    bool
	}{
		{name: "absolute https", input: deepSeekFetchRequest{URL: "https://example.org/path?q=x"}, ok: true},
		{name: "http allowed", input: deepSeekFetchRequest{URL: "http://example.org"}, ok: true},
		{name: "relative", input: deepSeekFetchRequest{URL: "/path"}},
		{name: "other scheme", input: deepSeekFetchRequest{URL: "file:///etc/passwd"}},
		{name: "credentials", input: deepSeekFetchRequest{URL: "https://user:pass@example.org/path"}},
		{name: "empty", input: deepSeekFetchRequest{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validateDeepSeekFetchRequest(tc.input)
			if (err == nil) != tc.ok {
				t.Fatalf("err=%v want ok=%v", err, tc.ok)
			}
		})
	}

	for _, tc := range []struct {
		name string
		req  deepSeekSearchRequest
		ok   bool
	}{
		{name: "defaults", req: deepSeekSearchRequest{Query: "hello"}, ok: true},
		{name: "count fifty", req: deepSeekSearchRequest{Query: "hello", Count: intPointer(50)}, ok: true},
		{name: "count too high", req: deepSeekSearchRequest{Query: "hello", Count: intPointer(51)}},
		{name: "query over 128", req: deepSeekSearchRequest{Query: strings.Repeat("界", 129)}},
		{name: "spaces", req: deepSeekSearchRequest{Query: "  "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validateDeepSeekSearchRequest(tc.req)
			if (err == nil) != tc.ok {
				t.Fatalf("err=%v want ok=%v", err, tc.ok)
			}
		})
	}
}

func TestClassifyWebFetchHTTPErrorDoesNotTreatTarget402AsBilling(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
	}{
		{http.StatusPaymentRequired, "fetch_target_http_error"},
		{http.StatusNotFound, "fetch_target_not_found"},
		{http.StatusTooManyRequests, "fetch_target_rate_limited"},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			err := classifyWebFetchHTTPError(&webFetchHTTPError{Status: tc.status, Header: make(http.Header)})
			if err.Code != tc.code || err.UpstreamStatus() != tc.status {
				t.Fatalf("error=%+v, want code=%s upstream_status=%d", err, tc.code, tc.status)
			}
		})
	}
}

func TestSanitizeFetchInputRemovesCredentialQueryValues(t *testing.T) {
	for _, raw := range []string{
		"https://public.example/page?token=secret&safe=ok",
		"https://public.example/page?api%5Fkey=hidden",
		"https://public.example/page?safe=x;token=semicolon-secret&next=https%3A%2F%2Fevil.example%2F%3Ftoken%3Dnested-secret",
	} {
		got := sanitizeFetchInput(raw)
		if strings.Contains(got, "secret") || strings.Contains(got, "hidden") || strings.Contains(got, "nested-secret") || strings.Contains(got, "semicolon-secret") {
			t.Fatalf("credential leaked from sanitized URL %q", got)
		}
		if !strings.Contains(got, "redacted") {
			t.Fatalf("redaction marker missing from %q", got)
		}
	}
}

func TestClassifyWebFetchHTTPErrorDoesNotTreatTargetBodyAsGatewayError(t *testing.T) {
	fetchErr := &webFetchHTTPError{
		Status: http.StatusInternalServerError,
		Header: make(http.Header),
		Body:   []byte(`{"error":{"code":"insufficient_balance","message":"rate_limit"}}`),
	}
	got := classifyWebFetchHTTPError(fetchErr)
	if got.Code != "fetch_target_http_error" || got.Status != http.StatusBadGateway || got.UpstreamStatus() != http.StatusInternalServerError {
		t.Fatalf("third-party status/body misclassified: %+v", got)
	}
	if got.Message != "The requested web page returned HTTP 500." {
		t.Fatalf("message = %q", got.Message)
	}
	if strings.Contains(got.Message, "insufficient_balance") || strings.Contains(got.Message, "rate_limit") {
		t.Fatalf("target body leaked into the message: %q", got.Message)
	}
}

func TestSearchDateDoesNotInventDay(t *testing.T) {
	if got := parseSearchDate("2026-11-26"); got != "2026-11-26T00:00:00Z" {
		t.Fatalf("date = %q", got)
	}
	if got := parseSearchDate("2026"); got != "" {
		t.Fatalf("year-only date should be unknown, got %q", got)
	}
}

func TestRejectNullJSONFields(t *testing.T) {
	for _, tc := range []struct {
		body  string
		field string
	}{
		{`{"query":"q","count":null}`, "count"},
		{`{"query":"q","need_content":null}`, "need_content"},
		{`{"query":"q","localization":null}`, "localization"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			err := rejectNullJSONFields([]byte(tc.body), "count", "need_content", "localization")
			var validation *requestValidationError
			if !errors.As(err, &validation) || validation.param != tc.field {
				t.Fatalf("error = %#v", err)
			}
		})
	}
	if err := rejectNullJSONFields([]byte(`{"query":"q","ori_question":null}`), "count", "need_content", "localization"); err != nil {
		t.Fatalf("ori_question null should be accepted: %v", err)
	}
}

func TestFetchWebPageExtractsTitleAndMarkdown(t *testing.T) {
	fetcher := &fakeWebPageFetcher{responses: []*http.Response{{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
		Body:       io.NopCloser(strings.NewReader(`<html><head><title>Example &amp; Test</title><style>hidden style</style></head><body><main><h1>Heading</h1><p>Hello <strong>world</strong>.</p><ul><li>One</li><li>Two</li></ul><script>bad script</script></main></body></html>`)),
	}}}
	page, status, err := fetchWebPage(context.Background(), fetcher, "https://example.org/article")
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusOK || page.Title != "Example & Test" {
		t.Fatalf("status=%d page=%+v", status, page)
	}
	for _, want := range []string{"# Heading", "Hello **world**.", "- One", "- Two"} {
		if !strings.Contains(page.Content, want) {
			t.Errorf("content %q missing %q", page.Content, want)
		}
	}
	for _, forbidden := range []string{"hidden style", "bad script"} {
		if strings.Contains(page.Content, forbidden) {
			t.Errorf("content contains non-body text %q: %s", forbidden, page.Content)
		}
	}
}

func TestFetchWebPageFollowsRedirectOnlyAfterRevalidation(t *testing.T) {
	fetcher := &fakeWebPageFetcher{responses: []*http.Response{
		{StatusCode: http.StatusFound, Header: http.Header{"Location": []string{"https://other.example.org/page"}}, Body: io.NopCloser(strings.NewReader(""))},
		{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/plain"}}, Body: io.NopCloser(strings.NewReader("body"))},
	}}
	page, _, err := fetchWebPage(context.Background(), fetcher, "https://example.org")
	if err != nil {
		t.Fatal(err)
	}
	if page.Content != "body" || len(fetcher.requests) != 2 || fetcher.requests[1].URL.Host != "other.example.org" {
		t.Fatalf("page=%+v requests=%v", page, fetcher.requests)
	}
}

func intPointer(value int) *int { return &value }
