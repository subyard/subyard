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
export P0_FAKE_TIMEOUT_LOG="$TMP/timeout.log"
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
  'printf "%s\n" "$*" >> "$P0_FAKE_TIMEOUT_LOG"' \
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
grep -Fxq '120 incus storage show default --project default' "$P0_FAKE_TIMEOUT_LOG" \
  || fail "P0 Incus cold-start query is not bounded at 120 seconds"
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

: > "$P0_FAKE_TIMEOUT_LOG"
export P0_FAKE_TIMEOUT_FAIL_ONCE=1
export P0_FAKE_TIMEOUT_FAIL_MARKER="$TMP/timeout-failed-once"
p0_capacity_init 135
if ! SUBYARD_E2E_VM=2 \
  p0_capacity_preflight >/dev/null; then
  fail "P0 Incus cold-start query did not recover after one timeout"
fi
[ "$(grep -Fc '120 incus storage show default --project default' "$P0_FAKE_TIMEOUT_LOG")" = 2 ] \
  || fail "P0 Incus cold-start query did not make exactly one recovery retry"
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
for cleanup_kind in subtree root; do
  for cleanup_cut in contents temporary publish marker root receipt; do
    p0_capacity_prepare_root
    export P0_CLEANUP_KIND="$cleanup_kind" P0_CLEANUP_CUT="$cleanup_cut"
    export P0_CLEANUP_TREE="$P0_CAPACITY_STATE_ROOT"
    if [ "$cleanup_kind" = subtree ]; then
      P0_CLEANUP_TREE="$P0_CAPACITY_STATE_ROOT/interrupted"
      p0_capacity_prepare_subtree "$P0_CLEANUP_TREE"
      install -d -m 0700 "$P0_CLEANUP_TREE/nested"
      printf 'payload\n' > "$P0_CLEANUP_TREE/nested/data"
    fi
    set +e
    bash "$TMP/interrupted-cleanup.sh" > "$TMP/interrupted-output" 2>&1
    interrupted_rc=$?
    set -e
    [ "$interrupted_rc" = 137 ] || fail "$cleanup_kind/$cleanup_cut did not interrupt ($interrupted_rc)"
    case "$cleanup_cut" in
      contents|temporary|publish) [ -f "$P0_CLEANUP_TREE/.subyard-p0-marker" ] || fail 'cleanup removed its marker with contents' ;;
      marker) [ -d "$P0_CLEANUP_TREE" ] && [ ! -e "$P0_CLEANUP_TREE/.subyard-p0-marker" ] || fail 'marker cut missed the empty root' ;;
    esac
    unset P0_CLEANUP_CUT
    bash "$TMP/interrupted-cleanup.sh" || fail "$cleanup_kind/$cleanup_cut fresh-process resume failed"
    bash "$TMP/interrupted-cleanup.sh" || fail "$cleanup_kind/$cleanup_cut repeat cleanup failed"
    [ ! -e "$P0_CLEANUP_TREE" ] && [ ! -e "$P0_CLEANUP_TREE.subyard-p0-cleanup" ] \
      || fail "$cleanup_kind/$cleanup_cut left cleanup state"
    p0_capacity_remove_root_if_empty
  done
done

# Preparation must finish retained finalization before publishing a new marker/inode.
for prepare_entrypoint in root reset-cache use-cache stale-recovery; do
  p0_capacity_prepare_root
  export P0_CLEANUP_KIND=root P0_CLEANUP_CUT=root P0_CLEANUP_TREE="$P0_CAPACITY_STATE_ROOT"
  set +e
  bash "$TMP/interrupted-cleanup.sh" > "$TMP/interrupted-output" 2>&1
  interrupted_rc=$?
  set -e
  [ "$interrupted_rc" = 137 ] || fail 'preparation recovery setup did not interrupt'
  unset P0_CLEANUP_CUT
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
  set +e
  bash "$TMP/interrupted-cleanup.sh" > "$TMP/interrupted-output" 2>&1
  interrupted_rc=$?
  set -e
  [ "$interrupted_rc" = 137 ] || fail 'unsafe finalization setup did not interrupt'
  unset P0_CLEANUP_CUT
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

run_recovery_preflight() {
  local token="$1" source="$2"
  printf 'config:\n  source: %s\nstatus: Unavailable\nused_by: []\n' \
    "$source" > "$P0_FAKE_INCUS_STATE"
  : > "$P0_FAKE_INCUS_LOG"
  SUBYARD_E2E_VM=1 \
    bash "$ROOT/dev/e2e/p0-guest.sh" capacity-preflight "$token" >/dev/null
  grep -Fxq 'storage delete default --project default' "$P0_FAKE_INCUS_LOG" \
    || fail "stale test pool at $source was not deleted"
  [ ! -e "$P0_FAKE_INCUS_STATE" ] || fail "stale test pool state survived recovery"
  find "$HOME/.cache/subyard-p0-$token" -depth -delete
}

run_recovery_preflight 124 /var/tmp/subyard-nested-teardown.fixture/storage

# The fresh operator has no persisted membership; recovery gets a process-local group.
: > "$P0_FAKE_SUDO_LOG"
export P0_SUDO_SECRET_CANARY='synthetic-p0-credential-canary'
export GH_TOKEN="$P0_SUDO_SECRET_CANARY"
export P0_FAKE_EXPECTED_HOME="$HOME"
handoff_path="$PATH:$TMP/path with spaces"$'\nand equals=value'
export P0_FAKE_EXPECTED_PATH="$handoff_path"
P0_FAKE_ACTIVE_GROUP='' PATH="$handoff_path" P0_E2E_INCUS_QUERY_TIMEOUT=31 \
  P0_SOURCE_RECOVERY_KILL_AFTER_SECONDS=7 P0_REAL_INCUS_CLEANUP_WAIT_SECONDS=17 \
  P0_REAL_INCUS_CONTAINER_CACHE_ALIAS=unused-by-capacity \
  run_recovery_preflight 142 /var/tmp/subyard-nested-teardown.fixture/storage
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

stale_pool_root="$HOME/.cache/subyard-p0-121"
install -d -m 0700 "$stale_pool_root"
printf '%s\n' subyard-p0-121 > "$stale_pool_root/.subyard-p0-marker"
run_recovery_preflight 125 "$stale_pool_root/owner/subyard/incus/storage"
[ ! -e "$stale_pool_root" ] || fail "recovered stale P0 root survived preflight"

stale_peer_pool_root="$HOME/.cache/subyard-p0-119"
install -d -m 0700 "$stale_peer_pool_root"
printf '%s\n' subyard-p0-119 > "$stale_peer_pool_root/.subyard-p0-marker"
run_recovery_preflight 126 "$stale_peer_pool_root/peer/incus-home/incus/storage"
[ ! -e "$stale_peer_pool_root" ] || fail "recovered stale peer P0 root survived preflight"

current_missing_pool_root="$HOME/.cache/subyard-p0-137"
install -d -m 0700 "$current_missing_pool_root"
printf '%s\n' subyard-p0-137 > "$current_missing_pool_root/.subyard-p0-marker"
printf 'config:\n  source: %s\nstatus: Unavailable\nused_by: []\n' \
  "$current_missing_pool_root/owner/subyard/incus/storage" > "$P0_FAKE_INCUS_STATE"
: > "$P0_FAKE_INCUS_LOG"
set +e
SUBYARD_E2E_VM=1 \
  bash "$ROOT/dev/e2e/p0-guest.sh" capacity-preflight 137 >/dev/null 2>&1
current_missing_pool_rc=$?
set -e
[ "$current_missing_pool_rc" -ne 0 ] \
  || fail "current-token missing pool source was recovered as stale"
[ ! -s "$P0_FAKE_INCUS_LOG" ] \
  || fail "current-token missing pool source caused cleanup mutations"
[ -e "$P0_FAKE_INCUS_STATE" ] \
  || fail "current-token missing pool state was deleted"
find "$current_missing_pool_root" "$P0_FAKE_INCUS_STATE" -depth -delete

current_existing_pool_root="$HOME/.cache/subyard-p0-138"
current_existing_pool_source="$current_existing_pool_root/owner/subyard/incus/storage"
install -d -m 0700 "$current_existing_pool_source"
printf '%s\n' subyard-p0-138 > "$current_existing_pool_root/.subyard-p0-marker"
printf 'config:\n  source: %s\nstatus: Created\nused_by: []\n' \
  "$current_existing_pool_source" > "$P0_FAKE_INCUS_STATE"
: > "$P0_FAKE_INCUS_LOG"
set +e
SUBYARD_E2E_VM=1 \
  bash "$ROOT/dev/e2e/p0-guest.sh" capacity-preflight 138 >/dev/null 2>&1
current_existing_pool_rc=$?
set -e
[ "$current_existing_pool_rc" -ne 0 ] \
  || fail "current-token existing pool source passed a dirty preflight"
[ ! -s "$P0_FAKE_INCUS_LOG" ] \
  || fail "current-token existing pool source caused cleanup mutations"
[ -e "$P0_FAKE_INCUS_STATE" ] \
  || fail "current-token existing pool state was deleted"
find "$current_existing_pool_root" "$P0_FAKE_INCUS_STATE" -depth -delete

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

write_active_pool_state() {
  local root="$1" status="$2"
  printf '%s\n' \
  'config:' \
  "  source: $root/owner/subyard/incus/storage" \
  'used_by:' \
  "- /1.0/instances/$P0_FAKE_INCUS_INSTANCE_NAME?project=$P0_FAKE_INCUS_PROJECT_NAME" \
  '- /1.0/profiles/default' \
  "- /1.0/profiles/default?project=$P0_FAKE_INCUS_PROJECT_NAME" \
  "- /1.0/storage-pools/default/volumes/custom/$P0_FAKE_INCUS_VOLUME_NAME?project=$P0_FAKE_INCUS_PROJECT_NAME" \
    "status: $status" > "$P0_FAKE_INCUS_STATE"
}

assert_unsafe_active_residue() {
  local token="$1" root="$2" expected_message="$3" before
  write_active_pool_state "$root" Unavailable
  before="$(cat "$P0_FAKE_INCUS_STATE")"
  : > "$P0_FAKE_INCUS_LOG"
  : > "$P0_FAKE_INCUS_PROJECT"
  if SUBYARD_E2E_VM=1 \
      bash "$ROOT/dev/e2e/p0-guest.sh" capacity-preflight "$token" >/dev/null 2>&1; then
    fail "$expected_message was accepted"
  fi
  [ ! -s "$P0_FAKE_INCUS_LOG" ] || fail "$expected_message caused cleanup mutations"
  [ -e "$P0_FAKE_INCUS_PROJECT" ] || fail "$expected_message caused project deletion"
  [ "$(cat "$P0_FAKE_INCUS_STATE")" = "$before" ] \
    || fail "$expected_message changed pool state"
  find "$P0_FAKE_INCUS_PROJECT" "$P0_FAKE_INCUS_STATE" -delete
  [ ! -e "$HOME/.cache/subyard-p0-$token" ] \
    || find "$HOME/.cache/subyard-p0-$token" -depth -delete
}

wrong_root_marker="$HOME/.cache/subyard-p0-118"
install -d -m 0700 "$wrong_root_marker"
printf '%s\n' foreign-marker > "$wrong_root_marker/.subyard-p0-marker"
export P0_FAKE_INCUS_MARKER=subyard-p0-118
assert_unsafe_active_residue 130 "$wrong_root_marker" 'pool with a wrong root marker'
find "$wrong_root_marker" -depth -delete

foreign_project_root="$HOME/.cache/subyard-p0-117"
install -d -m 0700 "$foreign_project_root"
printf '%s\n' subyard-p0-117 > "$foreign_project_root/.subyard-p0-marker"
export P0_FAKE_INCUS_MARKER=foreign-marker
assert_unsafe_active_residue 131 "$foreign_project_root" 'pool with a foreign project marker'
find "$foreign_project_root" -depth -delete

unexpected_instance_root="$HOME/.cache/subyard-p0-116"
install -d -m 0700 "$unexpected_instance_root"
printf '%s\n' subyard-p0-116 > "$unexpected_instance_root/.subyard-p0-marker"
export P0_FAKE_INCUS_MARKER=subyard-p0-116
export P0_FAKE_INCUS_INSTANCES=$'yard-e2e-yard\nforeign-instance'
assert_unsafe_active_residue 132 "$unexpected_instance_root" 'pool with an unexpected instance'
export P0_FAKE_INCUS_INSTANCES=yard-e2e-yard
find "$unexpected_instance_root" -depth -delete

unexpected_volume_root="$HOME/.cache/subyard-p0-115"
install -d -m 0700 "$unexpected_volume_root"
printf '%s\n' subyard-p0-115 > "$unexpected_volume_root/.subyard-p0-marker"
export P0_FAKE_INCUS_MARKER=subyard-p0-115
export P0_FAKE_INCUS_VOLUMES=$'container,yard-e2e-yard\ncustom,yard-srv-e2e-yard\ncustom,foreign-volume'
assert_unsafe_active_residue 133 "$unexpected_volume_root" 'pool with an unexpected storage volume'
export P0_FAKE_INCUS_VOLUMES=$'container,yard-e2e-yard\ncustom,yard-srv-e2e-yard'
find "$unexpected_volume_root" -depth -delete

existing_stale_pool_root="$HOME/.cache/subyard-p0-114"
install -d -m 0700 "$existing_stale_pool_root/owner/subyard/incus/storage"
printf '%s\n' subyard-p0-114 > "$existing_stale_pool_root/.subyard-p0-marker"
export P0_FAKE_INCUS_MARKER=subyard-p0-114
: > "$P0_FAKE_INCUS_PROJECT"
write_active_pool_state "$existing_stale_pool_root" Created
: > "$P0_FAKE_INCUS_LOG"
if ! SUBYARD_E2E_VM=1 \
    bash "$ROOT/dev/e2e/p0-guest.sh" capacity-preflight 136 >/dev/null; then
  fail "marker-owned stale P0 pool with an existing source did not converge"
fi
grep -Fxq 'storage delete default --project default' "$P0_FAKE_INCUS_LOG" \
  || fail "marker-owned stale P0 pool with an existing source was not deleted"
grep -Fxq 'delete yard-e2e-yard --project subyard-e2e-yard --force' \
    "$P0_FAKE_INCUS_LOG" \
  || fail "marker-owned stale P0 instance with an existing source was not deleted"
[ ! -e "$existing_stale_pool_root" ] \
  || fail "marker-owned stale P0 source root survived recovery"
find "$HOME/.cache/subyard-p0-136" -depth -delete

markerless_migrated_root="$HOME/.cache/subyard-p0-113"
install -d -m 0700 "$markerless_migrated_root/owner/subyard/incus/storage"
install -d -m 0700 "$markerless_migrated_root/owner/config/yards"
printf '%s\n' subyard-p0-113 > "$markerless_migrated_root/.subyard-p0-marker"
printf '# %s\nYARD_TEMPLATE=test-vms\n' subyard-p0-113 \
  > "$markerless_migrated_root/owner/config/yards/test-yard.env"
export P0_FAKE_INCUS_PROJECT_NAME=subyard-test-yard
export P0_FAKE_INCUS_INSTANCE_NAME=yard-test-yard
export P0_FAKE_INCUS_VOLUME_NAME=yard-srv-test-yard
export P0_FAKE_INCUS_INSTANCES=yard-test-yard
export P0_FAKE_INCUS_VOLUMES=$'container,yard-test-yard\ncustom,yard-srv-test-yard'
export P0_FAKE_INCUS_MARKER=
: > "$P0_FAKE_INCUS_PROJECT"
write_active_pool_state "$markerless_migrated_root" Created
: > "$P0_FAKE_INCUS_LOG"
if ! SUBYARD_E2E_VM=1 \
    bash "$ROOT/dev/e2e/p0-guest.sh" capacity-preflight 139 >/dev/null; then
  fail "exact markerless migrated P0 project did not converge"
fi
grep -Fxq 'delete yard-test-yard --project subyard-test-yard --force' \
    "$P0_FAKE_INCUS_LOG" \
  && grep -Fxq 'storage delete default --project default' "$P0_FAKE_INCUS_LOG" \
  || fail "exact markerless migrated P0 resources were not deleted"
[ ! -e "$markerless_migrated_root" ] \
  || fail "markerless migrated P0 source root survived recovery"
find "$HOME/.cache/subyard-p0-139" -depth -delete

unbound_markerless_root="$HOME/.cache/subyard-p0-112"
install -d -m 0700 "$unbound_markerless_root/owner/subyard/incus/storage"
install -d -m 0700 "$unbound_markerless_root/owner/config/yards"
printf '%s\n' subyard-p0-112 > "$unbound_markerless_root/.subyard-p0-marker"
printf '# %s\nYARD_TEMPLATE=test-vms\n' subyard-p0-999 \
  > "$unbound_markerless_root/owner/config/yards/test-yard.env"
: > "$P0_FAKE_INCUS_PROJECT"
write_active_pool_state "$unbound_markerless_root" Created
: > "$P0_FAKE_INCUS_LOG"
if SUBYARD_E2E_VM=1 \
    bash "$ROOT/dev/e2e/p0-guest.sh" capacity-preflight 140 >/dev/null 2>&1; then
  fail "markerless project with a foreign migration marker was recovered"
fi
[ ! -s "$P0_FAKE_INCUS_LOG" ] \
  || fail "unbound markerless migrated project caused cleanup mutations"
[ -e "$P0_FAKE_INCUS_PROJECT" ] && [ -e "$P0_FAKE_INCUS_STATE" ] \
  || fail "unbound markerless migrated project state was deleted"
for unbound_markerless_path in \
  "$unbound_markerless_root" "$HOME/.cache/subyard-p0-140" \
  "$P0_FAKE_INCUS_PROJECT" "$P0_FAKE_INCUS_STATE"; do
  [ ! -e "$unbound_markerless_path" ] \
    || find "$unbound_markerless_path" -depth -delete
done

unsafe_markerless_root="$HOME/.cache/subyard-p0-111"
install -d -m 0700 "$unsafe_markerless_root/owner/subyard/incus/storage"
install -d -m 0700 "$unsafe_markerless_root/owner/config/yards"
printf '%s\n' subyard-p0-111 > "$unsafe_markerless_root/.subyard-p0-marker"
printf '# %s\nYARD_TEMPLATE=test-vms\n' subyard-p0-111 \
  > "$unsafe_markerless_root/owner/config/yards/test-yard.env"
export P0_FAKE_INCUS_TEST_VMS_REVISION=foreign-revision
: > "$P0_FAKE_INCUS_PROJECT"
write_active_pool_state "$unsafe_markerless_root" Created
: > "$P0_FAKE_INCUS_LOG"
if SUBYARD_E2E_VM=1 \
    bash "$ROOT/dev/e2e/p0-guest.sh" capacity-preflight 141 >/dev/null 2>&1; then
  fail "markerless project with a foreign broker revision was recovered"
fi
[ ! -s "$P0_FAKE_INCUS_LOG" ] \
  || fail "unsafe markerless migrated project caused cleanup mutations"
[ -e "$P0_FAKE_INCUS_PROJECT" ] && [ -e "$P0_FAKE_INCUS_STATE" ] \
  || fail "unsafe markerless migrated project state was deleted"
for unsafe_markerless_path in \
  "$unsafe_markerless_root" "$HOME/.cache/subyard-p0-141" \
  "$P0_FAKE_INCUS_PROJECT" "$P0_FAKE_INCUS_STATE"; do
  [ ! -e "$unsafe_markerless_path" ] \
    || find "$unsafe_markerless_path" -depth -delete
done
export P0_FAKE_INCUS_TEST_VMS_REVISION=1:fixture:test-yard
export P0_FAKE_INCUS_PROJECT_NAME=subyard-e2e-yard
export P0_FAKE_INCUS_INSTANCE_NAME=yard-e2e-yard
export P0_FAKE_INCUS_VOLUME_NAME=yard-srv-e2e-yard
export P0_FAKE_INCUS_INSTANCES=yard-e2e-yard
export P0_FAKE_INCUS_VOLUMES=$'container,yard-e2e-yard\ncustom,yard-srv-e2e-yard'

active_stale_root="$HOME/.cache/subyard-p0-120"
install -d -m 0700 "$active_stale_root"
printf '%s\n' subyard-p0-120 > "$active_stale_root/.subyard-p0-marker"
export P0_FAKE_INCUS_MARKER=subyard-p0-120
: > "$P0_FAKE_INCUS_PROJECT"
write_active_pool_state "$active_stale_root" Unavailable
: > "$P0_FAKE_INCUS_LOG"
if ! SUBYARD_E2E_VM=1 \
    bash "$ROOT/dev/e2e/p0-guest.sh" capacity-preflight 127 >/dev/null; then
  fail "marker-owned active P0 residue did not converge"
fi
grep -Fxq 'storage delete default --project default' "$P0_FAKE_INCUS_LOG" \
  || fail "marker-owned active P0 pool was not deleted"
grep -Fxq 'delete yard-e2e-yard --project subyard-e2e-yard --force' "$P0_FAKE_INCUS_LOG" \
  || fail "marker-owned stale P0 instance was not deleted"
grep -Fxq 'profile device remove default root --project default' "$P0_FAKE_INCUS_LOG" \
  || fail "stale P0 default profile still references the pool"
[ ! -e "$active_stale_root" ] || fail "marker-owned active P0 root survived recovery"
find "$HOME/.cache/subyard-p0-127" -depth -delete

online_stale_root="$HOME/.cache/subyard-p0-119"
install -d -m 0700 "$online_stale_root"
printf '%s\n' subyard-p0-119 > "$online_stale_root/.subyard-p0-marker"
export P0_FAKE_INCUS_MARKER=subyard-p0-119
: > "$P0_FAKE_INCUS_PROJECT"
write_active_pool_state "$online_stale_root" Created
: > "$P0_FAKE_INCUS_LOG"
if SUBYARD_E2E_VM=1 \
    bash "$ROOT/dev/e2e/p0-guest.sh" capacity-preflight 128 >/dev/null 2>&1; then
  fail "available P0 pool was recovered as stale"
fi
[ ! -s "$P0_FAKE_INCUS_LOG" ] || fail "available P0 pool caused cleanup mutations"
[ -e "$P0_FAKE_INCUS_PROJECT" ] || fail "available P0 project was deleted"
find "$online_stale_root" -depth -delete
[ ! -e "$HOME/.cache/subyard-p0-128" ] \
  || find "$HOME/.cache/subyard-p0-128" -depth -delete
find "$P0_FAKE_INCUS_PROJECT" "$P0_FAKE_INCUS_STATE" -delete
export P0_FAKE_INCUS_MARKER=

foreign_source="$HOME/foreign/storage"
printf 'config:\n  source: %s\nstatus: Unavailable\nused_by: []\n' \
  "$foreign_source" > "$P0_FAKE_INCUS_STATE"
: > "$P0_FAKE_INCUS_LOG"
if SUBYARD_E2E_VM=1 \
    bash "$ROOT/dev/e2e/p0-guest.sh" capacity-preflight 126 >/dev/null 2>&1; then
  fail "foreign unavailable pool passed capacity preflight"
fi
[ ! -s "$P0_FAKE_INCUS_LOG" ] || fail "foreign unavailable pool was deleted"
find "$HOME/.cache/subyard-p0-126" -depth -delete

# The daemon-line check reads the running daemon, not the client package.
daemon_line_bin="$TMP/daemon-line-bin"
install -d -m 0700 "$daemon_line_bin"
daemon_line_check() { # <client> <daemon> -> rc
  printf '#!/bin/sh\nif [ "$1" = query ]; then printf "{\\"environment\\":{\\"server_version\\":\\"%%s\\"}}\\n" %s; else printf "%%s\\n" %s; fi\n' "$2" "$1" \
    > "$daemon_line_bin/incus"
  chmod 0700 "$daemon_line_bin/incus"
  (
    PATH="$daemon_line_bin:$PATH"
    export SUBYARD_E2E_VM=1
    die() { printf '%s\n' "$*" >&2; exit 1; }
    eval "$(sed -n '/^P0_INCUS_DAEMON_MIN=/,/^}/p' "$ROOT/dev/e2e/p0-guest.sh")"
    assert_incus_daemon_line
  ) >/dev/null 2>&1
}
for accepted in 6.0.7 6.0.12; do
  daemon_line_check 6.0.7 "$accepted" || fail "P0 refused the LTS 6.0 daemon $accepted"
done
for refused in 6.0.6 6.21 7.0.0 bogus; do
  ! daemon_line_check 6.0.7 "$refused" || fail "P0 accepted the unsupported daemon $refused"
done
! daemon_line_check 6.0.7 6.0.6 || fail 'P0 trusted the client version over a stale daemon'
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
# daemon may reach the preparation step that creates the build cache.
resume_token=$$
[ ! -e "/tmp/subyard-p0-peer-$resume_token" ] || fail 'peer resume fixture path is in use'
install -d -m 0711 "$HOME/.cache/subyard-p0-$resume_token"
printf 'subyard-p0-%s\n' "$resume_token" > "$HOME/.cache/subyard-p0-$resume_token/.subyard-p0-marker"
resume_marker="$HOME/.cache/subyard-p0-$resume_token/go-build/.subyard-p0-marker"
for daemon in 6.0.6 6.0.7; do
  if PATH="$nested_bin:$PATH" SUBYARD_E2E_VM=2 P0_TEST_DAEMON_VERSION="$daemon" \
    P0_E2E_INCUS_APPARMOR_DROPIN="$TMP/peer-incus.service.d/compat.conf" \
    /bin/bash "$ROOT/dev/e2e/p0-guest.sh" peer-prepare-resume "$resume_token" >"$TMP/peer-resume.log" 2>&1; then
    fail 'peer resume unexpectedly reached a real source'
  fi
  if [ "$daemon" = 6.0.6 ]; then
    [ ! -e "$resume_marker" ] || fail 'peer resume prepared a stale Incus daemon'
  else
    [ "$(cat "$resume_marker")" = "subyard-p0-$resume_token" ] || { cat "$TMP/peer-resume.log" >&2; fail 'peer resume did not admit the supported daemon'; }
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
