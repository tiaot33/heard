# heard

> 把你听过、说过的会议与对话统一收进私人 AI 记忆库：电脑极简双轨内录 + 轻量云端处理中心 + 统计与检索 + MCP / CLI / Skill 开放接入。

## 项目结构

```text
heard/
├── AGENTS.md                 # 架构红线、技术约束与协作规范
├── docs/
│   ├── background-handoff.md        # 项目背景交接与已拍板决策
│   ├── architecture.md              # 系统整体架构与低配 VPS 设计说明
│   ├── local-infer-architecture.md  # 可选本地推理端（声纹等）架构与云端 API 评估
│   └── research/                    # macOS/Windows 系统内录深度调研与核查
├── contracts/
│   ├── ingest-meta.schema.json
│   └── mcp-tools.md
├── apps/
│   ├── recorder/                    # Rust：电脑极简双轨内录器（只采不转写）
│   ├── server/                      # Go：统一收件箱、云端处理流水线、SQLite 记忆库、MCP & CLI
│   └── local-infer/                 # 可选：本地算力推理端（无状态 ONNX，首期跑声纹特征提取）
└── packages/
    └── skill/                # 教 AI Agent 查记忆、看统计、提草稿的 SKILL.md
```

## 快速阅读顺序

1. [docs/background-handoff.md](docs/background-handoff.md) — 了解项目来龙去脉与当前状态
2. [docs/architecture.md](docs/architecture.md) — 了解整条音频→转写→记忆→AI 接入链路
3. [contracts/ingest-meta.schema.json](contracts/ingest-meta.schema.json) 与 [contracts/mcp-tools.md](contracts/mcp-tools.md) — 了解核心接口契约
4. [docs/research/desktop-meeting-audio-capture/report.md](docs/research/desktop-meeting-audio-capture/report.md) — 开发电脑内录器前必读的避坑手册
