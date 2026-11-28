package openai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	PreviousRun   string
	PreviousCall  string
	NewRun        bool
}

// photonTracker resolves the per-request photon cost from Bohrium's native
// billing/sessions endpoint. Each tracked request keeps its own backoff and
// deadline so a slow round never blocks unrelated requests.
type photonTracker struct {
	mgr   *bohrium.Manager
	store *store.Store
	cfg   *config.Manager

	mu           sync.Mutex
	pending      map[string]*photonPending
	finishedRuns map[string]time.Time
	roundTails   map[string]chan struct{}
	runSteps     map[string]int
	ctx          context.Context
	cancel       context.CancelFunc
	workers      sync.WaitGroup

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

// ResumePending re-queues unresolved rows after a restart so an interrupted
// settlement is still followed up instead of staying pending forever.
func (p *photonTracker) ResumePending() {
	if p == nil || p.store == nil {
		return
	}
	records, err := p.store.ListPendingPhotonRecords(0)
	if err != nil {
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
		item.PreviousRun, item.PreviousCall = p.takeOpenRun(sessionKey)
		if len(item.ToolCalls) > 0 && status == "completed" {
			if err := p.store.SetOpenRun(sessionKey, item.RunID, item.CallID); err != nil {
				log.Printf("[billing] run=%s remember open round failed: %v", item.RunID, err)
			}
		}
	}
	item.NewRun = item.PreviousRun != item.RunID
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
	for {
		select {
		case <-p.stop:
			return
		case <-p.wake:
		case <-ticker.C:
		}
		p.pollDue()
	}
}

// finishRound calls rounds/finish so the server can settle the order. Failures are
// non-fatal: the poller still reports whatever pricing it can see.
func (p *photonTracker) finishRound(item *photonPending) {
	if item == nil || strings.TrimSpace(item.RunID) == "" || strings.TrimSpace(item.SessionID) == "" || p.mgr == nil {
		return
	}
	client := p.mgr.ForAccount(item.AccountID)
	title := fallbackSessionTitle(item.TitlePrompt)
	// Keep the auxiliary title call in the same round and before its settlement.
	if item.FirstTurn && strings.TrimSpace(item.TitlePrompt) != "" && p.titleEnabled() {
		titleCtx, titleCancel := context.WithTimeout(p.ctx, 30*time.Second)
		if generated, err := client.GenerateSciXTitle(titleCtx, item.SessionID, item.RunID, item.TitlePrompt, item.Traceparent); err == nil && generated != "" {
			title = generated
		}
		titleCancel()
	}
	if item.FirstTurn && title != "" && p.store != nil {
		sessionKey := store.ScopedSciXSessionID(item.APIKeyID, item.AccountID, item.SessionID)
		if err := p.store.SetSciXSessionTitle(sessionKey, title); err != nil {
			log.Printf("[title] run=%s persist failed: %v", item.RunID, err)
		}
	}
	if item.PreviousRun != "" && item.PreviousRun != item.RunID {
		p.closeRound(client, item.PreviousRun, item.SessionID, item.PreviousCall, "cancelled", item.APIKeyID, item.AccountID)
	}
	if p.mirrorEnabled() {
		if item.NewRun {
			p.mirrorSessionStart(client, item, title)
		}
		p.mirrorAssistantMessage(client, item)
	}
	if len(item.ToolCalls) > 0 && item.FinishStatus == "completed" && p.store != nil {
		p.emitTrace(client, item)
		return
	}
	p.closeRound(client, item.RunID, item.SessionID, item.CallID, item.FinishStatus, item.APIKeyID, item.AccountID)
	if p.mirrorEnabled() {
		p.mirrorSessionEnd(client, item)
	}
	p.mu.Lock()
	delete(p.runSteps, store.ScopedSciXSessionID(item.APIKeyID, item.AccountID, item.SessionID)+"\x00"+item.RunID)
	p.mu.Unlock()
	p.emitTrace(client, item)
}

// closeRound retries transient delivery failures and remembers only acknowledged
// finishes. The claim also includes the account and key that own the run.
func (p *photonTracker) closeRound(client *bohrium.Client, runID, sessionID, callID, status, keyID, accountID string) {
	claim := store.ScopedSciXSessionID(keyID, accountID, sessionID) + ":" + runID
	if !p.claimFinish(claim) {
		return
	}
	for attempt := 0; attempt < 3; attempt++ {
		ctx, cancel := context.WithTimeout(p.ctx, 20*time.Second)
		accepted, err := client.FinishSciXRound(ctx, runID, sessionID, callID, status)
		cancel()
		if err == nil && accepted {
			return
		}
		if p.ctx.Err() != nil {
			break
		}
		log.Printf("[billing] run=%s finish attempt=%d accepted=%v error=%v", runID, attempt+1, accepted, err)
		if attempt < 2 {
			timer := time.NewTimer(photonPollBackoff[attempt])
			select {
			case <-timer.C:
			case <-p.stop:
				timer.Stop()
			}
		}
	}
	p.mu.Lock()
	delete(p.finishedRuns, claim)
	p.mu.Unlock()
}

// takeOpenRun returns the session's unfinished run, if the gateway recorded one.
func (p *photonTracker) takeOpenRun(sessionID string) (string, string) {
	if p == nil || p.store == nil {
		return "", ""
	}
	return p.store.TakeOpenRun(sessionID)
}

// fallbackSessionTitle mirrors the client's truncated-first-message fallback.
func fallbackSessionTitle(text string) string {
	cleaned := strings.Join(strings.Fields(text), " ")
	runes := []rune(cleaned)
	if len(runes) > 20 {
		return string(runes[:20])
	}
	return cleaned
}

// titleEnabled reports whether the auxiliary title call is enabled.
func (p *photonTracker) titleEnabled() bool {
	if p == nil || p.cfg == nil {
		return false
	}
	return p.cfg.Get().Gateway.SessionTitleEnabled()
}

// mirrorEnabled reports whether the admin kept session mirroring on.
func (p *photonTracker) mirrorEnabled() bool {
	if p == nil || p.cfg == nil {
		return false
	}
	return p.cfg.Get().Gateway.SessionMirrorEnabled()
}

// mirrorSessionStart publishes the session shell, the user message and the run
// start, matching the desktop host's mirror outbox.
func (p *photonTracker) mirrorSessionStart(client *bohrium.Client, item *photonPending, title string) {
	sessionID := strings.TrimSpace(item.SessionID)
	if client == nil || sessionID == "" || strings.TrimSpace(item.RunID) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(p.ctx, 20*time.Second)
	defer cancel()
	createdAt := item.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	if item.FirstTurn {
		if err := client.MirrorSciXSession(ctx, sessionID, title, createdAt); err != nil {
			log.Printf("[mirror] session=%s run=%s operation=create_session failed: %v", sessionID, item.RunID, err)
		}
	}
	messageID := mirrorMessageID(sessionID, item.RunID, item.TitlePrompt)
	if err := client.MirrorSciXSessionEvent(ctx, sessionID, map[string]any{
		"type": "user_message",
		"message": map[string]any{
			"id":              "scix-local:" + messageID,
			"text":            item.TitlePrompt,
			"createdAt":       createdAt.Format("2006-01-02T15:04:05.000Z"),
			"fileAttachments": []any{},
		},
	}); err != nil {
		log.Printf("[mirror] session=%s run=%s operation=user_message failed: %v", sessionID, item.RunID, err)
	}
	if err := client.MirrorSciXSessionEvent(ctx, sessionID, map[string]any{
		"type": "workflow_started",
		"workflow": map[string]any{
			"id":            item.RunID,
			"sessionId":     sessionID,
			"userMessageId": "scix-local:" + messageID,
			"startedAt":     createdAt.Format("2006-01-02T15:04:05.000Z"),
		},
	}); err != nil {
		log.Printf("[mirror] session=%s run=%s operation=workflow_started failed: %v", sessionID, item.RunID, err)
	}
}

// mirrorAssistantMessage stores the public model output before closing its run.
// The mirror API uses a strict task schema, distinct from its read projection.
func (p *photonTracker) mirrorAssistantMessage(client *bohrium.Client, item *photonPending) {
	if client == nil || item == nil || item.SessionID == "" || item.RunID == "" {
		return
	}
	start, end := item.CreatedAt.UTC(), item.EndedAt.UTC()
	if start.IsZero() {
		start = time.Now().UTC()
	}
	if end.IsZero() || end.Before(start) {
		end = start
	}
	identity := item.CallID
	if identity == "" {
		identity = item.RequestID
	}
	if identity == "" {
		identity = item.OutputText + "\x00" + item.ReasoningText
	}
	toolCalls := make([]map[string]any, 0, len(item.ToolCalls))
	for _, call := range item.ToolCalls {
		var args any
		if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil {
			args = map[string]any{"raw": call.Arguments}
		}
		toolCalls = append(toolCalls, map[string]any{
			"toolCallId": call.ID, "toolName": call.Name, "args": args,
		})
	}
	status := "completed"
	if item.FinishStatus != "completed" {
		status = "error"
	}
	stepIndex := item.StepIndex
	if stepIndex < 1 {
		stepIndex = 1
	}
	ctx, cancel := context.WithTimeout(p.ctx, 20*time.Second)
	defer cancel()
	if err := client.MirrorSciXSessionEvent(ctx, item.SessionID, map[string]any{
		"type": "assistant_message",
		"task": map[string]any{
			"id":         "scix-local:" + mirrorMessageID(item.SessionID, item.RunID, "assistant:"+identity),
			"workflowId": item.RunID,
			"stepIndex":  stepIndex,
			"startedAt":  start.Format("2006-01-02T15:04:05.000Z"),
			"endedAt":    end.Format("2006-01-02T15:04:05.000Z"),
			"status":     status,
			"output": map[string]any{
				"text": item.OutputText, "reasoning": item.ReasoningText, "toolCalls": toolCalls,
			},
		},
	}); err != nil {
		log.Printf("[mirror] session=%s run=%s operation=assistant_message failed: %v", item.SessionID, item.RunID, err)
	}
}

// mirrorSessionEnd closes the mirrored run with its terminal status.
func (p *photonTracker) mirrorSessionEnd(client *bohrium.Client, item *photonPending) {
	if client == nil || strings.TrimSpace(item.SessionID) == "" || strings.TrimSpace(item.RunID) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(p.ctx, 20*time.Second)
	defer cancel()
	if err := client.MirrorSciXSessionEvent(ctx, item.SessionID, map[string]any{
		"type": "workflow_terminal",
		"workflow": map[string]any{
			"id":      item.RunID,
			"status":  item.FinishStatus,
			"endedAt": time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		},
	}); err != nil {
		log.Printf("[mirror] session=%s run=%s operation=workflow_terminal failed: %v", item.SessionID, item.RunID, err)
	}
}

// mirrorMessageID derives a stable per-message identifier.
func mirrorMessageID(sessionID, runID, text string) string {
	sum := sha256.Sum256([]byte(sessionID + "\x00" + runID + "\x00" + text))
	return hex.EncodeToString(sum[:])
}

// claimFinish reports whether this process should close the given run, and marks
// it so duplicate requests for the same run do not re-settle it.
func (p *photonTracker) claimFinish(runID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.finishedRuns == nil {
		p.finishedRuns = make(map[string]time.Time)
	}
	now := time.Now().UTC()
	if _, seen := p.finishedRuns[runID]; seen {
		return false
	}
	for id, at := range p.finishedRuns {
		if now.Sub(at) > time.Hour {
			delete(p.finishedRuns, id)
		}
	}
	p.finishedRuns[runID] = now
	return true
}

// resume re-queues a persisted row without repeating rounds/finish.
func (p *photonTracker) resume(entry RequestLogEntry) {
	if p == nil || strings.TrimSpace(entry.RunID) == "" || strings.TrimSpace(entry.ID) == "" {
		return
	}
	now := time.Now().UTC()
	item := &photonPending{
		RequestID: entry.ID, APIKeyID: entry.APIKeyID, AccountID: entry.AccountID,
		RunID: entry.RunID, EnqueuedAt: now, NextAt: now, Deadline: now.Add(photonDeadline),
		LastCost: entry.PhotonCost, LastState: entry.PhotonState,
	}
	p.mu.Lock()
	select {
	case <-p.stop:
		p.mu.Unlock()
		return
	default:
	}
	p.pending[entry.ID] = item
	p.startResolverLocked()
	p.mu.Unlock()
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// pollDue resolves every request whose backoff has elapsed, grouping by account
// and batching up to SciXBillingMaxBatch run IDs per call.
func (p *photonTracker) pollDue() {
	now := time.Now().UTC()
	type accountBatch struct {
		accountID string
		items     []*photonPending
	}
	batches := make(map[string]*accountBatch)
	p.mu.Lock()
	for id, item := range p.pending {
		if item.Done {
			delete(p.pending, id)
			continue
		}
		if now.Before(item.NextAt) {
			continue
		}
		batch := batches[item.AccountID]
		if batch == nil {
			batch = &accountBatch{accountID: item.AccountID}
			batches[item.AccountID] = batch
		}
		batch.items = append(batch.items, item)
	}
	p.mu.Unlock()

	for _, batch := range batches {
		if batch.accountID == "" {
			p.markUnknown(batch.items, "missing_account")
			continue
		}
		client := p.mgr.ForAccount(batch.accountID)
		for start := 0; start < len(batch.items); start += bohrium.SciXBillingMaxBatch {
			end := min(start+bohrium.SciXBillingMaxBatch, len(batch.items))
			chunk := batch.items[start:end]
			runIDs := make([]string, 0, len(chunk))
			for _, item := range chunk {
				runIDs = append(runIDs, item.RunID)
			}
			ctx, cancel := context.WithTimeout(p.ctx, 15*time.Second)
			rounds, err := client.GetSciXBillingRounds(ctx, runIDs)
			cancel()
			if err != nil {
				p.scheduleRetry(chunk, now)
				continue
			}
			byRun := make(map[string]bohrium.SciXBillingRound, len(rounds))
			for _, round := range rounds {
				byRun[round.RootRunID] = round
			}
			for _, item := range chunk {
				round, ok := byRun[item.RunID]
				if !ok || round.SceneType != bohrium.SciXBillingSceneTypeRound {
					p.scheduleRetry([]*photonPending{item}, now)
					continue
				}
				p.apply(item, round)
			}
		}
	}
}

func (p *photonTracker) apply(item *photonPending, round bohrium.SciXBillingRound) {
	cost, state := photonCostFromRound(round)
	if state == "" {
		p.scheduleRetry([]*photonPending{item}, time.Now().UTC())
		return
	}
	if state == store.PhotonStateSettled {
		if !p.finish(item, state, cost) {
			p.scheduleRetry([]*photonPending{item}, time.Now().UTC())
		}
		return
	}
	// A zero estimate is still known pricing and must advance the state.
	if cost != item.LastCost || state != item.LastState {
		if err := p.store.UpdateGatewayUsagePhoton(item.RequestID, item.APIKeyID, state, cost); err == nil {
			item.LastCost = cost
			item.LastState = state
		}
	}
	p.scheduleRetry([]*photonPending{item}, time.Now().UTC())
}

func (p *photonTracker) finish(item *photonPending, state string, cost float64) bool {
	if err := p.store.UpdateGatewayUsagePhoton(item.RequestID, item.APIKeyID, state, cost); err != nil {
		log.Printf("[billing] request=%s persist cost failed: %v", item.RequestID, err)
		return false
	}
	item.LastCost = cost
	item.LastState = state
	item.Done = true
	p.mu.Lock()
	delete(p.pending, item.RequestID)
	p.mu.Unlock()
	return true
}

func (p *photonTracker) markUnknown(items []*photonPending, reason string) {
	_ = reason
	for _, item := range items {
		if !p.finish(item, store.PhotonStateUnknown, item.LastCost) {
			item.NextAt = time.Now().UTC().Add(photonPollBackoff[0])
		}
	}
}

func (p *photonTracker) scheduleRetry(items []*photonPending, now time.Time) {
	for _, item := range items {
		if now.After(item.Deadline) {
			// Give up polling, but keep whatever we learned: a priced estimate is
			// still meaningful and must not degrade to "unknown". Only rows with no
			// pricing at all become unknown.
			state := store.PhotonStateUnknown
			if item.LastState == store.PhotonStatePriced || item.LastCost > 0 {
				state = store.PhotonStatePriced
			}
			if !p.finish(item, state, item.LastCost) {
				item.NextAt = now.Add(photonPollBackoff[0])
			}
			continue
		}
		delay := photonPollBackoff[min(item.Attempt, len(photonPollBackoff)-1)]
		item.Attempt++
		item.NextAt = now.Add(delay)
	}
}

// photonCostFromRound converts a billing round into a persisted cost. Settled
// rounds yield the server-provided integer; unsettled rounds yield the sum of
// per-call pricing as an estimate. The tracker never rounds on its own.
func photonCostFromRound(round bohrium.SciXBillingRound) (float64, string) {
	if round.Settled() {
		if round.ActualAmount != nil && *round.ActualAmount >= 0 {
			return float64(*round.ActualAmount), store.PhotonStateSettled
		}
		return float64(round.Amount.TotalAmount), store.PhotonStateSettled
	}
	if total, ok := round.PricedTotal(); ok {
		return total, store.PhotonStatePriced
	}
	return 0, ""
}
