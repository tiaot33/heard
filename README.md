# heard

把你听过、说过的会议与对话统一收进个人 AI 记忆库：电脑端极简双轨内录 + 轻量云端处理中心 + 统计与混合检索 + MCP / CLI / Skill 开放接入。

## 当前状态

| 模块 | 范围 | 状态 |
|---|---|---|
| `apps/recorder`（macOS / Windows） | Rust 双轨内录（macOS CoreAudio Process Tap + Windows WASAPI Process Loopback/自动降级）、AirPods HFP 自愈、黑名单与会议感知、10 秒预录、60 秒防断电切片、无损 WAV / BSD Ogg Opus 压缩、离线 `outbox`、`config.json` 持久化热更新与本机控录（Unix Socket / Named Pipe） | **已完成**（macOS 已实机验证；Windows 待真机实测） |
| `apps/desktop`（macOS / Windows） | 基于 `longbridge/nsh` 0.9.0 纯 Rust 单进程菜单栏/系统托盘与原生配置页（内嵌 `heard_recorder`，零 WebView、全宽松许可证），含 macOS `.app` 与 Windows 便携包打包脚本 | **已完成**（macOS 已验收；Windows 待真机实测） |
| `apps/server`（核心 + 错字治理 + Pull 底座） | Go 单二进制、纯 Go SQLite（migration v6，WAL + FTS5 + 内存余弦检索）、云端转写/向量/纪要流水线、个人热词表 ASR 引导 + LLM 稀疏词级 Patch 错字校对（双层存储）、可插拔 `pullsync` 底座与 `inbox/plaud` / `inbox/anker` 容器时间提取、MCP（stdio + Streamable HTTP）、CLI、极薄 `embed.FS` Web 管理台、VPS Docker 包 | **已完成** |
| `packages/skill` | 供外部 AI Agent 加载的记忆查询与草稿规范 (`SKILL.md`) | **已完成** |
| `apps/server`（硬件拉取适配器） | 安克录音豆（经 `lark-cli` 拉取飞书妙记，#13 / PR #20）与 Plaud V2 纯 Go 拉取适配器及 `heard plaud` CLI 令牌托管（#14 / PR #21），零 Node.js 运行时依赖 | **已完成**（安克已过真实 `lark-cli` Live 与 Perf；Plaud 待已绑硬件账号补跑 Live） |
| `apps/local-infer` | 可选本地无状态 ONNX 声纹推理节点 | 二期可选（暂未实现） |
| `apps/server`（隐私与加密） | 归档音频/数据库静态加密方案评估与纯本地 OpenAI 兼容推理闭环指引（注：服务端调云端 ASR/检索时无法做零知识 E2EE） | 远期 / 暂缓 |

## 快速开始

### 1. 启动服务端与极薄 Web 管理台

需要 Go 1.27+（可选安装 `ffmpeg` 用于双轨拆声道）。

```bash
cd apps/server
export HEARD_AUTH_TOKEN="replace-with-strong-secret"
go run ./cmd/heard serve --listen 127.0.0.1:8080 --data-dir ./data
```

浏览器打开 `http://127.0.0.1:8080/`，在顶部填入 `HEARD_AUTH_TOKEN` 即可查看统计看板、回听原声、审阅草稿或拖拽上传音频。更多 CLI、MCP 与低配 VPS Docker 部署步骤见 [apps/server/README.md](apps/server/README.md)。

### 2. 打包并运行桌面托盘端（推荐，macOS / Windows）

桌面端单进程内嵌 `apps/recorder`，提供菜单栏/系统托盘状态、一键启停录制、原生设置页与 `outbox` 管理，同时保持与 `heard-recorder` CLI 控制面完全兼容：

```bash
# macOS（≥ 14.4，生成 Heard.app）
./apps/desktop/scripts/package-macos.sh --output-dir /tmp/heard-dist
open /tmp/heard-dist/Heard.app
```

Windows 便携包打包（`package-windows.ps1`）与开发说明见 [apps/desktop/README.md](apps/desktop/README.md)。

### 3. 纯命令行运行双轨内录器（`apps/recorder`）

需要 macOS ≥ 14.4（或 Windows 10 22H2+ / 11）与 Rust `stable` 工具链：

```bash
./apps/recorder/scripts/bundle-macos-app.sh
./apps/recorder/target/macos/HeardRecorder.app/Contents/MacOS/heard-recorder devices
```

首次录制需通过 `open -W -n apps/recorder/target/macos/HeardRecorder.app --args ...` 触发 macOS 系统音频与麦克风授权，详细用法（含 `config get/set`、Opus 压缩与 Windows 说明）见 [apps/recorder/README.md](apps/recorder/README.md)。

## 项目结构

```text
heard/
├── AGENTS.md                 # 架构红线、技术约束与协作规范
├── apps/
│   ├── desktop/              # Rust：macOS / Windows 原生菜单栏/托盘与设置界面（nsh 0.9.0）
│   ├── recorder/             # Rust：电脑极简双轨内录器（只采不转写，CLI + 可复用库）
│   ├── server/               # Go：收件箱、云端流水线、错字治理、Pull 底座、SQLite 记忆库、MCP/CLI 与极薄 Web 页
│   └── local-infer/          # 二期可选：本地无状态 ONNX 推理端（暂未实现）
├── contracts/
│   ├── ingest-meta.schema.json
│   └── mcp-tools.md
├── packages/
│   └── skill/                # 教外部 AI Agent 查记忆、看统计、提草稿的 SKILL.md
└── docs/
    ├── architecture.md              # 系统整体架构与低配 VPS 设计说明
    ├── background-handoff.md        # 项目背景与已拍板决策归档
    ├── desktop-gui-adr.md           # 桌面壳原型实测对比与 nsh 架构决策记录
    ├── phase2-plan.md               # 二期分 Issue 交付计划与进度
    ├── local-infer-architecture.md  # 二期本地推理端架构与云端声纹评估
    └── research/                    # macOS/Windows 系统内录一手调研档案
```

## 文档导航

- 服务端运行、错字治理、CLI、MCP 与 VPS Docker 部署：[apps/server/README.md](apps/server/README.md)
- 桌面托盘与设置端打包与开发：[apps/desktop/README.md](apps/desktop/README.md)
- 内录器打包、权限、Opus 压缩、配置热更新与 `outbox` 用法：[apps/recorder/README.md](apps/recorder/README.md)
- 整体架构与性能依据：[docs/architecture.md](docs/architecture.md)
- 桌面端选型实测与 ADR：[docs/desktop-gui-adr.md](docs/desktop-gui-adr.md)
- 二期交付计划与当前进度：[docs/phase2-plan.md](docs/phase2-plan.md)
- 接口与工具契约：[contracts/ingest-meta.schema.json](contracts/ingest-meta.schema.json)、[contracts/mcp-tools.md](contracts/mcp-tools.md)
- 电脑内录底层避坑实证：[docs/research/desktop-meeting-audio-capture/report.md](docs/research/desktop-meeting-audio-capture/report.md)
