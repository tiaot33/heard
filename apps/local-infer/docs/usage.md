# 使用与部署操作指南

本文面向需要在自有 Mac / Linux / Windows 算力节点部署 `heard-local-infer` 并将其接入 `apps/server` 的操作者。完整参数明细请查阅 [配置与 HTTP 接口参考](configuration.md)，内部设计原理请查阅 [组件架构说明](architecture.md)。

---

## 如何准备原生推理库与音频解码依赖

`heard-local-infer` 为单一 Rust 可执行文件，运行期动态加载 [`handy-computer/transcribe.cpp`](https://github.com/handy-computer/transcribe.cpp) `v0.6.0` 原生库，并按需调用系统 `ffmpeg` 解码压缩音频。

1. **安装 `ffmpeg`**（16 kHz 16-bit PCM WAV 走内置纯 Rust 直读；Ogg Opus / M4A / MP3 / FLAC 与非 16 kHz WAV 需要 `ffmpeg`）：
   - macOS：`brew install ffmpeg`
   - Debian / Ubuntu：`sudo apt-get install -y ffmpeg`
   - Windows：`winget install Gyan.FFmpeg`（若不在 `PATH` 中，在配置文件设 `server.ffmpeg_bin` 或环境变量 `LOCAL_INFER_FFMPEG_BIN` 指向 `ffmpeg.exe` 绝对路径）

2. **准备 `libtranscribe`（二选一）**：
   - **自动拉取（默认）**：保持 `models.auto_download: true`，首次加载模型时会自动按当前系统与架构下载并校验 `v0.6.0` 预编译包到 `~/.cache/heard-local-infer/native/`（内网镜像可通过环境变量 `LOCAL_INFER_NATIVE_RELEASE_BASE_URL` 覆盖下载前缀）。
   - **手动放置（离线内网推荐）**：从 `handy-computer/transcribe.cpp` `v0.6.0` Releases 下载对应平台压缩包，解压到可执行文件同级 `lib/` 目录（或通过 `models.native_lib_dir` 指定解压目录）：
     - macOS Apple Silicon（Metal）：`transcribe-native-0.6.0-macos-arm64-metal.tar.gz`
     - macOS Intel（CPU）：`transcribe-native-0.6.0-macos-x86_64-cpu.tar.gz`
     - Linux `x86_64`（NVIDIA CUDA 12）：`transcribe-native-0.6.0-linux-x86_64-cuda.tar.gz`
     - Linux `x86_64`（Vulkan / CPU）：`transcribe-native-0.6.0-linux-x86_64-cpu-vulkan.tar.gz`
     - Linux `aarch64`（Vulkan / CPU）：`transcribe-native-0.6.0-linux-aarch64-cpu-vulkan.tar.gz`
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

- **使用国内镜像自动下载**：
  在运行环境中设置 `HF_ENDPOINT=https://hf-mirror.com`（macOS `launchd` 后台运行可在 `app.heard.local-infer.plist` 的 `EnvironmentVariables` 中取消对应注释）。首次收到非静音转写请求，或手动加 `--preload` 启动验证时会自动走纯 HTTP 直链下载并校验落盘。
- **复用本机已有 HuggingFace 缓存**：
  当 `HF_ENDPOINT` 为 `https://` 地址时，首次加载模型会自动检索 `HF_HUB_CACHE`、`$HF_HOME/hub` 与 `~/.cache/huggingface/hub` 中已缓存的同名 GGUF，校验通过后自动建立软链接（Windows 为硬链接或拷贝）复用，无需重复下载。
- **完全离线部署**：
  将上述 3 个 `.gguf` 文件放入 `models.cache_dir` 目录，并在配置中设置 `models.auto_download: false`（也可以用 `models.vad_path` / `asr_path` / `diar_path` 分别指定绝对路径）。

---

## 如何零代码接入 `apps/server`

**调用方向说明**：`heard-local-infer` 是**被动监听端口**的 HTTP 推理服务，不会主动连接 `apps/server`；由 **`apps/server` 主动向 `heard-local-infer` 发起转写请求**。接入只需分别配好两侧配置文件：

### 第一步：在推理节点配置 `heard-local-infer` 自己的监听与密钥

编辑**推理节点上** `heard-local-infer` 的配置文件（例如 `~/.config/heard-local-infer/config.yaml`；其中的 `server.*` 指的是 `heard-local-infer` **自己作为 HTTP 服务**的监听设置，**不是** `apps/server` 的地址）：

```yaml
# 文件位置：推理节点上的 ~/.config/heard-local-infer/config.yaml
server:
  # heard-local-infer 自己绑定的本机网卡地址与端口：
  # - 同机部署填 "127.0.0.1"
  # - 跨机部署填推理节点本机的 Tailscale / WireGuard 虚拟网卡 IP（如 "100.x.y.z"）
  host: "127.0.0.1"
  port: 8090
auth:
  # 自己生成一把随机密钥，供下方 apps/server 鉴权使用
  api_key: "replace-with-a-strong-random-secret"
```

> [!IMPORTANT]
> 切勿将 `heard-local-infer` 裸露在无加密的公网 IP 上。若 `apps/server` 部署在云端低配 VPS、而 `heard-local-infer` 跑在家里 Mac 或 GPU 主机上，请将上面 `heard-local-infer` 配置中的 `server.host` 绑定到推理节点本机的 Tailscale / WireGuard 虚拟网卡地址（如 `100.x.y.z`）。

### 第二步：在服务端修改 `apps/server/config.yaml` 指向推理节点

编辑 **`apps/server/config.yaml`**（服务端自己的配置，不是 `local-infer` 的配置）中的 `asr` 配置段，填入第一步中 `heard-local-infer` 的监听地址与密钥，然后重启 `apps/server`：

```yaml
# 文件位置：服务端上的 apps/server/config.yaml
asr:
  provider: "openai_compat"
  # 填 heard-local-infer 的监听地址：
  # 同机填 http://127.0.0.1:8090/v1；跨网填推理节点的 Tailscale/WireGuard 地址 http://100.x.y.z:8090/v1
  base_url: "http://127.0.0.1:8090/v1"
  # 填第一步中 heard-local-infer 设置的 auth.api_key
  api_key: "replace-with-a-strong-random-secret"
  # 以下命名规则由 apps/server 侧识别：
  # 1. 必须包含 "diarize"（让 apps/server 对单轨与双轨右声道发 diarized_json）
  # 2. 不能以 "gpt-4o-transcribe-diarize" 开头（保留 apps/server 自动透传个人热词 prompt）
  model: "local-asr-diarize"
  language: "zh"
```

切换后行为：
- **电脑双轨左声道（`[我]`）**：`apps/server` 自动发 `response_format=verbose_json`，`heard-local-infer` 跳过说话人分离，直接返回分段转写。
- **电脑双轨右声道与外部单轨录音（录音豆 / 语音备忘录）**：`apps/server` 自动发 `response_format=diarized_json`，`heard-local-infer` 输出匿名 `spk_0 / spk_1`，后续跨场认人继续由 `apps/server` 内置声纹引擎闭环完成。

---

## 如何在 macOS 配置 `launchd` 后台常驻

1. 编译并安装二进制：
   ```bash
   cargo build --manifest-path apps/local-infer/Cargo.toml --release
   sudo install -m 0755 apps/local-infer/target/release/heard-local-infer /usr/local/bin/heard-local-infer
   ```
2. 创建 `heard-local-infer` 配置文件并收紧权限：
   ```bash
   mkdir -p ~/.config/heard-local-infer
   cp apps/local-infer/config.example.yaml ~/.config/heard-local-infer/config.yaml
   chmod 600 ~/.config/heard-local-infer/config.yaml
   # 编辑 ~/.config/heard-local-infer/config.yaml，填入高强度随机 auth.api_key
   ```
3. 安装并启动 LaunchAgent（模板已配置 `ProcessType: Standard` 避免后台 GPU 降频，并把 `/opt/homebrew/bin` 加入 `PATH` 供 `ffmpeg` 使用）：
   ```bash
   sed "s|/Users/YOUR_USERNAME|$HOME|g" \
     apps/local-infer/deploy/macos/app.heard.local-infer.plist \
     > ~/Library/LaunchAgents/app.heard.local-infer.plist

   launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/app.heard.local-infer.plist
   launchctl kickstart -k gui/$(id -u)/app.heard.local-infer
   curl -fsS http://127.0.0.1:8090/healthz
   ```
   预期返回 HTTP `200` 及 `"status":"ok"`；日志输出在 `~/Library/Logs/heard-local-infer.log` 与 `~/Library/Logs/heard-local-infer.err.log`。

当 Mac 合盖休眠时，`apps/server` 的收件箱上传、历史检索与 MCP 不受影响；休眠期间积压失败的转写任务在 Mac 唤醒后，可到 `apps/server` Web 管理台「任务与同步」面板一键重试，或临时将 `apps/server/config.yaml` 中的 `asr.*` 切回云端 API 兜底。

---

## 如何在 Linux 使用 Docker 部署

镜像内置非 root 用户 `localinfer`、系统 `ffmpeg`、`libvulkan1`、对应平台 `libtranscribe.so` 与 `/healthz` 健康检查，容器内默认监听 `0.0.0.0:8090` 并从 `/var/lib/heard-local-infer/models` 缓存模型。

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

### NVIDIA CUDA 12 模式（仅 `linux/amd64`）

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

> 跨机经 Tailscale / WireGuard 访问容器时，将 `-p 127.0.0.1:8090:8090` 改为 `-p <本机虚拟网卡IP>:8090:8090`（避免直接写 `-p 8090:8090` 暴露在公网网卡）；若需国内镜像加速下载模型，额外追加 `-e HF_ENDPOINT=https://hf-mirror.com`。

---

## 常见故障排查

- **启动立即退出且退出码为 `2`**：配置文件不可读、包含未知 YAML 字段、`auth.api_key` 为空、环境变量格式错误或数值参数越界。直接查看终端 `stderr` 报错行即可定位具体字段。
- **上传 `.ogg` / `.m4a` 返回 `500 external audio decoder unavailable`**：运行环境 `PATH` 找不到 `ffmpeg`（常见于 `launchd` 或 systemd 服务）。在 `config.yaml` 显式设置 `server.ffmpeg_bin: "/opt/homebrew/bin/ffmpeg"`（或对应绝对路径）。
- **上传大文件或超长录音返回 `413 Payload Too Large`**：单次请求超过了 `server.max_upload_bytes`（默认 512 MiB），或解码后的 16 kHz 音频时长超过了 **6 小时**硬上限。请先确认 `apps/server` 已开启长录音 VAD 切分。
- **`apps/server` 偶发收到 `503 Service Unavailable`**：默认 `max_concurrency: 1` + `max_queue_size: 1` 吸收电脑双轨左右声道并发；第 3 路并发请求会在收流前直接返回 `503`（附 `Retry-After: 5`），`apps/server` 会自动退避重试，无需人工干预。
- **纯 CPU 节点处理 45 分钟长录音接近 `apps/server` 5 分钟超时**：纯 CPU 吞吐显著低于 Apple Silicon Metal 与独立 GPU，请将 `apps/server/config.yaml` 中的 `vad.max_episode_duration` 从默认 `45m` 调小至 `15m` 或 `20m`。
- **首次下载模型失败或超时**：确认未在离线环境保持 `models.auto_download: true`；国内网络可设置 `HF_ENDPOINT=https://hf-mirror.com`，原生库拉取受限时可设 `LOCAL_INFER_NATIVE_RELEASE_BASE_URL` 或手动下载解压。
