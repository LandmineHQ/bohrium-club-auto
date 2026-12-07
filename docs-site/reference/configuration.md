# 配置与环境变量

运行时配置默认保存在 `<dataDir>/config.json`，并通过环境变量覆盖（容器部署优先使用环境变量）。

## 环境变量列表

| 变量名 | 默认值 | 说明 |
| --- | --- | --- |
| `BOHRIUM_HOST` | `0.0.0.0` | HTTP 服务监听地址 |
| `BOHRIUM_PORT` | `8788` | HTTP 服务监听端口 |
| `BOHRIUM_DATA_DIR` | `data`（容器内 `/data`） | 持久化数据目录（`config.json`、`bohrium.db` SQLite 数据库、PDF 缓存；启动时自动无损迁移旧版 `state.json`/`responses.json`） |
| `BOHRIUM_ADMIN_PASSWORD` | 首次启动自动随机生成 | 管理后台登录密码（也兼容 `ADMIN_PASSWORD`） |
| `BOHRIUM_SESSION_SECRET` | 首次启动自动随机生成 | 管理员 Cookie HMAC-SHA256 签名密钥 |
| `BOHRIUM_SCHEDULE_ENABLED` | `true` | 是否开启每日定时自动执行 |
| `BOHRIUM_SCHEDULE_TIME` | `08:15` | 每日定时执行基准时间（24 小时制 `HH:MM`） |
| `BOHRIUM_SCHEDULE_TZ` | `Asia/Shanghai` | 定时任务时区（内置 IANA tzdata） |
| `BOHRIUM_USER_AGENT` | Chrome 136 Windows UA | 自定义出站 Chrome User-Agent |
| `BOHRIUM_PROXY` | 空 | 可选 HTTP/HTTPS 出站代理（自动回退读取 `HTTPS_PROXY`/`HTTP_PROXY`） |
| `BOHRIUM_RECON_DIR` | `recon/bohrium-web` | 本地 Recon 基线保存目录（容器内为 `/data/recon/bohrium-web`） |
| `BOHRIUM_DESKTOP_VERSION` | `0.11.0` | 桌面兼容版本；仅接受内置注册表中已核验的档案，未核验值打印告警并回退默认版本 |
| `BOHRIUM_GATEWAY_ENABLED` | `true` | 是否开启 OpenAI 兼容 `/v1/*` API 网关 |
| `BOHRIUM_API_KEYS` | 首次启动自动生成 `sk-brm-...` | 逗号分隔的 OpenAI 网关 API Key 列表 |
| `BOHRIUM_GATEWAY_DEFAULT_MODEL` | `dspro-high` | 请求未指定 `model` 时的默认模型 |
| `BOHRIUM_GATEWAY_ALLOW_NO_AUTH` | `false` | 是否允许免 Key 访问 `/v1/*`（仅限可信内网） |
| `BOHRIUM_GATEWAY_CORS_ORIGINS` | `*` | `/v1/*` 响应的 `Access-Control-Allow-Origin` |
| `BOHRIUM_GATEWAY_PREFLIGHT` | `true` | 是否在用户轮次开始前调用 `/billing/preflight`（同轮工具续接归入原轮次，不重复预检；仅新轮次重新准入） |
| `BOHRIUM_GATEWAY_SCIMASTER_PROMPT` | `true` | 是否在目录可见主模型请求中自动前置 Bohrium 客户端原生 SciMaster 系统提示词（辅助与隐藏模型不注入；关闭后纯透传原始 Prompt） |
| `BOHRIUM_GATEWAY_SESSION_MIRROR` | `true` | 是否将可见主模型会话同步写入只读会话镜像（辅助/隐藏模型与生图/搜索不镜像） |
| `BOHRIUM_GATEWAY_SESSION_TITLE` | `true` | 是否在可见主模型会话首轮自动生成标题（计入同轮光子；辅助/隐藏模型不触发） |
| `BOHRIUM_GATEWAY_OTLP_TRACES` | `true` | 是否开启 OTLP 轨迹上报（主模型为多段 Agent 轨迹，辅助/隐藏模型为单次 `LLM` 模型调用 span） |
| `BOHRIUM_GATEWAY_RETENTION_DAYS` | `180` | OpenAI 用量看板 SQLite 记录保留天数（范围 1–3650，超过自动清理） |
| `BOHRIUM_LOG_LEVEL` | `info` | 进程日志级别（`debug`/`info`/`warn`/`error`）；输出为 JSON 结构化日志，网关失败单行可检索 |

## 网关错误取证（`gateway` 配置项）

`/v1/*` 的失败请求会保留足以定位环节的证据，相关配置位于 `data/config.json` 的 `gateway` 节点，可通过 `GET /api/gateway/status` 查看、`PUT /api/gateway/settings` 修改（或直接编辑文件后重启）：

| 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `errorCapture` | `full` | 证据保留档位：`full` 保存脱敏后的入站请求体与上游载荷；`summary` 仅保存结构摘要；`off` 关闭并存空行 |
| `errorCaptureMaxBytes` | `20971520` | **单份摘录**上限（64 KiB ~ 64 MiB）：入站请求体与上游载荷各自独立受限，一次失败最多保留两份该大小的证据；超出时按比例截断并标记 `truncated` |
| `errorCaptureTotalMaxBytes` | `20971520` | **证据表总容量**（1 MiB ~ 256 MiB），与单份上限相互独立；超限时先按保留期删除过期记录，再由旧到新淘汰，当前正在写入的失败记录始终保留 |
| `errorCaptureRetentionDays` | `14` | 证据保留天数（1 ~ 365），独立于用量记录保留期；清空用量历史时一并删除；表内最多保留 20000 行 |

证据保存在 SQLite `gateway_error_events` 表，与 `gateway_usage_logs` 的 `request_id` 一一对应；`Authorization`、图片像素与 base64 载荷（含 `b64_json`、`file_data`、`source.data` 等形态）永不落库，查询串中的凭据类参数同样会被替换。两个字节上限互不推导：单份上限决定一次失败能留下多少内容，总容量上限决定历史证据占用的磁盘空间；先按保留期清理过期记录，再按写入时间由旧到新淘汰，因此一次大请求不会把自己的请求体清空后再入库。

### 网关模型与余额展示配置

| 键 | 默认 | 说明 |
| --- | --- | --- |
| `gateway.modelEnabled` | `{}` | 逐模型启用开关（键为规范模型 ID） |
| `gateway.modelAliases` | `{}` | 模型 ID 映射：`{"<规范模型 ID>": "<对外模型 ID>"}`。映射名会成为 `/v1/models` 暴露的 model id 并可直接调用，响应体也回传映射名，向 upstream 始终请求规范 ID；原 ID 保持可用。留空即不启用 |
| `gateway.balanceCurrency` | `PHOTON` | 非 Token 限额 Key 的余额展示货币：`PHOTON` 或 `CNY`（忽略大小写及首尾空格）；未设置或不支持的字符串回退 `PHOTON`。Token 限额始终返回 `TOKEN` |
| `gateway.photonPerCny` | `100` | 启用 `CNY` 时，多少光子折算为 1 元人民币。缺失或非正数回退 `100`；只影响余额展示，额度校验、路由池加权与用量账本仍以光子计量 |

余额展示可在控制台「OpenAI 路由池 → OpenAI 兼容接入配置」中设置：选择「余额展示货币」并填写「每 1 元对应光子数」，点击「保存网关设置」后立即生效，无需重启。`GET /api/gateway/status` 的 `config` 返回有效值；`PUT /api/gateway/settings` 接受 `balanceCurrency` 与 `photonPerCny`，缺省字段保持原值，非法货币或非正数汇率返回 HTTP `400`，不修改已有配置。没有对应的环境变量。

也可编辑配置文件：先停止服务，再修改 `gateway` 节点，最后启动服务；运行中直接修改尚未加载的文件值，可能被后续管理台保存操作覆盖。

启用人民币展示时，在已有 `gateway` 节点中添加或修改以下字段（保留其余配置）：

```json
{
  "balanceCurrency": "CNY",
  "photonPerCny": 100
}
```

启用后，光子限额及未设限额的 Key 都返回 `CNY`，金额向上取整到分；`quota.photon_*` 和 `pool_total` 仍以光子计量。错误的 JSON、字段类型错误（例如把汇率写成字符串）或无法解码的数值会导致启动失败，不会回退默认值。

## `data/config.json` 示例

```json
{
  "host": "0.0.0.0",
  "port": 8788,
  "dataDir": "/data",
  "adminPassword": "change-me-strong-password",
  "userAgent": "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36",
  "proxyUrl": "",
  "desktopVersion": "0.11.0",
  "schedule": {
    "enabled": true,
    "timeHHMM": "08:15",
    "timezone": "Asia/Shanghai",
    "jitterMinutes": 15,
    "autoClaim": true,
    "autoRefresh": true
  },
  "taskDelaySec": 3,
  "cancelAfterMs": 450,
  "maxPdfSizeBytes": 26214400
}
```

## 桌面客户端兼容版本（`desktopVersion`）

`desktopVersion` 决定本服务复现哪一个桌面客户端版本的请求面；模型目录 tag、`x-scix-runtime`、`x-scix-execution`、检索与计费路径、镜像写入路径与 OTLP 资源属性均由该档案推导。可选集合来自内置注册表 `internal/desktopcompat/data/profiles.json`，只有 `status` 为 `verified` 的档案可以选中，默认版本为 `0.11.0`。

切换方式：在控制台「定时与设置 → 桌面客户端兼容版本」选择后点击「保存并热生效」，或调用：

```http
PUT /api/settings
Content-Type: application/json
Cookie: <管理员会话 Cookie>
```

```json
{ "desktopVersion": "0.10.26" }
```

校验失败（版本未核验或拼写错误）返回 HTTP `400` 且不修改任何配置。成功后立即生效，无需重启；模型目录缓存同时清空，下一次请求即按新档案装配。

环境变量 `BOHRIUM_DESKTOP_VERSION` 只在取值属于已核验档案时才覆盖配置文件；手工编辑 `config.json` 写入未核验版本时，启动阶段会打印告警并回退默认版本。两种回退都不影响服务可用性。

上游版本检测是只读的：后台每 6 小时探测一次，控制台与 `POST /api/desktop/check-update` 也可手动触发。发现更高版本时仅提示「未核验」，不会自动启用；必须按 `docs/UPSTREAM-CONTRACTS.md` 逐项核对接口并在注册表登记新档案后，该版本才会出现在下拉框中。
