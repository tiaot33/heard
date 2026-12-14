# heard-onnx-helper

轻量零 PyTorch ONNX 运行时伴生工具，供 `apps/server` 在保持 Go 主进程 `CGO_ENABLED=0` 零 CGO 的前提下完成：

1. **`vad`**：Silero VAD 语音段检测（兼容 `vad.silero_bin` 调用契约，支持 `heard-onnx-helper vad --input ...` 与 `heard-onnx-helper --input ...` 两种形式）。
2. **`embed`**：短命单线程子进程批量提取一场会议的多个说话人声纹向量（Silero VAD 去静音 → `speech_ms < 1500` 门禁 → `>12s` 切 3~5 个 `6~10s` 子窗并剔除离群子窗 → L2 归一化 + `quality_score`）。
3. **`serve`**：可选本地回环 HTTP Sidecar（`GET /healthz`、`POST /embed`），免去子进程冷启动。
4. **`calibrate.py`**：阶段 0 真实样本离线标定脚本，对 `CAM++`、`ERes2NetV2`、`WeSpeaker`、`ReDimNet`、`TitaNet-Large` 同台评测同设备 / 跨设备 / 不同人余弦分分布、EER、推荐 `T_high` / `T_low` / `margin` 与单核延迟。

## 许可证与依赖

全栈坚持 **MIT / Apache-2.0 / BSD**，零 PyTorch、零 LGPL 依赖（仅 `numpy` + `onnxruntime`，标准 PCM WAV 走 Python 标准库 `wave`，其余封装格式走 `ffmpeg` 子进程；可选 `sherpa-onnx`）。

## 快速使用

```bash
cd apps/server/tools/onnx-helper
uv sync --extra dev
uv run pytest -v

# 1. Silero VAD 切段
uv run heard-onnx-helper vad --input meeting.wav --model /models/silero_vad.onnx --threshold 0.5 --threads 1

# 2. 批量提取声纹向量（CLI 短命子进程模式）
uv run heard-onnx-helper embed --manifest manifest.json --model /models/campplus.onnx --model-id campplus-v1 --vad-model /models/silero_vad.onnx --threads 1

# 3. 启动本地回环 HTTP Sidecar（HTTP 模式，可选 --allowed-dir 限制音频读取目录）
uv run heard-onnx-helper serve --model /models/campplus.onnx --model-id campplus-v1 --vad-model /models/silero_vad.onnx --host 127.0.0.1 --port 8091 --threads 1

# 4. 阶段 0 离线标定
uv run python calibrate.py \
  --dataset ./calibration_samples.json \
  --model CAM++=/models/campplus.onnx \
  --model ERes2NetV2=/models/eres2netv2.onnx \
  --vad-model /models/silero_vad.onnx \
  --threads 1
```
