#!/usr/bin/env bash
# Real-parser contract: changing the production unit back to a oneshot forced-restart
# service must fail verification on the oldest systemd behavior that rejected it.
# Installer contract: upgrades prepare the network lock before enabling the unit.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TEST_LIB_DIE_STATUS=1
# shellcheck source=tests/helpers/test-lib.sh
. "$ROOT/tests/helpers/test-lib.sh"
TEMPLATE="$ROOT/config/systemd/subyard-power-reconcile.service.in"

fail() { die "power-reconciler-systemd: $*"; }

command -v systemd-analyze >/dev/null 2>&1 \
  || fail 'systemd-analyze is required for the real unit parser contract'
[ -r "$TEMPLATE" ] || fail "unit template is unavailable: $TEMPLATE"
systemd_version="$(systemd-analyze --version | awk 'NR == 1 { print $2 }')"
[[ "$systemd_version" =~ ^[0-9]+$ ]] \
  || fail "cannot identify systemd version: $systemd_version"

temporary="$(mktemp -d "${TMPDIR:-/tmp}/subyard-power-reconciler-systemd.XXXXXX")"
cleanup() {
  find "$temporary" -depth -delete
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

unit="$temporary/subyard-power-reconcile.service"
incompatible_unit="$temporary/subyard-power-reconcile-incompatible.service"
diagnostics="$temporary/systemd-analyze.stderr"
sed 's|@SUBYARD_POWER_RECONCILER@|/bin/true|g' "$TEMPLATE" > "$unit"
# Inspect the rendered unit and produce a synthetic variant for the real parser.
python3 -B - "$unit" "$incompatible_unit" <<'PY_UNIT'
from configparser import ConfigParser
from pathlib import Path
import sys


class UnitOptions(dict):
    def __setitem__(self, key, value):
        # ConfigParser collects each assignment as a list before joining its lines.
        append = key == "Wants" or (key == "RestartForceExitStatus" and value != [""])
        if append and isinstance(value, list) and key in self:
            self[key].extend(value)
        else:
            super().__setitem__(key, value)


source = Path(sys.argv[1]).read_text()
unit = ConfigParser(interpolation=None, delimiters=("=",), strict=False, dict_type=UnitOptions)
unit.optionxform = str
unit.read_string(source)
wants = set(unit["Unit"].get("Wants", "").split())
required_wants = {"network-online.target", "incus.service", "incus.socket"}
assert required_wants <= wants, "power reconciler lacks required Wants dependencies"
assert unit["Unit"]["StartLimitIntervalSec"] == "0"
service = unit["Service"]
forced_statuses = set(service.get("RestartForceExitStatus", "").split())
assert forced_statuses == {"75"}, "power reconciler has unexpected RestartForceExitStatus"
for key, value in {"Restart": "on-failure", "RestartSec": "30s", "RuntimeMaxSec": "120"}.items():
    assert service[key] == value, f"power reconciler has unexpected {key}"
# Let systemd override Type while preserving all other directives verbatim.
Path(sys.argv[2]).write_text(source + "\n[Service]\nType=oneshot\n")
PY_UNIT

if [ "$systemd_version" -lt 256 ] && systemd-analyze verify "$incompatible_unit" 2>"$diagnostics"; then
  fail "systemd $systemd_version unexpectedly accepted the incompatible synthetic oneshot unit"
fi

# An upgraded host may not have the network lock yet. Installing the new boot
# reconciler must make managed starts usable immediately, before the next boot.
(
  # shellcheck source=tests/helpers/test-context.sh
  . "$ROOT/tests/helpers/test-context.sh"
  setup_test_context "$temporary/install"
  fake_bin="$temporary/install/bin"
  mkdir -p "$fake_bin"
  export SUBYARD_POWER_ENGINE_SOURCE="$temporary/install/engine"
  export SUBYARD_POWER_LIBEXEC_DIR="$temporary/install/libexec"
  export SUBYARD_POWER_RECONCILER_PATH="$SUBYARD_POWER_LIBEXEC_DIR/yard-boot-reconcile"
  export SUBYARD_POWER_UNIT_PATH="$temporary/install/power.service"
  export SUBYARD_GUEST_RESET_STATE_DIR="$temporary/install/guest-reset"
  export TEST_NETWORK_LOCK="$temporary/install/network.lock"
  export TEST_SYSTEMCTL_LOG="$temporary/install/systemctl.log"
  export TEST_NETWORK_LOCK_FAIL=0
  export TEST_READER_BOUNDARY_FAIL=0
  export SUBYARD_USER=root

  cat > "$SUBYARD_POWER_ENGINE_SOURCE" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
if [ "$*" = _publication-contracts ]; then
  [ "$TEST_READER_BOUNDARY_FAIL" = 0 ] || exit 1
  case "$0:$SUBYARD_REPOSITORY_ROOT" in /proc/self/fd/*:/proc/self/fd/*) ;; *) exit 65 ;; esac
  [ "$SUBYARD_REPOSITORY_ROOT/config/systemd/subyard-power-reconcile.service.in" -ef "$TEST_POWER_SOURCE_TEMPLATE" ] || exit 66
  if [ "${TEST_PARENT_PID:-}" ]; then
    [ "$(/usr/bin/id -g)" = "$TEST_READER_GID" ] || exit 67
    [ ! -r "/proc/$TEST_PARENT_PID/fd/${SUBYARD_REPOSITORY_ROOT##*/}/config/systemd/subyard-power-reconcile.service.in" ] || exit 68
    printf 'cross-group-self-fd\n' > "$TEST_READER_MARKER"
  fi
  printf 'eyJ2ZXJzaW9uIjoxLCJyZWFkZXJFcG9jaCI6MiwiY29udHJhY3RzIjpbXX0=\n'; exit 0
fi
[ "$*" != '_network-egress apply' ] || exit 0
[ "$*" = '_network-lock ensure' ] || exit 64
[ "$TEST_NETWORK_LOCK_FAIL" = 0 ] || exit 1
: > "$TEST_NETWORK_LOCK"
EOF
  cat > "$fake_bin/id" <<'EOF'
#!/usr/bin/env bash
if [ "${1:-}" = -u ]; then printf '0\n'; else exec /usr/bin/id "$@"; fi
EOF
  cat > "$fake_bin/install" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
args=()
while [ "$#" -gt 0 ]; do
  case "$1" in
    -o|-g) shift 2 ;;
    *) args+=("$1"); shift ;;
  esac
done
exec /usr/bin/install "${args[@]}"
EOF
  cat > "$fake_bin/systemctl" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "$TEST_SYSTEMCTL_LOG"
case "$1" in
  is-enabled) exit 1 ;;
  enable)
    [ -f "$TEST_NETWORK_LOCK" ] || {
      printf 'network lock unavailable before enabling the new reconciler\n' >&2
      exit 1
    }
    ;;
esac
EOF
  chmod +x "$SUBYARD_POWER_ENGINE_SOURCE" "$fake_bin"/*
  export TEST_POWER_SOURCE_TEMPLATE="$TEMPLATE"
  export PATH="$fake_bin:$PATH"
  if ! bash "$ROOT/scripts/install-power-reconciler.sh" --yes \
      > "$temporary/install/stdout" 2> "$temporary/install/stderr"; then
    cat "$temporary/install/stderr" >&2
    fail 'install did not prepare the network lock before enabling boot reconciliation'
  fi
  [ -f "$TEST_NETWORK_LOCK" ] || fail 'install left the upgraded host without a network lock'
  sed "s|@SUBYARD_POWER_RECONCILER@|$SUBYARD_POWER_RECONCILER_PATH|g" \
    "$ROOT/config/systemd/subyard-nftables-egress.conf.in" \
    | cmp -s - "$temporary/install/nftables.service.d/subyard-egress.conf" \
    || fail 'install did not write the nftables.service drop-in for its reconciler'
  watch_unit="$temporary/install/subyard-guest-reset-watch.service"
  grep -qx "ExecStart=$SUBYARD_POWER_RECONCILER_PATH _guest-reset-watch" "$watch_unit" \
    || fail 'install did not write the guest-reset watcher unit for its reconciler'
  grep -qx 'enable subyard-guest-reset-watch.service' "$TEST_SYSTEMCTL_LOG" \
    && grep -qx 'restart subyard-guest-reset-watch.service' "$TEST_SYSTEMCTL_LOG" \
    || fail 'install did not enable and start the new guest-reset watcher while Incus runs'
  [ "$(stat -c %a "$SUBYARD_GUEST_RESET_STATE_DIR")" = 750 ] \
    || fail 'install did not create the guest-reset records directory for incus-admin'

  # Model the operator handoff without host credentials: the query must inherit
  # its own root/engine handles, and replacing the source must not change either
  # the queried engine or the installed bytes.
  cat > "$fake_bin/runuser" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
[ "$1" = -u ] && [ "$2" = fixture-operator ] && [ "$3" = -- ] || exit 90
shift 3
[ "$1" = env ] && [ "$5" = _publication-contracts ] || exit 91
case "$2" in SUBYARD_REPOSITORY_ROOT=/proc/self/fd/[0-9]*) ;; *) exit 92 ;; esac
case "$4" in /proc/self/fd/[0-9]*) ;; *) exit 93 ;; esac
[ -r "${2#*=}/config/systemd/subyard-power-reconcile.service.in" ] || exit 94
cmp "$4" "$SUBYARD_POWER_ENGINE_SOURCE" || exit 95
mv "$SUBYARD_POWER_ENGINE_SOURCE" "$SUBYARD_POWER_ENGINE_SOURCE.before"
printf '#!/bin/sh\nexit 87\n' > "$SUBYARD_POWER_ENGINE_SOURCE"
chmod 0700 "$SUBYARD_POWER_ENGINE_SOURCE"
exec "$@"
EOF
  chmod 0700 "$fake_bin/runuser"
  export SUBYARD_USER=fixture-operator
  if ! bash "$ROOT/scripts/install-power-reconciler.sh" --yes \
      > "$temporary/install/stdout" 2> "$temporary/install/stderr"; then
    cat "$temporary/install/stderr" >&2
    fail 'operator handoff did not retain the pinned root and engine'
  fi
  cmp "$SUBYARD_POWER_ENGINE_SOURCE.before" "$SUBYARD_POWER_RECONCILER_PATH" \
    || fail 'operator handoff installed replacement engine bytes'
  mv "$SUBYARD_POWER_ENGINE_SOURCE.before" "$SUBYARD_POWER_ENGINE_SOURCE"
  export SUBYARD_USER=root
  cp "$SUBYARD_POWER_RECONCILER_PATH" "$temporary/install/before-engine"
  cp "$SUBYARD_POWER_UNIT_PATH" "$temporary/install/before-unit"
  export TEST_READER_BOUNDARY_FAIL=1
  : > "$TEST_SYSTEMCTL_LOG"
  if bash "$ROOT/scripts/install-power-reconciler.sh" --yes > "$temporary/install/stdout" 2> "$temporary/install/stderr"; then
    fail 'install admitted an uncommitted publication reader boundary'
  fi
  cmp "$temporary/install/before-engine" "$SUBYARD_POWER_RECONCILER_PATH" || fail 'boundary refusal changed engine'
  cmp "$temporary/install/before-unit" "$SUBYARD_POWER_UNIT_PATH" || fail 'boundary refusal changed unit'
  [ ! -s "$TEST_SYSTEMCTL_LOG" ] || fail 'boundary refusal changed service state'
  export TEST_READER_BOUNDARY_FAIL=0

  # A real group switch must not dereference the original process's proc FD.
  original_gid="$(/usr/bin/id -g)"
  alternate_gid=''
  for group_gid in $(/usr/bin/id -G); do
    [ "$group_gid" = "$original_gid" ] || { alternate_gid="$group_gid"; break; }
  done
  if [ -n "$alternate_gid" ] && command -v sg >/dev/null; then
    export TEST_READER_GROUP
    TEST_READER_GROUP="$(getent group "$alternate_gid" | cut -d: -f1)"
    [ -n "$TEST_READER_GROUP" ] || fail 'alternate reader group is unavailable'
    export TEST_READER_GID="$alternate_gid" TEST_READER_MARKER="$temporary/install/reader-marker"
    cat > "$fake_bin/runuser" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
[ "$1" = -u ] && [ "$3" = -- ]
shift 3
printf -v command '%q ' env "TEST_PARENT_PID=$PPID" "$@"
exec sg "$TEST_READER_GROUP" -c "exec $command"
EOF
    chmod 0755 "$fake_bin/runuser"
    export SUBYARD_USER
    SUBYARD_USER="$(/usr/bin/id -un)"
    [ "$SUBYARD_USER" != root ] || SUBYARD_USER='fixture-operator'
    if ! bash "$ROOT/scripts/install-power-reconciler.sh" --yes > "$temporary/install/stdout" 2> "$temporary/install/stderr"; then
      cat "$temporary/install/stderr" >&2
      fail 'publication reader lost its pinned engine or source after a primary-group change'
    fi
    [ "$(cat "$TEST_READER_MARKER")" = cross-group-self-fd ] || fail 'native group switch was not exercised'
    unset SUBYARD_USER
    printf 'ok: publication reader retains engine and source across a native primary-group change\n'
  else
    printf 'native alternate-primary-group probe unavailable; physical runuser prerequisite remains required\n'
  fi

  export TEST_NETWORK_LOCK_FAIL=1
  : > "$TEST_SYSTEMCTL_LOG"
  if bash "$ROOT/scripts/install-power-reconciler.sh" --yes \
      > "$temporary/install/stdout" 2> "$temporary/install/stderr"; then
    fail 'install ignored a network lock initialization failure'
  fi
  ! grep -q '^enable ' "$TEST_SYSTEMCTL_LOG" \
    || fail 'install enabled boot reconciliation after lock initialization failed'
)
printf 'ok: upgrades initialize the network lock before enabling boot reconciliation\n'

if ! systemd-analyze verify "$unit" 2>"$diagnostics"; then
  sed -n '1,160p' "$diagnostics" >&2
  fail "systemd $systemd_version rejected the production power reconciler unit"
fi
watch_unit="$temporary/subyard-guest-reset-watch.service"
sed 's|@SUBYARD_POWER_RECONCILER@|/bin/true|g' "$ROOT/config/systemd/subyard-guest-reset-watch.service.in" > "$watch_unit"
if ! systemd-analyze verify "$watch_unit" 2>"$diagnostics"; then
  sed -n '1,160p' "$diagnostics" >&2
  fail "systemd $systemd_version rejected the guest-reset watcher unit"
fi

if [ "$systemd_version" -ge 256 ]; then
  printf 'ok: systemd %s accepts the unit; CI systemd 255 owns the compatibility regression\n' \
    "$systemd_version"
else
  printf 'ok: systemd %s rejects synthetic oneshot and accepts the compatible power reconciler unit\n' \
    "$systemd_version"
fi
