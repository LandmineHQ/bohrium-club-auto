package openai

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"bohrium-club-auto/internal/store"
)

const ctxKeyRequestScope ctxKey = "bohrium_request_scope"

// Delay causes attribute a request's latency to the stage that produced it. They
// are persisted so the console can separate an upstream stall from gateway work
// and from a caller that hung up, without re-deriving it from the status code.
const (
	// delayCauseUpstreamSlow means upstream had not produced response headers when
	// the request ended: the wait was upstream's.
	delayCauseUpstreamSlow = "upstream_slow"
	// delayCauseUpstreamBodySlow means upstream answered headers but the caller
	// still received no byte, so the body never became readable.
	delayCauseUpstreamBodySlow = "upstream_body_slow"
	// delayCauseSlowClient means the caller received bytes and then stopped
	// reading before the response completed.
	delayCauseSlowClient = "client_abort"
	// delayCauseGatewaySlow means the gateway's own pre-upstream work dominated.
	delayCauseGatewaySlow = "gateway_slow"
	// delayCauseGenerationSlow means upstream streamed tokens for the bulk of the
	// request, so the duration is token generation rather than a stall.
	delayCauseGenerationSlow = "generation_slow"
	// delayCauseClientUploadSlow means the caller's own request body took most of
	// the request. It is attributed separately because the gateway cannot speed
	// up an upload, and calling it gateway work would send an operator after a
	// stall that does not exist.
	delayCauseClientUploadSlow = "client_upload_slow"
)

// failFormat selects how a classified failure is written back to the caller.
type failFormat int

const (
	// failJSON writes a fresh JSON error envelope.
	failJSON failFormat = iota
	// failCommittedJSON appends to an already committed non-streaming response.
	failCommittedJSON
	// failChatSSE appends an SSE error chunk to a committed chat stream.
	failChatSSE
	// failResponsesSSE appends a response.failed event to a committed stream.
	failResponsesSSE
	// failSilent records the failure without writing a body, for callers that
	// already disconnected.
	failSilent
)

// failOptions carries the few call-site specifics the writer cannot infer.
type failOptions struct {
	Format       failFormat
	ResponsesReq *ResponsesRequest
	ModelID      string
}

// requestScope is the per-request record shared by the middleware, handlers, and
// the single error writer. It owns the request ID, the captured evidence, and the
// failover attempt chain, so a failure can be described without re-plumbing
// arguments through every call.
type requestScope struct {
	gw       *Gateway
	id       string
	endpoint string
	method   string
	start    time.Time

	stream      bool
	keyID       string
	keyName     string
	clientIP    string
	userAgent   string
	model       string
	upstreamAPI string
	accountID   string
	accountLbl  string
	routingMode string
	counted     bool
	// keepaliveCommitted records that the keepalive already sent HTTP 200 and a
	// whitespace byte, so a later failure could no longer choose its status line.
	keepaliveCommitted bool

	tel      reqTelemetry
	attempts []attemptRecord
	failed   bool
	// Timing marks attribute latency to a stage: upstreamStart ends the gateway's
	// own work (decode, routing, admission preflight); upstreamHeader is when the
	// upstream returned headers; firstByte is when the gateway first wrote to the
	// caller. A zero mark means that stage never completed.
	//
	// These marks are written by keepalive goroutines as well as by the handler,
	// so they are guarded: the stream keepalive writes firstByte while the
	// handler is still running, and the race detector treats an unguarded
	// check-then-set as a real race.
	timingMu       sync.Mutex
	upstreamStart  time.Time
	upstreamHeader time.Time
	firstByte      time.Time
	// upstreamCalled distinguishes "the gateway had not called upstream yet" from
	// "it called upstream less than a millisecond after the request started".
	upstreamCalled bool
	// firstUpstreamStart is written once, when the first attempt reaches the
	// upstream. The gateway stage is measured to it rather than to the current
	// attempt's start, because a failover overwrites upstreamStart and would
	// otherwise charge the first attempt's upstream wait to the gateway.
	firstUpstreamStart time.Time
	// upstreamWaitTotal sums each attempt's wait up to its own headers, so a
	// request that failed over reports all the time it spent waiting instead of
	// only the last attempt's.
	upstreamWaitTotal time.Duration
	// bodyReadAt ends the caller's own upload. Stage lengths are measured from it,
	// so a slow request body is not reported as gateway work.
	bodyReadAt time.Time
	// firstPayload is the first byte of actual response content. firstByte is set
	// as soon as the gateway flushes response headers, which for SSE happens
	// before any token exists; the distinction is what lets a body stall be told
	// apart from a caller that stopped reading mid-stream.
	firstPayload time.Time
	// usage and firstTokenMs carry what a stream observed before it broke, so a
	// failed row still meters the tokens the upstream already produced.
	usage        UsageMetrics
	firstTokenMs int64

	// Evidence inputs are retained cheaply and only turned into a snapshot when
	// a failure actually occurs; see buildEvidence.
	inMeta     inboundMeta
	inMetaSet  bool
	rawInbound []byte
	upPath     string
	upExec     string
	upTrace    string
	rawPayload []byte
	inbound    *inboundCapture
	upReq      *upstreamRequestCapture
	upResp     *upstreamResponseCapture
}

// withRequestScope installs the per-request record.
func withRequestScope(ctx context.Context, sc *requestScope) context.Context {
	return context.WithValue(ctx, ctxKeyRequestScope, sc)
}

// scopeFrom returns the per-request record, if one was installed.
func scopeFrom(ctx context.Context) *requestScope {
	if ctx == nil {
		return nil
	}
	if sc, ok := ctx.Value(ctxKeyRequestScope).(*requestScope); ok {
		return sc
	}
	return nil
}

// requestScopeMiddleware creates the per-request record and publishes the local
// request ID on every response, including errors.
func (g *Gateway) requestScopeMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sc := &requestScope{
			gw:        g,
			id:        RandomID("req_"),
			endpoint:  r.URL.Path,
			method:    r.Method,
			start:     time.Now(),
			clientIP:  extractClientIP(r),
			userAgent: strings.TrimSpace(r.Header.Get("User-Agent")),
			counted:   true,
		}
		w.Header().Set("X-Request-Id", sc.id)
		next.ServeHTTP(w, r.WithContext(withRequestScope(r.Context(), sc)))
	})
}

// stamp attaches scope identity to a successfully recorded request row.
func (sc *requestScope) stamp(entry *RequestLogEntry) {
	if sc == nil || entry == nil {
		return
	}
	entry.ID = sc.id
	entry.RequestGroup = sc.id
	entry.Uncounted = !sc.counted
}

// setTelemetry records the telemetry snapshot that the final write will use.
func (sc *requestScope) setTelemetry(tel reqTelemetry) {
	if sc != nil {
		sc.tel = tel
	}
}

// setStream records whether the caller asked for a stream.
func (sc *requestScope) setStream(stream bool) {
	if sc != nil {
		sc.stream = stream
	}
}

// setKeyIdentity records the authenticated caller key.
func (sc *requestScope) setKeyIdentity(id, name string) {
	if sc == nil {
		return
	}
	sc.keyID, sc.keyName = id, name
}

// setRoute records the account chosen for the current attempt.
func (sc *requestScope) setRoute(decision *RouteDecision) {
	if sc == nil || decision == nil {
		return
	}
	sc.accountID = decision.Account.ID
	sc.accountLbl = decision.Account.DisplayName()
	sc.routingMode = decision.Mode
}

// setUpstream records the resolved upstream protocol and model.
func (sc *requestScope) setUpstream(upstreamAPI, modelID string) {
	if sc == nil {
		return
	}
	if upstreamAPI != "" {
		sc.upstreamAPI = upstreamAPI
	}
	if modelID != "" {
		sc.model = modelID
	}
}

// rememberInbound retains the caller body and metadata so a later failure can
// describe the request. Nothing is parsed here: the success path stays free.
func (sc *requestScope) rememberInbound(r *http.Request, body []byte) {
	if sc == nil {
		return
	}
	sc.inMeta = inboundMetaFromRequest(r)
	sc.inMetaSet = true
	sc.rawInbound = body
}

// rememberInboundMeta records the caller metadata without retaining the body.
// It is used for bodies that are streamed (multipart uploads) or too large to
// keep in memory, so failed-request evidence still names method, path, query,
// content type, and declared length.
func (sc *requestScope) rememberInboundMeta(r *http.Request) {
	if sc == nil {
		return
	}
	sc.inMeta = inboundMetaFromRequest(r)
	sc.inMetaSet = true
}

// rememberUpstreamRequest retains the exact payload sent upstream for the same
// reason: it is only summarized if the request fails.
func (sc *requestScope) rememberUpstreamRequest(subPath string, payload []byte, execHeader, traceparent string) {
	if sc == nil {
		return
	}
	sc.upPath = subPath
	sc.rawPayload = payload
	sc.upExec = execHeader
	sc.upTrace = traceparent
}

// setUsage records the token usage and first-token latency observed before a
// failure, so the failure row keeps the quota and latency accounting main kept.
func (sc *requestScope) setUsage(usage UsageMetrics, firstTokenMs int64) {
	if sc == nil {
		return
	}
	sc.usage = usage
	sc.firstTokenMs = firstTokenMs
}

// clearUpstreamResponse drops the previous attempt's upstream capture so a later
// transport failure cannot inherit an earlier attempt's status or body.
func (sc *requestScope) clearUpstreamResponse() {
	if sc != nil {
		sc.upResp = nil
	}
}

// setUpstreamExecution records the execution header actually sent upstream so a
// failed native call still shows its session/run/call identity.
func (sc *requestScope) setUpstreamExecution(execHeader, traceparent string) {
	if sc == nil {
		return
	}
	sc.upExec = execHeader
	if traceparent != "" {
		sc.upTrace = traceparent
	}
}

// buildEvidence turns the retained inputs into the stored snapshot. It is called
// once, from the failure path, and is a no-op when capture is disabled.
func (sc *requestScope) buildEvidence() {
	if sc == nil || sc.gw == nil {
		return
	}
	mode, maxBytes := sc.gw.capturePolicy()
	if mode == captureOff {
		return
	}
	if sc.inbound == nil && sc.inMetaSet {
		sc.inbound = newInboundCapture(sc.inMeta, sc.rawInbound, mode, maxBytes)
	}
	if sc.upReq == nil && sc.rawPayload != nil {
		sc.upReq = newUpstreamRequestCapture(sc.upPath, sc.rawPayload, sc.upExec, sc.upTrace, mode, maxBytes)
	}
}

// captureUpstreamResponse stores the upstream status and a bounded body excerpt.
func (sc *requestScope) captureUpstreamResponse(resp *http.Response, body []byte) {
	if sc == nil || sc.gw == nil || resp == nil {
		return
	}
	mode, _ := sc.gw.capturePolicy()
	if mode == captureOff {
		return
	}
	capture := &upstreamResponseCapture{
		Status:      resp.StatusCode,
		RequestID:   extractUpstreamRequestID(resp),
		ContentType: strings.TrimSpace(resp.Header.Get("Content-Type")),
		RetryAfter:  strings.TrimSpace(resp.Header.Get("Retry-After")),
	}
	if mode == captureFull {
		capture.BodyExcerpt, capture.Truncated = upstreamExcerpt(body)
	}
	sc.upResp = capture
}

// markKeepaliveCommitted records that the response status line is already on the
// wire, so a later failure cannot choose its status and the log can prove it.
func (sc *requestScope) markKeepaliveCommitted() {
	if sc == nil {
		return
	}
	sc.keepaliveCommitted = true
}

// noteAttempt appends one failed failover attempt to the request chain.
func (sc *requestScope) noteAttempt(e *GatewayError, started time.Time) {
	if sc == nil || e == nil {
		return
	}
	sc.attempts = append(sc.attempts, attemptRecord{
		Attempt:        len(sc.attempts) + 1,
		AccountID:      sc.accountID,
		AccountLabel:   sc.accountLbl,
		RoutingMode:    sc.routingMode,
		UpstreamAPI:    sc.upstreamAPI,
		Model:          sc.model,
		Status:         e.Status,
		Origin:         e.Origin,
		Stage:          e.Stage,
		Code:           e.Code,
		UpstreamStatus: e.UpstreamStatus(),
		UpstreamCode:   e.UpstreamCode(),
		DurationMs:     time.Since(started).Milliseconds(),
		Detail:         truncateText(e.DetailText(), 1024),
	})
}

// rawErrorCode is a small helper for building ad-hoc classification.
func upstreamErrorFrom(status int, body []byte) *GatewayError {
	return classifyUpstreamError(status, body)
}

// markUpstreamStart records that the gateway finished its own work and is about to
// call upstream, so the wait that follows belongs to the upstream, not the gateway.
// It also clears the previous attempt's header mark: after a failover, the wait
// that follows belongs to the new attempt, and inheriting an earlier header would
// report the new attempt as answered when it never answered.
func (sc *requestScope) markUpstreamStart() {
	sc.markUpstreamStartAt(time.Now())
}

// markUpstreamStartAt is markUpstreamStart with an explicit clock, so a test can
// reproduce a failover without sleeping through it.
func (sc *requestScope) markUpstreamStartAt(now time.Time) {
	if sc == nil {
		return
	}
	sc.timingMu.Lock()
	sc.upstreamStart = now
	if sc.firstUpstreamStart.IsZero() {
		sc.firstUpstreamStart = now
	}
	sc.upstreamCalled = true
	sc.upstreamHeader = time.Time{}
	sc.timingMu.Unlock()
}

// markUpstreamHeader records when the upstream response headers arrived, which is
// the first moment the gateway could know whether upstream accepted the request.
func (sc *requestScope) markUpstreamHeader() {
	sc.markUpstreamHeaderAt(time.Now())
}

// markUpstreamHeaderAt is markUpstreamHeader with an explicit clock.
func (sc *requestScope) markUpstreamHeaderAt(now time.Time) {
	if sc == nil {
		return
	}
	sc.timingMu.Lock()
	// Accumulate this attempt's wait before moving the mark, so a failover keeps
	// the time the earlier attempts spent waiting for an upstream that never
	// answered.
	if !sc.upstreamStart.IsZero() && now.After(sc.upstreamStart) {
		sc.upstreamWaitTotal += now.Sub(sc.upstreamStart)
	}
	sc.upstreamHeader = now
	sc.timingMu.Unlock()
}

// markBodyRead records that the caller's request body has been fully read. The
// gateway's own work starts here, not when the connection opened: a large upload
// on a slow link would otherwise be reported as a gateway stall.
func (sc *requestScope) markBodyRead() {
	sc.markBodyReadAt(time.Now())
}

// markBodyReadAt is markBodyRead with an explicit clock.
func (sc *requestScope) markBodyReadAt(now time.Time) {
	if sc == nil {
		return
	}
	sc.timingMu.Lock()
	if sc.bodyReadAt.IsZero() {
		sc.bodyReadAt = now
	}
	sc.timingMu.Unlock()
}

// markBodyReadFromCtx records the end of the caller's upload for the request
// owning ctx, so handlers do not have to thread the scope through.
func markBodyReadFromCtx(ctx context.Context) {
	if sc := scopeFrom(ctx); sc != nil {
		sc.markBodyRead()
	}
}

// markFirstByte records the first byte the gateway wrote to the caller. A failure
// with no first byte never reached the caller at all. The check and the set share
// one critical section because several keepalive goroutines can reach it at once.
func (sc *requestScope) markFirstByte() {
	sc.markFirstByteAt(time.Now())
}

// markFirstByteAt is markFirstByte with an explicit clock.
func (sc *requestScope) markFirstByteAt(now time.Time) {
	if sc == nil {
		return
	}
	sc.timingMu.Lock()
	if sc.firstByte.IsZero() {
		sc.firstByte = now
	}
	sc.timingMu.Unlock()
}

// markCallerByteFromCtx records the first caller byte for the request owning ctx.
// Keepalive and stream writers call it so the timing split does not need the
// scope threaded through every write path.
func markCallerByteFromCtx(ctx context.Context) {
	if sc := scopeFrom(ctx); sc != nil {
		sc.markFirstByte()
	}
}

// markPayload records the first byte of response content. It is separate from the
// first byte because an SSE response sends its headers long before the upstream
// produces a token.
func (sc *requestScope) markPayload() {
	sc.markPayloadAt(time.Now())
}

// markPayloadAt is markPayload with an explicit clock.
func (sc *requestScope) markPayloadAt(now time.Time) {
	if sc == nil {
		return
	}
	sc.timingMu.Lock()
	if sc.firstPayload.IsZero() {
		sc.firstPayload = now
	}
	sc.timingMu.Unlock()
}

// markPayloadFromCtx records the first content byte for the request owning ctx.
func markPayloadFromCtx(ctx context.Context) {
	if sc := scopeFrom(ctx); sc != nil {
		sc.markPayload()
	}
}

// markSingleShotResponse records a response the gateway is about to write in one
// piece. Buffer-and-write paths have no stream to observe, so without this their
// rows would report that the caller never received a byte.
func (sc *requestScope) markSingleShotResponse() {
	if sc == nil {
		return
	}
	sc.markFirstByte()
	sc.markPayload()
}

// timingSnapshot is one consistent read of the marks. Callers must not read the
// fields directly: keepalive goroutines write them while the handler runs.
type timingSnapshot struct {
	called         bool
	anchor         time.Time
	upstreamStart  time.Time
	upstreamHeader time.Time
	firstByte      time.Time
	firstPayload   time.Time
	upstreamWait   time.Duration
}

// timingSnapshot takes the marks under one lock so a verdict cannot be derived from
// a half-updated set.
func (sc *requestScope) snapshot() timingSnapshot {
	if sc == nil {
		return timingSnapshot{}
	}
	sc.timingMu.Lock()
	defer sc.timingMu.Unlock()
	snap := timingSnapshot{
		called:         sc.upstreamCalled,
		anchor:         sc.start,
		upstreamStart:  sc.firstUpstreamStart,
		upstreamHeader: sc.upstreamHeader,
		firstByte:      sc.firstByte,
		firstPayload:   sc.firstPayload,
		upstreamWait:   sc.upstreamWaitTotal,
	}
	// The caller's upload is not gateway work, so every stage is measured from the
	// moment the body was read rather than from connection open.
	if !sc.bodyReadAt.IsZero() {
		snap.anchor = sc.bodyReadAt
	}
	return snap
}

// timingSplit projects the marks onto a persisted record. routerMs and
// upstreamWaitMs are stage lengths; firstByteMs is an absolute time-to-first-byte
// from the request start. Each is reported only when the stage was reached, so a
// zero upstream wait means the upstream never answered rather than "answered
// instantly".
func (sc *requestScope) timingSplit() (routerMs, upstreamWaitMs, firstByteMs int64) {
	snap := sc.snapshot()
	if !snap.upstreamStart.IsZero() && snap.upstreamStart.After(snap.anchor) {
		routerMs = snap.upstreamStart.Sub(snap.anchor).Milliseconds()
	}
	upstreamWaitMs = snap.upstreamWait.Milliseconds()
	if !snap.firstByte.IsZero() && sc != nil {
		firstByteMs = snap.firstByte.Sub(sc.start).Milliseconds()
	}
	return
}

// delayCauseMinDurationMs is the floor below which a request is simply fast and no
// stage is worth naming. Attribution answers "why was this slow", not "where did
// 200ms go".
const delayCauseMinDurationMs = 1000

// delayCause names the stage that consumed the request's latency, so the console
// can separate "the upstream was slow" from "the gateway was slow" and from "the
// caller gave up". It is derived, never guessed from the status code.
func delayCause(sc *requestScope, status int, durationMs int64) string {
	if sc == nil {
		return ""
	}
	snap := sc.snapshot()
	// Stage lengths, not cumulative marks: gateway work that finished early is
	// already over when upstream is called, so it cannot be charged to it, and a
	// failover's later attempt cannot charge the first attempt's wait to the
	// gateway.
	uploadMs := int64(0)
	if sc != nil {
		if !snap.anchor.Equal(sc.start) {
			uploadMs = snap.anchor.Sub(sc.start).Milliseconds()
		}
	}
	gatewayMs := int64(0)
	if !snap.upstreamStart.IsZero() && snap.upstreamStart.After(snap.anchor) {
		gatewayMs = snap.upstreamStart.Sub(snap.anchor).Milliseconds()
	}
	upstreamMs := snap.upstreamWait.Milliseconds()
	postMs := durationMs - uploadMs - gatewayMs - upstreamMs
	if postMs < 0 {
		postMs = 0
	}
	if status == statusClientClosedRequest {
		switch {
		case !snap.called:
			// The caller gave up before the gateway ever called upstream. Name the
			// stage that was actually running, and stay silent when the request was
			// short enough that no stage is worth blaming.
			if durationMs < delayCauseMinDurationMs {
				return ""
			}
			// Only a measured upload can be named; with no body mark the upload
			// stage is simply not part of this request, not a zero-length winner.
			if uploadMs > 0 && uploadMs >= gatewayMs {
				return delayCauseClientUploadSlow
			}
			return delayCauseGatewaySlow
		case snap.upstreamHeader.IsZero():
			// Still waiting for headers when the caller left: the wait was upstream's
			// regardless of how long the caller's own upload took.
			return delayCauseUpstreamSlow
		case snap.firstPayload.IsZero():
			// Headers arrived, but no content byte ever did, so the body never became
			// readable and the caller's departure is not the cause.
			return delayCauseUpstreamBodySlow
		default:
			return delayCauseSlowClient
		}
	}
	if status < 200 || status >= 300 {
		return ""
	}
	if durationMs < delayCauseMinDurationMs {
		return ""
	}
	if !snap.called || snap.upstreamHeader.IsZero() {
		return ""
	}
	// Name the longest stage, so a four-way split still yields a verdict.
	switch {
	case uploadMs > 0 && uploadMs >= gatewayMs && uploadMs >= upstreamMs && uploadMs >= postMs:
		return delayCauseClientUploadSlow
	case gatewayMs >= upstreamMs && gatewayMs >= postMs:
		return delayCauseGatewaySlow
	case upstreamMs >= postMs:
		return delayCauseUpstreamSlow
	default:
		return delayCauseGenerationSlow
	}
}

// fail is the single writer for every /v1/* failure. It labels the response,
// persists the usage row and the evidence event, and emits one process log line.
func (g *Gateway) fail(w http.ResponseWriter, ctx context.Context, e *GatewayError, opts failOptions) {
	if e == nil {
		e = newGatewayError("internal_error")
	}
	sc := scopeFrom(ctx)
	if sc != nil && sc.failed {
		return
	}
	if sc != nil {
		sc.failed = true
		if e.Upstream == nil && sc.upResp != nil && sc.upResp.Status >= 400 {
			e.WithUpstream(UpstreamFailure{Status: sc.upResp.Status, RequestID: sc.upResp.RequestID})
		}
		// Evidence is materialized here, on the failure path only.
		sc.buildEvidence()
	}

	detail := e.publicDetail()
	if sc != nil {
		detail.RequestID = sc.id
	}
	if shouldExposeDebug(ctx) && sc != nil {
		detail.Debug = sc.debugPayload(e)
	}

	committed := opts.Format != failJSON
	if opts.Format != failSilent && !committed {
		w.Header().Set("X-Bohrium-Error-Origin", e.Origin)
		w.Header().Set("X-Bohrium-Error-Stage", e.Stage)
		w.Header().Set("X-Bohrium-Error-Code", e.Code)
	}
	// A caller that already went away must not be written to; the row still records it.
	if e.Code == "client_disconnected" {
		opts.Format = failSilent
	}

	switch opts.Format {
	case failChatSSE:
		writeChatSSEError(w, detail)
	case failResponsesSSE:
		req := opts.ResponsesReq
		if req == nil {
			req = &ResponsesRequest{}
		}
		writeResponsesSSEError(w, req, opts.ModelID, detail)
	case failCommittedJSON:
		writeErrorEnvelope(w, e.Status, detail, true)
	case failSilent:
		// Caller is gone; record only.
	default:
		writeErrorEnvelope(w, e.Status, detail, false)
	}

	g.recordFailureScope(ctx, sc, e, detail)
}

// record stamps scope identity onto a successful row and persists it.
func (g *Gateway) record(sc *requestScope, entry RequestLogEntry) {
	if g == nil || g.respDir == nil {
		return
	}
	if sc != nil {
		sc.stamp(&entry)
		sc.applyTimingSplit(&entry)
	}
	g.respDir.RecordRequest(entry)
}

// debugPayload exposes full internals to admin-authenticated console calls only.
func (sc *requestScope) debugPayload(e *GatewayError) *ErrorDebug {
	debug := &ErrorDebug{
		Detail:   e.DetailText(),
		Attempts: append([]attemptRecord(nil), sc.attempts...),
	}
	if e.Upstream != nil {
		debug.UpstreamStatus = e.Upstream.Status
		debug.UpstreamCode = e.Upstream.Code
		debug.UpstreamType = e.Upstream.Type
	}
	return debug
}

// recordFailureScope persists the usage row, the evidence event, and the log line.
func (g *Gateway) recordFailureScope(ctx context.Context, sc *requestScope, e *GatewayError, detail ErrorDetail) {
	var (
		keyID, keyName string
		endpoint       = ""
		model          string
		stream         bool
		start          = time.Now()
		tel            reqTelemetry
		attempts       []attemptRecord
		requestID      = detail.RequestID
		inbound        *inboundCapture
		upReq          *upstreamRequestCapture
		upResp         *upstreamResponseCapture
		accountID      string
		accountLbl     string
		routingMode    string
		upstreamAPI    string
		counted        = e.Counted
		usage          UsageMetrics
		firstTokenMs   int64
	)
	if sc != nil {
		keyID, keyName = sc.keyID, sc.keyName
		endpoint = sc.endpoint
		model = sc.model
		stream = sc.stream
		start = sc.start
		tel = sc.tel
		attempts = sc.attempts
		inbound = sc.inbound
		upReq, upResp = sc.upReq, sc.upResp
		accountID, accountLbl, routingMode = sc.accountID, sc.accountLbl, sc.routingMode
		upstreamAPI = sc.upstreamAPI
		counted = counted && sc.counted
		usage, firstTokenMs = sc.usage, sc.firstTokenMs
	}
	if keyID == "" {
		keyID, keyName = apiKeyIdentityFromCtx(ctx)
	}
	if requestID == "" {
		requestID = RandomID("req_")
	}

	entry := buildLogEntry(keyID, keyName, endpoint, upstreamAPI, model, nil, stream, e.Status, start, firstTokenMs, usage, e.DetailText(), tel)
	entry.ID = requestID
	if sc != nil {
		sc.applyTimingSplit(&entry)
	}
	entry.RequestGroup = requestID
	entry.AccountID = accountID
	entry.AccountLabel = accountLbl
	entry.RoutingMode = routingMode
	entry.ErrorOrigin = e.Origin
	entry.ErrorStage = e.Stage
	entry.ErrorCode = e.Code
	entry.UpstreamStatus = e.UpstreamStatus()
	entry.UpstreamCode = e.UpstreamCode()
	entry.Uncounted = !counted
	// 1-based ordinal of the attempt that produced this row; native failover rows
	// carry their own ordinal, so the pair (request_group, attempt_index) is unique.
	entry.AttemptIndex = len(attempts) + 1
	if g.respDir != nil {
		_, budget := g.capturePolicy()
		reqJSON, upReqJSON, upRespJSON, chainJSON := marshalEvidence(inbound, upReq, upResp, attempts, budget)
		g.respDir.RecordRequest(entry)
		if reqJSON != "" || upReqJSON != "" || upRespJSON != "" || chainJSON != "" {
			g.respDir.RecordErrorEvent(store.GatewayErrorEvent{
				RequestID:            requestID,
				CreatedAt:            start.UTC(),
				Origin:               e.Origin,
				Stage:                e.Stage,
				Code:                 e.Code,
				RequestJSON:          reqJSON,
				UpstreamRequestJSON:  upReqJSON,
				UpstreamResponseText: upRespJSON,
				AttemptChainJSON:     chainJSON,
			})
		}
	}

	logGatewayFailure(sc, e, detail, accountLbl, upstreamAPI, model, endpoint, stream)
}

// marshalEvidence renders the four evidence documents under one shared budget so
// a single failed request cannot write two full-size payloads. When the total
// exceeds the budget the redacted body excerpts are dropped first; the structural
// summaries and the attempt chain always survive.
func marshalEvidence(inbound *inboundCapture, upReq *upstreamRequestCapture, upResp *upstreamResponseCapture, attempts []attemptRecord, budget int) (reqJSON, upReqJSON, upRespJSON, chainJSON string) {
	reqJSON = marshalCapture(inbound)
	upReqJSON = marshalCapture(upReq)
	upRespJSON = marshalCapture(upResp)
	chainJSON = marshalCapture(attempts)
	if budget <= 0 {
		return
	}
	total := len(reqJSON) + len(upReqJSON) + len(upRespJSON) + len(chainJSON)
	if total <= budget {
		return
	}
	// Drop the heaviest optional content first and keep the summaries.
	if inbound != nil {
		inbound.BodyExcerpt = ""
		reqJSON = marshalCapture(inbound)
	}
	if upReq != nil {
		upReq.PayloadExcerpt = ""
		upReqJSON = marshalCapture(upReq)
	}
	total = len(reqJSON) + len(upReqJSON) + len(upRespJSON) + len(chainJSON)
	if total > budget && upResp != nil {
		upResp.BodyExcerpt = ""
		upRespJSON = marshalCapture(upResp)
		total = len(reqJSON) + len(upReqJSON) + len(upRespJSON) + len(chainJSON)
	}
	if total <= budget {
		return
	}
	// Last resort: bound each document so the row can never exceed the budget.
	fields := []*string{&reqJSON, &upReqJSON, &upRespJSON, &chainJSON}
	for total > budget {
		largest := -1
		for i, f := range fields {
			if largest < 0 || len(*f) > len(*fields[largest]) {
				largest = i
			}
		}
		if largest < 0 || len(*fields[largest]) == 0 {
			break
		}
		target := fields[largest]
		*target = truncateText(*target, len(*target)*3/4)
		total = len(reqJSON) + len(upReqJSON) + len(upRespJSON) + len(chainJSON)
	}
	return reqJSON, upReqJSON, upRespJSON, chainJSON
}

func marshalCapture(v any) string {
	if v == nil {
		return ""
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(raw)
}

// logGatewayFailure emits one structured line per failure so `docker logs` can
// answer "who failed" without opening the database.
func logGatewayFailure(sc *requestScope, e *GatewayError, detail ErrorDetail, account, upstreamAPI, model, endpoint string, stream bool) {
	attrs := []any{
		"req_id", detail.RequestID,
		"origin", e.Origin,
		"stage", e.Stage,
		"code", e.Code,
		"endpoint", endpoint,
		"model", model,
		"status", e.Status,
		"stream", stream,
		"msg", detail.Message,
	}
	if sc != nil {
		attrs = append(attrs, "attempt", len(sc.attempts)+1, "dur_ms", time.Since(sc.start).Milliseconds(), "client", sc.clientIP)
		// Whether bytes were already on the wire separates "the caller aborted a
		// silent connection" from "the caller's own deadline expired", which a
		// bare 499 cannot tell apart.
		if sc.keepaliveCommitted {
			attrs = append(attrs, "keepalive", "committed")
		}
	}
	if account != "" {
		attrs = append(attrs, "account", account)
	}
	if upstreamAPI != "" {
		attrs = append(attrs, "upstream_api", upstreamAPI)
	}
	if st := e.UpstreamStatus(); st != 0 {
		attrs = append(attrs, "upstream_status", st)
	}
	if c := e.UpstreamCode(); c != "" {
		attrs = append(attrs, "upstream_code", c)
	}
	if p := strings.TrimSpace(e.Param); p != "" {
		attrs = append(attrs, "param", p)
	}
	if d := strings.TrimSpace(e.Detail); d != "" && e.Origin == OriginGateway {
		attrs = append(attrs, "detail", truncateText(d, 512))
	}
	if e.Status >= 500 {
		slog.Error("gateway request failed", attrs...)
		return
	}
	slog.Warn("gateway request failed", attrs...)
}

// shouldExposeDebug reports whether the caller may receive internal diagnostics
// (only the admin-authenticated console playground sets it).
func shouldExposeDebug(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(ctxKeyExposeDebug).(bool)
	return v
}
