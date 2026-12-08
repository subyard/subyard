#!/usr/bin/env bash
# Release activation records the grant of each running yard that selects the profile.
set -euo pipefail
profile="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
exec python3 -B "$profile/grant.py" --runtime "$@"
