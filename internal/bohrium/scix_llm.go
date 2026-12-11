package bohrium

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

var canonicalUUIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ErrBohriumNotLoggedIn indicates that no Bohrium brmToken is currently stored.
var ErrBohriumNotLoggedIn = errors.New("Bohrium account is not logged in; please sign in via the Web Console first")

// ErrSciXUnauthorized indicates the upstream rejected the account's brmToken (HTTP 401) even after a refresh attempt.
var ErrSciXUnauthorized = errors.New("upstream Bohrium token unauthorized")

var w3cTraceparentRe = regexp.MustCompile(`^00-([0-9a-f]{32})-([0-9a-f]{16})-[0-9a-f]{2}$`)

// IsValidTraceparent reports whether raw is a well-formed W3C traceparent (version 00, non-zero trace/span IDs).
func IsValidTraceparent(raw string) bool {
	m := w3cTraceparentRe.FindStringSubmatch(strings.TrimSpace(raw))
	if m == nil {
		return false
	}
	return m[1] != strings.Repeat("0", 32) && m[2] != strings.Repeat("0", 16)
}

// SciXExecOptions controls the x-scix-execution envelope generated for Bohrium desktop compatibility.
type SciXExecOptions struct {
	IncomingHeader   string
	SessionSeed      string
	SessionID        string
	RootSessionID    string
	RunID            string
	RootRunID        string
	SessionCreatedAt string
	Purpose          string
	Question         string
	ToolCallID       string
	ModelID          string
}

// SciXExecutionPayload mirrors the exact JSON schema sent in the x-scix-execution header by scix.exe v0.10.25–v0.11.7.
type SciXExecutionPayload struct {
	Version            int    `json:"version"`
	Scenario           string `json:"scenario"`
	StoreID            string `json:"storeId"`
	RootSessionID      string `json:"rootSessionId"`
	SessionID          string `json:"sessionId"`
	CallID             string `json:"callId"`
	Purpose            string `json:"purpose"`
	RecoveryAttempt    int    `json:"recoveryAttempt"`
	RootRunID          string `json:"rootRunId,omitempty"`
	RunID              string `json:"runId,omitempty"`
	ToolCallID         string `json:"toolCallId,omitempty"`
	KnowledgeContextID string `json:"knowledgeContextId,omitempty"`
	Visibility         string `json:"visibility,omitempty"`
	SessionCreatedAt   string `json:"sessionCreatedAt"`
	Question           string `json:"question"`
}

// ParseSciXExecutionHeader decodes an x-scix-execution header value (padded or unpadded base64url JSON).
func ParseSciXExecutionHeader(raw string) (SciXExecutionPayload, bool) {
	var p SciXExecutionPayload
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return p, false
	}
	decoded, err := decodeBase64URLFlexible(raw)
	if err != nil {
		return p, false
	}
	if err := json.Unmarshal(decoded, &p); err != nil {
		return SciXExecutionPayload{}, false
	}
	return p, true
}

// BuildSciXExecutionHeader produces an authentic unpadded-base64url x-scix-execution header matching scix.exe.
// An incoming header (e.g. from brain.mjs or a gateway caller) contributes only the conversation identity
// (rootSessionId/sessionId); scenario, storeId and every billed or attributed field come from SciXExecOptions,
// mirroring scix.exe's src/llm/execution.rs behavior.
func (c *Client) BuildSciXExecutionHeader(opts SciXExecOptions) string {
	storeID := ""
	if c.store != nil {
		storeID = strings.TrimSpace(c.store.StoreID())
	}
	if !isCanonicalUUID(storeID) && c.cfg != nil {
		storeID = strings.TrimSpace(c.cfg.Get().Gateway.StoreID)
	}
	if !isCanonicalUUID(storeID) {
		storeID = newUUIDv4()
	}

	purpose := strings.TrimSpace(opts.Purpose)
	if purpose == "" {
		if aux := KnownAuxiliaryPurpose(opts.ModelID); aux != "" {
			purpose = aux
		} else {
			purpose = "agent"
		}
	}

	p, _ := ParseSciXExecutionHeader(opts.IncomingHeader)

	// A caller header may only declare which conversation it belongs to. Every
	// billed or attributed field is derived from SciXExecOptions, so an external
	// caller cannot relabel a primary round as an auxiliary one, point settlement
	// at a run it does not own, or inject an arbitrary question.
	p.Purpose = ""
	p.Visibility = ""
	p.KnowledgeContextID = ""
	p.Question = ""
	p.RecoveryAttempt = 0
	p.RunID = ""
	p.RootRunID = ""
	p.CallID = ""
	p.SessionCreatedAt = ""

	// Always enforce the routed account's isolated storeId and the desktop scenario,
	// regardless of what a downstream caller placed in an incoming header.
	execVersion, execScenario := c.ActiveDesktopProfile().ExecutionDefaults()
	p.Version = execVersion
	p.Scenario = execScenario
	p.StoreID = storeID
	sessionID := strings.TrimSpace(p.SessionID)
	if !isCanonicalUUID(sessionID) {
		if isCanonicalUUID(opts.SessionID) {
			sessionID = strings.ToLower(strings.TrimSpace(opts.SessionID))
		} else if strings.TrimSpace(opts.SessionSeed) != "" {
			sessionID = deterministicUUID("scix-session:" + opts.SessionSeed)
		} else {
			sessionID = newUUIDv4()
		}
	}
	p.SessionID = sessionID
	if !isCanonicalUUID(p.RootSessionID) {
		if isCanonicalUUID(opts.RootSessionID) {
			p.RootSessionID = strings.ToLower(strings.TrimSpace(opts.RootSessionID))
		} else {
			p.RootSessionID = sessionID
		}
	}
	p.CallID = newUUIDv4()
	p.Purpose = purpose
	runID := ""
	if isCanonicalUUID(opts.RunID) {
		runID = strings.ToLower(strings.TrimSpace(opts.RunID))
	} else {
		runID = newUUIDv4()
	}
	p.RunID = runID
	if isCanonicalUUID(opts.RootRunID) {
		p.RootRunID = strings.ToLower(strings.TrimSpace(opts.RootRunID))
	} else {
		p.RootRunID = runID
	}
	if p.ToolCallID == "" && strings.TrimSpace(opts.ToolCallID) != "" {
		p.ToolCallID = strings.TrimSpace(opts.ToolCallID)
	}
	createdAt, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(opts.SessionCreatedAt))
	if err != nil {
		createdAt = time.Now()
	}
	p.SessionCreatedAt = createdAt.UTC().Format("2006-01-02T15:04:05.000Z")
	p.SessionID = strings.ToLower(strings.TrimSpace(p.SessionID))
	p.RootSessionID = strings.ToLower(strings.TrimSpace(p.RootSessionID))
	p.CallID = strings.ToLower(strings.TrimSpace(p.CallID))
	p.RunID = strings.ToLower(strings.TrimSpace(p.RunID))
	p.RootRunID = strings.ToLower(strings.TrimSpace(p.RootRunID))
	p.Question = clampRunes(strings.TrimSpace(opts.Question), 512)

	b, _ := json.Marshal(p)
	return base64.RawURLEncoding.EncodeToString(b)
}

// DeterministicSessionUUID converts a stable conversation seed into a canonical lowercase UUIDv5.
func DeterministicSessionUUID(seed string) string {
	if strings.TrimSpace(seed) == "" {
		return newUUIDv4()
	}
	return deterministicUUID("scix-session:" + seed)
}

// NewCanonicalUUID returns a fresh canonical lowercase RFC 4122 UUIDv4.
func NewCanonicalUUID() string {
	return newUUIDv4()
}

// NewTraceparent returns a valid W3C traceparent header ("00-<32hex>-<16hex>-01"), matching scix.exe.
func NewTraceparent() string {
	var traceID [16]byte
	var spanID [8]byte
	_, _ = rand.Read(traceID[:])
	_, _ = rand.Read(spanID[:])
	// Ensure non-zero per W3C Trace Context spec
	traceID[0] |= 1
	spanID[0] |= 1
	return fmt.Sprintf("00-%s-%s-01", hex.EncodeToString(traceID[:]), hex.EncodeToString(spanID[:]))
}

// SciXBillingPreflight calls POST /api/v1/scix/llm/billing/preflight to verify account admission for a model,
// mirroring Bohrium desktop client's preflight_brain_model check (Authorization + traceparent + x-scix-runtime,
// without browser headers or synthetic x-scix-execution).
func (c *Client) SciXBillingPreflight(ctx context.Context, modelID, traceparent string) (bool, string, error) {
	if c == nil || c.http == nil || c.store == nil {
		return false, "", fmt.Errorf("bohrium client is not initialized")
	}
	auth := c.store.GetAuth()
	token := strings.TrimSpace(auth.Token)
	if token == "" {
		return false, "", ErrBohriumNotLoggedIn
	}
	bodyBytes, err := json.Marshal(map[string]string{"model": modelID})
	if err != nil {
		return false, "", err
	}
	if !IsValidTraceparent(traceparent) {
		traceparent = NewTraceparent()
	}
	prof := c.ActiveDesktopProfile()
	targetURL := prof.PreflightURL(c.sigmaLLMBaseURL(prof))
	doPreflight := func(tok string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(bodyBytes))
		if err != nil {
			return nil, err
		}
		prof.ApplyPreflightHeaders(req, tok, traceparent)
		return c.http.DoNative(req)
	}
	resp, err := doPreflight(token)
	if err == nil && resp.StatusCode == http.StatusUnauthorized {
		if refreshed, rErr := c.RefreshToken(ctx, "system"); rErr == nil && refreshed.Token != "" && refreshed.Token != token {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			resp, err = doPreflight(refreshed.Token)
		}
	}
	if err != nil {
		return false, "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return false, "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errEnv struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
			Message string `json:"message"`
			Reason  string `json:"reason"`
		}
		_ = json.Unmarshal(raw, &errEnv)
		msg := errEnv.Error.Message
		if msg == "" {
			msg = errEnv.Message
		}
		if msg == "" {
			msg = errEnv.Reason
		}
		if resp.StatusCode == http.StatusPaymentRequired ||
			strings.Contains(strings.ToLower(string(raw)), "insufficient_balance") ||
			strings.Contains(string(raw), "BILLING_PHOTON_NOT_ENOUGH") {
			if msg == "" {
				msg = "[insufficient_balance] Insufficient balance"
			}
			return false, msg, nil
		}
		if resp.StatusCode == http.StatusUnauthorized {
			return false, msg, fmt.Errorf("%w: billing preflight HTTP 401: %s", ErrSciXUnauthorized, truncateText(string(raw), 240))
		}
		return false, msg, fmt.Errorf("billing preflight HTTP %d: %s", resp.StatusCode, truncateText(string(raw), 240))
	}
	data, err := sciXResponseData(raw, "billing preflight")
	if err != nil {
		if strings.Contains(strings.ToLower(string(raw)), "insufficient_balance") ||
			strings.Contains(string(raw), "BILLING_PHOTON_NOT_ENOUGH") {
			return false, "[insufficient_balance] Insufficient balance", nil
		}
		return false, "", err
	}
	var parsed struct {
		Allowed *bool  `json:"allowed"`
		Reason  string `json:"reason"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return false, "", fmt.Errorf("parse billing preflight response: %w", err)
	}
	if parsed.Allowed == nil {
		return false, "", fmt.Errorf("billing preflight response is missing allowed")
	}
	msg := parsed.Reason
	if msg == "" {
		msg = parsed.Message
	}
	if msg == "" && !*parsed.Allowed {
		msg = "[insufficient_balance] Insufficient balance"
	}
	return *parsed.Allowed, msg, nil
}

// DoSciXLLM performs a streaming-capable POST request to Bohrium desktop client's Sigma LLM gateway.
// Caller is responsible for closing resp.Body.
func (c *Client) DoSciXLLM(ctx context.Context, subPath string, payload []byte, stream bool, execHeader string, traceparent string) (*http.Response, error) {
	if c == nil || c.http == nil || c.store == nil {
		return nil, fmt.Errorf("bohrium client is not initialized")
	}
	auth := c.store.GetAuth()
	token := strings.TrimSpace(auth.Token)
	if token == "" {
		return nil, ErrBohriumNotLoggedIn
	}
	if !IsValidTraceparent(traceparent) {
		traceparent = NewTraceparent()
	}
	if execHeader == "" {
		return nil, fmt.Errorf("scix llm: x-scix-execution is required")
	}
	cleanPath := strings.TrimLeft(subPath, "/")
	// The catalog tag is part of the active desktop profile, so the target URL is
	// rebuilt per call rather than cached at process start.
	prof := c.ActiveDesktopProfile()
	targetURL := prof.LLMURL(c.sigmaLLMBaseURL(prof), cleanPath)

	doReq := func(tok string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		prof.ApplyLLMHeaders(req, tok, execHeader, traceparent, stream)
		if cleanPath == "images/generations" || cleanPath == "images/edits" {
			return c.http.DoNativeStreamNoRedirect(req)
		}
		return c.http.DoNativeStream(req)
	}

	resp, err := doReq(token)
	if err != nil {
		return nil, err
	}
	// If upstream returned 401 Unauthorized, try refreshing brmToken once and replaying.
	if resp.StatusCode == http.StatusUnauthorized {
		if refreshed, rErr := c.RefreshToken(ctx, "system"); rErr == nil && refreshed.Token != "" && refreshed.Token != token {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			return doReq(refreshed.Token)
		}
	}
	return resp, nil
}

func isCanonicalUUID(s string) bool {
	return canonicalUUIDRe.MatchString(strings.ToLower(strings.TrimSpace(s)))
}

func deterministicUUID(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	var b [16]byte
	copy(b[:], sum[:16])
	b[6] = (b[6] & 0x0f) | 0x50 // version 5
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func decodeBase64URLFlexible(raw string) ([]byte, error) {
	if b, err := base64.RawURLEncoding.DecodeString(raw); err == nil {
		return b, nil
	}
	return base64.URLEncoding.DecodeString(raw)
}

func clampRunes(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}
