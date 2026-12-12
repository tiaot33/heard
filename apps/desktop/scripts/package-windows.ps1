Param(
    [string]$OutputDir = "",
    [switch]$SkipBuild,
    [switch]$Zip
)

$ErrorActionPreference = "Stop"

$ScriptDir = Split-Path -Parent $MyInvocation.MyCommand.Path
$DesktopDir = Resolve-Path (Join-Path $ScriptDir "..")
if ([string]::IsNullOrWhiteSpace($OutputDir)) {
    $OutputDir = Join-Path $DesktopDir "dist"
}

if (-not $SkipBuild) {
    Write-Host "Building heard-desktop (release) for Windows..."
    # Required by longbridge/nsh Windows bindings compilation (deep Win32/D2D type graph).
    $env:RUST_MIN_STACK = "268435456"
    cargo build --release --manifest-path (Join-Path $DesktopDir "Cargo.toml")
    if ($LASTEXITCODE -ne 0) {
        throw "cargo build failed with exit code $LASTEXITCODE"
    }
}

$ReleaseExe = Join-Path $DesktopDir "target\release\heard-desktop.exe"
if (-not (Test-Path $ReleaseExe)) {
    throw "Release binary not found at $ReleaseExe"
}

$BundleDir = Join-Path $OutputDir "Heard-windows-x64"
if (Test-Path $BundleDir) {
    Remove-Item -Recurse -Force $BundleDir
}
New-Item -ItemType Directory -Force -Path $BundleDir | Out-Null

Copy-Item -Path $ReleaseExe -Destination (Join-Path $BundleDir "heard-desktop.exe") -Force

$ReadmeContent = @"
Heard Desktop (Windows x64)
===========================

Requirements:
- Windows 10 22H2+ or Windows 11 (x64)

Run:
- Double-click heard-desktop.exe to launch in the system tray.
- Right-click the tray icon to Start/Stop recording, toggle Auto-Detect, Flush Outbox, or open Settings.
- CLI compatibility: heard-recorder.exe status/start/stop/config communicates with Heard Desktop over the per-user Named Pipe control endpoint.

Audio Capture Notes:
- Uses WASAPI Process Loopback by default and automatically falls back to Device Loopback for AudioCategory_Communications clients (such as New Teams).
- If an extreme loopback conflict (Communications + Bluetooth HFP) causes silent remote audio, Heard surfaces an alert in the tray and Settings window.
"@
Set-Content -Path (Join-Path $BundleDir "README.txt") -Value $ReadmeContent -Encoding UTF8

$ExeSize = (Get-Item (Join-Path $BundleDir "heard-desktop.exe")).Length
Write-Host "Packaged: $BundleDir"
Write-Host "binary_bytes=$ExeSize"

if ($Zip) {
    $ZipPath = Join-Path $OutputDir "Heard-windows-x64.zip"
    if (Test-Path $ZipPath) {
        Remove-Item -Force $ZipPath
    }
    Compress-Archive -Path $BundleDir -DestinationPath $ZipPath -Force
    $ZipSize = (Get-Item $ZipPath).Length
    Write-Host "archive=$ZipPath ($ZipSize bytes)"
}
