package openai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"testing"
	"time"

	"bohrium-club-auto/internal/config"
)

func TestMirrorOutputAcrossOpenAIProtocols(t *testing.T) {
	for _, endpoint := range []string{"/v1/chat/completions", "/v1/responses"} {
		for _, model := range []string{"chat-model", "responses-model"} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/stream=%v", endpoint, model, stream), func(t *testing.T) {
					events := make(chan map[string]any, 8)
					gw, accountID, entries, _ := newBillingReviewGateway(t, func(w http.ResponseWriter, r *http.Request) {
						if r.Method == http.MethodPut {
							var event map[string]any
							if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
								t.Error(err)
							}
							events <- event
							_, _ = io.WriteString(w, `{"accepted":true}`)
							return
						}
						w.Header().Set("Content-Type", "text/event-stream")
						if r.URL.Path == "/chat/completions" {
							_, _ = io.WriteString(w, "data: {\"id\":\"mirror-output\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"Public reasoning\",\"content\":\"The answer\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
						} else {
							_, _ = io.WriteString(w, "data: {\"type\":\"response.reasoning_summary_text.delta\",\"delta\":\"Public reasoning\"}\n\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"The answer\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_mirror_output\",\"object\":\"response\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"The answer\"}]}]}}\n\n")
						}
					})
					if _, err := gw.cfg.Update(func(c *config.Config) error {
						enabled := true
						c.Gateway.SessionMirror = &enabled
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					body := map[string]any{"model": model, "stream": stream}
					if endpoint == "/v1/responses" {
						body["input"] = "Mirror this answer"
					} else {
						body["messages"] = []map[string]any{{"role": "user", "content": "Mirror this answer"}}
					}
					reviewRequest(t, gw, accountID, endpoint, body)
					entry := nextReviewEntry(t, entries)
					if entry.OutputText != "The answer" || entry.ReasoningText != "Public reasoning" || entry.FinishReason != "stop" {
						t.Fatalf("output telemetry = %+v", entry)
					}
					var operations []string
					for {
						select {
						case event := <-events:
							typ, _ := event["type"].(string)
							if typ == "" {
								typ = "create_session"
							}
							operations = append(operations, typ)
							if typ == "assistant_message" {
								task, _ := event["task"].(map[string]any)
								output, _ := task["output"].(map[string]any)
								if task["workflowId"] != entry.RunID || output["text"] != entry.OutputText || output["reasoning"] != entry.ReasoningText {
									t.Fatalf("assistant mirror = %v", event)
								}
							}
							if typ == "workflow_terminal" {
								if got := strings.Join(operations, ","); got != "create_session,user_message,workflow_started,assistant_message,workflow_terminal" {
									t.Fatalf("mirror order = %s", got)
								}
								return
							}
						case <-time.After(asyncSettleBudget):
							t.Fatalf("mirror did not finish: %v", operations)
						}
					}
				})
			}
		}
	}
}

func TestMirrorTelemetryPreservesTruncation(t *testing.T) {
	for _, stream := range []string{
		"data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"Thinking\"},\"finish_reason\":\"length\"}]}\n\ndata: [DONE]\n\n",
		"data: {\"type\":\"response.incomplete\",\"response\":{\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"max_output_tokens\"},\"output\":[{\"type\":\"reasoning\",\"summary\":[{\"type\":\"summary_text\",\"text\":\"Thinking\"}]}]}}\n\n",
	} {
		tracker := newTTFTTracker(strings.NewReader(stream), true)
		if _, err := io.Copy(io.Discard, tracker); err != nil {
			t.Fatal(err)
		}
		tel := (reqTelemetry{capture: tracker}).collected()
		if tel.FinishReason != "length" || tel.ReasoningText != "Thinking" || tel.OutputText != "" {
			t.Fatalf("truncated telemetry = %+v", tel)
		}
	}
}
func TestMirrorRequestsReportAPIErrors(t *testing.T) {
	for _, tc := range []struct {
		name, failOperation, errorBody string
		status                         int
	}{
		{name: "all accepted"},
		{name: "session HTTP failure", failOperation: "create_session", status: http.StatusBadGateway},
		{name: "session business failure", failOperation: "create_session", errorBody: `{"code":503}`},
		{name: "user message rejected", failOperation: "user_message", errorBody: `{"accepted":false}`},
		{name: "workflow start rejected", failOperation: "workflow_started", errorBody: `{"success":false}`},
		{name: "assistant rejected", failOperation: "assistant_message", errorBody: `{"accepted":false}`},
		{name: "workflow end rejected", failOperation: "workflow_terminal", errorBody: `{"error":{"message":"rejected"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			gw, accountID, _, _ := newBillingReviewGateway(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPut {
					t.Errorf("mirror method = %s", r.Method)
				}
				operation := "create_session"
				if strings.HasSuffix(r.URL.Path, "/events") {
					var event struct {
						Type     string         `json:"type"`
						Workflow map[string]any `json:"workflow"`
						Task     map[string]any `json:"task"`
					}
					if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
						t.Error(err)
					}
					operation = event.Type
					if operation == "workflow_terminal" {
						if len(event.Workflow) != 3 || event.Workflow["sessionId"] != nil {
							t.Errorf("invalid terminal workflow fields: %v", event.Workflow)
						}
					}
					if operation == "assistant_message" {
						if len(event.Task) != 7 || event.Task["type"] != nil || event.Task["createdAt"] != nil {
							t.Errorf("invalid assistant task fields: %v", event.Task)
						}
						content, _ := event.Task["output"].(map[string]any)
						if content["text"] != "The answer" || content["reasoning"] != "Public reasoning" {
							t.Errorf("assistant content = %v", content)
						}
					}
				}
				calls = append(calls, operation)
				if operation == tc.failOperation {
					if tc.status != 0 {
						w.WriteHeader(tc.status)
					} else {
						_, _ = io.WriteString(w, tc.errorBody)
					}
					return
				}
				_, _ = io.WriteString(w, `{"accepted":true}`)
			})
			var output bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&output)
			t.Cleanup(func() { log.SetOutput(previous) })
			item := &photonPending{
				AccountID: accountID, SessionID: traceTestSession, RunID: traceTestRun,
				FirstTurn: true, NewRun: true, CreatedAt: time.Now().UTC(),
				TitlePrompt: "Mirror review", FinishStatus: "completed",
				OutputText: "The answer", ReasoningText: "Public reasoning",
			}
			client := gw.mgr.ForAccount(accountID)
			gw.photon.mirrorSessionStart(client, item, "Mirror review")
			gw.photon.mirrorAssistantMessage(client, item)
			gw.photon.mirrorSessionEnd(client, item)
			if got := strings.Join(calls, ","); got != "create_session,user_message,workflow_started,assistant_message,workflow_terminal" {
				t.Fatalf("mirror requests = %q", got)
			}
			if tc.failOperation == "" {
				if output.Len() != 0 {
					t.Fatalf("accepted requests logged an error: %s", output.String())
				}
				return
			}
			for _, fragment := range []string{"[mirror]", "session=" + item.SessionID, "run=" + item.RunID, "operation=" + tc.failOperation, "failed:"} {
				if !strings.Contains(output.String(), fragment) {
					t.Fatalf("missing %q in failure log: %s", fragment, output.String())
				}
			}
		})
	}
}
