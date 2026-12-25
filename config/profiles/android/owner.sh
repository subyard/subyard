#!/usr/bin/env bash
# Publish a yard's browser viewer port over the owner's Tailscale HTTPS.
# A container yard forwards the owner loopback port with an Incus proxy device. A VM yard
# cannot proxy to its loopback, so an owner socket unit runs `ssh -W` per connection through
# the yard's SSH alias as the setup account; no network policy or kernel setting changes.
# The route serves only while an agent shares a lease with `android-broker share`;
# the yard learns its URL, or why it is unavailable, from /etc/subyard/emu-web.json.
# The owner records what it published for each yard in $SUBYARD_HOME/android-viewer/YARD.json;
# only that record makes a serve entry, socket unit or device this yard's.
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
  --check-root) mode=check-root ;;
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
# What --remove may leave: teardown (scope "yard") deletes the instance next, so only owner
# state goes; disable and rename (scope "profile") keep the yard, so nothing of the route stays.
scope="${SUBYARD_PROFILE_REMOVE_SCOPE:-}" gone=0
[ "$mode" != remove ] || [ "$scope" != yard ] || gone=1
# The command to repeat after a failure.
retry='yard init'
[ "$mode" != remove ] || retry='the profile disable or rename'
[ "$gone" != 1 ] || retry='the teardown'

yard="${SUBYARD_YARD:-default}"
case "$yard" in ''|*[!a-zA-Z0-9_-]*) die 'invalid yard name' ;; esac
state_dir="$SUBYARD_HOME/android-viewer"
record_file="$state_dir/$yard.json"
instance_id="$INCUS_PROJECT/$YARD_INSTANCE_NAME"
identity="# subyard-emu-web v1 $instance_id"
socket_unit="subyard-emu-web-$yard.socket"
service_unit="subyard-emu-web-$yard@.service"
valid_record='type == "object" and (keys == ["instance", "port", "units", "version"]) and .version == 1
  and (.instance | type == "string")
  and (.port | type == "number" and . == floor and . >= 1024 and . <= 65535)
  and (.units | type == "array" and all(.[]; type == "string" and test("^subyard-emu-web-[A-Za-z0-9_-]+(\\.socket|@\\.service)$")))'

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
try_read_serve() {
  serve="$(tailscale serve status --json 2>/dev/null)" || return 1
  [ -n "$serve" ] || serve='{}'
  jq -e 'type == "object"' <<<"$serve" >/dev/null 2>&1
}
read_serve() {
  try_read_serve || die "cannot read the owner Tailscale serve settings; start Tailscale and repeat $retry"
}

# What serves the owner's HTTPS PORT: this kind of proxy target, "other", or nothing.
handler() { # <port>
  jq -r --arg port "$1" '
    def at($c): ([($c.Web // {}) | to_entries[] | select(.key | endswith(":" + $port))
                  | .value.Handlers["/"].Proxy // "other"] | first)
                // (if (($c.TCP // {}) | has($port)) then "other" else null end);
    ([(.Foreground // {})[] | at(.) | select(. != null) | "other"] | first) // at(.) // empty' <<<"$serve"
}

listening() { # <port>
  local listeners
  listeners="$(ss -H -ltn "sport = :$1" 2>/dev/null | awk '{print $4}')"
  grep -Eq "^(127\.0\.0\.1|0\.0\.0\.0|\*|\[::\]):$1\$" <<<"$listeners"
}

# --- VM yards: owner socket units named after the yard, marked with its instance.
unit_marked() { # <unit file name>
  local path="$unit_dir/$1" first
  [ -f "$path" ] && [ ! -L "$path" ] || return 1
  IFS= read -r first < "$path" || first=''
  [ "$first" = "$identity" ]
}

# The unit files, or why the yard's SSH alias cannot form them.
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

# Whether the units are the rendered ones, enabled and listening.
units_current() {
  local socket="$unit_dir/$socket_unit" service="$unit_dir/$service_unit"
  [ -n "$expected_socket" ] && [ -f "$socket" ] && [ -f "$service" ] &&
    [ "$(cat "$socket")" = "$expected_socket" ] && [ "$(cat "$service")" = "$expected_service" ] &&
    systemctl is-enabled --quiet "$socket_unit" 2>/dev/null &&
    systemctl is-active --quiet "$socket_unit" 2>/dev/null
}

install_units() {
  local staged
  staged="$(mktemp -d)"
  printf '%s\n' "$expected_socket" > "$staged/socket"
  printf '%s\n' "$expected_service" > "$staged/service"
  host_sudo install -m 0644 "$staged/socket" "$unit_dir/$socket_unit" &&
    host_sudo install -m 0644 "$staged/service" "$unit_dir/$service_unit" &&
    host_sudo systemctl daemon-reload &&
    host_sudo systemctl enable "$socket_unit" >/dev/null 2>&1 &&
    host_sudo systemctl restart "$socket_unit" || { rm -r "$staged"; die "could not install the owner viewer units of yard $yard; repeat $retry"; }
  rm -r "$staged"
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

write_record() { # <record>
  local staged
  install -d -m 0700 "$state_dir" && chmod 0700 "$state_dir" || die "could not create $state_dir"
  staged="$(mktemp "$state_dir/.$yard.XXXXXX")" || die "could not write $record_file"
  printf '%s\n' "$1" > "$staged" && mv -f -- "$staged" "$record_file" || { rm -f -- "$staged"; die "could not write $record_file"; }
}

# --- Reads: the same for every mode, without elevated rights.
refusals=()
scope_known=1
if [ "$mode" = remove ] && [ "$scope" != yard ] && [ "$scope" != profile ]; then
  scope_known=0
  refusals+=("unknown profile removal scope '${scope}'; expected yard or profile")
fi
record='' record_port='' record_units=() legacy=0
if [ -L "$state_dir" ] || [ -L "$record_file" ] || { [ -e "$record_file" ] && [ ! -f "$record_file" ]; }; then
  refusals+=("unsafe owner viewer record $record_file")
elif [ -e "$record_file" ]; then
  if ! record="$(jq -cS "select($valid_record)" "$record_file" 2>/dev/null)" || [ -z "$record" ]; then
    record=''
    refusals+=("invalid owner viewer record $record_file")
  elif [ "$(jq -r .instance <<<"$record")" != "$instance_id" ]; then
    refusals+=("the owner viewer record $record_file names another instance, $(jq -r .instance <<<"$record")")
    record=''
  fi
fi

# Ports that other yards' records hold, as "YARD PORT" lines.
held=''
for path in "$state_dir"/*.json; do
  [ -e "$path" ] || [ -L "$path" ] || continue
  name="${path##*/}" name="${name%.json}"
  [ "$name" != "$yard" ] || continue
  if [ -f "$path" ] && [ ! -L "$path" ] && other="$(jq -er "select($valid_record) | .port" "$path" 2>/dev/null)"; then
    held+="$name $other"$'\n'
  else
    refusals+=("invalid owner viewer record $path")
  fi
done
holder() { awk -v port="$1" '$2 == port { print $1; exit }' <<<"$held"; }

state='' marker='' current_device=null instance_read=1
own_project_absent() {
  local projects
  projects="$(incus project list -f json 2>/dev/null)" &&
    jq -e --arg project "$INCUS_PROJECT" 'type == "array" and all(.[]; .name != $project)' <<<"$projects" >/dev/null 2>&1
}
if ! state="$(power_state "$INCUS_PROJECT" "$YARD_INSTANCE_NAME")"; then
  # A teardown whose project is already gone withdraws what the record lists.
  state=''
  if [ "$mode" != remove ] || ! own_project_absent; then
    instance_read=0
    refusals+=("cannot read the yard instance $instance_id")
  fi
fi
if [ -n "$state" ]; then
  marker="$(incus config get "$YARD_INSTANCE_NAME" "$marker_key" "${PROJ[@]}" 2>/dev/null)" ||
    { instance_read=0; refusals+=("cannot read the yard instance $instance_id"); }
  if [ "$instance_read" = 1 ]; then
    current_device="$(incus query "/1.0/instances/$YARD_INSTANCE_NAME?project=$INCUS_PROJECT" 2>/dev/null |
      jq -cS --arg name "$device" '.devices[$name] // null')" ||
      { current_device=null instance_read=0; refusals+=("cannot read the yard instance $instance_id"); }
  fi
fi

# A route marked on the instance by an earlier development build counts as this yard's record
# while no record exists and no other yard records its port; init replaces it with a record.
if [ -n "$marker" ]; then
  if ! [[ "$marker" =~ ^v1:([1-9][0-9]{3,4})$ ]] || [ "${BASH_REMATCH[1]}" -gt 65535 ]; then
    refusals+=('invalid viewer route ownership marker')
  elif [ ! -e "$record_file" ] && [ ! -L "$record_file" ] && [ -z "$(holder "${BASH_REMATCH[1]}")" ]; then
    legacy_units='[]'
    [ "$YARD_KIND" != vm ] ||
      legacy_units="[\"subyard-emu-web-${BASH_REMATCH[1]}.socket\",\"subyard-emu-web-${BASH_REMATCH[1]}@.service\"]"
    record="$(jq -cnS --arg instance "$instance_id" --argjson port "${BASH_REMATCH[1]}" --argjson units "$legacy_units" \
      '{version:1,instance:$instance,port:$port,units:$units}')"
    legacy=1
  fi
fi

if [ -n "$record" ]; then
  record_port="$(jq -r .port <<<"$record")"
  mapfile -t record_units < <(jq -r '.units[]' <<<"$record")
  other="$(holder "$record_port")"
  [ -z "$other" ] || refusals+=("owner viewer port $record_port is also recorded by yard $other")
  if command -v tailscale >/dev/null 2>&1 && ! try_read_serve; then
    refusals+=("cannot read the owner Tailscale serve settings; start Tailscale and repeat $retry")
  fi
  for unit in "${record_units[@]}"; do
    [ -e "$unit_dir/$unit" ] || [ -L "$unit_dir/$unit" ] || continue
    unit_marked "$unit" || refusals+=("refusing to remove unmanaged owner unit $unit_dir/$unit")
  done
fi
# Teardown deletes the instance with whatever device it has; other modes would replace it.
# A wanted container yard adopts an unrecorded device of exactly its own shape, such as one an
# aborted teardown left after it removed the record.
adopt=0
if [ "$gone" != 1 ] && [ "$scope_known" = 1 ] && [ "$instance_read" = 1 ] && [ "$current_device" != null ] && [ -z "$record" ]; then
  if [ "$mode" != remove ] && [ "$wanted" = 1 ] && [ "$YARD_KIND" != vm ] && early_port="$(viewer_port)" &&
    [ "$current_device" = "$(jq -cnS --arg port "$early_port" --arg guest "$guest_port" \
      '{type:"proxy",bind:"host",listen:("tcp:127.0.0.1:"+$port),connect:("tcp:127.0.0.1:"+$guest)}')" ]; then
    adopt=1
  else
    refusals+=("refusing to replace a foreign $device device")
  fi
fi
[ "${#refusals[@]}" = 0 ] || die "$(printf '%s; ' "${refusals[@]}" | sed 's/; $//')"

# Whether withdraw changes the owner through host_sudo.
withdraw_needs_root() {
  local unit
  for unit in "${record_units[@]}"; do
    [[ "$unit" != *.socket ]] || return 0
    [ ! -e "$unit_dir/$unit" ] || return 0
  done
  command -v tailscale >/dev/null 2>&1 && [ "$(handler "$record_port")" = "http://127.0.0.1:$record_port" ]
}

# --- The only mutation path for a recorded route: the serve entry first, then the socket, then
# its files and the device, and the record last, so a failed step keeps what a repeat needs.
withdraw() {
  local target="http://127.0.0.1:$record_port" unit listened=0 files=()
  if command -v tailscale >/dev/null 2>&1 && [ "$(handler "$record_port")" = "$target" ]; then
    host_sudo tailscale serve --https="$record_port" off >/dev/null ||
      die "could not withdraw owner Tailscale HTTPS port $record_port; repeat $retry"
    read_serve
    [ "$(handler "$record_port")" != "$target" ] || die "owner Tailscale HTTPS port $record_port still serves this yard; repeat $retry"
  fi
  for unit in "${record_units[@]}"; do
    [[ "$unit" == *.socket ]] || continue
    # Only a socket that was listening explains a listener on the port.
    ! systemctl is-active --quiet "$unit" 2>/dev/null || listened=1
    if [ -e "$unit_dir/$unit" ]; then
      host_sudo systemctl disable --now "$unit" >/dev/null 2>&1 || die "could not stop the owner viewer socket $unit; repeat $retry"
    elif systemctl is-active --quiet "$unit" 2>/dev/null; then
      host_sudo systemctl stop "$unit" >/dev/null 2>&1 || die "could not stop the owner viewer socket $unit; repeat $retry"
    fi
    # Accepted connections run as instances of the service template and outlive the socket.
    host_sudo systemctl stop "${unit%.socket}@*.service" >/dev/null 2>&1 ||
      die "could not stop the owner viewer connections of $unit; repeat $retry"
    ! systemctl is-active --quiet "$unit" 2>/dev/null || die "the owner viewer socket $unit is still active; repeat $retry"
  done
  [ "$listened" = 0 ] || ! listening "$record_port" || die "owner port $record_port still listens after its viewer socket stopped; repeat $retry"
  for unit in "${record_units[@]}"; do
    [ ! -e "$unit_dir/$unit" ] || files+=("$unit_dir/$unit")
  done
  if [ "${#files[@]}" != 0 ]; then
    host_sudo rm -f -- "${files[@]}" && host_sudo systemctl daemon-reload ||
      die "could not remove the owner viewer units of yard $yard; repeat $retry"
  fi
  if [ "$gone" != 1 ] && [ -n "$state" ]; then
    if [ "$current_device" != null ]; then
      incus config device remove "$YARD_INSTANCE_NAME" "$device" "${PROJ[@]}" >/dev/null || exit 2
      current_device=null
    fi
    if [ -n "$marker" ]; then
      incus config unset "$YARD_INSTANCE_NAME" "$marker_key" "${PROJ[@]}" >/dev/null || exit 2
      marker=''
    fi
  fi
  if [ -e "$record_file" ]; then
    if [ "$mode" = remove ]; then
      teardown_guard remove-artifact "$record_file" || exit 75
    else
      rm -f -- "$record_file" || die "could not remove $record_file"
    fi
  fi
  record='' record_port='' record_units=() legacy=0
}

if [ "$gone" = 1 ]; then
  # Teardown withdraws what the record lists; the instance's device, marker and route file go
  # with the instance. Without a record nothing on the owner is this yard's.
  [ -n "$record" ] || exit 0
  if [ -e "$record_file" ]; then teardown_guard guard-artifact "$record_file" || exit 75; fi
  withdraw
  exit 0
fi

if [ -z "$state" ] || [ "$wanted" != 1 ] || [ "$mode" = remove ]; then
  # A deselected or removed profile, or a yard without its instance, keeps nothing of this route.
  # A removal that keeps the yard runs here whatever the selection, which a rename keeps.
  current_file=''
  [ "$state" != RUNNING ] || read_route_file
  if [ "$mode" = check ]; then
    [ -z "$record" ] && [ -z "$marker" ] && [ "$current_device" = null ] && [ -z "$current_file" ] || exit 1
    exit 0
  fi
  if [ "$mode" = check-root ]; then
    [ -z "$record" ] || ! withdraw_needs_root || exit 1
    exit 0
  fi
  if [ "$mode" = remove ] && [ -e "$record_file" ]; then teardown_guard guard-artifact "$record_file" || exit 75; fi
  [ -z "$record" ] || withdraw
  if [ -n "$marker" ]; then
    incus config unset "$YARD_INSTANCE_NAME" "$marker_key" "${PROJ[@]}" >/dev/null || exit 2
  fi
  [ -z "$current_file" ] || write_route_file ''
  exit 0
fi
case "$state" in RUNNING) ;; STOPPED) exit 0 ;; *) exit 2 ;; esac

port="$(viewer_port)" || die 'the yard has no viewer port (ANDROID_WEB_HOST_PORT or an SSH endpoint)'
target="http://127.0.0.1:$port"
expected_device=null units='[]' units_ready=1
if [ "$YARD_KIND" = vm ]; then
  render_units "$port"
  units="[\"$socket_unit\",\"$service_unit\"]"
  units_ready=0
  ! units_current || units_ready=1
else
  expected_device="$(jq -cnS --arg port "$port" --arg guest "$guest_port" \
    '{type:"proxy",bind:"host",listen:("tcp:127.0.0.1:"+$port),connect:("tcp:127.0.0.1:"+$guest)}')"
fi
desired_record="$(jq -cnS --arg instance "$instance_id" --argjson port "$port" --argjson units "$units" \
  '{version:1,instance:$instance,port:$port,units:$units}')"
# This yard's record holds the port: its serve entry, units and listener are this yard's.
own_port=0
[ "$record_port" != "$port" ] || own_port=1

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
    # Only this yard's record makes a handler on the port this yard's.
    if [ -n "$current_handler" ] && { [ "$own_port" != 1 ] || [ "$current_handler" != "$target" ]; }; then
      reasons+=("owner Tailscale HTTPS port $port already serves something else")
    fi
  fi
fi
other="$(holder "$port")"
[ -z "$other" ] || reasons+=("owner port $port is recorded for the viewer of yard $other")
if [ "$YARD_KIND" = vm ]; then
  for unit in "$socket_unit" "$service_unit"; do
    [ -e "$unit_dir/$unit" ] || [ -L "$unit_dir/$unit" ] || continue
    # Unit files exist without this yard's record of them: another program, or another
    # installation's yard of the same name.
    [[ " ${record_units[*]} " == *" $unit "* ]] ||
      reasons+=("owner unit $unit_dir/$unit belongs to something else")
  done
fi
if [ "$current_device" != "$expected_device" ] || [ "$units_ready" != 1 ]; then
  # Only this yard's own recorded active socket may already listen while its units change.
  own_listener=0
  if [ "$own_port" = 1 ]; then
    for unit in "${record_units[@]}"; do
      [[ "$unit" != *.socket ]] || ! systemctl is-active --quiet "$unit" 2>/dev/null || own_listener=1
    done
  fi
  if [ "$own_listener" != 1 ] && listening "$port"; then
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
  [ -z "$marker" ] || exit 1
  if [ -n "$url" ]; then
    [ "$legacy" = 0 ] && [ "$record" = "$desired_record" ] && [ "$current_device" = "$expected_device" ] &&
      [ "$units_ready" = 1 ] && [ "$current_handler" = "$target" ] || exit 1
  else
    [ -z "$record" ] && [ "$current_device" = null ] || exit 1
  fi
  exit 0
fi

withdrawn=0
[ -z "$record" ] || { [ -n "$url" ] && [ "$record" = "$desired_record" ]; } || withdrawn=1
if [ "$mode" = check-root ]; then
  [ "$withdrawn" = 0 ] || ! withdraw_needs_root || exit 1
  [ -z "$url" ] || { [ "$units_ready" = 1 ] && [ "$current_handler" = "$target" ]; } || exit 1
  exit 0
fi
[ "$withdrawn" = 0 ] || withdraw
if [ "$adopt" = 1 ] && [ -z "$url" ]; then
  # An adopted device without a route goes; with one, the record below makes it this yard's.
  incus config device remove "$YARD_INSTANCE_NAME" "$device" "${PROJ[@]}" >/dev/null || exit 2
  current_device=null
fi
if [ -n "$url" ]; then
  # The record comes before the first host change, so a failed run leaves it for the repeat.
  [ "$legacy" = 0 ] && [ "$record" = "$desired_record" ] || write_record "$desired_record"
  record="$desired_record" legacy=0
  if [ -n "$marker" ]; then
    incus config unset "$YARD_INSTANCE_NAME" "$marker_key" "${PROJ[@]}" >/dev/null || exit 2
    marker=''
  fi
  if [ "$current_device" != null ] && [ "$current_device" != "$expected_device" ]; then
    incus config device remove "$YARD_INSTANCE_NAME" "$device" "${PROJ[@]}" >/dev/null || exit 2
    current_device=null
  fi
  if [ "$YARD_KIND" = vm ]; then
    [ "$units_ready" = 1 ] || install_units
  elif [ "$current_device" = null ]; then
    incus config device add "$YARD_INSTANCE_NAME" "$device" proxy "${PROJ[@]}" bind=host \
      "listen=tcp:127.0.0.1:$port" "connect=tcp:127.0.0.1:$guest_port" >/dev/null || exit 2
  fi
  for _ in $(seq 50); do listening "$port" && break; sleep 0.1; done
  listening "$port" || die "the owner viewer listener on port $port did not start; repeat $retry"
  read_serve
  if [ "$(handler "$port")" != "$target" ]; then
    host_sudo tailscale serve --bg --https="$port" "$target" >/dev/null || die "could not publish owner Tailscale HTTPS port $port"
  fi
elif [ -n "$marker" ]; then
  incus config unset "$YARD_INSTANCE_NAME" "$marker_key" "${PROJ[@]}" >/dev/null || exit 2
fi
[ "$current_file" = "$desired_file" ] || write_route_file "$desired_file"
