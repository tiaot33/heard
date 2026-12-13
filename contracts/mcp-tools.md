# MCP 工具契约（`heard`）

以下 **11 个**记忆、统计、草稿与热词工具由 `apps/server`（Go）统一通过 **Streamable HTTP MCP** 暴露：

* **接入端点**：`POST /mcp`（Bearer Token 鉴权，由纯服务进程 `heard` 提供）
* **职责边界**：服务端不再提供查询/运维 CLI 或 `stdio` MCP，也不通过远程 MCP 暴露基于服务端本地路径的音频导入工具；音频提交统一走 `POST /api/v1/ingest/upload`、Web 管理台拖拽上传（`GET /`）、`inbox/` 目录监控或 `pullsync` 硬件拉取。

---

## 一、记忆、统计、草稿与热词工具（`apps/server`）

| 工具名 | 只读 | 用途 | 关键输入参数 | 核心返回字段 |
|---|---|---|---|---|
| `search_memories` | 是 | **全文（FTS5）+ 语义（内存余弦）混合检索** | `query`, `from?`, `to?`, `source_type?`, `source_app?`, `speaker?`, `limit?` (默认 10，最大 100) | `results`（含 `session_id`、标题、日期、来源、会议软件、`start_ms` / `end_ms`、说话人、原话片段、相关度分）、`total` |
| `list_sessions` | 是 | 按时间、来源、会议软件、标签筛选历史会话列表 | `from?`, `to?`, `source_type?`, `source_app?`, `tag?`, `limit?` (默认 20，最大 100), `cursor?` | `sessions`（轻量会话摘要，不含全量逐字稿）、`next_cursor?`、`has_more` |
| `get_session_overview` | 是 | 读取单场会议的纪要、结论、待办、参会人与发言统计 | `session_id` | 标题、起止时间、来源、摘要、`key_conclusions`、`action_items`、`speakers`（发言时长/占比）、`stats`、`transcript_total_pages`、`pending_drafts_count` |
| `get_transcript_page` | 是 | 按页（每页 200~500 字）精确拉取带说话人与时间戳的逐字稿 | `session_id`, `page?` 或 `from_ms?`, `page_size?` (默认 350，范围 200~500) | `entries`（`speaker`, `speaker_label`, `start_ms`, `end_ms`, `text`, `raw_text?`）、`page`、`total_pages`、`has_more`、`next_page?`、`next_from_ms?` |
| `get_voice_stats` | 是 | 读取结构化统计看板数据 | `period` (`day`/`week`/`month`/`custom`), `from?`, `to?` | 总时长、场次、各渠道/软件占比、本人与远端发言时长/占比、总轮次、高频标签、待办总数与完成数 |
| `get_job_status` | 是 | 轮询音频转写、切片、纪要生成进度 | `job_id` | `job_id`, `session_id`, `status` (`queued`/`processing`/`done`/`failed`), `stage`, `error?` |
| `propose_edit` | 否 | 建议修改会议标题、纪要、待办或补全说话人真名（**绝不篡改原始逐字稿**） | `session_id`, `edit_type` (`rename_speaker`/`update_summary`/`update_title`/`update_todos`), `payload`, `reason` | `draft_id`, `diff_preview`, `status: "pending_review"` |
| `list_drafts` | 是 | 列出草稿记录，供 AI 在调用 `propose_edit` 前查重 | `session_id?`, `status?`（默认 `pending_review`，支持 `pending_review`/`approved`/`rejected`/`all`）, `limit?`（默认 20，最大 100） | `drafts`（`draft_id`, `session_id`, `edit_type`, `payload_json`, `diff_preview`, `reason`, `status`, `source`, `created_at`, `reviewed_at?`）、`total` |
| `list_hotwords` | 是 | 查看个人 ASR 热词表 | 无 | `hotwords`（`term`, `created_at`）、`total` |
| `add_hotwords` | 否 | 批量添加个人 ASR 热词（自动去首尾空白并去重） | `words`（非空字符串数组） | `added`, `total`, `hotwords` |
| `delete_hotwords` | 否 | 从个人 ASR 热词表删除指定词条 | `words`（非空字符串数组） | `deleted`, `total`, `hotwords` |

### `propose_edit` `payload` 契约（严格拒绝未知字段）

| `edit_type` | `payload` JSON 结构 | 校验约束 |
|---|---|---|
| `rename_speaker` | `{"speaker_label": "spk_1", "display_name": "张三"}` | 两字段必填非空；不可重命名 `[我]`；`speaker_label` 须存在于目标会话 |
| `update_title` | `{"title": "新标题"}` | `title` 必填非空 |
| `update_summary` | `{"summary": "摘要正文", "key_conclusions": ["结论1"]}` | `summary` 必填非空；`key_conclusions` 可选（省略则不改动原结论） |
| `update_todos` | `{"action_items": [{"task": "事项", "owner": "张三", "deadline": "周五", "completed": false}]}` | `action_items` 必填数组且整体替换原列表；每项 `task` 必填非空，`owner`/`deadline`/`completed` 可选 |

---

## 二、本机控录能力（`apps/recorder` 本地暴露，不混入云端中心）

> **实现状态**：已通过 `heard-recorder` CLI + 本机控制面（macOS Unix Socket / Windows Named Pipe，支持 `status`、`start`、`stop`、`config get/set`、`blacklist get/set/add/remove`、`outbox list/flush`）提供同等控录能力，且 [apps/desktop](../apps/desktop/README.md) 单进程内嵌运行时同样暴露该控制面；是否再封装为本机 MCP 工具按需决定。

| 工具名 | 用途 | 关键输入参数 |
|---|---|---|
| `recorder_status` | 查询本机内录器运行状态、当前是否录制中、活跃会议软件、待上传队列长度 | 无 |
| `recorder_start` | 手动开始录制（带可选标题或标签） | `title_hint?`, `tags?` |
| `recorder_stop` | 手动停止录制并封存上传 | 无 |
| `recorder_blacklist_get` / `recorder_blacklist_set` | 查看或调整被排除录制的娱乐进程黑名单（如音乐/视频播放器） | `apps?` |
