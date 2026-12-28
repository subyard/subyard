#!/usr/bin/env bash
# Explicit resource limits converge on existing container and VM yards.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=tests/helpers/test-lib.sh
. "$ROOT/tests/helpers/test-lib.sh"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/subyard-create-limits.XXXXXX")"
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

# shellcheck source=tests/helpers/test-context.sh
. "$ROOT/tests/helpers/test-context.sh"
setup_test_context "$TMP"
export ASSUME_YES=1 SUBYARD_NO_AUDIT=1 SUBYARD_POWER_DESIRED=running
export PATH="$TMP/bin:$PATH"
export MOCK_STATE_DIR="$TMP/state" MOCK_INCUS_LOG="$TMP/incus.log"
export MOCK_STOP_EXIT=0 MOCK_LIMIT_SET_EXIT=0 MOCK_LIMIT_NOOP=0 MOCK_STATE_EXIT=0
export MOCK_DEVICE_LIST_PADDING=0
export MOCK_AGENT_READY_AFTER=1
export MOCK_AGENT_EXIT=0 MOCK_REPORTING_EXIT=0
export MOCK_VM_POLICY="$ROOT/scripts/lib-vm-page-reporting.sh"
export LIMITS_CPU=2 LIMITS_MEMORY=4GiB
# A test-vms client yard keeps its declared service route mount.
export SUBYARD_SERVICE_ROUTES=e2e/routes
install -d -m 0700 "$TMP/bin" "$MOCK_STATE_DIR"

cat > "$TMP/bin/systemctl" <<'MOCK'
#!/usr/bin/env bash
case "$*" in
  'is-active NetworkManager') printf 'inactive\n'; exit 3 ;;
  'show incus.service -p Environment --value') ;;
  *) exit 90 ;;
esac
MOCK
cat > "$TMP/bin/ip" <<'MOCK'
#!/usr/bin/env bash
[ "$*" = '-4 route show default' ] || exit 90
MOCK
cat > "$TMP/bin/dpkg" <<'MOCK'
#!/bin/sh
exit 0
MOCK
cat > "$TMP/bin/incus" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "$MOCK_INCUS_LOG"
case "${1:-} ${2:-} ${3:-}" in
  'info  ') ;;
  'query /1.0/projects ') printf '["/1.0/projects/subyard"]\n' ;;
  'query /1.0/storage-pools/default/volumes/custom?project=subyard ')
    printf '["/1.0/storage-pools/default/volumes/custom/yard-srv?project=subyard"]\n' ;;
  'query /1.0/instances/yard?project=subyard ')
    [ ! -e "$MOCK_STATE_DIR/devices-unreadable" ] || exit 1
    printf '{"devices":{"srv":{"type":"disk","pool":"default","source":"yard-srv","path":"/srv"},'
    printf '"subyard-e2e-routes":{"type":"disk","source":"%s/e2e/routes","path":"/var/lib/subyard/e2e-routes","readonly":"true"},' "$SUBYARD_HOME"
    printf '"eth0":{"type":"nic","network":"incusbr0","ipv4.address":"%s"}' "$(cat "$MOCK_STATE_DIR/ipv4-pin")"
    # Earlier releases attached kvm to every container yard; a profile adds yx-dev-kvm.
    [ ! -e "$MOCK_STATE_DIR/device-kvm" ] || printf ',"kvm":{"type":"unix-char","source":"/dev/kvm","path":"/dev/kvm","mode":"0660","gid":"992"}'
    [ ! -e "$MOCK_STATE_DIR/device-yx-dev-kvm" ] || printf ',"yx-dev-kvm":{"type":"unix-char","source":"/dev/kvm","path":"/dev/kvm","mode":"0666"}'
    if [ "$MOCK_DEVICE_LIST_PADDING" = 1 ]; then printf ',"fixture-device-%05d":{}' {1..10000}; fi
    printf '}}\n' ;;
  'config device set')
    [ "$5" = eth0 ] && [ "$6" = ipv4.address=10.80.0.10 ] || exit 90
    printf '10.80.0.10\n' > "$MOCK_STATE_DIR/ipv4-pin" ;;
  'config get yard')
    [ ! -e "$MOCK_STATE_DIR/config-unreadable" ] || exit 1
    case "$4" in
      limits.cpu | limits.memory) cat "$MOCK_STATE_DIR/$4" ;;
      security.nesting) printf 'true\n' ;;
      security.syscalls.intercept.bpf | security.syscalls.intercept.bpf.devices) ;;
      user.subyard.vm_cpu_weight) printf '%s\n' "${VM_CPU_WEIGHT:-}" ;;
      user.subyard.managed) printf 'true\n' ;;
      user.subyard.initialized) printf 'false\n' ;;
      user.subyard.ever_initialized) printf '%s\n' "${MOCK_EVER_INITIALIZED-true}" ;;
      user.subyard.disk_tmp) cat "$MOCK_STATE_DIR/disk-tmp" ;;
      volatile.uuid) printf '11111111-1111-1111-1111-111111111111\n' ;;
      raw.qemu.conf) cat "$MOCK_STATE_DIR/raw.qemu.conf" ;;
      raw.qemu*) ;;
      *) exit 90 ;;
    esac ;;
  'config set yard')
    case "$4" in
      limits.cpu | limits.memory)
        [ "$(cat "$MOCK_STATE_DIR/power")" = STOPPED ] || exit 91
        [ "$MOCK_LIMIT_SET_EXIT" = 0 ] || exit "$MOCK_LIMIT_SET_EXIT"
        [ "$MOCK_LIMIT_NOOP" = 1 ] || printf '%s\n' "$5" > "$MOCK_STATE_DIR/$4"
        ;;
      raw.qemu.conf)
        # Incus refuses raw.qemu.conf changes while a VM runs.
        [ "$(cat "$MOCK_STATE_DIR/power")" = STOPPED ] || exit 91
        printf '%s\n' "$5" > "$MOCK_STATE_DIR/raw.qemu.conf" ;;
      user.subyard.disk_tmp) printf '%s\n' "$5" > "$MOCK_STATE_DIR/disk-tmp" ;;
      *) exit 90 ;;
    esac ;;
  'config unset yard') ;;
  'config device remove')
    case "$5" in
      subyard-e2e-routes) ;;
      kvm)
        [ ! -e "$MOCK_STATE_DIR/fail-kvm-remove" ] || { rm "$MOCK_STATE_DIR/fail-kvm-remove"; exit 1; }
        rm "$MOCK_STATE_DIR/device-$5" ;;
      yx-dev-kvm) rm "$MOCK_STATE_DIR/device-$5" ;;
      *) exit 90 ;;
    esac ;;
  'config device add')
    [ "$5" = yx-dev-kvm ] && [ "$6" = unix-char ] && [ ! -e "$MOCK_STATE_DIR/device-$5" ] || exit 90
    : > "$MOCK_STATE_DIR/device-$5" ;;
  'profile get default') [ "$4" != raw.qemu.conf ] || printf '%s' "${MOCK_PROFILE_RAW:-}" ;;
  'exec yard --project')
    case "$*" in
      *' -- true')
        printf '200\n' > "$MOCK_STATE_DIR/qemu-pid"
        attempts="$(cat "$MOCK_STATE_DIR/agent-attempts")"
        attempts=$((attempts + 1))
        printf '%s\n' "$attempts" > "$MOCK_STATE_DIR/agent-attempts"
        [ "$MOCK_AGENT_EXIT" = 0 ] || exit "$MOCK_AGENT_EXIT"
        [ "$attempts" -ge "$MOCK_AGENT_READY_AFTER" ]
        ;;
      *'/virtio_balloon/'*) printf '000001\n' ;;
      *'systemd-tmpfiles --create'*) cat >/dev/null; exit "$MOCK_REPORTING_EXIT" ;;
      *'rule-missing-or-unsafe'*) printf 'ready\n' ;;
      *'sh -s -- check')
        cat >/dev/null
        # A first boot has a memory-backed /tmp until the yard restarts.
        [ ! -e "$MOCK_STATE_DIR/memory-tmp" ] || grep -q '^stop ' "$MOCK_INCUS_LOG" || exit 10 ;;
      *'sh -s -- apply' | *'sh -s -- wait-boot') cat >/dev/null ;;
      */usr/share/zoneinfo/*) ;;
      *'ip -4 -o address show'*) printf '2: eth0    inet 10.80.0.10/24 brd 10.80.0.255 scope global eth0\n' ;;
      *) exit 90 ;;
    esac ;;
  'list yard --project') printf 'yard,'; cat "$MOCK_STATE_DIR/power"; exit "$MOCK_STATE_EXIT" ;;
  'stop yard --project')
    [ "$MOCK_STOP_EXIT" = 0 ] || exit "$MOCK_STOP_EXIT"
    printf 'STOPPED\n' > "$MOCK_STATE_DIR/power" ;;
  'start yard --project') printf 'RUNNING\n' > "$MOCK_STATE_DIR/power" ;;
  *) printf 'unexpected incus call: %s\n' "$*" >&2; exit 90 ;;
esac
MOCK
# The engine's product start policy: a stopped VM receives the headless form of
# its owner value before Incus starts it.
cat > "$TMP/bin/dispatcher" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "$MOCK_STATE_DIR/dispatcher.log"
case "$#:${1:-} ${2:-} ${3:-}" in
  '3:_publications subyard yard') exit 0 ;;
  '4:_vm-start-policy subyard yard')
    [ "$(cat "$MOCK_STATE_DIR/power")" = STOPPED ] || exit 0
    source "$MOCK_VM_POLICY"
    current="$(cat "$MOCK_STATE_DIR/raw.qemu.conf")"
    vm_raw_qemu_owner_conf "$current" || exit 0
    VM_FREE_PAGE_REPORTING=0 vm_raw_qemu_target "$current" > "$MOCK_STATE_DIR/raw.qemu.conf" ;;
  '5:_vm-cpu apply subyard')
    [ "$4" = yard ] || exit 90
    pid="$(cat "$MOCK_STATE_DIR/qemu-pid")"
    [ "$pid" != 200 ] || [ "$MOCK_CPU_REAPPLY_EXIT" = 0 ] || exit "$MOCK_CPU_REAPPLY_EXIT"
    printf '%s\n' "$pid" > "$MOCK_STATE_DIR/cpu-applied-pid" ;;
  *) exit 90 ;;
esac
MOCK
chmod 0700 "$TMP/bin/"{systemctl,ip,dpkg,incus,dispatcher}
export SUBYARD_DISPATCHER_PATH="$TMP/bin/dispatcher" MOCK_CPU_REAPPLY_EXIT=0

reset_state() {
  printf '%s\n' "$1" > "$MOCK_STATE_DIR/power"
  printf '%s\n' "$2" > "$MOCK_STATE_DIR/limits.cpu"
  printf '%s\n' "$3" > "$MOCK_STATE_DIR/limits.memory"
  printf '0\n' > "$MOCK_STATE_DIR/agent-attempts"
  : > "$MOCK_STATE_DIR/ipv4-pin"
  : > "$MOCK_STATE_DIR/disk-tmp"
  # A converged VM already carries the owner device policy.
  if [ "${VM_FREE_PAGE_REPORTING:-0}" = 1 ]; then
    printf '[device "qemu_gpu"]\n[device "qemu_balloon"]\nfree-page-reporting = "on"\n'
  else
    printf '[device "qemu_gpu"]\n'
  fi > "$MOCK_STATE_DIR/raw.qemu.conf"
  : > "$MOCK_INCUS_LOG"
}
run_create() {
  bash "$ROOT/scripts/03-create-subyard.sh" --yes > "$TMP/output" 2>&1
}
assert_limits() {
  [ "$(cat "$MOCK_STATE_DIR/limits.cpu")" = "$1" ] || fail "$YARD_KIND CPU limit did not converge"
  [ "$(cat "$MOCK_STATE_DIR/limits.memory")" = "$2" ] || fail "$YARD_KIND memory limit did not converge"
}
assert_no_limit_writes() {
  ! grep -Eq '^config (set|unset) yard limits\.' "$MOCK_INCUS_LOG" \
    || fail "$YARD_KIND wrote limits unnecessarily"
}

for YARD_KIND in container vm; do
  reset_state RUNNING 1 2GiB
  run_create
  assert_limits 2 4GiB
  ! grep -Eq '^(image list |init )' "$MOCK_INCUS_LOG" || fail "$YARD_KIND looked up an image for an existing instance"
  [ "$(grep -c '^stop ' "$MOCK_INCUS_LOG")" = 1 ] || fail "$YARD_KIND did not stop once before applying limits"
  [ "$(grep -c '^start ' "$MOCK_INCUS_LOG")" = 1 ] || fail "$YARD_KIND did not restore running power"

  : > "$MOCK_INCUS_LOG"
  run_create
  assert_no_limit_writes
  ! grep -Eq '^(start|stop) ' "$MOCK_INCUS_LOG" || fail "$YARD_KIND restarted an already matching yard"
  ! grep -Eq '^config device (add|remove) ' "$MOCK_INCUS_LOG" || fail "$YARD_KIND remounted a declared route"
  # A yard whose profiles no longer use the service loses its route mount.
  : > "$MOCK_INCUS_LOG"
  SUBYARD_SERVICE_ROUTES='' run_create
  grep -Fxq 'config device remove yard subyard-e2e-routes --project subyard' "$MOCK_INCUS_LOG" \
    || fail "$YARD_KIND kept an undeclared service route"
  # A container drops it while running; a VM only while stopped.
  if [ "$YARD_KIND" = vm ]; then
    [ "$(grep -c '^stop ' "$MOCK_INCUS_LOG")" = 1 ] || fail 'VM removed a route mount while running'
  else
    ! grep -q '^stop ' "$MOCK_INCUS_LOG" || fail 'container stopped to remove a route mount'
  fi

  # Only an instance whose init never finished gets the first boot of a new yard, also when that
  # init was interrupted after it had started the yard. A finished first boot is not repeated.
  ! grep -Fq 'sh -s -- apply' "$MOCK_INCUS_LOG" || fail "$YARD_KIND treated a finished yard as a new one"
  : > "$MOCK_INCUS_LOG"
  MOCK_EVER_INITIALIZED='' run_create
  grep -Fq 'sh -s -- apply' "$MOCK_INCUS_LOG" || fail "$YARD_KIND left the first boot of a new yard unfinished"
  [ "$(cat "$MOCK_STATE_DIR/disk-tmp")" = v1 ] || fail "$YARD_KIND did not record the finished first boot"
  : > "$MOCK_INCUS_LOG"
  MOCK_EVER_INITIALIZED='' run_create
  ! grep -Eq '^(start|stop) |sh -s -- apply' "$MOCK_INCUS_LOG" || fail "$YARD_KIND repeated a finished first boot"
  : > "$MOCK_STATE_DIR/disk-tmp"
  : > "$MOCK_STATE_DIR/memory-tmp"
  : > "$MOCK_INCUS_LOG"
  MOCK_EVER_INITIALIZED='' run_create
  rm "$MOCK_STATE_DIR/memory-tmp"
  [ "$(grep -c '^stop ' "$MOCK_INCUS_LOG")" = 1 ] || fail "$YARD_KIND kept the memory-backed /tmp of an interrupted first boot"

  # Core attaches /dev/kvm only for nested VMs: a running container yard detaches an earlier
  # release's kvm device live and re-attaches the declared profile device with its own settings.
  if [ "$YARD_KIND" = container ]; then
    : > "$MOCK_STATE_DIR/device-kvm"
    : > "$MOCK_STATE_DIR/device-yx-dev-kvm"
    : > "$MOCK_INCUS_LOG"
    run_create
    [ ! -e "$MOCK_STATE_DIR/device-kvm" ] && [ -e "$MOCK_STATE_DIR/device-yx-dev-kvm" ] \
      || fail 'container kept the undeclared core kvm device or lost the profile device'
    # The profile device goes first, so no interruption leaves it on the core device's node.
    [ "$(grep -E '^config device (add|remove) ' "$MOCK_INCUS_LOG")" = "$(printf '%s\n' \
      'config device remove yard yx-dev-kvm --project subyard' \
      'config device remove yard kvm --project subyard' \
      'config device add yard yx-dev-kvm unix-char --project subyard source=/dev/kvm path=/dev/kvm mode=0666')" ] \
      || fail 'kvm devices were not detached profile-first and re-attached with exact settings'
    ! grep -q '^stop ' "$MOCK_INCUS_LOG" || fail 'container stopped to detach kvm'
    : > "$MOCK_INCUS_LOG"
    run_create
    ! grep -Eq '^config device (add|remove) ' "$MOCK_INCUS_LOG" || fail 'converged kvm devices were changed'
    # Interrupted before kvm went: the profile device is missing and kvm remains, so the
    # instance stage repeats and the extras stage re-attaches the profile device.
    : > "$MOCK_STATE_DIR/device-kvm"
    : > "$MOCK_STATE_DIR/fail-kvm-remove"
    ! run_create || fail 'a failed kvm detach was not reported'
    [ -e "$MOCK_STATE_DIR/device-kvm" ] && [ ! -e "$MOCK_STATE_DIR/device-yx-dev-kvm" ] \
      || fail 'interrupted detach did not leave kvm for the repeated stage'
    run_create
    [ ! -e "$MOCK_STATE_DIR/device-kvm" ] || fail 'repeated stage kept the core kvm device'
  fi

  # An unreadable device map stops the stage before any device is added or removed.
  touch "$MOCK_STATE_DIR/devices-unreadable"
  : > "$MOCK_INCUS_LOG"
  if run_create; then fail "$YARD_KIND took an unreadable device map for no devices"; fi
  ! grep -Eq '^config device (add|remove) ' "$MOCK_INCUS_LOG" || fail "$YARD_KIND changed devices after a failed read"
  rm "$MOCK_STATE_DIR/devices-unreadable"

  # Neither does an unreadable setting stop a running yard as a changed one.
  reset_state RUNNING 2 4GiB
  touch "$MOCK_STATE_DIR/config-unreadable"
  if run_create; then fail "$YARD_KIND took an unreadable setting for an unset one"; fi
  [ "$(cat "$MOCK_STATE_DIR/power")" = RUNNING ] || fail "$YARD_KIND stopped the yard after a failed read"
  rm "$MOCK_STATE_DIR/config-unreadable"

  # Change one limit without rewriting the matching one.
  reset_state RUNNING 1 4GiB
  run_create
  assert_limits 2 4GiB
  ! grep -q '^config set yard limits.memory ' "$MOCK_INCUS_LOG" || fail "$YARD_KIND rewrote matching memory"

  # The instance stage temporarily boots an intentionally stopped yard for later
  # provisioning. Finalization uses the same reconcile stop to restore its intent.
  SUBYARD_POWER_DESIRED=stopped
  reset_state STOPPED 1 2GiB
  run_create
  assert_limits 2 4GiB
  ! grep -q '^stop ' "$MOCK_INCUS_LOG" || fail "$YARD_KIND tried to stop an already stopped yard"
  bash "$ROOT/scripts/lifecycle-guard.sh" stop --reconcile > "$TMP/output" 2>&1
  [ "$(cat "$MOCK_STATE_DIR/power")" = STOPPED ] || fail "$YARD_KIND failed to restore stopped intent"
  SUBYARD_POWER_DESIRED=running

  # Empty and absent settings must leave existing (including inherited) values.
  reset_state RUNNING 3 6GiB
  LIMITS_CPU='' LIMITS_MEMORY='' run_create
  assert_limits 3 6GiB
  assert_no_limit_writes
  ! grep -Eq '^(start|stop) ' "$MOCK_INCUS_LOG" || fail "$YARD_KIND restarted for empty limits"
  (unset LIMITS_CPU LIMITS_MEMORY; run_create)
  assert_limits 3 6GiB
  assert_no_limit_writes

  # A failed lifecycle guard must abort before either limit is written.
  reset_state RUNNING 1 2GiB
  MOCK_STOP_EXIT=1
  if run_create; then fail "$YARD_KIND accepted a failed guarded stop"; fi
  assert_limits 1 2GiB
  assert_no_limit_writes
  MOCK_STOP_EXIT=0

  for state in STOPPED UNKNOWN; do
    reset_state "$state" 1 2GiB
    [ "$state" != STOPPED ] || MOCK_STATE_EXIT=1
    if run_create; then fail "$YARD_KIND accepted unreadable or unknown power state"; fi
    assert_limits 1 2GiB
    assert_no_limit_writes
    MOCK_STATE_EXIT=0
  done

  reset_state STOPPED 1 2GiB
  MOCK_LIMIT_SET_EXIT=1
  if run_create; then fail "$YARD_KIND accepted a failed limit write"; fi
  assert_limits 1 2GiB
  ! grep -q '^start ' "$MOCK_INCUS_LOG" || fail "$YARD_KIND booted after a failed limit write"
  MOCK_LIMIT_SET_EXIT=0

  reset_state STOPPED 1 2GiB
  MOCK_LIMIT_NOOP=1
  if run_create; then fail "$YARD_KIND accepted a nonconverged limit write"; fi
  assert_limits 1 2GiB
  ! grep -q '^start ' "$MOCK_INCUS_LOG" || fail "$YARD_KIND booted with nonconverged limits"
  MOCK_LIMIT_NOOP=0
done

# A long device list must not report an attached volume as missing when the
# producer is still writing after its first matching device.
reset_state RUNNING 2 4GiB
MOCK_DEVICE_LIST_PADDING=1
run_create
assert_no_limit_writes
! grep -Eq '^config device (add|remove) ' "$MOCK_INCUS_LOG" \
  || fail 'complete device-list inspection mutated an already attached device'

# Profile IPv4 pinning runs after this stage and needs the booted guest's NIC state,
# including when Free Page Reporting is disabled.
reset_state STOPPED 2 4GiB
YARD_KIND=vm VM_PIN_IPV4=1 VM_FREE_PAGE_REPORTING=0 MOCK_AGENT_READY_AFTER=2 run_create
[ "$(cat "$MOCK_STATE_DIR/agent-attempts")" = 2 ] \
  || fail 'VM IPv4 pinning stage completed before its agent was ready'
grep -Fq 'Phase 2 (instance) done.' "$TMP/output" || fail 'ready pinned VM did not complete'
reset_state STOPPED 2 4GiB
if YARD_KIND=vm VM_PIN_IPV4=1 VM_FREE_PAGE_REPORTING=0 MOCK_AGENT_READY_AFTER=9999 \
  SUBYARD_INCUS_AGENT_WAIT_TIMEOUT=1 run_create; then
  fail 'VM IPv4 pinning stage accepted an unavailable guest agent'
fi
grep -Fq 'VM agent did not become ready' "$TMP/output" || fail 'missing VM agent lost its diagnostic'
! grep -Fq 'Phase 2 (instance) done.' "$TMP/output" || fail 'failed pinned VM reported completion'

# Ordinary VMs reserve once in the instance stage; consumers never repin.
reset_state STOPPED 2 4GiB
YARD_KIND=vm VM_PIN_IPV4=0 VM_FREE_PAGE_REPORTING=0 run_create
[ "$(cat "$MOCK_STATE_DIR/ipv4-pin")" = 10.80.0.10 ] || fail 'ordinary VM was not pinned'
: > "$MOCK_INCUS_LOG"
YARD_KIND=vm VM_PIN_IPV4=0 VM_FREE_PAGE_REPORTING=0 run_create
! grep -q '^config device set yard eth0' "$MOCK_INCUS_LOG" || fail 'ordinary VM was repinned'
printf '10.80.0.11\n' > "$MOCK_STATE_DIR/ipv4-pin"
: > "$MOCK_INCUS_LOG"
if YARD_KIND=vm VM_PIN_IPV4=0 VM_FREE_PAGE_REPORTING=0 run_create; then
  fail 'divergent VM pin accepted'
fi
! grep -q '^config device set yard eth0' "$MOCK_INCUS_LOG" || fail 'divergent VM pin replaced'
# Cloud-image seeding replaces QEMU before the agent becomes ready. Both init
# and explicit start must apply CPU scheduling to that replacement process.
cat > "$TMP/bin/qemu-system-x86_64" <<'MOCK'
#!/usr/bin/env bash
case "$*" in
  --version) printf 'QEMU emulator version 8.2.0\n' ;;
  '-device virtio-balloon-pci,help') printf 'free-page-reporting\n' ;;
  *) exit 90 ;;
esac
MOCK
chmod 0700 "$TMP/bin/qemu-system-x86_64"
run_start() { bash "$ROOT/scripts/lifecycle-guard.sh" start > "$TMP/output" 2>&1; }

# A VM created by an earlier release keeps the emulated display. Init leaves a
# running VM untouched and the next product start writes the headless value
# first; a stopped VM receives it from init itself. Only an explicit reporting
# opt-in restarts a running VM. A foreign override refuses before any change.
headless='[device "qemu_gpu"]'
reporting_only=$'[device "qemu_balloon"]\nfree-page-reporting = "on"'
# Hard cleanup recreates through the same production instance stage, retaining
# the reporting-only form; admitted creation uses the current headless form.
for preserve in 0 1; do
  for reporting in 0 1; do
    reset_state STOPPED 2 4GiB
    : > "$MOCK_STATE_DIR/raw.qemu.conf"
    YARD_KIND=vm VM_FREE_PAGE_REPORTING=$reporting SUBYARD_PRESERVE_VM_REPORTING=$preserve run_create \
      || fail 'recreation policy rendering failed'
    want="$headless"
    if [ "$reporting" = 1 ]; then
      want="$reporting_only"
      [ "$preserve" = 1 ] || want="$headless"$'\n'"$reporting_only"
    fi
    [ "$(cat "$MOCK_STATE_DIR/raw.qemu.conf")" = "$want" ] || fail 'recreation wrote an incompatible VM policy'
  done
done
for reporting in 0 1; do
  for previous in '' "$reporting_only"; do
    case "$reporting:$previous" in
      1:) want="$headless"$'\n'"$reporting_only" restart=1 ;;
      *:) want="$headless" restart=0 ;;
      *) want="$headless"$'\n'"$reporting_only" restart=0 ;;
    esac
    VM_FREE_PAGE_REPORTING=$reporting reset_state RUNNING 2 4GiB
    printf '%s' "$previous" > "$MOCK_STATE_DIR/raw.qemu.conf"
    YARD_KIND=vm VM_FREE_PAGE_REPORTING=$reporting run_create \
      || fail "running VM device policy failed from '$previous' (reporting $reporting)"
    if [ "$restart" = 1 ]; then
      [ "$(cat "$MOCK_STATE_DIR/raw.qemu.conf")" = "$want" ] || fail 'reporting opt-in did not set its policy'
      [ "$(grep -c '^stop ' "$MOCK_INCUS_LOG")" = 1 ] && [ "$(grep -c '^start ' "$MOCK_INCUS_LOG")" = 1 ] \
        || fail 'reporting opt-in did not keep its guarded restart'
      continue
    fi
    [ "$(cat "$MOCK_STATE_DIR/raw.qemu.conf")" = "$previous" ] || fail 'init changed the policy of a running VM'
    ! grep -Eq '^(start|stop|config set yard raw)' "$MOCK_INCUS_LOG" || fail 'init restarted a running VM for its display'
    YARD_KIND=vm VM_FREE_PAGE_REPORTING=$reporting bash "$ROOT/scripts/lifecycle-guard.sh" stop --reconcile > "$TMP/output" 2>&1
    : > "$MOCK_STATE_DIR/dispatcher.log"
    YARD_KIND=vm VM_FREE_PAGE_REPORTING=$reporting run_start || fail 'VM start failed'
    grep -Fxq '_vm-start-policy subyard yard ' "$MOCK_STATE_DIR/dispatcher.log" || fail 'VM start skipped its device policy'
    [ "$(cat "$MOCK_STATE_DIR/raw.qemu.conf")" = "$want" ] || fail 'next VM start kept the emulated display'

    VM_FREE_PAGE_REPORTING=$reporting reset_state STOPPED 2 4GiB
    printf '%s' "$previous" > "$MOCK_STATE_DIR/raw.qemu.conf"
    YARD_KIND=vm VM_FREE_PAGE_REPORTING=$reporting run_create || fail 'stopped VM device policy failed'
    [ "$(cat "$MOCK_STATE_DIR/raw.qemu.conf")" = "$want" ] || fail 'init did not write the policy of a stopped VM'
    grep -q '^config set yard raw.qemu.conf ' "$MOCK_INCUS_LOG" || fail 'init left the stopped VM to its start'
    ! grep -q '^stop ' "$MOCK_INCUS_LOG" || fail 'init stopped an already stopped VM'
  done
done
reset_state RUNNING 2 4GiB
printf '[device "qemu_gpu"]\ndriver = "virtio-vga"\n' > "$MOCK_STATE_DIR/raw.qemu.conf"
if YARD_KIND=vm VM_FREE_PAGE_REPORTING=0 run_create; then fail 'foreign VM raw QEMU override accepted'; fi
grep -Fq 'VM has conflicting raw QEMU configuration' "$TMP/output" || fail 'foreign override lost its diagnostic'
! grep -Eq '^(stop|config set yard)' "$MOCK_INCUS_LOG" || fail 'foreign override changed the VM'
# An inherited profile value and the instance override are reported together.
if MOCK_PROFILE_RAW='[device "foreign"]' YARD_KIND=vm VM_FREE_PAGE_REPORTING=0 run_create; then fail 'inherited raw QEMU configuration accepted'; fi
grep -Fq 'VM profile has raw QEMU configuration; VM has conflicting raw QEMU configuration' "$TMP/output" \
  || fail 'raw QEMU preflight dropped an independent finding'
if MOCK_STATE_EXIT=1 MOCK_PROFILE_RAW='[device "foreign"]' YARD_KIND=vm VM_FREE_PAGE_REPORTING=0 run_create; then fail 'unreadable VM state accepted'; fi
grep -Fq "VM profile has raw QEMU configuration; could not read the state of yard instance 'yard'" "$TMP/output" \
  || fail 'an unreadable state hid the refusals found before it'
# A VM start without the engine refuses instead of booting unconfigured.
reset_state STOPPED 2 4GiB
if YARD_KIND=vm SUBYARD_DISPATCHER_PATH='' run_start; then fail 'VM start without its device policy engine was accepted'; fi
grep -Fq 'VM start policy engine is unavailable' "$TMP/output" || fail 'missing start policy engine lost its diagnostic'
! grep -q '^start ' "$MOCK_INCUS_LOG" || fail 'VM started without its device policy'

export VM_CPU_WEIGHT=1000 VM_FREE_PAGE_REPORTING=1 MOCK_CPU_REAPPLY_EXIT=0
for operation in run_create run_start; do
  for MOCK_CPU_REAPPLY_EXIT in 0 1; do
    reset_state STOPPED 2 4GiB
    printf '100\n' > "$MOCK_STATE_DIR/qemu-pid"
    if [ "$MOCK_CPU_REAPPLY_EXIT" = 0 ]; then
      "$operation" || fail "$operation failed after cloud-image reboot"
      [ "$(cat "$MOCK_STATE_DIR/cpu-applied-pid")" = 200 ] \
        || fail "$operation left replacement QEMU outside its CPU scope"
      [ "$(cat "$MOCK_STATE_DIR/power")" = RUNNING ] || fail "$operation did not leave the VM running"
      ! grep -q '^stop ' "$MOCK_INCUS_LOG" || fail "$operation stopped a successfully scoped VM"
    else
      if "$operation"; then fail "$operation accepted failed replacement CPU scheduling"; fi
      [ "$(cat "$MOCK_STATE_DIR/power")" = STOPPED ] || fail "$operation did not stop fail-closed"
    fi
    [ "$(grep -c '^start ' "$MOCK_INCUS_LOG")" = 1 ] || fail "$operation restarted the ready VM"
  done
done

# A failed agent must not leave replacement QEMU running without its CPU scope.
# Reporting preparation runs only after that scope has converged.
export SUBYARD_INCUS_AGENT_WAIT_TIMEOUT=1
MOCK_CPU_REAPPLY_EXIT=0
for operation in run_create run_start; do
  for fault in agent stop-refusal unweighted reporting; do
    [ "$fault:$operation" != reporting:run_start ] || continue
    VM_CPU_WEIGHT=1000 MOCK_AGENT_EXIT=0 MOCK_REPORTING_EXIT=0 MOCK_STOP_EXIT=0
    case "$fault" in
      agent) MOCK_AGENT_EXIT=1 ;;
      stop-refusal) MOCK_AGENT_EXIT=1 MOCK_STOP_EXIT=1 ;;
      unweighted) MOCK_AGENT_EXIT=1 VM_CPU_WEIGHT='' ;;
      reporting) MOCK_REPORTING_EXIT=1 ;;
    esac
    reset_state STOPPED 2 4GiB
    printf '100\n' > "$MOCK_STATE_DIR/qemu-pid"
    : > "$MOCK_STATE_DIR/cpu-applied-pid"
    if "$operation"; then fail "$operation accepted $fault guest failure"; fi
    diagnostic='agent did not become ready'
    [ "$fault" != reporting ] || diagnostic='VM Free Page Reporting guest configuration failed'
    grep -Fq "$diagnostic" "$TMP/output" || fail "$operation lost its $fault diagnostic"
    case "$fault" in
      agent)
        [ "$(cat "$MOCK_STATE_DIR/power")" = STOPPED ] || fail "$operation left unscoped QEMU running"
        grep -Fxq 'stop yard --project subyard --force' "$MOCK_INCUS_LOG" \
          || fail "$operation did not stop the exact VM fail-closed"
        ;;
      stop-refusal)
        [ "$(cat "$MOCK_STATE_DIR/power")" = RUNNING ] || fail 'stop refusal fixture did not retain the VM'
        grep -Fq 'FAILED to stop subyard/yard' "$TMP/output" || fail "$operation hid its failed stop"
        ;;
      unweighted|reporting)
        [ "$(cat "$MOCK_STATE_DIR/power")" = RUNNING ] || fail "$operation unexpectedly stopped $fault VM"
        ! grep -q '^stop ' "$MOCK_INCUS_LOG" || fail "$operation attempted an unnecessary stop"
        if [ "$fault" = reporting ]; then
          [ "$(cat "$MOCK_STATE_DIR/cpu-applied-pid")" = 200 ] || fail 'reporting failure left QEMU unscoped'
        fi
        ;;
    esac
    [ "$(grep -c '^start ' "$MOCK_INCUS_LOG")" = 1 ] || fail "$operation restarted the failed VM"
  done
done
VM_CPU_WEIGHT=1000 MOCK_AGENT_EXIT=0 MOCK_REPORTING_EXIT=0 MOCK_STOP_EXIT=0

VM_FREE_PAGE_REPORTING=0 MOCK_CPU_REAPPLY_EXIT=0
reset_state STOPPED 2 4GiB
printf '100\n' > "$MOCK_STATE_DIR/qemu-pid"
run_create
[ "$(cat "$MOCK_STATE_DIR/cpu-applied-pid")" = 200 ] \
  || fail 'CPU-only init did not wait for the replacement QEMU process'

printf 'ok: existing container and VM limits converge safely and preserve empty settings\n'
printf 'ok: VM IPv4 pinning waits for the guest agent and rejects readiness timeout\n'
printf 'ok: VM yards become headless at their next start without a restart and refuse foreign raw QEMU overrides\n'
