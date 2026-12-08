package bohrium

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"bohrium-club-auto/internal/chromehttp"
	"bohrium-club-auto/internal/prompts"
	"bohrium-club-auto/internal/store"
)

func findDailyTask(list *DailyTasksResponse, taskKey string) (DailyTask, bool) {
	if list == nil {
		return DailyTask{}, false
	}
	for _, t := range list.Tasks {
		if t.TaskKey == taskKey || t.ActionKey == taskKey {
			return t, true
		}
	}
	return DailyTask{}, false
}

func (c *Client) executeClassifiedTask(ctx context.Context, task DailyTask, trigger string) TaskExecutionResult {
	start := time.Now()
	var res TaskExecutionResult
	switch task.ActionKey {
	case TaskKeyScienceSpaceWeb:
		res = c.runScienceSpaceWebTask(ctx, task)
	case TaskKeyScienceSpaceClient:
		res = c.runScienceSpaceClientTask(ctx, task)
	case TaskKeyLiteratureReading:
		res = c.runLiteratureReadingTask(ctx, task)
	case TaskKeyAcademicWriting:
		res = c.runAcademicWritingTask(ctx, task)
	default:
		res = TaskExecutionResult{
			TaskKey:   task.TaskKey,
			ActionKey: task.ActionKey,
			TaskTitle: task.TitleZh,
			Success:   false,
			Skipped:   true,
			Message:   "不支持的任务类型: " + task.ActionKey,
		}
	}
	res.DurationMs = time.Since(start).Milliseconds()

	logMeta := map[string]any{
		"actionKey":     res.ActionKey,
		"workflowId":    res.WorkflowID,
		"queryId":       res.QueryID,
		"paperId":       res.PaperID,
		"paperSource":   res.PaperSource,
		"queryReported": res.QueryReported,
		"cancelled":     res.Cancelled,
		"cancelStatus":  res.CancelStatus,
		"cancelNote":    res.CancelNote,
		"promptPreview": res.PromptPreview,
	}
	for k, v := range res.Meta {
		logMeta[k] = v
	}
	_ = c.store.AppendLog(store.RunLog{
		Trigger:    trigger,
		Action:     "task_run",
		TaskKey:    task.TaskKey,
		TaskTitle:  nonEmpty(task.TitleZh, task.ActionKey),
		Success:    res.Success,
		Skipped:    res.Skipped,
		DurationMs: res.DurationMs,
		Message:    res.Message,
		Meta:       logMeta,
	})
	return res
}

// Task 1: 体验玻尔科学空间「Web端」
func (c *Client) runScienceSpaceWebTask(ctx context.Context, task DailyTask) TaskExecutionResult {
	res := TaskExecutionResult{
		TaskKey:   task.TaskKey,
		ActionKey: TaskKeyScienceSpaceWeb,
		TaskTitle: nonEmpty(task.TitleZh, "体验玻尔科学空间「Web端」"),
	}
	promptText, err := prompts.RandomScienceSpacePrompt()
	if err != nil {
		res.Message = "加载科学空间提问语料失败: " + err.Error()
		return res
	}
	res.PromptPreview = truncateText(promptText, 72)

	queryID := newUUIDv4()
	payload := map[string]any{
		"text": promptText,
		"target": map[string]any{
			"kind":   "team",
			"teamId": DefaultSciSpaceTeamID,
		},
		"queryId":             queryID,
		"invocationRequestId": newUUIDv4(),
		"clientTimeZone":      "Asia/Shanghai",
	}

	chatOut, err := c.submitChatAndCancel(ctx, payload, "", TaskKeyScienceSpaceWeb, queryID, chatChannelBrainCloud)
	if err != nil {
		res.Message = "科学空间 Web 提问失败: " + err.Error()
		applyChatOutcome(&res, chatOut)
		return res
	}
	applyChatOutcome(&res, chatOut)
	res.Success = !chatOut.CancelFailed
	if !res.Success {
		res.Message = fmt.Sprintf("科学空间 Web 工作流未能终止（workflow=%s, status=%d, note=%s）",
			nonEmpty(res.WorkflowID, "n/a"), res.CancelStatus, res.CancelNote)
		return res
	}
	res.Message = fmt.Sprintf("科学空间 Web 提问已提交并立即终止（workflow=%s, reported=%v, cancelled=%v）",
		nonEmpty(res.WorkflowID, "n/a"), res.QueryReported, res.Cancelled)
	return res
}

// Task 4: 体验玻尔「学术写作」
func (c *Client) runAcademicWritingTask(ctx context.Context, task DailyTask) TaskExecutionResult {
	res := TaskExecutionResult{
		TaskKey:   task.TaskKey,
		ActionKey: TaskKeyAcademicWriting,
		TaskTitle: nonEmpty(task.TitleZh, "体验玻尔「学术写作」"),
	}
	promptText, err := prompts.RandomAcademicWritingPrompt()
	if err != nil {
		res.Message = "加载学术写作语料失败: " + err.Error()
		return res
	}
	res.PromptPreview = truncateText(promptText, 72)

	queryID := newUUIDv4()
	payload := map[string]any{
		"text": promptText,
		"target": map[string]any{
			"kind":   "team",
			"teamId": DefaultSciSpaceTeamID,
		},
		"queryId":             queryID,
		"invocationRequestId": newUUIDv4(),
		"clientTimeZone":      "Asia/Shanghai",
	}

	chatOut, err := c.submitChatAndCancel(ctx, payload, "academic-writing", TaskKeyAcademicWriting, queryID, chatChannelBrainCloud)
	if err != nil {
		res.Message = "学术写作提问失败: " + err.Error()
		applyChatOutcome(&res, chatOut)
		return res
	}
	applyChatOutcome(&res, chatOut)
	res.Success = !chatOut.CancelFailed
	if !res.Success {
		res.Message = fmt.Sprintf("学术写作工作流未能终止（workflow=%s, status=%d, note=%s）",
			nonEmpty(res.WorkflowID, "n/a"), res.CancelStatus, res.CancelNote)
		return res
	}
	res.Message = fmt.Sprintf("学术写作提问已提交并立即终止（workflow=%s, reported=%v, cancelled=%v）",
		nonEmpty(res.WorkflowID, "n/a"), res.QueryReported, res.Cancelled)
	return res
}

// Task 3: 体验玻尔「文献阅读」 — pick random PDF from 100-paper catalog, upload to Reader, ask, and immediately cancel.
func (c *Client) runLiteratureReadingTask(ctx context.Context, task DailyTask) TaskExecutionResult {
	res := TaskExecutionResult{
		TaskKey:   task.TaskKey,
		ActionKey: TaskKeyLiteratureReading,
		TaskTitle: nonEmpty(task.TitleZh, "体验玻尔「文献阅读」"),
	}
	pdf, err := c.AcquireRandomPaperPDF(ctx)
	if err != nil {
		res.Message = "获取随机文献 PDF 失败: " + err.Error()
		return res
	}
	res.PaperID = pdf.PaperID
	res.PaperTitle = truncateText(pdf.Title, 80)
	res.PaperSource = pdf.Source

	promptText, err := prompts.RandomLiteratureReadingPrompt()
	if err != nil {
		res.Message = "加载文献阅读提问语料失败: " + err.Error()
		return res
	}
	res.PromptPreview = truncateText(promptText, 72)

	// Step 1: Upload PDF into Literature Sage Reader folder -> userResourceId.
	userResourceID, err := c.uploadReaderPDF(ctx, pdf.Filename, pdf.Data)
	if err != nil {
		res.Message = fmt.Sprintf("上传文献 PDF (%s) 失败: %v", pdf.Filename, err)
		return res
	}

	// Step 2: Register knowledge_base resource in SciX Reader -> readerEntryId.
	entryID, sourceRev, err := c.registerReaderEntry(ctx, userResourceID)
	if err != nil {
		res.Message = fmt.Sprintf("登记文献阅读条目失败 (resource=%s): %v", userResourceID, err)
		return res
	}

	// Step 3: Trigger document preparation/upgrade (POST .../document) and wait until kind=="ready".
	if err := c.waitForReaderDocumentReady(ctx, entryID, sourceRev); err != nil {
		res.Message = fmt.Sprintf("等待文献解析就绪失败 (entry=%s): %v", entryID, err)
		return res
	}

	// Step 4: submit the reading question bound to the prepared reader entry, then
	// immediately cancel the workflow and report query-events.
	//
	// The body carries `readerEntryId`, which is the handle registerReaderEntry just
	// returned and whose document preparation was waited on above. That shape is the
	// only one this task has ever had accepted upstream: every recorded success
	// (2026-11-25 11:01, 2026-11-26 05:47 and 11:24, and the same shape on the sibling
	// account) posted exactly these five fields to sb-cloud.dp.tech and received a
	// workflowId. The 2026-12-07 attempt replaced it with `agentId: "multi_turn"` plus
	// a top-level `knowledge` scope, and every run since — 2026-12-08 10:30 and 11:00 —
	// has been rejected with `HTTP 400 unknown agentId: multi_turn` on both chat hosts,
	// before any workflow existed. Binding the turn by entry id therefore stays, and the
	// agent identity is not guessed at all.
	queryID := newUUIDv4()
	payload := map[string]any{
		"text":                promptText,
		"readerEntryId":       entryID,
		"queryId":             queryID,
		"invocationRequestId": newUUIDv4(),
		"clientTimeZone":      "Asia/Shanghai",
	}
	chatOut, err := c.submitChatAndCancel(ctx, payload, "agent/chat-with-paper", TaskKeyLiteratureReading, queryID, chatChannelBrainCloud)
	if err != nil {
		res.Message = fmt.Sprintf("文献阅读提问失败 (entry=%s): %v", entryID, err)
		applyChatOutcome(&res, chatOut)
		return res
	}
	applyChatOutcome(&res, chatOut)
	res.Success = !chatOut.CancelFailed
	if !res.Success {
		res.Message = fmt.Sprintf("文献阅读工作流未能终止 (entry=%s, workflow=%s, status=%d, note=%s)",
			entryID, nonEmpty(res.WorkflowID, "n/a"), res.CancelStatus, res.CancelNote)
		return res
	}
	res.Message = fmt.Sprintf("文献《%s》已上传并提问后立即终止（entry=%s, workflow=%s, reported=%v, cancelled=%v）",
		truncateText(pdf.Title, 32), entryID, nonEmpty(res.WorkflowID, "n/a"), res.QueryReported, res.Cancelled)
	return res
}

type chatOutcome struct {
	QueryID       string
	WorkflowID    string
	SessionID     string
	QueryReported bool
	Cancelled     bool
	CancelStatus  int
	CancelNote    string
	CancelFailed  bool
}

func applyChatOutcome(dst *TaskExecutionResult, out *chatOutcome) {
	if out == nil {
		return
	}
	dst.QueryID = out.QueryID
	dst.WorkflowID = out.WorkflowID
	dst.SessionID = out.SessionID
	dst.QueryReported = out.QueryReported
	dst.Cancelled = out.Cancelled
	dst.CancelStatus = out.CancelStatus
	dst.CancelNote = out.CancelNote
}

// chatChannel states which backend family a chat payload belongs to and therefore
// which host is tried first. SciMaster team targets belong to brain-cloud
// (sb-cloud.dp.tech). The literature-reading turn belongs there as well: the body
// binds the prepared `readerEntryId`, and every recorded success of task 03 posted that
// shape to sb-cloud.dp.tech.
//
// chatChannelAgent (agent.bohrium.com) is kept only for the transport-level path that
// agent widgets use, where the request carries a real agent identity plus the shrimp
// surface headers. It is not the task-03 route: the 2026-12-07 attempt sent
// `agentId: "multi_turn"` to both families and was answered with HTTP 400
// `unknown agentId: multi_turn` before any workflow existed. Choosing a channel never
// makes a payload acceptable; the channel only says which host answers it.
type chatChannel int

const (
	// chatChannelAgent is the shrimp agent service hosting agentId turns.
	chatChannelAgent chatChannel = iota
	// chatChannelBrainCloud is the SciMaster team-target and reader-entry service.
	chatChannelBrainCloud
)

// chatCandidate is one chat host with the headers its family requires.
type chatCandidate struct {
	base    string
	headers map[string]string
}

// chatCandidates lists the chat hosts to try, in order, for a channel. A 404 or a
// 5xx/network failure moves to the next candidate; any other status is the host's
// answer and is returned as-is. The order states which family owns the payload, not
// which identity upstream accepts, so the fallback is not a fix for a rejected body:
// an HTTP 400 still fails the task on the first host that answered. The shrimp channel
// carries x-shrimp-client-surface and Idempotency-Key because the page's agent-widget
// transport sends them, while brain-cloud rejects them (the page strips both before
// posting to sb-cloud), so the brain-cloud payload — team targets and reader-entry
// turns alike — is sent without either header.
func (c *Client) chatCandidates(token, refererPath string, channel chatChannel) []chatCandidate {
	base := c.sbCloudHeaders(token, refererPath)
	if channel == chatChannelAgent {
		shrimp := c.sbCloudHeaders(token, refererPath)
		shrimp[ShrimpClientSurfaceHeader] = ShrimpClientSurfaceValue
		shrimp["Idempotency-Key"] = newUUIDv4()
		return []chatCandidate{
			{base: c.endpoints.AgentBase, headers: shrimp},
			{base: c.endpoints.SBCloudBase, headers: base},
		}
	}
	return []chatCandidate{
		{base: c.endpoints.SBCloudBase, headers: base},
		{base: c.endpoints.AgentBase, headers: base},
	}
}

// submitChatAndCancel sends a real chat turn on the channel that owns the payload,
// reports the query event for the matching daily task_key, and immediately cancels
// the running workflow.
func (c *Client) submitChatAndCancel(ctx context.Context, payload map[string]any, refererPath, taskKey, reqQueryID string, channel chatChannel) (*chatOutcome, error) {
	auth := c.store.GetAuth()
	chatPath := "/api/v1/chat?historyCapabilities=" + url.QueryEscape(HistoryCapabilitiesValue)

	candidates := c.chatCandidates(auth.Token, refererPath, channel)
	var (
		chatBase   string
		headers    map[string]string
		resp       *chromehttp.Response
		lastErr    error
		lastStatus int
	)
	for _, cand := range candidates {
		candidateResp, candidateErr := c.http.DoJSON(ctx, http.MethodPost, cand.base+chatPath, payload, cand.headers)
		lastErr, lastStatus = candidateErr, 0
		if candidateResp != nil {
			lastStatus = candidateResp.StatusCode
		}
		if candidateErr != nil {
			continue
		}
		// A host that does not route the endpoint, or that failed on its own side,
		// is not answering about this payload, so the next family may be tried.
		if candidateResp.StatusCode == http.StatusNotFound || candidateResp.StatusCode >= 500 {
			continue
		}
		// Any other status is this host's answer about this payload. A 4xx such as
		// 400 `unknown agentId` must surface as a failure instead of being retried on
		// the other family: both families reject this identifier today, so a retry
		// would only hide the unresolved contract behind a second failure.
		chatBase, headers, resp = cand.base, cand.headers, candidateResp
		break
	}
	if chatBase == "" {
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, fmt.Errorf("chat API 在所有候选后端上均不可用（最后状态 %d）", lastStatus)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("HTTP 401 登录失效")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("chat API HTTP %d: %s", resp.StatusCode, truncateText(string(resp.Body), 220))
	}

	var parsed map[string]any
	_ = json.Unmarshal(resp.Body, &parsed)
	workflowID := firstStringField(parsed, "workflowId", "workflow_id")
	sessionID := firstStringField(parsed, "sessionId", "session_id")
	queryID := firstStringField(parsed, "queryId", "query_id")
	if queryID == "" {
		if workflowID != "" {
			queryID = workflowID
		} else {
			queryID = reqQueryID
		}
	}

	// Report official query-events telemetry (identical to frontend noteWidgetChatResponse -> reportUserQuery).
	reported := c.reportQueryEvent(ctx, auth, queryID, taskKey)

	// Observe the workflow the way the web client does: an accepted submit is followed by
	// opening its SSE stream, and only then is the turn cancelled. Cancelling a workflow
	// nobody observed start races the server and can leave it running.
	if workflowID != "" {
		if err := c.openChatStream(ctx, chatBase, workflowID, headers); err != nil {
			return &chatOutcome{
				QueryID:       queryID,
				WorkflowID:    workflowID,
				SessionID:     sessionID,
				QueryReported: reported,
				CancelNote:    "stream_failed: " + err.Error(),
				CancelFailed:  true,
			}, err
		}
	}

	// Wait brief configured interval (default 450ms) and immediately cancel the workflow to save tokens/photons!
	cancelDelay := c.cfg.Get().CancelAfterMs
	if cancelDelay > 0 {
		select {
		case <-ctx.Done():
		case <-time.After(time.Duration(cancelDelay) * time.Millisecond):
		}
	}

	out := &chatOutcome{
		QueryID:       queryID,
		WorkflowID:    workflowID,
		SessionID:     sessionID,
		QueryReported: reported,
	}
	if workflowID != "" {
		status, note, cancelled := c.cancelChatWorkflow(ctx, chatBase, workflowID, headers)
		out.CancelStatus = status
		out.CancelNote = note
		out.Cancelled = cancelled
		// A cancel the server rejected means the turn keeps running and spending photons,
		// so the task must not report success.
		out.CancelFailed = !cancelled
	}
	return out, nil
}

// openChatStream opens the accepted workflow's SSE stream and reads just enough to
// observe the run, then closes it. The web client always makes this call after a
// successful submit; it is what advances the workflow.
func (c *Client) openChatStream(ctx context.Context, chatBase, workflowID string, headers map[string]string) error {
	streamURL := fmt.Sprintf("%s/api/v1/chat/stream?workflowId=%s", chatBase, url.QueryEscape(workflowID))
	const maxAttempts = 2
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, streamURL, nil)
		if err != nil {
			return err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Del("Content-Type")
		resp, err := c.http.DoStream(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			lastErr = fmt.Errorf("chat stream failed: %w", err)
		} else {
			switch {
			case resp.StatusCode >= 200 && resp.StatusCode < 300:
				// Read one bounded chunk so the server registers the subscription, then
				// drop the stream: this task cancels the turn immediately afterwards. A
				// single Read returns as soon as any bytes arrive, whereas draining to a
				// fixed size would block on a stream the server keeps open.
				_, _ = resp.Body.Read(make([]byte, 1024))
				_ = resp.Body.Close()
				return nil
			case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
				_ = resp.Body.Close()
				return fmt.Errorf("chat stream HTTP %d", resp.StatusCode)
			case resp.StatusCode == http.StatusNotFound:
				_ = resp.Body.Close()
				return fmt.Errorf("chat stream HTTP 404: workflow not found")
			default:
				body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
				_ = resp.Body.Close()
				lastErr = fmt.Errorf("chat stream HTTP %d: %s", resp.StatusCode, truncateText(string(body), 180))
			}
		}
		if attempt < maxAttempts-1 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(300 * time.Millisecond):
			}
		}
	}
	return lastErr
}

// cancelChatWorkflow cancels an accepted workflow and reports the observed status.
// A 404 means the workflow already reached a terminal state, which is success from
// this task's point of view: there is nothing left to cancel.
func (c *Client) cancelChatWorkflow(ctx context.Context, chatBase, workflowID string, headers map[string]string) (int, string, bool) {
	cancelURL := fmt.Sprintf("%s/api/v1/chat/%s/cancel", chatBase, url.PathEscape(workflowID))
	const maxAttempts = 2
	status := 0
	note := ""
	for attempt := 0; attempt < maxAttempts; attempt++ {
		resp, err := c.http.DoJSON(ctx, http.MethodPost, cancelURL, map[string]any{
			"source": "api_request",
		}, headers)
		if err == nil {
			status = resp.StatusCode
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return status, "", true
			}
			if resp.StatusCode == http.StatusNotFound {
				return status, "already_terminal", true
			}
			note = truncateText(string(resp.Body), 180)
		} else {
			note = err.Error()
		}
		if attempt < maxAttempts-1 {
			select {
			case <-ctx.Done():
				return status, "cancelled by caller", false
			case <-time.After(300 * time.Millisecond):
			}
		}
	}
	if note == "" {
		note = "cancel rejected"
	}
	return status, note, false
}

func (c *Client) reportQueryEvent(ctx context.Context, auth store.AuthState, queryID, taskKey string) bool {
	if queryID == "" || taskKey == "" {
		return false
	}
	userID := auth.UserID
	orgID := auth.OrgID
	if userID == 0 {
		if claims, err := ParseJWTClaims(auth.Token); err == nil {
			userID = claims.UserID
			orgID = claims.OrgID
		}
	}
	eventKey := fmt.Sprintf("%d:%d:%s", userID, orgID, queryID)
	payload := map[string]any{
		"userId":    userID,
		"orgId":     orgID,
		"queryId":   queryID,
		"queryTime": time.Now().Unix(),
		"eventKey":  eventKey,
		"task_key":  taskKey,
	}
	for attempt := 1; attempt <= 3; attempt++ {
		resp, err := c.http.DoJSON(ctx, http.MethodPost, c.endpoints.SBCloudBase+"/api/v1/query-events", payload, c.sbCloudHeaders(auth.Token, ""))
		if err == nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return true
		}
		if attempt < 3 {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
	return false
}

func firstStringField(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			switch x := v.(type) {
			case string:
				if strings.TrimSpace(x) != "" {
					return strings.TrimSpace(x)
				}
			case float64:
				if x != 0 {
					return strconv.FormatInt(int64(x), 10)
				}
			}
		}
	}
	return ""
}
