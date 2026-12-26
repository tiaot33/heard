# 使用与操作指南

本指南面向直接使用 `heard-recorder` 无头命令行或后台守护进程（`daemon`）的用户，按日常任务顺序组织。所有参数的全量取值、默认值与协议定义请查阅 [配置与接口参考](configuration.md)；若更偏好图形托盘界面，请改用 [apps/desktop](../../desktop/README.md)。

---

## 1. 在 macOS 上打包并授予录音权限

macOS 要求系统音频捕获权限（`kTCCServiceAudioCapture`）绑定到带 `Info.plist` 的 `.app` 包，直接运行 `target/release/heard-recorder` 可能无法触发系统授权弹窗。

1. 在仓库根目录运行打包脚本：

   ```bash
   ./apps/recorder/scripts/bundle-macos-app.sh
   ```

   成功后会输出 `Signed bundle ready: .../apps/recorder/target/macos/HeardRecorder.app`。默认采用本地 ad-hoc 签名（`CODESIGN_IDENTITY="-"`）。

2. （可选）如果不想每次重新编译后重新授权，传入你自己的签名身份：

   ```bash
   CODESIGN_IDENTITY="Developer ID Application: Your Name (TEAMID)" \
     ./apps/recorder/scripts/bundle-macos-app.sh
   ```

3. 首次录制时，**必须通过 `open` 启动 `.app`** 以唤起系统“麦克风”与“系统音频录制”授权弹窗（后续查询或控制可直接调用包内二进制）：

   ```bash
   open -W -n ./apps/recorder/target/macos/HeardRecorder.app \
     --args record --output /tmp/heard-auth-test.wav --duration 5
   ```

   在系统弹窗中点击允许。若此前误点拒绝，前往**系统设置 → 隐私与安全性 → 屏幕与系统音频录制（仅系统音频录制）**及**麦克风**，勾选 `HeardRecorder` 后重试。

> **提示**：后续命令中用 `$REC` 指代可执行文件：
> - macOS：`REC=./apps/recorder/target/macos/HeardRecorder.app/Contents/MacOS/heard-recorder`
> - Windows：`heard-recorder.exe`（位于 `apps\recorder\target\release\heard-recorder.exe`）

---

## 2. 录制前检查设备与会议识别

以下命令仅做只读探测，**不会**触发 macOS 录音权限弹窗，也不会点亮菜单栏录音指示灯。

1. 查看默认输入/输出设备及采样率：

   ```bash
   $REC devices
   ```

   输出中带 `[default]` 的即本次录制默认使用的麦克风与系统播放设备。

2. 查看当前正在发声的进程、黑名单命中情况与会议打分：

   ```bash
   $REC detect
   ```

3. 持续观察进程变化与会议起止事件（按 `Ctrl+C` 结束）：

   ```bash
   $REC detect --watch
   ```

   当打开腾讯会议、飞书、Zoom 或浏览器通话时，输出会实时刷新 `meeting_state` 并在达到阈值后打印 `event: meeting_started ...`。

---

## 3. 执行单次录制

`record` 子命令有两种模式：**单文件 WAV 模式**（适合快速试录与排查音质）和**防断电切片模式**（适合正式会议）。

### 3.1 单文件试录（仅 WAV）

指定 `-o / --output` 写入单个 `.wav` 文件（左声道 = 本地麦，右声道 = 系统远端声音）：

```bash
# 录制 30 秒后自动停止；省略 --duration 则持续录到 Ctrl+C
open -W -n ./apps/recorder/target/macos/HeardRecorder.app \
  --args record --output /tmp/heard-test.wav --duration 30
```

停止后会在终端打印采样率、时长、左右轨音量（`mic_rms_db` / `sys_rms_db`）、丢帧数与内存占用。

> **注意**：`-o / --output` 仅用于本地调试试录，只能写入 `.wav`，不能与 `--chunk-secs` 或 `--outbox-dir` 同用。

### 3.2 防断电切片录制并封存到 `outbox/`

省略 `-o`，即自动按 60 秒暂存 PCM16 WAV 切片并在结束时封存成独立双轨 Ogg Opus（`audio.ogg`，封存后立即清理暂存切片）与 `meta.json`；若配置了服务端地址，结束时会自动尝试上传：

```bash
# 防断电切片录制，封存为独立双轨 Ogg Opus 并附带标题提示和标签
open -W -n ./apps/recorder/target/macos/HeardRecorder.app \
  --args record \
  --title-hint "产品周会" \
  --tag 周会 --tag 评审
```

如果在单次录制中也希望自动等待会议开始并在会议结束后自动停录，附加 `--auto-detect`：

```bash
open -W -n ./apps/recorder/target/macos/HeardRecorder.app \
  --args record --auto-detect
```

---

## 4. 启动后台守护进程（`daemon`）实现自动录会议与上传

`heard-recorder` 开箱即带零选择默认值：默认连接本机 `http://127.0.0.1:4327`、默认开启自动会议检测（`auto_detect: true`，macOS 仅在授予录音权限后自动触发采集），并自动发现本机 `apps/server` 生成的 `0600` 回环密钥文件（`<HEARD_DATA_DIR>/auth_token`、共享 `<data_dir>/auth_token` 或默认 `./data/auth_token`）。

1. **场景 1（本机直通）**：直接启动本机 `heard serve` 与 `daemon`，无需先写配置文件。
2. **场景 2 / 3（连接远程 VPS）**：只需写入远程服务端地址与认证令牌（`config.json` 自动设为 `0600` 权限）：

   ```bash
   $REC config set \
     --server-url https://heard.example.com \
     --auth-token replace-with-strong-secret
   ```

   核对生效配置（令牌不会回显明文，仅显示 `auth_token_configured: true`）：

   ```bash
   $REC config get
   ```

3. 启动 `daemon`：

   - **macOS**（通过 `.app` 启动以确保 TCC 权限生效）：
     ```bash
     open -W -n ./apps/recorder/target/macos/HeardRecorder.app --args daemon
     ```
   - **Windows**（PowerShell / CMD）：
     ```powershell
     .\heard-recorder.exe daemon
     ```

   启动后会先恢复此前因断电或崩溃遗留在 `staging/` 中的未封存录音，再监听本机控制端（macOS 为 `control.sock`，Windows 为 Named Pipe）。默认 `auto_detect = true` 且 `preroll_secs = 0`，平时保持 `idle` 不常驻占用麦克风（避免常亮系统录音指示灯），仅在检测到会议时按需启动采集并落盘，会议结束静默 15 秒后自动封存并后台上传；若需保留会前预录，可将 `preroll_secs` 设为正数进入 `standby_preroll`。macOS 尚未授权录音权限时会静默保持 `idle`，不会反复弹出采集报错。

4. 同一数据目录同时只允许运行一个 `daemon` 实例。若需启动独立测试实例，用 `--data-dir <目录>` 或环境变量 `HEARD_RECORDER_DATA_DIR` 隔离。

---

## 5. 运行中控录与动态调整规则

当 `daemon` 在后台运行时，以下所有命令都通过本机控制面**实时生效**并持久化到 `config.json`；若 `daemon` 未运行，`config` / `blacklist` / `whitelist` 仍可直接读写磁盘配置，供下次启动使用。

### 5.1 查询状态与手动启停

```bash
# 查看运行状态与离线队列计数（加 --json 输出机器可读格式）
$REC status
$REC status --json

# 手动开始录制（可附带标题提示和多个标签）
$REC start --title-hint "1对1沟通" --tag 1on1

# 手动停止录制、后台封存并触发上传
$REC stop
```

### 5.2 管理娱乐软件排除黑名单（不录这些应用的声音）

默认已内置 35 个常见音乐与视频播放器（见 [configuration.md](configuration.md)）。

```bash
# 查看当前生效黑名单
$REC blacklist get

# 新增或移除自定义排除应用（macOS 填 Bundle ID，Windows 填 .exe 名）
$REC blacklist add com.netease.163music
$REC blacklist remove com.netease.163music

# 仅禁用某一条内置黑名单（例如临时想录制 Spotify 的播客）
$REC blacklist disable-builtin com.spotify.client
$REC blacklist enable-builtin com.spotify.client

# 整体关闭或重新开启内置黑名单
$REC blacklist set --no-default-blacklist
$REC blacklist set --use-default-blacklist
```

修改后，运行中的 `daemon` 会立刻热更新系统内录排除列表，无需重启录制。

### 5.3 管理自动会议检测白名单（哪些应用触发自动录制）

默认已内置 13 类会议软件家族（腾讯会议、飞书、钉钉、企业微信、微信通话、Zoom、Teams、Slack、FaceTime、Discord、华为 WeLink、京ME、浏览器）。

```bash
# 查看当前白名单与触发等待时长
$REC whitelist get

# 把自定义会议/语音工具加入自动触发列表
$REC whitelist add com.example.mymeeting

# 禁用某个不需要自动录制的内置家族（如关闭微信或浏览器自动触发）
$REC whitelist disable-builtin wechat browser
$REC whitelist enable-builtin wechat

# 调整自定义白名单应用触发前的持续等待秒数（默认 1 秒，范围 0..=60）
$REC config set --whitelist-hold-secs 3
```

> **规则优先级**：黑名单高于白名单。如果一个进程同时出现在黑名单与白名单中，它会被排除出录音且**不会**触发自动录制。

### 5.4 运行中热更新配置

```bash
# 开关自动检测或调整预录与结束宽限时常
$REC config set --auto-detect false
$REC config set --preroll-secs 15 --end-grace-secs 20

# 上传成功后保留本地副本到 <data_dir>/uploaded/
$REC config set --retain-uploaded true
```

---

## 6. 管理离线上传队列（`outbox`）

当网络断开、服务端维护或认证失败时，已封存的录音会保留在 `<data_dir>/outbox/` 中不会丢失。

1. 查看待上传与永久失败的会话：

   ```bash
   $REC outbox list
   $REC outbox list --json
   ```

2. 立即恢复 `staging/` 中遗留的未封存录音并手动触发全量补传（默认忽略指数退避等待时间）：

   ```bash
   $REC outbox flush
   ```

   如需遵循退避时间或本次额外保留已上传副本：

   ```bash
   $REC outbox flush --respect-backoff --retain-uploaded
   ```

---

## 7. 与 `apps/server` 对接要点

- **通信方向**：由 `apps/recorder` 主动向服务端发起 `POST <server_url>/api/v1/ingest/upload`（`multipart/form-data`，包含 `meta` 与 `audio` 两部分），请求头携带 `Authorization: Bearer <auth_token>`。`apps/recorder` 从不直接访问服务端数据库。
- **更换服务器时的令牌防泄露护栏**：如果当前配置已保存某个 `server_url` 对应的 `auth_token`，当你修改 `--server-url` 指向另一台服务器时，程序会**拒绝自动复用旧令牌**，以防凭证发送到错误主机。更换服务器时必须同时显式指定 `--auth-token <新令牌>` 或 `--clear-auth-token`：

  ```bash
  $REC config set --server-url https://heard.example.com --auth-token new-secret
  # 或者清空旧服务端配置（会同时清除已保存的 auth_token）
  $REC config set --clear-server-url
  ```

- **命令行临时覆盖**：用全局 `--server-url` 或环境变量 `HEARD_SERVER_URL` 临时指向不同服务器时，同样需同时传入 `--auth-token` 或 `HEARD_AUTH_TOKEN`。

---

## 8. 常见问题排障

### macOS 录制没有弹出权限框，或远端轨全静音

- **原因**：直接运行了裸二进制（未通过 `.app` 包启动），或此前在系统设置里关闭了“仅系统音频录制”权限。
- **处理**：重新执行 `./apps/recorder/scripts/bundle-macos-app.sh`，用 `open -W -n .../HeardRecorder.app --args ...` 启动；在系统设置确认 `HeardRecorder` 已获得“麦克风”与“仅系统音频录制”权限。如果是用 ad-hoc 签名，重新编译后若系统权限失效，可先取消再重新勾选该项。

### macOS 戴 AirPods 等蓝牙耳机通话时短暂无声或音调变快

- **原因**：蓝牙耳机切入通话模式（HFP，采样率降为 16/24 kHz）或通话中调节音量可能触发 CoreAudio Process Tap 卡死或采样率跳变。
- **处理**：`heard-recorder` 已内置实测采样率追踪与 1.5 秒防抖 Watchdog，遇到卡死或采样率变化会自动用新 UUID 重建 Tap（本地麦克风不会中断）。切勿盲目开启 `--drift-compensation true`（默认 `false` 已经过实机验证）。若连续 3 次全零重建仍无远端声音，会发出告警并暂停重建，此时先确认远端是否确实在说话以及系统输出设备是否正确。

### Windows 录新版 Teams / WhatsApp 时远端无声，或提示极端冲突

- **原因**：Windows 的 Process Loopback 存在系统缺陷，会静默吞掉 `AudioCategory_Communications` 音频流；当同时使用蓝牙耳机 HFP Bypass 时，连设备级 Loopback 也可能录到静音。
- **处理**：
  - 程序会自动检测 Teams / WhatsApp / 8x8 或持续 3 秒静音，自动降级为设备级 Loopback。
  - 若降级后仍持续 5 秒静音，终端和运行状态会弹出 `WindowsExtremeLoopbackConflict` 告警。按提示**改用浏览器版会议（Chrome / Edge）**或**换用有线/USB 耳机**即可恢复采集。

### 上传持续失败（`outbox list` 显示错误）

- `http_401_unauthorized` / `http_403_forbidden`：令牌错误或过期。音频会安全留在 `outbox/` 中不会删除。用 `$REC config set --auth-token <正确令牌>` 更新后，执行 `$REC outbox flush` 即可补传。
- `http_413_payload_too_large`：录音文件超出服务端单次上传上限，已被标记为永久失败（`failed_permanent`）。由于桌面端统一封存为 48 kbps 独立双轨 Ogg Opus（约 21.6 MB/小时），仅在极长连续录制（如超过服务端默认 512 MiB 对应的 ~23 小时）或服务端限制调得很小时才会触发；需调大 `apps/server` 的上传大小限制后手动补传。
- `network_or_io_error` / `http_5xx_server_error`：网络或服务端临时异常，`daemon` 会按 5 秒至 300 秒指数退避自动重试，也可在网络恢复后运行 `$REC outbox flush` 立即重试。
