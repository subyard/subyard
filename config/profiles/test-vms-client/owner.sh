#!/usr/bin/env bash
# Record or remove this yard's test-VM pool grant on the owner host. The guest
# client and skill stay with the ordinary profile hook, provision.sh.
set -euo pipefail
profile="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
root="$(cd "$profile/../../.." && pwd)"
# shellcheck source=scripts/lib/engine-context.sh
. "$root/scripts/lib/engine-context.sh"
subyard_require_engine_context || exit 2
exec python3 -B "$profile/grant.py" "$@"
