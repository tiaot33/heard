# heard 整体架构方案

> **一句话定位**：**采集端（Rust）只管录音外传，处理中心（Go，纯接云端 API）只管转写/统计/存记忆，AI 接入层（Streamable HTTP MCP + Skill + 极薄管理台）只管对外开放能力**——三层彻底解耦，极简轻量化，一台 1C1G / 2C2G 低配云服务器即可常驻运行。
>
> **系统现状**：当前代码库已覆盖采集、同步、长录音切分、云端处理、自闭环跨场声纹识别与检索完整主链路：双端 `apps/recorder`（macOS CoreAudio Process Tap + Windows WASAPI Process Loopback/自动降级、AirPods HFP 自愈、黑名单与会议感知、10 秒预录、60 秒切片、无损 WAV / BSD Ogg Opus 编码、`config.json` 热更新、离线 `outbox` 与 Unix Socket / Named Pipe 控录）、跨平台原生桌面托盘与设置壳 `apps/desktop`（`longbridge/nsh` 0.9.0 纯 Rust 单进程内嵌 `heard_recorder`），以及 `apps/server`（纯启停服务进程、统一收件箱、8~24 小时连续长录音 `raw_recordings` 解耦与可插拔 VAD 异步切分、转写后文本锚点 + 时钟偏移 $\Delta t$ 跨设备去重与无损会话折叠、自闭环跨场声纹识别与零 PyTorch 轻量 ONNX Helper / 阶段 0 标定工具、通用会话 `kind` 分类/短片段轻量化处理/噪声折叠、单日壁钟时间轴、个人热词表 ASR 透传、LLM 稀疏词级 Patch 错字校对、可插拔 `pullsync` 底座、`inbox/plaud` 与 `inbox/anker` 容器时间提取、安克录音豆 `lark-cli` 与纯 Go Plaud V2 拉取适配器、SQLite WAL + FTS5 + 内存余弦混合检索、Streamable HTTP MCP、极薄 `embed.FS` 管理台与 Alpine / glibc ONNX VPS Docker 包）。Windows 端与绑定硬件后的 Plaud 真账号尚未在实机/真账号完成端到端验证；声纹模型默认阈值建议在部署前用个人真实双轨/录音豆音频跑一次阶段 0 标定；可选本地重算力推理端 `apps/local-infer`（Rust + `transcribe.cpp` 本地 ASR + 场内说话人分离）已落地并完成 Apple Silicon Metal 实测与 `openai_compat` 零代码联调，归档静态加密增强暂缓。

---

## 一、系统全景图

```mermaid
flowchart LR
    subgraph S1["① 采集层（只管把声音录下来，不做转写和 AI）"]
        PC["电脑端：apps/recorder + apps/desktop（Rust）<br>双轨黑名单内录（左=我 / 右=远端）<br>60 秒切片 + WAV/Ogg Opus + 断网续传 + 原生托盘"]
        Ext["外部导入（天然兼容，非硬件开发范围）<br>现成录音豆导出 / iPhone 语音备忘录 / 快捷指令"]
    end

    subgraph S2["② 统一音频收件箱（Ingest）"]
        Inbox["apps/server（Go）收件箱入口<br>• HTTPS 上传 POST /api/v1/ingest/upload（带鉴权与幂等校验）<br>• 同步目录监控（inbox/plaud、inbox/anker 容器时间提取）<br>• 可插拔 pullsync 底座（游标持久化 + 双重幂等）"]
    end

    subgraph S3["③ 统一处理与存储中心（apps/server，Go 单体二进制）"]
        Worker["自动化云端处理流水线<br>1. 原件归档与哈希去重（长单轨入 raw_recordings）<br>2. 可插拔 VAD 异步切分（Silero CLI / ffmpeg 回退）<br>3. 各设备独立拆声道与热词云端 ASR + 稀疏词级校对<br>4. 切片 Embedding / 通用会话分类 / 短片段轻量处理 / 摘要<br>5. 落库事务内文本锚点 + Δt 跨设备去重与无损会话折叠"]
        Store[("单文件 SQLite（WAL）<br>• raw_recordings / 会话 / 逐字稿 / 统计 / 草稿表<br>• FTS5 中文全文索引 + 绝对壁钟时间索引<br>• 向量 BLOB（Go 内存余弦检索）<br>+ 原始音频单份归档目录（零切分副本）")]
    end

    subgraph S4["④ AI 接入层与极薄管理台"]
        Gate["开放能力层（Go 内置）<br>• Streamable HTTP MCP（POST /mcp，7 个工具，支持单日时间轴、噪声与重复折叠）<br>• HTTP API + 极薄 Web 页（embed.FS：看板 / 单日时间轴 / 听原声 / 审草稿 / 上传）<br>• packages/skill/SKILL.md"]
        AI["外部 AI（Claude / Cursor / Codex / Antigravity / 个人 Agent）"]
    end

    PC -->|"HTTPS 自动上传 + meta.json"| Inbox
    Ext -->|"快捷指令上传 / 扔进同步目录"| Inbox
    Inbox --> Worker
    Worker --> Store
    Store <--> Gate
    PC -.->|"可选：本机控录 CLI / MCP"| Gate
    Gate <--> AI
```

---

## 二、四层设计拆解

### ① 电脑极简双轨内录器与桌面托盘壳（`apps/recorder` + `apps/desktop`，Rust）

定位非常纯粹：**一台“高级电脑录音机”**，绝不做文字转写、不做纪要、不内置搜索引擎。

1. **核心采集能力（`apps/recorder`）**：
   * **戴耳机稳态双轨内录**：macOS（CoreAudio Process Tap）与 Windows（WASAPI Process Loopback + `AudioCategory_Communications` 自动降级）均可直接戴 AirPods、蓝牙耳机或有线耳机开会；物理分双轨（**左声道 = 自己麦克风，右声道 = 远端系统声音**）；默认**全局系统内录 + 黑名单排除**（屏蔽音乐、视频播放器等）。
   * **国产 + 海外会议感知**：自动检测腾讯会议、飞书、钉钉、企业微信、微信语音、Zoom、Teams、浏览器会议启停，配 **10 秒内存预录**防丢开场第一句话。
   * **防断电暂存与 Opus 压缩**：每 **60 秒 PCM16 WAV 切片落盘**，停录或异常崩溃重启后后台异步封存为单文件——默认无损 WAV，可切换纯 BSD-3-Clause `opus-pure` **48 kbps 独立双轨 Ogg Opus**（左右声道零串音，体积压缩约 30 倍，避开 LGPL MP3 坑）。
   * **断网续传上传**：自动走 HTTPS 调用 `POST /api/v1/ingest/upload`，附带 `meta.json`（契约见 [contracts/ingest-meta.schema.json](../contracts/ingest-meta.schema.json)）；断网先存独立目录 `outbox/`，联网流式续传，校验成功后按策略清理或保留副本。
2. **本机控制面与持久化配置**：支持 `config.json`（`0600`）持久化与运行期热更新，通过 Unix Socket（macOS）/ Named Pipe（Windows）暴露 `status` / `start` / `stop` / `config get|set` / `blacklist` / `outbox`，与历史记忆库解耦。
3. **跨平台原生桌面托盘与设置页（`apps/desktop`）**：基于 `longbridge/nsh` 0.9.0 纯 Rust 模式（零 WebView、零 QuickJS，选型实测见 [docs/desktop-gui-adr.md](desktop-gui-adr.md)），单进程内嵌 `heard_recorder::runtime::RecorderRuntime`，保证 macOS 单一 TCC 权限身份并继续暴露同款本地控制面。

### ② 统一音频收件箱（`apps/server` Ingest + `pullsync` 模块，Go）

电脑内录器和所有外部音频来源进**同一扇门**：

* **HTTPS 上传接口**：`POST /api/v1/ingest/upload`（Bearer Token 鉴权，基于音频 SHA-256 哈希幂等去重，防重复扣云端转写费）。支持电脑内录器直传，也支持手机快捷指令一键分享上传。
* **同步目录监听**：监控配置的 `inbox/` 目录（可对接 iCloud / Syncthing / WebDAV），支持 `inbox/plaud/`、`inbox/anker/` 子目录自动识别并标为 `offline_bean`，优先提取音频容器 `creation_time` 与文件名时间戳还原真实 `started_at`，处理完成后归档。
* **可插拔 Pull 同步底座与硬件适配器（`internal/pullsync`）**：提供统一 `SourceAdapter` 契约、`pull_sync_cursors` 游标持久化（CAS 版本防并发覆写）、退避重试与外部 ID + SHA-256 双重去重，内置安克录音豆 `AnkerLarkAdapter`（调用本机 `lark-cli` + 纯 Go 流式拉取）与 Plaud V2 `PlaudAdapter`（纯 Go `net/http` + `0600` 令牌文件托管），支持并行启用。

### ③ 统一处理与存储中心（`apps/server`，Go 单体二进制 + 纯云端 API）

```mermaid
flowchart TD
    In["收件箱收到新音频（附来源 / 起止时间 / 声道格式）"] --> S1["1. 原件归档与哈希幂等去重"]
    S1 --> S1B{"1.5 是否为长单轨连续录音<br>（≥ vad.min_duration，如 8~24 小时录音豆）"}
    S1B -->|"是"| Slice["写入 raw_recordings 并异步执行 slice 任务<br>• 按需调用 Silero VAD CLI（--threads 1）或降级 ffmpeg<br>• 切出逻辑片段 sessions，裁剪内部长静音并精确映射时间偏移<br>• 磁盘仅保留原始单份音频，零音频文件复制"]
    S1B -->|"否"| S3
    Slice --> S3{"2. 声道与说话人处理（各设备独立转写，不做入库前跨设备时间合并）"}
    S3 -->|"电脑双轨（左=我 / 右=远端）"| Dual["左轨直接标 [我] 送云端 ASR（携带个人热词）<br>右轨送云端 ASR（携带热词 + 云端说话人分离 → spk_0 / spk_1）<br>按时间戳合并成统一对话流"]
    S3 -->|"外部单轨（录音豆 / 语音备忘录 / 切分片段）"| Mono["送云端或可选 local-infer ASR（携带个人热词 + 场内说话人分离 → spk_0 / spk_1）<br>还原原始录音偏移与绝对壁钟时间；后续由 server 自闭环完成跨场声纹匹配"]
    Dual & Mono --> S3B["3. 可选 LLM 稀疏词级 Patch 校对<br>• 仅输出错字词级 Patch，校验原句匹配后写入 corrected_text<br>• 原始 text 永不篡改，FTS5 / 切块 / 摘要消费有效校对稿"]
    S3B --> S4["4. 切片 + 云端 Embedding + 统计聚合<br>• 按 300~500 字切语义块，调云端 Embedding API<br>• 按会话类型汇总时长、发言占比、来源分布、互动轮次（默认排除噪声与折叠副本）"]
    S4 --> S5["5. 会话分类、摘要落库 & 事务内文本锚点跨设备去重<br>• 归类为 meeting / conversation / voice_note / media_or_noise；短片段走轻量路径<br>• 同写事务内按 ±5m 宽窗口执行纯 Go 文本锚点 + 时钟偏移 Δt 对齐（双向幂等收敛）<br>• 若外部录音已被电脑双轨完整覆盖则写入 duplicate_of_session_id 无损折叠，否则独立保留<br>• 全部落库单文件 SQLite（含绝对壁钟时间、FTS5 与向量 BLOB）"]
```

> **设计边界说明**：
> * **长录音切分与转写后文本去重**：8~24 小时全天连续单轨录音先记录在 `raw_recordings`，经异步 `slice` 任务切出多个逻辑 `sessions`，磁盘仅保存原始单份音频；入库与切分阶段**不做跨设备壁钟时间合并或时间窗口减法**（同一次电脑内录的 `session_client_id` 多切片仍聚合为同一会话，追加新切片时自动清除旧折叠标记）。待转写完成落库、删除双轨或切换 `kind` 时，在写事务内通过纯 Go `internal/dedup` 对 ±5 分钟宽窗口内的非噪声会话做混合语言词元（CJK 2/3-gram 与英文词/词对）锚点投票估计设备时钟偏移 $\Delta t$，并沿时间轴执行**时间单调、单次消费**的逐词元覆盖核验、多双轨偏移一致性校验、双轨窗外独立对话保护以及左右轨竞争归属（防止远端复述污染 `[我]` 声纹锚点）：确认被双轨完整覆盖的外部会话无损标记 `duplicate_of_session_id` 默认折叠（保留原始逐字稿与音频，可随时查看或一键 `undeduplicate` 取消折叠，双轨删除或转为杂音时自动重算解绑），而会前会后线下补充聊或双轨漏录远端声音的会话因存在未覆盖内容而自动保留。
> * **跨场声纹识别与本地重算力边界**：跨场说话人声纹识别已归属 **`apps/server` 自闭环**（Go 主进程保持零 CGO，通过异步 `voiceprint` 任务 + 同机短命轻量 ONNX Helper CLI/Sidecar 完成向量提取 + Go 内存多原型余弦匹配、三区间决策、LLM 交叉印证与历史追认，默认关闭，开启后即使不接本地重算力机器也能 7×24 完整运行）；可选独立节点 **`apps/local-infer`** 专注**本地 ASR + 场内说话人分离（吐 `spk_0 / spk_1`）**，通过 OpenAI 兼容 `diarized_json` 替代云端 ASR（已基于 Rust + `transcribe.cpp` `v0.6.0` 实现）。详见 [docs/local-infer-architecture.md](local-infer-architecture.md)。

#### 为什么一台 1C1G / 2C2G 便宜 VPS 就能轻松跑稳？
* **零常驻本地神经网络推理**：ASR、说话人分离、Embedding、LLM 全部外包给云端按量计费 API；长录音 VAD 切分在启用 Silero VAD CLI 时也只以单线程短命子进程按需运行（`--threads 1`，跑完即退出释放内存），未配置时自动降级到系统 `ffmpeg` 静音检测。原始音频单份落盘，切分仅记录时间偏移映射，不放大磁盘占用。
* **零独立向量数据库**：按个人重度使用（每天 3 小时、一年 1000 小时）估算，全年仅约 **3 万 ~ 5 万个语义块**。Go 直接从 SQLite 加载（先按时间/来源/类型 SQL 预过滤，再做 int8 粗排 + float32 精确余弦重排）。实测 50,000 条 512 维 float32 向量基准集检索 p95 延迟 **5.58 ms**、峰值 RSS **85.05 MB**，服务空载 RSS **19.36 MB**，完全不需要部署 PostgreSQL、Milvus、Qdrant 或 Redis。
* **统计指标结构化落表**：
  * **时间、类型与来源统计**：按日/周/月汇总总录音时长、场次、按会话类型（`by_kind`：`meeting` / `conversation` / `voice_note`，默认排除并统计折叠的 `media_or_noise`）及各渠道占比（腾讯会议 / 飞书 / 钉钉 / 线下导入）。
  * **说话人统计**：每条会话里本人发言时长与占比、对方发言时长、互动轮次。
  * **主题标签统计**：按周期汇总高频话题标签分布。

### ④ AI 接入层与极薄管理台（Go 内置 + `packages/skill`）

同一套核心 Service 统一对外开放，不重复写业务逻辑：

1. **Streamable HTTP MCP Server**：服务端统一通过带 Bearer Token 鉴权的 `POST /mcp` 对 AI 暴露记忆检索、单日时间轴与会话列表、概览、逐字稿分页、统计、草稿提议与热词管理共 7 个工具（详见 [contracts/mcp-tools.md](../contracts/mcp-tools.md)），支持 `date` / `timezone`、`kind` 过滤、噪声折叠（`include_noise` / `hidden_noise_count`）、重复副本折叠（`include_duplicates` / `hidden_duplicate_count`，列表/检索/统计统一按单次只读快照下的去重隐藏会话数计数）与绝对 RFC 3339 壁钟时间戳；服务端自身为纯启停进程，不再提供查询/运维 CLI 或 `stdio` MCP。
2. **极薄 Web 管理台与 HTTP API**（`embed.FS` 编进 Go 二进制）：承接人类日常操作——看统计看板、按单日时间轴与类型浏览会话、切换噪声与重复副本折叠、查看折叠关联或一键取消折叠、点播回听原声、确认/拒绝 AI 生成的摘要与说话人改名草稿、管理热词、手动拖入外部音频文件。
3. **标准 `SKILL.md`**：放在 [packages/skill/SKILL.md](../packages/skill/SKILL.md)，教 Agent 用单日时间轴查特定时段对话、先查统计与概览（含待审草稿与折叠关联）、按 200~500 字分页拉原文、尊重折叠的 `media_or_noise` 与重复副本、提草稿前避免重复提交、发现高频错字时维护热词表、引用时强制附带来源与绝对壁钟时间 `HH:MM` 且绝不编造。

---

## 三、开源选型与许可证约束（全 MIT / Apache-2.0 / BSD）

| 模块 | 直接复用组件 | 自己写的核心部分 |
|---|---|---|
| **电脑内录器 (`apps/recorder`, Rust)** | `cidre` (MIT)、`cpal` (Apache-2.0)、`wasapi` (MIT)、`ringbuf` (MIT/Apache-2.0)、`rubato` (MIT)、`opus-pure` (BSD-3-Clause) | 双轨采集封装、进程黑名单、macOS 蓝牙断流 Watchdog & 采样率防护、Windows 通信流自动降级与 Named Pipe IPC、三层进程归户、国内会议进程检测 + 10 秒预录、60 秒切片、独立双轨 Ogg Opus 封存、`config.json` 热更新与断网上传队列 |
| **桌面托盘与设置壳 (`apps/desktop`, Rust)** | `longbridge/nsh` `=0.9.0`（纯 Rust 模式，零 WebView / 零 QuickJS，MIT/Apache-2.0） | 单进程内嵌 `heard_recorder`、macOS 菜单栏 / Windows 托盘状态呈现、原生配置窗与黑名单编辑、`outbox` 队列刷写、平台权限引导与双端打包脚本 |
| **服务端与接入层 (`apps/server`, Go)** | 纯 Go SQLite（`modernc.org/sqlite`，BSD/MIT，含 FTS5）、官方 Go MCP SDK（MIT）、系统 `ffmpeg` / `ffprobe`（仅 CLI 进程调用拆声道、静音回退与时间探测，不静态链接）、可选轻量 ONNX Helper CLI/Sidecar（`apps/server/tools/onnx-helper`，MIT/Apache-2.0，零 PyTorch，覆盖 `Silero VAD` 与跨场声纹向量提取） | HTTP/目录收件箱与哈希幂等、`inbox/plaud` & `inbox/anker` 容器时间提取、可插拔 `pullsync` 底座、长录音 `raw_recordings` 与异步 VAD 切分、转写后文本锚点 + Δt 跨设备去重与无损折叠、跨场声纹切片/多原型匹配/三区间决策/`#46` 跨信道 `[我]` 冷启动/历史追认、通用会话分类/短片段轻量处理/噪声折叠、个人热词表与 LLM 稀疏词级 Patch 错字校对、可插拔云端/本地兼容 ASR/LLM/Embedding Provider 接口、统计聚合（`is_self = 1` 统一归口）、SQLite + 内存余弦混合检索、Streamable HTTP MCP、草稿审核流（含代表语音试听与批量审核）与极薄管理页 |
| **可选本地推理端 (`apps/local-infer`, Rust)** | `handy-computer/transcribe.cpp` `v0.6.0`（MIT，`ggml` + GGUF）、`Silero VAD v6.2`（MIT）、`Qwen3-ASR 1.7B Q8_0`（Apache-2.0）、`Nemotron 3 Diarization BF16`（OpenMDW-1.1）、`axum` / `tokio`（MIT） | 单线程 GPU 串行调度、纯 HTTP GGUF 自动拉取与原子校验、16 kHz PCM16 原生 WAV 解码与 `ffmpeg` 回退、有界 VAD 分块与重叠去重、Nemotron 10ms 轮次对齐重转写、有界 FIFO 队列与 `499` 断连即停、零留存临时目录治理（详见 [apps/local-infer/README.md](../apps/local-infer/README.md)） |
| **Agent Skill (`packages/skill`)** | Markdown 规范 | `SKILL.md` 工具使用守则与引用规范 |

---

## 四、电脑内录层的 5 条硬性技术红线

完整依据与实证核查见 [docs/research/desktop-meeting-audio-capture/report.md](research/desktop-meeting-audio-capture/report.md) 与 [verify.md](research/desktop-meeting-audio-capture/verify.md)：

1. **macOS 走 CoreAudio Process Tap（≥ 14.4），放弃 ScreenCaptureKit 与虚拟声卡**：非沙盒 + Developer ID 公证直发；严禁同进程开启 Apple VPIO；空闲必须销毁 Tap 以熄灭紫色录音指示灯。
2. **macOS 戴 AirPods 必配断流 Watchdog**：切 HFP 或按音量键可能导致 Tap 静默断流，连续 2~5 秒无回调或全零自动重建；不要盲信 `kAudioTapPropertyFormat` 防止 2 倍速采样率错乱。
3. **Windows 必须“Process Loopback 为主 + 设备级 Loopback 自动降级”**：躲过蓝牙 HFP Bypass 吐零，同时兜底 Windows 静默吞掉 `AudioCategory_Communications`（如 New Teams 桌面端人声全静音）的系统 Bug。
4. **Windows 采麦严禁传 `AUTOCONVERTPCM`**（`cpal` 用 2026-06+ 修复版），防止 Win11 24H2/25H2 静默 -82 dB 衰减。
5. **明确三个已知盲区**：手机戴耳机通话/微信语音（由外部导入补齐）；同浏览器多标签页混音无法按标签页剥离；Windows 极端冲突（New Teams 桌面端 + HFP Bypass 吐零驱动）5 秒内告警提醒切网页版或有线耳机。
