package openai

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// earlyHintsKeepalive keeps a slow fetch connection alive without choosing its
// final status.
//
// A synchronous fetch can stay silent for tens of seconds while the target
// resolves, connects, completes a TLS handshake, or streams a body. Callers and
// intermediaries abort a connection that has said nothing, so the gateway must
// send something early. The usual answer is to commit HTTP 200 plus a
// whitespace byte, which is harmless for a model response but wrong here: a DNS
// or connection failure that surfaces after the keepalive could then only be
// reported inside a 200 body, and a schema-strict client decodes that body as a
// page and reports its own confusing parse error instead of the real fault.
//
// A 1xx informational response solves both halves at once. HTTP 103 Early Hints
// is on the wire immediately, which keeps the connection and every proxy busy,
// while the final status line stays free. The fetch handler can therefore still
// answer 504 for a timeout or 502 for a dead host, exactly as it would have
// without a keepalive.
//
// One 103 is emitted after the delay and repeated on the keepalive interval for
// as long as the fetch is still pending.
func startFetchKeepalive(ctx context.Context, w http.ResponseWriter, delay, interval time.Duration) *fetchKeepalive {
	k := &fetchKeepalive{done: make(chan struct{})}
	if delay <= 0 {
		return k
	}
	if interval <= 0 {
		interval = defaultKeepaliveInterval
	}
	k.wg.Add(1)
	go func() {
		defer k.wg.Done()
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-k.done:
			return
		case <-timer.C:
		}
		if !k.send(w) {
			return
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-k.done:
				return
			case <-ticker.C:
				if !k.send(w) {
					return
				}
			}
		}
	}()
	return k
}

// send writes one informational response. It reports false once the final
// status has been chosen, after which a 1xx would be rejected by net/http.
//
// No explicit flush here on purpose: net/http writes a 1xx status line and then
// flushes its own buffered writer (server.go, the `code >= 100 && code <= 199`
// branch). Calling Flush() on the ResponseWriter would instead run FlushError,
// which commits StatusOK when no final status has been written yet, and that
// would put 200 on the wire before the fetch has produced anything.
func (k *fetchKeepalive) send(w http.ResponseWriter) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.stopped {
		return false
	}
	w.WriteHeader(http.StatusEarlyHints)
	k.sent = true
	return true
}

// Stop ends keepalive emission, waits for the goroutine, and reports whether any
// informational response reached the caller. The final status is still
// unwritten either way; the boolean is only used for logging and for deciding
// whether an early failure may still set response headers.
func (k *fetchKeepalive) Stop() bool {
	if k == nil {
		return false
	}
	k.once.Do(func() {
		k.mu.Lock()
		k.stopped = true
		k.mu.Unlock()
		close(k.done)
	})
	k.wg.Wait()
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.sent
}

type fetchKeepalive struct {
	mu      sync.Mutex
	done    chan struct{}
	once    sync.Once
	wg      sync.WaitGroup
	sent    bool
	stopped bool
}
