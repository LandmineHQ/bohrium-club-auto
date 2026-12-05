package server

import (
	"bytes"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/scheduler"
	"bohrium-club-auto/internal/store"
)

// transferJWT builds a synthetic brmToken whose claims ParseJWTClaims can decode.
func transferJWT(uid, org int64, exp int64) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(
		`{"exp":%d,"identity":{"userId":%d,"orgId":%d,"userType":1}}`, exp, uid, org)))
	return header + "." + payload + ".sig"
}

// stubProfile is the upstream identity reported for one synthetic token.
type stubProfile struct {
	UserID   int64
	OrgID    int64
	Nickname string
}

// transferUpstream stands in for club/www upstream while exercising batch account transfer.
type transferUpstream struct {
	srv      *httptest.Server
	profiles map[string]stubProfile
	clubOnly map[string]stubProfile

	mu          sync.Mutex
	enrolls     int
	claims      int
	taskTokens  []string
	refreshFail map[string]bool
	refreshed   map[string]string
}

func newTransferUpstream(t *testing.T, profiles map[string]stubProfile) *transferUpstream {
	t.Helper()
	up := &transferUpstream{
		profiles:    profiles,
		refreshFail: make(map[string]bool),
		refreshed:   make(map[string]string),
	}
	up.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		token := transferTokenFrom(r)

		switch {
		case r.URL.Path == "/bohrapi/v1/account/info" && r.Method == http.MethodGet:
			profile, ok := up.profile(token)
			if !ok {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"code":401,"msg":"invalid token"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"userId":   profile.UserID,
					"orgId":    profile.OrgID,
					"userName": profile.Nickname,
					"extend":   map[string]any{"nickName": profile.Nickname},
				},
			})
		case r.URL.Path == "/api/platform/session" && r.Method == http.MethodGet:
			profile, ok := up.profile(token)
			if !ok {
				profile, ok = up.clubProfile(token)
			}
			if !ok {
				_, _ = w.Write([]byte(`{"logged_in":false}`))
				return
			}
			// An already-bound session keeps CompleteLogin from calling /api/enroll, so the
			// preview-vs-import assertions can count enroll calls precisely.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"logged_in": true,
				"binding":   map[string]any{"nickname": profile.Nickname},
			})
		case r.URL.Path == "/api/enroll" && r.Method == http.MethodPost:
			up.mu.Lock()
			up.enrolls++
			up.mu.Unlock()
			_, _ = w.Write([]byte(`{"code":0}`))
		case r.URL.Path == "/platform-gateway/v1/account/refresh_token" && r.Method == http.MethodPost:
			var body struct {
				Token string `json:"token"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			up.mu.Lock()
			fail := up.refreshFail[body.Token]
			next := up.refreshed[body.Token]
			up.mu.Unlock()
			if fail {
				_, _ = w.Write([]byte(`{"code":500,"msg":"forced refresh failure"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"token": next}})
		case r.URL.Path == "/api/plaza/tasks/claim" && r.Method == http.MethodPost:
			up.mu.Lock()
			up.claims++
			up.mu.Unlock()
			_, _ = w.Write([]byte(`{"code":0}`))
		case r.URL.Path == "/api/plaza/tasks" && r.Method == http.MethodGet:
			up.mu.Lock()
			up.taskTokens = append(up.taskTokens, token)
			up.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"taskDate": "2026-01-01",
					"list": []map[string]any{
						{"id": 1, "taskKey": "bohrium_science_space_web", "titleZh": "体验玻尔科学空间「Web端」", "rewardAmount": 100, "status": 1},
						{"id": 2, "taskKey": "bohrium_science_space_client", "titleZh": "体验玻尔科学空间「客户端」", "rewardAmount": 100, "status": 1},
						{"id": 3, "taskKey": "bohrium_literature_reading", "titleZh": "体验玻尔「文献阅读」", "rewardAmount": 100, "status": 1},
						{"id": 4, "taskKey": "bohrium_academic_writing", "titleZh": "体验玻尔「学术写作」", "rewardAmount": 100, "status": 1},
					},
				},
			})
		default:
			// Balance refresh fans out over the asset endpoints; empty data keeps it warning-only.
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		}
	}))
	t.Cleanup(up.srv.Close)
	return up
}

func transferTokenFrom(r *http.Request) string {
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	}
	if cookie, err := r.Cookie("brmToken"); err == nil {
		return cookie.Value
	}
	return ""
}

func (u *transferUpstream) profile(token string) (stubProfile, bool) {
	p, ok := u.profiles[token]
	return p, ok
}

func (u *transferUpstream) clubProfile(token string) (stubProfile, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	p, ok := u.clubOnly[token]
	return p, ok
}

func (u *transferUpstream) allowClubOnly(profiles map[string]stubProfile) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.clubOnly = profiles
}

func (u *transferUpstream) setRefresh(oldToken, newToken string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.refreshed[oldToken] = newToken
}

func (u *transferUpstream) breakRefresh(token string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.refreshFail[token] = true
}

func (u *transferUpstream) enrollCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.enrolls
}

func (u *transferUpstream) claimCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.claims
}

// taskCallTokens returns the distinct tokens that queried the daily task list.
func (u *transferUpstream) taskCallTokens() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	seen := make(map[string]bool, len(u.taskTokens))
	out := make([]string, 0, len(u.taskTokens))
	for _, tk := range u.taskTokens {
		if seen[tk] {
			continue
		}
		seen[tk] = true
		out = append(out, tk)
	}
	return out
}

// transferEndpoints points every upstream base URL at the stub.
func transferEndpoints(upServer string) bohrium.Endpoints {
	return bohrium.Endpoints{
		ClubBase:     upServer,
		PlatformBase: upServer,
		WWWBase:      upServer,
		SBCloudBase:  upServer,
		AgentBase:    upServer,
		SigmaLLMBase: upServer,
	}
}

// transferDo issues an admin request; an empty password leaves the call unauthenticated.
func transferDo(srv *Server, pw, method, path string, body any) *httptest.ResponseRecorder {
	var reader *bytes.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, reader)
	if pw != "" {
		req.Header.Set("X-Admin-Password", pw)
	}
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func decodeTransferJSON(t *testing.T, rec *httptest.ResponseRecorder, out any) {
	t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
		t.Fatalf("invalid JSON response (code=%d): %v body=%s", rec.Code, err, rec.Body.String())
	}
}

func TestAccountExportCSVSelection(t *testing.T) {
	srv, st, pw := setupTestServer(t)
	up := newTransferUpstream(t, nil)
	srv.mgr.SetEndpoints(transferEndpoints(up.srv.URL))

	exp := time.Now().Add(72 * time.Hour).Unix()
	tokenA := transferJWT(4101, 5101, exp)
	tokenB := transferJWT(4102, 5102, exp)

	accA, _, err := st.UpsertAccountFromAuth(store.AuthState{
		Token: tokenA, UserID: 4101, OrgID: 5101, Nickname: "ExportAlpha",
		ExpiresAt: time.Now().Add(72 * time.Hour), LoginMethod: "token",
	}, `主力,"账号"`)
	if err != nil {
		t.Fatalf("UpsertAccountFromAuth accA: %v", err)
	}
	accB, _, err := st.UpsertAccountFromAuth(store.AuthState{
		Token: tokenB, UserID: 4102, OrgID: 5102, Nickname: "ExportBeta",
		ExpiresAt: time.Now().Add(72 * time.Hour), LoginMethod: "token",
	}, "")
	if err != nil {
		t.Fatalf("UpsertAccountFromAuth accB: %v", err)
	}

	// The export path is admin-only.
	if rec := transferDo(srv, "", http.MethodPost, "/api/accounts/export", map[string]any{}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without admin password, got %d: %s", rec.Code, rec.Body.String())
	}

	// An empty selection (explicit empty array and an absent body) exports every account.
	for _, body := range []any{map[string]any{"accountIds": []string{}}, nil} {
		rec := transferDo(srv, pw, http.MethodPost, "/api/accounts/export", body)
		if rec.Code != http.StatusOK {
			t.Fatalf("export all: code=%d body=%s", rec.Code, rec.Body.String())
		}
		var res struct {
			OK    bool   `json:"ok"`
			Count int    `json:"count"`
			CSV   string `json:"csv"`
		}
		decodeTransferJSON(t, rec, &res)
		if !res.OK || res.Count != 2 {
			t.Fatalf("expected 2 exported accounts, got %+v", res)
		}
		records, err := csv.NewReader(strings.NewReader(res.CSV)).ReadAll()
		if err != nil {
			t.Fatalf("exported CSV is not parseable: %v (%q)", err, res.CSV)
		}
		if len(records) != 3 {
			t.Fatalf("expected header plus 2 rows, got %d records: %v", len(records), records)
		}
		if strings.Join(records[0], ",") != "备注,Token" {
			t.Fatalf("unexpected CSV header: %v", records[0])
		}
		for _, record := range records[1:] {
			if record[1] != tokenA && record[1] != tokenB {
				t.Fatalf("export must carry complete tokens, got %q", record[1])
			}
		}
		if records[1][0] != `主力,"账号"` {
			t.Fatalf("expected the comma/quote label to survive quoting, got %q", records[1][0])
		}
		if records[2][0] != "" {
			t.Fatalf("an empty stored label must stay empty instead of exporting the nickname, got %q", records[2][0])
		}
	}

	// A subset exports only the selected account.
	rec := transferDo(srv, pw, http.MethodPost, "/api/accounts/export", map[string]any{"accountIds": []string{accB.ID}})
	var subset struct {
		Count int    `json:"count"`
		CSV   string `json:"csv"`
	}
	decodeTransferJSON(t, rec, &subset)
	if rec.Code != http.StatusOK || subset.Count != 1 || strings.Contains(subset.CSV, tokenA) || !strings.Contains(subset.CSV, tokenB) {
		t.Fatalf("subset export unexpected: code=%d %+v", rec.Code, subset)
	}

	// An unknown ID is a client error rather than a silent omission.
	if rec := transferDo(srv, pw, http.MethodPost, "/api/accounts/export", map[string]any{"accountIds": []string{"acc_missing"}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown account id, got %d: %s", rec.Code, rec.Body.String())
	}

	// The ordinary listing keeps its truncated token.
	listRec := transferDo(srv, pw, http.MethodGet, "/api/accounts", nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/accounts: %d %s", listRec.Code, listRec.Body.String())
	}
	if strings.Contains(listRec.Body.String(), tokenA) || strings.Contains(listRec.Body.String(), tokenB) {
		t.Fatalf("GET /api/accounts must not expose complete tokens: %s", listRec.Body.String())
	}
	if !strings.Contains(listRec.Body.String(), accA.ID) || !strings.Contains(listRec.Body.String(), accB.ID) {
		t.Fatalf("GET /api/accounts missing accounts: %s", listRec.Body.String())
	}
}

func TestAccountImportPreviewAndImport(t *testing.T) {
	srv, st, pw := setupTestServer(t)
	exp := time.Now().Add(72 * time.Hour).Unix()
	newToken := transferJWT(4202, 5202, exp)
	existingToken := transferJWT(4201, 5201, exp)
	replacementToken := transferJWT(4201, 5201, exp+3600)
	expiredToken := transferJWT(4299, 5299, time.Now().Add(-2*time.Hour).Unix())
	up := newTransferUpstream(t, map[string]stubProfile{
		existingToken:    {UserID: 4201, OrgID: 5201, Nickname: "ExistingNick"},
		replacementToken: {UserID: 4201, OrgID: 5201, Nickname: "ExistingNick"},
		newToken:         {UserID: 4202, OrgID: 5202, Nickname: "FreshNick"},
	})
	srv.mgr.SetEndpoints(transferEndpoints(up.srv.URL))

	// Pre-existing account with pool/check-in settings and a stored label.
	acc, _, err := st.UpsertAccountFromAuth(store.AuthState{
		Token: existingToken, UserID: 4201, OrgID: 5201, Nickname: "ExistingNick",
		ExpiresAt: time.Now().Add(72 * time.Hour), LoginMethod: "token",
	}, "存量备注")
	if err != nil {
		t.Fatalf("UpsertAccountFromAuth: %v", err)
	}
	poolOn, checkinOff := true, false
	if _, err := st.UpdateAccountSettings(acc.ID, nil, &poolOn, nil, &checkinOff); err != nil {
		t.Fatalf("UpdateAccountSettings: %v", err)
	}
	before, found, err := st.GetAccount(acc.ID)
	if err != nil || !found || before == nil {
		t.Fatalf("GetAccount: %v", err)
	}
	beforeLogs := len(st.GetLogs(200))

	paste := strings.Join([]string{
		"\uFEFF备注,Token",
		"," + replacementToken, // existing UID, blank label keeps the stored label
		"新账号," + newToken,      // brand-new UID
		"," + replacementToken, // duplicate UID inside this paste
		"过期," + expiredToken,   // expired token
		"坏格式,not-a-jwt",        // unparseable token
		"只有一列",                 // column mismatch
		`"未闭合,` + newToken,     // unclosed quote stops the scan
	}, "\r\n")

	// Preview must not touch SQLite or the club binding.
	prevRec := transferDo(srv, pw, http.MethodPost, "/api/accounts/import/preview", map[string]any{"text": paste})
	if prevRec.Code != http.StatusOK {
		t.Fatalf("preview: code=%d body=%s", prevRec.Code, prevRec.Body.String())
	}
	var preview struct {
		Items      []accountImportItem `json:"items"`
		ValidCount int                 `json:"validCount"`
		ErrorCount int                 `json:"errorCount"`
	}
	decodeTransferJSON(t, prevRec, &preview)
	if preview.ValidCount != 2 || preview.ErrorCount != 5 {
		t.Fatalf("unexpected preview counts: %+v", preview)
	}
	for i, item := range preview.Items {
		if item.Index != i+1 {
			t.Fatalf("preview must preserve input order at position %d, got index %d", i, item.Index)
		}
	}
	for _, item := range preview.Items {
		if item.Valid && item.UserID == 4201 {
			if !item.Existing || item.EffectiveLabel != "存量备注" {
				t.Fatalf("existing row should keep the stored label: %+v", item)
			}
		}
		if item.Valid && item.UserID == 4202 && item.EffectiveLabel != "新账号" {
			t.Fatalf("new row should use the pasted label: %+v", item)
		}
	}
	if strings.Contains(prevRec.Body.String(), newToken) || strings.Contains(prevRec.Body.String(), replacementToken) {
		t.Fatalf("preview must never echo the pasted tokens: %s", prevRec.Body.String())
	}
	if accounts, _ := st.ListAccounts(); len(accounts) != 1 {
		t.Fatalf("preview must not persist accounts, got %d", len(accounts))
	}
	afterPreview, found, err := st.GetAccount(acc.ID)
	if err != nil || !found || !reflect.DeepEqual(before, afterPreview) {
		t.Fatalf("preview changed an existing account: before=%+v after=%+v err=%v", before, afterPreview, err)
	}
	if afterLogs := len(st.GetLogs(200)); afterLogs != beforeLogs {
		t.Fatalf("preview wrote execution logs: %d -> %d", beforeLogs, afterLogs)
	}
	if got := up.enrollCount(); got != 0 {
		t.Fatalf("preview must not bind the community, observed %d enroll calls", got)
	}

	// The confirmed import applies the same text.
	impRec := transferDo(srv, pw, http.MethodPost, "/api/accounts/import", map[string]any{"text": paste})
	if impRec.Code != http.StatusOK {
		t.Fatalf("import: code=%d body=%s", impRec.Code, impRec.Body.String())
	}
	var imported struct {
		Results       []accountImportResult `json:"results"`
		ImportedCount int                   `json:"importedCount"`
		FailedCount   int                   `json:"failedCount"`
	}
	decodeTransferJSON(t, impRec, &imported)
	if imported.ImportedCount != 2 || imported.FailedCount != 5 || len(imported.Results) != 7 {
		t.Fatalf("unexpected import outcome: %+v", imported)
	}
	for i, res := range imported.Results {
		if res.Index != i+1 {
			t.Fatalf("import must preserve input order at position %d, got index %d", i, res.Index)
		}
		if res.Index >= 3 {
			if res.Success || res.Error == "" {
				t.Fatalf("invalid row %d must carry a per-row error: %+v", res.Index, res)
			}
		}
	}
	if strings.Contains(impRec.Body.String(), newToken) || strings.Contains(impRec.Body.String(), replacementToken) {
		t.Fatalf("import response must never echo the pasted tokens: %s", impRec.Body.String())
	}

	// The existing account keeps its settings and storeId while the label persists for a blank paste.
	updated, _, err := st.GetAccount(acc.ID)
	if err != nil || updated == nil {
		t.Fatalf("GetAccount after import: %v", err)
	}
	if updated.Token != replacementToken {
		t.Fatalf("existing account token was not replaced by the imported credential: %q", updated.Token)
	}
	if !updated.PoolEnabled || updated.CheckinEnabled {
		t.Fatalf("existing account pool/check-in settings must survive an import: %+v", updated)
	}
	if updated.StoreID != before.StoreID || updated.StoreID == "" {
		t.Fatalf("existing account storeId must survive: %q vs %q", updated.StoreID, before.StoreID)
	}
	if updated.Label != "存量备注" {
		t.Fatalf("blank pasted label must keep the stored label, got %q", updated.Label)
	}

	fresh, found, err := st.GetAccountByUserID(4202)
	if err != nil || !found || fresh == nil {
		t.Fatalf("new account was not stored: %v", err)
	}
	if fresh.PoolEnabled || !fresh.CheckinEnabled {
		t.Fatalf("new accounts must default to poolEnabled=false and checkinEnabled=true: %+v", fresh)
	}
	if fresh.StoreID == "" || fresh.StoreID == updated.StoreID {
		t.Fatalf("new account needs an isolated storeId, got %q", fresh.StoreID)
	}
	if fresh.Label != "新账号" {
		t.Fatalf("new account should keep the pasted label, got %q", fresh.Label)
	}

	// No token may reach the execution log.
	logs := st.GetLogs(200)
	for _, entry := range logs {
		if strings.Contains(entry.Message, newToken) || strings.Contains(entry.Message, replacementToken) {
			t.Fatalf("execution log leaked a credential: %+v", entry)
		}
	}
}

func TestAccountImportRejectsUnconfirmedToken(t *testing.T) {
	srv, st, pw := setupTestServer(t)
	exp := time.Now().Add(72 * time.Hour).Unix()
	oldToken := transferJWT(4501, 5501, exp)
	unconfirmedToken := transferJWT(4501, 5501, exp+3600)
	up := newTransferUpstream(t, nil)
	srv.mgr.SetEndpoints(transferEndpoints(up.srv.URL))

	acc, _, err := st.UpsertAccountFromAuth(store.AuthState{
		Token: oldToken, UserID: 4501, OrgID: 5501, Nickname: "ProtectedNick",
		ExpiresAt: time.Now().Add(72 * time.Hour), LoginMethod: "token",
	}, "受保护备注")
	if err != nil {
		t.Fatalf("UpsertAccountFromAuth: %v", err)
	}
	poolOn, checkinOff := true, false
	if _, err := st.UpdateAccountSettings(acc.ID, nil, &poolOn, nil, &checkinOff); err != nil {
		t.Fatalf("UpdateAccountSettings: %v", err)
	}
	before, found, err := st.GetAccount(acc.ID)
	if err != nil || !found || before == nil {
		t.Fatalf("GetAccount: %v", err)
	}
	paste := "覆盖备注," + unconfirmedToken

	preview := transferDo(srv, pw, http.MethodPost, "/api/accounts/import/preview", map[string]any{"text": paste})
	if preview.Code != http.StatusOK {
		t.Fatalf("preview: code=%d body=%s", preview.Code, preview.Body.String())
	}
	var prev struct {
		Items      []accountImportItem `json:"items"`
		ValidCount int                 `json:"validCount"`
		ErrorCount int                 `json:"errorCount"`
	}
	decodeTransferJSON(t, preview, &prev)
	if prev.ValidCount != 0 || prev.ErrorCount != 1 || len(prev.Items) != 1 || prev.Items[0].Valid {
		t.Fatalf("an unconfirmed future token must not preview as valid: %+v", prev)
	}
	if strings.Contains(preview.Body.String(), unconfirmedToken) {
		t.Fatalf("preview echoed the unconfirmed token: %s", preview.Body.String())
	}

	imported := transferDo(srv, pw, http.MethodPost, "/api/accounts/import", map[string]any{"text": paste})
	if imported.Code != http.StatusOK {
		t.Fatalf("import: code=%d body=%s", imported.Code, imported.Body.String())
	}
	var imp struct {
		Results       []accountImportResult `json:"results"`
		ImportedCount int                   `json:"importedCount"`
		FailedCount   int                   `json:"failedCount"`
	}
	decodeTransferJSON(t, imported, &imp)
	if imp.ImportedCount != 0 || imp.FailedCount != 1 || len(imp.Results) != 1 || imp.Results[0].Success {
		t.Fatalf("an unconfirmed token must not import: %+v", imp)
	}
	if strings.Contains(imported.Body.String(), unconfirmedToken) {
		t.Fatalf("import response echoed the unconfirmed token: %s", imported.Body.String())
	}

	after, found, err := st.GetAccount(acc.ID)
	if err != nil || !found || after == nil {
		t.Fatalf("existing account disappeared: found=%v err=%v", found, err)
	}
	if after.Token != before.Token || after.Label != before.Label || after.PoolEnabled != before.PoolEnabled ||
		after.CheckinEnabled != before.CheckinEnabled || after.StoreID != before.StoreID {
		t.Fatalf("rejected import changed the existing account: before=%+v after=%+v", before, after)
	}
	if accounts, _ := st.ListAccounts(); len(accounts) != 1 {
		t.Fatalf("rejected import changed the account count: %d", len(accounts))
	}
}

func TestAccountImportAllowsClubOnlyIdentity(t *testing.T) {
	srv, st, pw := setupTestServer(t)
	exp := time.Now().Add(72 * time.Hour).Unix()
	clubToken := transferJWT(4502, 5502, exp)
	up := newTransferUpstream(t, nil)
	up.allowClubOnly(map[string]stubProfile{
		clubToken: {UserID: 4502, OrgID: 5502, Nickname: "ClubNick"},
	})
	srv.mgr.SetEndpoints(transferEndpoints(up.srv.URL))
	paste := "Club账号," + clubToken

	preview := transferDo(srv, pw, http.MethodPost, "/api/accounts/import/preview", map[string]any{"text": paste})
	var prev struct {
		Items      []accountImportItem `json:"items"`
		ValidCount int                 `json:"validCount"`
	}
	decodeTransferJSON(t, preview, &prev)
	if preview.Code != http.StatusOK || prev.ValidCount != 1 || len(prev.Items) != 1 || prev.Items[0].UserID != 4502 {
		t.Fatalf("club-confirmed token should preview as valid: code=%d %+v", preview.Code, prev)
	}

	imported := transferDo(srv, pw, http.MethodPost, "/api/accounts/import", map[string]any{"text": paste})
	var imp struct {
		Results       []accountImportResult `json:"results"`
		ImportedCount int                   `json:"importedCount"`
	}
	decodeTransferJSON(t, imported, &imp)
	if imported.Code != http.StatusOK || imp.ImportedCount != 1 || len(imp.Results) != 1 || !imp.Results[0].Success {
		t.Fatalf("club-confirmed token should import: code=%d %+v", imported.Code, imp)
	}
	fresh, found, err := st.GetAccountByUserID(4502)
	if err != nil || !found || fresh == nil {
		t.Fatalf("club-confirmed account was not stored: %v", err)
	}
	if fresh.PoolEnabled || !fresh.CheckinEnabled || fresh.StoreID == "" {
		t.Fatalf("new account defaults are wrong: %+v", fresh)
	}
}

func TestAccountTransferEndpointsRequireAdmin(t *testing.T) {
	srv, _, _ := setupTestServer(t)
	cases := []struct {
		path string
		body any
	}{
		{path: "/api/accounts/export", body: map[string]any{}},
		{path: "/api/accounts/import/preview", body: map[string]any{"text": "a,b"}},
		{path: "/api/accounts/import", body: map[string]any{"text": "a,b"}},
		{path: "/api/accounts/batch/delete", body: map[string]any{"accountIds": []string{"acc_x"}}},
		{path: "/api/accounts/batch/refresh-token", body: map[string]any{"accountIds": []string{"acc_x"}}},
		{path: "/api/accounts/batch/checkin", body: map[string]any{"accountIds": []string{"acc_x"}}},
	}
	for _, tc := range cases {
		rec := transferDo(srv, "", http.MethodPost, tc.path, tc.body)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s must require admin auth, got %d: %s", tc.path, rec.Code, rec.Body.String())
		}
	}
}

func TestParseAccountCSVSkipsBlankRecordsBeforeHeader(t *testing.T) {
	rows, failures := parseAccountCSV("  \r\n,\r\n备注,Token\r\n甲,aaa.bbb.ccc\r\n")
	if len(failures) != 0 || len(rows) != 1 {
		t.Fatalf("unexpected parse result: rows=%+v failures=%+v", rows, failures)
	}
	if rows[0].Index != 1 || rows[0].Label != "甲" || rows[0].Token != "aaa.bbb.ccc" {
		t.Fatalf("header must not be consumed by a blank leading record: %+v", rows[0])
	}
}

func TestAccountImportPayloadValidation(t *testing.T) {
	srv, st, pw := setupTestServer(t)
	up := newTransferUpstream(t, nil)
	srv.mgr.SetEndpoints(transferEndpoints(up.srv.URL))

	manyRows := func(n int) string {
		var sb strings.Builder
		for i := 0; i < n; i++ {
			fmt.Fprintf(&sb, "账号%d,token-%d\n", i+1, i+1)
		}
		return sb.String()
	}

	cases := []struct {
		name string
		body any
	}{
		{name: "empty text", body: map[string]any{"text": "   \n  "}},
		{name: "header only", body: map[string]any{"text": "备注,Token\n"}},
		{name: "too many rows", body: map[string]any{"text": manyRows(maxAccountImportRows + 1)}},
		{name: "oversized body", body: map[string]any{"text": strings.Repeat("a", maxAccountTransferBodyBytes)}},
	}
	for _, tc := range cases {
		rec := transferDo(srv, pw, http.MethodPost, "/api/accounts/import/preview", tc.body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: expected 400, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
	}
	if accounts, _ := st.ListAccounts(); len(accounts) != 0 {
		t.Fatalf("rejected payloads must not persist accounts, got %d", len(accounts))
	}

	// A malformed quote is a row-level error, not a discarded batch.
	rec := transferDo(srv, pw, http.MethodPost, "/api/accounts/import/preview", map[string]any{
		"text": "备注,Token\n\"未闭合,abc.def.ghi\n",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("malformed quote preview: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var res struct {
		Items      []accountImportItem `json:"items"`
		ErrorCount int                 `json:"errorCount"`
	}
	decodeTransferJSON(t, rec, &res)
	if res.ErrorCount != 1 || len(res.Items) != 1 || !strings.Contains(res.Items[0].Error, "CSV 格式错误") {
		t.Fatalf("expected one CSV format error, got %+v", res)
	}
}

func TestAccountBatchDeleteAndRefresh(t *testing.T) {
	srv, st, pw := setupTestServer(t)
	exp := time.Now().Add(72 * time.Hour).Unix()
	up := newTransferUpstream(t, nil)
	srv.mgr.SetEndpoints(transferEndpoints(up.srv.URL))

	keepToken := transferJWT(4301, 5301, exp)
	deleteToken := transferJWT(4302, 5302, exp)
	failToken := transferJWT(4303, 5303, exp)
	for _, spec := range []struct {
		token string
		uid   int64
		org   int64
		label string
		nick  string
	}{
		{keepToken, 4301, 5301, "Keep", "KeepNick"},
		{deleteToken, 4302, 5302, "Delete", "DeleteNick"},
		{failToken, 4303, 5303, "Fail", "FailNick"},
	} {
		if _, _, err := st.UpsertAccountFromAuth(store.AuthState{
			Token: spec.token, UserID: spec.uid, OrgID: spec.org, Nickname: spec.nick,
			ExpiresAt: time.Now().Add(72 * time.Hour), LoginMethod: "token",
		}, spec.label); err != nil {
			t.Fatalf("UpsertAccountFromAuth %s: %v", spec.label, err)
		}
	}
	keepID := fmt.Sprintf("acc_u%d", 4301)
	deleteID := fmt.Sprintf("acc_u%d", 4302)
	failID := fmt.Sprintf("acc_u%d", 4303)

	// Refresh: one success, one forced upstream failure.
	keepRefreshedToken := transferJWT(4301, 5301, time.Now().Add(96*time.Hour).Unix())
	failedReplacementToken := transferJWT(4303, 5303, time.Now().Add(96*time.Hour).Unix())
	up.setRefresh(failToken, failedReplacementToken)
	up.breakRefresh(failToken)
	up.setRefresh(deleteToken, deleteToken)
	up.setRefresh(keepToken, keepRefreshedToken)

	rec := transferDo(srv, pw, http.MethodPost, "/api/accounts/batch/refresh-token", map[string]any{
		"accountIds": []string{keepID, failID},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("batch refresh: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var refreshRes struct {
		Refreshed int               `json:"refreshed"`
		Results   []accountBatchRow `json:"results"`
	}
	decodeTransferJSON(t, rec, &refreshRes)
	if refreshRes.Refreshed != 1 || len(refreshRes.Results) != 2 {
		t.Fatalf("expected 1 refreshed of 2, got %+v", refreshRes)
	}
	for _, row := range refreshRes.Results {
		if row.AccountID == failID && (row.Success || row.Error == "") {
			t.Fatalf("forced refresh failure must be reported per row: %+v", row)
		}
		if row.AccountID == keepID && !row.Success {
			t.Fatalf("expected the healthy account to refresh: %+v", row)
		}
	}
	keepAfter, _, err := st.GetAccount(keepID)
	if err != nil || keepAfter == nil || keepAfter.Token != keepRefreshedToken {
		t.Fatalf("successful refresh must persist the returned token: %+v err=%v", keepAfter, err)
	}
	failAfter, _, err := st.GetAccount(failID)
	if err != nil || failAfter == nil || failAfter.Token != failToken {
		t.Fatalf("failed refresh must not persist the replacement token: %+v err=%v", failAfter, err)
	}
	if rec := transferDo(srv, pw, http.MethodPost, "/api/accounts/batch/refresh-token", map[string]any{"accountIds": []string{}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty refresh selection must be rejected, got %d", rec.Code)
	}

	// Delete: an unknown ID changes nothing.
	before, _ := st.ListAccounts()
	if rec := transferDo(srv, pw, http.MethodPost, "/api/accounts/batch/delete", map[string]any{
		"accountIds": []string{deleteID, "acc_missing"},
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown id delete: expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	if after, _ := st.ListAccounts(); len(after) != len(before) {
		t.Fatalf("a rejected delete must not remove accounts: %d -> %d", len(before), len(after))
	}
	if rec := transferDo(srv, pw, http.MethodPost, "/api/accounts/batch/delete", map[string]any{"accountIds": []string{}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty delete selection must be rejected, got %d", rec.Code)
	}

	rec = transferDo(srv, pw, http.MethodPost, "/api/accounts/batch/delete", map[string]any{"accountIds": []string{deleteID}})
	if rec.Code != http.StatusOK {
		t.Fatalf("batch delete: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var deleteRes struct {
		Deleted int               `json:"deleted"`
		Results []accountBatchRow `json:"results"`
	}
	decodeTransferJSON(t, rec, &deleteRes)
	if deleteRes.Deleted != 1 || len(deleteRes.Results) != 1 || !deleteRes.Results[0].Success {
		t.Fatalf("unexpected delete outcome: %+v", deleteRes)
	}
	if _, found, _ := st.GetAccount(deleteID); found {
		t.Fatalf("deleted account still present")
	}
	if _, found, _ := st.GetAccount(keepID); !found {
		t.Fatalf("unselected account was removed")
	}
	if _, found, _ := st.GetAccount(failID); !found {
		t.Fatalf("unselected account was removed")
	}
}

func TestAccountRefreshDoesNotResurrectDeletedAccount(t *testing.T) {
	srv, st, pw := setupTestServer(t)
	exp := time.Now().Add(72 * time.Hour).Unix()
	oldToken := transferJWT(4601, 5601, exp)
	newToken := transferJWT(4601, 5601, exp+3600)
	accountID := "acc_u4601"

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	var startedOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	srv.mgr.SetEndpoints(transferEndpoints(startRefreshStub(t, newToken, started, &startedOnce, release).URL))
	if _, _, err := st.UpsertAccountFromAuth(store.AuthState{
		Token: oldToken, UserID: 4601, OrgID: 5601, Nickname: "DeletingNick",
		ExpiresAt: time.Now().Add(72 * time.Hour), LoginMethod: "token",
	}, "DeleteRace"); err != nil {
		t.Fatalf("UpsertAccountFromAuth: %v", err)
	}
	if err := st.UpsertSessionBinding(store.SessionBinding{
		SessionHash: "sess-delete-race",
		AccountID:   accountID,
		ModelHint:   "test-model",
		CreatedAt:   time.Now().UTC(),
		LastUsedAt:  time.Now().UTC(),
		ExpiresAt:   time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("UpsertSessionBinding: %v", err)
	}

	type refreshOutcome struct {
		rec *httptest.ResponseRecorder
	}
	outcome := make(chan refreshOutcome, 1)
	go func() {
		outcome <- refreshOutcome{rec: transferDo(srv, pw, http.MethodPost, "/api/accounts/batch/refresh-token", map[string]any{
			"accountIds": []string{accountID},
		})}
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("refresh request never reached the upstream stub")
	}
	if rec := transferDo(srv, pw, http.MethodDelete, "/api/accounts/"+accountID, nil); rec.Code != http.StatusOK {
		t.Fatalf("delete while refresh is in flight: code=%d body=%s", rec.Code, rec.Body.String())
	}
	releaseOnce.Do(func() { close(release) })

	var rec *httptest.ResponseRecorder
	select {
	case got := <-outcome:
		rec = got.rec
	case <-time.After(5 * time.Second):
		t.Fatal("batch refresh did not return after the upstream was released")
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected batch refresh status: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var res struct {
		Refreshed int               `json:"refreshed"`
		Results   []accountBatchRow `json:"results"`
	}
	decodeTransferJSON(t, rec, &res)
	if res.Refreshed != 0 || len(res.Results) != 1 || res.Results[0].Success || res.Results[0].Error == "" {
		t.Fatalf("a refresh losing the deletion race must fail its row: %+v", res)
	}
	if strings.Contains(rec.Body.String(), newToken) {
		t.Fatalf("refresh response leaked the replacement token: %s", rec.Body.String())
	}
	if _, found, err := st.GetAccount(accountID); err != nil || found {
		t.Fatalf("deleted account was resurrected by refresh: found=%v err=%v", found, err)
	}
	if _, found, err := st.GetSessionBinding("sess-delete-race", time.Now().UTC()); err != nil || found {
		t.Fatalf("deleted account's binding was resurrected: found=%v err=%v", found, err)
	}
	if accounts, _ := st.ListAccounts(); len(accounts) != 0 {
		t.Fatalf("refresh recreated a deleted account: %+v", accounts)
	}
}

func startRefreshStub(t *testing.T, newToken string, started chan struct{}, startedOnce *sync.Once, release chan struct{}) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/platform-gateway/v1/account/refresh_token" && r.Method == http.MethodPost:
			startedOnce.Do(func() { started <- struct{}{} })
			<-release
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"token": newToken}})
		case r.URL.Path == "/bohrapi/v1/account/info" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"code":401}`))
		case r.URL.Path == "/api/platform/session" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"logged_in":false}`))
		default:
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestAccountBatchCheckinOnlySelectedAccounts(t *testing.T) {
	srv, st, pw := setupTestServer(t)
	exp := time.Now().Add(72 * time.Hour).Unix()

	enabledToken := transferJWT(4401, 5401, exp)
	pausedToken := transferJWT(4402, 5402, exp)
	unselectedToken := transferJWT(4403, 5403, exp)
	up := newTransferUpstream(t, map[string]stubProfile{
		enabledToken:    {UserID: 4401, OrgID: 5401, Nickname: "EnabledNick"},
		pausedToken:     {UserID: 4402, OrgID: 5402, Nickname: "PausedNick"},
		unselectedToken: {UserID: 4403, OrgID: 5403, Nickname: "UnselectedNick"},
	})
	srv.mgr.SetEndpoints(transferEndpoints(up.srv.URL))

	// Tasks are already complete upstream and claiming is disabled, so no chat/PDF flow starts.
	if _, err := srv.cfg.Update(func(c *config.Config) error {
		c.Schedule.AutoClaim = false
		c.TaskDelaySec = 0
		return nil
	}); err != nil {
		t.Fatalf("cfg.Update: %v", err)
	}

	for _, spec := range []struct {
		token string
		uid   int64
		org   int64
		label string
		nick  string
	}{
		{enabledToken, 4401, 5401, "Enabled", "EnabledNick"},
		{pausedToken, 4402, 5402, "Paused", "PausedNick"},
		{unselectedToken, 4403, 5403, "Unselected", "UnselectedNick"},
	} {
		if _, _, err := st.UpsertAccountFromAuth(store.AuthState{
			Token: spec.token, UserID: spec.uid, OrgID: spec.org, Nickname: spec.nick,
			ExpiresAt: time.Now().Add(72 * time.Hour), LoginMethod: "token",
		}, spec.label); err != nil {
			t.Fatalf("UpsertAccountFromAuth %s: %v", spec.label, err)
		}
	}
	pausedID := fmt.Sprintf("acc_u%d", 4402)
	checkinOff := false
	if _, err := st.UpdateAccountSettings(pausedID, nil, nil, nil, &checkinOff); err != nil {
		t.Fatalf("UpdateAccountSettings: %v", err)
	}

	enabledID := fmt.Sprintf("acc_u%d", 4401)
	unselectedID := fmt.Sprintf("acc_u%d", 4403)

	rec := transferDo(srv, pw, http.MethodPost, "/api/accounts/batch/checkin", map[string]any{
		"accountIds": []string{enabledID, pausedID},
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("batch checkin: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var start struct {
		Async bool              `json:"async"`
		Job   scheduler.TaskJob `json:"job"`
	}
	decodeTransferJSON(t, rec, &start)
	if !start.Async || start.Job.ID == "" {
		t.Fatalf("expected an async job, got %+v", start)
	}

	var final scheduler.TaskJob
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		pollRec := transferDo(srv, pw, http.MethodGet, "/api/tasks/jobs/"+start.Job.ID, nil)
		if pollRec.Code != http.StatusOK {
			t.Fatalf("poll job: code=%d body=%s", pollRec.Code, pollRec.Body.String())
		}
		var poll struct {
			Job scheduler.TaskJob `json:"job"`
		}
		decodeTransferJSON(t, pollRec, &poll)
		if poll.Job.Status == "completed" || poll.Job.Status == "failed" {
			final = poll.Job
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if final.Status != "completed" {
		t.Fatalf("selected batch did not complete: %+v", final)
	}

	if len(final.AllRes) != 2 {
		t.Fatalf("selected batch must return exactly the two selected accounts: %+v", final.AllRes)
	}
	successByID := make(map[string]bool, len(final.AllRes))
	skippedByID := make(map[string]bool, len(final.AllRes))
	for _, item := range final.AllRes {
		successByID[item.AccountID] = item.Success
		skippedByID[item.AccountID] = item.Skipped
	}
	if !successByID[enabledID] {
		t.Fatalf("enabled selected account should succeed: %+v", final.AllRes)
	}
	if !skippedByID[pausedID] {
		t.Fatalf("paused selected account should be reported as skipped: %+v", final.AllRes)
	}
	if _, ok := successByID[unselectedID]; ok {
		t.Fatalf("unselected account must not run: %+v", final.AllRes)
	}

	// Only the enabled selected account may reach the daily task endpoint.
	seen := up.taskCallTokens()
	if len(seen) != 1 || seen[0] != enabledToken {
		t.Fatalf("expected only the enabled account to query tasks, got %d tokens", len(seen))
	}
	if got := up.claimCount(); got != 0 {
		t.Fatalf("autoClaim is disabled, yet %d claim calls were made", got)
	}

	if rec := transferDo(srv, pw, http.MethodPost, "/api/accounts/batch/checkin", map[string]any{"accountIds": []string{}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty checkin selection must be rejected, got %d", rec.Code)
	}
	if rec := transferDo(srv, pw, http.MethodPost, "/api/accounts/batch/checkin", map[string]any{"accountIds": []string{"acc_missing"}}); rec.Code != http.StatusConflict {
		t.Fatalf("unknown id checkin must report a conflict, got %d: %s", rec.Code, rec.Body.String())
	}
}
