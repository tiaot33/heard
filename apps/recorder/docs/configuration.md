# 配置与接口参考

本参考文档描述 `apps/recorder` 的全部磁盘布局、环境变量、`config.json` 字段、命令行参数、本机 IPC 控制协议、`outbox/` 队列格式与上传元数据契约。所有条目均以 `apps/recorder/src/` 源码为唯一事实来源。

---

## 1. 数据目录布局与文件权限

### 默认数据目录（`<data_dir>`）

优先级从高到低：

1. 全局参数 `--data-dir <PATH>`（`record` 子命令中的 `--outbox-dir <PATH>` 优先级高于 `--data-dir`）
2. 环境变量 `HEARD_RECORDER_DATA_DIR`（非空白字符串）
3. 平台默认路径：
   - **macOS**：`$HOME/Library/Application Support/heard-recorder`
   - **Windows**：按序回退 `%APPDATA%\heard-recorder` → `%LOCALAPPDATA%\heard-recorder` → `%USERPROFILE%\AppData\Roaming\heard-recorder` → `%TEMP%\heard-recorder`
   - **其他 Unix**：`$HOME/.local/share/heard-recorder`（无 `HOME` 时回退临时目录 `heard-recorder`）

### 目录内容与权限

```text
<data_dir>/                                  # Unix 权限 0700
├── config.json                              # 持久化配置（Unix 权限 0600，原子写入 + fsync）
├── .config.lock                             # 配置并发独占锁（Unix 0600 + flock / Windows LockFileEx）
├── control.sock                             # Unix 本机控制套接字（权限 0600；Windows 使用 Named Pipe）
├── staging/                                 # 录制中防断电切片暂存目录
│   └── <session_client_id>/                 # UUID v4
│       ├── .lock                            # 会话级独占锁（防并发崩溃恢复误动活跃会话）
│       ├── session.json                     # StagingSessionState（原子写入）
│       ├── chunk_000000.wav                 # 60 秒立体声 PCM16 WAV 切片（依次递增 6 位序号）
│       └── ...
├── outbox/                                  # 已封存待上传（或永久失败）队列
│   ├── .locks/
│   │   └── <session_client_id>.lock         # 上传器与崩溃恢复共享的会话锁（防删除或隔离在途上传）
│   ├── .tmp-<session_id>-<pid>-<seq>/       # 封存阶段临时目录，成功后原子 rename 发布
│   ├── .corrupt-<session_id>-<ts>-<seq>/    # 校验失败的损坏会话隔离目录（不直接删音频）
│   └── <session_client_id>/
│       ├── audio.ogg                        # 48 kbps 独立双轨 Ogg Opus 封存音频
│       ├── meta.json                        # 符合 contracts/ingest-meta.schema.json
│       └── upload_state.json                # 重试计数、退避时间与错误分类摘要
└── uploaded/                                # 仅在 retain_uploaded = true 时保存已上传副本
    └── <session_client_id>/
```

---

## 2. 环境变量与覆盖规则

### 运行时环境变量

| 变量名 | 用途 | 备注 |
| --- | --- | --- |
| `HEARD_RECORDER_DATA_DIR` | 覆盖默认 `<data_dir>` | 低于 `--data-dir` / `--outbox-dir` |
| `HEARD_SERVER_URL` | 覆盖 `config.json` 中的 `server_url` | 低于 `--server-url`；`config` 子命令不读取此变量 |
| `HEARD_AUTH_TOKEN` | 覆盖 `config.json` 中的 `auth_token` | 低于 `--auth-token`；`config` 子命令不读取此变量 |
| `HEARD_DATA_DIR` | 指向同机 `apps/server` 数据目录 | 当 `server_url` 指向回环地址且未显式配置 `auth_token` 时，优先从此目录读取 `0600` 权限的 `auth_token` 文件 |
| `HOSTNAME` / `COMPUTERNAME` | 生成 `meta.json` 的 `device_name` 的兜底来源 | Unix 优先调用 `gethostname(2)`，失败时读 `HOSTNAME`；Windows 依次读 `COMPUTERNAME`、`HOSTNAME` |
| `HOME` / `APPDATA` / `LOCALAPPDATA` / `USERPROFILE` | 计算平台默认 `<data_dir>` | 仅在未指定 `--data-dir` 与 `HEARD_RECORDER_DATA_DIR` 时使用 |

### 打包脚本环境变量（`scripts/bundle-macos-app.sh`）

| 变量名 | 默认值 | 说明 |
| --- | --- | --- |
| `BUILD_PROFILE` | `release` | 设为 `release` 执行 `cargo build --release`，其余值执行 debug 构建 |
| `CODESIGN_IDENTITY` | `-` | 传给 `codesign --sign` 的签名身份（`-` 表示 ad-hoc 签名） |
| `CARGO_TARGET_DIR` | `apps/recorder/target` | 构建与 `.app` 产物输出根目录 |

### 配置覆盖优先级与凭证护栏

- **优先级**：命令行参数 > 环境变量（`HEARD_SERVER_URL` / `HEARD_AUTH_TOKEN`）> `config.json` > 代码内置默认值。
- **跨服务器禁止复用令牌**：如果 `config.json` 已保存 `auth_token`，而命令行或环境变量传入了一个与持久化地址不同（按小写 scheme/host 与去除末尾 `/` 归一化比较）的 `server_url`，且未显式传入新 `auth_token`，程序会直接报错拒绝启动或更新，防止把旧令牌发往错误主机。
- **启动覆盖锁**：`daemon` 启动时若通过 CLI 或环境变量覆盖了 `server_url` 或 `auth_token`，磁盘热重载不会覆盖该启动态值；但通过 IPC（`config set` 或桌面端设置保存）显式修改 `server_url` / `auth_token` 后会解除对应启动覆盖标记并落盘。

---

## 3. `config.json` 全量字段参考

文件位于 `<data_dir>/config.json`，JSON 格式。文件不存在时全部回退默认值。所有应用标识符写入时会去除路径前缀并转为小写去重排序。

| 字段名 | 类型 | 默认值 | 校验规则 | 运行中 `daemon` 热更新行为 |
| --- | --- | --- | --- | --- |
| `use_default_blacklist` | `bool` | `true` | — | 立即重建黑名单并热更新采集排除列表 |
| `disabled_builtin_blacklist` | `string[]` | `[]` | 每项须属于内置 35 条娱乐黑名单，单条 ≤ 256 字节 | 立即生效（同上） |
| `custom_blacklist` | `string[]` | `[]` | 单条 ≤ 256 字节 | 立即生效（同上） |
| `use_builtin_meeting_apps` | `bool` | `true` | — | 立即更新会议检测器规则 |
| `disabled_builtin_meeting_apps` | `string[]` | `[]` | 每项须属于 13 个内置会议家族键名，单条 ≤ 256 字节 | 立即更新会议检测器规则 |
| `meeting_whitelist` | `string[]` | `[]` | 单条 ≤ 256 字节 | 立即更新会议检测器规则 |
| `whitelist_trigger_hold_secs` | `u64` | `1` | `0..=60`（秒） | 立即更新会议检测器持续触发阈值 |
| `server_url` | `string \| null` | `"http://127.0.0.1:4327"` | `http://` 或 `https://`，≤ 2048 字节，禁止空白/控制字符、`?`、`#` 及 `user:pass@` 内嵌凭证；显式清空后序列化为 `null` | 立即重构后台上传线程（中断在途旧批次后按新地址重试） |
| `auth_token` | `string \| null` | `null`（回环地址自动发现本机 `0600` 密钥） | 非空字符串；日志与 `config get` 输出均脱敏；仅在 `server_url` 指向 `127.0.0.1` / `::1` / `localhost` 且未显式配置时，安全校验并读取常规 `0600` 文件（拒绝软链接与宽权限） | 立即重构后台上传线程 |
| `retain_uploaded` | `bool` | `false` | — | 立即重构后台上传线程 |
| `auto_detect` | `bool` | `true` | — | `Idle` / `StandbyPreRoll` 时立即更新自动检测状态（macOS 须先授予麦克风权限且支持 Process Tap 才会自动启动采集，未授权时保持 `Idle` 不报错循环；仅在 `preroll_secs > 0` 时进入常驻待命预录）；录制中不中断当前会话，停录后按新值决定是否回到待命 |
| `preroll_secs` | `u32` | `0` | `0..=60`（秒）；默认 `0`（不常驻占用麦克风，仅在检测到会议时按需启动采集）；设为正数时开启内存预录缓冲，实际内存受 4 MiB 硬上限截断（48 kHz 下最多约 17.47 秒） | `Idle` / `StandbyPreRoll` 时立即生效（切换是否常驻待命预录）；录制中下次待命生效 |
| `end_grace_secs` | `f64` | `15.0` | 正有限浮点数（`> 0`） | 立即更新会议检测器结束宽限时常 |
| `chunk_secs` | `u32` | `60` | `1..=22369`（单段暂存 WAV 的 48 kHz RIFF 4 GiB 上限） | 对**下一次新录制会话**生效 |

> **IPC 体积保护**：组合后的 `ConfigSnapshot` 序列化响应必须 `< 768 KiB`，`BlacklistSnapshot` / `WhitelistSnapshot` 必须 `< 1 MiB`，超限时拒绝写入并保持原配置不变。

---

## 4. 命令行（CLI）参数参考

可执行文件：`heard-recorder [全局选项] <子命令> [子命令选项]`

### 全局选项（所有子命令可用）

| 选项 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `--json` | flag | `false` | 在支持机器可读输出的子命令中输出格式化 JSON（`status`、`start`、`stop`、`config`、`blacklist`、`whitelist`、`outbox`） |
| `--data-dir <DIR>` | `PathBuf` | 见第 1 节 | 指定状态目录 |
| `--server-url <URL>` | `String` | 无 | 指定服务端基址（在 `config set` 中用作写入值，在其他子命令中覆盖运行时地址） |
| `--auth-token <TOKEN>` | `String` | 无 | 指定 Bearer 令牌（同上） |
| `-h, --help` | flag | — | 打印帮助信息 |
| `-V, --version` | flag | — | 打印版本号（当前 `0.1.3`） |

### 4.1 `devices`

列出系统默认与全部可用音频输入/输出设备（macOS 额外输出 CoreAudio 默认设备 UID 与采样率）。无子选项，不触发系统录音权限弹窗。

### 4.2 `detect`

只读检查当前音频进程归属、黑名单命中情况与会议检测打分（macOS 零 TCC 弹窗）。

| 选项 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `--watch` | flag | `false` | 持续监听进程变化与会议起止事件直至 `SIGINT`/`SIGTERM` |
| `--debounce-ms <MS>` | `u64` | `150` | 事件防抖窗口（毫秒），内部钳制到 `50..=300` ms |
| `--exclude-app <ID>` | `String`（可重复） | `[]` | 临时追加黑名单标识符（macOS Bundle ID 或 Windows `.exe`） |
| `--no-default-blacklist` | flag | `false` | 本次运行禁用内置 35 条娱乐黑名单 |
| `--end-grace-secs <SECS>` | `f64` | `15.0` | 会议音频消失后等待多少秒触发 `MeetingEnded`（须 `> 0`） |

### 4.3 `record`

执行单次双轨录制。支持单文件 WAV（传入 `-o`）或防断电切片封存到 `outbox/`（省略 `-o`）。

| 选项 | 类型 | 默认值 | 说明与约束 |
| --- | --- | --- | --- |
| `-o, --output <PATH>` | `PathBuf` | 无 | 单文件调试试录输出路径，**必须为 `.wav`**；与 `--chunk-secs`、`--outbox-dir` 互斥 |
| `-d, --duration <SECS>` | `f64` | 无 | 录制时长（秒，须 `> 0`）；省略时持续录制直到 `SIGINT`/`SIGTERM` 或 `--auto-detect` 会议结束 |
| `--sample-rate <HZ>` | `u32` | `48000` | 目标输出采样率，范围 `8000..=384000` |
| `--drift-compensation <BOOL>` | `bool` | `false` | macOS CoreAudio `kAudioSubTapDriftCompensationKey` 开关（需显式写值，如 `--drift-compensation true`） |
| `--stall-timeout-secs <SECS>` | `f64` | `3.0` | Watchdog 判定 Tap 回调卡死的无回调秒数（须 `> 0`） |
| `--zero-timeout-secs <SECS>` | `f64` | `3.0` | Watchdog 判定全零音频的秒数；Windows 同时用作 Process Loopback 静音降级阈值（须 `> 0`） |
| `--debounce-secs <SECS>` | `f64` | `1.5` | Watchdog 重建 Tap 前的防抖窗口秒数（须 `> 0`） |
| `--exclude-app <ID>` | `String`（可重复） | `[]` | 临时追加黑名单标识符 |
| `--no-default-blacklist` | flag | `false` | 本次禁用内置娱乐黑名单 |
| `--auto-detect` | flag | `false` | 启动进入待命预录，检测到会议才开始落盘并在会议结束后自动停止 |
| `--preroll-secs <SECS>` | `u32` | `0` | `--auto-detect` 内存预录时长（受 4 MiB 硬上限截断） |
| `--end-grace-secs <SECS>` | `f64` | `15.0` | `--auto-detect` 会议静默宽限秒数（须 `> 0`） |
| `--chunk-secs <SECS>` | `u32` | `60` | 切片轮转秒数（须 `>= 1` 且不超 RIFF 4 GiB 上限）；与 `-o` 互斥 |
| `--outbox-dir <DIR>` | `PathBuf` | `<data_dir>` | 覆盖本次切片/封存目录（等价覆盖 `--data-dir`）；与 `-o` 互斥 |
| `--title-hint <TEXT>` | `String` | 无 | 写入 `meta.json` 的会议标题提示（仅切片模式生效） |
| `--tag <TAG>` | `String`（可重复） | `[]` | 写入 `meta.json` 的标签列表（仅切片模式生效） |
| `--retain-uploaded` | flag | `false` | 上传成功后保留文件到 `<data_dir>/uploaded/`（与 `config.json` 取逻辑或） |

### 4.4 `daemon`

以后台控制器方式运行，启动崩溃恢复、本机 IPC 服务、自动会议检测、异步封存线程与 5 秒轮询上传线程。

| 选项 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `--chunk-secs <SECS>` | `u32` | 继承 `config.json`（`60`） | 覆盖切片轮转秒数 |
| `--sample-rate <HZ>` | `u32` | `48000` | 目标输出采样率（`8000..=384000`） |
| `--drift-compensation <BOOL>` | `bool` | `false` | macOS Tap 漂移补偿开关 |
| `--stall-timeout-secs <SECS>` | `f64` | `3.0` | Watchdog 断流超时秒数 |
| `--zero-timeout-secs <SECS>` | `f64` | `3.0` | Watchdog 全零超时 / Windows 降级超时秒数 |
| `--debounce-secs <SECS>` | `f64` | `1.5` | Watchdog 防抖窗口秒数 |
| `--exclude-app <ID>` | `String`（可重复） | `[]` | 启动追加黑名单（不覆写 `config.json`） |
| `--no-default-blacklist` | flag | `false` | 启动时强制禁用内置娱乐黑名单 |
| `--auto-detect [BOOL]` | `Option<bool>` | 继承 `config.json`（`true`） | 可直接写 `--auto-detect`（等价 `true`）或 `--auto-detect false` |
| `--preroll-secs <SECS>` | `u32` | 继承 `config.json`（`0`） | 覆盖预录时长（`0..=60`） |
| `--end-grace-secs <SECS>` | `f64` | 继承 `config.json`（`15.0`） | 覆盖会议结束宽限秒数（`> 0`） |
| `--retain-uploaded [BOOL]` | `Option<bool>` | 继承 `config.json`（`false`） | 可直接写 `--retain-uploaded`（等价 `true`）或传布尔值 |

### 4.5 `status` / `start` / `stop`

- `status`：优先通过 IPC 查询运行中 `daemon` 的实时状态；若未运行则读取磁盘 `outbox/` 返回 `state: "stopped"`。支持 `--json`。
- `start [--title-hint <TEXT>] [--tag <TAG>]...`：要求 `daemon` 运行中；在 `Idle` 或 `StandbyPreRoll` 状态下触发手动录制（已录制中报错）。支持 `--json`。
- `stop`：要求 `daemon` 运行中；停止当前录制，在后台异步封存到 `outbox/` 并触发上传。支持 `--json`。

### 4.6 `config`

| 子动作 | 选项 | 说明 |
| --- | --- | --- |
| `config get` | — | 输出运行中 `daemon`（若在线）或磁盘 `config.json` 快照，`auth_token` 脱敏为 `auth_token_configured` |
| `config set` | 配合全局 `--server-url`、`--auth-token`，以及 `--clear-server-url`、`--clear-auth-token`、`--retain-uploaded <BOOL>`、`--auto-detect <BOOL>`、`--preroll-secs <U32>`、`--end-grace-secs <F64>`、`--chunk-secs <U32>`、`--use-builtin-meeting-apps <BOOL>`、`--whitelist-hold-secs <U64>` | 至少需提供一个修改项；`--server-url` 与 `--clear-server-url` 互斥；`--auth-token` 与 `--clear-auth-token` / `--clear-server-url` 互斥；清空 `server_url` 会同时清空 `auth_token` |

### 4.7 `blacklist`

| 子动作 | 参数 / 选项 | 说明 |
| --- | --- | --- |
| `blacklist get` | — | 打印 `use_default_blacklist`、已禁用的内置项、自定义项与最终生效列表 |
| `blacklist set [APPS]...` | `--no-default-blacklist`、`--use-default-blacklist`（两者互斥） | 用给定列表**替换**自定义黑名单（不传 `APPS` 即清空自定义列表） |
| `blacklist add <APPS>...` | 至少 1 项 | 向自定义黑名单增量添加 |
| `blacklist remove <APPS>...` | 至少 1 项 | 从自定义黑名单移除 |
| `blacklist disable-builtin <APPS>...` | 至少 1 项（须为有效内置条目） | 单独禁用指定内置黑名单条目 |
| `blacklist enable-builtin <APPS>...` | 至少 1 项（须为有效内置条目） | 重新启用被禁用的内置黑名单条目 |

### 4.8 `whitelist`

| 子动作 | 参数 / 选项 | 说明 |
| --- | --- | --- |
| `whitelist get` | — | 打印 `use_builtin_meeting_apps`、`whitelist_trigger_hold_secs`、生效内置家族、已禁用内置家族与自定义列表 |
| `whitelist set [APPS]...` | `--no-builtin-meeting-apps`、`--use-builtin-meeting-apps`（两者互斥）、`--hold-secs <0..=60>` | 用给定列表**替换**自定义会议白名单 |
| `whitelist add <APPS>...` | 至少 1 项 | 向自定义会议白名单增量添加 |
| `whitelist remove <APPS>...` | 至少 1 项 | 从自定义会议白名单移除 |
| `whitelist disable-builtin <KEYS>...` | 至少 1 项（须为 13 个内置家族键名之一） | 单独禁用内置会议软件家族 |
| `whitelist enable-builtin <KEYS>...` | 至少 1 项（须为 13 个内置家族键名之一） | 重新启用内置会议软件家族 |

### 4.9 `outbox`

| 子动作 | 选项 | 说明 |
| --- | --- | --- |
| `outbox list` | — | 列出 `outbox/` 中所有待上传与永久失败会话（错误信息经脱敏分类为固定错误码） |
| `outbox flush` | `--retain-uploaded`、`--respect-backoff` | 先恢复 `staging/` 中未封存崩溃会话，再上传 `outbox/` 中到期（默认忽略退避立即重传，加 `--respect-backoff` 则遵守 `next_retry_at`）的待传会话；需配置 `server_url` |

---

## 5. 本机控制面（IPC）协议

### 传输层与安全边界

| 平台 | 端点路径 | 访问控制与限制 |
| --- | --- | --- |
| macOS / Unix | `<data_dir>/control.sock` | 目录 `0700`，套接字 `0600`；启动时先探测已有套接字，若活跃则拒绝双开，若残留失效文件则自动清理 |
| Windows | `\\.\pipe\heard-recorder-<hex32>`（`<hex32>` 为规范化 `<data_dir>` 路径 SHA-256 的前 16 字节小写十六进制） | `FILE_FLAG_FIRST_PIPE_INSTANCE` 防双开；`PIPE_REJECT_REMOTE_CLIENTS` 拒绝远程连接；受保护 SDDL DACL `D:P(A;;GA;;;{user_sid})(A;;GA;;;SY)` 仅允许当前用户与 `SYSTEM`；客户端打开时加 `SECURITY_SQOS_PRESENT \| SECURITY_ANONYMOUS` 并校验管道所有者 SID 一致 |

### 帧格式与限额

- **编码**：单行 UTF-8 JSON + 换行符 `\n`（一次连接一请求一响应）。
- **消息上限**：请求与响应均不得超过 `1,048,576` 字节（1 MiB）。
- **超时与并发**：单次 I/O 读写超时 `5s`；最大并发客户端连接数 `32`；待处理请求有界队列容量 `64`。
- **关闭保护**：`daemon` 进入关闭阶段后，所有写操作请求（`start`、`config_set`、`blacklist_set`/`patch`、`whitelist_set`/`patch`）直接返回 `{"ok":false,"error":"daemon is shutting down"}`。

### 请求清单（`ControlRequest`，`cmd` 标记联合体）

| `cmd` 值 | 请求体示例 | 说明 |
| --- | --- | --- |
| `status` | `{"cmd":"status"}` | 返回 `status` 字段（`RecorderStatus`） |
| `start` | `{"cmd":"start","title_hint":"周会","tags":["a"]}` | 启动手动录制，返回 `session_client_id` 与 `message` |
| `stop` | `{"cmd":"stop"}` | 停止当前录制并异步封存，返回 `session_client_id` 与 `message` |
| `config_get` | `{"cmd":"config_get"}` | 返回 `config` 字段（`ConfigSnapshot`） |
| `config_set` | `{"cmd":"config_set","auto_detect":true,"chunk_secs":60}` | 字段对应 `ConfigPatch`；返回更新后 `config`、可选 `warnings` |
| `blacklist_get` | `{"cmd":"blacklist_get"}` | 返回 `blacklist` 字段（`BlacklistSnapshot`） |
| `blacklist_set` | `{"cmd":"blacklist_set","apps":["com.foo"],"use_default_blacklist":true,"disabled_builtin_apps":[]}` | 替换自定义黑名单，返回 `blacklist` |
| `blacklist_patch` | `{"cmd":"blacklist_patch","added_apps":["com.foo"],"removed_apps":[],"disabled_builtin_added":[],"disabled_builtin_removed":[]}` | 增量修改黑名单，返回 `blacklist` |
| `whitelist_get` | `{"cmd":"whitelist_get"}` | 返回 `whitelist` 字段（`WhitelistSnapshot`） |
| `whitelist_set` | `{"cmd":"whitelist_set","apps":["com.bar"],"use_builtin_meeting_apps":true,"disabled_builtin_apps":[],"whitelist_trigger_hold_secs":2}` | 替换自定义会议白名单，返回 `whitelist` |
| `whitelist_patch` | `{"cmd":"whitelist_patch","added_apps":["com.bar"],"removed_apps":[],"disabled_builtin_added":[],"disabled_builtin_removed":[]}` | 增量修改会议白名单，返回 `whitelist` |

### 统一响应格式（`ControlResponse`）

```json
{
  "ok": true,
  "error": null,
  "status": {
    "state": "standby_preroll",
    "active_meeting_app": null,
    "recording_duration_sec": 0.0,
    "outbox_pending": 0,
    "outbox_failed": 0,
    "server_configured": true
  },
  "blacklist": null,
  "whitelist": null,
  "config": null,
  "session_client_id": null,
  "message": null,
  "warnings": []
}
```

> 注：值为 `None` 或空的 `warnings` 在序列化时会被省略（`skip_serializing_if`）。`status.state` 的全部取值为 `"idle"`、`"standby_preroll"`、`"recording"`、`"recovering_tap"`、`"sealing"`（离线 `status` 命令额外返回 `"stopped"`）。

---

## 6. `outbox/`、上传协议与 `meta.json` 契约

### 上传请求（`POST <server_url>/api/v1/ingest/upload`）

- **认证**：当显式配置了 `auth_token` 时发送 `Authorization: Bearer <auth_token>`；若未配置且 `server_url` 指向回环地址（`127.0.0.1` / `::1` / `localhost`），自动安全校验并读取本机 `apps/server` 生成的 `0600` `auth_token` 文件（按 `HEARD_DATA_DIR` → `<recorder_data_dir>` → 默认数据目录时的 `./data` 与系统 `heard` 数据目录顺序查找，拒绝软链接、非当前用户属主或组/全局可读权限）。
- **连接与能力探测**：`probe_server_connection` 先免鉴权请求 `GET /healthz`，再携带 Bearer Token 请求 `GET /api/v1/capabilities` 获取服务端版本、`max_upload_bytes` 与功能状态（`asr_configured`、`local_infer_active`、`local_infer_online`、`voiceprint_enabled` 等）；若面对旧版服务端返回 `404`/`405`/`501`，自动降级探测 `GET /api/v1/hotwords`。全程禁用重定向（`max_redirects(0)`）。
- **传输**：流式 `multipart/form-data`（不把整个音频读入内存），携带精确 `Content-Length` 与 `Expect: 100-continue`（等待 100-continue 超时 `500 ms`）：
  - Part `meta`：`Content-Type: application/json`，内容为校验后的 `meta.json`
  - Part `audio`：文件名 `audio.ogg`（`Content-Type: audio/ogg`）
- **超时与 TLS**：使用平台原生 TLS 与系统根证书；连接超时 `10 s`，单次请求总超时 `300 s`。
- **状态码处理与指数退避**（`base_backoff = 5s`，`max_backoff = 300s`，延迟为 `min(5s * 2^min(attempts, 10), 300s)`）：
  - `200`（须 `deduplicated: true`）或 `201`（须 `deduplicated: false`）且包含合法 `session_id` 与 `job_id`：视为成功。校验本地目录与文件身份及 SHA-256 未变后，按 `retain_uploaded` 移动至 `uploaded/` 或删除。
  - `400` / `413` / `415` / `422` 或本地元数据不满足桌面不变量：记为 `failed_permanent`（永久失败，不再自动重试）。
  - `401` / `403` / `408` / `429` / `5xx` / 网络错误 / 响应 JSON 异常：保持 `pending` 并按指数退避写入 `next_retry_at`（401/403 绝不删除音频）。
- **后台轮询**：`daemon` 后台上传线程在配置了 `server_url` 时每 `5 s` 轮询一次到期会话，封存完成也会立刻唤醒；进程退出时最多等待 `3 s` 让在途 HTTP 请求收尾。

### `upload_state.json` 字段

```json
{
  "status": "pending",
  "attempts": 2,
  "next_retry_at": "2026-06-01T10:05:20Z",
  "last_error": "authentication error (HTTP 401): verify --auth-token; audio preserved in outbox"
}
```

- `status`：`"pending"` 或 `"failed_permanent"`。
- `outbox list` 对外展示 `last_error` 时，会将其归一化为固定安全分类码（如 `http_401_unauthorized`、`http_413_payload_too_large`、`http_5xx_server_error`、`network_or_io_error` 等），不回显原始服务端响应体。

### `meta.json` 契约摘要（桌面端封存不变量）

严格遵循 [contracts/ingest-meta.schema.json](../../../contracts/ingest-meta.schema.json)（`deny_unknown_fields`，禁止任何 `null` 值）。桌面采集端发出的每个会话还额外强制校验以下不变量：

| 字段 | 桌面端取值 / 约束 |
| --- | --- |
| `schema_version` | 固定 `"1.0"` |
| `session_client_id` | UUID v4 字符串 |
| `chunk_index` | 固定 `0`（客户端已在本地合并全部 60s 切片） |
| `is_final_chunk` | 固定 `true` |
| `source_type` | macOS 固定 `"desktop_macos"`，Windows 固定 `"desktop_windows"` |
| `source_app` | 检测到的内置会议家族名（如 `"tencent_meeting"`、`feishu`）或自定义白名单应用名；手动/无法识别时为 `"unknown"` |
| `device_name` | 本机主机名（非空时输出） |
| `channel_layout` | 固定 `"dual_me_remote"`（左 = 本地麦，右 = 远端系统声音） |
| `sample_rate_hz` | 录制采样率（`>= 8000`，默认 `48000`） |
| `codec` | 固定 `"ogg_opus"` |
| `started_at` / `ended_at` | UTC RFC 3339 时间戳（毫秒精度，`ended_at >= started_at`） |
| `duration_ms` | 实际写入帧数换算的毫秒时长 |
| `sha256` | 最终 `audio.ogg` 的 64 位小写十六进制 SHA-256 |
| `title_hint` / `tags` | 可选；为空或空数组时省略不写 |

---

## 7. 附录：内置检测与黑名单规则摘要

### 7.1 内置会议软件家族（13 类，用于 `whitelist disable-builtin` / `enable-builtin`）

自动触发总分阈值：`65`（专用/白名单基础分 `40` + 输出活跃 `30` + 麦克风活跃 `25` + 蓝牙 HFP `5`；浏览器双工持续 3 秒加 `10`）。

| 键名（`key`） | 类别 | 触发条件摘要 |
| --- | --- | --- |
| `tencent_meeting` | 专用会议 | 有输出（70 分）或有麦（65 分）即触发 |
| `feishu` | 专用会议 | 同上 |
| `dingtalk` | 专用会议 | 同上 |
| `wecom` | 专用会议 | 同上 |
| `zoom` | 专用会议 | 同上 |
| `teams` | 专用会议 | 同上 |
| `slack` | 专用会议 | 同上 |
| `facetime` | 专用会议 | 同上 |
| `discord` | 专用会议 | 同上 |
| `welink` | 专用会议 | 同上 |
| `jd_me` | 专用会议 | 同上 |
| `wechat` | 混合类（微信） | 必须同时有输出与麦克风，且麦克风持续活跃 `>= 5s`（过滤语音消息与视频号） |
| `browser` | 浏览器类 | Chrome/Edge/Arc/Safari/Brave/Firefox/Vivaldi/Opera 等；必须同时有输出与麦克风且持续 `>= 3s`（30+25+10=65 分） |

> 自定义白名单（`meeting_whitelist`）：按专用软件计分（40 基础分），有输出或麦活跃且持续达到 `whitelist_trigger_hold_secs`（默认 `1s`）时触发。

### 7.2 内置娱乐排除黑名单（35 条，用于 `blacklist disable-builtin` / `enable-builtin`）

- **macOS（17 条）**：`com.apple.music`、`com.spotify.client`、`com.tencent.qqmusicmac`、`com.netease.163music`、`com.kugou.mac`、`cn.kuwo.kuwomusic`、`com.apple.tv`、`org.videolan.vlc`、`com.colliderli.iina`、`com.apple.quicktimeplayerx`、`tv.danmaku.bili`、`com.bilibili.bilibili`、`com.apple.podcasts`、`com.audirvana.audirvana-studio`、`com.audirvana.audirvana-origin`、`com.audirvana.audirvana`、`com.tidal.desktop`
- **Windows（18 条）**：`spotify.exe`、`qqmusic.exe`、`cloudmusic.exe`、`kugou.exe`、`kwmusic.exe`、`vlc.exe`、`potplayermini64.exe`、`potplayermini.exe`、`mpc-hc64.exe`、`mpc-be64.exe`、`bilibili.exe`、`applemusic.exe`、`itunes.exe`、`foobar2000.exe`、`musicbee.exe`、`tidal.exe`、`microsoft.media.player.exe`、`wmplayer.exe`
