#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=tests/helpers/test-lib.sh
. "$ROOT/tests/helpers/test-lib.sh"
TEST_CACHE_ROOT="${P0_CAPACITY_TEST_ROOT:-$HOME/.cache}"
install -d -m 0700 "$TEST_CACHE_ROOT"
TMP="$(mktemp -d "$TEST_CACHE_ROOT/subyard-p0-capacity-test.XXXXXX")"
EXTERNAL_TEST_ROOT=''
cleanup() {
  [ -z "$EXTERNAL_TEST_ROOT" ] \
    || [ ! -e "$EXTERNAL_TEST_ROOT" ] \
    || find "$EXTERNAL_TEST_ROOT" -depth -delete
  rm -rf "$TMP"
}
trap cleanup EXIT

export HOME="$TMP/home"
install -d -m 0700 "$HOME"
install -d -m 0700 "$TMP/bin"
PATH="$TMP/bin:$PATH"
export PATH
export P0_FAKE_GO_LOG="$TMP/go.log"
export P0_FAKE_SUDO_LOG="$TMP/sudo.log"
printf '%s\n' \
  '#!/bin/bash' \
  'set -euo pipefail' \
  'case "$*" in' \
  '  "env GOCACHE") printf "%s/.cache/go-build\n" "$HOME" ;;' \
  '  "env GOMODCACHE") printf "%s/go/pkg/mod\n" "$HOME" ;;' \
  '  "clean -cache")' \
  '    printf "%s\n" "$*" >> "$P0_FAKE_GO_LOG"' \
  '    [ ! -e "$GOCACHE" ] || find "$GOCACHE" -depth -delete' \
  '    ;;' \
  '  "clean -modcache")' \
  '    printf "%s\n" "$*" >> "$P0_FAKE_GO_LOG"' \
  '    [ ! -e "$P0_CAPACITY_MODULE_CACHE" ] || find "$P0_CAPACITY_MODULE_CACHE" -depth -delete' \
  '    ;;' \
  '  *) exit 2 ;;' \
  'esac' > "$TMP/bin/go"
chmod 0700 "$TMP/bin/go"
cat > "$TMP/bin/sudo" <<'SCRIPT'
#!/bin/bash
set -euo pipefail
if [ -n "${P0_SUDO_SECRET_CANARY:-}" ]; then
  for argument in "$@"; do
    [[ "$argument" != *"$P0_SUDO_SECRET_CANARY"* ]] || {
      printf 'FAIL: secret canary appeared in sudo argv\n' >&2
      exit 98
    }
  done
fi
case "$*" in
  "-n --preserve-env="*" -- /usr/sbin/runuser -u dev -g incus-admin -- "*)
    preserve="${2#*=}"
    [ "$P0_REEXEC_HOME" = "$P0_FAKE_EXPECTED_HOME" ] \
      && [ "$P0_REEXEC_PATH" = "$P0_FAKE_EXPECTED_PATH" ] || exit 97
    printf 'activate-incus-group\n' >> "$P0_FAKE_SUDO_LOG"
    [ "${P0_FAKE_GROUP_DENIED:-0}" = 0 ] || exit 1
    if [[ "${@: -3:1}" = */tests/real-host/p0-cleanup-recovery.sh ]]; then
      [ "$preserve" = P0_REEXEC_HOME,P0_REEXEC_PATH,SUBYARD_E2E_VM,P0_REAL_INCUS_CONTAINER_IMAGE,P0_REAL_INCUS_CONTAINER_CACHE_ALIAS,P0_REAL_INCUS_COMMAND_TIMEOUT,P0_E2E_INCUS_APPARMOR_DROPIN ] || exit 96
      [ "${@: -2:1}" = sink-lifecycle ] && [ "${@: -1}" = 142 ] || exit 95
      # The common wrapper is exercised below by the real capacity re-exec.
      # Stop this caller before its physical Incus/systemd fixture starts.
      exit 0
    fi
    [ "$preserve" = P0_REEXEC_HOME,P0_REEXEC_PATH,SUBYARD_E2E_VM,P0_E2E_INCUS_QUERY_TIMEOUT,P0_SOURCE_RECOVERY_QUERY_TIMEOUT_SECONDS,P0_SOURCE_RECOVERY_TIMEOUT_SECONDS,P0_SOURCE_RECOVERY_KILL_AFTER_SECONDS,P0_REAL_INCUS_COMMAND_TIMEOUT,P0_REAL_INCUS_OBSERVE_TIMEOUT,P0_REAL_INCUS_CLEANUP_WAIT_SECONDS,P0_REAL_INCUS_CLEANUP_POLL_SECONDS,P0_REAL_INCUS_DELETE_RETRY_SECONDS ] || exit 96
    shift 9
    [ "$1" = bash ] || exit 2
    preserved=()
    IFS=, read -r -a names <<< "$preserve"
    for name in "${names[@]}"; do
      [ ! -v "$name" ] || preserved+=("$name=${!name}")
    done
    # Keep only fixture controls in addition to the production allowlist.
    while IFS= read -r name; do
      [[ "$name" = P0_FAKE_* ]] || continue
      preserved+=("$name=${!name}")
    done < <(compgen -e)
    # Simulate sudo secure_path and runuser resetting HOME. The shared wrapper
    # must restore the caller's values without putting them in command arguments.
    exec env -i HOME=/root PATH=/usr/bin:/bin "${preserved[@]}" \
      P0_FAKE_ACTIVE_GROUP=incus-admin P0_FAKE_REEXECUTED=1 "$@" ;;
  "-n systemctl restart incus.service")
    printf '%s\n' "$*" >> "$P0_FAKE_SUDO_LOG" ;;
  "-n systemctl disable --now "*|"-n systemctl stop "*)
    shift; exec "$@" ;;
  *) exit 2 ;;
esac
SCRIPT
chmod 0700 "$TMP/bin/sudo"
printf '%s\n' \
  '#!/bin/bash' \
  'set -euo pipefail' \
  '[ "${1:-}" = --foreground ] || exit 2' \
  'shift' \
  'if [ "${P0_FAKE_TIMEOUT_FAIL_ONCE:-0}" = 1 ] && [ ! -e "$P0_FAKE_TIMEOUT_FAIL_MARKER" ]; then' \
  '  : > "$P0_FAKE_TIMEOUT_FAIL_MARKER"' \
  '  exit 124' \
  'fi' \
  'shift' \
  'exec "$@"' \
  > "$TMP/bin/timeout"
chmod 0700 "$TMP/bin/timeout"
printf '%s\n' \
  '#!/usr/bin/env bash' \
  '# Keep this host-free unit isolated from any retained real-host Incus daemon.' \
  'exit 1' > "$TMP/bin/incus"
chmod 0700 "$TMP/bin/incus"
cat > "$TMP/bin/systemctl" <<'SCRIPT'
#!/usr/bin/env bash
set -euo pipefail
arguments="$*"
if [ "${1:-}" = show ] && [ "${4:-}" = LoadState ] \
  && [ "$2" != "${P0_FAKE_SINK_SERVICE:-subyard-test-vms-host-sink.service}" ]; then
  printf 'not-found\n'
  exit
fi
arguments="${arguments//subyard-p0-122-test-vms-host-sink/subyard-test-vms-host-sink}"
case "$arguments" in
  'show subyard-test-vms-host-sink.service -p LoadState --value')
    printf '%s\n' "${P0_FAKE_SINK_STATE:-not-found}" ;;
  'show subyard-test-vms-host-sink.service -p Environment --value')
    printf '%s\n' "${P0_FAKE_SINK_ENV:-SUBYARD_HOME=$P0_FAKE_SINK_HOME SUBYARD_OPERATOR_GID=1000}" ;;
  'show subyard-test-vms-host-sink.service -p ExecStart --value')
    printf '{ path=%s ; argv[]=%s _test-vms-host-sink sync ; ignore_errors=no ; start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }\n' \
      "$P0_FAKE_SINK_EXEC" "$P0_FAKE_SINK_EXEC" ;;
  'show subyard-test-vms-host-sink.service -p EnvironmentFiles --value'|\
  'show subyard-test-vms-host-sink.service -p ExecStartPre --value'|\
  'show subyard-test-vms-host-sink.service -p ExecStartPost --value'|\
  'show subyard-test-vms-host-sink.service -p ExecStop --value'|\
  'show subyard-test-vms-host-sink.service -p ExecStopPost --value'|\
  'show subyard-test-vms-host-sink.service -p DropInPaths --value'|\
  'show subyard-test-vms-host-sink.timer -p DropInPaths --value')
    printf '%s\n' "${P0_FAKE_SINK_OVERRIDE:-}" ;;
  'show subyard-test-vms-host-sink.timer -p Unit --value')
    printf '%s\n' "${P0_FAKE_SINK_SERVICE:-subyard-test-vms-host-sink.service}" ;;
  'disable --now subyard-test-vms-host-sink.timer'|'stop subyard-test-vms-host-sink.service')
    [ -d "$P0_FAKE_SINK_FIXTURE" ] || exit 2
    printf '%s\n' "$*" >> "$P0_FAKE_SINK_LOG" ;;
  *) exit 2 ;;
esac
SCRIPT
chmod 0700 "$TMP/bin/systemctl"

# shellcheck source=dev/e2e/lib-p0-capacity.sh
. "$ROOT/dev/e2e/lib-p0-capacity.sh"

p0_capacity_init 123
p0_capacity_preflight >/dev/null
[ "$GOCACHE" = "$HOME/.cache/subyard-p0-123/go-build" ] \
  || fail "P0 build cache is not allocation-scoped"
[ "$GOMODCACHE" = "$(env -u GOMODCACHE go env GOMODCACHE)" ] \
  || fail "P0 module cache is not the reusable Go cache"
[ "$(cat "$GOCACHE/.subyard-p0-marker")" = subyard-p0-123 ] \
  || fail "P0 build cache is not marker-owned"

# Tiny observed space is diagnostic; only the broker decides VM disk admission.
(
  df() { printf 'Available\n1\n'; }
  p0_capacity_preflight >/dev/null
) || fail "P0 applied its own disk admission threshold"

install -d -m 0755 "$P0_CAPACITY_MODULE_CACHE/cache/download"
install -d -m 0755 "$P0_CAPACITY_DEFAULT_BUILD_CACHE"
printf 'cached build\n' > "$P0_CAPACITY_DEFAULT_BUILD_CACHE/fixture"
if SUBYARD_E2E_VM=0 p0_capacity_reclaim_default_go_build_cache >/dev/null 2>&1; then
  fail 'default cache reclaim accepted a non-VM caller'
fi
SUBYARD_E2E_VM=1 p0_capacity_reclaim_default_go_build_cache
[ ! -e "$P0_CAPACITY_DEFAULT_BUILD_CACHE" ] || fail 'default Go build cache was retained'
grep -Fxq 'clean -cache' "$P0_FAKE_GO_LOG" || fail 'default cache reclaim skipped native Go cleanup'
if (P0_CAPACITY_DEFAULT_BUILD_CACHE="$TMP/foreign" SUBYARD_E2E_VM=1 p0_capacity_reclaim_default_go_build_cache) >/dev/null 2>&1; then
  fail 'default cache reclaim accepted a foreign location'
fi
install -d -m 0700 "$TMP/foreign"
ln -s "$TMP/foreign" "$P0_CAPACITY_DEFAULT_BUILD_CACHE"
if (SUBYARD_E2E_VM=1 p0_capacity_reclaim_default_go_build_cache) >/dev/null 2>&1; then
  fail 'default cache reclaim accepted a symbolic link'
fi
rm -- "$P0_CAPACITY_DEFAULT_BUILD_CACHE"
printf 'module\n' > "$P0_CAPACITY_MODULE_CACHE/cache/download/fixture"
: > "$P0_FAKE_GO_LOG"
: > "$P0_FAKE_SUDO_LOG"
SUBYARD_E2E_VM=1 p0_capacity_reclaim_go_module_cache >/dev/null
[ ! -e "$P0_CAPACITY_MODULE_CACHE" ] \
  || fail "P0 dependency reclaim left the reusable module cache behind"
grep -Fxq 'clean -modcache' "$P0_FAKE_GO_LOG" \
  || fail "P0 dependency reclaim did not use the Go module-cache cleanup"

export P0_FAKE_TIMEOUT_FAIL_ONCE=1
export P0_FAKE_TIMEOUT_FAIL_MARKER="$TMP/timeout-failed-once"
p0_capacity_init 135
if ! SUBYARD_E2E_VM=2 \
  p0_capacity_preflight >/dev/null; then
  fail "P0 Incus cold-start query did not recover after one timeout"
fi
grep -Fxq -- '-n systemctl restart incus.service' "$P0_FAKE_SUDO_LOG" \
  || fail "P0 Incus cold-start retry did not restart the stuck daemon"
unset P0_FAKE_TIMEOUT_FAIL_ONCE P0_FAKE_TIMEOUT_FAIL_MARKER
p0_capacity_remove_build_cache
p0_capacity_init 123
p0_capacity_reset_build_cache

subtree="$P0_CAPACITY_STATE_ROOT/fixture"
p0_capacity_prepare_subtree "$subtree"
printf 'payload\n' > "$subtree/data"
p0_capacity_remove_subtree "$subtree"
[ ! -e "$subtree" ] || fail "marker-owned subtree survived cleanup"

readonly_subtree="$P0_CAPACITY_STATE_ROOT/readonly-fixture"
p0_capacity_prepare_subtree "$readonly_subtree"
install -d -m 0755 "$readonly_subtree/modules"
printf 'readonly\n' > "$readonly_subtree/modules/data"
chmod 0444 "$readonly_subtree/modules/data"
chmod 0555 "$readonly_subtree/modules"
p0_capacity_remove_subtree "$readonly_subtree"
[ ! -e "$readonly_subtree" ] || fail "read-only Go-style cache survived cleanup"

p0_capacity_remove_build_cache
[ ! -e "$P0_CAPACITY_STATE_ROOT" ] || fail "empty marker-owned root survived cleanup"

stale_root="$HOME/.cache/subyard-p0-122"
install -d -m 0700 "$stale_root/cache"
printf '%s\n' subyard-p0-122 > "$stale_root/.subyard-p0-marker"
chmod 0555 "$stale_root/cache"
p0_capacity_recover_stale_roots >/dev/null
[ ! -e "$stale_root" ] || fail "marker-owned stale allocation cache survived recovery"

export P0_FAKE_SINK_STATE=loaded
export P0_FAKE_SINK_SERVICE=subyard-p0-122-test-vms-host-sink.service
export P0_FAKE_SINK_EXEC=/usr/local/libexec/subyard/subyard-p0-122-test-vms-host-sink
export P0_FAKE_SINK_LOG="$TMP/sink.log"
export P0_FAKE_SINK_FIXTURE="$HOME/.cache/subyard-p0-122"
for sink_case in matching config-matching foreign legacy-matching legacy-foreign unsafe-command unsafe-override unsafe-quoted-home; do
  install -d -m 0700 "$P0_FAKE_SINK_FIXTURE/owner/subyard"
  printf 'subyard-p0-122\n' > "$P0_FAKE_SINK_FIXTURE/.subyard-p0-marker"
  export P0_FAKE_SINK_SERVICE=subyard-p0-122-test-vms-host-sink.service
  export P0_FAKE_SINK_HOME="$P0_FAKE_SINK_FIXTURE/owner/subyard"
  export P0_FAKE_SINK_EXEC=/usr/local/libexec/subyard/subyard-p0-122-test-vms-host-sink
  export P0_FAKE_SINK_OVERRIDE=''
  export P0_FAKE_SINK_ENV=''
  : > "$P0_FAKE_SINK_LOG"
  case "$sink_case" in
    foreign) P0_FAKE_SINK_HOME="$TMP/foreign" ;;
    config-matching)
      P0_FAKE_SINK_ENV="SUBYARD_HOME=$P0_FAKE_SINK_HOME SUBYARD_CONFIG_HOME=$P0_FAKE_SINK_FIXTURE/owner/config SUBYARD_OPERATOR_GID=1000" ;;
    legacy-matching|legacy-foreign)
      P0_FAKE_SINK_SERVICE=subyard-test-vms-host-sink.service
      P0_FAKE_SINK_EXEC=/usr/local/libexec/subyard/test-vms-host-sink
      [ "$sink_case" != legacy-foreign ] || P0_FAKE_SINK_HOME="$TMP/foreign"
      ;;
    unsafe-command) P0_FAKE_SINK_EXEC=/foreign/sink ;;
    unsafe-override) P0_FAKE_SINK_OVERRIDE=/foreign/override.conf ;;
    unsafe-quoted-home)
      P0_FAKE_SINK_ENV="SUBYARD_HOME=/foreign \"NOTE= SUBYARD_HOME=$P0_FAKE_SINK_HOME \"" ;;
  esac
  if [[ "$sink_case" = unsafe-* ]]; then
    if p0_capacity_recover_stale_roots >/dev/null 2>&1; then
      fail "$sink_case was accepted before fixture removal"
    fi
    [ -d "$P0_FAKE_SINK_FIXTURE" ] && [ ! -s "$P0_FAKE_SINK_LOG" ] \
      || fail "$sink_case changed the sink or deleted the fixture"
    find "$P0_FAKE_SINK_FIXTURE" -depth -delete
    continue
  fi
  p0_capacity_recover_stale_roots >/dev/null
  [ ! -e "$P0_FAKE_SINK_FIXTURE" ] || fail "$sink_case fixture survived cleanup"
  if [[ "$sink_case" = *matching ]]; then
    [ "$(cat "$P0_FAKE_SINK_LOG")" = "$(printf 'disable --now %s.timer\nstop %s\n' "${P0_FAKE_SINK_SERVICE%.service}" "$P0_FAKE_SINK_SERVICE")" ] \
      || fail 'matching sink was not retired in order before fixture removal'
  else
    [ ! -s "$P0_FAKE_SINK_LOG" ] || fail 'foreign sink was changed'
  fi
done
unset P0_FAKE_SINK_STATE

# Interrupt the actual filesystem primitive, then resume through a fresh shell.
# No timing window or timer tick is needed to reach any finalization boundary.
export P0_CAPACITY_LIBRARY="$ROOT/dev/e2e/lib-p0-capacity.sh"
cat > "$TMP/interrupted-cleanup.sh" <<'SCRIPT'
set -euo pipefail
. "$P0_CAPACITY_LIBRARY"
p0_capacity_init 123
find() {
  command find "$@"
  case "${P0_CLEANUP_CUT:-}:$*" in
    "contents:$P0_CLEANUP_TREE -xdev -depth -mindepth 1 "*|\
    "marker:$P0_CLEANUP_TREE/.subyard-p0-marker -maxdepth 0 -delete"|\
    "receipt:$P0_CLEANUP_TREE.subyard-p0-cleanup -maxdepth 0 -delete") kill -KILL "$BASHPID" ;;
  esac
}
mktemp() {
  command mktemp "$@"
  [ "${P0_CLEANUP_CUT:-}" != temporary ] || kill -KILL "$BASHPID"
}
mv() {
  command mv "$@"
  [ "${P0_CLEANUP_CUT:-}" != publish ] || kill -KILL "$BASHPID"
}
rmdir() {
  command rmdir "$@"
  [ "${P0_CLEANUP_CUT:-}" != root ] || kill -KILL "$BASHPID"
}
case "$P0_CLEANUP_KIND" in
  subtree) p0_capacity_remove_subtree "$P0_CLEANUP_TREE" ;;
  root) p0_capacity_remove_root_if_empty ;;
esac
SCRIPT
interrupt_cleanup() {
  local rc=0
  bash "$TMP/interrupted-cleanup.sh" > "$TMP/interrupted-output" 2>&1 || rc=$?
  [ "$rc" = 137 ] || fail "$P0_CLEANUP_KIND/$P0_CLEANUP_CUT did not interrupt ($rc)"
  unset P0_CLEANUP_CUT
}
for cleanup_cut in contents temporary publish marker root receipt; do
  p0_capacity_prepare_root
  export P0_CLEANUP_KIND=subtree P0_CLEANUP_CUT="$cleanup_cut"
  export P0_CLEANUP_TREE="$P0_CAPACITY_STATE_ROOT/interrupted"
  p0_capacity_prepare_subtree "$P0_CLEANUP_TREE"
  install -d -m 0700 "$P0_CLEANUP_TREE/nested"
  printf 'payload\n' > "$P0_CLEANUP_TREE/nested/data"
  interrupt_cleanup
  case "$cleanup_cut" in
    contents|temporary|publish) [ -f "$P0_CLEANUP_TREE/.subyard-p0-marker" ] || fail 'cleanup removed its marker with contents' ;;
    marker) [ -d "$P0_CLEANUP_TREE" ] && [ ! -e "$P0_CLEANUP_TREE/.subyard-p0-marker" ] || fail 'marker cut missed the empty root' ;;
  esac
  bash "$TMP/interrupted-cleanup.sh" || fail "$cleanup_cut fresh-process resume failed"
  bash "$TMP/interrupted-cleanup.sh" || fail "$cleanup_cut repeat cleanup failed"
  [ ! -e "$P0_CLEANUP_TREE" ] && [ ! -e "$P0_CLEANUP_TREE.subyard-p0-cleanup" ] \
    || fail "$cleanup_cut left cleanup state"
  p0_capacity_remove_root_if_empty
done

# Preparation must finish retained finalization before publishing a new marker/inode.
for prepare_entrypoint in root reset-cache use-cache stale-recovery; do
  p0_capacity_prepare_root
  export P0_CLEANUP_KIND=root P0_CLEANUP_CUT=root P0_CLEANUP_TREE="$P0_CAPACITY_STATE_ROOT"
  interrupt_cleanup
  P0_PREPARE_ENTRYPOINT="$prepare_entrypoint" bash -c '
    set -euo pipefail
    . "$P0_CAPACITY_LIBRARY"
    p0_capacity_init 123
    case "$P0_PREPARE_ENTRYPOINT" in
      root) p0_capacity_prepare_root ;;
      reset-cache) p0_capacity_reset_build_cache ;;
      use-cache) p0_capacity_use_build_cache ;;
      stale-recovery) p0_capacity_init 124; p0_capacity_recover_stale_roots ;;
    esac
    [ ! -e "$P0_CLEANUP_TREE.subyard-p0-cleanup" ]
  ' || fail "$prepare_entrypoint ignored orphan finalization"
  p0_capacity_remove_build_cache
  p0_capacity_remove_root_if_empty
done

for unsafe_finalization in contents replaced symlink receipt-symlink receipt-mode receipt-marker receipt-path marker; do
  p0_capacity_prepare_root
  export P0_CLEANUP_KIND=root P0_CLEANUP_CUT=marker P0_CLEANUP_TREE="$P0_CAPACITY_STATE_ROOT"
  interrupt_cleanup
  receipt="$P0_CLEANUP_TREE.subyard-p0-cleanup"
  case "$unsafe_finalization" in
    contents) printf 'foreign\n' > "$P0_CLEANUP_TREE/foreign" ;;
    replaced) mv "$P0_CLEANUP_TREE" "$TMP/original-root"; mkdir "$P0_CLEANUP_TREE" ;;
    symlink) rmdir "$P0_CLEANUP_TREE"; ln -s "$TMP" "$P0_CLEANUP_TREE" ;;
    receipt-symlink) mv "$receipt" "$TMP/original-receipt"; ln -s "$TMP/original-receipt" "$receipt" ;;
    receipt-mode) chmod 0644 "$receipt" ;;
    receipt-marker) sed -i '1s/.*/foreign/' "$receipt" ;;
    receipt-path) sed -i '2s|.*|/foreign|' "$receipt" ;;
    marker) printf 'foreign\n' > "$P0_CLEANUP_TREE/.subyard-p0-marker" ;;
  esac
  if bash "$TMP/interrupted-cleanup.sh" > "$TMP/refusal" 2>&1; then
    fail "unsafe $unsafe_finalization finalization was accepted"
  fi
  [ -e "$P0_CLEANUP_TREE" ] && [ -e "$receipt" ] || fail 'unsafe finalization changed protected state'
  if [ -L "$P0_CLEANUP_TREE" ]; then unlink "$P0_CLEANUP_TREE"; else find "$P0_CLEANUP_TREE" -depth -delete; fi
  if [ -L "$receipt" ]; then unlink "$receipt"; else find "$receipt" -delete; fi
  [ ! -e "$TMP/original-root" ] || rmdir "$TMP/original-root"
  [ ! -e "$TMP/original-receipt" ] || find "$TMP/original-receipt" -delete
done

install -d -m 0700 "$P0_CAPACITY_STATE_ROOT"
printf 'foreign\n' > "$P0_CAPACITY_STATE_ROOT/data"
if (p0_capacity_prepare_root) >/dev/null 2>&1; then
  fail "non-empty unmarked P0 state was accepted"
fi
find "$P0_CAPACITY_STATE_ROOT" -depth -delete

if (p0_capacity_require_persistent_path /dev/shm fixture-tmpfs) >/dev/null 2>&1; then
  fail "tmpfs product state was accepted"
fi

export P0_FAKE_INCUS_STATE="$TMP/incus-state"
cat > "$TMP/bin/id" <<'EOF'
#!/bin/bash
case "$*" in
  -un) printf 'dev\n' ;;
  -nG) printf 'dev %s\n' "${P0_FAKE_ACTIVE_GROUP-incus-admin}" ;;
  *) exec /usr/bin/id "$@" ;;
esac
EOF
chmod 0700 "$TMP/bin/id"
export P0_FAKE_INCUS_LOG="$TMP/incus-log"
export P0_FAKE_INCUS_PROJECT="$TMP/incus-project"
export P0_FAKE_INCUS_MARKER=
export P0_FAKE_INCUS_PROJECT_NAME=subyard-e2e-yard
export P0_FAKE_INCUS_INSTANCE_NAME=yard-e2e-yard
export P0_FAKE_INCUS_VOLUME_NAME=yard-srv-e2e-yard
export P0_FAKE_INCUS_TEST_VMS_REVISION=1:fixture:test-yard
export P0_FAKE_INCUS_INSTANCES=yard-e2e-yard
export P0_FAKE_INCUS_VOLUMES=$'container,yard-e2e-yard\ncustom,yard-srv-e2e-yard'
printf '%s\n' \
  '#!/usr/bin/env bash' \
  'set -euo pipefail' \
  'source_path() { sed -n "s/^  source: //p" "$P0_FAKE_INCUS_STATE"; }' \
  'if [ "${P0_FAKE_REEXECUTED:-0}" = 1 ]; then' \
  '  [ "$HOME" = "$P0_FAKE_EXPECTED_HOME" ] && [ "$PATH" = "$P0_FAKE_EXPECTED_PATH" ] || exit 98' \
  '  [ "$SUBYARD_E2E_VM" = 1 ] && [ "$P0_E2E_INCUS_QUERY_TIMEOUT" = 31 ] || exit 98' \
  '  [ "$P0_SOURCE_RECOVERY_KILL_AFTER_SECONDS" = 7 ] && [ "$P0_REAL_INCUS_CLEANUP_WAIT_SECONDS" = 17 ] || exit 98' \
  '  [ ! -v P0_REAL_INCUS_CONTAINER_CACHE_ALIAS ] || exit 98' \
  '  [ ! -v GH_TOKEN ] && [ ! -v P0_SUDO_SECRET_CANARY ] || exit 98' \
  'fi' \
  'case "$*" in' \
  '  "storage show default --project default")' \
  '    [ -r "$P0_FAKE_INCUS_STATE" ] || exit 1' \
  '    cat "$P0_FAKE_INCUS_STATE"' \
  '    ;;' \
  '  "storage delete default --project default")' \
  '    printf "%s\\n" "$*" >> "$P0_FAKE_INCUS_LOG"' \
  '    find "$P0_FAKE_INCUS_STATE" -delete' \
  '    ;;' \
  '  "project list --format csv -c n")' \
  '    [ ! -e "$P0_FAKE_INCUS_PROJECT" ] || printf "%s\\n" "$P0_FAKE_INCUS_PROJECT_NAME"' \
  '    ;;' \
  '  "project show subyard-e2e-yard")' \
  '    [ "$P0_FAKE_INCUS_PROJECT_NAME" = subyard-e2e-yard ] && [ -e "$P0_FAKE_INCUS_PROJECT" ]' \
  '    ;;' \
  '  "project show subyard-test-yard")' \
  '    [ "$P0_FAKE_INCUS_PROJECT_NAME" = subyard-test-yard ] && [ -e "$P0_FAKE_INCUS_PROJECT" ]' \
  '    ;;' \
  '  "project get subyard-e2e-yard user.subyard-e2e.image-cache"|"project get subyard-test-yard user.subyard-e2e.image-cache")' \
  '    printf "%s\\n" "$P0_FAKE_INCUS_MARKER"' \
  '    ;;' \
  '  "project get subyard-e2e-yard user.p0-source"|"project get subyard-test-yard user.p0-source"|"project get subyard user.p0-source")' \
  '    printf "\\n"' \
  '    ;;' \
  '  "project get subyard-e2e-yard restricted"|"project get subyard-test-yard restricted") printf "true\\n" ;;' \
  '  "list --project subyard-e2e-yard --format csv -c n"|"list --project subyard-test-yard --format csv -c n")' \
  '    printf "%s\\n" "$P0_FAKE_INCUS_INSTANCES"' \
  '    ;;' \
  '  "storage volume list default --project subyard-e2e-yard --format csv -c t,n"|"storage volume list default --project subyard-test-yard --format csv -c t,n")' \
  '    printf "%s\\n" "$P0_FAKE_INCUS_VOLUMES"' \
  '    ;;' \
  '  "config show yard-e2e-yard --project subyard-e2e-yard") exit 0 ;;' \
  '  "config show yard-test-yard --project subyard-test-yard") exit 0 ;;' \
  '  "config get yard-test-yard user.subyard.managed --project subyard-test-yard") printf "true\\n" ;;' \
  '  "config get yard-test-yard user.subyard.name --project subyard-test-yard") printf "test-yard\\n" ;;' \
  '  "config get yard-test-yard user.subyard.initialized --project subyard-test-yard") printf "true\\n" ;;' \
  '  "config get yard-test-yard user.subyard.test_vms_revision --project subyard-test-yard")' \
  '    printf "%s\\n" "$P0_FAKE_INCUS_TEST_VMS_REVISION"' \
  '    ;;' \
  '  "delete yard-e2e-yard --project subyard-e2e-yard --force"|"delete yard-test-yard --project subyard-test-yard --force")' \
  '    printf "%s\\n" "$*" >> "$P0_FAKE_INCUS_LOG"' \
  '    ;;' \
  '  "storage volume show default yard-srv-e2e-yard --project subyard-e2e-yard") exit 0 ;;' \
  '  "storage volume show default yard-srv-test-yard --project subyard-test-yard") exit 0 ;;' \
  '  "storage volume delete default yard-srv-e2e-yard --project subyard-e2e-yard"|"storage volume delete default yard-srv-test-yard --project subyard-test-yard")' \
  '    printf "%s\\n" "$*" >> "$P0_FAKE_INCUS_LOG"' \
  '    ;;' \
  '  "project delete subyard-e2e-yard"|"project delete subyard-test-yard")' \
  '    printf "%s\\n" "$*" >> "$P0_FAKE_INCUS_LOG"' \
  '    source="$(source_path)"' \
  '    printf "config:\\n  source: %s\\nused_by:\\n- /1.0/profiles/default\\nstatus: Unavailable\\n" "$source" > "$P0_FAKE_INCUS_STATE"' \
  '    find "$P0_FAKE_INCUS_PROJECT" -delete' \
  '    ;;' \
  '  "profile device get default root pool --project default") printf "%s\\n" default ;;' \
  '  "profile device remove default root --project default")' \
  '    printf "%s\\n" "$*" >> "$P0_FAKE_INCUS_LOG"' \
  '    source="$(source_path)"' \
  '    printf "config:\\n  source: %s\\nused_by: []\\nstatus: Unavailable\\n" "$source" > "$P0_FAKE_INCUS_STATE"' \
  '    ;;' \
  '  *) exit 1 ;;' \
  'esac' > "$TMP/bin/incus"
chmod 0700 "$TMP/bin/incus"

# owned_root TOKEN: a marker-owned state root of an earlier run.
owned_root() {
  root="$HOME/.cache/subyard-p0-$1"
  install -d -m 0700 "$root"
  printf 'subyard-p0-%s\n' "$1" > "$root/.subyard-p0-marker"
}
idle_pool() { printf 'config:\n  source: %s\nstatus: Unavailable\nused_by: []\n' "$1" > "$P0_FAKE_INCUS_STATE"; }
active_pool() { # <status>: the pool of $root with the fixture project, instance and volume
  : > "$P0_FAKE_INCUS_PROJECT"
  printf '%s\n' \
    'config:' \
    "  source: $root/owner/subyard/incus/storage" \
    'used_by:' \
    "- /1.0/instances/$P0_FAKE_INCUS_INSTANCE_NAME?project=$P0_FAKE_INCUS_PROJECT_NAME" \
    '- /1.0/profiles/default' \
    "- /1.0/profiles/default?project=$P0_FAKE_INCUS_PROJECT_NAME" \
    "- /1.0/storage-pools/default/volumes/custom/$P0_FAKE_INCUS_VOLUME_NAME?project=$P0_FAKE_INCUS_PROJECT_NAME" \
    "status: $1" > "$P0_FAKE_INCUS_STATE"
}
preflight() { SUBYARD_E2E_VM=1 bash "$ROOT/dev/e2e/p0-guest.sh" capacity-preflight "$1" > "$TMP/preflight.log" 2>&1; }
recovers() { # <token> [exact Incus deletion...]: the stale pool goes, with its root and these resources
  local deletion token="$1"
  shift
  : > "$P0_FAKE_INCUS_LOG"
  preflight "$token" || { cat "$TMP/preflight.log" >&2; fail "preflight $token did not recover the stale pool"; }
  for deletion in 'storage delete default --project default' "$@"; do
    grep -Fxq "$deletion" "$P0_FAKE_INCUS_LOG" || fail "preflight $token skipped: $deletion"
  done
  [ ! -e "$P0_FAKE_INCUS_STATE" ] || fail "preflight $token kept the stale pool"
  find "$HOME/.cache/subyard-p0-$token" -depth -delete
}
retains() { # <token> <case>: refuse, and change neither the project nor the pool
  local before
  before="$(cat "$P0_FAKE_INCUS_STATE")"
  : > "$P0_FAKE_INCUS_LOG"
  ! preflight "$1" || fail "$2 was accepted"
  [ ! -s "$P0_FAKE_INCUS_LOG" ] && [ "$(cat "$P0_FAKE_INCUS_STATE")" = "$before" ] \
    || fail "$2 caused cleanup mutations"
  find "$P0_FAKE_INCUS_STATE" "$root" -depth -delete
  [ ! -e "$HOME/.cache/subyard-p0-$1" ] || find "$HOME/.cache/subyard-p0-$1" -depth -delete
}

# The fresh operator has no persisted membership; recovery gets a process-local group.
: > "$P0_FAKE_SUDO_LOG"
export P0_SUDO_SECRET_CANARY='synthetic-p0-credential-canary'
export GH_TOKEN="$P0_SUDO_SECRET_CANARY"
export P0_FAKE_EXPECTED_HOME="$HOME"
handoff_path="$PATH:$TMP/path with spaces"$'\nand equals=value'
export P0_FAKE_EXPECTED_PATH="$handoff_path"
idle_pool /var/tmp/subyard-nested-teardown.fixture/storage
P0_FAKE_ACTIVE_GROUP='' PATH="$handoff_path" P0_E2E_INCUS_QUERY_TIMEOUT=31 \
  P0_SOURCE_RECOVERY_KILL_AFTER_SECONDS=7 P0_REAL_INCUS_CLEANUP_WAIT_SECONDS=17 \
  P0_REAL_INCUS_CONTAINER_CACHE_ALIAS=unused-by-capacity \
  recovers 142
[ "$(cat "$P0_FAKE_SUDO_LOG")" = activate-incus-group ] \
  || fail 'fresh preflight did not activate Incus access exactly once'
: > "$P0_FAKE_SUDO_LOG"
P0_FAKE_ACTIVE_GROUP='' PATH="$handoff_path" SUBYARD_E2E_VM=1 \
  bash "$ROOT/tests/real-host/p0-cleanup-recovery.sh" sink-lifecycle 142
[ "$(cat "$P0_FAKE_SUDO_LOG")" = activate-incus-group ] \
  || fail 'sink lifecycle did not use the restricted group re-exec'
: > "$P0_FAKE_INCUS_LOG"
if P0_FAKE_ACTIVE_GROUP='' P0_FAKE_GROUP_DENIED=1 P0_FAKE_EXPECTED_PATH="$PATH" SUBYARD_E2E_VM=1 \
  bash "$ROOT/dev/e2e/p0-guest.sh" capacity-preflight 143 >/dev/null 2>&1; then
  fail 'preflight accepted denied Incus group activation'
fi
[ ! -s "$P0_FAKE_INCUS_LOG" ] || fail 'denied preflight mutated Incus state'

owned_root 121
idle_pool "$root/owner/subyard/incus/storage"
recovers 125
[ ! -e "$root" ] || fail 'recovered stale P0 root survived preflight'
owned_root 119
idle_pool "$root/peer/incus-home/incus/storage"
recovers 126
[ ! -e "$root" ] || fail 'recovered stale peer P0 root survived preflight'

# The current run's own pool is never stale, with or without its source.
owned_root 137
idle_pool "$root/owner/subyard/incus/storage"
retains 137 'current-token pool without a source'
owned_root 138
install -d -m 0700 "$root/owner/subyard/incus/storage"
active_pool Created
retains 138 'current-token pool with a source'

existing_source_root="/var/tmp/subyard-nested-teardown.existing-$$"
EXTERNAL_TEST_ROOT="$existing_source_root"
existing_source="$existing_source_root/storage"
install -d -m 0700 "$existing_source"
printf 'config:\n  source: %s\nstatus: Unavailable\nused_by: []\n' \
  "$existing_source" > "$P0_FAKE_INCUS_STATE"
: > "$P0_FAKE_INCUS_LOG"
SUBYARD_E2E_VM=1 \
  bash "$ROOT/dev/e2e/p0-guest.sh" capacity-preflight 129 >/dev/null
[ ! -s "$P0_FAKE_INCUS_LOG" ] || fail "pool with an existing source caused cleanup mutations"
[ -e "$P0_FAKE_INCUS_STATE" ] || fail "pool with an existing source was deleted"
find "$existing_source_root" -depth -delete
EXTERNAL_TEST_ROOT=''
find "$HOME/.cache/subyard-p0-129" -depth -delete

# Exact marker-owned residue converges, whether or not the pool source still exists.
own_instance='delete yard-e2e-yard --project subyard-e2e-yard --force'
export P0_FAKE_INCUS_MARKER=subyard-p0-120
owned_root 120
active_pool Unavailable
recovers 127 "$own_instance" 'profile device remove default root --project default'
[ ! -e "$root" ] || fail 'marker-owned active P0 root survived recovery'
owned_root 120
install -d -m 0700 "$root/owner/subyard/incus/storage"
active_pool Created
recovers 136 "$own_instance"
[ ! -e "$root" ] || fail 'marker-owned stale P0 source root survived recovery'

# Every foreign or unexpected owner keeps the project, instances and pool.
owned_root 120
active_pool Created
retains 128 'available pool without its source'
owned_root 120
printf 'foreign-marker\n' > "$root/.subyard-p0-marker"
active_pool Unavailable
retains 130 'pool with a wrong root marker'
owned_root 120
active_pool Unavailable
P0_FAKE_INCUS_MARKER=foreign-marker retains 131 'pool with a foreign project marker'
owned_root 120
active_pool Unavailable
P0_FAKE_INCUS_INSTANCES=$'yard-e2e-yard\nforeign-instance' retains 132 'pool with an unexpected instance'
owned_root 120
active_pool Unavailable
P0_FAKE_INCUS_VOLUMES="$P0_FAKE_INCUS_VOLUMES"$'\ncustom,foreign-volume' retains 133 'pool with an unexpected storage volume'
root="$HOME/.cache/subyard-p0-126" # no stale root here: preflight removes an unused one
idle_pool "$HOME/foreign/storage"
retains 126 'foreign unavailable pool'

# A migrated project without the run marker needs its exact yard registration and broker revision.
export P0_FAKE_INCUS_PROJECT_NAME=subyard-test-yard P0_FAKE_INCUS_INSTANCE_NAME=yard-test-yard
export P0_FAKE_INCUS_VOLUME_NAME=yard-srv-test-yard P0_FAKE_INCUS_INSTANCES=yard-test-yard
export P0_FAKE_INCUS_VOLUMES=$'container,yard-test-yard\ncustom,yard-srv-test-yard' P0_FAKE_INCUS_MARKER=
migrated_root() { # <registered token>
  owned_root 113
  install -d -m 0700 "$root/owner/subyard/incus/storage" "$root/owner/config/yards"
  printf '# subyard-p0-%s\nYARD_TEMPLATE=test-vms\n' "$1" > "$root/owner/config/yards/test-yard.env"
  active_pool Created
}
migrated_root 113
recovers 139 'delete yard-test-yard --project subyard-test-yard --force'
[ ! -e "$root" ] || fail 'markerless migrated P0 source root survived recovery'
migrated_root 999
retains 140 'markerless project with a foreign migration marker'
migrated_root 113
P0_FAKE_INCUS_TEST_VMS_REVISION=foreign-revision retains 141 'markerless project with a foreign broker revision'
[ -e "$P0_FAKE_INCUS_PROJECT" ] || fail 'a refused recovery deleted the project'
find "$P0_FAKE_INCUS_PROJECT" -delete

nested_bin="$TMP/nested-bin"
nested_probe="$TMP/nested-cache-probe"
install -d -m 0700 "$nested_bin"
printf '%s\n' \
  '#!/bin/bash' \
  'set -euo pipefail' \
  'case "$*" in' \
  '  info) ;;' \
  '  --version) printf "6.0.7\n" ;;' \
  '  "query /1.0") printf "{\"environment\":{\"server_version\":\"%s\"}}\n" "${P0_TEST_DAEMON_VERSION:-6.0.7}" ;;' \
  '  "storage show default --project default") ;;' \
  '  "network show incusbr0 --project default") ;;' \
  '  "admin waitready") ;;' \
  '  *) exit 2 ;;' \
  'esac' \
  > "$nested_bin/incus"
chmod 0700 "$nested_bin/incus"
printf '%s\n' \
  '#!/bin/bash' \
  'set -euo pipefail' \
  '[ "${1:-}" = -n ] && shift' \
  'case "${1:-}" in' \
  '  test|cat|install|find) exec "$@" ;;' \
  '  systemctl)' \
  '    case "${*:2}" in daemon-reload|"restart incus.service"|"is-active --quiet incus.service") exit 0 ;; esac' \
  '    exit 2' \
  '    ;;' \
  '  *) exit 2 ;;' \
  'esac' \
  > "$nested_bin/sudo"
chmod 0700 "$nested_bin/sudo"
printf '%s\n' \
  '#!/bin/bash' \
  'set -euo pipefail' \
  'case "$*" in' \
  '  "dev/e2e/p0-real-incus.sh --prepare-only")' \
  '    [ ! -e "$P0_E2E_INCUS_APPARMOR_DROPIN" ] || exit 2' \
  '    printf "ok\n" > "$P0_NESTED_CACHE_PROBE"' \
  '    exit 0 ;;' \
  '  dev/e2e/nested-teardown-data-boundary.sh) ;;' \
  '  *) exit 2 ;;' \
  'esac' \
  'expected="$HOME/.cache/subyard-p0-134/go-build"' \
  '[ "${GOCACHE:-}" = "$expected" ] || exit 3' \
  '[ "${GOMODCACHE:-}" = "$HOME/go/pkg/mod" ] || exit 4' \
  '[ "$(cat "$GOCACHE/.subyard-p0-marker" 2>/dev/null)" = subyard-p0-134 ] || exit 5' \
  'printf "ok\n" > "$P0_NESTED_CACHE_PROBE"' \
  > "$nested_bin/bash"
chmod 0700 "$nested_bin/bash"
# Both runs stop at the missing synthetic peer source. Only an admitted
# daemon may reach the preparation step that creates the build cache. The check reads the
# running daemon: the client package always reports 6.0.7.
resume_token=$$
[ ! -e "/tmp/subyard-p0-peer-$resume_token" ] || fail 'peer resume fixture path is in use'
install -d -m 0711 "$HOME/.cache/subyard-p0-$resume_token"
printf 'subyard-p0-%s\n' "$resume_token" > "$HOME/.cache/subyard-p0-$resume_token/.subyard-p0-marker"
resume_marker="$HOME/.cache/subyard-p0-$resume_token/go-build/.subyard-p0-marker"
for daemon in 6.0.6 6.21 7.0.0 bogus 6.0.7 6.0.12; do
  if PATH="$nested_bin:$PATH" SUBYARD_E2E_VM=2 P0_TEST_DAEMON_VERSION="$daemon" \
    P0_E2E_INCUS_APPARMOR_DROPIN="$TMP/peer-incus.service.d/compat.conf" \
    /bin/bash "$ROOT/dev/e2e/p0-guest.sh" peer-prepare-resume "$resume_token" >"$TMP/peer-resume.log" 2>&1; then
    fail 'peer resume unexpectedly reached a real source'
  fi
  if [[ "$daemon" != 6.0.* ]] || [ "$daemon" = 6.0.6 ]; then
    [ ! -e "$resume_marker" ] || fail "peer resume prepared the unsupported Incus daemon $daemon"
  else
    [ "$(cat "$resume_marker")" = "subyard-p0-$resume_token" ] \
      || { cat "$TMP/peer-resume.log" >&2; fail "peer resume did not admit the supported daemon $daemon"; }
    find "$HOME/.cache/subyard-p0-$resume_token/go-build" -depth -delete
  fi
done
if ! env -u GOCACHE -u GOMODCACHE \
  PATH="$nested_bin:$PATH" P0_NESTED_CACHE_PROBE="$nested_probe" SUBYARD_E2E_VM=2 \
  P0_E2E_INCUS_APPARMOR_DROPIN="$TMP/p0-incus.service.d/compat.conf" \
  /bin/bash "$ROOT/dev/e2e/p0-guest.sh" nested-teardown 134 >/dev/null; then
  fail "nested teardown did not use its allocation-scoped Go cache"
fi
[ "$(cat "$nested_probe" 2>/dev/null)" = ok ] \
  || fail "nested teardown cache probe did not run"
grep -Fqx 'Environment=INCUS_SECURITY_APPARMOR=false' \
  "$TMP/p0-incus.service.d/compat.conf" \
  || fail "nested teardown did not install its reversible Incus compatibility boundary"
if ! env -u GOCACHE -u GOMODCACHE \
  PATH="$nested_bin:$PATH" P0_NESTED_CACHE_PROBE="$nested_probe.apparmor" SUBYARD_E2E_VM=2 \
  P0_E2E_INCUS_APPARMOR_DROPIN="$TMP/p0-incus.service.d/compat.conf" \
  /bin/bash "$ROOT/dev/e2e/p0-guest.sh" fixture-platform-apparmor 135 >/dev/null; then
  fail 'AppArmor platform preparation did not restore the default Incus boundary'
fi
[ "$(cat "$nested_probe.apparmor" 2>/dev/null)" = ok ] \
  || fail 'AppArmor platform preparation did not reach the prepare-only fixture'
printf 'foreign fixture\n' > "$TMP/p0-incus.service.d/compat.conf"
for mode in nested-teardown fixture-platform-apparmor; do
  if PATH="$nested_bin:$PATH" P0_NESTED_CACHE_PROBE="$nested_probe.foreign" SUBYARD_E2E_VM=2 \
    P0_E2E_INCUS_APPARMOR_DROPIN="$TMP/p0-incus.service.d/compat.conf" \
    /bin/bash "$ROOT/dev/e2e/p0-guest.sh" "$mode" 136 >"$TMP/foreign-dropin.log" 2>&1; then
    fail "$mode accepted a foreign Incus drop-in"
  fi
  [ "$(cat "$TMP/p0-incus.service.d/compat.conf")" = 'foreign fixture' ] && [ ! -e "$nested_probe.foreign" ] \
    || fail "$mode changed a foreign Incus drop-in or continued"
done
find "$HOME/.cache/subyard-p0-134" -depth -delete

# Cleanup keeps state it does not own: each call leaves the kept path in place.
keeps() ( # <expected status> <kept path below HOME> <command...>
  export HOME="$TMP/ownership" SUBYARD_E2E_VM=1
  # shellcheck source=dev/e2e/lib-p0-capacity.sh
  . "$ROOT/dev/e2e/lib-p0-capacity.sh"
  p0_capacity_init 141
  P0_CAPACITY_MODULE_CACHE="$TMP/foreign-modules"
  rc=0
  "${@:3}" > "$TMP/ownership.out" 2>&1 || rc=$?
  [ "$rc" = "$1" ] && [ -e "$HOME/$2" ] \
    || { cat "$TMP/ownership.out" >&2; fail "cleanup of $2: status $rc, or it was removed"; }
)
owned_tree() { # <path below HOME> <marker>
  install -d -m 0700 "$TMP/ownership/$1"
  printf '%s\n' "$2" > "$TMP/ownership/$1/.subyard-p0-marker"
}
owned_tree .cache/subyard-p0-141 subyard-p0-141
owned_tree .cache/subyard-p0-141/evidence subyard-p0-141
keeps 0 .cache/subyard-p0-141/evidence p0_capacity_remove_root_if_empty
keeps 0 .cache/subyard-p0-141/evidence p0_capacity_recover_stale_roots
owned_tree outside subyard-p0-141
keeps 2 outside p0_capacity_remove_subtree "$TMP/ownership/outside"
install -d -m 0700 "$TMP/foreign-modules"
keeps 2 ../foreign-modules p0_capacity_reclaim_go_module_cache
(umask 077; printf 'subyard-p0-999\n%s\n1:1\n' "$TMP/ownership/gone" > "$TMP/ownership/gone.subyard-p0-cleanup")
keeps 2 gone.subyard-p0-cleanup p0_capacity_delete_tree "$TMP/ownership/gone"
owned_tree .cache/subyard-p0-142 subyard-p0-142
bash -c 'sleep 60; :' "$TMP/ownership/.cache/subyard-p0-142" &
active=$!
keeps 2 .cache/subyard-p0-142 p0_capacity_recover_stale_roots
pkill -P "$active" || true
wait "$active" || true
find "$TMP/ownership/.cache/subyard-p0-142" -depth -delete
owned_tree .cache/subyard-p0-foreign subyard-p0-foreign
keeps 2 .cache/subyard-p0-foreign p0_capacity_recover_stale_roots

# Cleanup between phases restores only the host network policy the run created.
network_bin="$TMP/network-bin"
install -d -m 0700 "$network_bin"
cat > "$network_bin/incus" <<'SCRIPT'
#!/bin/bash
set -euo pipefail
case "$*" in
  "project get default user.subyard."*)
    key="${4#user.subyard.}"
    cat "$P0_FAKE_NETWORK/$key" 2>/dev/null || true ;;
  "project unset default user.subyard."*)
    printf 'unset %s\n' "${4#user.subyard.}" >> "$P0_FAKE_NETWORK/log"
    rm -f "$P0_FAKE_NETWORK/${4#user.subyard.}" ;;
  "list --all-projects --format csv -c n") cat "$P0_FAKE_NETWORK/instances" 2>/dev/null || true ;;
  *) exit 2 ;;
esac
SCRIPT
cat > "$network_bin/sudo" <<'SCRIPT'
#!/bin/bash
set -euo pipefail
case "$*" in
  "-n nft list tables inet") [ ! -e "$P0_FAKE_NETWORK/egress" ] || printf 'table inet subyard_egress\n' ;;
  "-n nft delete table inet subyard_egress")
    printf 'delete egress\n' >> "$P0_FAKE_NETWORK/log"
    rm -f "$P0_FAKE_NETWORK/egress" ;;
  "-n rm -f /run/lock/subyard-network/egress.json") ;;
  *) exit 2 ;;
esac
SCRIPT
chmod 0700 "$network_bin/incus" "$network_bin/sudo"
network_case() { # <name> <baseline> <policy> <instances> <expected status> <expected log>
  local dir="$TMP/network-$1" rc=0
  install -d -m 0700 "$dir" "$dir/state"
  [ -z "$2" ] || printf '%s\n' "$2" > "$dir/state/network-baseline"
  [ -z "$3" ] || { printf '%s\n' "$3" > "$dir/network_policy"; printf 'pairs\n' > "$dir/network_pairs"; : > "$dir/egress"; }
  [ -z "$4" ] || printf '%s\n' "$4" > "$dir/instances"
  : > "$dir/log"
  ( PATH="$network_bin:$PATH" P0_FAKE_NETWORK="$dir"
    export PATH P0_FAKE_NETWORK
    # shellcheck source=dev/e2e/lib-p0-capacity.sh
    . "$ROOT/dev/e2e/lib-p0-capacity.sh"
    P0_CAPACITY_STATE_ROOT="$dir/state"
    p0_capacity_restore_network_baseline ) > "$dir/out" 2>&1 || rc=$?
  [ "$rc" = "$5" ] && [ "$(cat "$dir/log")" = "$6" ] \
    || fail "network baseline $1: status $rc, log $(cat "$dir/log"), output $(cat "$dir/out")"
}
unbound='{"isolation":true,"bindings":[]}'
network_case created new "$unbound" '' 0 $'unset network_policy\nunset network_pairs\ndelete egress'
network_case unrecorded '' "$unbound" '' 2 ''
network_case retained retained "$unbound" '' 2 ''
network_case instances new "$unbound" 'yard' 2 ''
network_case bound new '{"bindings":["yard"]}' '' 2 ''
network_case none '' '' '' 0 ''

printf 'ok: P0 capacity layout is persistent and marker-guarded\n'
