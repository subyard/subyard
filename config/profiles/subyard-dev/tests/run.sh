#!/usr/bin/env bash
# Host-free checks owned by the subyard-dev profile.
set -euo pipefail
umask 0022
export TMPDIR="${SUBYARD_RUN_TEMP:-/tmp}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../.." && pwd)"
bash "$ROOT/config/profiles/subyard-dev/tests/subyard-dev-provision.sh"
bash "$ROOT/config/profiles/subyard-dev/tests/e2e-controller.sh"
bash "$ROOT/config/profiles/subyard-dev/tests/e2e/acceptance.sh" --help >/dev/null
bash "$ROOT/config/profiles/subyard-dev/tests/cache-contract.sh"

python3 "$ROOT/config/profiles/subyard-dev/tests/trim-gocache-test.py"
python3 "$ROOT/config/profiles/subyard-dev/tests/trim-cargo-targets-test.py"
