---
name: heard
description: >-
  Query and analyze the user's personal voice memory archive (meetings, conversations,
  voice notes, daily timelines, speaker directory, pipeline health, voice stats, transcripts,
  summaries, key conclusions) via heard Streamable HTTP MCP tools, propose reviewed edits
  without altering raw transcripts, and maintain personal ASR hotwords.
---

# heard — 个人语音记忆查询、草稿与热词操作守则

所有与 `heard` 记忆库的 AI 交互均通过 `heard` 服务端暴露的 **Streamable HTTP MCP**（`POST /mcp`，Bearer Token 鉴权）完成；服务端不提供查询/运维 CLI，也不通过远程 MCP 接收音频文件上传或控制本机录音客户端（音频提交由录音客户端、Web 管理台拖拽上传、`inbox/` 或硬件拉取完成）。

当你代表用户查阅过往会议、日常对话、语音备忘、全天录音片段、通讯录说话人、流水线状态、个人发言统计、提议修订或维护个人热词表时，必须遵守以下顺序与约束：

## 1. 先看概览、时间轴、通讯录与统计，按需分页拉原文（严禁一口气拉爆上下文）

1. **回答单日时间轴 / 特定时段问题**（如“今天下午三点前后和谁聊了什么”“昨天上午都干了啥”）：
   * 优先调用 `list_sessions(date="YYYY-MM-DD", timezone="Asia/Shanghai")`（按用户所在时区传入 IANA 时区或 `±HH:MM`；传入 `date` 时默认 `order="asc"` 正序返回当天时间轴），查看全天片段的起止时间、`kind` 与摘要，定位目标时段后再调用 `get_session_overview` 或 `get_transcript_page`。
   * 如需在某一天内按关键词定位，可直接调用 `search_memories(query=..., date="YYYY-MM-DD", timezone=...)`。
2. **回答整体趋势 / 周期复盘类问题**（如“今天/这周/这个月开了多久会”“各类对话和备忘各占多少”）：
   * 优先调用 `get_voice_stats(period="day"|"week"|"month"|"custom", timezone="Asia/Shanghai")`：务必传入用户所在 IANA 时区（如 `"Asia/Shanghai"`），服务端会按该时区自然日/ISO 自然周/自然月计算边界并仅统计已完成（`status="done"`）会话（返回 `by_kind`、`hidden_noise_count` 与 `hidden_duplicate_count`，默认排除 `media_or_noise` 与折叠重复副本）；再按需配合 `list_sessions`。
3. **查找特定人物、主题或历史细节**（如“上个月谁提过报价”“某位同事参加过哪些会”）：
   * 需要确认某位联系人的规范姓名、备注或参会场次时，先调用 `list_speakers(query=...)` 查已知说话人通讯录，避免拼写不一致或重复建人名；
   * 调用 `search_memories`（同时覆盖逐字稿 FTS5、会话标题/摘要/关键结论 `sessions_fts` 与语义向量，可按 `date`、`timezone`、`kind`、`source_type`、`speaker` 过滤）定位命中的 `session_id` 与时间戳片段；
   * 需要背景时调用 `get_session_overview` 读 `kind`、摘要、关键结论、标签、说话人统计、折叠副本关联（`duplicate_of_session_id` / `duplicate_sessions`）与当前 `pending_drafts`；
   * 只有在需要核对确切原话时，才调用 `get_transcript_page`（每次仅拉取 200~500 字，必要时按 `page`、`from_ms` 或 `from_seq` 翻页）。
4. **排查“刚录的会议为什么还没查到”或流水线积压问题**：
   * 调用 `get_pipeline_status` 检查实时队列（`jobs.queued`/`processing`/`failed`/`done`）、`active_jobs` 当前处理阶段、`recent_failed` 失败摘要以及 `runtime` 后端就绪状态（例如 `local_infer_online` 是否离线），直接向用户解释当前真实状态而不要猜测丢失。
5. **尊重默认折叠的噪声片段（`media_or_noise`）与跨设备重复副本**：
   * `list_sessions`、`search_memories` 与 `get_voice_stats` 默认 `include_noise=false` 且 `include_duplicates=false`，会折叠媒体外放/环境杂音（`hidden_noise_count`）以及已被电脑双轨完整覆盖的外部录音副本（`hidden_duplicate_count`）。
   * 日常回答无需主动展开这些片段；只有在用户明确要求排查误判、查找媒体/环境声音或核对录音豆原始副本时，才传 `include_noise=true`、`kind="media_or_noise"` 或 `include_duplicates=true`（也可通过主会话概览中的 `duplicate_sessions` 直接查阅对应副本）。若确认某条有效会议被误判为 `media_or_noise`，可通过 `propose_edit(edit_type="update_kind")` 提议救回。

## 2. 严格溯源，禁止编造

* 引用结论或对话原话时，**必须附带**：日期、绝对壁钟时间 `HH:MM`（优先取 `start_at` / `end_at` 换算为用户本地时区）、会话标题或来源/类型（如 `腾讯会议` / `线下对话` / `语音备忘`）与说话人（例如 `2026-12-10 15:12 · 线下对话 · [我]` 或 `2026-12-10 14:22 · 腾讯会议 · spk_1`）。
* 搜不到或上下文不足时，**直接如实说明未找到**（若怀疑录音仍在处理，可先调 `get_pipeline_status` 核实），严禁脑补或把不同片段的内容混在一起拼凑。

## 3. 修改摘要、标题、分类、标签或标记说话人真名：先看已有草稿，再提修订

* 永远不要试图覆写或篡改原始逐字稿记录；所有修改都必须走 `propose_edit` 生成待审草稿（`status: "pending_review"`），提醒用户在 Web 管理台确认。
* **避免重复提交**：调用 `propose_edit` 之前，先检查 `get_session_overview` 返回的 `pending_drafts`（最近最多 20 条待审草稿），确认不存在相同或冲突的修订提案。同一会话下规范化内容相同的重复待审草稿也会被服务端直接拒绝。
* `propose_edit` 顶层参数：`session_id`（必填）、`edit_type`（必填）、`payload`（必填，严格遵循 JSON Schema 校验且拒绝未知字段）、`reason`（必填，简述修改依据）。

### `propose_edit` 5 种 `edit_type` 精确 `payload` 规范

1. **`rename_speaker`**（给远端说话人标签标注真实姓名；建议先调 `list_speakers` 对齐通讯录已有姓名）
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

3. **`update_summary`**（更新会话摘要与可选关键结论）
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

4. **`update_kind`**（纠正会话分类，例如将误判为 `media_or_noise` 的有效会话救回）
   ```json
   {
     "kind": "meeting"
   }
   ```
   * `kind` 必填，仅允许 `meeting`、`conversation`、`voice_note`、`media_or_noise`。

5. **`update_tags`**（整体更新会话标签列表）
   ```json
   {
     "tags": ["报价", "架构"]
   }
   ```
   * `tags` 必填字符串数组（每项去首尾空白后须非空并自动去重；传空数组 `[]` 清空标签）。

## 4. 发现高频 ASR 专有名词错字时维护个人热词表

* 当你在逐字稿中发现特定人名、产品名、缩写或领域术语反复被云端 ASR 识别错误时，调用 `manage_hotwords` 维护个人热词表：
  1. 只读查询：调用 `manage_hotwords` 且不传参数（或传 `{}`），直接返回当前 `hotwords` 与 `total`，不修改数据；
  2. 原子增删：传入可选字段 `add`（字符串数组）与 `delete`（字符串数组），例如 `{"add": ["词条1", "词条2"], "delete": ["待删词条"]}`。服务端会自动去首尾空白并去重，先删后增原子生效，返回 `added`、`deleted`、`total` 与最新 `hotwords`（含 `term`、`created_at`）。
* 热词表会自动透传给后续转写任务，提升同类专有名词的识别准确率，但不会回改历史原始逐字稿。

## 5. 逐字稿含糊或需核实原话时按需原声复听（`relisten_audio_excerpt`）

* **仅按需调用，严禁滥用**：先通过 `get_transcript_page` 定位目标时间段。只有当逐字稿存在明显含糊（例如 `[Hard Speech]`、疑似数字/金额/专有名词听错、口头承诺措辞存疑）或用户明确要求“听一下原声确认原话”时，才调用 `relisten_audio_excerpt`；严禁对整场录音切片轮询或无必要反复调用。
* **调用参数与硬护栏**：
  * 必填：`session_id`、`start_ms`（`>= 0`）、`end_ms`（`> start_ms`）、`question`（写清你要核实的具体疑问）。
  * 单次复听区间硬上限 **`60000 ms`（60 秒）**；尽量把区间控制在精确存疑的 10~30 秒内，节省多模态音频费用并提升准确率。
  * 返回 `excerpt_transcript`（原声精准复听文本）、`answer`（针对问题的回答）、`confidence`（`high` / `medium` / `low`）与 `notes`（噪音、差异或不确定性说明）。若 `confidence` 为 `low`，务必如实告知用户无法完全听清。
* **错误处理与只读边界**：
  * 若返回 `audio_pruned`，说明该会话归档原声已按清理策略删盘或磁盘文件缺失，直接告知用户原声已清理、仅可参考现有逐字稿，不要重试。
  * 若返回 `relisten_unconfigured` 或 `budget_exceeded`，如实告知用户当前未配置多模态音频模型或已触发每日预算软上限熔断。
  * 该工具**严格只读**，不会修改数据库原始逐字稿；若复听后确认摘要、标题或人名需要修正，请继续按第 3 节走 `propose_edit` 提交待审草稿。
