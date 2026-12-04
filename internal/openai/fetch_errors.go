package openai

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"bohrium-club-auto/internal/webfetch"
)

// fetchErrorFor converts a failed page load into the caller-facing error.
//
// The fetch endpoint reports the page it was asked for, so a target's own HTTP
// status is transmitted as that status, and every transport fault gets its own
// stable code and a fixed sentence naming the step that failed. What must never
// happen is the old catch-all: a DNS failure, a dead host, and a truncated body
// all collapsing into one opaque 502, which left a caller unable to tell a
// transient network fault from a permanent one or even from a page it did not
// receive. The original error stays attached as detail for the log and the
// evidence row.
func fetchErrorFor(err error) *GatewayError {
	if err == nil {
		return newGatewayError("search_failed")
	}
	var httpErr *webFetchHTTPError
	if errors.As(err, &httpErr) {
		e := classifyWebFetchHTTPError(httpErr)
		e.Detail = err.Error()
		return e
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return newGatewayError("fetch_timeout").WithDetail(err.Error())
	}
	e := fetchTransportError(webfetch.ErrorKindOf(err))
	e.Detail = err.Error()
	return e
}

// fetchTransportError maps one fetch failure kind to its registered code.
func fetchTransportError(kind webfetch.ErrorKind) *GatewayError {
	switch kind {
	case webfetch.ErrorDNS:
		return newGatewayError("fetch_dns_failed")
	case webfetch.ErrorDNSTimeout:
		return newGatewayError("fetch_dns_timeout")
	case webfetch.ErrorConnect:
		return newGatewayError("fetch_connect_failed")
	case webfetch.ErrorConnectTimeout:
		return newGatewayError("fetch_connect_timeout")
	case webfetch.ErrorTLS:
		return newGatewayError("fetch_tls_failed")
	case webfetch.ErrorTimeout:
		return newGatewayError("fetch_timeout")
	case webfetch.ErrorResponseRead:
		return newGatewayError("fetch_response_read_failed")
	case webfetch.ErrorSizeLimit:
		return newGatewayError("fetch_response_too_large")
	case webfetch.ErrorParse:
		return newGatewayError("fetch_unreadable_response")
	case webfetch.ErrorRedirect:
		return newGatewayError("fetch_invalid_redirect")
	case webfetch.ErrorRedirectLimit:
		return newGatewayError("fetch_redirect_limit")
	case webfetch.ErrorBlockedURL:
		// The caller chose a target the gateway refuses to reach: that is a
		// request problem, not an upstream fault, and it names the field.
		return newGatewayError("search_invalid_request").WithParam("url").
			WithMessage("The requested web page is not a public HTTP(S) address that the fetch service may open.").
			WithDetail("fetch target rejected by the public-address policy")
	default:
		// An unclassified transport failure keeps the most general transport
		// code. Its detail still records the cause.
		return newGatewayError("fetch_connect_failed")
	}
}

// classifyWebFetchHTTPError reports the target page's own status.
func classifyWebFetchHTTPError(fetchErr *webFetchHTTPError) *GatewayError {
	if fetchErr == nil {
		return newGatewayError("search_failed")
	}
	upstream := UpstreamFailure{Status: fetchErr.Status, RequestID: safeUpstreamRequestID(fetchErr.Header.Get("x-request-id"))}
	var e *GatewayError
	switch fetchErr.Status {
	case http.StatusNotFound, http.StatusGone:
		e = newGatewayError("fetch_target_not_found")
	case http.StatusForbidden:
		e = newGatewayError("fetch_target_forbidden")
	case http.StatusTooManyRequests:
		e = newGatewayError("fetch_target_rate_limited")
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		e = newGatewayError("fetch_timeout").
			WithMessage(fmt.Sprintf("The requested web page timed out (HTTP %d).", fetchErr.Status))
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusPaymentRequired,
		http.StatusMethodNotAllowed, http.StatusNotAcceptable, http.StatusUnsupportedMediaType:
		e = newGatewayError("fetch_target_http_error").
			WithMessage(fmt.Sprintf("The requested web page rejected the fetch (HTTP %d).", fetchErr.Status))
	default:
		e = newGatewayError("fetch_target_http_error").
			WithMessage(fmt.Sprintf("The requested web page returned HTTP %d.", fetchErr.Status))
	}
	if e.Upstream == nil {
		e.WithUpstream(upstream)
	}
	return e
}
