# 开发与测试指南

本文面向修改或验证 `apps/local-infer` 的开发者。组件架构见 [组件架构说明](architecture.md)，接口与配置见 [配置与接口参考](configuration.md)。

---

## 目录导航

```text
apps/local-infer/
├── pyproject.toml                 # uv 工程定义（mlx-audio 仅在 darwin+arm64 按平台标记安装）
├── uv.lock                        # 锁定依赖版本
├── config.example.yaml            # 全量配置模板（单测校验零未知键）
├── deploy/macos/                  # macOS LaunchAgent 模板
├── heard_local_infer/
│   ├── __init__.py                # 版本号（__version__）
│   ├── config.py                  # CLI / ENV / YAML 合并、旧键迁移提示与非回环 api_key 强制校验
│   ├── pipeline.py                # 格式校验、ffmpeg 24k 解码与静音短路、热词解析、占位符与单调词校验
│   ├── worker.py                  # 隔离 MLX 子进程（VibeVoice-ASR + Qwen3-ForcedAligner）
│   ├── server.py                  # FastAPI 控制面、流式 multipart 限额/超时、单槽 FIFO、断连强杀、空闲回收
│   └── cli.py                     # 命令行入口（配置非法直接退 2）
└── tests/
    ├── mock_worker.py             # 无 GPU/无模型的确定性 Mock Worker
    ├── test_pipeline.py           # 配置、热词、占位符、说话人归一化、词级单调性与静音检测单测
    ├── test_http_server.py        # 鉴权、400/408/413/415/499/503、FIFO 排队、断连强杀、空闲/手动卸载测试
    └── test_go_compat.py          # 运行未修改的 apps/server Go 客户端做端到端兼容测试（含可选实机 MLX 用例）
```

---

## 本地校验命令

在 `apps/local-infer/` 目录下执行：

```bash
# 同步开发依赖（Linux CI 与 macOS 均适用）
uv sync --extra dev

# Ruff 静态检查
uv run ruff check heard_local_infer tests

# 运行全部单测、HTTP 边界测试与 Go 客户端兼容测试（无 GPU 可跑）
uv run pytest -v

# 在 Apple Silicon Mac 上运行真实 MLX VibeVoice + Qwen3-ForcedAligner 端到端测试
HF_ENDPOINT=https://hf-mirror.com LIVE_MLX_TEST=1 uv run pytest -v -k live_mlx
```

---

## CI 说明

[.github/workflows/local-infer-ci.yml](../../../.github/workflows/local-infer-ci.yml) 在 `ubuntu-latest` 上运行：
- 因 `pyproject.toml` 对 `mlx-audio` 声明了 `sys_platform == 'darwin' and platform_machine == 'arm64'`，Linux CI 零消耗 macOS runner 分钟数即可完成 `ruff check`、全套单元/HTTP 边界测试以及真实 Go `OpenAICompatASR` 端到端协议兼容测试。
