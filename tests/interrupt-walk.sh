#!/usr/bin/env bash
# The interruption walk of dev/e2e/interrupt-command.py with a fake Incus monitor and fake commands.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
bash "$ROOT/dev/e2e/interrupt-walk.sh" --preflight
python3 -B "$ROOT/tests/interrupt-walk.py"
printf 'ok: the interruption walk proves its cuts, bounds an attempt and leaves no process\n'
