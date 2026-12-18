# shellcheck shell=bash
# Quiesce a disposable installation's yard-state refresh before its state root is removed.
#
# A yard command leaves a detached yard-state worker of the installed release, which writes the
# data home after the command returns. Its next run is a transient user timer named after the
# store root. Stop both timer slots, then wait for every process running from the state root.
# Usage: yard_state_quiesce LABEL STATE_ROOT DATA_HOME
# Returns 1 and names the remaining processes on stderr when they outlive the wait.
yard_state_quiesce() {
  local label="$1" root="$2" data="$3" unit processes='' attempt
  unit="subyard-yard-state-$(printf '%s' "$data/yard-state" | sha256sum | cut -c1-8)"
  systemctl --user stop "$unit-a.timer" "$unit-b.timer" >/dev/null 2>&1 || true
  for ((attempt = 0; attempt < 300; attempt++)); do
    # Processes exiting during the scan make find fail; its matches still count.
    processes="$(sudo -n find /proc -mindepth 2 -maxdepth 2 -name exe -lname "$root/*" -printf '%h\n' 2>/dev/null)" || :
    [ -n "$processes" ] || return 0
    sleep 0.2
  done
  printf '%s cleanup=state-processes-remain\n' "$label" >&2
  ps -o pid=,user=,args= -p "$(sed 's|^/proc/||' <<<"$processes" | paste -sd, -)" >&2 || true
  return 1
}
