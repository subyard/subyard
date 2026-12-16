#!/usr/bin/env bash
# Run only on an allocated owner; retain the fixture for same-lease data-path checks.
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../../.." && pwd)"
# shellcheck source=tests/helpers/release-candidate.sh
. "$root/tests/helpers/release-candidate.sh"
if YARD_BIN="$(release_candidate_prepare "$root")"; then
  unset YARD_ENGINE_PATH
else
  candidate_rc=$?
  [ "$candidate_rc" = 1 ] || exit "$candidate_rc"
  YARD_BIN="$root/.build/yard"
fi
phase="${1:-init}"
die() { printf 'amnezia-profile-e2e: %s\n' "$*" >&2; exit 1; }
[ -n "${SUBYARD_E2E_VM:-}" ] || die 'run through dev/agent-e2e.sh'
[ "$(id -un)" = dev ] || die 'run as the allocated dev user'
fixture=/var/tmp/subyard-amnezia-profile-e2e
if [ -e "$fixture" ]; then
  [ ! -L "$fixture" ] && [ "$(cat "$fixture/.marker")" = subyard-amnezia-e2e-v1 ] \
    || die 'foreign fixture directory'
else
  install -d -m 0700 "$fixture"
  printf '%s\n' subyard-amnezia-e2e-v1 > "$fixture/.marker"
fi
export SUBYARD_CONFIG_HOME="$fixture/config" SUBYARD_HOME="$fixture/data"
export SUBYARD_OPERATOR_HOME="$HOME" SUBYARD_NO_AUDIT=1 SUBYARD_KEYS_SYSTEMD_SKIP_ENABLE=1
export MIN_DISK_GIB=1
# shellcheck source=scripts/lib/host.sh
. "$root/scripts/lib/host.sh"
if [ "$YARD_BIN" = "$root/.build/yard" ]; then
  "$root/dev/build-engine.sh"
else
  refresh_operator_session() {
    # Product enrollment updates the account; this fixture shell can retain old groups.
    if ! id -nG | tr ' ' '\n' | grep -Fx >/dev/null incus-admin \
      && id -nG "$(id -un)" | tr ' ' '\n' | grep -Fx >/dev/null incus-admin; then
      local command
      printf -v command '%q ' "$root/config/profiles/amnezia/tests/e2e/owner.sh" "$@"
      exec sg incus-admin -c "exec $command"
    fi
  }
  refresh_operator_session "$@"
  runtime_source="$(dirname "$(dirname "$YARD_BIN")")"
  if ! incus storage show default --project default >/dev/null 2>&1 \
    || ! incus network show incusbr0 --project default >/dev/null 2>&1; then
    (
      # The base installs packages; product setup owns platform reconciliation and enrollment.
      # shellcheck source=tests/helpers/test-context.sh
      . "$root/tests/helpers/test-context.sh"
      setup_test_context "$fixture/platform"
      export SUBYARD_USER SUBYARD_OPERATOR_HOME="$HOME" SUBYARD_CONFIG_DIR="$runtime_source/config"
      SUBYARD_USER="$(id -un)"
      export STORAGE_PATH="$HOME/.cache/subyard-e2e-platform/incus/incus/storage"
      set -a
      # shellcheck source=config/host.env
      . "$runtime_source/config/host.env"
      set +a
      SUBYARD_DISPATCHER_PATH="$YARD_BIN" bash "$runtime_source/scripts/01-install-incus.sh" --yes
    )
    refresh_operator_session "$@"
  fi
  # Activation and yard commands must inspect Incus in the same approved dev session.
  incus list --project default --format=json >/dev/null
  incus storage show default --project default >/dev/null
  incus network show incusbr0 --project default >/dev/null
  platform_root="$HOME/.cache/subyard-e2e-platform"
  platform_marker="$platform_root/.subyard-e2e-platform-marker"
  for path in "$HOME" "$HOME/.cache" "$platform_root" "$platform_root/incus" \
    "$platform_root/incus/incus" "$platform_root/incus/incus/storage"; do
    [ -d "$path" ] && [ ! -L "$path" ] || die 'platform storage requires plain directories'
    owner="$(stat -c '%u' "$path")" mode="$(stat -c '%a' "$path")"
    [ "$owner" = 0 ] || [ "$owner" = "$(id -u)" ] || die 'unexpected platform storage owner'
    [ "$((8#$mode & 0022))" = 0 ] || die 'platform storage must not be writable by other users'
  done
  [ -O "$platform_root" ] || die 'platform root must belong to the operator'
  [ "$(incus storage get default source --project default)" = "$platform_root/incus/incus/storage" ] \
    || die 'Incus storage is outside the expected platform'
  if [ -e "$platform_marker" ] || [ -L "$platform_marker" ]; then
    [ -f "$platform_marker" ] && [ ! -L "$platform_marker" ] && [ -O "$platform_marker" ] \
      && [ "$(stat -c '%h' "$platform_marker")" = 1 ] || die 'unsafe platform marker'
    mode="$(stat -c '%a' "$platform_marker")"
    [ "$((8#$mode & 0022))" = 0 ] || die 'platform marker must not be writable by other users'
    printf '%s\n' subyard-e2e-platform-v1 | cmp -s - "$platform_marker" \
      || die 'unexpected platform marker'
  fi
  platform_marker_temp="$(mktemp "$platform_root/.platform-marker.XXXXXX")"
  chmod 0600 "$platform_marker_temp"
  printf '%s\n' subyard-e2e-platform-v1 >"$platform_marker_temp"
  mv -fT -- "$platform_marker_temp" "$platform_marker"
  [ "$(stat -c '%u:%a:%h' "$platform_marker")" = "$(id -u):600:1" ] \
    && printf '%s\n' subyard-e2e-platform-v1 | cmp -s - "$platform_marker" \
    || die 'platform marker publication failed'
  candidate_version="$(jq -er '.version | select(type == "string" and test("^[A-Za-z0-9._+-]+$"))' \
    "$root/.subyard-acceptance/candidate.json")"
  install_env=(YARD_RUNTIME_ROOT="$SUBYARD_HOME/runtime" YARD_RELEASE_CACHE="$SUBYARD_HOME/releases"
    YARD_BIN_DIR="$fixture/bin" YARD_SHELL_RC="$fixture/bashrc" YARD_LOGIN_RC="$fixture/profile")
  if [ -e "$fixture/bin/yard" ] || [ -L "$fixture/bin/yard" ]; then
    :
  elif [ "$phase" = published-init ]; then
    # The upgrade lanes start from the exact published release pinned for the core upgrade lanes.
    published_version="${2:-}"
    IFS=$'\t' read -r _ installer_sha256 runtime_sha256 _ < <(
      awk -F '\t' -v version="$published_version" '$1 == version' "$root/dev/e2e/published-upgrade-baselines.tsv")
    [ -n "${runtime_sha256:-}" ] || die "unpinned published release $published_version"
    installer="$fixture/subyard-install-$published_version.sh"
    curl -fsSL --proto '=https' --tlsv1.2 --retry 3 --retry-all-errors --retry-delay 2 --max-time 300 \
      "https://github.com/Subyard/Subyard/releases/download/v$published_version/subyard-install.sh" -o "$installer"
    [ "$(sha256sum "$installer" | awk '{print $1}')" = "$installer_sha256" ] || die 'published installer checksum changed'
    chmod 0700 "$installer"
    env "${install_env[@]}" YARD_RELEASE_VERSION="$published_version" "$installer" --version "$published_version" --yes >/dev/null
    [ "$(sha256sum "$SUBYARD_HOME/releases/$published_version/subyard-$published_version-linux-amd64.tar.gz" \
      | awk '{print $1}')" = "$runtime_sha256" ] || die 'published runtime archive checksum changed'
    printf '%s\n' "$published_version" > "$fixture/published-release"
  else
    env "${install_env[@]}" YARD_RELEASE_BASE_URL="file://$root/.subyard-acceptance/release" \
      YARD_RELEASE_VERSION="$candidate_version" \
      "$root/.subyard-acceptance/release/subyard-install.sh" --yes >/dev/null
  fi
  # Until the upgrade lanes update to the candidate, the published release stays active.
  active_version="$candidate_version"
  [ ! -f "$fixture/published-release" ] || active_version="$(cat "$fixture/published-release")"
  YARD_BIN="$fixture/bin/yard"
  [ -L "$YARD_BIN" ] \
    && [ "$(readlink "$YARD_BIN")" = "$SUBYARD_HOME/runtime/current/bin/yard" ] \
    && [ "$("$YARD_BIN" version)" = "yard $active_version" ] \
    || die "installed runtime $active_version is not active"
  printf 'amnezia_installed_runtime_verified=%s\n' "$active_version"
fi
yard() { "$YARD_BIN" -Y vpn-e2e "$@"; }
# Releases before 0.39.0 name the AmneziaWG route vpn.
awg_resource=awg
[ "${active_version:-}" != 0.38.0 ] || awg_resource=vpn
guest() { incus exec yard-vpn-e2e --project subyard-vpn-e2e -- "$@"; }
repeat_admin_down() {
  yard vpn-admin down --yes || return
  # ACL changes can restart this running fixture. Observe its agent before
  # the separate idempotence assertion; public down still supports no agent.
  YARD_KIND=vm incus_wait_instance_agent subyard-vpn-e2e yard-vpn-e2e || return
  yard vpn-admin down --yes
}
verify_resources() {
  [ "$(incus config get yard-vpn-e2e limits.cpu --project subyard-vpn-e2e)" = 2 ] \
    && [ "$(incus config get yard-vpn-e2e limits.memory --project subyard-vpn-e2e)" = 2GiB ] \
    || die 'VM CPU or memory limits do not match the preset'
  guest python3 - <<'PYRESOURCES'
import os
from pathlib import Path
memory = next(int(line.split()[1]) for line in Path('/proc/meminfo').read_text().splitlines()
              if line.startswith('MemTotal:'))
assert os.cpu_count() == 2, 'guest CPU count does not match the preset'
assert 1850 * 1024 <= memory < 2048 * 1024, 'guest memory does not match the 2 GiB ceiling'
print(f'amnezia_guest_cpus=2 memory_kib={memory}')
PYRESOURCES
}
prepare_work_yard() {
  local definition="$SUBYARD_CONFIG_HOME/yards/work-e2e/config.env"
  if [ ! -f "$definition" ]; then
    install -d -m 0700 "$(dirname "$definition")"
    cat > "$definition" <<'CONFIG'
YARD_KIND=container
ENVIRONMENT_PROFILES=
CODING_TOOL_INTEGRATIONS=
HOST_MOUNTS=
HOST_LINKS=
FORWARD_SSH_AGENT=0
NESTED_E2E_VMS=0
LIMITS_CPU=3
LIMITS_MEMORY=512MiB
SSH_PORT=2227
CONFIG
    chmod 0600 "$definition"
  fi
  "$YARD_BIN" -Y work-e2e init --yes
  "$YARD_BIN" -Y work-e2e start --yes
}
verify_cpu_policy() {
  sudo -n "$YARD_BIN" _vm-cpu check subyard-vpn-e2e yard-vpn-e2e \
    || die 'VM host CPU scheduling policy is not effective'
}
signature() {
  local state
  # The VM agent can return before Docker has restored the native container.
  # Compare both files only after they are readable; never hash partial state.
  state="$(guest timeout 100 sh -ceu '
    for attempt in $(seq 1 45); do
      if docker container inspect --format "{{.State.Running}}" amnezia-awg2 2>/dev/null | grep -Fx >/dev/null true \
        && server="$(docker exec amnezia-awg2 sha256sum /opt/amnezia/awg/awg0.conf 2>/dev/null)"; then
        sha256sum /srv/amnezia/admin.key
        printf "%s\n" "$server"
        printf "amnezia_native_state_wait_attempts=%s\n" "$attempt" >&2
        exit 0
      fi
      sleep 2
    done
    printf "native VPN state is unavailable\n" >&2
    exit 1
  ')" || return "$?"
  printf '%s\n' "$state" | sha256sum
}
verify_state() {
  local observed
  YARD_KIND=vm incus_wait_instance_agent subyard-vpn-e2e yard-vpn-e2e || die 'VM agent unavailable'
  verify_resources
  observed="$(signature)" || die 'VPN state is unavailable after lifecycle'
  [ "$observed" = "$(cat "$fixture/state.sha256")" ] || die 'VPN state changed across lifecycle'
}
verify_enabled() {
  verify_state
  for _ in $(seq 1 45); do
    if yard "$awg_resource" status | jq -e '.ready and .network_enabled and .ingress and .vpn_running' >/dev/null; then
      yard security --require-live --quiet
      return
    fi
    sleep 2
  done
  die 'enabled VPN did not recover'
}
verify_disabled() {
  verify_state
  yard awg status | jq -e '(.ready or .network_enabled or .ingress) | not' >/dev/null \
    || die 'disabled VPN recovered unexpectedly'
}
verify_deselected() {
  verify_state
  incus query '/1.0/instances/yard-vpn-e2e?project=subyard-vpn-e2e' \
    | jq -e '(.devices["amnezia-vpn"] == null) and (.config["user.subyard.resource.amnezia-vpn"] == null) and (.devices["amnezia-admin"] == null) and (.config["user.subyard.resource.amnezia-admin"] == null) and (.devices["amnezia-xray"] == null) and (.config["user.subyard.resource.amnezia-xray"] == null)' >/dev/null
  guest python3 /usr/local/lib/subyard-amnezia/runtime.py observe \
    | jq -e '(.running or .enabled) | not' >/dev/null \
    || die 'deselected VPN runtime remains enabled'
}
verify_pending_ingress() {
  incus query '/1.0/instances/yard-vpn-e2e?project=subyard-vpn-e2e' \
    | jq -e '(.devices["amnezia-vpn"] == null) and
             (.config["user.subyard.resource.amnezia-vpn"] | test("^v1:pending:[0-9a-f]{64}$"))' >/dev/null \
    || die 'unverified shutdown did not leave only the pending ingress marker'
}
verify_xray() {
  local want="$1" endpoint
  for _ in $(seq 1 45); do
    if [ "$want" = enabled ]; then
      # Core status shows the published owner endpoint beside the resource state.
      endpoint="$(yard status | awk '$1 == "amnezia" && $2 == "xray" && $3 == "up" { print $4 }')"
      if yard xray status | jq -e '.ready and .network_enabled and .ingress and .xray_running and .xray_port == 443' >/dev/null \
        && [ "$endpoint" = "$(ip -4 -j route get 1.1.1.1 | jq -r '.[0].prefsrc'):443/tcp" ]; then
        return
      fi
    elif yard xray status | jq -e '(.ready or .network_enabled or .ingress) | not' >/dev/null; then
      guest docker inspect --format '{{.State.Running}}' amnezia-xray | grep -Fx >/dev/null true \
        || die 'XRay shutdown stopped the application-owned server'
      return
    fi
    sleep 2
  done
  die "XRay did not become $want"
}
restart_vpn_guest() {
  incus restart yard-vpn-e2e --project subyard-vpn-e2e --timeout 120 >/dev/null
  YARD_KIND=vm incus_wait_instance_agent subyard-vpn-e2e yard-vpn-e2e \
    || die 'VPN guest agent did not return after nested guest restart'
}
capture_agent_loss_state() {
  local diagnostic="$fixture/recovery-agent-loss.units"
  install -m 0600 /dev/null "$diagnostic"
  guest sh -ceu '
    systemctl show incus-agent.service \
      --property=LoadState --property=ActiveState --property=SubState --property=UnitFileState
    systemctl show subyard-amnezia-e2e-agent-loss.timer \
      --property=LoadState --property=ActiveState --property=SubState --property=Result
    systemctl show subyard-amnezia-e2e-agent-loss.service \
      --property=LoadState --property=ActiveState --property=SubState \
      --property=Result --property=ExecMainStatus
  ' >"$diagnostic" 2>&1 || true
  cat "$diagnostic"
}
capture_release_readiness() {
  local phase="$1" diagnostic="$fixture/recovery-release.json" rc=0
  install -m 0600 /dev/null "$diagnostic"
  timeout 30 "$YARD_BIN" migrate --check --json >"$diagnostic" 2>/dev/null || rc=$?
  python3 - "$diagnostic" "$phase" "$rc" <<'PY'
import json
import sys

phase = sys.argv[2]
if phase not in ('before-agent-loss', 'after-agent-loss-failure'):
    raise SystemExit(1)
try:
    with open(sys.argv[1], 'rb') as source:
        payload = source.read(65537)
    if len(payload) > 65536:
        raise ValueError()
    report = json.loads(payload)
    journal = report.get('journal')
    complete = str(journal['checkpoint'] == 'complete').lower() if isinstance(journal, dict) else 'unavailable'
    outcome = report['outcome']
    status = outcome.get('status')
    if status not in ('ready', 'operator-action-required', 'migration-required', 'recovering'):
        status = 'other'
    code = outcome.get('code')
    if code not in ('ready', 'dependency-unavailable', 'transition-required', 'recovery-pending', 'journal-invalid', 'activation-ambiguous'):
        code = 'other'
    blockers = report.get('blockers', [])
    if not isinstance(blockers, list) or len(blockers) > 64:
        raise ValueError()
    runtime = sum(item.get('resource') == 'activation.orca-runtime' for item in blockers)
    materialized = sum(item.get('resource') == 'activation.materialized-config' for item in blockers)
    other = len(blockers) - runtime - materialized
except (OSError, ValueError, TypeError, KeyError, AttributeError):
    complete, status, code = 'unavailable', 'unavailable', 'unavailable'
    runtime = materialized = other = -1
print(f'amnezia_release_probe={phase} exit={int(sys.argv[3])} journal_complete={complete} status={status} code={code} runtime_blockers={runtime} materialized_blockers={materialized} other_blockers={other}')
PY
}
wait_vpn_runtime_settled() {
  for _ in $(seq 1 45); do
    if guest python3 /usr/local/lib/subyard-amnezia/runtime.py observe \
      | jq -e '(.ready and .running and .enabled) or ((.running | not) and (.enabled | not))' >/dev/null; then
      return
    fi
    sleep 2
  done
  die 'VPN runtime did not settle before shutdown retry'
}
capture_retry_down_state() {
  guest sh -ceu '
    systemctl show subyard-amnezia.service \
      --property=ActiveState --property=SubState --property=Result --property=ExecMainStatus
    if docker container inspect amnezia-awg2 \
      --format "container_status={{.State.Status}} running={{.State.Running}} exit_code={{.State.ExitCode}}"; then
      :
    else
      printf "container_status=absent\n"
    fi
  ' || true
}
recovery_step() {
  local label="$1" limit="$2" started=$SECONDS rc=0
  shift 2
  printf 'amnezia_recovery_mount_step=%s state=start limit_seconds=%s\n' "$label" "$limit" \
    | tee -a "$fixture/recovery.steps" >&2
  timeout --signal=TERM --kill-after=5 "$limit" "$@" || rc=$?
  printf 'amnezia_recovery_mount_step=%s state=end duration_seconds=%s exit=%s\n' \
    "$label" "$((SECONDS - started))" "$rc" | tee -a "$fixture/recovery.steps" >&2
  return "$rc"
}
case "$phase" in
  platform)
    [ ! -f "$SUBYARD_CONFIG_HOME/yards/vpn-e2e/config.env" ] || die 'expected a fresh VPN yard'
    "$YARD_BIN" -Y default config status
    "$YARD_BIN" migrate --check --json | jq -e '.outcome.status == "ready"' >/dev/null
    printf 'amnezia_platform_operator_ready=true installed_migration_ready=true\n'
    ;;
  bootstrap)
    [ ! -f "$SUBYARD_CONFIG_HOME/yards/vpn-e2e/config.env" ] || die 'expected a fresh VPN yard'
    python3 -B "$root/config/profiles/amnezia/tests/e2e/first-boot-observer.py" -- \
      "$YARD_BIN" -Y vpn-e2e init --profile amnezia --yes
    ;;
  init|init-isolated)
    if [ ! -f "$SUBYARD_CONFIG_HOME/yards/vpn-e2e/config.env" ]; then
      yard init --profile amnezia --yes
    else
      yard init --yes
    fi
    incus list yard-vpn-e2e --project subyard-vpn-e2e --format csv -c s \
      | grep -Fx >/dev/null STOPPED || die 'profile init did not restore stopped power intent'
    # The allocated owner has a private address; configure it through the product
    # while stopped, before an explicit up publishes the endpoint.
    route="$(ip -4 -j route get 1.1.1.1)"
    address="$(jq -r '.[0].prefsrc' <<<"$route")"
    interface="$(jq -r '.[0].dev' <<<"$route")"
    yard config set RESOURCE_VPN_IPV4 "$address" --scope yard --yes
    yard config set RESOURCE_VPN_INTERFACE "$interface" --scope yard --yes
    yard config set RESOURCE_AWG_PORT 51820 --scope yard --yes
    # The first init on this fresh host enabled isolation; the plain init
    # phase starts without it, so the isolation phase can turn it on.
    if [ "$phase" = init-isolated ]; then
      yard network isolation on --yes
    else
      yard network isolation off --yes
    fi
    yard start --yes
    # Hosted runners share Docker Hub's anonymous pull limit; the stock app's server
    # builds pull their base images, and every XRay settings save rebuilds with --pull.
    # shellcheck source=dev/e2e/lib-docker-mirror.sh
    . "$root/dev/e2e/lib-docker-mirror.sh"
    e2e_docker_mirror guest
    verify_resources
    verify_cpu_policy
    # Initialization and the first start publish no VPN route; each opens explicitly.
    for resource in awg xray; do
      yard "$resource" status | jq -e '(.ready or .network_enabled or .ingress) | not' >/dev/null \
        || die "first start published $resource without an explicit up"
    done
    incus query '/1.0/instances/yard-vpn-e2e?project=subyard-vpn-e2e' \
      | jq -e '.config | keys | map(select(startswith("user.subyard.startup."))) | length == 0' >/dev/null \
      || die 'initialization armed a startup bring-up'
    yard vpn-admin up --yes
    yard awg up --yes
    yard awg status | jq -e ".ready and .network_enabled and .ingress and (.vpn_installed | not)" >/dev/null
    status_started=$SECONDS
    status_output="$(yard status)"
    printf 'amnezia_status_probe_duration_seconds=%s\n' "$((SECONDS - status_started))"
    if ! grep -F 'Manage in AmneziaVPN: amnezia@' >/dev/null <<<"$status_output"; then
      # Report only the owned resources' bounded states, never their endpoints.
      awk '$1 == "amnezia" && ($2 == "awg" || $2 == "xray" || $2 == "vpn-admin") &&
           ($3 == "up" || $3 == "down" || $3 == "?") {
             printf "amnezia_status_resource=%s state=%s\n", $2, $3
           }' <<<"$status_output"
      die 'administrative status hint is missing'
    fi
    guest findmnt -n -o FSTYPE,SIZE /srv
    ;;
  published-init)
    # A VPN yard of the published release, configured as its release documented.
    [ ! -f "$SUBYARD_CONFIG_HOME/yards/vpn-e2e/config.env" ] || die 'expected a fresh VPN yard'
    yard init --profile amnezia --yes
    route="$(ip -4 -j route get 1.1.1.1)"
    yard config set RESOURCE_VPN_IPV4 "$(jq -r '.[0].prefsrc' <<<"$route")" --scope yard --yes
    yard config set RESOURCE_VPN_INTERFACE "$(jq -r '.[0].dev' <<<"$route")" --scope yard --yes
    port_setting=RESOURCE_AWG_PORT
    [ "$awg_resource" = awg ] || port_setting=RESOURCE_VPN_PORT
    yard config set "$port_setting" 51820 --scope yard --yes
    yard start --yes
    # shellcheck source=dev/e2e/lib-docker-mirror.sh
    . "$root/dev/e2e/lib-docker-mirror.sh"
    e2e_docker_mirror guest
    yard vpn-admin up --yes
    yard "$awg_resource" up --yes
    yard "$awg_resource" status | jq -e '.ready and .network_enabled and .ingress' >/dev/null \
      || die 'published release did not open the AmneziaWG route'
    ;;
  published-update)
    target="${2:-}"
    if [ -n "$target" ]; then
      "$YARD_BIN" update --version "$target" --yes
      printf '%s\n' "$target" > "$fixture/published-release"
      [ "$("$YARD_BIN" version)" = "yard $target" ] || die "published release $target is not active"
      ! grep -Eq '^RESOURCE_AWG_PORT=' "$SUBYARD_CONFIG_HOME/yards/vpn-e2e/config.env" \
        || die "published release $target already assigned RESOURCE_AWG_PORT"
      # Report, without requiring, how the published release sees the route it inherited.
      if yard security --require-live --quiet; then
        printf 'amnezia_published_security=%s result=pass\n' "$target"
      else
        printf 'amnezia_published_security=%s result=refused\n' "$target"
      fi
    else
      boot_before="$(guest cat /proc/sys/kernel/random/boot_id)"
      env YARD_RELEASE_BASE_URL="file://$root/.subyard-acceptance/release" \
        YARD_RELEASE_VERSION="$candidate_version" "$YARD_BIN" update --yes
      rm -f -- "$fixture/published-release"
      [ "$("$YARD_BIN" version)" = "yard $candidate_version" ] || die 'candidate is not active after update'
      # The update neither closes the route nor restarts the VPN VM.
      incus query '/1.0/instances/yard-vpn-e2e?project=subyard-vpn-e2e' \
        | jq -e '.devices["amnezia-vpn"] != null' >/dev/null || die 'update closed the AmneziaWG route'
      [ "$(guest cat /proc/sys/kernel/random/boot_id)" = "$boot_before" ] || die 'update restarted the VPN VM'
      awg_resource=awg
      definition="$SUBYARD_CONFIG_HOME/yards/vpn-e2e/config.env"
      grep -Eqx "RESOURCE_AWG_PORT='?51820'?" "$definition" || die 'update did not carry the AmneziaWG port'
      grep -Eqx "RESOURCE_VPN_PORT='?51820'?" "$definition" || die 'update removed the rollback port setting'
      # Server keys, clients, the route and security hold without an operator step.
      verify_enabled
      yard provision amnezia --yes
      verify_enabled
      printf 'amnezia_published_upgrade=pass\n'
    fi
    ;;
  admin-down|admin-down-check)
    repeat_admin_down
    [ "$phase" = admin-down-check ] || verify_enabled
    ;;
  admin-up)
    yard vpn-admin up --yes
    yard vpn-admin up --yes
    verify_enabled
    ;;
  native-baseline)
    signature > "$fixture/state.sha256"
    chmod 0600 "$fixture/state.sha256"
    verify_enabled
    guest df -B1 --output=size,used,avail /srv
    ;;
  up)
    before="$(signature)"
    yard awg up --yes
    yard awg up --yes
    [ "$(signature)" = "$before" ] || die 'repeat up changed VPN state'
    verify_enabled
    ;;
  repeat)
    before="$(signature)"
    yard init --profile amnezia --yes
    [ "$(signature)" = "$before" ] || die 'repeat reconciliation changed VPN state'
    yard awg status
    ;;
  resources)
    # Exercise a lower CPU count on an existing native server, then converge
    # through public init without changing RAM, state or desired power.
    before="$(signature)"
    yard config set LIMITS_CPU 1 --scope yard --yes
    yard init --yes
    [ "$(incus config get yard-vpn-e2e limits.cpu --project subyard-vpn-e2e)" = 1 ] \
      && [ "$(incus config get yard-vpn-e2e limits.memory --project subyard-vpn-e2e)" = 2GiB ] \
      && [ "$(guest getconf _NPROCESSORS_ONLN)" = 1 ] \
      && [ "$(signature)" = "$before" ] || die 'prior CPU limit did not preserve the native server'
    yard config set LIMITS_CPU 2 --scope yard --yes
    yard init --yes
    verify_enabled
    before_pid="$(incus query '/1.0/instances/yard-vpn-e2e/state?project=subyard-vpn-e2e' | jq -er '.pid | select(. > 0)')"
    yard init </dev/null
    verify_cpu_policy
    after_pid="$(incus query '/1.0/instances/yard-vpn-e2e/state?project=subyard-vpn-e2e' | jq -er '.pid | select(. > 0)')"
    [ "$after_pid" = "$before_pid" ] && [ "$(signature)" = "$before" ] \
      || die 'converged resource reconciliation restarted the VM or changed native state'
    printf 'amnezia_resources_existing_upgrade=true repeat_noop=true native_state_preserved=true\n'
    ;;
  priority-neutral|priority-high)
    weight=100
    [ "$phase" != priority-high ] || weight=1000
    yard config set VM_CPU_WEIGHT "$weight" --scope yard --yes
    yard init --yes
    verify_enabled
    prepare_work_yard
    ;;
  priority-start)
    weight="${2:-}"
    case "$weight" in 100|1000) ;; *) die 'invalid contention weight' ;; esac
    unit="subyard-amnezia-priority-$weight.service"
    [ "$(systemctl show "$unit" -p LoadState --value)" = not-found ] \
      || die 'CPU contention unit already exists'
    sudo -n systemd-run --no-block --unit="$unit" --property=Type=oneshot \
      --property=RemainAfterExit=yes --property=TimeoutStartSec=150 \
      /usr/bin/python3 "$root/config/profiles/amnezia/tests/e2e/cpu-priority.py" "$fixture" "$weight"
    ready=0
    for _ in $(seq 1 45); do
      if sudo -n test -f "$fixture/priority-$weight.ready"; then ready=1; break; fi
      [ "$(systemctl show "$unit" -p ActiveState --value)" != failed ] \
        || die 'CPU contention probe failed before readiness'
      sleep 1
    done
    [ "$ready" = 1 ] || die 'CPU contention probe did not become ready'
    ;;
  priority-finish)
    weight="${2:-}"
    case "$weight" in 100|1000) ;; *) die 'invalid contention weight' ;; esac
    unit="subyard-amnezia-priority-$weight.service"
    sudo -n install -o 0 -g 0 -m 0600 /dev/null "$fixture/priority-$weight.client-done"
    finished=0
    for _ in $(seq 1 90); do
      state="$(systemctl show "$unit" -p SubState --value)"
      [ "$state" != failed ] || die 'CPU contention probe failed'
      if [ "$state" = exited ]; then finished=1; break; fi
      sleep 1
    done
    [ "$finished" = 1 ] \
      && [ "$(systemctl show "$unit" -p Result --value)" = success ] \
      && [ "$(systemctl show "$unit" -p ExecMainStatus --value)" = 0 ] \
      || die 'CPU contention probe did not finish successfully'
    sudo -n systemctl stop "$unit"
    if [ "$weight" = 1000 ]; then
      sudo -n python3 - "$fixture" <<'PYPRIORITY'
import json
from pathlib import Path
import sys
root = Path(sys.argv[1])
normal, high = (json.loads((root / f'priority-{weight}.json').read_text()) for weight in (100, 1000))
normal_ratio = normal['vm_cpu_usec'] / normal['neighbor_cpu_usec']
high_ratio = high['vm_cpu_usec'] / high['neighbor_cpu_usec']
print(f'amnezia_cpu_priority_neutral_ratio={normal_ratio:.3f} high_ratio={high_ratio:.3f}')
assert high_ratio > normal_ratio * 1.5, 'VM CPU priority did not improve CPU share under contention'
PYPRIORITY
      verify_enabled
    fi
    ;;
  priority-guard)
    [ -f /run/subyard-e2e-lease.json ] || die 'allocated owner required for CPU ceiling check'
    [ "$(systemctl show incus.service -p CPUQuotaPerSecUSec --value)" = infinity ] \
      || die 'CPU ceiling fixture requires an initially unlimited Incus service'
    yard stop --yes
    trap 'sudo -n systemctl set-property --runtime incus.service CPUQuota= >/dev/null 2>&1 || true' EXIT
    sudo -n systemctl set-property --runtime incus.service CPUQuota=50%
    diagnostic="$fixture/priority-ceiling.log"
    install -m 0600 /dev/null "$diagnostic"
    if yard start --yes >"$diagnostic" 2>&1; then die 'VM startup bypassed the Incus CPU ceiling'; fi
    grep -Fq 'cpu.max' "$diagnostic" || die 'CPU ceiling refusal lost its primary diagnostic'
    incus list yard-vpn-e2e --project subyard-vpn-e2e --format csv -c s \
      | grep -Fx >/dev/null STOPPED || die 'rejected scheduling left the VM running'
    [ "$(incus config get yard-vpn-e2e user.subyard.desired_power --project subyard-vpn-e2e)" = stopped ] \
      || die 'rejected startup changed managed power intent'
    incus list yard-work-e2e --project subyard-work-e2e --format csv -c s \
      | grep -Fx >/dev/null RUNNING || die 'VM scheduling refusal stopped the ordinary yard'
    sudo -n systemctl set-property --runtime incus.service CPUQuota=
    [ "$(systemctl show incus.service -p CPUQuotaPerSecUSec --value)" = infinity ] \
      || die 'Incus CPU ceiling was not restored'
    trap - EXIT
    yard start --yes
    verify_enabled
    verify_cpu_policy
    printf 'amnezia_cpu_ceiling_refusal=true stopped_intent_preserved=true neighbor_preserved=true\n'
    ;;
  down)
    before="$(signature)"
    yard awg down --yes
    yard awg down --yes
    [ "$(signature)" = "$before" ] || die 'shutdown changed VPN state'
    yard awg status
    verify_disabled
    guest docker inspect --format '{{.State.Running}}' amnezia-awg2 | grep -Fx >/dev/null true || die 'network shutdown stopped the application-owned VPN'
    ;;
  recovery-agent-loss)
    # The transient unit runs inside the nested VPN VM. It makes the next
    # owner-side guest call unavailable without changing the outer yard.
    guest systemctl is-active --quiet incus-agent.service \
      || die 'nested VPN guest agent service is not active before fault injection'
    capture_release_readiness before-agent-loss
    agent_fragment="$(guest systemctl show incus-agent.service --property=FragmentPath --value)"
    case "$agent_fragment" in
      /run/systemd/system/*) agent_action=(/usr/bin/systemctl stop incus-agent.service) ;;
      *) agent_action=(/usr/bin/systemctl mask --runtime --now incus-agent.service) ;;
    esac
    guest systemd-run --unit=subyard-amnezia-e2e-agent-loss --on-active=1s \
      --timer-property=AccuracySec=1s \
      "${agent_action[@]}" >/dev/null
    agent_unavailable=0
    for _ in $(seq 1 20); do
      if ! guest true >/dev/null 2>&1; then
        agent_unavailable=1
        break
      fi
      sleep 1
    done
    if [ "$agent_unavailable" != 1 ]; then
      capture_agent_loss_state
      die 'nested VPN guest agent did not become unavailable'
    fi
    down_output="$fixture/recovery-agent-loss.down"
    install -m 0600 /dev/null "$down_output"
    printf 'amnezia_recovery_agent_step=lost-agent-down\n'
    if yard awg down --yes >"$down_output" 2>&1; then
      die 'VPN shutdown unexpectedly verified after nested guest agent loss'
    fi
    if ! grep -Fq 'guest shutdown is unverified' "$down_output"; then
      capture_release_readiness after-agent-loss-failure || true
      tail -n 20 "$down_output" >&2
      die 'VPN shutdown failed before reporting unverified guest cleanup'
    fi
    printf 'amnezia_recovery_agent_step=pending-ingress\n'
    verify_pending_ingress
    printf 'amnezia_recovery_agent_step=nested-restart\n'
    restart_vpn_guest
    printf 'amnezia_recovery_agent_step=state-after-restart\n'
    verify_state
    printf 'amnezia_recovery_agent_step=runtime-settled-after-restart\n'
    wait_vpn_runtime_settled
    printf 'amnezia_recovery_agent_step=verified-down\n'
    retry_down_output="$fixture/recovery-agent-loss.retry-down"
    install -m 0600 /dev/null "$retry_down_output"
    retry_started=$SECONDS
    if ! yard awg down --yes >"$retry_down_output" 2>&1; then
      printf 'amnezia_recovery_agent_retry_down_seconds=%s\n' "$((SECONDS - retry_started))" >&2
      tail -n 20 "$retry_down_output" >&2
      capture_retry_down_state >&2
      die 'VPN shutdown remained unverified after guest recovery'
    fi
    printf 'amnezia_recovery_agent_retry_down_seconds=%s\n' "$((SECONDS - retry_started))"
    printf 'amnezia_recovery_agent_step=disabled-verify\n'
    verify_disabled
    printf 'amnezia_recovery_agent_step=re-up\n'
    yard awg up --yes
    printf 'amnezia_recovery_agent_step=enabled-verify\n'
    verify_enabled
    ;;
  recovery-state-mount)
    install -m 0600 /dev/null "$fixture/recovery.steps"
    mount_down_output="$fixture/recovery-state-mount.down"
    install -m 0600 /dev/null "$mount_down_output"
    # The observed initial shutdown took 246 seconds; retain a 600-second ceiling.
    recovery_step initial-down 600 bash -c 'output=$1; shift; exec "$@" >"$output" 2>&1' _ \
      "$mount_down_output" "$YARD_BIN" -Y vpn-e2e awg down --yes
    recovery_step disabled-verify 600 bash "$root/config/profiles/amnezia/tests/e2e/owner.sh" verify-disabled
    recovery_step services-stop 120 incus exec yard-vpn-e2e --project subyard-vpn-e2e -- \
      systemctl stop subyard-amnezia.service docker.service docker.socket containerd.service >/dev/null
    recovery_step state-unmount 30 incus exec yard-vpn-e2e --project subyard-vpn-e2e -- sh -ceu '
      findmnt -n /srv >/dev/null
      umount /srv
      test ! -e /srv/amnezia
    '
    for operation in provision start; do
      rc=0
      recovery_step "unmounted-$operation" 30 bash -c 'exec "$@" >/dev/null 2>&1' _ \
        incus exec yard-vpn-e2e --project subyard-vpn-e2e -- \
        python3 /usr/local/lib/subyard-amnezia/runtime.py "$operation" || rc=$?
      [ "$rc" = 1 ] \
        || die 'runtime did not reject an unmounted state volume'
    done
    rc=0
    recovery_step unmounted-up 60 bash -c 'exec "$@" >/dev/null 2>&1' _ \
      "$YARD_BIN" -Y vpn-e2e awg up --yes || rc=$?
    [ "$rc" = 1 ] \
      || die 'VPN up did not reject an unmounted state volume'
    recovery_step root-state-absent 30 incus exec yard-vpn-e2e --project subyard-vpn-e2e -- \
      test ! -e /srv/amnezia
    recovery_step services-start 120 incus exec yard-vpn-e2e --project subyard-vpn-e2e -- \
      systemctl start containerd.service docker.service subyard-amnezia.service
    recovery_step state-mounted 30 incus exec yard-vpn-e2e --project subyard-vpn-e2e -- findmnt -n /srv >/dev/null
    recovery_step final-up 600 "$YARD_BIN" -Y vpn-e2e awg up --yes
    recovery_step enabled-verify 600 bash "$root/config/profiles/amnezia/tests/e2e/owner.sh" verify-enabled
    ;;
  restart-enabled)
    yard stop --yes
    yard start --yes
    verify_enabled
    verify_cpu_policy
    restart_vpn_guest
    # Direct Incus starts bypass product scheduling; public init restores it.
    yard init --yes
    verify_enabled
    verify_cpu_policy
    ;;
  xray-up)
    yard xray up --yes
    yard xray up --yes
    yard xray status
    ;;
  xray-enabled) verify_xray enabled ;;
  xray-down)
    yard xray down --yes
    yard xray down --yes
    verify_xray disabled
    ;;
  xray-restart)
    # An enabled XRay route is restored by start. The full lane's AmneziaWG client
    # probe afterwards shows that route kept too; the xray lane has no AmneziaWG baseline.
    yard stop --yes
    yard start --yes
    verify_xray enabled
    ;;
  restart-disabled)
    yard stop --yes
    yard start --yes
    yard init --yes
    yard provision amnezia --yes
    verify_disabled
    ;;
  verify-enabled) verify_enabled; verify_cpu_policy ;;
  verify-disabled) verify_disabled ;;
  isolation)
    yard network isolation on --yes
    verify_enabled
    ;;
  isolation-off)
    yard network isolation off --yes
    verify_enabled
    ;;
  deselect)
    if yard config set ENVIRONMENT_PROFILES '' --scope yard --yes; then
      die 'configuration allowed deselecting an enabled public resource'
    fi
    # Exercise recovery from an operator editing the owned settings directly.
    sed -i 's/^ENVIRONMENT_PROFILES=.*/ENVIRONMENT_PROFILES=/' \
      "$SUBYARD_CONFIG_HOME/yards/vpn-e2e/config.env"
    yard init --yes
    verify_deselected
    ;;
  reconcile-deselected)
    yard init --yes
    verify_deselected
    ;;
  reselect)
    yard config set ENVIRONMENT_PROFILES amnezia --scope yard --yes
    yard init --yes
    yard awg up --yes
    yard vpn-admin up --yes
    verify_enabled
    ;;
  work-stop)
    "$YARD_BIN" -Y work-e2e stop --yes
    verify_enabled
    guest docker stats --no-stream --format 'vpn_cpu={{.CPUPerc}} vpn_memory={{.MemUsage}}' amnezia-awg2
    ;;
  work-load)
    prepare_work_yard
    incus exec yard-work-e2e --project subyard-work-e2e -- \
      test ! -e /usr/local/lib/subyard-amnezia/runtime.py
    # A bounded neighbor workload; no priority or throughput guarantee is asserted.
    incus exec yard-work-e2e --project subyard-work-e2e -- sh -c \
      'cat > /tmp/subyard-neighbor-load.py' <<'PY'
import hashlib
import multiprocessing
import time
def load():
    pages = bytearray(64 * 1024 * 1024)
    pages[::4096] = b'x' * (len(pages) // 4096)
    block = b'x' * (1024 * 1024)
    end = time.monotonic() + 120
    while time.monotonic() < end:
        hashlib.sha256(block).digest()
if __name__ == '__main__':
    jobs = [multiprocessing.Process(target=load) for _ in range(3)]
    for job in jobs:
        job.start()
    for job in jobs:
        job.join()
PY
    incus exec yard-work-e2e --project subyard-work-e2e -- sh -c \
      'nohup python3 /tmp/subyard-neighbor-load.py >/tmp/subyard-neighbor-load.log 2>&1 </dev/null & echo $! >/run/subyard-neighbor-load.pid'
    incus exec yard-work-e2e --project subyard-work-e2e -- python3 - <<'PY'
from pathlib import Path
import time
leader = int(Path('/run/subyard-neighbor-load.pid').read_text())
for _ in range(30):
    children = Path(f'/proc/{leader}/task/{leader}/children').read_text().split()
    resident = []
    for child in children:
        status = Path(f'/proc/{int(child)}/status').read_text().splitlines()
        resident.extend(int(line.split()[1]) for line in status if line.startswith('VmRSS:'))
    if len(resident) == 3 and min(resident) >= 60 * 1024:
        print(f'neighbor_load_verified_workers=3 resident_kib={sum(resident)}')
        break
    time.sleep(0.5)
else:
    raise SystemExit('neighbor workload did not become resident')
PY
    verify_enabled
    printf 'neighbor_load_cpu_workers=3 memory_mib=192 duration_seconds=120\n'
    ;;
  host-firewall)
    # Stock setup_host_firewall.sh ends with a raw-table rule guarded by a kernel
    # version check. Record what native setup left, then apply that rule as root so
    # the remaining checks run with it beside the profile's own nftables policy.
    guest sh -ceu '
      kernel="$(uname -r)"
      rules="$(iptables -t raw -S PREROUTING)"
      present=0
      if printf "%s\n" "$rules" | grep >/dev/null -- "--comment cve-2026-98432"; then present=1; fi
      bare="$(printf "%s\n" "$rules" | grep -cFx -- "-A PREROUTING" || true)"
      admin_shell="$(getent passwd amnezia | cut -d: -f7)"
      if su -s /bin/sh amnezia -c "command -v iptables" >/dev/null 2>&1; then admin_path=1; else admin_path=0; fi
      nft list table inet subyard_amnezia >/dev/null
      printf "amnezia_host_firewall_native kernel=%s iptables=%s raw_prerouting_rules=%s cve_rule=%s bare_rules=%s admin_shell=%s admin_iptables_in_path=%s\n" \
        "${kernel%%-*}" "$(iptables -V | tr " " _)" "$(printf "%s\n" "$rules" | grep -c "^-A" || true)" \
        "$present" "$bare" "$admin_shell" "$admin_path"
      [ "$bare" = 0 ] || { printf "native setup inserted an unconditional raw rule\n" >&2; exit 1; }
      if [ "$present" = 0 ]; then
        iptables -t raw -I PREROUTING -p tcp -m u32 --u32 "0>>24&0xF=6:15" -j DROP -m comment --comment cve-2026-98432
        install -m 0600 /dev/null /run/subyard-amnezia-e2e-raw-rule
      fi
      iptables -t raw -C PREROUTING -p tcp -m u32 --u32 "0>>24&0xF=6:15" -j DROP -m comment --comment cve-2026-98432
    '
    verify_enabled
    ;;
  host-firewall-clear)
    verify_enabled
    guest sh -ceu '
      if [ -e /run/subyard-amnezia-e2e-raw-rule ]; then
        iptables -t raw -D PREROUTING -p tcp -m u32 --u32 "0>>24&0xF=6:15" -j DROP -m comment --comment cve-2026-98432
        rm -f /run/subyard-amnezia-e2e-raw-rule
      fi
      nft list table inet subyard_amnezia >/dev/null
    '
    ;;
  packages-stale)
    # Model a pending Docker release: step docker-ce and containerd.io back one
    # repository version so the stock app's dist-upgrade must restart both daemons.
    guest sh -ceu '
      export DEBIAN_FRONTEND=noninteractive
      apt-get update -qq
      previous() {
        installed="$(dpkg-query -W -f="\${Version}" "$1")"
        for version in $(apt-cache madison "$1" | awk "{print \$3}"); do
          if dpkg --compare-versions "$version" lt "$installed"; then printf "%s\n" "$version"; return; fi
        done
        printf "no earlier %s version is published\n" "$1" >&2
        return 1
      }
      docker_version="$(previous docker-ce)"
      containerd_version="$(previous containerd.io)"
      apt-get install -y -qq --allow-downgrades \
        "docker-ce=$docker_version" "containerd.io=$containerd_version" >/dev/null
      printf "amnezia_packages_stale docker_ce=%s containerd_io=%s\n" "$docker_version" "$containerd_version"
    '
    verify_enabled
    ;;
  packages-current)
    guest sh -ceu '
      for package in docker-ce containerd.io; do
        policy="$(LC_ALL=C apt-cache policy "$package")"
        installed="$(printf "%s\n" "$policy" | awk "/Installed:/ {print \$2}")"
        candidate="$(printf "%s\n" "$policy" | awk "/Candidate:/ {print \$2}")"
        [ -n "$installed" ] && [ "$installed" = "$candidate" ] \
          || { printf "%s was not upgraded by the native package update\n" "$package" >&2; exit 1; }
        printf "amnezia_packages_current package=%s version=%s\n" "$package" "$installed"
      done
      [ "$(dpkg --audit | wc -l)" = 0 ] || { printf "package database needs repair\n" >&2; exit 1; }
    '
    # The state signature, storage binds, firewall and ingress must survive both restarts.
    verify_enabled
    guest python3 /usr/local/lib/subyard-amnezia/runtime.py observe \
      | jq -e '.ready and .running and .enabled' >/dev/null || die 'native package update broke the VPN runtime'
    ;;
  *) die 'unknown acceptance phase' ;;
esac
printf 'amnezia_profile_phase=%s result=pass\n' "$phase"
