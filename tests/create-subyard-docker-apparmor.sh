#!/usr/bin/env bash
# Container yards hide AppArmor when their Incus daemon has already disabled it.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/subyard-create-apparmor.XXXXXX")"
cleanup() {
  local rc=$?
  if [ "$rc" -ne 0 ]; then
    [ ! -f "$TMP/output" ] || cat "$TMP/output" >&2
    [ ! -f "$TMP/incus.log" ] || cat "$TMP/incus.log" >&2
  fi
  rm -rf "$TMP"
  exit "$rc"
}
trap cleanup EXIT
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

# shellcheck source=tests/helpers/test-context.sh
. "$ROOT/tests/helpers/test-context.sh"
setup_test_context "$TMP"
export HOME="$TMP/home"
export ASSUME_YES=1
export SUBYARD_NO_AUDIT=1
export SUBYARD_POWER_DESIRED=running
export YARD_NAME=test-yard
export PATH="$TMP/bin:$PATH"
export MOCK_INCUS_LOG="$TMP/incus.log"
export MOCK_INCUS_DEVICES=''
export MOCK_MASK_SOURCE=/dev/null
# The host's user namespace map decides the mask source: identity on ordinary hosts.
mkdir -p "$TMP/proc-ordinary/self" "$TMP/proc-namespaced/self"
printf '         0          0 4294967295\n' > "$TMP/proc-ordinary/self/uid_map"
printf '         0    1000000 1000000000\n' > "$TMP/proc-namespaced/self/uid_map"
export SUBYARD_PROC_ROOT="$TMP/proc-ordinary"
export MOCK_INCUS_APPARMOR_ENV=''
export MOCK_PROBE_EXIT=0
export MOCK_POWER_STATE=STOPPED
export MOCK_INSTANCE_FILE="$TMP/instance" MOCK_CATALOG_FILE="$TMP/catalog"
export MOCK_CATALOG_ATTEMPTS="$TMP/catalog-attempts"
export MOCK_CAPTURE_FILE="$TMP/metadata-root"
export MOCK_CATALOG_MODE=success MOCK_INIT_EXIT=0
export MOCK_INIT_CREATED_ON_FAILURE=0
export MOCK_INIT_SIGNAL=0
export MOCK_INIT_IMAGE_MISSING=0
export MOCK_CATALOG_REMOTE=images:
export MOCK_TMP_CHECK_FILE="$TMP/tmp-checks" MOCK_REBOOT=0
export MOCK_BOOT_AFTER_RESTART=0
export MOCK_BOOT_WAIT_EXIT=0 MOCK_CHANGED_UUID=0
# Boots that end STOPPED instead of reaching the agent, as when Incus loses a VM's restart.
export MOCK_LOST_BOOTS_FILE="$TMP/lost-boots"
printf '0\n' > "$MOCK_LOST_BOOTS_FILE"
for file in "$MOCK_INSTANCE_FILE" "$MOCK_CATALOG_FILE" "$MOCK_CATALOG_ATTEMPTS" "$MOCK_CAPTURE_FILE"; do
  install -m 0600 /dev/null "$file"
done
printf '1\n' > "$MOCK_INSTANCE_FILE"
install -d -m 0755 "$TMP/bin"
# The engine applies the VM start policy; its own contract is tested in Go.
cat > "$TMP/bin/dispatcher" <<'MOCK'
#!/bin/sh
printf 'engine %s\n' "$*" >> "$MOCK_INCUS_LOG"
MOCK
chmod 0700 "$TMP/bin/dispatcher"
export SUBYARD_DISPATCHER_PATH="$TMP/bin/dispatcher"

cat > "$TMP/bin/systemctl" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
case "$*" in
  'is-active NetworkManager') printf 'inactive\n'; exit 3 ;;
  'show incus.service -p Environment --value')
    printf '%s\n' "$MOCK_INCUS_APPARMOR_ENV"
    exit "$MOCK_PROBE_EXIT" ;;
  *) printf 'unexpected systemctl call: %s\n' "$*" >&2; exit 90 ;;
esac
MOCK

cat > "$TMP/bin/ip" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
[ "$*" = '-4 route show default' ] \
  || { printf 'unexpected ip call: %s\n' "$*" >&2; exit 90; }
MOCK

cat > "$TMP/bin/incus" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "$MOCK_INCUS_LOG"
case "${1:-} ${2:-} ${3:-}" in
  'info  ') ;;
  'query /1.0/projects ') printf '["/1.0/projects/subyard"]\n' ;;
  'query /1.0/storage-pools/default/volumes/custom?project=subyard ') printf '["/1.0/storage-pools/default/volumes/custom/yard-srv"]\n' ;;
  'image list images:'|'image list cache:'|'image list --project')
    [ "$*" = "image list${MOCK_CATALOG_REMOTE:+ $MOCK_CATALOG_REMOTE} --project subyard --format=json" ] || exit 90
    [ "$(stat -Lc %a "/proc/$$/fd/1")" = 600 ] && [ "$(stat -Lc %a "/proc/$$/fd/2")" = 600 ] || exit 91
    dirname "$(readlink "/proc/$$/fd/1")" > "$MOCK_CAPTURE_FILE"
    attempts=$(cat "$MOCK_CATALOG_ATTEMPTS")
    attempts=$((attempts + 1))
    printf '%s\n' "$attempts" > "$MOCK_CATALOG_ATTEMPTS"
    case "$MOCK_CATALOG_MODE:$attempts" in
      dns-first:1|dns-always:*) printf 'Error: lookup image.invalid: no such host private-sentinel\n' >&2; exit 1 ;;
      server-first:1) printf 'Error: Unable to fetch index private-sentinel: 503 Service Unavailable\n' >&2; exit 1 ;;
      eof-always:*) printf 'Error: Get private-sentinel: unexpected EOF\n' >&2; exit 1 ;;
      unknown-cli:*) printf 'Error: not authorized private-sentinel\n' >&2; exit 1 ;;
      terminal:*) printf 'Error: not authorized private-sentinel\n' >&2; exit 7 ;;
      canceled:*) exit 130 ;;
    esac
    cat "$MOCK_CATALOG_FILE" ;;
  'init '*)
    [ "$3" = yard ] || exit 90
    [ "$(stat -Lc %a "/proc/$$/fd/2")" = 600 ] || exit 91
    dirname "$(readlink "/proc/$$/fd/2")" > "$MOCK_CAPTURE_FILE"
    if [ "$MOCK_INIT_SIGNAL" = 1 ]; then
      # Signal only this fixture's attached Bash parent while it waits for us.
      kill -TERM "$PPID"
      exit 0
    fi
    if [ "$2" = images:debian/13 ] && [ "$MOCK_INIT_EXIT" != 0 ]; then
      [ "$MOCK_INIT_CREATED_ON_FAILURE" != 1 ] || printf '1\n' > "$MOCK_INSTANCE_FILE"
      if [ "$MOCK_INIT_IMAGE_MISSING" = 1 ]; then
        printf 'Error: Image "%s" not found\nprivate-sentinel\n' "$2" >&2
      else
        printf 'Error: Failed getting image: lookup image.invalid: no such host private-sentinel\n' >&2
      fi
      exit "$MOCK_INIT_EXIT"
    fi
    printf '1\n' > "$MOCK_INSTANCE_FILE"
    rm -f -- "$MOCK_INSTANCE_FILE.raw"
    # A created VM stays stopped until its first start, so its fixed device
    # policy is written before that boot without a stop.
    case " $* " in *' --vm '*) : > "$MOCK_INSTANCE_FILE.fresh" ;; esac ;;
  'profile get default') ;;
  'query /1.0/instances/yard?project=subyard ')
    # A device this run removed and did not re-add is gone.
    removed="$(cat "$MOCK_INSTANCE_FILE.removed" 2>/dev/null || :)"
    jq -n --arg names "$MOCK_INCUS_DEVICES" --arg removed "$removed" \
      '{devices: ({eth0: {type: "nic", network: "incusbr0", "ipv4.address": "10.80.0.10"}} +
        (($names | split(" ")) - ($removed | split("\n")) | map({key: ., value: {type: "disk", source: env.MOCK_MASK_SOURCE,
          path: "/sys/module/apparmor/parameters/enabled", readonly: "true"}}) | from_entries))}'
    ;;
  'config device remove') printf '%s\n' "$5" >> "$MOCK_INSTANCE_FILE.removed" ;;
  'config device add')
    if [ -f "$MOCK_INSTANCE_FILE.removed" ]; then
      grep -Fvx -- "$5" "$MOCK_INSTANCE_FILE.removed" > "$MOCK_INSTANCE_FILE.removed.next" || :
      mv -- "$MOCK_INSTANCE_FILE.removed.next" "$MOCK_INSTANCE_FILE.removed"
    fi ;;
  'config get yard')
    [ "${4:-}" != security.nesting ] || printf 'true\n'
    if [ "${4:-}" = volatile.uuid ]; then
      if [ "$MOCK_CHANGED_UUID" = 1 ] && [ -e "$MOCK_TMP_CHECK_FILE" ]; then
        printf 'replacement-yard-uuid\n'
      else printf 'fixture-new-yard-uuid\n'; fi
    fi
    [ "${4:-}" != limits.cpu ] || printf '%s\n' "${LIMITS_CPU:-}"
    [ "${4:-}" != limits.memory ] || printf '%s\n' "${LIMITS_MEMORY:-}"
    [ "${4:-}" != user.subyard.owner_create ] || printf 'fixture-owner-token\n'
    [ "${4:-}" != raw.qemu.conf ] || cat "$MOCK_INSTANCE_FILE.raw" 2>/dev/null || true
    ;;
  'config set yard')
    [ "${4:-}" != raw.qemu.conf ] || printf '%s\n' "$5" > "$MOCK_INSTANCE_FILE.raw" ;;
  'config unset yard') ;;
  'list yard --project')
    [ "$MOCK_POWER_STATE" != unread ] || exit 1
    [ "$(cat "$MOCK_INSTANCE_FILE")" = 1 ] || exit 0
    printf 'yard,'
    if [ -e "$MOCK_INSTANCE_FILE.fresh" ]; then
      printf 'STOPPED\n'
    elif [ "$MOCK_REBOOT" = 1 ] && [ -f "$MOCK_TMP_CHECK_FILE.power" ]; then
      cat "$MOCK_TMP_CHECK_FILE.power"
    else printf '%s\n' "$MOCK_POWER_STATE"; fi ;;
  'start yard --project')
    rm -f -- "$MOCK_INSTANCE_FILE.fresh"
    [ "$MOCK_REBOOT" != 1 ] || printf 'RUNNING\n' > "$MOCK_TMP_CHECK_FILE.power" ;;
  'stop yard --project')
    printf 'STOPPED\n' > "$MOCK_TMP_CHECK_FILE.power"
    [ "$MOCK_BOOT_AFTER_RESTART" != 1 ] || printf 'initializing\n' > "$MOCK_TMP_CHECK_FILE.boot" ;;
  'exec yard --project')
    case "$*" in
      'exec yard --project subyard -- true')
        [ "$(cat "$MOCK_TMP_CHECK_FILE.power" 2>/dev/null)" != STOPPED ] || exit 1
        lost="$(cat "$MOCK_LOST_BOOTS_FILE")"
        if [ "$lost" -gt 0 ]; then
          printf '%s\n' "$((lost - 1))" > "$MOCK_LOST_BOOTS_FILE"
          printf 'STOPPED\n' > "$MOCK_TMP_CHECK_FILE.power"
          exit 1
        fi ;;
      'exec yard --project subyard -T -- sh -s -- apply') cat >/dev/null ;;
      'exec yard --project subyard -T -- sh -s -- wait-boot')
        cat >/dev/null
        [ "$MOCK_BOOT_WAIT_EXIT" = 0 ] || exit "$MOCK_BOOT_WAIT_EXIT"
        printf 'running\n' > "$MOCK_TMP_CHECK_FILE.boot" ;;
      'exec yard --project subyard -T -- sh -s -- check')
        cat >/dev/null
        if [ "$MOCK_REBOOT" = 1 ] && [ ! -e "$MOCK_TMP_CHECK_FILE" ]; then
          : > "$MOCK_TMP_CHECK_FILE"
          exit 10
        fi ;;
      'exec yard --project subyard -T -- sh -c '*)
        printf '%s\n' "${11}" > "$MOCK_TMP_CHECK_FILE.timezone"
        exit "${MOCK_TIMEZONE_EXIT:-0}" ;;
      *'ip -4 -o address show dev'*)
        if [ "$MOCK_BOOT_AFTER_RESTART" = 1 ]; then
          [ "$(cat "$MOCK_TMP_CHECK_FILE.boot" 2>/dev/null)" = running ] || exit 1
        fi
        printf '2: eth0    inet 10.80.0.10/24 brd 10.80.0.255 scope global eth0\n' ;;
      *) printf 'unexpected incus call: %s\n' "$*" >&2; exit 90 ;;
    esac
    ;;
  *) printf 'unexpected incus call: %s\n' "$*" >&2; exit 90 ;;
esac
MOCK
chmod +x "$TMP/bin/systemctl" "$TMP/bin/ip" "$TMP/bin/incus"

run_create() {
  local rc=0
  : > "$MOCK_INCUS_LOG"
  : > "$MOCK_CAPTURE_FILE"
  : > "$MOCK_INSTANCE_FILE.removed"
  bash "$ROOT/scripts/03-create-subyard.sh" --yes >"$TMP/output" 2>&1 || rc=$?
  if [ -s "$MOCK_CAPTURE_FILE" ]; then
    [ ! -e "$(cat "$MOCK_CAPTURE_FILE")" ] || fail 'private image metadata capture survived the operation'
  fi
  return "$rc"
}

mask_file="$SUBYARD_HOME/docker-apparmor-disabled"
mask_add() {
  printf 'config device add yard subyard-docker-apparmor disk --project subyard source=%s path=/sys/module/apparmor/parameters/enabled readonly=true\n' "$1"
}
MOCK_INCUS_APPARMOR_ENV='INCUS_SECURITY_APPARMOR=false'

# An ordinary host binds /dev/null, exactly as earlier releases do, and keeps that mask converged.
MOCK_INCUS_DEVICES=''
run_create
grep -Fxq "$(mask_add /dev/null)" "$MOCK_INCUS_LOG" \
  || fail 'yard did not hide the unavailable AppArmor indicator from Docker with /dev/null'
[ ! -e "$mask_file" ] || fail 'ordinary host created a mask file'
MOCK_POWER_STATE=RUNNING MOCK_INCUS_DEVICES=subyard-docker-apparmor run_create
! grep -Eq '^(stop |config device (add|remove) yard subyard-docker-apparmor )' "$MOCK_INCUS_LOG" \
  || fail 'ordinary host stopped the yard or replaced its /dev/null mask'
! grep -Fq 'guarded yard restart' "$TMP/output" || fail 'converged /dev/null mask requested a restart'
[ ! -e "$mask_file" ] || fail 'ordinary host created a mask file for a converged yard'
# A file source on an ordinary host is drift back to /dev/null.
MOCK_MASK_SOURCE="$mask_file" MOCK_INCUS_DEVICES=subyard-docker-apparmor run_create
grep -Fxq 'config device remove yard subyard-docker-apparmor --project subyard' "$MOCK_INCUS_LOG" \
  && grep -Fxq "$(mask_add /dev/null)" "$MOCK_INCUS_LOG" \
  || fail 'ordinary host did not replace a file-backed mask with /dev/null'

# An unreadable yard is neither new nor changed.
if MOCK_POWER_STATE=unread run_create; then fail 'an unreadable yard state was accepted'; fi
grep -Fq "could not read the state of yard instance 'yard'" "$TMP/output" || fail 'the failed state read was not reported'
! grep -Eq '^(init|start|stop|config (set|device)) ' "$MOCK_INCUS_LOG" || fail 'a failed state read changed the yard'

# A host inside a user namespace binds an empty regular file instead, and keeps that converged.
SUBYARD_PROC_ROOT="$TMP/proc-namespaced"
MOCK_INCUS_DEVICES=''
run_create
grep -Fxq "$(mask_add "$mask_file")" "$MOCK_INCUS_LOG" \
  || fail 'user-namespaced host did not bind the mask file'
[ -f "$mask_file" ] && [ ! -L "$mask_file" ] && [ ! -s "$mask_file" ] || fail 'mask must be an empty regular file'
MOCK_POWER_STATE=RUNNING MOCK_MASK_SOURCE="$mask_file" MOCK_INCUS_DEVICES=subyard-docker-apparmor run_create
! grep -Eq '^(stop |config device (add|remove) yard subyard-docker-apparmor )' "$MOCK_INCUS_LOG" \
  || fail 'user-namespaced host replaced its converged file mask'
MOCK_INCUS_DEVICES=subyard-docker-apparmor run_create
grep -Fxq 'config device remove yard subyard-docker-apparmor --project subyard' "$MOCK_INCUS_LOG" \
  && grep -Fxq "$(mask_add "$mask_file")" "$MOCK_INCUS_LOG" \
  || fail 'user-namespaced host did not replace an unusable /dev/null mask with the file'
printf 'foreign\n' > "$mask_file"
if MOCK_INCUS_DEVICES='' run_create; then fail 'non-empty mask file was accepted'; fi
grep -Fq 'invalid Docker AppArmor mask source' "$TMP/output" || fail 'missing invalid mask source diagnostic'
unlink "$mask_file"
mkdir "$TMP/proc-unreadable"
SUBYARD_PROC_ROOT="$TMP/proc-unreadable"
if MOCK_INCUS_DEVICES='' run_create; then fail 'unreadable user namespace map was accepted'; fi
! grep -Eq '^(init |config (set|unset|device (add|remove)) |storage volume create |start |stop )' "$MOCK_INCUS_LOG" \
  || fail 'unreadable user namespace map allowed mutation'
SUBYARD_PROC_ROOT="$TMP/proc-ordinary"
MOCK_INCUS_APPARMOR_ENV=''
MOCK_INCUS_DEVICES='subyard-docker-apparmor'
run_create
grep -Fxq \
  'config device remove yard subyard-docker-apparmor --project subyard' \
  "$MOCK_INCUS_LOG" \
  || fail 'yard kept the Docker AppArmor mask after Incus AppArmor was restored'

# A failed observation must stop before instance, route, power or mask mutation.
for MOCK_INCUS_DEVICES in '' subyard-docker-apparmor; do
  for MOCK_POWER_STATE in STOPPED RUNNING; do
    MOCK_PROBE_EXIT=1
    : > "$MOCK_INCUS_LOG"
    if bash "$ROOT/scripts/03-create-subyard.sh" --yes >"$TMP/output" 2>&1; then
      fail 'failed AppArmor probe was accepted'
    fi
    grep -q 'unknown' "$TMP/output" || fail 'missing unknown diagnostic'
    if grep -Eq '^(init |config (set|unset|device (add|remove)) |storage volume create |start |stop )' "$MOCK_INCUS_LOG"; then
      fail 'failed probe allowed target mutation'
    fi
  done
done
MOCK_POWER_STATE=STOPPED
MOCK_PROBE_EXIT=0

for MOCK_INCUS_APPARMOR_ENV in \
  'INCUS_SECURITY_APPARMOR=false INCUS_SECURITY_APPARMOR=true' \
  'INCUS_SECURITY_APPARMOR=false INCUS_SECURITY_APPARMOR=false' \
  'INCUS_SECURITY_APPARMOR=maybe' \
  '"INCUS_SECURITY_APPARMOR=fa\lse"' \
  '"INCUS_SECURITY_APPARMOR=false' \
  'NOTE=private-sentinel\' \
  'private-sentinel' \
  'BAD-NAME=value' \
  $'INCUS_SECURITY_APPARMOR=false\nNOTE=x'; do
  : > "$MOCK_INCUS_LOG"
  if bash "$ROOT/scripts/03-create-subyard.sh" --yes >"$TMP/output" 2>&1; then
    fail 'malformed AppArmor probe was accepted'
  fi
  grep -q 'unknown' "$TMP/output" || fail 'missing unknown diagnostic'
  ! grep -q 'private-sentinel' "$TMP/output" || fail 'probe leaked environment'
  ! grep -Eq '^(init |config (set|unset|device (add|remove)) |storage volume create |start |stop )' "$MOCK_INCUS_LOG" \
    || fail 'malformed probe allowed target mutation'
done

# Complete assignments matter; flag-shaped text inside another value does not.
MOCK_INCUS_DEVICES=''
for MOCK_INCUS_APPARMOR_ENV in \
  '"NOTE=before INCUS_SECURITY_APPARMOR=false after"' \
  '"NOTE=\" INCUS_SECURITY_APPARMOR=false \""' \
  'NOTE=before\ INCUS_SECURITY_APPARMOR=false' \
  "'NOTE=before INCUS_SECURITY_APPARMOR=false after'" \
  'OTHER_INCUS_SECURITY_APPARMOR=false' \
  'INCUS_SECURITY_APPARMOR=true'; do
  run_create
  ! grep -q 'device add yard subyard-docker-apparmor' "$MOCK_INCUS_LOG" \
    || fail 'unrelated environment value enabled the mask'
done
MOCK_INCUS_APPARMOR_ENV='"INCUS_SECURITY_APPARMOR=false"'
run_create
grep -q 'device add yard subyard-docker-apparmor' "$MOCK_INCUS_LOG" \
  || fail 'quoted disabled assignment was not recognized'

# Go passes its fresh Apply observation before writing power metadata. The shell must
# consume it, not make a second fallible observation after those writes.
export SUBYARD_PREPARED_INCUS_APPARMOR=disabled
MOCK_PROBE_EXIT=90
run_create
grep -q 'device add yard subyard-docker-apparmor' "$MOCK_INCUS_LOG" \
  || fail 'prepared disabled state was not applied'
SUBYARD_PREPARED_INCUS_APPARMOR=invalid
if run_create; then fail 'invalid prepared state was accepted'; fi
! grep -Eq '^(init |config (set|unset|device (add|remove)) |storage volume create |start |stop )' "$MOCK_INCUS_LOG" \
  || fail 'invalid prepared state allowed mutation'
unset SUBYARD_PREPARED_INCUS_APPARMOR

# VM cleanup must not consult the container-only capability.
cat > "$TMP/bin/dpkg" <<'MOCK'
#!/bin/sh
exit 0
MOCK
chmod +x "$TMP/bin/dpkg"
MOCK_INCUS_DEVICES=subyard-docker-apparmor
YARD_KIND=vm VM_PIN_IPV4=1 VM_FREE_PAGE_REPORTING=0 SUBYARD_INCUS_AGENT_WAIT_TIMEOUT=1 run_create
grep -Fxq 'exec yard --project subyard -- true' "$MOCK_INCUS_LOG" \
  || fail 'VM cleanup did not verify agent readiness'
grep -q 'device remove yard subyard-docker-apparmor' "$MOCK_INCUS_LOG" \
  || fail 'VM kept a stale container-only mask'

printf 'ok: AppArmor probe errors preserve yard state; known container and VM states converge\n'

# Image transport failures must not switch distribution or retry a mutating init.
reset_creation() {
  printf '0\n' > "$MOCK_INSTANCE_FILE"
  rm -f -- "$MOCK_INSTANCE_FILE.fresh" "$MOCK_INSTANCE_FILE.raw"
  printf '0\n' > "$MOCK_CATALOG_ATTEMPTS"
  MOCK_CATALOG_MODE=success MOCK_INIT_EXIT=0 MOCK_INIT_CREATED_ON_FAILURE=0 MOCK_INIT_SIGNAL=0
  MOCK_INIT_IMAGE_MISSING=0
  MOCK_PROBE_EXIT=0 MOCK_INCUS_APPARMOR_ENV=''
  printf '[{"fingerprint":"%064d","type":"container","aliases":[{"name":"debian/13"}]}]\n' 1 > "$MOCK_CATALOG_FILE"
}
assert_no_init() { ! grep -q '^init ' "$MOCK_INCUS_LOG" || fail 'unproven image availability allowed creation'; }
reset_creation
MOCK_INIT_EXIT=1
rc=0
run_create || rc=$?
[ "$rc" = 1 ] || fail 'mutating init DNS failure lost its native status or switched to fallback'
[ "$(grep -c '^init ' "$MOCK_INCUS_LOG")" = 1 ] || fail 'mutating init was retried'
! grep -q '^init images:ubuntu/24.04 ' "$MOCK_INCUS_LOG" || fail 'mutating failure selected fallback'
! grep -q private-sentinel "$TMP/output" || fail 'private init stderr leaked'

reset_creation
MOCK_INIT_EXIT=1 MOCK_INIT_IMAGE_MISSING=1
rc=0
run_create || rc=$?
[ "$rc" = 1 ] && [ "$(grep -c '^init ' "$MOCK_INCUS_LOG")" = 1 ] \
  || fail 'missing image changed native status or retried creation'
grep -Fxq 'Error: Image "images:debian/13" not found (Incus project "subyard")' "$TMP/output" \
  || fail 'missing image lost its actionable native reason'
! grep -q private-sentinel "$TMP/output" || fail 'missing image leaked unrelated private stderr'

reset_creation
MOCK_INIT_EXIT=130
rc=0
run_create || rc=$?
[ "$rc" = 130 ] || fail 'mutating init cancellation exit was lost'
[ "$(grep -c '^init ' "$MOCK_INCUS_LOG")" = 1 ] || fail 'canceled init was retried'
! grep -q private-sentinel "$TMP/output" || fail 'canceled init stderr leaked'

reset_creation
MOCK_INIT_SIGNAL=1
rc=0
run_create || rc=$?
[ "$rc" = 143 ] || fail 'real init TERM signal did not preserve interruption'
[ "$(grep -c '^init ' "$MOCK_INCUS_LOG")" = 1 ] || fail 'interrupted init was retried'

reset_creation
MOCK_INIT_EXIT=17 MOCK_INIT_CREATED_ON_FAILURE=1
run_create
grep -q 'initialization warning (incus init exit 17)' "$TMP/output" || fail 'created instance warning was lost'
[ "$(grep -c '^init ' "$MOCK_INCUS_LOG")" = 1 ] || fail 'warning caused a second init'
! grep -q private-sentinel "$TMP/output" || fail 'initialization warning stderr leaked'

for mode in dns-first server-first; do
  reset_creation
  MOCK_CATALOG_MODE=$mode
  run_create
  [ "$(cat "$MOCK_CATALOG_ATTEMPTS")" = 2 ] || fail "transient $mode metadata failure was not retried"
  [ "$(grep -c '^init images:debian/13 ' "$MOCK_INCUS_LOG")" = 1 ] || fail 'recovered metadata did not retain preferred image'
  ! grep -q private-sentinel "$TMP/output" || fail 'metadata stderr leaked'
done

for mode in terminal unknown-cli canceled dns-always eof-always; do
  reset_creation
  MOCK_CATALOG_MODE=$mode
  rc=0
  run_create || rc=$?
  [ "$rc" != 0 ] || fail "$mode metadata failure was accepted"
  assert_no_init
  expected=1
  case "$mode" in dns-always | eof-always) expected=3 ;; esac
  [ "$(cat "$MOCK_CATALOG_ATTEMPTS")" = "$expected" ] || fail "$mode metadata retry count changed"
  [ "$mode" != terminal ] || [ "$rc" = 7 ] || fail 'terminal metadata exit was lost'
  [ "$mode" != canceled ] || [ "$rc" = 130 ] || fail 'cancellation exit was lost'
  case "$mode" in
    terminal | unknown-cli) cause=unknown ;; canceled) cause=cancelled ;;
    dns-always) cause=dns ;; eof-always) cause=interrupted ;; *) cause='' ;;
  esac
  [ -z "$cause" ] || grep -q "image metadata unavailable (incus image list exit [0-9]*, cause $cause)" "$TMP/output" \
    || fail "$mode metadata failure did not name cause $cause"
  ! grep -q private-sentinel "$TMP/output" || fail 'private metadata stderr leaked'
done

for catalog in 'not-json' '{}' '[{"fingerprint":"bad","type":"container","aliases":[]}]'; do
  reset_creation
  printf '%s\n' "$catalog" > "$MOCK_CATALOG_FILE"
  if run_create; then fail 'malformed image catalog was accepted'; fi
  assert_no_init
done

# Incus accepts unaliased fingerprint prefixes and legacy container types.
reset_creation
printf '[{"fingerprint":"%064d","type":"","aliases":null}]\n' 1 > "$MOCK_CATALOG_FILE"
YARD_IMAGE=images:000000000000 run_create
grep -q '^init images:000000000000 yard ' "$MOCK_INCUS_LOG" || fail 'unique fingerprint prefix was not preserved'
reset_creation
printf '[{"fingerprint":"%064d","type":"container","aliases":null},{"fingerprint":"%064d","type":"container","aliases":[]}]\n' 1 2 > "$MOCK_CATALOG_FILE"
if YARD_IMAGE=images:000000000000 run_create; then fail 'ambiguous fingerprint prefix was accepted'; fi
assert_no_init
sed -i 's/"type":"container"/"type":"virtual-machine"/2' "$MOCK_CATALOG_FILE"
if YARD_IMAGE=images:000000000000 run_create; then fail 'cross-kind fingerprint ambiguity was accepted'; fi
assert_no_init

for catalog in '[] []' '[{"fingerprint":"0000000000000000000000000000000000000000000000000000000000000001","type":"container","aliases":false}]'; do
  reset_creation
  printf '%s\n' "$catalog" > "$MOCK_CATALOG_FILE"
  if run_create; then fail 'invalid catalog framing or aliases were accepted'; fi
  assert_no_init
done

reset_creation
YARD_IMAGE=debian/13 MOCK_CATALOG_REMOTE='' run_create
grep -q '^init debian/13 yard ' "$MOCK_INCUS_LOG" || fail 'bare image reference lost its default remote'
reset_creation
YARD_IMAGE=cache:debian/13 MOCK_CATALOG_REMOTE=cache: run_create
grep -q '^init cache:debian/13 yard ' "$MOCK_INCUS_LOG" || fail 'configured remote was changed'

reset_creation
python3 - "$MOCK_CATALOG_FILE" <<'PY'
import json,sys
with open(sys.argv[1], 'w') as output:
    json.dump([dict(fingerprint='0'*63+'1', type='container', aliases=[dict(name='debian/13')],
                   properties=dict(description='x'*(3*1024*1024)))], output)
PY
run_create
grep -q '^init images:debian/13 ' "$MOCK_INCUS_LOG" || fail 'catalog larger than ARG_MAX was not read from its file'

reset_creation
printf '[{"fingerprint":"%064d","type":"container","aliases":[{"name":"debian/13/cloud"}]}]\n' 1 > "$MOCK_CATALOG_FILE"
run_create
grep -q '^init images:ubuntu/24.04 ' "$MOCK_INCUS_LOG" || fail 'substring alias was treated as exact availability'

reset_creation
printf '[]\n' > "$MOCK_CATALOG_FILE"
run_create
[ "$(grep -c '^init ' "$MOCK_INCUS_LOG")" = 1 ] || fail 'positive absence did not create once'
grep -q '^init images:ubuntu/24.04 yard --project subyard ' "$MOCK_INCUS_LOG" || fail 'positive absence did not select fallback'

# Kind is part of availability, including the unchanged VM launch flag.
reset_creation
SUBYARD_SERVICE_ROUTES=fixture/routes YARD_KIND=vm VM_FREE_PAGE_REPORTING=0 run_create
grep -Fq "source=$SUBYARD_HOME/fixture/routes path=/var/lib/subyard/fixture-routes readonly=true" "$MOCK_INCUS_LOG" \
  || fail 'service route registry was not mounted read-only at the boot-stable location'
grep -q '^init images:ubuntu/24.04 yard --project subyard --vm ' "$MOCK_INCUS_LOG" || fail 'container image was used for a VM'
# Incus must see the persistent disk before the fresh VM can boot.
awk '
  /^config device add yard srv disk / && /(^| )path=\/srv( |$)/ { disk = 1 }
  /^launch / { exit 1 }
  /^start / { if (!disk) exit 1; started = 1 }
  END { if (!started) exit 1 }
' "$MOCK_INCUS_LOG" || fail 'fresh VM boot bypassed storage attachment'
# A new VM is headless from its first boot, without a stop.
[ "$(cat "$MOCK_INSTANCE_FILE.raw")" = '[device "qemu_gpu"]' ] || fail 'new VM kept the emulated display'
sed -n '/^config set yard raw.qemu.conf /,$p' "$MOCK_INCUS_LOG" | grep -Fx >/dev/null 'engine _vm-start-policy subyard yard ' \
  || fail 'new VM start skipped its device policy'
if sed -n '1,/^config set yard raw.qemu.conf /p' "$MOCK_INCUS_LOG" | grep >/dev/null '^start '; then
  fail 'new VM booted before its device policy'
fi
! grep -q '^stop ' "$MOCK_INCUS_LOG" || fail 'new VM was stopped for its device policy'

printf '1\n' > "$MOCK_INSTANCE_FILE"
MOCK_CATALOG_MODE=terminal
run_create
! grep -Eq '^(image list |init )' "$MOCK_INCUS_LOG" || fail 'existing instance consulted image metadata'
printf 'ok: image metadata retries preserve preferred image and fallback requires proven absence\n'

# First-boot temporary storage convergence is part of ordinary creation for both
# kinds, even with no optional profiles. Existing instances never cross this stop.
for kind in container vm; do
  reset_creation
  MOCK_INCUS_DEVICES=''
  MOCK_REBOOT=1 MOCK_POWER_STATE=RUNNING
  rm -f "$MOCK_TMP_CHECK_FILE" "$MOCK_TMP_CHECK_FILE.power"
  YARD_KIND="$kind" VM_FREE_PAGE_REPORTING=0 ENVIRONMENT_PROFILES='' run_create
  [ "$(grep -c '^stop yard --project subyard$' "$MOCK_INCUS_LOG")" = 1 ] \
    || fail "new $kind did not finish the first tmpfs boot"
  [ "$(grep -c '^exec yard --project subyard -T -- sh -s -- check$' "$MOCK_INCUS_LOG")" = 2 ] \
    || fail "new $kind did not verify actual storage after boot"
  run_create
  ! grep -q '^stop ' "$MOCK_INCUS_LOG" || fail "existing $kind was stopped for temporary storage"
done
printf 'ok: new container and VM disk /tmp converge before handoff; existing yards remain running\n'

# An agent and masked disk /tmp can be visible before the restarted VM has a
# default route. Normal creation must wait for boot before its native IPv4 probe.
reset_creation
MOCK_INCUS_DEVICES='' MOCK_REBOOT=1 MOCK_POWER_STATE=STOPPED MOCK_BOOT_AFTER_RESTART=1
rm -f "$MOCK_TMP_CHECK_FILE" "$MOCK_TMP_CHECK_FILE.power" "$MOCK_TMP_CHECK_FILE.boot"
YARD_KIND=vm VM_FREE_PAGE_REPORTING=0 VM_PIN_IPV4=0 run_create
grep -Fxq 'exec yard --project subyard -T -- sh -s -- wait-boot' "$MOCK_INCUS_LOG" \
  || fail 'new VM storage restart did not wait for native boot completion'
MOCK_BOOT_AFTER_RESTART=0
printf 'ok: first VM storage restart waits past exec readiness before native IPv4 inspection\n'

for kind in container vm; do
  reset_creation
  MOCK_REBOOT=1 MOCK_POWER_STATE=RUNNING MOCK_BOOT_WAIT_EXIT=23
  rm -f "$MOCK_TMP_CHECK_FILE" "$MOCK_TMP_CHECK_FILE.power"
  if YARD_KIND="$kind" VM_FREE_PAGE_REPORTING=0 run_create; then
    fail "$kind storage restart accepted failed boot readiness"
  fi
  grep -Fq 'new yard boot did not complete after temporary storage restart' "$TMP/output" \
    || fail "$kind storage restart lost its boot failure diagnostic"
  [ "$(grep -c '^exec yard --project subyard -T -- sh -s -- check$' "$MOCK_INCUS_LOG")" = 1 ] \
    || fail "$kind checked storage after failed boot readiness"
done
MOCK_BOOT_WAIT_EXIT=0
reset_creation
MOCK_REBOOT=1 MOCK_CHANGED_UUID=1
rm -f "$MOCK_TMP_CHECK_FILE" "$MOCK_TMP_CHECK_FILE.power"
if YARD_KIND=vm VM_FREE_PAGE_REPORTING=0 run_create; then
  fail 'storage restart accepted a replacement instance identity'
fi
grep -Fq 'new yard identity changed before temporary storage boot' "$TMP/output" \
  || fail 'storage restart lost its identity refusal'
! grep -q '^stop ' "$MOCK_INCUS_LOG" || fail 'storage restart stopped a replacement instance'
MOCK_CHANGED_UUID=0
printf 'ok: new-yard storage restart refuses failed boot readiness and replaced instance identity\n'

# Incus can lose the QEMU restart of a new VM's first in-guest reboot and leave it
# STOPPED. Creation starts that new VM once more; a second loss, or a lost boot of an
# existing yard, refuses at once with the cause instead of waiting out the agent deadline.
export SUBYARD_INCUS_STOPPED_WINDOW=1
for lost in 1 2; do
  reset_creation
  MOCK_INCUS_DEVICES='' MOCK_REBOOT=1 MOCK_POWER_STATE=STOPPED
  rm -f "$MOCK_TMP_CHECK_FILE" "$MOCK_TMP_CHECK_FILE.power"
  printf '%s\n' "$lost" > "$MOCK_LOST_BOOTS_FILE"
  rc=0
  YARD_KIND=vm VM_FREE_PAGE_REPORTING=0 VM_PIN_IPV4=0 SUBYARD_INCUS_AGENT_WAIT_TIMEOUT=60 run_create || rc=$?
  grep -Fq "new VM 'yard' stopped during its first boot; starting it once more" "$TMP/output" \
    || fail "new VM with $lost lost boot(s) was not started again"
  if [ "$lost" = 1 ]; then
    [ "$rc" = 0 ] || fail 'new VM did not complete after one lost first boot'
    [ "$(grep -c '^start yard --project subyard$' "$MOCK_INCUS_LOG")" = 3 ] \
      || fail 'new VM restart did not use one extra guarded start before its storage boot'
  else
    [ "$rc" != 0 ] || fail 'new VM accepted a second lost first boot'
    grep -Fq "instance 'yard' stopped and is not booting" "$TMP/output" || fail 'second lost boot hid its cause'
    grep -Fq "rerun 'yard -Y test-yard init' to start it again" "$TMP/output" || fail 'second lost boot lacks its next step'
    [ "$(grep -c '^start yard --project subyard$' "$MOCK_INCUS_LOG")" = 2 ] || fail 'new VM was started more than once more'
  fi
done
reset_creation
printf '1\n' > "$MOCK_INSTANCE_FILE"
MOCK_INCUS_DEVICES='' MOCK_REBOOT=1 MOCK_POWER_STATE=STOPPED
rm -f "$MOCK_TMP_CHECK_FILE" "$MOCK_TMP_CHECK_FILE.power"
printf '1\n' > "$MOCK_LOST_BOOTS_FILE"
if YARD_KIND=vm VM_FREE_PAGE_REPORTING=0 VM_PIN_IPV4=0 SUBYARD_INCUS_AGENT_WAIT_TIMEOUT=60 run_create; then
  fail 'existing VM accepted a lost boot'
fi
[ "$(grep -c '^start yard --project subyard$' "$MOCK_INCUS_LOG")" = 1 ] || fail 'existing VM was restarted on its own'
grep -Fq "VM agent did not become ready for boot verification; instance 'yard' stopped and is not booting" "$TMP/output" \
  || fail 'existing VM lost boot hid its cause'
printf '0\n' > "$MOCK_LOST_BOOTS_FILE"
unset SUBYARD_INCUS_STOPPED_WINDOW
MOCK_REBOOT=0
printf 'ok: a new VM is started once more after a lost first boot; other lost boots refuse at once\n'

rm -f "$MOCK_TMP_CHECK_FILE" "$MOCK_TMP_CHECK_FILE.power"

(
  # shellcheck source=scripts/lib/instance-create.sh
  . "$ROOT/scripts/lib/instance-create.sh"
  while IFS='|' read -r expected error; do
    got=$(printf '%s\n' "$error" | subyard_image_metadata_cause)
    [ "$got" = "$expected" ] || fail "image metadata error classified as $got, not $expected: $error"
  done <<'EOF'
dns|Error: lookup images.example on 127.0.0.53:53: no such host
dns|Error: lookup images.example: Temporary failure in name resolution
dns|Error: lookup images.example on 10.0.0.2:53: server misbehaving
unknown|Error: no such host
timeout|Error: Get "https://images.example/streams": context deadline exceeded
timeout|Error: read tcp 10.0.0.1:1->10.0.0.2:443: i/o timeout
timeout|Error: net/http: TLS handshake timeout
connection|Error: dial tcp 10.0.0.2:443: connect: connection refused
connection|Error: read tcp: connection reset by peer
connection|Error: dial tcp [2001:db8::1]:443: connect: network is unreachable
interrupted|Error: Get "https://images.example/streams": unexpected EOF
server|Error: Unable to fetch https://images.example/streams: 502 Bad Gateway
server|Error: Unable to fetch https://images.example/streams: 503 SERVICE UNAVAILABLE
server|Error: Unable to fetch https://images.example/streams: 504 Gateway Timeout
unknown|Error: Unable to fetch https://images.example/streams: 500 Internal Server Error
unknown|Error: not authorized
unknown|
EOF
  timezone_etc="$TMP/timezone-etc"
  install -d -m 0700 "$timezone_etc"
  ! subyard_host_timezone "$timezone_etc" || fail 'missing timezone yielded a zone'
  for zone in '' UTC Etc/UTC 'Europe/../Berlin' 'Europe/Berlin; true'; do
    printf '%s\n' "$zone" > "$timezone_etc/timezone"
    ! subyard_host_timezone "$timezone_etc" || fail 'invalid or UTC timezone yielded a zone'
  done
  printf '  Asia/Kolkata\n' > "$timezone_etc/timezone"
  [ "$(subyard_host_timezone "$timezone_etc")" = Asia/Kolkata ] || fail 'timezone file was ignored'
  printf 'Asia/Kolkata\0junk' > "$timezone_etc/timezone"
  ! subyard_host_timezone "$timezone_etc" || fail 'timezone file with NUL was accepted'
  ln -s ../usr/share/zoneinfo/Europe/Berlin "$timezone_etc/localtime"
  [ "$(subyard_host_timezone "$timezone_etc")" = Europe/Berlin ] || fail 'localtime link was ignored'
  ln -sfnT ../usr/share/zoneinfo/right/Europe/Berlin "$timezone_etc/localtime"
  [ "$(subyard_host_timezone "$timezone_etc")" = right/Europe/Berlin ] || fail 'right timezone prefix was stripped'
  ln -sfnT /usr/share/zoneinfo/posix/Europe/Berlin "$timezone_etc/localtime"
  [ "$(subyard_host_timezone "$timezone_etc")" = Europe/Berlin ] || fail 'posix timezone prefix was kept'

  # Feed a real fixture symlink to the creation adapter without reading host timezone files.
  export MOCK_TIMEZONE_LINK="$timezone_etc/localtime"
  cat > "$TMP/bin/readlink" <<'MOCK'
#!/usr/bin/env bash
if [ "$*" = '-z -- /etc/localtime' ]; then
  exec /usr/bin/readlink -z -- "$MOCK_TIMEZONE_LINK"
fi
exec /usr/bin/readlink "$@"
MOCK
  chmod 0700 "$TMP/bin/readlink"
  reset_creation
  MOCK_TIMEZONE_EXIT=1 run_create
  [ "$(cat "$MOCK_TMP_CHECK_FILE.timezone")" = Europe/Berlin ] \
    || fail 'new yard did not receive the timezone argument'
  grep -Fq 'could not set the new yard timezone from the host' "$TMP/output" \
    || fail 'timezone failure did not warn'
  rm -f -- "$MOCK_TMP_CHECK_FILE.timezone"
  run_create
  [ ! -e "$MOCK_TMP_CHECK_FILE.timezone" ] || fail 'existing yard received a timezone command'
  rm -f -- "$TMP/bin/readlink"
)
printf 'ok: timezone detection and best-effort inheritance apply only to new yards\n'

# Consume the physical fixture's actual generated inputs through normal creation.
# The selected project has its own local catalog: a bare default-project cache
# alias must not replace the explicitly remote source for either guest kind.
(
  eval "$(sed -n '/^write_yard_config() {/,/^}/p' "$ROOT/dev/e2e/disk-tmp-acceptance.sh")"
  export STATE="$TMP/image-selection" name=fixture-input port=34567
  install -d -m 0700 "$SUBYARD_CONFIG_HOME/yards/$name"
  identity_bin="$TMP/identity-bin"
  install -d -m 0700 "$identity_bin"
  export MOCK_ACCOUNT_FILE="$TMP/fixture-account" MOCK_ACCOUNT_CALLS="$TMP/fixture-account-calls"
  install -m 0600 /dev/null "$MOCK_ACCOUNT_FILE"
  install -m 0600 /dev/null "$MOCK_ACCOUNT_CALLS"
  # Execute the real account boundary with generated settings. UID 1000 is
  # reserved, matching the cloud-image failure; no host account commands run.
  sed -n '/^# Groups + unprivileged/,/^# dev sudo/{ /^# dev sudo/!p; }' \
    "$ROOT/scripts/04-provision-subyard.sh" > "$TMP/provision-user.sh"
  cat > "$identity_bin/id" <<'MOCK'
#!/bin/sh
test "$*" = '-u dev' || exit 90
test -s "$MOCK_ACCOUNT_FILE" || exit 1
cat "$MOCK_ACCOUNT_FILE"
MOCK
  cat > "$identity_bin/useradd" <<'MOCK'
#!/bin/sh
test "$*" = '-u 1001 -m -s /bin/bash dev' || exit 1
echo "useradd $*" >> "$MOCK_ACCOUNT_CALLS"
echo 1001 > "$MOCK_ACCOUNT_FILE"
MOCK
  cat > "$identity_bin/groupadd" <<'MOCK'
#!/bin/sh
case "$*" in '-f yard'|'-f kvm') ;; *) exit 90 ;; esac
MOCK
  cat > "$identity_bin/usermod" <<'MOCK'
#!/bin/sh
test "$*" = '-aG yard,kvm,docker dev'
MOCK
  chmod 0700 "$identity_bin/"*
  for kind in container vm; do
    reset_creation
    MOCK_INCUS_DEVICES='' MOCK_REBOOT=0 MOCK_POWER_STATE=RUNNING
    write_yard_config
    set -a
    # shellcheck source=/dev/null
    . "$SUBYARD_CONFIG_HOME/yards/$name/config.env"
    set +a
    image_type=container
    [ "$kind" != vm ] || image_type=virtual-machine
    printf '[{"fingerprint":"%064d","type":"%s","aliases":[{"name":"debian/13/cloud"}]}]\n' \
      1 "$image_type" > "$MOCK_CATALOG_FILE"
    run_create
    grep -Fxq 'image list images: --project subyard --format=json' "$MOCK_INCUS_LOG" \
      || fail "$kind fixture did not query its explicit remote source"
    grep -Fq 'init images:debian/13/cloud yard --project subyard ' "$MOCK_INCUS_LOG" \
      || fail "$kind fixture image did not reach its selected isolated project"
    ! grep -Fq 'preferred image is absent' "$TMP/output" \
      || fail "$kind fixture relied on a default-project image alias"
    [ "$DEV_USER:$DEV_UID" = dev:1001 ] || fail "$kind fixture identity was not explicit"
    : > "$MOCK_ACCOUNT_FILE"
    : > "$MOCK_ACCOUNT_CALLS"
    for _ in 1 2; do
      PATH="$identity_bin:/usr/bin:/bin" bash -euo pipefail "$TMP/provision-user.sh" \
        > "$TMP/identity-output" 2>&1 || { cat "$TMP/identity-output" >&2; fail "$kind configured user did not provision"; }
      [ ! -s "$TMP/identity-output" ] || fail "$kind configured user drifted on repeat"
    done
    [ "$(cat "$MOCK_ACCOUNT_CALLS")" = 'useradd -u 1001 -m -s /bin/bash dev' ] \
      || fail "$kind generated identity did not reach native useradd exactly once"
    : > "$MOCK_ACCOUNT_FILE"
    if DEV_UID=1000 PATH="$identity_bin:/usr/bin:/bin" bash -euo pipefail "$TMP/provision-user.sh" \
        > "$TMP/identity-output" 2>&1; then
      fail "$kind native account fixture accepted the reserved image UID"
    fi
    grep -Fq 'uid 1000 is taken in the yard' "$TMP/identity-output" \
      || fail "$kind native account fixture lost the occupied-UID refusal"
  done
)
printf 'ok: physical fixture image inputs resolve remotely in the selected isolated project for both kinds\n'
printf 'ok: generated cloud fixture identity provisions and repeats through the native account boundary\n'
