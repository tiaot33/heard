# [Wave 1 / Track 3] 会议软件多进程精准追踪、自动检测与专属方案深度调研

> 调研日期：2026-12-10  
> 调研范围：桌面会议软件多进程发声架构与定向内录坑点（Windows / macOS）、浏览器标签页混音隔离、无感会议自动检测信号体系、浏览器扩展与官方 SDK/API 替代路线评估。

---

## 核心结论先行

1. **为什么只传主进程 PID 经常录不到声音？**
   - **多进程架构是常态**：Chrome/Edge/飞书/Slack/钉钉等 Chromium/Electron 系应用把发声收敛到独立的短命 Audio Service / Helper 子进程；Safari/WKWebView 的声音由系统路径下的 `com.apple.WebKit.GPU` 发出；macOS 上的 XPC 音频服务由 `launchd`（PPID=1）拉起，父进程链直接断掉；Windows 新版 Teams（`ms-teams.exe`）还会衍生独立媒体宿主（`ms-teams_modulehost.exe`）。
   - **2026 年实锤的 Windows OS 级重磅暗坑（微软 + Google + Granola 三方确认）**：**Windows WASAPI Process Loopback（无论 INCLUDE 还是 EXCLUDE 模式）会静默丢弃所有标记为 `AudioCategory_Communications` 的渲染流**，直接输出纯数字静音（`-∞ dBFS` / `±1 LSB`），且 `IAudioMeterInformation` 音量表照常跳动、API 不报任何错误。这导致 **New Teams 桌面端（`ms-teams.exe`）、WhatsApp、8x8 Work 的通话人声在 Process Loopback 下必录静音**（铃声/通知音却能录到）。该缺陷与“设备级 Endpoint Loopback 在蓝牙 HFP Bypass 下吐零”形成互斥死锁，Windows 端必须做**会话电平静音检测 + 兼容名单动态降级 Endpoint Loopback**。
   - **macOS 26 (Tahoe) 新利好与新坑**：macOS 26.0 为 `CATapDescription` 新增了 `bundleIDs` 和 `isProcessRestoreEnabled`，原生支持按 BundleID 建 Tap 并在应用重启后自动恢复；但 macOS 26 上监听 `kAudioProcessPropertyIsRunningOutput`/`Input` **永远不会触发回调**，必须改挂 `kAudioProcessPropertyIsRunning` 再主动重读状态。

2. **浏览器网页会议（Meet / Teams Web / 腾讯会议网页版 / 飞书网页版）无法通过 OS 进程级 API 隔离单个标签页**：
   - Chromium（Windows/macOS/Linux）将所有标签页汇总到单例 Audio Service Utility 进程再送入 OS 音频栈；Safari 所有标签页共用同一个 `com.apple.WebKit.GPU`。
   - `chrome.tabCapture` 虽能隔离单 Tab，但 Chromium 强制要求**同步用户手势点击激活（`activeTab`）**，无法后台静默启动，且会默认静音原标签页；普通 Chrome PWA 与主浏览器共享同一 `User Data Dir` 时**并不隔离 Audio Service**，唯一进程级隔离手段是传独立 `--user-data-dir` 启动第二实例（代价是登录态完全隔离）。
   - **工程务实方案**：接受“浏览器级采集”并在 UI 明示“开会时勿在同一浏览器播视频”，必要时配轻量只读扩展（仅抓取当前活跃说话人 DOM 与静音态，不碰音频流）。

3. **无感会议自动检测的最佳组合（零 Accessibility 权限覆盖桌面端，按需升级覆盖浏览器）**：
   - **桌面会议软件（零辅助功能权限）**：macOS 14.2+ 用 `kAudioHardwarePropertyProcessObjectList` 查 `kAudioProcessPropertyIsRunningInput == 1`（**完全不需要麦克风或录屏 TCC 权限**）+ `IsRunningOutput == 1` + 白名单归户；Windows 用 `IAudioSessionManager2` 枚举所有活跃 `eCapture` 和 `eRender` 端点会话，结合“已知会议进程 + 占麦 + 有输出”加权打分（避开刷视频/听歌误报）。
   - **浏览器会议识别**：必须额外读取地址栏 URL 与页面通话控件（macOS 需 Accessibility 或 Apple Events 权限，Windows 用 `IUIAutomation` 免弹窗但需严格 250ms 超时与节点预算），且必须匹配精确通话路径（如 `meet.google.com/xxx-xxxx-xxx`、Teams `/l/meetup-join/`），不能只看域名。

4. **会议平台官方 SDK/API 路线彻底不适合个人无感自用**：
   - **Zoom Meeting SDK Raw Data**：必须加会（Bot 或替代客户端）+ 宿主授权或 OAuth Local Recording Token + **强制向全体参会者弹录制/推流提示**。
   - **腾讯会议 / 飞书 / 钉钉 Open API**：全部强绑定**企业组织与管理员权限**（腾讯会议 REST API 商业版 6 席起 ¥8,340/年；钉钉云录制 API 明确“第三方个人应用暂不支持”且仅限主持人开启；飞书仅支持会后拉取云录制/妙记），均**不向个人免费/普通参会者提供无感实时原始音频流**。

---

## 一、主流会议软件的真实多进程发声架构与定向采集坑点

### 1.1 主流会议软件（国内 + 海外）进程与 BundleID 实证清单

以下清单交叉核验自 Homebrew Cask 官方定义（2026 年 12 月最新线上版本）、跨平台开源录音库 [`hoangvvo/meeting-record`](https://github.com/hoangvvo/meeting-record/blob/main/native/common/meeting-catalog.c)（MIT）及 Taskglass / 实测报告：

| 软件 | 架构类型 | macOS 主 BundleID & 发声/辅助子进程特征 | Windows 主进程 & 关联子进程 | 定向内录特有坑点 |
|---|---|---|---|---|
| **腾讯会议 / VooV** | 自研 C++ + Qt/Web 内核 | 主：`com.tencent.meeting`（`TencentMeeting.app`）；国际版 VooV：`com.tencent.tencentmeeting`；伴生 `com.tencent.wemeet.*` | `wemeetapp.exe`（国内）、`voovmeetingapp.exe`（国际）；后台含 SYSTEM 权限守护进程 `wemeetservice.exe`、`wemeetupdate.exe` | Windows 守护服务以 `NT AUTHORITY\SYSTEM` 运行（与用户态 UI 进程树无关）；需区分主会话与更新服务进程。 |
| **飞书 / Lark** | Electron（Chromium 多进程） | 飞书：`com.electron.lark`（`Lark.app` → `Feishu.app`）、`com.bytedance.macos.feishu`；Lark：`com.larksuite.larkApp`；Helper：`com.electron.lark.helper`、`com.bytedance.lark.helper`、`com.larksuite.larkApp.helper` | `Feishu.exe` / `Lark.exe`（主进程 + `--type=utility` Audio Service 子进程） | 实际发声/收音在 Helper / Utility 子进程；只传主进程 PID 给 macOS Tap 必录静音。 |
| **钉钉（DingTalk）** | 原生 + Web/Electron 混合 | 主：`com.alibaba.DingTalkMac`（`DingTalk.app`）；Helper：`com.alibaba.DingTalk-Helper`、`com.dingtalk.mac` | `DingTalk.exe`（及 Web/渲染子进程） | macOS Helper BundleID 与主包名**前缀不一致**（`DingTalkMac` vs `DingTalk-Helper`），纯前缀匹配会漏，需靠 `.app` 路径归户。 |
| **Microsoft Teams（New Teams）** | Windows：MSIX + WebView2；macOS：WebView2 + 原生 | 主：`com.microsoft.teams2`（旧版 `com.microsoft.teams`）；Renderer Helper `Microsoft Teams Helper (Renderer)`；伴装虚拟音频驱动 `com.microsoft.MSTeamsAudioDevice` | `ms-teams.exe`、`ms-teams_modulehost.exe`（新 Teams 媒体宿主）、`msedgewebview2.exe`、旧版 `Teams.exe` | **Windows 重灾区**：通话人声标记 `AudioCategory_Communications`，被 WASAPI Process Loopback **静默吐零**（详见 1.2 节）；且同时打开 2 个相同 GUID 的 Render 会话。 |
| **Zoom** | 自研 C++ 原生多进程 | 主：`us.zoom.xos`（`zoom.us.app`）；子进程：`us.zoom.CptHost`（屏幕共享，位于 `Frameworks/CptHost.app`）、`aomhost`（AI/视频特效）、`caphost`、`us.zoom.zoomphone` | `Zoom.exe`、`CptHost.exe`、`zoomhybridconf.exe` | 共享电脑声音或切入混合会议时可能由 `CptHost` / `zoomhybridconf` 参与音频；macOS 下 `us.zoom.CptHost` 等辅助进程独立注册在 `coreaudiod`。 |
| **Slack（Huddle）** | Electron | 主：`com.tinyspeck.slackmacgap`（`Slack.app`）+ Electron Helper 子进程 | `Slack.exe`（多进程树，Audio Service 子进程发声） | 与飞书同理，Audio Service 子进程独立且短命，可能随通话启停重建。 |
| **微信 / 企业微信**（补充） | 自研原生 + 小程序/Web 引擎 | 微信：`com.tencent.xinwechat`；企业微信：`com.tencent.weworkmac` | 微信：`WeChat.exe` / `Weixin.exe`（4.x）；企业微信：`WXWork.exe` | 语音通话与小程序/视频号共用进程，需结合“占用麦克风”信号区分通话与刷视频号。 |

*主要来源*：Homebrew Casks（[tencent-meeting.rb](https://raw.githubusercontent.com/Homebrew/homebrew-cask/master/Casks/t/tencent-meeting.rb)、[feishu.rb](https://raw.githubusercontent.com/Homebrew/homebrew-cask/master/Casks/f/feishu.rb)、[lark.rb](https://raw.githubusercontent.com/Homebrew/homebrew-cask/master/Casks/l/lark.rb)、[dingtalk.rb](https://raw.githubusercontent.com/Homebrew/homebrew-cask/master/Casks/d/dingtalk.rb)、[microsoft-teams.rb](https://raw.githubusercontent.com/Homebrew/homebrew-cask/master/Casks/m/microsoft-teams.rb)、[zoom.rb](https://raw.githubusercontent.com/Homebrew/homebrew-cask/master/Casks/z/zoom.rb)、[slack.rb](https://raw.githubusercontent.com/Homebrew/homebrew-cask/master/Casks/s/slack.rb)）、[`hoangvvo/meeting-record/native/common/meeting-catalog.c`](https://raw.githubusercontent.com/hoangvvo/meeting-record/main/native/common/meeting-catalog.c)、[Taskglass CptHost 实测](https://taskglass.app/processes/cpthost)（2026-11-17）、[M4 MacBook Air Zoom 进程剖析](https://ark.marianposaceanu.com/zoom-battery-m4-macbook-air)、[腾讯会议 Windows 守护服务分析](https://www.cnblogs.com/pcdoctor/p/20199900)。

---

### 1.2 Windows 定向内录的两大深水坑与工程解法

#### 坑点 A：多进程树、短命 Audio Service 与 PID 复用陷阱
Windows 10 Build 20348+ / Windows 11 提供了 `ActivateAudioInterfaceAsync(VIRTUAL_AUDIO_DEVICE_PROCESS_LOOPBACK, ...)` 配合 `PROCESS_LOOPBACK_MODE_INCLUDE_TARGET_PROCESS_TREE`，表面上“传一个 PID 就能录整棵进程树”，实际落地有三大陷阱：

1. **直接传发声子进程 PID → 录到一半静默死掉**：Chrome 和 Electron（飞书、Slack）是通过 `--type=utility`（Audio Service）子进程打开 WASAPI 渲染流的，且该子进程**没有窗口、生命周期短**（播放暂停或切换设备时会销毁并拉起新子进程）。开源工具 [`kizuna-ai-lab/sokuji`](https://github.com/kizuna-ai-lab/sokuji/blob/296965f6/native/audio-host/win/main.cpp) 的注释一针见血：
   > *"Chrome plays through a `--type=utility` audio service it tears down and replaces around playback. Targeting that child produced a tap that died with it... Reporting the root instead gives a pid that lives as long as the app, and `PROCESS_LOOPBACK_MODE_INCLUDE_TARGET_PROCESS_TREE` still reaches every child it spawns - including the replacement audio service."*
2. **盲目向上追溯父进程 → 爬到 `explorer.exe` 录下整个桌面**：如果一个无窗口播放器由桌面壳启动，一直沿 `th32ParentProcessID` 往上爬会爬到 `explorer.exe`，导致把全系统所有桌面软件都录进去。**正确边界**：向上回溯时**一旦父进程可执行文件名（Image Name）不同即停止**（同镜像名才属于多进程 App 的根进程），并设跳数上限（如 6 跳，防 PID 复用构成环）。
3. **非同树多根进程与 PID 复用**：部分应用（如 MSIX 打包应用、由系统服务拉起的辅助宿主进程、或重启后的新实例）不在单一主进程树下，或者旧根退出后新进程复用了同一个 PID。`ActivateAudioInterfaceAsync` 即使传了已退出或错树的 PID 也会返回 `S_OK` 并静默吐零。
   - **生产级解法**（参考 [`hoangvvo/meeting-record/native/windows/CaptureRoots.h`](https://raw.githubusercontent.com/hoangvvo/meeting-record/main/native/windows/CaptureRoots.h) 与 [`ProcessLoopback.cpp`](https://raw.githubusercontent.com/hoangvvo/meeting-record/main/native/windows/ProcessLoopback.cpp)）：
     - 通过 `IAudioSessionManager2` 枚举所有 `DEVICE_STATE_ACTIVE` 的 `eRender` 端点，拿到所有 `AudioSessionStateActive` 会话的 `GetProcessId()`；
     - 用 `CreateToolhelp32Snapshot(TH32CS_SNAPPROCESS)` 构建全量进程快照，同时记录每个 PID 的 `GetProcessTimes` **创建时间（`FILETIME`）**，区分 PID 复用；
     - 用 `SelectCaptureRoots` 收集属于同一会议平台（同包家族名 `GetPackageFamilyName` 或同类可执行文件名）的所有**最外层非嵌套根进程**（避免对父子树重复开启两路 Loopback 导致音频叠加翻倍）；
     - 录音过程中监听会话新增（`IAudioSessionNotification`），一旦出现脱离现有已捕获树的新根进程（`UncapturedRoots`），动态热拉起新的 `LoopbackStream` 混入同一时间轴。

#### 坑点 B（重磅新发现）：WASAPI Process Loopback 静默丢弃 `AudioCategory_Communications`（直击 New Teams 桌面端）
长期以来，OBS `win-capture-audio`（[Issue #262](https://github.com/bozbez/win-capture-audio/issues/262)，2023–2024）、StackOverflow（[Q#79832526](https://stackoverflow.com/questions/79832526/wasapi-application-loopback-is-unable-to-record-ms-teams)，2025-11）和众多开发者都发现一个诡异现象：**WASAPI Process Loopback 录 Zoom、Slack、浏览器版 Teams 都正常，唯独录 Microsoft Teams 桌面端（`ms-teams.exe`）全是静音！**

2026 年 7 月至 12 月，这一难题在 [`microsoft/Windows-classic-samples#414`](https://github.com/microsoft/Windows-classic-samples/issues/414)、**Granola 工程师**提报的 Chromium [`crbug.com/534416994`](https://issuetracker.google.com/issues/534416994)（2026-07-14）以及 [`crbug.com/590725417`](https://issuetracker.google.com/issues/590725417)（2026-12-02）中被彻底定位：
- **根本原因并非进程树错误，而是音频流类别（Audio Category）被 Windows 音频引擎过滤**：
  - 2026-10-23 开发者在 Windows 11 Build 26200 上做 ABBA 对照实验（脱离 Teams，纯自写 WASAPI 共享模式渲染器）：仅切换 `IAudioClient2::SetClientProperties` 中的 `eCategory`：
    - `AudioCategory_Other` → Process Loopback 捕获 RMS = `0.1157`（相关性 `0.950`）；
    - `AudioCategory_Communications` → Process Loopback 捕获 RMS = `0.0000104`（仅 `±1 LSB` 静音），尽管同期 `IAudioMeterInformation` 峰值达 `0.9703`！
  - 2026-12-02 Chromium 音频负责人 **Henrik Andreasson (`henrika@google.com`)** 在 [`crbug.com/590725417#comment10`](https://issuetracker.google.com/issues/590725417) 独立复现并盖章确认：
    > *"With `restrictOwnAudio: true` (WASAPI process loopback): the 440 Hz tone (`AudioCategory_Other`) was captured normally, while the 660 Hz tone (`AudioCategory_Communications`) **dropped to complete digital silence (`-∞ dBFS`)** even though it was audibly playing on the output device. This confirms that Windows WASAPI process loopback drops `AudioCategory_Communications` render streams in general (not Arm64-specific or device-specific)."*
- **连锁破坏面极广**：
  - Teams 桌面端的铃声/通知音走默认分类，因此**能录到铃声，一接通人声就静音**；
  - 不仅 `INCLUDE` 模式（定向录 Teams）失效，**连 `EXCLUDE` 模式（Chromium 的 `kLoopbackAllDevicesId` 排除 PID 4、`restrictOwnAudio` 排除自身、乃至系统 AEC 参考流）也会静默丢掉 Teams 通话人声**！Granola 工程师于 2026-10-06 留言称：*"It's proving very difficult to work with MS Teams with Chromium audio capture - this also breaks echo cancellation."*
  - 同类受影响应用不仅限于 Teams：[`hoangvvo/meeting-record/native/common/windows-capture-policy.h`](https://raw.githubusercontent.com/hoangvvo/meeting-record/main/native/common/windows-capture-policy.h) 明确将 **Microsoft Teams (`com.microsoft.teams2`)、WhatsApp (`net.whatsapp.WhatsApp`)、8x8 Work** 列入 Windows 兼容降级名单，被迫回退到设备级 Endpoint Loopback（`AUDCLNT_STREAMFLAGS_LOOPBACK`）。
- **与本项目红线的冲突及工程对策**：
  - 此前调研已确认：设备级 Endpoint Loopback 在蓝牙耳机 HFP Bypass 通话下会吐零，必须用 Process Loopback；而今又证实 Process Loopback 会吞掉 `AudioCategory_Communications` 流。
  - **推荐混合防御策略**：
    1. 默认优先使用 Process Loopback（保证应用隔离 + 蓝牙兼容）；
    2. 同时用 `IAudioSessionManager2` + `IAudioMeterInformation` 监控目标会议进程活跃 Render 会话的峰值电平；
    3. 一旦命中兼容名单（Teams / WhatsApp / 8x8）或出现**“目标会话 Peak > 0.01 持续超过 1.5 秒，但 Process Loopback 输出 RMS 持续 ≈ 0”**，立即判定遭遇 `AudioCategory_Communications` 静默吞流，自动无缝切换或叠加设备级 Endpoint Loopback（并在 UI 提示“当前处于兼容捕获模式，可能录到其他系统声音”）；若此时恰好处于蓝牙 HFP Bypass 导致 Endpoint Loopback 也吐零，则明确告警提示用户改用网页版 Teams 或切换有线/USB 耳机，避免录出一小时空白音频。

---

### 1.3 macOS CoreAudio Process Tap 的多进程归属与 2026 年新变化

#### 为什么传主进程给 `CATapDescription` 经常录不到声音？
在 macOS 14.2+ 上，CoreAudio 为每个打开过音频的进程分配一个 `AudioObjectID`（通过 `kAudioHardwarePropertyProcessObjectList` 枚举）。但正如 [`SoundRouter/AudioProcess.swift`](https://github.com/dws741119/SoundRouter/blob/main/Sources/AudioRouterCore/AudioProcess.swift) 与 [`Stat Space` 技术博客](https://statspace.app/blog/per-app-volume-macos-core-audio-process-taps)（2026-11-10）所总结：
- Chrome 音频来自嵌套的 `Google Chrome Helper.app`（`com.google.Chrome.helper`），Electron 应用（飞书、Slack）来自 `*.helper`；
- 部分原生 App 的音频在 XPC 服务中（如 `App.app/Contents/XPCServices/...`），**XPC 由 `launchd` 拉起，其父进程 PPID = 1，直接走父进程链完全找不到宿主 App**；
- Safari 和所有内嵌 `WKWebView` 的 App，其声音并非来自 `com.apple.WebKit.WebContent`，而是来自位于 `/System/` 下的 **`com.apple.WebKit.GPU`**（[`egoist/mygo#1397`](https://github.com/egoist/mygo/issues/1397)，2026-11-06 实测确认）。

#### 生产级三层进程归户算法（综合 `SoundRouter`、`Stat Space` 与 `meeting-record`）
要将一个 `AudioObjectID`（`pid` + `kAudioProcessPropertyBundleID`）准确归属到用户眼中的会议 App，并打包该 App 下的**全部**发声子进程一并传入 `CATapDescription(stereoMixdownOfProcesses:)`：
1. **第一优先级 — 可执行文件路径最外层 `.app`**：调用 `proc_pidpath(pid)` 拿到完整路径，从左往右找**第一个** `.app` 目录（最外层 Bundle），读取其 `Info.plist` 的 `CFBundleIdentifier`。这一步天然解决嵌套 Helper（Chrome/Electron/钉钉/Zoom `CptHost`）以及同 Bundle 内的 XPC 服务。
2. **第二优先级 — 针对 `/System/` 下的 `com.apple.WebKit.GPU` 等系统 XPC**：调用 macOS `libSystem` 的 `responsibility_get_pid_responsible_for_pid(pid)` 找到“负责进程（Responsible PID）”再映射到宿主 App（注意：该符号为非公开系统 API，公证直发 App 广泛使用，但**无法通过 Mac App Store 审核**；同时注意排除命令行工具如在 Terminal 中运行的 `afplay`，防止被错误归户为 Terminal）。
3. **第三优先级 — `sysctl` 父进程链 + BundleID 前缀兜底**：沿 `KERN_PROC_PID` 向上爬最多 12 跳找第一个 `NSRunningApplication.activationPolicy == .regular` 的可见 App；若仍无结果，再用 `bundleID == parent || bundleID.hasPrefix(parent + ".")` 匹配（需注意多实例歧义）。

#### macOS 26 (Tahoe) 的重大新特性与致命回调 Bug
1. **macOS 26.0 原生支持 `CATapDescription.bundleIDs` 与进程自动恢复**：
   - 经 [Apple 官方文档 (`bundleIDs`)](https://developer.apple.com/documentation/coreaudio/catapdescription/bundleids.md)、[(`isProcessRestoreEnabled`)](https://developer.apple.com/documentation/coreaudio/catapdescription/isprocessrestoreenabled.md) 及 [macOS 26.0 CoreAudio SDK Diff](https://sdkdiffs.furnacecreek.org/macos-26.0/CoreAudio.html) 确认，macOS 26.0 新增：
     - `var bundleIDs: [String]`：直接指定要捕获或排除的 BundleID 数组；
     - `var isProcessRestoreEnabled: Bool`：设为 `true` 时，目标进程退出并重启后，Tap 会按 BundleID **自动恢复挂载**（[`catap` changelog](https://data.safetycli.com/changelogs/catap/) 已做真机集成测试验证）。
   - **向下兼容现实**：在 macOS 14.2 – 15.x 上没有这两个属性，仍需监听 `kAudioHardwarePropertyProcessObjectList` 变化，发现目标 App 新增音频子进程对象时重建 Tap 或通过 `kAudioTapPropertyDescription` 更新列表。
2. **macOS 26 HAL 监听器“静默不触发” Bug（两家独立产品同时踩坑）**：
   - [`Stat Space`](https://statspace.app/blog/per-app-volume-macos-core-audio-process-taps)（2026-11-10）与 [`SoundRouter`](https://github.com/dws741119/SoundRouter/blob/main/Sources/AudioRouterCore/AudioProcess.swift) 均实测发现：**在 macOS 26 上，直接给进程对象注册 `kAudioProcessPropertyIsRunningOutput` 或 `kAudioProcessPropertyIsRunningInput` 属性监听器永远不会触发回调！**
   - **唯一可靠解法**：只监听 `kAudioProcessPropertyIsRunning`（以及系统对象的 `kAudioHardwarePropertyProcessObjectList`），回调触发后做 50ms 防抖（debounce），再主动读取每个进程对象的 `IsRunningOutput` 和 `IsRunningInput`。
3. **三个极易踩中的 CoreAudio Tap 实操坑**：
   - **`kAudioAggregateDeviceTapAutoStartKey` 必须设为 `false`**：设为 `true` 时，目标进程一旦静音，Aggregate Device 处于等待状态、IOProc 回调数为 0，现象与 TCC 权限被拒一模一样；设为 `false` 可获得连续静音帧以保持双轨时间轴严格对齐（[Darko Tasevski 实测](https://darkotasevski.dev/writing/capturing-macos-system-audio-with-a-core-audio-process-tap/)）。
   - **蓝牙耳机防误触发 HFP 降质**：若把实体耳机作为 Aggregate Device 的 `MainSubDevice`，Aggregate 会把耳机的麦克风输入流一并暴露出来；若不通过 `kAudioDevicePropertyIOProcStreamUsage` 显式禁用麦克风流、仅开启末尾的 Tap 输入流，开启 Tap 时就会把蓝牙耳机强行拽入低音质 HFP 模式（`Stat Space` 实测）。
   - **采样率必须读 Aggregate Device，不能信 `kAudioTapPropertyFormat`**：蓝牙输出时 `kAudioTapPropertyFormat` 常虚报 48kHz，而实际 IO 以 44.1kHz 运行，按 48kHz 落盘会导致录音时长缩短约 8%、语速加快 9%（Darko Tasevski 实测）；此外 TCC 拒权时 API 同样返回 `noErr` 且持续吐全零（无公开查询 API，只能靠非 App Store 的私有 `TCCAccessPreflight` 或播放 `-90 dBFS` 探针音检测）。

---

## 二、浏览器网页会议的“同进程混音”难题与工程解法

用户用 Chrome / Edge / Arc / Safari 开 Google Meet、Teams Web、飞书网页版、腾讯会议网页版时，精准定向内录会遇到跨平台的结构性天花板：**同浏览器实例内无法在 OS 音频层按标签页分离音频**。

### 2.1 底层原因：为什么 OS 音频栈看不见标签页？
- **Chromium 系（Chrome / Edge / Arc / Brave）**：根据 Chromium 官方文档 [`services/audio/README.md`](https://chromium.googlesource.com/chromium/src/+/lkgr/services/audio/README.md)，在 Windows、macOS 和 Linux 上，Chromium 默认运行一个**独立、进程级单例的 Audio Service Utility 进程**（`--utility-sub-type=audio.mojom.AudioService`）。所有标签页（哪怕分属不同窗口、甚至同一 `User Data Dir` 下的不同 Profile 或常规安装的 Chrome PWA）的音频渲染流都先通过 IPC 汇入这个 Audio Service，再由它统一提交给 WASAPI / CoreAudio。因此 OS 级按进程捕获浏览器，必然把同一浏览器里的 B站、YouTube、网易云网页版声音一并录进去。
- **Safari**：所有标签页媒体渲染共享同一个 `com.apple.WebKit.GPU` 进程，OS 级同样无法按 Tab 拆分。

### 2.2 四种工程解法的横向对比与代价

| 方案 | 能否真正隔离单个标签页？ | 工程机制 | 核心代价与硬伤 | 适用性评估 |
|---|---|---|---|---|
| **1. Chrome 扩展 `chrome.tabCapture` + MV3 Offscreen Document** | **能**（单 Tab 音频流隔离） | Service Worker 调 `chrome.tabCapture.getMediaStreamId({targetTabId})` 交给 Offscreen Document 用 `getUserMedia` 消费 | ① **无法无感自动启动**：Chromium 官方 DevRel（Oliver Dunk，[Chromium Extensions 邮件组](https://groups.google.com/a/chromium.org/g/chromium-extensions/c/WK1ZV-BJDxY)，2024-03/05 反复确认）强制要求**同步用户手势触发**（点扩展图标或快捷键激活 `activeTab`），后台自动调直接报错 `Extension has not been invoked for the current page`；<br>② **默认静音原标签页**：[官方文档](https://developer.chrome.com/docs/extensions/reference/api/tabCapture)确认捕获后该 Tab 原声立即静音，必须用 `AudioContext` 手动回放到默认输出（额外延迟 + 破坏 Meet 内自定义输出耳机）；<br>③ 无法覆盖桌面客户端。 | 仅适合作为纯网页会议的**手动触发补充插件**，不能当全场景主力。 |
| **2. 独立 `--user-data-dir` 浏览器实例 / 专用第二浏览器** | **能**（按实例物理隔离 Audio Service） | 启动 Chrome 时指定独立 `--user-data-dir=/path/to/meeting-profile`（或引导用户用 Edge/Arc 专开会议、Chrome 刷视频） | **关键避坑**：普通 Chrome 多 Profile 或直接“安装为 PWA”若共用默认 `User Data Dir`，底层仍汇入**同一个**主进程与 Audio Service（[StackOverflow #60623610](https://stackoverflow.com/questions/60623610/launch-new-chrome-process-with-new-different-processes) 实证）；只有独立 `--user-data-dir` 才会起全新进程树。代价是 Cookie、账号登录态与书签完全隔离，普通用户上手摩擦高。 | 极客自用最干净的零插件方案；产品化可通过“一键从会议链接拉起独立会议窗口”实现。 |
| **3. OS 级进程内录 + UI 提示（行业主流折中）** | **不能**（录整个浏览器实例） | 直接对浏览器主进程树（Windows）或全部 Helper（macOS）建 Tap/Loopback | 开会时如果用户在同一个浏览器开着 B站/YouTube 就会串音（[`meeting-record` README](https://raw.githubusercontent.com/hoangvvo/meeting-record/main/README.md) 与 [`meeting-harness` README](https://github.com/s96cax98leo/meeting-harness) 均直接坦白此限制）。不过现实中用户开会时通常不会同时外放视频，串音多为偶发短提示音，可交给后端 VAD/ASR 过滤。 | **路线 B MVP 推荐默认方案**：零额外权限、零用户习惯改变，95% 场景够用。 |
| **4. 轻量浏览器扩展只传元数据（不录音频）** | 不隔离音频，但大幅增强说话人识别与防串音 | 扩展仅读取 Meet/Teams Web 页面 DOM（谁的头像正在高亮说话、用户是否点击了页面静音按钮），通过本地 WebSocket/Native Messaging 推给桌面录音端 | 参考开源项目 [`mmaximov97/meeting-recorder` (MeetRec)](https://github.com/mmaximov97/meeting-recorder)：不需要 `tabCapture` 也不需要用户每次点图标，既能把远端人声精确标上真名（而非 `Speaker 1/2`），又能在页面静音时过滤本端麦克风误收的杂音。缺点是需随网页版 DOM 改版维护选择器。 | 极佳的**第二阶段体验增强件**，与 OS 级内录完美互补。 |

---

## 三、无感“会议自动检测”机制全景

“怎么在不装会议插件的前提下，准确判断用户正在开会，同时不把刷 B站、听网易云、开着飞书聊天误判成开会？”——这是桌面会议工具体验的分水岭。

### 3.1 六类检测信号能力与权限代价全景对比

| 信号维度 | macOS 实现方式 | Windows 实现方式 | 权限门槛 | 单独使用时的盲区/误报 |
|---|---|---|---|---|
| **1. 进程级麦克风占用（最强核心信号）** | **macOS 14.2+**：`kAudioHardwarePropertyProcessObjectList` + `kAudioProcessPropertyIsRunningInput == 1`（归户到宿主 App）。<br>*注：旧方案 `kAudioDevicePropertyDeviceIsRunningSomewhere` 既不知是谁在用、又会漏掉 Chrome 选了非默认 AirPods 麦克风的场景（[Mac Note Taker 实证](https://macnotetaker.com/blog/which-app-is-using-mic-coreaudio-process-objects)）。* | **首选**：`IAudioSessionManager2` 遍历所有 `DEVICE_STATE_ACTIVE` 的 `eCapture` 端点，查 `AudioSessionStateActive` 的 `GetProcessId()`（实时、还能反推会议软件到底用了哪支麦）。<br>**辅助**：注册表 `HKCU\SOFTWARE\Microsoft\Windows\CurrentVersion\CapabilityAccessManager\ConsentStore\microphone`（`LastUsedTimeStop == 0` 表示占用中，详见 [CyberEngage 分析](https://www.cyberengage.org/post/registry-system-configiuration-tracking-microphone-and-camera-usage-in-windows-program-execution)）。 | **macOS：零权限！**（无需麦权限、无需录屏、无需辅助功能）<br>**Windows：零权限！** | 语音输入法（如微信/CapsWriter/Superwhisper）、录屏、语音备忘录也会占麦；且部分纯旁听大型会议时用户可能全程未开麦（但主流会议软件入会即打开麦硬件流，哪怕软件内 Mute，部分客户端仍保持 `IsRunningInput == 1`）。 |
| **2. 进程级扬声器活跃输出** | `kAudioProcessPropertyIsRunningOutput == 1`（macOS 26 需监听 `IsRunning` 后重读） | `IAudioSessionManager2` 遍历所有 `eRender` 端点查 `AudioSessionStateActive`（可选加 `IAudioMeterInformation` 防静音空会话） | **零权限** | 刷视频、听音乐、收到消息提示音都会触发；**不能单独触发录音**，必须与“占麦”或“会议白名单”组合。 |
| **3. 进程白名单（桌面会议软件）** | 归户后的 BundleID 匹配（腾讯会议/飞书/钉钉/Zoom/Teams/Slack 等） | 进程可执行文件名 + `GetPackageFamilyName` 匹配 | **零权限** | 飞书、钉钉、Slack、Teams 平时全天常驻后台聊天；单独进程存活毫无意义，必须叠加信号 1 或 2。 |
| **4. 窗口标题 / 浏览器 URL 与通话控件** | ① **窗口标题**：`CGWindowListCopyWindowInfo`（需 Screen Recording 权限才能读他人窗口标题，或用 Accessibility `AXUIElement`）；<br>② **浏览器 URL**：AppleScript（需 Apple Events 权限，且**枚举不到 Chrome 第二 Profile 和无痕窗口**）或 Accessibility API 读地址栏/控件（`meeting-record` 做法）。 | `EnumWindows` + `GetWindowTextW` 读窗口标题（**零权限**）；`CUIAutomation8` (`IUIAutomation`) 遍历浏览器地址栏 `UIA_EditControlTypeId`、标签页 `UIA_TabItemControlTypeId` 及通话按钮 `AutomationId`（**零权限，免弹窗**）。 | **macOS 门槛高**（需 Accessibility 或 Apple Events）；<br>**Windows 零弹窗** | Windows `IUIAutomation` 同步遍历慢，必须设硬超时（`meeting-record` 设 `250ms` 超时 + 最多 600 节点，防卡死）；且**绝不能只匹配域名**，例如 `teams.microsoft.com` 聊天页不是开会，必须匹配 `/l/meetup-join/`、`/meet/`、`/l/call/`，Google Meet 必须校验 `xxx-xxxx-xxx` 12 字符会议码。 |
| **5. 蓝牙 HFP/SCO 切换信号** | CoreAudio 监听默认输入/输出设备变化 + 采样率骤降检测（蓝牙耳机切 HFP 时采样率常由 48/44.1kHz 骤降至 16kHz/8kHz 或切至 HFP 端口） | `IMMNotificationClient` 监听 `eCommunications` 角色设备变化或蓝牙 Hands-Free Audio 端点激活 | **零权限** | 仅在佩戴蓝牙耳机时生效，插有线耳机或用电脑内置麦时无此信号；适合作为强置信度加分项 + 触发采样率重置保护。 |
| **6. 日历事件联动** | EventKit（需日历权限）或 Google/飞书/Outlook OAuth 日历 API | 同左（OAuth / 本地日历接口） | 需日历授权 | 临时拉会（Ad-hoc）不在日历里；适合做“会前 1 分钟弹窗提示一键入会并录制”以及自动填充会议标题与参会人名单（Recall.ai 与 MeetRec 均采用此模式）。 |

### 3.2 工业界多信号加权与防误报实践

参考开源跨平台生产库 [`hoangvvo/meeting-record`](https://raw.githubusercontent.com/hoangvvo/meeting-record/main/native/common/meeting-catalog.c) 与 [`Mac Note Taker`](https://macnotetaker.com/blog/which-app-is-using-mic-coreaudio-process-objects) 的线上经验，成熟的自动检测引擎遵循 **“分级置信度 + 严格防抖 + 环形预录”** 架构：

1. **典型加权评分规则**（以 `meeting-record` 为例）：
   - `KnownApp = 40`（已知会议桌面端或识别到会议 URL 的浏览器）
   - `PlayingAudio = 30`（该应用存在活跃输出流）
   - `UsingMic = 25`（该应用存在活跃输入流）
   - `RecognisedCallControl = 5`（UI 树检测到明确通话中控件，如“离开/挂断”按钮）
   - **判定逻辑**：
     - 仅开着飞书/钉钉聊天（40 分）→ **不触发**；
     - 用 Chrome 刷 B站（无会议 URL，仅输出 30 分）→ **不触发**；
     - 桌面会议软件（40）+ 占麦（25）或 + 输出（30）→ **高置信度触发**（≥65 分）；
     - 浏览器必须在**命中精确会议 URL/标题**且**同时占麦**时才判定为会议（避免在网页端打开会议大厅预览页还没入会就误录，也避免网页语音输入误录）。
2. **线上必踩的工程防坑清单**：
   - **必须排除自身 PID**：录音工具自己开麦录音时，自身进程也会出现在 `IsRunningInput == 1` 和 `eCapture Active` 里，若不排除会导致“自己检测自己开会”的无限触发循环（`Mac Note Taker` 实踩坑）。
   - **CoreAudio 回调风暴防抖**：AirPods 入会切 HFP 时，CoreAudio 监听器实测会**每秒触发 9 次以上**无状态变化的 burst 回调；`Mac Note Taker` 曾因未做状态去重导致 SwiftUI 持续重绘，运行 6 天后主线程 CPU 跑满 100%。**必须记录上一次状态快照，仅在实际状态跃迁时派发事件，并对扫描逻辑做节流/防抖（50–300ms）**。
   - **环形预录缓冲（Ring Buffer）**：产品体验上，**“检测到会议 → 弹窗问用户是否录制（或自动开始）”**往往晚了 3–10 秒。参考 [`MeetRec`](https://github.com/mmaximov97/meeting-recorder)，一旦进入高置信度待机态即启用内存环形缓冲保留最近 5–10 秒音频，用户点确认时无缝拼接，不丢开场第一句话（未确认则直接丢弃内存不落盘，兼顾隐私）。
   - **自动跟麦（Auto Follow Mic）**：用户经常在系统设置里默认用笔记本麦，但在 Zoom/腾讯会议里单独选了 AirPods 麦。Windows 上可通过 `IAudioSessionManager2` 统计哪个 `eCapture` 设备上挂载了目标会议进程的活跃会话（`PreferredMicrophoneId`），自动锁定同一支麦克风录制本端轨，避免“录了一小时笔记本空白麦”的惨剧（`meeting-record` 已实现，而 Recall.ai 文档坦言其在 macOS 上目前仍受限于系统默认输入设备）。

---

## 四、会议软件专属 / 插件层替代路线评估

除了 OS 级内录，市场上还存在三类“会议软件专属/插件层”路线。对个人全场景自用工具而言，实证评估结果如下：

### 4.1 浏览器扩展路线（`chrome.tabCapture` + 麦合成）
- **机制**：MV3 Service Worker 响应用户点击扩展按钮 → 调 `chrome.tabCapture.getMediaStreamId` → 传给 Offscreen Document → `getUserMedia` 拉取 Tab 音频（并用 `AudioContext` 播回扬声器防静音）+ 另开 `getUserMedia({audio: true})` 录本端麦，双轨或混音上传。
- **实测硬伤**：
  1. **无法覆盖任何桌面客户端**（国内 80%+ 会议在腾讯会议、飞书、钉钉桌面端进行）；
  2. **无法无感自动开启**（受 `activeTab` 用户手势强约束，忘点一下整场漏录）；
  3. 回放 `AudioContext` 破坏网页内选定耳机、增加延迟，且扩展页崩溃或 Service Worker 休眠易断录。
- **结论**：不适合做主采集方案，仅适合作为极轻量“元数据辅助插件”。

### 4.2 会议平台官方 SDK / Open API 路线

| 平台 | 官方接口能力 | 个人普通用户能否无感获取实时音频流？ | 核心门槛与官方限制证据 |
|---|---|---|---|
| **Zoom Meeting SDK（Raw Data）** | `onOneWayAudioRawDataReceived`（按人独立 PCM 分轨！）/`onMixedAudioRawDataReceived` | **绝对不能无感** | 经 [Zoom 官方 Raw Data 文档](https://developers.zoom.us/docs/meeting-sdk/macos/default-ui/advanced-features/raw-data/) 与 [Zoom DevForum #138622](https://devforum.zoom.us/t/access-to-meeting-sdk-raw-audio-without-special-enablement/138622)（2025-11）确认：① 必须以参会者身份（Bot 或自研 SDK 客户端）加入会议；② 必须获主持人授予 Local Recording 权限（或提前经 Zoom Marketplace 公开 OAuth App 拿到 `app_privilege_token`）；③ 启动 `startRawRecording`/`StartRawLiveStream` 时 **SDK 强制向全体参会者弹出录制/推流合规提示**。 |
| **腾讯会议 Open API** | REST API（会议管理、云录制文件下载、会中实时转写开启/推送） | **不能** | 经 [腾讯云官方计费与版本对比表](https://cloud.tencent.com/document/product/1095/35539) 与 [REST API 概览](https://cloud.tencent.com/document/product/1095/113415) 确认：① **“API 能力对接”仅对商业版（6 席起，¥1,390/席/年，最低年费 ¥8,340）及企业版开放**，免费版与专业版无权对接企业自建 API；② 虽在 2026 年面向个人免费版开放了极有限的 CLI/MCP 调用额度（10 次/天），但录音/转写仍依赖会议开启云录制/转写且受主持人权限管控，**无无感实时原始音频流接口**。 |
| **飞书开放平台** | `GET /open-apis/vc/v1/meetings/:meeting_id/recording`（录制文件）、`GET /open-apis/minutes/v1/minutes/:minute_token`（飞书妙记） | **不能** | 经 [飞书获取录制文件文档](https://open.feishu.cn/document/server-docs/vc-v1/meeting-recording/get?lang=zh-CN)（2026-06-21 更新）与 [获取妙记信息文档](https://open.feishu.cn/document/server-docs/minutes-v1/minute/get?lang=zh-CN)（2026-03-26 更新）确认：① 仅支持**会后拉取**（必须会议开启云录制且结束后收到录制完成事件）；② 必须通过企业自建应用/商店应用并经**企业管理员审批**权限（`获取会议录制信息`/`查看妙记文件`）；③ 无实时原始音频流，且普通个人参加外部企业会议时无法越权开启或拉取。 |
| **钉钉开放平台** | `POST /v1.0/conference/videoConferences/{conferenceId}/cloudRecords/start` 及云录制查询接口 | **不能** | 经 [钉钉开放平台官方文档](https://open.dingtalk.com/document/orgapp-server/video-conference-open-cloud-recording.md) 确认：① 权限表明确标注 **“第三方个人应用：暂不支持”**，仅限企业内部应用或第三方企业应用；② 接口参数 `unionId` 明确要求 **“只有当用户是会议主持人时，才有权限开启云录制”**；③ 同样无实时原始音频流 API。 |

### 4.3 商业桌面无 Bot SDK（以 Recall.ai Desktop Recording SDK 为代表）
- **工作原理**（据 [Recall.ai Desktop SDK 文档](https://docs.recall.ai/docs/desktop-sdk) 与 [FAQ](https://docs.recall.ai/docs/desktop-recording-sdk-faq)，2026-11 更新）：
  - 以 npm 包形式嵌入 Electron（内置 `desktop_sdk_macos_exe` / `agent-windows.exe` 原生进程）；
  - 标准模式底层仍调用 OS 音频/屏幕捕获 API，并借助 **OS Accessibility API** 读取会议窗口的通话状态、参会人进出及正在发言人高亮（同时生成伪参与者 `32766` 本端麦 + `32767` 远端系统音）；在部分 macOS 平台还提供 **Raw Media 模式**（拦截解析客户端与服务器通信拿独立音轨）。
- **为何不适合本项目直接采用**：
  1. **国内主力会议软件缺失**：主力支持 Zoom、Microsoft Teams、Google Meet、Slack Huddle，**不原生支持腾讯会议、飞书、钉钉**；
  2. **强依赖云端，不支持离线录制**：FAQ 明确写明 *"Currently offline recording support is not available"*，断网超过 60 秒（Raw Media）至 2 分钟（标准）录制即自动中止；
  3. **macOS 权限极重且不可自控**：至少要求 `microphone` + `screen-capture`（或 system audio）+ `accessibility` 三项权限，且 macOS 上甚至无法覆盖指定麦克风（若会议软件选的麦与系统默认输入不一致就会丢本端声音）；
  4. **按量付费 + 数据出境/上云**，不符合本地可控、低成本个人工具定位。

---

## 五、开源参考实现速览（可直接借鉴用于原型）

| 项目 | 协议 | 技术栈 | 在本专题最值得直接复用的设计 |
|---|---|---|---|
| **[`hoangvvo/meeting-record`](https://github.com/hoangvvo/meeting-record)** | **MIT** | Rust + Node/TS + Swift (macOS) + C++ (Windows) | **目前最完整的跨平台参考库**：包含 30+ 会议软件（含腾讯会议/VooV/飞书/Lark/微信/企业微信/Teams/Zoom/Slack）的 `meeting-catalog.c`、Windows 多根进程树与 PID 防复用 `CaptureRoots.h`、Teams/WhatsApp/8x8 兼容降级策略 `windows-capture-policy.h`、Windows `IUIAutomation` 超时受控浏览器 URL 探测、以及按会议会话自动跟麦（`PreferredMicrophoneId`）。 |
| **[`kizuna-ai-lab/sokuji`](https://github.com/kizuna-ai-lab/sokuji/blob/296965f6/native/audio-host/win/main.cpp)** | 开源（需核对根仓库 LICENSE） | 纯 MSVC C++（零 WIL / 零 Media Foundation 依赖） | 极其干净的 Windows WASAPI Process Loopback 单文件示范：`AppRootPid` 同镜像名封顶回溯防爬到 `explorer.exe` + `IAudioSessionManager2` 枚举活跃应用 + `IAgileObject` 防 COM 激活挂死。 |
| **[`dws741119/SoundRouter`](https://github.com/dws741119/SoundRouter/blob/main/Sources/AudioRouterCore/AudioProcess.swift)** | 开源（需核对根仓库 LICENSE） | Swift (macOS 14.2–26) | macOS CoreAudio Process Object 三层归户（最外层 `.app` 优先于父进程链，专克 XPC/Helper）+ **macOS 26 `IsRunning` 监听绕过 Bug** 的干净实现。 |
| **[`mmaximov97/meeting-recorder` (MeetRec)](https://github.com/mmaximov97/meeting-recorder)** | **MIT** | Tauri + Rust + 轻量 Meet Chrome 扩展 | 双轨 WAV 落盘 + **5–10 秒环形预录缓冲（Ring Buffer）** + 零音频捕获的轻量 Chrome 扩展（仅传 Meet 发言人高亮与页面静音态）。 |
| **[`insidegui/AudioCap`](https://github.com/insidegui/AudioCap)** | **BSD-2-Clause** | Swift (macOS 14.4+) | macOS CoreAudio Process Tap 最经典极简教学样本。 |

---

## 六、遗留问题与待验证项（供 Wave 2 或原型实测验证）

1. **国内桌面会议软件在 Windows WASAPI Process Loopback 下是否也使用 `AudioCategory_Communications`？**
   - 目前实证确认 New Teams、WhatsApp、8x8 Work 触发 `AudioCategory_Communications` 静默吐零，而 Zoom、Slack、浏览器版 Teams 正常。**尚未查到腾讯会议（`wemeetapp.exe`）、飞书（`Feishu.exe`）、钉钉（`DingTalk.exe`）在 Windows 11 26200+ 上是否显式设置 `AudioCategory_Communications` 的一手实测数据**——必须在 Windows 真机原型第一天用 `IAudioMeterInformation` + `ApplicationLoopback` 实测这三款国内软件！
2. **微信 / 企业微信桌面端通话状态区分**：
   - 微信 Windows（`Weixin.exe` 4.x）/ macOS（`com.tencent.xinwechat`）把语音通话、视频号、朋友圈视频塞在同一个主进程家族里；仅靠“占麦 + 有输出”可较好排除刷视频号，但在“按住发 3 秒语音消息”时也会短暂占麦，需在原型中设**最小持续占麦时长阈值**（例如持续占麦 ≥ 5 秒且同步伴随持续输出才触发会议检测）。
3. **macOS 26 `CATapDescription.bundleIDs` 对嵌套 Helper / `com.apple.WebKit.GPU` 的匹配语义**：
   - Apple 文档仅写明 `bundleIDs` 为进程 BundleID 数组，但尚未有公开实测说明传入父包名（如 `com.electron.lark`）时系统是否自动包含 `com.electron.lark.helper`，以及能否涵盖 `com.apple.WebKit.GPU`。原型阶段在 macOS 26 上需实测确认，稳妥起见仍应保留 `kAudioHardwarePropertyProcessObjectList` 归户展开全部子进程 `AudioObjectID` 的逻辑。
4. **钉钉在 `meeting-record` 中暂缺条目**：
   - `hoangvvo/meeting-record` 已收录腾讯会议、飞书、Lark、微信、企业微信，但未收录钉钉（`com.alibaba.DingTalkMac` / `com.alibaba.DingTalk-Helper` / `DingTalk.exe`），自研目录时需手动补齐并在真机核实钉钉会议窗口与音频子进程行为。
