# [1-macos-capture-internals] macOS 桌面内录栈、权限演变与蓝牙双轨工程

> 调研日期：2026-12-10  
> 覆盖系统版本：macOS 14.2/14.4 Sonoma、macOS 15 Sequoia、macOS 26 Tahoe（并附注 2026 年底最新 macOS 27 变化）  
> 核心目标：为个人全场景会议录音与 AI 纪要工具（默认佩戴 AirPods/蓝牙/有线耳机开会）厘清 macOS 桌面内录的三条技术路线、进程级精准采集细节、TCC 权限与分发门槛，以及蓝牙耳机双轨同步的真实工程坑点。

---

## 核心结论速览

1. **首选路线明确：CoreAudio Process Tap（macOS 14.2+，建议最低支持 14.4+）+ 独立裸采麦克风（Raw `AUHAL` / `AVAudioEngine`）**。
   - **免装驱动、不劫持系统路由、不要求“屏幕录制”权限**（仅需窄范围的 `System Audio Recording Only` 权限）、不会触发 macOS 屏幕共享状态而静默全系统通知横幅，且工作在底层 HAL 层，连 `callservicesd`（iPhone 连续互通通话）和 `avconferenced`（FaceTime）等无窗口守护进程都能录到。
   - **发行方式必须按“非沙盒 + Developer ID 签名 + 公证（Notarization）”规划**：2026 年 11 月同代码 A/B 实测表明，开启 `com.apple.security.app-sandbox = true` 会导致 `AudioHardwareCreateProcessTap` 静默报错失败且无系统日志提示，主流系统内录工具（Audio Hijack、CoreAudioTapKit、Vanto Sound、Soundpane 等）均不走 Mac App Store。
2. **ScreenCaptureKit（SCK）不适合纯音频会议录音工具**：
   - 虽然支持按 App 过滤（`SCContentFilter`）且 macOS 15 新增了 `captureMicrophone`，但它**没有纯音频流**（哪怕建一个 2×2 像素 1fps 的假视频流，macOS 也会判定为 `displayShared`，导致**全局静默所有 App 的通知横幅**并在控制中心显示“正在共享屏幕”）；
   - 必须申请敏感的“屏幕录制”权限，在 macOS 15/26 上面临**每月周期性重弹确认框**且首次授权必须重启 App；
   - 停留在窗口合成器层，**完全听不到 `callservicesd` / `avconferenced` 等后台系统通话进程**。
3. **虚拟声卡路线（BlackHole / `AudioServerPlugIn` / `AudioDriverKit`）已成历史包袱**：
   - Apple 官方在 `AudioDriverKit` 文档中明文规定：**`AudioDriverKit` 仅支持物理音频设备，虚拟声卡仍应使用 HAL `AudioServerPlugIn`**；
   - 虚拟声卡方案（如 BlackHole）需要管理员密码安装插件、手动配置 Multi-Output Device，会导致**键盘物理音量键失效**、换一副耳机就要重配、进程崩溃时整机静音；连深耕 22 年的 Rogue Amoeba 也已于 2024 年底彻底淘汰需要降低 Apple Silicon 安全策略的 ACE 引擎，全面转向基于系统新接口的 **ARK** 后端（纯录音产品 Audio Hijack / Piezo 已完全免装驱动）。
4. **戴蓝牙耳机（AirPods）场景有四大“静默杀手”，必须提前防死**：
   - **严禁同进程开启 `VoiceProcessingIO`（VPIO / 硬件 AEC）**：不仅会静默杀死同进程的 Process Tap，还会跨进程篡改系统设备流配置，导致 **Microsoft Teams / Chrome WebRTC 里你的麦克风变闷甚至被远端完全听不见**；戴耳机时物理上无回声路径，麦克风必须裸采（Raw）；
   - **A2DP→HFP 切流与按音量键触发 BTAudio 过载会静默杀掉 Tap**：切换时不触发“默认设备变更”事件，必须同时监听 `kAudioDevicePropertyNominalSampleRate` 并部署 **Buffer Stall Watchdog（缓冲停滞看门狗）**；
   - **`kAudioTapPropertyFormat` 会虚报采样率**：Tap 报 48 kHz 而 AirPods HFP 实际跑在 24 kHz（或蓝牙 A2DP 跑在 44.1 kHz），直接轻信会导致录音 2× 变调加速；必须读 Aggregate 设备的实际标称采样率或按 `mSampleTime` / 墙钟实测；
   - **聚合设备中挂接蓝牙耳机时，必须屏蔽硬件输入流**：双工耳机的 Aggregate 输入流中第 0 路是硬件麦克风，Tap 在最后；不通过 `kAudioDevicePropertyIOProcStreamUsage` 禁用前置硬件输入流，会意外拉起耳机麦克风、强制把 AirPods 踢进低音质 HFP 模式。

---

## 1. 三大 macOS 桌面内录技术路线全景对比

> **先澄清一个 2026 年常见误区**：网上不少文章误传“macOS 26 Tahoe 自带录屏终于支持系统内录”。据 [Narada 对 macOS 26 Tahoe 官方用户手册的核查（2026-08）](https://www.getnarada.app/guides/macos-tahoe-system-audio-recording)，**macOS 26 Tahoe 自带的 `⌘⇧5` 截屏工具与 QuickTime 依然仅支持麦克风录音**——真正的变化是 Apple 在 macOS 26 文档集中正式补齐了早在 macOS 14.2 就上线的 CoreAudio Process Tap 指南。直到 **macOS 27（2026 年底发布）**，自带录屏工具才首次加入系统音频录制选项（[ZoomCap 2026-09](https://zoomcap.live/blog/screencapturekit-audio)、[iDownloadBlog 2026-12-08](https://x.com/iDownloadBlog/status/2130355034768523428)）。

| 对比维度 | 路线 1：CoreAudio Process Tap (`AudioHardwareCreateProcessTap`) | 路线 2：ScreenCaptureKit (`SCStream` Audio) | 路线 3：虚拟声卡 / HAL 插件 (`BlackHole` / `AudioServerPlugIn` / ARK) |
|---|---|---|---|
| **工作层级** | CoreAudio HAL（硬件抽象层），所有流向输出设备的声音均可截获 | 窗口合成器 / 应用层（`replayd`），依赖 GUI 登录会话 | 虚拟硬件驱动层（`/Library/Audio/Plug-Ins/HAL/`） |
| **最低系统版本** | **macOS 14.2+**（工程实践强烈建议 **≥ 14.4** 以对齐新版 TCC 分类） | 系统音：**macOS 13.0+**；内建麦采集：**macOS 15.0+**；分轨直写：`mixesAudioWithMicrophone=false` 需 **macOS 27.0+** | macOS 10.10+（ARK 插件要求 macOS 14.5+） |
| **驱动安装与用户配置** | **零驱动、零配置**，不改动用户默认输出设备 | **零驱动、零配置** | 需管理员密码安装插件并重启 `coreaudiod`；BlackHole 还需手动在 Audio MIDI Setup 建 Multi-Output Device |
| **权限类型与弹窗文案** | **`kTCCServiceAudioCapture`**（Info.plist 键 `NSAudioCaptureUsageDescription`）<br>归类于 **System Audio Recording Only**（仅系统音频） | **`kTCCServiceScreenCapture`**（`NSScreenCaptureUsageDescription`）<br>归类于 **Screen & System Audio Recording**（哪怕只录声音也要录屏权限） | 仅需普通麦克风权限（系统把虚拟设备当成麦克风） |
| **屏幕共享副作用** | **无**（状态栏仅显示紫色录音指示点，通知横幅正常弹出） | **严重**：无纯音频流，挂 2×2@1fps 视频也会触发 `displayShared`，**全局静默所有 App 通知横幅**并在控制中心显示“正在共享屏幕” | 无（但 Multi-Output Device 会导致**物理音量键失效**） |
| **进程/应用级精准隔离** | **原生支持按 CoreAudio Process Object 列表包含或排除**，可精确锁定多进程会议软件并排除自身；也可截获无窗口系统守护进程（`callservicesd` / `avconferenced`） | 支持按 App 列表过滤（`SCContentFilter` 的 `includingApplications` / `excludingApplications`），但**按 App 而非窗口生效**，且**完全漏录无窗口后台守护进程** | 传统虚拟声卡（BlackHole）只能全系统混音；商业方案（Rogue Amoeba Loopback/SoundSource）需结合 Process Tap / 私有 ARK 插件才能按 App 路由 |
| **权限预检与静默失败风险** | **无公开预检/申请 API**；被拒后所有 API 仍返回 `noErr`，但吐全 0 静音缓冲；需靠 `AudioDeviceStart` 触发弹窗或私有 `TCCAccessPreflight` | 有 `CGPreflightScreenCaptureAccess()`（但 CLI 裸二进制结果常不准），首次授权必须重启 App | 安装即生效，但若用户忘记把默认输出切回真实耳机或中转 App 崩溃，会直接导致**全机无声** |
| **沙盒与 Mac App Store** | **实际上不可行**（开启 App Sandbox 会静默报错失败，见第 2.3 节） | 支持沙盒，可上架 Mac App Store | 无法上架 Mac App Store（禁止安装系统级 HAL 插件） |
| **典型开源/商业代表** | AudioCap、AudioTee、Overheard、echo99、Tapelark、Stat Space、Soundpane、Corti、CoreAudioTapKit、Rogue Amoeba Audio Hijack (ARK) | ZoomCap、MacParakeet（2026-05 切换）、OBS | BlackHole、Background Music、Rogue Amoeba Loopback/SoundSource (ARK Plugin) |

---

### 1.1 CoreAudio Process Tap API 底层机制与进程级精准采集

CoreAudio Process Tap 的完整链路包含 **三个核心对象**：**Process Tap（探针）→ Private Aggregate Device（私有聚合设备）→ IOProc（实时音频回调）**（参考 [Apple 官方文档](https://developer.apple.com/documentation/coreaudio/capturing-system-audio-with-core-audio-taps)、[Tapelark 2026-10](https://victorantos.com/posts/macos-process-taps-tapelark/)、[DGR Labs 2026-04](https://dgrlabs.co/blog/2026-04-25-capturing-system-audio-on-macos-in-2026.html)）。

#### （1）枚举进程对象与多进程会议软件的精准归因
`CATapDescription` 接收的**不是 Unix PID，而是 CoreAudio Process Object（`AudioObjectID`）**。值得注意的是：**枚举当前哪些 App 正在发声或占用麦克风，完全不需要任何 TCC 权限**（[Stat Space 2026-11-10](https://statspace.app/blog/per-app-volume-macos-core-audio-process-taps)）：
- 通过系统对象属性 `kAudioHardwarePropertyProcessObjectList` 获取所有已连接 CoreAudio 的进程对象列表；或通过 `kAudioHardwarePropertyTranslatePIDToProcessObject` 将单个 PID 转换为 `AudioObjectID`（注意：若某 App 启动后从未打开过音频设备，它尚无 Process Object，返回 `kAudioObjectUnknown`）。
- 每个 Process Object 可查询四个关键属性：
  - `kAudioProcessPropertyPID`（Unix PID）
  - `kAudioProcessPropertyBundleID`（Bundle ID）
  - `kAudioProcessPropertyIsRunningOutput`（是否正在播放声音）
  - `kAudioProcessPropertyIsRunningInput`（是否正在采集麦克风）
- **macOS 26 实测大坑——状态监听失效**：[Stat Space（2026-11-10）](https://statspace.app/blog/per-app-volume-macos-core-audio-process-taps) 实测发现，**在 macOS 26 上直接监听 `kAudioProcessPropertyIsRunningOutput` 和 `kAudioProcessPropertyIsRunningInput` 的属性回调永远不会触发！只有监听 `kAudioProcessPropertyIsRunning` 才会通知**，正确做法是监听 `IsRunning`，在回调中重新读取 `IsRunningOutput` / `IsRunningInput`，并对突发抖动做 ~50 ms 防抖合并（coalesce）。
- **多进程会议软件（Chrome / Electron / Zoom / Slack / Safari）的精准归因算法**：
  实际发声的往往不是主进程，而是子进程或系统 XPC 服务（如 `Google Chrome Helper.app`、`com.tinyspeck.slackmacgap.helper`、`com.apple.WebKit.GPU`）。综合 [Stat Space](https://statspace.app/blog/per-app-volume-macos-core-audio-process-taps)、[Soundpane `DECISIONS.md`](https://raw.githubusercontent.com/laszlo-farkas/soundpane/main/DECISIONS.md)、[auricle (cleoanka.com)](https://www.cleoanka.com/en/notes/core-audio-process-taps/) 与 [corti `LESSONS.md`](https://raw.githubusercontent.com/vasovagal/corti/main/design/LESSONS.md) 的生产实践，成熟归因采用**三层合并规则**：
  1. **Responsible Process 追溯**：运行时 `dlsym` 可选加载 libsystem 私有符号 `responsibility_get_pid_responsible_for_pid(pid)`，将 `com.apple.WebKit.GPU` / `WebContent` / `Networking` 归回宿主应用（如 Safari），并将 Electron/Chromium Helper 归回父 App；
  2. **Bundle ID 路径/后缀规整**：取可执行文件路径上最外层的 `.app` bundle，或截断 `.helper` / `.helper.renderer` 后缀（例如把 `com.google.Chrome.helper.renderer` 归一化为 `com.google.Chrome`）；
  3. **多 Process Object 打包进同一个 Tap**：将一个会议应用下所有发声的子进程 `AudioObjectID` 列表整体传入 `CATapDescription(stereoMixdownOfProcesses: processObjects)`；会议中途若出现新子进程，可直接更新运行中 Tap 的 `kAudioTapPropertyDescription`（保持相同 UUID，无需重建 Aggregate，参考 [auricle](https://www.cleoanka.com/en/notes/core-audio-process-taps/)）。
  - *特别注意*：务必过滤排除 `coreaudiod` 本身与自身进程（`self_pid`）。

#### （2）`CATapDescription` 两种模式与四个极易踩中的 API 陷阱
| 构造方式 | 语义 | `isExclusive` 默认值 | 适用场景 |
|---|---|---|---|
| `CATapDescription(stereoMixdownOfProcesses: [objs])` / `monoMixdownOfProcesses:` | **白名单模式**：仅采集列表内进程的输出混音 | `false` | 精准只录指定会议软件（Zoom / Teams / 飞书 / 腾讯会议），自动过滤微信提示音、B站、Spotify |
| `CATapDescription(stereoGlobalTapButExcludeProcesses: [selfObj])` / `monoGlobalTapButExcludeProcesses:` | **黑名单全局模式**：采集全系统输出，排除列表内进程（通常排除自身） | `true` | 不确定会议跑在哪个浏览器/守护进程（如 iPhone Continuity 电话 `callservicesd`），确保零漏录 |

**四大已验证的 API 陷阱（每条均曾导致开发者数日排查）**：
1. **`isExclusive` 是方向开关，不是“独占锁”**：[DGR Labs（2026-04-25）](https://dgrlabs.co/blog/2026-04-25-capturing-system-audio-on-macos-in-2026.html) 直接核查了 Xcode SDK 头文件 `CATapDescription.h`：
   > `@property (atomic, readwrite, getter=isExclusive) BOOL exclusive; // True if this description should tap all processes EXCEPT the process listed in the 'processes' property.`
   如果用 `stereoGlobalTapButExcludeProcesses: [myObj]` 初始化后又手欠写了 `isExclusive = false`，语义会立刻反转为“只录我自己”，导致接口全返 `noErr` 却全程吐 0.0 静音！
2. **`kAudioAggregateDeviceTapAutoStartKey` 决定静音期是否出回调**：[Darko Tasevski（2025/macOS 26）](https://darkotasevski.dev/writing/capturing-macos-system-audio-with-a-core-audio-process-tap/) 实测对比发现：
   - 设为 `true` 时，若当前没有任何被 Tap 的进程在发声，`coreaudiod` 会停留在 `register_autostart_context` 等待写入者，设备 `IsRunning` 为 `0`，IOProc **一次都不触发**（极易被误判为 TCC 权限被拒）；
   - 设为 `false` 时，即使系统完全安静，IOProc 也会以恒定节拍持续输出 `-180 dBFS` 数字静音，非常适合需要**连续时间轴对齐**的会议录制；
   - 此外，若误用 `stereoMixdownOfProcesses: []`（空包含列表）配合 `AutoStart = true`，则永远没有任何进程能唤醒它。
3. **`AudioDeviceCreateIOProcIDWithBlock` 队列与 Swift 6 陷阱**：
   - [DGR Labs（2026-04-25）](https://dgrlabs.co/blog/2026-04-25-capturing-system-audio-on-macos-in-2026.html) 发现：**在 macOS 26 上给 `AudioDeviceCreateIOProcIDWithBlock` 传 `nil` 队列（本意使用默认实时线程）会静默注册失败**，必须传入显式的非空 `DispatchQueue`；
   - [Tapelark（2026-10）](https://victorantos.com/posts/macos-process-taps-tapelark/) 与 [echo99](https://www.echo99.app/core-audio-process-taps) 均证实：**Swift 6 中若在 `@MainActor` 类型内直接写 IOProc 闭包，闭包会隐式继承主线程隔离，CoreAudio 后台线程一回调就立刻在 `_swift_task_checkIsolatedSwift` 崩溃**；必须在 `nonisolated` 函数中显式声明 `@Sendable` 闭包；
   - **严禁直接把 Process Tap 聚合设备塞给 `AVAudioEngine`**：[DGR Labs](https://dgrlabs.co/blog/2026-04-25-capturing-system-audio-on-macos-in-2026.html) 证实对 `AVAudioEngine.inputNode` 设置 `kAudioOutputUnitProperty_CurrentDevice` 虽返回 `noErr`，底层 AUHAL 实际抛出 `-10877` 并静默退回读取系统默认麦克风；必须直接在 Aggregate 上用 `AudioDeviceCreateIOProcIDWithBlock` 读取。
4. **`AudioObjectRemovePropertyListenerBlock` 在 Swift 中无法移除监听**：[Darko Tasevski](https://darkotasevski.dev/writing/capturing-macos-system-audio-with-a-core-audio-process-tap/) 与 [Tapelark（macOS 26.2 实测）](https://victorantos.com/posts/macos-process-taps-tapelark/) 均发现 Swift 闭包每次桥接为新的 Objective-C Block 对象，导致 `AudioObjectRemovePropertyListenerBlock` 返回 `noErr` 但监听器继续触发（存在 UAF 风险）。正确做法是改用 C 函数指针 API `AudioObjectAddPropertyListener` / `AudioObjectRemovePropertyListener` 配合固定 context 指针。

#### （3）实时线程铁律与销毁死锁防护
- **IOProc 硬实时红线**：48 kHz 下 512 帧缓冲的回调截止时间仅 **10.67 ms**。[echo99](https://www.echo99.app/core-audio-process-taps) 实测在 IOProc 内直接调用 `AVAudioFile.write` 会因磁盘 I/O 阻塞 11–42 ms，连续超时后 **`coreaudiod` 会直接停止吐出 Tap 音频并永久替换为全 0 静音（无任何错误提示）**，曾导致一段会议丢失 76 秒远端声音。正确范式是：**IOProc 内只做无锁 SPSC Ring Buffer 内存拷贝**（不分配内存、不加阻塞锁、不打日志、不写文件），由独立高优先级写盘线程（如 `.userInteractive` 独立 `Thread`，避开 Swift 并发池饿死，参考 [Tapelark 8 小时压测复盘](https://victorantos.com/posts/macos-process-taps-tapelark/)）异步落盘。
- **两类 `AudioDeviceStop` 死锁**：
  1. 绝不能在 IOProc 所在的 `ioQueue` 上调用 `AudioDeviceStop`，因为 `AudioDeviceStop` 会同步等待正在执行的 IOProc 返回，必然死锁（[Overheard](https://getoverheard.dev/blog/system-audio-without-a-virtual-driver/)）；
  2. 当蓝牙设备突然断连导致硬件/聚合设备已死亡（`kAudioDevicePropertyDeviceIsAlive == 0`）时，调用 `AudioDeviceStop` 可能会无限阻塞，此时应跳过 `AudioDeviceStop`，直接按序执行 `AudioDeviceDestroyIOProcID` → `AudioHardwareDestroyAggregateDevice` → `AudioHardwareDestroyProcessTap`（[Soundpane `DECISIONS.md`](https://raw.githubusercontent.com/laszlo-farkas/soundpane/main/DECISIONS.md)）。
  3. 每次重建 Aggregate 必须生成全新 UUID，因为销毁是异步的，复用 UID 会冲突（[Tapelark](https://victorantos.com/posts/macos-process-taps-tapelark/)）。

---

### 1.2 ScreenCaptureKit 音频采集：能力边界与工程代价

基于 [ZoomCap（2026-09-29，核查至 macOS 27 文档）](https://zoomcap.live/blog/screencapturekit-audio)、[Thunder Kitty](https://www.thunderkitty.app/learn/2000-buffers-of-nothing/)、[Darko Tasevski](https://darkotasevski.dev/writing/capturing-macos-system-audio-with-a-core-audio-process-tap/) 与 [Recall.ai](https://www.recall.ai/blog/how-to-get-access-to-system-audio)：

- **核心 API 演进**：
  - macOS 13.0+：`SCStreamConfiguration.capturesAudio = true`，支持 `sampleRate`（仅 `8000 / 16000 / 24000 / 48000`，其他值回退 48 kHz）、`channelCount`（1 或 2）、`excludesCurrentProcessAudio`，通过 `SCStreamOutputType.audio` 回调 `CMSampleBuffer`。
  - macOS 15.0+：新增 `captureMicrophone = true`、`microphoneCaptureDeviceID`、`SCStreamOutputType.microphone` 以及直写文件的 `SCRecordingOutput`（但 macOS 15/26 下 `SCRecordingOutput` 强行把麦与系统音混为单轨，直到 **macOS 27.0** 才新增 `SCRecordingOutputConfiguration.mixesAudioWithMicrophone = false` 支持双音轨直写）。
- **按应用过滤（Per-App Audio）的规则与盲区**：
  - 通过 `SCContentFilter(display:includingApplications:exceptingWindows:)` 或 `excludingApplications:` 可按 `SCRunningApplication` 过滤声音。
  - **规则一（不支持单窗口过滤音频）**：Apple WWDC22 明确音频策略永远按 **App 级别**生效——即便只选一个 Safari 窗口，也会录到所有 Safari 标签页的声音；排除一个 Safari 窗口则会静音整个 Safari（[ZoomCap](https://zoomcap.live/blog/screencapturekit-audio)）。
  - **规则二（漏录后台守护进程通话）**：[Thunder Kitty](https://www.thunderkitty.app/learn/2000-buffers-of-nothing/) 实测证实，iPhone Continuity 接听的手机电话由 `callservicesd` 播放、FaceTime 音频由 `avconferenced` 播放，两者都没有 GUI 窗口，**ScreenCaptureKit 完全看不见也录不到它们的声音**。
  - **规则三（无纯音频模式，必触发屏幕共享状态）**：即便将视频流缩到 `2×2 px @ 1 fps` 并丢弃所有视频帧，macOS 仍将应用列为控制中心“Currently Sharing”，且 `NotificationCenter` 会记录 `muted by display state (displayShared)`，**静默全 Mac 所有 App 的通知横幅**（[Darko Tasevski](https://darkotasevski.dev/writing/capturing-macos-system-audio-with-a-core-audio-process-tap/)）。
  - **规则四（仅限图形登录会话 + 双时钟独立）**：SCK 无法在无头后台（headless/SSH/LaunchDaemon）工作（[Hark `permissions.md`](https://github.com/PhantomYdn/hark/blob/main/docs/permissions.md)）；且 Apple DTS 工程师明确指出 `.audio` 与 `.microphone` 拥有不同 `CMFormatDescription` 且运行在**完全独立的时钟**上，绝不能直接写入同一个 `AVAssetWriterInput`，必须分轨写入并按 `presentationTimeStamp` 对齐（[ZoomCap](https://zoomcap.live/blog/screencapturekit-audio)）。

---

### 1.3 虚拟声卡与驱动路线：BlackHole、AudioDriverKit 与 Rogue Amoeba ACE → ARK

1. **为什么不用 `AudioDriverKit`（`IOUserAudioDriver`）做虚拟声卡？**
   - 直接查证 [Apple 官方文档 `Creating an audio device driver`](https://developer.apple.com/documentation/audiodriverkit/creating-an-audio-device-driver.md) 可见两道硬门槛：
     1. **官方明文不推荐虚拟设备**：
        > *"Note: When creating a virtual device, best practice is to use an Audio Server Driver Plug-in instead, as described in Creating an Audio Server Driver Plug-in. AudioDriverKit only supports physical audio devices."*
     2. **极高的签名、权限申请与用户激活门槛**：宿主 App 与 DriverKit 扩展（`.dext`）需要向 Apple 单独申请受管 Entitlement（`com.apple.developer.system-extension.install`、`com.apple.developer.driverkit.communicates-with-drivers`、`com.apple.developer.driverkit`、`com.apple.developer.driverkit.family.audio`、`com.apple.developer.driverkit.allow-any-userclient-access`），且首次激活会触发 `System Extension Blocked` 警告，强制用户解锁系统设置手动批准，且 App 必须位于 `/Applications` 目录下。
2. **CoreAudio HAL `AudioServerPlugIn`（如 BlackHole）的真实用户代价**：
   - BlackHole 等开源虚拟声卡属于运行在 `coreaudiod` 沙盒内的用户态 HAL 插件（安装到 `/Library/Audio/Plug-Ins/HAL/`），虽免除了内核扩展，但存在四大体验硬伤（[BlackHole Wiki](https://github.com/ExistentialAudio/BlackHole/wiki/Multi-Output-Device)、[OneMira](https://dev.to/onemira/dual-track-audio-capture-on-macos-142-without-a-virtual-driver-coreaudio-process-tap-local-p8e)、[Overheard](https://getoverheard.dev/blog/system-audio-without-a-virtual-driver/)）：
     - 需要安装包与管理员密码；
     - 为了“边听边录”，用户必须去 Audio MIDI Setup 手动创建 **Multi-Output Device** 并勾选 Drift Correction，且必须保证内置扬声器排在首位；
     - **macOS 原生不支持对 Multi-Output Device 调节音量**——键盘上的物理音量加减键彻底失效；
     - 每次换用新蓝牙耳机（AirPods / 外接耳麦）都要重新勾选配置；一旦用户忘记切换或中转进程崩溃，整台 Mac 静音。
3. **行业标杆 Rogue Amoeba 从 ACE 到 ARK 的历史转折**：
   - 据 Rogue Amoeba CEO Paul Kafasis 的深度复盘（[2024-12-13 官方博客](https://weblog.rogueamoeba.com/2024/12/13/the-developers-who-came-in-from-the-cold/)），旧引擎 **ACE** 虽非严格意义的内核扩展，但在 Apple Silicon Mac 上因需要深度挂钩音频服务，迫使用户进入恢复模式调整“启动安全性实用工具”为 **Reduced Security（降低安全性）** 并走完长达 20 步、多次重启的安装流程，劝退大量用户。
   - 2020 年 WWDC 后 Rogue Amoeba 与 Apple 秘密协作，最终促成了 macOS 14.2 起的系统级官方音频采集能力；2024 年底 Rogue Amoeba 全线切换至新一代 **ARK** 后端：
     - 纯录音类应用（**Audio Hijack、Piezo、Airfoil**）：**彻底免安装器、免插件、免降低安全性、免重启**，首次启动仅申请 System Audio Access 权限即可使用；
     - 复杂虚拟路由/混音应用（**Loopback、SoundSource**，需 macOS 14.5+）：采用新的轻量级 ARK 插件，仅需输入一次管理员密码即可安装，无需修改启动安全策略或重启。
   - **商业启示**：连 Rogue Amoeba 都在 2024 年底彻底告别“驱动劫持”转向原生 Process Tap，新建的个人会议录音软件在 macOS 14.4+ 上已没有任何理由去维护一套虚拟声卡驱动。

---

## 2. 系统权限、TCC 弹窗演变与分发合规（macOS 14.2 → 15 → 26）

### 2.1 `NSAudioCaptureUsageDescription` vs `NSScreenCaptureUsageDescription`

- **系统设置面板结构演变**：
  - 在 macOS 15 及更早版本中，权限入口通常称为 `Screen Recording`；到 **macOS 26 Tahoe**，路径为 **`System Settings → Privacy & Security → Screen & System Audio Recording`**，Apple 支持文档明确写明：“*You can allow apps to record both your screen and audio, or just your audio*”，且面板下方已明确区分出 **`Screen & System Audio Recording`**（对应 `kTCCServiceScreenCapture`）与 **`System Audio Recording Only`**（对应 `kTCCServiceAudioCapture`）两个独立列表（[Qureco 2026](https://qureco.qurio-inc.com/en/blog/macos26-screen-recording-permission)、[Narada 2026-08](https://www.getnarada.app/guides/macos-tahoe-system-audio-recording)）。
  - *版本门槛提示*：多位 2026 年开发者（[DGR Labs](https://dgrlabs.co/blog/2026-04-25-capturing-system-audio-on-macos-in-2026.html)、[AudioCap](https://github.com/insidegui/AudioCap)、[auricle](https://www.cleoanka.com/en/notes/core-audio-process-taps/)、[Tapelark](https://victorantos.com/posts/macos-process-taps-tapelark/)）均把最低部署目标定在 **macOS 14.4**（尽管 `AudioHardwareCreateProcessTap` 符号标注 14.2），原因是在 14.2–14.3 上该权限归类与弹窗文案尚未定型，≥ 14.4 才能稳定落入独立的 `System Audio Recording Only` 分类。

- **Process Tap 权限的五个隐蔽坑点（必须写进 Checklist）**：
  1. **Xcode `INFOPLIST_KEY_NSAudioCaptureUsageDescription` 被静默忽略**：[Thunder Kitty](https://www.thunderkitty.app/learn/2000-buffers-of-nothing/) 实测证实，把该键写在 Xcode Build Settings 里编译时会被静默丢弃（`plutil -p` 查不到），而缺失该键时 TCC 不会报错也不会弹窗，只会让 Tap 永远吐 0！**必须直接手写进实体 `Info.plist` 文件**。
  2. **无公开预检/主动请求 API，触发点在 `AudioDeviceCreateIOProcIDWithBlock` / `AudioDeviceStart`**：
     - 仅调用 `AudioHardwareCreateProcessTap` 不会弹窗，真正弹窗发生在首次给含 Tap 的 Aggregate 注册 IOProc 或 `AudioDeviceStart` 时，且**该调用会同步阻塞（1–11 秒）直到用户点击弹窗，绝不能放在主线程**（[Darko Tasevski](https://darkotasevski.dev/writing/capturing-macos-system-audio-with-a-core-audio-process-tap/)、[Thunder Kitty](https://www.thunderkitty.app/learn/2000-buffers-of-nothing/)、[Tapelark](https://victorantos.com/posts/macos-process-taps-tapelark/)）。
     - 若需在引导页预先检测/触发权限，社区主要有三种方案：
       - **方案 A（纯公开 API，最稳）**：在后台线程构建一条临时空转管线（Tap → Aggregate → IOProc → `AudioDeviceStart`）触发系统弹窗，随后销毁；并用非零采样检测（或播放 `-90 dBFS` 极微弱探针音，[Darko Tasevski](https://darkotasevski.dev/writing/capturing-macos-system-audio-with-a-core-audio-process-tap/)）区分“真静音”与“被拒绝”。
       - **方案 B（私有 TCC 符号，非 MAS 常用）**：运行时 `dlopen` 私有 `TCC.framework` 调用 `TCCAccessPreflight("kTCCServiceAudioCapture", nil)` 与 `TCCAccessRequest`（[AudioCap](https://github.com/insidegui/AudioCap)、[Stat Space](https://statspace.app/blog/per-app-volume-macos-core-audio-process-taps)、[Overheard](https://getoverheard.dev/blog/system-audio-without-a-virtual-driver/)）。注意两点：① 若 `Info.plist` 缺少 `NSAudioCaptureUsageDescription`，调用它们会直接 abort 进程；② 用户刚点“允许”后，`TCCAccessPreflight` 在本次进程生命周期内仍可能滞后返回 `not determined`，直到下次重启（[Darko Tasevski](https://darkotasevski.dev/writing/capturing-macos-system-audio-with-a-core-audio-process-tap/)）。
  3. **必须签名 + 通过 LaunchServices 启动（`open Foo.app`）**：TCC 权限绑定的是**代码签名身份（Identifier + 证书链）**而非文件路径（[macOSTahoe 2026-08](https://macos-tahoe.com/blog/mac-screen-recording-full-disk-access-permission-keeps-asking-fix-2026/)）。未签名构建根本不弹窗；Ad-hoc 签名每次重编 `cdhash` 变化会导致重复弹窗且遗留僵尸项；在终端里直接运行 `./Foo.app/Contents/MacOS/foo` 会被归因给 Terminal 进程导致静默拒绝，开发调试也必须使用稳定开发证书签名并用 `open Foo.app` 启动（[corti `LESSONS.md`](https://raw.githubusercontent.com/vasovagal/corti/main/design/LESSONS.md)）。
  4. **CLI 裸二进制、终端归因与 Electron/Tauri Sidecar 架构启示**：
     - 命令行工具（如 `hark` / `audiotee`）在终端内运行时，TCC 归因给宿主终端（Terminal / iTerm2 / Ghostty / kitty）。[umputun/agterm #431（2026-08，实测于 macOS 26.5.2）](https://github.com/umputun/agterm/issues/431) 查明了**终端内永不弹窗的根因**：主流终端 App 的 `Info.plist` 均未声明 `NSAudioCaptureUsageDescription`，导致 `tccd` 静默拒绝弹窗且不写入设置列表，只能引导用户手工在 `System Audio Recording Only` 下点 `+` 并**完全退出重启终端**。
     - **对 Electron / Tauri 跨平台桌面 App 的利好**：只要宿主 `.app` 包的 `Info.plist` 声明了 `NSAudioCaptureUsageDescription` 并用 Developer ID 签名，主进程拉起的 Swift/Rust 子进程（Sidecar，如 [OpenWhispr 方案，见 Hush #585](https://github.com/khawkins98/Hush/issues/585) 或 AudioTee）会自动将 TCC 归因给外层 `.app` 并顺利弹出原生“仅系统音频录制”确认框！
     - 若作为 `launchd` 后台服务运行裸二进制，则归因给二进制自身路径，但 **macOS 26.1 存在已知 Bug（[Apple Forums #807898](https://developer.apple.com/forums/thread/807898)）**：非 `.app` 捆绑包的裸可执行文件授权后不会显示在“屏幕与系统音频录制”列表里，用户无法在 UI 中撤销，且 `brew upgrade` 改变 Cellar 路径就会丢权限（[Hark `permissions.md`](https://github.com/PhantomYdn/hark/blob/main/docs/permissions.md)）。因此**面向终端用户必须打包为标准 `.app` Bundle**。
  5. **菜单栏紫色圆点（Purple Dot）**：只要任何 Process Tap 处于活跃状态，macOS 菜单栏就会持续显示紫色的系统录音隐私指示灯（[Stat Space](https://statspace.app/blog/per-app-volume-macos-core-audio-process-taps)）。因此**切忌常驻挂起空闲 Tap**，只在检测到会议开始或用户点击录制时才创建 Tap，空闲时零 Tap 零紫点。
  - *开发重置命令*：`tccutil reset SystemAudioCaptureRequests <bundle_id>`（或重置录屏 `tccutil reset ScreenCapture <bundle_id>`；切记不要漏写 bundle ID，否则清空整机所有 App 授权）。

---

### 2.2 macOS 15 Sequoia & macOS 26 Tahoe 周期性重弹窗演变

| 阶段 / 系统版本 | 权限重弹行为实况 | 开发者/用户应对边界 |
|---|---|---|
| **macOS 15.0 Sequoia 早期 Beta（2024 夏）** | 针对绕过系统选择器的屏幕/音频捕获，**每周重弹一次**且**每次重启电脑都重弹**，引发社区强烈抗议。 | 无用户开关。 |
| **macOS 15.0 Beta 6 & 正式版（2024-08/09）** | 取消重启重弹，改为**约每月一次**（弹窗文案：`"[App] is requesting to bypass the system private window picker and directly access your screen and audio"`，按钮为 **`Allow For One Month`** / `Open System Settings`，见 [9to5Mac 2024-08-14](https://9to5mac.com/2024/08/14/macos-sequoia-screen-recording-prompt-monthly/)、[TidBITS 2024-09-23](https://tidbits.com/2024/09/23/how-to-avoid-sequoias-repetitive-screen-recording-permissions-prompts/)）。虽然 Apple 宣称主要针对弃用 API（`CGDisplayStream`），但大量实测证实 **ScreenCaptureKit 应用若不走 `SCContentSharingPicker` 同样每月被弹**。 | 仅两类官方豁免：① 企业 MDM 托管机可通过 `forceBypassScreenCaptureAlert`（15.1+）抑制；② VNC/远程控制类 App 可向 Apple 申请受管权限 `com.apple.developer.persistent-content-capture`（普通录音 App 基本无法获批）。 |
| **macOS 15.1（2024-10）** | Release Notes 放松策略：“如果用户经常使用已确认风险的应用，将看到更少的弹窗”（[9to5Mac / TidBITS](https://tidbits.com/2024/09/23/how-to-avoid-sequoias-repetitive-screen-recording-permissions-prompts/)）。 | 对高频使用的会议录音工具体验有所缓解，但仍无永久关闭开关。 |
| **macOS 26 Tahoe（2025–2026）** | **延续每月级周期性重弹机制**，无用户端永久关闭开关；弹窗按钮文案从 `"Allow For One Month"` 改为朴素的 **`"Allow"`** + `"Open System Settings"`（容易让用户误以为是一次性授权，但底层周期机制未变；见 [Qureco 2026](https://qureco.qurio-inc.com/en/blog/macos26-screen-recording-permission)、[macOSTahoe 2026-08-15 实测于 26.5.2](https://macos-tahoe.com/blog/mac-screen-recording-full-disk-access-permission-keeps-asking-fix-2026/)）。 | **关键差异与未完全验证点**：<br>1. **是否需要重启 App**：ScreenCaptureKit（`Screen Recording`）首次在系统设置勾选后**必须完全退出（`Cmd+Q`）并重启 App** 才能生效；而 CoreAudio Process Tap（`System Audio Recording Only`）若通过首次运行弹出的系统原生对话框点 Allow，**当次即可开始吐出非零音频**（仅在被拒绝后手动去系统设置补勾、或 CLI 场景下需要重启）。<br>2. **关于 `kTCCServiceAudioCapture` 是否触发每月重弹**：Apple 官方 Tahoe 文档未公开说明周期细节；多位实测作者（[Tapelark](https://victorantos.com/posts/macos-process-taps-tapelark/)、[Vanto Sound](https://vantosound.com/notes/system-audio-without-a-driver/)、[CoreAudioTapKit](https://github.com/CJStanfield/CoreAudioTapKit)）称 Process Tap 是“一次授权（prompted once）”，避免 SCK 的月度弹窗，但 [macOSTahoe (2026-08)](https://macos-tahoe.com/blog/mac-screen-recording-full-disk-access-permission-keeps-asking-fix-2026/) 指出“periodic re-prompt applies to screen and system audio capture”且未能在 macOS 26 上从 Apple 官方确认纯音频项的具体周期。**工程上应默认：Process Tap 在弹窗频次与心理门槛上显著优于 SCK，但仍需做好“某次启动后突然变静音 → 提示用户重新确认”的兜底 UX。** |

---

### 2.3 App Sandbox、Mac App Store 限制 vs Developer ID 公证分发

社区对“CoreAudio Process Tap 能否在 App Sandbox 下运行”一度存在分歧，现结合 **2026 年最新受控实测**给出完整对照：

| 实测方 / 项目 | 结论 | 具体配置与现象 |
|---|---|---|
| **[Vanto Sound Tuner（2026-11-01 同 commit A/B 实测，macOS 26.5 SDK）](https://vantosound.com/notes/not-on-the-mac-app-store/)** | **沙盒下失败（不可上 MAS）** | 同一份源码、同一证书、同一天编译两个包，仅切换 `com.apple.security.app-sandbox`：`false` 时正常采集，`true` 时调用直接返回错误且**系统日志里没有任何沙盒拒绝记录**。 |
| **[CoreAudioTapKit（2026-07）](https://github.com/CJStanfield/CoreAudioTapKit)** & **[Cachalot](https://cachalot.app/en/blog/record-system-audio-macos)** | **沙盒不可用（不可上 MAS）** | README 明确写明：“*The host app must not be sandboxed. Process taps are unavailable to sandboxed apps, which is also why apps built on this cannot ship on the Mac App Store.*” |
| **[Soundpane `DECISIONS.md`](https://raw.githubusercontent.com/laszlo-farkas/soundpane/main/DECISIONS.md)** & **[DGR Labs（2026-04）](https://dgrlabs.co/blog/2026-04-25-capturing-system-audio-on-macos-in-2026.html)** | **默认关闭沙盒** | DGR Labs 实测认为沙盒下 CATap 行为脆弱；Soundpane 默认版彻底关闭沙盒（仅开 Hardened Runtime），另保留一个加了 `com.apple.security.device.audio-input` 的实验性沙盒 scheme，但指出“即便能跑，Mac App Store App Review 是否放行跨进程系统音频采集仍是独立风险”。 |
| **[Darko Tasevski（2025/macOS 26）](https://darkotasevski.dev/writing/capturing-macos-system-audio-with-a-core-audio-process-tap/)** & **`EqualizerForMac`** | **特定配置下曾跑通** | Darko 的全局只读探针在沙盒下无额外 entitlement 跑通；`EqualizerForMac` 加上 `com.apple.security.device.audio-input` 后在沙盒中看到了回调。但两者均未经过 Mac App Store 上架审核验证。 |

- **工程定论**：**千万不要把基于 Process Tap 的桌面会议录音产品赌在 Mac App Store 上**。生产发行唯一稳妥路径是：**官网直发 `.dmg` / `.pkg`（非沙盒 + Developer ID Application 签名 + Hardened Runtime + Apple Notarization 公证 + Staple 装订票据）**。
- **公证避坑细节**：[Vanto Sound（2026-11-02）](https://vantosound.com/notes/not-on-the-mac-app-store/) 实测踩坑：Xcode 默认会给构建注入调试权限 `com.apple.security.get-task-allow`，带该键提交公证必然被 Apple 拒收；构建 Release 时务必传入 `CODE_SIGN_INJECT_BASE_ENTITLEMENTS=NO`，并在提交前本地用 `codesign -d --entitlements -` 校验。

---

## 3. 戴蓝牙耳机（AirPods）场景的工程深坑与双轨同步架构

在默认佩戴 AirPods / 蓝牙耳机开会的前提下，音频链路的核心矛盾来自蓝牙 Classic 协议的**双模式切换**：
- **纯听音频时**：走 **A2DP**（高音质立体声，44.1 kHz 或 48 kHz，单向下行）；
- **会议软件打开耳机麦克风时**：强制切至 **HFP / SCO**（双向语音，输出与输入通常骤降至 **16 kHz mSBC 或 24 kHz**；在 macOS 15+/26+ Apple Silicon + H2 AirPods 上若无蓝牙键鼠等 HID 设备干扰，苹果私有 Stereo HFP `tsco` 可维持 48 kHz，否则仍掉回 24 kHz/16 kHz）。

### 3.1 五大蓝牙/会议核心工程坑点（均有一手实测证据）

#### 坑点 1：VPIO（`VoiceProcessingIO`）同进程杀 Tap + 跨进程毁掉会议软件麦克风
- **同进程冲突（[MacParakeet 2026-04-11 调研 & 05-14 修订](https://raw.githubusercontent.com/moona3k/macparakeet/main/docs/research/vpio-process-tap-conflict.md)、[echo99](https://www.echo99.app/core-audio-process-taps)、[OpenOats PR #103 (2026-03)](https://github.com/yazinsai/OpenOats/pull/103)）**：
  - `AVAudioInputNode.setVoiceProcessingEnabled(true)` 不是纯滤镜，而是会在 HAL 中偷偷创建进程级隐藏聚合设备 `VPAUAggregateAudioDevice` 和 `CADefaultDeviceAggregate-<PID>-<N>`；
  - 只要同进程任何地方启用了 VPIO，CoreAudio Process Tap 就会**静默失效**（产出仅有 557 字节文件头的空 `system.m4a`，无任何 `OSStatus` 错误），且调整启动顺序也无法修复；更糟糕的是，这些残留虚拟设备在 `AVAudioEngine` 销毁后依然留存直至整个进程退出，连带毒死后续录音实例。
- **跨进程灾难（[Biscotti #66，2026-10 实测于 macOS 15 / 26.7 / 27.0.1](https://github.com/scosman/Biscotti/issues/66)）**：
  - 系统日志 `log show` 揪出了罪魁祸首：`auvp`（`AUVPAggregate.cpp:526 AUVP_TapTracker_EnableTap`）在启用 VPIO 时会强行修改**系统里所有音频设备**的 Tap Stream 与流占用，并触发 `CoreAudio HALSystem.cpp:139 Disabling HAL Voice Isolation support due to app's use of existing chat flavors`；
  - 直接后果：**Microsoft Teams 和 Chrome WebRTC 中的麦克风音量暴跌、人声发闷空洞甚至彻底静音（对方完全听不见你说话）**！
- **单向输入 VPIO 的“0 dB 回声消除”假象（[screenpipe #3938，2026-06](https://github.com/screenpipe/screenpipe/issues/3938)）**：
  - 就算强行用 `cpal` / AUHAL 单独开输入向 VPIO，实测 ERLE（回声消除增益）也是 **~0 dB**！因为 Apple VPIO 的 AEC 只能抵消**通过它自身输出端（Output Element）播放出去的参考信号**，而 macOS 绝不会自动把系统混音喂给它。Screenpipe 最终在 PR #4554 中放弃了依赖 VPIO，改用引擎内 **WebRTC AEC3（Sonora）软件回声消除**。
- **铁律**：**会议录音 App 严禁默认开启 VPIO！**

#### 坑点 2：A2DP→HFP 切流与“按一下音量键”导致 Process Tap 静默死亡
- **实测证据（[scosman/Biscotti #88，2026-09 至 2026-11](https://github.com/scosman/Biscotti/issues/88)，实测于 macOS 26.7.3 & 27.0，MacBook Pro + AirPods；同现于 `pasrom/meeting-transcriber#693`、`moona3k/macparakeet#481`）**：
  1. **场景 A（入会切 HFP）**：入会前开始录音，15 秒后进会触发 AirPods 从 A2DP 切 HFP；切换瞬间输出端仍报 48 kHz 而输入端已切 24 kHz，Tap 锚定在过期格式上彻底卡死，45 分钟会议的 `system.aac` 只录到 15 秒静音，全程零报错；**且由于默认输出设备 UID 未变，`kAudioHardwarePropertyDefaultOutputDevice` 监听器根本不触发！**
  2. **场景 B（通话中按键盘音量键，2026-11-13 实测）**：AirPods 已在 HFP 通话 13 分钟，用户按了一下音量加键，`loginwindow` 触发蓝牙音量更新，日志出现：
     ```text
     coreaudiod [BTAudio] HFP uplink jitter starving 2880
     Biscotti [AMCP] HALC_ProxyIOContext::IOWorkLoop: skipping cycle due to overload
     coreaudiod HALS_OverloadMessage: Overload possibly due to safety violation.
     ```
     此时**既无设备切换、也无采样率变化**，但 `system.aac` 从第 13 分钟起彻底静音直到会议结束（丢失 35 分钟），且容器时长头彻底错乱（`ffprobe` 误报 25,665 秒，实际解码 2,940 秒）。
- **唯一可靠的自愈方案（三层联动）**：
  1. 除 `DefaultOutputDevice` / `DefaultInputDevice` 外，同时监听当前输出设备的 **`kAudioDevicePropertyNominalSampleRate`**、流格式与 `kAudioDevicePropertyDeviceIsAlive`；
  2. **部署 Buffer Flow Stall Watchdog（缓冲停滞看门狗）**：持续监测 IOProc 回调心跳与非零能量——只要在录制中超过 **2–5 秒无新回调**，或**麦克风轨持续活跃而系统轨连续数秒全 0 / 停滞**，立刻在独立串行控制队列上触发完整重建（`teardown → settle 延迟 → 重建 Tap 与 Aggregate`），并在编码/落盘层支持动态格式衔接（见 Biscotti PR #109 / #123、[Overheard](https://getoverheard.dev/blog/system-audio-without-a-virtual-driver/)）；
  3. **重连必须做防抖（Debounce）**：[Overheard](https://getoverheard.dev/blog/system-audio-without-a-virtual-driver/) 实测指出，蓝牙切 HFP 瞬间默认输出会在耳机与内置扬声器之间来回弹跳，若收到通知立刻重建，会触发“每秒重建几十次 → 反复重置蓝牙 → 把正常通话直接打断”的死循环。正确做法是 **1.5 秒防抖（debounce）**，并在执行前核对目标输出 UID 是否真的变了且音频是否确实断流。

#### 坑点 3：采样率虚报导致录音“花栗鼠式”2× 加速
- **三重独立实证**：
  - [Overheard](https://getoverheard.dev/blog/system-audio-without-a-virtual-driver/)：AirPods 进入通话切至 24 kHz 时，`kAudioTapPropertyFormat` 仍谎报 48 kHz，导致录音 2× 加速；
  - [echo99](https://www.echo99.app/core-audio-process-taps)：蓝牙开麦后 Tap 格式冻结在创建时的值，录音播放速度变成 **1.84×**；且在 macOS 26.6.2 Apple Silicon 上，甚至出现重建后的 Tap 无论硬件跑什么采样率都统一标为 48 kHz 的 bug；
  - [Darko Tasevski](https://darkotasevski.dev/writing/capturing-macos-system-audio-with-a-core-audio-process-tap/)：蓝牙 A2DP 耳机实际跑 44.1 kHz 而 Tap 报 48 kHz，导致音频缩短约 8%、加速约 9%。
- **解法**：
  - 永远不要盲信 `kAudioTapPropertyFormat` 的 `mSampleRate`；优先读取 **Aggregate 设备的 `kAudioDevicePropertyNominalSampleRate`**（[Overheard](https://getoverheard.dev/blog/system-audio-without-a-virtual-driver/)、[Darko Tasevski](https://darkotasevski.dev/writing/capturing-macos-system-audio-with-a-core-audio-process-tap/)）；
  - 最高保险级别（[echo99](https://www.echo99.app/core-audio-process-taps)）：在持续录制中用 `inInputTime.mSampleTime` 增量除以真实主机时间（`mHostTime`）反推**实测交付采样率**，发现偏离标称率时自动重标并用 `AVAudioConverter` 统一重采样为固定落盘格式（如 16 kHz / 48 kHz）。

#### 坑点 4：双工耳机输入流偏移与意外触发 HFP 降质
- 当把真实双工输出设备（如 AirPods 或 USB 耳机/声卡）作为 `MainSubDevice` 放进 Aggregate Device 时，Aggregate 的输入 `AudioBufferList` 会**先排列该硬件自己的麦克风输入流（buffer 0），再排列 Process Tap 的流（末尾）**（[Stat Space](https://statspace.app/blog/per-app-volume-macos-core-audio-process-taps)、[CoreAudioTapKit](https://github.com/CJStanfield/CoreAudioTapKit)、[Soundpane](https://raw.githubusercontent.com/laszlo-farkas/soundpane/main/DECISIONS.md)）。
- 如果不显式通过 **`kAudioDevicePropertyIOProcStreamUsage`** 禁用前置硬件输入流、只启用末尾的 Tap 流：
  1. 会意外激活耳机麦克风，强行把正在听歌/纯收听的 AirPods 踢进低音质 HFP 模式；
  2. 甚至错把麦克风数据当成系统音频读走！
- *补充技巧（[Thunder Kitty](https://www.thunderkitty.app/learn/2000-buffers-of-nothing/)）*：若你的录音模式是“打开自己麦克风 + 开系统 Tap”且使用 AirPods，**应先启动麦克风采集引擎（触发 HFP 协商稳定后），再创建并启动系统 Tap 的 Aggregate Device**；反之如果 Tap 先启动，AirPods 锁在 A2DP 会导致后续麦通道静默失败。另据 [screenpipe #4638](https://github.com/screenpipe/screenpipe/issues/4638)，若用户把 macOS 默认输出留在扬声器、而在 Zoom 内部单独选了 AirPods，锚定默认输出设备的 Tap 会录到全静音——采用 **Per-Process Tap（按会议进程）** 或监听非默认活跃设备可根治。

#### 坑点 5：开麦采集导致 `kAudioDevicePropertyDeviceIsRunningSomewhere` 锁死（影响会议结束自动检测）
- [corti `LESSONS.md`（2026-05-30，macOS 26.4.1）](https://raw.githubusercontent.com/vasovagal/corti/main/design/LESSONS.md) 踩出的关键产品级陷阱：
  - 很多会议检测逻辑通过监听硬件麦克风的 `kAudioDevicePropertyDeviceIsRunningSomewhere` 判断“会议开始/结束”；
  - 一旦你的录音软件自己打开了麦克风（或用麦克风建了 Aggregate），该属性就会一直保持 `true`，导致**会议结束后永远收不到下降沿（永远不停录）**！
  - **正确做法**：空闲态用事件驱动监听硬件或进程列表，进入录制态后改为每秒轮询 `kAudioHardwarePropertyProcessObjectList` + `kAudioProcessPropertyIsRunningInput`，检查**除自身 PID 与 `com.apple.*` 辅助进程外，是否仍有其他会议进程占用麦克风**（同时注意 [Biscotti #88](https://github.com/scosman/Biscotti/issues/88) 的教训：部分会议软件在用户长时间静音时可能短暂释放麦，结束判定需配合较长宽限期或远端流活跃度联合判断）。

---

### 3.2 本地麦克风（本端）+ Process Tap（远端）双轨同步：两大工程范式对比

会议录音的黄金输出是**物理分离的双轨**（轨 A = 本地麦克风“我”，轨 B = 远端系统/会议音“对方”），下游 ASR 只需对轨 B 做声纹聚类再按时间戳合并即可根治“我和对方重叠发言分不清”的老大难问题（[OneMira](https://dev.to/onemira/dual-track-audio-capture-on-macos-142-without-a-virtual-driver-coreaudio-process-tap-local-p8e)）。

围绕**时钟漂移（Clock Drift）**与**蓝牙热切换鲁棒性**，2026 年生产界分化出两种成熟拓扑：

| 对比维度 | 范式 A：双独立流 + 墙钟静音补齐 + 独立重采样<br>（`Overheard` / `echo99` / `OneMira` / `Narada`） | 范式 B：单聚合设备同钟采集（Mic 为 Clock Master + Tap）<br>（`corti` / `euf/audioteemic`） |
|---|---|---|
| **架构拓扑** | **轨 A**：Raw `AVAudioEngine` / `AVCaptureSession` / `AUHAL` 独立采麦；<br>**轨 B**：Private Aggregate（主设备为输出设备或内置扬声器 + Tap）独立采远端。 | 把**物理麦克风**设为 `MainSubDevice`（Clock Master）和唯一硬件子设备，把 **Process Tap** 放入同一个 Aggregate 的 `TapList`，用**单个 IOProc** 同时吐出 `buffers[0]=麦` + `trailing=Tap`。 |
| **时钟漂移表现** | 两条轨道处于不同硬件时钟（蓝牙侧时钟估算漂移可达 >1%，[CoreAudioTapKit](https://github.com/CJStanfield/CoreAudioTapKit)），长时间录制如果不校正会产生秒级累积偏移。**解法**：记录录制起始单调墙钟，每秒 Watchdog 检查各轨已写帧数与真实经过时间的差值，落后 >0.5 s（含重建间隙）时直接补写静音帧，并各自用 `AVAudioConverter` 独立重采样（[Overheard](https://getoverheard.dev/blog/system-audio-without-a-virtual-driver/)）。 | **零相对时钟漂移**：`audioteemic` 实测 89 秒内 `frame_delta = 0`（仅有 ~25 ms 恒定声学+Tap 固定偏移，不随时间发散，[audiotee #8](https://github.com/makeusabrew/audiotee/issues/8)）；`corti` 实测直接产出严格同步的 3 声道 WAV（ch0=麦，ch1/2=系统音）。 |
| **对蓝牙热切换 / 断连的抗毁能力** | **极强（推荐为会议主架构）**：AirPods 没电断开、用户中途换麦、A2DP→HFP 切流或系统轨重启时，**两轨互不牵连**，单轨重建期间另一轨照录不误，靠墙钟补齐即可无缝对齐。 | **较脆弱**：麦克风一旦热切换/断连（如 AirPods 摘下或没电），作为 Clock Master 的聚合设备整体失效，必须双轨一起重建；且蓝牙耳机作主设备时容易触发 HFP 模式耦合。 |
| **对软件 AEC（外放场景）的友好度** | 需额外维护双流时间对齐/抖动缓冲（`MeetingAudioPairJoiner`），软件 AEC 依赖自适应延迟估计器（如 WebRTC AEC3）。 | **极佳**：恒定帧数与固定 ~25 ms 偏移让离线/在线 NLMS 或 WebRTC AEC3 非常稳定。 |
| **适用建议** | **默认主力方案**（尤其是频繁佩戴/热插拔 AirPods 开会的个人桌面工具）。 | 适用于**固定有线麦/内置麦 + 外放需强软件 AEC** 或追求极致单文件零漂移的极简 CLI 架构。 |

#### 关于 `kAudioSubTapDriftCompensationKey` 的真实工程分歧（必须如实记录）
不同开发者在 2026 年实测中对聚合设备中 `kAudioSubTapDriftCompensationKey`（Tap 漂移补偿开关）给出了**截然相反的实战经验**：
- **支持开启派**：[CoreAudioTapKit（2026-07）](https://github.com/CJStanfield/CoreAudioTapKit)、[auricle](https://www.cleoanka.com/en/notes/core-audio-process-taps/)、[corti（2026-05，macOS 26.4.1）](https://raw.githubusercontent.com/vasovagal/corti/main/design/LESSONS.md)、[Overheard](https://getoverheard.dev/blog/system-audio-without-a-virtual-driver/) 均建议开启 `kAudioSubTapDriftCompensationKey: true`，让 CoreAudio 自动把 Tap 的时钟向硬件主时钟对齐，防止蓝牙实时回放出现明显音高颤抖（pitch warble）。
- **蓝牙关闭/大缓冲派**：[Soundpane `DECISIONS.md`](https://raw.githubusercontent.com/laszlo-farkas/soundpane/main/DECISIONS.md) 明确记录其蓝牙路由实测结论：**“Bluetooth routes use a larger IO buffer (2048 frames on the device and aggregate), slightly slower gain smoothing, no sub-tap drift compensation (it often crackles on AirPods)”**（AirPods 上开启 sub-tap 漂移补偿经常产生爆音杂音）。
- **字典格式陷阱派**：[euf/audioteemic（`audiotee #8`）](https://github.com/makeusabrew/audiotee/issues/8) 在“Mic 作主设备 + Tap”单聚合拓扑下实测发现，用字典形式传 `kAudioSubTapDriftCompensationKey` 会导致 Tap 流静默不出现，改用纯 UID 字符串数组反而稳定吐流。
- **工程建议**：若走“**只录不实时回放**”的会议记录路径（不涉及把 Tap 再回放进蓝牙耳机），采样率微漂移不会引发实时听觉变调；建议在 AirPods/蓝牙输出设备上**实机对比开启/关闭 `kAudioSubTapDriftCompensationKey` 及 1024 vs 2048 帧缓冲是否出现爆音**，并以墙钟静音补齐作为最终同步底线。

---

### 3.3 戴耳机 vs 外放场景的回声消除（AEC）与防串音策略

1. **戴耳机（AirPods / 头戴 / 有线耳麦）——你的默认前提**：
   - 如 [Recall.ai](https://www.recall.ai/blog/how-to-get-access-to-system-audio) 与 [corti `LESSONS.md`](https://raw.githubusercontent.com/vasovagal/corti/main/design/LESSONS.md) 所确认：**佩戴耳机时物理上不存在“扬声器 → 空气 → 麦克风”的声学回声路径**，麦轨天然只包含你自己的声音，Tap 轨天然只包含远端声音。
   - **最佳实践**：**直接 Raw 裸采麦克风，完全关闭一切 AEC（尤其是严禁启用 Apple VPIO）**。唯一需要注意的音频前处理是电平归一化：Mac 裸采麦克风人声通常在 `-34 dBFS` 左右，而远端会议音频已归一化至 `-17 dBFS` 左右，落盘或送 ASR 前可做软限幅增益提升（如 [Overheard](https://getoverheard.dev/blog/system-audio-without-a-virtual-driver/) 提至 `-18 dBFS` + `tanh` 软削波）。
   - *避坑细节*：若使用外置多通道 USB 声卡（如 Audient iD24），切勿硬编码只取 channel 0，因为用户麦克风可能插在 Input 2 上导致 channel 0 全静音（[Biscotti #66](https://github.com/scosman/Biscotti/issues/66)），应允许选通道或自动检测有信号的通道。
2. **偶发外放（MacBook 内置扬声器）兜底方案**：
   - 千万不要为了兼容外放去开 VPIO！检测当前输出设备是否为内置扬声器（通过 `kAudioDevicePropertyTransportType == kAudioDeviceTransportTypeBuiltIn`）：
     - **轻量化方案（推荐）**：转录层/VAD 层双轨能量抑制（当同一时间窗口内系统轨 RMS 明显主导麦轨，或文本相似度/词覆盖率 ≥ 60% 且时间差 ≤ 6 秒时，直接丢弃麦轨重复句，参考 [MacParakeet](https://raw.githubusercontent.com/moona3k/macparakeet/main/docs/research/vpio-process-tap-conflict.md) 与 [screenpipe #3938](https://github.com/screenpipe/screenpipe/issues/3938)）；
     - **信号级方案**：在自己进程内集成 **WebRTC AEC3**（如 `webrtc-audio-processing` / Sonora AEC3，见 [screenpipe PR #4554](https://github.com/screenpipe/screenpipe/issues/3938)），用已采到的 Process Tap 远端轨作为 `process_reverse_stream` 参考输入，完全不触碰 macOS HAL 层的 VPIO。

---

## 4. 关键一手来源清单

- **Apple 官方文档**：
  - [Capturing system audio with Core Audio taps](https://developer.apple.com/documentation/coreaudio/capturing-system-audio-with-core-audio-taps)（API 可用性 macOS 14.2+，示例工程标注 macOS 26.0+）
  - [kAudioHardwarePropertyProcessObjectList](https://developer.apple.com/documentation/coreaudio/kaudiohardwarepropertyprocessobjectlist) & [NSAudioCaptureUsageDescription](https://developer.apple.com/documentation/bundleresources/information-property-list/nsaudiocaptureusagedescription)
  - [AudioDriverKit Overview](https://developer.apple.com/documentation/audiodriverkit.md) & [Creating an audio device driver](https://developer.apple.com/documentation/audiodriverkit/creating-an-audio-device-driver.md)（明文规定虚拟设备应使用 `AudioServerPlugIn` 而非 `AudioDriverKit`）
- **CoreAudio Process Tap 生产实战与避坑（2025–2026）**：
  - [Darko Tasevski — Capturing macOS system audio with a Core Audio process tap (2025/macOS 26)](https://darkotasevski.dev/writing/capturing-macos-system-audio-with-a-core-audio-process-tap/)
  - [DGR Labs — Capturing System Audio on macOS in 2026 (2026-04-25)](https://dgrlabs.co/blog/2026-04-25-capturing-system-audio-on-macos-in-2026.html)
  - [Thunder Kitty — 2,000 Buffers of Nothing](https://www.thunderkitty.app/learn/2000-buffers-of-nothing/)
  - [Stat Space — Per-app volume on macOS without an audio driver (2026-11-10)](https://statspace.app/blog/per-app-volume-macos-core-audio-process-taps)
  - [Tapelark — Recording one app's audio on macOS without a virtual driver (2026-10)](https://victorantos.com/posts/macos-process-taps-tapelark/)
  - [auricle — Per-app audio on macOS with Core Audio process taps](https://www.cleoanka.com/en/notes/core-audio-process-taps/)
  - [echo99 — Core Audio taps: capture macOS system audio in Swift](https://www.echo99.app/core-audio-process-taps)
  - [Overheard — Recording system audio on macOS without a virtual driver](https://getoverheard.dev/blog/system-audio-without-a-virtual-driver/)
  - [Soundpane `DECISIONS.md`](https://raw.githubusercontent.com/laszlo-farkas/soundpane/main/DECISIONS.md) & [Vanto Sound — Why this app is not on the Mac App Store (2026-11-02)](https://vantosound.com/notes/not-on-the-mac-app-store/)
  - [insidegui/AudioCap](https://github.com/insidegui/AudioCap) & [CJStanfield/CoreAudioTapKit (2026-07)](https://github.com/CJStanfield/CoreAudioTapKit)
- **蓝牙、VPIO 冲突与双轨同步一手 Issue / 架构复盘**：
  - [scosman/Biscotti #88 — System audio tap dies silently when AirPods switch A2DP -> HFP mid-recording (2026-09~11)](https://github.com/scosman/Biscotti/issues/88)
  - [scosman/Biscotti #66 — VoiceProcessingIO (VPIO) disrupts other apps volume during recording (2026-10)](https://github.com/scosman/Biscotti/issues/66)
  - [moona3k/macparakeet — VPIO vs Core Audio Process Taps Architecture Research & Decision (2026-04/05)](https://raw.githubusercontent.com/moona3k/macparakeet/main/docs/research/vpio-process-tap-conflict.md)
  - [screenpipe #3938 — macOS mic echo cancellation (VoiceProcessingIO) cancels 0 dB & WebRTC AEC3 PR #4554 (2026-06)](https://github.com/screenpipe/screenpipe/issues/3938)
  - [vasovagal/corti `design/LESSONS.md` (2026-05-30, macOS 26.4.1)](https://raw.githubusercontent.com/vasovagal/corti/main/design/LESSONS.md) & [makeusabrew/audiotee #8 (`euf/audioteemic`)](https://github.com/makeusabrew/audiotee/issues/8)
  - [OneMira — Dual-Track Audio Capture on macOS 14.2+ Without a Virtual Driver](https://dev.to/onemira/dual-track-audio-capture-on-macos-142-without-a-virtual-driver-coreaudio-process-tap-local-p8e)
- **ScreenCaptureKit、TCC 权限与虚拟驱动演进**：
  - [ZoomCap — ScreenCaptureKit Audio Guide (2026-09-29)](https://zoomcap.live/blog/screencapturekit-audio)
  - [Narada — macOS Tahoe system audio recording: what changed (2026-08)](https://www.getnarada.app/guides/macos-tahoe-system-audio-recording)
  - [macOSTahoe — Mac Keeps Asking for Screen Recording Permission (2026-08-15, macOS 26.5.2)](https://macos-tahoe.com/blog/mac-screen-recording-full-disk-access-permission-keeps-asking-fix-2026/)
  - [Qureco — macOS 26 Keeps Asking for Screen Recording Permission (2026)](https://qureco.qurio-inc.com/en/blog/macos26-screen-recording-permission)
  - [9to5Mac (2024-08-14)](https://9to5mac.com/2024/08/14/macos-sequoia-screen-recording-prompt-monthly/) & [TidBITS (2024-09-23)](https://tidbits.com/2024/09/23/how-to-avoid-sequoias-repetitive-screen-recording-permissions-prompts/)
  - [PhantomYdn/hark `docs/permissions.md`](https://github.com/PhantomYdn/hark/blob/main/docs/permissions.md)
  - [Rogue Amoeba — The Developers Who Came in From the Cold (2024-12-13)](https://weblog.rogueamoeba.com/2024/12/13/the-developers-who-came-in-from-the-cold/) & [BlackHole Multi-Output Device Wiki](https://github.com/ExistentialAudio/BlackHole/wiki/Multi-Output-Device)
  - [Recall.ai — How to get access to system audio on macOS](https://www.recall.ai/blog/how-to-get-access-to-system-audio)

---

## 5. 遗留问题与待实机验证项

1. **`kTCCServiceAudioCapture`（纯系统音频权限）在 macOS 26 Tahoe / 27 上是否触发周期性月度重弹**：Apple 官方文档未明确说明纯音频权限是否豁免于 Sequoia 引入的月度重确认；社区博客说法不一（部分开发者称仅提示一次，部分综合文章称涵盖屏幕与系统音频），需在本机 macOS 26/27 实测跨月（或系统时间前拨 35 天）确认。
2. **`kAudioSubTapDriftCompensationKey` 在 AirPods HFP 模式下的爆音分歧**：`Soundpane` 报告 AirPods 开漂移补偿易爆音（建议关闭 + 2048 帧大缓冲），而 `CoreAudioTapKit` / `Overheard` 建议开启。建议在真实腾讯会议 / 飞书 + AirPods 环境下做 A/B 录制对比。
3. **国内主流会议软件（腾讯会议、飞书/Lark、钉钉）的 macOS 多进程音频归因验证**：海外博客已验证 Chrome、Safari (`WebKit.GPU`)、Zoom、Teams、Slack 的 helper 归因规律，但腾讯会议（`com.tencent.meeting`）与飞书/钉钉在 macOS 上的实际发声子进程 PID/Bundle ID（是否走独立音频 helper 或 Chromium Utility 进程）需实机跑 `kAudioHardwarePropertyProcessObjectList` 探测确认（建议由 Wave 1 会议定向检测专题进一步补充）。
4. **“将 Aggregate 锚定在 Built-in Speakers 而非 Default Output”方案的边界**：[Thunder Kitty](https://www.thunderkitty.app/learn/2000-buffers-of-nothing/) 建议将全局 Tap 的 Aggregate 固定挂在 Built-in Speakers 以免疫蓝牙设备切换，但 [screenpipe #4638](https://github.com/screenpipe/screenpipe/issues/4638) 报告在 Zoom 独立路由至 AirPods 时挂在默认内置扬声器会导致静音；需实机验证**纯 Per-Process Tap（指定会议进程 ID 列表）+ Built-in Speakers 时钟宿主**组合能否同时兼顾“不漏录 AirPods 专属路由”与“免疫 AirPods HFP 切换断流”。
