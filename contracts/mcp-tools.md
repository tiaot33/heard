# MCP 工具契约（`heard`）

以下 **7 个**记忆、统计、草稿与热词工具由 `apps/server`（Go）统一通过 **Streamable HTTP MCP** 暴露：

* **接入端点**：`POST /mcp`（Bearer Token 鉴权，由纯服务进程 `heard` 提供）
* **职责边界**：服务端不提供查询/运维 CLI 或 `stdio` MCP，也不通过远程 MCP 暴露基于服务端本地路径的音频导入工具；音频提交统一走 `POST /api/v1/ingest/upload`、Web 管理台拖拽上传（`GET /`）、`inbox/` 目录监控或 `pullsync` 硬件拉取。任务进度查询、全量草稿审阅与页面热词管理继续保留在内置 Web 管理台使用的 HTTP API（`/api/v1/jobs`、`/api/v1/drafts`、`/api/v1/hotwords`）。

---

## 一、记忆、统计、草稿与热词工具（`apps/server`）

| 工具名 | 只读 | 用途 | 关键输入参数 | 核心返回字段 |
|---|---|---|---|---|
| `search_memories` | 是 | **全文（FTS5）+ 语义（内存余弦）混合检索** | `query`, `date?` (`YYYY-MM-DD`), `timezone?` (IANA 如 `Asia/Shanghai` 或 `±HH:MM`，默认 `UTC`), `from?`, `to?`, `source_type?`, `source_app?`, `speaker?`, `kind?` (`meeting`/`conversation`/`voice_note`/`media_or_noise`), `include_noise?` (默认 `false`), `include_duplicates?` (默认 `false`), `limit?` (默认 10，最大 100) | `results`（含 `session_id`、标题、`kind`、`duplicate_of_session_id?`、日期、来源、会议软件、`start_ms` / `end_ms`、`start_at` / `end_at` 绝对 RFC 3339 时间、`segment_seq?`、`speaker`、`speaker_label`、`snippet`、`score`、`match_type`）、`total`、`hidden_noise_count`、`hidden_duplicate_count` |
| `list_sessions` | 是 | 按单日时间轴、时间范围、类型、来源、会议软件、标签筛选历史会话列表 | `date?` (`YYYY-MM-DD`，传入时 `order` 默认 `"asc"`), `timezone?` (IANA 或 `±HH:MM`，默认 `UTC`), `order?` (`asc`/`desc`), `from?`, `to?`, `source_type?`, `source_app?`, `tag?`, `kind?`, `include_noise?` (默认 `false`), `include_duplicates?` (默认 `false`), `limit?` (默认 20，最大 100), `cursor?` | `sessions`（轻量会话摘要，含 `kind`、`duplicate_of_session_id?`，不含全量逐字稿）、`hidden_noise_count`、`hidden_duplicate_count`、`next_cursor?`、`has_more` |
| `get_session_overview` | 是 | 读取单条语音会话/片段的摘要、关键结论、标签、说话人统计、折叠副本关联与待审草稿 | `session_id` | 标题、`kind`（`meeting`/`conversation`/`voice_note`/`media_or_noise`）、`duplicate_of_session_id?`、`dedup_dismissed?`、`duplicate_sessions?`（主会话下已折叠的同场外部录音副本列表）、起止时间、来源、摘要、`key_conclusions`（重要结论与后续跟进）、`tags`、`speakers`（发言时长/占比）、`stats`、`transcript_total_pages`、`pending_drafts_count`、`pending_drafts`（该会话最近最多 20 条待审草稿，含 `draft_id`、`edit_type`、`diff_preview`、`reason`、`source`、`created_at`） |
| `get_transcript_page` | 是 | 按页（每页 200~500 字）精确拉取带说话人与绝对/相对时间戳的逐字稿 | `session_id`, `page?` 或 `from_ms?` 或 `from_seq?`, `page_size?` (默认 350，范围 200~500) | `started_at`、`entries`（`seq`, `speaker`, `speaker_label`, `start_ms`, `end_ms`, `start_at`, `end_at`, `text`, `raw_text?`）、`page`、`total_pages`、`has_more`、`next_page?`、`next_from_ms?` |
| `get_voice_stats` | 是 | 读取结构化统计看板数据（默认排除 `media_or_noise` 与折叠重复副本） | `period` (`day`/`week`/`month`/`custom`), `from?`, `to?`, `include_noise?` (默认 `false`), `include_duplicates?` (默认 `false`) | 总时长、场次、`by_kind`、`hidden_noise_count`、`hidden_duplicate_count`、各渠道/软件占比、本人与远端发言时长/占比、总轮次、高频标签 |
| `propose_edit` | 否 | 建议修改会话标题、摘要或补全说话人真名（**绝不篡改原始逐字稿**） | `session_id`, `edit_type` (`rename_speaker`/`update_summary`/`update_title`), `payload`, `reason` | `draft_id`, `diff_preview`, `status: "pending_review"` |
| `manage_hotwords` | 否 | 查看或原子增删个人 ASR 热词表 | `add?`（字符串数组）, `delete?`（字符串数组） | `added`, `deleted`, `total`, `hotwords`（`term`, `created_at`） |

### 会话类型（`kind`）、单日时间轴、噪声折叠与重复副本折叠约定

* **会话类型 `kind`**：所有会话统一归类为 `meeting`（正式会议）、`conversation`（日常交谈/面谈）、`voice_note`（单人语音备忘/自言自语）或 `media_or_noise`（电视/播客外放或环境杂音）。
* **单日时间轴查询**：`search_memories` 与 `list_sessions` 支持传入 `date`（`YYYY-MM-DD`）与 `timezone`（IANA 时区如 `Asia/Shanghai` 或 `±HH:MM` 偏移，默认 `UTC`），自动换算为该自然日的起止区间。调用 `list_sessions` 时若指定了 `date`，`order` 默认改为 `"asc"`（按时间正序浏览全天时间轴）；未指定 `date` 时默认按倒序返回。
* **噪声默认折叠**：`search_memories`、`list_sessions` 与 `get_voice_stats` 默认 `include_noise: false`，排除 `media_or_noise` 并返回 `hidden_noise_count`（三者均按**去重后的不同被隐藏会话数**计数，与可见结果及 `hidden_duplicate_count` 严格互斥）；需要排查误判时可显式传 `include_noise: true` 或 `kind: "media_or_noise"`。
* **跨设备重复副本默认折叠**：同一场会议同时被电脑双轨与外部录音豆录下且经转写后文本锚点对齐（按时间单调、单次消费 token 覆盖、双轨窗口外独立对话保护及左右轨竞争归属校验）判定已被双轨完整覆盖时，外部会话会无损标记 `duplicate_of_session_id` 并默认在 `search_memories`、`list_sessions`、`get_voice_stats` 中折叠（返回去重后的不同被隐藏会话数 `hidden_duplicate_count`）。如需排查或核对原始录音豆逐字稿，可传 `include_duplicates: true`，或从主会话 `get_session_overview` 的 `duplicate_sessions` 字段跳转到对应副本。
* **绝对壁钟时间戳**：`search_memories` 命中项与 `get_transcript_page` 的每条逐字稿均在相对毫秒偏移 `start_ms` / `end_ms` 之外提供 RFC 3339 绝对时间戳 `start_at` / `end_at`（`get_transcript_page` 顶层同时返回会话 `started_at`），即便音频来自 8~24 小时连续长录音的 VAD 切片，也可直接还原真实发生时刻。

### `propose_edit` `payload` 契约（严格拒绝未知字段）

同一会话若已存在规范化 `payload` 相同的待审草稿（`pending_review`），服务端直接拒绝重复提交。提交前可通过 `get_session_overview` 返回的 `pending_drafts` 查看该会话现有待审草稿。

| `edit_type` | `payload` JSON 结构 | 校验约束 |
|---|---|---|
| `rename_speaker` | `{"speaker_label": "spk_1", "display_name": "张三"}` | 两字段必填非空；不可重命名 `[我]`；`speaker_label` 须存在于目标会话 |
| `update_title` | `{"title": "新标题"}` | `title` 必填非空 |
| `update_summary` | `{"summary": "摘要正文", "key_conclusions": ["结论1"]}` | `summary` 必填非空；`key_conclusions` 可选（存放重要结论与后续跟进，传入时整体替换，省略则不改动原结论） |

### `manage_hotwords` 行为约束

* `add` 与 `delete` 均省略或为空数组时，仅只读返回当前热词表，不修改数据（`added: 0`、`deleted: 0`）。
* 传入 `add` 或 `delete` 时，服务端对词条去除首尾空白并去重，在单次调用内按**先删后增**原子生效，并返回本次实际变更数 `added`、`deleted`、热词总数 `total` 与最新 `hotwords`（每项含 `term`、`created_at`）。

---

## 二、本机控录能力（`apps/recorder` 本地暴露，不混入云端中心）

> **实现状态**：已通过 `heard-recorder` CLI + 本机控制面（macOS Unix Socket / Windows Named Pipe，支持 `status`、`start`、`stop`、`config get/set`、`blacklist get/set/add/remove`、`outbox list/flush`）提供同等控录能力，且 [apps/desktop](../apps/desktop/README.md) 单进程内嵌运行时同样暴露该控制面；是否再封装为本机 MCP 工具按需决定。

| 工具名 | 用途 | 关键输入参数 |
|---|---|---|
| `recorder_status` | 查询本机内录器运行状态、当前是否录制中、活跃会议软件、待上传队列长度 | 无 |
| `recorder_start` | 手动开始录制（带可选标题或标签） | `title_hint?`, `tags?` |
| `recorder_stop` | 手动停止录制并封存上传 | 无 |
| `recorder_blacklist_get` / `recorder_blacklist_set` | 查看或调整被排除录制的娱乐进程黑名单（如音乐/视频播放器） | `apps?` |
