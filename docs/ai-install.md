# `heard` AI 自动安装与验收 Runbook

> **给 AI 编程助手（Claude Code / Antigravity / Codex / Cursor 等）的执行说明书**  
> 本文件是一份确定性、可机读的四步安装 Runbook。请严格按 **Step 1 → Step 2 → Step 3 → Step 4** 顺序执行，**不要跳过 Step 1 的环境探测，也不要跳过 Step 2 的用户确认直接擅自安装**。

---

## Agent 执行硬约束

1. **先探测、再提问、后安装**：禁止猜测用户硬件/端口/依赖状态；必须先执行 Step 1，再按 Step 2 模板一次性提问。
2. **仅问 2 个问题**：在 Step 2 中把探测结果和三档对照表一次性呈现给用户，**只问 2 个问题**（选哪一档 `1/2/3`、单机运行还是公网 VPS），不要多轮来回追问无关细节。
3. **严禁回显或记录明文密钥**：`HEARD_AUTH_TOKEN`、`asr.seed_api_key`、`llm.api_key`、`local_infer.api_key` 不得打印在终端日志、聊天截图或 Git 仓库中；生成或写入密钥文件一律设权限 `0600`。
4. **坚持零 Python 主链路与商用友好许可证**：默认栈全部采用 **MIT / Apache-2.0 / BSD** 组件（不安装 PyTorch / Whisper Python 环境）。
5. **配置优先走运行时 API / Web 管理台**：服务启动后，三档转写与校准配置可直接通过 Web 管理台「方案配置」或 `PUT /api/v1/settings/pipeline` 进程内热切换生效，无需手改 50 行 YAML 或重启容器。

---

## Step 1：自动环境探测脚本

在目标宿主机执行以下只读探测脚本（一次性采集 OS/CPU 架构、内存、GPU/Metal、`ffmpeg`、`docker`、`go`、`cargo`、`tailscale` 与端口占用情况）：

### macOS / Linux（bash/zsh）

```bash
#!/usr/bin/env bash
set -u
echo "=== heard 环境探测 ==="
echo "OS_ARCH: $(uname -s) $(uname -m)"

if [ "$(uname -s)" = "Darwin" ]; then
  RAM_GB=$(( $(sysctl -n hw.memsize 2>/dev/null || echo 0) / 1024 / 1024 / 1024 ))
  echo "RAM_GB: ${RAM_GB}"
  echo "GPU: $(system_profiler SPDisplaysDataType 2>/dev/null | awk -F': ' '/Chipset Model|Metal/{print $2}' | paste -sd ' | ' -)"
else
  RAM_GB=$(awk '/MemTotal/{printf "%.0f", $2/1024/1024}' /proc/meminfo 2>/dev/null || echo "unknown")
  echo "RAM_GB: ${RAM_GB}"
  if command -v nvidia-smi >/dev/null 2>&1; then
    echo "GPU: $(nvidia-smi --query-gpu=name,memory.total --format=csv,noheader 2>/dev/null | paste -sd '; ' -)"
  else
    echo "GPU: none_detected"
  fi
fi

for cmd in ffmpeg ffprobe docker go cargo tailscale curl; do
  if command -v "$cmd" >/dev/null 2>&1; then
    echo "CMD_${cmd}: YES ($(command -v "$cmd"))"
  else
    echo "CMD_${cmd}: NO"
  fi
done

if command -v docker >/dev/null 2>&1; then
  if docker compose version >/dev/null 2>&1; then
    echo "DOCKER_COMPOSE: YES"
  else
    echo "DOCKER_COMPOSE: NO"
  fi
fi

for port in 4327 8090; do
  if (command -v lsof >/dev/null 2>&1 && lsof -iTCP:"$port" -sTCP:LISTEN -nP >/dev/null 2>&1) \
     || (command -v ss >/dev/null 2>&1 && ss -ltn "sport = :$port" 2>/dev/null | grep -q ":$port"); then
    echo "PORT_${port}: IN_USE"
  else
    echo "PORT_${port}: FREE"
  fi
done
```

> **Windows (PowerShell) 等价探测**：使用 `[System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture`、`Get-CimInstance Win32_ComputerSystem`、`Get-Command ffmpeg,docker,go,cargo,tailscale -ErrorAction SilentlyContinue` 与 `Get-NetTCPConnection -LocalPort 4327,8090 -State Listen -ErrorAction SilentlyContinue`。

---

## Step 2：标准三档交互提问模板

读完 Step 1 探测结果后，向用户**一次性输出**如下摘要、对照表与 **2 个问题**，并等待用户回复：

```markdown
已完成本机环境探测：
- 系统与架构：<OS_ARCH>｜内存：<RAM_GB> GB｜加速硬件：<GPU>
- 关键工具：ffmpeg=<YES/NO>、docker=<YES/NO>、go=<YES/NO>、cargo=<YES/NO>、tailscale=<YES/NO>
- 端口状态：4327=<FREE/IN_USE>（heard 服务端）、8090=<FREE/IN_USE>（local-infer 推理节点）

请从以下三档转写与校准方案中选择（档位 3 可直接叠加在档位 1 或 2 之上）：

| 档位 | 方案 | 硬件要求 | 估算月成本（日均 1–2h 会议） | 隐私边界 | 中文/中英混说效果 |
| --- | --- | --- | --- | --- | --- |
| **档位 1（省心纯云端）** | `apps/server` + 火山引擎 **Seed-ASR 2.0** (`volc.seedasr.auc`) | 任意 1C1G / 2C2G 机器或个人电脑，无需 GPU | 约 **15–21 元/月**（按量计费） | 音频经 HTTPS Base64 直传火山引擎，无需公网对象存储 | 国内直连免代理，原生中英混说、场内说话人分离、词级时间戳与热词 |
| **档位 2（隐私纯本地）** | 档位 1 底座 + `apps/local-infer` + 官方预编译 **CrispASR v0.8.61**（`VibeVoice-ASR Q4_K_M` + `Qwen3-ForcedAligner`） | 建议 Apple Silicon Mac (≥ 16 GB 统一内存) 或 NVIDIA GPU (≥ 8 GB 显存)；磁盘需 ~6 GB | **0 元转写费**（仅电费） | 音频完全不出本机 / 私网（VPS 场景经 Tailscale 私有隧道调用） | 本地高质量中英混说 + 原生说话人分离 + 词级时间戳 |
| **档位 3（顶配音频精校，可叠加）** | 在档位 1 或 2 之上开启 **多模态带音频稀疏校准** (`correction.audio_grounded: true`) | 与基础档位相同，无需额外本地算力 | 按多模态 LLM 音频输入计费（`manual` 按需模式可仅对重要会议触发） | 4 分钟 16kHz Ogg Opus 音频窗发往所选多模态模型 | 锁定前置 ASR 时间戳与说话人，边听原声边修专有名词与远场含糊句 |

请只回复以下 2 个问题即可开始自动安装：
1. **选哪一档？**（填 `1`、`2`，或 `1+3` / `2+3`；若选 `3` 请顺便说明自动全量 `auto` 还是仅手动按需 `manual`）
2. **部署形态？**（填 `A = 单机本机运行`，或 `B = 公网 VPS 7×24 运行`）
```

---

## Step 3：按档位分支的确定性安装步骤

根据用户选择的 `(档位, 部署形态)` 执行对应分支。如缺少 `ffmpeg` 且宿主机直接运行，先补装（macOS：`brew install ffmpeg`；Debian/Ubuntu：`sudo apt-get update && sudo apt-get install -y ffmpeg`；Windows：`winget install Gyan.FFmpeg`）。

### 分支 3.1：档位 1 · 省心纯云端（Seed-ASR 2.0）

#### 1. 启动 `apps/server`

**方式 A：Docker 部署（推荐，含 `ffmpeg`；1C1G/2C2G VPS 优先）**

```bash
cd apps/server
mkdir -p data
cp -n config.example.yaml data/config.yaml
chmod 600 data/config.yaml
```

- **单机本机（形态 A）**：如不需公网访问，宿主机直跑（方式 B）可删掉 `data/config.yaml` 中占位 `auth_token` 并保持 `127.0.0.1:4327`，服务启动会自动生成 `0600` 的 `./data/auth_token`。
- **Docker 部署（容器内监听 `0.0.0.0:4327`）**：必须显式生成一把强随机密钥并写入 `data/config.yaml` 的 `server.auth_token`（同时将 `server.listen_addr` 设为 `"0.0.0.0:4327"`、`server.data_dir` 设为 `"/data"`）。**注意**：只要 YAML 中显式配置了 `server.auth_token`，服务端就不会再自动生成 `./data/auth_token`；请将该密钥暂存到 `0600` 文件（如 `/tmp/.heard_tok`）供后续 Step 3/4 复用，验收完成后立即删除该临时文件：
  ```bash
  # 生成 32 字节随机十六进制密钥写入 0600 临时文件（不打印到共享日志）
  umask 077 && openssl rand -hex 32 > /tmp/.heard_tok
  # 读入当前 shell 变量，后续写入 data/config.yaml 的 server.auth_token 与 curl 请求复用
  AUTH_TOKEN="$(tr -d '\r\n' < /tmp/.heard_tok)"
  ```
- **如需在容器内直接启用跨场声纹识别与 Silero VAD**：使用 `ghcr.io/tiaot33/heard-server:onnx` 镜像并挂载模型目录 `/models`（含 `silero_vad.onnx` 与 `cnceleb_resnet34_LM.onnx`）：
  ```bash
  # 标准 Alpine 镜像（无容器内声纹）：
  sudo chown -R 10001:10001 data 2>/dev/null || true
  docker compose pull && docker compose up -d

  # 或开启容器内 Silero VAD + WeSpeaker 跨场声纹（glibc 镜像）：
  # mkdir -p models && HEARD_IMAGE=ghcr.io/tiaot33/heard-server:onnx docker compose up -d
  ```

**方式 B：本机二进制运行（无需 Docker，单机 Mac / Linux 优先）**

```bash
cd apps/server
go build -o ./bin/heard ./cmd/heard
mkdir -p ./data
# 单机回环免配置启动：自动在 ./data/auth_token 生成 0600 随机 Bearer Token
./bin/heard --listen 127.0.0.1:4327 --data-dir ./data
```

> **公网 VPS（形态 B）安全必做**：不要把 `4327` 直接暴露到公网。在宿主机用 Caddy 或 Nginx 反代到 `127.0.0.1:4327`，开启 HTTPS，透传 `X-Forwarded-Proto: https`，并将请求体上限调至 `512m`。

#### 2. 配置火山引擎 Seed-ASR 2.0（无需公网音频 URL）

Seed-ASR 2.0 走火山引擎大模型录音文件识别 V3 `/submit` + `/query` 异步接口，直接以 Base64 上传音频（单次预算 60 MiB / 230 分钟自动分窗），**不需要公网 OSS / 回调 URL**。默认 `resource_id` 为 `volc.seedasr.auc`，默认 `base_url` 为 `https://openspeech.bytedance.com/api/v3/auc/bigmodel`。

**推荐方式（零重启，通过运行时 API / Web 管理台）**：
引导用户打开 Web 管理台「方案配置」→ 选中「档位 1 · Seed-ASR 2.0」填入 `API Key`（或由 AI 读取用户提供的 Key 通过 stdin/临时变量调用 `PUT /api/v1/settings/pipeline`，避免密钥落入 shell 历史）：

```bash
# 按启动方式读取 AUTH_TOKEN（避免明文出现在命令行历史中）：
# - 方式 B（本机回环未在 YAML 写 auth_token，服务端自动生成 ./data/auth_token）：
if [ -f ./data/auth_token ]; then
  AUTH_TOKEN="$(tr -d '\r\n' < ./data/auth_token)"
# - 方式 A（Docker / YAML 已显式写入 server.auth_token，服务端不会生成 ./data/auth_token）：
elif [ -z "${AUTH_TOKEN:-}" ] && [ -f /tmp/.heard_tok ]; then
  AUTH_TOKEN="$(tr -d '\r\n' < /tmp/.heard_tok)"
fi

# 通过运行时接口写入并进程内热切换（零重启生效）
curl -fsS -X PUT http://127.0.0.1:4327/api/v1/settings/pipeline \
  -H "Authorization: Bearer ${AUTH_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "{
    \"asr_mode\": \"seed_asr\",
    \"seed_asr\": {
      \"api_key\": \"${SEED_API_KEY}\",
      \"resource_id\": \"volc.seedasr.auc\"
    }
  }"
```

> 若同时配置 AI 纪要与错字校对，可在同一请求中附带 `"llm": {"base_url": "...", "api_key": "...", "model": "..."}`。静态 YAML 方式则写入 `data/config.yaml` 的 `asr.seed_api_key`。

#### 3. 验证 Silero VAD / WeSpeaker 声纹状态

```bash
curl -fsS http://127.0.0.1:4327/api/v1/voiceprint/status \
  -H "Authorization: Bearer ${AUTH_TOKEN}"
```

- 若返回 `enabled: true`（已挂载 `/models/silero_vad.onnx` + `cnceleb_resnet34_LM.onnx` 或连接了 `local-infer`），即跨场声纹就绪；
- 若在纯云端 Alpine 镜像中暂未开启声纹，场内说话人分离仍由 Seed-ASR 2.0 原生完成，后续随时可切换 `ghcr.io/tiaot33/heard-server:onnx` 并点击「回填历史声纹」。

---

### 分支 3.2：档位 2 · 隐私纯本地（`local-infer` + CrispASR）

先完成「分支 3.1 第 1 步」启动 `apps/server`（可暂不配置云端 ASR），再在 Apple Silicon Mac 或 GPU 主机部署 `apps/local-infer`。

#### 1. 编译或准备 `heard-local-infer`

```bash
cargo build --manifest-path apps/local-infer/Cargo.toml --release
```

- **二进制位置**：`apps/local-infer/target/release/heard-local-infer`（可安装到 `/usr/local/bin/heard-local-infer`）。
- **官方预编译 `CrispASR v0.8.61`（MIT，零 Python）**：
  - macOS / Linux 保持默认 `models.auto_download: true`，首次非静音转写会自动拉取官方 `v0.8.61` 到 `~/.cache/heard-local-infer/crispasr/v0.8.61/`；
  - 离线内网或 Windows 请从 `CrispStrobe/CrispASR` `v0.8.61` Releases 下载对应平台包解压（保留同目录动态库），并在 `config.yaml` 指定 `models.crispasr_bin`。

#### 2. 默认模型栈与架构/许可证核对

`heard-local-infer` 默认缓存目录为 `~/.cache/heard-local-infer/models/`（中国大陆网络建议导出 `export HF_ENDPOINT=https://hf-mirror.com` 加速下载）：

| 角色 | 默认模型 | 体积 | 许可证 | 运行机制 |
| --- | --- | ---: | --- | --- |
| **主 ASR + 原生说话人分离** | `cstr/vibevoice-asr-GGUF` → `vibevoice-asr-q4_k.gguf` | ~4.59 GB | **MIT** | 默认 `models.backend: vibevoice`，通过 **VibeVoice CLI 子进程** 原生 24 kHz 解码运行（主动规避 `v0.8.61 --server` 的 16k→24k 重采样 Bug）；追求极致精度可改为 `vibevoice-asr-q8_0.gguf`（~9.01 GB） |
| **词级时间戳对齐** | `cstr/qwen3-forced-aligner-0.6b-GGUF` → `qwen3-forced-aligner-0.6b-q4_k.gguf` | ~504 MB | **Apache-2.0** | 仅对洁净非占位段调用 `crispasr --align-only`；遇到 `RC=10` 零时长坍缩时自动无损降级为段级时间戳 |
| **前置 Silero VAD** | `onnx-community/silero-vad` → `silero_vad.onnx` | ~2.2 MB | **MIT** | 供 `/v1/audio/vad`、近场过滤与声纹提纯共用 |
| **无状态跨场声纹（按需）** | `Wespeaker/wespeaker-cnceleb-resnet34-LM` → `cnceleb_resnet34_LM.onnx` | ~25.3 MB | **Apache-2.0** | 首次收到 `/v1/audio/speaker-embeddings` 时按需下载加载 |

> **可选后处理分离器许可证说明**：默认 `backend: vibevoice` + `diarize_method: native` 仅使用上述 MIT / Apache-2.0 模型。仅当你主动切换为 16 kHz 通用后端（如 `qwen3`、`firered-asr`）并开启 `diarize_method: foxnose`（`wespeaker-resnet34-lm.gguf`，**CC-BY-4.0**）或 `diarize_method: sortformer`（`Nemotron-3-Diarization`，**OpenMDW-1.1**）时，才涉及对应非 MIT 权重许可。

#### 3. 启动 `heard-local-infer` 并与 `apps/server` 联动

- **同机运行（形态 A）**：直接零配置启动（默认绑定 `127.0.0.1:8090`，回环免密）：
  ```bash
  HF_ENDPOINT="${HF_ENDPOINT:-https://huggingface.co}" \
    ./apps/local-infer/target/release/heard-local-infer
  ```
  验证推理节点健康：
  ```bash
  curl -fsS http://127.0.0.1:8090/healthz
  ```
  再在 `apps/server` 切换至档位 2（同机也支持自动发现，显式保存可锁定档位 2）：
  ```bash
  curl -fsS -X PUT http://127.0.0.1:4327/api/v1/settings/pipeline \
    -H "Authorization: Bearer ${AUTH_TOKEN}" \
    -H "Content-Type: application/json" \
    -d '{"asr_mode":"local_infer","local_infer":{"url":"http://127.0.0.1:8090"}}'
  ```

- **公网 VPS + 家里 Mac/GPU（形态 B）**：
  1. 在推理机 `~/.config/heard-local-infer/config.yaml`（权限 `0600`）绑定 Tailscale IP 并设置强随机 `auth.api_key`（非回环地址必填，否则启动报退出码 2）：
     ```yaml
     server:
       listen_addr: "100.x.y.z:8090"
     auth:
       api_key: "<strong-random-local-infer-key>"
     ```
  2. 在 `apps/server` 侧（Web「方案配置」→ 档位 2，或 `PUT /api/v1/settings/pipeline`）填入 `local_infer.url: "http://100.x.y.z:8090"` 与 `local_infer.api_key`（**注意方向：始终由 `apps/server` 主动调用 `local-infer`**）。

---

### 分支 3.3：档位 3 · 顶配音频精校（叠加在档位 1 或 2 之上）

档位 3 是**叠加层**，要求先有基础转写方案（档位 1 或 2）以及支持 OpenAI 兼容 `input_audio`（Ogg Opus）的多模态模型（例如通过 Gemini / OpenRouter 使用 `gemini-2.5-flash`、`gemini-2.5-pro` 等）。

- **自动全量（`auto`）**：所有新入库会话自动附带 4 分钟 16 kHz 单声道 Ogg Opus 音频窗进行稀疏精校；
- **仅手动按需（`manual`）**：日常自动流水线保持纯文本校对，仅当你在会话详情页点击 **「音频精校」** 按钮（复用 `POST /api/v1/sessions/:id/rerun`，`{"stage":"correct"}`）时才附带原声窗精校，大幅节省音频 Token 费用。

通过运行时接口开启并热生效（不单独填 `correction.base_url/api_key/model` 时自动继承 `llm.*`）：

```bash
curl -fsS -X PUT http://127.0.0.1:4327/api/v1/settings/pipeline \
  -H "Authorization: Bearer ${AUTH_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "{
    \"llm\": {
      \"base_url\": \"${LLM_BASE_URL}\",
      \"api_key\": \"${LLM_API_KEY}\",
      \"model\": \"${LLM_MODEL}\"
    },
    \"correction\": {
      \"enabled\": true,
      \"audio_grounded\": true,
      \"audio_mode\": \"${AUDIO_MODE:-manual}\"
    }
  }"
```

> 若日常摘要想用更便宜的纯文本模型、音频精校单独用多模态模型，只需在 `correction` 对象中单独传入 `base_url` / `api_key` / `model` 覆盖项（跨源 `base_url` 必须同时提供 `correction.api_key`）。静态 YAML 对应键为 `correction.audio_grounded: true` 与 `correction.audio_mode: "auto" | "manual"`。

---

## Step 4：自动化端到端验收清单

安装配置完成后，AI 必须自动执行以下 4 项验收，全部通过才算交付完成：

### 4.1 服务端存活检查

```bash
curl -fsS http://127.0.0.1:4327/healthz
# 预期：{"status":"ok"}
```

### 4.2 连通性与凭证探活（零计费长任务）

按所选档位依次调用 `POST /api/v1/settings/pipeline/test`（留空密钥自动复用已保存密钥）：

```bash
# 档位 1 测试 Seed-ASR 2.0 鉴权（仅调 /query 探测，不创建计费任务）：
curl -fsS -X POST http://127.0.0.1:4327/api/v1/settings/pipeline/test \
  -H "Authorization: Bearer ${AUTH_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{"target":"seed_asr"}'

# 档位 2 测试 local-infer 健康与后端：
curl -fsS -X POST http://127.0.0.1:4327/api/v1/settings/pipeline/test \
  -H "Authorization: Bearer ${AUTH_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{"target":"local_infer"}'

# 若启用 LLM / 档位 3，测试基础 LLM 与多模态音频精校（自动附带 100ms 静音音频检测 input_audio 支持）：
curl -fsS -X POST http://127.0.0.1:4327/api/v1/settings/pipeline/test \
  -H "Authorization: Bearer ${AUTH_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{"target":"correction"}'
```

预期每个启用的目标都返回 `"ok": true`。

### 4.3 样例音频入库与转写链路检查

生成一段 2 秒 16 kHz 单声道 WAV 测试音频，通过 `POST /api/v1/ingest/upload` 入库并轮询任务状态至 `done`：

```bash
TMP_WAV="$(mktemp /tmp/heard-smoke-XXXXXX.wav)"
trap 'rm -f "$TMP_WAV"' EXIT

ffmpeg -hide_banner -loglevel error -y \
  -f lavfi -i "sine=frequency=440:sample_rate=16000:duration=2" \
  -ac 1 -ar 16000 -c:a pcm_s16le "$TMP_WAV"

if command -v shasum >/dev/null 2>&1; then
  SHA256="$(shasum -a 256 "$TMP_WAV" | awk '{print $1}')"
elif command -v sha256sum >/dev/null 2>&1; then
  SHA256="$(sha256sum "$TMP_WAV" | awk '{print $1}')"
else
  echo "missing shasum/sha256sum" >&2
  exit 1
fi
[ -n "$SHA256" ] || { echo "failed to compute SHA256" >&2; exit 1; }
NOW_ISO="$(date -u +"%Y-%m-%dT%H:%M:%SZ")"

META_JSON="{\"schema_version\":\"1.0\",\"source_type\":\"manual_import\",\"channel_layout\":\"mono_mixed\",\"codec\":\"wav\",\"started_at\":\"${NOW_ISO}\",\"duration_ms\":2000,\"title_hint\":\"heard-install-smoke\",\"sha256\":\"${SHA256}\"}"

UPLOAD_RESP="$(curl -fsS -X POST http://127.0.0.1:4327/api/v1/ingest/upload \
  -H "Authorization: Bearer ${AUTH_TOKEN}" \
  -F "meta=${META_JSON}" \
  -F "audio=@${TMP_WAV};filename=smoke.wav")"
echo "UPLOAD_RESP: ${UPLOAD_RESP}"
```

从返回 JSON 提取 `job_id` 与 `session_id`，轮询 `GET /api/v1/jobs/<job_id>` 直到 `status` 变为 `done`（若为静音/纯音测试，转写完成可能为空文本但任务状态为 `done` 且无报错；验证完成后可用 `DELETE /api/v1/sessions/<session_id>` 清理该烟测会话）。

### 4.4 向用户输出交付信息（不含明文密钥）

验收全部通过后，向用户输出以下交付卡片：

- **Web 管理台地址**：`http://127.0.0.1:4327/`（或已配置的 `https://<你的域名>/`），登录后可在「方案配置」随时切换档位并即时生效。
- **Bearer `auth_token` 位置**：回环自动生成模式位于 `<data-dir>/auth_token`（权限 `0600`），Docker / 显式配置模式位于 `<data-dir>/config.yaml` 的 `server.auth_token` 字段（验收结束后请执行 `rm -f /tmp/.heard_tok` 清理临时密钥文件，**切勿把明文 Token 打印到共享日志**）。
- **AI 助手 Streamable HTTP MCP 接入片段**（同时加载仓库内 `packages/skill/SKILL.md`）：
  ```json
  {
    "mcpServers": {
      "heard": {
        "type": "http",
        "url": "http://127.0.0.1:4327/mcp",
        "headers": {
          "Authorization": "Bearer <填入你的 auth_token>"
        }
      }
    }
  }
  ```

---

## 常见排障决策树

| 症状 / 报错 | 根因定位 | 解决步骤 |
| --- | --- | --- |
| Seed-ASR 测试返回 **401** (`45000010`) | `X-Api-Key` 无效或复制多余空格 | 在火山引擎控制台重新核对 API Key，并在 Web「方案配置」重新保存 |
| Seed-ASR 测试返回 **403** (`45000030`) | 账号未开通 `volc.seedasr.auc` 或配额耗尽 | 在火山引擎语音技术控制台开通「大模型录音文件识别 2.0」或检查高阶参数中的 `resource_id` |
| `local-infer` 提示 `connection refused` 或离线 | 推理服务未启动、监听地址不对或防火墙拦截 | 先在推理机执行 `curl -fsS http://127.0.0.1:8090/healthz`；跨机部署确认 Tailscale 在线且 `listen_addr` 绑定了 `100.x.y.z:8090` |
| `heard-local-infer` 启动直接退出码 `2` | 未知 YAML 键，或非回环监听地址未配 `auth.api_key` | 查看 stderr 具体字段名；绑定 `0.0.0.0` / Tailscale IP 时必须设置 `auth.api_key` |
| `local-infer` 下载 GGUF / CrispASR 超时 | HuggingFace 或 GitHub 直连慢 | 设置 `HF_ENDPOINT=https://hf-mirror.com`；离线环境将 `models.auto_download: false` 并手动预置 `crispasr` 与 GGUF 权重 |
| 档位 3 测试提示**不支持 `input_audio`** | 所填模型为纯文本模型（如 `deepseek-chat`、`gpt-4o-mini`）或不支持 Ogg Opus | 展开档位 3「单独覆盖精校模型」，改填支持 Ogg Opus 音频输入的多模态模型（如通过 Gemini / OpenRouter 使用 `gemini-2.5-flash` / `gemini-2.5-pro`） |
| Web 端某些字段显示 **「环境变量锁定」** 且置灰 | 启动时通过 `HEARD_*` 环境变量或 `--flag` 强锁定 | 如需改由 Web 管理台动态切换，从 `docker-compose.yml` / 启动脚本中移除对应 `HEARD_*` 变量后重启一次即可解锁 |
| `apps/server` 提示 `auth_token` 权限错误 | `auth_token` 文件权限过宽或为符号链接 | 确保 `<data-dir>/auth_token` 为普通文件且执行 `chmod 600 <data-dir>/auth_token` |
