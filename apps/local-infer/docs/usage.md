# 使用与部署指南

本文面向在 Apple Silicon Mac 上部署并运维 `apps/local-infer` 的用户。配置项完整说明见 [配置与接口参考](configuration.md)，架构与实测数据见 [组件架构说明](architecture.md)。

---

## 环境前提

- **硬件与系统**：Apple Silicon Mac（M1/M2/M3/M4，推荐 ≥ 16 GB 统一内存，20 分钟单遍直出推荐 ≥ 24 GB）。
- **工具依赖**：[`uv`](https://docs.astral.sh/uv/)、系统 `ffmpeg`（`brew install ffmpeg`）。
- **磁盘空间**：默认栈约需 **11.3 GB**（`VibeVoice-ASR-8bit` ~9.5 GB + `Qwen3-ForcedAligner-0.6B-bf16` ~1.75 GB）；16 GB 内存机型可改用 `VibeVoice-ASR-4bit`（~5.7 GB）。

---

## 1. 安装

推荐使用 `uv tool install` 将 `heard-local-infer` 安装到 `~/.local/bin/heard-local-infer`（独立隔离虚拟环境，不污染系统 Python；若 `~/.local/bin` 尚未加入 `PATH`，执行一次 `uv tool update-shell` 即可）：

**免 clone 直接从 Git 安装（推荐，适合在独立推理机部署）**：

```bash
# 安装主分支最新代码（如需锁定发布版本，改为 ...heard.git@v0.1.7#subdirectory=apps/local-infer）
uv tool install --force "git+https://github.com/tiaot33/heard.git#subdirectory=apps/local-infer"
heard-local-infer --version
```

**已 clone 仓库时从本地源码安装或运行**：

```bash
# 从本地源码安装为全局命令（未改版本号重装时可加 --reinstall-package heard-local-infer，开发期可用 -e/--editable）
uv tool install --force ./apps/local-infer
heard-local-infer --version

# 或直接在项目目录内运行
cd apps/local-infer
uv sync
uv run heard-local-infer --version
```

---

## 2. 配置

- **同机回环（与 `apps/server` 在同一台 Mac）**：零配置直接启动，默认监听 `127.0.0.1:8090` 免密。
- **跨机部署（例如 `apps/server` 在 PVE / VPS，`local-infer` 在本机 Mac）**：创建 `~/.config/heard-local-infer/config.yaml`（`chmod 600`）：

```yaml
server:
  listen_addr: "0.0.0.0:8090" # 或 Tailscale IP，如 "100.x.y.z:8090"
auth:
  api_key: "<强随机密钥>"
models:
  asr_model: "mlx-community/VibeVoice-ASR-8bit"
  aligner_model: "mlx-community/Qwen3-ForcedAligner-0.6B-bf16"
```

> 中国大陆网络建议在环境或 LaunchAgent 中设置 `HF_ENDPOINT=https://hf-mirror.com` 加速首次权重拉取。

---

## 3. 常驻运行（macOS LaunchAgent）

1. 复制模板 [app.heard.local-infer.plist](../deploy/macos/app.heard.local-infer.plist) 到 `~/Library/LaunchAgents/app.heard.local-infer.plist`，将 `YOUR_USERNAME` 替换为你的用户名。
2. 启动并设为开机自启：

```bash
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/app.heard.local-infer.plist
launchctl kickstart -k gui/$(id -u)/app.heard.local-infer
```

3. 停止服务：

```bash
launchctl bootout gui/$(id -u)/app.heard.local-infer
```

---

## 4. 验收与常用运维

```bash
# 健康检查（免鉴权，仅返回只读运行状态）
curl -fsS http://127.0.0.1:8090/healthz

# 手动立即释放空闲模型内存（有任务在跑时返回 409）
curl -fsS -X POST http://127.0.0.1:8090/v1/runtime/unload \
  -H "Authorization: Bearer <你的密钥>"

# 实测转写
curl -fsS http://127.0.0.1:8090/v1/audio/transcriptions \
  -H "Authorization: Bearer <你的密钥>" \
  -F "file=@sample.ogg" \
  -F "model=heard-local-infer" \
  -F "response_format=diarized_json" \
  -F "prompt=CoreAudio, Tailscale"
```
