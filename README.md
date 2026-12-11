# bohrium-club-auto

自托管多账号调度与 API 代理服务，包含内置 Web 管理控制台、定时任务调度器、本地 SQLite 存储以及 OpenAI 兼容 `/v1/*` 接口层。

文档目录见 [`docs-site/`](docs-site/)。

---

## 使用方式

### 1. Docker Compose

```yaml
services:
  bohrium-club-auto:
    image: ghcr.io/landminehq/bohrium-club-auto:latest
    container_name: bohrium-club-auto
    restart: unless-stopped
    ports:
      - "8788:8788"
    environment:
      BOHRIUM_HOST: "0.0.0.0"
      BOHRIUM_PORT: "8788"
      BOHRIUM_DATA_DIR: "/data"
      TZ: "Asia/Shanghai"
      BOHRIUM_ADMIN_PASSWORD: "replace-with-a-strong-password"
    volumes:
      - bohrium-club-auto-data:/data

volumes:
  bohrium-club-auto-data:
```

启动服务：

```bash
docker compose up -d
docker compose logs -f bohrium-club-auto
```

本地源码构建镜像（`Dockerfile` 只打包已编译的 Linux 成品，需先生成 `web/dist` 与两个 Linux 二进制）：

```bash
npm ci --prefix web
npm run build --prefix web
mkdir -p dist/linux-x64 dist/linux-arm64
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w -X main.Version=dev" \
  -o dist/linux-x64/bohrium-club-auto ./cmd/bohrium-club-auto
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w -X main.Version=dev" \
  -o dist/linux-arm64/bohrium-club-auto ./cmd/bohrium-club-auto
docker compose up -d --build
```

### 2. 二进制运行

从 Release 下载对应平台压缩包解压后运行：

```bash
tar -xzf bohrium-club-auto-linux-x64.tar.gz
chmod +x bohrium-club-auto
BOHRIUM_ADMIN_PASSWORD="replace-with-a-strong-password" ./bohrium-club-auto
```

Windows 直接运行 `bohrium-club-auto.exe`。默认监听 `http://127.0.0.1:8788/`，持久化数据位于 `./data`（可通过 `BOHRIUM_DATA_DIR` 修改）。

### 3. 首次初始化

1. 访问 `http://127.0.0.1:8788/`，输入 `BOHRIUM_ADMIN_PASSWORD`（未设置时首次启动会自动生成并输出到日志与 `data/config.json`）。
2. 点击 **添加 / 登录账号**，支持微信扫码、第三方 OAuth、验证码、密码或导入 `brmToken`；微信扫码若需绑定手机号，可在弹窗内完成图形验证与短信验证（临时绑定会话 10 分钟有效，服务重启后需重新扫码）。
3. 在「多账号与签到」查看账号余额、每日任务与随机波动签到计划；如需将该账号纳入 `/v1/*` 路由，前往「OpenAI 路由池」手动拖入右侧路由池。账号表首列支持多选，可对选中账号批量签到、续期、导出或删除；「导入账号」与「导出全部」以两列 CSV（`备注,Token`）完成批量迁移。

---

## 功能说明

- **多账号管理与持久化**：使用纯 Go SQLite（`data/bohrium.db`，WAL 模式）存储多账号凭据、独立 `storeId`、余额快照、会话绑定与执行日志，支持旧版 `state.json` / `responses.json` 自动迁移；账号表支持多选后批量签到、续期、删除，以及两列 CSV（`备注,Token`）的批量导入与导出——导入先在预览中解析 UID、昵称、有效期并标注「新增 / 将更新」，二次确认后才写入数据库（新账号仍默认不入池）。
- **随机波动定时签到**：支持全部 4 项每日任务（Web 端、桌面端协议任务、文献阅读、学术写作），每个账号按日期计算独立错峰执行槽位，并自动维护 Token 续期。
- **OpenAI 兼容路由池**：
  - 新账号默认不入池，需在控制台手动拖入后才承接 `/v1/*` 流量；
  - 新会话按有效余额比例（个人光子 + 组织余额）加权抽签分配账号，并在 SQLite 中缓存绑定关系，最长保留 7 天后自动清理；
  - 首包前遇到 401/402 自动冷却并切换池内其他可用账号重试；
  - 独立「API Key 管理」页支持每 Key 默认模型、模型白名单、滑动 60 秒速率、在途并发、RFC3339 有效期、Token 额度（累计/每日）或光子积分限额（累计 `photonQuota` 与每日 `dailyPhotonQuota`，两者可共存但与 Token 额度互斥）及密钥轮换；
  - 支持 `/v1/models`、`/v1/user/balance`（CC Switch 通用余额模板，Token 限额按 `TOKEN` 返回，其余 Key 默认返回 `PHOTON`，在控制台选择 CNY（`gateway.balanceCurrency`）后返回折算金额（默认 100 光子 = 1 元），未设限额时余额取自路由池）、`/v1/chat/completions`、`/v1/responses` 及 `chat_completions` / `responses` 双向兼容桥接；
  - 支持同步 `POST /v1/images/generations`（Base64 生图）与 `POST /v1/images/edits`（multipart 文件或 Base64 data URL 编辑，最多 5 张参考图），并支持工具格式的 `POST /v1/tools/search`（网页搜索，复用账号池与轮次光子结算）与 `POST /v1/tools/fetch`（抓取公网网页正文）；以上服务仅允许光子额度或未设消费额度的 Key 调用；
  - 支持轮次级光子结算与用量追踪（工具续跑同轮计费、同 Key 同轮仅累计一次），以及可选的会话镜像、首轮标题与 OTLP 轨迹上报（可通过环境变量分别开关）。
- **资产与前端检测**：聚合展示光子余额、即将过期批次、流水、配额与知识库存储容量；提供 `recon pull` / `recon diff` 检测上游前端资源变化。
- **桌面兼容版本档案**：上游客户端版本标识集中于内置档案注册表，系统设置中只能在已核验版本之间热切换；后台每 6 小时只读检测上游版本，发现新版本仅作提示、不自动启用，`desktop list` / `desktop diff` / `desktop check` 提供同等的命令行能力。
- **双通道 TLS 指纹**：Web 通道（登录、社区签到、计费查询、文献上传）使用 uTLS 的 `HelloChrome_133` 预设搭配 `Chrome/136` UA；桌面原生通道（`scix/llm/*`、托管检索、镜像与 OTLP）使用手工构造的 reqwest-rustls ClientHello，且不发送 Chrome UA / `Sec-CH-UA*` / `Accept-Language`。两个通道各自维护连接池，证书校验、HTTP/2 协商、代理与流式取消语义均保持不变。
- **按账号持久化设备档案**：每个账号在创建时从已核验预设中随机抽取一套设备标识（桌面 Chrome UA、屏幕宽高、内存）并写入 SQLite；升级前已存在的账号回填为升级前实际一直在发送的 UA 与 `1920×1080`/`8GB`，不会因升级而突变。控制台账号行的「设备」按钮可逐项编辑分辨率与内存，并从 Chrome for Testing 官方版本目录生成的 Windows/macOS 规范 UA 中选择 User-Agent；「重新随机」只把候选写入弹窗草稿，只有点击「保存」才会落库、刷新该账号缓存客户端并作用于后续请求，关闭弹窗即丢弃草稿。保存仅写入设备档案与更新时间，不动入池状态、`storeId`、余额与 7 天会话绑定。

---

## 程序架构

```mermaid
flowchart LR
    WebUI["Web 控制台<br/>React + Vite + shadcn/ui (web/dist)"] --> Server["HTTP 服务<br/>internal/server"]
    Client["OpenAI 客户端"] -->|"Bearer API Key"| GW["OpenAI 路由池<br/>internal/openai"]
    Server --> GW
    Server --> Sched["多账号调度器<br/>internal/scheduler"]
    Server --> Recon["前端比对<br/>internal/recon"]
    GW --> Brm["上游客户端管理器<br/>internal/bohrium"]
    Sched --> Brm
    Server --> Brm
    Brm --> HTTP["HTTP 传输层<br/>internal/chromehttp"]
    Server --> Store[("SQLite data/bohrium.db<br/>+ data/config.json")]
    Brm --> Store
```

### 目录结构

```text
cmd/bohrium-club-auto/   CLI 入口（serve / recon pull / recon diff / desktop list|diff|check / version）
internal/chromehttp/     HTTP 客户端、uTLS 双通道指纹与流式传输封装
internal/config/         config.json 持久化与环境变量覆盖
internal/deviceprofile/  按账号持久化的设备档案（预设、规范 UA 校验、Chrome for Testing 版本目录与随机抽取）
internal/store/          纯 Go SQLite（多账号、7 天会话绑定、Responses 记录、日志）
internal/desktopcompat/  桌面客户端兼容版本档案注册表与请求装配管线（go:embed）
internal/prompts/        内置题库、文献目录与桌面端工具定义（go:embed）
internal/bohrium/        多账号认证、任务执行、余额资产与上游协议客户端
internal/openai/         /v1/* 网关、余额加权路由与协议桥接
internal/scheduler/      多账号错峰调度、自动续期与过期绑定清理
internal/recon/          前端资源快照与契约比对
internal/server/         管理员鉴权、管理 API 与内置 SPA 托管
web/                     React + Vite + TypeScript + Tailwind CSS + shadcn/ui 前端工程
docs-site/               VitePress 文档工程
.github/workflows/       构建与发布工作流
```

---

## 配置说明

配置持久化于 `data/config.json`（参见 [`config/config.example.json`](config/config.example.json)），主要环境变量：

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `BOHRIUM_HOST` | `0.0.0.0` | 监听地址 |
| `BOHRIUM_PORT` | `8788` | 监听端口 |
| `BOHRIUM_DATA_DIR` | `data`（容器内 `/data`） | 数据目录（`config.json`、`bohrium.db`、`pdfs/`、`custom_pdfs/`） |
| `BOHRIUM_ADMIN_PASSWORD` | 首次启动自动生成 | 控制台与管理 API 密码 |
| `BOHRIUM_SESSION_SECRET` | 首次启动自动生成 | 管理员 Cookie 签名密钥 |
| `BOHRIUM_SCHEDULE_ENABLED` | `true` | 是否开启每日定时调度 |
| `BOHRIUM_SCHEDULE_TIME` | `08:15` | 每日起始基准时间（`HH:MM`） |
| `BOHRIUM_SCHEDULE_TZ` | `Asia/Shanghai` | 调度时区 |
| `BOHRIUM_PROXY` | 空 | 可选出站代理 |
| `BOHRIUM_DESKTOP_VERSION` | `0.11.7` | 桌面兼容版本；仅接受已核验档案，未核验值告警后回退默认版本 |
| `BOHRIUM_GATEWAY_ENABLED` | `true` | 是否开启 `/v1/*` 网关 |
| `BOHRIUM_API_KEYS` | 自动生成 | 逗号分隔的 `/v1/*` API Key |
| `BOHRIUM_GATEWAY_DEFAULT_MODEL` | `dspro-high` | 默认模型 |
| `BOHRIUM_GATEWAY_ALLOW_NO_AUTH` | `false` | 是否允许无 Key 访问 `/v1/*` |
| `BOHRIUM_GATEWAY_PREFLIGHT` | `true` | 每轮对话前执行计费预检（同轮后续调用不重复预检） |
| `BOHRIUM_GATEWAY_SCIMASTER_PROMPT` | `true` | 主模型前置系统提示词开关 |
| `BOHRIUM_GATEWAY_SESSION_MIRROR` | `true` | 是否同步写入只读会话镜像 |
| `BOHRIUM_GATEWAY_SESSION_TITLE` | `true` | 是否在会话首轮自动生成标题（计入同轮光子） |
| `BOHRIUM_GATEWAY_OTLP_TRACES` | `true` | 是否开启 OTLP 请求与工具轨迹上报 |
| `BOHRIUM_GATEWAY_RETENTION_DAYS` | `180` | OpenAI 用量看板数据保留天数（1–3650） |
| `BOHRIUM_LOG_LEVEL` | `info` | 进程日志级别（`debug`/`info`/`warn`/`error`），JSON 结构化输出 |

---

## API 列表

### 管理接口（`/api/*`）

鉴权方式：登录后自动下发的 `HttpOnly` Cookie，或请求头 `X-Admin-Password: <password>`。

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| `GET` | `/healthz` | 健康检查（免鉴权） |
| `POST` | `/api/auth/login` / `logout` | 管理员登录与登出 |
| `GET` | `/api/overview` | 控制台总览（账号列表、调度状态、日志）；只读 SQLite 快照与结算估算，不触发上游请求 |
| `GET` | `/api/accounts` | 多账号列表与汇总 |
| `PATCH` / `DELETE` | `/api/accounts/{id}` | 修改备注/签到开关/路由池状态，或删除账号 |
| `POST` | `/api/accounts/{id}/refresh-balance` | 手动查询单个账号的光子/组织余额并落库 |

余额实查除手动点击、账号详情与签到完成之外，仅有一条由结算驱动的例外：当一条真实的 `billing/sessions` 数值（`priced` 或 `settled`）落账后，为该账号开启一个随机 3～10 分钟窗口；窗口内后续结算只合并不重置计时，到点后窗口只被消费一次，并以 25% 的概率对该账号发起一次异步余额查询，未抽中即丢弃。其余时间控制台以「实查快照 − 已结算消耗」估算有效余额合计，并标注「估算」；个人光子与组织余额两列始终是最后一次实查快照，`balanceUpdatedAt` 也只表示实查时间，估算另记 `balanceEstimatedAt`。每日桌面任务（Task #2）只发起流并立即取消，不调用 `rounds/finish`，因此不产生可结算金额，也不在该机制内。
| `POST` | `/api/accounts/run-all` | 立即触发全部启用签到的账号执行每日任务 |
| `POST` | `/api/accounts/batch/checkin` | 异步顺序执行选中账号的每日任务；暂停或缺少凭据的账号按「已跳过」返回 |
| `POST` | `/api/accounts/batch/refresh-token` | 批量续期选中账号 Token 并同步资料 |
| `POST` | `/api/accounts/batch/delete` | 批量删除选中账号并清理其路由绑定 |
| `POST` | `/api/accounts/export` | 按 `accountIds` 导出 CSV（空数组或空请求体表示全部账号），返回含完整 Token 的 `csv` 字段 |
| `POST` | `/api/accounts/import/preview` | 解析粘贴的 CSV 并查询账号资料，不写入数据库、不绑定社区 |
| `POST` | `/api/accounts/import` | 确认后逐行导入账号；新账号默认不入池；行级错误彼此隔离，CSV 结构错误终止后续扫描，非空备注覆盖旧备注 |
| `POST` | `/api/accounts/{id}/refresh-token` | 手动续期指定账号 Token 并同步资料 |
| `POST` | `/api/accounts/{id}/tasks/{claim-all,claim,run,run-all}` | 领取或执行指定账号的每日任务 |
| `GET` | `/api/accounts/{id}/benefits/client-login` | 查询一次性客户端首登礼包状态（活动期 / 首登 / 是否已发放），附当前会员等级与光子额度（上游标记不展示时省略）；只读展示，不做领取 |
| `PUT` | `/api/accounts/{id}/device-profile` | 覆盖指定账号的设备档案（UA、屏幕宽高、内存），返回 `{ok, account}`；校验失败或含未知字段返回 `400`，账号不存在返回 `404`；成功后使该账号的缓存客户端失效。User-Agent 只接受 `Chrome/<主版本>.0.0.0` 的 Windows/macOS 规范简化形式（主版本 133–136），且与已存值不同时必须属于当前 Chrome 版本目录 |
| `POST` | `/api/accounts/{id}/device-profile/randomize` | 生成一套随机设备档案候选并返回 `{ok, profile, persisted:false, requiresSave:true}`；不写库、不改 `updated_at`、不刷新缓存客户端，只有随后的 `PUT` 才应用 |
| `GET` | `/api/device-profile/chrome-versions` | 返回可选桌面 Chrome 身份：`{ok, timestamp, source, stale, warning?, options[{version, revision, platform, major, userAgent}]}`。数据取自 Chrome for Testing `known-good-versions.json`，缓存 1 小时；刷新失败时返回上次成功目录（`stale:true`）或内置预设（`source:"fallback"`）。`version`/`revision` 是 CfT 构建元数据，`userAgent` 是真实的 `Chrome/<主版本>.0.0.0` 形式 |
| `POST` | `/api/bohrium/wechat/qr` & `GET /api/bohrium/wechat/poll` | 微信二维码登录与轮询；需绑定时返回临时 `bindingId` 与到期时间。申请二维码时抽取的设备档案以 `sceneId` 为键暂存 15 分钟，后续轮询与手机号绑定均复用同一套值 |
| `POST` | `/api/bohrium/wechat/binding/code` | 为本次扫码的绑定会话发送手机号验证码（需人工图形验证票据） |
| `POST` | `/api/bohrium/wechat/binding/complete` | 提交短信验证码完成微信手机号绑定并保存登录态 |
| `POST` | `/api/bohrium/oauth/url` & `oauth/verify` | 第三方 OAuth 登录 |
| `POST` | `/api/bohrium/captcha/prepare` | 获取登录图形验证码初始化参数（供控制台弹出官方腾讯云人机验证组件） |
| `POST` | `/api/bohrium/code/send` & `login/code` | 手机/邮箱验证码登录（支持传入人工验证票据） |
| `POST` | `/api/bohrium/login/password` & `login/token` | 密码登录（支持传入人工验证票据）或导入 `brmToken` |
| `GET` / `PUT` | `/api/settings` | 读取与更新调度及运行参数；`desktopVersion` 仅接受已核验档案 |
| `GET` | `/api/desktop/version` | 桌面兼容版本当前生效档案、可选档案与最近一次上游检测结果 |
| `POST` | `/api/desktop/check-update` | 只读检测上游桌面客户端版本，结果落 SQLite；不会启用未核验版本 |
| `GET` | `/api/logs` | 查询 SQLite 执行日志（支持 `accountId`、`limit`） |
| `GET` / `POST` | `/api/recon/{status,pull,diff}` | 前端快照状态、拉取基线与漂移检测 |
| `GET` / `PUT` | `/api/gateway/{status,settings,pool}` | 网关状态、配置（含数据保留天数）与路由池成员调整 |
| `GET` / `POST` | `/api/gateway/analytics`、`analytics/logs`、`analytics/purge` | 按时间/Key/模型/账号聚合 Token 看板、详细调用记录分页检索（含推理强度/端点/桥接/计费策略/首字 TTFT/IP/UA/错误来源与环节）与手动清理 |
| `GET` | `/api/gateway/analytics/error/{requestId}` | 读取单次失败请求留存的入站快照、上游载荷/响应与故障转移链路 |
| `GET` / `DELETE` | `/api/gateway/bindings` & `bindings/{hash}` | 查询、解绑或清空 7 天会话绑定 |
| `GET` / `POST` / `PATCH` / `DELETE` | `/api/gateway/keys` & `keys/{id}` | 管理 `/v1/*` API Key、模型/速率/并发/有效期与 Token（累计/每日）或光子积分（累计/每日）限额策略及用量（两类额度互斥）；`POST keys/{id}/regenerate` 轮换密钥 |
| `POST` | `/api/gateway/{models/refresh,preflight,playground}` | 刷新模型目录、额度预检与在线调试 |

### OpenAI 兼容接口（`/v1/*`）

鉴权方式：`Authorization: Bearer <api-key>`（或 `x-api-key`）。

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| `GET` | `/v1/models` | 获取可用模型目录 |
| `GET` | `/v1/models/{id}` | 查询单个模型信息 |
| `GET` | `/v1/user/balance` | CC Switch 通用余额接口；Token 限额返回 `TOKEN`，其余 Key 默认返回 `PHOTON`，可用 `gateway.balanceCurrency: "CNY"` 切换为人民币折算余额（默认 100 光子 = 1 元） |
| `POST` | `/v1/chat/completions` | Chat Completions（支持流式 SSE、tools、reasoning、vision） |
| `POST` | `/v1/responses` | Responses API（支持流式 SSE、`previous_response_id` 链式上下文） |
| `POST` | `/v1/images/generations` | 同步 Base64 生图（`gpt-image-2.5-flare` / `gpt-image-2.5-sunburst`，`n=1`、`size=auto`） |
| `POST` | `/v1/images/edits` | 同步 Base64 图像编辑（OpenAI `multipart/form-data` 或桌面客户端 JSON `images[].image_url`，最多 5 张参考图） |
| `POST` | `/v1/tools/search` | 工具格式 JSON 网页搜索（仅光子额度或未设消费额度的 Key） |
| `POST` | `/v1/tools/fetch` | 抓取公网网页并返回标题与 Markdown 正文 |
| `GET` / `DELETE` | `/v1/responses/{id}` | 查询或删除已保存的响应记录 |
| `GET` | `/v1/responses/{id}/input_items` | 查询指定响应的输入条目 |

---

## 本地开发与构建

```bash
# 1. 安装并构建 React + Vite + shadcn/ui 前端（产物输出到 web/dist，供 Go embed 嵌入）
npm ci --prefix web
npm run build --prefix web

# 开发模式下可同时运行后端与前端热更新（Vite 自动代理 /api /v1 /healthz 到 127.0.0.1:8788）
npm run dev --prefix web

# 2. Go 检查、测试与静态编译
go vet ./...
go test ./...
mkdir -p dist/linux-x64
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.Version=dev" -o dist/linux-x64/bohrium-club-auto ./cmd/bohrium-club-auto

# 3. 本地镜像（需 dist/linux-x64 与 dist/linux-arm64 成品，Dockerfile 不再编译源码）
docker build -t bohrium-club-auto:local .

# 4. 文档站本地预览与构建
npm ci --prefix docs-site
npm run dev --prefix docs-site
npm run build --prefix docs-site
```

更多编译与发布细节见 [`docs/BINARY-BUILDS.md`](docs/BINARY-BUILDS.md)。

## License

MIT — see [LICENSE](LICENSE).
