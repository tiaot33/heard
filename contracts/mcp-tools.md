# MCP 工具契约（`heard`）

以下 **10 个**记忆、通讯录、流水线诊断、统计、原声复听、草稿与热词工具由 `apps/server`（Go）统一通过 **Streamable HTTP MCP** 暴露：

* **接入端点**：`POST /mcp`（单一 `auth_token` Bearer 鉴权，由纯服务进程 `heard` 提供）
* **职责边界**：
  * 服务端不提供查询/运维 CLI 或 `stdio` MCP，也不通过远程 MCP 暴露基于服务端本地路径的音频导入工具；音频提交统一走 `POST /api/v1/ingest/upload`、Web 管理台拖拽上传（`GET /`）、`inbox/` 目录监控或 `pullsync` 硬件拉取。
  * 本机采集端（`apps/recorder` / `apps/desktop`）仅提供本机控录 CLI 与本机 IPC（macOS Unix Socket / Windows Named Pipe），**不暴露 MCP 工具**。
  * 所有 MCP 工具错误路径均执行服务端脱敏：参数校验、资源不存在与状态冲突返回清晰可读信息；内部 SQLite / SQL / 文件路径与驱动报错仅记入服务端日志，绝不向 MCP 调用方裸吐内部细节。

---

## 一、记忆、通讯录、诊断、统计、草稿与热词工具（`apps/server`）

| 工具名 | 只读 | 用途 | 关键输入参数 | 核心返回字段 |
|---|---|---|---|---|
| `search_memories` | 是 | **全文（逐字稿 FTS5 + 会话标题/摘要/关键结论 `sessions_fts`）+ 语义（内存余弦）混合检索** | `query`, `date?` (`YYYY-MM-DD`), `timezone?` (IANA 如 `Asia/Shanghai` 或 `±HH:MM`，默认服务端时区), `from?`, `to?`, `source_type?`, `source_app?`, `speaker?`, `kind?` (`meeting`/`conversation`/`voice_note`/`media_or_noise`), `include_noise?` (默认 `false`), `include_duplicates?` (默认 `false`), `limit?` (默认 10，最大 100) | `results`（含 `session_id`、标题、`kind`、`duplicate_of_session_id?`、日期、来源、会议软件、`start_ms` / `end_ms`、`start_at` / `end_at` 绝对 RFC 3339 时间、`segment_seq?`、`speaker`、`speaker_label`、`snippet`、`score`、`match_type`）、`total`、`hidden_noise_count`、`hidden_duplicate_count` |
| `list_sessions` | 是 | 按单日时间轴、时间范围、类型、来源、会议软件、标签筛选历史会话列表 | `date?` (`YYYY-MM-DD`，传入时 `order` 默认 `"asc"`), `timezone?` (IANA 或 `±HH:MM`，默认服务端时区), `order?` (`asc`/`desc`), `from?`, `to?`, `source_type?`, `source_app?`, `tag?`, `kind?`, `include_noise?` (默认 `false`), `include_duplicates?` (默认 `false`), `limit?` (默认 20，最大 100), `cursor?` | `sessions`（轻量会话摘要，含 `kind`、`duplicate_of_session_id?`，不含全量逐字稿）、`hidden_noise_count`、`hidden_duplicate_count`、`next_cursor?`、`has_more` |
| `get_session_overview` | 是 | 读取单条语音会话/片段的摘要、关键结论、标签、说话人统计、折叠副本关联与待审草稿 | `session_id` | 标题、`kind`（`meeting`/`conversation`/`voice_note`/`media_or_noise`）、`duplicate_of_session_id?`、`dedup_dismissed?`、`duplicate_sessions?`（主会话下已折叠的同场外部录音副本列表）、起止时间、来源、摘要、`key_conclusions`（重要结论与后续跟进）、`tags`、`speakers`（发言时长/占比）、`stats`、`transcript_total_pages`、`pending_drafts_count`、`pending_drafts`（该会话最近最多 20 条待审草稿，含 `draft_id`、`edit_type`、`diff_preview`、`reason`、`source`、`created_at`） |
| `get_transcript_page` | 是 | 按页（每页 200~500 字）精确拉取带说话人与绝对/相对时间戳的逐字稿 | `session_id`, `page?` 或 `from_ms?` 或 `from_seq?`, `page_size?` (默认 350，范围 200~500) | `started_at`、`entries`（`seq`, `speaker`, `speaker_label`, `start_ms`, `end_ms`, `start_at`, `end_at`, `text`, `raw_text?`）、`page`、`total_pages`、`has_more`、`next_page?`、`next_from_ms?` |
| `list_speakers` | 是 | 查询个人已知说话人通讯录（含本人标记、备注、参会场次与已确认声纹数） | `query?`（按姓名或备注不区分大小写子串筛选）, `limit?` (默认 50，最大 200), `offset?` (默认 0) | `speakers`（`speaker_id`, `display_name`, `is_self?`, `notes`, `session_count`, `verified_embedding_count`, `embeddings_by_source_type`, `created_at`, `updated_at`）、`total`、`has_more` |
| `get_pipeline_status` | 是 | 查询异步处理流水线与队列实时健康度（排查录音积压、处理中阶段、脱敏后近期失败与本地推理节点在线状态） | `recent_limit?` (默认 10，最大 50) | `healthy`、`jobs`（`queued`, `processing`, `failed`, `done`）、`active_jobs`（`job_id`, `session_id?`, `raw_recording_id?`, `job_type`, `stage`, `attempts`, `max_attempts`, `updated_at`）、`recent_failed`（含脱敏后的 `error_summary`）、`runtime?`（`asr_configured`, `asr_backend?`, `local_infer_active?`, `local_infer_online?`, `llm_configured`, `correction_enabled`, `embedding_configured`, `voiceprint_enabled`） |
| `get_voice_stats` | 是 | 读取结构化统计看板数据（仅统计已完成 `status = 'done'` 会话，默认排除 `media_or_noise` 与折叠重复副本） | `period` (`day`/`week`/`month`/`custom`), `timezone?` (IANA 如 `Asia/Shanghai` 或 `±HH:MM`，默认服务端时区；`day`/`week`/`month` 按该时区自然日/ISO 自然周/自然月切分边界), `from?`, `to?`, `include_noise?` (默认 `false`), `include_duplicates?` (默认 `false`) | `period`、`from`、`to`、总时长、场次、`by_kind`、`hidden_noise_count`、`hidden_duplicate_count`、各渠道/软件占比、本人与远端发言时长/占比、总轮次、高频标签 |
| `propose_edit` | 否 | 建议修改会话标题、摘要、分类、标签或补全说话人真名（**绝不篡改原始逐字稿**） | `session_id`, `edit_type` (`rename_speaker`/`update_title`/`update_summary`/`update_kind`/`update_tags`), `payload`（严格类型化 JSON Schema）, `reason` | `draft_id`, `diff_preview`, `status: "pending_review"` |
| `manage_hotwords` | 否 | 查看或原子增删个人 ASR 热词表 | `add?`（字符串数组）, `delete?`（字符串数组） | `added`, `deleted`, `total`, `hotwords`（`term`, `created_at`） |
| `relisten_audio_excerpt` | 是 | **按需原声复听**：从归档原声精确裁出 ≤ 60 秒 **Ogg Opus** 片段，连同前后各 3 句逐字稿送入多模态音频模型核实含糊原话、数字或专有名词（严格只读，绝不修改数据库逐字稿） | `session_id`（必填）, `start_ms`（必填，整数 `>= 0`）, `end_ms`（必填，整数 `> start_ms` 且 `end_ms - start_ms <= 60000`）, `question`（必填，具体待核实疑问） | `session_id`, `start_ms`, `end_ms`, `start_at`, `end_at`, `audio_duration_ms`, `excerpt_transcript`（精准复听文本）, `answer`（针对 `question` 的回答）, `confidence`（`high`/`medium`/`low`）, `notes`（置信度与差异说明）, `model` |

### 会话类型（`kind`）、单日时间轴、自然周期统计、噪声折叠与重复副本折叠约定

* **会话类型 `kind`**：所有会话统一归类为 `meeting`（正式会议）、`conversation`（日常交谈/面谈）、`voice_note`（单人语音备忘/自言自语）或 `media_or_noise`（电视/播客外放或环境杂音）。
* **单日时间轴查询**：`search_memories` 与 `list_sessions` 支持传入 `date`（`YYYY-MM-DD`）与 `timezone`（IANA 时区如 `Asia/Shanghai` 或 `±HH:MM` 偏移，默认服务端配置时区），自动换算为该自然日的半开区间 `[00:00:00, 次日 00:00:00)`。调用 `list_sessions` 时若指定了 `date`，`order` 默认改为 `"asc"`（按时间正序浏览全天时间轴）；未指定 `date` 时默认按倒序返回。
* **自然周期统计与 `status = 'done'` 过滤**：`get_voice_stats` 支持 `timezone` 参数（无效 IANA 时区直接返回校验错误）；当 `period` 为 `day`、`week`（ISO 周一至周日）或 `month` 且未显式传 `from`/`to` 时，按目标时区自然日/周/月半开边界 `[start, end)` 计算，而非滚动 UTC 24h/7d/30d；且仅纳入 `status = 'done'` 会话，避免排队中/处理中/失败会话拉低有效发言占比。
* **摘要与元数据全文检索覆盖**：`search_memories` 的词法检索同时覆盖 `transcript_segments_fts`（逐字稿，优先使用校对后文本）与 `sessions_fts`（会话 `title`、`summary`、`key_conclusions_json`），并保留 `< 3` 字符短词 `LIKE` 回退；仅命中元数据的结果返回会话级命中（无 `segment_seq`）并与语义检索正常融合，同时严格维持 `hidden_noise_count` 与 `hidden_duplicate_count` 互斥计数。
* **噪声默认折叠**：`search_memories`、`list_sessions` 与 `get_voice_stats` 默认 `include_noise: false`，排除 `media_or_noise` 并返回 `hidden_noise_count`（三者均按**去重后的不同被隐藏会话数**计数，与可见结果及 `hidden_duplicate_count` 严格互斥）；需要排查误判时可显式传 `include_noise: true` 或 `kind: "media_or_noise"`，确认误判后可通过 `propose_edit(edit_type="update_kind")` 提议救回。
* **跨设备重复副本默认折叠**：同一场会议同时被电脑双轨与外部录音豆录下且经转写后文本锚点对齐（按时间单调、单次消费 token 覆盖、双轨窗口外独立对话保护及左右轨竞争归属校验）判定已被双轨完整覆盖时，外部会话会无损标记 `duplicate_of_session_id` 并默认在 `search_memories`、`list_sessions`、`get_voice_stats` 中折叠（返回去重后的不同被隐藏会话数 `hidden_duplicate_count`）。如需排查或核对原始录音豆逐字稿，可传 `include_duplicates: true`，或从主会话 `get_session_overview` 的 `duplicate_sessions` 字段跳转到对应副本。
* **绝对壁钟时间戳**：`search_memories` 命中项与 `get_transcript_page` 的每条逐字稿均在相对毫秒偏移 `start_ms` / `end_ms` 之外提供 RFC 3339 绝对时间戳 `start_at` / `end_at`（`get_transcript_page` 顶层同时返回会话 `started_at`），即便音频来自 8~24 小时连续长录音的 VAD 切片，也可直接还原真实发生时刻。

### `propose_edit` 严格类型化 `payload` 契约（JSON Schema 强校验，拒绝未知字段）

`tools/list` 为 `propose_edit` 暴露显式 JSON Schema 2020-12 约束（`edit_type` 枚举 + `allOf`/`if`/`then` 分支 + `additionalProperties: false`），确保调用方在提交前即可获知每种操作精确字段定义。同一会话若已存在规范化 `payload` 相同的待审草稿（`pending_review`），服务端直接拒绝重复提交。提交前可通过 `get_session_overview` 返回的 `pending_drafts` 查看该会话现有待审草稿。

| `edit_type` | `payload` JSON 结构 | 校验约束 |
|---|---|---|
| `rename_speaker` | `{"speaker_label": "spk_1", "display_name": "张三"}` | 两字段必填非空；不可重命名 `[我]`；`speaker_label` 须存在于目标会话 |
| `update_title` | `{"title": "新标题"}` | `title` 必填非空 |
| `update_summary` | `{"summary": "摘要正文", "key_conclusions": ["结论1"]}` | `summary` 必填非空；`key_conclusions` 可选（存放重要结论与后续跟进，传入时整体替换，省略则不改动原结论） |
| `update_kind` | `{"kind": "meeting"}` | `kind` 必填，枚举限定 `meeting` / `conversation` / `voice_note` / `media_or_noise`（可用于救回被误判为 `media_or_noise` 的有效录音） |
| `update_tags` | `{"tags": ["报价", "架构"]}` | `tags` 必填字符串数组（元素去首尾空白后须非空并自动去重；传空数组 `[]` 清空标签） |

### `manage_hotwords` 行为约束

* `add` 与 `delete` 均省略或为空数组时，仅只读返回当前热词表，不修改数据（`added: 0`、`deleted: 0`）。
* 传入 `add` 或 `delete` 时，服务端对词条去除首尾空白并去重，在单次调用内按**先删后增**原子生效，并返回本次实际变更数 `added`、`deleted`、热词总数 `total` 与最新 `hotwords`（每项含 `term`、`created_at`）。

### `relisten_audio_excerpt` 硬护栏与按需调用约定

* **严格只读与最小化调用**：仅当 `get_transcript_page` 中某段文字明显含糊（如 `[Hard Speech]`、疑似同音错词、关键数字/金额/专有名词存疑）或用户明确要求核实原声原话时调用，禁止批量遍历整场会议或滥用。工具本身**绝不修改**数据库中的原始逐字稿或会话字段；如复听后确需修正摘要、标题或人名，仍按规范调用 `propose_edit` 生成待审草稿。
* **60 秒硬上限与坐标校验**：单次裁片时长硬上限 `60000 ms`（60 秒）；`start_ms < 0`、`end_ms <= start_ms`、`end_ms - start_ms > 60000` 或区间完全超出该会话可用音频范围时直接返回参数校验错误。
* **Ogg Opus 音频通道**：服务端复用混合精准 `-ss` 的 `libopus` **Ogg Opus** 裁片（支持 `source_offset_ms` 长录音切段与跨 chunk 拼接），并自动清理临时文件，经多模态 `input_audio`（`format: "ogg"`）通道发送给已配置的多模态模型。
* **结构化错误码（绝不返回裸 500）**：
  * `audio_pruned`：该会话归档原声已被清理删盘或磁盘文件已缺失（原始逐字稿不受影响）。
  * `relisten_unconfigured`：服务端尚未配置支持多模态音频输入的模型（需在「方案配置」中开启音频精校 / 多模态模型）。
  * `budget_exceeded`：已触发每日云端预算软上限熔断（用量自动计入 `usage_events`，`stage = "relisten"`）。
