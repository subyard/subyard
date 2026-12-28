#!/usr/bin/env bash
# Removing the final declared extra reconciles stale devices and extras-owned capability keys.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=tests/helpers/test-lib.sh
. "$ROOT/tests/helpers/test-lib.sh"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/subyard-yard-extras-convergence.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

# shellcheck source=tests/helpers/test-context.sh
. "$ROOT/tests/helpers/test-context.sh"
setup_test_context "$TMP"
export HOME="$TMP/home"
export SUBYARD_NO_AUDIT=1
export SUBYARD_EXTRAS_MOUNTS=''
export SUBYARD_EXTRAS_CAPABILITIES=''
export SUBYARD_EXTRAS_DEVICES=''
export PATH="$TMP/bin:$PATH"
export MOCK_DEVICES="$TMP/devices"
export MOCK_CONFIG="$TMP/config-state"
export MOCK_LOG="$TMP/incus.log"
mkdir -p "$HOME" "$TMP/bin"
printf 'yx-last\n' > "$MOCK_DEVICES"
printf '%s\n' \
  'security.idmap.size=1000000' \
  'security.syscalls.intercept.mknod=true' \
  'security.syscalls.intercept.setxattr=true' > "$MOCK_CONFIG"

cat > "$TMP/bin/incus" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
case "${1:-} ${2:-} ${3:-}" in
  'info  ') exit 0 ;;
  'list yard --project') printf 'yard,RUNNING\n' ;;
  'query /1.0/instances/yard?project=subyard ')
    [ ! -e "$MOCK_DEVICES.unreadable" ] || exit 1
    jq -Rn --arg path "$(cat "$MOCK_DEVICES.fuse-path" 2>/dev/null)" '{devices: ([inputs | {key: ., value:
      (if . == "yx-dev-fuse" then {type: "unix-char", source: $path, path: $path} else {} end)}] | from_entries)}' < "$MOCK_DEVICES" ;;
  'config device remove')
    device="${5:-}"
    # Incus mounts /dev/fuse itself, so the first detach only takes the upper of two mounts.
    if grep -qx "$device" "$MOCK_DEVICES.mounted-twice" 2>/dev/null; then
      [ -e "$MOCK_DEVICES.stuck" ] || rm "$MOCK_DEVICES.mounted-twice"
      echo "Error: Failed to stop device \"$device\": device or resource busy" >&2; exit 1
    fi
    sed -i "/^${device}$/d" "$MOCK_DEVICES"
    printf 'remove-device %s\n' "$device" >> "$MOCK_LOG"
    ;;
  'config device add')
    printf '%s\n' "${5:-}" >> "$MOCK_DEVICES"; echo /dev/fuse > "$MOCK_DEVICES.fuse-path" ;;
  'config get yard')
    key="${4:-}"
    [ ! -e "$MOCK_CONFIG.unreadable" ] || exit 1
    sed -n "s/^${key}=//p" "$MOCK_CONFIG"
    ;;
  'config unset yard')
    key="${4:-}"
    sed -i "/^${key}=/d" "$MOCK_CONFIG"
    printf 'unset-config %s\n' "$key" >> "$MOCK_LOG"
    ;;
  *) printf 'unexpected incus call: %s\n' "$*" >&2; exit 90 ;;
esac
MOCK
chmod +x "$TMP/bin/incus"

if "$ROOT/scripts/09-yard-extras.sh" --check; then
  fail "stale final extra was reported as converged"
fi
# An unreadable setting is not "already unset".
touch "$MOCK_CONFIG.unreadable"
if "$ROOT/scripts/09-yard-extras.sh" --yes >"$TMP/output" 2>&1; then fail 'an unreadable capability was taken for unset'; fi
grep -Fq 'could not read yard setting security.idmap.size' "$TMP/output" || fail 'the failed setting read was not reported'
[ ! -s "$MOCK_LOG" ] || fail 'a failed setting read changed the yard'
rm "$MOCK_CONFIG.unreadable"
# An unreadable device map stops the stage; it never means that nothing is attached.
touch "$MOCK_DEVICES.unreadable"
if "$ROOT/scripts/09-yard-extras.sh" --yes >"$TMP/output" 2>&1; then
  fail 'an unreadable device map was taken for no devices'
fi
grep -Fq "could not read the yard's devices" "$TMP/output" || fail 'the failed device read was not reported'
[ "$(cat "$MOCK_DEVICES")" = yx-last ] || fail 'a failed device read changed the devices'
rm "$MOCK_DEVICES.unreadable"
"$ROOT/scripts/09-yard-extras.sh" --yes >"$TMP/output" 2>&1
[ ! -s "$MOCK_DEVICES" ] || fail "last stale yx-* device was not removed"
[ ! -s "$MOCK_CONFIG" ] || fail "stale extras-owned capability keys were not cleared"
grep -Fq 'remove-device yx-last' "$MOCK_LOG" || fail "device cleanup was not applied"
[ "$(grep -c '^unset-config ' "$MOCK_LOG")" -eq 3 ] || fail "not every extras-owned key was cleared"
"$ROOT/scripts/09-yard-extras.sh" --check || fail "reconciled empty extras state did not converge"

printf 'yx-dev-fuse\n' | tee "$MOCK_DEVICES" "$MOCK_DEVICES.mounted-twice" >/dev/null
"$ROOT/scripts/09-yard-extras.sh" --yes >"$TMP/output" 2>&1 || fail 'a device that Incus also mounts itself was not detached'
[ ! -s "$MOCK_DEVICES" ] || fail 'the twice mounted device stayed attached'
printf 'yx-dev-fuse\n' | tee "$MOCK_DEVICES" "$MOCK_DEVICES.mounted-twice" "$MOCK_DEVICES.stuck" >/dev/null
if "$ROOT/scripts/09-yard-extras.sh" --yes >"$TMP/output" 2>&1; then fail 'a device that stays busy was reported as detached'; fi
grep -Fq 'device or resource busy' "$TMP/output" || fail 'the failed detach lost the Incus error'
rm "$MOCK_DEVICES.mounted-twice" "$MOCK_DEVICES.stuck"

# Names are read line by line, and only /dev/fuse gets a second detach.
printf 'yx-old one\n' > "$MOCK_DEVICES"
"$ROOT/scripts/09-yard-extras.sh" --yes >"$TMP/output" 2>&1 || fail 'a device name with a space was not detached'
[ ! -s "$MOCK_DEVICES" ] || fail 'a device name with a space was split'
printf 'yx-last\n' | tee "$MOCK_DEVICES" "$MOCK_DEVICES.mounted-twice" >/dev/null
if "$ROOT/scripts/09-yard-extras.sh" --yes >"$TMP/output" 2>&1; then fail 'a failed detach of an ordinary device was retried'; fi
grep -Fq 'device or resource busy' "$TMP/output" || fail 'the failed detach of an ordinary device lost the Incus error'

# A drifted /dev/fuse device is replaced at the first attempt too.
if [ -e /dev/fuse ]; then
  printf 'yx-dev-fuse\n' | tee "$MOCK_DEVICES" "$MOCK_DEVICES.mounted-twice" >/dev/null
  echo /dev/old > "$MOCK_DEVICES.fuse-path"
  SUBYARD_EXTRAS_DEVICES=fuse "$ROOT/scripts/09-yard-extras.sh" --yes >"$TMP/output" 2>&1 \
    || { cat "$TMP/output" >&2; fail 'a drifted /dev/fuse device was not replaced'; }
  [ "$(cat "$MOCK_DEVICES")" = yx-dev-fuse ] && [ "$(cat "$MOCK_DEVICES.fuse-path")" = /dev/fuse ] \
    || fail 'the drifted /dev/fuse device was not re-attached'
fi

printf 'ok: yard extras reconciler removes the final extra\n'
