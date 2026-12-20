# apps/recorder 组件架构文档

本文档描述 `apps/recorder`（Rust crate `heard-recorder` / 库 `heard_recorder`）的内部结构、核心数据流、状态机与关键平台决策，供维护者与相邻组件开发者理解“系统是如何组织的、为什么必须这样设计”。日常操作请见 [使用指南](usage.md)，参数与协议细节请见 [配置与接口参考](configuration.md)。

---

## 1. 利益相关方与关注点

| 利益相关方 | 核心关注点（问题） | 对应视图 / 章节 |
| --- | --- | --- |
| `apps/recorder` 维护者 | 音频回调、混流、封存、上传如何在不丢帧且低内存的前提下解耦协作？哪些平台底层红线不能碰？ | 第 3、4、5、6、7 节 |
| `apps/desktop` 开发者 | 如何以单进程安全内嵌采集引擎而不产生配置竞态或凭证泄露？ | 第 2、3、6 节（决策 D4、D5） |
| `apps/server` 开发者 | 采集端如何保证断电不丢稿、重复上传幂等、不直连服务端数据库？ | 第 2、4、6 节（决策 D3） |
| 排障与测试人员 | 蓝牙耳机切 HFP、Windows Teams 静音、机器休眠或崩溃重启时系统会怎样恢复？哪些场景是已知盲区？ | 第 4、5、6、7 节 |

---

## 2. 上下文视图（系统边界）

`apps/recorder` 严格守住“**只采不转写**”边界：只负责操作系统双轨音频采集、会议状态感知、防断电本地暂存/封存与上传，绝不包含 ASR、声纹、LLM、数据库或检索逻辑。

```mermaid
flowchart LR
    subgraph OS["操作系统音频与进程子系统"]
        MAC["macOS CoreAudio (Process Tap / HAL / cpal 麦克风)"]
        WIN["Windows WASAPI (Process & Device Loopback / 麦克风 / 会话枚举)"]
    end

    subgraph LOCAL["本机调用方"]
        USER["终端用户 / 脚本 (heard-recorder CLI)"]
        DESK["apps/desktop (nsh 原生托盘外壳)"]
    end

    REC["apps/recorder (heard-recorder / heard_recorder 核心采集引擎)"]
    FS["本地状态目录 (config.json / staging / outbox / uploaded)"]
    SRV["apps/server (Go 服务端收件箱)"]

    MAC -->|"双轨音频帧与 HAL 进程事件"| REC
    WIN -->|"双轨音频包与会话状态"| REC
    USER -->|"Unix Socket / Named Pipe (单行 JSON)"| REC
    DESK -->|"进程内调用 RecorderRuntimeHandle"| REC
    REC <-->|"原子读写 / flock / 切片与封存"| FS
    REC -->|"POST /api/v1/ingest/upload (流式 multipart + Bearer Token)"| SRV
    REC -.->|"可选连通性探测 GET /healthz 与 /api/v1/capabilities"| SRV
```

**图 1：`apps/recorder` 系统上下文图（系统边界层级）**

---

## 3. 模块分解与依赖视图

组件内部按职责分为五层，上层依赖下层，平台差异被收敛在 `capture/` 与 `detect/` 子模块及 `runtime.rs` 的条件编译分支中。

```mermaid
flowchart TD
    L1["入口与控制面层 (main.rs, cli.rs)"]
    L2["运行时编排层 (runtime.rs, state.rs)"]
    L3["平台采集与感知层 (capture/*, detect/*)"]
    L4["混流与编码层 (mixer.rs, preroll.rs, resampler.rs, encoder.rs)"]
    L5["持久化与投递层 (chunker.rs, meta.rs, outbox.rs, uploader.rs)"]

    L1 -->|"构造启动参数 / 收发本机 IPC"| L2
    L1 -->|"离线读状态 / 手动 flush / 读写 config.json"| L5
    L2 -->|"启停采集流 / 订阅进程变化 / 触发重建或降级"| L3
    L2 -->|"驱动混流线程 / 切换采样率与输入流 / 触发待命转正"| L4
    L2 -->|"启动崩溃恢复 / 提交后台异步封存 / 唤醒上传线程"| L5
    L3 -->|"SPSC 无锁环形缓冲推送单声道 f32 样本"| L4
    L4 -->|"写入瞬态 60s WAV 切片 / 封存 Ogg Opus"| L5
```

**图 2：`apps/recorder` 逻辑分层与依赖图（容器内模块层级）**

核心线程模型（`daemon` 录制运行时）：
- **音频采集线程 / 回调**：macOS CoreAudio IOProc 与 `cpal` 麦克风回调；Windows 独立 `heard-win-mic`、`heard-win-process_loopback`（或 `heard-win-device_loopback`）及可选 `heard-win-silent-keepalive` 线程。实时路径**零磁盘 I/O、零动态锁竞争**，只写入 `ringbuf` 无锁 SPSC 队列与原子指标。
- **`heard-runtime` 主控线程**：轮询进程感知、运行会议打分状态机、监控 Watchdog（macOS）或降级状态机（Windows）、调度本机 IPC 与桌面宿主命令。
- **`heard-mixer-writer` 混流写盘线程**：消费双轨环形缓冲、动态重采样、双轨对齐与墙钟补零、写入内存预录环或 60 秒 PCM16 WAV 切片。
- **`heard-sealer` 后台封存线程**：在停录返回后异步把 `staging/` 瞬态切片流式压缩为独立双轨 `audio.ogg`、计算 SHA-256、原子发布到 `outbox/` 并立即清理暂存切片，不阻塞下一次录制的快速启动。
- **`heard-outbox-uploader` 后台上传线程**：被封存事件唤醒或每 5 秒轮询 `outbox/`，持会话锁流式上传并按指数退避重试。
- **`heard-ipc-accept` 与 `heard-ipc-client` 线程**：受理 Unix Socket / Named Pipe 连接（上限 32 并发、64 排队）。

---

## 4. 核心音频管线与抗漂移/自愈交互视图

```mermaid
flowchart LR
    MIC["本地麦克风 (左声道 [我])"] -->|"SPSC 192k f32"| MR["MonoResampler (左轨 rubato Sinc)"]
    SYS["系统远端采集 (右声道)"] -->|"SPSC 192k f32"| SR["MonoResampler (右轨 rubato Sinc)"]
    SYS -.->|"macOS Seqlock 时间戳 / Windows QPC"| EST["采样率追踪与时钟对齐 (EmpiricalSampleRateEstimator / QpcTimelineAligner)"]
    EST -.->|"偏差 >= 0.5Hz 样本偏移定点调率"| SR

    MR --> SYNC["双轨配对与偏斜保护 (最大偏斜 100ms + WallClockAligner 500ms 补零 / 5s 休眠重锚)"]
    SR --> SYNC

    SYNC -->|"StandbyPreRoll"| PRE["PreRollBuffer (纯内存环, 默认 10s, 硬上限 4 MiB)"]
    PRE -->|"检测到会议: 刷出预录帧"| STG["staging/{uuid}/chunk_000000.wav (60s PCM16 WAV + 每秒 flush + 轮转 fsync)"]
    SYNC -->|"Recording"| STG

    STG -->|"停录 / 崩溃恢复: heard-sealer 流式封存并清理暂存"| OUT["outbox/{uuid}/ (audio.ogg + meta.json + upload_state.json)"]
    OUT -->|"heard-outbox-uploader 流式 multipart"| SRV["POST /api/v1/ingest/upload"]
```

**图 3：双轨音频采集、抗漂移混流与落盘上传数据流图（组件交互层级）**

### 关键自愈与时钟对齐机制

1. **抗采样率漂移（防止蓝牙耳机变“花栗鼠”）**：
   - macOS CoreAudio IOProc 回调通过无锁 Seqlock 发布 `(generation, mSampleTime, mHostTime, host_time_ns)`，`EmpiricalSampleRateEstimator` 在 `≥ 0.20s` 窗口内实测真实帧率（EMA 平滑系数 `0.25`，跳变超过 `5%` 需连续 `2` 个窗口确认，过滤异常尖峰）。
   - 当实测速率与当前速率相差 `≥ 0.5 Hz` 时，主控线程携带精确样本偏移量向混流线程发送 `SetSysRateAt`，在样本边界平滑调整 `MonoResampler`（±10% 范围内原地调比，无需清空重采样器；超范围或跨过直通边界时冲刷缓冲后重建；降采样比 `> 4x` 时自动拆分为多级级联 Sinc 引擎）。
2. **双轨偏斜保护与系统休眠防误补零**：
   - 混流线程优先成对输出左右声道帧；若一轨停滞导致轨间积压超过 `100 ms`，先刷出停滞轨重采样器残余缓冲，再对停滞轨补零推进（确保 Tap 重建期间本地麦克风录音连续不丢）。
   - `WallClockAligner` 持续对照单调墙钟与已输出帧数：两轨均无数据且滞后 `> 500 ms` 时补双轨静音；若单次 tick 或累计滞后 `> 5 s`（判定为合盖/系统休眠唤醒），直接**重锚时间基准**而不写入巨量无意义静音。
3. **macOS Watchdog 自愈流程**：
   - 监测三类异常：`CallbackStall`（默认 3 秒无回调）、`AllZeroWithActiveMic`（麦克风活跃 `peak >= 0.01 || rms >= 0.003` 且系统轨连续 3 秒全零）、`NominalSampleRateChanged`（默认输出设备或聚合设备名义采样率变化）。
   - 触发后先进入 `1.5 s` 防抖窗口，期间若恢复正常则取消重建；超时未恢复则进入 `RecoveringTap`：通知混流线程排空旧轨 → 停止并销毁旧聚合设备与 Tap → 用**全新 UUID** 创建新 Tap 并挂接新 SPSC 消费者 → 恢复 `Recording`。
   - 指数退避防风暴：卡死重建冷却 `5s → 30s`；全零重建冷却 `10s → 60s` 且连续最多 `3` 次，超过后抑制重建并触发 `MacosTapAllZeroWarning` 告警（避免单人自言自语或静音会议导致无限重建）。

---

## 5. 状态视图

### 5.1 录制器主状态机（`state.rs`）

```mermaid
stateDiagram-v2
    [*] --> Idle
    Idle --> StandbyPreRoll: "开启 auto_detect 启动待命预录"
    StandbyPreRoll --> Idle: "关闭 auto_detect 或退出"
    StandbyPreRoll --> Recording: "检测到会议或手动 start (刷出预录缓冲)"
    Idle --> Recording: "手动 start 或非自动模式 record"
    Recording --> RecoveringTap: "Watchdog 触发 Tap 重建 / Windows 切换采集流"
    RecoveringTap --> Recording: "新流就绪并切换到混流线程"
    Recording --> Sealing: "手动 stop / 会议结束 / 时长到"
    RecoveringTap --> Sealing: "重建期间收到停止或结束事件"
    Sealing --> Idle: "当前切片封口完成 (重封存交由 heard-sealer 异步执行)"
```

**图 4：录制器主状态机（`RecorderState`）**

> 说明：在 `daemon` 模式下，`Sealing -> Idle` 仅等待当前活跃暂存切片 WAV 头写回与 `session.json` 落盘（毫秒级），重型的 Ogg Opus 压缩转交 `heard-sealer` 线程后台完成，同时保持 `staging/<uuid>/.lock` 独占锁直至发布到 `outbox/`，因此如果启用了 `auto_detect`，主循环可立即重新进入 `StandbyPreRoll` 准备下一场会议。

### 5.2 会议检测状态机（`detect/rules.rs`）

```mermaid
stateDiagram-v2
    [*] --> Idle
    Idle --> PendingHold: "微信/浏览器/自定义白名单达标但未满持续等待时长"
    Idle --> InMeeting: "专用会议软件分数 >= 65 (发出 MeetingStarted)"
    PendingHold --> Idle: "等待期间音频中断"
    PendingHold --> InMeeting: "持续满足条件 (微信 5s / 浏览器 3s / 白名单默认 1s, 发出 MeetingStarted)"
    InMeeting --> EndingGrace: "当前会议应用音频消失且无更高优先级新会议触发"
    EndingGrace --> InMeeting: "宽限期内同应用或新会议恢复活跃"
    EndingGrace --> Idle: "静默满 end_grace_secs (默认 15s, 发出 MeetingEnded)"
```

**图 5：会议自动检测状态机（`MeetingDetectionState`）**

---

## 6. 关键平台设计与架构决策

### 决策 D1：macOS 采用 CoreAudio Process Tap（非沙盒直发），弃用 ScreenCaptureKit 与虚拟声卡

- **回应关注点**：macOS 权限体验、系统兼容性、不破坏系统音频路由、蓝牙耳机稳定性。
- **核心约束与设计**：
  - 系统基线要求 macOS ≥ 14.4，通过 `cidre` 创建私有全局排除型 Process Tap（`stereoGlobalTapButExcludeProcesses`，排除自身及黑名单 `AudioObjectID`），挂接到私有 `AggregateDevice` 上以 IOProc 采集。
  - **严禁同进程启用 Apple VPIO**：实测表明同进程开启 VPIO 会静默破坏 Process Tap 并导致会议软件麦克风异常。
  - **空闲时销毁 Tap**：`Idle` 状态不持有 Tap 与聚合设备，确保菜单栏紫色系统音频录制指示灯熄灭。
  - **默认关闭 `kAudioSubTapDriftCompensationKey`**：实机（含 AirPods 4 HFP）验证发现开启系统子 Tap 漂移补偿在部分蓝牙切换场景下反而引发异常，因此默认 `false`，由自研 `EmpiricalSampleRateEstimator` + `rubato` 承担抗漂移。
  - **进程归户五级回退**：针对 Electron / WebView / Helper 子进程，按 `OutermostAppBundle -> ResponsibilityXpc -> ParentProcessChain (≤12跳) -> CoreAudioBundleId -> ProcessNameFallback` 归户，并显式拦截常见终端壳（Terminal、iTerm2、Warp、Ghostty、Alacritty 等）防止命令行工具误归户到终端本身。
- **放弃的备选方案**：
  - *ScreenCaptureKit*：需申请重型的“屏幕录制”权限且弹窗和审核摩擦大。
  - *虚拟声卡（如 BlackHole）*：需要用户手工安装驱动并配置多输出聚合设备，普通用户维护成本高且易断声。

### 决策 D2：Windows 采用 WASAPI 双层采集（Process Loopback 主采 + Device Loopback 自动降级）

- **回应关注点**：在绕过蓝牙 HFP Bypass 静音缺陷的同时，兼容 Windows 静默吞掉通信类音频流的系统缺陷。
- **核心约束与设计**：
  - **本地麦克风红线**：Windows 端不经由 `cpal` 采麦，而是通过 `WindowsMicCapture` 直连原生 WASAPI 共享模式，按设备原生 `GetMixFormat()` 采集并**硬编码 `autoconvert: false`（严禁传 `AUDCLNT_STREAMFLAGS_AUTOCONVERTPCM`）**，彻底规避 Windows 11 24H2/25H2 在通信耳机上静默衰减 -82 dB 的系统缺陷，重采样统一交给 `rubato`。
  - **Process Loopback 规范**：经由 `ActivateAudioInterfaceAsync(VIRTUAL_AUDIO_DEVICE_PROCESS_LOOPBACK)` 异步激活（参数堆固定 `Pin<Box<...>>` 防止 4 秒超时后 `mmdevapi.dll` 访问悬垂栈内存，取完结果后立即释放 `IActivateAudioInterfaceAsyncOperation`），直接请求 48 kHz 立体声 float32，**绝不调用** `GetMixFormat` / `IsFormatSupported` / `GetDevicePeriod` / `GetBufferSize` / `IAudioClock` 等 Process Loopback 不支持的接口。
  - **两级自动降级与极端冲突告警**（`WindowsLoopbackFallbackMachine`）：
    1. 命中通信兼容列表（新版 Teams `ms-teams.exe`/`msteams_*`、WhatsApp、8x8）立即切至 `DeviceLoopback`；
    2. 或在 `ProcessLoopback` 未曾录到有效声音（RMS `< 0.001`）且检测到活跃会议渲染会话或端点峰值 `>= 0.01` 持续满 `zero_timeout`（默认 3 秒）时自动降级至 `DeviceLoopback`；
    3. `DeviceLoopback` 启用独立 `SilentRenderKeepalive` 静音渲染线程，确保系统无声间隙时钟仍持续回调；
    4. 若降级后仍持续静音 `>= 5 s`（典型诱因：`AudioCategory_Communications` 与蓝牙 HFP Bypass 同时触发），立即发出 `WindowsExtremeLoopbackConflict` 告警并给出明确操作指引。
  - **QPC 时钟对齐**：`QpcTimelineAligner` 基于数据包 `pu64QPCPosition`（100 ns 刻度）检测丢包，超过 `20 ms` 抖动容差且 `<= 80 ms`（严格小于混流 100 ms 偏斜阈值）时补静音，超过 `80 ms` 或时间戳异常/回退时重锚。

### 决策 D3：60 秒 PCM16 WAV 防断电切片 + 后台异步封存 + 独立双轨 Ogg Opus

- **回应关注点**：异常断电/崩溃零丢稿、上传带宽与磁盘占用控制、双轨说话人分离不串扰、开源许可证合规。
- **核心设计**：
  - **采集态瞬态无损切片**：录制中每 60 秒落盘一个独立 PCM16 WAV 切片（每秒刷 OS 缓冲，轮转和结束时回写 RIFF 头并 `fsync`），仅作本机崩溃恢复瞬态中间文件；停录封存为 `audio.ogg` 后立即清理。即使进程被 `SIGKILL` 或断电，重启时 `recover_incomplete_sessions` 仍可依据文件实际字节数恢复残缺切片、重建 `session.json` 并统一封存为 `audio.ogg`。
  - **原子发布与损坏隔离**：封存先写入 `outbox/.tmp-<id>-<pid>-<seq>/`，全文件 `fsync` 后通过原子 `rename` 成为 `outbox/<id>/`；若发现已有同名损坏目录，重命名为 `.corrupt-*` 隔离保留而非删除。
  - **独立双轨 Ogg Opus（`opus-pure`，BSD-3-Clause）**：采用纯 Rust 零 C/FFI 实现，固定 48 kbps（每声道 24 kbps VBR），内部实例化**两个完全独立的单声道 CELT 编码器**（`Application::RestrictedLowDelay`），封装为 RFC 7845 `mapping_family = 1, streams = 2, coupled = 0, mapping = [0, 1]`。相比标准耦合立体声，数学上彻底杜绝左右声道（“我”与“远端”）能量串扰；相比 MP3（LAME），规避 LGPL 传染风险。

### 决策 D4：跨平台本机控制面安全与凭证隔离

- **回应关注点**：防止同机其他用户操控录制或窃取 `auth_token`，防止 CLI 与桌面端并发修改写坏配置。
- **核心设计**：
  - Unix 数据目录 `0700`、`config.json` 与 `control.sock` 均为 `0600`；Windows Named Pipe 使用仅授权当前用户 SID 与 `SYSTEM` 的受保护 SDDL DACL，禁止远程连接，客户端连接时用 `SECURITY_ANONYMOUS` 并校验管道所有者 SID。
  - 配置修改统一经 `.config.lock`（`flock` / `LockFileEx`）串行化并采用“临时文件 + `fsync` + 原子 `rename`”写入；桌面端附带 `credential_fingerprint` 做乐观并发校验。
  - 更换 `server_url` 时强制禁止隐式复用绑定在旧地址上的 `auth_token`；连通性探测固定 `max_redirects(0)`，杜绝 30x 跳转泄露 `Authorization` 头。

### 决策 D5：采集引擎抽离为 `heard_recorder` 库供 `apps/desktop` 单进程内嵌

- **回应关注点**：桌面端需要实时状态推送、托盘交互与统一进程权限身份（避免 macOS 双进程分别申请 TCC 权限），同时保持无头 CLI 的简洁与独立可测。
- **核心设计**：所有守护进程编排逻辑收敛在 `src/runtime.rs` 的 `RecorderRuntime`，CLI `daemon` 调用 `run_blocking`，`apps/desktop` 调用 `spawn` 拿到 `RecorderRuntimeHandle`。依赖严格单向（`desktop -> recorder`），不在 `apps/recorder` 引入任何 UI 依赖。

---

## 7. 资源约束、质量属性与已知限制

### 资源预算与关键上限

| 资源 / 指标 | 约束值 | 实现位置 |
| --- | --- | --- |
| 内存预录缓冲（`PreRollBuffer`） | 硬上限 **4 MiB**（每帧 5 字节，48 kHz 最多约 17.47 秒） | `src/preroll.rs` |
| 单轨无锁环形缓冲 | `192,000` 个 `f32`（约 750 KiB，48 kHz 下约 4 秒抗抖动余量） | `src/runtime.rs` |
| 封存与上传内存复杂度 | **O(1)** 流式处理（64 KiB 拷贝块 + 流式 `MultipartUploadReader`） | `src/chunker.rs`, `src/uploader.rs` |
| 单段暂存 WAV 上限 | 单个暂存切片受 `4 GiB` RIFF 32-bit 上限约束（`chunk_secs <= 22369`）；封存产物为 `ogg_opus`，会话总时长无 WAV 4 GiB 限制 | `src/chunker.rs`, `src/mixer.rs` |
| IPC 消息 / 并发上限 | 单条消息 `1 MiB`（配置快照 `768 KiB`）、`32` 并发连接、`64` 排队请求、`5 s` 超时 | `src/cli.rs` |

### 已知系统盲区与待实测项

- **不可消除的平台盲区**：
  1. 手机端通话/微信语音无法经由电脑音频栈采集（走服务端外部导入）。
  2. 同一浏览器内多个标签页共享同一个浏览器音频进程，系统层无法按标签页拆分排除。
  3. Windows Process Loopback 单流仅接受单个排除 `TargetProcessId`，当多个黑名单娱乐播放器同时播放时只能排除其中首个活跃进程树。
- **尚未完成真机实测的项（明示状态）**：
  - **Windows 10 22H2+ / 11 真机端到端实测**：目前 Windows 采集（Process Loopback、Teams 降级到 Device Loopback、静音保活、原生 WASAPI 麦克风、`IAudioSessionManager2` 会议感知）与 Named Pipe 控制面均已通过单元测试及 `x86_64-pc-windows-gnu` 交叉编译检查，待在 Windows 真机结合真实会议软件与蓝牙耳机完成录音质量与自愈实测。
