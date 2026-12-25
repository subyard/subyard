#!/usr/bin/env bash
# A failed VM SSH setup restores the previous transport. A step that fails, or a device map that
# cannot be read, must not end that restore before its later steps or its closing message.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=tests/helpers/test-lib.sh
. "$ROOT/tests/helpers/test-lib.sh"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/subyard-ssh-vm-restore.XXXXXX")"
trap 'rm -rf -- "$TMP"' EXIT
awk '/^  restore_previous_vm_transport\(\) \{/ { copy=1 } copy { print } copy && /^  \}$/ { exit }' \
  "$ROOT/scripts/07-ssh-access.sh" >"$TMP/restore.sh"
[ -s "$TMP/restore.sh" ] || fail 'the restore function was not found'
cat >"$TMP/install-ssh-relay.sh" <<'MOCK'
#!/bin/sh
[ "${RELAY:-ok}" = ok ]
MOCK
chmod 0755 "$TMP/install-ssh-relay.sh"

restore() ( # <device map as JSON, or empty for a failed read>
  : >"$TMP/calls"
  # shellcheck source=scripts/lib/ui.sh
  . "$ROOT/scripts/lib/ui.sh"
  # shellcheck source=scripts/lib/host.sh
  . "$ROOT/scripts/lib/host.sh"
  # shellcheck disable=SC2034 # Read by the function under test.
  {
    SCRIPT_DIR="$TMP" YARD_INSTANCE_NAME=yard INCUS_PROJECT=subyard PROJ=(--project subyard) SSH_PORT=2222
    previous_relay_target='' previous_proxy=1 previous_proxy_bind=host previous_proxy_nat=''
    previous_proxy_listen=tcp:127.0.0.1:2222 previous_proxy_connect=tcp:127.0.0.1:22
  }
  devices="$1"
  device_exists() { incus_has_device instance "$YARD_INSTANCE_NAME" "$INCUS_PROJECT" "$1"; }
  incus() {
    if [ "$1" = query ]; then [ -n "$devices" ] && printf '%s\n' "$devices"; return; fi
    printf 'incus %s\n' "$*" >>"$TMP/calls"
  }
  # shellcheck disable=SC1091
  . "$TMP/restore.sh"
  restore_previous_vm_transport || die 'the previous transport could not be restored'
  printf 'restored\n'
)
added() { grep -q '^incus config device add yard ssh proxy ' "$TMP/calls"; }

[ "$(restore '{"devices":{}}')" = restored ] && added || fail 'the previous proxy was not restored'
[ "$(restore '{"devices":{"ssh":{}}}')" = restored ] || fail 'an attached proxy failed the restore'
! added || fail 'an attached proxy was added again'
[ "$(restore '' 2>/dev/null)" = restored ] && added || fail 'an unreadable device map ended the restore'
export RELAY=broken
if restore '{"devices":{}}' >"$TMP/output" 2>&1; then fail 'a failed relay restore was reported as success'; fi
added || fail 'a failed relay restore skipped the proxy'
grep -Fq 'could not be restored' "$TMP/output" || fail 'a failed restore lost its closing message'
printf 'ok: a VM SSH transport restore runs every step\n'
