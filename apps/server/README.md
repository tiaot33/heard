# apps/server（Go 统一处理服务端 & AI 接入层）

单体静态二进制 + 纯云端 API + 单文件 SQLite（WAL + FTS5 + 向量 BLOB），面向个人低配 VPS（1C1G / 2C2G）常驻部署。`heard` 是纯粹的服务端启停进程：AI 交互统一走 Streamable HTTP MCP（`POST /mcp`），人工运维与审阅统一走内置 Web 管理台（`GET /`）与 HTTP API。

## 核心能力

1. **统一收件箱与可插拔拉取底座 (`ingest` / `pullsync`)**：
   - `POST /api/v1/ingest/upload`（Bearer Token 鉴权 + SHA-256 幂等去重 + `ingest-meta.schema.json` 严格校验）
   - `inbox/` 目录监听：支持 `inbox/plaud/`、`inbox/anker/` 子目录自动标为 `offline_bean`，并优先从音频容器 `creation_time` 与文件名提取真实录制时间 `started_at`
   - 可插拔 `internal/pullsync` 调度与 `pull_sync_cursors` 游标底座（migration v6，支持外部 ID + SHA-256 双重去重，各适配器拥有独立轮询周期与独立退避状态），已内置 **安克录音豆 `AnkerLarkAdapter`**（`HEARD_ANKER_LARK_ENABLED=true`，调用本地已授权 `lark-cli` + 纯 Go 流式下载与 RFC 3533 Ogg 完整性校验）与 **Plaud V2 纯 Go `PlaudAdapter`**（`HEARD_PLAUD_ENABLED=true`，支持 `get_changes` 游标、`501` 回退 `list_recordings` 与 `0600` 令牌安全托管）
2. **云端处理流水线与错字治理 (`pipeline`)**：
   - 跨设备时间轴合并（双轨为主轨、单轨为备份轨）、`ffmpeg` 左右声道拆分（兼容 WAV 与双轨 Ogg Opus）
   - **个人热词表 ASR 引导**：通过 MCP 工具（`list_hotwords` / `add_hotwords` / `delete_hotwords`）或 HTTP API（`GET|POST|DELETE /api/v1/hotwords`）维护人名/专有名词热词，自动透传 OpenAI `prompt` 与 Deepgram `keyterm`
   - **可选 LLM 稀疏词级 Patch 错字校对**：开启 `HEARD_CORRECTION_ENABLED=true` 后，按窗口仅输出词级替换补丁并校验原句匹配，写入 `corrected_text`（永不修改原始 `text`），由 FTS5、切块与纪要消费
   - 语义切块与 Embedding、说话人统计与 LLM 纪要/待审草稿生成
3. **存储与混合检索 (`db` / `search` / `service`)**：纯 Go SQLite（`modernc.org/sqlite`，零 CGO，当前 schema v6）+ FTS5 中文全文检索 + 进程内余弦语义检索。
4. **Streamable HTTP MCP 与极薄 Web 管理台 (`mcp` / `httpapi` / `web`)**：
   - **Streamable HTTP MCP**（`POST /mcp`，Bearer Token 鉴权）：提供 11 个记忆检索、统计、草稿查重/提议与热词管理工具，工具契约见 [contracts/mcp-tools.md](../../contracts/mcp-tools.md)
   - **HTTP API**：`GET /healthz`、`POST /api/v1/ingest/upload`、`GET /api/v1/jobs/{job_id}`、`GET /api/v1/drafts`、`POST /api/v1/drafts/{draft_id}/approve|reject`、`GET|POST|DELETE /api/v1/hotwords`、`GET /api/v1/pullsync/status`、`POST /api/v1/pullsync/{source}/sync`、`POST /api/v1/pullsync/plaud/token`
   - **内嵌 `embed.FS` 极薄 Web UI**（`GET /`，纯离线零外部 CDN）：统计看板、会话与原声回听（HTTP Range 拖拽定位，自动识别浏览器 Ogg Opus 兼容性）、草稿审阅（批准/拒绝）、拖拽手动上传音频。

## 本地运行

```bash
cd apps/server
export HEARD_AUTH_TOKEN="replace-with-strong-secret"
go run ./cmd/heard --listen 127.0.0.1:8080 --data-dir ./data
```

也兼容 `heard serve [flags]` 启动方式，以及 `--help` / `-h`、`--version` / `-v` 参数（收到 `SIGINT` / `SIGTERM` 后优雅停机）：

```bash
go run ./cmd/heard --help
go run ./cmd/heard --version
go run ./cmd/heard serve --listen 127.0.0.1:8080 --data-dir ./data
```

启动后浏览器打开 `http://127.0.0.1:8080/`，在顶部输入 `HEARD_AUTH_TOKEN` 即可使用管理台；外部 AI 助手在 MCP 配置中指向 `http://127.0.0.1:8080/mcp`（附 `Authorization: Bearer <HEARD_AUTH_TOKEN>`）并加载 [packages/skill/SKILL.md](../../packages/skill/SKILL.md)。

## 交叉编译（CGO_ENABLED=0 静态单二进制）

```bash
make build              # 本机架构 -> bin/heard
make build-linux-amd64  # Linux x86_64 -> bin/heard-linux-amd64
make build-linux-arm64  # Linux ARM64 -> bin/heard-linux-arm64
make build-darwin-arm64 # macOS Apple Silicon -> bin/heard-darwin-arm64
make vet
make test
```

## 低配 VPS Docker 部署

`Dockerfile` 采用多阶段静态编译（运行时仅包含静态二进制 + `ffmpeg` + 非 root 用户 `heard`），`docker-compose.yml` 默认绑定 `127.0.0.1:8080`、限制内存 `512M` 并挂载 `./data:/data`：

```bash
cd apps/server
mkdir -p data && sudo chown -R 10001:10001 data
export HEARD_AUTH_TOKEN="replace-with-strong-secret"
docker compose up -d --build
```

建议在 VPS 上使用 Caddy / Nginx 反代到 `127.0.0.1:8080` 并启用 HTTPS（反代透传 `X-Forwarded-Proto: https` 后，原声播放 Cookie 会自动附带 `Secure` 标志）。需要开启云端转写/向量/纪要流水线时，取消 `docker-compose.yml` 中对应 `HEARD_ASR_*`、`HEARD_EMBEDDING_*`、`HEARD_LLM_*` 环境变量注释即可；如需开启 LLM 稀疏词级错字校对，追加 `HEARD_CORRECTION_ENABLED=true`（默认复用 `HEARD_LLM_*`，也可单独配置 `HEARD_LLM_CORRECT_BASE_URL` / `HEARD_LLM_CORRECT_API_KEY` / `HEARD_LLM_CORRECT_MODEL`）。

## 硬件拉取同步（Plaud / 安克）运维 API 与 Docker 指引

所有拉取同步运维接口均需携带 `Authorization: Bearer <HEARD_AUTH_TOKEN>`：

- `GET /api/v1/pullsync/status`：查看 `plaud` 与 `anker_lark` 的启用状态、独立轮询周期、当前游标、上次同步时间、脱敏报错、运行状态、Plaud 令牌安全摘要（不返回明文 token）以及 `lark-cli` 可执行性检查结果。
- `POST /api/v1/pullsync/{source}/sync`：手动触发 `plaud` 或 `anker_lark` 立即执行一次增量同步（复用每源互斥锁防止并发重入）。
- `POST /api/v1/pullsync/plaud/token`：导入 Plaud OAuth JSON 凭证（最大 64 KiB，严格字段校验），校验后以 `0600` 权限原子写入 `HEARD_PLAUD_TOKEN_FILE`（默认 `<data-dir>/plaud-tokens.json`），仅返回脱敏摘要。若导入的是 `npx @plaud-ai/cli@latest login` 生成的 `~/.plaud/tokens-identity.json`（文件内默认不含 `client_id`），请同时为服务端配置 `HEARD_PLAUD_CLIENT_ID`（取值见 `~/.plaud/oauth-client-cli.json`）或在提交的 JSON 中补上 `"client_id"` 字段，否则访问令牌过期后无法本地自动刷新：

```bash
# 在个人电脑完成一次 npx @plaud-ai/cli@latest login 后，通过 HTTP 导入令牌：
curl -fsS -X POST "http://127.0.0.1:8080/api/v1/pullsync/plaud/token" \
  -H "Authorization: Bearer ${HEARD_AUTH_TOKEN}" \
  -H "Content-Type: application/json" \
  --data-binary "@${HOME}/.plaud/tokens-identity.json"

# 查看同步状态 / 立即触发一次同步：
curl -fsS "http://127.0.0.1:8080/api/v1/pullsync/status" \
  -H "Authorization: Bearer ${HEARD_AUTH_TOKEN}"
curl -fsS -X POST "http://127.0.0.1:8080/api/v1/pullsync/plaud/sync" \
  -H "Authorization: Bearer ${HEARD_AUTH_TOKEN}"
```

### 安克录音豆（`anker_lark`）与 Docker 部署说明

`apps/server/Dockerfile` 镜像只包含静态编译的 `heard` 与 `ffmpeg`，**不内置 `lark-cli`**。开启 `HEARD_ANKER_LARK_ENABLED=true` 时，服务端启动会自动检查 `HEARD_ANKER_LARK_BIN` 是否存在且可执行（缺失时输出告警日志并在 `GET /api/v1/pullsync/status` 中标红，不影响其他能力）。在 Linux VPS 上使用安克同步有两条推荐路径：

1. **宿主机直跑 `heard`（最省心）**：在宿主机安装并登录 `lark-cli` 后直接通过 systemd 运行静态二进制 `heard`，无需处理容器二进制/glibc 兼容问题。
2. **Docker 挂载宿主机 `lark-cli` 与凭证目录**：
   - 在宿主机提前完成 `lark-cli` 登录授权，将凭证目录放在 Docker 构建上下文目录之外（例如 `/srv/heard-lark-home` 或直接挂载 `${HOME}/.lark-cli:/lark-home/.lark-cli`），切勿放到 `apps/server/` 目录内以免被 `docker build` 打包；确保凭证目录对容器 UID `10001` 可读（若需刷新凭证则可读写）。
   - 注意 Alpine 镜像基于 musl libc：宿主机挂载的 `lark-cli` 需为静态编译二进制或与容器环境兼容；若宿主机 `lark-cli` 依赖 glibc/Node 运行时，优先采用方案 1（宿主机直跑）或基于同底座镜像自行构建。
   - 取消 `docker-compose.yml` 中 `anker_lark` 相关 `volumes` 与 `environment` 注释并设置 `HOME=/lark-home`、`HEARD_ANKER_LARK_BIN=/usr/local/bin/lark-cli`。
