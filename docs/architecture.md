# heard 整体架构方案

> **一句话定位**：**采集端（Rust）只管录音外传，处理中心（Go，纯接云端 API）只管转写/统计/存记忆，AI 接入层（MCP / CLI + Skill + 极薄管理台）只管对外开放能力**——三层彻底解耦，极简轻量化，一台 1C1G / 2C2G 低配云服务器即可常驻运行。
>
> **当前落地进度**：一期已完成 macOS `apps/recorder`（含双轨内录、AirPods HFP 自愈、黑名单与会议感知、10 秒预录、60 秒切片、离线 `outbox` 与本机控录）与完整 `apps/server`（收件箱、云端转写/向量/纪要流水线、SQLite + 内存余弦混合检索、MCP/CLI、极薄 `embed.FS` 管理台与 VPS Docker 包）。二期规划包括：桌面端（macOS / Windows）状态栏/托盘与简易配置界面（跨平台桌面壳方案待定，不锁死具体框架）、Windows 端采集器、Opus 编码压缩、服务端收件箱集成安克录音豆与 Plaud，以及可选 `apps/local-infer` 本地声纹推理节点（服务端隐私与静态加密增强暂缓）。

---

## 一、系统全景图

```mermaid
flowchart LR
    subgraph S1["① 采集层（只管把声音录下来，不做转写和 AI）"]
        PC["电脑端：apps/recorder（Rust）<br>双轨黑名单内录（左=我 / 右=远端）<br>每 60 秒切片落盘 + 断网续传"]
        Ext["外部导入（天然兼容，非硬件开发范围）<br>现成录音豆导出 / iPhone 语音备忘录 / 快捷指令"]
    end

    subgraph S2["② 统一音频收件箱（Ingest）"]
        Inbox["apps/server（Go）收件箱入口<br>• HTTPS 上传 POST /api/v1/ingest/upload（带鉴权与幂等校验）<br>• 同步目录监控（WebDAV / Syncthing / 本地 inbox）"]
    end

    subgraph S3["③ 统一处理与存储中心（apps/server，Go 单体二进制）"]
        Worker["自动化云端处理流水线<br>1. 原件归档与哈希去重<br>2. 跨设备时间轴重合合并<br>3. 双轨拆声道（左=[我] / 右→云端 ASR 说话人分离）<br>4. 云端中文 ASR 转写 + 云端 Embedding 切片<br>5. 统计指标聚合 + 云端 LLM 纪要 & 说话人姓名草稿"]
        Store[("单文件 SQLite（WAL）<br>• 会话 / 逐字稿 / 统计 / 草稿表<br>• FTS5 中文全文索引<br>• 向量 BLOB（Go 内存余弦检索）<br>+ 原始音频归档目录")]
    end

    subgraph S4["④ AI 接入层与极薄管理台"]
        Gate["开放能力层（Go 内置）<br>• MCP Server（本机 stdio / 云端 Streamable HTTP）<br>• CLI（--json）+ 轻量 SDK<br>• 极薄 Web 页（embed.FS：看板 / 听原声 / 审草稿）<br>• packages/skill/SKILL.md"]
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

### ① 电脑极简双轨内录器（`apps/recorder`，Rust）

定位非常纯粹：**一台“高级电脑录音机”**，绝不做文字转写、不做纪要、不内置搜索引擎。

1. **只干 4 件事**：
   * **戴耳机稳态双轨内录**：直接戴 AirPods、蓝牙耳机或有线耳机开会；物理分双轨（**左声道 = 自己麦克风，右声道 = 远端系统声音**）；默认**全局系统内录 + 黑名单排除**（屏蔽音乐、视频播放器等），不漏录任何会议。
   * **国产 + 海外会议感知**：自动检测腾讯会议、飞书、钉钉、企业微信、微信语音、Zoom、Teams、浏览器会议启停，配 **10 秒内存预录**防丢开场第一句话。
   * **防断电暂存**：每 **60 秒切片落盘**（一期封存为无损 WAV；48 kbps 立体声 Opus 编码留二期，避开 LGPL MP3 坑）。
   * **断网续传上传**：停录或异常崩溃重启恢复后本地封装为单文件，自动走 HTTPS 调用 `POST /api/v1/ingest/upload`，附带 `meta.json`（契约见 [contracts/ingest-meta.schema.json](../contracts/ingest-meta.schema.json)）；断网先存独立目录 `outbox/`，联网流式续传，校验成功后按策略清理缓存。
2. **本机控制面**：一期已暴露本机 CLI 与 Unix Socket 控录（`status` / `start` / `stop` / `blacklist` / `outbox`），与历史记忆库解耦。

### ② 统一音频收件箱（`apps/server` Ingest 模块，Go）

电脑内录器和所有外部音频来源进**同一扇门**：

* **HTTPS 上传接口**：`POST /api/v1/ingest/upload`（Bearer Token 鉴权，基于音频 SHA-256 哈希幂等去重，防重复扣云端转写费）。支持电脑内录器直传，也支持手机快捷指令一键分享上传。
* **同步目录监听**：监控配置的 `inbox/` 目录（可对接 iCloud / Syncthing / WebDAV），丢入 WAV / M4A / MP3 / Opus 文件自动收走、按文件时间或元数据补齐 `recorded_at`，处理完成后归档。

### ③ 统一处理与存储中心（`apps/server`，Go 单体二进制 + 纯云端 API）

```mermaid
flowchart TD
    In["收件箱收到新音频（附来源 / 起止时间 / 声道格式）"] --> S1["1. 原件归档与哈希幂等去重"]
    S1 --> S2["2. 跨设备时间轴重合合并<br>同一时段若既有电脑双轨又有外部录音：<br>合并为同一会话，优先电脑双轨为主轨，外部录音存为备份轨"]
    S2 --> S3{"3. 声道与说话人处理"}
    S3 -->|"电脑双轨（左=我 / 右=远端）"| Dual["左轨直接标 [我] 送云端 ASR<br>右轨送云端 ASR（开启云端说话人分离 → spk_0 / spk_1）<br>按时间戳合并成统一对话流"]
    S3 -->|"外部单轨（录音豆 / 语音备忘录）"| Mono["直接送云端 ASR（开启云端说话人分离）<br>后续按需接云端声纹比对或可选 apps/local-infer 认出 [我]"]
    Dual & Mono --> S4["4. 切片 + 云端 Embedding + 统计聚合<br>• 按 300~500 字切语义块，调云端 Embedding API<br>• 计算时长、发言占比、来源分布、互动轮次"]
    S4 --> S5["5. 云端 LLM 纪要 & 说话人姓名草稿<br>• 生成摘要 / 结论 / 待办 / 话题标签<br>• 根据称呼上下文推断 spk_1 真实姓名（写入待审草稿）<br>• 全部写入单文件 SQLite（表 + FTS5 + 向量 BLOB）"]
```

> 可选的跨场声纹识别与本地推理扩展设计（含云端声纹 API 与 `apps/local-infer` 对比评估、Pull 任务队列契约、SQLite 向量表与防漂移机制）详见 [docs/local-infer-architecture.md](local-infer-architecture.md)。

#### 为什么一台 1C1G / 2C2G 便宜 VPS 就能轻松跑稳？
* **零本地神经网络推理**：ASR、说话人分离、Embedding、LLM 全部外包给云端按量计费 API，Go 服务端几乎只做网络 I/O 和 JSON 编排（仅在云端 ASR 不支持立体声输入时，调系统 `ffmpeg` 做秒级左右声道拆分）。
* **零独立向量数据库**：按个人重度使用（每天 3 小时、一年 1000 小时）估算，全年仅约 **3 万 ~ 5 万个语义块**。Go 直接从 SQLite 加载（先按时间/来源 SQL 预过滤，再做 int8 粗排 + float32 精确余弦重排）。实测 50,000 条 512 维 float32 向量基准集检索 p95 延迟 **5.58 ms**、峰值 RSS **85.05 MB**，服务空载 RSS **19.36 MB**，完全不需要部署 PostgreSQL、Milvus、Qdrant 或 Redis。
* **统计指标结构化落表**：
  * **时间与来源统计**：按日/周/月汇总总录音时长、会议场次、各渠道占比（腾讯会议 / 飞书 / 钉钉 / 线下导入）。
  * **说话人统计**：每场会里本人发言时长与占比、对方发言时长、互动轮次。
  * **主题与待办统计**：高频人物/项目/关键词、待办（Action Items）新增与完成趋势。

### ④ AI 接入层与极薄管理台（Go 内置 + `packages/skill`）

同一套核心 Service 同时暴露三种接入形态，不重复写业务逻辑：

1. **MCP Server**：本机跑时走 **stdio MCP**；部署在 VPS 时走带 Bearer Token 鉴权的 **Streamable HTTP MCP**（详见 [contracts/mcp-tools.md](../contracts/mcp-tools.md)）。
2. **CLI + 薄 SDK**：`heard` 命令行工具支持 `--json` 输出；如需 TS/Python SDK，只做对 HTTP API / CLI 的薄封装。
3. **极薄 Web 管理台**（`embed.FS` 编进 Go 二进制）：只干 4 个小事——看统计看板、点播回听原声、点确认/拒绝 AI 生成的纪要与说话人改名草稿、手动拖入外部音频文件。
4. **标准 `SKILL.md`**：放在 [packages/skill/SKILL.md](../packages/skill/SKILL.md)，教 Agent 先查统计与纪要概览、再按 200~500 字分页拉原文、强制附带来源与时间戳引用、绝不编造。

---

## 三、开源选型与许可证约束（全 MIT / Apache-2.0 / BSD）

| 模块 | 直接复用组件 | 自己写的核心部分 |
|---|---|---|
| **电脑内录器 (`apps/recorder`, Rust)** | `cidre` (MIT)、`cpal` (Apache-2.0)、`ringbuf` (MIT/Apache-2.0)、`rubato` (MIT)；二期计划 `wasapi-rs` (MIT)、`Opus` (BSD) | 双轨采集封装、进程黑名单、macOS 蓝牙断流 Watchdog & 采样率防护、三层进程归户、国内会议进程检测 + 10 秒预录、60 秒切片与断网上传队列；二期补 Windows 通信流自动降级 |
| **服务端与接入层 (`apps/server`, Go)** | 纯 Go SQLite（`modernc.org/sqlite`，BSD/MIT，含 FTS5）、官方 Go MCP SDK（MIT）、系统 `ffmpeg`（仅 CLI 进程调用拆声道，不静态链接） | HTTP/目录收件箱与哈希幂等、跨设备时间轴合并、可插拔云端 ASR/LLM/Embedding Provider 接口、统计聚合、SQLite + 内存余弦混合检索、MCP/CLI/草稿审核流、极薄管理页 |
| **可选本地推理端 (`apps/local-infer`, Python/ONNX)** | `sherpa-onnx` (Apache-2.0)、`ONNX Runtime` (MIT)、`Silero VAD` (MIT)、`3D-Speaker CAM++ / ERes2Net` (Apache-2.0) | 无状态音频推理节点（Pull 队列客户端、VAD 有效语音过滤、声纹向量提取与质量打分） |
| **Agent Skill (`packages/skill`)** | Markdown 规范 | `SKILL.md` 工具使用守则与引用规范 |

---

## 四、电脑内录层的 5 条硬性技术红线

完整依据与实证核查见 [docs/research/desktop-meeting-audio-capture/report.md](research/desktop-meeting-audio-capture/report.md) 与 [verify.md](research/desktop-meeting-audio-capture/verify.md)：

1. **macOS 走 CoreAudio Process Tap（≥ 14.4），放弃 ScreenCaptureKit 与虚拟声卡**：非沙盒 + Developer ID 公证直发；严禁同进程开启 Apple VPIO；空闲必须销毁 Tap 以熄灭紫色录音指示灯。
2. **macOS 戴 AirPods 必配断流 Watchdog**：切 HFP 或按音量键可能导致 Tap 静默断流，连续 2~5 秒无回调或全零自动重建；不要盲信 `kAudioTapPropertyFormat` 防止 2 倍速采样率错乱。
3. **Windows 必须“Process Loopback 为主 + 设备级 Loopback 自动降级”**：躲过蓝牙 HFP Bypass 吐零，同时兜底 Windows 静默吞掉 `AudioCategory_Communications`（如 New Teams 桌面端人声全静音）的系统 Bug。
4. **Windows 采麦严禁传 `AUTOCONVERTPCM`**（`cpal` 用 2026-06+ 修复版），防止 Win11 24H2/25H2 静默 -82 dB 衰减。
5. **明确三个已知盲区**：手机戴耳机通话/微信语音（由外部导入补齐）；同浏览器多标签页混音无法按标签页剥离；Windows 极端冲突（New Teams 桌面端 + HFP Bypass 吐零驱动）5 秒内告警提醒切网页版或有线耳机。
