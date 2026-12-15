# Heard Desktop（`apps/desktop`）

`apps/desktop` 是 `heard` 的跨平台原生桌面托盘与设置端（支持 macOS 与 Windows）。它在单进程内直接嵌入采集核心 [`apps/recorder`](../recorder/README.md)，提供菜单栏/系统托盘控录、自动会议检测开关、上传队列状态、服务端连接配置、应用白名单/黑名单管理以及权限与诊断视图。

## 核心能力

- **单进程内嵌采集核心**：直接运行 `heard_recorder::runtime::RecorderRuntime`，在 macOS 上保持单一权限身份（`app.heard.desktop`），同时继续暴露本机控制接口（macOS `control.sock` / Windows Named Pipe），与 `heard-recorder` CLI 及外部控制脚本兼容。
- **常驻轻量，无浏览器内核**：基于 `longbridge/nsh` 0.9.0 纯 Rust 原生界面模式（`default-features = false`），无 WebView、无 QuickJS、无额外辅助进程；全依赖满足 MIT / Apache-2.0 / BSD 等宽松许可证要求。
- **开会自动录 + 手动一键录**：支持按会议应用自动触发录音、带标题与标签手动开录、断电分段保存与离线上传队列（`outbox`）。
- **严守架构边界**：只负责采集控制、本地队列与基础配置，不包含转写、LLM、数据库或搜索逻辑；录音封存后由桌面端主动通过 HTTP 上传至 `apps/server`。
- **中英文双语界面**：默认跟随操作系统语言，可在设置页即时切换简体中文或英文。

## 当前状态与限制

| 平台 | 最低系统要求 | 当前状态 | 已知说明 |
| --- | --- | --- | --- |
| **macOS（Apple Silicon）** | macOS 14.4+ | **已实机验证** | Release 流水线目前仅产出 `arm64`（Apple Silicon）DMG；未配置 Apple Developer ID 公证时为本地 ad-hoc 签名，首次打开需移除隔离属性，每次升级需重授隐私权限。 |
| **Windows（x64）** | Windows 10 22H2 (19045)+ / Windows 11 | **尚未在 Windows 真机实测** | 已完成 `x86_64-pc-windows-gnu` 交叉编译检查、单元测试、Inno Setup 用户级安装器与便携包脚本及 Release 构建流水线；真机常驻内存、中文输入法、高 DPI 与 WASAPI 共存待实机验证。 |

其他边界与限制：

- 桌面端本身**不处理转写或生成纪要**，必须连接到已运行的 `apps/server` 后才会自动上传录音（未连接时录音暂存在本机上传队列中）。
- 受操作系统限制，同一浏览器多个标签页的声音无法拆分；手机通话或外部硬件录音请通过 `apps/server` 其他收件箱入口导入。

## 快速开始

### 方式一：安装预构建包（终端用户）

从项目的 GitHub Releases 页面下载对应安装包：

- **macOS (Apple Silicon)**：下载 `Heard-<version>-macos-arm64.dmg`，挂载后将 `Heard.app` 拖入「应用程序（Applications）」并启动。
- **Windows (x64)**：下载 `Heard-<version>-windows-x64-setup.exe`（免管理员权限，安装至 `%LOCALAPPDATA%\Programs\Heard`）或解压 `Heard-<version>-windows-x64-portable.zip` 后运行 `heard-desktop.exe`。

首次启动且尚未配置服务端地址时，应用会自动弹出设置窗口并显示引导清单。填入 `apps/server` 地址与访问 Token、授予录音权限并开启自动录音即可开始使用。详细步骤见 [使用指南](docs/usage.md)。

### 方式二：从源码本地运行（开发者）

需要 Rust `1.97+` 工具链（`edition = "2024"`）：

```bash
cd apps/desktop
# 运行桌面端并主动打开设置窗口
cargo run -- --open-settings
```

在 Windows 上编译前需先设置较大的编译器栈空间：

```powershell
$env:RUST_MIN_STACK = "268435456"
cd apps/desktop
cargo run -- --open-settings
```

## 文档导航

| 文档 | 面向读者 | 内容说明 |
| --- | --- | --- |
| [使用指南](docs/usage.md) | 终端用户 | macOS / Windows 安装与权限授权、连接 `apps/server`、托盘日常操作、应用名单管理与常见故障排查 |
| [配置与参考](docs/configuration.md) | 进阶用户 / 运维 / 开发者 | CLI 参数、环境变量、数据目录与控制接口路径、`config.json` / `desktop.json` 完整字段表、打包参数与发布 Secrets |
| [开发、打包与发布](docs/development.md) | 开发者 / 维护者 | 工具链要求、源码结构、许可证审计、本地测试与交叉检查、macOS / Windows 本地打包与 GitHub Actions 流程 |
| [组件架构说明](docs/architecture.md) | 维护者 / 架构评审 | 模块边界、单进程内嵌 `RecorderRuntime` 线程与消息流、跨平台差异、`nsh` 0.9.0 选型权衡与未实测项 |

相关跨组件文档：

- 整仓四层架构与数据流：[docs/architecture.md](../../docs/architecture.md)
- 桌面端 GUI 选型基准与 ADR：[docs/desktop-gui-adr.md](../../docs/desktop-gui-adr.md)
- 底层采集器与 CLI：[apps/recorder/README.md](../recorder/README.md)
- 服务端部署与配置：[apps/server/README.md](../server/README.md)
