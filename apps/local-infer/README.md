# apps/local-infer（可选本地算力推理端）

> **二期规划（暂未实现）**。核心定位：**完全无状态的本地音频模型推理节点，不碰数据库、不存业务状态，首期用于跨场声纹特征提取。**

## 核心职责
1. **Outbound Pull 拉取任务**：从 `apps/server` 租用待处理推理任务（默认走主动 HTTPS 轮询，适配家里 Mac / NAT 后无公网 IP 且随时合盖休眠的场景；也支持同机 Sidecar 模式）。
2. **轻量 ONNX 推理（免 PyTorch）**：基于 `sherpa-onnx`（Apache-2.0）+ `ONNX Runtime`（MIT）+ `Silero VAD`（MIT）+ `3D-Speaker CAM++ / ERes2Net`（Apache-2.0），对短语音切片过滤静音后输出 L2 归一化声纹向量与质量指标。
3. **优雅降级**：本端离线或未启用时，完全不影响 `apps/server` 的录音接收、云端转写、LLM 纪要与检索功能。

详细架构、任务契约与云端声纹 API 评估见 [docs/local-infer-architecture.md](../../docs/local-infer-architecture.md)。
