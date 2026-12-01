package bohrium

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// SciXBillingMaxBatch mirrors the web client, which queries at most 20 runs per
// billing/sessions request.
const SciXBillingMaxBatch = 20

// SciXBillingSceneTypeRound is the sceneType the web client requires before it
// treats a billing round as a displayable per-reply photon cost.
const SciXBillingSceneTypeRound = 12

// SciXBillingCall is one priced model/tool call inside a billing round.
type SciXBillingCall struct {
	CallID      string `json:"callId"`
	RequestID   string `json:"requestId"`
	ModelID     string `json:"modelId"`
	State       string `json:"state"`
	ExactAmount string `json:"exactAmount"`
	CreatedAt   string `json:"createdAt"`
}

// SciXBillingAmount mirrors the order amount object. Status 1 exposes an
// intermediate integer; status 2 is the web client's polling stop condition.
type SciXBillingAmount struct {
	Status      int   `json:"status"`
	TotalAmount int64 `json:"totalAmount"`
}

// SciXBillingSettlement is one settled instalment of a billing round.
type SciXBillingSettlement struct {
	StepNumber   int     `json:"stepNumber"`
	ActualAmount float64 `json:"actualAmount"`
	State        string  `json:"state"`
}

// SciXBillingRound is one billed reply (rootRunId) with its call breakdown.
type SciXBillingRound struct {
	RootRunID      string                  `json:"rootRunId"`
	SessionID      string                  `json:"sessionId"`
	SceneType      int                     `json:"sceneType"`
	OrderState     string                  `json:"orderState"`
	FinanceOrderID int64                   `json:"financeOrderId"`
	FundingMode    string                  `json:"fundingMode"`
	CreatedAt      string                  `json:"createdAt"`
	ActualAmount   *int64                  `json:"actualAmount"`
	Amount         *SciXBillingAmount      `json:"amount"`
	Calls          []SciXBillingCall       `json:"calls"`
	Settlements    []SciXBillingSettlement `json:"settlements"`
}

// UnmarshalJSON accepts exactAmount as either the decimal string emitted by the
// web API or a JSON number, retaining the decimal text without a float round trip.
func (c *SciXBillingCall) UnmarshalJSON(data []byte) error {
	type plain SciXBillingCall
	var decoded struct {
		*plain
		ExactAmount json.RawMessage `json:"exactAmount"`
	}
	var value plain
	decoded.plain = &value
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	if len(decoded.ExactAmount) > 0 && string(decoded.ExactAmount) != "null" {
		if err := json.Unmarshal(decoded.ExactAmount, &value.ExactAmount); err != nil {
			var number json.Number
			if err := json.Unmarshal(decoded.ExactAmount, &number); err != nil {
				return fmt.Errorf("invalid exactAmount: %w", err)
			}
			value.ExactAmount = number.String()
		}
	}
	*c = SciXBillingCall(value)
	return nil
}

// UnmarshalJSON accepts the numeric-string variant of the order amount envelope.
func (a *SciXBillingAmount) UnmarshalJSON(data []byte) error {
	var fields struct {
		Status      json.Number `json:"status"`
		TotalAmount json.Number `json:"totalAmount"`
	}
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	status, err := sciXBillingInteger(fields.Status)
	if err != nil {
		return fmt.Errorf("invalid billing amount status %q", fields.Status)
	}
	if (status == 1 || status == 2) && fields.TotalAmount == "" {
		return fmt.Errorf("billing amount status %d requires totalAmount", status)
	}
	total, err := sciXBillingInteger(fields.TotalAmount)
	if err != nil {
		return fmt.Errorf("invalid totalAmount: %w", err)
	}
	*a = SciXBillingAmount{Status: int(status), TotalAmount: total}
	return nil
}

// UnmarshalJSON preserves integer amounts/IDs when an envelope encodes them as
// strings, and keeps a missing or null actualAmount distinct from settled zero.
func (r *SciXBillingRound) UnmarshalJSON(data []byte) error {
	type plain SciXBillingRound
	var value plain
	decoded := struct {
		*plain
		ActualAmount   *json.Number `json:"actualAmount"`
		FinanceOrderID json.Number  `json:"financeOrderId"`
	}{plain: &value}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	if decoded.ActualAmount != nil {
		amount, err := decoded.ActualAmount.Int64()
		if err != nil {
			return fmt.Errorf("invalid actualAmount: %w", err)
		}
		value.ActualAmount = &amount
	}
	id, err := sciXBillingInteger(decoded.FinanceOrderID)
	if err != nil {
		return fmt.Errorf("invalid financeOrderId: %w", err)
	}
	value.FinanceOrderID = id
	*r = SciXBillingRound(value)
	return nil
}

func sciXBillingInteger(number json.Number) (int64, error) {
	if number == "" {
		return 0, nil
	}
	return number.Int64()
}

// sciXBillingErrorCode extracts the machine-readable code of a desktop API error
// envelope so a caller can tell a terminal-state conflict from a transport failure.
func sciXBillingErrorCode(body []byte) string {
	var envelope struct {
		Error *struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil || envelope.Error == nil {
		return ""
	}
	return strings.TrimSpace(envelope.Error.Code)
}

// SciXBillingResponse wraps the billing/sessions envelope. The live endpoint
// returns a bare {"rounds":[...]} object, while some environments wrap it in
// {"code":..,"data":{"rounds":[...]}}; both shapes are accepted.
type SciXBillingResponse struct {
	Code   int                `json:"code"`
	Data   *SciXBillingRounds `json:"data"`
	Rounds []SciXBillingRound `json:"rounds"`
}

// SciXBillingRounds is the inner container used by the wrapped response shape.
type SciXBillingRounds struct {
	Rounds []SciXBillingRound `json:"rounds"`
}

// Settled reports whether the round reached a terminal order state with an
// integer amount. Only settled rounds may be treated as confirmed consumption.
func (r SciXBillingRound) Settled() bool {
	if strings.EqualFold(strings.TrimSpace(r.OrderState), "creating") {
		return false
	}
	// actualAmount can contain an already-paid instalment while an order is
	// still open. The desktop web client stops only at amount.status == 2;
	// status 1 must override even a present actualAmount or a finished label.
	if r.Amount != nil {
		if r.Amount.Status != 2 || r.Amount.TotalAmount < 0 {
			return false
		}
		// Concurrent snapshots can expose an old actualAmount beside the final
		// total. Wait for agreement rather than guessing which field is newer.
		return r.ActualAmount == nil || *r.ActualAmount == r.Amount.TotalAmount
	}
	// For envelopes without the amount object, require explicit finality and
	// a known amount. A bare actualAmount (including zero) is insufficient.
	return strings.EqualFold(strings.TrimSpace(r.OrderState), "finished") &&
		r.ActualAmount != nil && *r.ActualAmount >= 0
}

// PricedTotal sums the per-call decimal pricing. It is an estimate used while the
// order has not settled, matching what the web client can display early.
func (r SciXBillingRound) PricedTotal() (float64, bool) {
	total := 0.0
	seen := false
	for _, call := range r.Calls {
		raw := strings.TrimSpace(call.ExactAmount)
		if raw == "" {
			continue
		}
		value, err := strconv.ParseFloat(raw, 64)
		if err != nil || value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
			continue
		}
		if math.IsInf(total+value, 0) {
			return 0, false
		}
		total += value
		seen = true
	}
	return total, seen
}

// GetSciXBillingRounds queries the native per-reply billing endpoint for up to
// SciXBillingMaxBatch run IDs. rootRunIDs beyond the batch size are ignored so a
// caller can never assemble an oversized request by accident.
func (c *Client) GetSciXBillingRounds(ctx context.Context, rootRunIDs []string) ([]SciXBillingRound, error) {
	if c == nil || c.http == nil {
		return nil, fmt.Errorf("bohrium client is not initialized")
	}
	ids := make([]string, 0, SciXBillingMaxBatch)
	seen := make(map[string]struct{}, SciXBillingMaxBatch)
	for _, raw := range rootRunIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, url.QueryEscape(id))
		if len(ids) >= SciXBillingMaxBatch {
			break
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	auth := c.store.GetAuth()
	if strings.TrimSpace(auth.Token) == "" {
		return nil, ErrBohriumNotLoggedIn
	}
	// The endpoint requires literal commas between run IDs; percent-encoding the
	// separator is rejected with HTTP 400.
	target := c.endpoints.WWWBase + "/bohrapi/v1/sigma-search/api/v1/scix/llm/billing/sessions?rootRunIds=" + strings.Join(ids, ",")
	resp, err := c.http.DoJSON(ctx, http.MethodGet, target, nil, map[string]string{
		"Authorization":      "Bearer " + auth.Token,
		"X-Bohrium-Platform": "web",
		"Accept":             "application/json",
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("billing/sessions returned HTTP %d", resp.StatusCode)
	}
	body, err := sciXResponseData(resp.Body, "billing/sessions")
	if err != nil {
		return nil, err
	}
	var rounds SciXBillingRounds
	if err := json.Unmarshal(body, &rounds); err != nil {
		return nil, fmt.Errorf("decode billing/sessions: %w", err)
	}
	return rounds.Rounds, nil
}

// FinishSciXRound closes a billed round so the server can settle it. This is the
// same call the desktop client and the web app issue after a reply completes.
func (c *Client) FinishSciXRound(ctx context.Context, rootRunID, sessionID, callID, status string) (bool, error) {
	if c == nil || c.http == nil {
		return false, fmt.Errorf("bohrium client is not initialized")
	}
	rootRunID = strings.TrimSpace(rootRunID)
	sessionID = strings.TrimSpace(sessionID)
	if rootRunID == "" || sessionID == "" {
		return false, fmt.Errorf("rootRunId and sessionId are required")
	}
	status = strings.TrimSpace(status)
	if status == "" {
		status = "completed"
	}
	if status != "completed" && status != "cancelled" && status != "failed" {
		return false, fmt.Errorf("invalid round status %q", status)
	}
	auth := c.store.GetAuth()
	if strings.TrimSpace(auth.Token) == "" {
		return false, ErrBohriumNotLoggedIn
	}
	// failedCallId names the model call to charge as incomplete, so it belongs to
	// status "failed" only. Upstream rejects a cancelled round that carries one
	// with HTTP 400 "invalid billing finish"; a cancelled round must send null.
	var failedCallID any
	if status == "failed" && strings.TrimSpace(callID) != "" {
		failedCallID = strings.TrimSpace(callID)
	}
	payload, err := json.Marshal(map[string]any{
		"failedCallId": failedCallID,
		"rootRunId":    rootRunID,
		"sessionId":    sessionID,
		"status":       status,
	})
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.endpoints.WWWBase+"/bohrapi/v1/sigma-search/api/v1/scix/llm/rounds/finish", bytes.NewReader(payload))
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+auth.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if tp := TraceparentForRun(rootRunID); tp != "" {
		req.Header.Set("traceparent", tp)
	}
	resp, err := c.http.DoNative(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return false, fmt.Errorf("read rounds/finish: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// A round upstream already holds a terminal state for cannot be finished
		// again; the conflict means the settlement happened, so the caller must
		// release its marker instead of retrying the same call forever.
		if resp.StatusCode == http.StatusConflict && sciXBillingErrorCode(body) == "finish_conflict" {
			return true, nil
		}
		return false, fmt.Errorf("rounds/finish returned HTTP %d: %s", resp.StatusCode, truncateText(string(body), 240))
	}
	body, err = sciXResponseData(body, "rounds/finish")
	if err != nil {
		return false, err
	}
	var ack struct {
		Accepted bool `json:"accepted"`
	}
	if err := json.Unmarshal(body, &ack); err != nil {
		return false, fmt.Errorf("decode rounds/finish: %w", err)
	}
	if !ack.Accepted {
		return false, fmt.Errorf("rounds/finish was not accepted")
	}
	return true, nil
}
