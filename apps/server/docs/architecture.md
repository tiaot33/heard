# apps/server 组件架构文档

本文描述 `apps/server` 的系统边界、模块分解、核心数据流、数据模型、任务状态机与关键架构决策，面向系统维护者、架构评审者与二次开发者。部署操作与参数清单见 [使用与部署操作指南](usage.md) 与 [配置与接口参考](configuration.md)。

---

## 1. 利益相关方与核心关注点

| 利益相关方 | 核心关注点 | 对应视图 |
|---|---|---|
| **个人自托管部署者** | 能否在 1C1G / 2C2G 低配 VPS 上稳定常驻、不 OOM、不维护额外数据库？ | 第 2 节、第 7 节、第 8 节 |
| **终端使用者（人工审阅与 AI 使用）** | 电脑双轨与录音豆同时录同一场会时如何避免重复？原始逐字稿会不会被 AI 改坏？ | 第 4 节、第 5 节、第 7 节 |
| **后端与跨组件维护者** | 采集端、`local-infer`、ONNX Helper 与 `apps/server` 之间如何解耦？内部包依赖方向是什么？ | 第 2 节、第 3 节、第 6 节 |
| **安全与数据可靠性关注者** | 密钥与原声文件如何防护？进程崩溃或外部 API 故障时任务如何不丢不重？ | 第 5 节、第 6 节、第 7 节 |

---

## 2. 系统上下文与边界

`apps/server` 是纯后端启停进程，自身不承担桌面录音采集，也不在 Go 进程内运行重型神经网络推理。

```mermaid
flowchart LR
    subgraph Sources["音频采集与外部来源"]
        Desktop["apps/recorder & apps/desktop (Rust)\n电脑双轨采集端"]
        DropBox["同步目录 inbox/\n(本地 / plaud / anker)"]
        Devices["外部硬件云端\nPlaud V2 / 安克飞书妙记"]
    end

    Server["apps/server (Go 静态二进制)\n收件箱 · 异步流水线 · 去重与声纹调度\nSQLite 记忆库 · MCP · 离线 Web 管理台"]

    subgraph Compute["按需调用的外部/伴生算力"]
        CloudAPI["云端 API\nASR / Embedding / LLM"]
        LocalInfer["apps/local-infer (可选, Python MLX)\n本地 ASR + 场内说话人分离"]
        Helper["同机伴生工具\nffmpeg / Silero VAD / heard-onnx-helper"]
    end

    subgraph Consumers["消费端"]
        Human["个人用户浏览器\nWeb 管理台"]
        AIAgent["外部 AI 客户端\nMCP + SKILL.md"]
    end

    Desktop -->|"HTTPS multipart\nPOST /api/v1/ingest/upload"| Server
    DropBox -->|"文件轮询 + 容器时间探测"| Server
    Server -->|"HTTPS / lark-cli 增量拉取"| Devices

    Server -->|"HTTPS (OpenAI SDK / Gemini SDK / Seed-ASR / Deepgram)"| CloudAPI
    Server -.->|"可选 HTTP (OpenAI 兼容 diarized_json)"| LocalInfer
    Server -->|"单线程短命子进程 / 回环 HTTP"| Helper

    Human -->|"HTTPS (Bearer + Audio Cookie)"| Server
    AIAgent -->|"Streamable HTTP MCP\nPOST /mcp (Bearer)"| Server
```

**图 1：`apps/server` 系统上下文图（系统边界与外部交互协议）**

### 明确边界约定

- **不内置采集端能力**：所有来源统一汇聚为 `ingest.Meta` 契约，服务端不关心录音发生在 macOS、Windows 还是离线录音豆。
- **离线嵌入式 Web 管理台（`apps/server/web/` → `internal/web/dist/`）**：前端工程使用 React 19 + Vite 8 + Tailwind CSS v4 + `@ui-sdk/react`（含 Agent Bridge / WebMCP），构建为纯静态离线产物并通过 `//go:embed dist/*` 编入单一 Go 二进制；运行时严格执行 `script-src 'self'; style-src 'self'` CSP，零外部 CDN 依赖，认证隔离页完全前置。
- **主动向外调用推理**：无论接云端 ASR 还是可选 `apps/local-infer`，均由 `apps/server` 的流水线 Worker 主动发起 HTTP 请求；`apps/local-infer` 不读写 `apps/server` 的数据库，也不维护跨场声纹底库。
- **跨场声纹归属 `apps/server` 自闭环**：即使未部署 `apps/local-infer`，服务端通过同机轻量的 `heard-onnx-helper` 即可独立完成跨场声纹识别与历史追认。

---

## 3. 内部模块分解与依赖关系

系统按单向分层组织，接入层共享同一个 `service.Service`，避免 HTTP、MCP 与 Web 管理台出现重复业务逻辑。

```mermaid
flowchart TB
    Main["cmd/heard\n进程装配与生命周期管理"]

    subgraph Edge["接入层"]
        HTTP["internal/httpapi\nREST API 与鉴权路由"]
        MCP["internal/mcp\nStreamable HTTP MCP (7 工具)"]
        Web["internal/web\n//go:embed dist/* 静态页与原声流\n(源码位于 apps/server/web/)"]
    end

    subgraph App["应用与任务调度层"]
        Svc["internal/service\n查询 / 审阅 / 说话人 / 运维用例"]
        Ingest["internal/ingest\n流式暂存 / 归档 / inbox 监听"]
        Pull["internal/pullsync\n游标调度与 Plaud / 安克适配器"]
        Pipe["internal/pipeline\n异步 Worker (slice / transcribe / voiceprint)"]
    end

    subgraph Core["领域算法、存储与外部适配层"]
        Search["internal/search\nFTS5 + 内存向量缓存与 RRF"]
        Stats["internal/stats\n发言时长与本人归口聚合"]
        Dedup["internal/dedup\n文本锚点 + Δt 去重算法"]
        VP["internal/voiceprint\n切片 / Extractor / 多原型匹配 / 读时聚类 / 追认"]
        Prov["internal/provider\nASR / 官方 OpenAI v3 & Gemini SDK 客户端与统一工厂"]
        DB["internal/db\nSQLite 双池 / Schema / 事务 DAO"]
        Cfg["internal/config\n四层配置与严格校验"]
    end

    Main --> Cfg & Edge & App & DB
    HTTP --> Ingest & Svc & Pull & MCP & Web
    MCP --> Svc
    Web --> Svc
    Pull --> Ingest & DB
    Svc --> Search & Stats & VP & DB
    Ingest --> DB
    Pipe --> Prov & Stats & Dedup & VP & DB
    Search --> Prov & DB
    DB --> Dedup
```

**图 2：`apps/server` 内部模块分解与依赖图（包级视角）**

---

## 4. 核心数据流视图

从音频进入收件箱到可被 AI 检索与跨场认人，数据依次流经入库分流、异步切分/转写、事务内去重折叠与异步跨场声纹识别四个阶段。

```mermaid
flowchart TD
    In["音频进入\nHTTP 上传 / inbox 监听 / pullsync 拉取"] --> Hash["1. 流式暂存、外部 WAV 自动转 Ogg Opus 与去重\n原件 sha256 幂等去重；archive_sha256 校验落盘\n单份写入 archive/YYYY/MM/{sha256}.{ext} (全库零 WAV 归档)"]

    Hash --> Route{"单轨长录音?\n(offline_bean / phone_memo / manual_import\n且时长 >= vad.min_duration)"}

    Route -->|"是"| Raw["写入 raw_recordings\n派发 slice 任务"]
    Raw --> Slice["2. 异步 slice 任务\nSilero VAD CLI (threads=1) 或回退 ffmpeg\n按 min_gap / max_episode_duration 切段\n记录 source_offset_ms 与 source_end_ms (零文件复制)"]
    Slice --> TransJob["为每个逻辑片段创建 sessions 与 transcribe 任务"]

    Route -->|"否 (含电脑双轨与常规单轨)"| TransJob

    TransJob --> ASR["3. 异步 transcribe 任务\n双轨: ffmpeg 拆单声道 Ogg Opus (纯静音左轨跳过 ASR)\n单轨/切片: <20m 单轨 Opus 0-ffmpeg 原件直发；长录音按 [source_offset_ms, source_end_ms] 截取单声道 Opus\n超窗转写产出 w0_*/w1_* 后触发 L2 跨窗声纹缝合；透传热词表"]
    ASR --> Corr["可选校对 / 音频精校\n纯文本: 稀疏校对写 corrected_text\n音频精校: 双 SDK 锚点驱动 ops (rewrite/split/drop)\n冻结不可变 raw_transcript_segments 底稿"]
    Corr --> Post["4. 终结阶段 (全部主切片完成后)\n摘要前 5s 只读声纹预匹配 -> 语义切块 (300~500 字) + Embedding\n统计聚合 -> 短片段轻量摘要 或 LLM 摘要与草稿"]
    Post --> DedupTx["5. 写事务内跨设备去重\n±5m 宽窗口混合词元锚点投票估计 Δt\n时间单调覆盖 + 窗外对话保护 + 左右轨竞争归属\n完全覆盖则标记 duplicate_of_session_id 无损折叠"]

    DedupTx --> VPCheck{"声纹已启用\n(auto/cli/http) 且非 media_or_noise?"}
    VPCheck -->|"否"| Done["完成: 可供 MCP / Web 检索与审阅"]
    VPCheck -->|"是"| VPJob["6. 异步 voiceprint 任务 (不阻塞转写)\nL1 洁净切片 + 子窗离群过滤 -> ONNX Helper 提向量\n双轨左轨 & 跨设备强对齐自动冷启动 [我]\nL3 同设备加权 Top-3 匹配 + 均衡淘汰 + 历史追认；L4 读时聚类与名字聚合推荐"]
    VPJob --> Done
```

**图 3：音频入库、处理流水线、跨设备去重与声纹识别数据流**

### 关键流转规则说明

1. **全链路统一 Opus 与长录音零磁盘复制**：外部通道（HTTP / `inbox/` / Web / `pullsync`）导入的 `.wav` 会在入库归档前自动转码为紧凑 Ogg Opus（`.ogg`，24 kbps 单声道 / 48 kbps 双声道）落盘，数据库以原件 `sha256` 幂等去重、以 `archive_sha256` 校验归档文件完整性，实现全库零 WAV 归档与零 WAV 网络转写传输。8~24 小时全天单轨录音只保留一份 `archive/` 原件，`slice` 任务仅为每个切出的 `sessions` 记录 `source_offset_ms` 与 `source_end_ms`；送 ASR 前按单一连续区间 `[source_offset_ms, source_end_ms]` 精确截出单声道 Ogg Opus（`< 20m` 单轨 Opus 直接原件送检，0 次 `ffmpeg`），双轨拆轨则检测左轨 `[我]` 音量，纯静音左轨直接跳过 ASR。
2. **多切片会话聚合**：同一场电脑内录产生的多个切片通过 `session_client_id` 聚合到同一条 `sessions` 记录；单个切片转写完成后仅标记 `asr_done=1`，待该会话全部主切片均完成（`AllPrimaryDone`）后统一执行切块、向量化、统计、摘要与去重。
3. **转写后去重与双向收敛**：`db.ReconcileSessionDuplicatesTx` 在会话完成、删除或变更 `kind` 的同一个 SQLite 写事务内执行。若外部录音包含双轨时间窗外的独立对话，或存在未被双轨覆盖的实质文本，则保持独立会话不被折叠；若主双轨会话后续被删除或标记为杂音，则自动重新评估并解绑。
4. **四层自闭环声纹识别与防污染护栏**（详细算法与数据契约见 [`docs/local-infer-architecture.md`](../../../docs/local-infer-architecture.md)）：
   - **L1 洁净切片与离群过滤**：按声道隔离去重叠、`150 ms` 内缩并优先贴齐词边界，凑齐 `15~30s` 切片；Helper 侧 Silero VAD 净化后对 `> 12s` 语音切 3~5 子窗剔除离群窗并检查一致性；
   - **L2 同场跨 ASR 窗口缝合**：超窗转写产出 `w0_spk_0` / `w1_spk_0` 后，在落库前以「种子 + 动态质心双门槛（默认 `0.72`）、同窗互斥、一对一贪心」尽力归并同一说话人，失败或超时静默降级不阻塞主转写；
   - **L3 摘要前 5s 预匹配与防污染多原型匹配**：摘要前用 `5s` 只读超时快速将高置信真名注入纪要上下文；异步入库仅允许人工确认、双轨左轨 `[我]` 或跨设备强文本对齐 `[我]` 写 `verified = 1`，采用同设备加权 Top-3 打分与按 `source_type` 均衡淘汰（默认上限 20 条）；删除/撤销样本写入 `voiceprint_revocations` 防回流，会话尝试记入 `voiceprint_attempts` 支撑回填去重与单轨 `self_participated` 保守防误折；
   - **L4 未命名读时聚类与跨场语义推荐**：`GET /api/v1/voiceprint/clusters` 在内存对未命名样本做双门槛、同场互斥的确定性聚簇（不落新表），并纯 SQL 聚合各场次已有 LLM `rename_speaker` 草稿输出跨场名字推荐，供前端试听一键认领并触发历史追认。

---

## 5. SQLite 数据模型与混合检索

### 5.1 核心表分组

| 分组 | 核心表 | 职责 |
|---|---|---|
| **音频与会话主干** | `raw_recordings`、`sessions`、`audio_assets` | 原始长录音档案、逻辑会话（含 `kind`、摘要、统计 JSON、`duplicate_of_session_id`、`dedup_dismissed`）及关联物理音频资产 |
| **逐字稿与检索索引** | `raw_transcript_segments`、`transcript_segments`、`transcript_segments_fts`（FTS5 `trigram`）、`semantic_chunks`、`search_index_state` | 写一次不可变的原始 ASR 底稿表、支持精校拆分/换人/手动编辑溯源（`source_raw_id`/`refinement_kind`/`manual_edited`）的活跃层、自动同步全文索引、语义切片与 float32 向量 BLOB、缓存递增版本号 |
| **说话人与声纹底库** | `speakers`、`session_speakers`、`speaker_embeddings`、`voiceprint_revocations`、`voiceprint_attempts` | 全局说话人（部分唯一索引确保仅一个 `is_self = 1` 规范本人）、会话级归属与置信度、多原型声纹向量（`session_id` 可空防删会话毁底库，按 `model_id` 隔离并按设备均衡淘汰）、已撤销样本黑名单、会话级模型提取尝试状态（回填去重与单轨 `self_participated` 防误折） |
| **审阅与热词** | `edit_drafts`、`hotwords` | AI/流水线/声纹提议的待审草稿（`rename_speaker`/`update_summary`/`update_title`）与个人 ASR 热词表 |
| **任务与拉取同步** | `jobs`、`pull_sync_cursors`、`pull_sync_items` | 持久化异步任务队列（`slice`/`transcribe`/`voiceprint`）、带 CAS `version` 的增量拉取游标与外部 ID 去重记录 |

### 5.2 混合检索机制（`internal/search`）

单次检索在同一个 SQLite 只读快照事务内完成，确保结果列表与 `hidden_noise_count` / `hidden_duplicate_count` 严格一致：

1. **词法召回**：查询 FTS5 `transcript_segments_fts`（按视图消费有效校对稿），先按时间窗、`kind`、来源、说话人（`speaker="我"` / `"[我]"` 统一匹配双轨与单轨已确认本人）过滤。
2. **语义召回**：若配置了 `embedding` 且库中存在向量，检查 `search_index_state` 版本号按需刷新进程内 `vectorIndex`（最多缓存 4 个 `(model, dim)` slab）。先用内存中的 **int8 量化向量**做快速粗排，再对候选集做精确 float32 余弦相似度重排。
3. **融合排序**：采用 **RRF（Reciprocal Rank Fusion，`k = 60`）** 合并词法与语义命中，按去重会话返回结果。

---

## 6. 异步任务状态机与容错设计

后台 Worker 统一消费 `jobs` 表中的三类任务：`slice`、`transcribe`、`voiceprint`。

```mermaid
stateDiagram-v2
    [*] --> queued : 入库 / slice 产出 / backfill 入队
    queued --> processing : ClaimNextJob 签发 lease_token 与 lease_until
    processing --> processing : 心跳协程每 lease_ttl/3 续期并推进 stage
    processing --> queued : 优雅停机释放租约 或 租约过期被重新认领
    processing --> queued : 可重试错误且 attempts < max_attempts (指数退避 5s -> 5m)
    processing --> done : 事务原子落库完成 (done / done_empty / skipped_* / superseded / stale_*)
    processing --> failed : 永久错误 或 attempts 耗尽
    failed --> queued : 人工触发 POST /api/v1/jobs/{id}/retry
    done --> [*]
```

**图 4：`jobs` 异步任务生命周期状态机**

### 关键容错保障

- **租约隔离防脑裂**：每次认领任务生成随机 `lease_token`，后台心跳协程每 `lease_ttl/3` 续期一次；若发生租约丢失（`db.ErrLeaseLost`），立即通过 `context.WithCancelCause` 中止当前任务并放弃提交。
- **阶段检查点避免重复扣费**：`transcribe` 任务在 ASR 完成后立即将逐字稿落库并置 `asr_done = 1`；若后续校对、向量化或摘要阶段因网络故障重试，直接从已落库的逐字稿继续，不再重复调用付费 ASR。
- **部分唯一索引防重复声纹任务**：数据库索引 `idx_jobs_active_voiceprint_session` 保证同一会话同时最多只有一个处于 `queued` 或 `processing` 状态的 `voiceprint` 任务。
- **优雅停机与崩溃恢复**：收到 `SIGINT`/`SIGTERM` 时，未完成任务调用 `ReleaseJobOnShutdown` 归还队列；启动时自动清理已退出 PID 遗留的 `.tmp` 上传暂存文件。

---

## 7. 关键架构决策与权衡

### 决策 1：采用纯 Go `modernc.org/sqlite` 单文件方案，零外部中间件

- **回应关注点**：1C1G / 2C2G 低配 VPS 极简部署与跨平台静态编译。
- **约束与假设**：个人语音记忆年产量级约 3~5 万语义切片，单机单用户读写并发低。
- **备选方案与取舍**：
  - *PostgreSQL + pgvector / Qdrant + Redis*：运维重、内存开销远超 1G VPS 预算；
  - *CGO SQLite（`mattn/go-sqlite3`）*：交叉编译复杂，破坏静态单二进制交付体验；
  - *最终选择*：纯 Go SQLite + WAL + FTS5 + 内存量化粗排/精排余弦检索，代价是单写入连接串行写事务，但在个人场景下完全够用。

### 决策 2：跨场声纹走同机短命 ONNX Helper / Sidecar，不引入 CGO，也不耦合进 `apps/local-infer`

- **回应关注点**：保持 Go 静态编译、低配 VPS 空闲内存可控，且用户不部署本地重算力节点时也能完整识别跨场说话人。
- **备选方案与取舍**：
  - *在 Go 内通过 CGO 链接 ONNX Runtime*：失去 `CGO_ENABLED=0` 静态编译能力，且常驻内存难回收；
  - *放到 `apps/local-infer`*：强绑定重算力机器，纯云端 API 用户无法使用跨场认人；
  - *最终选择*：`voiceprint.mode: "auto"` 按环境自动启用，走 `heard-onnx-helper`（`cli` 模式按需拉起短命子进程算完即退，线程数由 `onnx.threads` 控制默认 `1`；可选 `http` 模式支持外部 Sidecar 免冷启动），并在统一 [Dockerfile](../Dockerfile)（`debian:bookworm-slim`）中内置 `heard-onnx-helper` 与经 SHA256 校验的 Silero VAD / WeSpeaker 模型，开箱即用。

### 决策 3：原始 ASR 逐字稿不可变（`raw_transcript_segments`），活跃层支持音频精校 `ops`、人工兜底与一键还原

- **回应关注点**：既要允许带原声的多模态音频精校与人工纠偏纠正整句听糊、多人粘连与错标说话人，又要保证原始 ASR 证据链永不被破坏，且绝不污染 MCP 响应体积。
- **备选方案与取舍**：
  - *允许 MCP 直接修改会话标题/摘要/逐字稿，或在活跃表就地覆盖*：一旦精校或手改出错无法无损回退；
  - *最终选择*：
    1. **双层存储与幂等基线**：ASR 最终定稿后将原始逐字稿冻结写入不可变 `raw_transcript_segments`（历史会话首次变更前惰性快照）；活跃层 `transcript_segments` 通过 `source_raw_id`、`refinement_kind` 与正交列 `manual_edited` 溯源，支持 Web 端 `POST /api/v1/sessions/{id}/transcript/restore-raw` 一键无损还原；重跑 `rerun_correct` 始终以不可变底稿为基线覆盖（不做三路合并，存在手动修改时 Web 端弹覆盖确认）。
    2. **音频精校 `ops` 与双官方 SDK**：云端 LLM / 音频精校 / Embedding 统一经 `provider` 抽象对接官方 `github.com/openai/openai-go/v3`（`openai_compat`）与 `google.golang.org/genai`（`gemini` AI Studio），纯文本盲改保留原有稀疏护栏；音频精校走公共 `ops` 协议（`rewrite`/`split`/`drop`），复用 `transcriptsplit.SplitSegmentTimestamps`（优先 `words_json` 词级对齐，无对齐或已手改文本回退有效字数比例切分）与物理声道硬边界（双轨左轨 `[我]` 禁改人/拆句，右轨与单轨禁字面 `[我]`）。
    3. **人工单句兜底与并发声纹自愈**：Web 控制台提供 `PATCH /api/v1/sessions/{id}/transcript/{seq}`（可选改字/改说话人，支持 `"__new__"` 分配规范 `spk_N`）与 `POST /api/v1/sessions/{id}/transcript/{seq}/split`（固定 2 段预切分契约，不传 UTF-16 `cursor_offset`）；结构性变动同事务重算统计、`session_speakers`、`self_participated`、FTS5、`semantic_chunks`（增量重算变动块向量），并通过 `ResetSessionVoiceprintAfterStructuralChangeTx` + `CancelJobLeases` 中止在途旧声纹、保护 `verified = 1` 底库样本并重提 `voiceprint`；外部 AI 仍须通过 `propose_edit` 提交待审草稿，且 `include_raw_sources` / `raw_sources` 严格限定为 Web HTTP 内部查询选项，绝不暴露进 MCP `get_transcript_page` Schema 或响应体。

### 决策 4：双轨回声串轨去重 + 全场景转写后文本锚点无损折叠

- **回应关注点**：解决扬声器外放开会时左轨重复记录远端发言污染逐字稿与 `SelfTalkRatio`，以及电脑双轨与录音豆、或多个外部录音豆（Plaud + 安克录音豆 / 手工导入）录下同一场对话时的重复堆积与时钟漂移问题。
- **备选方案与取舍**：
  - *入库时按时间戳重叠直接丢弃外部音频*：一旦设备时间偏差超过几分钟，或双轨漏录远端声音，会造成不可逆丢稿；
  - *最终选择*：
    1. **双轨场内回声去重**：复用 `internal/dedup` 词元对齐引擎，在双轨合并阶段将左轨 `[我]` 与右轨 `spk_X` 在声学滞后窗口内比对，自动滤除左轨中的外放回声台词（保留真实重叠发言，绝不改动归档原音频），并在 `sessions` 持久化 `echo_detected` / `echo_segments_removed` / `echo_bleed_ratio` 供 Web 与桌面端提示佩戴耳机；
    2. **双轨与非双轨跨源无损折叠**：优先以电脑双轨为主会话；对于无双轨覆盖的多个非双轨会话，按有效逐字稿完整度、时长、说话人数与 ID 确定性择优为主会话并扁平无损折叠（无链式/环路，支持随时展开或永久 `undeduplicate`）。

### 决策 5：小盘音频可控瘦身（`audio_pruned = 1`）与 SQLite `VACUUM INTO` 在线热备份

- **回应关注点**：面向 20~40 GB 低配 VPS 的长期磁盘压力与单文件 SQLite 持久化备份需求。
- **取舍**：
  - 仅允许对 `media_or_noise` 与 `folded_duplicate` 执行手动或超期自动瘦身，且通过写锁复核确认物理 `.ogg` 文件不再被任何正常会话或活跃长录音任务引用后才删盘，清理后标记 `audio_pruned = 1`（原声接口返回 `410 Gone`，元数据/逐字稿/语义检索完整保留，并标记对应 `pull_sync_items` 防止重复拉回）；
  - SQLite 热备份使用独立连接执行 `VACUUM INTO`（WAL 模式下零停服、不阻塞并发读连接池），落盘临时文件后强设 `0600` 权限、执行 `PRAGMA integrity_check` 校验通过再原子重命名，并支持 N 份滚动清理。

### 决策 6：`heard` 定位为纯服务端启停进程，统一通过 HTTP / MCP 暴露能力

- **回应关注点**：避免在 CLI、Web、MCP 三处维护重复的查询与鉴权逻辑。
- **取舍**：服务端不提供本地查询 CLI 或 `stdio` MCP，所有人工操作收敛到内置 Web 管理台与 REST API，所有 AI 交互收敛到 `POST /mcp`。

---

## 8. 低配 VPS 资源与性能特征

- **内存预算**：Docker 编排默认限制 `mem_limit: 512m` 且预设 `GOMEMLIMIT=400MiB`；`pipeline.workers` 默认 `1`，外部 Silero VAD 与 ONNX Helper 均强制 `--threads 1`（`OMP_NUM_THREADS=1`、`ORT_INTRA_OP_NUM_THREADS=1`、`ORT_INTER_OP_NUM_THREADS=1`）。
- **已验证基准数据**（引用自项目基准测试，见 [整仓架构文档](../../../docs/architecture.md)）：
  - 服务空载常驻 RSS 约 `19.36 MB`；
  - 50,000 条 512 维 float32 向量基准集下，进程内 int8 粗排 + float32 精排检索 p95 延迟 `5.58 ms`，峰值 RSS `85.05 MB`。
- **磁盘特征**：原始音频按 SHA-256 单份落盘；长录音 VAD 切分不产生重复音频文件；SQLite WAL 文件在稳定运行时由 checkpoint 自动回收。

---

## 9. 已知限制与待补测项

- **待补实机/真账号验证**：Windows 真机电脑采集端联动、绑定硬件设备后的 Plaud V2 真实账号增量拉取与令牌刷新周期。
- **声纹阈值依赖个人标定**：不同麦克风与录音豆的跨设备余弦分布差异较大，内置默认阈值（`0.72` / `0.55` / `0.08`）仅作起点，需用真实样本通过 `calibrate.py` 标定。
- **单机单实例假设**：内存 `AudioSessionStore`、`vectorIndex` 与 `pullsync` 调度锁位于单进程内存中，不支持多副本水平扩展。
- **归档静态加密暂缓**：当前 `archive/` 目录直接存储原始音频文件，依赖宿主机磁盘加密与目录权限保护。
