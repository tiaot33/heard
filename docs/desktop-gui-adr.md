# 桌面端托盘与配置界面架构决策记录（ADR）

> **状态**：待操作者审批（Issue #8，Review-gated，审批通过后解锁 Issue #9）
> **日期**：2026-12-13
> **基线提交**：`a3412c2`（`main` 分支）
> **一次性原型位置**：`/tmp/heard-gui-proto/`（未合入仓库，含全部 4 套原型源码、`.app` 包、实机截图与原始基准 JSON）

## 1. 结论与决策建议

本次在 macOS (`arm64`, `rustc 1.100.1`) 上构建并实测了 4 套桌面壳原型，全面对比 `main` 纯命令行 daemon 基线：

- **方案 A**：Tauri 2 单进程内嵌 `heard_recorder`（对比 `destroy-on-close` 与 `hide-on-close`）
- **方案 B**：Tauri 2 薄壳 + 独立 `heard-recorder daemon`（经 `control.sock` IPC）
- **方案 C / C+**：纯 Rust 轻量托盘（`tao` + `tray-icon` + `muda`）内嵌 `heard_recorder`，零进程内 WebView（方案 C+ 配套按需 `127.0.0.1` 一次性令牌本地浏览器配置页）
- **方案 D**：`longbridge/nsh` 0.9.0（Native Shell 纯 Rust 模式，`default-features = false`，零 QuickJS、零 WebView）内嵌 `heard_recorder`

**淘汰结论**：直接淘汰 **方案 B（薄壳 + IPC）** 与 **方案 A 的 `hide-on-close` 策略**。方案 B 双进程空载即达 **118.80 MB** RSS（加残留 WebKit XPC 达 **164.12 MB**），安装包最大（11M），且在 macOS 引入 TCC 双主体权限撕裂、在 Windows 强迫补齐 Named Pipe IPC；`hide-on-close` 多占 27 MB 系统内存只换低频设置页热唤醒，收益不对等。

**在剩余 3 套单进程内嵌方案中的选型建议**：

1. **若坚持“应用内独立原生设置窗口”为必需体验，推荐方案 D（`longbridge/nsh` 纯 Rust）**。它在本次同轮交替实测中同时解决了方案 A 的两个硬伤：
   - **全系统总空载 RSS 为 110.69 MB**（范围 107.69 至 113.44 MB，`vmmap` 私有物理内存 **28.70 MB**，**0 个辅助进程**），即使按最严格的“含所有系统辅助进程”口径也稳过 120 MB 门禁（同期同轮方案 A 为 109.45 MB 应用 + 39.55 MB WebKit XPC = **149.41 MB**，且第 4 轮出现 1 次 `WebContent` 未及时退出的毛刺飙至 195.30 MB）。
   - **配置窗冷启动仅 20.23 ms**（比 Tauri 2 的 366.77 ms 快 18 倍），菜单栏原生支持彩色状态文字（如 `● REC`）。
   - **许可证 100% 严格合规**：macOS（278 crate）与 Windows（262 crate）传递依赖 **零 GPL、零 LGPL、零 MPL-2.0、零 QuickJS**。
   - **必须接受的代价**：`longbridge/nsh` 是 2026-10 刚发布到 crates.io 的 `0.9.0` 早期框架（需锁死版本防破坏性升级），包体较大（13M `.app` / 11.1 MB strip 后二进制），且其 Windows 后端虽已在源码与 CI 核实，但尚未在真机 Windows 上实测。
2. **若可接受“点托盘设置后在系统默认浏览器打开本地配置页”，最简稳健之选是方案 C+（`tao` + `tray-icon` + `muda` + 临时 `127.0.0.1` 令牌页）**。
   - 内存减半（**58.62 MB** RSS，**16.00 MB** 物理占用，0 个辅助进程），体积最小（原型 1.8M `.app` / 完整链接预估 ~3.5M），许可证 **100% 纯宽松**（macOS 163 crate / Windows 140 crate，零 `MPL-2.0`），底层 crate 与 Tauri 同源、在 macOS 和 Windows 上均高度成熟，无 0.x UI 框架演进风险。
   - 代价是配置页寄宿在浏览器标签页中（非独立桌面窗），需自行实现回环令牌与 CSRF 校验，以及打包脚本。
3. **仅当优先看重“现成跨平台安装包打包工具链（DMG + NSIS/MSI）”且接受 `MPL-2.0` 与 WebKit 辅助进程开销时，保留方案 A（Tauri 2 内嵌 + `destroy-on-close`）** 作为兜底。

所有方案均严守 `AGENTS.md` 边界：桌面壳仅做托盘状态、启停控录、基础配置、黑名单、离线 `outbox` 状态与权限探针，绝不塞入转写、LLM、数据库或搜索，且继续同进程暴露 `control.sock` 兼容 CLI 与 MCP。

---

## 2. 候选架构全景对比

| 维度 | 基线（CLI daemon） | 方案 A（Tauri 2 内嵌，销毁窗） | 方案 B（Tauri 2 薄壳 + IPC） | 方案 C+（纯原生托盘 + 临时本地网页） | 方案 D（`longbridge/nsh` 纯 Rust） |
| --- | --- | --- | --- | --- | --- |
| 进程模型 | 1 个 CLI 后台进程 | 1 个 `.app` 进程 | UI 进程 + daemon 进程 | 1 个 `.app` 进程 | 1 个 `.app` 进程 |
| 应用进程空载 RSS（30s，中位数） | 13.05 MB | 109.45 MB（初轮 106.94 MB） | 118.80 MB（壳 105.75 + daemon 13.06） | **58.62 MB**（初轮 56.22 MB） | 110.69 MB |
| 残留辅助进程 RSS（30s） | 0 MB | 39.55 MB（2 个 WebKit XPC；偶发 3 个 80 MB） | 45.52 MB（2 个 WebKit XPC） | **0 MB** | **0 MB** |
| 全系统总空载 RSS（含辅助进程） | 13.05 MB | 149.41 MB（范围 148.77..195.30） | 164.12 MB | **58.62 MB** | **110.69 MB**（范围 107.69..113.44） |
| 实际物理内存 Footprint（`vmmap`） | 4.19 MB | 30.70 MB | 33.85 MB | **16.00 MB** | 28.70 MB |
| 未开过设置窗前空载 RSS | 13.05 MB | 82.08 MB（Footprint 18.5 MB） | 93.31 MB | **58.62 MB** | 88.56 MB（Footprint 18.9 MB） |
| 设置窗冷启动耗时（中位数） | 不适用 | 366.77 ms（初轮 453.21 ms） | 477.09 ms | 依赖默认浏览器 | **20.23 ms**（范围 16.75..24.32） |
| `.app` 体积（未 strip / strip 后二进制） | 3.7M / 3.0M | 8.0M / 6.4M（完整链接约 9.5M / 7.5M） | 11M / 9.1M（双二进制） | **1.8M / 1.5M**（完整链接约 3.5M / 2.8M） | 13M / 11.1M（完整链接约 14.5M / 12.2M） |
| 设置界面形态 | 无 | 独立桌面窗（WKWebView / WebView2 + 纯 HTML） | 同左 | 按需拉起 `127.0.0.1` 临时页，默认浏览器打开 | 独立原生窗口（macOS AppKit / Windows Win32+D2D） |
| macOS TCC 与签名身份 | 终端/launchd 易错乱 | 单一 `.app` 身份 | 双二进制，TCC 归属撕裂 | 单一 `.app` 身份 | 单一 `.app` 身份 |
| 许可证（macOS + Windows 目标） | 100% 宽松 | 零 GPL/LGPL；含 5 个 `MPL-2.0`（1 个运行期） | 同方案 A | **100% 宽松（零 `MPL-2.0`）** | **100% 宽松（零 `MPL-2.0`、零 QuickJS）** |
| Windows 生态成熟度与风险 | 仅 CLI | 高（Tauri 2 + WebView2 + NSIS/MSI 成熟） | 中高（需补 Named Pipe + DACL + 托管） | 高（`tao` + `tray-icon` + `muda` 成熟） | 中（源码完备且有 CI，但 0.9.0 早期且未在本机实测 Windows） |

---

## 3. 实测方法、原始数据与瓶颈拆解

### 测试环境与两批交替基准说明

- **宿主机**：Apple Silicon (`arm64`)，10 核 CPU，macOS 27.0.1（Build `26A434`），`rustc 1.100.1`。
- **统一口径**：所有原型均以 `lto = "thin"`、`codegen-units = 1` release 编译，打包为带真实 `Info.plist`（含 `LSUIElement=true`、`NSMicrophoneUsageDescription`、`NSAudioCaptureUsageDescription`）与 ad-hoc 签名的 `.app` 包；同一份 `auto_detect = false` 配置文件确保 `idle` 态一致。每次运行均静置满 **30 秒**，并在结束前通过本机 harness socket 校验进程存活与窗口状态。
- **两批 5 轮交替基准**：
  - **批次 1（`/tmp/heard-gui-proto/logs/perf_bench_5rounds.json`）**：轮转 `baseline`、`A_destroy`、`A_hide`、`B_destroy`、`C_native`（5 轮，共 25 次，0 错误；启动前 `uptime` 负载 `12.70 9.78 7.37`）。
  - **批次 2（`/tmp/heard-gui-proto/logs/perf_bench_nsh_5rounds.json`）**：同机同窗口期轮转 `A_destroy`、`C_native`、`D_nsh`（5 轮，共 15 次；启动前 `uptime` 负载 `13.38 15.09 10.75`），用于无漂移直面对比 A / C / D。
- **复现命令**：
  - 构建并打包 A/B/C：`cargo build --manifest-path /tmp/heard-gui-proto/Cargo.toml --release && /tmp/heard-gui-proto/package_apps.sh`
  - 构建并打包 D：`cargo build --manifest-path /tmp/heard-gui-proto/proto-nsh/Cargo.toml --release && /tmp/heard-gui-proto/package_nsh.sh`
  - 跑批次 1 基准：`python3 /tmp/heard-gui-proto/run_perf_bench.py`
  - 跑批次 2 基准（A vs C vs D）：`python3 /tmp/heard-gui-proto/run_perf_bench_v2.py`

### 批次 2 同轮直面对比（A vs C vs D，5 轮交替，30s 静置，中位数与 min..max）

| 变体 | 打开前 RSS | 30s 空载应用 RSS | 残留辅助进程 RSS | 全系统总 RSS | `vmmap` Footprint | 冷开延迟 (ms) | 错误数 |
| --- | --- | --- | --- | --- | --- | --- | --- |
| `A_destroy` | 82.08 MB (81.67..82.17) | 109.45 MB (103.66..115.27) | 39.55 MB (39.14..80.03; 2 至 3 进程) | 149.41 MB (148.77..195.30) | 30.70 MB (30.40..33.70) | 366.77 (307.10..652.39) | 1（第 4 轮窗口销毁未及时释放 `WebContent`） |
| `C_native` | 58.62 MB (55.86..58.86) | **58.62 MB** (55.86..58.86) | **0.00 MB** (0 进程) | **58.62 MB** (55.86..58.86) | **16.00 MB** (15.50..16.30) | 不适用 | 0 |
| `D_nsh` | 88.56 MB (88.25..88.61) | 110.69 MB (107.69..113.44) | **0.00 MB** (0 进程) | **110.69 MB** (107.69..113.44) | 28.70 MB (28.00..30.00) | **20.23** (16.75..24.32) | 0 |

### 批次 1 补充基线与淘汰项数据（5 轮交替，30s 静置，0 错误）

| 变体 | 应用进程空载 RSS | 残留 WebKit XPC RSS | 全系统总 RSS | `vmmap` Footprint | 冷开 / 额外指标 |
| --- | --- | --- | --- | --- | --- |
| `baseline` (`heard-recorder daemon`) | 13.05 MB (13.00..13.11) | 0.00 MB | 13.05 MB | 4.19 MB (4.16..4.27) | CLI `status` 正常 |
| `A_destroy`（批次 1） | 106.94 MB (106.89..107.66) | 45.83 MB (39.22..45.97; 2 进程) | 152.86 MB (146.88..153.17) | 30.30 MB (30.30..30.80) | 冷开 453.21 ms (DOM 131 ms) |
| `A_hide`（批次 1） | 107.31 MB (106.69..107.48) | 72.78 MB (72.47..82.53; 3 进程) | 180.03 MB (179.78..189.22) | 31.00 MB (30.90..31.20) | 热唤醒 1.47 ms (1.33..1.52) |
| `B_destroy`（批次 1） | 118.80 MB (118.31..119.06; 壳 105.75 + daemon 13.06) | 45.52 MB (44.88..46.36; 2 进程) | 164.12 MB (163.47..165.16) | 33.85 MB (33.80..34.35) | 冷开 477.09 ms，3 次 IPC 合计 RTT 0.43 ms |
| `C_native`（批次 1） | 56.22 MB (55.98..56.28) | 0.00 MB | 56.22 MB | 15.70 MB (15.70..15.80) | 0 个 WebKit 进程 |

### 瓶颈与数字解释

1. **为什么 `D_nsh` 未开窗口前是 88.56 MB、关闭窗口后是 110.69 MB，比 `C_native`（58.62 MB）高？**
   `vmmap -summary` 显示：`C_native` 实际私有物理内存为 **16.00 MB**，其余 ~42 MB 是 `AppKit` / `CoreGraphics` / `HIToolbox` 的 dyld 共享缓存只读页；`D_nsh` 未开窗前 Footprint 为 **18.90 MB**（多 ~2.9 MB 私有内存，其余 ~27 MB 为链接 `CoreText` / `QuartzCore` / `ImageIO` / `Accessibility` 的系统只读共享页）。首次打开并关闭原生 `NSWindow` 后，AppKit 窗口后端与 CoreText 字形缓存留在进程内，Footprint 升至 **28.70 MB**，RSS 稳定在 **110.69 MB**，但**完全不拉起任何外部 XPC 进程**。
2. **为什么方案 A (`Tauri 2`) 主进程与方案 D 接近（109.45 MB vs 110.69 MB），全系统总 RSS 却高出近 39 MB？**
   macOS 上首次构造 `WKWebView` 会由 `launchd` 拉起 `WebContent`、`GPU`、`Networking` 三个系统 XPC 进程。调用 `window.destroy()` 正常情况下会终止 `WebContent`（约 32 至 36 MB），但 `GPU`（约 27 MB）与 `Networking`（约 13 至 17 MB）仍保活到宿主退出。在批次 2 第 4 轮压测中，`A_destroy` 还出现了 1 次关闭后 `WebContent` 未及时退出的情况，使单次系统总 RSS 飙至 **195.30 MB**。
3. **为什么方案 D 的 `.app` 包体积（13M / 11.1M stripped）大于方案 A（8.0M / 6.4M stripped）？**
   Tauri 2 把布局、文字排版、表单控件与无障碍树外包给系统自带的 `WKWebView` / `WebView2`，Rust 二进制只含壳与桥接层；`longbridge/nsh` 则在 Rust 二进制内自带完整布局引擎（`taffy`）、响应式图、文本/字体/无障碍桥接与原生控件集合（`nsh-core` + `nsh-base` + `nsh-platform-macos`）。此外，原型 A/C/D 均未实例化 `MacosTapCapture` / `MicCapture` / `AudioMixerHandle` / `Uploader`，LTO 裁掉了这些符号；Issue #9 完整接入录音与上传后，预计单二进制各增加约 1.0 至 1.5 MB。

---

## 4. 实机 Live 验证记录（macOS）

1. **方案 D（`HeardNshProto.app`）实机验证**：
   - **构建验证**：在 macOS `arm64` + `rustc 1.100.1` 下零补丁直接编译通过，release 增量构建 ~43 秒，产出单二进制 13,983,096 字节（strip 后 11,592,536 字节）。
   - **托盘与录音态切换**：以 `ActivationPolicy::Accessory` + `LSUIElement=true` 启动，初始窗口数为 0；切换录音态后，macOS 菜单栏实时显示红点 `● REC` 状态项（无障碍树识别为 `AXMenuBarItem "● REC"`），已截屏核验（`/tmp/heard-gui-proto/screenshots/variant-d-nsh-menubar.png`）。
   - **原生设置窗与真实保存**：点击打开原生 AppKit 设置窗（740x720，冷开 19.04 ms），渲染全部 `RecorderConfig` 字段（`server_url`、隐藏输入 `auth_token`、`auto_detect`、`retain_uploaded`、`preroll_secs`、`end_grace_secs`、`chunk_secs`、`audio_codec`、`use_default_blacklist`、`custom_blacklist`）以及 `outbox` 和 TCC 面板，已截屏核验（`/tmp/heard-gui-proto/screenshots/variant-d-nsh-settings.png`）。通过 macOS Accessibility 实际点击 `ogg_opus` 按钮与 `Save Settings` 按钮后，磁盘 `config.json` 成功落盘 `audio_codec: "ogg_opus"`；关闭设置窗后 `window_open=false` 且托盘保持活跃。
   - **单一 TCC 身份探针**：在 `HeardNshProto.app` 内被动探针返回 `microphone_status: "Authorized"`、`tap_api_supported: true`、`bundle_id: "app.heard.recorder.proto.nsh"`、`signing_status: "adhoc-signed"`、`usage_descriptions_present: true`、`audio_process_count: 38`。
2. **方案 A 与方案 B 实机验证**：
   - `HeardEmbeddedProto.app` 与 `HeardIpcProto.app` 均完成懒开窗、DOM 渲染校验、截图核验（`/tmp/heard-gui-proto/screenshots/variant-a-settings.png`、`/tmp/heard-gui-proto/screenshots/variant-b-settings.png`）、TCC 探针与关闭后 30 秒托盘保活验证。

---

## 5. `longbridge/nsh` 跨平台（Windows）成熟度与方案 C+ 评估

### `longbridge/nsh` 事实边界：实测 vs 源码核查 vs 待证项

| 类别 | 明确状态 | 具体证据 |
| --- | --- | --- |
| **macOS 运行与性能** | **已在本机实测验证** | `rustc 1.100.1` 编译通过；原生托盘、`● REC` 菜单栏文字、原生设置窗冷开 20.23 ms、真实点击保存 `config.json`、单 `.app` TCC 身份、5 轮 30s 空载 110.69 MB（0 辅助进程）。 |
| **Windows 后端源码与依赖图** | **已做源码与 CI 核查** | `crates/nsh-platform-windows/src/` 含完整原生 Win32 + Direct2D + DirectWrite 实现（`tray.rs` 594 行、`login_item.rs` 550 行、`text_input.rs` 5,972 行、`richedit.rs` 2,523 行、`app_window.rs` 3,424 行、`window.rs` 3,812 行、`app.rs` 1,210 行、`access.rs` 1,410 行）。`tray.rs` 已实现 `Shell_NotifyIconW`（`NOTIFYICON_VERSION_4`）、Explorer 重启重建（`TaskbarCreated`）、每显示器 DPI 图标缩放、深浅色任务栏着墨与单元测试；`app.rs` 实现了无可见窗口时的 `release_process_memory()`（`HeapCompact` + 清空 Working Set）。仓库配置了 `windows-latest` CI（`.github/workflows/windows.yml`、`package.yml`，注：编译 `windows` crate 绑定需 `RUST_MIN_STACK=268435456`）；`cargo metadata --filter-platform x86_64-pc-windows-msvc` 解析 262 个 crate 全部通过且零 GPL/LGPL/MPL-2.0。 |
| **Windows 真机运行与打包** | **尚未实测（待证）** | 本机为 macOS，未在真机 Windows 10/11 编译或运行 `proto-nsh`。Windows 下托盘常驻内存、中文 IME 输入稳定性、高 DPI 表单渲染、与 `wasapi-rs` Process Loopback 同进程共存以及 MSIX/非商店直装包分发（`nsh package --target windows` 默认输出 MSIX 与 `.zip`，不像 Tauri 原生输出 NSIS/MSI 安装器）均需在 Windows 实机补验。 |
| **项目成熟度与维护风险** | **源码与 crates.io 核查** | `nsh-core` 首次发布于 **2026-10-17**，当前版本 `0.9.0`（累计 146k 下载，`nsh-platform-macos` 39.8k，`nsh-platform-windows` 31.0k），要求 Rust `1.97+` 与 `edition = "2024"`。处于 pre-1.0 快速迭代期，采用它必须在 `Cargo.lock` 锁版本并把 UI 层收敛在极薄的单一 crate 内。 |

### 方案 C+（纯 Rust 托盘 + 按需 `127.0.0.1` 临时浏览器配置页）设计评估

方案 C+ 直接复用已实测的 `tao 0.38` + `tray-icon 0.28` + `muda 0.22` + 同进程 `heard_recorder`（实测 58.62 MB RSS / 16.00 MB Footprint / 1.8M 原型包 / 100% 宽松许可证），把低频配置界面改为按需短生命周期本地网页：

1. 用户点击托盘 **Settings...** 时，进程内用标准库 `std::net::TcpListener` 绑定 `127.0.0.1:0`（零额外 Web 框架依赖），生成 256-bit 随机一次性会话令牌，唤起系统默认浏览器打开 `http://127.0.0.1:<port>/?token=<hex>`。
2. 表单提交强制校验 `Host` 仅限回环地址 + 令牌匹配 + `POST` 同源头，防止局域网或恶意网页跨站篡改 `server_url` / `auth_token`；保存后或无操作 10 分钟自动关闭监听套接字。
3. **优势**：内存与包体双项最低、零 WebView、零 pre-1.0 UI 框架依赖风险、macOS 与 Windows 行为几乎一致且与 `apps/server` 极薄 Web 管理台风格统一。
4. **不足**：设置页打开在浏览器标签中而非独立桌面窗口；macOS 打包（`.app` / DMG / 公证）与 Windows 安装包（NSIS / WiX）需自行维护脚本。

---

## 6. 依赖许可证全量审计

使用 `cargo metadata --format-version 1 --filter-platform <target>` 对 macOS (`aarch64-apple-darwin`) 与 Windows (`x86_64-pc-windows-msvc`) 双目标完成全传递依赖审计：

| 候选方案 | macOS crate 数 | Windows crate 数 | GPL / LGPL | `MPL-2.0` 明细 | QuickJS / WebView / wgpu |
| --- | --- | --- | --- | --- | --- |
| 现有 `heard-recorder` | 180（全图） | 同左 | **0**（`r-efi` 按 MIT/Apache-2.0 使用） | 0 | 无 |
| 方案 A (`proto-tauri-embedded`) | 302 | 297 | **0** | 5 个（4 个构建期 proc-macro：`cssparser`、`cssparser-macros`、`dtoa-short`、`selectors`；1 个运行期：`option-ext 0.2.0`） | 系统 WKWebView / WebView2 |
| 方案 B (`proto-tauri-ipc`) | 244 | 251 | **0** | 同方案 A（5 个） | 系统 WKWebView / WebView2 |
| 方案 C / C+ (`proto-native-tray`) | 163 | 140 | **0** | **0**（100% MIT / Apache-2.0 / BSD / Zlib / Unicode-3.0） | 无 |
| 方案 D (`proto-nsh`, `default-features = false`) | 278 | 262 | **0** | **0**（100% MIT / Apache-2.0 / BSD / Zlib / Unicode-3.0） | **无**（已验证无 `quickjs`、`nsh-js`、`webkit`、`webview`、`wgpu`、`naga`） |

---

## 7. Issue #9 生产落地前置改动（适用方案 A / C+ / D）

无论最终选定方案 A、C+ 或 D，Issue #9 正式编码前都需在 `apps/recorder` 做一次轻量解耦：

1. 将当前位于 `apps/recorder/src/main.rs` 中的 `ActiveDaemonCapture`、`UploaderHandle` 与 `cmd_daemon_platform` 抽离为 `heard_recorder::runtime::RecorderRuntime`，暴露非阻塞 `start` / `stop` / `status` / `reload_config` / `shutdown` 句柄。
2. 保留 `apps/recorder` 纯命令行二进制（3.7M，供无桌面环境使用）；桌面端壳放在独立 workspace 子包（如 `apps/recorder-desktop`）中依赖 `heard_recorder` 库，不污染无头 CLI 的依赖树。
3. 桌面壳内嵌 `RecorderRuntime` 时继续绑定 `control.sock`，保持现有 `heard-recorder status / start / stop` 与 MCP 控录无缝兼容。

---

## 8. 需操作者拍板的最终确认项

请在启动 Issue #9 前从以下三条路线中拍板其一：

1. **路线 1（原生桌面窗首选，推荐）：方案 D（`longbridge/nsh` 0.9.0 纯 Rust，`default-features = false`）**
   - 获得：独立原生窗口、20 ms 冷开、110.69 MB 全系统总 RSS（0 辅助进程）、菜单栏原生彩色 `● REC`、100% 纯宽松许可证（零 `MPL-2.0`）。
   - 接受：13 至 14.5M 包体、锁定 pre-1.0 依赖版本，并在 Issue #9 合入前补跑一次 Windows 实机冒烟验证（含中文输入、托盘与安装包）。
2. **路线 2（极简零风险首选）：方案 C+（`tao` + `tray-icon` + `muda` + 按需 `127.0.0.1` 一次性令牌浏览器设置页）**
   - 获得：58.62 MB 最低 RSS（16 MB 物理内存）、~3.5M 最小包体、100% 纯宽松许可证、macOS/Windows 成熟底层 crate 零框架演进风险。
   - 接受：点击“设置”会在默认浏览器打开本地页面，而非独立桌面窗口。
3. **路线 3（成熟打包工具链兜底）：方案 A（Tauri 2 内嵌 + `destroy-on-close` + 纯 HTML 配置页）**
   - 获得：最成熟的跨平台打包（DMG + NSIS/MSI）与独立设置窗口。
   - 接受：放行 5 个 `MPL-2.0` 传递依赖（含 1 个运行期 `option-ext`），并按“应用自身进程 RSS <= 120 MB”验收门禁（接受 macOS 保留 ~40 至 46 MB WebKit XPC 辅助进程）。
