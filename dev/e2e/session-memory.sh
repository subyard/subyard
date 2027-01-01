#!/usr/bin/env bash
# An agent session that uses too much memory ends alone: a real yard on a disposable VM. The fixtures that fill
# memory end by themselves; the avalanche also meets the limits of the yard before it can reach the VM's memory.
# shellcheck disable=SC2024 # Root reads the journals; the caller owns the logs in its state directory.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
LANE='session-memory'
# shellcheck source=dev/e2e/lib-interrupt.sh
. "$ROOT/dev/e2e/lib-interrupt.sh"

guest() { incus exec "yard-$NAME" --project "subyard-$NAME" -- "$@"; }
in_yard() { yard -Y "$NAME" shell -- python3 -B /tmp/session-memory-yard.py "$@"; }
wall() { # KEY VALUE: a limit of the running yard for the time of one check
  incus config set "yard-$NAME" "$1=$2" --project "subyard-$NAME" || die "cannot set $1"
}
share() { # PERCENT of the memory that the next session gets
  local total
  total="$(guest awk '/^MemTotal/ {print $2}' /proc/meminfo)"
  guest runuser -u dev -- /usr/bin/python3 -IS /usr/local/share/subyard/skills/subyard-cleanup/agent-processes.py limits > "$STATE/limits"
  grep -qx "MemoryMax=$((total * 1024 * $1 / 100))" "$STATE/limits" || die "a new session does not get $1 %"
}
permit() { # MEMORY CHECK...: lets these checks use memory in this yard, which must show at most MEMORY MiB
  local memory="$1"
  shift
  jq -n --arg yard "$NAME" --arg machine "$(guest cat /etc/machine-id)" --argjson memory "$memory" \
    '{yard: $yard, machine: $machine, memory: $memory, checks: $ARGS.positional}' --args "$@" |
    guest sh -c 'umask 022; cat > /run/subyard-session-memory-lane.json'
}
shortage() { # the check, with the PIDs that its processes have on the host in $STATE/hogs
  local sampler result=0
  : > "$STATE/hogs"
  while :; do pgrep -f 'python3 .*/hog\.py ' >> "$STATE/hogs" || true; sleep 0.5; done &
  sampler=$!
  in_yard shortage > "$STATE/shortage.log" 2>&1 || result=$?
  kill "$sampler"
  wait "$sampler" 2>/dev/null || true
  cat "$STATE/shortage.log"
  [ "$result" = 0 ] || die 'the shortage check failed'
}
victim() { grep -qx "$1" "$STATE/hogs" || die "$2 ended process $1, which is not of the check"; }
yard_pid() { incus query "/1.0/instances/yard-$NAME/state?project=subyard-$NAME" | jq .pid; }
host_services() { systemctl show incus ssh systemd-journald -p MainPID --value | tr '\n' ' '; }

prepare_owner
launcher="$(native_owner bash -c '. "$1/tests/helpers/release-candidate.sh"; release_candidate_install "$1" "$2"' _ "$ROOT" "$STATE")"
configure_yard
sed -i 's/^ENVIRONMENT_PROFILES=.*/ENVIRONMENT_PROFILES=herdr/' "$SUBYARD_CONFIG_HOME/yards/$NAME/config.env"
printf 'SESSION_MEMORY_PERCENT=50\nSESSION_SWAP_PERCENT=0\n' >> "$SUBYARD_CONFIG_HOME/yards/$NAME/config.env"
yard -Y "$NAME" init --yes
yard -Y "$NAME" start --yes
yard -Y "$NAME" herdr up --yes
guest tee /tmp/session-memory-yard.py < "$ROOT/dev/e2e/session-memory-yard.py" > /dev/null

share 50
started="$(yard_pid)"
yard -Y "$NAME" config unset SESSION_MEMORY_PERCENT --scope yard --yes
yard -Y "$NAME" config unset SESSION_SWAP_PERCENT --scope yard --yes
yard -Y "$NAME" init --yes
share 75
[ "$(yard_pid)" = "$started" ] || die 'the settings restarted the yard'
printf 'evidence: session_memory_settings=PASS\n'

for check in avalanche build shortage; do
  if in_yard "$check" > "$STATE/refused" 2>&1 || ! grep "$check: refused: " "$STATE/refused"; then
    die "$check starts without the permit of the lane"
  fi
done
total="$(awk '/^MemTotal/ {print int($2 / 1024)}' /proc/meminfo)"
wall limits.memory "$((total * 6 / 10))MiB"
wall limits.processes 4000
permit "$((total * 6 / 10))" avalanche
in_yard avalanche
printf 'evidence: session_memory_avalanche=PASS\n'

wall limits.memory ''
permit "$total" build shortage
in_yard build
before="$(host_services)"
sudo -n systemctl stop earlyoom 2>/dev/null || true
since="$(date '+%F %T')"
shortage
sudo -n journalctl -k --since "$since" --no-pager -o cat > "$STATE/kernel.log"
event="$(grep -m 1 'oom-kill:.*global_oom.*subyard-agent-' "$STATE/kernel.log")" || die 'the kernel ended no session'
victim "$(sed -n 's/.*,pid=\([0-9]*\),.*/\1/p' <<< "$event")" 'the kernel'
session="$(sed -n 's/.*task_memcg=.*\/\(subyard-agent-[0-9-]*\)\.scope.*/\1/p' <<< "$event")"
grep -Eq "$session: ended because (the whole machine ran out of memory|memory ran out, by .* or on the whole machine)" "$STATE/shortage.log" || die "$session does not name the reason of its end"
[ "$(host_services)" = "$before" ] || die 'a shortage on the whole host ended a host service'
command -v earlyoom >/dev/null || sudo -n env DEBIAN_FRONTEND=noninteractive apt-get install -y -q earlyoom > "$STATE/earlyoom.log" 2>&1
sudo -n swapoff -a # free swap would keep earlyoom waiting until the kernel acts
sudo -n systemctl restart earlyoom
since="$(date '+%F %T')"
shortage
sudo -n systemctl stop earlyoom
[ "$(host_services)" = "$before" ] || die 'earlyoom ended a host service'
sudo -n journalctl -u earlyoom --since "$since" --no-pager -o cat > "$STATE/earlyoom.log"
grep -q 'sending SIG[A-Z]* to process' "$STATE/earlyoom.log" || die 'earlyoom did not act'
while read -r killed; do victim "$killed" earlyoom; done < <(sed -n 's/.*sending SIG[A-Z]* to process \([0-9]*\) .*/\1/p' "$STATE/earlyoom.log")
printf 'evidence: session_memory_shortage=PASS seconds=%s\n' "$SECONDS"
