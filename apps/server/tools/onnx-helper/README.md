# heard-onnx-helper

轻量零 PyTorch ONNX 运行时伴生工具，供 `apps/server` 在保持 Go 主进程 `CGO_ENABLED=0` 零 CGO 的前提下完成：

1. **`vad`**：Silero VAD 语音段检测（兼容 `vad.silero_bin` 调用契约，支持 `heard-onnx-helper vad --input ...` 与 `heard-onnx-helper --input ...` 两种形式）。支持 Silero ONNX v4/v5 模型签名；未传 `--model` 时自动回退到纯 NumPy 能量检测 `EnergyVAD`。
2. **`embed`**：短命单线程子进程批量提取一场会议的多个说话人声纹向量（VAD 去静音 → `speech_ms < 1500` 门禁 → `> 12s` 切 3~5 个 `6~10s` 子窗并剔除离群子窗 → L2 归一化 + `quality_score`）。
3. **`serve`**：可选本地回环 HTTP Sidecar（`GET /healthz`、`POST /embed`），免去子进程冷启动。默认仅允许绑定回环地址（`127.0.0.1` / `localhost` / `::1`，非回环须显式传 `--allow-non-loopback`），支持 `--allowed-dir` 限制切片文件路径范围；单次 `POST /embed` 上限为请求体 `4 MiB`、切片数 `64`、总音频时长 `3600s`。
4. **`calibrate.py`**：阶段 0 真实样本离线标定脚本，对 `CAM++`、`ERes2NetV2`、`WeSpeaker`、`ReDimNet`、`TitaNet-Large` 同台评测同设备 / 跨设备 / 不同人余弦分布、EER、推荐 `T_high` / `T_low` / `margin` 与单核延迟。

## 许可证与依赖

全栈坚持 **MIT / Apache-2.0 / BSD**，零 PyTorch、零 LGPL 依赖：

- 运行时要求：Python `>= 3.10`、`numpy>=1.26`、`onnxruntime>=1.18`（可选 extra `sherpa`：`sherpa-onnx>=1.10`；开发测试 extra `dev`：`pytest>=8.0`）。
- 音频解码：16 kHz 单声道 16-bit PCM `.wav` 直接走 Python 标准库 `wave`，其他采样率/声道数 WAV 及 Ogg Opus / M4A / MP3 / FLAC 等格式通过 `ffmpeg` 子进程解码为 16 kHz 单声道 float32。

## 快速使用

```bash
cd apps/server/tools/onnx-helper
uv sync --extra dev
uv run pytest -v

# 1. Silero VAD 切段（输出 {"segments": [{"start_ms": ..., "end_ms": ...}]}）
uv run heard-onnx-helper vad \
  --input meeting.wav \
  --model /models/silero_vad.onnx \
  --threshold 0.5 \
  --threads 1

# 2. 批量提取声纹向量（CLI 短命子进程模式）
uv run heard-onnx-helper embed \
  --manifest manifest.json \
  --model /models/campplus.onnx \
  --model-id campplus-v1 \
  --vad-model /models/silero_vad.onnx \
  --vad-threshold 0.5 \
  --threads 1

# 3. 启动本地回环 HTTP Sidecar（HTTP 模式，可选 --allowed-dir 限制音频读取目录）
uv run heard-onnx-helper serve \
  --model /models/campplus.onnx \
  --model-id campplus-v1 \
  --vad-model /models/silero_vad.onnx \
  --vad-threshold 0.5 \
  --host 127.0.0.1 \
  --port 8091 \
  --threads 1

# 4. 阶段 0 离线标定
uv run python calibrate.py \
  --dataset ./calibration_samples.json \
  --model CAM++=/models/campplus.onnx \
  --model ERes2NetV2=/models/eres2netv2.onnx \
  --vad-model /models/silero_vad.onnx \
  --threads 1
```

`calibrate.py` 的 `--dataset` 为 JSON 数组，每条样本包含以下字段：

```json
[
  {"id": "s1", "speaker": "me", "device": "desktop_macos", "audio_path": "/path/to/me_mac_1.wav"},
  {"id": "s2", "speaker": "me", "device": "offline_bean", "audio_path": "/path/to/me_bean_1.wav"},
  {"id": "s3", "speaker": "alice", "device": "desktop_macos", "audio_path": "/path/to/alice_1.wav"}
]
```

与 `apps/server` 的完整集成步骤与配置契约见 [../../docs/usage.md](../../docs/usage.md) 与 [../../docs/configuration.md](../../docs/configuration.md)。
