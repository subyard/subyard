#!/usr/bin/env bash
# Host-free contracts of the test-VM client profile.
set -euo pipefail
PROFILE="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
ROOT="$(cd "$PROFILE/../../.." && pwd)"
export PYTHONDONTWRITEBYTECODE=1 TMPDIR="${SUBYARD_RUN_TEMP:-/tmp}"
go -C "$ROOT" test -count=1 ./config/profiles/test-vms-client/tests
python3 -B "$PROFILE/tests/skill-delivery-test.py"
python3 -B "$PROFILE/tests/grant-test.py"
bash "$PROFILE/tests/image-selection.sh"
bash "$PROFILE/tests/keeper-jobs.sh"
bash "$PROFILE/tests/client-handles.sh"
