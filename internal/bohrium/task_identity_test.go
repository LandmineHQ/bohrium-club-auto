package bohrium

import (
	"context"
	"encoding/json"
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

// identityTestClient builds a real config + store under a temp dir and points every
// endpoint at srvURL, so tests can drive the public entry points instead of the
// helpers they wrap.
func identityTestClient(t *testing.T, srvURL string) (*Client, *store.Store) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("BOHRIUM_DATA_DIR", tmp)
	t.Setenv("BOHRIUM_ADMIN_PASSWORD", "test-pw-1234")
	cfgMgr, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if _, err := cfgMgr.Update(func(c *config.Config) error {
		c.CancelAfterMs = 0
		c.TaskDelaySec = 0
		return nil
	}); err != nil {
		t.Fatalf("config.Update: %v", err)
	}
	st, err := store.Open(tmp)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.SetAuth(store.AuthState{
		Token:  makeTestJWT(4242, 99, time.Now().Add(72*time.Hour)),
		UserID: 4242, OrgID: 99,
		ExpiresAt: time.Now().Add(72 * time.Hour),
	}); err != nil {
		t.Fatalf("SetAuth: %v", err)
	}
	httpCli, err := chromehttp.New(chromehttp.Options{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("chromehttp.New: %v", err)
	}
	cli := NewClient(httpCli, cfgMgr, st)
	cli.SetEndpoints(Endpoints{
		ClubBase: srvURL, PlatformBase: srvURL, WWWBase: srvURL,
		SBCloudBase: srvURL, AgentBase: srvURL, SigmaLLMBase: srvURL,
	})
	return cli, st
}

// countClaimLogs returns how many claim_one logs were written, split by outcome.
func countClaimLogs(st *store.Store) (ok, failed int) {
	for _, l := range st.GetLogs(200) {
		if l.Action != "claim_one" {
			continue
		}
		if l.Success {
			ok++
		} else {
			failed++
		}
	}
	return ok, failed
}

// countClaimAllLogs returns how many claim_all logs were written, split by outcome.
func countClaimAllLogs(st *store.Store) (ok, failed int) {
	for _, l := range st.GetLogs(200) {
		if l.Action != "claim_all" {
			continue
		}
		if l.Success {
			ok++
		} else {
			failed++
		}
	}
	return ok, failed
}

// TestClassifyTaskRejectsAppAndUnknownKeys pins the classification rule to four exact
// upstream keys. A key that merely resembles one of them has no captured, accepted
// request behind it and must not become executable.
func TestClassifyTaskRejectsAppAndUnknownKeys(t *testing.T) {
	known := []struct {
		key    string
		action string
	}{
		{TaskKeyScienceSpaceWeb, TaskKeyScienceSpaceWeb},
		{TaskKeyScienceSpaceClient, TaskKeyScienceSpaceClient},
		{TaskKeyLiteratureReading, TaskKeyLiteratureReading},
		{TaskKeyAcademicWriting, TaskKeyAcademicWriting},
	}
	for _, tc := range known {
		got := classifyTask(DailyTask{TaskKey: tc.key, Status: 0})
		if !got.Executable || got.Skipped || got.ActionKey != tc.action {
			t.Fatalf("%s classified as %+v, want executable action %s", tc.key, got, tc.action)
		}
		if !taskActionMatches(got) {
			t.Fatalf("%s must satisfy the identity rule after classification", tc.key)
		}
	}

	// Leading/trailing space and case are normalised, but only against the exact set:
	// a known key still classifies when the platform varies its case.
	if got := classifyTask(DailyTask{TaskKey: " BOHRIUM_SCIENCE_SPACE_WEB ", Status: 0}); !got.Executable || got.ActionKey != TaskKeyScienceSpaceWeb {
		t.Fatalf("case/space variant of a known key should normalise, got %+v", got)
	}

	unknown := []string{
		"bohrium_science_space_app",
		" Bohrium_Science_Space_App ",
		"some_future_task",
		"",
		"   ",
	}
	for _, key := range unknown {
		got := classifyTask(DailyTask{TaskKey: key, Status: 0})
		if got.Executable || !got.Skipped {
			t.Fatalf("%q classified as %+v, want non-executable and skipped", key, got)
		}
		if got.ActionKey != key {
			t.Fatalf("%q action key = %q, want the upstream key unchanged", key, got.ActionKey)
		}
		if strings.TrimSpace(got.SkipReason) == "" {
			t.Fatalf("%q skipped without a reason", key)
		}
		if taskActionMatches(got) {
			t.Fatalf("%q must not satisfy the identity rule", key)
		}
	}

	// A known key carrying another task's action is the shape a caller could assemble
	// by hand; the shared rule must reject it.
	if taskActionMatches(DailyTask{TaskKey: TaskKeyScienceSpaceWeb, ActionKey: TaskKeyLiteratureReading, Executable: true}) {
		t.Fatal("a known key paired with another task's action must be rejected")
	}
	if taskActionMatches(DailyTask{TaskKey: TaskKeyScienceSpaceWeb, ActionKey: TaskKeyScienceSpaceWeb}) {
		t.Fatal("an unmarked task must not satisfy the identity rule")
	}

	for _, key := range []string{"some_client_task", "bohrium_science_space_desktop", "client", "desktop"} {
		if IsClientTask(key) {
			t.Fatalf("IsClientTask(%q) = true, want false", key)
		}
	}
	for _, key := range []string{TaskKeyScienceSpaceClient, " BOHRIUM_SCIENCE_SPACE_CLIENT "} {
		if !IsClientTask(key) {
			t.Fatalf("IsClientTask(%q) = false, want true", key)
		}
	}
}

// TestExecuteClassifiedTaskRejectsIdentityMismatch drives the executor gate directly: a
// task whose key and action were not produced by classifyTask must be refused before any
// network call, so no chat turn or telemetry row can be attributed to another task.
func TestExecuteClassifiedTaskRejectsIdentityMismatch(t *testing.T) {
	var (
		mu      sync.Mutex
		chats   int
		events  int
		streams int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		switch r.URL.Path {
		case "/api/v1/chat":
			chats++
		case "/api/v1/query-events":
			events++
		case "/api/v1/chat/stream":
			streams++
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"workflowId":"wf-x","sessionId":"s","queryId":"q"}`))
	}))
	defer srv.Close()

	cli, st := identityTestClient(t, srv.URL)

	cases := []struct {
		name string
		task DailyTask
	}{
		{
			name: "app key forced onto the web handler",
			task: DailyTask{TaskKey: "bohrium_science_space_app", ActionKey: TaskKeyScienceSpaceWeb, TitleZh: "体验玻尔科学空间「App端」", Executable: true, Status: 0},
		},
		{
			name: "known key carrying another action",
			task: DailyTask{TaskKey: TaskKeyScienceSpaceWeb, ActionKey: TaskKeyLiteratureReading, TitleZh: "科学空间 Web", Executable: true, Status: 0},
		},
		{
			name: "unrecognised key left unexecutable",
			task: DailyTask{TaskKey: "some_future_task", ActionKey: "some_future_task", TitleZh: "未来任务", Executable: false, Skipped: true, Status: 0},
		},
	}
	for _, tc := range cases {
		res := cli.executeClassifiedTask(context.Background(), tc.task, "manual")
		if res.Success || !res.Skipped {
			t.Fatalf("%s: result = %+v, want success=false skipped=true", tc.name, res)
		}
		if strings.TrimSpace(res.Message) == "" {
			t.Fatalf("%s: refusal must explain itself", tc.name)
		}
	}

	mu.Lock()
	gotChats, gotEvents, gotStreams := chats, events, streams
	mu.Unlock()
	if gotChats != 0 || gotEvents != 0 || gotStreams != 0 {
		t.Fatalf("a refused task must not reach chat/query-events/stream, got %d/%d/%d", gotChats, gotEvents, gotStreams)
	}

	// Every refusal still leaves one task_run row, and that row must carry the four
	// success facts so a later reader can tell why it did not count.
	var runs int
	for _, l := range st.GetLogs(200) {
		if l.Action != "task_run" {
			continue
		}
		runs++
		if l.Success || !l.Skipped {
			t.Fatalf("refused task logged as success=%v skipped=%v: %+v", l.Success, l.Skipped, l)
		}
		if _, ok := l.Meta["streamObserved"]; !ok {
			t.Fatalf("task_run log meta missing streamObserved: %+v", l.Meta)
		}
	}
	if runs != len(cases) {
		t.Fatalf("task_run rows = %d, want %d", runs, len(cases))
	}
}

// TestChatRejectsMissingOrInvalidWorkflow covers a 2xx answer that is not an accepted
// turn. Nothing exists to observe or cancel, so the task must not report telemetry for a
// run the platform never created.
func TestChatRejectsMissingOrInvalidWorkflow(t *testing.T) {
	replies := []struct {
		name string
		body string
	}{
		{"empty body", ``},
		{"empty object", `{}`},
		{"non-json html", `<html>not json</html>`},
		{"session without workflow", `{"sessionId":"s-1"}`},
	}
	for _, tc := range replies {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu      sync.Mutex
				chats   int
				events  int
				streams int
				cancels int
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				switch {
				case r.URL.Path == "/api/v1/chat":
					chats++
				case r.URL.Path == "/api/v1/query-events":
					events++
				case r.URL.Path == "/api/v1/chat/stream":
					streams++
				case strings.HasSuffix(r.URL.Path, "/cancel"):
					cancels++
				}
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			cli, _ := identityTestClient(t, srv.URL)
			out, err := cli.submitChatAndCancel(context.Background(), teamTurnPayload(), "", TaskKeyScienceSpaceWeb, chatChannelBrainCloud)
			if err == nil {
				t.Fatalf("a 2xx %s must fail, got outcome %+v", tc.name, out)
			}
			if out != nil {
				t.Fatalf("outcome = %+v, want nil when no workflow exists", out)
			}
			mu.Lock()
			gotChats, gotEvents, gotStreams, gotCancels := chats, events, streams, cancels
			mu.Unlock()
			if gotChats != 1 {
				t.Fatalf("chat calls = %d, want 1 (a 2xx is that host's answer)", gotChats)
			}
			if gotEvents != 0 || gotStreams != 0 || gotCancels != 0 {
				t.Fatalf("no workflow means no telemetry/stream/cancel, got %d/%d/%d", gotEvents, gotStreams, gotCancels)
			}
		})
	}
}

// TestChatSucceededRequiresAllFourFacts pins the single success predicate used by the
// three Web tasks.
func TestChatSucceededRequiresAllFourFacts(t *testing.T) {
	full := TaskExecutionResult{
		WorkflowID: "wf-1", QueryReported: true, StreamObserved: true, Cancelled: true,
	}
	if !chatSucceeded(full) {
		t.Fatal("all four facts present must succeed")
	}
	cases := map[string]TaskExecutionResult{
		"no workflow":      {QueryReported: true, StreamObserved: true, Cancelled: true},
		"not reported":     {WorkflowID: "wf-1", StreamObserved: true, Cancelled: true},
		"not observed":     {WorkflowID: "wf-1", QueryReported: true, Cancelled: true},
		"not cancelled":    {WorkflowID: "wf-1", QueryReported: true, StreamObserved: true},
		"nothing observed": {},
	}
	for name, res := range cases {
		if chatSucceeded(res) {
			t.Fatalf("%s must not succeed: %+v", name, res)
		}
	}
}

// TestChatStreamFailureStillCancelsWorkflow locks the safety path: an accepted turn whose
// stream cannot be observed is still cancelled, and the task is not a success.
func TestChatStreamFailureStillCancelsWorkflow(t *testing.T) {
	var (
		mu      sync.Mutex
		streams int
		cancels int
		events  int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		switch {
		case r.URL.Path == "/api/v1/chat":
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"workflowId":"wf-stream","sessionId":"s-1","queryId":"q-1"}`))
			return
		case r.URL.Path == "/api/v1/query-events":
			events++
		case r.URL.Path == "/api/v1/chat/stream":
			streams++
		case strings.HasSuffix(r.URL.Path, "/cancel"):
			cancels++
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/chat/stream" {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"stream unavailable"}`))
			return
		}
		_, _ = w.Write([]byte(`{"durationMs":120}`))
	}))
	defer srv.Close()

	cli, _ := identityTestClient(t, srv.URL)
	res := cli.runScienceSpaceWebTask(context.Background(), DailyTask{
		TaskKey: TaskKeyScienceSpaceWeb, ActionKey: TaskKeyScienceSpaceWeb, TitleZh: "科学空间 Web", Status: 0,
	})

	if res.Success {
		t.Fatalf("an unobserved workflow must not be a success: %+v", res)
	}
	if res.StreamObserved {
		t.Fatalf("streamObserved = true after the stream failed: %+v", res)
	}
	if !res.QueryReported {
		t.Fatalf("query-events succeeded before the stream failure, reported = %v", res.QueryReported)
	}
	if !res.Cancelled || res.CancelStatus != http.StatusOK {
		t.Fatalf("the accepted workflow must still be cancelled, cancelled=%v status=%d", res.Cancelled, res.CancelStatus)
	}
	mu.Lock()
	gotStreams, gotCancels, gotEvents := streams, cancels, events
	mu.Unlock()
	if gotStreams == 0 || gotCancels != 1 {
		t.Fatalf("stream attempts = %d, cancels = %d, want >=1 and 1", gotStreams, gotCancels)
	}
	if gotEvents != 1 {
		t.Fatalf("query-events calls = %d, want 1", gotEvents)
	}
}

// TestChatQueryEventFailureStillCancelsWorkflow: telemetry failing must not leave the
// accepted turn running, and it must not be reported as success.
func TestChatQueryEventFailureStillCancelsWorkflow(t *testing.T) {
	var (
		mu      sync.Mutex
		streams int
		cancels int
		events  int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		switch {
		case r.URL.Path == "/api/v1/chat":
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"workflowId":"wf-events","sessionId":"s-1","queryId":"q-1"}`))
			return
		case r.URL.Path == "/api/v1/query-events":
			events++
		case r.URL.Path == "/api/v1/chat/stream":
			streams++
		case strings.HasSuffix(r.URL.Path, "/cancel"):
			cancels++
		}
		mu.Unlock()
		if r.URL.Path == "/api/v1/query-events" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"telemetry down"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		_, _ = w.Write([]byte("event: connected\ndata: {}\n\n"))
	}))
	defer srv.Close()

	cli, _ := identityTestClient(t, srv.URL)
	res := cli.runScienceSpaceWebTask(context.Background(), DailyTask{
		TaskKey: TaskKeyScienceSpaceWeb, ActionKey: TaskKeyScienceSpaceWeb, TitleZh: "科学空间 Web", Status: 0,
	})

	if res.Success {
		t.Fatalf("a failed query-events report must not be a success: %+v", res)
	}
	if res.QueryReported {
		t.Fatalf("queryReported = true although every attempt failed: %+v", res)
	}
	if !res.StreamObserved || !res.Cancelled {
		t.Fatalf("the workflow must still be observed and cancelled: %+v", res)
	}
	mu.Lock()
	gotStreams, gotCancels, gotEvents := streams, cancels, events
	mu.Unlock()
	if gotStreams != 1 || gotCancels != 1 {
		t.Fatalf("stream/cancel = %d/%d, want 1/1", gotStreams, gotCancels)
	}
	if gotEvents != 3 {
		t.Fatalf("query-events attempts = %d, want the documented 3", gotEvents)
	}
}

// TestChatCallerCancellationStillCancelsAcceptedWorkflow: the compensating cancel must not
// inherit a caller context that telemetry already cancelled, or the accepted turn is left
// running while the task is only reported as failed.
func TestChatCallerCancellationStillCancelsAcceptedWorkflow(t *testing.T) {
	ctx, cancelCaller := context.WithCancel(context.Background())
	defer cancelCaller()
	var (
		mu       sync.Mutex
		events   int
		streams  int
		cancels  int
		cancelCh = make(chan struct{})
		once     sync.Once
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		switch {
		case r.URL.Path == "/api/v1/chat":
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"workflowId":"wf-cleanup","sessionId":"s-1","queryId":"q-1"}`))
			return
		case r.URL.Path == "/api/v1/query-events":
			events++
			// The caller gives up while telemetry is in flight.
			cancelCaller()
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"telemetry down"}`))
			return
		case r.URL.Path == "/api/v1/chat/stream":
			streams++
		case strings.HasSuffix(r.URL.Path, "/cancel"):
			cancels++
			once.Do(func() { close(cancelCh) })
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"durationMs":120}`))
	}))
	defer srv.Close()

	cli, _ := identityTestClient(t, srv.URL)
	out, err := cli.submitChatAndCancel(ctx, teamTurnPayload(), "", TaskKeyScienceSpaceWeb, chatChannelBrainCloud)
	if err == nil {
		t.Fatalf("a caller-cancelled normal workflow must fail, got %+v", out)
	}
	select {
	case <-cancelCh:
	case <-time.After(3 * time.Second):
		t.Fatal("the accepted workflow's cancel request never reached the server")
	}
	if out == nil {
		t.Fatal("outcome missing although a workflow was accepted")
	}
	if out.QueryReported || out.StreamObserved {
		t.Fatalf("telemetry/stream must stay unconfirmed: %+v", out)
	}
	if !out.Cancelled || out.CancelStatus != http.StatusOK {
		t.Fatalf("cleanup cancel = cancelled:%v status:%d, want true/200", out.Cancelled, out.CancelStatus)
	}
	mu.Lock()
	gotEvents, gotStreams, gotCancels := events, streams, cancels
	mu.Unlock()
	if gotEvents != 1 || gotStreams != 0 || gotCancels != 1 {
		t.Fatalf("events/stream/cancel = %d/%d/%d, want 1/0/1", gotEvents, gotStreams, gotCancels)
	}
}

// TestDesktopTaskQueryEventFailureNotSuccess: the desktop task has no workflow stream, so
// an unreported run has no evidence that the platform credited it.
func TestDesktopTaskQueryEventFailureNotSuccess(t *testing.T) {
	var (
		mu       sync.Mutex
		events   int
		llmCalls int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		switch r.URL.Path {
		case "/models":
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"dspro-high","name":"DeepSeek-V4-Pro","api":"chat_completions","reasoning_effort":"high","presentation":{"visible":true,"default":true}}]}`))
			return
		case "/billing/preflight":
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"allowed":true}`))
			return
		case "/chat/completions":
			llmCalls++
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(": heartbeat\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			return
		case "/api/v1/query-events":
			events++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"telemetry down"}`))
			return
		default:
			mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
			return
		}
	}))
	defer srv.Close()

	cli, _ := identityTestClient(t, srv.URL)
	if _, err := cli.cfg.Update(func(c *config.Config) error {
		c.CancelAfterMs = 5
		return nil
	}); err != nil {
		t.Fatalf("config.Update: %v", err)
	}

	res := cli.runScienceSpaceClientTask(context.Background(), DailyTask{
		TaskKey: TaskKeyScienceSpaceClient, ActionKey: TaskKeyScienceSpaceClient, TitleZh: "科学空间客户端", Status: 0,
	})

	if res.Success {
		t.Fatalf("desktop task must not succeed without telemetry: %+v", res)
	}
	if res.QueryReported {
		t.Fatalf("queryReported = true although every attempt failed: %+v", res)
	}
	if !res.Cancelled {
		t.Fatalf("the desktop stream must be aborted after acceptance: %+v", res)
	}
	if !strings.Contains(res.Message, "上报失败") {
		t.Fatalf("message should name the telemetry failure, got %q", res.Message)
	}
	mu.Lock()
	gotEvents, gotLLM := events, llmCalls
	mu.Unlock()
	if gotLLM != 1 {
		t.Fatalf("desktop chat calls = %d, want 1", gotLLM)
	}
	if gotEvents != 3 {
		t.Fatalf("query-events attempts = %d, want 3", gotEvents)
	}
}

// TestClaimTaskUnconfirmedAfterRefresh: a code=0 claim the refreshed list does not reflect
// is not a confirmed claim, and nothing may be logged as a successful claim.
func TestClaimTaskUnconfirmedAfterRefresh(t *testing.T) {
	t.Run("list never advances", func(t *testing.T) {
		var (
			mu    sync.Mutex
			lists int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/plaza/tasks":
				mu.Lock()
				lists++
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{"taskDate": "2026-12-08", "list": []map[string]any{
						{"id": 1, "taskKey": TaskKeyScienceSpaceWeb, "titleZh": "科学空间 Web", "rewardAmount": 1000, "status": -1},
					}},
				})
			case "/api/plaza/tasks/claim":
				_, _ = w.Write([]byte(`{"code":0,"data":{"claimedCount":1}}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		cli, st := identityTestClient(t, srv.URL)
		res, err := cli.ClaimTask(context.Background(), TaskKeyScienceSpaceWeb, "manual")
		if err == nil {
			t.Fatalf("a claim the refreshed list does not reflect must fail, got %+v", res)
		}
		if res != nil {
			t.Fatalf("result = %+v, want nil on an unconfirmed claim", res)
		}
		ok, failed := countClaimLogs(st)
		if ok != 0 {
			t.Fatalf("successful claim_one logs = %d, want 0", ok)
		}
		if failed == 0 {
			t.Fatal("the unconfirmed claim must leave a failure log")
		}
		mu.Lock()
		gotLists := lists
		mu.Unlock()
		if gotLists < 2 {
			t.Fatalf("claim must re-read the list to confirm, got %d reads", gotLists)
		}
	})

	t.Run("refresh fails after the claim", func(t *testing.T) {
		var (
			mu    sync.Mutex
			lists int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/plaza/tasks":
				mu.Lock()
				lists++
				n := lists
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				if n > 1 {
					// The identity pre-check succeeded; every later read fails.
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(`{"code":500,"msg":"list down"}`))
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{"taskDate": "2026-12-08", "list": []map[string]any{
						{"id": 1, "taskKey": TaskKeyScienceSpaceWeb, "titleZh": "科学空间 Web", "rewardAmount": 1000, "status": -1},
					}},
				})
			case "/platform-gateway/v1/daily-task/list":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"code":500,"msg":"list down"}`))
			case "/api/plaza/tasks/claim":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"code":0,"data":{"claimedCount":1}}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		cli, st := identityTestClient(t, srv.URL)
		res, err := cli.ClaimTask(context.Background(), TaskKeyScienceSpaceWeb, "manual")
		if err == nil {
			t.Fatalf("a claim whose refresh fails must be reported as unconfirmed, got %+v", res)
		}
		if ok, _ := countClaimLogs(st); ok != 0 {
			t.Fatalf("successful claim_one logs = %d, want 0", ok)
		}
	})
}

// TestClaimAllTasksRequiresConfirmedStatuses: a bulk claim is confirmed only when the
// refreshed list leaves no entry unclaimed, and entries this service cannot run are still
// part of that confirmation because claim-all claims whatever the platform lists.
func TestClaimAllTasksRequiresConfirmedStatuses(t *testing.T) {
	for _, tc := range []struct {
		name    string
		app     int
		wantErr bool
	}{
		{name: "every entry claimed", app: 0},
		{name: "App entry still unclaimed", app: -1, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/plaza/tasks":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"code": 0,
						"data": map[string]any{"taskDate": "2026-12-08", "list": []map[string]any{
							{"id": 1, "taskKey": TaskKeyScienceSpaceWeb, "status": 0},
							{"id": 2, "taskKey": TaskKeyScienceSpaceClient, "status": 1},
							{"id": 3, "taskKey": TaskKeyLiteratureReading, "status": 0},
							{"id": 4, "taskKey": TaskKeyAcademicWriting, "status": 0},
							{"id": 5, "taskKey": "bohrium_science_space_app", "status": tc.app},
						}},
					})
				case "/api/plaza/tasks/claim":
					_, _ = w.Write([]byte(`{"code":0}`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			cli, st := identityTestClient(t, srv.URL)
			res, err := cli.ClaimAllTasks(context.Background(), "manual")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("a bulk claim still leaving an entry unclaimed must fail, got %+v", res)
				}
				if res != nil {
					t.Fatalf("result = %+v, want nil on an unconfirmed bulk claim", res)
				}
				if !strings.Contains(err.Error(), "bohrium_science_space_app") {
					t.Fatalf("error must name the outstanding entry, got %v", err)
				}
			} else if err != nil || res == nil || !res.Success {
				t.Fatalf("confirmed bulk claim = %+v, %v", res, err)
			}

			ok, failed := countClaimAllLogs(st)
			if tc.wantErr && (ok != 0 || failed != 1) {
				t.Fatalf("unconfirmed claim_all logs: success=%d failed=%d, want 0/1", ok, failed)
			}
			if !tc.wantErr && (ok != 1 || failed != 0) {
				t.Fatalf("confirmed claim_all logs: success=%d failed=%d, want 1/0", ok, failed)
			}
		})
	}
}

// TestTaskSelectionNormalisesKnownKeys drives the public single-task entry points with the
// case/space variants classification accepts, and proves the claim body still carries the
// platform's original key rather than a rewritten one.
func TestTaskSelectionNormalisesKnownKeys(t *testing.T) {
	const upstreamKey = " BOHRIUM_SCIENCE_SPACE_WEB "
	for _, requested := range []string{upstreamKey, " bOhRiUm_ScIeNcE_sPaCe_WeB ", TaskKeyScienceSpaceWeb} {
		t.Run(requested, func(t *testing.T) {
			var (
				mu        sync.Mutex
				claimed   bool
				claimBody map[string]any
				chats     int
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/plaza/tasks":
					mu.Lock()
					status := -1
					if claimed {
						status = 0
					}
					mu.Unlock()
					_ = json.NewEncoder(w).Encode(map[string]any{
						"code": 0,
						"data": map[string]any{"taskDate": "2026-12-08", "list": []map[string]any{
							{"id": 1, "taskKey": upstreamKey, "titleZh": "科学空间 Web", "status": status},
						}},
					})
				case "/api/plaza/tasks/claim":
					_ = json.NewDecoder(r.Body).Decode(&claimBody)
					mu.Lock()
					claimed = true
					mu.Unlock()
					_, _ = w.Write([]byte(`{"code":0}`))
				case "/api/v1/chat":
					mu.Lock()
					chats++
					mu.Unlock()
					_, _ = w.Write([]byte(`{"workflowId":"wf-selection","sessionId":"s-sel","queryId":"q-selection"}`))
				case "/api/v1/query-events":
					_, _ = w.Write([]byte(`{"ok":true}`))
				case "/api/v1/chat/stream":
					_, _ = w.Write([]byte("event: connected\ndata: {}\n\n"))
				case "/api/v1/chat/wf-selection/cancel":
					_, _ = w.Write([]byte(`{"durationMs":1}`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			cli, _ := identityTestClient(t, srv.URL)
			claim, err := cli.ClaimTask(context.Background(), requested, "manual")
			if err != nil || claim == nil || !claim.Success {
				t.Fatalf("ClaimTask(%q) = %+v, %v", requested, claim, err)
			}
			if got := asString(claimBody["taskKey"]); got != upstreamKey {
				t.Fatalf("claim taskKey = %q, want the platform's original key %q", got, upstreamKey)
			}

			result, err := cli.ExecuteSingleTask(context.Background(), requested, "manual")
			if err != nil || result == nil || !result.Success || result.Skipped {
				t.Fatalf("ExecuteSingleTask(%q) = %+v, %v", requested, result, err)
			}
			mu.Lock()
			gotChats := chats
			mu.Unlock()
			if gotChats != 1 {
				t.Fatalf("chat calls = %d, want exactly one", gotChats)
			}
		})
	}
}

// TestClaimTaskRejectsUnknownBeforeNetworkClaims: the single-task claim is gated by the
// same identity rule as execution, so an unknown or App task is never claimed.
func TestClaimTaskRejectsUnknownBeforeNetworkClaims(t *testing.T) {
	var (
		mu     sync.Mutex
		claims int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/plaza/tasks":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"taskDate": "2026-12-08", "list": []map[string]any{
					{"id": 9, "taskKey": "bohrium_science_space_app", "titleZh": "体验玻尔科学空间「App端」", "rewardAmount": 1000, "status": -1},
				}},
			})
		case "/api/plaza/tasks/claim":
			mu.Lock()
			claims++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli, st := identityTestClient(t, srv.URL)
	res, err := cli.ClaimTask(context.Background(), "bohrium_science_space_app", "manual")
	if err == nil {
		t.Fatalf("claiming a task with no verified protocol must fail, got %+v", res)
	}
	if res != nil {
		t.Fatalf("result = %+v, want nil", res)
	}
	mu.Lock()
	gotClaims := claims
	mu.Unlock()
	if gotClaims != 0 {
		t.Fatalf("claim endpoint calls = %d, want 0", gotClaims)
	}
	if ok, _ := countClaimLogs(st); ok != 0 {
		t.Fatalf("successful claim_one logs = %d, want 0", ok)
	}
}

// TestExecuteSingleTaskRejectsUnsupportedUnknownTaskWithoutClaim covers the entry point
// shared by the console button, the manual runner and the scheduler.
func TestExecuteSingleTaskRejectsUnsupportedUnknownTaskWithoutClaim(t *testing.T) {
	var (
		mu     sync.Mutex
		claims int
		chats  int
		events int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/plaza/tasks":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"taskDate": "2026-12-08", "list": []map[string]any{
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
			_, _ = w.Write([]byte(`{"workflowId":"wf-x"}`))
		case "/api/v1/query-events":
			mu.Lock()
			events++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli, _ := identityTestClient(t, srv.URL)
	res, err := cli.ExecuteSingleTask(context.Background(), "bohrium_science_space_app", "manual")
	if err != nil {
		t.Fatalf("ExecuteSingleTask: %v", err)
	}
	if res == nil || res.Success || !res.Skipped {
		t.Fatalf("unknown task result = %+v, want success=false skipped=true", res)
	}
	mu.Lock()
	gotClaims, gotChats, gotEvents := claims, chats, events
	mu.Unlock()
	if gotClaims != 0 || gotChats != 0 || gotEvents != 0 {
		t.Fatalf("an unsupported task must not be claimed/executed/reported, got %d/%d/%d", gotClaims, gotChats, gotEvents)
	}
}
