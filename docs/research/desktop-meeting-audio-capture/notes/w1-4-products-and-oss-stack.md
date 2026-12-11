# 商业产品架构拆解与跨平台开源技术栈审计（截至 2026-12）

> **调研范围**：Track 4 (`[4-products-and-oss-stack]`) —— 主流“无机器人（Botless）”桌面会议笔记商业产品/商用 SDK 架构拆解、跨平台（Swift / Rust / Electron / Tauri）代表性开源库审计与许可证核查、个人桌面会议客户端工程选型对比矩阵。  
> **核查日期**：2026-12-10（所有结论均基于一手 GitHub 源码、`Cargo.toml`/`LICENSE`、官方文档及静态逆向报告核实）。

---

## 核心结论（TL;DR）

1. **商业界普遍放弃“精准只录单个会议进程”，转向“全局系统内录（远端轨）+ 独立麦克风（本端轨）”**：
   - **Granola**、**Hyprnote（现已更名 Anarlog）**、**Meetily**、**Cluely**、**Quill** 在 macOS 上全部默认采集**全局单声道系统音频**（CoreAudio Process Tap 的 `initMonoGlobalTapButExcludeProcesses:@[]`）+ 独立本地麦克风，把“我 vs 对方”做成物理双轨，而不去硬追腾讯会议/Chrome/Zoom 的多进程 PID。
   - **唯一做进程/应用级隔离的两类玩家**：(a) **Krisp** 走老派虚拟声卡（`Krisp Speaker`/`Krisp Microphone`），靠用户在会议软件里手动切设备实现隔离，代价是配置繁琐且与其他虚拟麦冲突；(b) **Recall.ai Desktop SDK** 的 **Raw Media** 模式通过 macOS/Windows 自动化权限 + 重启目标客户端提取分人音视频流，但**只支持 Zoom/Teams/Google Meet，不支持腾讯会议/飞书/钉钉**，且按小时收费（$0.50/小时起）。
2. **2025–2026 跨平台音频采集生态发生三次关键洗牌**：
   - **Electron 39+ 原生免折腾**：Chromium 上游已于 Electron 39 默认启用 macOS 14.2+ CoreAudio Process Tap（Electron 45 已移除旧 SCK 回退开关），不再需要 `electron-audio-loopback` 补丁；**Granola v7.663.2** 甚至因此停用了自研 C++/ObjC 原生模块，直接用 Chromium `getDisplayMedia` + `getUserMedia(echoCancellation: "all")` 搞定双轨与回声消除。
   - **Rust 音频轮子已全面补齐**：macOS 上 `cidre`（MIT）成为 Hyprnote/Anarlog、Meetily、Screenpipe 三大开源项目共同采用的 CoreAudio Tap 事实标准；Windows 上 `wasapi-rs` v0.28.0（MIT）已原生内置进程树级内录 `AudioClient::new_application_loopback_client(pid, include_tree)`；`cpal` v0.17+/0.18+ 也合入了 macOS CoreAudio Tap 全局回环（但会导致 macOS <14.2 链接/运行报错）。
   - **许可证重大变动**：**Screenpipe** 已从早期 MIT 切换为 **Screenpipe Commercial License**（仅限个人非商用，商用必须购买企业授权）；**Hyprnote** 已拆分并更名为 **Anarlog**（`fastrepl/anarlog`），社区客户端与核心音频 crate 采用 **MIT**（仅 `enterprise/` 目录商用闭源），且桌面端已转向原生 Rust **GPUI**；**OBS Studio** 及 `win-capture-audio` 为 **GPL-2.0**，严禁直接拷入闭源商业项目。
3. **针对本仓库（个人戴耳机会议录音 + 国内会议软件）的路线判断**：
   - 若只做 **macOS 个人工具（极速落地、极低内存）**：首选 **Swift 原生**（参考 `AudioCap` / `AudioTee`）或 **Tauri/Rust (`cidre` + `cpal`)**。
   - 若要 **macOS + Windows 双端且想省去自研 AEC/重采样**：**Electron 39+ 原生采集**（效仿 Granola）开发最快；若追求轻量化、无浏览器常驻内存且未来要精细做 Windows Process Loopback（避开蓝牙 HFP 吐零坑），**Tauri 2 + Rust（macOS `cidre` + Windows `wasapi-rs`）** 是综合性价比最高的架构。
   - **不建议接 Recall.ai Desktop SDK**：按时长计费（$0.50/小时）、不支持腾讯会议/飞书/钉钉自动检测，且 Raw Media 需触发重启目标应用，与个人全场景自用定位不符。

---

## 一、主流“无机器人（Botless）”商业产品与商用 SDK 架构拆解

### 1.1 横向对比总览

| 产品 / SDK | 开源 / 许可证 | 桌面框架 | macOS 系统音频底层 API | Windows 系统音频底层 API | 采集粒度 | 会议检测机制 | 双轨 / 说话人分离方式 |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| **Granola** (v7.663.2) | 闭源商业 | **Electron** | Chromium `getDisplayMedia`（底层 **CoreAudio Process Tap**，macOS 13 回退 SCK）；旧版原生 `macos_audio_capture.node` 已休眠 | 浏览器 `getDisplayMedia` 或 `win-v2-native`（Teams 有原生 PCM 注入路径） | **全局系统单声道**（非单进程） | 原生 `ax_meeting_detector.node`（辅助功能）+ `macos_mic_apps_with_devices.node`（麦克风占用）+ 日历 | **物理双单声道**（`mic` + `system` 分两条 WebSocket 送 ASR）；可选后端/本地声纹 `granola-diarizer` |
| **Krisp** | 闭源商业 | 原生客户端 + 虚拟音频驱动 | **虚拟声卡驱动**（`Krisp Microphone` / `Krisp Speaker`）+ 录屏模式需 Screen Recording 权限 | **虚拟音频设备**（驱动层拦截物理设备与会议 App 之间音频） | **仅经由虚拟设备的 App**（靠用户在 Zoom/Teams 内手动切换） | 监测虚拟设备流活跃度 + 会议软件状态 | **天然物理双轨**（虚拟麦=本端，虚拟扬声器=远端），本地 AI 降噪与人声隔离 |
| **Hyprnote → Anarlog** (`fastrepl/anarlog`) | **MIT**（社区版）；`enterprise/` 闭源 | **原生 Rust GPUI**（已从 Tauri 迁移至 `apps/desktop-gpui`） | `cidre` 调用 **CoreAudio Process Tap**（全局单声道） | `wasapi` crate 设备级 Loopback（含每 2 秒轮询自动跟踪非默认通信端点） | **全局系统单声道** | `crates/detect`（监听麦克风占用、活跃应用与日历） | 本地双轨（`cpal` 麦 + Tap/WASAPI 远端）+ `crates/aec` + `crates/pyannote-local` / 云端 Soniox / Deepgram |
| **Meetily** (`Zackriya-Solutions/meetily`) | **MIT**（社区版）；Pro 增值商业 | **Tauri 2 + Rust** | `cidre` 调用 **CoreAudio Process Tap**（全局单声道，`core_audio.rs`） | `cpal`（patched rev `51c3b43`）WASAPI 设备级 Loopback | **全局系统单声道** | 手动启停为主（社区在讨论自动检测与可选 SCK 录屏） | 双轨采集（麦 + 系统）+ `nnnoiseless` 降噪 + `ebur128` 响度归一；Pro 版提供说话人识别 |
| **Cluely** | 闭源商业 | **Electron** + React（透明防录屏浮层） | 系统音频 Loopback + 麦克风（要求勾选 **Microphone** 及 **Screen & System Audio recording** 权限） | 系统音频 Loopback（WASAPI） | **全局系统音频** | 手动点击 “Start Cluely” 为主 | 双轨（本端蓝字 + 对端系统音）实时送 `@deepgram/sdk` / `service.transcribe.cluely.com` |
| **Recall.ai Desktop SDK** | 闭源商用 SDK（$0.50/小时起） | Node.js 原生二进制（官方主推 **Electron**；Tauri 需 Node sidecar） | 本地采集（CoreAudio Tap / SCK / 麦）或 **Raw Media**（自动化权限提取 Zoom/Teams/Chrome 原始流） | 本地采集（WASAPI + Windows Graphics Capture）或 **Raw Media** | **单会议窗口/App 级**（仅 Zoom/Teams/Meet）；其余软件仅支持手动 Adhoc 模式 | 窗口 + **Accessibility API** + 应用状态（不单靠麦克风，避开语音输入法误报） | 本地模式双轨 + 内置 AEC/静音检测 + UI 抓真实参会者姓名；Raw Media 模式直接拿**分参会者独立音轨** |
| **Screenpipe** (`screenpipe/screenpipe`) | **商业限制协议**（个人非商用免费，商用须授权） | **Tauri + Rust** | `cidre`（CoreAudio Tap 探针）+ 自维护 `screenpipe/cpal` 分支（含 macOS VPIO 补丁） | `windows-rs` + `screenpipe/cpal`（含 WASAPI AEC、通信端点检测及按进程排除 `ConfiguredExclusion` 实验） | 默认全局，Windows 端正落地**按 App 排除** | 持续 24/7 录屏录音 + `meeting_processes.rs`（WASAPI 输入会话进程传感） | 输入/输出双设备独立捕获 + Silero VAD v5/v6 + 本地 Whisper/Parakeet/Qwen3-ASR |
| **Circleback** | 闭源商业 | 桌面端（集成 **Recall.ai** 能力） | 麦克风 + 系统音频 + 可选窗口视频 | 麦克风 + 系统音频 + 可选窗口视频 | 系统/会议窗口 | **麦克风占用检测**（触发弹窗或倒计时自动录，麦释放后自动停）+ 日历 Bot 失败自动回退桌面录 | 依赖桌面双轨采集与 Recall.ai 后端管线 |
| **Quill** (`quillmeetings.com`) | 闭源商业 | 桌面端（macOS / Windows） | 麦克风 + 系统音频（支持独立静音麦或系统音） | 麦克风 + 系统音频 | 系统音频 | 日历事件提前 45 秒触发 + 检测 Zoom/Teams/Meet/Slack 通话启动 | 独立麦/系统音双轨，本地/云端转写 |

---

### 1.2 重点产品深度拆解

#### 1. Granola：从原生 CoreAudio C++ 插件“倒车”回归 Chromium 原生采集的范本
基于社区对 **Granola macOS v7.663.2 Universal**（`app.asar` 与 `Contents/Resources/` 原生 Mach-O 二进制）的静态逆向分析（[chaharnishant11/notewell docs/02-transcription.md](https://github.com/chaharnishant11/notewell/blob/claude/granola-reverse-engineer-lqp79l/docs/02-transcription.md)）：
- **现行采集路径（Renderer 进程全包）**：
  - 启动时在 Electron 主进程注入 Chromium 特性开关：macOS ≥ 14 开启 `MacCatapSystemAudioLoopbackCapture` + `MacLoopbackAudioForScreenShare`；macOS 13 开启 `MacSckSystemAudioLoopbackOverride`。
  - **远端轨**：渲染进程调用 `getDisplayMedia({ audio: { sampleRate }, video: false })`，主进程拦截并返回 `loopbackAllDevices`（底层即 CoreAudio Process Tap 全局采集）。
  - **本端轨**：渲染进程调用 `getUserMedia` 并显式传入 **`echoCancellation: { ideal: "all" }`**。大白话讲：让 Chromium 内置的 WebRTC 音频处理引擎拿系统回放流做参考信号，把扬声器漏进麦克风的对方声音抵消掉（即**系统级回声消除**）。
  - **双轨独立上传**：AudioWorklet 将两路分别重采样为 **16 kHz、单声道、100 ms（3,200 字节 PCM16）**，通过 IPC 送回主进程，分别建立**两条独立 WebSocket** 发往 Deepgram Nova-3 / AssemblyAI v3 / 中继服务器。“我 vs 对方”完全由采集拓扑决定，而非事后靠模型硬切。
- **休眠中的旧版原生模块（极具工程参考价值）**：
  - 安装包内仍留有完整编译好的 `native/macos_audio_capture.node`，内部符号实证了 Granola 早期踩过的所有坑：
    1. 用 `CATapDescription initMonoGlobalTapButExcludeProcesses:` 创建全局单声道 Tap（macOS ≥ 14.2）；
    2. 麦克风刻意采用 **AUHAL**（`auou/ahal/appl`），**避开 VoiceProcessingIO（VPIO）**，印证了“同进程 VPIO 与 Tap 冲突”的红线；
    3. 静态链接了 **WebRTC AEC3**（`webrtc::EchoCanceller3::AnalyzeRender` / `ProcessCapture`），并内置 **`OutputDeviceNameIsHeadphones`**（检测 `"AirPods"` 等耳机名自动旁路 AEC，防止戴耳机时过度损伤人声）；
    4. 注册 `IOPMAssertionCreateWithName` 防止录音期间系统休眠；
    5. 会议检测由独立原生模块 `native/ax_meeting_detector.node`（辅助功能）和 `native/macos_mic_apps_with_devices.node`（监听哪些 App 正在用麦）承担。

#### 2. Krisp：虚拟声卡的“精准隔离”与“配置代价”
- 根据 [Krisp 官方帮助文档](https://help.krisp.ai/hc/en-us/articles/4402174576402-How-Krisp-Microphone-and-Krisp-Speaker-work) 与 [AI Note Taker 录制文档（2026-09 更新）](https://help.krisp.ai/hc/en-us/articles/30146816045980-Record-your-meetings-with-Krisp-AI-Note-Taker)：
  - **核心架构**：安装时在 macOS（CoreAudio HAL 虚拟设备）和 Windows 注册 `Krisp Microphone` 与 `Krisp Speaker` 两个**虚拟音频设备**，作为“中间人”串在物理耳机/麦与会议软件之间。
  - **优势**：只有用户手动把麦克风和扬声器设为 Krisp 虚拟设备的会议 App 声音才会经过它，因此**天然具备 App 级隔离、双向本地 AI 降噪与完美物理双轨**，且不依赖 macOS 14.2+ 或 Screen Recording 权限（仅在开启“Screen Recording 录屏模式”时才要求 macOS 录屏权限）。
  - **代价与局限**：(1) 强依赖用户在每个会议软件里手动切输入/输出设备，忘切就录不到对方声音；(2) 官方明确提示**不兼容其他虚拟麦克风**；(3) 需要安装包提权注册系统级虚拟音频驱动，维护和签名成本高。

#### 3. Hyprnote → Anarlog (`fastrepl/anarlog`)：开源界架构演进最激进的标杆
- **更名与拆分（2026 状态）**：原大热开源项目 `fastrepl/hyprnote` 在短暂更名 `char` 后拆分为两个产品——**`anarlog`**（开源本地优先 AI 会议笔记，定位“开源版 Granola”）与 `char`（AI 待办记事本），仓库现位于 [github.com/fastrepl/anarlog](https://github.com/fastrepl/anarlog)（原 `fastrepl/hyprnote` URL 自动重定向）。
- **许可证（已核实 `LICENSING.md`）**：采用**按路径划分的混合许可**——社区客户端（桌面/Web/移动/CLI）及全部 `crates/*`（含音频采集、AEC、检测、转写、存储）均为 **MIT License**；仅 `enterprise/**` 目录采用商业闭源许可。
- **技术栈巨变**：桌面端已不再局限于 Tauri，主桌面应用变为 `apps/desktop-gpui`（Zed 开源的原生 Rust GPU UI 框架 **GPUI**）。
- **一线源码级采集实现（核实 `crates/audio-actual/`）**：
  - **macOS (`speaker/macos.rs`)**：使用 **`cidre` v0.15**，调用 `ca::TapDesc::with_mono_global_tap_excluding_processes(&ns::Array::new())` 创建私有全局单声道 Aggregate Device + Tap，通过无锁环形队列 `ringbuf` + `AtomicWaker` 异步吐出 f32 PCM，支持运行中采样率探针（`sample_rate_probe_counter`）。
  - **Windows (`speaker/windows.rs`)**：使用 **`wasapi` v0.23.0** 做设备级 Loopback，并专门写了一套**每 2 秒轮询非默认输出端点**（连续两次确认 `ENDPOINT_SWITCH_CONFIRMATIONS = 2` 才切换，防系统提示音抖动）的机制，解决 Teams/Zoom 把通话路由到 `eCommunications` 耳机端点而非默认播放设备的问题。
  - **Linux**：直接用 `pipewire` 0.9.2 + `libpulse-binding`。
  - **本地麦与 DSP**：`cpal` 0.17 采麦 + 自建 `crates/aec`、`crates/audio-sync`、`crates/vad`、`crates/pyannote-local`。

#### 4. Meetily (`Zackriya-Solutions/meetily`)：最典型的 Tauri 2 + Rust 开源实现
- **定位与协议**：隐私优先的纯本地会议纪要软件，社区版为 **MIT License**（已核实 `LICENSE.md` 与 `Cargo.toml`），Pro 商业版增加说话人识别、PDF/DOCX 导出和 MCP/Webhook 集成。
- **真实音频采集架构（核实 `frontend/src-tauri/Cargo.toml` 与 `core_audio.rs`）**：
  - **macOS**：直接通过 **`cidre`**（固定 commit `a9587fa`）调用 **CoreAudio Process Tap**（`ca::TapDesc::with_mono_global_tap_excluding_processes(&cidre::ns::Array::new())`），仅需 `NSAudioCaptureUsageDescription`（macOS 14.4+，用户拒绝时静默返回全 0）。
  - **关键避坑实证**：其 `core_audio.rs` 源码注释专门记录了一个经典 Bug——早期在 `AggregateDevice` 里同时放了 `sub_device_list`（默认输出设备）和 `tap_list`（同一设备的 Tap），导致**重复采集与严重回声**；修复方案是 **Aggregate Device 里只放 Tap，不放物理输出子设备**。
  - **Windows / 麦克风**：使用 patched `cpal`（`RustAudio/cpal` rev `51c3b43`）实现跨平台麦采集与 Windows WASAPI 设备级回环；Linux 用 `libpulse-binding` 绕开 `cpal` 仅支持 ALSA 的缺陷。
  - **本地处理**：集成 `nnnoiseless`（RNNoise 神经降噪）、`ebur128` 响度标准化、`silero-rs` VAD、`whisper-rs`（macOS 开 Metal+CoreML）与 ONNX `ort`（Parakeet 本地转写）。

#### 5. Cluely：官方商业版 vs 开源克隆体的区别
- **官方商业版 Cluely**（2025 年以“面试防检测 AI 浮层”走红，2026 年已转型 AI 会议纪要）：
  - 根据安全研究机构 Hacktron 的 [Electron 漏洞拆解报告](https://www.hacktron.ai/blog/hacking-cluely) 与 [Cluely 官方音频排障文档](https://docs.cluely.com/debugging/audio)：官方客户端是 **Electron + React**，通过隐藏任务栏/Mission Control 及防截屏窗口属性实现隐身浮层；前端集成 `@deepgram/sdk`，连向 `service.transcribe.cluely.com`。
  - **音频与权限**：官方文档明确要求用户在 macOS 上开启 **Microphone** 与 **Screen & System Audio recording** 权限，且要求系统“声音”设置中的输入/输出设备与会议软件一致——说明其采用标准**全局系统音频回环 + 麦克风双轨**（本端在转录窗中以蓝色区分），并未做单进程隔离。
- **注意区分开源克隆项目**：GitHub 上搜索 Cluely 常出现 `evinjohnn/natively-cluely-ai-assistant`、`Prat011/free-cluely` 等第三方开源仿制品（例如 Natively 采用 Electron 33 + Rust **NAPI-RS** `natively-audio` 模块调用 CoreAudio/SCK + 128KB 无锁环形缓冲），它们属于开源参考架构，**不代表 Cluely 官方源码**。

#### 6. Recall.ai Desktop Recording SDK：最强的商业基础设施及其硬边界
- **定界与核心卖点**（[官方文档](https://docs.recall.ai/docs/desktop-sdk)、[对比文档](https://docs.recall.ai/docs/desktop-recording-sdk-vs-native-and-cross-platform-apis)、[Raw Media 文档](https://docs.recall.ai/docs/desktop-recording-sdk-raw-media)）：
  - 提供 npm 包 `@recallai/desktop-sdk`（`setup.js` 下载平台原生二进制），**官方推荐 Electron**；Tauri/原生应用需通过 **Node.js Sidecar** 集成，官方明确不建议直接调底层二进制。
  - **系统要求**：macOS 13.0+ **仅限 Apple Silicon（不支持 Intel Mac）**；Windows 10 build 1803+（仅 64 位）。
  - **底层原理（双模式）**：
    1. **本地捕获模式（Local Capture）**：结合 OS 级音视频捕获（macOS SCK/CoreAudio + 麦；Windows WASAPI + Windows Graphics Capture）、内置 AEC、**会议内静音状态检测**（用户在 Zoom/Teams 点静音后自动停录麦，防止私聊泄露）、音画/双轨时钟防漂移对齐；并通过 **Accessibility API** 抓取会议窗口、真实参会者姓名（输出 `"John Smith"` 而非 `"Speaker 1"`）与参会/离会事件。
    2. **Raw Media 模式（核心黑科技）**：开启后直接获取**分参会者独立音轨与高清视频/共享屏幕**，CPU/内存大幅降低，且窗口被遮挡/切桌面也不丢画面。代价是需要申请平台专属自动化权限——`teams-automation`、`browser-automation`（Chrome/Arc/Brave/Comet/Dia/Edge）、`zoom-raw-media`——且**首次配置必须重启目标会议软件或浏览器**，且必须在入会前完成授权。
- **支持的会议软件清单（对国内用户的致命短板）**：
  - 官方原生支持且自动检测的仅限：**Zoom（桌面，macOS 含 Chrome/Chromium）**、**Microsoft Teams（桌面，macOS 含 Chrome/Chromium）**、**Google Meet（Chrome/Safari/Edge 等）**、**Slack Desktop（仅 macOS 音频）**。
  - **明确不支持腾讯会议、飞书/Lark、钉钉、微信语音**。对于不在列表中的软件，只能走 **Adhoc / In-Person 模式**——失去自动开会检测、无法获取参会者姓名，需要开发者自己写手动启停 UI。
- **收费模式**（[Recall.ai Pricing](https://www.recall.ai/pricing)）：
  - Pay As You Go：前 5 小时免费，之后 **$0.50 / 小时**（按秒计费，不限参会人数；Meeting Bot 与 Desktop SDK 同价）。
  - Startup 计划：早期创业公司前 10,000 小时可申请 **$0.25 / 小时**；量大可谈企业阶梯价。
  - 注意文档特别声明：**Desktop SDK Raw Media 按 Meeting Bot 费率计费**（Pay As You Go 同为 $0.50/hr，但大客户合同价可能与纯本地 DSDK 不同）。
- **权限代价**：macOS 需按需申请 `microphone`、`screen-recording`、`accessibility`；若要拉取 Safari Meet 或 Teams（非 Raw Media）会议链接，甚至需要 **`full-disk-access`** 权限！Windows 无系统权限弹窗，但 Raw Media 权限状态 SDK 不会持久化，需宿主 App 自行保存并在每次启动重申。

#### 7. 补充标杆：Screenpipe、Circleback、Quill
- **Screenpipe (`screenpipe/screenpipe`, 18K+ stars)**：24/7 全天候录屏+录音框架（Tauri + Rust）。2026 年代码显示其音频层维护了自有 `screenpipe/cpal` 分支（含 Windows WASAPI AEC 和 macOS VPIO 补丁），同时在 macOS 引入了 `cidre` 做 CoreAudio Tap 探针（甚至专门写了 `examples/bt_reopen_probe.rs` 诊断 **AirPods 开麦闪烁/断流**），在 Windows 上通过 `windows-rs` 做 `eCommunications` 通信端点识别与 `examples/exclusion_probe.rs`（**Windows 按进程排除系统音频**，避开录进特定 App）。**合规红线**：2026 年其根目录 `LICENSE.md` 已改为 **Screenpipe Commercial License**，商用（含公司内部 5 人以上或二次编译商用）必须付费授权。
- **Circleback**：Recall.ai 的官方背书客户（[Recall.ai 2026-11 博客实证](https://www.recall.ai/blog/windows-wasapi)）。混合架构：优先尝试 Bot 入会，被拒或关闭 Bot 时回退桌面无机器人录制；桌面端靠**检测麦克风占用**自动弹出通知或倒计时开录，麦空闲后自动停录。
- **Quill (`quillmeetings.com`)**：支持日历提前 45 秒提醒 + 检测 Zoom/Teams/Meet/Slack 通话启动，提供“Live Meeting Bar”独立静音麦克风或系统音频，用户 5 分钟未点确认会自动丢弃缓存录音。

---

## 二、跨平台开源技术栈与代表性代码库审计（截至 2026-12）

### 2.1 开源轮子全景与许可证审计表

| 生态 | 仓库 / Crate / 包名 | 活跃度与版本（截至 2026-12） | 开源协议 | 底层 API 能力 | 精准分进程支持？ | 商用风险与核心坑点 |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| **Swift / macOS** | [insidegui/AudioCap](https://github.com/insidegui/AudioCap) | 514★，macOS 14.4+ 教学参考标杆 | **BSD-2-Clause** | CoreAudio Process Tap (`CATapDescription` + `AudioHardwareCreateProcessTap`) | **支持**（单 PID 转 `AudioObjectID`） | 商用友好。权限检查用到了私有 TCC API（带编译开关可关；关掉后首次开录触发系统弹窗）。需手写 `NSAudioCaptureUsageDescription`。 |
| **Swift / macOS** | [makeusabrew/audiotee](https://github.com/makeusabrew/audiotee) & `AudioTee.js` | 95★（2025-06 创建，活跃），~600KB 通用二进制 | **MIT** | CoreAudio Process Tap（macOS 14.2+），CLI 管道输出 PCM 到 `stdout` | **支持**（`--include-processes` / `--exclude-processes` PID 列表） | 商用友好。**API 仍标注不稳定**；仅支持默认输出设备；传未在发声的 PID 会转 AudioObject 失败退出；做采样率转换时会强制降为 16-bit PCM；无预检 TCC 逻辑，iTerm 等终端宿主可能不弹窗。 |
| **Rust / macOS** | [yury/cidre](https://github.com/yury/cidre) | 226★（3,778+ commits，高活跃，v0.15~0.30+） | **MIT** | 零开销 Rust Apple 框架绑定：CoreAudio Tap、AVFoundation、CoreMedia、AX、IOKit | **支持**（完整封装 `ca::TapDesc` 包含/排除进程数组） | **目前 Rust 生态 macOS 会议录音的事实标准**（Anarlog、Meetily、Screenpipe 全在用）。作者定位偏“个人研究+自研推流 App”，API 变更快（Anarlog 用 v0.15，Meetily/Screenpipe 均锁 git commit），文档较少，需对照 Apple SDK 读源码。 |
| **Rust / macOS** | [doom-fish/screencapturekit-rs](https://github.com/doom-fish/screencapturekit-rs) (`screencapturekit`) | v12.0.1（2026-12-02 发布，418 万次下载） | **MIT OR Apache-2.0** | Safe Rust 绑定 Apple ScreenCaptureKit（支持 `macos_13_0` 至 `macos_26_0`，15.0+ 含麦） | **支持**（按 `SCContentFilter` 窗口/App 过滤） | 商用友好、维护极好。但本质仍是 **SCK**：(1) 必须申请 **Screen & System Audio Recording** 权限（常需重启 App）；(2) 触发顶部紫色录屏指示器（且悬停能看到画面缩略图）；(3) 绑定应用实例，重启目标 App 后音轨丢失。 |
| **Rust / 跨平台** | [RustAudio/cpal](https://github.com/RustAudio/cpal) | v0.17.x / v0.18.x（2026 活跃） | **Apache-2.0** | 跨平台音频 I/O：已内置 Windows 设备级 WASAPI Loopback（PR #339）及 **macOS CoreAudio Tap 全局回环**（v0.17+） | **不支持单进程**（仅设备级/全局回环） | 商用友好。**两大坑**：(1) v0.17+/0.18+ 硬链接 `_AudioHardwareCreateProcessTap`，导致 macOS < 14.2 编译或运行直接报 `Symbol not found`（[Issue #1241](https://github.com/RustAudio/cpal/issues/1241)），且在 macOS ≤ 14.6 有静默无声 Issue（[#1030](https://github.com/RustAudio/cpal/issues/1030)）；(2) Windows 仍是设备级 Loopback，蓝牙 HFP 通话下有静默吐零风险，不支持 Process Loopback。 |
| **Rust / Windows** | [HEnquist/wasapi-rs](https://github.com/HEnquist/wasapi-rs) | v0.28.0（2026 活跃，Rust 2024，依赖 `windows` 0.62.2） | **MIT** | Safe Rust WASAPI 全能力：设备级 Loopback + **原生应用/进程树 Loopback** | **原生支持！** `AudioClient::new_application_loopback_client(pid, include_tree)` | **Windows 端 Rust 最优解**（商用友好）。自带 [`examples/record_application.rs`](https://github.com/HEnquist/wasapi-rs/blob/master/examples/record_application.rs) 演示按进程树录单个应用，也支持 `AudioClient::from_iaudioclient` 桥接自定义 `ActivateAudioInterfaceAsync`。需 Win10 20348+ / Win11。 |
| **Electron / JS** | [alectrocute/electron-audio-loopback](https://github.com/alectrocute/electron-audio-loopback) | 120★（2025-06 创建） | **MIT** | 给 Electron 31–38 注入 Chromium flags，通过 `getDisplayMedia` 录全局系统音 | **不支持单进程** | 商用友好，但**历史使命已终结**：作者 README 明写 **Electron ≥ 39 不再需要此包**。旧方案在 macOS 仍触发 Screen Recording 权限与紫色录屏图标。 |
| **Electron 原生** | Electron `desktopCapturer`（**Electron 39–45**） | Electron 39+（2026-02 PR #49717 合入并回溯 39/40/41） | **MIT** | macOS 14.2+ 默认切到 **CoreAudio Tap API**；Windows 走 Chromium WASAPI Loopback | **不支持单进程**（全局系统音） | **重大坑点**（[官方文档](https://www.electronjs.org/docs/latest/api/desktop-capturer)）：(1) 必须配 `NSAudioCaptureUsageDescription`；(2) 若权限被拒，**JS 侧不抛任何错误**，仅吐出 `ended` 状态的音轨；(3) Electron 45 已移除回退到 SCK 的 `MacCatapLoopbackAudioForScreenShare` flag；(4) 音轨在 Renderer 里是 `MediaStream`，拿 PCM 必须写 AudioWorklet + IPC 传回主进程。 |
| **C/C++ 参考** | **OBS Studio** (`plugins/win-wasapi` / `bozbez/win-capture-audio` & `plugins/mac-capture`) | 工业级标杆（OBS 28+ 已合入主线） | **GPL-2.0**（⚠️ 传染性！） | Windows：`ActivateAudioInterfaceAsync` + `AUDIOCLIENT_PROCESS_LOOPBACK_PARAMS`；macOS：ScreenCaptureKit（丢弃视频帧） | **支持**（Windows 按进程树；macOS 按 SCK 应用/窗口） | **严禁直接复制代码进闭源/MIT 商业软件！仅可阅读思路。** 已知工程坑点详见 2.2 节。 |

*(注：Python 生态另有 `capture-system-or-process-audio` 等封装，底层同为 Windows Process Loopback / macOS Tap，不作为桌面客户端主力栈展开。)*

---

### 2.2 关键技术栈细节与真实工程坑点

#### 1. Electron 原生 vs AudioTee.js Sidecar vs Rust NAPI-RS 桥接
在 Electron 中做 macOS/Windows 录音，目前社区分化出三条成熟模式：
- **模式 A：纯 Electron 39+ `desktopCapturer` / `getDisplayMedia`（Granola 现行方案）**
  - **优点**：零原生二进制打包与签名开销，macOS/Windows/Linux 一套 JS 代码；在 Renderer 里直接白嫖 Chromium 的 `echoCancellation: "all"` 系统级回声消除和重采样。
  - **缺点**：(1) 仍是全局回环，无法按单进程过滤；(2) Windows 下走 Chromium post-mixer 回环，录音音量会随系统扬声器音量联动（关静音就录不到声音），而 macOS CoreAudio Tap 是 pre-mixer 独立于音量；(3) 音频在渲染进程中流转，需自行处理 AudioWorklet 打包（CSP/Blob URL 坑）与跨进程 IPC；(4) 权限被拒静默吐 `ended` 音轨，必须额外做活跃度检测。
- **模式 B：Electron 主进程 Spawn 轻量 Swift Sidecar（`AudioTee.js` 模式）**
  - **优点**：只申请 macOS “仅系统音频录制”权限（`System Audio Recording Only`），**无需重启 App、不弹出紫色录屏指示灯**；`stdout` 直接输出 16kHz PCM 到主进程，无渲染进程/IPC 开销；通用二进制仅 ~600KB，且支持 `--include-processes` / `--exclude-processes` 按 PID 过滤。
  - **缺点**：仅覆盖 macOS 14.2+（Windows 需另配 WASAPI 模块）；打包时需配置 `asarUnpack`、代码签名与 Hardened Runtime / Library Validation entitlements。
- **模式 C：Electron + Rust NAPI-RS Native Addon（如开源 `natively-cluely-ai-assistant`）**
  - **优点**：通过 `napi-rs` 将 Rust 的 `cidre`（macOS）与 `wasapi-rs`（Windows）编译为 `.node` 原生模块，进程内共享无锁环形缓冲，性能最高、双端统一在 Rust 层处理。
  - **缺点**：维护 JS + Rust + Electron ABI/多架构 CI 构建链（macOS arm64/x64 + Win x64/arm64），复杂度明显高于纯 Tauri。

#### 2. OBS Studio 源码揭示的“单进程定向内录”经典大坑
OBS Studio 是目前唯一在真实千万级用户环境下长期运行“应用级定向内录”的开源软件，其 Issue 记录直接暴露了精准按 App 录的现实代价：
1. **macOS 应用重启即永久失声（[obs-studio#9144](https://github.com/obsproject/obs-studio/issues/9144)）**：OBS 维护者 `PatTheMav` 确认，macOS ScreenCaptureKit（以及 CoreAudio Process Tap 的 PID 模型）绑定的是**特定进程实例**而非稳定的 Bundle ID。一旦目标软件退出重启（或会议子进程重建），既有捕获句柄不会自动恢复，必须由宿主程序监听进程生命周期并主动重建流。
2. **macOS SCK 无法仅靠“仅系统音频录制”权限工作（[obs-studio#10401](https://github.com/obsproject/obs-studio/issues/10401)）**：OBS 团队明确回复，OBS macOS 应用音频捕获本质是“开 SCK 录屏然后丢弃视频帧”，因此永远触发完整录屏权限与菜单栏屏幕共享缩略图；想用干净的 Audio-Only 权限必须彻底重写为 CoreAudio `CATapDescription`。
3. **Windows 进程树捕获误伤子进程（[obs-studio#9669](https://github.com/obsproject/obs-studio/issues/9669)）**：OBS `plugins/win-wasapi/win-wasapi.cpp` 硬编码了 `PROCESS_LOOPBACK_MODE_INCLUDE_TARGET_PROCESS_TREE`。如果某父进程拉起了其他发声软件（甚至拉起录音软件本身！），就会把子进程声音全卷进去形成串音或回授。反之，如果不含进程树，Chromium/Electron 类会议软件（渲染/音频 Utility 子进程独立发声）又会完全录不到声音。
4. **Windows 版本底线**：`bozbez/win-capture-audio` 与微软文档指出，`AUDIOCLIENT_PROCESS_LOOPBACK_PARAMS` 需 Windows 10 2004（实测稳定需 Server 2022 / Build 20348+ 或 Win11），老版 Win10 补丁不全会静默无音频。

---

## 三、个人桌面会议录音客户端工程选型对比矩阵

围绕本仓库的核心场景——**个人桌面会议录音与 AI 纪要客户端（核心覆盖 macOS，可选支持 Windows；戴 AirPods/蓝牙/有线耳机开会是默认前提；需要支持腾讯会议、飞书、钉钉、Zoom、浏览器会议；低资源占用、免折腾权限）**，对比四条主流技术路线：

| 评估维度 | 方案 1：Swift 原生（macOS 专属） | 方案 2：Tauri 2 + Rust（推荐跨平台主力） | 方案 3：Electron 39+（内置采集 / Sidecar） | 方案 4：集成 Recall.ai Desktop SDK |
| :--- | :--- | :--- | :--- | :--- |
| **定位与代表案例** | `AudioCap`、`AudioTee`、Mac 原生小工具 | **Meetily**、**Anarlog**（早期 Tauri，现 GPUI） | **Granola**、**Cluely** | **Circleback**、Fireflies 等 B2B SaaS |
| **开发成本（MVP 到稳定）** | **最低**（仅 Mac，直调 CoreAudio/AVFoundation，无 FFI 胶水） | **中等**（Rust 写双端底层 + Web 前端写 UI；`cidre` 和 `wasapi-rs` 均有成熟模板可抄） | **低–中**（纯 Electron 39+ 最快；若加蓝牙/Win 进程级控制需写原生插件） | **极低**（10 行 JS 接入），但**仅限海外主流会议** |
| **安装包体 & 常驻内存** | **极优**（~5–15 MB，常驻 30–60 MB） | **优秀**（~15–30 MB，常驻 60–120 MB，系统 WebView） | **较重**（~150–250 MB，常驻 250–500 MB+，内置 Chromium） | **最重**（Electron + Recall 原生二进制 + 后台上传） |
| **macOS 权限体验** | **最佳**：CoreAudio Tap 仅需 Audio-Only 权限，不重启、无紫灯 | **最佳**：`cidre` 调 CoreAudio Tap，同 Swift 原生体验 | **良好（39+）**：默认走 CoreAudio Tap；但 14.2 以下无兜底，权限被拒静默无错需自检 | **较重**：需麦克风+录屏+辅助功能；Raw Media 需自动化权限并重启目标 App |
| **Windows 蓝牙 HFP 兼容性** | ❌ 不支持 Windows | **最佳**：`wasapi-rs` v0.28 原生支持 `new_application_loopback_client`（Process Loopback），可彻底避开设备级 Loopback 在蓝牙 HFP 下吐全 0 的死坑，且免驱动免管理员权限 | **中等**：Chromium 默认设备级 Loopback，受音量联动且蓝牙 HFP 易踩坑，彻底解决仍需引入 Rust/C++ NAPI 插件 | **高（海外软件）**：SDK 内部已处理部分设备切换与 AEC，但国内软件无法自动触发 |
| **戴耳机物理双轨 & 降噪** | **极佳**：Tap（远端）+ AUHAL/AVAudioEngine（本端），绝不开 VPIO | **极佳**：macOS `cidre` + `cpal`；Win `wasapi-rs` 进程/排除模式 + 麦；可复用 `ringbuf` / `rubato` / `nnnoiseless` | **极佳**：Renderer 直接白嫖 Chromium `echoCancellation: "all"`，戴耳机可按设备名旁路 AEC（学 Granola） | **黑盒托管**：自动双轨对齐与静音检测，但流必须先过 Recall.ai 云端上传 |
| **国内会议软件支持度（腾讯会议/飞书/钉钉）** | **100% 通用**（全局 Tap 或按 BundleID 过滤均可） | **100% 通用**（全局 Tap + 可选排除音乐 App，或 Win 进程树捕获） | **100% 通用**（全局 Loopback 覆盖一切软件） | **差**：不支持自动检测、无参会者姓名、无 Raw Media，仅能退化为手动 Adhoc 录音 |
| **开源协议与商业成本** | 完全自主（MIT/BSD 参考） | 完全自主（`cidre`/`wasapi-rs`/`Meetily`/`Anarlog` 社区层均 **MIT**，`cpal` **Apache-2.0**） | 完全自主（Electron **MIT**） | **持续按时付费（$0.50/hr）** + 供应商锁定 + 隐私数据经第三方云中转 |
| **最适合场景** | 只用 Mac 的个人极简后台录音频守护进程 | **长远最优解**：个人兼顾 Mac + Win、低内存常驻、且要彻底攻克蓝牙耳机/进程级过滤 | Web 团队想 1 周内出跨平台 MVP、不介意常驻内存、暂接受全局回环 | 面向欧美市场的 B2B 会议 SaaS，急需“拿真实参会者姓名 + 录会议视频” |

### 实操建议（结合本仓库路线 B 规划）
1. **不要一开始就死磕“白名单只录单个会议进程”**：
   - Granola、Anarlog、Meetily 全部用实战证明了**“全局系统单声道 Tap + 独立麦克风”**在稳定性和跨会议软件兼容性上完胜单进程白名单（尤其是腾讯会议、Electron 飞书/钉钉这类多子进程架构，以及频繁重启/切浏览器的场景）。
   - 如果实在想排除 Spotify / QQ 音乐 / 网易云音乐等背景干扰，**“全局捕获 + 黑名单排除（`excludeProcesses` / Windows `EXCLUDE_TARGET_PROCESS_TREE`）”**远比白名单追踪会议主/子进程健壮。
2. **技术栈落地建议**：
   - **若你主力机器是 Mac，想最快跑通路线 B 验证端到端流水线**：直接用 **Swift**（或 Tauri 2 + `cidre`）做一个菜单栏常驻小工具，参考 `AudioCap` / `Meetily (core_audio.rs)` 的“仅 Tap 不加物理输出子设备”写法 + Raw AUHAL/cpal 采麦（严禁 VPIO）+ Buffer Stall Watchdog（防 AirPods 切换 HFP 静默断流），输出物理双声道 WAV/PCM 对接通用后端。
   - **若需要同步支持 Windows 且兼顾蓝牙耳机稳定性**：直接上 **Tauri 2 + Rust**，macOS 用 `cidre`（MIT），Windows 用 **`wasapi-rs` v0.28.0（MIT）** 的 `AudioClient::new_application_loopback_client`（对目标会议进程树或反向排除模式），**不要直接依赖 `cpal` 做 Windows 蓝牙会议回环**。
   - **严守合规底线**：代码参考仅限 **MIT / Apache-2.0 / BSD-2-Clause** 项目（`Anarlog` 非 enterprise 目录、`Meetily`、`AudioCap`、`AudioTee`、`cidre`、`wasapi-rs`、`screencapturekit-rs`）；**切勿**复制 **OBS Studio / `win-capture-audio`（GPL-2.0）** 或 **Screenpipe（2026 Commercial License）** 的源码到自有商业项目中。

---

## 四、信息分歧、勘误记录与待核查问题（Open Questions）

1. **已核实勘误（避免被过时资料误导）**：
   - **Meetily macOS 底层**：有社区 Issue（[#544](https://github.com/Zackriya-Solutions/meetily/issues/544)）误称其 `core_audio.rs` 走 ScreenCaptureKit，但直接查阅主干源码 [core_audio.rs](https://raw.githubusercontent.com/Zackriya-Solutions/meetily/main/frontend/src-tauri/src/audio/capture/core_audio.rs) 确认其真实调用的是 `cidre` 的 **CoreAudio Process Tap**（`ca::TapDesc::with_mono_global_tap_excluding_processes`）。
   - **Hyprnote 品牌与协议**：早期网络资料仍称 `Hyprnote` 为 Tauri + GPL-3.0，但截至 2026-12，其已更名 **`fastrepl/anarlog`**，桌面主力转向 **GPUI**，社区版与音频底层 crate 已确认为 **MIT**（`LICENSING.md`）。
   - **Screenpipe 协议**：早期网络文章仍标注其为 MIT 开源，但截至 2026-12，其 `LICENSE.md` 已变更为 **Screenpipe Commercial License**（仅限个人非商用免费）。
   - **Electron macOS 音频采集**：大量 2025 年博客仍强调必须安装 `electron-audio-loopback` 并承受 Screen Recording 弹窗，但 **Electron 39+**（PR #49717）已上游默认切换至 CoreAudio Tap API。
2. **尚待后续波次或实机验证的问题**：
   - **Electron 39–45 纯音频采集权限实测**：Electron 39+ 虽然底层切到 CoreAudio Tap，但在 `getDisplayMedia` 仍要求 `video: true`（或主进程特制 `loopbackAllDevices`）的模式下，macOS 15 / macOS 26 是否仍会弹出“录屏+系统音频”双权限框？Granola v7.663.2 在主进程返回 `loopbackAllDevices` 绕开了视频轨，但标准 Electron 公开 API 的具体权限弹窗行为建议在真机实测确认。
   - **Windows `wasapi-rs` 进程排除模式（`EXCLUDE_TARGET_PROCESS_TREE`）**：`wasapi-rs` v0.28.0 已暴露 `new_application_loopback_client(pid, include_tree)`（对应 `INCLUDE` 模式），若要实现“录全系统但排除自身/音乐 App”的 `EXCLUDE` 模式（类似 Screenpipe 的 `exclusion_probe.rs`），需确认是否需要直接通过 `windows-rs` 调用 `ActivateAudioInterfaceAsync` 再用 `AudioClient::from_iaudioclient` 包装。
   - **macOS `cidre` 在 AirPods HFP 切换时的重连稳定性**：Anarlog 的 `speaker/macos.rs` 内置了 `sample_rate_probe_counter` 探测采样率变化，Screenpipe 专门写了 `bt_reopen_probe.rs` 排查 AirPods 开麦闪烁；在 AirPods 双向语音（16kHz/24kHz HFP）与听歌（48kHz A2DP）切换瞬间，`cidre` Tap 句柄是否需要销毁重建，需结合 Track 3（蓝牙与权限专题）交叉核实。

---

## 参考来源索引

- Granola v7.663.2 静态逆向分析：[chaharnishant11/notewell — docs/02-transcription.md](https://github.com/chaharnishant11/notewell/blob/claude/granola-reverse-engineer-lqp79l/docs/02-transcription.md)
- Recall.ai Desktop Recording SDK 官方文档：[Overview](https://docs.recall.ai/docs/desktop-sdk) · [Supported Platforms](https://docs.recall.ai/docs/dsdk-supported-platforms) · [Raw Media](https://docs.recall.ai/docs/desktop-recording-sdk-raw-media) · [vs Native APIs](https://docs.recall.ai/docs/desktop-recording-sdk-vs-native-and-cross-platform-apis) · [Pricing](https://www.recall.ai/pricing) · [Windows WASAPI Blog (2026-11)](https://www.recall.ai/blog/windows-wasapi)
- Krisp 官方文档：[How Krisp Microphone and Krisp Speaker work](https://help.krisp.ai/hc/en-us/articles/4402174576402-How-Krisp-Microphone-and-Krisp-Speaker-work) · [Record your meetings with Krisp AI Note Taker (2026-09)](https://help.krisp.ai/hc/en-us/articles/30146816045980-Record-your-meetings-with-Krisp-AI-Note-Taker)
- Hyprnote / Anarlog 一手源码：[fastrepl/anarlog](https://github.com/fastrepl/anarlog) · [LICENSING.md](https://github.com/fastrepl/anarlog/blob/main/LICENSING.md) · [speaker/macos.rs](https://raw.githubusercontent.com/fastrepl/anarlog/main/crates/audio-actual/src/speaker/macos.rs) · [speaker/windows.rs](https://raw.githubusercontent.com/fastrepl/anarlog/main/crates/audio-actual/src/speaker/windows.rs)
- Meetily 一手源码：[Zackriya-Solutions/meetily](https://github.com/Zackriya-Solutions/meetily) · [LICENSE.md](https://raw.githubusercontent.com/Zackriya-Solutions/meetily/main/LICENSE.md) · [Cargo.toml](https://raw.githubusercontent.com/Zackriya-Solutions/meetily/main/frontend/src-tauri/Cargo.toml) · [core_audio.rs](https://raw.githubusercontent.com/Zackriya-Solutions/meetily/main/frontend/src-tauri/src/audio/capture/core_audio.rs)
- Cluely 技术资料：[Cluely Audio Debugging Docs](https://docs.cluely.com/debugging/audio) · [Hacktron: Turning Cluely into Malware](https://www.hacktron.ai/blog/hacking-cluely) · [DeepWiki: natively-cluely-ai-assistant](https://deepwiki.com/evinjohnn/natively-cluely-ai-assistant)
- Screenpipe 一手源码与许可：[screenpipe/screenpipe LICENSE.md](https://raw.githubusercontent.com/mediar-ai/screenpipe/main/LICENSE.md) · [screenpipe-audio/Cargo.toml](https://raw.githubusercontent.com/mediar-ai/screenpipe/main/crates/screenpipe-audio/Cargo.toml)
- Circleback & Quill 官方文档：[Circleback Desktop App](https://circleback.ai/docs/support/recording/desktop-app/record-meetings-with-the-desktop-app) · [Quill Recording Meetings](https://www.quillmeetings.com/docs/recording-meetings)
- 开源音频基础库与 Electron/OBS 源码：[insidegui/AudioCap](https://github.com/insidegui/AudioCap) · [makeusabrew/audiotee](https://github.com/makeusabrew/audiotee) · [Strongly Typed: Recording system audio in Electron on macOS (2025-10)](https://stronglytyped.uk/articles/recording-system-audio-electron-macos-approaches) · [alectrocute/electron-audio-loopback](https://github.com/alectrocute/electron-audio-loopback) · [Electron desktopCapturer Docs](https://www.electronjs.org/docs/latest/api/desktop-capturer) · [electron/electron#49717](https://github.com/electron/electron/pull/49717) · [yury/cidre](https://github.com/yury/cidre) · [doom-fish/screencapturekit-rs (v12.0.1)](https://crates.io/crates/screencapturekit) · [HEnquist/wasapi-rs](https://github.com/HEnquist/wasapi-rs) · [wasapi-rs record_application.rs](https://raw.githubusercontent.com/HEnquist/wasapi-rs/master/examples/record_application.rs) · [RustAudio/cpal#1241](https://github.com/RustAudio/cpal/issues/1241) · [bozbez/win-capture-audio](https://github.com/bozbez/win-capture-audio) · [obs-studio#9144](https://github.com/obsproject/obs-studio/issues/9144) · [obs-studio#9669](https://github.com/obsproject/obs-studio/issues/9669) · [obs-studio#10401](https://github.com/obsproject/obs-studio/issues/10401)
