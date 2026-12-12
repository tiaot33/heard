# 项目背景与决策归档（Background Handoff）

> **文档性质**：历史背景交接与核心架构决策记录（建仓于 2026-12-11，一期全部功能已于 2026-12-12 落地）。如需快速运行与查阅当前架构，请优先看 [README.md](../README.md) 与 [docs/architecture.md](architecture.md)。

---

## 1. 来龙去脉

本项目起源于 `/Users/dur/code/airpods-record` 的全场景个人录音与 AI 纪要调研。早期同时评估了两条路线：

* **路线 A（保留在原仓库）**：用 Radxa Zero 3W 自研 ~¥200 硬件原型，串联进蓝牙/USB 音频链路，未来交给方案商缩板量产录音豆。
* **路线 B（独立拆出为本仓库 `heard`）**：**不做硬件研发、不绑定 AirPods 协议逆向**，专注打造一套完整、极简、可长期使用的软件系统：
  1. 电脑端极简双轨内录器（戴 AirPods / 蓝牙耳机 / 有线耳机均可稳态双轨内录）
  2. 统一音频收件箱（同时兼容电脑内录与外部录音豆 / iPhone 语音备忘录 / 快捷指令导入）
  3. 轻量服务端处理中心（云端转写、说话人归类、统计指标、AI 纪要、全文+语义检索）
  4. 统一 AI 接入层（MCP Server + CLI + `SKILL.md` + 极薄 Web 管理台）

**拆分原因**：去掉录音豆硬件之后，整套软件链路非常纯粹，独立建仓为 `heard` 可以彻底摆脱硬件与 AirPods 逆向的历史包袱。

---

## 2. 已拍板的核心决策（继续沿用，不要推翻重来）

| 决策项 | 已敲定结论 | 原因与补充说明 |
|---|---|---|
| **项目名与仓库位置** | `heard`（`/Users/dur/code/heard`） | 简短克制，适合 CLI（如 `heard search` / `heard stats`）和 MCP 命名，不绑定硬件或 AirPods。 |
| **项目范围** | 完整实现原路线 B 方案（**不含录音豆硬件研发**） | 保留标准 HTTP 上传与目录监听收件箱，天然兼容未来任何外部录音豆或手机录音导入。 |
| **本地电脑端技术栈** | **Rust** (`apps/recorder`) | 音频实时回调要求零 GC 抖动，直接对接 macOS CoreAudio Process Tap (`cidre`) 与 Windows Process Loopback (`wasapi-rs`)，单二进制轻量直发。 |
| **服务端技术栈** | **Go** (`apps/server`)，**只接云端 API** | 单体静态二进制，内存占用极低，一台 1C1G / 2C2G 便宜云服务器即可常驻，内置收件箱、任务流水线、MCP Server、CLI 与极薄 Web 管理页。 |
| **说话人识别与打标方案** | **不在 VPS 跑本地重型模型** | ① 电脑双轨左声道物理即 `[我]`；右声道直接用**云端中文 ASR 自带的说话人分离（Diarization）**返回 `spk_0 / spk_1`。<br>② 映射为真实姓名由**云端 LLM 结合上下文生成草稿**，经用户或 Agent `propose_edit` 确认落库。<br>③ 未来单轨录音豆如需跨场声纹认“我”，优先调云端声纹接口或接入可选的本地算力推理端 `apps/local-infer`（设计见 [docs/local-infer-architecture.md](local-infer-architecture.md)），不压垮低配 VPS。 |
| **存储与向量检索方案** | **单文件 SQLite + Go 内存余弦检索** | 个人一年 1000 小时录音 ≈ 3~5 万文本切片；Embedding 调云端 API 生成，向量以 BLOB 存入 SQLite（512 维 float32 实测 5 万条检索 p95 约 5.6 ms、峰值 RSS 85 MB）；**零外部中间件**（不装 Postgres / Milvus / Qdrant / Redis）。 |
| **采集与处理边界** | 严格按契约单向通信 | 电脑端只录、切片、上传（带断网本地队列），绝不做转写/LLM/检索；与服务端只通过 `contracts/ingest-meta.schema.json` 对接。 |

---

## 3. 建仓待决项的最终落地结论

建仓初期列出的 3 个落地待决项均已拍板并在一期实现闭环：

1. **首发开发顺序（已闭环）**：先落地 macOS 端 `apps/recorder`（PR-1 至 PR-4），再并行推进 Go `apps/server`（PR-5 至 PR-8），Windows 采集端与 `apps/local-infer` 留到二期。
2. **云端 API 接入（已闭环）**：服务端采用可插拔 Provider 接口（`ASRProvider`、`EmbeddingProvider`、`LLMProvider`），内置 OpenAI 兼容协议适配器与 Deepgram 中文说话人分离适配器，不绑定单一云厂商，通过环境变量启用。
3. **联调与部署形态（已闭环）**：本机单二进制与低配 VPS Docker 部署（`CGO_ENABLED=0` 静态编译、Bearer Token 鉴权、Streamable HTTP MCP 与极薄 `embed.FS` 管理台）同步落地。

---

## 4. 一手调研资产与原仓库溯源

* 本仓库已保留完整前期调研档案（只读历史参考）：
  * [docs/research/desktop-meeting-audio-capture/report.md](research/desktop-meeting-audio-capture/report.md)
  * [docs/research/desktop-meeting-audio-capture/verify.md](research/desktop-meeting-audio-capture/verify.md)
  * [docs/research/desktop-meeting-audio-capture/notes/](research/desktop-meeting-audio-capture/notes/)
* 原前期调研目录（只读参考，日常开发无需回看）：`/Users/dur/code/airpods-record`
  * 原路线 B 方案原文：`/Users/dur/code/airpods-record/docs/route-b-plan.md`（已演进为本仓库 [docs/architecture.md](architecture.md)）
  * 早期 AirPods 蓝牙协议与五 OS 限制调研：`/Users/dur/code/airpods-record/research/2026-12-10-airpods-airpods-airpods/report.md`
