package store

import (
	"time"
)

// GatewayUsageRecord persists a detailed OpenAI /v1/* gateway request record in SQLite.
type GatewayUsageRecord struct {
	ID               string    `json:"id"`
	CreatedAt        time.Time `json:"createdAt"`
	APIKeyID         string    `json:"apiKeyId"`
	APIKeyName       string    `json:"apiKeyName"`
	AccountID        string    `json:"accountId"`
	AccountLabel     string    `json:"accountLabel"`
	Model            string    `json:"model"`
	RequestedModel   string    `json:"requestedModel,omitempty"`
	ReasoningEffort  string    `json:"reasoningEffort,omitempty"`
	Endpoint         string    `json:"endpoint"`
	UpstreamAPI      string    `json:"upstreamApi"`
	Bridged          bool      `json:"bridged"`
	RoutingMode      string    `json:"routingMode"`
	SessionHash      string    `json:"sessionHash,omitempty"`
	RequestID        string    `json:"requestId,omitempty"`
	ClientIP         string    `json:"clientIp,omitempty"`
	UserAgent        string    `json:"userAgent,omitempty"`
	Stream           bool      `json:"stream"`
	HasTools         bool      `json:"hasTools"`
	HasVision        bool      `json:"hasVision"`
	PreflightMode    string    `json:"preflightMode,omitempty"` // "preflight" | "turn_skip" | "disabled" (legacy rows: "tool_skip")
	SciMasterPrompt  bool      `json:"sciMasterPrompt"`
	UsageMultiplier  float64   `json:"usageMultiplier"`
	WeightedTokens   float64   `json:"weightedTokens"`
	Status           int       `json:"status"`
	FirstTokenMs     int64     `json:"firstTokenMs"`
	DurationMs       int64     `json:"durationMs"`
	PromptTokens     int64     `json:"promptTokens"`
	CompletionTokens int64     `json:"completionTokens"`
	ReasoningTokens  int64     `json:"reasoningTokens"`
	CachedTokens     int64     `json:"cachedTokens"`
	TotalTokens      int64     `json:"totalTokens"`
	RunID            string    `json:"runId,omitempty"`
	PhotonCost       float64   `json:"photonCost,omitempty"`
	PhotonState      string    `json:"photonState,omitempty"`
	PhotonCurrency   string    `json:"photonCurrency,omitempty"`
	Error            string    `json:"error,omitempty"`
	// ErrorOrigin/Stage/Code identify who failed, at which pipeline step, and
	// with which stable code.
	ErrorOrigin    string `json:"errorOrigin,omitempty"`
	ErrorStage     string `json:"errorStage,omitempty"`
	ErrorCode      string `json:"errorCode,omitempty"`
	UpstreamStatus int    `json:"upstreamStatus,omitempty"`
	UpstreamCode   string `json:"upstreamCode,omitempty"`
	// RequestGroup links the failover attempts of a single caller request.
	RequestGroup string `json:"requestGroup,omitempty"`
	AttemptIndex int    `json:"attemptIndex,omitempty"`
	// Uncounted marks rejections decided before routing, which must not inflate
	// per-key request totals. The zero value counts the row.
	Uncounted bool `json:"uncounted,omitempty"`
	// The timing split attributes latency to the stage that produced it:
	// RouterMs is gateway-side work before the upstream call (routing, admission
	// preflight, payload build); UpstreamWaitMs ends when the upstream response
	// headers arrive, so 0 means the upstream never responded at all; FirstByteMs
	// ends when the gateway first wrote to the caller, so 0 means the caller never
	// received a byte; DelayCause is the derived verdict shown in the console.
	//
	// omitempty is intentional and load-bearing on the wire: only a row written
	// before this split existed lacks these fields entirely, while a measured
	// zero still ships as 0. The console uses exactly that distinction to decide
	// whether the card applies to a row, so do not add omitempty-trimming magic
	// to "tidy" the payload.
	RouterMs       int64  `json:"routerMs,omitempty"`
	UpstreamWaitMs int64  `json:"upstreamWaitMs,omitempty"`
	FirstByteMs    int64  `json:"firstByteMs,omitempty"`
	DelayCause     string `json:"delayCause,omitempty"`
}

// Failure origin values persisted in gateway_usage_logs.error_origin.
const (
	ErrorOriginClient   = "client"
	ErrorOriginGateway  = "club-auto"
	ErrorOriginUpstream = "upstream"
)

// GatewayErrorEvent stores the heavy diagnostic artifacts of a failed request.
// It is written once per failed caller request and purged on a shorter schedule
// than usage analytics.
type GatewayErrorEvent struct {
	RequestID            string    `json:"requestId"`
	CreatedAt            time.Time `json:"createdAt"`
	Origin               string    `json:"origin"`
	Stage                string    `json:"stage"`
	Code                 string    `json:"code"`
	RequestJSON          string    `json:"requestJson,omitempty"`
	UpstreamRequestJSON  string    `json:"upstreamRequestJson,omitempty"`
	UpstreamResponseText string    `json:"upstreamResponseText,omitempty"`
	AttemptChainJSON     string    `json:"attemptChainJson,omitempty"`
}

// photonCostArg stores NULL until a photon amount is known, so "unknown" never
// masquerades as a free request.
func (r GatewayUsageRecord) photonCostArg() any {
	if r.PhotonState == PhotonStatePriced || r.PhotonState == PhotonStateSettled || r.PhotonState == PhotonStateShared {
		return r.PhotonCost
	}
	return nil
}

// GatewayKeyUsage contains persisted per-key counters used by the key-management
// page and by admission-time quota checks.
type GatewayKeyUsage struct {
	APIKeyID      string     `json:"apiKeyId"`
	RequestCount  int64      `json:"requestCount"`
	TotalTokens   int64      `json:"totalTokens"`
	TodayRequests int64      `json:"todayRequests"`
	TodayTokens   int64      `json:"todayTokens"`
	PhotonTotal   float64    `json:"photonTotal"`
	TodayPhotons  float64    `json:"todayPhotons"`
	LastUsedAt    *time.Time `json:"lastUsedAt,omitempty"`
}

// PhotonState values persisted alongside each request row.
const (
	PhotonStatePending = "pending"
	PhotonStatePriced  = "priced"
	PhotonStateSettled = "settled"
	PhotonStateUnknown = "unknown"
	// PhotonStateShared marks a request whose round cost is carried by another
	// request of the same run (tool loops share one billed round).
	PhotonStateShared = "shared"
)

type gatewayDailyCounter struct {
	requests int64
	tokens   int64
	photons  float64
}

// UsageQueryOptions filters and groups gateway analytics queries.
type UsageQueryOptions struct {
	RangeDays   int    // 1 (24h), 7, 30, 90, 180, or <=0 for all retained records
	Granularity string // "auto" | "hour" | "day"
	APIKeyID    string
	Model       string
	AccountID   string
	Timezone    string // e.g. "Asia/Shanghai"
	Now         time.Time
}

// UsageLogsQueryOptions filters and paginates detailed usage records (sub2api-style table).
type UsageLogsQueryOptions struct {
	RangeDays int
	APIKeyID  string
	Model     string
	AccountID string
	Status    string // "" | "all" | "success" | "error"
	Stream    string // "" | "all" | "true" | "false"
	Origin    string // "" | "client" | "club-auto" | "upstream"
	Stage     string // "" | ingress | decode | ...
	Code      string // exact error_code match
	Query     string // substring search across IP, UA, model, key, account, requestId, sessionHash, error
	Timezone  string
	Now       time.Time
	Page      int
	PageSize  int
}

// UsageLogsPage holds one page of detailed gateway usage records.
type UsageLogsPage struct {
	Items      []GatewayUsageRecord `json:"items"`
	Total      int64                `json:"total"`
	Page       int                  `json:"page"`
	PageSize   int                  `json:"pageSize"`
	TotalPages int                  `json:"totalPages"`
}

// UsageSummary totals token consumption and call reliability over the selected window.
type UsageSummary struct {
	TotalRequests    int64   `json:"totalRequests"`
	SuccessRequests  int64   `json:"successRequests"`
	FailedRequests   int64   `json:"failedRequests"`
	SuccessRate      float64 `json:"successRate"`
	PromptTokens     int64   `json:"promptTokens"`
	CompletionTokens int64   `json:"completionTokens"`
	ReasoningTokens  int64   `json:"reasoningTokens"`
	CachedTokens     int64   `json:"cachedTokens"`
	TotalTokens      int64   `json:"totalTokens"`
	WeightedTokens   float64 `json:"weightedTokens"`
	PhotonPriced     float64 `json:"photonPriced"`
	PhotonSettled    float64 `json:"photonSettled"`
	AvgFirstTokenMs  float64 `json:"avgFirstTokenMs"`
	AvgDurationMs    float64 `json:"avgDurationMs"`
	ActiveKeys       int     `json:"activeKeys"`
	ActiveModels     int     `json:"activeModels"`
	ActiveAccounts   int     `json:"activeAccounts"`
}

// TimeSeriesBucket aggregates usage within a single hour or calendar day.
type TimeSeriesBucket struct {
	Bucket           string  `json:"bucket"` // "2026-11-26" or "2026-11-26 14:00"
	Label            string  `json:"label"`  // Compact axis label "11-26" or "14:00"
	Requests         int64   `json:"requests"`
	SuccessRequests  int64   `json:"successRequests"`
	FailedRequests   int64   `json:"failedRequests"`
	PromptTokens     int64   `json:"promptTokens"`
	CompletionTokens int64   `json:"completionTokens"`
	ReasoningTokens  int64   `json:"reasoningTokens"`
	CachedTokens     int64   `json:"cachedTokens"`
	TotalTokens      int64   `json:"totalTokens"`
	WeightedTokens   float64 `json:"weightedTokens"`
	PhotonPriced     float64 `json:"photonPriced"`
	PhotonSettled    float64 `json:"photonSettled"`
}

// DimensionUsage summarizes consumption grouped by API key, model, or Bohrium account.
type DimensionUsage struct {
	ID               string  `json:"id"`
	Name             string  `json:"name"`
	Requests         int64   `json:"requests"`
	SuccessRequests  int64   `json:"successRequests"`
	FailedRequests   int64   `json:"failedRequests"`
	PromptTokens     int64   `json:"promptTokens"`
	CompletionTokens int64   `json:"completionTokens"`
	ReasoningTokens  int64   `json:"reasoningTokens"`
	CachedTokens     int64   `json:"cachedTokens"`
	TotalTokens      int64   `json:"totalTokens"`
	WeightedTokens   float64 `json:"weightedTokens"`
	PhotonPriced     float64 `json:"photonPriced"`
	PhotonSettled    float64 `json:"photonSettled"`
	AvgDurationMs    float64 `json:"avgDurationMs"`
	SharePercent     float64 `json:"sharePercent"`
}

// KeyModelUsage summarizes token usage for a specific (API Key, Model) pair.
type KeyModelUsage struct {
	APIKeyID         string  `json:"apiKeyId"`
	APIKeyName       string  `json:"apiKeyName"`
	Model            string  `json:"model"`
	Requests         int64   `json:"requests"`
	PromptTokens     int64   `json:"promptTokens"`
	CompletionTokens int64   `json:"completionTokens"`
	ReasoningTokens  int64   `json:"reasoningTokens"`
	CachedTokens     int64   `json:"cachedTokens"`
	TotalTokens      int64   `json:"totalTokens"`
	WeightedTokens   float64 `json:"weightedTokens"`
}

// FilterOption lists a selectable key, model, or account present in usage history.
type FilterOption struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// GatewayAnalytics is the full dashboard payload returned by GET /api/gateway/analytics.
type GatewayAnalytics struct {
	RangeDays          int                `json:"rangeDays"`
	Granularity        string             `json:"granularity"`
	Timezone           string             `json:"timezone"`
	From               time.Time          `json:"from"`
	To                 time.Time          `json:"to"`
	Summary            UsageSummary       `json:"summary"`
	TimeSeries         []TimeSeriesBucket `json:"timeSeries"`
	ByKey              []DimensionUsage   `json:"byKey"`
	ByModel            []DimensionUsage   `json:"byModel"`
	ByAccount          []DimensionUsage   `json:"byAccount"`
	ByKeyModel         []KeyModelUsage    `json:"byKeyModel"`
	AvailableKeys      []FilterOption     `json:"availableKeys"`
	AvailableModels    []FilterOption     `json:"availableModels"`
	AvailableAccounts  []FilterOption     `json:"availableAccounts"`
	TotalStoredRecords int64              `json:"totalStoredRecords"`
	OldestRecordAt     *time.Time         `json:"oldestRecordAt,omitempty"`
}
