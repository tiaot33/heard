#!/usr/bin/env bash
set -euo pipefail

# Run all real-code Go property tests for verify-heard-invariants via `go test -overlay`
# using a temporary overlay outside the repo so zero files are written inside apps/server.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SKILL_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
REPO_ROOT="$(cd "$SKILL_DIR/../../.." && pwd)"
PROP_DIR="$SKILL_DIR/properties"
SERVER_DIR="$REPO_ROOT/apps/server"

TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/heard-prop-overlay.XXXXXX")"
trap 'rm -rf "$TMP_DIR"' EXIT

OVERLAY_FILE="$TMP_DIR/overlay.json"

python3 - "$SERVER_DIR" "$PROP_DIR" "$OVERLAY_FILE" <<'PY'
import json
import os
import sys

server_dir, prop_dir, overlay_file = sys.argv[1:4]
overlay = {
    "Replace": {
        os.path.join(server_dir, "internal/voiceprint/prop83_slicer_test.go"): os.path.join(prop_dir, "prop83_slicer_test.go"),
        os.path.join(server_dir, "internal/pipeline/prop83_85_pipeline_test.go"): os.path.join(prop_dir, "prop83_85_pipeline_test.go"),
        os.path.join(server_dir, "internal/pipeline/prop119_split_test.go"): os.path.join(prop_dir, "prop119_split_test.go"),
        os.path.join(server_dir, "internal/db/prop119_raw_transcript_test.go"): os.path.join(prop_dir, "prop119_raw_transcript_test.go"),
        os.path.join(server_dir, "internal/httpapi/prop87_secrets_test.go"): os.path.join(prop_dir, "prop87_secrets_test.go"),
    }
}
with open(overlay_file, "w", encoding="utf-8") as fh:
    json.dump(overlay, fh, indent=2)
PY

cd "$SERVER_DIR"
go test -overlay "$OVERLAY_FILE" -v -count=1 -run '^TestProp' \
  ./internal/db \
  ./internal/voiceprint \
  ./internal/pipeline \
  ./internal/httpapi \
  "$@"
