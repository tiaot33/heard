# 使用与部署操作指南

本文面向需要在自有 Mac / Linux / Windows 算力节点部署 `heard-local-infer` 并接入 `apps/server` 的操作者。参数详情见 [配置与 HTTP 接口参考](configuration.md)，架构说明见 [组件架构说明](architecture.md)。

---

## 1. 准备 `CrispASR` 二进制与音频解码依赖

`heard-local-infer` 为薄 Rust 守护进程（零 Python、零 ONNX、零 C-ABI FFI），运行期托管官方预编译 [`CrispStrobe/CrispASR`](https://github.com/CrispStrobe/CrispASR) `v0.8.61`（MIT）二进制执行重型本地 ASR 与词级对齐。Silero VAD 与 WeSpeaker 跨场声纹统一运行在 `apps/server` 侧。

1. **安装 `ffmpeg`**（16 kHz 16-bit PCM WAV 走内置纯 Rust 直读；Ogg Opus / WebM Opus / M4A / MP3 / FLAC 与非 16 kHz WAV 需 `ffmpeg`）：
   - macOS：`brew install ffmpeg`
   - Debian / Ubuntu：`sudo apt-get install -y ffmpeg`
   - Windows：`winget install Gyan.FFmpeg`（或设 `server.ffmpeg_bin`）

2. **准备 `crispasr` 二进制（二选一）**：
   - **自动拉取（默认，macOS / Linux）**：保持 `models.auto_download: true`，首次非静音转写会自动下载官方 `v0.8.61` 预编译包到 `~/.cache/heard-local-infer/crispasr/v0.8.61/`（可通过 `LOCAL_INFER_CRISPASR_RELEASE_BASE_URL` 覆盖镜像前缀）。
   - **手动放置（离线内网或 Windows）**：从 `CrispStrobe/CrispASR` `v0.8.61` Releases 下载对应平台压缩包，解压后设置 `models.crispasr_bin`（或 `LOCAL_INFER_CRISPASR_BIN`，保留同目录 `libc2pa_c.dylib` 等伴生动态库）：
     - macOS Apple Silicon（Metal）：`crispasr-macos-arm64.tar.gz`（~18.5 MiB）
     - macOS Intel：`crispasr-macos-x86_64.tar.gz`
     - Linux `x86_64`（CUDA）：`crispasr-linux-x86_64-cuda.tar.gz`
     - Linux `x86_64`（CPU）：`crispasr-linux-x86_64.tar.gz`
     - Linux `aarch64`：`crispasr-linux-arm64.tar.gz`
     - Windows `x86_64`：`crispasr-windows-x86_64-cuda.zip` / `crispasr-windows-x86_64-cpu.zip`

---

## 2. 默认模型栈、内存档位与许可证

所有模型默认缓存在 `~/.cache/heard-local-infer/models/`，支持 `HF_ENDPOINT=https://hf-mirror.com` 镜像加速及本机 HuggingFace 缓存软链复用。若镜像站返回 `HTTP 429` 限流，下载器会自动按 `Retry-After` 或指数退避重试；若仍被限流，请取消设置 `HF_ENDPOINT`（或设为 `https://huggingface.co`）回退直连，或配置 `HF_TOKEN`。

| 角色 | 默认仓库 / 文件 | 体积 | 许可证 | 说明 |
|---|---|---:|---|---|
| **主 ASR + 原生说话人分离** | `cstr/vibevoice-asr-GGUF` / `vibevoice-asr-q4_k.gguf` | ~4.59 GB | **MIT** | **16 GB 机器推荐**默认档位（`Q4_K_M`）；**Apple Silicon ≥32 GB 统一内存强烈推荐**切换 `model_file: "vibevoice-asr-q8_0.gguf"`（~9.01 GB，Metal 实测速度比 `q4_k` 快 ~2× 且精度更高） |
| **词级时间戳对齐器** | `cstr/qwen3-forced-aligner-0.6b-GGUF` / `qwen3-forced-aligner-0.6b-q4_k.gguf` | ~504 MB | **Apache-2.0** | 仅对洁净非占位段通过 `--align-only`（16 kHz）调用；置空 `aligner_file: ""` 可关闭 |

> **备选后处理分离器许可说明**：当 `models.backend` 设为 16 kHz 通用后端（如 `qwen3`、`firered-asr`）并启用 `models.diarize_method: foxnose` 时，CrispASR 会拉取 `wespeaker-resnet34-lm.gguf`（**CC-BY-4.0**，需署名）；启用 `sortformer` 时会拉取 `Nemotron-3-Diarization`（**OpenMDW-1.1**）。默认 `vibevoice` + `diarize_method: native` 不使用上述模型。

---

## 3. 零代码接入 `apps/server`

- **同机部署（场景 1）**：直接运行 `heard-local-infer`（默认监听 `127.0.0.1:8090`，回环免密），`apps/server` 自动探测 `/healthz` 接入。
- **跨机部署（场景 2：公网 VPS + 家里 Mac / GPU 机）**：
  1. 在推理节点 `~/.config/heard-local-infer/config.yaml` 绑定 Tailscale / WireGuard IP 并设置强随机 `auth.api_key`：
     ```yaml
     server:
       listen_addr: "100.x.y.z:8090"
     auth:
       api_key: "replace-with-a-strong-random-secret"
     ```
  2. 在 `apps/server/config.yaml` 写入顶层 `local_infer:` 块并重启 `apps/server`：
     ```yaml
     local_infer:
       url: "http://100.x.y.z:8090"
       api_key: "replace-with-a-strong-random-secret"
     ```

---

## 4. macOS `launchd` 与 Linux Docker 部署

### macOS `launchd`

```bash
cargo build --manifest-path apps/local-infer/Cargo.toml --release
sudo install -m 0755 apps/local-infer/target/release/heard-local-infer /usr/local/bin/heard-local-infer

mkdir -p ~/.config/heard-local-infer
cp apps/local-infer/config.example.yaml ~/.config/heard-local-infer/config.yaml
chmod 600 ~/.config/heard-local-infer/config.yaml

sed "s|/Users/YOUR_USERNAME|$HOME|g" \
  apps/local-infer/deploy/macos/app.heard.local-infer.plist \
  > ~/Library/LaunchAgents/app.heard.local-infer.plist
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/app.heard.local-infer.plist
curl -fsS http://127.0.0.1:8090/healthz
```

### Linux Docker

```bash
# CPU（支持 linux/amd64 与 linux/arm64）
docker build -t heard-local-infer:latest apps/local-infer
docker run -d --name heard-local-infer --restart unless-stopped \
  -p 127.0.0.1:8090:8090 \
  -e LOCAL_INFER_API_KEY="replace-with-strong-secret" \
  -v heard-local-infer-models:/var/lib/heard-local-infer/models \
  heard-local-infer:latest

# NVIDIA CUDA（仅 linux/amd64）
docker build --build-arg CRISPASR_LANE=cuda -t heard-local-infer:cuda apps/local-infer
docker run -d --name heard-local-infer --restart unless-stopped --gpus all \
  -p 127.0.0.1:8090:8090 \
  -e LOCAL_INFER_API_KEY="replace-with-strong-secret" \
  -v heard-local-infer-models:/var/lib/heard-local-infer/models \
  heard-local-infer:cuda
```

---

## 5. 常见故障排查

- **退出码 `2`**：配置校验失败（未知 YAML 键、非回环地址缺少 `auth.api_key` 或参数越界），查看 `stderr` 定位字段。
- **某段响应中缺少 `words` 数组**：当分段包含 `[Hard Speech]` / `[Environmental Sounds]` 等占位符、单段超过 110 秒，或快速中文音节触发 Qwen3-ForcedAligner `RC=10` 零时长坍缩时，服务会自动无损降级为段级时间轴，属正常保护行为。
- **镜像站下载报 `HTTP 429` 限流**：下载器会自动遵循 `Retry-After` 或指数退避重试 3 次；若国内镜像（如 `hf-mirror.com`）持续限流，可移除 `HF_ENDPOINT`（或设为 `HF_ENDPOINT=https://huggingface.co`）回退直连，或设置 `HF_TOKEN`。
- **离线环境启动报错**：设 `models.auto_download: false` 并提前放置 `crispasr`（`models.crispasr_bin`）与所需 GGUF 文件。
