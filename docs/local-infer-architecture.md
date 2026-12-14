# 服务端自闭环声纹识别与可选本地推理端（`apps/local-infer`）架构设计

> **核心定位与落地现状**：
> * **跨场声纹识别归属 `apps/server` 自闭环（已落地，默认关闭 `voiceprint.enabled = false`）**：轻量的声纹向量提取、多原型底库存储、余弦匹配、规范本人（`is_self = 1`）单双轨统一归口、`#46` 跨设备 `[我]` 冷启动、LLM 交叉印证、历史追认、离线 Web 管理台 5 处升级、`apps/server/tools/onnx-helper`（含 `vad` / `embed` / `serve` 与阶段 0 标定脚本 `calibrate.py`）及 glibc 镜像 `apps/server/Dockerfile.onnx` 均已在 `apps/server` 完成实现（Go 主进程保持 `CGO_ENABLED=0` 零 CGO）。**即使完全不部署 `apps/local-infer`，单靠 `apps/server` + 云端 ASR 也能实现全功能 7×24 自闭环**（含录音豆单轨跨场认出 `[我]` 与常联系人物）。
> * **可选 `apps/local-infer` 专注重算力替代云端 ASR（规划中，暂未实现）**：作为完全可选的本地重算力推理节点，专门承接 **本地 ASR + 场内说话人分离（Diarization，统一输出带时间戳的文字与匿名 `spk_0 / spk_1`）**，通过标准 OpenAI 兼容转写协议（`diarized_json`）接入 `apps/server`，不碰数据库、不维护声纹底库。

---

## 1. 本文回答哪些关注点

面向架构维护者与实现开发者，本文重点回答以下 5 个问题：

1. **边界怎么划**：为什么把“跨场声纹识别”收回 `apps/server`，而把“本地 ASR + 场内说话人分离”留给 `apps/local-infer`？
2. **零 CGO 与低配部署怎么兼顾**：`apps/server` 如何在保持纯 Go 单二进制、低内存占用的前提下完成 ONNX 声纹向量提取？
3. **声纹数据怎么存、怎么防污染**：在单文件 SQLite 里如何应对跨设备信道差异（AirPods vs 录音豆）、换模型升级、单轨认出 `[我]` 的统计归口，以及如何与 `#46` 文本重合折叠和 PR `#41` 长录音逻辑切片联动？
4. **怎么和现有流程协同**：声纹结果如何与 LLM 姓名推断交叉印证，如何复用现有 `edit_drafts`（`rename_speaker`）审批流，以及如何在无服务端 CLI 的约束下完成运维？
5. **`apps/local-infer` 以后怎么接**：本地 ASR + 场内说话人分离对外暴露什么接口，才能让 `apps/server` 几乎零改动无缝切换？

---

## 2. 系统上下文与职责边界

### 2.1 双模式系统全景图

```mermaid
flowchart LR
    subgraph Sources["音频来源"]
        PC["电脑双轨（apps/recorder + apps/desktop）\n左=[我] / 右=远端"]
        Ext["单轨外部源\n安克/Plaud 录音豆 / 手机备忘录 / 手动上传"]
    end

    subgraph ASR["转写与场内分离层（可二选一，统一吐 spk_0 / spk_1）"]
        CloudASR["模式 A（默认自闭环）：云端 ASR\nOpenAI 兼容 / Deepgram（Diarize）"]
        LocalInfer["模式 B（可选外挂）：apps/local-infer\n本地 ASR + 场内说话人分离（Diarization）\n暴露兼容 /v1/audio/transcriptions (diarized_json)"]
    end

    subgraph Server["apps/server（Go 单体二进制 + 同机轻量 ONNX Helper）"]
        Pipe["1. 长录音 VAD 切分 + 转写 + 校对 + 摘要\n+ #46 跨设备文本重合折叠"]
        Slicer["2. 代表语音切片器\n按 source_offset_ms 裁剪 15~30s 干净 16kHz 片段"]
        Helper["3. 同机轻量 ONNX Helper（短命子进程 / Sidecar）\nSilero VAD 去静音 + 声纹模型提向量 + 子窗离群过滤"]
        Matcher["4. Go 内存多原型余弦匹配\n三区间阈值 + LLM 姓名推断交叉印证 + 历史追认"]
        DB[("单文件 SQLite（WAL）\nspeakers / session_speakers /\nspeaker_embeddings / edit_drafts")]
    end

    PC --> Pipe
    Ext --> Pipe
    Pipe -->|"云端转写"| CloudASR
    Pipe -.->|"可选：指向本地 base_url"| LocalInfer
    CloudASR -->|"文字 + spk_0/spk_1"| Pipe
    LocalInfer -.->|"文字 + spk_0/spk_1"| Pipe
    Pipe -->|"异步触发（跳过 noise 与重复副本）"| Slicer
    Slicer -->|"本地文件路径 / IPC"| Helper
    Helper -->|"L2 归一化向量 + speech_ms + quality_score"| Matcher
    Matcher <--> DB
```

### 2.2 职责划分清单

| 组件 | 负责内容 | 明确不负责 |
|---|---|---|
| **`apps/server`（Go 主进程，纯 Go `CGO_ENABLED=0`）** | 1. 统一收件箱、长录音切分、转写编排、错字校对、摘要分类、`#46` 文本重合折叠<br>2. 挑选每个说话人的代表性干净语音段（去重叠、去过短句、换算 PR `#41` 逻辑切片偏移）并生成临时 `16kHz mono` 切片<br>3. 按需调用同机 ONNX Helper 获取 L2 归一化声纹向量（复用 `vad.silero_bin` 同款短命子进程契约）<br>4. 维护 `speakers`、`session_speakers`、`speaker_embeddings`、`edit_drafts`；执行 Go 内存多原型余弦匹配、三区间阈值决策、与 LLM `speaker_hints` 交叉印证及历史回溯追认<br>5. 提供 HTTP API 与 Web 管理台运维入口（查看状态、审核草稿、底库管理、模型重算回填） | 不引入 CGO、不在 Go 进程内直链 PyTorch/ONNX C++ 库、不让声纹失败阻塞转写与检索 |
| **同机轻量 ONNX Helper（`server` 侧可选伴生 CLI / Sidecar）** | 1. 同一套轻量 ONNX 运行时同时提供两个子命令：`vad`（对齐现有 `vad.silero_bin` 契约）与 `embed`（批量接收一场会议的多个说话人短切片，输出声纹向量与质量指标）<br>2. 单切片流程：解码重采样 `16kHz mono` → `Silero VAD` 去静音统计 `speech_ms` → 分 `6~10s` 子窗提向量 + 离群子窗过滤 → 平均并 L2 归一化 | 不碰数据库、不保存用户音频、不常驻占大内存（CLI 模式下算完即退）、不做跨场匹配与业务决策 |
| **`apps/local-infer`（可选独立重算力节点）** | 1. 在用户自有 Mac / GPU 机器 / 私有服务器上运行**本地 ASR + 场内说话人分离（Diarization）**<br>2. 对外暴露标准 OpenAI 兼容转写接口（`POST /v1/audio/transcriptions`，支持 `response_format=diarized_json` 与热词 `prompt`），输出带时间戳的文本及匿名角色 `spk_0 / spk_1` | 不做跨场声纹底库匹配、不碰 `server` SQLite 数据库、不替代 `server` 的检索/纪要/MCP 层 |

---

## 3. `apps/server` 侧自闭环声纹识别设计

### 3.1 零 CGO 执行模式：复用 `vad.silero_bin` 短命子进程契约

`apps/server` 在 [vad.go](../apps/server/internal/pipeline/vad.go) 中已经跑通了“Go 主进程零 CGO + 按需拉起单线程轻量 ONNX CLI 子进程，跑完即退出释放内存”的模式。声纹向量提取直接沿用同一架构，避免再引入跨网队列或常驻大内存进程：

* **CLI 批量子进程模式（默认推荐）**：
  * 每场会议异步进入声纹阶段时，`server` 先为本场需要提取的 1~N 个说话人裁出临时 `16kHz mono WAV` 短切片，**单次调用** Helper CLI 一次性算完本场全部说话人，避免反复冷启动加载模型；算完子进程立即退出，空闲内存占用为 **0 MB**。
  * 固定注入单线程环保变量（`OMP_NUM_THREADS=1`、`ORT_INTRA_OP_NUM_THREADS=1`、`ORT_INTER_OP_NUM_THREADS=1`），确保低配 VPS 串行运行时不抢占主服务 CPU 与内存。
  * **CLI 约定示例**：
    ```bash
    # 1) 兼容现有 vad.silero_bin 契约（长录音切分）
    <helper_bin> vad --input <audio_path> [--model <vad_model>] --threshold 0.5 --threads 1

    # 2) 声纹批量向量提取（通过 manifest JSON 或 stdin 传入本场切片列表，stdout 输出 JSON）
    <helper_bin> embed --manifest <manifest.json> --model <vp_model> [--vad-model <vad_model>] --threads 1
    ```
  * **输出 JSON 契约**（stdout）：
    ```json
    {
      "model_id": "3dspeaker-campplus-zh-en-onnx-v1",
      "dim": 192,
      "results": [
        {
          "speaker_label": "spk_0",
          "status": "ok",
          "vector_f32_b64": "<base64 little-endian float32[dim], L2 normalized>",
          "speech_ms": 18600,
          "window_count": 3,
          "dropped_outliers": 0,
          "quality_score": 0.86
        },
        {
          "speaker_label": "spk_1",
          "status": "insufficient_speech",
          "speech_ms": 620,
          "quality_score": 0.12
        }
      ]
    }
    ```
* **同机 Sidecar HTTP 模式（可选）**：
  * 若部署在 2C4G+ 机器并希望免去 ~300 ms 子进程冷启动，可将同一 Helper 以本地回环 HTTP 服务（`http://127.0.0.1:<port>/embed`）随 Docker Compose 同机启动，`server` 侧抽象统一的 `VoiceprintExtractor` Go 接口，平滑兼容 CLI 与同机 HTTP 两种模式。
* **容器镜像注意（glibc vs musl）**：
  * 当前 [apps/server/Dockerfile](../apps/server/Dockerfile) 基于 `alpine:3.21`（musl），而官方预编译的 `ONNX Runtime` / `sherpa-onnx` Linux 二进制依赖 `glibc`。
  * 保持默认精简版 Alpine 镜像（关闭声纹时体积最小），同时提供启用内置声纹/Silero VAD 的 `debian:bookworm-slim` 镜像（或独立 Sidecar 镜像），规避 musl 兼容性问题。

### 3.2 单切片推理流水线与“子窗离群过滤”

Helper 对每个说话人 15~30 秒的短切片执行纯数学处理：

1. **统一解码**：解码为 `16 kHz / 单声道 / float32 [-1, 1]`。
2. **Silero VAD 净化**：过滤静音、键盘声与底噪，拼接有效语音帧并统计 `speech_ms`。
3. **有效时长门槛**：若 `speech_ms < 1500 ms`，直接返回 `status: "insufficient_speech"`，不强行算向量，防止垃圾样本污染底库。
4. **分窗提取 + 离群子窗过滤（抗 ASR 偶发串标）**：
   * 若有效语音在 `1.5s ~ 12s`：整体提取 1 个向量。
   * 若有效语音 `> 12s`：切分为 3~5 个 `6~10s` 子窗分别提取向量，计算各子窗之间的两两余弦相似度；若某 1 个子窗与其他子窗平均相似度明显偏离（例如 ASR 偶发将他人插嘴误标给该说话人），剔除该离群子窗后再对剩余子窗求平均（若所有子窗彼此分散度都过高，则降低 `quality_score` 或标记 `low_consistency` 跳过入库）。
5. **L2 归一化与质量打分**：对最终向量做 L2 归一化，并结合 `speech_ms`、子窗一致性与信号能量输出 `quality_score`（`0.0 ~ 1.0`）。`server` 侧收到结果后强制校验 `len(vector) == dim`、无 `NaN/Inf`，并做一次归一化兜底。

### 3.3 开源声纹模型选型与阶段 0 真实样本标定

全栈严守 **MIT / Apache-2.0 / BSD** 许可证，零 PyTorch 运行时（统一走 `sherpa-onnx` / `ONNX Runtime`）。正式落默认模型和阈值前，先执行一次 **阶段 0 真实样本离线标定**（用真实电脑双轨左轨 `[我]` + 录音豆单轨 10~20 段录音同台跑分）：

| 候选模型 | 许可证 | 特点与预期定位 |
|---|---|---|
| **`3D-Speaker CAM++`**（中文 / 中英版） | Apache-2.0 | 体积最小（~28 MB）、CPU 极快，日常耳机与清晰会议性价比最高 |
| **`3D-Speaker ERes2NetV2`**（中文大库版） | Apache-2.0 | 体积 ~70 MB，~20 万中文说话人训练，远场录音豆与短语音更稳 |
| **`WeSpeaker` 新大底盘**（`SimAM-ResNet100` / `ResNet293-LM`，VoxBlink2） | Apache-2.0 | 10 万+ 跨语种大库预训练，官方提供 `.onnx`，中英混说与强噪声表现顶尖 |
| **`ReDimNet` / `ReDimNet2`**（ONNX） | Apache-2.0 / MIT | 新一代 2D/1D 混合架构，跨设备域外泛化强，中文场景同台实测验证 |
| **`NVIDIA NeMo TitaNet-Large`**（ONNX 对照） | Apache-2.0 | 经典英文主导声纹模型，作为跨语种对照基准 |

> 因为 `speaker_embeddings` 强绑定 `model_id` 且底层统一走 ONNX，更换模型只需替换 `.onnx` 文件并触发后台重算回填，架构零耦合。

### 3.4 异步主流程、门禁与 `#46` / PR `#41` 联动

```mermaid
sequenceDiagram
    participant P as Server 主流水线
    participant S as 代表语音切片器
    participant H as 同机 ONNX Helper
    participant M as Go 匹配引擎
    participant DB as SQLite & Web/MCP

    P->>P: 完成 ASR + 校对 + 摘要/kind 分类 + #46 文本重合折叠
    Note over P: 主流水线在此结束，会议已可检索/阅读，不被声纹阻塞

    alt kind == media_or_noise 或 duplicate_of_session_id != ''
        P-->>P: 跳过声纹入队（但若命中 #46 折叠，可提取与双轨 [我] 文本对齐的 spk_X 作跨信道冷启动）
    else 正常有效会话
        P->>S: 异步派发声纹任务（复用 jobs 表，不阻断主状态）
        S->>S: 剔重叠、过滤 <1.5s 句、换算 raw_recordings + source_offset_ms，裁出 15~30s 临时切片
        S->>H: 批量调用 helper embed（单进程算完退出）
        H-->>M: 返回各 speaker_label 的归一化向量与质量分
        S->>S: 立即删除临时音频切片
        M->>DB: 查同 model_id 且 verified=1 底库，做多原型余弦匹配
        M->>M: 与 LLM speaker_hints 交叉印证
        M->>DB: 落库 speaker_embeddings；按三区间自动预绑/写 edit_drafts/保留待追认
    end
```

必须对齐现有代码库的 **4 个关键联动点**：

1. **派单门禁在 `#46` 折叠与摘要分类之后**：
   * 过滤掉 `kind == 'media_or_noise'`（播客/视频外放声音）和 `#46` 标记的 `duplicate_of_session_id != ''`（已折叠副本），既省算力又防止主播声音污染未确认声纹池。
2. **双路零录样自动冷启动 `[我]`**：
   * **电脑/耳机信道**：`channel_layout == "dual_me_remote"` 时，左声道 `[我]` 物理 100% 是本人，自动提取向量并以 `verified = 1` 绑定至规范本人记录（`speakers.is_self = 1`）。
   * **录音豆信道（借力 `#46` 红利）**：当 `#46` 判定某场录音豆切片与电脑双轨重合且录音豆中某 `spk_X` 与电脑左轨 `[我]` 台词高度一致时，可直接将该 `spk_X` 对应的录音豆语音提取向量并以 `verified = 1` 入库作为本人 `offline_bean` 信道原型，直接根治“AirPods 声纹跨设备认不出录音豆远场 `[我]`”的冷启动痛点。
3. **切片器必须适配 PR `#41` 的逻辑切片偏移**：
   * 长录音切片共享 `raw_recordings` 单份原件，时间轴通过 `audio_assets.source_offset_ms`、`source_end_ms` 与 `speech_map_json` 映射。代表语音切片器裁剪原音时必须先将 `transcript_segments` 的时间偏移换算回原录音位置，再执行 `ffmpeg` 裁剪，绝不假定所有资产都从 `0 ms` 开始。
4. **统一单轨认出 `[我]` 的统计与检索口径（已落地）**：
   * 历史版本在 [stats.go](../apps/server/internal/stats/stats.go) 与 [service.go](../apps/server/internal/service/service.go) 中曾硬编码 `speaker_label == "[我]"` 判定本人发言，且 `upsertSpeakerTx` 硬编码 `is_self = 0`。
   * 现已在 `speakers` 落稳唯一的规范本人记录（`is_self = 1`，默认 `display_name = '我'`），电脑双轨 `[我]` 与单轨认出的本人 `spk_X` 均通过 `session_speakers.speaker_id` 指向该记录；`get_voice_stats`、混合检索 `speaker` 过滤与 Web 展示优先按 `speakers.is_self = 1` 识别本人（同时继续保证 `transcript_segments.speaker_label` 原始不可变）。

### 3.5 数据模型设计（对齐现有 `apps/server/internal/db/schema.go`）

遵循现有扁平化单文件 schema 约定（直接增量修改 `schema.go`，不引入迁移版本号），坚持 **4 条数据不变量**：
1. **原始逐字稿不可变**：`transcript_segments.speaker_label` 永不覆写；改名、声纹预绑与撤销均通过 `session_speakers` 映射层完成。
2. **向量强绑定 `model_id`**：匹配强制 `WHERE model_id = ? AND verified = 1`，不同模型向量永不混比。
3. **防漂移（Verified-Only Pool）**：仅人工确认、电脑双轨左轨 `[我]` 或 `#46` 文本强对齐确认的 `[我]` 才允许置为 `verified = 1`；自动猜出的结果绝不反哺底库。
4. **跨设备多原型匹配**：每人按 `source_type` 分散保留多条高质量样本（如每人上限 20 条，按 `quality_score` 与时间淘汰），匹配时优先同 `source_type` 或取 Top-K（如前 3 条）均值打分，避免单质心在 AirPods 与录音豆之间严重漂移。

```sql
-- 1. 现有 speakers 表：保持兼容，确保规范本人记录 is_self = 1 唯一且稳定
--    (id, display_name, is_self, notes, created_at, updated_at)

-- 2. 现有 session_speakers 表增量字段（沿用现有列名 speaker_label）
--    新增：
--      resolution_source TEXT NOT NULL DEFAULT '' -- 'dual_track' | 'voiceprint' | 'llm' | 'hybrid' | 'manual'
--      confidence        REAL NOT NULL DEFAULT 0  -- 0.0 ~ 1.0
--      confirmed_at      TEXT NOT NULL DEFAULT '' -- 非空表示人工或物理双轨确认

-- 3. 新增：声纹向量库（SQLite BLOB + Go 内存余弦比对）
CREATE TABLE IF NOT EXISTS speaker_embeddings (
    id             TEXT PRIMARY KEY,
    speaker_id     TEXT REFERENCES speakers(id) ON DELETE SET NULL, -- 未确认归属时为 NULL
    session_id     TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    speaker_label  TEXT NOT NULL,            -- 与 session_speakers.speaker_label 对齐
    source_type    TEXT NOT NULL,            -- 复用 ingest-meta.schema.json 枚举
    model_id       TEXT NOT NULL,            -- 如 '3dspeaker-campplus-zh-en-onnx-v1'
    dim            INTEGER NOT NULL,         -- 如 192 / 256 / 512
    vector_blob    BLOB NOT NULL,            -- L2 归一化 float32 小端序字节块
    speech_ms      INTEGER NOT NULL,         -- Silero VAD 后有效语音毫秒数
    quality_score  REAL NOT NULL,            -- 0.0 ~ 1.0
    sample_start_ms INTEGER NOT NULL DEFAULT 0, -- 代表试听片段起点（会话内相对毫秒）
    sample_end_ms  INTEGER NOT NULL DEFAULT 0,  -- 代表试听片段终点（会话内相对毫秒）
    verified       INTEGER NOT NULL DEFAULT 0, -- 仅 verified = 1 参与底库匹配
    created_at     TEXT NOT NULL,
    UNIQUE (session_id, speaker_label, model_id)
);
CREATE INDEX IF NOT EXISTS idx_speaker_embeddings_match
    ON speaker_embeddings (model_id, verified, speaker_id);
CREATE INDEX IF NOT EXISTS idx_speaker_embeddings_unmatched
    ON speaker_embeddings (model_id, verified, session_id)
    WHERE speaker_id IS NULL;
```

> **异步队列复用**：不再单独建跨网租约表；声纹提取与历史回填直接作为轻量任务复用现有 `jobs` 表（如 `job_type = 'voiceprint'`，或由后台串行 worker 处理），不阻断会话的 `done` 主状态。
>
> **资源估算**：50 位常联系人物 × 每人 20 条 192~512 维 float32 向量 = 1,000 条向量，总大小仅 **0.8~2 MB**，Go 内存全量扫描耗时 **< 0.2 ms**。

### 3.6 三区间匹配策略、LLM 交叉印证与事后追认

阈值随 `model_id` 在 `config.yaml` 中可配置（具体默认值以阶段 0 真实样本标定结果为准，以下为示意区间）：

| 区间 | 判定条件（示意） | 系统动作 |
|---|---|---|
| **高置信区间** | `best_score >= T_high` 且 `best_score - second_score >= margin` 且 `speech_ms >= 3000` | • 命中 `[我]`：可配置自动预绑定 `session_speakers`（`resolution_source = 'voiceprint'`，随时可人工改回，**不自动置 `verified = 1`**）<br>• 命中他人且与 LLM `speaker_hints` 无冲突：写入高置信 `edit_drafts`（`rename_speaker`）或按配置自动预填 |
| **中置信区间** | `T_low <= best_score < T_high`（或 margin 不足，或**与 LLM 姓名推断冲突**） | 写入 `edit_drafts`（`rename_speaker`）待审草稿，附 Top-3 候选人分数、冲突说明与代表片段时间点（供 Web 管理台一键试听确认） |
| **低置信区间** | `best_score < T_low` 或 `speech_ms < 1500` | 保留原 `spk_X` 不打扰；若 `speech_ms >= 3000`，以 `verified = 0, speaker_id = NULL` 落库备查 |

* **事后历史追认（Retroactive Matching）**：当用户在 Web 管理台、API 或 `approve` 草稿中把某场 `spk_X` 确认为“张三”（或确认本人）时，服务端将该场对应向量绑定 `speaker_id` 并置 `verified = 1`，随后立即在 Go 内存里扫描所有历史同 `model_id` 的未命名向量（`speaker_id IS NULL`）；命中候选则批量生成待审 `rename_speaker` 草稿。

### 3.7 配置、HTTP API 与 Web 管理台改造（无服务端 CLI）

因服务端保持纯启停进程（无服务端查询/运维 CLI），声纹的日常审阅、底库治理与换模型回填全部收口在静态配置 + HTTP API + 内嵌 Web 管理台（[index.html](../apps/server/internal/web/static/index.html) / [app.js](../apps/server/internal/web/static/app.js)）：

* **静态配置（`config.yaml`）**：新增 `voiceprint` 配置段（`enabled`、`mode: disabled|cli|http`、`bin` / `endpoint`、`model_id`、`model_path`、`vad_model_path`、`high_threshold`、`low_threshold`、`margin`、`auto_bind_self`、`max_samples_per_speaker`）。
* **Web 管理台 5 处改造（衔接现有 6 个 Tab，不破坏纯离线极薄原则）**：
  1. **会话详情 → 说话人分布（`#detail-speakers`）**：
     * 展示识别来源与置信度徽章（`物理双轨` / `声纹自动 0.84` / `LLM 推断` / `人工确认`）；
     * 解除单轨声纹预绑“我”的锁死：仅物理双轨 `[我]` 不可改，单轨被声纹预绑为本人的 `spk_X` 仍允许人工纠正或撤销；
     * 改名交互升级为**选择已有说话人（含快捷「标为我」）或新建人物**，防止手敲别名（如“张三” vs “张总”）分裂成多条记录；确认后提示是否触发了历史追认草稿。
  2. **草稿审阅（`#panel-drafts`）**：
     * `rename_speaker` 卡片展示声纹候选分、`speech_ms` 及与 LLM `speaker_hints` 的冲突高亮提示；
     * 支持**在草稿卡片内一键试听该说话人的代表语音片段**（复用现有 `/api/v1/web/audio-session` 鉴权音频流直接定位播放），无需切回会话详情翻找；
     * 支持**按人物批量批准/拒绝**历史追认产生的一组 `rename_speaker` 草稿。
  3. **新增「说话人与声纹」Tab（`#panel-speakers`）**：
     * 人物名录列表：置顶规范本人（`is_self = 1`），展示每位人物的会话数、当前 `model_id` 下已确认声纹样本数（按 `source_type` 分布，如电脑 vs 录音豆）；
     * 支持人物改名与**合并重复说话人**（将会话绑定与声纹样本合并归拢）；
     * 展开人物查看每条 `verified = 1` 声纹样本的来源会话、设备类型、有效时长、`quality_score` 与试听入口，支持**一键撤销/删除误确认样本**（立即移出匹配底库）。
  4. **任务与同步（`#panel-ops`）**：
     * 现有任务队列列表识别 `job_type = 'voiceprint'` 并复用失败重试；
     * 新增「声纹引擎状态与维护」卡片：显示开关状态、`mode`、当前 `model_id`、ONNX Helper 健康探测、已提取/待补算/未命名样本统计，以及 **「回填/重算历史声纹」** 按钮（`POST /api/v1/voiceprint/backfill`）。
  5. **统计看板 & 会话筛选联动（`#panel-stats` / `#panel-sessions`）**：
     * 统计看板「我的发言占比」自动纳入单轨声纹认出的本人（后端按 `is_self = 1` 统计）；
     * 会话搜索栏的「说话人」输入框增加已有说话人自动补全（`<datalist>`）。

---

## 4. 可选本地重算力推理端（`apps/local-infer`）设计：本地 ASR + 场内说话人分离

当用户希望**省去云端 ASR 费用**或**敏感会议音频不出私网**，且手头有闲置算力（Apple Silicon Mac、独立 NVIDIA GPU 机器或高性能内网服务器）时，可部署可选组件 `apps/local-infer`。

核心边界：**`apps/local-infer` 与任何云端 ASR 站在完全平等的抽象层之后**——只做无状态的“音频 → 带时间戳文字 + 场内匿名角色 `spk_0 / spk_1`”，不存数据库、不维护声纹底库、不做跨场认人。跨场声纹匹配继续由 `apps/server` 第 3 节的同一套自闭环引擎统一完成，确保切换云端/本地 ASR 时下游行为 100% 一致。

### 4.1 内部处理流水线与分流逻辑

```mermaid
flowchart LR
    Req["POST /v1/audio/transcriptions\n(Bearer Token + multipart 音频 + language + prompt)"] --> Guard["1. 鉴权与并发保护\n校验大小/格式；推理槽满返回 503/429\n交由 server 队列退避重试"]
    Guard --> Norm["2. 音频标准化\n解码重采样 16kHz mono float32\n请求结束立即删除临时文件"]
    Norm --> Mode{"3. 按 response_format 分流"}

    Mode -->|"verbose_json\n(如电脑双轨左轨 [我]，无需分离)"| ASROnly["仅运行本地 ASR\n(注入 prompt 热词引导 + 词/句时间戳)"]
    ASROnly --> OutPlain["输出 segments\n(speaker 为空)"]

    Mode -->|"diarized_json\n(如单轨录音豆 / 电脑双轨右轨)"| Split["并行 / 串联重算力流水线"]
    Split --> ASR["本地 ASR 引擎\n(热词引导 + 词级/短句级时间戳)"]
    Split --> Diar["场内说话人分离引擎 (Diarizer)\n(Silero VAD + 场内特征聚类 / 端到端分离\n→ [(t_start, t_end, spk_k)])"]
    ASR & Diar --> Align["4. 时间戳对齐与合并器\n• 按最大时间重叠给每个词/短句分配 spk_k\n• 说话人切换处自动切句、平滑极短抖动\n• 按首次出场顺序规范化为 spk_0, spk_1..."]
    Align --> OutDiar["输出 segments\n(start / end / speaker / text / confidence)"]
```

**关键设计点**：
* **利用 `response_format` 自动省算力**：对照 [openai_asr.go](../apps/server/internal/provider/openai_asr.go#L231-L238)，`apps/server` 处理电脑双轨左轨（`[我]`，`Diarize: false`）时会发 `response_format=verbose_json`，处理单轨或双轨右轨（`Diarize: true`）且模型名含 `diarize` 时才会发 `response_format=diarized_json`。`apps/local-infer` 据此按需跳过 Diarizer，避免无意义的重复计算。
* **词级对齐优于粗句级对齐**：当一句话里出现两人快速插话时，若先用词级（或字级）时间戳与 Diarizer 时间区间按最大重叠比对齐，再在 `speaker` 变化处切分句子，能显著降低“把插嘴拼进前一个人段落”的串标率（同时也为 `apps/server` 后续裁干净声纹切片打好基础）。
* **严格有界并发防 OOM**：单台 GPU / Apple Silicon 机器通常只适合 `max_concurrency = 1`（或显存充足时 `2`）；当收到超出并发上限的请求时，不无限排队塞爆内存，直接返回 `503 Service Unavailable`（或 `429`），由 `apps/server` 的 `APIError.IsRetryable()` 自动退避重试。
* **零留存隐私边界**：上传音频仅落在内存或请求级临时目录，响应发回或异常中断后立即清理，推理节点本地不持久化任何原始音频与逐字稿。

### 4.2 与 `apps/server` 的接口契约（零代码复用 `openai_compat`）

`apps/local-infer` 直接实现 [openai_asr.go](../apps/server/internal/provider/openai_asr.go) 消费的 OpenAI 兼容协议，使 `apps/server` **无需改动任何 Go 业务代码**即可通过 `config.yaml` 接入：

```yaml
# apps/server/config.yaml 接入示例
asr:
  provider: "openai_compat"
  base_url: "http://100.x.y.z:8090/v1" # 局域网或 Tailscale/WireGuard 内网地址
  api_key: "replace-with-local-infer-secret"
  # 命名约定：必须包含 "diarize"（触发 diarized_json），且不能以 "gpt-4o-transcribe-diarize" 开头
  # （以保留 apps/server 自动透传个人热词 prompt，最多 800 字符）
  model: "local-asr-diarize"
  language: "zh"
```

#### 1) 健康探测：`GET /healthz`
* 无需大开销推理，返回 `200 OK` 及节点运行摘要（便于人工排障或监控探测）：
  ```json
  {
    "status": "ok",
    "device": "mps",
    "asr_backend": "funasr-seaco-paraformer",
    "diarizer_backend": "3dspeaker-cluster",
    "active_jobs": 0,
    "max_concurrency": 1
  }
  ```

#### 2) 转写与场内分离：`POST /v1/audio/transcriptions`
* **鉴权**：`Authorization: Bearer <API_KEY>`（密钥不匹配返回 `401 Unauthorized`）。
* **请求格式**：`multipart/form-data`（与 `apps/server` 实际发送字段严格一致）：
  | 字段 | 必填 | 说明 |
  |---|---|---|
  | `file` | 是 | 单轨音频流（WAV / Ogg Opus / M4A / MP3 / FLAC；长录音已由 `server` 切分在 `vad.max_episode_duration` 默认 45 分钟内并裁剪内部长静音） |
  | `model` | 是 | 模型路由标识，如 `local-asr-diarize`（支持按需映射不同本地后端组合） |
  | `response_format` | 否 | `diarized_json`（开启场内说话人分离）或 `verbose_json`（仅转写，默认） |
  | `language` | 否 | 语言代码（默认 `zh`，支持自动检测中英混说） |
  | `prompt` | 否 | `apps/server` 透传的逗号分隔个人热词表（≤ 800 字符）；`local-infer` 将其拆分为热词列表或拼入 Whisper `initial_prompt` 提升专有名词准确率 |
* **成功响应（`200 OK`，`application/json`）**：
  ```json
  {
    "text": "我们先过一下接口定义。好的，我补充两点。",
    "duration": 18.42,
    "segments": [
      {
        "start": 0.35,
        "end": 4.80,
        "speaker": "spk_0",
        "text": "我们先过一下接口定义。",
        "confidence": 0.94
      },
      {
        "start": 5.10,
        "end": 8.90,
        "speaker": "spk_1",
        "text": "好的，我补充两点。",
        "confidence": 0.91
      }
    ]
  }
  ```
  * `start` / `end` 单位为**秒**（浮点数），要求单调非降且 `end >= start`；
  * `speaker` 在 `diarized_json` 模式下按首次出场顺序规范化为 `spk_0`、`spk_1`……；`verbose_json` 模式下置空字符串或省略；
  * `confidence` 取 `[0.0, 1.0]`（或由引擎提供 `avg_logprob`，`apps/server` 两者均已原生解析）；
  * 全静音/无人声片段返回 `{"text": "", "duration": ..., "segments": []}`。
* **错误码与重试契约（对齐 [types.go](../apps/server/internal/provider/types.go#L146-L150)）**：
  * `400` / `413` / `415`：音频损坏、超限或不支持格式（不可重试，快速失败避免反复重传）；
  * `401`：Token 校验失败（不可重试）；
  * `429` / `503`：推理槽满载或模型预热中（可重试，`apps/server` 自动退避重排）；
  * `500`：推理内部异常（可重试，返回简明 `{"error": {"message": "..."}}`）。
* **超时与性能约束**：
  * `apps/server` 当前默认单次 ASR HTTP 超时为 **5 分钟**（`defaultASRTimeout`），而单条长录音切片上限默认 **45 分钟**（`vad.max_episode_duration`）。
  * 因此本地推理目标吞吐为综合 **RTF ≤ 0.10x**（45 分钟音频 ≤ 4.5 分钟完成，包含 ASR + Diarization）。Apple Silicon（M 系列）与中端 NVIDIA GPU 运行 `Paraformer` / `faster-whisper large-v3-turbo` + 场内分离通常可达 **0.02x ~ 0.06x**，满足要求；若在较慢纯 CPU 设备上运行，应将 `server` 的 `vad.max_episode_duration` 调小（如 `15m~20m`）以留足超时余量。

### 4.3 开源后端选型与可插拔架构（全 MIT / Apache-2.0 / BSD）

`apps/local-infer` 内部采用 **`ASRBackend` + `DiarizerBackend` 双插件解耦**，严守商用友好许可证红线，不锁死单一推理框架：

| 层次 | 推荐候选 | 许可证 | 适用硬件与优势 | 注意事项 |
|---|---|---|---|---|
| **本地 ASR（中文主力 + 热词强）** | **`FunASR`**（`SeACo-Paraformer` 热词版 / `Paraformer-Large`）或 **`SenseVoice`** | MIT / Apache-2.0 | 中文及中英混说准确率高、`SeACo-Paraformer` 原生支持热词列表注入、自带标点与词级时间戳，推理速度极快 | 偏重中文/东亚语种；依赖 PyTorch 或 ONNX 导出版本 |
| **本地 ASR（多语种 / 通用）** | **`faster-whisper`**（CTranslate2，CUDA/CPU）或 **`mlx-whisper`** / **`whisper.cpp`**（Apple Silicon Metal） | MIT | `large-v3-turbo` 中英混说与专业技术词稳健，原生支持 `initial_prompt` 注入热词；`mlx-whisper` / `whisper.cpp` 在 Mac 上极省内存 | Whisper 偶发幻觉需配内置 Silero VAD 过滤静音段；词级时间戳需开启 `word_timestamps=True` |
| **本地 ASR（零 PyTorch 极简）** | **`sherpa-onnx`** | Apache-2.0 | 纯 ONNX Runtime，免装 PyTorch，打包轻量，适合无独立 GPU 的迷你主机 | 最高精度略逊于大模型 GPU 方案 |
| **场内说话人分离（Diarizer）** | **`3D-Speaker` 场内分离流水线**（Silero VAD + 滑窗声纹 + 谱聚类） | Apache-2.0 | 全栈开放权重无门禁 Token、中文场景稳定、容易与 FunASR 同环境部署 | 多人重叠说话（overlap）细分略弱于专用端到端分离模型 |
| **场内说话人分离（端到端备选）** | **`NVIDIA NeMo Sortformer`** 或 **`pyannote`**（社区版） | Apache-2.0 / MIT | `pyannote` 生态成熟、重叠说话检测强；`Sortformer` 端到端低延迟 | `pyannote` 需 HuggingFace 账号同意权重协议并配下载 Token；`Sortformer` 更适合 ≤ 4 人常见会议 |

### 4.4 部署拓扑与故障降级矩阵

| 部署形态 | 网络连接方式 | 适用场景 | 优点 / 代价 |
|---|---|---|---|
| **拓扑 A：同机 / 同局域网直连** | `http://127.0.0.1:8090/v1` 或局域网 IP | `server` 与 `local-infer` 均跑在家里 Mac / NAS / 内网服务器 | 延迟最低、零公网流量、配置最简 |
| **拓扑 B：公网 VPS + 家庭机器私有组网（推荐跨网）** | Tailscale / WireGuard 内网隧道直连 `http://100.x.y.z:8090/v1` | `server` 在公网低配 VPS 7×24 收录与对外提供 MCP，家里 Mac/GPU 主机跑 `local-infer` | 无需开家庭公网端口、端到端加密、复用 `openai_compat` 零代码改造；代价是需在两端安装 Tailscale/WireGuard |
| **拓扑 C：未来可选异步 Pull 适配（暂不实现）** | `local-infer` 主动向 VPS 轮询领取转写任务 | 公网 VPS + 家庭 NAT 且无法/不愿部署私有组网 | 仅在真有该需求时再扩展，避免提前引入与声纹同款的跨网队列复杂度 |

**故障与降级表现**：

| 异常情况 | 系统表现与恢复策略 |
|---|---|
| **`apps/local-infer` 离线 / Mac 合盖休眠** | 录音收件箱上传、历史记忆检索、MCP、Web 管理台与已有声纹底库 **100% 正常工作**；新到达的转写任务在 `server` 侧重试后进入 `failed`，可在机器恢复后于 Web「任务与同步」面板一键重试（或随时将 `asr.*` 临时切回云端 API 兜底） |
| **并发请求过多 / 显存紧张** | `local-infer` 立即返回 `503`，不排队堆积内存；`apps/server` 按退避策略自动重放 |
| **纯中文/纯英文热词超长或格式差异** | `local-infer` 自动解析逗号/换行分隔的 `prompt` 并做长度截断，解析失败时降级为无热词转写，不阻断主转写结果 |
| **Diarizer 异常（如整段过短无法聚类）** | 优雅回退为单说话人 `spk_0` 返回完整转写文本并在日志告警，不丢弃已经完成的 ASR 逐字稿 |

---

## 5. 架构决策记录（ADR 摘要）与待验证项

### 已定关键决策

| 决策 | 回应的关注点 | 考虑过的备选方案及未选原因 |
|---|---|---|
| **声纹向量提取与匹配归属 `apps/server` 同机自闭环** | 不接本地重算力机器时 `server` 也能 7×24 完成跨场认人，并消除跨网队列复杂度 | 曾设计“公网 VPS 维护 `voiceprint_jobs` 租约队列 + 家里 Mac 远端 Pull 算声纹”；因声纹 ONNX 仅 28~70 MB、单场算 1~3 秒，跨网调度、独立 Token 与合盖追平的维护成本远高于收益 |
| **`server` 侧声纹提取采用短命 ONNX 子进程（可选同机 Sidecar）而非 Go CGO** | 保持 `apps/server` 纯 Go `CGO_ENABLED=0` 静态编译、低配机器空闲零常驻内存，并与 `vad.silero_bin` 共用同一套运行机制 | Go 直接 CGO 链接 `onnxruntime` 会破坏跨平台静态构建、增加内存常驻与崩溃隔离风险 |
| **`apps/local-infer` 聚焦“本地 ASR + 场内分离”，对外统一吐 `spk_0 / spk_1`** | 彻底解耦“转写/场内分离”与“跨场认人”，兼容任意云端或本地 ASR，不绑定黑盒云声纹库 | 直接依赖特定云端 ASR 的内置声纹库（如 OpenAI `known_speaker_references` 仅限 4 人且不支持热词 Prompt，或阿里云/火山公开 API 不支持绑库），灵活性受限且易被厂商锁定 |
| **`apps/local-infer` 优先暴露 OpenAI 兼容 `/v1/audio/transcriptions` 直连（局域网 / Tailscale），不提前做异步 Pull** | 直接复用现有 `openai_asr.go` 零代码接入，保留 800 字符热词 `prompt` 与 `verbose_json`/`diarized_json` 自动分流 | 自定义私有 Pull 转写队列需要在两端维护独立鉴权、断点续传与状态机，仅在明确无法使用私有组网时再按需扩展 |
| **严格 `verified = 1` 入底库 + 永不篡改原始逐字稿 + 多原型匹配** | 防止一次误判滚雪球污染底库、解决 AirPods 与录音豆跨设备信道漂移 | 单质心自动滚动更新会在跨设备或偶发误认后持续劣化且难以回滚 |

### 生产启用前的实测与后续待验证项

1. **`apps/server` 声纹模型阶段 0 真实音频标定**：代码与标定工具（[calibrate.py](../apps/server/tools/onnx-helper/calibrate.py)）已就绪；建议在正式开启生产声纹前，用真实录制的 10~20 段个人音频（覆盖 **电脑双轨左轨 AirPods `[我]`**、**录音豆单轨 `[我]`** 与 **多位同事/陌生人**）执行一次离线标定：
   * 对比 `CAM++`、`ERes2NetV2`、`WeSpeaker`（`SimAM-ResNet100` / `ResNet293-LM`）、`ReDimNet` 与 `TitaNet-Large` 在同设备 / 跨设备 / 不同人三组样本上的余弦分分布与单核耗时，敲定默认首选模型与 `T_high` / `T_low` / `margin` 初始值；
   * 验证 2C2G / 1C1G 环境下单次子进程批量提取的内存峰值，确认默认并发与超时配置。
2. **`apps/local-infer` 本地 ASR + 场内分离（后续按需启动）**：
   * 在目标算力机（Mac Apple Silicon / GPU 主机）上用真实中英混说会议与录音豆音频对比 `FunASR SeACo-Paraformer` vs `faster-whisper / mlx-whisper` 搭配 `3D-Speaker` / `Sortformer` / `pyannote` 的字错率、热词命中率、说话人分离准确度与综合 RTF（验证 45 分钟切片 ≤ 4.5 分钟完成，匹配 `server` 默认 5 分钟超时）。
