# `heard` 整仓开发、联调与发布指南

本文面向参与 `heard` 多组件开发、跨组件端到端联调、契约变更与版本发布的贡献者。单个组件内部源码导航、调试技巧与打包参数请查阅对应组件开发指南：

- 采集器开发：[`apps/recorder/docs/development.md`](../apps/recorder/docs/development.md)
- 桌面端开发与发布：[`apps/desktop/docs/development.md`](../apps/desktop/docs/development.md)
- 服务端开发：[`apps/server/docs/development.md`](../apps/server/docs/development.md)
- 本地推理端开发：[`apps/local-infer/docs/development.md`](../apps/local-infer/docs/development.md)

---

## 1. 整仓工具链与环境要求

| 工具 | 版本要求 | 使用组件 | 说明 |
| --- | --- | --- | --- |
| **Rust（`rustup`）** | `1.97+`（`apps/desktop` 需 `edition = "2024"`） | `apps/recorder`、`apps/desktop` | 需安装 `clippy`；在 macOS/Linux 做 Windows 交叉检查需 `rustup target add x86_64-pc-windows-gnu` |
| **Go** | `1.27.3+` | `apps/server` | 代码依赖 Go 1.27 标准库特性（`encoding/json/v2`、`uuid`、`errors.AsType`、`os.OpenRoot` 等）；默认 `CGO_ENABLED=0` |
| **Node.js & npm** | `22+` | `apps/server/web` | 构建、类型检查与测试内嵌 Web 管理台（React 19 + Vite 8 + `@ui-sdk/react`），产物写入 `apps/server/internal/web/dist/` |
| **`ffmpeg` / `ffprobe`** | 任意现行稳定版 | `apps/server`、`apps/local-infer`、`tools/onnx-helper` | 用于双轨拆声道、压缩音频解码、容器时间探测与静音回退 |
| **Python 3 + `uv`** | Python `3.11+` | `apps/local-infer`、`apps/desktop/scripts/check-licenses.py`、`apps/server/tools/onnx-helper` | Apple Silicon MLX 本地推理服务、许可证红线审计、ONNX Helper 单测与阶段 0 声纹标定脚本 |
| **Docker（可选）** | 支持多阶段构建与 Compose v2 | `apps/server` | 三阶段构建低配 VPS 统一 Debian 镜像（`apps/server/Dockerfile`：`node:22-slim` → `golang` → `debian:bookworm-slim`） |

> **Windows 目标编译栈大小**：无论是 Windows 本机编译还是 macOS/Linux 交叉检查 `apps/desktop`，都必须设置 `RUST_MIN_STACK=268435456`（256 MiB），否则 `nsh-platform-windows` / `windows` crate 类型检查会栈溢出。

---

## 2. 仓库组织与独立工程边界

本仓库有意采用**按组件独立的构建单元**（不设根级 Cargo workspace），防止图形界面或推理引擎依赖反向污染轻量无头二进制：

```text
heard/
├── AGENTS.md                  # 架构红线、技术约束与协作规范
├── contracts/                 # 跨组件强契约（ingest-meta.schema.json、mcp-tools.md）
├── docs/                      # 整仓核心 4 篇文档（usage/configuration/development/architecture）+ 专题/ADR/调研档案
├── packages/skill/            # 外部 AI Agent 规范（SKILL.md）
├── .github/workflows/         # 桌面端 CI/发布（desktop-*.yml）、服务端 GHCR 发布（server-release.yml）与本地推理 CI（local-infer-ci.yml）
└── apps/
    ├── recorder/              # 独立 Rust crate（heard-recorder CLI + heard_recorder 库）
    ├── desktop/               # 独立 Rust workspace（单向依赖 ../recorder + nsh =0.9.0）
    ├── server/                # 独立 Go module（CGO_ENABLED=0）+ web/（React+Vite 前端）+ tools/onnx-helper（Python）
    └── local-infer/           # 独立 Python uv 工程（Apple Silicon MLX，零业务依赖，仅遵守 OpenAI 兼容协议）
```

**编译期依赖关系**：全仓唯一的跨组件代码依赖是 **`apps/desktop` → `apps/recorder`（库目标 `heard_recorder`）**；其余组件之间一律只通过 HTTP / JSON / CLI 契约交互。

---

## 3. 全仓校验与测试矩阵

提交改动前，按触及的组件执行对应验证（建议修改跨组件契约时跑完整套）：

```bash
# 1. apps/recorder（Rust 单测、严格 clippy 含 unsafe 注释门禁、Windows 交叉检查）
cargo test --manifest-path apps/recorder/Cargo.toml --locked
cargo clippy --manifest-path apps/recorder/Cargo.toml --locked --all-targets -- -D warnings -W clippy::undocumented_unsafe_blocks
cargo check --manifest-path apps/recorder/Cargo.toml --locked --target x86_64-pc-windows-gnu --all-targets

# 2. apps/desktop（macOS/Windows 跑全量单测；Linux 仅跑 --lib）
cargo test --manifest-path apps/desktop/Cargo.toml --locked
cargo clippy --manifest-path apps/desktop/Cargo.toml --locked --all-targets -- -D warnings
RUST_MIN_STACK=268435456 cargo clippy --manifest-path apps/desktop/Cargo.toml --locked --target x86_64-pc-windows-gnu --all-targets -- -D warnings
python3 apps/desktop/scripts/check-licenses.py

# 3. apps/server/web（前端类型检查、Vitest 单测与生产构建 -> internal/web/dist/）
(cd apps/server/web && npm ci && npm run typecheck && npm run test && npm run build)

# 4. apps/server（Go vet、全量测试与竞态检测、纯 Go 静态编译）
(cd apps/server && go vet ./... && go test -race ./... && make build)

# 5. apps/server/tools/onnx-helper（Python 声纹与 VAD Helper 单测）
(cd apps/server/tools/onnx-helper && uv run pytest)

# 6. apps/local-infer（Python MLX 单测、HTTP 集成测试、Go 兼容契约测试）
(cd apps/local-infer && uv sync --extra dev --locked && uv run ruff check heard_local_infer tests && uv run pytest -v)
```

---

## 4. 本地多组件端到端联调实战

在本地同时联调 **`apps/local-infer` + `apps/server` + `apps/desktop`（或 `apps/recorder`）** 时，使用独立的 `/tmp/heard-e2e/` 数据目录与测试密钥，完全隔离日常数据：

### 终端 1：启动本地推理节点（可选，Apple Silicon Mac 回环零配置免密）

```bash
(cd apps/local-infer && LOCAL_INFER_LISTEN_ADDR="127.0.0.1:8090" uv run heard-local-infer)
```

### 终端 2：启动 Go 服务端（同机自动探测本机 `local-infer`，或显式设 `HEARD_LOCAL_INFER_URL`）

```bash
# 首次运行或改动前端后先构建一次嵌入产物
(cd apps/server/web && npm ci && npm run build)
mkdir -p /tmp/heard-e2e/server-data
(
  cd apps/server
  HEARD_AUTH_TOKEN="dev-server-token" \
  HEARD_LISTEN_ADDR="127.0.0.1:4327" \
  HEARD_DATA_DIR="/tmp/heard-e2e/server-data" \
    go run ./cmd/heard
)
```

> **前端热更新联调（可选）**：开发 Web 管理台界面时，可在另一终端执行 `(cd apps/server/web && npm run dev)`，通过 `http://127.0.0.1:5173/` 联调（`vite.config.ts` 自动代理 `/api` 与 `/healthz` 到 `127.0.0.1:4327`）。

### 终端 3：用隔离数据目录启动桌面端（或无头 `daemon`）

```bash
cargo run --manifest-path apps/desktop/Cargo.toml -- \
  --data-dir /tmp/heard-e2e/desktop-data \
  --server-url http://127.0.0.1:4327 \
  --auth-token dev-server-token \
  --open-settings
```

联调闭环验收：
1. 在桌面端点击 **「测试连接」** 确认返回已连接，录制 10~15 秒测试音频后停止；
2. 观察 `apps/server` 日志自动拉取并调用 `127.0.0.1:8090/v1/audio/transcriptions`；
3. 打开 `http://127.0.0.1:4327/` 输入 `dev-server-token`，验证会话、逐字稿与原声播放均正常；
4. 用 MCP 客户端或 `curl` 请求 `POST http://127.0.0.1:4327/mcp` 验证检索与分页。

---

## 5. 跨组件契约变更协同清单

当改动涉及跨组件边界时，按以下清单同步修改代码、测试与文档：

| 变更点 | 必须同步核对的组件与文件 |
| --- | --- |
| **修改音频上报元数据（`ingest-meta.schema.json`）** | `contracts/ingest-meta.schema.json` → `apps/recorder/src/meta.rs` → `apps/server/internal/ingest/`（校验与解析）→ `apps/server/web/src/features/upload/`（批量上传前端） |
| **修改 `RecorderConfig` 字段或校验规则** | `apps/recorder/src/cli.rs` & `runtime.rs` → `apps/desktop/src/model.rs` & `main.rs` & `i18n.rs` → `apps/recorder/docs/configuration.md` & `apps/desktop/docs/configuration.md` |
| **修改 MCP 工具参数或返回结构** | `apps/server/internal/service/` & `internal/mcp/` → `contracts/mcp-tools.md` → `packages/skill/SKILL.md` → `apps/server/docs/configuration.md` |
| **修改 OpenAI 兼容 ASR 协议或 `model` 路由规则** | `apps/server/internal/provider/openai_asr.go` → `apps/local-infer/heard_local_infer/server.py` & `tests/test_go_compat.py` → `docs/configuration.md` & `docs/local-infer-architecture.md` |
| **新增或升级依赖（Rust / Go / Python）** | 核查是否违反全栈 MIT / Apache-2.0 / BSD 许可证红线；涉及 `apps/desktop` 或 `apps/recorder` 时必须运行 `python3 apps/desktop/scripts/check-licenses.py` |

---

## 6. 全栈许可证红线与发布流程

### 许可证红线
- 全仓库所有传递依赖坚持商用友好宽松许可证（**MIT / Apache-2.0 / BSD / ISC / Zlib / Unicode-3.0 / OpenMDW-1.1**），**严禁引入 GPL / LGPL / AGPL**，桌面端额外禁止 `MPL-2.0`、`QuickJS` 与 `WebView`/`wgpu`。
- `apps/server` 与 `apps/local-infer` 仅通过子进程调用系统 `ffmpeg` / `ffprobe`，不静态链接 LGPL/GPL 编解码库。

### 发布与交付物概览

| 组件 | 交付产物 | 构建与发布方式 | 详细说明 |
| --- | --- | --- | --- |
| **`apps/desktop`** | `Heard-<ver>-macos-arm64.dmg`、`Heard-<ver>-windows-x64-setup.exe`、`Heard-<ver>-windows-x64-portable.zip`、`SHA256SUMS.txt` | 更新 `apps/desktop/Cargo.toml` 版本并推送 `v<ver>` Tag 触发 `.github/workflows/desktop-release.yml`（支持 `workflow_dispatch` 试跑） | [`apps/desktop/docs/development.md`](../apps/desktop/docs/development.md#6-github-actions-ci-与发版流程) |
| **`apps/recorder`** | 无头二进制 `heard-recorder` / macOS `HeardRecorder.app` | `cargo build --release` 或 `./apps/recorder/scripts/bundle-macos-app.sh` | [`apps/recorder/docs/development.md`](../apps/recorder/docs/development.md) |
| **`apps/server`** | 多架构 `CGO_ENABLED=0` 静态二进制、GHCR 多架构统一镜像（`ghcr.io/tiaot33/heard-server:latest`，`:onnx` 为过渡别名） | 推送 `v*` Tag 或手动触发 `.github/workflows/server-release.yml` 自动推 GHCR；本地可用 `apps/server/Makefile` 与 `docker compose up -d --build` | [`apps/server/docs/development.md`](../apps/server/docs/development.md) |
| **`apps/local-infer`** | Python `uv` 工具包（`heard-local-infer`）、Wheel/sdist 归档、macOS LaunchAgent（零 ONNX，仅 Apple Silicon Mac） | `uv tool install --force "git+https://github.com/tiaot33/heard.git#subdirectory=apps/local-infer"`（免 clone 直装）或 `cd apps/local-infer && uv build` | [`apps/local-infer/docs/development.md`](../apps/local-infer/docs/development.md) |
