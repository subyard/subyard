#!/usr/bin/env bash
# Run a declared release check on its assigned slot. Keep this entry point for receipt identity.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

# Historical receipt commands pass a bare core VM selector to this entry point.
if [ "$#" -gt 0 ] && [[ "$1" != -* && "$1" != *:* ]]; then
  set -- "vm:$1" "${@:2}"
fi
exec python3 -B "$ROOT/dev/release-acceptance.py" launch-check "$@"
