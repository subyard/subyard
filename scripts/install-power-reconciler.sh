#!/usr/bin/env bash
# install-power-reconciler.sh — install/remove the root-owned host boot power reconciler.
# Internal lifecycle helper; `yard init` installs it and the last `yard teardown` removes it.
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/lib/runtime.sh
. "$SCRIPT_DIR/lib/runtime.sh"
# shellcheck source=scripts/lib/engine-context.sh
. "$SCRIPT_DIR/lib/engine-context.sh"
subyard_require_engine_context
# shellcheck source=scripts/lib/ui.sh
. "$SCRIPT_DIR/lib/ui.sh"
# shellcheck source=scripts/lib/host.sh
. "$SCRIPT_DIR/lib/host.sh"
# shellcheck source=scripts/lib/native-installed-stage.sh
. "$SCRIPT_DIR/lib/native-installed-stage.sh"

LIBEXEC_DIR="${SUBYARD_POWER_LIBEXEC_DIR:-/usr/local/libexec/subyard}"
RECONCILER_PATH="${SUBYARD_POWER_RECONCILER_PATH:-$LIBEXEC_DIR/yard-boot-reconcile}"
ENGINE_SOURCE="${SUBYARD_POWER_ENGINE_SOURCE:-}"
UNIT_PATH="${SUBYARD_POWER_UNIT_PATH:-/etc/systemd/system/subyard-power-reconcile.service}"
UNIT_NAME="$(basename "$UNIT_PATH")"
TEMPLATE="$SCRIPT_DIR/../config/systemd/subyard-power-reconcile.service.in"
# A drop-in beside the unit re-applies the egress table after nftables.service
# loads or flushes the ruleset.
NFT_DROPIN_DIR="$(dirname "$UNIT_PATH")/nftables.service.d"
NFT_DROPIN_PATH="$NFT_DROPIN_DIR/subyard-egress.conf"
NFT_DROPIN_TEMPLATE="$SCRIPT_DIR/../config/systemd/subyard-nftables-egress.conf.in"
# Beside the unit: the watcher that starts VM yards Incus left stopped at a guest reboot.
WATCH_UNIT_PATH="$(dirname "$UNIT_PATH")/subyard-guest-reset-watch.service"
WATCH_UNIT_NAME="$(basename "$WATCH_UNIT_PATH")"
WATCH_TEMPLATE="$SCRIPT_DIR/../config/systemd/subyard-guest-reset-watch.service.in"
# The watcher's restart records; yard status reads them as an incus-admin operator.
WATCH_STATE_DIR="${SUBYARD_GUEST_RESET_STATE_DIR:-/var/lib/subyard-guest-reset}"

action=install
for arg in "$@"; do
  case "$arg" in
    --remove-if-unused) action=remove-if-unused ;;
    --native-fence) action=native-fence ;;
    --guard-only) action="guard-only" ;;
    --prepare-recreation) action="prepare-recreation" ;;
    --print-network-manager-config) action="print-network-manager-config" ;;
    -y|--yes) ;;
    -*) die "unknown option '$arg'" ;;
  esac
done

if [ "$action" = print-network-manager-config ]; then
  # Use only the enclosing operation's approved, noninteractive reader.
  power_nm_print_config
  exit
fi

if [ "$action" = prepare-recreation ]; then
  # Consent is the enclosing release plan. Keep the current runtime intact,
  # but bind the guard before asking for its one safe reboot.
  POWER_NM_GUARD_COMMAND="yard update"
  require_root "preparing the host NetworkManager guard needs root"
  nm_unmanaged_guard_prepare_recreation || die "$POWER_ERROR"
  exit 0
fi

if [ "$action" = guard-only ]; then
  # Update activation: rewrite a released NetworkManager guard, with or without this unit.
  POWER_NM_GUARD_COMMAND="yard update"
  announce "Subyard — migrate the released NetworkManager guard" \
    "Replace the released guard, which replaced the administrator's NetworkManager device lists, with a [device-subyard] section for veths, Incus tap devices and yard bridges." \
    "Refuse without changes if NetworkManager manages a device the administrator's lists mark unmanaged." \
    "Do not reload NetworkManager: reboot the host once afterwards to apply the guard safely."
  proceed_or_die
  require_root "rewriting the host NetworkManager guard needs root"
  nm_unmanaged_guard_migrate
  exit 0
fi

if [ "$action" = install ]; then
  announce "Subyard — install guarded yard boot reconciliation" \
    "Install a root-owned systemd service that restores only yards with desired=running after Incus/network guards are ready." \
    "Keep Incus boot.autostart=false; validate NetworkManager and host default routes before and after every yard start." \
    "Apply the host egress rules of enabled yard isolation (nftables table inet subyard_egress), and again after nftables.service loads or flushes the ruleset." \
    "Run a watcher with Incus that starts a VM yard with desired=running again when Incus leaves it stopped at a guest reboot, at most 3 times in a row."
else
  announce "Subyard — remove unused yard boot reconciliation" \
    "Disable and remove the host boot reconciler only when no managed local yard remains."
fi
proceed_or_die
require_root "installing a host systemd unit and root-owned reconciler needs root"
# shellcheck source=scripts/lib/native-install-custody.sh
. "$SCRIPT_DIR/lib/native-install-custody.sh"
subyard_install_custody host-power "$LIBEXEC_DIR" "$RECONCILER_PATH" "$UNIT_PATH"
if [ "$action" = native-fence ]; then
  [ -n "${SUBYARD_NATIVE_SUCCESSOR:-}" ] || die 'native fence successor is required'
  subyard_install_custody_verify host-power "$LIBEXEC_DIR"
  exit 0
fi

if [ "$action" = remove-if-unused ]; then
  # shellcheck source=scripts/lib/teardown-services.sh
  . "$SCRIPT_DIR/lib/teardown-services.sh"
  teardown_capture_producer power
  [ -n "$SUBYARD_TEARDOWN_SERVICES" ] || die "producer inventory is unavailable"
  [ -x "$RECONCILER_PATH" ] || { [ ! -e "$UNIT_PATH" ] || die "boot reconciler ownership is unavailable"; exit 0; }
  if "$RECONCILER_PATH" _power-reconcile has-managed; then
    ok "managed yards remain — keeping $UNIT_NAME"
    exit 0
  else
    rc=$?
    if [ "$rc" -ne 1 ]; then
      warn "managed-yard inventory failed — retaining $UNIT_NAME fail-closed"
      exit 0
    fi
  fi
  teardown_stop_services
  rmdir "$LIBEXEC_DIR" 2>/dev/null || true
  ok "removed unused $UNIT_NAME"
  exit 0
fi

[ -r "$TEMPLATE" ] || die "systemd template missing: $TEMPLATE"
[ -r "$NFT_DROPIN_TEMPLATE" ] || die "systemd template missing: $NFT_DROPIN_TEMPLATE"
[ -r "$WATCH_TEMPLATE" ] || die "systemd template missing: $WATCH_TEMPLATE"
[ -n "$ENGINE_SOURCE" ] || die "SUBYARD_POWER_ENGINE_SOURCE is required"
[ -f "$ENGINE_SOURCE" ] && [ -x "$ENGINE_SOURCE" ] \
  || die "power engine source must be an executable regular file: $ENGINE_SOURCE"
# Carry the pinned candidate through the operator credential boundary using the
# query's own descriptors; another process's /proc directory may be inaccessible.
exec {publication_root_fd}<"$SCRIPT_DIR/.."
exec {publication_engine_fd}<"$ENGINE_SOURCE"
publication_engine="/proc/self/fd/$publication_engine_fd"
[ -f "$publication_engine" ] && [ -x "$publication_engine" ] \
  || die 'opened power engine must be an executable regular file'
if [ -n "${SUBYARD_NATIVE_ENGINE_SHA256:-}" ]; then
  [[ "$SUBYARD_NATIVE_ENGINE_SHA256" =~ ^[a-f0-9]{64}$ ]] \
    && [ "$(sha256sum "$publication_engine" | cut -d ' ' -f1)" = "$SUBYARD_NATIVE_ENGINE_SHA256" ] \
    || die 'prepared host engine changed before installation'
fi
# Read the protected epoch as its approved operator before copying any runtime.
publication_args=(env "SUBYARD_REPOSITORY_ROOT=/proc/self/fd/$publication_root_fd" "SUBYARD_CONFIG_HOME=${SUBYARD_CONFIG_HOME:?}")
if [ "$(id -u)" = 0 ] && [ "${SUBYARD_USER:-root}" != root ]; then
  publication_args=(runuser -u "$SUBYARD_USER" -- "${publication_args[@]}")
fi
publication_contracts="$("${publication_args[@]}" "$publication_engine" _publication-contracts)"
exec {publication_root_fd}<&-
[[ "$publication_contracts" =~ ^[A-Za-z0-9+/]+={0,2}$ ]] || die 'invalid publication contract snapshot'
install -d -o root -g root -m 0755 "$LIBEXEC_DIR" "$(dirname "$UNIT_PATH")"
engine_changed=1
if [ -f "$RECONCILER_PATH" ] && cmp -s "$publication_engine" "$RECONCILER_PATH"; then
  engine_changed=0
fi
install -o root -g root -m 0755 "$publication_engine" "$RECONCILER_PATH"
exec {publication_engine_fd}<&-
# Before the apply below can fail: a rerun finds the unit current only with it.
nft_dropin="$(sed "s|@SUBYARD_POWER_RECONCILER@|$RECONCILER_PATH|g" "$NFT_DROPIN_TEMPLATE")"
if [ ! -f "$NFT_DROPIN_PATH" ] || [ "$(cat "$NFT_DROPIN_PATH")" != "$nft_dropin" ]; then
  install -d -o root -g root -m 0755 "$NFT_DROPIN_DIR"
  printf '%s\n' "$nft_dropin" | install -o root -g root -m 0644 /dev/stdin "$NFT_DROPIN_PATH"
  ok "installed $NFT_DROPIN_PATH"
fi
# Upgrades can reach this helper without running the new host-network stage.
# Managed starts and teardown must work before the next host reboot.
"$RECONCILER_PATH" _network-lock ensure \
  || die "could not initialize the host network policy lock"
"$RECONCILER_PATH" _network-egress apply \
  || die "could not apply the host egress rules of yard isolation"

tmp="$(mktemp)"
watch_tmp="$(mktemp)"
subyard_result=0
trap 'subyard_result=$?; rm -f "$tmp" "$watch_tmp"; subyard_prepared_installed_finish "$subyard_result"' EXIT
# Snapshot owning declarations into the root-owned units beside their copied engine.
render_unit() { # <template> <output>
  sed "s|@SUBYARD_POWER_RECONCILER@|$RECONCILER_PATH|g" "$1" > "$2"
  printf '\n[Service]\nEnvironment=SUBYARD_PUBLICATION_CONTRACTS=%s\n' "$publication_contracts" >> "$2"
}
render_unit "$TEMPLATE" "$tmp"
render_unit "$WATCH_TEMPLATE" "$watch_tmp"
if [ ! -f "$UNIT_PATH" ] || ! cmp -s "$tmp" "$UNIT_PATH"; then
  install -o root -g root -m 0644 "$tmp" "$UNIT_PATH"
  ok "installed $UNIT_PATH"
else
  ok "$UNIT_NAME already current"
fi
watch_changed=0
if [ ! -f "$WATCH_UNIT_PATH" ] || ! cmp -s "$watch_tmp" "$WATCH_UNIT_PATH"; then
  install -o root -g root -m 0644 "$watch_tmp" "$WATCH_UNIT_PATH"
  watch_changed=1
  ok "installed $WATCH_UNIT_PATH"
fi
install -d -o root -g incus-admin -m 0750 "$WATCH_STATE_DIR"
systemctl daemon-reload
if ! systemctl is-enabled --quiet "$UNIT_NAME"; then
  systemctl enable "$UNIT_NAME" >/dev/null
fi
ok "$UNIT_NAME enabled (it runs on boot; not started during setup)"
if ! systemctl is-enabled --quiet "$WATCH_UNIT_NAME"; then
  systemctl enable "$WATCH_UNIT_NAME" >/dev/null
fi
# The watcher runs while Incus runs; a new engine or unit replaces a running one.
if systemctl is-active --quiet incus.service; then
  if [ "$watch_changed" = 1 ] || [ "$engine_changed" = 1 ]; then
    systemctl restart "$WATCH_UNIT_NAME"
  else
    systemctl start "$WATCH_UNIT_NAME"
  fi
fi
ok "$WATCH_UNIT_NAME enabled (it runs with Incus)"
subyard_install_custody_verify host-power "$LIBEXEC_DIR"
