package openai

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

func newSSEScanner(r io.Reader) *bufio.Scanner {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), maxSSELineBytes)
	return sc
}

// PipeChatSSE streams Bohrium's native /chat/completions SSE directly to an OpenAI client,
// filtering `: heartbeat` keepalive comments, guaranteeing a trailing `data: [DONE]`, and capturing usage.
func PipeChatSSE(w http.ResponseWriter, body io.Reader) (UsageMetrics, error) {
	return pipeChatSSE(context.Background(), w, body, defaultKeepaliveInterval, false, true, "")
}

func pipeChatSSE(ctx context.Context, w http.ResponseWriter, body io.Reader, keepaliveInterval time.Duration, headersCommitted bool, emitUsage bool, clientModelID string) (UsageMetrics, error) {
	if !headersCommitted {
		setSSEHeaders(w)
		flushWriter(w)
		markCallerByteFromCtx(ctx)
	}
	sw := newSyncKeepaliveWriter(w)
	stopKA := startKeepalive(ctx, sw, keepaliveInterval, ": keepalive\n\n")
	defer stopKA()

	var usage UsageMetrics
	sawDone := false
	sc := newSSEScanner(body)
	for sc.Scan() {
		line := sc.Text()
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, ":") {
			// Skip Bohrium `: heartbeat` comments and blank separators between comments.
			continue
		}
		if !strings.HasPrefix(trimmed, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
		if data == "[DONE]" {
			sawDone = true
			_ = sw.writeString("data: [DONE]\n\n")
			break
		}
		if c, isErr := parseInlineChatError(data); isErr {
			_ = sw.writeString("data: " + string(marshalErrorEnvelopeBytes(c)) + "\n\ndata: [DONE]\n\n")
			return usage, fmt.Errorf("upstream stream error: %s", c.DetailText())
		}
		// Extract token usage if present on chunk
		var chunk ChatCompletionChunk
		if json.Unmarshal([]byte(data), &chunk) == nil && chunk.Usage != nil {
			usage = usageFromChat(chunk.Usage)
			if !emitUsage && len(chunk.Choices) == 0 {
				// Caller opted out of usage chunks; the gateway still meters tokens from upstream.
				continue
			}
		}
		_ = sw.writeString("data: " + string(rewriteChatChunkModel([]byte(data), clientModelID)) + "\n\n")
		// The first real chunk is the first content byte: SSE headers alone only
		// prove the gateway answered, not that the upstream produced anything.
		markPayloadFromCtx(ctx)
	}
	if err := sc.Err(); err != nil {
		return usage, err
	}
	if !sawDone {
		_ = sw.writeString("data: [DONE]\n\n")
	}
	return usage, nil
}

// PipeResponsesSSE streams Bohrium's native /responses SSE directly to an OpenAI client,
// filtering `: heartbeat` comments and capturing the completed response object for storage & usage.
func PipeResponsesSSE(w http.ResponseWriter, body io.Reader, req *ResponsesRequest) (map[string]any, UsageMetrics, error) {
	return pipeResponsesSSE(context.Background(), w, body, req, defaultKeepaliveInterval, false, "")
}

func pipeResponsesSSE(ctx context.Context, w http.ResponseWriter, body io.Reader, req *ResponsesRequest, keepaliveInterval time.Duration, headersCommitted bool, clientModelID string) (map[string]any, UsageMetrics, error) {
	if !headersCommitted {
		setSSEHeaders(w)
		flushWriter(w)
		markCallerByteFromCtx(ctx)
	}
	sw := newSyncKeepaliveWriter(w)
	stopKA := startKeepalive(ctx, sw, keepaliveInterval, ": keepalive\n\n")
	defer stopKA()

	var terminalResp map[string]any
	var usage UsageMetrics
	// Tools reach the upstream under flat projected names; restore the client's
	// namespace containers and freeform tools on every frame that carries a call.
	plan := newResponsesToolPlan(toolsFromResponsesRequest(req))

	var curEvent string
	var dataLines []string
	// inbandFailure records an upstream failure reported inside a 200 stream, so
	// the caller can log it instead of treating the request as a success.
	var inbandFailure string

	emitFrame := func() {
		if len(dataLines) == 0 {
			curEvent = ""
			return
		}
		payload := strings.Join(dataLines, "\n")
		var ev map[string]any
		if json.Unmarshal([]byte(payload), &ev) == nil {
			typ, _ := ev["type"].(string)
			if curEvent == "" {
				curEvent = typ
			}
			if curEvent == "error" || typ == "error" {
				c := classifyUpstreamError(http.StatusBadGateway, []byte(payload))
				if patched, err := json.Marshal(map[string]any{
					"type":  "error",
					"error": errorDetailMap(c.publicDetail()),
				}); err == nil {
					payload = string(patched)
				}
			} else {
				if respObj, ok := ev["response"].(map[string]any); ok {
					// Patch client-facing previous_response_id & store flags onto response snapshots if present
					patchClientResponseMeta(respObj, req)
					if typ == "response.failed" && respObj["error"] != nil {
						sanitizedErr, rawDetail := sanitizeStreamErrorDetailMap(respObj["error"])
						respObj["error"] = sanitizedErr
						if inbandFailure == "" {
							inbandFailure = rawDetail
						}
					}
					if typ == "response.completed" || typ == "response.incomplete" {
						terminalResp = respObj
						usage = usageFromResponseMap(respObj)
					}
				}
				plan.restoreEvent(ev)
				// terminalResp stays canonical for settlement bookkeeping; only the frame the
				// client receives carries the published alias.
				if patched, err := json.Marshal(exposeResponseSnapshot(ev, clientModelID)); err == nil {
					payload = string(patched)
				}
			}
		}
		_ = sw.writeString(formatSSEEvent(curEvent, []byte(payload)))
		markPayloadFromCtx(ctx)
		curEvent = ""
		dataLines = dataLines[:0]
	}

	sc := newSSEScanner(body)
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			emitFrame()
			continue
		}
		if strings.HasPrefix(line, ":") {
			// Skip `: heartbeat`
			continue
		}
		if strings.HasPrefix(line, "event:") {
			curEvent = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		} else if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	emitFrame()
	if err := sc.Err(); err != nil {
		return terminalResp, usage, err
	}
	if inbandFailure != "" {
		return terminalResp, usage, newInbandUpstreamError(inbandFailure)
	}
	return terminalResp, usage, nil
}
