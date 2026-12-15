# 使用与部署操作指南

本文面向已构建好 `heard-local-infer`、需要将其部署在自有 Mac / Linux / Windows 算力节点并接入 `apps/server` 的操作者。

---

## 如何准备原生推理库与音频解码依赖

`heard-local-infer` 为单一 Rust 可执行文件，运行期加载 [`handy-computer/transcribe.cpp`](https://github.com/handy-computer/transcribe.cpp) `v0.6.0` 预编译原生库，并按需调用系统 `ffmpeg` 解码压缩音频。

1. **安装 `ffmpeg`**（16 kHz 16-bit PCM WAV 走内置纯 Rust 解码，Ogg Opus / M4A / MP3 / FLAC 与非 16 kHz WAV 需要 `ffmpeg`）：
   - macOS：`brew install ffmpeg`
   - Debian / Ubuntu：`sudo apt-get install -y ffmpeg`
   - Windows：`winget install Gyan.FFmpeg`（或配置 `server.ffmpeg_bin` 指向 `ffmpeg.exe` 绝对路径）

2. **准备 `libtranscribe`（二选一）**：
   - **自动拉取（默认）**：保持 `models.auto_download: true`，首次加载时自动按当前系统与架构下载并校验 `v0.6.0` 官方预编译包到 `~/.cache/heard-local-infer/native/`。
   - **手动放置（离线内网推荐）**：从 `handy-computer/transcribe.cpp` `v0.6.0` Releases 下载对应平台压缩包并解压到二进制同级 `lib/` 目录（或通过 `models.native_lib_dir` 指定目录）：
     - macOS Apple Silicon（Metal）：`transcribe-native-0.6.0-macos-arm64-metal.tar.gz`
     - Linux `x86_64`（NVIDIA CUDA 12）：`transcribe-native-0.6.0-linux-x86_64-cuda.tar.gz`
     - Linux `x86_64` / `aarch64`（Vulkan / CPU）：`transcribe-native-0.6.0-linux-<arch>-cpu-vulkan.tar.gz`
     - Windows `x86_64`（NVIDIA CUDA 12）：`transcribe-native-0.6.0-windows-x86_64-cuda.tar.gz`
     - Windows `x86_64`（Vulkan / CPU）：`transcribe-native-0.6.0-windows-x86_64-cpu-vulkan.tar.gz`

---

## 如何通过国内镜像或离线缓存准备 GGUF 模型

服务固定使用以下 3 个 GGUF 模型（合计约 2.39 GB，默认缓存在 `~/.cache/heard-local-infer/models/`）：

| 角色 | HuggingFace 仓库 | 默认文件名 | 大小 |
|---|---|---|---:|
| 前置 VAD | `handy-computer/silero-vad-v6.2-gguf` | `silero-vad-v6.2-F32.gguf` | 1.2 MB |
| 主转写 ASR | `handy-computer/qwen3-asr-1.7b-gguf` | `Qwen3-ASR-1.7B-Q8_0.gguf` | 2.19 GB |
| 场内说话人分离 | `handy-computer/Nemotron-3-Diarization-gguf` | `Nemotron-3-Diarization-BF16.gguf` | 199 MB |

- **使用 HuggingFace 镜像自动下载**：
  在系统环境变量设置 `HF_ENDPOINT=https://hf-mirror.com`（macOS `launchd` 后台运行可在 `app.heard.local-infer.plist` 的 `EnvironmentVariables` 中配置）。首次收到非静音转写请求（或首次手动加 `--preload` 验证拉取）时自动完成下载；下载器固定走纯 HTTP 直链（`.../resolve/main/...`），不请求 XET 令牌，避免镜像站 `429` 限流。
- **完全离线部署**：
  将上述 3 个 `.gguf` 文件放入 `models.cache_dir` 目录，并将 `models.auto_download` 设为 `false`。若本机 `~/.cache/huggingface/hub/` 已缓存同名 GGUF，服务首次启动时会自动校验并建立软链接复用，无需重复下载。

---

## 如何零代码接入 `apps/server`

编辑 `apps/server/config.yaml` 中的 `asr` 配置段并重启 `apps/server`：

```yaml
asr:
  provider: "openai_compat"
  # 同机填 http://127.0.0.1:8090/v1；跨网推荐填 Tailscale/WireGuard 内网地址 http://100.x.y.z:8090/v1
  base_url: "http://127.0.0.1:8090/v1"
  api_key: "与 heard-local-infer auth.api_key 保持一致"
  # 关键命名规则：必须包含 "diarize"（触发单轨与双轨右声道发送 diarized_json），
  # 且不能以 "gpt-4o-transcribe-diarize" 开头（保留 apps/server 自动透传个人热词 prompt）
  model: "local-asr-diarize"
  language: "zh"
```

切换后行为：
- **电脑双轨录音左声道（`[我]`）**：`apps/server` 自动发 `response_format=verbose_json`，`heard-local-infer` 跳过说话人分离，直接返回分段转写。
- **电脑双轨录音右声道 & 外部单轨录音（录音豆 / 语音备忘录）**：`apps/server` 自动发 `response_format=diarized_json`，`heard-local-infer` 输出匿名 `spk_0 / spk_1`，后续跨场认人继续由 `apps/server` 内置声纹引擎闭环完成。

> [!IMPORTANT]
> 切勿将 `heard-local-infer` 裸露在无加密的公网 IP 上。若 `apps/server` 部署在云端低配 VPS、而 `heard-local-infer` 跑在家里 Mac 或 GPU 主机上，请将 `server.host` 绑定到本机 Tailscale / WireGuard 虚拟网卡地址（如 `100.x.y.z`）。

---

## 如何在 macOS 配置 `launchd` 后台常驻

1. 编译并安装二进制：
   ```bash
   cargo build --manifest-path apps/local-infer/Cargo.toml --release
   sudo install -m 0755 apps/local-infer/target/release/heard-local-infer /usr/local/bin/heard-local-infer
   ```
2. 创建配置文件并收紧权限：
   ```bash
   mkdir -p ~/.config/heard-local-infer
   cp apps/local-infer/config.example.yaml ~/.config/heard-local-infer/config.yaml
   chmod 600 ~/.config/heard-local-infer/config.yaml
   # 编辑 ~/.config/heard-local-infer/config.yaml，填入高强度随机 auth.api_key
   ```
3. 安装并启动 LaunchAgent：
   ```bash
   sed "s|/Users/YOUR_USERNAME|$HOME|g" \
     apps/local-infer/deploy/macos/app.heard.local-infer.plist \
     > ~/Library/LaunchAgents/app.heard.local-infer.plist

   launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/app.heard.local-infer.plist
   launchctl kickstart -k gui/$(id -u)/app.heard.local-infer
   curl -fsS http://127.0.0.1:8090/healthz
   ```

当 Mac 合盖休眠时，`apps/server` 的收件箱上传、历史检索与 MCP 不受影响；休眠期间积压的转写任务在机器唤醒后可在 `apps/server` Web 管理台「任务与同步」面板一键重试，或临时将 `apps/server` 的 `asr.*` 切回云端 API 兜底。

---

## 如何在 Linux 使用 Docker 部署

### CPU / Vulkan 模式（支持 `linux/amd64` 与 `linux/arm64`）

```bash
docker build -t heard-local-infer:latest apps/local-infer

docker run -d --name heard-local-infer \
  --restart unless-stopped \
  -p 127.0.0.1:8090:8090 \
  -e LOCAL_INFER_API_KEY="replace-with-strong-secret" \
  -v heard-local-infer-models:/var/lib/heard-local-infer/models \
  heard-local-infer:latest
```

### NVIDIA CUDA 12 模式（`linux/amd64`）

需宿主机已安装 NVIDIA 驱动与 `nvidia-container-toolkit`：

```bash
docker build --build-arg NATIVE_LANE=cuda -t heard-local-infer:cuda apps/local-infer

docker run -d --name heard-local-infer \
  --restart unless-stopped \
  --gpus all \
  -p 127.0.0.1:8090:8090 \
  -e LOCAL_INFER_API_KEY="replace-with-strong-secret" \
  -e LOCAL_INFER_BACKEND="cuda" \
  -v heard-local-infer-models:/var/lib/heard-local-infer/models \
  heard-local-infer:cuda
```

---

## 常见故障排查

- **启动立即退出且退出码为 `2`**：配置文件包含未知字段、`auth.api_key` 为空或数值参数越界，检查终端 stderr 提示的具体字段名。
- **上传 `.ogg` / `.m4a` 返回 `500 external audio decoder unavailable`**：运行环境 `PATH` 中找不到 `ffmpeg`（常见于 `launchd` 未配 `/opt/homebrew/bin`），在 `config.yaml` 设置 `server.ffmpeg_bin: "/opt/homebrew/bin/ffmpeg"`。
- **`apps/server` 偶发收到 `503 Service Unavailable`**：默认 `max_concurrency = 1` + `max_queue_size = 1` 已能无损吸收一次电脑双轨（左轨 + 右轨）并发请求；当第 3 个并发转写同时到达时会立即返回 `503`（附 `Retry-After: 5`），`apps/server` 会自动退避重试，无需人工干预。
- **纯 CPU 机器处理 45 分钟长录音接近 `apps/server` 5 分钟超时**：纯 CPU 节点算力显著低于 Apple Silicon Metal 与独立 GPU，请将 `apps/server/config.yaml` 中的 `vad.max_episode_duration` 从默认 `45m` 调小至 `15m` 或 `20m`。
