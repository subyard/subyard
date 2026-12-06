#!/usr/bin/env bash
# shellcheck disable=SC2015,SC2031,SC2317 # Guarded A && B || die checks; the trap handler runs indirectly.
# Probe (not for merge): stores written by stable yard ID against a stand-in of the previous
# release (R2) built from a pinned commit. Lane a is the R2 gate: update, relabel restart, one
# policy write, keys sync, an optional plain rename, rollback, R2 reads, a reboot on R2 and
# R2 reads again. Lane b is R3 readiness: the running-yard refusal, a killed and resumed
# rename with live-NIC invariants, the rename back and a reboot on the candidate.
# Guest phases leave $STATE/done markers; --from PHASE and --only PHASE rerun part of a lane
# segment on a kept VM, and PROBE_KEEP=1 keeps the state of a failed phase.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# The previous release is a build of this pinned commit with this version; it must be newer
# than the last release the candidate's yard-stores boundary refuses.
BASE_COMMIT="${SUBYARD_PROBE_BASE_COMMIT:-}"
BASE_VERSION=0.36.0
REFUSED_VERSION=0.35.0

controller_main() {
  # The lane run-temp re-exec passes these arguments to the script again.
  local -a lane_args=("$@")
  slot='' lane='' target_alias=e2e-vm-1 bundle='' bundle_hash='' token='' prepared=0 cleanup_failed=0 rc=0
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --slot) slot="$2"; shift 2 ;;
      --base) BASE_COMMIT="$2"; shift 2 ;;
      --lane) lane="$2"; shift 2 ;;
      *) printf 'usage: probe-id-writers.sh --lane a|b --slot N --base COMMIT\n' >&2; return 2 ;;
    esac
  done
  [ -n "$slot" ] && [[ "$lane" =~ ^[ab]$ ]] && [[ "$BASE_COMMIT" =~ ^[0-9a-f]{40}$ ]] \
    || { printf 'probe-id-writers: --lane a|b, --slot and a full --base commit are required\n' >&2; return 2; }
  # shellcheck source=dev/agent-e2e.sh
  . "$ROOT/dev/agent-e2e.sh"
  VM_COUNT_REQUESTED=1
  set_requested_slot "$slot" --slot
  # shellcheck disable=SC2034 # Read by the sourced lease client.
  LEASE_PURPOSE='probe-id-writers'
  enter_lane_run_temp "${lane_args[@]}"
  LOCAL_TEMP="$(mktemp -d "${TMPDIR:-/tmp}/subyard-agent-e2e.XXXXXX")"

  controller_cleanup() {
    rc=$?
    trap - EXIT INT TERM
    set +e
    if [ "$prepared" = 1 ]; then
      cleanup_guest 1 >/dev/null 2>&1
      run_guest 1 "$bundle" "$bundle_hash" env SUBYARD_E2E_PROBE_TOKEN="$token" \
        SUBYARD_PROBE_BASE_COMMIT="$BASE_COMMIT" bash dev/e2e/probe-id-writers.sh clean || cleanup_failed=1
    fi
    if [ -n "${LEASE_KEEPER_PID:-}" ]; then
      kill "$LEASE_KEEPER_PID" >/dev/null 2>&1 || true
      wait "$LEASE_KEEPER_PID" >/dev/null 2>&1 || true
    fi
    for cleanup_vm in "${!GUEST_DIRS[@]}"; do
      cleanup_guest "$cleanup_vm" >/dev/null 2>&1 || cleanup_failed=1
    done
    release_lease >/dev/null || cleanup_failed=1
    case "$LOCAL_TEMP" in
      /tmp/subyard-agent-e2e.*|"${TMPDIR:-/tmp}"/subyard-agent-e2e.*) find "$LOCAL_TEMP" -depth -delete >/dev/null 2>&1 ;;
    esac
    release_run_temp || cleanup_failed=1
    [ "$cleanup_failed" = 0 ] || [ "$rc" != 0 ] || rc=3
    exit "$rc"
  }
  trap controller_cleanup EXIT INT TERM

  ssh_vm() { timeout --foreground "$1" ssh -F "$CLIENT_CONFIG" -T -o ConnectTimeout=3 -o ConnectionAttempts=1 "$target_alias" -- "${@:2}"; }
  reboot_vm() {
    local before after state status down=0 up=0 ready=0
    before="$(ssh_vm 10 cat /proc/sys/kernel/random/boot_id)" || die 'cannot read the boot ID before reboot'
    ssh_vm 20 sudo -n systemctl reboot </dev/null >/dev/null 2>&1 || true
    for _ in $(seq 1 60); do ssh_vm 5 true </dev/null >/dev/null 2>&1 || { down=1; break; }; sleep 1; done
    [ "$down" = 1 ] || die 'the VM did not go down for reboot'
    for _ in $(seq 1 180); do
      after="$(ssh_vm 6 cat /proc/sys/kernel/random/boot_id 2>/dev/null)" || after=''
      if [ -n "$after" ] && [ "$after" != "$before" ]; then up=1; break; fi
      sleep 1
    done
    [ "$up" = 1 ] || die 'the VM did not return with a new boot ID'
    for _ in $(seq 1 180); do
      status=0
      state="$(ssh_vm 8 systemctl is-system-running 2>/dev/null)" || status=$?
      case "$state:$status" in running:0|degraded:1) ready=1; break ;; esac
      sleep 1
    done
    [ "$ready" = 1 ] || die 'the VM did not reach a stable state after reboot'
    for _ in $(seq 1 150); do
      state="$(ssh_vm 8 systemctl show subyard-power-reconcile.service -p ActiveState -p Result 2>/dev/null)" || state=''
      grep -Fxq 'ActiveState=inactive' <<<"$state" && grep -Fxq 'Result=success' <<<"$state" && return 0
      grep -Fxq 'ActiveState=failed' <<<"$state" && die 'the boot power reconciler failed'
      sleep 1
    done
    die 'the boot power reconciler did not finish after reboot'
  }
  guest_phase() {
    run_guest 1 "$bundle" "$bundle_hash" env SUBYARD_E2E_PROBE_TOKEN="$token" \
      SUBYARD_PROBE_BASE_COMMIT="$BASE_COMMIT" bash dev/e2e/probe-id-writers.sh "$@"
    cleanup_guest 1
  }

  acquire_lease
  start_lease_keeper
  bundle="$LOCAL_TEMP/worktree.tar.gz"
  build_bundle "$ROOT" "$bundle"
  bundle_hash="$(sha256sum "$bundle" | awk '{print $1}')"
  token="p${LEASE_GENERATION}"
  prepared=1
  guest_phase "$lane" pre
  info "lane $lane: rebooting the VM"
  reboot_vm
  guest_phase "$lane" post
  prepared=0
  guest_phase clean
  ok "lane $lane passed"
  exit 0
}

case "${SUBYARD_E2E_VM:-}" in
  1) ;;
  *) controller_main "$@"; exit ;;
esac


MODE="${1:-}"
die() { printf 'probe-id-writers: %s\n' "$*" >&2; exit 2; }
info() { printf '  [ .. ] %s\n' "$*"; }
ok() { printf '  [ ok ] %s\n' "$*"; }
verdict() { printf 'PROBE-VERDICT: %s\n' "$*"; }
LANE='' SEGMENT='' FROM='' ONLY=''
case "$MODE" in
  clean) ;;
  a|b)
    LANE="$MODE" SEGMENT="${2:-}"
    [[ "$SEGMENT" =~ ^(pre|post)$ ]] || die 'usage: probe-id-writers.sh a|b pre|post [--from PHASE|--only PHASE]'
    case "${3:-}" in
      --from) FROM="${4:?}" ;;
      --only) ONLY="${4:?}" ;;
      '') ;;
      *) die "unknown option ${3}" ;;
    esac
    ;;
  *) die 'unknown guest mode' ;;
esac
token="${SUBYARD_E2E_PROBE_TOKEN:-}"
[[ "$token" =~ ^[a-z0-9]+$ ]] || die 'invalid probe token'
[[ "$BASE_COMMIT" =~ ^[0-9a-f]{40}$ ]] || die 'invalid base commit'
STATE="/var/tmp/subyard-probe-id-writers.$token"
MARKER="subyard-probe-id-writers-$token"
ALPHA="pa-$token" BETA="pb-$token" GAMMA="pg-$token" DELTA="pd-$token"
YARD_BIN="$STATE/bin/yard"
BASE_CACHE="$HOME/.cache/subyard-probe-base/$BASE_COMMIT"

incus() {
  if [ -S /var/lib/incus/unix.socket ] && [ ! -w /var/lib/incus/unix.socket ]; then sudo -n /usr/bin/incus "$@"; else /usr/bin/incus "$@"; fi
}
# The real Incus platform, reconciled like the network policy lane does.
wait_incus_ready() {
  if [ -S /var/lib/incus/unix.socket ] && [ ! -w /var/lib/incus/unix.socket ]; then
    timeout --foreground 180 sudo -n /usr/bin/incus admin waitready >/dev/null
  else
    timeout --foreground 180 /usr/bin/incus admin waitready >/dev/null
  fi
}

ensure_incus_platform() {
  local platform_root="$HOME/.cache/subyard-e2e-platform" marker temporary
  marker="$platform_root/.subyard-e2e-platform-marker"
  if ! command -v incus >/dev/null 2>&1 \
    || ! wait_incus_ready \
    || ! incus info >/dev/null 2>&1 \
    || ! incus storage show default --project default >/dev/null 2>&1 \
    || ! incus network show incusbr0 --project default >/dev/null 2>&1; then
    info 'reconciling the real Incus platform with the product installer'
    (
      # shellcheck source=tests/helpers/test-context.sh
      . "$ROOT/tests/helpers/test-context.sh"
      setup_test_context "$PLATFORM_STATE/platform-bootstrap"
      export SUBYARD_USER
      SUBYARD_USER="$(id -un)"
      export SUBYARD_OPERATOR_HOME="$HOME"
      export SUBYARD_CONFIG_DIR="$ROOT/config"
      export SUBYARD_CONFIG_HOME="$PLATFORM_STATE/platform-bootstrap-config"
      export SUBYARD_HOME="$platform_root"
      export STORAGE_PATH="$platform_root/incus/incus/storage"
      export HOST_BASE="$PLATFORM_STATE/platform-host-data"
      export RESTRICTED_DISK_PATHS="$HOST_BASE"
      set -a
      # shellcheck source=config/host.env
      . "$ROOT/config/host.env"
      set +a
      prepare_test_incus_dispatcher "$ROOT" || exit
      bash "$ROOT/scripts/01-install-incus.sh" --yes --zabbly
    )
  fi
  wait_incus_ready || die 'Incus did not become ready after platform reconciliation'
  incus info >/dev/null 2>&1 || die 'Incus owner API is unavailable'
  incus storage show default --project default >/dev/null 2>&1 \
    || die 'Incus default storage pool is unavailable'
  incus network show incusbr0 --project default >/dev/null 2>&1 \
    || die 'Incus managed bridge is unavailable'
  if [ -e "$marker" ]; then
    [ "$(<"$marker")" = subyard-e2e-platform-v1 ] \
      || die "unexpected shared E2E platform marker: $marker"
  else
    install -d -m 0711 "$platform_root"
    temporary="$(mktemp "$platform_root/.platform-marker.XXXXXX")"
    printf '%s\n' subyard-e2e-platform-v1 > "$temporary"
    chmod 0600 "$temporary"
    mv -f -- "$temporary" "$marker"
  fi
}


PLATFORM_STATE="/var/tmp/subyard-probe-id-writers-platform.$token"
if [ "$MODE" != clean ] && [ "$SEGMENT" = pre ]; then install -d -m 0700 "$PLATFORM_STATE"; ensure_incus_platform; fi
if [[ " $(id -nG) " != *" incus-admin "* ]] && [[ " $(id -nG "$(id -un)") " = *" incus-admin "* ]]; then
  printf -v command 'exec env SUBYARD_E2E_VM=1 SUBYARD_E2E_PROBE_TOKEN=%q SUBYARD_PROBE_BASE_COMMIT=%q PROBE_KEEP=%q bash %q' \
    "$token" "$BASE_COMMIT" "${PROBE_KEEP:-}" "$ROOT/dev/e2e/probe-id-writers.sh"
  for argument in "$@"; do printf -v command '%s %q' "$command" "$argument"; done
  exec sg incus-admin -c "$command"
fi
export SUBYARD_OPERATOR_HOME="$HOME"
export SUBYARD_CONFIG_HOME="$STATE/config"
export SUBYARD_HOME="$STATE/data"
export STORAGE_PATH="$HOME/.cache/subyard-e2e-platform/incus/incus/storage"
export SUBYARD_NO_AUDIT=1 SUBYARD_KEYS_SYSTEMD_SKIP_ENABLE=1 MIN_DISK_GIB=1
export YARD_RUNTIME_ROOT="$STATE/runtime" YARD_RELEASE_CACHE="$STATE/releases" YARD_BIN_DIR="$STATE/bin"
export YARD_SHELL_RC="$STATE/bashrc" YARD_LOGIN_RC="$STATE/profile"

yard() { "$YARD_BIN" -Y "$1" "${@:2}"; }
project() { printf 'subyard-%s\n' "$1"; }
instance() { printf 'yard-%s\n' "$1"; }
guest() { local name="$1"; shift; incus exec "$(instance "$name")" --project "$(project "$name")" -- "$@"; }
version() { "$YARD_BIN" --version; }
yard_id() { jq -er '.id' "$SUBYARD_CONFIG_HOME/yards/$1/identity.json"; }
policy() { incus project get default user.subyard.network_policy; }
acl_label() { # <registered name> <native name>: the label on the yard's managed ACL
  local acl
  acl="$(incus config device get "$(instance "$2")" eth0 security.acls --project "$(project "$2")" 2>/dev/null)" || acl=''
  [ -n "$acl" ] || acl="$(incus config show "$(instance "$2")" --project "$(project "$2")" --expanded | awk '/security.acls:/ {print $2; exit}')"
  incus network acl get "$acl" user.subyard.yard --project default
}
status_json() { yard "$BETA" network status --json; }
instance_state() { incus query "/1.0/instances/$(instance "$1")/state?project=$(project "$1")"; }
instance_status() { instance_state "$1" | jq -r '.status'; }
# The init process and host-side interface of eth0: both change on a restart or a NIC reattach.
live_nic() { instance_state "$1" | jq -r '"\(.pid) \(.network.eth0.host_name // "")"'; }
acl_name() { incus query "/1.0/instances/$(instance "$1")?project=$(project "$1")" | jq -r '.expanded_devices.eth0["security.acls"] // ""'; }
blocked() { # <from native> <to native>: no TCP connection to the other yard's address
  start_server "$2"
  ! guest "$1" timeout 4 bash -c "exec 3<>/dev/tcp/$(address "$2")/18080" >/dev/null 2>&1
}
converged() { status_json | jq -e '.converged == true and .isolation == true and ((.diagnostic // "") == "")' >/dev/null; }
wait_guest() {
  for _ in $(seq 1 120); do
    [[ "$(guest "$1" ip -4 address show dev eth0 scope global 2>/dev/null)" = *'inet '* ]] && return 0
    sleep 1
  done
  die "yard $1 did not become network-ready"
}
start_server() {
  guest "$1" sh -c 'nohup python3 -m http.server 18080 --bind 0.0.0.0 >/tmp/probe-http.log 2>&1 </dev/null & echo $! >/tmp/probe-http.pid'
  for _ in $(seq 1 30); do guest "$1" timeout 1 bash -c 'exec 3<>/dev/tcp/127.0.0.1/18080' >/dev/null 2>&1 && return 0; sleep 1; done
  die "server did not start in $1"
}
address() { status_json | jq -er --arg y "$1" '.bindings[] | select(.yard.name == $y) | .ipv4'; }
linked_reach() { # <from> <from native> <to> <to native>
  start_server "$4"
  guest "$2" timeout 4 bash -c "exec 3<>/dev/tcp/$(address "$3")/18080" >/dev/null 2>&1
}
restart() { yard "$1" stop --yes >/dev/null; yard "$1" start --yes >/dev/null; wait_guest "$2"; }
transition_ready() {
  "$YARD_BIN" migrate --check --json 2>/dev/null | jq -e '(.outcome // .inspection.outcome).status == "ready"' >/dev/null
}
candidate_update() {
  env YARD_RELEASE_BASE_URL="file://$ROOT/.subyard-acceptance/release" YARD_RELEASE_VERSION="$CANDIDATE_VERSION" \
    "$YARD_BIN" update --yes >"$STATE/update-$1.log" 2>&1 || { cat "$STATE/update-$1.log" >&2; die "update to the candidate failed ($1)"; }
  [ "$(version)" = "yard $CANDIDATE_VERSION" ] || die "update did not activate the candidate ($1)"
}
expect_refusal() { # <label> <text> <command...>
  local label="$1" text="$2"; shift 2
  if "$@" >"$STATE/$label.log" 2>&1; then cat "$STATE/$label.log" >&2; die "$label was accepted"; fi
  grep -Fq -- "$text" "$STATE/$label.log" || { cat "$STATE/$label.log" >&2; die "$label refused without '$text'"; }
  ok "$label refused: $text"
}
assignment() { # the assigned yard of the probe credential's newest record
  find "$SUBYARD_CONFIG_HOME" "$SUBYARD_HOME" -path "*/records/$(<"$STATE/credential")/*.json" -print0 \
    | xargs -0 jq -s -r 'sort_by(.assignmentEpoch // 0) | last | .assignedYard'
}
create_yard_config() {
  install -d -m 0700 "$SUBYARD_CONFIG_HOME/yards/$1"
  printf '# %s\nSSH_PORT=%s\nCODING_TOOL_INTEGRATIONS=\nENVIRONMENT_PROFILES=\nHOST_BASE=%s\nHOST_MOUNTS=\nRESTRICTED_DISK_PATHS=%s\nFORWARD_SSH_AGENT=0\n' \
    "$MARKER" "$2" "$STATE/host/$1" "$STATE/host/$1" > "$SUBYARD_CONFIG_HOME/yards/$1/config.env"
  chmod 0600 "$SUBYARD_CONFIG_HOME/yards/$1/config.env"
}

# Independent assertions of a phase are collected; the phase fails after reporting them all.
FAILURES=()
check() { # <message> <command...>
  local message="$1"; shift
  if "$@"; then return 0; fi
  FAILURES+=("$message")
  printf '  [FAIL] %s\n' "$message" >&2
}
checks_passed() {
  [ "${#FAILURES[@]}" = 0 ] && return 0
  local joined
  joined="$(printf '%s; ' "${FAILURES[@]}")"
  FAILURES=()
  die "${joined%; }"
}
same() { [ "$1" = "$2" ]; }
# Facts that later phases and segments read.
save() { printf '%s=%q\n' "$1" "$2" >> "$STATE/vars"; }
# shellcheck disable=SC1091 # Written by save.
load() { [ ! -f "$STATE/vars" ] || . "$STATE/vars"; }
policy_keyed() { policy | jq -e '.schema == 2 and all(.bindings[]; .yard.name | test("^[0-9a-f]{8}-"))' >/dev/null; }
names_yard() { status_json | jq -e --arg y "$1" '[.bindings[].yard.name] | index($y) != null' >/dev/null; }
lists_credential() { [[ "$(yard "$1" keys list)" = *probe-cred* ]]; }
single_link() { status_json | jq -e --arg g "$1" --arg b "$2" '.links == [{"a": ([$g, $b] | min), "b": ([$g, $b] | max)}]' >/dev/null; }
host_check() { "$YARD_BIN" check --host >"$STATE/$1.log" 2>&1; }

clean() {
  [ -f "$STATE/.marker" ] && [ "$(<"$STATE/.marker")" = "$MARKER" ] || return 0
  set +e
  if [ -x "$YARD_BIN" ]; then
    yard "$BETA" network isolation off --yes >/dev/null 2>&1
    for name in "$GAMMA" "$ALPHA" "$BETA" "$DELTA"; do
      [ -d "$SUBYARD_CONFIG_HOME/yards/$name" ] && yard "$name" teardown --full --yes >/dev/null 2>&1
    done
  fi
  for native in "$ALPHA" "$BETA" "$DELTA"; do
    if [ "$(incus project get "$(project "$native")" user.subyard.e2e 2>/dev/null)" = "$MARKER" ]; then
      incus delete --force "$(instance "$native")" --project "$(project "$native")" >/dev/null 2>&1
      incus project delete "$(project "$native")" >/dev/null 2>&1
    fi
  done
  sudo -n find "$STATE" -depth -delete
}
if [ "$MODE" = clean ]; then clean; exit 0; fi
on_exit() {
  local rc=$?
  if [ "$rc" != 0 ] && [ "${PROBE_KEEP:-}" != 1 ]; then clean; fi
  [ "$rc" = 0 ] || [ "${PROBE_KEEP:-}" != 1 ] || info "PROBE_KEEP=1: kept $STATE for a rerun of the failed phase"
  exit "$rc"
}
CANDIDATE_VERSION="$(jq -er '.version' "$ROOT/.subyard-acceptance/candidate.json")"

# The previous release, built once per base commit and kept in the cache.
build_base() {
  if [ ! -f "$BASE_CACHE/subyard-install.sh" ]; then
    command -v go >/dev/null || die 'go is required to build the previous release'
    info "building the previous release $BASE_VERSION from $BASE_COMMIT"
    local work
    work="$(mktemp -d "$STATE/base-build.XXXXXX")"
    install -d "$work/source" "$work/release"
    curl -fsSL --proto '=https' --tlsv1.2 --retry 3 --retry-all-errors --connect-timeout 20 --max-time 300 \
      "https://codeload.github.com/subyard/subyard/tar.gz/$BASE_COMMIT" -o "$work/source.tar.gz"
    tar -xzf "$work/source.tar.gz" -C "$work/source" --strip-components=1
    bash "$work/source/dev/package-engine.sh" --version "$BASE_VERSION" --output-dir "$work/release" >/dev/null
    install -d "$(dirname "$BASE_CACHE")"
    mv -T -- "$work/release" "$BASE_CACHE"
  else
    info "previous release $BASE_VERSION from the cache of $BASE_COMMIT"
  fi
}

phase_base() {
  build_base
  env YARD_RELEASE_BASE_URL="file://$BASE_CACHE" bash "$BASE_CACHE/subyard-install.sh" \
    --version "$BASE_VERSION" --yes >"$STATE/base-install.log" 2>&1 || { cat "$STATE/base-install.log" >&2; die 'base install failed'; }
  [ "$(version)" = "yard $BASE_VERSION" ] || die 'the previous release is not active'
  local names=("$ALPHA" "$BETA")
  # Lane b keeps delta unlinked: isolation must keep blocking it from both linked yards.
  [ "$LANE" = a ] || names+=("$DELTA")
  info "previous release: isolated yards ${names[*]}, alpha and beta linked, an exclusive credential"
  create_yard_config "$ALPHA" $((37000 + RANDOM % 2000))
  create_yard_config "$BETA" $((39000 + RANDOM % 2000))
  [ "$LANE" = a ] || create_yard_config "$DELTA" $((43000 + RANDOM % 2000))
  for name in "${names[@]}"; do
    yard "$name" init --yes >"$STATE/init-$name.log" 2>&1 || { cat "$STATE/init-$name.log" >&2; die "init $name failed"; }
    incus project set "$(project "$name")" user.subyard.e2e="$MARKER"
    yard "$name" start --yes >/dev/null
    wait_guest "$name"
  done
  yard "$BETA" network link "$ALPHA" "$BETA" --yes >/dev/null
  yard "$BETA" network isolation on --yes >/dev/null
  converged || die 'isolation did not converge on the previous release'
  save ALPHA_ID "$(yard_id "$ALPHA")"
  save BETA_ID "$(yard_id "$BETA")"
  save CURRENT "$ALPHA"
  printf 'probe-secret' | yard "$ALPHA" keys add probe-cred --kind token --zone exclusive --consumer none --exclusive --yes >/dev/null \
    || die 'exclusive credential add failed'
  yard "$ALPHA" keys list | awk -F '\t' '$8=="probe-cred" {print $1}' > "$STATE/credential"
  [ -s "$STATE/credential" ] || die 'the credential is not listed'
  verdict "previous release: assignment $(assignment), policy schema $(policy | jq -r '.schema // 1'), ACL label $(acl_label "$ALPHA" "$ALPHA")"
}

phase_update() {
  candidate_update first
  check 'the update changed the yard ID of alpha' same "$(yard_id "$ALPHA")" "$ALPHA_ID"
  check 'the update changed the yard ID of beta' same "$(yard_id "$BETA")" "$BETA_ID"
  # Until a network write the running yard's ACL keeps the name label the previous release wrote.
  check "the update relabelled the running yard's ACL: $(acl_label "$ALPHA" "$ALPHA")" same "$(acl_label "$ALPHA" "$ALPHA")" "$ALPHA"
  check 'the update stopped alpha' same "$(instance_status "$ALPHA")" Running
  check 'the update left the policy unconverged' converged
  save ACL_NAME "$(acl_name "$ALPHA")"
  checks_passed
}

# A stop and start labels the stopped yard's ACL with its ID and restores its NIC reference.
phase_relabel() {
  restart "$ALPHA" "$ALPHA"
  check "the restart did not label the ACL with the ID: $(acl_label "$ALPHA" "$ALPHA")" same "$(acl_label "$ALPHA" "$ALPHA")" "$ALPHA_ID"
  check "the restart changed or dropped the NIC's ACL reference: $(acl_name "$ALPHA")" same "$(acl_name "$ALPHA")" "$ACL_NAME"
  check 'the restart left the policy unconverged' converged
  check 'the link does not carry traffic after the restart' linked_reach "$BETA" "$BETA" "$ALPHA" "$ALPHA"
  checks_passed
}

# One policy write keys the policy by ID; keys sync keys the credential assignment by ID.
phase_writes() {
  yard "$BETA" network unlink "$ALPHA" "$BETA" --yes >/dev/null || die 'unlink failed'
  yard "$BETA" network link "$ALPHA" "$BETA" --yes >/dev/null || die 'link failed'
  check 'the policy write left the policy unconverged' converged
  check "the policy write did not key the policy by ID: $(policy | jq -c '{schema, links}')" policy_keyed
  check "the policy write left beta's ACL labelled by name: $(acl_label "$BETA" "$BETA")" same "$(acl_label "$BETA" "$BETA")" "$BETA_ID"
  check 'the link does not carry traffic after the policy write' linked_reach "$BETA" "$BETA" "$ALPHA" "$ALPHA"
  yard "$ALPHA" keys sync --yes >"$STATE/keys-sync.log" 2>&1 || { cat "$STATE/keys-sync.log" >&2; die 'keys sync failed'; }
  check "keys sync did not assign the credential by ID: $(assignment)" \
    same "$(assignment)" "$(jq -er .actorId "$SUBYARD_CONFIG_HOME/keys/identity.json")/$ALPHA_ID"
  checks_passed
}

# Optional: a plain rename of the restarted yard. Its failure is its own verdict; the R2 gate
# continues under the name the yard has.
phase_rename() {
  if yard "$ALPHA" rename "$GAMMA" --yes >"$STATE/rename.log" 2>&1; then
    save CURRENT "$GAMMA"
    CURRENT="$GAMMA"
    verdict "plain rename of the restarted yard: renamed to $GAMMA; ACL label $(acl_label "$GAMMA" "$ALPHA"), converged $(converged && echo yes || echo no)"
  else
    verdict "plain rename of the restarted yard: FAILED: $(tr '\n' ' ' <"$STATE/rename.log" | cut -c1-400)"
  fi
}

phase_rollback() {
  transition_ready || die 'the candidate is not Ready before the rollback'
  "$YARD_BIN" update --rollback --yes >"$STATE/rollback.log" 2>&1 || { cat "$STATE/rollback.log" >&2; die 'the rollback failed'; }
  check 'the rollback did not activate the previous release' same "$(version)" "yard $BASE_VERSION"
  check 'the previous release is not Ready after the rollback' transition_ready
  checks_passed
}

# The previous release reads the ID-keyed stores under the yard's current name.
r2_reads() { # <when>
  check "$1: the previous release does not read the ID-keyed policy as converged" converged
  check "$1: the previous release does not name yard $CURRENT" names_yard "$CURRENT"
  check "$1: the previous release does not list the credential of $CURRENT" lists_credential "$CURRENT"
  check "$1: the link does not carry traffic on the previous release" linked_reach "$BETA" "$BETA" "$CURRENT" "$ALPHA"
  check "$1: check --host failed on the previous release" host_check "check-r2-${1// /-}"
  verdict "$1: policy $(status_json | jq -c '{converged, links, names: [.bindings[].yard.name]}' 2>/dev/null)"
}

phase_r2_read() {
  r2_reads 'after the rollback'
  checks_passed
  # The previous release starts yards whose ACLs and policy are keyed by ID.
  restart "$CURRENT" "$ALPHA"
  restart "$BETA" "$BETA"
  check 'restarts on the previous release left the policy unconverged' converged
  check 'the link is lost after restarts on the previous release' linked_reach "$CURRENT" "$ALPHA" "$BETA" "$BETA"
  if [ "$CURRENT" != "$ALPHA" ]; then
    create_yard_config "$ALPHA" $((41000 + RANDOM % 2000))
    if yard "$ALPHA" init --yes >"$STATE/init-old-name.log" 2>&1; then
      FAILURES+=('the previous release initialised the old name of the renamed yard')
    fi
    verdict "previous release init of the old name: $(tr '\n' ' ' <"$STATE/init-old-name.log" | cut -c1-400)"
    find "$SUBYARD_CONFIG_HOME/yards/$ALPHA" -depth -delete
  fi
  checks_passed
}

phase_r2_reboot() {
  check 'the previous release is not active after the reboot' same "$(version)" "yard $BASE_VERSION"
  wait_guest "$ALPHA"; wait_guest "$BETA"
  r2_reads 'after the reboot'
  check 'the previous release is not Ready after the reboot' transition_ready
  if "$YARD_BIN" update --version "$REFUSED_VERSION" --yes >"$STATE/version-refused.log" 2>&1; then
    FAILURES+=("the previous release accepted an update to $REFUSED_VERSION")
  else
    check "the update to $REFUSED_VERSION was refused without core:yard-stores: $(tr '\n' ' ' <"$STATE/version-refused.log" | cut -c1-300)" \
      grep -Fq core:yard-stores "$STATE/version-refused.log"
  fi
  checks_passed
}

# Lane b: Incus updates no ACL a restricted-project NIC references, so a running yard whose ACL
# carries its name is refused before the rename journal and left untouched.
phase_refuse_running() {
  local live
  live="$(live_nic "$ALPHA")"
  [[ "$live" =~ ^[0-9]+\ [^\ ]+$ ]] || die "precondition: live NIC state '$live'"
  check 'precondition: the link does not carry traffic' linked_reach "$BETA" "$BETA" "$ALPHA" "$ALPHA"
  check 'precondition: isolation does not block the unlinked yard' blocked "$ALPHA" "$DELTA"
  expect_refusal rename-running "restart it with yard -Y $ALPHA stop and yard -Y $ALPHA start" yard "$ALPHA" rename "$GAMMA" --yes
  check 'the refused rename left a journal' test ! -e "$SUBYARD_CONFIG_HOME/.sync/yard-rename.json"
  check 'the refused rename changed the ACL label' same "$(acl_label "$ALPHA" "$ALPHA")" "$ALPHA"
  check 'the refused rename restarted the yard or reattached its NIC' same "$(live_nic "$ALPHA")" "$live"
  checks_passed
}

phase_relabel_b() {
  phase_relabel
  check 'isolation does not block the unlinked yard after the restart' blocked "$ALPHA" "$DELTA"
  checks_passed
}

# The rename of the running ID-labelled yard, killed after its journal and resumed, keeps the
# ACL, NIC, process, link traffic and isolation.
phase_rename_killed() {
  local live journal="$SUBYARD_CONFIG_HOME/.sync/yard-rename.json" holder renamer
  live="$(live_nic "$ALPHA")"
  # The rename waits for the host network lock after publishing its journal.
  flock -x /run/lock/subyard-network/policy.lock sleep 120 &
  holder=$!
  "$YARD_BIN" -Y "$ALPHA" rename "$GAMMA" --yes >"$STATE/rename-killed.log" 2>&1 &
  renamer=$!
  for _ in $(seq 1 300); do [ -e "$journal" ] && break; sleep 0.1; done
  if [ -e "$journal" ]; then
    sleep 1
    kill -9 "$renamer" 2>/dev/null || true
  fi
  kill "$holder" 2>/dev/null || true
  wait "$holder" 2>/dev/null || true
  wait "$renamer" 2>/dev/null || true
  verdict "rename under the held network lock: journal $([ -e "$journal" ] && echo pending || echo absent), yards/$ALPHA $([ -d "$SUBYARD_CONFIG_HOME/yards/$ALPHA" ] && echo present || echo absent); log: $(tr '\n' ' ' <"$STATE/rename-killed.log" | cut -c1-300)"
  if [ -e "$journal" ]; then
    [ -d "$SUBYARD_CONFIG_HOME/yards/$ALPHA" ] || die 'the killed rename passed its commit point'
    expect_refusal rollback-pending-rename 'rename' "$YARD_BIN" update --rollback --yes
    yard "$ALPHA" rename "$GAMMA" --yes >"$STATE/rename-rerun.log" 2>&1 \
      || { cat "$STATE/rename-rerun.log" >&2; die 'the rerun of the killed rename failed'; }
  elif [ -d "$SUBYARD_CONFIG_HOME/yards/$ALPHA" ]; then
    yard "$ALPHA" rename "$GAMMA" --yes >"$STATE/rename.log" 2>&1 || { cat "$STATE/rename.log" >&2; die 'rename of the running yard failed'; }
  fi
  [ -d "$SUBYARD_CONFIG_HOME/yards/$GAMMA" ] && [ ! -e "$SUBYARD_CONFIG_HOME/yards/$ALPHA" ] || die 'the rename did not finish'
  save CURRENT "$GAMMA"
  CURRENT="$GAMMA"
  check 'the rerun left the rename journal' test ! -e "$journal"
  check 'the rename changed the yard ID' same "$(yard_id "$GAMMA")" "$ALPHA_ID"
  check 'the rename left the policy unconverged' converged
  check "the rename changed the ACL label: $(acl_label "$GAMMA" "$ALPHA")" same "$(acl_label "$GAMMA" "$ALPHA")" "$ALPHA_ID"
  check "the rename changed the ACL name: $(acl_name "$ALPHA")" same "$(acl_name "$ALPHA")" "$ACL_NAME"
  check 'the rename stopped the yard' same "$(instance_status "$ALPHA")" Running
  check "the rename restarted the yard or reattached its NIC: $live -> $(live_nic "$ALPHA")" same "$(live_nic "$ALPHA")" "$live"
  check 'the rename did not key the policy by ID' policy_keyed
  check 'isolation no longer blocks the unlinked yard from the renamed yard' blocked "$ALPHA" "$DELTA"
  check 'isolation no longer blocks the unlinked yard from its peer' blocked "$BETA" "$DELTA"
  check 'the renamed yard lost its link' single_link "$GAMMA" "$BETA"
  check 'the renamed yard is unreachable over its link' linked_reach "$BETA" "$BETA" "$GAMMA" "$ALPHA"
  if yard "$GAMMA" keys sync --yes >"$STATE/keys-sync.log" 2>&1; then
    check "keys sync did not assign the credential by ID: $(assignment)" \
      same "$(assignment)" "$(jq -er .actorId "$SUBYARD_CONFIG_HOME/keys/identity.json")/$ALPHA_ID"
  else
    FAILURES+=("keys sync failed: $(tr '\n' ' ' <"$STATE/keys-sync.log" | cut -c1-300)")
  fi
  check 'the candidate is not Ready after the rename' transition_ready
  checks_passed
}

phase_rename_back() {
  local live
  live="$(live_nic "$ALPHA")"
  yard "$GAMMA" rename "$ALPHA" --yes >"$STATE/rename-back.log" 2>&1 || { cat "$STATE/rename-back.log" >&2; die 'renaming back failed'; }
  save CURRENT "$ALPHA"
  CURRENT="$ALPHA"
  check 'renaming back changed the yard ID' same "$(yard_id "$ALPHA")" "$ALPHA_ID"
  check 'renaming back changed the ACL label' same "$(acl_label "$ALPHA" "$ALPHA")" "$ALPHA_ID"
  check 'renaming back restarted the yard or reattached its NIC' same "$(live_nic "$ALPHA")" "$live"
  check 'renaming back left the policy unconverged' converged
  check 'the candidate is not Ready after renaming back' transition_ready
  checks_passed
}

phase_b_reboot() {
  check 'the candidate is not active after the reboot' same "$(version)" "yard $CANDIDATE_VERSION"
  wait_guest "$ALPHA"; wait_guest "$BETA"
  check 'the boot on the candidate left the policy unconverged' converged
  check 'the link is lost after the reboot on the candidate' linked_reach "$ALPHA" "$ALPHA" "$BETA" "$BETA"
  check 'isolation does not block the unlinked yard after the reboot' blocked "$ALPHA" "$DELTA"
  check "the assignment changed: $(assignment)" same "$(assignment)" "$(jq -er .actorId "$SUBYARD_CONFIG_HOME/keys/identity.json")/$ALPHA_ID"
  check 'the candidate is not Ready after the reboot' transition_ready
  check 'final check --host failed' host_check check-final
  checks_passed
}

case "$LANE:$SEGMENT" in
  a:pre) PHASES=(base update relabel writes rename rollback r2-read) ;;
  a:post) PHASES=(r2-reboot) ;;
  b:pre) PHASES=(base update refuse-running relabel-b rename-killed rename-back) ;;
  b:post) PHASES=(b-reboot) ;;
esac
if [ -n "$FROM$ONLY" ] && [[ " ${PHASES[*]} " != *" $FROM$ONLY "* ]]; then die "lane $LANE $SEGMENT has no phase $FROM$ONLY"; fi

if [ ! -e "$STATE" ]; then
  [ "$SEGMENT" = pre ] && [ "${PHASES[0]}" = base ] && [ -z "$FROM$ONLY" ] || die "probe state is missing: $STATE"
  install -d -m 0700 "$STATE" "$STATE/done"
  printf '%s\n' "$MARKER" > "$STATE/.marker"
fi
[ -f "$STATE/.marker" ] && [ "$(<"$STATE/.marker")" = "$MARKER" ] || die 'probe state belongs to another run'
trap on_exit EXIT
load
if [ "$SEGMENT" = post ]; then for _ in $(seq 1 120); do converged && break; sleep 1; done; fi

started=0
for phase in "${PHASES[@]}"; do
  if [ -n "$ONLY" ]; then [ "$phase" = "$ONLY" ] || continue
  elif [ -n "$FROM" ] && [ "$started" = 0 ]; then [ "$phase" = "$FROM" ] || continue
  elif [ -e "$STATE/done/$phase" ]; then info "phase $phase already done"; continue
  fi
  started=1
  info "lane $LANE phase $phase"
  "phase_${phase//-/_}"
  touch "$STATE/done/$phase"
  load
  ok "phase $phase"
done
trap - EXIT
ok "lane $LANE $SEGMENT segment finished"
