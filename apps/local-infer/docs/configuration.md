# 配置与 HTTP 接口参考

---

## 配置优先级与校验规则

配置项按以下优先级从高到低合并：

1. **命令行参数**（`--config`、`--host`、`--port`、`--preload`、`--idle-unload-sec`、`--log-level`）
2. **`LOCAL_INFER_*` 与标准系统环境变量**（模型下载源与鉴权直接读取系统环境变量 `HF_ENDPOINT` 与 `HF_TOKEN`；原生库路径额外回退读取 `TRANSCRIBE_LIBRARY`）
3. **YAML 配置文件**（通过 `--config` 或 `LOCAL_INFER_CONFIG` 指定）
4. **内置默认值**

**启动校验（Fail-Fast）**：存在以下任一情况时，进程在绑定端口前立即向 `stderr` 输出错误并以**退出码 `2`** 退出：
- `auth.api_key` 为空或仅含空白字符；
- YAML 中出现任何未定义的顶层或嵌套键名（`deny_unknown_fields`）；
- 任何数值配置为 `NaN`、`Inf`、负数或超出合法区间（如 `max_concurrency == 0`、`overlap_sec >= max_chunk_sec`），或 `HF_ENDPOINT` 非 `http(s)://` URL。

---

## 命令行参数

| 参数 | 类型 | 说明 |
|---|---|---|
| `--config <PATH>` | 文件路径 | YAML 配置文件路径（未传时读取 `LOCAL_INFER_CONFIG`；均未设时仅用环境变量与默认值） |
| `--host <HOST>` | 字符串 | 覆盖 `server.host` |
| `--port <PORT>` | `u16` | 覆盖 `server.port`（`0` 表示由操作系统分配临时空闲端口） |
| `--preload [true\|false]` | 布尔值 | 覆盖 `server.preload`；单独传 `--preload` 等价于 `--preload true` |
| `--idle-unload-sec <SEC>` | `u64` | 覆盖 `server.idle_unload_sec`；`0` 表示禁用空闲自动卸载 |
| `--log-level <LEVEL>` | 字符串 | 覆盖 `server.log_level`（`trace` \| `debug` \| `info` \| `warn` \| `error`） |
| `-V`, `--version` | — | 打印版本号并退出 |
| `-h`, `--help` | — | 打印命令行帮助并退出 |

---

## 配置项与环境变量清单

### `server` 段

| YAML 键 | 环境变量 | 类型 | 默认值 | 取值约束与说明 |
|---|---|---|---|---|
| `server.host` | `LOCAL_INFER_HOST` | `string` | `"127.0.0.1"` | 非空监听地址 |
| `server.port` | `LOCAL_INFER_PORT` | `u16` | `8090` | `0..=65535` |
| `server.temp_dir` | `LOCAL_INFER_TEMP_DIR` | `path` | `<cache_dir>/../tmp` | 每请求在此目录下建独立 `0700` 子目录 `req-<uuid>`，请求结束无条件删除；启动时自动清扫残留 `req-*` |
| `server.max_upload_bytes` | `LOCAL_INFER_MAX_UPLOAD_BYTES` | `u64` | `536870912`（512 MiB） | `> 0`；超出时流式中断并返回 `413` |
| `server.upload_timeout_sec` | `LOCAL_INFER_UPLOAD_TIMEOUT_SEC` | `u64` | `120` | `> 0`；慢速/卡死上传超时中断并返回 `408` |
| `server.max_concurrency` | `LOCAL_INFER_MAX_CONCURRENCY` | `usize` | `1` | `>= 1`；底层 GPU Worker 始终单线程串行执行以保护 Metal/CUDA/Vulkan 命令缓冲 |
| `server.max_queue_size` | `LOCAL_INFER_MAX_QUEUE_SIZE` | `usize` | `1` | `>= 0`；FIFO 等待槽位数。默认 `1+1` 可同时承接双轨左右声道，第 3 个并发请求立即返回 `503` |
| `server.ffmpeg_bin` | `LOCAL_INFER_FFMPEG_BIN` | `string` | `"ffmpeg"` | 非空可执行文件名或绝对路径 |
| `server.preload` | `LOCAL_INFER_PRELOAD` | `bool` | `false` | 默认按需懒加载（启动空载仅 `~7.4 MB` RSS）；设为 `true` 时在启动阶段预先下载并加载模型 |
| `server.idle_unload_sec` | `LOCAL_INFER_IDLE_UNLOAD_SEC` | `u64` | `180` | 闲置满 N 秒（默认 3 分钟）无活跃/排队请求时自动释放三套模型与 GPU 会话内存；设为 `0` 表示永不自动卸载 |
| `server.log_level` | `LOCAL_INFER_LOG_LEVEL` | `string` | `"info"` | `trace` \| `debug` \| `info` \| `warn` \| `error` |

### `auth` 段

| YAML 键 | 环境变量 | 类型 | 默认值 | 取值约束与说明 |
|---|---|---|---|---|
| `auth.api_key` | `LOCAL_INFER_API_KEY` | `string` | 无（**必填**） | 非空 Bearer 密钥；服务端对双端 SHA-256 摘要执行常量时间比对 |

### `models` 段

| YAML 键 | 环境变量 | 类型 | 默认值 | 取值约束与说明 |
|---|---|---|---|---|
| `models.cache_dir` | `LOCAL_INFER_CACHE_DIR` | `path` | `~/.cache/heard-local-infer/models` | GGUF 模型缓存目录 |
| `models.native_lib_dir` | `LOCAL_INFER_NATIVE_LIB_DIR`（回退 `TRANSCRIBE_LIBRARY`） | `path?` | `null` | `libtranscribe` 所在目录或动态库文件路径；未设时依次搜索 `<exe>/lib`、`<exe>/transcribe-native`、`<cache_dir>/../native`、`/usr/local/lib/heard-local-infer` |
| `models.auto_download` | `LOCAL_INFER_AUTO_DOWNLOAD` | `bool` | `true` | 缺失 GGUF 或原生运行库时是否自动通过纯 HTTP 下载并原子落盘 |
| —（仅环境变量） | `HF_ENDPOINT` | `string` | `"https://huggingface.co"` | GGUF 下载源地址，直接读取系统环境变量，必须以 `http://` 或 `https://` 开头 |
| —（仅环境变量） | `HF_TOKEN` | `string?` | `null` | 可选 HuggingFace Bearer 访问令牌（仅环境变量） |
| `models.backend` | `LOCAL_INFER_BACKEND` | `string` | `"auto"` | `auto` \| `metal`（别名 `mps`）\| `cuda` \| `vulkan` \| `cpu` \| `cpu_accel` |
| `models.threads` | `LOCAL_INFER_THREADS` | `i32` | `0` | `>= 0`；`0` 使用 `transcribe.cpp` 默认线程数 |
| `models.vad_repo` | — | `string` | `"handy-computer/silero-vad-v6.2-gguf"` | Silero VAD GGUF 仓库 |
| `models.vad_file` | — | `string` | `"silero-vad-v6.2-F32.gguf"` | Silero VAD GGUF 文件名 |
| `models.vad_path` | `LOCAL_INFER_VAD_PATH` | `path?` | `null` | 显式覆盖本地 VAD GGUF 路径 |
| `models.asr_repo` | — | `string` | `"handy-computer/qwen3-asr-1.7b-gguf"` | Qwen3-ASR GGUF 仓库 |
| `models.asr_file` | — | `string` | `"Qwen3-ASR-1.7B-Q8_0.gguf"` | Qwen3-ASR GGUF 文件名 |
| `models.asr_path` | `LOCAL_INFER_ASR_PATH` | `path?` | `null` | 显式覆盖本地 ASR GGUF 路径 |
| `models.diar_repo` | — | `string` | `"handy-computer/Nemotron-3-Diarization-gguf"` | Nemotron 3 Diarization GGUF 仓库 |
| `models.diar_file` | — | `string` | `"Nemotron-3-Diarization-BF16.gguf"` | Nemotron 3 Diarization GGUF 文件名 |
| `models.diar_path` | `LOCAL_INFER_DIAR_PATH` | `path?` | `null` | 显式覆盖本地 Diarization GGUF 路径 |

### `pipeline` 段

| YAML 键 | 类型 | 默认值 | 合法区间 | 说明 |
|---|---|---:|---|---|
| `pipeline.vad_threshold` | `f64` | `0.5` | `[0.01, 0.99]` | Silero VAD 语音激活概率阈值 |
| `pipeline.vad_min_speech_ms` | `i32` | `150` | `>= 0` | 最短保留语音段（毫秒） |
| `pipeline.vad_min_silence_ms` | `i32` | `800` | `>= 0` | 触发切段的静音持续时长（毫秒） |
| `pipeline.vad_speech_pad_ms` | `i32` | `200` | `>= 0` | 语音段前后填充时长（毫秒） |
| `pipeline.max_chunk_sec` | `f64` | `28.0` | `[1.0, 600.0]` | 单次送入 ASR 的最大分块时长（秒） |
| `pipeline.merge_gap_sec` | `f64` | `3.0` | `[0.0, 60.0]` | 合并相邻 VAD 片段的最大间隔（秒） |
| `pipeline.overlap_sec` | `f64` | `1.5` | `[0.0, 30.0]` 且 `< max_chunk_sec` | 超长连续独白滑窗切分时的重叠时长（秒） |
| `pipeline.turn_min_overlap_sec` | `f64` | `0.10` | `[0.01, 5.0]` | 判定 ASR 分段内有效说话人轮次的最小重叠时长（秒） |
| `pipeline.turn_min_slice_sec` | `f64` | `0.08` | `[0.01, 5.0]` | 轮次重转写允许送入 ASR 的最短切片时长（秒） |
| `pipeline.merge_pause_sec` | `f64` | `0.8` | `[0.0, 30.0]` | 最终输出中同说话人相邻短句合并的最大停顿（秒） |
| `pipeline.max_merged_sec` | `f64` | `30.0` | `[1.0, 600.0]` | 同说话人合并后的单条分段最大时长（秒） |

---

## HTTP 接口契约

### `GET /healthz`

- **鉴权**：无（供本地探针、容器 `HEALTHCHECK` 与人工排障调用，不阻塞于 GPU 推理锁）。
- **响应（`200 OK`，`application/json`）**：
  ```json
  {
    "status": "ok",
    "device": "metal",
    "asr_backend": "transcribe.cpp/Qwen3-ASR-1.7B-Q8_0.gguf",
    "diarizer_backend": "transcribe.cpp/Nemotron-3-Diarization-BF16.gguf",
    "vad_backend": "transcribe.cpp/silero-vad-v6.2-F32.gguf",
    "models_loaded": true,
    "active_jobs": 0,
    "queued_jobs": 0,
    "max_concurrency": 1,
    "max_queue_size": 1
  }
  ```

### `POST /v1/audio/transcriptions`

- **鉴权**：请求头 `Authorization: Bearer <auth.api_key>`。
- **请求体**：`multipart/form-data`：

  | 字段名 | 必填 | 说明 |
  |---|---|---|
  | `file` | 是 | 音频二进制流。支持扩展名与对应音频 MIME：`wav`、`ogg`、`opus`、`m4a`、`mp3`、`flac`（兼容 Go 标准库默认的 `application/octet-stream` + 合法扩展名） |
  | `model` | 是 | 非空模型标识字符串（推荐 `local-asr-diarize`） |
  | `response_format` | 否 | `verbose_json`（默认，跳过说话人分离，省略 `segments[].speaker`）或 `diarized_json`（运行说话人分离并输出 `spk_0`、`spk_1`……） |
  | `language` | 否 | 语言代码（如 `zh`、`en`）或 `auto` / 留空自动检测 |
  | `prompt` | 否 | 热词提示串。按 `,` `，` `、` `;` `；` `\r` `\n` 切分，清洗控制字符、引号、列表符号及特殊标记，去重后硬限制在 **≤ 50 个词且 ≤ 800 字符** |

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
        "confidence": 0.9412
      },
      {
        "start": 4.02,
        "end": 4.46,
        "speaker": "spk_1",
        "text": "同意。",
        "confidence": 0.9605
      }
    ]
  }
  ```
  - **响应不变量**：所有数值严格有限（无 `NaN`/`Inf`）；`0.0 <= start <= end <= duration`；`segments` 按 `start` 单调非降排列；`diarized_json` 模式下 `speaker` 严格按首次出场顺序编号为 `spk_0, spk_1, ...`；全静音或无有效人声返回 `{"text": "", "duration": <sec>, "segments": []}`。

- **错误状态码与 `apps/server` 重试行为**：

  | HTTP 状态码 | 触发条件 | 额外响应头 | `apps/server` `IsRetryable()` |
  |---:|---|---|---|
  | `400 Bad Request` | 缺必填字段、0 字节文件、音频头损坏/解码失败、不支持的 `response_format` 或语言代码 | — | `false`（不重试） |
  | `401 Unauthorized` | 缺少 `Authorization` 头、非 `Bearer` 或密钥不匹配 | — | `false`（不重试） |
  | `408 Request Timeout` | 上传流耗时超过 `server.upload_timeout_sec` | — | `true`（可重试） |
  | `413 Payload Too Large` | `Content-Length` 或实际流式字节数超过 `server.max_upload_bytes` | — | `false`（不重试） |
  | `415 Unsupported Media Type` | 请求非 `multipart/form-data`，或扩展名 / MIME 不属于 6 种支持格式 | — | `false`（不重试） |
  | `499 Client Closed Request` | 客户端在上传途中、队列等待中、队列刚晋升瞬间或推理途中主动断开 TCP 连接 | — | 客户端已断连 |
  | `500 Internal Server Error` | 模型加载失败、缺少 `ffmpeg` 或底层推理异常 | — | `true`（退避重试） |
  | `503 Service Unavailable` | 活跃槽位与 FIFO 队列均满载 | `Retry-After: 5` | `true`（退避重试） |
