#!/usr/bin/env bash
# Existing record and correlation contracts are small enough for the early matrix.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../.." && pwd)"
if [ -z "${SUBYARD_TELEMETRY_COLLECTOR:-}" ]; then
  scratch="$(mktemp -d "${SUBYARD_RUN_TEMP:-/tmp}/telemetry.XXXXXX")"
  trap 'find "$scratch" -depth -delete' EXIT
  export SUBYARD_TELEMETRY_COLLECTOR="$scratch/subyard-telemetry"
  go -C "$ROOT" build -o "$SUBYARD_TELEMETRY_COLLECTOR" ./config/profiles/telemetry/cmd/telemetry
fi
bash "$ROOT/tests/helpers/permission-umasks.sh" \
  "$ROOT/config/profiles/telemetry/tests/records-test.py" \
  "$ROOT/config/profiles/telemetry/tests/resources-test.py"
