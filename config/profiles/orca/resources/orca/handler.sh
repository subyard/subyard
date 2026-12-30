#!/usr/bin/env bash
# Minimal stock Orca server inside a yard; owner-host transport stays outside.
set -euo pipefail

RESOURCE_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SUBYARD_ROOT="$(cd "$RESOURCE_DIR/../../../../.." && pwd)"
SCRIPT_DIR="$SUBYARD_ROOT/scripts"
# shellcheck source=scripts/lib/engine-context.sh
. "$SCRIPT_DIR/lib/engine-context.sh"
subyard_require_engine_context
# shellcheck source=scripts/lib/ui.sh
. "$SCRIPT_DIR/lib/ui.sh"
# shellcheck source=scripts/lib/host.sh
. "$SCRIPT_DIR/lib/host.sh"
# shellcheck source=scripts/lib-service.sh
. "$SCRIPT_DIR/lib-service.sh"
# shellcheck source=scripts/lib/owner-address.sh
. "$SCRIPT_DIR/lib/owner-address.sh"

# Within a bracketed step of a runtime apply, a guest command proves that it ran:
# the guest maps its own failure to status 200, which an Incus transport error
# never returns. The last command's class is kept for the failure report.
yexec() {
  if [ -z "${ORCA_RUNTIME_EFFECT:-}" ] || [ -z "${ORCA_GUEST_STEP_STATUS:-}" ]; then
    # An explicit status: a bare return inside the EXIT trap would return the
    # status that started the trap instead.
    incus exec "$YARD_INSTANCE_NAME" "${PROJ[@]}" -- "$@"
    return $?
  fi
  local status=0
  incus exec "$YARD_INSTANCE_NAME" "${PROJ[@]}" -- sh -c '"$@" || exit 200' subyard-orca-guest-step "$@" || status=$?
  case "$status" in
    0) printf 'ok\n' ;;
    200) printf 'guest-failed\n' ;;
    *) printf 'transport\n' ;;
  esac >"$ORCA_GUEST_STEP_STATUS"
  return "$status"
}

ORCA_PROFILE_DIR="$(cd "$RESOURCE_DIR/../.." && pwd)"
# shellcheck source=config/profiles/orca/release.env
. "$ORCA_PROFILE_DIR/release.env"
ORCA_UNIT=subyard-orca.service
ORCA_DEVICE=orca-server
ORCA_EXEC=/usr/bin/orca-ide
ORCA_STATE=/srv/agents/orca
ORCA_READY="$ORCA_STATE/ready.json"
ORCA_MOBILE_REQUEST="$ORCA_READY.mobile-request"
ORCA_PAIR_PENDING=0
ORCA_CAPTURE=/usr/local/libexec/subyard/orca-capture-ready
ORCA_INGRESS=/usr/local/libexec/subyard/orca-ingress
ORCA_SYNC=/usr/local/libexec/subyard/projects-changed.d/orca
ORCA_REGISTRATION=/usr/local/libexec/subyard/orca-registration
ORCA_CODEX_PROFILE=/etc/profile.d/subyard-orca-codex.sh
ORCA_CODEX_BIN=/usr/local/libexec/subyard/orca-codex/codex
ORCA_CLAUDE_BIN=/usr/local/libexec/subyard/orca-claude/claude
ORCA_CONTRACT_DIGEST=/usr/local/libexec/subyard/orca-contract.sha256
ORCA_REGISTRATION_DIGEST=/usr/local/libexec/subyard/orca-registration.sha256
ORCA_REGISTRATION_LOCK=/usr/local/libexec/subyard/orca-registration.lock
ORCA_DISCOVERY_UNIT=subyard-orca-discovery.service
ORCA_DISCOVERY_TIMER=subyard-orca-discovery.timer
ORCA_CONTRACT_VERSION=7
ORCA_GUEST_PORT=6768
ORCA_RUNTIME_CHANGED=0
ORCA_TMP_DIR=
ORCA_GUEST_TMP_DIR=
# The runtime apply phase (apply or verify), and the same value while a guest-side
# step runs whose failure affects only this yard; the class of its last guest command.
ORCA_RUNTIME_PHASE=
ORCA_RUNTIME_EFFECT=
ORCA_GUEST_STEP_STATUS=

# The one fixed-path list of this profile (resources/orca/fixed-paths): every
# Orca-installed guest path, read by the observer's link check, the apply's
# link refusal and `orca remove`, so the three can never diverge.
# shellcheck source=config/profiles/orca/resources/orca/fixed-paths.bash
. "$RESOURCE_DIR/fixed-paths.bash"
ORCA_FIXED_PATHS=() ORCA_FIXED_UNIT_FILES=() ORCA_FIXED_UNIT_HELPERS=() ORCA_FIXED_OTHER_PATHS=()
orca_fixed_entries="$(orca_fixed_paths_parse "$RESOURCE_DIR/fixed-paths")" || exit 1
while read -r orca_kind orca_path; do
  case "$orca_kind" in
    unit) ORCA_FIXED_UNIT_FILES+=("$orca_path") ;;
    unit-helper) ORCA_FIXED_UNIT_HELPERS+=("$orca_path") ;;
    path) ORCA_FIXED_OTHER_PATHS+=("$orca_path") ;;
  esac
  ORCA_FIXED_PATHS+=("$orca_path")
done <<<"$orca_fixed_entries"
unset orca_kind orca_path orca_fixed_entries

valid_guest_tmp_dir() {
  [[ "$1" =~ ^/tmp/subyard-orca\.[A-Za-z0-9]{6,}$ ]]
}

cleanup_guest() {
  [ -z "$ORCA_GUEST_TMP_DIR" ] && return 0
  valid_guest_tmp_dir "$ORCA_GUEST_TMP_DIR" || return 1
  yexec rm -rf -- "$ORCA_GUEST_TMP_DIR" || return 1
  ORCA_GUEST_TMP_DIR=
}

cleanup() {
  local status=$? cleanup_failed=0 effect="$ORCA_RUNTIME_EFFECT" step=""
  if [ -n "$ORCA_GUEST_STEP_STATUS" ]; then
    step="$(cat -- "$ORCA_GUEST_STEP_STATUS" 2>/dev/null || true)"
    rm -f -- "$ORCA_GUEST_STEP_STATUS" || cleanup_failed=1
  fi
  ORCA_RUNTIME_EFFECT=''
  ORCA_GUEST_STEP_STATUS=''
  if [ "$ORCA_PAIR_PENDING" -eq 1 ]; then
    clear_mobile_request >/dev/null 2>&1 || cleanup_failed=1
  fi
  cleanup_guest >/dev/null 2>&1 || cleanup_failed=1
  if [ -n "$ORCA_TMP_DIR" ]; then
    rm -rf -- "$ORCA_TMP_DIR" || cleanup_failed=1
  fi
  [ "$status" -ne 0 ] || [ "$cleanup_failed" -eq 0 ] || return 1
  # Debris the handler could not remove makes the outcome not yard-local.
  [ "$cleanup_failed" -ne 0 ] || report_runtime_yard_failure "$status" "$effect" "$step"
  return "$status"
}

# A guest-side step of a runtime apply whose guest command itself ran and failed
# affects only this yard; its init repeats the same apply. Interruption, Incus
# transport errors, host staging, file pushes, safety guards, refused assessments
# and a guest that no longer answers report nothing and stay blocking. The record
# carries the core's per-apply nonce, which guests never receive, so relayed guest
# output cannot forge it.
report_runtime_yard_failure() { # <status> <effect> <last guest command class>
  [ "$1" -ne 0 ] && [ "$1" -ne 130 ] && [ "$1" -ne 143 ] && [ -n "$2" ] && [ "$3" = guest-failed ] || return 0
  [[ "${SUBYARD_PROFILE_RUNTIME_DIAGNOSTIC_NONCE:-}" =~ ^[0-9a-f]{32}$ ]] || return 0
  [ "$(power_state "$INCUS_PROJECT" "$YARD_INSTANCE_NAME" 2>/dev/null)" = RUNNING ] || return 0
  yexec true >/dev/null 2>&1 || return 0
  # A leading newline keeps the record on its own line after guest stderr
  # that did not end with one.
  printf '\nsubyard-profile-runtime-diagnostic-v1 %s %s yard-local\n' "$SUBYARD_PROFILE_RUNTIME_DIAGNOSTIC_NONCE" "$2" >&2
  local yard="${PROG:-yard} -Y ${YARD_NAME:-default}"
  printf "Orca: fix the cause and run '%s init', or remove Orca from this yard with '%s orca remove' and then run '%s init'\n" \
    "$yard" "$yard" "$yard" >&2
}

# Bracket guest-side commands of a runtime apply; outside an apply both are no-ops.
yard_local_begin() { ORCA_RUNTIME_EFFECT="$ORCA_RUNTIME_PHASE"; }
yard_local_end() { ORCA_RUNTIME_EFFECT=; }
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

clear_mobile_request() {
  yexec runuser -u "${DEV_USER:-dev}" -- bash -c '
    if [ -f "$1" ] && IFS= read -r owner < "$1" && [ "$owner" = "$2" ]; then
      rm -f -- "$1"
    fi
  ' _ "$ORCA_MOBILE_REQUEST" "$SUBYARD_OPERATION_ID" || return 1
  ORCA_PAIR_PENDING=0
}

# The live orca-server device as JSON with sorted keys, or null without one. A failed read fails.
orca_device() { incus_device "$YARD_INSTANCE_NAME" "$INCUS_PROJECT" "$ORCA_DEVICE"; }

# Set ORCA_YARD_POWER, which is empty for a yard that does not exist. Before init its project does
# not exist either, so the read covers all projects. A failed read ends the script.
read_yard_power() {
  local body
  ORCA_YARD_POWER=''
  command -v incus >/dev/null 2>&1 || return 0
  incus_preflight >&2
  body="$(incus query '/1.0/instances?recursion=1&all-projects=true')" && ORCA_YARD_POWER="$(jq -nr --arg project "$INCUS_PROJECT" --arg name "$YARD_INSTANCE_NAME" \
    'input | map(select(.project == $project and .name == $name))[0].status // "" | ascii_upcase' <<<"$body")" ||
    die "could not read yard '$YARD_INSTANCE_NAME' from Incus"
}

release_ready() {
  yexec test -x "$ORCA_EXEC" >/dev/null 2>&1 &&
    [ "$(yexec dpkg-query -W -f='${Version}' orca-ide 2>/dev/null)" = "$ORCA_VERSION" ]
}

readiness_ready() {
  # A client update appends a new ready record without issuing a pairing link.
  yexec jq -e -s '
    .[-1] | .type == "orca_server_ready" and .schemaVersion == 1 and
    (.pairing | (.available == false and .reason == "disabled_by_operator") or
      (.available == true and (.url | type == "string" and startswith("orca://pair?"))))
  ' "$ORCA_READY" >/dev/null 2>&1
}

service_endpoint_ready() {
  yexec systemctl is-active --quiet "$ORCA_UNIT" >/dev/null 2>&1 &&
    yexec bash -c "exec 3<>/dev/tcp/127.0.0.1/$ORCA_GUEST_PORT" >/dev/null 2>&1
}

service_ready() {
  service_endpoint_ready && readiness_ready
}

owner_endpoint_ready() {
  curl --silent --output /dev/null --connect-timeout 3 --max-time 5 \
    "http://$ORCA_OWNER_IP:$ORCA_HOST_PORT/"
}

ingress_active() {
  # Drain the stream so a matching marker cannot cause producer SIGPIPE.
  yexec nft list chain inet subyard_orca input 2>/dev/null |
    grep -F 'comment "subyard-orca-managed"' >/dev/null
}

wait_service_ready() {
  local _
  for _ in $(seq 1 120); do
    service_ready && return 0
    sleep 1
  done
  return 1
}

wait_service_endpoint_ready() {
  local _
  for _ in $(seq 1 120); do
    service_endpoint_ready && return 0
    sleep 1
  done
  return 1
}

wait_owner_endpoint() {
  local _
  for _ in $(seq 1 30); do
    owner_endpoint_ready && return 0
    sleep 1
  done
  return 1
}

select_release() {
  case "$(yexec dpkg --print-architecture)" in
    amd64)
      ORCA_RELEASE_URL="$ORCA_DEB_AMD64_URL"
      ORCA_RELEASE_SHA256="$ORCA_DEB_AMD64_SHA256"
      ;;
    arm64)
      ORCA_RELEASE_URL="$ORCA_DEB_ARM64_URL"
      ORCA_RELEASE_SHA256="$ORCA_DEB_ARM64_SHA256"
      ;;
    *) die "Orca $ORCA_VERSION has no pinned deb for this yard architecture" ;;
  esac
}

require_runtime_settings() {
  [ -n "${ORCA_HOST_PORT:-}" ] \
    || die "ORCA_HOST_PORT is required for this yard (set a unique per-yard port)"
  [ -n "${ORCA_ADVERTISE_HOST:-}" ] \
    || die "ORCA_ADVERTISE_HOST is required (Tailscale hostname or 127.0.0.1 for SSH)"
  [[ "$ORCA_ADVERTISE_HOST" =~ ^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$ ]] \
    || die "ORCA_ADVERTISE_HOST must be a hostname or IPv4 address without scheme, path or port"
  case "$ORCA_HOST_PORT" in
    *[!0-9]*|'') die "ORCA_HOST_PORT must be a decimal integer" ;;
  esac
  [ "$ORCA_HOST_PORT" -ge 1 ] && [ "$ORCA_HOST_PORT" -le 65535 ] \
    || die "ORCA_HOST_PORT must be in range 1..65535"
  [ "$ORCA_HOST_PORT" != "${SSH_PORT:-}" ] \
    || die "ORCA_HOST_PORT collides with this yard's SSH_PORT"
  [ "$ORCA_HOST_PORT" != "${ADB_PROXY_PORT:-}" ] \
    || die "ORCA_HOST_PORT collides with this yard's ADB_PROXY_PORT"
  [ "$ORCA_HOST_PORT" != "${ADB_CONSOLE_PROXY_PORT:-}" ] \
    || die "ORCA_HOST_PORT collides with this yard's ADB_CONSOLE_PROXY_PORT"
}

resolve_owner_address() {
  local candidate count=0
  local -a tailscale_ips=() resolved_ips=()
  case "$ORCA_ADVERTISE_HOST" in
    127.0.0.1|localhost)
      ORCA_OWNER_IP=127.0.0.1
      ORCA_TRANSPORT=SSH
      return
      ;;
  esac
  command -v tailscale >/dev/null 2>&1 \
    || die "tailscale CLI is required on the owner host for a non-loopback Orca address"
  mapfile -t tailscale_ips < <(tailscale ip -4 2>/dev/null | sed '/^$/d')
  [ "${#tailscale_ips[@]}" -gt 0 ] || die "the owner host has no active Tailscale IPv4 address"
  mapfile -t resolved_ips < <(
    getent ahostsv4 "$ORCA_ADVERTISE_HOST" 2>/dev/null |
      awk '{print $1}' | sort -u
  )
  for candidate in "${tailscale_ips[@]}"; do
    if printf '%s\n' "${resolved_ips[@]}" | grep -Fx >/dev/null "$candidate" &&
      ip -4 -brief address show scope global |
        awk '{sub(/\/.*/, "", $3); print $3}' | grep -Fx >/dev/null "$candidate"; then
      ORCA_OWNER_IP="$candidate"
      count=$((count + 1))
    fi
  done
  [ "$count" -eq 1 ] \
    || die "ORCA_ADVERTISE_HOST must resolve to exactly one active IPv4 address from 'tailscale ip -4'"
  ORCA_TRANSPORT=Tailscale
}

# Whether the live orca-server device is Orca's own route: it matches the receipt or, with an
# empty receipt, has exactly the shape Orca publishes, because an earlier release's down could
# drop the receipt and leave the route published. up, down and remove all decide by this.
orca_route_is_ours() { # <device> <receipt>
  local fields nl=$'\n'
  fields="$(jq -r 'objects | select(keys == ["bind", "connect", "listen", "type"]) | to_entries[] | "\(.key)=\(.value)"' <<<"$1")"
  [ -n "$fields" ] || return 1
  if [ -z "$2" ]; then
    [[ "$fields" =~ ^bind=host${nl}connect=tcp:127\.0\.0\.1:([0-9]+)${nl}listen=tcp:([0-9.]+):[0-9]+${nl}type=proxy$ ]] &&
      [ "${BASH_REMATCH[1]}" = "$ORCA_GUEST_PORT" ] || return 1
    [ "${BASH_REMATCH[2]}" = 127.0.0.1 ] || subyard_owner_tail_address "${BASH_REMATCH[2]}" || return 1
    return 0
  fi
  [ "$2" = "v1:$(printf 'v1\n%s\n' "$fields" | sha256sum | awk '{print $1}')" ]
}

# One text for up, down and remove.
foreign_route_text() {
  printf '%s' "device '$ORCA_DEVICE' of another owner stays attached to yard '$YARD_INSTANCE_NAME'; its port may still be published. If it is not needed, remove it: incus config device remove $YARD_INSTANCE_NAME $ORCA_DEVICE --project $INCUS_PROJECT"
}

warn_foreign_route() { warn "$(foreign_route_text)" >&2; }

# Up stops before its first change when another owner's device holds the name.
refuse_foreign_route() {
  local route
  read_yard_power
  [ -n "$ORCA_YARD_POWER" ] || return 0
  route="$(orca_route_state)" || die 'Orca route metadata is invalid or could not be read'
  case "$route" in foreign:*) die "$(foreign_route_text)" ;; esac
}

route_matches() { # [device]
  local device="${1:-}"
  [ -n "$device" ] || device="$(orca_device)" || exit 1
  jq -e --arg listen "tcp:$ORCA_OWNER_IP:$ORCA_HOST_PORT" --arg connect "tcp:127.0.0.1:$ORCA_GUEST_PORT" \
    '. == {type: "proxy", bind: "host", listen: $listen, connect: $connect}' <<<"$device" >/dev/null
}

refuse_port_collision() { # after refuse_foreign_route
  # A yard that does not exist yet has no route to read.
  if [ -n "$ORCA_YARD_POWER" ]; then
    route_matches && return 0
  fi
  if ss -Hltn "sport = :$ORCA_HOST_PORT" |
    awk '{print $4}' |
    grep -E >/dev/null "^($ORCA_OWNER_IP|0\\.0\\.0\\.0|\\*):$ORCA_HOST_PORT$"; then
    die "owner endpoint $ORCA_OWNER_IP:$ORCA_HOST_PORT is already in use"
  fi
}

download_release() {
  ORCA_TMP_DIR="$(mktemp -d)"
  ORCA_ARTIFACT="$ORCA_TMP_DIR/orca-ide_$ORCA_VERSION.deb"
  info "downloading pinned Orca $ORCA_VERSION deb"
  local status=0
  subyard_download_https_atomic --checksum "$ORCA_RELEASE_SHA256" "$ORCA_RELEASE_URL" "$ORCA_ARTIFACT" || status=$?
  [ "$status" != 3 ] || die "Orca deb SHA-256 mismatch; installed runtime was not changed"
  [ "$status" = 0 ] || die "could not download pinned Orca $ORCA_VERSION"
}

dependencies_ready() {
  yexec bash -se <<'YARD'
for package in dbus-user-session file git python3 jq nftables zlib1g-dev \
  libasound2t64 libgbm1 libgtk-3-0t64 libnss3; do
  [ "$(dpkg-query -W -f='${Status}' "$package" 2>/dev/null)" = 'install ok installed' ] || exit 1
done
YARD
}

ensure_dependencies() {
  dependencies_ready && { ok "Orca headless dependencies already installed"; return 0; }
  info "installing Orca headless dependencies"
  subyard_guest_work_prefix
  yexec "${SUBYARD_GUEST_WORK[@]}" apt-get update -qq
  yexec "${SUBYARD_GUEST_WORK[@]}" env DEBIAN_FRONTEND=noninteractive apt-get install -y -qq \
    dbus-user-session file git python3 jq nftables zlib1g-dev \
    libasound2t64 libgbm1 libgtk-3-0t64 libnss3 >/dev/null
  dependencies_ready || die "Orca headless dependencies did not converge"
}

install_release() {
  release_ready && { ok "Orca $ORCA_VERSION release already verified"; return 0; }
  download_release
  local guest_artifact="/tmp/subyard-orca-$ORCA_VERSION.deb"
  svc_install_file "$ORCA_ARTIFACT" "$guest_artifact" 0644 >/dev/null
  yexec bash -se < "$RESOURCE_DIR/apt-source.bash"
  subyard_guest_work_prefix
  yexec "${SUBYARD_GUEST_WORK[@]}" env DEBIAN_FRONTEND=noninteractive apt-get install -y -qq "$guest_artifact" >/dev/null
  yexec rm -f -- "$guest_artifact"
  release_ready || die "verified Orca release did not install correctly"
  ORCA_RUNTIME_CHANGED=1
  ok "installed verified Orca $ORCA_VERSION release"
}

# shellcheck source=config/profiles/orca/resources/orca/registration-contract.sh
. "$RESOURCE_DIR/registration-contract.sh"

observe_registration_contract() {
  local desired
  local -a names=()
  desired="$(registration_desired_digest)" || die "Orca registration helper contract unavailable"
  mapfile -t names < <(registration_names)
  yexec bash -se -- "$desired" "$ORCA_SYNC" "$ORCA_REGISTRATION" \
    "$ORCA_REGISTRATION_DIGEST" "$ORCA_REGISTRATION_LOCK" "$ORCA_EXEC" \
    "/etc/systemd/system/$ORCA_UNIT" "/etc/systemd/system/$ORCA_DISCOVERY_UNIT" \
    "/etc/systemd/system/$ORCA_DISCOVERY_TIMER" "$ORCA_CODEX_PROFILE" "$ORCA_CODEX_BIN" "$ORCA_CLAUDE_BIN" \
    "${#ORCA_FIXED_PATHS[@]}" "${ORCA_FIXED_PATHS[@]}" "${names[@]}" < "$RESOURCE_DIR/registration-observer.bash"
}

stage_registration_contract() {
  ORCA_TMP_DIR="${ORCA_TMP_DIR:-$(mktemp -d)}"
  local sync="$ORCA_TMP_DIR/orca-sync"
  local source desired version
  render_registration_hook >"$sync"
  render_registration_hook discover >"$ORCA_TMP_DIR/discover"
  render_discovery_service >"$ORCA_TMP_DIR/$ORCA_DISCOVERY_UNIT"
  render_discovery_timer >"$ORCA_TMP_DIR/$ORCA_DISCOVERY_TIMER"
  render_codex_profile >"$ORCA_TMP_DIR/orca-codex-profile"
  render_codex_bin >"$ORCA_TMP_DIR/orca-codex-bin"
  render_claude_bin >"$ORCA_TMP_DIR/orca-claude-bin"
  chmod 0755 "$sync"
  desired="$(registration_desired_digest)" || die "Orca registration helper contract unavailable"
  version="$(registration_contract_version)" || die "Orca registration helper contract unavailable"
  yard_local_begin
  [ -n "$ORCA_GUEST_TMP_DIR" ] || ORCA_GUEST_TMP_DIR="$(yexec mktemp -d /tmp/subyard-orca.XXXXXX)"
  yard_local_end
  valid_guest_tmp_dir "$ORCA_GUEST_TMP_DIR" \
    || die "Orca guest staging returned an unsafe temporary path"
  svc_install_file "$sync" "$ORCA_GUEST_TMP_DIR/orca-sync" 0755 >/dev/null
  local -a sources=()
  registration_sources_complete || return 1
  mapfile -t sources < <(registration_sources)
  for source in "${sources[@]}"; do
    svc_install_file "$source" "$ORCA_GUEST_TMP_DIR/${source##*/}" 0644 >/dev/null
  done
  for source in "$ORCA_TMP_DIR/discover" "$ORCA_TMP_DIR/$ORCA_DISCOVERY_UNIT" "$ORCA_TMP_DIR/$ORCA_DISCOVERY_TIMER" \
    "$ORCA_TMP_DIR/orca-codex-profile" "$ORCA_TMP_DIR/orca-codex-bin" "$ORCA_TMP_DIR/orca-claude-bin"; do
    svc_install_file "$source" "$ORCA_GUEST_TMP_DIR/${source##*/}" 0644 >/dev/null
  done
  yard_local_begin
  yexec bash -se -- "$ORCA_GUEST_TMP_DIR" "$ORCA_SYNC" "$ORCA_REGISTRATION" \
    "$ORCA_REGISTRATION_DIGEST" "$ORCA_REGISTRATION_LOCK" "$version" \
    "/etc/systemd/system/$ORCA_DISCOVERY_UNIT" "/etc/systemd/system/$ORCA_DISCOVERY_TIMER" \
    "$ORCA_CODEX_PROFILE" "$ORCA_CODEX_BIN" "$ORCA_CLAUDE_BIN" "$ORCA_STATE" <<'YARD'
set -euo pipefail
stage="$1"; hook="$2"; directory="$3"; marker="$4"; lock="$5"; version="$6"
discovery_service="$7"; discovery_timer="$8"
codex_profile="$9"; codex_bin="${10}"; claude_bin="${11}"; state="${12}"
install -d -m 0755 "$(dirname "$lock")"
touch "$lock"
chmod 0644 "$lock"
chown 0:0 "$lock"
exec 9>"$lock"
flock -x 9
install -d -m 0755 "$directory" "$(dirname "$hook")" "$(dirname "$discovery_service")" \
  "$(dirname "$codex_profile")" "$(dirname "$codex_bin")" "$(dirname "$claude_bin")"
rm -f -- "$marker"
for installed in "$directory"/*.py; do
  [ -e "$installed" ] || continue
  [ -f "$stage/${installed##*/}" ] || rm -f -- "$installed"
done
for source in "$stage"/*.py; do install -m 0644 "$source" "$directory/${source##*/}"; done
install -m 0755 "$stage/orca-sync" "$hook"
install -m 0755 "$stage/discover" "$directory/discover"
install -m 0644 "$stage/${discovery_service##*/}" "$discovery_service"
install -m 0644 "$stage/${discovery_timer##*/}" "$discovery_timer"
install -m 0644 "$stage/orca-codex-profile" "$codex_profile"
install -m 0755 "$stage/orca-codex-bin" "$codex_bin"
install -m 0755 "$stage/orca-claude-bin" "$claude_bin"
# Earlier releases kept a search database here and create it again after a rollback.
rm -f -- "$state/subyard-discovery.sqlite3" "$state/subyard-discovery.sqlite3-wal" \
  "$state/subyard-discovery.sqlite3-shm" "$state/subyard-discovery.lock"
temporary="$marker.$$"
printf '%s\n' "$version" >"$temporary"
chmod 0644 "$temporary"
mv "$temporary" "$marker"
YARD
  yexec systemctl daemon-reload
  yexec systemctl enable --now "$ORCA_DISCOVERY_TIMER" >/dev/null
  yard_local_end
}

render_runtime_service() { # <guest-uid>
  local guest_uid="$1"
  cat <<UNIT
[Unit]
Description=Subyard Orca remote server
After=network-online.target user@$guest_uid.service
Wants=network-online.target user@$guest_uid.service

[Service]
Type=simple
User=${DEV_USER:-dev}
Group=${DEV_USER:-dev}
Environment=HOME=/home/${DEV_USER:-dev}
Environment=SSH_AUTH_SOCK=/home/${DEV_USER:-dev}/.ssh/subyard-agent.sock
Environment=XDG_CONFIG_HOME=/home/${DEV_USER:-dev}/.config
Environment=ORCA_USER_DATA_PATH=$ORCA_STATE/config/orca
Environment=LIBGL_ALWAYS_SOFTWARE=1
Environment=SUBYARD_ORCA_CODEX_CONFIG=1
WorkingDirectory=/srv/workspaces
ExecStartPre=+$ORCA_INGRESS up $ORCA_GUEST_PORT
ExecStart=$ORCA_CAPTURE $ORCA_READY $ORCA_EXEC serve --port $ORCA_GUEST_PORT --pairing-address $ORCA_ADVERTISE_HOST:$ORCA_HOST_PORT --json
ExecStopPost=+$ORCA_INGRESS down
Restart=on-failure
RestartSec=2
TimeoutStartSec=120
TimeoutStopSec=30
KillMode=mixed
UMask=0077

[Install]
WantedBy=multi-user.target
UNIT
}

stage_runtime_contract() {
  ensure_linger
  ORCA_TMP_DIR="${ORCA_TMP_DIR:-$(mktemp -d)}"
  local ingress="$ORCA_TMP_DIR/orca-ingress"
  local capture="$ORCA_TMP_DIR/orca-capture-ready"
  local sync="$ORCA_TMP_DIR/orca-sync"
  local unit="$ORCA_TMP_DIR/$ORCA_UNIT"
  local source contract_version guest_uid
  yard_local_begin
  guest_uid="$(yexec id -u "${DEV_USER:-dev}")" || die 'Orca development user UID unavailable'
  yard_local_end
  [[ "$guest_uid" =~ ^[0-9]+$ ]] || die 'Orca development user UID is invalid'
  local -a helpers=()
  mapfile -t helpers < <(registration_files)
  contract_version="$(registration_contract_version)" || die "Orca registration helper contract unavailable"
  yard_local_begin
  ORCA_GUEST_TMP_DIR="$(yexec mktemp -d /tmp/subyard-orca.XXXXXX)"
  yard_local_end
  valid_guest_tmp_dir "$ORCA_GUEST_TMP_DIR" \
    || die "Orca guest staging returned an unsafe temporary path"
  local guest_ingress="$ORCA_GUEST_TMP_DIR/orca-ingress"
  local guest_capture="$ORCA_GUEST_TMP_DIR/orca-capture-ready"
  local guest_unit="$ORCA_GUEST_TMP_DIR/$ORCA_UNIT"
  cat >"$ingress" <<'INGRESS'
#!/usr/bin/env bash
set -euo pipefail
table=subyard_orca
marker=subyard-orca-managed
case "${1:-}" in
  up)
    port="${2:?guest port is required}"
    if nft list table inet "$table" >/dev/null 2>&1; then
      nft list chain inet "$table" input | grep -F "comment \"$marker\"" >/dev/null \
        || { printf 'refusing unowned nft table inet %s\n' "$table" >&2; exit 1; }
      nft delete table inet "$table"
    fi
    nft add table inet "$table"
    nft "add chain inet $table input { type filter hook input priority -10; policy accept; comment \"$marker\"; }"
    nft add rule inet "$table" input iifname != lo tcp dport "$port" reject
    ;;
  down)
    if nft list table inet "$table" >/dev/null 2>&1; then
      nft list chain inet "$table" input | grep -F "comment \"$marker\"" >/dev/null \
        || { printf 'refusing unowned nft table inet %s\n' "$table" >&2; exit 1; }
      nft delete table inet "$table"
    fi
    ;;
  *) printf 'usage: %s up <port> | down\n' "$0" >&2; exit 2 ;;
esac
INGRESS
  cat >"$capture" <<'CAPTURE'
#!/usr/bin/env bash
set -euo pipefail
ready="${1:?ready file is required}"
shift
umask 077
# Consume the request before starting Orca, including a failed startup. A later
# systemd retry or ordinary restart must use the normal Desktop pairing scope.
if [ -f "$ready.mobile-request" ]; then
  rm -- "$ready.mobile-request"
  set -- "$@" --mobile-pairing
fi
exec "$@" >"$ready"
CAPTURE
  # Orca's bash startup sources /etc/profile before injecting its agent command.
  # Remote clients can send their own stock YOLO argument, bypassing server defaults.
  # Keep the native CLI and SSH/VS Code shells unchanged; this is a launch default,
  # not a security boundary against explicit commands or in-session mode changes.
  # An existing function suppresses Orca's own wrapper; codex_launch.py also owns
  # its supported --no-daemon policy and managed-account hook preparation.
  render_registration_hook >"$sync"
  render_runtime_service "$guest_uid" >"$unit"
  chmod 0755 "$ingress" "$capture" "$sync"
  svc_install_file "$ingress" "$guest_ingress" 0755 >/dev/null
  svc_install_file "$capture" "$guest_capture" 0755 >/dev/null
  svc_install_file "$unit" "$guest_unit" 0644 >/dev/null
  stage_registration_contract
  yard_local_begin
  if ! yexec cmp -s "$guest_ingress" "$ORCA_INGRESS" ||
    ! yexec cmp -s "$guest_capture" "$ORCA_CAPTURE" ||
    ! yexec cmp -s "$guest_unit" "/etc/systemd/system/$ORCA_UNIT" ||
    ! ingress_active; then
    ORCA_RUNTIME_CHANGED=1
  fi
  yexec install -d -m 0755 "$(dirname "$ORCA_CAPTURE")" "$(dirname "$ORCA_SYNC")"
  yexec install -m 0755 "$guest_ingress" "$ORCA_INGRESS"
  yexec install -m 0755 "$guest_capture" "$ORCA_CAPTURE"
  yexec install -m 0644 "$guest_unit" "/etc/systemd/system/$ORCA_UNIT"
  yexec bash -se -- "$ORCA_CONTRACT_DIGEST" "$contract_version" \
    "$ORCA_INGRESS" "$ORCA_CAPTURE" "$ORCA_SYNC" "$ORCA_CODEX_PROFILE" "$ORCA_CODEX_BIN" "$ORCA_CLAUDE_BIN" "/etc/systemd/system/$ORCA_UNIT" "${helpers[@]}" <<'YARD'
set -euo pipefail
marker="$1"; version="$2"; shift 2
digest="$(sha256sum "$@" | sha256sum | awk '{print $1}')"
temporary="$marker.$$"
printf '%s:%s\n' "$version" "$digest" >"$temporary"
chmod 0644 "$temporary"
mv "$temporary" "$marker"
YARD
  yexec bash -se -- "${DEV_USER:-dev}" "$ORCA_STATE" "$ORCA_READY" <<'YARD'
set -euo pipefail
dev_user="$1"
state="$2"
ready="$3"
install -d -o "$dev_user" -g "$dev_user" -m 0700 \
  "$state" "$state/config" "$state/data" "$state/state"
touch "$ready"
chown "$dev_user:$dev_user" "$ready"
chmod 0600 "$ready"
YARD
  yexec systemctl daemon-reload
  yard_local_end
  cleanup_guest || die "Orca guest staging directory could not be removed"
}

clear_deferred_route() {
  local key=user.subyard.deferred_publication.orca-server value
  orca_route_state >/dev/null || return 1
  value="$(incus config get "$YARD_INSTANCE_NAME" "$key" "${PROJ[@]}")" || return 1
  [ -z "$value" ] || incus config unset "$YARD_INSTANCE_NAME" "$key" "${PROJ[@]}" >/dev/null
}

set_route_receipt() {
  local fingerprint
  fingerprint="$(printf 'v1\nbind=host\nconnect=tcp:127.0.0.1:%s\nlisten=tcp:%s:%s\ntype=proxy\n' "$ORCA_GUEST_PORT" "$ORCA_OWNER_IP" "$ORCA_HOST_PORT" | sha256sum | awk '{print $1}')"
  incus config set "$YARD_INSTANCE_NAME" user.subyard.resource.orca-server "v1:$fingerprint" "${PROJ[@]}" >/dev/null
}

# Another owner's device stays attached.
remove_route() {
  local marker device
  clear_deferred_route || return 1
  marker="$(incus config get "$YARD_INSTANCE_NAME" user.subyard.resource.orca-server "${PROJ[@]}")" || return 1
  device="$(orca_device)" || return 1
  if [ "$device" != null ]; then
    orca_route_is_ours "$device" "$marker" || return 0
    incus_detach_route "$YARD_INSTANCE_NAME" "$INCUS_PROJECT" "$ORCA_DEVICE" || return 1
  fi
  [ -z "$marker" ] || incus config unset "$YARD_INSTANCE_NAME" user.subyard.resource.orca-server "${PROJ[@]}" >/dev/null
}

owned_route_matches() {
  local marker device
  device="$(orca_device)" || exit 1
  route_matches "$device" || return 1
  marker="$(incus config get "$YARD_INSTANCE_NAME" user.subyard.resource.orca-server "${PROJ[@]}")" || return 1
  [ -n "$marker" ] && orca_route_is_ours "$device" "$marker" && orca_route_state >/dev/null
}

# Bind cancellation and stale-plan checks to both the live route and saved exact
# route. A journal never authorizes removal when its current owner differs.
# "foreign:<digest>" is a device without any Orca metadata that is not Orca's route.
orca_route_state() {
  local marker saved device state=absent
  marker="$(incus config get "$YARD_INSTANCE_NAME" user.subyard.resource.orca-server "${PROJ[@]}")" || return 1
  saved="$(incus config get "$YARD_INSTANCE_NAME" user.subyard.deferred_publication.orca-server "${PROJ[@]}")" || return 1
  device="$(orca_device)" || return 1
  if [ "$device" != null ]; then
    state="device:$(printf '%s\n' "$device" | sha256sum | awk '{print $1}')"
    if ! orca_route_is_ours "$device" "$marker"; then
      [ -z "$marker" ] || die 'invalid Orca route ownership receipt'
      [ -n "$saved" ] || { printf 'foreign:%s' "${state#device:}"; return 0; }
    fi
  fi
  if [ -n "$saved" ]; then
    python3 -B - "$marker" "$saved" "$ORCA_GUEST_PORT" <<'PY' || die 'invalid deferred Orca route ownership'
import hashlib, ipaddress, json, sys
def unique(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError("duplicate key")
        result[key] = value
    return result
try:
    marker, payload, guest_port = sys.argv[1:]
    saved = json.loads(payload, object_pairs_hook=unique)
    assert set(saved) == {"version", "ownership", "device"}
    assert type(saved["version"]) is int and saved["version"] == 1
    device = saved["device"]
    assert set(device) == {"bind", "connect", "listen", "type"}
    assert device["bind"] == "host" and device["type"] == "proxy"
    assert device["connect"] == "tcp:127.0.0.1:" + guest_port
    protocol, host, port = device["listen"].split(":")
    address = ipaddress.IPv4Address(host)
    assert protocol == "tcp" and not address.is_loopback and not address.is_unspecified
    assert str(int(port)) == port and 1 <= int(port) <= 65535
    fingerprint = hashlib.sha256(("v1\n" + "".join(key + "=" + device[key] + "\n"
                               for key in sorted(device))).encode()).hexdigest()
    assert marker == saved["ownership"] == "v1:" + fingerprint
except (AssertionError, KeyError, TypeError, ValueError):
    sys.exit(1)
PY
    # Any live owned route has the same receipt fingerprint, proving it agrees
    # with the saved recipe rather than relying on the device name.
    state="deferred:$state"
  elif [ -n "$marker" ]; then
    [[ "$marker" =~ ^v1:[0-9a-f]{64}$ ]] || die 'invalid Orca route ownership receipt'
    state="receipt:$state"
  fi
  if [ "$state" = absent ]; then printf 'absent'; else
    printf '%s:%s' "$state" "$(printf '%s\n%s\n' "$marker" "$saved" | sha256sum | awk '{print $1}')"
  fi
}

ensure_route() {
  local marker device
  orca_route_state >/dev/null || return 1
  if route_matches; then
    set_route_receipt || return 1
    ok "owner route already exact: $ORCA_OWNER_IP:$ORCA_HOST_PORT"
    return 0
  fi
  device="$(orca_device)" || return 1
  if [ "$device" != null ]; then
    marker="$(incus config get "$YARD_INSTANCE_NAME" user.subyard.resource.orca-server "${PROJ[@]}")" || return 1
    orca_route_is_ours "$device" "$marker" || die "$(foreign_route_text)"
  fi
  remove_route || return 1
  incus config device add "$YARD_INSTANCE_NAME" "$ORCA_DEVICE" proxy "${PROJ[@]}" \
    "listen=tcp:$ORCA_OWNER_IP:$ORCA_HOST_PORT" \
    "connect=tcp:127.0.0.1:$ORCA_GUEST_PORT" bind=host >/dev/null || return 1
  set_route_receipt
}

run_project_sync() {
  local expected=""
  if [ -n "${SUBYARD_RESOURCE_STEPS:-}" ]; then
    if [ "$(jq -r '.[]|select(.id == "registration")|.decision' <<<"$SUBYARD_RESOURCE_STEPS")" = skip ]; then
      if [ "$(jq -r '.[]|select(.id == "codex-defaults")|.decision' <<<"$SUBYARD_RESOURCE_STEPS")" != skip ];then
        yexec runuser -u "${DEV_USER:-dev}" -- /usr/bin/python3 -B "$ORCA_REGISTRATION/settings.py"
      fi
      return
    fi
    expected="$(jq -r '.[]|select(.id == "registration")|.observed|select(startswith("catalog:"))|sub("^catalog:";"")|split(":scope:")[0]' <<<"$SUBYARD_RESOURCE_STEPS")"
    [ -n "$expected" ] || expected=conditional
  fi
  if [ -z "$expected" ];then yexec runuser -u "${DEV_USER:-dev}" -- "$ORCA_SYNC";return;fi
  yexec runuser -u "${DEV_USER:-dev}" -- env "SUBYARD_ORCA_REGISTRATION_SCOPE=$expected" "$ORCA_SYNC"
}

# Print "launch=<ready|unready|unavailable> reset=<state>"; the reset state is separate from
# launch-default readiness, and only restart-pending makes the check exit 3.
orca_settings_state() {
  local output
  output="$(yexec runuser -u "${DEV_USER:-dev}" -- /usr/bin/python3 -B \
    "$ORCA_REGISTRATION/settings.py" --check 2>/dev/null)" || true
  [[ "$output" =~ ^launch=(ready|unready|unavailable)\ reset=(complete|incomplete|restart-pending|unreadable|unknown)$ ]] \
    || output='launch=unavailable reset=unknown'
  printf '%s\n' "$output"
}

launch_defaults_ready() {
  local state
  state="$(orca_settings_state)"
  [ "${state%% *}" = launch=ready ]
}

# Saved Claude chats were reset in the running Orca, so a process may still hold Full access.
claude_chat_restart_pending() {
  local state
  state="$(orca_settings_state)"
  [ "${state#* }" = reset=restart-pending ]
}

# Run one saved Claude chat reset pass without touching launch defaults. A helper installed
# before this reset existed has no such pass; init or up stages the current helper.
run_claude_chat_reset() {
  if ! registration_contract_ready; then
    warn "saved Claude chats were not reset: the Orca project helper is stale; run '$(yard_cmd_hint) init' or '$(yard_cmd_hint) orca up'"
    return 0
  fi
  yexec runuser -u "${DEV_USER:-dev}" -- /usr/bin/python3 -B "$ORCA_REGISTRATION/settings.py" --reset-chats
}

chat_reset_complete() {
  local state
  state="$(orca_settings_state)"
  [ "${state#* }" = reset=complete ]
}

CHAT_RESET_UP_DESIRED='no-saved-claude-chat-awaits-orca-restart'
CHAT_RESET_SYNC_DESIRED='saved-claude-chat-reset-retried-or-awaits-orca-restart'
CHAT_RESET_CONSEQUENCE='reset saved Claude chats from Full access to the default permission mode once, before and after restarting Orca once; the restart ends agents and terminals in the service, and a reset chat that keeps running leaves Full access with its next message; when Orca lets only a person change the mode, switch each such chat to Ask in an Orca client'
CHAT_RESET_SYNC_CONSEQUENCE='retry resetting saved Claude chats from Full access to the default permission mode once; a needed Orca restart is left to orca restart or orca up; when Orca lets only a person change the mode, switch each such chat to Ask in an Orca client'

# Add the chat-permissions step. Up and restart converge "no reset awaits a restart"; sync only
# retries the pass. After apply, an incomplete reset (for example an incomplete Session History
# scan) satisfies either claim: it is reported as a warning, not as unconverged drift.
chat_reset_step_add() {
  local desired="$1" consequence="$2" available="$3" observed=unknown decision=conditional state
  if [ "$available" = true ]; then
    state="$(orca_settings_state)"
    case "${state#* reset=}" in
      complete) observed="$desired"; decision=skip ;;
      restart-pending) observed='saved-claude-chats-await-orca-restart'; decision=apply ;;
      incomplete|unreadable) observed='saved-claude-chat-reset-incomplete'; decision=apply ;;
    esac
    if [ "${SUBYARD_RESOURCE_MODE:-}" = verify ] && [ "$decision" = apply ] &&
      { [ "$observed" = saved-claude-chat-reset-incomplete ] || [ "$desired" = "$CHAT_RESET_SYNC_DESIRED" ]; }; then
      observed="$desired"; decision=skip
    fi
  fi
  orca_step_add chat-permissions settings/claude-chat-permissions "$observed" "$desired" "$decision" \
    'native saved Claude chat reset state reports the desired fact' "$consequence"
}

# Whether the approved plan, or a direct call without one, asks for a chat reset pass. Every
# chat-permissions step of up and restart includes the one Orca restart in its consequence.
chat_reset_requested() {
  if [ -n "${SUBYARD_RESOURCE_STEPS:-}" ]; then
    [ "$(jq -r '[.[]|select(.id == "chat-permissions")|.decision][0] // "skip"' <<<"$SUBYARD_RESOURCE_STEPS")" != skip ]
  else
    case "$(orca_settings_state)" in *' reset=complete'|*' reset=unknown') return 1 ;; esac
  fi
}

linger_ready() {
  [ "$(yexec loginctl show-user "${DEV_USER:-dev}" --property=Linger --value 2>/dev/null)" = yes ]
}

ensure_linger() {
  yard_local_begin
  if ! linger_ready; then
    yexec loginctl enable-linger "${DEV_USER:-dev}" \
      || die "Orca could not enable lingering for ${DEV_USER:-dev}"
  fi
  linger_ready || die "Orca lingering is disabled for ${DEV_USER:-dev} after reconciliation"
  yard_local_end
}

# Set ORCA_MAIN_UNIT_STATE to current, drift or unrenderable for the installed main unit.
# The endpoint stays the one installed by 'up': a changed endpoint setting applies through 'up'.
inspect_main_unit() {
  local installed exec_line endpoint guest_uid
  ORCA_MAIN_UNIT_STATE=current ORCA_INSTALLED_ADVERTISE_HOST="" ORCA_INSTALLED_HOST_PORT=""
  yexec test -f "/etc/systemd/system/$ORCA_UNIT" || return 0
  installed="$(yexec cat "/etc/systemd/system/$ORCA_UNIT")" || return 1
  exec_line="$(grep -m1 '^ExecStart=' <<<"$installed" || true)"
  endpoint="${exec_line##* --pairing-address }"
  endpoint="${endpoint%% *}"
  ORCA_MAIN_UNIT_STATE=unrenderable
  guest_uid="$(yexec id -u "${DEV_USER:-dev}" 2>/dev/null)" || return 0
  [[ "$guest_uid" =~ ^[0-9]+$ ]] || return 0
  [[ "$endpoint" =~ ^([A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?):([0-9]{1,5})$ ]] || return 0
  ORCA_INSTALLED_ADVERTISE_HOST="${BASH_REMATCH[1]}" ORCA_INSTALLED_HOST_PORT="${BASH_REMATCH[3]}"
  ORCA_MAIN_UNIT_STATE=current
  if [ "$(ORCA_ADVERTISE_HOST="$ORCA_INSTALLED_ADVERTISE_HOST" ORCA_HOST_PORT="$ORCA_INSTALLED_HOST_PORT" render_runtime_service "$guest_uid")" != "$installed" ] ||
    [ "$(yexec systemctl show "$ORCA_UNIT" --property=NeedDaemonReload --value)" = yes ]; then
    ORCA_MAIN_UNIT_STATE=drift
  fi
}

main_unit_state() {
  inspect_main_unit || return 1
  printf '%s' "$ORCA_MAIN_UNIT_STATE"
}

ORCA_MAIN_UNIT_CONSEQUENCE="Orca service restarts to apply its updated unit; Orca clients reconnect; agents or terminals running inside the service end"

# The registration digest stays the shared desired contract. Main-unit drift only makes the
# actual state differ, so activation applies it and discloses the restart.
observe_runtime_contract() {
  local observation unit actual registration_stale=false
  # Command substitution does not inherit errexit; keep observer refusals fatal.
  observation="$(observe_registration_contract)" || return 1
  [ "$(jq -r .state <<<"$observation")" != stale ] || registration_stale=true
  # An absent contract has no unit; its observation stays the single read-only observer call.
  if [ "$(jq -r .state <<<"$observation")" = absent ]; then
    printf '%s\n' "$observation"
    return 0
  fi
  unit="$(main_unit_state)" || die "Orca service unit unavailable"
  if [ "$unit" != drift ]; then
    if [ "$registration_stale" = true ] && [ "${SUBYARD_PROFILE_DIAGNOSTICS:-0}" = 1 ]; then
      jq -c '.diagnostics = [{parameter:"orca.registration",installed:"unknown",desired:"current"}]' <<<"$observation"
    else
      printf '%s\n' "$observation"
    fi
    return 0
  fi
  actual="$(printf '%s main-unit-drift\n' "$(jq -r .actual <<<"$observation")" | sha256sum | awk '{print $1}')"
  jq -c --arg actual "$actual" --arg consequence "$ORCA_MAIN_UNIT_CONSEQUENCE" --argjson registration_stale "$registration_stale" --arg diagnostics "${SUBYARD_PROFILE_DIAGNOSTICS:-0}" \
    '.state = "stale" | .actual = $actual | .consequence = $consequence | if $diagnostics == "1" then .diagnostics = ([{parameter:"orca.main-unit",installed:"changed",desired:"current"}] + (if $registration_stale then [{parameter:"orca.registration",installed:"unknown",desired:"current"}] else [] end)) else . end' <<<"$observation"
}

# The observation bound to the native project catalog of a running Orca. A
# running Orca whose catalog fingerprint is unavailable is an explicit stale
# installation, never current with a conditional binding: its apply then ends
# in the typed yard-local failure instead of blocking the release.
observe_bound_runtime_contract() {
  local observation hook_binding="" report class step power
  observation="$(observe_runtime_contract)" || return 1
  power="$(power_state "$INCUS_PROJECT" "$YARD_INSTANCE_NAME")" || die 'the yard state could not be read from Incus'
  if [ "$power" = RUNNING ] &&
    yexec systemctl is-active --quiet "$ORCA_UNIT"; then
    # The read runs bracketed so a guest that ran and failed is distinguishable
    # from Incus not reaching the yard, which is never a yard-local state.
    class="$(mktemp)" || die 'Orca native catalog read cannot create a temporary file'
    report="$(ORCA_RUNTIME_EFFECT=native-catalog ORCA_GUEST_STEP_STATUS="$class" project_registration_report source)" || report=""
    step="$(cat -- "$class" 2>/dev/null || true)"
    rm -f -- "$class"
    [ "$step" != transport ] || die 'Orca native hook catalog cannot be read: Incus did not reach the yard'
    hook_binding="$(jq -r '.catalogDigest // empty' <<<"$report" 2>/dev/null)" || hook_binding=""
    if ! [[ "$hook_binding" =~ ^[0-9a-f]{64}$ ]]; then
      [[ "$(jq -r .desired <<<"$observation")" =~ ^[0-9a-f]{64}$ ]] || die 'Orca native hook catalog fingerprint unavailable'
      warn 'Orca native hook catalog fingerprint unavailable; the Orca runtime is stale' >&2
      observation="$(jq -c --arg actual "$(printf '%s native-catalog-unavailable\n' "$(jq -r .actual <<<"$observation")" | sha256sum | awk '{print $1}')" \
        '.state = "stale" | .actual = $actual' <<<"$observation")"
      hook_binding=""
    fi
  fi
  jq -c --arg binding "$hook_binding" '. + {hook_binding:$binding}' <<<"$observation"
}

# An apply never writes through a symbolic link at a fixed Orca path; finding
# one is a refusal of a guest-side check, which affects only this yard.
refuse_unsafe_contract_links() {
  local -a names=()
  mapfile -t names < <(registration_names)
  yard_local_begin
  yexec bash -se -- orca-link-check "$ORCA_REGISTRATION" "${ORCA_FIXED_PATHS[@]}" "${names[@]}" <<'YARD' \
    || die "Orca runtime contract contains an unsafe symbolic link; remove it, or run 'orca remove', then retry yard init"
set -euo pipefail
shift
directory="$1"; shift
for path in "$@"; do
  case "$path" in /*) ;; *) path="$directory/$path" ;; esac
  if [ -L "$path" ]; then printf 'Orca runtime contract contains an unsafe symbolic link at %s\n' "$path" >&2; exit 1; fi
done
YARD
  yard_local_end
}

apply_main_unit() {
  yard_local_begin
  inspect_main_unit || die "Orca service unit unavailable"
  yard_local_end
  [ "$ORCA_MAIN_UNIT_STATE" = drift ] || return 0
  ORCA_ADVERTISE_HOST="$ORCA_INSTALLED_ADVERTISE_HOST" ORCA_HOST_PORT="$ORCA_INSTALLED_HOST_PORT"
  stage_runtime_contract
  yard_local_begin
  if yexec systemctl is-active --quiet "$ORCA_UNIT"; then
    yexec systemctl restart "$ORCA_UNIT"
    wait_service_endpoint_ready || die "Orca did not become ready after applying its updated unit"
  fi
  yard_local_end
}

runtime_contract_ready() {
  linger_ready || return 1
  local contract_version
  local -a helpers=()
  mapfile -t helpers < <(registration_files)
  contract_version="$(registration_contract_version)" || return 1
  if ! yexec bash -se -- "$ORCA_CONTRACT_DIGEST" "$contract_version" \
    "$ORCA_INGRESS" "$ORCA_CAPTURE" "$ORCA_SYNC" "$ORCA_CODEX_PROFILE" "$ORCA_CODEX_BIN" "$ORCA_CLAUDE_BIN" "/etc/systemd/system/$ORCA_UNIT" "${helpers[@]}" <<'YARD'
set -euo pipefail
marker="$1"; version="$2"; shift 2
[ -r "$marker" ]
expected="$(cat "$marker")"
digest="$(sha256sum "$@" | sha256sum | awk '{print $1}')"
[ "$expected" = "$version:$digest" ]
YARD
  then
    return 1
  fi
  yexec grep -Fqx \
    "ExecStart=$ORCA_CAPTURE $ORCA_READY $ORCA_EXEC serve --port $ORCA_GUEST_PORT --pairing-address $ORCA_ADVERTISE_HOST:$ORCA_HOST_PORT --json" \
    "/etc/systemd/system/$ORCA_UNIT" >/dev/null 2>&1
}

service_enabled() {
  yexec systemctl is-enabled --quiet "$ORCA_UNIT" >/dev/null 2>&1
}

# Run captured sources in memory when installed helpers still need repair.
render_registration_observer() {
  local name source
  printf '%s\n' 'import sys,types'
  for name in discovery state transport reconcile main; do
    printf 'module=types.ModuleType("%s");sys.modules["%s"]=module\nexec(compile(' "$name" "$name"
    source="$(registration_source "$name")" || return 1
    jq -Rs . "$source" || return 1
    printf ',"%s.py","exec"),module.__dict__)\n' "$name"
  done
  if [ -n "${ORCA_METADATA_PROJECTION:-}" ]; then
    printf 'sys.modules["discovery"].metadata_projection=__import__("json").loads('
    printf '%s' "$ORCA_METADATA_PROJECTION" | jq -Rs . || return 1
    printf ')\n'
  fi
  printf '%s\n' 'sys.argv=["main.py","status","--host-name",sys.argv[1]]' \
    'raise SystemExit(sys.modules["main"].main())'
}

# Read-only discovery, kind and group checks use the same component as the project hook.
project_registration_report() {
  local report host_name
  host_name="$(registration_host_name)" || return 1
  if [ "${1:-}" = source ]; then
    report="$(render_registration_observer | yexec runuser -u "${DEV_USER:-dev}" -- \
      /usr/bin/python3 -I -B - "$host_name")" || true
  else
    report="$(yexec runuser -u "${DEV_USER:-dev}" -- /usr/bin/python3 -B \
      "$ORCA_REGISTRATION/main.py" status --host-name "$host_name")" || true
  fi
  jq -e '(.ready | type == "boolean") and
    (.registered | type == "number") and (.total | type == "number") and
    .registered >= 0 and .registered <= .total and
    (.errors | type == "array") and (.warnings | type == "array")' \
    <<<"$report" >/dev/null || return 1
  printf '%s\n' "$report"
}

projects_synced() {
  local report
  report="$(project_registration_report)" || return 1
  jq -e '.ready == true' <<<"$report" >/dev/null
}

# Up and pair converge when only protected cleanup records of removed projects remain.
projects_settled() {
  local report
  report="$(project_registration_report)" || return 1
  jq -e '.settled == true' <<<"$report" >/dev/null
}

# A source digest makes a new profile helper invalidate an otherwise intact installed contract.

registration_files() {
  local name
  local -a names=()
  mapfile -t names < <(registration_names)
  registration_sources_complete || return 1
  for name in "${names[@]}"; do
    printf '%s/%s\n' "$ORCA_REGISTRATION" "$name"
  done
}

orca_profile_selected() {
  local profile
  local -a profiles=()
  if [ -n "${ENVIRONMENT_PROFILES:-}" ]; then
    read -r -a profiles <<<"$ENVIRONMENT_PROFILES"
  fi
  for profile in "${profiles[@]}"; do
    [ "$profile" = orca ] && return 0
  done
  return 1
}

project_dispatcher_ready() {
  local expected
  expected="$(sha256sum "$SUBYARD_ROOT/config/projects-changed.sh" | cut -d ' ' -f 1)" || return 1
  yexec test -x /usr/local/libexec/subyard/projects-changed >/dev/null 2>&1 || return 1
  yexec bash -se -- "$expected" <<'YARD'
set -euo pipefail
[ "$(sha256sum /usr/local/libexec/subyard/projects-changed | cut -d ' ' -f 1)" = "$1" ]
[ -r /etc/subyard/agent-project-hooks ]
[ -d /usr/local/libexec/subyard/projects-changed.d ]
YARD
}

automatic_project_hook_ready() {
  project_dispatcher_ready &&
    yexec test -x "$ORCA_SYNC" >/dev/null 2>&1 && registration_contract_ready
}

registration_contract_ready() {
  [ "$(observe_registration_contract | jq -r .state)" = current ]
}

service_contract_endpoint_ready() {
  yexec grep -Fqx \
    "ExecStart=$ORCA_CAPTURE $ORCA_READY $ORCA_EXEC serve --port $ORCA_GUEST_PORT --pairing-address $ORCA_ADVERTISE_HOST:$ORCA_HOST_PORT --json" \
    "/etc/systemd/system/$ORCA_UNIT" >/dev/null 2>&1
}

up_converged() {
  release_ready && dependencies_ready && runtime_contract_ready && service_enabled &&
    service_ready && ingress_active && owned_route_matches && owner_endpoint_ready &&\
    automatic_project_hook_ready && discovery_scheduled && launch_defaults_ready && chat_reset_complete &&
    projects_settled
}

discovery_scheduled() {
  yexec systemctl is-enabled --quiet "$ORCA_DISCOVERY_TIMER" &&
    yexec systemctl is-active --quiet "$ORCA_DISCOVERY_TIMER"
}

# Undo a failed publication. Every step runs, then the closing message names what is left.
# The route code ends its shell on a failed read, so it runs in a subshell.
rollback_up() { # <message>
  local left=''
  (remove_route) || left="; the owner route may still be published, run '$(yard_cmd_hint) orca down'"
  yexec systemctl disable --now "$ORCA_UNIT" >/dev/null 2>&1 || left+='; the service could not be stopped'
  die "$1${left:-; route and service were rolled back}"
}

cmd_up() {
  require_runtime_settings
  resolve_owner_address
  select_release
  refuse_foreign_route
  refuse_port_collision
  project_dispatcher_ready || die "automatic project dispatcher missing or stale; run '$(yard_cmd_hint) init'"
  if up_converged; then
    ok "Orca runtime, route and project registrations are already converged"
    return 0
  fi
  ensure_dependencies
  install_release
  stage_runtime_contract
  yexec systemctl enable "$ORCA_UNIT" >/dev/null
  if yexec systemctl is-active --quiet "$ORCA_UNIT"; then
    [ "$ORCA_RUNTIME_CHANGED" -eq 0 ] || yexec systemctl restart "$ORCA_UNIT"
  else
    yexec systemctl start "$ORCA_UNIT"
  fi
  if ! wait_service_ready; then
    yexec journalctl -u "$ORCA_UNIT" --no-pager -n 80 >&2 || true
    rollback_up "Orca service did not become ready"
  fi
  if ! (ensure_route) || ! wait_owner_endpoint; then
    rollback_up "Orca owner endpoint failed readiness"
  fi
  run_project_sync
  local chat_restart=false
  if chat_reset_requested; then chat_restart=true; run_claude_chat_reset; fi
  if claude_chat_restart_pending; then
    if [ "$chat_restart" = true ] || [ -z "${SUBYARD_RESOURCE_STEPS:-}" ]; then
      # Restart once. An Orca whose agents are children of the service ends them; one whose
      # chats outlive the restart replaces a reset chat's agent with its next message. The pass
      # in the new runtime completes the reset or warns, and never triggers another restart.
      yexec systemctl restart "$ORCA_UNIT"
      wait_service_ready || die "Orca did not become ready after restarting for saved Claude chats"
      ok "Orca restarted; reset Claude chats leave Full access with their next message"
      run_claude_chat_reset
    else
      # The approved plan has no chat restart: leave it pending; verify reports the new work.
      warn "saved Claude chats await an Orca restart; run '$(yard_cmd_hint) orca restart'"
    fi
  fi
  yexec systemctl start "$ORCA_DISCOVERY_TIMER"
  launch_defaults_ready || die "Orca agent launch defaults did not converge"
  automatic_project_hook_ready && projects_settled || die "Orca project registration did not converge"
  ok "Orca ready through $ORCA_TRANSPORT at $ORCA_ADVERTISE_HOST:$ORCA_HOST_PORT"
}

require_pair_ready() {
  yexec systemctl is-active --quiet "$ORCA_UNIT" \
    || die "Orca is not running; run '$(yard_cmd_hint) orca up' first"
  require_runtime_settings
  resolve_owner_address
  registration_contract_ready && service_contract_endpoint_ready && route_matches && owner_endpoint_ready \
    || die "Orca endpoint settings are not applied; run '$(yard_cmd_hint) orca up' first"
  service_ready || die "Orca is not ready; run '$(yard_cmd_hint) orca up' first"
}

# The link goes to the engine's descriptor when it returns the link to another
# program, and is otherwise the last line of standard output.
cmd_pair() {
  local scope=runtime link
  require_pair_ready
  if [ "${1:-}" = --mobile ]; then
    scope=mobile
    # Record cleanup before the guest call: it may publish the request even if
    # transport fails. Atomic publication tags ownership without clobbering an
    # existing request, so cancellation only removes this operation's request.
    ORCA_PAIR_PENDING=1
    yexec runuser -u "${DEV_USER:-dev}" -- bash -c '
      set -euo pipefail
      umask 077
      temporary="$(mktemp "$1.XXXXXX")"
      trap '\''rm -f -- "$temporary"'\'' EXIT
      trap '\''exit 130'\'' INT
      trap '\''exit 143'\'' TERM
      printf "%s\n" "$2" > "$temporary"
      ln -T -- "$temporary" "$1"
    ' _ "$ORCA_MOBILE_REQUEST" "$SUBYARD_OPERATION_ID" \
      || die "Orca mobile pairing request could not be installed"
  fi
  yexec systemctl restart "$ORCA_UNIT"
  yexec systemctl start "$ORCA_DISCOVERY_TIMER"
  wait_service_ready || die "Orca did not become ready after restart"
  if [ "$ORCA_PAIR_PENDING" -eq 1 ]; then
    clear_mobile_request || die "Orca mobile pairing request could not be cleared"
  fi
  wait_owner_endpoint || die "Orca owner endpoint is not reachable after restart"
  run_project_sync
  projects_settled || die "Orca project registrations did not converge"
  link="$(yexec jq -er -s --arg scope "$scope" '
    .[-1] | select(.type == "orca_server_ready" and .schemaVersion == 1) |
    .pairing | select(.available == true and .scope == $scope) |
    .url | select(type == "string" and startswith("orca://pair?code="))
  ' "$ORCA_READY")" || die "Orca did not publish a $scope pairing link"
  if [ -n "${SUBYARD_RESOURCE_OUTPUT_FD:-}" ]; then
    printf '%s\n' "$link" >&"$SUBYARD_RESOURCE_OUTPUT_FD"
  else
    printf '%s\n' "$link"
  fi
}

cmd_sync() {
  yexec systemctl is-active --quiet "$ORCA_UNIT" \
    || die "Orca is not running; run '$(yard_cmd_hint) orca up' first"
  registration_contract_ready \
    || die "Orca project helper is stale or incomplete; run '$(yard_cmd_hint) init' first"
  run_project_sync
  ! chat_reset_requested || run_claude_chat_reset
  if ! projects_synced; then
    ! projects_settled || die "Orca project cleanup is retained; run '$(yard_cmd_hint) orca status'"
    die "Orca project registration did not converge"
  fi
  ok "Subyard roots and nested Git checkouts are registered in their Orca project groups"
  if claude_chat_restart_pending; then
    warn "saved Claude chats may still run Git without approval until Orca restarts; run '$(yard_cmd_hint) orca restart' or '$(yard_cmd_hint) orca up'"
  fi
}

cmd_restart() {
  yexec systemctl is-active --quiet "$ORCA_UNIT" \
    || die "Orca is not running; run '$(yard_cmd_hint) orca up' first"
  local reset_chats=false
  # Reset before the restart too, so chats still needing a reset need no second restart.
  if chat_reset_requested; then reset_chats=true; run_claude_chat_reset; fi
  if [ -z "${SUBYARD_RESOURCE_STEPS:-}" ] || [ "$(jq -r '.[]|select(.id == "service")|.decision' <<<"$SUBYARD_RESOURCE_STEPS")" != skip ]; then
    yexec systemctl restart "$ORCA_UNIT"
  fi
  yexec systemctl start "$ORCA_DISCOVERY_TIMER"
  wait_service_endpoint_ready || die "Orca did not become ready after restart"
  ok "Orca service restarted"
  if ! registration_contract_ready; then
    warn "saved Claude chats were not checked: the Orca project helper is stale; run '$(yard_cmd_hint) init' or '$(yard_cmd_hint) orca up'"
  elif [ "$reset_chats" = true ]; then
    run_claude_chat_reset
  fi
}

# Print service or absent, and fail when the service cannot be read. A daemon or local
# terminal in the service survives logout, but any service restart ends it and its agents.
service_hosts_agents() {
  yexec bash -se -- "$ORCA_UNIT" <<'YARD'
set -euo pipefail
cgroup="$(systemctl show "$1" --property=ControlGroup --value)"
if [ -z "$cgroup" ]; then
  printf absent
  exit 0
fi
# A failed read must not look like an empty cgroup.
pids="$(find "/sys/fs/cgroup$cgroup" -name cgroup.procs -exec cat {} +)"
while IFS= read -r pid; do
  # A process can exit during this scan.
  cmdline="$(tr '\0' ' ' 2>/dev/null <"/proc/$pid/cmdline")" || continue
  stat="$(cat 2>/dev/null "/proc/$pid/stat")" || continue
  # The fifth field after the command is the controlling terminal of a local PTY.
  read -r _ _ _ _ tty _ <<<"${stat##*) }"
  if [[ "$cmdline" == *daemon-entry* ]] || [ "$tty" != 0 ]; then
    printf service
    exit 0
  fi
done <<<"$pids"
printf absent
YARD
}

# Print scope or none, and fail when the user manager cannot be read.
daemon_scope_placement() {
  local state scopes
  state="$(yexec systemctl show "user@$(yexec id -u "${DEV_USER:-dev}").service" --property=ActiveState --value)" || return 1
  [ "$state" = active ] || return 1
  scopes="$(daemon_scopes)" || return 1
  if [ -n "$scopes" ]; then printf scope; else printf none; fi
}

# Report every independent gap in what keeps agents alive; only 'up' repairs them.
report_agent_survival() {
  local hosted placement protected=1
  yexec test -e "/etc/systemd/system/$ORCA_UNIT" || return 0
  if ! linger_ready; then
    protected=0
    warn "lingering disabled: agents in the user manager stop after the last logout; run '$(yard_cmd_hint) orca up'"
  fi
  if ! yexec grep -Eq '^After=.* user@[0-9]+\.service( |$)' "/etc/systemd/system/$ORCA_UNIT"; then
    protected=0
    warn "service ordering pending: a new daemon can start inside the service; run '$(yard_cmd_hint) orca up'"
  fi
  hosted="$(service_hosts_agents)" || hosted=unavailable
  case "$hosted" in
    service)
      protected=0
      warn "agents run inside the service: they survive logout, but the next restart ends them"
      ;;
    absent) ;;
    *)
      protected=0
      warn "service processes unreadable: agent survival unknown"
      ;;
  esac
  if ! placement="$(daemon_scope_placement)"; then
    protected=0
    warn "user manager unavailable: agent survival unknown"
  fi
  [ "$protected" -eq 1 ] || return 0
  if [ "$placement" = scope ]; then
    ok "agents survive logout and restart"
  else
    ok "agents will survive logout and restart"
  fi
}

# Evaluate each operator-actionable check of status once; status and readiness
# render the same observations. A check whose read fails is unknown, not drift.
orca_observe() {
  ORCA_OBS_RELEASE=0 ORCA_OBS_DISCOVERY=0 ORCA_OBS_SERVICE=0 ORCA_OBS_INGRESS=0 ORCA_OBS_ROUTE=0
  ORCA_OBS_HOOK=dispatcher ORCA_OBS_SETTINGS='' ORCA_OBS_REPORT='' ORCA_OBS_REGISTRATION=unavailable
  if release_ready; then ORCA_OBS_RELEASE=1; fi
  if discovery_scheduled; then ORCA_OBS_DISCOVERY=1; fi
  if service_endpoint_ready; then ORCA_OBS_SERVICE=1; fi
  if ingress_active; then ORCA_OBS_INGRESS=1; fi
  if ORCA_OBS_DEVICE="$(orca_device 2>/dev/null)"; then
    if [ "$ORCA_OBS_DEVICE" != null ]; then ORCA_OBS_ROUTE=1; fi
  else
    ORCA_OBS_ROUTE=unknown
  fi
  if automatic_project_hook_ready; then
    ORCA_OBS_HOOK=ready
  elif project_dispatcher_ready; then
    ORCA_OBS_HOOK=hook
  fi
  [ "$ORCA_OBS_SERVICE" -eq 1 ] || return 0
  ORCA_OBS_SETTINGS="$(orca_settings_state)"
  if ORCA_OBS_REPORT="$(project_registration_report)"; then
    ORCA_OBS_REGISTRATION="$(jq -r 'if .ready then "ready"
      elif .settled == true then "settled"
      elif .registered == .total and (.errors | length) == 0 and (.cleanup | length) > 0 then "cleanup"
      else "incomplete" end' <<<"$ORCA_OBS_REPORT")"
  fi
}

# Print one "<id> TAB <reason> TAB <repair>" line per observed finding.
orca_findings() {
  local finding=$'%s\t%s\t%s\n'
  # shellcheck disable=SC2059 # The format is the fixed finding record.
  {
    [ "$ORCA_OBS_RELEASE" -eq 1 ] || printf "$finding" release 'Pinned Orca release is missing or corrupt' 'orca up'
    [ "$ORCA_OBS_DISCOVERY" -eq 1 ] || printf "$finding" discovery-timer 'Repository discovery timer is inactive' 'orca up'
    [ "$ORCA_OBS_SERVICE" -eq 1 ] || printf "$finding" service 'Orca service is inactive or not ready' 'orca up'
    [ "$ORCA_OBS_INGRESS" -eq 1 ] || printf "$finding" ingress-guard 'L1 ingress guard is inactive' 'orca up'
    [ "$ORCA_OBS_ROUTE" != 0 ] || printf "$finding" owner-route 'Owner route is absent' 'orca up'
    case "$ORCA_OBS_HOOK" in
      hook) printf "$finding" project-hook 'Orca project hook is missing or stale' 'orca up' ;;
      dispatcher) printf "$finding" project-dispatcher 'Automatic project dispatcher is missing or stale' init ;;
    esac
    case "$ORCA_OBS_SETTINGS" in
      launch=unready\ *) printf "$finding" launch-settings 'Codex or Claude command or agent launch defaults differ from the yard launchers' 'orca up' ;;
    esac
    case "$ORCA_OBS_SETTINGS" in
      *\ reset=restart-pending) printf "$finding" chat-reset 'Saved Claude chats may run Git without approval until Orca restarts' 'orca restart' ;;
      *\ reset=incomplete|*\ reset=unreadable) printf "$finding" chat-reset 'Saved Claude chat reset from Full access is incomplete; first switch any chat that still has Full access to Ask in an Orca client' 'orca sync' ;;
    esac
    [ "$ORCA_OBS_REGISTRATION" != incomplete ] || printf "$finding" registration 'Checkout registration is incomplete' 'orca sync'
  }
}

# Silent readiness for yard status: JSON findings, nothing else. A service
# without its unit is not installed, and a disabled one has nothing to repair. A yard that is stopped, before or after the
# checks, or an unreadable unit state or route is no answer.
cmd_readiness() {
  local state findings
  [ "$(power_state "$INCUS_PROJECT" "$YARD_INSTANCE_NAME")" = RUNNING ] || exit 1
  state="$(yexec systemctl show -p UnitFileState --value "$ORCA_UNIT")" || exit 1
  case "$state" in
    enabled|enabled-runtime|linked|linked-runtime|alias) ;;
    '') printf '{"state":"absent"}\n'; return 0 ;;
    *) printf '{"state":"ready"}\n'; return 0 ;;
  esac
  orca_observe
  [ "$ORCA_OBS_ROUTE" != unknown ] || exit 1
  findings="$(orca_findings)"
  [ "$(power_state "$INCUS_PROJECT" "$YARD_INSTANCE_NAME")" = RUNNING ] || exit 1
  printf '%s' "$findings" | jq -cRn '[inputs | split("\t") | {id: .[0], reason: .[1], repair: .[2]}] |
    if length == 0 then {state: "ready"} else {state: "drift", findings: .} end'
}

report_newer_server() {
  # Readiness names the orcad build (0.1.0+hash). Only the matching activation
  # record identifies its Orca release. A newer package can leave an old record.
  local running activation="$ORCA_STATE/config/orca/.orca-remote/orcad-active.json"
  running="$(yexec jq -er -s --arg pin "$ORCA_VERSION" --slurpfile slot "$activation" '
    def parts: split(".") | map(tonumber);
    .[-1] | select(.type == "orca_server_ready" and .schemaVersion == 1) |
    select($slot[0].schemaVersion == 1 and $slot[0].active != null and .health.buildVersion == $slot[0].active) |
    $slot[0].activeAppVersion | select(type == "string" and test("^[0-9]+[.][0-9]+[.][0-9]+$")) |
    select(parts > ($pin | parts))
  ' "$ORCA_READY" 2>/dev/null)" || return 0
  warn "Orca server $running is newer than the pinned package $ORCA_VERSION. Once Subyard pins a version newer than $running, '$(yard_cmd_hint) orca up' switches back to the packaged server."
}

cmd_status() {
  local report registered total diagnostic settings_state service_is_ready=0 warn_fd=1
  select_release
  printf 'Orca %s in yard %s\n' "$ORCA_VERSION" "${YARD_NAME:-default}"
  if orca_profile_selected; then
    ok "Orca profile selected for yard init"
  else
    warn "Orca profile is not selected in ENVIRONMENT_PROFILES; yard init will omit it"
  fi
  orca_observe
  if [ "$ORCA_OBS_RELEASE" -eq 1 ]; then ok "pinned release verified"; else warn "pinned release missing or corrupt"; fi
  if [ "$ORCA_OBS_DISCOVERY" -eq 1 ]; then ok "periodic repository discovery scheduled"; else warn "repository discovery timer inactive; run 'yard orca up'"; fi
  if [ "$ORCA_OBS_SERVICE" -eq 1 ]; then
    service_is_ready=1
    ok "service ready"
    report_newer_server
  else
    warn "service inactive or not ready"
  fi
  if [ "$ORCA_OBS_INGRESS" -eq 1 ]; then ok "L1 ingress guard active"; else warn "L1 ingress guard inactive"; fi
  case "$ORCA_OBS_ROUTE" in
    1) ok "owner route: $(jq -r '"\(.listen // "") -> \(.connect // "")"' <<<"$ORCA_OBS_DEVICE")" ;;
    0) warn "owner route absent" ;;
    *) warn "owner route unreadable: whether it is published is unknown" ;;
  esac
  case "$(main_unit_state 2>/dev/null || printf unavailable)" in
    current) ;;
    drift) warn "service runs an outdated unit: its updated environment is not applied; run '$(yard_cmd_hint) migrate' or '$(yard_cmd_hint) orca up' (Orca restarts; agents or terminals inside the service end)" ;;
    unrenderable) warn "service unit has no readable endpoint; run '$(yard_cmd_hint) orca up'" ;;
    *) warn "service unit unreadable: whether its update is applied is unknown" ;;
  esac
  report_agent_survival
  case "$ORCA_OBS_HOOK" in
    ready) ok "automatic project hook ready" ;;
    hook) warn "Orca project hook missing or stale; run '$(yard_cmd_hint) orca up'" ;;
    *) warn "automatic project dispatcher missing or stale; run '$(yard_cmd_hint) init'" ;;
  esac
  if [ "$service_is_ready" -eq 1 ]; then
    settings_state="$ORCA_OBS_SETTINGS"
    if [ "${settings_state%% *}" = launch=ready ]; then
      ok "Codex and Claude stock YOLO launch defaults disabled; yard config supplies defaults; Codex and Claude run through the yard launchers"
    else
      warn "Orca agent launch defaults need repair; run '$(yard_cmd_hint) orca up'"
    fi
    case "${settings_state#* }" in
      reset=complete) ;;
      reset=restart-pending)
        warn "saved Claude chats may still run Git without approval until Orca restarts; run '$(yard_cmd_hint) orca restart'" ;;
      reset=unknown)
        warn "saved Claude chat reset state is unknown; they may still run Git without approval; run '$(yard_cmd_hint) init' or '$(yard_cmd_hint) orca up'" ;;
      *) warn "saved Claude chat reset from Full access is incomplete; they may still run Git without approval; if a chat still has Full access, switch it to Ask in an Orca client, then run '$(yard_cmd_hint) orca sync'" ;;
    esac
    if [ "$ORCA_OBS_REGISTRATION" != unavailable ]; then
      report="$ORCA_OBS_REPORT"
      registered="$(jq -r '.registered' <<<"$report")"
      total="$(jq -r '.total' <<<"$report")"
      case "$ORCA_OBS_REGISTRATION" in
        ready) ok "checkouts registered: $registered/$total (project groups and kinds verified)" ;;
        settled) info "checkouts registered: $registered/$total; protected project cleanup is retained" ;;
        cleanup) info "checkouts registered: $registered/$total; project cleanup pending; run '$(yard_cmd_hint) orca sync'" ;;
        *) warn "checkouts registered: $registered/$total; registration incomplete; run '$(yard_cmd_hint) orca sync'" ;;
      esac
      while IFS= read -r diagnostic; do
        warn "$diagnostic"
      done < <(jq -r '.errors[], .warnings[]' <<<"$report")
      # Protected records and pending work are expected; undetermined records and records that
      # need a manual close in Orca warn.
      while IFS=$'\t' read -r level diagnostic; do
        if [ "$level" = warn ]; then warn "$diagnostic"; else info "$diagnostic"; fi
      done < <(jq -r '.cleanup[]? | [(if .retention == "undetermined" or .attention == true then "warn" else "info" end),
        "Orca cleanup pending: " + .path + ": " + .reason + "; " + .nextAction] | @tsv' <<<"$report")
    else
      warn "project registration status unavailable; run '$(yard_cmd_hint) orca up'"
    fi
  else
    warn "project registration status unavailable while service is not ready"
  fi
}

cmd_logs() {
  case "$#" in
    0) yexec journalctl --no-pager -u "$ORCA_UNIT" -n 18000 ;;
    1)
      [ "$1" = --follow ] || svc_usage_error "'logs' accepts only '--follow'"
      yexec journalctl --no-pager -u "$ORCA_UNIT" -n 18000 --follow
      ;;
    *) svc_usage_error "'logs' accepts only '--follow'" ;;
  esac
}

# The daemon escapes the system service into this user's manager, and each PTY
# gets its own scope in a per-daemon slice, so stopping the daemon scope alone
# leaves agents running. Newer Orca also runs its terminal host in a separate
# scope with its own slice for terminals. Never stop unrelated user units, and distinguish an
# absent manager from a failed bus call.
daemon_scopes() {
  yexec bash -se -- "${DEV_USER:-dev}" "${1:-list}" <<'YARD'
set -euo pipefail
dev_user="$1"; action="$2"
uid="$(id -u "$dev_user")"
state="$(systemctl show "user@$uid.service" --property=ActiveState --value)"
case "$state" in
  inactive|failed) exit 0 ;;
  active|activating|reloading|deactivating) ;;
  *) printf 'Orca user manager state unavailable for %s\n' "$dev_user" >&2; exit 1 ;;
esac
user_systemctl() {
  runuser -u "$dev_user" -- env "XDG_RUNTIME_DIR=/run/user/$uid" \
    "DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/$uid/bus" systemctl --user "$@"
}
list_scopes() {
  user_systemctl list-units --all --plain --no-legend --type=scope,slice \
    --state=active,activating,reloading,deactivating \
    'orca-daemon-*.scope' 'orca_pty_orca_daemon_*.scope' 'orca_ptys_orca_daemon_*.slice' \
    'orca-terminal-host-*.scope' 'orca_ptys_orca_terminal_host_*.slice' | awk '{print $1}'
}
scopes="$(list_scopes)"
if [ "$action" = stop ]; then
  # A terminal can exit and be collected between the listing and its stop, which
  # fails the whole call with "not loaded". Only the readback decides the result.
  stop_output=
  for _ in 1 2 3; do
    [ -n "$scopes" ] || break
    mapfile -t units <<<"$scopes"
    stop_output="$(user_systemctl stop -- "${units[@]}" 2>&1)" || true
    scopes="$(list_scopes)"
  done
  [ -z "$scopes" ] || {
    printf 'Orca daemon scopes are still running for %s after stop: %s\n' "$dev_user" "$stop_output" >&2
    exit 1
  }
else
  printf '%s' "$scopes"
fi
YARD
}

cmd_down() {
  local active=0 guarded=0 route scopes result='stopped and unpublished'
  route="$(orca_route_state)" || die 'Orca route cancellation metadata is invalid'
  case "$route" in foreign:*) warn_foreign_route; route=absent result=stopped ;; esac
  # An unreadable user manager must not keep the route and service published.
  scopes="$(daemon_scopes)" || scopes=unknown
  yexec systemctl is-active --quiet "$ORCA_UNIT" && active=1
  ingress_active && guarded=1
  if [ "$active" -eq 0 ] && [ "$guarded" -eq 0 ] && [ "$route" = absent ] && [ -z "$scopes" ]; then
    stop_discovery
    ok "Orca already down"
    return 0
  fi
  stop_discovery
  remove_route
  yexec systemctl disable --now "$ORCA_UNIT" >/dev/null 2>&1 || true
  if yexec test -x "$ORCA_INGRESS"; then
    yexec "$ORCA_INGRESS" down
  fi
  # Last, so a failed stop cannot leave the ingress published. A repeated down retries it.
  daemon_scopes stop || die 'Orca daemon scopes could not be stopped and verified'
  ok "Orca $result; state preserved"
}

stop_discovery() {
  local unit
  for unit in "$ORCA_DISCOVERY_TIMER" "$ORCA_DISCOVERY_UNIT"; do
    if yexec systemctl is-active --quiet "$unit"; then
      yexec systemctl stop "$unit"
    fi
  done
}

orca_steps_emit() {
  local action="$1" steps="$2" binding
  binding="$( { jq -c '[.[]|{id,target,desired,preconditions,dependsOn,verify}]' <<<"$steps";
    registration_contract_version; sha256sum "$RESOURCE_DIR/handler.sh" "$RESOURCE_DIR/registration-contract.sh" \
      "$RESOURCE_DIR/registration-observer.bash" "$RESOURCE_DIR/apt-source.bash" "$ORCA_PROFILE_DIR/release.env" | awk '{print $1}';
    printf '%s\n' "${DEV_USER:-dev}" "$DEV_UID" "$ORCA_GUEST_PORT"; } | sha256sum | awk '{print $1}')"
  jq -cn --arg action "$action" --arg binding "$binding" --argjson steps "$steps" \
    '{schema:"yard.resource-action-assessment.v2",action:$action,binding:$binding,steps:$steps,
    changed:any($steps[];.decision != "skip"),consequences:[$steps[]|select(.decision != "skip")|.consequence]}'
}

orca_step_add() {
  local id="$1" target="$2" observed="$3" desired="$4" decision="$5" verify="$6" consequence="$7" dependencies="${8:-[]}"
  ORCA_STEPS="$(jq -cn --argjson steps "$ORCA_STEPS" --arg id "$id" --arg target "incus:$INCUS_PROJECT/$YARD_INSTANCE_NAME/$target" \
    --arg observed "$observed" --arg desired "$desired" --arg decision "$decision" --arg verify "$verify" --arg consequence "$consequence" --argjson dependencies "$dependencies" \
    '$steps + [{id:$id,target:$target,observed:$observed,desired:$desired,decision:$decision,
    preconditions:["only the declared profile-owned target scope; unavailable guest observations resolve after approved yard startup"],
    dependsOn:$dependencies,verify:$verify,consequence:$consequence}]')"
}

# Up observes settlement; explicit sync stays strict on readiness.
orca_registration_observation() {
  local report expected catalog field=ready
  [ "${1:-sync}" != up ] || field=settled
  report="$(project_registration_report)" || { printf 'unavailable'; return; }
  expected="$(jq -r '.scopeDigest // empty' <<<"$report")"
  [[ "$expected" =~ ^[0-9a-f]{64}$ ]] || die 'Orca native root-scope fingerprint unavailable; refresh the profile runtime'
  catalog="$(jq -r '.catalogDigest // empty' <<<"$report")"
  [[ "$catalog" =~ ^[0-9a-f]{64}$ ]] || die 'Orca native catalog fingerprint unavailable; refresh the profile runtime'
  if [ "${SUBYARD_RESOURCE_MODE:-}" = verify ] && [ -n "${SUBYARD_RESOURCE_STEPS:-}" ]; then
    local captured
    captured="$(jq -r '.[]|select(.id == "registration")|.observed|select(startswith("catalog:"))|split(":scope:")[1] // empty' <<<"$SUBYARD_RESOURCE_STEPS")"
    [ -z "$captured" ] || [ "$captured" = "$expected" ] || die 'Orca native verified-root scope changed after apply'
  fi
  if jq -e --arg field "$field" '.[$field] == true' <<<"$report" >/dev/null; then printf 'registered'; else printf 'catalog:%s:scope:%s' "$catalog" "$expected"; fi
}

emit_up_assessment() {
  local available=false id predicate target desired observed decision report dependencies consequence
  require_runtime_settings
  resolve_owner_address
  refuse_foreign_route
  refuse_port_collision
  ORCA_STEPS='[]'
  if [ "$ORCA_YARD_POWER" = RUNNING ]; then
    available=true
    select_release
  fi
  # Incus exec forwards stdin; keep the plan rows separate from predicate input.
  while IFS='|' read -r id predicate target desired <&3; do
    observed=unknown; decision=conditional
    if [ "$available" = true ]; then
      observed=unready; decision=apply
      if "$predicate"; then observed="$desired"; decision=skip; fi
      if [ "$id" = host-route ] && [ "$decision" = apply ];then
        observed=absent
        observed="$(orca_route_state)" || die 'Orca route metadata is invalid'
      fi
    fi
    dependencies='[]'
    if [ "$id" = service ];then
      dependencies='["package","runtime-contract"]'
      if jq -e 'any(.[]; (.id == "package" or .id == "runtime-contract") and .decision != "skip")' <<<"$ORCA_STEPS" >/dev/null;then
        observed=unknown;decision=conditional
      fi
    fi
    consequence="converge the declared Orca $id target"
    # A new package takes effect through the one restart of a running service.
    [ "$id" != package ] || consequence="$consequence; installing a new package restarts a running Orca once, which ends agents and chats the previous Orca runs inside its service"
    # The launch-default repair also resets saved Claude chats from Full access once.
    [ "$id" != codex-defaults ] || consequence="$consequence, then reset saved Claude chats from Full access once"
    orca_step_add "$id" "$target" "$observed" "$desired" "$decision" "native $id postcondition equals the approved desired fact" "$consequence" "$dependencies"
  done 3<<STEPS
package|release_ready|package/orca-ide|pinned-$ORCA_VERSION
headless-dependencies|dependencies_ready|packages/orca-headless|declared-headless-package-set-installed
runtime-contract|runtime_contract_ready|profile/orca-runtime|profile-helper-source-and-service-contract-current
service-enable|service_enabled|$ORCA_UNIT/enabled|enabled
service|service_ready|$ORCA_UNIT/readiness|running-and-native-ready
host-route|owned_route_matches|$ORCA_DEVICE|tcp:$ORCA_OWNER_IP:$ORCA_HOST_PORT-to-loopback:$ORCA_GUEST_PORT
ingress|ingress_active|inet/subyard_orca|managed-ingress-active
owner-endpoint|owner_endpoint_ready|endpoint/$ORCA_OWNER_IP:$ORCA_HOST_PORT|reachable
project-hook|automatic_project_hook_ready|profile/project-dispatcher|current-hook-and-helper-contract
discovery|discovery_scheduled|$ORCA_DISCOVERY_TIMER|enabled-and-active
codex-defaults|launch_defaults_ready|settings/codex-defaults|custom-arguments-retained-or-stock-default-disabled
STEPS
  local chat_available=false
  if [ "$available" = true ] && registration_contract_ready && service_endpoint_ready; then chat_available=true; fi
  chat_reset_step_add "$CHAT_RESET_UP_DESIRED" "$CHAT_RESET_CONSEQUENCE" "$chat_available"
  settled_registration_step_add "$available"
  orca_steps_emit up "$ORCA_STEPS"
}

settled_registration_step_add() { # <yard available>
  local observed=unknown decision=conditional
  if [ "$1" = true ] && registration_contract_ready && service_endpoint_ready; then
    observed="$(orca_registration_observation up)"; decision=apply
    if [ "$observed" = registered ]; then decision=skip; fi
    if [ "$observed" = unavailable ]; then observed=unknown; decision=conditional; fi
  fi
  orca_step_add registration workspace-driver/srv/workspaces "$observed" registered "$decision" \
    'native verified local roots registered in their project groups; sessions of removed projects closed and their records removed, or kept as protected' \
    'reconcile only the captured native verified-root catalog, or the bounded catalog revealed by approved startup'
}

# Start ORCA_STEPS with the restart of the captured service and its timer.
restart_steps_add() { # <service consequence>
  local invocation previous desired observed decision
  svc_require_yard_running
  yexec systemctl is-active --quiet "$ORCA_UNIT" || die 'Orca is not running'
  invocation="$(yexec systemctl show -p InvocationID --value "$ORCA_UNIT")"
  [[ "$invocation" =~ ^[0-9a-f]{32}$ ]] || die 'Orca native service invocation identity unavailable'
  previous="$invocation"
  if [ -n "${SUBYARD_RESOURCE_STEPS:-}" ]; then
    previous="$(jq -r '.[]|select(.id == "service")|.desired|sub("^running-after:";"")' <<<"$SUBYARD_RESOURCE_STEPS")"
    [[ "$previous" =~ ^[0-9a-f]{32}$ ]] || die 'Orca approved restart identity invalid'
  fi
  desired="running-after:$previous"; observed="invocation:$invocation"; decision=apply
  if [ "$invocation" != "$previous" ] && service_endpoint_ready; then observed="$desired"; decision=skip; fi
  ORCA_STEPS='[]'
  orca_step_add service "$ORCA_UNIT" "$observed" "$desired" "$decision" 'new native service invocation is running and its loopback endpoint is ready' "$1"
  observed=inactive;decision=apply
  if yexec systemctl is-active --quiet "$ORCA_DISCOVERY_TIMER";then observed=active;decision=skip;fi
  orca_step_add discovery "$ORCA_DISCOVERY_TIMER" "$observed" active "$decision" 'native discovery timer is active' 'start the selected Orca discovery timer'
}

emit_restart_assessment() {
  restart_steps_add 'restart the captured Orca service invocation'
  # A stale helper cannot reset chats; restart stays available and the next init or up resets them.
  if registration_contract_ready; then
    chat_reset_step_add "$CHAT_RESET_UP_DESIRED" "$CHAT_RESET_CONSEQUENCE" true
  fi
  orca_steps_emit restart "$ORCA_STEPS"
}

emit_pair_assessment() { # [--mobile]
  local consequence hosted approved=''
  svc_require_yard_running
  require_pair_ready
  consequence="restart Orca to issue one ${1:+mobile }single-client pairing link: connected clients disconnect briefly and keep their access, and agents inside the Orca service itself end"
  [ -z "${SUBYARD_RESOURCE_STEPS:-}" ] ||
    approved="$(jq -r '.[]|select(.id == "service")|.consequence' <<<"$SUBYARD_RESOURCE_STEPS")"
  hosted=absent
  if [ "${SUBYARD_RESOURCE_MODE:-}" != verify ]; then hosted="$(service_hosts_agents)" || hosted=unavailable; fi
  case "$hosted" in
    service) consequence+=' (some run there now)' ;;
    absent) consequence+=' (none run there now)' ;;
    *) consequence+=' (whether any run there now could not be read)' ;;
  esac
  # Fewer agents than approved need no new consent.
  if [ "$hosted" = absent ] && [ -n "$approved" ]; then consequence="$approved"; fi
  restart_steps_add "$consequence"
  # The new service always reconciles, so its catalog is read only afterwards.
  settled_registration_step_add "$([ "${SUBYARD_RESOURCE_MODE:-}" = verify ] && printf true || printf false)"
  orca_steps_emit pair "$ORCA_STEPS"
}

emit_sync_assessment() {
  local observed decision
  svc_require_yard_running
  yexec systemctl is-active --quiet "$ORCA_UNIT" || die 'Orca is not running'
  registration_contract_ready || die "Orca project helper is stale or incomplete; run '$(yard_cmd_hint) init' first"
  ORCA_STEPS='[]'
  observed=unready;decision=apply
  if launch_defaults_ready;then observed=custom-arguments-retained-or-stock-default-disabled;decision=skip;fi
  orca_step_add codex-defaults settings/codex-defaults "$observed" custom-arguments-retained-or-stock-default-disabled "$decision" \
    'native Codex and Claude custom arguments are retained or stock defaults disabled' \
    'converge the bounded Orca Codex and Claude launch defaults, then reset saved Claude chats from Full access once'
  chat_reset_step_add "$CHAT_RESET_SYNC_DESIRED" "$CHAT_RESET_SYNC_CONSEQUENCE" true
  observed="$(orca_registration_observation sync)";decision=apply
  [ "$observed" != unavailable ] || die 'Orca native root catalog is unavailable'
  if [ "$observed" = registered ];then
    if [ "${SUBYARD_RESOURCE_MODE:-}" = verify ];then decision=skip;else
      observed="$(project_registration_report | jq -r '"catalog:" + .catalogDigest + ":scope:" + .scopeDigest')"
    fi
  fi
  orca_step_add registration workspace-driver/srv/workspaces "$observed" registered "$decision" \
    'captured native verified-root catalog converged; sessions of removed projects closed and their records removed' 'reconcile the captured native verified-root catalog'
  orca_steps_emit sync "$ORCA_STEPS"
}

orca_native_guard() {
  [ -n "${SUBYARD_RESOURCE_STEPS:-}" ] || return 0
  local fresh
  fresh="$("emit_${1}_assessment" "${@:2}")"
  [ "$(jq -r .binding <<<"$fresh")" = "${SUBYARD_RESOURCE_BINDING:-}" ] || die 'Orca settings or files changed while the command ran; run it again'
  jq -en --argjson approved "$SUBYARD_RESOURCE_STEPS" --argjson current "$(jq -c .steps <<<"$fresh")" '
    ($approved|length) == ($current|length) and all(range(0; $approved|length); . as $i |
    $approved[$i] as $a | $current[$i] as $c | $a.id == $c.id and $a.target == $c.target and $a.desired == $c.desired and
    (($c.decision == "skip") or ($a.decision == "conditional") or ($a.decision == "apply" and $a.observed == $c.observed)))' >/dev/null \
    || die 'Orca or its project list changed while the command ran; run it again'
  SUBYARD_RESOURCE_STEPS="$(jq -c .steps <<<"$fresh")"
}

emit_down_assessment() {
  local unit observed steps='[]' route=absent binding
  for unit in "$ORCA_UNIT" "$ORCA_DISCOVERY_TIMER" "$ORCA_DISCOVERY_UNIT"; do
    observed=stopped
    if yexec systemctl is-active --quiet "$unit"; then observed=running; fi
    steps="$(jq -cn --argjson steps "$steps" --arg unit "$unit" --arg target "incus:$INCUS_PROJECT/$YARD_INSTANCE_NAME/$unit" --arg observed "$observed" \
      '$steps + [{id:($unit|gsub("[.]";"-")),target:$target,observed:$observed,desired:"stopped",
      decision:(if $observed == "stopped" then "skip" else "apply" end),preconditions:["selected profile-owned unit"],verify:"native systemd unit is inactive",
      consequence:("stop the captured Orca unit " + $unit + " while retaining its persistent data")}]')"
  done
  # Terminals open and close while a plan waits for consent, so bind to the state, not the unit list.
  if ! observed="$(daemon_scopes)"; then observed=unknown
  elif [ -n "$observed" ]; then observed=running
  else observed=stopped; fi
  steps="$(jq -cn --argjson steps "$steps" --arg target "incus:$INCUS_PROJECT/$YARD_INSTANCE_NAME/user/${DEV_USER:-dev}/orca-daemon-and-terminal-scopes" --arg observed "$observed" \
    '$steps + [{id:"daemon-scopes",target:$target,observed:$observed,desired:"stopped",
    decision:(if $observed == "stopped" then "skip" elif $observed == "unknown" then "conditional" else "apply" end),preconditions:["only Orca daemon and terminal units in the development user manager"],
    verify:"no running Orca daemon or terminal units remain in the development user manager",
    consequence:"stop the Orca daemon and running agent terminals; keep user lingering enabled"}]')"
  observed=absent
  if ingress_active; then observed=present; fi
  steps="$(jq -cn --argjson steps "$steps" --arg target "incus:$INCUS_PROJECT/$YARD_INSTANCE_NAME/inet/subyard_orca" --arg observed "$observed" \
    '$steps + [{id:"ingress",target:$target,observed:$observed,desired:"absent",
    decision:(if $observed == "absent" then "skip" else "apply" end),preconditions:["profile-owned nft table only"],verify:"managed ingress marker is absent",
    consequence:"remove the captured Orca ingress table"}]')"
  route="$(orca_route_state)" || die 'Orca route cancellation metadata is invalid'
  case "$route" in foreign:*) route=absent; [ "${SUBYARD_RESOURCE_MODE:-}" != prepare ] || warn_foreign_route ;; esac
  steps="$(jq -cn --argjson steps "$steps" --arg target "incus:$INCUS_PROJECT/$YARD_INSTANCE_NAME/$ORCA_DEVICE" --arg observed "$route" \
    '$steps + [{id:"route",target:$target,observed:$observed,desired:"absent",
    decision:(if $observed == "absent" then "skip" else "apply" end),preconditions:["captured selected proxy and validated ownership metadata unchanged"],verify:"selected proxy device, saved publication and ownership receipt are absent",
    consequence:"remove the captured Orca proxy device and cancel its saved publication"}]')"
  binding="$(printf '%s\n' "$INCUS_PROJECT" "$YARD_INSTANCE_NAME" "$ORCA_UNIT" "$ORCA_DEVICE" "${DEV_USER:-dev}" | sha256sum | awk '{print $1}')"
  jq -cn --argjson steps "$steps" --arg binding "$binding" \
    '{schema:"yard.resource-action-assessment.v2",action:"down",binding:$binding,
    changed:any($steps[];.decision != "skip"),consequences:[$steps[]|select(.decision != "skip")|.consequence],steps:$steps}'
}

emit_resource_assessment() { # <local-action> <true|false> [fixed consequence...]
  local action="$1" changed="$2" separator=""
  shift 2
  printf '{"schema":"yard.resource-action-assessment.v1","action":"%s","changed":%s,"consequences":[' \
    "$action" "$changed"
  local consequence
  for consequence in "$@"; do
    printf '%s"%s"' "$separator" "$consequence"
    separator=,
  done
  printf ']}\n'
}

require_no_resource_arguments() {
  local verb="$1"
  shift
  [ "$#" -eq 0 ] || svc_usage_error "'$verb' does not accept additional arguments"
}

# `orca remove` takes Orca out of one yard by fixed paths only: the owned route,
# the three Orca units and the profile's helper, hook, marker, lock, Codex and
# unit files. State under /srv/agents/orca, the orca-ide package and lingering
# stay; `orca up` installs Orca again. It runs no installed Orca helper itself.
ORCA_REMOVE_UNITS=("$ORCA_DISCOVERY_TIMER" "$ORCA_DISCOVERY_UNIT" "$ORCA_UNIT")
# Every unit entry is the systemd unit file of its unit, in the units' order.
[ "${#ORCA_FIXED_UNIT_FILES[@]}" -eq "${#ORCA_REMOVE_UNITS[@]}" ] || { printf 'invalid Orca fixed unit file list\n' >&2; exit 1; }
for orca_index in "${!ORCA_REMOVE_UNITS[@]}"; do
  [ "${ORCA_FIXED_UNIT_FILES[$orca_index]}" = "/etc/systemd/system/${ORCA_REMOVE_UNITS[$orca_index]}" ] \
    || { printf 'invalid Orca fixed unit file list\n' >&2; exit 1; }
done
unset orca_index
# Files of a unit that stay while that unit still runs: its stop needs them.
ORCA_REMOVE_UNIT_FILES=("${ORCA_FIXED_UNIT_FILES[@]}" "${ORCA_FIXED_UNIT_HELPERS[@]}")
ORCA_REMOVE_PATHS=("${ORCA_FIXED_OTHER_PATHS[@]}")

# Print "<unit> <ActiveState> <UnitFileState>" per unit ("<unit> alias -" when its
# fixed unit path is a symbolic link or systemd resolves the name to another
# unit), "nft owned|foreign|absent" for the ingress table, and
# "path-<index> present|absent" per fixed path, in order (lstat, no symbolic
# link followed). Fails when the guest cannot answer.
remove_inspection() {
  yexec bash -se -- orca-remove-inspect "${#ORCA_REMOVE_UNITS[@]}" "${ORCA_REMOVE_UNITS[@]}" "${ORCA_REMOVE_UNIT_FILES[@]}" "${ORCA_REMOVE_PATHS[@]}" <<'YARD'
set -uo pipefail
# Each query is independent: a failed one reports "unknown" and the rest go on.
shift
count="$1"; shift
for unit in "${@:1:$count}"; do
  # Only a name systemd resolves to another unit is an alias; a same-name link
  # at the unit path is the Orca unit itself and is inspected as such.
  if ! id="$(systemctl show "$unit" --property=Id --value)"; then
    printf '%s unknown unknown\n' "$unit"
  elif [ "$id" != "$unit" ]; then
    printf '%s alias -\n' "$unit"
  elif ! active="$(systemctl show "$unit" --property=ActiveState --value)" ||
    ! enabled="$(systemctl show "$unit" --property=UnitFileState --value)"; then
    printf '%s unknown unknown\n' "$unit"
  else
    printf '%s %s %s\n' "$unit" "${active:--}" "${enabled:--}"
  fi
done
table=absent
if command -v nft >/dev/null 2>&1; then
  if ! tables="$(nft list tables)"; then
    table=unknown
  elif grep -Fxq 'table inet subyard_orca' <<<"$tables"; then
    # Only the marked input chain proves Orca's ownership; a table read without
    # that chain (an interrupted creation included) is foreign and never touched.
    if ! listing="$(nft list table inet subyard_orca)"; then table=unknown
    elif ! grep -Eq '^[[:space:]]*chain input \{' <<<"$listing"; then table=foreign
    elif ! chain="$(nft list chain inet subyard_orca input)"; then table=unknown
    elif grep -F 'comment "subyard-orca-managed"' >/dev/null <<<"$chain"; then table=owned
    else table=foreign; fi
  fi
fi
printf 'nft %s\n' "$table"
shift "$count"
index=0
for path in "$@"; do
  if [ -e "$path" ] || [ -L "$path" ]; then printf 'path-%s present\n' "$index"; else printf 'path-%s absent\n' "$index"; fi
  index=$((index + 1))
done
YARD
}

# The owner route of this yard, in ORCA_REMOVE_ROUTE: "absent" when no owned
# route remains, "owned:<digest>" for a receipted device, a device of Orca's exact
# shape without a receipt or Orca's own metadata, "foreign" for any other
# orca-server device, which is never removed. ORCA_REMOVE_DEVICE tells whether the
# device exists. Fails when Incus cannot be read; a failed read is never taken as absence.
remove_route_state() {
  local marker saved device
  marker="$(incus config get "$YARD_INSTANCE_NAME" user.subyard.resource.orca-server "${PROJ[@]}")" || return 1
  saved="$(incus config get "$YARD_INSTANCE_NAME" user.subyard.deferred_publication.orca-server "${PROJ[@]}")" || return 1
  device="$(orca_device)" || return 1
  ORCA_REMOVE_DEVICE=0
  if [ "$device" != null ]; then
    ORCA_REMOVE_DEVICE=1
    # Foreign only when a successful read proves neither a matching receipt nor a leftover.
    if [ -n "$marker" ] && ! [[ "$marker" =~ ^v1:[0-9a-f]{64}$ ]]; then ORCA_REMOVE_ROUTE=foreign; return 0; fi
    orca_route_is_ours "$device" "$marker" || { ORCA_REMOVE_ROUTE=foreign; return 0; }
  elif [ -z "$marker" ] && [ -z "$saved" ]; then
    ORCA_REMOVE_ROUTE=absent; return 0
  fi
  ORCA_REMOVE_ROUTE="owned:$(printf '%s\n%s\n%s\n' "$ORCA_REMOVE_DEVICE" "$marker" "$saved" | sha256sum | awk '{print $1}')"
}

remove_unit_state() { # <inspection> <unit>
  awk -v unit="$2" '$1 == unit {print $2 " " $3}' <<<"$1"
}
remove_unit_inactive() { case "$1" in inactive*|failed*) return 0 ;; esac; return 1; }
remove_unit_enabled() { case "${1#* }" in enabled|enabled-runtime|linked|linked-runtime|alias) return 0 ;; esac; return 1; }

emit_remove_assessment() {
  local inspection route unit state observed path
  # Every independent part is inspected; a failed read is an unmet "unknown" item.
  inspection="$(remove_inspection)" || { warn 'Orca removal cannot inspect the yard' >&2; inspection=""; }
  if remove_route_state; then route="$ORCA_REMOVE_ROUTE"; else warn 'Orca removal cannot read the owner route' >&2; route=unknown; fi
  ORCA_STEPS='[]'
  observed="$route"
  # Another owner's device is not Orca's to remove.
  if [ "$route" = foreign ]; then observed=absent; [ "${SUBYARD_RESOURCE_MODE:-}" != prepare ] || warn_foreign_route; fi
  orca_step_add route "$ORCA_DEVICE" "$observed" absent "$(if [ "$observed" = absent ]; then printf skip; else printf apply; fi)" \
    'no receipted Orca proxy device, saved publication or ownership receipt remains' 'remove the receipted Orca proxy device and its metadata'
  observed="$(awk '$1 == "nft" {print $2}' <<<"$inspection")"
  case "$observed" in owned|foreign|absent) ;; *) observed=unknown ;; esac
  # An unowned table is not Orca's to remove.
  [ "$observed" != foreign ] || observed=absent
  orca_step_add ingress inet/subyard_orca "$observed" absent "$(if [ "$observed" = absent ]; then printf skip; else printf apply; fi)" \
    'no profile-owned Orca nft ingress table remains' 'remove the Orca nft ingress table after the service stops'
  for unit in "${ORCA_REMOVE_UNITS[@]}"; do
    state="$(remove_unit_state "$inspection" "$unit")"
    [ -n "$state" ] || state="unknown unknown"
    # An aliased unit path is removed as a file; the unit it names is not Orca's.
    [ "$state" != "alias -" ] || state="inactive -"
    observed=inactive-disabled
    if ! remove_unit_inactive "$state" || remove_unit_enabled "$state"; then observed="${state// //}"; fi
    orca_step_add "unit-${unit//./-}" "$unit" "$observed" inactive-disabled "$(if [ "$observed" = inactive-disabled ]; then printf skip; else printf apply; fi)" \
      "the Orca unit $unit is inactive and not enabled" "stop and disable the Orca unit $unit"
  done
  local index=0
  for path in "${ORCA_REMOVE_UNIT_FILES[@]}" "${ORCA_REMOVE_PATHS[@]}"; do
    observed="$(awk -v key="path-$index" '$1 == key {print $2}' <<<"$inspection")"
    index=$((index + 1))
    [ "$observed" = present ] || [ "$observed" = absent ] || observed=unknown
    orca_step_add "file-$(basename "$path" | tr '.' '-')" "${path#/}" "$observed" absent "$(if [ "$observed" = absent ]; then printf skip; else printf apply; fi)" \
      "the fixed Orca path $path is absent" "remove the fixed Orca path $path"
  done
  orca_steps_emit remove "$ORCA_STEPS"
}

cmd_remove() {
  local class failed=0
  remove_route_state || { warn 'Orca removal cannot read the owner route; it stays until a rerun can'; ORCA_REMOVE_ROUTE=unknown; failed=1; }
  case "$ORCA_REMOVE_ROUTE" in
    foreign) warn_foreign_route ;;
    owned:*)
      # The receipt proves ownership of the device, so it is cleared only once
      # the device is confirmed gone.
      if [ "$ORCA_REMOVE_DEVICE" = 1 ]; then
        if incus_detach_route "$YARD_INSTANCE_NAME" "$INCUS_PROJECT" "$ORCA_DEVICE"; then ORCA_REMOVE_DEVICE=0; else failed=1; fi
      fi
      if [ "$ORCA_REMOVE_DEVICE" = 0 ]; then
        # Both values are read before anything is cleared; a failed read clears
        # nothing, so no write ever rests on an unread value.
        local key value metadata=() read_failed=0
        for key in user.subyard.resource.orca-server user.subyard.deferred_publication.orca-server; do
          if value="$(incus config get "$YARD_INSTANCE_NAME" "$key" "${PROJ[@]}")"; then
            [ -z "$value" ] || metadata+=("$key")
          else
            warn "Orca removal cannot read $key"; read_failed=1; failed=1
          fi
        done
        if [ "$read_failed" -eq 0 ]; then
          for key in "${metadata[@]}"; do
            incus config unset "$YARD_INSTANCE_NAME" "$key" "${PROJ[@]}" >/dev/null || {
              warn "Orca removal could not clear $key"; failed=1; }
          done
        fi
      fi
      ;;
  esac
  yexec bash -se -- orca-remove-apply "${#ORCA_REMOVE_UNITS[@]}" "${ORCA_REMOVE_UNITS[@]}" "${#ORCA_REMOVE_UNIT_FILES[@]}" "${ORCA_REMOVE_UNIT_FILES[@]}" \
    "${ORCA_REMOVE_PATHS[@]}" <<'YARD' || { warn "Orca removal did not finish inside the yard"; failed=1; }
set -uo pipefail
shift
count="$1"; shift
units=("${@:1:$count}"); shift "$count"
count="$1"; shift
unit_files=("${@:1:$count}"); shift "$count"
paths=("$@")
main="${units[2]}"
warn() { printf 'Orca removal: %s\n' "$1" >&2; }
active_state() { systemctl show "$1" --property=ActiveState --value; }
enabled_state() { systemctl show "$1" --property=UnitFileState --value; }
inactive() { case "$1" in inactive|failed) return 0 ;; esac; return 1; }
enabled() { case "$1" in enabled|enabled-runtime|linked|linked-runtime|alias) return 0 ;; esac; return 1; }
declare -A alias=() unknown=()
for index in "${!units[@]}"; do
  unit="${units[$index]}"
  # A fixed unit path that is a symbolic link, or a name systemd resolves to
  # another unit, is an alias: only the link goes, the unit it names is untouched.
  if ! id="$(systemctl show "$unit" --property=Id --value)"; then
    # An unknown unit is neither stopped nor removed; the rerun retries it.
    warn "could not inspect $unit"; unknown[$unit]=1; continue
  fi
  # Only a name systemd resolves to another unit is an alias: its link goes and
  # the unit it names is untouched. A same-name link is the Orca unit itself.
  if [ "$id" != "$unit" ]; then
    alias[$unit]=1
    rm -f -- "${unit_files[$index]}" || warn "could not remove ${unit_files[$index]}"
    continue
  fi
  inactive "$(active_state "$unit")" || systemctl stop "$unit" >/dev/null 2>&1 || warn "could not stop $unit"
  ! enabled "$(enabled_state "$unit")" || systemctl disable "$unit" >/dev/null 2>&1 || warn "could not disable $unit"
done
# A read ActiveState is never overridden.
main_state="$(active_state "$main")" || main_state=unknown
[ -z "${unknown[$main]:-}" ] || main_state=unknown
if inactive "$main_state"; then
  # The ingress guard closes the Orca port while the service runs.
  if command -v nft >/dev/null 2>&1; then
    if ! tables="$(nft list tables)"; then
      warn 'could not inspect the Orca nft table'
    elif grep -Fxq 'table inet subyard_orca' <<<"$tables"; then
      if ! listing="$(nft list table inet subyard_orca)"; then
        warn 'could not inspect the Orca nft table'
      elif ! grep -Eq '^[[:space:]]*chain input \{' <<<"$listing"; then
        warn 'left the nft table inet subyard_orca without the Orca input chain untouched'
      elif ! chain="$(nft list chain inet subyard_orca input)"; then
        warn 'could not inspect the Orca nft table'
      elif grep -F 'comment "subyard-orca-managed"' >/dev/null <<<"$chain"; then
        nft delete table inet subyard_orca || warn 'could not remove the Orca nft table inet subyard_orca'
      else
        warn 'left the unowned nft table inet subyard_orca untouched'
      fi
    fi
  fi
  # Orca unit files go only while the main unit is inactive, and each only once
  # its own unit is inactive and no longer enabled, so a rerun can still disable
  # it. An alias link (a name systemd resolves to another unit) is not an Orca
  # unit and was removed above, before this gate.
  for index in "${!unit_files[@]}"; do
    path="${unit_files[$index]}"
    if [ "$index" -lt "${#units[@]}" ]; then
      unit="${units[$index]}"
      [ -z "${alias[$unit]:-}" ] && [ -z "${unknown[$unit]:-}" ] || continue
      inactive "$(active_state "$unit")" && ! enabled "$(enabled_state "$unit")" || continue
    fi
    rm -f -- "$path" || warn "could not remove $path"
  done
else
  warn "kept the ingress guard and unit files while $main is still running"
fi
for path in "${paths[@]}"; do
  # A path below a fixed path that is a symbolic link is never reached through
  # it; the link itself goes when its own entry is removed.
  through_link=0
  for other in "${paths[@]}"; do
    case "$path" in "$other"/*) [ ! -L "$other" ] || through_link=1 ;; esac
  done
  [ "$through_link" -eq 1 ] || rm -rf -- "$path" || warn "could not remove $path"
done
systemctl daemon-reload || warn 'could not reload systemd units'
YARD
  # Scopes are best effort inside the guest; a yard Incus cannot reach is not.
  class="$(mktemp)" || die "Orca removal cannot create a temporary file"
  if ! ORCA_RUNTIME_EFFECT=remove ORCA_GUEST_STEP_STATUS="$class" daemon_scopes stop >/dev/null; then
    if [ "$(cat -- "$class")" = guest-failed ]; then
      warn "Orca removal could not stop every Orca daemon or terminal scope"
    else
      warn "Orca removal could not reach the yard to stop the Orca daemon scopes; rerun it"
      failed=1
    fi
  fi
  rm -f -- "$class"
  # Exit 0 only when every fixed step holds; otherwise list every unmet item.
  local fresh unmet
  fresh="$(emit_remove_assessment)"
  unmet="$(jq -r '.steps[] | select(.decision != "skip") | "  " + .target + ": " + .observed' <<<"$fresh")"
  if [ -n "$unmet" ] || [ "$failed" -eq 1 ]; then
    printf 'Orca removal is incomplete; rerun %s orca remove after resolving:\n%s\n' "$(yard_cmd_hint)" "${unmet:-  the reads or guest calls reported above}" >&2
    exit 1
  fi
  ok "Orca removed from this yard; its state and the orca-ide package are kept"
}

validate_resource_arguments() {
  local verb="$1"
  shift
  if [ "$verb" = pair ]; then
    case "$#" in
      0) return 0 ;;
      1) [ "$1" = --mobile ] || svc_usage_error "'pair' accepts only '--mobile'" ;;
      *) svc_usage_error "'pair' accepts only one optional '--mobile'" ;;
    esac
    return 0
  fi
  if [ "$verb" = logs ]; then
    case "$#" in
      0) return 0 ;;
      1) [ "$1" = --follow ] || svc_usage_error "'logs' accepts only '--follow'" ;;
      *) svc_usage_error "'logs' accepts only '--follow'" ;;
    esac
    return 0
  fi
  require_no_resource_arguments "$verb" "$@"
}

require_resource_apply() { # <expected-local-action>
  local expected="$1"
  [ "${SUBYARD_RESOURCE_MODE:-}" = apply ] || die "resource apply mode is required"
  [ "${SUBYARD_RESOURCE_ACTION:-}" = "$expected" ] \
    || die "prepared resource action mismatch (expected '$expected')"
  [ -n "${SUBYARD_OPERATION_ID:-}" ] || die "resource apply operation ID is required"
}

prepare_resource() { # <public-verb>
  local verb="$1" changed=false
  shift
  validate_resource_arguments "$verb" "$@"
  case "$verb" in
    up) emit_up_assessment ;;
    pair) emit_pair_assessment "$@" ;;
    restart) emit_restart_assessment ;;
    sync) emit_sync_assessment ;;
    down)
      svc_require_yard_running
      emit_down_assessment
      ;;
    remove)
      svc_require_yard_running
      emit_remove_assessment
      ;;
    is-up|status|logs)
      emit_resource_assessment "$verb" false
      ;;
    *) svc_usage_error "unknown Orca resource verb '$verb'" ;;
  esac
}

cmd_is_up() {
  yexec systemctl is-active --quiet "$ORCA_UNIT" >/dev/null 2>&1
}

identity_program() {
  printf '%s\n' 'import sys,types' 'module=types.ModuleType("authority");sys.modules["authority"]=module' 'exec(compile('
  jq -Rs . "$SUBYARD_ROOT/config/identity/authority.py"
  printf '%s\n' ',"authority.py","exec"),module.__dict__)'
  cat "$RESOURCE_DIR/identity.py"
}

identity_contract() {
  local mode="$1" target source original="${DEV_USER:-dev}" observation manifest full guest_uid
  local -a helpers=() files=()
  if [ "$mode" = identity-observe ]; then
    [ "$#" -eq 3 ] || die 'invalid Orca identity observation arguments'
    target="$2"; source="$3"
  else
    [ "$#" -eq 2 ] || die 'invalid Orca identity apply arguments'
    source="$2"
    target="$(identity_program | yexec python3 -I -B - target "$source")"
  fi
  [[ "$target" =~ ^[a-z_][a-z0-9_-]*$ ]] && [[ "$source" =~ ^[a-f0-9]{64}$ ]] || die 'invalid Orca identity scope'
  # A rename keeps the UID, and only one of the two names exists at any phase.
  guest_uid="$(yexec id -u "$original" 2>/dev/null || yexec id -u "$target")" || die 'Orca development user UID unavailable'
  [[ "$guest_uid" =~ ^[0-9]+$ ]] || die 'Orca development user UID is invalid'
  observation="$(observe_registration_contract)"
  full="$(identity_program | yexec python3 -I -B - main-state "$source")"
  # Absent profiles need no endpoint configuration. Installed profiles must use
  # the exact same pure unit renderers as their ordinary resource owner.
  if [ "$full" = true ]; then require_runtime_settings; fi
  ORCA_HOST_PORT="${ORCA_HOST_PORT:-0}"; ORCA_ADVERTISE_HOST="${ORCA_ADVERTISE_HOST:-127.0.0.1}"
  mapfile -t helpers < <(registration_files)
  if [ "$full" = true ]; then
    files=("$ORCA_INGRESS" "$ORCA_CAPTURE" "$ORCA_SYNC" "$ORCA_CODEX_PROFILE" "$ORCA_CODEX_BIN" "$ORCA_CLAUDE_BIN" "/etc/systemd/system/$ORCA_UNIT" "${helpers[@]}")
  else
    files=("$ORCA_SYNC" "$ORCA_CODEX_PROFILE" "$ORCA_CODEX_BIN" "$ORCA_CLAUDE_BIN" "${helpers[@]}" "$ORCA_REGISTRATION/discover" "$ORCA_REGISTRATION_DIGEST" "/etc/systemd/system/$ORCA_DISCOVERY_TIMER")
  fi
  manifest="$(jq -n --arg oldMain "$(render_runtime_service "$guest_uid")" --arg oldDiscovery "$(render_discovery_service)" \
    --arg newMain "$(DEV_USER="$target" render_runtime_service "$guest_uid")" --arg newDiscovery "$(DEV_USER="$target" render_discovery_service)" \
    --arg version "$(registration_contract_version)" --arg oldDigest "$(registration_desired_digest)" \
    --arg newDigest "$(DEV_USER="$target" registration_desired_digest)" --argjson observation "$observation" \
    --arg files "$(printf '%s\n' "${files[@]}")" --argjson full "$full" \
    '{before:[$oldMain+"\n",$oldDiscovery+"\n"],after:[$newMain+"\n",$newDiscovery+"\n"],version:$version,oldDigest:$oldDigest,newDigest:$newDigest,observation:$observation,full:$full,files:($files|split("\n"))}')"
  identity_program | yexec python3 -I -B - "$mode" "$source" "$original" "$target" "$manifest"
}

sub="${1:-}"
shift || true

if [ "$sub" = _runtime-contract ]; then
  case "${1:-}" in
    identity-observe|identity-apply)
      identity_contract "$@"
      ;;
    observe)
      [ "$#" -eq 1 ] || die "usage: _runtime-contract observe"
      ORCA_METADATA_PROJECTION="$(cat)"
      if [ -n "$ORCA_METADATA_PROJECTION" ]; then
        jq -e '.schema == 1 and (.missingMetadata | type == "array")' <<<"$ORCA_METADATA_PROJECTION" >/dev/null \
          || die 'invalid native metadata projection'
      fi
      observe_bound_runtime_contract || exit 1
      ;;
    apply)
      [ "$#" -eq 4 ] \
        || die "usage: _runtime-contract apply <operation-id> <expected-actual> <expected-desired>"
      [[ "${2:-}" =~ ^[a-zA-Z0-9_-]+$ ]] && [[ "${3:-}" =~ ^[a-f0-9]{64}$ ]] &&
        [[ "${4:-}" =~ ^[a-f0-9]{64}$ ]] || die "invalid Orca runtime activation arguments"
      SUBYARD_OPERATION_ID="$2"
      observation="$(observe_bound_runtime_contract)" || exit 1
      [ "$(jq -r .actual <<<"$observation")" = "$3" ] &&
        [ "$(jq -r .desired <<<"$observation")" = "$4" ] \
        || die "Orca runtime contract changed since assessment; retry yard init"
      case "$(jq -r .state <<<"$observation")" in
        absent) printf '%s\n' "$observation" ;;
        current) printf '%s\n' "$observation" ;;
        stale)
          # Helper refresh restarts nothing. A changed main unit restarts the service, as the
          # approving plan disclosed through this observation's consequence.
          ORCA_RUNTIME_PHASE=apply
          ORCA_GUEST_STEP_STATUS="$(mktemp)"
          ensure_linger
          refuse_unsafe_contract_links
          if [ "$(jq -r '.consequence // empty' <<<"$observation")" = "$ORCA_MAIN_UNIT_CONSEQUENCE" ]; then
            apply_main_unit
          else
            stage_registration_contract
          fi
          cleanup_guest || die "Orca guest staging directory could not be removed"
          ORCA_RUNTIME_PHASE=verify
          observation="$(observe_bound_runtime_contract)" || die "Orca runtime contract cannot be verified"
          # The guest's own state did not reach the desired contract that this apply
          # installed; the observation that shows it was read from the guest.
          yard_local_begin
          if ! jq -e --arg desired "$4" \
            'select(.state == "current" and .actual == .desired and .desired == $desired)' <<<"$observation"; then
            printf 'guest-failed\n' >"$ORCA_GUEST_STEP_STATUS"
            exit 1
          fi
          yard_local_end
          ORCA_RUNTIME_PHASE=
          ;;
        *) die "invalid Orca runtime contract observation" ;;
      esac
      ;;
    *) die "usage: _runtime-contract observe | apply <operation-id> <expected-actual> <expected-desired>" ;;
  esac
  exit
fi

case "${SUBYARD_RESOURCE_MODE:-}" in
  prepare|prepare-start)
    if [ "${SUBYARD_RESOURCE_MODE:-}" = prepare-start ] && [ "$sub" != up ];then die 'Orca startup scope must use up';fi
    [ -n "$sub" ] || svc_usage_error "resource verb is required"
    prepare_resource "$sub" "$@"
    ;;
  verify)
    case "$sub" in
      up) validate_resource_arguments up "$@"; emit_up_assessment; exit ;;
      pair) validate_resource_arguments pair "$@"; emit_pair_assessment "$@"; exit ;;
      restart) validate_resource_arguments restart "$@"; emit_restart_assessment; exit ;;
      sync) validate_resource_arguments sync "$@"; emit_sync_assessment; exit ;;
      remove) validate_resource_arguments remove "$@"; svc_require_yard_running; emit_remove_assessment; exit ;;
      down) ;;
      *) die "unsupported Orca native verifier" ;;
    esac
    validate_resource_arguments "$sub" "$@"
    svc_require_yard_running
    emit_down_assessment
    ;;
  apply)
    case "$sub" in
      up|is-up|status|pair|restart|sync|logs|down|remove) ;;
      *) die "unknown Orca apply verb '$sub'" ;;
    esac
    validate_resource_arguments "$sub" "$@"
    require_resource_apply "$sub"
    if [ "$sub" = is-up ]; then cmd_is_up; exit $?; fi
    svc_require_yard_running
    case "$sub" in
      up) orca_native_guard up; cmd_up ;;
      status) cmd_status ;;
      pair) orca_native_guard pair "$@"; cmd_pair "$@" ;;
      restart) orca_native_guard restart; cmd_restart ;;
      sync) orca_native_guard sync; cmd_sync ;;
      remove) orca_native_guard remove; cmd_remove ;;
      logs) cmd_logs "$@" ;;
      down)
        if [ -n "${SUBYARD_RESOURCE_STEPS:-}" ]; then
          fresh="$(emit_down_assessment)"
          [ "$(jq -r .binding <<<"$fresh")" = "${SUBYARD_RESOURCE_BINDING:-}" ] \
            || die "Orca settings or files changed while the command ran; run it again"
          jq -en --argjson approved "$SUBYARD_RESOURCE_STEPS" --argjson current "$(jq -c .steps <<<"$fresh")" '
            ($approved|length) == ($current|length) and
            all(range(0; $approved|length); . as $i |
              $approved[$i] as $a | $current[$i] as $c |
              $a.id == $c.id and $a.target == $c.target and $a.desired == $c.desired and
              (($c.decision == "skip") or ($a.decision == "conditional") or ($a.decision == "apply" and $a.observed == $c.observed)))' >/dev/null \
            || die "Orca or its project list changed while the command ran; run it again"
        fi
        cmd_down
        ;;
    esac
    ;;
  '')
    case "$sub" in
      is-up) require_no_resource_arguments is-up "$@"; cmd_is_up ;;
      readiness) require_no_resource_arguments readiness "$@"; cmd_readiness ;;
      -h|--help|help|"")
        printf 'Usage: %s orca <up|is-up|status|pair|restart|sync|logs|down|remove>\n' "${PROG:-yard}"
        printf '  pair [--mobile]  Issue a Desktop or mobile link after a brief service restart\n'
        ;;
      *) die "typed resource dispatcher required for 'yard orca $sub'" ;;
    esac
    ;;
  *) die "unknown resource execution mode '${SUBYARD_RESOURCE_MODE:-}'" ;;
esac
