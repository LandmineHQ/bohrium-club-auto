package bohrium

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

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

	chatOut, err := c.submitChatAndCancel(ctx, payload, "", TaskKeyScienceSpaceWeb, queryID)
	if err != nil {
		res.Message = "科学空间 Web 提问失败: " + err.Error()
		return res
	}
	applyChatOutcome(&res, chatOut)
	res.Success = true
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

	chatOut, err := c.submitChatAndCancel(ctx, payload, "academic-writing", TaskKeyAcademicWriting, queryID)
	if err != nil {
		res.Message = "学术写作提问失败: " + err.Error()
		return res
	}
	applyChatOutcome(&res, chatOut)
	res.Success = true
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

	// Step 4: Submit PDF reading question & immediately cancel workflow + report query-events.
	queryID := newUUIDv4()
	payload := map[string]any{
		"text":                promptText,
		"readerEntryId":       entryID,
		"queryId":             queryID,
		"invocationRequestId": newUUIDv4(),
		"clientTimeZone":      "Asia/Shanghai",
	}
	chatOut, err := c.submitChatAndCancel(ctx, payload, "agent/chat-with-paper", TaskKeyLiteratureReading, queryID)
	if err != nil {
		res.Message = fmt.Sprintf("文献阅读提问失败 (entry=%s): %v", entryID, err)
		return res
	}
	applyChatOutcome(&res, chatOut)
	res.Success = true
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
}

func applyChatOutcome(dst *TaskExecutionResult, out *chatOutcome) {
	dst.QueryID = out.QueryID
	dst.WorkflowID = out.WorkflowID
	dst.SessionID = out.SessionID
	dst.QueryReported = out.QueryReported
	dst.Cancelled = out.Cancelled
}

// submitChatAndCancel sends a real chat turn to sb-cloud.dp.tech (with agent.bohrium.com fallback),
// reports the query event for the matching daily task_key, and immediately cancels the running workflow.
func (c *Client) submitChatAndCancel(ctx context.Context, payload map[string]any, refererPath, taskKey, reqQueryID string) (*chatOutcome, error) {
	auth := c.store.GetAuth()
	chatPath := "/api/v1/chat?historyCapabilities=" + url.QueryEscape(HistoryCapabilitiesValue)

	chatBase := c.endpoints.SBCloudBase
	headers := c.sbCloudHeaders(auth.Token, refererPath)
	resp, err := c.http.DoJSON(ctx, http.MethodPost, chatBase+chatPath, payload, headers)

	// Fallback to agent.bohrium.com if sb-cloud is unavailable (5xx/network).
	if err != nil || resp.StatusCode == http.StatusNotFound || resp.StatusCode >= 500 {
		shrimpHeaders := c.sbCloudHeaders(auth.Token, refererPath)
		shrimpHeaders[ShrimpClientSurfaceHeader] = ShrimpClientSurfaceValue
		shrimpHeaders["Idempotency-Key"] = newUUIDv4()
		fbResp, fbErr := c.http.DoJSON(ctx, http.MethodPost, c.endpoints.AgentBase+chatPath, payload, shrimpHeaders)
		if fbErr == nil && fbResp.StatusCode < 500 {
			chatBase = c.endpoints.AgentBase
			headers = shrimpHeaders
			resp = fbResp
			err = nil
		}
	}
	if err != nil {
		return nil, err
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

	// Wait brief configured interval (default 450ms) and immediately cancel the workflow to save tokens/photons!
	cancelDelay := c.cfg.Get().CancelAfterMs
	if cancelDelay > 0 {
		select {
		case <-ctx.Done():
		case <-time.After(time.Duration(cancelDelay) * time.Millisecond):
		}
	}

	cancelled := false
	if workflowID != "" {
		cancelURL := fmt.Sprintf("%s/api/v1/chat/%s/cancel", chatBase, url.PathEscape(workflowID))
		cancelResp, cancelErr := c.http.DoJSON(ctx, http.MethodPost, cancelURL, map[string]any{
			"source": "api_request",
		}, headers)
		if cancelErr == nil && cancelResp.StatusCode >= 200 && cancelResp.StatusCode < 300 {
			cancelled = true
		}
	}

	return &chatOutcome{
		QueryID:       queryID,
		WorkflowID:    workflowID,
		SessionID:     sessionID,
		QueryReported: reported,
		Cancelled:     cancelled,
	}, nil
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
