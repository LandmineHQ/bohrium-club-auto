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

// readerDocumentEnvelope reads the business status code of a 200 response. The upstream
// reader API answers 200 with {code, msg, data}, and code 0 is the only success value: a
// policy rejection such as a pending upgrade still arrives as HTTP 200. hasCode is false when
// the body carries no numeric code at all, which several payload shapes legitimately omit.
func readerDocumentEnvelope(raw []byte) (code int, hasCode bool, message string) {
	var parsed map[string]any
	if json.Unmarshal(raw, &parsed) != nil {
		return 0, false, ""
	}
	for _, k := range []string{"msg", "message", "error"} {
		if s := strings.TrimSpace(asString(parsed[k])); s != "" {
			message = s
			break
		}
	}
	v, ok := parsed["code"]
	if !ok {
		return 0, false, message
	}
	switch x := v.(type) {
	case float64:
		return int(x), true, message
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(x)); err == nil {
			return n, true, message
		}
	}
	return 0, false, message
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

// readerDocumentRequestTimeout bounds one status request. The upstream reader answers a single
// call well inside 30s, so a longer silence is a transport fault rather than slow preparation.
// readerDocumentReadyTimeout bounds the whole preparation: the upstream upload flow waits up to
// 15 minutes for a knowledge-base document to become ready, and an unbounded poll would keep a
// scheduled task running (and a job slot occupied) until the process restarts.
const (
	readerDocumentRequestTimeout = 30 * time.Second
	readerDocumentReadyTimeout   = 15 * time.Minute
)

// waitForReaderDocumentReady polls Bohrium's Reader document state machine until the document
// reports "ready" (proceeding immediately to the chat step) or a terminal failure state.
//
// Preparation is triggered once by POST .../document and every later poll is a GET
// .../document?status=1. A second POST is allowed only when upstream explicitly answers
// upgrade_required or not_started, and the total is capped at maxReaderPreparePosts, so an
// unparsable body or a status that never advances cannot re-submit preparation on every tick.
//
// Requests use DoJSONNoTimeout because the 45s whole-request Client.Timeout of the synchronous
// RPC client would abort a legitimately long preparation. Cancellation is layered: each request
// carries readerDocumentRequestTimeout, the loop carries readerDocumentReadyTimeout, and the
// caller's ctx can cancel either one.
func (c *Client) waitForReaderDocumentReady(ctx context.Context, entryID, sourceRev string) error {
	auth := c.store.GetAuth()
	headers := c.sbCloudHeaders(auth.Token, "agent/chat-with-paper")
	docURL := fmt.Sprintf("%s/api/v1/scix/reader/entries/%s/document", c.endpoints.SBCloudBase, url.PathEscape(entryID))

	prepareBody := map[string]any{}
	if sourceRev != "" {
		prepareBody["sourceRevision"] = sourceRev
	}

	const (
		maxConsecutivePollErrors = 5
		// One initial preparation plus one retry: the web client prepares a document once, and a
		// document that keeps reporting upgrade_required is a policy state, not a signal to
		// resubmit indefinitely.
		maxReaderPreparePosts = 2
	)

	readyCtx, cancelReady := context.WithTimeout(ctx, readerDocumentReadyTimeout)
	defer cancelReady()

	// lastState describes the most recent observed state, so a timeout explains where the
	// document was stuck instead of only reporting that time ran out.
	lastState := "unknown"
	timeoutErr := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return fmt.Errorf("等待文献解析就绪超过 %s 仍未完成（最后状态 %s）", readerDocumentReadyTimeout, lastState)
	}

	consecutiveErrs := 0
	preparePosts := 0
	kind := ""

	for attempt := 0; ; attempt++ {
		if readyCtx.Err() != nil {
			return timeoutErr()
		}

		prepare := preparePosts == 0
		if !prepare && preparePosts < maxReaderPreparePosts {
			prepare = kind == "upgrade_required" || kind == "not_started"
		}

		var (
			method  string
			reqURL  string
			reqBody any
		)
		if prepare {
			method = http.MethodPost
			reqURL = docURL
			reqBody = prepareBody
			// A POST consumes the budget before it is sent: a failed submit must not be retried
			// without limit either.
			preparePosts++
		} else {
			method = http.MethodGet
			reqURL = docURL + "?status=1"
			reqBody = nil
		}

		reqCtx, cancelReq := context.WithTimeout(readyCtx, readerDocumentRequestTimeout)
		resp, err := c.http.DoJSONNoTimeout(reqCtx, method, reqURL, reqBody, headers)
		cancelReq()
		if err != nil {
			if readyCtx.Err() != nil {
				return timeoutErr()
			}
			lastState = "transport_error"
			consecutiveErrs++
			if consecutiveErrs >= maxConsecutivePollErrors {
				return fmt.Errorf("连续 %d 次轮询文献状态失败: %w", consecutiveErrs, err)
			}
		} else if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return fmt.Errorf("查询文献状态鉴权失败 (HTTP %d)", resp.StatusCode)
		} else if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusUnprocessableEntity {
			return fmt.Errorf("查询文献状态失败 (HTTP %d): %s", resp.StatusCode, truncateText(string(resp.Body), 180))
		} else if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			lastState = fmt.Sprintf("http_%d", resp.StatusCode)
			consecutiveErrs++
			if consecutiveErrs >= maxConsecutivePollErrors {
				return fmt.Errorf("连续 %d 次轮询文献状态返回异常 HTTP %d: %s", consecutiveErrs, resp.StatusCode, truncateText(string(resp.Body), 180))
			}
		} else if code, hasCode, message := readerDocumentEnvelope(resp.Body); hasCode && code != 0 {
			// HTTP 200 with a non-zero business code is a rejection, not an empty state. Treating
			// it as "no status yet" would keep polling a request upstream already refused, and
			// treating it as success would submit the chat turn against an unprepared document.
			lastState = fmt.Sprintf("business_code_%d", code)
			consecutiveErrs++
			if consecutiveErrs >= maxConsecutivePollErrors {
				return fmt.Errorf("连续 %d 次轮询文献状态返回业务错误 code=%d: %s", consecutiveErrs, code, truncateText(message, 180))
			}
		} else {
			consecutiveErrs = 0
			var detail string
			kind, detail = parseReaderDocumentStatus(resp.Body)
			if kind == "" {
				lastState = "empty_status"
				if detail != "" {
					lastState = "empty_status: " + truncateText(detail, 120)
				}
			} else {
				lastState = kind
				if detail != "" {
					lastState = kind + ": " + truncateText(detail, 120)
				}
			}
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
		case <-readyCtx.Done():
			return timeoutErr()
		case <-time.After(wait):
		}
	}
}
