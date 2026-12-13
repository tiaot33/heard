# MCP 工具契约（`heard`）

以下 8 个记忆与统计工具已由 `apps/server`（Go）统一实现，复用同一套 Service 逻辑并同时支持：
* **本机部署**：`heard mcp stdio`（`stdio` MCP）
* **云服务器部署**：`POST /mcp`（`Streamable HTTP` MCP，Bearer Token 鉴权）
* **CLI 同名能力**：`heard <subcommand> --json`

---

## 一、记忆与统计中心工具（`apps/server`）

| 工具名 | 用途 | 关键输入参数 | 核心返回字段 |
|---|---|---|---|
| `search_memories` | **全文（FTS5）+ 语义（内存余弦）混合检索** | `query`, `from?`, `to?`, `source_type?`, `source_app?`, `speaker?`, `limit?` (默认 10) | 命中的片段列表：含 `session_id`、标题、日期、来源、会议软件、`start_ms` / `end_ms`、说话人、原话片段、相关度分 |
| `list_sessions` | 按时间、来源、会议软件、标签筛选历史会话列表 | `from?`, `to?`, `source_type?`, `source_app?`, `tag?`, `limit?`, `cursor?` | 会话摘要列表（不含全量逐字稿，省 Token） |
| `get_session_overview` | 读取单场会议的纪要、结论、待办、参会人与发言统计 | `session_id` | 标题、起止时间、来源、摘要、关键结论、Action Items、说话人列表与各自发言时长/占比、逐字稿总页数 |
| `get_transcript_page` | 按页（每页约 200~500 字）精确拉取带说话人与时间戳的逐字稿 | `session_id`, `page?` 或 `from_ms?`, `page_size?` | 逐字稿条目数组（`speaker`, `start_ms`, `end_ms`, `text`）及下一页游标 |
| `get_voice_stats` | 读取结构化统计看板数据 | `period` (`day`/`week`/`month`/`custom`), `from?`, `to?` | 总时长、场次、各渠道/软件占比、本人发言总时长与占比、互动轮次、高频主题、待办新增与完成情况 |
| `ingest_audio` | 供外部脚本/自动化提交新音频文件进入处理队列（幂等防重） | `file_path` 或上传流 + `meta`（遵循 `ingest-meta.schema.json`） | `job_id`, `session_id`, `deduplicated` (bool), `status` |
| `get_job_status` | 轮询音频转写、切片、纪要生成进度 | `job_id` | `status` (`queued`/`processing`/`done`/`failed`), `stage`, `error?`, `session_id?` |
| `propose_edit` | Agent 建议修改会议标题、纪要、待办或补全说话人真实姓名（**绝不直接篡改原始逐字稿**） | `session_id`, `edit_type` (`rename_speaker`/`update_summary`/`update_title`/`update_todos`), `payload`, `reason` | `draft_id`, `diff_preview`, `status: "pending_review"` |

---

## 二、本机控录能力（`apps/recorder` 本地暴露，不混入云端中心）

> **实现状态**：已通过 `heard-recorder` CLI + 本机控制面（macOS Unix Socket / Windows Named Pipe，支持 `status`、`start`、`stop`、`config get/set`、`blacklist get/set/add/remove`、`outbox list/flush`）提供同等控录能力，且 [apps/desktop](../apps/desktop/README.md) 单进程内嵌运行时同样暴露该控制面；是否再封装为本机 MCP 工具按需决定。

| 工具名 | 用途 | 关键输入参数 |
|---|---|---|
| `recorder_status` | 查询本机内录器运行状态、当前是否录制中、活跃会议软件、待上传队列长度 | 无 |
| `recorder_start` | 手动开始录制（带可选标题或标签） | `title_hint?`, `tags?` |
| `recorder_stop` | 手动停止录制并封存上传 | 无 |
| `recorder_blacklist_get` / `recorder_blacklist_set` | 查看或调整被排除录制的娱乐进程黑名单（如音乐/视频播放器） | `apps?` |
