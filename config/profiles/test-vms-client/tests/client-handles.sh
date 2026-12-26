#!/usr/bin/env bash
# Session lease handles: acquire once, exec in separate processes, release, keeper fencing.
set -euo pipefail
PROFILE="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CLIENT="$PROFILE/skills/subyard-test-vms/client.sh"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/subyard-test-vms-client.XXXXXX")"
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
stop_keepers() {
  local ready
  for ready in "$TMP"/client/handles/*/keeper.ready; do
    [ -f "$ready" ] && kill -KILL "$(cut -d' ' -f1 "$ready")" >/dev/null 2>&1 || true
  done
}
trap '
  if [ "$?" -ne 0 ]; then ls -AR "$TMP/client/handles" >&2 || true; fi
  stop_keepers
  rm -rf "$TMP"
' EXIT

mkdir -p "$TMP/bin" "$TMP/routes/test-yard/current" "$TMP/vm"
: > "$TMP/resources.json"
ssh-keygen -q -t ed25519 -N '' -f "$TMP/bastion-key"
read -r key_type key_blob _ < "$TMP/bastion-key.pub"
printf 'subyard-e2e-route-v1\nhostname\t127.0.0.1\nport\t22\nhost_key_alias\tsubyard-e2e-bastion\n' \
  > "$TMP/routes/test-yard/current/route.tsv"
printf 'subyard-e2e-bastion %s %s\n' "$key_type" "$key_blob" > "$TMP/routes/test-yard/current/known_hosts"
printf '%s\n' '{"target":{"yard":{"name":"hermes","project":"subyard-hermes","instance":"yard"}}}' > "$TMP/facts.json"

# The fake transport answers the forced facade and runs guest commands in one
# persistent directory, standing in for the leased VM's root filesystem.
cat > "$TMP/bin/ssh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
command="${!#}"
host='' config='' previous=''
for argument in "$@"; do
  case "$argument" in subyard-e2e-bastion|e2e-vm-1|e2e-vm-2) host="$argument" ;; esac
  [ "$previous" != -F ] || config="$argument"
  previous="$argument"
done
log() { printf '%s\n' "$*" >> "$FAKE/facade.log"; }
busy() {
  printf '%s\n' '{"schema_version":1,"status":"error","code":"busy","state":"held","reason":"busy","owner":{"display_label":"Other#run-a","yard":"other","project":"Other","run":"run-a","purpose":"tests","acquired_at":"2026-08-24T12:00:00Z","expires_at":"2026-08-24T12:20:00Z"},"message":"requested slot is unavailable"}'
}
grant() {
  jq -cn --arg yard "$1" --arg project "$2" --arg run "$3" --arg purpose "$4" \
    '{schema_version:1,status:"ok",grant:{environment:{type:"subyard-pair",vm_count:1,cpu_per_vm:2,
      memory_per_vm:"4GiB",disk_per_vm:"20GiB",lifecycle:"disposable-v1"},
      base_fingerprint:("a" * 64),slot_id:"slot-002",resource_generation:1,lease_id:"aabbccdd",
      lease_epoch:2,capability:"eeff0011",data_user:"subyard-e2e-slot-2",
      context:{schema_version:2,yard:$yard,project:$project,run:$run,purpose:$purpose},
      targets:[{selector:1,name:"e2e-vm-1",address:"10.42.2.11",host_key_type:"ssh-ed25519",host_key_blob:"YWJjZA=="}]}}'
}
if [ "$host" != subyard-e2e-bastion ]; then
  [ "$host" = e2e-vm-1 ] || exit 255
  grep -Fq 'User root' "$config" || exit 254
  log "guest-start $command"
  rc=0
  (cd "$FAKE/vm" && bash -c "$command") || rc=$?
  log "guest-end $rc"
  exit "$rc"
fi
if [ -e "$FAKE/denied" ]; then
  printf 'subyard-e2e-agent@bastion: Permission denied (publickey).\n' >&2
  exit 255
fi
case "$command" in
  status)
    log status
    capabilities='["attribution-v2","environment-acquire-v3","disposable-v1","vm-count-v1","disk-size-v1"]'
    [ ! -e "$FAKE/v4" ] || capabilities='["attribution-v2","environment-acquire-v3","disposable-v1","vm-count-v1","disk-size-v1","process-acquire-v4"]'
    [ ! -e "$FAKE/lease-logs" ] || capabilities="$(jq -c '. + ["lease-logs-v1"]' <<<"$capabilities")"
    [ ! -e "$FAKE/error-journal" ] || capabilities="$(jq -c '. + ["error-journal-v1"]' <<<"$capabilities")"
    jq -cn --argjson capabilities "$capabilities" --slurpfile resources "$FAKE/resources.json" '
      {schema_version:1,status:"ok",capabilities:$capabilities,
       pool:{schema_version:2,slots:[{slot_id:"slot-002",state:"available",resource_generation:1,lease_epoch:1}]}} |
      if $resources[0] then .resources = $resources[0] else . end' |
      if [ -f "$FAKE/held" ]; then
        jq -c '.pool.slots[0] |= (.state = "quarantined" | .hold_level = 2 | .hold_until = "2999-01-01T00:00:00Z")'
      else cat; fi
    ;;
  acquire-v3\ *|acquire-v4\ *)
    read -r protocol _ _ _ yard project run purpose _ _ slot count _ <<<"$command"
    log "$protocol yard=$yard project=$project purpose=$purpose slot=$slot count=${count:-}"
    case "$(cat "$FAKE/scenario" 2>/dev/null || true)" in
      slot-held)
        busy
        exit 0 ;;
      slot-*)
        state="$(cat "$FAKE/scenario")"
        state="${state#slot-}"
        jq -cn --arg state "$state" '{schema_version:1,status:"error",code:"busy",
          state:$state,reason:$state,message:"requested slot is unavailable"}'
        exit 0 ;;
      race-success|race-timeout)
        attempt="$(grep -c "^$protocol " "$FAKE/facade.log")"
        if [ "$attempt" = 1 ]; then
          printf '%s\n' '{"schema_version":1,"status":"error","code":"capacity","reason":"memory","message":"insufficient memory"}'
          exit 0
        elif [ "$attempt" = 2 ] || [ "$(cat "$FAKE/scenario")" = race-timeout ]; then
          printf '%s\n' '{"schema_version":1,"status":"error","code":"busy","state":"provisioning","reason":"provisioning","message":"requested slot is unavailable"}'
          exit 0
        elif [ "$attempt" = 3 ]; then
          busy
          exit 0
        fi
        ;;
      busy|busy-wait)
        busy
        exit 0 ;;
      capacity)
        printf '%s\n' '{"schema_version":1,"status":"error","code":"capacity","reason":"memory","message":"insufficient memory"}'
        exit 0 ;;
      updating)
        printf '%s\n' '{"schema_version":1,"status":"error","code":"capacity","reason":"disk","message":"Incus in the test yard is being updated"}'
        exit 0 ;;
      provisioning-quarantine)
        printf '%s\n' '{"schema_version":1,"status":"error","code":"quarantined","message":"slot provisioning failed"}'
        exit 0 ;;
    esac
    if [ "$protocol" = acquire-v4 ]; then
      printf '%s\n' '{"schema_version":1,"status":"reserved","grant":{"slot_id":"slot-002","lease_id":"aabbccdd","lease_epoch":2,"capability":"eeff0011"}}'
    fi
    grant "$yard" "$project" "$run" "$purpose"
    if [ "$protocol" = acquire-v4 ]; then
      while IFS= read -r line; do
        if [ "$line" = ack ]; then
          # The detached keeper must already own the lease when the grant is acknowledged.
          for ready in "$FAKE"/client/handles/*/keeper.ready; do [ -s "$ready" ] && log ack-after-keeper; done
          log ack
          break
        fi
      done
    fi
    ;;
  renew\ *)
    if [ -e "$FAKE/renew-transport-fails" ]; then log renew-transport-failure; exit 255; fi
    if [ -e "$FAKE/renew-delay" ]; then
      # The request is accepted only after transport latency; a killed transport never arrives.
      log connect-renew
      sleep 3
    fi
    log renew
    if [ -e "$FAKE/renew-fails" ]; then
      printf '%s\n' '{"schema_version":1,"status":"error","code":"lease_lost","message":"lease is no longer current"}'
    else
      printf '%s\n' '{"schema_version":1,"status":"ok","expires_at":"2026-08-24T12:20:00Z"}'
    fi
    ;;
  release\ *)
    log release
    if [ -e "$FAKE/release-error-code-ok" ]; then
      printf '%s\n' '{"schema_version":1,"status":"error","code":"ok"}'
    elif [ -e "$FAKE/release-rejected" ]; then
      printf '%s\n' '{"schema_version":1,"status":"error","code":"quarantined","message":"slot fencing or stop failed"}'
    elif [ -e "$FAKE/renew-fails" ]; then
      printf '%s\n' '{"schema_version":1,"status":"error","code":"lease_lost","message":"lease is no longer current"}'
    else
      printf '%s\n' '{"schema_version":1,"status":"ok","message":"released"}'
    fi
    ;;
  logs-v1\ *)
    read -r _ client slot count <<<"$command"
    log "logs-v1 slot=$slot count=$count client=$client"
    if [ -e "$FAKE/lease-logs-empty" ]; then
      printf '%s\n' '{"schema_version":1,"status":"ok","events":[]}'
      exit 0
    fi
    jq -cn '{schema_version:1,status:"ok",events:[
      {kind:"lease.stale_generation",timestamp:"2026-08-24T11:30:00Z",slot_id:"slot-002",resource_generation:9,lease_epoch:2},
      {kind:"lease.stop_succeeded",timestamp:"2026-08-24T11:00:00Z",slot_id:"slot-002",lease_epoch:1},
      {kind:"lease.release",timestamp:"2026-08-24T12:00:00Z",slot_id:"slot-002",resource_generation:1,lease_epoch:2},
      {kind:"lease.stop_failed",timestamp:"2026-08-24T12:01:05Z",slot_id:"slot-002",lease_epoch:2,duration_ms:64800,
        error:"drain step fence-and-stop: incus stop: context deadline exceeded\nconsole tail:\n  [ ok ] phase=forged\u001b[0m\nA stop job is running for fixture.service"},
      {kind:"slot.quarantined",timestamp:"2026-08-24T12:01:06Z",slot_id:"slot-002",lease_epoch:2,incident_id:"01795371892254664249-1843ff2f64712754"}]}'
    ;;
  errors-v1\ *)
    read -r _ client slot count <<<"$command"
    log "errors-v1 slot=$slot count=$count client=$client"
    # Another holder's older quarantine of the same slot precedes this lease's own.
    jq -cn --arg own "$([ "$client" != - ] && echo 1)" --arg now "$(date -u +%Y-%m-%dT%H:%M:%SZ)" '{schema_version:1,status:"ok",errors:[
      {schema_version:1,event_id:"01795371800000000000-0000000000000001",timestamp:"2026-08-24T11:00:00Z",sequence:1,
        kind:"slot.quarantined",slot_id:"slot-002",lease_epoch:1,outcome:"error",incident_id:"01795371800000000000-00000000000000aa"},
      {schema_version:1,event_id:"01795371892254664249-0000000000000002",timestamp:$now,sequence:2,
        kind:"lease.stop_failed",slot_id:"slot-002",lease_epoch:2,step:"fence-and-stop",outcome:"timeout",duration_ms:64800,
        own:($own == "1")},
      {schema_version:1,event_id:"01795371892254664249-0000000000000003",timestamp:$now,sequence:3,
        kind:"slot.quarantined",slot_id:"slot-002",lease_epoch:2,step:"fence-and-stop",outcome:"timeout",
        incident_id:"01795371892254664249-1843ff2f64712754",own:($own == "1")}]}' |
      # After many failed recoveries the quarantine itself left the requested tail.
      if [ -f "$FAKE/recovery-tail" ]; then
        jq -c '.errors |= [.[0], (.[2] | .kind = "recovery.failed" | .step = "recovery" | .recovery_attempt = 21)]'
      elif [ -f "$FAKE/held" ]; then
        # The fifth quarantine started a hold; an earlier hold of the slot has ended.
        jq -c '.errors |= [(.[0] | .hold_until = "2000-01-01T00:00:00Z" | .hold_level = 1),
          (.[0] | .kind = "slot.hold_ended" | del(.outcome) | .hold_reason = "expired"), .[1],
          (.[2] | .hold_until = "2999-01-01T00:00:00Z" | .hold_level = 2)]'
      else cat; fi
    ;;
  *) log "rejected $command"; printf '%s\n' '{"schema_version":1,"status":"error","code":"invalid_request"}' ;;
esac
EOF
chmod 0755 "$TMP/bin/ssh"

export PATH="$TMP/bin:$PATH" FAKE="$TMP"
export SUBYARD_E2E_TEST_MODE=1 SUBYARD_E2E_TEST_RENEW_SECONDS=1
export SUBYARD_E2E_TEST_RENEW_RETRY_SECONDS=1 SUBYARD_E2E_TEST_RENEW_STALE_SECONDS=5
export SUBYARD_E2E_STATE_DIR="$TMP/client" SUBYARD_E2E_ROUTE_REGISTRY="$TMP/routes"
export SUBYARD_E2E_GUEST_FACTS="$TMP/facts.json"
unset SUBYARD_E2E_ROLLOUT_YARD SUBYARD_E2E_CAPACITY_WAIT
client() { (cd "$TMP/vm" && bash "$CLIENT" "$@"); }
count() { grep -c -- "^$1" "$TMP/facade.log" || true; }
keeper_pid() { cut -d' ' -f1 "$TMP/client/handles/$1/keeper.ready"; }
wait_for() {
  local _
  for _ in $(seq 1 100); do
    if eval "$1"; then return 0; fi
    sleep 0.1
  done
  return 1
}
: > "$TMP/facade.log"

# Run the skill's shell examples against the same facade as the handle lifecycle.
SUBYARD_E2E_ROLLOUT_YARD=test-yard python3 -B - "$CLIENT" "$TMP/vm" <<'PYTHON'
from pathlib import Path
import re
import shlex
import subprocess
import sys

client = Path(sys.argv[1])
installed = Path('/usr/local/share/subyard/skills') / client.parent.name / client.name
subprocess.run(['bash', str(client), '--help'], capture_output=True, check=True)
validated = 0
for block in re.findall(r'^```(?:sh|bash|shell)[ \t]*\n(.*?)^```[ \t]*$', client.with_name('SKILL.md').read_text(), re.M | re.S):
    for line in block.replace('\\\n', '').splitlines():
        if args := shlex.split(line, comments=True):
            assert len(args) >= 2 and args[0] == 'bash' and Path(args[1]) == installed, line
            result = subprocess.run(['bash', str(client), *args[2:]], cwd=sys.argv[2], capture_output=True, text=True)
            assert result.returncode == 0, f"{line}: {result.stderr}"
            validated += 1
assert validated > 0, 'skill must contain at least one shell example command'
PYTHON
: > "$TMP/facade.log"

# A refused key names the owner-side fix: init where the profile installed the
# client, otherwise enabling the profile.
touch "$TMP/denied"
if SUBYARD_E2E_TEST_INSTALLED_CLIENT="$TMP/installed-client" client status --yard test-yard >/dev/null 2>"$TMP/err"; then
  fail 'a refused key reached the pool'
fi
grep -Fq 'on the owner host run: yard -Y hermes profile enable test-vms-client' "$TMP/err" || fail "missing grant hint: $(cat "$TMP/err")"
: > "$TMP/installed-client"
if SUBYARD_E2E_TEST_INSTALLED_CLIENT="$TMP/installed-client" client status --yard test-yard >/dev/null 2>"$TMP/err"; then fail 'a refused key reached the pool'; fi
grep -Fq 'on the owner host run: yard -Y hermes init' "$TMP/err" || fail "missing init hint: $(cat "$TMP/err")"
rm -f "$TMP/denied"

# The idle limit defaults to 20 minutes and is bounded by 2 hours outside test mode.
if SUBYARD_E2E_TEST_MODE=0 client acquire --yard test-yard --slot 2 --idle 3h >/dev/null 2>"$TMP/err"; then
  fail 'acquire accepted an idle limit above 2h'
fi
grep -Fq -- '--idle must be between 1m and 2h' "$TMP/err" || fail 'missing idle bound diagnostic'

# Acquire is explicit about its slot and allocates nothing without it.
if client acquire >/dev/null 2>"$TMP/err"; then fail 'acquire without --slot succeeded'; fi
grep -Fq 'acquire requires --slot N' "$TMP/err" || fail 'missing --slot diagnostic'
[ "$(count acquire)" = 0 ] || fail 'acquire without --slot reached the broker'

# A refused attribution label ends the command before the broker sees a request.
if client acquire --yard test-yard --slot 2 --project 'bad label' >/dev/null 2>"$TMP/err"; then
  fail 'acquire accepted an unsafe project label'
fi
grep -Fq -- '--project must be a safe project label' "$TMP/err" || fail 'missing project label diagnostic'
[ "$(count acquire)" = 0 ] || fail "acquire with an unsafe project label reached the broker: $(cat "$TMP/facade.log")"
[ -z "$(ls -A "$TMP/client/handles")" ] || fail 'a refused project label left a handle'

# One lease spans separate processes: state written by one exec is read by the next.
for protocol in v3 v4; do
  rm -f "$TMP/v4" "$TMP/vm/state"
  [ "$protocol" = v3 ] || touch "$TMP/v4"
  : > "$TMP/facade.log"
  handle="$(client acquire --yard test-yard --slot 2 --purpose skill-check 2>"$TMP/acquire.err")" \
    || { cat "$TMP/acquire.err" >&2; fail "$protocol acquire failed"; }
  [[ "$handle" =~ ^[0-9a-f]{8}$ ]] || fail "$protocol acquire printed no handle: $handle"
  banner="$(grep '^E2E lease: ' "$TMP/acquire.err")"
  [[ "$banner" =~ ^E2E\ lease:\ yard=hermes\ project=hermes\ run=[0-9a-f]{8}\ purpose=skill-check\ slot=slot-002\ type=subyard-pair\ vms=1\ base=[a-f0-9]{64}$ ]] \
    || fail "$protocol acquire banner lost canonical attribution or disclosed private fields"
  grep -Fq "acquire-$( [ "$protocol" = v4 ] && echo v4 || echo v3) yard=hermes project=hermes purpose=skill-check slot=slot-002 count=1" "$TMP/facade.log" \
    || fail "$protocol acquire lost attribution or the singleton request: $(cat "$TMP/facade.log")"
  if [ "$protocol" = v4 ]; then
    grep -Fxq ack-after-keeper "$TMP/facade.log" || fail 'grant was acknowledged before the detached keeper owned it'
  fi
  dir="$TMP/client/handles/$handle"
  [ "$(jq -r .idle_seconds "$dir/lease.json")" = 1200 ] || fail "$protocol default idle limit is not 20 minutes"
  [ "$(stat -c %a "$dir")" = 700 ] && [ "$(stat -c %a "$dir/lease.json")" = 600 ] \
    || fail 'handle state is not private'
  client exec "$handle" -- sh -c 'printf token > state' || fail "$protocol first exec failed"
  [ "$(client exec "$handle" -- cat state)" = token ] || fail "$protocol second exec did not see the same VM"
  set +e
  client exec "$handle" -- sh -c 'exit 7'
  rc=$?
  set -e
  [ "$rc" = 7 ] || fail "$protocol exec lost the guest exit status ($rc)"
  printf 'payload\n' | client exec "$handle" --stdin -- sh -c 'cat > stdin-copy'
  [ "$(cat "$TMP/vm/stdin-copy")" = payload ] || fail "$protocol --stdin did not forward input"
  client leases | grep -E "^$handle +slot-002 .* active " >/dev/null || fail "$protocol leases does not show the handle"
  wait_for '[ "$(count renew)" -ge 2 ]' || fail "$protocol keeper did not renew"
  keeper="$(keeper_pid "$handle")"
  # The core owner of agent processes must recognize the keeper by this profile's list.
  python3 -B - "$PROFILE" "$keeper" <<'PY' || fail "$protocol keeper does not match the shared-daemons list"
import runpy, sys
owner = runpy.run_path(sys.argv[1] + '/../../skills/core/subyard-cleanup/agent-processes.py')
owner['load_rules'].__globals__['SHARED'] = sys.argv[1] + '/skills/subyard-test-vms/shared-daemons'
owner['load_rules']()
sys.exit(not owner['is_shared'](sys.argv[2]))
PY
  # Renewal and release use the route captured at acquire, not a later publication.
  mv "$TMP/routes" "$TMP/routes.away"
  client release "$handle" 2>"$TMP/release.err" || { cat "$TMP/release.err" >&2; fail "$protocol release failed"; }
  mv "$TMP/routes.away" "$TMP/routes"
  [ "$(count release)" = 1 ] || fail "$protocol release did not reach the broker once"
  grep -Fxq 'E2E_RELEASE state=start duration_seconds=0 budget_seconds=180 grace_seconds=5 exit_code=0' "$TMP/release.err" \
    && grep -Eq '^E2E_RELEASE state=end duration_seconds=[0-9]+ budget_seconds=180 grace_seconds=5 exit_code=0$' "$TMP/release.err" \
    || fail "$protocol handle release left no release evidence: $(cat "$TMP/release.err")"
  [ ! -e "$dir" ] || fail "$protocol release kept the handle"
  wait_for '! kill -0 "$keeper" 2>/dev/null' || fail "$protocol keeper outlived its released handle"
  renewals="$(count renew)"
  sleep 2
  [ "$(count renew)" = "$renewals" ] || fail "$protocol keeper renewed after release"
  if client exec "$handle" -- true 2>"$TMP/err"; then fail "$protocol exec succeeded after release"; fi
  grep -Fq "no active lease handle '$handle'" "$TMP/err" || fail "$protocol released handle diagnostic"
  client release "$handle" 2>/dev/null || fail "$protocol repeated release is not idempotent"
done
rm -f "$TMP/v4"

# A successful broker release still fails if local cleanup fails. A retry only cleans up.
: > "$TMP/facade.log"
handle="$(client acquire --yard test-yard --slot 2 2>/dev/null)"
dir="$TMP/client/handles/$handle"
mkdir "$TMP/fail-delete"
cat > "$TMP/fail-delete/find" <<'EOF'
#!/usr/bin/env bash
exit 1
EOF
chmod +x "$TMP/fail-delete/find"
if PATH="$TMP/fail-delete:$PATH" client release "$handle" 2>"$TMP/err"; then
  fail 'release succeeded when handle deletion failed'
fi
grep -Fq "could not remove the directory for lease handle $handle" "$TMP/err" \
  || fail "failed deletion did not report the handle: $(cat "$TMP/err")"
[ -d "$dir" ] && [ ! -e "$dir/lease.json" ] || fail 'failed deletion did not retire the handle'
# A partial deletion can remove both locks before it fails to remove the directory.
unlink "$dir/release.lock"
unlink "$dir/keeper.lock"
client release "$handle" 2>"$TMP/err" || fail "retry did not clean up the retired handle: $(cat "$TMP/err")"
[ ! -e "$dir" ] && [ "$(count release)" = 1 ] || fail 'retry kept the directory or repeated broker release'

# Keeper death: exec refuses and nothing renews; the broker's expiry ends the lease.
: > "$TMP/facade.log"
handle="$(client acquire --yard test-yard --slot 2 2>/dev/null)"
wait_for '[ "$(count renew)" -ge 1 ]' || fail 'keeper did not start renewing'
keeper="$(keeper_pid "$handle")"
kill -KILL "$keeper"
wait_for '! kill -0 "$keeper" 2>/dev/null' || fail 'killed keeper survived'
renewals="$(count renew)"
if client exec "$handle" -- true 2>"$TMP/err"; then fail 'exec succeeded without a keeper'; fi
grep -Fq 'is not running; the broker expires the lease' "$TMP/err" || fail 'missing keeper-death diagnostic'
client leases | grep -E "^$handle .* no-keeper " >/dev/null || fail 'leases hides the stopped keeper'
sleep 2
[ "$(count renew)" = "$renewals" ] || fail 'a lease renewed after its keeper died'
grep -F 'guest-start' "$TMP/facade.log" >/dev/null && fail 'exec reached the guest without a keeper'

# Hold the keeper lock until two seconds after release retires the lease.
dir="$TMP/client/handles/$handle"
(
  flock -x 9
  : > "$TMP/keeper-lock-held"
  wait_for '[ ! -e "$dir/lease.json" ]' || fail 'release did not retire the lease while waiting for the keeper lock'
  sleep 2
  [ -d "$dir" ] || fail 'release removed the handle while the keeper lock was still held'
) 9<"$dir/keeper.lock" &
lock_holder=$!
wait_for '[ -f "$TMP/keeper-lock-held" ]' || fail 'helper did not acquire the keeper lock'
started=$SECONDS rc=0
client release "$handle" 2>"$TMP/err" || rc=$?
elapsed=$((SECONDS - started))
wait "$lock_holder" || fail 'keeper lock helper failed'
[ "$rc" = 0 ] || fail "release after keeper death failed: $(cat "$TMP/err")"
[ "$elapsed" -ge 2 ] || fail "release waited only ${elapsed}s for the keeper lock"
[ ! -e "$dir" ] || fail 'release kept the handle after waiting for the keeper lock'

# An orphaned keeper never renews: replacing or removing the handle stops it.
: > "$TMP/facade.log"
handle="$(client acquire --yard test-yard --slot 2 2>/dev/null)"
dir="$TMP/client/handles/$handle"
keeper="$(keeper_pid "$handle")"
cp -p "$dir/lease.json" "$dir/lease.copy"
mv -f "$dir/lease.copy" "$dir/lease.json"
wait_for '! kill -0 "$keeper" 2>/dev/null' || fail 'keeper kept running for a replaced handle'
renewals="$(count renew)"
sleep 2
[ "$(count renew)" = "$renewals" ] || fail 'orphaned keeper renewed'
client release "$handle" 2>/dev/null || fail 'release of a replaced handle failed'

# An in-flight renewal transport dies with its keeper or handle before its request arrives.
for orphan in keeper-killed handle-replaced; do
  : > "$TMP/facade.log"
  touch "$TMP/renew-delay"
  handle="$(client acquire --yard test-yard --slot 2 2>/dev/null)"
  dir="$TMP/client/handles/$handle"
  keeper="$(keeper_pid "$handle")"
  wait_for '[ "$(count connect-renew)" -ge 1 ]' || fail "$orphan: renewal transport did not start"
  if [ "$orphan" = keeper-killed ]; then
    kill -KILL "$keeper"
  else
    cp -p "$dir/lease.json" "$dir/lease.copy"
    mv -f "$dir/lease.copy" "$dir/lease.json"
  fi
  wait_for '! kill -0 "$keeper" 2>/dev/null' || fail "$orphan: keeper survived"
  sleep 4
  [ "$(grep -cx renew "$TMP/facade.log" || true)" = 0 ] \
    || fail "$orphan: an orphaned renewal transport reached the broker"
  rm -f "$TMP/renew-delay"
  client release "$handle" 2>/dev/null || fail "$orphan: release failed"
done

# Renewal transport failures are retried while the lease is safely current; a longer
# outage, unlike a single failure, marks the handle lost.
: > "$TMP/facade.log"
handle="$(client acquire --yard test-yard --slot 2 2>/dev/null)"
touch "$TMP/renew-transport-fails"
wait_for '[ "$(count renew-transport-failure)" -ge 2 ]' || fail 'renewal transport failure was not retried'
[ ! -e "$TMP/client/handles/$handle/lost" ] || fail 'one transport failure marked the lease lost'
rm -f "$TMP/renew-transport-fails"
wait_for '[ "$(grep -cx renew "$TMP/facade.log" || true)" -ge 1 ]' || fail 'renewal did not recover after the transport returned'
[ ! -e "$TMP/client/handles/$handle/lost" ] || fail 'a recovered renewal left the lease lost'
client exec "$handle" -- true || fail 'exec failed after renewal recovered'
touch "$TMP/renew-transport-fails"
wait_for '[ -e "$TMP/client/handles/$handle/lost" ]' || fail 'a long renewal outage did not mark the lease lost'
rm -f "$TMP/renew-transport-fails"
client release "$handle" 2>/dev/null || fail 'release after a renewal outage failed'

# A running exec shows as in use; exec of a trivial command resets the idle timer.
: > "$TMP/facade.log"
handle="$(client acquire --yard test-yard --slot 2 --idle 3s 2>/dev/null)"
client exec "$handle" -- sleep 3 &
exec_pid=$!
wait_for 'grep -q "^guest-start sleep" "$TMP/facade.log"' || fail 'background exec did not start'
client leases | grep -E "^$handle .* active +in-use$" >/dev/null || fail "leases did not show the running exec: $(client leases)"
wait "$exec_pid" || fail 'background exec failed'
sleep 2
client exec "$handle" -- true || fail 'idle reset exec failed'
sleep 2
[ "$(count release)" = 0 ] || fail 'exec HANDLE -- true did not reset the idle timer'
wait_for '[ "$(count release)" = 1 ]' || fail 'idle lease was not released after the reset'

# Repeatedly rejected idle releases stop renewal so broker expiry reclaims the slot.
: > "$TMP/facade.log"
touch "$TMP/release-rejected"
handle="$(client acquire --yard test-yard --slot 2 --idle 1s 2>/dev/null)"
keeper="$(keeper_pid "$handle")"
wait_for '[ -e "$TMP/client/handles/$handle/lost" ]' || fail 'rejected idle releases were retried without bound'
wait_for '! kill -0 "$keeper" 2>/dev/null' || fail 'keeper kept running after abandoning idle release'
[ "$(count release)" = 3 ] || fail "idle release attempts were not bounded at 3: $(count release)"
renewals="$(count renew)"
sleep 2
[ "$(count renew)" = "$renewals" ] || fail 'keeper renewed after abandoning the lease'
rm -f "$TMP/release-rejected"
client release "$handle" 2>/dev/null || fail 'release after abandoned idle release failed'

# Idle limit: the keeper releases an unused lease, but not while an exec runs.
: > "$TMP/facade.log"
handle="$(client acquire --yard test-yard --slot 2 --idle 2s 2>/dev/null)"
client exec "$handle" -- sleep 4
grep -Fq release "$TMP/facade.log" && fail 'idle release interrupted a running exec'
wait_for '[ "$(count release)" = 1 ]' || fail 'idle lease was not released'
wait_for '[ ! -e "$TMP/client/handles/$handle" ]' || fail 'idle release kept the handle'
awk '/^guest-end/ {ended=NR} /^release/ {released=NR} END {exit !(ended && released > ended)}' "$TMP/facade.log" \
  || fail 'idle release did not wait for the running exec'

# A failed renewal marks the lease lost; exec refuses and release clears the handle.
: > "$TMP/facade.log"
handle="$(client acquire --yard test-yard --slot 2 2>/dev/null)"
touch "$TMP/renew-fails"
wait_for '[ -e "$TMP/client/handles/$handle/lost" ]' || fail 'renewal failure was not recorded'
if client exec "$handle" -- true 2>"$TMP/err"; then fail 'exec succeeded on a lost lease'; fi
grep -Fq "lease $handle was lost" "$TMP/err" || fail 'missing lost-lease diagnostic'
client release "$handle" 2>"$TMP/err" || fail 'release of a lost lease failed'
grep -Fq 'had already ended' "$TMP/err" || fail 'release did not report the ended lease'
grep -Eq '^E2E_RELEASE state=end duration_seconds=[0-9]+ budget_seconds=180 grace_seconds=5 exit_code=1$' "$TMP/err" \
  || fail 'an unconfirmed release was recorded as a successful cleanup'
[ ! -e "$TMP/client/handles/$handle" ] || fail 'lost handle was kept after release'
rm -f "$TMP/renew-fails"

# Only the reply status releases: a refusal whose code reads "ok" keeps the handle.
: > "$TMP/facade.log"
handle="$(client acquire --yard test-yard --slot 2 2>/dev/null)"
touch "$TMP/release-error-code-ok"
if client release "$handle" 2>"$TMP/err"; then fail 'an error reply with code ok released the handle'; fi
grep -Fq "release rejected for handle=$handle slot=slot-002 (ok)" "$TMP/err" \
  && grep -Eq '^E2E_RELEASE state=end duration_seconds=[0-9]+ budget_seconds=180 grace_seconds=5 exit_code=1$' "$TMP/err" \
  && ! grep -Fq 'E2E lease released' "$TMP/err" \
  || fail "an error reply with code ok was recorded as released: $(cat "$TMP/err")"
[ -f "$TMP/client/handles/$handle/lease.json" ] || fail 'a refused release removed the handle'
rm -f "$TMP/release-error-code-ok"
client release "$handle" 2>/dev/null || fail 'release after a refused release failed'

# A refused foreground release prints the broker's message and this lease's own events
# (failing step, error, timing); diagnostics never change the refusal outcome.
: > "$TMP/facade.log"
handle="$(client acquire --yard test-yard --slot 2 2>/dev/null)"
touch "$TMP/release-rejected" "$TMP/lease-logs"
if client release "$handle" 2>"$TMP/err"; then fail 'a quarantined release succeeded'; fi
grep -Fxq 'E2E_RELEASE_REFUSAL code=quarantined message=slot fencing or stop failed' "$TMP/err" \
  && grep -Fxq 'E2E_RELEASE_EVENT kind=lease.stop_failed at=2026-08-24T12:01:05Z duration_ms=64800' "$TMP/err" \
  && grep -Fxq '  | drain step fence-and-stop: incus stop: context deadline exceeded' "$TMP/err" \
  && grep -Fxq '  | A stop job is running for fixture.service' "$TMP/err" \
  && grep -Fxq 'E2E_RELEASE_EVENT kind=slot.quarantined at=2026-08-24T12:01:06Z incident_id=01795371892254664249-1843ff2f64712754' "$TMP/err" \
  && grep -Fxq 'E2E_RELEASE_EVENT kind=lease.release at=2026-08-24T12:00:00Z' "$TMP/err" \
  && grep -Fxq "logs-v1 slot=slot-002 count=30 client=$(cat "$(find "$TMP/client" -name client-id)")" "$TMP/facade.log" \
  || fail "refused release did not print its own broker events: $(cat "$TMP/err")"
if grep -Eq 'lease\.(stop_succeeded|stale_generation)' "$TMP/err" || grep -q $'\e' "$TMP/err" || grep -q '^  \[ ok \]' "$TMP/err"; then
  fail "refusal diagnostics printed another lease's event or unsafe text: $(cat "$TMP/err")"
fi
[ -f "$TMP/client/handles/$handle/lease.json" ] || fail 'refusal diagnostics removed the handle'
# No events of this lease, then no lease-logs-v1 support: one typed line each, same refusal.
touch "$TMP/lease-logs-empty"
if client release "$handle" 2>"$TMP/err"; then fail 'a quarantined release succeeded without events'; fi
grep -Fxq 'E2E_RELEASE_EVENT none lease_epoch=2' "$TMP/err" \
  && [ "$(grep -c '^E2E_RELEASE_EVENT' "$TMP/err")" = 1 ] \
  || fail "refusal without own events was not reported: $(cat "$TMP/err")"
rm -f "$TMP/lease-logs-empty" "$TMP/lease-logs"
: > "$TMP/facade.log"
if client release "$handle" 2>"$TMP/err"; then fail 'a quarantined release succeeded without lease logs'; fi
grep -Fxq 'E2E_RELEASE_EVENT unavailable slot=slot-002' "$TMP/err" \
  && [ "$(grep -c '^E2E_RELEASE_EVENT' "$TMP/err")" = 1 ] \
  && grep -Fq 'release rejected for handle='"$handle"' slot=slot-002 (quarantined)' "$TMP/err" \
  && ! grep -q '^logs-v1 ' "$TMP/facade.log" \
  || fail "refusal without lease-logs-v1 was not reported as unavailable: $(cat "$TMP/err")"
[ -f "$TMP/client/handles/$handle/lease.json" ] || fail 'unavailable diagnostics removed the handle'
# The broker's error journal names this lease's incident for the operator.
grep -Fxq "E2E_QUARANTINE slot=slot-002 run=$handle incident_id=unavailable" "$TMP/err" \
  && grep -Fxq 'subyard-test-vms: tell the operator and ask them to run: yard test-vms logs --slot 2' "$TMP/err" \
  || fail "quarantine without the journal was not reported: $(cat "$TMP/err")"
touch "$TMP/error-journal"
if client release "$handle" 2>"$TMP/err"; then fail 'a quarantined release succeeded with the journal'; fi
grep -Fxq "E2E_QUARANTINE slot=slot-002 run=$handle incident_id=01795371892254664249-1843ff2f64712754" "$TMP/err" \
  && grep -Fxq "subyard-test-vms: slot-002 was quarantined during release of run $handle (incident 01795371892254664249-1843ff2f64712754); the broker recovers it automatically." "$TMP/err" \
  && grep -Fxq 'subyard-test-vms: tell the operator and ask them to run: yard test-vms logs --slot 2' "$TMP/err" \
  && grep -Fxq "errors-v1 slot=slot-002 count=20 client=$(cat "$(find "$TMP/client" -name client-id)")" "$TMP/facade.log" \
  || fail "quarantined release did not name its incident: $(cat "$TMP/err")"
touch "$TMP/recovery-tail"
if client release "$handle" 2>"$TMP/err"; then fail 'a quarantined release succeeded with recovery records'; fi
grep -Fxq "E2E_QUARANTINE slot=slot-002 run=$handle incident_id=01795371892254664249-1843ff2f64712754" "$TMP/err" \
  || fail "the incident was lost behind recovery records: $(cat "$TMP/err")"
rm -f "$TMP/recovery-tail"
touch "$TMP/held"
if client release "$handle" 2>"$TMP/err"; then fail 'a quarantined release succeeded under a hold'; fi
grep -Fxq "E2E_QUARANTINE slot=slot-002 run=$handle incident_id=01795371892254664249-1843ff2f64712754 hold_until=2999-01-01T00:00:00Z" "$TMP/err" \
  && grep -Fxq 'subyard-test-vms: slot-002 failed repeatedly and is held until 2999-01-01T00:00:00Z; the operator can lift the hold with: yard test-vms recover --slot 2' "$TMP/err" \
  || fail "the hold was not reported: $(cat "$TMP/err")"
client errors --yard test-yard --slot 2 > "$TMP/out" 2>"$TMP/err" || fail "errors under a hold failed: $(cat "$TMP/err")"
grep -Eq '^2026-08-24T11:00:00Z slot-002 slot.hold_ended incident_id=[0-9a-f-]+ hold_reason=expired$' "$TMP/out" \
  || fail "hold end was not rendered: $(cat "$TMP/out")"
client status --yard test-yard > "$TMP/out" 2>"$TMP/err" || fail 'status under a hold failed'
grep -Fxq 'slot-002 is held by loop protection until 2999-01-01T00:00:00Z (level 2); the operator can lift it: yard test-vms recover --slot 2' "$TMP/out" \
  || fail "status did not show the hold: $(cat "$TMP/out")"
rm -f "$TMP/held" "$TMP/release-rejected"
client release "$handle" 2>"$TMP/err" || fail 'release after a quarantined refusal failed'
! grep -Fq E2E_RELEASE_EVENT "$TMP/err" && ! grep -Fq E2E_QUARANTINE "$TMP/err" \
  || fail 'a successful release printed refusal diagnostics'

# The pool journal is readable by any controller and printed as typed fields;
# status adds one line about the last 24 hours.
client errors --yard test-yard --slot 2 -n 5 > "$TMP/out" 2>"$TMP/err" || fail "errors failed: $(cat "$TMP/err")"
grep -Eq '^2026-08-24T11:00:00Z slot-002 slot.quarantined outcome=error incident_id=01795371800000000000-00000000000000aa$' "$TMP/out" \
  && grep -Eq '^[0-9T:-]+Z slot-002 lease.stop_failed step=fence-and-stop outcome=timeout duration_ms=64800 own$' "$TMP/out" \
  && grep -Fxq "errors-v1 slot=slot-002 count=5 client=$(cat "$(find "$TMP/client" -name client-id)")" "$TMP/facade.log" \
  || fail "errors output: $(cat "$TMP/out") $(cat "$TMP/err")"
client errors --yard test-yard --json > "$TMP/out" || fail 'errors --json failed'
jq -e 'type == "array" and length == 3' "$TMP/out" >/dev/null || fail "errors --json: $(cat "$TMP/out")"
client status --yard test-yard > "$TMP/out" 2>"$TMP/err" || fail 'status failed'
grep -Eq '^broker errors in the last 24 h: 2; latest: [0-9T:-]+Z slot-002 slot.quarantined; details: subyard-test-vms errors$' "$TMP/out" \
  || fail "status error summary: $(cat "$TMP/out")"
# A provisioning failure quarantines the slot during acquire: the same message names
# this run and its own incident; a quarantined slot of another holder names only the slot.
touch "$TMP/error-journal"
printf 'provisioning-quarantine\n' > "$TMP/scenario"
if client acquire --yard test-yard --slot 2 >/dev/null 2>"$TMP/err"; then fail 'a quarantined acquire succeeded'; fi
grep -Eq '^E2E_QUARANTINE slot=slot-002 run=[0-9a-f]{8} incident_id=01795371892254664249-1843ff2f64712754$' "$TMP/err" \
  && grep -Eq '^subyard-test-vms: slot-002 was quarantined during provisioning of run [0-9a-f]{8} ' "$TMP/err" \
  && grep -Fq 'lease acquire failed (quarantined: slot provisioning failed)' "$TMP/err" \
  || fail "quarantined acquire was not reported: $(cat "$TMP/err")"
printf 'slot-quarantined\n' > "$TMP/scenario"
if client acquire --yard test-yard --slot 2 >/dev/null 2>"$TMP/err"; then fail 'acquire of a quarantined slot succeeded'; fi
grep -Fxq 'E2E_QUARANTINE slot=slot-002 run=- incident_id=01795371892254664249-1843ff2f64712754' "$TMP/err" \
  && grep -Fxq 'subyard-test-vms: slot-002 is quarantined (incident 01795371892254664249-1843ff2f64712754).' "$TMP/err" \
  || fail "quarantined slot was not reported: $(cat "$TMP/err")"
rm -f "$TMP/scenario"
rm -f "$TMP/error-journal"
if client errors --yard test-yard 2>"$TMP/err"; then fail 'errors succeeded on a broker without the journal'; fi
grep -Fq 'broker does not support the error journal (error-journal-v1); operator runtime update required' "$TMP/err" \
  || fail "missing journal capability: $(cat "$TMP/err")"
client status --yard test-yard > "$TMP/out" || fail 'status failed on an older broker'
! grep -q '^broker errors' "$TMP/out" || fail 'status printed a journal line for an older broker'

# Deferred refresh reports the reason while serving the cached base.
for reason in disk memory build_failed; do
  jq -cn --arg reason "$reason" '{bases:[],upstream_refresh_deferred:$reason}' > "$TMP/resources.json"
  client status --yard test-yard > "$TMP/out" || fail 'status failed for a deferred refresh'
  grep -Fxq "Base refresh deferred ($reason), serving cached base" "$TMP/out" \
    && ! grep -Fq 'Base failure:' "$TMP/out" || fail "deferred refresh status: $(cat "$TMP/out")"
done
printf '%s\n' '{"bases":[],"last_build_error":"capacity_disk"}' > "$TMP/resources.json"
client status --yard test-yard > "$TMP/out" || fail 'status failed for a capacity refusal'
grep -Fxq 'Base failure: capacity_disk' "$TMP/out" || fail "builder capacity refusal: $(cat "$TMP/out")"
: > "$TMP/resources.json"

# Refusals leave no handle and keep the typed outcome and holder.
for scenario in busy busy-wait capacity updating; do
  printf '%s\n' "$scenario" > "$TMP/scenario"
  wait_args=()
  [ "$scenario" != busy-wait ] || wait_args=(--wait 2s)
  set +e
  client acquire --yard test-yard --slot 2 "${wait_args[@]}" >"$TMP/refused-handle" 2>"$TMP/err"
  rc=$?
  set -e
  case "$scenario" in
    busy) [ "$rc" = 4 ] && grep -Fq 'state=held reason=busy; owner=other/Other run=run-a purpose=tests' "$TMP/err" \
      || fail "busy refusal: rc=$rc $(cat "$TMP/err")" ;;
    busy-wait) [ "$rc" = 4 ] \
      && grep -E -q '^[^:]+: timed out waiting for slot-002: state=held reason=busy$' "$TMP/err" \
      && grep -E -q '^[^:]+: owner=other/Other run=run-a purpose=tests acquired=2026-08-24T12:00:00Z expires=2026-08-24T12:20:00Z label=Other#run-a$' "$TMP/err" \
      || fail "busy wait: rc=$rc $(cat "$TMP/err")" ;;
    capacity) [ "$rc" = 4 ] && grep -Fq 'retryable capacity refusal for slot-002: resource=memory' "$TMP/err" \
      || fail "capacity refusal: rc=$rc $(cat "$TMP/err")" ;;
    updating) [ "$rc" = 4 ] && grep -Fq 'retryable capacity refusal for slot-002: resource=disk; retry' "$TMP/err" \
      && grep -Fxq 'subyard-test-vms: reason: Incus in the test yard is being updated' "$TMP/err" \
      || fail "update refusal: rc=$rc $(cat "$TMP/err")" ;;
  esac
  [ ! -s "$TMP/refused-handle" ] && [ -z "$(ls -A "$TMP/client/handles")" ] \
    || fail "$scenario refusal left a handle"
done

# Another lane can reserve a slot between memory retries, hold it, then release it.
# Both acquire protocols must keep the exact slot and the original deadline.
for protocol in v3 v4; do
  [ "$protocol" != v4 ] || touch "$TMP/v4"
  for state in provisioning held draining recovering quarantined unavailable; do
    printf 'slot-%s\n' "$state" > "$TMP/scenario"
    : > "$TMP/facade.log"
    budget=2s expected_rc=4
    case "$state" in quarantined|unavailable) budget=20s expected_rc=2 ;; esac
    rc=0
    started=$SECONDS
    handle="$(SUBYARD_E2E_CAPACITY_WAIT="$budget" SUBYARD_E2E_LANE=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa \
      client acquire --yard test-yard --slot 2 2>"$TMP/err")" || rc=$?
    [ "$rc" = "$expected_rc" ] && [ -z "$handle" ] && [ -z "$(ls -A "$TMP/client/handles")" ] \
      && [ "$(count guest-start)" = 0 ] \
      || fail "$protocol $state refusal: rc=$rc $(cat "$TMP/err")"
    if [ "$expected_rc" = 4 ]; then
      grep -Eq "^E2E_LEASE lane=a{32} run=[0-9a-f]{8} slot=slot-002 event=refused resource=slot state=$state$" "$TMP/err" \
        && [ "$((SECONDS - started))" -ge 2 ] \
        || fail "$protocol $state did not wait and record its transient state"
    else
      [ "$(count acquire)" = 1 ] && [ "$((SECONDS - started))" -lt 10 ] \
        && grep -Fq 'operator action required' "$TMP/err" && ! grep -q 'event=refused' "$TMP/err" \
        || fail "$protocol $state waited or became a retryable capacity refusal"
      if [ "$state" = quarantined ]; then
        # Another holder's quarantine names the slot and incident, never that holder's run.
        grep -Fxq 'E2E_QUARANTINE slot=slot-002 run=- incident_id=unavailable' "$TMP/err" \
          && grep -Fxq 'subyard-test-vms: tell the operator and ask them to run: yard test-vms logs --slot 2' "$TMP/err" \
          || fail "$protocol quarantined slot was not reported for the operator: $(cat "$TMP/err")"
      fi
    fi
  done
  for scenario in race-success race-timeout; do
    printf '%s\n' "$scenario" > "$TMP/scenario"
    : > "$TMP/facade.log"
    budget=30s
    [ "$scenario" != race-timeout ] || budget=6s
    rc=0
    started=$SECONDS
    handle="$(SUBYARD_E2E_CAPACITY_WAIT="$budget" SUBYARD_E2E_LANE=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa \
      client acquire --yard test-yard --slot 2 2>"$TMP/err")" || rc=$?
    if [ "$scenario" = race-success ]; then
      [ "$rc" = 0 ] && [ "$(count acquire)" = 4 ] \
        || fail "$protocol did not wait through memory, provisioning and held: rc=$rc $(cat "$TMP/err")"
      client release "$handle" 2>/dev/null || fail "$protocol race lease release failed"
    else
      [ "$rc" = 4 ] && [ "$((SECONDS - started))" -lt 10 ] && [ "$(count acquire)" -ge 2 ] \
        && grep -Fq 'timed out waiting for slot-002: state=provisioning reason=provisioning' "$TMP/err" \
        && grep -Eq '^E2E_LEASE lane=a{32} run=[0-9a-f]{8} slot=slot-002 event=refused resource=slot state=provisioning$' "$TMP/err" \
        && [ -z "$handle" ] && [ -z "$(ls -A "$TMP/client/handles")" ] \
        && [ "$(count guest-start)" = 0 ] \
        || fail "$protocol lost the original deadline or typed slot refusal: rc=$rc $(cat "$TMP/err")"
    fi
    [ "$(grep '^acquire' "$TMP/facade.log" | grep -vc ' slot=slot-002 count=1$')" = 0 ] \
      || fail "$protocol race changed the exact requested slot"
  done
done

printf 'ok: test-VM client handles span separate commands, fence keepers and release\n'
