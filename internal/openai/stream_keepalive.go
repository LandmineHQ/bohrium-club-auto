package openai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"time"
)

const (
	maxSSELineBytes                = 16 * 1024 * 1024
	defaultKeepaliveInterval       = 10 * time.Second
	defaultPreHeaderKeepaliveDelay = 8 * time.Second
)

func setSSEHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
}

func setNonStreamKeepaliveHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
}

func flushWriter(w http.ResponseWriter) {
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

type preHeaderKeepalive struct {
	mu        sync.Mutex
	done      chan struct{}
	once      sync.Once
	wg        sync.WaitGroup
	committed bool
}

// startPreHeaderKeepalive waits `delay` while waiting for slow upstream response headers
// (such as large-context LLM prefill). If the upstream still hasn't sent headers when `delay`
// expires, it commits HTTP 200 headers with an initial keepalive byte/comment and continues
// emitting keepalives every `interval` until Stop() or ctx cancellation.
func startPreHeaderKeepalive(ctx context.Context, w http.ResponseWriter, stream bool, routingMode string, delay, interval time.Duration) *preHeaderKeepalive {
	p := &preHeaderKeepalive{
		done: make(chan struct{}),
	}
	if delay <= 0 {
		return p
	}
	if interval <= 0 {
		interval = defaultKeepaliveInterval
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-p.done:
			return
		case <-timer.C:
		}

		payload := " "
		if stream {
			payload = ": keepalive\n\n"
		}

		p.mu.Lock()
		select {
		case <-ctx.Done():
			p.mu.Unlock()
			return
		case <-p.done:
			p.mu.Unlock()
			return
		default:
		}
		if routingMode != "" {
			w.Header().Set("X-Bohrium-Routing-Mode", routingMode)
		}
		if stream {
			setSSEHeaders(w)
		} else {
			setNonStreamKeepaliveHeaders(w)
		}
		_, _ = io.WriteString(w, payload)
		flushWriter(w)
		markCallerByteFromCtx(ctx)
		p.committed = true
		p.mu.Unlock()

		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-p.done:
				return
			case <-ticker.C:
				p.mu.Lock()
				select {
				case <-ctx.Done():
					p.mu.Unlock()
					return
				case <-p.done:
					p.mu.Unlock()
					return
				default:
				}
				_, _ = io.WriteString(w, payload)
				flushWriter(w)
				markCallerByteFromCtx(ctx)
				p.mu.Unlock()
			}
		}
	}()
	return p
}

// Stop cancels pre-header keepalive emission, waits for its goroutine to exit,
// and reports whether HTTP response headers were already committed to w.
func (p *preHeaderKeepalive) Stop() bool {
	if p == nil {
		return false
	}
	p.once.Do(func() {
		close(p.done)
	})
	p.wg.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.committed
}

type syncKeepaliveWriter struct {
	mu        sync.Mutex
	w         http.ResponseWriter
	lastWrite time.Time
}

func newSyncKeepaliveWriter(w http.ResponseWriter) *syncKeepaliveWriter {
	return &syncKeepaliveWriter{
		w:         w,
		lastWrite: time.Now(),
	}
}

func (sw *syncKeepaliveWriter) writeString(s string) error {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	_, err := io.WriteString(sw.w, s)
	flushWriter(sw.w)
	sw.lastWrite = time.Now()
	return err
}

func (sw *syncKeepaliveWriter) writeKeepalive(minIdle time.Duration, payload string) {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	if time.Since(sw.lastWrite) < minIdle {
		return
	}
	_, _ = io.WriteString(sw.w, payload)
	flushWriter(sw.w)
	sw.lastWrite = time.Now()
}

func startKeepalive(ctx context.Context, sw *syncKeepaliveWriter, interval time.Duration, payload string) (stop func()) {
	if interval <= 0 {
		return func() {}
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-ticker.C:
				sw.writeKeepalive(interval, payload)
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(done)
		})
		wg.Wait()
	}
}

// beginNonStreamJSONKeepalive ensures 200 OK headers with application/json (unless already committed
// by pre-header keepalive) and emits a single leading whitespace byte every interval while waiting on
// slow upstream aggregation, preventing Cloudflare (100s) / Aliyun ESA (30s) origin read timeouts.
// JSON allows arbitrary leading whitespace before the root object. Callers MUST invoke stop() before writing the body.
func beginNonStreamJSONKeepalive(ctx context.Context, w http.ResponseWriter, interval time.Duration, headersCommitted bool) (stop func()) {
	if !headersCommitted {
		setNonStreamKeepaliveHeaders(w)
		flushWriter(w)
		markCallerByteFromCtx(ctx)
	}
	return startKeepalive(ctx, newSyncKeepaliveWriter(w), interval, " ")
}

// writeErrorEnvelope writes an OpenAI error envelope, either as a fresh response
// or appended to an already committed non-streaming body.
func writeErrorEnvelope(w http.ResponseWriter, status int, detail ErrorDetail, committed bool) {
	if !committed {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(status)
	}
	_ = json.NewEncoder(w).Encode(ErrorEnvelope{Error: detail})
	if committed {
		flushWriter(w)
	}
}

// writeChatSSEError terminates a committed chat stream with a classified error.
func writeChatSSEError(w http.ResponseWriter, detail ErrorDetail) {
	b, _ := json.Marshal(ErrorEnvelope{Error: detail})
	_, _ = io.WriteString(w, "data: "+string(b)+"\n\ndata: [DONE]\n\n")
	flushWriter(w)
}

// writeResponsesSSEError terminates a committed Responses stream with a
// response.failed event carrying the classified error.
func writeResponsesSSEError(w http.ResponseWriter, req *ResponsesRequest, modelID string, detail ErrorDetail) {
	if req == nil {
		req = &ResponsesRequest{}
	}
	now := time.Now().UTC().Unix()
	failedResp := buildResponseEnvelope(RandomID("resp_"), modelID, now, &now, "failed", nil, []map[string]any{}, nil, req)
	failed := detail
	failedResp.Error = &failed
	b, _ := json.Marshal(map[string]any{
		"type":            "response.failed",
		"sequence_number": 0,
		"response":        failedResp,
	})
	_, _ = io.WriteString(w, formatSSEEvent("response.failed", b))
	flushWriter(w)
}
