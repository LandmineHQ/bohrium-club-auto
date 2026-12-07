package bohrium

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func (c *Client) uploadReaderPDF(ctx context.Context, fileName string, data []byte) (string, error) {
	auth := c.store.GetAuth()
	headers := c.wwwHeaders(auth.Token, "agent/chat-with-paper")

	// 1) Ensure "文献阅读" folder (non-fatal fallback to parentId=0 if it fails).
	var folderID int64
	if folderData, err := c.fetchBohriumData(ctx, http.MethodPost,
		c.endpoints.WWWBase+"/bohrapi/v1/literature-sage/api/v1/folder/create",
		map[string]any{
			"scene":      "reader",
			"parentId":   0,
			"folderName": "文献阅读",
		}, headers); err == nil {
		folderID = asInt64(folderData["folderId"])
		if folderID == 0 {
			folderID = asInt64(folderData["id"])
		}
	}

	// 2) Precheck / multipart init + binary upload with idempotent retry.
	// Re-running file/multipart on retry both refreshes short-lived upload tokens and
	// leverages Bohrium's MD5 deduplication (fileExist / alreadyInFolder) if a previous
	// attempt landed on Tiefblue just before a transient network/header drop.
	sum := md5.Sum(data)
	md5Hex := hex.EncodeToString(sum[:])
	size := len(data)

	q := url.Values{}
	q.Set("scene", "reader")
	q.Set("parentId", strconv.FormatInt(folderID, 10))
	q.Set("fileName", fileName)
	q.Set("md5", md5Hex)
	q.Set("size", strconv.Itoa(size))
	multipartURL := c.endpoints.WWWBase + "/bohrapi/v1/literature-sage/api/v1/file/multipart?" + q.Encode()

	const maxUploadAttempts = 3
	var (
		storagePath string
		lastErr     error
	)

	for attempt := 0; attempt < maxUploadAttempts; attempt++ {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}

		initData, err := c.fetchBohriumData(ctx, http.MethodGet, multipartURL, nil, headers)
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			lastErr = fmt.Errorf("file/multipart 预检失败: %w", err)
			if isNonRetryableUploadErr(err) {
				return "", lastErr
			}
			if !waitUploadRetry(ctx, attempt, maxUploadAttempts, c.readerPollInterval) {
				return "", ctx.Err()
			}
			continue
		}

		// Branch A: File already exists in folder -> reuse sourceUserResourceId directly.
		if asBool(initData["alreadyInFolder"]) {
			if existingID := firstStringField(initData, "userResourceId", "resourceId"); existingID != "" {
				var srcID any = existingID
				if n, err := strconv.ParseInt(existingID, 10, 64); err == nil {
					srcID = n
				}
				submitData, err := c.fetchBohriumData(ctx, http.MethodPost,
					c.endpoints.WWWBase+"/bohrapi/v1/literature-sage/api/v1/file/submit",
					map[string]any{
						"scene":                "reader",
						"parentId":             folderID,
						"sourceUserResourceId": srcID,
					}, headers)
				if err == nil {
					if id := firstStringField(submitData, "userResourceId", "resourceId"); id != "" {
						return id, nil
					}
				}
				return existingID, nil
			}
		}

		// Branch B: Upload raw binary to storage host if !fileExist (exact uploadLibraryFileApi contract).
		fileExist := asBool(initData["fileExist"])
		storagePath = asString(initData["path"])
		if fileExist {
			lastErr = nil
			break
		}

		host := strings.TrimRight(asString(initData["host"]), "/")
		uploadToken := asString(initData["token"])
		if host == "" || uploadToken == "" || storagePath == "" {
			return "", fmt.Errorf("multipart 预检未返回有效的上传凭证 (host/token/path)")
		}
		paramJSON, _ := json.Marshal(map[string]any{
			"path": storagePath,
			"option": map[string]string{
				"contentDisposition": "inline; filename=" + fileName,
				"contentType":        "application/pdf",
			},
		})
		storageParam := base64.StdEncoding.EncodeToString(paramJSON)
		upResp, err := c.http.DoTransfer(ctx, http.MethodPost, host+"/api/upload/binary", data, map[string]string{
			"Content-Type":    "application/json",
			"X-Storage-Param": storageParam,
			"Authorization":   "Bearer " + uploadToken,
			"Origin":          c.endpoints.WWWBase,
			"Referer":         c.endpoints.WWWBase + "/agent/chat-with-paper",
		})
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			lastErr = fmt.Errorf("上传二进制 PDF 失败 (第 %d/%d 次): %w", attempt+1, maxUploadAttempts, err)
			if !waitUploadRetry(ctx, attempt, maxUploadAttempts, c.readerPollInterval) {
				return "", ctx.Err()
			}
			continue
		}
		if upResp.StatusCode >= 200 && upResp.StatusCode < 300 {
			lastErr = nil
			break
		}

		lastErr = fmt.Errorf("上传二进制 PDF HTTP %d (第 %d/%d 次): %s", upResp.StatusCode, attempt+1, maxUploadAttempts, truncateText(string(upResp.Body), 180))
		if upResp.StatusCode != http.StatusRequestTimeout && upResp.StatusCode != http.StatusTooManyRequests && upResp.StatusCode < 500 {
			return "", lastErr
		}
		if !waitUploadRetry(ctx, attempt, maxUploadAttempts, c.readerPollInterval) {
			return "", ctx.Err()
		}
	}
	if lastErr != nil {
		return "", lastErr
	}

	// Step 3: Commit uploaded file via file/submit.
	submitData, err := c.fetchBohriumData(ctx, http.MethodPost,
		c.endpoints.WWWBase+"/bohrapi/v1/literature-sage/api/v1/file/submit",
		map[string]any{
			"scene":    "reader",
			"parentId": folderID,
			"fileName": fileName,
			"md5":      md5Hex,
			"size":     size,
			"mimeType": "pdf",
			"url":      storagePath,
		}, headers)
	if err != nil {
		return "", fmt.Errorf("file/submit 提交失败: %w", err)
	}
	userResourceID := firstStringField(submitData, "userResourceId", "resourceId")
	if userResourceID == "" {
		return "", fmt.Errorf("file/submit 未返回 userResourceId")
	}
	return userResourceID, nil
}

// resolveReaderKnowledgeScope resolves the knowledge-base root ("rootFolderId") of an
// uploaded reader file. The reader chat turn references the PDF through the top-level
// knowledge channel, which needs the resource's knowledge-base id rather than the
// per-entry reader id, so the web client looks it up from the file metadata before
// submitting the question.
func (c *Client) resolveReaderKnowledgeScope(ctx context.Context, userResourceID string) (string, error) {
	userResourceID = strings.TrimSpace(userResourceID)
	if userResourceID == "" {
		return "", fmt.Errorf("userResourceId is required")
	}
	auth := c.store.GetAuth()
	u := fmt.Sprintf("%s/bohrapi/v1/literature-sage/api/v1/file/detail?resourceId=%s",
		c.endpoints.WWWBase, url.QueryEscape(userResourceID))
	data, err := c.fetchBohriumData(ctx, http.MethodGet, u, nil, c.wwwHeaders(auth.Token, "agent/chat-with-paper"))
	if err != nil {
		return "", fmt.Errorf("file/detail 查询失败: %w", err)
	}
	// The response is a list; prefer the entry whose id matches the resource, and
	// fall back to the only entry when the server omits the id.
	items, _ := data["list"].([]any)
	if len(items) == 0 {
		items, _ = data["items"].([]any)
	}
	var rootFolderID string
	for _, item := range items {
		entry := asMap(item)
		if entry == nil {
			continue
		}
		if id := firstStringField(entry, "id", "userResourceId", "resourceId"); id != "" && id != userResourceID {
			continue
		}
		if rootFolderID = firstStringField(entry, "rootFolderId", "knowledgeBaseId", "knowledge_base_id"); rootFolderID != "" {
			break
		}
	}
	if rootFolderID == "" && len(items) == 1 {
		rootFolderID = firstStringField(asMap(items[0]), "rootFolderId", "knowledgeBaseId", "knowledge_base_id")
	}
	if !isPositiveDecimal(rootFolderID) {
		return "", fmt.Errorf("file/detail 未返回可用的 rootFolderId (resource=%s)", userResourceID)
	}
	return rootFolderID, nil
}

// isPositiveDecimal reports whether s is a plain base-10 integer without a sign,
// leading zero, or fraction — the shape the knowledge channel accepts.
func isPositiveDecimal(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || s[0] == '0' || s[0] == '-' || s[0] == '+' {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func isNonRetryableUploadErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "HTTP 400") ||
		strings.Contains(msg, "HTTP 401") ||
		strings.Contains(msg, "HTTP 403") ||
		strings.Contains(msg, "HTTP 404") ||
		strings.Contains(msg, "登录失效")
}

func waitUploadRetry(ctx context.Context, attempt, maxAttempts int, overrideInterval time.Duration) bool {
	if attempt >= maxAttempts-1 {
		return true
	}
	wait := 2 * time.Second
	if attempt >= 1 {
		wait = 5 * time.Second
	}
	if overrideInterval > 0 {
		wait = overrideInterval
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(wait):
		return true
	}
}

func (c *Client) registerReaderEntry(ctx context.Context, userResourceID string) (string, string, error) {
	auth := c.store.GetAuth()
	u := c.endpoints.SBCloudBase + "/api/v1/scix/reader/entries"
	payload := map[string]any{
		"entries": []map[string]any{
			{
				"source": map[string]any{
					"kind":           "knowledge_base",
					"userResourceId": userResourceID,
				},
			},
		},
	}

	type readerEntryResult struct {
		Code      int    `json:"code"`
		Error     string `json:"error"`
		Retryable *bool  `json:"retryable"`
		Entry     struct {
			ID             string `json:"id"`
			SourceRevision string `json:"sourceRevision"`
		} `json:"entry"`
	}

	var lastErr error
	const maxRegisterAttempts = 12
	for attempt := 0; attempt < maxRegisterAttempts; attempt++ {
		resp, err := c.http.DoJSON(ctx, http.MethodPost, u, payload, c.sbCloudHeaders(auth.Token, "agent/chat-with-paper"))
		if err != nil {
			lastErr = err
		} else if resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("reader/entries HTTP %d: %s", resp.StatusCode, truncateText(string(resp.Body), 180))
		} else if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return "", "", fmt.Errorf("reader/entries HTTP %d: %s", resp.StatusCode, truncateText(string(resp.Body), 180))
		} else {
			var body struct {
				Code int    `json:"code"`
				Msg  string `json:"msg"`
				Data struct {
					Results []readerEntryResult `json:"results"`
				} `json:"data"`
				Results []readerEntryResult `json:"results"`
			}
			if err := json.Unmarshal(resp.Body, &body); err != nil {
				return "", "", fmt.Errorf("解析 reader/entries 响应失败: %w", err)
			}
			if body.Code != 0 {
				return "", "", fmt.Errorf("reader/entries 返回错误 code=%d: %s", body.Code, body.Msg)
			}
			results := body.Data.Results
			if len(results) == 0 {
				results = body.Results
			}
			if len(results) > 0 && results[0].Entry.ID != "" && results[0].Code == 0 {
				return results[0].Entry.ID, results[0].Entry.SourceRevision, nil
			}
			errMsg := truncateText(string(resp.Body), 180)
			retryable := true
			if len(results) > 0 {
				if results[0].Error != "" {
					errMsg = results[0].Error
				}
				if results[0].Retryable != nil && !*results[0].Retryable {
					retryable = false
				}
			}
			lastErr = fmt.Errorf("reader/entries 登记失败: %s", errMsg)
			if !retryable {
				return "", "", lastErr
			}
		}

		if attempt < maxRegisterAttempts-1 {
			wait := 1500 * time.Millisecond
			if attempt >= 4 {
				wait = 2500 * time.Millisecond
			}
			if c.readerPollInterval > 0 {
				wait = c.readerPollInterval
			}
			select {
			case <-ctx.Done():
				return "", "", ctx.Err()
			case <-time.After(wait):
			}
		}
	}
	return "", "", lastErr
}

func parseReaderDocumentStatus(raw []byte) (kind string, detail string) {
	var parsed map[string]any
	if json.Unmarshal(raw, &parsed) != nil {
		return "", ""
	}
	obj := parsed
	if data := asMap(parsed["data"]); data != nil {
		obj = data
	}
	kind = strings.ToLower(strings.TrimSpace(asString(obj["kind"])))
	if kind == "" {
		kind = strings.ToLower(strings.TrimSpace(asString(obj["status"])))
	}
	if kind == "" {
		if prep := asMap(obj["preparation"]); prep != nil {
			kind = strings.ToLower(strings.TrimSpace(asString(prep["status"])))
			detail = strings.TrimSpace(asString(prep["error"]))
		}
	}
	if detail == "" {
		for _, m := range []map[string]any{obj, parsed} {
			for _, k := range []string{"error", "message", "msg", "reason"} {
				if s := strings.TrimSpace(asString(m[k])); s != "" {
					detail = s
					break
				}
			}
			if detail != "" {
				break
			}
		}
	}
	return kind, detail
}

// waitForReaderDocumentReady polls Bohrium's Reader document state machine until the document
// reports "ready" (proceeding immediately to the chat step) or a terminal failure state.
// Because document state is actively queried from upstream, there is no arbitrary wall-clock timeout:
// polling continues as long as upstream reports an in-progress status and ctx remains active.
func (c *Client) waitForReaderDocumentReady(ctx context.Context, entryID, sourceRev string) error {
	auth := c.store.GetAuth()
	headers := c.sbCloudHeaders(auth.Token, "agent/chat-with-paper")
	docURL := fmt.Sprintf("%s/api/v1/scix/reader/entries/%s/document", c.endpoints.SBCloudBase, url.PathEscape(entryID))

	prepareBody := map[string]any{}
	if sourceRev != "" {
		prepareBody["sourceRevision"] = sourceRev
	}

	const maxConsecutivePollErrors = 5
	consecutiveErrs := 0
	kind := ""

	for attempt := 0; ; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		// First attempt (or upgrade_required / not_started / empty status) triggers POST .../document;
		// once preparation is running, poll GET .../document?status=1 until ready or failed.
		var (
			method  string
			reqURL  string
			reqBody any
		)
		if attempt == 0 || kind == "" || kind == "upgrade_required" || kind == "not_started" {
			method = http.MethodPost
			reqURL = docURL
			reqBody = prepareBody
		} else {
			method = http.MethodGet
			reqURL = docURL + "?status=1"
			reqBody = nil
		}

		resp, err := c.http.DoJSON(ctx, method, reqURL, reqBody, headers)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			consecutiveErrs++
			if consecutiveErrs >= maxConsecutivePollErrors {
				return fmt.Errorf("连续 %d 次轮询文献状态失败: %w", consecutiveErrs, err)
			}
		} else if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return fmt.Errorf("查询文献状态鉴权失败 (HTTP %d)", resp.StatusCode)
		} else if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusUnprocessableEntity {
			return fmt.Errorf("查询文献状态失败 (HTTP %d): %s", resp.StatusCode, truncateText(string(resp.Body), 180))
		} else if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			consecutiveErrs++
			if consecutiveErrs >= maxConsecutivePollErrors {
				return fmt.Errorf("连续 %d 次轮询文献状态返回异常 HTTP %d: %s", consecutiveErrs, resp.StatusCode, truncateText(string(resp.Body), 180))
			}
		} else {
			consecutiveErrs = 0
			var detail string
			kind, detail = parseReaderDocumentStatus(resp.Body)
			switch kind {
			case "ready":
				return nil
			case "failed", "error", "unsupported", "invalid", "canceled", "cancelled":
				if detail != "" {
					return fmt.Errorf("文献解析失败 (status=%s): %s", kind, truncateText(detail, 180))
				}
				return fmt.Errorf("文献解析失败 (status=%s)", kind)
			}
		}

		wait := 2000 * time.Millisecond
		if attempt >= 4 {
			wait = 3000 * time.Millisecond
		}
		if c.readerPollInterval > 0 {
			wait = c.readerPollInterval
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}
