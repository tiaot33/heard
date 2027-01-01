# 配置与接口参考

本文为 `apps/server` 的精确查阅参考，覆盖配置加载与全量配置项、外部工具契约（Silero VAD CLI / ONNX Helper）、全量 HTTP API 以及 Streamable HTTP MCP 工具速查。所有条目均与当前源码逐一核对。

---

## 1. 配置文件探测、优先级与校验规则

### 1.1 配置文件路径探测

1. 显式传入 `--config <path>`（CLI）或设置非空 `HEARD_CONFIG=<path>`：目标文件**必须存在且可读**，否则启动报错退出。
2. 未显式指定时：按 `HEARD_DEFAULT_DATA_DIR` → `HEARD_DATA_DIR` → `--data-dir` 确定的引导数据目录，自动探测 `<data-dir>/config.yaml`；文件不存在则静默跳过，文件存在但格式错误或不可读则启动报错退出。

### 1.2 四层覆盖优先级（高 → 低）

1. **显式传入的 CLI 参数**：仅覆盖命令行中实际出现过的参数，未传入的 CLI 默认值不会覆盖下层配置。
2. **非空环境变量（`HEARD_*`）**：空字符串或纯空白字符串视为未设置，不会覆盖 `config.yaml`。
3. **静态 YAML 配置文件（`config.yaml`）**：修改后需重启进程生效。
4. **内置默认值（含容器默认环境变量 `HEARD_DEFAULT_LISTEN_ADDR`、`HEARD_DEFAULT_DATA_DIR`）**。

### 1.3 安全与格式校验

- `config.yaml` 必须是普通文件，**禁止软链接（symlink）**，最大 `1 MiB`（`1048576` 字节），不支持多文档 YAML。
- 启用严格解析 `KnownFields(true)`，任何未知键、重复键或类型不匹配都会阻断启动；解析错误经过脱敏处理，**不会在日志中回显密钥值**。
- 所有时长字段在 YAML 中必须是 Go duration 字符串（如 `"500ms"`、`"2s"`、`"5m"`），不得为负数或纯数字。
- 非 Windows 平台上，若 `config.yaml` 中包含任意非空密钥字段（`server.auth_token` 或 `asr`/`embedding`/`llm`/`correction` 的 `api_key`、`asr.seed_api_key`）且文件权限宽于 `0600`（`perm & 0o077 != 0`），启动日志会输出 `WARN` 提示收紧权限。

---

## 2. 全量配置项参考

### 2.1 启动引导与容器默认环境变量（非 YAML 字段）

| 环境变量 | CLI 参数 | 类型 | 默认值 | 说明 |
|---|---|---|---|---|
| `HEARD_CONFIG` | `--config` | `string` | 空（自动探测 `<data-dir>/config.yaml`） | 显式指定 YAML 配置文件路径；显式指定时文件必须存在 |
| `HEARD_DEFAULT_LISTEN_ADDR` | 无 | `string` | 无（容器镜像设为 `0.0.0.0:4327`） | 位于 `config.yaml` 之下的部署默认监听地址 |
| `HEARD_DEFAULT_DATA_DIR` | 无 | `string` | 无（容器镜像设为 `/data`） | 位于 `config.yaml` 之下的部署默认数据目录 |

### 2.2 `server`（服务基础配置）

| YAML 路径 | 环境变量 | CLI 参数 | 类型 | 默认值 | 校验与说明 |
|---|---|---|---|---|---|
| `server.listen_addr` | `HEARD_LISTEN_ADDR` | `--listen` | `string` | `"127.0.0.1:4327"`（容器 `0.0.0.0:4327`） | 必填非空；HTTP 监听地址 |
| `server.data_dir` | `HEARD_DATA_DIR` | `--data-dir` | `string` | `"./data"`（容器 `/data`） | 必填非空；存放 `heard.db`、`archive/`、默认 `inbox/`、回环 `auth_token` 与默认 `plaud-tokens.json` |
| `server.timezone` | `HEARD_TIMEZONE`（回退 `TZ`） | `--timezone` | `string` | `""`（系统本地时区） | IANA 时区名（如 `"Asia/Shanghai"`）或 `±HH:MM`；贯穿 `inbox/` 文件名/容器时间、`pullsync` 与 `get_voice_stats` |
| `server.auth_token` | `HEARD_AUTH_TOKEN` | `--auth-token` | `string` | `""`（回环自动生成） | 监听非回环地址（如 `0.0.0.0`）时**必填**；仅监听回环且留空时，启动自动在 `<data-dir>/auth_token` 生成 `0600` 随机密钥并复用 |
| `server.max_upload_bytes` | `HEARD_MAX_UPLOAD_BYTES` | `--max-upload-bytes` | `int64` | `536870912`（512 MiB） | 须 `> 0`；HTTP 上传与 `pullsync`（Plaud / Anker）共享的单文件上限（字节） |

### 2.3 `local_infer`（本地重算力推理节点，顶层联动块）

| YAML 路径 | 环境变量 | CLI 参数 | 类型 | 默认值 | 校验与说明 |
|---|---|---|---|---|---|
| `local_infer.url` | `HEARD_LOCAL_INFER_URL` | `--local-infer-url` | `string` | `""` | 合法 `http(s)` 根地址（如 `http://100.x.y.z:8090`，无需手拼 `/v1`）；未配置且未填 `asr.*` 时，后台安全探测 `http://127.0.0.1:8090/healthz`（校验 `"service":"heard-local-infer"`）自动接入 |
| `local_infer.api_key` | `HEARD_LOCAL_INFER_API_KEY` | `--local-infer-api-key` | `string` | `""` | 同机回环可留空；跨机部署时填 `heard-local-infer` 的 `auth.api_key` |

### 2.4 `inbox`（同步目录监听）

| YAML 路径 | 环境变量 | CLI 参数 | 类型 | 默认值 | 校验与说明 |
|---|---|---|---|---|---|
| `inbox.dir` | `HEARD_INBOX_DIR` | `--inbox-dir` | `string` | `<server.data_dir>/inbox` | 留空时自动派生；同时监听根目录及 `plaud/`、`anker/` 子目录 |
| `inbox.poll_interval` | `HEARD_INBOX_POLL_INTERVAL` | `--inbox-poll-interval` | `duration` | `"2s"` | 须 `> 0`；目录扫描轮询周期 |

### 2.5 `asr`（转写提供方，支持自动推断）

| YAML 路径 | 环境变量 | CLI 参数 | 类型 | 默认值 | 校验与说明 |
|---|---|---|---|---|---|
| `asr.provider` | `HEARD_ASR_PROVIDER` | `--asr-provider` | `string` | `""`（自动推断） | 可选显式覆盖：`local_infer`、`seed_asr`、`openai_compat`、`deepgram`、`disabled`。留空时按优先级自动推断：`local_infer` 激活 → `local_infer`；填了 `asr.seed_api_key` 或 `asr.seed_base_url` → `seed_asr`；填了通用云端 `asr.*` 且 `base_url` 含 `deepgram` → `deepgram`，否则 `openai_compat`；均未配则安全探测本机 `127.0.0.1:8090` 并在 Web 顶部提示 |
| `asr.seed_api_key` | `HEARD_ASR_SEED_API_KEY` | `--asr-seed-api-key` | `string` | `""` | 火山引擎 Seed-ASR 2.0（`volc.seedasr.auc`）鉴权密钥（`X-Api-Key`）；使用 `seed_asr` 时必填（未填时可回退复用 `asr.api_key`）；走单路径 `/submit` + `/query` 直传 Base64 音频（原生支持 Ogg Opus / MP3 / M4A，无需公网音频 URL），仅在未压缩 WAV 或超体积时自动用 `ffmpeg`（`libopus`）转为 16 kHz 单声道 Ogg Opus |
| `asr.seed_resource_id` | `HEARD_ASR_SEED_RESOURCE_ID` | `--asr-seed-resource-id` | `string` | `"volc.seedasr.auc"` | 可选覆盖火山引擎 `X-Api-Resource-Id`（如切换其他兼容异步录音文件资源 ID） |
| `asr.seed_base_url` | `HEARD_ASR_SEED_BASE_URL` | `--asr-seed-base-url` | `string` | `"https://openspeech.bytedance.com/api/v3/auc/bigmodel"` | 可选合法 `http(s)` 根地址覆盖（自动拼接 `/submit` 与 `/query`） |
| `asr.seed_timeout` | `HEARD_ASR_SEED_TIMEOUT` | `--asr-seed-timeout` | `duration` | `"0s"`（回退 `asr.timeout`，默认 `10m`） | 须 `>= 0`；单次 Seed-ASR 提交与轮询总超时上限；超过 230 分钟或 60 MiB 体积上限时自动复用静音切窗（单轨/双轨一致） |
| `asr.base_url` | `HEARD_ASR_BASE_URL` | `--asr-base-url` | `string` | `""` | 使用 `openai_compat` / `deepgram` 云端 ASR 时必填合法 `http(s)` URL（无 fragment） |
| `asr.api_key` | `HEARD_ASR_API_KEY` | `--asr-api-key` | `string` | `""` | 使用 `openai_compat` / `deepgram` 时必填非空 |
| `asr.model` | `HEARD_ASR_MODEL` | `--asr-model` | `string` | `""` | 使用 `openai_compat` / `deepgram` 时必填非空；走 `seed_asr` 或 `local_infer` 时免填 |
| `asr.language` | `HEARD_ASR_LANGUAGE` | `--asr-language` | `string` | `"zh"` | 透传给 ASR 的语言代码 |
| `asr.response_format` | `HEARD_ASR_RESPONSE_FORMAT` | `--asr-response-format` | `string` | `""`（自动选择） | 可选 `openai_compat` 覆盖：`verbose_json`、`diarized_json`、`json` |
| `asr.timeout` | `HEARD_ASR_TIMEOUT` | `--asr-timeout` | `duration` | `"0s"`（默认 `5m`） | 须 `>= 0`；可选单次 `openai_compat` ASR 请求超时覆盖 |

### 2.6 `embedding`（语义向量提供方，静态 YAML/Env/CLI 配置）

| YAML 路径 | 环境变量 | CLI 参数 | 类型 | 默认值 | 校验与说明 |
|---|---|---|---|---|---|
| `embedding.provider` | `HEARD_EMBEDDING_PROVIDER` | `--embedding-provider` | `string` | 留空继承 `llm.provider` | 可选 `openai_compat` \| `gemini`；不纳入 Web「方案配置」运行时托管，跨提供商不继承 `llm.base_url` / `llm.api_key` |
| `embedding.base_url` | `HEARD_EMBEDDING_BASE_URL` | `--embedding-base-url` | `string` | 同提供商留空继承 `llm.base_url` | `openai_compat` 须合法 `http(s)` URL（拼接 `/embeddings`）；`gemini` 可留空直连 AI Studio，或填自定义反代地址 |
| `embedding.api_key` | `HEARD_EMBEDDING_API_KEY` | `--embedding-api-key` | `string` | 同提供商且同源时继承 `llm.api_key` | **跨提供商与跨源保护**：跨提供商或与 `llm` 规范源站不同时不会继承 `llm.api_key`，必须显式填写 |
| `embedding.model` | `HEARD_EMBEDDING_MODEL` | `--embedding-model` | `string` | `""` | 启用语义向量检索时必填 |

### 2.7 `llm`（摘要、简报与说话人推断模型）

| YAML 路径 | 环境变量 | CLI 参数 | 类型 | 默认值 | 校验与说明 |
|---|---|---|---|---|---|
| `llm.provider` | `HEARD_LLM_PROVIDER` | `--llm-provider` | `string` | `"openai_compat"` | 可选 `openai_compat`（官方 `openai-go/v3`）\| `gemini`（官方 `google.golang.org/genai` AI Studio `BackendGeminiAPI`）；支持 Web「方案配置」热切换 |
| `llm.base_url` | `HEARD_LLM_BASE_URL` | `--llm-base-url` | `string` | `""` | `openai_compat` 启用时必填合法 `http(s)` URL（支持 Query String 与内网明文 HTTP 网关）；`gemini` 可留空直连 `https://generativelanguage.googleapis.com` 或填反代地址 |
| `llm.api_key` | `HEARD_LLM_API_KEY` | `--llm-api-key` | `string` | `""` | 启用 LLM 时必填（`gemini` 强校验非空，绝不静默读取宿主机 `GEMINI_API_KEY` / `GOOGLE_API_KEY`）；切换提供商或源站时须显式重填 |
| `llm.model` | `HEARD_LLM_MODEL` | `--llm-model` | `string` | `""` | 启用 LLM 时必填 |
| `llm.reasoning_effort` | `HEARD_LLM_REASONING_EFFORT` | `--llm-reasoning-effort` | `string` | `""`（不传） | 可选 `none`、`minimal`、`low`、`medium`、`high`、`xhigh`、`max`，或 `omit` / `default`（显式不传）；`openai_compat` 透传 `reasoning_effort`，`gemini` 留空时不传 `ThinkingConfig`（`gemini-3*` 映射 `ThinkingLevel`，`gemini-2.5*` 映射 `ThinkingBudget`，其中 `gemini-2.5-pro` 的 `none` 自动钳制到最小支持预算 `128`） |
| `llm.temperature` | `HEARD_LLM_TEMPERATURE` | `--llm-temperature` | `float64 \| "omit"` | 自动策略 | 范围 `[0, 2]`，或填 `"omit"` / `"none"` / `"off"` / `"default"` 显式省略不传（环境变量/CLI 亦支持 `"auto"` 恢复自动）。留空时：对 OpenAI 推理模型（`gpt-6*` / `gpt-5*` / `o1*` / `o3*` / `o4*`，兼容 `provider/model` 前缀）或非 `none` 的 `reasoning_effort` 默认**省略不传**；其余普通模型（或 `reasoning_effort: "none"`）沿用摘要 `0.2` / 校对 `0`，若遭遇网关返回 `temperature` `unsupported_value` 400 会自动去参重试一次并记忆 |
| `llm.top_p` | `HEARD_LLM_TOP_P` | `--llm-top-p` | `float64 \| "omit"` | 留空不传 | 范围 `[0, 1]`，或 `"omit"` 显式不传；留空时省略 |
| `llm.max_completion_tokens` | `HEARD_LLM_MAX_COMPLETION_TOKENS` | `--llm-max-completion-tokens` | `int` | `0`（不传） | 须 `>= 0`；OpenAI 推理模型与新版接口推荐，与 `llm.max_tokens` 互斥（不可同时 `> 0`）；`0` 表示省略 |
| `llm.max_tokens` | `HEARD_LLM_MAX_TOKENS` | `--llm-max-tokens` | `int` | `0`（不传） | 须 `>= 0`；兼容旧版 OpenAI 兼容网关，与 `llm.max_completion_tokens` 互斥；`0` 表示省略 |
| `llm.seed` | `HEARD_LLM_SEED` | `--llm-seed` | `int \| "omit"` | 留空不传 | 可选随机种子整数（允许 `0`），或 `"omit"` 显式不传 |
| `llm.timeout` | `HEARD_LLM_TIMEOUT` | `--llm-timeout` | `duration` | `"0s"`（默认 `3m`） | 须 `>= 0`；单次 LLM 请求超时覆盖，推理模型建议调大至 `"5m"`~`"10m"` |

### 2.8 `correction`（LLM 稀疏词级错字校对，随 `llm` 默认开启）

| YAML 路径 | 环境变量 | CLI 参数 | 类型 | 默认值 | 校验与说明 |
|---|---|---|---|---|---|
| `correction.enabled` | `HEARD_CORRECTION_ENABLED` | `--correction-enabled` | `*bool`（三态） | 随 `llm` 默认 `true` | 配置了 `llm` 时自动开启并复用同提供商 `llm.*`；仅显式设为 `false` 关闭 |
| `correction.provider` | `HEARD_CORRECTION_PROVIDER` | `--correction-provider` | `string` | 留空继承 `llm.provider` | 可选 `openai_compat` \| `gemini`；支持 Web「方案配置」热切换；**跨提供商严格隔离**，与 `llm.provider` 不同时绝不继承 `llm.base_url` / `llm.api_key` / `llm.model` |
| `correction.base_url` | `HEARD_LLM_CORRECT_BASE_URL` | `--llm-correct-base-url` | `string` | 同提供商留空复用 `llm.base_url` | `openai_compat` 启用校对时最终有效值须为合法 `http(s)` URL；`gemini` 可留空直连 AI Studio |
| `correction.api_key` | `HEARD_LLM_CORRECT_API_KEY` | `--llm-correct-api-key` | `string` | 同提供商且同源时复用 `llm.api_key` | **跨提供商与跨源保护**：跨提供商或与 `llm` 规范源站不同时不会继承 `llm.api_key`，必须显式填写 |
| `correction.model` | `HEARD_LLM_CORRECT_MODEL` | `--llm-correct-model` | `string` | 同提供商留空复用 `llm.model` | 启用校对时最终有效值须非空 |
| `correction.reasoning_effort` | `HEARD_LLM_CORRECT_REASONING_EFFORT` | `--llm-correct-reasoning-effort` | `string` | 留空继承 `llm.reasoning_effort` | 取值同 `llm.reasoning_effort`；若 `llm` 配置了推理强度但校对切换为非推理模型，可填 `"omit"` 清除继承值不发送该字段 |
| `correction.temperature` | `HEARD_LLM_CORRECT_TEMPERATURE` | `--llm-correct-temperature` | `float64 \| "omit"` | 留空继承 `llm.temperature` | 取值与自动策略同 `llm.temperature`；显式设置数值或 `"omit"` 时覆盖继承值 |
| `correction.top_p` | `HEARD_LLM_CORRECT_TOP_P` | `--llm-correct-top-p` | `float64 \| "omit"` | 留空继承 `llm.top_p` | 取值同 `llm.top_p`；填 `"omit"` 可清除从 `llm.top_p` 继承的值 |
| `correction.max_completion_tokens` | `HEARD_LLM_CORRECT_MAX_COMPLETION_TOKENS` | `--llm-correct-max-completion-tokens` | `int` | 留空继承 `llm.max_completion_tokens` | 须 `>= 0`；与 `correction.max_tokens` 互斥；显式设为 `0` 表示不限制且不继承 `llm` 上限；若仅显式设置 `correction.max_tokens` 则自动忽略继承的 `llm.max_completion_tokens` |
| `correction.max_tokens` | `HEARD_LLM_CORRECT_MAX_TOKENS` | `--llm-correct-max-tokens` | `int` | 留空继承 `llm.max_tokens` | 须 `>= 0`；与 `correction.max_completion_tokens` 互斥；若仅显式设置 `correction.max_completion_tokens` 则自动忽略继承的 `llm.max_tokens` |
| `correction.seed` | `HEARD_LLM_CORRECT_SEED` | `--llm-correct-seed` | `int \| "omit"` | 留空继承 `llm.seed` | 取值同 `llm.seed`；填 `"omit"` 可清除继承值 |
| `correction.timeout` | `HEARD_LLM_CORRECT_TIMEOUT` | `--llm-correct-timeout` | `duration` | 留空继承 `llm.timeout` | 须 `>= 0`；显式设为 `"0s"` 表示回退默认 `3m` |
| `correction.max_window_tokens` | `HEARD_CORRECTION_MAX_WINDOW_TOKENS` | `--correction-max-window-tokens` | `int` | `32000` | 须 `> 0`；单次校对窗口估算 Prompt Token 上限 |
| `correction.audio_grounded` | `HEARD_CORRECTION_AUDIO_GROUNDED` | `--correction-audio-grounded` | `bool` | `false` | 开启后按固定 4 分钟连续窗口将原声编码为 16 kHz 单声道 Ogg Opus（`libopus`）；`openai_compat`（官方 `openai-go/v3`）走 `input_audio`（`format: "ogg"`），`gemini`（官方 `google.golang.org/genai` AI Studio）原生走 `inlineData`（`audio/ogg`）+ `ResponseJsonSchema` 强约束与分模态精准计费。两端共用锚点驱动的 `ops` 协议（支持整句 `rewrite`、多人粘连 `split`、说话人纠偏与短幻觉 `drop`），基于不可变 `raw_transcript_segments` 底稿幂等覆写活跃层并联动并发安全声纹自愈；请求失败时无损保留上游 ASR 逐字稿 |
| `correction.audio_mode` | `HEARD_CORRECTION_AUDIO_MODE` | `--correction-audio-mode` | `string` | `"auto"` | 可选 `auto` \| `manual`；仅在 `correction.audio_grounded: true` 时生效：`auto` 对所有会话自动附带音频精校，`manual` 在自动流水线中保持纯文本稀疏校对，仅在 Web 管理台点击「音频精校」时按需附带音频触发（存在手动编辑时会弹覆盖二次确认） |

### 2.9 `pipeline`（后台流水线调度）

| YAML 路径 | 环境变量 | CLI 参数 | 类型 | 默认值 | 校验与说明 |
|---|---|---|---|---|---|
| `pipeline.workers` | `HEARD_PIPELINE_WORKERS` | `--pipeline-workers` | `int` | `1` | 须 `> 0`；并发 Worker 数（1C1G VPS 建议保持 `1`） |
| `pipeline.lease_ttl` | `HEARD_PIPELINE_LEASE_TTL` | `--pipeline-lease-ttl` | `duration` | `"5m"` | 须 `>= 10ms`；任务租约时长（每 `lease_ttl/3` 心跳续期） |
| `pipeline.poll_interval` | `HEARD_PIPELINE_POLL_INTERVAL` | `--pipeline-poll-interval` | `duration` | `"2s"` | 须 `> 0`；队列空闲轮询间隔 |
| `pipeline.ffmpeg_bin` | `HEARD_FFMPEG_BIN` | `--ffmpeg-bin` | `string` | `"ffmpeg"` | 须非空；用于外部 WAV 入库自动转 Ogg Opus、双轨拆道（含左轨静音检测）、长录音单区间 Opus 截取、`ffmpeg` VAD 回退与声纹切片 |
| `pipeline.short_episode_max_duration` | `HEARD_SHORT_EPISODE_MAX_DURATION` | `--short-episode-max-duration` | `duration` | `"60s"` | 须 `>= 0`；音频总时长与实际发言时长均 `<=` 该值时走轻量摘要（不调 LLM），设为 `"0s"` 禁用 |

### 2.10 `onnx`（统一本地 ONNX Helper 与模型路径）

Silero VAD 与同机跨场声纹共享同一组约定路径（留空时自动探测 `/opt/heard-onnx-helper/bin/heard-onnx-helper`、`/usr/local/bin/heard-onnx-helper`、`PATH` 中的 `heard-onnx-helper`，以及 `/models` 与 `<data-dir>/models` 下的 `silero_vad.onnx` 与声纹 `.onnx` 模型）：

| YAML 路径 | 环境变量 | CLI 参数 | 类型 | 默认值 | 校验与说明 |
|---|---|---|---|---|---|
| `onnx.bin` | `HEARD_ONNX_BIN` | `--onnx-bin` | `string` | `""`（自动探测） | 本地 `heard-onnx-helper` 可执行文件路径 |
| `onnx.vad_model` | `HEARD_ONNX_VAD_MODEL` | `--onnx-vad-model` | `string` | `""`（自动探测） | Silero VAD ONNX 模型路径（官方统一镜像内置 `/models/silero_vad.onnx`） |
| `onnx.speaker_model` | `HEARD_ONNX_SPEAKER_MODEL` | `--onnx-speaker-model` | `string` | `""`（自动探测） | 声纹 ONNX 模型路径（官方统一镜像内置 Apache-2.0 WeSpeaker `/models/cnceleb_resnet34_LM.onnx`） |
| `onnx.threads` | `HEARD_ONNX_THREADS` | `--onnx-threads` | `int` | `1` | 须 `> 0`；透传给 `heard-onnx-helper`（`--threads` 及 `OMP_NUM_THREADS` / `ORT_INTRA_OP_NUM_THREADS` 等，保持 `ORT_INTER_OP_NUM_THREADS=1`）；1C1G VPS 推荐 `1`，多核宿主机可配 `2` |

### 2.11 `vad`（长单轨连续录音自动切分）

| YAML 路径 | 环境变量 | CLI 参数 | 类型 | 默认值 | 校验与说明 |
|---|---|---|---|---|---|
| `vad.mode` | `HEARD_VAD_MODE` | `--vad-mode` | `string` | `"auto"` | 可选 `auto`、`silero`、`ffmpeg`、`disabled`；`auto` 优先使用 `onnx.bin`（含自动探测）并自动回退 `ffmpeg` |
| `vad.min_duration` | `HEARD_VAD_MIN_DURATION` | `--vad-min-duration` | `duration` | `"20m"` | 须 `> 0`；触发 `raw_recordings` + 异步 `slice` 的最短原始单轨时长 |
| `vad.silero_threshold` | `HEARD_VAD_SILERO_THRESHOLD` | `--vad-silero-threshold` | `float64` | `0.5` | 须严格在 `(0, 1)` 之间；Silero 语音概率阈值 |
| `vad.min_gap` | `HEARD_VAD_MIN_GAP` | `--vad-min-gap` | `duration` | `"3m"` | 须 `> 0`；切分相邻独立会话的最小连续静音间隔 |
| `vad.max_episode_duration` | `HEARD_VAD_MAX_EPISODE_DURATION` | `--vad-max-episode-duration` | `duration` | `"45m"` | 须 `> 0`；单个切分会话的最大时长上限 |
| `vad.min_speech_duration` | `HEARD_VAD_MIN_SPEECH_DURATION` | `--vad-min-speech-duration` | `duration` | `"2s"` | 须 `>= 0`；保留片段所需的最短累计有效人声时长 |
| `vad.padding` | `HEARD_VAD_PADDING` | `--vad-padding` | `duration` | `"500ms"` | 须 `>= 0`；有效语音段前后保留的缓冲时长 |
| `vad.ffmpeg_noise_db` | `HEARD_VAD_FFMPEG_NOISE_DB` | `--vad-ffmpeg-noise-db` | `float64` | `-35` | 须在 `[-90, -5]` 之间；`ffmpeg silencedetect` 静音门限（dB） |
| `vad.nearfield_filter_sources` | `HEARD_VAD_NEARFIELD_FILTER_SOURCES` | `--vad-nearfield-filter-sources` | `[]string`（环境变量/CLI 逗号分隔） | `[]` | 保留给外部兼容转写端点的来源列表（默认 `[]`）；当前 `local_infer` 已彻底去 ONNX 化，与云端 OpenAI/Deepgram ASR 一样不再接收 `nearfield_filter` |

### 2.12 `voiceprint`（自闭环跨场声纹识别，按环境自动开启）

| YAML 路径 | 环境变量 | CLI 参数 | 类型 | 默认值 | 校验与说明 |
|---|---|---|---|---|---|
| `voiceprint.mode` | `HEARD_VOICEPRINT_MODE` | `--voiceprint-mode` | `string` | `"auto"` | 可选 `auto`、`cli`、`http`、`disabled`；`auto` 下优先走本地 `onnx.bin` + `onnx.speaker_model`（统一 Docker 镜像开箱即用），或显式配置外部 `voiceprint.endpoint` 时自动启用，均无时静默跳过；不再向 `local-infer` 委派声纹提取 |
| `voiceprint.endpoint` | `HEARD_VOICEPRINT_ENDPOINT` | `--voiceprint-endpoint` | `string` | `""` | 独立 HTTP Sidecar 模式必填合法 `http(s)` URL（无 query/fragment/userinfo） |
| `voiceprint.model_id` | `HEARD_VOICEPRINT_MODEL_ID` | `--voiceprint-model-id` | `string` | `""`（自动派生/回报） | 可选覆盖标识；留空时 `cnceleb_resnet34_LM.onnx` 默认映射为 `wespeaker-cnceleb-resnet34-lm-v1`（256 维，兼容历史声纹库），其他自定义 `.onnx` 取文件名或由外部 HTTP Sidecar 回报 |
| `voiceprint.high_threshold` | `HEARD_VOICEPRINT_HIGH_THRESHOLD` | `--voiceprint-high-threshold` | `float64` | `0.72` | 须在 `(0, 1]` 之间；高置信余弦相似度阈值 |
| `voiceprint.low_threshold` | `HEARD_VOICEPRINT_LOW_THRESHOLD` | `--voiceprint-low-threshold` | `float64` | `0.55` | 须 `> 0` 且 `< high_threshold`；中置信下限 |
| `voiceprint.margin` | `HEARD_VOICEPRINT_MARGIN` | `--voiceprint-margin` | `float64` | `0.08` | 须在 `[0, 1)` 之间；Top-1 与 Top-2 候选最小余弦差值 |
| `voiceprint.auto_bind_self` | `HEARD_VOICEPRINT_AUTO_BIND_SELF` | `--voiceprint-auto-bind-self` | `bool` | `true` | 单轨高置信命中本人且无 LLM 冲突时自动预绑定「我」（`verified` 仍为 `0`，可人工撤销） |
| `voiceprint.max_samples_per_speaker` | `HEARD_VOICEPRINT_MAX_SAMPLES_PER_SPEAKER` | `--voiceprint-max-samples-per-speaker` | `int` | `20` | 须 `> 0`；每人每 `model_id` 最多保留的已确认多原型样本数 |
| `voiceprint.timeout` | `HEARD_VOICEPRINT_TIMEOUT` | `--voiceprint-timeout` | `duration` | `"2m"` | 须 `> 0`；单场会议声纹批量提取超时 |

### 2.13 `pullsync.plaud`（Plaud V2 拉取同步，复用 `server.max_upload_bytes`）

| YAML 路径 | 环境变量 | CLI 参数 | 类型 | 默认值 | 校验与说明 |
|---|---|---|---|---|---|
| `pullsync.plaud.enabled` | `HEARD_PLAUD_ENABLED` | `--plaud-enabled` | `bool` | `false` | 启用 Plaud V2 定时增量同步 |
| `pullsync.plaud.api_base` | `HEARD_PLAUD_API_BASE` | `--plaud-api-base` | `string` | `"https://platform.plaud.ai/developer/api"` | 启用时须为合法 `http(s)` URL（禁 userinfo/query/fragment） |
| `pullsync.plaud.read_api_base` | `HEARD_PLAUD_READ_API_BASE` | `--plaud-read-api-base` | `string` | `""`（内部默认 `https://mcp.plaud.ai`） | 可选只读 API 地址覆盖，非空时校验同 `api_base` |
| `pullsync.plaud.refresh_url` | `HEARD_PLAUD_REFRESH_URL` | `--plaud-refresh-url` | `string` | `""` | 可选 OAuth 刷新地址覆盖，非空时校验同 `api_base` |
| `pullsync.plaud.token_file` | `HEARD_PLAUD_TOKEN_FILE` | `--plaud-token-file` | `string` | `<server.data_dir>/plaud-tokens.json` | 启用时须非空；OAuth 凭证文件（严格 `0600`，禁止软链接） |
| `pullsync.plaud.client_id` | `HEARD_PLAUD_CLIENT_ID` | `--plaud-client-id` | `string` | `""` | 可选 OAuth2 `client_id`，用于令牌文件不含 `client_id` 时自动刷新 |
| `pullsync.plaud.poll_interval` | `HEARD_PLAUD_POLL_INTERVAL` | `--plaud-poll-interval` | `duration` | `"5m"` | 须 `> 0`；独立轮询间隔 |

### 2.14 `pullsync.anker_lark`（安克录音豆 `lark-cli` 拉取同步，复用 `server.max_upload_bytes`）

| YAML 路径 | 环境变量 | CLI 参数 | 类型 | 默认值 | 校验与说明 |
|---|---|---|---|---|---|
| `pullsync.anker_lark.enabled` | `HEARD_ANKER_LARK_ENABLED` | `--anker-lark-enabled` | `bool` | `false` | 启用飞书妙记安克录音豆定时同步 |
| `pullsync.anker_lark.bin` | `HEARD_ANKER_LARK_BIN` | `--anker-lark-bin` | `string` | `"lark-cli"` | 须非空；`lark-cli` 路径 |
| `pullsync.anker_lark.profile` | `HEARD_ANKER_LARK_PROFILE` | `--anker-lark-profile` | `string` | `""` | 可选 `lark-cli` profile 名 |
| `pullsync.anker_lark.owner_ids` | `HEARD_ANKER_LARK_OWNER_IDS` | `--anker-lark-owner-ids` | `string` | `"me"` | 须非空；逗号分隔的妙记所有者 ID |
| `pullsync.anker_lark.filter_mode` | `HEARD_ANKER_LARK_FILTER_MODE` | `--anker-lark-filter-mode` | `string` | `"anker"` | 可选 `anker`、`audio_only`、`all` |
| `pullsync.anker_lark.poll_interval` | `HEARD_ANKER_LARK_POLL_INTERVAL` | `--anker-lark-poll-interval` | `duration` | `"5m"` | 须 `> 0`；独立轮询间隔 |
| `pullsync.anker_lark.command_timeout` | `HEARD_ANKER_LARK_COMMAND_TIMEOUT` | `--anker-lark-command-timeout` | `duration` | `"30s"` | 须 `> 0`；单次 `lark-cli` 命令与媒体 HEAD 请求超时 |

### 2.15 `storage`（小盘磁盘瘦身与 SQLite 在线热备份）

| YAML 路径 | 环境变量 | CLI 参数 | 类型 | 默认值 | 校验与说明 |
|---|---|---|---|---|---|
| `storage.prune_noise_after_days` | `HEARD_STORAGE_PRUNE_NOISE_AFTER_DAYS` | `--storage-prune-noise-after-days` | `int` | `0` | 须 `>= 0`；自动清理超过 N 天的 `media_or_noise` 归档音频（`0` 表示禁用定时清理，仅手动触发） |
| `storage.prune_duplicates_after_days` | `HEARD_STORAGE_PRUNE_DUPLICATES_AFTER_DAYS` | `--storage-prune-duplicates-after-days` | `int` | `0` | 须 `>= 0`；自动清理超过 N 天的已折叠重复副本归档音频（`0` 表示禁用定时清理，仅手动触发） |
| `storage.backup_dir` | `HEARD_STORAGE_BACKUP_DIR` | `--storage-backup-dir` | `string` | `<server.data_dir>/backups` | SQLite `VACUUM INTO` 热备份快照输出目录（快照文件权限 `0600`） |
| `storage.backup_interval_hours` | `HEARD_STORAGE_BACKUP_INTERVAL_HOURS` | `--storage-backup-interval-hours` | `int` | `0` | 须 `>= 0`；定时执行 SQLite 热备份的间隔小时数（`0` 表示禁用定时备份，仍可随时手动触发） |
| `storage.backup_keep_count` | `HEARD_STORAGE_BACKUP_KEEP_COUNT` | `--storage-backup-keep-count` | `int` | `7` | 须 `>= 0`；滚动保留的最新热备份份数（超出部分按最旧优先删除；`0` 表示不自动清理旧快照） |

---

## 3. 外部工具契约（Silero VAD CLI 与 ONNX Helper）

### 3.1 Silero VAD CLI 契约（`onnx.bin`）

调用命令固定为：

```bash
<onnx.bin> --input <audio_path> [--model <onnx.vad_model>] --threshold <vad.silero_threshold> --threads <onnx.threads>
```

- 注入环境变量：`OMP_NUM_THREADS=<onnx.threads>`、`OPENBLAS_NUM_THREADS=<onnx.threads>`、`MKL_NUM_THREADS=<onnx.threads>`、`NUMEXPR_NUM_THREADS=<onnx.threads>`、`VECLIB_MAXIMUM_THREADS=<onnx.threads>`、`ORT_INTRA_OP_NUM_THREADS=<onnx.threads>`、`ORT_INTER_OP_NUM_THREADS=1`（同时显式设置 `HEARD_ONNX_THREADS=<onnx.threads>`）。
- 标准输出上限 `16 MiB`，非零退出码视为失败。
- 标准输出须为以下两种 JSON 结构之一（每段支持毫秒 `start_ms`/`end_ms` 或秒级浮点 `start`/`end`）：

```json
[{"start_ms": 1200, "end_ms": 8450}, {"start_ms": 14200, "end_ms": 31000}]
```

```json
{"segments": [{"start_ms": 1200, "end_ms": 8450}, {"start_ms": 14200, "end_ms": 31000}]}
```

### 3.2 ONNX Helper 声纹提取契约（`voiceprint`）

**CLI 模式调用约定**：

```bash
<onnx.bin> embed \
  --manifest <temp_manifest.json> \
  --model <onnx.speaker_model> \
  [--model-id <voiceprint.model_id>] \
  [--vad-model <onnx.vad_model>] \
  --threads 1
```

同时注入单线程环境变量 `OMP_NUM_THREADS=1`、`ORT_INTRA_OP_NUM_THREADS=1`、`ORT_INTER_OP_NUM_THREADS=1`，标准输出上限 `16 MiB`。

**HTTP Sidecar 模式端点**：

- `GET /healthz`：健康检查（5 秒超时），返回 `{"status": "ok", "model_id": "...", "dim": 192}`；若返回 `model_id` 非空且与配置不符则判定不健康。
- `POST /embed`：请求体为与 CLI Manifest 相同的 JSON（禁止 HTTP 重定向，响应上限 `16 MiB`；自带 `heard-onnx-helper serve` 限制请求体 `<= 4 MiB`、切片 `<= 64`、总音频 `<= 3600s`）。

**请求 Manifest JSON**：

```json
{
  "slices": [
    {"speaker_label": "spk_0", "audio_path": "/tmp/heard-vp-xxx/spk_0.wav", "source_type": "offline_bean"}
  ]
}
```

**响应 JSON**（`status` 取值：`ok`、`insufficient_speech`、`low_consistency`；`vector_f32_b64` 为小端 float32 L2 归一化向量 Base64，也兼容 `vector` 浮点数组）：

```json
{
  "model_id": "campplus-v1",
  "dim": 192,
  "results": [
    {
      "speaker_label": "spk_0",
      "status": "ok",
      "vector_f32_b64": "...",
      "speech_ms": 18400,
      "window_count": 3,
      "dropped_outliers": 0,
      "quality_score": 0.91
    }
  ]
}
```

---

## 4. 全量 HTTP API 参考

除明确标注 **公开** 或 **音频 Cookie** 外，所有接口均要求请求头携带 `Authorization: Bearer <server.auth_token>`。错误统一返回 `{"error": "<message>"}`。

### 4.1 健康检查、静态页面与 Web 音频会话

| 方法与路径 | 鉴权 | 参数 / 请求体 | 响应与说明 |
|---|---|---|---|
| `GET /healthz` | 公开 | 无 | `200` `{"status":"ok"}` |
| `GET /api/v1/capabilities` | Bearer | 无 | 返回服务端版本、`max_upload_bytes`、`timezone` 及实时功能状态（`asr_configured`、`asr_backend`、`local_infer_active`、`local_infer_online`、`llm_configured`、`correction_enabled`、`embedding_configured`、`voiceprint_enabled`） |
| `GET /` | 公开 | 无 | 内嵌离线 Web 管理台首页（`index.html`，带严格 CSP 与 `nosniff` 头） |
| `GET /assets/{file...}` | 公开 | 单层文件名（禁子目录与 `index.html`） | 内嵌静态资源（`app.css`、`app.js`） |
| `POST /api/v1/web/audio-session` | Bearer | 空或 `{}` | 签发 HttpOnly/SameSite=Strict Cookie `heard_audio_session`（Path `/api/v1/`，TTL 24 小时，最多 64 个活跃会话），返回 `{"ok":true,"session_id":"...","expires_in_seconds":86400}` |
| `DELETE /api/v1/web/audio-session` | 公开 / Bearer | 可选 `?session_id=` 或 `?all=true`（无 Cookie 且带有效 Bearer 时生效） | 吊销音频会话并清除 Cookie，返回 `{"ok":true}` |

### 4.2 音频入库

| 方法与路径 | 鉴权 | 参数 / 请求体 | 响应与说明 |
|---|---|---|---|
| `POST /api/v1/ingest/upload` | Bearer | `multipart/form-data`：`meta`（JSON，上限 `1 MiB`，符合 `ingest-meta.schema.json`）+ `audio`（音频流，整请求上限 `server.max_upload_bytes`） | 新入库返回 `201 Created`，SHA-256 命中幂等去重返回 `200 OK`；返回 `{job_id, session_id, asset_id, raw_recording_id?, role, deduplicated, status}` |

### 4.3 会话、检索、逐字稿、原声流与统计

| 方法与路径 | 鉴权 | 查询参数 / 请求体 | 响应与说明 |
|---|---|---|---|
| `GET /api/v1/sessions` | Bearer | `?date=&timezone=&order=&from=&to=&source_type=&source_app=&kind=&include_noise=&include_duplicates=&tag=&limit=&cursor=`（`limit` 默认 `20`，最大 `100`） | 返回 `{sessions, next_cursor?, has_more, hidden_noise_count?, hidden_duplicate_count?}`；传 `date` 时不可与 `from`/`to` 共用，且 `order` 默认 `asc` |
| `GET /api/v1/sessions/{session_id}` | Bearer | 无 | 返回 `SessionOverview`（含 `kind`、摘要、关键结论、说话人统计、折叠关联、`echo_detected`/`echo_segments_removed`/`echo_bleed_ratio`、`audio_pruned`、`pending_drafts`）及 `audio_assets` 数组 |
| `PATCH /api/v1/sessions/{session_id}` | Bearer | JSON（上限 `256 KiB`，严禁含 `transcript`/`text` 等原始逐字稿字段）：可选 `title`、`kind`、`tags`、`summary` 或 `summary_md`（二选一）、`key_conclusions`、`undeduplicate: true` | 返回更新后的 `SessionOverview`；会话仍有活跃非声纹任务时修改 `kind`/`summary`/`key_conclusions` 返回 `409 Conflict` |
| `DELETE /api/v1/sessions/{session_id}` | Bearer | 空或 `{}` | 级联删除会话、删除不再被引用的归档原声文件，并重算相邻重复折叠关系 |
| `GET /api/v1/sessions/{session_id}/transcript` | Bearer | `?page=&from_ms=&from_seq=&page_size=`（`page_size` 限制 `200..500`，默认 `350` 字） | 返回分页逐字稿（每条含 `seq`、`speaker`、`speaker_label`、`start_ms`/`end_ms`、`start_at`/`end_at`、`text`、`raw_text?`） |
| `GET /api/v1/sessions/{session_id}/audio` | Bearer 或 `heard_audio_session` Cookie | 可选 `?asset_id=`；同时支持 `HEAD` 与 HTTP `Range` | 流式输出受 `os.OpenRoot` 沙盒约束的归档原声文件，`Cache-Control: private, no-store`；若该会话音频已被磁盘瘦身清理（`audio_pruned = 1`），返回 `410 Gone`（逐字稿与摘要仍可正常访问） |
| `GET /api/v1/search` | Bearer | 必填 `?q=`；可选 `date`、`timezone`、`from`、`to`、`source_type`、`source_app`、`speaker`、`kind`、`include_noise`、`include_duplicates`、`limit`（HTTP 接口默认 `20`，最大 `100`） | 全文（FTS5）+ 语义（内存余弦）RRF 融合检索，返回 `{results, total, hidden_noise_count?, hidden_duplicate_count?}` |
| `GET /api/v1/stats` | Bearer | `?granularity=` 或 `?period=`（自然周期 `day` / `week` / `month`、滚动窗口 `24h` / `7d` / `30d` 或 `custom`，默认 `week`），`&timezone=&from=&to=&include_noise=&include_duplicates=` | 返回周期结构化语音统计（总时长、会话数、`by_kind`、`by_source_type`、`by_source_app`、本人/远端占比、轮次、高频标签、隐藏计数） |

### 4.4 说话人、声纹与草稿审阅

| 方法与路径 | 鉴权 | 参数 / 请求体 | 响应与说明 |
|---|---|---|---|
| `PUT /api/v1/sessions/{session_id}/speakers/{speaker_label}` | Bearer | JSON（上限 `64 KiB`）：可选 `display_name`、`speaker_id`、`mark_self: true`、`unbind: true` | 绑定、新建、标为本人或解绑该会话说话人，同时管理对应声纹样本（已确认样本入库或撤销）并按需触发历史追认 |
| `GET /api/v1/speakers` | Bearer | 无 | 返回 `{speakers: [...]}`，含是否本人、会话数、已确认声纹数与按来源分布 |
| `PATCH /api/v1/speakers/{speaker_id}` | Bearer | JSON（上限 `64 KiB`）：可选 `display_name`、`notes` | 更新全局说话人姓名或备注 |
| `POST /api/v1/speakers/{speaker_id}/merge` | Bearer | JSON：`{"source_speaker_id": "..."}` | 将 `source_speaker_id` 的会话归属与声纹样本合并到目标 `{speaker_id}` 并删除源记录 |
| `GET /api/v1/speakers/{speaker_id}/embeddings` | Bearer | 无 | 返回 `{embeddings: [...]}`，列出该说话人的声纹样本元信息（不含原始向量字节） |
| `DELETE /api/v1/voiceprint/embeddings/{embedding_id}` | Bearer | 空或 `{}` | 删除并撤销该声纹样本（写入 `voiceprint_revocations` 防自动重新入库） |
| `GET /api/v1/voiceprint/status` | Bearer | 无 | 返回声纹启用状态、模式、`model_id`、Extractor 健康检查、已确认/未匹配样本数、待回填会话数与活跃/失败任务数 |
| `POST /api/v1/voiceprint/backfill` | Bearer | 空或 `{"force": true/false}` | 为历史已完成非杂音会话派发 `voiceprint` 任务，`force: true` 时强制重算 |
| `GET /api/v1/drafts` | Bearer | 可选 `?session_id=&status=`（`pending_review` / `approved` / `rejected`） | 返回 `{drafts: [...]}`（含 `voiceprint` 置信度、冲突提示、候选列表与试听时间段元数据） |
| `POST /api/v1/drafts/{draft_id}/approve` | Bearer | 空或 `{}` | 批准并应用单条待审草稿（`rename_speaker` 批准后会把该样本升级为 `verified=1` 并触发历史追认） |
| `POST /api/v1/drafts/{draft_id}/reject` | Bearer | 空或 `{}` | 拒绝单条待审草稿（同会话同标签后续不会重复生成相同建议） |
| `POST /api/v1/drafts/batch-review` | Bearer | JSON：`{"draft_ids": ["..."], "action": "approve" \| "reject"}` | 批量审批草稿，返回 `{action, processed, drafts, failed?, retroactive_drafts_created?}` |

### 4.5 热词表、任务队列与硬件 PullSync

| 方法与路径 | 鉴权 | 参数 / 请求体 | 响应与说明 |
|---|---|---|---|
| `GET /api/v1/hotwords` | Bearer | 无 | 返回 `{hotwords: [{term, created_at}, ...]}` |
| `POST /api/v1/hotwords` | Bearer | JSON（上限 `128 KiB`）：`{"terms": ["..."]}` | 批量添加个人 ASR 热词（去空白去重） |
| `DELETE /api/v1/hotwords` | Bearer | JSON（上限 `128 KiB`）：`{"terms": ["..."]}` | 批量删除热词 |
| `GET /api/v1/jobs` | Bearer | 可选 `?status=`（`queued` / `processing` / `done` / `failed`）、`&limit=`（默认 `50`，最大 `200`） | 返回 `{jobs: [...]}` |
| `GET /api/v1/jobs/{job_id}` | Bearer | 无 | 返回单条 `Job` 详情（含 `job_type`、`status`、`stage`、`attempts`、`last_error` 以及关联会话的 `echo_detected`/`echo_segments_removed`/`echo_bleed_ratio`） |
| `POST /api/v1/jobs/{job_id}/retry` | Bearer | 空或 `{}` | 重新入队失败任务 |
| `GET /api/v1/ops/storage` | Bearer | 无 | 返回归档磁盘按类别占用分布（`normal` / `media_or_noise` / `folded_duplicate` 各自的文件数、未清理会话数与字节数，以及 `pruned_sessions` 计数） |
| `POST /api/v1/ops/storage/prune` | Bearer | JSON：`{"categories": ["media_or_noise" \| "folded_duplicate"], "older_than_days": 0}`（拒绝 `normal`） | 删除选定类别独享的归档 `.ogg` 音频并标记 `audio_pruned = 1`，完整保留会话元数据、逐字稿、AI 摘要与语义向量 |
| `GET /api/v1/ops/backups` | Bearer | 无 | 列出 `storage.backup_dir` 下的最新 SQLite 热备份快照清单（文件名、字节大小、创建时间） |
| `POST /api/v1/ops/backup` | Bearer | 空或 `{}` | 立即触发一次 WAL 模式 `VACUUM INTO` 在线热备份，强制 `0600` 权限与 `PRAGMA integrity_check` 校验，并按 `storage.backup_keep_count` 执行 N 份滚动清理 |
| `GET /api/v1/pullsync/status` | Bearer | 无 | 返回 `plaud` 与 `anker_lark` 启用状态、轮询周期、游标、上次同步时间、脱敏报错、退避状态、Plaud 令牌摘要与 `lark-cli` 检查结果 |
| `POST /api/v1/pullsync/{source}/sync` | Bearer | 空或 `{}`；`{source}` 为 `plaud` 或 `anker_lark` | 手动触发一次增量同步（每源互斥锁防重入）；未启用返回 `409`，未知源返回 `404`，上游失败返回 `502` |
| `POST /api/v1/pullsync/plaud/token` | Bearer | Plaud OAuth JSON（上限 `64 KiB`） | 校验并以 `0600` 原子写入 `token_file`，仅返回脱敏后的 `PlaudTokenStatus` |

---

## 5. Streamable HTTP MCP 端点与工具速查

- **端点**：`/mcp`（标准 Streamable HTTP 协议，支持 `POST` / `GET` / `DELETE`），强制 `Authorization: Bearer <server.auth_token>`。
- **实现信息**：`ServerName: "heard"`，`ServerVersion: "0.1.7"`，会话超时 `30m`，已关闭本地 Host 限制以适配反代与容器访问。
- **内置 7 个工具**（详细字段与 `propose_edit` payload 约束见 [contracts/mcp-tools.md](../../../contracts/mcp-tools.md)）：

| 工具名 | 只读 | 说明与关键参数 |
|---|---|---|
| `search_memories` | 是 | 全文 + 语义混合检索；`query`（必填），可选 `date`/`timezone`/`from`/`to`/`source_type`/`source_app`/`speaker`/`kind`/`include_noise`/`include_duplicates`/`limit`（默认 `10`，最大 `100`） |
| `list_sessions` | 是 | 会话列表与单日时间轴；可选 `date`/`timezone`/`order`/`from`/`to`/`source_type`/`source_app`/`kind`/`include_noise`/`include_duplicates`/`tag`/`limit`（默认 `20`，最大 `100`）/`cursor` |
| `get_session_overview` | 是 | 单条会话概览、摘要、关键结论、说话人统计、折叠关联与最近最多 20 条待审草稿；必填 `session_id` |
| `get_transcript_page` | 是 | 逐字稿分页（`200..500` 字/页，默认 `350`）；必填 `session_id`，可选 `page`、`from_ms`、`from_seq`、`page_size`（每条含 `seq` 及绝对时间戳 `start_at`/`end_at`） |
| `get_voice_stats` | 是 | 结构化语音统计；必填 `period`（`day`/`week`/`month`/`custom`），可选 `from`/`to`/`include_noise`/`include_duplicates` |
| `propose_edit` | 否 | 生成 `pending_review` 待审草稿（不改原始逐字稿）；必填 `session_id`、`edit_type`（`rename_speaker`/`update_summary`/`update_title`）、`payload`、`reason` |
| `manage_hotwords` | 否 | 查看或原子增删个人 ASR 热词（先删后增）；可选 `add`、`delete` |
