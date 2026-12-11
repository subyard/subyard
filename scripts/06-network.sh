#!/usr/bin/env bash
# 06-network.sh — host networking safety for the yard. ALWAYS: keep NetworkManager off
# the Incus bridge + veth/tap devices (else NM DHCPs a yard veth and installs a rogue
# default route that BREAKS the host's internet). WHEN ufw is active: also open the
# bridge narrowly — DHCP (udp/67) + DNS (53) inbound + route in/out — since ufw's
# 'deny incoming' blocks the yard's dnsmasq and host Docker's FORWARD DROP blocks egress.
# With yard isolation enabled: replace the host egress table that denies the bridge the
# host and LAN/special-use addresses.
# No host services exposed. Root; idempotent.
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/lib/runtime.sh
. "$SCRIPT_DIR/lib/runtime.sh"
# shellcheck source=scripts/lib/engine-context.sh
. "$SCRIPT_DIR/lib/engine-context.sh"
subyard_require_engine_context
# shellcheck source=scripts/lib/ui.sh
. "$SCRIPT_DIR/lib/ui.sh"
# shellcheck source=scripts/lib-power.sh
. "$SCRIPT_DIR/lib-power.sh"
# shellcheck source=scripts/lib/host.sh
. "$SCRIPT_DIR/lib/host.sh"

BRIDGE="${INCUS_BRIDGE:-${INCUS_NETWORK:-incusbr0}}"
mode=apply
APPROVED_OPERATOR_UID=
for arg in "$@"; do
  case "$arg" in
    --check) mode=check ;;
    --verify) mode=verify ;;
    --operator-uid=*) APPROVED_OPERATOR_UID="${arg#--operator-uid=}" ;;
    # yard update applies this stage for its disk-tmp policy; its next steps name the update.
    --from-update) POWER_NM_GUARD_COMMAND="yard update" ;;
  esac
done

ufw_active=0
command -v ufw >/dev/null 2>&1 && systemctl is-active --quiet ufw 2>/dev/null && ufw_active=1

if [ "$mode" != apply ]; then
  # Planning must not use a cached sudo authorization from an outer operation.
  [ "$mode" != check ] || export SUBYARD_SUDO_PREAUTHORIZED=0
  [ -n "${SUBYARD_DISPATCHER_PATH:-}" ] && [ -x "$SUBYARD_DISPATCHER_PATH" ] || exit 1
  "$SUBYARD_DISPATCHER_PATH" _network-lock check >/dev/null 2>&1 || exit 1
  # Read back already approved root UFW effects without granting persistent
  # file access. Planning never escalates, and lock access must work first.
  if [ "$mode" = verify ] && [ "$ufw_active" = 1 ] \
    && [ ! -r "${SUBYARD_UFW_RULES_FILE:-/etc/ufw/user.rules}" ] \
    && [ "$(id -u)" -ne 0 ]; then
    [ "${SUBYARD_SUDO_PREAUTHORIZED:-0}" = 1 ] || exit 1
    require_root "read back the approved persisted UFW rules"
  fi
  command -v incus >/dev/null 2>&1 && incus info >/dev/null 2>&1 || exit 1
  # Isolated yard bridges need the current host egress rules (yard isolation only).
  "$SUBYARD_DISPATCHER_PATH" _network-egress check "$BRIDGE" >/dev/null 2>&1 || exit 1
  power_host_safe "$BRIDGE" || exit 1
  # A released guard, a missing bridge or a guard NetworkManager has not read is drift for the apply below.
  nm_guard_file_current "$NM_GUARD_CONF" "$BRIDGE" || exit 1
  [ "$ufw_active" = 0 ] || ufw_yard_rules_present "$BRIDGE" || exit 1
  instance_exists=0
  incus info "$YARD_INSTANCE_NAME" --project "$INCUS_PROJECT" >/dev/null 2>&1 && instance_exists=1
  [ "$mode" != verify ] || [ "$instance_exists" = 1 ] || exit 0
  [ "$instance_exists" = 1 ] || exit 1
  instance_state="$(power_state "$INCUS_PROJECT" "$YARD_INSTANCE_NAME")"
  # Desired power is restored by init's finalizer. A stopped instance is already safe for this
  # stage: network convergence owns the host NM/UFW/route guards, not physical lifecycle state.
  # A live instance still has to expose an address before the network stage can be considered ready.
  case "$instance_state" in
    STOPPED) exit 0 ;;
    RUNNING) ;;
    *) exit 1 ;;
  esac
  if [ "$mode" = verify ]; then
    address_attempts="${SUBYARD_NETWORK_ADDRESS_ATTEMPTS:-60}"
    case "$address_attempts" in
      '' | *[!0-9]*) exit 1 ;;
    esac
    [ "$address_attempts" -ge 1 ] || exit 1
    address_attempt=1
    while [ "$address_attempt" -le "$address_attempts" ]; do
      [ -z "$(incus_instance_columns "$INCUS_PROJECT" "$YARD_INSTANCE_NAME" 4)" ] \
        || exit 0
      [ "$address_attempt" -eq "$address_attempts" ] || sleep 1
      address_attempt=$((address_attempt + 1))
    done
    exit 1
  fi
  [ -n "$(incus_instance_columns "$INCUS_PROJECT" "$YARD_INSTANCE_NAME" 4)" ]
  exit
fi

ann=("Keep NetworkManager off '$BRIDGE' + veth*/tap* — prevents a rogue DHCP default route that breaks host internet.")
ann+=("When yard isolation is enabled: drop traffic from '$BRIDGE' to the host (except gateway DNS/DHCP and saved profile services) and to LAN/special-use addresses (except saved profile services), including open connections (nftables table inet subyard_egress).")
title="Subyard — host networking guard ($BRIDGE)"
why="the NetworkManager guard writes a host config file"
if [ "$ufw_active" = 1 ]; then
  title="Subyard — host networking guard + ufw rules ($BRIDGE)"
  why="the NetworkManager guard + ufw rules change host networking"
  ann+=("ufw is active: also open '$BRIDGE' inbound DHCP (udp/67) + DNS (53) and route in/out, so the yard has network.")
  ann+=("Interface-scoped; no IPs/subnets; no host services exposed.")
else
  ann+=("ufw is not active — only the NetworkManager guard is applied.")
fi
announce "$title" "${ann[@]}"
proceed_or_die
operator_user="${SUBYARD_USER:-${SUDO_USER:-${USER:-root}}}"
operator_uid="$(id -u "$operator_user")"
[ -z "$APPROVED_OPERATOR_UID" ] || [ "$operator_uid" = "$APPROVED_OPERATOR_UID" ] \
  || die "operator numeric identity differs from the approved network stage"
require_root "$why"
[ -n "${SUBYARD_DISPATCHER_PATH:-}" ] && [ -x "$SUBYARD_DISPATCHER_PATH" ] \
  || die "current yard engine is required to initialize the network policy lock"
[ "$(id -u "$operator_user")" = "$operator_uid" ] \
  || die "operator numeric identity changed before the network access grant"
lock_arguments=(ensure)
if [ -n "$APPROVED_OPERATOR_UID" ]; then
  lock_arguments+=("$APPROVED_OPERATOR_UID")
  # A host from an older release may not have the tools behind the operator grant.
  if [ ! -x /usr/bin/setfacl ] || [ ! -x /usr/bin/getfacl ]; then
    DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends acl \
      || die "POSIX ACL tools could not be installed"
  fi
fi
"$SUBYARD_DISPATCHER_PATH" _network-lock "${lock_arguments[@]}" \
  || die "could not initialize the host network policy lock"
"$SUBYARD_DISPATCHER_PATH" _network-lock check \
  || die "host network policy lock did not match the required ownership and mode after initialization"
"$SUBYARD_DISPATCHER_PATH" _network-egress apply "$BRIDGE" \
  || die "could not apply the host egress rules of yard isolation"

# Always: stop NetworkManager hijacking the host's internet via a yard veth.
echo "NetworkManager guard:"
nm_unmanaged_guard "$BRIDGE"

if [ "$ufw_active" = 1 ]; then
  echo "ufw rules for $BRIDGE (idempotent — re-adds print 'Skipping adding existing rule'):"
  ufw allow in on "$BRIDGE" to any port 67 proto udp
  ufw allow in on "$BRIDGE" to any port 53
  ufw route allow in on "$BRIDGE"
  ufw route allow out on "$BRIDGE"
  # UFW is root-only and its rule files default to 0640 root:root. incus-admin is already
  # root-equivalent; grant it read-only access so future init plans can prove convergence
  # without prompting for sudo or trusting a separate "done" marker.
  ufw_rules_set_probe_access enable \
    || die "could not make UFW rule state readable by incus-admin"
  ufw_yard_rules_present "$BRIDGE" \
    || die "UFW rules for '$BRIDGE' did not match the required DHCP/DNS/route policy after apply"
  ok "verified persisted UFW rules for $BRIDGE"
else
  ok "ufw inactive — Incus manages the bridge firewall; skipped ufw rules"
fi

echo
ok "Host networking done."
cat <<MSG

Verify:
  ip route show default          # only your real gateway — no veth default route
  incus exec yard --project subyard -- curl -4 -sS --max-time 8 -o /dev/null -w 'egress http=%{http_code}\n' https://deb.debian.org/
MSG
