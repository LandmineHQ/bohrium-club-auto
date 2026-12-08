package bohrium

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"bohrium-club-auto/internal/store"
)

// TestRunAllWebTasksKeepsUnsupportedTaskAsSkippedSummary fixes the aggregate contract: a
// task with no verified protocol is not attempted, so it is reported as skipped rather
// than as a failed run, while never being claimed, chatted or reported. Only a task the
// service actually runs can contribute the four success facts.
func TestRunAllWebTasksKeepsUnsupportedTaskAsSkippedSummary(t *testing.T) {
	var (
		mu      sync.Mutex
		claims  int
		chats   int
		events  int
		streams int
		cancels int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/plaza/tasks":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"taskDate": "2026-12-08", "list": []map[string]any{
					{"id": 1, "taskKey": TaskKeyScienceSpaceWeb, "titleZh": "体验玻尔科学空间「Web端」", "rewardAmount": 1000, "status": 0},
					{"id": 9, "taskKey": "bohrium_science_space_app", "titleZh": "体验玻尔科学空间「App端」", "rewardAmount": 1000, "status": -1},
				}},
			})
		case "/api/plaza/tasks/claim":
			mu.Lock()
			claims++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		case "/api/v1/chat":
			mu.Lock()
			chats++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"workflowId":"wf-sum","sessionId":"s-1","queryId":"q-1"}`))
		case "/api/v1/chat/stream":
			mu.Lock()
			streams++
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			_, _ = w.Write([]byte("event: connected\ndata: {}\n\n"))
		case "/api/v1/query-events":
			mu.Lock()
			events++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			if strings.HasPrefix(r.URL.Path, "/api/v1/chat/") && strings.HasSuffix(r.URL.Path, "/cancel") {
				mu.Lock()
				cancels++
				mu.Unlock()
				_, _ = w.Write([]byte(`{"durationMs":120}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli, st := identityTestClient(t, srv.URL)
	out, err := cli.RunAllWebTasks(context.Background(), "manual", false)
	if err != nil {
		t.Fatalf("RunAllWebTasks: %v", err)
	}
	if len(out.Results) != 2 {
		t.Fatalf("results = %d, want 2", len(out.Results))
	}

	byKey := map[string]TaskExecutionResult{}
	for _, r := range out.Results {
		byKey[r.TaskKey] = r
	}

	web, ok := byKey[TaskKeyScienceSpaceWeb]
	if !ok {
		t.Fatalf("web task missing from results: %+v", out.Results)
	}
	if !web.Success || web.Skipped {
		t.Fatalf("web task must run and succeed: %+v", web)
	}
	if !web.QueryReported || !web.StreamObserved || !web.Cancelled || web.WorkflowID == "" {
		t.Fatalf("web success requires all four facts: %+v", web)
	}

	app, ok := byKey["bohrium_science_space_app"]
	if !ok {
		t.Fatalf("unsupported task missing from results: %+v", out.Results)
	}
	if !app.Skipped || !app.Success {
		t.Fatalf("an unexecuted unsupported task stays a skipped item, not a failed run: %+v", app)
	}
	if app.WorkflowID != "" || app.QueryReported || app.StreamObserved || app.Cancelled {
		t.Fatalf("an unsupported task must carry no run evidence: %+v", app)
	}

	if !strings.Contains(out.Summary, "成功 1 项") || !strings.Contains(out.Summary, "跳过 1 项") || !strings.Contains(out.Summary, "失败 0 项") {
		t.Fatalf("summary = %q, want 1 success / 1 skipped / 0 failed", out.Summary)
	}

	mu.Lock()
	gotClaims, gotChats, gotEvents, gotStreams, gotCancels := claims, chats, events, streams, cancels
	mu.Unlock()
	if gotClaims != 0 {
		t.Fatalf("autoClaim=false must not claim, got %d calls", gotClaims)
	}
	if gotChats != 1 || gotEvents != 1 || gotStreams != 1 || gotCancels != 1 {
		t.Fatalf("only the web task may run: chat/events/stream/cancel = %d/%d/%d/%d", gotChats, gotEvents, gotStreams, gotCancels)
	}

	var runAll *store.RunLog
	logs := st.GetLogs(50)
	for i := range logs {
		if logs[i].Action == "run_all" {
			runAll = &logs[i]
			break
		}
	}
	if runAll == nil {
		t.Fatal("run_all log missing")
	}
	if !runAll.Success {
		t.Fatalf("an unsupported task flagged as skipped must not fail the whole run: %+v", runAll)
	}
}
