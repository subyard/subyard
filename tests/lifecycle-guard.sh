#!/usr/bin/env bash
# Physical stop refuses active SSH sessions unless Go forces it or the plan approved the interruption.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=tests/helpers/test-lib.sh
. "$ROOT/tests/helpers/test-lib.sh"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/subyard-lifecycle-guard.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

mkdir -p "$TMP/bin"
export MOCK_INCUS_LOG="$TMP/incus.log"
export MOCK_INCUS_STATE="$TMP/incus.state"
export MOCK_SYSTEMCTL_LOG="$TMP/systemctl.log"
cat > "$TMP/bin/incus" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
session_state() {
  if [ -n "${MOCK_SESSION_STATE_FILE:-}" ]; then
    value="$(cat "$MOCK_SESSION_STATE_FILE")"
    printf '%s\n' "$value"
    [ "$value" != active ] || printf 'check_active_reason=sshd\n' >&2
    printf 'idle\n' > "$MOCK_SESSION_STATE_FILE"
  else
    printf '%s\n' "${MOCK_VSCODE_STATE:-idle}"
    # Exercise either delivery order of Incus stdout/stderr streams.
    [ "${MOCK_VSCODE_STATE:-idle}" != active ] || printf 'check_active_reason=sshd\n' >&2
  fi
}
case "${1:-}" in
  info) exit 0 ;;
  query) exit 1 ;;
  list)
    if [ "${MOCK_UNREAD_AFTER_FENCE:-0}" = 1 ] && grep -Fxq ssh-quiesce "$MOCK_INCUS_LOG"; then exit 1; fi
    [ "${*: -1}" != ns ] || printf '%s,' "$2"; cat "$MOCK_INCUS_STATE" ;;
  exec)
    case "$*" in
      *'systemctl is-active'*)
        printf 'ssh-snapshot\n' >> "$MOCK_INCUS_LOG"
        [ "${MOCK_QUIESCE_RC:-0}" = 0 ] || exit "$MOCK_QUIESCE_RC"
        printf '%s\n' "${MOCK_QUIESCE_STATE:-snapshot:1:0}"
        ;;
      *'systemctl stop'*)
        printf 'ssh-quiesce\n' >> "$MOCK_INCUS_LOG"
        [ "${MOCK_STOP_LISTENER_RC:-0}" = 0 ] || exit "$MOCK_STOP_LISTENER_RC"
        ;;
      *'systemctl start'*)
        printf 'ssh-restore\n' >> "$MOCK_INCUS_LOG"
        case "$*" in
          *'systemctl start ssh.socket'*'systemctl start ssh'*)
            printf 'ssh-restore-order-ok\n' >> "$MOCK_INCUS_LOG"
            ;;
          *) printf 'ssh-restore-order-bad\n' >> "$MOCK_INCUS_LOG" ;;
        esac
        [ "${MOCK_RESTORE_RC:-0}" = 0 ] || exit "$MOCK_RESTORE_RC"
        ;;
      *'command -v python3'*)
        printf '%s\n' "${MOCK_PROVISIONED:-provisioned}"
        ;;
      *'diagnose-ssh'*)
        case "$*" in
          *'--env VSCODE_USER=dev -- sh -s -- diagnose-ssh') ;;
          *) exit 93 ;;
        esac
        printf 'ssh-diagnostics\n' >> "$MOCK_INCUS_LOG"
        if [ "${MOCK_LARGE_DIAGNOSTICS:-0}" = 1 ]; then
          for ((i=0;i<5000;i++)); do printf 'guest connection evidence\n'; done
          exit 0
        fi
        [ "${MOCK_DIAGNOSTICS_HANG:-0}" = 0 ] || exec tail -f /dev/null
        printf 'peer=192.0.2.45:54321 pid=123 command=sshd\n'
        exit "${MOCK_DIAGNOSTICS_RC:-0}"
        ;;
      *'check-ssh'*)
        printf 'all-user-ssh-probe\n' >> "$MOCK_INCUS_LOG"
        case "$*" in *VSCODE_USER*) exit 91 ;; esac
        session_state
        ;;
      *)
        printf 'vscode-probe\n' >> "$MOCK_INCUS_LOG"
        [ "${MOCK_VSCODE_RC:-0}" = 0 ] || exit "$MOCK_VSCODE_RC"
        session_state
        ;;
    esac
    ;;
  stop)
    printf 'stop\n' >> "$MOCK_INCUS_LOG"
    printf 'STOPPED\n' > "$MOCK_INCUS_STATE"
    ;;
  config)
    [ "${2:-}" = get ] && [ -n "${MOCK_INCUS_CONFIG:-}" ] || exit 90
    # MOCK_INCUS_CONFIG is "managed initialized ever_initialized"; "-" is unset.
    read -r managed initialized ever <<<"$MOCK_INCUS_CONFIG"
    case "$4" in
      user.subyard.managed) value=$managed ;;
      user.subyard.initialized) value=$initialized ;;
      user.subyard.ever_initialized) value=$ever ;;
      *) exit 90 ;;
    esac
    [ "$value" = - ] || printf '%s\n' "$value"
    ;;
  *) exit 90 ;;
esac
SH
chmod +x "$TMP/bin/incus"
# Synthetic profile handler keeps this test about lifecycle ordering and recovery.
cat > "$TMP/bin/fixture-owner" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
[ "$(cat "$MOCK_PROFILE_MARKER")" = managed ] || exit 0
case "$1" in
  --pause)
    # A guest-only owner has nothing to pause in a guest init never provisioned.
    [ "${MOCK_OWNER_GUEST_ONLY:-0}" = 1 ] && [ "${SUBYARD_GUEST_NEVER_PROVISIONED:-0}" = 1 ] && exit 0
    [ "${MOCK_PROFILE_PAUSE_RC:-0}" = 0 ] || exit "$MOCK_PROFILE_PAUSE_RC"
    [ "$(cat "$MOCK_PROFILE_STATE_FILE")" = active ] || exit 0
    printf 'profile-stop\n' >> "$MOCK_INCUS_LOG"
    printf 'inactive\n' > "$MOCK_PROFILE_STATE_FILE"
    printf 'paused\n'
    ;;
  --resume)
    printf 'profile-start\n' >> "$MOCK_INCUS_LOG"
    printf 'active\n' > "$MOCK_PROFILE_STATE_FILE"
    ;;
  *) exit 2 ;;
esac
SH
cat > "$TMP/bin/engine" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
[ "$1" = _profile-services ] || exit 2
case "$3" in
  --pause)
    paused="$(fixture-owner --pause)"
    [ -z "$paused" ] || printf 'fixture\n'
    ;;
  --resume)
    [ "${4:-}" = fixture ] || exit 2
    fixture-owner --resume
    ;;
  *) exit 2 ;;
esac
SH
cat > "$TMP/bin/ss" <<'SH'
#!/bin/sh
printf 'host-ss %s\n' "$*" >> "$MOCK_INCUS_LOG"
if [ "${MOCK_LARGE_DIAGNOSTICS:-0}" = 1 ]; then
  for i in $(seq 1 5000); do printf 'host connection evidence\n'; done
  exit 0
fi
printf '0 0 127.0.0.1:45678 127.0.0.1:33222 users:(("ssh",pid=456,fd=3))\n'
SH
chmod +x "$TMP/bin/ss"
chmod +x "$TMP/bin/fixture-owner" "$TMP/bin/engine"
export SUBYARD_DISPATCHER_PATH="$TMP/bin/engine"
export PATH="$TMP/bin:$PATH"
# shellcheck source=tests/helpers/test-context.sh
. "$ROOT/tests/helpers/test-context.sh"
setup_test_context "$TMP" test-project test-yard
export SSH_PORT=33222
export SUBYARD_CONFIG_LOADED=1
export SUBYARD_ENGINE_CONTEXT=1
export SUBYARD_NO_AUDIT=1
export SSH_HOST=yard-test
export PROG=yard
SUBYARD_USER="$(id -un)"
export SUBYARD_USER
export SUBYARD_YARD=test-yard
export MOCK_PROFILE_STATE_FILE="$TMP/profile.state"
export MOCK_PROFILE_MARKER="$TMP/profile-marker"
printf 'managed\n' > "$MOCK_PROFILE_MARKER"

reset_case() {
  printf 'RUNNING\n' > "$MOCK_INCUS_STATE"
  : > "$MOCK_INCUS_LOG"
  : > "$MOCK_SYSTEMCTL_LOG"
  export MOCK_PROFILE_STATE=active
  printf 'active\n' > "$MOCK_PROFILE_STATE_FILE"
  export MOCK_VSCODE_STATE=idle MOCK_VSCODE_RC=0 MOCK_QUIESCE_RC=0
  export MOCK_STOP_LISTENER_RC=0 MOCK_RESTORE_RC=0
  export MOCK_QUIESCE_STATE=snapshot:1:0
  unset MOCK_INCUS_CONFIG MOCK_PROFILE_PAUSE_RC MOCK_PROVISIONED MOCK_OWNER_GUEST_ONLY SUBYARD_GUEST_NEVER_PROVISIONED
}

reset_case
MOCK_VSCODE_STATE=active
rc=0
"$ROOT/scripts/lifecycle-guard.sh" stop > "$TMP/out" 2>&1 || rc=$?
[ "$rc" = 79 ] || fail "an active VS Code window did not refuse the stop with its own status: $rc"
grep -Fq 'close remote clients and shells' "$TMP/out" \
  || fail "active-window failure has no repair guidance: $(tr '\n' ' ' < "$TMP/out")"
grep -Fq "ssh-agent lock" "$TMP/out" \
  || fail "active-session failure does not name the SSH agent forwarder: $(tr '\n' ' ' < "$TMP/out")"
if grep -Fxq stop "$MOCK_INCUS_LOG"; then fail "active-window guard reached incus stop"; fi
grep -Fxq ssh-restore "$MOCK_INCUS_LOG" || fail "blocked stop did not restore the SSH listener"
grep -Fq '127.0.0.1:45678 127.0.0.1:33222 users:(("ssh",pid=456,fd=3))' "$TMP/out" \
  || fail 'host-side client identity missing'
grep -Fxq 'host-ss -Htnp state established ( dst 127.0.0.1 and dport = :33222 )' "$MOCK_INCUS_LOG" \
  || fail 'host diagnostics did not use the configured SSH destination port'
[ "$(grep -cFx 'check_active_reason=sshd' "$TMP/out")" = 1 ] || fail 'stop did not report original reason once'
grep -Fq 'peer=192.0.2.45:54321 pid=123 command=sshd' "$TMP/out" \
  || fail 'active-session refusal omitted SSH diagnostics'
diagnostic_line="$(grep -nFx ssh-diagnostics "$MOCK_INCUS_LOG" | cut -d: -f1)"
listener_line="$(grep -nFx ssh-restore "$MOCK_INCUS_LOG" | cut -d: -f1)"
[ "$diagnostic_line" -lt "$listener_line" ] || fail 'SSH diagnostics ran after listener restoration'
grep -Fxq ssh-restore-order-ok "$MOCK_INCUS_LOG" \
  || fail "SSH socket was not restored before the service"
grep -Fxq profile-stop "$MOCK_INCUS_LOG" || fail "active-window stop did not pause the profile"
grep -Fxq profile-start "$MOCK_INCUS_LOG" || fail "active-window refusal did not resume the profile"
profile_start_line="$(grep -nFx profile-start "$MOCK_INCUS_LOG" | cut -d: -f1)"
restore_line="$(grep -nFx ssh-restore "$MOCK_INCUS_LOG" | cut -d: -f1)"
[ "$restore_line" -lt "$profile_start_line" ] \
  || fail "active-window refusal resumed the profile before restoring SSH"
# A cancelled stop starts the listener again when it can no longer read the yard state.
reset_case
MOCK_VSCODE_STATE=active
rc=0
MOCK_UNREAD_AFTER_FENCE=1 "$ROOT/scripts/lifecycle-guard.sh" stop > "$TMP/out" 2>&1 || rc=$?
[ "$rc" = 79 ] || fail "an unreadable state changed the refusal of a cancelled stop: $rc"
grep -Fxq ssh-restore "$MOCK_INCUS_LOG" || fail 'an unreadable state left the SSH listener stopped'
grep -Fxq profile-start "$MOCK_INCUS_LOG" || fail 'an unreadable state left the profile paused'
reset_case
MOCK_VSCODE_STATE=active
export MOCK_DIAGNOSTICS_RC=1
if "$ROOT/scripts/lifecycle-guard.sh" stop > "$TMP/out" 2>&1; then
  fail 'failed SSH diagnostics bypassed the stop refusal'
fi
grep -Fq 'SSH guard diagnostics unavailable or incomplete' "$TMP/out" \
  || fail 'failed SSH diagnostics were not identified'
grep -Fq 'An SSH connection is still active' "$TMP/out" || fail 'diagnostics replaced the refusal'
grep -Fxq ssh-restore "$MOCK_INCUS_LOG" || fail 'failed diagnostics prevented listener restoration'
if grep -Fxq stop "$MOCK_INCUS_LOG"; then fail 'failed diagnostics reached incus stop'; fi
unset MOCK_DIAGNOSTICS_RC
reset_case
MOCK_VSCODE_STATE=active
export MOCK_DIAGNOSTICS_HANG=1
started=$SECONDS
rc=0
timeout --kill-after=1s 10s "$ROOT/scripts/lifecycle-guard.sh" stop > "$TMP/out" 2>&1 || rc=$?
[ "$rc" = 79 ] || fail "hanging diagnostic did not produce the stop refusal: $rc"
[ "$((SECONDS - started))" -le 9 ] || fail 'hanging diagnostic exceeded its refusal bound'
grep -Fq 'SSH guard diagnostics unavailable or incomplete' "$TMP/out" || fail 'diagnostic deadline missing'
grep -Fq 'An SSH connection is still active' "$TMP/out" || fail 'hanging diagnostic replaced the refusal'
grep -Fxq ssh-restore "$MOCK_INCUS_LOG" || fail 'hanging diagnostic prevented listener restoration'
if grep -Fxq stop "$MOCK_INCUS_LOG"; then fail 'hanging diagnostic permitted shutdown'; fi
unset MOCK_DIAGNOSTICS_HANG
reset_case
MOCK_VSCODE_STATE=active
export MOCK_LARGE_DIAGNOSTICS=1
if "$ROOT/scripts/lifecycle-guard.sh" stop > "$TMP/out" 2>&1; then
  fail 'large diagnostics bypassed the stop refusal'
fi
unset MOCK_LARGE_DIAGNOSTICS
if grep -Fq 'diagnostics unavailable or incomplete' "$TMP/out"; then
  fail 'bounded diagnostics closed the producer early under pipefail'
fi
[ "$(grep -c '^host connection evidence' "$TMP/out")" = 20 ] || fail 'host diagnostics exceeded the line cap'
[ "$(wc -c < "$TMP/out")" -lt 15000 ] || fail 'guest diagnostics exceeded the byte cap'
reset_case
MOCK_VSCODE_STATE=active
"$ROOT/scripts/lifecycle-guard.sh" stop --force > "$TMP/out" 2>&1
grep -Fq 'bypasses the active SSH connection guard' "$TMP/out" \
  || fail "forced active stop emitted no warning"
grep -Fxq stop "$MOCK_INCUS_LOG" || fail "--force did not reach incus stop"
if grep -Fxq ssh-diagnostics "$MOCK_INCUS_LOG"; then fail "forced stop collected refusal diagnostics"; fi
reset_case
"$ROOT/scripts/lifecycle-guard.sh" stop > "$TMP/out" 2>&1
probe_line="$(grep -nFx vscode-probe "$MOCK_INCUS_LOG" | cut -d: -f1)"
quiesce_line="$(grep -nFx ssh-quiesce "$MOCK_INCUS_LOG" | cut -d: -f1)"
snapshot_line="$(grep -nFx ssh-snapshot "$MOCK_INCUS_LOG" | cut -d: -f1)"
stop_line="$(grep -nFx stop "$MOCK_INCUS_LOG" | cut -d: -f1)"
if grep -Fxq ssh-diagnostics "$MOCK_INCUS_LOG"; then fail "idle stop collected refusal diagnostics"; fi
profile_stop_line="$(grep -nFx profile-stop "$MOCK_INCUS_LOG" | cut -d: -f1)"
profile_start_line="$(grep -nFx profile-start "$MOCK_INCUS_LOG" | cut -d: -f1)"
if [ "$snapshot_line" -ge "$quiesce_line" ] || [ "$quiesce_line" -ge "$profile_stop_line" ] \
    || [ "$profile_stop_line" -ge "$probe_line" ] || [ "$probe_line" -ge "$stop_line" ] \
    || [ "$stop_line" -ge "$profile_start_line" ]; then
  fail "idle stop did not run quiesce -> profile pause -> probe -> stop -> profile resume"
fi

reset_case
MOCK_VSCODE_RC=9
rc=0
"$ROOT/scripts/lifecycle-guard.sh" stop > "$TMP/out" 2>&1 || rc=$?
[ "$rc" = 1 ] || fail "an unknown VS Code state ended with $rc, not the plain refusal"
grep -Fq 'could not verify' "$TMP/out" || fail "unknown-state failure is unclear"
if grep -Fxq stop "$MOCK_INCUS_LOG"; then fail "unknown-state guard reached incus stop"; fi
grep -Fxq ssh-restore "$MOCK_INCUS_LOG" || fail "unknown-state stop did not restore SSH"
grep -Fxq profile-stop "$MOCK_INCUS_LOG" || fail "unknown-state stop did not pause the profile"
grep -Fxq profile-start "$MOCK_INCUS_LOG" || fail "unknown-state stop did not resume the profile"

# An operator-approved restart keeps the fence and probe but reports live sessions.
for approved in active unknown idle; do
  reset_case
  if [ "$approved" = unknown ]; then MOCK_VSCODE_RC=9; else MOCK_VSCODE_STATE="$approved"; fi
  "$ROOT/scripts/lifecycle-guard.sh" stop --interrupt-sessions > "$TMP/out" 2>&1 \
    || fail "approved stop refused $approved sessions: $(tr '\n' ' ' < "$TMP/out")"
  grep -Fxq stop "$MOCK_INCUS_LOG" || fail "approved stop with $approved sessions did not reach incus stop"
  grep -Fxq ssh-quiesce "$MOCK_INCUS_LOG" || fail "approved stop skipped the SSH listener fence"
  grep -Fxq vscode-probe "$MOCK_INCUS_LOG" || fail "approved stop skipped the session probe"
  grep -Fxq profile-stop "$MOCK_INCUS_LOG" || fail "approved stop did not pause the profile"
  if grep -Fxq ssh-restore "$MOCK_INCUS_LOG"; then fail "approved stop restored the SSH listener"; fi
  case "$approved" in
    active) [ "$(grep -cFx 'check_active_reason=sshd' "$TMP/out")" = 1 ] || fail 'approved interruption reason was repeated'
      grep -Fq 'interrupting active SSH connections' "$TMP/out" \
      || fail "approved stop did not report interrupted sessions" ;;
    unknown) grep -Fq 'could not verify SSH connections' "$TMP/out" \
      || fail "approved stop did not report the unknown session state" ;;
    idle) if grep -Fq '[warn]' "$TMP/out"; then fail "approved idle stop warned: $(tr '\n' ' ' < "$TMP/out")"; fi ;;
  esac
done
for misuse in "start --interrupt-sessions" "stop --interrupt-sessions --force" "stop --interrupt-sessions --reconcile"; do
  reset_case
  # shellcheck disable=SC2086 # The case lists whole argument vectors.
  if "$ROOT/scripts/lifecycle-guard.sh" $misuse > "$TMP/out" 2>&1; then
    fail "guard accepted '$misuse'"
  fi
  grep -Fq 'needs an ordinary stop' "$TMP/out" || fail "'$misuse' refusal is unclear"
  if grep -Fxq stop "$MOCK_INCUS_LOG"; then fail "'$misuse' reached incus stop"; fi
done

reset_case
MOCK_STOP_LISTENER_RC=9
if "$ROOT/scripts/lifecycle-guard.sh" stop > "$TMP/out" 2>&1; then
  fail "stop accepted a failed SSH-listener quiescence"
fi
grep -Fq 'could not pause new SSH connections' "$TMP/out" \
  || fail "listener-quiescence failure is unclear"
grep -Fxq ssh-restore "$MOCK_INCUS_LOG" \
  || fail "partial listener quiescence did not restore the original state"
if grep -Fxq stop "$MOCK_INCUS_LOG"; then fail "failed listener quiescence reached incus stop"; fi

reset_case
MOCK_QUIESCE_STATE=unsupported
if "$ROOT/scripts/lifecycle-guard.sh" stop > "$TMP/out" 2>&1; then
  fail "stop accepted an unsupported SSH KillMode"
fi
grep -Fq 'KillMode' "$TMP/out" || fail "unsupported SSH listener failure is unclear"
if grep -Fxq ssh-quiesce "$MOCK_INCUS_LOG"; then fail "unsupported listener was stopped"; fi

reset_case
MOCK_QUIESCE_RC=9
if "$ROOT/scripts/lifecycle-guard.sh" stop > "$TMP/out" 2>&1; then
  fail "stop accepted unavailable listener state"
fi
if grep -Fxq ssh-quiesce "$MOCK_INCUS_LOG"; then fail "unavailable listener was stopped"; fi

reset_case
MOCK_VSCODE_STATE=active
"$ROOT/scripts/lifecycle-guard.sh" stop --reconcile > "$TMP/out" 2>&1
grep -Fxq stop "$MOCK_INCUS_LOG" || fail "reconcile stop did not reach incus stop"
if grep -Fxq ssh-snapshot "$MOCK_INCUS_LOG"; then fail "reconcile stop entered the session guard"; fi

reset_case
printf 'unmanaged\n' > "$MOCK_PROFILE_MARKER"
"$ROOT/scripts/lifecycle-guard.sh" stop > "$TMP/out" 2>&1
if grep -Fxq profile-stop "$MOCK_INCUS_LOG" || grep -Fxq profile-start "$MOCK_INCUS_LOG"; then
  fail "unmanaged profile service was mutated"
fi
printf 'managed\n' > "$MOCK_PROFILE_MARKER"

reset_case
export MOCK_PROFILE_STATE=inactive
printf 'inactive\n' > "$MOCK_PROFILE_STATE_FILE"
"$ROOT/scripts/lifecycle-guard.sh" stop > "$TMP/out" 2>&1
if grep -Fxq profile-stop "$MOCK_INCUS_LOG" || grep -Fxq profile-start "$MOCK_INCUS_LOG"; then
  fail "inactive profile service was mutated"
fi

# Closing SSH children get the same grace when no owner service was paused.
reset_case
printf 'inactive\n' > "$MOCK_PROFILE_STATE_FILE"
export MOCK_SESSION_STATE_FILE="$TMP/closing-session"
printf 'active\n' > "$MOCK_SESSION_STATE_FILE"
if ! "$ROOT/scripts/lifecycle-guard.sh" stop > "$TMP/out" 2>&1; then
  fail 'closing SSH child was refused immediately when no profile was paused'
fi
unset MOCK_SESSION_STATE_FILE
[ "$(grep -cFx vscode-probe "$MOCK_INCUS_LOG")" = 2 ] || fail 'stop did not observe SSH child exit'
grep -Fxq stop "$MOCK_INCUS_LOG" || fail 'closed SSH child prevented stop'
if grep -Fq check_active_reason= "$TMP/out"; then fail 'successful closing-session stop printed a reason'; fi
if grep -Fxq profile-stop "$MOCK_INCUS_LOG" || grep -Fxq profile-start "$MOCK_INCUS_LOG"; then
  fail 'closing-session wait mutated an inactive profile'
fi
reset_case
printf 'inactive\n' > "$MOCK_PROFILE_STATE_FILE"
MOCK_VSCODE_STATE=active
if "$ROOT/scripts/lifecycle-guard.sh" stop > "$TMP/out" 2>&1; then
  fail 'persistent SSH session without paused profiles bypassed refusal'
fi
if grep -Fxq stop "$MOCK_INCUS_LOG"; then fail 'persistent session reached shutdown'; fi

printf 'STOPPED\n' > "$MOCK_INCUS_STATE"
: > "$MOCK_INCUS_LOG"
"$ROOT/scripts/lifecycle-guard.sh" stop > "$TMP/out" 2>&1
if grep -Fxq vscode-probe "$MOCK_INCUS_LOG"; then fail "already-stopped yard ran the VS Code probe"; fi

# A failed first init can already have installed owner services, such as a host
# broker whose transport holds an SSH session: stop pauses every installed one.
# In a guest init never provisioned, a guest-only owner has nothing to pause and
# the session check covers all users, since the developer account may not exist.
reset_case
export MOCK_INCUS_CONFIG="true false -" MOCK_PROVISIONED=unprovisioned
"$ROOT/scripts/lifecycle-guard.sh" stop > "$TMP/out" 2>&1 \
  || fail "never-provisioned stop with an installed host owner refused: $(tr '\n' ' ' < "$TMP/out")"
grep -Fxq profile-stop "$MOCK_INCUS_LOG" || fail "never-provisioned stop did not pause the installed owner"
grep -Fxq profile-start "$MOCK_INCUS_LOG" || fail "never-provisioned stop did not resume the installed owner"
grep -Fxq ssh-quiesce "$MOCK_INCUS_LOG" || fail "never-provisioned stop skipped the SSH listener fence"
grep -Fxq all-user-ssh-probe "$MOCK_INCUS_LOG" || fail "never-provisioned stop skipped the all-user session probe"
if grep -Fxq vscode-probe "$MOCK_INCUS_LOG"; then fail "never-provisioned stop probed the developer account"; fi
grep -Fxq stop "$MOCK_INCUS_LOG" || fail "never-provisioned stop did not reach incus stop"
reset_case
export MOCK_INCUS_CONFIG="true false -" MOCK_PROVISIONED=unprovisioned MOCK_OWNER_GUEST_ONLY=1 MOCK_PROFILE_PAUSE_RC=2
"$ROOT/scripts/lifecycle-guard.sh" stop > "$TMP/out" 2>&1 \
  || fail "never-provisioned stop with a guest-only owner refused: $(tr '\n' ' ' < "$TMP/out")"
if grep -Fxq profile-stop "$MOCK_INCUS_LOG"; then fail "guest-only owner paused in a never-provisioned guest"; fi
reset_case
export MOCK_INCUS_CONFIG="true false -" MOCK_PROVISIONED=unprovisioned MOCK_VSCODE_STATE=active
if "$ROOT/scripts/lifecycle-guard.sh" stop > "$TMP/out" 2>&1; then
  fail "never-provisioned stop crossed an active SSH session"
fi
if grep -Fxq stop "$MOCK_INCUS_LOG"; then fail "never-provisioned active-session guard reached incus stop"; fi
# A provisioned guest, a working yard whose re-init failed and a yard from a
# release before the completion mark pause strictly.
for config in "true false -:provisioned" "true false true:unprovisioned" "true true -:unprovisioned"; do
  reset_case
  export MOCK_INCUS_CONFIG="${config%%:*}" MOCK_PROVISIONED="${config#*:}" MOCK_OWNER_GUEST_ONLY=1 MOCK_PROFILE_PAUSE_RC=2
  if "$ROOT/scripts/lifecycle-guard.sh" stop > "$TMP/out" 2>&1; then
    fail "stop with '$config' accepted a failed owner-service pause"
  fi
  grep -Fq 'could not pause profile owner services' "$TMP/out" || fail "pause failure with '$config' is unclear"
  if grep -Fxq stop "$MOCK_INCUS_LOG"; then fail "failed pause with '$config' reached incus stop"; fi
done

printf 'ok: yard stop protects active VS Code Remote-SSH state\n'
