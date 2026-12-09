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
# Product producers run as root. The local contract below runs unprivileged and maps root in a
# user namespace, which Ubuntu's AppArmor restriction denies; lift it in this disposable guest.
if sysctl -n kernel.apparmor_restrict_unprivileged_userns >/dev/null 2>&1; then
  sudo -n sysctl -w kernel.apparmor_restrict_unprivileged_userns=0
fi
python3 "$ROOT/tests/producer-run.py"
bash "$ROOT/dev/e2e/p0-guest.sh" fixture-platform "$(date +%s)"
sudo -n env SUBYARD_E2E_VM=1 python3 "$ROOT/dev/e2e/producer-lifecycle.py"
