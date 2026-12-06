package openai

import (
	"fmt"
	"net/http"
	"strings"
)

// Error origins answer "who must act on this failure". Every gateway error
// carries exactly one, and it is derived from the error code so a handler can
// never label an upstream rejection as a local one or the reverse.
const (
	// OriginClient marks malformed, unauthenticated, rate-limited, or
	// out-of-quota caller input.
	OriginClient = "client"
	// OriginGateway marks a decision or failure of club-auto itself: capability
	// validation, protocol translation, routing admission, storage, defects.
	OriginGateway = "club-auto"
	// OriginUpstream marks the model backend or the link to it.
	OriginUpstream = "upstream"
)

// Error stages identify the pipeline step that produced the failure.
const (
	StageIngress          = "ingress"
	StageDecode           = "decode"
	StageAdmission        = "admission"
	StageModel            = "model"
	StageValidate         = "validate"
	StageTranslate        = "translate"
	StageCatalog          = "catalog"
	StagePreflight        = "preflight"
	StageTransport        = "transport"
	StageUpstreamResponse = "upstream_response"
	StageStream           = "stream"
	StageStorage          = "storage"
	StageInternal         = "internal"
)

// UpstreamFailure holds what is safe to expose about an upstream rejection
// (its HTTP status) plus the raw diagnostics that stay inside the gateway.
type UpstreamFailure struct {
	Status    int
	Type      string
	Code      string
	RequestID string
	Detail    string
}

// GatewayError is the single error object produced by every /v1/* failure path.
// Code selects an immutable row of errRegistry, which supplies Origin, Stage,
// Status, Type, and the default public message; handlers only add request
// specifics.
type GatewayError struct {
	Code     string
	Origin   string
	Stage    string
	Status   int
	Type     string
	Message  string
	Param    string
	Detail   string
	Upstream *UpstreamFailure
	// Counted reports whether this request counts towards per-key usage totals.
	// Rejections decided before routing do not.
	Counted bool
}

type errSpec struct {
	origin  string
	stage   string
	status  int
	typ     string
	message string
}

const (
	typeInvalidRequest = "invalid_request_error"
	typeAuthentication = "authentication_error"
	typePermission     = "permission_error"
	typeRateLimit      = "rate_limit_error"
	typeInsufficient   = "insufficient_quota"
	typeServerError    = "server_error"
	typeUpstreamError  = "upstream_error"
	typeServiceUnavail = "service_unavailable"
	typeClientError    = "client_error"
)

// errRegistry is the authoritative classification table. A code added here is
// automatically labelled in the client envelope, the database row, and the
// process log.
var errRegistry = map[string]errSpec{
	// ---- caller side: ingress -------------------------------------------------
	"invalid_api_key":             {OriginClient, StageIngress, http.StatusUnauthorized, typeAuthentication, "Invalid or missing API key; provide Authorization: Bearer <sk-brm-...>"},
	"api_key_disabled":            {OriginClient, StageIngress, http.StatusUnauthorized, typeAuthentication, "This API key is disabled."},
	"api_key_expired":             {OriginClient, StageIngress, http.StatusUnauthorized, typeAuthentication, "This API key has expired."},
	"api_key_required":            {OriginClient, StageIngress, http.StatusBadRequest, typeInvalidRequest, "This endpoint requires a concrete API key; anonymous access has no key-level quota."},
	"rate_limit_exceeded":         {OriginClient, StageIngress, http.StatusTooManyRequests, typeRateLimit, "API key request rate limit reached."},
	"concurrency_limit_exceeded":  {OriginClient, StageIngress, http.StatusTooManyRequests, typeRateLimit, "API key concurrency limit reached."},
	"photon_quota_exceeded":       {OriginClient, StageIngress, http.StatusTooManyRequests, typeInsufficient, "API key photon quota exhausted."},
	"daily_photon_quota_exceeded": {OriginClient, StageIngress, http.StatusTooManyRequests, typeInsufficient, "API key daily photon quota exhausted."},
	"token_quota_exceeded":        {OriginClient, StageIngress, http.StatusTooManyRequests, typeInsufficient, "API key total token quota exhausted."},
	"daily_token_quota_exceeded":  {OriginClient, StageIngress, http.StatusTooManyRequests, typeInsufficient, "API key daily token quota exhausted."},
	"quota_unit_not_supported":    {OriginClient, StageIngress, http.StatusForbidden, typePermission, "Image, search, and fetch services require a photon-quota key or a key without consumption quotas."},
	"client_disconnected":         {OriginClient, StageStream, statusClientClosedRequest, typeClientError, "Client closed the request before it completed."},

	// ---- caller side: decode --------------------------------------------------
	"read_error":                  {OriginClient, StageDecode, http.StatusBadRequest, typeInvalidRequest, "Failed to read request body."},
	"payload_too_large":           {OriginClient, StageDecode, http.StatusRequestEntityTooLarge, typeInvalidRequest, "Request payload exceeds 32 MiB limit."},
	"invalid_json":                {OriginClient, StageDecode, http.StatusBadRequest, typeInvalidRequest, "Request body is not valid JSON."},
	"invalid_request_parameter":   {OriginClient, StageDecode, http.StatusBadRequest, typeInvalidRequest, "A request parameter has an invalid value."},
	"invalid_input":               {OriginClient, StageDecode, http.StatusBadRequest, typeInvalidRequest, "Invalid Responses API input."},
	"missing_required_parameter":  {OriginClient, StageDecode, http.StatusBadRequest, typeInvalidRequest, "A required parameter is missing."},
	"unsupported_parameter":       {OriginClient, StageDecode, http.StatusBadRequest, typeInvalidRequest, "A requested parameter is not supported."},
	"invalid_image_request":       {OriginClient, StageDecode, http.StatusBadRequest, typeInvalidRequest, "Invalid image generation request."},
	"search_invalid_request":      {OriginClient, StageDecode, http.StatusBadRequest, typeInvalidRequest, "Invalid search request."},
	"previous_response_not_found": {OriginClient, StageDecode, http.StatusNotFound, typeInvalidRequest, "previous_response_id was not found."},
	"response_not_found":          {OriginClient, StageDecode, http.StatusNotFound, typeInvalidRequest, "Response was not found."},
	"unsupported_endpoint":        {OriginClient, StageIngress, http.StatusNotFound, typeInvalidRequest, "Unknown endpoint; see /v1/models and the API documentation."},
	"method_not_allowed":          {OriginClient, StageIngress, http.StatusMethodNotAllowed, typeInvalidRequest, "This HTTP method is not allowed for the endpoint."},

	// ---- caller side: model scope ---------------------------------------------
	"model_not_allowed": {OriginClient, StageModel, http.StatusForbidden, typeInvalidRequest, "The requested model is not allowed for this API key."},

	// ---- club-auto: admission -------------------------------------------------
	"gateway_disabled":         {OriginGateway, StageIngress, http.StatusServiceUnavailable, typeServiceUnavail, "OpenAI gateway is disabled in configuration."},
	"empty_pool":               {OriginGateway, StageAdmission, http.StatusServiceUnavailable, typeServiceUnavail, publicMsgEmptyPool},
	"no_healthy_pool_accounts": {OriginGateway, StageAdmission, http.StatusServiceUnavailable, typeServiceUnavail, publicMsgNoHealthyPool},
	"account_unavailable":      {OriginGateway, StageAdmission, http.StatusServiceUnavailable, typeAuthentication, publicMsgAccountUnavailable},
	"routing_error":            {OriginGateway, StageAdmission, http.StatusBadGateway, typeUpstreamError, publicMsgRoutingError},

	// ---- club-auto: model resolution ------------------------------------------
	"model_disabled":  {OriginGateway, StageModel, http.StatusForbidden, typeInvalidRequest, "The requested model is disabled in gateway settings."},
	"model_not_found": {OriginGateway, StageModel, http.StatusBadRequest, typeInvalidRequest, "Requested model was not found."},

	// ---- club-auto: validation and translation --------------------------------
	"unsupported_input_modality":  {OriginGateway, StageValidate, http.StatusBadRequest, typeInvalidRequest, "This model does not accept image input."},
	"invalid_parameter":           {OriginGateway, StageValidate, http.StatusBadRequest, typeInvalidRequest, "A request parameter is invalid."},
	"protocol_translation_failed": {OriginGateway, StageTranslate, http.StatusBadRequest, typeInvalidRequest, "Failed to convert the request into the upstream protocol."},
	"marshal_error":               {OriginGateway, StageTranslate, http.StatusInternalServerError, typeServerError, publicMsgMarshalError},

	// ---- club-auto: local failures --------------------------------------------
	"store_error":    {OriginGateway, StageStorage, http.StatusInternalServerError, typeServerError, publicMsgStoreError},
	"internal_error": {OriginGateway, StageInternal, http.StatusInternalServerError, typeServerError, "Internal gateway error."},

	// ---- upstream: catalog and billing admission -------------------------------
	"catalog_unavailable":  {OriginUpstream, StageCatalog, http.StatusBadGateway, typeUpstreamError, publicMsgCatalogUnavailable},
	"billing_unavailable":  {OriginUpstream, StagePreflight, http.StatusBadGateway, typeUpstreamError, publicMsgBillingUnavailable},
	"insufficient_balance": {OriginUpstream, StagePreflight, http.StatusPaymentRequired, typeInsufficient, publicMsgInsufficientBalance},
	"account_expired":      {OriginUpstream, StagePreflight, http.StatusServiceUnavailable, typeAuthentication, publicMsgAccountExpired},

	// ---- upstream: transport ---------------------------------------------------
	"upstream_transport_error": {OriginUpstream, StageTransport, http.StatusBadGateway, typeUpstreamError, publicMsgUpstreamTransport},
	"upstream_dns_error":       {OriginUpstream, StageTransport, http.StatusBadGateway, typeUpstreamError, publicMsgUpstreamTransport},
	"upstream_tls_error":       {OriginUpstream, StageTransport, http.StatusBadGateway, typeUpstreamError, publicMsgUpstreamTransport},
	"upstream_timeout":         {OriginUpstream, StageTransport, http.StatusGatewayTimeout, typeUpstreamError, "Upstream model service timed out; please retry shortly."},

	// ---- upstream: non-2xx -----------------------------------------------------
	"context_length_exceeded":    {OriginUpstream, StageUpstreamResponse, http.StatusBadRequest, typeInvalidRequest, "Request exceeds the model's maximum context length."},
	"content_policy_violation":   {OriginUpstream, StageUpstreamResponse, http.StatusBadRequest, typeInvalidRequest, "Request was rejected by content safety policy."},
	"upstream_rate_limited":      {OriginUpstream, StageUpstreamResponse, http.StatusTooManyRequests, typeRateLimit, "Upstream rate limit exceeded; please retry shortly."},
	"upstream_auth_error":        {OriginUpstream, StageUpstreamResponse, http.StatusUnauthorized, typeAuthentication, "Upstream authentication failed."},
	"upstream_forbidden":         {OriginUpstream, StageUpstreamResponse, http.StatusForbidden, typePermission, "Request was rejected by upstream permission policy."},
	"not_found":                  {OriginUpstream, StageUpstreamResponse, http.StatusNotFound, typeInvalidRequest, "Requested model or resource was not found."},
	"upstream_invalid_request":   {OriginUpstream, StageUpstreamResponse, http.StatusBadRequest, typeInvalidRequest, "The request was rejected as invalid by the model backend."},
	"upstream_payload_too_large": {OriginUpstream, StageUpstreamResponse, http.StatusRequestEntityTooLarge, typeInvalidRequest, "Request payload is too large."},
	"upstream_unavailable":       {OriginUpstream, StageUpstreamResponse, http.StatusServiceUnavailable, typeUpstreamError, "Upstream model service is temporarily unavailable; please retry shortly."},
	"upstream_error":             {OriginUpstream, StageUpstreamResponse, http.StatusBadGateway, typeUpstreamError, "Upstream model service encountered an error; please retry shortly."},
	"search_provider_error":      {OriginUpstream, StageUpstreamResponse, http.StatusBadGateway, typeUpstreamError, "Search provider is temporarily unavailable; please retry shortly."},
	"search_failed":              {OriginUpstream, StageUpstreamResponse, http.StatusBadGateway, typeUpstreamError, "Search request failed; please retry shortly."},

	// ---- upstream: web fetch (POST /v1/tools/fetch) ---------------------------
	// These name the transport step that failed so a caller can tell a DNS
	// problem from a dead host, a TLS fault, or a slow page. Each message is a
	// fixed sentence: the original error carries the target host and never
	// reaches the caller.
	"fetch_dns_failed":           {OriginUpstream, StageTransport, http.StatusBadGateway, typeUpstreamError, "Could not resolve the host of the requested web page."},
	"fetch_dns_timeout":          {OriginUpstream, StageTransport, http.StatusGatewayTimeout, typeUpstreamError, "Timed out while resolving the host of the requested web page."},
	"fetch_connect_failed":       {OriginUpstream, StageTransport, http.StatusBadGateway, typeUpstreamError, "Could not connect to the requested web page."},
	"fetch_connect_timeout":      {OriginUpstream, StageTransport, http.StatusGatewayTimeout, typeUpstreamError, "Timed out while connecting to the requested web page."},
	"fetch_tls_failed":           {OriginUpstream, StageTransport, http.StatusBadGateway, typeUpstreamError, "TLS handshake with the requested web page failed."},
	"fetch_timeout":              {OriginUpstream, StageTransport, http.StatusGatewayTimeout, typeUpstreamError, "The requested web page did not respond in time."},
	"fetch_response_read_failed": {OriginUpstream, StageTransport, http.StatusBadGateway, typeUpstreamError, "Reading the response of the requested web page failed."},
	"fetch_response_too_large":   {OriginUpstream, StageUpstreamResponse, http.StatusBadGateway, typeUpstreamError, "The requested web page response exceeded the 4 MiB fetch limit."},
	"fetch_unreadable_response":  {OriginUpstream, StageUpstreamResponse, http.StatusBadGateway, typeUpstreamError, "The requested web page response could not be read as text or Markdown."},
	"fetch_invalid_redirect":     {OriginUpstream, StageUpstreamResponse, http.StatusBadGateway, typeUpstreamError, "The requested web page redirected to an invalid or unsupported location."},
	"fetch_redirect_limit":       {OriginUpstream, StageUpstreamResponse, http.StatusBadGateway, typeUpstreamError, "The requested web page redirected too many times."},
	"fetch_target_not_found":     {OriginUpstream, StageUpstreamResponse, http.StatusNotFound, typeUpstreamError, "The requested web page was not found (HTTP 404)."},
	"fetch_target_forbidden":     {OriginUpstream, StageUpstreamResponse, http.StatusForbidden, typeUpstreamError, "The requested web page refused access (HTTP 403)."},
	"fetch_target_rate_limited":  {OriginUpstream, StageUpstreamResponse, http.StatusTooManyRequests, typeUpstreamError, "The requested web page rate limit was exceeded (HTTP 429)."},
	"fetch_target_http_error":    {OriginUpstream, StageUpstreamResponse, http.StatusBadGateway, typeUpstreamError, "The requested web page returned an error status."},
	// A gateway-executed tool call is answered inside the turn, where the target
	// was chosen by the model rather than by the caller, so a blocked address is
	// reported as a page-level failure instead of a caller-side rejection.
	"fetch_blocked_url": {OriginUpstream, StageUpstreamResponse, http.StatusBadGateway, typeUpstreamError, "The requested web page is not a public HTTP(S) address that the fetch service may open."},

	// ---- upstream: broken responses and streams --------------------------------
	"upstream_invalid_response": {OriginUpstream, StageStream, http.StatusBadGateway, typeUpstreamError, publicMsgInvalidUpstreamResp},
	"invalid_upstream_response": {OriginUpstream, StageStream, http.StatusBadGateway, typeUpstreamError, publicMsgInvalidUpstreamResp},
	"invalid_upstream_json":     {OriginUpstream, StageStream, http.StatusBadGateway, typeUpstreamError, publicMsgInvalidUpstreamResp},
	"upstream_read_error":       {OriginUpstream, StageStream, http.StatusBadGateway, typeUpstreamError, publicMsgStreamInterrupted},
	"stream_aggregate_error":    {OriginUpstream, StageStream, http.StatusBadGateway, typeUpstreamError, publicMsgStreamInterrupted},
}

// requestValidationError is returned by request validators and translators so a
// failure keeps its precise code and offending field instead of collapsing into
// an opaque translation error.
type requestValidationError struct {
	code  string
	param string
	msg   string
}

func (e *requestValidationError) Error() string { return e.msg }

// invalidRequest builds a validation error with an optional JSON path. The path
// is bounded and stripped of control characters because it also reaches the
// caller-facing message as a "(param: …)" suffix and the process log.
func invalidRequest(code, param, msg string) error {
	return &requestValidationError{code: code, param: sanitizeParam(param), msg: sanitizeValidationMessage(msg)}
}

// invalidRequestf is invalidRequest for messages that enumerate accepted values;
// the format string keeps the caller-facing text in one place.
func invalidRequestf(code, param, format string, args ...any) error {
	return &requestValidationError{code: code, param: sanitizeParam(param), msg: sanitizeValidationMessage(fmt.Sprintf(format, args...))}
}

// maxErrorMessageRunes bounds one caller-facing rejection message. A message
// that long can only come from echoed caller text, never from the fixed texts
// these validators build.
const maxErrorMessageRunes = 1024

// sanitizeParam bounds and cleans a caller-supplied parameter path.
func sanitizeParam(param string) string {
	return clipIdentifier(strings.TrimSpace(param), 128)
}

// sanitizeValidationMessage bounds a rejection message so one request body
// cannot inflate the response or the single-line process log.
func sanitizeValidationMessage(msg string) string {
	if runes := []rune(msg); len(runes) > maxErrorMessageRunes {
		return string(runes[:maxErrorMessageRunes]) + "…"
	}
	return msg
}

// newGatewayError builds a classified error from the registry. Unknown codes
// degrade to an internal gateway failure while preserving the original code for
// diagnosis.
func newGatewayError(code string) *GatewayError {
	spec, ok := errRegistry[code]
	if !ok {
		spec = errSpec{OriginGateway, StageInternal, http.StatusInternalServerError, typeServerError, "Internal gateway error."}
	}
	return &GatewayError{
		Code:    code,
		Origin:  spec.origin,
		Stage:   spec.stage,
		Status:  spec.status,
		Type:    spec.typ,
		Message: spec.message,
		Counted: true,
	}
}

// WithDetail attaches the internal explanation that is logged but never sent.
func (e *GatewayError) WithDetail(detail string) *GatewayError {
	e.Detail = strings.TrimSpace(detail)
	return e
}

// WithParam records which request field caused the failure.
func (e *GatewayError) WithParam(param string) *GatewayError {
	e.Param = strings.TrimSpace(param)
	return e
}

// WithMessage overrides the registry default with request-specific wording.
func (e *GatewayError) WithMessage(msg string) *GatewayError {
	if m := strings.TrimSpace(msg); m != "" {
		e.Message = m
	}
	return e
}

// WithStatus overrides the response status when an account retry remaps it.
func (e *GatewayError) WithStatus(status int) *GatewayError {
	if status > 0 {
		e.Status = status
	}
	return e
}

// WithOrigin overrides the registry origin. Only the router uses it, to label a
// promoted upstream failure that a caller-side code cannot express.
func (e *GatewayError) WithOrigin(origin, stage string) *GatewayError {
	if strings.TrimSpace(origin) != "" {
		e.Origin = origin
	}
	if strings.TrimSpace(stage) != "" {
		e.Stage = stage
	}
	return e
}

// WithUpstream attaches upstream diagnostics.
func (e *GatewayError) WithUpstream(u UpstreamFailure) *GatewayError {
	e.Upstream = &u
	return e
}

// Uncounted marks a rejection decided before routing so it does not inflate the
// key's recorded request totals.
func (e *GatewayError) Uncounted() *GatewayError {
	e.Counted = false
	return e
}

// PublicMessage returns the client-facing message with its origin tag, so a
// message quoted outside this response still identifies who failed.
func (e *GatewayError) PublicMessage() string {
	msg := strings.TrimSpace(e.Message)
	if msg == "" {
		msg = "Request failed."
	}
	if e.Param != "" {
		msg += " (param: " + e.Param + ")"
	}
	return "[" + e.Origin + "] " + msg
}

// Error lets a classified failure travel through the ordinary error plumbing
// (a spliced stream, an aggregation step) without losing its registry row.
func (e *GatewayError) Error() string { return e.DetailText() }

// DetailText returns the internal detail, falling back to the public message.
func (e *GatewayError) DetailText() string {
	if d := strings.TrimSpace(e.Detail); d != "" {
		return d
	}
	return strings.TrimSpace(e.Message)
}

// UpstreamStatus reports the upstream HTTP status when the failure came from
// upstream, so logs can distinguish 400-by-policy from 400-by-modality.
func (e *GatewayError) UpstreamStatus() int {
	if e.Upstream == nil {
		return 0
	}
	return e.Upstream.Status
}

// UpstreamCode reports the upstream error code, when present.
func (e *GatewayError) UpstreamCode() string {
	if e.Upstream == nil {
		return ""
	}
	return e.Upstream.Code
}

// publicDetail returns the error detail as shipped to clients.
func (e *GatewayError) publicDetail() ErrorDetail {
	return ErrorDetail{
		Message:        e.PublicMessage(),
		Type:           e.Type,
		Param:          nullableString(e.Param),
		Code:           nullableString(e.Code),
		Origin:         e.Origin,
		Stage:          e.Stage,
		UpstreamStatus: e.UpstreamStatus(),
	}
}

func nullableString(v string) any {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	return v
}
