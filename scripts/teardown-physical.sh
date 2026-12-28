#!/usr/bin/env bash
# Physical teardown boundary; Go owns parsing and policy.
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
# shellcheck source=scripts/lib/ssh-config.sh
. "$SCRIPT_DIR/lib/ssh-config.sh"
# shellcheck disable=SC2034 # read by lib-power.sh diagnostics
POWER_NM_GUARD_COMMAND="yard teardown"

# The same physical owner handles the aggregate full-cleanup phases. Parsing,
# exact inventory and the single authorization stay at the prepared boundary.
case "${1:-apply}" in
  apply) [ "$#" = 0 ] || shift ;;
  --yes) ;;
  prepare-lock)
    require_root "initializing the approved host coordination lock requires root"
    exec "${SUBYARD_DISPATCHER_PATH:?}" _network-lock ensure ;;
  check-sessions)
    teardown_guard guard-all "$INCUS_PROJECT"
    PROJ=(--project "$INCUS_PROJECT"); have_incus=0
    ! command -v incus >/dev/null 2>&1 || have_incus=1
    # shellcheck source=scripts/lib/teardown-session.sh
    . "$SCRIPT_DIR/lib/teardown-session.sh"
    teardown_session_guard "$YARD_INSTANCE_NAME"
    exit 0 ;;
  check-profiles)
    require_root "conditionally inspecting approved private owner metadata requires root"
    exec "${SUBYARD_DISPATCHER_PATH:?}" _teardown-guard check-profiles "$SCRIPT_DIR/.." ;;
  remove-shared)
    require_root "retiring approved shared host resources requires root"
    removed_bridges="$(teardown_guard remove-shared)" || exit "$?"
    while IFS= read -r removed_bridge; do
      [ -n "$removed_bridge" ] || continue
      ufw_yard_rules_remove "$removed_bridge" || die "approved bridge firewall cleanup failed"
    done <<< "$removed_bridges"
    nm_unmanaged_guard_reconcile
    exit 0 ;;
  converge-egress)
    # After the yards are removed and outside their network lock: the host
    # egress table follows the remaining host policy.
    require_root "converging the host egress rules of yard isolation requires root"
    exec "${SUBYARD_DISPATCHER_PATH:?}" _network-egress apply ;;
  remove-files)
    if teardown_guard files-need-root; then
      require_root "removing approved private installation roots requires root"
    fi
    exec "${SUBYARD_DISPATCHER_PATH:?}" _teardown-guard remove-files ;;
  stop-services)
    # shellcheck source=scripts/lib/teardown-services.sh
    . "$SCRIPT_DIR/lib/teardown-services.sh"
    teardown_stop_services
    exit 0 ;;
  *) die "invalid prepared teardown phase" ;;
esac

OPERATOR_USER="${SUBYARD_USER:-${SUDO_USER:-${USER:-root}}}"
OPERATOR_GROUP="$(id -gn "$OPERATOR_USER" 2>/dev/null || printf '%s\n' "$OPERATOR_USER")"

INCUS_PROJECT="${INCUS_PROJECT:-subyard}"
YARD_INSTANCE_NAME="${YARD_INSTANCE_NAME:-yard}"
SRV_POOL="${SRV_POOL:-default}"
SRV_VOLUME="${SRV_VOLUME:-yard-srv}"
STORAGE_POOL="${STORAGE_POOL:-$SRV_POOL}"
BRIDGE="${INCUS_BRIDGE:-${INCUS_NETWORK:-incusbr0}}"

YARD_SNIP="$(ssh_yard_snippet_name "${YARD_NAME:-}")"
YARD_STATE_DIR="${SUBYARD_STATE_DIR:-$SUBYARD_CONFIG_HOME/projects}"
YARD_SPACE_CACHE="$SUBYARD_HOME/space${YARD_NAME:+-$YARD_NAME}.cache"

KEEP_DATA="${SUBYARD_TEARDOWN_KEEP_DATA:-}"
case "$KEEP_DATA" in 0 | 1) ;; *) die "prepared teardown mode is required" ;; esac
KEEP_SHARED="${SUBYARD_TEARDOWN_KEEP_SHARED:-}"
case "$KEEP_SHARED" in 0 | 1) ;; *) die "prepared shared-infrastructure mode is required" ;; esac
subyard_home_validate_root "$SUBYARD_HOME" \
  || die "refusing unsafe Subyard data root: $SUBYARD_HOME"
SUBYARD_HOME="$SUBYARD_VALIDATED_HOME"
[ "$INCUS_PROJECT" != default ] || die "teardown requires a dedicated project"
teardown_guard validate || exit 1
approved_names() { teardown_guard list "$1"; }
guard_resource() { teardown_guard guard "$1" "$2" "$INCUS_PROJECT" "${3:-}" || exit 1; }
require_root "removing the NetworkManager guard, ufw rules, and the Incus storage data needs root"

if command -v incus >/dev/null 2>&1 && ! incus info >/dev/null 2>&1; then
  die "incus is installed but its daemon is unreachable — start or repair incusd before teardown (a down daemon must not be treated as 'nothing to remove'; see incident #33)"
fi

have_incus=0
! command -v incus >/dev/null 2>&1 || have_incus=1
PROJ=(--project "$INCUS_PROJECT")
bridge_gone=0; pool_gone=0
[ "$have_incus" = 1 ] || { bridge_gone=1; pool_gone=1; }

teardown_guard guard-all "$INCUS_PROJECT" || exit 1
teardown_guard guard-artifacts || exit 75
# shellcheck source=scripts/lib/teardown-session.sh
. "$SCRIPT_DIR/lib/teardown-session.sh"
teardown_session_guard "$YARD_INSTANCE_NAME"
if [ "${SUBYARD_TEARDOWN_FULL:-0}" != 1 ]; then
  # shellcheck source=scripts/lib/teardown-services.sh
  . "$SCRIPT_DIR/lib/teardown-services.sh"
  teardown_stop_services
fi
# Owner services never ran guest work in a guest that init never provisioned;
# their removal does only its host-side cleanup there.
if [ "$have_incus" = 1 ] && power_guest_never_provisioned "$INCUS_PROJECT" "$YARD_INSTANCE_NAME"; then
  export SUBYARD_GUEST_NEVER_PROVISIONED=1
fi
teardown_remove_profiles

echo "Instance:"
project_exists=0
if [ "$have_incus" = 1 ] && incus_has_object project /1.0/projects "$INCUS_PROJECT"; then project_exists=1; fi
if [ "$project_exists" = 1 ]; then
  while IFS= read -r inst; do
    [ -n "$inst" ] || continue
    guard_resource instance "$inst"
    # A living instance keeps its SSH access, yard state and data.
    reason="$(incus delete -f "$inst" "${PROJ[@]}" 2>&1)" \
      || die "could not delete instance '$inst' in project '$INCUS_PROJECT': ${reason:-Incus gave no reason}"
    ok "deleted instance '$inst'"
  done < <(approved_names instance)
  ok "no instances left in '$INCUS_PROJECT'"
else
  ok "Incus not installed or project '$INCUS_PROJECT' absent — nothing to delete"
fi

if [ "$KEEP_DATA" = 0 ]; then
  echo "Project + volume:"
  if [ "$project_exists" = 1 ]; then
    while IFS=$'\t' read -r approved_pool approved_volume; do
      [ -n "$approved_volume" ] || continue
      guard_resource volume "$approved_volume" "$approved_pool"
      incus storage volume delete "$approved_pool" "$approved_volume" "${PROJ[@]}" >/dev/null 2>&1 \
        && ok "deleted approved volume '$approved_volume'" || die "approved volume removal failed"
    done < <(teardown_guard volumes)
    if incus_project_has_isolated_images "$INCUS_PROJECT"; then
      while IFS= read -r fp; do
        [ -n "$fp" ] || continue
        guard_resource image "$fp"
        incus image delete "$fp" "${PROJ[@]}" >/dev/null 2>&1 \
          && ok "deleted cached image ${fp:0:12}" || true
      done < <(approved_names image)
    else
      ok "kept images shared from the default project"
    fi
    while IFS= read -r prof; do
      [ -n "$prof" ] && [ "$prof" != default ] || continue
      guard_resource profile "$prof"
      incus profile delete "$prof" "${PROJ[@]}" >/dev/null 2>&1 && ok "deleted profile '$prof'" || true
    done < <(approved_names profile)
    # Incus deletes the default profile with its project. Until then its devices
    # stay: the network policy of a project that Incus keeps needs its NIC.
    if approved_names profile | grep -x >/dev/null default; then
      guard_resource profile default
    fi
    guard_resource project "$INCUS_PROJECT"
    if reason="$(incus project delete "$INCUS_PROJECT" 2>&1)"; then
      ok "deleted project '$INCUS_PROJECT'"
    else
      die "could not delete project '$INCUS_PROJECT': ${reason:-Incus gave no reason} (inspect: sudo incus project show $INCUS_PROJECT)"
    fi
  else
    ok "project '$INCUS_PROJECT' absent"
  fi

  echo "Bridge + storage pool:"
  if [ "$have_incus" = 1 ]; then
    # A stop here is safe: a rerun still plans the bridge and the pool.
    [ "$KEEP_SHARED" = 1 ] || others="$(incus list --all-projects --format json | jq -r 'map(.name)[]')" \
      || incus_unread 'the remaining Incus instances'
    if [ "$KEEP_SHARED" = 1 ]; then
      warn "other registered local yards exist — keeping shared bridge '$BRIDGE' and pool '$STORAGE_POOL'"
    elif [ -n "$others" ]; then
      warn "other Incus instances exist — keeping shared bridge '$BRIDGE' and pool '$STORAGE_POOL':"
      printf '%s\n' "$others" | sed 's/^/      - /'
    else
      removed_bridges="$(teardown_guard remove-shared --selected)" || exit "$?"
      while IFS= read -r removed_bridge; do
        [ "$removed_bridge" != "$BRIDGE" ] || bridge_gone=1
      done <<< "$removed_bridges"
      # Never stop between the bridge and its firewall rules: a rerun no longer plans a deleted bridge.
      pool_rc=0; incus_lists /1.0/storage-pools "$STORAGE_POOL" || pool_rc=$?
      case "$pool_rc" in
        1) pool_gone=1 ;;
        2) warn "could not read whether storage pool '$STORAGE_POOL' is gone — keeping the data root" ;;
      esac
    fi
  fi
fi

if command -v ufw >/dev/null 2>&1 && [ "$bridge_gone" = 1 ]; then
  ufw_yard_rules_remove "$BRIDGE" || die "approved bridge firewall cleanup failed"
  ok "removed Subyard ufw rules for '$BRIDGE' (if any)"
elif command -v ufw >/dev/null 2>&1; then
  ok "kept ufw rules for '$BRIDGE' (bridge still exists — shared with other yards)"
fi
sshdir="$SUBYARD_OPERATOR_HOME/.ssh"
snip="$sshdir/$YARD_SNIP"; cfg="$sshdir/config"
# The pinned guard unlinks the approved snippet with the operator's filesystem
# credentials. The engine may be pinned through a root process's /proc/PID/fd,
# which the operator cannot reopen, so only the config rewrite runs via sudo.
teardown_guard remove-artifact-as "$OPERATOR_USER" "$snip" || exit 75
# shellcheck disable=SC2016
{
  declare -f ssh_config_remove_exact &&
    printf '%s\n' 'set -e' 'ssh_config_remove_exact "$1" "$2"'
} | sudo -n -u "$OPERATOR_USER" -- bash -s -- "$cfg" "Include $YARD_SNIP" \
  || die "could not remove this yard's operator SSH config"
ok "removed ~/.ssh/$YARD_SNIP (if present)"
ok "removed 'Include $YARD_SNIP' from ~/.ssh/config (if present)"
known="$SUBYARD_HOME/ssh/known_hosts"
if [ "${SUBYARD_TEARDOWN_FULL:-0}" != 1 ] && [ -f "$known" ] && [ -n "${SSH_PORT:-}" ]; then
  ssh_known_host_remove "$known" "[127.0.0.1]:$SSH_PORT" "$OPERATOR_USER" "$OPERATOR_GROUP" \
    || die "could not clear this yard's SSH host-key entry"
  ok "cleared this yard's host-key entry ([127.0.0.1]:$SSH_PORT) from known_hosts"
fi
state_cleanup="$(subyard_state_remove_canonical \
  "$YARD_STATE_DIR" "$SUBYARD_CONFIG_HOME" "${YARD_NAME:-}")" \
  || { state_status=$?; [ "$state_status" != 75 ] || exit 75; die "refusing unsafe yard state path: $YARD_STATE_DIR"; }
case "$state_cleanup" in
  removed) ok "removed yard state $YARD_STATE_DIR" ;;
  absent) ok "yard state already absent: $YARD_STATE_DIR" ;;
  preserved) warn "kept non-canonical yard state path: $YARD_STATE_DIR" ;;
  *) die "unexpected yard state cleanup result" ;;
esac
if [ "${SUBYARD_TEARDOWN_RESET_CONFIG:-0}" = 1 ]; then
  : # The Go configuration boundary retains its captured directory until physical verification.
elif [ -n "${YARD_NAME:-}" ]; then
  rmdir "$SUBYARD_CONFIG_HOME/yards/$YARD_NAME" 2>/dev/null || true
  rmdir "$SUBYARD_CONFIG_HOME/yards" 2>/dev/null || true
else
  rmdir --ignore-fail-on-non-empty "$SUBYARD_CONFIG_HOME" 2>/dev/null || true
fi
for cache in "$YARD_SPACE_CACHE" "$YARD_SPACE_CACHE.lock" "$YARD_SPACE_CACHE.tmp"; do
  teardown_guard remove-artifact "$cache" || exit 75
done
subyard_remove_unused_docker_mask "$SUBYARD_HOME/docker-apparmor-disabled" "$have_incus" || exit "$?"
if [ "$KEEP_DATA" = 1 ]; then
  ok "kept data: $STORAGE_PATH (and $SUBYARD_HOME)"
elif [ "$pool_gone" = 1 ]; then
  data_home_removed="$(subyard_home_remove_if_empty "$SUBYARD_HOME")" \
    || die "refusing to remove unsafe Subyard data root: $SUBYARD_HOME"
  case "$data_home_removed" in
    removed) ok "removed empty Subyard data root $SUBYARD_HOME" ;;
    absent) ok "Subyard data root already absent: $SUBYARD_HOME" ;;
    retained) ok "kept non-empty Subyard data root $SUBYARD_HOME; teardown only removes selected-yard state" ;;
    *) die "unexpected Subyard data-root cleanup result" ;;
  esac
else
  warn "kept $STORAGE_PATH and shared $SUBYARD_HOME/{ssh,logs} — the storage pool is not proven gone"
fi

if [ "$KEEP_DATA" = 0 ]; then
  echo "NetworkManager guard:"
  nm_unmanaged_guard_reconcile \
    || warn "kept the NetworkManager guard because surviving Incus bridges could not be verified"
fi

echo
trap - EXIT
if [ "${SUBYARD_TEARDOWN_RESET_CONFIG:-0}" = 1 ]; then
  ok "Yard runtime cleanup applied; verification and local settings cleanup follow."
elif [ "$KEEP_DATA" = 1 ]; then
  ok "Subyard teardown done (data kept)."
else
  ok "Subyard teardown done."
fi
