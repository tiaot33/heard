# `heard` 整仓系统架构文档

本文描述 `heard` 全系统的顶层边界、四层解耦结构、跨组件数据流、部署拓扑、全栈选型红线与系统级架构决策，面向系统维护者、跨组件开发者与自托管部署者。

配套整仓文档：[整仓使用与部署指南](usage.md) · [整仓配置与联调参考](configuration.md) · [整仓开发与发布指南](development.md)

各组件内部模块分解、代码级接口与详细状态机请直接查阅对应组件架构文档：
- 采集核心：[`apps/recorder/docs/architecture.md`](../apps/recorder/docs/architecture.md)
- 桌面托盘壳：[`apps/desktop/docs/architecture.md`](../apps/desktop/docs/architecture.md)
- 核心服务端：[`apps/server/docs/architecture.md`](../apps/server/docs/architecture.md)
- 可选本地推理端：[`apps/local-infer/docs/architecture.md`](../apps/local-infer/docs/architecture.md)

---

## 1. 利益相关方与核心关注点

| 利益相关方 | 核心关注点 | 对应章节 |
| --- | --- | --- |
| **自托管部署者** | 一台 1C1G / 2C2G 低配 VPS 能不能稳定常驻？电脑端、VPS 与可选本地推理节点之间谁连谁、怎么组网？ | 第 2 节、第 5 节、第 9 节 |
| **跨组件开发者** | 四个组件各自的边界是什么？修改某个组件时通过什么契约协作、不会破坏谁？ | 第 2 节、第 3 节、第 4 节 |
| **安全与许可证评审者** | 凭据、原声文件和原始逐字稿如何受保护？全栈是否严守商用友好宽松许可证？ | 第 5 节、第 6 节、第 7 节 |
| **桌面音频维护者** | macOS 与 Windows 内录有哪些不能触碰的底层系统红线和已知盲区？ | 第 8 节、第 9 节 |

---

## 2. 系统上下文与四层解耦全景

`heard` 坚持**采集端与处理端彻底解耦、服务端轻量纯 Go、推理算力可按需外挂**四层原则：

1. **采集层**（`apps/recorder` + `apps/desktop`）：只负责电脑双轨采集、防断电切片与断网续传，绝不包含转写、LLM、数据库或检索。
2. **统一音频收件箱层**（`apps/server` `ingest` + `pullsync`）：电脑内录、目录同步、网页上传与录音豆云端拉取共用同一套元数据契约与 SHA-256 幂等入口。
3. **处理与存储中心**（`apps/server` + 同机伴生 `tools/onnx-helper`）：单文件 SQLite 承载结构化数据、全文索引、语义向量与声纹底库；重型 ASR / Embedding / LLM 默认调用云端 API，可选切到独立推理节点 `apps/local-infer`。
4. **AI 接入与人工审阅层**（`apps/server` MCP / Web + `packages/skill`）：对外暴露 Streamable HTTP MCP 与极薄离线 Web 管理台，所有修订走待审草稿，永不篡改原始逐字稿。

```mermaid
flowchart LR
    subgraph L1["1. 采集与音频来源层"]
        Desktop["apps/desktop & apps/recorder (Rust)\n电脑双轨采集（左=我 / 右=远端）\n切片 · 离线 outbox · 本机控录 IPC"]
        External["外部音频源\n同步目录 inbox/ · 录音豆导出 · 手机备忘录"]
        CloudDev["录音豆云端服务\nPlaud V2 / 安克飞书妙记"]
    end

    subgraph L23["2 & 3. 统一收件箱、处理与存储中心（apps/server, Go 静态二进制）"]
        Server["apps/server (heard)\n收件箱 · 异步任务流水线 · 跨设备去重\n自闭环跨场声纹调度 · 混合检索 · MCP · Web"]
        SQLite[("单文件 SQLite (WAL + FTS5 + 向量 BLOB)\n+ 单份音频归档目录 archive/")]
        Helper["同机轻量伴生工具\nffmpeg / Silero VAD / heard-onnx-helper"]
    end

    subgraph Compute["可切换推理算力层（二选一 / 混用）"]
        CloudAPI["云端 API（默认）\nOpenAI 兼容 / Deepgram ASR\nEmbedding / LLM"]
        LocalInfer["apps/local-infer（可选, Python MLX）\n被动监听端口：本地 ASR + 场内分离\n(VibeVoice-ASR-8bit + Qwen3-ForcedAligner-bf16)"]
    end

    subgraph L4["4. 消费层"]
        AI["外部 AI 客户端\nClaude / Cursor / Codex / Antigravity\n加载 packages/skill/SKILL.md"]
        Browser["个人浏览器\n内置离线 Web 管理台"]
    end

    Desktop -->|"HTTPS 主动推送\nPOST /api/v1/ingest/upload"| Server
    External -->|"目录轮询 / 浏览器拖拽上传"| Server
    Server -->|"HTTPS / lark-cli 增量拉取"| CloudDev
    Server <-->|"WAL 读写与本地归档"| SQLite
    Server -->|"按需单线程短命子进程 / 回环 HTTP"| Helper
    Server -->|"HTTPS 主动调用"| CloudAPI
    Server -.->|"可选：内网 / Tailscale 主动调用\nPOST /v1/audio/transcriptions"| LocalInfer
    AI -->|"Streamable HTTP MCP\nPOST /mcp (Bearer)"| Server
    Browser -->|"HTTPS (Bearer + Audio Cookie)\nGET / 与 /api/v1/*"| Server
```

*图 1：`heard` 全系统上下文与四层交互图（所有实线/虚线箭头均代表网络或进程调用的主动发起方向）*

---

## 3. 组件职责边界与契约

| 组件 | 负责范围 | 明确不负责 | 对外契约与内部架构 |
| --- | --- | --- | --- |
| **`apps/recorder`**（Rust） | macOS / Windows 双轨内录、会议感知与黑名单、可选内存预录（默认关闭）、60s 切片、WAV / 48 kbps 独立双轨 Ogg Opus 封存、`outbox` 离线续传、本机 Unix Socket / Named Pipe 控录、`heard_recorder` 复用库 | 转写、声纹、LLM、数据库、搜索、图形界面 | 上报契约：[ingest-meta.schema.json](../contracts/ingest-meta.schema.json)<br>内部架构：[apps/recorder/docs/architecture.md](../apps/recorder/docs/architecture.md) |
| **`apps/desktop`**（Rust） | 单进程内嵌 `heard_recorder`，提供 macOS 菜单栏 / Windows 系统托盘、一键启停、自动检测开关、队列查看、原生配置窗与平台权限引导 | 转写、LLM、数据库、搜索；反向不向 `apps/recorder` 引入 GUI 依赖 | 共享 `apps/recorder` 的 `config.json` 与本机 IPC<br>内部架构：[apps/desktop/docs/architecture.md](../apps/desktop/docs/architecture.md) |
| **`apps/server`**（Go + `tools/onnx-helper`） | 统一收件箱、硬件拉取（安克 / Plaud）、长录音 VAD 切分、转写/校对/切块/摘要编排、转写后跨设备文本去重折叠、自闭环跨场声纹识别、SQLite 混合检索、Streamable HTTP MCP、极薄离线 Web 管理台 | 电脑音频采集、重型本地 ASR 推理、查询/运维 CLI、`stdio` MCP | MCP 契约：[mcp-tools.md](../contracts/mcp-tools.md)<br>内部架构：[apps/server/docs/architecture.md](../apps/server/docs/architecture.md) |
| **`apps/local-infer`**（Python + MLX） | 被动监听 HTTP 端口，在 Apple Silicon Mac 上通过隔离 `mlx-audio` Worker 运行 `VibeVoice-ASR-8bit`（原生 24 kHz 说话人分离）与可选 `Qwen3-ForcedAligner-0.6B-bf16`（词级对齐），输出匿名 `spk_0 / spk_1` 与单调词级时间戳 | 主动连接 `apps/server`、承载 Silero VAD / WeSpeaker 声纹、访问 SQLite、保存原始音频/逐字稿、跨场声纹底库匹配 | 协议：OpenAI 兼容 `POST /v1/audio/transcriptions`（`verbose_json` / `diarized_json`）、`GET /healthz`、`POST /v1/runtime/unload`<br>内部架构：[apps/local-infer/docs/architecture.md](../apps/local-infer/docs/architecture.md) |
| **`packages/skill`** | 指导外部 AI Agent 合理分页读取时间轴与逐字稿、强制溯源引用、遵循草稿审批与维护热词表 | 不含可执行代码 | 规范文件：[packages/skill/SKILL.md](../packages/skill/SKILL.md) |

---

## 4. 跨组件端到端数据流

```mermaid
flowchart TD
    S0["1. 音频入库\n电脑双轨 HTTPS 上传 / inbox 监控 / 硬件拉取 / Web 上传\n按 SHA-256 幂等单份归档至 archive/"] --> S1{"是否为单轨连续长录音?\n(默认 >= 20 分钟)"}

    S1 -->|"是"| Slice["2. 异步长录音切分 (slice)\nSilero VAD CLI (单线程) 或自动回退 ffmpeg\n写入 raw_recordings 并生成逻辑会话 sessions\n仅记录偏移映射 active_spans_json（磁盘零副本复制）"]
    S1 -->|"否"| ASR

    Slice --> ASR["3. 异步转写与跨窗缝合 (transcribe)\n• 双轨：ffmpeg 拆左 [我] (verbose_json) + 右远端 (diarized_json)\n• 单轨：按需裁剪后发 diarized_json 吐 spk_0 / spk_1\n• 超窗切分后自动执行 L2 跨窗声纹缝合（失败静默降级）\n• 后端：云端 Seed-ASR / OpenAI 兼容 / Deepgram 或可选 apps/local-infer"]

    ASR --> Post["4. 校对、预匹配、向量化与摘要\n• 可选 LLM 稀疏词级校对仅写 corrected_text（原文 text 永不修改）\n• 摘要前 5s 同步只读声纹预匹配，将高置信真名注入纪要上下文\n• 切 300~500 字语义块并调 Embedding 存入 SQLite 向量 BLOB\n• 归类 kind (meeting/conversation/voice_note/media_or_noise) 并生成摘要与草稿"]

    Post --> Dedup["5. 写事务内跨设备文本去重\n±5m 窗口内混合词元锚点投票估计时钟偏移 Δt\n时间单调覆盖 + 窗外对话保护 + 左右轨竞争归属\n被电脑双轨完整覆盖的外部会话无损标记 duplicate_of_session_id 折叠"]

    Dedup --> VP{"已开启跨场声纹\n且非 media_or_noise?"}
    VP -->|"是"| VPJob["6. 异步自闭环声纹与聚簇 (voiceprint，不阻塞检索)\nL1 洁净切片 + 子窗离群过滤 -> 同机 ONNX Helper 提向量\n双轨左轨与跨设备强对齐自动冷启动 [我]\nL3 同设备加权 Top-3 匹配 + 均衡淘汰 + 历史追认；L4 未命名读时聚类 + 跨场名字推荐"]
    VP -->|"否"| Serve["7. 对外服务\nStreamable HTTP MCP (POST /mcp) + 离线 Web 管理台 (GET /)"]
    VPJob --> Serve
```

*图 2：从音频入库到 AI 检索与跨场声纹认人的端到端核心数据流*

---

## 5. 部署拓扑与网络通信方向

跨机部署时务必分清**谁监听端口、谁主动发起连接**：

| 部署拓扑 | 各组件位置 | 网络流向（主动方 → 监听方） | 适用场景与安全要点 |
| --- | --- | --- | --- |
| **拓扑 A：本机一体** | `desktop` + `server`（+ 可选 `local-infer`）全跑在同一台 Mac / 主机 | `desktop` → `127.0.0.1:4327` (`server`)<br>`server` → `127.0.0.1:8090` (`local-infer`) | 个人单机体验、开发调试；零公网暴露、延迟最低 |
| **拓扑 B：公网低配 VPS + 电脑桌面端（默认推荐）** | `server` 跑在 1C1G / 2C2G 公网 VPS（配 HTTPS 反代）；`desktop` 跑在日常工作电脑；ASR/LLM 走云端 API | `desktop` → `https://<域名>` (`server`)<br>`server` → 云端 API<br>外部 AI / 浏览器 → `https://<域名>` (`server`) | 7×24 全天候收录（含录音豆同步与手机 MCP 访问）；电脑合盖不影响历史查询 |
| **拓扑 C：公网 VPS + 私有隧道本地推理节点** | `server` 在公网 VPS；`local-infer` 在家里 Apple Silicon Mac；两端经 Tailscale / WireGuard 互联 | `desktop` → `https://<域名>` (`server`)<br>`server` → `http://100.x.y.z:8090` (`local-infer`) | 省去云端 ASR 费用且音频不出私网；**切勿把 `local-infer` 暴露到公网**，其配置中的 `server.listen_addr` 仅绑定虚拟网卡地址且强制设置 `auth.api_key` |

> **关键排障提醒**：`apps/local-infer` 配置文件中的 `server.listen_addr` 是它**自己**的监听地址；让 `apps/server` 调用它时，修改的是 **`apps/server/config.yaml`** 中的顶层 `local_infer.url` 与 `local_infer.api_key`（同机默认 `127.0.0.1:8090` 零配置自动探测）。

---

## 6. 全栈技术栈与开源许可证红线

全栈坚持商用友好宽松许可证（**MIT / Apache-2.0 / BSD / ISC / Zlib / Unicode-3.0 / OpenMDW-1.1**），严禁引入 GPL / LGPL 传染依赖或未经评估的运行时依赖：

| 模块 | 核心依赖与技术栈 | 许可证与构建约束 |
| --- | --- | --- |
| **`apps/recorder`**（Rust） | macOS：`cidre`（CoreAudio Process Tap）+ `cpal`（麦克风与设备枚举）；Windows：`wasapi`（Process/Device Loopback 与原生 `WindowsMicCapture`）+ `windows`；公共：`ringbuf`、`rubato`、`opus-pure`（48 kbps 独立双轨 Ogg Opus） | 100% MIT / Apache-2.0 / BSD；避开 LGPL MP3 编码器 |
| **`apps/desktop`**（Rust） | `longbridge/nsh` 精确锁版本 `=0.9.0`（`default-features = false`）+ 内嵌 `heard_recorder` 库 | 零 WebView、零 QuickJS、零 MPL-2.0；CI 通过 `check-licenses.py` 双平台强制门禁 |
| **`apps/server`**（Go `1.27.3`） | `modernc.org/sqlite`（纯 Go SQLite + WAL + FTS5）、官方 Go MCP SDK、`embed.FS` 纯离线 Web UI、系统 `ffmpeg` / `ffprobe`（子进程调用）、`tools/onnx-helper`（零 PyTorch ONNX Runtime，支持 `onnx.threads` 配置） | `CGO_ENABLED=0` 纯 Go 静态单二进制；不静态链接 `ffmpeg`；统一 `Dockerfile`（`debian:bookworm-slim`）内置 `heard-onnx-helper` 与经 SHA256 校验的 Silero VAD / WeSpeaker 模型 |
| **`apps/local-infer`**（Python `3.11+` / `uv`） | `FastAPI`、`uvicorn`、`mlx-audio`（默认 `VibeVoice-ASR-8bit` + `Qwen3-ForcedAligner-0.6B-bf16`）、隔离 Worker 子进程、系统 `ffmpeg`（子进程解码 24 kHz WAV） | 全栈 MIT / Apache-2.0 / BSD，零 ONNX，仅支持 Apple Silicon Mac；仅暴露 `/v1/audio/transcriptions`、`/healthz` 与 `/v1/runtime/unload`；空闲满 `idle_unload_sec` 或客户端断连直接 `SIGKILL` Worker 进程组 100% 归还 GPU/内存 |

---

## 7. 全系统关键架构决策汇总

| 决策 | 回应的关注点 | 备选方案与取舍 | 详述文档 |
| --- | --- | --- | --- |
| **采集端与处理端按标准 HTTP 契约单向解耦** | 电脑端轻量零卡顿、天然兼容未来任意外部录音豆/手机导入 | 把转写和数据库塞进桌面端会导致内存暴涨且无法 7×24 对外提供 MCP | [apps/recorder 架构](../apps/recorder/docs/architecture.md) |
| **桌面端选 `nsh =0.9.0` 单进程内嵌 `heard_recorder`** | 零 WebKit 辅助进程、macOS 单一 TCC 权限身份、100% 宽松许可证 | Tauri 2 存在 WebKit XPC 残留内存与 MPL-2.0；双进程薄壳在 macOS 撕裂 TCC 权限 | [desktop-gui-adr.md](desktop-gui-adr.md) |
| **服务端单文件 SQLite + Go 内存余弦混合检索** | 1C1G / 2C2G VPS 极简部署、零外部数据库/中间件运维负担 | Postgres + pgvector / Qdrant + Redis 超出低配 VPS 预算；个人年量级 3~5 万切片在内存余弦只需毫秒级 | [apps/server 架构](../apps/server/docs/architecture.md) |
| **跨场声纹识别归属 `apps/server` 同机自闭环（零 CGO）** | 不部署重算力节点也能 7×24 跨场认人，消除跨网队列复杂度 | 放到 `apps/local-infer` 会强绑定本地 GPU 机器；Go 直接 CGO 链接 ONNX Runtime 破坏静态跨平台编译 | [local-infer-architecture.md](local-infer-architecture.md) |
| **`apps/local-infer` 专注无状态本地 ASR + 场内分离** | 统一走 OpenAI 兼容协议零代码替换云端 ASR，不与业务数据库耦合 | 自定义私有协议或把业务底库放进推理节点会造成多处状态分裂 | [apps/local-infer 架构](../apps/local-infer/docs/architecture.md) |
| **双轨回声去重 + 全场景跨源无损折叠 + 原始逐字稿不可变** | 避免外放串轨刷双份、避免多设备时钟漂移丢稿、防止 AI 幻觉破坏原始录音证据链 | 入库前按壁钟硬切会丢掉会前会后线下补充聊；允许 MCP 直改原文不可逆 | [apps/server 架构](../apps/server/docs/architecture.md) |
| **小盘可控音频瘦身 + SQLite `VACUUM INTO` 热备份** | 控制低配 VPS 长期磁盘增长并支持不停服备份单文件记忆库至 NAS/对象存储 | 直接删除整条会话会丢失逐字稿与检索记忆；停服冷备影响 7×24 MCP 与收件箱 | [apps/server 架构](../apps/server/docs/architecture.md) |

---

## 8. 电脑内录层 5 条硬性技术红线

完整一手实证与核查见 [桌面会议内录底层调研报告](research/desktop-meeting-audio-capture/report.md) 与 [独立核查](research/desktop-meeting-audio-capture/verify.md)：

1. **macOS 走 CoreAudio Process Tap（≥ 14.4），彻底放弃 ScreenCaptureKit 与虚拟声卡**：必须非沙盒直发（不上 Mac App Store）；**严禁同进程开启 Apple VPIO**；空闲必须销毁 Tap 以熄灭紫色录音指示灯。
2. **macOS 戴 AirPods / 蓝牙耳机必配断流 Watchdog 与实测采样率追踪**：切 HFP 或按音量键可能静默卡死 Tap，连续无回调或全零按防抖与退避用新 UUID 重建 Tap（期间本地麦不中断）；不盲信 `kAudioTapPropertyFormat` 防止 2 倍速采样率漂移。
3. **Windows 必须「Process Loopback 为主 + 设备级 Loopback 自动降级」**：躲过蓝牙 HFP Bypass 吐零，同时兜底 Windows 静默吞掉 `AudioCategory_Communications`（如新版 Teams 桌面端人声全静音）的系统限制。
4. **Windows 本地麦克风严禁传 `AUTOCONVERTPCM`**：`apps/recorder` 在 Windows 端已使用原生 WASAPI `WindowsMicCapture`（硬编码 `autoconvert: false`）彻底绕开 Win11 24H2/25H2 静默 `-82 dB` 衰减缺陷。
5. **诚实接受三个平台盲区**：手机戴耳机通话/微信语音由外部导入补齐；同浏览器多标签页混音无法按标签页剥离；Windows Process Loopback 单流仅能排除一个活跃黑名单进程树，且极端冲突（通信流静音 + 蓝牙 HFP Bypass）在 5 秒后告警提醒切网页版或有线耳机。

---

## 9. 资源基准与系统级限制

### 实测资源基准

| 组件 | 测试环境与负载 | 实测资源与延迟 |
| --- | --- | --- |
| **`apps/server`** | 50,000 条 512 维 float32 向量基准集 | 空载 RSS **~19.36 MB**；int8 粗排 + float32 精排检索 p95 **5.58 ms**、峰值 RSS **85.05 MB**；Docker 默认限内存 `512m` + `GOMEMLIMIT=400MiB` |
| **`apps/desktop`** | macOS Apple Silicon，5 轮 30s 空载 | 全系统总空载 RSS 中位数 **110.69 MB**（实际物理 Footprint **28.70 MB**，**0 个辅助进程**）；设置窗冷开 **20.23 ms** |
| **`apps/local-infer`** | Apple M1 Max (64 GB) Metal，8m / 20m 多人会议（`diarized_json`） | 空载与闲置 180 秒强杀 Worker 后主 HTTP 进程常驻 **~30 MB**；默认 `8bit` 8 分钟耗时 **86 s**（RTF `0.18×`，峰值显存 13.6 GB）、20 分钟单遍 **242 s**（RTF `0.20×`，峰值显存 17.8 GB）；切 `4bit` 为 63–66 s / 180 s |

### 尚未实测与暂缓扩展

1. **Windows 真机端到端实测**：`apps/recorder` 的 WASAPI 采集/降级/Named Pipe 与 `apps/desktop` 的 Win32 托盘/高 DPI/IME/安装器目前仅完成单测、交叉编译与打包流水线，待 Windows 10/11 真机验证。
2. **Plaud V2 真实硬件账号同步**：已完成纯 Go 协议单测与令牌安全托管，待在绑定硬件设备的 Plaud 账号上补测完整增量拉取与令牌刷新。
3. **跨场声纹模型真实音频标定**：生产开启前建议用个人电脑双轨与录音豆音频通过 `apps/server/tools/onnx-helper/calibrate.py` 标定默认模型与三区间阈值。
4. **`apps/local-infer` 平台边界**：当前 MLX 栈仅支持 macOS Apple Silicon；Linux / Windows 宿主机部署本地推理暂不覆盖，此类环境请在 `apps/server` 侧选用云端 ASR（如 Seed-ASR 2.0）或兼容 OpenAI 协议的远端 ASR 服务。
5. **归档静态加密增强**：`apps/server` 的 `archive/` 目录暂未实现应用层加密，依赖宿主机磁盘加密与目录权限。
