# apps/local-infer（Apple Silicon MLX 极简本地推理服务）

`heard-local-infer` 是 `heard` 的可选本地重算力推理服务：基于 **极简 Python（`uv` + FastAPI + [`mlx-audio`](https://github.com/Blaizzy/mlx-audio)，全栈 MIT / Apache-2.0 / BSD）**，在 Apple Silicon Mac 上通过原生 Apple MLX + Metal 满速运行本地长音频转写、说话人分离与词级时间戳对齐。

**调用方向**：`heard-local-infer` **被动监听 HTTP 端口**（默认 `127.0.0.1:8090`），由 **`apps/server` 主动发起**标准 OpenAI 兼容转写请求（`POST /v1/audio/transcriptions`），与云端 ASR 零协议差异，并保证敏感音频完全不出本地私网。

> **M1 Max (64 GB) 实测性能（对照旧 CrispASR 提速 7～10×）**：
> - **默认推荐模型**：`mlx-community/VibeVoice-ASR-8bit`（~9.5 GB，MIT）+ `mlx-community/Qwen3-ForcedAligner-0.6B-bf16`（~1.75 GB，Apache-2.0，BF16 全精度对齐）
> - **8 分钟多说话人密集会议**：**86 秒**（**5.6× 实时速度**，解码 **36 tok/s**，峰值 GPU 显存 13.6 GB；切 `4bit` 可达 **63～66 秒 / 7.3× 实时**）
> - **20 分钟多说话人密集会议（单遍直出）**：**242 秒（4 分钟）**（**5.0× 实时速度**，解码 **30 tok/s**，峰值 GPU 显存 17.8 GB，3 说话人纯度 100%、零时间漂移；切 `4bit` 为 180 秒）
> - **空载待机内存**：空闲满 `idle_unload_sec`（默认 180 秒）自动终止独立 MLX Worker 子进程，100% 归还 GPU 与系统内存（主 HTTP 进程常驻仅 ~30 MB）。

---

## 核心能力与职责边界

- **负责**：
  1. **原生 MLX 长窗转写与说话人分离**：调用 `mlx-audio` 托管 `VibeVoice-ASR-8bit`（可选更轻量的 `4bit`），24 kHz 单声道直入，原生透传个人热词（`prompt` → `hotwords`），输出按首次出场编号的 `spk_0 / spk_1 / ...`。
  2. **词级时间戳对齐与无损降级**：对洁净非占位段（自动跳过 `[Hard Speech]`、`[Music]`、`[Silence]` 等占位段且不篡改原文）调用 `Qwen3-ForcedAligner-0.6B-bf16` 产出单调校验后的 `words[]`，单段异常自动无损降级为段级时间戳。
  3. **跨机安全与 Mac 友好治理**：非回环绑定强制 Bearer API Key；单槽 FIFO 排队防 OOM（满队返 `503 + Retry-After: 5`）；客户端断连秒级 `SIGKILL` 独立 Worker 释放 Metal GPU；空闲超时或调用 `POST /v1/runtime/unload` 立即归还全部内存。
- **明确不负责**：不主动连 `apps/server`、不承载 Silero VAD / WeSpeaker 跨场声纹（均在 `apps/server` 侧完成）、不碰 SQLite、不保存音频或逐字稿。对外仅暴露 `GET /healthz`、`POST /v1/audio/transcriptions` 与 `POST /v1/runtime/unload`。

---

## 快速开始（Apple Silicon Mac）

需提前安装 [`uv`](https://docs.astral.sh/uv/) 与 `ffmpeg`（`brew install uv ffmpeg`）。

**免 clone 直接安装为全局命令（推荐，也供 LaunchAgent 常驻使用）**：

```bash
# 从 Git 仓库子目录直接安装到 ~/.local/bin/heard-local-infer（可加 @v0.1.7 锁定版本）
uv tool install --force "git+https://github.com/tiaot33/heard.git#subdirectory=apps/local-infer"
heard-local-infer --version

# 同机回环零配置启动（默认监听 127.0.0.1:8090，懒加载模型；国内网络建议设 HF_ENDPOINT）
HF_ENDPOINT=https://hf-mirror.com heard-local-infer
```

**已在本地 clone 仓库时（源码安装或开发调试）**：

```bash
# 安装为全局命令（修改源码后重装可加 --reinstall-package heard-local-infer）
uv tool install --force ./apps/local-infer

# 或直接在目录内运行
cd apps/local-infer
uv sync
HF_ENDPOINT=https://hf-mirror.com uv run heard-local-infer
```

验证接口：

```bash
curl -fsS http://127.0.0.1:8090/healthz

curl -fsS http://127.0.0.1:8090/v1/audio/transcriptions \
  -F "file=@/path/to/sample.wav" \
  -F "model=heard-local-infer" \
  -F "response_format=diarized_json" \
  -F "prompt=CoreAudio, Tailscale"
```

---

## 文档导航

- **使用与部署指南**：[docs/usage.md](docs/usage.md)
- **配置与接口参考**：[docs/configuration.md](docs/configuration.md)
- **组件架构说明**：[docs/architecture.md](docs/architecture.md)
- **开发与测试指南**：[docs/development.md](docs/development.md)
- **配置模板与 LaunchAgent**：[config.example.yaml](config.example.yaml) · [deploy/macos/app.heard.local-infer.plist](deploy/macos/app.heard.local-infer.plist)
