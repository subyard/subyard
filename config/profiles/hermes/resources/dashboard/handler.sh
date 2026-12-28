#!/usr/bin/env bash
# Route an already-running guest loopback endpoint to one owner-host Tailscale address.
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

HERMES_DEVICE=hermes-dashboard
HERMES_GUEST_PORT=9119
HERMES_OWNERSHIP_KEY=user.subyard.resource.hermes-dashboard
HERMES_OWNERSHIP_VERSION=v1

device_exists() {
  incus_has_device instance "$YARD_INSTANCE_NAME" "$INCUS_PROJECT" "$HERMES_DEVICE"
}

# The live route device as JSON, or null without one. A failed read fails.
route_device() {
  local body
  body="$(incus query "/1.0/instances/$YARD_INSTANCE_NAME?project=$INCUS_PROJECT")" &&
    jq -cn --arg device "$HERMES_DEVICE" 'input.devices | if type == "object" then .[$device] else error("no device map") end' <<<"$body" ||
    die "could not read the devices of instance '$YARD_INSTANCE_NAME' (project $INCUS_PROJECT)"
}

require_runtime_settings() {
  [ -n "${HERMES_DASHBOARD_ADVERTISE_HOST:-}" ] \
    || die "HERMES_DASHBOARD_ADVERTISE_HOST is required (the owner-host Tailscale hostname or IPv4)"
  [ -n "${HERMES_DASHBOARD_HOST_PORT:-}" ] \
    || die "HERMES_DASHBOARD_HOST_PORT is required (set a unique per-yard port)"
  [[ "$HERMES_DASHBOARD_ADVERTISE_HOST" =~ ^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$ ]] \
    || die "HERMES_DASHBOARD_ADVERTISE_HOST must be a hostname or IPv4 address without scheme, path or port"
  case "$HERMES_DASHBOARD_HOST_PORT" in
    *[!0-9]*|'') die "HERMES_DASHBOARD_HOST_PORT must be a decimal integer" ;;
  esac
  [ "$HERMES_DASHBOARD_HOST_PORT" -ge 1 ] && [ "$HERMES_DASHBOARD_HOST_PORT" -le 65535 ] \
    || die "HERMES_DASHBOARD_HOST_PORT must be in range 1..65535"
  local reserved
  for reserved in "${SSH_PORT:-}" "${ADB_PROXY_PORT:-}" "${ADB_CONSOLE_PROXY_PORT:-}" \
    "${ORCA_HOST_PORT:-}"; do
    [ -z "$reserved" ] || [ "$HERMES_DASHBOARD_HOST_PORT" != "$reserved" ] \
      || die "HERMES_DASHBOARD_HOST_PORT collides with another owner-host route"
  done
}

resolve_owner_address() {
  local candidate
  local -a tailscale_ips=() resolved_ips=()
  command -v tailscale >/dev/null 2>&1 \
    || die "tailscale CLI is required on the owner host for Hermes route publication"
  mapfile -t tailscale_ips < <(tailscale ip -4 2>/dev/null | sed '/^$/d')
  [ "${#tailscale_ips[@]}" -gt 0 ] || die "the owner host has no active Tailscale IPv4 address"
  mapfile -t resolved_ips < <(
    getent ahostsv4 "$HERMES_DASHBOARD_ADVERTISE_HOST" 2>/dev/null |
      awk '{print $1}' | sort -u
  )
  [ "${#resolved_ips[@]}" -eq 1 ] \
    || die "HERMES_DASHBOARD_ADVERTISE_HOST must have exactly one IPv4 DNS answer"
  candidate="${resolved_ips[0]}"
  printf '%s\n' "${tailscale_ips[@]}" | grep -Fx >/dev/null "$candidate" \
    || die "HERMES_DASHBOARD_ADVERTISE_HOST is not an active Tailscale IPv4 address"
  ip -4 -brief address show scope global |
    awk '{for (field = 3; field <= NF; field++) {sub(/\/.*/, "", $field); print $field}}' |
    grep -Fx >/dev/null "$candidate" \
    || die "HERMES_DASHBOARD_ADVERTISE_HOST is not active on the owner host"
  HERMES_OWNER_IP="$candidate"
}

ownership_marker() {
  incus config get "$YARD_INSTANCE_NAME" "$HERMES_OWNERSHIP_KEY" \
    "${PROJ[@]}" 2>/dev/null
}

fingerprint_entries() {
  local entry key value key_output record
  local -a entries=()
  [ "$#" -gt 0 ] || return 1
  key_output="$(printf '%s\n' "$@" | LC_ALL=C sort)" || return 1
  mapfile -t entries <<<"$key_output"
  record="$HERMES_OWNERSHIP_VERSION"$'\n'
  for entry in "${entries[@]}"; do
    key="${entry%%=*}"
    value="${entry#*=}"
    [[ "$key" =~ ^[A-Za-z0-9_.-]+$ ]] || return 1
    [[ "$value" != *$'\n'* ]] || return 1
    record+="$key=$value"$'\n'
  done
  printf '%s' "$record" | sha256sum | awk '{print $1}'
}

device_fingerprint() { # <device>
  local entries=()
  mapfile -t entries < <(jq -r 'objects | select(all(.[]; contains("\n") | not)) | to_entries[] | "\(.key)=\(.value)"' <<<"$1")
  fingerprint_entries "${entries[@]}"
}

desired_route_fingerprint() {
  fingerprint_entries \
    bind=host \
    "connect=tcp:127.0.0.1:$HERMES_GUEST_PORT" \
    "listen=tcp:$HERMES_OWNER_IP:$HERMES_DASHBOARD_HOST_PORT" \
    type=proxy
}

route_configuration_matches() {
  local device
  device="$(route_device)" || exit 1
  jq -e --arg listen "tcp:$HERMES_OWNER_IP:$HERMES_DASHBOARD_HOST_PORT" --arg connect "tcp:127.0.0.1:$HERMES_GUEST_PORT" \
    '. == {type: "proxy", bind: "host", listen: $listen, connect: $connect}' <<<"$device" >/dev/null
}

device_is_authorized() {
  local marker device fingerprint
  marker="$(ownership_marker)" || die 'could not read the Hermes route ownership'
  device="$(route_device)" || exit 1
  fingerprint="$(device_fingerprint "$device")" || return 1
  [ "$marker" = "$HERMES_OWNERSHIP_VERSION:$fingerprint" ] ||
    [ "$marker" = "$HERMES_OWNERSHIP_VERSION:pending:$fingerprint" ]
}

# A route without a receipt that has exactly this resource's shape: an earlier
# release's down could drop the receipt and leave the route published.
device_is_leftover() {
  local marker device listen
  marker="$(ownership_marker)" || die 'could not read the Hermes route ownership'
  [ -z "$marker" ] || return 1
  device="$(route_device)" || exit 1
  listen="$(jq -er --arg connect "tcp:127.0.0.1:$HERMES_GUEST_PORT" \
    'select(. == {type: "proxy", bind: "host", listen: .listen, connect: $connect}) | .listen' <<<"$device")" || return 1
  [[ "$listen" =~ ^tcp:([0-9.]+):[1-9][0-9]{0,4}$ ]] && subyard_owner_tail_address "${BASH_REMATCH[1]}"
}

require_removable_device() {
  device_is_authorized || device_is_leftover \
    || die "refusing to remove foreign or unowned device '$HERMES_DEVICE'"
}

refuse_unowned_device() {
  die "device '$HERMES_DEVICE' exists without matching ownership metadata; to remove a leftover route, run '$(yard_cmd_hint) dashboard down'"
}

device_is_active_owned() {
  local marker device fingerprint
  marker="$(ownership_marker)" || die 'could not read the Hermes route ownership'
  device="$(route_device)" || exit 1
  fingerprint="$(device_fingerprint "$device")" || return 1
  [ "$marker" = "$HERMES_OWNERSHIP_VERSION:$fingerprint" ]
}

route_matches() {
  route_configuration_matches && device_is_active_owned
}

set_route_ownership() {
  local marker="$1" observed
  incus config set "$YARD_INSTANCE_NAME" "$HERMES_OWNERSHIP_KEY" "$marker" \
    "${PROJ[@]}" >/dev/null || return 1
  observed="$(ownership_marker)" || return 1
  [ "$observed" = "$marker" ]
}

clear_deferred_route() {
  local deferred_key=user.subyard.deferred_publication.hermes-dashboard deferred marker fingerprint listen host port
  deferred="$(incus config get "$YARD_INSTANCE_NAME" "$deferred_key" "${PROJ[@]}")" || return 1
  [ -n "$deferred" ] || return 0
  marker="$(ownership_marker)" || return 1
  jq -e --arg marker "$marker" --arg connect "tcp:127.0.0.1:$HERMES_GUEST_PORT" '
    keys == ["device","ownership","version"] and .version == 1 and .ownership == $marker and
    (.device | keys) == ["bind","connect","listen","type"] and
    .device.type == "proxy" and .device.bind == "host" and .device.connect == $connect and
    (.device.listen | type) == "string"
  ' <<<"$deferred" >/dev/null || die 'invalid deferred Hermes route ownership'
  listen="$(jq -r .device.listen <<<"$deferred")" || return 1
  host="${listen#tcp:}"; port="${host##*:}"; host="${host%:*}"
  subyard_owner_tail_address "$host" && [[ "$port" =~ ^[1-9][0-9]{0,4}$ ]] &&
    [ "$port" -le 65535 ] && [ "$listen" = "tcp:$host:$port" ] || die 'invalid deferred Hermes listener'
  fingerprint="$(fingerprint_entries bind=host "connect=tcp:127.0.0.1:$HERMES_GUEST_PORT" "listen=$listen" type=proxy)" || return 1
  { [ "$marker" = "v1:$fingerprint" ] || [ "$marker" = "v1:pending:$fingerprint" ]; } \
    || die 'invalid deferred Hermes route receipt'
  incus config unset "$YARD_INSTANCE_NAME" "$deferred_key" "${PROJ[@]}" >/dev/null || return 1
}

clear_route_ownership() {
  clear_deferred_route || return 1
  device_exists && return 1
  local marker
  marker="$(ownership_marker)" || return 1
  [ -n "$marker" ] || return 0
  incus config unset "$YARD_INSTANCE_NAME" "$HERMES_OWNERSHIP_KEY" \
    "${PROJ[@]}" >/dev/null || return 1
  marker="$(ownership_marker)" || return 1
  [ -z "$marker" ]
}

remove_owned_route() {
  if device_exists; then
    require_removable_device
  fi
  # Revoke restore authority before observing absence. A pending restore then
  # loses its ETag; a restore that already committed is caught by the fresh read.
  clear_deferred_route || return 1
  if device_exists; then
    require_removable_device
    incus_detach_route "$YARD_INSTANCE_NAME" "$INCUS_PROJECT" "$HERMES_DEVICE" || return 1
  fi
  clear_route_ownership || return 1
}

refuse_port_collision() {
  route_matches && return 0
  if ss -Hltn "sport = :$HERMES_DASHBOARD_HOST_PORT" |
    awk '{print $4}' |
    grep -E >/dev/null "^($HERMES_OWNER_IP|0\\.0\\.0\\.0|\\*):$HERMES_DASHBOARD_HOST_PORT$"; then
    die "owner endpoint $HERMES_OWNER_IP:$HERMES_DASHBOARD_HOST_PORT is already in use"
  fi
}

guest_endpoint_ready() {
  local listeners
  listeners="$(yexec ss -Hltn "sport = :$HERMES_GUEST_PORT" 2>/dev/null)" || return 1
  printf '%s\n' "$listeners" | awk -v port="$HERMES_GUEST_PORT" '
    $4 == "127.0.0.1:" port { found = 1; next }
    NF { foreign = 1 }
    END { exit !(found && !foreign) }
  '
}

owner_endpoint_ready() {
  timeout --foreground 3 bash -c 'exec 3<>"/dev/tcp/$1/$2"' _ \
    "$HERMES_OWNER_IP" "$HERMES_DASHBOARD_HOST_PORT" >/dev/null 2>&1
}

wait_owner_endpoint() {
  local _
  for _ in $(seq 1 15); do
    owner_endpoint_ready && return 0
    sleep 1
  done
  return 1
}

ensure_route() {
  local active_marker fingerprint marker pending_marker
  fingerprint="$(desired_route_fingerprint)" || return 1
  active_marker="$HERMES_OWNERSHIP_VERSION:$fingerprint"
  pending_marker="$HERMES_OWNERSHIP_VERSION:pending:$fingerprint"
  if device_exists; then
    marker="$(ownership_marker)" || return 1
    if route_configuration_matches && [ "$marker" = "$active_marker" ]; then
      return 0
    fi
    if route_configuration_matches && [ "$marker" = "$pending_marker" ]; then
      set_route_ownership "$active_marker" || return 1
      return 0
    fi
    device_is_authorized || refuse_unowned_device
    remove_owned_route || return 1
  else
    remove_owned_route || return 1
  fi
  set_route_ownership "$pending_marker" || return 1
  if ! incus config device add "$YARD_INSTANCE_NAME" "$HERMES_DEVICE" proxy "${PROJ[@]}" \
    "listen=tcp:$HERMES_OWNER_IP:$HERMES_DASHBOARD_HOST_PORT" \
    "connect=tcp:127.0.0.1:$HERMES_GUEST_PORT" bind=host >/dev/null; then
    if device_exists; then
      device_is_authorized && remove_owned_route || return 1
    else
      clear_route_ownership || return 1
    fi
    return 1
  fi
  route_configuration_matches || return 1
  [ "$(ownership_marker)" = "$pending_marker" ] || return 1
  set_route_ownership "$active_marker" || return 1
}

# The route code ends its shell on a failed read, so cmd_up runs it in a subshell
# and always reaches its closing message.
rollback_publication() {
  device_exists || return 0
  device_is_authorized || return 1
  remove_owned_route
}

cmd_up() {
  require_runtime_settings
  resolve_owner_address
  refuse_port_collision
  guest_endpoint_ready \
    || die "guest loopback endpoint 127.0.0.1:$HERMES_GUEST_PORT is not listening"
  if device_exists && ! device_is_authorized; then
    refuse_unowned_device
  fi
  if route_matches && owner_endpoint_ready; then
    ok "Hermes browser route is already available at $HERMES_DASHBOARD_ADVERTISE_HOST:$HERMES_DASHBOARD_HOST_PORT"
    return 0
  fi
  if ! (ensure_route); then
    (rollback_publication) \
      || die "Hermes route publication failed and rollback is incomplete; retry dashboard down"
    die "Hermes route publication failed"
  fi
  if ! wait_owner_endpoint; then
    (remove_owned_route) \
      || die "Hermes endpoint failed readiness and rollback is incomplete; retry dashboard down"
    die "Hermes owner endpoint failed readiness; the route was removed"
  fi
  ok "Hermes browser route is available at $HERMES_DASHBOARD_ADVERTISE_HOST:$HERMES_DASHBOARD_HOST_PORT"
}

cmd_down() {
  local changed=0 marker
  marker="$(ownership_marker)" || die 'could not read the Hermes route ownership'
  if device_exists; then
    require_removable_device
    changed=1
  elif [ -n "$marker" ]; then
    changed=1
  fi
  remove_owned_route || die "Hermes browser route was not removed; retry '$(yard_cmd_hint) dashboard down'"
  if [ "$changed" -eq 1 ]; then
    ok "Hermes browser route removed"
  else
    ok "Hermes browser route already absent"
  fi
}

cmd_status() {
  local route warn_fd=1
  require_runtime_settings
  resolve_owner_address
  if guest_endpoint_ready; then
    ok "guest loopback endpoint is listening"
  else
    warn "guest loopback endpoint is not listening"
  fi
  # A failed read ends the subshell without an answer.
  route="$(if route_matches; then printf yes; else printf no; fi 2>/dev/null)" || route=unknown
  case "$route" in
    yes) ok "owner route: tcp:$HERMES_OWNER_IP:$HERMES_DASHBOARD_HOST_PORT -> tcp:127.0.0.1:$HERMES_GUEST_PORT" ;;
    no) warn "owner route absent or divergent" ;;
    *) warn "owner route unreadable: whether it is published is unknown" ;;
  esac
}

emit_resource_assessment() {
  local action="$1" changed="$2" desired observed decision binding target consequence device
  shift 2
  # Queries remain on the dedicated read contract.
  if [ "$action" != up ] && [ "$action" != down ]; then
    printf '{"schema":"yard.resource-action-assessment.v1","action":"%s","changed":false,"consequences":[]}\n' "$action"
    return
  fi
  case "$action" in
    up) consequence="publish one owner-host Tailscale endpoint to the guest loopback endpoint" ;;
    down) consequence="remove the owned owner-host route and its ownership metadata" ;;
  esac
  target="incus:$INCUS_PROJECT/$YARD_INSTANCE_NAME/$HERMES_DEVICE"
  desired=absent
  observed=absent
  device="$(route_device)" || exit 1
  if [ "$device" != null ]; then observed="sha256:$(device_fingerprint "$device")"; fi
  if [ "$action" = up ]; then
    desired="sha256:$(desired_route_fingerprint)"
    # Active ownership and endpoint readiness are part of the same bounded route effect.
    if route_matches && owner_endpoint_ready; then observed="$desired"; else observed="pending:$observed"; fi
  elif [ "$observed" = absent ] && [ "$changed" = true ]; then
    observed=stale-ownership
  fi
  decision=apply
  if [ "$changed" = false ]; then decision=skip; observed="$desired"; fi
  binding="$(printf '%s\n' "$target" "$action" "$desired" | sha256sum | awk '{print $1}')"
  jq -cn --arg action "$action" --argjson changed "$changed" --arg binding "$binding" \
    --arg target "$target" --arg observed "$observed" --arg desired "$desired" --arg decision "$decision" --arg consequence "$consequence" \
    '{schema:"yard.resource-action-assessment.v2",action:$action,changed:$changed,binding:$binding,
      steps:[{id:"route",target:$target,observed:$observed,desired:$desired,
        decision:$decision,preconditions:["route device is absent or matches its native ownership fingerprint"],
        verify:"owned route and endpoint converge, or route and ownership marker are absent",consequence:$consequence}]}
      | . + {consequences:[.steps[]|select(.decision != "skip")|.consequence]}'
}

require_no_resource_arguments() {
  local verb="$1"
  shift
  [ "$#" -eq 0 ] || svc_usage_error "'$verb' does not accept additional arguments"
}

require_resource_apply() {
  local expected="$1"
  [ "${SUBYARD_RESOURCE_MODE:-}" = apply ] || die "resource apply mode is required"
  [ "${SUBYARD_RESOURCE_ACTION:-}" = "$expected" ] \
    || die "prepared resource action mismatch (expected '$expected')"
  [ -n "${SUBYARD_OPERATION_ID:-}" ] || die "resource apply operation ID is required"
}

prepare_resource() {
  local verb="$1" changed=false marker
  shift
  require_no_resource_arguments "$verb" "$@"
  case "$verb" in
    up)
      svc_require_yard_running
      require_runtime_settings
      resolve_owner_address
      if device_exists && ! device_is_authorized; then
        refuse_unowned_device
      fi
      refuse_port_collision
      guest_endpoint_ready \
        || die "guest loopback endpoint 127.0.0.1:$HERMES_GUEST_PORT is not listening"
      route_matches || changed=true
      if [ "$changed" = false ]; then
        owner_endpoint_ready || changed=true
      fi
      emit_resource_assessment up "$changed"
      ;;
    down)
      svc_require_yard_running
      marker="$(ownership_marker)" || die 'could not read the Hermes route ownership'
      if device_exists; then
        require_removable_device
        emit_resource_assessment down true
      elif [ -n "$marker" ]; then
        emit_resource_assessment down true
      else
        emit_resource_assessment down false
      fi
      ;;
    is-up|status) emit_resource_assessment "$verb" false ;;
    *) svc_usage_error "unknown Hermes dashboard resource verb '$verb'" ;;
  esac
}

cmd_is_up() {
  guest_endpoint_ready || return 1
  require_runtime_settings
  resolve_owner_address
  route_matches && owner_endpoint_ready
}

sub="${1:-}"
shift || true
case "${SUBYARD_RESOURCE_MODE:-}" in
  prepare)
    [ -n "$sub" ] || svc_usage_error "resource verb is required"
    prepare_resource "$sub" "$@"
    ;;
  verify)
    case "$sub" in up|down) ;; *) die "unsupported Hermes verifier" ;; esac
    prepare_resource "$sub" "$@"
    ;;
  apply)
    case "$sub" in up|is-up|status|down) ;; *) die "unknown Hermes dashboard apply verb '$sub'" ;; esac
    require_no_resource_arguments "$sub" "$@"
    require_resource_apply "$sub"
    if [ "$sub" = is-up ]; then cmd_is_up; exit $?; fi
    if [ -n "${SUBYARD_RESOURCE_STEPS:-}" ] && { [ "$sub" = up ] || [ "$sub" = down ]; }; then
      fresh="$(prepare_resource "$sub")"
      [ "$(jq -r .binding <<<"$fresh")" = "${SUBYARD_RESOURCE_BINDING:-}" ] \
        || die "plan_stale: Hermes route target binding changed"
      jq -en --argjson approved "$SUBYARD_RESOURCE_STEPS" --argjson current "$(jq -c .steps <<<"$fresh")" '
        ($approved|length) == ($current|length) and
        all(range(0; $approved|length); . as $i | $approved[$i] as $a | $current[$i] as $c |
          $a.id == $c.id and $a.target == $c.target and $a.desired == $c.desired and
          (($c.decision == "skip") or ($a.decision == "apply" and $a.observed == $c.observed)))' >/dev/null \
        || die "plan_stale: Hermes route native scope changed"
    fi
    svc_require_yard_running
    case "$sub" in
      up) cmd_up ;;
      status) cmd_status ;;
      down) cmd_down ;;
    esac
    ;;
  '')
    case "$sub" in
      is-up) require_no_resource_arguments is-up "$@"; cmd_is_up ;;
      -h|--help|help|'') printf 'Usage: %s dashboard <up|is-up|status|down>\n' "${PROG:-yard}" ;;
      *) die "typed resource dispatcher required for 'yard dashboard $sub'" ;;
    esac
    ;;
  *) die "unknown resource execution mode '${SUBYARD_RESOURCE_MODE:-}'" ;;
esac
