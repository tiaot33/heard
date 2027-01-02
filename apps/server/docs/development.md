# 开发与构建指南

本文面向参与 `apps/server` 及伴生工具 `tools/onnx-helper` 开发、调试、测试与扩展的贡献者。配置项与接口契约见 [配置与接口参考](configuration.md)，架构设计见 [组件架构文档](architecture.md)。

---

## 1. 开发环境要求

| 依赖 | 版本要求 | 用途与说明 |
|---|---|---|
| **Go** | **`1.27.3` 及以上**（见 [go.mod](../go.mod)） | 源码使用了 Go 1.27 标准库特性：`encoding/json/v2`、`encoding/json/jsontext`、`uuid`（UUIDv7）、`errors.AsType`、`sync.WaitGroup.Go`、`new(expr)`、`os.OpenRoot` |
| **Node.js & npm** | **Node `22+`** | 构建与测试 `apps/server/web/` 前端工程（Vite 8 + React 19 + Tailwind CSS v4 + `@ui-sdk/react`），产物输出至 `internal/web/dist/` 供 Go `//go:embed dist/*` 嵌入 |
| **`ffmpeg` / `ffprobe`** | 推荐系统安装 | 外部 WAV 自动转 Ogg Opus、双轨拆道（含左轨静音检测）、长录音单区间 Opus 截取、`ffmpeg` VAD 回退、非 WAV 容器元信息探测与声纹切片提取（核心单测中涉及 `ffmpeg` 的用例在缺失时会自动跳过或按条件校验） |
| **Python + `uv`** | Python `>= 3.10`（可选） | 仅开发/测试 `tools/onnx-helper` 时需要 |
| **Docker** | 可选 | 多阶段构建统一 Debian 生产镜像（[Dockerfile](../Dockerfile)：`node:22-slim` 编译前端 → `golang:1.27.3-bookworm` 静态编译 Go 二进制 → `debian:bookworm-slim` 运行时） |

---

## 2. 目录与 `internal/*` 包职责地图

```text
apps/server/
├── cmd/heard/            # 进程入口：参数路由（heard / heard serve）、信号处理、依赖装配与优雅停机
├── config.example.yaml   # 全量静态配置模板
├── Makefile              # 前端构建/单测、Go 静态编译、交叉编译、vet 与 race 测试入口
├── Dockerfile            # 三阶段构建镜像（node:22-slim 编前端 -> golang 编单二进制 -> debian:bookworm-slim 运行时）
├── docker-compose.yml    # 低配 VPS 默认编排模板（mem_limit: 512m）
├── web/                  # Web 管理台前端源码（React 19 + TypeScript + Vite 8 + Tailwind CSS v4 + @ui-sdk/react）
│   ├── public/           # 静态公共资源（favicon.svg）
│   ├── src/
│   │   ├── app/          # AuthScreen、AppShell、shell-context 与全局路由装配
│   │   ├── components/   # 基于 @ui-sdk/react 的基础组件库
│   │   ├── features/     # 按业务域隔离的模块（sessions/digests/stats/drafts/speakers/hotwords/settings/usage/ops/upload）
│   │   └── lib/          # API 客户端、Hash 路由、Agent Bridge / WebMCP 封装、Toast 与未保存保护
│   └── vite.config.ts    # 构建产物输出到 ../internal/web/dist/，开发态代理 /api 与 /healthz -> :4327
├── internal/
│   ├── config/           # 四层优先级配置加载、严格 YAML 解析（KnownFields）与参数校验
│   ├── db/               # SQLite 双池（Writer/Reader）、Schema 迁移、FTS5 触发器、任务租约、去重与声纹 DAO
│   ├── dedup/            # 纯 Go 转写后文本锚点 + 时钟偏移 Δt 跨设备去重与左右轨归属算法
│   ├── httpapi/          # HTTP 路由、Bearer 鉴权、multipart 流式上传与关闭边界检测、各业务 API Handler
│   ├── ingest/           # 音频流暂存、SHA-256 幂等归档、长录音路由、inbox/ 目录监听与音频/文件名时间探测
│   ├── mcp/              # Streamable HTTP MCP 服务端装配与 7 个工具注册
│   ├── pipeline/         # 异步 Worker 池、租约心跳、VAD 切分、双轨拆道/ASR、LLM 稀疏校对、切块、摘要与声纹任务
│   ├── provider/         # 外部云端/兼容接口客户端（OpenAI SDK v3、Gemini SDK、Seed-ASR、Deepgram ASR）
│   ├── pullsync/         # 可插拔拉取调度底座（Runner/Scheduler/Manager）、Plaud V2 与安克 lark-cli 适配器
│   ├── search/           # FTS5 全文检索、进程内 int8 粗排 + float32 精排向量缓存与 RRF 混合融合
│   ├── service/          # 统一应用服务层（同时被 httpapi、mcp、web 复用）
│   ├── stats/            # 说话人时长/轮次统计聚合与规范本人（is_self = 1）归口
│   ├── voiceprint/       # 声纹切片提取、CLI/HTTP Extractor 客户端、多原型余弦匹配与历史追认
│   └── web/              # //go:embed dist/* 静态托管、AudioSessionStore Cookie 管理与严格 CSP 安全头
└── tools/onnx-helper/    # 轻量零 PyTorch Python 工具（Silero VAD / 声纹向量提取 / 回环 Sidecar / 阶段 0 标定）
```

---

## 3. 常用开发、测试与构建命令

在 `apps/server/` 目录下执行：

```bash
# 前端类型检查、单测与生产构建（输出到 internal/web/dist/）
make web-test
make web-build

# Go 静态检查（会自动依赖 web-build）
make vet

# Go 全量测试（开启竞态检测，禁用测试缓存，自动依赖 web-build）
make test

# 单独运行某个包测试或性能基准测试
go test -race -v ./internal/dedup/...
go test -race -v ./internal/voiceprint/...
go test -run TestPerf ./internal/search/... ./internal/pipeline/...

# 零 CGO 静态编译（自动先执行 web-build，再嵌入 dist/*）
make build              # -> bin/heard
make build-linux-amd64  # -> bin/heard-linux-amd64
make build-linux-arm64  # -> bin/heard-linux-arm64
make build-darwin-arm64 # -> bin/heard-darwin-arm64
```

> **注意**：所有编译目标均强制 `CGO_ENABLED=0`，且启用 `-trimpath -ldflags="-s -w"`；修改依赖时不可引入需要 CGO 的包。

### `tools/onnx-helper` 开发与测试

```bash
cd apps/server/tools/onnx-helper
uv sync --extra dev
uv run pytest -v
```

---

## 4. SQLite Schema 迁移与 FTS5 注意事项

- **单写多读连接池（[internal/db/db.go](../internal/db/db.go)）**：
  - `Writer` 连接池限制为 `1` 个连接，启用 `WAL`、`foreign_keys=ON`、`busy_timeout=5000`、`synchronous=NORMAL` 与 `_txlock=immediate`，避免并发写锁死；
  - `Reader` 连接池为 `max(4, NumCPU)`，开启 `query_only=ON`。
- **幂等建表与增量迁移（[internal/db/schema.go](../internal/db/schema.go)）**：
  - `InitSchema` 在 `BEGIN IMMEDIATE` 事务中执行，先建表再通过 `PRAGMA table_info` 检查并按需 `ALTER TABLE ADD COLUMN`（如 `ensureSessionsColumns`、`ensureSessionSpeakersColumns`、`ensureSpeakerEmbeddingsColumns`），再执行数据迁移（`migrateLegacyVoiceprintData`）和创建索引。
  - 新增表列时，务必同时更新 `schemaTablesSQL` 中的建表语句与 `ensure*Columns` 迁移函数，保证老库无痛升级。
- **FTS5 中文全文检索与校对稿同步**：
  - `transcript_segments_fts` 使用 `tokenize='trigram'` 并挂载在视图 `transcript_segments_fts_source`（`COALESCE(NULLIF(corrected_text, ''), text)`）上；
  - 任何对 `transcript_segments` 的 `INSERT`/`UPDATE`/`DELETE` 都会由触发器自动同步 FTS5 索引；切勿绕过触发器直接改写 FTS 虚表。
- **内存向量缓存版本同步**：
  - `semantic_chunks`、`sessions`、`session_speakers`、`speakers` 的变更触发器会自增 `search_index_state` 的 `chunk_version` 或 `meta_version`，`internal/search/vector_index.go` 据此做快照失效检查。新增涉及检索过滤字段的写操作时，确认其落在已覆盖触发器的表上。

---

## 5. 内嵌前端 `apps/server/web/` 与 `internal/web` 开发方式

- **前端工程与嵌入边界**：
  - 前端源码位于 [apps/server/web/](../web/)（React 19 + TypeScript + Vite 8 + Tailwind CSS v4 + `@ui-sdk/react`），全部产物打包为离线自包含静态文件（零外部 CDN、零运行时外链）输出至 `apps/server/internal/web/dist/`（`.gitignore` 忽略，不提交构建产物），由 [internal/web/web.go](../internal/web/web.go) 通过 `//go:embed dist/*` 编入单一静态 Go 二进制。
  - 首次检出后必须先执行 `make web-build`（或 `cd apps/server/web && npm ci && npm run build`），再运行 `go build` / `go test`；Docker 构建时 [Dockerfile](../Dockerfile) 的 `web-builder`（`node:22-slim`）阶段会自动完成 `npm ci && npm run build` 并拷贝 `dist/` 至 Go 编译阶段。
- **本地前后端热更新联调（Vite Dev Proxy + Go Server）**：
  1. 先在终端 1 启动 Go 服务端（确保至少执行过一次 `make web-build`）：
     ```bash
     cd apps/server
     HEARD_AUTH_TOKEN="dev-token" HEARD_LISTEN_ADDR="127.0.0.1:4327" go run ./cmd/heard
     ```
  2. 再在终端 2 启动 Vite 开发服务器（`vite.config.ts` 已自动将 `/api` 与 `/healthz` 代理至 `http://127.0.0.1:4327`）：
     ```bash
     cd apps/server/web
     npm run dev
     # 浏览器打开 http://127.0.0.1:5173/ 即可热更新联调
     ```
  3. 交付或验收单二进制嵌入态时，执行 `cd apps/server/web && npm run typecheck && npm run test && npm run build`，再以 `http://127.0.0.1:4327/` 访问 Go 内嵌版本。
- **严格安全头与 Agent Bridge**：
  - [internal/web/web.go](../internal/web/web.go) 强制下发 `Content-Security-Policy: default-src 'self'; media-src 'self' blob:; img-src 'self' data:; style-src 'self'; script-src 'self'; connect-src 'self'; frame-ancestors 'none'`，禁止外部脚本/样式、HTML 内联 `<script>`/`onclick="..."`/`style="..."` 及 `iframe` 嵌入。
  - `@ui-sdk/react` Agent Bridge（`window.__HEARD_AGENT__`）与 WebMCP 工具注册位于 [web/src/lib/agent.ts](../web/src/lib/agent.ts)，所有密码/API Key 输入框均标记 `type="password"` 与 `data-agent-secret`，确保不向 Agent 快照暴露明文密钥。
  - 原声流播放经由 `GET /api/v1/sessions/{session_id}/audio`，服务端用 `os.OpenRoot` 严格限制在 `archive/` 目录内且拒绝软链接，并配合 `heard_audio_session` HttpOnly Cookie 避免把 Bearer Token 暴露到 `<audio src>` URL。

---

## 6. 扩展新 Provider 或新 PullSync 适配器

### 6.1 接入新的云端/本地 ASR、Embedding 或 LLM Provider

1. 在 [internal/provider/types.go](../internal/provider/types.go) 中对照目标接口：`ASRProvider`、`EmbeddingProvider`、`LLMProvider` 或 `TranscriptCorrector`。
2. 在 `internal/provider/` 新增实现文件，按统一约定返回 `*provider.APIError`（`408`、`429`、`>= 500` 会自动进入流水线指数退避重试，其他 `4xx` 视为永久错误），并用 `readBoundedBody` / `readErrorBody` 限制响应体积。
3. 在 [internal/config/config.go](../internal/config/config.go) 的 `Validate()` 中放行新 provider 名称，并在 [cmd/heard/main.go](../cmd/heard/main.go) 的 `buildPipelineWorkerWithVoiceprint` 中完成实例化装配。
4. 在 `internal/provider/provider_test.go` 补充 `httptest` 契约测试。

### 6.2 接入新的硬件或外部音频 PullSync 适配器

1. 在 `internal/pullsync/` 中实现 `SourceAdapter` 接口（定义见 [internal/pullsync/adapter.go](../internal/pullsync/adapter.go)）：
   - `Name() string`：唯一数据源标识（作为 `pull_sync_cursors.source_name` 主键）；
   - `Poll(ctx context.Context, cursor string) (PollResult, error)`：按游标增量拉取条目列表及 `NextCursor` / `HasMore`。
2. 每条 `PulledRecording` 通过 `OpenAudio` 流式返回音频；外层 `Runner` 已统一处理每源互斥锁、外部 ID + SHA-256 双重去重、CAS 游标提交与敏感令牌错误脱敏。
3. 在 [internal/config/yaml.go](../internal/config/yaml.go) 与 [internal/config/config.go](../internal/config/config.go) 增加对应配置段，在 [internal/pullsync/manager.go](../internal/pullsync/manager.go) 和 [cmd/heard/main.go](../cmd/heard/main.go) 注册调度与运维状态输出。

---

## 7. 依赖与开源许可证红线

- 全栈仅允许商用友好的 **MIT / Apache-2.0 / BSD** 依赖，**严禁引入 GPL / LGPL 依赖或 CGO 库**。
- 当前 [go.mod](../go.mod) 仅保留 3 个直接依赖：
  - `github.com/modelcontextprotocol/go-sdk`（MIT）
  - `go.yaml.in/yaml/v3`（MIT / Apache-2.0）
  - `modernc.org/sqlite`（BSD-3-Clause，纯 Go SQLite）
- 系统 `ffmpeg` / `ffprobe` 与 `lark-cli` 仅通过外部子进程调用，绝不静态链接。
- `tools/onnx-helper` 仅依赖 `numpy`（BSD）与 `onnxruntime`（MIT），零 PyTorch。
