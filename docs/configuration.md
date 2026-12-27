# `heard` 整仓配置总览与跨组件联调参考

本文为整仓库跨组件配置的精确参考，用于快速核对**每个组件各自的配置位置、权限、优先级、跨组件必须成对一致的参数/密钥、端口与本地控制接口，以及环境变量命名空间**。

各组件的全量参数表请直接查阅对应组件的配置文件参考：
- 桌面端全量配置：[`apps/desktop/docs/configuration.md`](../apps/desktop/docs/configuration.md)
- 无头采集器全量配置：[`apps/recorder/docs/configuration.md`](../apps/recorder/docs/configuration.md)
- 服务端全量配置与 API：[`apps/server/docs/configuration.md`](../apps/server/docs/configuration.md)
- 本地推理端全量配置与接口：[`apps/local-infer/docs/configuration.md`](../apps/local-infer/docs/configuration.md)

---

## 1. 全仓配置文件、数据目录与优先级总览

| 组件 | 配置文件位置 | 默认数据 / 缓存目录 | 权限与格式要求 | 生效方式 | 覆盖优先级（高 → 低） |
| --- | --- | --- | --- | --- | --- |
| **`apps/recorder`** | `<data_dir>/config.json`（与 `apps/desktop` 共享） | macOS：`~/Library/Application Support/heard-recorder`<br>Windows：`%APPDATA%\heard-recorder`<br>Linux：`~/.local/share/heard-recorder` | JSON，Unix 原子写 `0600`（排他锁 `.config.lock`） | 运行中 `daemon` 支持大部分字段热更新；`chunk_secs` 下次新会话生效（全链路统一 Ogg Opus 封存） | CLI 参数 > 环境变量 > `config.json` > 默认值 |
| **`apps/desktop`** | 共用 `<data_dir>/config.json`<br>专属 `<data_dir>/desktop.json`（仅语言偏好） | 与 `apps/recorder` 完全相同 | 均以 Unix `0600` 原子写入 | 界面保存走串行增量补丁；语言与自动录音开关即时生效 | CLI 参数 > 环境变量 > `config.json` / `desktop.json` > 默认值 |
| **`apps/server`** | 显式 `--config` / `HEARD_CONFIG`，或自动探测 `<data_dir>/config.yaml` | 本地：`./data`<br>Docker 容器：`/data` | 静态 YAML（≤ 1 MiB，禁止软链接，严格 `KnownFields`）；含密钥时权限宽于 `0600` 输出 `WARN`；回环无 Token 启动自动生成 `0600` `<data_dir>/auth_token` | `config.yaml` 修改后重启生效；Web 管理台「方案配置」（`PUT /api/v1/settings/pipeline`）写入 SQLite `runtime_settings` 的核心转写/校准字段支持进程内原子热切换（零重启） | 常规静态项：CLI 参数 > 非空 `HEARD_*` 环境变量 > `config.yaml` > 默认值（含 `HEARD_DEFAULT_*` / `TZ`）<br>**Web 方案配置托管字段**（`asr_mode`、`seed_asr.*`、`local_infer.*`、`llm.{base_url,api_key,model,reasoning_effort}`、`correction.{enabled,audio_grounded,audio_mode,base_url,api_key,model,reasoning_effort}`）：**`env_locked`（CLI / 环境变量）> `db`（SQLite `runtime_settings` / Web 方案配置）> `yaml`（`config.yaml`）> `default`**（Web 保存后仅改 YAML 不会覆盖 `db` 项） |
| **`apps/local-infer`** | 显式 `--config` / `LOCAL_INFER_CONFIG`，否则自动探测 `./config.yaml` 与 `~/.config/heard-local-infer/config.yaml` | 模型缓存：`~/.cache/heard-local-infer/models`<br>临时目录：`~/.cache/heard-local-infer/tmp` | 静态 YAML（严格 `deny_unknown_fields`，任何错误以退出码 `2` 快速失败）；回环默认免 `api_key`，非回环强制要求 `api_key` | 修改后重启进程生效 | CLI 参数 > `LOCAL_INFER_*` 环境变量 > YAML > 默认值 |

---

## 2. 跨组件成对配置与密钥对齐矩阵

部署多组件联调时，以下 6 组参数必须按表两侧严格对齐：

| 联调关系 | 发起方配置（谁去连） | 接收方配置（谁在监听 / 校验） | 对齐规则与常见易错点 |
| --- | --- | --- | --- |
| **电脑端 → 服务端地址** | `apps/desktop` 或 `apps/recorder`：`config.json` 的 `server_url`（或 `HEARD_SERVER_URL`） | `apps/server`：`config.yaml` 的 `server.listen_addr`（经反代时为公网 HTTPS 根地址） | 采集端必须填**根地址**（如 `http://127.0.0.1:4327` 或 `https://heard.example.com`），不要拼 `/api/v1/ingest/upload`；禁止 `?`、`#` 与内嵌账密 |
| **电脑端 / Web / MCP → 服务端密钥** | 采集端 `auth_token`（`HEARD_AUTH_TOKEN`）<br>Web 管理台顶部连接框<br>MCP 请求头 `Authorization: Bearer ...` | `apps/server`：`config.yaml` 的 `server.auth_token`（或 `HEARD_AUTH_TOKEN`，回环模式自动写入 `<data_dir>/auth_token`） | 三处共用同一把高强度随机密钥；采集端更换 `server_url` 时拒绝复用旧地址绑定的 Token |
| **服务端 → 本地推理端地址** | `apps/server`：`config.yaml` 的顶层 `local_infer.url`（根地址如 `http://100.x.y.z:8090`，同机零配置自动探测 `127.0.0.1:8090`） | `apps/local-infer`：自身 `config.yaml` 的 `server.listen_addr`（默认 `127.0.0.1:8090`） | **`local-infer` 的 `server.listen_addr` 是它自己的监听地址**，不是 `apps/server` 的地址；跨机部署仅绑定推理节点本机的 Tailscale / WireGuard IP |
| **服务端 → 本地推理端密钥** | `apps/server`：`config.yaml` 的 `local_infer.api_key`（或 `HEARD_LOCAL_INFER_API_KEY`） | `apps/local-infer`：`config.yaml` 的 `auth.api_key`（或 `LOCAL_INFER_API_KEY`） | 同机回环双端均可留空；跨机部署时两侧严格一致，并与 `server.auth_token` 独立 |
| **服务端切片上限 ↔ 本地推理 / 云端超时** | `apps/server`：`vad.max_episode_duration`（默认 `45m`）与 `asr.timeout` / `asr.seed_timeout` | `apps/local-infer`（RTF）或火山引擎 `seed_asr`（单任务上限 4 小时，服务端按 230m / 60 MiB 安全切窗） | 本地推理须满足 `max_episode_duration × RTF < asr.timeout`；云端推荐 `asr.provider: seed_asr`（或仅填 `asr.seed_api_key` 自动启用 `volc.seedasr.auc`），整段 Episode 直发无需公网音频 URL |
| **服务端 ↔ 同机 ONNX Helper** | `apps/server`：统一 `onnx.{bin, vad_model, speaker_model}`（留空自动探测 `/opt/heard-onnx-helper` 与 `/models`）及 `voiceprint.mode`（默认 `auto`） | `heard-onnx-helper`：`embed` 子命令（CLI）或 `serve --host 127.0.0.1 --port 8091`（Sidecar） | `http` 模式启用 `--allowed-dir` 时，路径必须覆盖 `apps/server` 临时目录（`TMPDIR` / `os.TempDir()`）；更换声纹模型后触发 `POST /api/v1/voiceprint/backfill` 重算 |

---

## 3. 端口、本地 IPC 与网络方向清单

| 组件 | 监听地址 / 端点 | 协议 | 默认值 | 允许的调用方 | 安全要求 |
| --- | --- | --- | --- | --- | --- |
| **`apps/server`** | `server.listen_addr` | HTTP/1.1（Web / REST API / Streamable HTTP MCP） | 本地 `127.0.0.1:4327`<br>容器 `0.0.0.0:4327`（compose 映射到宿主机 `127.0.0.1:4327`） | 采集端、个人浏览器、外部 AI 客户端 | 公网部署必须前置 HTTPS 反向代理并透传 `X-Forwarded-Proto: https` |
| **`apps/local-infer`** | `server.listen_addr` | HTTP/1.1（OpenAI 兼容 `/v1/audio/transcriptions` 与 `/healthz`） | `127.0.0.1:8090` | `apps/server`、运维健康探针 | **严禁暴露公网**；跨机仅绑定局域网或 Tailscale / WireGuard 虚拟网卡且强制校验 `auth.api_key` |
| **`tools/onnx-helper`（可选 Sidecar）** | `--host:--port` | HTTP/1.1（`/embed`、`/healthz`） | `127.0.0.1:8091` | 同机 `apps/server` | 强制仅监听本机回环地址，不对外开放 |
| **`apps/recorder` / `apps/desktop`（本机控录）** | macOS：`<data_dir>/control.sock`<br>Windows：`\\.\pipe\heard-recorder-<sha256前16字节>` | 本地单行 JSON IPC（消息上限 1 MiB） | 同 `<data_dir>` | 本机 `heard-recorder` CLI / 控录脚本 | Unix `0600` 仅限同用户；Windows 按数据目录哈希隔离 |

---

## 4. 全仓环境变量命名空间总览

各组件环境变量前缀相互隔离，不会产生命名冲突：

| 前缀 / 变量组 | 归属组件 | 常见核心变量 | 完整列表 |
| --- | --- | --- | --- |
| `HEARD_*`（除 `HEARD_RECORDER_*`） | `apps/server` | `HEARD_CONFIG`、`HEARD_LISTEN_ADDR`、`HEARD_DATA_DIR`、`HEARD_TIMEZONE`、`HEARD_AUTH_TOKEN`、`HEARD_LOCAL_INFER_*`、`HEARD_ASR_*`、`HEARD_EMBEDDING_*`、`HEARD_LLM_*`、`HEARD_CORRECTION_*`、`HEARD_ONNX_*`、`HEARD_VAD_*`、`HEARD_VOICEPRINT_*`、`HEARD_ANKER_LARK_*`、`HEARD_PLAUD_*`、`HEARD_STORAGE_*`、`HEARD_DEFAULT_*` | [`apps/server/docs/configuration.md`](../apps/server/docs/configuration.md) |
| `HEARD_RECORDER_DATA_DIR` + `HEARD_SERVER_URL` + `HEARD_AUTH_TOKEN` | `apps/recorder` & `apps/desktop` | 覆盖采集端数据目录、上报服务端根地址与访问 Token（其中 `HEARD_AUTH_TOKEN` 若与服务端在同一终端共享环境变量，请注意作用域隔离） | [`apps/recorder/docs/configuration.md`](../apps/recorder/docs/configuration.md)、[`apps/desktop/docs/configuration.md`](../apps/desktop/docs/configuration.md) |
| `LOCAL_INFER_*` + `ORT_DYLIB_PATH` | `apps/local-infer` | `LOCAL_INFER_CONFIG`、`LOCAL_INFER_LISTEN_ADDR`、`LOCAL_INFER_API_KEY`、`LOCAL_INFER_BACKEND`、`LOCAL_INFER_CACHE_DIR`、`LOCAL_INFER_CRISPASR_BIN`、`LOCAL_INFER_CRISPASR_RELEASE_BASE_URL`、`LOCAL_INFER_NATIVE_LIB_DIR`、`LOCAL_INFER_ORT_RELEASE_BASE_URL`、`LOCAL_INFER_PRELOAD`、`LOCAL_INFER_IDLE_UNLOAD_SEC` | [`apps/local-infer/docs/configuration.md`](../apps/local-infer/docs/configuration.md) |
| `HF_ENDPOINT` / `HF_TOKEN` / `HF_HUB_CACHE` / `HF_HOME` | `apps/local-infer` | 控制 GGUF 权重自动下载源（国内推荐 `https://hf-mirror.com`）与本地 HuggingFace 缓存复用 | [`apps/local-infer/docs/configuration.md`](../apps/local-infer/docs/configuration.md) |
| `CODESIGN_IDENTITY` / `APPLE_*` / `WINDOWS_*` / `RUST_MIN_STACK` | `apps/desktop` & `apps/recorder` 打包/构建 | 签名、公证、Windows 编译器栈大小（`268435456`）与发布门禁 | [`apps/desktop/docs/configuration.md`](../apps/desktop/docs/configuration.md#6-打包脚本参数与环境变量参考) |

---

## 5. 跨组件接口与数据契约索引

修改跨组件交互时，以下契约文档为唯一权威约定：

| 契约 | 参与方 | 权威文件 |
| --- | --- | --- |
| **音频上报元数据 JSON Schema** | `apps/recorder` / `apps/desktop` / 外部导入 → `apps/server` | [`contracts/ingest-meta.schema.json`](../contracts/ingest-meta.schema.json) |
| **Streamable HTTP MCP 工具契约（7 工具）** | 外部 AI 客户端 ↔ `apps/server` (`POST /mcp`) | [`contracts/mcp-tools.md`](../contracts/mcp-tools.md) |
| **AI Agent 记忆查询与草稿规范** | 外部 AI 客户端 | [`packages/skill/SKILL.md`](../packages/skill/SKILL.md) |
| **OpenAI 兼容本地转写契约** | `apps/server` → `apps/local-infer` (`POST /v1/audio/transcriptions`) | [`apps/local-infer/docs/configuration.md`](../apps/local-infer/docs/configuration.md) |
| **Silero VAD CLI & ONNX Helper 契约** | `apps/server` → `heard-onnx-helper`（`vad` / `embed` / `serve`） | [`apps/server/docs/configuration.md`](../apps/server/docs/configuration.md)、[`apps/server/tools/onnx-helper/README.md`](../apps/server/tools/onnx-helper/README.md) |
