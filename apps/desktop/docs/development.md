# Heard Desktop 开发、打包与发布指南

本指南面向参与 `apps/desktop` 开发、测试、打包与发版的开发者，覆盖环境搭建、源码地图、许可证门禁、本地验证及 GitHub Actions 流水线。

---

## 1. 环境与工具链要求

- **Rust 工具链**：`stable`（要求 `1.97+`，`Cargo.toml` 使用 `edition = "2024"`），需安装 `clippy` 组件。
- **Python 3**：用于运行许可证审计脚本 `scripts/check-licenses.py` 及 macOS 打包辅助校验。
- **编译 Windows 目标时的栈大小要求**：
  - `longbridge/nsh` 的 Windows 后端（`nsh-platform-windows`）与 `windows` crate 绑定在编译期间类型图较深，在 Linux 交叉检查或 Windows 本机编译时必须设置：
    ```bash
    export RUST_MIN_STACK=268435456
    ```
    （256 MiB；`package-windows.ps1` 与 CI 流水线已内置该设置）。
- **平台额外依赖**：
  - **macOS 本地打包**：macOS 14.4+、Xcode Command Line Tools（`codesign`、`plutil`、`strip`、`hdiutil`、`xcrun notarytool` / `stapler`）。
  - **Windows 本地打包**：Visual Studio Build Tools（MSVC）、PowerShell 7+（`pwsh`）；生成安装器需安装 [Inno Setup 6](https://jrsoftware.org/isinfo.php)（`ISCC.exe`）；代码签名需 Windows SDK 中的 `signtool.exe`。
  - **Linux CI / 交叉检查**：系统需安装 `libasound2-dev`、`libssl-dev`、`pkg-config`，以及 Rust 目标 `x86_64-pc-windows-gnu`（`rustup target add x86_64-pc-windows-gnu`）。

---

## 2. 源码与文件地图

`apps/desktop` 作为独立 Cargo workspace（`[workspace]` 空表）管理，依赖同仓的 `../recorder`，反向不给 `apps/recorder` 引入任何 GUI 依赖。

```text
apps/desktop/
├── Cargo.toml                 # 包定义、nsh =0.9.0 精确锁版本、test-harness feature、release profile
├── Cargo.lock                 # 锁定传递依赖版本
├── src/
│   ├── lib.rs                 # 库入口，导出各模块（不含平台 UI 启动循环，便于在 Linux 跑单测）
│   ├── main.rs                # 二进制入口：CLI 参数解析、信号处理、RecorderRuntime 启动、nsh 窗口与设置页全部 UI
│   ├── model.rs               # 纯状态机与表单逻辑：SettingsFormState 串行保存队列、校验、连接探测、TrayRenderKey/Presentation
│   ├── tray.rs                # 跨平台托盘挂载（macOS 增量去重更新；Windows 静态右键菜单 + 动态左键弹窗）
│   ├── platform.rs            # 平台适配：应用扫描、系统设置 URI 跳转、macOS 麦克风授权、HTTP URL 严格校验与打开、系统语言探测
│   ├── i18n.rs                # 中/英文文案表（EN / ZH_CN）、动态格式化与 desktop.json 读写
│   └── harness.rs             # 仅 unix + debug + test-harness 启用的本地自动化测试套接字
├── macos/
│   └── entitlements.plist     # Developer ID Hardened Runtime 权限清单（非沙盒，仅声明 audio-input）
├── windows/
│   └── heard-installer.iss    # Inno Setup 6 用户级安装器定义（免管理员/无 UAC）
└── scripts/
    ├── check-licenses.py      # macOS + Windows 双平台传递依赖许可证与禁用 crate 审计
    ├── package-macos.sh       # 构建、strip、生成 Info.plist/多语言文案、签名、DMG 与公证脚本
    └── package-windows.ps1    # 构建、PE 头/防 debug 校验、可选签名、便携 zip 与安装器生成脚本
```

---

## 3. 依赖红线与许可证审计

修改 `Cargo.toml` 或更新 `Cargo.lock` 时必须遵守以下三条红线：

1. **精确锁死 `nsh-*` 版本与关闭默认特性**：
   - `nsh-base`、`nsh-core`、`nsh-engine`、`nsh-platform-macos`、`nsh-platform-windows` 均须保持 `version = "=0.9.0", default-features = false`，防止 pre-1.0 破坏性更新或误引入 QuickJS（`nsh-js`）。
2. **仅允许宽松开源许可证**：
   - `scripts/check-licenses.py` 会通过 `cargo metadata --locked --filter-platform <target>` 解析 `aarch64-apple-darwin`（279 crates）与 `x86_64-pc-windows-msvc`（264 crates）两个目标的全部传递依赖，严格拒绝任何 GPL / LGPL / AGPL / MPL-2.0 义务（除非 SPDX 表达式以 `OR` 提供了白名单内宽松协议）。
3. **禁止引入重型或冲突运行时**：
   - 审计脚本同时禁止依赖图中出现匹配 `quickjs`、`nsh-js`、`wgpu`、`naga`、`webview`、`webkit` 的 crate。

运行审计：

```bash
python3 apps/desktop/scripts/check-licenses.py
```

---

## 4. 本地开发与验证

### 运行单元测试与 Lint

```bash
# 1. 在 macOS / Windows 上运行完整单元测试（65 个 lib 测试 + 8 个 bin 测试）
cargo test --manifest-path apps/desktop/Cargo.toml --locked

# 2. 在 Linux 上运行库单元测试（bin 入口依赖 macOS/Windows 平台后端，仅测试 --lib）
cargo test --manifest-path apps/desktop/Cargo.toml --locked --lib

# 3. 严格 Clippy 检查（零警告）
cargo clippy --manifest-path apps/desktop/Cargo.toml --locked --all-targets -- -D warnings

# 4. 在 macOS / Linux 上对 Windows 目标执行完整交叉检查
RUST_MIN_STACK=268435456 cargo clippy \
  --manifest-path apps/desktop/Cargo.toml \
  --locked \
  --target x86_64-pc-windows-gnu \
  --all-targets \
  -- -D warnings
```

### 本地启动与调试

```bash
# 使用隔离数据目录启动，并自动弹出设置窗口（避免污染日常数据目录）
cargo run --manifest-path apps/desktop/Cargo.toml -- \
  --data-dir /tmp/heard-dev \
  --open-settings
```

如需在 macOS 上做窗口延迟或 UI 冒烟自动化测试，可启用 `test-harness` 特性（仅 debug 构建生效）：

```bash
cargo run --manifest-path apps/desktop/Cargo.toml --features test-harness -- \
  --data-dir /tmp/heard-dev \
  --harness-sock /tmp/heard-dev/harness.sock
```

> **防误发保护**：debug 构建会嵌入静态标记 `HEARD_DESKTOP_DEBUG_BUILD_DO_NOT_PACKAGE`，`test-harness` 会包含套接字符号。`package-macos.sh` 与 `package-windows.ps1` 均会扫描二进制文件，若检测到 debug 或 `test-harness` 标记会直接中止打包。

---

## 5. 本地打包

完整参数与环境变量清单见 [配置与参考](configuration.md#6-打包脚本参数与环境变量参考)。

### macOS 打包（`.app` 与 `.dmg`）

```bash
# 本地 ad-hoc 签名 Heard.app
./apps/desktop/scripts/package-macos.sh --output-dir /tmp/heard-dist

# 构建 Apple Silicon 正式结构 DMG
./apps/desktop/scripts/package-macos.sh \
  --output-dir /tmp/heard-dist \
  --target aarch64-apple-darwin \
  --dmg

# Developer ID + Hardened Runtime 签名并提交 Apple 公证
CODESIGN_IDENTITY="Developer ID Application: Your Name (TEAMID)" \
APPLE_API_KEY_PATH=/path/to/AuthKey_XXXX.p8 \
APPLE_API_KEY_ID=XXXXXXXXXX \
APPLE_API_ISSUER_ID=xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx \
  ./apps/desktop/scripts/package-macos.sh \
  --output-dir /tmp/heard-dist \
  --target aarch64-apple-darwin \
  --dmg \
  --notarize
```

脚本会自动生成包含 `LSUIElement=true`、`LSMinimumSystemVersion=14.4` 及中英文 `InfoPlist.strings` 授权描述的 `Heard.app`，使用 `strip -x` 裁剪符号，并在 Developer ID 模式下验证 `entitlements.plist` 不包含 `app-sandbox` 与 `get-task-allow`。

### Windows 打包（便携 `.zip` 与用户级安装器）

```powershell
# 在 Windows 上同时构建绿色便携包与 Inno Setup 用户级安装器
.\apps\desktop\scripts\package-windows.ps1 `
  -OutputDir .\dist `
  -Target x86_64-pc-windows-msvc `
  -Zip `
  -Installer
```

输出产物：
- `Heard-<version>-windows-x64-setup.exe`（基于 `windows/heard-installer.iss`，固定 `AppId` GUID 保证覆盖升级不产生重复卸载项，最低系统 `10.0.19045`）
- `Heard-<version>-windows-x64-portable.zip`

---

## 6. GitHub Actions CI 与发版流程

### 日常 CI（`.github/workflows/desktop-ci.yml`）

当 PR 或 `main` 推送触及 `apps/desktop/**`、`apps/recorder/**` 或桌面工作流文件时触发：

- **全程运行在 `ubuntu-latest`**（1x runner 成本，不消耗 macOS / Windows runner 分钟数）。
- 依次执行：
  1. `bash -n apps/desktop/scripts/package-macos.sh` 与 `python3 -m py_compile apps/desktop/scripts/check-licenses.py` 语法检查；
  2. `check-licenses.py` 双平台许可证审计；
  3. `apps/recorder` 的 Linux `cargo test --locked` 与 Windows `clippy`（含 `-W clippy::undocumented_unsafe_blocks`）；
  4. `apps/desktop` 的 Linux `cargo test --locked --lib` 与 Windows 完整交叉 `cargo clippy --target x86_64-pc-windows-gnu --all-targets -- -D warnings`。

### 正式发版（`.github/workflows/desktop-release.yml`）

#### 标准发版步骤

1. 更新 `apps/desktop/Cargo.toml` 中的 `version`（例如改为 `0.2.0` 或预发布号 `0.2.0-rc.1`），提交并合入 `main`。
2. 推送匹配的 Git Tag：
   ```bash
   git tag v0.2.0
   git push origin v0.2.0
   ```
3. 流水线执行 `prepare` 校验 Tag 与 `Cargo.toml` 版本严格一致并通过许可证审计，然后并行构建：
   - `build-macos`（`macos-15`，仅 `aarch64-apple-darwin`）→ `Heard-<version>-macos-arm64.dmg`
   - `build-windows`（`windows-latest`，`x86_64-pc-windows-msvc`）→ `Heard-<version>-windows-x64-setup.exe` + `Heard-<version>-windows-x64-portable.zip`
4. `publish-release` 汇总产物、生成 `SHA256SUMS.txt` 与包含签名状态提示的 Release Notes，自动创建或更新 GitHub Release（版本号含 `-` 时自动标为 Pre-release）。

#### 手动试跑（`workflow_dispatch`）

在 GitHub Actions 页面手动触发 `Desktop Release` 时可指定：
- `platforms`：`all` / `macos` / `windows`（调试 Windows 打包时只选 `windows` 可避免消耗 macOS runner 分钟数）；
- `version`：干跑版本号覆盖；
- `publish_release`：默认 `false`（仅上传 Workflow Artifact 保留 14 天，不公开 Release）；设为 `true` 时会强校验版本号与 `Cargo.toml` 一致。
