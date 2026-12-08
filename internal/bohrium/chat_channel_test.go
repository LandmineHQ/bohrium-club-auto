package bohrium

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"bohrium-club-auto/internal/chromehttp"
	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/store"
)

// This file exercises submitChatAndCancel against mock hosts. It records the
// candidate order, header handling and the submit/observe/cancel protocol the
// client emits; it is not evidence of any online contract. The reader-turn body
// posted through chatChannelAgent here covers the transport layer only — task 03
// posts the five-field reader-entry body to chatChannelBrainCloud, which
// TestLiteratureTaskBindsPreparedReaderEntry asserts at the task level.
//
// chatChannelHost is one chat backend family: the shrimp agent service
// (agent.bohrium.com) or the brain-cloud service (sb-cloud.dp.tech). Each host
// records what reached it so a test can prove which family answered the turn.
type chatChannelHost struct {
	srv *httptest.Server

	mu        sync.Mutex
	chatCalls int
	streams   int
	cancels   int
	events    int
	chatHdr   http.Header
	chatBody  []byte
	cancelURL string

	status int
	reply  string
}

func newChatChannelHost(t *testing.T, status int, reply string) *chatChannelHost {
	t.Helper()
	h := &chatChannelHost{status: status, reply: reply}
	h.srv = httptest.NewServer(h.handler())
	t.Cleanup(h.srv.Close)
	return h
}

func (h *chatChannelHost) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/chat" && r.Method == http.MethodPost:
			body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			h.mu.Lock()
			h.chatCalls++
			h.chatHdr = r.Header.Clone()
			h.chatBody = body
			status, reply := h.status, h.reply
			h.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(reply))
		case r.URL.Path == "/api/v1/chat/stream":
			h.mu.Lock()
			h.streams++
			h.mu.Unlock()
			// One frame is all openChatStream reads; returning immediately keeps
			// httptest.Server.Close from waiting on an open connection.
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("event: connected\ndata: {}\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		case strings.HasSuffix(r.URL.Path, "/cancel"):
			h.mu.Lock()
			h.cancels++
			h.cancelURL = r.URL.Path
			h.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"durationMs":120}`))
		case r.URL.Path == "/api/v1/query-events":
			h.mu.Lock()
			h.events++
			h.mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

func (h *chatChannelHost) counts() (chat, streams, cancels, events int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.chatCalls, h.streams, h.cancels, h.events
}

func (h *chatChannelHost) lastChat() (http.Header, []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.chatHdr.Clone(), append([]byte(nil), h.chatBody...)
}

func (h *chatChannelHost) cancelledPath() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cancelURL
}

// newChatChannelClient builds a client whose two chat families are separate
// servers, so a request that lands on the wrong one is visible.
func newChatChannelClient(t *testing.T, agent, cloud *chatChannelHost) *Client {
	t.Helper()
	httpCli, err := chromehttp.New(chromehttp.Options{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("chromehttp.New: %v", err)
	}
	cfgMgr, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if _, err := cfgMgr.Update(func(c *config.Config) error {
		c.CancelAfterMs = 0
		return nil
	}); err != nil {
		t.Fatalf("config.Update: %v", err)
	}
	cli := NewClient(httpCli, cfgMgr, &protocolAccountStore{auth: store.AuthState{
		Token: "offline-token", UserID: 42, OrgID: 7,
	}})
	cli.SetEndpoints(Endpoints{
		AgentBase:   agent.srv.URL,
		SBCloudBase: cloud.srv.URL,
		WWWBase:     cloud.srv.URL,
	})
	return cli
}

// readerTurnPayload is the literature-reading chat body shape: the prepared reader
// entry id, with no agent identity at all. Task 03 posts exactly this to brain-cloud;
// the transport subtests below reuse it to check header handling per channel.
func readerTurnPayload() map[string]any {
	return map[string]any{
		"text":                "请核查本文在局限性讨论上的论述是否充分。",
		"readerEntryId":       "entry-777",
		"queryId":             newUUIDv4(),
		"invocationRequestId": newUUIDv4(),
		"clientTimeZone":      "Asia/Shanghai",
	}
}

// teamTurnPayload mirrors the science-space and academic-writing chat bodies: a
// SciMaster team target with no agentId.
func teamTurnPayload() map[string]any {
	return map[string]any{
		"text":                "整理一份钙钛矿稳定性研究的综述提纲。",
		"target":              map[string]any{"kind": "team", "teamId": DefaultSciSpaceTeamID},
		"queryId":             newUUIDv4(),
		"invocationRequestId": newUUIDv4(),
		"clientTimeZone":      "Asia/Shanghai",
	}
}

func looksLikeUUID(s string) bool {
	if len(s) != 36 || strings.Count(s, "-") != 4 {
		return false
	}
	for _, r := range s {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || r == '-' {
			continue
		}
		return false
	}
	return true
}

func TestChatChannelSelectionAndNoCrossHostRetry(t *testing.T) {
	t.Setenv("BOHRIUM_DATA_DIR", t.TempDir())
	t.Setenv("BOHRIUM_ADMIN_PASSWORD", "test-pw-1234")

	// Transport-level only: this subtest proves that an explicitly selected shrimp
	// channel reaches agent.bohrium.com with the widget headers. It is NOT evidence
	// that task 03 posts here — runLiteratureReadingTask selects chatChannelBrainCloud,
	// and the task-level test TestLiteratureTaskBindsPreparedReaderEntry covers that.
	t.Run("shrimp channel sends widget headers to the agent host", func(t *testing.T) {
		agent := newChatChannelHost(t, http.StatusOK, `{"workflowId":"wf-a","sessionId":"s-a","queryId":"q-a"}`)
		cloud := newChatChannelHost(t, http.StatusOK, `{"workflowId":"wf-c","sessionId":"s-c","queryId":"q-c"}`)
		cli := newChatChannelClient(t, agent, cloud)

		out, err := cli.submitChatAndCancel(context.Background(), readerTurnPayload(),
			"agent/chat-with-paper", TaskKeyLiteratureReading, chatChannelAgent)
		if err != nil {
			t.Fatalf("submitChatAndCancel: %v", err)
		}
		if out == nil || out.WorkflowID != "wf-a" || !out.QueryReported || !out.StreamObserved || !out.Cancelled || out.CancelFailed {
			t.Fatalf("outcome = %+v", out)
		}

		agentChat, agentStreams, agentCancels, agentEvents := agent.counts()
		cloudChat, cloudStreams, cloudCancels, cloudEvents := cloud.counts()
		if agentChat != 1 || cloudChat != 0 {
			t.Fatalf("chat calls: agent=%d cloud=%d, want 1/0", agentChat, cloudChat)
		}
		if cloudEvents != 1 || agentEvents != 0 {
			t.Fatalf("query-events: cloud=%d agent=%d, want 1/0", cloudEvents, agentEvents)
		}
		if agentStreams != 1 || agentCancels != 1 || cloudStreams != 0 || cloudCancels != 0 {
			t.Fatalf("stream/cancel: agent=%d/%d cloud=%d/%d, want 1/1 and 0/0",
				agentStreams, agentCancels, cloudStreams, cloudCancels)
		}
		if got := agent.cancelledPath(); got != "/api/v1/chat/wf-a/cancel" {
			t.Fatalf("cancel path = %q", got)
		}

		hdr, body := agent.lastChat()
		if got := hdr.Get(ShrimpClientSurfaceHeader); got != ShrimpClientSurfaceValue {
			t.Fatalf("%s = %q, want %q", ShrimpClientSurfaceHeader, got, ShrimpClientSurfaceValue)
		}
		if idem := hdr.Get("Idempotency-Key"); !looksLikeUUID(idem) {
			t.Fatalf("Idempotency-Key = %q, want a UUID", idem)
		}

		var payload map[string]any
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatalf("decode chat body: %v", err)
		}
		// The accepted shape binds the turn by entry id; an agent identity here is the
		// exact regression that produced HTTP 400 unknown agentId.
		if got := asString(payload["readerEntryId"]); got != "entry-777" {
			t.Fatalf("readerEntryId = %q, want the prepared entry", got)
		}
		if _, ok := payload["agentId"]; ok {
			t.Fatal("reader turn must not carry agentId")
		}
		if _, ok := payload["knowledge"]; ok {
			t.Fatal("reader turn must not carry the knowledge scope")
		}
		if _, ok := payload["target"]; ok {
			t.Fatal("reader turn must not carry target")
		}
	})

	t.Run("team target turn uses brain-cloud without shrimp headers", func(t *testing.T) {
		agent := newChatChannelHost(t, http.StatusOK, `{"workflowId":"wf-a","sessionId":"s-a","queryId":"q-a"}`)
		cloud := newChatChannelHost(t, http.StatusOK, `{"workflowId":"wf-c","sessionId":"s-c","queryId":"q-c"}`)
		cli := newChatChannelClient(t, agent, cloud)

		out, err := cli.submitChatAndCancel(context.Background(), teamTurnPayload(),
			"", TaskKeyScienceSpaceWeb, chatChannelBrainCloud)
		if err != nil {
			t.Fatalf("submitChatAndCancel: %v", err)
		}
		if out == nil || out.WorkflowID != "wf-c" || !out.QueryReported || !out.StreamObserved || !out.Cancelled {
			t.Fatalf("outcome = %+v", out)
		}

		agentChat, agentStreams, agentCancels, agentEvents := agent.counts()
		cloudChat, cloudStreams, cloudCancels, cloudEvents := cloud.counts()
		if cloudChat != 1 || agentChat != 0 {
			t.Fatalf("chat calls: cloud=%d agent=%d, want 1/0", cloudChat, agentChat)
		}
		if cloudStreams != 1 || cloudCancels != 1 || agentStreams != 0 || agentCancels != 0 {
			t.Fatalf("stream/cancel: cloud=%d/%d agent=%d/%d, want 1/1 and 0/0",
				cloudStreams, cloudCancels, agentStreams, agentCancels)
		}
		if cloudEvents != 1 || agentEvents != 0 {
			t.Fatalf("query-events: cloud=%d agent=%d, want 1/0", cloudEvents, agentEvents)
		}
		if got := cloud.cancelledPath(); got != "/api/v1/chat/wf-c/cancel" {
			t.Fatalf("cancel path = %q", got)
		}

		hdr, body := cloud.lastChat()
		if got := hdr.Get(ShrimpClientSurfaceHeader); got != "" {
			t.Fatalf("%s must not reach brain-cloud, got %q", ShrimpClientSurfaceHeader, got)
		}
		if got := hdr.Get("Idempotency-Key"); got != "" {
			t.Fatalf("Idempotency-Key must not reach brain-cloud, got %q", got)
		}
		var payload map[string]any
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatalf("decode chat body: %v", err)
		}
		if _, ok := payload["agentId"]; ok {
			t.Fatal("team target turn must not carry agentId")
		}
		target := asMap(payload["target"])
		if got := asString(target["kind"]); got != "team" {
			t.Fatalf("target.kind = %q, want \"team\"", got)
		}
	})

	// Transport-level only: a 400 is the host's verdict on this body, so it must not be
	// retried on the other family. Task 03 does not reach this path (it posts the
	// reader-entry body to brain-cloud directly).
	t.Run("400 unknown agentId fails without crossing hosts", func(t *testing.T) {
		agent := newChatChannelHost(t, http.StatusBadRequest, `{"error":"unknown agentId: multi_turn"}`)
		cloud := newChatChannelHost(t, http.StatusOK, `{"workflowId":"wf-c","sessionId":"s-c","queryId":"q-c"}`)
		cli := newChatChannelClient(t, agent, cloud)

		out, err := cli.submitChatAndCancel(context.Background(), readerTurnPayload(),
			"agent/chat-with-paper", TaskKeyLiteratureReading, chatChannelAgent)
		if err == nil {
			t.Fatalf("a 400 must surface as a failure, got outcome %+v", out)
		}
		if !strings.Contains(err.Error(), "unknown agentId") {
			t.Fatalf("error = %q, want it to carry the upstream verdict", err.Error())
		}

		agentChat, agentStreams, agentCancels, agentEvents := agent.counts()
		cloudChat, cloudStreams, cloudCancels, cloudEvents := cloud.counts()
		if agentChat != 1 || cloudChat != 0 {
			t.Fatalf("chat calls: agent=%d cloud=%d, want 1/0 (no cross-host retry)", agentChat, cloudChat)
		}
		if agentStreams+agentCancels+cloudStreams+cloudCancels != 0 {
			t.Fatalf("a rejected submit must not open a stream or cancel: %d/%d/%d/%d",
				agentStreams, agentCancels, cloudStreams, cloudCancels)
		}
		if cloudEvents+agentEvents != 0 {
			t.Fatalf("a rejected submit must not report query-events: cloud=%d agent=%d", cloudEvents, agentEvents)
		}
	})

	t.Run("404 on the agent host falls back to brain-cloud", func(t *testing.T) {
		agent := newChatChannelHost(t, http.StatusNotFound, `{"error":"not_found"}`)
		cloud := newChatChannelHost(t, http.StatusOK, `{"workflowId":"wf-c","sessionId":"s-c","queryId":"q-c"}`)
		cli := newChatChannelClient(t, agent, cloud)

		out, err := cli.submitChatAndCancel(context.Background(), readerTurnPayload(),
			"agent/chat-with-paper", TaskKeyLiteratureReading, chatChannelAgent)
		if err != nil {
			t.Fatalf("submitChatAndCancel: %v", err)
		}
		if out == nil || out.WorkflowID != "wf-c" || !out.StreamObserved || !out.Cancelled {
			t.Fatalf("outcome = %+v, want the brain-cloud workflow", out)
		}
		agentChat, agentStreams, _, _ := agent.counts()
		cloudChat, cloudStreams, cloudCancels, cloudEvents := cloud.counts()
		if agentChat != 1 || cloudChat != 1 {
			t.Fatalf("chat calls: agent=%d cloud=%d, want 1/1", agentChat, cloudChat)
		}
		if agentStreams != 0 || cloudStreams != 1 || cloudCancels != 1 || cloudEvents != 1 {
			t.Fatalf("fallback stream/cancel/events: agentStreams=%d cloud=%d/%d/%d, want 0 and 1/1/1",
				agentStreams, cloudStreams, cloudCancels, cloudEvents)
		}
		hdr, _ := cloud.lastChat()
		if got := hdr.Get(ShrimpClientSurfaceHeader); got != "" {
			t.Fatalf("fallback candidate must not carry %s, got %q", ShrimpClientSurfaceHeader, got)
		}
		if got := hdr.Get("Idempotency-Key"); got != "" {
			t.Fatalf("fallback candidate must not carry Idempotency-Key, got %q", got)
		}
	})

	t.Run("5xx on the agent host falls back to brain-cloud", func(t *testing.T) {
		agent := newChatChannelHost(t, http.StatusInternalServerError, `{"error":"boom"}`)
		cloud := newChatChannelHost(t, http.StatusOK, `{"workflowId":"wf-c","sessionId":"s-c","queryId":"q-c"}`)
		cli := newChatChannelClient(t, agent, cloud)

		out, err := cli.submitChatAndCancel(context.Background(), readerTurnPayload(),
			"agent/chat-with-paper", TaskKeyLiteratureReading, chatChannelAgent)
		if err != nil {
			t.Fatalf("submitChatAndCancel: %v", err)
		}
		if out == nil || out.WorkflowID != "wf-c" || !out.StreamObserved || !out.Cancelled {
			t.Fatalf("outcome = %+v, want the brain-cloud workflow", out)
		}
		agentChat, _, _, _ := agent.counts()
		cloudChat, cloudStreams, cloudCancels, _ := cloud.counts()
		if agentChat != 1 || cloudChat != 1 || cloudStreams != 1 || cloudCancels != 1 {
			t.Fatalf("chat/stream/cancel: agent=%d cloud=%d/%d/%d, want 1 and 1/1/1",
				agentChat, cloudChat, cloudStreams, cloudCancels)
		}
	})

	t.Run("both hosts unusable reports an error", func(t *testing.T) {
		agent := newChatChannelHost(t, http.StatusNotFound, `{"error":"not_found"}`)
		cloud := newChatChannelHost(t, http.StatusNotFound, `{"error":"not_found"}`)
		cli := newChatChannelClient(t, agent, cloud)

		out, err := cli.submitChatAndCancel(context.Background(), readerTurnPayload(),
			"agent/chat-with-paper", TaskKeyLiteratureReading, chatChannelAgent)
		if err == nil {
			t.Fatalf("both hosts returning 404 must fail, got outcome %+v", out)
		}
		if !strings.Contains(err.Error(), "404") {
			t.Fatalf("error = %q, want the last status", err.Error())
		}
		agentChat, _, _, _ := agent.counts()
		cloudChat, _, _, _ := cloud.counts()
		if agentChat != 1 || cloudChat != 1 {
			t.Fatalf("chat calls: agent=%d cloud=%d, want 1/1", agentChat, cloudChat)
		}
	})
}
