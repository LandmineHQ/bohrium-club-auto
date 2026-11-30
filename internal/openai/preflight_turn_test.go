package openai

import (
	"io"
	"net/http"
	"sync/atomic"
	"testing"
)

// toolTurnUpstream answers a turn's first model call with a tool call and every later
// call with a final answer, so the gateway records a round that stays open.
func toolTurnUpstream(calls *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if calls.Add(1) == 1 {
			if r.URL.Path == "/chat/completions" {
				_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Planning\",\"tool_calls\":[{\"index\":0,\"id\":\"call_turn\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
				return
			}
			_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"Planning\"}\n\ndata: {\"type\":\"response.output_item.added\",\"output_index\":1,\"item\":{\"id\":\"fc_turn\",\"type\":\"function_call\",\"call_id\":\"call_turn\",\"name\":\"lookup\",\"arguments\":\"\"}}\n\ndata: {\"type\":\"response.function_call_arguments.delta\",\"output_index\":1,\"delta\":\"{}\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_turn_1\",\"object\":\"response\",\"status\":\"completed\",\"output\":[{\"id\":\"fc_turn\",\"type\":\"function_call\",\"call_id\":\"call_turn\",\"name\":\"lookup\",\"arguments\":\"{}\"}]}}\n\n")
			return
		}
		if r.URL.Path == "/chat/completions" {
			_, _ = io.WriteString(w, "data: {\"id\":\"c2\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			return
		}
		_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"Done\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_turn_2\",\"object\":\"response\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Done\"}]}]}}\n\n")
	}
}

// TestBillingPreflightAdmitsOncePerUserTurn pins the desktop client's admission
// cadence: the first call of a user turn is admitted, a later step that answers the
// round's tool calls is forwarded without another /billing/preflight even when the
// answers are not the last message, and a new user turn is admitted again.
func TestBillingPreflightAdmitsOncePerUserTurn(t *testing.T) {
	for _, endpoint := range []string{"/v1/chat/completions", "/v1/responses"} {
		t.Run(endpoint, func(t *testing.T) {
			var calls, preflights atomic.Int32
			gw, accountID, entries, _ := newBillingReviewGatewayWithHooks(t, toolTurnUpstream(&calls), nil, &preflights)

			model := "chat-model"
			newTurn := func(text string) map[string]any {
				if endpoint == "/v1/responses" {
					return map[string]any{"model": model, "input": text}
				}
				return map[string]any{"model": model, "messages": []map[string]any{{"role": "user", "content": text}}}
			}
			// The answers to the round's tool call sit before a trailing continuation
			// message, so the last message alone does not identify the turn.
			answeredMidRequest := func() map[string]any {
				if endpoint == "/v1/responses" {
					return map[string]any{"model": model, "input": []map[string]any{
						{"role": "user", "content": "Find a record"},
						{"type": "function_call", "call_id": "call_turn", "name": "lookup", "arguments": "{}"},
						{"type": "function_call_output", "call_id": "call_turn", "output": "42"},
						{"role": "assistant", "content": "Continuing"},
					}}
				}
				return map[string]any{"model": model, "messages": []map[string]any{
					{"role": "user", "content": "Find a record"},
					{"role": "assistant", "content": nil, "tool_calls": []map[string]any{{"id": "call_turn", "type": "function", "function": map[string]any{"name": "lookup", "arguments": "{}"}}}},
					{"role": "tool", "tool_call_id": "call_turn", "content": "42"},
					{"role": "assistant", "content": "Continuing"},
				}}
			}

			reviewRequest(t, gw, accountID, endpoint, newTurn("Find a record"))
			first := nextReviewEntry(t, entries)
			if len(first.ToolCalls) != 1 || first.ToolCalls[0].ID != "call_turn" {
				t.Fatalf("first call did not issue the tool call: %+v", first)
			}
			if got := preflights.Load(); got != 1 {
				t.Fatalf("turn start admitted %d times, want 1", got)
			}
			if first.PreflightMode != "preflight" {
				t.Fatalf("turn start preflight mode = %q, want preflight", first.PreflightMode)
			}

			reviewRequest(t, gw, accountID, endpoint, answeredMidRequest())
			second := nextReviewEntry(t, entries)
			if got := preflights.Load(); got != 1 {
				t.Fatalf("same-turn step re-admitted the turn (%d admissions, want 1)", got)
			}
			if second.RunID != first.RunID || second.SessionID != first.SessionID {
				t.Fatalf("same-turn step did not resume the round: first=%+v second=%+v", first, second)
			}
			if second.PreflightMode != "turn_skip" {
				t.Fatalf("same-turn step preflight mode = %q, want turn_skip", second.PreflightMode)
			}

			reviewRequest(t, gw, accountID, endpoint, newTurn("A brand new question"))
			third := nextReviewEntry(t, entries)
			if got := preflights.Load(); got != 2 {
				t.Fatalf("new user turn admitted %d times in total, want 2", got)
			}
			if third.RunID == first.RunID {
				t.Fatalf("new user turn reused the settled round %s", first.RunID)
			}
			if third.SessionID != first.SessionID {
				t.Fatalf("new turn changed session %q -> %q; the test must stay in one session", first.SessionID, third.SessionID)
			}
			if third.PreflightMode != "preflight" {
				t.Fatalf("new turn preflight mode = %q, want preflight", third.PreflightMode)
			}
		})
	}
}

// TestBillingPreflightAdmitsAfterAbandonedToolBatch proves that a tool batch the
// caller never answers cannot keep the whole session un-admitted: such a turn is
// abandoned, not continued, so the next user turn is admitted again even though it
// replays the unanswered call in its history.
func TestBillingPreflightAdmitsAfterAbandonedToolBatch(t *testing.T) {
	for _, endpoint := range []string{"/v1/chat/completions", "/v1/responses"} {
		t.Run(endpoint, func(t *testing.T) {
			var calls, preflights atomic.Int32
			gw, accountID, entries, _ := newBillingReviewGatewayWithHooks(t, toolTurnUpstream(&calls), nil, &preflights)

			model := "chat-model"
			abandoningTurn := func(question string) map[string]any {
				if endpoint == "/v1/responses" {
					return map[string]any{"model": model, "input": []map[string]any{
						{"role": "user", "content": "Find a record"},
						{"type": "function_call", "call_id": "call_turn", "name": "lookup", "arguments": "{}"},
						{"role": "user", "content": question},
					}}
				}
				return map[string]any{"model": model, "messages": []map[string]any{
					{"role": "user", "content": "Find a record"},
					{"role": "assistant", "content": nil, "tool_calls": []map[string]any{{"id": "call_turn", "type": "function", "function": map[string]any{"name": "lookup", "arguments": "{}"}}}},
					{"role": "user", "content": question},
				}}
			}

			reviewRequest(t, gw, accountID, endpoint, abandoningTurn("Never mind, answer something else"))
			first := nextReviewEntry(t, entries)
			if len(first.ToolCalls) != 1 {
				t.Fatalf("first call did not issue the tool call: %+v", first)
			}
			if first.PreflightMode != "preflight" || preflights.Load() != 1 {
				t.Fatalf("turn start: mode=%q admissions=%d, want preflight/1", first.PreflightMode, preflights.Load())
			}

			reviewRequest(t, gw, accountID, endpoint, abandoningTurn("And another unrelated question"))
			second := nextReviewEntry(t, entries)
			if got := preflights.Load(); got != 2 {
				t.Fatalf("unanswered tool batch suppressed admission of the next turn (%d admissions, want 2)", got)
			}
			if second.PreflightMode != "preflight" {
				t.Fatalf("turn after an abandoned batch reported mode %q, want preflight", second.PreflightMode)
			}
			if second.RunID == first.RunID {
				t.Fatalf("new turn inherited the abandoned round %s", first.RunID)
			}

			reviewRequest(t, gw, accountID, endpoint, abandoningTurn("A third unrelated question"))
			third := nextReviewEntry(t, entries)
			if got := preflights.Load(); got != 3 {
				t.Fatalf("admission stayed suppressed after the abandoned batch (%d admissions, want 3)", got)
			}
			if third.PreflightMode != "preflight" {
				t.Fatalf("third turn reported mode %q, want preflight", third.PreflightMode)
			}
		})
	}
}
