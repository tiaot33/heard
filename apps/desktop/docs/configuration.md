# Heard Desktop 配置与参考

本文档为 `apps/desktop` 的精确技术参考，覆盖全部命令行参数、环境变量、文件与本地控制接口路径、`config.json` / `desktop.json` 字段规格、打包脚本参数以及 CI/Release 签名公证配置。所有项均以当前源码为准。

---

## 1. 命令行参数（`heard-desktop`）

入口源码：`apps/desktop/src/main.rs`

| 参数 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `--data-dir <path>` | 路径 | 按平台默认目录解析（见第 3 节） | 指定数据目录，覆盖环境变量 `HEARD_RECORDER_DATA_DIR` 与默认路径。不存在时自动创建。 |
| `--server-url <url>` | 字符串 | 无（回退到环境变量或 `config.json`） | 本次启动临时覆盖 `apps/server` 地址，优先级高于 `HEARD_SERVER_URL` 和 `config.json`；不会自动改写磁盘配置。 |
| `--auth-token <token>` | 字符串 | 无（回退到环境变量或 `config.json`） | 本次启动临时覆盖服务端访问 Token，优先级高于 `HEARD_AUTH_TOKEN` 和 `config.json`。 |
| `--open-settings` | 布尔标志 | 未指定时仅在未配置服务端地址时自动开窗 | 启动时强制显示「Heard 设置」窗口（即使已配置服务端地址）。 |
| `--harness-sock <path>` | 路径 | 无 | **仅限调试**：仅在 `unix` + `debug_assertions` + `--features test-harness` 编译时生效，监听本地调试自动化 Unix 套接字（详见下方）。Release 打包脚本会强制拒绝含此功能的二进制。 |

### 调试自动化套接字协议（`--harness-sock`）

源码：`apps/desktop/src/harness.rs`（仅限 macOS 同 UID 进程连接，单行上限 64 KiB，读写超时 2 秒，套接字权限 `0600`）。向套接字发送以下纯文本单行命令返回单行 JSON：

| 命令 | 返回 / 行为 |
| --- | --- |
| `ping` | 返回 `pid`、`rss_mb`、`window_open`、`quick_start_open`、`ready_count`、`last_open_latency_ms` 及完整 `status` 快照 |
| `open_settings` | 打开并聚焦设置窗口，记录冷/热开启耗时 |
| `close_settings` | 隐藏设置窗口 |
| `open_quick_start` | 打开「开始录音」快捷窗 |
| `close_quick_start` | 隐藏快捷窗 |
| `toggle_advanced` | 切换「高级设置与诊断」折叠状态 |
| `quit` | 触发优雅停机并退出进程 |

---

## 2. 运行时环境变量

| 环境变量 | 生效模块 | 优先级与行为 |
| --- | --- | --- |
| `HEARD_RECORDER_DATA_DIR` | `heard_recorder::meta` | 低于 `--data-dir`，高于平台默认数据目录；非空时指定数据目录。 |
| `HEARD_SERVER_URL` | `heard_recorder::cli` | 低于 `--server-url`，高于 `config.json` 的 `server_url`。设置后界面标签会标注「已由命令行或环境变量指定」。 |
| `HEARD_AUTH_TOKEN` | `heard_recorder::cli` | 低于 `--auth-token`，高于 `config.json` 的 `auth_token`。 |
| `HEARD_DATA_DIR` | `heard_recorder::cli` | 可选，指向同机 `apps/server` 数据目录；当 `server_url` 指向回环地址且未显式配置 Token 时，优先从此目录安全读取 `0600` 权限的 `auth_token` 文件。 |
| `LC_ALL` / `LC_MESSAGES` / `LANG` | `heard_desktop::platform` | 仅在 `desktop.json` 语言为 `"auto"` 且操作系统语言 API 未返回有效标签时按顺序回退；匹配 `zh` / `zh-*` 解析为简体中文，其余非空值或全空均回退为英文。 |
| `HOME` | `heard_desktop::platform` / `heard_recorder::meta` | macOS 上用于定位 `~/Library/Application Support/heard-recorder` 与扫描 `~/Applications`。 |
| `APPDATA` / `LOCALAPPDATA` / `USERPROFILE` | `heard_recorder::meta` | Windows 上按 `APPDATA` → `LOCALAPPDATA` → `USERPROFILE\AppData\Roaming` → 系统临时目录顺序解析默认数据目录。 |

> **服务端凭证覆盖安全规则**：若通过 `--server-url` 或 `HEARD_SERVER_URL` 指定了与 `config.json` 不同的服务端地址，但未显式传入 `--auth-token` 或 `HEARD_AUTH_TOKEN`，运行期会**拒绝复用** `config.json` 中原本绑定在旧地址上的 `auth_token` 并报错退出，防止令牌泄露给错误主机。

---

## 3. 数据目录、文件与控制接口路径

### 默认数据目录（`<data_dir>`）

| 平台 | 默认路径 |
| --- | --- |
| **macOS** | `~/Library/Application Support/heard-recorder` |
| **Windows** | `%APPDATA%\heard-recorder`（依次回退 `%LOCALAPPDATA%\heard-recorder`、`%USERPROFILE%\AppData\Roaming\heard-recorder`、`%TEMP%\heard-recorder`） |
| **Linux**（仅开发/测试） | `~/.local/share/heard-recorder` |

### 目录内文件与本地控制接口

| 路径 | 权限 / 协议 | 用途 |
| --- | --- | --- |
| `<data_dir>/config.json` | Unix 原子写入 `0600` | 采集、自动检测、名单与上传核心配置，与 `heard-recorder` CLI 共享。 |
| `<data_dir>/.config.lock` | 排他文件锁 | 协调桌面端与 CLI 对 `config.json` 的并发修改。 |
| `<data_dir>/desktop.json` | Unix 原子写入 `0600` | 桌面端专属偏好设置（当前仅存界面语言 `language`）。 |
| `<data_dir>/outbox/` | 目录 | 待上传与永久失败的录音会话目录（含音频文件、`meta.json`、`upload_state.json` 及 `.locks/`）。 |
| `<data_dir>/uploaded/` | 目录 | 启用 `retain_uploaded: true` 时存放已上传成功的本地副本。 |
| `<data_dir>/control.sock`（macOS / Unix） | Unix 域套接字（单条消息上限 1 MiB） | 兼容 `heard-recorder status / start / stop / config` 与外部控录的本地 IPC 端点。 |
| `\\.\pipe\heard-recorder-<hash>`（Windows） | Windows Named Pipe | `<hash>` 为规范化 `<data_dir>` 路径的 SHA-256 前 16 字节（32 位小写十六进制），隔离不同数据目录实例。 |

---

## 4. `config.json` 配置项参考

桌面端设置页读写 `<data_dir>/config.json`（结构体 `heard_recorder::cli::RecorderConfig`）。保存时桌面端会计算最小差异补丁（`SettingsSaveDelta`）并校验凭证指纹，不会覆盖未修改字段或并发通过 CLI 写入的其他配置。

| `config.json` 字段 | 设置页位置 | 类型 | 默认值 | 校验规则与说明 |
| --- | --- | --- | --- | --- |
| `server_url` | 连接服务端 → 服务端地址 | `string \| null` | `"http://127.0.0.1:4327"` | 必须为 `http://` 或 `https://` 开头；最长 `2048` 字节；禁止空白字符、控制字符、内嵌账密（`user:pass@`）、查询串 `?` 和片段 `#`；支持 IPv4、域名与 `[IPv6]:port`；显式清空后落盘为 `null`。 |
| `auth_token` | 连接服务端 → 访问 Token | `string \| null` | `null`（回环地址自动发现本机 `0600` 密钥） | 对应 `apps/server` 的 `HEARD_AUTH_TOKEN` / `server.auth_token`。清空 `server_url` 时不允许同时提交新 Token；修改 `server_url` 时不允许沿用旧 Token。 |
| `retain_uploaded` | 连接服务端 → 上传成功后在本机保留一份录音 | `bool` | `false` | `true` 时上传成功后移动到 `<data_dir>/uploaded/`；`false` 时删除本地 outbox 副本。 |
| `auto_detect` | 自动录音 → 开会时自动录音 | `bool` | `true` | 切换此开关会**立即生效并落盘**，无需点击「保存设置」。macOS 仅在授予录音权限后自动启动采集，未授权时保持等待状态不弹出告警循环。 |
| `preroll_secs` | 高级设置与诊断 → 会议开始前预录（秒） | `u32` | `0` | 范围 `0..=60` 整数；默认 `0`（关闭预录缓冲，平时不常驻占用麦克风，检测到会议再启动录音）。 |
| `end_grace_secs` | 高级设置与诊断 → 会议结束后再录（秒） | `f64` | `15` | 必须为大于 `0` 的有限浮点数（且不超出系统计时器可表示范围）。 |
| `chunk_secs` | 高级设置与诊断 → 防断电分段（秒） | `u32` | `60` | 范围 `1..=22369` 整数（上限保证单分段暂存 WAV 不超过 RIFF 4 GiB 容量限制；封存统一为 48 kbps 独立双轨 Ogg Opus）。 |
| `whitelist_trigger_hold_secs` | 高级设置与诊断 → 自定义会议应用持续多久才开始录（秒） | `u64` | `1` | 范围 `0..=60` 整数；控制自定义白名单应用发声/用麦持续多久才触发自动录音。 |
| `use_builtin_meeting_apps` | 会议应用 → 使用内置会议应用列表 | `bool` | `true` | 总开关，控制是否启用内置 13 类会议应用识别规则。 |
| `disabled_builtin_meeting_apps` | 会议应用 → 内置列表单条开关 | `string[]` | `[]` | 存放用户单独禁用的内置会议应用 key（如 `"wechat"`、`"browser"`），单条上限 `256` 字节。 |
| `meeting_whitelist` | 会议应用 → 自定义列表 | `string[]` | `[]` | 用户自定义会议应用标识（规范化为小写 Bundle ID 或 `.exe` 名，自动去重排序），单条上限 `256` 字节。 |
| `use_default_blacklist` | 排除的声音 → 排除常见音乐、视频应用 | `bool` | `true` | 总开关，控制是否启用内置 35 项娱乐应用排除规则。 |
| `disabled_builtin_blacklist` | 排除的声音 → 内置列表单条开关 | `string[]` | `[]` | 存放用户取消排除的内置黑名单标识，单条上限 `256` 字节。 |
| `custom_blacklist` | 排除的声音 → 自定义列表 | `string[]` | `[]` | 用户自定义排除的应用标识（规范化小写、去重排序），单条上限 `256` 字节。与白名单冲突时**黑名单优先**。 |

> **IPC 响应体积约束**：上述所有名单组合后的序列化配置快照须小于 `768 KiB`（保证在 1 MiB IPC 上限内）。

---

## 5. `desktop.json` 桌面偏好参考

源码：`apps/desktop/src/i18n.rs`。文件位于 `<data_dir>/desktop.json`，若缺失或损坏会静默回退到默认值，不阻塞启动。

| 字段 | 类型 | 允许值 | 默认值 | 说明 |
| --- | --- | --- | --- | --- |
| `language` | `string` | `"auto"`、`"zh-CN"`、`"en"` | `"auto"` | `"auto"` 自动读取系统首选语言（macOS 通过 `CFLocaleCopyPreferredLanguages`，Windows 通过 `GetUserPreferredUILanguages` / `GetUserDefaultLocaleName`，回退 `LC_ALL`/`LC_MESSAGES`/`LANG`）。无法识别的非空标签会回退为 `"auto"`。 |

示例：

```json
{
  "language": "zh-CN"
}
```

---

## 6. 打包脚本参数与环境变量参考

### macOS：`apps/desktop/scripts/package-macos.sh`

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `--output-dir <dir>` | `apps/desktop/dist` | 产物输出目录 |
| `--version <semver>` | 读取 `apps/desktop/Cargo.toml` | 写入 `CFBundleShortVersionString` 及 DMG 文件名 |
| `--build-number <num>` | `<version>` 去掉 `-pre`/`+meta` 后的 `X.Y.Z` | 写入 `CFBundleVersion`（必须为 1~3 段点分整数） |
| `--target <triple>` | 宿主机架构 | 支持 `aarch64-apple-darwin`（`arm64`）或 `x86_64-apple-darwin`（`x64`） |
| `--sign-identity <id>` | `$CODESIGN_IDENTITY` 或 `"-"` | 签名身份；`"-"` 表示本地 ad-hoc 签名 |
| `--entitlements <path>` | `apps/desktop/macos/entitlements.plist` | 非 ad-hoc 签名时加载；脚本拒绝包含 `app-sandbox` 或 `get-task-allow` |
| `--dmg` | 关闭 | 额外生成 `Heard-<version>-macos-<arch>.dmg` |
| `--notarize` | 关闭 | 提交 Apple 公证并执行 `stapler` 装订与 `spctl` 验证（必须同时传 `--dmg` 与非 ad-hoc 签名身份） |
| `--skip-build` | 关闭 | 跳过 `cargo build --release --locked` |
| `--binary <path>` | 自动从 Cargo 输出定位 | 指定预编译二进制路径（必须同时传 `--skip-build`） |

关联环境变量：

- `CODESIGN_IDENTITY`：覆盖 `--sign-identity` 默认值。
- 公证凭据（二选一）：
  - App Store Connect API Key：`APPLE_API_KEY_PATH`、`APPLE_API_KEY_ID`、`APPLE_API_ISSUER_ID`
  - 或已存入钥匙串的 notarytool 配置：`NOTARY_KEYCHAIN_PROFILE`

### Windows：`apps/desktop/scripts/package-windows.ps1`

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `-OutputDir <dir>` | `apps/desktop/dist` | 产物输出目录 |
| `-Target <triple>` | `x86_64-pc-windows-msvc` | 支持 `x86_64-pc-windows-msvc`、`x86_64-pc-windows-gnu`、`aarch64-pc-windows-msvc` |
| `-Version <semver>` | 读取 `apps/desktop/Cargo.toml` | 版本号（符合 SemVer） |
| `-SkipBuild` | 关闭 | 跳过 `cargo build --release --locked` |
| `-BinaryPath <path>` | 自动定位 | 指定预编译 `.exe`（必须同时传 `-SkipBuild`） |
| `-Zip` | 关闭 | 生成绿色便携包 `Heard-<version>-windows-<arch>-portable.zip` |
| `-Installer` | 关闭 | 调用 Inno Setup 6（`windows/heard-installer.iss`）生成用户级安装器 `Heard-<version>-windows-<arch>-setup.exe` |

关联环境变量：

- `ISCC_PATH`：指定 `ISCC.exe` 路径（未设置时自动查找 `PATH` 与 `Inno Setup 6` 默认安装目录）。
- `WINDOWS_SIGN_SCRIPT`：自定义签名脚本路径（若设置，优先于 `.pfx` 签名，脚本接收 `-FilePath <path>`）。
- `WINDOWS_CERT_PFX_PATH` / `WINDOWS_CERT_PASSWORD`：使用 `signtool.exe`（SHA-256 + RFC 3161 时间戳）对 `heard-desktop.exe` 及生成的安装器 `.exe` 签名并校验。
- `WINDOWS_TIMESTAMP_URL`：时间戳服务器地址，默认 `http://timestamp.digicert.com`。

---

## 7. GitHub Actions Release 签名与门禁配置

流水线文件：`.github/workflows/desktop-release.yml`。未配置证书 Secrets 时，发布流程自动降级为无证书模式（macOS ad-hoc 签名 / Windows 未签名）并在 Release Notes 中如实说明。

| 分类 | 类型 | 名称 | 说明 |
| --- | --- | --- | --- |
| macOS 签名 | Secret | `APPLE_CERTIFICATE_P12_BASE64` | Developer ID Application 证书 `.p12` 的 Base64 编码 |
| macOS 签名 | Secret | `APPLE_CERTIFICATE_PASSWORD` | `.p12` 证书导出密码 |
| macOS 签名 | Secret | `APPLE_SIGNING_IDENTITY` | 签名标识，如 `Developer ID Application: Your Name (TEAMID)` |
| macOS 公证 | Secret | `APPLE_API_KEY_P8_BASE64` | App Store Connect API Key `.p8` 的 Base64 编码 |
| macOS 公证 | Secret | `APPLE_API_KEY_ID` | API Key ID |
| macOS 公证 | Secret | `APPLE_API_ISSUER_ID` | Issuer UUID |
| Windows 签名 | Secret | `WINDOWS_CERT_PFX_BASE64` | 代码签名 `.pfx` 证书的 Base64 编码 |
| Windows 签名 | Secret | `WINDOWS_CERT_PASSWORD` | `.pfx` 证书密码 |
| Windows 签名 | Variable | `WINDOWS_TIMESTAMP_URL` | 可选，自定义时间戳服务器地址（默认 DigiCert） |
| 强制门禁 | Variable | `REQUIRE_MACOS_SIGNING` | 设为 `true` 时，缺失 macOS 签名 Secrets 直接失败中止 |
| 强制门禁 | Variable | `REQUIRE_WINDOWS_SIGNING` | 设为 `true` 时，缺失 `WINDOWS_CERT_PFX_BASE64` 直接失败中止 |
