#!/usr/bin/env bash
# Real-host acceptance for opt-in isolation and explicit links between local yards.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

controller_main() {
  local -a lane_args=("$@")
  slot=''
  target_vm=1
  target_alias=''
  vm_set=0
  bundle=''
  bundle_hash=''
  token=''
  before_boot=''
  after_boot=''
  down=0
  up=0
  system_state=''
  power_snapshot=''
  power_started=''
  system_rc=0
  ready=0
  power_ready=0
  prepared=0
  cleanup_failed=0
  rc=0
  report_power_failure() {
    printf 'agent-e2e: boot power reconciler status:\n' >&2
    sed -n -E '/^(LoadState|ActiveState|SubState|Result|ExecMainStatus|ExecMainStartTimestampMonotonic)=/p' \
      <<<"$power_snapshot" >&2
    printf 'agent-e2e: boot power reconciler journal (current boot, last 40 lines):\n' >&2
    timeout --foreground 15 ssh -F "$CLIENT_CONFIG" -T \
      -o ConnectTimeout=3 -o ConnectionAttempts=1 "$target_alias" -- \
      sudo -n journalctl -b -u subyard-power-reconcile.service \
        --no-pager -n 40 -o short-monotonic >&2 || true
  }
  usage() {
    printf 'Usage: dev/e2e/yard-network-policy.sh --slot N [--vm 1|2]\n' >&2
    return 2
  }
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --slot)
        [ "$#" -ge 2 ] && [ -z "$slot" ] || { usage; return 2; }
        slot="$2"
        shift 2
        ;;
      --vm)
        [ "$#" -ge 2 ] && [ "$vm_set" = 0 ] || { usage; return 2; }
        target_vm="$2"
        vm_set=1
        shift 2
        ;;
      *) usage; return 2 ;;
    esac
  done
  [ -n "$slot" ] && { [ "$target_vm" = 1 ] || [ "$target_vm" = 2 ]; } \
    || { usage; return 2; }
  target_alias="e2e-vm-$target_vm"
  # shellcheck source=dev/agent-e2e.sh
  . "$ROOT/dev/agent-e2e.sh"
  VM_COUNT_REQUESTED="$target_vm"
  set_requested_slot "$slot" --slot
  # Consumed dynamically by the sourced lease client.
  # shellcheck disable=SC2034
  LEASE_PURPOSE='yard-network-policy'
  enter_lane_run_temp "${lane_args[@]}"
  LOCAL_TEMP="$(mktemp -d "${TMPDIR:-/tmp}/subyard-agent-e2e.XXXXXX")"

  controller_cleanup() {
    # Capture the exit status before any other statement resets it.
    rc=$?
    existing_directory=''
    clean_succeeded=0
    old_directory_cleaned=0
    trap - EXIT INT TERM
    set +e
    if [ "$prepared" = 1 ] && [ -n "${bundle:-}" ] && [ -n "${bundle_hash:-}" ]; then
      existing_directory="${GUEST_DIRS[$target_vm]:-}"
      if [ -n "$existing_directory" ]; then
        case "$existing_directory" in
          /var/tmp/subyard-worktree.*)
            if guest "$target_vm" test -f \
              "$existing_directory/src/dev/e2e/yard-network-policy.sh" \
              >/dev/null 2>&1 \
              && guest "$target_vm" /usr/sbin/runuser -u dev -- \
                env HOME=/home/dev USER=dev LOGNAME=dev \
                SUBYARD_E2E_VM="$target_vm" SUBYARD_E2E_NETWORK_TOKEN="$token" \
                bash "$existing_directory/src/dev/e2e/yard-network-policy.sh" clean \
                >/dev/null 2>&1; then
              clean_succeeded=1
            fi
            ;;
          *) cleanup_failed=1 ;;
        esac
        if cleanup_guest "$target_vm" >/dev/null 2>&1; then
          old_directory_cleaned=1
        else
          cleanup_failed=1
        fi
      fi
      if [ "$clean_succeeded" != 1 ] \
        && { [ -z "$existing_directory" ] || [ "$old_directory_cleaned" = 1 ]; }; then
        run_guest "$target_vm" "$bundle" "$bundle_hash" env \
          SUBYARD_E2E_NETWORK_TOKEN="$token" \
          bash dev/e2e/yard-network-policy.sh clean >/dev/null 2>&1 \
          && clean_succeeded=1 \
          || cleanup_failed=1
        cleanup_guest "$target_vm" >/dev/null 2>&1 || cleanup_failed=1
      fi
      [ "$clean_succeeded" = 1 ] || cleanup_failed=1
    fi
    if [ -n "${LEASE_KEEPER_PID:-}" ]; then
      kill "$LEASE_KEEPER_PID" >/dev/null 2>&1 || true
      wait "$LEASE_KEEPER_PID" >/dev/null 2>&1 || true
      LEASE_KEEPER_PID=''
    fi
    for cleanup_vm in "${!GUEST_DIRS[@]}"; do
      cleanup_guest "$cleanup_vm" >/dev/null 2>&1 || cleanup_failed=1
    done
    release_lease >/dev/null || cleanup_failed=1
    if [ -n "${LOCAL_TEMP:-}" ]; then
      case "$LOCAL_TEMP" in
        /tmp/subyard-agent-e2e.*|"${TMPDIR:-/tmp}"/subyard-agent-e2e.*)
          find "$LOCAL_TEMP" -depth -delete >/dev/null 2>&1 || cleanup_failed=1
          ;;
      esac
    fi
    release_run_temp || cleanup_failed=1
    [ "$cleanup_failed" = 0 ] || rc=3
    exit "$rc"
  }
  trap controller_cleanup EXIT INT TERM

  acquire_lease
  start_lease_keeper
  bundle="$LOCAL_TEMP/worktree.tar.gz"
  info 'packing current public worktree'
  build_bundle "$ROOT" "$bundle"
  bundle_hash="$(sha256sum "$bundle" | awk '{print $1}')"
  ok "worktree bundle ready (sha256=$bundle_hash)"
  run_guest "$target_vm" "$bundle" "$bundle_hash" env \
    bash dev/e2e/yard-network-policy.sh recover
  cleanup_guest "$target_vm"
  token="f${LEASE_GENERATION}"
  [[ "$token" =~ ^[a-f0-9]+$ ]] || die 'lease token is invalid'
  run_guest "$target_vm" "$bundle" "$bundle_hash" env \
    SUBYARD_E2E_NETWORK_TOKEN="$token" \
    bash dev/e2e/yard-network-policy.sh clean
  cleanup_guest "$target_vm"
  prepared=1
  run_guest "$target_vm" "$bundle" "$bundle_hash" env \
    SUBYARD_E2E_NETWORK_TOKEN="$token" \
    bash dev/e2e/yard-network-policy.sh prepare
  cleanup_guest "$target_vm"

  before_boot="$(ssh -F "$CLIENT_CONFIG" -T "$target_alias" -- \
    cat /proc/sys/kernel/random/boot_id)" \
    || die "cannot read VM$target_vm boot ID before reboot"
  set +e
  timeout --foreground 20 ssh -F "$CLIENT_CONFIG" -T \
    -o ConnectTimeout=3 -o ConnectionAttempts=1 \
    -o ServerAliveInterval=2 -o ServerAliveCountMax=2 \
    "$target_alias" -- sudo -n systemctl reboot </dev/null >/dev/null 2>&1
  set -e
  for _ in $(seq 1 60); do
    if ! timeout --foreground 5 ssh -F "$CLIENT_CONFIG" -T \
      -o ConnectTimeout=2 -o ConnectionAttempts=1 "$target_alias" -- true \
      </dev/null >/dev/null 2>&1; then
      down=1
      break
    fi
    sleep 1
  done
  [ "$down" = 1 ] || die "VM$target_vm did not go down for reboot"
  for _ in $(seq 1 180); do
    after_boot="$(timeout --foreground 6 ssh -F "$CLIENT_CONFIG" -T \
      -o ConnectTimeout=3 -o ConnectionAttempts=1 "$target_alias" -- \
      cat /proc/sys/kernel/random/boot_id 2>/dev/null)" || after_boot=''
    if [ -n "$after_boot" ] && [ "$after_boot" != "$before_boot" ]; then
      up=1
      break
    fi
    sleep 1
  done
  [ "$up" = 1 ] || die "VM$target_vm did not return with a new boot ID"
  for _ in $(seq 1 180); do
    system_rc=0
    system_state="$(timeout --foreground 8 ssh -F "$CLIENT_CONFIG" -T \
      -o ConnectTimeout=3 -o ConnectionAttempts=1 "$target_alias" -- \
      systemctl is-system-running 2>/dev/null)" || system_rc=$?
    case "$system_state:$system_rc" in
      running:0|degraded:1) ready=1; break ;;
      initializing:1|starting:1|*:255|*:124) ;;
      *) die "VM$target_vm returned in unexpected system state: ${system_state:-unknown}" ;;
    esac
    sleep 1
  done
  [ "$ready" = 1 ] || die "VM$target_vm did not reach a stable system state after reboot"
  for _ in $(seq 1 150); do
    power_snapshot="$(timeout --foreground 8 ssh -F "$CLIENT_CONFIG" -T \
      -o ConnectTimeout=3 -o ConnectionAttempts=1 "$target_alias" -- \
      systemctl show subyard-power-reconcile.service \
      -p LoadState -p ActiveState -p SubState -p Result -p ExecMainStatus \
      -p ExecMainStartTimestampMonotonic 2>/dev/null)" || power_snapshot=''
    power_started="$(sed -n 's/^ExecMainStartTimestampMonotonic=//p' \
      <<<"$power_snapshot")"
    if [[ "$power_started" =~ ^[1-9][0-9]*$ ]] \
      && grep -Fxq 'ActiveState=inactive' <<<"$power_snapshot" \
      && grep -Fxq 'SubState=dead' <<<"$power_snapshot" \
      && grep -Fxq 'Result=success' <<<"$power_snapshot" \
      && grep -Fxq 'ExecMainStatus=0' <<<"$power_snapshot"; then
      power_ready=1
      break
    fi
    if grep -Fxq 'ActiveState=failed' <<<"$power_snapshot"; then
      report_power_failure
      die "VM$target_vm boot power reconciler reached a terminal failure"
    fi
    grep -Eq '^LoadState=(not-found|error|bad-setting|masked)$' <<<"$power_snapshot" \
      && die "VM$target_vm boot power reconciler is unavailable"
    sleep 1
  done
  [ "$power_ready" = 1 ] \
    || die "VM$target_vm boot power reconciler did not complete after reboot"

  run_guest "$target_vm" "$bundle" "$bundle_hash" env \
    SUBYARD_E2E_NETWORK_TOKEN="$token" \
    SUBYARD_E2E_NETWORK_PREBOOT_ID="$before_boot" \
    bash dev/e2e/yard-network-policy.sh resume
  cleanup_guest "$target_vm"
  prepared=0
  ok "network isolation survived a broker-controlled VM$target_vm reboot"
  exit 0
}

case "${SUBYARD_E2E_VM:-}" in
  1|2) ;;
  *) controller_main "$@"; exit ;;
esac

STATE=''
MARKER=''
ESTABLISHED_PID=''
YARDS=()
# The new name of linked B while the rename scenario holds it; cleanup renames it back.
RENAMED_B=''
MODE="${1:-}"
PRESERVE_SUCCESS=0
WORK_COMPLETE=0
YARD_BIN=''
baseline_bindings=''

die() { printf 'yard-network-policy-e2e: %s\n' "$*" >&2; exit 2; }
info() { printf '  [ .. ] %s\n' "$*"; }
ok() { printf '  [ ok ] %s\n' "$*"; }

[ "$MODE" = prepare ] || [ "$MODE" = resume ] || [ "$MODE" = clean ] \
  || [ "$MODE" = recover ] \
  || die 'guest mode must be prepare, resume, clean, or recover'
for command in curl incus jq sha256sum sg ss sudo timeout; do
  command -v "$command" >/dev/null 2>&1 || die "$command is required"
done
sudo -n true || die 'passwordless sudo is required on the disposable VM'

incus() {
  if [ -S /var/lib/incus/unix.socket ] && [ ! -w /var/lib/incus/unix.socket ]; then
    sudo -n /usr/bin/incus "$@"
  else
    /usr/bin/incus "$@"
  fi
}

yard() { "$YARD_BIN" -Y "$1" "${@:2}"; }
network() { yard "${YARDS[0]}" network "$@"; }
project() { printf 'subyard-%s\n' "$1"; }
instance() { printf 'yard-%s\n' "$1"; }
guest() {
  local name="$1"
  shift
  incus exec "$(instance "$name")" --project "$(project "$name")" -- "$@"
}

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
      setup_test_context "$STATE/platform-bootstrap"
      export SUBYARD_USER
      SUBYARD_USER="$(id -un)"
      export SUBYARD_OPERATOR_HOME="$HOME"
      export SUBYARD_CONFIG_DIR="$ROOT/config"
      export SUBYARD_CONFIG_HOME="$STATE/platform-bootstrap-config"
      export SUBYARD_HOME="$platform_root"
      export STORAGE_PATH="$platform_root/incus/incus/storage"
      export HOST_BASE="$STATE/platform-host-data"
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

# Each check is A && B || reject; reject always returns.
# shellcheck disable=SC2015
validate_fixture_state() {
  local name config_path config_dir entry expected=0 key value
  # Each rejection names its check, so a refused resume or cleanup is diagnosable.
  reject() { printf 'yard-network-policy-e2e: fixture state check failed: %s\n' "$1" >&2; return 1; }
  [ -d "$STATE" ] && [ ! -L "$STATE" ] \
    && [ "$(stat -c '%u:%a' "$STATE")" = "$(id -u):700" ] \
    || { reject "state directory $STATE"; return 1; }
  [ -f "$STATE/.marker" ] && [ ! -L "$STATE/.marker" ] \
    && [ "$(stat -c '%u:%a' "$STATE/.marker")" = "$(id -u):600" ] \
    && [ "$(<"$STATE/.marker")" = "$MARKER" ] \
    || { reject 'marker file'; return 1; }
  [ ! -e "$STATE/.armed" ] \
    || { [ -f "$STATE/.armed" ] && [ ! -L "$STATE/.armed" ] \
      && [ "$(stat -c '%u:%a' "$STATE/.armed")" = "$(id -u):600" ] \
      && [ "$(<"$STATE/.armed")" = "$MARKER" ]; } \
    || { reject 'armed file'; return 1; }
  [ ! -e "$STATE/bindings.json" ] \
    || { [ -f "$STATE/bindings.json" ] && [ ! -L "$STATE/bindings.json" ] \
      && [ "$(stat -c '%u:%a' "$STATE/bindings.json")" = "$(id -u):600" ] \
      && jq -e '
        type == "array" and length > 0 and
        all(.[]; type == "string" and test("^[a-z0-9][a-z0-9_-]*$")) and
        . == (sort | unique)
      ' "$STATE/bindings.json" >/dev/null; } \
    || { reject 'bindings.json'; return 1; }
  [ ! -e "$STATE/config/yards" ] \
    || { [ -d "$STATE/config/yards" ] && [ ! -L "$STATE/config/yards" ]; } \
    || { reject 'yards directory'; return 1; }
  if [ -d "$STATE/config/yards" ]; then
    while IFS= read -r entry; do
      expected=0
      for name in "${YARDS[@]}"; do
        [ "$entry" = "$name" ] && expected=1
      done
      [ "$expected" = 1 ] || { reject "unexpected yard registration $entry"; return 1; }
    done < <(find "$STATE/config/yards" -mindepth 1 -maxdepth 1 -printf '%f\n')
  fi
  for name in "${YARDS[@]}"; do
    config_dir="$STATE/config/yards/$name"
    config_path="$STATE/config/yards/$name/config.env"
    [ ! -e "$config_path" ] && continue
    [ -d "$config_dir" ] && [ ! -L "$config_dir" ] \
      && [ "$(stat -c '%u:%a' "$config_dir")" = "$(id -u):700" ] \
      || { reject "registration directory of $name"; return 1; }
    [ -f "$config_path" ] && [ ! -L "$config_path" ] \
      && [ "$(stat -c '%u:%a' "$config_path")" = "$(id -u):600" ] \
      && grep -Fqx "# $MARKER" "$config_path" \
      || { reject "config.env of $name"; return 1; }
    ! grep -Eq '^(YARD_NAME|INCUS_BRIDGE)=' "$config_path" \
      || { reject "config.env of $name sets YARD_NAME or INCUS_BRIDGE"; return 1; }
    # A rename pins the native names it keeps; they must stay this yard's own.
    while IFS='=' read -r key value; do
      value="${value#\'}"
      value="${value%\'}"
      case "$key" in
        INCUS_PROJECT) [ "$value" = "$(project "$name")" ] ;;
        YARD_INSTANCE_NAME) [ "$value" = "$(instance "$name")" ] ;;
      esac || { reject "config.env of $name pins $key=$value"; return 1; }
    done < <(grep -E '^(INCUS_PROJECT|YARD_INSTANCE_NAME)=' "$config_path")
  done
}

host_policy_empty() {
  local policy
  policy="$(incus project get default user.subyard.network_policy 2>/dev/null)" || return 1
  [ -z "$policy" ] || jq -e '
    .isolation == false and .appliedIsolation == false and
    ((.links // []) | length == 0) and ((.bindings // []) | length == 0) and
    ((.pendingStart // []) | length == 0) and ((.removing // []) | length == 0)
  ' <<<"$policy" >/dev/null
}

# The lane runs nftables.service with a ruleset that drops only the egress
# table, as a flush of the whole ruleset would, and keeps Incus's rules.
NFT_LANE_DROPIN=/run/systemd/system/nftables.service.d/zz-yard-network-policy.conf
NFT_WAS_ACTIVE=0
nft_service_restore() {
  [ -e "$NFT_LANE_DROPIN" ] || return 0
  # Stopping runs the drop-in's stop hook; an active service keeps its ruleset.
  [ "$NFT_WAS_ACTIVE" = 1 ] || sudo -n systemctl stop nftables.service || return
  sudo -n rm -f -- /run/systemd/system/nftables.service.d/zz-yard-network-policy.conf || return
  sudo -n systemctl daemon-reload
}

cleanup() {
  local rc=$? name project_name instance_name project_marker instance_marker
  local inventory mutation_armed=0 has_instance=0 cleanup_failed=0
  local project_marker_ok=0 instance_marker_ok=0 config_owned=0 key value
  trap - EXIT INT TERM
  if [ "$rc" = 0 ] && [ "$PRESERVE_SUCCESS" = 1 ] && [ "$WORK_COMPLETE" = 1 ]; then
    exit 0
  fi
  set +e
  if [ -n "$ESTABLISHED_PID" ] && kill -0 "$ESTABLISHED_PID" 2>/dev/null; then
    kill "$ESTABLISHED_PID" 2>/dev/null
    wait "$ESTABLISHED_PID" 2>/dev/null
  fi
  egress_fixture_down
  plain_down
  if [ -f "$STATE/.armed" ] && [ "$(<"$STATE/.armed")" = "$MARKER" ]; then
    mutation_armed=1
  fi
  if [ "$mutation_armed" = 1 ] && [ -n "$RENAMED_B" ] && [ -d "$STATE/config/yards/$RENAMED_B" ] \
    && [ ! -e "$STATE/config/yards/${YARDS[1]}" ]; then
    # A failure while B is renamed leaves its registration under the new name.
    yard "$RENAMED_B" rename "${YARDS[1]}" --yes >/dev/null 2>&1 || cleanup_failed=1
  fi
  if ! validate_fixture_state; then
    printf 'yard-network-policy-e2e: refusing invalid persistent fixture state\n' >&2
    cleanup_failed=1
    mutation_armed=0
  fi
  bridge_ipv6_restore >/dev/null 2>&1 || cleanup_failed=1
  nft_service_restore >/dev/null 2>&1 || cleanup_failed=1
  # A failure while A selects the synthetic service profile deselects it.
  if [ "$mutation_armed" = 1 ] && [ "${#YARDS[@]}" -gt 0 ] \
    && [ -f "$STATE/config/yards/${YARDS[0]}/config.env" ]; then
    sed -i 's/^ENVIRONMENT_PROFILES=egress-fixture$/ENVIRONMENT_PROFILES=/' \
      "$STATE/config/yards/${YARDS[0]}/config.env" || cleanup_failed=1
  fi
  if [ "$mutation_armed" = 1 ] && [ "${#YARDS[@]}" -gt 0 ] \
    && [ -x "$YARD_BIN" ]; then
    network isolation off --yes >/dev/null 2>&1 || cleanup_failed=1
    network reconcile --yes >/dev/null 2>&1 || cleanup_failed=1
  fi
  for name in "${YARDS[@]}"; do
    [ "$mutation_armed" = 1 ] || break
    project_name="$(project "$name")"
    instance_name="$(instance "$name")"
    if incus project show "$project_name" >/dev/null 2>&1; then
      project_marker=''
      project_marker_ok=0
      if project_marker="$(incus project get "$project_name" user.subyard.e2e 2>/dev/null)"; then
        project_marker_ok=1
      fi
      inventory="$(incus list --project "$project_name" --format json 2>/dev/null)" \
        || inventory=''
      if [ "$project_marker_ok" != 1 ] || [ -z "$inventory" ] \
        || ! jq -e --arg expected "$instance_name" \
          'all(.[]; .name == $expected) and (length <= 1)' \
          <<<"$inventory" >/dev/null; then
        printf 'yard-network-policy-e2e: refusing project with foreign instances %s\n' \
          "$project_name" >&2
        cleanup_failed=1
        continue
      fi
      instance_marker=''
      instance_marker_ok=1
      has_instance=0
      if jq -e 'length == 1' <<<"$inventory" >/dev/null; then
        has_instance=1
        if ! instance_marker="$(incus config get "$instance_name" user.subyard.e2e \
          --project "$project_name" 2>/dev/null)"; then
          instance_marker_ok=0
        fi
      fi
      config_owned=0
      if [ -f "$STATE/config/yards/$name/config.env" ] \
        && grep -Fqx "# $MARKER" "$STATE/config/yards/$name/config.env"; then
        config_owned=1
      fi
      if [ "$instance_marker_ok" = 1 ] \
        && [ "$project_marker" = "$MARKER" ] \
        && { [ "$has_instance" = 0 ] \
          || [ "$instance_marker" = "$MARKER" ]; }; then
        yard "$name" teardown --yes >/dev/null 2>&1 || cleanup_failed=1
      elif [ "$instance_marker_ok" = 1 ] && [ "$config_owned" = 1 ] \
        && { [ -z "$project_marker" ] || [ "$project_marker" = "$MARKER" ]; } \
        && { [ "$has_instance" = 0 ] || [ -z "$instance_marker" ] \
          || [ "$instance_marker" = "$MARKER" ]; }; then
        # A failed init can create the unique project before the test adds its second marker.
        yard "$name" teardown --yes >/dev/null 2>&1 || cleanup_failed=1
      else
        printf 'yard-network-policy-e2e: refusing ambiguous project %s\n' \
          "$project_name" >&2
        cleanup_failed=1
      fi
    fi
    if incus project show "$project_name" >/dev/null 2>&1; then
      printf 'yard-network-policy-e2e: marked teardown left project %s\n' \
        "$project_name" >&2
      cleanup_failed=1
    fi
  done
  if [ "$mutation_armed" = 0 ]; then
    for name in "${YARDS[@]}"; do
      if incus project show "$(project "$name")" >/dev/null 2>&1; then
        printf 'yard-network-policy-e2e: unarmed fixture name already exists: %s\n' \
          "$(project "$name")" >&2
        cleanup_failed=1
      fi
    done
  fi
  host_policy_empty || cleanup_failed=1
  # Restore the new-host baseline this lane found, so a rerun on a retained
  # VM starts from it again: the saved policy is the lane's own.
  if [ "$mutation_armed" = 1 ] && [ "$cleanup_failed" = 0 ] && [ -f "$STATE/.new-host" ]; then
    for key in network_policy network_pairs network_services; do
      value="$(incus project get default "user.subyard.$key" 2>/dev/null)" || { cleanup_failed=1; continue; }
      [ -z "$value" ] || incus project unset default "user.subyard.$key" >/dev/null 2>&1 || cleanup_failed=1
    done
  fi
  incus network acl list --project default --format json 2>/dev/null | jq -e '
    [.[] | select(.config["user.subyard.managed"] == "true")] | length == 0
  ' >/dev/null 2>&1 || cleanup_failed=1
  if [ -n "$STATE" ] && [[ "$STATE" = /var/tmp/subyard-yard-network-policy.* ]] \
    && [ -f "$STATE/.marker" ] && [ "$(<"$STATE/.marker")" = "$MARKER" ]; then
    if [ "$cleanup_failed" = 0 ]; then
      sudo -n find "$STATE" -depth -delete || cleanup_failed=1
    fi
  fi
  [ "$cleanup_failed" = 0 ] || rc=3
  exit "$rc"
}

if [ "$MODE" = recover ]; then
  recovery_failed=0
  shopt -s nullglob
  for recovery_state in /var/tmp/subyard-yard-network-policy.*; do
    recovery_token="${recovery_state##*.}"
    if [[ ! "$recovery_token" =~ ^[a-z0-9]+$ ]]; then
      printf 'yard-network-policy-e2e: refusing invalid recovery path %s\n' \
        "$recovery_state" >&2
      recovery_failed=1
      continue
    fi
    env SUBYARD_E2E_VM="$SUBYARD_E2E_VM" \
      SUBYARD_E2E_NETWORK_TOKEN="$recovery_token" \
      bash "$ROOT/dev/e2e/yard-network-policy.sh" clean \
      || recovery_failed=1
  done
  [ "$recovery_failed" = 0 ] \
    || die 'one or more prior network fixtures require operator inspection'
  exit 0
fi

trap cleanup EXIT INT TERM

token="${SUBYARD_E2E_NETWORK_TOKEN:-}"
[[ "$token" =~ ^[a-z0-9]+$ ]] || die 'guest network token is invalid'
STATE="/var/tmp/subyard-yard-network-policy.$token"
MARKER="subyard-yard-network-policy-e2e-v1-$token"
YARDS=("net-a-$token" "net-b-$token" "net-c-$token")
# The frozen candidate is installed through the supported bootstrap into the
# marker-owned state, so it carries its migration ledger and host services.
YARD_BIN="$STATE/bin/yard"
export YARD_RUNTIME_ROOT="$STATE/runtime"
case "$MODE" in
  prepare)
    [ ! -e "$STATE" ] || die "marker-owned state already exists: $STATE"
    install -d -m 0700 "$STATE"
    printf '%s\n' "$MARKER" > "$STATE/.marker"
    chmod 0600 "$STATE/.marker"
    PRESERVE_SUCCESS=1
    ;;
  resume)
    validate_fixture_state \
      || die 'persistent network fixture state is absent or invalid'
    ;;
  clean)
    if [ ! -e "$STATE" ]; then
      trap - EXIT INT TERM
      exit 0
    fi
    validate_fixture_state \
      || die 'persistent network fixture state is absent or invalid'
    ;;
esac

ensure_incus_platform
if ! id -nG | tr ' ' '\n' | grep -Fx >/dev/null incus-admin \
  && id -nG "$(id -un)" | tr ' ' '\n' | grep -Fx >/dev/null incus-admin; then
  command=''
  if [ "$MODE" = prepare ]; then
    sudo -n find "$STATE" -depth -delete
  fi
  trap - EXIT INT TERM
  printf -v command 'exec env SUBYARD_E2E_VM=%q SUBYARD_E2E_NETWORK_TOKEN=%q bash %q %q' \
    "$SUBYARD_E2E_VM" "$token" "$ROOT/dev/e2e/yard-network-policy.sh" "$MODE"
  exec sg incus-admin -c "$command"
fi

export SUBYARD_OPERATOR_HOME="$HOME"
export SUBYARD_CONFIG_HOME="$STATE/config"
export SUBYARD_HOME="$STATE/data"
export STORAGE_PATH="$HOME/.cache/subyard-e2e-platform/incus/incus/storage"
export SUBYARD_NO_AUDIT=1
export SUBYARD_KEYS_SYSTEMD_SKIP_ENABLE=1
export MIN_DISK_GIB=1

if [ "$MODE" = clean ]; then
  exit 0
fi

wait_guest() {
  local name="$1"
  for _ in $(seq 1 120); do
    if guest "$name" true >/dev/null 2>&1 \
      && guest "$name" ip -4 address show dev eth0 scope global \
        | grep 'inet ' >/dev/null; then
      return 0
    fi
    sleep 1
  done
  incus info "$(instance "$name")" --project "$(project "$name")" --show-log >&2 || true
  die "yard $name did not become network-ready"
}
status_json() { network status --json; }
status_diagnostic() {
  jq -c '{
    isolation,
    appliedIsolation,
    converged,
    revision,
    appliedRevision,
    pendingStart: (.pendingStart // []),
    removing: (.removing // []),
    bindings: ([(.bindings // [])[].yard.name] | sort),
    links,
    diagnostic: (.diagnostic // "")
  }' <<<"$1" >&2 || true
}
binding() {
  status_json | jq -er --arg name "$1" '.bindings[] | select(.yard.name == $name)'
}
address() { binding "$1" | jq -er '.ipv4'; }
mac() { binding "$1" | jq -er '.mac'; }
guest_address() {
  guest "$1" ip -4 -o address show dev eth0 scope global \
    | awk 'NR == 1 {sub(/\/.*/, "", $4); print $4}'
}
start_tcp_server() {
  local name="$1"
  guest "$name" sh -c \
    'if [ -f /tmp/subyard-network-http.pid ]; then kill "$(cat /tmp/subyard-network-http.pid)" 2>/dev/null || true; fi; nohup python3 -m http.server 18080 --bind 0.0.0.0 >/tmp/subyard-network-http.log 2>&1 </dev/null & echo $! >/tmp/subyard-network-http.pid'
  for _ in $(seq 1 30); do
    guest "$name" timeout 1 bash -c 'exec 3<>/dev/tcp/127.0.0.1/18080' \
      >/dev/null 2>&1 && return 0
    sleep 1
  done
  die "TCP fixture did not start in yard $name"
}
can_connect() {
  guest "$1" timeout 4 bash -c "exec 3<>/dev/tcp/$2/18080" >/dev/null 2>&1
}
assert_blocked() {
  if can_connect "$1" "$2"; then
    die "$1 unexpectedly reached $2"
  fi
}
# Host egress targets, each reachable from a yard without isolation: a host listener on
# every host address and a routed LAN-like namespace with private, CGNAT, metadata and
# unique-local IPv6 addresses, and connected LANs outside the special-use ranges
# (192.88.99.0/24 and 2001:db8:77::/64) that only the host's connected prefixes deny.
# Every negative egress check has this positive control.
EGRESS_NETNS=subyard-e2e-lan
EGRESS_TARGETS=(192.168.77.2 100.100.100.1 169.254.169.254 192.88.99.2)
EGRESS_TARGET_LIST=()
PLAIN_INSTANCE=''
PLAIN_IMAGE=''
EGRESS_UFW=0
# The bridge's original IPv6 settings as "address|nat" while the lane gives it IPv6.
IPV6_RESTORE=''
IPV6_TARGET_LIST=()
PLAIN_EXPORT=''
egress_fixture_up() {
  egress_fixture_down
  sudo -n ip netns add "$EGRESS_NETNS"
  sudo -n ip link add sye2e-host type veth peer name sye2e-lan
  sudo -n ip link set sye2e-lan netns "$EGRESS_NETNS"
  sudo -n ip address add 192.168.77.1/24 dev sye2e-host
  sudo -n ip address add 192.88.99.1/24 dev sye2e-host
  sudo -n ip -6 address add fd00:77::1/64 dev sye2e-host nodad
  sudo -n ip -6 address add 2001:db8:77::1/64 dev sye2e-host nodad
  sudo -n ip link set sye2e-host up
  sudo -n ip netns exec "$EGRESS_NETNS" sh -ec '
    ip link set lo up
    ip address add 192.168.77.2/24 dev sye2e-lan
    ip address add 192.88.99.2/24 dev sye2e-lan
    ip address add 100.100.100.1/32 dev sye2e-lan
    ip address add 169.254.169.254/32 dev sye2e-lan
    ip -6 address add fd00:77::2/64 dev sye2e-lan nodad
    ip -6 address add 2001:db8:77::2/64 dev sye2e-lan nodad
    ip link set sye2e-lan up
    ip route add default via 192.168.77.1
    ip -6 route add default via fd00:77::1'
  sudo -n ip route add 100.100.100.1/32 via 192.168.77.2
  sudo -n ip route add 169.254.169.254/32 via 192.168.77.2
  sudo -n ip netns exec "$EGRESS_NETNS" sh -c \
    'nohup python3 -m http.server 18090 --bind :: >/dev/null 2>&1 </dev/null &'
  sudo -n sh -c 'nohup python3 -m http.server 18090 --bind :: >/dev/null 2>&1 </dev/null &
    echo $! > /run/subyard-e2e-egress-host.pid'
  for _ in $(seq 1 30); do
    timeout 1 bash -c 'exec 3<>/dev/tcp/127.0.0.1/18090' >/dev/null 2>&1 \
      && sudo -n ip netns exec "$EGRESS_NETNS" timeout 1 bash -c \
        'exec 3<>/dev/tcp/192.168.77.2/18090' >/dev/null 2>&1 && { egress_fixture_ufw; return 0; }
    sleep 1
  done
  die 'host egress fixture listeners did not start'
}
egress_fixture_ufw() {
  if sudo -n ufw status 2>/dev/null | grep -Fx 'Status: active' >/dev/null; then
    sudo -n ufw allow in on incusbr0 to any port 18090 proto tcp >/dev/null \
      || die 'could not open the egress fixture port in ufw'
    EGRESS_UFW=1
  fi
}
egress_fixture_down() {
  local pid
  [ "$EGRESS_UFW" != 1 ] \
    || sudo -n ufw delete allow in on incusbr0 to any port 18090 proto tcp >/dev/null 2>&1 || true
  EGRESS_UFW=0
  pid="$(sudo -n cat /run/subyard-e2e-egress-host.pid 2>/dev/null || true)"
  [ -z "$pid" ] || sudo -n kill "$pid" 2>/dev/null || true
  sudo -n rm -f /run/subyard-e2e-egress-host.pid
  sudo -n ip netns pids "$EGRESS_NETNS" 2>/dev/null | xargs -r sudo -n kill 2>/dev/null || true
  sudo -n ip netns del "$EGRESS_NETNS" 2>/dev/null || true
  sudo -n ip link del sye2e-host 2>/dev/null || true
  sudo -n ip route del 100.100.100.1/32 2>/dev/null || true
  sudo -n ip route del 169.254.169.254/32 2>/dev/null || true
}
# Each target is an address, an IPv4 address:port or [IPv6 address]:port; a bare
# address means port 18090. Prints the address, link-local scoped to eth0, and port.
target_endpoint() {
  local address="${1%:*}" port="${1##*:}"
  case "$1" in
    \[*\]:*) address="${address#[}" address="${address%]}" ;;
    *.*:*) ;;
    *) address="$1" port=18090 ;;
  esac
  case "$address" in fe80:*) address="$address%eth0" ;; esac
  printf '%s %s\n' "$address" "$port"
}
can_reach_egress() {
  local address port
  read -r address port <<<"$(target_endpoint "$2")"
  guest "$1" timeout 6 python3 -c \
    "import socket;socket.create_connection(('$address',$port),4)" >/dev/null 2>&1
}
# Sets the host targets every egress check covers: the gateway (DNS-free port and
# SSH), the host's uplink address and the routed LAN-like addresses. It runs in the
# main shell, so a missing address stops the lane. The IPv6 segment has its own targets.
egress_targets() {
  local uplink
  gateway="$(incus network get incusbr0 ipv4.address --project default)"
  gateway="${gateway%/*}"
  uplink="$(ip -4 route get 1.1.1.1 | awk '{for (i = 1; i < NF; i++) if ($i == "src") print $(i + 1)}')"
  [ -n "$gateway" ] && [ -n "$uplink" ] || die 'bridge gateway or host uplink address is missing'
  EGRESS_TARGET_LIST=("$gateway" "$gateway:22" "$uplink" "${EGRESS_TARGETS[@]}")
}
# Prints each egress target the yard reaches.
reached_egress_targets() {
  local target
  for target in "${EGRESS_TARGET_LIST[@]}"; do
    can_reach_egress "$1" "$target" && printf '%s\n' "$target"
  done
  return 0
}
# A plain Incus container on the bridge, with no Subyard metadata or ACL.
plain_up() {
  # It uses the first yard's image and root pool, so it needs no image pull
  # or pool name; a local image copy into the default project is removed after.
  local yard_json yard_project image files
  PLAIN_INSTANCE="sye2e-plain-$token"
  yard_project="$(project "${YARDS[0]}")"
  yard_json="$(incus query "/1.0/instances/$(instance "${YARDS[0]}")?project=$yard_project")" \
    || die 'could not read the first yard instance'
  image="$(jq -er '.config["volatile.base_image"]' <<<"$yard_json")" || die 'first yard has no base image'
  if ! incus image info "$image" --project default >/dev/null 2>&1; then
    PLAIN_EXPORT="$(mktemp -d "${TMPDIR:-/tmp}/subyard-e2e-plain.XXXXXX")"
    incus image export "$image" "$PLAIN_EXPORT/image" --project "$yard_project" >/dev/null \
      || die 'could not export the yard image'
    # A split image is metadata then rootfs; a unified one is a single tarball.
    files=("$PLAIN_EXPORT"/meta-* "$PLAIN_EXPORT"/image*)
    [ -e "${files[0]}" ] || files=("$PLAIN_EXPORT"/image*)
    incus image import "${files[@]}" --project default >/dev/null \
      || die 'could not import the yard image into the default project'
    PLAIN_IMAGE="$image"
  fi
  incus launch "$image" "$PLAIN_INSTANCE" --project default --network incusbr0 \
    --storage "$(jq -er '.expanded_devices.root.pool' <<<"$yard_json")" >/dev/null \
    || die 'could not launch the plain container on the bridge'
  for _ in $(seq 1 120); do
    plain ip -4 address show dev eth0 scope global 2>/dev/null | grep 'inet ' >/dev/null && return 0
    sleep 1
  done
  die 'plain container did not become network-ready'
}
# Gives the bridge IPv6 with NAT, or restores its original IPv6 settings.
bridge_ipv6_enable() {
  IPV6_RESTORE="$(incus network get incusbr0 ipv6.address --project default)|$(incus network get incusbr0 ipv6.nat --project default)"
  incus network set incusbr0 ipv6.address=fd42:77:77::1/64 ipv6.nat=true --project default
}
bridge_ipv6_restore() {
  local key value
  [ -n "$IPV6_RESTORE" ] || return 0
  for key in ipv6.address ipv6.nat; do
    if [ "$key" = ipv6.address ]; then value="${IPV6_RESTORE%|*}"; else value="${IPV6_RESTORE#*|}"; fi
    if [ -n "$value" ]; then
      incus network set incusbr0 "$key=$value" --project default || return 1
    else
      incus network unset incusbr0 "$key" --project default || return 1
    fi
  done
  IPV6_RESTORE=''
}
ipv6_diagnostics() {
  {
    printf 'IPv6 diagnostics:\n'
    ip -6 address show dev incusbr0
    sysctl net.ipv6.conf.all.disable_ipv6 net.ipv6.conf.incusbr0.disable_ipv6 net.ipv6.conf.all.forwarding
    incus network show incusbr0 --project default
    pgrep -a dnsmasq
    sudo -n nft list table inet subyard_egress
    plain ip -6 address show
    plain ip -6 route show
    plain sysctl net.ipv6.conf.eth0.accept_ra net.ipv6.conf.eth0.disable_ipv6 net.ipv6.conf.all.forwarding
    plain ls /etc/systemd/network /etc/network/interfaces.d
  } >&2 2>&1 || true
}
wait_plain_ipv6() {
  for _ in $(seq 1 90); do
    plain ip -6 -o address show dev eth0 scope global 2>/dev/null | grep -F ' fd42:77:77:' >/dev/null \
      && plain ip -6 route show default 2>/dev/null | grep -E '^default .*via ' >/dev/null && return 0
    sleep 2
  done
  ipv6_diagnostics
  die 'the plain container got no global IPv6 address and route from router advertisements'
}
# The IPv6 targets: routed unique-local and global LAN addresses (forward) and the
# host's bridge gateway and link-local addresses (input).
ipv6_targets() {
  local link_local
  link_local="$(ip -6 -o address show dev incusbr0 scope link | awk 'NR == 1 {sub(/\/.*/, "", $4); print $4}')"
  [ -n "$link_local" ] || die 'bridge link-local address is missing'
  IPV6_TARGET_LIST=(fd00:77::2 2001:db8:77::2 '[fd42:77:77::1]:18090' "$link_local")
}
plain_down() {
  [ -z "$PLAIN_INSTANCE" ] || incus delete --force "$PLAIN_INSTANCE" --project default >/dev/null 2>&1
  [ -z "$PLAIN_IMAGE" ] || incus image delete "$PLAIN_IMAGE" --project default >/dev/null 2>&1
  case "$PLAIN_EXPORT" in
    "${TMPDIR:-/tmp}"/subyard-e2e-plain.*) find "$PLAIN_EXPORT" -depth -delete >/dev/null 2>&1 ;;
  esac
  PLAIN_INSTANCE='' PLAIN_IMAGE='' PLAIN_EXPORT=''
}
plain() { incus exec "$PLAIN_INSTANCE" --project default -- "$@"; }
plain_reaches() {
  local address port
  read -r address port <<<"$(target_endpoint "$1")"
  plain timeout 4 bash -c "exec 3<>/dev/tcp/$address/$port" >/dev/null 2>&1
}
mark_yard() {
  incus project set "$(project "$1")" user.subyard.e2e="$MARKER"
  incus config set "$(instance "$1")" user.subyard.e2e="$MARKER" \
    --project "$(project "$1")"
}
next_port=$((36000 + ($$ % 9000)))
create_yard_config() {
  local name="$1"
  while ss -Hln "sport = :$next_port" 2>/dev/null | grep >/dev/null .; do
    next_port=$((next_port + 1))
  done
  install -d -m 0700 "$SUBYARD_CONFIG_HOME/yards/$name"
  cat > "$SUBYARD_CONFIG_HOME/yards/$name/config.env" <<EOF
# $MARKER
SSH_PORT=$next_port
CODING_TOOL_INTEGRATIONS=
ENVIRONMENT_PROFILES=
HOST_BASE=$STATE/host/$name
HOST_MOUNTS=
RESTRICTED_DISK_PATHS=$STATE/host/$name
FORWARD_SSH_AGENT=0
EOF
  chmod 0600 "$SUBYARD_CONFIG_HOME/yards/$name/config.env"
  next_port=$((next_port + 1))
}

# The next release keys the policy and ACL labels by stable yard ID. These
# helpers write its records with raw Incus in the shape of the frozen fixtures
# internal/yardnetwork/testdata/r3-policy-*.json. This release's own policy
# writes key every yard by ID, C included, once it has one.
yard_ids() {
  local name id ids='{}'
  for name in "${YARDS[@]}"; do
    id="$(jq -er '.id' "$SUBYARD_CONFIG_HOME/yards/$name/identity.json")" \
      || die "yard $name has no stable ID record"
    [ "$(incus config get "$(instance "$name")" user.subyard.yard_id \
      --project "$(project "$name")")" = "$id" ] \
      || die "yard $name instance marker differs from its ID record"
    ids="$(jq -c --arg name "$name" --arg id "$id" '. + {($name): $id}' <<<"$ids")"
  done
  printf '%s\n' "$ids"
}
acl_of() {
  printf 'subyard-yard-%s\n' \
    "$(printf '%s/%s' "$(project "$1")" "$(instance "$1")" | sha256sum | cut -c1-20)"
}
nic_acl() {
  incus profile device get default eth0 security.acls --project "$(project "$1")"
}
# Incus refuses an ACL write while a NIC references the ACL, so the next
# release detaches the stopped yard's NIC, labels the ACL and reattaches it.
# "interrupted" stops after the label, as a killed relabel does.
relabel_acl() {
  local acl
  acl="$(acl_of "$1")"
  [ "$(nic_acl "$1")" = "$acl" ] || die "yard $1 NIC does not reference its ACL"
  incus profile device unset default eth0 security.acls --project "$(project "$1")"
  incus network acl set "$acl" user.subyard.yard="$2" --project default
  [ "${3:-}" = interrupted ] \
    || incus profile device set default eth0 security.acls="$acl" --project "$(project "$1")"
}
assert_id_keyed() {
  local ids="$1" name
  incus project get default user.subyard.network_policy \
    | jq -e --argjson ids "$ids" --arg a "${YARDS[0]}" --arg b "${YARDS[1]}" '
      .schema == 2 and
      ([.bindings[].yard.name] | sort) == ([$ids[]] | sort) and
      .links == [[$ids[$a], $ids[$b]] | sort | {a: .[0], b: .[1]}]
    ' >/dev/null || die 'the schema-2 policy was not kept keyed by yard ID'
  for name in "${YARDS[@]:0:2}"; do
    [ "$(nic_acl "$name")" = "$(acl_of "$name")" ] \
      || die "yard $name runs without its ACL reference"
    [ "$(incus network acl get "$(acl_of "$name")" user.subyard.yard --project default)" \
      = "$(jq -r --arg name "$name" '.[$name]' <<<"$ids")" ] \
      || die "yard $name ACL label is no longer its yard ID"
  done
}

if [ "$MODE" = resume ]; then
  current_boot="$(cat /proc/sys/kernel/random/boot_id)"
  [ -n "${SUBYARD_E2E_NETWORK_PREBOOT_ID:-}" ] \
    && [ "$current_boot" != "$SUBYARD_E2E_NETWORK_PREBOOT_ID" ] \
    || die "resume did not observe a new VM$SUBYARD_E2E_VM boot ID"
  baseline_bindings="$(<"$STATE/bindings.json")"
  resume_status="$(status_json)"
  if ! jq -e --arg a "${YARDS[0]}" --arg b "${YARDS[1]}" \
    --argjson baseline "$baseline_bindings" '
    .isolation == true and .appliedIsolation == true and .converged == true and
    (.links == [{"a":$a,"b":$b}]) and
    ([.bindings[].yard.name] | sort) == $baseline and
    ((.pendingStart // []) | length == 0)
  ' <<<"$resume_status" >/dev/null; then
    status_diagnostic "$resume_status"
    die 'enabled network policy did not converge across reboot'
  fi
  assert_id_keyed "$(yard_ids)"
  for name in "${YARDS[@]}"; do wait_guest "$name"; done
  a_ip="$(address "${YARDS[0]}")"
  b_ip="$(address "${YARDS[1]}")"
  c_ip="$(address "${YARDS[2]}")"
  for name in "${YARDS[@]}"; do start_tcp_server "$name"; done
  can_connect "${YARDS[0]}" "$b_ip" || die 'reboot lost the persisted A-B link'
  assert_blocked "${YARDS[0]}" "$c_ip"
  assert_blocked "${YARDS[2]}" "$a_ip"
  sudo -n nft list table inet subyard_egress >/dev/null \
    || die 'the boot reconciler did not restore the host egress table'
  egress_targets
  egress_fixture_up
  # The fixture LANs are new host prefixes after the reboot: status reports them
  # until reconcile, but a start still proceeds.
  status_json | jq -e '.converged == false and (.diagnostic | test("host networks changed"))' >/dev/null \
    || die 'status did not report changed host networks'
  yard "${YARDS[2]}" stop --yes
  yard "${YARDS[2]}" start --yes || die 'changed host networks alone refused a start'
  wait_guest "${YARDS[2]}"
  network reconcile --yes
  status_json | jq -e '.converged == true' >/dev/null || die 'reconcile did not deny the new host prefixes'
  for name in "${YARDS[@]}"; do
    reached="$(reached_egress_targets "$name")"
    [ -z "$reached" ] || die "rebooted yard $name reached host or LAN targets: $(tr '\n' ' ' <<<"$reached")"
  done
  ok 'enabled isolation and saved links survived the host reboot'

  info 'tearing down C while isolation is enabled'
  yard "${YARDS[2]}" teardown --yes
  status_json | jq -e --arg c "${YARDS[2]}" '
    .isolation == true and .converged == true and
    ([.bindings[].yard.name] | index($c) | not) and
    ([.links[] | select(.a == $c or .b == $c)] | length == 0)
  ' >/dev/null || die 'isolated teardown left C in the applied policy'

  network isolation off --yes
  yard "${YARDS[0]}" teardown --yes
  yard "${YARDS[1]}" teardown --yes
  status_json | jq -e '
    .isolation == false and .converged == true and
    ((.links // []) | length == 0) and ((.bindings // []) | length == 0)
  ' >/dev/null || die 'final teardown left network bindings or links'
  WORK_COMPLETE=1
  printf 'ok: rebooted network policy and marker-owned teardown converged\n'
  exit 0
fi

for name in "${YARDS[@]:0:2}"; do create_yard_config "$name"; done

info 'installing the candidate and creating two normal local yards before isolation'
# shellcheck source=tests/helpers/release-candidate.sh
. "$ROOT/tests/helpers/release-candidate.sh"
installed="$(release_candidate_install "$ROOT" "$STATE")" || die 'candidate installation failed'
[ "$installed" = "$YARD_BIN" ] || die "candidate launcher is not $YARD_BIN"
status_json | jq -e '
  .isolation == false and .appliedIsolation == false and
  ((.links // []) | length == 0) and ((.bindings // []) | length == 0) and
  ((.pendingStart // []) | length == 0) and ((.removing // []) | length == 0)
' >/dev/null || die 'retained VM has a nonempty network policy'
incus network acl list --project default --format json | jq -e '
  [.[] | select(.config["user.subyard.managed"] == "true")] | length == 0
' >/dev/null || die 'retained VM has a foreign Subyard-managed network ACL'
for name in "${YARDS[@]}"; do
  ! incus project show "$(project "$name")" >/dev/null 2>&1 \
    || die "retained VM already has project $(project "$name")"
done
# A new host has no saved network policy and no Incus instance in any
# project: only there does the first yard init enable isolation, which this
# lane checks. It needs a fresh VM, owns the saved policy it then creates
# and removes it again on cleanup.
for key in network_policy network_pairs network_services; do
  value="$(incus project get default "user.subyard.$key")" || die "read user.subyard.$key"
  [ -z "$value" ] || die "the host has a saved user.subyard.$key; this lane needs a fresh VM"
done
instances="$(incus list --all-projects --format csv -c n)" || die 'list Incus instances'
[ -z "$instances" ] || die 'the host has Incus instances; this lane needs a fresh VM'
tables="$(sudo -n nft list tables inet)" || die 'list the host nft tables'
! grep -Fxq 'table inet subyard_egress' <<<"$tables" \
  || die 'the host has yard egress rules; this lane needs a fresh VM'
printf '1\n' > "$STATE/.new-host"
printf '%s\n' "$MARKER" > "$STATE/.armed"
chmod 0600 "$STATE/.armed"

for name in "${YARDS[@]:0:2}"; do
  yard "$name" init --yes
  if [ "$name" = "${YARDS[0]}" ]; then
    # The first yard init on this new host enabled isolation, as isolation
    # on does, binding the yard it created.
    status_json | jq -e --arg a "$name" '
      .isolation == true and .appliedIsolation == true and .converged == true and
      ([.bindings[].yard.name] == [$a])
    ' >/dev/null || die 'the first yard init on a new host did not enable isolation'
    sudo -n nft list table inet subyard_egress >/dev/null \
      || die 'the first yard init on a new host did not apply the host egress table'
    # This lane enables isolation explicitly later, so it opts out first.
    network isolation off --yes
    status_json | jq -e '.isolation == false and .converged == true and ((.bindings // []) | length == 0)' >/dev/null \
      || die 'isolation off after the first init did not disable isolation'
  fi
  yard "$name" start --yes
  mark_yard "$name"
done

for name in "${YARDS[@]:0:2}"; do wait_guest "$name"; done

info 'saving an A-B link before the operator enables host-wide isolation'
network link "${YARDS[0]}" "${YARDS[1]}" --yes
status_json | jq -e --arg a "${YARDS[0]}" --arg b "${YARDS[1]}" '
  .isolation == false and .converged == true and
  (.links == [{"a":$a,"b":$b}])
' >/dev/null || die 'disabled-mode link was not persisted canonically'
egress_targets
egress_fixture_up
baseline_egress="$(reached_egress_targets "${YARDS[0]}")"
for target in "${EGRESS_TARGET_LIST[@]}"; do
  grep -Fx -- "$target" >/dev/null <<<"$baseline_egress" \
    || die "positive control: yard could not reach $target without isolation"
done
plain_up
for target in "$gateway" 192.168.77.2; do
  plain_reaches "$target" || die "positive control: plain container could not reach $target"
done
! sudo -n nft list table inet subyard_egress >/dev/null 2>&1 \
  || die 'host egress table exists before isolation'
network isolation on --yes
sudo -n nft list table inet subyard_egress >/dev/null \
  || die 'enabling isolation did not apply the host egress table'
for target in "$gateway" 192.168.77.2; do
  ! plain_reaches "$target" || die "isolation left the plain container on the bridge reaching $target"
done
! systemctl is-active --quiet nftables.service || NFT_WAS_ACTIVE=1
printf '[Service]\nExecStart=\nExecStart=%s delete table inet subyard_egress\nExecReload=\nExecStop=\n' "$(command -v nft)" \
  | sudo -n install -D -m 0644 /dev/stdin "$NFT_LANE_DROPIN"
sudo -n systemctl daemon-reload
sudo -n systemctl restart nftables.service
sudo -n nft list table inet subyard_egress >/dev/null \
  || die 'nftables.service dropped the host egress table and the drop-in did not apply it again'
status_json | jq -e '.converged' >/dev/null || die 'network status reports drift after the reapply'
nft_service_restore || die 'could not restore nftables.service'
sudo -n nft list table inet subyard_egress >/dev/null \
  || die 'nftables.service left no host egress table'
ok 'nftables.service dropping the egress table applies it again'

info 'creating the third normal yard after host-wide isolation is enabled'
create_yard_config "${YARDS[2]}"
yard "${YARDS[2]}" init --yes
yard "${YARDS[2]}" start --yes
mark_yard "${YARDS[2]}"

post_create_status="$(status_json)"
baseline_bindings="$(jq -cer '[.bindings[].yard.name] | sort' \
  <<<"$post_create_status")"
if ! jq -e --arg a "${YARDS[0]}" --arg b "${YARDS[1]}" \
  --arg c "${YARDS[2]}" --argjson baseline "$baseline_bindings" '
    .isolation == true and .appliedIsolation == true and .converged == true and
    (.links == [{"a":$a,"b":$b}]) and
    ([.bindings[].yard.name] | sort) == $baseline and
    ([$a,$b,$c] - $baseline | length) == 0 and
    ((.pendingStart // []) | length == 0)
  ' <<<"$post_create_status" >/dev/null; then
  status_diagnostic "$post_create_status"
  die 'late-created yard did not join the complete host policy'
fi
baseline_temporary="$(mktemp "$STATE/.bindings.XXXXXX")"
printf '%s\n' "$baseline_bindings" > "$baseline_temporary"
chmod 0600 "$baseline_temporary"
mv -f -- "$baseline_temporary" "$STATE/bindings.json"

for name in "${YARDS[@]}"; do
  wait_guest "$name"
  expected="$(address "$name")"
  expected_mac="$(mac "$name")"
  guest "$name" ip -4 -o address show dev eth0 scope global \
    | awk '{sub(/\/.*/, "", $4); print $4}' | grep -Fx "$expected" >/dev/null \
    || die "yard $name did not receive its policy-pinned DHCP address"
  incus network list-leases incusbr0 --project "$(project "$name")" --format json \
    | jq -e --arg address "$expected" --arg mac "$expected_mac" '
      .[] | select(
        .address == $address and
        ((.hwaddr | ascii_downcase) == ($mac | ascii_downcase)) and
        ((.type | ascii_downcase) == "static" or (.type | ascii_downcase) == "dynamic")
      )
    ' \
        >/dev/null \
    || die "Incus DHCP lease is missing for yard $name"
  guest "$name" ip -4 route show default | grep >/dev/null . \
    || die "DHCP default route is missing in yard $name"
  guest "$name" getent ahostsv4 deb.debian.org >/dev/null \
    || die "DNS failed in yard $name"
  guest "$name" curl -4 -fsS --max-time 15 -o /dev/null https://deb.debian.org/ \
    || die "Internet egress failed in yard $name"
done

for name in "${YARDS[@]}"; do
  reached="$(reached_egress_targets "$name")"
  [ -z "$reached" ] || die "isolated yard $name reached host or LAN targets: $(tr '\n' ' ' <<<"$reached")"
  timeout --foreground 15 ssh -o BatchMode=yes -o ConnectTimeout=5 \
    "yard-$name" true \
    || die "product SSH proxy failed under isolation for yard $name"
done
ok 'policy preserves DHCP, DNS, Internet egress, and product SSH proxies'
ok 'isolated yards reach no host, LAN, tailnet, metadata or link-local target'

for name in "${YARDS[@]}"; do start_tcp_server "$name"; done
a_ip="$(address "${YARDS[0]}")"
b_ip="$(address "${YARDS[1]}")"
c_ip="$(address "${YARDS[2]}")"
can_connect "${YARDS[0]}" "$b_ip" || die 'A could not reach linked B'
can_connect "${YARDS[1]}" "$a_ip" || die 'B could not reach linked A'
assert_blocked "${YARDS[0]}" "$c_ip"
assert_blocked "${YARDS[2]}" "$a_ip"

info 'adding B-C and proving links are bidirectional but non-transitive'
a_epoch="$(guest "${YARDS[0]}" awk '{print $22}' /proc/1/stat)"
network link "${YARDS[1]}" "${YARDS[2]}" --yes
for name in "${YARDS[@]}"; do wait_guest "$name"; start_tcp_server "$name"; done
[ "$(guest "${YARDS[0]}" awk '{print $22}' /proc/1/stat)" = "$a_epoch" ] \
  || die 'adding B-C restarted unaffected A'
can_connect "${YARDS[0]}" "$b_ip" || die 'A-B link disappeared after adding B-C'
can_connect "${YARDS[1]}" "$c_ip" || die 'B could not reach linked C'
can_connect "${YARDS[2]}" "$b_ip" || die 'C could not reach linked B'
assert_blocked "${YARDS[0]}" "$c_ip"
assert_blocked "${YARDS[2]}" "$a_ip"
ok 'A-B and B-C links do not create an A-C link'

info 'adding the directed pair A -> C tcp/18080'
b_epoch="$(guest "${YARDS[1]}" awk '{print $22}' /proc/1/stat)"
network link "${YARDS[0]}" "${YARDS[2]}" --port tcp/18080 --yes
for name in "${YARDS[@]}"; do wait_guest "$name"; start_tcp_server "$name"; done
[ "$(guest "${YARDS[1]}" awk '{print $22}' /proc/1/stat)" = "$b_epoch" ] \
  || die 'the A -> C pair restarted unaffected B'
network status | grep -F "${YARDS[0]} -> ${YARDS[2]} tcp/18080" >/dev/null \
  || die 'network status omitted the A -> C pair'
can_connect "${YARDS[0]}" "$c_ip" || die 'A could not reach C on its paired port'
assert_blocked "${YARDS[2]}" "$a_ip"
# A second listener on C: linked B reaches it, paired A does not.
guest "${YARDS[2]}" sh -c \
  'nohup python3 -m http.server 18082 --bind 0.0.0.0 >/tmp/subyard-network-other.log 2>&1 </dev/null &'
other_port_reachable() {
  guest "$1" timeout 4 bash -c "exec 3<>/dev/tcp/$c_ip/18082" >/dev/null 2>&1
}
for _ in $(seq 1 30); do other_port_reachable "${YARDS[1]}" && break; sleep 1; done
other_port_reachable "${YARDS[1]}" || die 'linked B could not reach the second port of C'
if other_port_reachable "${YARDS[0]}"; then
  die 'the A -> C pair admitted another port'
fi
network unlink "${YARDS[0]}" "${YARDS[2]}" --port tcp/18080 --yes
for name in "${YARDS[@]}"; do wait_guest "$name"; start_tcp_server "$name"; done
assert_blocked "${YARDS[0]}" "$c_ip"
ok 'a pair admits only its source, direction and port, and unlink --port removes it'

info 'granting A a gateway and a LAN service through a selected profile'
# A copy of the installed profile catalog adds a synthetic profile that declares
# the services; the installed runtime stays the frozen candidate.
SERVICE_CONFIG="$STATE/service-config"
[ ! -e "$SERVICE_CONFIG" ] || die 'service profile catalog already exists'
install -d -m 0755 "$SERVICE_CONFIG"
cp -a -- "$YARD_RUNTIME_ROOT/current/config/." "$SERVICE_CONFIG/" \
  || die 'could not copy the installed profile catalog'
install -d -m 0755 "$SERVICE_CONFIG/profiles/egress-fixture"
printf "PROFILE_NAME=egress-fixture\nYARD_EGRESS_SERVICES='tcp/18090@gateway tcp/18090@192.168.77.2'\n" \
  | install -m 0644 /dev/stdin "$SERVICE_CONFIG/profiles/egress-fixture/profile.conf"
select_profiles() {
  sed -i "s/^ENVIRONMENT_PROFILES=.*/ENVIRONMENT_PROFILES=$2/" "$SUBYARD_CONFIG_HOME/yards/$1/config.env"
}
service_network() { SUBYARD_CONFIG_DIR="$SERVICE_CONFIG" network "$@"; }
select_profiles "${YARDS[0]}" egress-fixture
service_network reconcile --yes
SUBYARD_CONFIG_DIR="$SERVICE_CONFIG" status_json | jq -e --arg a "${YARDS[0]}" '
  .converged == true and ([.services[] | {from, protocol, port, destination}] | sort) == [
    {"from":$a,"protocol":"tcp","port":18090,"destination":"192.168.77.2/32"},
    {"from":$a,"protocol":"tcp","port":18090,"destination":"gateway"}]
' >/dev/null || die 'reconcile did not save the declared services of A'
[ "$(reached_egress_targets "${YARDS[0]}")" = "$gateway"$'\n'"192.168.77.2" ] \
  || die "A did not reach exactly its granted services: $(reached_egress_targets "${YARDS[0]}" | tr '\n' ' ')"
[ -z "$(reached_egress_targets "${YARDS[1]}")" ] || die 'control yard B reached a service granted to A'
select_profiles "${YARDS[0]}" ''
service_network reconcile --yes
status_json | jq -e '.converged == true and ((.services // []) | length == 0)' >/dev/null \
  || die 'reconcile kept a deselected service'
[ -z "$(reached_egress_targets "${YARDS[0]}")" ] || die 'A still reached a revoked service'
ok 'a selected profile grants only its yard its declared services, and reconcile revokes them'

info 'checking IPv4, MAC, and link-local IPv6 bypass resistance'
guest "${YARDS[2]}" ip address add "$b_ip/32" dev eth0
if guest "${YARDS[2]}" timeout 4 python3 -c \
  "import socket;s=socket.socket();s.bind(('$b_ip',0));s.settimeout(3);s.connect(('$a_ip',18080))" \
  >/dev/null 2>&1; then
  guest "${YARDS[2]}" ip address del "$b_ip/32" dev eth0
  die 'C bypassed A isolation with a forged linked IPv4 source'
fi
guest "${YARDS[2]}" ip address del "$b_ip/32" dev eth0

assigned_mac="$(mac "${YARDS[2]}")"
guest "${YARDS[2]}" ip link set eth0 down
guest "${YARDS[2]}" ip link set eth0 address 02:00:00:00:ee:03
guest "${YARDS[2]}" ip link set eth0 up
if can_connect "${YARDS[2]}" "$b_ip"; then
  die 'yard traffic survived a forged MAC source'
fi
guest "${YARDS[2]}" ip link set eth0 down
guest "${YARDS[2]}" ip link set eth0 address "$assigned_mac"
guest "${YARDS[2]}" ip link set eth0 up
wait_guest "${YARDS[2]}"

b_ipv6="$(guest "${YARDS[1]}" ip -6 -o address show dev eth0 scope link \
  | awk 'NR == 1 {sub(/\/.*/, "", $4); print $4}')"
[ -n "$b_ipv6" ] || die 'B has no link-local IPv6 address to test'
if guest "${YARDS[2]}" ping -6 -c 1 -W 3 "$b_ipv6%eth0" >/dev/null 2>&1; then
  die 'C bypassed isolation over link-local IPv6'
fi
ok 'anti-spoof filters and default ingress drop resist IPv4, MAC, and IPv6 bypasses'

info 'holding a B-C connection while removing that link'
guest "${YARDS[2]}" sh -c \
  'rm -f /tmp/subyard-network-hold-ready; nohup python3 -c '"'"'import socket,time;s=socket.socket();s.setsockopt(socket.SOL_SOCKET,socket.SO_REUSEADDR,1);s.bind(("0.0.0.0",18081));s.listen();open("/tmp/subyard-network-hold-ready","w").write("yes");c,_=s.accept();time.sleep(300)'"'"' >/tmp/subyard-network-hold.log 2>&1 </dev/null &'
for _ in $(seq 1 30); do
  guest "${YARDS[2]}" test -f /tmp/subyard-network-hold-ready >/dev/null 2>&1 && break
  sleep 1
done
guest "${YARDS[2]}" test -f /tmp/subyard-network-hold-ready \
  || die 'B-C hold server did not start'
( guest "${YARDS[1]}" python3 -c \
  "import socket,time;s=socket.socket();s.connect(('$c_ip',18081));open('/tmp/subyard-network-connected','w').write('yes');time.sleep(300)" \
  >"$STATE/established.log" 2>&1 ) &
ESTABLISHED_PID=$!
for _ in $(seq 1 30); do
  guest "${YARDS[1]}" test -f /tmp/subyard-network-connected >/dev/null 2>&1 && break
  sleep 1
done
guest "${YARDS[1]}" test -f /tmp/subyard-network-connected \
  || die 'could not establish the B-C connection before unlink'
b_epoch="$(guest "${YARDS[1]}" awk '{print $22}' /proc/1/stat)"
c_epoch="$(guest "${YARDS[2]}" awk '{print $22}' /proc/1/stat)"
a_epoch="$(guest "${YARDS[0]}" awk '{print $22}' /proc/1/stat)"
network unlink "${YARDS[1]}" "${YARDS[2]}" --yes
for _ in $(seq 1 30); do
  kill -0 "$ESTABLISHED_PID" 2>/dev/null || break
  sleep 1
done
if kill -0 "$ESTABLISHED_PID" 2>/dev/null; then
  die 'established B-C connection survived the stopped unlink transition'
fi
wait "$ESTABLISHED_PID" 2>/dev/null || true
ESTABLISHED_PID=''
for name in "${YARDS[@]}"; do wait_guest "$name"; start_tcp_server "$name"; done
[ "$(guest "${YARDS[1]}" awk '{print $22}' /proc/1/stat)" != "$b_epoch" ] \
  || die 'unlink did not restart B'
[ "$(guest "${YARDS[2]}" awk '{print $22}' /proc/1/stat)" != "$c_epoch" ] \
  || die 'unlink did not restart C'
[ "$(guest "${YARDS[0]}" awk '{print $22}' /proc/1/stat)" = "$a_epoch" ] \
  || die 'unlinking B-C restarted unaffected A'
assert_blocked "${YARDS[1]}" "$c_ip"
assert_blocked "${YARDS[2]}" "$b_ip"
can_connect "${YARDS[0]}" "$b_ip" || die 'unlinking B-C disturbed A-B'
ok 'unlink stops affected yards, closes established flows, and blocks new flows'

info 'disabling and re-enabling isolation while retaining the saved A-B link'
network isolation off --yes
for name in "${YARDS[@]}"; do wait_guest "$name"; start_tcp_server "$name"; done
c_ip="$(guest_address "${YARDS[2]}")"
can_connect "${YARDS[0]}" "$c_ip" || die 'disabled isolation still blocked A-C'
! sudo -n nft list table inet subyard_egress >/dev/null 2>&1 \
  || die 'disabling isolation kept the host egress table'
[ "$(reached_egress_targets "${YARDS[0]}")" = "$baseline_egress" ] \
  || die 'disabling isolation did not restore host and LAN egress'
status_json | jq -e --arg a "${YARDS[0]}" --arg b "${YARDS[1]}" '
  .isolation == false and .appliedIsolation == false and .converged == true and
  (.bindings | length == 0) and (.links == [{"a":$a,"b":$b}])
' >/dev/null || die 'disabled policy did not retain only A-B'
network isolation on --yes
for name in "${YARDS[@]}"; do wait_guest "$name"; start_tcp_server "$name"; done
b_ip="$(address "${YARDS[1]}")"
c_ip="$(address "${YARDS[2]}")"
can_connect "${YARDS[0]}" "$b_ip" || die 're-enabled isolation lost saved A-B'
assert_blocked "${YARDS[0]}" "$c_ip"
[ -z "$(reached_egress_targets "${YARDS[0]}")" ] \
  || die 're-enabled isolation did not restore the host egress deny'
ok 'isolation off/on preserves explicit links and restores their enforcement'

info 'giving the bridge IPv6 while isolation is enabled'
yard "${YARDS[2]}" stop --yes
bridge_ipv6_enable
status_json | jq -e '.converged == false and (.diagnostic | test("egress"))' >/dev/null \
  || die 'status did not report host egress drift after the bridge gained IPv6'
if yard "${YARDS[2]}" start --yes >"$STATE/ipv6-start.log" 2>&1; then
  die 'a stopped yard started with stale host egress rules'
fi
grep -F 'egress' "$STATE/ipv6-start.log" >/dev/null \
  || die "the stale egress start refusal did not name the egress rules: $(tail -n 5 "$STATE/ipv6-start.log")"
network reconcile --yes
status_json | jq -e '.converged == true' >/dev/null || die 'reconcile did not converge the IPv6 egress rules'
yard "${YARDS[2]}" start --yes
wait_guest "${YARDS[2]}"
# Isolation ACLs drop router advertisements to yards; the plain container on the
# bridge gets IPv6 and is covered by the same host egress table. The positive
# control runs first, without isolation, and the address outlives re-enabling it.
network isolation off --yes
for name in "${YARDS[@]}"; do wait_guest "$name"; done
wait_plain_ipv6
ipv6_targets
for target in "${IPV6_TARGET_LIST[@]}"; do
  plain_reaches "$target" || {
    ipv6_diagnostics
    die "positive control: plain container could not reach IPv6 target $target without isolation"
  }
done
network isolation on --yes
for target in "${IPV6_TARGET_LIST[@]}"; do
  ! plain_reaches "$target" || die "isolation left the plain container reaching IPv6 target $target"
done
plain_reaches '[fd42:77:77::1]:53' || { ipv6_diagnostics; die 'isolation blocked IPv6 DNS to the gateway'; }
plain_down
bridge_ipv6_restore || die 'could not restore the bridge IPv6 settings'
network reconcile --yes
status_json | jq -e '.isolation == true and .converged == true' >/dev/null \
  || die 'reconcile did not converge after the bridge IPv6 restore'
for name in "${YARDS[@]}"; do wait_guest "$name"; start_tcp_server "$name"; done
b_ip="$(address "${YARDS[1]}")"
c_ip="$(address "${YARDS[2]}")"
can_connect "${YARDS[0]}" "$b_ip" || die 'the IPv6 round trip lost saved A-B'
ok 'isolation denies the bridge IPv6 host, link-local and unique-local targets and keeps IPv6 DNS'

info 'reconciling, stopping, and starting a normal yard while isolation is enabled'
yard "${YARDS[0]}" init --yes
yard "${YARDS[0]}" stop --yes
yard "${YARDS[0]}" start --yes
wait_guest "${YARDS[0]}"
start_tcp_server "${YARDS[1]}"
can_connect "${YARDS[0]}" "$b_ip" \
  || die 'normal init/stop/start lost the isolated A-B link'

info 'resetting and recreating A while isolation remains enabled'
yard "${YARDS[0]}" stop --yes
yard "${YARDS[0]}" init --reset --yes
mark_yard "${YARDS[0]}"
yard "${YARDS[0]}" start --yes
wait_guest "${YARDS[0]}"
a_ip="$(address "${YARDS[0]}")"
b_ip="$(address "${YARDS[1]}")"
start_tcp_server "${YARDS[0]}"
start_tcp_server "${YARDS[1]}"
can_connect "${YARDS[0]}" "$b_ip" \
  || die 'reset/recreate lost the isolated A-B link'
can_connect "${YARDS[1]}" "$a_ip" \
  || die 'reset/recreate lost the reverse B-A link'
reset_status="$(status_json)"
baseline_bindings="$(<"$STATE/bindings.json")"
if ! jq -e --argjson baseline "$baseline_bindings" '
  .isolation == true and .appliedIsolation == true and .converged == true and
  ([.bindings[].yard.name] | sort) == $baseline and
  ((.pendingStart // []) | length == 0)
' <<<"$reset_status" >/dev/null; then
  status_diagnostic "$reset_status"
  die 'reset/recreate left the network policy unconverged'
fi

info 'renaming linked B while isolation is enabled, then renaming it back'
# The native project and instance keep B's original name, so guest() still reaches it.
instance_pid() {
  incus query "/1.0/instances/$(instance "$1")/state?project=$(project "$1")" | jq -er '.pid'
}
renamed="net-r-$token"
acl_label_of() {
  incus network acl list --project default -f json | jq -r --arg n "$(incus query "/1.0/instances/$(instance "$1")?project=$(project "$1")" | jq -r '.expanded_devices.eth0["security.acls"] // ""')" \
    '[.[] | select(.name == $n) | .config["user.subyard.yard"]] | if length == 1 then .[0] else error("acl") end'
}
yard_id_of() {
  jq -er '.id' "$SUBYARD_CONFIG_HOME/yards/$1/identity.json"
}
b_id="$(yard_id_of "${YARDS[1]}")"
# A running yard whose ACL still carries its name is refused: Incus keeps that ACL until it restarts.
if [ "$(acl_label_of "${YARDS[1]}")" = "${YARDS[1]}" ]; then
  if yard "${YARDS[1]}" rename "$renamed" --yes >"$STATE/rename-refused.log" 2>&1; then
    die 'a running yard with its name ACL label was renamed'
  fi
  grep -q "yard -Y ${YARDS[1]} stop and yard -Y ${YARDS[1]} start" "$STATE/rename-refused.log" \
    || { cat "$STATE/rename-refused.log" >&2; die 'the refusal did not name the restart'; }
  yard "${YARDS[1]}" stop --yes
  yard "${YARDS[1]}" start --yes
  wait_guest "${YARDS[1]}"
fi
[ "$(acl_label_of "${YARDS[1]}")" = "$b_id" ] || die 'the restart did not label the ACL of B with its stable ID'
b_pid="$(instance_pid "${YARDS[1]}")"
RENAMED_B="$renamed"
yard "${YARDS[1]}" rename "$renamed" --yes
renamed_status="$(status_json)"
if ! jq -e --arg a "${YARDS[0]}" --arg b "${YARDS[1]}" --arg r "$renamed" '
  .isolation == true and .converged == true and
  (.links == [{"a":$a,"b":$r}]) and
  ([.bindings[].yard.name] | index($r) != null and index($b) == null) and
  ([.bindings[] | select(.yard.name == $r) | .yard.instance] == ["yard-" + $b])
' <<<"$renamed_status" >/dev/null; then
  status_diagnostic "$renamed_status"
  die 'the renamed yard lost its link or binding'
fi
[ "$(instance_pid "${YARDS[1]}")" = "$b_pid" ] || die 'the rename restarted the linked yard'
[ "$(acl_label_of "${YARDS[1]}")" = "$b_id" ] || die 'the rename changed the ACL label'
start_tcp_server "${YARDS[0]}"
start_tcp_server "${YARDS[1]}"
can_connect "${YARDS[0]}" "$b_ip" || die 'the rename lost the isolated A-B link'
can_connect "${YARDS[1]}" "$a_ip" || die 'the rename lost the reverse B-A link'
assert_blocked "${YARDS[1]}" "$(address "${YARDS[2]}")"
yard "$renamed" rename "${YARDS[1]}" --yes
RENAMED_B=''
status_json | jq -e --arg a "${YARDS[0]}" --arg b "${YARDS[1]}" '
  .converged == true and (.links == [{"a":$a,"b":$b}]) and ([.bindings[].yard.name] | index($b) != null)
' >/dev/null || die 'renaming B back did not keep its link and binding'
start_tcp_server "${YARDS[1]}"
can_connect "${YARDS[0]}" "$b_ip" || die 'renaming B back lost the A-B link'
ok 'a linked yard rename keeps its link, binding and ID-labelled ACL without restarting it'

info 'keying the policy and ACL labels by yard ID, as the previous release reads them'
ids="$(yard_ids)"
schema2="$(incus project get default user.subyard.network_policy | jq -ce --argjson ids "$ids" '
  def key: $ids[.] // .;
  if .schema == 2 then . elif .schema != 1 then error("unexpected policy schema") else
  .schema = 2 |
  .links = ([(.links // [])[] | [(.a | key), (.b | key)] | sort | {a: .[0], b: .[1]}] | sort_by(.a, .b)) |
  .bindings = [.bindings[] | .yard.name |= key] |
  if .pendingStart then .pendingStart |= map(key) else . end |
  if .removing then .removing |= map(key) else . end end
')" || die 'cannot key the applied policy by yard ID'
incus project set default user.subyard.network_policy "$schema2"
yard "${YARDS[0]}" stop --yes
yard "${YARDS[1]}" stop --yes
relabel_acl "${YARDS[0]}" "$(jq -r --arg n "${YARDS[0]}" '.[$n]' <<<"$ids")"
relabel_acl "${YARDS[1]}" "$(jq -r --arg n "${YARDS[1]}" '.[$n]' <<<"$ids")" interrupted
injected_status="$(status_json)"
if ! jq -e --arg a "${YARDS[0]}" --arg b "${YARDS[1]}" \
  --argjson baseline "$baseline_bindings" '
    .isolation == true and .converged == false and (.diagnostic // "") == "" and
    (.links == [{"a":$a,"b":$b}]) and ([.bindings[].yard.name] | sort) == $baseline
  ' <<<"$injected_status" >/dev/null; then
  status_diagnostic "$injected_status"
  die 'this release did not read the ID-keyed policy with a detached ACL reference as drift'
fi
yard "${YARDS[1]}" start --yes
yard "${YARDS[0]}" start --yes
assert_id_keyed "$ids"
injected_status="$(status_json)"
if ! jq -e --arg a "${YARDS[0]}" --arg b "${YARDS[1]}" \
  --argjson baseline "$baseline_bindings" '
    .isolation == true and .appliedIsolation == true and .converged == true and
    (.links == [{"a":$a,"b":$b}]) and ([.bindings[].yard.name] | sort) == $baseline and
    ((.pendingStart // []) | length == 0)
  ' <<<"$injected_status" >/dev/null; then
  status_diagnostic "$injected_status"
  die 'the ID-keyed policy is not planned as converged'
fi
for name in "${YARDS[@]}"; do wait_guest "$name"; start_tcp_server "$name"; done
c_ip="$(address "${YARDS[2]}")"
can_connect "${YARDS[0]}" "$b_ip" || die 'the ID-keyed policy lost the A-B link'
can_connect "${YARDS[1]}" "$a_ip" || die 'the ID-keyed policy lost the B-A link'
assert_blocked "${YARDS[0]}" "$c_ip"
assert_blocked "${YARDS[2]}" "$a_ip"
ok 'start restores an interrupted relabel and enforces the ID-keyed policy'

info 'interrupting a relabel of B again so the boot reconciler must restore it'
incus stop "$(instance "${YARDS[1]}")" --project "$(project "${YARDS[1]}")"
incus profile device unset default eth0 security.acls --project "$(project "${YARDS[1]}")"

WORK_COMPLETE=1
printf 'ok: explicit links, opt-in isolation, late yard creation, and reset are ready for reboot\n'
