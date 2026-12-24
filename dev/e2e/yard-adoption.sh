#!/usr/bin/env bash
# Seed only marker-owned disposable yards; install and exercise the current candidate.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
if [ "${1:-}" = --preflight ]; then
  for command in go python3 bash; do command -v "$command" >/dev/null; done
  bash -n "$0"
  go test ./internal/cli ./internal/adapters/incusclient ./internal/config ./internal/adapters/testvmsruntime \
    -run 'TestYardAdoption|TestPlainInitRegisters|TestLegacyRecord|TestHostMemoryRecoverableStatesConverge|TestProjectAdoption|TestTeardownInventoryProves|TestRemovePersistentFileSnapshot|TestFullTeardownClassifiesNativeOwnership' -count=1
  exit
fi
RUN_ID="${SUBYARD_E2E_RUN_ID:?run through dev/agent-e2e.sh}"
[ "${SUBYARD_E2E_VM:-}" = 1 ] || exit 2
[ -f "$ROOT/.subyard-acceptance/candidate.json" ] || exit 2
STATE="$(mktemp -d /var/tmp/subyard-adoption.XXXXXX)"
printf '%s\n' "$RUN_ID" > "$STATE/.fixture-run"
NAMES=()
fixture_pool='' fixture_bridge=''
launcher=''
telemetry_profile="${SUBYARD_E2E_ADOPTION_HOST_MEMORY_PROFILE:-}"
die() { printf 'yard-adoption: %s\n' "$*" >&2; exit 1; }
incus() { sudo -n /usr/bin/incus "$@"; }
native_owner() {
  local command
  command=$(python3 -c 'import shlex,sys; print(shlex.join(sys.argv[1:]))' "$@") || return
  sg incus-admin -c "exec $command"
}
yard() { native_owner "$launcher" -Y "$name" "$@"; }
guest() { incus exec "$instance" --project "$project" -- "$@"; }
use_installation() { # state directory, launcher directory
  export SUBYARD_OPERATOR_HOME="$1/home" SUBYARD_CONFIG_HOME="$1/config" SUBYARD_HOME="$1/data" YARD_RUNTIME_ROOT="$2/runtime"
  install -d -m 0700 "$SUBYARD_OPERATOR_HOME" "$SUBYARD_CONFIG_HOME" "$SUBYARD_HOME"
  persist_storage_path "$default_storage_path"
}
write_yard_config() { # port kind profiles
  install -d -m 0700 "$SUBYARD_CONFIG_HOME/yards/$name"
  cat > "$SUBYARD_CONFIG_HOME/yards/$name/config.env" <<EOF
SSH_PORT=$1
YARD_KIND=$2
YARD_IMAGE=images:debian/13/cloud
YARD_IMAGE_FALLBACK=images:debian/13/cloud
CODING_TOOL_INTEGRATIONS=
ENVIRONMENT_PROFILES=$3
DEV_USER=dev
DEV_UID=1001
HOST_BASE=$STATE/host-$kind
RESTRICTED_DISK_PATHS=$STATE/host-$kind
FORWARD_SSH_AGENT=0
LIMITS_CPU=1
LIMITS_MEMORY=1GiB
EOF
  chmod 0600 "$SUBYARD_CONFIG_HOME/yards/$name/config.env"
}
# Model the unmarked native boundary without claiming an authenticated old release.
unmark_project() {
  local seed
  seed="$(incus query "/1.0/projects/$project" | jq -c '{description,config:(.config|with_entries(select(.key|startswith("user.subyard.")|not)))}')"
  incus query --request PUT "/1.0/projects/$project" --data "$seed" >/dev/null
}
# The last release with init --continue-legacy writes a real continuation record;
# the candidate's plain init registers that yard and removes the record.
legacy_record_conversion() {
  local version=0.41.0 base="$STATE/legacy" kind=legacy installer_sha256 bundle_sha256 candidate image record uuid
  IFS=$'\t' read -r installer_sha256 bundle_sha256 < <(awk -F '\t' -v version="$version" '$1 == version {print $2 "\t" $3}' \
    "$ROOT/dev/e2e/published-upgrade-baselines.tsv") \
    || die "published-upgrade-baselines.tsv has no pin of $version, the last release that writes continuation records; keep the row or retire this segment"
  use_installation "$base" "$base"
  export YARD_BIN_DIR="$base/bin" YARD_SHELL_RC="$base/bashrc" YARD_LOGIN_RC="$base/profile" YARD_RELEASE_CACHE="$base/releases"
  curl -fsSL --proto '=https' --tlsv1.2 --retry 5 --retry-delay 5 --connect-timeout 15 --max-time 180 \
    "https://github.com/Subyard/Subyard/releases/download/v$version/subyard-install.sh" -o "$base/subyard-install.sh"
  [ "$(sha256sum "$base/subyard-install.sh" | cut -d' ' -f1)" = "$installer_sha256" ] || die 'published installer checksum changed'
  native_owner bash "$base/subyard-install.sh" --version "$version" --yes
  [ "$(readlink "$YARD_RUNTIME_ROOT/current")" = "releases/$version-${bundle_sha256:0:12}" ] || die 'published runtime differs from its pin'
  launcher="$YARD_BIN_DIR/yard"
  name="${STATE##*.}"
  name="legacy-${name,,}"
  project="subyard-$name" instance="yard-$name"
  record="$SUBYARD_CONFIG_HOME/ownership/legacy-continuations/$name.json"
  write_yard_config $((25000 + $$ % 10000)) container ''
  NAMES+=("$name")
  yard init --yes
  uuid="$(incus config get "$instance" volatile.uuid --project "$project")"
  # Continuation refused a project that still held the cached base image.
  for image in $(incus image list --project "$project" -f json | jq -r '.[].fingerprint'); do
    incus image delete "$image" --project "$project"
  done
  unmark_project
  yard init --continue-legacy --yes
  [ -f "$record" ] || die 'published release wrote no continuation record'
  candidate="$(jq -er .version "$ROOT/.subyard-acceptance/candidate.json")"
  YARD_RELEASE_BASE_URL="file://$ROOT/.subyard-acceptance/release" native_owner "$launcher" update --version "$candidate" --yes
  if yard teardown --full --yes > "$STATE/legacy-teardown.log" 2>&1; then die 'full removal accepted an unregistered recorded project'; fi
  grep -Fq "run yard -Y $name init to register it" "$STATE/legacy-teardown.log" \
    || { tail -n 20 "$STATE/legacy-teardown.log" >&2; die 'full removal refusal lacks its next step'; }
  if ! incus info "$instance" --project "$project" >/dev/null || [ ! -f "$record" ]; then die 'refused full removal changed the yard'; fi
  yard init --yes
  [ "$(incus project get "$project" user.subyard.installation)" = adopted-v1 ] || die 'plain init did not register the recorded yard'
  [ "$(incus config get "$instance" volatile.uuid --project "$project")" = "$uuid" ] || die 'conversion replaced instance'
  if [ -e "$record" ] || [ -L "$record" ]; then die 'conversion kept the continuation record'; fi
  yard teardown --full --yes
  ! incus project show "$project" >/dev/null 2>&1 || die 'full removal left the converted project'
  launcher=''
  unset 'NAMES[-1]' YARD_BIN_DIR YARD_SHELL_RC YARD_LOGIN_RC YARD_RELEASE_CACHE
  printf 'evidence: legacy_record_conversion=PASS baseline=%s seconds=%s\n' "$version" "$((SECONDS - started))"
}
persist_storage_path() {
  python3 - "$SUBYARD_CONFIG_HOME/config.env" "$1" <<'PY'
import os,shlex,sys
fd=os.open(sys.argv[1],os.O_WRONLY|os.O_CREAT|os.O_TRUNC|os.O_NOFOLLOW,0o600)
with os.fdopen(fd,"w") as f:
 os.fchmod(f.fileno(),0o600)
 f.write("STORAGE_PATH="+shlex.quote(sys.argv[2])+"\n")
PY
}
prepare_operator_user_bus() {
  local operator uid binding
  operator="$(id -un)" uid="$(id -u)"
  binding="${SUBYARD_USER:-${SUDO_USER:-$operator}}"
  [ "$(id -u "$binding")" = "$uid" ] || die 'fixture inherited a different teardown operator'
  if [ ! -S "/run/user/$uid/bus" ]; then
    if systemctl is-active --quiet "user@$uid.service"; then
      die 'operator user manager is active without its bus'
    fi
    sudo -n systemctl start "user@$uid.service"
  fi
  [ -S "/run/user/$uid/bus" ] || die 'operator user bus did not start'
  env XDG_RUNTIME_DIR="/run/user/$uid" DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/$uid/bus" \
    systemctl --user show-environment >/dev/null || die 'operator user bus is unavailable for producer cleanup'
}
cleanup() {
  local original=$? cleanup_exit=0 name
  trap - EXIT
  set +e
  if [ -n "$launcher" ]; then
    install -d -m 0700 "$SUBYARD_CONFIG_HOME/yards/platform-sentinel"
    printf 'SSH_PORT=64998\n' > "$SUBYARD_CONFIG_HOME/yards/platform-sentinel/config.env"
    chmod 0600 "$SUBYARD_CONFIG_HOME/yards/platform-sentinel/config.env"
    for name in "${NAMES[@]}"; do
      yard teardown --yes || cleanup_exit=3
      if incus project show "subyard-$name" >/dev/null 2>&1; then cleanup_exit=3; fi
    done
  fi
  if [ -n "$fixture_bridge" ]; then incus network delete "$fixture_bridge" || cleanup_exit=3; fi
  if [ -n "$fixture_pool" ]; then incus storage delete "$fixture_pool" || cleanup_exit=3; fi
  if [ "$cleanup_exit" = 0 ] && [ ! -L "$STATE" ] && [ "$(cat "$STATE/.fixture-run" 2>/dev/null)" = "$RUN_ID" ]; then
    sudo -n find "$STATE" -depth -delete || cleanup_exit=3
  fi
  printf 'yard-adoption: original_exit=%s cleanup_exit=%s\n' "$original" "$cleanup_exit"
  [ "$original" != 0 ] || original=$cleanup_exit
  exit "$original"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP
for command in incus jq sudo sg python3 systemctl curl; do command -v "$command" >/dev/null || die "$command is required"; done
sudo -n true || die 'disposable VM requires passwordless root helpers'
prepare_operator_user_bus
bash "$ROOT/dev/e2e/p0-guest.sh" fixture-platform "$(date +%s)"
export SUBYARD_KEYS_SYSTEMD_SKIP_ENABLE=1 MIN_DISK_GIB=1
default_storage_path="$(incus storage get default source)"
unset STORAGE_PATH
started=$SECONDS
legacy_record_conversion
use_installation "$STATE" "$STATE/candidate"
launcher="$(native_owner bash -c '
  set -euo pipefail
  . "$1/tests/helpers/release-candidate.sh"
  engine=$(release_candidate_prepare "$1")
  "$engine" config status --all-local >/dev/null
  release_candidate_install "$1" "$2"
' _ "$ROOT" "$STATE/candidate")"
if [ -n "$telemetry_profile" ]; then
  [[ "$telemetry_profile" =~ ^[a-z][a-z0-9-]*$ ]] || die 'unsafe synthetic telemetry profile name'
  expected_engine="${SUBYARD_E2E_ADOPTION_ENGINE_SHA256:?set the ordinary candidate engine checksum for the synthetic-profile run}"
  [[ "$expected_engine" =~ ^[0-9a-f]{64}$ ]] || die 'invalid ordinary candidate engine checksum'
  [ "$(sha256sum "$YARD_RUNTIME_ROOT/current/bin/yard-engine" | cut -d' ' -f1)" = "$expected_engine" ] || die 'synthetic-profile engine differs from ordinary candidate'
  printf 'evidence: synthetic_host_memory_profile=%s engine_sha256=%s\n' "$telemetry_profile" "$expected_engine"
fi
for kind in container vm; do
  suffix="${STATE##*.}"
  name="adopt-$kind-${suffix,,}"
  project="subyard-$name" instance="yard-$name"
  ! incus project show "$project" >/dev/null 2>&1 || die 'fixture project already exists'
  port=$((35000 + $$ % 10000))
  [ "$kind" != vm ] || port=$((port + 1))
  fixture_profiles=''
  [ "$kind" != container ] || fixture_profiles="$telemetry_profile"
  write_yard_config "$port" "$kind" "$fixture_profiles"
  if [ "$kind" = vm ]; then
    pool_target="adopt-${suffix,,}" bridge_target="ad-${suffix,,}"
    ! incus storage show "$pool_target" >/dev/null 2>&1 || die 'fixture pool already exists'
    ! incus network show "$bridge_target" >/dev/null 2>&1 || die 'fixture bridge already exists'
    install -d -m 0700 "$STATE/storage-vm"
    incus storage create "$pool_target" dir source="$STATE/storage-vm"
    fixture_pool=$pool_target
    incus network create "$bridge_target" ipv4.address=auto ipv6.address=none
    fixture_bridge=$bridge_target
    # Storage backing paths are host settings, never per-yard scalar overrides.
    persist_storage_path "$STATE/storage-vm"
    cat >> "$SUBYARD_CONFIG_HOME/yards/$name/config.env" <<EOF
SRV_POOL=$fixture_pool
INCUS_BRIDGE=$fixture_bridge
EOF
  fi
  NAMES+=("$name")
  yard init --yes
  yard start --yes
  guest sh -eu -c 'printf preserved > /srv/adoption-sentinel'
  if [ "$kind" = container ]; then
    # Use the supported project command to establish registry and native identity.
    # A registered bind must survive adoption without device or workload changes.
    bind_source="$STATE/bind-$kind"
    install -d -m 0755 "$bind_source"
    printf preserved > "$bind_source/bind-sentinel"
    # The fixture deliberately uses DEV_UID=1001, independent of the VM
    # operator. A shifted bind must expose a developer-owned source for the
    # ordinary init metadata contract; a foreign source is correctly refused.
    sudo -n chown 1001:1001 "$bind_source" "$bind_source/bind-sentinel"
    yard bind "$bind_source" --yes
    [ "$(guest stat -c '%u:%g' "/srv/workspaces/bind-$kind/src")" = 1001:1001 ] || die 'fixture bind source does not belong to configured developer'
    bind_before="$(incus query "/1.0/instances/$instance?project=$project" | jq -cS '.devices | with_entries(select(.key|startswith("ws-")))')"
    [ "$bind_before" != '{}' ] || die 'supported bind did not create a workspace device'
  fi
  uuid="$(incus config get "$instance" volatile.uuid --project "$project")"
  pid="$(incus query "/1.0/instances/$instance/state?project=$project" | jq -r .pid)"
  if [ "$kind" = container ] && [ -n "$telemetry_profile" ]; then
    # Seed native absence without changing the approved profile selection or
    # guest facts. Adoption leaves it absent; ordinary init owns hotplug repair.
    incus query "/1.0/instances/$instance?project=$project" | jq -e '.config["user.subyard.host_memory"] == "v1" and .devices["subyard-host-memory"] == {type:"disk",source:"/proc/meminfo",path:"/var/lib/subyard/host-meminfo",readonly:"true"}' >/dev/null || die 'telemetry fixture does not have the managed device'
    incus config device remove "$instance" subyard-host-memory --project "$project"
    incus config unset "$instance" user.subyard.host_memory --project "$project"
    incus query "/1.0/instances/$instance?project=$project" | jq -e '(.config | has("user.subyard.host_memory") | not) and (.devices | has("subyard-host-memory") | not)' >/dev/null || die 'telemetry fixture was not initially absent'
  fi
  unmark_project
  if yard init --yes > "$STATE/plain-$kind.log" 2>&1; then die 'plain init silently adopted project'; fi
  yard init --adopt --yes
  [ "$(incus config get "$instance" volatile.uuid --project "$project")" = "$uuid" ] || die 'adoption replaced instance'
  [ "$(incus query "/1.0/instances/$instance/state?project=$project" | jq -r .pid)" = "$pid" ] || die 'adoption restarted running workload'
  [ "$(guest cat /srv/adoption-sentinel)" = preserved ] || die 'adoption lost disk data'
  if [ "$kind" = container ]; then
    [ "$(incus query "/1.0/instances/$instance?project=$project" | jq -cS '.devices | with_entries(select(.key|startswith("ws-")))')" = "$bind_before" ] || die 'adoption changed registered bind devices'
    [ "$(guest cat "/srv/workspaces/bind-$kind/src/bind-sentinel")" = preserved ] || die 'adoption lost bound project data'
  fi
  [ "$(incus project get "$project" user.subyard.installation)" = adopted-v1 ] || die 'missing versioned adoption provenance'
  if [ "$kind" = container ] && [ -n "$telemetry_profile" ]; then
    incus query "/1.0/instances/$instance?project=$project" | jq -e '.config["user.subyard.host_memory"] == "v1" and .devices["subyard-host-memory"] == {type:"disk",source:"/proc/meminfo",path:"/var/lib/subyard/host-meminfo",readonly:"true"}' >/dev/null || die 'combined adoption did not reconcile telemetry'
    guest cat /var/lib/subyard/host-meminfo >/dev/null || die 'reconciled telemetry is unreadable'
    printf 'evidence: synthetic_profile_absent_telemetry_combined_adoption_init=PASS\n'
  fi
  # Repeating the same command resumes ordinary management idempotently.
  yard init --adopt --yes
  [ "$(incus project get "$project" user.subyard.installation)" = adopted-v1 ] || die 'repeat adoption erased provenance'
  [ "$(incus config get "$instance" volatile.uuid --project "$project")" = "$uuid" ] || die 'repeat adoption replaced instance'
  [ "$(incus query "/1.0/instances/$instance/state?project=$project" | jq -r .pid)" = "$pid" ] || die 'repeat adoption restarted converged workload'
  yard stop --yes
  yard init --adopt --yes
  [ "$(incus config get "$instance" user.subyard.desired_power --project "$project")" = stopped ] || die 'adoption changed desired stopped state'
  [ "$(incus query "/1.0/instances/$instance/state?project=$project" | jq -r .status)" = Stopped ] || die 'adoption started stopped yard'
  printf 'evidence: %s combined_adoption_init_identity_data_power_and_repeat=PASS\n' "$kind"
  if [ "$kind" = vm ]; then
    # Erase only this marker-owned fixture's modern host creation receipt to
    # model an unrecorded historical namespace; retain its data as the oracle.
    printf preserved | sudo -n tee "$STATE/host-vm/backups/adoption-sentinel" >/dev/null
    python3 - "$SUBYARD_HOME" "$STATE/host-vm" <<'PY'
import hashlib,json,os,sys
path=sys.argv[1]+"/ownership/host-paths/"+hashlib.sha256(sys.argv[2].encode()).hexdigest()+".json"
if os.path.exists(path):
 with open(path) as f: record=json.load(f)
 assert record['root']==sys.argv[2]
 os.unlink(path)
PY
    # No foreign consumer or platform sentinel refers to these resources.
    [ "$(incus query "/1.0/storage-pools/$fixture_pool" | jq '[.used_by[]? | select(contains("project=")) | select(contains("project=" + $p)|not)] | length' --arg p "$project")" = 0 ] || die 'foreign fixture pool consumer'
    yard teardown --full --yes
    [ "$(sudo -n cat "$STATE/host-vm/backups/adoption-sentinel")" = preserved ] || die 'full removal deleted unrecorded adopted host data'
    incus storage show "$fixture_pool" >/dev/null || die 'full removal inferred pool creation ownership'
    incus network show "$fixture_bridge" >/dev/null || die 'full removal inferred bridge creation ownership'
    ! incus project show "$project" >/dev/null 2>&1 || die 'full removal left adopted project'
    printf 'evidence: adopted_full_removal_preserves_unowned_pool_bridge_and_host_namespace=PASS\n'
    launcher=''
  else
    yard teardown --yes
  fi
  unset 'NAMES[-1]'
done
