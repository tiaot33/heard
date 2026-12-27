# apps/server（Go 统一处理服务端与 AI 接入层）

`apps/server` 是 `heard` 的核心后端服务进程（二进制名 `heard`），以单一静态二进制提供统一音频收件箱、云端/本地兼容转写与摘要流水线、跨设备去重与跨场声纹识别、SQLite 混合检索、Streamable HTTP MCP（`POST /mcp`）及内置离线 Web 管理台（`GET /`）。它面向个人 1C1G / 2C2G 低配 VPS 常驻部署，无外部数据库或中间件依赖。

---

## 核心能力

- **统一收件箱与硬件拉取（`ingest` / `pullsync`）**：支持 `POST /api/v1/ingest/upload`（Bearer Token 鉴权 + SHA-256 幂等去重 + `ingest-meta.schema.json` 严格校验）、本地 `inbox/` 目录监听（`inbox/plaud/` 与 `inbox/anker/` 自动归类为 `offline_bean` 并提取容器/文件名录制时间），以及内置 **安克录音豆（`anker_lark`）** 与 **Plaud V2（`plaud`）** 增量拉取适配器。
- **长录音 VAD 切分与云端处理流水线（`pipeline` / `vad`）**：将超长单轨连续录音（默认 `>= 20m`）落盘至 `raw_recordings`，通过按需本地 Silero VAD CLI（默认单线程、可通过 `onnx.threads` / `HEARD_ONNX_THREADS` 调整，或自动回退 `ffmpeg`）切分为独立会话并零副本归档；支持电脑双轨拆声道（左声道 `[我]` / 右声道远端说话人分离）、个人热词表透传、可选 LLM 稀疏词级错字校对（仅写 `corrected_text`，不改原始逐字稿）、语义切块与 Embedding、短片段轻量化路径与 LLM 摘要/待审草稿生成。
- **转写后跨设备去重折叠（`dedup`）**：落库事务内对 ±5 分钟窗口内的非噪声会话执行文本锚点与时钟偏移（Δt）对齐；已被电脑双轨完整覆盖的外部录音自动标记 `duplicate_of_session_id` 无损折叠，保留原始音频与逐字稿，可随时查看或一键取消折叠。
- **自闭环跨场声纹识别（`voiceprint`，默认 `auto`）**：Go 主进程保持 `CGO_ENABLED=0` 零 CGO，统一容器镜像内置 `heard-onnx-helper` 与经 SHA256 校验的 Silero VAD / WeSpeaker 模型（默认 `wespeaker-cnceleb-resnet34-lm-v1`，256 维），通过异步 `voiceprint` 任务调用本地轻量零 PyTorch ONNX Helper（`cli` 短命子进程或可选外部 `http` Sidecar），结合已确认多原型底库、跨设备 `[我]` 冷启动、LLM 交叉印证与历史追认识别跨场说话人。
- **单文件存储、混合检索与统一开放层（`db` / `search` / `mcp` / `web`）**：单文件 SQLite（纯 Go `modernc.org/sqlite`，WAL 模式 + FTS5 `trigram` 全文索引 + 进程内余弦语义检索）；通过 Streamable HTTP MCP 暴露 7 个工具，通过 `embed.FS` 内嵌纯离线 Web 管理台承接人工审阅与日常运维。

---

## 当前状态与限制

- **已实现并验证**：本地与 Docker 统一 Debian 镜像（内置 `ffmpeg`、`heard-onnx-helper` 与校验模型）部署、`config.yaml` 四层配置、HTTP/目录收件箱、长录音 VAD 切分、OpenAI 兼容（含与 `apps/local-infer` 零代码联调）与 Deepgram ASR、LLM 稀疏校对与摘要、转写后文本锚点去重、跨场声纹引擎与 `heard-onnx-helper` 单元测试、混合检索、Streamable HTTP MCP 与 Web 管理台全流程。
- **尚未在真实外部环境端到端验证**：
  - 与 Windows 真机电脑端采集器/桌面壳的联合实测；
  - 已绑定录音设备的 Plaud 真账号端到端同步实测（已完成协议层单测与令牌安全托管）；
  - 跨场声纹识别的默认余弦阈值（`0.72` / `0.55` / `0.08`）需在生产启用前用个人真实音频经 `tools/onnx-helper/calibrate.py` 标定。
- **已知约束**：
  - `heard` 是纯服务端启停进程，不提供查询/运维 CLI 或 `stdio` MCP；
  - 官方 `Dockerfile`（统一 `debian:bookworm-slim`）内置 `heard`、`ffmpeg`、`heard-onnx-helper` 与轻型 ONNX 模型，不内置 `lark-cli`（安克同步建议宿主机直跑或挂载兼容二进制）；
  - 归档音频静态加密暂未实现。

---

## 快速开始

### 方式一：本地运行（Go 1.27.3+）

```bash
cd apps/server
mkdir -p data
cp config.example.yaml data/config.yaml
chmod 600 data/config.yaml
# 编辑 data/config.yaml：修改 server.auth_token，并按需填写 asr / embedding / llm 配置

go run ./cmd/heard
```

启动成功后验证服务状态：

```bash
curl -fsS http://127.0.0.1:4327/healthz
# 预期输出：{"status":"ok"}
```

浏览器访问 `http://127.0.0.1:4327/`，在顶部输入 `server.auth_token` 即可进入 Web 管理台。

### 方式二：低配 VPS Docker 运行（GHCR 预构建或本地构建）

```bash
cd apps/server
mkdir -p data
cp config.example.yaml data/config.yaml
# 编辑 data/config.yaml：设置 server.auth_token；
# 将 server.listen_addr 改为 "0.0.0.0:4327"、server.data_dir 改为 "/data"（或删除这两行以沿用容器默认值）
chmod 600 data/config.yaml
sudo chown -R 10001:10001 data

# 直接拉取 GHCR 多架构预构建镜像（推荐）：
docker compose pull && docker compose up -d
# 或本地源码构建：
# docker compose up -d --build

curl -fsS http://127.0.0.1:4327/healthz
```

默认镜像 `ghcr.io/tiaot33/heard-server:latest` 已合入 `heard-onnx-helper` 与内置 Silero VAD / WeSpeaker 模型，开箱即支持本地 Silero VAD 与跨场声纹（历史 `:onnx` 标签保留为指向同一镜像的过渡别名）；详细步骤见 [使用与部署操作指南](docs/usage.md)。

---

## 文档导航

| 文档 | 目标读者 | 内容 |
|---|---|---|
| [docs/usage.md](docs/usage.md) | 部署者与日常使用者 | 本地/Docker 部署、接入各类音频与硬件同步、切换云端或 `local-infer` ASR、标定开启声纹、接入 MCP 与 Web 管理台操作、常见排障 |
| [docs/configuration.md](docs/configuration.md) | 运维与接口调用方 | 四层配置优先级与校验规则、全量配置项/环境变量/CLI 速查、VAD 与 ONNX Helper 契约、全量 HTTP API 与 MCP 工具参考 |
| [docs/development.md](docs/development.md) | 贡献者 | Go 1.27.3 环境要求、目录与 `internal/*` 包职责、测试与 `CGO_ENABLED=0` 交叉编译、SQLite 迁移、内嵌前端开发、扩展 Provider / PullSync |
| [docs/architecture.md](docs/architecture.md) | 架构维护者 | 系统边界、内部模块分解、入库/切分/转写/去重/声纹数据流、SQLite 混合检索、任务状态机、关键架构决策与低配 VPS 资源特征 |
| [tools/onnx-helper/README.md](tools/onnx-helper/README.md) | 声纹与 VAD 运维者 | 轻量零 PyTorch ONNX Helper（`vad` / `embed` / `serve`）与阶段 0 标定脚本使用说明 |

### 跨组件契约与配套文档

- 音频上传元数据契约：[contracts/ingest-meta.schema.json](../../contracts/ingest-meta.schema.json)
- MCP 工具契约：[contracts/mcp-tools.md](../../contracts/mcp-tools.md)
- AI 助手操作规范：[packages/skill/SKILL.md](../../packages/skill/SKILL.md)
- 整仓架构与本地推理边界：[docs/architecture.md](../../docs/architecture.md)、[docs/local-infer-architecture.md](../../docs/local-infer-architecture.md)
