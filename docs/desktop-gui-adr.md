# 桌面端托盘与配置界面架构决策记录（ADR）

> **状态**：待操作者审批（Issue #8，Review-gated，审批通过后解锁 Issue #9）
> **日期**：2026-12-13
> **基线提交**：`a3412c2`（`main` 分支）
> **一次性原型位置**：`/tmp/heard-gui-proto/`（未合入仓库，可随时重跑复现）

## 1. 结论与推荐方案

推荐采用 **方案 A（Tauri 2 单进程内嵌 `heard_recorder` 库）**，并强制采用 **关闭即销毁窗口（`destroy-on-close`）** 策略与 **零前端框架（纯原生 HTML/CSS/JS）** 配置页。

核心依据来自本机 macOS 实测（5 轮交替采样，每次静置 30 秒，0 错误）：

1. **内存与门禁**：方案 A 进程空载 RSS 中位数为 **106.94 MB**（范围 106.89 至 107.66 MB，`vmmap` 实际私有物理内存 **30.30 MB**），低于 120 MB 单进程门禁；方案 B（壳 + 独立 daemon）双进程合计空载 RSS 中位数已达 **118.80 MB**（范围 118.31 至 119.06 MB），一旦进入 10 秒预录或录音态必然突破 120 MB。
2. **窗口策略**：关闭配置页时销毁 `WebviewWindow` 会立刻释放 `com.apple.WebKit.WebContent` 进程，比隐藏窗口常驻（`hide-on-close`）少占 **26.95 MB** 残留 WebKit 进程内存（系统总 RSS 少 **27.17 MB**），代价仅是再次打开配置页耗时 **453 ms**（vs 隐藏唤醒 1.47 ms）。对低频配置页而言，销毁窗口明显更划算。
3. **macOS 权限与签名**：方案 A 只有单一 `.app` 包、单一 `CFBundleIdentifier`、单一 Developer ID 签名公证与单一 TCC 责任主体，避免双进程下 `launchd` 脱离父进程导致麦克风和 CoreAudio Process Tap 权限归属错乱。
4. **Windows 适配与工程量**：方案 A 直接进程内调用采集库，不要求在 Windows 上补齐并加固 Named Pipe IPC（当前 `apps/recorder/src/cli.rs` 中 `ControlServer` 仅实现 `#[cfg(unix)]`），也不存在 UI 与 daemon 版本错配或孤儿进程清理问题。
5. **边界不变**：桌面壳只做托盘状态、启停控录、基础配置、黑名单、离线 `outbox` 状态和权限引导，绝不引入转写、LLM、数据库或搜索逻辑；同进程继续暴露本机 `control.sock`，保持现有 CLI 与 MCP 控录能力兼容。

### 两项必须由操作者拍板的实测代价

实测暴露了两个在纯理论评估里容易忽略的事实，需在启动 Issue #9 前确认：

1. **macOS `WKWebView` 残留辅助进程**：调用 `window.destroy()` 后，`com.apple.WebKit.WebContent` 会退出，但 macOS 会把 `com.apple.WebKit.GPU` 与 `com.apple.WebKit.Networking` 两个系统 XPC 进程保留到宿主退出，合计多占 **45.83 MB**（中位数）RSS。若 120 MB 门禁严格按“主进程 + 系统 WebKit XPC 辅助进程总和”计算，则任何同进程内嵌 `WKWebView` 的方案在打开过一次配置页后都会达到 ~153 MB，此时应改选 **方案 C（纯原生托盘 `tao` + `tray-icon` + `muda`，56.22 MB RSS，0 个 WebKit 进程）**。
2. **Tauri 2 传递依赖含 5 个 `MPL-2.0` crate**：全依赖树零 GPL、零 LGPL，但 Tauri 2 在 macOS 和 Windows 目标下引入了 4 个仅构建期生效的 `MPL-2.0` 过程宏依赖（`cssparser`、`cssparser-macros`、`dtoa-short`、`selectors`）和 1 个极小运行期依赖（`option-ext 0.2.0`，来自 `dirs`）。`MPL-2.0` 属于文件级弱 Copyleft，不修改其源码时无传染性且商用安全，但超出 `AGENTS.md` 当前列明的 MIT / Apache-2.0 / BSD 范围，需明确是否放行。

---

## 2. 候选架构对比

本次原型实际构建并打包了 3 套独立可执行 `.app` 包，在同一套交替压测脚本中对比 `main` 纯命令行 daemon 基线：

- **基线（Baseline）**：`apps/recorder` 当前 `heard-recorder daemon`（`auto_detect=false`，无 GUI）。
- **方案 A（`HeardEmbeddedProto.app`）**：Tauri 2 单二进制，通过 Cargo 路径依赖直接链接 `heard_recorder` 库；启动时不创建窗口（`LSUIElement=true` + `ActivationPolicy::Accessory`），仅常驻菜单栏图标；点击配置项时懒加载 `WebviewWindow`，支持运行时切换 `destroy-on-close` 与 `hide-on-close`。
- **方案 B（`HeardIpcProto.app`）**：轻量 Tauri 2 前端壳，不链接音频采集依赖，通过 `<data_dir>/control.sock` 换行 JSON 协议与独立 `heard-recorder daemon` 子进程通信；`.app` 包内同捆 `heard-recorder` 可执行文件以保证分发口径一致。
- **方案 C（`HeardNativeTrayProto.app`）**：非 Tauri 纯 Rust 托盘（`tao 0.38` + `tray-icon 0.28` + `muda 0.22`），同进程内嵌 `heard_recorder`，进程内完全不链接 `WKWebView`。配置界面需改为打开本机临时回环网页，或拉起独立短生命周期配置窗进程并在关闭时退出。

| 维度 | 基线（CLI daemon） | 方案 A（Tauri 2 内嵌，销毁窗口） | 方案 A（Tauri 2 内嵌，隐藏窗口） | 方案 B（Tauri 2 薄壳 + IPC） | 方案 C（纯原生托盘，无 WebView） |
| --- | --- | --- | --- | --- | --- |
| 进程模型 | 1 个 CLI 后台进程 | 1 个 `.app` 进程 | 1 个 `.app` 进程 | UI 进程 + daemon 进程 | 1 个 `.app` 进程 |
| 应用进程空载 RSS（30s，中位数） | 13.05 MB | **106.94 MB** | 107.31 MB | 118.80 MB（壳 105.75 + daemon 13.06） | **56.22 MB** |
| 系统残留 WebKit XPC RSS（30s） | 0 MB（0 进程） | 45.83 MB（2 进程） | 72.78 MB（3 进程） | 45.52 MB（2 进程） | **0 MB（0 进程）** |
| 系统总 RSS（应用 + WebKit XPC） | 13.05 MB | 152.86 MB | 180.03 MB | 164.12 MB | **56.22 MB** |
| 实际物理占用（`vmmap` Footprint） | 4.19 MB | 30.30 MB | 31.00 MB | 33.85 MB | **15.70 MB** |
| 打开配置页前空载 RSS | 13.05 MB | 81.77 MB（Footprint 18.5 MB） | 81.89 MB | 93.31 MB | 56.22 MB |
| 配置页冷启动耗时（中位数） | 不适用 | 453.21 ms | 356.54 ms（热唤醒 1.47 ms） | 477.09 ms | 依赖浏览器或子进程 |
| `.app` 包体积（`du -sh`，未 strip） | 3.7M 单二进制 | 8.0M（完整链接预估 ~9.5M） | 8.0M | 11M（11,544 KB） | 1.8M（完整链接预估 ~3.5M） |
| 剥离符号后二进制体积（`strip -x`） | 3.0M | 6.4M（完整链接预估 ~7.5M） | 6.4M | 9.1M（6.1M 壳 + 3.0M daemon） | 1.5M |
| macOS TCC 与签名身份 | 终端或 launchd 继承，易错乱 | **单一 `.app` 身份** | 单一 `.app` 身份 | 双二进制，责任归属复杂 | **单一 `.app` 身份** |
| Windows IPC 改造成本 | 无 GUI | **零（进程内调用）** | 零 | 高（需新增 Named Pipe + 权限 DACL + 进程托管） | 零（进程内调用） |
| UI 崩溃与录音隔离 | 无 UI | 同进程（配置页极薄，几乎零复杂逻辑） | 同进程 | 进程隔离（但若父进程托盘拉起子进程仍受限于退出策略） | 同进程（或浏览器隔离） |
| 许可证状态（macOS + Windows） | 全宽松 | 零 GPL/LGPL；含 5 个 `MPL-2.0`（仅 1 个运行期） | 同左 | 同左 | **100% 宽松（零 `MPL-2.0`）** |

---

## 3. 实测方法、原始数据与瓶颈拆解

### 测试环境与方法

- **测试机器**：Apple Silicon (`arm64`)，10 核 CPU，macOS 27.0.1（Build `26A434`），`rustc 1.100.1`。
- **负载说明**：基准启动前 `uptime` 负载为 `12.70 9.78 7.37`（存在宿主常驻后台负载）。为消除时间漂移和系统缓存偏置，压测脚本 `/tmp/heard-gui-proto/run_perf_bench.py` 在 5 轮中轮转执行顺序，每轮严格串行运行全部 5 个变体，每次静置满 **30 秒**，并在每次运行结束前验证 `ping` 存活、窗口状态与配置加载成功（全 25 次运行错误数 `errors = 0`）。
- **公平口径**：所有变体使用同一份 `auto_detect = false` 配置文件，保证处于一致的 `idle` 状态；配置页渲染后主动回调 Rust `report_window_ready` 命令，避免“空窗口或脚本未执行导致假快”。
- **复现命令**：
  - 编译与打包：`cargo build --manifest-path /tmp/heard-gui-proto/Cargo.toml --release && /tmp/heard-gui-proto/package_apps.sh`
  - 5 轮交替性能基准：`python3 /tmp/heard-gui-proto/run_perf_bench.py`
  - 实机窗口截图与交互验证：`python3 /tmp/heard-gui-proto/capture_live_screenshots.py`

### 5 轮交替实测汇总（中位数与 min..max 范围，n=5）

完整逐轮原始数据归档在 `/tmp/heard-gui-proto/logs/perf_bench_5rounds.json`。

| 变体 | 应用进程 RSS (`ps -o rss=`) | 残留 WebKit XPC RSS | 系统总 RSS | 物理内存 Footprint (`vmmap`) | 冷开延迟 (ms) | DOM Ready (ms) | 额外指标 | 错误数 |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `baseline` | 13.05 MB (13.00..13.11) | 0.00 MB | 13.05 MB | 4.19 MB (4.16..4.27) | - | - | `heard-recorder status` 正常 | 0 |
| `A_destroy` | **106.94 MB** (106.89..107.66) | 45.83 MB (39.22..45.97) | 152.86 MB (146.88..153.17) | 30.30 MB (30.30..30.80) | 453.21 (361.56..477.36) | 131 (130..135) | 打开前 RSS 81.77 MB | 0 |
| `A_hide` | 107.31 MB (106.69..107.48) | 72.78 MB (72.47..82.53) | 180.03 MB (179.78..189.22) | 31.00 MB (30.90..31.20) | 356.54 (328.02..456.23) | 133 (132..134) | 热唤醒 1.47 ms (1.33..1.52) | 0 |
| `B_destroy` | 118.80 MB (118.31..119.06) | 45.52 MB (44.88..46.36) | 164.12 MB (163.47..165.16) | 33.85 MB (33.80..34.35) | 477.09 (466.37..494.97) | 136 (135..155) | 3 次 IPC 合计 RTT 0.43 ms (0.41..0.66) | 0 |
| `C_native` | **56.22 MB** (55.98..56.28) | 0.00 MB | 56.22 MB | 15.70 MB (15.70..15.80) | - | - | 全程零 WebKit 进程 | 0 |

### 关键数字的瓶颈解释

1. **为什么纯原生托盘 (`C_native`) 就有 56.22 MB `ps -o rss=`，比命令行 daemon (13.05 MB) 多 43 MB？**
   通过 `vmmap -summary` 拆解确认：`C_native` 的实际私有物理内存（Physical footprint）只有 **15.70 MB**（相比 daemon 的 4.19 MB 仅增加 11.5 MB）。多出的 ~40 MB RSS 来自 macOS `AppKit`、`CoreGraphics` 与 `HIToolbox` 动态库共享缓存（dyld shared cache）的只读页映射，多个 AppKit 应用在内核中共享同一份物理页，`ps -o rss=` 会把它们计入每个进程的驻留集。
2. **为什么 Tauri 2 在打开窗口前是 81.77 MB，打开再销毁后变成 106.94 MB 且不再回落？**
   打开窗口前，`HeardEmbeddedProto` 的 Physical footprint 仅 **18.5 MB**（比 `C_native` 多 2.8 MB 私有内存，其余 ~23 MB 为链接 `WebKit.framework` 引入的只读共享页）。首次构造 `WKWebView` 后，WebKit 在宿主进程内初始化 `WebKit Malloc` 内存池与框架状态，Physical footprint 升至 **30.30 MB**，`ps -o rss=` 升至 **106.94 MB**，且 WebKit 不会在销毁窗口后把这些框架全局缓存归还给操作系统。同时，macOS 会在 `launchd` 下拉起 3 个 XPC 进程：销毁窗口会立刻终止 `com.apple.WebKit.WebContent`（约 32 至 36 MB），但 `com.apple.WebKit.GPU`（约 27 至 31 MB）和 `com.apple.WebKit.Networking`（约 13 至 17 MB）由系统进程池保活，直到主应用退出才全部归零（实测主进程退出后 1 秒内 3 个辅助进程全部消失）。
3. **为什么方案 B 的 `control.sock` 很快（0.43 ms），整体依然落后？**
   IPC 本身完全不是延迟瓶颈（单次 `status` 往返中位数 0.42 ms，冷开延迟差异 477 ms vs 453 ms 基本在噪声范围内）。方案 B 落后的根本原因是进程翻倍带来的固定开销：独立 daemon 额外增加 **13.06 MB** RSS、**3.55 MB** 私有物理内存，以及 **3.0 MB**（strip 后）重复打包的 Rust 标准库与依赖体积。
4. **体积口径说明**：
   原型 workspace 启用了 `lto = "thin"` 与 `codegen-units = 1`，且原型进程未实例化 `MacosTapCapture`、`MicCapture`、`AudioMixerHandle` 与 `Uploader`，LTO 裁掉了这些未引用符号。`apps/recorder` 默认 release 编译的单二进制为 **3.7 MB**（strip 后 **3.0 MB**）；在 Issue #9 完整接入采集与上传链路后，方案 A 的 `.app` 包预计在 **9.0 至 9.5 MB**（strip 后约 **7.5 MB**），仍小于方案 B 的 **11.3 MB**（strip 后 **9.1 MB**）。

---

## 4. 实机 Live 验证记录（macOS）

已对 `HeardEmbeddedProto.app`（方案 A）和 `HeardIpcProto.app`（方案 B）执行完整 macOS 实机验证，全部通过：

1. **托盘无 Dock 常驻与弹窗生命周期**：
   - 两个 `.app` 均配置 `LSUIElement = true` 与 `ActivationPolicy::Accessory`，启动后不在 Dock 出现，仅保留菜单栏托盘。
   - 触发打开设置页后，懒加载创建 760x560 原生窗口，通过 Tauri `invoke` 读取真实 `config.json`、`outbox` 统计与黑名单并完成 DOM 渲染（实机截图归档于 `/tmp/heard-gui-proto/screenshots/variant-a-settings.png` 与 `/tmp/heard-gui-proto/screenshots/variant-b-settings.png`，已人工核验文字、表单项、徽章和状态值渲染完整）。
   - 关闭窗口后 `window_open` 立即变为 `false`，`RunEvent::ExitRequested` 拦截退出信号，静置 30 秒后 `ping` 与 `control.sock` 控录仍正常响应。
2. **模拟与真实 TCC 权限状态检查**：
   - 在 `HeardEmbeddedProto.app` 内执行被动权限探针（不弹出阻塞系统授权框），实测返回：
     - `microphone_status`: `Authorized`（调用 `AVCaptureDevice authorizationStatusForMediaType:"soun"`）
     - `tap_api_supported`: `true`（调用 `heard_recorder::capture::macos_tap::probe_tap_bundle_id_support()`）
     - `bundle_id`: `app.heard.recorder.proto.embedded`
     - `signing_status`: `adhoc-signed`
     - `usage_descriptions_present`: `true`（`Info.plist` 含 `NSMicrophoneUsageDescription` 与 `NSAudioCaptureUsageDescription`）
     - `audio_process_count`: `38`（实时枚举 CoreAudio 音频进程）
   - 在 `HeardIpcProto.app` 内确认真实 `control.sock` 联调：写入 `auto_detect = true` 后，后台 `heard-recorder daemon` 实际进入 `standby_preroll`，UI 经 Unix Socket 0.27 ms 内拉回实时状态。

---

## 5. macOS TCC 与 Windows 托盘工程影响分析

### macOS（≥ 14.4）

- **方案 A**：非沙盒直发 + Developer ID 签名与公证（Notarization），`Info.plist` 声明 `NSMicrophoneUsageDescription`、`NSAudioCaptureUsageDescription` 与 `LSUIElement = true`。首次录音触发系统授权时，TCC 数据库直接绑定到 `heard.app` 的 `CFBundleIdentifier` 与签名要求（Designated Requirement），后续版本升级只要保持同一 Developer ID 与 Bundle ID，用户无需反复重授权限。
- **方案 B**：存在经典的 macOS TCC 责任主体撕裂。
  - 若由 `launchd`（`SMAppService` / `LaunchAgent`）独立托管 `heard-recorder daemon`，其 `responsible_ppid = 1`，TCC 不会把权限归到 `heard.app`，裸 Mach-O 命令行二进制缺少 `Info.plist` 描述字段时甚至会触发麦克风静默失败或系统终止进程，必须额外打成嵌套辅助 `.app` 并独立签名。
  - 若改为由 UI `.app` 直接 `spawn` 子进程以借用父进程 TCC 身份，则 UI 退出或崩溃时子进程失去托管与权限一致性，方案 B 原本主张的“UI 与录音彻底解耦”反而失效。
- **CoreAudio 红线核对**：方案 A 仅在配置页使用 `WKWebView`，不启用任何浏览器媒体采集或 Apple VPIO，不触碰 `AGENTS.md` 中的 CoreAudio Process Tap 红线；音频回调仍在独立的 Rust 实时线程与无锁 `ringbuf` 中运行，不被主线程 UI 事件循环阻塞。

### Windows（10 / 11）

- **方案 A**：Tauri 2 复用系统预装的 WebView2 Runtime，安装包不内置 Chromium，预计 NSIS / MSI 安装包仅约 6 至 9 MB。托盘通过 `tray-icon` 调用原生 `Shell_NotifyIconW`，支持左键/右键菜单与状态提示；Windows 下关闭销毁 `WebviewWindow` 时，WebView2 子进程会彻底退出，不存在 macOS 上 `WebKit.GPU` / `WebKit.Networking` 常驻现象。进程内直接驱动二期 `wasapi-rs` Process Loopback 与 `cpal` 麦克风采集，无需跨进程传递状态或实现 Windows Named Pipe。
- **方案 B**：必须把 `apps/recorder/src/cli.rs` 的 Unix Socket 控制面重写为跨平台抽象（Windows Named Pipe + 当前用户安全描述符 DACL 防止同机低权限进程注入），额外处理安装升级时的后台进程锁文件占用（Windows 无法覆盖运行中的 `.exe`）与双可执行文件的代码签名信任。

---

## 6. 依赖许可证审计

使用 `cargo metadata --format-version 1 --filter-platform <target>` 对 macOS (`aarch64-apple-darwin`) 与 Windows (`x86_64-pc-windows-msvc`) 双目标做了全传递依赖审计：

| 候选目标 | macOS crate 总数 | Windows crate 总数 | GPL / LGPL 传染性依赖 | `MPL-2.0` 依赖明细 |
| --- | --- | --- | --- | --- |
| 现有 `heard-recorder` | 180（全平台图） | 同左 | **0**（`r-efi` 为 `MIT OR Apache-2.0 OR LGPL-2.1-or-later`，按 MIT/Apache-2.0 使用） | 0 |
| 方案 A (`proto-tauri-embedded`) | 302 | 297 | **0** | 5 个：`cssparser 0.38.0`、`cssparser-macros 0.7.1`、`dtoa-short 0.3.5`、`selectors 0.41.0`（均仅限构建期 proc-macro），`option-ext 0.2.0`（运行期，来自 `dirs-sys`） |
| 方案 B (`proto-tauri-ipc`) | 244 | 251 | **0** | 同方案 A（5 个） |
| 方案 C (`proto-native-tray`) | 163 | 140 | **0** | **0**（全栈纯 MIT / Apache-2.0 / BSD / Zlib / Unicode-3.0） |

核心直接依赖许可证核对：`tauri 2.13`（MIT OR Apache-2.0）、`wry 0.58`（MIT OR Apache-2.0）、`tao 0.38`（Apache-2.0）、`tray-icon 0.28`（MIT OR Apache-2.0）、`muda 0.22`（MIT OR Apache-2.0）。所有前端静态资源为自写纯 HTML/CSS/JS，零 npm 第三方运行时依赖。

---

## 7. Issue #9 生产落地前需注意的代码结构改动

若方案 A 获批，Issue #9 实施前需在 `apps/recorder` 做一次小范围解耦：

1. 当前 `ActiveDaemonCapture`、`UploaderHandle` 与 `cmd_daemon_platform` 主循环位于 `apps/recorder/src/main.rs`，尚未暴露给库调用方。需将其抽离为 `heard_recorder::runtime::RecorderRuntime`（或 `DaemonHandle`），提供无阻塞的 `start` / `stop` / `status` / `reload_config` / `shutdown` 句柄。
2. 保留 `apps/recorder` 纯命令行二进制（供服务器或无桌面环境使用），桌面壳放在独立 crate（例如 `apps/recorder-desktop` 或 workspace 子包）中引用 `heard_recorder` 库，不污染无头 CLI 的依赖树与 3.7 MB 体积。
3. 桌面壳内嵌运行 `RecorderRuntime` 时继续绑定 `control.sock`，确保现有 `heard-recorder status / start / stop` CLI 命令无缝复用。

---

## 8. 需操作者确认的拍板问题

请在启动 Issue #9 前确认以下 3 个问题：

1. **最终架构方向**：是否批准 **方案 A（Tauri 2 单进程内嵌 `heard_recorder` + `destroy-on-close` 懒加载纯 HTML 配置页）**？如果希望彻底消除 macOS 上 ~45.8 MB 的 WebKit XPC 残留进程，是否改为 **方案 C（纯原生托盘 + 临时本地浏览器/独立配置子进程）**？
2. **120 MB 内存门禁口径**：是否确认门禁按“应用自身进程 `ps -o rss=`（方案 A 实测 106.94 MB，私有物理内存 30.30 MB）”验收，接受 macOS 系统级 `WebKit.GPU` / `WebKit.Networking` XPC 缓存？
3. **`MPL-2.0` 传递依赖放行**：是否允许 Tauri 2 携带的 4 个构建期 `MPL-2.0` crate 与 1 个运行期 `option-ext 0.2.0`（`MPL-2.0`，未修改源码，无 GPL/LGPL 传染性）？若坚持运行期零 `MPL-2.0`，需改选方案 C。
