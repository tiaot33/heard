# Heard Desktop 组件架构说明

本文档面向 `apps/desktop` 维护者与相邻组件开发者，说明桌面端壳的边界、单进程内嵌 `RecorderRuntime` 的内部协作、跨平台适配方案、技术选型理由及已知限制。

---

## 1. 利益相关方与关注点

| 利益相关方 | 核心关注点 | 对应章节 |
| --- | --- | --- |
| **桌面端维护者** | UI 线程与录音线程如何通信？表单并发保存、窗口关闭与托盘刷新如何不丢状态、不卡顿？ | 第 3 节、第 4 节 |
| **采集核心开发者（`apps/recorder`）** | 桌面端如何调用 `RecorderRuntime`？是否反向污染无头 CLI 依赖或破坏 `control.sock` / Named Pipe 兼容？ | 第 2 节、第 3 节 |
| **安全与发布负责人** | 凭证和 URL 如何防泄露与防篡改？许可证、沙盒/权限与签名公证约束是什么？ | 第 2 节、第 4 节、第 5 节 |
| **终端用户** | 后台常驻内存高不高？打开设置快不快？离线或权限异常时系统会怎么表现？ | 第 4 节、第 5 节、第 6 节 |

---

## 2. 系统上下文与边界

`apps/desktop` 严守整仓「采集端与处理端彻底解耦」红线：

- **职责范围内**：菜单栏/系统托盘展示与控录、自动会议检测开关、手动带标题/标签开录、离线上传队列（`outbox`）状态与手动触发、服务端地址与 Token 配置、会议应用与排除应用名单管理、平台权限引导与基础诊断。
- **严禁进入本组件**：音频转写（ASR）、说话人分离/声纹、LLM 纪要、SQLite 数据库、全文或向量检索。
- **对外通信契约**：
  - 与 `apps/server`：仅由内嵌的 `heard_recorder` 上传器主动发起 HTTP 请求（上传走 `POST /api/v1/ingest/upload`，连接探测走 `/healthz` 与 `GET /api/v1/capabilities`，旧服务端自动降级至 `GET /api/v1/hotwords`）；打开 Web 管理台仅调用系统浏览器访问校验通过的 `http(s)://` 根地址，不附带凭证。
  - 与 `heard-recorder` CLI / 外部控制方：同进程继续监听 `<data_dir>/control.sock`（macOS）或 `\\.\pipe\heard-recorder-<hash>`（Windows），保持本地控制协议 100% 兼容。
  - 依赖方向：`apps/desktop` 单向依赖 `apps/recorder` 库目标（`heard_recorder`），绝不反向把 GUI 依赖引入 `apps/recorder`。

```mermaid
flowchart LR
    User["终端用户"] -->|"点击托盘 / 编辑设置"| Desktop["apps/desktop（Heard 原生单进程壳）"]
    CLI["heard-recorder CLI / 外部控录"] -->|"本地 IPC：control.sock / Named Pipe"| Desktop
    Desktop -->|"HTTP 主动推送：/api/v1/ingest/upload 等"| Server["apps/server（Go 服务端）"]
    Desktop -->|"校验后唤起默认浏览器"| Browser["系统浏览器（Web 管理台）"]
    Desktop -->|"读取 / 原子写入"| Disk["本地数据目录（config.json / desktop.json / outbox）"]
    Desktop <-->|"CoreAudio Process Tap + 麦 / WASAPI"| OS["操作系统音频与隐私权限层"]
```
*图 1：`apps/desktop` 系统上下文与外部交互边界*

---

## 3. 单进程内嵌架构与线程/消息流

桌面端以单一操作系统进程运行，核心由 **UI 主线程（`nsh` 事件循环）**、**后台运行期线程（`heard-runtime`）** 与 **按需短生命周期工作线程** 组成。

### 3.1 线程协作与数据流

1. **启动顺序（`main.rs`）**：
   - 解析 CLI 参数并确保 `<data_dir>` 存在；
   - 先注册操作系统终止信号处理器（`install_termination_handler`），把共享 `early_stop` 传入 `RecorderRuntime::spawn(startup)`，避免启动等待文件锁期间收到 `SIGTERM` 残留控制套接字；
   - 注册 `runtime.subscribe_status(...)` 回调，将 `RuntimeStatusSnapshot` 序列化后通过 `nsh_engine::HostChannel` 推给 UI 线程的 `status_update` 事件；
   - 启动 `platform::run_app(...)` 主事件循环；退出前调用 `runtime.shutdown_and_join()` 优雅收尾。
2. **禁止在 UI 线程做阻塞 I/O**：
   - 所有可能耗时或阻塞的操作——`start()`、`stop()`、`set_auto_detect()`、`apply_settings_delta()`、`flush_outbox()`、`refresh_tcc()`、`test_server_connection()`、`discover_installed_apps()` 与优雅停机 `shutdown_and_join()`——全部派发到独立短生命周期线程，完成后经 `HostChannel` 发送事件回 UI 线程更新信号（`Signal`）。

```mermaid
sequenceDiagram
    participant UI as "UI 主线程（nsh 视图与托盘）"
    participant Worker as "短命工作线程（保存 / 控录 / 探测）"
    participant RT as "heard-runtime 线程（RecorderRuntime）"
    participant FS as "本地磁盘（config.json / outbox）"

    RT->>UI: "subscribe_status -> HostChannel（status_update）"
    Note over UI: "更新 status_sig；按需触发托盘重绘与系统告警通知"
    UI->>Worker: "点击保存设置 -> spawn_settings_save（SettingsSaveDelta）"
    Worker->>RT: "runtime.apply_settings_delta(delta)"
    RT->>FS: "加 .config.lock -> 校验凭证指纹 -> 原子写 config.json"
    RT-->>Worker: "返回 ConfigApplyOutcome（含运行期警告）"
    Worker->>UI: "HostChannel（save_done / save_failed）"
    UI->>FS: "重新读取 config.json 并合入排队中的后续编辑"
```
*图 2：UI 主线程、工作线程与内嵌 `RecorderRuntime` 的异步交互时序*

### 3.2 关键内部机制

- **串行单飞保存管线（`model.rs::SettingsFormState`）**：
  - 为防止用户在一次保存尚未落盘时继续修改导致并发乱序或覆盖外部 CLI 修改，表单维护 `baseline`、`draft`、逐字段修订号（`FieldRevisions`）以及 `Idle` / `InFlight { active, queued }` 状态机。
  - 每次保存只提交相对于 `baseline` 的最小增量 `SettingsSaveDelta` 并携带 `expected_credential_fingerprint`；保存进行中的新修改会冻结在 `queued` 槽位，待前一次 `save_done` 回来重新读取磁盘最新 `config.json` 后，再基于新基线计算增量并重放未提交修改。
  - 若 `config.json` 启动时读取失败（`baseline.load_error.is_some()`），禁止保存并显示横幅，防止默认配置覆盖用户损坏的文件。
- **单窗口复用与几何记忆（`main.rs::SettingsPlacementMemory`）**：
  - 「Heard 设置」（默认 `820×820`）与「开始录音」快捷窗（`480×330`）复用同一个懒挂载原生窗口（`id("settings")`），关闭按钮设为 `close_on_press = false`（点击关闭仅隐藏窗口，保持托盘常驻，并清空未保存的临时 Token 输入与连接探测状态）。
  - 这样设计既避免多窗口在 macOS 上隐藏/恢复互相抢焦点，又规避框架内多窗口关闭时的资源泄漏；窗口切换到快捷窗再返回设置窗时，由 `SettingsPlacementMemory` 还原之前的普通尺寸、最大化或全屏状态。
- **连接探测防过期（`model.rs::ConnectionTestState`）**：
  - 探测开始时记录非敏感结构化上下文 `ProbeContext`（包含有效 URL、覆盖标志、凭证指纹与 Token 版本号）；若探测在途期间用户修改了 URL/Token 或后台快照发生变化，迟到的探测结果会被自动丢弃，避免界面误报旧结果。
- **告警通知去重**：
  - UI 监听 `primary_alert(&status.alerts)`，仅当主告警类型（`PlatformAlertKind`）变化时调用一次系统原生通知，避免 250ms/1s 轮询刷屏。

---

## 4. 平台抽象层与 OS 差异

桌面端把操作系统差异收敛在 `platform.rs`、`tray.rs` 及少量 `cfg(target_os = ...)` 条件编译点中：

| 维度 | macOS 实现 | Windows 实现 |
| --- | --- | --- |
| **应用呈现形态** | `ActivationPolicy::Accessory` + `Info.plist` `LSUIElement=true`（纯菜单栏应用，不占 Dock）；`keep_alive_on_close = true` | `#![windows_subsystem = "windows"]` 无控制台窗口；`skip_taskbar = true`（仅驻留系统托盘） |
| **托盘菜单机制** | `computed` 监听 `TrayRenderKey`（录音态按**整秒**去重而非 250ms 子帧），变化时原地更新 `NSMenu` 并支持彩色状态文字（如红点 `● 录音 01:23`） | 因 Win32 `TrackPopupMenuEx` 在弹出时捕获 `HMENU` ID 且 `nsh 0.9.0` 每次 `set_tray` 会重建回调表，采用**双轨设计**：右键菜单仅在切换语言时注册一次（点击时实时读取状态，永不失效）；左键点击通过 `popup_menu` 即时渲染含实时状态的动态菜单 |
| **权限与签名身份** | 单一 `.app` Bundle ID（`app.heard.desktop`）；`entitlements.plist` 保持**非沙盒**（满足 CoreAudio Process Tap 红线），仅声明 `com.apple.security.device.audio-input`；首次请求麦克风走 `cidre` `AVCaptureDevice`，已决定后跳转 `x-apple.systempreferences` | 通过 `ms-settings:privacy-microphone` 与 `ms-settings:sound` 打开系统设置；无 macOS 式 TCC 预探针 |
| **已安装应用发现** | 扫描 `/Applications`、`/System/Applications`、`~/Applications`（深度上限 2、条目上限 2000，跳过符号链接、FIFO 与超大 plist 防阻塞） | 读取 HKLM（含 `WOW6432Node`）与 HKCU 的 `Uninstall` 注册表并补充 ToolHelp32 当前运行进程，过滤系统进程与安装/卸载程序 |
| **系统语言探测** | `CoreFoundation` `CFLocaleCopyPreferredLanguages`，回退环境变量 | Win32 `GetUserPreferredUILanguages` → `GetUserDefaultLocaleName`，回退环境变量 |
| **浏览器与目录打开** | `/usr/bin/open`（打开 HTTP URL 前经 `validate_http_url` 严格过滤控制字符、凭证与危险协议） | 浏览器直调 `ShellExecuteW("open", ...)`（不经过 shell），目录调用 `explorer` |
| **分发形态** | `Heard.app` + `UDZO` `.dmg`（可选 Developer ID + Notarization） | Inno Setup 6 用户级安装器（`PrivilegesRequired=lowest`，零 UAC）+ 绿色便携 `.zip` |

---

## 5. 核心架构决策记录（为何选用 `longbridge/nsh 0.9.0` 单进程内嵌）

完整 4 方案实测数据与原始基准见 [docs/desktop-gui-adr.md](../../../docs/desktop-gui-adr.md)，此处浓缩与 `apps/desktop` 长期维护直接相关的关键决策：

### 决策 1：单进程内嵌 `RecorderRuntime`，放弃「UI 薄壳 + 独立守护进程 IPC」
- **回应关注点**：macOS 隐私权限一致性、内存占用、安装与生命周期复杂度。
- **依据与取舍**：双进程方案在 macOS 上会造成 `.app` 与独立 daemon 的 TCC 权限归属撕裂，空载内存也更高（118.80 MB + WebKit 辅助进程），且需要额外管理进程拉起/守护。单进程内嵌既统一了 `app.heard.desktop` 权限身份，又保留 `control.sock` / Named Pipe 兼容现有 CLI。

### 决策 2：选用 `longbridge/nsh 0.9.0` 纯 Rust 模式（`default-features = false`）
- **回应关注点**：零辅助进程内存控制、设置窗响应速度、100% 宽松开源许可证合规、保留独立原生桌面窗体验。
- **与其他候选方案的权衡**：
  - **对比 Tauri 2（WebView）**：Tauri 2 在 macOS 上会由 `launchd` 拉起 WebKit XPC 辅助进程（关窗后仍残留约 40 MB，压测偶发飙至 195 MB），冷开设置窗约 367 ms，且依赖树含 `MPL-2.0` crate；`nsh` 纯 Rust 模式 **0 个辅助进程**（实测总空载 RSS 中位数 110.69 MB，实际私有物理内存 `vmmap` 28.70 MB），设置窗冷启 **20.23 ms**，macOS 与 Windows 双目标传递依赖 **0 GPL / 0 LGPL / 0 MPL-2.0 / 0 QuickJS**。
  - **对比纯原生托盘 + 临时本地网页（方案 C+）**：方案 C+ 内存与体积更低（58.62 MB / ~3.5 MB），但设置页寄宿在浏览器标签中，无法提供独立原生桌面窗体验。
- **接受的代价与缓解措施**：
  - `longbridge/nsh` 处于 `0.x` 早期迭代期 → 在 `Cargo.toml` 中精确锁死 `=0.9.0` 且仅在 `apps/desktop` 单一 crate 内引用，UI 业务逻辑抽离至与框架解耦的 `model.rs` / `i18n.rs` / `platform.rs`，降低未来替换或升级成本。
  - 二进制自带布局与原生控件桥接导致包体略大（~12 MB 级）→ 启用 `lto = "thin"`、`codegen-units = 1` 与 macOS `strip -x` 控制体积。

---

## 6. 已知限制与待实测项

1. **Windows 真机尚未实测（待验证）**：
   - `nsh-platform-windows` 渲染、高 DPI 缩放、中文 IME 输入稳定性、双轨托盘交互、以及与 `wasapi-rs` Process Loopback 同进程共存尚未在真实 Windows 10/11 机器上运行验证；当前仅通过 Linux 交叉 `clippy` 与 GitHub Actions `windows-latest` 构建打包流水线验证编译与打包产物生成。
2. **macOS Release 仅覆盖 Apple Silicon**：
   - `.github/workflows/desktop-release.yml` 目前仅构建 `aarch64-apple-darwin`（`package-macos.sh` 支持通过 `--target x86_64-apple-darwin` 手动构建 Intel 包，但未纳入自动发布矩阵）。
3. **签名与公证依赖外部证书**：
   - 在仓库配置 Apple Developer ID 与 Windows 代码签名 Secrets 前，发布产物为 ad-hoc 签名 / 未签名状态（macOS 升级重授 TCC、Windows SmartScreen 提示）。
4. **操作系统音频能力固有限制**：
   - macOS 不暴露「系统音频录制」TCC 状态的只读查询 API，只能靠首次录音触发弹窗及静音 Watchdog 告警辅助引导。
   - Windows Process Loopback 一次仅能排除一个活跃黑名单进程树，且在 `AudioCategory_Communications` 降级到设备级 Loopback 时会录下整机输出。
5. **待决演进项**：
   - 自动更新检查机制尚未引入（当前依赖 GitHub Releases 手动下载覆盖升级）。
   - macOS 开机自启（Login Item）尚未在设置页提供开关（Windows 安装器已提供开机自启注册表可选项）。
