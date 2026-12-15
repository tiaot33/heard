# 项目背景与决策演进归档（Background Handoff）

> **文档性质**：建仓背景与核心架构决策的历史演进归档（建仓于 2026-12-11）。如需查看当前架构、部署步骤或组件接口，请优先阅读 [README.md](../README.md) 与 [docs/architecture.md](architecture.md)。

---

## 1. 来龙去脉

`heard` 起源于个人全场景录音与 AI 纪要方案的前期调研。最初同时评估过两条路线：

- **路线 A（硬件自研，未纳入本仓）**：基于开发板自研蓝牙/USB 硬件录音豆原型。
- **路线 B（拆出为本仓库 `heard`）**：**不做硬件研发、不绑定蓝牙耳机私有协议逆向**，专注打造一套极简、可长期自托管的纯软件语音记忆系统：
  1. 电脑端双轨内录器与原生桌面托盘壳（戴 AirPods / 蓝牙耳机 / 有线耳机均可稳态双轨内录）
  2. 统一音频收件箱（同时兼容电脑内录、同步目录、网页上传与现成硬件录音豆自动拉取）
  3. 轻量服务端处理中心（云端/可选本地转写、说话人归类、自闭环跨场声纹、统计指标、AI 纪要、全文 + 语义混合检索）
  4. 统一 AI 接入与人工审阅层（Streamable HTTP MCP + `SKILL.md` + 极薄离线 Web 管理台）

**独立建仓原因**：剥离硬件研发后，软件系统边界非常纯粹，任何现有或未来的外部录音豆、手机备忘录都只需接入同一套收件箱契约即可共用全部处理与记忆能力。

---

## 2. 核心决策演进对照（建仓初衷 → 当前落地现状）

| 决策项 | 建仓初衷与拍板原则 | 当前仓库落地现状 |
| --- | --- | --- |
| **项目范围** | 纯软件语音记忆系统（不含录音豆硬件研发） | 已落地电脑采集端（`apps/recorder` + `apps/desktop`）、服务端（`apps/server`）、可选本地推理端（`apps/local-infer`）与外部 Agent 规范（`packages/skill`），并内置安克录音豆（`anker_lark`）与 Plaud V2 自动拉取适配器。 |
| **电脑采集技术栈** | Rust 零 GC 实时音频采集，macOS 走 CoreAudio Process Tap，Windows 走 WASAPI Process Loopback | `apps/recorder` 已完成双端实现（Windows 麦克风进一步改为原生 WASAPI `WindowsMicCapture` 规避 `AUTOCONVERTPCM` 静音缺陷），并基于 `longbridge/nsh` `=0.9.0` 落地单进程桌面壳 `apps/desktop`（详见 [desktop-gui-adr.md](desktop-gui-adr.md)）。macOS 已实机验证，Windows 待真机实测。 |
| **服务端交互形态** | Go 单体静态二进制面向 1C1G/2C2G 低配 VPS；早期曾考虑兼顾服务端查询 CLI | **已收敛为纯服务端启停进程**：去掉了早期的服务端查询/运维 CLI 与 `stdio` MCP，AI 交互统一收口到 Streamable HTTP MCP（`POST /mcp`），人工运维统一收口到内置离线 Web 管理台与 HTTP API。 |
| **说话人与跨场声纹** | 不在低配 VPS 上跑重型本地 ASR；电脑双轨左声道即 `[我]`，右声道靠 ASR 分离出 `spk_0 / spk_1` | **已明确边界并双线落地**：跨场声纹识别归属 `apps/server` 自闭环（默认关闭，开启后经零 PyTorch 轻量 ONNX Helper 提取向量 + SQLite 多原型底库匹配，不依赖重算力节点）；重型本地 ASR + 场内分离由可选独立节点 `apps/local-infer`（Rust + `transcribe.cpp` v0.6.0）通过 OpenAI 兼容协议提供（详见 [local-infer-architecture.md](local-infer-architecture.md)）。 |
| **存储与混合检索** | 单文件 SQLite + Go 内存余弦检索，零外部数据库/中间件 | 已落地纯 Go `modernc.org/sqlite`（WAL + FTS5 + 向量 BLOB），实测 5 万条 512 维向量检索 p95 延迟 `5.58 ms`、峰值 RSS `85.05 MB`。 |
| **采集与处理边界** | 严守契约单向通信，原始逐字稿不可篡改 | 采集端仅通过 [ingest-meta.schema.json](../contracts/ingest-meta.schema.json) 上传至收件箱；AI 修订统一经 `propose_edit` 生成待审草稿，LLM 错字校对另存 `corrected_text`，原始 `text` 永不覆写。 |

---

## 3. 前期一手调研档案

本仓库保留了建仓前对 macOS / Windows 会议内录底层机制的完整一手调研与交叉核查记录（只读参考，日常使用与开发优先查阅各组件内部文档）：

- 调研主报告：[docs/research/desktop-meeting-audio-capture/report.md](research/desktop-meeting-audio-capture/report.md)
- 独立交叉核查：[docs/research/desktop-meeting-audio-capture/verify.md](research/desktop-meeting-audio-capture/verify.md)
- 四个专题笔记目录：[docs/research/desktop-meeting-audio-capture/notes/](research/desktop-meeting-audio-capture/notes/)
