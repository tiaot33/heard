# 架构与开发说明

本文面向维护或扩展 `apps/local-infer` 的开发者，重点回答四个工程问题：
1. 模块边界如何划分，各部分承担什么职责？
2. 为什么锁定单一 `transcribe.cpp` 三模型流水线，又如何在无词级对齐模型的情况下切准 0.4 秒短插话？
3. 如何保证 Metal / CUDA / Vulkan GPU 命令缓冲绝对串行安全，同时兼顾双轨并发与断连即停？
4. 如何跨平台发现/打包 `libtranscribe` 并运行完整测试套件？

---

## 系统上下文与模块分解

`apps/local-infer` 位于 `apps/server` 的 `ASRProvider`（`openai_compat`）契约之后，是一个**无状态、零持久化、零留存**的纯计算节点：不读写 `apps/server` 的 SQLite 数据库，也不维护跨场声纹底库。

```mermaid
flowchart TD
    Client["apps/server (openai_asr.go)\nPOST /v1/audio/transcriptions"] --> Server["server.rs (HTTP 接入与并发治理)\n• SHA-256 常量时间 Bearer 鉴权\n• FifoLimiter 前置总准入 (1 active + 1 queue, 第 3 路收流前即返 503 Retry-After: 5)\n• 实例锁隔离目录 inst-<uuid>/req-<uuid> + 413/408 限额 + Drop 零留存清理\n• 非阻塞 TCP peek 断连探针 (499)"]

    Server --> Audio["audio.rs & hotwords.rs\n• 扩展名 + MIME 双校验 (415)\n• 16kHz PCM16 WAV 纯 Rust 直读 / 可取消异步 ffmpeg 回退 (6h 样点上限 -> 413)\n• peak < 1e-6 全零短路；热词 <=50 词 / <=800 字清洗"]

    Audio --> Engine["engine.rs (GpuWorkerEngine + --internal-worker)\n• HTTP 父进程零 GPU/Metal 依赖，按需拉起同二进制推理子进程\n• 闲置满 idle_unload_sec (默认 180s) 直接退出子进程，内存 100% 归还系统 (~7.7MB RSS)\n• 独立 RwLock 快照供 GET /healthz 瞬时读取（不阻塞于 GPU 推理）；ActivePermit 绑定至底层 unwind 完成"]

    Engine --> Pipeline["pipeline.rs (转写与场内分离编排)\n1. Silero VAD v6.2 -> 有界分块 (<=28s, 1.5s 滑窗重叠) + 词边界去重\n2. Qwen3-ASR 1.7B Q8_0 初遍转写（注入热词 vocabulary）\n3. diarized_json 时运行 Nemotron 3 Diarization (10ms 网格消解重叠)\n4. >=2 说话人分段按轮次边界直切 PCM 重跑 Qwen3-ASR（严禁二次过 VAD）\n5. 时间戳/置信度净化、0.8s 同人短停顿合并、首次出场 spk_0/spk_1 归一化"]

    Pipeline --> FFI["ffi.rs & download.rs\n• libloading 运行期加载 libtranscribe + contract.json 与 12 结构体 ABI 校验\n• 纯 HTTP 直链下载 GGUF + 临时文件原子 rename + GGUF 魔数校验"]
```

### 代码模块职责清单

| 文件 | 职责与公开接缝（Seam） |
|---|---|
| `src/config.rs` | `Config::from_sources`：合并 CLI > `LOCAL_INFER_*` > YAML > 默认值，`deny_unknown_fields` 与数值有限性校验，错误统一映射退出码 `2` |
| `src/ffi.rs` | `TranscribeLib::load_from_path`：绑定 `transcribe.cpp` `v0.6.0`（`PUBLIC_HEADER_HASH = bbf5386cbd965136`）C ABI，在 `dlopen` 前校验 `contract.json`，加载后逐一核对 `transcribe_abi_struct_size` / `_align` 并调用 `transcribe_init_backends` |
| `src/download.rs` | `resolve_all_assets` / `ensure_model_gguf`：本地 HuggingFace 缓存探测复用、纯 HTTP 流式下载（避开 XET）、`.part.<uuid>` 原子落盘与 GGUF 头部完整性验证 |
| `src/audio.rs` | `validate_media_type` / `decode_audio_16k_mono`：6 种音频格式校验、零外部依赖的 16 kHz PCM16 WAV 解析器、`ffmpeg` 子进程回退解码与全零/非有限值静音短路 |
| `src/hotwords.rs` | `parse_hotwords`：多语种分隔符切分、控制字符与 `<\|...\|>` 特殊 token 剥离、ASCII 大小写不敏感 + CJK 精确去重、`<= 50` 词与 `<= 800` 字符预算截断 |
| `src/pipeline.rs` | `BackendRuntime` 抽象接缝与 `run_transcription_pipeline`：VAD 分块打包、重叠后缀-前缀去重、Nemotron 10ms 时间轴归属、跨说话人轮次重转写与严格 JSON 输出不变量 |
| `src/engine.rs` | `TranscribeCppRuntime`、`GpuWorkerEngine` 与 `run_internal_worker_stdio`：单二进制父子进程隔离（HTTP 父进程不加载 `libtranscribe` / GPU 驱动，按需拉起 `--internal-worker` 子进程并在空闲超时后直接退出子进程，使常驻内存严格回落至 `~7.7 MB` RSS）、内存管道流式 PCM 传输与 `Cancel` 帧跳板中断 |
| `src/server.rs` | `build_router` / `serve_with_shutdown` / `FifoLimiter`：HTTP 路由、流式上传与超时、FIFO 排队、TCP 断连探针及 `RequestTempDir` RAII 清理 |

---

## 关键架构决策与工程不变量

### 1. 为什么采用“Nemotron 10ms 轮次对齐重转写”，且严禁在重转写切片上二次运行 VAD？

- **背景**：`Qwen3-ASR-1.7B-Q8_0` 具备顶级的中文与中英混说识别率、原生标点与热词引导能力，但不原生输出词级时间戳；而外挂 `Qwen3-ForcedAligner` 会将单次上限隐式压低并带来 80ms 粗粒度符号粘连与额外显存开销。同时 `apps/server` 仅消费段级 `segments[{start, end, speaker, text}]`。
- **做法**：初遍仅按 Silero VAD 静音谷底打包为 `<= 28.0s` 的自然语音块跑一次 Qwen3-ASR。在 `diarized_json` 模式下，运行 `Nemotron-3-Diarization`（10ms 分辨率，支持最多 8 人）并在 10ms 帧网格上优先保留较短插话轮次；仅当某个初遍 ASR 分段同时覆盖 `>= 2` 位不同说话人（各自裁剪重叠 `>= 0.10s`）时，才按说话人切换中点精确切分 16 kHz PCM（跳过 `< 0.08s` 碎块）并用 Qwen3-ASR 重转写对应短片。
- **硬性红线**：**对 Nemotron 已经确认有人的轮次短切片（常见 `0.4s ~ 0.9s`，如“同意。”“好的。”），直接调用 `run_asr`，绝不二次运行 Silero VAD**。实测对亚秒级短切片重跑 Silero VAD 会因前后上下文窗口不足而漏检并吞掉真实短插话。

### 2. GPU 串行不变量与断连即停（`499`）状态机

- **底层约束**：`transcribe.cpp` `0.x` 的同一 `transcribe_model`（以及共享后端实例）不支持多线程并发计算，重叠调用会导致 Metal command buffer 报错或解码损坏。
- **不变量实现**：
  1. `GpuWorkerEngine` 采用**同二进制父子进程隔离**：HTTP 守护父进程本身不加载 `libtranscribe` 或 Metal/CUDA/Vulkan 驱动，仅在收到非静音请求时按需拉起唯一 `--internal-worker` 推理子进程并通过匿名管道串行派发任务；闲置满 `server.idle_unload_sec`（默认 180 秒）后直接终止并回收该子进程，把包括 GPU 算子管线与 `libmalloc` 缓存在内的全部内存 100% 退还给操作系统。
  2. HTTP 层 `FifoLimiter` 默认 `max_concurrency = 1, max_queue_size = 1`：`apps/server` 处理双轨录音并发上传左轨（`verbose_json`）和右轨（`diarized_json`）时，1 路执行、1 路进入 FIFO 等待（等待期间音频仅保存在磁盘临时文件，不提前解码占内存）；第 3 路并发请求立即收到 `503 Service Unavailable` 与 `Retry-After: 5`。
  3. **连接级非阻塞 `peek` 探针 + `ActivePermit` 绑定**：接收 TCP 连接时通过 `try_clone_to_owned` 复制一份非注册 `mio` 的非阻塞 `std::net::TcpStream`。无论客户端在上传途中、FIFO 排队等待中、刚获队列晋升的竞态窗口内，还是在 GPU 推理中途断开连接，服务端均能通过 `peek == Ok(0)` / `ECONNRESET` 或 Hyper Future Drop 立即感知：排队中立即退队释放队列槽；刚晋升立即放弃派发避免空跑推理；推理中通过 `AtomicBool` 触发 `transcribe_*_set_abort_callback` 在下一个解码步中断底层计算，且 `ActivePermit` 随 `TranscribeJob` 持有至 GPU 线程彻底完成 unwind 后才释放。

### 3. 运行期 `libloading` 与跨平台原生库打包规范

- **为何不在 `build.rs` 静态编译 C++/CUDA**：静态编译会把 CMake、C++ 工具链、Xcode Metal Shader 编译器、数 GB 的 CUDA Toolkit 或 Vulkan SDK 强加给每一个构建环境与 CI 容器。
- **运行期契约保护**：通过 `libloading` 加载官方 `transcribe-native-0.6.0-*` 预编译动态库（Windows 下使用 `LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR | LOAD_LIBRARY_SEARCH_DEFAULT_DIRS` 就近解析同目录 `ggml*.dll`，无需污染全局 `PATH`）。在首次构造任何 C 结构体前，依次强制校验：
  1. `contract.json`（若存在）中的 `version == "0.6.0"` 且 `header_hash == "bbf5386cbd965136"`；
  2. `transcribe_version() == "0.6.0"`；
  3. 全部 12 个跨 FFI 结构体的 `transcribe_abi_struct_size` 与 `transcribe_abi_struct_align` 与 Rust `size_of` / `align_of` 完全一致。
- **分发打包约定**：发布二进制压缩包或容器镜像时，将 `heard-local-infer` 放在根目录（或 `/usr/local/bin/`），将对应平台的 `libtranscribe.{dylib,so}` / `transcribe.dll`、`*ggml*` 动态库与 `contract.json` 放入同级 `lib/`（或 `/usr/local/lib/heard-local-infer/`）即可开箱即用。

---

## 本地开发与验证命令

在仓库根目录执行：

```bash
# 1. 运行全部单元测试、HTTP 边界/并发/断连集成测试，以及 Go openai_asr.go 端到端兼容测试
#    （注意：go_compat 测试会在系统临时目录拷贝构建 Go provider harness，确保 apps/server/ 零修改）
cargo test --manifest-path apps/local-infer/Cargo.toml

# 2. 构建优化版发布二进制
cargo build --manifest-path apps/local-infer/Cargo.toml --release

# 3. 检查工作区整洁度与 apps/server 零改动约束
git diff --check
git status --short apps/server/
```
