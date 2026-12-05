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
	RequestID     string
	APIKeyID      string
	AccountID     string
	RunID         string
	SessionID     string
	CallID        string
	FinishStatus  string
	FirstTurn     bool
	TitlePrompt   string
	CreatedAt     time.Time
	EndedAt       time.Time
	Traceparent   string
	InputText     string
	OutputText    string
	ReasoningText string
	FinishReason  string
	StepIndex     int
	ToolCalls     []ToolCallRecord
	ToolResults   []ToolResult
	EnqueuedAt    time.Time
	NextAt        time.Time
	Deadline      time.Time
	Attempt       int
	Done          bool
	LastCost      float64
	LastState     string
	// PersistFailures counts failed terminal writes so their retry backs off
	// instead of repeating a deadline lookup every tick.
	PersistFailures int
	HoldsOpenRun    bool
	NewRun          bool
	// SkipMirror marks runs that have no session to mirror. The client's mirror
	// outbox, sessions and image resources are all keyed by a chat session, so a
	// standalone image/search service call is settled but never mirrored.
	SkipMirror bool
}

// photonTracker resolves the per-request photon cost from Bohrium's native
// billing/sessions endpoint. Each tracked request keeps its own backoff and
// deadline so a slow round never blocks unrelated requests.
type photonTracker struct {
	mgr   *bohrium.Manager
	store *store.Store
	cfg   *config.Manager

	mu               sync.Mutex
	pending          map[string]*photonPending
	finishedRuns     map[string]time.Time
	roundTails       map[string]chan struct{}
	runSteps         map[string]int
	staleSweepCursor string
	ctx              context.Context
	cancel           context.CancelFunc
	workers          sync.WaitGroup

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
		mgr:          mgr,
		store:        st,
		cfg:          cfg,
		pending:      make(map[string]*photonPending),
		finishedRuns: make(map[string]time.Time),
		roundTails:   make(map[string]chan struct{}),
		runSteps:     make(map[string]int),
		ctx:          ctx,
		cancel:       cancel,
		stop:         make(chan struct{}),
		wake:         make(chan struct{}, 1),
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
	records, err := p.store.ListPendingPhotonRecords(0)
	if err != nil {
		log.Printf("[billing] pending usage scan failed: %v", err)
		return
	}
	for _, rec := range records {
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
	item := &photonPending{
		RequestID:     entry.ID,
		APIKeyID:      entry.APIKeyID,
		AccountID:     entry.AccountID,
		RunID:         entry.RunID,
		SessionID:     entry.SessionID,
		CallID:        entry.CallID,
		FinishStatus:  status,
		FirstTurn:     entry.FirstTurn,
		TitlePrompt:   entry.TitlePrompt,
		CreatedAt:     entry.CreatedAt,
		EndedAt:       entry.EndedAt,
		Traceparent:   entry.Traceparent,
		InputText:     entry.InputText,
		OutputText:    entry.OutputText,
		ReasoningText: entry.ReasoningText,
		FinishReason:  entry.FinishReason,
		ToolCalls:     entry.ToolCalls,
		ToolResults:   entry.ToolResults,
		SkipMirror:    !mirrorEligibleRun(entry),
		EnqueuedAt:    now,
		NextAt:        now,
		Deadline:      now.Add(photonDeadline),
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
	if p.store != nil && item.SessionID != "" {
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
	var lastSweep time.Time
	for {
		select {
		case <-p.stop:
			return
		case <-p.wake:
		case <-ticker.C:
		}
		p.pollDue()
		if now := time.Now().UTC(); now.Sub(lastSweep) >= openRunSweepInterval {
			lastSweep = now
			p.sweepStaleOpenRuns(now)
		}
	}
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
	}()
}
