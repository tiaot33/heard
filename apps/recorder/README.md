# apps/recorder（Rust 电脑极简双轨内录器）

> 待初始化 Crate。核心定位：**只采集、切片、上传，不做转写/LLM/搜索。**

## 核心职责
1. **双轨黑名单采集**：左声道 = 本地麦克风（`[我]`），右声道 = 远端系统声音（黑名单排除音乐/视频软件）。
2. **平台原生后端**：
   * macOS ≥ 14.4：CoreAudio Process Tap（`cidre`），非沙盒 + Developer ID 公证，禁同进程 VPIO，配 AirPods 断流 Watchdog 与采样率防护。
   * Windows：Process Loopback（`wasapi-rs`）为主 + `AudioCategory_Communications` 静默时自动降级设备级 Loopback；采麦用 `cpal` 2026-06+ 修复版，禁 `AUTOCONVERTPCM`。
3. **会议感知与防丢**：检测国内外主流会议软件（腾讯会议/飞书/钉钉/企业微信/微信/Zoom/Teams/浏览器），带 10 秒内存预录与 60 秒切片落盘（WAV / 48 kbps 立体声 Opus）。
4. **断网续传**：按 [contracts/ingest-meta.schema.json](../../contracts/ingest-meta.schema.json) 上传至 `apps/server` 的 `POST /api/v1/ingest/upload`（或本地同步目录）。

动工前请先通读 [docs/research/desktop-meeting-audio-capture/report.md](../../docs/research/desktop-meeting-audio-capture/report.md) 与 [verify.md](../../docs/research/desktop-meeting-audio-capture/verify.md)。
