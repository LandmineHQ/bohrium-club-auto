package bohrium

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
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
	var failedCallID any
	if status != "completed" && strings.TrimSpace(callID) != "" {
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

// TraceparentForRun mirrors the clients, which set the W3C trace-id to the runId.
func TraceparentForRun(runID string) string {
	clean := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(runID), "-", ""))
	if len(clean) != 32 {
		return ""
	}
	for _, ch := range clean {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return ""
		}
	}
	if clean == strings.Repeat("0", 32) {
		return ""
	}
	spanBytes := make([]byte, 8)
	if _, err := rand.Read(spanBytes); err != nil {
		return ""
	}
	spanBytes[0] |= 1
	return fmt.Sprintf("00-%s-%s-01", clean, hex.EncodeToString(spanBytes))
}

// GenerateSciXTitle uses the catalog's session-title purpose mapping and invokes
// the selected model through its native chat-completions or Responses endpoint.
func (c *Client) GenerateSciXTitle(ctx context.Context, sessionID, runID, question, traceparent string) (string, error) {
	if c == nil || c.http == nil {
		return "", fmt.Errorf("bohrium client is not initialized")
	}
	question = strings.TrimSpace(question)
	if question == "" || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(runID) == "" {
		return "", fmt.Errorf("session, run and question are required")
	}
	catalog, err := c.GetSciXModelCatalog(ctx, false)
	if err != nil {
		return "", err
	}
	titleModel := strings.TrimSpace(catalog.SessionPurposes["session-title"].Model)
	if titleModel == "" {
		return "", fmt.Errorf("session-title model is not available")
	}
	model, _, err := c.ResolveSciXModel(ctx, titleModel)
	if err != nil {
		return "", err
	}
	// Prompt shape mirrors the desktop executor's session-title request.
	const system = "Create a concise title for an AI coding-assistant session in at most 8 words " +
		"or 12 Chinese characters. Reply with the title only: plain text, single line, no quotes, no punctuation."
	userText := "Generate the session title from this JSON array of human messages: " +
		`[{"role":"user","text":` + strconv.Quote(question) + `}]`

	maxOut := model.MaxOutputTokens
	if maxOut <= 0 || maxOut > 256 {
		maxOut = 256
	}
	var (
		path    string
		payload []byte
	)
	if model.EffectiveAPI() == "chat_completions" {
		path = "/chat/completions"
		payload, err = json.Marshal(map[string]any{
			"model":          model.ID,
			"stream":         true,
			"stream_options": map[string]any{"include_usage": true},
			"messages": []map[string]any{
				{"role": "system", "content": system},
				{"role": "user", "content": userText},
			},
			"max_tokens": maxOut,
		})
	} else {
		path = "/responses"
		payload, err = json.Marshal(map[string]any{
			"model":             model.ID,
			"stream":            true,
			"instructions":      system,
			"input":             []map[string]any{{"role": "user", "content": []map[string]any{{"type": "input_text", "text": userText}}}},
			"max_output_tokens": maxOut,
			"store":             false,
		})
	}
	if err != nil {
		return "", err
	}
	exec := c.BuildSciXExecutionHeader(SciXExecOptions{
		SessionID: sessionID, RootSessionID: sessionID, RunID: runID, RootRunID: runID,
		SessionCreatedAt: time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		Question:         question, ModelID: model.ID, Purpose: "session-title",
	})
	if traceparent == "" {
		traceparent = TraceparentForRun(runID)
	}
	resp, err := c.DoSciXLLM(ctx, path, payload, true, exec, traceparent)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("title model returned HTTP %d", resp.StatusCode)
	}
	return decodeTitleStream(resp.Body)
}

// decodeTitleStream reads either the Responses or the chat-completions SSE shape.
func decodeTitleStream(body io.Reader) (string, error) {
	var builder strings.Builder
	dec := bufio.NewScanner(body)
	dec.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for dec.Scan() {
		line := strings.TrimSpace(dec.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		chunk := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if chunk == "" || chunk == "[DONE]" {
			continue
		}
		var ev struct {
			Type    string          `json:"type"`
			Error   json.RawMessage `json:"error"`
			Delta   string          `json:"delta"`
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal([]byte(chunk), &ev) != nil {
			continue
		}
		if ev.Type == "response.failed" || ev.Type == "response.incomplete" || ev.Type == "error" ||
			(len(ev.Error) > 0 && string(ev.Error) != "null") {
			return "", fmt.Errorf("title stream failed: %s", truncateText(chunk, 240))
		}
		if ev.Type == "response.output_text.delta" && ev.Delta != "" {
			builder.WriteString(ev.Delta)
			continue
		}
		for _, ch := range ev.Choices {
			builder.WriteString(ch.Delta.Content)
		}
	}
	if err := dec.Err(); err != nil {
		return "", fmt.Errorf("read title stream: %w", err)
	}
	title := strings.TrimSpace(builder.String())
	if title == "" {
		return "", fmt.Errorf("title stream contained no title")
	}
	return title, nil
}

// sciXResponseData validates the optional business envelope before unwrapping it.
// A successful HTTP status alone does not acknowledge a desktop API operation.
func sciXResponseData(body []byte, endpoint string) ([]byte, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return body, nil
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil || envelope == nil {
		return nil, fmt.Errorf("decode %s response: expected a JSON object", endpoint)
	}
	if raw, ok := envelope["code"]; ok && string(raw) != "null" {
		var code json.Number
		if err := json.Unmarshal(raw, &code); err != nil {
			return nil, fmt.Errorf("%s returned invalid code %s", endpoint, raw)
		}
		if code.String() != "0" && code.String() != "200" {
			return nil, fmt.Errorf("%s returned code %s", endpoint, code)
		}
	}
	for _, field := range []string{"accepted", "success"} {
		if raw, ok := envelope[field]; ok {
			var accepted bool
			if err := json.Unmarshal(raw, &accepted); err != nil || !accepted {
				return nil, fmt.Errorf("%s returned %s=%s", endpoint, field, raw)
			}
		}
	}
	if raw, ok := envelope["error"]; ok && string(raw) != "null" {
		return nil, fmt.Errorf("%s returned error: %s", endpoint, truncateText(string(raw), 240))
	}
	if raw, ok := envelope["data"]; ok && string(raw) != "null" {
		return raw, nil
	}
	return body, nil
}
