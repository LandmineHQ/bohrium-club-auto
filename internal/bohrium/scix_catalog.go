package bohrium

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"bohrium-club-auto/internal/store"
)

const scixCatalogTTL = 5 * time.Minute

var (
	scixCatalogMaxAttempts    = 3
	scixCatalogAttemptTimeout = 10 * time.Second
	scixCatalogRetryBaseDelay = 250 * time.Millisecond
)

// SciXModelPresentation mirrors the desktop client UI metadata returned by Sigma.
type SciXModelPresentation struct {
	Visible         bool    `json:"visible"`
	Name            string  `json:"name,omitempty"`
	Description     string  `json:"description,omitempty"`
	SortOrder       int     `json:"sortOrder"`
	UsageMultiplier float64 `json:"usageMultiplier,omitempty"`
	Default         bool    `json:"default,omitempty"`
}

// SciXModel represents a single model entry from Bohrium desktop client's /models?tag=shrimp-brain-v2 catalog.
type SciXModel struct {
	ID               string                 `json:"id"`
	Name             string                 `json:"name,omitempty"`
	Object           string                 `json:"object,omitempty"`
	Created          int64                  `json:"created,omitempty"`
	OwnedBy          string                 `json:"owned_by,omitempty"`
	API              string                 `json:"api,omitempty"` // "chat_completions" | "responses" | "" (empty defaults to responses)
	ContextWindow    int                    `json:"context_window,omitempty"`
	MaxOutputTokens  int                    `json:"max_output_tokens,omitempty"`
	Input            []string               `json:"input,omitempty"`
	ReasoningEffort  string                 `json:"reasoning_effort,omitempty"`
	ReasoningEfforts []string               `json:"reasoning_efforts,omitempty"`
	Hidden           bool                   `json:"hidden,omitempty"`
	Presentation     *SciXModelPresentation `json:"presentation,omitempty"`
}

// IsInternal reports whether upstream marks this model as an internal auxiliary model (hidden=true, e.g. vision/title/summary).
func (m SciXModel) IsInternal() bool {
	return m.Hidden
}

// IsClientHidden reports whether upstream marks a non-internal model as hidden from official client pickers (e.g. standard/advanced).
func (m SciXModel) IsClientHidden() bool {
	return !m.Hidden && m.Presentation != nil && !m.Presentation.Visible
}

// DefaultGatewayEnabled returns whether this model should be enabled on the OpenAI gateway by default.
func (m SciXModel) DefaultGatewayEnabled() bool {
	return !m.IsClientHidden()
}

// KnownAuxiliaryPurpose returns the built-in desktop client purpose for well-known
// auxiliary model IDs when no catalog metadata is available.
func KnownAuxiliaryPurpose(modelID string) string {
	switch strings.ToLower(strings.TrimSpace(modelID)) {
	case "title":
		return "session-title"
	case "summary":
		return "tool-batch-summary"
	case "vision":
		return "read_image"
	default:
		return ""
	}
}

// IsKnownAuxiliaryModel reports whether modelID matches one of the built-in auxiliary
// models ("title", "summary", "vision").
func IsKnownAuxiliaryModel(modelID string) bool {
	return KnownAuxiliaryPurpose(modelID) != ""
}

// AuxiliaryPurpose resolves the desktop client purpose assigned to modelID by the
// live catalog's image_describe or session_purposes mappings, falling back to the
// built-in auxiliary model mapping. It returns "" for primary agent models.
func (cat *SciXModelCatalog) AuxiliaryPurpose(modelID string) string {
	id := strings.ToLower(strings.TrimSpace(modelID))
	if id == "" {
		return ""
	}
	if cat != nil {
		if cat.ImageDescribe != nil && strings.EqualFold(strings.TrimSpace(cat.ImageDescribe.Model), id) {
			return "read_image"
		}
		if len(cat.SessionPurposes) > 0 {
			keys := make([]string, 0, len(cat.SessionPurposes))
			for purpose := range cat.SessionPurposes {
				keys = append(keys, purpose)
			}
			sort.Strings(keys)
			for _, purpose := range keys {
				if strings.EqualFold(strings.TrimSpace(cat.SessionPurposes[purpose].Model), id) {
					return strings.TrimSpace(purpose)
				}
			}
		}
	}
	return KnownAuxiliaryPurpose(id)
}

// IsPrimaryAgentModel reports whether m is a user-visible primary conversation model
// rather than an internal auxiliary (hidden / session_purposes / image_describe) or
// client-hidden (presentation.visible=false) model.
func (cat *SciXModelCatalog) IsPrimaryAgentModel(m SciXModel) bool {
	if m.IsInternal() || m.IsClientHidden() {
		return false
	}
	return cat.AuxiliaryPurpose(m.ID) == ""
}

// Clone returns a deep copy of SciXModel so slices and pointers are never shared across requests.
func (m SciXModel) Clone() SciXModel {
	cp := m
	if m.Input != nil {
		cp.Input = append([]string(nil), m.Input...)
	}
	if m.ReasoningEfforts != nil {
		cp.ReasoningEfforts = append([]string(nil), m.ReasoningEfforts...)
	}
	if m.Presentation != nil {
		p := *m.Presentation
		cp.Presentation = &p
	}
	return cp
}

// EffectiveAPI returns the native Bohrium upstream protocol for this model ("chat_completions" or "responses").
// Per brain.mjs (createScixProfile), omitted api defaults to "responses".
func (m SciXModel) EffectiveAPI() string {
	if strings.EqualFold(strings.TrimSpace(m.API), "chat_completions") {
		return "chat_completions"
	}
	return "responses"
}

// SupportsImage reports whether this model accepts image inputs.
func (m SciXModel) SupportsImage() bool {
	for _, mod := range m.Input {
		if strings.EqualFold(mod, "image") {
			return true
		}
	}
	return false
}

// SupportsReasoning reports whether this model supports reasoning_effort control.
func (m SciXModel) SupportsReasoning() bool {
	return len(m.ReasoningEfforts) > 0 || m.ReasoningEffort != ""
}

// ClampReasoningEffort maps an arbitrary OpenAI reasoning effort onto one of the model's supported values.
// Returns "" if the model does not support reasoning or if requested is empty/"none"/"off".
func (m SciXModel) ClampReasoningEffort(requested string) string {
	req := strings.ToLower(strings.TrimSpace(requested))
	if req == "" || req == "none" || req == "off" {
		return ""
	}
	if len(m.ReasoningEfforts) == 0 {
		return ""
	}
	for _, allowed := range m.ReasoningEfforts {
		if strings.EqualFold(allowed, req) {
			return allowed
		}
	}
	// Nearest-neighbor mapping across OpenAI's effort ladder (minimal -> low -> medium -> high -> xhigh -> max).
	fallbacks := map[string][]string{
		"minimal": {"low", "medium", "high"},
		"low":     {"low", "minimal", "medium", "high"},
		"medium":  {"medium", "high", "low"},
		"high":    {"high", "max", "medium", "low"},
		"xhigh":   {"max", "high", "medium"},
		"max":     {"max", "high", "medium"},
	}
	if prefs, ok := fallbacks[req]; ok {
		for _, p := range prefs {
			for _, allowed := range m.ReasoningEfforts {
				if strings.EqualFold(allowed, p) {
					return allowed
				}
			}
		}
	}
	if m.ReasoningEffort != "" {
		return m.ReasoningEffort
	}
	return m.ReasoningEfforts[0]
}

// SciXImageDescribe matches the image_describe catalog field.
type SciXImageDescribe struct {
	Model           string `json:"model"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
}

// SciXSessionPurpose matches session_purposes entries (e.g. session-title, tool-batch-summary).
type SciXSessionPurpose struct {
	Model string `json:"model"`
}

// SciXCatalogVersion mirrors the desktop client's scix_catalog metadata required by brain.mjs.
type SciXCatalogVersion struct {
	ScopeGeneration string `json:"scopeGeneration"`
	ContentVersion  string `json:"contentVersion"`
}

// SciXModelCatalog is the decoded response from GET /api/v1/scix/llm/models?tag=shrimp-brain-v2.
type SciXModelCatalog struct {
	Object          string                        `json:"object"`
	Data            []SciXModel                   `json:"data"`
	ImageDescribe   *SciXImageDescribe            `json:"image_describe,omitempty"`
	SessionPurposes map[string]SciXSessionPurpose `json:"session_purposes,omitempty"`
	SciXCatalog     *SciXCatalogVersion           `json:"scix_catalog,omitempty"`
	FetchedAt       time.Time                     `json:"-"`
}

// Clone returns a shallow-safe copy of the model catalog.
func (cat *SciXModelCatalog) Clone() *SciXModelCatalog {
	if cat == nil {
		return nil
	}
	cp := *cat
	if cat.Data != nil {
		cp.Data = make([]SciXModel, len(cat.Data))
		for i, m := range cat.Data {
			cp.Data[i] = m.Clone()
		}
	}
	if cat.ImageDescribe != nil {
		id := *cat.ImageDescribe
		cp.ImageDescribe = &id
	}
	if cat.SessionPurposes != nil {
		cp.SessionPurposes = make(map[string]SciXSessionPurpose, len(cat.SessionPurposes))
		for k, v := range cat.SessionPurposes {
			cp.SessionPurposes[k] = v
		}
	}
	if cat.SciXCatalog != nil {
		v := *cat.SciXCatalog
		cp.SciXCatalog = &v
	}
	return &cp
}

// DefaultModelID returns the catalog's default model ID, falling back to fallbackID or first visible model.
func (cat *SciXModelCatalog) DefaultModelID(fallbackID string) string {
	if cat != nil {
		if fallbackID != "" {
			if m, ok := cat.FindModel(fallbackID); ok {
				return m.ID
			}
		}
		for _, m := range cat.Data {
			if m.Presentation != nil && m.Presentation.Default {
				return m.ID
			}
		}
		for _, m := range cat.Data {
			if !m.Hidden {
				return m.ID
			}
		}
		if len(cat.Data) > 0 {
			return cat.Data[0].ID
		}
	}
	if fallbackID != "" {
		return fallbackID
	}
	return "dspro-high"
}

// FindModel resolves a model by exact ID, scix/<id> prefix, case-insensitive ID, or display name alias.
func (cat *SciXModelCatalog) FindModel(requested string) (SciXModel, bool) {
	if cat == nil {
		return SciXModel{}, false
	}
	q := strings.TrimSpace(requested)
	q = strings.TrimPrefix(q, "scix/")
	if q == "" {
		return SciXModel{}, false
	}
	// 1. Exact ID
	for _, m := range cat.Data {
		if m.ID == q {
			return m, true
		}
	}
	// 2. Case-insensitive ID
	ql := strings.ToLower(q)
	for _, m := range cat.Data {
		if strings.ToLower(m.ID) == ql {
			return m, true
		}
	}
	// 3. Display name or presentation name (normalized spaces/hyphens)
	qNorm := normalizeModelAlias(q)
	for _, m := range cat.Data {
		if m.Name != "" && normalizeModelAlias(m.Name) == qNorm {
			return m, true
		}
		if m.Presentation != nil && m.Presentation.Name != "" && normalizeModelAlias(m.Presentation.Name) == qNorm {
			return m, true
		}
	}
	return SciXModel{}, false
}

func normalizeModelAlias(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, " ", "-")
	s = strings.ReplaceAll(s, "_", "-")
	return s
}

type sharedCatalogCache struct {
	mu  sync.RWMutex
	cat *SciXModelCatalog
	tag string
	gen uint64
}

// Generation returns the current invalidation generation. A fetch that started
// before a Clear must not write its result back, so it captures this value first
// and uses SetIfCurrent.
func (s *sharedCatalogCache) Generation() uint64 {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.gen
}

// Get returns the shared catalog only when it was fetched under tag. A catalog
// keyed by a different profile tag must never be served: the switch would
// otherwise keep resolving the previous model set.
func (s *sharedCatalogCache) Get(tag string) *SciXModelCatalog {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	cat := s.cat
	cachedTag := s.tag
	s.mu.RUnlock()
	if cat == nil || cachedTag != tag {
		return nil
	}
	return cat.Clone()
}

// SetIfCurrent stores the catalog only if no invalidation happened since the
// caller captured generation, so a slow fetch cannot repopulate an old tag.
func (s *sharedCatalogCache) SetIfCurrent(cat *SciXModelCatalog, tag string, generation uint64) {
	if s == nil || cat == nil {
		return
	}
	cp := cat.Clone()
	s.mu.Lock()
	if s.gen == generation {
		s.cat = cp
		s.tag = tag
	}
	s.mu.Unlock()
}

// Clear drops the shared catalog and advances the generation so in-flight
// fetches cannot write a pre-switch catalog back.
func (s *sharedCatalogCache) Clear() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.cat = nil
	s.tag = ""
	s.gen++
	s.mu.Unlock()
}

// clearCatalogCache drops this client's cached catalog and its fetch timestamp.
func (c *Client) clearCatalogCache() {
	if c == nil {
		return
	}
	c.catalogMu.Lock()
	c.catalogCache = nil
	c.catalogFetchedAt = time.Time{}
	c.catalogUserID = 0
	c.catalogTag = ""
	c.catalogMu.Unlock()
}

// catalogCacheMatchesTag reports whether the client's cached catalog was fetched
// under tag. A switch to a different tag invalidates the TTL cache immediately,
// even when the previous fetch finished after the invalidation call.
func (c *Client) catalogCacheMatchesTag(tag string) bool {
	c.catalogMu.RLock()
	defer c.catalogMu.RUnlock()
	return c.catalogTag != "" && c.catalogTag == tag
}

func (c *Client) fallbackCatalog(cached *SciXModelCatalog, cachedUID int64, tag string, auth store.AuthState) *SciXModelCatalog {
	if cached != nil && cachedUID == auth.UserID && tag != "" && c.catalogCacheMatchesTag(tag) {
		return cached.Clone()
	}
	if c.sharedCatalog != nil {
		if shared := c.sharedCatalog.Get(tag); shared != nil {
			if shared.SciXCatalog != nil {
				shared.SciXCatalog.ScopeGeneration = fmt.Sprintf("u%d-o%d", auth.UserID, auth.OrgID)
			}
			return shared
		}
	}
	return nil
}

// GetSciXModelCatalog fetches (with 5m TTL cache, retries, and shared fallback) Bohrium desktop client's live model catalog.
func (c *Client) GetSciXModelCatalog(ctx context.Context, forceRefresh bool) (*SciXModelCatalog, error) {
	auth := c.store.GetAuth()
	if strings.TrimSpace(auth.Token) == "" {
		return nil, ErrBohriumNotLoggedIn
	}

	c.catalogMu.RLock()
	cached := c.catalogCache
	fetchedAt := c.catalogFetchedAt
	cachedUID := c.catalogUserID
	cachedTag := c.catalogTag
	c.catalogMu.RUnlock()

	// The catalog tag is part of the desktop profile: a version switch may change
	// which model set upstream resolves, so the URL is rebuilt per call.
	prof := c.ActiveDesktopProfile()
	tag := prof.Protocol.ModelCatalogTag

	if !forceRefresh && cached != nil && cachedUID == auth.UserID && cachedTag == tag && time.Since(fetchedAt) < scixCatalogTTL {
		return cached.Clone(), nil
	}

	rawURL := prof.ModelsURL(c.sigmaLLMBaseURL(prof))
	// Capture the shared-cache generation before the fetch: a version switch that
	// clears the cache while this request is in flight must not be undone by this
	// request writing back a catalog built under the previous tag.
	catalogGeneration := c.sharedCatalog.Generation()
	// No attempt sets Connection: close. Forcing it makes the server tear the
	// connection down immediately after the response, which can race the client's
	// read and surface as a reset, so a retry that actually succeeded was reported
	// as a transport failure. Reusing a healthy connection is preferable, and a
	// connection that died is retired by the transport, which replays an
	// idempotent GET on a fresh one.
	doCatalog := func(tok string) ([]byte, int, error) {
		attemptCtx, cancel := context.WithTimeout(ctx, scixCatalogAttemptTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(attemptCtx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, 0, err
		}
		prof.ApplyCatalogHeaders(req, tok, NewTraceparent())
		resp, err := c.http.DoNative(req)
		if err != nil {
			return nil, 0, err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		return body, resp.StatusCode, err
	}

	var (
		body          []byte
		statusCode    int
		err           error
		tok           = auth.Token
		refreshedOnce bool
	)
	maxAttempts := scixCatalogMaxAttempts
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if ctx.Err() != nil {
			err = ctx.Err()
			break
		}
		body, statusCode, err = doCatalog(tok)
		if err == nil && statusCode == http.StatusUnauthorized && !refreshedOnce {
			refreshedOnce = true
			if refreshed, rErr := c.RefreshToken(ctx, "system"); rErr == nil && refreshed.Token != "" && refreshed.Token != tok {
				tok = refreshed.Token
				body, statusCode, err = doCatalog(tok)
			}
		}
		if err == nil && statusCode >= 200 && statusCode < 300 {
			break
		}
		retryable := (err != nil && ctx.Err() == nil) || (err == nil && (statusCode == http.StatusTooManyRequests || statusCode >= 500))
		if !retryable || attempt == maxAttempts-1 {
			break
		}
		delay := scixCatalogRetryBaseDelay * time.Duration(1<<attempt)
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				err = ctx.Err()
				retryable = false
			case <-timer.C:
			}
			if !retryable {
				break
			}
		}
	}

	if ctx.Err() != nil {
		return nil, fmt.Errorf("fetch SciX model catalog: %w", ctx.Err())
	}
	if err != nil {
		if fb := c.fallbackCatalog(cached, cachedUID, tag, auth); fb != nil {
			return fb, nil
		}
		return nil, fmt.Errorf("fetch SciX model catalog: %w", err)
	}
	if statusCode < 200 || statusCode >= 300 {
		if statusCode >= 500 {
			if fb := c.fallbackCatalog(cached, cachedUID, tag, auth); fb != nil {
				return fb, nil
			}
		}
		return nil, fmt.Errorf("SciX model catalog returned HTTP %d: %s", statusCode, truncateText(string(body), 240))
	}

	var cat SciXModelCatalog
	if err := json.Unmarshal(body, &cat); err != nil {
		return nil, fmt.Errorf("parse SciX model catalog: %w", err)
	}
	if cat.Object == "" {
		cat.Object = "list"
	}
	nowUnix := time.Now().UTC().Unix()
	for i := range cat.Data {
		if cat.Data[i].Object == "" {
			cat.Data[i].Object = "model"
		}
		if cat.Data[i].OwnedBy == "" {
			cat.Data[i].OwnedBy = "sigma"
		}
		if cat.Data[i].Created == 0 {
			cat.Data[i].Created = nowUnix
		}
	}
	digest := sha256.Sum256(body)
	cat.SciXCatalog = &SciXCatalogVersion{
		ScopeGeneration: fmt.Sprintf("u%d-o%d", auth.UserID, auth.OrgID),
		ContentVersion:  hex.EncodeToString(digest[:8]),
	}
	cat.FetchedAt = time.Now().UTC()

	c.catalogMu.Lock()
	c.catalogCache = cat.Clone()
	c.catalogFetchedAt = cat.FetchedAt
	c.catalogUserID = auth.UserID
	c.catalogTag = tag
	c.catalogMu.Unlock()
	c.sharedCatalog.SetIfCurrent(&cat, tag, catalogGeneration)

	return cat.Clone(), nil
}

// ResolveSciXModel looks up a requested model ID/alias against the live SciX catalog.
func (c *Client) ResolveSciXModel(ctx context.Context, requested string) (SciXModel, *SciXModelCatalog, error) {
	cat, err := c.GetSciXModelCatalog(ctx, false)
	if err != nil {
		return SciXModel{}, nil, err
	}
	target := strings.TrimSpace(requested)
	if target == "" {
		target = cat.DefaultModelID(c.cfg.Get().Gateway.DefaultModel)
	}
	if m, ok := cat.FindModel(target); ok {
		return m, cat, nil
	}
	// If cache is older than 5 seconds, try refreshing once in case Bohrium rolled out new models.
	if time.Since(cat.FetchedAt) > 5*time.Second {
		if fresh, rErr := c.GetSciXModelCatalog(ctx, true); rErr == nil {
			cat = fresh
			if m, ok := cat.FindModel(target); ok {
				return m, cat, nil
			}
		}
	}
	return SciXModel{}, cat, fmt.Errorf("model %q not found in Bohrium SciX catalog", requested)
}
