# `apps/local-infer` 组件架构说明

本文面向维护或扩展 `apps/local-infer` 的开发者、与本节点对接的 `apps/server` 维护者，以及关注资源占用与故障恢复的部署运维者。

---

## 利益相关方与关注点

| 读者角色 | 核心关注点 | 对应章节 |
|---|---|---|
| **`apps/server` 维护者** | 调用方向、协议边界与 `segments[].words[]` 契约是什么？为什么不做跨场认人？`503` / `499` 与对齐降级表现如何？ | [1. 系统上下文与严格边界](#1-系统上下文与严格边界)、[4. 并发控制、排队与取消机制](#4-并发控制排队与取消机制) |
| **部署与运维者** | 空闲时占多少内存、GPU 显存能否归还？`Q4_K_M` 与 `Q8_0` 怎么选？多实例共享临时目录会不会互删文件？ | [2. 子进程托管与模块分解](#2-子进程托管与模块分解)、[6. 实测资源与已知限制](#6-实测资源与已知限制) |
| **`apps/local-infer` 维护者** | 为什么用官方预编译 `CrispASR` 子进程取代 `transcribe.cpp` FFI？为什么 `vibevoice` 必须走 CLI 且 `--align-only` 单独跑在干净非占位符窗上？ | [2. 子进程托管与模块分解](#2-子进程托管与模块分解)、[3. 端到端音频推理流水线](#3-端到端音频推理流水线)、[5. 关键架构决策与权衡](#5-关键架构决策与权衡) |

> 本文聚焦结构、机制与决策理由。部署步骤请见 [使用与部署操作指南](usage.md)，参数与 HTTP 契约请见 [配置与 HTTP 接口参考](configuration.md)，编译与测试步骤请见 [开发与构建指南](development.md)。

---

## 1. 系统上下文与严格边界

`heard-local-infer` 是一个**被动监听 HTTP 端口、无状态、零持久化、零音频留存、零 Python** 的本地重算力推理守护进程。它站在 `apps/server` 的 OpenAI 兼容接口之后，与云端 ASR 处于完全平等的抽象层。

### 图 1：系统上下文图（`apps/local-infer` 与周边组件）

```mermaid
flowchart LR
    Server["apps/server\n(Go 主服务 / openai_asr.go)"]
    Infer["heard-local-infer\n(Rust 轻薄托管守护进程)"]
    FFmpeg["系统 ffmpeg\n(按需解码子进程)"]
    CrispASR["官方预编译 CrispASR v0.8.61\n(VibeVoice CLI / 16kHz --server / --align-only)"]
    ORT["ONNX Runtime v1.22.0 (ort)\n(Silero VAD ONNX + WeSpeaker 256-dim)"]
    Models[("本地缓存目录\nGGUF / ONNX / CrispASR / ORT")]
    Remote["HuggingFace / GitHub Releases\n(仅首次自动拉取时访问)"]
    Probe["健康探针 / 运维人员"]

    Server -->|"主动发起 POST /v1/audio/{transcriptions,vad,speaker-embeddings}\n(HTTP/1.1 + Bearer Token + multipart 音频)"| Infer
    Infer -->|"返回 200 JSON (text + segments + words + spk_0/spk_1)\n或 4xx/5xx/503 错误"| Server
    Probe -->|"GET /healthz (无鉴权)"| Infer
    Infer -->|"非 16kHz WAV 解码与近场声学分析"| FFmpeg
    Infer -->|"无 FFI 子进程调用 (CLI / 127.0.0.1 --server)"| CrispASR
    Infer -->|"进程内动态加载 libonnxruntime (MIT)"| ORT
    Infer -->|"读取或原子写入缓存文件"| Models
    Infer -.->|"可选：auto_download=true 且本地缺失时\n纯 HTTP 直链下载"| Remote
```

### 职责边界

- **负责**：
  1. **原生单遍 ASR + 场内说话人分离**：默认托管官方预编译 `CrispASR v0.8.61` 运行 `VibeVoice-ASR`（`Q4_K_M`，MIT），在单次前向中同时产出中文/中英混说逐字稿与原生场内说话人标签（统一归一化为 `spk_0 / spk_1 / ...`），彻底淘汰旧版 `0.08s/0.10s` 轮次切片重转写逻辑。
  2. **可选词级强制对齐（`--align-only`）**：当配置了 `Qwen3-ForcedAligner-0.6B`（Apache-2.0）时，对非占位符干净分段按 `<= 110 s` 16 kHz WAV 窗口补充单调词级时间戳 `segments[].words[]`（`{word, start, end}`），遇到占位符或对齐器 `RC=10` 异常时无损降级为段级时间戳。
  3. **低内存长录音 VAD 与双门限近场过滤**：通过 `POST /v1/audio/vad` 使用 Rust `ort` + MIT `silero_vad.onnx` 提供 5 分钟窗 + 2 秒重叠流式检测（支持 8–24 小时 `.ogg` 峰值 RSS `< 256 MiB`），完整保留 `nearfield_filter=true` 纯声学双门限近场锚定过滤。
  4. **无状态声纹向量提取**：通过 `POST /v1/audio/speaker-embeddings` 使用 `ort` + Apache-2.0 `WeSpeaker` ONNX 模型（自动适配 3D Kaldi 80 维 Fbank / 2D 原始波形）结合 Silero VAD 提纯与子窗离群过滤输出 256 维 L2 归一化向量。
  5. **资源治理、优雅停机与零留存**：`vibevoice` CLI 子进程单次请求完成即彻底退出归还 100% GPU/系统内存；16 kHz `--server` 后端与 ONNX 会话随 `idle_unload_sec` 自动强杀/释放；优雅停机统一返回可重试 `503 + Retry-After`（绝不返回 `499`）；请求级临时目录无条件删除。
- **明确不负责**：
  - 不主动连接 `apps/server`，不拉取任务队列；
  - 不读写 `apps/server` 的 SQLite 数据库，不落盘保存任何用户音频或逐字稿；
  - 不维护跨场声纹底库，不做跨场认人（详见系统级文档 [docs/local-infer-architecture.md](../../../docs/local-infer-architecture.md)）。

---

## 2. 子进程托管与模块分解

`heard-local-infer` 彻底移除了旧版 C-ABI FFI（`ffi.rs` / `libloading`）与 `--internal-worker` 双角色 IPC，回归轻薄的 Rust 进程托管模型：重型大模型计算全部隔离在官方预编译 `crispasr` 子进程中，轻量 VAD 与 WeSpeaker 256 维声纹留在进程内通过 `ort` 动态加载 `libonnxruntime` 执行。

### 图 2：进程边界与内部模块分解图

```mermaid
flowchart TD
    subgraph Daemon["heard-local-infer 守护进程 (纯 Rust，零 C++ FFI)"]
        Main["main.rs\n配置校验 (失败退 2) + 先绑 TCP 端口 + 信号处理"]
        Srv["server.rs\nBearer 鉴权 / FifoLimiter / 流式上传 / TCP 断连探针 / /healthz"]
        AudioMod["audio.rs & hotwords.rs\n格式双校验 / 原生 WAV 直读 / 可取消 ffmpeg / 热词清洗"]
        Eng["engine.rs (CrispAsrEngine)\n单槽执行 / 独立 RwLock 健康快照 / idle_unload_sec 看门狗"]
        PipeMod["pipeline.rs\n占位符过滤 / Speaker 归一化 / 单调词级校验 / <=110s 对齐分窗 / 双门限近场过滤"]
        CasrMod["crispasr.rs\nVibeVoice CLI 封装 / ManagedCrispAsrServer (127.0.0.1) / --align-only"]
        OnnxMod["vad.rs & voiceprint.rs\n共享 ort 环境 / SileroOnnxVad / OnnxSpeakerEmbedder"]
        Dl["download.rs\n锁感知 .part.* 清扫 / 本地 HF 缓存复用 / 纯 HTTP 原子下载"]
        Tmp[("实例隔离临时目录\ninst-uuid/.lock + req-uuid")]
    end

    subgraph Subproc["托管外部子进程 (官方预编译 CrispASR v0.8.61)"]
        CliProc["VibeVoice CLI 子进程\n(每请求独立拉起，结束即退出归还 100% 内存)"]
        SrvProc["16kHz --server 子进程\n(仅非 VibeVoice 后端按需拉起，空闲满 idle_unload_sec 强杀)"]
        AlignProc["--align-only 子进程\n(仅干净非占位符 <=110s 16kHz WAV 窗口按需拉起)"]
    end

    Main --> Srv
    Main --> Eng
    Srv --> Tmp
    Srv --> AudioMod
    Srv --> Eng
    Eng --> PipeMod
    Eng --> CasrMod
    Eng --> OnnxMod
    Eng --> Dl
    CasrMod -->|"stdin=null, --lid-backend off, --chunk-seconds 0, --context"| CliProc
    CasrMod -->|"127.0.0.1 随机端口 /health + /v1/audio/transcriptions"| SrvProc
    CasrMod -->|"16kHz 裁剪 WAV + -am qwen3-fa.gguf"| AlignProc
```

### 托管生命周期与隔离关键设计

1. **无锁阻塞的 `/healthz` 快照**：
   - `CrispAsrEngine` 用独立的 `RwLock<HealthEngineSnapshot>` 缓存设备类型、模型标签、`aligner_backend`、`voiceprint_dim` 与真实加载态 `models_loaded`；`/healthz` 只读快照和 `FifoLimiter` 计数，永不等待推理槽位。
2. **可取消子进程控制（`run_command_cancellable`）**：
   - 每次调用 `crispasr` CLI、`--align-only` 或 `ffmpeg` 均持续轮询请求取消标记（`AtomicBool`）与全局停机标记；一旦客户端断连或收到 `SIGTERM`，立即 `kill()` + `wait()` 回收子进程，绝不残留僵尸进程或继续白烧 GPU。
3. **16 kHz `--server` 托管与空闲卸载**：
   - 仅当配置为非 `vibevoice` 的 16 kHz 后端时，`ManagedCrispAsrServer` 才会在 `127.0.0.1` 临时端口拉起常驻 `crispasr --server`，探活 `/health` 后复用；当请求取消时强制 kill 终止正在算的推理，闲置超过 `server.idle_unload_sec` 时由看门狗彻底强杀进程归还全部内存/显存，同时清空懒加载的 Silero VAD 与 WeSpeaker ONNX 会话。
4. **启动顺序保护与锁感知清扫**：
   - `main.rs` 严格按「校验配置 → **先绑定 TCP 监听端口** → 锁感知清扫 `cache_dir` 孤立 `.part.<32-hex>` → 初始化 `InstanceTempRoot` → 启动引擎」的顺序执行，防止重复启动破坏在跑实例。

### 代码模块与职责接缝

| 模块 | 核心职责 | 公开抽象/接缝 |
|---|---|---|
| `src/config.rs` | 合并 CLI > `LOCAL_INFER_*` > YAML > 默认值；`DiarizeMethod` 与数值有限性校验，失败退码 `2` | `Config::load` / `Config::from_sources` / `DiarizeMethod` |
| `src/server.rs` | HTTP/1.1 服务、Bearer SHA-256 常量时间鉴权、`FifoLimiter` 准入与排队、可中断流式落盘、非阻塞 TCP `peek` 断连探针、`503` 优雅停机 | `build_router` / `serve_with_shutdown` / `FifoLimiter` |
| `src/audio.rs` | 7 种音频格式与 MIME 双校验；16 kHz PCM16 纯 Rust 直读与流式落盘；可取消异步 `ffmpeg` 回退；5 分钟分块 VAD 流式解码；声纹切片 120s 上限 | `validate_media_type` / `decode_audio_16k_mono_to_file_bounded_async` / `stream_audio_16k_chunks_async` |
| `src/hotwords.rs` | 多行/引号/转义感知热词切分、剥离控制字符与 `<\|...\|>`、去重、`<= 256` 词且 `<= 4096` 字符截断 | `parse_hotwords` |
| `src/crispasr.rs` | VibeVoice CLI 封装、`ManagedCrispAsrServer`（16 kHz `--server` 启停与转发）、`--align-only` 分窗调用与 `RC=10` 降级 | `run_vibevoice_cli` / `ManagedCrispAsrServer` / `align_segments_with_crispasr` |
| `src/vad.rs` | 纯 Rust `ort` 加载 `silero_vad.onnx`（自动兼容 v4 `h/c` 与 v5 `state` + 64 样本上下文）、迟滞状态机 | `SileroOnnxVad` |
| `src/voiceprint.rs` | Kaldi 80 维 Fbank、`ort`（`load-dynamic`）Apache-2.0 `WeSpeaker` 推理（2D/3D 自动前端）、子窗离群过滤、L2 归一化与质量分 | `OnnxSpeakerEmbedder` / `get_or_init_ort_env` |
| `src/pipeline.rs` | 占位符检测、说话人标签归一化（`"Speaker N"` / `"A"` → `spk_N`）、单调词级校验、`<= 110 s` 对齐分窗规划、双门限近场锚定过滤 | `finalize_crispasr_segments` / `plan_alignment_windows` / `filter_segments_by_nearfield` |
| `src/engine.rs` | `InferenceService` 实现（`CrispAsrEngine`）、资产按需拉取与缓存、空闲看门狗卸载 | `InferenceService` / `CrispAsrEngine` |
| `src/download.rs` | 锁感知 `.part.<32-hex>` 清扫、本地 HF 缓存探测、CrispASR / GGUF / ONNX / ONNX Runtime 原子下载与默认 WeSpeaker 固定 SHA-256 校验 | `ensure_crispasr_binary` / `ensure_asr_model_gguf` / `ensure_aligner_model_gguf` / `ensure_vad_onnx` |

---

## 3. 端到端音频推理流水线

单条合法音频在获取执行槽位后，按以下流水线完成转写、说话人归一化与可选的词级对齐：

### 图 3：端到端音频推理流水线图

```mermaid
flowchart TD
    In["已落盘上传音频 + 请求参数\n(response_format / language / prompt / nearfield_filter)"] --> Decode["1. 流式音频解码校验 (audio.rs)\n同步写私有 16kHz pcm.f32 获取精确时长与峰值\n(留存原始上传文件供 VibeVoice 24kHz 原生解码;\n/transcriptions >6h 返 413)"]
    Decode --> Gate{"2. 静音门控\n(peak < 1e-6 或含非有限值?)"}
    Gate -->|"是（纯零/异常静音）"| Empty["直接短路返回 segments: []\n(不拉起 CrispASR 子进程)"]
    Gate -->|"否（有效音频）"| Route{"3. 按 models.backend 分流"}

    Route -->|"vibevoice (默认)\n规避 v0.8.61 --server 16k→24k Bug"| VV["4A. CrispASR CLI 单遍转写 + 原生分离\n• --backend vibevoice --lid-backend off --chunk-seconds 0 -oj\n• stdin=null (防交互提示下载 ggml-tiny.bin 卡死)\n• 热词走 --context (VibeVoice 忽略 --hotwords)\n• 绝不直接挂 -am (防 24k→16k 对齐拉伸)\n• 进程结束即释放全部 GPU/系统内存"]
    Route -->|"其他 16 kHz 后端\n(qwen3 / firered-asr 等)"| Srv16["4B. 托管 crispasr --server (127.0.0.1)\n• 按需拉起 + /health 探测\n• POST /v1/audio/transcriptions\n• 闲置 idle_unload_sec 强杀归还内存"]

    VV --> Norm["5. 输出规范化与近场过滤 (pipeline.rs)\n• 归一化 Speaker 0 / A / B -> spk_0 / spk_1\n• 若开启 nearfield_filter：基于 16kHz PCM 双门限过滤远场分段\n  (严禁 ffmpeg atrim+concat 拼接静音，保持真实时间轴)"]
    Srv16 --> Norm

    Norm --> Aligner{"6. 是否配置 aligner_model_path / aligner_file?"}
    Aligner -->|"未配置或全为占位符"| Out["8. 输出最终 JSON\n(段级 start/end/speaker/text，单调钳位 ms 精度)"]
    Aligner -->|"已配置"| AlignRun["7. --align-only 词级对齐 (crispasr.rs)\n• 跳过 [Hard Speech] / [Environmental Sounds] / [Music] 等占位符段\n• 按 <=110s 切分 16kHz WAV 窗口\n• 调用 crispasr --align-only -am qwen3-fa.gguf\n• 批失败时逐段重试；遇 RC=10 或非单调则无损降级为段级时间戳"]
    AlignRun --> Out
```

### `CrispASR v0.8.61` 实测行为与规避设计（关键踩坑备忘）

以下 7 条行为均在 Apple M1 Max 实机黑盒验证后固化为代码不变量：

1. **为什么 `vibevoice` 不走 `--server`**：`v0.8.61` 的 `crispasr --server` 会把所有上传音频强制重采样为 16 kHz，而 `VibeVoiceBackend::transcribe()` 内部要求 24 kHz，直接导致音频被以 1.5× 加速（花栗鼠音调）送入模型并产生错字与时间轴漂移。改用 CLI 模式可直接按 24 kHz 原生解码，且单次结束即 100% 释放内存。
2. **为什么不把 `-am` 直接挂在 `vibevoice` CLI 上**：`v0.8.61` CLI 模式下 `vibevoice` 以 24 kHz 解码后会将同一份 24 kHz PCM 直接喂给要求 16 kHz 的 `align_qwen3_fa`，导致词级时间戳被 1.5× 拉伸并被丢弃。分离为两阶段（24 kHz VibeVoice CLI + 16 kHz `--align-only`）彻底消除该缺陷。
3. **为什么必须传 `--lid-backend off` 且 `stdin = null`**：未关闭语言检测后端时，`v0.8.61` 在首次检测到缺少 `ggml-tiny.bin` 时会交互式打印 `Download now? [Y/n]` 并永久阻塞挂死。
4. **为什么热词走 `--context` 而非 `--hotwords`**：`VibeVoice` 后端会忽略 `--hotwords`，只消费 `--context <text>` 作为自定义上下文/专有名词提示。
5. **为什么必须传 `--chunk-seconds 0`**：`v0.8.61` 默认开启 30 秒自动切片，会导致跨 30 秒边界的说话人编号重新洗牌；传 `0` 后由 VibeVoice 原生单遍看见整段上下文。
6. **为什么必须在 `--align-only` 前过滤占位符并兜底 `RC=10`**：`VibeVoice` 偶尔输出 `[Hard Speech]`、`[Environmental Sounds]` 等标记，而 `v0.8.61` 内置过滤器未覆盖这些标记，送入 Qwen3-FA 后会剥掉方括号并触发 `RC=10`（极快语速中文也可能出现零时长单元返回 `RC=10`）。我们在调用前剔除占位符段，并对单窗口失败做逐段重试与无损段级降级，绝不丢原文、绝不失败整场转写。
7. **为什么不按 `#64` 拼接静音再送转写**：开启 `nearfield_filter` 时，先对原始完整时间轴做转写，再基于双门限近场激活区间过滤远场分段，严格遵守「禁止 `ffmpeg atrim + concat` 拼接静音」红线，避免时间轴偏移。

---

## 4. 并发控制、排队与取消机制

底层推理与重型子进程采用单槽串行执行，通过两层协同实现「**吸收电脑双轨并发、拒绝超载堆积、断连立即止损、优雅停机返回可重试 `503`、临时文件零残留**」。

### 图 4：并发准入、FIFO 排队与全链路断连/停机取消时序图

```mermaid
sequenceDiagram
    participant C as 客户端 (apps/server)
    participant H as HTTP 接入层 (server.rs)
    participant L as FifoLimiter (1 active + 1 queue)
    participant D as 音频解码 (audio.rs)
    participant E as CrispAsrEngine (engine.rs)
    participant P as CrispASR 子进程 (CLI / --server / --align-only)

    C->>H: POST /v1/audio/transcriptions (或 /vad, /speaker-embeddings)
    H->>H: 1. 鉴权 (401) -> 停机检查 (503) -> Content-Length (413) -> multipart (415)
    H->>L: 2. try_admit() 前置总准入 (上限 1 + max_queue_size)
    alt 已达总容量上限 (例如第 3 路并发)
        L-->>H: QueueFull
        H-->>C: 503 Service Unavailable + Retry-After: 5 (不建临时目录/不收流)
    else 准入通过 (持 AdmissionPermit)
        H->>H: 3. 建 req-uuid 临时目录并可中断流式落盘 (停机即时返 503 + Retry-After)
        H->>L: 4. acquire_active() 获取执行槽位或进入 FIFO 队列
        Note over H,L: 排队期间音频仅在磁盘；每 15ms 监测 shutdown_flag 与 TCP peek
        alt 排队途中或晋升瞬间触发停机 / 客户端断连
            L-->>H: ServerShutdown -> 503 + Retry-After: 5 / ClientDisconnected -> 499
            H-->>C: 503 (停机) 或 499 (客户端断连)，Drop 自动删 req-uuid
        else 获得 ActivePermit
            H->>D: 5. 流式解码写入私有 pcm.f32 (断连/停机即时 kill & reap ffmpeg)
            H->>E: 6. 执行推理 (持 ActivePermit 与 RequestTempDir 守卫)
            E->>P: 7. 拉起/调用 CrispASR 子进程 (持续轮询 cancel / shutdown)
            alt 推理途中收到 SIGTERM 优雅停机
                H->>E: 置位 shutdown_flag + cancel
                E->>P: 立即 kill & wait 回收子进程
                E-->>H: 释放 ActivePermit 并清理 req-uuid
                H-->>C: 503 Service Unavailable + Retry-After: 5 + Connection: close
            else 推理途中客户端主动断连
                H->>E: 置位 cancel AtomicBool
                E->>P: 立即 kill & wait 回收子进程
                E-->>H: 释放 ActivePermit 并清理 req-uuid
                H-->>C: 499 Client Closed Request
            else 推理完成
                P-->>E: 返回 JSON (含可选词级 words)
                E-->>H: 规范化响应并释放 ActivePermit
                H-->>C: 200 OK JSON
            end
        end
    end
```

### 并发与容错核心不变量

1. **前置总准入防止内存与磁盘打爆**：`try_admit()` 在创建请求临时目录和读取上传流**之前**就原子扣减 `1 + max_queue_size` 总名额。默认 `1 + 1` 正好无损吸收 `apps/server` 对电脑双轨录音同时发出的左轨和右轨请求；第 3 路请求立即收到 `503 + Retry-After: 5`。
2. **全阶段 15ms 断连探测 + 晋升竞态防护**：接受 TCP 连接时复制非阻塞探测套接字，通过 `peek(1)` 在上传、FIFO 排队、晋升瞬间、异步 `ffmpeg` 解码及 `CrispASR` 子进程执行全阶段监听 `FIN` / `ECONNRESET`。
3. **多实例临时目录锁隔离**：服务启动时在 `server.temp_dir` 下创建 `inst-<uuid>/`（权限 `0700`）并持独占 OS 文件锁（Unix `flock` / Windows `share_mode(0)`）。启动清扫只删除锁已释放的崩溃残留 `inst-*` 目录，多实例共存互不干扰。

---

## 5. 关键架构决策与权衡

### 决策 1：用官方预编译 `CrispASR` 子进程取代 `transcribe.cpp` C-ABI FFI

- **决定了什么**：彻底删除 `src/ffi.rs`、`libloading` 与 `transcribe.cpp` 的 12 结构体 C-ABI 绑定，以及 `pipeline.rs` 中的 `0.08s/0.10s` 轮次直切重转写逻辑；改为纯子进程托管官方预编译 `CrispASR v0.8.61`。
- **回应的关注点**：
  - 原生支持 `VibeVoice-ASR` 长上下文单遍转写 + 场内说话人分离，避免短轮次反复切片重转写导致的漏词和上下文断裂；
  - 零 C-ABI 结构体漂移风险，上游发布新二进制或新量化模型即可直接替换，无需维护脆弱的 `#[repr(C)]` 绑定；
  - 默认全栈（`CrispASR` + `VibeVoice-ASR` + `Qwen3-FA` + `Silero VAD ONNX` + `ONNX Runtime` + `WeSpeaker`）100% 保持 MIT / Apache-2.0 商用友好且零 Python。
- **代价与权衡**：每次 `vibevoice` 请求有一次 CLI 子进程冷启动开销（Metal `mmap` 约 0.5–1.5 秒），换来的是绕开 `v0.8.61 --server` 16 kHz 重采样 Bug 与每次请求结束 100% 确定性归还全部内存/显存；未来上游修复 `--server` 24 kHz 路径后，只需调整 `crispasr.rs` 路由判断即可平滑切换。

### 决策 2：VAD 与声纹留在 Rust 进程内通过 `ort` 执行，不引入额外服务

- **决定了什么**：`POST /v1/audio/vad` 与 `POST /v1/audio/speaker-embeddings` 共享同一个 `ort`（`load-dynamic`）ONNX Runtime 环境，分别加载 MIT `silero_vad.onnx`（兼容 v4/v5）与 Apache-2.0 `cnceleb_resnet34_LM.onnx`，随 `idle_unload_sec` 自动释放会话。
- **回应的关注点**：移除 `transcribe.cpp` 后无需为 VAD 另起第三个推理引擎；复用已有 `ort` 依赖零新增 Crate、保持 5 分钟分块流式 VAD（8–24 小时 `.ogg` 峰值 RSS `< 256 MiB`）与双门限近场过滤完全等价兼容。

### 决策 3：不做 `>8s` 长段 WeSpeaker 变点二次切分（YAGNI）

- **决定了什么**：信任 VibeVoice 原生单遍分离边界与 `Qwen3-ForcedAligner` 词级时间戳，不在 `apps/local-infer` 内叠加 `>8s` 长段滑窗声纹变点检测再切分。
- **回应的关注点**：保持代码最小化、避免在低信噪比短插话上引入额外误切与复杂度；若未来真实长会样本暴露出明确的长段漏切痛点，再基于数据评估是否补充。

---

## 6. 实测资源与已知限制

### 实测验证特征（Apple M1 Max / 64 GB / Metal）

验证环境：官方预编译 `CrispASR v0.8.61` macOS arm64（Metal），`vibevoice-asr-q4_k.gguf`（4.59 GB）+ `qwen3-forced-aligner-0.6b-q4_k.gguf`（504 MB）+ `silero_vad.onnx` + `cnceleb_resnet34_LM.onnx`。

| 维度 | 实测结果 | 说明 |
|---|---|---|
| **磁盘占用（默认 `Q4_K_M` 档）** | 约 **5.2 GB** | `vibevoice-asr-q4_k.gguf`（4.59 GB）+ `qwen3-forced-aligner-0.6b-q4_k.gguf`（504 MB）+ `silero_vad.onnx` + `WeSpeaker ONNX` + `crispasr` 二进制 |
| **空载待机内存** | RSS **~10 MB** 级 | `vibevoice` CLI 子进程每次请求结束即退出归还 100% GPU/系统内存；ONNX 会话闲置满 `idle_unload_sec` 自动释放 |
| **端到端转写 + 词级对齐（双语/含 1.5s 噪声测试样本）** | **200 OK**，精确 24 kHz 转写 + `spk_0` 归一化 + 16 个单调词级时间戳 | 跨越 1.5s 粉红噪声的词时间戳连续准确（`today.` 止 `2.64s` → `Let` 起 `4.32s` → `carefully.` 止 `7.76s`） |
| **`/v1/audio/vad`（`nearfield_filter=true`）** | **200 OK** | 精确输出 2 段语音区间，与双门限近场过滤完全兼容 |
| **`/v1/audio/speaker-embeddings`** | **200 OK** | `wespeaker-cnceleb-resnet34-lm-v1`，`dim: 256`，`status: ok`，L2 归一化向量与质量分完整输出 |

### 已知限制与未实测项

- **单槽串行执行**：底层重型推理始终在单槽内串行执行，默认最多额外排队 1 个请求（适配电脑双轨并发）。
- **音频时长上限**：`/v1/audio/transcriptions` 单次解码 16 kHz PCM 硬上限为 **6 小时**（超限返回 `413`）；`/v1/audio/vad` 走 5 分钟分块流式解码，支持 **8–24 小时**超长录音；`/v1/audio/speaker-embeddings` 每片解码硬上限为 **120 秒**（超限返回 `422`）。
- **输出格式收敛**：`response_format` 仅支持 `verbose_json` 与 `diarized_json`，不支持 Whisper 生态的 `text` / `json` / `srt` / `vtt`。
- **可选分离器许可证差异**：默认 `diarize_method: native`（VibeVoice 原生分离）为纯 **MIT**；若手动切换 `foxnose`（**CC-BY-4.0**）或 `sortformer`（**OpenMDW-1.1**），请确认符合目标部署场景的许可证要求。
- **尚未完成真机吞吐基准的平台**：Linux CPU / NVIDIA CUDA 镜像与下载逻辑已适配 `CrispASR v0.8.61`，但尚未在 Linux CUDA / Windows 实机上跑完长录音基准。
