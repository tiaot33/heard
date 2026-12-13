Param(
    [string]$OutputDir = "",
    [string]$Target = "x86_64-pc-windows-msvc",
    [string]$BinaryPath = "",
    [switch]$SkipBuild,
    [switch]$Zip
)

$ErrorActionPreference = "Stop"

if (-not $SkipBuild -and -not [string]::IsNullOrWhiteSpace($BinaryPath)) {
    throw "Refusing -BinaryPath without -SkipBuild; release builds must package Cargo's fresh output"
}

switch ($Target) {
    "x86_64-pc-windows-msvc" {
        $ArchTag = "x64"
        $ExpectedPeMachine = [uint16]0x8664
    }
    "x86_64-pc-windows-gnu" {
        $ArchTag = "x64"
        $ExpectedPeMachine = [uint16]0x8664
    }
    "aarch64-pc-windows-msvc" {
        $ArchTag = "arm64"
        $ExpectedPeMachine = [uint16]0xAA64
    }
    default {
        throw "Unsupported Windows packaging target '$Target' (expected x86_64-pc-windows-msvc, x86_64-pc-windows-gnu, or aarch64-pc-windows-msvc)"
    }
}

$ScriptDir = Split-Path -Parent $MyInvocation.MyCommand.Path
$DesktopDir = (Resolve-Path -LiteralPath (Join-Path $ScriptDir "..")).Path
$ManifestPath = Join-Path $DesktopDir "Cargo.toml"

if ([string]::IsNullOrWhiteSpace($OutputDir)) {
    $OutputDir = Join-Path $DesktopDir "dist"
}
New-Item -ItemType Directory -Force -Path $OutputDir | Out-Null
$ResolvedOutputDir = (Resolve-Path -LiteralPath $OutputDir).Path

$ReleaseExe = ""

if (-not $SkipBuild) {
    Write-Host "Building heard-desktop (release, locked, target=$Target) for Windows..."
    # Required by longbridge/nsh Windows bindings compilation (deep Win32/D2D type graph).
    $env:RUST_MIN_STACK = "268435456"
    $BuildOutput = & cargo build --release --locked --target $Target --manifest-path $ManifestPath --message-format=json-render-diagnostics
    if ($LASTEXITCODE -ne 0) {
        throw "cargo build failed with exit code $LASTEXITCODE"
    }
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
} elseif (-not [string]::IsNullOrWhiteSpace($BinaryPath)) {
    $ReleaseExe = $BinaryPath
} else {
    $MetaJson = & cargo metadata --no-deps --format-version 1 --manifest-path $ManifestPath | ConvertFrom-Json
    $ReleaseExe = Join-Path $MetaJson.target_directory (Join-Path $Target "release\heard-desktop.exe")
}

if ([string]::IsNullOrWhiteSpace($ReleaseExe) -or -not (Test-Path -LiteralPath $ReleaseExe -PathType Leaf)) {
    throw "Release binary not found at $ReleaseExe"
}

# Verify PE header matches target architecture and reject debug or test-harness binaries.
$ExeBytes = [System.IO.File]::ReadAllBytes($ReleaseExe)
if ($ExeBytes.Length -lt 64 -or $ExeBytes[0] -ne 0x4D -or $ExeBytes[1] -ne 0x5A) {
    throw "Refusing non-PE binary: $ReleaseExe"
}
$PeOffset = [System.BitConverter]::ToInt32($ExeBytes, 60)
if ($PeOffset -lt 0 -or ($PeOffset + 6) -gt $ExeBytes.Length) {
    throw "Invalid PE header offset in binary: $ReleaseExe"
}
if ($ExeBytes[$PeOffset] -ne 0x50 -or $ExeBytes[$PeOffset + 1] -ne 0x45 -or $ExeBytes[$PeOffset + 2] -ne 0 -or $ExeBytes[$PeOffset + 3] -ne 0) {
    throw "Missing PE signature in binary: $ReleaseExe"
}
$ActualMachine = [System.BitConverter]::ToUInt16($ExeBytes, $PeOffset + 4)
if ($ActualMachine -ne $ExpectedPeMachine) {
    throw ("Refusing PE binary with machine 0x{0:X4} (expected 0x{1:X4} for {2}): {3}" -f $ActualMachine, $ExpectedPeMachine, $Target, $ReleaseExe)
}
$ExeAscii = [System.Text.Encoding]::ASCII.GetString($ExeBytes)
if ($ExeAscii.Contains("HEARD_DESKTOP_DEBUG_BUILD_DO_NOT_PACKAGE")) {
    throw "Refusing to package a debug build: $ReleaseExe"
}
foreach ($Marker in @("harness-sock", "heard-desktop-harness", "HarnessTelemetry")) {
    if ($ExeAscii.Contains($Marker)) {
        throw "Refusing to package a binary containing test-harness marker '$Marker': $ReleaseExe"
    }
}

$BundleName = "Heard-windows-$ArchTag"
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
Heard Desktop (Windows $ArchTag)
================================

Requirements:
- Windows 10 22H2+ or Windows 11 ($ArchTag)

Run:
- Double-click heard-desktop.exe to launch in the system tray.
- Click the tray icon for live status and controls, or right-click for quick actions (Start/Stop recording, Auto-Detect, Flush Outbox, Settings, Quit).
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
