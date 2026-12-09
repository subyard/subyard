#!/usr/bin/env bash
# Publish a container yard's browser viewer port over the owner's Tailscale HTTPS.
# The route serves only while an agent shares a lease with `android-broker share --web`;
# the yard learns its URL, or why it is unavailable, from /etc/subyard/emu-web.json.
# Reads never need elevated rights; only `tailscale serve` changes run through host_sudo.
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
PROJ=(--project "$INCUS_PROJECT")
# Browser viewing is for container yards that select the profile.
wanted=0
[ "${SUBYARD_PROFILE_SELECTED:-0}" = 1 ] && [ "$YARD_KIND" = container ] && wanted=1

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

# Withdraw an earlier route: the serve entry first, so the marker stays until it is gone.
withdraw_route() {
  withdraw_serve "$owned_port"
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
  # Without the instance only the owner serve entry can remain.
  # Only a yard that selects the route may claim an unrecorded entry on its derived port.
  if [ "$mode" = remove ] && [ "$wanted" = 1 ] && port="$(viewer_port)"; then withdraw_serve "$port" 1; fi
  exit 0
fi
marker="$(incus config get "$YARD_INSTANCE_NAME" "$marker_key" "${PROJ[@]}" 2>/dev/null)" || exit 2
[ -z "$marker" ] || [[ "$marker" =~ ^v1:[1-9][0-9]{3,4}$ ]] || die 'invalid viewer route ownership marker'
owned_port="${marker#v1:}"
current_device="$(incus query "/1.0/instances/$YARD_INSTANCE_NAME?project=$INCUS_PROJECT" |
  jq -cS --arg name "$device" '.devices[$name] // null')" || exit 2
[ "$current_device" = null ] || [ -n "$marker" ] || die "refusing to replace a foreign $device device"

if [ "$mode" = remove ]; then
  # Teardown and reset run --remove after confirming the instance they delete: only the
  # owner's serve entry is withdrawn here; the device, marker and route file go with it.
  if [ -n "$owned_port" ]; then
    withdraw_serve "$owned_port"
  elif [ "$wanted" = 1 ] && port="$(viewer_port)"; then
    withdraw_serve "$port" 1
  fi
  exit 0
fi

if [ "$wanted" != 1 ]; then
  # A deselected profile or a VM yard keeps nothing of this route, even while stopped.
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
expected_device="$(jq -cnS --arg port "$port" --arg guest "$guest_port" \
  '{type:"proxy",bind:"host",listen:("tcp:127.0.0.1:"+$port),connect:("tcp:127.0.0.1:"+$guest)}')"

# The route this yard should publish, or every independent reason it is unavailable.
reasons=() url='' domain='' current_handler=''
if ! command -v tailscale >/dev/null 2>&1; then
  reasons+=('the owner has no Tailscale; use android-broker share without --web')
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
if [ "$current_device" != "$expected_device" ]; then
  listeners="$(ss -H -ltn "sport = :$port" 2>/dev/null | awk '{print $4}')"
  if grep -Eq "^(127\.0\.0\.1|0\.0\.0\.0|\*|\[::\]):$port\$" <<<"$listeners"; then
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
    [ "$current_device" = "$expected_device" ] && [ "$marker" = "v1:$port" ] && [ "$current_handler" = "$target" ] || exit 1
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
  if [ "$current_device" = null ]; then
    incus config device add "$YARD_INSTANCE_NAME" "$device" proxy "${PROJ[@]}" bind=host \
      "listen=tcp:127.0.0.1:$port" "connect=tcp:127.0.0.1:$guest_port" >/dev/null || exit 2
  fi
  read_serve
  if [ "$(handler "$port")" != "$target" ]; then
    host_sudo tailscale serve --bg --https="$port" "$target" >/dev/null || die "could not publish owner Tailscale HTTPS port $port"
  fi
fi
[ "$current_file" = "$desired_file" ] || write_route_file "$desired_file"
