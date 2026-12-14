# apps/server（Go 统一处理服务端 & AI 接入层）

单体静态二进制 + 纯云端 API + 单文件 SQLite（WAL + FTS5 + 向量 BLOB），面向个人低配 VPS（1C1G / 2C2G）常驻部署。`heard` 是纯粹的服务端启停进程：AI 交互统一走 Streamable HTTP MCP（`POST /mcp`），人工运维与审阅统一走内置 Web 管理台（`GET /`）与 HTTP API。

## 核心能力

1. **统一收件箱与可插拔拉取底座 (`ingest` / `pullsync`)**：
   - `POST /api/v1/ingest/upload`（Bearer Token 鉴权 + SHA-256 幂等去重 + `ingest-meta.schema.json` 严格校验）
   - `inbox/` 目录监听：支持 `inbox/plaud/`、`inbox/anker/` 子目录自动标为 `offline_bean`，并优先从音频容器 `creation_time` 与文件名提取真实录制时间 `started_at`
   - 可插拔 `internal/pullsync` 调度与 `pull_sync_cursors` 游标底座（支持外部 ID + SHA-256 双重去重，各适配器拥有独立轮询周期与独立退避状态），已内置 **安克录音豆 `AnkerLarkAdapter`**（`HEARD_ANKER_LARK_ENABLED=true`，调用本地已授权 `lark-cli` + 纯 Go 流式下载与 RFC 3533 Ogg 完整性校验）与 **Plaud V2 纯 Go `PlaudAdapter`**（`HEARD_PLAUD_ENABLED=true`，支持 `get_changes` 游标、`501` 回退 `list_recordings` 与 `0600` 令牌安全托管）
2. **云端处理流水线、长录音切分与错字治理 (`pipeline` / `vad`)**：
   - **长单轨录音解耦与可插拔 VAD 切分**：针对 8~24 小时全天连续单轨录音，将原始录音档案（`raw_recordings`）与逻辑片段会话（`sessions`）解耦，由异步 `slice` 任务切分为独立片段。支持按需调用轻量本地 Silero VAD CLI（`--threads 1`，空闲零常驻内存）并在未配置时自动降级到 `ffmpeg` 带通滤波 + `silencedetect`；自动裁剪片段内部长静音并将转写时间戳精确映射回原录音真实壁钟时间，磁盘零音频副本复制。
   - **转写后文本锚点 + 时钟偏移（$\Delta t$）去重与无损折叠 (`dedup`)**：入库与切分阶段不再按壁钟重叠硬切或合并不同设备录音（同一次电脑内录的 `session_client_id` 多切片仍聚合为同一会话，追加新主切片时自动清理过期折叠标记）。待转写完成落库、删除双轨或调整会话类型时，在写事务内对 ±5 分钟宽窗口内的可信时间戳非噪声会话执行纯 Go 混合词元（CJK 2/3-gram 与英文词/词对）锚点投票与**时间单调、单次消费**的逐词元覆盖校验，同时强制双轨时间窗外独立对话保护与左右轨竞争归属（避免远端复述污染 `[我]` 声纹锚点）：被电脑双轨完整覆盖的外部会话无损标记 `duplicate_of_session_id` 默认折叠（保留原始逐字稿与音频，主会话或联合覆盖中的任意双轨删除/标为杂音时自动重算解绑，支持通过 `PATCH /api/v1/sessions/{id}` 传 `{"undeduplicate": true}` 永久取消折叠），含额外线下对话或双轨漏录内容的会话自动保留为独立会话。
   - **通用会话分类与短片段/噪声治理**：支持 `meeting`、`conversation`、`voice_note`、`media_or_noise` 四类会话；不超过 `pipeline.short_episode_max_duration`（默认 `60s`）的短片段走轻量化路径，媒体外放与环境杂音默认折叠（可按需展开）。
   - **双轨拆声道与个人热词表 ASR 引导**：`ffmpeg` 左右声道拆分（兼容 WAV 与双轨 Ogg Opus）；通过 MCP 工具（`manage_hotwords`）或 HTTP API（`GET|POST|DELETE /api/v1/hotwords`）维护人名/专有名词热词，自动透传 OpenAI `prompt` 与 Deepgram `keyterm`。
   - **可选 LLM 稀疏词级 Patch 错字校对**：开启 `HEARD_CORRECTION_ENABLED=true` 后，按窗口仅输出词级替换补丁并校验原句匹配，写入 `corrected_text`（永不修改原始 `text`），由 FTS5、切块与摘要消费。
   - **语义切块、统计摘要与自闭环跨场声纹识别 (`voiceprint`)**：语义切块与 Embedding、说话人统计（统一按规范本人 `speakers.is_self = 1` 归口，兼容单轨认出本人）、LLM 摘要与待审草稿生成；支持按需开启服务端自闭环跨场声纹识别（默认关闭 `voiceprint.enabled = false`，零额外依赖），通过同机短命轻量 ONNX Helper CLI 或回环 Sidecar 提取 L2 归一化声纹向量，结合 `verified = 1` 防污染多原型底库、`#46` 跨设备 `[我]` 冷启动、LLM 交叉印证与历史追认自动识别跨场说话人（详见 [docs/local-infer-architecture.md](../../docs/local-infer-architecture.md)）。
3. **存储与混合检索 (`db` / `search` / `service`)**：纯 Go SQLite（`modernc.org/sqlite`，零 CGO）+ FTS5 中文全文检索 + 进程内余弦语义检索 + 声纹向量库（`speaker_embeddings`）；支持单日时间轴查询、绝对壁钟时间戳（RFC 3339）、按 `kind` 筛选、噪声折叠、重复副本折叠，以及按 `speaker="我"` / `"[我]"` 统一命中双轨与单轨已确认本人。
4. **Streamable HTTP MCP 与极薄 Web 管理台 (`mcp` / `httpapi` / `web`)**：
   - **Streamable HTTP MCP**（`POST /mcp`，Bearer Token 鉴权）：保持 7 个核心工具，支持单日时间轴浏览（`date` / `timezone` / `order`）、`kind` 过滤、噪声折叠（`include_noise` / `hidden_noise_count`）、重复副本折叠（`include_duplicates` / `hidden_duplicate_count`，列表/检索/统计统一按去重后的不同隐藏会话数并在单次只读快照内计数）与绝对壁钟时间戳，契约见 [contracts/mcp-tools.md](../../contracts/mcp-tools.md)
   - **HTTP API**：`GET /healthz`、`POST /api/v1/ingest/upload`、`GET /api/v1/sessions` / `GET /api/v1/search` / `GET /api/v1/stats`（均支持 `include_noise` 与 `include_duplicates`）、`PATCH /api/v1/sessions/{session_id}`（支持 `undeduplicate: true` 取消折叠）、`PUT /api/v1/sessions/{session_id}/speakers/{speaker_label}`（支持选择已有 `speaker_id`、`mark_self: true`、`unbind: true` 或新建姓名并触发历史追认）、`GET /api/v1/speakers`、`PATCH /api/v1/speakers/{id}`、`POST /api/v1/speakers/{id}/merge`、`GET /api/v1/speakers/{id}/embeddings`、`DELETE /api/v1/voiceprint/embeddings/{id}`、`GET /api/v1/voiceprint/status`、`POST /api/v1/voiceprint/backfill`、`GET /api/v1/jobs/{job_id}`、`GET /api/v1/drafts`、`POST /api/v1/drafts/{draft_id}/approve|reject`、`POST /api/v1/drafts/batch-review`、`GET|POST|DELETE /api/v1/hotwords`、`GET /api/v1/pullsync/status`、`POST /api/v1/pullsync/{source}/sync`、`POST /api/v1/pullsync/plaud/token`
   - **内嵌 `embed.FS` 极薄 Web UI**（`GET /`，纯离线零外部 CDN）：统计看板（含按 `kind` 分布、单轨本人发言统计与折叠计数）、单日时间轴与类型/说话人自动补全筛选、噪声与重复副本折叠开关、主会话/折叠副本一键跳转与取消折叠、原声回听（HTTP Range 拖拽定位，自动识别浏览器 Ogg Opus 兼容性）、会话说话人来源与置信度徽章/快捷标为我/解绑、草稿审阅（含声纹分、LLM 冲突提示、代表片段试听与批量批准/拒绝）、说话人与声纹底库管理（改名、合并、撤销样本）、任务队列与声纹回填运维、拖拽手动上传音频。

## 统一配置文件 (`config.yaml`)

推荐使用静态只读 YAML 配置文件统一管理所有服务端选项（修改后重启生效），同时完全保留原有纯环境变量和命令行参数方式：

- **模板**：复制 [config.example.yaml](config.example.yaml) 到 `./data/config.yaml` 并收紧权限（`chmod 600 ./data/config.yaml`）。
- **加载顺序与探测**：
  - 显式传入 `--config <path>` 或设置 `HEARD_CONFIG=<path>`：文件必须存在且可读，否则启动直接报错。
  - 未显式指定时：自动探测 `<data-dir>/config.yaml`；文件不存在则静默跳过（100% 兼容纯环境变量部署），存在但格式错误或不可读则启动报错。
- **四层优先级（高 -> 低）**：`显式 CLI 参数` > `非空环境变量 (HEARD_*)` > `config.yaml` > `内置默认值（含容器 HEARD_DEFAULT_*）`。未传入的 CLI 默认参数（如 `--correction-enabled=false`）不会覆盖 `config.yaml` 中的配置。
- **严格校验与安全提醒**：解析启用 `KnownFields(true)`，任何拼写错误或未知字段都会立即阻断启动且不回显密钥值；在非 Windows 平台上，若 `config.yaml` 包含密钥字段且权限宽于 `0600`，启动日志会输出 `WARN` 提示执行 `chmod 600`。

## 长录音 VAD 切分与 Silero VAD CLI 契约

当收件箱收到超过 `vad.min_duration`（默认 `20m`）的单轨连续长录音（如 8~24 小时全天录音豆文件）时，服务端先将其落盘为 `raw_recordings` 并派发异步 `slice` 任务，按 `vad.min_gap`（默认 `3m`）与 `vad.max_episode_duration`（默认 `45m`）切出独立逻辑片段 `sessions`：

- **运行模式（`vad.mode` / `HEARD_VAD_MODE`）**：
  - `auto`（默认）：若配置了 `vad.silero_bin`（`HEARD_VAD_SILERO_BIN`），优先以短命子进程运行 Silero VAD；未配置或不可用时自动降级到内置 `ffmpeg` 带通滤波 + `silencedetect`（门限由 `vad.ffmpeg_noise_db` 控制，默认 `-35` dB）。
  - `silero`：强制使用 `silero_bin`，不回退。
  - `ffmpeg`：仅使用 `ffmpeg` 静音检测。
  - `disabled`：关闭自动切分，整段音频作为单个会话处理。
- **内部静音裁剪与零磁盘复制**：片段内部超过 `vad.trim_silence_gap`（默认 `20s`）的连续静音会在送云端 ASR 前裁剪，转写返回时间戳按映射表精确还原为原始长录音中的偏移与绝对壁钟时间；原始音频仅在归档目录保存一份，不因切分在磁盘生成重复音频副本。
- **短片段与噪声处理**：不超过 `pipeline.short_episode_max_duration`（默认 `60s`）的片段走轻量处理路径；媒体外放与环境噪声归类为 `media_or_noise` 并在默认检索/列表/统计中折叠。跨场说话人声纹识别由 `apps/server` 异步任务与同机轻量 ONNX Helper 自闭环完成（默认关闭）。

### Silero VAD CLI 外部二进制契约

服务端不常驻加载神经网络模型，而是按需拉起外部轻量原生 CLI（处理完立即退出，不占常驻内存），调用方式固定为：

```bash
<silero_bin> --input <audio_path> [--model <silero_model>] --threshold <silero_threshold> --threads 1
```

- `--model <silero_model>` 仅在配置了非空 `vad.silero_model`（`HEARD_VAD_SILERO_MODEL`）时追加。
- `--threshold` 传入 `vad.silero_threshold`（默认 `0.5`），固定 `--threads 1` 以适配 1C1G / 2C2G 低配 VPS。
- 进程须向标准输出（stdout）打印以下两种 JSON 结构之一（单位毫秒，非零退出码视为失败）：

```json
[{"start_ms": 1200, "end_ms": 8450}, {"start_ms": 14200, "end_ms": 31000}]
```

或包装对象形式：

```json
{"segments": [{"start_ms": 1200, "end_ms": 8450}, {"start_ms": 14200, "end_ms": 31000}]}
```

## 自闭环跨场声纹识别与轻量 ONNX Helper

Go 主进程保持 `CGO_ENABLED=0` 零 CGO，默认关闭声纹（`voiceprint.enabled: false`），不增加任何运行时依赖或常驻内存。开启后通过异步 `job_type = 'voiceprint'` 任务在主转写完成后执行，绝不阻塞或导致会话转写失败：

- **运行模式（`voiceprint.mode`）**：
  - `cli`：按需单线程拉起 [tools/onnx-helper](tools/onnx-helper/README.md)（`heard-onnx-helper embed --manifest ... --threads 1`），算完即退出、空闲零内存；同一工具也提供 `vad` 子命令兼容 `vad.silero_bin`。
  - `http`：连接同机回环 Sidecar（`heard-onnx-helper serve --model ... --port 8091`），通过 `POST /embed` 与 `GET /healthz` 通信，免去子进程冷启动。
- **阶段 0 真实样本离线标定**：启用生产阈值前，可使用 `tools/onnx-helper/calibrate.py` 对个人真实同设备 / 跨设备 / 陌生人音频对比多款 Apache-2.0 / MIT ONNX 声纹模型（`CAM++`、`ERes2NetV2`、`WeSpeaker`、`ReDimNet`、`TitaNet-Large`），输出余弦分布、EER 与推荐的 `high_threshold` / `low_threshold` / `margin`。
- **glibc Docker 变体（`Dockerfile.onnx`）**：默认 [Dockerfile](Dockerfile) 保持 `alpine:3.21` 极简镜像不变；需在容器内运行 ONNX Helper 时使用基于 `debian:bookworm-slim`（glibc）的 [Dockerfile.onnx](Dockerfile.onnx)（已内置 `ffmpeg` 与零 PyTorch 的 `heard-onnx-helper`，挂载 `.onnx` 权重目录并在 `config.yaml` 中启用 `voiceprint` 即可）：

```bash
docker build -f Dockerfile.onnx -t heard-server:onnx .
```

## 本地运行

### 方式一：使用 `config.yaml`（推荐）

```bash
cd apps/server
mkdir -p data
cp config.example.yaml data/config.yaml
chmod 600 data/config.yaml
# 编辑 data/config.yaml 填写 server.auth_token 及所需云端 API 配置
go run ./cmd/heard
```

也可以显式指定配置文件路径并用环境变量或 CLI 参数临时覆盖个别项：

```bash
go run ./cmd/heard --config /etc/heard/config.yaml --listen 127.0.0.1:9090
```

### 方式二：纯环境变量 + CLI 参数（完全兼容）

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

`Dockerfile` 采用多阶段静态编译（运行时仅包含静态二进制 + `ffmpeg` + 非 root 用户 `heard`），并通过位于 `config.yaml` 之下的 `HEARD_DEFAULT_LISTEN_ADDR=0.0.0.0:8080` 与 `HEARD_DEFAULT_DATA_DIR=/data` 提供容器默认配置（不会覆盖挂载进 `/data/config.yaml` 的配置）。`docker-compose.yml` 默认绑定宿主机 `127.0.0.1:8080`、限制内存 `512M` 并挂载 `./data:/data`：

```bash
cd apps/server
mkdir -p data
cp config.example.yaml data/config.yaml
# 编辑 data/config.yaml：将 server.listen_addr 设为 "0.0.0.0:8080"（或删除该行以沿用容器默认值），
# 将 server.data_dir 设为 "/data"（或删除该行以沿用容器默认值），并填写 server.auth_token
chmod 600 data/config.yaml
sudo chown -R 10001:10001 data
docker compose up -d --build
```

也支持沿用纯环境变量方式启动（无需放 `config.yaml`，或者仅用环境变量临时覆盖 `config.yaml` 中的部分字段；首次运行请先确保 `./data` 对容器 UID `10001` 可写）：

```bash
mkdir -p data && sudo chown -R 10001:10001 data
export HEARD_AUTH_TOKEN="replace-with-strong-secret"
docker compose up -d --build
```

建议在 VPS 上使用 Caddy / Nginx 反代到 `127.0.0.1:8080` 并启用 HTTPS（反代透传 `X-Forwarded-Proto: https` 后，原声播放 Cookie 会自动附带 `Secure` 标志）。需要开启云端转写/向量/纪要、LLM 错字校对或 Plaud / 安克同步时，可直接在 `data/config.yaml` 中配置，或取消 `docker-compose.yml` 中对应 `HEARD_*` 环境变量注释。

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
