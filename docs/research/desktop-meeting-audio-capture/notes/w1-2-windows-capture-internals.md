# Windows WASAPI 进程级内录与蓝牙 HFP 避坑深度调研

> **调研日期**：2026-12-10  
> **覆盖范围**：Windows 10（2004 / Build 19041+）与 Windows 11（22H2 / 23H2 / 24H2 / 25H2）  
> **核心场景**：个人全场景会议录音与 AI 纪要工具（默认戴 AirPods / 蓝牙耳机 / 有线耳机开会，本端麦 + 远端会议声音双轨分轨，免驱免管理员权限）

---

## 核心结论（TL;DR）

1. **最优工程架构不是“单押某一个 API”，而是「Process Loopback 为主 + 设备级 Loopback 自动降级 + 运行时静默看门狗」**：
   - **常规会议软件（Zoom、Chrome/Edge 网页会议、Slack、飞书/腾讯会议常规流）**：首选原生 **WASAPI Process Loopback API**（`VIRTUAL_AUDIO_DEVICE_PROCESS_LOOPBACK`）。它**免驱动、免管理员权限、零系统隐私弹窗**，支持按进程树（`INCLUDE_TARGET_PROCESS_TREE`）精准剥离音乐与系统提示音，且天然跨物理输出设备（不绑死默认扬声器）。
   - **致命例外（2025–2026 实测大雷）**：在多款 Windows 11（含 24H2/25H2 Build 26200）笔记本上，凡是通过 `IAudioClient2::SetClientProperties` 声明为 **`AudioCategory_Communications`** 的通话音频流（最典型的是 **Microsoft Teams 桌面端 `ms-teams.exe`**），在 Process Loopback（无论 Include 还是 Exclude 模式）下会**静默归零（RMS ≈ 0）**，而设备级 Loopback 反而能录到。因此产品必须内置“静默告警与自动切换至设备级 Loopback”的降级通道。
2. **彻底辟谣两个常见误区**：
   - **`IAudioSessionManager2` / `IAudioSessionControl2` 不能抓音频流**：它们只是“会话探针与音量控制器”，用于查清哪个 PID 在哪个设备上发声、电平多少，**不能**读取 PCM 数据。
   - **最低系统版本实测为 Win10 2004（Build 19041），而非文档写的 20348**：微软文档标明最低 `20348`（Server 2022 SDK），但 OBS Studio、NAudio 3、OpenWhispr 均已长期实测验证 Win10 2004（19041）起即原生可用。
3. **戴蓝牙耳机（AirPods 等切入 HFP/SCO 双向语音）的真实避坑点**：
   - **设备级 Loopback 在蓝牙 HFP 下高度依赖驱动**：切入 HFP 双向通话后，底层可能走主板 I2S 硬件旁路（HFP Bypass），或被 Windows 11 统一蓝牙音频栈切往**隐藏的 `Hands-Free` 渲染端点**，导致部分蓝牙驱动下 `GetNextPacketSize()` 恒为 0、吐出 0 字节，同时让常规的 `IAudioMeterInformation` 电平检测彻底失明。
   - **Windows 11 24H2/25H2 麦克风新坑**：抓本端麦克风时**切忌**开启 `AUDCLNT_STREAMFLAGS_AUTOCONVERTPCM`，在 24H2/25H2 的 Communications 类别 USB 耳机/麦克风上会静默衰减 -82 dB 沦为数字静音（`RustAudio/cpal#1200`，2026-05 实锤）。应按设备原生格式抓麦，在应用层自行重采样。
4. **双轨对齐铁律**：Process Loopback 的 `pu64DevicePosition` **恒为 0**，且 `GetMixFormat` / `GetStreamLatency` 等接口全部返回 `E_NOTIMPL`。本端麦与远端轨必须以 **`pu64QPCPosition`（系统统一 QPC 单调时钟，100ns 单位）** 为基准对齐，并处理静音停流（设备级用“静音渲染保活”，进程级用“空闲墙钟补零 + 休眠跳变重锚”）。
5. **虚拟声卡（VB-Cable / VAC）与 APO 方案出局**：均需要管理员权限（UAC）且在开启 Secure Boot 的 Win10/11 上必须通过 **EV 代码签名证书 + 微软 Hardware Dev Center 生产签名（Attestation / WHQL）**，运维与分发成本极高，不适合个人/轻量会议笔记软件。

---

## 一、Windows 桌面内录三大技术路线全景对比

### 对比总表

| 维度 | 路线 1：WASAPI Process Loopback（原生进程级） | 路线 2：WASAPI 设备级 Loopback（`AUDCLNT_STREAMFLAGS_LOOPBACK`） | 路线 3：虚拟声卡（VB-Cable/VAC/SysVAD） & Windows APO |
| --- | --- | --- | --- |
| **底层入口** | `ActivateAudioInterfaceAsync(L"VAD\\Process_Loopback", ...)` + `AUDIOCLIENT_ACTIVATION_PARAMS` | `IMMDevice::Activate(IAudioClient)`（`eRender` 端点）+ `AUDCLNT_STREAMFLAGS_LOOPBACK` | 内核音频驱动（`.sys`）或 `audiodg.exe` 加载的用户态 COM 插件（APO `.dll`） |
| **系统要求** | 文档写 Win10 Build `20348+`；实测 **Win10 2004（Build `19041+`）** 及全系 Win11 | Windows Vista+（Win10 `1703+` 原生支持事件驱动） | Win10/11（APO INF 分类在 Win10 与 Win11 21H2+ 不同） |
| **隔离粒度** | **按进程树包含或排除**（可只录目标会议软件，排除音乐/通知） | **物理/虚拟输出设备全混音**（无法区分应用） | 虚拟声卡需用户手动把会议软件路由到虚拟设备；APO 按设备端点挂载 |
| **跨输出设备能力** | **天然跨所有输出设备**（不绑死默认扬声器） | 绑死单个 `IMMDevice`，需自行枚举或监听默认设备切换 | 仅拦截绑定或路由到该虚拟设备的端点 |
| **权限与签名门槛** | **免驱、免管理员、零弹窗** | **免驱、免管理员、零弹窗** | **需管理员/UAC + EV 证书 + 微软 Hardware Dev Center 生产签名（WHQL/Attestation）** |
| **蓝牙 HFP 表现** | 常规 App（Zoom/Chrome/Slack）不受端点切换影响；但**静默丢弃 `AudioCategory_Communications` 流（Teams 桌面端无声）** | 可抓到 Teams 通信流；但**在部分蓝牙驱动 HFP 双向通话下返回 0 字节** | 虚拟声卡需自行把音频转发回真实蓝牙耳机，增加延迟且易断流；APO 易因蓝牙重枚举失效 |
| **长时稳定性** | Win10/Win11 23H2 存在 30–90 分钟随机爆音（24H2 修复原 Bug，25H2 仍有零星 1–4h 复现） | 极高，无引擎爆音通病；但无声时停流，需“静音渲染保活” | 驱动崩溃直接导致整机无声或蓝屏/音画中断 |
| **适用定位** | **主力方案**（常规会议定向精准内录） | **核心兜底方案**（Teams 桌面端、老系统、静默看门狗降级） | 仅适合专业音频路由/硬件 OEM，**不推荐用于会议笔记工具** |

---

### 1.1 路线 1 深度拆解：WASAPI Process Loopback API

#### （1）底层机制与调用链
用大白话说，传统设备级 Loopback 是在“声卡门口”截胡整个扬声器的混音，而 **Process Loopback** 是在 Windows 音频引擎（`AudioSrv` / `audiodg.exe`）内部，专门开辟了一个不绑定任何物理声卡的虚拟混音客户端（微软技术支持在 [Microsoft Q&A #1125409](https://learn.microsoft.com/en-us/answers/questions/1125409/loopbackcapture-activateaudiointerfaceasync-with-v) 中透露其内部实现类为 `AudioSes!CMixerClient`）。它直接按目标进程树（`TargetProcessId` 及其全部子进程）把音频流聚合成一路（或从全系统混音中剔除该进程树）。

标准调用步骤（见微软官方示例 [LoopbackCapture.cpp](https://github.com/microsoft/Windows-classic-samples/blob/main/Samples/ApplicationLoopback/cpp/LoopbackCapture.cpp) 与 [OpenWhispr windows-system-audio-helper.c](https://raw.githubusercontent.com/OpenWhispr/openwhispr/d0039ba0/resources/windows-system-audio-helper.c)）：
1. 构造 `AUDIOCLIENT_ACTIVATION_PARAMS`：
   - `ActivationType = AUDIOCLIENT_ACTIVATION_TYPE_PROCESS_LOOPBACK`
   - `ProcessLoopbackParams.TargetProcessId = pid`
   - `ProcessLoopbackParams.ProcessLoopbackMode` 二选一：
     - `PROCESS_LOOPBACK_MODE_INCLUDE_TARGET_PROCESS_TREE`（白名单：只录该进程及其子进程）
     - `PROCESS_LOOPBACK_MODE_EXCLUDE_TARGET_PROCESS_TREE`（黑名单：录除该进程树外的所有系统声音，常用于全局录制同时排除自身提示音/TTS，如 Chrome `restrictOwnAudio`、OpenWhispr）
2. 封装进 `PROPVARIANT`（`vt = VT_BLOB`），调用 `ActivateAudioInterfaceAsync`：
   - 第一个参数必须传常量 `VIRTUAL_AUDIO_DEVICE_PROCESS_LOOPBACK`（即 `L"VAD\\Process_Loopback"`）。
   - **避坑**：不能用 `IMMDeviceEnumerator::GetDevice(VIRTUAL_AUDIO_DEVICE_PROCESS_LOOPBACK)`，实测会直接返回 `E_NOTFOUND`（[bozbez/win-capture-audio#14](https://github.com/bozbez/win-capture-audio/issues/14)）。
   - 回调对象 `IActivateAudioInterfaceCompletionHandler` 必须实现 `IAgileObject`（避免跨 COM 套间死锁或 `E_ILLEGAL_METHOD_CALL`），且**必须给等待加超时（如 4 秒）**，因为实际线上环境偶尔出现回调永不触发的情况（见 OpenWhispr 注释：*"The completion callback can fail to arrive in the field (Chromium bounds this same wait)"*）。
   - **句柄释放避坑**：拿到 `IAudioClient` 后，**必须立刻 `Release()` `IActivateAudioInterfaceAsyncOperation`**。早期微软官方示例和 `win-capture-audio` 曾因未及时释放该异步对象，导致停止录制后无法再次对同一 PID 激活或切换 Include/Exclude 模式（[win-capture-audio#14 评论](https://github.com/bozbez/win-capture-audio/issues/14)）。

#### （2）最低支持系统版本：文档 vs 实测真相
- **官方文档**：[AUDIOCLIENT_PROCESS_LOOPBACK_PARAMS](https://learn.microsoft.com/en-us/windows/win32/api/audioclientactivationparams/ns-audioclientactivationparams-audioclient_process_loopback_params) 与 [ApplicationLoopback 示例](https://learn.microsoft.com/en-us/samples/microsoft/windows-classic-samples/applicationloopbackaudio-sample/) 写的是 `Windows 10 Build 20348`（对应 Windows Server 2022 与 10.0.20348.0 SDK；[ActivateAudioInterfaceAsync 文档](https://learn.microsoft.com/en-us/windows/win32/api/mmdeviceapi/nf-mmdeviceapi-activateaudiointerfaceasync) 甚至有笔误写成了 `20438`）。
- **生产实测**：该能力实际早在 **Windows 10 2004（Build 19041，2020-05 发布）** 的消费级内核中就已存在，只是头文件在 20348 SDK 才公开。
  - **OBS Studio 源码铁证**（[plugins/win-wasapi/plugin-main.cpp#L57-L65](https://github.com/obsproject/obs-studio/blob/master/plugins/win-wasapi/plugin-main.cpp)）：
    > `/* MS says 20348, but process filtering seems to work earlier */`  
    > `minimum.major = 10; minimum.minor = 0; minimum.build = 19041;`
  - **NAudio 3**（[naudio/NAudio#1045](https://github.com/naudio/NAudio/issues/1045)）、**OpenWhispr**（[PR #960](https://github.com/OpenWhispr/openwhispr/pull/960)）及 [Windows-classic-samples#343](https://github.com/microsoft/Windows-classic-samples/issues/343) 均确认在 Win10 2004/21H1/22H2（Build 19041–19045）上运行正常。

#### （3）未文档化的接口残缺、格式限制与延迟特性
由于底层 `AudioSes!CMixerClient` 不绑定具体硬件，大量常规 `IAudioClient` 方法根本没实现（[Microsoft Q&A #1125409](https://learn.microsoft.com/en-us/answers/questions/1125409/loopbackcapture-activateaudiointerfaceasync-with-v)、[Windows-classic-samples#319](https://github.com/microsoft/Windows-classic-samples/issues/319) 与 [#343](https://github.com/microsoft/Windows-classic-samples/issues/343) 实测）：

| API / 字段 | 实测返回值 / 行为 | 工程应对 |
| --- | --- | --- |
| `GetMixFormat()` / `IsFormatSupported()` | **恒返回 `E_NOTIMPL (0x80004001)`**（微软示例源码注释称可调用 `GetMixFormat`，已被官方人员确认为错误注释） | 由调用方**主动指定目标 `WAVEFORMATEX`**（如 48kHz/44.1kHz/24kHz、2ch、16-bit PCM 或 32-bit Float），并传 `AUDCLNT_STREAMFLAGS_AUTOCONVERTPCM \| AUDCLNT_STREAMFLAGS_SRC_DEFAULT_QUALITY` 让混音器自动转换。立体声（2ch）兼容性最稳，应用层再下混单声道。 |
| `GetStreamLatency()` / `GetDevicePeriod()` | **恒返回 `E_NOTIMPL`** | 无法查询引擎管线延迟；实测回调间隔约 **10ms**，端到端抓流延迟约 **30–50ms**（[#319](https://github.com/microsoft/Windows-classic-samples/issues/319)）。 |
| `QueryInterface(IAudioClient2 / IAudioClient3)` | **返回 `E_NOINTERFACE`** | 无法调用 `SetClientProperties`（例如无法设 RAW 模式或 `POST_VOLUME_LOOPBACK`）。 |
| `GetService(IAudioClock / IAudioClock2 / IAudioSessionControl)` | **返回 `E_NOTIMPL` / `E_NOINTERFACE`** | 不可依赖 `IAudioClock`，时间基准改用 `GetBuffer` 的 QPC。 |
| `GetBufferSize()` / `GetCurrentPadding()` | `GetBufferSize` 返回 0 或随机大数（实测到 `3722304989` 帧）；`GetCurrentPadding` 恒为 0 | 不要拿 `GetBufferSize()` 分配内存！直接按 `GetNextPacketSize()` 动态读取即可。 |
| `GetBuffer()` 的 `pu64DevicePosition` | **恒为 `0`** | **绝对不能用帧计数或 `DevicePosition` 对齐时间轴**，必须改用 `pu64QPCPosition`（100ns 单位，每 ~10ms 正常递增）。 |
| `Initialize()` 缓冲参数 | 共享事件驱动模式下按 SDK 规范 `hnsBufferDuration` 和 `hnsPeriodicity` 应设为 `0`（或仅传 20ms duration、periodicity=0） | 见 [OBS PR #9807](https://github.com/obsproject/obs-studio/pull/9807)：早期微软 Sample 曾误将标志位错传为 `hnsPeriodicity`。 |

#### （4）已知重大缺陷（含 2025–2026 实测雷区）
1. **⚡ 致命坑：`AudioCategory_Communications` 流静默归零（Microsoft Teams 桌面端无声！）**
   - 2025-12 至 2026-11 多方独立复现（[Windows-classic-samples#414](https://github.com/microsoft/Windows-classic-samples/issues/414)、[OpenWhispr#3569](https://github.com/OpenWhispr/openwhispr/issues/3569)、[Microsoft Q&A 中文 #1917877](https://learn.microsoft.com/zh-cn/answers/questions/1917877/activateaudiointerfaceasync-microsoft-teams-app)）：
   - 当会议软件（尤其是 **Microsoft Teams 桌面版 `ms-teams.exe`**）调用 `IAudioClient2::SetClientProperties` 将通话语音流标记为 **`AudioCategory_Communications`** 时，在大量 Windows 11 笔记本（包括 **Windows 11 25H2 Build 26200** x64 与 ARM64 `26200.9974`、Intel SST / Senary / Lenovo ThinkPad T490 等）上，**Process Loopback 无论是 `INCLUDE` 还是 `EXCLUDE` 模式，通话人声全部变成数字静音（RMS `0.0000` ~ `0.00001`，仅 ±1 LSB 底噪）**！
   - 极具迷惑性的是：Teams 自己的铃声/通知音走 `AudioCategory_Other`，Process Loopback **能录到**；且录制过程**不报任何错误码**，回调按每 10ms 正常触发、QPC 正常前进、文件时长完全正确——只是里面一片死寂！
   - 控制变量实验实锤（[OpenWhispr#3569](https://github.com/OpenWhispr/openwhispr/issues/3569) 实测 440Hz 正弦波 RMS `0.0849`，与 [#414](https://github.com/microsoft/Windows-classic-samples/issues/414) 2026-10-28 合成语音 ABBA 对照实验）：

     | 播放流分类（`eCategory` + 信号模式） | `VAD\Process_Loopback` 采集 RMS | 设备级 `AUDCLNT_STREAMFLAGS_LOOPBACK` 采集 RMS |
     | --- | --- | --- |
     | `AudioCategory_Media` + `NONE` | `0.0803`（正常） | `0.0844`（正常） |
     | `AudioCategory_Other` + `RAW` | `0.0762`（正常） | `0.0841`（正常） |
     | **`AudioCategory_Communications` + `NONE`** | **`0.0000`（彻底静音）** | **`0.0841`（正常）** |
     | **`AudioCategory_Communications` + `RAW`** | **`0.0000`（彻底静音）** | **`0.0841`（正常）** |

   - 同机对照：关闭硬件卸载（Offload）、关空间音效、关端点音效（EFX），`AudioCategory_Communications` 依然在 Process Loopback 中静音；而同一时刻 Chrome 网页版 Teams、Zoom、Slack、Google Meet 因为未走该隔离通信分类（或仅走 Media/Other），在 Process Loopback 中大多正常；Chrome 158 使用 `restrictOwnAudio`（底层走 `EXCLUDE` 模式）在 Win11 ARM 26200.9974 上同样完全丢失 Teams 桌面端人声。
2. **长时录制随机爆音/滋滋声（微软系统级 Bug）**：
   - 在 Win10 与 Win11 22H2/23H2 上，Process Loopback 连续运行 30–90 分钟后，录出的音轨常突然出现持续 30 秒至数十分钟的严重爆音/失真，用户本地耳机听感完全正常，重启采集源即恢复（[OBS #8064](https://github.com/obsproject/obs-studio/issues/8064)、[OBS PR #9807](https://github.com/obsproject/obs-studio/pull/9807)）。
   - OBS 开发者确认这是 **Windows 音频子系统内部 Bug**；微软在 **Windows 11 24H2** 中修复了原问题（拒绝回移到已 EOL 的 Windows 10）。但截至 2026 年，**Windows 11 25H2（Build `26200.8457` / `26200.9711`）** 上仍有用户在连续采集 50 分钟～4 小时后偶发同类爆音（[OBS #13175](https://github.com/obsproject/obs-studio/issues/13175)）。
3. **进程树边界局限**：
   - API 只有 `INCLUDE_TARGET_PROCESS_TREE` 和 `EXCLUDE_TARGET_PROCESS_TREE`，不支持“仅录单一 PID 不含子进程”（例如从启动器拉起的子进程会被连带录进去，见 [OBS #9669](https://github.com/obsproject/obs-studio/issues/9669)）。
   - 反之，若某软件（如 Edge/Chrome/Electron/会议客户端）由后台常驻进程拉起发声子进程，而调用方只选中了其中一个非祖先 PID，或使用了存在封送缺陷的第三方包装库（例如 [MeetCap#38](https://github.com/lybym/MeetCap/issues/38) 2026-09 报告 NAudio 3.1.0 在 Win11 26200 上对 Edge 录出全零），就会同样静默录空。

---

### 1.2 路线 2 深度拆解：设备级 WASAPI Loopback 与 `IAudioSessionManager2` 辟谣

#### 澄清高频误区：`IAudioSessionManager2` / `IAudioSessionControl2` 能不能直接抓流？
**绝对不能！** 很多文章或 AI 回答误称“可以用 `IAudioSessionManager2` 实现分应用录屏/录音”，这是完全错误的。查阅微软官方文档 [IAudioSessionControl2 (audiopolicy.h)](https://learn.microsoft.com/en-us/windows/win32/api/audiopolicy/nn-audiopolicy-iaudiosessioncontrol2)：
- `IAudioSessionManager2` + `IAudioSessionEnumerator` + `IAudioSessionControl2` 仅提供**会话元数据查询与控制**：
  - 获取每个活跃会话的 **`ProcessId`**（`GetProcessId`）、会话标识符、是否系统音效（`IsSystemSoundsSession`）、活跃状态（Active / Inactive / Expired）；
  - 配合 `IAudioMeterInformation` 读取该会话的实时音量峰值（0.0–1.0），配合 `ISimpleAudioVolume` 控制单应用音量/静音；
  - 注册 `IAudioSessionNotification` / `IAudioSessionEvents` 监听新音频会话启动或断开。
- 它**没有任何读取 PCM 音频缓冲区的方法**。但在工程中它极其重要——它是**会议自动检测**、**定位发声进程真实 PID（解决 Electron/Chromium 多进程找 PID 难题）**、以及**定位会议软件输出到了哪块声卡**的核心探针。

#### 设备级 Loopback（`AUDCLNT_STREAMFLAGS_LOOPBACK`）的关键特性
依据微软官方文档 [Loopback Recording](https://learn.microsoft.com/en-us/windows/win32/coreaudio/loopback-recording) 与 [KSPROPERTY_AUDIOLOOPBACK](https://learn.microsoft.com/en-us/windows-hardware/drivers/audio/ksproperty-audioloopback)：
- **原理**：在渲染端点（`eRender`）上以共享模式（`AUDCLNT_SHAREMODE_SHARED`）初始化采集客户端，传入 `AUDCLNT_STREAMFLAGS_LOOPBACK`。如果硬件支持硬件环回针脚（Loopback Pin，`KSNODETYPE_AUDIO_LOOPBACK`），则取硬件环回；否则音频引擎把送往声卡的软件混音拷贝一份给采集缓冲。
- **Win10 1703+ 事件驱动**：早期 Win7/Win8 需要额外开渲染流驱动事件，Win10 1703 起原生支持 `AUDCLNT_STREAMFLAGS_EVENTCALLBACK`。
- **Win11 24H2 新特性（音量/静音前 vs 后采点）**：自 **Windows 11 24H2** 起，驱动强制要求实现 `KSPROPERTY_AUDIOLOOPBACK`。应用层默认采点位于主音量和静音之前（Pre-volume/Pre-mute），也可通过 `SetClientProperties` 传 `AUDCLNT_STREAMOPTIONS_POST_VOLUME_LOOPBACK` 改为静音后采点。但在部分旧驱动/硬件实现差异下，系统扬声器静音仍可能导致设备级 Loopback 录到静音（见 [NAudio#1045](https://github.com/naudio/NAudio/issues/1045)，需要检查 `AudioEndpointVolume.Mute` 提示用户）。
- **多输出设备陷阱**：很多用户系统默认输出设在电脑扬声器，但 Zoom/Teams 内部单独指定了蓝牙耳机/USB 耳机。如果只挂默认设备（`GetDefaultAudioEndpoint`），就会录到空气（[OpenWhispr PR #960](https://github.com/OpenWhispr/openwhispr/pull/960) 明确记录了这一痛点）。用设备级 Loopback 兜底时，必须配合 `IMMNotificationClient` + `IAudioSessionManager2` 动态追踪会议软件实际占用的 `eRender` 端点（或同时挂载所有活跃渲染端点混音）。

---

### 1.3 路线 3 深度拆解：虚拟声卡与 Windows APO 的高墙

| 方案 | 运行态 | 签名与认证门槛 | 权限与用户代价 |
| --- | --- | --- | --- |
| **虚拟声卡驱动**（VB-Cable、VAC、基于 SysVAD 自研） | 内核态（`.sys`） | 依据微软 [Driver Signing Policy](https://learn.microsoft.com/en-us/windows-hardware/drivers/install/kernel-mode-code-signing-policy--windows-vista-and-later-)：Win10 1607+ 开启 Secure Boot 后，**必须**用 **EV 代码签名证书** 注册 Windows Hardware Dev Center，并经微软 **Attestation Signing（仅客户端）或完整 HLK/WHQL 认证** 由微软签名后方可加载。 | 必须管理员权限（UAC）安装；用户需把会议软件输出改成虚拟声卡再回放监听，一旦软件崩掉会议直接失声。 |
| **Windows APO**（Audio Processing Object，如 Equalizer APO 路线） | 用户态 COM DLL（加载进 Session 0 的 **`audiodg.exe`**） | 微软 Windows 音频团队工程师 Matthew van Eerde 在 [Windows-driver-samples#1242](https://github.com/microsoft/Windows-driver-samples/issues/1242)（2024-12）明确答复：**因为加载在 `audiodg.exe`（Session 0 系统服务子进程）中，生产环境必须经微软 Hardware Dev Center 生产签名**；且按 [Deploying APOs](https://learn.microsoft.com/en-us/windows-hardware/drivers/dashboard/deploying-audio-processing-objects) 规范，Win10 必须标 `Class=SoftwareComponent`，Win11 21H2（Build 22000）起必须标 `Class=AudioProcessingObject`，否则商店/推送包会被拒。 | 需管理员权限修改注册表/INF 绑定特定音频硬件 ID（HWID）；Windows 大版本更新、声卡驱动升级、蓝牙耳机重连/重枚举后极易脱落。 |

**结论**：对于面向大众的个人会议纪要产品，虚拟声卡和 APO 不仅开发与认证成本极高，而且用户安装拦截率（UAC + 企业 IT 禁装驱动）极高，**应彻底排除**。

---

## 二、戴蓝牙耳机（AirPods / HFP）与特殊音频模式的致命坑点

### 2.1 设备级 Loopback 在蓝牙 HFP 双向通话下为何“静默吐 0 字节”？

**一线实测铁证**（[StackOverflow #79838024](https://stackoverflow.com/questions/79838024/wasapi-loopback-capture-returns-0-bytes-from-bluetooth-headset-during-bidirectio)，2025-12-04）：
- 测试设备：OnePlus Buds 3、Razer BlackShark V2 HS BT、Anker Soundcore（现代蓝牙耳机，在 Windows 11 中显示为统一单设备）。
- **正常情况**：有线耳机、2.4GHz USB 耳机、外放扬声器、**同一副蓝牙耳机仅听音乐/看视频（A2DP）**、甚至**蓝牙耳机听会议 + 电脑内置麦说话**——设备级 WASAPI Loopback 全部正常出声。
- **翻车情况**：**同一副蓝牙耳机在视频会议（如 Chrome WebRTC）中同时作为扬声器与麦克风使用（切入 HFP 双向语音）**时：
  - `IAudioSessionManager2` 清楚显示 `chrome.exe` 正在该蓝牙 `Headphones` 端点上活跃发声；
  - `IAudioClient::Initialize()` 和 `Start()` 全程返回 `S_OK`（零报错）；
  - 但录制全程 **`GetNextPacketSize()` 恒为 0、事件句柄永不触发、输出 WAV 为 0.00 MB**！

**底层双重根因**：
1. **蓝牙 HFP Bypass（硬件旁路 / Sideband）机制**：
   - 据微软驱动文档 [Bluetooth HFP Bypass Audio Streaming](https://learn.microsoft.com/en-us/windows-hardware/drivers/audio/bluetooth-hfp-bypass-audio-streaming)，现代 Windows 笔记本（尤其是搭载 Intel Smart Sound Technology / Qualcomm DSP 的机器）为了降延迟和省电，在 HFP 模式下语音数据**不走常规主机控制器接口（HCI）的软件混音路径**，而是通过主板上的 **I2S 硬件旁路总线（`GUID_DEVINTERFACE_BLUETOOTH_HFP_SCO_HCIBYPASS`）** 由专用音频驱动直连蓝牙芯片，且该单通道采用先到先得仲裁。音频数据一旦被硬件旁路接管，如果驱动未在软件层正确提供环回数据，传统 WASAPI 端点 Loopback 就会断流或吐零。
2. **Windows 11 统一蓝牙端点的“隐藏 Hands-Free 端点”切换**：
   - 在 Win10 中，用户能直观看到两个设备：`Headphones (Stereo)`（A2DP）和 `Headset (Hands-Free AG Audio)`（HFP）。
   - Windows 11 把二者在 UI 上合并成了一个统一设备，但在底层切入 HFP 时，音频引擎会把实际语音流和电平计量转移到一个**隐藏的 `Headset (... Hands-Free)` 渲染端点**。
   - **实测证据**（[OpenWhispr#3569](https://github.com/OpenWhispr/openwhispr/issues/3569)，2026 年，Yealink BH78 蓝牙耳机 + Intel SST）：打开蓝牙麦切入 HFP 后，可见的 `Headphones` 端点上 `IAudioMeterInformation::GetPeakValue()` 跌为 `0.000`，而隐藏的 `Hands-Free` 渲染端点峰值为 `0.120`；但 `IMMDeviceEnumerator::EnumAudioEndpoints(eRender, DEVICE_STATE_ACTIVE)` **根本枚举不到这个隐藏端点**！
   - **驱动碎片化现象**：不同主板/蓝牙音频驱动表现迥异——在 `OpenWhispr#3569` 的 Intel SST + Yealink BH78 组合上，直接对可见 `Headphones` 端点开 `AUDCLNT_STREAMFLAGS_LOOPBACK` 仍能跨 A2DP→HFP 切换连续录到声音（不报 `AUDCLNT_E_DEVICE_INVALIDATED`）；但在 `StackOverflow #79838024` 测的三款蓝牙耳机/驱动栈上，同样代码直接返回 0 字节！

### 2.2 独占模式（Exclusive Mode）与空间音效（Spatial Audio）冲突

1. **独占模式（`AUDCLNT_SHAREMODE_EXCLUSIVE`）**：
   - 微软文档 [Loopback Recording](https://learn.microsoft.com/en-us/windows/win32/coreaudio/loopback-recording) 写死：*"A client can enable loopback mode only for a shared-mode stream (AUDCLNT_SHAREMODE_SHARED). Exclusive-mode streams cannot operate in loopback mode."*
   - 任何以独占模式打开声卡的应用（例如 Hi-Fi 播放器、部分 ASIO/直通软件）会直接绕过 Windows 音频混音器，**设备级 Loopback 与 Process Loopback 均无法捕获**，且设备级 Loopback 在独占设备被占用时会失败或触发 `AUDCLNT_E_RESOURCES_INVALIDATED`。所幸主流会议软件（腾讯会议、飞书、Zoom、Teams、浏览器）默认均为共享模式。
2. **空间音效（Windows Sonic / Dolby Atmos for Headphones / DTS）**：
   - 开启空间音效后，通过 `ISpatialAudioClient` 或 Media Foundation 空间对象管线（`MFAudioFormat_Float_SpatialObjects`，见 [plezy#3044](https://github.com/edde746/plezy/issues/3044)）渲染的音频走独立空间混音路径，容易导致常规多声道混音格式不匹配或静音。
   - 但在**经典蓝牙 HFP 双向通话**下，微软 [Communications Audio Format Capabilities](https://learn.microsoft.com/en-us/windows/win32/coreaudio/communications-audio-format-capabilities) 文档明确指出：经典蓝牙 HFP 强制单声道（8kHz CVSD 或 16kHz mSBC），系统会自动回退立体声并禁用空间音效。
3. **DRM 受保护内容**：
   - 微软文档明确指出，受可信音频驱动保护的 DRM 内容（PUMA/PAP 路径）禁止被任何 WASAPI Loopback 捕获。会议语音无 DRM，不受影响。

### 2.3 Process Loopback 在蓝牙 HFP、切换默认设备与 Windows 11 LE Audio 下的实测表现

| 场景 | Process Loopback 表现 | 关键细节与风险 |
| --- | --- | --- |
| **常规会议软件（Zoom / Chrome / Slack）+ AirPods/蓝牙 HFP** | **✅ 稳定可用（优势显著）** | 因为采样点在软件混音器上游、不绑死物理设备，所以**中途插拔耳机、从扬声器切到 AirPods、或从 A2DP 切入 HFP 时，Process Loopback 不断流、不报 `DEVICE_INVALIDATED`**，完美躲过设备级 Loopback 在部分蓝牙驱动下的 0 字节坑。 |
| **Microsoft Teams 桌面端 / 任何 `AudioCategory_Communications` 流 + 蓝牙 HFP** | **❌ 彻底静默（RMS = 0）且检测失明** | 如前所述，Process Loopback 静默丢弃 `AudioCategory_Communications` 流；更致命的是，如果同时开了蓝牙 HFP 麦，原本用于“对比端点峰值与采集峰值来发现静默故障”的看门狗（如 OpenWhispr 的 `any_render_endpoint_audible()`）会因 Windows 11 把电平隐藏到 `Hands-Free` 端点而误判“机器安静”，导致降级机制永不触发（[OpenWhispr#3569](https://github.com/OpenWhispr/openwhispr/issues/3569)）。 |
| **Windows 11 24H2/25H2 蓝牙 LE Audio（Super Wideband Stereo）** | **⚠️ 需注意采样率与 Build 版本** | Windows 11 24H2（2025-09 更新，见 [Windows Central 报道](https://www.windowscentral.com/microsoft/windows-11/windows-11-fixes-sound-new-super-wideband-stereo-finally-boosts-game-chat-over-bluetooth-le-audio)）支持 Bluetooth LE Audio 超宽带立体声通话：TMAP 协议双向 **32kHz**，HAP 协议 **16kHz/24kHz**，开麦时不再掉回 16kHz 单声道。**注意**：① 需要 PC 蓝牙硬件 + 驱动 + 耳机三方支持 LE Audio（AirPods 截至 2026 年在 Windows 上仍走经典蓝牙 HFP）；② 微软文档提醒 Win11 `< Build 26100.4484` 时 `GetMixFormat` 对 LE Audio 输出端点的声道数报告不准。 |
| **Windows 11 25H2 新增 `Signal Enhancement` 坑** | **⚠️ 影响共享模式采集** | [SuperUser #1939808](https://superuser.com/questions/1939808/why-does-wasapi-shared-mode-break-in-windows-11-25h2)（2026-09）实测：Win11 25H2（及 26H1）部分录音设备默认勾选了“信号增强（Signal Enhancement）”，会导致某些外置 USB 声卡的 WASAPI 共享模式静默无声，关闭该项后恢复。 |

---

## 三、双轨分轨录制、时间轴同步与免驱用户体验

### 3.1 物理双轨架构与 2026 年最新麦克风避坑

- **左轨（本端 `"Me"`）**：标准 WASAPI `eCapture` 采集当前活动麦克风（需监听 `IMMNotificationClient::OnDefaultDeviceChanged` 应对中途切麦/戴耳机）。
  - **🚨 2026 必避大坑（`RustAudio/cpal#1200`）**：`screenpipe` 团队在 2026-05 实锤，在 **Windows 11 24H2/25H2（Build 26200）** 上，如果对麦克风采集流开启 `AUDCLNT_STREAMFLAGS_AUTOCONVERTPCM`，在注册为 Communications 类别的 USB 耳机/摄像头麦（如 Jabra Evolve 75、罗技 C270，系统通信混音格式为 16kHz F32 单声道）上，`Initialize` 成功、回调照常触发，但样本**衰减 -82 dB 彻底变成静音底噪**！
  - **正确做法**：**麦克风采集流绝对不要传 `AUDCLNT_STREAMFLAGS_AUTOCONVERTPCM`**！先用 `GetMixFormat()` 取设备原生格式（优先 `eMultimedia` 角色，仅在用户显式指定通信麦时用 `eCommunications`），拿到原生 PCM 后在应用层自行重采样；并加一个 **500ms 开录自检**（若麦轨持续全零则提示或尝试切换角色）。
- **右轨（远端 `"Others"`）**：优先 `VAD\Process_Loopback`（目标会议进程树，或 `EXCLUDE` 自身进程树），传 `AUDCLNT_STREAMFLAGS_AUTOCONVERTPCM | AUDCLNT_STREAMFLAGS_SRC_DEFAULT_QUALITY` 请求固定格式（如 48kHz 或 24kHz 双声道 16-bit PCM，再自行下混单声道）。
  - **针对 Teams / `AudioCategory_Communications` 的防御性策略**：① 若检测到目标进程为 `ms-teams.exe`（或 `IAudioSessionControl2` 枚举到活跃会话但 Process Loopback 持续输出低于 -60 dBFS 的底噪超过 3–5 秒），立即自动切换或并行启用针对该会话所在 `IMMDevice` 的设备级 `AUDCLNT_STREAMFLAGS_LOOPBACK`；② 探测“是否有声音在放”时，不要只轮询可见渲染端点的 `IAudioMeterInformation`（蓝牙 HFP 下会失明），应结合 **`IAudioSessionControl2::GetState() == AudioSessionStateActive`** 共同判断。

### 3.2 不同采样率重采样、静音停流（Silence Stall）与时钟漂移对齐

#### （1）采样率差异处理
蓝牙 HFP 麦克风是 **16kHz 单声道（mSBC）** 或 **8kHz 单声道（CVSD）**，LE Audio 为 32kHz，而远端混音通常为 **48kHz / 44.1kHz 双声道**。最佳工程实践是：**双轨各自以最稳格式采集，实时经应用层高质量重采样器（如 Rust `rubato` / `libsamplerate` / `speexdsp`）统一转为 ASR 所需的 16kHz 16-bit PCM Mono**，写为双声道交错 WAV（左=本端、右=远端）或两路带 QPC 锚点的独立分段文件。

#### （2）解决“静音停流（Silence Stall）”——两类 Loopback 的关键差异
- **设备级 Loopback 的经典陷阱**：当没有任何应用播放声音（如会议中对方静音、只有你在单方面发言 5 分钟）时，Windows 音频引擎停摆，**设备级 Loopback 不会发任何回调、不吐任何静音帧**（[PortAudio#935](https://github.com/PortAudio/portaudio/issues/935)、[WhisperVault 2026-12-10 实战文章](https://dev.to/undefman/how-i-solved-windows-wasapi-loopback-silence-stalls-echo-bleed-to-build-a-zero-bot-offline-546f)）。如果直接顺序写盘，远端轨就会比持续吐包的麦克风轨短好几分钟，对话时间轴彻底错乱！
  - **工业标准解法（OBS & WhisperVault）**：**静音渲染保活（Silent Render Keepalive）**——开录同时在同一个目标输出端点上打开一个极低占用的静音渲染流，持续喂入全零样本（见 OBS [win-wasapi.cpp#L774-L789](https://raw.githubusercontent.com/obsproject/obs-studio/master/plugins/win-wasapi/win-wasapi.cpp) 的 `ClearBuffer` 注释：*"Silent loopback fix. Prevents audio stream from stopping ... by playing a silent sample all over again."*）。音频引擎看到活跃渲染流，便会按硬件时钟稳定持续吐帧。
- **Process Loopback 的处理**：微软文档称目标进程无音频流时 Process Loopback 会发静音包，但实际线上在空闲等待、进程重启、系统休眠唤醒时仍可能发生回调间隙。由于 Process Loopback 不绑物理端点，无法开静音渲染流，应采用 **OpenWhispr 方案**（[PR #960](https://github.com/OpenWhispr/openwhispr/pull/960) `windows-system-audio-helper.c`）：
  - 以 `QueryPerformanceCounter` 追踪已输出的样本时长与真实墙钟之差；
  - 仅在流空闲且滞后超过 `100ms` 时向管道补齐等长全零静音帧；
  - 若滞后超过 `5000ms`（判定为系统休眠/唤醒导致的墙钟跳变），**重置时间基准**而不是疯狂写入数小时静音；
  - 收到 `AUDCLNT_BUFFERFLAGS_SILENT` 时，**严禁读取 `ppData` 里的缓冲区内容**（可能含脏内存），必须手动填零写入。

#### （3）双轨时钟漂移（Clock Drift）同步
- **根因**：本端麦克风跟随硬件晶振（如蓝牙耳机或 USB 声卡晶振），远端 Process Loopback 跟随系统软件混音/QPC 时钟，两者通常存在 20–200 ppm 的频率偏差——连续开会 2 小时，不做同步的话两轨可能偏移 150ms–1.4 秒。
- **正确对齐姿势**：
  - 按微软 [IAudioCaptureClient::GetBuffer](https://learn.microsoft.com/en-us/windows/win32/api/audioclient/nf-audioclient-iaudiocaptureclient-getbuffer) 文档，两路流返回的 `pu64QPCPosition` 都是同一套系统单调时钟换算的 100 纳秒时间戳（`10,000,000 * QPC / QPCFreq`）。
  - 切勿使用 `pu64DevicePosition`（Process Loopback 恒为 0）。
  - 检查 `AUDCLNT_BUFFERFLAGS_TIMESTAMP_ERROR`（[OBS #9889](https://github.com/obsproject/obs-studio/issues/9889) 曾因未妥善处理异常时间戳导致随机丢音），若标志置位则回退到当前系统 QPC。
  - 对于会议 AI 纪要场景（非专业音乐多轨混音），只需在每个数据包/语音分段（VAD chunk）记录相对于会议起始 QPC 的精确偏移，在静音间隙微调丢帧/补零（或者直接把两轨带精确起始 QPC 时间戳的语音片段送入 ASR），就能把双轨对话时序误差稳定控制在 **< 20ms**，且完全避免在人声中间硬插静音产生爆音。
- **外放回声兜底**：戴耳机天然物理隔离；若用户偶尔切换电脑外放导致远端声音漏进麦克风（30–150ms 延迟），无需在采集层开会破坏音质的全局 AEC，可在双轨转写后做**跨轨时间戳重叠 + 能量对比 + 文本相似度去重**（参考 [WhisperVault 方案](https://dev.to/undefman/how-i-solved-windows-wasapi-loopback-silence-stalls-echo-bleed-to-build-a-zero-bot-offline-546f)）。

---

### 3.3 权限、签名、分发与企业端点策略体验

对比 macOS 频繁的“屏幕录制 / 系统音频录制”弹窗与重启门槛，**Windows 在内录用户体验上具有压倒性优势**：

1. **零驱动、免管理员、免 UAC**：
   - 无论 Process Loopback 还是设备级 Loopback，均可在普通标准用户（Medium Integrity）桌面进程下直接运行，用户下载安装包（甚至绿色便携版 / MSIX）即可开录，**全程无 UAC 提权弹窗、无需安装虚拟声卡、无需重启**。
2. **隐私权限门槛（仅麦克风受限，系统内录零弹窗）**：
   - **远端系统内录**：Windows **不弹任何授权提示框**，也没有“系统音频录制”隐私开关（商业录音软件 [Recordist 官方 Windows 权限文档](https://recordist.app/help/permissions-windows) 实证：*"System audio needs no permission. Windows does not ask, and nothing needs approving."*）。
   - **本端麦克风**：受 `设置 → 隐私和安全性 → 麦克风` 中的两个总开关控制（① `麦克风访问权限`；② `允许桌面应用访问麦克风`）。常规消费者电脑默认双开，无弹窗；若用户关闭了任意一个，则麦轨录不到声音，需在引导页检测提示。
   - **企业受管电脑（Windows 11 24H2+ Intune 新策略）**：据微软官方文档 [Manage camera, microphone, and location access for desktop apps](https://learn.microsoft.com/en-us/windows/client-management/manage-desktop-app-privacy-access)，自 Win11 24H2 起，企业 IT 可通过 Intune 针对未打包的 Win32 桌面应用部署 **`LetAppsAccessMicrophone_ForceDenyUnsigned`**（一刀切禁止所有未签名桌面程序用麦）以及按证书生成的 `namespace` 白名单（`LetAppsAccessMicrophone_ForceAllowTheseNamespaces`）。**这意味着未签名的录音工具在企业 Win11 24H2+ 电脑上极易被静默禁麦！**
3. **代码签名、杀软/EDR 与跨权限边界**：
   - **签名级别**：因为不涉及内核驱动与 APO，**无需**高价 EV 证书 + WHQL 认证，使用标准代码签名证书（如 Azure Trusted Signing / OV 代码签名）对主程序及独立音频辅助进程（如 `audio-helper.exe`）签名即可消除 SmartScreen 蓝屏警告、满足企业 Intune `namespace` 白名单前提，并大幅降低 Windows Defender / EDR 误报率。
   - **防杀软/EDR 误报优势**：相比早期通过 DLL 注入挂钩目标软件音频 API 的旧方案（如早期 `win-capture-audio` 频繁导致反作弊/游戏崩溃、触发 EDR 进程注入告警），`ActivateAudioInterfaceAsync(VIRTUAL_AUDIO_DEVICE_PROCESS_LOOPBACK)` 仅把目标 `DWORD TargetProcessId` 交给系统 `AudioSrv` 服务，**完全不需要 `OpenProcess` 打开目标进程句柄或注入内存**，因此极少被 EDR 判定为恶意行为，也避免了跨 UAC 权限读取目标进程内存的壁垒（但通过窗口/进程名反查管理员权限运行的目标软件路径时，仍需注意 `QueryFullProcessImageName` 的权限回退）。

---

## 四、待跟进线索与开放问题

1. **Microsoft Teams / `AudioCategory_Communications` 问题的官方修复进度**：截至 2026-11-26（[Windows-classic-samples#414](https://github.com/microsoft/Windows-classic-samples/issues/414)），微软尚未给出在 `AUDIOCLIENT_PROCESS_LOOPBACK_PARAMS` 下捕获 `AudioCategory_Communications` 流的官方修复或新参数，后续需持续关注 Windows 11 26H1/26H2 更新或 Chrome `restrictOwnAudio` 在上游 Chromium 的变通方案（例如 Chromium 是否为 Teams 改用混合端点策略）。
2. **国内主流会议软件（腾讯会议 `wemeetapp.exe`、飞书 `Feishu.exe`、钉钉 `DingTalk.exe`）的音频分类实测**：海外社区已充分验证 Teams 桌面端使用 `AudioCategory_Communications` 会触发 Process Loopback 静音，而 Zoom、Slack、Chrome/Edge 网页会议正常；**国内的腾讯会议、飞书、钉钉桌面端在 Windows 11 24H2/25H2 下是否也声明了 `AudioCategory_Communications` 以及它们的实际发声子进程树结构，需在真实 Windows 11 真机（搭配 AirPods HFP）上跑一次最小验证脚本实锤**（这也是下一阶段 MVP 原型前必须做的 10 分钟硬件验证）。
3. **OBS #13175（Win11 25H2 长时 1–4 小时 Process Loopback 偶发爆音）的触发条件**：若会议超过 1 小时，是否应在静音间隙（例如连续静音 > 5 秒且运行满 45 分钟后）或检测到音频畸变时主动重置 Process Loopback 会话，值得在工程实现时作为可选稳定性策略评估。
