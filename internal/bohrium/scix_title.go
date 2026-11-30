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
	"strconv"
	"strings"
	"time"
)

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
