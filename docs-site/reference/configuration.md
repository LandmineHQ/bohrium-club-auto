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
| `BOHRIUM_GATEWAY_ENABLED` | `true` | 是否开启 OpenAI 兼容 `/v1/*` API 网关 |
| `BOHRIUM_API_KEYS` | 首次启动自动生成 `sk-brm-...` | 逗号分隔的 OpenAI 网关 API Key 列表 |
| `BOHRIUM_GATEWAY_DEFAULT_MODEL` | `dspro-high` | 请求未指定 `model` 时的默认模型 |
| `BOHRIUM_GATEWAY_ALLOW_NO_AUTH` | `false` | 是否允许免 Key 访问 `/v1/*`（仅限可信内网） |
| `BOHRIUM_GATEWAY_CORS_ORIGINS` | `*` | `/v1/*` 响应的 `Access-Control-Allow-Origin` |
| `BOHRIUM_GATEWAY_PREFLIGHT` | `true` | 是否在用户轮次开始前调用 `/billing/preflight`（同轮工具续接归入原轮次，不重复预检；仅新轮次重新准入） |
| `BOHRIUM_GATEWAY_SCIMASTER_PROMPT` | `true` | 是否在主模型请求中自动前置 Bohrium 客户端原生 SciMaster 系统提示词（关闭后纯透传原始 Prompt） |
| `BOHRIUM_GATEWAY_SESSION_MIRROR` | `true` | 是否同步写入只读会话镜像 |
| `BOHRIUM_GATEWAY_SESSION_TITLE` | `true` | 是否在会话首轮自动生成标题（计入同轮光子） |
| `BOHRIUM_GATEWAY_OTLP_TRACES` | `true` | 是否开启 OTLP 请求与工具轨迹上报 |
| `BOHRIUM_GATEWAY_RETENTION_DAYS` | `180` | OpenAI 用量看板 SQLite 记录保留天数（范围 1–3650，超过自动清理） |

### 仅 `data/config.json` 的网关配置项

| 键 | 默认 | 说明 |
| --- | --- | --- |
| `gateway.modelEnabled` | `{}` | 逐模型启用开关（键为规范模型 ID） |
| `gateway.modelAliases` | `{}` | 模型 ID 映射：`{"<规范模型 ID>": "<对外模型 ID>"}`。映射名会成为 `/v1/models` 暴露的 model id 并可直接调用，响应体也回传映射名，向 upstream 始终请求规范 ID；原 ID 保持可用。留空即不启用 |

## `data/config.json` 示例

```json
{
  "host": "0.0.0.0",
  "port": 8788,
  "dataDir": "/data",
  "adminPassword": "change-me-strong-password",
  "userAgent": "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36",
  "proxyUrl": "",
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
