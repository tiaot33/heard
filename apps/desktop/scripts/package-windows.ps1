Param(
    [string]$OutputDir = "",
    [string]$Target = "x86_64-pc-windows-msvc",
    [string]$BinaryPath = "",
    [switch]$SkipBuild,
    [switch]$Zip
)

$ErrorActionPreference = "Stop"

$ScriptDir = Split-Path -Parent $MyInvocation.MyCommand.Path
$DesktopDir = (Resolve-Path -LiteralPath (Join-Path $ScriptDir "..")).Path
$ManifestPath = Join-Path $DesktopDir "Cargo.toml"

if ([string]::IsNullOrWhiteSpace($OutputDir)) {
    $OutputDir = Join-Path $DesktopDir "dist"
}
New-Item -ItemType Directory -Force -Path $OutputDir | Out-Null
$ResolvedOutputDir = (Resolve-Path -LiteralPath $OutputDir).Path

$ReleaseExe = $BinaryPath

if (-not $SkipBuild) {
    Write-Host "Building heard-desktop (release, locked, target=$Target) for Windows..."
    # Required by longbridge/nsh Windows bindings compilation (deep Win32/D2D type graph).
    $env:RUST_MIN_STACK = "268435456"
    $BuildOutput = & cargo build --release --locked --target $Target --manifest-path $ManifestPath --message-format=json-render-diagnostics
    if ($LASTEXITCODE -ne 0) {
        throw "cargo build failed with exit code $LASTEXITCODE"
    }
    if ([string]::IsNullOrWhiteSpace($ReleaseExe)) {
        foreach ($line in $BuildOutput) {
            if ($line -and $line.TrimStart().StartsWith("{")) {
                try {
                    $msg = $line | ConvertFrom-Json
                    if (
                        $msg.reason -eq "compiler-artifact" -and
                        $msg.target.name -eq "heard-desktop" -and
                        ($msg.target.kind -contains "bin") -and
                        -not [string]::IsNullOrWhiteSpace($msg.executable)
                    ) {
                        $ReleaseExe = $msg.executable
                    }
                } catch {
                    # Ignore non-JSON diagnostic lines.
                }
            }
        }
    }
} elseif ([string]::IsNullOrWhiteSpace($ReleaseExe)) {
    $MetaJson = & cargo metadata --no-deps --format-version 1 --manifest-path $ManifestPath | ConvertFrom-Json
    $ReleaseExe = Join-Path $MetaJson.target_directory (Join-Path $Target "release\heard-desktop.exe")
}

if ([string]::IsNullOrWhiteSpace($ReleaseExe) -or -not (Test-Path -LiteralPath $ReleaseExe -PathType Leaf)) {
    throw "Release binary not found at $ReleaseExe"
}

$BundleName = "Heard-windows-x64"
$BundleDir = Join-Path $ResolvedOutputDir $BundleName
$ParentOfBundle = Split-Path -Parent $BundleDir
if ($ParentOfBundle -ne $ResolvedOutputDir) {
    throw "Refusing to write outside OutputDir: $BundleDir"
}

$StagingDir = Join-Path $ResolvedOutputDir (".staging-$BundleName-" + [System.Guid]::NewGuid().ToString("N"))
New-Item -ItemType Directory -Force -Path $StagingDir | Out-Null

try {
    Copy-Item -LiteralPath $ReleaseExe -Destination (Join-Path $StagingDir "heard-desktop.exe") -Force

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
- Process Loopback excludes one active blacklisted process tree at a time; Device Loopback fallback captures the full output mix.
- If an extreme loopback conflict (Communications + Bluetooth HFP) causes silent remote audio, Heard surfaces a native notification and alert banner in the tray and Settings window.
"@
    Set-Content -LiteralPath (Join-Path $StagingDir "README.txt") -Value $ReadmeContent -Encoding UTF8

    if (Test-Path -LiteralPath $BundleDir) {
        Remove-Item -LiteralPath $BundleDir -Recurse -Force
    }
    Move-Item -LiteralPath $StagingDir -Destination $BundleDir
} finally {
    if (Test-Path -LiteralPath $StagingDir) {
        Remove-Item -LiteralPath $StagingDir -Recurse -Force
    }
}

$ExeSize = (Get-Item -LiteralPath (Join-Path $BundleDir "heard-desktop.exe")).Length
Write-Host "Packaged: $BundleDir"
Write-Host "source_binary=$ReleaseExe"
Write-Host "binary_bytes=$ExeSize"

if ($Zip) {
    $ZipPath = Join-Path $ResolvedOutputDir "$BundleName.zip"
    if (Test-Path -LiteralPath $ZipPath) {
        Remove-Item -LiteralPath $ZipPath -Force
    }
    Compress-Archive -LiteralPath $BundleDir -DestinationPath $ZipPath -Force
    $ZipSize = (Get-Item -LiteralPath $ZipPath).Length
    Write-Host "archive=$ZipPath ($ZipSize bytes)"
}
