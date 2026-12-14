# apps/desktop（macOS + Windows 原生托盘与设置界面）

基于 `longbridge/nsh` 0.9.0 纯 Rust 模式（`default-features = false`，零 QuickJS、零 WebView、零 GPL/LGPL/MPL-2.0）实现的单进程桌面端壳，直接内嵌 `heard_recorder::runtime::RecorderRuntime`。

## 架构边界

- **单进程内嵌**：与 `heard_recorder` 同进程运行，在 macOS 上拥有单一 TCC 权限身份（`app.heard.desktop`），并继续暴露 `control.sock`（macOS）/ Named Pipe（Windows），与 `heard-recorder` CLI 和 MCP 控录 100% 兼容。
- **严守 `AGENTS.md` 边界**：仅提供菜单栏/托盘状态、一键启停控录、自动检测开关、手动触发 `outbox` 刷写、原生配置表单、黑名单编辑、平台权限/告警提示与高级诊断视图，不包含转写、LLM、数据库或搜索逻辑。
- **版本锁定**：`nsh-*` 依赖精确锁定为 `=0.9.0`（`default-features = false`），且不反向污染无头 CLI crate `apps/recorder` 的依赖图。

## 开发与验证

```bash
# 代码检查、单元测试与许可证红线审计
cd apps/desktop
cargo clippy --all-targets -- -D warnings
cargo test
python3 scripts/check-licenses.py

# Windows 交叉编译类型检查（在 macOS/Linux 上）
RUST_MIN_STACK=268435456 cargo check --target x86_64-pc-windows-gnu --all-targets
```

## 本地打包

### macOS（Apple Silicon `Heard.app` + `.dmg`，需 macOS 14.4+）

```bash
# 仅打包本地 ad-hoc 签名的 Heard.app
./apps/desktop/scripts/package-macos.sh --output-dir /tmp/heard-dist

# 打包带版本号的 DMG（默认读取 apps/desktop/Cargo.toml 版本）
./apps/desktop/scripts/package-macos.sh --output-dir /tmp/heard-dist --target aarch64-apple-darwin --dmg

# 使用 Developer ID + Hardened Runtime 签名并提交 Apple 公证
CODESIGN_IDENTITY="Developer ID Application: Your Name (TEAMID)" \
APPLE_API_KEY_PATH=/path/to/AuthKey_XXXX.p8 \
APPLE_API_KEY_ID=XXXXXXXXXX \
APPLE_API_ISSUER_ID=xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx \
  ./apps/desktop/scripts/package-macos.sh --output-dir /tmp/heard-dist --target aarch64-apple-darwin --dmg --notarize
```

脚本自动生成包含 `LSUIElement=true`、`NSMicrophoneUsageDescription`、`NSAudioCaptureUsageDescription` 与中英文授权文案的 `Heard.app`，非 ad-hoc 签名时加载 [macos/entitlements.plist](macos/entitlements.plist)（非沙盒、仅申请 `com.apple.security.device.audio-input`）。

### Windows（Windows 10 22H2+ / Windows 11 x64）

```powershell
# 生成用户级安装器（免管理员/免 UAC，依赖 Inno Setup 6）与便携 .zip
.\apps\desktop\scripts\package-windows.ps1 -OutputDir .\dist -Zip -Installer
```

脚本自动设置 `RUST_MIN_STACK=268435456`，验证 PE 架构且不含 debug/`test-harness` 标记，输出：
- `Heard-<version>-windows-x64-setup.exe`（基于 [windows/heard-installer.iss](windows/heard-installer.iss)，默认安装到 `%LOCALAPPDATA%\Programs\Heard`，零 UAC）
- `Heard-<version>-windows-x64-portable.zip`（绿色便携包）

若配置环境变量 `WINDOWS_CERT_PFX_PATH`（及 `WINDOWS_CERT_PASSWORD`）或 `WINDOWS_SIGN_SCRIPT`，脚本会在打包前对 `heard-desktop.exe` 及生成后的安装器 `.exe` 执行代码签名与校验。

## GitHub Actions CI 与发布流程

### 1. 日常 CI（`.github/workflows/desktop-ci.yml`）
- **全程只运行在 `ubuntu-latest`（1x 成本，零 macOS / Windows runner 消耗）**。
- 自动执行 `apps/recorder` 与 `apps/desktop`（`--lib`）的 `clippy` / 单元测试、Windows 完整目标交叉类型检查（`x86_64-pc-windows-gnu`）、脚本语法校验以及 macOS + Windows 双平台许可证审计。

### 2. 正式发布（`.github/workflows/desktop-release.yml`）
- **触发方式**：
  1. 更新 `apps/desktop/Cargo.toml` 的 `version`（例如改为 `0.2.0`）并提交到 `main`。
  2. 推送对应 Tag：`git tag v0.2.0 && git push origin v0.2.0`。
  3. 亦支持在 GitHub Actions 页面通过 `workflow_dispatch` 手动试跑（可单独选择 `windows` / `macos` / `all` 避免浪费 macOS 分钟数，默认只传 Artifact 不公开 Release）。
- **发布产物**（打 Tag 后直接公开发布；版本号带 `-alpha` / `-rc` 自动标为 Pre-release）：
  - `Heard-<version>-macos-arm64.dmg`（仅 Apple Silicon）
  - `Heard-<version>-windows-x64-setup.exe`（用户级安装器，无 UAC）
  - `Heard-<version>-windows-x64-portable.zip`（便携压缩包）
  - `SHA256SUMS.txt`

### 3. 签名与公证 Secrets（可选，配齐自动启用）

未配置 Secrets 时，流水线默认走无证书模式（macOS ad-hoc 签名 / Windows 未签名）并在 Release Notes 自动注明系统拦截与权限说明；配齐以下 GitHub Repository Secrets 后自动切换为正式签名与公证：

| 平台 | Secret / Variable 名称 | 说明 |
| --- | --- | --- |
| macOS 签名 | `APPLE_CERTIFICATE_P12_BASE64` | Developer ID Application 证书 `.p12` 的 Base64 |
| macOS 签名 | `APPLE_CERTIFICATE_PASSWORD` | `.p12` 导出密码 |
| macOS 签名 | `APPLE_SIGNING_IDENTITY` | 如 `Developer ID Application: Your Name (TEAMID)` |
| macOS 公证 | `APPLE_API_KEY_P8_BASE64` | App Store Connect API Key `.p8` 的 Base64 |
| macOS 公证 | `APPLE_API_KEY_ID` | API Key ID |
| macOS 公证 | `APPLE_API_ISSUER_ID` | Issuer UUID |
| Windows 签名 | `WINDOWS_CERT_PFX_BASE64` | 代码签名 `.pfx` 证书的 Base64 |
| Windows 签名 | `WINDOWS_CERT_PASSWORD` | `.pfx` 密码 |
| 强制门禁（可选） | Repo Variables: `REQUIRE_MACOS_SIGNING` / `REQUIRE_WINDOWS_SIGNING` | 设为 `true` 时，缺证书直接中止发布，防止正式版误发成未签名包 |
