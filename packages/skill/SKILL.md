---
name: heard
description: >-
  Query and analyze the user's personal voice memory archive (meetings, conversations,
  voice stats, transcripts, summaries, action items) via heard MCP or CLI, and propose
  edits to summaries or speaker names without altering raw transcripts.
---

# heard — 个人语音记忆查询与复盘守则

当你代表用户查阅过往会议、对话原话、个人发言统计或整理待办时，必须遵守以下操作顺序与约束：

## 1. 先看概览与统计，按需分页拉原文（严禁一口气拉爆上下文）

1. **回答整体趋势 / 周期复盘类问题**（如“这周开了多久会”“我发言占比多少”）：
   * 优先调用 `get_voice_stats` 和 `list_sessions`。
2. **查找特定人物、主题或历史细节**（如“上个月谁提过报价”）：
   * 先调用 `search_memories` 定位命中的 `session_id` 和时间戳片段；
   * 需要背景时调用 `get_session_overview` 读纪要与结论；
   * 只有在需要核对确切原话时，才调用 `get_transcript_page`（每次仅拉取 200~500 字，必要时按页翻阅）。

## 2. 严格溯源，禁止编造

* 引用会议结论或对话原话时，**必须附带**：日期、会议标题（或会议软件/来源，如 `腾讯会议` / `线下导入`）、说话人与时间戳（例如 `2026-12-10 · 腾讯会议 · [我] 14:22`）。
* 搜不到或上下文不足时，**直接如实说明未找到**，严禁脑补或把不同会议的内容混在一起拼凑。

## 3. 修改纪要或标记说话人真名一律走草稿审核

* 当用户说“把这场里的 speaker_1 改成张三”或要求润色纪要、补充待办时，调用 `propose_edit` 生成待审草稿（附 diff 预览），提醒用户确认。
* 永远不要试图覆写或篡改原始音频对应的逐字稿记录。
