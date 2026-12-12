# heard

把你听过、说过的会议与对话统一收进个人 AI 记忆库：电脑端极简双轨内录 + 轻量云端处理中心 + 统计与混合检索 + MCP / CLI / Skill 开放接入。

## 当前状态

| 模块 | 范围 | 状态 |
|---|---|---|
| `apps/recorder`（macOS） | Rust 双轨内录、AirPods HFP 自愈、进程黑名单与会议感知、10 秒预录、60 秒防断电切片、离线 `outbox` 续传与本机控录 | **一期已完成** |
| `apps/server` | Go 单二进制、纯 Go SQLite（WAL + FTS5 + 内存余弦检索）、云端转写/向量/纪要流水线、MCP（stdio + Streamable HTTP）、CLI、极薄 `embed.FS` Web 管理台、VPS Docker 包 | **一期已完成** |
| `packages/skill` | 供外部 AI Agent 加载的记忆查询与草稿规范 (`SKILL.md`) | **一期已完成** |
| `apps/recorder`（桌面 GUI） | macOS / Windows 双端状态栏/托盘与简易配置页（服务地址/鉴权、自动检测、黑名单、`outbox` 队列与平台权限/告警提示；桌面壳方案如 Tauri 待定） | 二期规划 |
| `apps/recorder`（Windows） | `wasapi-rs` 进程内录与自动降级、Opus 编码 | 二期规划 |
| `apps/server`（硬件收件箱集成） | 可插拔 Pull 拉取源：集成安克录音豆（经 `lark-cli` 拉取飞书妙记录音）与 Plaud（经官方 `@plaud-ai/cli` / MCP V2 增量拉取 + `inbox/` 兜底） | 二期规划 |
| `apps/server`（错字治理） | 个人热词表（ASR `prompt` / `keyterm` 引导）+ LLM 稀疏词级 Patch 校对（双层存储，保留原始逐字稿不可变） | 二期规划 |
| `apps/server`（隐私与加密） | 归档音频/数据库静态加密方案评估与纯本地 OpenAI 兼容推理闭环指引（暂缓；注：服务端调云端 ASR/检索时无法做零知识 E2EE） | 远期 / 暂缓 |
| `apps/local-infer` | 可选本地无状态 ONNX 声纹推理节点 | 二期规划 |

## 快速开始

### 1. 启动服务端与极薄 Web 管理台

需要 Go 1.27+（可选安装 `ffmpeg` 用于双轨拆声道）。

```bash
cd apps/server
export HEARD_AUTH_TOKEN="replace-with-strong-secret"
go run ./cmd/heard serve --listen 127.0.0.1:8080 --data-dir ./data
```

浏览器打开 `http://127.0.0.1:8080/`，在顶部填入 `HEARD_AUTH_TOKEN` 即可查看统计看板、回听原声、审阅草稿或拖拽上传音频。更多 CLI、MCP 与低配 VPS Docker 部署步骤见 [apps/server/README.md](apps/server/README.md)。

### 2. 打包并运行 macOS 双轨内录器

需要 macOS ≥ 14.4 与 Rust `stable` 工具链。

```bash
./apps/recorder/scripts/bundle-macos-app.sh
./apps/recorder/target/macos/HeardRecorder.app/Contents/MacOS/heard-recorder devices
```

首次录制需通过 `open -W -n apps/recorder/target/macos/HeardRecorder.app --args ...` 触发 macOS 系统音频与麦克风授权，详细用法见 [apps/recorder/README.md](apps/recorder/README.md)。

## 项目结构

```text
heard/
├── AGENTS.md                 # 架构红线、技术约束与协作规范
├── apps/
│   ├── recorder/             # Rust：电脑极简双轨内录器（只采不转写）
│   ├── server/               # Go：收件箱、云端流水线、SQLite 记忆库、MCP/CLI 与极薄 Web 页
│   └── local-infer/          # 二期可选：本地无状态 ONNX 推理端
├── contracts/
│   ├── ingest-meta.schema.json
│   └── mcp-tools.md
├── packages/
│   └── skill/                # 教外部 AI Agent 查记忆、看统计、提草稿的 SKILL.md
└── docs/
    ├── architecture.md              # 系统整体架构与低配 VPS 设计说明
    ├── background-handoff.md        # 项目背景与已拍板决策归档
    ├── local-infer-architecture.md  # 二期本地推理端架构与云端声纹评估
    └── research/                    # macOS/Windows 系统内录一手调研档案
```

## 文档导航

- 服务端运行、CLI、MCP 与 VPS Docker 部署：[apps/server/README.md](apps/server/README.md)
- macOS 内录器打包、权限、会议感知与 `outbox` 用法：[apps/recorder/README.md](apps/recorder/README.md)
- 整体架构与性能依据：[docs/architecture.md](docs/architecture.md)
- 接口与工具契约：[contracts/ingest-meta.schema.json](contracts/ingest-meta.schema.json)、[contracts/mcp-tools.md](contracts/mcp-tools.md)
- 电脑内录底层避坑实证：[docs/research/desktop-meeting-audio-capture/report.md](docs/research/desktop-meeting-audio-capture/report.md)
