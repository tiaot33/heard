# apps/recorder（Rust 电脑极简双轨内录器）

核心定位：**只采集、切片、上传，不做转写、LLM、数据库或搜索。**

- **当前状态**：
  - **macOS（≥ 14.4）**：纯命令行、`daemon`、Opus 编码与 `config.json` 持久化热更新已完成并实机验证（含 AirPods 4 HFP 切换）。
  - **Windows（10 22H2+ / 11）**：WASAPI Process Loopback 主采集、`AudioCategory_Communications` 静音自动降级、5 秒极端冲突告警、`IAudioSessionManager2` 会议感知与 Named Pipe 控制面已实现并通过单测与交叉编译检查，**尚待 Windows 真机实测**。
  - **桌面托盘与设置界面**：已独立落地在 [apps/desktop](../desktop/README.md)（基于 `longbridge/nsh` 0.9.0 纯 Rust 单进程内嵌 `heard_recorder` 库，不破坏无头 CLI 的“只采不转写”边界与依赖图）。

## 已实现能力

1. **物理双轨内录（macOS + Windows）**：左声道 = 本地麦克风（`[我]`），右声道 = 系统远端声音。macOS 走 CoreAudio Process Tap（`cidre`，非沙盒、禁同进程 VPIO、停录销毁 Tap 熄灭紫灯）；Windows 走 `wasapi` Process Loopback 主采 + `AudioCategory_Communications` 静音自动降级设备级 Loopback（严禁本地麦 `AUTOCONVERTPCM`，`pu64QPCPosition` 时钟对齐）。
2. **AirPods / 蓝牙 HFP 自愈**：独立 SPSC 无锁环形缓冲、基于 `mSampleTime`/`mHostTime` 的采样率追踪、`rubato` 抗混叠重采样、单调墙钟补零防错位、1.5 秒防抖断流/全零 Watchdog（新 UUID 重建 Tap，期间本地麦不中断）。实机验证默认关闭 `kAudioSubTapDriftCompensationKey`。
3. **三层进程归户、黑名单与会议感知**：默认全局系统内录 + 娱乐进程黑名单排除（屏蔽音乐/视频播放器），支持国内及海外会议软件（腾讯会议、飞书、钉钉、企业微信、微信语音、Zoom、Teams、FaceTime、浏览器）加权检测与 10 秒纯内存预录（≤ 4 MB）。
4. **防断电切片、Ogg Opus 压缩与离线续传**：每 60 秒以无损 PCM16 WAV 切片落盘（`fsync`），停录与异常重启后台异步封存为无损 WAV（默认）或纯 BSD-3-Clause `opus-pure` 48 kbps 独立双轨 Ogg Opus（`--audio-codec ogg_opus`，左右声道零串扰）及符合 [contracts/ingest-meta.schema.json](../../contracts/ingest-meta.schema.json) 的 `meta.json`（含 SHA-256），按会话独立目录落入 `outbox/` 并流式上传至 `POST /api/v1/ingest/upload`。
5. **持久化配置与本机控制面**：支持 `config.json`（`0600`）持久化与运行期热更新，通过 Unix Socket（macOS）/ Named Pipe（Windows）暴露 `status` / `start` / `stop` / `config get|set` / `blacklist` / `outbox`，并抽离为可复用 `heard_recorder` 库供 [apps/desktop](../desktop/README.md) 单进程内嵌。

## 环境与打包

macOS 要求系统版本 ≥ 14.4，并已安装 Rust `stable` 工具链。因为系统音频捕获权限（`kTCCServiceAudioCapture`）需要带 `Info.plist` 的 `.app` 包才能触发授权弹窗，日常录制请使用打包脚本生成的 `HeardRecorder.app`：

```bash
./apps/recorder/scripts/bundle-macos-app.sh
```

默认使用 ad-hoc 签名（`CODESIGN_IDENTITY="-"`），产物输出到 `apps/recorder/target/macos/HeardRecorder.app`。对外分发或避免每次重新编译重弹权限时，可传入自己的签名身份：

```bash
CODESIGN_IDENTITY="Developer ID Application: Your Name (TEAMID)" ./apps/recorder/scripts/bundle-macos-app.sh
```

## 常用命令

以下示例用 `REC` 指代打包后的二进制路径：

```bash
REC=./apps/recorder/target/macos/HeardRecorder.app/Contents/MacOS/heard-recorder
```

1. **查看音频设备与检测活跃会议（不触发系统录音权限弹窗）**：

```bash
$REC devices
$REC detect
$REC detect --watch
```

2. **单次实录双轨 WAV（首次运行通过 `open` 启动 `.app` 以弹出系统权限授权）**：

```bash
open -W -n ./apps/recorder/target/macos/HeardRecorder.app \
  --args record --output /tmp/heard-test.wav --duration 30
```

3. **开启自动会议感知 + 10 秒预录 + 60 秒防断电切片并上传到服务端**：

```bash
open -W -n ./apps/recorder/target/macos/HeardRecorder.app \
  --args daemon \
  --auto-detect \
  --server-url http://127.0.0.1:8080 \
  --auth-token replace-with-strong-secret
```

4. **持久化配置热更新、本机控录、黑名单与离线队列管理**（写入 `config.json` 并热更新运行中的 `daemon`）：

```bash
$REC config get
$REC config set --server-url http://127.0.0.1:8080 --auth-token replace-with-strong-secret \
  --auto-detect true --audio-codec ogg_opus
$REC status --json
$REC start --title-hint "产品周会" --tag 周会
$REC stop
$REC blacklist get
$REC blacklist add com.netease.163music
$REC outbox list
$REC outbox flush --server-url http://127.0.0.1:8080 --auth-token replace-with-strong-secret
```

## 测试与开发

```bash
cd apps/recorder
cargo test
cargo clippy --all-targets -- -D warnings -W clippy::undocumented_unsafe_blocks

# Windows 交叉编译类型检查（在 macOS/Linux 上）
cargo check --target x86_64-pc-windows-gnu --all-targets
```

底层机制、蓝牙耳机深坑与 Windows 采集设计依据见 [docs/research/desktop-meeting-audio-capture/report.md](../../docs/research/desktop-meeting-audio-capture/report.md) 与 [verify.md](../../docs/research/desktop-meeting-audio-capture/verify.md)。
