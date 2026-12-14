#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DESKTOP_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
OUTPUT_DIR="$DESKTOP_DIR/dist"
SKIP_BUILD=0
BINARY_PATH=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    --output-dir)
      [[ $# -ge 2 ]] || { echo "--output-dir requires a value" >&2; exit 1; }
      OUTPUT_DIR="$2"
      shift 2
      ;;
    --binary)
      [[ $# -ge 2 ]] || { echo "--binary requires a value" >&2; exit 1; }
      BINARY_PATH="$2"
      shift 2
      ;;
    --skip-build)
      SKIP_BUILD=1
      shift
      ;;
    -h|--help)
      echo "Usage: $0 [--output-dir <dir>] [--skip-build [--binary <path>]]"
      exit 0
      ;;
    *)
      echo "Unknown option: $1" >&2
      exit 1
      ;;
  esac
done

if [[ "$SKIP_BUILD" -eq 0 && -n "$BINARY_PATH" ]]; then
  echo "Refusing --binary without --skip-build; release builds must package Cargo's fresh output" >&2
  exit 1
fi

MANIFEST_PATH="$DESKTOP_DIR/Cargo.toml"
UNSTRIPPED_BIN="$BINARY_PATH"

if [[ "$SKIP_BUILD" -eq 0 ]]; then
  echo "Building heard-desktop (release, locked, no test-harness)..."
  BUILD_JSON="$(mktemp)"
  trap 'rm -f "$BUILD_JSON"' EXIT
  cargo build \
    --release \
    --locked \
    --manifest-path "$MANIFEST_PATH" \
    --message-format=json-render-diagnostics >"$BUILD_JSON"

  UNSTRIPPED_BIN="$(python3 - "$BUILD_JSON" <<'PY'
import json, sys
exe = ""
with open(sys.argv[1], "r", encoding="utf-8") as fh:
    for line in fh:
        line = line.strip()
        if not line.startswith("{"):
            continue
        try:
            msg = json.loads(line)
        except json.JSONDecodeError:
            continue
        if (
            msg.get("reason") == "compiler-artifact"
            and msg.get("target", {}).get("name") == "heard-desktop"
            and "bin" in msg.get("target", {}).get("kind", [])
            and msg.get("executable")
        ):
            exe = msg["executable"]
print(exe)
PY
)"
  rm -f "$BUILD_JSON"
  trap - EXIT
elif [[ -z "$UNSTRIPPED_BIN" ]]; then
  TARGET_DIR="$(cargo metadata --no-deps --format-version 1 --manifest-path "$MANIFEST_PATH" | python3 -c 'import json,sys; print(json.load(sys.stdin)["target_directory"])')"
  UNSTRIPPED_BIN="$TARGET_DIR/release/heard-desktop"
fi

if [[ -z "$UNSTRIPPED_BIN" || ! -f "$UNSTRIPPED_BIN" ]]; then
  echo "Release binary not found at: ${UNSTRIPPED_BIN:-<empty>}" >&2
  exit 1
fi

# Validate the binary is a macOS Mach-O release binary free of debug/test-harness code.
FILE_INFO="$(file -b "$UNSTRIPPED_BIN")"
if [[ "$FILE_INFO" != *"Mach-O 64-bit executable"* ]]; then
  echo "Refusing non-Mach-O binary ($FILE_INFO): $UNSTRIPPED_BIN" >&2
  exit 1
fi
HOST_ARCH="$(uname -m)"
if [[ "$FILE_INFO" != *"$HOST_ARCH"* && "$FILE_INFO" != *"universal binary"* ]]; then
  echo "Refusing binary with mismatched architecture ($FILE_INFO, expected $HOST_ARCH): $UNSTRIPPED_BIN" >&2
  exit 1
fi
python3 - "$UNSTRIPPED_BIN" <<'PY'
import sys

path = sys.argv[1]
with open(path, "rb") as fh:
    data = fh.read()

if b"HEARD_DESKTOP_DEBUG_BUILD_DO_NOT_PACKAGE" in data:
    sys.stderr.write(f"Refusing to package a debug build: {path}\n")
    sys.exit(1)

lower = data.lower()
for marker in (
    b"--harness-sock",
    b"heard-desktop-harness",
    b"harnesstelemetry",
    b"open_quick_start",
    b"close_settings",
):
    if marker in lower:
        sys.stderr.write(
            f"Refusing to package a binary containing test-harness marker {marker.decode()!r}: {path}\n"
        )
        sys.exit(1)
PY

mkdir -p "$OUTPUT_DIR"
STAGING_DIR="$(mktemp -d "$OUTPUT_DIR/.Heard.app.staging.XXXXXX")"
trap 'rm -rf "$STAGING_DIR"' EXIT

STAGED_APP="$STAGING_DIR/Heard.app"
mkdir -p "$STAGED_APP/Contents/MacOS" "$STAGED_APP/Contents/Resources"

cp "$UNSTRIPPED_BIN" "$STAGED_APP/Contents/MacOS/heard-desktop"
chmod +x "$STAGED_APP/Contents/MacOS/heard-desktop"
strip -x "$STAGED_APP/Contents/MacOS/heard-desktop" 2>/dev/null || strip "$STAGED_APP/Contents/MacOS/heard-desktop"

cat > "$STAGED_APP/Contents/Info.plist" <<'PLIST'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleName</key>
  <string>Heard</string>
  <key>CFBundleDisplayName</key>
  <string>Heard</string>
  <key>CFBundleIdentifier</key>
  <string>app.heard.desktop</string>
  <key>CFBundleVersion</key>
  <string>0.1.0</string>
  <key>CFBundleShortVersionString</key>
  <string>0.1.0</string>
  <key>CFBundleExecutable</key>
  <string>heard-desktop</string>
  <key>CFBundlePackageType</key>
  <string>APPL</string>
  <key>CFBundleDevelopmentRegion</key>
  <string>en</string>
  <key>CFBundleLocalizations</key>
  <array>
    <string>en</string>
    <string>zh-Hans</string>
  </array>
  <key>LSMinimumSystemVersion</key>
  <string>14.4</string>
  <key>LSUIElement</key>
  <true/>
  <key>NSHighResolutionCapable</key>
  <true/>
  <key>NSMicrophoneUsageDescription</key>
  <string>Heard uses the microphone to record what you say in meetings.</string>
  <key>NSAudioCaptureUsageDescription</key>
  <string>Heard records your computer's sound to capture the other side of your meetings. Music and video apps you exclude are left out.</string>
</dict>
</plist>
PLIST

# Localized permission prompts (macOS shows these in the system's language).
mkdir -p "$STAGED_APP/Contents/Resources/en.lproj" "$STAGED_APP/Contents/Resources/zh-Hans.lproj"
cat > "$STAGED_APP/Contents/Resources/en.lproj/InfoPlist.strings" <<'STRINGS'
"NSMicrophoneUsageDescription" = "Heard uses the microphone to record what you say in meetings.";
"NSAudioCaptureUsageDescription" = "Heard records your computer's sound to capture the other side of your meetings. Music and video apps you exclude are left out.";
STRINGS
cat > "$STAGED_APP/Contents/Resources/zh-Hans.lproj/InfoPlist.strings" <<'STRINGS'
"NSMicrophoneUsageDescription" = "Heard 用麦克风录下你在会议中说的话。";
"NSAudioCaptureUsageDescription" = "Heard 录制电脑播放的声音，用来录下会议里对方说的话。你排除的音乐、视频等应用不会被录进去。";
STRINGS

plutil -lint "$STAGED_APP/Contents/Info.plist" >/dev/null
plutil -lint "$STAGED_APP/Contents/Resources/en.lproj/InfoPlist.strings" >/dev/null
plutil -lint "$STAGED_APP/Contents/Resources/zh-Hans.lproj/InfoPlist.strings" >/dev/null
codesign --force --deep --sign - "$STAGED_APP"
codesign --verify --deep --strict "$STAGED_APP"

APP="$OUTPUT_DIR/Heard.app"
rm -rf "$APP"
mv "$STAGED_APP" "$APP"
rm -rf "$STAGING_DIR"
trap - EXIT

UNSTRIPPED_BYTES="$(stat -f "%z" "$UNSTRIPPED_BIN")"
STRIPPED_BYTES="$(stat -f "%z" "$APP/Contents/MacOS/heard-desktop")"
BUNDLE_SIZE_HUMAN="$(du -sh "$APP" | awk '{print $1}')"
BUNDLE_SIZE_KB="$(du -sk "$APP" | awk '{print $1}')"

echo "Packaged: $APP"
echo "source_binary=$UNSTRIPPED_BIN"
echo "unstripped_binary_bytes=$UNSTRIPPED_BYTES"
echo "stripped_binary_bytes=$STRIPPED_BYTES"
echo "app_bundle_size=$BUNDLE_SIZE_HUMAN (${BUNDLE_SIZE_KB} KB)"
