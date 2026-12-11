# 独立核查与勘误备忘录（Verification Memo）

> **核查对象**：`2026-12-10-desktop-meeting-audio-capture` 全部四份 Wave 1 调研笔记（`w1-1` 至 `w1-4`）  
> **核查日期**：2026-12-10  
> **核查方式**：交叉比对四份笔记的内部一致性 + 针对高影响论断、上游源码、官方文档、许可证文本与 2026 年最新 Issue 执行独立在线核验（原始检索与抓取归档于 `raw/verify-batch1`～`verify-batch4`）。

---

## 一、总体结论

四份 Wave 1 调研笔记整体质量**极高**，核心工程发现（包括 Windows Process Loopback 静默丢弃 `AudioCategory_Communications`、macOS 26 HAL 监听器失效 Bug、Electron 39/45 切换 CoreAudio Tap、开源协议变更与商业定价）均经受住了一手源核验。

但独立核查发现了 **5 处实质性错误、跨笔记矛盾或已过时细节**，以及 **4 项存在争议/单一信源的边界结论**，必须在最终综合报告中显式修正与拉齐：

1. **纠偏（`w1-4` 错，`w1-1` 对）**：CoreAudio Process Tap **并非“无紫灯”**——它只是不触发 ScreenCaptureKit 的“带桌面缩略图的紫色录屏/屏幕共享状态”且不屏蔽通知横幅，但 **macOS 仍会在菜单栏显示紫色系统录音隐私指示点**。
2. **源码级新发现（纠正 `w1-4` 遗留疑问 + 揭露上游文档 Bug）**：Rust `wasapi-rs` 的 `AudioClient::new_application_loopback_client(pid, false)` **已经原生支持 `EXCLUDE_TARGET_PROCESS_TREE`**（无需退回原始 `windows-rs`），反倒是 `wasapi-rs` 上游自己的注释把 `false` 写错成了“只录单进程”。
3. **跨笔记关键断层（`w1-4` 遗漏 `w1-2`/`w1-3` 的 Teams 致命大雷，且 `w1-3` 忽略了蓝牙 HFP 电平表失明）**：`w1-4` 把 `wasapi-rs` Process Loopback 和 Electron 39+ 推荐为 Windows 端完美方案，却未计入 `AudioCategory_Communications`（New Teams 桌面端）被 Process Loopback 静默归零的 OS 级硬伤；同时 `w1-3` 提出的 `IAudioMeterInformation` 静音降级触发器在 Win11 蓝牙 HFP 下会失明，必须与 `w1-2` 提出的 `AudioSessionStateActive` 联合使用。
4. **状态更新（`w1-2` 遗漏上游已修复进展）**：`RustAudio/cpal#1200`（Win11 24H2/25H2 麦克风开 `AUTOCONVERTPCM` 衰减 `-82 dB`）**确凿无误**，但上游 `cpal` 已在 **2026-05-16 通过 PR #1201（及后续 #1204）修复并关闭**；自写原生 WASAPI 仍需严禁该标志，而新版 `cpal` 已绕开该回归。
5. **代码范本与细节勘误**：`w1-4` 称“Windows Chromium 回环必随系统静音无声”属于以偏概全（Win11 24H2 默认采点为 Pre-volume/Pre-mute）；`w1-4` 推荐参考的 `Meetily` `core_audio.rs` 虽验证了“省略 `sub_device_list`”，但其源码同时存在 `tap_auto_start = true` 和在硬实时 `audio_proc` 内加阻塞 `Mutex` 锁两处反模式，切勿整段照抄。

---

## 二、经一手源独立复核确认的核心高影响结论

以下高影响、易被质疑或属 2026 年最新变化的关键论断，均已通过直接抓取一手官方文档/源码/Issue 原文确认属实：

| 核查项 | 涉及笔记 | 核验状态 | 一手验证依据 |
|---|---|---|---|
| **Windows WASAPI Process Loopback 静默丢弃 `AudioCategory_Communications` 流（Teams 桌面端人声 `-∞ dBFS`）** | `w1-2`, `w1-3` | ✅ **完全证实** | 直查 [`crbug.com/590725417`](https://issuetracker.google.com/issues/590725417)（2026-11-26 至 12-02）：Chromium 工程师 `ol...@chromium.org` 与 `he...@google.com` 用独立 WASAPI 测试程序（440Hz `Other` vs 660Hz `Communications`）复现确认——Process Loopback 普遍丢弃 `AudioCategory_Communications`（非 ARM64 或特定硬件独有），而 Endpoint Loopback 正常捕获。同时核实 [`hoangvvo/meeting-record/native/common/windows-capture-policy.h`](https://raw.githubusercontent.com/hoangvvo/meeting-record/main/native/common/windows-capture-policy.h) 确将 Teams (`com.microsoft.teams2`)、WhatsApp、8x8 列为兼容降级名单。 |
| **OBS Studio Windows Process Loopback 实测最低系统版本为 `Win10 Build 19041`（非微软文档写的 `20348`）** | `w1-2` | ✅ **完全证实** | 直查 [`obs-studio/plugins/win-wasapi/plugin-main.cpp`](https://raw.githubusercontent.com/obsproject/obs-studio/master/plugins/win-wasapi/plugin-main.cpp) L43–L50，原注释与代码一字不差：`/* MS says 20348, but process filtering seems to work earlier */ minimum.build = 19041;`。 |
| **macOS 26 新增 `CATapDescription.bundleIDs` & `isProcessRestoreEnabled`；macOS 27 自带录屏才首加系统内录** | `w1-1`, `w1-3` | ✅ **完全证实** | 直查 Apple 官方文档 [`bundleids.md`](https://developer.apple.com/documentation/coreaudio/catapdescription/bundleids.md) 与 [`isprocessrestoreenabled.md`](https://developer.apple.com/documentation/coreaudio/catapdescription/isprocessrestoreenabled.md)（均标注 `macOS: 26.0.0 -`）；直查 [iDownloadBlog (2026-12-08)](https://www.idownloadblog.com/2026/12/08/include-system-audio-in-mac-screen-recording/) 确认 macOS 27 Golden Gate 首次在 `⌘⇧5` 截屏选项加入 `Include System Audio`。 |
| **macOS 26 `IsRunningOutput`/`Input` 监听器失效 & AirPods 按音量键导致 Tap 静默死锁** | `w1-1`, `w1-3` | ✅ **完全证实** | 直查 [`Stat Space`](https://statspace.app/blog/per-app-volume-macos-core-audio-process-taps) 确认 macOS 26 仅 `kAudioProcessPropertyIsRunning` 触发回调；直查 [`scosman/Biscotti#88`](https://github.com/scosman/Biscotti/issues/88) 核对到 `macOS 26.7.3` 下按音量键触发 `BTAudio HFP uplink jitter starving 2880` + `HALS_OverloadMessage` 并导致后续 35 分钟静音与 `ffprobe` 时长错乱（25,665s vs 2,940s）的原始日志。 |
| **Electron 39+ 默认切 CoreAudio Tap，Electron 45 移除 SCK 回退开关，拒权静默吐 `ended` 轨** | `w1-4` | ✅ **完全证实** | 直查 [Electron `desktopCapturer` 官方文档](https://www.electronjs.org/docs/latest/api/desktop-capturer) 与 [PR #49717](https://releases.electronjs.org/pr/49717)（2026-02-11 合并，回溯 39.6.0/40.5.0/41.0.0-beta.1；Electron 45 移除 `MacCatapLoopbackAudioForScreenShare`）。 |
| **开源协议与商业定价核查（Anarlog、Screenpipe、Recall.ai、腾讯会议）** | `w1-3`, `w1-4` | ✅ **完全证实** | 直查 [`fastrepl/anarlog/LICENSING.md`](https://raw.githubusercontent.com/fastrepl/anarlog/main/LICENSING.md)（`enterprise/**` 闭源，其余 MIT）；[`mediar-ai/screenpipe/LICENSE.md`](https://raw.githubusercontent.com/mediar-ai/screenpipe/main/LICENSE.md)（Screenpipe Commercial License，个人/非商用/7天评估免费，商用须购 Enterprise；旧 MIT 版本仍按 MIT）；[Recall.ai Pricing](https://www.recall.ai/pricing) & [Supported Platforms](https://docs.recall.ai/docs/dsdk-supported-platforms) & [FAQ](https://docs.recall.ai/docs/desktop-recording-sdk-faq)（$0.50/hr、首 5h 免费、Startup $0.25/hr、macOS 仅 Apple Silicon、不支持离线、无腾讯/飞书/钉钉支持）；[腾讯云计费文档 (2026-11-26)](https://cloud.tencent.com/document/product/1095/35539) & [前提条件](https://cloud.tencent.com/document/product/1095/42407)（REST API 仅商业版 6–255 席起 ¥1,390/席/年可用，免费版仅 10 次/天 CLI/MCP）。 |

---

## 三、发现的错误、跨笔记矛盾与必须修正项

### 1. [实质性错误 / 跨笔记矛盾] macOS CoreAudio Process Tap 到底有没有“紫色指示灯”？
- **矛盾位置**：
  - `w1-1`（L154）明确指出：“只要任何 Process Tap 处于活跃状态，macOS 菜单栏就会持续显示紫色的系统录音隐私指示灯”。
  - `w1-4`（L140, L164）却宣称 Swift 原生 / `cidre` / `AudioTee.js` 走 CoreAudio Tap **“无紫灯 / 不弹出紫色录屏指示灯”**。
- **一手核查结果**：**`w1-1` 正确，`w1-4` 表述错误**。
  - 直查 `w1-4` 引用的 [Strongly Typed (2025-10)](https://stronglytyped.uk/articles/recording-system-audio-electron-macos-approaches) L39，原作者批评的是 **ScreenCaptureKit** 会触发 Control Center 里**带整个桌面缩略图预览的紫色“正在录屏”指示器**（并且按 `Darko Tasevski` 实测会触发 `displayShared` 全局静默通知横幅）。
  - 而直查 [Stat Space (2026-11-10)](https://statspace.app/blog/per-app-volume-macos-core-audio-process-taps) L91 & L165，作者实测明确写道：*"macOS shows its audio-recording indicator (the purple dot) in the menu bar while any tap runs... That's another reason to run taps only when they're doing something."*
- **修正要求**：统一表述为——**CoreAudio Process Tap 消除的是“屏幕共享状态（无桌面缩略图、不屏蔽通知横幅）”，但运行期间菜单栏仍会显示紫色的系统音频录制指示点**，因此产品绝不能空闲常驻 Tap。

### 2. [源码核查纠偏] `wasapi-rs` 已原生支持 `EXCLUDE_TARGET_PROCESS_TREE`（并发现上游文档注释 Bug）
- **原笔记问题**：`w1-4`（L191）将“确认 `wasapi-rs` 是否支持 `EXCLUDE` 模式”列为未决问题，误以为 `new_application_loopback_client(pid, include_tree)` 仅对应 `INCLUDE` 模式。
- **源码实证**：直查 [`HEnquist/wasapi-rs/master/src/api.rs` L949–L961](https://raw.githubusercontent.com/HEnquist/wasapi-rs/master/src/api.rs)：
  ```rust
  ProcessLoopbackMode: if include_tree {
      PROCESS_LOOPBACK_MODE_INCLUDE_TARGET_PROCESS_TREE
  } else {
      PROCESS_LOOPBACK_MODE_EXCLUDE_TARGET_PROCESS_TREE
  }
  ```
  - **结论**：`wasapi-rs` 传 `include_tree = false` **原生就是 `EXCLUDE_TARGET_PROCESS_TREE`**（录全系统、排除该进程树），不需要绕开它手写 `ActivateAudioInterfaceAsync`。
  - **极高价值避坑**：`wasapi-rs` 上游 L899–L900 的 Rustdoc 注释**写错了**（写成了 *"if false only audio from the target process is captured"*），开发者若信了注释传入 `false` 会意外变成“反向排除全局录制”，最终报告应把这一源码真相明确标注。

### 3. [跨笔记架构断层] Windows 端“Teams `AudioCategory_Communications` 静默吞流” vs “蓝牙 HFP 电平表失明”必须合并闭环
- **断层位置**：
  - `w1-4`（L165, L177）在选型矩阵和落地建议中称“Windows 用 `wasapi-rs` 的 Process Loopback 即可彻底避开蓝牙 HFP 吐零坑”，也称“Electron 39+ 可靠 Chromium 一套代码搞定双端”，**完全未纳入 `w1-2` 和 `w1-3` 实锤的 Teams `AudioCategory_Communications` 静默归零缺陷**。
  - 更深一层：结合 `crbug.com/590725417` 可以反推出 **Electron/Chromium 在 Windows 上处于两难死局**——传 `restrictOwnAudio: true` 走 Process Loopback 会吞掉 Teams 桌面端人声；不传则走 Endpoint Loopback，又在部分蓝牙 HFP 驱动下吐零且会录进自身声音。
  - 同时，`w1-3`（L83–L84）提出靠“`IAudioMeterInformation` 峰值 > 0.01 但 Process Loopback RMS ≈ 0”自动降级 Endpoint Loopback，却忽略了 `w1-2`（L153, L172）实测的 **Win11 蓝牙 HFP 盲区**：一旦切入蓝牙 HFP，可见 `Headphones` 端点上的 `IAudioMeterInformation` 峰值会跌为 `0.000`（声音电平转到 `EnumAudioEndpoints` 枚举不到的隐藏 `Hands-Free` 端点），单靠可见端点峰值检测会导致降级看门狗永不触发！
- **修正要求**：最终报告中 Windows 架构必须以 **`w1-2` 的混合闭环**为准——**① 已知通信流应用（Teams/WhatsApp/8x8 等）走静态兼容名单；② 动态检测必须结合 `IAudioSessionControl2::GetState() == AudioSessionStateActive`（不单靠可见端点 `IAudioMeterInformation`）；③ 明确承认“Windows + Teams 桌面端 + 触发 HFP Bypass 吐零的蓝牙驱动”目前存在 OS 级互斥盲区，需引导切网页版 Teams 或有线/USB 耳机。**

### 4. [进展滞后补充] `RustAudio/cpal#1200`（Win11 24H2 麦 `-82 dB` 静音）上游已修复
- **原笔记问题**：`w1-2`（L19, L183）准确引用了 `RustAudio/cpal#1200` 的 `-82 dB` 衰减实测，但未提及修复状态。
- **一手核查结果**：直查 [`RustAudio/cpal#1200`](https://github.com/RustAudio/cpal/issues/1200)，维护者 `roderickvd` 已于 **2026-05-16 合并 PR #1201**（移除 capture 流上的 `AUTOCONVERTPCM`，并跟进 `#1204`）关闭该 Issue。
- **修正要求**：区分为两条精确建议——① **自写原生 WASAPI 采集麦克风时，严禁设置 `AUDCLNT_STREAMFLAGS_AUTOCONVERTPCM`**；② **若用 `cpal`，避开 `v0.17.2`–早期 `v0.18.0` 回归版本，选用 2026-06 之后含 PR #1201 的版本即可**。

### 5. [细节勘误与口径拉齐] 三处工程细节修正
1. **Windows 环回是否受系统静音/音量联动（`w1-4` L138 过于绝对）**：直查微软 [`AUDCLNT_STREAMOPTIONS`](https://learn.microsoft.com/en-us/windows/win32/api/audioclient/ne-audioclient-audclnt_streamoptions) 与 [`KSPROPERTY_AUDIOLOOPBACK`](https://learn.microsoft.com/en-us/windows-hardware/drivers/audio/ksproperty-audioloopback)，Windows WASAPI 环回**默认是 Pre-volume / Pre-mute（音量与静音之前）**，只有显式设 `AUDCLNT_STREAMOPTIONS_POST_VOLUME_LOOPBACK` 或在部分旧驱动上才会因系统静音而录空。`w1-4` 称“Windows 下关静音就录不到声音”应降级为“取决于驱动实现与是否启用 post-volume 选项，旧驱动存在静音录空风险，需检查端点静音状态提示用户”。
2. **`Meetily` `core_audio.rs` 源码隐患（`w1-4` L79/L176 不可整段照抄）**：直查 [`Meetily core_audio.rs`](https://raw.githubusercontent.com/Zackriya-Solutions/meetily/main/frontend/src-tauri/src/audio/capture/core_audio.rs)，其确如 `w1-4` 所述省略了 `sub_device_list`（只留 `main_sub_device = output_uid` + `tap_list`）避免重复采集；但同一文件中它**把 `tap_auto_start` 设成了 `true`**（与 `w1-1` 警告的静音停流冲突），且在实时回调 `audio_proc` 里调用了 **`ctx.waker_state.lock().unwrap()` 阻塞锁**（违背 `w1-1` 硬实时线程铁律）。综合报告应建议：**拓扑学 `Meetily`（不加 `sub_device_list`）、异步唤醒学 `Anarlog`（无锁 `AtomicWaker`）、`tap_auto_start` 按 `w1-1` 设为 `false`**。
3. **Windows Process Loopback 最低版本口径统一**：`w1-2`（实测 `19041`）与 `w1-3`/`w1-4`（`20348`）口径不一。统一口径为：**微软官方 SDK 标注 `Build 20348+`，OBS/NAudio/OpenWhispr 实测消费级 `Win10 2004 (19041)+` 起即已生效；但工程上仍建议以 Win10 22H2 (19045)+ / Win11 作为支持底线。**

---

## 四、存在争议、单一信源或尚未真机证实的灰区（需诚实标注）

| 主题 | 争议 / 不确定性本质 | 当前证据分布 | 综合报告建议定性 |
|---|---|---|---|
| **macOS App Sandbox 下能否运行 Process Tap** | 两派一手实测结果相反 | **失败派**：[Vanto Sound (2026-11-01, macOS 26.5 SDK)](https://vantosound.com/notes/not-on-the-mac-app-store/) 同 commit A/B 测试确认开沙盒直接报错无日志；`CoreAudioTapKit` / `Cachalot` 同论。<br>**成功派**：[Darko Tasevski (2025/macOS 26)](https://darkotasevski.dev/writing/capturing-macos-system-audio-with-a-core-audio-process-tap/) 明确记录只读全局 Tap 在 App Sandbox 下无额外 entitlement 跑通；`EqualizerForMac` 配合 `device.audio-input` 跑通。 | **标记为“版本/配置敏感且未经 MAS 审核验证”**：差异可能源自 macOS 26.x 小版本收紧或 Tap 用途差异；商业落地仍应按 **非沙盒 + Developer ID 公证直发** 规划，切忌押注 Mac App Store。 |
| **`kTCCServiceAudioCapture`（仅系统音频）是否每月重弹** | Apple 官方未书面明确纯音频项的重弹周期 | [Qureco (2026-09-27)](https://qureco.qurio-inc.com/en/blog/macos26-screen-recording-permission) 证实 `Screen & System Audio Recording` 在 macOS 26 仍约每月重弹（按钮文案改为 `Allow`）；Vanto Sound / Tapelark 称纯音频 Process Tap “只弹一次”，但缺乏 Apple 官方文档背书。 | **标记为“社区经验显著优于 SCK，但缺乏官方免重弹承诺”**：工程上仍须做“静音检测 + 引导重授权”兜底。 |
| **Granola v7.663.2 桌面端底层实现** | 依赖单一社区静态逆向仓库 | 基于 [`chaharnishant11/notewell`](https://github.com/chaharnishant11/notewell/blob/claude/granola-reverse-engineer-lqp79l/docs/02-transcription.md) 对 `app.asar` 与 Mach-O 符号的静态逆向（非 Granola 官方披露）；不过该分析给出了精确文件偏移与二进制符号，且与 Granola 工程师在 `crbug.com/534416994` 的公开反馈高度互证。 | **可采信但须注明“基于 v7.663.2 静态逆向证据，随版本迭代可能调整”**。 |
| **国内会议软件（腾讯会议、飞书、钉钉）真机行为空白** | 四份笔记均无这三款国产桌面端的一手实机音频测试数据 | ① Windows 11 24H2/25H2 下 `wemeetapp.exe` / `Feishu.exe` / `DingTalk.exe` 是否声明 `AudioCategory_Communications`（是否会像 Teams 一样在 Process Loopback 下静音）**未知**；<br>② macOS 26 `CATapDescription.bundleIDs` 传主包名时是否自动包含其 Helper 子进程（尤其钉钉前缀不一致 `DingTalkMac` vs `DingTalk-Helper`）**未知**。 | **列为原型开发 Day-1 必做真机验证清单第一项**，不可想当然按 Zoom/Slack 推断。 |

---

## 五、缺失的反方视角与补充盲区（建议综合报告补齐）

1. **隐私合规与双边同意风险（被四份笔记普遍忽略）**：四份笔记均以“无 Bot、无感静默内录”为工程正向目标，未讨论无提示录制通话/会议的合规边界（跨国团队涉及双边同意法规如加州两方同意、欧盟 GDPR，以及企业终端 DLP/EDR 对后台持续系统内录的合规审计风险）。即便用于个人效率工具，建议在产品架构层面补充**本地加密存储、不静默常驻 Tap（防紫灯与误录）、清晰录制态提示与按需清除机制**。
2. **旧硬件与旧 OS 长尾（macOS <14.2 与 Intel Mac）**：CoreAudio Process Tap 彻底不支持 macOS 13 及以下，Recall.ai Desktop SDK 也不支持 Intel Mac；最终方案需明确是否直接将最低基线锁死在 **macOS 14.4+** 与 **Win10 22H2 / Win11**，从而彻底放弃旧系统兼容包袱。
3. **跨平台 Electron 39+ 路线的 Windows 隐藏反例**：`w1-4` 对“Electron 39+ 一套 JS 通吃双端”的评价偏乐观；结合 `crbug.com/590725417` 的实证，纯浏览器 API 在 Windows 上**无法同时满足“排除自身音频/抗蓝牙 HFP 吐零”与“录到 Teams 桌面端人声”**。这进一步强化了综合选型结论：**若要 Windows 端真正稳定可控，底层采集仍需原生 Rust/C++ 模块（如 Tauri 2 + `wasapi-rs` 混合降级策略，或 Electron + Rust NAPI-RS），而非纯靠 Web `getDisplayMedia`。**
