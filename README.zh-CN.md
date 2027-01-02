<div align="center">

<img alt="heard 图标" src="./apps/desktop/assets/app-icon.svg" width="88">

<h1>heard</h1>

<p>自托管的个人语音记忆系统：电脑无机器人静默录会，随时让你的 AI 助手检索过往对话。</p>

<p>
  <a href="#快速上手">快速上手</a> ·
  <a href="#为什么做-heard">为什么做 heard</a> ·
  <a href="#系统如何协作">系统如何协作</a> ·
  <a href="#边界限制与非目标">边界与非目标</a> ·
  <a href="#文档导航">文档导航</a> ·
  <a href="./README.md">English</a> | <b>简体中文</b>
</p>

<p>
  <a href="https://github.com/tiaot33/heard/releases"><img src="https://img.shields.io/github/v/release/tiaot33/heard?style=flat-square" alt="最新版本"></a>
  <a href="https://github.com/tiaot33/heard/actions/workflows/desktop-ci.yml"><img src="https://img.shields.io/github/actions/workflow/status/tiaot33/heard/desktop-ci.yml?branch=main&style=flat-square&label=Desktop%20CI" alt="Desktop CI"></a>
  <a href="https://github.com/tiaot33/heard/actions/workflows/local-infer-ci.yml"><img src="https://img.shields.io/github/actions/workflow/status/tiaot33/heard/local-infer-ci.yml?branch=main&style=flat-square&label=Local%20Infer%20CI" alt="Local Infer CI"></a>
  <a href="https://github.com/tiaot33/heard/actions/workflows/server-release.yml"><img src="https://img.shields.io/github/actions/workflow/status/tiaot33/heard/server-release.yml?branch=main&style=flat-square&label=Server%20GHCR" alt="Server GHCR"></a>
</p>

</div>

> [!TIP]
> **用 AI 助手辅助安装**：把 [`docs/ai-install.md`](docs/ai-install.md) 发给 Claude Code / Antigravity / Codex / Cursor，AI 会先探测硬件与已装工具，让你确认转写方案后完成服务端部署与基础烟测。

---

## 为什么做 heard

| 常见方案 | 实际痛点 | `heard` 的做法 |
| --- | --- | --- |
| **入场机器人**（Otter、Fireflies 等） | 每次开会都要拉 Bot 进房间，逐字稿留在第三方云端 | 走系统原生音频采集，无机器人、零虚拟声卡；物理双轨分离（左声道 `[我]`，右声道远端） |
| **纯桌面会议笔记**（Granola、Anarlog 等） | 覆盖不到手机通话与线下随身对话 | 统一收件箱同时接纳电脑内录、`inbox/` 目录、网页上传及安克（`lark-cli`）/ Plaud V2 拉取，重复录音自动折叠且保留全部原件 |
| **强绑定硬件或企业云**（Plaud、飞书妙记等） | 数据与生态受限，外部个人 AI 难自由查询 | 单静态 Go 二进制（`CGO_ENABLED=0`）+ 单文件 SQLite（全文 + 语义混合检索），自带离线 Web 管理台与 **10 个 MCP 工具**（`POST /mcp`） |
| **单一云端或 24 小时 GPU** | 长期按分钟付云端费，或得常驻一台重型算力机 | Web 管理台「方案配置」支持三档转写在线热切换（零重启）：云端 API、可选 Apple Silicon MLX 本地推理，以及可叠加的多模态原声精校 |

所有原始逐字稿都视为只读底稿：LLM 错字校对单独保存而不覆写原文，外部 AI 助手也只能通过 `propose_edit` 提交带 diff 的待审草稿，由你在 Web 管理台听原声确认后再应用。

- **档位 1 · 云端转写**：火山引擎 Seed-ASR 2.0、OpenAI 兼容接口或 Deepgram。
- **档位 2 · 本地 Apple Silicon**：可选 `apps/local-infer`，在自有 Mac 上走 MLX 推理，音频不出私网，空闲 180 秒自动退出 Worker 释放显存与内存。
- **档位 3 · 原声精校（可叠加）**：将 Ogg Opus 原声片段交由多模态模型边听边修专有名词与含糊句（支持 `auto` 或 `manual` 按需触发），锁定原时间戳。

---

## 系统如何协作

四个独立组件通过标准 HTTP 与 JSON 契约解耦，**箭头表示主动发起请求的方向**：

```mermaid
flowchart LR
    PC["apps/desktop 与 apps/recorder\n电脑双轨采集 (Rust)"]
    Ext["外部音频源\n录音豆 · inbox/"]
    Srv["apps/server (Go)\nSQLite 记忆库 · MCP · Web 管理台"]
    Cloud["云端 API\n转写 · Embedding · LLM"]
    Infer["apps/local-infer (可选)\nApple Silicon MLX"]
    AI["外部 AI 客户端\nMCP + SKILL.md"]
    Web["个人浏览器\nWeb 管理台"]

    PC -->|"HTTPS 上传"| Srv
    Ext -->|"inbox/ · 网页 · 拉取"| Srv
    Srv -->|"HTTPS"| Cloud
    Srv -.->|"内网 / Tailscale"| Infer
    AI -->|"POST /mcp"| Srv
    Web -->|"GET /"| Srv
```

---

## 快速上手

先拉取仓库：

```bash
git clone https://github.com/tiaot33/heard.git
cd heard
```

### 1. 启动服务端（`apps/server`）

**方式 A：Docker（最快，VPS 推荐）** — `ghcr.io/tiaot33/heard-server:latest` 已内置 `heard`、`ffmpeg` 与本地 ONNX 声纹/VAD 模型：

```bash
cd apps/server
mkdir -p data
cp config.example.yaml data/config.yaml
chmod 600 data/config.yaml
# 设置 server.auth_token，并将 server.listen_addr 改为 "0.0.0.0:4327"、server.data_dir 改为 "/data"
docker compose pull && docker compose up -d
```

**方式 B：源码本地编译** — 需 Go `1.27.3+`、Node.js `22+` 与 `ffmpeg`（`make build` 会先构建内嵌 Web 管理台再编译 Go 二进制）：

```bash
cd apps/server
make build
./bin/heard --listen 127.0.0.1:4327 --data-dir ./data
```

回环地址未显式配置密钥时，`heard` 会自动在 `./data/auth_token` 生成 `0600` 随机 Bearer Token。验证服务已启动：

```bash
curl -fsS http://127.0.0.1:4327/healthz
# {"status":"ok"}
```

浏览器打开 `http://127.0.0.1:4327/` 填入 Token，即可在「方案配置」在线配置转写后端（云端 Key 或本地 MLX）及可选 LLM / Embedding。Linux 挂载目录权限与公网 HTTPS 反代配置见 [`apps/server/docs/usage.md`](apps/server/docs/usage.md)。

### 2. 安装桌面采集端（`apps/desktop`）

从 [GitHub Releases](https://github.com/tiaot33/heard/releases) 下载安装包，或在 macOS 14.4+（Rust `1.97+`）本地打包运行：

```bash
./apps/desktop/scripts/package-macos.sh --output-dir /tmp/heard-dist
open /tmp/heard-dist/Heard.app
```

首次启动在设置窗填入服务端**根地址**（如 `http://127.0.0.1:4327`，勿拼 `/api/v1/ingest/upload`）与 `auth_token`，授予麦克风和系统音频权限即可开始自动或手动双轨录会。macOS 权限/隔离属性说明见 [`apps/desktop/docs/usage.md`](apps/desktop/docs/usage.md)，无头命令行守护见 [`apps/recorder/docs/usage.md`](apps/recorder/docs/usage.md)。

### 3. 接入你的 AI 助手

在支持 Streamable HTTP MCP 的客户端中配置（公网部署请经 HTTPS 反代改用 `https://<你的域名>/mcp`），并将 [`packages/skill/SKILL.md`](packages/skill/SKILL.md) 放入客户端技能或自定义指令目录：

```json
{
  "mcpServers": {
    "heard": {
      "type": "http",
      "url": "http://127.0.0.1:4327/mcp",
      "headers": { "Authorization": "Bearer <你的 auth_token>" }
    }
  }
}
```

<details>
<summary>展开查看 <code>POST /mcp</code> 暴露的全部 10 个 MCP 工具</summary>

| 工具名 | 只读 | 用途 |
| --- | :---: | --- |
| `search_memories` | 是 | 逐字稿与标题/摘要/关键结论的全文 + 语义混合检索 |
| `list_sessions` | 是 | 按单日时间轴（`date` + `timezone`）或类型、来源、软件筛选会话 |
| `get_session_overview` | 是 | 读取摘要、关键结论、说话人统计、折叠副本与待审草稿 |
| `get_transcript_page` | 是 | 按页（200~500 字）拉取带绝对壁钟时间的逐字稿 |
| `list_speakers` | 是 | 查询已知说话人通讯录、本人标记、参会场次与声纹数 |
| `get_pipeline_status` | 是 | 查询异步队列积压、进行中阶段、脱敏失败摘要与本地推理在线状态 |
| `get_voice_stats` | 是 | 按 IANA 时区自然日/周/月统计已完成会话时长与发言占比 |
| `propose_edit` | 否 | 提交待审修订草稿（标题、摘要、分类、标签、说话人改名） |
| `manage_hotwords` | 否 | 查看或原子增删个人 ASR 热词表 |
| `relisten_audio_excerpt` | 是 | 裁剪 ≤ 60 秒归档原声，交由多模态模型核实含糊原话或数字 |

</details>

### 4. 可选：Apple Silicon 本地转写节点（`apps/local-infer`）

需要 Apple Silicon Mac（推荐 ≥ 16 GB 内存）、[`uv`](https://docs.astral.sh/uv/) 与 `ffmpeg`（默认模型约占 11.3 GB 磁盘）：

```bash
uv tool install --force "git+https://github.com/tiaot33/heard.git#subdirectory=apps/local-infer"
heard-local-infer
```

同机部署时 `apps/server` 会自动探测 `http://127.0.0.1:8090`；跨机 Tailscale 配置、国内镜像加速与 4-bit 轻量模型说明见 [`apps/local-infer/docs/usage.md`](apps/local-infer/docs/usage.md)。

---

## 组件一览与当前状态

| 组件 | 定位 | 运行栈 | 当前状态 |
| --- | --- | --- | --- |
| [`apps/desktop`](apps/desktop/README.md) | 跨平台原生托盘与设置端 | Rust（零 WebView） | **macOS 14.4+ 已实机验证**；Windows x64 完成 CI 构建，**尚未真机实测**；无 Linux 桌面端 |
| [`apps/recorder`](apps/recorder/README.md) | 无头命令行双轨内录器与核心库 | Rust（CoreAudio / WASAPI，Ogg Opus） | **macOS 14.4+ 已实机验证**（含 AirPods 自愈）；Windows **尚未真机实测** |
| [`apps/server`](apps/server/README.md) | 收件箱、流水线、跨场声纹、SQLite、MCP 与 Web 管理台 | Go `1.27.3`（`CGO_ENABLED=0`）+ React/Vite | **核心全链路与安克 `lark-cli` 同步已实测**；Plaud V2 真实绑定设备同步待补测 |
| [`apps/local-infer`](apps/local-infer/README.md) | 可选被动监听本地转写与场内分离服务 | Python（`uv` + FastAPI + `mlx-audio`） | **Apple Silicon (M1 Max) 已验证**（仅支持 Apple Silicon macOS） |
| [`packages/skill`](packages/skill/SKILL.md) | 外部 AI Agent 语音记忆查询与草稿规范 | Markdown (`SKILL.md`) | **已对齐全部 10 个 MCP 工具** |

---

## 边界限制与非目标

- **刻意不做（Non-goals）**：不做硬件研发、不做团队多租户（单人自托管定位）、不做会议机器人入场。
- **采集盲区**：电脑端录不到手机戴耳机通话或手机微信语音（需用录音豆或手动导入补齐）；同一浏览器多标签页共享系统音频进程，无法按标签页拆分。
- **平台与实测状态**：Linux 仅运行服务端；`apps/local-infer` 仅支持 Apple Silicon macOS；Windows 桌面端/采集器与绑定真实硬件的 Plaud V2 同步尚未完成真机实测。
- **声纹标定与静态加密**：跨场声纹建议先用个人录音标定阈值（见 [`apps/server/docs/usage.md`](apps/server/docs/usage.md)）；归档音频静态加密暂缓，依赖宿主机磁盘加密。

---

## 文档导航

| 文档 | 内容说明 |
| --- | --- |
| [AI 自动安装 Runbook](docs/ai-install.md) | 四步探测、选档、安装与基础验收说明书 |
| [整仓使用与部署指南](docs/usage.md) | 部署拓扑选择、硬件同步、声纹标定与跨组件排障 |
| [整仓配置与联调参考](docs/configuration.md) | 配置优先级、成对地址/密钥对齐矩阵、端口与环境变量速查 |
| [整仓开发与发布指南](docs/development.md) | 全仓工具链、工程边界、测试与许可证检查矩阵、三端本地联调 |
| [整仓系统架构文档](docs/architecture.md) | 四层解耦全景、数据流、许可边界与实测基准 |

<details>
<summary>展开查看各组件文档、接口契约与专题设计</summary>

| 组件 | 入口 | 使用指南 | 配置参考 | 开发指南 | 组件架构 |
| --- | --- | --- | --- | --- | --- |
| **桌面端** (`apps/desktop`) | [README](apps/desktop/README.md) | [使用指南](apps/desktop/docs/usage.md) | [配置参考](apps/desktop/docs/configuration.md) | [开发与发布](apps/desktop/docs/development.md) | [组件架构](apps/desktop/docs/architecture.md) |
| **采集器** (`apps/recorder`) | [README](apps/recorder/README.md) | [使用指南](apps/recorder/docs/usage.md) | [配置参考](apps/recorder/docs/configuration.md) | [开发指南](apps/recorder/docs/development.md) | [组件架构](apps/recorder/docs/architecture.md) |
| **服务端** (`apps/server`) | [README](apps/server/README.md) | [使用与部署](apps/server/docs/usage.md) | [配置与 API](apps/server/docs/configuration.md) | [开发指南](apps/server/docs/development.md) | [组件架构](apps/server/docs/architecture.md) |
| **本地推理** (`apps/local-infer`) | [README](apps/local-infer/README.md) | [使用与部署](apps/local-infer/docs/usage.md) | [配置与接口](apps/local-infer/docs/configuration.md) | [开发指南](apps/local-infer/docs/development.md) | [组件架构](apps/local-infer/docs/architecture.md) |

- 同机轻量声纹/VAD 工具：[`apps/server/tools/onnx-helper/README.md`](apps/server/tools/onnx-helper/README.md)
- 契约与 Skill：[`contracts/ingest-meta.schema.json`](contracts/ingest-meta.schema.json) · [`contracts/mcp-tools.md`](contracts/mcp-tools.md) · [`packages/skill/SKILL.md`](packages/skill/SKILL.md)
- 专题设计与调研：[`docs/local-infer-architecture.md`](docs/local-infer-architecture.md) · [`docs/desktop-gui-adr.md`](docs/desktop-gui-adr.md) · [`docs/background-handoff.md`](docs/background-handoff.md) · [`docs/research/desktop-meeting-audio-capture/report.md`](docs/research/desktop-meeting-audio-capture/report.md)（[独立核查](docs/research/desktop-meeting-audio-capture/verify.md)）· [`AGENTS.md`](AGENTS.md)

</details>
