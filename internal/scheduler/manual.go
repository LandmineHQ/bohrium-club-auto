package scheduler

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"sync"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/store"
)

// RunAccountManual triggers all 3 Web tasks manually for a specific account.
func (s *Scheduler) RunAccountManual(ctx context.Context, accountID string) (*bohrium.RunAllResult, error) {
	acc, ok, err := s.store.GetAccount(accountID)
	if err != nil || !ok {
		return nil, fmt.Errorf("账号不存在: %s", accountID)
	}
	mu := s.accountMutex(acc.ID)
	if !mu.TryLock() {
		return nil, fmt.Errorf("账号 %s 已有任务正在执行中，请稍候", acc.DisplayName())
	}
	defer mu.Unlock()

	s.markRunning(acc.ID, true, "manual:"+acc.DisplayName())
	defer s.markRunning(acc.ID, false, "")

	cfg := s.cfg.Get()
	cli := s.mgr.ForAccount(acc.ID)
	res, err := cli.RunAllWebTasks(ctx, "manual", cfg.Schedule.AutoClaim)
	if err == nil && res != nil && res.AllWebDone {
		loc := loadLocation(cfg.Schedule.Timezone)
		today := time.Now().In(loc).Format("2006-01-02")
		_ = s.store.UpdateAccountCheckin(acc.ID, today, "手动执行完成: "+res.Summary)
	}
	// Refresh balance snapshot after manual execution.
	balCtx, balCancel := context.WithTimeout(context.Background(), 20*time.Second)
	_, _ = s.mgr.RefreshAccountBalance(balCtx, acc.ID)
	balCancel()
	return res, err
}

// RunAccountSingleTaskManual triggers one specific Web task manually for a specific account.
func (s *Scheduler) RunAccountSingleTaskManual(ctx context.Context, accountID, taskKey string) (*bohrium.TaskExecutionResult, error) {
	acc, ok, err := s.store.GetAccount(accountID)
	if err != nil || !ok {
		return nil, fmt.Errorf("账号不存在: %s", accountID)
	}
	mu := s.accountMutex(acc.ID)
	if !mu.TryLock() {
		return nil, fmt.Errorf("账号 %s 已有任务正在执行中，请稍候", acc.DisplayName())
	}
	defer mu.Unlock()

	s.markRunning(acc.ID, true, fmt.Sprintf("manual_task:%s:%s", acc.DisplayName(), taskKey))
	defer s.markRunning(acc.ID, false, "")

	res, err := s.mgr.ForAccount(acc.ID).ExecuteSingleTask(ctx, taskKey, "manual")
	if err == nil && res != nil && res.Success {
		balCtx, balCancel := context.WithTimeout(context.Background(), 15*time.Second)
		_, _ = s.mgr.RefreshAccountBalance(balCtx, acc.ID)
		balCancel()
	}
	return res, err
}

// RunAllAccountsManual executes daily Web tasks sequentially across all check-in enabled accounts.
func (s *Scheduler) RunAllAccountsManual(ctx context.Context) ([]AccountRunResult, error) {
	accounts, err := s.store.ListAccounts()
	if err != nil {
		return nil, err
	}
	return s.runAccountsManual(ctx, accounts, false)
}

// RunAccountsManual executes daily Web tasks for exactly the selected account IDs, in input order.
// Selected accounts that are paused or missing credentials are reported as skipped so the caller
// can distinguish them from accounts that actually failed.
func (s *Scheduler) RunAccountsManual(ctx context.Context, accountIDs []string) ([]AccountRunResult, error) {
	accounts, err := s.accountsInOrder(accountIDs)
	if err != nil {
		return nil, err
	}
	return s.runAccountsManual(ctx, accounts, true)
}

// accountsInOrder resolves account IDs while preserving the caller's selection order and rejecting
// unknown IDs instead of silently widening the batch.
func (s *Scheduler) accountsInOrder(accountIDs []string) ([]store.Account, error) {
	ids := normalizeAccountIDs(accountIDs)
	out := make([]store.Account, 0, len(ids))
	for _, id := range ids {
		acc, ok, err := s.store.GetAccount(id)
		if err != nil {
			return nil, err
		}
		if !ok || acc == nil {
			return nil, fmt.Errorf("账号不存在: %s", id)
		}
		out = append(out, *acc)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("请至少选择一个账号")
	}
	return out, nil
}

// normalizeAccountIDs trims, drops empty entries, and de-duplicates while preserving order.
func normalizeAccountIDs(accountIDs []string) []string {
	seen := make(map[string]bool, len(accountIDs))
	out := make([]string, 0, len(accountIDs))
	for _, rawID := range accountIDs {
		id := strings.TrimSpace(rawID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// runAccountsManual is the shared execution loop for all-account and selected-account batches.
// When reportSkipped is false, paused or credential-less accounts are omitted as before; when true,
// they are returned with Skipped=true so a partial selection never looks like a silent success.
func (s *Scheduler) runAccountsManual(ctx context.Context, accounts []store.Account, reportSkipped bool) ([]AccountRunResult, error) {
	results := make([]AccountRunResult, 0, len(accounts))
	executed := 0
	for _, acc := range accounts {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		if !acc.CheckinEnabled || strings.TrimSpace(acc.Token) == "" {
			if reportSkipped {
				reason := "未启用每日随机签到"
				if strings.TrimSpace(acc.Token) == "" {
					reason = "缺少登录凭据"
				}
				results = append(results, AccountRunResult{
					AccountID:   acc.ID,
					DisplayName: acc.DisplayName(),
					Skipped:     true,
					Error:       reason,
				})
			}
			continue
		}
		if executed > 0 {
			select {
			case <-ctx.Done():
				return results, ctx.Err()
			case <-time.After(3 * time.Second):
			}
		}
		res, runErr := s.RunAccountManual(ctx, acc.ID)
		item := AccountRunResult{
			AccountID:   acc.ID,
			DisplayName: acc.DisplayName(),
			Result:      res,
		}
		if runErr != nil {
			item.Error = runErr.Error()
		} else if res != nil {
			item.Success = res.AllWebDone
		}
		results = append(results, item)
		executed++
	}
	return results, nil
}

// RunAllManual runs all Web tasks for the primary/first account (backward compatibility).
func (s *Scheduler) RunAllManual(ctx context.Context) (*bohrium.RunAllResult, error) {
	accounts, err := s.store.ListAccounts()
	if err != nil || len(accounts) == 0 {
		return nil, fmt.Errorf("尚未登录任何 Bohrium 账号")
	}
	return s.RunAccountManual(ctx, accounts[0].ID)
}

// RunSingleManual runs one Web task for the primary/first account (backward compatibility).
func (s *Scheduler) RunSingleManual(ctx context.Context, taskKey string) (*bohrium.TaskExecutionResult, error) {
	accounts, err := s.store.ListAccounts()
	if err != nil || len(accounts) == 0 {
		return nil, fmt.Errorf("尚未登录任何 Bohrium 账号")
	}
	return s.RunAccountSingleTaskManual(ctx, accounts[0].ID, taskKey)
}

func (s *Scheduler) jobContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		select {
		case <-s.stopCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

func (s *Scheduler) accountMutex(accountID string) *sync.Mutex {
	s.accLockMu.Lock()
	defer s.accLockMu.Unlock()
	if mu, ok := s.accLocks[accountID]; ok {
		return mu
	}
	mu := &sync.Mutex{}
	s.accLocks[accountID] = mu
	return mu
}

func (s *Scheduler) markRunning(accountID string, active bool, job string) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if active {
		s.runningAccounts[accountID] = true
		s.running = true
		s.currentJob = job
		s.activeAccountID = accountID
		return
	}
	delete(s.runningAccounts, accountID)
	if len(s.runningAccounts) == 0 {
		s.running = false
		s.currentJob = ""
		s.activeAccountID = ""
	}
}

func loadLocation(tz string) *time.Location {
	if loc, err := time.LoadLocation(strings.TrimSpace(tz)); err == nil {
		return loc
	}
	return time.FixedZone("CST", 8*3600)
}

// PlannedTimeForAccount computes HH:MM + deterministic per-day, per-account jitter (minutes + seconds)
// so each account executes at a distinct randomized time each day while staying stable across restarts.
func PlannedTimeForAccount(dayRef time.Time, accountID, hhmm string, jitterMinutes int) time.Time {
	h, m := 8, 15
	parts := strings.Split(strings.TrimSpace(hhmm), ":")
	if len(parts) == 2 {
		if hh, err := strconv.Atoi(parts[0]); err == nil && hh >= 0 && hh <= 23 {
			h = hh
		}
		if mm, err := strconv.Atoi(parts[1]); err == nil && mm >= 0 && mm <= 59 {
			m = mm
		}
	}
	base := time.Date(dayRef.Year(), dayRef.Month(), dayRef.Day(), h, m, 0, 0, dayRef.Location())
	sum := sha256.Sum256([]byte("bohrium-jitter:" + dayRef.Format("2006-01-02") + ":" + strings.TrimSpace(accountID)))
	if jitterMinutes > 0 {
		minOffset := int(binary.BigEndian.Uint32(sum[:4]) % uint32(jitterMinutes+1))
		base = base.Add(time.Duration(minOffset) * time.Minute)
	}
	secOffset := int(binary.BigEndian.Uint32(sum[4:8]) % 60)
	base = base.Add(time.Duration(secOffset) * time.Second)
	return base
}

func randomRangeSec(minSec, maxSec int) int {
	if maxSec <= minSec {
		return minSec
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(maxSec-minSec+1)))
	if err != nil {
		return minSec
	}
	return minSec + int(n.Int64())
}
