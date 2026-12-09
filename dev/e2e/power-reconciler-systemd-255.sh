#!/usr/bin/env bash
# Verify an incompatible synthetic unit and candidate boot on Ubuntu 24.04/systemd 255.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=dev/e2e/lib-incus-file.sh
. "$ROOT/dev/e2e/lib-incus-file.sh"
exec </dev/null
RUN_ID="${SUBYARD_E2E_RUN_ID:-}"
PROJECT="subyard-systemd255-$RUN_ID"
INSTANCE="systemd255-$RUN_ID"
MARKER="subyard-e2e-systemd255-v1 run=$RUN_ID"
IMAGE_SOURCE="images:ubuntu/24.04/cloud"
IMAGE_ALIAS="subyard-e2e-ubuntu-24.04-systemd255-container"
CANDIDATE_TEMPLATE="$ROOT/config/systemd/subyard-power-reconcile.service.in"
INCOMPATIBLE_UNIT="subyard-e2e-power-incompatible-$RUN_ID.service"
CANDIDATE_UNIT="subyard-e2e-power-candidate-$RUN_ID.service"
INSTALL_UNIT="subyard-e2e-power-install-$RUN_ID.service"
INSTALL_UNIT_PATH="/etc/systemd/system/$INSTALL_UNIT"
INSTALL_ROOT="/var/tmp/subyard-e2e-power-install-$RUN_ID"
INSTALL_ARCHIVE="$INSTALL_ROOT.tar.gz"
INSTALL_RECONCILER_PATH="/usr/local/libexec/subyard-e2e-power-$RUN_ID/reconciler"
TEMPORARY=''
BUILD_CACHE=''
PROJECT_CREATED=0
INCUS_COMMAND_TIMEOUT="${SUBYARD_SYSTEMD255_INCUS_TIMEOUT_SECONDS:-30}"
INCUS_IMAGE_TIMEOUT="${SUBYARD_SYSTEMD255_IMAGE_TIMEOUT_SECONDS:-900}"
INCUS_LAUNCH_TIMEOUT="${SUBYARD_SYSTEMD255_LAUNCH_TIMEOUT_SECONDS:-600}"
INCUS_RESTART_TIMEOUT="${SUBYARD_SYSTEMD255_RESTART_TIMEOUT_SECONDS:-300}"
INCUS_KILL_AFTER_SECONDS=10
INCUS_BINARY=''

die() { printf 'power-reconciler-systemd-255: %s\n' "$*" >&2; exit 2; }

case "${SUBYARD_E2E_VM:-}" in
  1|2) ;;
  *) die 'run on an allocated P0 worker VM through the retained P0 lease' ;;
esac
[[ "$RUN_ID" =~ ^[0-9a-f]{8}$ ]] \
  || die 'the allocated run ID must be eight hexadecimal characters'
for command in incus sed sudo tar jq sha256sum; do
  command -v "$command" >/dev/null 2>&1 || die "$command is required"
done
INCUS_BINARY="$(command -v incus)"
sudo -n true || die 'passwordless sudo is required on the disposable VM'
[ -r "$CANDIDATE_TEMPLATE" ] \
  || die 'power reconciler unit templates are unavailable'
[[ "$INCUS_COMMAND_TIMEOUT" =~ ^[1-9][0-9]*$ ]] \
  || die 'SUBYARD_SYSTEMD255_INCUS_TIMEOUT_SECONDS must be a positive integer'
[[ "$INCUS_IMAGE_TIMEOUT" =~ ^[1-9][0-9]*$ ]] \
  || die 'SUBYARD_SYSTEMD255_IMAGE_TIMEOUT_SECONDS must be a positive integer'
[[ "$INCUS_LAUNCH_TIMEOUT" =~ ^[1-9][0-9]*$ ]] \
  || die 'SUBYARD_SYSTEMD255_LAUNCH_TIMEOUT_SECONDS must be a positive integer'
[[ "$INCUS_RESTART_TIMEOUT" =~ ^[1-9][0-9]*$ ]] \
  || die 'SUBYARD_SYSTEMD255_RESTART_TIMEOUT_SECONDS must be a positive integer'

run_incus() {
  local deadline="$1"
  shift
  local binary="$INCUS_BINARY" socket=/var/lib/incus/unix.socket
  if [ -S "$socket" ] && [ ! -w "$socket" ]; then
    timeout --signal=TERM --kill-after="$INCUS_KILL_AFTER_SECONDS" "$deadline" \
      sudo -n "$binary" "$@"
  else
    timeout --signal=TERM --kill-after="$INCUS_KILL_AFTER_SECONDS" "$deadline" \
      "$binary" "$@"
  fi
}

bounded_incus() { run_incus "$INCUS_COMMAND_TIMEOUT" "$@"; }
cache_image_incus() {
  run_incus "$INCUS_IMAGE_TIMEOUT" image copy "$IMAGE_SOURCE" local: \
    --alias "$IMAGE_ALIAS" --target-project default
}
launch_incus() { run_incus "$INCUS_LAUNCH_TIMEOUT" launch "$@"; }
restart_incus() { run_incus "$INCUS_RESTART_TIMEOUT" restart "$@"; }

run_with_progress() {
  local label="$1" interval="${E2E_PROGRESS_INTERVAL:-10}" ticker rc started=$SECONDS
  shift
  printf '  [ .. ] %s\n' "$label"
  (
    local sleeper=''
    trap '[ -z "$sleeper" ] || kill "$sleeper" 2>/dev/null; exit 0' TERM
    while :; do
      sleep "$interval" &
      sleeper=$!
      wait "$sleeper" || exit 0
      sleeper=''
      printf '  [ .. ] %s (still working, %ss elapsed)\n' \
        "$label" "$((SECONDS - started))"
    done
  ) &
  ticker=$!
  if "$@"; then rc=0; else rc=$?; fi
  kill "$ticker" 2>/dev/null || true
  wait "$ticker" 2>/dev/null || true
  return "$rc"
}

assert_owned_project() {
  [ "$(bounded_incus project get "$PROJECT" user.subyard.systemd255 2>/dev/null)" = \
    "$MARKER" ]
}

assert_owned_instance() {
  bounded_incus config show "$INSTANCE" --project "$PROJECT" >/dev/null 2>&1 \
    || return 1
  [ "$(bounded_incus config get "$INSTANCE" user.subyard.systemd255 \
    --project "$PROJECT" 2>/dev/null)" = "$MARKER" ]
}

delete_marked_instance() {
  local attempt
  for attempt in 1 2 3; do
    bounded_incus config show "$INSTANCE" --project "$PROJECT" >/dev/null 2>&1 \
      || return 0
    assert_owned_project && assert_owned_instance || {
      printf 'power-reconciler-systemd-255: refusing to delete unmarked instance %s/%s\n' \
        "$PROJECT" "$INSTANCE" >&2
      return 1
    }
    if bounded_incus delete "$INSTANCE" --project "$PROJECT" --force >/dev/null; then
      return 0
    fi
    bounded_incus config show "$INSTANCE" --project "$PROJECT" >/dev/null 2>&1 \
      || return 0
    [ "$attempt" -lt 3 ] || {
      printf 'power-reconciler-systemd-255: could not delete marked instance %s/%s after 3 attempts\n' \
        "$PROJECT" "$INSTANCE" >&2
      return 1
    }
    printf '  [warn] cleanup delete of %s/%s failed; retrying (%s/3)\n' \
      "$PROJECT" "$INSTANCE" "$((attempt + 1))"
    sleep 2
  done
}

cleanup() {
  local rc=$? cleanup_failed=0
  trap - EXIT INT TERM
  set +e
  if [ -n "$TEMPORARY" ]; then
    case "$TEMPORARY" in
      /tmp/*) find "$TEMPORARY" -depth -delete || cleanup_failed=1 ;;
      *) cleanup_failed=1 ;;
    esac
  fi
  if [ -n "$BUILD_CACHE" ]; then
    case "$BUILD_CACHE" in
      /var/tmp/subyard-e2e-systemd255-go.*) find "$BUILD_CACHE" -depth -delete || cleanup_failed=1 ;;
      *) cleanup_failed=1 ;;
    esac
  fi
  if [ "$PROJECT_CREATED" = 1 ]; then
    if ! bounded_incus project show "$PROJECT" >/dev/null 2>&1; then
      printf 'power-reconciler-systemd-255: project lookup failed during cleanup: %s\n' \
        "$PROJECT" >&2
      cleanup_failed=1
    fi
  fi
  if [ "$PROJECT_CREATED" = 1 ] && [ "$cleanup_failed" = 0 ]; then
    assert_owned_project || cleanup_failed=1
    if [ "$cleanup_failed" = 0 ]; then
      if bounded_incus config show "$INSTANCE" --project "$PROJECT" >/dev/null 2>&1; then
        delete_marked_instance || cleanup_failed=1
      fi
      if [ "$cleanup_failed" = 0 ]; then
        assert_owned_project \
          && bounded_incus project delete "$PROJECT" >/dev/null \
          || cleanup_failed=1
      fi
    fi
  fi
  [ "$cleanup_failed" = 0 ] || rc=3
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

image_info=''
if image_info="$(bounded_incus image info "$IMAGE_ALIAS" --project default 2>/dev/null)"; then
  grep -Fqx 'Type: container' <<<"$image_info" \
    || die "cached systemd 255 fixture image $IMAGE_ALIAS is not a container image"
else
  image_rc=0
  run_with_progress 'caching Ubuntu 24.04/systemd 255 fixture image' \
    cache_image_incus || image_rc=$?
  if [ "$image_rc" -ne 0 ]; then
    case "$image_rc" in
      124|137)
        die "timed out after ${INCUS_IMAGE_TIMEOUT}s while caching Ubuntu 24.04/systemd 255 fixture image"
        ;;
      *)
        die "failed to cache Ubuntu 24.04/systemd 255 fixture image within ${INCUS_IMAGE_TIMEOUT}s (exit $image_rc)"
        ;;
    esac
  fi
  image_info="$(bounded_incus image info "$IMAGE_ALIAS" --project default 2>/dev/null)" \
    || die "cached systemd 255 fixture image $IMAGE_ALIAS is unavailable after copy"
  grep -Fqx 'Type: container' <<<"$image_info" \
    || die "cached systemd 255 fixture image $IMAGE_ALIAS is not a container image"
fi

! bounded_incus project show "$PROJECT" >/dev/null 2>&1 \
  || die "fixture project already exists: $PROJECT"
bounded_incus project create "$PROJECT" \
  -c features.images=false \
  -c features.profiles=true \
  -c features.storage.volumes=true \
  -c user.subyard.systemd255="$MARKER" >/dev/null
PROJECT_CREATED=1
bounded_incus profile device add default root disk path=/ pool=default \
  --project "$PROJECT" >/dev/null
bounded_incus profile device add default eth0 nic name=eth0 network=incusbr0 \
  --project "$PROJECT" >/dev/null
launch_rc=0
run_with_progress 'launching Ubuntu 24.04/systemd 255 fixture from local cache' \
  launch_incus "$IMAGE_ALIAS" "$INSTANCE" --project "$PROJECT" \
    -c user.subyard.systemd255="$MARKER" \
  || launch_rc=$?
if [ "$launch_rc" -ne 0 ]; then
  case "$launch_rc" in
    124|137)
      die "timed out after ${INCUS_LAUNCH_TIMEOUT}s while launching Ubuntu 24.04/systemd 255 fixture"
      ;;
    *)
      die "failed to launch Ubuntu 24.04/systemd 255 fixture within ${INCUS_LAUNCH_TIMEOUT}s (exit $launch_rc)"
      ;;
  esac
fi

for _ in $(seq 1 120); do
  bounded_incus exec "$INSTANCE" --project "$PROJECT" -- true >/dev/null 2>&1 && break
  sleep 1
done
bounded_incus exec "$INSTANCE" --project "$PROJECT" -- true >/dev/null 2>&1 \
  || die 'Ubuntu 24.04 parser container did not become ready'

version="$(bounded_incus exec "$INSTANCE" --project "$PROJECT" -- \
  systemd-analyze --version | awk 'NR == 1 {print $2}')"
[ "$version" = 255 ] || die "Ubuntu 24.04 image has systemd $version, want 255"

TEMPORARY="$(mktemp -d "/tmp/subyard-e2e-systemd255.$RUN_ID.XXXXXX")"
sed 's|@SUBYARD_POWER_RECONCILER@|/bin/true|g' "$CANDIDATE_TEMPLATE" \
  > "$TEMPORARY/$CANDIDATE_UNIT"
# Reproduce the forbidden Type/RestartForceExitStatus combination without a retired release.
sed 's/^Type=exec$/Type=oneshot/' "$TEMPORARY/$CANDIDATE_UNIT" \
  > "$TEMPORARY/$INCOMPATIBLE_UNIT"
cp "$TEMPORARY/$INCOMPATIBLE_UNIT" "$TEMPORARY/$INSTALL_UNIT"
if [ -f "$ROOT/.subyard-acceptance/candidate.json" ]; then
  candidate_version="$(jq -er '.version' "$ROOT/.subyard-acceptance/candidate.json")"
  runtime_file="$(jq -er '.runtime_file' "$ROOT/.subyard-acceptance/candidate.json")"
  [ "$runtime_file" = "${runtime_file##*/}" ] || die 'unsafe packaged runtime filename'
  runtime_bundle="$ROOT/.subyard-acceptance/release/$runtime_file"
  release_root="$ROOT/.subyard-acceptance/release"
  [ -f "$runtime_bundle" ] && [ ! -L "$runtime_bundle" ] || die 'packaged runtime is unavailable'
  [ "$(sha256sum "$runtime_bundle" | cut -d' ' -f1)" = "$(jq -er '.runtime_sha256' "$ROOT/.subyard-acceptance/candidate.json")" ] \
    || die 'packaged runtime checksum changed'
else
  candidate_version=1.0.0-test.systemd255
  release_root="$TEMPORARY/release"
  # A disposable build cache keeps the operator's shared Go cache unchanged.
  BUILD_CACHE="$(mktemp -d "/var/tmp/subyard-e2e-systemd255-go.$RUN_ID.XXXXXX")"
  GOCACHE="$BUILD_CACHE" bash "$ROOT/dev/package-engine.sh" --output-dir "$release_root" --version "$candidate_version" >/dev/null
  runtime_bundle="$TEMPORARY/release/subyard-$candidate_version-linux-amd64.tar.gz"
fi
tar -C "$release_root" --exclude=.build.lock -czf "$TEMPORARY/product.tar.gz" .
# This fixture proves unit parsing and boot execution with no managed yard.
# Delegate installer protocols to the actual candidate; only boot and the egress
# rules, which need an Incus policy store this fixture does not have, are no-ops.
cat > "$TEMPORARY/fixture-engine" <<FIXTURE_ENGINE
#!/bin/sh
set -eu
case "\$#:\${1-}:\${2-}" in
  1:_publication-contracts:|2:_network-lock:ensure) exec "$INSTALL_ROOT/runtime/current/bin/yard-engine" "\$@" ;;
  1:_power-reconcile:|2:_network-egress:apply) exit 0 ;;
  *) exit 2 ;;
esac
FIXTURE_ENGINE
e2e_install_guest_file "$PROJECT" "$INSTANCE" "$TEMPORARY/$INCOMPATIBLE_UNIT" \
  "/run/systemd/system/$INCOMPATIBLE_UNIT" -- bounded_incus >/dev/null
e2e_install_guest_file "$PROJECT" "$INSTANCE" "$TEMPORARY/$CANDIDATE_UNIT" \
  "/run/systemd/system/$CANDIDATE_UNIT" -- bounded_incus >/dev/null
e2e_install_guest_file "$PROJECT" "$INSTANCE" "$TEMPORARY/$INSTALL_UNIT" \
  "$INSTALL_UNIT_PATH" -- bounded_incus >/dev/null
e2e_install_guest_file "$PROJECT" "$INSTANCE" "$TEMPORARY/product.tar.gz" \
  "$INSTALL_ARCHIVE" -- bounded_incus >/dev/null
bounded_incus exec "$INSTANCE" --project "$PROJECT" -- \
  install -d -m 0755 "$INSTALL_ROOT/release"
bounded_incus exec "$INSTANCE" --project "$PROJECT" -- \
  tar -xzf "$INSTALL_ARCHIVE" -C "$INSTALL_ROOT/release"
run_incus "$INCUS_IMAGE_TIMEOUT" exec "$INSTANCE" --project "$PROJECT" -- \
  sh -ec 'command -v jq >/dev/null && exit 0; export DEBIAN_FRONTEND=noninteractive; apt-get update -qq; apt-get install -y --no-install-recommends jq'
bounded_incus exec "$INSTANCE" --project "$PROJECT" -- \
  sh -ec 'getent group incus-admin >/dev/null || groupadd --system incus-admin'
# Establish the publication reader through the ordinary clean installer. No
# synthetic ledger or owner claim is created for this unit-only fixture.
bounded_incus exec "$INSTANCE" --project "$PROJECT" -- env \
  SUBYARD_HOME="$INSTALL_ROOT/data" SUBYARD_CONFIG_HOME="$INSTALL_ROOT/config-home" \
  SUBYARD_OPERATOR_HOME=/root SUBYARD_NO_AUDIT=1 \
  YARD_RUNTIME_ROOT="$INSTALL_ROOT/runtime" YARD_RELEASE_CACHE="$INSTALL_ROOT/cache" \
  YARD_RELEASE_BASE_URL="file://$INSTALL_ROOT/release" YARD_BIN_DIR="$INSTALL_ROOT/cli" \
  YARD_SHELL_RC="$INSTALL_ROOT/fixture.rc" YARD_LOGIN_RC="$INSTALL_ROOT/fixture.login" \
  bash "$INSTALL_ROOT/release/subyard-install.sh" --version "$candidate_version" --yes
e2e_install_guest_file "$PROJECT" "$INSTANCE" "$TEMPORARY/fixture-engine" \
  "$INSTALL_ROOT/fixture-engine" -- bounded_incus >/dev/null
bounded_incus exec "$INSTANCE" --project "$PROJECT" -- \
  chmod 0755 "$INSTALL_ROOT/fixture-engine"
bounded_incus exec "$INSTANCE" --project "$PROJECT" -- \
  test -r "$INSTALL_ROOT/runtime/current/scripts/install-power-reconciler.sh" \
  || die 'production installer was not unpacked into the systemd 255 fixture'

set +e
diagnostics="$(bounded_incus exec "$INSTANCE" --project "$PROJECT" -- \
  systemd-analyze verify "/run/systemd/system/$INCOMPATIBLE_UNIT" 2>&1)"
verify_rc=$?
set -e
[ "$verify_rc" -ne 0 ] || die 'systemd 255 unexpectedly verified the synthetic oneshot unit'
grep -Fq "RestartForceExitStatus= set, which isn't allowed for Type=oneshot services" \
  <<<"$diagnostics" \
  || die 'systemd 255 omitted the expected synthetic oneshot parser diagnostic'
bounded_incus exec "$INSTANCE" --project "$PROJECT" -- \
  systemd-analyze verify "/run/systemd/system/$CANDIDATE_UNIT"

bounded_incus exec "$INSTANCE" --project "$PROJECT" -- systemctl daemon-reload
bounded_incus exec "$INSTANCE" --project "$PROJECT" -- \
  systemctl enable "$INSTALL_UNIT" >/dev/null
bounded_incus exec "$INSTANCE" --project "$PROJECT" -- \
  systemctl is-enabled --quiet "$INSTALL_UNIT" \
  || die 'systemd 255 production-installer fixture is not enabled before upgrade'
[ "$(bounded_incus exec "$INSTANCE" --project "$PROJECT" -- \
  systemctl show "$INCOMPATIBLE_UNIT" --property=LoadState --value)" = bad-setting ] \
  || die 'systemd 255 did not reproduce synthetic oneshot LoadState=bad-setting'
[ "$(bounded_incus exec "$INSTANCE" --project "$PROJECT" -- \
  systemctl show "$CANDIDATE_UNIT" --property=LoadState --value)" = loaded ] \
  || die 'systemd 255 did not load the candidate unit'
[ "$(bounded_incus exec "$INSTANCE" --project "$PROJECT" -- \
  systemctl show "$INSTALL_UNIT" --property=LoadState --value)" = bad-setting ] \
  || die 'systemd 255 did not load the production-installer fixture as bad-setting'

bounded_incus exec "$INSTANCE" --project "$PROJECT" -- env \
  ASSUME_YES=1 \
  SUBYARD_ENGINE_CONTEXT=1 \
  SUBYARD_ENGINE_CONTEXT_SCHEMA=1 \
  SUBYARD_OPERATOR_HOME=/root \
  SUBYARD_CONFIG_DIR="$INSTALL_ROOT/runtime/current/config" \
  SUBYARD_CONFIG_HOME="$INSTALL_ROOT/config-home" \
  SUBYARD_HOME="$INSTALL_ROOT/data" \
  STORAGE_PATH="$INSTALL_ROOT/data/incus/storage" \
  HOST_BASE="$INSTALL_ROOT/host" \
  RESTRICTED_DISK_PATHS="$INSTALL_ROOT/host" \
  ACCESS_KIND=local \
  YARD_KIND=container \
  YARD_INSTANCE_NAME=yard \
  INCUS_PROJECT=subyard \
  INCUS_BRIDGE=incusbr0 \
  SSH_HOST=yard \
  DEV_USER=dev \
  DEV_UID=2000 \
  DEV_SUDO=yes \
  FORWARD_SSH_AGENT=1 \
  NESTED_E2E_VMS=0 \
  SUBYARD_POWER_ENGINE_SOURCE="$INSTALL_ROOT/fixture-engine" \
  SUBYARD_POWER_LIBEXEC_DIR="$(dirname "$INSTALL_RECONCILER_PATH")" \
  SUBYARD_POWER_RECONCILER_PATH="$INSTALL_RECONCILER_PATH" \
  SUBYARD_POWER_UNIT_PATH="$INSTALL_UNIT_PATH" \
  /bin/bash "$INSTALL_ROOT/runtime/current/scripts/install-power-reconciler.sh" --yes
manager_state="$(bounded_incus exec "$INSTANCE" --project "$PROJECT" -- \
  systemctl show "$INSTALL_UNIT" \
    --property=LoadState --property=NeedDaemonReload)"
grep -Fxq 'LoadState=loaded' <<<"$manager_state" \
  && grep -Fxq 'NeedDaemonReload=no' <<<"$manager_state" \
  || die "production installer left stale systemd 255 manager state: ${manager_state//$'\n'/, }"

before_boot="$(bounded_incus exec "$INSTANCE" --project "$PROJECT" -- \
  cat /proc/sys/kernel/random/boot_id)"
restart_incus "$INSTANCE" --project "$PROJECT" >/dev/null
for _ in $(seq 1 120); do
  bounded_incus exec "$INSTANCE" --project "$PROJECT" -- true >/dev/null 2>&1 && break
  sleep 1
done
bounded_incus exec "$INSTANCE" --project "$PROJECT" -- true >/dev/null 2>&1 \
  || die 'Ubuntu 24.04 systemd fixture did not return after restart'
after_boot="$(bounded_incus exec "$INSTANCE" --project "$PROJECT" -- \
  cat /proc/sys/kernel/random/boot_id)"
[ -n "$after_boot" ] && [ "$after_boot" != "$before_boot" ] \
  || die 'boot ID did not change across the systemd 255 fixture restart'

manager_state=''
for _ in $(seq 1 60); do
  manager_state="$(bounded_incus exec "$INSTANCE" --project "$PROJECT" -- \
    systemctl show "$INSTALL_UNIT" \
      --property=LoadState --property=NeedDaemonReload \
      --property=ActiveState --property=SubState --property=Result \
      --property=ExecMainStatus --property=ExecMainStartTimestampMonotonic)" \
    || manager_state=''
  started="$(sed -n 's/^ExecMainStartTimestampMonotonic=//p' <<<"$manager_state")"
  if grep -Fxq 'LoadState=loaded' <<<"$manager_state" \
    && grep -Fxq 'NeedDaemonReload=no' <<<"$manager_state" \
    && grep -Fxq 'ActiveState=inactive' <<<"$manager_state" \
    && grep -Fxq 'SubState=dead' <<<"$manager_state" \
    && grep -Fxq 'Result=success' <<<"$manager_state" \
    && grep -Fxq 'ExecMainStatus=0' <<<"$manager_state" \
    && [[ "$started" =~ ^[1-9][0-9]*$ ]]; then
    break
  fi
  sleep 1
done
grep -Fxq 'LoadState=loaded' <<<"$manager_state" \
  && grep -Fxq 'NeedDaemonReload=no' <<<"$manager_state" \
  && grep -Fxq 'ActiveState=inactive' <<<"$manager_state" \
  && grep -Fxq 'SubState=dead' <<<"$manager_state" \
  && grep -Fxq 'Result=success' <<<"$manager_state" \
  && grep -Fxq 'ExecMainStatus=0' <<<"$manager_state" \
  && [[ "$started" =~ ^[1-9][0-9]*$ ]] \
  || die "systemd 255 candidate did not reach current-boot terminal success: ${manager_state//$'\n'/, }"

printf 'ok: Ubuntu 24.04/systemd 255 rejects synthetic oneshot and starts the persistent candidate after restart\n'
