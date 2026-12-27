# heard-onnx-helper

轻量零 PyTorch ONNX 运行时伴生工具，供 `apps/server` 在纯云端 VPS 模式下保持 Go 主进程 `CGO_ENABLED=0` 零 CGO 的前提下完成：

1. **`vad`**：**常量内存流式** Silero VAD 语音段检测（兼容 `vad.silero_bin` 调用契约，支持 `heard-onnx-helper vad --input ...` 与 `heard-onnx-helper --input ...` 两种形式）。默认参数已对齐为 `min_speech_ms=150`、`min_silence_ms=800`、`pad_ms=200`、迟滞下阈 `neg_threshold=max(0.01, threshold - 0.15)`，且先过滤短噪声再对称补边。通过 `ffmpeg` 管道 / `wave` 分块流式读取并维持 Silero ONNX v4/v5 RNN 状态，8 小时 `.ogg` 峰值 RSS 可稳控在 `< 150 MiB`（适配 `mem_limit: 512m`）。缺 `--model` 或模型不可读时**立即非零退出**，绝不静默降级，确保 Go `fallbackVADDetector` 正常回退 `ffmpeg`。
2. **`embed`**：短命子进程批量提取一场会议的多个说话人声纹向量（Silero VAD 去静音 → `speech_ms < 1500` 门禁 → `> 12s` 切 3~5 个 `6~10s` 子窗并剔除离群子窗 → L2 归一化 + `quality_score`）。默认推荐纯 **Apache-2.0 `WeSpeaker`** 家族（内置 `/models/cnceleb_resnet34_LM.onnx` 默认 `model_id` 为 `wespeaker-cnceleb-resnet34-lm-v1`，256 维），并按 ONNX 输入张量自动适配 **3D Kaldi 80 维 Fbank**（`[B, T, 80]` / `[B, 80, T]`）与 **2D 16 kHz 原始波形**（`[1, N]`，如 `ReDimNet2`）。
3. **`serve`**：HTTP Sidecar，暴露统一音频字节流契约 `GET /healthz` 与 `POST /v1/audio/speaker-embeddings`（`multipart/form-data`，字段 `meta` + `file_0..N`，单次上限 `64` 说话人，可选 `Authorization: Bearer <api_key>`，彻底摆脱本机 `/tmp` 路径耦合）。内置推理并发门控（`Semaphore(1)`），突发并发不会压垮 ORT 或撑爆 RSS。默认仅绑定回环地址（非回环须显式 `--allow-non-loopback`）。
4. **`calibrate.py`**：阶段 0 真实样本离线标定脚本，对 `WeSpeaker`（`CN-Celeb ResNet34-LM` / `SimAM-ResNet100` / `ResNet293-LM`）、`ReDimNet2`、`TitaNet-Large` 同台评测同设备 / 跨设备 / 不同人余弦分布、EER、推荐 `T_high` / `T_low` / `margin` 与单核延迟。

## 许可证与依赖

全栈坚持 **MIT / Apache-2.0 / BSD**，零 PyTorch、零 LGPL 依赖、默认推荐纯 Apache-2.0 `WeSpeaker` 权重：

- 运行时要求：Python `>= 3.10`、`numpy>=1.26`、`onnxruntime>=1.18`（开发测试 extra `dev`：`pytest>=8.0`）。
- 线程数控制：`cli.py` 按 `--threads` > `HEARD_ONNX_THREADS` > 默认 `1` 解析线程数（多核宿主机可设为 `2`），在导入 `numpy` 及所有子模块之前即强制设置 `OMP_NUM_THREADS`、`OPENBLAS_NUM_THREADS`、`MKL_NUM_THREADS`、`NUMEXPR_NUM_THREADS`、`VECLIB_MAXIMUM_THREADS`、`ORT_INTRA_OP_NUM_THREADS`（与目标线程数一致）与 `ORT_INTER_OP_NUM_THREADS=1`，并透传给 ORT `SessionOptions.intra_op_num_threads`。
- 音频解码：16 kHz 单声道 16-bit PCM `.wav` 直接走 Python 标准库 `wave`（内存/流式分块），其他格式（Ogg Opus / WebM / M4A / MP3 / FLAC 等）通过 `ffmpeg` 子进程解码。

## 快速使用

```bash
cd apps/server/tools/onnx-helper
uv run --no-project --with pytest --with numpy --with onnxruntime pytest -v

# 1. 流式 Silero VAD 切段（输出 {"segments": [{"start_ms": ..., "end_ms": ...}]}）
heard-onnx-helper vad \
  --input meeting.ogg \
  --model /models/silero_vad.onnx \
  --threshold 0.5 \
  --threads 1

# 2. 批量提取声纹向量（CLI 短命子进程模式）
heard-onnx-helper embed \
  --manifest manifest.json \
  --model /models/cnceleb_resnet34_LM.onnx \
  --model-id wespeaker-cnceleb-resnet34-lm-v1 \
  --vad-model /models/silero_vad.onnx \
  --vad-threshold 0.5 \
  --threads 1

# 3. 启动 HTTP Sidecar（统一 POST /v1/audio/speaker-embeddings 字节流协议）
heard-onnx-helper serve \
  --model /models/cnceleb_resnet34_LM.onnx \
  --model-id wespeaker-cnceleb-resnet34-lm-v1 \
  --vad-model /models/silero_vad.onnx \
  --vad-threshold 0.5 \
  --host 127.0.0.1 \
  --port 8091 \
  --threads 1

# 4. 阶段 0 离线标定
python calibrate.py \
  --dataset ./calibration_samples.json \
  --model WeSpeaker-ResNet34=/models/cnceleb_resnet34_LM.onnx \
  --model ReDimNet2=/models/redimnet2.onnx \
  --vad-model /models/silero_vad.onnx \
  --threads 1
```

`calibrate.py` 的 `--dataset` 为 JSON 数组，每条样本包含以下字段：

```json
[
  {"id": "s1", "speaker": "me", "device": "desktop_macos", "audio_path": "/path/to/me_mac_1.ogg"},
  {"id": "s2", "speaker": "me", "device": "offline_bean", "audio_path": "/path/to/me_bean_1.ogg"},
  {"id": "s3", "speaker": "alice", "device": "desktop_macos", "audio_path": "/path/to/alice_1.ogg"}
]
```

与 `apps/server` 的完整集成步骤与配置契约见 [../../docs/usage.md](../../docs/usage.md) 与 [../../docs/configuration.md](../../docs/configuration.md)。
