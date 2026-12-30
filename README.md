# heard

`heard` 是一套**个人全场景语音记忆系统**：电脑端安静地双轨采集会议声音并自动上传，轻量 Go 服务端在单文件 SQLite 中完成转写、校对、跨设备去重、跨场声纹识别、摘要统计与混合检索，最后通过 **Streamable HTTP MCP** 与 **`SKILL.md`** 把语音记忆开放给你的 AI 助手，并通过内置离线 Web 管理台承接人工审阅与原声回听。

> **让 AI 助手全自动帮你安装**：把 [`docs/ai-install.md`](docs/ai-install.md) 直接发给 Claude Code / Antigravity / Codex / Cursor，AI 会先自动探测你的硬件与依赖，再给出三档转写方案对照表（纯云端 Seed-ASR 2.0 / 纯本地 MLX / 顶配音频精校），你只需回答 2 个问题即可全自动完成部署与端到端验收。

---

## 系统如何协作

四个独立组件各司其职，通过标准 HTTP 契约单向解耦（**箭头表示主动发起请求的方向**）：

```mermaid
flowchart LR
    PC["apps/desktop 或 apps/recorder (Rust)\n电脑双轨采集 · 切片 · 断网续传"]
    Ext["外部音频源\n录音豆 / 语音备忘录 / 同步目录"]
    Srv["apps/server (Go 静态二进制)\n收件箱 · 处理流水线 · SQLite 记忆库\n跨场声纹 · MCP · 离线 Web 管理台"]
    Cloud["云端 API\nASR / Embedding / LLM"]
    Infer["apps/local-infer (可选, Python MLX)\n本地 ASR + 场内说话人分离"]
    AI["外部 AI 客户端\nMCP + packages/skill/SKILL.md"]
    Web["个人浏览器\nWeb 管理台"]

    PC -->|"HTTPS 主动推送\nPOST /api/v1/ingest/upload"| Srv
    Ext -->|"inbox/ 监听 · Web 上传 · 硬件定时拉取"| Srv
    Srv -->|"HTTPS 主动调用"| Cloud
    Srv -.->|"可选：内网 / Tailscale 主动调用\nPOST /v1/audio/transcriptions"| Infer
    AI -->|"Streamable HTTP MCP\nPOST /mcp (Bearer)"| Srv
    Web -->|"HTTPS 管理台与原声流\nGET /"| Srv
```

---

## 组件一览与当前状态

| 组件 | 定位 | 运行栈 | 当前验证状态 |
| --- | --- | --- | --- |
| [`apps/desktop`](apps/desktop/README.md) | 跨平台原生菜单栏/托盘与设置端（单进程内嵌采集引擎） | Rust + `longbridge/nsh` 0.9.0（零 WebView） | **macOS Apple Silicon (14.4+) 已实机验证**；Windows x64 完成交叉检查与打包流水线，**尚未真机实测** |
| [`apps/recorder`](apps/recorder/README.md) | 无头命令行双轨内录器与核心采集库 `heard_recorder` | Rust（CoreAudio Process Tap / WASAPI） | **macOS (14.4+) 已实机验证**（含 AirPods HFP 自愈）；Windows 完成单测与交叉检查，**尚未真机实测** |
| [`apps/server`](apps/server/README.md) | 统一服务端（收件箱、处理流水线、自闭环跨场声纹、SQLite 混合检索、MCP、离线 Web 管理台） | Go 1.27.3（`CGO_ENABLED=0`）+ 可选轻量 Python ONNX Helper | **核心全链路与安克 `lark-cli` 同步已实测**；Plaud V2 真实绑定设备账号同步待补测；声纹生产阈值需用个人音频离线标定 |
| [`apps/local-infer`](apps/local-infer/README.md) | 可选本地重算力推理服务（被动监听端口，替代云端 ASR + 场内分离） | 极简 Python（`uv` + FastAPI + 隔离 `mlx-audio` Worker；默认 `VibeVoice-ASR-8bit` + `Qwen3-ForcedAligner-0.6B-bf16`，零 ONNX） | **Apple Silicon (M1 Max Metal) 实机基准与 `apps/server` 联调已验证**（仅支持 macOS Apple Silicon） |
| [`packages/skill`](packages/skill/SKILL.md) | 供外部 AI Agent 加载的语音记忆查询、草稿提议与热词维护规范 | Markdown (`SKILL.md`) | **已随 `apps/server` MCP 7 工具对齐** |

**已知边界与暂缓项**：
- 电脑采集端无法录到手机戴耳机通话或手机微信语音（由外部录音豆、语音备忘录或手动上传补齐）；同一浏览器多个标签页的声音在系统层混在一起，无法按标签页分离。
- Windows Process Loopback API 每次仅能排除一个活跃黑名单进程树；在极端通信流 + 蓝牙 HFP 冲突场景下会发出告警提醒切网页版或有线耳机。
- `apps/server` 归档音频静态加密增强暂缓，依赖宿主机磁盘加密与目录权限保护。

---

## 最短上手路径

### 1. 启动服务端（`apps/server`）

需要 Go `1.27.3+`（建议安装 `ffmpeg` 用于双轨拆声道与音频时间探测）；低配 VPS 也可直接用 Docker 部署（详见 [`apps/server/docs/usage.md`](apps/server/docs/usage.md)）：

```bash
cd apps/server
mkdir -p data
cp config.example.yaml data/config.yaml
chmod 600 data/config.yaml
# 编辑 data/config.yaml：设置 server.auth_token，并按需填写 asr / embedding / llm 配置

go run ./cmd/heard
```

验证服务已启动：

```bash
curl -fsS http://127.0.0.1:4327/healthz
# 预期输出：{"status":"ok"}
```

浏览器打开 `http://127.0.0.1:4327/`，填入 `server.auth_token` 即可进入 Web 管理台。

### 2. 启动桌面采集端并连接服务端（`apps/desktop`）

从 GitHub Releases 下载安装包，或在 macOS（14.4+，Rust `1.97+`）本地打包运行：

```bash
./apps/desktop/scripts/package-macos.sh --output-dir /tmp/heard-dist
open /tmp/heard-dist/Heard.app
```

首次启动会自动弹出设置窗口：在「连接服务端」中填入 `apps/server` 根地址（如 `http://127.0.0.1:4327`）和 `server.auth_token`，授予麦克风与系统音频权限即可开始自动或手动双轨录会。

> 如只需无头命令行录制与后台守护，请见 [`apps/recorder/docs/usage.md`](apps/recorder/docs/usage.md)。

### 3. 接入你的 AI 助手

在支持 Streamable HTTP MCP 的 AI 客户端（Claude、Cursor、Codex、Antigravity 等）中配置：
- **MCP 端点**：`http://127.0.0.1:4327/mcp`（公网部署请经 HTTPS 反代后使用 `https://<你的域名>/mcp`）
- **鉴权头**：`Authorization: Bearer <你的 server.auth_token>`
- **Agent 规范**：加载 [`packages/skill/SKILL.md`](packages/skill/SKILL.md)

### 4. 可选：接入本地 ASR 推理节点（`apps/local-infer`）

如需省去云端转写费用或确保音频不出私网，可在 Apple Silicon Mac 上通过 `uv tool install --force "git+https://github.com/tiaot33/heard.git#subdirectory=apps/local-infer"` 安装并启动 `heard-local-infer`（默认监听 `127.0.0.1:8090`）：同机部署由 `apps/server` 自动探测连接，跨机部署在 Web 管理台「方案配置 → 档位 2」或 **`apps/server/config.yaml`** 的顶层 `local_infer.url` / `local_infer.api_key` 中配置即可。完整双端配置步骤见 [`apps/local-infer/docs/usage.md`](apps/local-infer/docs/usage.md)。

---

## 文档导航

### 整仓完整文档（端到端全系统视角）

| 文档 | 目标读者 | 内容说明 |
| --- | --- | --- |
| [整仓使用与部署指南](docs/usage.md) | 终端用户 / 自托管部署者 | 四种部署组合选择、从 `apps/server` → 电脑采集端 → 外部录音豆 → 可选 `apps/local-infer` → 跨场声纹 → AI MCP 的端到端搭建与跨组件排障 |
| [整仓配置与联调参考](docs/configuration.md) | 部署者 / 运维 / 开发者 | 全仓配置文件与优先级总览、7 组跨组件成对地址/密钥对齐矩阵、端口与本地 IPC 清单、全仓环境变量命名空间与契约索引 |
| [整仓开发与发布指南](docs/development.md) | 贡献者 / 维护者 | 全仓工具链、独立工程边界、全仓测试与许可证检查矩阵、本地三端联调实战、跨组件契约变更清单与双端发布体系 |
| [整仓系统架构文档](docs/architecture.md) | 架构维护者 / 评审者 | 全系统四层解耦全景、跨组件数据流、部署拓扑与网络方向、全栈选型红线、系统级决策汇总与实测基准 |

### 各组件内部文档（单组件深入视角）

| 组件 | 入口 | 使用指南 | 配置与接口参考 | 开发与构建 | 组件架构 |
| --- | --- | --- | --- | --- | --- |
| **桌面端** (`apps/desktop`) | [README](apps/desktop/README.md) | [使用指南](apps/desktop/docs/usage.md) | [配置参考](apps/desktop/docs/configuration.md) | [开发与发布](apps/desktop/docs/development.md) | [组件架构](apps/desktop/docs/architecture.md) |
| **采集器** (`apps/recorder`) | [README](apps/recorder/README.md) | [使用指南](apps/recorder/docs/usage.md) | [配置参考](apps/recorder/docs/configuration.md) | [开发指南](apps/recorder/docs/development.md) | [组件架构](apps/recorder/docs/architecture.md) |
| **服务端** (`apps/server`) | [README](apps/server/README.md) | [使用与部署](apps/server/docs/usage.md) | [配置与 API](apps/server/docs/configuration.md) | [开发指南](apps/server/docs/development.md) | [组件架构](apps/server/docs/architecture.md) |
| **本地推理** (`apps/local-infer`) | [README](apps/local-infer/README.md) | [使用与部署](apps/local-infer/docs/usage.md) | [配置与接口](apps/local-infer/docs/configuration.md) | [开发指南](apps/local-infer/docs/development.md) | [组件架构](apps/local-infer/docs/architecture.md) |

> `apps/server` 同机轻量声纹/VAD 工具说明见 [`apps/server/tools/onnx-helper/README.md`](apps/server/tools/onnx-helper/README.md)。

### 专题设计、契约与历史归档

| 文档 | 说明 |
| --- | --- |
| [docs/multi-component-synergy-adr.md](docs/multi-component-synergy-adr.md) | 多组件协同优化架构决策基线（`#58`~`#64`：3 场景零选择默认联动、去 WAV 统一 Opus、算力归口与 `WeSpeaker` 选型） |
| [docs/local-infer-architecture.md](docs/local-infer-architecture.md) | 服务端自闭环跨场声纹识别与可选本地推理端（`apps/local-infer`）边界专题设计 |
| [docs/desktop-gui-adr.md](docs/desktop-gui-adr.md) | 桌面端壳 4 套候选方案实测基准与 `longbridge/nsh` 0.9.0 架构决策记录（ADR） |
| [docs/background-handoff.md](docs/background-handoff.md) | 项目起源、历史背景与核心决策演进归档 |
| [contracts/ingest-meta.schema.json](contracts/ingest-meta.schema.json) | 音频入库元数据 JSON Schema 契约 |
| [contracts/mcp-tools.md](contracts/mcp-tools.md) | Streamable HTTP MCP 7 个核心工具契约与本机控录协议对照 |
| [packages/skill/SKILL.md](packages/skill/SKILL.md) | 外部 AI Agent 语音记忆查询、草稿提议与热词操作守则 |
| [docs/research/desktop-meeting-audio-capture/report.md](docs/research/desktop-meeting-audio-capture/report.md) | macOS / Windows 系统会议内录底层调研与 [独立核查报告](docs/research/desktop-meeting-audio-capture/verify.md) |
| [AGENTS.md](AGENTS.md) | 仓库架构红线、技术栈约束与协作规范 |
