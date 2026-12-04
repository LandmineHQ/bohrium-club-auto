package openai

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"bohrium-club-auto/internal/webfetch"
)

// TestFetchTransportErrorMapping pins each transport fault to its own registered
// code and status. The whole point of the granularity is that a caller can tell
// a transient DNS timeout from a permanently refused connection, so a collapse
// of two kinds onto one code is a regression even when both are "a failure".
func TestFetchTransportErrorMapping(t *testing.T) {
	cases := []struct {
		kind   webfetch.ErrorKind
		code   string
		status int
	}{
		{webfetch.ErrorDNS, "fetch_dns_failed", http.StatusBadGateway},
		{webfetch.ErrorDNSTimeout, "fetch_dns_timeout", http.StatusGatewayTimeout},
		{webfetch.ErrorConnect, "fetch_connect_failed", http.StatusBadGateway},
		{webfetch.ErrorConnectTimeout, "fetch_connect_timeout", http.StatusGatewayTimeout},
		{webfetch.ErrorTLS, "fetch_tls_failed", http.StatusBadGateway},
		{webfetch.ErrorTimeout, "fetch_timeout", http.StatusGatewayTimeout},
		{webfetch.ErrorResponseRead, "fetch_response_read_failed", http.StatusBadGateway},
		{webfetch.ErrorSizeLimit, "fetch_response_too_large", http.StatusBadGateway},
		{webfetch.ErrorParse, "fetch_unreadable_response", http.StatusBadGateway},
		{webfetch.ErrorRedirect, "fetch_invalid_redirect", http.StatusBadGateway},
		{webfetch.ErrorRedirectLimit, "fetch_redirect_limit", http.StatusBadGateway},
		{webfetch.ErrorTransport, "fetch_connect_failed", http.StatusBadGateway},
	}
	for _, tc := range cases {
		t.Run(string(tc.kind), func(t *testing.T) {
			got := fetchErrorFor(&webfetch.FetchError{Kind: tc.kind})
			if got.Code != tc.code || got.Status != tc.status {
				t.Fatalf("kind %q mapped to code=%s status=%d, want %s/%d", tc.kind, got.Code, got.Status, tc.code, tc.status)
			}
			if got.Origin != OriginUpstream {
				t.Fatalf("kind %q origin = %q, want %q", tc.kind, got.Origin, OriginUpstream)
			}
			if got.Stage == "" {
				t.Fatalf("kind %q lost its stage", tc.kind)
			}
			if !strings.HasPrefix(got.PublicMessage(), "[upstream] ") {
				t.Fatalf("kind %q public message = %q", tc.kind, got.PublicMessage())
			}
		})
	}
}

// TestFetchErrorForBlockedURLNamesURLParam keeps a caller-chosen target out of
// the upstream class: the caller asked for an address the fetch service refuses
// to open, so the rejection names the field it can change.
func TestFetchErrorForBlockedURLNamesURLParam(t *testing.T) {
	got := fetchErrorFor(&webfetch.FetchError{Kind: webfetch.ErrorBlockedURL})
	if got.Code != "search_invalid_request" {
		t.Fatalf("code = %q, want search_invalid_request", got.Code)
	}
	if got.Param != "url" {
		t.Fatalf("param = %q, want url", got.Param)
	}
	if got.Origin == OriginUpstream {
		t.Fatalf("a blocked target is the caller's problem, not upstream's: %+v", got)
	}
	if !strings.Contains(got.PublicMessage(), "(param: url)") {
		t.Fatalf("public message does not name the field: %q", got.PublicMessage())
	}
}

// TestFetchErrorsDoNotLeakTarget is the scrubbing invariant for this endpoint:
// the resolved address, the target host, and the raw transport text stay in the
// log and the evidence row, never in the sentence the caller reads.
func TestFetchErrorsDoNotLeakTarget(t *testing.T) {
	kinds := []webfetch.ErrorKind{
		webfetch.ErrorDNS, webfetch.ErrorDNSTimeout, webfetch.ErrorConnect,
		webfetch.ErrorConnectTimeout, webfetch.ErrorTLS, webfetch.ErrorTimeout,
		webfetch.ErrorResponseRead, webfetch.ErrorSizeLimit, webfetch.ErrorParse,
		webfetch.ErrorRedirect, webfetch.ErrorRedirectLimit, webfetch.ErrorTransport,
	}
	leak := errors.New("dial tcp 203.0.113.7:443: connect to https://internal.example/secret refused")
	for _, kind := range kinds {
		t.Run(string(kind), func(t *testing.T) {
			got := fetchErrorFor(&webfetch.FetchError{Kind: kind, Err: leak})
			msg := got.PublicMessage()
			for _, secret := range []string{"203.0.113.7", "internal.example", "secret"} {
				if strings.Contains(msg, secret) {
					t.Fatalf("public message leaks %q: %s", secret, msg)
				}
			}
			if !strings.Contains(got.DetailText(), "internal.example") {
				t.Fatalf("detail should retain the evidence for the log: %q", got.DetailText())
			}
		})
	}
}

// TestFetchHTTPErrorKeepsTargetStatus checks that a page's own status survives
// the translation with its class: a 404 stays 404, a 403 stays 403, a 429 stays
// 429, and a 5xx becomes an upstream 502 rather than a local error.
func TestFetchHTTPErrorKeepsTargetStatus(t *testing.T) {
	cases := []struct {
		status int
		code   string
		want   int
	}{
		{http.StatusNotFound, "fetch_target_not_found", http.StatusNotFound},
		{http.StatusGone, "fetch_target_not_found", http.StatusNotFound},
		{http.StatusForbidden, "fetch_target_forbidden", http.StatusForbidden},
		{http.StatusTooManyRequests, "fetch_target_rate_limited", http.StatusTooManyRequests},
		{http.StatusRequestTimeout, "fetch_timeout", http.StatusGatewayTimeout},
		{http.StatusGatewayTimeout, "fetch_timeout", http.StatusGatewayTimeout},
		{http.StatusPaymentRequired, "fetch_target_http_error", http.StatusBadGateway},
		{http.StatusInternalServerError, "fetch_target_http_error", http.StatusBadGateway},
		{http.StatusServiceUnavailable, "fetch_target_http_error", http.StatusBadGateway},
	}
	for _, tc := range cases {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			err := &webFetchHTTPError{
				Status: tc.status,
				Header: http.Header{"X-Request-Id": []string{"req-target-1"}},
				Body:   []byte(`{"error":{"code":"insufficient_balance","message":"rate_limit"}}`),
			}
			got := fetchErrorFor(err)
			if got.Code != tc.code || got.Status != tc.want {
				t.Fatalf("status %d mapped to code=%s status=%d, want %s/%d", tc.status, got.Code, got.Status, tc.code, tc.want)
			}
			if got.UpstreamStatus() != tc.status {
				t.Fatalf("upstream status = %d, want %d", got.UpstreamStatus(), tc.status)
			}
			msg := got.PublicMessage()
			if strings.Contains(msg, "insufficient_balance") || strings.Contains(msg, "rate_limit") {
				t.Fatalf("target body leaked into the public message: %q", msg)
			}
			if !strings.Contains(msg, "HTTP") {
				t.Fatalf("message should name the page status: %q", msg)
			}
		})
	}
}

// TestFetchErrorForDeadlineExceeded covers a bare deadline error that arrives
// without a webfetch classification.
func TestFetchErrorForDeadlineExceeded(t *testing.T) {
	got := fetchErrorFor(context.DeadlineExceeded)
	if got.Code != "fetch_timeout" || got.Status != http.StatusGatewayTimeout {
		t.Fatalf("deadline mapped to %s/%d", got.Code, got.Status)
	}
}
