# `apps/local-infer` 组件架构说明

本文面向维护或扩展 `apps/local-infer` 的开发者、与本节点对接的 `apps/server` 维护者，以及关注资源占用与故障恢复的部署运维者。

---

## 利益相关方与关注点

| 读者角色 | 核心关注点 | 对应章节 |
|---|---|---|
| **`apps/server` 维护者** | 调用方向、协议边界是什么？为什么只做转写和场内分离而不做跨场认人？服务端收到的 `503` / `499` / 降级表现如何？ | [1. 系统上下文与严格边界](#1-系统上下文与严格边界)、[4. 并发控制、排队与取消机制](#4-并发控制排队与取消机制) |
| **部署与运维者** | 空闲时占多少内存、GPU 显存能否真正归还？多实例共享临时目录会不会互删文件？机器性能底线和限制在哪？ | [2. 进程隔离与模块分解](#2-进程隔离与模块分解)、[6. 实测资源与已知限制](#6-实测资源与已知限制) |
| **`apps/local-infer` 维护者** | 音频怎么从 HTTP 进来到输出 `spk_0 / spk_1`？没有词级对齐器怎么切准亚秒级短插话？为什么用子进程隔离和固定三模型栈？ | [2. 进程隔离与模块分解](#2-进程隔离与模块分解)、[3. 端到端音频推理流水线](#3-端到端音频推理流水线)、[5. 关键架构决策与权衡](#5-关键架构决策与权衡) |

> 本文聚焦结构、机制与决策理由。部署步骤请见 [使用与部署操作指南](usage.md)，参数与 HTTP 契约请见 [配置与 HTTP 接口参考](configuration.md)，编译与测试步骤请见 [开发与构建指南](development.md)。

---

## 1. 系统上下文与严格边界

`heard-local-infer` 是一个**被动监听 HTTP 端口、无状态、零持久化、零音频留存**的本地重算力推理服务。它只站在 `apps/server` 的 `openai_compat` 转写接口之后，与云端 ASR 处于完全平等的抽象层。

### 图 1：系统上下文图（`apps/local-infer` 与周边组件）

```mermaid
flowchart LR
    Server["apps/server\n(Go 主服务 / openai_asr.go)"]
    Infer["heard-local-infer\n(Rust 本地推理节点)"]
    FFmpeg["系统 ffmpeg\n(按需解码子进程)"]
    Native["libtranscribe v0.6.0\n(Metal / CUDA / Vulkan / CPU)"]
    Models[("本地缓存目录\n3 个 GGUF 模型 + 原生库")]
    Remote["HuggingFace / 镜像站 & GitHub Releases\n(仅首次自动拉取时访问)"]
    Probe["健康探针 / 运维人员"]

    Server -->|"主动发起 POST /v1/audio/transcriptions\n(HTTP/1.1 + Bearer Token + multipart 音频)"| Infer
    Infer -->|"返回 200 JSON (text + segments + spk_0/spk_1)\n或 4xx/5xx/503 错误"| Server
    Probe -->|"GET /healthz (无鉴权)"| Infer
    Infer -->|"非 16kHz PCM16 WAV 时调用\n(stdio 管道流式取 f32le)"| FFmpeg
    Infer -->|"子进程内通过 libloading 加载并调用 C ABI"| Native
    Infer -->|"读取或原子写入缓存文件"| Models
    Infer -.->|"可选：auto_download=true 且本地缺失时\n纯 HTTP 直链下载"| Remote
```

### 职责边界

- **负责**：
  1. **前置语音活动检测（VAD）与有界切块**：使用 `silero-vad-v6.2-F32.gguf` 压制静音和环境底噪幻觉，对外开放常驻内存受控（5 分钟窗 + 2 秒重叠，支持 8–24 小时 `.ogg`）的 `POST /v1/audio/vad`，并将转写语音打包为有界分块。
  2. **双语热词转写**：使用 `Qwen3-ASR-1.7B-Q8_0.gguf` 输出带标点与大小写的中文/中英混说逐字稿，并将客户端透传的热词清洗后注入模型词表（支持多行/引号/转义保留 `,`/`;`，上限 256 词 / 4096 字符）。
  3. **场内说话人分离与轮次对齐**：仅在 `response_format=diarized_json` 时运行 `Nemotron 3 Diarization BF16`（最多 8 人），对跨说话人分段按 10ms 轮次中点直切重转写（跳过极短空切片不坍缩整段），输出按首次出场顺序编号的匿名角色 `spk_0 / spk_1 / ...`。
  4. **无状态声纹向量提取**：通过 `POST /v1/audio/speaker-embeddings` 使用 Rust 原生 `ort`（`load-dynamic`）加载纯 Apache-2.0 `WeSpeaker` ONNX 模型（自动适配 3D Kaldi 80 维 Fbank / 2D 原始波形），复用原生 Silero VAD 提纯与子窗离群过滤输出 L2 归一化向量（不维护声纹底库）。
  5. **资源治理、优雅停机与零留存**：按需分模块懒加载（VAD/声纹不拉起 2.4 GB ASR 权重）、父子进程私有 PCM 临时文件传递消除 2× 内存峰值、空闲彻底退出子进程归还 GPU/RAM、优雅停机统一返回可重试 `503 + Retry-After`（绝不返回 `499`）、启动清扫孤立 `.part.*` 文件及请求级临时目录无条件删除。
- **明确不负责**：
  - 不主动连接 `apps/server`，不拉取任务队列；
  - 不读写 `apps/server` 的 SQLite 数据库，不落盘保存任何用户音频或逐字稿；
  - 不维护跨场声纹底库，不做跨场认人（跨场声纹提取与多原型匹配由 `apps/server` 自闭环完成，详见系统级文档 [docs/local-infer-architecture.md](../../../docs/local-infer-architecture.md)）。

---

## 2. 进程隔离与模块分解

`heard-local-infer` 采用**单二进制双角色进程隔离**模型：用户启动的 HTTP 主进程永远不加载 `libtranscribe` 或任何 GPU 驱动；真正持有模型权重和 GPU 上下文的是按需拉起的同二进制 `--internal-worker` 子进程。

### 图 2：进程隔离与内部模块分解图

```mermaid
flowchart TD
    subgraph Parent["HTTP 主进程 (heard-local-infer，零 GPU 驱动接触，待机 ~7.7 MB RSS)"]
        Main["main.rs\n配置校验 (失败退 2) + 先绑 TCP 端口 + 信号处理"]
        Srv["server.rs\nBearer 鉴权 / FifoLimiter / 流式上传 / TCP 断连探针 / /healthz"]
        AudioMod["audio.rs & hotwords.rs\n格式双校验 / 原生 WAV 直读 / 可取消 ffmpeg / 热词清洗"]
        Coord["engine.rs (GpuWorkerEngine)\n单协调线程 / 独立 RwLock 健康快照 / 180s 空闲卸载计时"]
        Tmp[("实例隔离临时目录\ninst-uuid/.lock + req-uuid")]
    end

    subgraph Child["推理子进程 (同二进制 --internal-worker，按需拉起，空闲 180s 彻底退出)"]
        WorkerLoop["engine.rs (run_internal_worker_stdio)\n收帧线程 (Job / Cancel / Shutdown) + 单线程顺序执行"]
        PipeMod["pipeline.rs\nVAD 分块打包 / 重叠去重 / 10ms 轮次对齐重转写 / JSON 净化"]
        Rt["engine.rs (TranscribeCppRuntime) + ffi.rs\nlibloading 加载 / 12 结构体 ABI 校验 / abort 回调跳板"]
        Dl["download.rs\n本地 HF 缓存复用 / 纯 HTTP 直链下载 / 原子落盘"]
    end

    Main --> Srv
    Main --> Coord
    Srv --> Tmp
    Srv --> AudioMod
    AudioMod -->|"私有 0600 PCM 临时文件路径 + 元数据"| Coord
    Coord -->|"stdin 匿名管道 (HLIF 控制帧: Init / Job+pcm_path / VadChunk / SpeakerEmbeddings / Cancel / Shutdown)"| WorkerLoop
    WorkerLoop -->|"stdout 匿名管道 (HLIF 控制帧: InitOk / JobOk / VadOk / SpeakerEmbeddingsOk / JobCancelled / Err)"| Coord
    WorkerLoop --> PipeMod
    PipeMod --> Rt
    Rt --> Dl
```

### 进程间通信与隔离关键设计

1. **零污染二进制 IPC 协议（`HLIF` 帧）与私有临时文件 PCM 交接**：
   - 父子进程间通过标准匿名管道（`stdin` / `stdout`）交换控制帧（`4 字节魔数 "HLIF"` + `u32 JSON 长度` + `u32 附带样本数` + `JSON 元数据`）。大段 16 kHz f32 PCM 通过 `inst-<uuid>/req-<uuid>/` 下的私有 `0600` 临时文件交接，父进程仅持 ~64 KiB 流式缓冲，子进程按需一次读入，彻底消除父进程 + 管道 + 子进程的 2× 内存峰值。
   - 在 Unix 平台上，子进程启动后立即用 `dup(STDOUT_FILENO)` 保存 IPC 管道句柄，再将 `fd 1` 重定向到 `STDERR_FILENO`（`dup2`），防止底层 C++ 推理库或 GPU 驱动偶发 `printf` 输出污染二进制帧流。
2. **专用非阻塞写线程与异常收尸**：
   - 父进程为子进程 `stdin` 配备独立写线程（`worker-ipc-write`），即使子进程卡死导致管道缓冲区写满，协调线程仍可即时响应客户端断连或 `SIGTERM` 并强杀子进程。
   - 独立读线程（`worker-ipc-out`）在子进程异常退出时主动向协调线程发送 `ChildExited`，确保空闲期也能立即回收僵尸进程并将 `/healthz` 的 `models_loaded` 重置为 `false`。
3. **无锁阻塞的 `/healthz` 快照**：
   - `GpuWorkerEngine` 用独立的 `RwLock<HealthEngineSnapshot>` 缓存设备类型、模型文件名、`voiceprint_dim` 与真实加载态 `models_loaded`（空懒加载子进程不虚报 `true`）；`/healthz` 只读该快照和 `FifoLimiter` 计数，永远不等待 GPU 推理锁。
4. **启动顺序保护与锁感知清扫**：
   - `main.rs` 严格按「校验配置 → **先绑定 TCP 监听端口** → 锁感知清扫 `cache_dir` 孤立 `.part.<32-hex>` → 初始化 `InstanceTempRoot` → 启动引擎」的顺序执行。若同一端口已有实例运行，重复启动会在触碰临时目录或加载模型前立即退出，避免干扰在跑实例。

### 代码模块与职责接缝

| 模块 | 核心职责 | 公开抽象/接缝 |
|---|---|---|
| `src/config.rs` | 合并 CLI > `LOCAL_INFER_*` > YAML > 默认值；`deny_unknown_fields` 与数值有限性校验，错误统一返回退出码 `2` | `Config::load` / `Config::from_sources` |
| `src/server.rs` | HTTP/1.1 服务、Bearer SHA-256 常量时间鉴权、`FifoLimiter` 准入与排队、可中断流式落盘、非阻塞 TCP `peek` 断连探针、`503` 优雅停机、`/v1/audio/{transcriptions,vad,speaker-embeddings}` | `build_router` / `serve_with_shutdown` / `FifoLimiter` |
| `src/audio.rs` | 7 种音频扩展名与 MIME 双校验（含 `.webm` / `audio/webm`）；16 kHz PCM16 纯 Rust 直读与流式落盘；可取消异步 `ffmpeg` 回退；5 分钟分块 VAD 流式解码（绕过 6 小时上限）；声纹切片 120s 上限与 `peak < 1e-6` 静音标记 | `validate_media_type` / `decode_audio_16k_mono_to_file_bounded_async` / `stream_audio_16k_chunks_async` |
| `src/hotwords.rs` | 多行/引号/转义感知热词切分、剥离控制字符与 `<\|...\|>` 特殊标记、ASCII 忽略大小写 / CJK 精确去重、`<= 256` 词且 `<= 4096` 字符截断 | `parse_hotwords` |
| `src/engine.rs` | `InferenceService` 实现（`GpuWorkerEngine`）、同二进制 `--internal-worker` 生命周期管理、私有 PCM 文件 IPC 与按需分模块懒加载 `TranscribeCppRuntime` | `InferenceService` / `GpuWorkerEngine` / `run_internal_worker_stdio` |
| `src/voiceprint.rs` | Kaldi 80 维 Fbank、`ort`（`load-dynamic`）Apache-2.0 `WeSpeaker` 推理（2D/3D 自动前端）、Silero VAD 提纯、子窗离群过滤、L2 归一化与质量分 | `OnnxSpeakerEmbedder` / `compute_fbank_80` / `process_slice_waveform` |
| `src/pipeline.rs` | 静音短路、VAD 有界分块打包、重叠文本去重、Nemotron 10ms 帧网格归属、跨说话人直切重转写（跳过 `<= 300ms` 空微片段）与最终 JSON 规范化 | `BackendRuntime` / `run_transcription_pipeline` |
| `src/ffi.rs` | `libloading` 运行期加载 `libtranscribe`、`contract.json` 校验、12 个 C 结构体 size/align 校验与 `transcribe_init_backends` | `TranscribeLib::load_from_path` |
| `src/download.rs` | 锁感知 `.part.<32-hex>` 启动清扫、本地 HF 缓存探测、GGUF/ONNX/ONNX Runtime 原子下载与默认 WeSpeaker 固定 SHA-256 校验 | `sweep_orphan_part_files` / `resolve_vad_assets` / `ensure_voiceprint_onnx` / `ensure_onnxruntime_library` |

---

## 3. 端到端音频推理流水线

单条合法音频在获取执行槽位后，按以下流水线完成转写与可选的场内说话人分离。

### 图 3：端到端音频推理流水线图

```mermaid
flowchart TD
    In["已落盘上传音频 + 请求参数\n(response_format / language / prompt)"] --> Decode["1. 流式音频解码落盘 (audio.rs)\n16kHz PCM16 WAV 纯 Rust 直写 / 其他经可取消 ffmpeg\n直接写入私有 0600 pcm.f32 并立即删上传原件\n(父进程仅占 ~64 KiB; /transcriptions >6h 返 413,\n/vad 支持 8–24h 分块流式, /speaker-embeddings 单片 <=120s 返 422)"]
    Decode --> Gate{"2. 静音门控\n(peak < 1e-6 或含非有限值?)"}
    Gate -->|"是（纯零/异常静音）"| Empty["在父进程直接短路返回\nsegments: [] (不拉起推理子进程)"]
    Gate -->|"否（有效音频）"| Worker["3. 按需拉起/复用 --internal-worker\n按能力懒加载 GGUF (mmap, ~0.25~0.36s)"]
    Worker --> VAD["4. Silero VAD v6.2 + 有界分块打包\n• VAD 语音检测 (上限 max_chunk_sec=28s)\n• 合并间隔 <= 3.0s 的相邻语音段\n• 超长连续独白按 28s 窗 + 1.5s 重叠切分"]
    VAD -->|"0 个语音块"| Empty2["直接返回 segments: []"]
    VAD -->|"N 个语音块"| ASR1["5. 初遍 Qwen3-ASR 1.7B 转写\n• 注入 <=256 热词 / <=4096 字符 (INVALID_ARG 自动无热词重试)\n• 滑窗重叠区执行词边界后缀-前缀去重"]
    ASR1 --> Mode{"6. 按 response_format 分流"}

    Mode -->|"verbose_json (默认)\n如电脑双轨左轨 [我]"| Final["8. 输出净化与规范化\n• 合并 <=0.8s 同说话人短停顿 (上限 30s)\n• ASCII 感知中英空格拼接\n• 钳位时间戳 (ms 精度) 与有限置信度\n• diarized_json 按首次出场编为 spk_0/spk_1"]

    Mode -->|"diarized_json\n如录音豆单轨 / 双轨右轨"| Diar["7A. Nemotron 3 场内说话人分离 (最多 8 人)\n• 投射到 10ms 帧网格解决重叠说话\n• 重叠处优先保留较短轮次 (保护短插话)\n• 异常或 0 轮次时降级为 spk_0 保留初稿"]
    Diar --> Split{"7B. 检查每条初遍分段内\n有效说话人轮次数 (重叠 >= 0.10s)"}
    Split -->|"仅 1 位说话人"| Direct["直接赋予该说话人\n无需重转写"]
    Split -->|"含 >= 2 位说话人"| ReASR["7C. 轮次中点直切 PCM 重转写\n• 按相邻轮次中点切 16kHz PCM (跳过 <0.08s)\n• 直接调用 Qwen3-ASR (严禁二次过 Silero VAD)\n• 跳过 <=300ms 空微片段防 28s 多人坍缩\n• >300ms 空片或报错则整段回退为初稿 + 主导说话人"]
    Direct --> Final
    ReASR --> Final
```

### 流水线中的 4 个关键保护机制

1. **纯零静音零开销短路**：
   - `peak < 1e-6` 或含 `NaN/Inf` 的异常音频在父进程 `GpuWorkerEngine` 阶段直接返回空结果，不会触发 `--internal-worker` 拉起或模型下载/加载。而有低电平环境底噪（如 `-54 dBFS` 60 Hz 交流声）的音频会交由 Silero VAD 过滤，同样输出 `segments: []`（零幻觉）。
2. **滑窗去重防误删否定词**：
   - 当超长连续独白触发 `1.5s` 滑窗重叠时，`dedupe_overlap_text` 按 ASCII 整词与 CJK 单字切分匹配单元，只在完整边界去重（不会把 `test` 和 `testing` 切碎）。仅当硬切窗把首个 ASCII 词截成后缀残片（如 `... MLX Whisper` + `X Whisper ...`）且后续至少匹配 2 个单元时才跳过该残片，避免误删“同意 / 不同意”“do it / never do it”这类前缀否定词。
3. **跨说话人重转写严禁二次 VAD 与微片段保护**：
   - Nemotron 已经确认有人的轮次切片常见 `0.4s ~ 0.9s`（如“同意。”“好的。”），直接送入 `run_asr` 绝不重跑 Silero VAD，防止因缺乏前后文静音窗口而吞掉短插话。
   - 若极短微片段（`<= 300ms`，如 `0.15s` 喘息/停顿）重转写为空，仅跳过该微片段而不坍缩整段 28s 多人对话；若较长轮次（`> 300ms`）解码为空、全部子片均为空或触发 ASR 报错，则整段回退到初遍完整转写并标为主导说话人，确保返回 `200 OK` 时绝不静默丢字。
4. **热词与异常输出降级**：
   - 若 Qwen3-ASR 因生僻热词返回 `INVALID_ARG`，运行时自动去掉热词对该分块重试一次；若命中截断或复读保护码（`OUTPUT_TRUNCATED` / `OUTPUT_REPETITION`），记录告警并保留已产出的部分文本，不让整场长录音失败。

---

## 4. 并发控制、排队与取消机制

底层 `transcribe.cpp` `v0.6.0` 的同一模型/后端实例不支持多线程并发计算。服务通过两层协同实现「**吸收电脑双轨并发、拒绝超载堆积、断连立即止损、优雅停机返回可重试 `503`、临时文件零残留**」。

### 图 4：并发准入、FIFO 排队与全链路断连/停机取消时序图

```mermaid
sequenceDiagram
    participant C as 客户端 (apps/server)
    participant H as HTTP 接入层 (server.rs)
    participant L as FifoLimiter (1 active + 1 queue)
    participant D as 音频解码 (audio.rs)
    participant E as GpuWorkerEngine (父协调线程)
    participant W as --internal-worker (子进程)

    C->>H: POST /v1/audio/transcriptions (或 /vad, /speaker-embeddings)
    H->>H: 1. 鉴权 (401) -> 停机检查 (503) -> Content-Length (413) -> multipart (415)
    H->>L: 2. try_admit() 前置总准入 (上限 1 + max_queue_size)
    alt 已达总容量上限 (例如第 3 路并发)
        L-->>H: QueueFull
        H-->>C: 503 Service Unavailable + Retry-After: 5 (不建临时目录/不收流)
    else 准入通过 (持 AdmissionPermit)
        H->>H: 3. 建 req-uuid 临时目录并可中断流式落盘 (停机即时返 503 + Retry-After)
        H->>L: 4. acquire_active() 获取执行槽位或进入 FIFO 队列
        Note over H,L: 排队期间音频仅在磁盘，不解码不占大内存；每 15ms 监测 shutdown_flag 与 TCP peek
        alt 排队途中或晋升瞬间触发停机 / 客户端断连
            L-->>H: ServerShutdown -> 503 + Retry-After: 5 / ClientDisconnected -> 499
            H-->>C: 503 (停机) 或 499 (客户端断连)，Drop 自动删 req-uuid
        else 获得 ActivePermit
            H->>D: 5. 流式解码写入私有 pcm.f32 (立即删上传原件; 断连/停机即时 kill & reap ffmpeg)
            H->>E: 6. 提交 Job (移交 ActivePermit 与 RequestTempDir 守卫)
            E->>W: 7. 通过 HLIF 管道发送控制帧 + pcm_path
            alt 推理途中收到 SIGTERM 优雅停机
                H->>E: 置位 shutdown_flag + cancel
                E->>W: 发送 Cancel / 强杀回收子进程
                E-->>H: 释放 ActivePermit 并清理 req-uuid
                H-->>C: 503 Service Unavailable + Retry-After: 5 + Connection: close
            else 推理途中客户端主动断连
                H->>E: 置位 cancel AtomicBool
                E->>W: 发送 Cancel 帧 (800ms 宽限期后 force_kill_and_reap)
                E-->>H: 释放 ActivePermit 并清理 req-uuid
                H-->>C: 499 Client Closed Request
            else 推理完成
                W-->>E: JobOk (响应 + 真实 models_loaded 状态)
                E-->>H: 返回结果并释放 ActivePermit
                H-->>C: 200 OK JSON
            end
        end
    end
```

### 并发与容错核心不变量

1. **前置总准入防止内存与磁盘打爆**：`try_admit()` 在创建请求临时目录和读取上传流**之前**就原子扣减 `1 + max_queue_size` 总名额。默认 `1 + 1` 正好无损吸收 `apps/server` 对电脑双轨录音同时发出的左轨（`verbose_json`）和右轨（`diarized_json`）请求；第 3 路请求不会占磁盘也不挂起，立即收到 `503` 与 `Retry-After: 5` 交由服务端退避重放。
2. **全阶段 15ms 断连探测 + 晋升竞态防护**：接受 TCP 连接时用 `try_clone_to_owned` 复制非阻塞探测套接字（Unix `AsFd` / Windows `AsSocket`），通过 `peek(1)` 在上传、FIFO 排队、晋升瞬间（`yield_now()` 后二次复检）、异步 `ffmpeg` 解码及 GPU 推理全阶段监听 `FIN` / `ECONNRESET`。
3. **`ActivePermit` 生命周期与底层彻底绑定**：`ActivePermit` 被移交进 `TranscribeJob`，只有在推理正常结束、或者中止回调返回 / 超时 `800ms` 强杀并 `wait()` 回收子进程之后才会释放，彻底杜绝两个请求重叠触碰同一 GPU 资源或过早清理正在被 `ffmpeg` 读取的临时文件。
4. **多实例临时目录锁隔离**：服务启动时在 `server.temp_dir` 下创建 `inst-<uuid>/`（权限 `0700`）并持独占 OS 文件锁（Unix `flock` / Windows `share_mode(0)`）。启动清扫只删除锁已释放的崩溃残留 `inst-*` 目录，多实例共存时互不干扰。

---

## 5. 关键架构决策与权衡

### 决策 1：锁定单一 `transcribe.cpp v0.6.0` 三模型 GGUF 栈 + 运行期 `libloading`

- **决定了什么**：不通过 `build.rs` 静态编译 C++/CUDA，也不做多推理后端插件框架；运行时通过 `libloading` 加载官方 `transcribe-native-0.6.0-*` 动态库，运行固定的 `Silero VAD v6.2` + `Qwen3-ASR 1.7B Q8_0` + `Nemotron 3 Diarization BF16` 三模型流水线。
- **回应的关注点**：部署极简、跨平台零 C++/CUDA 编译工具链门槛、全栈商用友好宽松许可证（`MIT / Apache-2.0 / BSD / OpenMDW-1.1`）。
- **约束与假设**：推理节点具备约 2.5 GB 磁盘缓存空间；个人场景更看重中文/中英混说准确率、热词命中与开箱即用，暂无动态切换不同 ASR 引擎的强需求。
- **备选方案与未选原因**：
  - *Python + PyTorch（FunASR / pyannote）*：运行时体积庞大、依赖链脆弱，`pyannote` 还涉及 HuggingFace 门禁协议与复杂环境管理。
  - *`build.rs` 静态编译 `ggml`*：会把 CMake、Metal Shader 编译器、数 GB CUDA Toolkit 或 Vulkan SDK 强加给每个构建机和 CI 环境。
  - *运行期 `libloading` 的代价与缓解*：存在 ABI 漂移风险，因此在 `ffi.rs` 中强制三道校验（`contract.json` 版本与 `PUBLIC_HEADER_HASH`、`transcribe_version()`、12 个 FFI 结构体 size/align），不匹配直接拒绝加载。

### 决策 2：同二进制 `--internal-worker` 子进程隔离实现空闲内存归还

- **决定了什么**：HTTP 守护进程不直接加载 `libtranscribe`；收到首条非静音音频时拉起同二进制 `--internal-worker` 子进程加载模型，空闲满 `server.idle_unload_sec`（默认 180 秒）后终止并回收子进程。
- **回应的关注点**：个人 Mac 日常还要跑其他工作软件，不能让本地推理服务在不开会时长期占用数 GB 统一内存或显存。
- **约束与假设**：模型权重在 SSD 上通过 `mmap` 加载仅需约 `0.25 ~ 0.36s`，冷启动开销远低于单次会议转写耗时（数秒至数十秒）。
- **备选方案与未选原因**：
  - *单进程内 `transcribe_model_free` + `dlclose`*：在 macOS Metal / CUDA / Vulkan 驱动下，驱动常驻页、着色器管线缓存与 `libmalloc` 内存池往往不会在 `free` 后立刻归还操作系统，且反复 `dlclose`/`dlopen` GPU 动态库容易触发驱动崩溃。退出独立子进程是唯一能 100% 确定性归还全部内存且隔离 C++ 崩溃的机制。

### 决策 3：Nemotron 10ms 轮次对齐重转写，且严禁对短切片二次过 VAD

- **决定了什么**：初遍按 Silero VAD 自然语音块跑 Qwen3-ASR；仅在 `diarized_json` 模式下运行 Nemotron 3 场内分离，对覆盖 `>= 2` 位说话人的分段按 10ms 轮次中点直切 PCM 重跑 Qwen3-ASR，且跳过二次 VAD。
- **回应的关注点**：`Qwen3-ASR 1.7B` 中文/中英混说和热词能力极强，但不原生输出词级时间戳；会议中常见 0.4~0.9 秒的短插话（“同意”“好的”）需要准确切分到对应说话人。
- **备选方案与未选原因**：
  - *外挂 `Qwen3-ForcedAligner` 词级强制对齐*：增加额外模型显存占用，且会引入 80ms 粗粒度符号粘连与单次时长上限限制；而 `apps/server` 仅消费段级 `segments[{start, end, speaker, text}]`。
  - *在重转写短切片上再跑一次 Silero VAD*：实测亚秒级短插话因前后上下文不足会被 Silero VAD 漏检吞字，因此作为硬性不变量禁止二次 VAD。

### 决策 4：被动暴露 OpenAI 兼容 HTTP 接口，由 `apps/server` 主动直连

- **决定了什么**：对外暴露 `POST /v1/audio/transcriptions`（支持 `verbose_json` 和 `diarized_json`），同机通过回环地址、跨机通过 Tailscale / WireGuard 内网隧道由 `apps/server` 主动调用。
- **回应的关注点**：`apps/server` 零 Go 代码改动即可切换云端/本地 ASR，同时自动继承左轨跳过分离、右轨开启分离、800 字符个人热词透传和 `503` 退避重试。
- **备选方案与未选原因**：
  - *自定义 Pull 任务队列（`local-infer` 主动向公网 VPS 轮询领任务）*：需在两端额外维护租约状态机、断点续传与独立鉴权协议。在家庭算力节点普遍可用 Tailscale / WireGuard 组网的前提下，直连协议复杂度远低；若未来确有无法组网的场景，再作为外围适配扩展。

---

## 6. 实测资源与已知限制

### 实测性能与资源特征（Apple M1 Max / 64 GB / Metal）

测试版本：`transcribe.cpp v0.6.0` Metal 后端，`heard-local-infer --release`，默认 3 模型栈。

| 维度 | 实测结果 | 说明 |
|---|---|---|
| **待机 / 卸载后常驻内存** | RSS **~7.7 MB**（物理 Footprint **~2.3 MB**） | HTTP 主进程零 GPU 驱动加载 |
| **按需拉起子进程冷加载（`mmap`）** | **0.25 – 0.36 s** | 活跃期子进程常驻约 **558 MB** |
| **23m54s 真实多人会议（48 kHz Ogg Opus，`diarized_json`）** | 端到端 **37.01 – 37.14 s**（**RTF ≈ 0.026x**，约 38.6× 实时） | VAD `0.39s` + ASR `16.66s` + 分离 `2.90s` + 轮次重转写 `15.36s`；峰值 RSS **1348.4 MB** |
| **静音与环境底噪抑制** | 纯零 `0.001s`；`-54 dBFS` 交流声 `0.003s`；120s 摩擦底噪 `0.043s` | 全部输出 `segments: []`，零幻觉 |
| **双人中英混说热词与短插话** | 46–47s 音频耗时 **3.63 – 4.39 s**（RTF `0.077x–0.095x`） | 热词命中率 `2/7 → 7/7`，说话人帧准确率 `100.0%` |

> 与 `apps/server` 约束对齐：`apps/server` 默认单切片上限 45 分钟（`vad.max_episode_duration`）、单次 HTTP 超时 5 分钟，要求综合 **RTF ≤ 0.10x**。Apple Silicon Metal 留有近 4 倍余量；纯 CPU 节点若算力不足，需调小 `apps/server` 的 `vad.max_episode_duration`（如 `15m~20m`）。

### 已知限制与未实测项

- **单子进程 GPU 串行**：底层推理始终在唯一 `--internal-worker` 子进程内单槽串行执行，避免多任务重叠争抢 GPU 命令缓冲。
- **场内人数与音频时长上限**：Nemotron 3 Diarization 最多支持 8 位场内说话人；单次请求上传上限默认 512 MiB。解码时长上限按接口区分：`/v1/audio/transcriptions` 的解码后 16 kHz PCM 硬上限为 **6 小时**（超限返回 `413`）；`/v1/audio/vad` 走有界分块流式解码，支持 **8–24 小时**超长录音常驻内存处理；`/v1/audio/speaker-embeddings` 每片解码硬上限为 **120 秒**（超限返回 `422`）。
- **输出格式收敛**：`response_format` 仅支持 `verbose_json` 与 `diarized_json`，不支持 Whisper 生态的 `text` / `json` / `srt` / `vtt`。
- **尚未完成真机吞吐基准的平台**：Linux NVIDIA CUDA 12、Linux Vulkan/CPU 与 Windows CUDA/Vulkan 节点已完成代码适配与容器/动态库加载实现，但**尚未在这些平台上跑完与 M1 Max 同规格的长录音实机基准**。
