Param(
    [string]$OutputDir = "",
    [string]$Target = "x86_64-pc-windows-msvc",
    [string]$Version = "",
    [string]$BinaryPath = "",
    [switch]$SkipBuild,
    [switch]$Zip,
    [switch]$Installer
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

function Get-ManifestVersion {
    param([string]$Path)
    $inPackage = $false
    foreach ($rawLine in Get-Content -LiteralPath $Path -Encoding UTF8) {
        $line = $rawLine.Trim()
        if ($line.StartsWith("[")) {
            $inPackage = ($line -eq "[package]")
            continue
        }
        if ($inPackage -and $line -match '^version\s*=\s*"([^"]+)"') {
            return $Matches[1]
        }
    }
    throw "Failed to extract package.version from $Path"
}

if ([string]::IsNullOrWhiteSpace($Version)) {
    $Version = Get-ManifestVersion -Path $ManifestPath
}
if ($Version -notmatch '^[0-9]+\.[0-9]+\.[0-9]+([+-][0-9A-Za-z.-]+)?$') {
    throw "Invalid version string '$Version' (expected SemVer like 0.2.0 or 0.2.0-rc.1)"
}

function Find-SignTool {
    $cmd = Get-Command signtool.exe -ErrorAction SilentlyContinue
    if ($cmd) { return $cmd.Source }

    $kitRoot = Join-Path ${env:ProgramFiles(x86)} "Windows Kits\10\bin"
    if (Test-Path -LiteralPath $kitRoot) {
        $found = Get-ChildItem -Path $kitRoot -Filter "signtool.exe" -Recurse -ErrorAction SilentlyContinue |
            Where-Object { $_.FullName -match '\\x64\\signtool\.exe$' } |
            Sort-Object FullName -Descending |
            Select-Object -First 1
        if ($found) { return $found.FullName }
    }
    return $null
}

function Find-Iscc {
    if (-not [string]::IsNullOrWhiteSpace($env:ISCC_PATH) -and (Test-Path -LiteralPath $env:ISCC_PATH)) {
        return $env:ISCC_PATH
    }
    $cmd = Get-Command ISCC.exe -ErrorAction SilentlyContinue
    if ($cmd) { return $cmd.Source }

    foreach ($candidate in @(
        (Join-Path ${env:ProgramFiles(x86)} "Inno Setup 6\ISCC.exe"),
        (Join-Path $env:ProgramFiles "Inno Setup 6\ISCC.exe")
    )) {
        if ($candidate -and (Test-Path -LiteralPath $candidate)) {
            return $candidate
        }
    }
    return $null
}

$SigningMode = "unsigned"
function Invoke-OptionalCodeSign {
    param([string]$FilePath)

    if (-not [string]::IsNullOrWhiteSpace($env:WINDOWS_SIGN_SCRIPT)) {
        Write-Host "Signing $FilePath via WINDOWS_SIGN_SCRIPT..."
        & $env:WINDOWS_SIGN_SCRIPT -FilePath $FilePath
        if ($LASTEXITCODE -ne 0) {
            throw "WINDOWS_SIGN_SCRIPT failed for $FilePath with exit code $LASTEXITCODE"
        }
        $script:SigningMode = "custom-script"
        return
    }

    if (-not [string]::IsNullOrWhiteSpace($env:WINDOWS_CERT_PFX_PATH)) {
        if (-not (Test-Path -LiteralPath $env:WINDOWS_CERT_PFX_PATH -PathType Leaf)) {
            throw "WINDOWS_CERT_PFX_PATH not found: $env:WINDOWS_CERT_PFX_PATH"
        }
        $signTool = Find-SignTool
        if (-not $signTool) {
            throw "signtool.exe not found in PATH or Windows Kits"
        }
        $timestampUrl = if ([string]::IsNullOrWhiteSpace($env:WINDOWS_TIMESTAMP_URL)) {
            "http://timestamp.digicert.com"
        } else {
            $env:WINDOWS_TIMESTAMP_URL
        }
        Write-Host "Signing $FilePath with signtool.exe..."
        $signArgs = @(
            "sign",
            "/fd", "SHA256",
            "/f", $env:WINDOWS_CERT_PFX_PATH,
            "/tr", $timestampUrl,
            "/td", "SHA256"
        )
        if (-not [string]::IsNullOrWhiteSpace($env:WINDOWS_CERT_PASSWORD)) {
            $signArgs += @("/p", $env:WINDOWS_CERT_PASSWORD)
        }
        $signArgs += $FilePath
        & $signTool @signArgs
        if ($LASTEXITCODE -ne 0) {
            throw "signtool sign failed for $FilePath with exit code $LASTEXITCODE"
        }
        & $signTool verify /pa /v $FilePath | Out-Null
        if ($LASTEXITCODE -ne 0) {
            throw "signtool verify failed for $FilePath with exit code $LASTEXITCODE"
        }
        $script:SigningMode = "pfx"
    }
}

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
    $StagedExe = Join-Path $StagingDir "heard-desktop.exe"
    Copy-Item -LiteralPath $ReleaseExe -Destination $StagedExe -Force
    Invoke-OptionalCodeSign -FilePath $StagedExe

    $ReadmeContent = @"
Heard Desktop $Version (Windows $ArchTag)
=========================================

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
Write-Host "version=$Version"
Write-Host "arch=$ArchTag"
Write-Host "signing_mode=$SigningMode"
Write-Host "source_binary=$ReleaseExe"
Write-Host "binary_bytes=$ExeSize"

if ($Zip) {
    $ZipPath = Join-Path $ResolvedOutputDir "Heard-$Version-windows-$ArchTag-portable.zip"
    if (Test-Path -LiteralPath $ZipPath) {
        Remove-Item -LiteralPath $ZipPath -Force
    }
    Compress-Archive -LiteralPath $BundleDir -DestinationPath $ZipPath -Force
    $ZipSize = (Get-Item -LiteralPath $ZipPath).Length
    Write-Host "archive=$ZipPath ($ZipSize bytes)"
}

if ($Installer) {
    $IsccPath = Find-Iscc
    if (-not $IsccPath) {
        throw "Inno Setup compiler (ISCC.exe) not found. Install Inno Setup 6 or set ISCC_PATH."
    }
    $IssPath = Join-Path $DesktopDir "windows\heard-installer.iss"
    if (-not (Test-Path -LiteralPath $IssPath -PathType Leaf)) {
        throw "Inno Setup script not found at $IssPath"
    }
    $SetupBaseName = "Heard-$Version-windows-$ArchTag-setup"
    $SetupPath = Join-Path $ResolvedOutputDir "$SetupBaseName.exe"
    if (Test-Path -LiteralPath $SetupPath) {
        Remove-Item -LiteralPath $SetupPath -Force
    }

    Write-Host "Building per-user installer via Inno Setup ($IsccPath)..."
    $IconPath = Join-Path $DesktopDir "assets\heard.ico"
    if (-not (Test-Path -LiteralPath $IconPath -PathType Leaf)) {
        throw "Windows icon not found at $IconPath"
    }
    & $IsccPath `
        "/Q" `
        "/DAppVersion=$Version" `
        "/DSourceDir=$BundleDir" `
        "/DOutputDir=$ResolvedOutputDir" `
        "/DOutputBaseFilename=$SetupBaseName" `
        "/DArchTag=$ArchTag" `
        "/DIconPath=$IconPath" `
        $IssPath
    if ($LASTEXITCODE -ne 0) {
        throw "ISCC.exe failed with exit code $LASTEXITCODE"
    }
    if (-not (Test-Path -LiteralPath $SetupPath -PathType Leaf)) {
        throw "Expected installer not found at $SetupPath"
    }

    Invoke-OptionalCodeSign -FilePath $SetupPath
    $SetupSize = (Get-Item -LiteralPath $SetupPath).Length
    Write-Host "installer=$SetupPath ($SetupSize bytes)"
}
