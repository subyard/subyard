#!/usr/bin/env bash
# shellcheck disable=SC2015,SC2031,SC2317 # Guarded A && B || die checks; the trap handler runs indirectly.
# Probe (not for merge): stores written by stable yard ID across update, rename, interrupted
# rename and rollback, rollback back to a stand-in of the previous release built from a pinned
# commit, and two host reboots (one on the previous release, one on the candidate).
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
  slot='' target_alias=e2e-vm-1 bundle='' bundle_hash='' token='' prepared=0 cleanup_failed=0 rc=0
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --slot) slot="$2"; shift 2 ;;
      --base) BASE_COMMIT="$2"; shift 2 ;;
      *) printf 'usage: probe-id-writers.sh --slot N [--base COMMIT]\n' >&2; return 2 ;;
    esac
  done
  [ -n "$slot" ] && [[ "$BASE_COMMIT" =~ ^[0-9a-f]{40}$ ]] \
    || { printf 'probe-id-writers: --slot and a full --base commit are required\n' >&2; return 2; }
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
      SUBYARD_PROBE_BASE_COMMIT="$BASE_COMMIT" bash dev/e2e/probe-id-writers.sh "$1"
    cleanup_guest 1
  }

  acquire_lease
  start_lease_keeper
  bundle="$LOCAL_TEMP/worktree.tar.gz"
  build_bundle "$ROOT" "$bundle"
  bundle_hash="$(sha256sum "$bundle" | awk '{print $1}')"
  token="p${LEASE_GENERATION}"
  prepared=1
  guest_phase prepare
  info 'rebooting on the previous release after the rollback'
  reboot_vm
  guest_phase after-rollback
  info 'rebooting on the candidate'
  reboot_vm
  guest_phase after-update
  prepared=0
  guest_phase clean
  ok 'stable-ID writers survived update, rename, interruptions, rollback and two reboots'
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
case "$MODE" in prepare|after-rollback|after-update|clean) ;; *) die 'unknown guest mode' ;; esac
token="${SUBYARD_E2E_PROBE_TOKEN:-}"
[[ "$token" =~ ^[a-z0-9]+$ ]] || die 'invalid probe token'
[[ "$BASE_COMMIT" =~ ^[0-9a-f]{40}$ ]] || die 'invalid base commit'
STATE="/var/tmp/subyard-probe-id-writers.$token"
MARKER="subyard-probe-id-writers-$token"
ALPHA="pa-$token" BETA="pb-$token" GAMMA="pg-$token" DELTA="pd-$token"
YARD_BIN="$STATE/bin/yard"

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
if [ "$MODE" = prepare ]; then install -d -m 0700 "$PLATFORM_STATE"; ensure_incus_platform; fi
if [[ " $(id -nG) " != *" incus-admin "* ]] && [[ " $(id -nG "$(id -un)") " = *" incus-admin "* ]]; then
  printf -v command 'exec env SUBYARD_E2E_VM=1 SUBYARD_E2E_PROBE_TOKEN=%q SUBYARD_PROBE_BASE_COMMIT=%q bash %q %q' \
    "$token" "$BASE_COMMIT" "$ROOT/dev/e2e/probe-id-writers.sh" "$MODE"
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
on_exit() { local rc=$?; [ "$rc" = 0 ] || { clean; }; exit "$rc"; }
CANDIDATE_VERSION="$(jq -er '.version' "$ROOT/.subyard-acceptance/candidate.json")"

if [ "$MODE" = prepare ]; then
  [ ! -e "$STATE" ] || die "state already exists: $STATE"
  install -d -m 0700 "$STATE"
  printf '%s\n' "$MARKER" > "$STATE/.marker"
  trap on_exit EXIT
  command -v go >/dev/null || die 'go is required to build the previous release'

  info "building the previous release $BASE_VERSION from $BASE_COMMIT"
  install -d "$STATE/base-source" "$STATE/base-release"
  curl -fsSL --proto '=https' --tlsv1.2 --retry 3 --retry-all-errors --connect-timeout 20 --max-time 300 \
    "https://codeload.github.com/subyard/subyard/tar.gz/$BASE_COMMIT" -o "$STATE/base-source.tar.gz"
  tar -xzf "$STATE/base-source.tar.gz" -C "$STATE/base-source" --strip-components=1
  bash "$STATE/base-source/dev/package-engine.sh" --version "$BASE_VERSION" --output-dir "$STATE/base-release" >/dev/null
  env YARD_RELEASE_BASE_URL="file://$STATE/base-release" bash "$STATE/base-release/subyard-install.sh" \
    --version "$BASE_VERSION" --yes >"$STATE/base-install.log" 2>&1 || { cat "$STATE/base-install.log" >&2; die 'base install failed'; }
  [ "$(version)" = "yard $BASE_VERSION" ] || die 'the previous release is not active'

  info 'previous release: two linked isolated yards and an exclusive credential'
  create_yard_config "$ALPHA" $((37000 + RANDOM % 2000))
  create_yard_config "$BETA" $((39000 + RANDOM % 2000))
  # Delta stays unlinked: isolation must keep blocking it from both linked yards.
  create_yard_config "$DELTA" $((43000 + RANDOM % 2000))
  for name in "$ALPHA" "$BETA" "$DELTA"; do
    yard "$name" init --yes >"$STATE/init-$name.log" 2>&1 || { cat "$STATE/init-$name.log" >&2; die "init $name failed"; }
    incus project set "$(project "$name")" user.subyard.e2e="$MARKER"
    yard "$name" start --yes >/dev/null
    wait_guest "$name"
  done
  yard "$BETA" network link "$ALPHA" "$BETA" --yes >/dev/null
  yard "$BETA" network isolation on --yes >/dev/null
  converged || die 'isolation did not converge on the previous release'
  ALPHA_ID="$(yard_id "$ALPHA")"; BETA_ID="$(yard_id "$BETA")"
  printf '%s\n' "$ALPHA_ID" > "$STATE/alpha-id"
  printf 'probe-secret' | yard "$ALPHA" keys add probe-cred --kind token --zone exclusive --consumer none --exclusive --yes >/dev/null \
    || die 'exclusive credential add failed'
  yard "$ALPHA" keys list | awk -F '\t' '$8=="probe-cred" {print $1}' > "$STATE/credential"
  [ -s "$STATE/credential" ] || die 'the credential is not listed'
  verdict "previous release: assignment $(assignment), policy schema $(policy | jq -r '.schema // 1'), ACL label $(acl_label "$ALPHA" "$ALPHA")"

  info 'candidate: update, then a running name-labelled yard is refused until restarted'
  candidate_update first
  [ "$(yard_id "$ALPHA")" = "$ALPHA_ID" ] && [ "$(yard_id "$BETA")" = "$BETA_ID" ] || die 'the update changed a yard ID'
  # The running yard's ACL keeps the name label the previous release wrote until a network write.
  label="$(acl_label "$ALPHA" "$ALPHA")" || label=''
  [ "$label" = "$ALPHA" ] || die "precondition: the running yard's ACL label after the update is '${label}', not its name"
  [ "$(instance_status "$ALPHA")" = Running ] || die 'precondition: the yard is not running before the rename'
  live_before="$(live_nic "$ALPHA")"
  acl_before="$(acl_name "$ALPHA")"
  [ -n "$acl_before" ] && [[ "$live_before" =~ ^[0-9]+\ [^\ ]+$ ]] || die "precondition: live NIC state '$live_before', ACL '$acl_before'"
  linked_reach "$BETA" "$BETA" "$ALPHA" "$ALPHA" || die 'precondition: the link does not carry traffic before the rename'
  blocked "$ALPHA" "$DELTA" || die 'precondition: isolation does not block the unlinked yard'

  # Incus cannot update the ACL of a running NIC in another project, so the rename refuses
  # before its journal and leaves the yard, its NIC and its ACL untouched.
  expect_refusal rename-running "restart it with yard -Y $ALPHA stop and yard -Y $ALPHA start" yard "$ALPHA" rename "$GAMMA" --yes
  [ ! -e "$SUBYARD_CONFIG_HOME/.sync/yard-rename.json" ] || die 'the refused rename left a journal'
  [ "$(acl_label "$ALPHA" "$ALPHA")" = "$ALPHA" ] && [ "$(live_nic "$ALPHA")" = "$live_before" ] \
    || die 'the refused rename changed the running yard or its ACL'
  # The named restart labels the ACL with the ID while the yard is stopped.
  restart "$ALPHA" "$ALPHA"
  [ "$(acl_label "$ALPHA" "$ALPHA")" = "$ALPHA_ID" ] || die "the restart did not label the ACL with the ID: $(acl_label "$ALPHA" "$ALPHA")"
  [ "$(acl_name "$ALPHA")" = "$acl_before" ] || die 'the restart changed the ACL name'
  live_before="$(live_nic "$ALPHA")"
  linked_reach "$BETA" "$BETA" "$ALPHA" "$ALPHA" || die 'the link does not carry traffic after the restart'
  blocked "$ALPHA" "$DELTA" || die 'isolation does not block the unlinked yard after the restart'

  info 'candidate: a running isolated yard renamed while a kill interrupts its pre-commit conversion'
  # The rename waits for the host network lock after publishing its journal.
  flock -x /run/lock/subyard-network/policy.lock sleep 120 &
  holder=$!
  "$YARD_BIN" -Y "$ALPHA" rename "$GAMMA" --yes >"$STATE/rename-killed.log" 2>&1 &
  renamer=$!
  journal="$SUBYARD_CONFIG_HOME/.sync/yard-rename.json"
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
    [ ! -e "$journal" ] || die 'the rerun left the rename journal'
  elif [ -d "$SUBYARD_CONFIG_HOME/yards/$ALPHA" ]; then
    yard "$ALPHA" rename "$GAMMA" --yes >"$STATE/rename.log" 2>&1 || { cat "$STATE/rename.log" >&2; die 'rename of the running yard failed'; }
  fi
  [ -d "$SUBYARD_CONFIG_HOME/yards/$GAMMA" ] && [ ! -e "$SUBYARD_CONFIG_HOME/yards/$ALPHA" ] || die 'the rename did not finish'
  [ "$(yard_id "$GAMMA")" = "$ALPHA_ID" ] || die 'the rename changed the yard ID'
  converged || die 'the rename left the policy unconverged'
  # The running ID-labelled yard is renamed without a restart: same ACL, NIC and process, traffic and isolation kept.
  [ "$(acl_label "$GAMMA" "$ALPHA")" = "$ALPHA_ID" ] || die "the rename changed the ACL label: $(acl_label "$GAMMA" "$ALPHA")"
  [ "$(acl_name "$ALPHA")" = "$acl_before" ] || die "the rename changed the ACL name: $acl_before -> $(acl_name "$ALPHA")"
  [ "$(instance_status "$ALPHA")" = Running ] || die 'the rename stopped the yard'
  [ "$(live_nic "$ALPHA")" = "$live_before" ] || die "the rename restarted the yard or reattached its NIC: $live_before -> $(live_nic "$ALPHA")"
  policy | jq -e '.schema == 2 and all(.bindings[]; .yard.name | test("^[0-9a-f]{8}-"))' >/dev/null \
    || { policy >&2; die 'the rename did not key the policy by ID'; }
  blocked "$ALPHA" "$DELTA" || die 'isolation no longer blocks the unlinked yard from the renamed yard'
  blocked "$BETA" "$DELTA" || die 'isolation no longer blocks the unlinked yard from its peer'
  verdict "running ID-labelled yard renamed: ACL $acl_before, NIC and process $live_before kept"
  yard "$GAMMA" keys sync --yes >/dev/null || die 'keys sync failed'
  [ "$(assignment)" = "$(jq -er .actorId "$SUBYARD_CONFIG_HOME/keys/identity.json")/$ALPHA_ID" ] \
    || die "keys sync did not assign the credential by ID: $(assignment)"
  status_json | jq -e --arg g "$GAMMA" --arg b "$BETA" '.links == [{"a": ([$g, $b] | min), "b": ([$g, $b] | max)}]' >/dev/null \
    || { status_json >&2; die 'the renamed yard lost its link'; }
  linked_reach "$BETA" "$BETA" "$GAMMA" "$ALPHA" || die 'the renamed yard is unreachable over its link'
  transition_ready || die 'the candidate is not Ready after the rename'
  CANDIDATE_TARGET="$(readlink "$YARD_RUNTIME_ROOT/current")"
  printf '%s\n' "$CANDIDATE_TARGET" > "$STATE/candidate-target"

  info 'rollback killed after its link exchange, finished by the previous release'
  "$YARD_BIN" update --rollback --yes >"$STATE/rollback-killed.log" 2>&1 &
  roller=$!
  killed=0
  for _ in $(seq 1 6000); do
    if [ "$(readlink "$YARD_RUNTIME_ROOT/current")" != "$CANDIDATE_TARGET" ]; then kill -9 "$roller" 2>/dev/null && killed=1; break; fi
    kill -0 "$roller" 2>/dev/null || break
    sleep 0.05
  done
  wait "$roller" 2>/dev/null || true
  verdict "rollback killed after the link exchange: $killed; ready before finishing: $(transition_ready && echo yes || echo no)"
  [ "$(version)" = "yard $BASE_VERSION" ] || die 'the rollback did not activate the previous release'
  if ! transition_ready; then
    # The release the journal targets is current, so migrate resumes the transaction.
    "$YARD_BIN" migrate --yes >"$STATE/rollback-finish.log" 2>&1 \
      || { cat "$STATE/rollback-finish.log" >&2; die 'the previous release did not finish the interrupted rollback'; }
  fi
  transition_ready || die 'the previous release is not Ready after the rollback'
  "$YARD_BIN" check --host >"$STATE/check-base.log" 2>&1 || { cat "$STATE/check-base.log" >&2; die 'check --host failed on the previous release'; }

  info 'previous release: reads the ID-keyed stores under the new name and refuses older targets'
  converged || { status_json >&2; die 'the previous release does not read the ID-keyed policy as converged'; }
  status_json | jq -e --arg g "$GAMMA" '[.bindings[].yard.name] | index($g) != null' >/dev/null \
    || { status_json >&2; die 'the previous release does not name the renamed yard'; }
  [[ "$(yard "$GAMMA" keys list)" = *probe-cred* ]] || die 'the previous release does not list the credential'
  verdict "previous release credential view: $(yard "$GAMMA" keys list | awk -F '\t' '$8=="probe-cred"')"
  expect_refusal version-refused "core:yard-stores" "$YARD_BIN" update --version "$REFUSED_VERSION" --yes
  create_yard_config "$ALPHA" $((41000 + RANDOM % 2000))
  expect_refusal init-old-name '' yard "$ALPHA" init --yes
  verdict "previous release init of the old name: $(tr '\n' ' ' <"$STATE/init-old-name.log" | cut -c1-400)"
  find "$SUBYARD_CONFIG_HOME/yards/$ALPHA" -depth -delete
  restart "$GAMMA" "$ALPHA"
  restart "$BETA" "$BETA"
  converged || die 'restarts on the previous release left the policy unconverged'
  linked_reach "$GAMMA" "$ALPHA" "$BETA" "$BETA" || die 'the link is lost on the previous release'
  trap - EXIT
  ok 'prepared for the reboot on the previous release'
  exit 0
fi

[ -f "$STATE/.marker" ] && [ "$(<"$STATE/.marker")" = "$MARKER" ] || die 'probe state is missing'
trap on_exit EXIT
ALPHA_ID="$(<"$STATE/alpha-id")"
for _ in $(seq 1 120); do converged && break; sleep 1; done

if [ "$MODE" = after-rollback ]; then
  [ "$(version)" = "yard $BASE_VERSION" ] || die 'the previous release is not active after reboot'
  converged || { status_json >&2; die 'the boot on the previous release left the policy unconverged'; }
  wait_guest "$ALPHA"; wait_guest "$BETA"
  linked_reach "$BETA" "$BETA" "$GAMMA" "$ALPHA" || die 'the link is lost after the reboot on the previous release'
  ok 'the previous release booted the ID-keyed policy'

  info 'candidate again: restart before the rename back'
  candidate_update second
  [ "$(yard_id "$GAMMA")" = "$ALPHA_ID" ] || die 'the second update changed the yard ID'
  restart "$GAMMA" "$ALPHA"
  yard "$GAMMA" rename "$ALPHA" --yes >"$STATE/rename-back.log" 2>&1 || { cat "$STATE/rename-back.log" >&2; die 'renaming back failed'; }
  [ "$(yard_id "$ALPHA")" = "$ALPHA_ID" ] && [ "$(acl_label "$ALPHA" "$ALPHA")" = "$ALPHA_ID" ] || die 'renaming back changed the ID or label'
  transition_ready || die 'the candidate is not Ready after renaming back'
  trap - EXIT
  ok 'prepared for the reboot on the candidate'
  exit 0
fi

# after-update
[ "$(version)" = "yard $CANDIDATE_VERSION" ] || die 'the candidate is not active after reboot'
converged || { status_json >&2; die 'the boot on the candidate left the policy unconverged'; }
wait_guest "$ALPHA"; wait_guest "$BETA"
linked_reach "$ALPHA" "$ALPHA" "$BETA" "$BETA" || die 'the link is lost after the reboot on the candidate'
[ "$(assignment)" = "$(jq -er .actorId "$SUBYARD_CONFIG_HOME/keys/identity.json")/$ALPHA_ID" ] || die "the assignment changed: $(assignment)"
transition_ready || die 'the candidate is not Ready after the reboot'
"$YARD_BIN" check --host >"$STATE/check-final.log" 2>&1 || { cat "$STATE/check-final.log" >&2; die 'final check --host failed'; }
trap - EXIT
ok 'the candidate booted the ID-keyed stores'
