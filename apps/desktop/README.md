# apps/desktop（macOS + Windows 原生托盘与设置界面）

基于 `longbridge/nsh` 0.9.0 纯 Rust 模式（`default-features = false`，零 QuickJS、零 WebView、零 GPL/LGPL/MPL-2.0）实现的单进程桌面端壳，直接内嵌 `heard_recorder::runtime::RecorderRuntime`。

## 架构边界

- **单进程内嵌**：与 `heard_recorder` 同进程运行，在 macOS 上拥有单一 TCC 权限身份（`app.heard.desktop`），并继续暴露 `control.sock`（macOS）/ Named Pipe（Windows），与 `heard-recorder` CLI 和 MCP 控录 100% 兼容。
- **严守 `AGENTS.md` 边界**：仅提供菜单栏/托盘状态、一键启停控录、自动检测开关、手动触发 `outbox` 刷写、原生配置表单、黑名单编辑、平台权限/告警提示与高级诊断视图，不包含转写、LLM、数据库或搜索逻辑。
- **版本锁定**：`nsh-*` 依赖精确锁定为 `=0.9.0`（`default-features = false`），且不反向污染无头 CLI crate `apps/recorder` 的依赖图。

## 开发与验证

```bash
# 代码检查与单元测试
cd apps/desktop
cargo clippy --all-targets -- -D warnings
cargo test

# Windows 交叉编译类型检查（在 macOS/Linux 上）
RUST_MIN_STACK=268435456 cargo check --target x86_64-pc-windows-gnu --all-targets
```

## 打包

### macOS（`Heard.app`，需 macOS 14.4+）

```bash
./apps/desktop/scripts/package-macos.sh --output-dir /tmp/heard-dist
```

生成包含 `LSUIElement=true`、`NSMicrophoneUsageDescription`、`NSAudioCaptureUsageDescription` 的 `Heard.app` 并执行本地 ad-hoc 签名与校验（正式公证分发时替换为 Developer ID 签名）。

### Windows（Windows 10 22H2+ / Windows 11 x64）

```powershell
.\apps\desktop\scripts\package-windows.ps1 -OutputDir .\dist -Zip
```

脚本自动设置 `RUST_MIN_STACK=268435456` 并输出 `Heard-windows-x64\` 便携包（加 `-Zip` 生成 `.zip` 压缩包）。
