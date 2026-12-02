#!/usr/bin/env bash
# Real-host provisioning acceptance for subyard-dev on the allocated owner VM.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../../.." && pwd -P)"
STATE=''
YARD_NAME=''
CANDIDATE_ENGINE=''

die() { printf 'subyard-dev-e2e: %s\n' "$*" >&2; exit 2; }
[ "${SUBYARD_E2E_VM:-}" = 1 ] || die 'run on VM1 through dev/agent-e2e.sh'
[ "$(id -un)" = dev ] || die 'run as the allocated dev user'
for command in go incus jq python3 sg sudo timeout; do
  command -v "$command" >/dev/null 2>&1 || die "$command is required"
done
sudo -n true || die 'passwordless sudo is required on the disposable VM'
if ! id -nG | tr ' ' '\n' | grep -Fx >/dev/null incus-admin \
  && id -nG "$(id -un)" | tr ' ' '\n' | grep -Fx >/dev/null incus-admin; then
  reexec="$(python3 -c 'import shlex, sys; print(shlex.join(sys.argv[1:]))' bash "$ROOT/config/profiles/subyard-dev/tests/e2e/owner.sh")"
  exec sg incus-admin -c "exec $reexec"
fi

incus() {
  if [ -S /var/lib/incus/unix.socket ] && [ ! -w /var/lib/incus/unix.socket ]; then
    sudo -n /usr/bin/incus "$@"
  else
    /usr/bin/incus "$@"
  fi
}
yard() {
  local engine="${CANDIDATE_ENGINE:-$ROOT/.build/yard}" command
  # Init refreshes its child session; the fixture's parent keeps the old groups.
  if ! id -nG | tr ' ' '\n' | grep -Fx >/dev/null incus-admin \
    && id -nG "$(id -un)" | tr ' ' '\n' | grep -Fx >/dev/null incus-admin; then
    command="$(python3 -c 'import shlex, sys; print(shlex.join(sys.argv[1:]))' "$engine" -Y "$YARD_NAME" "$@")" || return
    sg incus-admin -c "exec $command"
  else
    "$engine" -Y "$YARD_NAME" "$@"
  fi
}

cleanup() {
  local rc=$?
  trap - EXIT INT TERM
  set +e
  if [ -n "$YARD_NAME" ] && [ -f "${SUBYARD_CONFIG_HOME:-}/yards/$YARD_NAME/config.env" ]; then
    install -d -m 0700 "$SUBYARD_CONFIG_HOME/yards/platform-sentinel"
    printf 'SSH_PORT=64998\n' > "$SUBYARD_CONFIG_HOME/yards/platform-sentinel/config.env"
    chmod 0600 "$SUBYARD_CONFIG_HOME/yards/platform-sentinel/config.env"
    yard teardown --yes >/dev/null 2>&1 || rc=3
  fi
  if [ -n "$STATE" ] && [[ "$STATE" = /var/tmp/subyard-subyard-dev.* ]] \
    && [ -f "$STATE/.marker" ] \
    && [ "$(<"$STATE/.marker")" = subyard-dev-profile-e2e-v1 ]; then
    sudo -n find "$STATE" -depth -delete || rc=3
  fi
  exit "$rc"
}
trap cleanup EXIT INT TERM

STATE="$(mktemp -d /var/tmp/subyard-subyard-dev.XXXXXX)"
printf '%s\n' subyard-dev-profile-e2e-v1 > "$STATE/.marker"
token="$(printf '%s' "${STATE##*.}" | tr '[:upper:]' '[:lower:]')"
YARD_NAME="dev-e2e-$token"
export SUBYARD_OPERATOR_HOME="$HOME"
export SUBYARD_CONFIG_HOME="$STATE/config"
export SUBYARD_HOME="$STATE/data"
export STORAGE_PATH="$HOME/.cache/subyard-e2e-platform/incus/incus/storage"
export SUBYARD_NO_AUDIT=1 SUBYARD_KEYS_SYSTEMD_SKIP_ENABLE=1 MIN_DISK_GIB=1
install -d -m 0700 "$SUBYARD_CONFIG_HOME"

if [ "${SUBYARD_E2E_TYPE:-}" = system-container ]; then
  seed=local:subyard-e2e-debian-13-minimal-container
  incus image info "$seed" --project default >/dev/null || die 'seeded image is unavailable'
  # Skip the instance-type catalog download when restarting the leased daemon.
  sudo -n install -d -m 0755 /etc/systemd/system/incus.service.d
  printf '%s\n' '[Service]' 'Environment=INCUS_SKIP_INSTANCE_TYPES=true' |
    sudo -n install -m 0644 /dev/stdin /etc/systemd/system/incus.service.d/subyard-dev-fixture.conf
  sudo -n systemctl daemon-reload
  sudo -n systemctl restart incus.service
  if incus admin waitready --timeout 120; then
    :
  else
    wait_status=$?
    {
      printf 'Incus readiness failed (exit %s) after the fixture restart\n' "$wait_status"
      id -nG || true
      stat -c '%n %F %a %U:%G' /var/lib/incus/unix.socket || true
      if command -v getfacl >/dev/null 2>&1; then
        getfacl -p /var/lib/incus/unix.socket || true
      fi
      systemctl show incus.service -p ActiveState -p SubState -p Result -p MainPID || true
      sudo -n journalctl -u incus.service -n 40 --no-pager || true
    } >&2
    exit "$wait_status"
  fi
  incus_pid="$(systemctl show incus.service --property=MainPID --value)"
  [[ "$incus_pid" =~ ^[1-9][0-9]*$ ]] \
    && sudo -n cat "/proc/$incus_pid/environ" | tr '\0' '\n' | grep -Fx 'INCUS_SKIP_INSTANCE_TYPES=true' >/dev/null \
    || die 'running Incus daemon has not disabled instance-type downloads'
fi

# A release run must exercise the frozen packaged runtime. Ordinary development
# acceptance has no metadata and builds the current development engine instead.
# shellcheck source=tests/helpers/release-candidate.sh
. "$ROOT/tests/helpers/release-candidate.sh"
set +e
CANDIDATE_ENGINE="$(release_candidate_prepare "$ROOT")"
candidate_status=$?
set -e
case "$candidate_status" in
  0) ;;
  1) "$ROOT/dev/build-engine.sh" --force ;;
  *) die 'frozen release candidate is invalid' ;;
esac
# Activation requires the native owner API and an installed release before init.
(
  # shellcheck source=tests/helpers/test-context.sh
  . "$ROOT/tests/helpers/test-context.sh"
  setup_test_context "$STATE/incus-foundation"
  export SUBYARD_USER=dev SUBYARD_OPERATOR_HOME="$HOME" SUBYARD_CONFIG_DIR="$ROOT/config"
  export SUBYARD_DISPATCHER_PATH="${CANDIDATE_ENGINE:-$ROOT/.build/yard}"
  export STORAGE_PATH="$HOME/.cache/subyard-e2e-platform/incus/incus/storage"
  set -a
  # shellcheck source=config/host.env
  . "$ROOT/config/host.env"
  set +a
  bash "$ROOT/scripts/01-install-incus.sh" --yes --zabbly
)
timeout 10 /usr/bin/incus query /1.0 >/dev/null
timeout 10 /usr/bin/incus storage show default --project default >/dev/null
timeout 10 /usr/bin/incus network show incusbr0 --project default >/dev/null
printf 'STORAGE_PATH=%s\n' "$STORAGE_PATH" > "$SUBYARD_CONFIG_HOME/config.env"
if [ "${SUBYARD_E2E_TYPE:-}" = system-container ]; then
  printf 'BASE_IMAGE=%s\nBASE_IMAGE_FALLBACK=%s\n' "$seed" "$seed" >>"$SUBYARD_CONFIG_HOME/config.env"
fi
chmod 0600 "$SUBYARD_CONFIG_HOME/config.env"
export YARD_RUNTIME_ROOT="$STATE/runtime"
unset YARD_ENGINE_PATH
CANDIDATE_ENGINE="$(release_candidate_install "$ROOT" "$STATE")"
install -d -m 0700 "$SUBYARD_CONFIG_HOME/yards/$YARD_NAME"
port=$((35000 + ($$ % 15000)))
cat > "$SUBYARD_CONFIG_HOME/yards/$YARD_NAME/config.env" <<EOF
YARD_KIND=container
SSH_PORT=$port
CODING_TOOL_INTEGRATIONS=
ENVIRONMENT_PROFILES=subyard-dev
HOST_BASE=$STATE/host
RESTRICTED_DISK_PATHS=$STATE/host
FORWARD_SSH_AGENT=0
EOF
chmod 0600 "$SUBYARD_CONFIG_HOME/yards/$YARD_NAME/config.env"

printf 'subyard-dev_e2e_stage=init-first\n'
instance="yard-$YARD_NAME"
project="subyard-$YARD_NAME"
init_rc=0
yard init --yes || init_rc=$?
if [ "$init_rc" != 0 ]; then
  # Ordinary init owns the project. Expose the seed only to its empty image namespace.
  [ "${SUBYARD_E2E_TYPE:-}" = system-container ] \
    && [ "$(incus project get "$project" user.subyard.installation)" = 1 ] \
    && [ "$(incus project get "$project" user.subyard.operator_uid)" = "$(id -u)" ] \
    && [ "$(incus project get "$project" user.subyard.data_home)" = "$SUBYARD_HOME" ] \
    && [ "$(incus project get "$project" user.subyard.config_home)" = "$SUBYARD_CONFIG_HOME" ] \
    && [ "$(incus project get "$project" features.images)" = true ] \
    && instances="$(incus list --project "$project" --format=csv -c n)" && [ -z "$instances" ] \
    || exit "$init_rc"
  incus project set "$project" features.images=false
  yard init --yes
fi
printf 'subyard-dev_e2e_stage=init-repeat\n'
# shellcheck source=dev/e2e/lib-repeat-init-signature.sh
. "$ROOT/dev/e2e/lib-repeat-init-signature.sh"
definition="$SUBYARD_CONFIG_HOME/yards/$YARD_NAME/config.env"
init_signature="$(repeat_init_signature "$definition" "$project" "$instance")"
yard init --yes
[ "$(repeat_init_signature "$definition" "$project" "$instance")" = "$init_signature" ] \
  || die 'repeated init changed the registration or native yard state'

provision_log="$STATE/provision-first.out"
yard provision subyard-dev --yes > "$provision_log"
grep -Fq 'provisioning subyard-dev' "$provision_log" \
  || die 'public provision did not apply the selected profile hook'
yard start --yes

check_guest_state() {
  # shellcheck disable=SC2016
  yard shell -- sh -eu -c '
    user=dev
    group_id="$(id -g "$user")"
    expected="$(id -u "$user"):$group_id"
    for path in /srv/cache/go-build /srv/cache/go-mod /home/dev/.config/go; do
      [ -d "$path" ] && [ ! -L "$path" ] || exit 11
      [ "$(stat -c "%u:%g" "$path")" = "$expected" ] || exit 12
    done
    command -v go >/dev/null
    command -v shellcheck >/dev/null
    pipx --version >/dev/null
    go version >/dev/null
    [ "$(go env GOCACHE)" = /srv/cache/go-build ]
    [ "$(go env GOMODCACHE)" = /srv/cache/go-mod ]
    [ "$(go env GOTOOLCHAIN)" = auto ]
  '
}
check_guest_state

# Force one safe, test-owned cache ownership drift. The public assessment must detect it,
# and its confirmed apply must restore the declared owner before the idempotency check.
incus exec "$instance" --project "$project" -- chown root:root /srv/cache/go-build
drift_owner="$(incus exec "$instance" --project "$project" -- stat -c '%u' /srv/cache/go-build)"
[ "$drift_owner" = 0 ] || die 'fixture did not create the expected cache ownership drift'
repair_log="$STATE/provision-repair.out"
yard provision subyard-dev --yes > "$repair_log"
grep -Fq 'provisioning subyard-dev' "$repair_log" \
  || die 'public provision did not detect and repair cache ownership drift'
check_guest_state

before="$(incus exec "$instance" --project "$project" -- stat -c '%u:%g:%Y' \
  /srv/cache/go-build /srv/cache/go-mod /home/dev/.config/go)"
noop_log="$STATE/provision-noop.out"
yard provision subyard-dev --yes > "$noop_log"
if grep -Fq 'provisioning subyard-dev' "$noop_log"; then
  die 'converged profile provision ran its apply hook again'
fi
after="$(incus exec "$instance" --project "$project" -- stat -c '%u:%g:%Y' \
  /srv/cache/go-build /srv/cache/go-mod /home/dev/.config/go)"
[ "$before" = "$after" ] || die 'converged profile check changed cache directory state'
check_guest_state

printf 'ok: subyard-dev init, provisioning repair, and idempotency\n'
