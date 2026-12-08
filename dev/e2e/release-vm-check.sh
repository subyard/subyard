#!/usr/bin/env bash
# Run a declared release check on its assigned slot. Keep this entry point for receipt identity.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

exec python3 -B "$ROOT/dev/release-acceptance.py" launch-check "$@"
