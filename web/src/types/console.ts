export type ConsoleTab =
  | "overview"
  | "assets"
  | "gateway"
  | "apiKeys"
  | "analytics"
  | "logs"
  | "recon"
  | "settings"

export interface AccountScheduleInfo {
  accountId?: string
  plannedTodayAt?: string
  doneToday?: boolean
  running?: boolean
  lastScheduledDay?: string
  lastRunSummary?: string
}

/** The stable per-account Web fingerprint the backend presents upstream. */
export interface DeviceProfile {
  presetId: string
  screenWidth: number
  screenHeight: number
  memoryGB: number
  userAgent: string
}

/**
 * One selectable desktop Chrome identity. `version`/`revision` identify the Chrome
 * for Testing build the identity is pinned to; `userAgent` is the reduced UA that
 * build actually reports (Chrome/<major>.0.0.0), never the full build number.
 */
export interface ChromeCatalogOption {
  version: string
  revision: string
  platform: string
  major: number
  userAgent: string
}

/** The admin catalog view served by GET /api/device-profile/chrome-versions. */
export interface ChromeCatalogResponse {
  ok: boolean
  timestamp: string
  source: "official" | "fallback"
  stale: boolean
  warning?: string
  options: ChromeCatalogOption[]
}

export interface AccountSummaryView {
  id: string
  userId: number
  orgId: number
  userType: number
  label: string
  nickname: string
  phone?: string
  email?: string
  avatar?: string
  loginMethod: string
  clubBound: boolean
  expiresAt?: string
  lastLoginAt?: string
  lastRefreshAt?: string
  storeId: string
  poolEnabled: boolean
  poolOrder: number
  checkinEnabled: boolean
  photonBalance: number
  orgBalance: number
  walletBalanceCny: number
  balanceUpdatedAt?: string
  /** 有效余额来自结算后的本地估算，而非实时查询；个人/组织两列仍为上次实查快照。 */
  balanceEstimated?: boolean
  /** 估算的生成时间；与 balanceUpdatedAt（实查时间）分开表示。 */
  balanceEstimatedAt?: string
  healthStatus: "active" | "expired" | "insufficient" | "cooldown" | string
  cooldownUntil?: string
  lastError?: string
  lastScheduledDay?: string
  lastRunAt?: string
  lastRunSummary?: string
  /** 账号的设备档案；升级前创建的行可能缺失。 */
  deviceProfile?: DeviceProfile
  displayName: string
  effectiveBalance: number
  weightPercent: number
  healthyForPool: boolean
  expiresInSec: number
  activeBindings: number
  schedule?: AccountScheduleInfo
}

export interface AccountTransferPreviewItem {
  index: number
  label: string
  userId: number
  orgId: number
  nickname: string
  phone?: string
  email?: string
  expiresAt?: string
  clubBound: boolean
  existing: boolean
  effectiveLabel?: string
  valid: boolean
  error?: string
}

export interface AccountTransferPreviewResponse {
  ok: boolean
  items: AccountTransferPreviewItem[]
  validCount: number
  errorCount: number
}

export interface AccountExportResponse {
  ok: boolean
  count: number
  csv: string
}

export interface AccountBatchResultRow {
  accountId: string
  displayName?: string
  success: boolean
  skipped?: boolean
  error?: string
}

export interface AccountBatchResultResponse {
  ok: boolean
  results?: AccountBatchResultRow[]
  deleted?: number
  refreshed?: number
}

export interface AccountOverviewSummary {
  totalAccounts: number
  onlineAccounts: number
  poolAccounts: number
  healthyPoolAccounts: number
  totalPhotons: number
  totalOrgBalance: number
  poolEffectivePhotons: number
  checkinDoneToday: number
  checkinEnabledCount: number
  activeBindings: number
}

export interface MembershipInfo {
  display: boolean
  level?: string
  expireDate?: string
  free: boolean
  photonNumber: number
  nextBenefitDate?: string
}

export interface ClientLoginBenefitStatus {
  personalAccount: boolean
  withinActivityPeriod: boolean
  firstLogin: boolean
  hasOldActivityLogin: boolean
  benefitReceived: boolean
  trialMembershipReceived: boolean
  grantStateKnown: boolean
  eligible: boolean
  received: boolean
  membership: MembershipInfo | null
  warnings: string[]
  reason: string
  checkedAt?: string
}

export interface DailyTaskItem {
  taskKey: string
  actionKey?: string
  titleZh?: string
  descriptionZh?: string
  rewardAmount: number
  status: number
  statusLabel: string
  skipped?: boolean
  skipReason?: string
}

export interface DailyTasksResponse {
  taskDate?: string
  totalCount: number
  completedCount: number
  skippedCount: number
  earnedPhotons: number
  tasks: DailyTaskItem[]
}

export interface QuotaMetric {
  remaining: number | null
  total: number | null
}

export interface ExpiringLot {
  remaining: number
  description?: string
  sourceType?: string
  createdTime?: string
  expireTime?: string
}

export interface IntegralHistoryItem {
  amount: number
  description?: string
  type?: string
  expireAt?: string
  createdAt?: string
}

export interface StorageInfo {
  usedPercent?: number
  remainingHuman?: string
  usedHuman?: string
  totalHuman?: string
}

export interface PointsAndCapacity {
  photonBalance: number
  orgBalance: number
  orgBalanceLimit: number
  walletBalance: number
  expiring7DayPhotons: number
  storage?: StorageInfo
  paperQuota?: QuotaMetric
  knowledgeChat?: QuotaMetric
  deepResearch?: QuotaMetric
  expiringLots?: ExpiringLot[]
  recentIntegralHistory?: IntegralHistoryItem[]
  warnings?: string[]
}

export interface SchedulerStatus {
  enabled: boolean
  running: boolean
  currentJob?: string
  timeHHMM: string
  timezone: string
  jitterMinutes: number
  nextRunAt?: string
  lastScheduledDay?: string
  lastRunSummary?: string
}

export interface PromptStats {
  scienceSpacePrompts: number
  academicWritingPrompts: number
  literatureReadingPrompts: number
  paperCatalogCount: number
}

export interface RunLogItem {
  id: string
  accountId?: string
  accountUid?: number
  nickname?: string
  timestamp: string
  trigger: string
  action: string
  taskKey?: string
  taskTitle?: string
  success: boolean
  skipped?: boolean
  message: string
  durationMs: number
  meta?: {
    promptPreview?: string
    [key: string]: unknown
  }
}

export interface TaskJob {
  id: string
  kind: "single_task" | "account_all" | "all_accounts" | string
  accountId?: string
  accountName?: string
  taskKey?: string
  status: "running" | "completed" | "failed" | string
  message?: string
  error?: string
  startedAt: string
  completedAt?: string
  durationMs: number
  singleResult?: {
    success?: boolean
    skipped?: boolean
    message?: string
    taskTitle?: string
  }
  accountResult?: {
    summary?: string
    allWebDone?: boolean
    results?: Array<{
      success: boolean
      skipped?: boolean
      taskTitle?: string
      message?: string
    }>
  }
  allResults?: Array<{
    accountId: string
    displayName: string
    success: boolean
    skipped?: boolean
    error?: string
  }>
}

export interface OverviewResponse {
  ok: boolean
  version: string
  userAgent: string
  selectedAccountId: string
  accounts: AccountSummaryView[]
  accountSummary: AccountOverviewSummary
  tasks?: DailyTasksResponse | null
  tasksError?: string
  assets?: PointsAndCapacity | null
  assetsError?: string
  clientBenefit?: ClientLoginBenefitStatus | null
  clientBenefitError?: string
  scheduler: SchedulerStatus
  activeJobs?: TaskJob[] | null
  promptStats: PromptStats
  pdfStats: { cached: number; custom: number }
  reconDir: string
  desktop?: DesktopSettingsView
  logs: RunLogItem[]
}

export interface PoolMemberView {
  accountId: string
  userId: number
  displayName: string
  effectiveBalance: number
  photonBalance: number
  orgBalance: number
  weightPercent: number
  healthy: boolean
  healthStatus?: string
  activeBindings: number
  /** Absent/zero means this account's photons were never queried by hand. */
  balanceUpdatedAt?: string
  /** 有效余额为结算后的估算值，而非实时查询结果。 */
  balanceEstimated?: boolean
  balanceEstimatedAt?: string
}

export interface SessionBindingItem {
  sessionHash: string
  accountId: string
  accountLabel?: string
  accountNickname?: string
  accountUid?: number
  modelHint?: string
  hitCount: number
  createdAt: string
  lastUsedAt: string
  expiresAt: string
}

export interface GatewayApiKey {
  id: string
  name: string
  key: string
  createdAt?: string
  updatedAt?: string
  enabled: boolean
  defaultModel?: string
  restrictModels: boolean
  allowedModels: string[]
  rateLimit: number
  concurrencyLimit: number
  expiresAt?: string
  tokenQuota: number
  dailyTokenQuota: number
  /** 光子积分限额；与 tokenQuota / dailyTokenQuota 互斥，0 表示不限。 */
  photonQuota: number
  /** 每日光子积分限额，按调度器时区自然日重置；与 Token 限额互斥，0 表示不限。 */
  dailyPhotonQuota: number
  status: "active" | "disabled" | "expired" | "quota_exhausted" | string
  requestCount: number
  totalTokens: number
  todayRequests: number
  todayTokens: number
  lastUsedAt?: string
  /** 服务端判定的生效限额单位：光子 / Token / 空（不限）。 */
  quotaUnit: "TOKEN" | "PHOTON" | ""
  /** 该 Key 已落账的光子积分消耗（含服务端定价估算）。 */
  photonUsed: number
  /** 该 Key 在当前调度器自然日内的光子积分消耗。 */
  todayPhotons: number
  remainingQuota?: number
  remainingDailyQuota?: number
  remainingPhotonQuota?: number
  /** 每日光子额度剩余；未启用该维度时缺省。 */
  remainingDailyPhotonQuota?: number
}

export interface GatewayConfigView {
  enabled: boolean
  defaultModel: string
  allowNoAuth: boolean
  corsOrigins: string
  preflightMode: boolean
  sciMasterPrompt: boolean
  analyticsRetentionDays?: number
  balanceCurrency?: "PHOTON" | "CNY"
  photonPerCny?: number
  storeId?: string
  apiKeys: GatewayApiKey[]
  modelEnabled?: Record<string, boolean>
  /** 规范模型 ID → 对外暴露的模型 ID（upstream 始终使用规范 ID）；清空后为 null。 */
  modelAliases?: Record<string, string> | null
}

export interface SciXModelItem {
  id: string
  name?: string
  api?: string
  hidden?: boolean
  context_window?: number
  max_output_tokens?: number
  input?: string[]
  reasoning_effort?: string
  reasoning_efforts?: string[]
  presentation?: {
    name?: string
    description?: string
    visible?: boolean
    default?: boolean
    sortOrder?: number
    usageMultiplier?: number
  }
}

export interface GatewayRecentRequest {
  timestamp: string
  apiKeyId?: string
  apiKeyName?: string
  endpoint: string
  stream?: boolean
  model?: string
  accountId?: string
  accountLabel?: string
  routingMode?: string
  status: number
  error?: string
  durationMs: number
  promptTokens: number
  completionTokens: number
  reasoningTokens: number
}

export interface GatewayStatusResponse {
  ok: boolean
  bohriumLoggedIn: boolean
  desktopProfile?: {
    version: string
    label?: string
    modelCatalogTag: string
    runtimeValue?: string
  }
  config: GatewayConfigView
  pool: {
    pooled: PoolMemberView[]
    candidates: AccountSummaryView[]
    totalEffectiveBalance: number
    activeBindingCount?: number
    ttlDays?: number
  }
  accounts: AccountSummaryView[]
  /** Same aggregate the overview returns; used to merge a single refreshed row in place. */
  accountSummary?: AccountOverviewSummary
  bindings: SessionBindingItem[]
  catalog?: { data?: SciXModelItem[] } | null
  catalogError?: string
  stats: {
    totalRequests: number
    chatRequests: number
    responseRequests: number
    streamRequests: number
    promptTokens: number
    completionTokens: number
    reasoningTokens: number
    storedResponses: number
    recentRequests: GatewayRecentRequest[]
  }
  playgroundPrompts?: string[]
}

export interface SettingsPayload {
  userAgent: string
  proxyUrl: string
  taskDelaySec: number
  cancelAfterMs: number
  reconDir?: string
  desktop?: DesktopSettingsView
  schedule: {
    enabled: boolean
    timeHHMM: string
    timezone: string
    jitterMinutes: number
    autoClaim: boolean
    autoRefresh: boolean
  }
}

/** One desktop client build an operator may activate. */
export interface DesktopProfileOption {
  version: string
  label: string
  status: string
  selectable: boolean
  isDefault: boolean
  modelCatalogTag: string
  notes?: string
}

/** The identifiers the active profile emits on every desktop request. */
export interface DesktopActiveProfile {
  version: string
  label: string
  modelCatalogTag: string
  runtimeHeader: string
  runtimeValue: string
  executionVersion: number
  executionScenario: string
  loginChannel: string
  serviceVersion: string
}

/** The read-only outcome of the upstream desktop version probe. */
export interface DesktopUpdateStatus {
  checkedAt?: string
  probeVersion?: string
  activeVersion?: string
  defaultVerifiedVersion?: string
  source?: string
  status?: string
  latestVersion?: string
  updateAvailable?: boolean
  selectable?: boolean
  minimumSupportedVersion?: string
  dropList?: string[]
  activeDeprecated?: boolean
  pubDate?: string
  notes?: string
  error?: string
}

export interface DesktopSettingsView {
  selectedVersion: string
  effectiveVersion: string
  defaultVersion: string
  envOverridden: boolean
  activeProfile: DesktopActiveProfile
  profiles: DesktopProfileOption[]
  upstream?: DesktopUpdateStatus | null
}

export interface ReconStatusResponse {
  ok: boolean
  baselineExists: boolean
  manifestPath: string
  fetchedAt?: string
  assetCount?: number
  totalBytes?: number
  markers?: {
    plazaTasksEndpoint?: boolean
    plazaClaimEndpoint?: boolean
    gatewayHeader?: boolean
    wechatQrEndpoint?: boolean
  }
}

export interface ReconDiffData {
  same: boolean
  summary: string
  markerChanges?: string[]
  added?: Array<{ url: string }>
  changed?: Array<{ url: string }>
  removed?: Array<{ url: string }>
}

export interface UsageSummary {
  totalRequests: number
  successRequests: number
  failedRequests: number
  successRate: number
  promptTokens: number
  completionTokens: number
  reasoningTokens: number
  cachedTokens: number
  totalTokens: number
  weightedTokens?: number
  photonPriced: number
  photonSettled: number
  avgFirstTokenMs?: number
  avgDurationMs: number
  activeKeys: number
  activeModels: number
  activeAccounts: number
}

export interface TimeSeriesBucket {
  bucket: string
  label: string
  requests: number
  successRequests: number
  failedRequests: number
  promptTokens: number
  completionTokens: number
  reasoningTokens: number
  cachedTokens: number
  totalTokens: number
  weightedTokens?: number
  photonPriced: number
  photonSettled: number
}

export interface DimensionUsage {
  id: string
  name: string
  requests: number
  successRequests: number
  failedRequests: number
  promptTokens: number
  completionTokens: number
  reasoningTokens: number
  cachedTokens: number
  totalTokens: number
  weightedTokens?: number
  photonPriced: number
  photonSettled: number
  avgDurationMs: number
  sharePercent: number
}

export interface KeyModelUsage {
  apiKeyId: string
  apiKeyName: string
  model: string
  requests: number
  promptTokens: number
  completionTokens: number
  reasoningTokens: number
  cachedTokens: number
  totalTokens: number
  weightedTokens?: number
}

export interface FilterOption {
  id: string
  name: string
}

export interface GatewayAnalyticsData {
  rangeDays: number
  granularity: "hour" | "day"
  timezone: string
  from: string
  to: string
  summary: UsageSummary
  timeSeries: TimeSeriesBucket[]
  byKey: DimensionUsage[]
  byModel: DimensionUsage[]
  byAccount: DimensionUsage[]
  byKeyModel: KeyModelUsage[]
  availableKeys: FilterOption[]
  availableModels: FilterOption[]
  availableAccounts: FilterOption[]
  totalStoredRecords: number
  oldestRecordAt?: string
}

export interface GatewayAnalyticsResponse {
  ok: boolean
  analyticsRetentionDays: number
  analytics: GatewayAnalyticsData
}

export interface GatewayUsageLogItem {
  id: string
  createdAt: string
  apiKeyId: string
  apiKeyName: string
  accountId: string
  accountLabel: string
  model: string
  requestedModel?: string
  reasoningEffort?: string
  endpoint: string
  upstreamApi: string
  bridged: boolean
  routingMode: string
  sessionHash?: string
  requestId?: string
  clientIp?: string
  userAgent?: string
  stream: boolean
  hasTools: boolean
  hasVision: boolean
  preflightMode?: string
  sciMasterPrompt: boolean
  usageMultiplier: number
  weightedTokens: number
  status: number
  firstTokenMs: number
  /**
   * 耗时拆分（ms），用于区分“上游慢”“网关慢”“调用方中断”。
   * 该功能上线前写入的历史行没有这些字段：服务端对 0 与空值都做了
   * omitempty，因此 `undefined` 只出现在旧行，`0` 一定是真实测量值。
   * routerMs 为网关自身前置开销（解码、路由、准入预检、负载组装），
   * 不含调用方上传请求体的时间；
   * upstreamWaitMs 为各次尝试到上游响应头到达为止的等待之和，0 表示上游从未响应；
   * firstByteMs 为从请求开始到网关首次向调用方写出字节的时长，0 表示一个字节都没写出。
   */
  routerMs?: number
  upstreamWaitMs?: number
  firstByteMs?: number
  /** 服务端根据上述时刻推导的耗时归因。 */
  delayCause?:
    | "upstream_slow"
    | "upstream_body_slow"
    | "client_abort"
    | "gateway_slow"
    | "client_upload_slow"
    | "generation_slow"
    | ""
  durationMs: number
  promptTokens: number
  completionTokens: number
  reasoningTokens: number
  cachedTokens: number
  totalTokens: number
  /** SciX 上游 runId，用于与服务端结算记录对齐。 */
  runId?: string
  /**
   * 光子积分消耗。settled 为服务端已结算整数；priced 为服务端定价估算（可能为小数）；
   * pending 尚未结算；unknown 表示超时未取得，禁止按 0 处理；shared 表示成本由同轮另一请求承载。
   */
  photonCost?: number
  photonState?: "pending" | "priced" | "settled" | "unknown" | "shared"
  photonCurrency?: "PHOTON"
  error?: string
  /** 错误来源：调用方(client) / 网关(club-auto) / 上游(upstream)。 */
  errorOrigin?: "client" | "club-auto" | "upstream" | ""
  /** 失败所在环节，如 validate / preflight / transport / upstream_response。 */
  errorStage?: string
  /** 稳定错误码，如 unsupported_input_modality / upstream_invalid_request。 */
  errorCode?: string
  /** 上游 HTTP 状态（仅 origin=upstream 时存在）。 */
  upstreamStatus?: number
  /** 上游错误码（若上游提供）。 */
  upstreamCode?: string
  /** 同一次调用多次故障转移尝试共享的分组 ID。 */
  requestGroup?: string
  /** 故障转移尝试序号，0 表示无重试。 */
  attemptIndex?: number
  /** true 表示该行不计入密钥累计用量（路由前的拒绝）。 */
  uncounted?: boolean
}

/** 单个失败请求留存的诊断详情（GET /api/gateway/analytics/error/{requestId}）。 */
export interface GatewayErrorEventDetail {
  ok: boolean
  event?: {
    requestId: string
    createdAt: string
    origin: string
    stage: string
    code: string
  }
  request?: RequestCapture | null
  upstreamRequest?: UpstreamRequestCapture | null
  upstreamResponse?: UpstreamResponseCapture | null
  attempts?: AttemptRecord[] | null
}

export interface RequestCapture {
  method?: string
  path?: string
  query?: string
  user_agent?: string
  content_type?: string
  content_length?: number
  body_bytes?: number
  body_sha256?: string
  auth_present?: boolean
  truncated?: boolean
  parsed?: RequestShape | null
  body_excerpt?: string
}

export interface RequestShape {
  model?: string
  stream?: boolean
  message_count?: number
  roles?: string[]
  input_items?: number
  tool_count?: number
  tool_choice?: string
  max_tokens?: number
  reasoning_effort?: string
  instructions?: boolean
  images?: Array<{ path: string; kind: string; mime?: string; bytes?: number; sha256?: string }>
}

export interface UpstreamRequestCapture {
  path?: string
  payload_bytes?: number
  stream?: boolean
  session_id?: string
  run_id?: string
  call_id?: string
  purpose?: string
  traceparent?: string
  images?: Array<{ path: string; kind: string; mime?: string; bytes?: number }>
  truncated?: boolean
  payload_excerpt?: string
}

export interface UpstreamResponseCapture {
  status?: number
  request_id?: string
  content_type?: string
  retry_after?: string
  body_excerpt?: string
  truncated?: boolean
}

export interface AttemptRecord {
  attempt: number
  account_id?: string
  account_label?: string
  routing_mode?: string
  upstream_api?: string
  status: number
  origin: string
  stage: string
  code: string
  upstream_status?: number
  upstream_code?: string
  duration_ms: number
  detail?: string
}

export interface UsageLogsPageResponse {
  ok: boolean
  items: GatewayUsageLogItem[]
  total: number
  page: number
  pageSize: number
  totalPages: number
}
