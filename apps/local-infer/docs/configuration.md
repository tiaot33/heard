# 配置与 HTTP 接口参考

本文档仅描述 `heard-local-infer` 自身的命令行参数、配置项、环境变量与 HTTP 契约。若要配置 `apps/server`（`apps/server/config.yaml` 中的 `asr.*`）指向本节点，请参见 [使用与部署操作指南](usage.md#如何零代码接入-appsserver)。

---

## 配置优先级与校验规则

配置项按以下优先级从高到低合并：

1. **命令行参数**（`--config`、`--listen-addr`、`--preload`、`--idle-unload-sec`、`--log-level`）
2. **环境变量**（`LOCAL_INFER_*`；ONNX Runtime 动态库路径支持 `ORT_DYLIB_PATH`；模型下载源与缓存读取标准系统环境变量 `HF_ENDPOINT`、`HF_TOKEN`、`HF_HUB_CACHE`、`HF_HOME`）
3. **YAML 配置文件**（优先 `--config` / `LOCAL_INFER_CONFIG`；均未设置时自动按序探测 `./config.yaml` 与 `~/.config/heard-local-infer/config.yaml`；若均不存在则使用内置默认值零配置启动）
4. **内置默认值**

布尔型环境变量（`LOCAL_INFER_PRELOAD`、`LOCAL_INFER_AUTO_DOWNLOAD`）支持不区分大小写的 `true` / `false` / `1` / `0` / `yes` / `no` / `on` / `off`。

**启动校验（Fail-Fast，退出码 `2`）**：在绑定 TCP 端口前完成全部配置解析与校验；出现以下任一错误时，进程立即向 `stderr` 输出诊断信息并以**退出码 `2`** 退出：
- 显式指定的 YAML 配置文件不存在或无法读取；
- YAML 语法错误，或出现任何未定义的顶层/嵌套键名（`deny_unknown_fields`）；
- `LOCAL_INFER_*` 环境变量无法解析为目标类型（整数、布尔值或合法 `diarize_method`）；
- `server.listen_addr` 非合法 `host:port` 地址，或绑定**非回环地址**（如 `0.0.0.0:8090`、Tailscale IP）且 `auth.api_key` 为空；
- 任何必填字符串为空，或数值配置为 `NaN`、`Inf`、负数或超出合法区间（如 `max_upload_bytes == 0`、`nearfield_keep_db > nearfield_anchor_db`），或 `HF_ENDPOINT` 不以 `http://` / `https://` 开头。

---

## 命令行参数

| 参数 | 类型 | 说明 |
|---|---|---|
| `--config <PATH>` | 文件路径 | YAML 配置文件路径（未传时读取 `LOCAL_INFER_CONFIG`，再自动探测 `./config.yaml` 与 `~/.config/heard-local-infer/config.yaml`） |
| `--listen-addr <ADDR>` | 字符串 | 覆盖 `server.listen_addr`（`host:port` 或 `[ipv6]:port`，如 `127.0.0.1:8090`；端口 `0` 表示临时空闲端口） |
| `--preload [<true\|false>]` | 布尔值 | 覆盖 `server.preload`；单独传 `--preload` 等价于 `--preload true` |
| `--idle-unload-sec <SEC>` | `u64` | 覆盖 `server.idle_unload_sec`；`0` 表示禁用空闲自动卸载 |
| `--log-level <LEVEL>` | 字符串 | 覆盖 `server.log_level`（`trace` \| `debug` \| `info` \| `warn` \| `error`） |
| `-V`, `--version` | — | 打印版本号并退出 |
| `-h`, `--help` | — | 打印命令行帮助并退出 |

---

## 配置项与环境变量清单

### 配置文件定位

| YAML 键 | 环境变量 | 类型 | 默认值 | 说明 |
|---|---|---|---|---|
| —（见 `--config`） | `LOCAL_INFER_CONFIG` | `path?` | `null` | YAML 配置文件路径；优先级低于 `--config` |

### `server` 段（`heard-local-infer` 自身 HTTP 服务设置）

| YAML 键 | 环境变量 | 类型 | 默认值 | 取值约束与说明 |
|---|---|---|---|---|
| `server.listen_addr` | `LOCAL_INFER_LISTEN_ADDR` | `string` | `"127.0.0.1:8090"` | `host:port` 或 `[ipv6]:port`（与 `apps/server` 对齐）；回环地址支持免 `api_key` 零配置启动，非回环地址强制要求 `auth.api_key` |
| `server.temp_dir` | `LOCAL_INFER_TEMP_DIR` | `path` | `<cache_dir>/../tmp` | 实例启动时在此目录下建带独占 OS 文件锁的 `inst-<uuid>/`（`0700`），每请求再建独立 `req-<uuid>/`（`0700`），请求完成或异常退出无条件删除；启动时仅清扫无锁的崩溃残留目录，多实例共存互不干扰 |
| `server.max_upload_bytes` | `LOCAL_INFER_MAX_UPLOAD_BYTES` | `u64` | `536870912`（512 MiB） | `> 0`；对 `Content-Length` 与实际流式字节数同时生效，超出返回 `413` |
| `server.upload_timeout_sec` | `LOCAL_INFER_UPLOAD_TIMEOUT_SEC` | `u64` | `120` | `> 0`；上传流超时返回 `408`；同时作为异步 `ffmpeg` 解码超时（超时返回 `500`） |
| `server.max_queue_size` | `LOCAL_INFER_MAX_QUEUE_SIZE` | `usize` | `1` | `>= 0`；FIFO 等待槽位数。底层固定单槽串行，前置总准入上限为 `1 + max_queue_size`，超限在收流前即返回 `503` |
| `server.ffmpeg_bin` | `LOCAL_INFER_FFMPEG_BIN` | `string` | `"ffmpeg"` | 非空；压缩音频与非 16 kHz WAV 回退解码器名称或绝对路径 |
| `server.preload` | `LOCAL_INFER_PRELOAD` | `bool` | `false` | 默认按需懒加载；设为 `true` 时在启动阶段预先核验/下载 `crispasr` 与 GGUF 资产（非 `vibevoice` 后端会提前拉起托管的 `crispasr --server`） |
| `server.idle_unload_sec` | `LOCAL_INFER_IDLE_UNLOAD_SEC` | `u64` | `180` | 闲置满 N 秒（默认 3 分钟）无活跃任务时，强杀回收托管的 `crispasr --server`（16 kHz 后端）并释放缓存的 ONNX 会话（Silero VAD / WeSpeaker）；设为 `0` 表示永不自动卸载。`vibevoice` CLI 子进程每次请求结束即自动退出归还全部内存 |
| `server.log_level` | `LOCAL_INFER_LOG_LEVEL` | `string` | `"info"` | `trace` \| `debug` \| `info` \| `warn` \| `error`（不区分大小写） |

### `auth` 段

| YAML 键 | 环境变量 | 类型 | 默认值 | 取值约束与说明 |
|---|---|---|---|---|
| `auth.api_key` | `LOCAL_INFER_API_KEY` | `string` | `""` | 回环地址（`127.0.0.1` / `::1` / `localhost`）留空时免鉴权；绑定非回环地址时**必填**（启动阶段强校验，对双端 SHA-256 摘要执行常量时间比对） |

### `models` 段

| YAML 键 | 环境变量 | 类型 | 默认值 | 取值约束与说明 |
|---|---|---|---|---|
| `models.cache_dir` | `LOCAL_INFER_CACHE_DIR` | `path` | `~/.cache/heard-local-infer/models` | GGUF / ONNX 模型缓存目录（未设 `HOME`/`USERPROFILE` 时在 Windows 回退到 `%LOCALAPPDATA%\heard-local-infer\models`，再回退到 `.heard-local-infer-cache/models`） |
| `models.crispasr_bin` | `LOCAL_INFER_CRISPASR_BIN` | `path?` | `null` | 显式指定官方预编译 `crispasr`（`v0.8.61`）可执行文件路径；未设时依次搜索 `<exe>/crispasr`、`<exe>/bin/crispasr`、`<cache_dir>/../crispasr/v0.8.61/...`、`PATH`，缺失且 `auto_download=true` 时自动从 GitHub Releases 拉取官方预编译包 |
| `models.native_lib_dir` | `LOCAL_INFER_NATIVE_LIB_DIR` | `path?` | `null` | 可选；ONNX Runtime 动态库（`libonnxruntime.{dylib,so}` / `onnxruntime.dll`）所在目录 |
| `models.auto_download` | `LOCAL_INFER_AUTO_DOWNLOAD` | `bool` | `true` | 本地缺失 `crispasr`、GGUF、ONNX 或 ONNX Runtime 时是否自动纯 HTTP 下载并原子落盘（若显式设置了 `crispasr_bin` / `*_path` 且不存在，不会触发自动下载） |
| —（仅环境变量） | `HF_ENDPOINT` | `string` | `"https://huggingface.co"` | 模型下载源地址，必须以 `http://` 或 `https://` 开头；以 `https://` 开头时会先探测本地 HF 缓存（`HF_HUB_CACHE` → `$HF_HOME/hub` → `~/.cache/huggingface/hub`）复用 |
| —（仅环境变量） | `HF_TOKEN` | `string?` | `null` | 可选 HuggingFace Bearer 访问令牌 |
| —（仅环境变量） | `LOCAL_INFER_CRISPASR_RELEASE_BASE_URL` | `string` | `https://github.com/CrispStrobe/CrispASR/releases/download/v0.8.61` | 可选；覆盖自动下载官方 `crispasr` 预编译压缩包的基址（便于内网镜像） |
| —（仅环境变量） | `ORT_DYLIB_PATH` | `path?` | `null` | 可选；显式指定 `libonnxruntime.{dylib,so}` / `onnxruntime.dll` 路径（未设时自动搜索 `native_lib_dir`、`<exe>/lib`、`<cache_dir>/../native/onnxruntime-*` 与系统路径，缺失且 `auto_download=true` 时自动拉取官方 MIT ONNX Runtime `v1.22.0`） |
| —（仅环境变量） | `LOCAL_INFER_ORT_RELEASE_BASE_URL` | `string` | `https://github.com/microsoft/onnxruntime/releases/download/v1.22.0` | 可选；覆盖自动下载 ONNX Runtime 共享库压缩包的基址 |
| `models.backend` | `LOCAL_INFER_BACKEND` | `string` | `"vibevoice"` | CrispASR ASR 后端标识（默认 `vibevoice` 走 CLI 模式以规避 `v0.8.61 --server` 16 kHz → 24 kHz 1.5× 加速 Bug；其他 16 kHz 后端如 `qwen3`、`firered-asr`、`parakeet` 走托管 `crispasr --server` 进程） |
| `models.threads` | `LOCAL_INFER_THREADS` | `i32` | `0` | `>= 0`；`0` 使用 `crispasr` 默认线程数 |
| `models.model_repo` | — | `string` | `"cstr/vibevoice-asr-GGUF"` | 主 ASR 模型 HuggingFace 仓库（默认 VibeVoice-ASR 为 MIT 许可证） |
| `models.model_file` | `LOCAL_INFER_MODEL_FILE` | `string` | `"vibevoice-asr-q4_k.gguf"` | 主 ASR GGUF 文件名；默认 `Q4_K_M`（约 4.6 GB，适合 16–32 GB 机器），内存充裕可切 `vibevoice-asr-q8_0.gguf` |
| `models.model_path` | `LOCAL_INFER_MODEL_PATH` | `path?` | `null` | 显式覆盖本地主 ASR GGUF 文件路径（跳过缓存与自动下载，强校验 GGUF 头） |
| `models.aligner_repo` | — | `string` | `"cstr/qwen3-forced-aligner-0.6b-GGUF"` | 可选词级对齐器仓库（Apache-2.0） |
| `models.aligner_file` | `LOCAL_INFER_ALIGNER_FILE` | `string` | `"qwen3-forced-aligner-0.6b-q4_k.gguf"` | 可选词级对齐器 GGUF 文件名（约 504 MB）；设为 `""` 空字符串（且未设 `aligner_model_path`）即可完全关闭 `--align-only` 词级对齐，仅输出段级时间戳 |
| `models.aligner_model_path` | `LOCAL_INFER_ALIGNER_MODEL_PATH` | `path?` | `null` | 显式覆盖本地词级对齐器 GGUF 文件路径 |
| `models.diarize_method` | `LOCAL_INFER_DIARIZE_METHOD` | `string` | `"native"` | 场内说话人分离策略：`native`（默认，VibeVoice 原生单遍分离，**MIT**）、`foxnose`（WeSpeaker 谱聚类，依赖 `wespeaker-resnet34-lm.gguf`，**CC-BY-4.0**）、`sortformer`（Nemotron-3-Diarization，**OpenMDW-1.1**） |
| `models.vad_repo` | — | `string` | `"onnx-community/silero-vad"` | Silero VAD ONNX 仓库（MIT） |
| `models.vad_file` | — | `string` | `"silero_vad.onnx"` | 本地缓存文件名（上游远端路径为 `onnx/model.onnx`） |
| `models.vad_path` | `LOCAL_INFER_VAD_PATH` | `path?` | `null` | 显式覆盖本地 Silero VAD ONNX 模型路径 |
| `models.voiceprint_model_id` | `LOCAL_INFER_VOICEPRINT_MODEL_ID` | `string` | `"wespeaker-cnceleb-resnet34-lm-v1"` | Apache-2.0 WeSpeaker 声纹模型稳定标识（随 `/healthz` 返回） |
| `models.voiceprint_repo` | — | `string` | `"Wespeaker/wespeaker-cnceleb-resnet34-LM"` | WeSpeaker 声纹 ONNX 仓库 |
| `models.voiceprint_file` | — | `string` | `"cnceleb_resnet34_LM.onnx"` | WeSpeaker 声纹 ONNX 文件名 |
| `models.voiceprint_path` | `LOCAL_INFER_VOICEPRINT_PATH` | `path?` | `null` | 显式覆盖本地声纹 ONNX 模型路径 |

### `pipeline` 段（仅 YAML 配置）

| YAML 键 | 类型 | 默认值 | 合法区间 | 说明 |
|---|---|---:|---|---|
| `pipeline.vad_threshold` | `f64` | `0.5` | `[0.01, 0.99]` | Silero ONNX VAD 语音激活概率阈值 |
| `pipeline.vad_min_speech_ms` | `i32` | `150` | `>= 0` | 最短保留语音段（毫秒） |
| `pipeline.vad_min_silence_ms` | `i32` | `800` | `>= 0` | 触发切段的静音持续时长（毫秒） |
| `pipeline.vad_speech_pad_ms` | `i32` | `200` | `>= 0` | 语音段前后填充时长（毫秒） |
| `pipeline.nearfield_filter_mode` | `string` | `"request"` | `request` \| `always` \| `off`（不区分大小写） | 纯声学双门限近场锚定过滤模式：`request` 遵循请求表单 `nearfield_filter`（缺省关闭）；`always` 强制开启；`off` 强制关闭 |
| `pipeline.nearfield_anchor_db` | `f64` | `-24.0` | `[-80.0, 0.0]` | 近场高阈值锚点线（50 ms 帧第 90 百分位响度 dBFS）；达到该响度的语音段直接保留 |
| `pipeline.nearfield_anchor_min_ms` | `i32` | `400` | `>= 0` | 锚点触发对话激活窗口所需的累计达标（`frame_db >= nearfield_anchor_db`）帧时长（毫秒，不含静音 padding，防瞬态碰麦/衣领摩擦误开窗） |
| `pipeline.nearfield_keep_db` | `f64` | `-34.0` | `[-90.0, 0.0]` 且 `<= nearfield_anchor_db` | 落在任一锚点激活窗口内的对话保留低阈值（50 ms 帧 P90 dBFS） |
| `pipeline.nearfield_window_sec` | `f64` | `45.0` | `[0.0, 600.0]` | 每个合格近场锚点前后延展的对话激活窗口半径（`±秒`） |

---

## HTTP 接口契约

### `GET /healthz`

- **鉴权**：无（不阻塞于推理锁，可供容器 `HEALTHCHECK` 与本地探针随时调用）。
- **响应（`200 OK`，`application/json`）**：
  ```json
  {
    "service": "heard-local-infer",
    "status": "ok",
    "device": "metal",
    "asr_backend": "crispasr/vibevoice/vibevoice-asr-q4_k.gguf",
    "diarizer_backend": "crispasr/native",
    "vad_backend": "onnx/silero_vad.onnx",
    "aligner_backend": "crispasr/qwen3-forced-aligner-0.6b-q4_k.gguf",
    "models_loaded": false,
    "active_jobs": 0,
    "queued_jobs": 0,
    "max_queue_size": 1,
    "voiceprint_model_id": "wespeaker-cnceleb-resnet34-lm-v1",
    "voiceprint_dim": 256
  }
  ```
- **字段说明**：
  - `service`：固定身份标识 `"heard-local-infer"`，供 `apps/server` 自动探测 `127.0.0.1:8090/healthz` 时校验；
  - `asr_backend` / `diarizer_backend` / `vad_backend` / `aligner_backend`：当前配置的后端与模型标识（禁用词级对齐时省略 `aligner_backend`）；
  - `models_loaded`：是否有托管的 `crispasr --server` 进程或 ONNX 会话处于活跃常驻状态（`vibevoice` CLI 子进程每次请求结束即自动退出归还内存）；
  - `active_jobs` / `queued_jobs`：当前正在执行与在 FIFO 队列中等待的请求数；
  - `voiceprint_model_id` / `voiceprint_dim`：当前配置的声纹模型标识与向量维度。

---

### `POST /v1/audio/transcriptions`

- **鉴权**：请求头 `Authorization: Bearer <auth.api_key>`（Scheme 不区分大小写；回环免密模式跳过）。
- **请求体**：`Content-Type: multipart/form-data`，单个文本字段上限 `64 KiB`：

  | 字段名 | 必填 | 说明 |
  |---|---|---|
  | `file` | 是 | 音频二进制流（不可重复提交、不可为 0 字节）。支持 7 种格式：`wav`、`ogg`、`opus`、`webm`、`m4a`、`mp3`、`flac`（同时校验扩展名与 MIME；兼容 Go 标准库默认的 `application/octet-stream` 或省略 MIME + 合法扩展名；`ogg`/`webm` 与 `opus` 扩展名/MIME 互认，其他冲突返回 `415`） |
  | `model` | 是 | 非空字符串。本节点仅校验非空并始终使用已配置的 CrispASR 后端（接入 `apps/server` 时推荐填 `local-asr-diarize`） |
  | `response_format` | 否 | **仅支持两种值**：`verbose_json`（留空或省略时的默认值，响应省略 `segments[].speaker`）或 `diarized_json`（输出归一化后的 `spk_0`、`spk_1`……）。传 `json`、`text`、`srt`、`vtt` 等其他非空值均返回 `400` |
  | `language` | 否 | 语言代码（如 `zh`、`en`，内部将 `_` 规范化为 `-`）；留空或传 `auto` 表示自动检测 |
  | `prompt` | 否 | 热词提示串。多行（`>= 2` 非空行）时按行切分，保留词内 `,` / `;`；单行时按未加引号且未转义的 `,` `，` `、` `;` `；` 切分（支持 `"Acme, Inc."` 引号与 `\,` / `\;` 转义）；剥离控制字符与 `<\|...\|>` 特殊标记，ASCII 忽略大小写 / CJK 精确去重，上限 **≤ 256 词且 ≤ 4096 字符**。`vibevoice` 后端通过 `--context` 注入，16 kHz 后端经 `--server` 透传 |
  | `nearfield_filter` | 否 | 是否对本请求启用纯声学双门限近场锚定过滤（支持不区分大小写的 `true`/`false`/`1`/`0`/`yes`/`no`/`on`/`off`，留空视作未传，其他非空值返回 `400`）；在 `pipeline.nearfield_filter_mode = "request"` 时生效，对完整音频跑完转写后仅按近场区间过滤分段（严禁 `atrim + concat` 拼接静音破坏真实时间轴） |

  未列出的其他表单字段会被忽略（仍受单字段 64 KiB 与总请求 `max_upload_bytes` 约束）。

- **成功响应（`200 OK`，`application/json`）**：
  ```json
  {
    "text": "我们先过一下 CoreAudio 接口定义。同意。",
    "duration": 6.42,
    "segments": [
      {
        "start": 0.24,
        "end": 3.85,
        "speaker": "spk_0",
        "text": "我们先过一下 CoreAudio 接口定义。",
        "words": [
          { "word": "我们", "start": 0.24, "end": 0.62 },
          { "word": "先过一下", "start": 0.64, "end": 1.48 },
          { "word": "CoreAudio", "start": 1.52, "end": 2.34 },
          { "word": "接口定义。", "start": 2.36, "end": 3.85 }
        ]
      },
      {
        "start": 4.02,
        "end": 4.46,
        "speaker": "spk_1",
        "text": "同意。",
        "words": [
          { "word": "同意。", "start": 4.02, "end": 4.46 }
        ]
      }
    ]
  }
  ```
  - **响应不变量**：
    - 所有数值严格有限（无 `NaN` / `Inf`）；
    - `duration`、`start`、`end` 单位为秒并保留至毫秒精度（3 位小数），`0.0 <= start <= end <= duration`，`segments` 按 `start` 单调非降排列；
    - `words` 为可选字段（仅在配置了词级对齐器且对齐成功时输出，字段与 OpenAI `verbose_json` 兼容：`{word, start, end}` 秒级浮点数，严格单调非降且位于段内）。遇到占位符段（如 `[Hard Speech]`、`[Environmental Sounds]`）或对齐器 `RC=10` 退出时自动无损省略该段 `words`、完整保留段级时间戳与原文，绝不让整场转写失败；
    - `diarized_json` 模式下 `speaker`（无论上游输出 `"Speaker 0"` 还是 `"A"`/`"B"`）统一按首次出场顺序规范化为 `spk_0, spk_1, ...`；`verbose_json` 模式下省略 `speaker` 字段；
    - 全静音或无有效人声返回 `{"text": "", "duration": <sec>, "segments": []}`。

- **错误响应格式（OpenAI 兼容信封）**：
  所有非 `200` 响应均返回 `application/json`：
  ```json
  {
    "error": {
      "message": "inference worker and queue are saturated; retry after backoff",
      "type": "server_busy"
    }
  }
  ```

- **错误状态码、`error.type` 与 `apps/server` 重试行为**：

  | HTTP 状态码 | `error.type` | 触发条件 | 额外响应头 | `apps/server` `IsRetryable()` |
  |---:|---|---|---|---|
  | `400 Bad Request` | `invalid_request_error` | 缺 `file` 或 `model`、重复 `file`、单文本字段超 64 KiB、畸形 `Content-Length` 或畸形 multipart 流、0 字节文件、音频头损坏/解码失败、不支持的 `response_format` 或语言代码 | — | `false`（不重试） |
  | `401 Unauthorized` | `authentication_error` | 缺少 `Authorization` 头、非 `Bearer` 方案或密钥不匹配 | — | `false`（不重试） |
  | `408 Request Timeout` | `request_timeout` | multipart 上传流总耗时超过 `server.upload_timeout_sec` | — | `true`（可重试） |
  | `413 Payload Too Large` | `invalid_request_error` | `Content-Length` 或实际流式字节数超过 `server.max_upload_bytes`，**或解码后的 16 kHz PCM 时长超过 6 小时硬上限** | — | `false`（不重试） |
  | `415 Unsupported Media Type` | `invalid_request_error` | 请求 `Content-Type` 非 `multipart/form-data`，或上传文件扩展名 / MIME 不属于 7 种支持格式或彼此冲突 | — | `false`（不重试） |
  | `499 Client Closed Request` | `client_closed_request` | 仅当客户端在上传、FIFO 排队、晋升瞬间、异步 `ffmpeg` 解码或推理途中主动断开 TCP 连接时返回 | — | 客户端已断连 |
  | `500 Internal Server Error` | `server_error` | 缺少 `ffmpeg`、异步 `ffmpeg` 解码超时、`crispasr` / 模型 / ONNX Runtime 下载或运行失败、子进程异常退出 | — | `true`（退避重试） |
  | `503 Service Unavailable` | `server_busy` / `server_shutting_down` | 已达前置总准入上限（`1 + max_queue_size`），**或服务正在优雅停机（`SIGTERM`/Ctrl-C，绝不返回 `499`）** | `Retry-After: 5` | `true`（退避重试） |

---

### `POST /v1/audio/vad`

基于 Rust `ort`（`load-dynamic` 动态加载 ONNX Runtime）+ MIT `silero_vad.onnx` 提供常驻内存受控（5 分钟窗口 + 2 秒重叠流式分块解码，绕过 6 小时单次上限，8–24 小时 `.ogg` 峰值 RSS `< 256 MiB`）的长录音人声区间检测。

- **鉴权**：与 `/v1/audio/transcriptions` 一致（非回环模式校验 `Authorization: Bearer <auth.api_key>`，回环免密模式跳过）。
- **请求体**：`Content-Type: multipart/form-data`：
  - `file`（必填）：待检测音频文件（支持 `wav`/`ogg`/`opus`/`webm`/`m4a`/`mp3`/`flac`）；
  - `threshold`（可选）：有限浮点数，严格位于 `(0, 1)`，缺省使用 `pipeline.vad_threshold`（非法值返回 `400`）；
  - `nearfield_filter`（可选）：布尔字符串（不区分大小写的 `true`/`false`/`1`/`0`/`yes`/`no`/`on`/`off`，留空视作未传，非法非空值返回 `400`）；启用时在 5 分钟流式分块回调内即时统计每段 `p90_db`，并在全片结束后跨分块边界统一执行双门限近场锚定过滤再拼接输出。
- **响应（`200 OK`，`application/json`）**：
  ```json
  {
    "segments": [
      { "start_ms": 0, "end_ms": 1250 },
      { "start_ms": 4820, "end_ms": 9610 }
    ]
  }
  ```

---

### `POST /v1/audio/speaker-embeddings`

基于 Rust 原生 `ort`（`load-dynamic` 动态加载 ONNX Runtime）+ Apache-2.0 `WeSpeaker` ONNX 模型提供无状态声纹向量提取，与 `apps/server` 的 `HTTPExtractor` 共享同一 multipart 字节流契约。首次请求按需原子下载并懒加载，随 `server.idle_unload_sec` 自动释放 ONNX 会话。

- **鉴权**：与 `/v1/audio/transcriptions` 一致。
- **请求体**：`Content-Type: multipart/form-data`：
  - `meta`（必填，JSON，上限 `256 KiB`）：`{"slices":[{"speaker_label":"spk_0","field":"file_0","source_type":"desktop_macos"}]}`（最多 `64` 条；`0` 条、`> 64` 条或格式非法返回 `400`）；
  - `file_0`, `file_1`, ...（必填二进制分片）：与 `meta.slices[].field` 一一对应的音频切片字节流（`.ogg`/`.wav`/`.webm` 等，经 `ffmpeg` 或原生 WAV 解码为 16 kHz mono）。
- **处理流水线**：自动识别 ONNX 输入维度（3D Kaldi 80 维 Fbank `[1, T, 80]` / `[1, 80, T]` 或 2D 原始 16 kHz 波形 `[1, N]`）→ 复用 Silero ONNX VAD 提纯人声 → `> 12s` 拆 `3..5` 个 `6..10s` 子窗 → 离群窗剔除 → L2 归一化与质量分。
- **响应（`200 OK`，`application/json`）**：
  ```json
  {
    "model_id": "wespeaker-cnceleb-resnet34-lm-v1",
    "dim": 256,
    "results": [
      {
        "speaker_label": "spk_0",
        "status": "ok",
        "vector_f32_b64": "<little-endian f32 base64>",
        "speech_ms": 12000,
        "window_count": 3,
        "dropped_outliers": 0,
        "quality_score": 0.85
      }
    ]
  }
  ```
