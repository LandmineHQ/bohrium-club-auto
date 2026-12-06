package openai

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/config"
)

// Capture policies for failed requests.
const (
	captureOff     = "off"
	captureSummary = "summary"
	captureFull    = "full"

	// defaultCaptureMaxBytes mirrors the configuration default so a Gateway built
	// without a config manager still retains a full diagnostic body.
	defaultCaptureMaxBytes = config.DefaultErrorCaptureMaxBytes
	upstreamExcerptLimit   = 16 * 1024
	inlineStringLimit      = 512
)

type imageRef struct {
	Path   string `json:"path"`
	Kind   string `json:"kind"`
	Mime   string `json:"mime,omitempty"`
	Bytes  int    `json:"bytes,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}

type requestShape struct {
	Model           string     `json:"model,omitempty"`
	Stream          bool       `json:"stream"`
	MessageCount    int        `json:"message_count,omitempty"`
	Roles           []string   `json:"roles,omitempty"`
	InputItems      int        `json:"input_items,omitempty"`
	ToolCount       int        `json:"tool_count,omitempty"`
	ToolChoice      string     `json:"tool_choice,omitempty"`
	MaxTokens       int        `json:"max_tokens,omitempty"`
	ReasoningEffort string     `json:"reasoning_effort,omitempty"`
	Instructions    bool       `json:"instructions,omitempty"`
	Images          []imageRef `json:"images,omitempty"`
}

type inboundCapture struct {
	Method        string        `json:"method"`
	Path          string        `json:"path"`
	Query         string        `json:"query,omitempty"`
	UserAgent     string        `json:"user_agent,omitempty"`
	ContentType   string        `json:"content_type,omitempty"`
	ContentLength int64         `json:"content_length"`
	BodyBytes     int           `json:"body_bytes"`
	BodySHA256    string        `json:"body_sha256,omitempty"`
	Truncated     bool          `json:"truncated,omitempty"`
	AuthPresent   bool          `json:"auth_present"`
	Parsed        *requestShape `json:"parsed,omitempty"`
	BodyExcerpt   string        `json:"body_excerpt,omitempty"`
}

type upstreamRequestCapture struct {
	Path           string     `json:"path"`
	PayloadBytes   int        `json:"payload_bytes"`
	PayloadSHA256  string     `json:"payload_sha256,omitempty"`
	Stream         bool       `json:"stream"`
	SessionID      string     `json:"session_id,omitempty"`
	RunID          string     `json:"run_id,omitempty"`
	CallID         string     `json:"call_id,omitempty"`
	Purpose        string     `json:"purpose,omitempty"`
	Traceparent    string     `json:"traceparent,omitempty"`
	Images         []imageRef `json:"images,omitempty"`
	Truncated      bool       `json:"truncated,omitempty"`
	PayloadExcerpt string     `json:"payload_excerpt,omitempty"`
}

type upstreamResponseCapture struct {
	Status      int    `json:"status"`
	RequestID   string `json:"request_id,omitempty"`
	ContentType string `json:"content_type,omitempty"`
	RetryAfter  string `json:"retry_after,omitempty"`
	BodyExcerpt string `json:"body_excerpt,omitempty"`
	Truncated   bool   `json:"truncated,omitempty"`
}

type attemptRecord struct {
	Attempt        int    `json:"attempt"`
	AccountID      string `json:"account_id,omitempty"`
	AccountLabel   string `json:"account_label,omitempty"`
	RoutingMode    string `json:"routing_mode,omitempty"`
	UpstreamAPI    string `json:"upstream_api,omitempty"`
	Model          string `json:"model,omitempty"`
	Status         int    `json:"status"`
	Origin         string `json:"origin"`
	Stage          string `json:"stage"`
	Code           string `json:"code"`
	UpstreamStatus int    `json:"upstream_status,omitempty"`
	UpstreamCode   string `json:"upstream_code,omitempty"`
	DurationMs     int64  `json:"duration_ms"`
	Detail         string `json:"detail,omitempty"`
}

// capturePolicy reports the evidence policy for failed requests.
func (g *Gateway) capturePolicy() (mode string, maxBytes int) {
	if g == nil || g.cfg == nil {
		return captureFull, defaultCaptureMaxBytes
	}
	gw := g.cfg.Get().Gateway
	return gw.ErrorCaptureMode(), gw.ErrorCaptureLimit()
}

// inboundMeta is the request metadata retained until a failure needs it. Keeping
// only these fields (plus the already-read body) makes capture free on the
// success path.
type inboundMeta struct {
	Method        string
	Path          string
	Query         string
	UserAgent     string
	ContentType   string
	ContentLength int64
	AuthPresent   bool
}

func inboundMetaFromRequest(r *http.Request) inboundMeta {
	if r == nil {
		return inboundMeta{}
	}
	return inboundMeta{
		Method:        r.Method,
		Path:          r.URL.Path,
		Query:         r.URL.RawQuery,
		UserAgent:     strings.TrimSpace(r.Header.Get("User-Agent")),
		ContentType:   strings.TrimSpace(r.Header.Get("Content-Type")),
		ContentLength: r.ContentLength,
		AuthPresent:   strings.TrimSpace(r.Header.Get("Authorization")) != "" || strings.TrimSpace(r.Header.Get("x-api-key")) != "",
	}
}

// newUpstreamRequestCapture summarizes the exact payload sent upstream, with
// images and long strings redacted.
func newUpstreamRequestCapture(subPath string, payload []byte, execHeader, traceparent, mode string, maxBytes int) *upstreamRequestCapture {
	if mode == captureOff {
		return nil
	}
	capture := &upstreamRequestCapture{
		Path:          subPath,
		PayloadBytes:  len(payload),
		Traceparent:   traceparent,
		PayloadSHA256: sha256Hex(payload),
	}
	if parsedExec, ok := bohrium.ParseSciXExecutionHeader(execHeader); ok {
		capture.SessionID = strings.TrimSpace(parsedExec.SessionID)
		capture.RunID = strings.TrimSpace(parsedExec.RunID)
		capture.CallID = strings.TrimSpace(parsedExec.CallID)
		capture.Purpose = strings.TrimSpace(parsedExec.Purpose)
	}
	var parsed any
	if json.Unmarshal(payload, &parsed) == nil {
		if obj, ok := parsed.(map[string]any); ok {
			if v, ok := obj["stream"].(bool); ok {
				capture.Stream = v
			}
		}
		capture.Images = collectImageRefs(parsed)
		if mode == captureFull {
			capture.PayloadExcerpt, capture.Truncated = encodeBoundedJSON(redactJSONValue(parsed, ""), maxBytes)
		}
	}
	return capture
}

// buildInboundCapture summarizes the caller request and, in "full" mode, keeps a
// redacted copy of the body. It runs only after a failure is known, so a
// successful request never pays for parsing or re-marshalling its payload.
func buildInboundCapture(r *http.Request, body []byte, mode string, maxBytes int) *inboundCapture {
	return newInboundCapture(inboundMetaFromRequest(r), body, mode, maxBytes)
}

// dataURIPattern matches an inline data URI carrying an embedded payload.
var dataURIPattern = regexp.MustCompile(`data:[A-Za-z0-9.+/\-]+(?:;[A-Za-z0-9.+=\-]+)*;base64,[A-Za-z0-9+/=\s]+`)

// binaryRunPattern matches a long base64-like run that carries no data: prefix,
// such as b64_json payloads, file_data blobs, and tool-returned binaries.
var binaryRunPattern = regexp.MustCompile(`[A-Za-z0-9+/]{256,}={0,2}`)

// credentialParamPattern matches query parameters that must never be stored.
var credentialParamPattern = regexp.MustCompile(`(?i)(api[_-]?key|key|token|secret|password|passwd|auth|signature|sig|credential)`)

// redactStringValue removes inline binary payloads from any string value,
// independent of which key carries them. Key-based redaction alone misses
// file_data, source.data, b64_json, and tool results that embed a data URI.
func redactStringValue(s string) string {
	if strings.HasPrefix(s, "data:") {
		if mime, size, ok := decodeDataURI(s); ok && size > 0 {
			return fmt.Sprintf("[data: %s %d bytes]", fallbackString(mime, "binary"), size)
		}
		return "[data: payload elided]"
	}
	if strings.Contains(s, "data:image/") || strings.Contains(s, ";base64,") {
		s = dataURIPattern.ReplaceAllStringFunc(s, func(match string) string {
			if mime, size, ok := decodeDataURI(match); ok && size > 0 {
				return fmt.Sprintf("[data: %s %d bytes]", fallbackString(mime, "binary"), size)
			}
			return "[data: payload elided]"
		})
	}
	if binaryRunPattern.MatchString(s) {
		s = binaryRunPattern.ReplaceAllString(s, "[binary payload elided]")
	}
	return truncateText(redactURLsInText(s), inlineStringLimit)
}

var embeddedURLPattern = regexp.MustCompile(`(?i)https?://[^[:space:]"'<>]+`)

const maxNestedURLRedactionDepth = 8

func redactURLString(raw string) string {
	return redactURLStringDepth(raw, 0)
}

func redactURLStringDepth(raw string, depth int) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return raw
	}
	changed := false
	if u.User != nil {
		u.User = url.User("[redacted]")
		changed = true
	}
	if u.RawQuery != "" {
		redactedQuery := redactQueryDepth(u.RawQuery, depth+1)
		if redactedQuery != u.RawQuery {
			u.RawQuery = redactedQuery
			changed = true
		}
	}
	if !changed {
		return raw
	}
	return u.String()
}

func redactQuery(rawQuery string) string {
	return redactQueryDepth(rawQuery, 0)
}

func redactQueryDepth(rawQuery string, depth int) string {
	if strings.TrimSpace(rawQuery) == "" {
		return ""
	}
	var out strings.Builder
	for start := 0; start < len(rawQuery); {
		end := start
		for end < len(rawQuery) && rawQuery[end] != '&' && rawQuery[end] != ';' {
			end++
		}
		part := rawQuery[start:end]
		name, value, hasValue := strings.Cut(part, "=")
		decodedName, err := url.QueryUnescape(name)
		if err != nil {
			decodedName = name
		}
		switch {
		case hasValue && credentialParamPattern.MatchString(decodedName):
			out.WriteString(name)
			out.WriteString("=[redacted]")
		case hasValue:
			out.WriteString(name)
			out.WriteByte('=')
			scrubbedValue, changed := redactNestedQueryValue(value, depth)
			if changed {
				out.WriteString(url.QueryEscape(scrubbedValue))
			} else {
				out.WriteString(value)
			}
		default:
			out.WriteString(part)
		}
		if end == len(rawQuery) {
			break
		}
		out.WriteByte(rawQuery[end])
		start = end + 1
	}
	return out.String()
}

func redactNestedQueryValue(raw string, depth int) (string, bool) {
	current := raw
	for level := depth + 1; level <= maxNestedURLRedactionDepth; level++ {
		decoded, err := url.QueryUnescape(current)
		if err != nil || decoded == current {
			return "", false
		}
		scrubbed := redactURLsInTextDepth(decoded, level)
		if scrubbed != decoded {
			return scrubbed, true
		}
		current = decoded
	}
	if looksLikeEncodedURL(current) {
		return "[redacted]", true
	}
	return "", false
}

func looksLikeEncodedURL(value string) bool {
	lower := strings.ToLower(value)
	return strings.Contains(lower, "http") && (strings.Contains(lower, "%3a") || strings.Contains(lower, "%2f"))
}

func redactURLsInTextDepth(s string, depth int) string {
	return embeddedURLPattern.ReplaceAllStringFunc(s, func(match string) string {
		return redactURLStringDepth(match, depth)
	})
}

func redactURLsInText(s string) string { return redactURLsInTextDepth(s, 0) }

// redactRawText scrubs inline binary payloads from a body that is not valid
// JSON, so a failed parse still cannot persist image bytes.
func redactRawText(raw string) string {
	if strings.Contains(raw, ";base64,") || strings.Contains(raw, "data:") {
		raw = dataURIPattern.ReplaceAllString(raw, "[data: payload elided]")
	}
	if binaryRunPattern.MatchString(raw) {
		raw = binaryRunPattern.ReplaceAllString(raw, "[binary payload elided]")
	}
	return redactURLsInText(raw)
}

// newInboundCapture is buildInboundCapture over already-retained metadata.
func newInboundCapture(meta inboundMeta, body []byte, mode string, maxBytes int) *inboundCapture {
	if mode == captureOff {
		return nil
	}
	cap := &inboundCapture{
		Method:        meta.Method,
		Path:          meta.Path,
		Query:         redactQuery(meta.Query),
		UserAgent:     meta.UserAgent,
		ContentType:   meta.ContentType,
		ContentLength: meta.ContentLength,
		BodyBytes:     len(body),
		AuthPresent:   meta.AuthPresent,
	}
	if len(body) > 0 {
		sum := sha256.Sum256(body)
		cap.BodySHA256 = hex.EncodeToString(sum[:])
	}
	var parsed any
	if len(body) > 0 && json.Unmarshal(body, &parsed) == nil {
		cap.Parsed = describeRequestShape(parsed)
		if mode == captureFull {
			cap.BodyExcerpt, cap.Truncated = encodeBoundedJSON(redactJSONValue(parsed, ""), maxBytes)
		}
		return cap
	}
	if mode == captureFull && len(body) > 0 {
		cap.BodyExcerpt = truncateText(redactRawText(string(body)), maxBytes)
		cap.Truncated = len(body) > maxBytes
	}
	return cap
}

// describeRequestShape extracts endpoint-agnostic structural facts so a request
// can be understood without replaying its content.
func describeRequestShape(root any) *requestShape {
	obj, ok := root.(map[string]any)
	if !ok {
		return nil
	}
	shape := &requestShape{}
	if v, ok := obj["model"].(string); ok {
		shape.Model = strings.TrimSpace(v)
	}
	if v, ok := obj["stream"].(bool); ok {
		shape.Stream = v
	}
	if v, ok := obj["instructions"]; ok && v != nil {
		shape.Instructions = strings.TrimSpace(fmt.Sprint(v)) != ""
	}
	switch {
	case obj["messages"] != nil:
		if msgs, ok := obj["messages"].([]any); ok {
			shape.MessageCount = len(msgs)
			for _, m := range msgs {
				if mm, ok := m.(map[string]any); ok {
					if role, ok := mm["role"].(string); ok {
						shape.Roles = append(shape.Roles, role)
					}
				}
			}
		}
	case obj["input"] != nil:
		if items, ok := obj["input"].([]any); ok {
			shape.InputItems = len(items)
			for _, it := range items {
				mm, ok := it.(map[string]any)
				if !ok {
					continue
				}
				if role, ok := mm["role"].(string); ok && role != "" {
					shape.Roles = append(shape.Roles, role)
					continue
				}
				if typ, ok := mm["type"].(string); ok && typ != "" {
					shape.Roles = append(shape.Roles, typ)
				}
			}
		} else if s, ok := obj["input"].(string); ok {
			shape.InputItems = 1
			shape.Roles = []string{"user"}
			_ = s
		}
	}
	if tools, ok := obj["tools"].([]any); ok {
		shape.ToolCount = len(tools)
	}
	if tc, ok := obj["tool_choice"]; ok && tc != nil {
		if s, ok := tc.(string); ok {
			shape.ToolChoice = s
		} else {
			shape.ToolChoice = "object"
		}
	}
	shape.MaxTokens = firstPositiveInt(obj, "max_tokens", "max_completion_tokens", "max_output_tokens")
	shape.ReasoningEffort = reasoningEffortOf(obj)
	shape.Images = collectImageRefs(root)
	return shape
}

func firstPositiveInt(obj map[string]any, keys ...string) int {
	for _, k := range keys {
		switch v := obj[k].(type) {
		case float64:
			if v > 0 {
				return int(v)
			}
		case json.Number:
			if n, err := v.Int64(); err == nil && n > 0 {
				return int(n)
			}
		}
	}
	return 0
}

func reasoningEffortOf(obj map[string]any) string {
	if s, ok := obj["reasoning_effort"].(string); ok && strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	if rm, ok := obj["reasoning"].(map[string]any); ok {
		if s, ok := rm["effort"].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

// walkJSON visits every object in the tree with its JSON-path-like location.
func walkJSON(v any, path string, fn func(path string, obj map[string]any)) {
	switch t := v.(type) {
	case map[string]any:
		fn(path, t)
		for k, item := range t {
			walkJSON(item, path+"."+k, fn)
		}
	case []any:
		for i, item := range t {
			walkJSON(item, path+"["+strconv.Itoa(i)+"]", fn)
		}
	}
}

func isImagePart(obj map[string]any) bool {
	if typ, ok := obj["type"].(string); ok {
		switch strings.ToLower(strings.TrimSpace(typ)) {
		case "image_url", "input_image", "image":
			return true
		}
	}
	_, hasURL := obj["image_url"]
	return hasURL
}

func imageURLOf(obj map[string]any) string {
	switch v := obj["image_url"].(type) {
	case string:
		return strings.TrimSpace(v)
	case map[string]any:
		if s, ok := v["url"].(string); ok {
			return strings.TrimSpace(s)
		}
	}
	if s, ok := obj["url"].(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func collectImageRefs(root any) []imageRef {
	var out []imageRef
	walkJSON(root, "", func(path string, obj map[string]any) {
		if !isImagePart(obj) {
			return
		}
		url := imageURLOf(obj)
		ref := imageRef{Path: strings.TrimPrefix(path, "."), Kind: "remote_url"}
		switch {
		case url == "":
			ref.Kind = "unknown"
		case strings.HasPrefix(url, "data:"):
			ref.Kind = "data_url"
			if mime, size, ok := decodeDataURI(url); ok {
				ref.Mime, ref.Bytes = mime, size
				sum := sha256.Sum256([]byte(url))
				ref.SHA256 = hex.EncodeToString(sum[:8])
			}
		default:
			sum := sha256.Sum256([]byte(url))
			ref.SHA256 = hex.EncodeToString(sum[:8])
		}
		out = append(out, ref)
	})
	return out
}

// decodeDataURI reports the MIME type and decoded byte length without keeping
// the payload.
func decodeDataURI(uri string) (mime string, size int, ok bool) {
	rest := strings.TrimPrefix(uri, "data:")
	comma := strings.Index(rest, ",")
	if comma < 0 {
		return "", 0, false
	}
	meta, payload := rest[:comma], rest[comma+1:]
	segments := strings.Split(meta, ";")
	if len(segments) > 0 && segments[0] != "" {
		mime = segments[0]
	}
	if !strings.Contains(strings.ToLower(meta), "base64") {
		return mime, len(payload), true
	}
	if decoded, err := base64.StdEncoding.DecodeString(payload); err == nil {
		return mime, len(decoded), true
	}
	// Approximate when padding is absent.
	return mime, len(payload) * 3 / 4, true
}

// redactJSONValue replaces image payloads, inline binaries, and over-long strings
// with markers, keeping the request readable without storing user bytes.
func redactJSONValue(v any, path string) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		image := isImagePart(t)
		binaryHolder := isBinaryHolder(t)
		for k, item := range t {
			switch {
			case image && (k == "image_url" || k == "data" || k == "url"):
				out[k] = redactImageField(item)
			case k == "b64_json" || k == "file_data":
				out[k] = binaryMarker(stringValue(item))
			case binaryHolder && k == "data":
				out[k] = binaryMarker(stringValue(item))
			default:
				out[k] = redactJSONValue(item, path+"."+k)
			}
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = redactJSONValue(item, path+"["+strconv.Itoa(i)+"]")
		}
		return out
	case string:
		return redactStringValue(t)
	default:
		return v
	}
}

// binaryMarker summarizes an inline binary field without keeping any of it. These
// keys carry payloads by definition, so even a short value is elided.
func binaryMarker(encoded string) string {
	encoded = strings.TrimSpace(encoded)
	if encoded == "" {
		return ""
	}
	return fmt.Sprintf("[binary: %d bytes]", len(encoded)*3/4)
}

// isBinaryHolder recognizes provider-specific base64 containers such as
// {"type":"base64","media_type":"image/png","data":"..."}.
func isBinaryHolder(obj map[string]any) bool {
	if typ, ok := obj["type"].(string); ok && strings.EqualFold(strings.TrimSpace(typ), "base64") {
		return true
	}
	if mt, ok := obj["media_type"].(string); ok && strings.TrimSpace(mt) != "" {
		return true
	}
	return false
}

func stringValue(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func redactImageField(v any) any {
	url := ""
	switch t := v.(type) {
	case string:
		url = t
	case map[string]any:
		if s, ok := t["url"].(string); ok {
			url = s
			cp := map[string]any{"url": imageMarker(s)}
			for k, vv := range t {
				if k != "url" {
					cp[k] = redactJSONValue(vv, "")
				}
			}
			return cp
		}
	}
	return imageMarker(url)
}

// imageMarker summarizes an image reference so the marker itself is stable.
func imageMarker(url string) string {
	if url == "" {
		return "[image: empty]"
	}
	if strings.HasPrefix(url, "data:") {
		if mime, size, ok := decodeDataURI(url); ok {
			return fmt.Sprintf("[image: %s %d bytes]", fallbackString(mime, "binary"), size)
		}
		return "[image: data uri]"
	}
	sum := sha256.Sum256([]byte(url))
	return fmt.Sprintf("[image: url sha256=%s]", hex.EncodeToString(sum[:8]))
}

func fallbackString(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

func truncateText(s string, limit int) string {
	if limit <= 0 || len(s) <= limit {
		return s
	}
	head := limit * 3 / 4
	return s[:head] + fmt.Sprintf("…<%d bytes elided>", len(s)-head)
}

// sha256Hex returns the lowercase hex digest of payload.
func sha256Hex(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

// encodeBoundedJSON marshals v and keeps the result under maxBytes, dropping
// nothing but the tail when it does not fit.
func encodeBoundedJSON(v any, maxBytes int) (string, bool) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", false
	}
	if maxBytes > 0 && len(raw) > maxBytes {
		return truncateText(string(raw), maxBytes), true
	}
	return string(raw), false
}

// upstreamExcerpt keeps a bounded, newline-free copy of an upstream body.
func upstreamExcerpt(body []byte) (string, bool) {
	if len(body) == 0 {
		return "", false
	}
	text := strings.TrimSpace(string(body))
	if json.Valid(body) {
		var compact any
		if json.Unmarshal(body, &compact) == nil {
			compact = redactJSONValue(compact, "")
			if b, err := json.Marshal(compact); err == nil {
				text = string(b)
			}
		}
	} else {
		text = redactRawText(text)
	}
	truncated := len(text) > upstreamExcerptLimit
	return truncateText(text, upstreamExcerptLimit), truncated
}
