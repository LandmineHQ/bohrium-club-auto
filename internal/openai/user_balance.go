package openai

import (
	"fmt"
	"math"
	"net/http"
	"time"

	"bohrium-club-auto/internal/config"
)

// UserQuotaView describes the authenticated key's own limits. It intentionally
// has no pool-account balances: those belong to the admin routing view and are
// not the caller's spendable key quota.
//
// Token mode fills the integer fields; photon mode fills the Photon* fields.
// Exactly one unit is ever active, because photon and token quota are mutually
// exclusive. The Photon* fields stay photon-denominated even though
// UserBalanceResponse reports its amount in CNY, so remaining quota is always
// readable in the unit the key is actually metered in.
type UserQuotaView struct {
	Unit               string  `json:"unit"`
	Limit              int64   `json:"limit"`
	Used               int64   `json:"used"`
	Remaining          int64   `json:"remaining"`
	DailyLimit         int64   `json:"daily_limit"`
	DailyUsed          int64   `json:"daily_used"`
	DailyRemaining     int64   `json:"daily_remaining"`
	EffectiveRemaining int64   `json:"effective_remaining"`
	PhotonLimit        int64   `json:"photon_limit"`
	PhotonUsed         float64 `json:"photon_used"`
	PhotonRemaining    float64 `json:"photon_remaining"`
	Unlimited          bool    `json:"unlimited"`
}

// UserBalanceResponse is compatible with CC Switch's generic
// {{baseUrl}}/user/balance query, which reads the numeric balance field.
//
// The reported currency follows the key's limit type. A token-limited key reports
// TOKEN; every other key reports CNY, converted from photons at
// gateway.photonPerCny (100 photons = 1 CNY by default). A key without any limit
// reports the routing pool's total spendable amount instead of a sentinel value,
// so clients always see a meaningful amount.
type UserBalanceResponse struct {
	Object       string                `json:"object"`
	IsActive     bool                  `json:"is_active"`
	IsAvailable  bool                  `json:"is_available"`
	Balance      float64               `json:"balance"`
	Currency     string                `json:"currency"`
	Unit         string                `json:"unit"`
	Unlimited    bool                  `json:"unlimited"`
	PoolTotal    float64               `json:"pool_total"`
	APIKeyID     string                `json:"api_key_id"`
	APIKeyName   string                `json:"api_key_name"`
	ExpiresAt    string                `json:"expires_at,omitempty"`
	Quota        UserQuotaView         `json:"quota"`
	BalanceInfos []BalanceCurrencyInfo `json:"balance_infos"`
	FetchedAt    string                `json:"fetched_at"`
}

func (g *Gateway) handleGetUserBalance(w http.ResponseWriter, r *http.Request) {
	key, ok := callerKeyPolicy(r.Context())
	if !ok || key.ID == "" {
		g.fail(w, r.Context(), newGatewayError("api_key_required"), failOptions{})
		return
	}
	if g.mgr == nil || g.mgr.Store() == nil {
		g.fail(w, r.Context(), newGatewayError("store_error"), failOptions{})
		return
	}
	now := time.Now().UTC()
	totalUsed, dailyUsed, err := g.mgr.Store().GatewayKeyUsageForAdmission(
		key.ID,
		now,
		g.cfg.Get().Schedule.Timezone,
	)
	if err != nil {
		g.fail(w, r.Context(), newGatewayError("store_error").WithDetail(err.Error()), failOptions{})
		return
	}
	photonUsed, err := g.mgr.Store().GatewayKeyPhotonUsageForAdmission(key.ID)
	if err != nil {
		g.fail(w, r.Context(), newGatewayError("store_error").WithDetail(err.Error()), failOptions{})
		return
	}
	resp := buildUserBalanceResponse(key, totalUsed, dailyUsed, photonUsed, g.poolTotalPhotons(), g.cfg.Get().Gateway.EffectivePhotonPerCNY(), now)
	WriteJSON(w, http.StatusOK, resp)
}

// poolTotalPhotons returns the routing pool's total spendable photons. Errors are
// non-fatal: an unavailable pool simply reports zero.
func (g *Gateway) poolTotalPhotons() float64 {
	if g == nil || g.router == nil {
		return 0
	}
	_, total, err := g.router.PoolSummary()
	if err != nil {
		return 0
	}
	return total
}

func buildUserBalanceResponse(key config.APIKey, totalUsed, dailyUsed int64, photonUsed, poolTotal, photonsPerCNY float64, now time.Time) UserBalanceResponse {
	unit := key.QuotaUnit()
	active := key.Enabled && !key.Expired(now)
	poolCNY := photonsToCNY(poolTotal, photonsPerCNY)

	resp := UserBalanceResponse{
		Object:       "balance",
		IsActive:     active,
		Currency:     config.QuotaUnitCNY,
		Unit:         config.QuotaUnitCNY,
		PoolTotal:    poolCNY,
		APIKeyID:     key.ID,
		APIKeyName:   key.Name,
		ExpiresAt:    key.ExpiresAt,
		BalanceInfos: []BalanceCurrencyInfo{},
		FetchedAt:    now.UTC().Format(time.RFC3339),
	}

	switch unit {
	case config.QuotaUnitPhoton:
		remaining := math.Max(0, float64(key.PhotonQuota)-photonUsed)
		balance := photonsToCNY(remaining, photonsPerCNY)
		resp.Balance = balance
		resp.Unlimited = false
		// Availability follows the raw photon remainder so a sub-cent remainder is
		// never rounded away into an unusable key.
		resp.IsAvailable = active && remaining > 0
		resp.Quota = UserQuotaView{
			Unit:            config.QuotaUnitPhoton,
			PhotonLimit:     key.PhotonQuota,
			PhotonUsed:      photonUsed,
			PhotonRemaining: remaining,
		}
		resp.BalanceInfos = append(resp.BalanceInfos, BalanceCurrencyInfo{
			Currency:        config.QuotaUnitCNY,
			TotalBalance:    formatCNY(balance),
			GrantedBalance:  formatCNY(photonsToCNY(float64(key.PhotonQuota), photonsPerCNY)),
			ToppedUpBalance: formatCNY(0),
		})

	case config.QuotaUnitToken:
		totalRemaining := int64(-1)
		if key.TokenQuota > 0 {
			totalRemaining = max(int64(0), key.TokenQuota-totalUsed)
		}
		dailyRemaining := int64(-1)
		if key.DailyTokenQuota > 0 {
			dailyRemaining = max(int64(0), key.DailyTokenQuota-dailyUsed)
		}
		effective := int64(-1)
		switch {
		case key.TokenQuota > 0 && key.DailyTokenQuota > 0:
			effective = min(totalRemaining, dailyRemaining)
		case key.TokenQuota > 0:
			effective = totalRemaining
		case key.DailyTokenQuota > 0:
			effective = dailyRemaining
		}
		resp.Currency = config.QuotaUnitToken
		resp.Unit = config.QuotaUnitToken
		resp.Balance = float64(effective)
		resp.Unlimited = false
		resp.IsAvailable = active && effective > 0
		resp.Quota = UserQuotaView{
			Unit:               config.QuotaUnitToken,
			Limit:              key.TokenQuota,
			Used:               totalUsed,
			Remaining:          totalRemaining,
			DailyLimit:         key.DailyTokenQuota,
			DailyUsed:          dailyUsed,
			DailyRemaining:     dailyRemaining,
			EffectiveRemaining: effective,
		}
		granted := "0"
		if key.TokenQuota > 0 {
			granted = fmt.Sprintf("%d", key.TokenQuota)
		}
		resp.BalanceInfos = append(resp.BalanceInfos, BalanceCurrencyInfo{
			Currency:        config.QuotaUnitToken,
			TotalBalance:    fmt.Sprintf("%d", effective),
			GrantedBalance:  granted,
			ToppedUpBalance: "0",
		})

	default:
		// No key-level limit: report the pool's total spendable amount so the
		// caller always sees a meaningful balance.
		resp.Balance = poolCNY
		resp.Unlimited = true
		resp.IsAvailable = active
		resp.Quota = UserQuotaView{Unit: config.QuotaUnitPhoton, Unlimited: true}
		resp.BalanceInfos = append(resp.BalanceInfos, BalanceCurrencyInfo{
			Currency:        config.QuotaUnitCNY,
			TotalBalance:    formatCNY(poolCNY),
			GrantedBalance:  formatCNY(0),
			ToppedUpBalance: formatCNY(0),
		})
	}
	return resp
}

// photonsToCNY converts a photon amount to CNY at photonsPerCNY, rounding up to
// whole cents so a nonzero remainder never displays as 0.00. The conversion is
// display-only: quota enforcement and accounting stay photon-denominated.
func photonsToCNY(photons, photonsPerCNY float64) float64 {
	if photons <= 0 {
		return 0
	}
	rate := photonsPerCNY
	if rate <= 0 || math.IsNaN(rate) || math.IsInf(rate, 0) {
		rate = config.DefaultPhotonPerCNY
	}
	// The epsilon absorbs binary floating-point overshoot so an exact amount
	// (e.g. 45 photons at a rate of 3) is not pushed into the next cent.
	cents := math.Ceil(photons*100/rate - 1e-9)
	if cents < 1 {
		cents = 1
	}
	return cents / 100
}

// formatCNY renders a CNY amount with the two decimals the balance endpoint reports.
func formatCNY(amount float64) string {
	return fmt.Sprintf("%.2f", amount)
}
