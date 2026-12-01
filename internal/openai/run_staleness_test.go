package openai

import (
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"bohrium-club-auto/internal/store"
)

func waitForOpenRun(t *testing.T, st *store.Store, sessionKey, wantRun string) {
	t.Helper()
	deadline := time.Now().Add(asyncSettleBudget)
	for time.Now().Before(deadline) {
		run, _ := st.PeekOpenRun(sessionKey)
		if run == wantRun {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	run, _ := st.PeekOpenRun(sessionKey)
	t.Fatalf("open round = %q, want %q", run, wantRun)
}

func toolRoundUpstream(calls *atomic.Int32, toolCall string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			_, _ = io.WriteString(w, `data: {"type":"response.output_text.delta","delta":"Planning"}

data: {"type":"response.output_item.added","output_index":1,"item":{"id":"fc_1","type":"function_call","call_id":"`+toolCall+`","name":"lookup","arguments":""}}

data: {"type":"response.function_call_arguments.delta","output_index":1,"delta":"{}"}

data: {"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","output":[{"id":"fc_1","type":"function_call","call_id":"`+toolCall+`","name":"lookup","arguments":"{}"}]}}

`)
			return
		}
		_, _ = io.WriteString(w, `data: {"type":"response.output_text.delta","delta":"Done"}

data: {"type":"response.completed","response":{"id":"resp_2","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Done"}]}]}}

`)
	}
}

// TestContinuationAfterStaleWindowStartsNewRound proves an expired marker is never
// sent upstream as a continuation target.
func TestContinuationAfterStaleWindowStartsNewRound(t *testing.T) {
	var calls atomic.Int32
	gw, accountID, entries, finishes := newBillingReviewGateway(t, toolRoundUpstream(&calls, "call_stale"))

	reviewRequest(t, gw, accountID, "/v1/responses", map[string]any{"model": "responses-model", "input": "Find a record"})
	first := nextReviewEntry(t, entries)
	sessionKey := store.ScopedSciXSessionID("review-key", accountID, first.SessionID)
	if run, _ := gw.mgr.Store().PeekOpenRun(sessionKey); run != first.RunID {
		t.Fatalf("open round = %q, want %q", run, first.RunID)
	}

	if _, err := gw.mgr.Store().SetOpenRun(sessionKey, store.OpenRun{
		RunID: first.RunID, CallID: first.CallID, ToolCallIDs: []string{"call_stale"},
		APIKeyID: "review-key", AccountID: accountID, SessionID: first.SessionID,
		StartedAt: time.Now().Add(-openRunStaleAfter - time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	reviewRequest(t, gw, accountID, "/v1/responses", map[string]any{
		"model": "responses-model",
		"input": []map[string]any{
			{"role": "user", "content": "Find a record"},
			{"type": "function_call", "call_id": "call_stale", "name": "lookup", "arguments": "{}"},
			{"type": "function_call_output", "call_id": "call_stale", "output": "found"},
		},
	})
	continuation := nextReviewEntry(t, entries)
	if continuation.RunID == first.RunID {
		t.Fatalf("expired round %s was reused as a continuation target", first.RunID)
	}
	if run, _ := gw.mgr.Store().PeekOpenRun(sessionKey); run != first.RunID {
		t.Fatalf("expired marker was cleared before settlement: %q", run)
	}
	gw.photon.sweepStaleOpenRuns(time.Now().Add(time.Hour))
	deadline := time.After(asyncSettleBudget)
	for {
		select {
		case finish := <-finishes:
			if finish["rootRunId"] != first.RunID {
				continue
			}
			if finish["status"] != "cancelled" {
				t.Fatalf("stale finish = %v", finish)
			}
			waitForOpenRun(t, gw.mgr.Store(), sessionKey, "")
			return
		case <-deadline:
			t.Fatal("expired round was not settled")
		}
	}
}

// TestSecondToolRoundDoesNotStealTheSlot proves that a second tool-producing
// request settles itself rather than evicting the session's pending round.
func TestSecondToolRoundDoesNotStealTheSlot(t *testing.T) {
	var calls atomic.Int32
	upstream := func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		switch n {
		case 1:
			_, _ = io.WriteString(w, `data: {"type":"response.output_item.added","output_index":1,"item":{"id":"fc_main","type":"function_call","call_id":"call_main","name":"lookup","arguments":"{}"}}

data: {"type":"response.completed","response":{"id":"resp_main","object":"response","status":"completed","output":[{"id":"fc_main","type":"function_call","call_id":"call_main","name":"lookup","arguments":"{}"}]}}

`)
		case 2:
			// The interleaved reviewer round issues its own tool call.
			_, _ = io.WriteString(w, `data: {"type":"response.output_item.added","output_index":1,"item":{"id":"fc_aux","type":"function_call","call_id":"call_aux","name":"lookup","arguments":"{}"}}

data: {"type":"response.completed","response":{"id":"resp_aux","object":"response","status":"completed","output":[{"id":"fc_aux","type":"function_call","call_id":"call_aux","name":"lookup","arguments":"{}"}]}}

`)
		default:
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp_done","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Done"}]}]}}

`)
		}
	}
	gw, accountID, entries, finishes := newBillingReviewGateway(t, upstream)

	reviewRequest(t, gw, accountID, "/v1/responses", map[string]any{"model": "responses-model", "input": "Main turn"})
	main := nextReviewEntry(t, entries)
	reviewRequest(t, gw, accountID, "/v1/responses", map[string]any{"model": "responses-model", "input": "Review the pending call"})
	auxiliary := nextReviewEntry(t, entries)
	sessionKey := store.ScopedSciXSessionID("review-key", accountID, main.SessionID)
	if _, err := gw.mgr.Store().PeekOpenRunMeta(sessionKey); err != nil {
		t.Fatal(err)
	}
	waitForOpenRun(t, gw.mgr.Store(), sessionKey, main.RunID)

	reviewRequest(t, gw, accountID, "/v1/responses", map[string]any{
		"model": "responses-model",
		"input": []map[string]any{
			{"type": "function_call", "call_id": "call_main", "name": "lookup", "arguments": "{}"},
			{"type": "function_call_output", "call_id": "call_main", "output": "found"},
		},
	})
	continuation := nextReviewEntry(t, entries)
	if continuation.RunID != main.RunID {
		t.Fatalf("continuation was not attached to the original round: %s", continuation.RunID)
	}
	select {
	case finish := <-finishes:
		if finish["rootRunId"] != auxiliary.RunID || finish["status"] != "completed" {
			t.Fatalf("auxiliary finish = %v", finish)
		}
	case <-time.After(asyncSettleBudget):
		t.Fatal("non-owner tool round was not settled")
	}
	waitForOpenRun(t, gw.mgr.Store(), sessionKey, "")
}

// TestSweepSettlesAbandonedRound proves the background scan closes a batch that no
// continuation will ever answer.
func TestSweepSettlesAbandonedRound(t *testing.T) {
	var calls atomic.Int32
	gw, accountID, entries, finishes := newBillingReviewGateway(t, toolRoundUpstream(&calls, "call_sweep"))

	reviewRequest(t, gw, accountID, "/v1/responses", map[string]any{"model": "responses-model", "input": "Find a record"})
	first := nextReviewEntry(t, entries)
	sessionKey := store.ScopedSciXSessionID("review-key", accountID, first.SessionID)
	if _, err := gw.mgr.Store().SetOpenRun(sessionKey, store.OpenRun{
		RunID: first.RunID, CallID: first.CallID, ToolCallIDs: []string{"call_sweep"},
		APIKeyID: "review-key", AccountID: accountID, SessionID: first.SessionID,
		StartedAt: time.Now().Add(-openRunStaleAfter - time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	gw.photon.sweepStaleOpenRuns(time.Now())
	select {
	case finish := <-finishes:
		if finish["rootRunId"] != first.RunID || finish["status"] != "cancelled" {
			t.Fatalf("sweep finish = %v", finish)
		}
	case <-time.After(asyncSettleBudget):
		t.Fatal("abandoned round was not settled by the sweep")
	}
	waitForOpenRun(t, gw.mgr.Store(), sessionKey, "")
}

// TestSweepReleasesMarkerForRoundUpstreamAlreadySettled proves a round that upstream
// already terminalized cannot keep blocking its session: another finish can only
// conflict, so the sweep must treat that conflict as settled and clear the marker.
func TestSweepReleasesMarkerForRoundUpstreamAlreadySettled(t *testing.T) {
	var calls atomic.Int32
	gw, accountID, entries, _ := newBillingReviewGatewayWithFinish(t, toolRoundUpstream(&calls, "call_closed"), func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":{"code":"finish_conflict","message":"billing finish conflicts with saved terminal"}}`)
	})

	reviewRequest(t, gw, accountID, "/v1/responses", map[string]any{"model": "responses-model", "input": "Find a record"})
	first := nextReviewEntry(t, entries)
	sessionKey := store.ScopedSciXSessionID("review-key", accountID, first.SessionID)
	if _, err := gw.mgr.Store().SetOpenRun(sessionKey, store.OpenRun{
		RunID: first.RunID, CallID: first.CallID, ToolCallIDs: []string{"call_closed"},
		APIKeyID: "review-key", AccountID: accountID, SessionID: first.SessionID,
		StartedAt: time.Now().Add(-openRunStaleAfter - time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	gw.photon.sweepStaleOpenRuns(time.Now())
	waitForOpenRun(t, gw.mgr.Store(), sessionKey, "")
}

// TestFinalContinuationSettlesEvenWithUnansweredSiblingToolCall proves that once
// the model returns a terminal text reply without new tool calls, the round settles
// immediately even if an earlier batch had a sibling call ID that was not echoed.
func TestFinalContinuationSettlesEvenWithUnansweredSiblingToolCall(t *testing.T) {
	var calls atomic.Int32
	gw, accountID, entries, finishes := newBillingReviewGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if calls.Add(1) == 1 {
			_, _ = io.WriteString(w, `data: {"type":"response.output_item.added","output_index":0,"item":{"id":"fc_a","type":"function_call","call_id":"call_a","name":"lookup","arguments":"{}"}}

data: {"type":"response.output_item.added","output_index":1,"item":{"id":"fc_b","type":"function_call","call_id":"call_b","name":"lookup","arguments":"{}"}}

data: {"type":"response.completed","response":{"id":"resp_parallel","object":"response","status":"completed","output":[{"id":"fc_a","type":"function_call","call_id":"call_a","name":"lookup","arguments":"{}"},{"id":"fc_b","type":"function_call","call_id":"call_b","name":"lookup","arguments":"{}"}]}}

`)
			return
		}
		_, _ = io.WriteString(w, `data: {"type":"response.output_text.delta","delta":"Done"}

data: {"type":"response.completed","response":{"id":"resp_parallel_done","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Done"}]}]}}

`)
	})

	reviewRequest(t, gw, accountID, "/v1/responses", map[string]any{"model": "responses-model", "input": "Run two tools"})
	first := nextReviewEntry(t, entries)
	sessionKey := store.ScopedSciXSessionID("review-key", accountID, first.SessionID)
	waitForOpenRun(t, gw.mgr.Store(), sessionKey, first.RunID)

	reviewRequest(t, gw, accountID, "/v1/responses", map[string]any{
		"model": "responses-model",
		"input": []map[string]any{
			{"type": "function_call", "call_id": "call_a", "name": "lookup", "arguments": "{}"},
			{"type": "function_call_output", "call_id": "call_a", "output": "ok"},
		},
	})
	cont := nextReviewEntry(t, entries)
	if cont.RunID != first.RunID {
		t.Fatalf("continuation opened %s instead of resuming %s", cont.RunID, first.RunID)
	}
	select {
	case finish := <-finishes:
		if finish["rootRunId"] != first.RunID || finish["status"] != "completed" {
			t.Fatalf("unexpected finish: %v", finish)
		}
	case <-time.After(asyncSettleBudget):
		t.Fatal("terminal continuation with sibling tool call was not settled")
	}
	waitForOpenRun(t, gw.mgr.Store(), sessionKey, "")
}

// TestFailedFinishPreservesOriginalOpenRunTimestamp proves that a failing
// rounds/finish on a terminal continuation does not wipe tool-call IDs or reset
// open_run_at, so the round retains its true age for the staleness sweep.
func TestFailedFinishPreservesOriginalOpenRunTimestamp(t *testing.T) {
	var calls atomic.Int32
	finishAttempted := make(chan struct{}, 4)
	gw, accountID, entries, _ := newBillingReviewGatewayWithFinish(t, toolRoundUpstream(&calls, "call_retry"), func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":"temporary failure"}`)
		select {
		case finishAttempted <- struct{}{}:
		default:
		}
	})

	reviewRequest(t, gw, accountID, "/v1/responses", map[string]any{"model": "responses-model", "input": "Find a record"})
	first := nextReviewEntry(t, entries)
	sessionKey := store.ScopedSciXSessionID("review-key", accountID, first.SessionID)
	backdated := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	if _, err := gw.mgr.Store().SetOpenRun(sessionKey, store.OpenRun{
		RunID: first.RunID, CallID: first.CallID, ToolCallIDs: []string{"call_retry"},
		APIKeyID: "review-key", AccountID: accountID, SessionID: first.SessionID,
		StartedAt: backdated,
	}); err != nil {
		t.Fatal(err)
	}

	reviewRequest(t, gw, accountID, "/v1/responses", map[string]any{
		"model": "responses-model",
		"input": []map[string]any{
			{"type": "function_call", "call_id": "call_retry", "name": "lookup", "arguments": "{}"},
			{"type": "function_call_output", "call_id": "call_retry", "output": "found"},
		},
	})
	_ = nextReviewEntry(t, entries)
	select {
	case <-finishAttempted:
	case <-time.After(asyncSettleBudget):
		t.Fatal("rounds/finish was not attempted")
	}

	open, err := gw.mgr.Store().PeekOpenRunMeta(sessionKey)
	if err != nil {
		t.Fatal(err)
	}
	if open.RunID != first.RunID || !open.OwnsToolCall("call_retry") || !open.StartedAt.Equal(backdated) {
		t.Fatalf("open round metadata altered on failed finish: got %+v (want run=%s backdated=%s)", open, first.RunID, backdated)
	}
}
