# apps/local-infer（本地 ASR + 场内说话人分离服务）

`heard-local-infer` 是 `heard` 的可选本地重算力推理服务：基于 **Rust 单二进制 + [`handy-computer/transcribe.cpp`](https://github.com/handy-computer/transcribe.cpp) `v0.6.0`（`ggml` + GGUF）**，运行在自有 Apple Silicon Mac、NVIDIA GPU 主机或内网 Linux / Windows 服务器上，通过标准 OpenAI 兼容接口（`POST /v1/audio/transcriptions`）替代云端 ASR，省去按量转写费用并确保敏感会议音频不出私网。

> **状态**：已实现并完成 Apple Silicon Metal 实机基准与 `apps/server` 零代码端到端联调验证。全栈仅使用商用友好宽松许可证（`MIT / Apache-2.0 / BSD / ISC / Zlib / Unicode-3.0 / OpenMDW-1.1`，零 GPL/LGPL/MPL）。

---

## 职责边界

- **负责**：
  1. **前置语音活动检测与有界切块**：`silero-vad-v6.2-F32.gguf`（1.2 MB）配合最长停顿寻优切分（`<= 28s`）与精确采样点偏移，压制静音及底噪幻觉。
  2. **双语热词转写**：`Qwen3-ASR-1.7B-Q8_0.gguf`（2.19 GB），原生输出中文/中英混说标点与大小写，支持 `<= 50` 个个人热词上下文引导。
  3. **场内说话人分离与 10ms 轮次对齐重转写**：在 `response_format=diarized_json` 时运行 `Nemotron-3-Diarization-BF16.gguf`（199 MB，最多 8 人），对跨说话人分段按 10ms 轮次边界直切 PCM 重转写（跳过二次 VAD 防止吞掉亚秒级短插话），输出按首次出场排序的 `spk_0 / spk_1 / ...`；在 `verbose_json`（如电脑双轨左声道 `[我]`）时自动跳过分离以节省算力。
  4. **按需懒加载、子进程空闲彻底卸载与并发零留存**：HTTP 主进程不触碰 GPU 驱动，启动及闲置卸载后常驻仅占 `~7.7 MB` RSS（物理 Footprint `~2.3 MB`）；首条有效音频到达时按需拉起同二进制 `--internal-worker` 子进程加载模型（`~0.35s`），队列闲置满 **180 秒（3 分钟）**直接退出子进程把 GPU 管线与内存 100% 退还系统；默认 `1` 活跃槽 + `1` FIFO 等待槽无损承接双轨并发（超限返回 `503` + `Retry-After: 5`），客户端断连立即触发 `499` 中止推理并无条件清理请求级临时目录。
- **明确不负责**：不碰 `apps/server` 的 SQLite 数据库、不维护跨场声纹底库、不做跨场认人（跨场声纹匹配继续由 `apps/server` 内置自闭环引擎统一完成）。

---

## 快速开始

### 1. 构建并启动服务

需本机已安装 Rust（`1.89+`）与 `ffmpeg`（16 kHz 16-bit PCM WAV 走内置纯 Rust 直读，Ogg Opus / M4A / MP3 / FLAC 需 `ffmpeg` 解码）。默认采用**按需懒加载 + 闲置 3 分钟自动卸载**（首次收到非静音请求时自动通过纯 HTTP 下载缺失的 `libtranscribe` 与 3 个 GGUF 模型到 `~/.cache/heard-local-infer/`，也可手动加 `--preload` 在启动时立即拉取预热；国内网络可设环境变量 `HF_ENDPOINT=https://hf-mirror.com`）：

```bash
cargo build --manifest-path apps/local-infer/Cargo.toml --release

LOCAL_INFER_API_KEY="replace-with-local-infer-secret" \
  ./apps/local-infer/target/release/heard-local-infer
```

### 2. 验证健康状态与转写接口

```bash
curl -fsS http://127.0.0.1:8090/healthz

curl -fsS http://127.0.0.1:8090/v1/audio/transcriptions \
  -H "Authorization: Bearer replace-with-local-infer-secret" \
  -F "file=@/path/to/sample.wav" \
  -F "model=local-asr-diarize" \
  -F "response_format=diarized_json" \
  -F "language=zh" \
  -F "prompt=CoreAudio, Tailscale, Silero"
```

### 3. 零代码接入 `apps/server`

修改 `apps/server/config.yaml` 中的 `asr` 段并重启 `apps/server`（无需改动任何 Go 代码）：

```yaml
asr:
  provider: "openai_compat"
  base_url: "http://127.0.0.1:8090/v1" # 跨网推荐填 Tailscale/WireGuard 内网地址 http://100.x.y.z:8090/v1
  api_key: "replace-with-local-infer-secret"
  # 命名须含 "diarize"（触发 diarized_json），且不以 "gpt-4o-transcribe-diarize" 开头（保留热词 prompt 透传）
  model: "local-asr-diarize"
  language: "zh"
```

---

## Apple M1 Max 实测基准（脱敏汇总）

测试环境：Apple M1 Max（64 GB 统一内存），`transcribe.cpp` `v0.6.0` Metal 后端，`heard-local-infer --release`，`Silero VAD v6.2 F32` + `Qwen3-ASR 1.7B Q8_0` + `Nemotron 3 Diarization BF16`。

| 测试项 | 音频时长 | 模式 | 端到端耗时 | 综合 RTF | 关键质量与资源指标 |
|---|---:|---|---:|---:|---|
| **默认空载待机 / 按需子进程加载（`mmap`）** | — | 默认懒加载 / `--preload` | **0.25 – 0.36 s** | — | 待机与闲置 3 分钟卸载后 RSS 均严格为 **~7.7 MB**（Footprint **~2.3 MB**）；活跃期子进程常驻约 **558 MB** |
| **纯零静音门控**（16 kHz WAV） | 5.00 s | `diarized_json` | **0.001 s** | `0.0002x` | 短路跳过 VAD/ASR/分离，`segments: []`（零幻觉） |
| **`-54 dBFS` 60 Hz 交流底噪**（WAV） | 5.00 s | `diarized_json` | **0.003 s** | `0.0006x` | Silero VAD 2.0 ms 过滤，`segments: []`（零幻觉） |
| **真实录音笔环境摩擦底噪段**（WAV） | 120.00 s | `diarized_json` | **0.043 s** | `0.0004x` | Silero VAD 33.5 ms 压制衣领摩擦噪声，`segments: []` |
| **双人中英混说合成对话**（含 `<0.9s` 短插话与 7 个技术热词） | 46.32 – 47.02 s | `diarized_json` | **3.63 – 4.39 s** | **`0.077x – 0.095x`** | 热词命中率 **`2/7 → 7/7`**（`Meijia+Sinji`）/ `5/7`（粤语腔 `Sinji`），说话人帧准确率 **`100.0%`** |
| **真实录音笔多人会议长录音**（48 kHz Ogg Opus） | 1434.64 s（23m54s） | `diarized_json` | **37.01 – 37.14 s** | **`0.0258x – 0.0259x`** | VAD `0.39 s` + ASR `16.66 s` + Diar `2.90 s` + 轮次重转写 `15.36 s`；峰值 RSS **1348.4 MB** |

> 综合吞吐 **RTF ≈ 0.026x**（约 **38.6× 实时倍速**），远优于 `apps/server` 默认 45 分钟切片 / 5 分钟 HTTP 超时所需的 `RTF <= 0.10x` 门槛。

---

## 文档与交付物导航

- **部署与运维操作指南**：[docs/usage.md](docs/usage.md)（原生库准备、`hf-mirror` 镜像加速、Tailscale 组网、macOS `launchd` 常驻、Linux CPU/Vulkan/CUDA Docker 部署与排障）
- **配置项与 HTTP 接口参考**：[docs/configuration.md](docs/configuration.md)（CLI / 环境变量 / YAML 全参数表、启动退出码 `2` 校验契约、HTTP 请求响应与错误码映射）
- **内部架构与开发指南**：[docs/development.md](docs/development.md)（模块分解、10ms 轮次对齐重转写设计、GPU 串行与 `499` 断连取消不变量、跨平台动态库 ABI 校验与测试命令）
- **配置与部署模板**：
  - 配置示例：[config.example.yaml](config.example.yaml)
  - macOS LaunchAgent 模板：[deploy/macos/app.heard.local-infer.plist](deploy/macos/app.heard.local-infer.plist)
  - Linux 多架构 Dockerfile：[Dockerfile](Dockerfile)
- **系统级声纹与本地推理边界设计**：[docs/local-infer-architecture.md](../../docs/local-infer-architecture.md)
