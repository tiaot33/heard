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
      echo "Usage: $0 [--output-dir <dir>] [--skip-build] [--binary <path>]"
      exit 0
      ;;
    *)
      echo "Unknown option: $1" >&2
      exit 1
      ;;
  esac
done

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

  if [[ -z "$UNSTRIPPED_BIN" ]]; then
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
  fi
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

plutil -lint "$STAGED_APP/Contents/Info.plist" >/dev/null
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
