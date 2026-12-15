# heard

`heard` 是一套个人语音记忆系统：电脑端负责无感采集双轨会议音频，轻量 Go 服务端负责云端转写、错字校对、统计分析与混合检索，再通过 Streamable HTTP MCP 与 `SKILL.md` 把记忆开放给你的 AI 助手，并通过内置 Web 管理台处理人工审阅与上传。

## 核心功能

### 电脑会议双轨录音与桌面端
- **免驱动双轨内录**：macOS（≥ 14.4）使用 CoreAudio Process Tap，Windows（10 22H2+ / 11）使用 WASAPI Process Loopback 并在通信流静音时自动降级到设备级内录；左声道录本地麦克风，右声道录远端会议声音。
- **稳定录制与压缩**：支持会议进程自动检测与音乐/视频软件黑名单、AirPods 蓝牙断流自愈、10 秒内存预录、60 秒防断电切片、离线队列自动重传，以及无损 WAV 或 48 kbps Ogg Opus 压缩。
- **原生桌面端与命令行**：`apps/desktop` 提供 macOS 菜单栏与 Windows 系统托盘、一键启停、上传队列查看与设置页（纯 Rust 单进程内嵌采集引擎，零 WebView）；也可单独运行无头命令行 `heard-recorder`。

### 录音豆与外部音频收件箱
- **统一导入、全天长录音切分与转写后文本去重**：支持 HTTP 上传、网页拖拽上传与 `inbox/` 目录监控（含 `inbox/plaud/`、`inbox/anker/`）；自动从文件名和音频容器元数据还原真实录制时间。8~24 小时全天连续单轨录音先归档为 `raw_recordings`，经可插拔 VAD 切分（优先按需调用轻量 Silero VAD CLI，自动回退 `ffmpeg` 静音检测）拆分为独立逻辑片段并裁剪内部长静音、精确映射回原录音时间戳（零音频文件磁盘复制）。跨设备不再在入库前按设备时钟硬切或合并，而是转写完成后基于文本锚点 + 时钟偏移（$\Delta t$）对齐核验：被电脑双轨完整覆盖的录音豆会话自动无损折叠到主会话下（保留原稿与音频，可随时查看或一键取消折叠），含额外线下交谈或双轨漏录内容的会话自动独立保留。
- **安克录音豆自动拉取**：内置 `AnkerLarkAdapter`，通过本机已授权的 `lark-cli` 增量拉取安克录音豆同步到飞书妙记的音频，按文件名时间戳还原录制起点并去重入库。
- **Plaud V2 自动拉取**：内置纯 Go `PlaudAdapter`，按增量游标拉取原音并安全托管 OAuth 令牌（`0600` 权限）；仅首次桌面登录需运行一次 `npx @plaud-ai/cli@latest login`，服务端零 Node.js 依赖。

### 云端转写、跨场声纹、通用会话治理与检索
- **云端流水线与通用会话类型**：对接 OpenAI 兼容或 Deepgram 云端转写与 Embedding/LLM 接口，自动拆轨转写、切块、生成摘要与说话人统计；会话类型覆盖 `meeting`、`conversation`、`voice_note`、`media_or_noise`，短片段（默认 ≤ 60 秒）走轻量处理路径，媒体外放与环境噪声默认折叠。
- **服务端自闭环跨场声纹识别（可选，默认关闭）**：Go 主进程保持零 CGO，通过同机轻量零 PyTorch ONNX Helper（CLI 短命子进程或回环 Sidecar，`apps/server/tools/onnx-helper`）提取说话人声纹向量，在单文件 SQLite 维护 `verified = 1` 防污染多原型底库，结合双轨左声道与 `#46` 跨设备 `[我]` 冷启动、规范本人（`is_self = 1`）单双轨统计/检索统一、LLM 交叉印证与历史追认，不阻塞主转写与检索，配套 glibc 容器镜像 `apps/server/Dockerfile.onnx` 与离线模型标定脚本 `calibrate.py`。
- **双层错字治理**：维护个人专有名词热词表透传给云端转写接口；可选开启 LLM 词级错字校对，结果写入校对层供检索和摘要使用，不篡改原始逐字稿。
- **单文件存储与低配部署**：使用单文件 SQLite（WAL + FTS5 全文检索 + 进程内向量余弦检索），零外部数据库与中间件，单静态二进制加 Docker 配置即可常驻 1C1G / 2C2G VPS。

### AI 助手接入与 Web 管理台
- **开放接口**：内置 **Streamable HTTP MCP**（`POST /mcp`，Bearer Token 鉴权，保持 7 个核心工具，支持单日时间轴查询、`kind` 筛选、噪声与重复副本折叠以及绝对壁钟时间戳），以及供外部 AI Agent 加载的 [packages/skill/SKILL.md](packages/skill/SKILL.md)；AI 建议修改摘要、标题或说话人姓名时生成待审草稿，经人确认后再应用。
- **极薄离线管理台**：内嵌纯静态 Web 页面，提供统计看板、单日时间轴与类型/说话人筛选、噪声与重复副本折叠开关（支持查看关联副本与一键取消折叠）、原声回听（支持拖拽进度定位）、草稿审阅（含声纹置信度、LLM 冲突提示、代表片段试听与批量审核）、说话人与声纹底库治理（改名、合并、撤销样本与历史回填）以及手动上传。

## 当前状态与已知限制

- **已完成实机验证**：服务端核心流水线、检索与管理台、macOS 桌面端与双轨内录、安克录音豆 `lark-cli` 自动同步、可选本地重算力推理端 `apps/local-infer`（macOS Apple Silicon Metal 实机基准与 `apps/server` `openai_compat` 端到端联调）。
- **尚未完成真机或硬件实测**：Windows 双轨内录与桌面托盘已通过交叉编译和单元测试，尚未在 Windows 真机实测；Plaud V2 自动拉取已通过单元测试、竞态与内存压测，真实账号同步需在绑定 Plaud 硬件设备的账号上补测；服务端自闭环声纹识别已通过全量单元测试与竞态检测，正式开启前建议用真实个人双轨/录音豆音频运行 `calibrate.py` 标定默认模型与阈值。
- **采集边界**：电脑端无法录到手机戴耳机通话或微信语音（需通过外部录音豆或导出音频导入）；同一浏览器多标签页的声音在系统层混在一起，无法按标签页拆分。
- **暂未实现的扩展**：服务端归档静态加密增强暂未实现。

## 快速开始

### 1. 启动服务端与 Web 管理台

需要 Go 1.27+（可选安装 `ffmpeg` 用于双轨拆声道与容器时间探测）。

```bash
cd apps/server
export HEARD_AUTH_TOKEN="replace-with-strong-secret"
go run ./cmd/heard --listen 127.0.0.1:8080 --data-dir ./data
# 亦兼容旧式启动：go run ./cmd/heard serve --listen 127.0.0.1:8080 --data-dir ./data
```

启动后访问 `http://127.0.0.1:8080/`，在顶部填入 `HEARD_AUTH_TOKEN` 即可使用管理台；外部 AI 客户端可直接连接 `POST http://127.0.0.1:8080/mcp`（Bearer Token 鉴权）。完整配置项、HTTP MCP、硬件自动同步与 VPS Docker 部署步骤见 [apps/server/README.md](apps/server/README.md)。

### 2. 打包并运行桌面端（macOS / Windows）

桌面端单进程内嵌录音引擎，提供托盘状态、一键启停、上传队列与设置页，并兼容 `heard-recorder` 命令行控制：

```bash
# macOS（≥ 14.4，生成 Heard.app）
./apps/desktop/scripts/package-macos.sh --output-dir /tmp/heard-dist
open /tmp/heard-dist/Heard.app
```

Windows 便携包打包脚本（`package-windows.ps1`）与开发说明见 [apps/desktop/README.md](apps/desktop/README.md)。

### 3. 纯命令行运行双轨内录器（`apps/recorder`）

需要 macOS ≥ 14.4（或 Windows 10 22H2+ / 11）与 Rust `stable` 工具链：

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
│   ├── desktop/              # Rust：macOS / Windows 原生菜单栏/托盘与设置界面（nsh 0.9.0）
│   ├── recorder/             # Rust：电脑双轨内录器（CLI 与可复用采集库）
│   ├── server/               # Go：纯服务进程（统一收件箱、硬件拉取适配器、云端流水线、SQLite 记忆库、Streamable HTTP MCP 与 Web 管理台）
│   └── local-infer/          # Rust + transcribe.cpp：可选本地 ASR + 场内说话人分离推理服务（OpenAI 兼容 diarized_json）
├── contracts/
│   ├── ingest-meta.schema.json
│   └── mcp-tools.md
├── packages/
│   └── skill/                # 外部 AI Agent 加载的记忆查询与草稿规范（SKILL.md）
└── docs/
    ├── architecture.md              # 系统整体架构与低配 VPS 设计说明
    ├── background-handoff.md        # 项目背景与前期决策归档
    ├── desktop-gui-adr.md           # 桌面壳选型实测对比与架构决策记录
    ├── local-infer-architecture.md  # 服务端自闭环声纹识别与可选本地推理端架构设计
    └── research/                    # macOS / Windows 系统内录底层调研档案
```

## 文档导航

- 服务端配置、HTTP MCP、硬件同步与 VPS 部署：[apps/server/README.md](apps/server/README.md)
- 桌面托盘与设置端打包和开发：[apps/desktop/README.md](apps/desktop/README.md)
- 命令行内录器权限、Opus 压缩、配置热更新与 `outbox`：[apps/recorder/README.md](apps/recorder/README.md)
- 系统架构与低配 VPS 性能依据：[docs/architecture.md](docs/architecture.md)
- 桌面端选型实测与架构决策：[docs/desktop-gui-adr.md](docs/desktop-gui-adr.md)
- 接口与工具契约：[contracts/ingest-meta.schema.json](contracts/ingest-meta.schema.json)、[contracts/mcp-tools.md](contracts/mcp-tools.md)
- 电脑内录底层避坑实证：[docs/research/desktop-meeting-audio-capture/report.md](docs/research/desktop-meeting-audio-capture/report.md)
