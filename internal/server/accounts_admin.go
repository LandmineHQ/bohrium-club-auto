package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/deviceprofile"
	"bohrium-club-auto/internal/scheduler"
	"bohrium-club-auto/internal/store"
)

// AccountSummaryView is the enriched, token-redacted multi-account payload returned to the Web Console.
type AccountSummaryView struct {
	store.Account
	DisplayName      string                         `json:"displayName"`
	EffectiveBalance float64                        `json:"effectiveBalance"`
	WeightPercent    float64                        `json:"weightPercent"`
	HealthyForPool   bool                           `json:"healthyForPool"`
	ExpiresInSec     int64                          `json:"expiresInSec"`
	ActiveBindings   int                            `json:"activeBindings"`
	Schedule         *scheduler.AccountScheduleInfo `json:"schedule,omitempty"`
	// BalanceEstimated reports that EffectiveBalance reflects settlement-driven
	// local accounting; the personal/org fields remain the last live snapshot.
	BalanceEstimated   bool      `json:"balanceEstimated"`
	BalanceEstimatedAt time.Time `json:"balanceEstimatedAt,omitempty"`
}

func (s *Server) buildAccountViews() ([]AccountSummaryView, map[string]any) {
	now := time.Now().UTC()
	accounts, _ := s.store.ListAccounts()
	schedSt := s.scheduler.Status()
	bindCounts, _ := s.store.AccountBindingCounts(now)
	poolViews, poolTotalEff, _ := s.gateway.Router().PoolSummary()

	weightByID := make(map[string]float64, len(poolViews))
	for _, pv := range poolViews {
		weightByID[pv.AccountID] = pv.WeightPercent
	}

	var (
		totalPhotons   float64
		totalOrg       float64
		onlineCount    int
		poolCount      int
		healthyPoolCnt int
		checkinDoneCnt int
		checkinEnabled int
		totalBindings  int
	)

	views := make([]AccountSummaryView, 0, len(accounts))
	for _, acc := range accounts {
		red := acc.Redacted()
		expSec := int64(0)
		if !acc.ExpiresAt.IsZero() {
			expSec = int64(time.Until(acc.ExpiresAt).Seconds())
		}
		online := strings.TrimSpace(acc.Token) != "" && (acc.ExpiresAt.IsZero() || acc.ExpiresAt.After(now)) && acc.HealthStatus != "expired"
		healthy := acc.IsHealthyForPool(now)
		if online {
			onlineCount++
		}
		if acc.PoolEnabled {
			poolCount++
			if healthy {
				healthyPoolCnt++
			}
		}
		if acc.CheckinEnabled {
			checkinEnabled++
		}
		totalPhotons += acc.PhotonBalance
		totalOrg += acc.OrgBalance
		bc := bindCounts[acc.ID]
		totalBindings += bc

		var schedPtr *scheduler.AccountScheduleInfo
		if sc, ok := schedSt.Accounts[acc.ID]; ok {
			cp := sc
			schedPtr = &cp
			if sc.DoneToday {
				checkinDoneCnt++
			}
		}

		views = append(views, AccountSummaryView{
			Account:            red,
			DisplayName:        acc.DisplayName(),
			EffectiveBalance:   acc.EffectiveBalance(),
			WeightPercent:      weightByID[acc.ID],
			HealthyForPool:     healthy,
			ExpiresInSec:       expSec,
			ActiveBindings:     bc,
			Schedule:           schedPtr,
			BalanceEstimated:   acc.BalanceIsEstimate(),
			BalanceEstimatedAt: acc.BalanceEstimatedAt,
		})
	}

	summary := map[string]any{
		"totalAccounts":        len(accounts),
		"onlineAccounts":       onlineCount,
		"poolAccounts":         poolCount,
		"healthyPoolAccounts":  healthyPoolCnt,
		"totalPhotons":         totalPhotons,
		"totalOrgBalance":      totalOrg,
		"poolEffectivePhotons": poolTotalEff,
		"checkinDoneToday":     checkinDoneCnt,
		"checkinEnabledCount":  checkinEnabled,
		"activeBindings":       totalBindings,
	}
	return views, summary
}

func (s *Server) resolveTargetAccountID(r *http.Request, bodyAccountID string) string {
	if id := pathParam(r, "id"); id != "" {
		return id
	}
	if id := strings.TrimSpace(bodyAccountID); id != "" {
		return id
	}
	if id := strings.TrimSpace(r.URL.Query().Get("accountId")); id != "" {
		return id
	}
	accs, err := s.store.ListAccounts()
	if err == nil && len(accs) > 0 {
		return accs[0].ID
	}
	return ""
}

func (s *Server) handleListAccounts(w http.ResponseWriter, r *http.Request) {
	views, summary := s.buildAccountViews()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"accounts":  views,
		"summary":   summary,
		"scheduler": s.scheduler.Status(),
	})
}

func (s *Server) handleAccountDetail(w http.ResponseWriter, r *http.Request) {
	id := pathParam(r, "id")
	acc, ok, err := s.store.GetAccount(id)
	if err != nil || !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "账号不存在"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()

	cli := s.mgr.ForAccount(acc.ID)
	session := cli.CheckSession(ctx)
	var (
		tasksResp        *bohrium.DailyTasksResponse
		tasksErr         string
		assetsResp       *bohrium.PointsAndCapacity
		assetsErr        string
		clientBenefit    *bohrium.ClientLoginBenefitStatus
		clientBenefitErr string
	)
	if session.HasToken {
		if t, tErr := cli.ListDailyTasks(ctx); tErr != nil {
			tasksErr = tErr.Error()
		} else {
			tasksResp = t
		}
		if a, aErr := s.mgr.RefreshAccountBalance(ctx, acc.ID); aErr != nil {
			assetsErr = aErr.Error()
		} else {
			assetsResp = a
		}
		if cb, cbErr := cli.GetClientLoginBenefitStatus(ctx); cbErr != nil {
			clientBenefitErr = cbErr.Error()
		} else {
			clientBenefit = cb
		}
	}
	freshAcc, _, _ := s.store.GetAccount(acc.ID)
	if freshAcc == nil {
		freshAcc = acc
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                 true,
		"account":            freshAcc.Redacted(),
		"session":            session,
		"tasks":              tasksResp,
		"tasksError":         tasksErr,
		"assets":             assetsResp,
		"assetsError":        assetsErr,
		"clientBenefit":      clientBenefit,
		"clientBenefitError": clientBenefitErr,
		"logs":               s.store.GetLogsFiltered(acc.ID, 40),
	})
}

func (s *Server) handleUpdateAccount(w http.ResponseWriter, r *http.Request) {
	id := pathParam(r, "id")
	var body struct {
		Label          *string `json:"label"`
		PoolEnabled    *bool   `json:"poolEnabled"`
		PoolOrder      *int    `json:"poolOrder"`
		CheckinEnabled *bool   `json:"checkinEnabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	updated, err := s.store.UpdateAccountSettings(id, body.Label, body.PoolEnabled, body.PoolOrder, body.CheckinEnabled)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	views, summary := s.buildAccountViews()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"account":  updated.Redacted(),
		"accounts": views,
		"summary":  summary,
	})
}

func (s *Server) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	id := pathParam(r, "id")
	acc, _, _ := s.store.GetAccount(id)
	if err := s.mgr.DeleteAccount(id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	label := id
	if acc != nil {
		label = acc.DisplayName()
	}
	_ = s.store.AppendLog(store.RunLog{
		Trigger: "manual",
		Action:  "logout",
		Success: true,
		Message: "已删除账号并清理其路由绑定: " + label,
	})
	views, summary := s.buildAccountViews()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"accounts": views,
		"summary":  summary,
	})
}

func (s *Server) handleAccountRefreshToken(w http.ResponseWriter, r *http.Request) {
	id := s.resolveTargetAccountID(r, "")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "未指定账号"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	cli := s.mgr.ForAccount(id)
	if _, err := cli.RefreshToken(ctx, "manual"); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	_, _, _ = cli.SyncProfile(ctx)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"session": cli.CheckSession(ctx),
	})
}

func (s *Server) handleAccountRefreshBalance(w http.ResponseWriter, r *http.Request) {
	id := pathParam(r, "id")
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	assets, err := s.mgr.RefreshAccountBalance(ctx, id)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	views, summary := s.buildAccountViews()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"assets":   assets,
		"accounts": views,
		"summary":  summary,
	})
}

func (s *Server) handleRunAllAccounts(w http.ResponseWriter, r *http.Request) {
	job, err := s.scheduler.StartAllAccountsManual()
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"ok":    true,
		"async": true,
		"job":   job,
	})
}

func (s *Server) handleAccountClaimAll(w http.ResponseWriter, r *http.Request) {
	id := s.resolveTargetAccountID(r, "")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "尚未登录任何账号"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	res, err := s.mgr.ForAccount(id).ClaimAllTasks(ctx, "manual")
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": res})
}

func (s *Server) handleAccountClaimOne(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AccountID string `json:"accountId"`
		TaskKey   string `json:"taskKey"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.TaskKey) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "taskKey 不能为空"})
		return
	}
	id := s.resolveTargetAccountID(r, body.AccountID)
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "尚未登录任何账号"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	res, err := s.mgr.ForAccount(id).ClaimTask(ctx, body.TaskKey, "manual")
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": res})
}

func (s *Server) handleAccountRunOne(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AccountID string `json:"accountId"`
		TaskKey   string `json:"taskKey"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.TaskKey) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "taskKey 不能为空"})
		return
	}
	id := s.resolveTargetAccountID(r, body.AccountID)
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "尚未登录任何账号"})
		return
	}
	job, err := s.scheduler.StartAccountSingleTaskManual(id, body.TaskKey)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"ok":    true,
		"async": true,
		"job":   job,
	})
}

func (s *Server) handleAccountRunAll(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AccountID string `json:"accountId"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	id := s.resolveTargetAccountID(r, body.AccountID)
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "尚未登录任何账号"})
		return
	}
	job, err := s.scheduler.StartAccountManual(id)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"ok":    true,
		"async": true,
		"job":   job,
	})
}

func (s *Server) handleListTaskJobs(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"jobs": s.scheduler.ListTaskJobs(30),
	})
}

func (s *Server) handleGetTaskJob(w http.ResponseWriter, r *http.Request) {
	jobID := pathParam(r, "id")
	job, ok := s.scheduler.GetTaskJob(jobID)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "任务执行记录不存在"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":  true,
		"job": job,
	})
}

func (s *Server) finalizeLoginResponse(ctx context.Context, w http.ResponseWriter, scope *store.LoginScope) {
	acc, isNew := scope.Result()
	if acc != nil {
		// Read the SQLite snapshot only: balances are refreshed on explicit operator request.
		if fresh, ok, _ := s.store.GetAccount(acc.ID); ok && fresh != nil {
			acc = fresh
		}
	}
	var session bohrium.SessionStatus
	var redAcc *store.Account
	if acc != nil {
		session = s.mgr.ForAccount(acc.ID).CheckSession(ctx)
		cp := acc.Redacted()
		redAcc = &cp
	}
	views, summary := s.buildAccountViews()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"isNew":    isNew,
		"account":  redAcc,
		"session":  session,
		"accounts": views,
		"summary":  summary,
	})
}

func (s *Server) handleAccountClientLoginBenefitStatus(w http.ResponseWriter, r *http.Request) {
	id := s.resolveTargetAccountID(r, "")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "尚未登录任何账号"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	st, err := s.mgr.ForAccount(id).GetClientLoginBenefitStatus(ctx)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": st})
}

// decodeDeviceProfileBody reads an operator-supplied device profile. Unknown
// fields are rejected so a stale console cannot silently drop a value it thinks
// it saved, and trailing data is rejected so two concatenated bodies cannot be
// read as one account update.
func decodeDeviceProfileBody(w http.ResponseWriter, r *http.Request) (deviceprofile.Profile, bool) {
	var body deviceprofile.Profile
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效的设备档案请求"})
		return deviceprofile.Profile{}, false
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效的设备档案请求"})
		return deviceprofile.Profile{}, false
	}
	body = body.Normalize()
	if err := body.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return deviceprofile.Profile{}, false
	}
	return body, true
}

func (s *Server) handleAccountUpdateDeviceProfile(w http.ResponseWriter, r *http.Request) {
	id := pathParam(r, "id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "未指定账号"})
		return
	}
	body, ok := decodeDeviceProfileBody(w, r)
	if !ok {
		return
	}
	current, found, err := s.store.DeviceProfileForAccount(id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "读取账号设备档案失败"})
		return
	}
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "账号不存在: " + id})
		return
	}
	// Introducing a new User-Agent requires an identity the reviewed catalog
	// offers; keeping the stored one does not. That distinction lets an operator
	// adjust geometry while the official index is unreachable, and it stops a
	// direct API call from storing a UA the console could never have offered.
	if body.UserAgent != current.UserAgent {
		catalog, catalogOK := s.currentChromeCatalog(r.Context())
		if !catalogOK || !catalog.ContainsUserAgent(body.UserAgent) {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"ok":    false,
				"error": "该 User-Agent 不在可选的 Chrome 版本目录中；请从控制台提供的 Windows/macOS 选项中选择",
			})
			return
		}
	}
	updated, err := s.store.UpdateAccountDeviceProfile(id, body)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	// The cached client still carries the old User-Agent and login device blob,
	// so the next request must rebuild it. Only this account's client is dropped.
	s.mgr.InvalidateAccountClient(id)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"account": updated.Redacted(),
	})
}

// handleAccountRandomizeDeviceProfile returns a random candidate profile without
// persisting it. Applying it is a separate, explicit save: the console writes the
// candidate into its draft, and only a successful PUT changes the account. This
// keeps "press the dice" from silently changing a live fingerprint.
func (s *Server) handleAccountRandomizeDeviceProfile(w http.ResponseWriter, r *http.Request) {
	id := pathParam(r, "id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "未指定账号"})
		return
	}
	if _, found, err := s.store.DeviceProfileForAccount(id); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "读取账号设备档案失败"})
		return
	} else if !found {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "账号不存在: " + id})
		return
	}
	candidate, err := deviceprofile.Random()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "无法生成随机设备档案"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"profile":      candidate,
		"persisted":    false,
		"requiresSave": true,
	})
}
