#!/usr/bin/env bash
# Release activation records the grant of each running yard that selects the profile
# and names the stopped yards and the yards without it that lose pool access.
set -euo pipefail
profile="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
exec python3 -B "$profile/grant.py" --runtime "$@"
