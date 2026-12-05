package server

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/store"
)

const (
	// maxAccountTransferBodyBytes bounds a pasted CSV payload before it reaches the CSV decoder.
	maxAccountTransferBodyBytes = 1 << 20
	// maxAccountImportRows bounds a single batch so one paste cannot monopolise the upstream calls
	// made while previewing and importing.
	maxAccountImportRows = 200
)

// accountCSVRow is one parsed CSV record together with its user-facing record number.
type accountCSVRow struct {
	Index int
	Label string
	Token string
}

// accountImportItem is one preview row. It never carries the pasted token back to the browser.
type accountImportItem struct {
	Index     int    `json:"index"`
	Label     string `json:"label"`
	UserID    int64  `json:"userId"`
	OrgID     int64  `json:"orgId"`
	Nickname  string `json:"nickname"`
	Phone     string `json:"phone,omitempty"`
	Email     string `json:"email,omitempty"`
	ExpiresAt string `json:"expiresAt,omitempty"`
	ClubBound bool   `json:"clubBound"`
	Existing  bool   `json:"existing"`
	// EffectiveLabel is the display name the row would use. An empty pasted label keeps the stored
	// label for an existing account and falls back to the upstream nickname for a new one.
	EffectiveLabel string `json:"effectiveLabel,omitempty"`
	Valid          bool   `json:"valid"`
	Error          string `json:"error,omitempty"`
}

// accountImportResult reports the outcome of one row during the confirmed import.
type accountImportResult struct {
	Index       int    `json:"index"`
	Label       string `json:"label"`
	Success     bool   `json:"success"`
	IsNew       bool   `json:"isNew"`
	ClubBound   bool   `json:"clubBound"`
	AccountID   string `json:"accountId,omitempty"`
	DisplayName string `json:"displayName,omitempty"`
	Error       string `json:"error,omitempty"`
}

type accountBatchRow struct {
	AccountID   string `json:"accountId"`
	DisplayName string `json:"displayName,omitempty"`
	Success     bool   `json:"success"`
	Skipped     bool   `json:"skipped,omitempty"`
	Error       string `json:"error,omitempty"`
}

// normalizeCSVText strips a UTF-8 BOM and normalizes CRLF so both exported and hand-written text parse.
func normalizeCSVText(raw string) string {
	text := strings.TrimPrefix(raw, "\ufeff")
	return strings.ReplaceAll(text, "\r\n", "\n")
}

// parseAccountCSV parses either a header-bearing or headerless two-column paste. Recoverable record
// problems stay row-level; a broken quote or other CSV structural error stops the scan because the
// remaining byte stream cannot be split reliably. All results are later sorted by input record.
func parseAccountCSV(raw string) ([]accountCSVRow, []accountImportItem) {
	text := normalizeCSVText(raw)
	rows := make([]accountCSVRow, 0)
	failures := make([]accountImportItem, 0)

	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return []accountCSVRow{}, []accountImportItem{}
	}

	reader := csv.NewReader(strings.NewReader(text))
	reader.FieldsPerRecord = -1
	reader.LazyQuotes = false
	reader.TrimLeadingSpace = true

	recordNo := 0
	dataNo := 0
	headerHandled := false
	for {
		record, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		recordNo++
		if err != nil {
			// A malformed record (bare quote, wrong delimiter) poisons the rest of the stream, so
			// record it once and stop instead of guessing at the remaining bytes.
			line := recordNo
			var parseErr *csv.ParseError
			if errors.As(err, &parseErr) && parseErr.Line > 0 {
				line = parseErr.Line
			}
			failures = append(failures, accountImportItem{
				Index: dataNo + 1,
				Valid: false,
				Error: fmt.Sprintf("CSV 格式错误（第 %d 行）：%s", line, err.Error()),
			})
			break
		}
		if accountCSVRecordBlank(record) {
			continue
		}

		if !headerHandled {
			headerHandled = true
			if looksLikeAccountCSVHeader(record) {
				continue
			}
		}
		dataNo++
		if len(record) != 2 {
			failures = append(failures, accountImportItem{
				Index: dataNo,
				Valid: false,
				Error: fmt.Sprintf("第 %d 条记录应为 2 列（备注,Token），实际 %d 列", dataNo, len(record)),
			})
			continue
		}
		label := strings.TrimSpace(record[0])
		token := bohrium.CleanToken(record[1])
		if label == "" && token == "" {
			dataNo--
			continue
		}
		if token == "" {
			failures = append(failures, accountImportItem{
				Index: dataNo,
				Label: label,
				Valid: false,
				Error: fmt.Sprintf("第 %d 条记录的 Token 不能为空", dataNo),
			})
			continue
		}
		rows = append(rows, accountCSVRow{Index: dataNo, Label: label, Token: token})
	}
	return rows, failures
}

func accountCSVRecordBlank(record []string) bool {
	if len(record) == 1 {
		return strings.TrimSpace(record[0]) == ""
	}
	if len(record) == 2 {
		return strings.TrimSpace(record[0]) == "" && bohrium.CleanToken(record[1]) == ""
	}
	return len(record) == 0
}

func looksLikeAccountCSVHeader(record []string) bool {
	if len(record) != 2 {
		return false
	}
	label := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(record[0], "\ufeff")))
	token := strings.ToLower(strings.TrimSpace(record[1]))
	labelOK := label == "备注" || label == "label" || label == "remark" || label == "note" || label == "名称"
	tokenOK := token == "token" || token == "brmtoken" || token == "凭据"
	return labelOK && tokenOK
}

// buildAccountCSV renders the fixed two-column export. Token values are emitted verbatim because
// the export is the only credential-revealing admin path; CSV quoting keeps commas and newlines safe.
func buildAccountCSV(accounts []store.Account) (string, error) {
	var buf bytes.Buffer
	writer := csv.NewWriter(&buf)
	writer.UseCRLF = false
	if err := writer.Write([]string{"备注", "Token"}); err != nil {
		return "", err
	}
	for _, acc := range accounts {
		if err := writer.Write([]string{acc.Label, acc.Token}); err != nil {
			return "", err
		}
	}
	writer.Flush()
	return buf.String(), writer.Error()
}

// decodeAccountIDs reads the shared {"accountIds": [...]} selection body.
func decodeAccountIDs(w http.ResponseWriter, r *http.Request) ([]string, bool) {
	var body struct {
		AccountIDs []string `json:"accountIds"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return nil, false
	}
	ids := normalizeAccountIDList(body.AccountIDs)
	return ids, true
}

// normalizeAccountIDList trims, drops empty entries, and de-duplicates while preserving order.
func normalizeAccountIDList(accountIDs []string) []string {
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

// resolveSelectedAccounts maps a selection onto stored accounts, preserving stored order. An empty
// selection means "all accounts"; an unknown ID is a client error rather than a silent omission.
func resolveSelectedAccounts(accounts []store.Account, ids []string) ([]store.Account, string) {
	if len(ids) == 0 {
		return accounts, ""
	}
	byID := make(map[string]store.Account, len(accounts))
	for _, acc := range accounts {
		byID[acc.ID] = acc
	}
	selected := make(map[string]bool, len(ids))
	for _, id := range ids {
		if _, ok := byID[id]; !ok {
			return nil, "账号不存在: " + id
		}
		selected[id] = true
	}
	out := make([]store.Account, 0, len(ids))
	for _, acc := range accounts {
		if selected[acc.ID] {
			out = append(out, acc)
		}
	}
	return out, ""
}

func (s *Server) handleExportAccounts(w http.ResponseWriter, r *http.Request) {
	ids, ok := decodeAccountIDs(w, r)
	if !ok {
		return
	}
	accounts, err := s.store.ListAccounts()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "读取账号列表失败"})
		return
	}
	selected, resolveErr := resolveSelectedAccounts(accounts, ids)
	if resolveErr != "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": resolveErr})
		return
	}
	data, err := buildAccountCSV(selected)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "生成 CSV 失败"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"count": len(selected),
		"csv":   data,
	})
}

func (s *Server) handlePreviewAccountImport(w http.ResponseWriter, r *http.Request) {
	rows, failures, ok := s.readAccountImportPayload(w, r)
	if !ok {
		return
	}
	items := s.previewAccountImportRows(r.Context(), rows)
	items = append(items, failures...)
	sort.SliceStable(items, func(i, j int) bool { return items[i].Index < items[j].Index })
	validCount := 0
	for _, item := range items {
		if item.Valid {
			validCount++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"items":      items,
		"validCount": validCount,
		"errorCount": len(items) - validCount,
	})
}

func (s *Server) handleImportAccounts(w http.ResponseWriter, r *http.Request) {
	rows, failures, ok := s.readAccountImportPayload(w, r)
	if !ok {
		return
	}
	seenUID := make(map[int64]int, len(rows))
	results := failuresToResults(failures)

	imported, failed := 0, len(failures)
	for _, row := range rows {
		// Claims are decoded before the upstream login so an expired or duplicate row never
		// reaches ImportToken and no extra profile round-trip is needed.
		claims, claimErr := bohrium.ParseJWTClaims(row.Token)
		if claimErr != nil {
			failed++
			results = append(results, accountImportResult{Index: row.Index, Label: row.Label, Error: "解析 brmToken 失败"})
			continue
		}
		if !claims.ExpiresAt.IsZero() && !claims.ExpiresAt.After(time.Now()) {
			failed++
			results = append(results, accountImportResult{
				Index: row.Index,
				Label: row.Label,
				Error: "brmToken 已于 " + claims.ExpiresAt.Local().Format(time.RFC3339) + " 过期",
			})
			continue
		}
		if claims.UserID <= 0 {
			failed++
			results = append(results, accountImportResult{Index: row.Index, Label: row.Label, Error: "Token 未包含有效用户 ID"})
			continue
		}
		if first, dup := seenUID[claims.UserID]; dup {
			failed++
			results = append(results, accountImportResult{
				Index: row.Index,
				Label: row.Label,
				Error: fmt.Sprintf("与第 %d 条记录重复（UID %d）", first, claims.UserID),
			})
			continue
		}
		seenUID[claims.UserID] = row.Index

		label := row.Label
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		cli, scope := s.mgr.ForLogin(label)
		_, importErr := cli.ImportToken(ctx, row.Token)
		cancel()
		if importErr != nil {
			failed++
			results = append(results, accountImportResult{Index: row.Index, Label: label, Error: importErr.Error()})
			continue
		}
		acc, isNew := scope.Result()
		if acc == nil {
			failed++
			results = append(results, accountImportResult{Index: row.Index, Label: label, Error: "登录成功但未能保存账号"})
			continue
		}
		imported++
		results = append(results, accountImportResult{
			Index:       row.Index,
			Label:       acc.Label,
			Success:     true,
			IsNew:       isNew,
			ClubBound:   acc.ClubBound,
			AccountID:   acc.ID,
			DisplayName: acc.DisplayName(),
		})
	}

	// Refresh balances for newly imported accounts only after every row is stored, so one slow
	// upstream cannot abort the rest of the batch.
	sort.SliceStable(results, func(i, j int) bool { return results[i].Index < results[j].Index })
	balCtx, balCancel := context.WithTimeout(r.Context(), 45*time.Second)
	s.refreshImportedBalances(balCtx, results)
	balCancel()

	views, summary := s.buildAccountViews()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"results":       results,
		"importedCount": imported,
		"failedCount":   failed,
		"accounts":      views,
		"summary":       summary,
	})
}

// readAccountImportPayload decodes {"text": "..."} with a hard size cap and parses the CSV.
func (s *Server) readAccountImportPayload(w http.ResponseWriter, r *http.Request) ([]accountCSVRow, []accountImportItem, bool) {
	var body struct {
		Text string `json:"text"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxAccountTransferBodyBytes)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体（导入文本上限 1 MiB）"})
		return nil, nil, false
	}
	if strings.TrimSpace(body.Text) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请粘贴至少一条账号记录"})
		return nil, nil, false
	}
	rows, failures := parseAccountCSV(body.Text)
	if len(rows)+len(failures) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "未解析到任何账号记录"})
		return nil, nil, false
	}
	if len(rows)+len(failures) > maxAccountImportRows {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok":    false,
			"error": fmt.Sprintf("单次最多导入 %d 条记录", maxAccountImportRows),
		})
		return nil, nil, false
	}
	return rows, failures, true
}

func failuresToResults(failures []accountImportItem) []accountImportResult {
	results := make([]accountImportResult, 0, len(failures))
	for _, item := range failures {
		results = append(results, accountImportResult{Index: item.Index, Label: item.Label, Error: item.Error})
	}
	return results
}

// previewAccountImportRows validates each row and joins it with the locally stored UID/expiry view.
func (s *Server) previewAccountImportRows(ctx context.Context, rows []accountCSVRow) []accountImportItem {
	items := make([]accountImportItem, 0, len(rows))
	seenUID := make(map[int64]int, len(rows))
	for _, row := range rows {
		item := accountImportItem{
			Index: row.Index,
			Label: row.Label,
		}
		rowCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		preview, err := s.mgr.Ephemeral().PreviewToken(rowCtx, row.Token)
		cancel()
		if err != nil {
			item.Error = err.Error()
			items = append(items, item)
			continue
		}
		item.UserID = preview.UserID
		item.OrgID = preview.OrgID
		item.Nickname = preview.Nickname
		item.Phone = preview.Phone
		item.Email = preview.Email
		item.ClubBound = preview.ClubBound
		if !preview.ExpiresAt.IsZero() {
			item.ExpiresAt = preview.ExpiresAt.UTC().Format(time.RFC3339)
		}
		if preview.UserID <= 0 {
			item.Error = "Token 未包含有效用户 ID"
			items = append(items, item)
			continue
		}
		if first, dup := seenUID[preview.UserID]; dup {
			item.Error = fmt.Sprintf("与第 %d 条记录重复（UID %d）", first, preview.UserID)
			items = append(items, item)
			continue
		}
		seenUID[preview.UserID] = row.Index
		item.EffectiveLabel = row.Label
		if existing, found, _ := s.store.GetAccountByUserID(preview.UserID); found && existing != nil {
			item.Existing = true
			if item.EffectiveLabel == "" {
				item.EffectiveLabel = existing.Label
			}
		}
		if item.EffectiveLabel == "" {
			item.EffectiveLabel = preview.Nickname
		}
		item.Valid = true
		items = append(items, item)
	}
	return items
}

// refreshImportedBalances backfills balances for accounts this batch created, so the dashboard shows
// their photon snapshot immediately. Re-imported accounts keep the balance the scheduler already has.
func (s *Server) refreshImportedBalances(ctx context.Context, results []accountImportResult) {
	for _, res := range results {
		if !res.Success || !res.IsNew || res.AccountID == "" || ctx.Err() != nil {
			continue
		}
		_, _ = s.mgr.RefreshAccountBalance(ctx, res.AccountID)
	}
}

func (s *Server) handleBatchDeleteAccounts(w http.ResponseWriter, r *http.Request) {
	ids, ok := decodeAccountIDs(w, r)
	if !ok {
		return
	}
	if len(ids) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请至少选择一个账号"})
		return
	}
	accounts, err := s.store.ListAccounts()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "读取账号列表失败"})
		return
	}
	selected, resolveErr := resolveSelectedAccounts(accounts, ids)
	if resolveErr != "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": resolveErr})
		return
	}
	results := make([]accountBatchRow, 0, len(selected))
	deleted := 0
	for _, acc := range selected {
		row := accountBatchRow{AccountID: acc.ID, DisplayName: acc.DisplayName()}
		if err := s.mgr.DeleteAccount(acc.ID); err != nil {
			row.Error = err.Error()
		} else {
			row.Success = true
			deleted++
			_ = s.store.AppendLog(store.RunLog{
				Trigger: "manual",
				Action:  "logout",
				Success: true,
				Message: "已批量删除账号并清理其路由绑定: " + acc.DisplayName(),
			})
		}
		results = append(results, row)
	}
	views, summary := s.buildAccountViews()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"deleted":  deleted,
		"results":  results,
		"accounts": views,
		"summary":  summary,
	})
}

func (s *Server) handleBatchRefreshTokens(w http.ResponseWriter, r *http.Request) {
	ids, ok := decodeAccountIDs(w, r)
	if !ok {
		return
	}
	if len(ids) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请至少选择一个账号"})
		return
	}
	accounts, err := s.store.ListAccounts()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "读取账号列表失败"})
		return
	}
	selected, resolveErr := resolveSelectedAccounts(accounts, ids)
	if resolveErr != "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": resolveErr})
		return
	}
	results := make([]accountBatchRow, 0, len(selected))
	refreshed := 0
	for _, acc := range selected {
		row := accountBatchRow{AccountID: acc.ID, DisplayName: acc.DisplayName()}
		if strings.TrimSpace(acc.Token) == "" {
			row.Error = "缺少登录凭据"
			results = append(results, row)
			continue
		}
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		cli := s.mgr.ForAccount(acc.ID)
		_, refreshErr := cli.RefreshToken(ctx, "manual")
		if refreshErr == nil {
			_, _, _ = cli.SyncProfile(ctx)
		}
		cancel()
		if refreshErr != nil {
			row.Error = refreshErr.Error()
		} else {
			row.Success = true
			refreshed++
		}
		results = append(results, row)
	}
	views, summary := s.buildAccountViews()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"refreshed": refreshed,
		"results":   results,
		"accounts":  views,
		"summary":   summary,
	})
}

func (s *Server) handleBatchCheckinAccounts(w http.ResponseWriter, r *http.Request) {
	ids, ok := decodeAccountIDs(w, r)
	if !ok {
		return
	}
	if len(ids) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请至少选择一个账号"})
		return
	}
	job, err := s.scheduler.StartAccountsManual(ids)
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
