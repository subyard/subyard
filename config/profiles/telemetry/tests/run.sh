#!/usr/bin/env bash
set -euo pipefail
umask 0022
export TMPDIR="${SUBYARD_RUN_TEMP:-/tmp}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SOURCE="$(cd "$ROOT/../../.." && pwd)"
cd "$SOURCE"
[ "$#" -eq 0 ] || { printf 'Usage: tests/run.sh\n' >&2; exit 2; }
permissions="$ROOT/tests/permissions.sh"
[ -f "$permissions" ] && [ ! -L "$permissions" ] \
  || { printf 'FAIL: unsafe telemetry permission check: %s\n' "$permissions" >&2; exit 1; }
scratch="$(mktemp -d "$TMPDIR/telemetry.XXXXXX")"
trap 'find "$scratch" -depth -delete' EXIT
# Producer and permission checks share this build.
export SUBYARD_TELEMETRY_COLLECTOR="$scratch/subyard-telemetry"
go build -o "$SUBYARD_TELEMETRY_COLLECTOR" ./config/profiles/telemetry/cmd/telemetry
bash "$permissions"
for check in assets headers-helper process native native-signals failure-evidence launcher lifecycle forward owner sqlite-fixture privacy-canary; do
  python3 -B "$ROOT/tests/$check-test.py"
done
bash "$ROOT/tests/broker-controller-test.sh"
python3 -B - "$ROOT" <<'PY'
import ast, pathlib, sys
for path in pathlib.Path(sys.argv[1]).rglob('*.py'):
    ast.parse(path.read_text(), filename=str(path))
PY
bash -n "$ROOT/profile.sh" "$ROOT/runtime.sh"
go vet ./config/profiles/telemetry/collector
go test -race -count=1 ./config/profiles/telemetry/collector ./dev/telemetry-compare/minimal
