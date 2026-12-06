package openai

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"bohrium-club-auto/internal/config"
)

// mirrorCapture records the mirror events the gateway pushes upstream.
type mirrorCapture struct {
	mu      sync.Mutex
	events  []map[string]any
	creates int
}

func (m *mirrorCapture) record(r *http.Request) {
	var event map[string]any
	if strings.HasSuffix(r.URL.Path, "/events") {
		_ = json.NewDecoder(r.Body).Decode(&event)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if event == nil {
		// POST /sessions/{id} opens the mirror session itself.
		m.creates++
		return
	}
	m.events = append(m.events, event)
}

func (m *mirrorCapture) snapshot() (int, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.creates, len(m.events)
}

// TestImageServiceRunsAreSettledWithoutSessionMirror pins the parity rule: the
// desktop client's mirror store is keyed by chat session, so a standalone image
// service call is settled without opening a mirror session, while chat runs keep
// being mirrored as before.
func TestImageServiceRunsAreSettledWithoutSessionMirror(t *testing.T) {
	capture := &mirrorCapture{}
	gw, accountID, entries, finishes := newBillingReviewGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "scix-local-mirror") {
			capture.record(r)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true}`)
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/images/edits"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"b64_json":"`+internalTestPNG+`"}],"size":"1024x1024","output_format":"png"}`)
		case strings.HasSuffix(r.URL.Path, "/chat/completions"):
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"mirror-svc\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	gw.SetServiceRunTimings(80*time.Millisecond, time.Second)
	if _, err := gw.cfg.Update(func(c *config.Config) error {
		enabled := true
		c.Gateway.SessionMirror = &enabled
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	postImageEdit := func() {
		t.Helper()
		body := `{"model":"gpt-image-2.5-flare","prompt":"add a watermark","images":[{"image_url":"data:image/png;base64,iVBORw0KGgo="}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/images/edits", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-session-id", "image-service-session")
		ctx := WithExplicitAccountID(req.Context(), accountID)
		req = req.WithContext(WithCallerKeyIdentity(ctx, "review-key", "Review"))
		w := httptest.NewRecorder()
		gw.handleImageEdits(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("/v1/images/edits returned %d: %s", w.Code, w.Body.String())
		}
	}

	// 1. An image service run is recorded and settled after debounce, but never mirrored.
	postImageEdit()
	entry := nextReviewEntry(t, entries)
	if mirrorEligibleRun(entry) {
		t.Fatalf("image service run must be marked as non-mirrorable: %+v", entry)
	}
	select {
	case finish := <-finishes:
		if finish["rootRunId"] != entry.RunID {
			t.Fatalf("unexpected finish run: %v", finish)
		}
	case <-time.After(asyncSettleBudget):
		t.Fatal("debounced image service run did not settle")
	}
	if creates, events := capture.snapshot(); creates != 0 || events != 0 {
		t.Fatalf("image service run opened a mirror session: creates=%d events=%d", creates, events)
	}

	// 2. A chat run on the same gateway is still mirrored end to end.
	reviewRequest(t, gw, accountID, "/v1/chat/completions", map[string]any{
		"model":    "chat-model",
		"messages": []map[string]any{{"role": "user", "content": "mirror this"}},
	})
	chatEntry := nextReviewEntry(t, entries)
	if !mirrorEligibleRun(chatEntry) {
		t.Fatalf("chat run must stay mirrorable: %+v", chatEntry)
	}
	deadline := time.After(3 * time.Second)
	for {
		creates, events := capture.snapshot()
		if creates > 0 && events > 0 {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("chat run was not mirrored: creates=%d events=%d", creates, events)
		case <-time.After(20 * time.Millisecond):
		}
	}
}
