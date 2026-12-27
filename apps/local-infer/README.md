# apps/local-infer（本地 ASR + 场内说话人分离 + 词级时间戳服务）

`heard-local-infer` 是 `heard` 的可选本地重算力推理服务：基于 **Rust 薄守护进程 + 托管官方预编译 [`CrispStrobe/CrispASR`](https://github.com/CrispStrobe/CrispASR) `v0.8.61` 子进程（MIT、C++/`ggml`、零 Python、零 ONNX、零 C-ABI FFI）**，部署在自有 Apple Silicon Mac、NVIDIA GPU 主机或内网 Linux / Windows 服务器上。

**调用方向**：`heard-local-infer` **被动监听 HTTP 端口**（默认 `127.0.0.1:8090`），由 **`apps/server` 主动发起**标准 OpenAI 兼容转写请求（`POST /v1/audio/transcriptions`），零代码替代云端 ASR 并保证敏感会议音频不出私网。

> **许可证与默认档位说明**：
> - **默认推荐栈（全栈零 Python、零 ONNX，MIT / Apache-2.0）**：`CrispASR v0.8.61`（MIT）+ `VibeVoice-ASR`（MIT，原生 24 kHz 直通与长窗说话人分离）+ `Qwen3-ForcedAligner-0.6B Q4_K`（Apache-2.0，~504 MB，按需降采样至 16 kHz 对齐）。Silero VAD 与 WeSpeaker 跨场声纹统一收口在 `apps/server` 侧完成。
> - **Apple Silicon 统一内存实测分档推荐**：
>   - **≥32 GB 统一内存**：推荐 `model_file: "vibevoice-asr-q8_0.gguf"`（~9.01 GB），Metal 实测推理速度比 `q4_k` 快约 **2×**（同样本约 16.0s vs 29.1s）且识别质量更高；
>   - **16 GB 统一内存**：推荐默认 `vibevoice-asr-q4_k.gguf"`（~4.59 GB），内存余量更稳妥。
> - **可选通用后处理分离器许可提示**：若切换到 16 kHz 通用后端并启用 `diarize_method: foxnose`（使用 `wespeaker-resnet34-lm.gguf`，**CC-BY-4.0** 需署名）或 `diarize_method: sortformer`（`Nemotron-3-Diarization`，**OpenMDW-1.1**），请按对应权重协议合规使用；默认 `vibevoice` 的 `diarize_method: native` 无需上述权重。

---

## 核心能力与职责边界

- **负责**：
  1. **原生无碎切转写与场内说话人分离**：默认使用 `--backend vibevoice` 整段长窗转写与内置说话人分离（`--lid-backend off --chunk-seconds 0 --context <热词>`），彻底消除旧 `transcribe.cpp` 0.08s/0.10s 切碎重跑导致的上下文断裂与说话人抖动；将 `"Speaker 0"` / `"A"` 等标签统一归一化为按首次出场编号的 `spk_0 / spk_1 / ...`。
  2. **词级时间戳对齐与无损降级**：对洁净非占位段（自动跳过 `[Hard Speech]`、`[Environmental Sounds]`、`[Music]`、`[Laughter]`、`[Silence]` 等占位段且不篡改原文）按 `<= 110 s` 有界 16 kHz 窗口调用 `crispasr --align-only -am <qwen3-fa.gguf>`，在 `segments[].words[]` 输出单调校验后的 `{word, start, end}`；遇中文快音节 `RC=10` 或解析异常时自动按段重试并无损降级为段级时间轴。
  3. **极简生命周期与内存回收**：`vibevoice` 采用 CLI 子进程执行，单次转写结束即 100% 归还 GPU/系统内存（并规避 `CrispASR v0.8.61 --server` 16 kHz→24 kHz 1.5× 升速缺陷）；16 kHz 通用后端采用托管 `crispasr --server` 子进程，空闲满 `idle_unload_sec`（默认 180 秒）直接 `kill` 子进程归还 100% 内存；客户端断连或优雅停机立即终止在途子进程并无条件清理临时文件。
- **明确不负责**：不主动连 `apps/server`、不承载 Silero VAD / 声纹提取 / 近场过滤、不碰 SQLite 数据库、不保存音频或逐字稿、不维护跨场声纹底库。对外仅暴露 `POST /v1/audio/transcriptions` 与 `GET /healthz`。

---

## 快速开始

```bash
cargo build --manifest-path apps/local-infer/Cargo.toml --release

# 同机回环零配置直接启动（默认监听 127.0.0.1:8090，自动按需拉取 CrispASR v0.8.61 与默认模型）：
./apps/local-infer/target/release/heard-local-infer
```

验证接口：

```bash
curl -fsS http://127.0.0.1:8090/healthz

curl -fsS http://127.0.0.1:8090/v1/audio/transcriptions \
  -F "file=@/path/to/sample.wav" \
  -F "model=local-asr-diarize" \
  -F "response_format=diarized_json" \
  -F "prompt=CoreAudio, Tailscale"
```

---

## 文档导航

- **使用与部署操作指南**：[docs/usage.md](docs/usage.md)
- **配置项与 HTTP 接口参考**：[docs/configuration.md](docs/configuration.md)
- **组件架构说明**：[docs/architecture.md](docs/architecture.md)
- **开发与构建指南**：[docs/development.md](docs/development.md)
- **配置模板与容器**：[config.example.yaml](config.example.yaml) · [Dockerfile](Dockerfile) · [deploy/macos/app.heard.local-infer.plist](deploy/macos/app.heard.local-infer.plist)
