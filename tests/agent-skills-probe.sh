#!/usr/bin/env bash
# The native skill probe with fake clients: late registration and client error text.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
exec python3 -B "$ROOT/tests/agent-skills-probe.py"
