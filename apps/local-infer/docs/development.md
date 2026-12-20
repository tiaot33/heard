# 开发与构建指南

本文面向修改、编译、调试或打包 `apps/local-infer` 的贡献者。系统上下文、进程隔离、推理流水线与架构决策请先阅读 [组件架构说明](architecture.md)。

---

## 开发环境要求

- **Rust 工具链**：`1.92+`（`Cargo.toml` 声明 `edition = "2024"`、`rust-version = "1.92"`）。
- **`ffmpeg`**（可选但推荐）：用于压缩音频（Ogg Opus / WebM Opus / M4A / MP3 / FLAC）和非 16 kHz WAV 的解码测试。
- **Go 工具链**（可选）：运行 `tests/go_compat.rs` 与 `apps/server/internal/provider/openai_asr.go` 做端到端协议兼容测试时需要 `go` 在 `PATH` 中；未安装时该测试会自动跳过。

---

## 代码目录导航

```text
apps/local-infer/
├── Cargo.toml / Cargo.lock
├── config.example.yaml          # 全量注释配置模板（单测校验零未知字段）
├── Dockerfile                   # Linux 多架构（cpu-vulkan / cuda）构建镜像
├── deploy/macos/                # macOS LaunchAgent 模板
├── src/
│   ├── main.rs                  # 入口：--internal-worker 分发、配置加载、先绑端口再启引擎
│   ├── config.rs                # CLI / ENV / YAML 合并与 Fail-Fast 校验（退出码 2）
│   ├── server.rs                # Axum/Hyper HTTP 服务、FifoLimiter、断连探针、临时目录锁
│   ├── audio.rs                 # 格式校验、纯 Rust WAV 直读、流式 PCM 落盘与分块 VAD 解码
│   ├── hotwords.rs              # 多语种/多行/引号转义热词解析与 256 词 / 4096 字预算截断
│   ├── engine.rs                # GpuWorkerEngine、私有 PCM 文件 IPC、懒加载 TranscribeCppRuntime
│   ├── voiceprint.rs            # Rust Kaldi 80 维 Fbank + ort(load-dynamic) WeSpeaker 声纹提取
│   ├── pipeline.rs              # VAD 分块、滑窗去重、Nemotron 10ms 轮次对齐重转写
│   ├── ffi.rs                   # libloading 动态加载、contract.json 与 12 结构体 ABI 校验
│   └── download.rs              # 启动 .part.* 清扫、本地 HF 缓存探测、GGUF/ONNX/ORT 原子下载
└── tests/
    ├── http_integration.rs      # HTTP 边界、队列、503、499 断连与临时目录隔离集成测试
    └── go_compat.rs             # 调用未修改的 apps/server Go 客户端做端到端兼容验证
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

若本机已有预下载的原生库和模型，可通过环境变量直接指向它们，避免重复下载：

```bash
LOCAL_INFER_API_KEY="dev-secret" \
LOCAL_INFER_NATIVE_LIB_DIR="/path/to/transcribe-native-dir" \
LOCAL_INFER_CACHE_DIR="/path/to/gguf-models-dir" \
LOCAL_INFER_AUTO_DOWNLOAD="false" \
  ./apps/local-infer/target/release/heard-local-infer --preload
```

---

## `libtranscribe` ABI 契约与动态库加载排查

`apps/local-infer` 不在 `build.rs` 静态编译 C++，而是在 `--internal-worker` 子进程运行期通过 `libloading` 加载预编译动态库（`libtranscribe.dylib` / `libtranscribe.so` / `transcribe.dll`）。

### 加载与三道强制校验（`src/ffi.rs`）

1. **搜索路径**（未显式设置 `models.native_lib_dir` / `LOCAL_INFER_NATIVE_LIB_DIR` / `TRANSCRIBE_LIBRARY` 时）：
   `<exe>/lib/<lib>` → `<exe>/transcribe-native/<lib>` → `<exe>/<lib>` → `<cache_dir>/../native/<tarball_stem>/<lib>` → `<cache_dir>/../native/<lib>` → `/usr/local/lib/heard-local-infer/<lib>`（仅 Unix）。
2. **平台装载行为**：Windows 显式使用 `LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR | LOAD_LIBRARY_SEARCH_DEFAULT_DIRS`，确保同目录的 `ggml*.dll` 无需写入全局 `PATH` 即可就近加载。
3. **三道 ABI 校验**（任一失败直接报错，绝不向不兼容 C 布局传结构体）：
   - 若同目录存在 `contract.json`，校验 `version == "0.6.0"` 且 `header_hash == "bbf5386cbd965136"`；
   - 调用 `transcribe_version()` 校验返回值严格等于 `"0.6.0"`；
   - 对全部 12 个跨 FFI 结构体逐一调用 `transcribe_abi_struct_size` 与 `transcribe_abi_struct_align`，核对与 Rust `size_of` / `align_of` 完全一致（64 位平台另附编译期 `const _` 大小断言）。

### 升级 `transcribe.cpp` 版本时的检查清单

升级上游 `transcribe.cpp` 版本时，需同步更新并验证以下位置：
- `src/ffi.rs`：`EXPECTED_TRANSCRIBE_VERSION`、`PUBLIC_HEADER_HASH`、所有 `#[repr(C)]` 结构体定义、64 位大小断言与 `platform_release_tarballs` 文件名；
- `src/download.rs`：`DEFAULT_NATIVE_RELEASE_BASE_URL`；
- `Dockerfile`：`ARG TRANSCRIBE_CPP_VERSION`；
- 实机运行加载测试确认 12 个结构体 size/align 与 `transcribe_init_backends` 通过。

---

## 测试套件与验证命令

当前套件共 **31 项测试**，均可在无真实模型/无 GPU 环境下跑通（依赖 Mock 后端与本地临时目录）：

| 测试模块 | 数量 | 覆盖范围 |
|---|---:|---|
| 单元测试（`src/*.rs`） | 22 | 配置优先级与校验、`config.example.yaml` 零未知键、7 格式校验（含 `.webm`）与原生 WAV 解码、热词清洗与 50 词 / 800 字截断、纯 HTTP 下载与 206/损坏回滚、`HLIF` IPC 帧编解码、`contract.json` 校验、VAD 分块打包/滑窗去重/10ms 轮次对齐重转写与回退、`FifoLimiter` 防泄漏 |
| `tests/http_integration.rs` | 7 | 退出码 `2`、鉴权（401）、格式（415）、空/损坏文件（400）、`Content-Length` 与 chunked 限额（413）、慢速上传超时（408）、双轨 FIFO 排队与第 3 路 `503 + Retry-After: 5`、`/healthz` 非阻塞、上传/排队/晋升竞态/推理/异步 `ffmpeg` 中途断连即时取消与零残留、多实例共享 `temp_dir` 锁隔离、`.webm` Opus 上传解码转写 |
| `tests/go_compat.rs` | 2 | 在临时目录拷贝运行未修改的 `apps/server/internal/provider/*.go`，验证双轨并发（`verbose_json` + `diarized_json`）、`.webm` Opus 上传、热词透传、静音、401/415/400/503 `IsRetryable()`；以及实机 Metal 二进制重命名 + 懒加载/空闲卸载/重载验证 |

> **关于实机 Metal 测试**：`ffi::tests::loads_local_metal_libtranscribe_when_present` 与 `go_compat::go_openai_asr_against_live_transcribe_cpp_metal_binary_when_models_cached` 会在本机未找到预置原生库或 `~/.cache/huggingface/hub` 模型缓存时自动跳过，不影响 CI 与常规开发机测试通过。

在仓库根目录执行验证：

```bash
# 运行全部 31 项单元、HTTP 集成与 Go 兼容测试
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

## 跨平台打包与容器构建

- **二进制重命名兼容**：`main.rs` 启动时通过 `register_current_exe_as_worker()` 记录当前可执行文件绝对路径，因此即使打包或部署时将二进制重命名，拉起 `--internal-worker` 子进程仍能定位自身。
- **离线压缩包目录约定**：将 `heard-local-infer`（或 `heard-local-infer.exe`）放在目录根部，将对应平台的 `libtranscribe.{dylib,so}` / `transcribe.dll`、所有 `*ggml*` 动态库与 `contract.json` 放入同级 `lib/` 目录即可开箱即用。
- **Linux 容器镜像构建**：
  ```bash
  # 默认 CPU / Vulkan（支持 linux/amd64 与 linux/arm64）
  docker build -t heard-local-infer:latest apps/local-infer

  # NVIDIA CUDA 12（仅支持 linux/amd64，非 x86_64 会在构建期明确报错）
  docker build --build-arg NATIVE_LANE=cuda -t heard-local-infer:cuda apps/local-infer
  ```

---

## 许可证红线

全栈坚持商用友好的宽松许可证（`MIT` / `Apache-2.0` / `BSD` / `ISC` / `Zlib` / `Unicode-3.0` / `OpenMDW-1.1`）：
- 新增任何 Rust Crate 依赖或原生库前，必须确认不含 `GPL`、`LGPL`、`AGPL` 或 `MPL` 传染性许可证；
- 音频解码继续通过运行期进程调用系统 `ffmpeg`，严禁静态链接 `libavcodec` 等 LGPL/GPL 库。
