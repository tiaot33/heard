# 项目背景交接文档（Background Handoff）

> 本文件用于在 Orca 新项目与新工作区中完整交接前期讨论、已拍板决策、技术调研结论与下一步待确认项，确保接手的新 Agent 无需翻阅旧仓库即可直接进入设计与开发。

---

## 1. 来龙去脉

本项目起源于 `/Users/dur/code/airpods-record` 的全场景个人录音与 AI 纪要调研。早期同时评估了两条路线：

* **路线 A（保留在原仓库）**：用 Radxa Zero 3W 自研 ~¥200 硬件原型，串联进蓝牙/USB 音频链路，未来交给方案商缩板量产录音豆。
* **路线 B（独立拆出为本仓库 `heard`）**：**不做硬件研发、不绑定 AirPods 协议逆向**，专注打造一套完整、极简、可长期使用的软件系统：
  1. 电脑端极简双轨内录器（戴 AirPods / 蓝牙耳机 / 有线耳机均可稳态双轨内录）
  2. 统一音频收件箱（同时兼容电脑内录切片 + 未来外部录音豆 / iPhone 语音备忘录 / 快捷指令导入）
  3. 轻量服务端处理中心（云端转写、说话人归类、统计指标、AI 纪要、全文+语义检索）
  4. 统一 AI 接入层（MCP Server + CLI / SDK + `SKILL.md`）

**拆分原因**：去掉录音豆硬件之后，整套软件链路非常纯粹，独立建仓为 `heard` 可以彻底摆脱硬件与 AirPods 逆向的历史包袱。

---

## 2. 已拍板的核心决策（请直接遵循，不要推翻重来）

| 决策项 | 已敲定结论 | 原因与补充说明 |
|---|---|---|
| **项目名与仓库位置** | `heard`（`/Users/dur/code/heard`） | 简短克制，适合 CLI（如 `heard search` / `heard stats`）和 MCP 命名，不绑定硬件或 AirPods。 |
| **项目范围** | 完整实现原路线 B 方案（**不含录音豆硬件研发**） | 保留标准 HTTP 上传与目录监听收件箱，天然兼容未来任何外部录音豆或手机录音导入。 |
| **本地电脑端技术栈** | **Rust** (`apps/recorder`) | 音频实时回调要求零 GC 抖动，直接对接 macOS CoreAudio Process Tap (`cidre`) 与 Windows Process Loopback (`wasapi-rs`)，单二进制轻量直发。 |
| **服务端技术栈** | **Go** (`apps/server`)，**只接云端 API** | 单体静态二进制，内存占用极低，一台 1C1G / 2C2G 便宜云服务器即可常驻，内置收件箱、任务流水线、MCP Server、CLI 与极薄 Web 管理页。 |
| **说话人识别与打标方案** | **不在 VPS 跑本地重型模型** | ① 电脑双轨左声道物理即 `[我]`；右声道直接用**云端中文 ASR 自带的说话人分离（Diarization）**返回 `speaker_0 / speaker_1`。<br>② 映射为真实姓名由**云端 LLM 结合上下文生成草稿**，经用户或 Agent `propose_edit` 确认落库。<br>③ 未来单轨录音豆如需跨场声纹认“我”，优先调云端声纹接口或接入可选的本地算力推理端 `apps/local-infer`（设计见 [docs/local-infer-architecture.md](local-infer-architecture.md)），不压垮低配 VPS。 |
| **存储与向量检索方案** | **单文件 SQLite + Go 内存余弦检索** | 个人一年 1000 小时录音 ≈ 3~5 万文本切片；Embedding 调云端 API 生成，向量以 BLOB 存入 SQLite（512 维 float32 或 int8 量化仅占 25~100 MB）；查询时 SQL 先过滤再由 Go 内存余弦扫描，耗时 5~15 ms，**零外部中间件**（不装 Postgres / Milvus / Qdrant / Redis）。 |
| **采集与处理边界** | 严格按契约单向通信 | 电脑端只录、切片、上传（带断网本地队列），绝不做转写/LLM/检索；与服务端只通过 `contracts/ingest-meta.schema.json` 对接。 |

---

## 3. 本机环境现状快照（2026-12-11 检查）

* **操作系统**：macOS（Apple Silicon `darwin/arm64`）
* **Go**：已安装 `go1.27.3 darwin/arm64`
* **Rust**：当前默认 PATH 中未检测到 `rustc`（后续开发 `apps/recorder` 前需确认 `~/.cargo/bin` 是否在 PATH 或安装 `rustup`）
* **已有深度调研资产（已完整复制进本仓库）**：
  * [docs/research/desktop-meeting-audio-capture/report.md](research/desktop-meeting-audio-capture/report.md)：macOS / Windows 系统内录底层机制、蓝牙耳机深坑、国内与海外会议软件进程检测、开源组件选型综合报告
  * [docs/research/desktop-meeting-audio-capture/verify.md](research/desktop-meeting-audio-capture/verify.md)：独立交叉核查与勘误记录（重点关注 macOS VPIO 冲突、AirPods 断流/采样率 2 倍速坑、Windows `AudioCategory_Communications` 静默坑与 `cpal` `AUTOCONVERTPCM` 修复）
  * [docs/research/desktop-meeting-audio-capture/notes/](research/desktop-meeting-audio-capture/notes/)：四个专题一手笔记

---

## 4. 动工前需要与用户快速确认的剩余项

建仓交接时以下 3 个落地细节尚未最终锁死，接手 Agent 开展编码前请先与用户确认（给默认推荐即可）：

1. **首发开发顺序**：是否先跑通 **macOS 单端 `apps/recorder` + Go `apps/server` + 云端转写/纪要 + SQLite 检索统计 + MCP/Skill** 全链路，再补 Windows 端采集器？（推荐：是）
2. **首批对接的云端 API 选型**：
   * 中文 ASR（带说话人分离）：阿里云百炼（Paraformer / FunASR 商用录音识别）、火山引擎豆包录音识别、或 Deepgram 等，用户手头已有哪家的 Key？
   * LLM（纪要 + 说话人推断）与 Embedding（如 `text-embedding-v3` / `BGE-M3` / OpenAI）：用户偏好的 OpenAI 兼容端点是什么？
3. **首阶段联调与部署**：是否先在本机跑 `apps/server` 联调完整闭环，同时从第一天就按 Docker / 单二进制面向低配 VPS 设计配置和鉴权（Bearer Token + Streamable HTTP MCP）？（推荐：是）

---

## 5. 原仓库溯源（只读参考，日常开发无需回看）

* 原前期调研目录：`/Users/dur/code/airpods-record`
  * 原路线 B 方案原文：`/Users/dur/code/airpods-record/docs/route-b-plan.md`（已演进为本仓库 [docs/architecture.md](architecture.md)）
  * 早期 AirPods 蓝牙协议与五 OS 限制调研：`/Users/dur/code/airpods-record/research/2026-12-10-airpods-airpods-airpods/report.md`
