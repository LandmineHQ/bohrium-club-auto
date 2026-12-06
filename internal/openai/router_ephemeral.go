package openai

import (
	"context"
	"strings"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/store"
)

type bindingOpKind uint8

const (
	bindingOpTouch bindingOpKind = iota + 1
	bindingOpRebind
	bindingOpUpsert
)

type pendingSessionBinding struct {
	kind             bindingOpKind
	sessionHash      string
	accountID        string
	sessionID        string
	runID            string
	sessionCreatedAt string
	modelHint        string
	now              time.Time
}

// pickHealthyPoolAccount loads explicitly pooled healthy accounts, refreshes any
// account that lacks a balance snapshot yet, and samples one by effective balance.
func (r *PoolRouter) pickHealthyPoolAccount(ctx context.Context, exclude map[string]bool, now time.Time) (store.Account, error) {
	poolAccounts, err := r.store.ListPoolAccounts()
	if err != nil {
		return store.Account{}, err
	}
	if len(poolAccounts) == 0 {
		return store.Account{}, ErrEmptyPool
	}

	candidates := make([]store.Account, 0, len(poolAccounts))
	for _, acc := range poolAccounts {
		if exclude[acc.ID] {
			continue
		}
		if acc.IsHealthyForPool(now) {
			candidates = append(candidates, acc)
		}
	}
	if len(candidates) == 0 {
		return store.Account{}, ErrNoHealthyPoolAccount
	}

	// If any pooled candidate has never fetched its balance snapshot yet, refresh it quickly (bounded 5s)
	// so newly dragged-in accounts participate with accurate real photon weights on their first request.
	for i := range candidates {
		if candidates[i].BalanceUpdatedAt.IsZero() {
			subCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			if assets, bErr := r.mgr.RefreshAccountBalance(subCtx, candidates[i].ID); bErr == nil && assets != nil {
				candidates[i].PhotonBalance = assets.PhotonBalance
				candidates[i].OrgBalance = assets.OrgBalance
				candidates[i].WalletBalanceCNY = assets.WalletBalance
				candidates[i].BalanceUpdatedAt = now
			}
			cancel()
		}
	}

	return PickWeightedByBalance(candidates), nil
}

// selectEphemeralAccount chooses a healthy pooled account without reading or
// writing SQLite session_bindings. Non-primary models use this path so auxiliary
// requests never create sticky 7-day bindings or perturb an active chat binding.
func (r *PoolRouter) selectEphemeralAccount(ctx context.Context, req RouteRequest, now time.Time) (*RouteDecision, error) {
	sessCreatedAt := now.Format("2006-01-02T15:04:05.000Z")
	if prevAccID := strings.TrimSpace(req.PrevRespAccountID); prevAccID != "" && !req.ExcludeAccountIDs[prevAccID] {
		if acc, ok, aErr := r.store.GetAccount(prevAccID); aErr == nil && ok && acc.IsHealthyForPool(now) {
			return &RouteDecision{
				Account:          *acc,
				Client:           r.mgr.ForAccount(acc.ID),
				SciXSessionID:    bohrium.NewCanonicalUUID(),
				SciXRunID:        bohrium.NewCanonicalUUID(),
				SessionCreatedAt: sessCreatedAt,
				Mode:             "ephemeral",
			}, nil
		}
	}

	chosen, err := r.pickHealthyPoolAccount(ctx, req.ExcludeAccountIDs, now)
	if err != nil {
		return nil, err
	}
	return &RouteDecision{
		Account:          chosen,
		Client:           r.mgr.ForAccount(chosen.ID),
		SciXSessionID:    bohrium.NewCanonicalUUID(),
		SciXRunID:        bohrium.NewCanonicalUUID(),
		SessionCreatedAt: sessCreatedAt,
		Mode:             "ephemeral",
	}, nil
}

// CommitSessionBinding persists a deferred binding decision once the handler has
// confirmed the request targets a primary conversation model.
func (r *PoolRouter) CommitSessionBinding(decision *RouteDecision, modelHint string) error {
	if r == nil || decision == nil || decision.pending == nil {
		return nil
	}
	p := decision.pending
	decision.pending = nil
	if hint := strings.TrimSpace(modelHint); hint != "" {
		p.modelHint = hint
	}
	switch p.kind {
	case bindingOpTouch:
		return r.store.TouchSessionBinding(p.sessionHash, p.runID, p.modelHint, p.now)
	case bindingOpRebind:
		b, err := r.store.RebindSession(p.sessionHash, p.accountID, p.sessionID, p.runID, p.modelHint, p.now)
		if err != nil {
			return err
		}
		if b != nil {
			decision.SciXSessionID = b.SciXSessionID
			decision.SessionCreatedAt = b.SessionCreatedAt
		}
		return nil
	case bindingOpUpsert:
		return r.store.UpsertSessionBinding(store.SessionBinding{
			SessionHash:      p.sessionHash,
			AccountID:        p.accountID,
			SciXSessionID:    p.sessionID,
			SciXRunID:        p.runID,
			SessionCreatedAt: p.sessionCreatedAt,
			ModelHint:        p.modelHint,
			HitCount:         1,
			CreatedAt:        p.now,
			LastUsedAt:       p.now,
			ExpiresAt:        p.now.Add(store.SessionBindingTTL),
		})
	default:
		return nil
	}
}

// DetachEphemeral discards any deferred binding write and detaches a non-primary
// model request from any primary chat session it might have matched.
func (r *PoolRouter) DetachEphemeral(ctx context.Context, decision *RouteDecision, explicitAcc, prevRespAccountID string, exclude map[string]bool) (*RouteDecision, error) {
	if decision == nil {
		return nil, nil
	}
	decision.pending = nil
	if decision.Mode == "direct" {
		cp := *decision
		cp.SessionHash = ""
		cp.SciXSessionID = bohrium.NewCanonicalUUID()
		cp.SciXRunID = bohrium.NewCanonicalUUID()
		cp.SessionCreatedAt = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
		cp.ContinuedRun = false
		return &cp, nil
	}
	if decision.Mode == "bound" {
		return r.SelectAccount(ctx, RouteRequest{
			ExplicitAccountID:  explicitAcc,
			PrevRespAccountID:  prevRespAccountID,
			ExcludeAccountIDs:  exclude,
			SkipSessionBinding: true,
		})
	}
	cp := *decision
	cp.SessionHash = ""
	cp.ContinuedRun = false
	cp.Mode = "ephemeral"
	return &cp, nil
}

// finalizeModelRoute commits a deferred 7-day binding for primary conversation
// models or detaches non-primary models onto an ephemeral route before upstream
// admission and request normalization.
func (g *Gateway) finalizeModelRoute(
	ctx context.Context,
	sc *requestScope,
	decision *RouteDecision,
	model bohrium.SciXModel,
	cat *bohrium.SciXModelCatalog,
	explicitAcc, prevAccountID string,
	excluded map[string]bool,
	tel *reqTelemetry,
) (*RouteDecision, bool, string, *GatewayError) {
	primaryAgent := cat.IsPrimaryAgentModel(model)
	auxPurpose := cat.AuxiliaryPurpose(model.ID)
	if primaryAgent {
		if cErr := g.router.CommitSessionBinding(decision, model.ID); cErr != nil {
			return nil, false, "", poolRouteError(cErr)
		}
		return decision, true, auxPurpose, nil
	}
	detached, dErr := g.router.DetachEphemeral(ctx, decision, explicitAcc, prevAccountID, excluded)
	if dErr != nil {
		return nil, false, "", poolRouteError(dErr)
	}
	if sc != nil {
		sc.setRoute(detached)
	}
	tel.SessionHash = ""
	tel.NonPrimaryModel = true
	return detached, false, auxPurpose, nil
}
