# 上游接口契约清单与桌面客户端版本升级规程

本文件是本仓库维护上游兼容性的唯一契约台账。上游前端或桌面客户端发布新版本时，按第 7 节的规程逐项比对本文件的接口清单与 `internal/desktopcompat/data/profiles.json`，即可判定新版本是需要登记新档案、还是仅需更新版本标识。

阅读顺序建议：第 1 节确定版本档案的字段与生效路径；第 2 至 6 节按调用面列出全部接口；第 7 节给出升级操作步骤。

## 1. 版本注册表与配置映射总览

### 1.1 分层继承结构

`internal/desktopcompat/data/profiles.json` 以 `go:embed` 编译进二进制，运行时只读。文件由三层组成：

- `defaultVersion`：默认选中的已核验版本。新建配置与所有回退分支都以它为准。
- `base`：所有版本共享的协议基线，分为 `protocol`（22 个字段）、`telemetry`（基线 7 个字段，另加逐版本覆盖的 3 个版本属性）与 `updater`（4 个字段）三组。
- `profiles[]`：逐版本档案。每项必须给出 `version`、`label`、`status` 与中文 `notes`，并按需覆盖 `base` 的任意字段；未被覆盖的字段继承 `base`。

`status` 取值为 `verified` 或 `retired`，只有 `verified` 参与可选集合与默认版本解析。加载时 `registry.go` 用指针字段的中间结构做逐字段叠加，因此「未写」与「显式写零值」可以区分；`profiles[]` 按语义化版本倒序排列。

### 1.2 字段与运行时消费者对照

`protocol` 组：

| 字段 | 含义 | 运行时消费者 |
| --- | --- | --- |
| `loginChannel` | 桌面登录渠道值 | `PlatformDesktopReferer`、`client_benefit.go` 的 `client-activity` 查询 |
| `runtimeHeader` / `runtimeValue` | 原生运行时标识头 | `ApplyCatalogHeaders`、`ApplyPreflightHeaders`、`ApplyLLMHeaders` |
| `executionHeader` | 执行信封头名 | `ApplyLLMHeaders`、`bohrium.SciXExecutionHeader` 调用方 |
| `executionVersion` / `executionScenario` | 执行信封的 `version` 与 `scenario` | `ExecutionDefaults`，经 `BuildSciXExecutionHeader` 写入 |
| `serviceExecutionHeader` | 检索服务的执行上下文头 | `ApplySearchHeaders` |
| `mirrorRequestIdHeader` | 镜像写入的请求标识头 | `ApplyMirrorHeaders` |
| `modelCatalogTag` | 模型目录与对话请求的 `tag` | `ModelsURL`、`LLMURL`、`bohrium.SciXModelCatalogTag` |
| `sigmaLlmPathPrefix` | 原生 LLM 网关路径前缀 | `SigmaLLMBaseURL`，经 `Client.sigmaLLMBaseURL` 用于 `ModelsURL`、`PreflightURL`、`LLMURL` |
| `sigmaSearchPathPrefix` | 托管检索路径前缀 | `SearchURL` |
| `membershipPathPrefix` | 首登礼包状态路径前缀 | `MembershipURL` |
| `billingSessionsPath` | 计费会话查询路径 | `BillingSessionsURL` |
| `finishRoundPath` | 轮次结算路径 | `FinishRoundURL` |
| `mirrorPathPrefix` | 会话镜像路径前缀 | `MirrorURL` |
| `tracesPath` | OTLP 上报路径 | `TracesURL` |
| `billingMaxBatch` | 单次结算查询的 run 上限 | `BillingBatchSize` |
| `billingPlatformHeader` / `billingPlatformValue` | 计费查询的平台标识头 | `BillingSessionsHeaders` |
| `defaultDesktopModel` | 桌面任务默认模型 | `desktop_task.go` |
| `desktopToolSet` / `desktopPromptSet` | 登记用兼容标识，当前无运行时消费者 | —（变更工具或提示词须同步核验并替换 `internal/prompts/data/desktop_tools.json` 与 `internal/prompts/data/scimaster_system_prompt.txt`；仅改这两个字段不会改变请求） |

`telemetry` 组：

| 字段 | 含义 | 运行时消费者 |
| --- | --- | --- |
| `serviceName` | OTLP `service.name` | `OTLPResourceAttrs` |
| `serviceVersion` | OTLP `service.version`，逐版本覆盖 | `OTLPResourceAttrs` |
| `appVersion` | OTLP `scix.app.version`，逐版本覆盖 | `OTLPResourceAttrs` |
| `appBuild` | OTLP `scix.app.build`，逐版本覆盖 | `OTLPResourceAttrs` |
| `serviceNamespace` | OTLP `service.namespace` | `OTLPResourceAttrs` |
| `deploymentEnvironment` | OTLP 两个部署环境属性 | `OTLPResourceAttrs` |
| `serviceFeature` | `acs.arms.service.feature` | `OTLPResourceAttrs` |
| `instrumentationSdk` | `gen_ai.instrumentation.sdk.name` | `OTLPResourceAttrs` |
| `scopeName` / `scopeVersion` | 仪表化作用域 | `OTLPScope` |

`updater` 组：

| 字段 | 含义 | 运行时消费者 |
| --- | --- | --- |
| `endpointPath` | 更新清单路径 | `UpdaterURL` |
| `releasesPath` | 匿名发布清单路径 | `ReleasesURL` |
| `target` / `arch` | 更新清单的查询参数 | `UpdaterURL` |

### 1.3 四道准入闸门

「已核验」是唯一的选择条件，四个入口都不得放行未核验版本：

1. `PUT /api/settings`：请求体含 `desktopVersion` 时先调用 `desktopcompat.IsSelectable`，不通过直接返回 HTTP `400` 与中文原因，且不写入任何字段。
2. 环境变量 `BOHRIUM_DESKTOP_VERSION`：仅当 `IsSelectable` 为真才覆盖配置，否则打印告警并沿用配置文件的值。
3. 手工编辑 `data/config.json`：`fillMissingDefaults` 对不可选值打印告警并回退到 `defaultVersion`。
4. 控制台下拉框：只渲染 `buildDesktopSettingsView` 中 `selectable === true` 的档案。

切换成功后立即调用 `InvalidateSciXCatalogCaches()` 清空模型目录缓存，下一次请求即按新档案装配，无需重启。原生 LLM 基址由 `Client.sigmaLLMBaseURL` 在每次请求时按活动档案的 `sigmaLlmPathPrefix` 拼在 `WWWBase` 上；`SigmaLLMBase` 仅在测试或显式覆盖时非空。

### 1.4 传输层指纹

第 2 至 6 节的「传输层」列区分四个请求入口（`DoJSON` / `DoStream` / `DoNative` / `DoNativeStream`），它们不仅决定请求头，也决定 TLS ClientHello 的形状。`internal/chromehttp` 为每个入口维护独立的 `profileTransport`，握手由 `github.com/refraction-networking/utls` 完成，证书校验、HTTP/2 协商、代理与流式取消均沿用原有语义。

| 通道 | ClientHello | 应用层标识 | 说明 |
| --- | --- | --- | --- |
| Web（`DoJSON` / `DoStream` / `DoTransfer`） | uTLS `HelloChrome_133`（`webClientHelloName = "chrome-133"`） | 每账号设备档案决定：`Chrome/<major>.0.0.0` UA（Windows 或 macOS，主版本 133–136）、`Sec-CH-UA*`、`Accept-Language` | 派生值来自同一份 UA：`Sec-CH-UA` 取主版本，`Sec-CH-UA-Platform` 取 `"Windows"` 或 `"macOS"`。可选 UA 由 `GET /api/device-profile/chrome-versions` 生成（Chrome for Testing `known-good-versions.json`，1 小时缓存，刷新失败回退 stale 或内置预设）；UA 不包含完整构建号 |
| Desktop 原生（`DoNative` / `DoNativeStream` / `DoNativeStreamNoRedirect`） | 手工构造的 reqwest-rustls 形状（`nativeClientHelloName = "reqwest-rustls"`）：不含 GREASE，密钥交换为 X25519 / P-256 / P-384，TLS 1.3 与 1.2，ALPN `h2,http/1.1` | 无 Chrome UA、无 `Sec-CH-UA*`、无 `Accept-Language` | `User-Agent` 头被置为空切片以抑制 Go 默认的 `Go-http-client/1.1`，与 `scix.exe` 使用 Rust `reqwest` 的行为一致 |

证据边界必须写明，不得据本节作出超出证据的断言：

- Web 通道的 Chrome 预设来自 uTLS 随库维护的指纹表，属于「已知 Chrome 形状」，不等于完整浏览器运行时：WebView 能力、JavaScript 挑战、Canvas/WebGL 等运行时指纹均未复刻。
- 可选 UA 主版本（133–136）与 TLS ClientHello 是两个维度：Web 通道对任何档案都使用同一个 `HelloChrome_133` 预设，切换 UA 只改变应用层 UA 与 Client Hints，不改变握手；因此不得把「可选 Chrome 135/136 UA」理解为对应版本的 ClientHello，也不得据此声称与真实浏览器逐版本一致。
- Desktop 通道的 reqwest-rustls 形状是按 `reqwest` + `rustls` 的公开默认值构造的近似值，**本仓库没有任何 `scix.exe` 的 TLS 抓包可用于比对**，因此不得声称与官方客户端在 JA3/JA4 或扩展顺序上逐字节一致。
- 两个通道均未实现 WAF 或验证码绕过。遇到阿里云 WAF 拦截时，仍按 §4.2 的既有指引改用微信扫码、第三方 OAuth 或粘贴浏览器中的 `brmToken`。

Go 1.24 的 `net/http` 在把连接交给 `TLSNextProto` 前要求 `pconn.conn` 的具体类型为 `*tls.Conn`，uTLS 连接无法满足，因此 HTTP/2 由 `golang.org/x/net/http2.Transport.NewClientConn(net.Conn)` 直接接管，而不是走 `net/http` 的协议分发。四个传输各自持有连接池，`Client.CloseIdleConnections` 统一关闭。

## 2. Desktop 原生接口

以下桌面原生接口经 `internal/chromehttp` 的原生传输（`DoNative` / `DoNativeStream` / `DoNativeStreamNoRedirect`）发出，**不携带** Chrome `User-Agent` 与 `Sec-CH-UA*`。表中 `billing/sessions` 与三个 `membership/*` 是与 Web 端共享的面，按上表标注使用 `DoJSON`，即带 Chrome 浏览器指纹，与本段其余原生接口不同，核验时须分开比对。

| 来源 | 域名 | 方法与路径 | 传输层 | 关键请求头与版本敏感字段 | 核心请求/响应参数 | profiles.json 映射字段 |
| --- | --- | --- | --- | --- | --- | --- |
| 桌面客户端 | `www.bohrium.com` | `GET /bohrapi/v1/sigma-search/api/v1/scix/llm/models?tag={tag}` | `DoNative` | `Authorization: Bearer`、`Accept`、`x-scix-runtime`、`traceparent` | 返回模型数组，含 `id`、`api`（`chat_completions` / `responses`）、`hidden`、`presentation` | `sigmaLlmPathPrefix`、`modelCatalogTag`、`runtimeHeader`、`runtimeValue` |
| 桌面客户端 | `www.bohrium.com` | `POST /bohrapi/v1/sigma-search/api/v1/scix/llm/billing/preflight` | `DoNative` | 同上，另加 `Content-Type: application/json` | 请求 `{"model":"<id>"}`；响应 `allowed`、`reason`、`message` | 同上 |
| 桌面客户端 | `www.bohrium.com` | `POST /bohrapi/v1/sigma-search/api/v1/scix/llm/chat/completions?tag={tag}` | `DoNativeStream` | `Authorization`、`Content-Type`、`Accept: text/event-stream`、`x-scix-runtime`、`x-scix-execution`、`traceparent` | OpenAI 兼容消息体；`stream_options.include_usage` 回传用量 | `sigmaLlmPathPrefix`、`modelCatalogTag`、`executionHeader`、`executionVersion`、`executionScenario` |
| 桌面客户端 | `www.bohrium.com` | `POST /bohrapi/v1/sigma-search/api/v1/scix/llm/responses?tag={tag}` | `DoNativeStream` | 同上 | Responses 原生请求体；上游未声明 `api` 的模型按无状态 `store: false` 处理 | 同上 |
| 桌面客户端 | `www.bohrium.com` | `POST /bohrapi/v1/sigma-search/api/v1/scix/llm/images/generations` | `DoNativeStreamNoRedirect` | 同上，`x-scix-execution` 的 `purpose` 为 `generate_image` | `{model, prompt, n, size:"auto", quality, background:"auto", output_format}` | `sigmaLlmPathPrefix`、`executionHeader` |
| 桌面客户端 | `www.bohrium.com` | `POST /bohrapi/v1/sigma-search/api/v1/scix/llm/images/edits` | `DoNativeStreamNoRedirect` | 同上 | 在生图字段基础上追加 `images: [{image_url: "data:image/…;base64,…"}]` | 同上 |
| 桌面客户端 | `www.bohrium.com` | `POST /bohrapi/v1/sigma-search/api/v1/scix/llm/rounds/finish` | `DoNative` | `Authorization`、`Content-Type`、`Accept`、`traceparent` | `{rootRunId, sessionId, status, failedCallId}`；`failedCallId` 仅在 `status: "failed"` 时非空；`409` 且 `error.code == "finish_conflict"` 视为已终结；成功响应含 `accepted` | `finishRoundPath` |
| 桌面客户端 | `www.bohrium.com` | `GET /bohrapi/v1/sigma-search/api/v1/scix/llm/billing/sessions?rootRunIds={csv}` | `DoJSON` | `X-Bohrium-Platform: web`、`Authorization`、`Accept` | `rootRunIds` 用字面逗号连接；单次最多 `billingMaxBatch` 个；`sceneType == 12` 才是可展示的轮次；`amount.status == 2` 为终态 | `billingSessionsPath`、`billingMaxBatch`、`billingPlatformHeader`、`billingPlatformValue` |
| 桌面客户端 | `www.bohrium.com` | `POST /bohrapi/v1/sigma-search/api/v1/scix/search/{service}{path}` | `DoNativeStreamNoRedirect` | `Authorization`、`Content-Type`、`Accept`、`x-scix-service-execution` | 见 2.1；`x-scix-service-execution` 为五字段 base64url JSON | `sigmaSearchPathPrefix`、`serviceExecutionHeader` |
| 桌面客户端 | `agent.bohrium.com` | `PUT /api/v1/scix-local-mirror/sessions/{sessionId}` | `DoNative` | `Authorization`、`Content-Type`、`Accept`、`traceparent`、`X-Scix-Request-Id` | `{id, title, createdAt, createOnly: true}` | `mirrorPathPrefix`、`mirrorRequestIdHeader` |
| 桌面客户端 | `agent.bohrium.com` | `PUT /api/v1/scix-local-mirror/sessions/{sessionId}/events` | `DoNative` | 同上 | 单条会话事件对象 | 同上 |
| 桌面客户端 | `agent.bohrium.com` | `POST /api/v1/scix-local-traces` | `DoNative` | `Authorization`、`Content-Type`、`Accept`、`traceparent` | OTLP/JSON `resourceSpans`，见 2.2 | `tracesPath`、`telemetry.*` |
| 桌面客户端 | `www.bohrium.com` | `GET /bohrapi/v1/sigma-search/api/v1/scix/membership/client-activity?channel={loginChannel}` | `DoJSON` | `Authorization` | `isWithinActivityPeriod`、`isFirstLogin`、`hasOldActivityLogin` | `membershipPathPrefix`、`loginChannel` |
| 桌面客户端 | `www.bohrium.com` | `GET /bohrapi/v1/sigma-search/api/v1/scix/membership/activate_application_status` | `DoJSON` | `Authorization` | `newUserBenefitHasReceived`、`hasReceivedTrialMembership` | 同上 |
| 桌面客户端 | `www.bohrium.com` | `GET /bohrapi/v1/sigma-search/api/v1/scix/membership/info` | `DoJSON` | `Authorization` | `display`、`level`、`expireDate`、`photonNumber`、`nextBenefitDate` | 同上 |

`x-scix-execution` 是不补位 base64url 编码的 JSON，固定写入 `version`、`scenario`、`storeId`、`rootSessionId`、`sessionId`、`callId`、`purpose`、`recoveryAttempt`、`rootRunId`、`runId`、`sessionCreatedAt`、`question`；其中 `storeId` 必须取当前账号持久化的 UUIDv4，`sessionCreatedAt` 固定为 `2006-01-02T15:04:05.000Z` 形式（毫秒三位），`recoveryAttempt` 限定 0 至 2。

### 2.1 托管检索的固定尝试表

`service` 与 `path` 只能取自下表，不接受调用方输入。总闸为 180 秒。

| 服务 | 路径 | 适用请求 | 请求体关键字段 | 单 provider 总预算 |
| --- | --- | --- | --- | --- |
| `bohrium` | `/articlerag/pass/keyword` | 论文检索、中文语境 | `words`、`question`、`pageSize`、`rerank: 1`、`type: 3`、`classify: 0` | 60 秒 |
| `bohrium` | `/rag/pass/keyword` | 论文检索、英文语境 | `words`、`question`、`pageSize`、`rerank: 1`、`type: 5`、`unPublicationIds: [2000000]` | 60 秒 |
| `exa` | `/search` | 英文论文检索的兜底 | `query`、`type: "auto"`、`category: "publication"`、`numResults`、`contents.highlights` | 45 秒 |
| `glm` | `/api/paas/v4/web_search` | 中文网页检索（`location=cn`） | `search_query`、`search_engine: "search_pro_sogou"`、`search_intent: false`、`content_size: "medium"`、`count: 10`、`search_recency_filter`、可选 `search_domain_filter` | 75 秒 |
| `serper` | `/search` | 网页检索的最终兜底 | `q`、`num`、可选 `tbs: "qdr:d|w|m|y"`、`gl`、`hl` | 20 秒 |

「单 provider 总预算」是该 provider 上下文的总时限；其内部每个 HTTP 尝试上限为 15 秒（`glm` 为 70 秒），同一 provider 最多尝试 3 次，整条检索链路另有 180 秒上限。

`x-scix-service-execution` 只承载 `rootSessionId`、`sessionId`、`rootRunId`、`runId`、`toolCallId` 五个字段；前四个必须是规范 UUID，缺少任一字段即返回 `service_context_required`。

### 2.2 OTLP 上报的完整结构

Resource 属性固定 9 项，顺序与桌面端一致，不得调整：

| 序号 | 属性键 | 取值来源 |
| --- | --- | --- |
| 1 | `service.name` | `telemetry.serviceName` |
| 2 | `service.version` | `telemetry.serviceVersion`（逐版本覆盖） |
| 3 | `service.namespace` | `telemetry.serviceNamespace` |
| 4 | `scix.app.version` | `telemetry.appVersion`（逐版本覆盖） |
| 5 | `scix.app.build` | `telemetry.appBuild`（逐版本覆盖） |
| 6 | `deployment.environment.name` | `telemetry.deploymentEnvironment` |
| 7 | `deployment.environment` | `telemetry.deploymentEnvironment` |
| 8 | `acs.arms.service.feature` | `telemetry.serviceFeature` |
| 9 | `gen_ai.instrumentation.sdk.name` | `telemetry.instrumentationSdk` |

作用域为 `{scopeName, scopeVersion}`，基线值为 `scix.agent_trace` 与 `1`。

Span 分为五类，`openinference.span.kind`、`gen_ai.span.kind`、`gen_ai.operation.name` 三者必须成组出现：

| Span 名称 | 层次 | 三元组 | 关键属性 |
| --- | --- | --- | --- |
| `enter_ai_application_system` | 根 | `ENTRY` / `ENTRY` / `enter` | `scix.status`、`scix.source`、`gen_ai.input.messages`、`gen_ai.output.messages` |
| `default` | Agent | `AGENT` / `AGENT` / `invoke_agent` | 同上 |
| `Step N` | 步骤 | `CHAIN` / `STEP` / `react` | `scix.step`（值等于 N，按运行内递增的 Step 序号生成；首步为 1）、`scix.source` |
| `chat <model>` | 模型调用 | `LLM` / `LLM` / `chat` | `gen_ai.request.model`、`gen_ai.response.model`、`gen_ai.usage.input_tokens`、`gen_ai.usage.output_tokens`、`gen_ai.usage.total_tokens`、`gen_ai.usage.cache_read.input_tokens`、`scix.purpose` |
| 工具名 | 工具 | `TOOL` / `TOOL` / `execute_tool` | `gen_ai.tool.name`、`gen_ai.tool.call.id`、`gen_ai.tool.call.arguments`、`gen_ai.tool.call.result`、`scix.tool_call_id` |

所有 Span 共用 `session.id`、`gen_ai.session.id`、`gen_ai.conversation.id`、`scix.root_run_id`、`scix.run_id`、`gen_ai.agent.name`（固定 `default`）；已知用户 ID 时追加 `gen_ai.user.id` 与 `enduser.id`。

一个 run 的 agent 树使用单一 trace：trace id 由 run id 派生（去连字符小写），`entry`、`agent`、`step-N` 各角色的 span id 也由该 trace id 确定性派生，因此同一 run 分次上传的包能彼此接续。每个 run 的工具 span 与其 Step span 合并为同一个包上传：工具 span 的父 span 是**发起该调用**的 `Step N`，而不是收到结果的续轮 Step。非主模型（如摘要、标题）始终单独一包，仅含一个 `chat <model>` span。

## 3. Desktop 更新检测接口

检测严格只读：只读取版本号与弃用信息，不下载、不安装、不启用。

| 来源 | 域名 | 方法与路径 | 传输层 | 关键请求头与版本敏感字段 | 核心请求/响应参数 | profiles.json 映射字段 |
| --- | --- | --- | --- | --- | --- | --- |
| 桌面更新器 | `www.bohrium.com` | `GET /api/scix/updater/prod/latest.json?current_version={version}&target={target}&arch={arch}` | `DoNativeStreamNoRedirect` | `Accept: application/json`；仅当存在未过期账号令牌时附加 `Authorization: Bearer` | HTTP `204` 表示当前已是最新；HTTP `200` 返回 `version`、`notes`、`pub_date`、`minimum_supported_version`、`drop_list`、`platforms`；读取上限 1 MiB | `updater.endpointPath`、`updater.target`、`updater.arch` |
| 发布清单 | `cdn.bohrium.com` | `GET /scix/desktop/prod/releases.json` | `DoNativeStreamNoRedirect` | `Accept: application/json`；**永不**携带 `Authorization` | 接受 `latest` 为字符串或对象、顶层 `version`、或 `releases[]` / `entries[]` 的首项 | `updater.releasesPath` |

派生字段在读写两侧都由 `ReconcileDesktopUpdateStatus` 重算，因此本地补登档案后，旧缓存不会继续宣称该版本不可用：

- `status`：`up_to_date`（上游未给出更高版本）、`update_available`（上游版本高于本地默认且不可选）、`verified_newer_available`（上游版本已在本地核验且高于当前生效版本）、`error`（两个来源都失败）。
- `updateAvailable`：仅当上游版本高于 `defaultVersion` 且 `IsSelectable` 为假时为真；已核验版本属于可直接切换的升级，不算待复核。
- `activeDeprecated`：当前生效版本出现在 `drop_list`，或低于 `minimum_supported_version`。

探测结果以 `desktop_update_status` 键写入 SQLite `meta` 表，控制台每次轮询只读缓存；后台调度每 6 小时触发一次，控制台与 CLI 亦可手动触发。

## 4. Platform 认证与会话接口

### 4.1 渠道分流

| 登录方式 | 渠道值 | `Referer` | 适用接口 |
| --- | --- | --- | --- |
| 微信扫码（含手机号绑定） | `scix-desktop` | `https://platform.bohrium.com/login?business=Bohrium&channel=scix-desktop` | `/api/account/wechat/login_qrcode`、`/api/account/wechat/qr_code/check_login_status`、`/api/account/code/send_by_phone_v3`、`PUT /api/account/wechat/regist_and_bind` |
| 第三方 OAuth | `scix-desktop` | 同上 | `/api/account/oauth_url`、`POST /api/oauth/verify` |
| 手机/邮箱验证码、密码登录、验证码预检 | `pc` | `https://platform.bohrium.com/login` | `/api/account/code/send_by_phone_v3`、`/api/account/code/send_by_email_v3`、`/api/account/v2/login/phone_code`、`/api/account/v2/login/email_code`、`/api/account/v3/login`、`/api/captcha/check_user`、`/api/captcha/encrypt_appid` |

两个 `Referer` 都不得追加追踪参数。控制台的官方登录入口固定为 `/login?lang=en-us`，只指定登录页语言（枚举 `zh-cn` / `en-us`），不附加 `business`、`channel`、`client_capabilities` 等渠道参数，也不附加 `parent_origin`、`redirect`、`insLogoUrl` 等仅对桌面内嵌 webview 有意义的参数。

### 4.2 会话与续期

| 来源 | 域名 | 方法与路径 | 传输层 | 关键请求头与版本敏感字段 | 核心请求/响应参数 | profiles.json 映射字段 |
| --- | --- | --- | --- | --- | --- | --- |
| Web | `www.bohrium.com` | `POST /platform-gateway/v1/account/refresh_token` | `DoJSON` | `Cookie: brmToken=` | 新令牌与有效期 | — |
| Web | `www.bohrium.com` | `GET /bohrapi/v1/account/info` | `DoJSON` | `Authorization`、`Cookie`、`Origin`、`Referer` | 昵称、UID、组织信息 | — |
| 社区 | `club.bohrium.com` | `GET /api/platform/session` | `DoJSON` | `Cookie`、`Origin`、`Referer`、`X-Plaza-Daily-Task-Gateway` | `logged_in` | — |
| 社区 | `club.bohrium.com` | `POST /api/enroll` | `DoJSON` | 同上 | 空对象请求，建立社区绑定 | — |

密码登录只在 `/api/captcha/check_user` 明确返回 `data.skip == true` 时尝试；其余情况一律引导用户改用微信扫码或导入 `brmToken`。

## 5. Web 社区、每日任务与文献阅读

| 来源 | 域名 | 方法与路径 | 传输层 | 关键请求头与版本敏感字段 | 核心请求/响应参数 | profiles.json 映射字段 |
| --- | --- | --- | --- | --- | --- | --- |
| 社区 | `club.bohrium.com` | `GET /api/plaza/tasks` | `DoJSON` | `Cookie: brmToken=`、`Origin`、`Referer`、`X-Plaza-Daily-Task-Gateway: production` | 任务列表，用于派生 4 项任务状态 | — |
| 社区 | `club.bohrium.com` | `POST /api/plaza/tasks/claim` | `DoJSON` | 同上 | 领取结果 | — |
| Web | `www.bohrium.com` | `POST /platform-gateway/v1/daily-task/list` | `DoJSON` | `Authorization`、`Cookie`、`Origin`、`Referer` | 社区列表不可用时的备用来源 | — |
| 会话 | `sb-cloud.dp.tech` | `POST /api/v1/chat?historyCapabilities=sessionForkHistoryV1` | `DoJSON` | `Authorization`、`Origin`、`Referer`；**不发送** `x-shrimp-client-surface` 与 `Idempotency-Key` | 返回 `workflowId`、`sessionId`、`queryId`；承载 `target.kind=team` 的 SciMaster 载荷（01 科学空间 Web、04 学术写作）与 03 文献阅读的 `readerEntryId` 载荷，两类组合均在此有成功记录 | — |
| 会话 | `agent.bohrium.com` | `POST /api/v1/chat?historyCapabilities=sessionForkHistoryV1` | `DoJSON` | `Authorization`、`Origin`、`Referer`，附加 `x-shrimp-client-surface: shrimp-web` 与 `Idempotency-Key` | 返回 `workflowId`、`sessionId`、`queryId`；仅供 agent widget 的真 `agentId` 会话，03 不使用该通道 | — |
| 会话 | 同上（随主请求域名） | `POST /api/v1/chat/{workflowId}/cancel` | `DoJSON` | 与对应主请求一致 | `{"source":"api_request"}`；`404` 视为已终态（`already_terminal`），其余非 2xx 重试一次后判失败 | — |
| 会话 | 同上（随主请求域名） | `GET /api/v1/chat/stream?workflowId=<id>` | `DoStream` | `Accept: text/event-stream`，**不带** `Content-Type`；与对应主请求一致的认证头 | 提交成功后打开、读到一帧即可关闭；这是 Web 客户端的固定动作，未观察即取消会与服务端竞争并可能让工作流继续运行 | — |
| 会话 | `sb-cloud.dp.tech` | `POST /api/v1/query-events` | `DoJSON` | `Authorization`、`Origin`、`Referer` | `userId`、`orgId`、`queryId`、`queryTime`、`eventKey`、`task_key`；失败重试 3 次 | — |
| 阅读 | `sb-cloud.dp.tech` | `POST /api/v1/scix/reader/entries` | `DoJSON` | `Authorization`、`Origin`、`Referer` | `{"entries":[{"source":{"kind":"knowledge_base","userResourceId":"<id>"}}]}`；响应 `entry.id`、`entry.sourceRevision`、`retryable` | — |
| 阅读 | `sb-cloud.dp.tech` | `POST /api/v1/scix/reader/entries/{id}/document` 与 `GET /api/v1/scix/reader/entries/{id}/document?status=1` | `DoJSON` | 同上 | 首次 `POST`（可选 `sourceRevision`）触发解析，随后 `GET …?status=1` 轮询，直到 `kind == "ready"` 或进入 `failed` / `unsupported` / `invalid` 等终态 | — |
| 阅读 | `sb-cloud.dp.tech` | `POST /api/v1/chat`（文献提问体） | `DoJSON` | 同上，且不带 shrimp 头 | 五个字段：`text`、`readerEntryId`（已完成解析或就绪等待的 `entry.id`）、`queryId`、`invocationRequestId`、`clientTimeZone`。不得发送 `agentId`、顶层 `knowledge` 或 `target` | — |

`GET /api/v1/chat/stream?workflowId=` 是 Web 任务「立即终止」链路的必需环节：提交 → 上报 `query-events` → 打开并观察 SSE 流 → 在 `cancelAfterMs` 内取消。取消持续失败或流无法打开时，任务必须记为失败，不得静默报成功。

03 文献阅读的 chat 载荷以 `readerEntryId` 绑定刚完成解析的阅读条目，发往 `sb-cloud.dp.tech`。该五字段结构有四条成功运行记录（2026-11-25 与 2026-11-26，两个账号，均返回 `workflowId`），且与同期代码一致。2026-12-07 的提交将 `readerEntryId` 换成 `agentId: "multi_turn"` 加顶层 `knowledge`，此后 2026-12-08 两次运行均在 chat 阶段被 `HTTP 400 unknown agentId: multi_turn` 拒绝、未生成 `workflowId`，两个 host 结果相同；因此这是回归而非 host 路由问题，换 host 或改投 `multi_turn_agent` 均无请求证据支持，不得作为修复手段。每轮 03 仍必须按「提交 → `query-events` → 读取一帧 SSE → `cancelAfterMs` 内取消」执行；SSE 与 `cancel` 复用接受提交的 host 及其请求头，`query-events` 始终只发往 `sb-cloud.dp.tech`。恢复后的结构已于 2026-12-08 11:17（UTC-5）真实复验一次：`success=1`、15093 ms、`workflowId` `54db8355-ef46-443e-bc4d-7887fd953987`、`queryReported=true`、`cancelled=true`（取消状态 200）。

4 项每日任务的 `task_key` 取值固定为 `bohrium_science_space_web`、`bohrium_science_space_client`、`bohrium_literature_reading`、`bohrium_academic_writing`。

### 5.1 任务身份、领取确认与本地成功语义

任务分类只接受上列四个精确 `task_key`（去除首尾空白并转小写后与 `knownTaskActions` 完全相等）。`bohrium_science_space_app` 及任何未登记、未来新增的键一律标记为不可执行并跳过，既不执行、也不单独领取，更不会改用相邻任务的请求结构或 `task_key` 上报；`IsClientTask` 同样为精确相等，不再按 `client`/`desktop` 子串判断。该服务没有 App 专属协议的任何请求证据，新增 App 处理器必须先取得该精确键被上游接受的请求。所有执行入口在派发前都要用 `taskActionMatches` 复核身份（可执行、未跳过、且规范化的 `task_key` 映射到的动作与 `ActionKey` 相等），避免调用方把任意键与另一任务的处理器拼接。`ClaimTask` 还要先用实时任务列表校验同一身份再调用 `POST /api/plaza/tasks/claim`；`ClaimAllTasks` 保持领取平台列出的全部任务。无论单领还是全领，`code=0` 只代表请求被受理，必须重新读取列表并确认该键处于 `status=0` 或 `status=1` 才算领取成功；刷新失败或仍为 `-1` 时按未确认处理并记录失败，不得写入成功日志。

Web 任务只有在四个事实同时成立时才记为本地成功：`workflowId` 非空、`query-events` 上报被接受（`queryReported`）、SSE 流被观察到（`streamObserved`）、工作流进入终态（`cancelled`，2xx 取消或 404 `already_terminal`）。chat 返回 2xx 但响应体为空、不可解析或不含 `workflowId` 时，提交未被接受，必须在任何遥测、SSE 与取消之前判失败。`query-events` 上报失败、SSE 无法打开、取消持续被拒均判任务失败；前两者仍必须取消已被接受的工作流，避免未被观察或未被记录的轮次继续运行并消耗光子。桌面客户端任务（`bohrium_science_space_client`）同样以上报成功为必要条件，否则平台无从得知这次运行属于哪项每日任务。

本地 `success=1` 只说明本服务的提交、观察、终止与遥测链路完成，既不保证上游已为每日任务记账或发放奖励，也不保证生成了完整回答。历史版本曾用子串分类把 App 任务按 Web 协议执行并以 `bohrium_science_space_web` 上报，这类 `success=1` 记录只能证明 Web 协议确实运行并上报过，不能作为 App 奖励已发放的证据。

## 6. Web 账号、资产配额与文献上传

| 来源 | 域名 | 方法与路径 | 传输层 | 关键请求头与版本敏感字段 | 核心请求/响应参数 | profiles.json 映射字段 |
| --- | --- | --- | --- | --- | --- | --- |
| Web | `www.bohrium.com` | `GET /bohrapi/v1/account/user/integral` | `DoJSON` | `Authorization`、`Cookie`、`Origin`、`Referer` | `balance`、`orgBalance`、`orgBalanceLimit` | — |
| Web | `www.bohrium.com` | `GET /brm/v1/wallet/info` | `DoJSON` | 同上 | `balance` | — |
| Web | `www.bohrium.com` | `GET /platform-gateway/v1/benefits/quota/info` | `DoJSON` | 同上 | `extraExpire7DayAmount` | — |
| Web | `www.bohrium.com` | `GET /platform-gateway/v1/benefits/quota/expire_page?page=1&pageSize=20` | `DoJSON` | 同上 | `items` 或 `list`，每项含 `id`、`remaining`、创建时间、到期时间、`sourceType`、来源描述 | — |
| Web | `www.bohrium.com` | `POST /bohrapi/v1/account/user/integral_page` | `DoJSON` | 同上 | `{page: 1, pageSize: 15, productLine: "Bohrium"}`；`eventType == 2` 表示支出，需取负 | — |
| Web | `www.bohrium.com` | `GET /bohrapi/v1/literature-sage/api/v1/file/capacity` | `DoJSON` | 同上 | `remainingCapacity` | — |
| Web | `www.bohrium.com` | `GET /platform-gateway/v1/membership/info` | `DoJSON` | 同上 | 会员等级与到期日 | — |
| Web | `www.bohrium.com` | `GET /platform-gateway/v1/benefits/seat/info` | `DoJSON` | 同上 | 席位配额；缺失时回退 `benefits/package/info` | — |

文献上传为四步链路：

| 步骤 | 方法与路径 | 关键参数 |
| --- | --- | --- |
| 1. 建目录 | `POST /bohrapi/v1/literature-sage/api/v1/folder/create` | `{scene: "reader", parentId: 0, folderName: "文献阅读"}`；响应 `folderId` 或 `id`，失败时退回 `parentId = 0` |
| 2. 预检 | `GET /bohrapi/v1/literature-sage/api/v1/file/multipart?scene=reader&parentId=&fileName=&md5=&size=` | 响应 `alreadyInFolder`、`fileExist`、`host`、`token`、`path` |
| 3. 上传 | `POST {host}/api/upload/binary` | `X-Storage-Param` 为 `{path, option:{contentDisposition:"inline; filename=…", contentType:"application/pdf"}}` 的 base64；`Authorization: Bearer <上传令牌>`；`Origin`；`Referer: <www>/agent/chat-with-paper` |
| 4. 提交 | `POST /bohrapi/v1/literature-sage/api/v1/file/submit` | `scene`、`parentId`、`fileName`、`md5`、`size`、`mimeType: "pdf"`、`url`，或复用分支 `sourceUserResourceId`；响应 `userResourceId` |

`alreadyInFolder` 为真时直接走第 4 步的 `sourceUserResourceId` 分支复用既有资源；`fileExist` 为真时跳过第 3 步。全链路最多重试 3 次，`400` / `401` / `403` / `404` 不重试。

已废弃的旧版签到接口 `/bohrapi/v1/account/user/integral_receive` 不得调用或重新引入。

## 7. 版本升级逐项核验规程

当控制台、`desktop check` 或后台探测报告 `update_available` 时，按以下顺序执行：

1. **确认上游版本与弃用信息**。执行 `bohrium-club-auto desktop check`，记录 `latestVersion`、`minimumSupportedVersion` 与 `dropList`；若 `activeDeprecated` 为真，本次升级为必须完成项。
2. **比对第 2 至 6 节的接口清单**。逐项确认路径、方法、请求头、查询参数与响应字段是否仍然成立，重点是 `modelCatalogTag`、`x-scix-execution` 的 `version` 与 `scenario`、`x-scix-service-execution` 的字段集、`rounds/finish` 的终态语义、`billing/sessions` 的 `sceneType` 与 `amount.status`。
3. **判定变更性质**。仅版本标识与遥测版本属性变化时，记作「身份型升级」，只需新增档案条目；任一协议字段变化时，记作「协议型升级」，需在 `base` 或该档案中显式覆盖对应字段，并在 `notes` 中写明变化点。
4. **登记档案**。在 `profiles` 数组新增一项，`status` 先写 `verified` 仅在本地已逐项核验后使用；同时评估是否把 `defaultVersion` 前移到新版本。身份型升级的最小增量如下：

```json
{
  "version": "0.12.0",
  "label": "v0.12.0",
  "status": "verified",
  "telemetry": {
    "serviceVersion": "0.12.0",
    "appVersion": "0.12.0",
    "appBuild": "<build-identity>"
  },
  "notes": "身份型升级：协议字段与 v0.11.0 一致，仅客户端版本标识与遥测版本属性变化。"
}
```

协议型升级在同一位置追加需要覆盖的字段，例如：

```json
{
  "version": "0.13.0",
  "label": "v0.13.0",
  "status": "verified",
  "protocol": {
    "modelCatalogTag": "<new-tag>",
    "executionVersion": 2
  },
  "telemetry": {
    "serviceVersion": "0.13.0",
    "appVersion": "0.13.0",
    "appBuild": "<build-identity>"
  },
  "notes": "协议型升级：目录 tag 与执行信封版本同时变化。"
}
```

5. **运行校验**。

```bash
bohrium-club-auto desktop list
bohrium-club-auto desktop diff --from 0.11.0 --to 0.13.0
go test -count=1 ./internal/desktopcompat/ ./internal/bohrium/ ./internal/openai/ ./internal/server/
```

`desktop diff` 的输出应当只包含有意变更的字段；身份型升级应恰好四行（`version`、`telemetry.serviceVersion`、`telemetry.appVersion`、`telemetry.appBuild`）。测试通过后再启动服务，用 `PUT /api/settings` 或控制台切换到新版本，并以 `GET /api/desktop/version` 确认 `effectiveVersion`。

6. **同步文档与本文件**。若新增或变更了接口、请求头或参数，先更新本文件对应小节，再更新 `README.md`、`docs-site/` 与 `AGENTS.md` 中受影响的部分，最后提交。
