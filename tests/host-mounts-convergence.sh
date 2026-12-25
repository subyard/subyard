#!/usr/bin/env bash
# Host mounts follow HOST_MOUNTS: a removed entry is detached, and an unreadable device map stops the stage.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=tests/helpers/test-lib.sh
. "$ROOT/tests/helpers/test-lib.sh"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/subyard-host-mounts.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

# shellcheck source=tests/helpers/test-context.sh
. "$ROOT/tests/helpers/test-context.sh"
setup_test_context "$TMP"
DEV_UID="$(id -u)"
export DEV_UID ASSUME_YES=1 SUBYARD_NO_AUDIT=1 PATH="$TMP/bin:$PATH"
export MOCK_INSTANCE="$TMP/instance.json" MOCK_LOG="$TMP/incus.log"
mkdir -p "$TMP/bin" "$HOST_BASE"

# The stage asks for root; host directories stay with the test user below its own root.
printf '#!/bin/sh\n[ "$*" = -u ] && { echo 0; exit; }\nexec /usr/bin/id "$@"\n' > "$TMP/bin/id"
cat > "$TMP/bin/install" <<'MOCK'
#!/usr/bin/env bash
mkdir -p "${@: -1}"
MOCK
cat > "$TMP/bin/incus" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
edit() { jq "$@" < "$MOCK_INSTANCE" > "$MOCK_INSTANCE.new"; mv "$MOCK_INSTANCE.new" "$MOCK_INSTANCE"; }
case "${1:-} ${2:-} ${3:-}" in
  'info  ' | 'info yard --project') ;;
  'query /1.0/instances/yard?project=subyard ')
    [ ! -e "$MOCK_INSTANCE.unreadable" ] || exit 1
    cat "$MOCK_INSTANCE" ;;
  'config device get') jq -er --arg name "$5" --arg key "$6" '.devices[$name] | .[$key] // ""' "$MOCK_INSTANCE" ;;
  'config device remove')
    printf '%s\n' "$*" >> "$MOCK_LOG"
    edit --arg name "$5" 'del(.devices[$name])' ;;
  'config device add')
    printf '%s\n' "$*" >> "$MOCK_LOG"
    jq -e --arg name "$5" '.devices | has($name) | not' "$MOCK_INSTANCE" >/dev/null \
      || { printf 'Error: The device already exists\n' >&2; exit 1; }
    edit --arg name "$5" --arg type "$6" '.devices[$name] = ({type: $type} +
      ([$ARGS.positional[] | capture("^(?<key>[^=]+)=(?<value>.*)$")] | from_entries))' --args "${@:9}" ;;
  *) printf 'unexpected incus call: %s\n' "$*" >&2; exit 90 ;;
esac
MOCK
chmod 0755 "$TMP/bin/"*
printf '{"devices":{"srv":{"type":"disk"}}}\n' > "$MOCK_INSTANCE"

mounts() { HOST_MOUNTS="$1" "$ROOT/scripts/05-mount-host-paths.sh" --yes >"$TMP/output" 2>&1; }
attached() { jq -r '.devices | keys | join(" ")' "$MOCK_INSTANCE"; }
both=$'host-one:/mnt/host/one:rw:0770\nhost-two:/mnt/host/two:ro:0755'

mounts "$both" || { cat "$TMP/output" >&2; fail 'the first run failed'; }
[ "$(attached)" = 'host-one host-two srv' ] || fail "wrong devices after the first run: $(attached)"
: > "$MOCK_LOG"
mounts "$both" || { cat "$TMP/output" >&2; fail 'a repeated run failed'; }
[ ! -s "$MOCK_LOG" ] || fail 'a converged run changed devices'

touch "$MOCK_INSTANCE.unreadable"
if mounts "${both%%$'\n'*}"; then fail 'an unreadable device map was taken for no devices'; fi
if mounts ''; then fail 'an unreadable device map was taken for nothing to detach'; fi
[ ! -s "$MOCK_LOG" ] || fail 'a failed device read changed devices'
rm "$MOCK_INSTANCE.unreadable"

mounts "${both%%$'\n'*}" || { cat "$TMP/output" >&2; fail 'removing one mount failed'; }
[ "$(attached)" = 'host-one srv' ] || fail "the removed mount is still attached: $(attached)"

printf 'ok: host mounts converge and a failed device read stops the stage\n'
