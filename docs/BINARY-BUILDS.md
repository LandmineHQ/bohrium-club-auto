# 前端、二进制与 Docker 构建说明

> 相关文件：`web/`、`Dockerfile`、`docker-compose.yml`、`docker-compose.ghcr.yml`、`.github/workflows/*.yml`。

## 1. 本地构建

项目由 React + Vite + TypeScript + shadcn/ui 前端（`web/`）与 Go 1.24 后端组成。构建二进制前需先生成 `web/dist/`（由 `web/embed.go` 打包进静态单文件）：

```bash
# 1. 构建前端
npm ci --prefix web
npm run build --prefix web

# 2. 编译 Linux 成品（Dockerfile 只打包这些成品，不再编译源码）
mkdir -p dist/linux-x64 dist/linux-arm64
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w -X main.Version=v0.1.0" \
  -o dist/linux-x64/bohrium-club-auto ./cmd/bohrium-club-auto
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w -X main.Version=v0.1.0" \
  -o dist/linux-arm64/bohrium-club-auto ./cmd/bohrium-club-auto

# 3. 本地运行镜像
docker build --build-arg APP_VERSION=local -t bohrium-club-auto:local .
```

注：`web/dist/.gitkeep` 用于确保未执行前端构建时 `go test ./...` 也能直接通过编译。

## 2. Docker 运行时镜像

`Dockerfile` 只保留 `alpine:3.20` 运行时阶段：按 `TARGETARCH` 从 `dist/linux-x64` 或 `dist/linux-arm64` 复制已编译的静态二进制，再添加 `ca-certificates`、`tzdata`、非 root 用户与 healthcheck。构建前必须先准备 `web/dist` 与两个 Linux 成品；镜像内不运行 Node、Go 或任何源码编译。

```bash
docker build --build-arg APP_VERSION=local -t bohrium-club-auto:local .
docker compose up -d --build
```

## 3. CI 构建

`.github/workflows/ci.yml` 在 push `main`、PR 与手动触发时执行，是唯一的构建入口；它不监听任何版本 tag：

```text
typecheck ─┐
web-build ─┼─> binaries（5 平台原生冒烟）─> image（双架构 OCI）─> summary
go-check ──┘
```

- `typecheck`：`npm run typecheck`（TypeScript 项目引用检查）。
- `web-build`：前端单元测试 + `vite build`，上传 1 天有效的 `web-dist`，并输出 `web/dist/index.html` 的 SHA256，供下游比对前端产物。
- `go-check`：`go vet ./...` 与 `go test -race ./...`；会自行构建前端以满足 `go:embed`。
- `binaries`：五平台矩阵（`windows-x64`、`linux-x64`、`linux-arm64`、`darwin-x64`、`darwin-arm64`）编译 `ci-<完整 SHA>`，在本机执行 `version`、`/healthz`、SPA 资源与管理员 401/200 冒烟。每个矩阵上传 90 天的 `bohrium-club-auto-<platform>` artifact，包含二进制、`RUN-README.txt` 与 `build-metadata.json`。
- `image`：仅当 typecheck、web-build、go-check 和全部平台成功后运行；下载 `bohrium-club-auto-linux-x64`、`bohrium-club-auto-linux-arm64`，校验元数据与 `web_dist_sha256`，用 Buildx 导出含 `linux/amd64`、`linux/arm64` 的 OCI archive，并以 `skopeo` 校验 index、加载 amd64 镜像做容器级 HTTP/SPA/鉴权冒烟。上传 90 天的 `bohrium-club-auto-image-oci`（`bohrium-club-auto.oci.tar` + `build-metadata.json`）。
- `summary`：即使上游失败也运行，输出各阶段结果表；任一阶段非 success 时该 job 失败，不会把失败构建显示为通过。

`build-metadata.json` 至少包含完整 `commit`、`run_id`、`run_attempt`、`platform`、`version`、二进制 SHA256 与 `web_dist_sha256`。发布流程以这些字段与 CI run 的 `head_sha` 互相校验，不使用短 SHA 或摘要猜测。

## 4. 发布工作流

| Workflow | 触发方式 | 流程说明 |
| --- | --- | --- |
| `.github/workflows/publish-binaries.yml` | `v*` tag push / 手动 | 一次性定位 tag commit 已成功的 `ci` main push run → 下载五平台 90 天 artifact → 校验 commit/run/hash → 打包 `.zip`/`.tar.gz` → 直接创建公开 GitHub Release（资产 SHA256 由 GitHub 提供） |
| `.github/workflows/publish-docker-image.yml` | `v*` tag push / 手动 | 一次性定位同一 `ci` run → 下载 OCI archive → 校验双架构 index → `skopeo copy --all` 推送 GHCR |
| `.github/workflows/deploy-docs.yml` | Push (`docs-site/**`) / 手动 | 构建 VitePress 文档并部署至 GitHub Pages |

两个发布流程都只消费 CI 成品，不重新编译。版本 tag 只用于发布：由 `.github/scripts/resolve-ci-run.mjs` 把 tag（含 annotated tag）解析为最终 commit，再一次性查询该 commit 的 `ci` main push run，按 workflow、路径、`push` 事件、`head_branch=main` 与完整 `head_sha` 严格匹配。自动发布不轮询也不等待，该 commit 尚无成功 CI 时立即失败；手动发布必须提供该 commit 已成功 `ci` run 的 `ci_run_id`，同样不会自动寻找替代 run。

发布规则：

- **手动版本**：任意合法 Docker tag（以字母/数字/`_` 开头，仅含字母、数字、`.`、`_`、`-`，最长 128）；自动触发仅 `v*`，也仅这类 tag 自动发布。手动发布必须同时填写已成功 `ci` run 的 `ci_run_id`。
- **Release 资产校验**：Release 只上传五个平台压缩包，不再生成汇总的 `SHA256SUMS.txt`；每个资产的 SHA256 由 GitHub 在 API 的 `digest` 字段提供。发布前的完整性由 CI artifact 内的 `build-metadata.json`（二进制 SHA256、run id、完整 commit）约束。
- **GitHub Release**：默认直接发布，不经过 draft；自动与手动默认都是正式 Release，tag 含 `-`（如 `v0.0.1-beta31`）也不会自动标记 pre-release，只有手动勾选 `prerelease` 才标记。已存在 Release 时直接失败，不覆盖或改附件。
- **GHCR**：`also_latest` 默认勾选。版本 tag 不可覆盖（已存在则失败）；`latest` 是滚动标签，显式勾选时允许覆盖。版本 tag 的查询通过 GHCR Registry manifest 状态区分 `200`/`404`，其他状态一律失败。
- **并发防错**：在下载与创建 Release/推送镜像前重新检查已存在状态，避免同时启动的另一发布抢先创建。

## 5. 支持平台

| 平台 | 原生构建 / 冒烟 Runner | CI artifact | Release 资产 |
| --- | --- | --- | --- |
| Windows x64 | `windows-latest` | `bohrium-club-auto-windows-x64` | `bohrium-club-auto-windows-x64.zip` |
| Linux x64 (static) | `ubuntu-latest` | `bohrium-club-auto-linux-x64` | `bohrium-club-auto-linux-x64.tar.gz` |
| Linux arm64 (static) | `ubuntu-24.04-arm` | `bohrium-club-auto-linux-arm64` | `bohrium-club-auto-linux-arm64.tar.gz` |
| macOS Intel | `macos-15-intel` | `bohrium-club-auto-darwin-x64` | `bohrium-club-auto-darwin-x64.tar.gz` |
| macOS Apple Silicon | `macos-15` | `bohrium-club-auto-darwin-arm64` | `bohrium-club-auto-darwin-arm64.tar.gz` |
