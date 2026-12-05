package openai

import (
	"testing"
	"time"
)

// scopeWithMarks builds a scope in the state the production code would reach,
// going through the real mark methods so tests exercise the same guarded writes a
// live request does. A test that assigned the fields directly would bypass the
// "upstream was called" flag and could pass while the live path misbehaved.
//
// uploadAt models the caller's own request body: when non-zero the stage lengths
// are measured from it, matching a handler that stamped markBodyRead.
// marks describes one request's stage timestamps relative to its start. Using a
// struct keeps a test readable when it needs only some of the stages.
type marks struct {
	upload    time.Duration
	router    time.Duration
	header    time.Duration
	firstByte time.Duration
	payload   time.Duration
}

func scopeWithMarks(t *testing.T, m marks) *requestScope {
	t.Helper()
	sc := &requestScope{start: time.Now()}
	base := sc.start
	if m.upload > 0 {
		sc.markBodyReadAt(base.Add(m.upload))
	}
	if m.router > 0 {
		sc.markUpstreamStartAt(base.Add(m.router))
	}
	if m.header > 0 {
		sc.markUpstreamHeaderAt(base.Add(m.header))
	}
	if m.firstByte > 0 {
		sc.markFirstByteAt(base.Add(m.firstByte))
	}
	if m.payload > 0 {
		sc.markPayloadAt(base.Add(m.payload))
	}
	return sc
}

// TestTimingSplitAttributesStages pins the arithmetic that turns the marks into
// the persisted split. Each stage must be reported as a length, and an unreached
// stage must stay zero so "never responded" cannot be confused with "responded
// instantly".
func TestTimingSplitAttributesStages(t *testing.T) {
	sc := &requestScope{start: time.Now()}
	if r, w, b := sc.timingSplit(); r != 0 || w != 0 || b != 0 {
		t.Fatalf("untouched scope split = (%d, %d, %d), want all zero", r, w, b)
	}

	sc = scopeWithMarks(t, marks{router: 300 * time.Millisecond, header: 2 * time.Second, firstByte: 2500 * time.Millisecond})
	r, w, b := sc.timingSplit()
	if r != 300 {
		t.Fatalf("routerMs = %d, want 300", r)
	}
	if w != 1700 {
		t.Fatalf("upstreamWaitMs = %d, want 1700 (header minus upstream start)", w)
	}
	if b != 2500 {
		t.Fatalf("firstByteMs = %d, want 2500", b)
	}

	// A second mark must not move the first byte: it is a first-write timestamp.
	sc.markFirstByte()
	sc.timingMu.Lock()
	gotFirst := sc.firstByte.Sub(sc.start)
	sc.timingMu.Unlock()
	if gotFirst != 2500*time.Millisecond {
		t.Fatalf("first byte moved on re-mark: %v", gotFirst)
	}
}

// TestMarkUpstreamStartClearsHeader keeps a failover honest. A retry begins after
// an earlier attempt may already have received headers, so the new attempt must
// start unmarked; otherwise the split reports the second attempt as answered when
// it never answered.
func TestMarkUpstreamStartClearsHeader(t *testing.T) {
	sc := &requestScope{start: time.Now()}
	sc.markUpstreamStart()
	sc.markUpstreamHeader()
	snap := sc.snapshot()
	if snap.upstreamHeader.IsZero() {
		t.Fatal("header mark was not recorded")
	}
	sc.markUpstreamStart()
	snap = sc.snapshot()
	if !snap.called {
		t.Fatal("upstreamCall flag was not set")
	}
	if !snap.upstreamHeader.IsZero() {
		t.Fatal("markUpstreamStart did not clear the previous attempt's header mark")
	}
	// The request's gateway stage must still be measured to the first attempt:
	// moving the anchor on failover would charge the first attempt's upstream wait
	// to the gateway.
	if snap.upstreamStart.IsZero() {
		t.Fatal("first upstream start was not retained across failover")
	}
}

// TestFailoverKeepsFirstAttemptWait is the regression test for a failover that
// hides where the time went: attempt 1 waits 18s for an upstream that then
// rejects it, attempt 2 answers quickly. The verdict must name the upstream, not
// the gateway.
func TestFailoverKeepsFirstAttemptWait(t *testing.T) {
	sc := &requestScope{start: time.Now()}
	base := sc.start

	// Attempt 1: gateway work ends at 100ms, upstream never answered, fails at 18s.
	sc.markUpstreamStartAt(base.Add(100 * time.Millisecond))
	sc.timingMu.Lock()
	sc.upstreamWaitTotal += 17900 * time.Millisecond
	sc.timingMu.Unlock()

	// Attempt 2: starts at 18s, headers at 18.2s, body completes at 18.6s.
	sc.markUpstreamStartAt(base.Add(18 * time.Second))
	sc.markUpstreamHeaderAt(base.Add(18200 * time.Millisecond))

	routerMs, upstreamWaitMs, _ := sc.timingSplit()
	if routerMs != 100 {
		t.Fatalf("routerMs = %d, want 100 (measured to the first attempt)", routerMs)
	}
	if upstreamWaitMs != 18100 {
		t.Fatalf("upstreamWaitMs = %d, want 18100 (both attempts' waits)", upstreamWaitMs)
	}
	if got := delayCause(sc, 200, 18600); got != delayCauseUpstreamSlow {
		t.Fatalf("delayCause = %q, want %q", got, delayCauseUpstreamSlow)
	}
}

// TestDelayCauseIgnoresUpload pins that a slow request body is not gateway work.
// The caller's own upload time is subtracted before any stage is compared, and a
// request dominated by it is named after the caller.
func TestDelayCauseIgnoresUpload(t *testing.T) {
	// Upload 0-5s, gateway 5-5.1s, upstream 5.1-5.6s, body 5.6-6s.
	sc := scopeWithMarks(t, marks{upload: 5 * time.Second, router: 5100 * time.Millisecond, header: 5600 * time.Millisecond})
	routerMs, upstreamWaitMs, _ := sc.timingSplit()
	if routerMs != 100 {
		t.Fatalf("routerMs = %d, want 100: the upload must not count as gateway work", routerMs)
	}
	if upstreamWaitMs != 500 {
		t.Fatalf("upstreamWaitMs = %d, want 500", upstreamWaitMs)
	}
	if got := delayCause(sc, 200, 6000); got != delayCauseClientUploadSlow {
		t.Fatalf("delayCause = %q, want %q", got, delayCauseClientUploadSlow)
	}
}

// TestDelayCauseSeparation is the regression test for the reported incident: a
// caller that hung up while upstream had not answered must be attributed to the
// upstream, not reported as a gateway fault, and a caller that received bytes
// must be attributed to the caller.
func TestDelayCauseSeparation(t *testing.T) {
	cases := []struct {
		name        string
		noUpstream  bool
		headerAt    time.Duration
		firstByteAt time.Duration
		status      int
		durationMs  int64
		want        string
	}{
		{
			name:       "caller aborted while upstream never answered",
			headerAt:   0,
			status:     statusClientClosedRequest,
			durationMs: 19450,
			want:       delayCauseUpstreamSlow,
		},
		{
			name:       "caller aborted after headers but before any byte",
			headerAt:   2 * time.Second,
			status:     statusClientClosedRequest,
			durationMs: 19450,
			want:       delayCauseUpstreamBodySlow,
		},
		{
			name:       "caller aborted before the upstream call was even issued",
			noUpstream: true,
			status:     statusClientClosedRequest,
			durationMs: 800,
			// Too short to blame any stage: naming the gateway here would send an
			// operator after a stall that lasted 0.8s.
			want: "",
		},
		{
			name:       "caller aborted during gateway work long enough to name",
			noUpstream: true,
			status:     statusClientClosedRequest,
			durationMs: 19450,
			want:       delayCauseGatewaySlow,
		},
		{
			name:        "caller aborted after receiving data",
			headerAt:    2 * time.Second,
			firstByteAt: 2500 * time.Millisecond,
			status:      statusClientClosedRequest,
			durationMs:  19450,
			want:        delayCauseSlowClient,
		},
		{
			name:       "successful but upstream took most of the wait",
			headerAt:   18 * time.Second,
			status:     200,
			durationMs: 20000,
			want:       delayCauseUpstreamSlow,
		},
		{
			name:       "successful and fast enough to need no verdict",
			headerAt:   300 * time.Millisecond,
			status:     200,
			durationMs: 700,
			want:       "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sc *requestScope
			if tc.noUpstream {
				sc = &requestScope{start: time.Now()}
			} else {
				sc = scopeWithMarks(t, marks{router: 100 * time.Millisecond, header: tc.headerAt, firstByte: tc.firstByteAt, payload: tc.firstByteAt})
			}
			if got := delayCause(sc, tc.status, tc.durationMs); got != tc.want {
				t.Fatalf("delayCause = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestDelayCauseComparesStageLengths guards the attribution against the error of
// comparing cumulative marks. Gateway work that finished early is already over by
// the time upstream is called, so a long generation tail after a short upstream
// wait must not be charged to the upstream because the header mark sits late in
// absolute terms.
func TestDelayCauseComparesStageLengths(t *testing.T) {
	// Gateway work: 0-6s. Upstream headers: 6.5s, so the upstream wait is 0.5s.
	// Generation: 6.5-20s. Generation is the longest stage.
	sc := scopeWithMarks(t, marks{router: 6 * time.Second, header: 6500 * time.Millisecond})
	if got := delayCause(sc, 200, 20000); got != delayCauseGenerationSlow {
		t.Fatalf("delayCause = %q, want %q", got, delayCauseGenerationSlow)
	}
}

// TestDelayCauseGatewayDominates keeps the gateway-side verdict reachable: when
// pre-upstream work is the largest stage it must be named, otherwise a gateway
// stall would be silently blamed on the upstream.
func TestDelayCauseGatewayDominates(t *testing.T) {
	sc := scopeWithMarks(t, marks{router: 9 * time.Second, header: 9500 * time.Millisecond})
	if got := delayCause(sc, 200, 10000); got != delayCauseGatewaySlow {
		t.Fatalf("delayCause = %q, want %q", got, delayCauseGatewaySlow)
	}
}

// TestDelayCauseNoUpstreamCallStaysEmpty keeps a successful row from inventing a
// verdict when the gateway never reached the upstream (for example a response
// served entirely from the gateway). No marks means nothing to attribute.
func TestDelayCauseNoUpstreamCallStaysEmpty(t *testing.T) {
	sc := &requestScope{start: time.Now()}
	if got := delayCause(sc, 200, 5000); got != "" {
		t.Fatalf("delayCause = %q, want empty when the upstream was never called", got)
	}
}

// TestBodyStallIsNotClientAbort pins that a stream whose headers arrived but whose
// body never produced a token is attributed to the upstream. SSE headers flush
// immediately, so firstByte alone would report every stalled body as a caller that
// stopped reading.
func TestBodyStallIsNotClientAbort(t *testing.T) {
	sc := scopeWithMarks(t, marks{router: 100 * time.Millisecond, header: 2 * time.Second, firstByte: 2 * time.Second})
	if got := delayCause(sc, statusClientClosedRequest, 45000); got != delayCauseUpstreamBodySlow {
		t.Fatalf("delayCause = %q, want %q", got, delayCauseUpstreamBodySlow)
	}

	// Once a content byte exists the same shape is a caller abort.
	sc.markPayload()
	if got := delayCause(sc, statusClientClosedRequest, 45000); got != delayCauseSlowClient {
		t.Fatalf("delayCause = %q, want %q", got, delayCauseSlowClient)
	}
}
