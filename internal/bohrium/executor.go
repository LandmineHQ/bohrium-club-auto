package bohrium

import (
	"context"
	"fmt"
	"time"

	"bohrium-club-auto/internal/store"
)

// TaskExecutionResult captures detailed telemetry for one Web task execution.
type TaskExecutionResult struct {
	TaskKey        string         `json:"taskKey"`
	ActionKey      string         `json:"actionKey"`
	TaskTitle      string         `json:"taskTitle,omitempty"`
	Success        bool           `json:"success"`
	Skipped        bool           `json:"skipped"`
	Message        string         `json:"message"`
	PromptPreview  string         `json:"promptPreview,omitempty"`
	PaperID        string         `json:"paperId,omitempty"`
	PaperTitle     string         `json:"paperTitle,omitempty"`
	PaperSource    string         `json:"paperSource,omitempty"`
	QueryID        string         `json:"queryId,omitempty"`
	WorkflowID     string         `json:"workflowId,omitempty"`
	SessionID      string         `json:"sessionId,omitempty"`
	QueryReported  bool           `json:"queryReported"`
	StreamObserved bool           `json:"streamObserved"`
	Cancelled      bool           `json:"cancelled"`
	CancelStatus   int            `json:"cancelStatus,omitempty"`
	CancelNote     string         `json:"cancelNote,omitempty"`
	DurationMs     int64          `json:"durationMs"`
	Meta           map[string]any `json:"meta,omitempty"`
}

// RunAllResult summarizes executing claim + all 3 Web tasks (while skipping Task #2 desktop client).
type RunAllResult struct {
	StartedAt   time.Time             `json:"startedAt"`
	CompletedAt time.Time             `json:"completedAt"`
	DurationMs  int64                 `json:"durationMs"`
	Claimed     bool                  `json:"claimed"`
	Results     []TaskExecutionResult `json:"results"`
	TasksAfter  *DailyTasksResponse   `json:"tasksAfter,omitempty"`
	AllWebDone  bool                  `json:"allWebDone"`
	Summary     string                `json:"summary"`
}

// RunAllWebTasks claims unclaimed tasks (if autoClaim is true), skips Task #2 (Desktop Client),
// and runs all incomplete Web tasks sequentially with a short delay between them.
func (c *Client) RunAllWebTasks(ctx context.Context, trigger string, autoClaim bool) (*RunAllResult, error) {
	start := time.Now()
	auth := c.store.GetAuth()
	if auth.Token == "" {
		return nil, fmt.Errorf("请先登录 Bohrium 账号")
	}

	out := &RunAllResult{
		StartedAt: start.UTC(),
		Results:   make([]TaskExecutionResult, 0, 4),
	}

	tasksResp, err := c.ListDailyTasks(ctx)
	if err != nil {
		return nil, err
	}

	// Step 1: Claim all unclaimed tasks first, then re-query live task statuses to verify confirmation.
	if autoClaim && tasksResp.UnclaimedCount > 0 {
		if _, err := c.ClaimAllTasks(ctx, trigger); err != nil {
			return nil, fmt.Errorf("自动领取每日任务失败: %w", err)
		}
		out.Claimed = true
		refreshed, err := c.ListDailyTasks(ctx)
		if err != nil {
			return nil, fmt.Errorf("接收任务后刷新每日任务状态失败: %w", err)
		}
		tasksResp = refreshed
	}

	delaySec := c.cfg.Get().TaskDelaySec
	if delaySec < 0 {
		delaySec = 0
	}

	executedAny := false
	for _, task := range tasksResp.Tasks {
		if task.Skipped {
			// Unchanged aggregate semantics: a task this service has no protocol for is
			// neither attempted nor retried, so it is reported as skipped rather than as
			// a failed attempt. The executor gate and the single-task entry point still
			// refuse it, and neither claims nor reports it.
			out.Results = append(out.Results, TaskExecutionResult{
				TaskKey:   task.TaskKey,
				ActionKey: task.ActionKey,
				TaskTitle: task.TitleZh,
				Success:   true,
				Skipped:   true,
				Message:   task.SkipReason,
			})
			continue
		}
		if task.Status == 1 {
			out.Results = append(out.Results, TaskExecutionResult{
				TaskKey:   task.TaskKey,
				ActionKey: task.ActionKey,
				TaskTitle: task.TitleZh,
				Success:   true,
				Skipped:   true,
				Message:   "今日已完成，无需重复执行",
			})
			continue
		}
		if task.Status != 0 {
			msg := fmt.Sprintf("任务当前状态未处于已接收可执行状态（status=%d），跳过执行", task.Status)
			if task.Status == -1 && !autoClaim {
				msg = "任务尚未接收（待领取 status=-1），跳过执行"
			} else if task.Status == -1 {
				msg = "任务领取后状态仍为待接收（status=-1），跳过执行"
			}
			out.Results = append(out.Results, TaskExecutionResult{
				TaskKey:   task.TaskKey,
				ActionKey: task.ActionKey,
				TaskTitle: task.TitleZh,
				Success:   false,
				Skipped:   true,
				Message:   msg,
			})
			continue
		}
		if !task.Executable {
			out.Results = append(out.Results, TaskExecutionResult{
				TaskKey:   task.TaskKey,
				ActionKey: task.ActionKey,
				TaskTitle: task.TitleZh,
				Success:   false,
				Skipped:   true,
				Message:   task.SkipReason,
			})
			continue
		}

		if executedAny && delaySec > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(delaySec) * time.Second):
			}
		}

		res := c.executeClassifiedTask(ctx, task, trigger)
		out.Results = append(out.Results, res)
		executedAny = true
	}

	// Give Bohrium backend a brief moment to settle query-events before re-querying task statuses.
	if executedAny {
		select {
		case <-ctx.Done():
		case <-time.After(1200 * time.Millisecond):
		}
	}

	after, _ := c.ListDailyTasks(ctx)
	out.TasksAfter = after
	out.CompletedAt = time.Now().UTC()
	out.DurationMs = time.Since(start).Milliseconds()

	okCount, failCount, skipCount := 0, 0, 0
	for _, r := range out.Results {
		if r.Skipped {
			if !r.Success {
				failCount++
			}
			skipCount++
		} else if r.Success {
			okCount++
		} else {
			failCount++
		}
	}
	if after != nil {
		out.AllWebDone = after.PendingWebCount == 0 && after.UnclaimedCount == 0
	} else {
		out.AllWebDone = failCount == 0
	}
	out.Summary = fmt.Sprintf("执行完成：成功 %d 项，失败 %d 项，跳过 %d 项", okCount, failCount, skipCount)

	_ = c.store.AppendLog(store.RunLog{
		Trigger:    trigger,
		Action:     "run_all",
		Success:    failCount == 0,
		DurationMs: out.DurationMs,
		Message:    out.Summary,
	})
	return out, nil
}

// ExecuteSingleTask executes a single daily task (Web or Desktop Client) by its taskKey or actionKey.
// It always queries live task status before executing, claims unclaimed tasks first, and re-verifies
// status == 0 before starting execution.
func (c *Client) ExecuteSingleTask(ctx context.Context, taskKey, trigger string) (*TaskExecutionResult, error) {
	auth := c.store.GetAuth()
	if auth.Token == "" {
		return nil, fmt.Errorf("请先登录 Bohrium 账号")
	}

	list, err := c.ListDailyTasks(ctx)
	if err != nil {
		return nil, fmt.Errorf("执行前查询每日任务状态失败: %w", err)
	}
	target, found := findDailyTask(list, taskKey)
	if !found {
		return &TaskExecutionResult{
			TaskKey:   taskKey,
			TaskTitle: taskKey,
			Success:   false,
			Skipped:   true,
			Message:   "当前每日任务列表中未找到该任务，无法确认任务状态，拒绝执行",
		}, nil
	}
	if target.Skipped {
		return &TaskExecutionResult{
			TaskKey:   target.TaskKey,
			ActionKey: target.ActionKey,
			TaskTitle: target.TitleZh,
			Success:   false,
			Skipped:   true,
			Message:   target.SkipReason,
		}, nil
	}
	if target.Status == 1 {
		return &TaskExecutionResult{
			TaskKey:   target.TaskKey,
			ActionKey: target.ActionKey,
			TaskTitle: target.TitleZh,
			Success:   true,
			Skipped:   true,
			Message:   "今日已完成，无需重复执行",
		}, nil
	}
	if target.Status == -1 {
		// Automatically claim before executing so manual button works in one click.
		var claimErr error
		if _, err := c.ClaimTask(ctx, target.TaskKey, trigger); err != nil {
			// Fallback to claim-all if single claim fails
			if _, allErr := c.ClaimAllTasks(ctx, trigger); allErr != nil {
				claimErr = fmt.Errorf("单独接收(%v)，全量接收(%v)", err, allErr)
			}
		}
		if claimErr != nil {
			return &TaskExecutionResult{
				TaskKey:   target.TaskKey,
				ActionKey: target.ActionKey,
				TaskTitle: target.TitleZh,
				Success:   false,
				Skipped:   true,
				Message:   fmt.Sprintf("接收任务失败，拒绝执行: %v", claimErr),
			}, nil
		}
		refreshed, err := c.ListDailyTasks(ctx)
		if err != nil {
			return &TaskExecutionResult{
				TaskKey:   target.TaskKey,
				ActionKey: target.ActionKey,
				TaskTitle: target.TitleZh,
				Success:   false,
				Skipped:   true,
				Message:   fmt.Sprintf("接收任务后刷新状态失败，拒绝执行: %v", err),
			}, nil
		}
		refreshedTarget, ok := findDailyTask(refreshed, taskKey)
		if !ok {
			return &TaskExecutionResult{
				TaskKey:   target.TaskKey,
				ActionKey: target.ActionKey,
				TaskTitle: target.TitleZh,
				Success:   false,
				Skipped:   true,
				Message:   "接收任务后在列表中未找到该任务，拒绝执行",
			}, nil
		}
		target = refreshedTarget
	}
	if target.Status == 1 {
		return &TaskExecutionResult{
			TaskKey:   target.TaskKey,
			ActionKey: target.ActionKey,
			TaskTitle: target.TitleZh,
			Success:   true,
			Skipped:   true,
			Message:   "今日已完成，无需重复执行",
		}, nil
	}
	if target.Status != 0 {
		return &TaskExecutionResult{
			TaskKey:   target.TaskKey,
			ActionKey: target.ActionKey,
			TaskTitle: target.TitleZh,
			Success:   false,
			Skipped:   true,
			Message:   fmt.Sprintf("任务当前状态未确认已接收（status=%d），拒绝执行", target.Status),
		}, nil
	}
	if !target.Executable {
		return &TaskExecutionResult{
			TaskKey:   target.TaskKey,
			ActionKey: target.ActionKey,
			TaskTitle: target.TitleZh,
			Success:   false,
			Skipped:   true,
			Message:   target.SkipReason,
		}, nil
	}

	res := c.executeClassifiedTask(ctx, target, trigger)
	return &res, nil
}
