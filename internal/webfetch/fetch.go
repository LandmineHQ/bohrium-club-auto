package webfetch

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"bohrium-club-auto/internal/chromehttp"
)

// Fetcher is implemented by chromehttp.Client and by deterministic test fakes.
type Fetcher interface {
	DoPublicURL(*http.Request) (*http.Response, error)
}

// Page contains the page title and readable content formatted as Markdown.
type Page struct {
	Title   string
	Content string
}

// ErrorKind identifies the stage or classification of a failed fetch.
type ErrorKind string

const (
	ErrorBlockedURL      ErrorKind = "blocked_url"
	ErrorHTTPStatus      ErrorKind = "http_status"
	ErrorSizeLimit       ErrorKind = "size_limit"
	ErrorParse           ErrorKind = "parse"
	ErrorTransport       ErrorKind = "transport"
	ErrorDNS             ErrorKind = "dns"
	ErrorDNSTimeout      ErrorKind = "dns_timeout"
	ErrorConnect         ErrorKind = "connect"
	ErrorConnectTimeout  ErrorKind = "connect_timeout"
	ErrorTLS             ErrorKind = "tls"
	ErrorTimeout         ErrorKind = "timeout"
	ErrorResponseRead    ErrorKind = "response_read"
	ErrorRedirect        ErrorKind = "redirect"
	ErrorRedirectLimit   ErrorKind = "redirect_limit"
	ErrorCanceled        ErrorKind = "canceled"
	maxResponseBytes               = 4 << 20
	maxEvidenceBodyBytes           = 4 << 10
	maxRedirects                   = 5
	maxAttempts                    = 3
)

// FetchError retains a bounded snapshot of the final response as classification
// evidence. Body is capped at 4 KiB and Headers at 16 names / 8 KiB total.
type FetchError struct {
	Kind       ErrorKind
	StatusCode int
	Headers    http.Header
	Body       []byte
	Err        error
}

func (e *FetchError) Error() string {
	if e == nil {
		return "web fetch failed"
	}
	msg := "web fetch " + string(e.Kind)
	if e.StatusCode != 0 {
		msg = fmt.Sprintf("web fetch %s (HTTP %d)", e.Kind, e.StatusCode)
	}
	// The wrapped cause is what an operator needs in the log and the evidence
	// row: the kind names the stage, the cause names the specific fault.
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

func (e *FetchError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// ErrorKindOf returns the typed fetch classification, or an empty kind for an
// error from outside this package.
func ErrorKindOf(err error) ErrorKind {
	var fetchErr *FetchError
	if errors.As(err, &fetchErr) {
		return fetchErr.Kind
	}
	return ""
}

// Fetch retrieves a public HTTP(S) URL and returns readable Markdown content.
// Redirects are followed at most five times and every target is validated by
// the Fetcher. Only 408, 429, and 5xx responses are retried.
func Fetch(ctx context.Context, fetcher Fetcher, rawURL string) (Page, error) {
	return fetch(ctx, fetcher, rawURL, fetchConfig{
		maxBytes: maxResponseBytes,
		attempts: maxAttempts,
		backoff:  100 * time.Millisecond,
		sleep:    sleepContext,
	})
}

type fetchConfig struct {
	maxBytes int64
	attempts int
	backoff  time.Duration
	sleep    func(context.Context, time.Duration) error
}

func fetch(ctx context.Context, fetcher Fetcher, rawURL string, cfg fetchConfig) (Page, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if fetcher == nil {
		return Page{}, fetchErr(ErrorTransport, nil, 0, nil, nil, errors.New("missing fetcher"))
	}
	if cfg.maxBytes < 1 || cfg.attempts < 1 || cfg.sleep == nil {
		return Page{}, fetchErr(ErrorParse, nil, 0, nil, nil, errors.New("invalid fetch limits"))
	}
	current, err := parsePublicURL(rawURL)
	if err != nil {
		return Page{}, fetchErr(ErrorBlockedURL, nil, 0, nil, nil, err)
	}

	redirects := 0
	for {
		var finalResponse *http.Response
		for attempt := 0; attempt < cfg.attempts; attempt++ {
			if err := ctx.Err(); err != nil {
				return Page{}, fetchErr(ErrorCanceled, nil, 0, nil, nil, err)
			}
			req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, current.String(), nil)
			if reqErr != nil {
				return Page{}, fetchErr(ErrorBlockedURL, nil, 0, nil, nil, reqErr)
			}
			req.Header.Set("Accept", "text/html,application/xhtml+xml,application/json,text/markdown,text/plain;q=0.9,*/*;q=0.5")
			resp, requestErr := fetcher.DoPublicURL(req)
			if requestErr != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return Page{}, fetchErr(ErrorCanceled, nil, 0, nil, nil, ctxErr)
				}
				kind := ClassifyTransport(requestErr)
				if errors.Is(requestErr, chromehttp.ErrPublicFetchBlocked) {
					kind = ErrorBlockedURL
				}
				return Page{}, fetchErr(kind, nil, 0, nil, nil, requestErr)
			}
			if resp == nil {
				return Page{}, fetchErr(ErrorTransport, nil, 0, nil, nil, errors.New("fetcher returned no response"))
			}
			if isRedirectStatus(resp.StatusCode) {
				location := resp.Header.Get("Location")
				status := resp.StatusCode
				evidenceHeaders := boundedHeaders(resp.Header)
				evidenceBody, _ := readEvidence(resp.Body)
				closeResponse(resp)
				if location == "" {
					return Page{}, fetchErr(ErrorRedirect, evidenceHeaders, status, evidenceBody, nil, errors.New("redirect has no location"))
				}
				if redirects >= maxRedirects {
					return Page{}, fetchErr(ErrorRedirectLimit, evidenceHeaders, status, evidenceBody, nil, errors.New("too many redirects"))
				}
				reference, parseErr := url.Parse(location)
				if parseErr != nil {
					return Page{}, fetchErr(ErrorRedirect, evidenceHeaders, status, evidenceBody, nil, parseErr)
				}
				next, validationErr := parsePublicURL(current.ResolveReference(reference).String())
				if validationErr != nil {
					return Page{}, fetchErr(ErrorBlockedURL, evidenceHeaders, status, evidenceBody, nil, validationErr)
				}
				current = next
				redirects++
				finalResponse = nil
				break
			}
			if retryableStatus(resp.StatusCode) {
				status := resp.StatusCode
				evidenceHeaders := boundedHeaders(resp.Header)
				evidenceBody, readErr := readEvidence(resp.Body)
				closeResponse(resp)
				if readErr != nil && ctx.Err() != nil {
					return Page{}, fetchErr(ErrorCanceled, evidenceHeaders, status, evidenceBody, nil, ctx.Err())
				}
				if attempt+1 == cfg.attempts {
					return Page{}, fetchErr(ErrorHTTPStatus, evidenceHeaders, status, evidenceBody, nil, nil)
				}
				delay := cfg.backoff * time.Duration(1<<attempt)
				if err := cfg.sleep(ctx, delay); err != nil {
					return Page{}, fetchErr(ErrorCanceled, evidenceHeaders, status, evidenceBody, nil, err)
				}
				continue
			}
			finalResponse = resp
			break
		}
		if finalResponse == nil {
			// A redirect broke out of the retry loop; a retry exhaustion returns
			// directly above.
			continue
		}
		if finalResponse.StatusCode < 200 || finalResponse.StatusCode > 299 {
			status := finalResponse.StatusCode
			headers := boundedHeaders(finalResponse.Header)
			body, _ := readEvidence(finalResponse.Body)
			closeResponse(finalResponse)
			return Page{}, fetchErr(ErrorHTTPStatus, headers, status, body, nil, nil)
		}
		body, readErr := io.ReadAll(io.LimitReader(finalResponse.Body, cfg.maxBytes+1))
		headers := boundedHeaders(finalResponse.Header)
		status := finalResponse.StatusCode
		contentType := finalResponse.Header.Get("Content-Type")
		closeResponse(finalResponse)
		if readErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return Page{}, fetchErr(ErrorCanceled, headers, status, evidencePrefix(body), nil, ctxErr)
			}
			return Page{}, fetchErr(ClassifyTransport(readErr), headers, status, evidencePrefix(body), nil, readErr)
		}
		if int64(len(body)) > cfg.maxBytes {
			return Page{}, fetchErr(ErrorSizeLimit, headers, status, evidencePrefix(body), nil, fmt.Errorf("response exceeds %d bytes", cfg.maxBytes))
		}
		page, parseErr := extract(body, contentType, current)
		if parseErr != nil {
			return Page{}, fetchErr(ErrorParse, headers, status, evidencePrefix(body), nil, parseErr)
		}
		return page, nil
	}
}

func parsePublicURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Opaque != "" || u.Host == "" || u.Hostname() == "" || u.User != nil || strings.Contains(u.Hostname(), "%") {
		return nil, errors.New("target must be an absolute public HTTP(S) URL without credentials")
	}
	if port := u.Port(); port != "" {
		for _, c := range port {
			if c < '0' || c > '9' {
				return nil, errors.New("invalid target port")
			}
		}
	}
	// Fragments are client-side only and must not affect redirect loop targets.
	u.Fragment = ""
	u.RawFragment = ""
	return u, nil
}

func isRedirectStatus(code int) bool {
	switch code {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}

func retryableStatus(code int) bool {
	return code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code >= 500 && code <= 599
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func closeResponse(resp *http.Response) {
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
}

func readEvidence(body io.Reader) ([]byte, error) {
	if body == nil {
		return nil, nil
	}
	return io.ReadAll(io.LimitReader(body, maxEvidenceBodyBytes))
}

func evidencePrefix(body []byte) []byte {
	if len(body) > maxEvidenceBodyBytes {
		body = body[:maxEvidenceBodyBytes]
	}
	return append([]byte(nil), body...)
}

func boundedHeaders(headers http.Header) http.Header {
	result := make(http.Header)
	if headers == nil {
		return result
	}
	keys := make([]string, 0, len(headers))
	for key := range headers {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	remaining := 8 << 10
	for _, key := range keys {
		if len(result) >= 16 || remaining <= 0 {
			break
		}
		values := headers.Values(key)
		for _, value := range values {
			if remaining <= 0 {
				break
			}
			if len(value) > 1024 {
				value = value[:1024]
			}
			if len(value) > remaining {
				value = value[:remaining]
			}
			result.Add(key, value)
			remaining -= len(value)
		}
	}
	return result
}

func fetchErr(kind ErrorKind, headers http.Header, status int, body []byte, _ http.Header, cause error) *FetchError {
	return &FetchError{Kind: kind, StatusCode: status, Headers: boundedHeaders(headers), Body: evidencePrefix(body), Err: cause}
}

// parseMediaType keeps content-type decoding centralized for extractor helpers.
func parseMediaType(value string) (string, map[string]string, error) {
	if strings.TrimSpace(value) == "" {
		return "", nil, nil
	}
	mediaType, params, err := mime.ParseMediaType(value)
	if err != nil {
		return "", nil, nil
	}
	return strings.ToLower(mediaType), params, nil
}

// ClassifyTransport names the transmission step that failed, using the typed
// error chain rather than message text. The returned kind only selects a fixed
// caller-facing sentence; the original error stays attached as evidence.
func ClassifyTransport(err error) ErrorKind {
	if err == nil {
		return ErrorTransport
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return ErrorTimeout
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		if dnsErr.Timeout() || dnsErr.IsTimeout {
			return ErrorDNSTimeout
		}
		return ErrorDNS
	}
	var certErr *tls.CertificateVerificationError
	if errors.As(err, &certErr) {
		return ErrorTLS
	}
	var recordErr tls.RecordHeaderError
	if errors.As(err, &recordErr) {
		return ErrorTLS
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		if opErr.Op == "dial" {
			if opErr.Timeout() {
				return ErrorConnectTimeout
			}
			if isTLSOpError(opErr) {
				return ErrorTLS
			}
			return ErrorConnect
		}
		if opErr.Timeout() {
			return ErrorTimeout
		}
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return ErrorTimeout
	}
	return ErrorTransport
}

// isTLSOpError recognises a TLS handshake failure that the transport wrapped in
// a dial operation, where the underlying error is not a verification error.
func isTLSOpError(opErr *net.OpError) bool {
	if opErr == nil || opErr.Err == nil {
		return false
	}
	msg := strings.ToLower(opErr.Err.Error())
	return strings.Contains(msg, "tls") || strings.Contains(msg, "handshake") || strings.Contains(msg, "certificate")
}
