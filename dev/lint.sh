#!/usr/bin/env bash
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"
status=0
python3 dev/lint-shell-pipelines.py || status=$?
python3 dev/lint-downloads.py || status=$?
python3 -B dev/generate-testing-docs.py --check || {
  code=$?
  if [ "$status" -eq 0 ]; then
    status=$code
  fi
}
for script in dev/lint-workflows.sh dev/lint-python.sh dev/lint-go.sh; do
  if bash "$script"; then
    continue
  else
    code=$?
    printf '%s: failed (exit %s)\n' "$script" "$code" >&2
    if [ "$status" -eq 0 ]; then
      status=$code
    fi
  fi
done
exit "$status"
