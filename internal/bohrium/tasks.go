package bohrium

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"bohrium-club-auto/internal/store"
)

// DailyTask represents one Bohrium Plaza daily task enriched with local execution metadata.
type DailyTask struct {
	ID                   int64  `json:"id"`
	TaskKey              string `json:"taskKey"`
	Publisher            string `json:"publisher"`
	TitleZh              string `json:"titleZh"`
	TitleEn              string `json:"titleEn"`
	DescriptionZh        string `json:"descriptionZh"`
	RewardAmount         int64  `json:"rewardAmount"`
	CreditedRewardAmount int64  `json:"creditedRewardAmount"`
	Status               int    `json:"status"` // -1 unclaimed, 0 claimed/pending, 1 completed
	StatusLabel          string `json:"statusLabel"`
	StartAt              string `json:"startAt,omitempty"`
	EndAt                string `json:"endAt,omitempty"`
	CompletedAt          string `json:"completedAt,omitempty"`

	// Enriched automation metadata
	ActionKey  string `json:"actionKey"`
	Executable bool   `json:"executable"`
	Skipped    bool   `json:"skipped"`
	SkipReason string `json:"skipReason,omitempty"`
	TargetURL  string `json:"targetUrl,omitempty"`
}

// DailyTasksResponse is returned by ListDailyTasks.
type DailyTasksResponse struct {
	TaskDate        string      `json:"taskDate"`
	Tasks           []DailyTask `json:"tasks"`
	TotalCount      int         `json:"totalCount"`
	UnclaimedCount  int         `json:"unclaimedCount"`
	PendingWebCount int         `json:"pendingWebCount"`
	CompletedCount  int         `json:"completedCount"`
	SkippedCount    int         `json:"skippedCount"`
	EarnedPhotons   int64       `json:"earnedPhotons"`
	PossiblePhotons int64       `json:"possiblePhotons"`
	FetchedAt       time.Time   `json:"fetchedAt"`
}

// ClaimResult summarizes a claim-all or claim-one API call.
type ClaimResult struct {
	Success    bool                `json:"success"`
	ClaimedKey string              `json:"claimedKey,omitempty"`
	Message    string              `json:"message"`
	Tasks      *DailyTasksResponse `json:"tasks,omitempty"`
}

// ListDailyTasks fetches the 4 daily tasks from club.bohrium.com (with platform-gateway fallback).
func (c *Client) ListDailyTasks(ctx context.Context) (*DailyTasksResponse, error) {
	auth := c.store.GetAuth()
	if auth.Token == "" {
		return nil, fmt.Errorf("请先登录 Bohrium 账号")
	}

	resp, err := c.http.DoJSON(ctx, http.MethodGet, c.endpoints.ClubBase+"/api/plaza/tasks", nil, c.clubHeaders(auth.Token))
	if err != nil || resp.StatusCode != http.StatusOK {
		// Fallback directly to www.bohrium.com platform-gateway daily-task/list
		fbResp, fbErr := c.http.DoJSON(ctx, http.MethodPost, c.endpoints.WWWBase+"/platform-gateway/v1/daily-task/list", map[string]any{
			"publisher": PublisherCommunity,
		}, c.wwwHeaders(auth.Token, ""))
		if fbErr != nil {
			if err != nil {
				return nil, fmt.Errorf("获取每日任务失败: %w", err)
			}
			return nil, fmt.Errorf("获取每日任务 HTTP %d: %s", resp.StatusCode, truncateText(string(resp.Body), 200))
		}
		resp = fbResp
	}

	if resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("登录已失效（HTTP 401），请重新扫码或更新 brmToken")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("获取每日任务失败 HTTP %d: %s", resp.StatusCode, truncateText(string(resp.Body), 200))
	}

	var env struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			TaskDate string      `json:"taskDate"`
			List     []DailyTask `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(resp.Body, &env); err != nil {
		return nil, fmt.Errorf("解析每日任务列表失败: %w", err)
	}
	if env.Code != 0 {
		return nil, fmt.Errorf("每日任务接口返回错误 code=%d: %s", env.Code, env.Msg)
	}

	out := &DailyTasksResponse{
		TaskDate:  env.Data.TaskDate,
		Tasks:     make([]DailyTask, 0, len(env.Data.List)),
		FetchedAt: time.Now().UTC(),
	}
	for _, t := range env.Data.List {
		enriched := classifyTask(t)
		out.Tasks = append(out.Tasks, enriched)
		out.TotalCount++
		if enriched.Skipped {
			out.SkippedCount++
		} else {
			out.PossiblePhotons += enriched.RewardAmount
		}
		switch enriched.Status {
		case -1:
			out.UnclaimedCount++
		case 0:
			if !enriched.Skipped {
				out.PendingWebCount++
			}
		case 1:
			out.CompletedCount++
			if enriched.CreditedRewardAmount > 0 {
				out.EarnedPhotons += enriched.CreditedRewardAmount
			} else {
				out.EarnedPhotons += enriched.RewardAmount
			}
		}
	}
	return out, nil
}

// ClaimAllTasks invokes POST /api/plaza/tasks/claim to claim all daily tasks in one click.
func (c *Client) ClaimAllTasks(ctx context.Context, trigger string) (*ClaimResult, error) {
	return c.claimTasks(ctx, "", trigger)
}

// ClaimTask invokes POST /api/plaza/tasks/claim for a single taskKey.
//
// A single-task claim is gated on the same identity check as execution: claiming is what
// turns an unclaimed plaza entry into a pending task, and the console only offers it for a
// task this service can actually run. ClaimAllTasks deliberately keeps claiming whatever
// the platform lists, because that call has no task identity to verify.
func (c *Client) ClaimTask(ctx context.Context, taskKey, trigger string) (*ClaimResult, error) {
	key := strings.TrimSpace(taskKey)
	list, err := c.ListDailyTasks(ctx)
	if err != nil {
		return nil, fmt.Errorf("领取前校验任务身份失败: %w", err)
	}
	task, ok := findDailyTask(list, key)
	if !ok {
		return nil, fmt.Errorf("当前每日任务列表中未找到任务 %s，拒绝领取", nonEmpty(key, "(空)"))
	}
	if !taskActionMatches(task) {
		return nil, fmt.Errorf("任务 %s 没有已验证的执行协议，拒绝领取（不会使用其他任务的请求结构或遥测 task_key）", nonEmpty(task.TaskKey, "(空)"))
	}
	return c.claimTasks(ctx, task.TaskKey, trigger)
}

func (c *Client) claimTasks(ctx context.Context, taskKey, trigger string) (*ClaimResult, error) {
	start := time.Now()
	auth := c.store.GetAuth()
	if auth.Token == "" {
		return nil, fmt.Errorf("请先登录 Bohrium 账号")
	}

	payload := map[string]any{
		"publisher": PublisherCommunity,
	}
	action := "claim_all"
	if taskKey != "" {
		payload["taskKey"] = taskKey
		action = "claim_one"
	}

	resp, err := c.http.DoJSON(ctx, http.MethodPost, c.endpoints.ClubBase+"/api/plaza/tasks/claim", payload, c.clubHeaders(auth.Token))
	if err != nil {
		return nil, fmt.Errorf("领取任务请求失败: %w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("登录已失效（HTTP 401），请重新登录")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("领取任务失败 HTTP %d: %s", resp.StatusCode, truncateText(string(resp.Body), 200))
	}

	var parsed map[string]any
	if err := json.Unmarshal(resp.Body, &parsed); err != nil {
		_ = c.store.AppendLog(store.RunLog{
			Trigger:    trigger,
			Action:     action,
			TaskKey:    taskKey,
			Success:    false,
			DurationMs: time.Since(start).Milliseconds(),
			Message:    "领取任务响应无法解析: " + err.Error(),
		})
		return nil, fmt.Errorf("领取任务响应无法解析: %w", err)
	}
	if code := int(asInt64(parsed["code"])); code != 0 {
		msg := asString(parsed["msg"])
		if msg == "" {
			msg = asString(parsed["error"])
		}
		_ = c.store.AppendLog(store.RunLog{
			Trigger:    trigger,
			Action:     action,
			TaskKey:    taskKey,
			Success:    false,
			DurationMs: time.Since(start).Milliseconds(),
			Message:    fmt.Sprintf("领取任务失败 (code=%d): %s", code, msg),
		})
		return nil, fmt.Errorf("领取任务失败 (code=%d): %s", code, msg)
	}

	// A 2xx code=0 only says the claim request was accepted. The task is confirmed as
	// claimed only when the refreshed list reports it as executable, so a claim that the
	// platform did not apply cannot be logged as success.
	refreshed, refreshErr := c.ListDailyTasks(ctx)
	if refreshErr != nil {
		msg := fmt.Sprintf("领取请求已受理，但刷新任务状态失败，无法确认领取结果: %v", refreshErr)
		_ = c.store.AppendLog(store.RunLog{
			Trigger:    trigger,
			Action:     action,
			TaskKey:    taskKey,
			Success:    false,
			DurationMs: time.Since(start).Milliseconds(),
			Message:    msg,
		})
		return nil, fmt.Errorf("%s", msg)
	}
	// A single claim is confirmed by its own key; a bulk claim claims whatever the platform
	// lists, so it is confirmed only when no listed entry is still unclaimed.
	unconfirmed := unclaimedTaskKeys(refreshed)
	if taskKey != "" {
		unconfirmed = nil
		if !taskClaimed(refreshed, taskKey) {
			unconfirmed = []string{taskKey}
		}
	}
	if len(unconfirmed) > 0 {
		msg := fmt.Sprintf("领取请求已受理，但任务 %s 未进入已领取状态，未确认领取", strings.Join(unconfirmed, "、"))
		_ = c.store.AppendLog(store.RunLog{
			Trigger:    trigger,
			Action:     action,
			TaskKey:    taskKey,
			Success:    false,
			DurationMs: time.Since(start).Milliseconds(),
			Message:    msg,
		})
		return nil, fmt.Errorf("%s", msg)
	}

	msg := "已一键领取全部每日任务"
	if taskKey != "" {
		msg = fmt.Sprintf("已领取任务 %s", taskKey)
	}
	_ = c.store.AppendLog(store.RunLog{
		Trigger:    trigger,
		Action:     action,
		TaskKey:    taskKey,
		Success:    true,
		DurationMs: time.Since(start).Milliseconds(),
		Message:    msg,
	})
	return &ClaimResult{
		Success:    true,
		ClaimedKey: taskKey,
		Message:    msg,
		Tasks:      refreshed,
	}, nil
}

// taskClaimed reports whether the refreshed list shows taskKey as claimed (status 0)
// or already completed (status 1). Status -1 means the platform still considers it
// unclaimed, whatever the claim call returned.
func taskClaimed(list *DailyTasksResponse, taskKey string) bool {
	task, ok := findDailyTask(list, taskKey)
	if !ok {
		return false
	}
	return task.Status == 0 || task.Status == 1
}

// unclaimedTaskKeys lists every entry the refreshed list still reports as unclaimed,
// including entries this service cannot run: ClaimAllTasks claims whatever the platform
// lists, so filtering that confirmation to the four known handlers would report success
// while an entry it claimed stayed unclaimed. An empty refresh is not evidence of a
// successful bulk claim.
func unclaimedTaskKeys(list *DailyTasksResponse) []string {
	if list == nil || len(list.Tasks) == 0 {
		return []string{"(刷新后的任务列表为空)"}
	}
	keys := make([]string, 0)
	for _, task := range list.Tasks {
		if task.Status == -1 {
			keys = append(keys, nonEmpty(task.TaskKey, "(空 taskKey)"))
		}
	}
	return keys
}

// knownTaskActions maps the exact upstream plaza task keys this service has a verified
// handler for to the action that executes it. Matching is exact on purpose: a key that
// merely resembles one of these (bohrium_science_space_app, a renamed variant, a future
// task) has no proven chat body, host or telemetry task_key, and executing it under a
// neighbouring task's protocol spends photons on a request the platform may not credit.
// Adding a key here requires a captured, accepted request for that exact task.
var knownTaskActions = map[string]string{
	TaskKeyScienceSpaceClient: TaskKeyScienceSpaceClient,
	TaskKeyLiteratureReading:  TaskKeyLiteratureReading,
	TaskKeyAcademicWriting:    TaskKeyAcademicWriting,
	TaskKeyScienceSpaceWeb:    TaskKeyScienceSpaceWeb,
}

// taskActionMatches is the one identity rule shared by classification, the executor gate
// and the single-task claim: the task must be marked executable and its exact upstream key
// must map to the action it carries. Anything a caller assembles by hand is rejected here.
func taskActionMatches(t DailyTask) bool {
	if !t.Executable || t.Skipped {
		return false
	}
	want, ok := knownTaskActions[strings.ToLower(strings.TrimSpace(t.TaskKey))]
	return ok && want == t.ActionKey
}

// classifyTask maps an upstream plaza daily task to its automation handler. Only the
// four verified task keys are executable; everything else is surfaced as skipped with a
// reason so the console never offers a button that would run the wrong protocol.
func classifyTask(t DailyTask) DailyTask {
	switch t.Status {
	case -1:
		t.StatusLabel = "未领取"
	case 0:
		t.StatusLabel = "待完成"
	case 1:
		t.StatusLabel = "已完成"
	default:
		t.StatusLabel = fmt.Sprintf("状态(%d)", t.Status)
	}

	key := strings.ToLower(strings.TrimSpace(t.TaskKey))
	action, known := knownTaskActions[key]
	if !known {
		t.ActionKey = t.TaskKey
		t.Executable = false
		t.Skipped = true
		t.SkipReason = fmt.Sprintf("未识别的每日任务类型「%s」：没有已验证的执行协议，已跳过（不会使用其他任务的请求结构）", t.TaskKey)
		return t
	}

	t.ActionKey = action
	t.Executable = true
	t.Skipped = false
	switch action {
	case TaskKeyScienceSpaceClient:
		// Task #2: authentic Bohrium Desktop Client transport (scix://).
		t.TargetURL = "scix://"
	case TaskKeyLiteratureReading:
		t.TargetURL = "https://www.bohrium.com/agent/chat-with-paper"
	case TaskKeyAcademicWriting:
		t.TargetURL = "https://www.bohrium.com/academic-writing"
	case TaskKeyScienceSpaceWeb:
		t.TargetURL = "https://www.bohrium.com/"
	}
	return t
}

// IsClientTask reports whether a taskKey or actionKey is exactly Task #2 (Desktop Client).
// It is an identity check, not a fuzzy hint: a key merely containing "client" or
// "desktop" is a different task with an unproven protocol.
func IsClientTask(key string) bool {
	return strings.ToLower(strings.TrimSpace(key)) == TaskKeyScienceSpaceClient
}
