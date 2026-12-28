#!/usr/bin/env bash
# 02-create-project.sh — Phase 1: create the restricted Incus project.
# Operator (incus-admin, no sudo). Idempotent.
# Config: config/incus.project.env — INCUS_PROJECT, RESTRICTED_DISK_PATHS (see config/host.env).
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
# shellcheck source=scripts/lib-vm-page-reporting.sh
. "$SCRIPT_DIR/lib-vm-page-reporting.sh"
# shellcheck source=scripts/lib/project-config.sh
. "$SCRIPT_DIR/lib/project-config.sh"

INCUS_PROJECT="${INCUS_PROJECT:-subyard}"
RESTRICTED_DISK_PATHS="${RESTRICTED_DISK_PATHS:-}"
ROOT_POOL="${ROOT_POOL:-${SRV_POOL:-default}}"
INCUS_NETWORK="${INCUS_NETWORK:-${INCUS_BRIDGE:-incusbr0}}"

# --- preconditions -----------------------------------------------------------
incus_preflight
if vm_page_reporting_required; then
  [ "${YARD_KIND:-}" = vm ] || die "VM_FREE_PAGE_REPORTING requires YARD_KIND=vm"
fi
if [ "${YARD_KIND:-}" = vm ] && incus_has_object project /1.0/projects "$INCUS_PROJECT"; then
  vm_page_reporting_check_profile "$INCUS_PROJECT" \
    || die "VM profile has raw QEMU configuration"
fi


project_policy_summary="Apply the restricted policy: nesting allow, host disks/unix-char/proxy allowed (disk sources kept under '$RESTRICTED_DISK_PATHS' by tooling, not Incus policy — needed for idmapped 'shift' mounts)."
if [ "${YARD_KIND:-}" = vm ]; then
  project_policy_summary+=" Permit low-level VM configuration in this project so the owner can set its fixed QEMU device policy: no emulated display, and Free Page Reporting on the existing QEMU balloon when enabled."
fi
announce_confirm "Subyard Phase 1 — create restricted Incus project" \
  "Create Incus project '$INCUS_PROJECT' (if absent)." \
  "$project_policy_summary" \
  "Reversible: 'incus project delete $INCUS_PROJECT' removes it."

# --- 1. create project (idempotent) ------------------------------------------
echo "Project:"
operator_uid="$(id -u "${SUBYARD_USER:-$(id -un)}")"
subyard_project_owner_config "$operator_uid"
if incus_has_object project /1.0/projects "$INCUS_PROJECT"; then
  ok "project '$INCUS_PROJECT' exists"
else
  # The ownership comes with the project: init refuses a project without it as not its own.
  owner_flags=()
  for entry in "${SUBYARD_PROJECT_OWNER_CONFIG[@]}"; do owner_flags+=(-c "$entry"); done
  env INCUS_PROJECT=default incus project create "$INCUS_PROJECT" "${owner_flags[@]}" </dev/null >/dev/null
  ok "created project '$INCUS_PROJECT'"
fi

# Persist the exact installation boundary while the project may still be
# partial. Full teardown must not infer these roots from a project's name.
existing_installation="$(incus project get "$INCUS_PROJECT" user.subyard.installation)"
[ -n "$existing_installation" ] \
  || die "existing project has no proven installation ownership; preserve its workloads and run yard init again to assess its registration"
{ [ "$existing_installation" = 1 ] || [ "$existing_installation" = adopted-v1 ]; } \
  && [ "$(incus project get "$INCUS_PROJECT" user.subyard.operator_uid)" = "$operator_uid" ] \
  && [ "$(incus project get "$INCUS_PROJECT" user.subyard.data_home)" = "$SUBYARD_HOME" ] \
  && [ "$(incus project get "$INCUS_PROJECT" user.subyard.config_home)" = "$SUBYARD_CONFIG_HOME" ] \
  || die "project belongs to another or unknown installation"
if [ "$existing_installation" = adopted-v1 ]; then
  [ -n "$(incus project get "$INCUS_PROJECT" user.subyard.adopted_uuid)" ] \
    || die "project has incomplete adopted ownership"
  SUBYARD_PROJECT_OWNER_CONFIG[0]=user.subyard.installation=adopted-v1
fi
incus project set "$INCUS_PROJECT" "${SUBYARD_PROJECT_OWNER_CONFIG[@]}" </dev/null


# --- 2. apply restricted.* policy --------------------------------------------
# restricted=true keeps sensitive features off; re-enable only what the yard needs.
echo "Restricted policy:"
set_key() {
  incus project set "$INCUS_PROJECT" "$1" "$2" </dev/null
  ok "$1=$2"
}
subyard_project_policy_config
for entry in "${SUBYARD_PROJECT_POLICY_HEAD[@]}"; do
  set_key "${entry%%=*}" "${entry#*=}"
done
# No Incus source-path allowlist: a restricted disk path forbids `shift` (idmapped
# mounts), which the host mounts need. Tooling keeps sources under $RESTRICTED_DISK_PATHS.
disk_paths="$(incus project get "$INCUS_PROJECT" restricted.devices.disk.paths)" \
  || incus_unread 'the disk path policy of the project'
if [ -n "$disk_paths" ]; then
  incus project unset "$INCUS_PROJECT" restricted.devices.disk.paths
  ok "restricted.devices.disk.paths unset (was set; blocks shift)"
else
  ok "restricted.devices.disk.paths empty (any source; shift works)"
fi
for entry in "${SUBYARD_PROJECT_POLICY_TAIL[@]}"; do
  set_key "${entry%%=*}" "${entry#*=}"
done

# --- 3. seed the project's default profile (root disk + nic) -----------------
# restricted.devices.nic defaults to "managed", so a managed bridge ('$INCUS_NETWORK') is allowed.
echo "Default profile (root + nic):"
if incus_has_device profile default "$INCUS_PROJECT" root; then
  ok "root disk already on default profile"
else
  incus profile device add default root disk pool="$ROOT_POOL" path=/ --project "$INCUS_PROJECT" >/dev/null
  ok "added root disk (pool '$ROOT_POOL')"
fi
if incus_has_device profile default "$INCUS_PROJECT" eth0; then
  ok "eth0 nic already on default profile"
else
  incus profile device add default eth0 nic network="$INCUS_NETWORK" --project "$INCUS_PROJECT" >/dev/null
  ok "added eth0 nic (network '$INCUS_NETWORK')"
fi

# --- summary -----------------------------------------------------------------
echo
ok "Phase 1 step 2 done."
cat <<MSG

Verify:
  incus project list
  incus project show $INCUS_PROJECT   # expect the restricted.* keys above

Next:
  - Phase 2: scripts/03-create-subyard.sh (instance + /srv volume + /dev/kvm + host mounts)
MSG
