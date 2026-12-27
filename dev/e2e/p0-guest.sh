#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
MODE="${1:-}"
TOKEN="${2:-}"
PEER_IP="${3:-}"
PEER_PUBLIC_KEY="${4:-}"
PEER_HOST_KEY="${5:-}"
# shellcheck source=dev/e2e/lib-p0-capacity.sh
. "$ROOT/dev/e2e/lib-p0-capacity.sh"
# shellcheck source=dev/e2e/lib-p0-init-retry.sh
. "$ROOT/dev/e2e/lib-p0-init-retry.sh"
# shellcheck source=dev/e2e/lib-p0-incus-image.sh
. "$ROOT/dev/e2e/lib-p0-incus-image.sh"
p0_capacity_init "$TOKEN"

PEER_ROOT="/tmp/subyard-p0-peer-$TOKEN"
PEER_STATE_ROOT="$P0_CAPACITY_STATE_ROOT/peer"
PEER_DATA_ROOT="$PEER_STATE_ROOT/subyard"
PEER_HOST_BASE="$PEER_STATE_ROOT/host-data"
PEER_KEYS_ROOT="$PEER_STATE_ROOT/keys"
PEER_KEYS_TOOLS="$PEER_STATE_ROOT/tools"
PEER_KEYS_SYSTEMD_DIR="$PEER_STATE_ROOT/key-units"
PEER_KEYS_CONSUMER_ROOT="$PEER_STATE_ROOT/consumer"
MARKER="subyard-p0-$TOKEN"
PEER_INCUS_MARKER="$PEER_STATE_ROOT/.subyard-p0-incus-init"
PEER_INCUS_POOL="subyard-p0-$TOKEN"
P0_INCUS_APPARMOR_DROPIN="${P0_E2E_INCUS_APPARMOR_DROPIN:-/etc/systemd/system/incus.service.d/subyard-p0-e2e.conf}"
OWNER_ROOT="$P0_CAPACITY_STATE_ROOT/owner"
OWNER_DATA_ROOT="$OWNER_ROOT/subyard"
OWNER_CONFIG_HOME="$OWNER_ROOT/config"
OWNER_YARD_DIR="$OWNER_CONFIG_HOME/yards"
OWNER_TEST_VMS_SINK="/usr/local/libexec/subyard/subyard-p0-$TOKEN-test-vms-host-sink"
OWNER_TEST_VMS_SINK_SERVICE_NAME="subyard-p0-$TOKEN-test-vms-host-sink.service"
OWNER_TEST_VMS_SINK_SERVICE="/etc/systemd/system/$OWNER_TEST_VMS_SINK_SERVICE_NAME"
OWNER_TEST_VMS_SINK_TIMER_NAME="subyard-p0-$TOKEN-test-vms-host-sink.timer"
OWNER_TEST_VMS_SINK_TIMER="/etc/systemd/system/$OWNER_TEST_VMS_SINK_TIMER_NAME"
OWNER_TEST_VMS_SINK_TIMER_TEMPLATE="$ROOT/config/systemd/subyard-test-vms-host-sink.timer.in"
p0_release_versions() {
  # The declaration is sorted by SemVer. Use the next patch so every
  # synthetic prerelease is newer than the last declared boundary.
  read -r P0_CURRENT_BASE_VERSION P0_OWNER_VERSION P0_BROKER_UPDATE_VERSION < <(
    jq -er '(.boundaries[-1].throughVersion // "1.0.0") |
      capture("^(?<prefix>[0-9]+\\.[0-9]+\\.)(?<patch>[0-9]+)") |
      (.patch | tonumber) as $patch |
      ["\(.prefix)\($patch + 1)-p0.current-base", "\(.prefix)\($patch + 1)-p0.owner",
       "\(.prefix)\($patch + 2)-p0.broker-update"] | @tsv' "$ROOT/config/release-rollback.json"
  )
}
p0_release_versions
PEER_SSH_DIR="$PEER_ROOT/ssh"
PEER_YARD_ENTRY="$HOME/.local/bin/yard"
PEER_YARD_BACKUP="$PEER_ROOT/user-yard-entry.backup"
PEER_YARD_STATE="$PEER_ROOT/.user-yard-entry-state"
PEER_PROFILE_BACKUP="$PEER_ROOT/user-profile.backup"
PEER_PROFILE_STATE="$PEER_ROOT/.user-profile-state"
PEER_AUTH_STATE="$PEER_ROOT/.authorized-keys-state"
PEER_CONFIG_STATE="$PEER_ROOT/.ssh-config-state"
PEER_CONFIG_BACKUP="$PEER_ROOT/user-ssh-config.backup"
PEER_REAL_YARD_MARKER="$PEER_ROOT/.subyard-p0-real-yard"
OWNER_BASELINE_IMAGES=''
OWNER_BASELINE_CAPTURED=0
OWNER_BASE_IMAGE="${P0_REAL_INCUS_CONTAINER_CACHE_ALIAS:-subyard-e2e-debian-13-container}"
OWNER_BASE_IMAGE_REFERENCE=''
OWNER_BASE_IMAGE_CREATED=0
OWNER_RELEASE_PREPARED=0
OWNER_DIAGNOSTIC_VM_MEMORY="${P0_E2E_DIAGNOSTIC_VM_MEMORY:-700MiB}"
OWNER_DIAGNOSTIC_VM_BOOT_TIMEOUT="${P0_E2E_DIAGNOSTIC_VM_BOOT_TIMEOUT:-600}"
OWNER_DIAGNOSTIC_DEV_UID="${P0_E2E_DIAGNOSTIC_DEV_UID:-1001}"

die() { printf 'p0-guest: %s\n' "$*" >&2; exit 2; }
valid_token() { [[ "$1" =~ ^[0-9]+$ ]]; }
valid_ip() { [[ "$1" =~ ^[0-9a-fA-F:.]+$ ]]; }
wait_for_outer_default_route() {
  local yard="$1" project="$2" attempt routes device_count
  for ((attempt = 1; attempt <= 30; attempt++)); do
    routes="$(incus exec "$yard" --project "$project" -- \
      ip -4 -o route show default 2>/dev/null || true)"
    device_count="$(awk '
      $1 == "default" {
        for (field = 1; field < NF; field++) {
          if ($field == "dev") devices[$(field + 1)] = 1
        }
      }
      END {
        for (device in devices) count++
        print count+0
      }
    ' <<<"$routes")"
    [ "$device_count" = 1 ] && return 0
    sleep 1
  done
  die "outer yard $yard did not converge to one default route"
}
normalized_ed25519() {
  local value="$1" type blob rest
  read -r type blob rest <<<"$value"
  [ "$type" = ssh-ed25519 ] && [[ "$blob" =~ ^[A-Za-z0-9+/=]+$ ]] \
    || return 1
  printf '%s %s\n' "$type" "$blob"
}
valid_token "$TOKEN" || die 'allocation token must be numeric'
[ -n "${SUBYARD_E2E_VM:-}" ] || die 'run through dev/agent-e2e.sh'

clean_tree() { # guarded path marker
  local path="$1" marker="$2"
  case "$path" in /tmp/subyard-p0-*) ;; *) die "unsafe cleanup path $path" ;; esac
  [ ! -e "$path" ] || [ "$(cat "$path/.subyard-p0-marker" 2>/dev/null)" = "$marker" ] \
    || die "refusing to clean unmarked path $path"
  [ ! -e "$path" ] || sudo -n find "$path" -depth -delete
}

clean_peer_data() {
  p0_capacity_remove_subtree "$PEER_STATE_ROOT"
  p0_capacity_remove_build_cache
  p0_capacity_remove_root_if_empty
}

# shellcheck source=dev/e2e/lib-owner-project-contract.sh
. "$ROOT/dev/e2e/lib-owner-project-contract.sh"

capture_nested_broker_state() {
  local yard="$1"
  timeout --kill-after=1s 10s incus exec "yard-$yard" --project "subyard-$yard" -- python3 -I - \
    < "$ROOT/dev/e2e/nested-broker-diagnostics.py" 2>/dev/null || printf 'nested broker state unavailable\n'
}

owner_cleanup() {
  local rc=$? source="/tmp/subyard-p0-project-$TOKEN" patch fingerprint yard registration vm
  local cleanup_failed=0 teardown=./bin/yard teardown_exit
  trap - EXIT
  set +e
  if [ -x "${SUBYARD_HOME:-$HOME/.subyard}/runtime/current/bin/yard" ]; then
    teardown="${SUBYARD_HOME:-$HOME/.subyard}/runtime/current/bin/yard"
  fi
  (clean_tree "$source" "$MARKER") || cleanup_failed=1
  if [ -d "${SUBYARD_HOME:-$HOME/.subyard}/exports" ]; then
    while IFS= read -r patch; do find "$patch" -delete || cleanup_failed=1; done \
      < <(grep -RIl -- "$MARKER" "${SUBYARD_HOME:-$HOME/.subyard}/exports" 2>/dev/null)
  fi
  for yard in e2e-yard test-yard; do
    registration="$OWNER_YARD_DIR/$yard.env"
    if [ -e "$OWNER_YARD_DIR/$yard/config.env" ] || [ -L "$OWNER_YARD_DIR/$yard/config.env" ]; then
      registration="$OWNER_YARD_DIR/$yard/config.env"
    fi
    [ -f "$registration" ] || continue
    [ ! -L "$registration" ] && [ -O "$registration" ] \
      && grep -Fqx "# $MARKER" "$registration" || { cleanup_failed=1; continue; }
    if grep -Fqx 'YARD_TEMPLATE=e2e-vms' "$registration"; then
      sed -i 's/^YARD_TEMPLATE=e2e-vms$/YARD_TEMPLATE=test-vms/' "$registration" \
        || cleanup_failed=1
    fi
    if incus project show "subyard-$yard" >/dev/null 2>&1; then
      if [ "$rc" -ne 0 ] && [ "$yard" = test-yard ] && [ -n "${ROOT:-}" ]; then
        capture_nested_broker_state "$yard" >&2
        timeout --kill-after=1s 10s "$teardown" -Y "$yard" test-vms logs -n 12 2>/dev/null \
          | python3 -I "$ROOT/dev/e2e/nested-broker-diagnostics.py" --operator-events >&2 || true
      fi
      if [ "$rc" -ne 0 ] && [ "$yard" = test-yard ] && [ "${OWNER_DIAGNOSTIC_CONSOLE_CAPTURED:-0}" != 1 ]; then
        for vm in e2e-vm-1 e2e-vm-2; do
          timeout 15 incus exec "yard-$yard" --project "subyard-$yard" -- \
            sh -c 'command -v incus >/dev/null &&
              incus --project subyard-e2e-vms-slot-1 info "$1" >/dev/null &&
              exec incus --project subyard-e2e-vms-slot-1 console "$1" --show-log' _ "$vm" \
            2>/dev/null \
            | tail -n 60 >&2
        done
      fi
      if "$teardown" -Y "$yard" teardown --yes >/dev/null; then :; else
        teardown_exit=$?
        printf 'p0-guest: owner teardown failed (exit=%s)\n' "$teardown_exit" >&2
        cleanup_failed=1
        continue
      fi
    fi
    find "$registration" -delete || cleanup_failed=1
  done
  for project in subyard-e2e-yard subyard-test-yard; do
    (reclaim_owner_project_if_present "$project") || cleanup_failed=1
  done
  # A later phase on this VM starts from the host network baseline, not the owner's policy.
  restore_recorded_network_baseline || cleanup_failed=1
  remove_p0_key_units || cleanup_failed=1
  if [ "$OWNER_BASELINE_CAPTURED" = 1 ]; then
    while IFS= read -r fingerprint; do
      [ -n "$fingerprint" ] || continue
      grep -Fxq "$fingerprint" <<<"$OWNER_BASELINE_IMAGES" \
        || incus image delete "$fingerprint" --project default >/dev/null 2>&1 \
        || cleanup_failed=1
    done < <(incus image list --project default --format csv -c f)
  fi
  if [ ! -e "$OWNER_ROOT" ] && [ ! -L "$OWNER_ROOT" ] || {
    p0_capacity_assert_root_marker \
      && [ -d "$OWNER_ROOT" ] && [ ! -L "$OWNER_ROOT" ] \
      && [ "$(cat "$OWNER_ROOT/.subyard-p0-marker" 2>/dev/null)" = "$MARKER" ] \
      && p0_capacity_retire_fixture_sink "$OWNER_ROOT/subyard" "$TOKEN"
  }; then
    cleanup_owner_capacity_state || cleanup_failed=1
  else
    cleanup_failed=1
  fi
  [ "$rc" != 0 ] || [ "$cleanup_failed" = 0 ] || rc=3
  exit "$rc"
}

cleanup_owner_test_vms_sink() {
  p0_capacity_cleanup_fixture_sink "$OWNER_DATA_ROOT" "$OWNER_TEST_VMS_SINK" \
    "$OWNER_TEST_VMS_SINK_SERVICE" "$OWNER_TEST_VMS_SINK_TIMER" "$OWNER_TEST_VMS_SINK_TIMER_TEMPLATE"
}

cleanup_owner_capacity_state() {
  cleanup_owner_test_vms_sink || return
  p0_capacity_remove_subtree "$OWNER_ROOT" || return
  p0_capacity_remove_build_cache || return
  p0_capacity_remove_root_if_empty
}

prepare_owner_go_cache() {
  p0_capacity_reset_build_cache
  p0_capacity_prepare_subtree "$OWNER_ROOT"
  export SUBYARD_HOME="$OWNER_DATA_ROOT"
  export SUBYARD_CONFIG_HOME="$OWNER_CONFIG_HOME"
  export SUBYARD_KEYS_SYSTEMD_DIR="$OWNER_ROOT/key-units"
  export SUBYARD_KEYS_SYSTEMD_SKIP_ENABLE=1
  export SUBYARD_TEST_VMS_SINK_PATH="$OWNER_TEST_VMS_SINK"
  export SUBYARD_TEST_VMS_SINK_SERVICE_PATH="$OWNER_TEST_VMS_SINK_SERVICE"
  export SUBYARD_TEST_VMS_SINK_TIMER_PATH="$OWNER_TEST_VMS_SINK_TIMER"
}

write_owner_registration() { # <yard> <template> <ssh-port> [slot-count] [vm-cpu]
  local yard="$1" template="$2" port="$3" slots="${4:-2}" cpu="${5:-1}" registration
  local base_image="${OWNER_BASE_IMAGE_REFERENCE:-$OWNER_BASE_IMAGE}"
  local selection='AGENTS=none'
  [[ "$cpu" =~ ^[1-9][0-9]{0,2}$ ]] || die "invalid diagnostic CPU count"
  [[ "$slots" =~ ^[1-9][0-9]{0,2}$ ]] \
    || die "invalid diagnostic slot count $slots"
  registration="$OWNER_YARD_DIR/$yard.env"
  # Retain predecessor fixtures until candidate init adopts their registration.
  if [ -e "$OWNER_YARD_DIR/$yard/config.env" ] || [ -L "$OWNER_YARD_DIR/$yard/config.env" ]; then
    registration="$OWNER_YARD_DIR/$yard/config.env"
    selection="CODING_TOOL_INTEGRATIONS=''"
  fi
  install -d -m 0700 "$OWNER_YARD_DIR"
  if [ -e "$registration" ] || [ -L "$registration" ]; then
    [ -f "$registration" ] && [ ! -L "$registration" ] && [ -O "$registration" ] \
      && grep -Fqx "# $MARKER" "$registration" \
      || die "refusing to replace unrelated registration $registration"
  fi
  printf '# %s\nYARD_TEMPLATE=%s\nSSH_PORT=%s\n%s\nDEV_UID=%s\nE2E_VM_CPU=%s\nE2E_VM_MEMORY=%s\nE2E_VM_DISK=10GiB\nE2E_VM_SLOT_COUNT=%s\nE2E_VM_BOOT_TIMEOUT=%s\nBASE_IMAGE=%s\nBASE_IMAGE_FALLBACK=%s\n' \
    "$MARKER" "$template" "$port" "$selection" "$OWNER_DIAGNOSTIC_DEV_UID" "$cpu" "$OWNER_DIAGNOSTIC_VM_MEMORY" \
    "$slots" "$OWNER_DIAGNOSTIC_VM_BOOT_TIMEOUT" \
    "$base_image" "$base_image" \
    > "$registration"
  chmod 0600 "$registration"
}

install_current_base_runtime() {
  local arch release artifact
  arch="$(go env GOARCH)"
  release="$ROOT/.build/p0-current-base-release"
  artifact="$release/subyard-$P0_CURRENT_BASE_VERSION-linux-$arch"
  dev/package-engine.sh \
    --output-dir "$release" \
    --version "$P0_CURRENT_BASE_VERSION" \
    --arch "$arch" >/dev/null
  scripts/install-runtime-release.sh \
    --bundle "$artifact.tar.gz" \
    --checksum "$artifact.tar.gz.sha256" \
    --manifest "$artifact.tar.gz.manifest.json" \
    --provenance "$artifact.tar.gz.provenance.json" >/dev/null
}

install_owner_runtime() {
  local arch release artifact release_cache name suffix active_installer
  local runtime_root="${SUBYARD_HOME:-$HOME/.subyard}/runtime"
  arch="$(go env GOARCH)"
  release="$ROOT/.build/p0-owner-release"
  artifact="$release/subyard-$P0_OWNER_VERSION-linux-$arch"
  # One immutable candidate per guest invocation; installations still exercise
  # each independent predecessor history and the supported updater.
  if [ "$OWNER_RELEASE_PREPARED" = 0 ]; then
    dev/package-engine.sh \
      --output-dir "$release" --version "$P0_OWNER_VERSION" --arch "$arch" >/dev/null || return
    OWNER_RELEASE_PREPARED=1
  fi
  release_cache="$SUBYARD_HOME/releases/$P0_OWNER_VERSION"
  name="$(basename "$artifact").tar.gz"
  install -d -m 0700 "$release_cache"
  for suffix in '' .sha256 .manifest.json .provenance.json; do
    install -m 0600 "$artifact.tar.gz$suffix" "$release_cache/$name$suffix"
  done
  active_installer="$runtime_root/current/scripts/install-runtime-release.sh"
  if grep -Fq -- '--publish-only' "$active_installer"; then
    p0_yard_update "$runtime_root/current/bin/yard" --yes \
      --runtime-root "$runtime_root" --version "$P0_OWNER_VERSION" --offline >/dev/null
    return
  fi
  for name in subyard-install-runtime-release.sh subyard-install-runtime-release.sh.sha256; do
    install -m 0600 "$release/$name" "$release_cache/$name"
  done
  YARD_RELEASE_CACHE="$SUBYARD_HOME/releases" \
    YARD_BIN_DIR="$SUBYARD_HOME/bin" \
    YARD_SHELL_RC="$SUBYARD_CONFIG_HOME/p0-bootstrap.bashrc" \
    YARD_LOGIN_RC="$SUBYARD_CONFIG_HOME/p0-bootstrap.profile" \
    dev/bootstrap-runtime.sh --yes --runtime-root "$runtime_root" \
      --version "$P0_OWNER_VERSION" --offline >/dev/null
}

# Every P0 `yard update`, including rollback, goes through this helper. The release transition
# reloads settings and does not carry command-only overrides, so the update gets none: it
# reconciles credential sync units at the default location, and owner cleanup removes the
# units this run owns. Other owner commands keep the isolated unit directory.
p0_yard_update() { # yard [update arguments...]; yard may be a shell function
  local yard="$1"
  shift
  (
    unset SUBYARD_KEYS_SYSTEMD_DIR SUBYARD_KEYS_TOOLS_DIR SUBYARD_POWER_LIBEXEC_DIR
    "$yard" update "$@"
  )
}

p0_apply_release_update() {
  local yard="$1" version="$2" release
  local runtime_root="${SUBYARD_HOME:-$HOME/.subyard}/runtime"
  case "$version" in
    "$P0_CURRENT_BASE_VERSION") release="$ROOT/.build/p0-current-base-release" ;;
    "$P0_OWNER_VERSION") release="$ROOT/.build/p0-owner-release" ;;
    *) die "unsupported P0 release $version" ;;
  esac
  YARD_RELEASE_BASE_URL="file://$release" \
    p0_yard_update "$yard" --runtime-root "$runtime_root" --version "$version" --check >/dev/null
  YARD_RELEASE_BASE_URL="file://$release" \
    p0_yard_update "$yard" --runtime-root "$runtime_root" --version "$version" --yes >/dev/null
}

prepare_broker_update_artifact() {
  local arch release artifact
  arch="$(go env GOARCH)"
  release="$ROOT/.build/p0-broker-update"
  artifact="$release/subyard-$P0_BROKER_UPDATE_VERSION-linux-$arch"
  dev/package-engine.sh \
    --output-dir "$release" \
    --version "$P0_BROKER_UPDATE_VERSION" \
    --arch "$arch" >/dev/null
  P0_BROKER_UPDATE_ARTIFACT="$artifact"
  export P0_BROKER_UPDATE_ARTIFACT
}

broker_update_lease() {
  incus exec yard-test-yard --project subyard-test-yard -- \
    /usr/local/libexec/subyard/test-vms-inner _test-vms-worker status \
    | jq -cer '.pool.slots[0] | select(.state=="held") | [.lease_epoch,.resource_generation,.run]'
}

assert_broker_update_lease() {
  [ "$(broker_update_lease)" = "$2" ] && [ "$(broker_client lease exec "$1" -- cat /run/subyard-p0)" = held ] \
    || die 'a broker update or rollback interrupted a held lease'
}

canonical_broker_release_migration_contract() {
  local runtime_root="${SUBYARD_HOME:-$HOME/.subyard}/runtime"
  local active_old_hash active_new_hash expected_hash inactive_marker
  local rolled_back_hash old_uuid new_uuid registration_record settings_before
  local current_registration registration_archive old_yard state provisioned_before
  [ "$("$runtime_root/current/bin/yard" version)" = "yard $P0_CURRENT_BASE_VERSION" ] \
    || die 'broker update fixture requires its supported synthetic base runtime'
  old_yard="$runtime_root/current/bin/yard"

  # Exercise a supported V2 broker update independently from the fresh current
  # owner bootstrap, once stopped and once active.
  write_owner_registration test-yard test-vms 2224
  # The default memory reserve equals this whole VM, so the broker would refuse every lease.
  registration_record="$OWNER_YARD_DIR/test-yard/config.env"
  [ -e "$registration_record" ] || registration_record="$OWNER_YARD_DIR/test-yard.env"
  printf 'E2E_MEMORY_RESERVE=128MiB\nE2E_DISK_RESERVE=512MiB\n' >> "$registration_record"
  p0_apply_release_update "$old_yard" "$P0_CURRENT_BASE_VERSION"
  p0_retry_init_after_plan_stale "$old_yard" -Y test-yard init --yes
  "$old_yard" -Y test-yard stop --yes
  state="$(incus list yard-test-yard --project subyard-test-yard -f csv -c s)"
  [ "$state" = STOPPED ] || die 'inactive broker fixture did not remain stopped'
  inactive_marker="$(incus config get yard-test-yard \
    user.subyard.test_vms_revision --project subyard-test-yard)"

  install_owner_runtime
  state="$(incus list yard-test-yard --project subyard-test-yard -f csv -c s)"
  [ "$state" = STOPPED ] \
    || die 'release migration started an inactive broker'
  [ "$(incus config get yard-test-yard user.subyard.test_vms_revision \
    --project subyard-test-yard)" = "$inactive_marker" ] \
    || die 'release migration rewrote an inactive broker'

  p0_yard_update "$runtime_root/current/bin/yard" \
    --runtime-root "$runtime_root" --rollback --yes >/dev/null
  [ "$("$runtime_root/current/bin/yard" version)" = "yard $P0_CURRENT_BASE_VERSION" ] \
    || die 'active broker fixture did not restore the previous runtime'
  old_yard="$runtime_root/current/bin/yard"
  "$old_yard" -Y test-yard start --yes
  # The outer yard reports its agent before DHCP has necessarily installed the
  # default route used by the broker route artifact. Wait for that exact
  # read-only prerequisite before inspecting the activation-repair plan.
  wait_for_outer_default_route yard-test-yard subyard-test-yard
  # Starting the previously inactive broker creates a new activation-repair
  # impact. Inspect and apply it before any other mutation.
  p0_apply_release_update "$old_yard" "$P0_CURRENT_BASE_VERSION"
  p0_retry_init_after_plan_stale "$old_yard" -Y test-yard init --yes
  active_old_hash="$(incus exec yard-test-yard --project subyard-test-yard -- \
    sha256sum /usr/local/libexec/subyard/test-vms-inner | awk '{print $1}')"

  install_owner_runtime
  expected_hash="$(sha256sum "$runtime_root/current/bin/yard-engine" | awk '{print $1}')"
  active_new_hash="$(incus exec yard-test-yard --project subyard-test-yard -- \
    sha256sum /usr/local/libexec/subyard/test-vms-inner | awk '{print $1}')"
  [ "$active_new_hash" = "$expected_hash" ] && [ "$active_new_hash" != "$active_old_hash" ] \
    || die 'release migration did not replace the active broker engine'
  incus exec yard-test-yard --project subyard-test-yard -- \
    systemctl is-active --quiet subyard-test-vms-broker.service \
    || die 'release migration did not restore the active broker service'
  "$runtime_root/current/bin/yard" service register test-vms --yard test-yard --yes >/dev/null
  "$runtime_root/current/bin/yard" -Y test-yard test-vms status >/dev/null \
    || die 'release migration did not restore broker facade status'

  # Rollback is the previous release's own activation: it updates the
  # registered broker in place.
  p0_yard_update "$runtime_root/current/bin/yard" \
    --runtime-root "$runtime_root" --rollback --yes >/dev/null
  [ "$("$runtime_root/current/bin/yard" version)" = "yard $P0_CURRENT_BASE_VERSION" ] \
    || die 'canonical fixture did not restore its synthetic base runtime'
  rolled_back_hash="$(incus exec yard-test-yard --project subyard-test-yard -- \
    sha256sum /usr/local/libexec/subyard/test-vms-inner | awk '{print $1}')"
  [ "$rolled_back_hash" = "$active_old_hash" ] \
    || die 'runtime rollback did not restore the previous active broker engine'

  # Both releases ship the same test-VM sources, so the update keeps the registered
  # broker and replaces only its executable. Provisioning would rewrite its configuration.
  registration_record="$SUBYARD_HOME/services/test-vms/default.json"
  old_uuid="$(incus config get yard-test-yard volatile.uuid --project subyard-test-yard)"
  settings_before="$(sha256sum "$OWNER_YARD_DIR/test-yard/config.env" 2>/dev/null \
    || sha256sum "$OWNER_YARD_DIR/test-yard.env")"
  [ "$(jq -er .runtime_uuid "$registration_record")" = "$old_uuid" ] \
    || die 'registered broker fixture does not bind its runtime'
  provisioned_before="$(incus exec yard-test-yard --project subyard-test-yard -- \
    stat -c '%i %z' /etc/subyard/test-vms.env)"
  # One lease stays held through the update and the rollback. /run is empty again
  # after a restart of its environment. broker_client reads STATE_PARENT and YARD.
  # shellcheck disable=SC2034
  local lease_handle lease_before STATE_PARENT="$OWNER_ROOT/broker-update" YARD=test-yard
  # shellcheck disable=SC1090
  . <(sed -n '/^broker_client() {/,/^}/p' "$ROOT/dev/e2e/lease-holder.sh")
  install -d -m 0700 "$STATE_PARENT"
  broker_client lease acquire --slot 1 --type system-container --purpose p0-update > "$STATE_PARENT/handle" \
    || die 'broker update fixture did not acquire a lease'
  lease_handle="$(tail -n 1 "$STATE_PARENT/handle")"
  broker_client lease exec "$lease_handle" -- sh -c 'echo held > /run/subyard-p0'
  lease_before="$(broker_update_lease)"
  install_owner_runtime
  new_uuid="$(incus config get yard-test-yard volatile.uuid --project subyard-test-yard)"
  [ -n "$new_uuid" ] && [ "$new_uuid" = "$old_uuid" ] \
    || die 'release update recreated a broker whose test-VM sources did not change'
  [ "$(incus exec yard-test-yard --project subyard-test-yard -- \
    stat -c '%i %z' /etc/subyard/test-vms.env)" = "$provisioned_before" ] \
    || die 'release update provisioned a broker whose test-VM sources did not change'
  [ "$(jq -er .runtime_uuid "$registration_record")" = "$new_uuid" ] \
    && [ "$(jq -er .yard "$registration_record")" = test-yard ] \
    || die 'updated broker lost its service registration'
  [ "$(sha256sum "$OWNER_YARD_DIR/test-yard/config.env" 2>/dev/null \
    || sha256sum "$OWNER_YARD_DIR/test-yard.env")" = "$settings_before" ] \
    || die 'broker update changed the yard settings'
  [ "$(incus exec yard-test-yard --project subyard-test-yard -- \
    sha256sum /usr/local/libexec/subyard/test-vms-inner | awk '{print $1}')" = "$expected_hash" ] \
    || die 'updated broker does not run the new engine'
  incus exec yard-test-yard --project subyard-test-yard -- \
    systemctl is-active --quiet subyard-test-vms-broker.service \
    || die 'updated broker service is not active'
  "$runtime_root/current/bin/yard" -Y test-yard test-vms status >/dev/null \
    || die 'updated broker facade status failed'
  assert_broker_update_lease "$lease_handle" "$lease_before"

  p0_yard_update "$runtime_root/current/bin/yard" \
    --runtime-root "$runtime_root" --rollback --yes >/dev/null
  [ "$("$runtime_root/current/bin/yard" version)" = "yard $P0_CURRENT_BASE_VERSION" ] \
    || die 'updated fixture did not restore its synthetic base runtime'
  [ "$(incus config get yard-test-yard volatile.uuid --project subyard-test-yard)" = "$new_uuid" ] \
    && [ "$(incus exec yard-test-yard --project subyard-test-yard -- \
      sha256sum /usr/local/libexec/subyard/test-vms-inner | awk '{print $1}')" = "$active_old_hash" ] \
    || die 'rollback did not update the registered broker in place'
  assert_broker_update_lease "$lease_handle" "$lease_before"
  broker_client lease release "$lease_handle" >/dev/null || die 'the lease held across the update was not released'
  old_yard="$runtime_root/current/bin/yard"
  "$old_yard" -Y test-yard teardown --yes
  current_registration="$OWNER_YARD_DIR/test-yard.env"
  if [ -e "$OWNER_YARD_DIR/test-yard/config.env" ] || [ -L "$OWNER_YARD_DIR/test-yard/config.env" ]; then
    current_registration="$OWNER_YARD_DIR/test-yard/config.env"
  fi
  [ -f "$current_registration" ] && [ ! -L "$current_registration" ] && [ -O "$current_registration" ] \
    && grep -Fqx "# $MARKER" "$current_registration" \
    || die 'broker migration fixture lost its owned canonical registration'
  find "$current_registration" -delete
  # The next fixture starts an independent predecessor history for this yard.
  registration_archive="$OWNER_CONFIG_HOME/recovery/yard-registrations/test-yard.env"
  if [ -e "$registration_archive" ] || [ -L "$registration_archive" ]; then
    [ -f "$registration_archive" ] && [ ! -L "$registration_archive" ] && [ -O "$registration_archive" ] \
      && grep -Fqx "# $MARKER" "$registration_archive" \
      || die 'broker migration fixture has an unrelated registration archive'
    find "$registration_archive" -delete
  fi
  printf 'ok: unregistered and registered brokers upgraded in place, inactive broker stayed inactive\n'
}

owner_named_yard_contract() (
  local yard="$1" name="empty-$TOKEN" tools registration project instance original cleanup
  local peer_before default_before port uuid instance_before registration_before selection_output selection_rc
  local -a result
  project="subyard-$name" instance="yard-$name" registration="$OWNER_YARD_DIR/$name/config.env"
  [ ! -e "$registration" ] && [ ! -L "$registration" ] \
    && ! incus project show "$project" >/dev/null 2>&1 || die 'named init fixture already exists'
  tools="$(mktemp -d "$OWNER_ROOT/named-init.XXXXXX")"
  trap '
    original=$?; trap - EXIT; cleanup=0
    if [ -f "$registration" ]; then
      [ ! -L "$registration" ] && [ -O "$registration" ] \
        && [ "$(stat -c %a "$registration")" = 600 ] \
        && timeout --kill-after=5 120 "$yard" -Y "$name" teardown --yes || cleanup=3
      if [ "$cleanup" = 0 ]; then
        ! incus project show "$project" >/dev/null 2>&1 \
          && find "$registration" -maxdepth 0 -type f -delete || cleanup=3
      fi
    fi
    find "$tools" -depth -delete || cleanup=3
    printf "named-init: original_exit=%s cleanup_exit=%s\n" "$original" "$cleanup"
    [ "$original" = 0 ] || exit "$original"
    exit "$cleanup"
  ' EXIT
  peer_before="$(incus config show yard-test-yard --project subyard-test-yard | sha256sum)"
  default_before="$("$yard" -Y default _info)"
  p0_retry_init_after_plan_stale "$yard" -Y "$name" init --yes
  [ -f "$registration" ] && [ ! -L "$registration" ] && [ -O "$registration" ] \
    && [ "$(stat -c %a "$registration")" = 600 ] || die 'named registration is not protected'
  for selection in YARD_TEMPLATE ENVIRONMENT_PROFILES CODING_TOOL_INTEGRATIONS; do
    selection_rc=0
    selection_output="$("$yard" -Y "$name" config show "$selection" 2>&1)" || selection_rc=$?
    if [ "$selection_rc" != 0 ]; then
      printf '%s\n' "$selection_output" >&2
      die "named init $selection: config show failed (exit $selection_rc)"
    fi
    if ! grep -Fxq "$selection=''" "$registration"; then
      printf '%s\n' "$selection_output" >&2
      die "named init $selection: registration lacks explicit empty assignment"
    fi
    if ! grep -Fxq 'effective: <unset>' <<<"$selection_output"; then
      printf '%s\n' "$selection_output" >&2
      die "named init $selection: effective selection is not unset"
    fi
  done
  port="$("$yard" -Y "$name" _info | jq -er .sshPort)"
  [ "$port" != 2224 ] && [ "$port" != "$(jq -r .sshPort <<<"$default_before")" ] \
    || die 'named init reused a configured owner SSH port'
  "$yard" -Y "$name" start --yes
  incus exec "$instance" --project "$project" -- sh -c \
    'printf "%s\n" "$1" > /srv/named-init-retained; chmod 0644 /srv/named-init-retained' _ "$MARKER"
  uuid="$(incus config get "$instance" volatile.uuid --project "$project")"
  instance_before="$(incus config show "$instance" --project "$project" | sha256sum)"
  registration_before="$(sha256sum "$registration")"
  [ "$(incus project get "$project" user.subyard.operator_uid)" = "$(id -u)" ] \
    && [ "$(incus project get "$project" user.subyard.config_home)" = "$OWNER_CONFIG_HOME" ] \
    && [ "$(incus config get "$instance" user.subyard.name --project "$project")" = "$name" ] \
    && [ "$(incus config device get "$instance" ssh listen --project "$project")" = "tcp:127.0.0.1:$port" ] \
    || die 'refusing to disturb an unproven SSH proxy'
  incus config device remove "$instance" ssh --project "$project"
  cat > "$tools/ssh" <<'SH'
#!/bin/sh
printf '%s\n' 'named-init deliberate SSH failure' >&2
exit 73
SH
  chmod 0755 "$tools/ssh"
  set +e
  PATH="$tools:$PATH" p0_retry_init_after_plan_stale "$yard" -Y "$name" init --yes 2>&1 | tee "$tools/failure.log"
  result=("${PIPESTATUS[@]}")
  set -e
  [ "${result[0]}" != 0 ] && [ "${result[1]}" = 0 ] \
    && grep -Fq 'named-init deliberate SSH failure' "$tools/failure.log" || die 'controlled init failure was not observed'
  p0_retry_init_after_plan_stale "$yard" -Y "$name" init --yes
  SSH_AUTH_SOCK='' ssh -o BatchMode=yes -o ConnectTimeout=10 "yard-$name" -- \
    grep -Fxq "$MARKER" /srv/named-init-retained
  [ "$(incus config get "$instance" volatile.uuid --project "$project")" = "$uuid" ] \
    && [ "$(incus config show "$instance" --project "$project" | sha256sum)" = "$instance_before" ] \
    && [ "$(sha256sum "$registration")" = "$registration_before" ] \
    && [ "$(incus config show yard-test-yard --project subyard-test-yard | sha256sum)" = "$peer_before" ] \
    && [ "$("$yard" -Y default _info)" = "$default_before" ] || die 'named init retry changed retained state or its peer'
  printf 'ok: installed empty named init, unique SSH, controlled failure/retry and retained data\n'
)

owner_release_contract() {
  local runtime_root="${SUBYARD_HOME:-$HOME/.subyard}/runtime" yard yard_info project_marker
  install_current_base_runtime
  yard="$runtime_root/current/bin/yard"
  [ "$("$yard" version)" = "yard $P0_CURRENT_BASE_VERSION" ] \
    || die 'supported synthetic base runtime was not installed'
  canonical_broker_release_migration_contract

  # Start a fresh current owner after the independent broker update contract.
  # The supported transition sees its intended registration and retains history.
  prepare_owner_image_cache_project subyard-test-yard
  write_owner_registration test-yard test-vms 2224 1
  install_owner_runtime
  yard="$runtime_root/current/bin/yard"
  [ "$("$yard" version)" = "yard $P0_OWNER_VERSION" ] \
    || die 'current owner runtime was not installed'
  p0_retry_init_after_plan_stale "$yard" -Y test-yard init --yes
  "$yard" service register test-vms --yard test-yard --yes >/dev/null
  "$yard" -Y test-yard check --host
  "$yard" -Y test-yard start --yes
  "$yard" -Y test-yard status >/dev/null
  yard_info="$("$yard" -Y test-yard _info)"
  jq -e '.yardName == "test-yard" and .accessKind == "local" and
    .yardInstanceName == "yard-test-yard" and .incusProject == "subyard-test-yard" and
    .sshHost == "yard-test-yard"' <<<"$yard_info" >/dev/null \
    || die 'fresh current owner context is wrong'
  [ "$(incus project get subyard-test-yard user.subyard.installation)" = 1 ] \
    && [ "$(incus project get subyard-test-yard user.subyard.operator_uid)" = "$(id -u)" ] \
    && [ "$(incus project get subyard-test-yard user.subyard.data_home)" = "$SUBYARD_HOME" ] \
    && [ "$(incus project get subyard-test-yard user.subyard.config_home)" = "$OWNER_CONFIG_HOME" ] \
    || die 'fresh owner project does not belong to this installation'
  project_marker="$(incus project get subyard-test-yard user.subyard-e2e.image-cache)" \
    || die 'cannot inspect current owner fixture marker'
  [ -z "$project_marker" ] || [ "$project_marker" = "$MARKER" ] \
    || die 'fresh owner project has a foreign P0 marker'
  incus project set subyard-test-yard user.subyard-e2e.image-cache="$MARKER"
  [ "$(incus project get subyard-test-yard user.subyard-e2e.image-cache)" = "$MARKER" ] \
    || die 'fresh owner project lost its P0 marker'
  owner_named_yard_contract "$yard"
  printf 'ok: supported broker update and rollback retained history and prepared a fresh current owner\n'
}

is_markerless_migrated_owner_project() {
  local project="$1" instance="$2" expected_marker="$3" registration="$4" revision
  [ "$project" = subyard-test-yard ] && [ "$instance" = yard-test-yard ] \
    && [ -f "$registration" ] && [ ! -L "$registration" ] && [ -O "$registration" ] \
    && [ "$(grep -Fxc -- "# $expected_marker" "$registration")" -eq 1 ] \
    && [ "$(grep -Fxc 'YARD_TEMPLATE=test-vms' "$registration")" -eq 1 ] \
    && [ "$(incus project get "$project" restricted 2>/dev/null)" = true ] \
    && [ "$(incus config get "$instance" user.subyard.managed \
      --project "$project" 2>/dev/null)" = true ] \
    && [ "$(incus config get "$instance" user.subyard.name \
      --project "$project" 2>/dev/null)" = test-yard ] \
    && [ "$(incus config get "$instance" user.subyard.initialized \
      --project "$project" 2>/dev/null)" = true ] \
    || return 1
  revision="$(incus config get "$instance" user.subyard.test_vms_revision \
    --project "$project" 2>/dev/null)"
  case "$revision" in
    1:*:test-yard) return 0 ;;
    *) return 1 ;;
  esac
}

reclaim_owner_project_residue() {
  local project="$1" expected_marker="${2:-}" markerless_registration="${3:-}"
  local instance volume marker unexpected
  case "$project" in
    subyard-e2e-yard)
      instance='yard-e2e-yard'
      volume='yard-srv-e2e-yard'
      ;;
    subyard-test-yard)
      instance='yard-test-yard'
      volume='yard-srv-test-yard'
      ;;
    *) die "unsafe owner residue project $project" ;;
  esac
  marker="$(incus project get "$project" user.subyard-e2e.image-cache 2>/dev/null)"
  if [ -n "$expected_marker" ]; then
    if [ "$marker" != "$expected_marker" ]; then
      [ -z "$marker" ] && [ -n "$markerless_registration" ] \
        && is_markerless_migrated_owner_project \
          "$project" "$instance" "$expected_marker" "$markerless_registration" \
        || die "refusing non-P0 owner project $project"
      marker="$expected_marker:markerless-migrated"
    fi
  else
    [[ "$marker" =~ ^subyard-p0-[0-9]+$ ]] \
      || die "refusing non-P0 owner project $project"
  fi
  unexpected="$(incus list --project "$project" --format csv -c n \
    | awk -v expected="$instance" '$0 != expected { print }')" || return
  [ -z "$unexpected" ] \
    || die "refusing owner project $project with an unexpected instance"
  unexpected="$(incus storage volume list default --project "$project" \
    --format csv -c t,n | awk -F, -v expected_instance="$instance" \
    -v expected_volume="$volume" '
      ! (($1 == "container" && $2 == expected_instance) ||
         ($1 == "custom" && $2 == expected_volume)) { print }
    ')" || return
  [ -z "$unexpected" ] \
    || die "refusing owner project $project with an unexpected storage volume"
  if incus config show "$instance" --project "$project" >/dev/null 2>&1; then
    incus delete "$instance" --project "$project" --force >/dev/null || return
  fi
  if incus storage volume show default "$volume" --project "$project" \
    >/dev/null 2>&1; then
    incus storage volume delete default "$volume" --project "$project" >/dev/null || return
  fi
  incus project delete "$project" >/dev/null || return
  printf '  [ ok ] removed interrupted P0 owner project %s (%s)\n' \
    "$project" "$marker"
}

reclaim_owner_project_if_present() {
  local project="$1" projects marker
  projects="$(incus project list --format=json)" || die 'cannot inspect owner projects'
  jq -e 'type=="array" and all(.[]; type=="object" and (.name|type=="string"))' \
    <<<"$projects" >/dev/null || die 'owner project inventory is invalid'
  jq -e --arg name "$project" 'any(.[]; .name==$name)' <<<"$projects" >/dev/null || return 0
  marker="$(incus project get "$project" user.subyard-e2e.image-cache)" \
    || die 'cannot inspect owner project marker'
  [[ "$marker" =~ ^subyard-p0-[0-9]+$ ]] || die "refusing non-P0 owner project $project"
  if incus project delete "$project" >/dev/null 2>&1; then
    printf '  [ ok ] removed empty owner project residue %s\n' "$project"
    return
  fi
  reclaim_owner_project_residue "$project"
}

prepare_owner_image_cache_project() {
  local project="${1:?owner image-cache project is required}" sibling
  case "$project" in
    subyard-e2e-yard) sibling=subyard-test-yard ;;
    subyard-test-yard) sibling=subyard-e2e-yard ;;
    *) die "unsafe owner image-cache project $project" ;;
  esac
  OWNER_BASE_IMAGE_REFERENCE="$(p0_container_image_reference "$OWNER_BASE_IMAGE")" || return
  reclaim_owner_project_if_present "$sibling"
  reclaim_owner_project_if_present "$project"
  # Public init owns project creation. Its isolated image cache cannot resolve
  # the default-project alias, so select the same immutable remote image.
}

ensure_owner_base_image() {
  local source="${P0_REAL_INCUS_CONTAINER_IMAGE:-images:debian/13}"
  if incus image info "$OWNER_BASE_IMAGE" --project default >/dev/null 2>&1; then
    return
  fi
  printf '  [ .. ] caching disposable owner base image %s\n' "$source"
  timeout --foreground "${P0_REAL_INCUS_COMMAND_TIMEOUT:-900}" \
    incus image copy "$source" local: --alias "$OWNER_BASE_IMAGE" </dev/null >/dev/null
  incus image info "$OWNER_BASE_IMAGE" --project default >/dev/null 2>&1 \
    || die "failed to cache owner base image $OWNER_BASE_IMAGE"
  OWNER_BASE_IMAGE_CREATED=1
}

reclaim_owner_build_capacity() {
  if [ "$OWNER_BASE_IMAGE_CREATED" = 1 ]; then
    incus image delete "$OWNER_BASE_IMAGE" --project default >/dev/null
    OWNER_BASE_IMAGE_CREATED=0
  fi
  p0_capacity_remove_build_cache
  p0_capacity_use_build_cache
}

owner() (
  [ "$SUBYARD_E2E_VM" = 1 ] || die 'owner lane requires VM1'
	trap owner_cleanup EXIT
  prepare_owner_go_cache
	YARD_BUILD_VERSION="$P0_OWNER_VERSION" dev/build-engine.sh --force >/dev/null
	# Source-root init binds package-owned native artifacts as well as the engine.
	dev/build-profiles.sh >/dev/null
	ensure_owner_incus
	bash dev/e2e/p0-real-incus.sh
	# Retain the shared base-image cache for later release smoke and peer fixtures.
	OWNER_BASELINE_IMAGES="$(incus image list --project default --format csv -c f)"
  OWNER_BASELINE_CAPTURED=1
  prepare_owner_image_cache_project subyard-test-yard
  owner_release_contract
  write_owner_registration test-yard test-vms 2224 1
  ./bin/yard -Y test-yard start --yes
  SUBYARD_E2E_LEGACY_FIXTURE=1 \
    bash dev/e2e/seed-test-vms-legacy-state.sh subyard-test-yard yard-test-yard
  p0_apply_release_update ./bin/yard "$P0_OWNER_VERSION"
  p0_retry_init_after_plan_stale ./bin/yard -Y test-yard init --yes
  ./bin/yard service register test-vms --yard test-yard --yes >/dev/null
  ./bin/yard -Y test-yard check --host
  p0_retry_init_after_plan_stale ./bin/yard -Y test-yard init --yes
  ./bin/yard service register test-vms --yard test-yard --yes >/dev/null
  ! incus exec yard-test-yard --project subyard-test-yard -- \
    test -s /var/lib/subyard/e2e-agent/.ssh/authorized_keys \
    || die 'legacy static controller key survived test-vms reconciliation'
  [ "$(incus exec yard-test-yard --project subyard-test-yard -- stat -c '%U:%G:%a' /var/lib/subyard/test-vms)" = root:root:700 ] \
    || die 'nested state permissions did not converge'
  ! incus exec yard-test-yard --project subyard-test-yard -- id -nG dev | tr ' ' '\n' \
    | grep -E >/dev/null '^(incus-admin|yard)$' || die 'dev retained a privileged L1 group'
  # Exercise L2 ownership through a synthetic profile, independently of shipped toolchains.
  # shellcheck source=tests/helpers/test-context.sh
  . "$ROOT/tests/helpers/test-context.sh"
  setup_test_repository "$OWNER_ROOT/project-runtime" "$ROOT"
  local descriptor="$OWNER_ROOT/project-runtime/runtime/config/profiles/synthetic/profile.json"
  jq '.default_yards = ["test-yard"]' "$descriptor" > "$descriptor.next"
  chmod 0644 "$descriptor.next"
  mv "$descriptor.next" "$descriptor"
  PROJECT_CONTRACT_BIN="$OWNER_ROOT/project-runtime/runtime/bin/yard" owner_project_contract synthetic
  unset YARD_ENGINE_PATH
  env PATH=/usr/local/sbin:/usr/sbin:/usr/bin:/sbin:/bin ./bin/yard version >/dev/null
  env PATH=/usr/local/sbin:/usr/sbin:/usr/bin:/sbin:/bin ./bin/yard -Y test-yard list >/dev/null
  env PATH=/usr/local/sbin:/usr/sbin:/usr/bin:/sbin:/bin ./bin/yard -Y test-yard status >/dev/null
  ./bin/yard -Y test-yard teardown --yes
  ! incus project show subyard-test-yard >/dev/null 2>&1 || die 'candidate project remains after teardown'
  [ -x "$SUBYARD_HOME/runtime/current/bin/yard" ] \
    || die 'last-yard teardown removed the installed candidate runtime'
  env PATH=/usr/local/sbin:/usr/sbin:/usr/bin:/sbin:/bin \
    "$SUBYARD_HOME/runtime/current/bin/yard" version >/dev/null \
    || die 'installed candidate runtime is unusable after last-yard teardown'
  printf 'ok: VM1 owner, broker reconciliation, lifecycle, Incus and rollback\n'
)

owner_migration() (
  [ "$SUBYARD_E2E_VM" = 1 ] || die 'owner migration lane requires VM1'
  trap owner_cleanup EXIT
  prepare_owner_go_cache
  YARD_BUILD_VERSION="$P0_OWNER_VERSION" dev/build-engine.sh --force >/dev/null
  dev/build-profiles.sh >/dev/null
  ensure_owner_incus
  OWNER_BASELINE_IMAGES="$(incus image list --project default --format csv -c f)"
  OWNER_BASELINE_CAPTURED=1
  incus image info "$OWNER_BASE_IMAGE" --project default >/dev/null 2>&1 \
    || die "cached owner base image $OWNER_BASE_IMAGE is required"
  prepare_owner_image_cache_project subyard-test-yard
  owner_release_contract
  printf 'ok: VM1 supported broker update, rollback and fresh current owner\n'
)

install_peer_wrapper() {
  local wrapper="$PEER_ROOT/yard-wrapper" profile="$HOME/.profile"
  preserve_peer_ssh_config
  [ ! -e "$PEER_YARD_STATE" ] && [ ! -e "$PEER_YARD_BACKUP" ] \
    && [ ! -L "$PEER_YARD_BACKUP" ] || die 'peer yard entry backup is already staged'
  [ ! -d "$PEER_YARD_ENTRY" ] || die 'peer yard entry is a directory'
  install -d -m 0755 "$(dirname "$PEER_YARD_ENTRY")"
  if [ -e "$PEER_YARD_ENTRY" ] || [ -L "$PEER_YARD_ENTRY" ]; then
    printf 'saving\n' > "$PEER_YARD_STATE"
    mv "$PEER_YARD_ENTRY" "$PEER_YARD_BACKUP"
    printf 'saved\n' > "$PEER_YARD_STATE"
  else
    printf 'absent\n' > "$PEER_YARD_STATE"
  fi
  {
    printf '#!/usr/bin/env bash\n# %s\n' "$MARKER"
    # User-service registration must share the real account's manager home.
    printf 'export HOME=%q SUBYARD_OPERATOR_HOME=%q SUBYARD_CONFIG_HOME=%q\n' \
      "$HOME" "$HOME" "$PEER_ROOT/config"
    printf 'export SUBYARD_HOME=%q HOST_BASE=%q RESTRICTED_DISK_PATHS=%q\n' \
      "$PEER_DATA_ROOT" "$PEER_HOST_BASE" "$PEER_HOST_BASE"
    printf 'export SUBYARD_KEYS_ROOT=%q SUBYARD_KEYS_TOOLS_DIR=%q SUBYARD_KEYS_CONSUMER_ROOT=%q\n' \
      "$PEER_KEYS_ROOT" "$PEER_KEYS_TOOLS" "$PEER_KEYS_CONSUMER_ROOT"
    printf 'export SUBYARD_KEYS_SYSTEMD_DIR=%q SUBYARD_KEYS_SYSTEMD_SKIP_ENABLE=1 SUBYARD_NO_AUDIT=1\n' \
      "$PEER_KEYS_SYSTEMD_DIR"
    printf 'case "${1:-}" in keys|_keys-exchange)\n'
    printf '  export YARD_ENGINE_PATH=%q\n' "$PEER_DATA_ROOT/runtime/current/bin/yard-engine"
    printf '  exec %q "$@"\n' "$PEER_ROOT/credentials/runtime/bin/yard"
    printf ';; esac\n'
    printf 'exec %q/yard "$@"\n' "$PEER_ROOT/bin"
  } > "$wrapper"
  chmod 0755 "$wrapper"
  install -m 0755 "$wrapper" "$PEER_YARD_ENTRY"
  if [ -e "$profile" ]; then
    [ -f "$profile" ] && [ ! -L "$profile" ] || die 'peer login profile is unsafe'
    cp -p "$profile" "$PEER_PROFILE_BACKUP"
    printf 'file\n' > "$PEER_PROFILE_STATE"
  else
    printf 'absent\n' > "$PEER_PROFILE_STATE"
  fi
  printf '\n# %s\nPATH="$HOME/.local/bin:$PATH"\nexport PATH\n' "$MARKER" >> "$profile"
  [ "$(bash -lc 'command -v yard')" = "$PEER_YARD_ENTRY" ] \
    || die "login shell does not resolve the peer CLI through $PEER_YARD_ENTRY"
}

remove_peer_wrapper() {
  local state profile="$HOME/.profile"
  [ -e "$PEER_YARD_STATE" ] || return 0
  state="$(cat "$PEER_YARD_STATE")"
  case "$state" in
    saving)
      if [ -e "$PEER_YARD_BACKUP" ] || [ -L "$PEER_YARD_BACKUP" ]; then
        [ ! -e "$PEER_YARD_ENTRY" ] && [ ! -L "$PEER_YARD_ENTRY" ] \
          || die 'refusing to overwrite the user yard entry during interrupted restore'
        mv "$PEER_YARD_BACKUP" "$PEER_YARD_ENTRY"
      fi
      ;;
    saved|absent)
      if [ -e "$PEER_YARD_ENTRY" ] || [ -L "$PEER_YARD_ENTRY" ]; then
        [ -f "$PEER_YARD_ENTRY" ] && grep -Fqx "# $MARKER" "$PEER_YARD_ENTRY" \
          || die 'refusing to remove a non-fixture user yard entry'
        find "$PEER_YARD_ENTRY" -delete
      fi
      if [ "$state" = saved ]; then
        [ -e "$PEER_YARD_BACKUP" ] || [ -L "$PEER_YARD_BACKUP" ] \
          || die 'saved user yard entry is missing'
        mv "$PEER_YARD_BACKUP" "$PEER_YARD_ENTRY"
      else
        [ ! -e "$PEER_YARD_BACKUP" ] && [ ! -L "$PEER_YARD_BACKUP" ] \
          || die 'unexpected user yard entry backup exists'
      fi
      ;;
    *) die 'peer yard entry backup state is invalid' ;;
  esac
  find "$PEER_YARD_STATE" -delete
  if [ -e "$PEER_PROFILE_STATE" ]; then
    state="$(cat "$PEER_PROFILE_STATE")"
    case "$state" in
      absent) find "$profile" -delete ;;
      file) mv -f "$PEER_PROFILE_BACKUP" "$profile" ;;
      *) die 'peer login profile restore state is invalid' ;;
    esac
    find "$PEER_PROFILE_STATE" -delete
  fi
}

preserve_peer_ssh_config() {
  local ssh_config="$HOME/.ssh/config"
  [ ! -e "$PEER_CONFIG_STATE" ] || return 0
  [ ! -L "$HOME/.ssh" ] && [ ! -L "$ssh_config" ] \
    || die 'refusing symlinked SSH config paths'
  if [ -e "$ssh_config" ]; then
    [ -f "$ssh_config" ] && [ -O "$ssh_config" ] || die 'SSH config target is not an operator-owned regular file'
    cp -p -- "$ssh_config" "$PEER_CONFIG_BACKUP"
    printf 'file\t%s\n' "$(stat -c '%a' "$ssh_config")" > "$PEER_CONFIG_STATE"
  else
    printf 'absent\n' > "$PEER_CONFIG_STATE"
  fi
}

bootstrap_peer_keys() {
  SUBYARD_OPERATOR_HOME="$HOME" \
    SUBYARD_CONFIG_HOME="$PEER_ROOT/config" SUBYARD_HOME="$PEER_DATA_ROOT" \
    HOST_BASE="$PEER_HOST_BASE" RESTRICTED_DISK_PATHS="$PEER_HOST_BASE" \
    SUBYARD_KEYS_ROOT="$PEER_KEYS_ROOT" SUBYARD_KEYS_TOOLS_DIR="$PEER_KEYS_TOOLS" \
    SUBYARD_KEYS_SYSTEMD_DIR="$PEER_KEYS_SYSTEMD_DIR" SUBYARD_KEYS_SYSTEMD_SKIP_ENABLE=1 \
    "$PEER_ROOT/bin/yard" _keys-init >/dev/null
}

reexec_with_incus_group() {
	local resume_mode="$1" command resume_script="$ROOT/dev/e2e/p0-guest.sh"
	command -v sg >/dev/null 2>&1 || die 'sg is required to activate incus-admin membership'
	if [ "$resume_mode" = peer-prepare-resume ]; then
		resume_script="$PEER_ROOT/src/dev/e2e/p0-guest.sh"
		[ -r "$resume_script" ] || die 'stable peer source is unavailable for incus-admin resume'
	fi
	printf -v command 'exec env SUBYARD_E2E_VM=%q bash %q %q %q %q' \
		"$SUBYARD_E2E_VM" "$resume_script" "$resume_mode" "$TOKEN" "$PEER_IP"
	exec sg incus-admin -c "$command"
}

run_incus_installer() {
  local state_root="$1" storage_path="$2"; shift 2
  (
    local bootstrap_root="$P0_CAPACITY_STATE_ROOT/incus-bootstrap" bootstrap_rc=0
    p0_capacity_prepare_subtree "$bootstrap_root"
    trap 'bootstrap_rc=$?; p0_capacity_remove_subtree "$bootstrap_root" || bootstrap_rc=3; exit "$bootstrap_rc"' EXIT
    # shellcheck source=tests/helpers/test-context.sh
    . "$ROOT/tests/helpers/test-context.sh"
    setup_test_context "$bootstrap_root"
    export SUBYARD_USER
    SUBYARD_USER="$(id -un)"
    export SUBYARD_OPERATOR_HOME="$HOME"
    export SUBYARD_CONFIG_DIR="$ROOT/config"
    # Bootstrap config/data stay operator-owned; persistent Incus parents may be root-owned.
    export STORAGE_PATH="$storage_path"
    set -a
    # shellcheck source=config/host.env
    . "$ROOT/config/host.env"
    set +a
    prepare_test_incus_dispatcher "$ROOT" || exit
    MIN_INCUS_VER=6.0.7 bash "$ROOT/scripts/01-install-incus.sh" "$@"
  )
}

expected_p0_incus_apparmor_dropin() {
  printf '%s\n' \
    '# Managed by Subyard P0: the retained KVM guest is the outer security boundary.' \
    '[Service]' \
    'Environment=INCUS_SECURITY_APPARMOR=false' \
    'TimeoutStartSec=45s'
}

reconcile_p0_incus_apparmor_compat() {
  local current expected temporary
  expected="$(expected_p0_incus_apparmor_dropin)"
  if sudo -n test -e "$P0_INCUS_APPARMOR_DROPIN"; then
    current="$(sudo -n cat "$P0_INCUS_APPARMOR_DROPIN")"
    [ "$current" = "$expected" ] \
      || die "refusing foreign Incus compatibility drop-in $P0_INCUS_APPARMOR_DROPIN"
  fi
  temporary="$(mktemp "$P0_CAPACITY_STATE_ROOT/.incus-compat.XXXXXX")"
  printf '%s\n' "$expected" > "$temporary"
  sudo -n install -d -m 0755 "$(dirname "$P0_INCUS_APPARMOR_DROPIN")"
  sudo -n install -m 0644 "$temporary" "$P0_INCUS_APPARMOR_DROPIN"
  find "$temporary" -delete
  sudo -n systemctl daemon-reload
  timeout --foreground 120 sudo -n systemctl restart incus.service \
    || die 'failed to restart Incus with the P0 AppArmor compatibility boundary'
  timeout --foreground 120 incus admin waitready \
    || die 'Incus did not become ready with the P0 AppArmor compatibility boundary'
}

restore_p0_incus_apparmor_default() {
  local current expected
  sudo -n test -e "$P0_INCUS_APPARMOR_DROPIN" || return 0
  expected="$(expected_p0_incus_apparmor_dropin)"
  current="$(sudo -n cat "$P0_INCUS_APPARMOR_DROPIN")"
  [ "$current" = "$expected" ] \
    || die "refusing foreign Incus compatibility drop-in $P0_INCUS_APPARMOR_DROPIN"
  sudo -n find "$P0_INCUS_APPARMOR_DROPIN" -delete
  sudo -n systemctl daemon-reload
  if sudo -n systemctl is-active --quiet incus.service; then
    timeout --foreground 120 sudo -n systemctl restart incus.service \
      || die 'failed to restore the default Incus AppArmor boundary'
    timeout --foreground 120 incus admin waitready \
      || die 'Incus did not become ready with its default AppArmor boundary'
  fi
}

# Acceptance runs on the supported daemon line: LTS 6.0 (6.0.x) at or above the product minimum.
# `incus --version` reports the client package, which can differ from the running
# daemon until it restarts, so the check reads the daemon's own server version.
P0_INCUS_DAEMON_MIN=6.0.7
P0_INCUS_DAEMON_NEXT_LINE=6.1
assert_incus_daemon_line() {
  local version
  version="$(incus query /1.0 | python3 -c 'import json,sys; print(json.load(sys.stdin)["environment"]["server_version"])')" \
    || die 'could not read the running Incus daemon version'
  dpkg --validate-version "$version" >/dev/null 2>&1 \
    || die "the running Incus daemon reported an invalid version: $version"
  dpkg --compare-versions "$version" ge "$P0_INCUS_DAEMON_MIN" \
    && dpkg --compare-versions "$version" lt "$P0_INCUS_DAEMON_NEXT_LINE" \
    || die "acceptance requires the LTS 6.0 daemon >= $P0_INCUS_DAEMON_MIN, got $version (client $(incus --version))"
  printf '  [ ok ] VM%s: Incus daemon %s (client %s)\n' "$SUBYARD_E2E_VM" "$version" "$(incus --version)"
}

ensure_incus() {
	local state_root="$1" install_marker="${2:-}" resume_mode="$3"
	local storage_path="${4:-$state_root/incus/storage}"
	if command -v incus >/dev/null 2>&1 \
		&& ! id -nG | tr ' ' '\n' | grep -x >/dev/null incus-admin \
		&& id -nG "$(id -un)" | tr ' ' '\n' | grep -x >/dev/null incus-admin; then
		reexec_with_incus_group "$resume_mode"
	fi
	if incus info >/dev/null 2>&1; then
    if ! dpkg --compare-versions "$(incus --version)" ge "$P0_INCUS_DAEMON_MIN"; then
      printf '  [ .. ] VM%s: upgrading Incus to the supported LTS\n' "$SUBYARD_E2E_VM"
      run_incus_installer "$state_root" "$storage_path" --yes --zabbly --upgrade-only
      dpkg --compare-versions "$(incus --version)" ge "$P0_INCUS_DAEMON_MIN" \
        || die "Incus upgrade did not reach $P0_INCUS_DAEMON_MIN"
    fi
    if incus storage show default --project default >/dev/null 2>&1 \
      && incus network show incusbr0 --project default >/dev/null 2>&1; then
      return 0
    fi
		[ -z "$install_marker" ] || printf '%s\n' "$MARKER" > "$install_marker"
    printf '  [ .. ] VM%s: restoring the Incus owner API\n' "$SUBYARD_E2E_VM"
    run_incus_installer "$state_root" "$storage_path" --yes --zabbly
    return
  fi
  if command -v incus >/dev/null 2>&1 || [ -S /var/lib/incus/unix.socket ]; then
    [ -z "$install_marker" ] || printf '%s\n' "$MARKER" > "$install_marker"
    printf '  [ .. ] VM%s: reconciling a partial Incus installation\n' "$SUBYARD_E2E_VM"
    run_incus_installer "$state_root" "$storage_path" --yes --zabbly
    id -nG | tr ' ' '\n' | grep -x >/dev/null incus-admin || reexec_with_incus_group "$resume_mode"
    return
  fi
	[ -z "$install_marker" ] || printf '%s\n' "$MARKER" > "$install_marker"
	printf '  [ .. ] VM%s: initializing the Incus owner API\n' "$SUBYARD_E2E_VM"
	run_incus_installer "$state_root" "$storage_path" --yes --zabbly
	id -nG | tr ' ' '\n' | grep -x >/dev/null incus-admin || reexec_with_incus_group "$resume_mode"
}

ensure_owner_incus() {
  local resume_mode="${1:-owner}"
  p0_capacity_prepare_platform_root
  # Storage ancestors may belong to root; bootstrap state belongs to the operator.
  ensure_incus "$P0_CAPACITY_PLATFORM_ROOT" '' "$resume_mode" \
    "$P0_CAPACITY_PLATFORM_ROOT/incus/incus/storage"
  if [ "$resume_mode" = fixture-platform-apparmor ]; then
    restore_p0_incus_apparmor_default
  else
    reconcile_p0_incus_apparmor_compat
  fi
  assert_incus_daemon_line
}
ensure_peer_incus() {
  ensure_incus "$PEER_STATE_ROOT/incus-home" "$PEER_INCUS_MARKER" peer-prepare-resume
  peer_incus_ready
}
# A group re-exec resumes peer preparation after ensure_incus; it must pass the same checks.
peer_incus_ready() {
  reconcile_p0_incus_apparmor_compat
  assert_incus_daemon_line
}

cleanup_peer_incus() {
	local fingerprint source
  [ -e "$PEER_INCUS_MARKER" ] || return 0
  [ "$(cat "$PEER_INCUS_MARKER" 2>/dev/null)" = "$MARKER" ] \
    || die 'refusing to clean unmarked peer Incus state'
  [ -z "$(incus list --all-projects --format csv -c n)" ] \
    || die 'peer Incus still has instances'
	if incus storage show default --project default >/dev/null 2>&1; then
		source="$(incus storage get default source --project default)"
		case "$source" in
			"$PEER_STATE_ROOT/incus-home/storage"|"$PEER_STATE_ROOT/incus-home/incus/storage") ;;
			*)
				p0_capacity_require_persistent_path "$source" incus-default-pool
				return
				;;
		esac
		if incus query "/1.0/profiles/default?project=default" 2>/dev/null | jq -e '.devices | has("eth0")' >/dev/null; then
			incus profile device remove default eth0 --project default >/dev/null
		fi
		if incus query "/1.0/profiles/default?project=default" 2>/dev/null | jq -e '.devices | has("root")' >/dev/null; then
			incus profile device remove default root --project default >/dev/null
		fi
		while IFS= read -r fingerprint; do
			[ -n "$fingerprint" ] || continue
			incus image delete "$fingerprint" --project default >/dev/null
		done < <(incus image list --project default --format csv -c f)
		incus network show incusbr0 --project default >/dev/null 2>&1 \
			&& incus network delete incusbr0 --project default >/dev/null
		incus storage delete default --project default >/dev/null
	fi
	[ ! -e "$PEER_STATE_ROOT/incus-home" ] \
		|| sudo -n find "$PEER_STATE_ROOT/incus-home" -depth -delete
}

peer_prepare() {
  valid_ip "$PEER_IP" || die 'peer IP is invalid'
  peer_clean
  p0_capacity_reset_build_cache
  p0_capacity_prepare_subtree "$PEER_STATE_ROOT"
  install -d -m 0700 "$PEER_ROOT/src" "$PEER_ROOT/home" "$PEER_ROOT/config/yards"
	printf '%s\n' "$MARKER" > "$PEER_ROOT/.subyard-p0-marker"
  install -d -m 0700 "$PEER_DATA_ROOT" "$PEER_HOST_BASE" "$PEER_KEYS_ROOT" \
    "$PEER_KEYS_TOOLS" "$PEER_KEYS_CONSUMER_ROOT"
	cp -a "$ROOT/." "$PEER_ROOT/src/"
	ensure_peer_incus
	peer_prepare_finish
}

peer_ssh() {
	ssh -i "$PEER_SSH_DIR/id_ed25519" \
		-o BatchMode=yes -o IdentitiesOnly=yes -o StrictHostKeyChecking=yes \
		-o UserKnownHostsFile="$PEER_SSH_DIR/known_hosts" -o GlobalKnownHostsFile=/dev/null \
		-o ConnectTimeout=8 -o ConnectionAttempts=3 \
		-o ServerAliveInterval=5 -o ServerAliveCountMax=2 "$@"
}

peer_prepare_finish() {
  local release="$PEER_STATE_ROOT/releases" version="1.0.0-p0.peer.vm.$SUBYARD_E2E_VM"
  p0_capacity_use_build_cache
	[ -r "$PEER_ROOT/src/tests/helpers/source-control-plane.sh" ] \
		|| die 'stable peer source is incomplete after incus-admin resume'
  install -d -m 0700 "$PEER_SSH_DIR"
  if [ ! -e "$PEER_SSH_DIR/id_ed25519" ] && [ ! -e "$PEER_SSH_DIR/id_ed25519.pub" ]; then
    ssh-keygen -q -t ed25519 -N '' -C "$MARKER-vm$SUBYARD_E2E_VM" \
      -f "$PEER_SSH_DIR/id_ed25519"
  fi
  [ -s "$PEER_SSH_DIR/id_ed25519" ] && [ -s "$PEER_SSH_DIR/id_ed25519.pub" ] \
    || die 'synthetic peer SSH identity is incomplete'
  install -d -m 0700 "$release" "$PEER_ROOT/bin"
  if [ -e "$PEER_ROOT/src/.subyard-acceptance/candidate.json" ]; then
    # shellcheck source=tests/helpers/release-candidate.sh
    . "$PEER_ROOT/src/tests/helpers/release-candidate.sh"
    release_candidate_prepare "$PEER_ROOT/src" >/dev/null
    version="$(jq -er '.version' "$PEER_ROOT/src/.subyard-acceptance/candidate.json")"
    cp -a "$PEER_ROOT/src/.subyard-acceptance/release/." "$release/"
  else
    "$PEER_ROOT/src/dev/package-engine.sh" --output-dir "$release" --version "$version" >/dev/null
  fi
  printf 'p0-guest: peer stage=install-release vm=%s\n' "$SUBYARD_E2E_VM"
  HOME="$PEER_ROOT/home" SUBYARD_HOME="$PEER_DATA_ROOT" \
    SUBYARD_KEYS_SYSTEMD_DIR="$PEER_KEYS_SYSTEMD_DIR" SUBYARD_KEYS_SYSTEMD_SKIP_ENABLE=1 \
    SUBYARD_CONFIG_HOME="$PEER_ROOT/config" YARD_BIN_DIR="$PEER_ROOT/bin" \
    YARD_SHELL_RC="$PEER_ROOT/home/.bashrc" YARD_LOGIN_RC="$PEER_ROOT/home/.profile" \
    YARD_RELEASE_BASE_URL="file://$release" YARD_RELEASE_VERSION="$version" \
    PATH=/usr/local/sbin:/usr/sbin:/usr/bin:/sbin:/bin \
    "$release/subyard-install.sh" --yes >/dev/null
  [ "$(readlink "$PEER_ROOT/bin/yard")" = "$PEER_DATA_ROOT/runtime/current/bin/yard" ] \
    && [ "$("$PEER_ROOT/bin/yard" version)" = "yard $version" ] \
    || die 'peer standalone release is not active'
  (
    # Keep the synthetic declaration outside the installed immutable release.
    # shellcheck source=tests/helpers/test-context.sh
    . "$PEER_ROOT/src/tests/helpers/test-context.sh"
    setup_test_repository "$PEER_ROOT/credentials" "$PEER_DATA_ROOT/runtime/current" \
      "$PEER_DATA_ROOT/runtime/current/bin/yard-engine"
    [ "$("$PEER_ROOT/credentials/runtime/bin/yard" version)" = "yard $version" ] \
      || die 'synthetic credential runtime did not select the installed peer engine'
  )
  (
    # shellcheck source=tests/helpers/test-context.sh
    . "$PEER_ROOT/src/tests/helpers/test-context.sh"
    setup_test_context "$PEER_ROOT"
    set -a
    # shellcheck source=config/host.env
    . "$PEER_ROOT/src/config/host.env"
    set +a
    SUBYARD_HOME="$PEER_DATA_ROOT" SUBYARD_KEYS_TOOLS_DIR="$PEER_KEYS_TOOLS" \
      bash "$PEER_DATA_ROOT/runtime/current/scripts/install-key-tools.sh" -y >/dev/null
  )
  printf 'p0-guest: peer stage=keys-bootstrap vm=%s\n' "$SUBYARD_E2E_VM"
  bootstrap_peer_keys
  install_peer_wrapper
  printf 'ok: VM%s local cross-owner fixture staged\n' "$SUBYARD_E2E_VM"
}

peer_yard_start() {
  (
    base_image=images:debian/13
    exec </dev/null
    [ "$SUBYARD_E2E_VM" = 2 ] || die 'remote project target requires VM2'
    if [ -e "$PEER_REAL_YARD_MARKER" ]; then
      [ "$(cat "$PEER_REAL_YARD_MARKER" 2>/dev/null)" = "$MARKER" ] \
        || die 'real peer yard resume marker is invalid'
    else
      printf '%s\n' "$MARKER" > "$PEER_REAL_YARD_MARKER"
    fi
    if [ "${SHIFT_MODE:-}" = acl ]; then
      # shellcheck source=tests/helpers/incus-seed-remote.bash
      . "$ROOT/tests/helpers/incus-seed-remote.bash"
      trap 'status=$?; e2e_seed_close || { [ "$status" != 0 ] || status=3; }; exit "$status"' EXIT
      e2e_seed_open "$PEER_ROOT" subyard-e2e-debian-13-minimal-container /usr/bin/incus || die 'cannot serve the seeded peer image'
      base_image="${seed_image:?loopback image unavailable}"
    fi
    install -d -m 0700 "$PEER_ROOT/config"
    printf 'AGENTS=none\nSSH_PORT=3222\nDEV_UID=1001\nBASE_IMAGE=%s\nBASE_IMAGE_FALLBACK=%s\nSUBYARD_KEYS_CONSUMER_ROOT=%s\n' \
      "$base_image" "$base_image" "$PEER_KEYS_CONSUMER_ROOT" > "$PEER_ROOT/config/config.env"
    chmod 0600 "$PEER_ROOT/config/config.env"
    timeout --foreground "${P0_PEER_YARD_TIMEOUT:-1800}" "$PEER_YARD_ENTRY" init --yes
    # Exercise convergence on the existing yard only after fresh init succeeds.
    timeout --foreground "${P0_PEER_YARD_TIMEOUT:-1800}" "$PEER_YARD_ENTRY" init --yes
    "$PEER_YARD_ENTRY" check --host
    "$PEER_YARD_ENTRY" start --yes
    printf 'ok: VM2 release-installed remote yard is running\n'
  )
}

# The clean release install converges: the read-only installation check is ok.
peer_installation_check() {
  local report
  [ "$SUBYARD_E2E_VM" = 2 ] || die 'peer installation check requires VM2'
  report="$("$PEER_YARD_ENTRY" check --json </dev/null)" \
    && jq -e '.status == "ok"' <<<"$report" >/dev/null \
    || die "installation check of the clean peer install is not ok: $report"
  printf 'ok: VM2 installation check of the clean install is ok\n'
}

peer_info() {
  local identity host type blob comment extra
  [ "$(cat "$PEER_ROOT/.subyard-p0-marker" 2>/dev/null)" = "$MARKER" ] \
    || die 'cross-owner fixture marker is missing'
  read -r type blob comment extra < "$PEER_SSH_DIR/id_ed25519.pub"
  [ "$type" = ssh-ed25519 ] && [[ "$blob" =~ ^[A-Za-z0-9+/=]+$ ]] \
    && [ "$comment" = "$MARKER-vm$SUBYARD_E2E_VM" ] && [ -z "$extra" ] \
    || die 'synthetic peer public key is invalid'
  identity="$type $blob $comment"
  host="$(normalized_ed25519 "$(sudo -n cat /etc/ssh/ssh_host_ed25519_key.pub)")" \
    || die 'VM SSH host key is unavailable or invalid'
  printf 'identity\t%s\nhost\t%s\n' "$identity" "$host"
}

peer_authorize() {
  local type blob comment extra normalized_host authorized="$HOME/.ssh/authorized_keys"
  valid_ip "$PEER_IP" || die 'peer IP is invalid'
  read -r type blob comment extra <<<"$PEER_PUBLIC_KEY"
  [ "$type" = ssh-ed25519 ] && [[ "$blob" =~ ^[A-Za-z0-9+/=]+$ ]] \
    && [[ "$comment" =~ ^$MARKER-vm[12]$ ]] && [ -z "$extra" ] \
    || die 'peer synthetic public key is invalid'
  normalized_host="$(normalized_ed25519 "$PEER_HOST_KEY")" \
    || die 'peer SSH host key is invalid'
  [ ! -L "$HOME/.ssh" ] && [ ! -L "$authorized" ] \
    || die 'refusing symlinked SSH authorization paths'
  install -d -m 0700 "$HOME/.ssh" "$PEER_SSH_DIR"
  if [ ! -e "$PEER_AUTH_STATE" ]; then
    if [ -e "$authorized" ]; then
      [ -f "$authorized" ] || die 'SSH authorization target is not a regular file'
      printf 'file\t%s\n' "$(stat -c '%a' "$authorized")" > "$PEER_AUTH_STATE"
    else
      printf 'absent\n' > "$PEER_AUTH_STATE"
    fi
  fi
  touch "$authorized"
  chmod 0600 "$authorized"
  grep -Fqx "$PEER_PUBLIC_KEY" "$authorized" || printf '%s\n' "$PEER_PUBLIC_KEY" >> "$authorized"
  printf '%s\n' "$PEER_PUBLIC_KEY" > "$PEER_SSH_DIR/authorized-peer.pub"
  printf '%s %s\n' "$PEER_IP" "$normalized_host" > "$PEER_SSH_DIR/known_hosts"
  chmod 0600 "$PEER_SSH_DIR/authorized-peer.pub" "$PEER_SSH_DIR/known_hosts"
  install -d -m 0700 "$PEER_ROOT/home/.ssh"
  install -m 0600 "$PEER_SSH_DIR/id_ed25519" "$PEER_ROOT/home/.ssh/id_ed25519"
  install -m 0644 "$PEER_SSH_DIR/id_ed25519.pub" "$PEER_ROOT/home/.ssh/id_ed25519.pub"
  printf '%s %s\n' "$PEER_IP" "$normalized_host" > "$PEER_ROOT/home/.ssh/known_hosts"
  chmod 0600 "$PEER_ROOT/home/.ssh/known_hosts"
}

peer_probe() {
  valid_ip "$PEER_IP" || die 'peer IP is invalid'
  printf '  [ .. ] VM%s: probing synthetic SSH path to %s\n' "$SUBYARD_E2E_VM" "$PEER_IP"
  peer_ssh "dev@$PEER_IP" -- true \
    || die "synthetic SSH path to $PEER_IP failed"
  printf 'ok: VM%s synthetic cross-owner SSH path verified\n' "$SUBYARD_E2E_VM"
}

remove_peer_authorization() {
  local authorized="$HOME/.ssh/authorized_keys" peer_key state mode extra temp
  [ -r "$PEER_SSH_DIR/authorized-peer.pub" ] || return 0
  read -r state mode extra < "$PEER_AUTH_STATE" \
    || die 'SSH authorization restore state is missing'
  [ -z "$extra" ] || die 'SSH authorization restore state is invalid'
  case "$state" in
    absent) [ -z "$mode" ] || die 'SSH authorization restore state is invalid' ;;
    file) [[ "$mode" =~ ^[0-7]{3,4}$ ]] || die 'SSH authorization restore mode is invalid' ;;
    *) die 'SSH authorization restore state is invalid' ;;
  esac
  peer_key="$(cat "$PEER_SSH_DIR/authorized-peer.pub")"
  [ -f "$authorized" ] && [ ! -L "$authorized" ] \
    || die 'synthetic peer authorization target is unavailable or unsafe'
  temp="$(mktemp "$HOME/.ssh/.authorized-keys.XXXXXX")"
  awk -v key="$peer_key" '$0 != key' "$authorized" > "$temp"
  chmod 0600 "$temp"
  mv -f "$temp" "$authorized"
  if [ "$state" = absent ] && [ ! -s "$authorized" ]; then
    find "$authorized" -delete
  elif [ "$state" = file ]; then
    chmod "$mode" "$authorized"
  fi
}

append_frame() { # json file
  local payload="$1" file="$2" hex
  hex="$(printf '%08x' "${#payload}")"
  { printf '%b' "\\x${hex:0:2}\\x${hex:2:2}\\x${hex:4:2}\\x${hex:6:2}"; printf '%s' "$payload"; } >> "$file"
}

decode_frames() { # framed-input json-lines-output
  local input="$1" output="$2" offset=0 total header size
  total="$(stat -c '%s' "$input")"; : > "$output"
  while [ "$offset" -lt "$total" ]; do
    header="$(dd if="$input" bs=1 skip="$offset" count=4 status=none | od -An -tx1 | tr -d ' \n')"
    [ "${#header}" = 8 ] || die 'RPC frame header is truncated'
    size=$((16#$header)); [ $((offset + 4 + size)) -le "$total" ] || die 'RPC frame body is truncated'
    dd if="$input" bs=1 skip=$((offset + 4)) count="$size" status=none >> "$output"
    printf '\n' >> "$output"
    offset=$((offset + 4 + size))
  done
}

peer_rpc() {
  local request response body expected_version
  expected_version="1.0.0-p0.peer.vm.$((3 - SUBYARD_E2E_VM))"
  if [ -e "$PEER_ROOT/src/.subyard-acceptance/candidate.json" ]; then
    expected_version="$(jq -er '.version | select(type == "string" and length > 0)' \
      "$PEER_ROOT/src/.subyard-acceptance/candidate.json")"
  fi
  valid_ip "$PEER_IP" || die 'peer IP is invalid'
  request="$PEER_ROOT/rpc-request"; response="$PEER_ROOT/rpc-response"; body="$PEER_ROOT/rpc-body"
  : > "$request"
  append_frame '{"version":1,"type":"request","id":"negotiate","method":"rpc.negotiate"}' "$request"
  append_frame '{"version":1,"type":"request","id":"projects","method":"project.list"}' "$request"
  peer_ssh "dev@$PEER_IP" -- "$PEER_YARD_ENTRY" -Y default rpc --stdio \
    < "$request" > "$response"
  decode_frames "$response" "$body"
  jq -e --arg version "$expected_version" \
    'select(.id=="negotiate" and .error==null and .result.version==1 and .result.engineVersion==$version)' \
    "$body" >/dev/null \
    || die 'cross-owner negotiation failed'

  jq -s -e 'any(.[]; .id=="projects" and .type=="response" and .error==null and
    any(.result.projects[]; .projectId=="project-5"))' "$body" >/dev/null \
    || die 'deployed selected-yard RPC did not return the synced owner project'
  # The completed SSH session disconnects before a fresh session resynchronizes.

  : > "$request"
  append_frame '{"version":1,"type":"request","id":"negotiate","method":"rpc.negotiate"}' "$request"
  append_frame '{"version":1,"type":"request","id":"snapshot","method":"system.snapshot"}' "$request"
  peer_ssh "dev@$PEER_IP" -- "$PEER_YARD_ENTRY" -Y default rpc --stdio \
    < "$request" > "$response"
  decode_frames "$response" "$body"
  if ! jq -s -e 'any(.[]; .id=="negotiate" and .error==null) and
    any(.[]; .id=="snapshot" and .type=="event" and .event=="snapshot.ready") and
    any(.[]; .id=="snapshot" and .type=="response" and .error==null and .result.revision>=1)' \
    "$body" >/dev/null; then
    printf 'p0-guest: resync frames:\n' >&2
    sed -n '1,12p' "$body" >&2
    die 'RPC did not renegotiate and resync after disconnect'
  fi
  printf 'ok: VM%s deployed selected-yard RPC and reconnect resync\n' "$SUBYARD_E2E_VM"
}

peer_credentials() {
  local expected credential remote_hash source_hash
  [ "$SUBYARD_E2E_VM" = 1 ] || die 'credential controller requires VM1'
  valid_ip "$PEER_IP" || die 'peer IP is invalid'
  expected="$PEER_ROOT/synthetic-credential"
  printf 'subyard-synthetic-p0-cross-owner\n' > "$expected"; chmod 0600 "$expected"
  "$PEER_YARD_ENTRY" keys trust @peer --yes >/dev/null
  "$PEER_YARD_ENTRY" keys add p0-cross-owner --kind file --zone p0-cross-owner \
    --consumer synthetic-consumer --file "$expected" --yes >/dev/null
  credential="$("$PEER_YARD_ENTRY" keys list | awk -F '\t' '$8=="p0-cross-owner" {print $1}')"
  [ -n "$credential" ] || die 'cross-owner credential was not created'
  "$PEER_YARD_ENTRY" keys sync @peer --now --yes >/dev/null
  peer_ssh "dev@$PEER_IP" -- bash -lc \
    "$(printf '%q' 'yard keys materialize p0-cross-owner --yes')" >/dev/null
  source_hash="$(sha256sum "$expected" | awk '{print $1}')"
  remote_hash="$(peer_ssh "dev@$PEER_IP" -- sha256sum \
    "/home/dev/.cache/subyard-p0-$TOKEN/peer/consumer/fixture/p0-cross-owner.env" \
    | awk '{print $1}')"
  [ "$source_hash" = "$remote_hash" ] || die 'cross-owner credential materialization differs'
  "$PEER_YARD_ENTRY" keys revoke "$credential" --yes >/dev/null
  "$PEER_YARD_ENTRY" keys sync @peer --now --yes >/dev/null
  peer_ssh "dev@$PEER_IP" -- bash -lc \
    "$(printf '%q' 'yard keys materialize p0-cross-owner --yes')" >/dev/null
  ! peer_ssh "dev@$PEER_IP" -- test -e \
    "/home/dev/.cache/subyard-p0-$TOKEN/peer/consumer/fixture/p0-cross-owner.env" \
    || die 'revoked cross-owner credential remains materialized'
  "$PEER_YARD_ENTRY" remote remove peer --yes >/dev/null
  printf 'ok: real cross-owner credential trust, sync and revoke\n'
  peer_protected_input
  peer_credentials_by_host_id
}

# A program on the controller stores a value on the owner over its pinned SSH
# connection. A connection cut before the last byte stores nothing; one cut
# after it may have stored the value, once, and leaves the ledger writable.
# These commands run the installed release, so the consumer is one it declares.
peer_protected_input() {
  local value="$PEER_ROOT/protected-input" label=p0-protected-input stored credential
  ssh-keygen -q -t rsa -b 2048 -m PEM -N '' -C "$label" -f "$value"
  protected_input() { # mode label zone consumer
    python3 "$ROOT/dev/e2e/protected-input-client.py" "$1" "$value" "$2" "$3" "$4" -- \
      ssh -i "$PEER_SSH_DIR/id_ed25519" -o BatchMode=yes -o IdentitiesOnly=yes -o StrictHostKeyChecking=yes \
      -o UserKnownHostsFile="$PEER_SSH_DIR/known_hosts" -o GlobalKnownHostsFile=/dev/null -o ConnectTimeout=8 \
      "dev@$PEER_IP" -- "$PEER_YARD_ENTRY" -Y default rpc --protected-input
  }
  peer_keys() { peer_ssh "dev@$PEER_IP" -- "$PEER_YARD_ENTRY" -Y default keys "$@"; }
  protected_input cut-before p0-cut-before p0-cut-before none || die 'the owner refused the value before the cut'
  protected_input cut-after p0-cut-after p0-cut-after none || die 'the owner refused the value before the cut'
  # Both writes end by themselves; one that is still running would make the next plan stale.
  for _ in $(seq 60); do
    peer_ssh "dev@$PEER_IP" -- pgrep -f '[-]-protected-input' >/dev/null || break
    sleep 1
  done
  protected_input store "$label" global github-app-key || die 'the owner did not store the protected input'
  stored="$(peer_keys list)"
  ! grep -Fq p0-cut-before <<<"$stored" || die 'a value with a missing byte was stored'
  [ "$(grep -Fc p0-cut-after <<<"$stored")" -le 1 ] || die 'a value was stored twice after a lost connection'
  credential="$(awk -F '\t' -v label="$label" '$8==label {print $1}' <<<"$stored")"
  [ -n "$credential" ] || die 'the protected input is not listed on the owner'
  peer_keys materialize global --yes >/dev/null
  [ "$(sha256sum < "$value")" = "$(peer_ssh "dev@$PEER_IP" -- cat \
    "/home/dev/.cache/subyard-p0-$TOKEN/peer/consumer/github/connection.json" | sha256sum)" ] \
    || die 'the stored value differs from the protected input'
  peer_keys revoke "$credential" --yes >/dev/null
  peer_keys materialize global --yes >/dev/null
  find "$value" "$value.pub" -delete
  printf 'ok: protected input over a pinned SSH connection, cut before and after its bytes\n'
}

# The connected host is trusted by its HostID, without a legacy remote route.
peer_credentials_by_host_id() {
  local host request="$PEER_ROOT/trust-request" response="$PEER_ROOT/trust-response" body="$PEER_ROOT/trust-body"
  "$PEER_YARD_ENTRY" host add "dev@$PEER_IP" --yes >/dev/null
  host="$("$PEER_YARD_ENTRY" host list | awk -v dest="dev@$PEER_IP" '$2==dest {print $1}')"
  [ -n "$host" ] || die 'host add did not register the peer owner'
  "$PEER_YARD_ENTRY" keys trust "@$host" --yes >/dev/null
  : > "$request"
  append_frame '{"version":1,"type":"request","id":"negotiate","method":"rpc.negotiate"}' "$request"
  append_frame '{"version":1,"type":"request","id":"status","method":"credential.status"}' "$request"
  "$PEER_YARD_ENTRY" -Y default rpc --stdio < "$request" > "$response"
  decode_frames "$response" "$body"
  jq -s -e --arg host "$host" '
    any(.[]; .id=="negotiate" and (.result.capabilities | index("credential-trust-v1"))) and
    any(.[]; .id=="status" and .error==null and (.result.self.signingFingerprint | startswith("SHA256:")) and
      any(.result.peers[]; .hostId==$host and .role=="active" and .failed==false and .lastSuccess>0 and
        (.signingFingerprint | startswith("SHA256:"))))' "$body" >/dev/null \
    || die 'credential.status does not identify the host trusted by HostID'
  printf 'ok: connected host trusted by HostID over its pinned SSH key\n'
}

peer_projects() {
  local source="$PEER_ROOT/project" remote_pwd inventory copies owner_selector="e2e-vm-2/default"
  local ssh_config="$HOME/.ssh/config"
  local include="Include $HOME/.ssh/subyard-peer.config"
  [ "$SUBYARD_E2E_VM" = 1 ] || die 'remote project controller requires VM1'
  valid_ip "$PEER_IP" || die 'peer IP is invalid'
  install -d -m 0700 "$source"
  printf '%s\nbase\n' "$MARKER" > "$source/result.txt"
  [ ! -L "$HOME/.ssh" ] && [ ! -L "$ssh_config" ] \
    || die 'refusing symlinked SSH config paths'
  install -d -m 0700 "$HOME/.ssh"
  touch "$ssh_config"
  chmod 0600 "$ssh_config"
  grep -Fqx "$include" "$ssh_config" || printf '%s\n' "$include" >> "$ssh_config"
  "$PEER_YARD_ENTRY" remote add peer "dev@$PEER_IP" --yes >/dev/null
  "$PEER_YARD_ENTRY" -Y peer _project-state upsert project project sync yard >/dev/null
  "$PEER_YARD_ENTRY" -Y peer sync "$source" --yes >/dev/null
  printf '%s\nsecond\n' "$MARKER" > "$source/result.txt"
  "$PEER_YARD_ENTRY" -Y peer sync "$source" --yes >/dev/null
  "$PEER_YARD_ENTRY" -Y "$owner_selector" shell project-2 --yes -- grep -Fxq base result.txt
  "$PEER_YARD_ENTRY" -Y "$owner_selector" shell project-3 --yes -- grep -Fxq second result.txt
  printf '%s\nconcurrent\n' "$MARKER" > "$source/result.txt"
  copies="$(project_contract_sync_pair "$PEER_ROOT" "$PEER_YARD_ENTRY" -Y peer sync "$source" --yes)"
  inventory="$("$PEER_YARD_ENTRY" list)"
  awk -v copies="$copies" '
    $1 ~ /^project-[2-5]$/ { count[$1]++ }
    END { exit !(count["project-2"] == 1 && count["project-3"] == 1 &&
                 count["project-4"] == 1 && count["project-5"] == copies - 1) }
  ' <<<"$inventory" || die 'remote same-source sync inventory disagrees with the launch results'
  if [ "$copies" = 1 ]; then
    "$PEER_YARD_ENTRY" -Y peer sync "$source" --yes >/dev/null
    "$PEER_YARD_ENTRY" -Y "$owner_selector" shell project-5 --yes -- grep -Fxq concurrent result.txt
  fi
  remote_pwd="$("$PEER_YARD_ENTRY" -Y "$owner_selector" shell project-2 --yes -- pwd)"
  case "$remote_pwd" in /srv/workspaces/*/src) ;; *) die 'remote shell did not enter the synced project' ;; esac
  [ "$remote_pwd" = /srv/workspaces/project-2/src ] \
    || die "remote shell entered unexpected canonical path $remote_pwd"
  "$PEER_YARD_ENTRY" -Y "$owner_selector" shell project-2 --yes -- \
    sh -c 'printf "remote-mutated\n" >> result.txt'
  "$PEER_YARD_ENTRY" -Y "$owner_selector" shell project-2 --yes -- \
    grep -Fqx remote-mutated result.txt
  "$PEER_YARD_ENTRY" -Y "$owner_selector" shell project-3 --yes -- \
    grep -Fxq second result.txt
  printf 'ok: remote owner allocated independent same-source sync copies\n'
}

peer_projects_offline() {
  local source="$PEER_ROOT/project" inventory rc
  local owner_config="$HOME/.ssh/subyard-peer.config"
  local owner_backup="$PEER_ROOT/home/.ssh/subyard-peer.config.online"
  [ "$SUBYARD_E2E_VM" = 1 ] || die 'remote project controller requires VM1'
  ssh -O exit yard-peer >/dev/null 2>&1 || true
  cp -p "$owner_config" "$owner_backup"
  {
    printf 'Host *\n    HostName 127.0.0.1\n    Port 9\n'
    cat "$owner_backup"
  } > "$owner_config"
  set +e
  inventory="$("$PEER_YARD_ENTRY" list --live 2>&1)"
  rc=$?
  set -e
  mv -f "$owner_backup" "$owner_config"
  if [ "$rc" != 0 ]; then
    printf 'p0-guest: offline aggregate inventory (status=%s):\n%s\n' \
      "$rc" "$inventory" >&2
    die "aggregate list returned $rc for an offline owner"
  fi
  grep -Fqi stale <<<"$inventory" \
    || die "offline owner did not expose its last snapshot as stale: $inventory"
  grep -Eq '(^|[[:space:]])project-5([[:space:]]|$)' <<<"$inventory" \
    || die 'offline owner lost its explicit stale project snapshot'
  printf 'ok: offline owner returned zero with an explicit stale snapshot\n'
}

peer_projects_finish() {
  local inventory owner_selector="e2e-vm-2/default"
  [ "$SUBYARD_E2E_VM" = 1 ] || die 'remote project controller requires VM1'
  inventory="$("$PEER_YARD_ENTRY" list --live)"
  grep -Eq '(^|[[:space:]])project-5([[:space:]]|$)' <<<"$inventory" \
    || die 'force refresh did not recover the remote owner inventory'
  "$PEER_YARD_ENTRY" -Y "$owner_selector" remove project-2 --yes >/dev/null
  "$PEER_YARD_ENTRY" -Y "$owner_selector" shell project-3 --yes -- grep -Fxq second result.txt
  for project in project-3 project-4 project-5; do
    "$PEER_YARD_ENTRY" -Y "$owner_selector" remove "$project" --yes >/dev/null
  done
  "$PEER_YARD_ENTRY" -Y peer _project-state unregister project
  inventory="$("$PEER_YARD_ENTRY" list --live)"
  ! grep -Eq '(^|[[:space:]])project(-[2-5])?([[:space:]]|$)' <<<"$inventory" \
    || die 'authoritative replacement retained a removed ghost project'
  printf 'ok: force refresh recovered and authoritative deletion left no ghost project\n'
  printf 'ok: release-installed remote add, sync and two project shells\n'
}

peer_deny() {
  local authorized="$HOME/.ssh/authorized_keys" peer_key temp
  [ "$SUBYARD_E2E_VM" = 2 ] || die 'peer denial target requires VM2'
  peer_key="$(cat "$PEER_SSH_DIR/authorized-peer.pub")"
  temp="$(mktemp "$HOME/.ssh/.authorized-keys.XXXXXX")"
  awk -v key="$peer_key" '$0 != key' "$authorized" > "$temp"
  chmod 0600 "$temp"
  mv -f "$temp" "$authorized"
}

peer_allow() {
  local authorized="$HOME/.ssh/authorized_keys" peer_key
  [ "$SUBYARD_E2E_VM" = 2 ] || die 'peer authorization target requires VM2'
  peer_key="$(cat "$PEER_SSH_DIR/authorized-peer.pub")"
  grep -Fqx "$peer_key" "$authorized" || printf '%s\n' "$peer_key" >> "$authorized"
  chmod 0600 "$authorized"
}

remove_peer_ssh_include() {
  local ssh_config="$HOME/.ssh/config"
  local include="Include $HOME/.ssh/subyard-peer.config"
  local state mode extra temporary
  [ -e "$PEER_CONFIG_STATE" ] || return 0
  read -r state mode extra < "$PEER_CONFIG_STATE" \
    || die 'SSH config restore state is missing'
  [ -z "$extra" ] || die 'SSH config restore state is invalid'
  case "$state" in
    absent) [ -z "$mode" ] || die 'SSH config restore state is invalid' ;;
    file) [[ "$mode" =~ ^[0-7]{3,4}$ ]] || die 'SSH config restore mode is invalid' ;;
    *) die 'SSH config restore state is invalid' ;;
  esac
  # Smoke skips credential cleanup, which normally removes this remote alias.
  if [ -e "$PEER_ROOT/config/yards/peer/config.env" ] || [ -L "$PEER_ROOT/config/yards/peer/config.env" ]; then
    "$PEER_YARD_ENTRY" remote remove peer --yes >/dev/null
  fi
  [ "$state" != absent ] || [ -e "$ssh_config" ] || return 0
  [ -f "$ssh_config" ] && [ ! -L "$ssh_config" ] \
    || die 'SSH config restore target is unavailable or unsafe'
  temporary="$(mktemp "$HOME/.ssh/.config.XXXXXX")"
  if grep -vxF "$include" "$ssh_config" > "$temporary"; then :; else
    [ "$?" = 1 ] || die 'could not remove the fixture SSH include'
  fi
  chmod 0600 "$temporary"
  mv -f "$temporary" "$ssh_config"
  if [ "$state" = absent ] && [ ! -s "$ssh_config" ]; then
    find "$ssh_config" -delete
  elif [ "$state" = file ]; then
    [ -f "$PEER_CONFIG_BACKUP" ] && [ ! -L "$PEER_CONFIG_BACKUP" ] && [ -O "$PEER_CONFIG_BACKUP" ] \
      || die 'SSH config backup is unavailable or unsafe'
    temporary="$(mktemp "$HOME/.ssh/.config.XXXXXX")"
    cp -p -- "$PEER_CONFIG_BACKUP" "$temporary"
    mv -f -- "$temporary" "$ssh_config"
  fi
}

cleanup_peer_yard() {
  [ -e "$PEER_REAL_YARD_MARKER" ] || return 0
  [ "$(cat "$PEER_REAL_YARD_MARKER" 2>/dev/null)" = "$MARKER" ] \
    || die 'refusing to clean unmarked real peer yard'
  "$PEER_YARD_ENTRY" teardown --yes >/dev/null
  find "$PEER_REAL_YARD_MARKER" -delete
}

peer_clean() {
  remove_peer_authorization
  cleanup_peer_yard
  remove_peer_ssh_include
  remove_peer_wrapper
  cleanup_peer_incus
  clean_peer_data
  clean_tree "$PEER_ROOT" "$MARKER"
}

recover_stale_test_default_pool() {
  local source state status used_by used_by_entries rc project
  local stale_root='' marker='' expected_marker='' markerless_registration=''
  local name token=''
  local recover_existing_p0=0
  local query_timeout="${P0_E2E_INCUS_QUERY_TIMEOUT:-120}"
  command -v incus >/dev/null 2>&1 || return 0
  if p0_capacity_query_default_pool state "$query_timeout"; then
    rc=0
  else
    rc=$?
  fi
  case "$rc" in
    0) ;;
    2) return "$rc" ;;
    *) return 0 ;;
  esac
  source="$(sed -n 's/^  source: //p' <<<"$state")"
  case "$source" in
    /tmp/subyard-hermes-profile.*/storage)
      [ ! -e "$source" ] || return 0
      ;;
    /var/tmp/subyard-nested-teardown.*/storage)
      [ ! -e "$source" ] || return 0
      stale_root="${source%/storage}"
      marker="$stale_root/.marker"
      expected_marker=nested-teardown-e2e-v1
      ;;
    "$HOME"/.cache/subyard-p0-*/owner/subyard/incus/storage)
      stale_root="${source%/owner/subyard/incus/storage}"
      name="${stale_root##*/}"
      token="${name#subyard-p0-}"
      [[ "$token" =~ ^[0-9]+$ ]] \
        || die "refusing stale P0 pool with an invalid allocation path at $source"
      [ "$token" != "$P0_CAPACITY_TOKEN" ] || return 0
      marker="$stale_root/.subyard-p0-marker"
      expected_marker="subyard-p0-$token"
      markerless_registration="$stale_root/owner/config/yards/test-yard.env"
      if [ -e "$source" ] || [ -L "$source" ]; then
        [ -d "$source" ] && [ ! -L "$source" ] \
          || die "refusing unsafe stale P0 pool source at $source"
        ! pgrep -u "$(id -u)" -f "$stale_root" >/dev/null 2>&1 \
          || die "stale P0 pool still has an active process: $stale_root"
        recover_existing_p0=1
      fi
      ;;
    "$HOME"/.cache/subyard-p0-*/peer/incus-home/storage)
      stale_root="${source%/peer/incus-home/storage}"
      name="${stale_root##*/}"
      token="${name#subyard-p0-}"
      [[ "$token" =~ ^[0-9]+$ ]] \
        || die "refusing stale P0 pool with an invalid allocation path at $source"
      [ "$token" != "$P0_CAPACITY_TOKEN" ] || return 0
      marker="$stale_root/.subyard-p0-marker"
      expected_marker="subyard-p0-$token"
      if [ -e "$source" ] || [ -L "$source" ]; then
        [ -d "$source" ] && [ ! -L "$source" ] \
          || die "refusing unsafe stale P0 pool source at $source"
        ! pgrep -u "$(id -u)" -f "$stale_root" >/dev/null 2>&1 \
          || die "stale P0 pool still has an active process: $stale_root"
        recover_existing_p0=1
      fi
      ;;
    "$HOME"/.cache/subyard-p0-*/peer/incus-home/incus/storage)
      stale_root="${source%/peer/incus-home/incus/storage}"
      name="${stale_root##*/}"
      token="${name#subyard-p0-}"
      [[ "$token" =~ ^[0-9]+$ ]] \
        || die "refusing stale P0 pool with an invalid allocation path at $source"
      [ "$token" != "$P0_CAPACITY_TOKEN" ] || return 0
      marker="$stale_root/.subyard-p0-marker"
      expected_marker="subyard-p0-$token"
      if [ -e "$source" ] || [ -L "$source" ]; then
        [ -d "$source" ] && [ ! -L "$source" ] \
          || die "refusing unsafe stale P0 pool source at $source"
        ! pgrep -u "$(id -u)" -f "$stale_root" >/dev/null 2>&1 \
          || die "stale P0 pool still has an active process: $stale_root"
        recover_existing_p0=1
      fi
      ;;
    *) return 0 ;;
  esac
  if [ -n "$stale_root" ] && { [ -e "$stale_root" ] || [ -L "$stale_root" ]; }; then
    [ -d "$stale_root" ] && [ ! -L "$stale_root" ] \
      && [ "$(cat "$marker" 2>/dev/null)" = "$expected_marker" ] \
      || die "refusing unmarked stale test pool root at $stale_root"
  fi
  status="$(sed -n 's/^status: //p' <<<"$state")"
  case "$status" in
    Unavailable) ;;
    Created) [ "$recover_existing_p0" = 1 ] \
      || die "refusing to recover an active stale test pool at $source" ;;
    *) die "refusing to recover an active stale test pool at $source" ;;
  esac
  if [ -n "$token" ]; then
    for project in subyard-e2e-yard subyard-test-yard; do
      incus project show "$project" >/dev/null 2>&1 || continue
      reclaim_owner_project_residue \
        "$project" "$expected_marker" "$markerless_registration"
    done
    state="$(timeout --foreground "$query_timeout" \
      incus storage show default --project default 2>/dev/null)"
    used_by_entries="$(sed -n '/^used_by:$/,/^status:/s/^- //p' <<<"$state")"
    if [ "$used_by_entries" = /1.0/profiles/default ]; then
      [ "$(incus profile device get default root pool --project default 2>/dev/null)" = default ] \
        || die 'refusing stale P0 pool with a foreign default root device'
      incus profile device remove default root --project default >/dev/null
      state="$(timeout --foreground "$query_timeout" \
        incus storage show default --project default 2>/dev/null)"
    fi
  fi
  status="$(sed -n 's/^status: //p' <<<"$state")"
  used_by="$(sed -n 's/^used_by: //p' <<<"$state")"
  [ "$used_by" = '[]' ] \
    || die "refusing to recover an active stale test pool at $source"
  case "$status" in
    Unavailable) ;;
    Created) [ "$recover_existing_p0" = 1 ] \
      || die "refusing to recover an active stale test pool at $source" ;;
    *) die "refusing to recover an active stale test pool at $source" ;;
  esac
  printf '  [ .. ] VM%s: removing unused stale test pool at %s\n' \
    "$SUBYARD_E2E_VM" "$source"
  timeout --foreground 120 incus storage delete default --project default >/dev/null
}

recover_stale_real_incus_fixture() {
  local inventory active_rc
  command -v incus >/dev/null 2>&1 || return 0
  inventory="$(timeout --foreground 30 incus project list --format csv -c n)" \
    || die 'cannot inspect real-Incus fixture inventory'
  grep -Fxq -e subyard-p0-real-incus -e subyard-p0-acl <<<"$inventory" || return 0
  if timeout --foreground 10 pgrep -f -- '(^|/)p0-real-incus[.]sh([[:space:]]|$)' \
    >/dev/null 2>&1; then
    die 'real-Incus fixture still has an active process'
  else
    active_rc=$?
  fi
  [ "$active_rc" = 1 ] || die 'cannot determine whether real-Incus fixture is active'
  printf '  [ .. ] VM%s: recovering marker-owned real-Incus fixture\n' "$SUBYARD_E2E_VM"
  timeout --signal=TERM --kill-after=10 900 \
    bash "$ROOT/dev/e2e/p0-real-incus.sh" --cleanup-only
  inventory="$(timeout --foreground 30 incus project list --format csv -c n)" \
    || die 'cannot verify real-Incus fixture recovery'
  ! grep -Fxq -e subyard-p0-real-incus -e subyard-p0-acl <<<"$inventory" \
    || die 'real-Incus fixture remains after recovery'
}

capacity_preflight() {
  # Fresh bases install Incus without granting the operator membership yet.
  # Give only this recovery process access; yard init still owns membership.
  if command -v incus >/dev/null 2>&1 && [ "$(id -u)" != 0 ] \
    && ! id -nG | tr ' ' '\n' | grep -x >/dev/null incus-admin; then
    p0_reexec_incus_group \
      P0_E2E_INCUS_QUERY_TIMEOUT,P0_SOURCE_RECOVERY_QUERY_TIMEOUT_SECONDS,P0_SOURCE_RECOVERY_TIMEOUT_SECONDS,P0_SOURCE_RECOVERY_KILL_AFTER_SECONDS,P0_REAL_INCUS_COMMAND_TIMEOUT,P0_REAL_INCUS_OBSERVE_TIMEOUT,P0_REAL_INCUS_CLEANUP_WAIT_SECONDS,P0_REAL_INCUS_CLEANUP_POLL_SECONDS,P0_REAL_INCUS_DELETE_RETRY_SECONDS \
      "$ROOT/dev/e2e/p0-guest.sh" capacity-preflight "$TOKEN"
  fi
  recover_stale_real_incus_fixture
  recover_stale_test_default_pool
  p0_capacity_preflight
  record_network_baseline
}

# The release smoke clears only yard network policy this run created: before
# the run's first phase, record whether the host had any. A read that fails
# records unknown, which owns nothing.
record_network_baseline() {
  local baseline="$P0_CAPACITY_STATE_ROOT/network-baseline" key value tables state=new
  [ ! -e "$baseline" ] || return 0
  if command -v incus >/dev/null 2>&1; then
    for key in network_policy network_pairs network_services; do
      value="$(timeout "${P0_E2E_INCUS_QUERY_TIMEOUT:-120}" incus project get default "user.subyard.$key")" \
        || { state=unknown; break; }
      [ -z "$value" ] || state=retained
    done
  fi
  if [ "$state" = new ]; then
    if tables="$(sudo -n nft list tables inet)"; then
      ! grep -Fxq 'table inet subyard_egress' <<<"$tables" || state=retained
    else
      state=unknown
    fi
  fi
  printf '%s\n' "$state" > "$baseline"
  printf '  [ ok ] VM%s network baseline=%s\n' "$SUBYARD_E2E_VM" "$state"
}

dependency_verify() {
  local command revision='legacy'
  local -a required=(curl git go jq rg shellcheck ssh sudo tar timeout zsh)
  if [ -r /var/lib/subyard/e2e-dependencies.revision ]; then
    revision="$(cat /var/lib/subyard/e2e-dependencies.revision)"
    [[ "$revision" =~ ^subyard-test-vms-dependencies-v[0-9]+$ ]] \
      || die 'dependency baseline revision is invalid'
    required+=(make)
  elif ! command -v make >/dev/null; then
    printf '  [warn] VM%s legacy broker baseline has no make; candidate reconciliation is required\n' \
      "$SUBYARD_E2E_VM"
  fi
  for command in "${required[@]}"; do
    command -v "$command" >/dev/null || die "dependency baseline misses $command"
  done
  printf 'ok: VM%s dependency baseline revision=%s go=%s shellcheck=%s\n' \
    "$SUBYARD_E2E_VM" "$revision" "$(GOTOOLCHAIN=local go env GOVERSION)" "$(shellcheck --version | awk 'NR == 2 {print $2}')"
}

dependency_bootstrap() (
  local cold_root="$P0_CAPACITY_STATE_ROOT/dependency-bootstrap" rc
  local download_pid='' deadline="${P0_DEPENDENCY_BOOTSTRAP_TIMEOUT:-1200}"
  local heartbeat="${P0_DEPENDENCY_HEARTBEAT_SECONDS:-30}" started
  cleanup_dependency_bootstrap() {
    # Capture the exit status before local resets it.
    rc=$?
    local cleanup_failed=0
    trap - EXIT INT TERM
    set +e
    if [ -n "$download_pid" ]; then
      kill -TERM "$download_pid" >/dev/null 2>&1 || true
      wait "$download_pid" >/dev/null 2>&1 || true
    fi
    p0_capacity_remove_subtree "$cold_root" || cleanup_failed=1
    p0_capacity_remove_build_cache || cleanup_failed=1
    p0_capacity_remove_root_if_empty || cleanup_failed=1
    [ "$cleanup_failed" = 0 ] || rc=3
    exit "$rc"
  }
  [[ "$deadline" =~ ^[1-9][0-9]*$ ]] || die 'dependency bootstrap timeout is invalid'
  [[ "$heartbeat" =~ ^[1-9][0-9]*$ ]] || die 'dependency heartbeat interval is invalid'
  dependency_verify
  p0_capacity_reset_build_cache
  p0_capacity_prepare_subtree "$cold_root"
  trap cleanup_dependency_bootstrap EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  install -d -m 0700 "$cold_root/modules"
  printf '%s\n' "$P0_CAPACITY_MARKER" > "$cold_root/modules/.subyard-p0-marker"
  started=$SECONDS
  printf '  [ .. ] VM%s cold Go dependency download started deadline=%ss\n' \
    "$SUBYARD_E2E_VM" "$deadline"
  GOMODCACHE="$cold_root/modules" GOCACHE="$P0_CAPACITY_BUILD_CACHE" \
    timeout --signal=TERM --kill-after=10 "$deadline" bash -c '
      for attempt in 1 2 3; do
        go mod download && exit 0
        [ "$attempt" = 3 ] && break
        delay=$((attempt * 5))
        printf "dependency download failed (attempt %s/3); retrying in %ss\n" \
          "$attempt" "$delay" >&2
        sleep "$delay"
      done
      exit 1
    ' &
  download_pid=$!
  while kill -0 "$download_pid" >/dev/null 2>&1; do
    sleep "$heartbeat"
    kill -0 "$download_pid" >/dev/null 2>&1 || break
    printf '  [ .. ] VM%s cold Go dependency download heartbeat elapsed=%ss\n' \
      "$SUBYARD_E2E_VM" "$((SECONDS - started))"
  done
  wait "$download_pid"
  download_pid=''
  printf 'ok: VM%s cold Go dependency bootstrap passed\n' "$SUBYARD_E2E_VM"
)

# Restore the host network baseline the run's preflight recorded as new. Without that record
# the run owns no host network policy; a policy kept against it is not a clean host.
restore_recorded_network_baseline() {
  [ "$(cat "$P0_CAPACITY_STATE_ROOT/network-baseline" 2>/dev/null || true)" = new ] || return 0
  command -v incus >/dev/null 2>&1 && incus info >/dev/null 2>&1 || return 0
  p0_capacity_restore_network_baseline
}

# Credential sync units in the operator's default unit directory whose receipt names a yard
# binary of this run: its state root, its peer root, the current run worktree, or a run
# worktree an earlier phase of this run already removed (worktrees never outlive their phase).
# A later phase observes those units as the host key tools and cannot inspect their runtime.
P0_DEFAULT_KEY_UNITS="$HOME/.config/systemd/user"
p0_key_units_owned() {
  local receipt="$P0_DEFAULT_KEY_UNITS/.subyard-keys-sync.json" yard
  [ -f "$receipt" ] && [ ! -L "$receipt" ] || return 1
  yard="$(jq -er '.yard | strings' "$receipt" 2>/dev/null)" || return 1
  case "/$yard/" in */../*|*/./*) return 1 ;; esac
  case "$yard" in
    "$P0_CAPACITY_STATE_ROOT"/*|"$PEER_ROOT"/*|"$ROOT"/*) return 0 ;;
    /var/tmp/subyard-worktree.*/*)
      local worktree="${yard#/var/tmp/}"
      worktree="/var/tmp/${worktree%%/*}"
      [ ! -e "$worktree" ] && [ ! -L "$worktree" ] && return 0 ;;
  esac
  return 1
}

p0_user_systemctl() {
  XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/run/user/$(id -u)}" systemctl --user "$@" >/dev/null 2>&1
}

remove_p0_key_units() {
  local name
  p0_key_units_owned || return 0
  # A loaded or enabled unit is stopped first; a missing user manager leaves nothing loaded.
  p0_user_systemctl disable --now subyard-keys-sync.timer subyard-keys-sync.service || true
  for name in timers.target.wants/subyard-keys-sync.timer subyard-keys-sync.timer \
    subyard-keys-sync.service .subyard-keys-sync.json; do
    [ ! -e "$P0_DEFAULT_KEY_UNITS/$name" ] && [ ! -L "$P0_DEFAULT_KEY_UNITS/$name" ] \
      || find "$P0_DEFAULT_KEY_UNITS/$name" -maxdepth 0 -delete || return
  done
  p0_user_systemctl daemon-reload || true
}

capacity_verify_cleanup() {
  local path project leftover sidecar
  restore_p0_incus_apparmor_default
  restore_recorded_network_baseline || die 'the host network policy this run created remains'
  ! p0_key_units_owned \
    || die "P0 credential sync units remain in $P0_DEFAULT_KEY_UNITS"
  # The baseline is restored; a later phase starts from it without the record.
  if [ -f "$P0_CAPACITY_STATE_ROOT/network-baseline" ]; then
    p0_capacity_assert_root_marker
    find "$P0_CAPACITY_STATE_ROOT/network-baseline" -maxdepth 0 -type f -delete
    p0_capacity_remove_root_if_empty
  fi
  [ ! -e "$P0_CAPACITY_STATE_ROOT.subyard-p0-cleanup" ] \
    && [ ! -L "$P0_CAPACITY_STATE_ROOT.subyard-p0-cleanup" ] \
    || die "P0 cleanup receipt remains: $P0_CAPACITY_STATE_ROOT.subyard-p0-cleanup"
  [ ! -e "$P0_CAPACITY_STATE_ROOT" ] \
    || die "P0 state root remains after cleanup: $P0_CAPACITY_STATE_ROOT"
  for path in "$OWNER_TEST_VMS_SINK" "$OWNER_TEST_VMS_SINK_SERVICE" "$OWNER_TEST_VMS_SINK_TIMER"; do
    [ ! -e "$path" ] && [ ! -L "$path" ] || die "P0 sink artifact remains: $path"
    for sidecar in native-install.lock native-custody.json; do
      [ ! -e "${path%/*}/.${path##*/}.$sidecar" ] && [ ! -L "${path%/*}/.${path##*/}.$sidecar" ] \
        || die "P0 sink custody artifact remains: $path"
    done
  done
  [ ! -e "$HOME/.cache/subyard-p0-peer-$TOKEN" ] \
    || die 'legacy peer data root remains after cleanup'
  for path in \
    "/tmp/subyard-p0-peer-$TOKEN" \
    "/tmp/subyard-p0-project-$TOKEN" \
    "/tmp/subyard-p0-rename-base-$TOKEN" \
    "/tmp/subyard-p0-go-cache-$TOKEN" \
    "/tmp/subyard-p0-source-$TOKEN.tar.gz" \
    "/var/tmp/subyard-p0-source-release-$TOKEN" \
    "/var/tmp/subyard-p0-newer-release-$TOKEN" \
    "/var/tmp/subyard-p0-power-systemd-$TOKEN"; do
    [ ! -e "$path" ] && [ ! -L "$path" ] \
      || die "legacy or transient P0 state remains after cleanup: $path"
  done
  [ -z "$(find /tmp -maxdepth 1 -name 'subyard-p0-incus.*' -print -quit)" ] \
    || die 'real-Incus transient directory remains after cleanup'
  [ -z "$(find /var/tmp -maxdepth 1 -type d -name 'subyard-nested-teardown.*' -print -quit)" ] \
    || die 'nested-teardown transient directory remains after cleanup'
  [ -z "$(find /tmp -maxdepth 1 -type d -name 'subyard-e2e-systemd255.*' -print -quit)" ] \
    || die 'systemd 255 transient directory remains after cleanup'
  [ -z "$(find /tmp -maxdepth 1 \
    -name "subyard-p0-power-sudoers-$TOKEN.*" -print -quit)" ] \
    || die 'power-systemd temporary sudoers file remains after cleanup'
  [ -z "$(find /run/systemd/system -maxdepth 1 \
    -name 'subyard-e2e-power-reconciler-systemd-*' -print -quit)" ] \
    || die 'power reconciler systemd unit residue remains after cleanup'
  [ -z "$(find /run -maxdepth 1 \
    \( -name 'subyard-e2e-power-reconciler-systemd-*' \
       -o -name 'subyard-e2e-power-reconciler-systemd-*.sh' \) -print -quit)" ] \
    || die 'power reconciler runtime residue remains after cleanup'
  [ -z "$(find /usr/local/libexec -maxdepth 1 \
    -name 'subyard-e2e-power-reconciler-systemd-*.sh' -print -quit 2>/dev/null)" ] \
    || die 'power reconciler executable residue remains after cleanup'
  if command -v incus >/dev/null 2>&1 && incus info >/dev/null 2>&1; then
    leftover="$(incus project list --format csv -c n \
      | awk '!found && /^subyard-nested-e2e-/ { print; found=1 }')"
    [ -z "$leftover" ] || die "nested-teardown project remains after cleanup: $leftover"
    leftover="$(incus storage list --project default --format csv -c n \
      | awk '!found && /^nested-e2e-/ { print; found=1 }')"
    [ -z "$leftover" ] || die "nested-teardown pool remains after cleanup: $leftover"
    leftover="$(incus network list --project default --format csv -c n \
      | awk '!found && /^ne[a-z0-9]{6,8}br0$/ { print; found=1 }')"
    [ -z "$leftover" ] || die "nested-teardown network remains after cleanup: $leftover"
    ! incus storage show "$PEER_INCUS_POOL" --project default >/dev/null 2>&1 \
      || die "P0 Incus pool remains after cleanup: $PEER_INCUS_POOL"
    for project in subyard-p0-real-incus subyard-p0-acl subyard-e2e-yard subyard-test-yard subyard; do
      ! incus project show "$project" >/dev/null 2>&1 \
        || die "P0 Incus project remains after cleanup: $project"
    done
    leftover="$(incus project list --format csv -c n \
      | awk '!found && /^subyard-systemd255-/ { print; found=1 }')"
    [ -z "$leftover" ] || die "systemd 255 project remains after cleanup: $leftover"
    if incus storage show default --project default >/dev/null 2>&1; then
      p0_capacity_require_persistent_path \
        "$(incus storage get default source --project default)" incus-default-pool
    fi
  fi
  ! id "subyardpower$TOKEN" >/dev/null 2>&1 \
    || die "power-systemd fixture user remains after cleanup: subyardpower$TOKEN"
  [ ! -e "/etc/sudoers.d/subyard-p0-power-systemd-$TOKEN" ] \
    && [ ! -L "/etc/sudoers.d/subyard-p0-power-systemd-$TOKEN" ] \
    || die 'power-systemd sudoers fixture remains after cleanup'
  [ ! -e "/home/subyardpower$TOKEN" ] && [ ! -L "/home/subyardpower$TOKEN" ] \
    || die 'power-systemd fixture home remains after cleanup'
  if [ -L /etc/systemd/system/multi-user.target.wants/subyard-power-reconcile.service ]; then
    [ -e /etc/systemd/system/multi-user.target.wants/subyard-power-reconcile.service ] \
      || die 'dangling power reconciler enablement remains after cleanup'
  fi
  printf '  [ ok ] Go caches after lane reusable_modules=%s default_build=%s\n' \
    "$(p0_capacity_cache_bytes "$P0_CAPACITY_MODULE_CACHE")" \
    "$(p0_capacity_cache_bytes "$P0_CAPACITY_DEFAULT_BUILD_CACHE")"
  printf 'ok: VM%s exact P0 state, pools, projects and releases removed\n' \
    "$SUBYARD_E2E_VM"
}

  case "$MODE" in
  capacity-preflight) capacity_preflight ;;
  capacity-verify-cleanup) capacity_verify_cleanup ;;
  dependency-verify) dependency_verify ;;
  dependency-bootstrap) dependency_bootstrap ;;
  nested-teardown)
    p0_capacity_use_build_cache
    ensure_owner_incus nested-teardown
    bash dev/e2e/nested-teardown-data-boundary.sh
    ;;
  fixture-platform|fixture-platform-apparmor|real-incus)
    p0_capacity_use_build_cache
    ensure_owner_incus "$MODE"
    if [ "$MODE" = real-incus ]; then
      bash dev/e2e/p0-real-incus.sh
    else
      bash dev/e2e/p0-real-incus.sh --prepare-only
    fi
    p0_capacity_remove_build_cache
    p0_capacity_remove_root_if_empty
    ;;
  newer-release)
    p0_capacity_use_build_cache
    ensure_owner_incus newer-release
    bash dev/e2e/p0-real-incus.sh --prepare-only
    bash dev/e2e/release-transition-newer-release-replacement.sh "$TOKEN"
    p0_capacity_remove_build_cache
    p0_capacity_remove_root_if_empty
    ;;
  profile-resource)
    p0_capacity_use_build_cache
    ensure_owner_incus profile-resource
    bash dev/e2e/bind-resource-profile.sh
    p0_capacity_remove_build_cache
    p0_capacity_remove_root_if_empty
    ;;
  owner) owner ;;
  owner-migration) owner_migration ;;
  peer-prepare) peer_prepare ;;
  peer-prepare-resume) peer_incus_ready; peer_prepare_finish ;;
  peer-info) peer_info ;;
  peer-authorize) peer_authorize ;;
  peer-probe) peer_probe ;;
  peer-yard-start) peer_yard_start ;;
  peer-installation-check) peer_installation_check ;;
  peer-projects) peer_projects ;;
  peer-projects-offline) peer_projects_offline ;;
  peer-projects-finish) peer_projects_finish ;;
  peer-deny) peer_deny ;;
  peer-allow) peer_allow ;;
  peer-rpc) peer_rpc ;;
  peer-credentials) peer_credentials ;;
  peer-clean) peer_clean ;;
  *) die 'unknown P0 guest mode' ;;
esac
