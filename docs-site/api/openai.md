# OpenAI 兼容网关（多账号混合池 · Chat Completions & Responses API）

`bohrium-club-auto` 内置一套多账号混合路由 OpenAI 兼容网关，向外暴露标准的 `/v1/models`、`/v1/user/balance`、`/v1/chat/completions`、`/v1/responses`、`/v1/images/generations`、`/v1/images/edits`，以及 DeepSeek 工具格式的 `/v1/tools/search` 和 `/v1/tools/fetch`。

## 多账号路由池与余额加权粘性绑定（SQLite）

- **严格手动入池（默认不入池）**：所有新登录的账号（包括从旧版 `data/state.json` 自动迁移的历史账号）均默认 `poolEnabled = false`，**不会**自动参与 OpenAI 路由。必须在 Web 控制台「OpenAI 路由池」的双列面板中手动将账号拖入右侧「已入池」，该账号才会承载模型调用流量。若路由池为空，模型列表与生成端点将返回 HTTP `503`（`error.code = "empty_pool"`）；`/v1/user/balance` 按当前 Key 的限额类型回报余额，不读取池内账号明细：Token 限额以 `TOKEN` 计，其余 Key 默认以 `PHOTON` 计，设置 `gateway.balanceCurrency: "CNY"` 后以人民币展示（默认 100 光子 = 1 元）；完全未设限额时余额取自路由池。
- **余额加权概率选路**：新会话到来时，路由器仅从已入池且健康（未过期、未处于 402/401 冷却期）的账号中按有效余额 $B_i = \max(0, \text{photon\_balance}_i + \text{org\_balance}_i)$ 进行线性加权随机采样（$P_i = B_i / \sum_j B_j$）——余额越高的账号被绑定到新会话的概率越大。
- **SQLite 7 天硬上限粘性绑定**：对目录中可见的主对话模型（非 `hidden`、非 `presentation.visible: false`、且不属于 `session_purposes` / `image_describe`），选中账号后网关将 `session_hash → (account_id, scix_session_id, expires_at)` 写入 `data/bohrium.db` 的 `session_bindings` 表，同一对话后续轮次复用同一账号与独立 `storeId`/`sessionId`。每条绑定最长缓存 **7 天**（硬上限 `created_at + 7d`，不滑动续期），到期自动失效并由后台每小时物理清理；亦可在控制台实时查看与手动解绑。辅助与隐藏模型（如 `summary`、`title`、`vision`、`standard`、`advanced`）按池内余额权重临时选号（`X-Bohrium-Routing-Mode: ephemeral`），不读写 `session_bindings`，也不影响已有主会话的粘性绑定。
- **首字节前无感故障转移与重绑**：若某会话已绑定的账号被移出池、发生 401 Token 失效或 402 光子不足，只要尚未向客户端写出首个响应字节，网关会自动将异常账号标记为过期/余额不足（30 分钟冷却），按剩余健康池账号余额权重重新采样、更新 SQLite 绑定关系并透明重试，响应头 `X-Bohrium-Routing-Mode` 会体现 `new_bind` / `bound` / `rebound`。

## 上游协议保真机制

网关向 Bohrium Sigma LLM 上游 (`https://www.bohrium.com/bohrapi/v1/sigma-search/api/v1/scix/llm`) 发起请求时，完整保留客户端原生交互与字段：

- **动态模型目录与逐模型启用控制**：调用 `GET /models?tag=shrimp-brain-v2` 实时获取当前账号可用模型（如 `dspro-high`、`dsflash-high`、`kimi-k3`、`kimi-k3.1-pro`、`standard`、`advanced`、`vision`、`title`、`summary`），并缓存 5 分钟。其中 `standard`/`advanced` 与官方客户端一致默认标记为 `hidden` 并禁用，`vision`/`title`/`summary` 等内部辅助模型保留在目录中并默认启用；可在 Web 控制台「Bohrium SciX 模型目录」通过复选框随时启用/禁用任意模型（禁用模型不会出现在 `/v1/models`，通过 `/v1/*` 调用将返回 `403 model_disabled`）。
- **独立桌面传输层（无浏览器头泄漏）**：对 `/scix/llm/*` 使用独立于 Web 签到的原生 HTTP 传输层——不注入 Chrome `User-Agent` / `Sec-CH-UA*` / `Accept-Language`，也不泄漏 Go 默认 UA，仅携带 `scix.exe` 白名单请求头及 `x-scix-runtime: scix_local`。
- **桌面执行上下文头与会话粘性**：自动生成或透传补全 unpadded base64url 编码的 `x-scix-execution` 请求头（包含 `version: 1`、`scenario: "local_agent"`、持久化 `storeId`、按会话保持稳定的 `rootSessionId`/`sessionId`/`sessionCreatedAt`、按用户轮次新建并在工具续跑时复用的 `rootRunId`/`runId` 与 `toolCallId`、`purpose`、`recoveryAttempt`、`question`），以及 W3C `traceparent`。对于由网关管理轮次的调用，同一会话只保留一个待续接槽位：插入的无关请求不会夺走该槽位；续接调用 ID 不匹配时，或槽位中的工具调用超过 **2 小时**未续接时，请求会以新轮次继续转发，超期轮次由后台结算。槽位占用期间产生工具调用的其它轮次会自行结算。调用方显式提供有效执行身份时，仍按该调用方的会话与轮次语义处理。
- **两层额度预检与兜底**：默认开启用户轮次准入预检 `POST /billing/preflight`（仅带 `Authorization`、`traceparent` 与 `x-scix-runtime`，与后续 LLM 请求共享同一 `traceparent`）。准入粒度是**轮次**而非单个请求：响应当轮工具批次的续接调用——工具结果位于末位、被其它消息包裹，或经由 `previous_response_id` 链接续——都会归入原轮次并不再重复预检，只有新的用户轮次才重新准入；仅“在历史里提到过”某工具调用不算续接，因此用户放弃某个工具批次后提出的新问题仍会正常准入，不会让该会话长期失去准入。用量日志的计费预检策略列区分 `preflight` / `turn_skip`（同轮跳过，历史记录为 `tool_skip`）/ `disabled`。若预检拒绝或运行中上游返回光子不足（`insufficient_balance` / `BILLING_PHOTON_NOT_ENOUGH`），统一返回 HTTP `402` 与 `insufficient_quota` / `insufficient_balance` 错误信封。可通过控制台或 `BOHRIUM_GATEWAY_PREFLIGHT=false` 关闭前置预检。需要说明的是，本网关的准入频率与桌面客户端一致，但**失败语义更严格**：客户端对预检超时/异常一律放行，本网关对预检不可用返回 `502`、对 401 触发换号。
- **Chat/Responses 上游始终 SSE 流式拉取**：对于 Chat Completions 与 Responses，无论外部调用方传 `stream: true` 还是 `stream: false`，网关对 Bohrium 上游均以 `stream: true`（Chat 模式附带 `stream_options: { include_usage: true }`）发起请求；当调用方要求非流式时，由网关在本地实时聚合 SSE 帧为完整 JSON 响应返回。
- **耗时拆分与 `499` 归因**：用量日志除首字与总耗时外，另记录三段——`routerMs`（网关自身前置开销：解码、路由、准入预检、负载组装，**不含调用方上传请求体**）、`upstreamWaitMs`（各次尝试到上游响应头到达为止的等待之和，`0` 表示上游从未响应）、`firstByteMs`（网关首次向调用方写出字节，`0` 表示一个字节都没发出）。`delayCause` 由这些标记推导，且一律按**阶段长度**而非累计时刻比较：`upstream_slow`（上游未响应，或上游等待占优）、`upstream_body_slow`（上游已返回响应头但正文从未产生内容）、`client_abort`（调用方收到内容后中断）、`gateway_slow`（网关前置耗时占优）、`client_upload_slow`（调用方上传请求体占优）、`generation_slow`（响应头到达后的生成阶段占优，属正常长耗时）。耗时不足 1 秒且未失败的请求不给出归因。因此 `499` 不再只能读作“故障”：`upstream_slow`、`upstream_body_slow`、`client_abort` 与 `client_upload_slow` 分别把时间指向上游、上游或调用方，只有 `gateway_slow` 指向网关本身。故障转移时，网关阶段始终以**首次**上游调用为界，且各次尝试的等待时间累加，因此一次很慢的首轮失败不会被后一轮快速响应掩盖成网关慢。`delayCause` 描述“谁造成了延迟”，与 `error_origin`（“谁造成了失败”）正交，二者可以合法地不同：调用方中断一个上游很慢的请求，正是 `error_origin = client` 与 `delayCause = upstream_slow` 并存的正当情形。
- **取消轮次仍据上游账本结算**：上游对取消轮次可能按已产生用量计费，也可能确认零价（`calls` 为空且 `amount.totalAmount` 为 0）。两者都属已知结论，必须区分于“未取得账单”：轮询在到达放弃截止时，会按账号批量对该批 run 再查一次 `billing/sessions`，凡该轮已结算（`orderState` 不为 `creating`、`amount.status == 2`、`totalAmount >= 0`，且实际金额与总额一致）即写入 `settled` 与真实金额（含 0）。只有以下情形才退回 `unknown`：该批查询失败、查询被取消、轮次不属 `sceneType == 12`、上游尚未定稿，或该 run 根本不在返回结果中。这样取消请求不会把上游已确认的零价误报成缺失账单，也不会掩盖真实扣费；过期行在同一轮询周期内合并为每账号一次查询，失败也只记一条日志而不是逐行重试。
- **CDN / 反代长耗时保活与 `499` 断连识别**：若 Bohrium 上游在大上下文 Prefill 阶段超过 **8 秒**仍未下发响应头，网关会提前向客户端提交 `HTTP 200` 与首个保活帧，并在此后及响应聚合/流式等待期间每 **10 秒**发送标准 SSE `: keepalive` 注释（流式）或前置空白符（非流式 JSON，符合 JSON 规范），帮助请求稳定穿透 Cloudflare（100s）、Nginx/OpenResty（60s）或客户端 30s 首字节超时（8 秒内快速返回的 401/402/400 错误仍完整保留原始状态码与首字节前故障转移）；若客户端或 CDN 提前断开连接，用量日志准确记为 HTTP `499`（与上游 `502` 严格区分）。
- **同步服务接口同样保活**：生图、图片编辑、网页搜索与网页抓取都要等上游算完才产生第一个字节，因此与 Chat/Responses 使用同一套保活机制：等待响应头期间、以及返回 `2xx` 后等待响应体期间，任一阶段超过 **8 秒**没有进展都会提交 `HTTP 200` 与一个前置空白符，此后每 **10 秒**续写空白符，最终仍以一个合法 JSON 文档结束。为了让调用方与中间层都不至于长时间收不到字节而掐断连接，这是必要的；但它把状态行提前固定下来，因此有以下取舍：

  - **晚于保活门槛才到达的拒绝**状态码已写成 `200`，失败只能由响应体中的 `error` 信封表达（含 `origin`／`stage`／`code`／`upstream_status`／`request_id`）。**调用方必须先检查 `error` 字段再读 `data`／`results`**：生图与图片编辑的 `200` 错误体不含 `data`，搜索与抓取的 `200` 错误体不含 `results`，按成功解析会得到空结果而不是报错。
  - 这类响应无法补写 `X-Bohrium-Error-Origin/-Stage/-Code`、`X-Upstream-Request-Id`、`X-Service-Call-Id` 与 `Retry-After`；慢请求即使最终成功也拿不到后四个上游标识与退避头，因此需要 `Retry-After` 的调用方应把自身读取超时控制在保活门槛之内。
  - **保活门槛之内**返回的拒绝仍保留分类后的状态码（`4xx`／`5xx`，由 `classifyUpstreamError` 映射，不是原样透传上游状态），并保留对 `401` 与 `insufficient_balance` 的首字节前故障转移。
  - 用量日志记录的是分类后的真实状态（例如上游 `401` 记为 `401`／`account_expired`），与该次调用实际写出的 `200` 可能不一致；需要区分时看日志行即可。

  保活只能保证「连接上一直有字节流动」，不能延长调用方的总体超时：若客户端或中间层设的是从发起到收完的总时长上限，保活不会让它放宽，仍应按 180 秒／300 秒设计。
- **SciMaster 系统提示词与会话生命周期隔离（默认开启）**：仅对目录中可见的主对话模型（`!hidden`、`presentation.visible` 不为 `false`，且不在 `session_purposes` / `image_describe` 中）自动前置 Bohrium 桌面客户端原生 `SciMaster` 系统提示词（调用方已自带 `You are SciMaster` 前缀时不重复注入），并执行首轮标题生成、只读会话镜像与 Agent 多段轨迹上报。对于辅助与客户端隐藏模型（`summary`、`title`、`vision`、`standard`、`advanced` 等），网关跳过 SciMaster 提示词注入、跳过 7 天 `session_bindings` 绑定、跳过首轮标题生成与云端会话镜像，仅保留独立轮次结算（`rounds/finish`）并按单次 `LLM` 模型调用上报 OTLP 轨迹。可在 Web 控制台「03 OpenAI 网关」或通过 `BOHRIUM_GATEWAY_SCIMASTER_PROMPT=false` 一键关闭提示词注入以纯透传原始 Prompt。
- **原生兼容性规范化**：遵循客户端 `chat_completions` / `responses` 兼容规则（Chat 模式将 `developer` 规范化为 `system`、合并 `max_completion_tokens` 到 `max_tokens`、剥离 `store`；Responses 模式将系统提示词放进 `input[0]` 并附带 `prompt_cache_key` 与 `store: false`；函数工具默认补齐 `strict: false`；自动将推理强度 `reasoning_effort` 映射至目标模型支持的档位并过滤上游 `: heartbeat` 心跳注释）。

## 错误来源、错误码与失败取证

每个 `/v1/*` 错误响应都在标准 OpenAI 信封内标注失败发生的环节，调用方无需登录控制台即可判断应当修改请求、调整网关配置还是等待上游恢复。

- **响应信封**：`error` 对象在 `message`、`type`、`code` 之外新增 `origin`、`stage`、`request_id`、`upstream_status` 四个字段（`upstream_status` 仅在上游确有状态码时出现，否则整个字段省略）；`message` 以 `[client]`、`[club-auto]`、`[upstream]` 前缀开头，即使只被复制到工单或截图也不会丢失来源。
  ```json
  {
    "error": {
      "message": "[club-auto] model \"dspro-high\" does not support image inputs; use a vision-capable model (param: messages[0].content[1])",
      "type": "invalid_request_error",
      "param": "messages[0].content[1]",
      "code": "unsupported_input_modality",
      "origin": "club-auto",
      "stage": "validate",
      "request_id": "req_9f2c7a1b4e60"
    }
  }
  ```
- **`origin`（谁的问题）**：`client` 表示调用方请求本身不符合要求（无效或过期 Key、限流、额度耗尽、JSON 非法、超出体积、Key 白名单不含该模型、主动断连）；`club-auto` 表示网关本地判断或本地故障（能力校验、参数不支持、协议转换、路由池为空、模型被管理员关闭、本地存储、未预期缺陷）；`upstream` 表示上游服务或到上游的链路（模型目录、计费预检、DNS/TLS/连接、上游非 2xx、流中断）。
- **`stage`（哪一步）**：`ingress`｜`decode`｜`admission`｜`model`｜`validate`｜`translate`｜`catalog`｜`preflight`｜`transport`｜`upstream_response`｜`stream`｜`storage`｜`internal`，与上表一一对应，便于按环节定位。
- **响应头**：所有响应携带 `X-Request-Id`（本站请求 ID，与用量记录行 ID 一致，且始终指向最终尝试那一行）；未提交响应体的错误额外携带 `X-Bohrium-Error-Origin`、`X-Bohrium-Error-Stage`、`X-Bohrium-Error-Code`——流式响应已开始后发生的错误无法再补写响应头，只能通过流内的错误帧与 `error.request_id` 关联；上游返回的请求 ID 经白名单过滤后通过 `X-Upstream-Request-Id` 单独透传（上游拒绝时同样透传），不覆盖本站 ID。
- **未知端点与错误方法**：`/v1/*` 下的未知路径返回 `404`（`code = "unsupported_endpoint"`），不支持的方法返回 `405`（`code = "method_not_allowed"`），两者同样是标准错误信封并带来源标注。
- **与旧版的错误码差异**：上游 `429` 记为 `upstream_rate_limited`（原为 `rate_limit_exceeded`，该码现在专指调用方限流），上游 `413` 记为 `upstream_payload_too_large`；上游 `422` 仍返回 `422`。非文本服务的参数错误另按下表拆分，`invalid_parameter`（`club-auto`/`validate`，表示网关能力不支持某个已解析的取值）与 `invalid_request_parameter`（`client`/`decode`，表示调用方字段本身不合法）是两个不同来源的码：

  | 端点范围 | 旧 `code` | 新 `code` |
  | --- | --- | --- |
  | `/v1/tools/search`、`/v1/tools/fetch` 取值/范围/格式错误（含空 `query`、超长 `query`、非法 `url`） | `search_invalid_request` | `invalid_request_parameter` |
  | 同上，未知参数 | `invalid_json`（解码器原文只进服务端 detail） | `unsupported_parameter`（消息列出可接受参数） |
  | `/v1/tools/fetch` 缺少 `url` | `search_invalid_request` | `missing_required_parameter` |
  | `/v1/images/generations`、`/v1/images/edits` 顶层未知参数（JSON 与 multipart） | `invalid_image_request` | `unsupported_parameter` |

  图像端点其余结构性取值错误仍返回 `invalid_image_request`，未知字段名与取值枚举现在统一给出可接受集合与合法取值。

- **参数错误自描述（search / fetch / 生图 / 编辑）**：这四类非文本服务的字段契约固定，因此结构性参数被拒时除 `param` 与 `code` 外，`message` 会给出**合法取值或替代方案**，使调用方（含大模型）无需查阅文档即可改正后重试。约定如下：
  - `code = "invalid_request_parameter"`：字段存在但取值/类型/范围/格式不合法，消息给出范围与示例，例如 `"count" must be an integer from 1 to 50 (received 99); the search backend returns at most 10 results per call.`
  - `code = "unsupported_parameter"`：该端点不接受此字段或不支持该取值，消息给出替代方案，例如 `"background" must be "auto" or "opaque": transparent output needs an alpha-capable encoder this deployment does not run.`
  - `code = "missing_required_parameter"`：必填字段缺失（键不存在），消息给出最小可用形状，例如 `"images" is required for image edits: an array of 1-5 objects shaped {"image_url":"data:image/png;base64,..."}.`
  - 未知字段会整体列出该端点接受的参数集合，例如 `Unsupported parameter "seed" for /v1/tools/search; accepted parameters: query, count, need_content, localization, ori_question. Remove it or replace it with an accepted one.`
  - 回显的字段名与取值长度受限（≤64 / 32 字符并去除控制字符），单个请求无法用超长参数名放大响应或日志。
  - 各字段的合法取值见下文「搜索与网页抓取」「同步图像生成」「同步图像编辑」小节。图像端点仅在该请求的字段集合、类型与 JSON 形状都合法时，才按 `prompt → model → n → size → quality → complexity → background → output_format → response_format → input_fidelity → moderation → output_compression → partial_images` 报告首个取值错误；未知字段、类型错误与 `null` 会先于取值校验返回。工具端点的顺序为未知字段（字典序）→ 类型错误 → 必填 → `query → count → localization → ori_question`。
  - 该自描述只覆盖**结构性**参数错误；抓取目标的公网限制（SSRF 拦截）、multipart 体破损、字段超长等运行时限制仍返回固定文案。
- **脱敏边界不变**：上游 URL、主机、IP、端口、服务品牌词与原始报文仍不会出现在对客响应中；上游 4xx 也一律使用固定文案，原始原因只写入服务端用量记录。
- **失败取证**：失败请求按 `gateway.errorCapture` 策略留存证据（默认 `full`），包含入站请求结构摘要与脱敏后的请求体、发往上游的载荷摘要、上游响应原文（截断 16 KiB）、以及多次故障转移的完整失败链路；入站请求体与上游载荷各自受 `gateway.errorCaptureMaxBytes`（默认 20 MiB）约束，两者独立计算，不再共享一个总预算，因此超过 256 KiB 的长工具调用不会因总量超限而被清空；历史证据整体受独立的 `gateway.errorCaptureTotalMaxBytes`（默认 20 MiB）约束，超限时先按保留期删除过期记录、再由旧到新淘汰，当前失败记录始终保留。图片与内联二进制（data URI、`b64_json`、`file_data`、`source.data` 等）会被替换为 `[image: <mime> <bytes>]` / `[binary: <bytes>]` 摘要，查询串中的凭据参数同样被替换，`Authorization` 永不落库。记录保存在 SQLite `gateway_error_events` 表（最多 20000 行），按 `gateway.errorCaptureRetentionDays`（默认 14 天）清理，可通过控制台「详细使用记录」详情面板或 `GET /api/gateway/analytics/error/{requestId}` 查看。
- **失败计次口径**：一次调用只产生一条"根"记录（`X-Request-Id` 指向它）；图像与搜索端点的故障转移会为被放弃的账号另记一行（`request_group` 相同、`attempt_index` 为各自序号），这些行标记为不计入密钥累计用量，只用于该轮次的结算与排障。上游在 `200` 流中返回的错误事件（SSE `error` 块、`response.failed`）同样记为失败，不会显示为成功。
- **控制台视图**：用量记录表新增「来源 / 错误码」列与来源、环节筛选；详情面板给出错误来源、环节、错误码、上游状态、对客消息、内部详情、请求快照与失败链路时间线。管理端「控制台调试」请求额外附带 `error.debug`（含内部详情与整条尝试链），外部调用方永远拿不到该字段。
## 模型 ID 映射（对外重命名）

模型目录中的每个模型都可以配置一个**对外模型 ID**，用于把上游的短 ID 换成可读名称，例如把 `dsflash-high` 对外发布为 `DeepSeek-V4.1-Flash`：

- 在 Web 控制台「Bohrium SciX 模型目录」中，点击模型 ID 右侧的铅笔图标填写映射；映射生效后该 ID 以高亮色显示，并出现信息图标，悬浮可查看原模型 ID。默认不启用。
- 映射只发生在网关边缘：`GET /v1/models` 与 `GET /v1/models/{id}` 以映射名作为 `model.id` 返回，`/v1/chat/completions`、`/v1/responses` 也可直接用映射名调用；但发往 Bohrium 上游的 `model` 字段始终是原模型 ID，扣费、模型目录缓存与结算归属不受影响。
- 调用方在响应中读到的 `model` 与它在请求里用的身份一致：以映射名调用时，Chat Completions 与 Responses 的流式帧、非流式响应体、`GET /v1/responses/{id}` 均回传映射名；以原模型 ID 调用时回传原 ID。网关对上游仍只发原 ID，客户端因此不会看到未在 `/v1/models` 中列出的模型 ID。
- 原模型 ID 保持可用，便于未迁移的客户端继续工作；`gateway.defaultModel` 与 Key 级默认模型既可填原 ID 也可填映射名。映射名不得与原 ID、其它模型 ID、任一模型的名称（`name` / `presentation.name`）或已有映射名重复，也不能包含空白字符与 `/ \ ? # %`，违者返回 `400`；同一映射名被并发写入时后到者返回 `409`。
- 模型 ID 与映射名冲突时的解析顺序固定为：原模型 ID > 映射名 > 模型名称回退，因此映射名永远不会被另一个模型的名称抢走；若上游后续新增了与现存映射名同名的模型，该 ID 归真实模型所有，建议在模型目录更新后复查映射。
- API Key 的模型白名单同时匹配原 ID 与映射名，因此按原 ID 配置的白名单不会因为客户端改用映射名而失效；映射名只有在不与其他模型 ID 重名时才扩展白名单，避免越权访问别的模型。用量日志的「模型 / 推理强度」列仍记录原 ID，客户端实际发送的映射名以「别名」标签显示。
- 配置持久化在 `data/config.json` 的 `gateway.modelAliases`（`{"<原模型 ID>": "<对外模型 ID>"}`），也可直接编辑；手工编辑时若出现同一映射名被多个模型占用，网关按键名排序保留确定的一条并丢弃其余条目（API 写入则返回 `409`），因此控制台写入与直接改文件的结果始终可预测。`/v1/images/generations`、`/v1/images/edits`、`/v1/tools/search` 与 `/v1/tools/fetch` 使用固定服务模型，不参与文本模型别名映射。

## 双向跨协议桥接



Bohrium 上游对不同模型限定了原生端点：
- 主力模型（`dspro-high`、`dsflash-high`、`kimi-k3`、`kimi-k3.1-pro`、`standard`、`advanced`）原生使用 `/chat/completions`。
- 内部辅助模型（`vision`、`title`、`summary`）原生使用无状态 `/responses`（`store: false`）。

网关会自动按模型原生协议路由并执行**无损双向桥接**：
1. 用主力模型调用 **`POST /v1/responses`** 时，网关底层以客户端原生格式请求 Bohrium `/chat/completions`，并实时输出符合 OpenAI 规范的 Responses SSE 事件流（`response.created` → `response.in_progress` → `response.reasoning_text.*` / `response.output_text.*` / `response.function_call_arguments.*` → `response.output_item.done` → `response.completed`）或非流式 `object: "response"` 对象。
2. 用 `responses` 原生模型调用 **`POST /v1/chat/completions`** 时，网关底层请求 Bohrium `/responses` 并实时转换为标准 `chat.completion.chunk` / `chat.completion`。
3. 通过本地 SQLite 持久化存储（`data/bohrium.db` `responses` 表，最多保留 200 条）完整支持 `previous_response_id` 多轮会话链、`store`、`GET /v1/responses/{id}`、`GET /v1/responses/{id}/input_items` 与 `DELETE /v1/responses/{id}`，同时向上游始终发送无状态 `store: false`。

## 鉴权方式

网关使用独立于控制台管理员密码的 `sk-brm-...` API Key（首次启动自动生成，可在控制台独立「API Key 管理」页管理，或通过 `BOHRIUM_API_KEYS` 环境变量配置）：

- `Authorization: Bearer sk-brm-...`
- `x-api-key: sk-brm-...` 或 `api-key: sk-brm-...`

每个 Key 可独立设置默认模型、模型白名单、滑动 60 秒请求上限、最大在途并发、RFC3339 过期时间、累计 Token 额度、每日 Token 额度、累计光子积分限额（`photonQuota`，整数）与每日光子积分限额（`dailyPhotonQuota`，整数）；数值 `0` 表示对应限制不启用，过期时间为空表示永不过期。累计用量在 SQLite 中使用独立计数表保存，清理分析日志不会恢复已消耗额度；每日额度按调度器时区的自然日计算。每个 Key 的可用范围为全局启用模型与该 Key 白名单的交集，模型列表和实际调用使用同一限制。

限额类型按 Key 三选一（**不限**、**Token** 或**光子积分**），同一时刻仅有一种生效：设置 `photonQuota > 0` 或 `dailyPhotonQuota > 0` 会自动清零累计/每日 Token 额度，光子限额生效期间提交 Token 额度返回 HTTP `400`，配置文件同时写入两者时以光子限额为准。两个光子维度可同时启用；准入与余额展示取累计、每日两个剩余预算中较紧的一项，任一维度耗尽即返回 `429 daily_photon_quota_exceeded`（每日）或 `429 photon_quota_exceeded`（累计），两种拒绝均不消耗调用方自身额度。光子消耗按同一 Key 的计费轮次计入持久账本（`(api_key_id, run_id)` 仅一行，同轮多条请求共用金额，其余请求标记 `shared`），状态区分已结算整数（`settled`）、小数定价（`priced`）、结算中（`pending`）与未知定价（`unknown`）；`priced` 与 `settled` 均计入额度，定价估算升为结算值时就地刷新而不重复累加。每日用量按轮次首次观察的调度器自然日归属，因此迟到的结算不会跨日移动用量，清空分析日志、重启进程也不会丢失或重复计量。轮次收尾只有在该轮已终结时才释放占用：上游对同一轮次的重复收尾返回冲突即视为已结算，被放弃的工具批次由后台扫描终结，因此一次会话不会因某一轮失效而退化为逐请求结算。

## 端点一览

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| `GET` | `/v1/models` | 按 OpenAI 标准列表格式（`object` + `data`）返回当前已启用的模型，并附带 OpenRouter 与多客户端兼容扩展字段 |
| `GET` | `/v1/models/{id}` | 按模型 ID、`scix/<id>` 或显示名别名（如 `DeepSeek-V4-Pro`）查询单个模型的完整元数据 |
| `GET` | `/v1/user/balance` | CC Switch 通用余额接口；Token 限额下以 `TOKEN` 为单位返回累计与当日额度取小后的有效剩余，光子限额与未设限额的 Key 默认返回 `PHOTON`，设置 `gateway.balanceCurrency: "CNY"` 后返回折算余额（默认 100 光子 = 1 元），光子明细仍由 `photon_limit`/`photon_used`/`photon_remaining` 及 `photon_daily_*` 给出 |
| `POST` | `/v1/chat/completions` | 完整 Chat Completions（SSE/非流式、工具调用、`reasoning_effort`、多模态图像、`response_format`） |
| `POST` | `/v1/responses` | 完整 Responses API（SSE/非流式、`instructions`、`input` 项数组、工具调用、推理、视觉、`previous_response_id`） |
| `POST` | `/v1/images/generations` | 同步 Base64 生图（`gpt-image-2.5-flare` / `gpt-image-2.5-sunburst`；完整 OpenAI 字段归一化，`n=1`，`response_format:url` 返回内联 data URL） |
| `POST` | `/v1/images/edits` | 同步 Base64 图像编辑（OpenAI `multipart/form-data` 或 JSON，兼容 `image`/`images`/`mask`，1–5 张参考图） |
| `POST` | `/v1/tools/search` | DeepSeek 风格 JSON 网页搜索，支持查询操作符与可选正文抓取 |
| `POST` | `/v1/tools/fetch` | 抓取单个公网网页并返回标题与 Markdown 正文 |
| `GET` | `/v1/responses/{id}` | 获取已存储的响应对象 |
| `GET` | `/v1/responses/{id}/input_items` | 获取已存储响应的输入项列表 |
| `DELETE` | `/v1/responses/{id}` | 删除本地存储的响应记录 |

## 图像生成、编辑与搜索

图像、搜索与网页抓取接口沿用 API Key 与速率/并发限制，但不走 Chat/Responses 的工具循环。调用者必须使用**光子额度 Key 或未设消费额度的 Key**；仅 Token 限额的 Key 返回 `403 quota_unit_not_supported`，避免不可按 Token 度量的服务绕过额度控制。光子额度（累计或每日）耗尽返回 `429 photon_quota_exceeded`（累计）或 `429 daily_photon_quota_exceeded`（每日）。

### 同步图像生成（`POST /v1/images/generations`）

```bash
curl http://127.0.0.1:8788/v1/images/generations \
  -H "Authorization: Bearer sk-brm-YOUR_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"gpt-image-2.5-flare","prompt":"一张清晰的科学示意图，横向构图","n":1,"response_format":"b64_json"}'
```

返回 `{created, data:[{b64_json,...}], ...}`；Base64 解码后由调用方保存，网关不在服务端落盘或合成水印。

| 参数 | 范围 / 默认值 | 处理方式 |
| --- | --- | --- |
| `prompt` | 必填非空字符串，≤ 32000 字符 | 上行；合成指令追加在其后 |
| `model` | 默认 `gpt-image-2.5-flare`；精细档 `gpt-image-2.5-sunburst` | 上行；兼容 `standard`/`fine`/`gpt-image-2` 与 `-2026-09-08` 快照 |
| `n` | 仅 `1`（默认） | 上行；`n>1` 返回 `unsupported_parameter` |
| `quality` | `low` / `medium`（默认）/ `high` / `auto`；别名 `standard`→`medium`、`hd`→`high` | 上行；`xhigh`/`max` 返回 `invalid_image_request` |
| `size` | `auto`（默认）或 `WIDTHxHEIGHT` | **提示词引导**：16 的倍数、宽 1024–3840、高 512–3840、面积 1024×1024–3840×2160、比例 1:3–3:1；上行仍为 `auto` |
| `complexity` | `low` / `medium`（默认）/ `high` / `auto` | **提示词引导**：`low`/`high` 追加 `Composition:` 段，不欺骗为上游原生参数 |
| `background` | `auto`（默认）/ `opaque` | 上行恒为 `auto`；`transparent` 返回 `unsupported_parameter` |
| `output_format` | `png`（默认）/ `jpeg` | 上行；`webp`/`gif`/`svg` 返回 `unsupported_parameter`；响应中的 `output_format` 由返回字节的魔数派生，绝不声明与图片不符的格式 |
| `response_format` | `b64_json`（默认）/ `url` | `url` 返回 `data:image/<嗅探类型>;base64,` 内联 URL，不提供托管链接 |
| `input_fidelity` | `low`（默认）/ `high` | **仅编辑**：`high` 追加保留源图身份与细节的指令；不上行 |
| `moderation` | `auto`（默认）/ `low` | 接受但无副作用：不改变上游审核，也不转发 |
| `output_compression` | 0–100（默认 0） | 接受但无副作用：本部署不做本地重编码或压缩 |
| `partial_images` | 仅 `0`（默认） | `>0` 返回 `unsupported_parameter`：响应为单次同步 JSON，无增量帧 |
| `stream` | 仅 `false`（默认） | `true` 返回 `unsupported_parameter` |
| `user` / `safety_identifier` | 分别 ≤ 256 / 64 字符 | 接受但不转发；超长返回 `invalid_image_request` |

未知字段与显式 `null` 返回 `400`，同一对象内重复出现同一键也返回 `400`（不采用「后者覆盖前者」）。生成端点特有的 `style`、`reference`、`mask`、`markup`、`frame_count`、`frame_duration_ms`、`svg` 与 `file_id` 均返回 `unsupported_parameter` 并说明替代方式：`style` 是已退役的 DALL·E 参数、帧参数只适用于 GIF、本部署只输出单张 PNG/JPEG、没有 Files API。`size` 与 `complexity` 不会改变上游像素或渲染引擎，只把构图要求写进提示词；响应里的 `size` / `quality` **只在向上游报告时输出**，未报告时省略该字段——`size` 根本不随上行（原生载荷固定为 `auto`），回显请求值等于陈述未被验证的渲染事实。响应必须是单张 PNG/JPEG：`data` 多于一条、字节不是 PNG/JPEG、或声明的 `output_format` 与字节不符，均按上游解码失败返回 `502`。`stream=false`、`moderation`、`output_compression`、`user`、`safety_identifier` 可被接受但不产生副作用。该接口遵循独立 JSON Images 协议，不从文本模型目录校验，也不调用文本模型的 `preflight`。整体超时 300 秒，不跟随重定向。

### 同步图像编辑（`POST /v1/images/edits`）

支持两种请求体，网关都会归一化为桌面客户端的原生 JSON（`images: [{image_url: "data:image/…;base64,…"}]`）后上行。

**OpenAI `multipart/form-data`**（官方 SDK `images.edit()` 的默认形态）：

```bash
curl http://127.0.0.1:8788/v1/images/edits \
  -H "Authorization: Bearer sk-brm-YOUR_KEY" \
  -F image=@reference.png \
  -F image=@second-reference.png \
  -F prompt="把两张图的配色统一成冷色调，保留原有细节" \
  -F quality=high
```

**桌面客户端 JSON**（`images` 为 Base64 data URL，可传数组、单对象或裸字符串）：

```bash
curl http://127.0.0.1:8788/v1/images/edits \
  -H "Authorization: Bearer sk-brm-YOUR_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"gpt-image-2.5-flare","prompt":"把背景换成深色，保留人物","images":[{"image_url":"data:image/png;base64,iVBORw0KGgo…"}],"size":"1024x1536","quality":"high","input_fidelity":"high","mask":"data:image/png;base64,iVBORw0KGgo…"}'
```

| 参数 | 范围 / 默认值 |
| --- | --- |
| `image` / `images` | 必填，1–5 张；二者只能出现一个。JSON 接受 `[{"image_url":"data:…"}]`、`["data:…"]`、单个对象/字符串、`{"image_url":{"url":"data:…"}}`；multipart 接受 `image`、`image[]`、`image[N]`、`images`、`images[]`、`images[N]`，两种命名不得混用 |
| 图片格式 | PNG / JPEG / WebP / GIF，按字节魔数识别；声明类型与字节不符时以字节为准 |
| 单图 / 整包大小 | 单图 ≤ 20 MiB，整个请求 ≤ 32 MiB |
| `prompt` | 必填非空，≤ 32000 字符 |
| `model` / `quality` / `output_format` / `response_format` | 与生图一致 |
| `size` / `complexity` / `input_fidelity` | 与生图一致的提示词引导；`input_fidelity:"high"` 追加保留源图身份与细节的指令 |
| `mask` | 可选。必须是 PNG data URL 或 PNG part，≤ 20 MiB，且与第一张源图同尺寸；仅作**区域化编辑引导**（追加 `Region edit:` 指令），蒙版字节不上行，不是像素级蒙版 |
| `markup` / `file_id` | 不支持，返回 400；远端图片 URL 也不会代取 |

编辑与生成共用账号池、Key 策略、光子结算与失败计次口径；`n` 固定为 `1`，需要多张结果时请并发发起多次请求。两端点均为单次同步上游调用，不在本地转码、不落盘、不生成外链；`size` 只是构图引导，不保证输出像素与请求一致。

### 搜索与网页抓取（`POST /v1/tools/search`、`POST /v1/tools/fetch`）

两个端点使用独立的工具 JSON 契约；请求仍由本服务的 API Key 鉴权。搜索由内部搜索服务执行并转换成 DeepSeek 风格的 `results` 响应；抓取会读取指定公网网页、提取标题并将正文转换为 Markdown。

```bash
curl http://127.0.0.1:8788/v1/tools/search \
  -H "Authorization: Bearer sk-brm-YOUR_KEY" \
  -H "Content-Type: application/json" \
  -d '{"query":"DeepSeek API documentation site:api-docs.deepseek.com lang:en","count":3,"need_content":false,"ori_question":"DeepSeek 搜索接口的文档在哪里？"}'

curl http://127.0.0.1:8788/v1/tools/fetch \
  -H "Authorization: Bearer sk-brm-YOUR_KEY" \
  -H "Content-Type: application/json" \
  -d '{"url":"https://example.org/article"}'
```

**Search 请求字段**：`query` 必填，1–128 个 Unicode 字符，支持 `site:`、`-site:`、短语、`lang:`、`after:`、`before:` 等查询操作符；`count` 为 1–50，默认 10；当前桌面搜索服务最多返回 10 条，较大的 count 会被限制为 10，且上游没有分页字段；`need_content` 默认 `false`，关闭时每条结果的 `content` 固定为空字符串；`localization` 接受客户端 IP 以兼容请求格式，但当前桌面搜索协议没有对应字段，故不会转发该 IP；`ori_question` 可选，为 1–128 个字符的原始问题。

Search 响应为 `{ "results": [...] }`，每条包含 `rerank_score`、`title`、`url`、`snippet`、`summary`、`content`、`site_name`、`site_icon`、`date` 与 `authority`。上游没有提供的重排分数以 `0` 表示，未知权威度为 `-1`，未知的站点或日期为 `null`。开启 `need_content` 时会额外安全抓取结果页面；不可抓取的条目 `content` 留空。

**Fetch 请求字段**：`url` 必填，1–8192 个字符，必须是无用户名/密码的绝对 HTTP(S) URL。抓取仅连接到公网地址，拒绝内网、环回、链路本地与保留地址，跳转目标会重新校验；支持 HTML、XHTML、纯文本和 Markdown，缺少内容类型时仅接受可识别的 HTML 或纯文本。响应为 `{ "title": "...", "content": "..." }`，其中 `content` 为清洗后的 Markdown 文本。

搜索仍使用桌面搜索服务所定义的字段映射（`query` → 上游搜索词，`count` → 结果数），不接受任意代理目标；抓取独立实现，不允许访问本机或内网资源。搜索和抓取均跳过 LLM 模型目录与计费预检。

### 权限、限额与结算说明

Key 的 `allowedModels` 与全局 `gateway.modelEnabled` 开关统一使用规范 ID：生图与编辑使用 `gpt-image-2.5-flare` / `gpt-image-2.5-sunburst`（`standard` / `fine` 先规范化后校验），搜索与抓取使用 `web-search` / `web-fetch`。文本 `/v1/models` 目录不保证列出上述独立服务 ID，限制白名单的 Key 可通过管理接口显式添加。

生图、编辑与搜索接口均忽略外部传入的执行头，以免被调用方劫持无关轮次。计费归属采用「优先挂靠 + 防抖合单」两级策略：

1. **优先挂靠活跃 Chat/Responses 工具轮次**：若当前 API Key 下存在尚未关单且账号健康的 Chat/Responses 工具等待轮次（传入 `x-session-id` 时优先匹配该会话），本次生图或搜索会直接并入该轮次（`rootRunId` / `sessionId` 一致），跟随该 Chat 轮次在续跑完成后统一调用 `rounds/finish` 结算；网关会通过引用计数护栏确保 Chat 不会在附带的生图/搜索尚未返回前提前关单。
2. **独立防抖服务桶（30 分钟空闲防抖，2 小时硬上限）**：若当前没有可挂靠的活跃 Chat 工具轮次，同一 API Key 下的多次 `/v1/tools/search`、`/v1/images/generations` 与 `/v1/images/edits` 会复用同一个持久化在 SQLite（`gateway_service_runs`）中的 `(accountId, sessionId, runId)` 服务桶，不额外写入 7 天聊天 `session_bindings`。每次成功调用会将结算时间向后顺延 **30 分钟**（最长不超过开桶后 **2 小时**）；防抖到期、触达硬上限或账号因 `401` / `402` 故障转移时，统一调用一次 `rounds/finish` 并在关单后启动 **5 分钟**终态账单轮询。服务重启时保留未到期的桶继续计时，已到期的桶在启动后立即结算。

合单期间网关仍会轻频刷新 `priced` 估算（不写入 `unknown`）以维持光子额度校验准确，同轮其余请求记为 `shared` 不重复计费；独立服务桶同样不生成会话标题、不写入会话镜像。这些接口在计算期间会持续写出前置空白符保活（见上文「同步服务接口同样保活」），但保活只消除连接空闲，不缩短上游耗时，因此调用方与反代的**总时长**上限仍应至少覆盖对应的 180 秒 / 300 秒。

### `/v1/models` 扩展字段（OpenRouter 与多客户端兼容超集）

`GET /v1/models` 与 `GET /v1/models/{id}` 在保留 OpenAI 标准字段（`id`、`object`、`created`、`owned_by`）的基础上，同时下发多生态兼容扩展字段，便于 Cherry Studio、Cline、Roo Code、LobeChat、OpenCode、`dsh`、vLLM / New API 兼容客户端自动识别上下文长度、多模态输入与思考等级：

- **展示信息**：`name`、`display_name`、`description`
- **容量限制**：`context_window`、`context_length`、`max_model_len`、`max_input_tokens`、`max_output_tokens`、`max_tokens`、`limit`（`context` / `output`）、`top_provider`（`context_length` / `max_completion_tokens` / `is_moderated`）
- **模态与端点能力**：`input`、`architecture`（`modality` / `input_modalities` / `output_modalities`）、`supported_parameters`、`supported_endpoint_types`（`["openai", "openai-response"]`）
- **推理 / 思考能力**（仅支持推理的模型下发；`title` / `summary` 等非推理模型自动省略）：`reasoning_effort`、`reasoning_efforts`、`thinking`（`supported` / `levels` / `default`）

## 调用示例

### 查询当前 Key 余额（`GET /v1/user/balance`）

该端点兼容 CC Switch 通用模板的 `{{baseUrl}}/user/balance` 路径，按当前 Key 生效的限额类型及 `gateway.balanceCurrency` 返回余额，顶层 `unit` 与 `currency` 始终一致；不向客户端暴露池内各账号的余额明细。

| 限额类型 | `unit` / `currency` | `balance` 含义 | `quota` 主要字段 |
| --- | --- | --- | --- |
| Token（累计 / 每日额度） | `TOKEN` | 累计剩余与每日剩余中的较小值；未设置的维度不参与比较 | `limit`/`used`/`remaining`、`daily_limit`/`daily_used`/`daily_remaining`、`effective_remaining` |
| 光子积分（累计 / 每日额度） | `PHOTON`（默认）或 `CNY` | 默认返回累计剩余与每日剩余中较紧者的向上取整光子；选择 `CNY` 时按 `gateway.photonPerCny` 折算，向上取整到分（默认 100 光子 = 1 元） | `photon_limit`/`photon_used`/`photon_remaining`、`photon_daily_limit`/`photon_daily_used`/`photon_daily_remaining`（始终以光子计） |
| 不限（两类额度均为 `0`） | `PHOTON`（默认）或 `CNY` | 默认返回路由池可用总光子数（向下取整），与 `pool_total` 相同；选择 `CNY` 时对未取整的总光子折算，向上取整到分 | `unlimited`（其余数值字段为 `0`） |

```bash
curl http://127.0.0.1:8788/v1/user/balance \
  -H "Authorization: Bearer sk-brm-YOUR_KEY"
```

以下示例省略了当前限额类型不适用的 `quota` 字段：两类额度互斥，未生效一类的数值字段在响应中恒为 `0`。

Token 限额示例响应：

```json
{
  "object": "balance",
  "is_active": true,
  "is_available": true,
  "balance": 700,
  "currency": "TOKEN",
  "unit": "TOKEN",
  "unlimited": false,
  "api_key_id": "key_...",
  "quota": {
    "unit": "TOKEN",
    "limit": 10000,
    "used": 2500,
    "remaining": 7500,
    "daily_limit": 1000,
    "daily_used": 300,
    "daily_remaining": 700,
    "effective_remaining": 700,
    "unlimited": false
  }
}
```

光子积分限额示例响应（已设置 `balanceCurrency: "CNY"`，汇率为 `100`；`photonQuota: 100`，`dailyPhotonQuota: 20`，累计已消耗 12.5 光子、当日已消耗 3 光子，取较紧的当日剩余 17 光子向上取分后为 0.17 元）：

```json
{
  "object": "balance",
  "is_active": true,
  "is_available": true,
  "balance": 0.17,
  "currency": "CNY",
  "unit": "CNY",
  "unlimited": false,
  "pool_total": 52310,
  "pool_unit": "PHOTON",
  "api_key_id": "key_...",
  "api_key_name": "Photon Key",
  "quota": {
    "unit": "PHOTON",
    "photon_limit": 100,
    "photon_used": 12.5,
    "photon_remaining": 87.5,
    "photon_daily_limit": 20,
    "photon_daily_used": 3,
    "photon_daily_remaining": 17,
    "unlimited": false
  },
  "balance_infos": [
    {
      "currency": "CNY",
      "total_balance": "0.17",
      "granted_balance": "1.00",
      "topped_up_balance": "0.00"
    }
  ],
  "fetched_at": "2026-01-01T00:00:00Z"
}
```

未设限额示例响应（已设置 `balanceCurrency: "CNY"`，汇率为 `100`；余额取自路由池的 52310 光子）：

```json
{
  "object": "balance",
  "is_active": true,
  "is_available": true,
  "balance": 523.10,
  "currency": "CNY",
  "unit": "CNY",
  "unlimited": true,
  "pool_total": 52310,
  "pool_unit": "PHOTON",
  "api_key_id": "key_...",
  "api_key_name": "Unlimited Key",
  "quota": {
    "unit": "PHOTON",
    "unlimited": true
  },
  "balance_infos": [
    {
      "currency": "CNY",
      "total_balance": "523.10",
      "granted_balance": "0.00",
      "topped_up_balance": "0.00"
    }
  ],
  "fetched_at": "2026-01-01T00:00:00Z"
}
```

补充说明：

- `gateway.balanceCurrency` 默认 `PHOTON`；显式设为 `CNY` 后，所有非 Token 限额 Key 的顶层 `currency` / `unit` 及唯一一条 `balance_infos` 都返回 `CNY`。汇率取 `gateway.photonPerCny`（默认 `100`，即 1 光子 = 1 分；缺失或非正数回退 `100`）。可在控制台「OpenAI 兼容接入配置」或通过 `PUT /api/gateway/settings` 保存这两个字段并立即生效，也可停服后编辑配置文件，详见[配置说明](../reference/configuration)。手动编辑配置文件时，错误的 JSON、字段类型或无法解码的数值会导致启动失败；管理 API 遇到非法参数返回 HTTP `400`。
- CNY 金额向上取整到分，`balance` 为 JSON 数字（例如 `0.70`），`balance_infos` 中的金额为两位小数字符串（例如 `"0.70"`）。折算只影响展示，额度校验、路由权重与账本仍使用原计量单位。光子限额是否可用仍取决于实际剩余光子，正数但不足一分的金额显示 `0.01`。
- 光子限额的 `quota` 同时给出 `photon_limit`/`photon_used`/`photon_remaining` 与 `photon_daily_limit`/`photon_daily_used`/`photon_daily_remaining`。字段口径按维度区分，不可混用：未启用维度的 `photon_limit` / `photon_daily_limit` 为 `0`（即该维度不限额），而对应的 `photon_remaining` / `photon_daily_remaining` 为 `-1`（表示无法用剩余量表达“不限”）；启用维度的 `*_limit` 为配置的整数限额、`*_used` 为已用量、`*_remaining` 为不小于 `0` 的剩余量。顶层 `balance` 取两个已启用维度实际剩余量中较小者，`granted_balance` 取实际授予额度的维度（仅每日额度时取每日限额），因此同时启用两维时 `granted_balance` 可能大于 `balance`。光子限额和未设限额的 `quota.unit` 保持 `PHOTON`；Token 限额的 `quota.unit` 保持 `TOKEN`。所有模式的 `pool_total` 均为向下取整的总光子数，`pool_unit` 固定为 `PHOTON`，不随顶层展示货币切换；CNY 模式下它与 `balance` 单位不同。
- 网关按根轮次（`run`）结算并追踪原生光子账单：被登记的工具续跑复用其轮次并在完成后结算；同一会话的待续接槽位已占用时，其它工具轮次单独结算，相关工具结果会以新轮次继续转发。同一 Key 的同轮费用只累计一次（其余请求标记 `shared`），已知零额计为 `priced` / `settled`，与未取到定价的 `unknown` 严格区分。
- 清理分析日志不会重置 Key 累计或每日光子额度；每日用量按计费轮次首次观察的调度器自然日归属，清空日志与迟到结算都不会丢失或重复计量。服务重启可从保留日志恢复待查询账单，未到期的防抖服务桶（`gateway_service_runs`）会保留在 SQLite 中待重启后继续计时或立即结算已到期桶，未完成的会话镜像/轨迹同步任务不跨重启重放。
- 未设限额时余额随路由池可用总光子变动（路由池为空时返回 `0`）；该端点要求携带具体 API Key，匿名调用返回 HTTP `400`（`api_key_required`）。

### Chat Completions（流式 + 推理 + 工具调用）

```bash
curl http://127.0.0.1:8788/v1/chat/completions \
  -H "Authorization: Bearer sk-brm-YOUR_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "dspro-high",
    "stream": true,
    "reasoning_effort": "high",
    "messages": [
      {"role": "system", "content": "你是一位严谨的科研助手。"},
      {"role": "user", "content": "简述超导量子比特的退相干机制。"}
    ]
  }'
```

### Responses API（流式 + `previous_response_id` 多轮链）

```bash
# 第一轮
curl http://127.0.0.1:8788/v1/responses \
  -H "Authorization: Bearer sk-brm-YOUR_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "dsflash-high",
    "stream": false,
    "instructions": "回答保持简洁。",
    "reasoning": {"effort": "low"},
    "input": "记住代号 ALPHA-42，回复收到即可。"
  }'

# 第二轮（传入上一轮返回的 resp_... ID）
curl http://127.0.0.1:8788/v1/responses \
  -H "Authorization: Bearer sk-brm-YOUR_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "dsflash-high",
    "stream": true,
    "previous_response_id": "resp_...",
    "input": "我刚刚让你记住的代号是什么？"
  }'
```

### OpenAI Python SDK

```python
from openai import OpenAI

client = OpenAI(
    base_url="http://127.0.0.1:8788/v1",
    api_key="sk-brm-YOUR_KEY",
)

# 1. Chat Completions
chat = client.chat.completions.create(
    model="dspro-high",
    messages=[{"role": "user", "content": "你好"}],
)
print(chat.choices[0].message.content)

# 2. Responses API
resp = client.responses.create(
    model="kimi-k3",
    input="用两句话解释密度泛函理论。",
    reasoning={"effort": "low"},
)
print(resp.output_text)
```

## 可选同步与遥测开关

以下能力默认开启，可通过配置文件（`gateway` 字段）或环境变量独立关闭：

- `BOHRIUM_GATEWAY_SESSION_MIRROR`（`gateway.sessionMirror`，默认 `true`）：是否将可见主对话模型的网关会话同步写入当前账号的只读会话镜像（辅助模型、隐藏模型与图像/搜索接口不写入镜像）。
- `BOHRIUM_GATEWAY_SESSION_TITLE`（`gateway.sessionTitle`，默认 `true`）：是否在可见主对话模型的会话首轮自动生成标题（调用标题模型的费用计入同一计费轮次；未启用或失败时回退为截断首句；辅助与隐藏模型不触发）。
- `BOHRIUM_GATEWAY_OTLP_TRACES`（`gateway.otlpTraces`，默认 `true`）：是否上报 OTLP 轨迹（可见主模型上报完整 Agent 多段轨迹，辅助与隐藏模型仅上报单次 `LLM` 模型调用 span）。
