# 服务端自闭环声纹识别与可选本地推理端（`apps/local-infer`）架构设计

> **核心定位与落地现状**：
> * **跨场声纹识别与 Silero VAD 统一归属 `apps/server` 自闭环（已落地，`voiceprint.mode: "auto"` 按环境自动开启）**：围绕「洁净提取 → 同场缝合 → 跨场识别 → 未命名聚簇」四层闭环（**L1** 声道隔离洁净切片与子窗离群过滤、**L2** 同场跨 ASR 窗口声纹缝合、**L3** 摘要前 5 秒同步预匹配 + 同设备加权 Top-3 多原型匹配 + 跨设备均衡淘汰 + `voiceprint_revocations` / `voiceprint_attempts` 防污染与防误折护栏 + 历史追认、**L4** 未命名说话人读时聚类 + 零额外 LLM 成本的跨场名字聚合推荐），连同规范本人（`is_self = 1`）单双轨统一归口、跨设备 `[我]` 冷启动、离线 Web 管理台声纹治理、`apps/server/tools/onnx-helper`（含 `vad` / `embed` / `serve` 与离线标定脚本 `calibrate.py`，支持 `onnx.threads` 配置线程数）以及统一 `debian:bookworm-slim` 单镜像 `apps/server/Dockerfile`（内置经 SHA256 校验的 `/models/silero_vad.onnx` 与 `/models/cnceleb_resnet34_LM.onnx`，默认 `wespeaker-cnceleb-resnet34-lm-v1`）均已在 `apps/server` 完成实现（Go 主进程保持 `CGO_ENABLED=0` 零 CGO）。**即使完全不部署 `apps/local-infer`，单靠 `apps/server` + 云端 ASR 也能实现全功能 7×24 自闭环**（含录音豆单轨跨场认出 `[我]` 与常联系人物）。详细组件架构见 [`apps/server/docs/architecture.md`](../apps/server/docs/architecture.md)。
> * **可选 `apps/local-infer` 专注重算力替代云端 ASR（已落地，极简 Python `uv` + FastAPI + 隔离 `mlx-audio` Worker，零 ONNX，仅支持 Apple Silicon Mac）**：作为完全可选、被动监听 HTTP 端口的本地重算力推理节点，默认采用 `mlx-community/VibeVoice-ASR-8bit`（MIT，~9.5 GB，可选更轻量的 `4bit` ~5.7 GB，24 kHz 单遍原生说话人分离，M1 Max 实测 8 分钟 ~86s / 20 分钟单遍 ~242s）+ `mlx-community/Qwen3-ForcedAligner-0.6B-bf16`（Apache-2.0，~1.75 GB，BF16 全精度仅对洁净非占位段产出单调词级时间戳并支持无损降级）；内置流式重复 token 熔断、轻度 penalty 重试与截断 JSON 抢救，闲置满 `idle_unload_sec`（默认 180s）、客户端断连或调用 `POST /v1/runtime/unload` 时直接 `SIGKILL` 独立 Worker 进程组 100% 归还 GPU/内存（主 HTTP 进程常驻仅 ~30 MB）。由 `apps/server` 通过标准 OpenAI 兼容转写协议（`diarized_json` / `verbose_json`，含段内 `words`）零代码主动调用，对外仅暴露 `/v1/audio/transcriptions`、`/healthz` 与 `/v1/runtime/unload`，不承载 VAD / 声纹、不碰数据库、不维护声纹底库。详细组件架构与使用请见 [`apps/local-infer/docs/architecture.md`](../apps/local-infer/docs/architecture.md) 与 [`apps/local-infer/docs/usage.md`](../apps/local-infer/docs/usage.md)。

---

## 1. 本文回答哪些关注点

面向架构维护者与实现开发者，本文重点回答以下 5 个问题：

1. **边界怎么划**：为什么把“跨场声纹识别”收回 `apps/server`，而把“本地 ASR + 场内说话人分离”留给 `apps/local-infer`？
2. **零 CGO 与低配部署怎么兼顾**：`apps/server` 如何在保持纯 Go 单二进制、低内存占用的前提下完成 ONNX 声纹向量提取？
3. **声纹数据怎么存、怎么防污染**：在单文件 SQLite 里如何应对跨设备信道差异（AirPods vs 录音豆）、换模型升级、单轨认出 `[我]` 的统计归口与 `self_participated` 防误折、长录音多窗口缝合，以及如何与跨设备文本重合折叠和长录音逻辑切片联动？
4. **怎么和现有流程协同**：声纹结果如何做摘要前预匹配、与 LLM 姓名推断交叉印证、复用 `edit_drafts`（`rename_speaker`）审批流，以及如何在读时聚簇高频未命名声音并聚合跨场称呼线索？
5. **`apps/local-infer` 怎么接**：本地 ASR + 场内说话人分离对外暴露什么接口，才能让 `apps/server` 零代码改造无缝切换？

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
        Pipe["1. 长录音 VAD 切分 + 分窗转写 + L2 跨窗声纹缝合\n+ 校对 + 5s 摘要前预匹配 + 摘要 + 跨设备文本去重"]
        Slicer["2. L1 代表语音切片器\n声道隔离去重叠 + 词边界内缩，裁剪 15~30s 16kHz 片段"]
        Helper["3. 同机轻量 ONNX Helper（短命子进程 / Sidecar）\nSilero VAD 去静音 + WeSpeaker 提向量 + 子窗离群过滤"]
        Matcher["4. L3 内存多原型匹配 & 追认\n同设备加权 Top-3 + 三区间 + LLM 印证 + 跨设备均衡淘汰"]
        Cluster["5. L4 未命名读时聚类\n双门槛防漂移聚簇 + 纯 SQL 跨场 LLM 名字聚合推荐"]
        DB[("单文件 SQLite（WAL）\nspeakers / session_speakers / speaker_embeddings /\nvoiceprint_revocations / voiceprint_attempts / edit_drafts")]
    end

    PC --> Pipe
    Ext --> Pipe
    Pipe -->|"云端转写"| CloudASR
    Pipe -.->|"可选：指向本地 base_url"| LocalInfer
    CloudASR -->|"文字 + spk_0/spk_1"| Pipe
    LocalInfer -.->|"文字 + spk_0/spk_1"| Pipe
    Pipe -->|"L2 跨窗缝合 / 5s 预匹配 / 异步 L3 入队"| Slicer
    Slicer -->|"本地文件路径 / multipart HTTP"| Helper
    Helper -->|"L2 归一化向量 + speech_ms + quality_score"| Matcher
    Matcher <--> DB
    DB -->|"按需只读查询（无新表）"| Cluster
```

### 2.2 职责划分清单

| 组件 | 负责内容 | 明确不负责 |
|---|---|---|
| **`apps/server`（Go 主进程，纯 Go `CGO_ENABLED=0`）** | 1. 统一收件箱、长录音切分、转写编排、错字校对、摘要分类、跨设备文本重合折叠<br>2. **L1 切片与 L2 跨窗缝合**：按声道隔离去重叠、词边界内缩并换算长录音偏移裁出 `15~30s` 干净切片；超窗转写（`w0_spk_0`/`w1_spk_0`）落库前用声纹做同场跨窗缝合<br>3. 按需调用同机 ONNX Helper 获取 L2 归一化声纹向量（复用 `vad.silero_bin` 同款短命子进程契约）<br>4. **L3 跨场匹配与防污染治理**：摘要前 5 秒同步只读预匹配；维护 `speakers`、`session_speakers`、`speaker_embeddings`、`voiceprint_revocations`、`voiceprint_attempts`、`edit_drafts`；执行同设备加权 Top-3 余弦匹配、跨设备均衡淘汰、LLM 交叉印证与历史追认<br>5. **L4 未命名聚簇与交互**：读时确定性聚类高频未命名声音并纯 SQL 聚合跨场 LLM 名字建议；提供 HTTP API 与 Web 管理台运维入口 | 不引入 CGO、不在 Go 进程内直链 PyTorch/ONNX C++ 库、不让声纹失败阻塞转写与检索 |
| **同机轻量 ONNX Helper（`server` 侧可选伴生 CLI / Sidecar）** | 1. 同一套轻量 ONNX 运行时同时提供两个子命令：`vad`（对齐现有 `vad.silero_bin` 契约）与 `embed`（批量接收一场会议的多个说话人短切片，输出声纹向量与质量指标）<br>2. 单切片流程：解码重采样 `16kHz mono` → `Silero VAD` 去静音统计 `speech_ms` → 分 `6~10s` 子窗提向量 + 离群子窗过滤 → 平均并 L2 归一化 | 不碰数据库、不保存用户音频、不常驻占大内存（CLI 模式下算完即退）、不做跨场匹配与业务决策 |
| **`apps/local-infer`（可选独立重算力节点）** | 1. 在用户自有 Mac / GPU 机器 / 私有服务器上运行**本地 ASR + 场内说话人分离（Diarization）**<br>2. 对外暴露标准 OpenAI 兼容转写接口（`POST /v1/audio/transcriptions`，支持 `response_format=diarized_json` 与热词 `prompt`），输出带时间戳的文本及匿名角色 `spk_0 / spk_1` | 不做跨场声纹底库匹配、不碰 `server` SQLite 数据库、不替代 `server` 的检索/纪要/MCP 层 |

---

## 3. `apps/server` 侧自闭环声纹识别设计

### 3.1 零 CGO 执行模式：复用 `vad.silero_bin` 短命子进程契约

`apps/server` 在 [vad.go](../apps/server/internal/pipeline/vad.go) 中已经跑通了“Go 主进程零 CGO + 按需拉起单线程轻量 ONNX CLI 子进程，跑完即退出释放内存”的模式。声纹向量提取直接沿用同一架构，避免再引入跨网队列或常驻大内存进程：

* **CLI 批量子进程模式（默认推荐）**：
  * 每场会议异步进入声纹阶段时，`server` 先为本场需要提取的 1~N 个说话人裁出临时 `16kHz mono WAV` 短切片，**单次调用** Helper CLI 一次性算完本场全部说话人，避免反复冷启动加载模型；算完子进程立即退出，空闲内存占用为 **0 MB**。
  * 注入可控线程环境变量（由 `onnx.threads` / `HEARD_ONNX_THREADS` 控制，默认 `1`，多核宿主机可配 `2`：`OMP_NUM_THREADS`、`ORT_INTRA_OP_NUM_THREADS` 等与目标线程数一致，`ORT_INTER_OP_NUM_THREADS=1`），兼顾低配 VPS 稳定运行与多核吞吐。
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
      "model_id": "wespeaker-cnceleb-resnet34-lm-v1",
      "dim": 256,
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
          "window_count": 0,
          "dropped_outliers": 0,
          "quality_score": 0.0827
        }
      ]
    }
    ```
* **同机 Sidecar HTTP 模式（可选）**：
  * 若部署在 2C4G+ 机器并希望免去 ~300 ms 子进程冷启动，可将同一 Helper 以本地回环 HTTP 服务（`heard-onnx-helper serve`，暴露 `POST /v1/audio/speaker-embeddings` multipart 批量上传接口，单批上限 64 片，以及 `GET /healthz`）随 Docker Compose 同机启动，`server` 侧通过统一的 `VoiceprintExtractor` Go 接口平滑兼容 CLI 与同机 HTTP 两种模式。
* **容器镜像统一（glibc 单镜像）**：
  * 官方预编译的 `ONNX Runtime` Linux 二进制依赖 `glibc`。
  * [apps/server/Dockerfile](../apps/server/Dockerfile) 已统一为 `debian:bookworm-slim` 单镜像（内置 `heard`、`ffmpeg`、`heard-onnx-helper` 与经 SHA256 校验的 `/models/silero_vad.onnx`、`/models/cnceleb_resnet34_LM.onnx`），开箱即用，彻底消除 Alpine 与 `Dockerfile.onnx` 双变体维护成本（历史 `:onnx` tag 保留为指向同一镜像的过渡别名）。

### 3.2 L1：洁净代表切片与单切片“子窗离群过滤”

声纹样本质量决定了后续 L2 缝合、L3 匹配与 L4 聚簇的上限，当前由 Go 切片器与 ONNX Helper 共同完成两级净化：

1. **Go 侧洁净代表切片（[slicer.go](../apps/server/internal/voiceprint/slicer.go)）**：
   * **声道隔离去重叠**：`SelectCleanSpans` 仅剔除同声道内的他人重叠区间（双轨 `left` `[我]` 与 `right` `spk_X` 物理隔离，互不裁剪）。
   * **边界内缩与词边界贴齐**：每段净语音两端强制向内缩进 `150 ms`（`SpanBoundaryMarginMs`）避开说话人切换串音；当逐字稿携带有效词级时间戳（`words_json`）时，优先向内贴齐词边界（最大吸附距离 `500 ms`），并过滤掉不足 `2000 ms`（`MinCleanSpanMs`）的碎片段。
   * **目标时长拼接与试听锚点**：按单段时长降序凑齐 `15~30 秒`（`TargetSliceMinMs` ~ `TargetSliceMaxMs`）并经 `ffmpeg` 导出临时 `16 kHz` 单声道 WAV；同时将最长的单段洁净语音记为 `sample_start_ms` / `sample_end_ms`，供草稿与聚类卡片直接试听。
   * **跨设备强对齐专用切片**：对跨设备文本重合的外部单轨会话，`SelectCleanSpansForAligned` 仅截取与双轨左轨 `[我]` 精确对齐的外部语音片段，避免将外部单轨中偶发串标的远端人声混入本人底库。
2. **Helper 侧单切片推理与子窗离群过滤（[embed.py](../apps/server/tools/onnx-helper/heard_onnx_helper/embed.py)）**：
   * **统一解码与上限**：解码为 `16 kHz / 单声道 / float32 [-1, 1]`（单切片硬上限 `180 秒`）。
   * **Silero VAD 净化与时长门槛**：去除静音与底噪并统计有效语音 `speech_ms`；若 `speech_ms < 1500 ms`（`MIN_USABLE_SPEECH_MS`），直接返回 `status: "insufficient_speech"`。
   * **分窗提取（自适应 2D 波形 / 3D Kaldi Fbank 前端）**：有效语音 `<= 12 秒`（`SUBWINDOW_TRIGGER_MS`）整体提取 1 个向量；`> 12 秒` 均分切为 `3~5` 个 `6~10 秒` 子窗分别提取向量（`OnnxSpeakerEmbedder` 自动按模型输入 rank 与静态维度选择原始波形或 80 维 Fbank 布局）。
   * **子窗离群过滤（抗 ASR 偶发串标）**：当子窗数 `n >= 3` 时，计算子窗两两余弦相似度矩阵、每个子窗对其余子窗的均值 `other_means[i]` 及其总体中位数 `med`。凡满足以下任一条件即判为离群子窗剔除（至少保留均值最高的 2 个子窗）：
     * `other_means[i] < med - 0.15`（`OUTLIER_MEDIAN_DROP`）；
     * `other_means[i] < 0.45` 且 `med >= 0.45`（`OUTLIER_ABS_FLOOR`）。
     * 对保留子窗计算两两平均一致性 `consistency`；若 `consistency < 0.35`（`LOW_CONSISTENCY_FLOOR`），返回 `status: "low_consistency"` 跳过入库，否则对保留子窗求均值并 L2 归一化。
   * **质量打分与服务端兜底校验**：Helper 按 `quality_score = 0.45 × min(1, speech_ms/15000) + 0.40 × consistency + 0.15 × energy_score` 输出 `0.0 ~ 1.0` 质量分；`server` 侧强制校验 `model_id` 一致性、`speaker_label` 无越界无重复、`len(vector) == dim`、无 `NaN/Inf`，并执行一次 L2 归一化兜底。

### 3.3 L2：同场跨 ASR 窗口声纹缝合（[window_stitch.go](../apps/server/internal/pipeline/window_stitch.go)）

当单轨或双轨右轨超过单次 ASR 滑窗上限（如 `apps/local-infer` 默认 `10m` 滑窗，或云端单窗上限）时，`transcribeTrackWithWindows` 会将长音轨按静音边界拆为多个窗口分别转写，并为每个窗口的说话人打上窗口命名空间前缀（`w0_spk_0`、`w1_spk_0`、`w2_spk_1`……），防止不同窗口各自的 `spk_0` 撞名。在逐字稿落库之前，`worker` 调用 `stitchMultiWindowSpeakers` 做尽力而为的**同场跨窗声纹缝合**：

* **触发与零侵入降级**：仅当声纹引擎已就绪且存在 `>= 2` 个合法窗口索引（`w<N>_<local>`，拒绝前导零等非法格式）时执行，受 `voiceprint.timeout` 限时约束；任何切片失败、Helper 超时或有效语音不足均静默降级并保留原 `w{i}_spk_X` 标签，绝不阻塞或拖垮主转写。
* **核心算法与三条不变量（`MatchWindowSpeakers`）**：
  1. **样本清洗与按窗顺序建组**：过滤 `speech_ms < 1500 ms` 或无效向量；按窗口序号升序遍历，以首个有效窗口的说话人建立初始分组，每组同时维护不可变的**种子向量（`seedVec`）**与随入组成员增量更新的 L2 归一化**质心（`centroid`）**。
  2. **防链式漂移双门槛**：后续窗口的说话人与已有分组配对时，必须**同时满足** `cosine(sample, seedVec) >= threshold` 且 `cosine(sample, centroid) >= threshold`（阈值沿用 `voiceprint.high_threshold`，默认 `0.72`），综合配对分取 `0.5 × (seedSim + centSim)`，杜绝多窗口首尾缓慢漂移把两个不同人连成同一人。
  3. **同窗严格互斥 + 一对一贪心匹配**：每个分组通过 `occupiedWindows` 强制保证**同一窗口内的两个不同标签永不直接或传递合并**；每个窗口与已有分组按综合分降序做严格一对一贪心匹配（避免为强凑两对擦边匹配而牺牲高置信配对），未配对者开启新分组。
* **段词同步重写**：`ApplyWindowSpeakerStitch` 在保持所有时间戳、原文与置信度完全不变的前提下，同步将 `ASRSegment.Speaker` 与词级 `ASRWord.Speaker` 归并为最早窗口的规范标签，使后续 L3 跨场匹配、LLM 摘要与前端展示看到的都是统一的场内角色。

> **刻意简化与边界**：跨窗缝合采用贪心最高分优先一对一匹配而非全局最大基数二分匹配，以优先保住高置信配对；若个别窗口某人发言过短（`< 1.5s`）无法提向量，该窗口标签会保持未缝合原样，留待后续人工或 L3/L4 处理。

### 3.4 开源声纹模型选型与阶段 0 真实样本标定

全栈严守 **MIT / Apache-2.0 / BSD** 许可证，零 PyTorch 运行时（统一走 `ONNX Runtime`）。官方统一 Docker 镜像已内置经 SHA256 校验的 **`WeSpeaker CN-Celeb ResNet34-LM`**（`/models/cnceleb_resnet34_LM.onnx`，Apache-2.0，256 维，规范 `model_id = "wespeaker-cnceleb-resnet34-lm-v1"`，服务端 schema 初始化会自动将历史旧 ID 幂等迁移至该规范 ID）。用户亦可在上线前使用 [calibrate.py](../apps/server/tools/onnx-helper/calibrate.py) 对个人真实样本（电脑双轨左轨 `[我]` + 录音豆单轨 10~20 段录音）做一次 **阶段 0 离线标定**，或替换为其他 ONNX 模型：

| 候选模型 | 许可证 | 特点与预期定位 |
|---|---|---|
| **`3D-Speaker CAM++`**（中文 / 中英版） | Apache-2.0 | 体积最小（~28 MB）、CPU 极快，日常耳机与清晰会议性价比最高 |
| **`3D-Speaker ERes2NetV2`**（中文大库版） | Apache-2.0 | 体积 ~70 MB，~20 万中文说话人训练，远场录音豆与短语音更稳 |
| **`WeSpeaker` 新大底盘**（`SimAM-ResNet100` / `ResNet293-LM`，VoxBlink2） | Apache-2.0 | 10 万+ 跨语种大库预训练，官方提供 `.onnx`，中英混说与强噪声表现顶尖 |
| **`ReDimNet` / `ReDimNet2`**（ONNX） | Apache-2.0 / MIT | 新一代 2D/1D 混合架构，跨设备域外泛化强，中文场景同台实测验证 |
| **`NVIDIA NeMo TitaNet-Large`**（ONNX 对照） | Apache-2.0 | 经典英文主导声纹模型，作为跨语种对照基准 |

> 因为 `speaker_embeddings` 强绑定 `model_id` 且底层统一走 ONNX，更换模型只需替换 `.onnx` 文件并触发后台重算回填，架构零耦合。

### 3.5 L3 主流程：摘要前 5 秒预匹配、异步门禁与关键联动

```mermaid
sequenceDiagram
    participant P as Server 主流水线
    participant S as L1 洁净切片器
    participant H as 同机 ONNX Helper
    participant M as L3 Go 匹配引擎
    participant DB as SQLite & Web/MCP

    P->>P: 分窗 ASR + L2 跨窗声纹缝合 + 校对
    P->>H: 摘要前同步只读预匹配（超时上限 5s，超时/报错立即降级）
    H-->>P: 高置信命中姓名注入切块与 LLM 摘要上下文（不写库）
    P->>P: 完成摘要/kind 分类 + 跨设备文本重合折叠
    Note over P: 主流水线在此结束，会议已可检索/阅读，不被异步声纹阻塞

    alt kind == media_or_noise
        P-->>P: 跳过声纹入队
    else duplicate_of_session_id != ''
        P->>S: 仅入队 cold_start_self：用跨设备文本强对齐片段为 [我] 冷启动外部设备原型
    else 正常有效会话
        P->>S: 异步派发 voiceprint 任务（复用 jobs 表，不阻断主状态）
        S->>S: 声道隔离去重叠、150ms 内缩 + 词边界贴齐、换算 source_offset_ms 裁出 15~30s 临时切片
        S->>H: 批量调用 helper embed / HTTP Sidecar
        H-->>M: 返回各 speaker_label 的归一化向量与质量分
        S->>S: 立即删除临时音频切片
        M->>DB: 查同 model_id 且 verified=1 底库（排除本场），执行同设备加权 Top-3 匹配
        M->>M: 与 LLM speaker_hints 交叉印证（一致升 hybrid，冲突保留原 LLM 草稿）
        M->>DB: 落库 speaker_embeddings（跨设备均衡淘汰）+ voiceprint_attempts；重算 self_participated；新确认样本触发历史追认
    end
```

必须对齐现有代码库的 **5 个关键联动点**：

1. **摘要前同步 5 秒只读预匹配（`runPreSummarizeVoiceprintMatch`）**：
   * 在切块与调用 LLM 生成纪要前，以短超时（`defaultPreMatchTimeout = 5s`）执行一次只读声纹匹配：跳过已人工绑定、`dismissed` 与历史已拒绝候选，双轨右轨排除本人底库；仅将 `HighConfidence` 命中姓名注入摘要提示词与语义切片显示名，让首版 AI 纪要直接带上真名而非 `spk_0 / spk_1`。超时、无已确认底库或任何错误均静默降级，绝不拖慢或失败主流程。
2. **派单门禁在跨设备折叠与摘要分类之后**：
   * 跳过 `kind == 'media_or_noise'`（播客/视频外放声音）；对 `duplicate_of_session_id != ''` 的已折叠副本仅派发 `stage = 'cold_start_self'`，不做常规他人入库，既省算力又防止主播声音污染未确认声纹池。
3. **双路零录样自动冷启动 `[我]`**：
   * **电脑/耳机信道**：`channel_layout == "dual_me_remote"` 时，左声道 `[我]` 物理 100% 是本人，自动提取向量并以 `verified = 1` 绑定至规范本人记录（`speakers.is_self = 1`），且右轨匹配时强制过滤 `is_self = 1` 样本，防止右轨远端误认本人。
   * **录音豆/外部信道（跨设备文本强对齐）**：当某场外部单轨（含折叠副本或 `±5m` 部分重合的未折叠会话）与电脑双轨重合，且 `dedup.Analyze` 判定某 `spk_X` 与双轨左轨 `[我]` 满足强对齐门槛（`MatchedChars >= 20`、`MatchRatio >= 0.70`，多候选时还需字符数 `>= 2×` 或命中率差值 `>= 0.25`）且未被人工改名/`dismissed`/拒绝本人时，通过 `SelectCleanSpansForAligned` 仅截取对齐语音段提取向量，以 `verified = 1` 写入本人 `offline_bean` 等外部信道原型，并绑定 `resolution_source = 'hybrid'`，直接根治跨设备冷启动痛点。
4. **切片器适配长录音逻辑切片偏移**：
   * 长录音切片共享 `raw_recordings` 单份原件，时间轴通过 `audio_assets.source_offset_ms`、`source_end_ms` 与 `active_spans_json` 映射。代表语音切片器裁剪原音时先将 `transcript_segments` 的会话内时间偏移换算回原录音位置，再执行 `ffmpeg` 裁剪，绝不假定所有资产都从 `0 ms` 开始。
5. **统一本人统计口径与单轨 `self_participated` 防误折护栏（[self_participation.go](../apps/server/internal/db/self_participation.go)）**：
   * `speakers` 通过部分唯一索引 `idx_speakers_single_self` 保证全库仅有一条规范本人记录（`is_self = 1`，默认 `display_name = '我'`），双轨 `[我]` 与单轨认出的本人均指向该记录；统计与检索优先按 `is_self = 1` 归口。
   * **单轨未参与保守判定**：双轨录音无 `[我]` 发言且有远端发言即可判定 `sessions.self_participated = 0`；而单轨/录音豆会话仅在同时满足以下 4 个条件时才允许置 `0`，否则一律保守维持 `1` 防误折：
     1. 当前模型已完成全员有效提取（`voiceprint_attempts.stage = 'done'`；若本场存在未确认说话人未产出有效向量，仅记 `done_partial`）；
     2. 同 `model_id` 下存在至少一条 `verified = 1` 的本人声纹底库；
     3. `self_talk_ms == 0` 且无绑定本人；
     4. 不存在指向 `[我]` 或把 `[我]` 列为竞争候选（冲突 LLM 提示、接近 Top-1 差值 `<= 0.08` 且 `>= 0.50`，或本人得分 `>= 0.55` 且 Top-1 未达 `0.72`）的 `pending_review` `rename_speaker` 草稿。
   * 若人工删除/解绑了最后一个已确认 `[我]` 样本，`RestoreFoldedMonoSessionsWithoutSelfGalleryTx` 会自动把失去本人底库支撑的单轨会话恢复为 `self_participated = 1`。

### 3.6 数据模型与防污染护栏（对齐 `apps/server/internal/db/schema.go`）

遵循扁平化单文件 schema 约定（直接增量维护 `schema.go`），坚持 **5 条数据不变量**：
1. **原始逐字稿不可变**：`transcript_segments.speaker_label` 永不覆写；改名、声纹预绑与撤销均通过 `session_speakers` 映射层完成。
2. **向量强绑定 `model_id`**：匹配强制 `WHERE model_id = ? AND verified = 1`，不同模型向量永不混比。
3. **防漂移（Verified-Only Pool）**：仅人工确认、电脑双轨左轨 `[我]` 或经跨设备文本强对齐确认的 `[我]` 才允许置为 `verified = 1`；自动猜出的结果绝不反哺底库；`ON CONFLICT ... WHERE speaker_embeddings.verified = 0` 确保后续未确认写入绝不覆写已确认样本。
4. **跨设备均衡淘汰（`PruneSpeakerEmbeddingsTx`）**：每人每 `model_id` 上限 `max_samples_per_speaker`（默认 `20`）。超限时按 `source_type` 分桶，**优先从样本数最多的设备桶中淘汰 `quality_score` 最低（其次最早创建）的非当前保留样本**，防止高频电脑双轨样本把稀缺的录音豆/手机样本全部挤出底库。
5. **删除会话不毁底库 & 撤销黑名单防回流**：`speaker_embeddings.session_id` 允许 `NULL`（`ON DELETE SET NULL`），删除旧会话不会连带清空已确认声纹；人工删除/撤销误确认样本时同步写入 `voiceprint_revocations`，防止回填或冷启动重新拉回；仅人工重新显式绑定该说话人时清除撤销记录。

```sql
-- 1. speakers：部分唯一索引 idx_speakers_single_self 确保全库最多一条 is_self = 1 规范本人
--    (id, display_name, is_self, notes, created_at, updated_at)

-- 2. session_speakers 声纹归属字段（沿用 speaker_label 主键列）
--      resolution_source TEXT NOT NULL DEFAULT '' -- 'dual_track' | 'voiceprint' | 'hybrid' | 'manual' | 'dismissed'
--      confidence        REAL NOT NULL DEFAULT 0  -- 0.0 ~ 1.0
--      confirmed_at      TEXT NOT NULL DEFAULT '' -- 非空表示人工、物理双轨或跨设备强对齐确认

-- 3. 声纹向量库（SQLite BLOB + Go 内存余弦比对；session_id 可空避免删会话误伤已确认底库）
CREATE TABLE IF NOT EXISTS speaker_embeddings (
    id              TEXT PRIMARY KEY,
    speaker_id      TEXT REFERENCES speakers(id) ON DELETE SET NULL,
    session_id      TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    speaker_label   TEXT NOT NULL,
    source_type     TEXT NOT NULL,
    model_id        TEXT NOT NULL,
    dim             INTEGER NOT NULL,
    vector_blob     BLOB NOT NULL,
    speech_ms       INTEGER NOT NULL,
    quality_score   REAL NOT NULL,
    verified        INTEGER NOT NULL DEFAULT 0,
    sample_start_ms INTEGER NOT NULL DEFAULT 0,
    sample_end_ms   INTEGER NOT NULL DEFAULT 0,
    created_at      TEXT NOT NULL,
    UNIQUE (session_id, speaker_label, model_id)
);
CREATE INDEX IF NOT EXISTS idx_speaker_embeddings_match
    ON speaker_embeddings (model_id, verified, speaker_id);
CREATE INDEX IF NOT EXISTS idx_speaker_embeddings_unmatched
    ON speaker_embeddings (model_id, verified, session_id)
    WHERE speaker_id IS NULL;

-- 4. 已撤销样本黑名单：防止人工删除/撤销误确认样本后被回填或冷启动重新入库
CREATE TABLE IF NOT EXISTS voiceprint_revocations (
    session_id    TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    speaker_label TEXT NOT NULL,
    model_id      TEXT NOT NULL,
    created_at    TEXT NOT NULL,
    PRIMARY KEY (session_id, speaker_label, model_id)
);

-- 5. 会话级提取尝试记录：用于回填去重与单轨 self_participated 保守判定
--    stage: 'done' | 'done_partial' | 'done_empty' | 'skipped_duplicate'
CREATE TABLE IF NOT EXISTS voiceprint_attempts (
    session_id   TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    model_id     TEXT NOT NULL,
    stage        TEXT NOT NULL DEFAULT '',
    attempted_at TEXT NOT NULL,
    PRIMARY KEY (session_id, model_id)
);
```

> **异步队列复用**：声纹提取与历史回填直接复用 `jobs` 表（`job_type = 'voiceprint'`），并通过部分唯一索引 `idx_jobs_active_voiceprint_session` 保证同一会话同时最多只有一条活跃（`queued` / `processing`）声纹任务，不阻断会话的 `done` 主状态。
>
> **资源估算**：50 位常联系人物 × 每人 20 条 256 维 float32 向量 = 1,000 条向量，总大小仅 **~1 MB**，Go 内存全量扫描耗时 **< 0.2 ms**。

### 3.7 L3 评分公式、三区间决策与事后追认（[matcher.go](../apps/server/internal/voiceprint/matcher.go) / [retroactive.go](../apps/server/internal/voiceprint/retroactive.go)）

* **同设备加权 Top-3 多原型打分（`ScoreGallery`）**：
  * 从同 `model_id`、`verified = 1` 底库中排除本场自身样本（避免已折叠副本解绑后以 `1.0` 自我匹配）；双轨右轨额外排除 `is_self = 1` 样本。
  * 对每位候选人物分别计算全部样本的 Top-K 余弦均值 `allScore`（默认 `TopK = 3`）以及同 `source_type` 样本的 Top-K 余弦均值 `sameScore`。
  * 若该候选人存在同设备样本，按同设备样本充足度线性加权融合：`w = min(len(sameScores), TopK) / TopK`，`blended = w × sameScore + (1 - w) × allScore`，最终得分取 `max(allScore, blended)`——同设备样本足时发挥同信道精度优势，不足或偶发偏低时不低于全设备基线。

* **三区间决策（默认 `high_threshold = 0.72`、`low_threshold = 0.55`、`margin = 0.08`、`MinEnrollableMs = 3000 ms`）**：

| 区间 | 判定条件 | 系统动作 |
|---|---|---|
| **高置信区间** | `best_score >= high_threshold` 且 `best_score - second_score >= margin` 且 `speech_ms >= 3000 ms` 且无 LLM 冲突 | • 命中 `[我]` 且非双轨且开启 `auto_bind_self` 且未被 `dismissed`/拒绝：自动预绑定 `session_speakers`（`resolution_source = 'voiceprint'`，**`verified` 保持 `0`**，随时可人工改回或撤销）<br>• 命中他人：生成高置信 `edit_drafts`（`rename_speaker`，与 LLM 一致时 `source = 'hybrid'`），供一键批量批准 |
| **中置信区间** | `low_threshold <= best_score < high_threshold`（或 `margin` 不足、或 `speech_ms < 3000 ms`、或**与 LLM 姓名推断冲突**） | 写入 `edit_drafts`（`rename_speaker`）待审草稿，附 Top-3 候选人分数、冲突说明与代表试听区间；**与 LLM 冲突时特意保留原 LLM `pipeline` 待审草稿**，让人工同时对照两边建议 |
| **低置信区间** | `best_score < low_threshold` 或 `speech_ms < 1500 ms` | 保留原 `spk_X` 不打扰；若 `speech_ms >= 3000 ms`，以 `verified = 0, speaker_id = NULL` 落库供 L4 聚类与事后追认 |

* **事后历史追认（`RunRetroactiveMatchTx`）**：
  * 当用户在 Web 管理台、API、合并人物或批准草稿中确认某场 `spk_X` 为某人时，服务端将该样本置 `verified = 1` 并立即在同事务内扫描历史同 `model_id` 的未命名样本（`verified = 0 AND speaker_id IS NULL`）；
  * 跳过已有外部人工草稿、已绑定/`dismissed` 或已被人工 `rejected` 同一候选人的目标；
  * 若历史样本已有中置信/低 margin/短语音/冲突的待审声纹草稿，而新样本入库使其跃升为无冲突高置信，则自动**升级替换**旧草稿；并同步重算受影响会话的 `self_participated`。

### 3.8 L4：未命名说话人读时聚类与跨场 LLM 名字聚合推荐（[cluster.go](../apps/server/internal/voiceprint/cluster.go) / [cluster_hints.go](../apps/server/internal/db/cluster_hints.go)）

在早期尚未给常联系人建档时，未命名样本（`verified = 0 AND speaker_id IS NULL`）会分散在多场会议中。L4 通过**零新增持久化表的读时确定性聚类 + 纯 SQL 语义称呼聚合**，把“高频出现但尚未命名的人”聚合展示到 Web 管理台，做到“试听认领一次，追认一片”：

1. **输入筛选与分流（`ListUnmatchedVoiceprintClusters`）**：
   * 拉取当前 `model_id` 下 `verified = 0 AND speaker_id IS NULL`、非 `[我]`、已完成非杂音且未折叠、尚未在 `session_speakers` 绑定/确认/`dismissed` 的样本；
   * 自动排除已有待审 `voiceprint` / `hybrid` 追认草稿的 `(session_id, speaker_label)`（计入 `pending_draft_samples` 引导前往「草稿审阅」Tab，避免两边重复处理）；
   * **刻意保留仅有 LLM `pipeline` 草稿的样本**，使其参与声纹聚簇并在第 3 步汇总跨场名字线索。
2. **读时确定性聚簇与防漂移不变量（`ClusterUnmatchedSamples`）**：
   * **种子优先级**：优先挑选有可试听区间（`sample_end_ms > sample_start_ms`）> 达入库时长（`speech_ms >= 3000 ms`）> `quality_score` 更高 > `speech_ms` 更长 > 时间更新的样本作为聚类种子，确保输出完全确定且代表片段最清晰。
   * **双门槛 + 同场互斥**：采用 `low_threshold`（默认 `0.55`）贪心归簇，严格执行两条不变量：
     * 同一 `session_id` 的两个样本**永不落入同一聚类**；
     * 成员入簇必须**同时满足** `cosine(sample, seed) >= threshold` 且 `cosine(sample, centroid) >= threshold`（综合打分 `0.5 × (seedSim + centSim)`），既杜绝链式漂移，又保证用户认领代表样本后 `RunRetroactiveMatchTx` 能覆盖簇内其余成员。
   * **分组排序**：按覆盖会话数、总有效语音时长降序排列，明确拆分为跨场重复簇（`multi_session_clusters`，默认置顶展示）与仅出现 1 次的零散声音（`singleton_clusters`，界面默认折叠）。
3. **零额外 LLM 调用的跨场名字聚合推荐（`AggregateClusterNameSuggestions`）**：
   * 纯 SQL 分批（每批最多 `200` 成员防 SQLite 变量上限）关联 `edit_drafts`，汇总簇内各成员在各场会议由 LLM 摘要阶段已产出的 `rename_speaker` 候选名（`status IN ('pending_review', 'approved')`，自动剔除 `rejected` 记录以及已确认/`dismissed` 成员）；
   * 按 `COUNT(DISTINCT session_id)`（跨场独立命中场次）降序 → 平均置信度降序 → 最近出现时间降序排序，为每个聚类返回最多 Top-3 `name_candidates` 与首位 `suggested_name`；
   * 即使单场会议里 LLM 只是随口从上下文猜了一次“老王”，跨 3 场声纹聚在一起后就能直接浮现“语义推荐：老王（3 场命中）”，用户在前端试听后点 **一键沿用** 即可确认代表样本并立即触发历史追认。

### 3.9 配置、HTTP API 与 Web 管理台集成（无服务端 CLI）

因服务端保持纯启停进程（无服务端查询/运维 CLI），声纹的日常审阅、聚类认领、底库治理与换模型回填全部收口在静态配置 + HTTP API + 内嵌 Web 管理台（[apps/server/web/src/features/speakers/](../apps/server/web/src/features/speakers/) 与 [apps/server/web/src/features/drafts/](../apps/server/web/src/features/drafts/)）：

* **静态配置（`config.yaml`）**：统一本地 `onnx`（`bin`、`vad_model`、`speaker_model`、`threads`，留空自动探测 `/usr/local/bin/heard-onnx-helper` / `PATH` 与 `/models`）与 `voiceprint` 配置段（`mode: auto|cli|http|disabled`、`endpoint`、`model_id`、`high_threshold`、`low_threshold`、`margin`、`auto_bind_self`、`max_samples_per_speaker`、`timeout`）。
* **核心 HTTP API**：
  * 说话人目录与声纹底库：`GET /api/v1/speakers`、`PATCH /api/v1/speakers/{speaker_id}`、`POST /api/v1/speakers/{speaker_id}/merge`、`GET /api/v1/speakers/{speaker_id}/embeddings`、`DELETE /api/v1/voiceprint/embeddings/{embedding_id}`、`PUT /api/v1/sessions/{session_id}/speakers/{speaker_label}`；
  * 未命名聚类与运维：`GET /api/v1/voiceprint/clusters`、`GET /api/v1/voiceprint/status`、`POST /api/v1/voiceprint/backfill`；
  * 草稿审阅与服务端裁剪试听：`GET /api/v1/drafts`、`POST /api/v1/drafts/{draft_id}/{approve,reject}`、`POST /api/v1/drafts/batch-review`、`GET /api/v1/drafts/{draft_id}/audio-preview`（最长 5s 洁净片段 WAV）、`GET /api/v1/sessions/{session_id}/audio-preview`（最长 10s，自动换算长录音偏移与双轨声道隔离）。
* **Web 管理台声纹治理入口（纯离线极薄原则）**：
  1. **会话详情 → 说话人分布（`#detail-speakers`）**：
     * 展示识别来源与置信度徽章（`物理双轨` / `声纹自动` / `LLM 推断` / `人工确认`）；仅物理双轨 `[我]` 不可改，单轨被声纹预绑为本人的 `spk_X` 仍允许人工纠正或解绑；
     * 改名支持选择已有说话人、快捷「标为我」或新建人物，确认后提示自动生成的历史追认草稿数。
  2. **草稿审阅（`#panel-drafts`）**：
     * `rename_speaker` 卡片展示声纹候选分、`speech_ms` 及与 LLM `speaker_hints` 的冲突高亮提示；
     * 支持卡片内一键试听代表语音片段（`GET /api/v1/drafts/{draft_id}/audio-preview`）与全选/批量批准或拒绝。
  3. **说话人与声纹（`#panel-speakers`）**：
     * 顶部新增 **「待认领的未命名声音」** 区块（标签页带未认领计数徽章）：置顶展示跨场重复声音聚类卡片，支持「换一段听」轮换试听不同场次代表片段、查看跨场「语义推荐」并一键沿用或手动命名（确认后即触发历史追认），零散单次声音默认折叠；
     * 下方为已建档人物名录（置顶规范本人 `is_self = 1`），展示会话数与各设备 `verified = 1` 样本分布，支持改名、合并重复说话人、展开试听并一键撤销误确认样本（写入 `voiceprint_revocations`）。
  4. **任务与同步（`#panel-ops`）**：
     * 任务队列识别 `job_type = 'voiceprint'` 并支持重试；「声纹引擎状态与维护」卡片显示开关、`mode`、当前 `model_id`、Helper 健康探测、已确认/未命名/待回填统计与回填/全量重算按钮。
  5. **统计看板 & 会话筛选联动（`#panel-stats` / `#panel-sessions`）**：
     * 统计看板「我的发言占比」与会话检索 `speaker` 过滤按 `is_self = 1` 统一归口单双轨本人，并提供已有说话人自动补全。

---

## 4. 可选本地重算力推理端（`apps/local-infer`）设计：本地 ASR + 场内说话人分离

当用户希望**省去云端 ASR 费用**或**敏感会议音频不出私网**，且手头有 Apple Silicon Mac（推荐 ≥ 16 GB 统一内存）时，可部署可选组件 `apps/local-infer`（组件内部完整架构见 [`apps/local-infer/docs/architecture.md`](../apps/local-infer/docs/architecture.md)）。

核心边界：**`apps/local-infer` 与任何云端 ASR 站在完全平等的抽象层之后**——被动监听 HTTP 端口，只做无状态的“音频 → 带时间戳文字 + 场内匿名角色 `spk_0 / spk_1`”，不主动连 `apps/server`、不存数据库、不维护声纹底库、不做跨场认人。跨场声纹匹配继续由 `apps/server` 第 3 节的同一套自闭环引擎统一完成，确保切换云端/本地 ASR 时下游行为 100% 一致。

### 4.1 内部处理流水线与分流逻辑

```mermaid
flowchart LR
    Req["POST /v1/audio/transcriptions\n(Bearer Token + multipart 音频 + language + prompt)"] --> Guard["1. 鉴权与流式限额准入\n校验大小/超时/格式；满载 (1+1) 返 503 + Retry-After: 5\n交由 server 退避重试"]
    Guard --> Norm["2. 24 kHz 解码与静音短路\n系统 ffmpeg 解码 24 kHz 单声道 WAV（上限 6 小时）\n峰值 < -78 dBFS 或 < 50 ms 直接短路返回空结果"]
    Norm --> ASR["3. 隔离 MLX Worker 转写与分离\nVibeVoice-ASR-8bit（原生 24 kHz 说话人分离）\n流式重复 token 熔断 + 轻度 penalty 重试 + 截断 JSON 抢救"]
    ASR --> Align["4. 可选词级时间戳对齐\n仅对洁净非占位段降采样 16 kHz 调 Qwen3-ForcedAligner-0.6B-bf16\n单调性校验失败或异常自动无损降级为段级时间戳"]
    Align --> Mode{"5. 按 response_format 输出"}

    Mode -->|"verbose_json\n(如电脑双轨左轨 [我]，无需分离)"| OutPlain["输出 segments + words\n(省略 speaker 字段)"]

    Mode -->|"diarized_json\n(如单轨录音豆 / 电脑双轨右轨)"| OutDiar["按首次出场归一化为 spk_0 / spk_1\n输出 segments (start / end / speaker / text / words)"]
```

**关键设计点**：
* **利用 `response_format` 规范化输出**：对照 [openai_asr.go](../apps/server/internal/provider/openai_asr.go#L231-L238)，`apps/server` 处理电脑双轨左轨（`[我]`，`Diarize: false`）时会发 `response_format=verbose_json`，处理单轨或双轨右轨（`Diarize: true`）时会发 `response_format=diarized_json`。在 `verbose_json` 模式下省略 `speaker` 字段，在 `diarized_json` 模式下按首次出场顺序归一化为 `spk_0 / spk_1 / ...`。
* **默认单遍原生分离 + 可选无损降级词级对齐**：默认 `mlx-community/VibeVoice-ASR-8bit`（MIT）原生 24 kHz 单遍完成转写与场内说话人分离；随后仅对非占位洁净段（跳过 `[Hard Speech]`、`[Unintelligible Speech]`、`[Music]`、`[Silence]` 等且保留原文）在内存中降采样至 16 kHz 并调用 `Qwen3-ForcedAligner-0.6B-bf16` 补齐单调词级时间戳，单段异常无损保留段级时间戳不丢字。
* **严格有界并发、秒级断连强杀与空闲零显存**：固定单槽推理串行 + 默认 `max_queue_size = 1`（吸收双轨左右声道并发，超限直接返回 `503 Service Unavailable` + `Retry-After: 5`）；连续请求期间 MLX Worker 保持热驻留免冷加载，空闲满 `idle_unload_sec`（默认 180 秒）、客户端断连（`499`）或收到 `POST /v1/runtime/unload` 时直接 `SIGKILL` Worker 进程组 100% 归还 GPU 与系统内存（主 FastAPI 控制面常驻仅 `~30 MB` RSS）。
* **零留存隐私边界**：上传音频仅落在请求级临时目录，无论成功、报错还是客户端断连均在 `finally` 无条件删除，推理节点本地不持久化任何原始音频与逐字稿。

### 4.2 与 `apps/server` 的接口契约（顶层 `local_infer:` 一键接入）

`apps/local-infer` 直接实现 [openai_asr.go](../apps/server/internal/provider/openai_asr.go) 消费的 OpenAI 兼容协议；同机部署时 `apps/server` 自动安全探测 `http://127.0.0.1:8090/healthz` 接入，跨机部署只需配置顶层 `local_infer:` 块（或在 Web 管理台「方案配置 → 档位 2」填写）：

```yaml
# apps/server/config.yaml 跨机接入示例
local_infer:
  url: "http://100.x.y.z:8090" # 局域网或 Tailscale/WireGuard 内网地址（无需手拼 /v1）
  api_key: "replace-with-local-infer-secret"
```

#### 1) 健康探测：`GET /healthz`
* 无需触发推理，返回 `200 OK` 及节点运行摘要（含固定服务身份标识 `"service": "heard-local-infer"`，便于 `apps/server` 安全探测与运维监控；关闭词级对齐时省略 `aligner_backend`）：
  ```json
  {
    "service": "heard-local-infer",
    "status": "ok",
    "device": "metal",
    "asr_backend": "mlx/vibevoice/VibeVoice-ASR-8bit",
    "diarizer_backend": "mlx/native",
    "aligner_backend": "mlx/Qwen3-ForcedAligner-0.6B-bf16",
    "models_loaded": false,
    "active_jobs": 0,
    "queued_jobs": 0,
    "max_queue_size": 1,
    "runtime": {
      "backend": "mlx",
      "threads": 0,
      "preload": false,
      "idle_unload_sec": 180,
      "max_upload_bytes": 536870912,
      "upload_timeout_sec": 120,
      "auto_download": true
    }
  }
  ```

#### 2) 转写与场内分离：`POST /v1/audio/transcriptions`
* **鉴权**：`Authorization: Bearer <API_KEY>`（回环免密模式跳过；非回环地址强制校验，密钥不匹配返回 `401 Unauthorized`）。
* **请求格式**：`multipart/form-data`（与 `apps/server` 实际发送字段严格一致）：
  | 字段 | 必填 | 说明 |
  |---|---|---|
  | `file` | 是 | 单轨音频流（WAV / Ogg Opus / WebM / M4A / MP3 / FLAC；长录音已由 `server` 切分并默认按 10 分钟滑窗发往 `local-infer`） |
  | `model` | 否 | 兼容 OpenAI SDK 的模型标识，如 `heard-local-infer`（本节点始终使用已配置的 MLX 模型） |
  | `response_format` | 否 | 仅支持 `verbose_json`（默认，仅转写）与 `diarized_json`（开启场内说话人分离）；传其他值返回 `400` |
  | `language` | 否 | 语言代码（如 `zh`、`en`，留空或 `auto` 表示自动检测中英混说） |
  | `prompt` | 否 | `apps/server` 透传的个人热词表（经清洗去重，上限 256 词 / 4096 字符），原生透传为 VibeVoice-ASR 的 `hotwords` |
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
  * `400` / `413` / `415`：参数非法、请求体超限（或解码后音频超过 6 小时硬上限）、不支持格式（不可重试，快速失败避免反复重传）；
  * `401`：Token 校验失败（不可重试）；
  * `408`：客户端上传流超时（可重试）；
  * `499`：客户端提前断连，服务端立即中止当前解码或强杀 MLX Worker 并清理临时目录；
  * `503`：推理槽与 FIFO 等待队列满载（附 `Retry-After: 5`，可重试，`apps/server` 自动退避重排）；
  * `500`：解码或推理内部异常（可重试，返回 OpenAI 兼容 `{"error": {"message": "...", "type": "..."}}`）。

#### 3) 手动释放空闲模型内存：`POST /v1/runtime/unload`
* **鉴权**：与 `/v1/audio/transcriptions` 相同；空闲时立即 `SIGKILL` Worker 进程组归还全部 GPU/内存并返回 `200 {"status": "ok", "unloaded": true|false}`，有任务在途时返回 `409 Conflict`。
* **与 `apps/server` 治理联动**：`apps/server` 提供 `POST /api/v1/ops/local-infer/{pause,resume,unload}` 与 Web/Desktop 按钮，支持 SQLite 持久化暂停本地推理调度、无竞态中止在途任务并触发远程显存释放。

* **超时与性能约束**：
  * `apps/server` 对接 `local-infer` 默认采用 **10 分钟滑窗切分与跨窗说话人拼接**（`DefaultLocalInferMaxWindow = 10m`），单次 ASR HTTP 超时默认 **10 分钟**（`DefaultLocalInferASRTimeout = 10m`）。
  * Apple M1 Max (64 GB) 实测：`VibeVoice-ASR-8bit` 处理 8 分钟多说话人会议耗时 **86 秒**（RTF `0.18×`）、20 分钟单遍直出 **242 秒**（RTF `0.20×`）；16 GB 统一内存机型可选 `VibeVoice-ASR-4bit`（8 分钟 **63–66 秒** / RTF `0.13×`），远低于 10 分钟单窗超时门槛。

### 4.3 落地推理栈与历史演进对照（默认全宽松商用友好许可证）

`apps/local-infer` 当前采用 **极简 Python（`uv` + FastAPI + 隔离 `mlx-audio` Worker 子进程，全栈 MIT / Apache-2.0 / BSD，零 ONNX）**，详见 [apps/local-infer/README.md](../apps/local-infer/README.md) 与 [apps/local-infer/docs/architecture.md](../apps/local-infer/docs/architecture.md)：
* **主转写 + 原生场内说话人分离**：默认 `mlx-community/VibeVoice-ASR-8bit`（~9.5 GB，MIT，可选更轻量的 `4bit` ~5.7 GB）—— 24 kHz 单遍转写并原生输出场内说话人边界，内置流式重复 token 熔断、轻度 penalty 重试与截断 JSON 抢救。
* **可选词级对齐**：`mlx-community/Qwen3-ForcedAligner-0.6B-bf16`（~1.75 GB，Apache-2.0）—— 仅对洁净非占位段按 `<= 110 s` 在内存中重采样至 16 kHz 后运行强制对齐，校验词级单调性，单段异常无损降级为段级时间戳；设 `models.aligner_model: ""` 可禁用。
* **VAD 与跨场声纹职责边界**：Silero VAD 与 WeSpeaker 跨场声纹已完全收口在 `apps/server` 侧（`tools/onnx-helper`），`apps/local-infer` 彻底零 ONNX。

> **历史演进与淘汰备选记录**（保留供背景对照）：早期第一版曾采用 `handy-computer/transcribe.cpp v0.6.0` C-ABI 动态库固定三模型栈；第二版曾采用 Rust 薄守护进程托管 `CrispStrobe/CrispASR v0.8.61` GGUF 子进程，但在 Apple Silicon 上受限于 `ggml` 单步解码速度（~6–7 tok/s，8 分钟音频需 12+ 分钟），现已由原生 Apple MLX + `mlx-audio` 隔离 Worker 替代（提速 7～10×，代码精简约 90%）；`FunASR` / `3D-Speaker` / `pyannote` 因依赖重型 PyTorch 运行时或门禁 Token 未采用。

### 4.4 部署拓扑与故障降级矩阵

| 部署形态 | 网络连接方式 | 适用场景 | 优点 / 代价 |
|---|---|---|---|
| **拓扑 A：同机 / 同局域网直连** | `http://127.0.0.1:8090` 或局域网 IP | `server` 与 `local-infer` 均跑在家里 Apple Silicon Mac / 内网环境 | 延迟最低、零公网流量、配置最简（同机免配置自动探测） |
| **拓扑 B：公网 VPS + 家庭机器私有组网（推荐跨网）** | Tailscale / WireGuard 内网隧道直连 `http://100.x.y.z:8090` | `server` 在公网低配 VPS 7×24 收录与对外提供 MCP，家里 Apple Silicon Mac 跑 `local-infer` | 无需开家庭公网端口、端到端加密、复用 `openai_compat` 零代码改造；代价是需在两端安装 Tailscale/WireGuard |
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
2. **`apps/local-infer` 平台边界与后续评估**：
   * 当前 MLX 栈已在 Apple Silicon（M1 Max Metal）完成 8 分钟 / 20 分钟多说话人会议基准（`8bit` RTF `0.18–0.20×`，`4bit` RTF `0.13–0.15×`，远低于 `server` 10 分钟单窗超时门槛）；该栈原生依赖 Apple MLX 仅支持 macOS Apple Silicon，Linux / Windows 环境建议通过 `apps/server` 对接云端 ASR 或外部 OpenAI 兼容 ASR 服务。
