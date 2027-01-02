# 使用与部署操作指南

本文面向部署与日常使用 `apps/server` 的操作者，按具体任务提供可直接执行的步骤。全量配置项与 HTTP/MCP 接口细节见 [配置与接口参考](configuration.md)，架构原理见 [组件架构文档](architecture.md)。

---

## 1. 本地运行与首次初始化

### 使用 `config.yaml` 启动（推荐）

需要本机已安装 Go `1.27.3+`；如需处理外部 `.wav` 入库自动转 Ogg Opus、电脑双轨拆声道、长录音单区间截取、非 WAV 容器探测或 `ffmpeg` 静音切分回退，需安装 `ffmpeg` 与 `ffprobe`。

```bash
cd apps/server
mkdir -p data
cp config.example.yaml data/config.yaml
chmod 600 data/config.yaml
```

编辑 `data/config.yaml`，至少修改 `server.auth_token`，然后启动服务：

```bash
go run ./cmd/heard
```

启动后，`heard` 会自动探测 `<data-dir>/config.yaml` 并初始化 `data/heard.db`、`data/archive/` 与 `data/inbox/`。

验证服务已就绪：

```bash
curl -fsS http://127.0.0.1:4327/healthz
# 预期输出：{"status":"ok"}
```

### 使用纯环境变量或 CLI 参数启动

如果不放 `config.yaml`，可直接通过环境变量与 CLI 参数启动（也兼容 `heard serve [flags]`）：

```bash
cd apps/server
export HEARD_AUTH_TOKEN="replace-with-strong-secret"
go run ./cmd/heard serve --listen 127.0.0.1:4327 --data-dir ./data
```

显式指定外部配置文件并临时覆盖个别参数：

```bash
go run ./cmd/heard --config /etc/heard/config.yaml --listen 127.0.0.1:9090
```

查看帮助与版本：

```bash
go run ./cmd/heard --help
go run ./cmd/heard --version
```

收到 `SIGINT`（Ctrl+C）或 `SIGTERM` 时，服务会停止接收新请求、等待进行中的 HTTP 请求排空，并释放当前未完成的后台任务租约后退出。

---

## 2. 在低配 VPS 上通过 Docker 部署

`apps/server` 提供**统一的多架构 Debian 镜像**（由 `.github/workflows/server-release.yml` 自动构建并推送到 GHCR `ghcr.io/tiaot33/heard-server:latest`，支持 `linux/amd64` 与 `linux/arm64`；历史 `:onnx` 标签保留为指向同一镜像的过渡别名）。镜像基于 `debian:bookworm-slim`，以非 root 用户 `heard`（UID/GID `10001`）运行，已内置静态 `heard`、`ffmpeg`、零 PyTorch `/usr/local/bin/heard-onnx-helper` 与经 SHA256 校验的 `/models/silero_vad.onnx`（MIT）和 `/models/cnceleb_resnet34_LM.onnx`（Apache-2.0，默认 `wespeaker-cnceleb-resnet34-lm-v1`），并预设 `GOMEMLIMIT=400MiB`、`HEARD_DEFAULT_LISTEN_ADDR=0.0.0.0:4327` 与 `HEARD_DEFAULT_DATA_DIR=/data`。

### 开箱即用部署（内置本地 Silero VAD + 跨场声纹）

适合 1C1G / 2C2G VPS 及家用服务器常驻部署：

```bash
cd apps/server
mkdir -p data
cp config.example.yaml data/config.yaml
# 编辑 data/config.yaml：
# 1. 设置 server.auth_token
# 2. 将 server.listen_addr 改为 "0.0.0.0:4327"、server.data_dir 改为 "/data"（或删除这两行沿用容器默认值）
chmod 600 data/config.yaml
sudo chown -R 10001:10001 data

# 推荐：直接拉取 GHCR 预构建镜像
docker compose pull && docker compose up -d
# 或本地从源码构建：
# docker compose up -d --build
```

`docker-compose.yml` 默认拉取 `ghcr.io/tiaot33/heard-server:latest`，将容器 `4327` 端口映射到宿主机 `127.0.0.1:4327`，内存上限设为 `512m`。启动后会自动探测内置 `/usr/local/bin/heard-onnx-helper` 与 `/models/*.onnx`，**零配置即开启本地 Silero VAD 与跨场声纹**（多核宿主机可在 `config.yaml` 中设 `onnx.threads: 2` 或环境变量 `HEARD_ONNX_THREADS=2`；如需替换为自定义模型，只需挂载 `-v ./models:/models:ro`）。验证健康状态：

```bash
curl -fsS http://127.0.0.1:4327/healthz
```

### 配置 HTTPS 反向代理（推荐）

不要把 `4327` 端口直接裸露到公网。建议在宿主机用 Caddy 或 Nginx 反代到 `127.0.0.1:4327`：

- 反代须向后端透传 `X-Forwarded-Proto: https`（仅来自回环或私网反代地址的请求会被信任）；
- 服务端识别为 HTTPS 后，Web 管理台原声播放使用的 `heard_audio_session` Cookie 会自动加上 `Secure` 标志；
- 如果反代上传大音频文件，需调大反代请求体限制（与 `server.max_upload_bytes` 一致，默认 `512 MiB`）并关闭缓冲超时，避免流式上传与 `/mcp` 长连接被截断。

---

## 3. 接入各类音频来源

所有音频最终走同一套归档与幂等去重逻辑（基于原件音频 SHA-256 幂等去重，重复提交返回 `200 OK` 且 `deduplicated: true`，不会重复扣云端转写费；外部导入的 `.wav` 会在归档前自动转码为紧凑 Ogg Opus 落盘，并通过独立的 `archive_sha256` 校验磁盘完整性）。

### 3.1 电脑双轨采集器（`apps/recorder` / `apps/desktop`）

在电脑端配置中将服务端根地址（`server_url`）设为 `https://<你的域名>`（或本机 `http://127.0.0.1:4327`，采集端会自动拼接 `/api/v1/ingest/upload`、`/healthz` 等路径），鉴权令牌填写 `server.auth_token`。

也可以用 `curl` 手动模拟一次上传（`meta` 字段需满足 [contracts/ingest-meta.schema.json](../../../contracts/ingest-meta.schema.json)）：

```bash
FILE="/path/to/meeting.wav"
SHA=$(shasum -a 256 "$FILE" | awk '{print $1}')
META=$(cat <<EOF
{
  "schema_version": "1.0",
  "source_type": "manual_import",
  "channel_layout": "mono_mixed",
  "started_at": "2026-12-15T09:00:00Z",
  "sha256": "${SHA}",
  "title_hint": "项目沟通"
}
EOF
)

curl -fsS -X POST "http://127.0.0.1:4327/api/v1/ingest/upload" \
  -H "Authorization: Bearer ${HEARD_AUTH_TOKEN}" \
  -F "meta=${META}" \
  -F "audio=@${FILE}"
```

### 3.2 同步目录监听（`inbox/`）

把音频文件（支持 `.wav` / `.opus` / `.ogg` / `.m4a` / `.mp3` / `.flac`）同步或拖入 `inbox.dir`（默认 `<data-dir>/inbox`），服务会按以下规则自动入库：

| 放入目录 | 自动 `source_type` | 自动 `device_name` |
|---|---|---|
| `<inbox>/` | `manual_import` | 空 |
| `<inbox>/plaud/` | `offline_bean` | `plaud` |
| `<inbox>/anker/` | `offline_bean` | `anker_work` |

- **录制时间提取顺序**：优先读取音频容器元数据 `creation_time`（通过 `ffprobe`）→ 其次解析文件名中的时间戳（支持 `YYYY-MM-DD_HH-MM-SS`、`YYYYMMDD_HHMMSS`、`YYYYMMDDHHMMSS` 等格式）→ 最后按文件修改时间反推开始时间。
- **可选元数据伴生文件**：在同一目录放置 `<音频名>.meta.json` 或 `<去扩展名>.meta.json`，可直接提供完整 `ingest-meta` 字段。
- **处理结果目录**：等待文件大小与修改时间在连续两次轮询间稳定后才认领入库；入库成功后原文件移至 `<inbox>/.processed/`，校验失败的非法文件移至 `<inbox>/.failed/`。

### 3.3 Web 管理台全局上传抽屉

打开 `http://127.0.0.1:4327/` 并完成令牌登录后，可在任意页面点击左下角（或移动端顶栏 / 侧栏收起时的顶栏）的 **上传** 按钮唤起非阻塞式批量上传抽屉（亦可直达 `#/upload`）。支持一次拖入或多个选择 WAV / M4A / MP3 / OPUS / OGG / FLAC 文件，浏览器内分块计算 SHA-256 幂等校验和并调用 `POST /api/v1/ingest/upload`，可批量设置来源类型、声道布局、统一标签与逐文件会话标题；入队后可直接点击 **直达会话** 或 **查看队列**。

### 3.4 安克录音豆（`anker_lark` 飞书妙记自动拉取）

安克录音豆通过本机已授权的 `lark-cli` 增量拉取飞书妙记音频。

**前置条件**：先在宿主机完成 `lark-cli` 安装与账号登录，并确认能查询自己的妙记列表。

在 `config.yaml` 中启用：

```yaml
pullsync:
  anker_lark:
    enabled: true
    bin: "lark-cli"        # 或绝对路径 /usr/local/bin/lark-cli
    profile: ""            # 使用多 profile 时填写
    owner_ids: "me"
    filter_mode: "anker"   # anker | audio_only | all
    poll_interval: "5m"
```

**Docker 部署注意事项**：

- 官方镜像**不内置 `lark-cli`**。若宿主机 `lark-cli` 依赖特定运行时环境，**优先采用宿主机直跑 `heard` 静态二进制**（如通过 systemd 管理），避免容器兼容问题。
- 若宿主机 `lark-cli` 为静态编译或与容器兼容，可将二进制与凭证目录挂载进容器（凭证目录必须放在 `apps/server/` 构建上下文之外，且对 UID `10001` 可读/可写）：
  - 挂载 `/usr/local/bin/lark-cli:/usr/local/bin/lark-cli:ro` 与 `/srv/heard-lark-home:/lark-home`；
  - 设置环境变量 `HOME=/lark-home` 与 `HEARD_ANKER_LARK_BIN=/usr/local/bin/lark-cli`。

### 3.5 Plaud V2 自动拉取

1. 在 `config.yaml` 中启用 Plaud 同步并重启服务：

```yaml
pullsync:
  plaud:
    enabled: true
    client_id: "" # 若导入的 tokens-identity.json 不含 client_id，请填入 ~/.plaud/oauth-client-cli.json 中的 client_id
    poll_interval: "5m"
```

2. 在个人电脑上完成一次登录授权：

```bash
npx @plaud-ai/cli@latest login
```

3. 通过 HTTP 接口或 Web 管理台的 **任务与同步 → 导入 Plaud OAuth Token** 将凭证导入服务端（服务端校验后以 `0600` 权限原子写入 `pullsync.plaud.token_file`，默认 `<data-dir>/plaud-tokens.json`）：

```bash
curl -fsS -X POST "http://127.0.0.1:4327/api/v1/pullsync/plaud/token" \
  -H "Authorization: Bearer ${HEARD_AUTH_TOKEN}" \
  -H "Content-Type: application/json" \
  --data-binary "@${HOME}/.plaud/tokens-identity.json"
```

4. 检查状态并手动触发一次同步：

```bash
curl -fsS "http://127.0.0.1:4327/api/v1/pullsync/status" \
  -H "Authorization: Bearer ${HEARD_AUTH_TOKEN}"

curl -fsS -X POST "http://127.0.0.1:4327/api/v1/pullsync/plaud/sync" \
  -H "Authorization: Bearer ${HEARD_AUTH_TOKEN}"
```

> **提示**：如未在提交的 JSON 中包含 `client_id` 且未配置 `pullsync.plaud.client_id`，访问令牌过期后将无法在服务端自动刷新。

---

## 4. 配置转写、向量、摘要与错字校对

### 4.1 接入云端 ASR（OpenAI 兼容或 Deepgram）

`asr.provider` 默认为 `disabled`（仅入库归档和长录音 VAD 切分，不执行转写）。启用云端转写需配置 `base_url`、`api_key`、`model` 三项：

**OpenAI 兼容接口（`openai_compat`）**：

```yaml
asr:
  provider: "openai_compat"
  base_url: "https://api.openai.com/v1"
  api_key: "sk-..."
  model: "gpt-4o-transcribe-diarize" # 或 whisper-1 等兼容模型
  language: "zh"
```

**Deepgram（`deepgram`）**：

```yaml
asr:
  provider: "deepgram"
  base_url: "https://api.deepgram.com"
  api_key: "dg-..."
  model: "nova-3" # nova-3 / flux 透传 keyterm，nova-2 等透传 keywords
  language: "zh"
```

### 4.2 接入可选本地推理节点（`apps/local-infer`）

若希望省去云端转写费用或让敏感音频不出私网，可以在自有 Apple Silicon Mac 或 GPU 机器上运行 `apps/local-infer`（默认监听 `:8090`），然后让 **`apps/server` 主动向 `apps/local-infer` 发起标准 OpenAI 兼容 HTTP 请求**（零代码改动）：

```yaml
asr:
  provider: "openai_compat"
  base_url: "http://127.0.0.1:8090/v1" # 跨机部署填 Tailscale/WireGuard 内网地址，如 http://100.x.y.z:8090/v1
  api_key: "replace-with-local-infer-secret"
  # 重要：model 名称必须包含 "diarize" 以触发 diarized_json 说话人分离，
  # 且不要以 "gpt-4o-transcribe-diarize" 开头，否则 apps/server 会抑制热词 prompt 透传
  model: "local-asr-diarize"
  language: "zh"
```

> **架构提醒**：`apps/local-infer` 只负责本地 ASR 与场内说话人分离（吐 `spk_0 / spk_1`），不连接 `apps/server` 的数据库，也不负责跨场声纹认人。

### 4.3 开启语义向量、AI 摘要与稀疏错字校对

云端 LLM、校对与语义向量统一基于官方 Go SDK 实现，支持两种提供商（`provider`）：
- **`openai_compat`（默认）**：基于官方 `github.com/openai/openai-go/v3`，兼容 OpenAI、OpenRouter、LiteLLM 及内网明文 HTTP 网关。
- **`gemini`**：基于官方 `google.golang.org/genai`（AI Studio `BackendGeminiAPI`），`base_url` 可留空直连官方端点（也可填自定义反代地址），原生支持 `audio/ogg` inline bytes、`ResponseJsonSchema` 与分模态精准计费（音频 Token / 文本 Token / 思考 Token / 缓存 Token）。

**OpenAI 兼容（默认）示例**：

```yaml
embedding:
  base_url: "https://api.openai.com/v1"
  api_key: "sk-..."
  model: "text-embedding-3-small"

llm:
  provider: "openai_compat"
  base_url: "https://api.openai.com/v1"
  api_key: "sk-..."
  model: "gpt-4o-mini"

correction:
  enabled: true
  # 留空默认复用 llm.*；跨提供商或跨源 base_url 必须显式填写 api_key
  base_url: ""
  api_key: ""
  model: ""
  max_window_tokens: 32000
```

**Gemini（AI Studio 原生）示例**（亦可在 Web 管理台「方案配置」页直接选择 `Gemini（AI Studio 原生）` 并热切换）：

```yaml
llm:
  provider: "gemini"
  # base_url 留空直连 https://generativelanguage.googleapis.com；也可填自建反代地址
  api_key: "AIza..."
  model: "gemini-2.5-flash"

# 仅填 model 时同 provider 自动继承 llm.provider 与 llm.api_key
embedding:
  model: "gemini-embedding-001"

correction:
  enabled: true
  audio_grounded: true
  audio_mode: "auto" # 或 manual（按需在详情页点击音频精校）
```

- 配置 `llm` 后自动启用错字校对并复用同提供商 `llm` 凭据（仅显式设 `correction.enabled: false` 时关闭）；**跨提供商严格隔离**：若 `llm.provider` 与 `correction.provider`（或 `embedding.provider`）不同，绝不跨厂商继承旧的 `base_url`、`api_key` 或 `model`。
  - **纯文本稀疏校对**（未开启 `audio_grounded` 或 `audio_mode: "manual"` 的自动流水线）保留原有克制护栏，仅写入 `corrected_text` 字段，**不拆分句子、不改说话人、不改动不可变原始底稿**；
  - **音频多模态精校**（开启 `correction.audio_grounded: true`，基于官方 `openai-go/v3` 与 `google.golang.org/genai` 双 SDK 共享时间锚点驱动的 `ops` 协议）可结合原声执行整句重写（`rewrite`）、多人粘连拆句（`split`）、说话人纠偏与短幻觉清理（`drop`），同时严守物理声道边界（双轨左轨 `[我]` 禁止改人/拆句，右轨与单轨禁止改派给字面 `[我]`）；结构变化后自动触发并发安全的声纹清理与重提；
  - 原始 ASR 逐字稿在转写定稿后写入不可变 `raw_transcript_segments` 表（历史会话首次编辑或精校前惰性快照），重跑音频精校与一键还原均以该原始底稿为唯一基线，单个窗口调用失败会降级跳过，不阻断整条会话完成。
- 配置 `embedding.model` 且同 provider 留空 `embedding.base_url`/`api_key` 时，自动继承 `llm.base_url` 与同源 `llm.api_key`。
- 不超过 `pipeline.short_episode_max_duration`（默认 `60s`）的短片段走轻量化摘要路径，不调用 LLM（设为 `"0s"` 可关闭该优化）。
- **OpenAI 推理模型（如 `gpt-6.1-terra`、`gpt-6.x`、`gpt-5.x`、`o1`/`o3`/`o4`）兼容配置示例**：默认识别推理模型或非 `none` `reasoning_effort` 时自动省略 `temperature`（避免 HTTP 400），并可按需设置 `reasoning_effort`、`max_completion_tokens` 与更长的 `timeout`；`correction` 可按需单独降档推理强度以降低延迟与成本：

```yaml
llm:
  base_url: "https://api.openai.com/v1"
  api_key: "sk-..."
  model: "gpt-6.1-terra"
  reasoning_effort: "medium"     # none | minimal | low | medium | high | xhigh | max
  max_completion_tokens: 8192
  timeout: "5m"

correction:
  enabled: true
  # 继承 llm 的 base_url / api_key / model / timeout，仅降低推理强度加速错字校对
  reasoning_effort: "low"
```

---

## 5. 开启、标定与回填跨场声纹识别

跨场声纹识别默认处于 `voiceprint.mode: "auto"`：只要配置了 `voiceprint.endpoint`，或在默认路径（`/opt/heard-onnx-helper` / `PATH` + `/models` 或 `<data-dir>/models`）探测到 `heard-onnx-helper` 与声纹 `.onnx` 模型（如 Apache-2.0 `WeSpeaker`），服务端即自动开启（无需手写 `voiceprint.model_id`）；两者均不存在时静默跳过。上线前仍建议用个人真实录音跑一次阶段 0 标定。

### 5.1 阶段 0：用真实样本离线标定阈值

准备若干段自己与常见对话人的真实音频（覆盖电脑双轨与录音豆跨设备样本），编写数据集文件 `calibration_samples.json`：

```json
[
  {"id": "me_mac_1", "speaker": "me", "device": "desktop_macos", "audio_path": "/data/samples/me_mac_1.wav"},
  {"id": "me_bean_1", "speaker": "me", "device": "offline_bean", "audio_path": "/data/samples/me_bean_1.wav"},
  {"id": "bob_1", "speaker": "bob", "device": "desktop_macos", "audio_path": "/data/samples/bob_1.wav"}
]
```

运行标定脚本（单核模式贴近低配 VPS）：

```bash
cd apps/server/tools/onnx-helper
uv sync
uv run python calibrate.py \
  --dataset ./calibration_samples.json \
  --model CAM++=/models/campplus.onnx \
  --vad-model /models/silero_vad.onnx \
  --threads 1
```

观察输出的 `same_device`、`cross_device`、`imposter` 分数分布、`eer_cross_device` 与 `recommended`（含 `T_high`、`T_low`、`margin`），将推荐阈值填入 `config.yaml`。

### 5.2 在 `config.yaml` 中微调或显式指定声纹路径

**方式 A：约定路径自动探测 / `cli` 短命子进程模式（推荐 1C1G/2C2G VPS）**

若使用官方统一 Docker 镜像（已内置 `/usr/local/bin/heard-onnx-helper` 及 `/models/silero_vad.onnx`、`/models/cnceleb_resnet34_LM.onnx`），或宿主机将 `heard-onnx-helper` 与模型放在约定路径，**零配置即自动启用**。如需自定义路径、线程数或阈值，配置统一的 `onnx:` 与 `voiceprint:` 段：

```yaml
onnx:
  bin: "/usr/local/bin/heard-onnx-helper"
  vad_model: "/models/silero_vad.onnx"      # Silero VAD 与声纹净化共用
  speaker_model: "/models/cnceleb_resnet34_LM.onnx"
  threads: 1                                # 默认 1；多核宿主机可调为 2（或用 HEARD_ONNX_THREADS=2）

voiceprint:
  mode: "auto"                              # auto | cli | http | disabled
  high_threshold: 0.72
  low_threshold: 0.55
  margin: 0.08
```

**方式 B：本地回环 Sidecar 模式（`http`，免去子进程冷启动）**

先启动回环 Sidecar：

```bash
heard-onnx-helper serve \
  --model /models/cnceleb_resnet34_LM.onnx \
  --model-id wespeaker-cnceleb-resnet34-lm-v1 \
  --vad-model /models/silero_vad.onnx \
  --host 127.0.0.1 \
  --port 8091 \
  --threads 1
```

在 `config.yaml` 中配置：

```yaml
voiceprint:
  mode: "http"
  endpoint: "http://127.0.0.1:8091"
  model_id: "wespeaker-cnceleb-resnet34-lm-v1"
  high_threshold: 0.72
  low_threshold: 0.55
  margin: 0.08
```

### 5.3 检查状态与回填历史会话

重启 `apps/server` 后检查声纹引擎健康度：

```bash
curl -fsS "http://127.0.0.1:4327/api/v1/voiceprint/status" \
  -H "Authorization: Bearer ${HEARD_AUTH_TOKEN}"
```

为历史已完成会话补充提取声纹（或在更换 `model_id` 后全量重算）：

```bash
# 仅回填当前 model_id 下尚未提取声纹的历史会话
curl -fsS -X POST "http://127.0.0.1:4327/api/v1/voiceprint/backfill" \
  -H "Authorization: Bearer ${HEARD_AUTH_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{}'

# 强制重算全部历史已完成非杂音会话
curl -fsS -X POST "http://127.0.0.1:4327/api/v1/voiceprint/backfill" \
  -H "Authorization: Bearer ${HEARD_AUTH_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{"force": true}'
```

```bash
# 查看跨场重复出现但尚未命名的声音聚类（含跨场 LLM 语义名字推荐）
curl -fsS "http://127.0.0.1:4327/api/v1/voiceprint/clusters" \
  -H "Authorization: Bearer ${HEARD_AUTH_TOKEN}"
```

以上操作也可以在 Web 管理台的 **任务与同步 → 声纹引擎状态与维护** 与 **说话人与声纹 → 待认领的未命名声音** 中直接点击触发。

---

## 6. 接入外部 AI 客户端（MCP + `SKILL.md`）

1. 在支持 Streamable HTTP MCP 的 AI 客户端（如 Claude、Cursor、Codex、Antigravity 或自建 Agent）中添加远程 MCP 服务：
   - **URL**：`http://127.0.0.1:4327/mcp`（公网部署请使用 `https://<你的域名>/mcp`）
   - **Header**：`Authorization: Bearer <你的 server.auth_token>`
2. 将仓库中的 [packages/skill/SKILL.md](../../../packages/skill/SKILL.md) 加载到你的 AI 客户端，使 Agent 遵循“先看时间轴/统计/概览、再分页拉逐字稿、不篡改原始逐字稿、高频专有名词错字主动维护热词表”的规范。

---

## 7. Web 管理台日常操作

浏览器打开 `http://127.0.0.1:4327/`，未登录时进入独立隔离的认证页（不加载任何导航与数据）；输入 `server.auth_token` 点击 **验证并进入控制台**（默认按「记住本机」勾选状态写入 `localStorage` 或仅当前标签页 `sessionStorage`，Token 永不出现在 URL 中）。登录后采用单侧栏桌面工作台（支持 `⌘K` 全局快速跳转）与响应式移动端界面，核心模块全部支持跨模块直达与下钻：

- **记忆（`#/sessions`）**：
  - 按日期（全部 / 今天 / 昨天 / 指定日期）、统计下钻时间窗（`from` / `to` / `granularity`）或关键词全文/语义检索浏览历史会话，支持在列表与搜索模式下统一按 `kind`、来源类型、来源应用（含 `未标注应用`）、参与说话人、标签筛选，并以清晰胶囊展示当前筛选态与一键清除；
  - 勾选 **显示媒体/杂音**、**显示重复副本** 或 **显示我未参与** 可展开默认折叠的会话，并在详情页一键跳转主会话或点击 **取消折叠**（永久标记 `dedup_dismissed`）；不仅支持「双轨主会话折叠外部单轨」，也支持两个非双轨外部源（如 Plaud + 安克录音豆）自动择优折叠；
  - 若双轨会议检测到较明显的外放回声串轨，服务端会在入库前自动去除左轨回声台词（不改动原始归档音频），并在会话详情页显示温和提醒建议佩戴耳机；
  - 顶部双轨波形播放器支持关键点锚定、逐字稿时间戳双向联动与 HTTP `Range` 拖拽（音频已瘦身清理时保留完整逐字稿与摘要）；存在待审草稿时点击顶栏 **待审草稿 N** 徽章直达 `#/drafts?session_id=...` 并自动聚焦对应草稿；
  - **精校审阅、人工兜底与一键还原**：
    - 侧栏处理卡片按 `refinement_summary` 展示本次精校变动概览（重写 / 拆分 / 改说话人 / 清理数量），详情页右上角 **更多操作** 菜单提供 **重跑音频精校**、**重跑 AI 摘要** 与带二次确认的 **还原原始转写**（调用 `POST /api/v1/sessions/{id}/transcript/restore-raw` 原子恢复原始 ASR 稿、统计、检索索引与原声跳转点）；
    - 逐字稿行按类型显示 **已校对**、**精校拆分**、**已改说话人** 徽章，点击徽章或 **显示全部精校对比** 可展开对比：整句重写展示行内字级 diff，拆分子句基于去重 `raw_sources` 展示「来源原始整句」，改人行标出原说话人标签；
    - 点击单句 **纠错** 可直接改字、切换说话人（支持选择本场已有说话人或「新建说话人」由服务端自动分配规范 `spk_N`，双轨左轨 `[我]` 自动锁定禁改人/禁拆句，右轨与单轨隐藏 `[我]`），或将光标定位到句子中间点击 **在光标处拆分** 进入两段确认态（优先基于 `words_json` 词级对齐切分时间戳，历史已改字句子按有效字数比例切分）；超长分页截断片段自动禁用内联编辑与拆句以防丢稿；
    - 当会话存在手动改字、改人或拆句（`has_manual_edits = true`）时，点击 **重跑音频精校** 会弹出覆盖二次确认（以原始底稿重新生成，不做三路合并）。
  - 点击会话中的说话人面板可直接绑定已有说话人、标为「我」、新建姓名或解绑，同时展示来源徽章与置信度。
- **简报与统计（`#/digests`、`#/stats`）**：
  - **记忆简报**：按日/按周查看头条导语、跨场主线专栏、语音闪念与待跟进承诺（支持本地勾选进度与一键复制/导出 Markdown）；点击引用胶囊直达原音会话详情，点击参与人直达 `#/sessions?speaker=...` 筛选；
  - **统计看板**：按近 24 小时 / 近 7 天 / 近 30 天滚动窗口查看总时长趋势、会话数、本人发言占比、来源类型/来源应用（含 `未标注应用`）/片段类型分布与高频标签；点击任意柱条、维度行、片段类型卡或标签均携带时间区间参数下钻至 `#/sessions`。
- **人物与声纹（`#/speakers`）**：
  - 统一工作台切换 **已建档人物** 与 **未归属簇**；未归属声纹簇支持「换一段听」轮换试听代表片段与一键沿用 LLM 语义推荐并触发历史追认草稿；
  - 已建档人物支持查看备注、修改姓名、合并重复人物、展开试听/撤销单个已确认声纹样本（撤销后写入 `voiceprint_revocations` 防回流），点击 **查看 N 场会话** 直达 `#/sessions?speaker=...` 筛选态。
- **草稿审阅（`#/drafts`）**：集中审批由 LLM、声纹引擎或外部 AI 通过 `propose_edit` 提交的标题/摘要/说话人改名草稿；支持结构化 diff 检视、试听声纹代表片段、LLM 冲突告警、按姓名分组一键勾选与批量批准/拒绝，并支持从会话详情跳转定位特定会话草稿。
- **系统设置与运维工作区（`#/settings`、`#/usage`、`#/ops/*`、`#/hotwords`）**：
  - **方案配置（`#/settings`）**：按「转写引擎 → 基础 LLM → 校对增强」三步热切换配置，支持字段级来源标注（`默认` / `配置文件` / `Web 已保存` / `环境变量锁定`）、密钥永不明文回显与离开未保存保护；
  - **费用与用量（`#/usage`）**：查看云端费用趋势、Token 消耗、本地免费卸载时长、每日预算软上限与熔断恢复、已配置模型单价同步，以及可直达关联会话的调用明细账单；
  - **运维中心（`#/ops/queue`、`#/ops/storage`、`#/ops/engines`、`#/ops/sync`）**：拆分四个子页承接处理队列与 `.failed` 失败文件闭环（报错详情 / 重试入队 / 删除）及关联会话直达、存储瘦身与 SQLite 热备份、本地推理与声纹引擎维护、Plaud / 安克同步管理；
  - **热词表（`#/hotwords`）**：批量增删专有名词与常见误识别变体映射，支持即时检索与撤销删除，后续转写与校对自动生效。
- **全局上传抽屉（任意路由 / `#/upload`）**：在任意页面点击 **上传** 即可非阻塞批量上传音频，完成后直达对应会话或处理队列。

---

## 8. 常见排障

| 现象 | 排查与处理 |
|---|---|
| 启动报错 `unknown configuration field` | `config.yaml` 启用严格字段校验，检查报错行号是否存在拼写错误或多余键名。 |
| 启动日志出现 `config file contains secrets with overly permissive permissions` | 在 Linux/macOS 上执行 `chmod 600 <config.yaml路径>`；若通过环境变量注入密钥且 YAML 不含密钥字段，则不会触发该告警。 |
| 长录音没有自动按静音切分 | 确认音频为单轨/非 `dual_me_remote`、未携带 `session_client_id`、`source_type` 属于 `offline_bean`/`phone_memo`/`manual_import`、时长 `>= vad.min_duration`（默认 `20m`），且 `vad.mode != "disabled"`。 |
| `vad.mode: "silero"` 报错或 `auto` 回退到 `ffmpeg` | 检查 `onnx.bin`（或默认路径 `/usr/local/bin/heard-onnx-helper`）是否可执行；测试单独执行 `<onnx.bin> --input <音频> --threshold 0.5 --threads 1` 是否输出合法 JSON。 |
| `anker_lark` 状态显示二进制不可用 | 确认宿主机已安装 `lark-cli` 且 `pullsync.anker_lark.bin` 指向可执行文件；容器内若未挂载兼容二进制，请改为宿主机直跑 `heard`。 |
| Plaud 令牌过期无法自动刷新 | 检查 `GET /api/v1/pullsync/status` 中 `token.has_refresh_token` 与 `token.has_client_id`；若缺少 `client_id`，在 `config.yaml` 填写 `pullsync.plaud.client_id`（取自 `~/.plaud/oauth-client-cli.json`）后重启。 |
| Web 管理台无法播放 Ogg Opus 音频 | 部分旧版 Safari 对 Ogg Opus 原生解码支持受限，请改用 Chrome / Firefox / Edge 或新版 Safari 播放；也可通过 `GET /api/v1/sessions/{id}/audio` 下载原件。 |
| 编辑会话 `kind`、`summary` 或 `key_conclusions` 返回 `409 Conflict` | 该会话仍有处于 `queued` 或 `processing` 的非声纹处理任务，等待任务完成后再编辑。 |
| 后台任务长期失败 | 在 Web 管理台 **任务与同步**（或 `GET /api/v1/jobs?status=failed`）查看 `last_error`，修复网络/API Key/模型配置后点击重试（或调用 `POST /api/v1/jobs/{job_id}/retry`）。 |
