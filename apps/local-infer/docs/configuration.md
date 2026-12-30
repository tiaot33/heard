# 配置与 HTTP 接口参考

配置加载优先级：**CLI 参数 > `LOCAL_INFER_*` 环境变量 > YAML 配置文件 > 内置默认值**。
未指定 `--config` / `LOCAL_INFER_CONFIG` 时，自动按序查找 `./config.yaml` → `~/.config/heard-local-infer/config.yaml` → 零配置默认回环。遇到未知 YAML 键或非回环缺少 `api_key` 时，启动阶段直接以退出码 **`2`** 快速失败。

---

## 1. 配置项清单

| YAML 键 | 环境变量 | CLI 参数 | 默认值 | 说明 |
| --- | --- | --- | --- | --- |
| `server.listen_addr` | `LOCAL_INFER_LISTEN_ADDR` | `--listen-addr` | `127.0.0.1:8090` | `host:port`（IPv6 用 `[::1]:8090`） |
| `server.temp_dir` | `LOCAL_INFER_TEMP_DIR` | `--temp-dir` | `~/.cache/heard-local-infer/tmp` | 请求临时文件目录，单次请求结束后立即删除 |
| `server.max_upload_bytes` | `LOCAL_INFER_MAX_UPLOAD_BYTES` | — | `536870912`（512 MiB） | 流式上传体硬上限，超限返 `413` |
| `server.upload_timeout_sec` | `LOCAL_INFER_UPLOAD_TIMEOUT_SEC` | — | `120` | 上传读取空闲超时与 `ffmpeg` 解码超时，超时返 `408` |
| `server.max_queue_size` | `LOCAL_INFER_MAX_QUEUE_SIZE` | — | `1` | 单槽外允许排队的 FIFO 数量，满队返 `503 + Retry-After: 5` |
| `server.ffmpeg_bin` | `LOCAL_INFER_FFMPEG_BIN` | — | `ffmpeg` | 解码非 24 kHz / 压缩音频的 `ffmpeg` 命令路径 |
| `server.preload` | `LOCAL_INFER_PRELOAD` | `--preload` | `false` | 启动时是否预热加载模型（默认懒加载） |
| `server.idle_unload_sec` | `LOCAL_INFER_IDLE_UNLOAD_SEC` | `--idle-unload-sec` | `180` | 无活跃请求持续多少秒后终止 Worker 释放 100% GPU/内存（`0` 禁用） |
| `server.log_level` | `LOCAL_INFER_LOG_LEVEL` | `--log-level` | `info` | `debug \| info \| warn \| error` |
| `auth.api_key` | `LOCAL_INFER_API_KEY` | `--api-key` | `""` | 回环绑定可选；非回环绑定**必填** |
| `models.asr_model` | `LOCAL_INFER_ASR_MODEL` | `--asr-model` | `mlx-community/VibeVoice-ASR-8bit` | MLX VibeVoice-ASR 模型仓库或本地快照目录（可选更轻量的 `VibeVoice-ASR-4bit`） |
| `models.aligner_model` | `LOCAL_INFER_ALIGNER_MODEL` | `--aligner-model` | `mlx-community/Qwen3-ForcedAligner-0.6B-bf16` | 可选词级对齐模型（默认 BF16 全精度），设为空字符串 `""` 禁用 |
| `models.max_tokens_per_sec` | `LOCAL_INFER_MAX_TOKENS_PER_SEC` | — | `14.0` | 生成 token 预算系数，最终钳制在 `[512, 32768]` |
| `models.repetition_penalty` | — | — | `1.0` | 解码重复惩罚系数 |
| `models.prefill_step_size` | — | — | `2048` | 长音频分块 Prefill 步长（控制峰值显存） |
| `models.auto_download` | `LOCAL_INFER_AUTO_DOWNLOAD` | — | `true` | `false` 时自动设置 `HF_HUB_OFFLINE=1` 仅读本地缓存 |

> 若配置文件中残留旧版 CrispASR / ONNX 键（如 `models.model_file`、`models.crispasr_bin`、`vad`、`voiceprint`），启动时会报错并给出明确迁移提示。

---

## 2. HTTP 接口契约

### `GET /healthz`（免鉴权）
返回 `200 OK` 只读节点快照（不含任何密钥或本地路径），供 `apps/server` 自动探测与运维面板读取：

```json
{
  "service": "heard-local-infer",
  "status": "ok",
  "device": "metal",
  "asr_backend": "mlx/vibevoice/VibeVoice-ASR-8bit",
  "diarizer_backend": "mlx/native",
  "aligner_backend": "mlx/Qwen3-ForcedAligner-0.6B-bf16",
  "models_loaded": true,
  "active_jobs": 0,
  "queued_jobs": 0,
  "max_queue_size": 1,
  "runtime": {
    "backend": "mlx",
    "threads": 0,
    "preload": false,
    "idle_unload_sec": 180,
    "max_upload_bytes": 536870912,
    "upload_timeout_sec": 120,
    "auto_download": true
  }
}
```

### `POST /v1/audio/transcriptions`（非回环强制 `Authorization: Bearer <api_key>`）
- **Multipart 字段**：
  - `file`（必填）：音频文件（支持 `.wav` / `.ogg` / `.opus` / `.webm` / `.m4a` / `.mp3` / `.flac` / `.aac` / `.mp4` / `.mpeg` / `.mpga`）。
  - `response_format`（可选）：`diarized_json`（包含 `speaker: "spk_N"`）或 `verbose_json`（省略 `speaker`，默认）。
  - `prompt`（可选）：个人热词列表（支持中英文分隔符与引号转义，上限 256 词 / 4096 字符）。
  - `language`（可选）：语言提示（如 `zh` / `en` / `ja` / `ko`）。
  - `model`（可选）：兼容 OpenAI SDK 字段。
- **状态码约定**：`200` 成功、`400` 损坏或空音频/非法参数、`401` 鉴权失败、`408` 上传超时、`413` 超过体积或 6 小时时长上限、`415` 不支持媒体格式、`499` 客户端主动断连已取消、`503`（含 `Retry-After: 5`）队列满载或停机中。

### `POST /v1/runtime/unload`（同鉴权规则）
- 空闲时立即终止 MLX Worker 子进程归还全部 GPU/内存，返回 `200 {"status": "ok", "unloaded": true|false}`；
- 有任务在途时返回 `409 Conflict`。
