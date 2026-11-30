package openai

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

// ttftTrackingReader wraps an upstream response body to measure time-to-first-token (TTFT),
// ignoring Bohrium SSE `: heartbeat` comments and leading whitespace.
type ttftTrackingReader struct {
	r            io.Reader
	isSSE        bool
	recorded     bool
	firstTokenAt time.Time
	linePrefix   []byte
	lineBuf      []byte
	out          strings.Builder
	reasoning    strings.Builder
	finishReason string
	tools        map[int]*ToolCallRecord
	toolOrder    []int
}

func newTTFTTracker(r io.Reader, isSSE bool) *ttftTrackingReader {
	return &ttftTrackingReader{
		r:          r,
		isSSE:      isSSE,
		linePrefix: make([]byte, 0, 16),
	}
}

func (t *ttftTrackingReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if n > 0 && t.isSSE {
		t.collect(p[:n])
	}
	if n > 0 && !t.recorded {
		if !t.isSSE {
			if len(bytes.TrimSpace(p[:n])) > 0 {
				t.firstTokenAt = time.Now()
				t.recorded = true
			}
		} else {
			for _, b := range p[:n] {
				if b == '\n' {
					t.linePrefix = t.linePrefix[:0]
					continue
				}
				if b == '\r' {
					continue
				}
				if len(t.linePrefix) < 16 {
					t.linePrefix = append(t.linePrefix, b)
				}
				trimmed := bytes.TrimLeft(t.linePrefix, " \t")
				if bytes.HasPrefix(trimmed, []byte("data:")) {
					t.firstTokenAt = time.Now()
					t.recorded = true
					break
				}
			}
		}
	}
	return n, err
}

// collect accumulates assistant text from SSE frames so telemetry can report the
// same gen_ai.output.messages the desktop client records.
func (t *ttftTrackingReader) collect(chunk []byte) {
	for _, b := range chunk {
		if b != '\n' {
			t.lineBuf = append(t.lineBuf, b)
			continue
		}
		line := bytes.TrimSpace(t.lineBuf)
		t.lineBuf = t.lineBuf[:0]
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
			continue
		}
		var ev struct {
			Type        string         `json:"type"`
			Delta       string         `json:"delta"`
			OutputIndex int            `json:"output_index"`
			Arguments   string         `json:"arguments"`
			Item        map[string]any `json:"item"`
			Response    map[string]any `json:"response"`
			Choices     []struct {
				FinishReason string `json:"finish_reason"`
				Delta        struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
					ToolCalls        []struct {
						Index    *int   `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal(payload, &ev) != nil {
			continue
		}
		switch ev.Type {
		case "response.output_item.added", "response.output_item.done":
			if ev.Item["type"] == "function_call" {
				rec := t.toolAt(ev.OutputIndex)
				if id, _ := ev.Item["call_id"].(string); id != "" {
					rec.ID = id
				}
				if name, _ := ev.Item["name"].(string); name != "" {
					rec.Name = name
				}
				if arguments, _ := ev.Item["arguments"].(string); arguments != "" || ev.Type == "response.output_item.done" {
					rec.Arguments = arguments
				}
			}
		case "response.function_call_arguments.delta":
			t.toolAt(ev.OutputIndex).Arguments += ev.Delta
		case "response.function_call_arguments.done":
			t.toolAt(ev.OutputIndex).Arguments = ev.Arguments
		case "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
			t.reasoning.WriteString(ev.Delta)
		case "response.completed", "response.incomplete", "response.failed":
			t.finishReason = finishReasonFromResponseMap(ev.Response)
			if t.reasoning.Len() == 0 {
				t.reasoning.WriteString(reasoningTextFromResponseMap(ev.Response))
			}
			if t.out.Len() == 0 {
				t.out.WriteString(outputTextFromResponseMap(ev.Response))
			}
			for _, call := range toolCallsFromResponseMap(ev.Response) {
				found := false
				for _, rec := range t.tools {
					if rec.ID == call.ID {
						*rec = call
						found = true
						break
					}
				}
				if !found {
					*t.toolAt(-len(t.toolOrder) - 1) = call
				}
			}
		}
		if ev.Type == "response.output_text.delta" && ev.Delta != "" {
			t.out.WriteString(ev.Delta)
			continue
		}
		for _, c := range ev.Choices {
			t.out.WriteString(c.Delta.Content)
			t.reasoning.WriteString(c.Delta.ReasoningContent)
			if c.FinishReason != "" {
				t.finishReason = c.FinishReason
			}
			for _, tc := range c.Delta.ToolCalls {
				idx := 0
				if tc.Index != nil {
					idx = *tc.Index
				}
				if t.tools == nil {
					t.tools = make(map[int]*ToolCallRecord)
				}
				rec, ok := t.tools[idx]
				if !ok {
					rec = &ToolCallRecord{}
					t.tools[idx] = rec
					t.toolOrder = append(t.toolOrder, idx)
				}
				if tc.ID != "" {
					rec.ID = tc.ID
				}
				if tc.Function.Name != "" {
					rec.Name += tc.Function.Name
				}
				rec.Arguments += tc.Function.Arguments
			}
		}
	}
}

func (t *ttftTrackingReader) toolAt(index int) *ToolCallRecord {
	if t.tools == nil {
		t.tools = make(map[int]*ToolCallRecord)
	}
	if t.tools[index] == nil {
		t.tools[index] = &ToolCallRecord{}
		t.toolOrder = append(t.toolOrder, index)
	}
	return t.tools[index]
}

// ToolCalls returns the tool calls accumulated from the SSE stream.
func (t *ttftTrackingReader) ToolCalls() []ToolCallRecord {
	if t == nil || len(t.tools) == 0 {
		return nil
	}
	out := make([]ToolCallRecord, 0, len(t.toolOrder))
	for _, idx := range t.toolOrder {
		rec := t.tools[idx]
		if rec == nil || strings.TrimSpace(rec.ID) == "" {
			continue
		}
		out = append(out, *rec)
	}
	return out
}

// OutputText returns the assistant text seen in the SSE stream.
func (t *ttftTrackingReader) OutputText() string {
	if t == nil {
		return ""
	}
	return strings.TrimSpace(t.out.String())
}

func (t *ttftTrackingReader) FirstTokenMs(start time.Time) int64 {
	if !t.recorded || t.firstTokenAt.IsZero() {
		return 0
	}
	ms := t.firstTokenAt.Sub(start).Milliseconds()
	if ms < 1 {
		return 1
	}
	return ms
}

// safeUpstreamRequestID accepts only opaque identifier characters so an upstream
// header cannot be used to smuggle a URL, brand token, or injected value into a
// client response.
func safeUpstreamRequestID(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || len(v) > 128 {
		return ""
	}
	for _, r := range v {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-', r == '_', r == '.', r == ':':
		default:
			return ""
		}
	}
	return v
}

// copyUpstreamRequestID exposes the upstream request ID without clobbering the
// gateway's own X-Request-Id, which is the key into gateway_usage_logs.
func copyUpstreamRequestID(w http.ResponseWriter, resp *http.Response) {
	if w == nil || resp == nil {
		return
	}
	for _, h := range []string{"X-Request-Id", "Openai-Request-Id"} {
		if v := safeUpstreamRequestID(resp.Header.Get(h)); v != "" {
			w.Header().Set("X-Upstream-Request-Id", v)
			return
		}
	}
}
