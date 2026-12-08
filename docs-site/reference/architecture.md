# 系统架构

## 模块分层

```text
cmd/bohrium-club-auto/main.go   CLI 入口（serve / recon pull / recon diff / desktop list|diff|check / version）
├── internal/chromehttp/        Chrome UA / Client Hints 与流式传输客户端
├── internal/config/            环境变量 + data/config.json 原子配置管理
├── internal/store/             纯 Go SQLite（data/bohrium.db）：多账号、7 天会话绑定、光子账本、Responses 记录、日志
├── internal/desktopcompat/     go:embed 桌面兼容版本档案注册表、字段叠加合并与请求装配管线
├── internal/prompts/           go:embed 内嵌题库、100 篇文献目录、SciMaster 提示词与 16 项桌面 tools
├── internal/bohrium/           多账号 Client Manager、认证、每日任务（含桌面端任务）、资产、SciX LLM 与生图/搜索客户端
├── internal/openai/            OpenAI /v1/* 网关、余额加权路由池、Chat/Responses 双向桥接与生图/搜索接口
├── internal/scheduler/         多账号错峰随机签到、自动续期、签到后余额刷新与过期绑定清理
├── internal/recon/             线上前端静态资源抓取与 SHA-256 / 契约标记比对
├── internal/server/            管理员鉴权门禁、限流、REST API 与 SPA 托管
└── web/                        React + Vite + TypeScript + Tailwind CSS + shadcn/ui 前端工程（产物 web/dist 由 go:embed 嵌入）
```

## 数据流与路由机制

1. **多账号隔离**：每个账号在 SQLite `accounts` 表中持有独立 `brmToken` 与持久化 UUIDv4 `store_id`，调度与网关均按账号粒度隔离客户端实例。
2. **加权会话路由**：
   - 仅 `pool_enabled = 1` 且处于健康状态的账号参与 `/v1/*` 流量分配；
   - 新会话根据 `max(0, photon_balance + org_balance)` 线性比例加权抽签，并写入 `session_bindings`（硬上限 7 天，过期自动删除）；
   - 首包返回前遇到 401/402/账号移出池时自动重选其他健康账号并更新绑定。
3. **余额快照与结算估算**：`accounts.photon_balance` / `org_balance` / `balance_updated_at` 只由真实余额查询写入，`effective_balance` / `balance_estimated_at` 则由结算事件维护。`gateway_account_photon_runs` 以 `(account_id, run_id)` 为键记录每个上游轮次已计入的成本，因此按 key 的 `gateway_photon_runs` 不会把同一轮次跨 Key 重复计入余额。一次数值结算（`priced` 或 `settled`）后，`account_balance_refresh` 为该账号开启随机 3～10 分钟窗口，后续结算只合并不重置；到期时窗口原子消费一次，以 25% 概率异步实查该账号，剩下时间用「快照 − 已结算消耗」估算有效余额。`gateway_photon_requests.account_id` 在首次写入时锁定归属，使分析日志清理后的迟到结算仍能落到正确账号。没有实查基线的账号不做任何扣减，也不因此进入路由权重。
4. **前后端构建**：前端开发期在 `web/` 内使用 Vite 热更新并代理后端接口；构建期先生成 `web/dist`，再由 `web/embed.go` 打包为单文件 Go 二进制。
5. **桌面兼容版本档案**：`internal/desktopcompat/data/profiles.json` 以 `go:embed` 内嵌，`base` 存放全部版本共享的协议、遥测与更新器基线，`profiles[]` 只覆盖有差异的字段。运行期所有桌面端请求（模型目录 tag、`x-scix-runtime`、`x-scix-execution`、检索前缀、计费与镜像路径、OTLP 资源属性）都从当前生效档案读取。版本只能在已核验档案之间切换：`PUT /api/settings` 对未核验值返回 HTTP `400`，环境变量与手改配置只告警并回退默认版本，控制台下拉框只列出可选档案。切换后立即清空模型目录缓存，下一次请求即按新档案装配。后台每 6 小时以只读方式探测上游更新清单，新版本仅作提示，必须本地核验并登记档案后才可选择。

## 上游接口契约

| 上游域名 | 用途 | 关键校验说明 |
| --- | --- | --- |
| `club.bohrium.com` | 每日任务列表 `/api/plaza/tasks`、领取 `/api/plaza/tasks/claim`、社区会话 `/api/platform/session` 与 `/api/enroll` | 携带 `Cookie: brmToken=...`、`Origin`、`Referer` 与 `X-Plaza-Daily-Task-Gateway: production` |
| `platform.bohrium.com` | 微信扫码、OAuth 授权、验证码与密码登录 | `/api/account/wechat/*`、`/api/account/oauth_url`、`/api/oauth/verify` 等；微信扫码（含手机号绑定）与第三方 OAuth 保持桌面渠道 `channel=scix-desktop`，验证码与密码登录使用 Web 渠道 `channel=pc`，其 `Referer` 为不带查询参数的 `/login`；控制台的官方登录入口为 `/login?lang=en-us`，仅指定登录页语言，不附加 `business`、`channel`、`client_capabilities` 等渠道与埋点参数；桌面客户端专用的 `parent_origin`、`redirect`、`insLogoUrl` 等参数在浏览器标签页中无意义，不应发送 |
| `www.bohrium.com` | 账号资料、光子与配额查询、文献上传、`refresh_token` 及 SciX LLM/生图/搜索接口 | Web 接口使用浏览器 UA；`/scix/llm/*` 使用桌面端原生头 `x-scix-runtime: scix_local` 与 `x-scix-execution`；`/scix/search/*` 使用五字段 `x-scix-service-execution`；桌面客户端版本检测读取 `/api/scix/updater/prod/latest.json`，只读不下载 |
| `sb-cloud.dp.tech` | Reader 登记、Web 端聊天、任务事件上报 `query-events` 与工作流取消 `/cancel` | `Authorization: Bearer <brmToken>` |
| `cdn.bohrium.com` | 匿名桌面发布清单 `releases.json`，作为更新检测的兜底来源 | 公开对象存储，永不携带 `Authorization`；仅在前一个来源不可用时读取版本号 |
