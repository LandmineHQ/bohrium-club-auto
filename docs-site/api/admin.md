# 完整端点参考

## 健康检查与控制台登录

| 方法 | 路径 | 鉴权 | 说明 |
| --- | --- | --- | --- |
| <span class="api-method get">GET</span> | `/healthz` | 公开 | 进程存活状态、版本号、运行时长、当前 Chrome UA |
| <span class="api-method get">GET</span> | `/api/auth/status` | 公开 | 查询当前 Cookie/Header 是否已通过管理员认证 |
| <span class="api-method post">POST</span> | `/api/auth/login` | 公开 | 校验管理员密码并签发 `brm_auto_session` Cookie（带频次限流） |
| <span class="api-method post">POST</span> | `/api/auth/logout` | 公开 | 清除管理员登录 Cookie |

## 玻尔多账号管理与远程登录

所有新登录账号默认 `poolEnabled = false`（不自动进入 OpenAI 路由池），并生成独立持久化 `storeId`。

| 方法 | 路径 | 鉴权 | 说明 |
| --- | --- | --- | --- |
| <span class="api-method get">GET</span> | `/api/accounts` | 管理员 | 列出全部已登录账号（脱敏 Token、独立余额快照、健康状态、入池状态、每日随机签到时间） |
| <span class="api-method get">GET</span> | `/api/accounts/{id}` | 管理员 | 查看单个账号详情、绑定会话数与调度信息 |
| <span class="api-method patch">PATCH</span> | `/api/accounts/{id}` | 管理员 | 修改账号备注标签（`label`）或独立签到开关（`checkinEnabled`） |
| <span class="api-method delete">DELETE</span> | `/api/accounts/{id}` | 管理员 | 删除账号并级联清理其 SQLite 会话绑定 |
| <span class="api-method post">POST</span> | `/api/accounts/{id}/refresh-token` | 管理员 | 为指定账号触发 `refresh_token` 续期 |
| <span class="api-method post">POST</span> | `/api/accounts/{id}/refresh-balance` | 管理员 | 为指定账号刷新实时光子/组织/钱包余额快照；上游成功但落库失败时返回错误，不把未写入的结果当作成功 |
| <span class="api-method post">POST</span> | `/api/accounts/{id}/tasks/run-all` | 管理员 | 异步触发指定账号在 Go 后台执行全部 Web 每日任务（返回 HTTP `202 Accepted` 与 `job.id`） |
| <span class="api-method post">POST</span> | `/api/accounts/{id}/tasks/run` | 管理员 | 异步触发指定账号执行单项 Web 任务（Body: `{"taskKey":"..."}`，返回 HTTP `202` 与 `job.id`） |
| <span class="api-method post">POST</span> | `/api/accounts/run-all` | 管理员 | 异步顺序错峰触发全部已启用签到的账号执行每日 Web 任务（返回 HTTP `202` 与 `job.id`） |
| <span class="api-method post">POST</span> | `/api/accounts/batch/checkin` | 管理员 | 异步顺序执行选中账号的每日 Web 任务（Body: `{"accountIds":["..."]}`，返回 HTTP `202` 与 `job.id`）；暂停或缺少凭据的账号在 `allResults` 中以 `skipped: true` 返回 |
| <span class="api-method post">POST</span> | `/api/accounts/batch/refresh-token` | 管理员 | 批量续期选中账号 Token 并同步资料（Body: `{"accountIds":["..."]}`，返回逐行结果与 `refreshed` 计数） |
| <span class="api-method post">POST</span> | `/api/accounts/batch/delete` | 管理员 | 批量删除选中账号并清理其 OpenAI 路由绑定（Body: `{"accountIds":["..."]}`）；未知 ID 返回 HTTP `400` 且不删除任何账号 |
| <span class="api-method post">POST</span> | `/api/accounts/export` | 管理员 | 导出 CSV（Body: `{"accountIds":["..."]}`，空数组或空请求体表示全部账号），返回 `{ok,count,csv}`；响应含完整 Token |
| <span class="api-method post">POST</span> | `/api/accounts/import/preview` | 管理员 | 解析粘贴的 CSV（Body: `{"text":"..."}`）并查询资料，返回 `items`、`validCount`、`errorCount`；不写库、不绑定社区、不回传 Token |
| <span class="api-method post">POST</span> | `/api/accounts/import` | 管理员 | 二次确认后逐行导入（同一 Body），返回逐行 `results` 与 `importedCount`/`failedCount`；已存在 UID 更新凭据并保留路由池、签到开关与 `storeId`，新账号默认 `poolEnabled=false` |
| <span class="api-method get">GET</span> | `/api/accounts/{id}/benefits/client-login` | 管理员 | 查询客户端首登礼包状态（活动期、首登、是否已发放），附当前会员等级、到期日与光子额度（上游标记不展示时省略）；只读，礼包由桌面客户端首次激活时发放，本程序不做领取 |
| <span class="api-method put">PUT</span> | `/api/accounts/{id}/device-profile` | 管理员 | 覆盖指定账号的设备档案（Body: `{"presetId":"...","screenWidth":2560,"screenHeight":1440,"memoryGB":8,"userAgent":"Mozilla/5.0 ... Chrome/136.0.0.0 Safari/537.36"}`），返回 `{ok, account}`；账号不存在返回 HTTP `404`，校验失败或含未知字段返回 HTTP `400`。User-Agent 必须是 Windows/macOS 桌面 Chrome 的规范简化形式 `Chrome/<主版本>.0.0.0`（主版本 133–136）；若要改成与已存值不同的 UA，该 UA 还必须出现在当前 Chrome 版本目录中，否则 HTTP `400`。只写入 `device_profile_json` 与 `updated_at`，不改动 `poolEnabled`、`poolOrder`、`checkinEnabled`、`storeId`、余额与会话绑定；成功后使该账号的缓存客户端失效，下一次请求即呈现新档案 |
| <span class="api-method post">POST</span> | `/api/accounts/{id}/device-profile/randomize` | 管理员 | 仅生成一套随机设备档案候选：返回 `{ok, profile, persisted:false, requiresSave:true}`。不写库、不更新 `updated_at`、不使缓存客户端失效；账号不存在返回 HTTP `404`。候选需再由上一个接口保存才会生效 |
| <span class="api-method get">GET</span> | `/api/device-profile/chrome-versions` | 管理员 | 返回可选桌面 Chrome 身份：`{ok, timestamp, source, stale, warning?, options[{version, revision, platform, major, userAgent}]}`。数据源为 Chrome for Testing 的 `known-good-versions.json`（具备官方构建资产的版本目录，非全部 Stable 发布历史），内存缓存 1 小时；刷新失败时返回上次成功目录并标记 `stale:true`，无缓存时返回 `source:"fallback"` 的内置预设（`revision` 为空）。每个 `(主版本, 平台)` 只保留最新构建；`version`/`revision` 是 CfT 元数据，`userAgent` 是真实的 `Chrome/<主版本>.0.0.0` 缩减形式 |
| <span class="api-method get">GET</span> | `/api/bohrium/session?accountId=...` | 管理员 | 实时检测指定（或首个）账号的 `brmToken` 登录与社区绑定状态 |
| <span class="api-method post">POST</span> | `/api/bohrium/wechat/qr` | 管理员 | 申请官方微信扫码二维码 |
| <span class="api-method get">GET</span> | `/api/bohrium/wechat/poll?sceneId=...&label=...` | 管理员 | 轮询扫码结果；`data.status=binding` 时返回 `data.bindingId` 和 `data.bindingExpiresAt`；成功后入库（默认不入池）并绑定社区 |
| <span class="api-method post">POST</span> | `/api/bohrium/wechat/binding/code` | 管理员 | 为绑定会话发送短信（Body: `{"bindingId":"...","target":"138...","countryCode":"86","ticket":"...","randStr":"...","captchaAppId":194611140}`）；票据由人工图形验证产生 |
| <span class="api-method post">POST</span> | `/api/bohrium/wechat/binding/complete` | 管理员 | 提交 `{"bindingId":"...","target":"138...","countryCode":"86","code":"123456","label":"..."}` 完成微信手机号绑定并登录；返回脱敏账号与会话信息，临时会话过期/已用/重启返回 HTTP `410`，在途重复提交返回 `409` |
| <span class="api-method post">POST</span> | `/api/bohrium/oauth/url` | 管理员 | 获取官方第三方 OAuth 授权 URL（Body: `{"provider":"google|apple|carsi|feishu|pku"}`） |
| <span class="api-method post">POST</span> | `/api/bohrium/oauth/verify` | 管理员 | 提交回调 URL 或 `code` 完成第三方 OAuth 换票登录（可选 `label`） |
| <span class="api-method post">POST</span> | `/api/bohrium/captcha/prepare` | 管理员 | 获取腾讯图形验证码初始化参数（Body: `{"scene":"otp|password","account":"..."}`），返回 `skip`、`captchaAppId` 与 `aidEncrypted` 供浏览器端唤起官方人机验证 |
| <span class="api-method post">POST</span> | `/api/bohrium/code/send` | 管理员 | 发送手机/邮箱验证码（Body: `{"kind":"phone|email","target":"...","countryCode":"86","ticket":"...","randStr":"...","captchaAppId":194611140}`） |
| <span class="api-method post">POST</span> | `/api/bohrium/login/code` | 管理员 | 使用手机/邮箱验证码登录（可选 `label`） |
| <span class="api-method post">POST</span> | `/api/bohrium/login/token` | 管理员 | 手动导入 `brmToken`（Body: `{"token":"...","label":"..."}`） |
| <span class="api-method post">POST</span> | `/api/bohrium/login/password` | 管理员 | 账号密码登录（Body: `{"account":"...","password":"...","label":"...","ticket":"...","randStr":"...","captchaAppId":194611140}`） |
| <span class="api-method post">POST</span> | `/api/bohrium/refresh-token` | 管理员 | 手动触发指定或全部账号的 JWT 续期 |
| <span class="api-method post">POST</span> | `/api/bohrium/logout` | 管理员 | 删除指定账号（`{"accountId":"..."}`）或首个账号凭据 |

批量导入导出使用固定两列 CSV `备注,Token`，导出首行为该表头，第一列是账号的原始备注（空备注保持为空，不以昵称填充）。解析接受可选表头、UTF-8 BOM、CRLF 与 RFC 4180 引号转义（备注内的逗号、引号、换行均可保留），空行以及表头前的空白记录会被跳过；单次最多 200 条记录，请求体上限 1 MiB。Token 解析失败、已过期、重复 UID、列数不符或 Token 为空属于可恢复的行级错误，正式导入仍返回 HTTP `200` 并在 `results` 中给出原因，其他行照常处理；引号未闭合等 CSV 结构错误无法可靠恢复记录边界，会终止对后续文本的扫描。写入前必须至少通过一个上游身份端点确认 Token（账号资料查询成功，或社区会话明确返回 `logged_in=true`），两者均失败时该行拒绝导入，不会覆盖同 UID 的现有凭据。Token 解析出的 UID 已存在时更新凭据并保留路由池状态、签到开关与 `storeId`；CSV 中的非空备注覆盖旧备注，只有空备注才沿用已有备注，新账号的空备注则回退为玻尔昵称。导出是唯一返回完整 Token 的管理接口，`GET /api/accounts` 始终返回脱敏 Token。

## OpenAI 路由池与 SQLite 7 天会话绑定

| 方法 | 路径 | 鉴权 | 说明 |
| --- | --- | --- | --- |
| <span class="api-method get">GET</span> | `/api/gateway/status` | 管理员 | 返回网关状态、模型目录、路由池权重明细（`pool`）、活跃绑定统计、当前桌面兼容档案（`desktopProfile`）与账号列表 |
| <span class="api-method get">GET</span> | `/api/gateway/analytics` | 管理员 | 按时间（`days`、`granularity`）、`apiKeyId`、`model`、`accountId` 聚合 Token 消耗、倍率折算、平均首字 TTFT 与调用统计（默认保留 180 天） |
| <span class="api-method get">GET</span> | `/api/gateway/analytics/logs` | 管理员 | 分页检索详细使用记录（支持 `days`、`apiKeyId`、`model`、`accountId`、`status`、`stream`、`q`、`page`、`pageSize`），返回密钥、模型/别名、推理强度、端点/协议桥接、路由账号/Session Hash、计费预检策略/倍率、Token 明细、光子消耗与结算状态（`settled` / `priced` / `pending` / `unknown` / `shared`）、首字 TTFT/总耗时、IP 与 User-Agent |
| <span class="api-method post">POST</span> | `/api/gateway/analytics/purge` | 管理员 | 立即按保留天数清理过期记录（或传 `{"clearAll":true}` 清空全部用量历史） |
| <span class="api-method put">PUT</span> | `/api/gateway/settings` | 管理员 | 更新网关开关、默认模型、Preflight、SciMaster、数据保留天数（`analyticsRetentionDays`）、余额展示货币（`balanceCurrency`）及折算比例（`photonPerCny`），保存后立即生效 |
| <span class="api-method put">PUT</span> | `/api/gateway/pool` | 管理员 | 手动编排 OpenAI 路由池成员与顺序（Body: `{"accountIds":["acc_1","acc_2"]}`） |
| <span class="api-method get">GET</span> | `/api/gateway/bindings` | 管理员 | 查看 SQLite 中所有未过期的 7 天会话绑定（`sessionHash`、归属账号、命中次数、到期时间） |
| <span class="api-method delete">DELETE</span> | `/api/gateway/bindings/{hash}` | 管理员 | 手动解绑单个会话哈希 |
| <span class="api-method delete">DELETE</span> | `/api/gateway/bindings` | 管理员 | 清空全部会话绑定缓存 |
| <span class="api-method get">GET</span> | `/api/gateway/keys` | 管理员 | 列出 API Key、派生状态、策略与 SQLite 累计/今日 Token 及累计/今日光子用量（含 `quotaUnit`、`photonUsed`、`todayPhotons`、`remainingPhotonQuota` 与每日光子限额下的 `remainingDailyPhotonQuota`） |
| <span class="api-method post">POST</span> | `/api/gateway/keys` | 管理员 | 创建新的 `sk-brm-...` API Key，可设置默认模型、白名单、速率、并发、有效期及 Token 或光子积分限额（累计 `photonQuota` 与每日 `dailyPhotonQuota`，两者可共存，`0` 表示对应维度不限；任一光子维度启用即与 Token 额度互斥，冲突返回 HTTP `400`） |
| <span class="api-method patch">PATCH</span> | `/api/gateway/keys/{id}` | 管理员 | 部分更新指定 Key；缺省字段不修改，`0` 清除数值限制，`expiresAt: ""` 清除过期时间。从仅每日光子限额切换到 Token 额度时需同时提交 `photonQuota: 0` 与 `dailyPhotonQuota: 0`，否则返回 HTTP `400` |
| <span class="api-method post">POST</span> | `/api/gateway/keys/{id}/regenerate` | 管理员 | 轮换密钥并保留 Key ID、策略和历史用量，旧密钥立即失效 |
| <span class="api-method delete">DELETE</span> | `/api/gateway/keys/{id}` | 管理员 | 吊销并删除指定 API Key，保留历史用量供审计 |
| <span class="api-method post">POST</span> | `/api/gateway/preflight` | 管理员 | 测试 `/billing/preflight`（支持指定 `accountId` 或使用路由池） |
| <span class="api-method patch">PATCH</span> | `/api/gateway/models/{id}` | 管理员 | 更新单个模型的网关设置：Body 为 `{"enabled": true|false}` 和/或 `{"alias": "<对外模型 ID>"}`（`alias` 传空串即清除映射）。路径既接受原模型 ID（可带 `scix/` 前缀），也接受该模型当前对外暴露的映射名。映射名会成为 `/v1/models` 暴露的 model id，响应体中也会回传，但向 upstream 始终请求原模型 ID；映射名不得与原模型 ID、其它模型 ID、任一模型名称或已有映射名重复（`400`），并发抢占同一映射名返回 `409`，模型目录不可用时响应携带 `aliasVerified: false` 表示未做目录级冲突校验 |
| <span class="api-method post">POST</span> | `/api/gateway/playground` | 管理员 | 控制台在线测试 `/v1/chat/completions` 与 `/v1/responses`（支持自动加权路由或指定 `accountId`） |

### 余额展示配置

`GET /api/gateway/status` 的 `config` 包含 `balanceCurrency`（默认 `PHOTON`）及 `photonPerCny`（默认 `100`）。管理员可通过控制台保存，也可调用：

```http
PUT /api/gateway/settings
Content-Type: application/json
Cookie: <管理员会话 Cookie>
```

```json
{
  "balanceCurrency": "CNY",
  "photonPerCny": 100
}
```

`balanceCurrency` 仅接受 `PHOTON` / `CNY`（忽略大小写及首尾空格），`photonPerCny` 必须为大于 `0` 的有限数值，可使用小数。缺省字段保持原值，校验失败返回 HTTP `400` 且配置不变；成功后持久化并立即影响后续余额请求，无需重启。Token 限额始终返回 `TOKEN`。

## 每日任务与积分容量

| 方法 | 路径 | 鉴权 | 说明 |
| --- | --- | --- | --- |
| <span class="api-method get">GET</span> | `/api/overview` | 管理员 | 返回账号列表（含 SQLite 余额快照与结算估算字段 `balanceEstimated`、`balanceEstimatedAt`）、调度状态、语料池统计、桌面兼容版本视图（`desktop`）与近期日志；不访问上游，`tasks`/`assets`/`clientBenefit` 恒为 `null`，聚焦账号的实时数据由 `/api/accounts/{id}/detail` 按需获取 |
| <span class="api-method get">GET</span> | `/api/tasks` | 管理员 | 拉取当日 4 项每日任务最新状态 |
| <span class="api-method get">GET</span> | `/api/tasks/jobs` | 管理员 | 查询最近 30 条后台异步任务执行记录及运行态 |
| <span class="api-method get">GET</span> | `/api/tasks/jobs/{id}` | 管理员 | 轮询单个异步任务详情与完成结果（`running` / `completed` / `failed`） |
| <span class="api-method post">POST</span> | `/api/tasks/claim-all` | 管理员 | **一键领取全部每日任务** |
| <span class="api-method post">POST</span> | `/api/tasks/claim` | 管理员 | 领取单项任务（Body: `{"taskKey":"..."}`） |
| <span class="api-method post">POST</span> | `/api/tasks/run` | 管理员 | 异步触发单项每日任务并在 Go 后台执行（Body: `{"taskKey":"...","accountId":"..."}`，返回 `202` + `job.id`） |
| <span class="api-method post">POST</span> | `/api/tasks/run-all` | 管理员 | 异步触发一键领取并顺序执行全部 4 项未完成的每日任务（返回 `202` + `job.id`） |
| <span class="api-method get">GET</span> | `/api/assets` | 管理员 | 手动查询指定账号的光子余额、过期批次、近期流水、会员配额与知识库存储容量 |
| <span class="api-method get">GET</span> | `/api/prompts/catalog` | 管理员 | 查看题库统计与 100 篇 arXiv 文献目录 |

## 日志、设置与 Recon 监控

| 方法 | 路径 | 鉴权 | 说明 |
| --- | --- | --- | --- |
| <span class="api-method get">GET</span> | `/api/logs?limit=100` | 管理员 | 获取最近执行与操作日志（最多 200 条） |
| <span class="api-method get">GET</span> | `/api/settings` | 管理员 | 读取当前调度、UA、代理、取消延迟配置与桌面兼容版本视图（`desktop`） |
| <span class="api-method put">PUT</span> | `/api/settings` | 管理员 | 原子更新配置与管理员密码；`desktopVersion` 仅接受已核验档案（否则 HTTP `400`），成功后立即热生效并清空模型目录缓存 |
| <span class="api-method get">GET</span> | `/api/desktop/version` | 管理员 | 返回当前生效档案、默认已核验版本、可选档案列表、环境变量是否覆盖以及最近一次上游检测结果；不发起网络请求 |
| <span class="api-method post">POST</span> | `/api/desktop/check-update` | 管理员 | 只读检测上游桌面客户端版本（15 秒超时），结果写入 SQLite `meta` 并返回 `result`；上游不可达时返回 HTTP `502`。不会启用或下载任何版本 |
| <span class="api-method get">GET</span> | `/api/recon/status` | 管理员 | 查看本地 Recon 基线状态与契约标记 |
| <span class="api-method post">POST</span> | `/api/recon/pull` | 管理员 | 拉取并更新本地 Bohrium 前端快照基线 |
| <span class="api-method post">POST</span> | `/api/recon/diff` | 管理员 | 对比线上前端与本地基线，返回变更资源与契约标记差异 |

### 桌面兼容版本取值

`GET /api/desktop/version` 与 `GET /api/settings` 的 `desktop` 字段结构一致：

| 字段 | 说明 |
| --- | --- |
| `selectedVersion` | `data/config.json` 中保存的版本 |
| `effectiveVersion` | 当前实际生效的版本（未核验的保存值会被回退） |
| `defaultVersion` | 内置注册表的默认已核验版本 |
| `envOverridden` | `BOHRIUM_DESKTOP_VERSION` 是否覆盖了保存值 |
| `activeProfile` | 生效档案的关键字段：`modelCatalogTag`、`runtimeHeader`、`runtimeValue`、`executionVersion`、`executionScenario`、`loginChannel`、`serviceVersion` |
| `profiles` | 可选档案列表（仅 `selectable: true` 的已核验版本） |
| `upstream` | 最近一次检测结果，未检测时为 `null`；含 `status`（`up_to_date` / `update_available` / `verified_newer_available` / `error`）、`latestVersion`、`updateAvailable`、`selectable`、`activeDeprecated`、`checkedAt`、`source` |

`POST /api/desktop/check-update` 在成功时返回 HTTP `200` 与 `{ok, data, result}`；`result.updateAvailable` 为真表示上游已发布高于默认已核验版本的新版本，该版本当前不可选择。`result.activeDeprecated` 为真表示当前生效版本已出现在上游 `drop_list` 或低于最低支持版本，需尽快核验并切换。上游两个来源都不可用时返回 HTTP `502`，`result` 仍会携带失败原因，且该失败同样写入 SQLite 供控制台展示。
