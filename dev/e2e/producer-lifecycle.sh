#!/usr/bin/env bash
# The controller owns the disposable VM lease and source bundle.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
if [ "${1:-}" = --preflight ]; then
  python3 -m py_compile "$ROOT/scripts/lib/producer-run.py" "$ROOT/tests/producer-run.py" "$ROOT/dev/e2e/producer-lifecycle.py"
  shellcheck -x -S warning "$ROOT/scripts/provision-profile.sh" "$0"
  exit
fi
[ "${SUBYARD_E2E_VM:-}" = 1 ] || exit 2
# Product producers run as root. The local contract runs unprivileged and maps root in a user
# namespace, which Ubuntu's AppArmor restriction denies. Lift it for that contract only, so the
# real Incus phase below keeps the guest's own policy.
restrict="$(sysctl -n kernel.apparmor_restrict_unprivileged_userns 2>/dev/null || true)"
[ "${restrict:-0}" = 0 ] || sudo -n sysctl -qw kernel.apparmor_restrict_unprivileged_userns=0
python3 "$ROOT/tests/producer-run.py"
[ "${restrict:-0}" = 0 ] || sudo -n sysctl -qw kernel.apparmor_restrict_unprivileged_userns="$restrict"
bash "$ROOT/dev/e2e/p0-guest.sh" fixture-platform "$(date +%s)"
sudo -n env SUBYARD_E2E_VM=1 python3 "$ROOT/dev/e2e/producer-lifecycle.py"
