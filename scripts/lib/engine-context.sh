#!/usr/bin/env bash
# Typed context boundary between the Go engine and physical Shell adapters.

[ -n "${SUBYARD_ENGINE_CONTEXT_SOURCED:-}" ] && return 0
SUBYARD_ENGINE_CONTEXT_SOURCED=1

subyard_context_error() {
  printf 'subyard adapter: %s\n' "$*" >&2
  exit 2
}

subyard_require_engine_context() {
  [ "${SUBYARD_ENGINE_CONTEXT:-}" = 1 ] \
    || subyard_context_error "prepared engine context required"
  [ "${SUBYARD_ENGINE_CONTEXT_SCHEMA:-}" = 1 ] \
    || subyard_context_error "unsupported engine context schema"

  local name
  SUBYARD_PROFILE_GUEST_ENVIRONMENT_HOOKS="${SUBYARD_PROFILE_GUEST_ENVIRONMENT_HOOKS:-}"
  for name in SUBYARD_OPERATOR_HOME SUBYARD_CONFIG_DIR SUBYARD_CONFIG_HOME SUBYARD_HOME \
    STORAGE_PATH HOST_BASE RESTRICTED_DISK_PATHS ACCESS_KIND YARD_KIND YARD_INSTANCE_NAME \
    INCUS_PROJECT INCUS_BRIDGE SSH_HOST DEV_USER DEV_UID DEV_SUDO FORWARD_SSH_AGENT \
    NESTED_E2E_VMS SUBYARD_PROFILE_GUEST_ENVIRONMENT_HOOKS; do
    [ -n "${!name+x}" ] || subyard_context_error "engine context is missing $name"
  done
  # 0 and 1 are deprecated aliases of no and yes.
  case "$DEV_SUDO" in 0) DEV_SUDO=no ;; 1) DEV_SUDO=yes ;; esac
}

subyard_apply_profile_guest_environment_hooks() {
  local profile_root="$1" instance="$2" project="$3" dev_user="$4" hook_list="$5" hook
  [ "$#" -eq 5 ] || return 2
  [ -n "$hook_list" ] || return 0
  while IFS= read -r hook; do
    [ -n "$hook" ] || continue
    case "$hook" in "$profile_root"/*) ;; *)
      printf 'subyard adapter: invalid profile guest environment hook\n' >&2
      return 1
      ;;
    esac
    [ -f "$hook" ] && [ ! -L "$hook" ] && [ -x "$hook" ] || {
      printf 'subyard adapter: profile guest environment hook is unavailable\n' >&2
      return 1
    }
    incus exec "$instance" --project "$project" -- sh -eu -s -- ensure "$dev_user" < "$hook" || {
      printf 'subyard adapter: could not configure a profile guest environment\n' >&2
      return 1
    }
  done <<< "$hook_list"
}

# Sets SUBYARD_GUEST_WORK, the prefix for a long or package-changing command in the
# yard: stopping its incus exec stops all of the work, not only one process.
subyard_guest_work_prefix() {
  local text
  text="$(cat -- "${BASH_SOURCE[0]%/*}/guest-work.sh")" || return
  # shellcheck disable=SC2034 # used by the callers
  SUBYARD_GUEST_WORK=(bash -c "$text" subyard-guest-work)
}

path_is_broad_host_root() {
  local path="$1" operator_home="${SUBYARD_OPERATOR_HOME:-}"
  case "$path" in
    / | /boot | /dev | /etc | /home | /opt | /proc | /root | /run | /srv | /sys | /usr | /var)
      return 0
      ;;
  esac
  [ -n "$operator_home" ] && [ "$path" = "$operator_home" ]
}

subyard_elevated_context() {
  local name root_home
  root_home="$(getent passwd root 2>/dev/null | cut -d: -f6 || true)"
  [ -n "$root_home" ] || root_home=/root
  SUBYARD_ELEVATED_ENV=(
    "HOME=$root_home"
    "SUBYARD_ELEVATED=1"
    "SUBYARD_ENGINE_CONTEXT=1"
    "SUBYARD_ENGINE_CONTEXT_SCHEMA=1"
  )
  for name in \
    ASSUME_YES PROG YARD_ENGINE YARD_VERSION SUBYARD_INSTALLATION_CONTEXT \
    SUBYARD_USER SUBYARD_OPERATOR_HOME SUBYARD_CONFIG_DIR SUBYARD_CONFIG_HOME SUBYARD_HOME \
    SUBYARD_CONFIG_SHARED_DIR SUBYARD_CONFIG_HOST_DIR SUBYARD_CONFIG_YARD_DIR \
    SUBYARD_CONFIG_GENERATED_DIR \
    SUBYARD_STATE_DIR SUBYARD_YARD SUBYARD_YARD_EXPLICIT SUBYARD_DISPATCHER_PATH \
    SUBYARD_SUDO_PREAUTHORIZED \
    SUBYARD_POWER_ENGINE_SOURCE SUBYARD_POWER_LIBEXEC_DIR SUBYARD_POWER_RECONCILER_PATH \
    SUBYARD_POWER_UNIT_PATH SUBYARD_POWER_DESIRED SUBYARD_TEARDOWN_KEEP_DATA SUBYARD_TEARDOWN_RESET_CONFIG \
    SUBYARD_NATIVE_EXPECTED SUBYARD_NATIVE_EXPECTED_VECTOR SUBYARD_NATIVE_GENERATION SUBYARD_NATIVE_SUCCESSOR SUBYARD_NATIVE_INSTALLED_BEFORE SUBYARD_NATIVE_ENGINE_SHA256 \
    SUBYARD_NATIVE_OWNER_STDIN SUBYARD_OWNER_LOCK_ROOT \
    SUBYARD_PREPARED_INSTALLED_STAGE SUBYARD_PREPARED_INSTALLED_BINDING SUBYARD_PREPARED_INSTALLED_RECIPE \
    SUBYARD_PREPARED_INSTALLED_OWNER SUBYARD_PREPARED_INSTALLED_CLEANUP SUBYARD_GUEST_RUNTIME_FACTS \
    SUBYARD_TEST_VMS_SINK_ENGINE_SOURCE SUBYARD_TEST_VMS_SINK_LIBEXEC_DIR \
    SUBYARD_TEST_VMS_SINK_PATH SUBYARD_TEST_VMS_SINK_SERVICE_PATH \
    SUBYARD_TEST_VMS_SINK_TIMER_PATH \
    SUBYARD_PROFILE_GUEST_ENVIRONMENT_HOOKS \
    SUBYARD_TEARDOWN_KEEP_SHARED SUBYARD_TEARDOWN_INVENTORY SUBYARD_TEARDOWN_ARTIFACTS SUBYARD_TEARDOWN_SERVICES \
    SUBYARD_TEARDOWN_FULL \
    SUBYARD_TEARDOWN_PARENT_ID \
    SUBYARD_TEARDOWN_PLAN SUBYARD_TEARDOWN_PLAN_SHA256 \
    SUBYARD_KEYS_CONSUMER_ROOT SUBYARD_KEYS_ROOT SUBYARD_KEYS_RUNTIME_DIR \
    SUBYARD_KEYS_SYSTEMD_DIR SUBYARD_KEYS_SYSTEMD_SKIP_ENABLE SUBYARD_KEYS_TOOLS_DIR \
    YARD_RUNTIME_ROOT YARD_NAME ACCESS_KIND YARD_TEMPLATE ENVIRONMENT_PROFILES \
    YARD_KIND YARD_INSTANCE_NAME INCUS_PROJECT INCUS_BRIDGE INCUS_NETWORK \
    SSH_HOST SSH_PORT DEV_USER DEV_UID DEV_SUDO FORWARD_SSH_AGENT SHIFT_MODE \
    E2E_DISK_BUDGET E2E_CACHE_BUDGET E2E_DISK_RESERVE E2E_MEMORY_RESERVE E2E_VM_OVERHEAD \
    NESTED_E2E_VMS E2E_VM_IMAGE E2E_VM_CPU E2E_VM_MEMORY E2E_VM_DISK \
    E2E_VM_SLOT_COUNT E2E_VM_BOOT_TIMEOUT E2E_BROKER_SOURCE \
    E2E_VM_MAX_CPU E2E_VM_MAX_MEMORY E2E_VM_MAX_DISK \
    STORAGE_PATH STORAGE_POOL HOST_BASE HOST_LINKS HOST_MOUNTS RESTRICTED_DISK_PATHS \
    SRV_POOL SRV_VOLUME SRV_VOLUME_TYPE SRV_VOLUME_SIZE ROOT_DISK_SIZE LIMITS_CPU LIMITS_MEMORY \
    VM_FREE_PAGE_REPORTING VM_PIN_IPV4 VM_CPU_WEIGHT ALLOWS_HOST_ACCESS ALLOWS_PROJECTS \
    EXCLUSIVE_ENVIRONMENT_PROFILE REQUIRED_YARD_KIND \
    YARD_CAPABILITIES \
    SUBYARD_EXTRAS_MOUNTS SUBYARD_EXTRAS_CAPABILITIES SUBYARD_EXTRAS_DEVICES \
    YARD_IMAGE YARD_IMAGE_FALLBACK \
    CODING_TOOL_INTEGRATIONS CODING_TOOL_GIT_APPROVAL ALLOWS_CODING_TOOLS INTEGRATION_HOST_LINKS CCUSAGE_PROVISION CCUSAGE_VERSION CCUSAGE_SHA256_AMD64 CCUSAGE_SHA256_ARM64 \
    WEB_PREVIEW_HOST_PORT \
    SUBYARD_AGE_VERSION SUBYARD_AGE_SHA256_AMD64 SUBYARD_AGE_SHA256_ARM64 \
    SUBYARD_SOPS_VERSION SUBYARD_SOPS_SHA256_AMD64 SUBYARD_SOPS_SHA256_ARM64 \
    SUBYARD_PREFLIGHT_STRICT SUBYARD_PREFLIGHT_BASE_PRESENT MIN_DISK_GIB \
    RESUME_MIN_DISK_GIB MIN_INCUS_VER; do
    [ -z "${!name+x}" ] || SUBYARD_ELEVATED_ENV+=("$name=${!name}")
  done

  while IFS= read -r name; do
    case "$name" in
      AGENT_*_CHECK | AGENT_*_HEALTH | AGENT_*_COMMAND | AGENT_*_CONFIG | AGENT_*_CONFIG_DEST | \
        AGENT_*_DEPENDS | AGENT_*_PERSIST | AGENT_*_PROJECTS_CHANGED | AGENT_*_PROVISION | \
        AGENT_*_RULES | AGENT_*_RULES_DEST)
        SUBYARD_ELEVATED_ENV+=("$name=${!name}")
        ;;
    esac
  done < <(compgen -A variable AGENT_ | sort -u)
}
