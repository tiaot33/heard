# apps/local-infer（可选本地重算力推理端）

> **可选扩展（暂未实现）**。核心定位：**运行在自有 Apple Silicon Mac / GPU 机器上的无状态本地重算力服务，专注「本地 ASR + 场内说话人分离（Diarization）」，用于替代云端 ASR；跨场声纹识别已收敛至 `apps/server` 自闭环。**

## 核心职责与边界

- **做**：
  1. **本地高精度 ASR**：支持中文 / 中英混说、热词 `prompt` 引导与词/句级时间戳（如 `FunASR SeACo-Paraformer` / `SenseVoice` / `faster-whisper` / `mlx-whisper`）。
  2. **场内说话人分离与词级对齐**：在 `response_format=diarized_json` 时执行场内分离（如 `3D-Speaker` 场内聚类 / `Sortformer` / `pyannote`），与 ASR 时间戳对齐后统一输出匿名标签 `spk_0 / spk_1 / ...`；在 `verbose_json`（如电脑双轨左轨 `[我]`）时自动跳过分离以节省算力。
  3. **有界并发与零留存**：单机限制并发槽位防 OOM（忙时返回 `503` 交由 `server` 自动退避重试），推理完成立即清理临时音频。
- **明确不做**：不碰数据库、不维护声纹底库、不做跨场认人、不替代 `apps/server` 的纪要/检索/MCP 层。

## 与 `apps/server` 接入契约（零代码复用 `openai_compat`）

直接实现 `apps/server/internal/provider/openai_asr.go` 消费的标准 HTTP 接口：

- `GET /healthz`：返回设备后端（`mps / cuda / cpu`）、已加载模型与当前并发占用。
- `POST /v1/audio/transcriptions`（`Authorization: Bearer <API_KEY>`，`multipart/form-data`）：
  - 接收 `file`、`model`、`response_format`（`diarized_json` / `verbose_json`）、`language`、`prompt`（个人热词表）。
  - 返回 `{"text", "duration", "segments": [{"start", "end", "speaker", "text", "confidence"}]}`。

`apps/server/config.yaml` 接入示例（同机、局域网或 Tailscale/WireGuard 内网直连）：

```yaml
asr:
  provider: "openai_compat"
  base_url: "http://100.x.y.z:8090/v1"
  api_key: "replace-with-local-infer-secret"
  # 命名包含 diarize（自动触发 diarized_json），且不以 gpt-4o-transcribe-diarize 开头（保留热词 prompt 透传）
  model: "local-asr-diarize"
  language: "zh"
```

## 优雅降级

即使完全不部署 `apps/local-infer`，`apps/server` 搭配云端 ASR 与自身声纹闭环仍可 7×24 全功能运行；本服务离线或维护时，也可随时把 `asr.*` 切回云端 API 兜底。

完整流水线、后端选型对比、错误码重试与部署拓扑见 [docs/local-infer-architecture.md](../../docs/local-infer-architecture.md#4-可选本地重算力推理端appslocal-infer设计本地-asr--场内说话人分离)。
