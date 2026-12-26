#!/usr/bin/env bash
# Published anchor yards with the core `kvm` device -> frozen candidate on one broker-owned
# disposable VM: a plain yard loses the device without a restart, and an android yard keeps a
# working /dev/kvm through its own yx-dev-kvm device.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=dev/e2e/lib-power-upgrade-contracts.sh
. "$ROOT/dev/e2e/lib-power-upgrade-contracts.sh"
IFS=$'\t' read -r OLD_VERSION OLD_INSTALLER_SHA256 OLD_BUNDLE_SHA256 _ < <(published_anchor)
if [ "${1:-}" = --preflight ]; then
  bash -n "$0"
  [ -n "$OLD_BUNDLE_SHA256" ]
  bash "$ROOT/tests/create-subyard-limits.sh"
  exit
fi
[ "${SUBYARD_E2E_VM:-}" = 1 ] || { printf 'operator-extras-upgrade: run through dev/agent-e2e.sh --vm 1\n' >&2; exit 2; }
[ -f "$ROOT/.subyard-acceptance/candidate.json" ] \
  || { printf 'operator-extras-upgrade: a frozen candidate bundle is required\n' >&2; exit 2; }
CANDIDATE_VERSION="$(jq -er '.version' "$ROOT/.subyard-acceptance/candidate.json")"
STATE="$(mktemp -d /var/tmp/subyard-operator-extras.XXXXXX)"
RUN_ID="${SUBYARD_E2E_RUN_ID:?broker lease required}"
printf '%s\n' "$RUN_ID" > "$STATE/.fixture-run"
name="extras-${STATE##*.}"
name="${name,,}"
project="subyard-$name" instance="yard-$name" launcher=''
# A second yard selects the shipped android profile, which declares YARD_DEVICES=kvm.
kvm_name="$name-k" kvm_project="subyard-$name-k" kvm_instance="yard-$name-k" kvm_created=0
device=yx-dev-kvm

die() { printf 'operator-extras-upgrade: %s\n' "$*" >&2; exit 2; }
pass() { printf 'PASS: %s\n' "$*"; }
incus() { sudo -n /usr/bin/incus "$@"; }
owner() {
  local command
  command=$(python3 -c 'import shlex,sys; print(shlex.join(sys.argv[1:]))' "$@")
  sg incus-admin -c "exec $command"
}
yard() { owner "$launcher" -Y "$name" "$@"; }
# Presence is decided only from a device list that was read; a failed read stops the lane.
attached_to() { # <instance> <project> <device>
  local devices
  devices="$(incus query "/1.0/instances/$1?project=$2" | jq -r '.devices | keys[]')" \
    || die "cannot read the device list of $1"
  grep -Fxq "$3" <<<"$devices"
}
boot_id() { incus exec "${1:-$instance}" --project "${2:-$project}" -- cat /proc/sys/kernel/random/boot_id; }
cleanup() {
  local original=$? cleanup_exit=0
  trap - EXIT
  set +e
  if [ "$original" != 0 ]; then
    for log in "$STATE"/*.log; do
      [ -f "$log" ] || continue
      printf '%s (last 30 lines):\n' "${log##*/}"
      tail -n 30 "$log"
    done
  fi
  if [ -n "$launcher" ]; then
    # Keep the shared platform: another registered yard stops teardown at this yard.
    install -d -m 0700 "$SUBYARD_CONFIG_HOME/yards/platform-sentinel"
    printf 'SSH_PORT=64996\n' > "$SUBYARD_CONFIG_HOME/yards/platform-sentinel/config.env"
    chmod 0600 "$SUBYARD_CONFIG_HOME/yards/platform-sentinel/config.env"
    if [ "$kvm_created" = 1 ]; then
      owner "$launcher" -Y "$kvm_name" teardown --yes || cleanup_exit=3
      if incus project show "$kvm_project" >/dev/null 2>&1; then cleanup_exit=3; fi
    fi
    yard teardown --yes || cleanup_exit=3
    if incus project show "$project" >/dev/null 2>&1; then cleanup_exit=3; fi
  fi
  if [ "$cleanup_exit" = 0 ] && [ ! -L "$STATE" ] && [ "$(cat "$STATE/.fixture-run")" = "$RUN_ID" ]; then
    sudo -n find "$STATE" -depth -delete || cleanup_exit=3
  fi
  printf 'operator-extras-upgrade: original_exit=%s cleanup_exit=%s\n' "$original" "$cleanup_exit"
  [ "$original" != 0 ] || original=$cleanup_exit
  exit "$original"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

sudo -n true || die 'passwordless sudo is required on the disposable VM'
[ -c /dev/kvm ] || die 'the VM has no /dev/kvm for the published core device'
bash "$ROOT/dev/e2e/p0-guest.sh" fixture-platform "$(date +%s)"
export SUBYARD_OPERATOR_HOME="$STATE/home" SUBYARD_CONFIG_HOME="$STATE/config" SUBYARD_HOME="$STATE/data"
export YARD_RUNTIME_ROOT="$STATE/runtime" SUBYARD_KEYS_SYSTEMD_SKIP_ENABLE=1 MIN_DISK_GIB=1
export STORAGE_PATH
STORAGE_PATH="$(incus storage get default source)"
install -d -m 0700 "$SUBYARD_OPERATOR_HOME" "$SUBYARD_CONFIG_HOME" "$SUBYARD_HOME"

# Exact published runtime, installed through its own public installer.
curl -fsSL --proto '=https' --tlsv1.2 --retry 3 --retry-all-errors --retry-delay 2 --connect-timeout 20 --max-time 300 \
  "https://github.com/Subyard/Subyard/releases/download/v$OLD_VERSION/subyard-install.sh" -o "$STATE/subyard-install.sh"
[ "$(sha256sum "$STATE/subyard-install.sh" | awk '{print $1}')" = "$OLD_INSTALLER_SHA256" ] \
  || die 'published installer checksum changed'
owner env YARD_RELEASE_VERSION="$OLD_VERSION" YARD_RELEASE_CACHE="$STATE/releases" YARD_BIN_DIR="$STATE/bin" \
  YARD_SHELL_RC="$STATE/bashrc" YARD_LOGIN_RC="$STATE/profile" \
  bash "$STATE/subyard-install.sh" --version "$OLD_VERSION" --yes >"$STATE/install.log" 2>&1 \
  || die 'published install failed'
archive="$(find "$STATE/releases" -name "subyard-$OLD_VERSION-linux-amd64.tar.gz" -type f -print -quit)"
[ -n "$archive" ] && [ "$(sha256sum "$archive" | awk '{print $1}')" = "$OLD_BUNDLE_SHA256" ] \
  || die 'published runtime archive checksum changed'
launcher="$STATE/bin/yard"
[ "$(owner "$launcher" --version)" = "yard $OLD_VERSION" ] || die 'published runtime is not active'

install -d -m 0700 "$SUBYARD_CONFIG_HOME/yards/$name"
port=$((36000 + $$ % 10000))
cat > "$SUBYARD_CONFIG_HOME/yards/$name/config.env" <<EOF
SSH_PORT=$port
YARD_KIND=container
YARD_IMAGE=images:debian/13/cloud
YARD_IMAGE_FALLBACK=images:debian/13/cloud
CODING_TOOL_INTEGRATIONS=
ENVIRONMENT_PROFILES=git-fetch
DEV_USER=dev
DEV_UID=1001
HOST_BASE=$STATE/host
RESTRICTED_DISK_PATHS=$STATE/host
FORWARD_SSH_AGENT=0
LIMITS_CPU=1
LIMITS_MEMORY=1GiB
EOF
chmod 0600 "$SUBYARD_CONFIG_HOME/yards/$name/config.env"
yard init --yes >"$STATE/published-init.log" 2>&1 || die 'published init failed'
yard start --yes >"$STATE/published-start.log" 2>&1 || die 'published start failed'
install -d -m 0700 "$SUBYARD_CONFIG_HOME/yards/$kvm_name"
sed -e "s/^SSH_PORT=.*/SSH_PORT=$((port + 1))/" -e 's/^ENVIRONMENT_PROFILES=.*/ENVIRONMENT_PROFILES=android/' \
  "$SUBYARD_CONFIG_HOME/yards/$name/config.env" > "$SUBYARD_CONFIG_HOME/yards/$kvm_name/config.env"
chmod 0600 "$SUBYARD_CONFIG_HOME/yards/$kvm_name/config.env"
kvm_created=1
owner "$launcher" -Y "$kvm_name" init --yes >"$STATE/published-kvm-init.log" 2>&1 || die 'published android yard init failed'
owner "$launcher" -Y "$kvm_name" start --yes >"$STATE/published-kvm-start.log" 2>&1 || die 'published android yard start failed'
attached_to "$kvm_instance" "$kvm_project" kvm || die "published $OLD_VERSION did not attach kvm to the android yard"
attached_to "$kvm_instance" "$kvm_project" "$device" || die "published $OLD_VERSION did not attach $device to the android yard"
attached_to "$instance" "$project" kvm || die "published $OLD_VERSION did not attach kvm to the plain yard"
pass "published $OLD_VERSION attached its core kvm device to both yards"

owner env YARD_RELEASE_BASE_URL="file://$ROOT/.subyard-acceptance/release" \
  "$launcher" update --version "$CANDIDATE_VERSION" --yes >"$STATE/update.log" 2>&1 \
  || die 'candidate update failed'
[ "$(owner "$launcher" version)" = "yard $CANDIDATE_VERSION" ] || die 'candidate is not active'
pass "updated to $CANDIDATE_VERSION"

boot="$(boot_id)" || die 'cannot read the yard boot identity'
yard init --yes >"$STATE/init.log" 2>&1 || die 'plain yard init failed'
! attached_to "$instance" "$project" kvm || die 'init did not detach the core kvm device'
incus exec "$instance" --project "$project" -- sh -c '! test -e /dev/kvm' || die 'the yard still has /dev/kvm'
[ "$(boot_id)" = "$boot" ] || die 'init restarted the yard to detach /dev/kvm'
pass 'init detached the core kvm device live; the plain yard has no /dev/kvm'

# A yard whose selected profile declares YARD_DEVICES=kvm loses only the core device and
# keeps a working /dev/kvm through its own profile device, without a restart.
boot="$(boot_id "$kvm_instance" "$kvm_project")" || die 'cannot read the android yard boot identity'
owner "$launcher" -Y "$kvm_name" init --yes >"$STATE/kvm-init.log" 2>&1 || die 'android yard init failed'
! attached_to "$kvm_instance" "$kvm_project" kvm || die 'init kept the core kvm device of the android yard'
attached_to "$kvm_instance" "$kvm_project" "$device" || die "init detached the declared $device"
incus exec "$kvm_instance" --project "$kvm_project" -- sh -c 'test -c /dev/kvm && exec 3<>/dev/kvm' \
  || die 'the android yard cannot open /dev/kvm'
[ "$(boot_id "$kvm_instance" "$kvm_project")" = "$boot" ] || die 'init restarted the android yard'
pass "init detached the core kvm device live; the android yard opens /dev/kvm through $device"
