package openai

import (
	"context"
	"log"
	"strings"
	"sync"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/store"
)

const (
	// defaultServiceRunIdleTTL is the sliding idle debounce window for standalone
	// native service buckets (/v1/tools/search, /v1/images/generations, /v1/images/edits).
	defaultServiceRunIdleTTL = 30 * time.Minute
	// defaultServiceRunMaxAge caps how long a single service bucket stays open
	// under continuous traffic, matching openRunStaleAfter so rounds settle before
	// upstream expires them.
	defaultServiceRunMaxAge = openRunStaleAfter
	// defaultServicePricedDelay coalesces concurrent calls inside one open run
	// into a single billing/sessions estimate lookup.
	defaultServicePricedDelay = 250 * time.Millisecond
	// defaultServicePricedWindow bounds how long a lightweight priced-only refresh
	// retries while the owning run is still open.
	defaultServicePricedWindow = 30 * time.Second
	// serviceRunRetryBackoff paces retries when rounds/finish transiently fails
	// for a closing service bucket.
	serviceRunRetryBackoff = 15 * time.Second
	// maxServiceFlushBatch limits how many due buckets one sweep claims at once.
	maxServiceFlushBatch = 32
)

// runSettlementMode identifies which lifecycle owns POST /rounds/finish for a
// recorded usage entry.
type runSettlementMode uint8

const (
	// runSettlementImmediate is the Chat/Responses default: a round that issued
	// tool calls holds the session's open-round slot, and every other call settles
	// immediately when it completes.
	runSettlementImmediate runSettlementMode = iota
	// runSettlementAttachedChat marks a native service call that piggybacked onto
	// an active open Chat/Responses tool round. That Chat round owns settlement.
	runSettlementAttachedChat
	// runSettlementServiceBucket marks a native service call grouped into a
	// per-API-key debounced bucket persisted in gateway_service_runs.
	runSettlementServiceBucket
)

// nativeRunLease holds the routing decision and in-flight settlement guard for
// one native service attempt. Callers must call release() once the attempt's
// outcome has been recorded (or on early exit).
type nativeRunLease struct {
	gw         *Gateway
	decision   *RouteDecision
	mode       runSettlementMode
	runID      string
	releaseFn  func()
	retiredRun *store.ServiceRun
	released   bool
}

// retire marks a leased standalone service bucket as closing immediately (for
// example on 401/402 account retirement) so no concurrent call joins it, and
// queues its async close once release() drops the in-flight count to zero.
func (l *nativeRunLease) retire() {
	if l == nil || l.mode != runSettlementServiceBucket || l.retiredRun != nil || l.gw == nil || l.gw.photon == nil {
		return
	}
	if retired := l.gw.photon.retireServiceRun(l.runID, time.Now().UTC()); retired != nil {
		l.retiredRun = retired
	}
}

// release drops the in-flight attachment guard and, if this lease retired a
// service bucket, schedules its background settlement.
func (l *nativeRunLease) release() {
	if l == nil || l.released {
		return
	}
	l.released = true
	if l.releaseFn != nil {
		l.releaseFn()
	}
	if l.retiredRun != nil && l.gw != nil && l.gw.photon != nil {
		l.gw.photon.scheduleServiceRunClose(*l.retiredRun)
		l.retiredRun = nil
	}
}

func serviceRunClaimKey(apiKeyID, accountID, sessionID, runID string) string {
	return store.ScopedSciXSessionID(apiKeyID, accountID, sessionID) + ":" + strings.TrimSpace(runID)
}

func serviceBucketKey(apiKeyID, explicitAcc string) string {
	apiKeyID = strings.TrimSpace(apiKeyID)
	if apiKeyID == "" {
		apiKeyID = "default"
	}
	if acc := strings.TrimSpace(explicitAcc); acc != "" {
		return "direct:" + apiKeyID + ":" + acc
	}
	return "pool:" + apiKeyID
}

func clampServiceFlush(now time.Time, idleTTL time.Duration, maxExpiresAt time.Time) time.Time {
	flushAt := now.Add(idleTTL)
	if !maxExpiresAt.IsZero() && flushAt.After(maxExpiresAt) {
		return maxExpiresAt
	}
	return flushAt
}

// acquireNativeRun resolves the execution target for a billed native service call
// (/v1/tools/search, /v1/images/generations, /v1/images/edits). It first tries to
// attach to an active open Chat/Responses tool round owned by the same API key,
// falling back to the key's debounced 30-minute service bucket.
func (g *Gateway) acquireNativeRun(ctx context.Context, apiKeyID, explicitSessionID, explicitAcc string, excluded map[string]bool) (*nativeRunLease, error) {
	now := time.Now().UTC()
	if lease := g.tryAttachOpenChatRun(apiKeyID, explicitSessionID, explicitAcc, excluded, now); lease != nil {
		return lease, nil
	}
	return g.acquireServiceBucket(ctx, apiKeyID, explicitSessionID, explicitAcc, excluded, now)
}

func (g *Gateway) tryAttachOpenChatRun(apiKeyID, explicitSessionID, explicitAcc string, excluded map[string]bool, now time.Time) *nativeRunLease {
	if g == nil || g.mgr == nil || g.mgr.Store() == nil || g.photon == nil {
		return nil
	}
	st := g.mgr.Store()
	type candidate struct {
		open           store.OpenRun
		sessionCreated string
		sessionHash    string
	}
	candidates := make([]candidate, 0, 8)
	seen := make(map[string]bool)
	if sid := strings.TrimSpace(explicitSessionID); sid != "" {
		chatHash := ComputeSessionHash(apiKeyID, "hdr:"+sid, "", "", "")
		if binding, found, err := st.GetSessionBinding(chatHash, now); err == nil && found && binding != nil {
			scoped := store.ScopedSciXSessionID(apiKeyID, binding.AccountID, binding.SciXSessionID)
			if open, err := st.PeekOpenRunMeta(scoped); err == nil && open.RunID != "" {
				seen[open.SessionKey] = true
				candidates = append(candidates, candidate{
					open:           open,
					sessionCreated: binding.SessionCreatedAt,
					sessionHash:    chatHash,
				})
			}
		}
	}
	if active, err := st.ListActiveOpenRunsForKey(apiKeyID, now.Add(-openRunStaleAfter), 16); err == nil {
		for _, open := range active {
			if seen[open.SessionKey] {
				continue
			}
			seen[open.SessionKey] = true
			candidates = append(candidates, candidate{open: open})
		}
	}
	explicitAcc = strings.TrimSpace(explicitAcc)
	for _, cand := range candidates {
		open := cand.open
		if open.RunID == "" || open.SessionID == "" || open.AccountID == "" {
			continue
		}
		if open.StartedAt.IsZero() || now.Sub(open.StartedAt) >= openRunStaleAfter {
			continue
		}
		if excluded[open.AccountID] {
			continue
		}
		if explicitAcc != "" && open.AccountID != explicitAcc {
			continue
		}
		acc, ok, err := st.GetAccount(open.AccountID)
		if err != nil || !ok || strings.TrimSpace(acc.Token) == "" {
			continue
		}
		if explicitAcc == "" && !acc.IsHealthyForPool(now) {
			continue
		}
		release, ok := g.photon.tryAttachOpenRun(apiKeyID, acc.ID, open.SessionID, open.RunID)
		if !ok {
			continue
		}
		created := cand.sessionCreated
		if created == "" {
			created = open.StartedAt.UTC().Format("2006-01-02T15:04:05.000Z")
		}
		sessHash := cand.sessionHash
		if sessHash == "" {
			sessHash = ComputeSessionHash(apiKeyID, "scix:"+open.SessionID, "", "", "")
		}
		mode := "bound"
		if explicitAcc != "" {
			mode = "direct"
		}
		return &nativeRunLease{
			gw: g,
			decision: &RouteDecision{
				Account:          *acc,
				Client:           g.mgr.ForAccount(acc.ID),
				SessionHash:      sessHash,
				SciXSessionID:    open.SessionID,
				SciXRunID:        open.RunID,
				SessionCreatedAt: created,
				ContinuedRun:     true,
				Mode:             mode,
			},
			mode:      runSettlementAttachedChat,
			runID:     open.RunID,
			releaseFn: release,
		}
	}
	return nil
}

func (g *Gateway) acquireServiceBucket(ctx context.Context, apiKeyID, explicitSessionID, explicitAcc string, excluded map[string]bool, now time.Time) (*nativeRunLease, error) {
	st := g.mgr.Store()
	bucketKey := serviceBucketKey(apiKeyID, explicitAcc)
	idleTTL, maxAge := g.photon.serviceRunTimings()
	explicitAcc = strings.TrimSpace(explicitAcc)
	sessionHashFor := func(sessionID string) string {
		if sid := strings.TrimSpace(explicitSessionID); sid != "" {
			return ComputeSessionHash(apiKeyID, "hdr:"+sid, "", "", "")
		}
		return ComputeSessionHash(apiKeyID, "service:"+sessionID, "", "", "")
	}

	tryReuseLocked := func(cur *store.ServiceRun, ts time.Time) (*nativeRunLease, bool) {
		if cur == nil || cur.State != store.ServiceRunStateOpen {
			return nil, false
		}
		if !ts.Before(cur.FlushAt) || !ts.Before(cur.MaxExpiresAt) {
			return nil, false
		}
		if excluded[cur.AccountID] {
			return nil, false
		}
		if explicitAcc != "" && cur.AccountID != explicitAcc {
			return nil, false
		}
		acc, ok, err := st.GetAccount(cur.AccountID)
		if err != nil || !ok || strings.TrimSpace(acc.Token) == "" {
			return nil, false
		}
		if explicitAcc == "" && !acc.IsHealthyForPool(ts) {
			return nil, false
		}
		claimKey := serviceRunClaimKey(cur.APIKeyID, cur.AccountID, cur.SessionID, cur.RunID)
		release, ok := g.photon.acquireRunInFlight(claimKey)
		if !ok {
			return nil, false
		}
		nextFlush := clampServiceFlush(ts, idleTTL, cur.MaxExpiresAt)
		touched, err := st.TouchServiceRun(cur.RunID, ts, nextFlush)
		if err != nil || !touched {
			release()
			return nil, false
		}
		mode := "bound"
		if explicitAcc != "" {
			mode = "direct"
		}
		return &nativeRunLease{
			gw: g,
			decision: &RouteDecision{
				Account:          *acc,
				Client:           g.mgr.ForAccount(acc.ID),
				SessionHash:      sessionHashFor(cur.SessionID),
				SciXSessionID:    cur.SessionID,
				SciXRunID:        cur.RunID,
				SessionCreatedAt: cur.SessionCreated,
				Mode:             mode,
			},
			mode:      runSettlementServiceBucket,
			runID:     cur.RunID,
			releaseFn: release,
		}, true
	}

	var retiredFirst *store.ServiceRun
	g.photon.serviceRunMu.Lock()
	if cur, found, err := st.GetOpenServiceRun(bucketKey); err == nil && found && cur != nil {
		if lease, ok := tryReuseLocked(cur, now); ok {
			g.photon.serviceRunMu.Unlock()
			g.photon.wakeLoop()
			return lease, nil
		}
		if marked, _ := st.MarkServiceRunClosing(cur.RunID, now); marked {
			cp := *cur
			cp.State = store.ServiceRunStateClosing
			retiredFirst = &cp
		}
	}
	g.photon.serviceRunMu.Unlock()

	if retiredFirst != nil {
		g.photon.scheduleServiceRunClose(*retiredFirst)
	}

	chosen, client, err := g.router.SelectServiceAccount(ctx, explicitAcc, excluded)
	if err != nil {
		return nil, err
	}

	var retiredSecond *store.ServiceRun
	g.photon.serviceRunMu.Lock()
	now = time.Now().UTC()
	if cur, found, err := st.GetOpenServiceRun(bucketKey); err == nil && found && cur != nil {
		if lease, ok := tryReuseLocked(cur, now); ok {
			g.photon.serviceRunMu.Unlock()
			g.photon.wakeLoop()
			return lease, nil
		}
		if marked, _ := st.MarkServiceRunClosing(cur.RunID, now); marked {
			cp := *cur
			cp.State = store.ServiceRunStateClosing
			retiredSecond = &cp
		}
	}

	sessionID := bohrium.NewCanonicalUUID()
	runID := bohrium.NewCanonicalUUID()
	sessionCreated := now.Format("2006-01-02T15:04:05.000Z")
	maxExpiresAt := now.Add(maxAge)
	flushAt := clampServiceFlush(now, idleTTL, maxExpiresAt)
	claimKey := serviceRunClaimKey(apiKeyID, chosen.ID, sessionID, runID)
	release, ok := g.photon.acquireRunInFlight(claimKey)
	if !ok {
		g.photon.serviceRunMu.Unlock()
		if retiredSecond != nil {
			g.photon.scheduleServiceRunClose(*retiredSecond)
		}
		return nil, context.Canceled
	}
	created, createErr := st.CreateOpenServiceRun(store.ServiceRun{
		RunID:          runID,
		BucketKey:      bucketKey,
		APIKeyID:       apiKeyID,
		AccountID:      chosen.ID,
		SessionID:      sessionID,
		SessionCreated: sessionCreated,
		State:          store.ServiceRunStateOpen,
		OpenedAt:       now,
		LastUsedAt:     now,
		FlushAt:        flushAt,
		MaxExpiresAt:   maxExpiresAt,
		UpdatedAt:      now,
	})
	if createErr != nil || !created {
		release()
		g.photon.serviceRunMu.Unlock()
		if retiredSecond != nil {
			g.photon.scheduleServiceRunClose(*retiredSecond)
		}
		if createErr != nil {
			return nil, createErr
		}
		return nil, context.Canceled
	}
	g.photon.serviceRunMu.Unlock()

	if retiredSecond != nil {
		g.photon.scheduleServiceRunClose(*retiredSecond)
	}
	g.photon.wakeLoop()

	mode := "new_bind"
	switch {
	case explicitAcc != "":
		mode = "direct"
	case retiredFirst != nil || retiredSecond != nil || len(excluded) > 0:
		mode = "rebound"
	}
	return &nativeRunLease{
		gw: g,
		decision: &RouteDecision{
			Account:          chosen,
			Client:           client,
			SessionHash:      sessionHashFor(sessionID),
			SciXSessionID:    sessionID,
			SciXRunID:        runID,
			SessionCreatedAt: sessionCreated,
			Mode:             mode,
		},
		mode:      runSettlementServiceBucket,
		runID:     runID,
		releaseFn: release,
	}, nil
}

func (p *photonTracker) serviceRunTimings() (idleTTL, maxAge time.Duration) {
	if p == nil {
		return defaultServiceRunIdleTTL, defaultServiceRunMaxAge
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	idleTTL = p.serviceIdleTTL
	if idleTTL <= 0 {
		idleTTL = defaultServiceRunIdleTTL
	}
	maxAge = p.serviceMaxAge
	if maxAge <= 0 {
		maxAge = defaultServiceRunMaxAge
	}
	if idleTTL > maxAge {
		idleTTL = maxAge
	}
	return idleTTL, maxAge
}

func (p *photonTracker) setServiceRunTimings(idleTTL, maxAge time.Duration) {
	if p == nil {
		return
	}
	p.mu.Lock()
	if idleTTL > 0 {
		p.serviceIdleTTL = idleTTL
	}
	if maxAge > 0 {
		p.serviceMaxAge = maxAge
	}
	p.mu.Unlock()
	p.wakeLoop()
}

func (p *photonTracker) wakeLoop() {
	if p == nil {
		return
	}
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// acquireRunInFlight reserves an in-flight slot for claimKey unless the round
// has already entered closing or terminal state.
func (p *photonTracker) acquireRunInFlight(claimKey string) (func(), bool) {
	if p == nil || strings.TrimSpace(claimKey) == "" {
		return func() {}, true
	}
	p.mu.Lock()
	select {
	case <-p.stop:
		p.mu.Unlock()
		return nil, false
	default:
	}
	if _, closing := p.closingRuns[claimKey]; closing {
		p.mu.Unlock()
		return nil, false
	}
	if _, finished := p.finishedRuns[claimKey]; finished {
		p.mu.Unlock()
		return nil, false
	}
	if p.attachedInFlight == nil {
		p.attachedInFlight = make(map[string]int)
	}
	if p.attachedDone == nil {
		p.attachedDone = make(map[string]chan struct{})
	}
	p.attachedInFlight[claimKey]++
	if p.attachedDone[claimKey] == nil {
		p.attachedDone[claimKey] = make(chan struct{})
	}
	p.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			p.releaseRunInFlight(claimKey)
		})
	}, true
}

func (p *photonTracker) releaseRunInFlight(claimKey string) {
	if p == nil || strings.TrimSpace(claimKey) == "" {
		return
	}
	p.mu.Lock()
	n := p.attachedInFlight[claimKey] - 1
	if n <= 0 {
		delete(p.attachedInFlight, claimKey)
		if ch := p.attachedDone[claimKey]; ch != nil {
			close(ch)
			delete(p.attachedDone, claimKey)
		}
	} else {
		p.attachedInFlight[claimKey] = n
	}
	p.mu.Unlock()
}

// tryAttachOpenRun acquires an in-flight guard on an open Chat/Responses round
// and verifies the SQLite open-round marker still points to runID after locking.
func (p *photonTracker) tryAttachOpenRun(apiKeyID, accountID, sessionID, runID string) (func(), bool) {
	if p == nil || p.store == nil || strings.TrimSpace(runID) == "" || strings.TrimSpace(sessionID) == "" {
		return nil, false
	}
	sessionKey := store.ScopedSciXSessionID(apiKeyID, accountID, sessionID)
	claimKey := sessionKey + ":" + strings.TrimSpace(runID)
	release, ok := p.acquireRunInFlight(claimKey)
	if !ok {
		return nil, false
	}
	open, err := p.store.PeekOpenRunMeta(sessionKey)
	if err != nil || open.RunID != runID || open.StartedAt.IsZero() || time.Since(open.StartedAt) >= openRunStaleAfter {
		release()
		return nil, false
	}
	return release, true
}

func (p *photonTracker) markRunClosingLocked(claimKey string, now time.Time) {
	if p.closingRuns == nil {
		p.closingRuns = make(map[string]time.Time)
	}
	for id, at := range p.closingRuns {
		if now.Sub(at) > time.Hour && p.attachedInFlight[id] == 0 {
			delete(p.closingRuns, id)
		}
	}
	p.closingRuns[claimKey] = now
}

// beginCloseAndWaitAttached blocks new service attachments to claimKey and waits
// until every already-in-flight attached call finishes before rounds/finish fires.
// It returns false if the tracker stopped while waiting.
func (p *photonTracker) beginCloseAndWaitAttached(claimKey string) bool {
	if p == nil || strings.TrimSpace(claimKey) == "" {
		return true
	}
	p.mu.Lock()
	p.markRunClosingLocked(claimKey, time.Now().UTC())
	for p.attachedInFlight[claimKey] > 0 {
		ch := p.attachedDone[claimKey]
		p.mu.Unlock()
		if ch == nil {
			p.mu.Lock()
			continue
		}
		select {
		case <-ch:
		case <-p.stop:
			return false
		}
		p.mu.Lock()
	}
	p.mu.Unlock()
	return true
}

// recordServiceRunOutcome persists one completed/failed/cancelled attempt on its
// debounced service bucket, extending the idle flush timer on success.
func (p *photonTracker) recordServiceRunOutcome(entry RequestLogEntry, status string) {
	if p == nil || p.store == nil || strings.TrimSpace(entry.RunID) == "" {
		return
	}
	now := time.Now().UTC()
	idleTTL, _ := p.serviceRunTimings()
	var nextFlush time.Time
	if status == "completed" {
		nextFlush = now.Add(idleTTL)
	}
	if err := p.store.RecordServiceRunOutcome(entry.RunID, entry.ID, entry.CallID, status, now, nextFlush); err != nil {
		log.Printf("[billing] service run=%s record outcome failed: %v", entry.RunID, err)
	}
}

func (p *photonTracker) retireServiceRun(runID string, now time.Time) *store.ServiceRun {
	if p == nil || p.store == nil || strings.TrimSpace(runID) == "" {
		return nil
	}
	p.serviceRunMu.Lock()
	defer p.serviceRunMu.Unlock()
	marked, err := p.store.MarkServiceRunClosing(runID, now)
	if err != nil || !marked {
		return nil
	}
	run, ok, err := p.store.GetServiceRun(runID)
	if err != nil || !ok || run == nil {
		return nil
	}
	return run
}

func (p *photonTracker) scheduleServiceRunClose(run store.ServiceRun) {
	if p == nil || strings.TrimSpace(run.RunID) == "" {
		return
	}
	p.mu.Lock()
	select {
	case <-p.stop:
		p.mu.Unlock()
		return
	default:
	}
	if p.closingServiceRuns == nil {
		p.closingServiceRuns = make(map[string]bool)
	}
	if p.closingServiceRuns[run.RunID] {
		p.mu.Unlock()
		return
	}
	if retryAt, ok := p.serviceRetryAfter[run.RunID]; ok && time.Now().UTC().Before(retryAt) {
		p.mu.Unlock()
		return
	}
	p.closingServiceRuns[run.RunID] = true
	p.workers.Add(1)
	p.mu.Unlock()

	go func() {
		defer p.workers.Done()
		p.closeServiceRun(run)
	}()
}

func (p *photonTracker) clearClosingServiceRun(runID string, retryAfter time.Duration) {
	if p == nil || strings.TrimSpace(runID) == "" {
		return
	}
	p.mu.Lock()
	delete(p.closingServiceRuns, runID)
	if retryAfter > 0 {
		if p.serviceRetryAfter == nil {
			p.serviceRetryAfter = make(map[string]time.Time)
		}
		p.serviceRetryAfter[runID] = time.Now().UTC().Add(retryAfter)
	} else {
		delete(p.serviceRetryAfter, runID)
	}
	p.mu.Unlock()
}

// flushDueServiceRuns claims every debounced service bucket whose idle window or
// hard lifetime cap has elapsed and schedules settlement for all closing buckets.
func (p *photonTracker) flushDueServiceRuns(now time.Time) {
	if p == nil || p.store == nil || p.mgr == nil {
		return
	}
	p.serviceRunMu.Lock()
	due, err := p.store.ClaimDueServiceRuns(now, maxServiceFlushBatch)
	p.serviceRunMu.Unlock()
	if err != nil {
		log.Printf("[billing] due service run scan failed: %v", err)
		return
	}
	for _, run := range due {
		p.scheduleServiceRunClose(run)
	}
}

func (p *photonTracker) closeServiceRun(run store.ServiceRun) {
	if p == nil || p.store == nil || p.mgr == nil {
		p.clearClosingServiceRun(run.RunID, 0)
		return
	}
	if p.ctx.Err() != nil {
		p.clearClosingServiceRun(run.RunID, 0)
		return
	}
	claimKey := serviceRunClaimKey(run.APIKeyID, run.AccountID, run.SessionID, run.RunID)
	if !p.beginCloseAndWaitAttached(claimKey) {
		p.clearClosingServiceRun(run.RunID, 0)
		return
	}
	// Reload after waiting for in-flight requests so counts and owner reflect every
	// call that ran inside this bucket.
	if latest, ok, err := p.store.GetServiceRun(run.RunID); err == nil {
		if !ok {
			p.clearClosingServiceRun(run.RunID, 0)
			return
		}
		if latest != nil {
			run = *latest
		}
	}
	if run.AccountID == "" || run.SessionID == "" || run.RunID == "" {
		_ = p.store.DeleteServiceRun(run.RunID)
		p.clearClosingServiceRun(run.RunID, 0)
		return
	}
	finishStatus := "cancelled"
	failedCallID := ""
	switch {
	case run.SuccessCount > 0:
		finishStatus = "completed"
	case run.FailureCount > 0:
		finishStatus = "failed"
		failedCallID = run.LastCallID
	case run.CancelledCount > 0:
		finishStatus = "cancelled"
	}
	client := p.mgr.ForAccount(run.AccountID)
	closed := p.closeRound(client, run.RunID, run.SessionID, failedCallID, finishStatus, run.APIKeyID, run.AccountID)
	if !closed && !p.roundTerminal(client, run.RunID) {
		if p.ctx.Err() == nil {
			p.clearClosingServiceRun(run.RunID, serviceRunRetryBackoff)
			p.wakeLoop()
		} else {
			p.clearClosingServiceRun(run.RunID, 0)
		}
		return
	}
	if err := p.store.DeleteServiceRun(run.RunID); err != nil {
		log.Printf("[billing] service run=%s delete after finish failed: %v", run.RunID, err)
	}
	p.clearClosingServiceRun(run.RunID, 0)

	// Service buckets never open mirror sessions, and emit at most one OTLP span
	// bundle when the grouped run settles.
	p.emitTrace(client, &photonPending{
		APIKeyID:     run.APIKeyID,
		AccountID:    run.AccountID,
		RunID:        run.RunID,
		SessionID:    run.SessionID,
		FinishStatus: finishStatus,
		CreatedAt:    run.OpenedAt,
		EndedAt:      run.LastUsedAt,
		SkipMirror:   true,
	})

	ownerReqID := strings.TrimSpace(run.OwnerRequestID)
	if ownerReqID == "" {
		if first, err := p.store.FirstRequestIDForRun(run.APIKeyID, run.RunID); err == nil {
			ownerReqID = first
		}
	}
	if ownerReqID != "" {
		p.enqueueSettlementPoll(run.APIKeyID, run.AccountID, run.RunID, ownerReqID)
	}
}

// retireAlreadySettledServiceRun drops a persisted service bucket if upstream
// already finalized its order during a priced-only observation, preventing later
// calls from reusing a terminal run ID.
func (p *photonTracker) retireAlreadySettledServiceRun(runID string) {
	if p == nil || p.store == nil || strings.TrimSpace(runID) == "" {
		return
	}
	p.serviceRunMu.Lock()
	defer p.serviceRunMu.Unlock()
	if _, ok, err := p.store.GetServiceRun(runID); err == nil && ok {
		_ = p.store.DeleteServiceRun(runID)
	}
}

func (p *photonTracker) nextServiceFlushDelay(now time.Time) (time.Duration, bool) {
	if p == nil || p.store == nil {
		return 0, false
	}
	nextAt, ok, err := p.store.NextServiceRunFlushAt()
	if err != nil || !ok {
		return 0, false
	}
	// When closing rows exist, NextServiceRunFlushAt returns the epoch. Avoid
	// spinning while those rows are already actively closing or backing off.
	if nextAt.Equal(time.UnixMilli(0).UTC()) {
		p.mu.Lock()
		var soonest time.Time
		activeOrBackedOff := len(p.closingServiceRuns) > 0 || len(p.serviceRetryAfter) > 0
		for _, at := range p.serviceRetryAfter {
			if at.After(now) && (soonest.IsZero() || at.Before(soonest)) {
				soonest = at
			}
		}
		p.mu.Unlock()
		if activeOrBackedOff {
			if !soonest.IsZero() {
				delay := soonest.Sub(now)
				if delay < 10*time.Millisecond {
					delay = 10 * time.Millisecond
				}
				return delay, true
			}
			return photonTickInterval, true
		}
		return 10 * time.Millisecond, true
	}
	delay := nextAt.Sub(now)
	if delay < 10*time.Millisecond {
		delay = 10 * time.Millisecond
	}
	return delay, true
}

func pricedPollKey(apiKeyID, runID string) string {
	apiKeyID = strings.TrimSpace(apiKeyID)
	if apiKeyID == "" {
		apiKeyID = "default"
	}
	return "priced:" + apiKeyID + ":" + strings.TrimSpace(runID)
}

// schedulePricedRefresh coalesces a lightweight billing/sessions poll for an
// open run (debounced service bucket or open Chat round) so photon quotas stay
// current and sibling rows transition to shared without marking open runs unknown.
func (p *photonTracker) schedulePricedRefresh(apiKeyID, accountID, runID, fallbackReqID string) {
	if p == nil || p.mgr == nil || strings.TrimSpace(runID) == "" || strings.TrimSpace(accountID) == "" {
		return
	}
	ownerReqID := strings.TrimSpace(fallbackReqID)
	var initialCost float64
	var lastState string
	if p.store != nil {
		if first, err := p.store.FirstRequestIDForRun(apiKeyID, runID); err == nil && first != "" {
			ownerReqID = first
		}
		if cost, state, ok, err := p.store.GetPhotonRunObservation(apiKeyID, runID); err == nil && ok {
			initialCost = cost
			lastState = state
		}
	}
	if ownerReqID == "" {
		return
	}
	now := time.Now().UTC()
	p.mu.Lock()
	select {
	case <-p.stop:
		p.mu.Unlock()
		return
	default:
	}
	// If an authoritative settlement poll for this run is already queued, nudge it
	// instead of adding a duplicate priced-only entry.
	for _, existing := range p.pending {
		if !existing.PricedOnly && !existing.Done && existing.APIKeyID == apiKeyID && existing.RunID == runID {
			if target := now.Add(defaultServicePricedDelay); existing.NextAt.After(target) {
				existing.NextAt = target
			}
			p.mu.Unlock()
			p.wakeLoop()
			return
		}
	}
	delay := p.servicePricedDelay
	if delay <= 0 {
		delay = defaultServicePricedDelay
	}
	window := p.servicePricedWindow
	if window <= 0 {
		window = defaultServicePricedWindow
	}
	key := pricedPollKey(apiKeyID, runID)
	p.pending[key] = &photonPending{
		PendingKey:   key,
		RequestID:    ownerReqID,
		APIKeyID:     apiKeyID,
		AccountID:    accountID,
		RunID:        runID,
		EnqueuedAt:   now,
		NextAt:       now.Add(delay),
		Deadline:     now.Add(window),
		LastCost:     initialCost,
		LastState:    lastState,
		PricedOnly:   true,
		InitialCost:  initialCost,
		ForceRefresh: true,
	}
	p.startResolverLocked()
	p.mu.Unlock()
	p.wakeLoop()
}

// enqueueSettlementPoll starts an authoritative 5-minute settled polling window
// after rounds/finish has been acknowledged for a run.
func (p *photonTracker) enqueueSettlementPoll(apiKeyID, accountID, runID, fallbackReqID string) {
	if p == nil || p.mgr == nil || strings.TrimSpace(runID) == "" || strings.TrimSpace(accountID) == "" {
		return
	}
	ownerReqID := strings.TrimSpace(fallbackReqID)
	var lastCost float64
	var lastState string
	if p.store != nil {
		if first, err := p.store.FirstRequestIDForRun(apiKeyID, runID); err == nil && first != "" {
			ownerReqID = first
		}
		if cost, state, ok, err := p.store.GetPhotonRunObservation(apiKeyID, runID); err == nil && ok {
			if state == store.PhotonStateSettled {
				return
			}
			lastCost = cost
			lastState = state
		}
	}
	if ownerReqID == "" {
		return
	}
	now := time.Now().UTC()
	p.mu.Lock()
	select {
	case <-p.stop:
		p.mu.Unlock()
		return
	default:
	}
	delete(p.pending, pricedPollKey(apiKeyID, runID))
	p.pending[ownerReqID] = &photonPending{
		PendingKey: ownerReqID,
		RequestID:  ownerReqID,
		APIKeyID:   apiKeyID,
		AccountID:  accountID,
		RunID:      runID,
		EnqueuedAt: now,
		NextAt:     now,
		Deadline:   now.Add(photonDeadline),
		LastCost:   lastCost,
		LastState:  lastState,
	}
	p.startResolverLocked()
	p.mu.Unlock()
	p.wakeLoop()
}
