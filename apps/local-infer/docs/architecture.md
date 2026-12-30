# 组件架构说明

`apps/local-infer` 是面向 **Apple Silicon Mac** 的极简本地推理节点：以约 900 行纯 Python（FastAPI + `mlx-audio`）替代原 8,600 行 Rust + CrispASR 封装，直接跑在原生 Apple MLX + Metal 上，把 M1 Max 等 Apple Silicon 芯片的统一内存带宽真正跑满。

---

## 1. 进程架构：轻量 HTTP 控制面 + 隔离 MLX Worker 子进程

```mermaid
flowchart LR
    Srv["apps/server (Go)"] -->|"POST /v1/audio/transcriptions\nGET /healthz"| HTTP["FastAPI 控制面 (~30 MB RSS)\n鉴权 / 流式限额 / 单槽 FIFO / 断连监听"]
    HTTP -->|"ffmpeg 解码 24 kHz WAV\n+ 静音短路"| Dec["音频解码与静音短路"]
    Dec -->|"非静音音频\nJSON-Lines stdio"| Worker["隔离 MLX Worker 子进程\nVibeVoice-ASR-8bit + Qwen3-ForcedAligner-bf16"]
    HTTP -.->|"idle_unload_sec / 499 断连 / 手动 unload\nSIGKILL 进程组"| Worker
```

**为什么把 MLX 放进独立子进程，而不是直接跑在 HTTP 进程内？**
1. **100% 确定性归还 GPU/系统内存**：Python 进程内单纯 `del model; mx.clear_cache()` 仍会残留 Metal 缓冲池与 Python Arena 内存；连续请求期间 Worker 保持常驻免冷加载，空闲满 `idle_unload_sec`（默认 180s）直接 `SIGKILL` 进程组，macOS 立刻回收 100% 内存与显存。
2. **毫秒级断连强杀**：当服务端跳过/取消任务或客户端断连时，Metal 前向计算无法在 Python 单线程内优雅打断；直接向 Worker 进程组发送 `SIGKILL` 即可秒级腾出 Mac GPU，不产生僵尸推理。
3. **故障隔离**：即使极端超长音频触发 Worker OOM，轻量 HTTP 服务本身不崩溃，`/healthz` 保持响应并由下次请求自动拉起新 Worker。

---

## 2. 端到端推理流水线

1. **流式 Multipart 接收**：边写盘边校验 `max_upload_bytes`（`413`）与每块空闲超时 `upload_timeout_sec`（`408`），绝不将大文件整块读入内存。
2. **单槽 FIFO 排队**：同一时间只执行 1 场推理，队列上限 `max_queue_size`（默认 1，吸收电脑双轨左右声道并发），超限立刻返回 `503 + Retry-After: 5`。
3. **24 kHz 统一解码与静音短路**：调用系统 `ffmpeg` 解码为 24 kHz 单声道 PCM16 WAV（上限 6 小时），若峰值低于 `-78 dBFS` 或时长 `< 50 ms`，直接返回空结果，不拉起 MLX Worker。
4. **原生 VibeVoice-ASR 转写与分离**：传入 24 kHz WAV 与个人热词 `hotwords`，生成预算按 `clamp(ceil(dur * 14.0), 512, 32768)` 自动伸缩，避免密集中文对话撞帽截断。
5. **可选词级强制对齐（`Qwen3-ForcedAligner`）**：仅对洁净非占位段（跳过 `[Hard Speech]`、`[Music]`、`[Silence]` 等且保留原文）在内存中通过 `scipy.signal.resample_poly(2, 3)` 降采样至 16 kHz 后逐段对齐，执行单调性校验；单段异常无损降级为段级时间戳。
6. **零落盘留存**：无论成功、报错还是断连，`finally` 均无条件删除当次请求临时目录。

---

## 3. 实测性能（Apple M1 Max / 64 GB / Metal）

测试样本：3 说话人不重复中英混合会议对话（24 kHz 单声道 WAV），对比旧 `CrispASR v0.8.61 Q8_0`：

| 方案 | 8 分钟音频 | 20 分钟音频（单遍直出） | 纯解码速度 | 峰值 GPU 显存（8m / 20m） | 说话人纯度 |
| --- | --- | --- | --- | --- | --- |
| **MLX `VibeVoice-ASR-8bit`（默认）** | **86 s**（RTF `0.18×`） | **242 s**（RTF `0.20×`） | **36 / 30 tok/s** | 13.6 GB / 17.8 GB | **100%** |
| **MLX `VibeVoice-ASR-4bit`** | **63–66 s**（RTF `0.13×`） | **180 s**（RTF `0.15×`） | **54 / 46 tok/s** | 10.0 GB / 14.2 GB | **100%** |
| *旧 `CrispASR v0.8.61 Q8_0`* | *715 s（单遍）/ 1427 s（重跑）* | *预计 >30 分钟* | *~6–7 tok/s* | *~10.6 GB* | — |

---

## 4. 平台边界与许可证

- **平台限制**：MLX 仅支持 **macOS Apple Silicon**。需要 Linux/Windows 本地推理或云端无硬件部署的场景，请在 `apps/server` 选用档位 1（火山引擎 Seed-ASR 2.0）或 OpenAI 兼容远端 ASR。
- **全栈宽松许可**：`fastapi`（MIT）、`uvicorn`（BSD-3-Clause）、`python-multipart`（Apache-2.0）、`pyyaml`（MIT）、`numpy`/`scipy`/`soundfile`（BSD-3-Clause）、`mlx` / `mlx-audio`（MIT）、`VibeVoice-ASR`（MIT）、`Qwen3-ForcedAligner`（Apache-2.0）。系统 `ffmpeg` 仅以独立子进程调用。
