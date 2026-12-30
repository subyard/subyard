#!/usr/bin/env bash
# Real Android profile acceptance in one marker-owned E2E VM.
set -euo pipefail

lane=full
if [ "$#" -eq 2 ] && [ "$1" = --lane ]; then
  lane="$2"
elif [ "$#" -ne 0 ]; then
  printf 'usage: android-pool-runtime.sh [--lane full|skills|diagnostics|projects|recovery|viewer|viewer-native-debug|sdk-images|memory-budget|memory-lease|gradle|share|share-vm]\n' >&2
  exit 2
fi
case "$lane" in full|skills|diagnostics|projects|recovery|viewer|viewer-native-debug|sdk-images|memory-budget|memory-lease|gradle|share|share-vm) ;; *) printf 'invalid Android test lane\n' >&2; exit 2 ;; esac

[ "${SUBYARD_E2E_VM:-}" = 1 ] || { printf 'android-pool-runtime: requires VM1\n' >&2; exit 1; }
[ -r /run/subyard-e2e-lease.json ] || { printf 'android-pool-runtime: missing E2E lease guard\n' >&2; exit 1; }
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../../.." && pwd)"
# shellcheck source=config/profiles/android/tests/e2e/android-candidate.sh
. "$root/config/profiles/android/tests/e2e/android-candidate.sh"
# shellcheck source=config/profiles/android/tests/e2e/android-failure-capture.sh
. "$root/config/profiles/android/tests/e2e/android-failure-capture.sh"
# shellcheck source=dev/e2e/lib-yard-state-quiesce.sh
. "$root/dev/e2e/lib-yard-state-quiesce.sh"
YARD_BIN="$root/.build/yard"
unset YARD_ENGINE_PATH
for command in go incus sudo timeout; do command -v "$command" >/dev/null || exit 1; done
sudo -n true
if [ "$lane" = skills ]; then
  free_bytes="$(df -B1 --output=avail /var/tmp | tail -n 1)"
  [ "$free_bytes" -ge 15032385536 ] || { printf 'skill fixture needs 14 GiB free disk\n' >&2; exit 2; }
  available_kib="$(awk '/^MemAvailable:/ {print $2}' /proc/meminfo)"
  [ "$available_kib" -ge 2097152 ] || { printf 'skill fixture needs 2 GiB available RAM\n' >&2; exit 2; }
  printf 'skills_fixture_capacity=PASS emulator_allocation=none\n'
fi
hold_seconds="${ANDROID_DIAGNOSTIC_HOLD_SECONDS:-0}"
[[ "$hold_seconds" =~ ^[0-9]+$ ]] || { printf 'ANDROID_DIAGNOSTIC_HOLD_SECONDS must be an integer\n' >&2; exit 1; }
hold_seconds=$((10#$hold_seconds))
[ "$hold_seconds" -le 1200 ] || { printf 'ANDROID_DIAGNOSTIC_HOLD_SECONDS must be <= 1200\n' >&2; exit 1; }
state="$(mktemp -d /var/tmp/subyard-android-pool-runtime.XXXXXX)"
printf '%s\n' subyard-android-pool-runtime-v1 > "$state/.marker"
token="$(printf '%s' "${state##*.}" | tr '[:upper:]' '[:lower:]')"; YARD_NAME="android-e2e-$token"
export SUBYARD_OPERATOR_HOME="$state/operator-home" SUBYARD_CONFIG_HOME="$state/config" SUBYARD_HOME="$state/data"
export STORAGE_PATH="$HOME/.cache/subyard-e2e-platform/incus/incus/storage" SUBYARD_NO_AUDIT=1 SUBYARD_KEYS_SYSTEMD_SKIP_ENABLE=1 MIN_DISK_GIB=1
# Migration reloads settings, so isolate their defaults through the operator home.
unset SUBYARD_KEYS_SYSTEMD_DIR
install -d -m 0700 "$SUBYARD_OPERATOR_HOME"
incus() {
  if [ -S /var/lib/incus/unix.socket ] && [ ! -w /var/lib/incus/unix.socket ]; then
    sudo -n /usr/bin/incus "$@"
  else
    /usr/bin/incus "$@"
  fi
}
yard() {
  android_candidate_command "$YARD_BIN" -Y "$YARD_NAME" "$@"
}
# shellcheck source=config/profiles/android/tests/e2e/android-pool-phases.sh
. "$root/config/profiles/android/tests/e2e/android-pool-phases.sh"
# Used by the sourced phase recorder.
# shellcheck disable=SC2034
android_fixture=runtime
android_phase_begin setup
project=''
instance=''
monitor_pid=''
monitor_stop=''
console_dropin=''
definition_checksum=''
sdk_pool=''
sdk_volume=''
sdk_api=''
init_attempted=0
monitor_host_stop="$state/monitor-stop"
incus_binary=(/usr/bin/incus)
android_start_monitor() {
  local args=()
  [ "$lane" != gradle ] || args=(--host-only)
  monitor_stop="/run/subyard-e2e-android-monitor-$token.stop"
  monitor_log="$state/first-boot-monitor.log"
  incus_binary=(/usr/bin/incus)
  if [ -S /var/lib/incus/unix.socket ] && [ ! -w /var/lib/incus/unix.socket ]; then
    incus_binary=(sudo -n /usr/bin/incus)
  fi
  (
    monitor_deadline=$(( $(android_phase_now) + 9000 ))
    last_monitor_status=''
    while [ ! -e "$monitor_host_stop" ]; do
      monitor_seconds=$((monitor_deadline - $(android_phase_now)))
      [ "$monitor_seconds" -gt 0 ] || break
      monitor_status=0
      timeout --foreground --kill-after=10 "$monitor_seconds" "${incus_binary[@]}" --project "$project" exec "$instance" -- \
        python3 -u - "$monitor_stop" "${args[@]}" < "$root/config/profiles/android/tests/e2e/android-pool-monitor.py" 2>/dev/null \
        || monitor_status=$?
      [ ! -e "$monitor_host_stop" ] || break
      if [ "$last_monitor_status" != "$monitor_status" ]; then
        printf 'android-boot-monitor transport_exit=%s observation=unknown\n' "$monitor_status"
        last_monitor_status="$monitor_status"
      fi
      sleep 2
    done
  ) > >(tee "$monitor_log") &
  monitor_pid=$!
  for ((attempt = 0; attempt < 100; attempt++)); do
    grep -Fxq 'android-boot-monitor ready' "$monitor_log" 2>/dev/null && break
    kill -0 "$monitor_pid" 2>/dev/null || break
    sleep 0.1
  done
  grep -Fxq 'android-boot-monitor ready' "$monitor_log" 2>/dev/null \
    || { printf 'android boot monitor did not start\n' >&2; return 1; }
}
android_remove_gradle_console() {
  [ -n "$console_dropin" ] || return 0
  timeout --kill-after=5 20 "${incus_binary[@]}" --project "$project" exec "$instance" -- \
    sh -ec 'rm -f -- "$1"; systemctl daemon-reload' _ "$console_dropin" || {
      printf 'android-gradle: failed to remove or reload the kernel console drop-in\n' >&2
      return 1
    }
  console_dropin=''
}
android_require_gradle_console() {
  local sample capture_status=0 kernel_record='^\[[[:space:]]*[0-9]+\.[0-9]+\]'
  printf 'android-gradle evidence: guest kernel console sample\n' >&2
  sample="$(android_capture_evidence "${incus_binary[@]}" --project "$project" exec "$instance" -- \
    journalctl --no-pager -q -n 8 -o cat -u 'subyard-android-slot-*' --grep="$kernel_record" 2>&1)" || capture_status=$?
  printf '%s\n' "$sample" >&2
  if [ "$capture_status" -ne 0 ] || ! grep -Eq "$kernel_record" <<< "$sample"; then
    printf 'android-gradle: could not verify guest kernel console records in the slot journal\n' >&2
    return 1
  fi
}
android_gradle_boot_evidence() {
  android_capture_evidence "${incus_binary[@]}" --project "$project" exec "$instance" -- \
    journalctl --no-pager -q -n 8 -o cat -u subyard-android-pool.service \
      --grep='^android boot readiness ' || true
}
cleanup() {
  status=$?
  trap - EXIT INT TERM
  failed_phase="${android_phase:-}"
  android_phase_end "$status"
  android_phase_begin cleanup
  cleanup_status=0
  if ! android_remove_gradle_console; then
    cleanup_status=3
    [ "$status" -ne 0 ] || status=3
  fi
  touch "$monitor_host_stop"
  if [ "$status" -ne 0 ] && { [ "$lane" = sdk-images ] || [ "$lane" = memory-budget ] || [ "$lane" = memory-lease ] || [ "$lane" = gradle ]; } \
    && [ "$failed_phase" = images ] && { [ "$sdk_api" = 35 ] || [ "$sdk_api" = 36 ]; } \
    && [ -n "$project" ] && [ -n "$instance" ]; then
    timeout --signal=TERM --kill-after=15 960 "${incus_binary[@]}" --project "$project" exec "$instance" -- python3 - --api "$sdk_api" \
      < "$root/config/profiles/android/tests/e2e/android-sdk-diagnostic.py" \
      || printf 'android-sdk-diagnostic retry=unavailable original_failure_preserved=true\n' >&2
  fi
  # The emulator journal includes the guest console and survives lease release.
  # Telemetry tools keep native stderr private. Preserve the pool's numeric boot
  # summary before teardown removes its journal with the disposable yard. Passing
  # runs keep it too, as a record of the boot time margin.
  if [ -n "$project" ] && [ -n "$instance" ]; then
    android_gradle_boot_evidence
  fi
  if [ "$status" -ne 0 ] && [ "$lane" = gradle ] && [ "$failed_phase" = gradle ] \
    && [ -n "$project" ] && [ -n "$instance" ]; then
    # The capture keeps the first 64 KiB, and the reason of an emulator's exit is at the end.
    printf 'android-gradle evidence: emulator journal with guest kernel console, newest first\n' >&2
    android_capture_evidence "${incus_binary[@]}" --project "$project" exec "$instance" -- \
      journalctl --no-pager -q -r -n 512 -o cat -u 'subyard-android-slot-*' || true
  elif [ "$status" -ne 0 ] && [ -n "$project" ] && [ -n "$instance" ]; then
    # The pool logs a failed SDK installation, systemd logs why an emulator unit ended.
    printf 'android evidence: pool service and emulator journals\n' >&2
    android_capture_evidence "${incus_binary[@]}" --project "$project" exec "$instance" -- \
      journalctl --no-pager -q -n 60 -o cat -u subyard-android-pool.service || true
    # The telemetry lanes keep native emulator output private.
    case "$lane" in memory-*) ;; *)
      android_capture_evidence "${incus_binary[@]}" --project "$project" exec "$instance" -- \
        journalctl --no-pager -q -n 150 -o cat -u 'subyard-android-slot-*' || true ;;
    esac
  fi
  if [ -n "$monitor_pid" ] && [ -n "$project" ] && [ -n "$instance" ]; then
    timeout 20 "${incus_binary[@]}" --project "$project" exec "$instance" -- \
      touch "$monitor_stop" >/dev/null 2>&1 || true
    for ((attempt = 0; attempt < 40; attempt++)); do
      [ -r "/proc/$monitor_pid/stat" ] || break
      [ "$(awk '{print $3}' "/proc/$monitor_pid/stat")" = Z ] && break
      sleep 0.5
    done
    kill -TERM "$monitor_pid" 2>/dev/null || true
    wait "$monitor_pid" 2>/dev/null || true
  fi
  if [ "$status" -ne 0 ] && [ "$lane" != full ] && [ "$lane" != skills ] && [ -n "$project" ] && [ -n "$instance" ]; then
    timeout 15 "${incus_binary[@]}" --project "$project" exec "$instance" -- python3 - --once \
      < "$root/config/profiles/android/tests/e2e/android-pool-monitor.py" \
      || printf 'android-display-observation query=unavailable screen_state=unknown\n' >&2
    if [ "$hold_seconds" -gt 0 ]; then
      hold="$state/diagnostic-ready"
      : > "$hold"
      printf 'android diagnostic retained: state=%s project=%s instance=%s release_marker=%s\n' \
        "$state" "$project" "$instance" "$hold" >&2
      timeout "$hold_seconds" bash -c 'while [ -f "$1" ]; do sleep 2; done' _ "$hold" || true
    fi
  fi
  if [ "$init_attempted" = 0 ] || yard teardown --yes > "$state/teardown.log" 2>&1; then
    if { [ "$lane" = full ] || [ "$lane" = skills ]; } && [ -n "$project" ]; then
      if incus list --all-projects --format=json | python3 -c '
import json, sys
assert all(item["project"] != sys.argv[1] for item in json.load(sys.stdin))
' "$project" \
        && incus project list --format=json | python3 -c '
import json, sys
assert all(item["name"] != sys.argv[1] for item in json.load(sys.stdin))
' "$project" \
        && [ ! -e "$SUBYARD_CONFIG_HOME/yards/$YARD_NAME/projects" ] \
        && [ ! -L "$SUBYARD_CONFIG_HOME/yards/$YARD_NAME/projects" ]; then
        printf 'android SDK environment: instance, project and owned state removed=PASS\n'
      else
        printf 'android SDK environment removal=failed\n' >&2
        cleanup_status=3
        [ "$status" -ne 0 ] || status=3
      fi
      if [ -n "$sdk_volume" ]; then
        if incus storage list --format=json | python3 -c '
import json, subprocess, sys
pool, volume = sys.argv[1:3]
if any(item["name"] == pool for item in json.load(sys.stdin)):
    volumes = json.loads(subprocess.check_output(sys.argv[3:] + ["storage", "volume", "list", pool,
                                                               "--all-projects", "--format=json"]))
    assert not any(item["type"] == "custom" and item["name"] == volume for item in volumes)
' "$sdk_pool" "$sdk_volume" "${incus_binary[@]}"; then
          printf 'android SDK backing: owned srv volume removed=PASS\n'
        else
          printf 'android SDK backing removal=failed\n' >&2
          cleanup_status=3
          [ "$status" -ne 0 ] || status=3
        fi
      fi
      if [ -n "$definition_checksum" ]; then
        definition="$SUBYARD_CONFIG_HOME/yards/$YARD_NAME/config.env"
        if [ "$(sha256sum "$definition")" = "$definition_checksum" ] \
          && [ "$(stat -c %a "$definition")" = 600 ] \
          && [ "$(cat "$SUBYARD_CONFIG_HOME/android-acceptance-user-file")" = preserved ]; then
          printf 'android teardown: reusable definition and unrelated user file preserved=PASS\n'
        else
          printf 'android teardown user-file preservation=failed\n' >&2
          cleanup_status=3
          [ "$status" -ne 0 ] || status=3
        fi
      fi
    fi
    # The share lanes leave a published route for teardown, which withdraws its serve entry
    # and a VM yard's owner socket units.
    if [ "$lane" = share-vm ] && compgen -G '/etc/systemd/system/subyard-emu-web-*' >/dev/null; then
      printf 'android teardown kept the owner viewer units\n' >&2
      cleanup_status=3
      [ "$status" -ne 0 ] || status=3
    fi
    if { [ "$lane" = share ] || [ "$lane" = share-vm ]; } && [ -f /var/lib/subyard-lane-tailscale.json ]; then
      if python3 -c 'import json, sys; sys.exit(1 if json.load(open(sys.argv[1])).get("Web") else 0)' \
        /var/lib/subyard-lane-tailscale.json; then
        printf 'android teardown: owner serve entry withdrawn=PASS\n'
      else
        printf 'android teardown kept the owner serve entry\n' >&2
        cleanup_status=3
        [ "$status" -ne 0 ] || status=3
      fi
    fi
    [ "$cleanup_status" -ne 0 ] || printf 'android cleanup=passed\n'
  else
    printf 'android cleanup=failed\n' >&2
    tail -n 60 "$state/teardown.log" >&2
    cleanup_status=3
    [ "$status" -ne 0 ] || status=3
  fi
  yard_state_quiesce android "$state" "$state/data" || :
  if [ "$(cat "$state/.marker" 2>/dev/null)" = subyard-android-pool-runtime-v1 ]; then
    sudo -n find "$state" -depth -delete >/dev/null
  else
    false
  fi || {
    printf 'android cleanup=state-removal-failed\n' >&2
    cleanup_status=3
    [ "$status" -ne 0 ] || status=3
  }
  if [ -e "$state" ] || [ -L "$state" ]; then
    printf 'android cleanup=owned-state-remains\n' >&2
    cleanup_status=3
    [ "$status" -ne 0 ] || status=3
  fi
  android_phase_end "$cleanup_status"
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT TERM
[ "$(sudo -n cat "$HOME/.cache/subyard-e2e-platform/.subyard-e2e-platform-marker")" = subyard-e2e-platform-v1 ] || exit 1
# Fresh state still needs the protected release transition before power publication.
# Keep the installer, runtime, shell files and links inside this fixture's owned root.
export YARD_RUNTIME_ROOT="$state/runtime"
YARD_BIN="$(android_candidate_install "$root" "$state")"
android_candidate_command "$YARD_BIN" migrate --check --json | jq -e '.outcome.status == "ready"' >/dev/null
printf 'android candidate release-preflight=PASS\n'
mkdir -p "$SUBYARD_CONFIG_HOME/yards/$YARD_NAME"
ssh_port=$((30000 + ($$ % 10000)))
while ss -H -ltn "sport = :$ssh_port" 2>/dev/null | grep >/dev/null .; do ssh_port=$((ssh_port + 1)); done
cat > "$SUBYARD_CONFIG_HOME/yards/$YARD_NAME/config.env" <<EOF
ENVIRONMENT_PROFILES=android
CODING_TOOL_INTEGRATIONS=
FORWARD_SSH_AGENT=0
SSH_PORT=$ssh_port
EOF
# share-vm shares from a VM yard: the owner reaches its loopback viewer over the yard SSH alias.
# The emulator image cache lives on the root disk, which needs room to download and unpack it.
[ "$lane" != share-vm ] || printf 'YARD_KIND=vm\nLIMITS_CPU=3\nLIMITS_MEMORY=6GiB\nROOT_DISK_SIZE=32GiB\nHOST_MOUNTS=\nHOST_LINKS=\n' \
  >> "$SUBYARD_CONFIG_HOME/yards/$YARD_NAME/config.env"
chmod 0600 "$SUBYARD_CONFIG_HOME/yards/$YARD_NAME/config.env"
init_attempted=1
yard init --yes
project="$(yard config show INCUS_PROJECT | sed -n 's/^effective: //p')"
instance="$(yard config show YARD_INSTANCE_NAME | sed -n 's/^effective: //p')"
yard start --yes
# shellcheck source=dev/e2e/lib-docker-mirror.sh
. "$root/dev/e2e/lib-docker-mirror.sh"
e2e_docker_mirror incus --project "$project" exec "$instance" --
# Emulator lanes require the physical namespace boundary before downloading images.
if [ "$lane" != full ] && [ "$lane" != skills ]; then
incus --project "$project" exec "$instance" -- bash -ceu '
  name="$1"
  test ! -e "/run/netns/$name"
  ip netns add "$name"
  trap '\''ip netns delete "$name"'\'' EXIT
  owner="$(readlink /proc/self/ns/net)"
  child="$(ip netns exec "$name" readlink /proc/self/ns/net)"
  test "$owner" != "$child"
  printf "android namespace-preflight=PASS\n"
' _ "subyard-android-probe-$token"
fi
# Counters cover all nested-yard eth0 traffic, including apt and metadata, not exact Internet bytes.
android_network_received() {
  local bytes
  bytes="$(incus --project "$project" exec "$instance" -- cat /sys/class/net/eth0/statistics/rx_bytes 2>/dev/null)" || bytes=unknown
  [[ "$bytes" =~ ^[0-9]+$ ]] || bytes=unknown
  printf 'android network_received phase=%s state=%s bytes=%s scope=nested-yard-eth0\n' "$1" "$2" "$bytes"
}
# Toolchain contents and the running pool process that repeated provisioning must keep.
android_toolchain_signature() {
  # shellcheck disable=SC2016 # The guest shell expands its own variables.
  incus --project "$project" exec "$instance" -- sh -eu -c '
    pid="$(systemctl show subyard-android-pool.service -p MainPID --value)"
    printf "%s %s\n" "$pid" "$(cut -d" " -f22 "/proc/$pid/stat")"
    systemctl show subyard-android-pool.service -p FragmentPath -p DropInPaths --value
    sha256sum /etc/systemd/system/subyard-android-pool.service
    for path in "/opt/jdk-"* /srv/cache/android-sdk /srv/cache/gradle/wrapper; do
      [ ! -e "$path" ] || find "$path" -xdev -maxdepth 3 -printf "%p %y %m %s %T@\n"
    done | LC_ALL=C sort | sha256sum
  '
}

android_repeat_provision() {
  local phase="$1" label="$2" log="$state/$1.log" signature
  android_phase_begin "$phase"
  android_network_received "$phase" before
  signature="$(android_toolchain_signature)"
  yard provision --yes 2>&1 | tee "$log"
  android_network_received "$phase" after
  if grep -Eq 'android provision: download stage=.* state=start' "$log"; then
    printf 'android repeated provisioning downloaded a toolchain archive\n' >&2
    return 1
  fi
  if [ "$(android_toolchain_signature)" != "$signature" ]; then
    printf 'android repeated provisioning changed the toolchain or restarted the pool\n' >&2
    return 1
  fi
  printf 'android %s=PASS archive_downloads=0\n' "$label"
  android_phase_end 0
}
android_phase_begin provision
android_network_received provision before
yard provision --yes
android_network_received provision after
android_phase_end 0
if [ "$lane" = full ]; then
  android_repeat_provision toolchain-repeat toolchain_repeat
  # The setting grows the real service and its accounts, and its removal returns to the default.
  android_phase_begin pool-size
  for slots in 3 2; do
    if [ "$slots" = 3 ]; then
      yard config set EMULATOR_POOL_SIZE 3 --scope yard --local --yes
    else
      yard config unset EMULATOR_POOL_SIZE --scope yard --local --yes
    fi
    yard provision --yes
    incus --project "$project" exec "$instance" -- \
      /usr/bin/python3 /usr/local/lib/subyard-android/client.py status | jq -e --argjson slots "$slots" \
      '.slots | length == $slots and all(.state == "available")' >/dev/null
    incus --project "$project" exec "$instance" -- id subyard-android-003 >/dev/null
  done
  printf 'android pool_resize=PASS\n'
  android_phase_end 0
fi
if [ "$lane" = skills ]; then
  android_phase_begin skills
  repair_skills() {
    # Completed release history needs a fresh host-wide assessment and consent.
    android_candidate_command "$YARD_BIN" migrate --check --json > "$state/skill-repair.json"
    jq -e '.outcome.status == "migration-required"' "$state/skill-repair.json" >/dev/null
    android_candidate_command "$YARD_BIN" migrate --yes
    android_candidate_command "$YARD_BIN" migrate --check --json | jq -e '.outcome.status == "ready"' >/dev/null
  }
  # A profile provisioned before shared skills existed has no receipt, installed skill or links.
  # Its pending provision is listed; migrate only names it without consent, offers it on a
  # terminal and runs it with --yes.
  receipt=/var/lib/subyard/agent-skills/profile-android.json
  forget_skill() {
    incus --project "$project" exec "$instance" -- sh -eu -c '
      rm "$1"
      rm -r /usr/local/share/subyard/skills/subyard-android
      for adapter in .agents/skills .claude/skills .config/opencode/skills; do
        rm -f "/home/dev/$adapter/subyard-android"
      done
    ' _ "$receipt"
  }
  skill_provisioned() {
    incus --project "$project" exec "$instance" -- test -s "$receipt"
    incus --project "$project" exec "$instance" -- test -r /home/dev/.agents/skills/subyard-android/SKILL.md
  }
  pending="Profile android in yard $YARD_NAME does not match the active release"
  forget_skill
  yard profile list | tee "$state/pending-list.log"
  grep -Eq "provisioning required \\(run: [^ ]+ -Y $YARD_NAME provision android\\)" "$state/pending-list.log"
  android_candidate_command timeout --foreground 1800 "$YARD_BIN" migrate --yes </dev/null | tee "$state/pending-consent.log"
  grep -Fxq "$pending; provisioning it now." "$state/pending-consent.log"
  skill_provisioned
  forget_skill
  android_candidate_command "$YARD_BIN" migrate </dev/null | tee "$state/pending-migrate.log"
  grep -Fxq "$pending." "$state/pending-migrate.log"
  grep -Eq "Provision it with: [^ ]+ -Y $YARD_NAME provision android$" "$state/pending-migrate.log"
  incus --project "$project" exec "$instance" -- test ! -e "$receipt"
  android_candidate_command timeout --foreground 1800 python3 -I \
    "$root/config/profiles/android/tests/e2e/pty-confirm.py" "$YARD_BIN" migrate | tee "$state/pending-offer.log"
  tr -d '\r' < "$state/pending-offer.log" | grep -Fx "$pending." >/dev/null
  grep -Eq '^pty_prompts_answered=[1-9]' "$state/pending-offer.log"
  skill_provisioned
  yard profile list | tee "$state/repaired-list.log"
  if grep -Fq 'provisioning required' "$state/repaired-list.log"; then exit 1; fi
  android_candidate_command "$YARD_BIN" migrate --yes </dev/null | tee "$state/repaired-migrate.log"
  if grep -Fq 'Profile android' "$state/repaired-migrate.log"; then exit 1; fi
  printf 'android_pending_provision_offer=PASS\n'
  pool_pid="$(incus --project "$project" exec "$instance" -- systemctl show subyard-android-pool.service -p MainPID --value)"
  [[ "$pool_pid" =~ ^[1-9][0-9]*$ ]]
  # Repeated static refresh and missing-link repair must not restart the capability.
  yard init --configs --yes
  bash "$root/config/profiles/android/tests/e2e/android-skills-discovery.sh" \
    "$root" "$YARD_RUNTIME_ROOT/current" "$project" "$instance"
  incus --project "$project" exec "$instance" -- rm /home/dev/.agents/skills/subyard-android
  repair_skills
  yard init --yes
  incus --project "$project" exec "$instance" -- test -L /home/dev/.agents/skills/subyard-android
  incus --project "$project" exec "$instance" -- test -r /home/dev/.agents/skills/subyard-android/SKILL.md
  [ "$pool_pid" = "$(incus --project "$project" exec "$instance" -- systemctl show subyard-android-pool.service -p MainPID --value)" ]
  # Provider disable removes its artifacts, preserving an unrelated personal skill.
  incus --project "$project" exec "$instance" -- runuser -u dev -- sh -eu -c '
    mkdir -p /home/dev/.agents/skills/personal-probe
    printf preserved > /home/dev/.agents/skills/personal-probe/user-file
  '
  yard config set ENVIRONMENT_PROFILES '' --scope yard --local --yes
  # Deselection is desired intent: release repair keeps the installed selection, so only init retires.
  android_candidate_command "$YARD_BIN" migrate --check --json | jq -e '.outcome.status == "ready"' >/dev/null
  yard init --configs --yes
  incus --project "$project" exec "$instance" -- test ! -e /usr/local/share/subyard/skills/subyard-android
  for adapter in .agents/skills .claude/skills .config/opencode/skills; do
    incus --project "$project" exec "$instance" -- test ! -L "/home/dev/$adapter/subyard-android"
  done
  [ "$(incus --project "$project" exec "$instance" -- cat /home/dev/.agents/skills/personal-probe/user-file)" = preserved ]
  [ "$pool_pid" = "$(incus --project "$project" exec "$instance" -- systemctl show subyard-android-pool.service -p MainPID --value)" ]
  android_phase_end 0
  printf 'android_skills_lifecycle=PASS model_comprehension=not-run\n'
  exit 0
fi
if [ "$lane" = full ]; then
  android_phase_begin sdk-build
  sdk_pool="$(yard config show SRV_POOL | sed -n 's/^effective: //p')"
  sdk_volume="$(yard config show SRV_VOLUME | sed -n 's/^effective: //p')"
  [ "$sdk_volume" = "yard-srv-$YARD_NAME" ] || exit 1
  [ "$(incus --project "$project" config device get "$instance" srv pool)" = "$sdk_pool" ]
  [ "$(incus --project "$project" config device get "$instance" srv source)" = "$sdk_volume" ]
  [ "$(incus --project "$project" config device get "$instance" srv path)" = /srv ]
  printf 'android SDK backing: project=%s pool=%s volume=%s path=/srv\n' "$project" "$sdk_pool" "$sdk_volume"
  # The fixture owns the canonical named-yard state; this is not a public setting.
  owned_state="$SUBYARD_CONFIG_HOME/yards/$YARD_NAME/projects"
  install -d -m 0700 "$owned_state"
  printf '%s\n' android-acceptance-owned-state > "$owned_state/.android-acceptance-marker"
  chmod 0600 "$owned_state/.android-acceptance-marker"
  printf preserved > "$SUBYARD_CONFIG_HOME/android-acceptance-user-file"
  chmod 0600 "$SUBYARD_CONFIG_HOME/android-acceptance-user-file"
  definition_checksum="$(sha256sum "$SUBYARD_CONFIG_HOME/yards/$YARD_NAME/config.env")"
  if [ -S /var/lib/incus/unix.socket ] && [ ! -w /var/lib/incus/unix.socket ]; then
    incus_binary=(sudo -n /usr/bin/incus)
  fi
  timeout --foreground --kill-after=10 120 "${incus_binary[@]}" --project "$project" exec "$instance" \
    --user 1000 --group 1000 --env HOME=/home/dev -- bash -se \
    < "$root/config/profiles/android/tests/e2e/android-sdk-build.sh"
  android_phase_end 0
  printf 'android_sdk_build=passed\n'
  exit 0
fi
if [ "$lane" = projects ]; then
  incus --project "$project" exec "$instance" -- timeout 30 sh -c '
    until runuser -u dev -- /usr/bin/python3 /usr/local/lib/subyard-android/client.py status >/dev/null 2>&1; do
      sleep 0.2
    done
  '
  android_phase_begin images
  sdk_api=35
  yard emu cache prepare --api 35
  sdk_api=36
  yard emu cache prepare --api 36
  android_phase_end 0
  android_phase_begin projects
  bash "$root/config/profiles/android/tests/e2e/android-pool-projects.sh" "$root" "$state" "$YARD_NAME" "$project" "$instance"
  android_phase_end 0
  printf 'android_projects=passed\n'
  exit 0
fi
# Retain slot cgroup samples before the connected lease is released.
if [ "$lane" = gradle ]; then
  printf 'android gradle fixture lease_cpus=%s\n' "${SUBYARD_E2E_CPU_PER_VM:-unknown}"
  android_start_monitor || true
  incus --project "$project" exec "$instance" -- timeout 30 sh -c '
    until runuser -u dev -- /usr/bin/python3 /usr/local/lib/subyard-android/client.py status >/dev/null 2>&1; do
      sleep 0.2
    done
  '
  android_phase_begin images
  sdk_api=36
  yard emu cache prepare --api 36
  android_phase_end 0
  android_phase_begin gradle
  # Apply only in this disposable yard, before the broker creates the transient slot unit.
  console_dropin=/run/systemd/system/subyard-android-slot-.service.d/gradle-kernel-console.conf
  incus --project "$project" exec "$instance" -- bash -se -- "$console_dropin" <<'SH'
install -d -m 0755 "${1%/*}"
cat > "$1" <<'CONF'
[Service]
Environment=SUBYARD_ANDROID_E2E_SHOW_KERNEL=1
StandardOutput=journal
StandardError=journal
CONF
systemctl daemon-reload
SH
  # Default-package build, broker SDK addition and connected tests through one lease.
  # The guest receives the script on stdin; the watcher travels inside it.
  gradle_script="$(cat "$root/config/profiles/android/tests/e2e/android-failure-capture.sh"
    printf 'android_gradle_watch_source=%q\n' "$(cat "$root/config/profiles/android/tests/e2e/android-gradle-watch.py")"
    cat "$root/config/profiles/android/tests/e2e/android-gradle.sh")"
  timeout --foreground --kill-after=30 3600 "${incus_binary[@]}" --project "$project" exec "$instance" \
    --user 1000 --group 1000 --env HOME=/home/dev -- bash -se <<< "$gradle_script"
  android_remove_gradle_console
  android_gradle_boot_evidence
  android_require_gradle_console
  android_phase_end 0
  android_phase_begin relay-owner
  # The loopback relay refuses a connection owned by another local account.
  timeout --foreground --kill-after=30 1800 "${incus_binary[@]}" --project "$project" exec "$instance" -- bash -se \
    < "$root/config/profiles/android/tests/e2e/android-relay-owner.sh"
  android_phase_end 0
  # Repeated provisioning neither downloads nor removes the broker-added package.
  android_repeat_provision gradle-repeat gradle_repeat_provision
  incus --project "$project" exec "$instance" -- runuser -u dev -- bash -lc '
    test -s /srv/cache/android-sdk/platforms/android-36.1/android.jar &&
    android-broker sdk list | python3 -c "
import json, sys
sources = {item[\"package\"]: item[\"source\"] for item in json.load(sys.stdin)[\"packages\"]}
assert sources[\"platforms;android-36.1\"] == \"added\", sources
"
  '
  printf 'android gradle: repeated provisioning kept the added SDK package=PASS\n'
  printf 'android_gradle=passed\n'
  exit 0
fi
incus --project "$project" exec "$instance" --user 1000 --group 1000 --env HOME=/home/dev -- bash -ceu '
  mkdir -p "$HOME/.android/avd/personal-acceptance.avd"
  printf preserved > "$HOME/.android/avd/personal-acceptance.avd/userdata-marker"
  printf preserved > /srv/cache/gradle/.android-acceptance-marker
'
yard init --yes
printf 'android phase=provision\n' >&2
yard provision --yes
yard start --yes
# Yard agent readiness can precede the profile service's control socket after boot.
incus --project "$project" exec "$instance" -- timeout 30 sh -c '
  until runuser -u dev -- /usr/bin/python3 /usr/local/lib/subyard-android/client.py status >/dev/null 2>&1; do
    sleep 0.2
  done
'
if [ "$lane" = memory-budget ] || [ "$lane" = memory-lease ]; then
  if [ -S /var/lib/incus/unix.socket ] && [ ! -w /var/lib/incus/unix.socket ]; then
    incus_binary=(sudo -n /usr/bin/incus)
  fi
  android_phase_begin memory-budget
  for pass in before-restart after-restart; do
    [ "$pass" != after-restart ] || incus --project "$project" exec "$instance" -- systemctl restart subyard-android-pool.service
    incus --project "$project" exec "$instance" -- python3 - "$pass" <<'PY'
import importlib.util, json, subprocess, sys
spec = importlib.util.spec_from_file_location('android_pool', '/usr/local/lib/subyard-android/pool.py')
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)
runtime = module.Runtime(json.load(open('/etc/subyard-android.json')))
pid = subprocess.check_output(['systemctl', 'show', 'subyard-android-pool.service', '-p', 'MainPID', '--value'], text=True).strip()
budget = runtime.broker_memory(pid)
assert budget['ram_limit_bytes'] + budget['swap_limit_bytes'] == 4 * 1024**3
assert budget['effective_ram_limit_bytes'] >= 2 * 1024**3
memory = runtime.memory_capacity()
assert memory['physical_available_bytes'] is not None
print('android broker memory budget=' + sys.argv[1] + ' ' + json.dumps(budget, sort_keys=True))
print('android memory bounds ' + json.dumps(memory, sort_keys=True))
PY
  done
  incus --project "$project" exec "$instance" -- timeout 30 sh -c '
    until runuser -u dev -- /usr/bin/python3 /usr/local/lib/subyard-android/client.py status >/dev/null 2>&1; do sleep 0.2; done
  '
  android_phase_begin images
  sdk_api=36
  yard emu cache prepare --api 36
  android_phase_end 0
  if [ -n "${SUBYARD_E2E_PROFILE_EXERCISE:-}" ]; then
    android_phase_begin telemetry-profile
    android_candidate_command python3 -B "$SUBYARD_E2E_PROFILE_EXERCISE" \
      --engine "$YARD_BIN" --yard "$YARD_NAME" --project "$project" --instance "$instance" \
      --source "$root" --native-state "${SUBYARD_TELEMETRY_NATIVE_STATE:?}"
    android_phase_end 0
  fi
  if [ -n "${SUBYARD_E2E_NATIVE_EXERCISE:-}" ]; then
    android_phase_begin telemetry-native
    android_candidate_command python3 -B "$SUBYARD_E2E_NATIVE_EXERCISE" --exercise \
      --state "$state/telemetry-native" --data-dir "$SUBYARD_TELEMETRY_DATA_DIR" --source "$root" --kind android -- \
      "$YARD_BIN" -Y "$YARD_NAME" emu run --purpose telemetry-native-tool -- python3 -c 'import time; time.sleep(2)'
    android_phase_end 0
  fi
  if [ -n "${SUBYARD_E2E_RESOURCE_OBSERVER:-}" ]; then
    android_phase_begin telemetry-storage
    android_candidate_command python3 -B "$SUBYARD_E2E_RESOURCE_OBSERVER" \
      --kind android --stage storage-failure --data-dir "$SUBYARD_TELEMETRY_DATA_DIR" \
      --evidence "$state/telemetry-storage" --native-command \
      "$YARD_BIN" -Y "$YARD_NAME" emu run --purpose telemetry-storage-failure -- python3 -c 'import time; time.sleep(2)'
    incus --project "$project" exec "$instance" -- python3 - <<'PY'
import json, pathlib, subprocess
status = json.loads(subprocess.check_output(['/usr/bin/python3', '/usr/local/lib/subyard-android/client.py', 'status']))
assert all(slot['state'] == 'available' for slot in status['slots'])
assert not list(pathlib.Path('/var/lib/subyard-android/runtimes').iterdir())
print('android storage fault native lifecycle cleanup=PASS')
PY
    android_phase_end 0
  fi
  if [ "$lane" = memory-lease ]; then
    android_phase_begin memory-lease
    timeout --foreground --kill-after=15 4800 "${incus_binary[@]}" --project "$project" exec "$instance" \
      --user 1000 --group 1000 --env HOME=/home/dev -- env \
      PATH=/srv/cache/android-sdk/.subyard/bin:/srv/cache/android-sdk/platform-tools:/opt/jdk-17/bin:/usr/bin:/bin \
      python3 - --lane memory-lease < "$root/config/profiles/android/tests/e2e/android-pool-lifecycle.py"
    incus --project "$project" exec "$instance" -- python3 - <<'PY'
import json, pathlib, subprocess
status = json.loads(subprocess.check_output(['/usr/bin/python3', '/usr/local/lib/subyard-android/client.py', 'status']))
assert all(slot['state'] == 'available' for slot in status['slots'])
assert not list(pathlib.Path('/var/lib/subyard-android/runtimes').iterdir())
units = subprocess.check_output(['systemctl', 'list-units', '--all', '--no-legend', '--plain', 'subyard-android-slot-*.service'], text=True)
assert not units.strip()
namespaces = subprocess.check_output(['ip', 'netns', 'list'], text=True)
assert not any(line.startswith('subyard-android-slot-') for line in namespaces.splitlines())
print('android runtime, network and disposable cleanup=PASS')
PY
    android_phase_end 0
  fi
  if [ -n "${SUBYARD_E2E_RESOURCE_OBSERVER:-}" ]; then
    android_phase_begin telemetry-resource-observer
    android_candidate_command python3 -B "$SUBYARD_E2E_RESOURCE_OBSERVER" --kind android --stage exercise \
      --data-dir "$SUBYARD_TELEMETRY_DATA_DIR" --engine "$YARD_BIN" --yard "$YARD_NAME"
    android_phase_end 0
  fi
  exit 0
fi
direct_catalog="$state/direct-catalog.log"
wire_catalog="$state/wire-catalog.log"
host_catalog="$state/host-catalog.log"
direct_status=0
incus --project "$project" exec "$instance" --user 1000 --group 1000 -- \
  /usr/bin/python3 /usr/local/lib/subyard-android/client.py catalog >"$direct_catalog" 2>&1 || direct_status=$?
wire_status=0
printf '%s\n' '{"operation":"catalog"}' | incus --project "$project" exec "$instance" -- \
  /usr/bin/python3 /usr/local/lib/subyard-android/client.py _wire >"$wire_catalog" 2>&1 || wire_status=$?
host_status=0
yard emu catalog >"$host_catalog" 2>&1 || host_status=$?
catalog_failed=0
[ "$direct_status" -eq 0 ] || catalog_failed=1
[ "$wire_status" -eq 0 ] || catalog_failed=1
[ "$host_status" -eq 0 ] || catalog_failed=1
grep -Eq 'Android (pool operation failed|[[:lower:]_]+:|pool unavailable)|"ok"[[:space:]]*:[[:space:]]*false' \
  "$direct_catalog" "$wire_catalog" "$host_catalog" && catalog_failed=1 || true
if [ "$catalog_failed" -ne 0 ]; then
  printf 'android direct catalog status=%s\n' "$direct_status" >&2
  sed -n '1,80p' "$direct_catalog" >&2
  printf 'android wire catalog status=%s\n' "$wire_status" >&2
  sed -n '1,80p' "$wire_catalog" >&2
  printf 'android host catalog status=%s\n' "$host_status" >&2
  sed -n '1,80p' "$host_catalog" >&2
  exit 1
fi
android_phase_end 0
if [ "$lane" = share ] || [ "$lane" = share-vm ]; then
  android_phase_begin images
  sdk_api=36
  yard emu cache prepare --api 36
  android_phase_end 0
  android_phase_begin share-web
  YARD_BIN="$YARD_BIN" YARD_NAME="$YARD_NAME" ANDROID_SHARE_YARD_KIND="$([ "$lane" = share-vm ] && echo vm || echo container)" timeout --foreground --kill-after=60 3600 \
    bash "$root/config/profiles/android/tests/e2e/android-share-web.sh" "$root" "$state" "$project" "$instance"
  android_phase_end 0
  if [ "$lane" = share ]; then
    # Only this lane always has the memory for two emulators at once.
    android_phase_begin prepared
    incus --project "$project" exec "$instance" -- timeout --kill-after=60 7200 python3 - \
      < "$root/config/profiles/android/tests/e2e/android-prepared.py"
    android_phase_end 0
  fi
  exit 0
fi
if [ "$lane" != viewer ] && [ "$lane" != viewer-native-debug ] && [ "$lane" != sdk-images ]; then
android_phase_begin remote-owner-route
printf 'android phase=remote-owner-route\n'
timeout --foreground --kill-after=10 150 bash "$root/config/profiles/android/tests/e2e/android-pool-remote.sh" \
  "$root" "$state" "$YARD_NAME" "$project" "$instance"
fi
android_phase_begin images
printf 'android phase=prepare-images\n'
android_network_received images before
# Normal lanes prepare both APIs before boot; sdk-images prepares only API 36.
# These public calls exercise the real installer and cache, never a diagnostic seed.
if [ "$lane" != sdk-images ]; then
  sdk_api=35
  yard emu cache prepare --api 35
fi
sdk_api=36
yard emu cache prepare --api 36
if [ "$lane" != viewer ] && [ "$lane" != viewer-native-debug ] && [ "$lane" != sdk-images ]; then
  sdk_api=35
  yard emu cache prepare --api 35
fi
android_network_received images after
android_phase_end 0
android_phase_begin images-repeat
android_network_received images-repeat before
# API 36 is already prepared above; this must reuse its verified immutable cache entry.
yard emu catalog | jq -e 'any(.images[]; .api == 36 and .variant == "google_apis" and .abi == "x86_64" and .cached)' >/dev/null
yard emu cache prepare --api 36
printf 'android image_cache_repeat=PASS cached_before=true\n'
android_network_received images-repeat after
incus --project "$project" exec "$instance" -- sh -ceu '
  printf "android image_cache_installed_bytes="
  du -sb /var/lib/subyard-android/images | cut -f1
'
android_phase_end 0
[ "$lane" != sdk-images ] || exit 0
android_repeat_provision toolchain-after-images toolchain_after_images
# Monitor all viewer and restart windows, including diagnostic lanes.
android_start_monitor
if [ "$lane" = diagnostics ]; then
  android_phase_begin boot
  adb_log="$state/adb-getprop.log"
  adb_status=0
  timeout --foreground --kill-after=15 1320 "${incus_binary[@]}" --project "$project" exec "$instance" \
    --user 1000 --group 1000 --env HOME=/home/dev -- env \
    PATH=/srv/cache/android-sdk/.subyard/bin:/srv/cache/android-sdk/platform-tools:/opt/jdk-17/bin:/usr/bin:/bin \
    python3 -c 'import subprocess,sys; sys.exit(subprocess.call(sys.argv[1:]))' \
    android-broker run --purpose android-pool-runtime -- \
    sh -c 'adb shell getprop ro.build.version.sdk && exit 23' >"$adb_log" 2>&1 || adb_status=$?
  if [ "$adb_status" -ne 23 ]; then
    printf 'android adb status=%s\n' "$adb_status" >&2
    sed -n '1,120p' "$adb_log" >&2
    exit 1
  fi
  mapfile -t adb_lines < <(tr -d '\r' < "$adb_log")
  [ "${#adb_lines[@]}" -eq 1 ] && [ "${adb_lines[0]}" = 36 ] || {
    printf 'android adb expected SDK 36\n' >&2
    sed -n '1,20p' "$adb_log" >&2
    exit 1
  }
fi
android_phase_end 0
if [ "$lane" != recovery ]; then
android_phase_begin viewer-dependencies
printf 'android phase=viewer-dependencies\n'
# Test-only virtual display and checksum-pinned official scrcpy portable release.
# https://github.com/Genymobile/scrcpy/blob/master/doc/linux.md
incus --project "$project" exec "$instance" -- bash -ceu '
  phase() {
    local name="$1" started=$SECONDS result=0
    shift
    printf "E2E_PHASE phase=fixture/dependencies-%s state=start duration_seconds=0 exit_code=0\n" "$name"
    "$@" || result=$?
    printf "E2E_PHASE phase=fixture/dependencies-%s state=end duration_seconds=%s exit_code=%s\n" "$name" "$((SECONDS-started))" "$result"
    return "$result"
  }
  export DEBIAN_FRONTEND=noninteractive
  phase packages-update timeout 180 apt-get update -qq
  phase packages-install timeout 180 apt-get install -y -qq xvfb xauth
  if [ "$1" = viewer-native-debug ]; then
    phase native-debugger-install timeout 180 apt-get install -y -qq gdb
  fi
  tools=/opt/subyard-e2e-scrcpy
  install -d -m 0755 "$tools"
  phase scrcpy-download curl -fLsS --connect-timeout 15 --max-time 120 \
    https://github.com/Genymobile/scrcpy/releases/download/v4.1/scrcpy-linux-x86_64-v4.1.tar.gz \
    -o "$tools/release.tar.gz"
  printf "%s  %s\n" ad56ae8bfeedf41e824945c11dbf55fcb092b3e615b9b486f48a50e30d389635 \
    "$tools/release.tar.gz" | sha256sum -c -
  phase scrcpy-extract tar -xzf "$tools/release.tar.gz" --strip-components=1 -C "$tools"
  rm "$tools/release.tar.gz"
' _ "$lane"
fi
android_phase_end 0
# Emit only validated numeric versions, once per fixture.
incus --project "$project" exec "$instance" -- python3 - <<'PYVERSIONS'
import re
import subprocess
import tempfile
for tool, command in (("emulator", ["/srv/cache/android-sdk/emulator/emulator", "-version"]),
                      ("scrcpy", ["/opt/subyard-e2e-scrcpy/scrcpy", "--version"])):
    try:
        with tempfile.TemporaryFile() as stream:
            result = subprocess.run(command, stdout=stream, stderr=subprocess.STDOUT, timeout=10)
            stream.seek(0)
            output = stream.read(4097)
        if result.returncode or len(output) > 4096:
            raise ValueError()
        pattern = rb'Android emulator version ([0-9]{1,6}(?:\.[0-9]{1,6}){1,3}) \(build_id ([0-9]{1,12})\)' if tool == "emulator" else rb'scrcpy ([0-9]{1,6}(?:\.[0-9]{1,6}){1,3})'
        matches = re.findall(pattern, output)
        if len(matches) != 1:
            raise ValueError()
        if tool == "emulator":
            version, build = (part.decode("ascii") for part in matches[0])
            print("android-version emulator=" + version + " build=" + build, flush=True)
        else:
            print("android-version scrcpy=" + matches[0].decode("ascii"), flush=True)
    except (OSError, ValueError, subprocess.TimeoutExpired):
        print("android-version " + tool + "=unknown", flush=True)
PYVERSIONS
android_phase_begin phone-recovery
viewer_args=()
[ "$lane" != viewer ] || viewer_args=(--viewer-only)
[ "$lane" != viewer-native-debug ] || viewer_args=(--viewer-native-debug)
[ "$lane" != recovery ] || viewer_args=(--recovery-only)
timeout --foreground --kill-after=60 7200 bash "$root/config/profiles/android/tests/e2e/android-pool-recovery.sh" \
  "$root" "$state" "$YARD_NAME" "$project" "$instance" "${viewer_args[@]}"
android_phase_end 0
[ "$lane" != viewer ] || exit 0
[ "$lane" != viewer-native-debug ] || exit 0
if [ "$lane" = diagnostics ]; then
  android_phase_begin projects
  # The L2 fixture exercises sequential device/API leases and clean reuse through its normal facade.
  bash "$root/config/profiles/android/tests/e2e/android-pool-projects.sh" "$root" "$state" "$YARD_NAME" "$project" "$instance"
  android_phase_end 0
fi
android_phase_begin prune-redownload
printf 'android phase=prune-redownload\n'
yard emu cache prune --dry-run > "$state/prune-dry.json"
yard emu cache prune > "$state/prune-apply.json"
yard emu cache prune > "$state/prune-noop.json"
python3 - "$state" <<'PY'
import json
from pathlib import Path
import sys
root = Path(sys.argv[1])
dry, apply, noop = (json.loads((root / f'prune-{name}.json').read_text()) for name in ('dry', 'apply', 'noop'))
assert len(dry['candidates']) == 2 and not dry['removed']
assert len(apply['removed']) == 2 and not apply['skipped']
assert not noop['removed'] and noop['bytes'] == 0
PY
yard emu cache prepare --api 35
incus --project "$project" exec "$instance" --user 1000 --group 1000 --env HOME=/home/dev -- bash -ceu '
  test "$(cat "$HOME/.android/avd/personal-acceptance.avd/userdata-marker")" = preserved
  test "$(cat /srv/cache/gradle/.android-acceptance-marker)" = preserved
  test -x /srv/cache/android-sdk/platform-tools/adb
  test -x /opt/jdk-17/bin/java
'
printf 'android cache: prune, no-op, redownload and personal data preservation passed\n'
status_log="$state/pool-status.json"
incus --project "$project" exec "$instance" --user 1000 --group 1000 -- \
  /usr/bin/python3 /usr/local/lib/subyard-android/client.py status >"$status_log"
python3 - "$status_log" <<'PY'
import json
import sys
status = json.load(open(sys.argv[1]))
if not status.get('slots') or any(slot.get('state') != 'available' for slot in status['slots']):
    raise SystemExit('android pool slots were not all available after run')
PY
runtime_units="$(incus --project "$project" exec "$instance" -- \
  systemctl list-units --all --no-legend --plain 'subyard-android-slot-*.service')"
[ -z "$runtime_units" ] || { printf 'android runtime units remain after run\n%s\n' "$runtime_units" >&2; exit 1; }
namespaces="$(incus --project "$project" exec "$instance" -- ip netns list)"
if grep -Eq '^subyard-android-slot-[0-9]{3}-[1-9][0-9]*([[:space:]]|$)' <<<"$namespaces"; then
  printf 'android runtime namespaces remain after run\n' >&2
  exit 1
fi
printf '36\n'
printf 'android_pool_runtime=passed\n'
