# 电脑端内录技术方案全景与会议软件定向内录（App/进程级精准采集）深度调研报告

> **调研日期**：2026-12-10  
> **目标场景**：个人全场景会议录音与 AI 纪要工具（默认佩戴 AirPods / 蓝牙耳机 / 有线耳机开会；同时采集“本端麦克风”与“远端会议声音”做物理双轨；覆盖国内腾讯会议/飞书/钉钉及海外 Zoom/Teams/Slack/浏览器会议）  
> **证据基准**：所有结论均基于 Apple/Microsoft 官方文档、GitHub 一手源码与 Issue、Chromium/OBS 问题追踪、2025–2026 年实机开发复盘，并已完成独立交叉核查（详见同目录 [`verify.md`](./verify.md)）。

---

## 一、核心结论（先看这里）

如果你正在做一款**戴耳机也能稳、免装虚拟声卡、支持国内+海外会议软件**的电脑端录音工具，以下六条结论可以直接指导架构拍板：

1. **行业实战共识：不要一开始死磕“白名单只录单个会议进程”，首选“全局系统内录（可选黑名单排除音乐/自身）+ 独立本地麦克风”物理双轨**。
   - 拆解 **Granola、Hyprnote（现已更名 Anarlog）、Meetily、Cluely、Quill** 等主流无机器人（Botless）桌面产品可以发现：几乎所有成熟产品在默认模式下都采用**全局系统单声道回环 + 独立麦克风**。原因是真实世界里会议软件普遍多进程（Helper/XPC/短命 Audio Service）、浏览器全标签页共享同一个音频进程、且 Windows 还有进程级吞流的系统 Bug；除非你有强需求必须边开会边外放 B站/听歌，否则“全局采集 + 黑名单排除干扰 App”比“白名单死追会议子进程”稳得多。
2. **macOS 最优路线极其清晰：CoreAudio Process Tap（macOS 14.4+）+ 独立裸采麦克风（Raw AUHAL / `AVAudioEngine`）**。
   - **彻底放弃 ScreenCaptureKit（SCK）与虚拟声卡（BlackHole / DriverKit）**：SCK 没有纯音频流（挂 2×2@1fps 假视频也会触发 `displayShared` 屏蔽全机通知横幅），还强制申请敏感的“屏幕录制”权限且面临 macOS 15/26 月度重弹与首次授权重启；虚拟声卡需要管理员安装、搞坏键盘音量键，连行业标杆 Rogue Amoeba 都已于 2024 年底彻底告别内核/安全降级插件转向原生接口。
   - **硬前提**：发行必须走 **官网直发（非沙盒 + Developer ID 签名 + 公证）**，不要押注 Mac App Store；进程内**严禁开启 Apple VPIO（`VoiceProcessingIO`）**，否则静默杀掉 Tap 还会毁掉 Teams/Chrome 里的麦克风。
3. **Windows 不能单押一个 API，必须做「WASAPI Process Loopback 为主 + 设备级 Loopback 自动降级」的混合闭环**。
   - Windows 内录体验远好于 macOS：**免驱、免管理员、零系统弹窗**。原生 **WASAPI Process Loopback**（实测 Win10 Build `19041+` 即生效，建议基线 Win10 22H2 / Win11）能跨物理声卡抓进程树，完美躲过传统设备级 Loopback 在部分蓝牙驱动 HFP 通话下静默吐 0 字节的坑。
   - **但 2026 年下半年三方实锤了一个 OS 级大雷**：Windows Process Loopback（无论包含还是排除模式）会**静默丢弃所有标记为 `AudioCategory_Communications` 的音频流**，直接输出纯数字静音（`-∞ dBFS`），导致 **Microsoft Teams 桌面端（`ms-teams.exe`）通话人声全丢**（铃声却能录到）。因此 Windows 必须配兼容名单 + 静音降级通道，退回设备级 Loopback。
4. **浏览器网页会议（Meet / Teams Web / 飞书网页版）无法在 OS 音频层隔离单个标签页**。
   - Chrome/Edge 把所有标签页声音先汇总进单例 Audio Service 子进程，Safari 全归到同一个 `com.apple.WebKit.GPU`。`chrome.tabCapture` 扩展虽能隔离单 Tab，但强制用户每次手动点扩展图标激活（无法无感自启）且默认静音原网页。务实解法是接受浏览器级内录（或引导开独立 `--user-data-dir` 窗口），外加只读网页 DOM 元数据扩展（不碰音频，只拿真实发言人名字和静音状态）。
5. **会议平台官方 SDK / API 与商业桌面 SDK 均不适合“个人无感全场景自用”**。
   - Zoom Raw Data 强制加会且向全体弹录制提示；腾讯会议 REST API 商业版 6 席起 ¥8,340/年，飞书/钉钉均绑死企业管理员与主持人云录制；Recall.ai Desktop SDK 按时长计费（$0.50/小时起）、不支持离线、macOS 仅限 Apple Silicon 且**完全不原生支持腾讯会议、飞书、钉钉**。
6. **跨平台技术栈推荐**：
   - **仅做 macOS 个人极简客户端**：**Swift 原生**（参考 `AudioCap` / `AudioTee`，内存 30–60 MB）最快最稳。
   - **兼顾 macOS + Windows、低内存且要彻底攻克蓝牙/Teams 坑**：首选 **Tauri 2 + Rust**（macOS 用 **`cidre` MIT**，Windows 用 **`wasapi-rs` v0.28 MIT** 做 Process Loopback + 降级设备级 Loopback，麦克风用 `cpal` 2026-06+ 修复版或原生 WASAPI）。
   - **谨慎看待纯 Electron 39+ 内置 `getDisplayMedia`**：虽然 macOS 端已默认切到 CoreAudio Tap 很省事，但在 Windows 端它受限于 Chromium 音频引擎，无法同时兼顾“排除自身/抗蓝牙吐零”和“录到 Teams 桌面端人声”，Windows 真想稳仍得挂原生 Rust/C++ 模块。

---

## 二、电脑端内录全景技术路线对比

### 2.1 三大路线总览：大白话看懂本质差异

电脑内录本质上只有三种“截胡声音”的位置：**在操作系统音频引擎里按进程截胡**、**在声卡/屏幕层整体截胡**、或者**在会议软件/浏览器插件层向软件要数据**。

| 路线大类 | 代表技术 | 大白话原理 | 能否隔离单个会议 App？ | 权限与安装门槛 | 综合定位 |
|---|---|---|---|---|---|
| **1. 原生进程/应用级内录** | macOS **CoreAudio Process Tap**；Windows **WASAPI Process Loopback** | 直接让系统音频服务把某个（或排除某些）进程送出来的声音单独抄送一份 | **能**（桌面客户端可隔离；浏览器只能到实例级） | **macOS**：仅“仅系统音频录制”窄权限，免驱；<br>**Windows**：免驱、免管理员、零弹窗 | **2026 年桌面端主力首选**（需处理 Windows `Communications` 流例外与多进程归户） |
| **2. 全局系统内录 & 虚拟声卡** | macOS **ScreenCaptureKit** / **BlackHole**；Windows **WASAPI 设备级 Loopback** / **VB-Cable** / **APO** | 在物理声卡出口整体抄一份混音，或插一块假声卡让所有声音绕道经过 | **不能**（SCK 可按 App 过滤，但带录屏副作用；虚拟声卡需每个软件手动改设备） | **SCK**：重度录屏权限+月度重弹+重启；<br>**虚拟声卡/APO**：管理员密码+驱动签名（Win 需 EV/WHQL） | **设备级 Loopback** 作 Windows 降级兜底；**SCK 与虚拟声卡均已淘汰/不推荐** |
| **3. 会议软件专属 / 插件层** | Chrome **`tabCapture`**、Zoom **Raw Data SDK**、腾讯/飞书/钉钉 Open API、**Recall.ai Desktop SDK** | 走浏览器扩展接口、官方开发者 API 或商业自动化采集 SDK | **最细**（甚至能拿单参会者独立音轨和真名） | `tabCapture` 须每次手点；官方 API 要企业版/主持人/弹全员提示；Recall 收费且不支持国产软件 | **不适合个人全场景主力**；仅适合用极轻量只读扩展补充网页发言人元数据 |

---

### 2.2 macOS 三条路线拆解（覆盖 macOS 14.2 → 15 → 26 → 27）

> **先破除一个 2026 年高频谣言**：网上不少教程声称“macOS 26 Tahoe 自带录屏终于能录系统声音”。经 [Narada 对 macOS 26 官方手册核查（2026-08）](https://www.getnarada.app/guides/macos-tahoe-system-audio-recording) 与 [iDownloadBlog（2026-12-08）](https://www.idownloadblog.com/2026/12/08/include-system-audio-in-mac-screen-recording/) 核实，**macOS 26 Tahoe 的 `⌘⇧5` 截屏与 QuickTime 依然只能录麦克风**，真正首次加入系统内录选项的是 **2026 年底的 macOS 27 Golden Gate**（同时新增 `SCRecordingOutputConfiguration.mixesAudioWithMicrophone = false` 分轨直写）。

| 对比维度 | 路线 A：CoreAudio Process Tap (`AudioHardwareCreateProcessTap`) | 路线 B：ScreenCaptureKit (`SCStream` Audio) | 路线 C：虚拟声卡 / HAL 插件 (`BlackHole` / `AudioServerPlugIn` / `AudioDriverKit`) |
|---|---|---|---|
| **最低系统版本** | API 14.2+，**工程基线建议 ≥ 14.4**（对齐独立 TCC 分类） | 13.0+（15.0+ 含麦；27.0+ 支持双轨直写） | macOS 10.10+（Rogue Amoeba ARK 需 14.5+） |
| **工作层级与覆盖面** | **CoreAudio HAL 底层**：连无窗口的 `callservicesd`（iPhone 连续互通电话）和 `avconferenced`（FaceTime）都能录到 | 窗口合成器层（`replayd`）：**完全录不到**无窗口系统通话守护进程（[Thunder Kitty 实测](https://www.thunderkitty.app/learn/2000-buffers-of-nothing/)），也无法在无头后台运行 | `/Library/Audio/Plug-Ins/HAL/` 用户态插件。注意 [Apple `AudioDriverKit` 官方文档](https://developer.apple.com/documentation/audiodriverkit/creating-an-audio-device-driver.md) 明文规定：**`AudioDriverKit` 仅面向物理硬件，虚拟设备必须用 `AudioServerPlugIn`** |
| **权限与隐私副作用** | 仅需 **`System Audio Recording Only`**（`NSAudioCaptureUsageDescription`）；**不触发屏幕共享、不静默系统通知**，但运行中菜单栏会显示**紫色录音小点** | 强制申请 **`Screen & System Audio Recording`** 权限；无纯音频流，哪怕开 `2×2@1fps` 假视频也会触发 `displayShared` **全局静默全 Mac 通知横幅**并在控制中心显示带桌面缩略图的录屏状态（[Darko Tasevski 实测](https://darkotasevski.dev/writing/capturing-macos-system-audio-with-a-core-audio-process-tap/)） | 仅需普通麦克风权限，但安装需管理员密码并重启 `coreaudiod` |
| **用户配置代价** | **零配置**，不改动默认输出设备 | **零配置**，但首次授权必须 `Cmd+Q` 重启 App，且面临每月重弹确认 | **极高**：BlackHole 必须手动建 Multi-Output Device，导致**键盘物理音量键失效**、换耳机就要重配、中转崩溃即整机静音（[BlackHole Wiki](https://github.com/ExistentialAudio/BlackHole/wiki/Multi-Output-Device)） |
| **行业风向** | **绝对主流**（AudioCap、AudioTee、Granola、Anarlog、Meetily、Rogue Amoeba Audio Hijack 新后端均采用） | 仅适合**同时要录屏**的产品（OBS、ZoomCap） | **已淘汰**：深耕 22 年的 Rogue Amoeba 也已于 2024 年底彻底弃用需降低 Apple Silicon 安全性的 ACE 引擎，纯录音产品转向免驱动的 ARK 后端（[官方复盘](https://weblog.rogueamoeba.com/2024/12/13/the-developers-who-came-in-from-the-cold/)） |

**CoreAudio Process Tap 的四个高频代码陷阱**（每个都曾坑过大量 2026 年开发者）：
1. **`isExclusive` 是“排除方向开关”，不是独占锁**：[DGR Labs（2026-04）](https://dgrlabs.co/blog/2026-04-25-capturing-system-audio-on-macos-in-2026.html) 核查 SDK 头文件 `CATapDescription.h` 确认：`exclusive = true` 意思是“录除了列表外的所有进程”。如果用 `stereoGlobalTapButExcludeProcesses` 创建后又误设 `isExclusive = false`，会反转为“只录自己”，接口全返 `noErr` 却全程吐 0！
2. **`kAudioAggregateDeviceTapAutoStartKey` 务必设为 `false`**：设为 `true` 时只要对方暂时没说话，IOProc 根本不回调，现象与权限被拒一模一样；设为 `false` 才会以恒定节拍持续输出数字静音帧，便于与麦克风严格对齐时间轴（[Darko Tasevski](https://darkotasevski.dev/writing/capturing-macos-system-audio-with-a-core-audio-process-tap/)）。
3. **不要把 Tap 聚合设备硬塞进 `AVAudioEngine`，也别给 IOProc 传 `nil` 队列**：把聚合设备设给 `AVAudioEngine.inputNode` 会静默退回录默认麦克风；在 macOS 26 上给 `AudioDeviceCreateIOProcIDWithBlock` 传 `nil` 队列会静默注册失败（[DGR Labs](https://dgrlabs.co/blog/2026-04-25-capturing-system-audio-on-macos-in-2026.html)）；Swift 6 下闭包必须放在 `nonisolated` 函数并标 `@Sendable`，否则后台线程一回调就在 `_swift_task_checkIsolatedSwift` 闪退（[Tapelark](https://victorantos.com/posts/macos-process-taps-tapelark/)）。
4. **硬实时回调（IOProc）红线与移除监听器 Bug**：48 kHz / 512 帧的回调预算仅 **10.67 ms**，绝不能在回调里写文件、分配内存或拿阻塞 `Mutex` 锁——[echo99](https://www.echo99.app/core-audio-process-taps) 实测磁盘 I/O 超时后 `coreaudiod` 会静默永久把 Tap 替换为全 0 静音。只做无锁环形缓冲（SPSC Ring Buffer）拷贝！另注意 Swift 闭包传给 `AudioObjectRemovePropertyListenerBlock` 无法真正移除监听，需改用 C 函数指针 API `AudioObjectAddPropertyListener` / `Remove`（[Tapelark](https://victorantos.com/posts/macos-process-taps-tapelark/)）。

---

### 2.3 Windows 三条路线拆解（覆盖 Win10 2004+ / Win11 23H2–25H2）

> **先辟谣一个高频误区**：`IAudioSessionManager2` / `IAudioSessionControl2` **绝对不能抓取音频 PCM 流！** 查阅微软 [`IAudioSessionControl2` 文档](https://learn.microsoft.com/en-us/windows/win32/api/audiopolicy/nn-audiopolicy-iaudiosessioncontrol2)，它只是一个“会话探针与音量控制面”——只能告诉你哪个 PID 正在哪块声卡发声、状态是否 Active、音量峰值多少。但它极其关键：**它是给 Process Loopback 找真实发声 PID、以及做会议自动检测的核心眼睛**。

| 对比维度 | 路线 A：WASAPI Process Loopback (`VAD\Process_Loopback`) | 路线 B：WASAPI 设备级 Loopback (`AUDCLNT_STREAMFLAGS_LOOPBACK`) | 路线 C：虚拟声卡（VB-Cable/VAC/SysVAD）& Windows APO |
|---|---|---|---|
| **底层机制** | 在系统音频引擎 `audiodg.exe` 内部开虚拟混音客户端（`AudioSes!CMixerClient`），按进程树包含或排除音频 | 在单个物理渲染端点（`eRender`）出口拷贝软件混音或硬件 Loopback Pin | 内核驱动（`.sys`）或加载在 Session 0 `audiodg.exe` 里的 COM 插件（`.dll`） |
| **最低系统版本** | 微软 SDK 标注 `Build 20348+`（[文档](https://learn.microsoft.com/en-us/windows/win32/api/mmdeviceapi/nf-mmdeviceapi-activateaudiointerfaceasync)甚至笔误写成 `20438`）；但 [OBS Studio 源码](https://raw.githubusercontent.com/obsproject/obs-studio/master/plugins/win-wasapi/plugin-main.cpp)、NAudio 3、OpenWhispr 均实测 **Win10 2004（Build `19041`）+** 即生效。**工程基线建议 Win10 22H2 (19045)+ / Win11** | Win10 `1703+` 原生支持事件驱动 | Win10/11（APO INF 分类在 Win10 与 Win11 21H2+ 不兼容） |
| **跨输出设备能力** | **天然跨全机所有声卡/耳机**（哪怕会议软件没走默认扬声器也能抓到） | **绑死单个输出端点**，必须靠 `IAudioSessionManager2` 追踪会议软件实际占用的声卡 | 仅限用户手动路由进虚拟声卡的软件 |
| **权限与签名门槛** | **免驱动、免管理员、零系统弹窗**，且无需 `OpenProcess` 注入目标进程（极少触发 EDR 告警） | **免驱动、免管理员、零系统弹窗** | **高墙劝退**：Win10 1607+ Secure Boot 下内核驱动与 `audiodg.exe` 加载的生产 APO 均需 **UAC 管理员 + EV 代码签名证书 + 微软 Hardware Dev Center 生产签名（Attestation / WHQL）**（[微软工程师回复](https://github.com/microsoft/Windows-driver-samples/issues/1242)） |
| **最大工程缺陷** | ① **静默吞掉 `AudioCategory_Communications` 流**（Teams 桌面端人声全零，见 3.4 节）；<br>② Win10/Win11 23H2 长录 30–90 分钟有系统级爆音（24H2 修复原 Bug，但 [OBS #13175](https://github.com/obsproject/obs-studio/issues/13175) 报告 Win11 25H2 运行 1–4h 仍有零星复现） | ① **部分蓝牙驱动 HFP 双向通话下静默吐 0 字节**（见 4.1 节）；<br>② 无法区分单应用；<br>③ 无声音时停流不吐包，需开静音渲染保活 | 配置繁琐、驱动崩则整机失声、企业电脑 IT 普遍禁止装驱动——**个人会议工具彻底出局** |

**WASAPI Process Loopback 未文档化的接口残缺清单**（微软示例里甚至有错误注释，踩中必崩，来源：[Microsoft Q&A #1125409](https://learn.microsoft.com/en-us/answers/questions/1125409/loopbackcapture-activateaudiointerfaceasync-with-v)、[Windows-classic-samples #319/#343](https://github.com/microsoft/Windows-classic-samples/issues/319)）：
- `GetMixFormat()` / `IsFormatSupported()` / `GetStreamLatency()` / `GetDevicePeriod()` / `IAudioClock`：**全部返回 `E_NOTIMPL` 或 `E_NOINTERFACE`**。不要查混音格式，直接硬编码目标 `WAVEFORMATEX`（推荐 48 kHz 立体声 16-bit PCM 或 32-bit Float，配合 `AUTOCONVERTPCM | SRC_DEFAULT_QUALITY`）。
- `GetBufferSize()`：返回 `0` 或随机垃圾大数（切忌拿它 `malloc`），按 `GetNextPacketSize()` 动态读即可。
- `GetBuffer()` 的 **`pu64DevicePosition` 恒为 `0`**：**绝对不能用帧数或 `DevicePosition` 对齐时间轴**，必须用 **`pu64QPCPosition`**（系统统一 100ns 单调时钟）。
- `ActivateAudioInterfaceAsync` 避坑：回调必须实现 `IAgileObject`、加 4 秒等待超时（线上偶发回调永不到达，见 [OpenWhispr](https://raw.githubusercontent.com/OpenWhispr/openwhispr/d0039ba0/resources/windows-system-audio-helper.c)），拿到 `IAudioClient` 后**立刻 `Release()` `IActivateAudioInterfaceAsyncOperation`**，否则停止后二次激活同一 PID 会失败（[win-capture-audio#14](https://github.com/bozbez/win-capture-audio/issues/14)）。
- 附：Windows 环回默认采点在 **Pre-volume / Pre-mute（主音量和静音之前）**（[Win11 24H2 `KSPROPERTY_AUDIOLOOPBACK`](https://learn.microsoft.com/en-us/windows-hardware/drivers/audio/ksproperty-audioloopback)），除非显式传 `POST_VOLUME_LOOPBACK` 或遇到不规范旧驱动（因此仍建议检查端点静音状态提示用户）。

---

### 2.4 会议软件专属 / 插件层替代路线评估：为什么走不通？

| 路线 | 核心能力 | 个人无感全场景使用的致命限制 |
|---|---|---|
| **Chrome 扩展 `chrome.tabCapture` (+ MV3 Offscreen)** | 可精准只录单个网页标签页，彻底隔离同浏览器里的 B站/YouTube | ① **无法覆盖任何桌面客户端**（国内 80%+ 会议在腾讯会议/飞书/钉钉桌面端）；<br>② **无法后台静默自启**：Chromium 强制同步用户手势点击扩展图标激活 `activeTab`（[Chromium Extensions 邮件组确认](https://groups.google.com/a/chromium.org/g/chromium-extensions/c/WK1ZV-BJDxY)），忘点即漏录；<br>③ 捕获后**默认静音原标签页**，须用 `AudioContext` 手动回放，增加延迟且破坏网页内选定耳机（[Chrome 官方文档](https://developer.chrome.com/docs/extensions/reference/api/tabCapture)）。 |
| **Zoom Meeting SDK（Raw Data）** | 能拿**按参会者独立的 PCM 裸音轨** | 必须以 Bot 或自研客户端加入会议 + 需主持人授 Local Recording 权限（或 Marketplace OAuth Token）+ **强制向全体参会者弹出录制/推流提示**（[Zoom Raw Data 文档](https://developers.zoom.us/docs/meeting-sdk/macos/default-ui/advanced-features/raw-data/)）。 |
| **腾讯会议 / 飞书 / 钉钉 Open API** | 调云端接口拿云录制文件或转写纪要 | **全部强绑定企业组织与主持人权限，无个人实时原始音频流**：<br>• **腾讯会议**：REST API 仅商业版（6 席起，¥1,390/席/年，最低 ¥8,340/年）及企业版开放（[官方计费表](https://cloud.tencent.com/document/product/1095/35539)）；免费版仅每日 10 次受限 CLI/MCP；<br>• **飞书**：仅支持会后拉取云录制/妙记，须企业自建应用 + 管理员审批（[飞书文档](https://open.feishu.cn/document/server-docs/vc-v1/meeting-recording/get?lang=zh-CN)）；<br>• **钉钉**：明确标注“第三方个人应用暂不支持”且仅主持人可开启云录制（[钉钉文档](https://open.dingtalk.com/document/orgapp-server/video-conference-open-cloud-recording.md)）。 |
| **Recall.ai Desktop Recording SDK** | 免写底层采集，自动取 Zoom/Teams/Meet 真实参会者姓名，Raw Media 模式支持分人独立音轨 | ① **不支持腾讯会议、飞书、钉钉**（仅能退化为无自动检测、无参会者姓名的手动 Adhoc 模式，[支持列表](https://docs.recall.ai/docs/dsdk-supported-platforms)）；<br>② **不支持离线录音**（断网 60 秒–2 分钟自动中止，[FAQ](https://docs.recall.ai/docs/desktop-recording-sdk-faq)）；<br>③ **按小时收费（$0.50/hr 起）**，macOS 仅限 Apple Silicon，权限重（需录屏+辅助功能，部分需 Full Disk Access；Raw Media 还须重启目标 App）；<br>④ 音频须经第三方云端流转。 |

---

## 三、核心深水区：如何精准只录目标会议软件（App/进程级定向内录）

### 3.1 工程战略前置：白名单精准内录 vs 全局+黑名单排除

很多开发者一开始都想做“只录腾讯会议/飞书，完全不录音乐和微信提示音”。但看完 **Granola、Anarlog、Meetily、OBS** 的线上血泪史后，你会发现两种定向思路的复杂度天差地别：

- **白名单模式（只录目标会议进程）**：必须持续追踪每个会议软件的动态子进程、处理重启断流、绕开 Windows `AudioCategory_Communications` 静默吞流、还要直面“浏览器所有标签页混在同一个 Audio Service”的硬墙。一旦漏掉一个子进程或新版本改了 Helper 名字，整场会议直接录空。
- **全局内录 + 黑名单排除模式（推荐默认，进阶再开白名单）**：在 macOS 用 `monoGlobalTapButExcludeProcesses: [self, musicApps]`、在 Windows 用 `EXCLUDE_TARGET_PROCESS_TREE`（或设备级 Loopback）录系统远端音，只排除自身及常见干扰播放器（Spotify / QQ 音乐 / 网易云音乐）。**零漏录风险，且用户开会时本身很少同时外放视频**；偶发短提示音交给后端 VAD/ASR 过滤即可。

如果你仍希望支持“精准定向到某个会议软件”，下面给出经过 2026 年生产验证的完整工程解法。

---

### 3.2 主流会议软件（国内 + 海外）多进程发声架构与特征清单

为什么把主进程 PID 传给系统 API 经常录不到声音？因为现代桌面软件几乎都是**多进程分权架构**：UI 主进程只管画窗口，真正向 OS 音频栈吐声音的是嵌套 Helper、Electron `--type=utility` Audio Service、独立媒体宿主进程，甚至是归属在 `/System/` 下的 `com.apple.WebKit.GPU`！

以下清单交叉核验自 Homebrew Casks、`hoangvvo/meeting-record`（[meeting-catalog.c](https://raw.githubusercontent.com/hoangvvo/meeting-record/main/native/common/meeting-catalog.c)）及一线实测：

| 会议软件 | 架构类型 | macOS 主 BundleID & 发声/辅助子进程 | Windows 主进程 & 关联子进程 | 定向内录特有暗坑 |
|---|---|---|---|---|
| **腾讯会议 / VooV** | C++ + Qt/Web | 国内：`com.tencent.meeting`；国际：`com.tencent.tencentmeeting`；伴生 `com.tencent.wemeet.*` | `wemeetapp.exe` / `voovmeetingapp.exe`；后台含 SYSTEM 权限 `wemeetservice.exe` | Windows 守护服务跑在 `SYSTEM` 会话，与用户态 UI 进程树分离；需实机核实 Win11 下是否设 `AudioCategory_Communications`。 |
| **飞书 / Lark** | Electron（Chromium） | 飞书：`com.electron.lark`、`com.bytedance.macos.feishu`；Lark：`com.larksuite.larkApp`；Helper：`*.helper` | `Feishu.exe` / `Lark.exe` + `--type=utility` Audio Service 子进程 | 发声/收音在短命 Helper / Utility 子进程；只传主 PID 给 macOS Tap 必录静音。 |
| **钉钉（DingTalk）** | 原生 + Web/Electron | 主：`com.alibaba.DingTalkMac`；Helper：**`com.alibaba.DingTalk-Helper`**、`com.dingtalk.mac` | `DingTalk.exe` + Web 渲染子进程 | macOS Helper BundleID 与主包名**前缀不一致**（`DingTalkMac` vs `DingTalk-Helper`），纯前缀匹配必漏，必须按 `.app` 路径归户。 |
| **Microsoft Teams（New Teams）** | MSIX + WebView2 | 主：`com.microsoft.teams2`（旧 `com.microsoft.teams`）；Renderer Helper；附带驱动 `com.microsoft.MSTeamsAudioDevice` | `ms-teams.exe`、`ms-teams_modulehost.exe`、`msedgewebview2.exe` | **Windows 顶级雷区**：通话人声走 `AudioCategory_Communications`，在 WASAPI Process Loopback 下**必录纯静音**（详见 3.4 节）。 |
| **Zoom** | C++ 原生多进程 | 主：`us.zoom.xos`；子进程：`us.zoom.CptHost`（共享屏幕）、`aomhost`、`caphost`、`us.zoom.zoomphone` | `Zoom.exe`、`CptHost.exe`、`zoomhybridconf.exe` | 共享电脑音频或混合会议时 `CptHost` 等子进程独立注册在 `coreaudiod`。 |
| **Slack（Huddle）** | Electron | 主：`com.tinyspeck.slackmacgap` + Helper 子进程 | `Slack.exe` + Audio Service 子进程 | Audio Service 子进程随通话启停销毁重建。 |
| **微信 / 企业微信** | 原生 + 小程序/Web | 微信：`com.tencent.xinwechat`；企微：`com.tencent.weworkmac` | `WeChat.exe` / `Weixin.exe` (4.x)；`WXWork.exe` | 通话与刷视频号/发 3 秒语音共用进程，需叠加“持续占麦 ≥ 5 秒 + 有输出”过滤误报。 |

---

### 3.3 macOS 多进程归户算法与 macOS 26 新特性/新坑

1. **生产级三层进程归户算法**（综合 [Stat Space](https://statspace.app/blog/per-app-volume-macos-core-audio-process-taps)、[SoundRouter](https://github.com/dws741119/SoundRouter/blob/main/Sources/AudioRouterCore/AudioProcess.swift) 与 [Soundpane](https://raw.githubusercontent.com/laszlo-farkas/soundpane/main/DECISIONS.md)）：
   - 通过 `kAudioHardwarePropertyProcessObjectList` 枚举所有打开过音频的 CoreAudio Process Object（**完全不需要任何 TCC 权限**），将它们按以下三层规则归并到同一个“用户视角 App”，再把该 App 下**全部** `AudioObjectID` 打包传给 `CATapDescription(stereoMixdownOfProcesses:)`：
     1. **最外层 `.app` 路径优先**：对进程 PID 调 `proc_pidpath()`，从左往右找第一个 `.app` 根目录并读其 `CFBundleIdentifier`。一步搞定 Electron/Chrome Helper、钉钉 Helper 及内置 XPC 服务；
     2. **系统 XPC 归因（如 Safari / WKWebView 的 `com.apple.WebKit.GPU`）**：因为 XPC 由 `launchd`（PPID=1）拉起，父进程链直接断裂；非 App Store 直发 App 可运行时 `dlsym` 调用 `responsibility_get_pid_responsible_for_pid(pid)` 找回真实宿主 App（注意排除 Terminal 里的 `afplay` 等 CLI）；
     3. **`sysctl` 父进程链 + BundleID 前缀兜底**：向上爬最多 12 跳找第一个 `.regular` 前台 App。
   - **运行中热更新**：会议中途若目标 App 拉起新发声子进程，无需销毁重做 Aggregate，直接修改运行中 Tap 的 `kAudioTapPropertyDescription`（保持相同 UUID，[auricle 实测](https://www.cleoanka.com/en/notes/core-audio-process-taps/)）。
2. **macOS 26 (Tahoe) 的重大新利好与新 Bug**：
   - **新利好**：[Apple macOS 26.0 CoreAudio 文档](https://developer.apple.com/documentation/coreaudio/catapdescription/bundleids.md) 为 `CATapDescription` 原生新增了 **`bundleIDs: [String]`** 与 **`isProcessRestoreEnabled: Bool`**（目标会议软件重启后自动恢复 Tap 挂载，解决 OBS `#9144` 老痛点）。但 macOS 14.2–15.x 仍需自行维护进程列表，且 `bundleIDs` 传父包名时是否自动覆盖钉钉这类异名 Helper 尚待真机实测。
   - **新 Bug（两家独立产品同时踩中）**：在 **macOS 26** 上，直接监听 `kAudioProcessPropertyIsRunningOutput` 或 `kAudioProcessPropertyIsRunningInput` **永远不会触发回调**！唯一解法是监听 **`kAudioProcessPropertyIsRunning`**（加系统级 `ProcessObjectList`），回调后做 50 ms 防抖，再主动读取 `IsRunningOutput`/`IsRunningInput`（[Stat Space 2026-11](https://statspace.app/blog/per-app-volume-macos-core-audio-process-taps)）。

---

### 3.4 Windows 进程树追踪与 2026 重磅雷区：`AudioCategory_Communications` 静默吞流

#### （1）如何正确追踪 Windows 多进程会议软件（防挂死、防爬到 `explorer.exe`）
- **不要传发声子进程 PID**：Chrome/飞书/Slack 的 `--type=utility` Audio Service 子进程极其短命，直接传它的 PID 很快就会随着子进程重建而静默断流。必须向上回溯找到**常驻根进程 PID** 再传给 `PROCESS_LOOPBACK_MODE_INCLUDE_TARGET_PROCESS_TREE`（[sokuji 源码注释](https://github.com/kizuna-ai-lab/sokuji/blob/296965f6/native/audio-host/win/main.cpp)）。
- **向上回溯必须“同镜像名封顶”**：沿父 PID 向上爬时，一旦父进程 `.exe` 名字不同立刻停止（否则一不小心爬到 `explorer.exe` 把整个桌面全录进去），并设跳数上限与 `GetProcessTimes` 创建时间比对防 PID 复用。
- **多根进程动态热挂载**：对 MSIX 应用或脱离单树的辅助媒体宿主，通过 `IAudioSessionManager2` 枚举所有 `eRender` 活跃会话，按同包家族名（`GetPackageFamilyName`）或同镜像名聚合出**最外层非嵌套根进程集合**（防止对父子同时建流导致声音叠加翻倍），监听 `IAudioSessionNotification` 动态热挂载新根（参考 MIT 开源库 [`hoangvvo/meeting-record/CaptureRoots.h`](https://raw.githubusercontent.com/hoangvvo/meeting-record/main/native/windows/CaptureRoots.h)）。

#### （2）🚨 2026 重大系统级暗坑：WASAPI Process Loopback 静默吞掉 `AudioCategory_Communications`
2025 年底至 2026 年 12 月，[`microsoft/Windows-classic-samples#414`](https://github.com/microsoft/Windows-classic-samples/issues/414)、[`OpenWhispr#3569`](https://github.com/OpenWhispr/openwhispr/issues/3569)、Granola 工程师提交的 [`crbug.com/534416994`](https://issuetracker.google.com/issues/534416994) 与 Chromium 音频负责人 Henrik Andreasson 在 [`crbug.com/590725417`](https://issuetracker.google.com/issues/590725417)（2026-12-02）三方对照实验彻底实锤：
- **现象**：只要会议软件通过 `IAudioClient2::SetClientProperties` 把通话人声流声明为 **`AudioCategory_Communications`**（典型代表：**Microsoft Teams 桌面端 `ms-teams.exe`、WhatsApp、8x8 Work**），那么 Windows WASAPI Process Loopback **无论是 `INCLUDE` 还是 `EXCLUDE` 模式，都会将其静默过滤为纯数字静音（`-∞ dBFS` / RMS ≈ `0.0000`）**！
- **极强迷惑性**：API 全程返回 `S_OK`，回调每 10 ms 正常吐包，Teams 自己的来电铃声（走 `AudioCategory_Other`）能录到，**一接通人声就彻底死寂**！而且连 Chromium 的 `restrictOwnAudio: true`（底层走 `EXCLUDE`）及系统 AEC 参考流都会一并中招。
- **对照实验数据**（[OpenWhispr#3569](https://github.com/OpenWhispr/openwhispr/issues/3569) & [`crbug.com/590725417`](https://issuetracker.google.com/issues/590725417)）：

  | 渲染流类别（`eCategory`） | `VAD\Process_Loopback` 实测 | 设备级 `AUDCLNT_STREAMFLAGS_LOOPBACK` 实测 |
  |---|---|---|
  | `AudioCategory_Media` / `AudioCategory_Other`（440 Hz） | 正常捕获（RMS ~`0.08`） | 正常捕获（RMS ~`0.084`） |
  | **`AudioCategory_Communications`（660 Hz / Teams 人声）** | **`-∞ dBFS` 彻底静音（RMS `0.0000`）** | **正常捕获（RMS `0.084`）** |

- **必须采用的混合闭环防御策略**（注意合并规避“Win11 蓝牙 HFP 电平表失明”坑）：
  1. **静态兼容名单**：命中已知通信流应用（`ms-teams.exe`、WhatsApp、8x8 Work 等，见 [`meeting-record/windows-capture-policy.h`](https://raw.githubusercontent.com/hoangvvo/meeting-record/main/native/common/windows-capture-policy.h)），直接优先切至设备级 Endpoint Loopback（追踪该进程会话所在的实际 `IMMDevice`）；
  2. **动态静音降级看门狗**：切忌**只**靠可见扬声器端点的 `IAudioMeterInformation` 峰值判断是否在发声——因为在 Win11 蓝牙 HFP 通话下，可见 `Headphones` 端点峰值会跌成 `0.000`（真实电平藏在枚举不到的隐藏 `Hands-Free` 端点里，[OpenWhispr#3569](https://github.com/OpenWhispr/openwhispr/issues/3569)）。必须联合判断：**目标进程存在 `AudioSessionStateActive` 渲染会话（或可见端点峰值 > 0.01）持续 3–5 秒，但 Process Loopback 输出 RMS 持续 < -60 dBFS** → 自动降级至设备级 Loopback 并提示用户进入兼容全系统模式；
  3. **诚实兜底极端死角**：如果用户恰好**同时撞上“Windows + New Teams 桌面端（Process Loopback 吞流）+ 触发 HFP Bypass 吐零的蓝牙耳机驱动（设备级 Loopback 吐零）”**，双路均会归零——此时看门狗应第一时间弹窗告警（而不是录完一小时才发现是空白文件），引导改用 **Teams 网页版** 或切换 **有线/USB 耳机**。

---

### 3.5 浏览器网页会议的“同进程混音”死结与四种解法

在 Chrome / Edge / Arc 上开 Google Meet、Teams Web、飞书/腾讯会议网页版时，[Chromium `services/audio/README.md`](https://chromium.googlesource.com/chromium/src/+/lkgr/services/audio/README.md) 明确了其架构：**整个浏览器实例（包括同 `User Data Dir` 下的所有窗口、多 Profile 和常规安装的 PWA）都共享同一个单例 Audio Service Utility 进程**；Safari 所有标签页则共享同一个 `com.apple.WebKit.GPU`。因此 OS 级进程内录**天生无法按单个标签页拆开声音**。

| 解法 | 能否隔离单 Tab？ | 核心代价与适用建议 |
|---|---|---|
| **1. OS 进程级内录整个浏览器（推荐默认）** | 不能 | 开会时同浏览器放 B站/YouTube 会串音（`meeting-record` 等开源库均直接坦白此限）；但 95% 真实开会场景不会边开会边看视频，零配置最省心。 |
| **2. 独立 `--user-data-dir` 启动专用会议浏览器** | **能**（物理隔离 Audio Service） | 注意普通多 Profile 或常规 PWA 不隔离进程，必须传独立 `--user-data-dir`（[SO #60623610](https://stackoverflow.com/questions/60623610/launch-new-chrome-process-with-new-different-processes)）；代价是登录态/Cookie 独立，适合极客自用或产品内“一键开独立会议窗”。 |
| **3. Chrome 扩展 `chrome.tabCapture`** | **能** | 无法无感自启（强制每次手点图标激活 `activeTab`）+ 默认静音原 Tab 需回放，体验割裂，不推荐作主力。 |
| **4. 极轻量“只读元数据”浏览器扩展（推荐二期增强）** | 不碰音频 | 参考 MIT 项目 [`MeetRec`](https://github.com/mmaximov97/meeting-recorder)：仅读 Meet/Teams Web DOM，通过本地 WebSocket 把“谁正在说话的真名”和“我是否点了页面静音”传给桌面录音端，**无需 `tabCapture` 也不需每次点图标**，体验增益极大。 |

---

### 3.6 无感“会议自动检测”机制全景

如何做到“一进会就感知、刷 B站/听歌/飞书打字聊天绝不误触发、还尽量少弹窗要权限”？

#### （1）六类核心信号与权限代价

| 检测信号 | macOS 做法 | Windows 做法 | 权限门槛 | 单用局限 |
|---|---|---|---|---|
| **1. 进程级麦克风占用（最核心）** | `kAudioHardwarePropertyProcessObjectList` + `IsRunningInput == 1`（归户到 App）。*旧方案 `DeviceIsRunningSomewhere` 既不知谁在用，还漏非默认麦*（[Mac Note Taker](https://macnotetaker.com/blog/which-app-is-using-mic-coreaudio-process-objects)） | `IAudioSessionManager2` 遍历所有活跃 `eCapture` 端点查 `AudioSessionStateActive` 的 PID（可辅助查注册表 `CapabilityAccessManager`） | **双端均零权限！** | 语音输入法、发微信语音也会占麦；须结合白名单与持续时长。 |
| **2. 进程级扬声器输出** | `IsRunningOutput == 1`（macOS 26 监听 `IsRunning` 后重读） | `IAudioSessionManager2` 遍历 `eRender` 活跃会话 | **零权限** | 刷视频/听歌全会触发，绝不能单用。 |
| **3. 桌面会议进程白名单** | 归户 BundleID 匹配 | `.exe` / `PackageFamilyName` 匹配 | **零权限** | 飞书/钉钉/Teams 全天常驻后台，须与信号 1/2 联动。 |
| **4. 窗口标题 / 浏览器 URL 与通话控件** | `CGWindowList`（需录屏权限）或 Accessibility `AXUIElement` / Apple Events（注意 AppleScript 读不到 Chrome 第二 Profile 与无痕窗） | `EnumWindows` 标题 + `IUIAutomation` 读地址栏与通话控件（**免弹窗**，但须设 `250 ms` 硬超时防卡死） | macOS 门槛高；Win 零弹窗 | **不能只匹配域名**（Teams 聊天页不是开会），须匹配精确通话路径（如 `meet.google.com/xxx-xxxx-xxx`、`/l/meetup-join/`）。 |
| **5. 蓝牙 HFP/SCO 切换** | 监听输出采样率骤降至 16/24 kHz 或端口切 HFP | 监听 `eCommunications` 切换或蓝牙 Hands-Free 激活 | **零权限** | 仅蓝牙耳机有效，作高置信度加分项。 |
| **6. 日历事件联动** | EventKit / OAuth 日历 API | OAuth 日历 API | 需日历授权 | 覆盖不了临时拉会，适合会前 1 分钟提醒 + 自动填会议标题与参会人。 |

#### （2）生产级加权规则与四大防坑铁律
- **多信号加权模型**（参考 [`hoangvvo/meeting-record`](https://raw.githubusercontent.com/hoangvvo/meeting-record/main/native/common/meeting-catalog.c)）：`已知会议 App (40) + 活跃输出 (30) + 占用麦克风 (25) + 识别到通话控件 (5)`。飞书聊天（40 分）、Chrome 刷 B站（30 分）均不触发；桌面会议软件 + 占麦或有输出（≥ 65 分）触发；浏览器必须在**命中精确通话 URL/标题 + 同时占麦**时才触发；微信类混合 App 额外要求**持续占麦 ≥ 5 秒**避开短语音消息。
- **铁律 1 — 排除自身 PID**：自己开麦录之后，不排除自己会导致“检测自己开会”无限循环；更隐蔽的是 macOS 上自己开麦会把硬件 `DeviceIsRunningSomewhere` 永久锁死为 `true`，导致会议结束永远不停录（[corti `LESSONS.md`](https://raw.githubusercontent.com/vasovagal/corti/main/design/LESSONS.md)），录制态必须改查“除自身外是否还有会议进程占麦/发声”。
- **铁律 2 — CoreAudio 回调风暴防抖**：AirPods 切 HFP 瞬间 CoreAudio 会每秒狂吐 9 次以上无变化回调，须做状态去重 + 50–300 ms 防抖（[Mac Note Taker 复盘](https://macnotetaker.com/blog/which-app-is-using-mic-coreaudio-process-objects) 曾因此把主线程 CPU 跑满 100%）。
- **铁律 3 — 5–10 秒内存环形预录缓冲**：进入待机检测态先在内存循环缓存最近 5–10 秒音频，用户点确认开录时无缝拼接不丢开场白；未确认直接丢弃不落盘（兼顾隐私，参考 [`MeetRec`](https://github.com/mmaximov97/meeting-recorder)）。
- **铁律 4 — 自动跟麦（Auto Follow Mic）**：用户常在系统设置默认用笔记本麦，但在会议软件里单选了 AirPods 麦。Windows 可靠 `IAudioSessionManager2` 查目标会议进程到底挂在哪个 `eCapture` 麦上，自动同步切麦录制本端轨，避免录出一小时笔记本空白麦。

---

## 四、耳机/蓝牙（AirPods）兼容、双轨分轨与系统权限体验

### 4.1 戴蓝牙耳机开会的致命坑点总表（全部经 2025–2026 实机复现）

戴 AirPods/蓝牙耳机开会时，核心震荡来自经典蓝牙从 **A2DP（44.1/48 kHz 单向立体声）** 切到 **HFP/SCO（16/24 kHz 双向语音；macOS Apple Silicon + H2 AirPods 无蓝牙键鼠干扰时可跑私有 48 kHz 立体声 HFP）**。以下坑点必须在架构设计期直接防死：

#### macOS 五大静默杀手
1. **同进程严禁开 `VoiceProcessingIO`（VPIO / 硬件 AEC）**：开启 VPIO 不仅会静默杀掉同进程 Process Tap（产出 557 字节空文件头且残毒持续到进程退出，[MacParakeet 调研](https://raw.githubusercontent.com/moona3k/macparakeet/main/docs/research/vpio-process-tap-conflict.md)），还会跨进程破坏系统音频配置导致 **Teams/Chrome 里对方听不见你说话**（[Biscotti #66](https://github.com/scosman/Biscotti/issues/66)），且单独输入向 VPIO 实际 ERLE 回声消除增益仅 **~0 dB**（[screenpipe #3938](https://github.com/screenpipe/screenpipe/issues/3938)）。
2. **A2DP→HFP 切流 & 通话中按一下音量键会静默杀死 Tap**：[Biscotti #88（2026-09~11，macOS 26.7.3 / 27.0）](https://github.com/scosman/Biscotti/issues/88) 实测：入会切 HFP 时默认设备 UID 不变（`DefaultOutputDevice` 监听器根本不触发），Tap 锚定过期格式直接卡死；更离谱的是通话中按一下键盘音量键引发 `BTAudio HFP uplink jitter starving` + `HALS_OverloadMessage`，后面 35 分钟全变静音且无报错！
   - **唯一自愈解法**：监听 `kAudioDevicePropertyNominalSampleRate` + **Buffer Stall Watchdog**（录制中 > 2–5 秒无回调，或麦轨活跃而系统轨连续全零 → 走 **1.5 秒防抖** 防止蓝牙来回弹跳打断通话，然后完整 teardown 并以全新 UUID 重建 Tap，参考 [Overheard](https://getoverheard.dev/blog/system-audio-without-a-virtual-driver/)）。
3. **`kAudioTapPropertyFormat` 虚报采样率致录音“花栗鼠 2× 加速”**：AirPods 切 HFP 跑 24 kHz（或 A2DP 跑 44.1 kHz）时，Tap 仍谎报 48 kHz（[Overheard](https://getoverheard.dev/blog/system-audio-without-a-virtual-driver/)、[echo99](https://www.echo99.app/core-audio-process-taps)、[Darko Tasevski](https://darkotasevski.dev/writing/capturing-macos-system-audio-with-a-core-audio-process-tap/) 三重证实）。**解法**：改读 Aggregate 的 `kAudioDevicePropertyNominalSampleRate`，并用 `mSampleTime / mHostTime` 反推实测采样率动态重采样。
4. **Aggregate 挂双工耳机忘记屏蔽硬件输入流**：把 AirPods 当 `MainSubDevice` 放进 Aggregate 时，`AudioBufferList` 第 0 路是硬件麦克风、末尾才是 Tap；不通过 `kAudioDevicePropertyIOProcStreamUsage` 禁用硬件输入流，不仅会错录成麦，还会把正在听歌的 AirPods 强行踢进低音质 HFP（[Stat Space](https://statspace.app/blog/per-app-volume-macos-core-audio-process-taps)）。如果走纯 Tap 录音，更简洁的做法是效仿 `Meetily` 在 Aggregate 字典里**省略 `sub_device_list`，只放 `tap_list`**（但不要抄它的阻塞锁，见 5.3 节）。同时注意启动顺序：戴 AirPods 双轨开录时**先启麦流稳定 HFP，再启系统 Tap**（[Thunder Kitty](https://www.thunderkitty.app/learn/2000-buffers-of-nothing/)）。
5. **非默认输出设备路由漏录**：用户在 macOS 默认选了扬声器，但在 Zoom 里单选了 AirPods——此时锚定默认输出的 Tap 会录静音（[screenpipe #4638](https://github.com/screenpipe/screenpipe/issues/4638)），采用 Per-Process Tap 或监听非默认活跃设备可解。

#### Windows 三大蓝牙/新系统杀手
1. **设备级 Loopback 在蓝牙 HFP Bypass 下静默吐 0 字节**：[SO #79838024（2025-12）](https://stackoverflow.com/questions/79838024/wasapi-loopback-capture-returns-0-bytes-from-bluetooth-headset-during-bidirectio) 实测三款蓝牙耳机在 HFP 双向通话下设备级 Loopback 全程返 `S_OK` 但 0 字节。根因是主板 DSP 走 **I2S 硬件旁路（[HFP Bypass](https://learn.microsoft.com/en-us/windows-hardware/drivers/audio/bluetooth-hfp-bypass-audio-streaming)）** 及 Win11 隐藏 `Hands-Free` 渲染端点导致。**常规会议首选 Process Loopback 即可彻底免疫**。
2. **Win11 24H2/25H2 麦克风开 `AUTOCONVERTPCM` 衰减 -82 dB 变静音**：`screenpipe` 团队在 [`RustAudio/cpal#1200`](https://github.com/RustAudio/cpal/issues/1200)（2026-05）实锤：对注册为通信类别的 USB 耳机/麦克风开 `AUDCLNT_STREAMFLAGS_AUTOCONVERTPCM` 会静默衰减 -82 dB。**解法**：① 自写原生 WASAPI 采麦时**严禁**传 `AUTOCONVERTPCM`，按 `GetMixFormat()` 原生格式采完在应用层重采样；② 若用 Rust `cpal`，上游已在 **2026-05-16 通过 PR #1201 修复**，务必使用 2026-06 之后的修复版本，避开 `v0.17.2`–早期 `v0.18.0` 回归版。
3. **Win11 25H2 `Signal Enhancement` 与 LE Audio**：Win11 25H2 部分外置麦默认勾选“信号增强”会导致 WASAPI 共享模式静音（[SuperUser #1939808](https://superuser.com/questions/1939808/why-does-wasapi-shared-mode-break-in-windows-11-25h2)），应加开录 500 ms 静音自检；另 Win11 24H2+ 支持蓝牙 LE Audio 超宽带立体声（32 kHz），但 **AirPods 截至 2026 年在 Windows 仍不支持 LE Audio、依然走经典蓝牙 HFP**。

---

### 4.2 双轨物理分轨、时钟漂移同步与防串音

会议纪要的黄金格式是**物理双轨**（左轨 = 本端麦克风“我”，右轨 = 远端会议音“对方”），下游 ASR 只需对远端轨做说话人聚类，彻底告别“我跟对方抢话分不清”。

| 工程问题 | macOS 推荐解法 | Windows 推荐解法 |
|---|---|---|
| **采集拓扑** | **首选“双独立流”**（Raw `AUHAL`/`AVAudioEngine` 采麦 + Private Aggregate 采 Tap）：AirPods 没电断开或切 HFP 时两轨互不牵连，单轨重建另一轨照录不误。<br>*（备选：单聚合设备以 Mic 为主时钟同钟采集，89 秒零相对漂移，但蓝牙热切换脆弱，仅适合固定有线麦）* | **双独立流**：标准 WASAPI `eCapture` 原生格式采麦（监听 `OnDefaultDeviceChanged`）+ `VAD\Process_Loopback`（或降级设备级 Loopback）采远端。 |
| **采样率差异与时钟漂移** | 蓝牙侧晶振漂移可达 >1%。记起始单调墙钟，Watchdog 每秒比对已写帧数与真实耗时，落后 >0.5 s（含重连间隙）补静音帧，各自 `AVAudioConverter` 统一转 16 kHz PCM。<br>**注**：关于 `kAudioSubTapDriftCompensationKey`，社区存在实测分歧（`CoreAudioTapKit`/`Overheard` 建议开，`Soundpane` 实测 AirPods 开此项易爆音、建议关+2048帧大缓冲），只录不回放时应实机 A/B 测试并以墙钟补零托底。 | 两轨晶振偏差 20–200 ppm（2 小时可偏 1.4 秒）。**严禁用 `pu64DevicePosition`**（Process Loopback 恒为 0），统一按 **`pu64QPCPosition`**（100 ns 系统单调时钟，检查 `TIMESTAMP_ERROR` 标志回退当前 QPC）对齐，经应用层高质量重采样（如 Rust `rubato`）转 16 kHz Mono。 |
| **静音停流（Silence Stall）** | Tap 设 `kAudioAggregateDeviceTapAutoStartKey = false`，静音期恒定吐零。 | **设备级 Loopback** 必须挂同端点的**静音渲染保活流**（OBS 经典方案），否则对方不说话就停吐帧导致时间轴缩短；**Process Loopback** 按 QPC 墙钟检测空闲滞后 >100 ms 补零，若滞后 >5000 ms（判定系统休眠唤醒）则重锚时间基准；收到 `AUDCLNT_BUFFERFLAGS_SILENT` 严禁读 `ppData`，必须手动填零（[OpenWhispr PR #960](https://github.com/OpenWhispr/openwhispr/pull/960)）。 |
| **AEC 与防串音** | **戴耳机默认彻底关闭 AEC**（物理无回声路径），仅做电平归一化（把裸麦约 `-34 dBFS` 软限幅拉平到与远端 `-17 dBFS` 接近，注意外置多通道声卡勿硬编码 channel 0）。<br>**偶发外放兜底**：检测输出为内置扬声器时，优先用转录层跨轨能量/文本相似度去重（最轻量不毁音质），或进程内集成 **WebRTC AEC3**（绝不开系统 VPIO）。 | 同左：**戴耳机纯裸采关闭 AEC**；偶发外放走转录层跨轨时间戳+能量+文本去重（参考 [WhisperVault](https://dev.to/undefman/how-i-solved-windows-wasapi-loopback-silence-stalls-echo-bleed-to-build-a-zero-bot-offline-546f)）或进程内 WebRTC AEC3。 |

---

### 4.3 macOS vs Windows 系统权限、分发门槛与隐私合规

| 对比维度 | macOS（14.4 → 15 Sequoia → 26 Tahoe） | Windows（Win10 22H2 / Win11 24H2–25H2） |
|---|---|---|
| **远端系统内录权限** | 需在**实体 `Info.plist`** 手写 `NSAudioCaptureUsageDescription`（切忌放 Xcode Build Settings，会被静默丢弃）。归入 `System Audio Recording Only`（`kTCCServiceAudioCapture`），弹窗阻塞在首次 `AudioDeviceStart`（切忌放主线程）。**无公开预检 API**，被拒后全返 `noErr` 却吐全 0，需靠非零探测或非 MAS 私有 `TCCAccessPreflight`。 | **零权限、零弹窗**（Windows 无系统内录隐私开关）。 |
| **周期性重弹窗现状（macOS 15/26）** | ScreenCaptureKit 在 macOS 15/26 明确面临**约每月重弹确认**（macOS 26 按钮文案改为朴素的 `Allow`，[Qureco 2026](https://qureco.qurio-inc.com/en/blog/macos26-screen-recording-permission)）且首次授权必重启 App。<br>Process Tap 首次原生对话框点允许**当次即可生效**，多位开发者反馈仅弹一次，但 **Apple 官方未书面承诺纯音频项豁免月度重弹**，仍需做好“突现静音 → 引导重授权”兜底。 | 无周期重弹。 |
| **菜单栏隐私指示灯** | **重要纠偏**：Process Tap 虽消除了 SCK 的“带桌面缩略图屏幕共享状态”且不屏蔽通知横幅，但**只要 Tap 在运行，菜单栏仍会亮起紫色系统录音小点**（[Stat Space 实证](https://statspace.app/blog/per-app-volume-macos-core-audio-process-taps)）。**因此绝不能空闲常驻 Tap**，开会时才建、散会即毁。 | 仅在使用麦克风时托盘显示常规麦克风图标。 |
| **沙盒、签名与分发** | **不要赌 Mac App Store**（[Vanto Sound 2026-11 同代码 A/B 实测](https://vantosound.com/notes/not-on-the-mac-app-store/) 证实在 macOS 26.5 SDK 下开 App Sandbox 直接报错无日志；虽有个别配置在旧版跑通，但未经 MAS 审核背书）。唯一稳妥路径：**官网直发 `.dmg` + 非沙盒 + Developer ID 签名 + Hardened Runtime + Apple Notarization**（注意 `CODE_SIGN_INJECT_BASE_ENTITLEMENTS=NO` 防注入 `get-task-allow` 拒审）。务必打成标准 `.app` 包（Electron/Tauri 拉起 Swift/Rust Sidecar 会自动归因给宿主 `.app`；终端裸跑 CLI 会因终端未声明权限而永不弹窗）。 | **免管理员、免 UAC、无需 EV/WHQL 驱动签名**。普通代码签名（OV / Azure Trusted Signing）即可过 SmartScreen；**注意**：Win11 24H2+ 企业 Intune 新增 `LetAppsAccessMicrophone_ForceDenyUnsigned` 策略，未签名程序在企业电脑上会被静默禁麦（[微软文档](https://learn.microsoft.com/en-us/windows/client-management/manage-desktop-app-privacy-access)）。 |
| **隐私与双边同意合规** | 无论 macOS 还是 Windows，“无 Bot 静默内录”在跨国团队可能触及两方同意法规（如美国部分州法、GDPR）或企业终端 DLP/EDR 审计。产品层应内置：**本地落盘加密、空闲零 Tap（不常驻偷录）、清晰录音态 UI 提示与一键销毁机制**。 | 同左。 |

---

## 五、成熟商业产品架构拆解与跨平台开源技术栈审计

### 5.1 9 款主流无机器人桌面产品与 SDK 架构总览（截至 2026-12）

| 产品 / SDK | 协议 / 状态 | 桌面框架 | macOS 系统音底层 | Windows 系统音底层 | 采集粒度 | 会议检测与双轨亮点 |
|---|---|---|---|---|---|---|
| **Granola** (v7.663.2) | 闭源商业 | **Electron** | Chromium `getDisplayMedia`（底层 **CoreAudio Tap**；已弃用旧 C++ `macos_audio_capture.node`） | Chromium `getDisplayMedia` 或 `win-v2-native` | **全局单声道** | *注：基于 [v7.663.2 静态逆向](https://github.com/chaharnishant11/notewell/blob/claude/granola-reverse-engineer-lqp79l/docs/02-transcription.md)（与 Granola 在 `crbug.com/534416994` 公开反馈互证）。*用 `ax_meeting_detector.node` + 麦占用检测；双轨 16 kHz PCM16 走**两条独立 WebSocket** 送 ASR；现用 Chromium `echoCancellation: "all"`，旧原生模块曾专门写 `OutputDeviceNameIsHeadphones` 遇 `"AirPods"` 自动旁路 AEC3。 |
| **Krisp** | 闭源商业 | 原生 + 虚拟驱动 | **虚拟声卡**（`Krisp Mic/Speaker`） | **虚拟音频设备** | **仅手动切入虚拟设备的 App** | 天然 App 隔离 + 双轨本地 AI 降噪；代价是每个会议软件都要手动切设备、不兼容其他虚拟麦、安装需提权。 |
| **Hyprnote → Anarlog** (`fastrepl/anarlog`) | **MIT**（仅 `enterprise/**` 闭源） | **原生 Rust GPUI**（已离 Tauri） | **`cidre` v0.15** CoreAudio Tap | `wasapi` crate 设备级 Loopback（含 2 秒轮询跟踪非默认通信端点） | **全局单声道** | 2026 已更名拆分为 `anarlog`（会议笔记）+ `char`；`crates/audio-actual` 用无锁 `ringbuf` + `AtomicWaker`，配自研 `crates/detect` / `aec` / `pyannote-local`。 |
| **Meetily** (`Zackriya-Solutions/meetily`) | **MIT**（Pro 商业增值） | **Tauri 2 + Rust** | **`cidre`** CoreAudio Tap（`core_audio.rs`） | patched `cpal` 设备级 Loopback | **全局单声道** | 本地优先（`nnnoiseless` 降噪 + `ebur128` 响度归一 + `whisper-rs`/Parakeet）；手动启停为主。 |
| **Cluely** | 闭源商业 | **Electron** + React | 全局系统音 Loopback + 麦 | WASAPI Loopback + 麦 | **全局系统音** | 防录屏透明浮层，双轨实时送 Deepgram；要求 macOS 录屏与麦权限且手动点 Start。*（GitHub 上的 `natively-cluely` 等为第三方克隆，非官方源码）* |
| **Recall.ai Desktop SDK** | 闭源商用（$0.50/hr 起） | Node.js 原生二进制（主推 Electron） | CoreAudio/SCK 或 **Raw Media**（自动化权限） | WASAPI/WGC 或 **Raw Media** | **单会议窗口/分人音轨**（仅 Zoom/Teams/Meet） | 唯一能通过 Accessibility 拿真实参会者姓名、用 Raw Media 拿分人音轨的商用底座；但不支持腾讯/飞书/钉钉、不支持离线、macOS 仅限 Apple Silicon。 |
| **Screenpipe** (`screenpipe/screenpipe`) | **商业限制协议**（个人非商用免费，商用须授权） | **Tauri + Rust** | `cidre` Tap 探针 + 自维护 `cpal` | `windows-rs` + `cpal`（含进程排除实验 `exclusion_probe.rs`） | 默认全局，Win 端探索黑名单排除 | 24/7 全天候录屏录音；**合规红线**：2026 已从 MIT 改为 [Screenpipe Commercial License](https://raw.githubusercontent.com/mediar-ai/screenpipe/main/LICENSE.md)。 |
| **Circleback** | 闭源商业 | 桌面端（集成 Recall.ai） | 麦 + 系统音 | 麦 + 系统音 | 系统/会议窗口 | 日历 Bot 失败自动回退桌面录；靠麦克风占用触发倒计时开录、释放后停录。 |
| **Quill** | 闭源商业 | 桌面端 | 麦 + 系统音 | 麦 + 系统音 | 系统音 | 日历提前 45 秒提醒 + 通话检测；提供独立静音栏，5 分钟未确认自动丢弃缓存。 |

---

### 5.2 跨平台开源基础库审计与许可证红线

| 生态 | 仓库 / Crate | 2026 状态 | 开源协议 | 定向分进程？ | 核心价值与已核实坑点 |
|---|---|---|---|---|---|
| **Swift / macOS** | [`insidegui/AudioCap`](https://github.com/insidegui/AudioCap) | 514★，macOS 14.4+ 教学标杆 | **BSD-2-Clause** | 支持（单 PID） | 商用安全、结构极简。含可选私有 TCC 预检开关。 |
| **Swift / macOS** | [`makeusabrew/audiotee`](https://github.com/makeusabrew/audiotee) & `AudioTee.js` | ~600 KB 通用二进制，活跃 | **MIT** | 支持（`--include/exclude-processes`） | Electron/脚本最佳 macOS Sidecar 模板，PCM 直出 `stdout`。局限：仅默认输出设备、传未发声 PID 会报错退出。 |
| **跨平台参考** | [`hoangvvo/meeting-record`](https://github.com/hoangvvo/meeting-record) | 2026 极完整参考库（Rust/TS/Swift/C++） | **MIT** | **原生支持**（含 30+ 会议目录） | **本调研最大宝藏仓库**：内置腾讯会议/飞书/微信/Teams/Zoom 目录、Win 多根进程树防复用、Teams 兼容降级策略、自动跟麦与 `IUIAutomation` 浏览器探测。 |
| **Rust / macOS** | [`yury/cidre`](https://github.com/yury/cidre) | 高活跃（v0.15~0.30+） | **MIT** | 支持（完整 `ca::TapDesc`） | **Rust 生态 macOS Tap 事实标准**（Anarlog、Meetily、Screenpipe 全在用）。API 迭代快、文档少，生产须锁版本/commit。 |
| **Rust / macOS** | [`doom-fish/screencapturekit-rs`](https://crates.io/crates/screencapturekit) | v12.0.1（2026-12） | **MIT / Apache-2.0** | 支持（SCK 过滤） | 维护极佳，但本质仍是 SCK（重权限+月度重弹+无纯音频流），纯录音不推荐。 |
| **Rust / Windows** | [`HEnquist/wasapi-rs`](https://github.com/HEnquist/wasapi-rs) | v0.28.0（依赖 `windows` 0.62） | **MIT** | **原生支持 INCLUDE 与 EXCLUDE！** | **Windows Rust 最优解**。**源码级纠偏**：直查 [`api.rs` L949–961](https://raw.githubusercontent.com/HEnquist/wasapi-rs/master/src/api.rs)，`new_application_loopback_client(pid, include_tree)` 传 `true` 是 `INCLUDE_TARGET_PROCESS_TREE`，传 `false` **原生就是 `EXCLUDE_TARGET_PROCESS_TREE`**——注意其上游 L899 的文档注释把 `false` 写错成了“仅录单进程”，千万别被注释误导！ |
| **Rust / 跨平台** | [`RustAudio/cpal`](https://github.com/RustAudio/cpal) | v0.17 / v0.18 活跃 | **Apache-2.0** | 不支持单进程 | 适合跨平台采麦（**须用 2026-06 含 PR #1201 修复版**避开 Win11 麦 -82 dB 坑）；**不建议用它做 Windows 系统内录**（仅设备级 Loopback），且 v0.17+ 硬链接 `_AudioHardwareCreateProcessTap` 会导致 macOS <14.2 崩溃（[`#1241`](https://github.com/RustAudio/cpal/issues/1241)）。 |
| **Electron** | Electron `desktopCapturer` (**39–45**) | [PR #49717](https://releases.electronjs.org/pr/49717) 合入，45 移除 SCK 回退 | **MIT** | 不支持单进程 | 历史包 `electron-audio-loopback` 已功成身退。坑点：macOS 拒权静默吐 `ended` 轨无报错；Windows 端无法在纯 Web API 下同时兼顾抗蓝牙 HFP 与 Teams 桌面端人声。 |
| **C/C++ 参考** | **OBS Studio** (`plugins/win-wasapi`) & `win-capture-audio` | 工业标杆 | **GPL-2.0（⚠️ 传染红线）** | 支持 | **严禁直接拷贝源码进闭源/MIT 商业软件**，仅可阅读思路（如静音渲染保活、Win10 19041 门禁）。 |

---

### 5.3 抄开源代码必避的一处暗坑（“缝合最佳实践”）

核查开源仓库源码时发现，即使是最火的 MIT 项目也暗藏反模式。例如 [`Meetily` 的 `core_audio.rs`](https://raw.githubusercontent.com/Zackriya-Solutions/meetily/main/frontend/src-tauri/src/audio/capture/core_audio.rs) 正确验证了“在 Aggregate Device 里省略 `sub_device_list`（只放 `main_sub_device` + `tap_list`）避免重复采集与回声”，但它同时把 `tap_auto_start` 设成了 `true`（静音停流坑）且在实时回调 `audio_proc` 里拿了阻塞 `Mutex` 锁（超时静默杀 Tap 坑）。

因此，**macOS Rust `cidre` 正确缝合范式**应为：**拓扑学 `Meetily`（不加 `sub_device_list`）+ 唤醒学 `Anarlog`（无锁 `ringbuf` + `AtomicWaker`）+ 参数按实测设 `tap_auto_start = false` + 补齐 Watchdog 防 AirPods 静默死亡**。

---

### 5.4 个人桌面会议录音客户端技术栈选型矩阵

| 评估维度 | 方案 1：Swift 原生（macOS 专属） | 方案 2：Tauri 2 + Rust（**跨平台最推荐**） | 方案 3：Electron 39+（内置采集 / NAPI） | 方案 4：Recall.ai Desktop SDK |
|---|---|---|---|---|
| **代表参考** | `AudioCap`、`AudioTee` | `Meetily`、`Anarlog`（底层 crates） | `Granola`、`Cluely` | `Circleback` |
| **包体 & 常驻内存** | **极优**（~10 MB / 30–60 MB） | **优秀**（~20 MB / 60–120 MB） | **偏重**（~200 MB / 250–500 MB+） | **最重**（Electron + 原生代理 + 云流） |
| **macOS 权限与蓝牙控制力** | **满分**：直调 CoreAudio，Watchdog 与蓝牙重连完全可控 | **极佳**：`cidre` 零开销直调 CoreAudio，能力等同 Swift | **良好**：纯内置 API 省事，但精细控制蓝牙重启/分进程仍需挂 Swift/Rust Sidecar | **偏重**：录屏+辅助功能+部分 Full Disk Access |
| **Windows 蓝牙 + Teams 闭环能力** | ❌ 不支持 Windows | **最佳**：`wasapi-rs` Process Loopback + `IAudioSessionManager2` 探测 + 设备级降级闭环全在 Rust 层掌控 | **纯 JS 版存在结构硬伤**（无法同时解 Teams 与 HFP）；彻底解决仍须引入 Rust/C++ NAPI 插件，丧失纯前端优势 | 海外软件省心；**国产软件完全无原生支持** |
| **国内会议软件支持** | **100% 通用** | **100% 通用** | **100% 通用** | **差**（腾讯/飞书/钉钉仅能手动 Adhoc） |
| **开发成本与推荐场景** | **最低**；若主力只用 Mac，最快 1 周出极简稳态工具 | **中等**；要兼顾 **Mac + Win、低内存常驻、彻底可控** 的长期最优解 | Web 团队想极速出 Mac/通用 MVP 且不介意内存 | 仅适合欧美 B2B SaaS，**个人工具排除** |

---

## 六、诚实边界：当前争议、未知空白与 Day-1 真机门禁清单

技术调研不能掩盖真机不确定性。以下 4 项属于当前公开资料存在分歧或空白的灰区，**在写正式业务代码前，建议花 10–30 分钟在目标真机上跑最小验证脚本逐一拍死**：

1. **【Day-1 头号必测】国内三大桌面会议软件在 Win11 24H2/25H2 下是否声明 `AudioCategory_Communications`？**
   - 公开资料已实锤 New Teams、WhatsApp、8x8 触发 Process Loopback 静音，而 Zoom、Slack、浏览器会议正常；**腾讯会议（`wemeetapp.exe`）、飞书（`Feishu.exe`）、钉钉（`DingTalk.exe`）尚无公开实测报告**。
   - **验证动作**：在 Win11 真机戴 AirPods 依次连入腾讯会议、飞书、钉钉语音，同时运行 `wasapi-rs` 的 `record_application.rs`（Process Loopback）与设备级 Loopback 对照，10 分钟即可实锤哪些需要加入兼容降级名单。
2. **【Day-1 二号必测】macOS 26 `CATapDescription.bundleIDs` 对国内软件 Helper 子进程的覆盖范围**
   - 特别测试钉钉（主 `com.alibaba.DingTalkMac` vs 子 `com.alibaba.DingTalk-Helper`）及飞书/腾讯会议在 macOS 26 上只传主 BundleID 时能否直接录到声音，还是必须继续走 `kAudioHardwarePropertyProcessObjectList` 三层归户展开全部 `AudioObjectID`。
3. **【A/B 实测项】macOS AirPods HFP 模式下 `kAudioSubTapDriftCompensationKey` 是否爆音**
   - 社区对此存在截然相反实测（`CoreAudioTapKit`/`Overheard` 推荐开启，`Soundpane` 实测 AirPods 开启会爆音并建议关闭 + 2048 帧大缓冲）。在真实 Mac + AirPods + 腾讯会议环境下录 10 分钟 A/B 试听即可定案。
4. **【两项系统政策灰区】macOS App Sandbox 兼容性 & `kTCCServiceAudioCapture` 月度重弹**
   - App Sandbox 实测分歧极大（Vanto Sound 2026-11 在 macOS 26.5 SDK 同代码 A/B 必败，Darko Tasevski 在旧配置跑通），且无人证实通过 Mac App Store 审核 → **直接放弃 MAS，按 Developer ID + 公证规划**。
   - Apple 未书面承诺纯音频权限在 macOS 26/27 永久免月度重弹 → **默认保留“录音全静音检测 + 一键引导系统设置重授权”的兜底 UX**。
   - **最低系统基线建议**：直接锁死 **macOS 14.4+** 与 **Windows 10 22H2 (19045)+ / Windows 11**，彻底甩掉老系统（macOS 13 SCK / Win10 老补丁）的历史兼容包袱。
