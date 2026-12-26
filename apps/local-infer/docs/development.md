# 开发与构建指南

本文面向修改、编译、调试或打包 `apps/local-infer` 的贡献者。系统上下文、子进程托管机制、推理流水线与架构决策请先阅读 [组件架构说明](architecture.md)。

---

## 开发环境要求

- **Rust 工具链**：`1.92+`（`Cargo.toml` 声明 `edition = "2024"`、`rust-version = "1.92"`）。
- **`ffmpeg`**（可选但推荐）：用于压缩音频（Ogg Opus / WebM Opus / M4A / MP3 / FLAC）和非 16 kHz WAV 的解码测试。
- **Go 工具链**（可选）：运行 `tests/go_compat.rs` 与 `apps/server/internal/provider/openai_asr.go` 做端到端协议兼容测试时需要 `go` 在 `PATH` 中；未安装时该测试会自动跳过。
- **零 Python、零 C++/CMake 编译依赖**：所有构建与测试均为纯 Rust，无需在本机编译 `ggml`、`transcribe.cpp` 或 `CrispASR` 源码。

---

## 代码目录导航

```text
apps/local-infer/
├── Cargo.toml / Cargo.lock
├── config.example.yaml          # 全量注释配置模板（单测校验零未知字段）
├── Dockerfile                   # Linux 多架构（cpu / cuda）构建镜像，内嵌官方预编译 CrispASR + ORT
├── deploy/macos/                # macOS LaunchAgent 模板
├── src/
│   ├── main.rs                  # 入口：配置加载校验（失败退 2）、先绑端口再启引擎、信号优雅停机
│   ├── config.rs                # CLI / ENV / YAML 合并、DiarizeMethod 与 Fail-Fast 校验
│   ├── server.rs                # Axum/Hyper HTTP 服务、FifoLimiter、断连探针、临时目录锁
│   ├── audio.rs                 # 格式校验、纯 Rust WAV 直读、流式 PCM 落盘与 5 分钟分块 VAD 解码
│   ├── hotwords.rs              # 多语种/多行/引号转义热词解析与 256 词 / 4096 字预算截断
│   ├── crispasr.rs              # CrispASR 子进程管理（VibeVoice CLI、16kHz --server、--align-only 与 RC=10 降级）
│   ├── vad.rs                   # 纯 Rust ort Silero VAD ONNX（兼容 v4/v5 状态张量与迟滞状态机）
│   ├── voiceprint.rs            # Rust Kaldi 80 维 Fbank + ort(load-dynamic) WeSpeaker 声纹提取
│   ├── engine.rs                # CrispAsrEngine 协调层、单槽串行、空闲卸载看门狗与懒加载 ONNX 会话
│   ├── pipeline.rs              # 占位符过滤、说话人标签规范化、单调词级校验、<=110s 对齐分窗与双门限近场过滤
│   └── download.rs              # 启动 .part.* 清扫、本地 HF 缓存探测、CrispASR/GGUF/ONNX/ORT 原子下载
└── tests/
    ├── http_integration.rs      # HTTP 边界、队列、503/499 断连、近场过滤、Mock CrispASR CLI/--align-only/--server 集成测试
    └── go_compat.rs             # 调用未修改的 apps/server Go 客户端做端到端兼容验证（含实机 Metal 验证）
```

---

## 本地构建与调试

在仓库根目录执行：

```bash
# 构建 Debug 二进制（编译快，适合开发期联调）
cargo build --manifest-path apps/local-infer/Cargo.toml

# 构建 Release 二进制（基准测试与部署必须使用 --release）
cargo build --manifest-path apps/local-infer/Cargo.toml --release

# 本地开启 debug 日志启动（默认懒加载 + 180s 空闲卸载）
LOCAL_INFER_API_KEY="dev-secret" \
  cargo run --manifest-path apps/local-infer/Cargo.toml -- \
  --log-level debug --idle-unload-sec 30
```

若本机已有预下载的 `crispasr` 二进制和 GGUF 模型，可通过环境变量直接指向它们，避免重复下载：

```bash
LOCAL_INFER_API_KEY="dev-secret" \
LOCAL_INFER_CRISPASR_BIN="/path/to/crispasr" \
LOCAL_INFER_MODEL_PATH="/path/to/vibevoice-asr-q4_k.gguf" \
LOCAL_INFER_ALIGNER_MODEL_PATH="/path/to/qwen3-forced-aligner-0.6b-q4_k.gguf" \
LOCAL_INFER_AUTO_DOWNLOAD="false" \
  ./apps/local-infer/target/release/heard-local-infer --listen-addr 127.0.0.1:18090
```

---

## `CrispASR` 子进程管理与上游版本升级

`apps/local-infer` 零 C-ABI 静态链接 FFI，直接以子进程方式托管官方预编译 `CrispStrobe/CrispASR`（当前锁定 `v0.8.61`）：

1. **`vibevoice` 后端（默认）**：每次转写以 CLI 模式拉起 `crispasr --backend vibevoice --lid-backend off --chunk-seconds 0 -oj`（附 `stdin = null` 防交互提示阻塞，热词走 `--context` 而非 `--hotwords`，不挂 `-am`）。原因与踩坑记录见 [组件架构说明 - CrispASR v0.8.61 实测行为与规避设计](architecture.md#3-端到端音频推理流水线)。
2. **16 kHz 后端（如 `qwen3`、`firered-asr`、`parakeet`）**：通过 `ManagedCrispAsrServer` 在 `127.0.0.1` 随机空闲端口按需拉起 `crispasr --server`，通过 `/health` 探测就绪，客户端断连或空闲满 `idle_unload_sec` 时立刻强杀并 `wait()` 回收进程。
3. **词级强制对齐（`--align-only`）**：仅针对配置了 `aligner_model_path` / `aligner_file` 且非占位符（过滤 `[Hard Speech]`、`[Environmental Sounds]`、`[Music]`、`[Laughter]`、`[Silence]` 等）的干净分段，以 `<= 110 s` 的 16 kHz WAV 窗口调用 `crispasr --align-only -am <qwen3-fa.gguf>`；批量对齐失败时按段重试，遇到 `RC=10`（极快语速零时长单元）或单调性异常时无损降级为段级时间戳。

### 升级 `CrispASR` 版本时的检查清单

升级上游 `CrispStrobe/CrispASR` 版本时，需同步检查并验证以下位置：
- `src/config.rs`：`DEFAULT_CRISPASR_VERSION`；
- `src/download.rs`：`DEFAULT_CRISPASR_RELEASE_BASE_URL` 与各平台压缩包命名规则（`crispasr-macos-arm64.tar.gz`、`crispasr-linux-x86_64.tar.gz`、`crispasr-linux-arm64.tar.gz`、`crispasr-linux-x86_64-cuda.tar.gz`）；
- `Dockerfile`：`ARG CRISPASR_VERSION`；
- `src/crispasr.rs`：实机复验上游是否修复了 `--server --backend vibevoice` 16 kHz 重采样 Bug 与 CLI `--backend vibevoice -am` 24 kHz→16 kHz 对齐器 Bug，以及 JSON 输出结构是否向后兼容。

---

## 测试套件与验证命令

当前套件共 **64 项有效测试**（不含 1 个供集成测试自调用的纯 Rust `#[ignore]` Mock 二进制入口），全部可在无真实模型/无 GPU 环境下零 Python 跑通：

| 测试模块 | 数量 | 覆盖范围 |
|---|---:|---|
| 单元测试（`src/*.rs`） | 43 | 配置优先级与 `DiarizeMethod` 校验、`config.example.yaml` 零未知键、7 格式校验与原生 WAV 解码、热词清洗、纯 HTTP 下载 / `.part.*` 锁清扫 / 归档符号链接逃逸拦截、CrispASR JSON 解析 / `Speaker N` 与 `A/B` 归一化 / 占位符过滤 / 单调词级校验 / `<=110s` 与超 `110s` 跨窗偏移 / `RC=10` 及超时/启动失败无损降级 / 进程组强杀与有界管道排空 / 本地代理绕过、Silero ONNX VAD 上游等价滞回状态机、双门限近场过滤、`FifoLimiter` 防泄漏 |
| `tests/http_integration.rs` | 19 | 退出码 `2`、鉴权（401）、格式（415）、空/损坏文件（400）、限额（413）、慢速上传超时（408）、FIFO 排队与 `503 + Retry-After: 5`、`/healthz` 非阻塞、全阶段断连 `499` 与零残留、多实例临时目录锁隔离、双门限近场过滤（含 Silero ONNX VAD padding 实测）、Mock `crispasr` VibeVoice CLI + `--align-only`（含占位符过滤与 `RC=10` 降级）、托管 `crispasr --server` 按需拉起 / 转发 / `idle_unload_sec` 强杀回收 / 环境变量 `HTTP_PROXY` 零流量绕过、真实二进制 VAD 闲置卸载重载 + `SIGTERM` 退出码 `0` 验证 |
| `tests/go_compat.rs` | 2 | 在临时目录运行未修改的 `apps/server/internal/provider/*.go`，验证双轨并发（`verbose_json` + `diarized_json`）、`.webm` Opus 上传、热词透传、静音、401/415/400/503 `IsRetryable()`；以及缓存模型存在时的实机 Metal CrispASR 端到端兼容测试 |

> **关于实机 Metal 测试**：`go_compat::go_openai_asr_against_live_crispasr_metal_binary_when_models_cached` 会探测 `/tmp/crispasr-gate/` 或本地缓存中的 `crispasr` 与 `vibevoice-asr-q4_k.gguf`，未找到时自动跳过，不影响 CI 与常规开发机测试通过。

在仓库根目录执行验证：

```bash
# Clippy 静态检查（零告警）
cargo clippy --manifest-path apps/local-infer/Cargo.toml --all-targets -- -D warnings

# 运行全部 64 项单元、HTTP 集成与 Go 兼容测试
cargo test --manifest-path apps/local-infer/Cargo.toml

# 仅运行 HTTP 集成测试
cargo test --manifest-path apps/local-infer/Cargo.toml --test http_integration

# 仅运行 Go openai_asr.go 端到端兼容测试
cargo test --manifest-path apps/local-infer/Cargo.toml --test go_compat

# 检查格式漂移与 apps/server 零改动约束
git diff --check
git status --short apps/server/
```

---

## 容器镜像构建

```bash
# 默认 CPU（支持 linux/amd64 与 linux/arm64，自动打包 CrispASR v0.8.61 + ONNX Runtime v1.22.0）
docker build -t heard-local-infer:latest apps/local-infer

# NVIDIA CUDA（仅支持 linux/amd64，非 x86_64 会在构建期明确报错）
docker build --build-arg CRISPASR_LANE=cuda -t heard-local-infer:cuda apps/local-infer
```

---

## 许可证红线

默认全栈坚持商用友好的宽松许可证（`MIT` / `Apache-2.0` / `BSD` / `ISC` / `Zlib` / `Unicode-3.0`）：
- 默认运行栈：`CrispASR`（MIT）、`VibeVoice-ASR`（MIT）、`Qwen3-ForcedAligner`（Apache-2.0）、`Silero VAD ONNX`（MIT）、`ONNX Runtime`（MIT）、`WeSpeaker CN-Celeb ResNet34-LM`（Apache-2.0）；
- 可选分离器特别说明：`diarize_method: foxnose` 依赖 `wespeaker-resnet34-lm.gguf`（**CC-BY-4.0**），`diarize_method: sortformer` 依赖 `Nemotron-3-Diarization`（**OpenMDW-1.1**），默认均不启用；
- 新增任何 Rust Crate 依赖或外部二进制前，必须确认不含 `GPL`、`LGPL`、`AGPL` 或 `MPL` 传染性许可证；音频解码继续通过运行期进程调用系统 `ffmpeg`，严禁静态链接 `libavcodec`。
