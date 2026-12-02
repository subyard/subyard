#!/usr/bin/env bash
# Real Hermes substrate, persistence, isolation and owner-route acceptance.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../../.." && pwd)"
# shellcheck source=tests/helpers/release-candidate.sh
. "$ROOT/tests/helpers/release-candidate.sh"
# shellcheck source=config/profiles/hermes/tests/e2e/failure-capture.sh
. "$ROOT/config/profiles/hermes/tests/e2e/failure-capture.sh"
YARD_BIN=''
STATE=""
YARD=""
TAILSCALE_IP=""

die() { printf 'hermes-profile-e2e: %s\n' "$*" >&2; exit 2; }
[ -n "${SUBYARD_E2E_VM:-}" ] || die "run through dev/agent-e2e.sh"
for command in curl ip python3 sg sudo tar timeout; do
  command -v "$command" >/dev/null 2>&1 || die "$command is required"
done

yard() {
  local name="$1"
  shift
  "$YARD_BIN" -Y "$name" "$@"
}

setting() {
  local name="$1" key="$2" output
  output="$(yard "$name" config show "$key")"
  printf '%s\n' "$output" | sed -n 's/^effective: //p'
}

reexec_with_incus_group() {
  local command
  printf -v command 'exec env SUBYARD_E2E_VM=%q bash %q' \
    "$SUBYARD_E2E_VM" "$ROOT/config/profiles/hermes/tests/e2e/hermes-profile.sh"
  exec sg incus-admin -c "$command"
}

ensure_owner_incus() {
  local platform_root="$HOME/.cache/subyard-hermes-profile-platform"
  if command -v incus >/dev/null 2>&1 \
    && ! id -nG | tr ' ' '\n' | grep -x >/dev/null incus-admin \
    && id -nG "$(id -un)" | tr ' ' '\n' | grep -x >/dev/null incus-admin; then
    reexec_with_incus_group
  fi
  if command -v incus >/dev/null 2>&1 && incus info >/dev/null 2>&1; then
    return
  fi
  printf '  [ .. ] preparing the leased VM owner Incus API\n'
  install -d -m 0700 "$platform_root"
  (
    # shellcheck source=tests/helpers/test-context.sh
    . "$ROOT/tests/helpers/test-context.sh"
    setup_test_context "$platform_root/bootstrap"
    export SUBYARD_USER
    SUBYARD_USER="$(id -un)"
    export SUBYARD_OPERATOR_HOME="$HOME"
    export SUBYARD_CONFIG_DIR="$ROOT/config"
    export SUBYARD_CONFIG_HOME="$platform_root/config"
    export SUBYARD_HOME="$platform_root/data"
    export STORAGE_PATH="$platform_root/storage"
    export HOST_BASE="$platform_root/host-data"
    export RESTRICTED_DISK_PATHS="$HOST_BASE"
    set -a
    # shellcheck source=config/host.env
    . "$ROOT/config/host.env"
    set +a
    prepare_test_incus_dispatcher "$ROOT" || exit
    bash "$ROOT/scripts/01-install-incus.sh" --yes --zabbly
  )
  if ! id -nG | tr ' ' '\n' | grep -x >/dev/null incus-admin \
    && id -nG "$(id -un)" | tr ' ' '\n' | grep -x >/dev/null incus-admin; then
    reexec_with_incus_group
  fi
  command -v incus >/dev/null 2>&1 && incus info >/dev/null 2>&1 \
    || die "leased VM owner Incus API is unavailable after preparation"
  printf '  [ ok ] leased VM owner Incus API is ready\n'
}

hermes_initial_init() {
  local rc=0 project="subyard-$YARD" instances
  yard "$YARD" init "$@" --yes || rc=$?
  [ "$rc" != 0 ] || return 0
  # Ordinary init owns the project. Expose the seed only to its empty image namespace.
  [ "${SUBYARD_E2E_TYPE:-}" = system-container ] \
    && [ "$(incus project get "$project" user.subyard.installation)" = 1 ] \
    && [ "$(incus project get "$project" user.subyard.operator_uid)" = "$(id -u)" ] \
    && [ "$(incus project get "$project" user.subyard.data_home)" = "$SUBYARD_HOME" ] \
    && [ "$(incus project get "$project" user.subyard.config_home)" = "$SUBYARD_CONFIG_HOME" ] \
    && [ "$(incus project get "$project" features.images)" = true ] \
    && instances="$(incus list --project "$project" --format=csv -c n)" && [ -z "$instances" ] \
    || return "$rc"
  incus project set "$project" features.images=false || return "$?"
  yard "$YARD" init "$@" --yes
}

next_port() {
  local candidate="$1"
  while ss -H -ltn "sport = :$candidate" 2>/dev/null | grep >/dev/null .; do
    candidate=$((candidate + 1))
  done
  printf '%s\n' "$candidate"
}

recover_stale_fixture_pool() {
  local state source status used_by fingerprint
  state="$(timeout --foreground 30 incus storage show default --project default 2>/dev/null)" \
    || return 0
  source="$(printf '%s\n' "$state" | sed -n 's/^  source: //p')"
  case "$source" in
    /tmp/subyard-hermes-profile.*/storage|/var/tmp/subyard-hermes-profile.*/storage) ;;
    *) return 0 ;;
  esac
  status="$(printf '%s\n' "$state" | sed -n 's/^status: //p')"
  [ "$status" = Unavailable ] || return 0
  used_by="$(printf '%s\n' "$state" | sed -n '/^used_by:/,/^status:/p' | sed '$d')"
  case "$(printf '%s' "$used_by" | tr -d '[:space:]')" in
    'used_by:[]') ;;
    'used_by:-/1.0/profiles/default')
      incus profile device remove default root --project default >/dev/null
      ;;
    *) die "refusing to recover stale Hermes test pool with consumers: $used_by" ;;
  esac
  while IFS= read -r fingerprint; do
    [ -n "$fingerprint" ] || continue
    incus image delete "$fingerprint" --project default >/dev/null
  done < <(incus image list --project default --format csv -c f)
  timeout --foreground 120 incus storage delete default --project default >/dev/null
}

cleanup_fixture_pool() {
  local state source fingerprint
  [ -n "$STATE" ] || return 0
  [ -f "$STATE/.marker" ] \
    && [ "$(<"$STATE/.marker")" = subyard-hermes-profile-e2e-v3 ] || return 1
  state="$(incus storage show default --project default 2>/dev/null)" || return 0
  source="$(printf '%s\n' "$state" | sed -n 's/^  source: //p')"
  [ "$source" = "$STORAGE_PATH" ] || return 0
  case "$source" in
    /tmp/subyard-hermes-profile.*/storage|/var/tmp/subyard-hermes-profile.*/storage) ;;
    *) return 1 ;;
  esac
  [ -z "$(incus list --all-projects --format csv -c n)" ] || return 1
  if incus profile device list default --project default 2>/dev/null | grep -x root >/dev/null; then
    incus profile device remove default root --project default >/dev/null || return 1
  fi
  while IFS= read -r fingerprint; do
    [ -n "$fingerprint" ] || continue
    incus image delete "$fingerprint" --project default >/dev/null || return 1
  done < <(incus image list --project default --format csv -c f)
  incus storage delete default --project default >/dev/null
}

trap hermes_cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

ensure_owner_incus
recover_stale_fixture_pool
if [ "${SUBYARD_E2E_TYPE:-}" = system-container ]; then
  seed=local:subyard-e2e-debian-13-minimal-container
  incus image info "$seed" --project default >/dev/null
  # Skip the instance-type catalog download when restarting the leased daemon.
  sudo -n install -d -m 0755 /etc/systemd/system/incus.service.d
  printf '%s\n' '[Service]' 'Environment=INCUS_SKIP_INSTANCE_TYPES=true' |
    sudo -n install -m 0644 /dev/stdin /etc/systemd/system/incus.service.d/hermes-fixture.conf
  sudo -n systemctl daemon-reload
  sudo -n systemctl restart incus.service
  timeout --foreground 120 incus admin waitready
  incus_pid="$(systemctl show incus.service --property=MainPID --value)"
  [[ "$incus_pid" =~ ^[1-9][0-9]*$ ]] \
    && sudo -n cat "/proc/$incus_pid/environ" | tr '\0' '\n' | grep -Fx 'INCUS_SKIP_INSTANCE_TYPES=true' >/dev/null \
    || die 'running Incus daemon has not disabled instance-type downloads'
fi
STATE="$(mktemp -d /var/tmp/subyard-hermes-profile.XXXXXX)"
printf '%s\n' subyard-hermes-profile-e2e-v3 >"$STATE/.marker"
token="$(printf '%s' "${STATE##*.}" | tr '[:upper:]' '[:lower:]')"
YARD="hermes-e2e-$token"

export SUBYARD_OPERATOR_HOME="$HOME"
export SUBYARD_CONFIG_HOME="$STATE/config"
export SUBYARD_HOME="$STATE/data"
export STORAGE_PATH="$STATE/storage"
export SUBYARD_NO_AUDIT=1
export SUBYARD_KEYS_SYSTEMD_SKIP_ENABLE=1
export MIN_DISK_GIB=1
install -d -m 0700 "$SUBYARD_CONFIG_HOME"
export YARD_RUNTIME_ROOT="$STATE/runtime"
unset YARD_ENGINE_PATH
YARD_BIN="$(release_candidate_install "$ROOT" "$STATE")"
printf 'hermes candidate release-preflight=PASS\n'
{
  printf '%s\n' \
    'ENVIRONMENT_PROFILES=openclaw' \
    'CODING_TOOL_INTEGRATIONS=claude' \
    'YARD_CAPABILITIES=android' \
    'YARD_CAPS=fuse' \
    'YARD_DEVICES=gpu' \
    'FORWARD_SSH_AGENT=1' \
    'DEV_SUDO=yes' \
    'NESTED_E2E_VMS=1'
  printf 'HOST_MOUNTS=host-fixture:/mnt/host-fixture:ro:0755\n'
  printf 'HOST_LINKS=.claude/sessions:/mnt/host/agent-sessions/claude/sessions\n'
  if [ "${SUBYARD_E2E_TYPE:-}" = system-container ]; then
    printf 'BASE_IMAGE=%s\nBASE_IMAGE_FALLBACK=%s\n' "$seed" "$seed"
  fi
} >"$SUBYARD_CONFIG_HOME/config.env"
chmod 0600 "$SUBYARD_CONFIG_HOME/config.env"

ssh_port="$(next_port "$((32000 + ($$ % 10000)))")"
dashboard_port="$(next_port "$((42000 + ($$ % 10000)))")"
replacement_dashboard_port="$(next_port "$((dashboard_port + 1))")"
[ "$replacement_dashboard_port" != "$dashboard_port" ] \
  || die "dashboard replacement port allocation collided"

# Keep the synthetic owner endpoint stable from initial release readiness onward.
octet=$((20 + ($$ % 200)))
candidate_tailscale_ip="100.127.254.$octet"
if ip -4 address show | grep -F >/dev/null "$candidate_tailscale_ip/"; then
  die "selected test Tailscale address already exists"
fi
sudo -n ip address add "$candidate_tailscale_ip/32" dev lo
TAILSCALE_IP="$candidate_tailscale_ip"
install -d -m 0700 "$STATE/fakebin" "$STATE/faultbin"
{
  printf '#!/usr/bin/env sh\n'
  printf '[ "$1" = ip ] && [ "$2" = -4 ] || exit 2\n'
  printf 'printf "%%s\\n" %s\n' "$TAILSCALE_IP"
} >"$STATE/fakebin/tailscale"
chmod 0700 "$STATE/fakebin/tailscale"
export PATH="$STATE/fakebin:$PATH"

printf '  [ .. ] creating a fresh isolated yard from the Hermes preset\n'
definition="$SUBYARD_CONFIG_HOME/yards/$YARD/config.env"
if ss -Hln 'sport = :2224' 2>/dev/null | grep >/dev/null .; then
  install -d -m 0700 "$(dirname "$definition")"
  install -m 0600 "$ROOT/config/profiles/hermes/yard.env" "$definition"
  yard "$YARD" config set SSH_PORT "$ssh_port" --scope yard --yes
  hermes_initial_init
else
  hermes_initial_init --profile hermes
  cmp "$ROOT/config/profiles/hermes/yard.env" "$definition" \
    || die "profile bootstrap did not persist the shipped preset"
fi
[ "$(stat -c %a "$definition")" = 600 ] || die "yard definition is not mode 0600"
yard "$YARD" start --yes
hermes_repeat_init

printf '  [ .. ] provisioning only the generic Hermes substrate\n'
yard "$YARD" provision --yes
yard "$YARD" start --yes
instance="$(setting "$YARD" YARD_INSTANCE_NAME)"
project="$(setting "$YARD" INCUS_PROJECT)"
dev_uid="$(incus exec "$instance" --project "$project" -- id -u dev)" \
  || die "could not resolve the guest dev uid"
dev_gid="$(incus exec "$instance" --project "$project" -- id -g dev)" \
  || die "could not resolve the guest dev primary gid"
[[ "$dev_uid" =~ ^[0-9]+$ && "$dev_gid" =~ ^[0-9]+$ ]] \
  || die "guest dev identity is invalid"

incus exec "$instance" --project "$project" -- sh -euc '
fail() { printf "Hermes substrate assertion failed: %s\n" "$*" >&2; exit 1; }
for package in age build-essential ca-certificates curl git libffi-dev python3-dev xz-utils; do
  test "$(dpkg-query -W -f="\${Status}" "$package")" = "install ok installed" \
    || fail "generic prerequisite $package"
done
test "$(loginctl show-user dev --property=Linger --value)" = yes \
  || fail "lingering is disabled for dev"
'
incus exec "$instance" --project "$project" --user "$dev_uid" --group "$dev_gid" \
  --env HOME=/home/dev -- sh -euc '
fail() { printf "Hermes substrate assertion failed: %s\n" "$*" >&2; exit 1; }
test ! -e "$HOME/.local/bin/hermes" && test ! -L "$HOME/.local/bin/hermes" \
  || fail "Subyard installed a Hermes launcher"
! command -v tailscale >/dev/null 2>&1 || fail "Tailscale leaked into the guest"
test ! -S /run/host-services/ssh-auth.sock || fail "host SSH agent leaked into the guest"
if command -v sudo >/dev/null 2>&1 && sudo -n true; then
  fail "passwordless sudo enabled"
fi
if systemctl list-unit-files --no-legend 2>/dev/null | awk "{print \$1}" | grep -E >/dev/null "^subyard-hermes"; then
  fail "Subyard-owned Hermes service installed"
fi
'
printf '  [ ok ] generic prerequisites, software independence and guest isolation verified\n'

expanded="$(incus config show "$instance" --project "$project" --expanded)"
grep -Fq 'security.privileged: "true"' <<<"$expanded" \
  && die "Hermes yard is privileged"
grep -Fq 'security.nesting: "true"' <<<"$expanded" \
  || die "Hermes yard is missing core container nesting"
grep -Fq 'source: host-fixture' <<<"$expanded" \
  && die "host-level mount leaked into the Hermes yard"
grep -Fq '/mnt/host/agent-sessions' <<<"$expanded" \
  && die "host agent state leaked into the Hermes yard"
[ "$(setting "$YARD" NESTED_E2E_VMS)" = 0 ] \
  || die "Hermes yard inherited the nested-VM backend"
project_state="$(incus project show "$project")"
grep -Fq 'restricted.containers.interception: block' <<<"$project_state" \
  || die "Hermes project allows syscall interception"
local_config="$(incus config show "$instance" --project "$project")"
if grep -Fq 'security.syscalls.intercept.bpf' <<<"$local_config"; then
  die "Hermes yard retained device-cgroup BPF interception"
fi
local_devices="$(incus config device list "$instance" --project "$project")"
for nested_device in e2e-vsock e2e-vhost-vsock e2e-tun; do
  grep -Fxq "$nested_device" <<<"$local_devices" \
    && die "Hermes yard retained nested-VM device $nested_device"
done
yard "$YARD" security --require-live --quiet \
  || die "live isolation policy rejected the Hermes yard"

printf '  [ .. ] creating independently managed opaque Hermes state\n'
incus exec "$instance" --project "$project" --user "$dev_uid" --group "$dev_gid" \
  --env HOME=/home/dev --env OPAQUE_TOKEN="$token" -- sh -euc '
install -d -m 0700 "$HOME/.hermes/operator-opaque" "$HOME/.local/bin"
printf "opaque-substrate-e2e-%s\n" "$OPAQUE_TOKEN" >"$HOME/.hermes/operator-opaque/state.bin"
printf "#!/usr/bin/env sh\nexit 0\n" >"$HOME/.local/bin/hermes"
chmod 0600 "$HOME/.hermes/operator-opaque/state.bin"
chmod 0755 "$HOME/.local/bin/hermes"
'

state_signature() {
  timeout --foreground 300 incus exec "$instance" --project "$project" \
    --user "$dev_uid" --group "$dev_gid" \
    --env HOME=/home/dev -- sh -euc '
file=$HOME/.hermes/operator-opaque/state.bin
test -f "$file" && test ! -L "$file"
test -x "$HOME/.local/bin/hermes"
cd "$HOME"
LC_ALL=C tar --sort=name --numeric-owner --one-file-system --format=gnu \
  -cf - .hermes .local/bin/hermes
' | sha256sum
}

before="$(state_signature)"
printf '  [ .. ] proving repeat provision preserves operator-managed Hermes state\n'
yard "$YARD" provision --yes
[ "$(state_signature)" = "$before" ] \
  || die "repeat provision changed operator-managed Hermes state"

printf '  [ .. ] proving stop/start and container restart preserve opaque state\n'
yard "$YARD" stop --yes
yard "$YARD" start --yes
[ "$(state_signature)" = "$before" ] || die "stop/start changed opaque state"
incus restart "$instance" --project "$project" --timeout 120
hermes_wait_github_runtime_or_report
[ "$(state_signature)" = "$before" ] || die "container restart changed opaque state"
yard "$YARD" security --require-live --quiet

printf '  [ .. ] validating the typed owner route with an application-neutral fixture\n'
incus exec "$instance" --project "$project" --user "$dev_uid" --group "$dev_gid" \
  --env HOME=/home/dev -- sh -euc '
nohup python3 -m http.server 9119 --bind 127.0.0.1 \
  >"$HOME/.hermes/operator-opaque/http-fixture.log" 2>&1 &
printf "%s\n" "$!" >"$HOME/.hermes/operator-opaque/http-fixture.pid"
'
for _ in $(seq 1 30); do
  incus exec "$instance" --project "$project" -- \
    bash -c 'exec 3<>/dev/tcp/127.0.0.1/9119' >/dev/null 2>&1 && break
  sleep 1
done
incus exec "$instance" --project "$project" -- \
  bash -c 'exec 3<>/dev/tcp/127.0.0.1/9119' >/dev/null 2>&1 \
  || die "controlled guest loopback fixture did not start"

guest_ip="$(incus list "$instance" --project "$project" -f csv -c 4 \
  | tr ',' '\n' | awk '!found && /^[0-9]+\./ {print; found=1}')"
[ -n "$guest_ip" ] || die "Hermes yard has no L1 IPv4"
if curl --noproxy '*' -fsS --connect-timeout 2 "http://$guest_ip:9119/" >/dev/null 2>&1; then
  die "guest loopback fixture is reachable through the L1 address"
fi

hermes_configure_dashboard_route

cat >"$STATE/faultbin/timeout" <<'TIMEOUT'
#!/usr/bin/env sh
exit 1
TIMEOUT
cat >"$STATE/faultbin/sleep" <<'SLEEP'
#!/usr/bin/env sh
exit 0
SLEEP
chmod 0700 "$STATE/faultbin/timeout" "$STATE/faultbin/sleep"
if PATH="$STATE/faultbin:$PATH" yard "$YARD" dashboard up --yes \
  >"$STATE/readiness-failure.out" 2>&1; then
  die "injected owner-endpoint readiness failure was accepted"
fi
if incus config device list "$instance" --project "$project" | grep -x hermes-dashboard >/dev/null; then
  die "readiness failure left the owned browser proxy attached"
fi
if [ -n "$(incus config get "$instance" user.subyard.resource.hermes-dashboard \
  --project "$project")" ]; then
  die "readiness failure left owner-side route metadata"
fi
rm -f -- "$STATE/faultbin/timeout" "$STATE/faultbin/sleep"

PATH="$STATE/fakebin:$PATH" yard "$YARD" dashboard up --yes

device_state="$(incus config device show "$instance" --project "$project")"
grep -Fq "listen: tcp:$TAILSCALE_IP:$dashboard_port" <<<"$device_state" \
  || die "browser proxy is not bound to the selected owner address"
grep -Fq 'connect: tcp:127.0.0.1:9119' <<<"$device_state" \
  || die "browser proxy does not target guest loopback"
grep -Fq 'bind: host' <<<"$device_state" \
  || die "browser proxy is not host-bound"
curl --noproxy '*' -fsS --max-time 5 "http://$TAILSCALE_IP:$dashboard_port/" \
  | grep -F >/dev/null 'Directory listing'
if curl --noproxy '*' -fsS --connect-timeout 2 "http://$guest_ip:9119/" >/dev/null 2>&1; then
  die "typed owner route made the fixture directly reachable over L1"
fi
PATH="$STATE/fakebin:$PATH" yard "$YARD" security --require-live --quiet

printf '  [ .. ] proving route ownership survives mutable setting changes\n'
yard "$YARD" config set HERMES_DASHBOARD_HOST_PORT "$replacement_dashboard_port" --scope yard --yes
PATH="$STATE/fakebin:$PATH" yard "$YARD" dashboard up --yes
device_state="$(incus config device show "$instance" --project "$project")"
grep -Fq "listen: tcp:$TAILSCALE_IP:$replacement_dashboard_port" <<<"$device_state" \
  || die "owned browser proxy was not replaced after its port setting changed"
curl --noproxy '*' -fsS --max-time 5 \
  "http://$TAILSCALE_IP:$replacement_dashboard_port/" | grep -F >/dev/null 'Directory listing'
if curl --noproxy '*' -fsS --connect-timeout 2 \
  "http://$TAILSCALE_IP:$dashboard_port/" >/dev/null 2>&1; then
  die "old owner endpoint survived route replacement"
fi
PATH="$STATE/fakebin:$PATH" yard "$YARD" security --require-live --quiet

yard "$YARD" config unset HERMES_DASHBOARD_ADVERTISE_HOST --scope yard --yes
yard "$YARD" config unset HERMES_DASHBOARD_HOST_PORT --scope yard --yes
PATH="$STATE/fakebin:$PATH" yard "$YARD" dashboard down --yes
if incus config device list "$instance" --project "$project" | grep -x hermes-dashboard >/dev/null; then
  die "dashboard down left the owned proxy device"
fi
if [ -n "$(incus config get "$instance" user.subyard.resource.hermes-dashboard \
  --project "$project")" ]; then
  die "dashboard down left owner-side route metadata"
fi
if curl --noproxy '*' -fsS --connect-timeout 2 \
  "http://$TAILSCALE_IP:$replacement_dashboard_port/" >/dev/null 2>&1; then
  die "owner endpoint survived route withdrawal"
fi

printf '  [ .. ] tearing down only the marked disposable yard\n'
definition_before_teardown="$(sha256sum "$definition")"
state_dir="$SUBYARD_CONFIG_HOME/yards/$YARD/projects"
if [ -e "$state_dir" ] || [ -L "$state_dir" ]; then
  [ -d "$state_dir" ] && [ ! -L "$state_dir" ] \
    || die "Hermes project state is unsafe before teardown"
fi
yard "$YARD" teardown --yes
[ -f "$definition" ] && [ ! -L "$definition" ] \
  || die "reusable yard definition disappeared during teardown"
[ "$(stat -c %a "$definition")" = 600 ] \
  || die "yard definition mode changed during teardown"
[ "$(sha256sum "$definition")" = "$definition_before_teardown" ] \
  || die "yard definition changed during teardown"
if incus project show "$project" >/dev/null 2>&1; then
  die "Hermes Incus project survived teardown"
fi
[ ! -e "$state_dir" ] && [ ! -L "$state_dir" ] \
  || die "Hermes project state survived teardown"
YARD=""
printf '  [ ok ] substrate isolation, software independence, persistence and typed route verified\n'
