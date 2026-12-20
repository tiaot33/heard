# apps/recorder（电脑极简双轨内录器）

`apps/recorder` 是 `heard` 的跨平台电脑音频采集组件（Rust crate `heard-recorder`，二进制 `heard-recorder`，复用库 `heard_recorder`）。

**核心定位**：只负责电脑双轨录音、防断电切片、封存与上传到收件箱，不承担转写、大语言模型、数据库或搜索职责。

## 核心能力

- **物理双轨分离采集**：左声道固定录本地麦克风（代表“我”），右声道录系统远端会议声音；正式切片录制统一封存为纯 Rust BSD-3-Clause 48 kbps 独立双轨 Ogg Opus（`ogg_opus`，左右声道零串扰，约 21.6 MB/小时），并保留 `-o` 单文件 WAV 试录调试模式。
- **蓝牙耳机与采样率自愈**：双轨采用独立无锁 SPSC 环形缓冲与动态抗混叠重采样；macOS 侧基于时间戳实测真实采样率并配备断流/全零 Watchdog 自动重建，期间本地麦克风不中断。
- **会议感知、预录与娱乐进程排除**：默认全局系统内录并排除内置音乐/视频黑名单（支持自定义增删与按条开关）；支持 13 类内置会议软件家族与自定义白名单自动触发录制，搭配最高 4 MiB 内存预录缓冲（默认 10 秒）。
- **防断电切片与离线可靠续传**：默认每 60 秒以 PCM16 WAV 切片落盘并 `fsync`；停录或异常崩溃重启后异步封存为单文件与 `meta.json`（含 SHA-256），写入 `outbox/` 并流式上传至 `POST /api/v1/ingest/upload`，断网指数退避重试。
- **持久化配置热更新与复用核心库**：`config.json` 支持运行期热更新，通过 Unix Socket（macOS）或 Named Pipe（Windows）暴露本机控制面；核心运行时 `RecorderRuntime` 已抽离为 `heard_recorder` 库，供 [apps/desktop](../desktop/README.md) 单进程直接内嵌。

## 当前状态与已知限制

| 平台 / 形态 | 当前状态 | 说明 |
| --- | --- | --- |
| macOS（≥ 14.4）无头 CLI 与 `daemon` | **已实现并实机验证** | 已验证 CoreAudio Process Tap、AirPods 4 HFP 切换自愈、Ogg Opus 编码、`config.json` 热更新与离线续传。 |
| Windows（10 22H2+ / 11）无头 CLI 与 `daemon` | **已实现，待真机实测** | WASAPI Process Loopback 主采、`AudioCategory_Communications` 自动降级、5 秒极端冲突告警、Named Pipe 控制面均已通过单测与 `x86_64-pc-windows-gnu` 交叉检查，尚未在 Windows 真机完成端到端实测。 |
| 桌面托盘与设置界面 | **独立维护于 `apps/desktop`** | 基于 `longbridge/nsh` 0.9.0 内嵌 `heard_recorder` 库，参见 [apps/desktop/README.md](../desktop/README.md)。 |

**已知限制（架构级边界，非临时缺陷）**：
- **手机通话与微信手机端语音**无法被电脑采集端覆盖，需走服务端外部音频导入通道。
- **同一浏览器多标签页音频**在系统层混在同一个浏览器音频进程中，无法按标签页拆分排除。
- **Windows Process Loopback 排除粒度**：Windows 系统 API 每次仅允许排除单个目标进程树 PID（优先排除当前活跃的黑名单娱乐进程根 PID，若无则排除自身），无法像 macOS 一样同时排除多个并行播放的娱乐应用。
- **Windows 极端冲突场景**：当会议软件走 `AudioCategory_Communications`（如新版 Teams 桌面端）且同时使用蓝牙耳机 HFP Bypass 时，Process Loopback 与 Device Loopback 可能均录到静音；程序会在 5 秒后发出告警提示切换网页版会议或有线/USB 耳机。

## 最短上手路径（macOS）

macOS 的系统音频捕获权限（`kTCCServiceAudioCapture`）要求通过带 `Info.plist` 的 `.app` 包启动才能弹出授权框。先打包再试录：

```bash
# 1. 构建并 ad-hoc 签名 HeardRecorder.app（需 macOS >= 14.4 与 Rust stable）
./apps/recorder/scripts/bundle-macos-app.sh

# 2. 定义快捷路径，检查音频设备与当前活跃进程（不触发系统录音权限弹窗）
REC=./apps/recorder/target/macos/HeardRecorder.app/Contents/MacOS/heard-recorder
$REC devices
$REC detect

# 3. 通过 open 启动 .app 执行 15 秒双轨试录（首次运行会弹出麦克风与系统音频权限提示）
open -W -n ./apps/recorder/target/macos/HeardRecorder.app \
  --args record --output /tmp/heard-test.wav --duration 15
```

若要长期后台自动录会议并上传到 `apps/server`，请先配置服务端地址与令牌再启动 `daemon`，完整步骤见 [docs/usage.md](docs/usage.md)。

Windows 用户请直接用 `cargo build --release` 构建 `heard-recorder.exe`，用法与参数参考见 [docs/usage.md](docs/usage.md) 与 [docs/configuration.md](docs/configuration.md)。

## 文档导航

| 文档 | 目标读者 | 解决什么问题 |
| --- | --- | --- |
| [docs/usage.md](docs/usage.md) | 无头命令行 / `daemon` 用户 | 打包授权、单次录制、后台自动检测、运行中控录、离线队列与常见问题排障 |
| [docs/configuration.md](docs/configuration.md) | 配置与接口查阅者 | `config.json` 全量字段、环境变量、全部 CLI 参数、IPC 协议与 `outbox/` / `meta.json` 契约 |
| [docs/development.md](docs/development.md) | 组件开发者 | 环境要求、源码模块映射、依赖许可证红线、构建测试命令与被 `apps/desktop` 嵌入的边界 |
| [docs/architecture.md](docs/architecture.md) | 维护者与架构评审者 | 组件上下文、双轨混流与抗漂移机制、状态机、macOS/Windows 平台红线决策与资源约束 |

相关跨组件文档：
- 音频上报元数据契约：[contracts/ingest-meta.schema.json](../../contracts/ingest-meta.schema.json)
- 桌面会议内录底层调研与独立核查：[docs/research/desktop-meeting-audio-capture/report.md](../../docs/research/desktop-meeting-audio-capture/report.md)、[verify.md](../../docs/research/desktop-meeting-audio-capture/verify.md)
- 桌面托盘外壳：[apps/desktop/README.md](../desktop/README.md)
