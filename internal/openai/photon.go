package openai

import (
	"context"
	"log"
	"strings"
	"sync"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/store"
)

// photonPollBackoff mirrors the web client's per-round retry schedule.
var photonPollBackoff = []time.Duration{
	2 * time.Second,
	4 * time.Second,
	8 * time.Second,
	16 * time.Second,
	30 * time.Second,
}

// photonDeadline mirrors the web client's five-minute give-up window. After it
// expires the request keeps state "unknown" and is never written as zero.
const photonDeadline = 5 * time.Minute

const photonTickInterval = 2 * time.Second

// openRunStaleAfter limits reuse of an unanswered tool round. Older markers remain
// available for background settlement but are no longer routing targets.
const openRunStaleAfter = 2 * time.Hour

// openRunSweepInterval paces the background scan for abandoned rounds.
const openRunSweepInterval = time.Minute

type photonPending struct {
	PendingKey       string
	RequestID        string
	APIKeyID         string
	AccountID        string
	Model            string
	Purpose          string
	StoreID          string
	HTTPStatus       int
	PromptTokens     int64
	CompletionTokens int64
	CachedTokens     int64
	RunID            string
	SessionID        string
	CallID           string
	FinishStatus     string
	FirstTurn        bool
	TitlePrompt      string
	CreatedAt        time.Time
	EndedAt          time.Time
	Traceparent      string
	InputText        string
	OutputText       string
	ReasoningText    string
	FinishReason     string
	StepIndex        int
	ToolCalls        []ToolCallRecord
	ToolResults      []ToolResult
	EnqueuedAt       time.Time
	NextAt           time.Time
	Deadline         time.Time
	Attempt          int
	Done             bool
	LastCost         float64
	LastState        string
	// PersistFailures counts failed terminal writes so their retry backs off
	// instead of repeating a deadline lookup every tick.
	PersistFailures int
	HoldsOpenRun    bool
	NewRun          bool
	// NonPrimaryModel marks auxiliary and client-hidden models (e.g. summary,
	// title, vision, standard, advanced). They never bind sessions, open session
	// mirrors, generate session titles, or emit multi-span agent traces; instead
	// they settle their standalone run and emit a single LLM trace span.
	NonPrimaryModel bool
	// SkipMirror marks runs that have no session to mirror. The client's mirror
	// outbox, sessions and image resources are all keyed by a chat session, so a
	// standalone image/search service call or non-primary model call is settled
	// without opening a mirror session.
	SkipMirror bool
	// PricedOnly polls billing/sessions only to refresh priced estimates and
	// mark sibling rows shared while the owning run is still open; expiry drops
	// the poller silently without ever writing "unknown".
	PricedOnly   bool
	InitialCost  float64
	ForceRefresh bool
}

func (item *photonPending) pendingKey() string {
	if item == nil {
		return ""
	}
	if strings.TrimSpace(item.PendingKey) != "" {
		return item.PendingKey
	}
	return item.RequestID
}

// photonTracker resolves the per-request photon cost from Bohrium's native
// billing/sessions endpoint. Each tracked request keeps its own backoff and
// deadline so a slow round never blocks unrelated requests.
type photonTracker struct {
	mgr   *bohrium.Manager
	store *store.Store
	cfg   *config.Manager

	// pollMu serializes pollDue passes so background ticks and direct test polls
	// never mutate the same photonPending item concurrently.
	// Strict lock order: pollMu -> serviceRunMu -> store.mu -> mu.
	pollMu sync.Mutex

	// serviceRunMu serializes service bucket acquire/rollover/due-claim decisions
	// against SQLite.
	serviceRunMu sync.Mutex

	mu                  sync.Mutex
	pending             map[string]*photonPending
	finishedRuns        map[string]time.Time
	closingRuns         map[string]time.Time
	attachedInFlight    map[string]int
	attachedDone        map[string]chan struct{}
	closingServiceRuns  map[string]bool
	serviceRetryAfter   map[string]time.Time
	serviceIdleTTL      time.Duration
	serviceMaxAge       time.Duration
	servicePricedDelay  time.Duration
	servicePricedWindow time.Duration
	roundTails          map[string]chan struct{}
	runSteps            map[string]int
	staleSweepCursor    string
	ctx                 context.Context
	cancel              context.CancelFunc
	workers             sync.WaitGroup

	// Balance refresh window tuning. Production leaves these zero so the
	// documented defaults apply; tests set them to keep clock and sampling
	// deterministic instead of waiting minutes or depending on a probabilistic draw.
	balanceRefreshMin time.Duration
	balanceRefreshMax time.Duration
	balanceSample     float64
	balanceTimeout    time.Duration
	now               func() time.Time
	randFloat         func() float64
	// refreshLiveBalance overrides the live balance call in tests, so window and
	// sampling behaviour is verified without an upstream request.
	refreshLiveBalance func(context.Context, string) (*bohrium.PointsAndCapacity, error)

	startOnce sync.Once
	stopOnce  sync.Once
	stop      chan struct{}
	wake      chan struct{}
}

func newPhotonTracker(mgr *bohrium.Manager, cfg *config.Manager) *photonTracker {
	var st *store.Store
	if mgr != nil {
		st = mgr.Store()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &photonTracker{
		mgr:                 mgr,
		store:               st,
		cfg:                 cfg,
		pending:             make(map[string]*photonPending),
		finishedRuns:        make(map[string]time.Time),
		closingRuns:         make(map[string]time.Time),
		attachedInFlight:    make(map[string]int),
		attachedDone:        make(map[string]chan struct{}),
		closingServiceRuns:  make(map[string]bool),
		serviceRetryAfter:   make(map[string]time.Time),
		serviceIdleTTL:      defaultServiceRunIdleTTL,
		serviceMaxAge:       defaultServiceRunMaxAge,
		servicePricedDelay:  defaultServicePricedDelay,
		servicePricedWindow: defaultServicePricedWindow,
		roundTails:          make(map[string]chan struct{}),
		runSteps:            make(map[string]int),
		ctx:                 ctx,
		cancel:              cancel,
		stop:                make(chan struct{}),
		wake:                make(chan struct{}, 1),
	}
}

// ResumePending restarts billing resolution and the stale-round sweep, then re-queues
// unresolved usage rows so interrupted work is followed up after a process restart.
func (p *photonTracker) ResumePending() {
	if p == nil || p.store == nil {
		return
	}
	p.mu.Lock()
	select {
	case <-p.stop:
		p.mu.Unlock()
		return
	default:
	}
	p.startResolverLocked()
	p.mu.Unlock()
	select {
	case p.wake <- struct{}{}:
	default:
	}
	// A restart must resume windows that were already pending, not only pending
	// bills, so the loop is woken once after they have been re-queued.
	p.wakeLoop()
	managedServiceRuns, err := p.store.ListServiceRunIDs()
	if err != nil {
		log.Printf("[billing] service run scan failed: %v", err)
	}
	records, err := p.store.ListPendingPhotonRecords(0)
	if err != nil {
		log.Printf("[billing] pending usage scan failed: %v", err)
		return
	}
	for _, rec := range records {
		// Service buckets still open or closing in gateway_service_runs must wait
		// for their debounced rounds/finish before starting the 5-minute settlement
		// deadline; otherwise a restart mid-debounce would expire them as unknown.
		if managedServiceRuns[rec.RunID] {
			continue
		}
		p.resume(RequestLogEntry{
			ID:          rec.ID,
			APIKeyID:    rec.APIKeyID,
			AccountID:   rec.AccountID,
			RunID:       rec.RunID,
			Status:      rec.Status,
			PhotonCost:  rec.PhotonCost,
			PhotonState: rec.PhotonState,
		})
	}
}

func uniqueToolCallIDs(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// Track registers one completed generation request for photon resolution.
func (p *photonTracker) Track(entry RequestLogEntry) {
	if p == nil || p.mgr == nil || strings.TrimSpace(entry.RunID) == "" || strings.TrimSpace(entry.ID) == "" {
		return
	}
	// Failed and cancelled rounds must still be closed: the upstream may have
	// billed partial usage and the client reports those statuses too.
	now := time.Now().UTC()
	status := "completed"
	switch {
	case entry.Status == statusClientClosedRequest:
		status = "cancelled"
	case entry.Status < 200 || entry.Status >= 300:
		status = "failed"
	}
	switch entry.RunSettlement {
	case runSettlementAttachedChat:
		p.schedulePricedRefresh(entry.APIKeyID, entry.AccountID, entry.RunID, entry.ID)
		return
	case runSettlementServiceBucket:
		p.recordServiceRunOutcome(entry, status)
		p.schedulePricedRefresh(entry.APIKeyID, entry.AccountID, entry.RunID, entry.ID)
		p.wakeLoop()
		return
	}
	nonPrimary := entry.NonPrimaryModel || bohrium.IsKnownAuxiliaryModel(entry.Model)
	item := &photonPending{
		RequestID:        entry.ID,
		APIKeyID:         entry.APIKeyID,
		AccountID:        entry.AccountID,
		Model:            entry.Model,
		Purpose:          entry.Purpose,
		StoreID:          entry.StoreID,
		HTTPStatus:       entry.Status,
		PromptTokens:     entry.PromptTokens,
		CompletionTokens: entry.CompletionTokens,
		CachedTokens:     entry.CachedTokens,
		RunID:            entry.RunID,
		SessionID:        entry.SessionID,
		CallID:           entry.CallID,
		FinishStatus:     status,
		FirstTurn:        entry.FirstTurn && !nonPrimary,
		TitlePrompt:      entry.TitlePrompt,
		CreatedAt:        entry.CreatedAt,
		EndedAt:          entry.EndedAt,
		Traceparent:      entry.Traceparent,
		InputText:        entry.InputText,
		OutputText:       entry.OutputText,
		ReasoningText:    entry.ReasoningText,
		FinishReason:     entry.FinishReason,
		ToolCalls:        entry.ToolCalls,
		ToolResults:      entry.ToolResults,
		NonPrimaryModel:  nonPrimary,
		SkipMirror:       !mirrorEligibleRun(entry),
		EnqueuedAt:       now,
		NextAt:           now,
		// The five-minute settlement window opens only once rounds/finish has been
		// acknowledged: a tool round legitimately stays open for its continuation,
		// so measuring the window from request completion would expire it early.
		// A zero deadline marks a row that is still waiting to be armed.
		Deadline: time.Time{},
	}
	p.mu.Lock()
	select {
	case <-p.stop:
		p.mu.Unlock()
		return
	default:
	}
	if _, exists := p.pending[entry.ID]; exists {
		p.mu.Unlock()
		return
	}
	sessionKey := store.ScopedSciXSessionID(item.APIKeyID, item.AccountID, item.SessionID)
	if p.store != nil && item.SessionID != "" && !item.SkipMirror {
		open, err := p.store.PeekOpenRunMeta(sessionKey)
		if err != nil {
			log.Printf("[billing] run=%s read open round failed: %v", item.RunID, err)
		}
		item.NewRun = open.RunID != item.RunID
		if len(item.ToolCalls) > 0 && status == "completed" {
			ids := make([]string, 0, len(item.ToolCalls)+len(open.ToolCallIDs))
			startedAt := time.Time{}
			if open.RunID == item.RunID {
				startedAt = open.StartedAt
				consumed := make(map[string]bool, len(item.ToolResults))
				for _, result := range item.ToolResults {
					consumed[strings.TrimSpace(result.CallID)] = true
				}
				for _, id := range open.ToolCallIDs {
					if !consumed[id] {
						ids = append(ids, id)
					}
				}
			}
			for _, call := range item.ToolCalls {
				if id := strings.TrimSpace(call.ID); id != "" {
					ids = append(ids, id)
				}
			}
			ids = uniqueToolCallIDs(ids)
			if len(ids) > 0 {
				remembered, err := p.store.SetOpenRun(sessionKey, store.OpenRun{
					RunID: item.RunID, CallID: item.CallID, ToolCallIDs: ids,
					APIKeyID: item.APIKeyID, AccountID: item.AccountID, SessionID: item.SessionID,
					StartedAt: startedAt,
				})
				if err != nil {
					log.Printf("[billing] run=%s remember open round failed: %v", item.RunID, err)
				}
				item.HoldsOpenRun = remembered
				if !remembered && err == nil {
					log.Printf("[billing] run=%s session already has an open round; settling this request separately", item.RunID)
				}
			}
		}
	} else {
		item.NewRun = true
	}
	runStepKey := sessionKey + "\x00" + item.RunID
	if item.NewRun || p.runSteps[runStepKey] == 0 {
		item.StepIndex = 1
	} else {
		item.StepIndex = p.runSteps[runStepKey] + 1
	}
	p.runSteps[runStepKey] = item.StepIndex
	previous := p.roundTails[sessionKey]
	done := make(chan struct{})
	p.roundTails[sessionKey] = done
	if !item.HoldsOpenRun && item.SessionID != "" {
		p.markRunClosingLocked(serviceRunClaimKey(item.APIKeyID, item.AccountID, item.SessionID, item.RunID), now)
	}
	p.pending[entry.ID] = item
	p.startResolverLocked()
	p.workers.Add(1)
	p.mu.Unlock()
	go func() {
		defer p.workers.Done()
		defer func() {
			close(done)
			p.mu.Lock()
			if p.roundTails[sessionKey] == done {
				delete(p.roundTails, sessionKey)
			}
			p.mu.Unlock()
		}()
		if previous != nil {
			select {
			case <-previous:
			case <-p.stop:
				return
			}
		}
		if p.ctx.Err() == nil {
			p.finishRound(item)
		}
	}()
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// Stop terminates the background resolver.
func (p *photonTracker) Stop() {
	if p == nil {
		return
	}
	p.stopOnce.Do(func() {
		p.mu.Lock()
		close(p.stop)
		p.cancel()
		p.mu.Unlock()
	})
	p.workers.Wait()
}

// startResolverLocked starts the polling worker while registration is serialized.
func (p *photonTracker) startResolverLocked() {
	p.startOnce.Do(func() {
		p.workers.Add(1)
		go func() {
			defer p.workers.Done()
			p.run()
		}()
	})
}

func (p *photonTracker) run() {
	ticker := time.NewTicker(photonTickInterval)
	defer ticker.Stop()
	var (
		lastSweep        time.Time
		nextServiceCheck time.Time
		nextBalanceCheck time.Time
		fastTimer        *time.Timer
		fastCh           <-chan time.Time
	)
	stopFast := func() {
		if fastTimer != nil {
			if !fastTimer.Stop() {
				select {
				case <-fastTimer.C:
				default:
				}
			}
			fastTimer = nil
			fastCh = nil
		}
	}
	defer stopFast()

	armFast := func(now time.Time) {
		stopFast()
		delay, ok := p.nextFastWakeDelay(now)
		if !ok || delay >= photonTickInterval {
			return
		}
		if delay < 10*time.Millisecond {
			delay = 10 * time.Millisecond
		}
		fastTimer = time.NewTimer(delay)
		fastCh = fastTimer.C
	}

	// Run an initial sweep so expired or closing service buckets persisted across
	// a restart are flushed immediately without waiting for the first tick.
	bootNow := time.Now().UTC()
	p.flushDueServiceRuns(bootNow)
	nextServiceCheck = p.computeNextServiceCheck(bootNow)
	nextBalanceCheck = p.computeNextBalanceCheck(bootNow)
	armFast(bootNow)

	for {
		woke := false
		select {
		case <-p.stop:
			return
		case <-p.wake:
			woke = true
		case <-fastCh:
			woke = true
		case <-ticker.C:
		}
		now := time.Now().UTC()
		if woke || nextServiceCheck.IsZero() || !now.Before(nextServiceCheck) {
			p.flushDueServiceRuns(now)
			nextServiceCheck = p.computeNextServiceCheck(now)
		}
		if woke || nextBalanceCheck.IsZero() || !now.Before(nextBalanceCheck) {
			p.flushDueBalanceRefreshWindows(now)
			nextBalanceCheck = p.computeNextBalanceCheck(now)
		}
		p.pollDue()
		if now.Sub(lastSweep) >= openRunSweepInterval {
			lastSweep = now
			p.sweepStaleOpenRuns(now)
		}
		armFast(time.Now().UTC())
	}
}

func (p *photonTracker) computeNextServiceCheck(now time.Time) time.Time {
	if delay, ok := p.nextServiceFlushDelay(now); ok {
		return now.Add(delay)
	}
	return now.Add(openRunSweepInterval)
}

func (p *photonTracker) nextFastWakeDelay(now time.Time) (time.Duration, bool) {
	best, found := p.nextServiceFlushDelay(now)
	p.mu.Lock()
	for _, item := range p.pending {
		if item == nil || item.Done || !item.PricedOnly {
			continue
		}
		d := item.NextAt.Sub(now)
		if d < 10*time.Millisecond {
			d = 10 * time.Millisecond
		}
		if !found || d < best {
			best = d
			found = true
		}
	}
	p.mu.Unlock()
	return best, found
}

// sweepStaleOpenRuns settles rounds whose tool batch was never continued. It runs
// independently of request traffic so an abandoned round cannot stay unsettled.
func (p *photonTracker) sweepStaleOpenRuns(now time.Time) {
	if p == nil || p.store == nil || p.mgr == nil {
		return
	}
	p.mu.Lock()
	cursor := p.staleSweepCursor
	p.mu.Unlock()
	cutoff := now.Add(-openRunStaleAfter)
	items, err := p.store.ListStaleOpenRuns(cutoff, cursor)
	if err != nil {
		log.Printf("[billing] stale open round scan failed: %v", err)
		return
	}
	if len(items) == 0 && cursor != "" {
		items, err = p.store.ListStaleOpenRuns(cutoff, "")
		if err != nil {
			log.Printf("[billing] stale open round scan failed: %v", err)
			return
		}
	}
	if len(items) > 0 {
		p.mu.Lock()
		p.staleSweepCursor = items[len(items)-1].SessionKey
		p.mu.Unlock()
	}
	for _, item := range items {
		p.settleStaleOpenRun(item)
	}
}

// roundTerminal reports whether upstream already holds a settled billing state for
// the run. Such a round accepts no further finish, so its marker must be released
// instead of retried: a marker that never clears blocks every later round in its
// session, which turns one abandoned turn into per-request settlement.
func (p *photonTracker) roundTerminal(client *bohrium.Client, runID string) bool {
	if client == nil || strings.TrimSpace(runID) == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(p.ctx, 15*time.Second)
	defer cancel()
	rounds, err := client.GetSciXBillingRounds(ctx, []string{runID})
	if err != nil {
		return false
	}
	for _, round := range rounds {
		if round.RootRunID == runID && round.Settled() {
			return true
		}
	}
	return false
}

func (p *photonTracker) settleStaleOpenRun(item store.OpenRun) {
	p.mu.Lock()
	select {
	case <-p.stop:
		p.mu.Unlock()
		return
	default:
	}
	p.workers.Add(1)
	p.mu.Unlock()

	go func() {
		defer p.workers.Done()
		if p.ctx.Err() != nil || item.SessionID == "" || item.AccountID == "" || item.RunID == "" {
			return
		}
		client := p.mgr.ForAccount(item.AccountID)
		claimKey := serviceRunClaimKey(item.APIKeyID, item.AccountID, item.SessionID, item.RunID)
		if !p.beginCloseAndWaitAttached(claimKey) {
			return
		}
		// A round upstream already settled accepts no finish; releasing its marker is
		// still mandatory, otherwise the session stays blocked for every later round.
		closed := p.closeRound(client, item.RunID, item.SessionID, item.CallID, "cancelled", item.APIKeyID, item.AccountID)
		if !closed && !p.roundTerminal(client, item.RunID) {
			return
		}
		if err := p.store.ClearOpenRun(item.SessionKey, item.RunID); err != nil {
			log.Printf("[billing] run=%s clear stale open round failed: %v", item.RunID, err)
		}
		log.Printf("[billing] run=%s session=%s abandoned without a tool result; settled cancelled", item.RunID, item.SessionID)
		p.mu.Lock()
		delete(p.runSteps, item.SessionKey+"\x00"+item.RunID)
		p.mu.Unlock()
		p.enqueueSettlementPoll(item.APIKeyID, item.AccountID, item.RunID, "")
	}()
}
