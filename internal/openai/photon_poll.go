package openai

import (
	"context"
	"log"
	"strings"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/store"
)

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
