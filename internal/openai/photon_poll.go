package openai

import (
	"context"
	"log"
	"strings"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/store"
)

// pollContext is the tracker's cancellation context, never nil: a detached tracker
// in a test must still bound its per-batch timeout.
func pollContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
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
	p.pollMu.Lock()
	defer p.pollMu.Unlock()
	now := time.Now().UTC()
	type accountBatch struct {
		accountID string
		items     []*photonPending
	}
	batches := make(map[string]*accountBatch)
	// Expired rows are collected in the same pass and under the same lock, so the
	// set is consistent with the batches it is resolved against.
	expired := make([]*photonPending, 0)
	p.mu.Lock()
	for id, item := range p.pending {
		if item.Done {
			delete(p.pending, id)
			continue
		}
		// A zero deadline is an unarmed row: its settlement window has not opened
		// yet because rounds/finish has not been acknowledged, so it stays pollable
		// and never counts as expired.
		if !item.Deadline.IsZero() && now.After(item.Deadline) {
			if item.PricedOnly {
				if now.Before(item.NextAt) {
					item.Done = true
					delete(p.pending, id)
					continue
				}
			} else {
				expired = append(expired, item)
			}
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

	// Resolve every expired row once, before the per-account polling pass, so an
	// expired row is answered by one batched lookup instead of by a single-run
	// call from each of the per-row retry paths below.
	settled := p.finalRoundLookup(expired, now)

	baseCtx := pollContext(p.ctx)
	for _, batch := range batches {
		if batch.accountID == "" {
			p.markUnknown(batch.items, "missing_account")
			continue
		}
		client := p.mgr.ForAccount(batch.accountID)
		batchSize := client.ActiveDesktopProfile().BillingBatchSize()
		for start := 0; start < len(batch.items); start += batchSize {
			end := min(start+batchSize, len(batch.items))
			chunk := batch.items[start:end]
			runIDs := make([]string, 0, len(chunk))
			for _, item := range chunk {
				runIDs = append(runIDs, item.RunID)
			}
			ctx, cancel := context.WithTimeout(baseCtx, 15*time.Second)
			rounds, err := client.GetSciXBillingRounds(ctx, runIDs)
			cancel()
			if err != nil {
				p.scheduleRetryWith(chunk, now, settled)
				continue
			}
			byRun := make(map[string]bohrium.SciXBillingRound, len(rounds))
			for _, round := range rounds {
				byRun[round.RootRunID] = round
			}
			for _, item := range chunk {
				round, ok := byRun[item.RunID]
				if !ok || round.SceneType != bohrium.SciXBillingSceneTypeRound {
					p.scheduleRetryWith([]*photonPending{item}, now, settled)
					continue
				}
				p.apply(item, round, settled)
			}
		}
	}
}

func (p *photonTracker) apply(item *photonPending, round bohrium.SciXBillingRound, settled map[string]settledCost) {
	cost, state := photonCostFromRound(round)
	if state == "" {
		p.scheduleRetryWith([]*photonPending{item}, time.Now().UTC(), settled)
		return
	}
	if state == store.PhotonStateSettled {
		if !p.finish(item, state, cost) {
			p.scheduleRetryWith([]*photonPending{item}, time.Now().UTC(), settled)
			return
		}
		if item.PricedOnly {
			p.retireAlreadySettledServiceRun(item.RunID)
		}
		return
	}
	// A zero estimate is still known pricing and must advance the state.
	if item.ForceRefresh || cost != item.LastCost || state != item.LastState {
		if err := p.store.UpdateGatewayUsagePhotonForAccount(item.RequestID, item.APIKeyID, item.AccountID, state, cost); err == nil {
			item.LastCost = cost
			item.LastState = state
			item.ForceRefresh = false
			// A recorded amount is the only thing that arms the account's fixed
			// post-settlement balance window.
			p.armBalanceRefreshWindow(item.AccountID)
			if item.PricedOnly && cost > item.InitialCost {
				p.dropPending(item)
				return
			}
		}
	}
	p.scheduleRetryWith([]*photonPending{item}, time.Now().UTC(), settled)
}

func (p *photonTracker) dropPending(item *photonPending) {
	if item == nil {
		return
	}
	p.mu.Lock()
	item.Done = true
	delete(p.pending, item.pendingKey())
	p.mu.Unlock()
}

func (p *photonTracker) finish(item *photonPending, state string, cost float64) bool {
	if err := p.store.UpdateGatewayUsagePhotonForAccount(item.RequestID, item.APIKeyID, item.AccountID, state, cost); err != nil {
		log.Printf("[billing] request=%s persist cost failed: %v", item.RequestID, err)
		return false
	}
	// Only a recorded priced/settled amount starts the account's balance window;
	// unknown never does, because it carries no number to reconcile against.
	if state == store.PhotonStatePriced || state == store.PhotonStateSettled {
		p.armBalanceRefreshWindow(item.AccountID)
	}
	p.mu.Lock()
	item.LastCost = cost
	item.LastState = state
	item.Done = true
	delete(p.pending, item.pendingKey())
	p.mu.Unlock()
	return true
}

func (p *photonTracker) markUnknown(items []*photonPending, reason string) {
	_ = reason
	for _, item := range items {
		if item.PricedOnly {
			p.dropPending(item)
			continue
		}
		if !p.finish(item, store.PhotonStateUnknown, item.LastCost) {
			p.mu.Lock()
			item.NextAt = time.Now().UTC().Add(photonPollBackoff[0])
			p.mu.Unlock()
		}
	}
}

func (p *photonTracker) scheduleRetry(items []*photonPending, now time.Time) {
	p.scheduleRetryWith(items, now, nil)
}

// scheduleRetryWith re-schedules items, reusing an expired-row lookup that the
// caller already made this tick. Passing nil makes the lookup here.
func (p *photonTracker) scheduleRetryWith(items []*photonPending, now time.Time, known map[string]settledCost) {
	// Resolve every expired row in this batch in one lookup per account. A
	// per-row lookup here would multiply a single upstream failure into one slow
	// request per row at the exact moment the upstream is already unhealthy, so
	// the expired set is collected first and asked for once.
	settled := known
	if settled == nil {
		settled = p.finalRoundLookup(items, now)
	}
	for _, item := range items {
		// An unarmed row has not finished its round yet; expiring it here would
		// settle a tool round that upstream is still holding open.
		if !item.Deadline.IsZero() && now.After(item.Deadline) {
			if item.PricedOnly {
				p.dropPending(item)
				continue
			}
			// Give up polling, but keep whatever we learned: a priced estimate is
			// still meaningful and must not degrade to "unknown". Only rows with no
			// pricing at all become unknown.
			if round, ok := settled[item.RunID]; ok {
				if p.finish(item, round.state, round.cost) {
					continue
				}
			}
			state := store.PhotonStateUnknown
			if item.LastState == store.PhotonStatePriced || item.LastCost > 0 {
				state = store.PhotonStatePriced
			}
			if !p.finish(item, state, item.LastCost) {
				p.backoffPersist(item, now)
			}
			continue
		}
		delay := photonPollBackoff[min(item.Attempt, len(photonPollBackoff)-1)]
		item.Attempt++
		p.mu.Lock()
		item.NextAt = now.Add(delay)
		p.mu.Unlock()
	}
}

// backoffPersist re-schedules a row whose terminal write failed. Without a cap the
// same row would re-enter the deadline lookup every tick and repeat a 15s upstream
// call forever, so the retry interval grows and stops at the last backoff step.
func (p *photonTracker) backoffPersist(item *photonPending, now time.Time) {
	item.PersistFailures++
	idx := min(item.PersistFailures, len(photonPollBackoff)-1)
	p.mu.Lock()
	item.NextAt = now.Add(photonPollBackoff[idx])
	p.mu.Unlock()
}

// settledCost is a confirmed zero-or-greater charge read from the upstream ledger.
type settledCost struct {
	cost  float64
	state string
}

// finalRoundLookup makes one last authoritative attempt for every past-deadline row
// before it is written as unknown. A round that was still absent from
// billing/sessions while the deadline ran out usually appears moments later, and a
// cancelled round is frequently settled at zero: recording "unknown" for it reports
// missing billing where the upstream in fact confirmed a zero charge. Only a settled
// round is trusted here; anything else keeps the previous conservative state.
// Rows are grouped by account and queried in one batch each, since the endpoint
// accepts a run-ID batch and one round trip per settled row would be wasteful.
func (p *photonTracker) finalRoundLookup(items []*photonPending, now time.Time) map[string]settledCost {
	out := make(map[string]settledCost)
	if p == nil || p.mgr == nil {
		return out
	}
	if p.ctx != nil {
		if err := p.ctx.Err(); err != nil {
			return out
		}
	}
	// Every account's batch gets its own timeout, but a cancelled tracker must not
	// start new ones: shutdown would otherwise wait out one timeout per account.
	baseCtx := pollContext(p.ctx)
	byAccount := make(map[string][]string)
	for _, item := range items {
		if item == nil || item.PricedOnly || item.AccountID == "" || item.Deadline.IsZero() || !now.After(item.Deadline) {
			continue
		}
		runID := strings.TrimSpace(item.RunID)
		if runID == "" {
			continue
		}
		byAccount[item.AccountID] = append(byAccount[item.AccountID], runID)
	}
	for accountID, runIDs := range byAccount {
		if p.ctx != nil {
			if err := p.ctx.Err(); err != nil {
				return out
			}
		}
		client := p.mgr.ForAccount(accountID)
		if client == nil {
			continue
		}
		batchSize := client.ActiveDesktopProfile().BillingBatchSize()
		for start := 0; start < len(runIDs); start += batchSize {
			end := min(start+batchSize, len(runIDs))
			ctx, cancel := context.WithTimeout(baseCtx, 15*time.Second)
			rounds, err := client.GetSciXBillingRounds(ctx, runIDs[start:end])
			cancel()
			if err != nil {
				// A batch failure is logged once: a silent lookup leaves an operator
				// staring at a table of "unknown" with no evidence of why.
				log.Printf("[billing] deadline lookup failed for %d run(s) on account %s: %v", len(runIDs[start:end]), accountID, err)
				continue
			}
			for _, round := range rounds {
				if round.SceneType != bohrium.SciXBillingSceneTypeRound {
					continue
				}
				cost, state := photonCostFromRound(round)
				if state != store.PhotonStateSettled {
					continue
				}
				if _, seen := out[round.RootRunID]; seen {
					continue
				}
				out[round.RootRunID] = settledCost{cost: cost, state: state}
			}
		}
	}
	return out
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
