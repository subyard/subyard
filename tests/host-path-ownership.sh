#!/usr/bin/env bash
# Setup accepts the owner it has just set itself: a test yard created before 0.26.0 has only the
# template name in its config, and a reinstall moves its directories from UID 1000 to the preset's.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=tests/helpers/test-lib.sh
. "$ROOT/tests/helpers/test-lib.sh"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/subyard-host-path-ownership.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT
# shellcheck source=tests/helpers/test-context.sh
. "$ROOT/tests/helpers/test-context.sh"
setup_test_context "$TMP"
unset SUBYARD_USER
export HOME="$TMP/home" SUBYARD_NO_AUDIT=1 PATH="$TMP/bin:$PATH"
OWNERS="$TMP/owners" REAL_INSTALL="$(command -v install)" REAL_PYTHON="$(command -v python3)"
export OWNERS REAL_INSTALL REAL_PYTHON
mkdir -p "$TMP/bin" "$OWNERS"

# Only root can change an owner, so these stand-ins record it and report it back.
cat > "$TMP/bin/id" <<'MOCK'
#!/bin/sh
[ "$*" != -u ] || { echo 0; exit; }
exec /usr/bin/id "$@"
MOCK
cat > "$TMP/bin/install" <<'MOCK'
#!/usr/bin/env bash
arguments=() owner=
while [ "$#" -gt 0 ]; do
  case "$1" in -o) owner="$2"; shift 2 ;; -g) shift 2 ;; *) arguments+=("$1"); shift ;; esac
done
"$REAL_INSTALL" "${arguments[@]}"
[ -z "$owner" ] || printf '%s\n' "$owner" > "$OWNERS/${arguments[-1]##*/}"
MOCK
cat > "$TMP/bin/python3" <<'MOCK'
#!/usr/bin/env bash
exec "$REAL_PYTHON" -B -c '
import os, runpy, sys
real = os.lstat
def lstat(path, **options):
    value, record = real(path, **options), os.path.join(os.environ["OWNERS"], os.path.basename(path))
    if os.path.dirname(path) != os.environ["HOST_BASE"] or not os.path.exists(record):
        return value
    owner = int(open(record).read())
    return os.stat_result((*value[:4], owner, owner, *value[6:]))
os.lstat = lstat
sys.argv = sys.argv[1:]
runpy.run_path(sys.argv[0], run_name="__main__")
' "$@"
MOCK
# The instance has no devices yet.
printf '#!/bin/sh\ncase "$1" in query) echo %s ;; list) echo yard,RUNNING ;; esac\n' "'{\"devices\":{}}'" > "$TMP/bin/incus"
chmod +x "$TMP/bin/"*

# The first argument is the UID; the others are the mounted directories.
mounts() {
  local uid="$1" name
  shift
  HOST_MOUNTS="$(for name in "$@"; do printf '%s:/mnt/host/%s:rw:0700\n' "$name" "$name"; done)"
  export HOST_MOUNTS
  DEV_UID="$uid" "$ROOT/scripts/05-mount-host-paths.sh" --yes > "$TMP/output" 2>&1
}
recorded() { jq -r --arg name "$1" '.paths[] | select(.name == $name) | .identity.UID' "$SUBYARD_HOME"/ownership/host-paths/*.json; }
refused() {
  ! mounts "$@" || fail "$CASE was accepted"
  grep -Fq 'host namespace ownership could not be verified' "$TMP/output" || fail "$CASE: $(cat "$TMP/output")"
}

# shellcheck disable=SC2016 # the shipped default is matched as text
default="$(sed -n 's/^: "${DEV_UID:=\([0-9]*\)}"$/\1/p' "$ROOT/config/subyard.env")"
preset="$(sed -n 's/^DEV_UID=//p' "$ROOT/config/profiles/test-vms/yard.env")"
[ "$default" = 1000 ] && [ "$preset" = 1001 ] || fail "UIDs: default $default, preset $preset"
mounts "$default" host-memory host-secrets || fail "first install: $(cat "$TMP/output")"
[ "$(recorded host-memory)" = 1000 ] || fail 'the first owner was not recorded'
mounts "$preset" host-memory host-secrets || fail "reinstall with the preset: $(cat "$TMP/output")"
[ "$(recorded host-memory)" = 1001 ] && [ "$(recorded host-secrets)" = 1001 ] || fail 'the new owner was not recorded'

CASE='a changed owner of a directory that this setup did not set'
printf '1002\n' > "$OWNERS/host-secrets"
refused "$preset" host-memory
printf '1001\n' > "$OWNERS/host-secrets"
mounts "$preset" host-memory || fail "restored directory: $(cat "$TMP/output")"

CASE='another directory under a recorded name'
mv "$HOST_BASE/host-memory" "$TMP/replaced"
refused "$preset" host-memory host-secrets

printf 'ok: setup accepts only the directory owners it has just set\n'
