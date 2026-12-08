#!/usr/bin/env bash
# Publish a container yard's browser viewer port over the owner's Tailscale HTTPS.
# The route serves only while an agent shares a lease with `android-broker share --web`;
# the yard learns its URL, or why it is unavailable, from /etc/subyard/emu-web.json.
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
selected=${SUBYARD_PROFILE_SELECTED:-0}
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

serve_config() { host_sudo tailscale serve status --json 2>/dev/null || :; }
# The serve handler for PORT, empty when there is none.
serve_handler() { # <config> <port>
  local config="${1:-}"
  [ -n "$config" ] || config='{}'
  jq -r --arg port "$2" 'first((.Web // {}) | to_entries[] | select(.key | endswith(":" + $port))
    | .value.Handlers["/"].Proxy // "other") // empty' <<<"$config" 2>/dev/null || :
}

# Teardown and reset run --remove after confirming the instance they delete: only the owner's
# serve entry is withdrawn here, and the device, marker and route file go with the instance.
if [ "$mode" = remove ]; then
  [ -n "$(power_state "$INCUS_PROJECT" "$YARD_INSTANCE_NAME")" ] || exit 0
  marker="$(incus config get "$YARD_INSTANCE_NAME" "$marker_key" "${PROJ[@]}" 2>/dev/null)" || exit 2
  [ -n "$marker" ] || exit 0
  [[ "$marker" =~ ^v1:[1-9][0-9]{3,4}$ ]] || { printf 'android: invalid viewer route ownership marker\n' >&2; exit 2; }
  owned_port="${marker#v1:}"
  if [ "$(serve_handler "$(serve_config)" "$owned_port")" = "http://127.0.0.1:$owned_port" ]; then
    host_sudo tailscale serve --https="$owned_port" off >/dev/null || exit 2
  fi
  exit 0
fi

state="$(power_state "$INCUS_PROJECT" "$YARD_INSTANCE_NAME")" || exit 2
case "$state" in RUNNING) ;; ''|STOPPED) exit 0 ;; *) exit 2 ;; esac
# Browser viewing is for container yards only; a VM yard keeps nothing of this route.
[ "$YARD_KIND" = container ] || selected=0

ssh_listen="$(incus config device get "$YARD_INSTANCE_NAME" ssh listen "${PROJ[@]}" 2>/dev/null || :)"
ssh_port="${ssh_listen##*:}"
[[ "$ssh_port" =~ ^[1-9][0-9]{0,4}$ ]] || { printf 'android: the yard has no SSH endpoint for its viewer port\n' >&2; exit 2; }
# One owner port per yard, next to the preview port (SSH + 30000).
port=$((1024 + (ssh_port + 31000 - 1024) % 64512))
target="http://127.0.0.1:$port"

marker="$(incus config get "$YARD_INSTANCE_NAME" "$marker_key" "${PROJ[@]}" 2>/dev/null)" || exit 2
current_device="$(incus query "/1.0/instances/$YARD_INSTANCE_NAME?project=$INCUS_PROJECT" |
  jq -cS --arg name "$device" '.devices[$name] // null')" || exit 2
expected_device="$(jq -cnS --arg port "$port" --arg guest "$guest_port" \
  '{type:"proxy",bind:"host",listen:("tcp:127.0.0.1:"+$port),connect:("tcp:127.0.0.1:"+$guest)}')"
owned_port="${marker#v1:}"
[ -z "$marker" ] || [[ "$marker" =~ ^v1:[1-9][0-9]{3,4}$ ]] \
  || { printf 'android: invalid viewer route ownership marker\n' >&2; exit 2; }
if [ "$current_device" != null ] && [ -z "$marker" ]; then
  printf 'android: refusing to replace a foreign %s device\n' "$device" >&2
  exit 2
fi

tailscale_status() { tailscale status --json 2>/dev/null; }

# The route this yard should publish: a URL, or a reason it is unavailable.
desired_route() {
  local status domain config handler listeners
  if [ "$selected" != 1 ]; then return 0; fi
  if ! command -v tailscale >/dev/null 2>&1; then
    unavailable='the owner has no Tailscale; use android-broker share without --web'; return 0
  fi
  status="$(tailscale_status)" || status=''
  [ -n "$status" ] || status='{}'
  if [ "$(jq -r '.BackendState // ""' <<<"$status" 2>/dev/null)" != Running ]; then
    unavailable='Tailscale is not running or not logged in on the owner'; return 0
  fi
  domain="$(jq -r '.Self.DNSName // "" | rtrimstr(".")' <<<"$status")"
  if [ -z "$domain" ] || ! jq -e --arg domain "$domain" '(.CertDomains // []) | index($domain)' <<<"$status" >/dev/null; then
    unavailable='HTTPS certificates are not enabled for the tailnet (Tailscale admin console, DNS page)'; return 0
  fi
  if ! [[ "$domain" =~ ^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$ ]]; then
    unavailable='the owner Tailscale name cannot form a link'; return 0
  fi
  config="$(serve_config)"
  handler="$(serve_handler "$config" "$port")"
  if [ -n "$handler" ] && [ "$handler" != "$target" ]; then
    unavailable="owner Tailscale HTTPS port $port already serves something else"; return 0
  fi
  if [ "$current_device" = null ]; then
    listeners="$(ss -H -ltn "sport = :$port" 2>/dev/null | awk '{print $4}')"
    if grep -Eq "^(127\.0\.0\.1|0\.0\.0\.0|\*|\[::\]):$port\$" <<<"$listeners"; then
      unavailable="owner port $port is in use"; return 0
    fi
  fi
  url="https://$domain:$port/"
}

url='' unavailable=''
desired_route
if [ -n "$url" ]; then
  desired_file="$(jq -cn --arg url "$url" '{version:1,url:$url}')"
elif [ -n "$unavailable" ]; then
  desired_file="$(jq -cn --arg reason "$unavailable" '{version:1,unavailable:$reason}')"
else
  desired_file=''
fi
current_file="$(incus exec "$YARD_INSTANCE_NAME" "${PROJ[@]}" -- sh -c \
  "[ ! -e $route_file ] || { [ \"\$(stat -c %a:%u:%g $route_file)\" = 644:0:0 ] && cat $route_file; }" 2>/dev/null)" \
  || current_file=invalid
current_handler="$(serve_handler "$(serve_config)" "${owned_port:-$port}")"

if [ "$mode" = check ]; then
  [ "$current_file" = "$desired_file" ] || exit 1
  if [ -n "$url" ]; then
    [ "$current_device" = "$expected_device" ] && [ "$marker" = "v1:$port" ] && [ "$current_handler" = "$target" ] || exit 1
  else
    [ "$current_device" = null ] && [ -z "$marker" ] || exit 1
    [ -z "$owned_port" ] || [ "$current_handler" != "http://127.0.0.1:$owned_port" ] || exit 1
  fi
  exit 0
fi

# Withdraw what an earlier apply published when the yard no longer gets this exact route.
if [ -n "$owned_port" ] && { [ -z "$url" ] || [ "$owned_port" != "$port" ]; }; then
  if [ "$current_handler" = "http://127.0.0.1:$owned_port" ]; then
    host_sudo tailscale serve --https="$owned_port" off >/dev/null || exit 2
  fi
  if [ "$current_device" != null ]; then
    incus config device remove "$YARD_INSTANCE_NAME" "$device" "${PROJ[@]}" >/dev/null || exit 2
    current_device=null
  fi
  incus config unset "$YARD_INSTANCE_NAME" "$marker_key" "${PROJ[@]}" >/dev/null || exit 2
  marker=''
fi
if [ -n "$url" ]; then
  if [ "$current_device" != null ] && [ "$current_device" != "$expected_device" ]; then
    incus config device remove "$YARD_INSTANCE_NAME" "$device" "${PROJ[@]}" >/dev/null || exit 2
    current_device=null
  fi
  incus config set "$YARD_INSTANCE_NAME" "$marker_key" "v1:$port" "${PROJ[@]}" >/dev/null || exit 2
  if [ "$current_device" = null ]; then
    incus config device add "$YARD_INSTANCE_NAME" "$device" proxy "${PROJ[@]}" bind=host \
      "listen=tcp:127.0.0.1:$port" "connect=tcp:127.0.0.1:$guest_port" >/dev/null || exit 2
  fi
  if [ "$(serve_handler "$(serve_config)" "$port")" != "$target" ]; then
    host_sudo tailscale serve --bg --https="$port" "$target" >/dev/null || exit 2
  fi
fi
if [ "$current_file" != "$desired_file" ]; then
  if [ -n "$desired_file" ]; then
    printf '%s\n' "$desired_file" | incus exec "$YARD_INSTANCE_NAME" "${PROJ[@]}" -- sh -euc \
      'umask 022; install -d -m 0755 /etc/subyard; cat > /etc/subyard/.emu-web.json; mv -f /etc/subyard/.emu-web.json /etc/subyard/emu-web.json' \
      || exit 2
  else
    incus exec "$YARD_INSTANCE_NAME" "${PROJ[@]}" -- rm -f "$route_file" || exit 2
  fi
fi
