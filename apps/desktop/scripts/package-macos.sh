#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DESKTOP_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
MANIFEST_PATH="$DESKTOP_DIR/Cargo.toml"
OUTPUT_DIR="$DESKTOP_DIR/dist"
ENTITLEMENTS_PATH="$DESKTOP_DIR/macos/entitlements.plist"
ICON_PATH="$DESKTOP_DIR/assets/AppIcon.icns"
CODESIGN_IDENTITY="${CODESIGN_IDENTITY:--}"
SKIP_BUILD=0
BUILD_DMG=0
NOTARIZE=0
BINARY_PATH=""
TARGET=""
VERSION=""
BUILD_NUMBER=""

usage() {
  cat <<EOF
Usage: $0 [options]

Options:
  --output-dir <dir>       Output directory (default: apps/desktop/dist)
  --version <semver>       App version (default: read from apps/desktop/Cargo.toml)
  --build-number <num>     CFBundleVersion override (default: numeric X.Y.Z core of version)
  --target <triple>        Cargo target triple (e.g. aarch64-apple-darwin)
  --sign-identity <id>     codesign identity (default: \$CODESIGN_IDENTITY or "-")
  --entitlements <path>    Entitlements plist used for Developer ID signing
  --dmg                    Also create Heard-<version>-macos-<arch>.dmg
  --notarize               Notarize & staple the DMG (requires --dmg and Developer ID)
  --skip-build             Skip cargo build
  --binary <path>          Prebuilt binary path (requires --skip-build)
  -h, --help               Show this help
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --output-dir)
      [[ $# -ge 2 ]] || { echo "--output-dir requires a value" >&2; exit 1; }
      OUTPUT_DIR="$2"
      shift 2
      ;;
    --version)
      [[ $# -ge 2 ]] || { echo "--version requires a value" >&2; exit 1; }
      VERSION="$2"
      shift 2
      ;;
    --build-number)
      [[ $# -ge 2 ]] || { echo "--build-number requires a value" >&2; exit 1; }
      BUILD_NUMBER="$2"
      shift 2
      ;;
    --target)
      [[ $# -ge 2 ]] || { echo "--target requires a value" >&2; exit 1; }
      TARGET="$2"
      shift 2
      ;;
    --sign-identity)
      [[ $# -ge 2 ]] || { echo "--sign-identity requires a value" >&2; exit 1; }
      CODESIGN_IDENTITY="$2"
      shift 2
      ;;
    --entitlements)
      [[ $# -ge 2 ]] || { echo "--entitlements requires a value" >&2; exit 1; }
      ENTITLEMENTS_PATH="$2"
      shift 2
      ;;
    --dmg)
      BUILD_DMG=1
      shift
      ;;
    --notarize)
      NOTARIZE=1
      shift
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
      usage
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

if [[ "$NOTARIZE" -eq 1 ]]; then
  if [[ "$BUILD_DMG" -ne 1 ]]; then
    echo "--notarize requires --dmg" >&2
    exit 1
  fi
  if [[ "$CODESIGN_IDENTITY" == "-" || -z "$CODESIGN_IDENTITY" ]]; then
    echo "--notarize requires a real Developer ID signing identity (not ad-hoc '-')" >&2
    exit 1
  fi
fi

# Resolve version from Cargo.toml if not provided.
if [[ -z "$VERSION" ]]; then
  VERSION="$(python3 - "$MANIFEST_PATH" <<'PY'
import re, sys
in_package = False
with open(sys.argv[1], "r", encoding="utf-8") as fh:
    for raw in fh:
        line = raw.strip()
        if line.startswith("["):
            in_package = (line == "[package]")
            continue
        if in_package:
            m = re.match(r'^version\s*=\s*"([^"]+)"', line)
            if m:
                print(m.group(1))
                sys.exit(0)
sys.stderr.write("Failed to extract package.version from Cargo.toml\n")
sys.exit(1)
PY
)"
fi

if [[ ! "$VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+([+-][0-9A-Za-z.-]+)?$ ]]; then
  echo "Invalid version string '$VERSION' (expected SemVer like 0.2.0 or 0.2.0-rc.1)" >&2
  exit 1
fi

if [[ -z "$BUILD_NUMBER" ]]; then
  BUILD_NUMBER="${VERSION%%[-+]*}"
fi

if [[ ! "$BUILD_NUMBER" =~ ^[0-9]+(\.[0-9]+){0,2}$ ]]; then
  echo "Invalid CFBundleVersion '$BUILD_NUMBER' (expected 1-3 dot-separated integers)" >&2
  exit 1
fi

TEMP_PATHS=()
cleanup() {
  for p in "${TEMP_PATHS[@]:-}"; do
    [[ -n "$p" && -e "$p" ]] && rm -rf "$p"
  done
}
trap cleanup EXIT

UNSTRIPPED_BIN="$BINARY_PATH"

if [[ "$SKIP_BUILD" -eq 0 ]]; then
  echo "Building heard-desktop (release, locked, target=${TARGET:-host}, no test-harness)..."
  BUILD_JSON="$(mktemp)"
  TEMP_PATHS+=("$BUILD_JSON")

  CARGO_ARGS=(
    build
    --release
    --locked
    --manifest-path "$MANIFEST_PATH"
    --message-format=json-render-diagnostics
  )
  if [[ -n "$TARGET" ]]; then
    CARGO_ARGS+=(--target "$TARGET")
  fi

  cargo "${CARGO_ARGS[@]}" >"$BUILD_JSON"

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
elif [[ -z "$UNSTRIPPED_BIN" ]]; then
  TARGET_DIR="$(cargo metadata --no-deps --format-version 1 --manifest-path "$MANIFEST_PATH" | python3 -c 'import json,sys; print(json.load(sys.stdin)["target_directory"])')"
  if [[ -n "$TARGET" ]]; then
    UNSTRIPPED_BIN="$TARGET_DIR/$TARGET/release/heard-desktop"
  else
    UNSTRIPPED_BIN="$TARGET_DIR/release/heard-desktop"
  fi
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

EXPECTED_ARCH="$(uname -m)"
if [[ "$TARGET" == "aarch64-apple-darwin" ]]; then
  EXPECTED_ARCH="arm64"
elif [[ "$TARGET" == "x86_64-apple-darwin" ]]; then
  EXPECTED_ARCH="x86_64"
elif [[ -n "$TARGET" ]]; then
  echo "Unsupported macOS target '$TARGET' (expected aarch64-apple-darwin or x86_64-apple-darwin)" >&2
  exit 1
fi

if [[ "$FILE_INFO" != *"$EXPECTED_ARCH"* && "$FILE_INFO" != *"universal binary"* ]]; then
  echo "Refusing binary with mismatched architecture ($FILE_INFO, expected $EXPECTED_ARCH): $UNSTRIPPED_BIN" >&2
  exit 1
fi

case "$EXPECTED_ARCH" in
  arm64)  ARCH_TAG="arm64" ;;
  x86_64) ARCH_TAG="x64" ;;
  *)      ARCH_TAG="$EXPECTED_ARCH" ;;
esac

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
TEMP_PATHS+=("$STAGING_DIR")

STAGED_APP="$STAGING_DIR/Heard.app"
mkdir -p "$STAGED_APP/Contents/MacOS" "$STAGED_APP/Contents/Resources"

if [[ ! -f "$ICON_PATH" ]]; then
  echo "App icon not found at: $ICON_PATH (run apps/desktop/scripts/generate-icons.py)" >&2
  exit 1
fi

cp "$UNSTRIPPED_BIN" "$STAGED_APP/Contents/MacOS/heard-desktop"
chmod +x "$STAGED_APP/Contents/MacOS/heard-desktop"
strip -x "$STAGED_APP/Contents/MacOS/heard-desktop" 2>/dev/null || strip "$STAGED_APP/Contents/MacOS/heard-desktop"
cp "$ICON_PATH" "$STAGED_APP/Contents/Resources/AppIcon.icns"

cat > "$STAGED_APP/Contents/Info.plist" <<PLIST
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
  <string>${BUILD_NUMBER}</string>
  <key>CFBundleShortVersionString</key>
  <string>${VERSION}</string>
  <key>CFBundleExecutable</key>
  <string>heard-desktop</string>
  <key>CFBundleIconFile</key>
  <string>AppIcon</string>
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

SIGNING_MODE="adhoc"
if [[ "$CODESIGN_IDENTITY" == "-" ]]; then
  codesign --force --deep --sign - "$STAGED_APP"
  codesign --verify --deep --strict "$STAGED_APP"
else
  SIGNING_MODE="developer-id"
  if [[ ! -f "$ENTITLEMENTS_PATH" ]]; then
    echo "Entitlements file not found: $ENTITLEMENTS_PATH" >&2
    exit 1
  fi
  plutil -lint "$ENTITLEMENTS_PATH" >/dev/null
  if grep -qE 'com\.apple\.security\.(app-sandbox|get-task-allow)' "$ENTITLEMENTS_PATH"; then
    echo "Refusing entitlements with app-sandbox or get-task-allow: $ENTITLEMENTS_PATH" >&2
    exit 1
  fi
  codesign \
    --force \
    --deep \
    --options runtime \
    --timestamp \
    --entitlements "$ENTITLEMENTS_PATH" \
    --sign "$CODESIGN_IDENTITY" \
    "$STAGED_APP"
  codesign --verify --deep --strict --verbose=2 "$STAGED_APP"
fi

APP="$OUTPUT_DIR/Heard.app"
rm -rf "$APP"
mv "$STAGED_APP" "$APP"

UNSTRIPPED_BYTES="$(stat -f "%z" "$UNSTRIPPED_BIN")"
STRIPPED_BYTES="$(stat -f "%z" "$APP/Contents/MacOS/heard-desktop")"
BUNDLE_SIZE_HUMAN="$(du -sh "$APP" | awk '{print $1}')"
BUNDLE_SIZE_KB="$(du -sk "$APP" | awk '{print $1}')"

echo "Packaged: $APP"
echo "version=$VERSION (CFBundleVersion=$BUILD_NUMBER)"
echo "arch=$ARCH_TAG"
echo "signing_mode=$SIGNING_MODE"
echo "source_binary=$UNSTRIPPED_BIN"
echo "unstripped_binary_bytes=$UNSTRIPPED_BYTES"
echo "stripped_binary_bytes=$STRIPPED_BYTES"
echo "app_bundle_size=$BUNDLE_SIZE_HUMAN (${BUNDLE_SIZE_KB} KB)"

if [[ "$BUILD_DMG" -eq 1 ]]; then
  DMG_NAME="Heard-${VERSION}-macos-${ARCH_TAG}.dmg"
  DMG_PATH="$OUTPUT_DIR/$DMG_NAME"
  DMG_STAGE="$(mktemp -d "$OUTPUT_DIR/.dmg-stage.XXXXXX")"
  TEMP_PATHS+=("$DMG_STAGE")

  cp -R "$APP" "$DMG_STAGE/Heard.app"
  ln -s /Applications "$DMG_STAGE/Applications"

  rm -f "$DMG_PATH"
  hdiutil create \
    -volname "Heard ${VERSION}" \
    -srcfolder "$DMG_STAGE" \
    -ov \
    -format UDZO \
    "$DMG_PATH" >/dev/null

  if [[ "$SIGNING_MODE" == "developer-id" ]]; then
    codesign --force --timestamp --sign "$CODESIGN_IDENTITY" "$DMG_PATH"
    codesign --verify --verbose=2 "$DMG_PATH"
  fi

  if [[ "$NOTARIZE" -eq 1 ]]; then
    echo "Submitting $DMG_NAME for Apple Notarization..."
    if [[ -n "${APPLE_API_KEY_PATH:-}" && -n "${APPLE_API_KEY_ID:-}" && -n "${APPLE_API_ISSUER_ID:-}" ]]; then
      xcrun notarytool submit "$DMG_PATH" \
        --key "$APPLE_API_KEY_PATH" \
        --key-id "$APPLE_API_KEY_ID" \
        --issuer "$APPLE_API_ISSUER_ID" \
        --wait
    elif [[ -n "${NOTARY_KEYCHAIN_PROFILE:-}" ]]; then
      xcrun notarytool submit "$DMG_PATH" \
        --keychain-profile "$NOTARY_KEYCHAIN_PROFILE" \
        --wait
    else
      echo "Notarization requested but neither APPLE_API_KEY_PATH/ID/ISSUER_ID nor NOTARY_KEYCHAIN_PROFILE is set" >&2
      exit 1
    fi

    echo "Stapling notarization ticket to $DMG_NAME..."
    xcrun stapler staple "$DMG_PATH"
    xcrun stapler validate "$DMG_PATH"
    spctl --assess --type open --context context:primary-signature --verbose=2 "$DMG_PATH"
    echo "notarized=true"
  else
    echo "notarized=false"
  fi

  DMG_BYTES="$(stat -f "%z" "$DMG_PATH")"
  echo "dmg=$DMG_PATH ($DMG_BYTES bytes)"
fi
