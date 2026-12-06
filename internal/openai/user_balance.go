package openai

import (
	"encoding/json"
	"math"
	"math/big"
	"net/http"
	"strconv"
	"time"

	"bohrium-club-auto/internal/config"
)

// UserQuotaView describes the authenticated key's limits in their metered unit.
// Photon fields remain in PHOTON even when the display currency is CNY.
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
	PhotonDailyLimit   int64   `json:"photon_daily_limit"`
	PhotonDailyUsed    float64 `json:"photon_daily_used"`
	PhotonDailyRemain  float64 `json:"photon_daily_remaining"`
	Unlimited          bool    `json:"unlimited"`
}

// UserBalanceResponse supports the generic {{baseUrl}}/user/balance query.
// Token-limited keys always report TOKEN. Other keys use the configured display
// currency, defaulting to PHOTON. PoolTotal independently remains in PHOTON.
// json.Number keeps integer quotas exact and CNY amounts at two decimal places
// while encoding both as JSON numbers.
type UserBalanceResponse struct {
	Object       string                `json:"object"`
	IsActive     bool                  `json:"is_active"`
	IsAvailable  bool                  `json:"is_available"`
	Balance      json.Number           `json:"balance"`
	Currency     string                `json:"currency"`
	Unit         string                `json:"unit"`
	Unlimited    bool                  `json:"unlimited"`
	PoolTotal    int64                 `json:"pool_total"`
	PoolUnit     string                `json:"pool_unit"`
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
	cfg := g.cfg.Get()
	now := time.Now().UTC()
	totalUsed, dailyUsed, err := g.mgr.Store().GatewayKeyUsageForAdmission(key.ID, now, cfg.Schedule.Timezone)
	if err != nil {
		g.fail(w, r.Context(), newGatewayError("store_error").WithDetail(err.Error()), failOptions{})
		return
	}
	photonUsed, err := g.mgr.Store().GatewayKeyPhotonUsageForAdmission(key.ID)
	if err != nil {
		g.fail(w, r.Context(), newGatewayError("store_error").WithDetail(err.Error()), failOptions{})
		return
	}
	dailyPhotonUsed, err := g.mgr.Store().GatewayKeyDailyPhotonUsageForAdmission(key.ID, now, cfg.Schedule.Timezone)
	if err != nil {
		g.fail(w, r.Context(), newGatewayError("store_error").WithDetail(err.Error()), failOptions{})
		return
	}
	resp := buildUserBalanceResponse(key, totalUsed, dailyUsed, photonUsed, dailyPhotonUsed, g.poolTotalPhotons(), cfg.Gateway, now)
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

func buildUserBalanceResponse(key config.APIKey, totalUsed, dailyUsed int64, photonUsed, dailyPhotonUsed, poolTotal float64, gateway config.GatewayConfig, now time.Time) UserBalanceResponse {
	unit := key.QuotaUnit()
	active := key.Enabled && !key.Expired(now)
	currency := gateway.EffectiveBalanceCurrency()
	poolInt := int64(math.Floor(math.Max(0, poolTotal)))
	resp := UserBalanceResponse{
		Object:       "balance",
		IsActive:     active,
		Currency:     currency,
		Unit:         currency,
		PoolTotal:    poolInt,
		PoolUnit:     config.QuotaUnitPhoton,
		APIKeyID:     key.ID,
		APIKeyName:   key.Name,
		ExpiresAt:    key.ExpiresAt,
		BalanceInfos: []BalanceCurrencyInfo{},
		FetchedAt:    now.UTC().Format(time.RFC3339),
	}

	switch unit {
	case config.QuotaUnitPhoton:
		// A photon key may bound the lifetime total, each calendar day, or both;
		// the spendable balance is the tightest configured dimension. Exact
		// rationals keep decimal usage such as 0.7 from leaking binary rounding
		// into a cent amount.
		totalRemaining := photonRemainingRat(key.PhotonQuota, photonUsed)
		dailyRemaining := photonRemainingRat(key.DailyPhotonQuota, dailyPhotonUsed)
		effective := tighterPhotonBudget(totalRemaining, dailyRemaining)
		balance := json.Number(strconv.FormatInt(photonCeilRat(effective), 10))
		grantedQuota := key.PhotonQuota
		if grantedQuota <= 0 {
			grantedQuota = key.DailyPhotonQuota
		}
		granted := strconv.FormatInt(grantedQuota, 10)
		zero := "0"
		if currency == config.QuotaUnitCNY {
			balance = photonAmountToCNY(effective, gateway)
			granted = photonAmountToCNY(new(big.Rat).SetInt64(grantedQuota), gateway).String()
			zero = "0.00"
		}
		resp.Balance = balance
		resp.IsAvailable = active && effective != nil && effective.Sign() > 0
		resp.Quota = UserQuotaView{
			Unit:              config.QuotaUnitPhoton,
			PhotonLimit:       key.PhotonQuota,
			PhotonUsed:        photonUsed,
			PhotonRemaining:   photonRemainingFloat(totalRemaining),
			PhotonDailyLimit:  key.DailyPhotonQuota,
			PhotonDailyUsed:   dailyPhotonUsed,
			PhotonDailyRemain: photonRemainingFloat(dailyRemaining),
		}
		resp.BalanceInfos = append(resp.BalanceInfos, BalanceCurrencyInfo{
			Currency: currency, TotalBalance: balance.String(), GrantedBalance: granted, ToppedUpBalance: zero,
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
		resp.Balance = json.Number(strconv.FormatInt(effective, 10))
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
			granted = strconv.FormatInt(key.TokenQuota, 10)
		}
		resp.BalanceInfos = append(resp.BalanceInfos, BalanceCurrencyInfo{
			Currency: config.QuotaUnitToken, TotalBalance: resp.Balance.String(), GrantedBalance: granted, ToppedUpBalance: "0",
		})

	default:
		balance := json.Number(strconv.FormatInt(poolInt, 10))
		zero := "0"
		if currency == config.QuotaUnitCNY {
			balance = photonAmountToCNY(photonDecimal(poolTotal), gateway)
			zero = "0.00"
		}
		resp.Balance = balance
		resp.Unlimited = true
		resp.IsAvailable = active
		resp.Quota = UserQuotaView{Unit: config.QuotaUnitPhoton, Unlimited: true}
		resp.BalanceInfos = append(resp.BalanceInfos, BalanceCurrencyInfo{
			Currency: currency, TotalBalance: balance.String(), GrantedBalance: zero, ToppedUpBalance: zero,
		})
	}
	return resp
}

// photonDecimal interprets a stored float using its shortest decimal form.
func photonDecimal(value float64) *big.Rat {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return new(big.Rat)
	}
	amount, _ := new(big.Rat).SetString(strconv.FormatFloat(value, 'g', -1, 64))
	return amount
}

// photonRemainingRat returns the unspent photons of one quota dimension, or nil
// when that dimension is unlimited.
func photonRemainingRat(limit int64, used float64) *big.Rat {
	if limit <= 0 {
		return nil
	}
	remaining := new(big.Rat).Sub(new(big.Rat).SetInt64(limit), photonDecimal(used))
	if remaining.Sign() < 0 {
		remaining.SetInt64(0)
	}
	return remaining
}

// tighterPhotonBudget returns the binding dimension of a photon key.
func tighterPhotonBudget(total, daily *big.Rat) *big.Rat {
	switch {
	case total == nil:
		return daily
	case daily == nil:
		return total
	case daily.Cmp(total) < 0:
		return daily
	default:
		return total
	}
}

// photonCeilRat rounds a spendable photon amount up to whole photons, matching
// the integer balance reported in photon units.
func photonCeilRat(amount *big.Rat) int64 {
	if amount == nil || amount.Sign() <= 0 {
		return 0
	}
	whole, remainder := new(big.Int), new(big.Int)
	whole.QuoRem(amount.Num(), amount.Denom(), remainder)
	if remainder.Sign() > 0 {
		whole.Add(whole, big.NewInt(1))
	}
	if !whole.IsInt64() {
		return math.MaxInt64
	}
	return whole.Int64()
}

// photonRemainingFloat renders one optional budget for JSON, using -1 for an
// unset dimension so clients can tell "unlimited" from "exhausted".
func photonRemainingFloat(amount *big.Rat) float64 {
	if amount == nil {
		return -1
	}
	value, _ := amount.Float64()
	return value
}

// photonAmountToCNY rounds up to whole cents using decimal arithmetic. Integer
// cents avoid floating-point overflow and preserve the JSON number's two decimals.
func photonAmountToCNY(photons *big.Rat, gateway config.GatewayConfig) json.Number {
	if photons.Sign() <= 0 {
		return json.Number("0.00")
	}
	rate := photonDecimal(gateway.EffectivePhotonPerCNY())
	amount := new(big.Rat).Quo(photons, rate)
	amount.Mul(amount, big.NewRat(100, 1))
	cents, remainder := new(big.Int), new(big.Int)
	cents.QuoRem(amount.Num(), amount.Denom(), remainder)
	if remainder.Sign() > 0 {
		cents.Add(cents, big.NewInt(1))
	}
	yuan, fraction := new(big.Int), new(big.Int)
	yuan.QuoRem(cents, big.NewInt(100), fraction)
	text := fraction.String()
	if len(text) == 1 {
		text = "0" + text
	}
	return json.Number(yuan.String() + "." + text)
}
