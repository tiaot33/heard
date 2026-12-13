---
name: heard
description: >-
  Query and analyze the user's personal voice memory archive (meetings, conversations,
  voice stats, transcripts, summaries, key conclusions) via heard Streamable HTTP MCP tools,
  propose reviewed edits without altering raw transcripts, and maintain personal ASR hotwords.
---

# heard — 个人语音记忆查询、草稿与热词操作守则

所有与 `heard` 记忆库的 AI 交互均通过 `heard` 服务端暴露的 **Streamable HTTP MCP**（`POST /mcp`，Bearer Token 鉴权）完成；服务端不提供查询/运维 CLI，也不通过远程 MCP 接收音频文件上传（音频提交由录音客户端、Web 管理台拖拽上传、`inbox/` 或硬件拉取完成）。

当你代表用户查阅过往会议、对话原话、个人发言统计、提议修订或维护个人热词表时，必须遵守以下顺序与约束：

## 1. 先看概览与统计，按需分页拉原文（严禁一口气拉爆上下文）

1. **回答整体趋势 / 周期复盘类问题**（如“这周开了多久会”“我发言占比多少”）：
   * 优先调用 `get_voice_stats` 和 `list_sessions`。
2. **查找特定人物、主题或历史细节**（如“上个月谁提过报价”）：
   * 先调用 `search_memories` 定位命中的 `session_id` 和时间戳片段；
   * 需要背景时调用 `get_session_overview` 读纪要、关键结论、标签、参会人统计与当前 `pending_drafts`；
   * 只有在需要核对确切原话时，才调用 `get_transcript_page`（每次仅拉取 200~500 字，必要时按 `page` 或 `from_ms` 翻页）。

## 2. 严格溯源，禁止编造

* 引用会议结论或对话原话时，**必须附带**：日期、会议标题（或会议软件/来源，如 `腾讯会议` / `线下导入`）、说话人与时间戳（例如 `2026-12-10 · 腾讯会议 · [我] 14:22`）。
* 搜不到或上下文不足时，**直接如实说明未找到**，严禁脑补或把不同会议的内容混在一起拼凑。

## 3. 修改纪要、标题或标记说话人真名：先看已有草稿，再提修订

* 永远不要试图覆写或篡改原始逐字稿记录；所有修改都必须走 `propose_edit` 生成待审草稿（`status: "pending_review"`），提醒用户在 Web 管理台确认。
* **避免重复提交**：调用 `propose_edit` 之前，先检查 `get_session_overview` 返回的 `pending_drafts`（最近最多 20 条待审草稿），确认不存在相同或冲突的修订提案。同一会话下规范化内容相同的重复待审草稿也会被服务端直接拒绝。
* `propose_edit` 顶层参数：`session_id`（必填）、`edit_type`（必填）、`payload`（必填，严格校验且拒绝未知字段）、`reason`（必填，简述修改依据）。

### `propose_edit` 3 种 `edit_type` 精确 `payload` 规范

1. **`rename_speaker`**（给远端说话人标签标注真实姓名）
   ```json
   {
     "speaker_label": "spk_1",
     "display_name": "张三"
   }
   ```
   * `speaker_label` 与 `display_name` 均为必填非空字符串。
   * 不可重命名本人标签 `[我]`；`speaker_label` 必须存在于该会话的说话人或逐字稿中。

2. **`update_title`**（修改会话标题）
   ```json
   {
     "title": "Q4 报价与交付排期评审"
   }
   ```
   * `title` 为必填非空字符串。

3. **`update_summary`**（更新会议摘要与可选关键结论）
   ```json
   {
     "summary": "评审了 Q4 硬件与云服务报价方案，确认交付节点。",
     "key_conclusions": [
       "采用纯 Go 服务端部署方案",
       "报价控制在 12 万元以内，周五前由张三发出最终报价单"
     ]
   }
   ```
   * `summary` 为必填非空字符串。
   * `key_conclusions` 可选（字符串数组）：用于记录重要结论与后续跟进，传入时整体替换原结论列表，省略时保持原 `key_conclusions` 不变。

## 4. 发现高频 ASR 专有名词错字时维护个人热词表

* 当你在逐字稿中发现特定人名、产品名、缩写或领域术语反复被云端 ASR 识别错误时，调用 `manage_hotwords` 维护个人热词表：
  1. 只读查询：调用 `manage_hotwords` 且不传参数（或传 `{}`），直接返回当前 `hotwords` 与 `total`，不修改数据；
  2. 原子增删：传入可选字段 `add`（字符串数组）与 `delete`（字符串数组），例如 `{"add": ["词条1", "词条2"], "delete": ["待删词条"]}`。服务端会自动去首尾空白并去重，先删后增原子生效，返回 `added`、`deleted`、`total` 与最新 `hotwords`（含 `term`、`created_at`）。
* 热词表会自动透传给后续云端转写任务，提升同类专有名词的识别准确率，但不会回改历史原始逐字稿。
