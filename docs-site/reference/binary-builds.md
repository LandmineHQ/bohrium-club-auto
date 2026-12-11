# 前端与二进制构建

## 1. 本地完整构建

前端源码位于 `web/`（React + Vite + TypeScript + Tailwind CSS + shadcn/ui），编译产物输出到 gitignored 的 `web/dist/`（仓库仅保留 `web/dist/.gitkeep` 占位文件）。

```bash
# 1. 构建前端静态资源
npm ci --prefix web
npm run build --prefix web

# 2. 编译静态单文件 Go 二进制（CGO_ENABLED=0）
mkdir -p dist/linux-x64 dist/linux-arm64
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w -X main.Version=dev" \
  -o dist/linux-x64/bohrium-club-auto ./cmd/bohrium-club-auto
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w -X main.Version=dev" \
  -o dist/linux-arm64/bohrium-club-auto ./cmd/bohrium-club-auto

# 运行时镜像（只打包上述成品，不编译源码）
docker build --build-arg APP_VERSION=dev -t bohrium-club-auto:local .
```

开发调试时可开启后端 `serve` 后启动 Vite 开发服务器（默认代理 `/api`、`/v1`、`/healthz` 至 `http://127.0.0.1:8788`）：

```bash
npm run dev --prefix web
```

## 2. CI 与发布工作流

`ci.yml` 是唯一构建入口；两个发布工作流只下载并发布该 commit 已成功 CI 的产物，不再编译，也不等待 CI。

| Workflow | 触发方式 | 流程说明 |
| --- | --- | --- |
| `.github/workflows/ci.yml` | Push `main` / PR / 手动 (`workflow_dispatch`) | Typecheck、前端测试+Vite 构建、Go `vet` + `test -race` 并行 → 5 平台原生二进制与 HTTP 冒烟 → 双架构 OCI 镜像 → 汇总；不识别任何版本 tag |
| `.github/workflows/publish-binaries.yml` | Push `v*` tag / 手动 | 一次性定位 tag commit 已成功的 `ci` run → 下载 5 平台 artifact（90 天）→ 校验 commit/run/hash → 打包 `.zip`/`.tar.gz` → 直接创建公开 Release（资产 SHA256 由 GitHub 提供） |
| `.github/workflows/publish-docker-image.yml` | Push `v*` tag / 手动 | 一次性定位同一 `ci` run → 下载 `bohrium-club-auto-image-oci` → 校验双架构 index → `skopeo copy --all` 推送 GHCR |
| `.github/workflows/deploy-docs.yml` | Push (`docs-site/**`) / 手动 | 构建 VitePress 文档并部署至 GitHub Pages |

### CI 产物

- 五平台 artifact：`bohrium-club-auto-windows-x64`、`bohrium-club-auto-linux-x64`、`bohrium-club-auto-linux-arm64`、`bohrium-club-auto-darwin-x64`、`bohrium-club-auto-darwin-arm64`，各含二进制、`RUN-README.txt`、`build-metadata.json`，保留 90 天。
- 镜像 artifact：`bohrium-club-auto-image-oci`，含 `linux/amd64`、`linux/arm64` 的 OCI archive 与构建元数据，保留 90 天。
- 所有二进制版本为 `ci-<完整 commit SHA>`；镜像只消费 `linux-x64`、`linux-arm64` 成品，并由 Buildx 在目标架构执行 `version` 校验。
- `build-metadata.json` 记录完整 commit、`run_id`、平台、二进制 SHA256、前端 `index.html` SHA256 与根目录 `VERSION` 的 `release_version`，发布流程据此与 CI run 的 `head_sha` 互相验证。

### 运行时的发布版本号

仓库根目录 `VERSION` 记录面向用户的发布 tag（如 `v0.0.1-beta32`），是唯一需要修改版本号的位置。程序启动时从可执行文件所在目录读取 `VERSION`，把该 tag 报告给控制台侧边栏、`/healthz`、`/api/auth/status` 与 `/api/overview`；文件缺失或非法时回退显示编译时的 `ci-<完整 SHA>` 构建标识，`version` 子命令在两者不同时输出 `bohrium-club-auto <tag> (<build>)`。运行镜像把 `VERSION` 复制到 `/usr/local/bin/VERSION`（与二进制同级），发布压缩包也内含该文件，因此二进制分发与容器部署都能显示正确版本。

### 发布时的 CI run 绑定

- `ci.yml` 不监听 tag：所有 `main` push 都会构建并保留 90 天产物，`v*` tag 只在发布阶段被处理。
- 发布只接受已存在的 tag；手动输入版本时也必须是 git tag。tag（包括 annotated tag）解析为最终 commit，该 commit 必须有成功的 `ci` main push run，且 run 的 workflow、路径、`push` 事件、`head_branch=main` 与完整 `head_sha` 全部匹配。
- 自动发布只做一次定点查询，不轮询、不等待：该 commit 尚无成功 CI 时立即失败，待 CI 完成后再推 tag 或手动按 run id 发布。手动发布必须填写该 commit 已成功 `ci` run 的 `ci_run_id`，同样不寻找替代 run。发布前必须在 `main` 上把根目录 `VERSION` 改为目标 tag 并等该 commit 的 `ci` 成功：两个发布流程都会拒绝 `release_version` 与待发布 tag 不一致的产物（GHCR 手动的滚动 `latest` 除外），发布压缩包内的 `VERSION` 由发布流程按 tag 写入。
- GitHub Release 直接发布，不经过 draft；自动与手动默认都是正式 Release，tag 含 `-`（如 `v0.0.1-beta31`）不会自动标记 pre-release，只有手动勾选才标记。Release 只上传五个平台压缩包，不再附带汇总的 `SHA256SUMS.txt`，每个资产的 SHA256 由 GitHub API 的 `digest` 字段提供；发布前的完整性仍由 artifact 内 `build-metadata.json` 约束。
- GHCR 的版本 tag 不可覆盖，已存在则失败；`latest` 默认勾选，允许滚动覆盖。版本 tag 的存在性通过 GHCR Registry manifest 的 `200`/`404` 区分，其他状态 fail closed。

## 3. 支持平台

| 平台 | 原生构建 / 冒烟 Runner | CI artifact | Release 资产 |
| --- | --- | --- | --- |
| Windows x64 | `windows-latest` | `bohrium-club-auto-windows-x64` | `bohrium-club-auto-windows-x64.zip` |
| Linux x64 (static) | `ubuntu-latest` | `bohrium-club-auto-linux-x64` | `bohrium-club-auto-linux-x64.tar.gz` |
| Linux arm64 (static) | `ubuntu-24.04-arm` | `bohrium-club-auto-linux-arm64` | `bohrium-club-auto-linux-arm64.tar.gz` |
| macOS Intel | `macos-15-intel` | `bohrium-club-auto-darwin-x64` | `bohrium-club-auto-darwin-x64.tar.gz` |
| macOS Apple Silicon | `macos-15` | `bohrium-club-auto-darwin-arm64` | `bohrium-club-auto-darwin-arm64.tar.gz` |
