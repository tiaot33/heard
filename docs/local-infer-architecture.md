# 本地算力推理端（`apps/local-infer`）架构设计（首期：声纹识别与云端 API 评估）

> **定位**：为 `heard` 预留一套**完全可选、零侵入、可随时拔插**的本地算力推理组件 `apps/local-infer`（首期承载跨场声纹特征提取，未来可平滑扩展其他轻量音频推理能力）。它既支持在个人 Mac 或独立容器里自托管运行，也能在 `apps/server` 侧无缝切换为云端声纹识别 API，同时**不破坏 `apps/server` 纯 Go 单体静态二进制、零 CGO、可在 1C1G / 2C2G VPS 常驻的核心边界**。

---

## 1. 这份文档回答哪些问题

在正式动手实现前，本文主要回答以下 5 个评估与架构问题：

1. **选型评估**：云端声纹 API vs 自建 `apps/local-infer`，各自在准确率、成本、隐私、跨设备适配和运维上怎么选？
2. **模块边界**：声纹链路里哪些事归 `apps/server`（Go），哪些事归 `apps/local-infer`？本地推理端离线或电脑合盖休眠会影响正常录音、转写和检索吗？
3. **跨网通信**：`apps/server` 跑在公网低配 VPS、`apps/local-infer` 跑在家里 NAT 后的 Mac，不需要公网 IP 和内网穿透怎么协作？
4. **数据与防污染**：声纹向量怎么存在单文件 SQLite 里？如何避免换模型作废、跨麦克风漂移（AirPods vs 录音豆）以及一次误判污染整个声纹库？
5. **接口契约**：`server` 与 `local-infer` 之间传什么音频、什么 JSON、怎么鉴权、怎么处理超时与重试？

---

## 2. 评估对比：云端声纹 API vs 本地算力推理端（`apps/local-infer`）

在 `heard` 中，**单场内的说话人分离**（把同一场会分出 `spk_0 / spk_1`）依然交给云端 ASR 自带的 Diarization；这里评估的只是**跨场声纹识别**（认出“今天单轨录音里的 `spk_0` 就是上次的 `[我]` 或张三”）。

| 评估维度 | 方案 A：云端声纹识别 API（讯飞 / 阿里 / 腾讯等） | 方案 B：本地算力推理端 `apps/local-infer`（ONNX / `sherpa-onnx`） |
|---|---|---|
| **部署与运维** | 最省事，零额外进程，`apps/server` 直接发 HTTP 请求 | 需多跑一个轻量进程（可跑在个人 Mac 后台，或 2C4G 机器的 sidecar 容器） |
| **VPS 资源占用** | 几乎为零 | 几乎为零（推理不在 1C1G VPS 主进程里；`local-infer` 自身内存约 150~300 MB，纯 CPU 可跑） |
| **持续费用** | 按次/按时长计费（且部分云服务声纹库需按底库容量或套餐付费） | **边际成本为零**（本地 CPU 免费算，Apple Silicon 速度可达 10x~30x 实时） |
| **隐私与合规** | 音频片段与个人声纹特征需上传至第三方云厂商托管 | 声纹向量（192/256 维浮点数）**完全留在自有 SQLite**，原始音频不出私有环境 |
| **向量可迁移性** | **弱**：多数国内云声纹 API 只托管黑盒声纹库（注册 + 1:N 检索），**不返回原始声纹向量**，换厂商需全量重新注册 | **强**：`local-infer` 返回标准 L2 归一化向量，`server` 自主管理底库、阈值、多原型匹配与历史回溯 |
| **中文与跨信道效果** | 商用模型针对电话/近场优化成熟，但难以自调多原型策略 | 开源 `3D-Speaker`（CAM++ / ERes2Net）与 `WeSpeaker` 中文开源 SOTA，支持针对 AirPods / 手机 / 录音豆做多原型匹配 |
| **开源许可证** | 商用 API 条款 | `sherpa-onnx` / `3D-Speaker` / `WeSpeaker` 均为 **Apache-2.0**，`ONNX Runtime` / `Silero VAD` 为 **MIT** |

### 评估结论
* **不提前二选一锁死**：`apps/server` 把“声纹识别结果消费（阈值判断、与 LLM 交叉印证、生成 `propose_edit` 草稿、写入 `session_speakers`）”统一收口在 Go 内部，只把“提取向量 / 比对候选人”做成可插拔后端。
* **推荐演进路径**：
  1. **MVP 阶段**：关闭声纹模块（电脑双轨左声道天生是 `[我]`，右声道云端分离 + LLM 推断姓名已覆盖 80% 场景）。
  2. **开始重度使用单轨录音（录音豆 / iPhone 备忘录）时**：优先启用 **`apps/local-infer`（Pull 模式跑在个人 Mac 上）**——零额外云费用、向量完全自有、不挑 VPS 配置；若后期希望彻底免维护，再切到云端声纹 Provider，上层业务与数据库表零改动。

---

## 3. 系统上下文与职责边界

设计核心原则：**`server` 有状态、`local-infer` 完全无状态**。`apps/local-infer` 不碰数据库、不记人名、不知道会议历史，只是一台纯数学推理节点：**给一段干净语音，吐回一个 L2 归一化声纹向量**。

```mermaid
flowchart LR
    subgraph Server["apps/server (Go 单体二进制, 低配 VPS)"]
        Pipeline["转写与纪要流水线\n(不被声纹阻塞)"]
        Slicer["代表语音切片器\n(ffmpeg 拆 16kHz 单声道 WAV)"]
        Queue["声纹任务队列\n(SQLite voiceprint_jobs)"]
        Matcher["声纹匹配与决策引擎\n(Go 内存余弦 + 三区间阈值)"]
        Draft["草稿与绑定管理\n(session_speakers / propose_edit)"]
        DB[("单文件 SQLite (WAL)\n原始逐字稿不可变")]
    end

    subgraph LocalInfer["apps/local-infer (可选, 无状态本地推理端)"]
        Poller["任务拉取器\n(Outbound HTTPS Pull)"]
        VAD["Silero VAD\n去静音与无效帧"]
        ONNX["ONNX 推理引擎\n(sherpa-onnx + CAM++ / ERes2Net)"]
    end

    subgraph CloudVP["可选替代: 云端声纹 API"]
        Vendor["云端声纹注册与 1:N 检索"]
    end

    Pipeline -->|"1. ASR/分离完成后异步入队"| Queue
    Pipeline -->|"主流程直接完成纪要与检索"| DB
    Queue -->|"2. 按需切片"| Slicer
    Poller -->|"3. HTTPS 租用任务并拉取短切片"| Queue
    Poller -->|"4. 送入推理"| VAD
    VAD --> ONNX
    ONNX -->|"5. 回传 L2 归一化向量 + 质量指标"| Matcher
    Queue -.->|"备选: 若配置云端 Provider"| Vendor
    Vendor -.->|"返回候选人分数"| Matcher
    Matcher -->|"6. 读取已确认声纹库"| DB
    Matcher -->|"7. 高置信建议 / 待审改名草稿"| Draft
    Draft --> DB
```

### 职责划分清单

| 归属 | 负责内容 | 明确不负责 |
|---|---|---|
| **`apps/server`（Go）** | 1. 在 ASR + Diarization 完成后挑选每个说话人的代表性干净语音段（去重叠、去过短句）并切片<br>2. 维护 `voiceprint_jobs` 异步队列与租约超时回收<br>3. 存储声纹向量、维护已确认声纹底库<br>4. Go 进程内余弦匹配、多原型打分、三区间阈值决策<br>5. 结合 LLM 上下文推断结果，输出最终映射或 `propose_edit` 草稿 | 不引入 CGO、不跑 ONNX/PyTorch 推理、不让声纹失败阻塞主流水线 |
| **`apps/local-infer`（Python / ONNX）** | 1. 定时或长轮询向 `server` 申请待处理推理任务（Pull 模式）<br>2. 对拉取的短音频做重采样、VAD 有效语音过滤与时长检查<br>3. 用 ONNX 模型提取固定维度的 L2 归一化声纹向量<br>4. 回传向量、模型 ID (`model_id`) 与质量指标（有效语音时长、信噪比估算） | 不保存本地数据库、不保存人名/底库、不直接修改会议数据、不开放公网入站端口 |

---

## 4. 核心工作流与交互视图

### 4.1 异步声纹补全主流程（不阻塞转写与检索）

```mermaid
sequenceDiagram
    participant P as Server 流水线
    participant Q as Server 队列与切片器
    participant L as apps/local-infer
    participant M as Server 匹配引擎
    participant U as 用户 / AI Agent

    P->>P: 完成云端 ASR + Diarization + Embedding + LLM 纪要
    Note over P: 此时会议已可检索、可读纪要，不等待声纹

    P->>Q: 为本场每个 raw_speaker 创建 voiceprint_job (pending)
    loop local-infer 在线时轮询
        L->>Q: POST /api/v1/infer/voiceprint/lease (Bearer Token)
        Q-->>L: 返回 job_id + 待提取的 clip 列表 (每说话人 15~30s 干净语音)
        L->>Q: GET /api/v1/infer/voiceprint/jobs/{id}/audio/{clip_id}
        Q-->>L: 16kHz 单声道 WAV / Opus 短切片 (约 80~640 KB)
        L->>L: Silero VAD 过滤 + ONNX 声纹模型推理 + L2 归一化
        L->>Q: POST /api/v1/infer/voiceprint/jobs/{id}/result
    end

    Q->>M: 触发 Go 内存余弦匹配 (限定同 model_id + verified 底库)
    M->>M: 结合本场 LLM 姓名推断做交叉校验
    alt 高置信匹配 (如单轨认出 [我] 且超过高阈值 + 足够间隔)
        M-->>U: 按策略自动预绑定或标为高置信待确认
    else 中置信匹配 (或声纹与 LLM 结论冲突)
        M-->>U: 写入 propose_edit (rename_speaker) 草稿，附相似度与试听片段
    else 低置信 (陌生人或语音过短/噪声过大)
        M->>M: 保留原 spk_X，将未确认向量归档供日后回溯匹配
    end
```

### 4.2 关键派生场景

1. **电脑双轨自动冷启动 `[我]` 的声纹（零手动录样）**
   * `channel_layout == "dual_me_remote"` 时，左声道物理上 100% 是 `[我]`。
   * `server` 自动挑选左声道中干净、无静音的 15~30 秒片段入队给 `local-infer` 提向量，拿回后直接以 `verified = 1, speaker_id = self` 入库。
   * 只要日常用电脑开过 2~3 次会，系统就已经自然攒出 `[我]` 的高质量声纹底库，后续导入 iPhone 备忘录或录音豆单轨录音时就能自动认出 `[我]`。
2. **事后追认与历史回溯（Retroactive Matching）**
   * 某位新同事在过去 3 场会里都是未命名的 `spk_1`，但 `server` 已经保存了这 3 场对应的未确认声纹向量。
   * 当用户在第 4 场会里通过 Web 管理台或 `propose_edit` 确认“这场 `spk_2` 是张三”后，`server` 把该向量标为 `verified = 1` 并立即在 Go 内存里扫一遍历史所有 `speaker_id IS NULL` 的同 `model_id` 向量——若命中过去 3 场里的 `spk_1`，自动批量生成待审改名草稿供用户一键确认。
3. **声纹与 LLM 上下文交叉印证**
   * 声纹擅长跨场认“音色”，LLM 擅长场内抓“称呼”（比如“老王你觉得这方案行不行”）。
   * 二者一致 → 置信度显著提升；二者冲突 → 绝不静默覆盖，明确在草稿里标出“声纹像张三(0.76)，但上下文称呼像李四”，交给用户一键裁决。

### 4.3 声纹任务状态机

```mermaid
stateDiagram-v2
    [*] --> pending: ASR/分离完成后入队
    pending --> skipped: 无有效语音段 (全部重叠或 < 1.5s)
    pending --> leased: local-infer 调用 lease 领取 (设 120s 租约)
    leased --> done: local-infer 提交有效向量并完成匹配
    leased --> pending: 租约到期未回报 (本机休眠/断网, attempt+1)
    leased --> failed: 超过最大重试次数或不可恢复格式错误
    failed --> pending: 人工/命令触发重试
```

---

## 5. 数据模型设计（单文件 SQLite 增量表）

全部存在现有 `apps/server` 单文件 SQLite（WAL 模式）中，不引入任何外部存储。核心遵循 **4 条数据不变量**：

1. **原始逐字稿不可变**：逐字稿表始终保留原始 `raw_speaker_label`（如 `me` / `spk_0` / `spk_1`），展示层通过联表 `session_speakers` 解析真实姓名；改名或撤销改名零风险。
2. **向量强绑定 `model_id`**：不同模型（如 `campplus-zh-en-v1` vs `wespeaker-resnet34-v1`）的向量空间不可混比，匹配查询强制 `WHERE model_id = ?`。日后升级模型时只需给历史切片重排队提取新向量，新旧和平过渡。
3. **防漂移规则（Verified-Only Pool）**：只有人工确认过（或电脑双轨左声道 `[我]`）的向量才允许置为 `verified = 1` 进入匹配底库。自动猜出的结果绝不反哺底库，杜绝“一次误认滚雪球”。
4. **跨设备多原型匹配（解决信道差异）**：同一个人用 AirPods HFP（16kHz 蓝牙窄/宽带）、MacBook 麦、iPhone 备忘录、线下录音豆录出的声音存在明显信道差异，若简单平均成一个质心会严重拉低相似度。因此每个人在库中保留多条代表性样本（按 `source_type` 分散保留上限，如每人最多保留 20 条高质量样本），匹配时取 **Top-K（如前 3 条）均值或按同 `source_type` 优先匹配**，而不是单质心一刀切。

```sql
-- 1. 说话人名录（Canonical People）
CREATE TABLE speakers (
    id            TEXT PRIMARY KEY,          -- 如 'spk_self' 或 ULID
    display_name  TEXT NOT NULL,             -- 显示姓名，如 '我' / '张三'
    is_self       INTEGER NOT NULL DEFAULT 0,-- 1 表示本人
    aliases_json  TEXT NOT NULL DEFAULT '[]',-- 别名/英文名，供 LLM 参考
    notes         TEXT NOT NULL DEFAULT '',
    created_at    TEXT NOT NULL,
    updated_at    TEXT NOT NULL
);

-- 2. 会话内说话人绑定表（不篡改原始逐字稿）
CREATE TABLE session_speakers (
    session_id         TEXT NOT NULL,
    raw_speaker_label  TEXT NOT NULL,        -- 'me' / 'spk_0' / 'spk_1'
    speaker_id         TEXT REFERENCES speakers(id),
    resolution_source  TEXT NOT NULL,        -- 'dual_track' | 'voiceprint' | 'llm' | 'hybrid' | 'manual'
    confidence         REAL,                 -- 0.0 ~ 1.0
    confirmed_at       TEXT,                 -- 非空表示人工确认或物理双轨确认
    PRIMARY KEY (session_id, raw_speaker_label)
);

-- 3. 声纹向量库（SQLite BLOB + Go 内存余弦比对）
CREATE TABLE speaker_embeddings (
    id                 TEXT PRIMARY KEY,
    speaker_id         TEXT REFERENCES speakers(id), -- 未确认归属时为 NULL
    session_id         TEXT NOT NULL,
    raw_speaker_label  TEXT NOT NULL,
    source_type        TEXT NOT NULL,        -- 复用 ingest-meta.schema.json 枚举
    model_id           TEXT NOT NULL,        -- 如 '3dspeaker-campplus-zh-en-onnx-v1'
    dim                INTEGER NOT NULL,     -- 如 192 或 512
    vector_blob        BLOB NOT NULL,        -- L2 归一化 float32 小端序字节块
    speech_ms          INTEGER NOT NULL,     -- 经过 VAD 后的有效语音毫秒数
    quality_score      REAL NOT NULL,        -- 0.0 ~ 1.0（综合时长与信噪比）
    verified           INTEGER NOT NULL DEFAULT 0, -- 仅 verified=1 参与底库匹配
    created_at         TEXT NOT NULL
);
CREATE INDEX idx_speaker_embeddings_match
    ON speaker_embeddings (model_id, verified, speaker_id);

-- 4. 声纹异步任务队列
CREATE TABLE voiceprint_jobs (
    id               TEXT PRIMARY KEY,
    session_id       TEXT NOT NULL,
    status           TEXT NOT NULL,          -- pending | leased | done | failed | skipped
    payload_json     TEXT NOT NULL,          -- 待提取说话人及其挑选的时间窗列表
    model_id_hint    TEXT NOT NULL DEFAULT '',
    node_id          TEXT,                   -- 领取任务的 local-infer 节点标识
    lease_expires_at TEXT,                   -- RFC 3339，超时自动回队
    attempts         INTEGER NOT NULL DEFAULT 0,
    last_error       TEXT,
    created_at       TEXT NOT NULL,
    updated_at       TEXT NOT NULL
);
CREATE INDEX idx_voiceprint_jobs_status
    ON voiceprint_jobs (status, lease_expires_at);
```

> **资源估算**：假设个人声纹库累积 50 位常联系人物 × 每人保留 20 条 192 维 float32 向量 = 1,000 条向量，总大小仅 **768 KB**；Go 内存全量扫描一遍余弦相似度耗时 **< 0.1 ms**，对低配 VPS 毫无压力。

---

## 6. 接口契约设计

### 6.1 代表性语音切片策略（`server` 侧在派单前完成）

发给 `local-infer` 的**不是**整场 1 小时原始录音（既浪费带宽又暴露多余上下文），而是 `server` 根据 Diarization 时间戳预先挑出的**代表性短切片**：

1. **剔除重叠段**：丢弃与其他说话人时间轴重叠的句子（混音会严重破坏声纹）。
2. **过滤过短句**：丢弃 `< 1500 ms` 的短应答（“嗯”“好的”“对”几乎无稳定声纹特征）。
3. **拼接/精选窗口**：为每个 `raw_speaker_label` 挑选质量最好、分布在不同时间段的 2~5 段干净语音，累计 **15~30 秒**（上限 45 秒），用 `ffmpeg` 裁剪并转为 **16 kHz / 单声道 / 16-bit PCM WAV**（或 32 kbps Opus 节省公网流量；30 秒 Opus 仅约 120 KB）。
4. **临时缓存自动清理**：切片放在 `server` 临时目录，任务 `done` 或超时后自动删除，不长期占用磁盘。

### 6.2 模式一（主推）：Pull 模式协议（HTTPS + 独立 `LOCAL_INFER_TOKEN`）

所有接口均走 `Authorization: Bearer <LOCAL_INFER_TOKEN>`（独立于用户/MCP Token，最小权限原则：只能读写推理任务队列和下载对应短切片，不能读逐字稿和历史记忆）。

#### 1) 租用任务：`POST /api/v1/infer/voiceprint/lease`
* **请求体**：
```json
{
  "node_id": "macbook-m3-home",
  "capabilities": ["voiceprint"],
  "model_id": "3dspeaker-campplus-zh-en-onnx-v1",
  "dim": 192,
  "accepted_codecs": ["wav", "ogg_opus"],
  "max_jobs": 2,
  "lease_seconds": 120
}
```
* **响应体（无任务时返回 `204 No Content`，有任务返回 `200 OK`）**：
```json
{
  "jobs": [
    {
      "job_id": "vpj_01J...",
      "session_id": "ses_01J...",
      "lease_expires_at": "2026-12-11T13:25:00Z",
      "clips": [
        {
          "clip_id": "spk_0",
          "raw_speaker_label": "spk_0",
          "codec": "wav",
          "sample_rate_hz": 16000,
          "duration_ms": 22400,
          "sha256": "e3b0c442...",
          "download_url": "/api/v1/infer/voiceprint/jobs/vpj_01J.../audio/spk_0"
        }
      ]
    }
  ]
}
```

#### 2) 下载切片：`GET /api/v1/infer/voiceprint/jobs/{job_id}/audio/{clip_id}`
* 返回原始音频二进制流（`Content-Type: audio/wav` 或 `audio/ogg`），要求验证该 `job_id` 当前仍归属于该 `node_id` 且租约未过期。

#### 3) 提交结果：`POST /api/v1/infer/voiceprint/jobs/{job_id}/result`
* **请求体**（支持幂等：同一 `job_id` 重复提交相同结果返回 `200 OK`）：
```json
{
  "node_id": "macbook-m3-home",
  "model_id": "3dspeaker-campplus-zh-en-onnx-v1",
  "dim": 192,
  "embeddings": [
    {
      "clip_id": "spk_0",
      "raw_speaker_label": "spk_0",
      "status": "ok",
      "vector_f32_b64": "<base64 encoded little-endian float32[192], L2 normalized>",
      "speech_ms": 18600,
      "quality_score": 0.86
    },
    {
      "clip_id": "spk_1",
      "raw_speaker_label": "spk_1",
      "status": "insufficient_speech",
      "speech_ms": 620,
      "quality_score": 0.12
    }
  ]
}
```
* `server` 收到后必须校验：`len(vector) == dim`、无 `NaN/Inf`、模长约等于 `1.0`（或由 `server` 再做一次 L2 归一化兜底）。

#### 4) 报告失败：`POST /api/v1/infer/voiceprint/jobs/{job_id}/fail`
* **请求体**：
```json
{
  "node_id": "macbook-m3-home",
  "retryable": true,
  "error": "audio decode failed: truncated stream"
}
```

### 6.3 模式二（可选）：Sync HTTP Provider 契约（本机 Sidecar / 云端封装）

当 `local-infer` 与 `server` 部署在同一台机器（如 Docker Compose）或接入云端声纹网关时，`server` 也可直接通过 Go 接口主动调用：

```go
// apps/server 内部统一抽象：同时兼容本地向量推理端与黑盒云端声纹 API
type SpeakerCandidate struct {
    SpeakerID string
    Score     float32 // 统一归一化到 [0, 1]
    MatchedBy string  // "voiceprint_vector" | "cloud_gallery"
}

type VoiceprintBackend interface {
    // 向量型后端（Sync Sidecar）直接返回向量；Pull 模式 local-infer 通过队列异步回写
    Extract(ctx context.Context, wav []byte) (EmbeddingResult, error)
}

type CloudVoiceprintGallery interface {
    // 黑盒云端声纹库型后端（不暴露原始向量时使用）
    Enroll(ctx context.Context, speakerID string, wav []byte) error
    Identify(ctx context.Context, wav []byte, topK int) ([]SpeakerCandidate, error)
}
```

> 无论底层走 **Pull 模式 `local-infer`**、**Sync Sidecar** 还是 **Cloud Gallery**，最终都汇入 `apps/server` 同一套**三区间阈值判断 + LLM 交叉印证 + `propose_edit` 草稿流**。

---

## 7. 匹配与阈值决策策略

余弦相似度阈值必须与具体 `model_id` 绑定（不同模型分值分布不同，以 `3D-Speaker CAM++` 经验初始值为例，实测后写入配置）：

| 区间 | 默认判定条件（示例，可配置） | 系统动作 |
|---|---|---|
| **高置信区间** | `best_score >= 0.72` 且 `best_score - second_score >= 0.08` 且 `speech_ms >= 3000` | • 若命中 `[我]`：可配置为直接写入 `session_speakers`（标记 `resolution_source='voiceprint'`，仍允许随时人工改回）<br>• 若命中他人且与 LLM 姓名推断无冲突：写入高置信待审草稿（或按用户开关自动预填） |
| **中置信区间** | `0.55 <= best_score < 0.72`（或高分但与次高分差值 `< 0.08`，或与 LLM 推断冲突） | 生成 `propose_edit` (`rename_speaker`) 待审草稿，列出 Top-3 候选人、各自相似度分、以及 5 秒试听入口，由用户在 Web 页或对话里一键确认 |
| **低置信区间** | `best_score < 0.55` 或 `speech_ms < 1500` | 保持 `spk_X`，不打扰用户；若 `speech_ms >= 3000` 则把向量以 `verified = 0` 落库，等待日后用户命名后触发回溯匹配 |

---

## 8. `apps/local-infer` 内部实现与开源选型

严格遵循全栈 **MIT / Apache-2.0 / BSD** 许可证红线，**坚决不引入 PyTorch 巨型运行时**：

| 组件 | 选型 | 许可证 | 作用与选型理由 |
|---|---|---|---|
| **推理运行时** | `sherpa-onnx` + `ONNX Runtime` | Apache-2.0 / MIT | 纯 C++ 内核 + 极薄 Python 封装，免 PyTorch（安装包仅 ~40 MB，运行时内存 ~150~300 MB），原生支持 macOS Apple Silicon / Linux x86_64 & arm64 / Windows |
| **VAD 静音过滤** | `Silero VAD` (ONNX) | MIT | 在提取声纹前精确剔除静音、键盘声与呼吸噪声，避免静音帧拉偏声纹向量 |
| **声纹模型（首选）** | `3D-Speaker` `CAM++` (`3dspeaker_speech_campplus_sv_zh-cn_16k-common.onnx`) 或 `zh_en` 跨语种版 | Apache-2.0 | 阿里达摩院开源中文声纹 SOTA，模型文件仅 ~28 MB，CPU 单核推理极快，中文及中英混说表现稳健 |
| **声纹模型（备选）** | `3D-Speaker ERes2NetV2` / `WeSpeaker ResNet34-LM` | Apache-2.0 | 模型稍大（~70 MB），在复杂噪声/远场录音豆场景下可作为高精度对照基准 |
| **进程壳层** | Python 3.11+（`httpx` + `sherpa-onnx` + `soundfile`）或 Rust（`ort`） | MIT / Apache-2.0 | 首选极薄 Python 实现（约 150~200 行代码，`uv` 一键运行或单个 ~200 MB Docker 镜像），迭代和换模型成本最低 |

### 单条切片推理流水线
1. 解码音频（支持 WAV / Ogg Opus）并统一重采样至 `16 kHz / mono / float32 [-1, 1]`。
2. 过 `Silero VAD`，拼接有效语音帧并计算 `speech_ms`。
3. 若 `speech_ms < 1500`，直接返回 `status: "insufficient_speech"`，不强行算向量。
4. 若 `speech_ms > 20000`，按能量/清晰度均匀抽样或分段算多个 6~10 秒子窗口向量后平均再 L2 归一化（比直接喂超长音频更稳、且内存有界）。
5. 输出 `float32` 归一化向量（Base64 编码）与估算 `quality_score`。

> **未来可扩展性**：由于协议按 `capabilities` 和任务类型路径（如 `/api/v1/infer/voiceprint/...`）划分，未来若需要在本地算力上跑其他音频推理（如本地 VAD 预处理、降噪或本地离线 ASR 备胎），只需在 `apps/local-infer` 中增加新的推理模块与对应端点，无需重起新项目。

---

## 9. 部署拓扑与优雅降级

### 三种部署拓扑

| 拓扑 | 适用人群 | 部署方式 | 优点 / 代价 |
|---|---|---|---|
| **拓扑 1：低配 VPS (`server`) + 家里 Mac (`local-infer`)**（推荐） | 已有 Apple Silicon Mac + 便宜 1C1G/2C2G VPS | `server` 跑在 VPS；Mac 上用 `launchd` 后台常驻 `local-infer`，轮询 VPS HTTPS 接口 | **零额外云成本、零公网入站端口、不挑 VPS 配置**；代价是 Mac 合盖离线期间只产出转写与纪要，待 Mac 唤醒后几秒内自动补齐声纹 |
| **拓扑 2：同机 Sidecar（2C4G VPS 或本机全套）** | 希望 7×24 小时秒级出声纹，不想依赖个人电脑在线 | Docker Compose 同时起 `server` 与 `local-infer`，走内网 HTTP 或 Pull | 全天候实时可用；代价是服务器至少需要 2C2G~2C4G 内存余量 |
| **拓扑 3：纯云端模式（不开 `local-infer`）** | 极简运维，完全不想管任何本地模型进程 | `apps/server` 配置 `voiceprint.mode = "disabled"` 或 `"cloud"` | 运维最简；启用云端声纹时需承担 API 费用与声纹托管权衡 |

### 故障与异常降级矩阵

| 异常情况 | 系统表现 |
|---|---|
| **`local-infer` 离线 / Mac 合盖 3 天** | 录音上传、云端转写、LLM 纪要、全文/语义检索、统计看板**100% 正常工作**；声纹任务留在 `pending`，`local-infer` 恢复上线后按 FIFO 自动追平 |
| **`local-infer` 推理中途崩溃 / 断网** | `lease_expires_at`（默认 120s）到期后 `server` 自动将任务回退为 `pending`，等待下次领取；超过 `max_attempts`（默认 3）后标为 `failed` 并告警，不死循环 |
| **新录音噪声极大 / 说话人只说了两句“嗯”** | VAD 判定 `speech_ms < 1500`，标记 `skipped` / `insufficient_speech`，不污染底库、不产生垃圾草稿 |
| **以后更换更强的声纹模型** | `local-infer` 上报新的 `model_id`；`server` 按 `model_id` 隔离匹配，并提供 CLI 命令 `heard voiceprint backfill --model <new_model_id>` 后台低优先级重算历史已确认样本 |

---

## 10. 关键架构决策记录（ADR 摘要）与待验证项

### 已定关键决策

| 决策 | 回应的关注点 | 备选方案及未选原因 |
|---|---|---|
| **优先 Pull（`local-infer` 主动拉任务）而非 Push（`server` 调 `local-infer`）** | 公网 VPS + 家庭 NAT 后 Mac 随时休眠场景的可用性与安全性 | Push 模式要求家庭 Mac 配置公网端口或维护 Tailscale/FRP 隧道，且 Mac 合盖时 `server` 需额外做复杂重试与退避 |
| **`server` 预切 15~30s 代表片段发给 `local-infer`，而非发整场录音** | 带宽消耗、本地推理内存上限与最小权限隐私 | 发 1 小时整场录音既浪费 VPS 出站流量，又让推理节点不必要地接触整场对话内容与 Diarization 编排 |
| **向量匹配与底库归 `server`（Go），推理归 `local-infer`** | 保持 `local-infer` 完全无状态、可随时重启/换机/多实例并发 | 把底库放进推理端会引入双数据库同步难题，破坏单文件 SQLite 极简备份特性 |
| **严格 `verified = 1` 才能进匹配库 + 永不篡改原始逐字稿** | 防止声纹误判滚雪球污染底库、保障原始会议记录可信度 | 自动把每次识别结果加入平均质心，只要误认一次就会导致后续连续误判且难以清理 |

### 动手实现前的 3 项实测验证（待评估）

在最终拍板“自建 `local-infer` vs 云端 API”以及写死默认阈值前，建议用你自己真实的 10~20 段音频（覆盖 **AirPods 电脑双轨左声道 + iPhone 语音备忘录 + 线下近/远场录音**）做一次 30 分钟的轻量压测：

1. **跨信道相似度标定**：用 `3D-Speaker CAM++` 对比“AirPods 录的 `[我]`”与“iPhone 备忘录录的 `[我]`”以及“其他说话人”的余弦分分布，确定实际 `T_high`、`T_low` 与 `margin`。
2. **模型选型实测**：对比 `CAM++`（快、28 MB）与 `ERes2NetV2`（精度更高、~70 MB）在嘈杂线下会议中的分离度与单核耗时。
3. **云端 API 对照**：若你手头已有阿里云 / 腾讯云 / 讯飞账号，可拿同一批 10 段音频同步跑一次云端声纹 1:N 识别，结合价格和隐私偏好做最终取舍。
