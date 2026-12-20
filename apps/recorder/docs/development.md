# 开发与构建指南

本指南面向维护和扩展 `apps/recorder` 的开发者，涵盖环境准备、模块布局、依赖与许可证红线、常用构建与验证命令，以及 `heard_recorder` 库被 `apps/desktop` 嵌入时的接口边界。

---

## 1. 环境要求

- **Rust 工具链**：`stable`（crate 使用 `edition = "2024"`，需要 Rust ≥ 1.85）。
- **macOS 开发与实测**：macOS ≥ 14.4（需要 CoreAudio Process Tap API）及 Xcode Command Line Tools（打包脚本依赖 `codesign` 与 `plutil`）。
- **Windows 交叉类型检查**（在 macOS / Linux 上验证 Windows 分支代码）：

  ```bash
  rustup target add x86_64-pc-windows-gnu
  ```

- **Windows 本机构建**：Windows 10 22H2+ / 11 + Rust MSVC 工具链（`x86_64-pc-windows-msvc`）。

---

## 2. 目录与模块映射

crate 名称为 `heard-recorder`，同时提供库目标 `heard_recorder`（`src/lib.rs`）与二进制目标 `heard-recorder`（`src/main.rs`）：

```text
apps/recorder/
├── Cargo.toml                     # 依赖声明与双平台条件依赖
├── macos/Info.plist               # macOS .app 元信息、LSUIElement 与录音权限文案
├── scripts/bundle-macos-app.sh    # 构建、组装并签名 HeardRecorder.app
└── src/
    ├── lib.rs                     # 库导出入口 + 跨平台进程内存占用 current_rss_mb()
    ├── main.rs                    # 无头 CLI 入口：devices / detect / record 编排与命令分发
    ├── cli.rs                     # clap 定义、config.json 持久化与并发锁、IPC 协议（Unix Socket / Named Pipe）
    ├── runtime.rs                 # 后台控制器 RecorderRuntime（macOS / Windows daemon 循环、热更新、异步封存与上传）
    ├── state.rs                   # 录制主状态机（Idle / StandbyPreRoll / Recording / RecoveringTap / Sealing）
    ├── preroll.rs                 # 4 MiB 硬上限纯内存立体声预录环形缓冲
    ├── mixer.rs                   # 混流写盘线程（AudioMixerHandle）、双轨偏斜补零、WallClockAligner
    ├── chunker.rs                 # 60 秒防断电 PCM16 WAV 切片、崩溃恢复与原子发布至 outbox/
    ├── encoder.rs                 # 纯 Rust Ogg Opus 流式编码器（双独立单声道 CELT）与 RFC 3533/6716/7845 校验器
    ├── meta.rs                    # IngestMeta 生成与严格校验、默认数据目录解析、原子文件写入
    ├── outbox.rs                  # outbox/ 队列读写、会话文件锁、上传状态与完成归档/清理
    ├── uploader.rs                # 流式 multipart 上传、指数退避重试、错误安全分类、服务连通性探测
    ├── capture/
    │   ├── mod.rs                 # SPSC 环形缓冲封装、TrackMetrics 与回调延迟直方图
    │   ├── mic.rs                 # cpal 设备枚举与 macOS 本地麦克风采集
    │   ├── macos_tap.rs           # macOS CoreAudio Process Tap、Seqlock 时间戳与 EmpiricalSampleRateEstimator
    │   ├── resampler.rs           # rubato BlackmanHarris2 Sinc 抗混叠重采样与多级降采样
    │   ├── watchdog.rs            # Tap 断流 / 全零 / 采样率变化防抖 Watchdog
    │   ├── windows_wasapi.rs      # Windows Process Loopback、Device Loopback + 静音保活、原生 WASAPI 麦克风
    │   └── windows_fallback.rs    # Windows 通信软件兼容表、静音降级状态机、极端冲突告警与 QpcTimelineAligner
    └── detect/
        ├── mod.rs                 # AudioProcessSnapshot 抽象与 HalEventDebouncer（50..=300 ms）
        ├── rules.rs               # 13 类内置会议软件打分、自定义白名单、35 条娱乐黑名单与活跃音频应用聚合
        ├── macos_procs.rs         # macOS CoreAudio HAL 监听与五级进程归户（含终端壳防误归户）
        └── windows_procs.rs       # Windows IAudioSessionManager2 枚举、父进程链归户与蓝牙 HFP 判定
```

---

## 3. 核心依赖与开源许可证红线

全栈只允许使用商用友好的 **MIT / Apache-2.0 / BSD** 许可依赖，**严禁引入 GPL-3.0 强传染库或 LGPL 编码器（如 LAME / FFmpeg 静态链接 MP3）**。

| 依赖 | 版本 | 用途 | 许可 |
| --- | --- | --- | --- |
| `cidre`（macOS） | `0.30.1` | CoreAudio Process Tap / AggregateDevice / HAL 属性监听 | MIT |
| `cpal` | `0.18.2` | 跨平台音频设备列举与 macOS 本地麦克风采集 | Apache-2.0 |
| `wasapi`（Windows） | `0.28.0` | Windows WASAPI 设备与流封装（禁用本地麦 `autoconvert`） | MIT |
| `windows` / `windows-core`（Windows） | `0.62.2` | Process Loopback COM 异步激活、`IAudioSessionManager2`、Named Pipe 与 SDDL 安全描述符 | MIT OR Apache-2.0 |
| `ringbuf` | `0.6.0` | 音频回调线程与混流线程之间的 SPSC 无锁环形缓冲 | MIT OR Apache-2.0 |
| `rubato` | `5.1.1` | 抗混叠 Sinc 动态重采样（`default-features = false`） | MIT |
| `opus-pure` | `0.2.6` | 纯 Rust、零 C/FFI 的 Ogg Opus 编码器 | BSD-3-Clause |
| `hound` | `3.5.1` | 单文件 WAV 写入 | Apache-2.0 |
| `ureq` | `3` | 同步流式 HTTP 上传与探测（`native-tls-no-default`，使用平台原生 TLS） | MIT OR Apache-2.0 |
| `clap` / `serde` / `serde_json` / `anyhow` / `thiserror` / `sha2` / `time` / `uuid` / `ctrlc` / `libc` | 见 `Cargo.toml` | CLI 解析、序列化、错误处理、哈希、时间、UUID、信号与系统调用 | MIT / Apache-2.0 |

---

## 4. 常用构建、测试与静态检查命令

以下均在 `apps/recorder` 目录下执行：

```bash
cd apps/recorder

# 1. 开发构建 / 发布构建
cargo build
cargo build --release

# 2. 运行全部单元测试（当前含 199 个 lib 单测 + 8 个 bin 单测，覆盖状态机、重采样、Opus RFC 校验、崩溃恢复、IPC、上传等）
cargo test

# 运行指定模块测试（例如只测 encoder 或 uploader）
cargo test encoder::
cargo test uploader::

# 3. 严格 Clippy 检查（含未写 SAFETY 注释的 unsafe 块拦截，CI/提交前必跑）
cargo clippy --all-targets -- -D warnings -W clippy::undocumented_unsafe_blocks

# 4. 在 macOS/Linux 上交叉检查 Windows 平台代码是否可编译
cargo check --target x86_64-pc-windows-gnu --all-targets
```

> **开发规范提示**：
> - 本 crate 对 `clippy::undocumented_unsafe_blocks` 零容忍，新增任何 `unsafe` 代码块必须紧邻写出 `// SAFETY: ...` 说明不变量。
> - 在 macOS 上执行 `cargo check --target x86_64-pc-windows-gnu --all-targets` 时，`src/detect/macos_procs.rs` 中未加 `#[cfg(target_os = "macos")]` 的内部辅助结构会产生几条 `dead_code` 警告，属于已知现象，不影响 Windows 目标编译通过。

---

## 5. `heard_recorder` 作为库被 `apps/desktop` 嵌入的边界

`apps/desktop` 在 `Cargo.toml` 中通过路径依赖单向引入 `heard-recorder = { path = "../recorder" }`，以单进程模式运行托盘 UI 和采集引擎。修改 `apps/recorder` 时必须守住以下边界：

1. **单向依赖，零 UI / 服务端污染**：
   - `apps/recorder` 不得引入任何 GUI、托盘、WebView、数据库、转写或 LLM 依赖。
   - 无头 CLI 与 `apps/desktop` 共享同一套 `RecorderRuntime` 与 `config.json` / `outbox/` 契约；桌面壳与命令行工具操作同一 `<data_dir>` 时通过 `.config.lock` 和本机 IPC 协调，不会互相踩坏配置。
2. **核心嵌入接口（位于 `heard_recorder::runtime` 与 `cli` / `uploader`）**：
   - `RecorderRuntime::spawn(RuntimeStartupArgs) -> Result<RecorderRuntimeHandle>`：在独立线程 `heard-runtime` 中启动后台循环（包括本机 IPC 监听、会议感知、异步封存与上传），初始化就绪后返回可克隆的 `RecorderRuntimeHandle`。
   - `RecorderRuntimeHandle`：提供 `status_snapshot()`、`active_audio_apps()`、`subscribe_status(StatusListener)`、`start()`、`stop()`、`set_auto_detect()`、`apply_settings_delta(SettingsSaveDelta)`、`reload_config()`、`flush_outbox()`、`refresh_tcc()`、`test_server_connection()`、`dismiss_alerts()`、`shutdown_and_join()`。
   - **设置保存并发保护**：桌面端保存配置时应使用 `SettingsSaveDelta` 并附带读取表单时的 `cli::credential_fingerprint(&cfg)`，防止外部 CLI 在设置窗口打开期间旋转了服务端凭证而被静默覆盖。
   - **凭据不越界暴露**：`test_server_connection` 在用户未改动令牌输入框时，会在运行时内部自行解析当前有效令牌（含回环地址的 `0600` 本机令牌自动发现），并依次探测 `/healthz` 与 `GET /api/v1/capabilities`（旧服务端自动降级至 `GET /api/v1/hotwords`，`max_redirects(0)` 防重定向泄露 Header），绝不把明文令牌回传给 UI 层。
   - **信号接管**：嵌入模式下 `RuntimeStartupArgs::install_signal_handler` 默认为 `false`，由宿主通过 `external_stop_flag` 与 `install_termination_handler` 统一协调优雅退出。

---

## 6. macOS `.app` 打包脚本与本地调试排障

### 6.1 打包脚本（`scripts/bundle-macos-app.sh`）

脚本流程：
1. 按 `BUILD_PROFILE`（默认 `release`）构建 `heard-recorder`。
2. 组装 `target/macos/HeardRecorder.app/Contents/{MacOS/heard-recorder, Info.plist}`。
3. 使用 `plutil -lint` 校验 `macos/Info.plist`。
4. 使用 `codesign --force --deep --sign "${CODESIGN_IDENTITY:--}"` 签名并用 `codesign --verify --deep --strict` 校验。

快速 debug 打包（缩短开发迭代编译耗时）：

```bash
BUILD_PROFILE=debug ./apps/recorder/scripts/bundle-macos-app.sh
```

`macos/Info.plist` 关键项：
- `CFBundleIdentifier`: `local.heard.recorder`
- `LSMinimumSystemVersion`: `14.4`
- `LSUIElement`: `true`（隐藏 Dock 图标，无头运行不抢焦点）
- `NSAudioCaptureUsageDescription` 与 `NSMicrophoneUsageDescription`：系统权限弹窗必需文案，缺失会导致系统拒绝授权或崩溃。

### 6.2 本地调试要点

- **隔离测试状态目录**：调试 `daemon`、`config`、`outbox` 时务必传入临时 `--data-dir /tmp/heard-dev`，避免影响本机日常使用的 `~/Library/Application Support/heard-recorder`。
- **关注标准错误日志前缀**：运行时诊断信息统一输出到 `stderr`，按模块带有明确前缀，方便 `grep` 定位：
  - `recorder started:` / `daemon started:`：启动参数、采样率、设备名与排除列表
  - `mixer:`：重采样率动态调整与预录缓冲初始化
  - `blacklist:` / `detect:`：进程归户与黑名单热更新
  - `recovery:`：启动时 `staging/` 崩溃恢复与损坏 `outbox` 隔离
  - `uploader:`：上传成功、退避重试与永久失败记录
  - `wasapi:` / `ipc:`：Windows 采集流重建/降级与控制面告警
- **查看机器可读状态**：调试控制面或编写集成脚本时，在 `status` / `config get` / `blacklist get` / `whitelist get` / `outbox list` 后附加全局 `--json` 参数。
- **macOS TCC 权限重置**：如果调试 ad-hoc 签名包导致系统权限缓存错乱，可用系统自带工具重置该 Bundle ID 的授权记录后再通过 `open` 重新触发弹窗：

  ```bash
  tccutil reset Microphone local.heard.recorder
  ```
