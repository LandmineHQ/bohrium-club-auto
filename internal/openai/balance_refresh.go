package openai

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"log"
	"math"
	"strings"
	"time"
)

// This file implements the single deliberate exception to the console's
// manual-only balance model: recording a real billing amount may, after a
// randomised cooling window, sample one account's live photon balance.
//
// The rules keep that exception narrow and non-repeating:
//   - only a recorded priced/settled amount arms a window (never a boot, a timer,
//     or an admin page load), and the first amount fixes a random 3-10 minute due
//     time that later amounts merge into instead of postponing;
//   - when the window comes due it is consumed exactly once, so one window can
//     never produce a query storm;
//   - a 25% draw decides whether that one opportunity is used at all; an
//     unsampled window simply ends and the next recorded amount arms a new one;
//   - the query is asynchronous, per account, bounded by a timeout, and a failure
//     only logs: the settlement it followed is already recorded and must not be
//     affected.
const (
	defaultBalanceRefreshMinDelay = 3 * time.Minute
	defaultBalanceRefreshMaxDelay = 10 * time.Minute
	// defaultBalanceRefreshSampleRate is the fraction of due windows that spend a
	// live query. The rest rely on the local estimate until the next settlement.
	defaultBalanceRefreshSampleRate = 0.25
	// defaultBalanceRefreshTimeout bounds the live balance request so a slow
	// upstream cannot pin a worker indefinitely.
	defaultBalanceRefreshTimeout = 20 * time.Second
	// maxBalanceRefreshBatch limits how many due windows one pass handles.
	maxBalanceRefreshBatch = 8
)

// armBalanceRefreshWindow starts the random cooling window for an account whose
// billing amount was just recorded. A window that is already open is left exactly
// as it is, which makes the delay a fixed post-settlement window rather than a
// debounce that continuous traffic can postpone forever.
func (p *photonTracker) armBalanceRefreshWindow(accountID string) {
	if p == nil || p.store == nil || strings.TrimSpace(accountID) == "" {
		return
	}
	now := p.nowUTC()
	if err := p.store.ArmBalanceRefreshWindow(accountID, now, now.Add(p.balanceRefreshDelay())); err != nil {
		log.Printf("[balance] account=%s arm refresh window failed: %v", accountID, err)
		return
	}
	p.wakeLoop()
}

// balanceRefreshDelay draws the random cooling delay in [min, max).
func (p *photonTracker) balanceRefreshDelay() time.Duration {
	minDelay := p.balanceRefreshMin
	if minDelay <= 0 {
		minDelay = defaultBalanceRefreshMinDelay
	}
	maxDelay := p.balanceRefreshMax
	if maxDelay <= minDelay {
		maxDelay = defaultBalanceRefreshMaxDelay
	}
	if maxDelay <= minDelay {
		return minDelay
	}
	span := maxDelay - minDelay
	return minDelay + time.Duration(p.randFloat64()*float64(span))
}

// nowUTC is the tracker clock. Tests replace it to make window boundaries
// deterministic; production always reads the wall clock.
func (p *photonTracker) nowUTC() time.Time {
	if p != nil && p.now != nil {
		return p.now().UTC()
	}
	return time.Now().UTC()
}

// randFloat64 returns a uniform value in [0,1). crypto/rand keeps the sampling
// draw and the delay unpredictable from outside the process.
func (p *photonTracker) randFloat64() float64 {
	if p != nil && p.randFloat != nil {
		return p.randFloat()
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0
	}
	return float64(binary.BigEndian.Uint64(b[:])>>11) / float64(uint64(1)<<53)
}

// flushDueBalanceRefreshWindows handles every window whose due time has passed.
// The window is claimed before the sampling draw, so a window another pass already
// consumed can never produce a second query.
func (p *photonTracker) flushDueBalanceRefreshWindows(now time.Time) {
	if p == nil || p.store == nil || (p.mgr == nil && p.refreshLiveBalance == nil) {
		return
	}
	windows, err := p.store.ListDueBalanceRefreshWindows(now, maxBalanceRefreshBatch)
	if err != nil {
		log.Printf("[balance] list due refresh windows failed: %v", err)
		return
	}
	for _, window := range windows {
		if p.ctx != nil && p.ctx.Err() != nil {
			return
		}
		claimed, err := p.store.ConsumeBalanceRefreshWindow(window.AccountID)
		if err != nil {
			log.Printf("[balance] account=%s claim refresh window failed: %v", window.AccountID, err)
			continue
		}
		if !claimed {
			continue
		}
		if p.randFloat64() >= p.balanceRefreshSampleRate() {
			continue
		}
		p.startBalanceRefresh(window.AccountID)
	}
}

// computeNextBalanceCheck reports when the next pending window falls due. With no
// window it falls back to the ordinary sweep interval, so the loop keeps its usual
// cadence without polling the table on every tick.
func (p *photonTracker) computeNextBalanceCheck(now time.Time) time.Time {
	if p == nil || p.store == nil {
		return now.Add(openRunSweepInterval)
	}
	dueAt, ok, err := p.store.NextBalanceRefreshDueAt()
	if err != nil || !ok {
		return now.Add(openRunSweepInterval)
	}
	delay := dueAt.Sub(now)
	if delay < 10*time.Millisecond {
		delay = 10 * time.Millisecond
	}
	return now.Add(delay)
}

func (p *photonTracker) balanceRefreshSampleRate() float64 {
	if p != nil && p.balanceSample > 0 {
		return math.Min(1, p.balanceSample)
	}
	return defaultBalanceRefreshSampleRate
}

func (p *photonTracker) balanceRefreshTimeout() time.Duration {
	if p != nil && p.balanceTimeout > 0 {
		return p.balanceTimeout
	}
	return defaultBalanceRefreshTimeout
}

// startBalanceRefresh launches one bounded, per-account live balance query. It is
// tracked by the tracker's own wait group, so shutdown waits for it instead of
// letting a request run into a closing store.
func (p *photonTracker) startBalanceRefresh(accountID string) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return
	}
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
		ctx, cancel := context.WithTimeout(pollContext(p.ctx), p.balanceRefreshTimeout())
		defer cancel()
		var err error
		if p.refreshLiveBalance != nil {
			_, err = p.refreshLiveBalance(ctx, accountID)
		} else {
			_, err = p.mgr.RefreshAccountBalance(ctx, accountID)
		}
		if err != nil {
			log.Printf("[balance] account=%s settlement-driven refresh failed: %v", accountID, err)
			return
		}
		log.Printf("[balance] account=%s settlement-driven refresh completed", accountID)
	}()
}
