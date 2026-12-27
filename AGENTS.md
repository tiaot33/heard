# AGENTS.md — heard

`heard` 是一套**个人全场景语音记忆系统**：用极简电脑双轨内录器采集会议声音，经由统一音频收件箱汇聚到轻量 Go 服务端完成云端转写、说话人归类、统计分析与 AI 纪要，最终通过 Streamable HTTP MCP + `SKILL.md` 开放给个人 AI 使用，并通过内置 Web 管理台承接人工审阅与日常操作。

> **项目现状与交接必读**：本项目从 `/Users/dur/code/airpods-record` 的路线 B 方案独立拆出（不含硬件录音豆研发）。当前仓库已包含完整可运行的核心模块：跨平台双轨采集器 `apps/recorder`（macOS CoreAudio Process Tap + Windows WASAPI Process Loopback/自动降级 + 无损 WAV / BSD Ogg Opus 编码 + `config.json` 热更新）、原生桌面托盘与设置端 `apps/desktop`（`longbridge/nsh` 0.9.0，单进程内嵌 `heard_recorder`）、Go 服务端 `apps/server`（纯启停服务进程、统一收件箱、`inbox/plaud` 与 `inbox/anker` 时间提取、安克录音豆 `lark-cli` 与纯 Go Plaud V2 拉取适配器、个人热词表与 LLM 稀疏词级错字校对、SQLite 混合检索、Streamable HTTP MCP 与离线 Web 管理台）以及 `packages/skill`。尚未在真实外部硬件环境实测的项为 Windows 真机录制/桌面端验证与已绑定设备的 Plaud 账号实测；`apps/server` 内置跨场声纹自闭环与可选本地重算力节点 `apps/local-infer`（Rust 薄守护进程 + 托管官方预编译 `CrispASR` `v0.8.61` 子进程）均已实现，归档静态加密增强暂缓。开始修改代码前，请先阅读 [docs/architecture.md](docs/architecture.md)、[docs/background-handoff.md](docs/background-handoff.md)、[docs/desktop-gui-adr.md](docs/desktop-gui-adr.md) 与 [docs/local-infer-architecture.md](docs/local-infer-architecture.md)。

---

## 1. 核心架构原则与模块边界（不可破坏）

1. **采集端与处理端彻底解耦**：
   - `apps/recorder`（Rust）与单进程内嵌它的 `apps/desktop`（Rust）只做**电脑双轨录音 + 断电切片暂存 + 上传到收件箱 + 托盘/基础配置交互**，严禁把转写、LLM、数据库或搜索引擎塞进电脑录音软件或桌面壳。
   - `apps/recorder` / `apps/desktop` 与 `apps/server` 之间只通过标准契约（`POST /api/v1/ingest/upload` 或本地监控目录 + `contracts/ingest-meta.schema.json`）通信，绝不直接读写服务端数据库。
   - 保持收件箱协议通用：后续任何外部录音豆导出文件、iPhone 语音备忘录、快捷指令上传或自研硬件都走同一个入口。
2. **服务端纯接云端 API，面向低配 VPS（1C1G / 2C2G）极简部署**：
   - `apps/server`（Go）编译为单一静态二进制，是纯服务端启停进程（无服务端查询/运维 CLI），内置 HTTP 收件箱、目录监听、异步处理流水线、Streamable HTTP MCP（`POST /mcp`）与极薄 Web 管理页（`embed.FS`）。
   - **不在 VPS 上跑本地 PyTorch / 重型 ASR**：转写与场内说话人分离（吐 `spk_0 / spk_1`）、向量 Embedding、AI 纪要与说话人姓名推断默认调用云端 API；跨场声纹向量提取与匹配归属 `apps/server` 自闭环（Go 主进程保持 `CGO_ENABLED=0` 零 CGO，通过短命轻量 ONNX Helper 子进程或同机 Sidecar 复用 Silero VAD 与声纹向量提取，确保不接本地算力也能完整闭环）。如需省转写费或全私网离线，再通过可选独立重算力节点 `apps/local-infer` 运行**本地 ASR + 场内说话人分离**，经标准 OpenAI 兼容接口（`diarized_json`）接入 `apps/server`。
   - **零外部中间件**：使用单文件 **SQLite（WAL 模式）** 存结构化数据 + **FTS5 中文全文索引** + **向量字节块（BLOB）**，语义检索在 Go 进程内按需过滤后做内存余弦计算（个人年量级 3~5 万切片，内存几十 MB、耗时 5~15 ms），不引入 PostgreSQL / Redis / Milvus / Qdrant。
3. **不篡改原始逐字稿**：
   - 外部 Agent 建议修改纪要、标题或说话人真实姓名时，通过 `propose_edit` 生成待审草稿（含 diff），经人确认后再应用。

---

## 2. 技术栈约定

- **本地电脑采集端 (`apps/recorder`)**：**Rust**
  - macOS 系统内录：`cidre`（MIT，CoreAudio Process Tap），搭配 `ringbuf`（SPSC 无锁缓冲）与 `rubato`（MIT，动态抗混叠重采样）
  - 本地麦克风：macOS 走 `cpal`（Apache-2.0，亦用于设备列举）；Windows 走原生 `wasapi`（`WindowsMicCapture`，硬编码 `autoconvert: false` 严禁 `AUTOCONVERTPCM`）
  - Windows 进程内录：`wasapi`（MIT，`wasapi-rs`）+ `windows` / `windows-core`（MIT/Apache-2.0）
  - 音频切片封装：60 秒 PCM16 WAV 防断电切片，封存默认无损 WAV，可选 `opus-pure`（BSD-3-Clause）48 kbps 独立双轨 Ogg Opus（避开 LGPL 的 MP3 编码器）
- **桌面托盘与设置壳 (`apps/desktop`)**：**Rust**
  - 基于 `longbridge/nsh` 0.9.0 纯 Rust 模式（`default-features = false`，零 QuickJS、零 WebView，精确锁版本 `=0.9.0`），单进程内嵌 `heard_recorder::runtime::RecorderRuntime`（详见 [docs/desktop-gui-adr.md](docs/desktop-gui-adr.md)），反向不污染无头 `apps/recorder` 依赖图
- **服务端 & AI 接入层 (`apps/server`)**：**Go**
  - 单文件 SQLite（优先纯 Go `modernc.org/sqlite` 避免跨平台 CGO 负担，确认启用 FTS5）
  - 可选依赖系统 `ffmpeg` 用于立体声拆单声道/轻量转码，以及轻量 ONNX Helper（短命子进程 / 同机 Sidecar，承载 Silero VAD 与跨场声纹向量提取，支持 `onnx.threads` 配置线程数，Go 主进程保持零 CGO）；官方 `apps/server/Dockerfile` 统一为 `debian:bookworm-slim` 单镜像并内置经 SHA256 校验的 `/models/silero_vad.onnx`（MIT）与 `/models/cnceleb_resnet34_LM.onnx`（Apache-2.0，默认 `wespeaker-cnceleb-resnet34-lm-v1`）
  - Streamable HTTP MCP（`POST /mcp`）+ HTTP API + 极薄 Web 管理台
- **可选本地重算力推理端 (`apps/local-infer`)**：**Rust** 薄守护进程 + 托管官方预编译 **`CrispStrobe/CrispASR` `v0.8.61`** 子进程（MIT、C++/`ggml`、零 Python、零 ONNX、零 C-ABI FFI），默认推荐栈为 `VibeVoice-ASR` GGUF（MIT，默认 `Q4_K_M` ~4.59 GB / 可选 `Q8_0` ~9.01 GB，内置说话人分离）+ `Qwen3-ForcedAligner-0.6B`（Apache-2.0，~504 MB，仅对非占位洁净段调用 `--align-only` 产出词级时间戳并支持 `RC=10` 无损降级）；备选通用 16 kHz 栈通过托管 `crispasr --server` 运行并可配 `--diarize-method foxnose`（CC-BY-4.0 权重）或 `sortformer`（OpenMDW-1.1 权重），闲置触发 `idle_unload_sec` 直接 `kill` 子进程 100% 归还内存。对外仅暴露 OpenAI 兼容 `/v1/audio/transcriptions`（`diarized_json` / `verbose_json`，含段内 `words` 词级时间戳）与 `/healthz`，不承载 VAD / 声纹提取，不维护声纹底库与业务数据库
- **开源许可证红线**：
  - 所有 Go / Rust 代码依赖与显式调用的音频编码器（统一使用 BSD-3-Clause `libopus` / `opus-pure` Ogg Opus）严格遵循商用友好的 **MIT / Apache-2.0 / BSD**，严禁引入 GPL-3.0 强传染代码依赖（如 `librepods`、`MagicPodsCore`）或调用 `libmp3lame`（LGPL）等 MP3 编码器。
  - **外部系统 `ffmpeg` 边界说明**：服务端（`apps/server`）仅以独立外部 OS 子进程方式调用宿主机或容器中的系统 `ffmpeg` 二进制（不静态链接、不走 CGO），编码参数统一走 `libopus`；因此 Go / Rust 产物本身保持宽松许可证，但 Alpine / Debian 发行版 Docker 镜像预装的系统 `ffmpeg` 软件包本身遵循 `GPL-2.0-or-later AND LGPL-2.1-or-later`，完整 Docker 镜像分发须包含并遵循对应发行版软件包许可。

---

## 3. 电脑端内录硬性技术红线（动手前必看）

完整一手证据与交叉核查见 [docs/research/desktop-meeting-audio-capture/report.md](docs/research/desktop-meeting-audio-capture/report.md) 与 [verify.md](docs/research/desktop-meeting-audio-capture/verify.md)：

1. **macOS 走 CoreAudio Process Tap（系统基线 ≥ 14.4），彻底放弃 ScreenCaptureKit 与虚拟声卡**：
   - 必须**非沙盒 + Developer ID 公证直发**（不上 Mac App Store）。
   - **严禁同进程开启 Apple VPIO**（会静默破坏 Process Tap 并导致会议软件麦克风异常）。
   - 空闲时必须销毁 Tap 以熄灭菜单栏紫色录音指示灯。
   - **戴 AirPods / 蓝牙耳机必配断流 Watchdog**：切通话模式（HFP）或通话中按音量键都可能静默卡死 Tap，监测无回调或全零 2~5 秒自动重建；且不能盲信 `kAudioTapPropertyFormat`，防止采样率漂移导致录音变“2 倍速花栗鼠”。
2. **Windows 必须实现“Process Loopback 为主 + 设备级 Loopback 自动降级”**：
   - 常规走 Process Loopback（支持按进程黑名单排除音乐/视频，且绕过蓝牙 HFP Bypass 吐 0 字节缺陷）。
   - 应对 Windows 静默吞掉 `AudioCategory_Communications`（如 New Teams 桌面端人声全静音）的系统 Bug：检测到目标会议活跃却录不到有效音频时，自动降级到设备级 Loopback。
   - 采集本地麦克风时**严禁传 `AUTOCONVERTPCM`**（否则 Win11 24H2/25H2 会静默衰减 -82 dB）。
3. **默认策略与已知盲区**：
   - 电脑端默认**全局系统内录 + 黑名单排除**（屏蔽音乐、视频等娱乐进程），物理双轨：**左声道 = 我（本地麦），右声道 = 远端会议声音**；带 10 秒内存预录，每 60 秒切片落盘防断电丢稿。
   - 诚实接受盲区：手机戴耳机通话/微信语音无法由电脑端覆盖（靠外部导入）；同一浏览器多标签页声音在系统层混在一起无法按标签页分离。

---

## 4. 仓库目录结构

- `AGENTS.md`：本文件，架构红线与协作规范。
- `docs/usage.md`、`docs/configuration.md`、`docs/development.md`、`docs/architecture.md`：整仓完整文档四件套（端到端部署使用、跨组件配置与联调对照、全仓开发联调发布、全系统四层架构）。
- `docs/background-handoff.md`：从前期调研与讨论带入的背景与决策演进归档。
- `docs/desktop-gui-adr.md`：桌面端托盘与配置界面 4 方案实测对比及 `longbridge/nsh` 架构决策记录（ADR）。
- `docs/local-infer-architecture.md`：服务端自闭环跨场声纹识别与可选本地推理端（`apps/local-infer`：本地 ASR + 场内说话人分离）专题架构设计。
- `docs/research/desktop-meeting-audio-capture/`：macOS/Windows 电脑会议内录深度调研报告、独立核查（`verify.md`）与四个一手专题笔记（`notes/`）。
- `contracts/`：前后端与 AI 工具契约（`ingest-meta.schema.json`、`mcp-tools.md`）。
- `apps/recorder/`：Rust 电脑极简双轨内录器（无头 CLI / `daemon` 与可复用核心库 `heard_recorder`；内置 `docs/{usage,configuration,development,architecture}.md`）。
- `apps/desktop/`：Rust 跨平台（macOS / Windows）原生菜单栏/托盘与配置界面（基于 `nsh` 0.9.0 内嵌 `heard_recorder`；内置 `docs/{usage,configuration,development,architecture}.md`）。
- `apps/server/`：Go 纯服务进程（统一收件箱、云端转写/校对/纪要流水线、Pull 同步底座、SQLite 记忆与统计库、Streamable HTTP MCP 与极薄 Web 管理台；内置 `docs/{usage,configuration,development,architecture}.md`）。
- `apps/local-infer/`：Rust 薄守护进程 + 托管官方预编译 `CrispASR` 子进程可选本地重算力推理端（本地 ASR、场内说话人分离与词级时间戳对齐，被动监听端口暴露 OpenAI 兼容 `diarized_json` 接口；内置 `docs/{usage,configuration,development,architecture}.md`）。
- `packages/skill/`：供外部 AI Agent 加载的 `SKILL.md`。
- `.agents/skills/`：仓库内项目级验收与不变量验证 Skill。

### 仓库内验证 Skill

- **端到端黑盒验收**（[.agents/skills/verify-heard/SKILL.md](.agents/skills/verify-heard/SKILL.md)）：改动 Web 管理台、HTTP API、热切换、Ogg Opus 音频精校或完整音频处理流水线后，用隔离端口和临时目录冷启动验证真实用户路径并留存截图证据。
- **形式化与属性不变量验证**（[.agents/skills/verify-heard-invariants/SKILL.md](.agents/skills/verify-heard-invariants/SKILL.md)）：改动运行时热切换、`LocalInferMonitor`、`Service` 声纹快照、`SeedASR` 重试幂等、`SelectCleanSpans`、词级时间戳移位、稀疏校对护栏或密钥脱敏时，运行 TLA+ 模型（经 `/statechart`）与 Go 属性测试套件。

---

## 5. 写作与沟通约定

- 面向人类阅读的文档默认使用**简明中文**：先给结论、少堆缩写术语、诚实写明限制与代价。
- 除非用户明确要求，不在方案文档里主动塞排期或甘特图。
