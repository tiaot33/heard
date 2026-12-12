#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DESKTOP_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
OUTPUT_DIR="$DESKTOP_DIR/dist"
SKIP_BUILD=0

while [[ $# -gt 0 ]]; do
  case "$1" in
    --output-dir)
      OUTPUT_DIR="$2"
      shift 2
      ;;
    --skip-build)
      SKIP_BUILD=1
      shift
      ;;
    -h|--help)
      echo "Usage: $0 [--output-dir <dir>] [--skip-build]"
      exit 0
      ;;
    *)
      echo "Unknown option: $1" >&2
      exit 1
      ;;
  esac
done

if [[ "$SKIP_BUILD" -eq 0 ]]; then
  echo "Building heard-desktop (release)..."
  cargo build --release --manifest-path "$DESKTOP_DIR/Cargo.toml"
fi

UNSTRIPPED_BIN="$DESKTOP_DIR/target/release/heard-desktop"
if [[ ! -f "$UNSTRIPPED_BIN" ]]; then
  echo "Release binary not found at $UNSTRIPPED_BIN" >&2
  exit 1
fi

mkdir -p "$OUTPUT_DIR"
APP="$OUTPUT_DIR/Heard.app"
rm -rf "$APP"
mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources"

cp "$UNSTRIPPED_BIN" "$APP/Contents/MacOS/heard-desktop"
chmod +x "$APP/Contents/MacOS/heard-desktop"
strip -x "$APP/Contents/MacOS/heard-desktop" 2>/dev/null || strip "$APP/Contents/MacOS/heard-desktop"

cat > "$APP/Contents/Info.plist" <<'PLIST'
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
  <key>LSMinimumSystemVersion</key>
  <string>14.4</string>
  <key>LSUIElement</key>
  <true/>
  <key>NSHighResolutionCapable</key>
  <true/>
  <key>NSMicrophoneUsageDescription</key>
  <string>Heard records your local microphone as the left channel during meetings.</string>
  <key>NSAudioCaptureUsageDescription</key>
  <string>Heard captures remote meeting audio via CoreAudio Process Tap as the right channel.</string>
</dict>
</plist>
PLIST

plutil -lint "$APP/Contents/Info.plist" >/dev/null
codesign --force --deep --sign - "$APP"
codesign --verify --deep --strict "$APP"

UNSTRIPPED_BYTES="$(stat -f "%z" "$UNSTRIPPED_BIN")"
STRIPPED_BYTES="$(stat -f "%z" "$APP/Contents/MacOS/heard-desktop")"
BUNDLE_SIZE_HUMAN="$(du -sh "$APP" | awk '{print $1}')"
BUNDLE_SIZE_KB="$(du -sk "$APP" | awk '{print $1}')"

echo "Packaged: $APP"
echo "unstripped_binary_bytes=$UNSTRIPPED_BYTES"
echo "stripped_binary_bytes=$STRIPPED_BYTES"
echo "app_bundle_size=$BUNDLE_SIZE_HUMAN (${BUNDLE_SIZE_KB} KB)"
