package openai_test

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"bohrium-club-auto/internal/store"
)

// TestBoundSessionKeepsPendingToolRound guards the pooled routing path: an
// interleaved request must neither inherit nor clear the round that is waiting for
// a tool result, and the following continuation must resume that round.
func TestBoundSessionKeepsPendingToolRound(t *testing.T) {
	var calls atomic.Int32
	_, gwSrv, st, _, apiKey, capUp := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		switch calls.Add(1) {
		case 1:
			_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"Planning\"}\n\ndata: {\"type\":\"response.output_item.added\",\"output_index\":1,\"item\":{\"id\":\"fc_bound\",\"type\":\"function_call\",\"call_id\":\"call_bound\",\"name\":\"lookup\",\"arguments\":\"\"}}\n\ndata: {\"type\":\"response.function_call_arguments.delta\",\"output_index\":1,\"delta\":\"{}\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_bound_1\",\"object\":\"response\",\"status\":\"completed\",\"output\":[{\"id\":\"fc_bound\",\"type\":\"function_call\",\"call_id\":\"call_bound\",\"name\":\"lookup\",\"arguments\":\"{}\"}]}}\n\n")
		case 2:
			_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"allow\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_bound_aux\",\"object\":\"response\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"allow\"}]}]}}\n\n")
		default:
			_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"Done\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_bound_2\",\"object\":\"response\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Done\"}]}]}}\n\n")
		}
	})

	post := func(body string, extra map[string]string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/responses", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-session-id", "bound-round-session")
		for k, v := range extra {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}

	tools := `"tools":[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{}}}],`
	if code, body := post(`{"model":"dsflash-high","stream":false,`+tools+`"input":"Find a record"}`, nil); code != http.StatusOK {
		t.Fatalf("turn1 status %d: %s", code, body)
	}
	first := latestUsage(t, st)
	capUp.mu.Lock()
	sessionID := capUp.execPayload.SessionID
	capUp.mu.Unlock()
	scoped := store.ScopedSciXSessionID(first.APIKeyID, first.AccountID, sessionID)
	if openRun, _ := st.PeekOpenRun(scoped); openRun != first.RunID {
		t.Fatalf("turn1 open round = %q, want %q", openRun, first.RunID)
	}

	if code, body := post(`{"model":"dsflash-high","stream":false,"input":"Review the pending call"}`, nil); code != http.StatusOK {
		t.Fatalf("auxiliary status %d: %s", code, body)
	}
	auxiliary := latestUsage(t, st)
	if auxiliary.RunID == first.RunID {
		t.Fatalf("auxiliary request inherited the pending round %s", first.RunID)
	}
	if openRun, _ := st.PeekOpenRun(scoped); openRun != first.RunID {
		t.Fatalf("auxiliary request cleared the pending round: %q", openRun)
	}

	// A caller that owns its own upstream round may pin it through x-scix-execution; the
	// gateway's marker only decides the round when the caller does not send x-scix-execution.
	if code, body := post(`{"model":"dsflash-high","stream":false,`+tools+`"input":[{"role":"user","content":"Find a record"},{"type":"function_call","call_id":"call_bound","name":"lookup","arguments":"{}"},{"type":"function_call_output","call_id":"call_bound","output":"found"}]}`, nil); code != http.StatusOK {
		t.Fatalf("continuation status %d: %s", code, body)
	}
	continuation := latestUsage(t, st)
	if continuation.RunID != first.RunID {
		t.Fatalf("continuation opened %s instead of resuming %s", continuation.RunID, first.RunID)
	}
	if capUp.execPayload.SessionID != sessionID {
		t.Fatalf("upstream session = %s, want %s", capUp.execPayload.SessionID, sessionID)
	}
}

func latestUsage(t *testing.T, st *store.Store) store.GatewayUsageRecord {
	t.Helper()
	page, err := st.ListGatewayUsageLogs(store.UsageLogsQueryOptions{Page: 1, PageSize: 5})
	if err != nil || len(page.Items) == 0 {
		t.Fatalf("read usage rows: %v", err)
	}
	return page.Items[0]
}
