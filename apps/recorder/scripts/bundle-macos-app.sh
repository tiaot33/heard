#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
RECORDER_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"

if ! command -v cargo >/dev/null 2>&1 && [[ -d "${HOME}/.cargo/bin" ]]; then
    export PATH="${HOME}/.cargo/bin:${PATH}"
fi

BUILD_PROFILE="${BUILD_PROFILE:-release}"
CODESIGN_IDENTITY="${CODESIGN_IDENTITY:--}"
TARGET_DIR="${CARGO_TARGET_DIR:-${RECORDER_DIR}/target}"

if [[ "${BUILD_PROFILE}" == "release" ]]; then
    cargo build --release --manifest-path "${RECORDER_DIR}/Cargo.toml"
    BIN_PATH="${TARGET_DIR}/release/heard-recorder"
else
    cargo build --manifest-path "${RECORDER_DIR}/Cargo.toml"
    BIN_PATH="${TARGET_DIR}/debug/heard-recorder"
fi

APP_DIR="${TARGET_DIR}/macos/HeardRecorder.app"
CONTENTS_DIR="${APP_DIR}/Contents"
MACOS_DIR="${CONTENTS_DIR}/MacOS"

rm -rf "${APP_DIR}"
mkdir -p "${MACOS_DIR}"

cp "${BIN_PATH}" "${MACOS_DIR}/heard-recorder"
chmod +x "${MACOS_DIR}/heard-recorder"
cp "${RECORDER_DIR}/macos/Info.plist" "${CONTENTS_DIR}/Info.plist"

plutil -lint "${CONTENTS_DIR}/Info.plist"
codesign --force --deep --sign "${CODESIGN_IDENTITY}" "${APP_DIR}"
codesign --verify --deep --strict "${APP_DIR}"

echo "Signed bundle ready: ${APP_DIR}"
echo "Executable: ${MACOS_DIR}/heard-recorder"
