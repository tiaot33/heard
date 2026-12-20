# apps/local-infer（本地 ASR + 场内说话人分离服务）

`heard-local-infer` 是 `heard` 的可选本地重算力推理服务：基于 **Rust 单二进制 + [`handy-computer/transcribe.cpp`](https://github.com/handy-computer/transcribe.cpp) `v0.6.0`（`ggml` + GGUF）**，部署在自有 Apple Silicon Mac、NVIDIA GPU 主机或内网 Linux / Windows 服务器上。

**调用方向**：`heard-local-infer` 自身**被动监听 HTTP 端口**（默认 `127.0.0.1:8090`），由 **`apps/server` 主动发起**标准 OpenAI 兼容转写请求（`POST /v1/audio/transcriptions`），从而零代码替代云端 ASR、省去按量转写费用并确保敏感会议音频不出私网。

> **当前状态**：已完成全部核心功能实现，并通过 **Apple Silicon（M1 Max Metal）实机基准**与 **`apps/server` 零代码端到端联调**。Linux NVIDIA CUDA / Vulkan 与 Windows 节点已完成构建和运行期适配，但**尚未在真机完成完整长录音吞吐基准**。全栈仅使用商用友好宽松许可证（`MIT / Apache-2.0 / BSD / ISC / Zlib / Unicode-3.0 / OpenMDW-1.1`，零 GPL/LGPL/MPL）。

---

## 核心能力与职责边界

- **负责**：
  1. **前置静音抑制与常驻内存受控的长录音 VAD**：内置 `Silero VAD v6.2`（1.2 MB）过滤静音与环境底噪幻觉，对外开放分块流式 `POST /v1/audio/vad`（8–24 小时 `.ogg` 峰值 RSS `< 256 MiB`），并为转写按 `<= 28s` 有界分块与 `1.5s` 滑窗重叠防丢字。
  2. **双语热词转写**：内置 `Qwen3-ASR 1.7B Q8_0`（2.19 GB），输出带标点与大小写的中文/中英混说逐字稿，支持 `<= 256` 个个人热词（`<= 4096` 字符，保留多行/引号/转义词内 `,`/`;`）上下文引导。
  3. **按需场内说话人分离**：`diarized_json` 模式下运行 `Nemotron 3 Diarization BF16`（199 MB，最多 8 人）并对跨说话人分段按 10ms 轮次中点直切重转写（跳过极短空切片避免整段坍缩），输出按首次出场排序的 `spk_0 / spk_1 / ...`；`verbose_json`（如电脑双轨左轨 `[我]`）自动跳过分离以节省算力。
  4. **无状态声纹向量提取**：对外开放 `POST /v1/audio/speaker-embeddings`，通过 Rust 原生 `ort`（`load-dynamic`）加载纯 Apache-2.0 `WeSpeaker` ONNX 模型（默认 `cnceleb_resnet34_LM.onnx`，256 维），自动适配 3D Kaldi 80 维 Fbank 与 2D 原始波形，按需下载并随 `idle_unload_sec` 自动卸载。
  5. **低占用待机、优雅停机与并发零留存**：HTTP 主进程零 GPU 驱动接触，启动及闲置卸载后常驻仅约 `7.7 MB` RSS；父子进程通过私有 PCM 临时文件交接消除 2× 内存峰值；空闲满 **180 秒**自动退出子进程归还全部 GPU/RAM；优雅停机对在途和排队请求统一返回 `503 + Retry-After`（绝不返回 `499`），客户端主动断连触发 `499` 即时中止并无条件清理临时文件；启动自动清扫遗留 `.part.*` 下载残留。
- **明确不负责**：不主动连 `apps/server`、不碰 SQLite 数据库、不保存音频或逐字稿、不维护跨场声纹底库（声纹底库、余弦匹配与历史追认继续由 `apps/server` SQLite 闭环完成）。

---

## 快速开始

### 1. 构建并启动 `heard-local-infer`

需本机已安装 Rust（`1.89+`）与 `ffmpeg`（16 kHz 16-bit PCM WAV 走内置纯 Rust 直读，Ogg Opus / WebM Opus / M4A / MP3 / FLAC 与非 16 kHz WAV 需 `ffmpeg` 解码）。默认采用按需懒加载：首次收到非静音转写请求时自动通过纯 HTTP 下载缺失的 `libtranscribe` 与 3 个 GGUF 模型到 `~/.cache/heard-local-infer/`（也可加 `--preload` 在启动时预热；国内网络可设 `HF_ENDPOINT=https://hf-mirror.com`）：

```bash
cargo build --manifest-path apps/local-infer/Cargo.toml --release

# 同机回环零配置直接启动（默认监听 127.0.0.1:8090，无需 api_key 与配置文件）：
./apps/local-infer/target/release/heard-local-infer
```

### 2. 验证健康检查与转写接口

```bash
curl -fsS http://127.0.0.1:8090/healthz

curl -fsS http://127.0.0.1:8090/v1/audio/transcriptions \
  -F "file=@/path/to/sample.ogg" \
  -F "model=heard-local-infer" \
  -F "response_format=diarized_json" \
  -F "language=zh" \
  -F "prompt=CoreAudio, Tailscale, Silero"
```

### 3. 零配置 / 极简接入 `apps/server`

- **同机（场景 1）**：保持 `heard-local-infer` 运行并直接启动 `heard serve`，服务端自动安全探测 `http://127.0.0.1:8090/healthz` 接入，**无需写任何配置**。
- **跨机（场景 2：公网 VPS + 家里 Mac）**：在推理节点把 `server.listen_addr` 绑到 Tailscale IP（如 `100.x.y.z:8090`）并设 `auth.api_key`，然后在**服务端** `apps/server/config.yaml` 中填写顶层 `local_infer:` 块并重启即可：

```yaml
# 文件位置：apps/server/config.yaml（服务端配置，不是 local-infer 的配置）
local_infer:
  url: "http://100.x.y.z:8090"
  api_key: "replace-with-local-infer-secret"
```

> 跨机部署时需把推理节点 `heard-local-infer` 自己配置中的 `server.listen_addr` 绑定到本机 Tailscale / WireGuard 虚拟网卡 IP（切勿裸露在公网），详见 [docs/usage.md](docs/usage.md)。

---

## Apple M1 Max 实测基准摘要

测试环境：Apple M1 Max（64 GB 统一内存），`transcribe.cpp` `v0.6.0` Metal 后端，`heard-local-infer --release`，默认三模型栈（`Silero VAD v6.2 F32` + `Qwen3-ASR 1.7B Q8_0` + `Nemotron 3 Diarization BF16`）。

| 测试项 | 音频时长 | 模式 | 端到端耗时 | 综合 RTF | 关键质量与资源指标 |
|---|---:|---|---:|---:|---|
| **默认待机 / 按需子进程加载（`mmap`）** | — | 懒加载 / `--preload` | **0.25 – 0.36 s** | — | 待机与闲置 180 秒卸载后 RSS 均严格为 **~7.7 MB**（物理 Footprint **~2.3 MB**）；活跃期子进程常驻约 **558 MB** |
| **纯零静音门控**（16 kHz WAV） | 5.00 s | `diarized_json` | **0.001 s** | `0.0002x` | 父进程直接短路（不拉起子进程），`segments: []`（零幻觉） |
| **`-54 dBFS` 60 Hz 交流底噪**（WAV） | 5.00 s | `diarized_json` | **0.003 s** | `0.0006x` | Silero VAD 2.0 ms 过滤，`segments: []`（零幻觉） |
| **真实录音笔环境摩擦底噪段**（WAV） | 120.00 s | `diarized_json` | **0.043 s** | `0.0004x` | Silero VAD 33.5 ms 压制衣领摩擦噪声，`segments: []` |
| **双人中英混说合成对话**（含 `<0.9s` 短插话与 7 个技术热词） | 46.32 – 47.02 s | `diarized_json` | **3.63 – 4.39 s** | **`0.077x – 0.095x`** | 热词命中率 **`2/7 → 7/7`**（`Meijia+Sinji`）/ `5/7`（粤语腔 `Sinji`），说话人帧准确率 **`100.0%`** |
| **真实录音笔多人会议长录音**（48 kHz Ogg Opus） | 1434.64 s（23m54s） | `diarized_json` | **37.01 – 37.14 s** | **`0.0258x – 0.0259x`** | VAD `0.39 s` + ASR `16.66 s` + Diar `2.90 s` + 轮次重转写 `15.36 s`；峰值 RSS **1348.4 MB** |

> 综合吞吐 **RTF ≈ 0.026x**（约 **38.6× 实时倍速**），远优于 `apps/server` 默认 45 分钟切片 / 5 分钟 HTTP 超时所需的 `RTF <= 0.10x` 门槛。

---

## 文档与交付物导航

- **使用与部署操作指南**：[docs/usage.md](docs/usage.md) — 原生库准备、`hf-mirror` 镜像加速、两侧配置文件接入 `apps/server`、macOS `launchd` 常驻、Linux CPU/Vulkan/CUDA Docker 部署与排障。
- **配置项与 HTTP 接口参考**：[docs/configuration.md](docs/configuration.md) — CLI / 环境变量 / YAML 全量参数表、退出码 `2` 校验契约、HTTP 请求响应格式与错误码映射。
- **组件架构说明**：[docs/architecture.md](docs/architecture.md) — 系统边界、父子进程隔离与空闲卸载机制、端到端推理流水线、并发排队与 `499` 断连取消状态机、关键架构决策与实测限制。
- **开发与构建指南**：[docs/development.md](docs/development.md) — 本地编译调试、`libtranscribe` ABI 校验与动态库加载排查、单测/集成测试/`go_compat` 兼容测试、跨平台打包与许可证红线。
- **配置与部署模板**：
  - 配置示例：[config.example.yaml](config.example.yaml)
  - macOS LaunchAgent 模板：[deploy/macos/app.heard.local-infer.plist](deploy/macos/app.heard.local-infer.plist)
  - Linux 多架构 Dockerfile：[Dockerfile](Dockerfile)
- **系统级声纹与本地推理边界设计**：[docs/local-infer-architecture.md](../../docs/local-infer-architecture.md)
