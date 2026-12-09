#!/usr/bin/env bash
# Publish a yard's browser viewer port over the owner's Tailscale HTTPS.
# A container yard forwards the owner loopback port with an Incus proxy device. A VM yard
# cannot proxy to its loopback, so an owner socket unit runs `ssh -W` per connection through
# the yard's SSH alias as the setup account; no network policy or kernel setting changes.
# The route serves only while an agent shares a lease with `android-broker share`;
# the yard learns its URL, or why it is unavailable, from /etc/subyard/emu-web.json.
# Reads never need elevated rights; `tailscale serve` and unit changes run through host_sudo.
set -euo pipefail
profile="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
root="$(cd "$profile/../../.." && pwd)"
# shellcheck source=scripts/lib/engine-context.sh
. "$root/scripts/lib/engine-context.sh"
# shellcheck source=scripts/lib-power.sh
. "$root/scripts/lib-power.sh"
# shellcheck source=scripts/lib/ui.sh
. "$root/scripts/lib/ui.sh"
# shellcheck source=scripts/lib/host.sh
. "$root/scripts/lib/host.sh"
# shellcheck source=scripts/lib/ssh-config.sh
. "$root/scripts/lib/ssh-config.sh"
subyard_require_engine_context || exit 2
[ "$#" = 1 ] || exit 2
case "$1" in
  --check) mode=check ;;
  --yes) mode=apply ;;
  --remove) mode=remove ;;
  --pause|--resume) exit 0 ;;
  *) exit 2 ;;
esac
device=subyard-emu-web
marker_key=user.subyard.emu_web
guest_port=8766
route_file=/etc/subyard/emu-web.json
unit_dir="${SUBYARD_ANDROID_SYSTEMD_DIR:-/etc/systemd/system}"
PROJ=(--project "$INCUS_PROJECT")
# Browser viewing is for yards that select the profile.
wanted=0
[ "${SUBYARD_PROFILE_SELECTED:-0}" = 1 ] && wanted=1

die() { printf 'android: %s\n' "$*" >&2; exit 2; }
# The command to repeat after a failure; teardown and reset run --remove.
retry='yard init'
[ "$mode" != remove ] || retry='the teardown'

# The owner viewer port: the ANDROID_WEB_HOST_PORT setting, by default the SSH port + 31000.
viewer_port() {
  local port="${ANDROID_WEB_HOST_PORT:-}" ssh="${SSH_PORT:-}"
  if [ -z "$port" ]; then
    if ! [[ "$ssh" =~ ^[1-9][0-9]{0,4}$ ]]; then
      ssh="$(incus config device get "$YARD_INSTANCE_NAME" ssh listen "${PROJ[@]}" 2>/dev/null || :)"
      ssh="${ssh##*:}"
    fi
    [[ "$ssh" =~ ^[1-9][0-9]{0,4}$ ]] || return 1
    port=$((1024 + (ssh + 31000 - 1024) % 64512))
  fi
  [[ "$port" =~ ^[1-9][0-9]{3,4}$ ]] && [ "$port" -le 65535 ] || return 1
  printf '%s\n' "$port"
}

# The owner's serve settings; a failed read is an error, never an empty configuration.
serve=''
read_serve() {
  serve="$(tailscale serve status --json 2>/dev/null)" \
    || die "cannot read the owner Tailscale serve settings; start Tailscale and repeat $retry"
  [ -n "$serve" ] || serve='{}'
  jq -e 'type == "object"' <<<"$serve" >/dev/null 2>&1 || die 'unreadable owner Tailscale serve settings'
}

# What serves the owner's HTTPS PORT: this kind of proxy target, "other", or nothing.
handler() { # <port>
  jq -r --arg port "$1" '
    def at($c): ([($c.Web // {}) | to_entries[] | select(.key | endswith(":" + $port))
                  | .value.Handlers["/"].Proxy // "other"] | first)
                // (if (($c.TCP // {}) | has($port)) then "other" else null end);
    ([(.Foreground // {})[] | at(.) | select(. != null) | "other"] | first) // at(.) // empty' <<<"$serve"
}

# Turn off this yard's serve entry on PORT and confirm it is gone. Without a recorded
# marker (BEST_EFFORT=1) an unreadable configuration has nothing known to withdraw.
withdraw_serve() { # <port> [best-effort]
  command -v tailscale >/dev/null 2>&1 || return 0
  if [ "${2:-0}" = 1 ]; then
    tailscale serve status --json >/dev/null 2>&1 || return 0
  fi
  read_serve
  [ "$(handler "$1")" = "http://127.0.0.1:$1" ] || return 0
  host_sudo tailscale serve --https="$1" off >/dev/null || die "could not withdraw owner Tailscale HTTPS port $1"
  read_serve
  [ "$(handler "$1")" != "http://127.0.0.1:$1" ] || die "owner Tailscale HTTPS port $1 still serves this yard"
}

# --- VM yards: owner socket units named after the viewer port, marked with this yard.
identity="# subyard-emu-web v1 $INCUS_PROJECT/$YARD_INSTANCE_NAME"
socket_unit() { printf 'subyard-emu-web-%s.socket\n' "$1"; }
service_unit() { printf 'subyard-emu-web-%s@.service\n' "$1"; }

# This yard's units on PORT: "absent", "ours" when every present file carries this yard's
# mark, or "foreign" when any does not.
units_owner() { # <port>
  local first path owner=absent
  for path in "$unit_dir/$(socket_unit "$1")" "$unit_dir/$(service_unit "$1")"; do
    [ -e "$path" ] || [ -L "$path" ] || continue
    [ -f "$path" ] && [ ! -L "$path" ] || { echo foreign; return; }
    IFS= read -r first < "$path" || first=''
    [ "$first" = "$identity" ] || { echo foreign; return; }
    owner=ours
  done
  printf '%s\n' "$owner"
}

# The unit files for PORT, or why the yard's SSH alias cannot form them.
unit_reasons=()
expected_socket='' expected_service=''
render_units() { # <port>
  local operator home snippet ssh_bin
  operator="$(id -un)" home="$HOME"
  if [ "$(id -u)" = 0 ]; then
    operator="${SUBYARD_USER:-}"
    home="$(getent passwd "$operator" 2>/dev/null | cut -d: -f6)"
  fi
  snippet="$home/.ssh/$(ssh_yard_snippet_name "${YARD_NAME:-}")"
  ssh_bin="$(command -v ssh || :)"
  [[ "$ssh_bin" =~ ^/[A-Za-z0-9._/+-]+$ ]] || unit_reasons+=('the owner has no ssh client')
  [[ "$operator" =~ ^[a-z_][a-z0-9_.-]*$ ]] || unit_reasons+=('the owner setup account is unknown')
  [[ "$snippet" =~ ^/[A-Za-z0-9._/@+-]+$ ]] || unit_reasons+=("the yard SSH alias path $snippet cannot form a unit")
  [[ "$SSH_HOST" =~ ^[A-Za-z0-9][A-Za-z0-9._-]*$ ]] || unit_reasons+=('the yard has no usable SSH alias')
  [ "${#unit_reasons[@]}" = 0 ] || return 0
  expected_socket="$identity
[Unit]
Description=Subyard Android browser viewer of yard $YARD_INSTANCE_NAME

[Socket]
ListenStream=127.0.0.1:$1
Accept=yes
MaxConnections=16

[Install]
WantedBy=sockets.target"
  expected_service="$identity
[Unit]
Description=Subyard Android browser viewer connection to yard $YARD_INSTANCE_NAME

[Service]
User=$operator
ExecStart=$ssh_bin -F $snippet -o BatchMode=yes -o ControlPath=none -W 127.0.0.1:$guest_port $SSH_HOST
StandardInput=socket
StandardOutput=socket
StandardError=journal"
}

# Whether the units on PORT are the rendered ones, enabled and listening.
units_current() { # <port>
  local socket service
  socket="$unit_dir/$(socket_unit "$1")" service="$unit_dir/$(service_unit "$1")"
  [ -n "$expected_socket" ] && [ -f "$socket" ] && [ -f "$service" ] &&
    [ "$(cat "$socket")" = "$expected_socket" ] && [ "$(cat "$service")" = "$expected_service" ] &&
    systemctl is-enabled --quiet "$(socket_unit "$1")" 2>/dev/null &&
    systemctl is-active --quiet "$(socket_unit "$1")" 2>/dev/null
}

install_units() { # <port>
  local staged
  staged="$(mktemp -d)"
  printf '%s\n' "$expected_socket" > "$staged/socket"
  printf '%s\n' "$expected_service" > "$staged/service"
  host_sudo install -m 0644 "$staged/socket" "$unit_dir/$(socket_unit "$1")" &&
    host_sudo install -m 0644 "$staged/service" "$unit_dir/$(service_unit "$1")" &&
    host_sudo systemctl daemon-reload &&
    host_sudo systemctl enable "$(socket_unit "$1")" >/dev/null 2>&1 &&
    host_sudo systemctl restart "$(socket_unit "$1")" || { rm -r "$staged"; die "could not install the owner viewer units on port $1"; }
  rm -r "$staged"
}

# Stop a socket unit and confirm it no longer listens; its files stay until then.
stop_socket() { # <unit file name>
  host_sudo systemctl disable --now "$1" >/dev/null 2>&1 && ! systemctl is-active --quiet "$1" 2>/dev/null
}

# Stop and remove this yard's units on PORT; foreign units stay.
remove_units() { # <port>
  [ "$(units_owner "$1")" = ours ] || return 0
  if [ -e "$unit_dir/$(socket_unit "$1")" ]; then
    stop_socket "$(socket_unit "$1")" || die "could not stop the owner viewer socket on port $1; repeat $retry"
  fi
  host_sudo rm -f "$unit_dir/$(socket_unit "$1")" "$unit_dir/$(service_unit "$1")" &&
    host_sudo systemctl daemon-reload || die "could not remove the owner viewer units on port $1"
}

# Whether another instance records the viewer route on PORT. A failed read counts as claimed,
# so an unrecorded serve entry is withdrawn only when no other yard can own it.
claimed_elsewhere() { # <port>
  local instances found=0
  instances="$(incus query '/1.0/instances?recursion=1&all-projects=true' 2>/dev/null)" || return 0
  jq -e --arg key "$marker_key" --arg value "v1:$1" --arg project "$INCUS_PROJECT" --arg name "$YARD_INSTANCE_NAME" \
    'type == "array" and any(.[]; (.config[$key] // "") == $value and (.project != $project or .name != $name))' \
    <<<"$instances" >/dev/null 2>&1 || found=$?
  [ "$found" != 1 ]
}

# Withdraw an unrecorded route on this yard's derived PORT: its serve entry unless another
# yard records that port, and this yard's own units.
withdraw_unrecorded() { # <port>
  claimed_elsewhere "$1" || withdraw_serve "$1" 1
  remove_units "$1"
}

# Marked units whose yard is gone or no longer holds the route on their port, such as units
# left by a rollback to a release without them. A yard is gone when its project or instance is
# missing from a successful listing; a failed read keeps the unit.
unit_mark='^# subyard-emu-web v1 ([A-Za-z0-9][A-Za-z0-9._-]*)/([A-Za-z0-9][A-Za-z0-9._-]*)$'
projects=''
project_missing() { # <project>
  if [ -z "$projects" ]; then
    projects="$(incus project list -f json 2>/dev/null | jq -er 'map(.name) | join("\n") | . + "\n"')" || { projects=''; return 1; }
  fi
  ! grep -Fxq -- "$1" <<<"$projects"
}
stale_units() {
  local path name unit_port first project instance unit_state unit_marker
  for path in "$unit_dir"/subyard-emu-web-*; do
    [ -f "$path" ] && [ ! -L "$path" ] || continue
    name="${path##*/}"
    [[ "$name" =~ ^subyard-emu-web-([1-9][0-9]{3,4})(\.socket|@\.service)$ ]] || continue
    unit_port="${BASH_REMATCH[1]}"
    IFS= read -r first < "$path" || first=''
    [[ "$first" =~ $unit_mark ]] || continue
    project="${BASH_REMATCH[1]}" instance="${BASH_REMATCH[2]}"
    if ! unit_state="$(power_state "$project" "$instance")"; then
      project_missing "$project" || continue
      unit_state=''
    fi
    if [ -n "$unit_state" ]; then
      unit_marker="$(incus config get "$instance" "$marker_key" --project "$project" 2>/dev/null)" || continue
      [ "$unit_marker" != "v1:$unit_port" ] || continue
    fi
    printf '%s\n' "$path"
  done
}

# A socket that does not stop keeps its files and its port's service file, so a later init can
# identify and retry it; the failure fails this run after the yard's own route is reconciled.
stale_failures=()
remove_stale_units() {
  local stale path name kept=() removed=0
  stale="$(stale_units)"
  [ -n "$stale" ] || return 0
  while IFS= read -r path; do
    name="${path##*/}"
    [[ "$name" == *.socket ]] || continue
    if stop_socket "$name"; then
      host_sudo rm -f "$path" && removed=1 || stale_failures+=("could not remove the stale owner viewer unit $name")
    else
      kept+=("${name%.socket}")
      stale_failures+=("could not stop the stale owner viewer socket $name")
    fi
  done <<<"$stale"
  while IFS= read -r path; do
    name="${path##*/}"
    [[ "$name" == *@.service ]] || continue
    [[ " ${kept[*]} " != *" ${name%@.service} "* ]] || continue
    host_sudo rm -f "$path" && removed=1 || stale_failures+=("could not remove the stale owner viewer unit $name")
  done <<<"$stale"
  [ "$removed" = 0 ] || host_sudo systemctl daemon-reload ||
    stale_failures+=('could not reload the owner units after removing stale viewer units')
}

# Stale units are checked or cleaned after this yard's own reads refuse or pass. In --check their
# drift turns a converged result into drift; a cleanup failure fails an otherwise successful run.
stale_drift=0
reconcile_stale() {
  if [ "$mode" = check ]; then
    [ -z "$(stale_units)" ] || stale_drift=1
  else
    remove_stale_units
  fi
}
finish() {
  local status=$?
  [ "$status" = 0 ] || return "$status"
  if [ "${#stale_failures[@]}" != 0 ]; then
    printf 'android: %s; repeat %s\n' "$(printf '%s; ' "${stale_failures[@]}" | sed 's/; $//')" "$retry" >&2
    exit 2
  fi
  [ "$stale_drift" = 0 ] || exit 1
}
trap finish EXIT

# Withdraw an earlier route: the serve entry first, so the marker stays until it is gone.
withdraw_route() {
  withdraw_serve "$owned_port"
  remove_units "$owned_port"
  if [ "$current_device" != null ]; then
    incus config device remove "$YARD_INSTANCE_NAME" "$device" "${PROJ[@]}" >/dev/null || exit 2
    current_device=null
  fi
  incus config unset "$YARD_INSTANCE_NAME" "$marker_key" "${PROJ[@]}" >/dev/null || exit 2
  marker='' owned_port=''
}

read_route_file() {
  current_file="$(incus exec "$YARD_INSTANCE_NAME" "${PROJ[@]}" -- sh -c \
    "[ ! -e $route_file ] || { [ \"\$(stat -c %a:%u:%g $route_file)\" = 644:0:0 ] && cat $route_file; }" 2>/dev/null)" \
    || current_file=invalid
}

write_route_file() { # <content, empty to remove>
  if [ -n "$1" ]; then
    printf '%s\n' "$1" | incus exec "$YARD_INSTANCE_NAME" "${PROJ[@]}" -- sh -euc \
      'umask 022; install -d -m 0755 /etc/subyard; cat > /etc/subyard/.emu-web.json; mv -f /etc/subyard/.emu-web.json /etc/subyard/emu-web.json' \
      || exit 2
  else
    incus exec "$YARD_INSTANCE_NAME" "${PROJ[@]}" -- rm -f "$route_file" || exit 2
  fi
}

state="$(power_state "$INCUS_PROJECT" "$YARD_INSTANCE_NAME")" || exit 2
if [ -z "$state" ]; then
  # Any yard's run cleans stale marked units before its own, so they never block a port as foreign.
  reconcile_stale
  # Without the instance only the owner serve entry and VM units can remain.
  # Only a yard that selects the route may claim an unrecorded entry on its derived port.
  if [ "$mode" = remove ] && [ "$wanted" = 1 ] && port="$(viewer_port)"; then
    withdraw_unrecorded "$port"
  fi
  exit 0
fi
marker="$(incus config get "$YARD_INSTANCE_NAME" "$marker_key" "${PROJ[@]}" 2>/dev/null)" || exit 2
current_device="$(incus query "/1.0/instances/$YARD_INSTANCE_NAME?project=$INCUS_PROJECT" |
  jq -cS --arg name "$device" '.devices[$name] // null')" || exit 2
refusals=()
[ -z "$marker" ] || [[ "$marker" =~ ^v1:[1-9][0-9]{3,4}$ ]] || refusals+=('invalid viewer route ownership marker')
[ "$current_device" = null ] || [ -n "$marker" ] || refusals+=("refusing to replace a foreign $device device")
[ "${#refusals[@]}" = 0 ] || die "$(printf '%s; ' "${refusals[@]}" | sed 's/; $//')"
owned_port="${marker#v1:}"
reconcile_stale

if [ "$mode" = remove ]; then
  # Teardown and reset run --remove after confirming the instance they delete: the owner's
  # serve entry and VM units are withdrawn here; the device, marker and route file go with it.
  if [ -n "$owned_port" ]; then
    withdraw_serve "$owned_port"
    remove_units "$owned_port"
  elif [ "$wanted" = 1 ] && port="$(viewer_port)"; then
    withdraw_unrecorded "$port"
  fi
  exit 0
fi

if [ "$wanted" != 1 ]; then
  # A deselected profile keeps nothing of this route, even while stopped.
  current_file=''
  [ "$state" != RUNNING ] || read_route_file
  if [ "$mode" = check ]; then
    [ -z "$marker" ] && [ "$current_device" = null ] && [ -z "$current_file" ] || exit 1
    exit 0
  fi
  [ -z "$marker" ] || withdraw_route
  [ -z "$current_file" ] || write_route_file ''
  exit 0
fi
case "$state" in RUNNING) ;; STOPPED) exit 0 ;; *) exit 2 ;; esac

port="$(viewer_port)" || die 'the yard has no viewer port (ANDROID_WEB_HOST_PORT or an SSH endpoint)'
target="http://127.0.0.1:$port"
expected_device=null
units_ready=1
if [ "$YARD_KIND" = vm ]; then
  render_units "$port"
  units_ready=0
  ! units_current "$port" || units_ready=1
else
  expected_device="$(jq -cnS --arg port "$port" --arg guest "$guest_port" \
    '{type:"proxy",bind:"host",listen:("tcp:127.0.0.1:"+$port),connect:("tcp:127.0.0.1:"+$guest)}')"
fi

# The route this yard should publish, or every independent reason it is unavailable.
reasons=("${unit_reasons[@]}") url='' domain='' current_handler=''
if ! command -v tailscale >/dev/null 2>&1; then
  reasons+=('the owner has no Tailscale')
else
  status="$(tailscale status --json 2>/dev/null)" || status=''
  [ -n "$status" ] || status='{}'
  if [ "$(jq -r '.BackendState // ""' <<<"$status" 2>/dev/null)" != Running ]; then
    reasons+=('Tailscale is not running or not logged in on the owner')
  else
    domain="$(jq -r '.Self.DNSName // "" | rtrimstr(".")' <<<"$status")"
    if [ -z "$domain" ] || ! jq -e --arg domain "$domain" '(.CertDomains // []) | index($domain)' <<<"$status" >/dev/null; then
      reasons+=('HTTPS certificates are not enabled for the tailnet (Tailscale admin console, DNS page)')
    fi
    if ! [[ "$domain" =~ ^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$ ]]; then
      reasons+=('the owner Tailscale name cannot form a link')
    fi
    read_serve
    current_handler="$(handler "$port")"
    if [ -n "$current_handler" ] && [ "$current_handler" != "$target" ]; then
      reasons+=("owner Tailscale HTTPS port $port already serves something else")
    fi
  fi
fi
if [ "$YARD_KIND" = vm ] && [ "$(units_owner "$port")" = foreign ]; then
  reasons+=("owner viewer units for port $port belong to something else")
fi
if [ "$current_device" != "$expected_device" ] || [ "$units_ready" != 1 ]; then
  listeners="$(ss -H -ltn "sport = :$port" 2>/dev/null | awk '{print $4}')"
  # Only this yard's own active socket unit may already listen while its files change.
  own_listener=0
  [ "$YARD_KIND" != vm ] || [ "$(units_owner "$port")" != ours ] ||
    ! systemctl is-active --quiet "$(socket_unit "$port")" 2>/dev/null || own_listener=1
  if [ "$own_listener" != 1 ] && grep -Eq "^(127\.0\.0\.1|0\.0\.0\.0|\*|\[::\]):$port\$" <<<"$listeners"; then
    reasons+=("owner port $port is in use")
  fi
fi
if [ "${#reasons[@]}" = 0 ]; then
  url="https://$domain:$port/"
  desired_file="$(jq -cn --arg url "$url" '{version:1,url:$url}')"
else
  desired_file="$(jq -cn --arg reason "$(printf '%s; ' "${reasons[@]}" | sed 's/; $//')" '{version:1,unavailable:$reason}')"
fi
read_route_file

if [ "$mode" = check ]; then
  [ "$current_file" = "$desired_file" ] || exit 1
  if [ -n "$url" ]; then
    [ "$current_device" = "$expected_device" ] && [ "$units_ready" = 1 ] && [ "$marker" = "v1:$port" ] &&
      [ "$current_handler" = "$target" ] || exit 1
  else
    [ "$current_device" = null ] && [ -z "$marker" ] || exit 1
  fi
  exit 0
fi

if [ -n "$owned_port" ] && { [ -z "$url" ] || [ "$owned_port" != "$port" ]; }; then
  withdraw_route
fi
if [ -n "$url" ]; then
  if [ "$current_device" != null ] && [ "$current_device" != "$expected_device" ]; then
    incus config device remove "$YARD_INSTANCE_NAME" "$device" "${PROJ[@]}" >/dev/null || exit 2
    current_device=null
  fi
  [ "$marker" = "v1:$port" ] || incus config set "$YARD_INSTANCE_NAME" "$marker_key" "v1:$port" "${PROJ[@]}" >/dev/null || exit 2
  if [ "$YARD_KIND" = vm ]; then
    [ "$units_ready" = 1 ] || install_units "$port"
  elif [ "$current_device" = null ]; then
    incus config device add "$YARD_INSTANCE_NAME" "$device" proxy "${PROJ[@]}" bind=host \
      "listen=tcp:127.0.0.1:$port" "connect=tcp:127.0.0.1:$guest_port" >/dev/null || exit 2
  fi
  read_serve
  if [ "$(handler "$port")" != "$target" ]; then
    host_sudo tailscale serve --bg --https="$port" "$target" >/dev/null || die "could not publish owner Tailscale HTTPS port $port"
  fi
fi
[ "$current_file" = "$desired_file" ] || write_route_file "$desired_file"
