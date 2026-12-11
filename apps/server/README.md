# apps/server（Go 统一处理服务端 & AI 接入层）

> 待初始化 Go Module。核心定位：**单体静态二进制 + 纯云端 API + 单文件 SQLite，低配 VPS（1C1G / 2C2G）常驻。**

## 核心模块规划
1. **收件箱 (`ingest`)**：
   * `POST /api/v1/ingest/upload`（Bearer Token 鉴权 + SHA-256 哈希幂等去重 + `meta.json` 校验）
   * 本地/同步目录监听（`inbox/` 自动收件，兼容外部录音豆与手机备忘录）
2. **云端处理流水线 (`pipeline`)**：
   * 跨设备时间轴重合去重合并（电脑双轨为主轨、外部单轨为备份轨）
   * 左右声道拆分（可调系统 `ffmpeg`）→ 云端中文 ASR（带说话人分离）→ 按 300~500 字切块调云端 Embedding → 统计聚合 → 云端 LLM 生成纪要与说话人姓名待审草稿
3. **存储与混合检索 (`store`)**：
   * 单文件 SQLite（WAL + FTS5 中文全文检索 + 向量 BLOB）
   * Go 进程内内存余弦相似度检索（按时间/来源 SQL 预过滤）
4. **开放接入与极薄管理台 (`mcp` / `cli` / `web`)**：
   * MCP Server（本机 stdio + 云端 Streamable HTTP），工具契约见 [contracts/mcp-tools.md](../../contracts/mcp-tools.md)
   * `heard` CLI（`--json`）
   * `embed.FS` 极薄 Web 页面（统计看板、音频回听、草稿确认、手动导入）
