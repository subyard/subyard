#!/usr/bin/env bash
# 03-create-subyard.sh — Phase 2: create the yard instance and attach the /srv volume.
# Operator (incus-admin, no sudo). Idempotent.
# Config: config/incus.project.env + config/subyard.env + config/host.env.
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
# shellcheck source=scripts/lib-vm-storage.sh
. "$SCRIPT_DIR/lib-vm-storage.sh"
# shellcheck source=scripts/lib-vm-page-reporting.sh
. "$SCRIPT_DIR/lib-vm-page-reporting.sh"

# shellcheck source=scripts/lib/instance-create.sh
. "$SCRIPT_DIR/lib/instance-create.sh"
subyard_instance_defaults

device_exists() { incus config device list "$YARD_INSTANCE_NAME" "${PROJ[@]}" 2>/dev/null | grep -Fx -- "$1" >/dev/null; }
device_get() { incus config device get "$YARD_INSTANCE_NAME" "$1" "$2" "${PROJ[@]}" 2>/dev/null || true; }
instance_get() { incus config get "$YARD_INSTANCE_NAME" "$1" "${PROJ[@]}" 2>/dev/null || true; }
# Collects every independent raw QEMU refusal of a VM yard, then fails once.
vm_raw_preflight() {
  local refusals=() joined
  if vm_page_reporting_required; then
    [ "$YARD_KIND" = vm ] || die "VM_FREE_PAGE_REPORTING requires YARD_KIND=vm"
    vm_page_reporting_check_host || refusals+=("VM Free Page Reporting host preflight failed")
  fi
  [ "$YARD_KIND" = vm ] || return 0
  vm_page_reporting_check_profile "$INCUS_PROJECT" || refusals+=("VM profile has raw QEMU configuration")
  if incus info "$YARD_INSTANCE_NAME" "${PROJ[@]}" >/dev/null 2>&1; then
    vm_page_reporting_check_raw "$INCUS_PROJECT" "$YARD_INSTANCE_NAME" true \
      || refusals+=("VM has conflicting raw QEMU configuration")
  fi
  [ "${#refusals[@]}" != 0 ] || return 0
  joined="$(printf '%s; ' "${refusals[@]}")"
  die "${joined%; }"
}
reporting_preflight() {
  vm_page_reporting_required || die "VM_FREE_PAGE_REPORTING is not enabled"
  vm_raw_preflight
}
incus_apparmor_state() {
  local service_environment token quote c name value seen=0 state=restored i
  command -v systemctl >/dev/null 2>&1 || return 1
  # Replace NUL before command substitution (which would silently discard it).
  service_environment="$(systemctl show incus.service -p Environment --value 2>/dev/null | tr '\000' '\001')" \
    || return 1
  case "$service_environment" in *$'\001'* | *$'\r'* | *$'\n'*) return 1 ;; esac
  # Decode complete shell-quoted assignments without eval. Keep the contract in
  # sync with parseIncusAppArmor in internal/adapters/reconcileruntime/apparmor.go.
  for ((i=0; i<${#service_environment}; )); do
    c="${service_environment:i:1}"
    if [[ "$c" = ' ' || "$c" = $'\t' ]]; then i=$((i+1)); continue; fi
    token='' quote=''
    for ((; i<${#service_environment}; i++)); do
      c="${service_environment:i:1}"
      if [[ -z "$quote" && ( "$c" = ' ' || "$c" = $'\t' ) ]]; then break; fi
      if [[ "$c" = '\' && "$quote" != "'" ]]; then
        i=$((i+1))
        [ "$i" -lt "${#service_environment}" ] || return 1
        c="${service_environment:i:1}"
        if [ "$quote" = '"' ]; then
          case "$c" in '\' | '"' | '$' | '`') ;; *) return 1 ;; esac
        fi
        token+="$c"
      elif [[ -n "$quote" && "$c" = "$quote" ]]; then
        quote=
      elif [[ -z "$quote" && ( "$c" = "'" || "$c" = '"' ) ]]; then
        quote="$c"
      else
        token+="$c"
      fi
    done
    [[ -z "$quote" && "$token" = *=* ]] || return 1
    name="${token%%=*}"; value="${token#*=}"
    [[ "$name" =~ ^[a-zA-Z_][a-zA-Z_0-9]*$ ]] || return 1
    if [ "$name" = INCUS_SECURITY_APPARMOR ]; then
      [ "$seen" = 0 ] || return 1
      seen=1
      case "$value" in false) state=disabled ;; true) state=restored ;; *) return 1 ;; esac
    fi
  done
  printf '%s\n' "$state"
}

# A selected profile declares the infrastructure service routes it uses
# (SERVICE_ROUTES); the engine passes their data-root-relative registries.
service_route_device() { printf 'subyard-%s\n' "${1//\//-}"; }

reconcile_service_route_mount() {
  # Do not mount below /run: systemd mounts its tmpfs there during container
  # boot and would hide an Incus disk device attached before startup.
  local root="$1" device source target
  device="$(service_route_device "$root")"
  source="$SUBYARD_HOME/$root" target="/var/lib/subyard/${root//\//-}"
  install -d -m 0755 "$source"
  if device_exists "$device"; then
    if [ "$(device_get "$device" type)" = disk ] \
      && [ "$(device_get "$device" source)" = "$source" ] \
      && [ "$(device_get "$device" path)" = "$target" ] \
      && [ "$(device_get "$device" readonly)" = true ]; then
      ok "service routes → $target unchanged"
      return
    fi
    incus config device remove "$YARD_INSTANCE_NAME" "$device" "${PROJ[@]}" >/dev/null
  fi
  incus config device add "$YARD_INSTANCE_NAME" "$device" disk "${PROJ[@]}" \
    source="$source" path="$target" readonly=true
  ok "service routes → $target (read-only)"
}

# Route mounts that no selected profile declares any longer.
undeclared_service_routes() {
  local root wanted=() name names
  for root in ${SUBYARD_SERVICE_ROUTES:-}; do
    case "$root" in '' | /* | *..* | *[!a-z0-9/_-]*) die "unsafe service route root '$root'" ;; esac
    wanted+=("$(service_route_device "$root")")
  done
  names="$(incus config device list "$YARD_INSTANCE_NAME" "${PROJ[@]}")" || die 'could not list yard devices'
  while IFS= read -r name; do
    case "$name" in subyard-*-routes) ;; *) continue ;; esac
    [[ " ${wanted[*]} " == *" $name "* ]] && continue
    [ "$(device_get "$name" type)" = disk ] && [ "$(device_get "$name" readonly)" = true ] || continue
    case "$(device_get "$name" source)" in "$SUBYARD_HOME"/*) printf '%s\n' "$name" ;; esac
  done <<<"$names"
}

reconcile_service_routes() {
  local root name undeclared
  undeclared="$(undeclared_service_routes)" || exit 1
  for root in ${SUBYARD_SERVICE_ROUTES:-}; do
    reconcile_service_route_mount "$root"
  done
  for name in $undeclared; do
    incus config device remove "$YARD_INSTANCE_NAME" "$name" "${PROJ[@]}" >/dev/null
    ok "service routes $name removed"
  done
}

created=0 created_uuid=''
# --- preconditions -----------------------------------------------------------
incus_preflight
incus project show "$INCUS_PROJECT" >/dev/null 2>&1 \
  || die "project '$INCUS_PROJECT' missing — run scripts/02-create-project.sh first"
case "${SRV_VOLUME_TYPE:-filesystem}" in
  filesystem) ;;
  block) [ "$YARD_KIND" = vm ] || die 'block SRV_VOLUME_TYPE requires YARD_KIND=vm' ;;
  *) die 'SRV_VOLUME_TYPE must be filesystem or block' ;;
esac
case "${ALLOWS_HOST_ACCESS:-true}" in true | false) ;; *) die 'invalid ALLOWS_HOST_ACCESS' ;; esac
[ "${VM_PIN_IPV4:-0}" != 1 ] || [ "$YARD_KIND" = vm ] || die 'VM_PIN_IPV4 requires YARD_KIND=vm'
if [ "${1:-}" = --check-page-reporting ]; then
  [ "$#" = 1 ] || die "--check-page-reporting takes no additional arguments"
  reporting_preflight
  exit 0
fi
if [ "${1:-}" = --check-page-reporting-guest ]; then
  [ "$#" = 1 ] || die "--check-page-reporting-guest takes no additional arguments"
  vm_page_reporting_required && [ "$YARD_KIND" = vm ] \
    || die "VM Free Page Reporting guest check requires an opted-in VM"
  vm_page_reporting_check_guest "$INCUS_PROJECT" "$YARD_INSTANCE_NAME"
  exit $?
fi
if [ "${1:-}" = --check-vm-storage ]; then
  [ "$#" = 1 ] && [ "${SRV_VOLUME_TYPE:-filesystem}" = block ] || die 'invalid VM storage check'
  vm_storage_check
  exit 0
fi
case "$desired_power" in running | stopped) ;; *) die "prepared desired power is required" ;; esac
vm_raw_preflight

# The Go Apply path supplies its fresh observation before writing power metadata.
# Standalone adapter calls observe here, before instance, route or power mutation.
# Environment= describes the loaded unit; provisioning owns daemon reload/restart.
docker_apparmor_required=0
if [ "$YARD_KIND" = container ]; then
  if [ "${SUBYARD_PREPARED_INCUS_APPARMOR+x}" = x ]; then
    apparmor_state="$SUBYARD_PREPARED_INCUS_APPARMOR"
  else
    apparmor_state="$(incus_apparmor_state)" \
      || die "Incus AppArmor capability unknown: systemctl Environment probe failed or was invalid; check incus.service and retry init"
  fi
  case "$apparmor_state" in
    disabled) docker_apparmor_required=1 ;;
    restored) ;;
    *) die "Incus AppArmor capability unknown: invalid prepared state; retry init" ;;
  esac
fi
# The Docker AppArmor mask binds /dev/null, the source earlier releases expect. A host inside a
# user namespace (an unprivileged container) cannot bind that device node read-only into the
# yard, so there the mask binds an empty regular file under the data root instead.
docker_apparmor_source=/dev/null
if [ "$docker_apparmor_required" = 1 ]; then
  uid_map="$(cat "${SUBYARD_PROC_ROOT:-/proc}/self/uid_map")" \
    || die "cannot read this host's user namespace map; retry init"
  # shellcheck disable=SC2086 # Normalize the map's column spacing.
  [ "$(printf '%s ' $uid_map)" = '0 0 4294967295 ' ] || docker_apparmor_source="$SUBYARD_HOME/docker-apparmor-disabled"
fi

announce_confirm "Subyard Phase 2 — create yard instance" \
  "Create Incus instance '$YARD_INSTANCE_NAME' ($YARD_KIND) from $YARD_IMAGE (fallback $YARD_IMAGE_FALLBACK)." \
  "Attach a persistent '$SRV_VOLUME' volume at /srv." \
  "Reversible: 'incus delete -f $YARD_INSTANCE_NAME ${PROJ[*]}' removes it."
power_nm_prepare_reader || die "$POWER_ERROR"
vm_storage_prepare

# --- 1. create instance (idempotent) -----------------------------------------
echo "Instance:"
subyard_instance_base_flags
if [ "$YARD_KIND" = vm ]; then
  # qemu-system only for vm mode — installed lazily.
  if ! dpkg -s qemu-system-x86 >/dev/null 2>&1 && ! command -v qemu-system-x86_64 >/dev/null 2>&1; then
    die "vm mode needs qemu — install it and re-run: sudo apt-get install qemu-system-x86"
  fi
fi

if incus info "$YARD_INSTANCE_NAME" "${PROJ[@]}" >/dev/null 2>&1; then
  ok "instance '$YARD_INSTANCE_NAME' exists"
  if [ "$YARD_KIND" = container ] \
    && [ "$(incus config get "$YARD_INSTANCE_NAME" security.nesting "${PROJ[@]}" 2>/dev/null || true)" != true ]; then
    incus config set "$YARD_INSTANCE_NAME" security.nesting true "${PROJ[@]}"
    ok "reconciled security.nesting=true"
  fi
  # An init interrupted before the first start left a new guest: finish its first boot below.
  # A copied or moved instance has no recorded power state either, but it can hold a finished yard.
  if power_never_initialized "$INCUS_PROJECT" "$YARD_INSTANCE_NAME"; then
    last_power="$(incus config get "$YARD_INSTANCE_NAME" volatile.last_state.power "${PROJ[@]}")" \
      || die 'could not read whether the yard has ever started'
    [ -n "$last_power" ] || created=1
  fi
else
  subyard_instance_identity_flags
  if yard_instance_create; then
    created=1
  else
    rc=$?
    printf 'image lookup or instance creation failed (exit %s)\n' "$rc" >&2
    exit "$rc"
  fi
fi
if [ "$created" = 1 ]; then
  created_uuid=$(incus config get "$YARD_INSTANCE_NAME" volatile.uuid "${PROJ[@]}")
  [ -n "$created_uuid" ] || die 'new yard identity is unavailable'
fi
vm_storage_check_device_boundary true \
  || die 'existing instance has an unexpected effective host device or root disk override'

# Stop before changing non-live VM settings or limits that could pressure a running
# guest. The existing desired-power fence handles its temporary boot and restoration.
settings_drift=0
limit_changes=()
for setting in "limits.cpu=${LIMITS_CPU:-}" "limits.memory=${LIMITS_MEMORY:-}"; do
  key="${setting%%=*}" want="${setting#*=}"
  if [ -n "$want" ] && [ "$(instance_get "$key")" != "$want" ]; then
    limit_changes+=("$setting")
    settings_drift=1
  fi
done
vm_raw_conf=''
if [ "$YARD_KIND" = vm ]; then
  vm_raw_local="$(instance_get raw.qemu.conf)"
  vm_raw_conf="$(vm_raw_qemu_target "$vm_raw_local")"
  # An explicit reporting opt-in restarts a running VM: its guest check needs
  # the property now. Removing the emulated display waits for the next start.
  if vm_page_reporting_required && ! vm_raw_qemu_reporting_conf "$vm_raw_local"; then
    settings_drift=1
  fi
fi
# A role without host access, and a VM, leave an undeclared route mount only
# while stopped.
if [ "${ALLOWS_HOST_ACCESS:-true}" = false ] || [ "$YARD_KIND" = vm ]; then
  undeclared_routes="$(undeclared_service_routes)" || exit 1
  [ -z "$undeclared_routes" ] || settings_drift=1
fi
if [ "$settings_drift" = 1 ]; then
  state="$(power_state "$INCUS_PROJECT" "$YARD_INSTANCE_NAME")" \
    || die "could not inspect yard power before reconciling instance settings"
  case "$state" in
    RUNNING)
      "$SCRIPT_DIR/lifecycle-guard.sh" stop --reconcile \
        || die "could not safely stop the yard to reconcile instance settings" ;;
    STOPPED) ;;
    *) die "cannot reconcile instance settings from unknown yard power state" ;;
  esac
fi
# QEMU reads raw.qemu.conf only when it starts, and Incus refuses to change it
# on a running VM. A running yard keeps its previous owner value until its next
# product start, which writes the headless value first.
if [ "$YARD_KIND" = vm ] && [ "$(instance_get raw.qemu.conf)" != "$vm_raw_conf" ]; then
  vm_raw_state="$(power_state "$INCUS_PROJECT" "$YARD_INSTANCE_NAME")" \
    || die "could not inspect yard power before reconciling the VM QEMU device policy"
  case "$vm_raw_state" in
    STOPPED)
      incus config set "$YARD_INSTANCE_NAME" raw.qemu.conf "$vm_raw_conf" "${PROJ[@]}" \
        || die "could not set the fixed VM QEMU device policy"
      vm_page_reporting_check_raw "$INCUS_PROJECT" "$YARD_INSTANCE_NAME" true \
        && [ "$(instance_get raw.qemu.conf)" = "$vm_raw_conf" ] \
        || die "VM QEMU device policy did not converge" ;;
    RUNNING) ;;
    *) die "cannot reconcile the VM QEMU device policy from unknown yard power state" ;;
  esac
fi
for setting in "${limit_changes[@]}"; do
  key="${setting%%=*}" want="${setting#*=}"
  incus config set "$YARD_INSTANCE_NAME" "$key" "$want" "${PROJ[@]}" \
    || die "could not reconcile $key"
  [ "$(instance_get "$key")" = "$want" ] || die "$key did not converge"
done
if [ -n "${VM_CPU_WEIGHT:-}" ]; then
  [ "$YARD_KIND" = vm ] || die 'VM_CPU_WEIGHT requires YARD_KIND=vm'
  [[ "$VM_CPU_WEIGHT" =~ ^[1-9][0-9]*$ ]] && [ "$VM_CPU_WEIGHT" -le 10000 ] \
    || die 'VM_CPU_WEIGHT must be in range 1..10000'
  if [ "$(instance_get user.subyard.vm_cpu_weight)" != "$VM_CPU_WEIGHT" ]; then
    incus config set "$YARD_INSTANCE_NAME" user.subyard.vm_cpu_weight "$VM_CPU_WEIGHT" "${PROJ[@]}" \
      || die 'could not persist VM host CPU weight'
  fi
fi
# Yards whose profiles use a service receive its non-secret route/host-key registry.
reconcile_service_routes

# When the Incus daemon deliberately has AppArmor disabled, an unprivileged yard still sees the
# host kernel's AppArmor indicator but cannot read its securityfs profile inventory. Docker then
# mistakes that partial visibility for usable AppArmor and refuses to start any container. Hide
# only the indicator in that compatibility mode; on ordinary AppArmor-enabled hosts Docker keeps
# its normal docker-default confinement.
docker_apparmor_device=subyard-docker-apparmor
docker_apparmor_drift=0
if [ "$docker_apparmor_required" = 1 ]; then
  device_exists "$docker_apparmor_device" \
    && [ "$(device_get "$docker_apparmor_device" type)" = disk ] \
    && [ "$(device_get "$docker_apparmor_device" source)" = "$docker_apparmor_source" ] \
    && [ "$(device_get "$docker_apparmor_device" path)" = /sys/module/apparmor/parameters/enabled ] \
    && [ "$(device_get "$docker_apparmor_device" readonly)" = true ] \
    || docker_apparmor_drift=1
  if [ "$docker_apparmor_source" != /dev/null ]; then
    if [ ! -e "$docker_apparmor_source" ] && [ ! -L "$docker_apparmor_source" ]; then
      (set -C; umask 022; : > "$docker_apparmor_source") 2>/dev/null || true
    fi
    [ -f "$docker_apparmor_source" ] && [ ! -L "$docker_apparmor_source" ] && [ ! -s "$docker_apparmor_source" ] \
      || die "invalid Docker AppArmor mask source at $docker_apparmor_source"
  fi
elif device_exists "$docker_apparmor_device"; then
  docker_apparmor_drift=1
fi

if [ "$docker_apparmor_drift" = 1 ] \
  && [ "$(power_state "$INCUS_PROJECT" "$YARD_INSTANCE_NAME")" = RUNNING ]; then
  warn "Docker AppArmor compatibility changed — a guarded yard restart is required"
  "$SCRIPT_DIR/lifecycle-guard.sh" stop --reconcile \
    || die "could not safely stop the yard; close active SSH/VS Code sessions and re-run '$(yard_cmd_hint) init'"
fi
if [ "$docker_apparmor_required" = 1 ]; then
  if device_exists "$docker_apparmor_device" && [ "$docker_apparmor_drift" = 1 ]; then
    incus config device remove "$YARD_INSTANCE_NAME" "$docker_apparmor_device" "${PROJ[@]}" >/dev/null
  fi
  if ! device_exists "$docker_apparmor_device"; then
    incus config device add "$YARD_INSTANCE_NAME" "$docker_apparmor_device" disk "${PROJ[@]}" \
      source="$docker_apparmor_source" path=/sys/module/apparmor/parameters/enabled readonly=true >/dev/null
    ok "Docker sees AppArmor as disabled with the Incus daemon"
  fi
elif device_exists "$docker_apparmor_device"; then
  incus config device remove "$YARD_INSTANCE_NAME" "$docker_apparmor_device" "${PROJ[@]}" >/dev/null
  ok "restored Docker AppArmor detection"
fi

# --- 2. trusted nested-VM capability (container only, opt-in) ----------------
# These settings belong to the L0/L1 boundary and must be present before the
# container starts. Existing running yards are stopped through the normal
# VS Code/SSH safety guard before a non-live setting is changed.
ensure_char_device() { # <name> <source>
  local name="$1" source="$2" err
  [ -c "$source" ] || die "NESTED_E2E_VMS=1 requires character device $source on the L0 host"
  if device_exists "$name"; then
    if [ "$(device_get "$name" type)" = unix-char ] \
      && [ "$(device_get "$name" source)" = "$source" ] \
      && [ "$(device_get "$name" path)" = "$source" ]; then
      ok "$name → $source unchanged"
      return
    fi
    incus config device remove "$YARD_INSTANCE_NAME" "$name" "${PROJ[@]}" >/dev/null
  fi
  if ! err="$(incus config device add "$YARD_INSTANCE_NAME" "$name" unix-char "${PROJ[@]}" \
        source="$source" path="$source" mode=0660 2>&1 >/dev/null)"; then
    case "$err" in
      *"nested container"*)
        incus config device add "$YARD_INSTANCE_NAME" "$name" unix-char "${PROJ[@]}" \
          source="$source" path="$source" >/dev/null
        warn "nested host: $name attached without an explicit mode" ;;
      *) printf '%s\n' "$err" >&2; die "could not attach $source for nested E2E VMs" ;;
    esac
  fi
  ok "$name → $source"
}

nested_drift=0
if [ "${NESTED_E2E_VMS:-0}" = 1 ]; then
  [ "$(instance_get security.syscalls.intercept.bpf)" = true ] || nested_drift=1
  [ "$(instance_get security.syscalls.intercept.bpf.devices)" = true ] || nested_drift=1
  for pair in 'kvm:/dev/kvm' 'e2e-vsock:/dev/vsock' 'e2e-vhost-vsock:/dev/vhost-vsock' 'e2e-tun:/dev/net/tun'; do
    name="${pair%%:*}"; source="${pair#*:}"
    device_exists "$name" \
      && [ "$(device_get "$name" type)" = unix-char ] \
      && [ "$(device_get "$name" source)" = "$source" ] \
      && [ "$(device_get "$name" path)" = "$source" ] \
      || nested_drift=1
  done
else
  [ -z "$(instance_get security.syscalls.intercept.bpf)" ] || nested_drift=1
  [ -z "$(instance_get security.syscalls.intercept.bpf.devices)" ] || nested_drift=1
  device_exists e2e-vsock && nested_drift=1
  device_exists e2e-vhost-vsock && nested_drift=1
  device_exists e2e-tun && nested_drift=1
fi

if [ "$nested_drift" = 1 ] \
  && [ "$(power_state "$INCUS_PROJECT" "$YARD_INSTANCE_NAME")" = RUNNING ]; then
  warn "nested E2E VM boundary changed — a guarded yard restart is required"
  "$SCRIPT_DIR/lifecycle-guard.sh" stop --reconcile \
    || die "could not safely stop the yard; close active SSH/VS Code sessions and re-run '$(yard_cmd_hint) init'"
fi

if [ "${NESTED_E2E_VMS:-0}" = 1 ]; then
  incus config set "$YARD_INSTANCE_NAME" security.syscalls.intercept.bpf true "${PROJ[@]}"
  incus config set "$YARD_INSTANCE_NAME" security.syscalls.intercept.bpf.devices true "${PROJ[@]}"
  ensure_char_device kvm /dev/kvm
  ensure_char_device e2e-vsock /dev/vsock
  ensure_char_device e2e-vhost-vsock /dev/vhost-vsock
  ensure_char_device e2e-tun /dev/net/tun
else
  incus config unset "$YARD_INSTANCE_NAME" security.syscalls.intercept.bpf "${PROJ[@]}" 2>/dev/null || true
  incus config unset "$YARD_INSTANCE_NAME" security.syscalls.intercept.bpf.devices "${PROJ[@]}" 2>/dev/null || true
  for name in e2e-vsock e2e-vhost-vsock e2e-tun; do
    device_exists "$name" || continue
    incus config device remove "$YARD_INSTANCE_NAME" "$name" "${PROJ[@]}" >/dev/null
    ok "removed disabled nested-VM device '$name'"
  done
fi

# --- 3. /dev/kvm ownership ----------------------------------------------------
# Core attaches /dev/kvm only for the nested-VM boundary above. A selected profile requests it
# with YARD_DEVICES=kvm, which the extras stage attaches as its own yx-dev-kvm device. Detach
# the core 'kvm' device otherwise, live: processes that opened it keep it.
echo "KVM:"
if [ "$YARD_KIND" = container ] && [ "${NESTED_E2E_VMS:-0}" != 1 ] && device_exists kvm; then
  # Every other device that maps /dev/kvm is re-attached with its exact configuration, so it
  # keeps a node of its own in the running yard. It is detached before kvm: an interruption
  # before kvm goes repeats this stage, and one after it leaves a missing profile device that the
  # extras stage re-attaches.
  kvm_listed="$(incus config device list "$YARD_INSTANCE_NAME" "${PROJ[@]}")" \
    || die "could not list the yard's devices"
  kvm_devices_json="$(incus query "/1.0/instances/$YARD_INSTANCE_NAME?project=$INCUS_PROJECT" | jq -c .devices)" \
    || die "could not read the yard's /dev/kvm devices"
  kvm_others=()
  while IFS= read -r name; do
    [ "$name" != kvm ] && [ "$(device_get "$name" type)" = unix-char ] \
      && [ "$(device_get "$name" source)" = /dev/kvm ] && kvm_others+=("$name")
  done <<<"$kvm_listed"
  for name in ${kvm_others[@]+"${kvm_others[@]}"}; do
    incus config device remove "$YARD_INSTANCE_NAME" "$name" "${PROJ[@]}" >/dev/null
  done
  incus config device remove "$YARD_INSTANCE_NAME" kvm "${PROJ[@]}" >/dev/null
  ok "detached the core /dev/kvm device kvm (only NESTED_E2E_VMS uses it); a profile's YARD_DEVICES=kvm keeps its own yx-dev-kvm"
  for name in ${kvm_others[@]+"${kvm_others[@]}"}; do
    mapfile -t kvm_settings < <(jq -r --arg name "$name" '.[$name] | to_entries[] | select(.key != "type") | "\(.key)=\(.value)"' <<<"$kvm_devices_json")
    incus config device add "$YARD_INSTANCE_NAME" "$name" unix-char "${PROJ[@]}" "${kvm_settings[@]}" >/dev/null
    ok "re-attached $name → /dev/kvm"
  done
elif [ "$YARD_KIND" = vm ]; then
  ok "vm mode uses nested virtualization — no unix-char passthrough"
elif [ "${NESTED_E2E_VMS:-0}" = 1 ]; then
  ok "kvm belongs to the nested-VM boundary"
else
  ok "no core /dev/kvm device"
fi

# --- 4. persistent /srv volume (idempotent) ----------------------------------
echo "Storage (/srv):"
if [ "${SRV_VOLUME_TYPE:-filesystem}" = block ]; then
  vm_storage_attach
else
subyard_srv_create_config || die 'invalid original SRV settings'
if incus storage volume show "$SRV_POOL" "$SRV_VOLUME" "${PROJ[@]}" >/dev/null 2>&1; then
  ok "volume '$SRV_VOLUME' exists"
else
  subyard_srv_create_config || die 'invalid original SRV create settings'
  incus storage volume create "$SRV_POOL" "$SRV_VOLUME" "${PROJ[@]}" "${SUBYARD_SRV_CREATE_CONFIG[@]}" >/dev/null
  ok "created volume '$SRV_VOLUME' on pool '$SRV_POOL'"
fi
srv_drifted=0
if device_exists srv; then
  [ "$(incus config device get "$YARD_INSTANCE_NAME" srv pool "${PROJ[@]}" 2>/dev/null || true)" = "$SRV_POOL" ] \
    && [ "$(incus config device get "$YARD_INSTANCE_NAME" srv source "${PROJ[@]}" 2>/dev/null || true)" = "$SRV_VOLUME" ] \
    && [ "$(incus config device get "$YARD_INSTANCE_NAME" srv path "${PROJ[@]}" 2>/dev/null || true)" = /srv ] \
    || srv_drifted=1
  if [ "$srv_drifted" = 0 ]; then
    ok "srv device already attached"
  else
    warn "srv device drifted — re-attaching to '$SRV_VOLUME' at /srv"
    incus config device remove "$YARD_INSTANCE_NAME" srv "${PROJ[@]}" >/dev/null
  fi
fi
if ! device_exists srv; then
  incus config device add "$YARD_INSTANCE_NAME" srv disk "${PROJ[@]}" \
    "${SUBYARD_SRV_DEVICE_CONFIG[@]:1}" >/dev/null
  ok "attached '$SRV_VOLUME' at /srv"
fi
fi

# Attach boot devices before the first start. Incus 6.0 cannot hot-add virtiofs to a running VM
# when its first PCI function is already occupied by the balloon device.
vm_storage_check_device_boundary false \
  || die 'instance has an unexpected effective host device or root disk override'
state="$(power_state "$INCUS_PROJECT" "$YARD_INSTANCE_NAME")"
[ "$state" = RUNNING ] || info "starting $YARD_INSTANCE_NAME temporarily (was: ${state:-unknown})"
power_start_guarded "$INCUS_PROJECT" "$YARD_INSTANCE_NAME" "$BRIDGE" || die "$POWER_ERROR"
if [ "$YARD_KIND" = vm ]; then
  boot_wait=("VM agent did not become ready for boot verification" "rerun '$(yard_cmd_hint) init' to start it again")
  agent_rc=0
  incus_wait_yard_agent "${boot_wait[@]}" || agent_rc=$?
  # The first in-guest reboot of a new VM makes Incus replace QEMU, and Incus can
  # lose that restart and leave the VM STOPPED. Start a VM first booted by this
  # invocation once more; never restart an existing yard on the operator's behalf.
  if [ "$agent_rc" = 3 ] && [ "$created" = 1 ]; then
    warn "new VM '$YARD_INSTANCE_NAME' stopped during its first boot; starting it once more"
    power_start_guarded "$INCUS_PROJECT" "$YARD_INSTANCE_NAME" "$BRIDGE" || die "$POWER_ERROR"
    agent_rc=0
    incus_wait_yard_agent "${boot_wait[@]}" || agent_rc=$?
  fi
  [ "$agent_rc" = 0 ] || power_guest_start_failed "$INCUS_PROJECT" "$YARD_INSTANCE_NAME" "$AGENT_WAIT_ERROR" \
    || die "$POWER_ERROR"
fi
# Only a guest that never ran before this invocation has no admitted user workload. Apply
# the base policy and finish its first boot before provisioning can publish READY.
# An existing guest is never restarted to change its temporary storage.
if [ "$created" = 1 ]; then
  incus_wait_yard_agent "new yard agent did not become ready for temporary storage setup" \
    || die "$AGENT_WAIT_ERROR"
  incus exec "$YARD_INSTANCE_NAME" "${PROJ[@]}" -T -- sh -s -- apply \
    < "$SCRIPT_DIR/guest-disk-tmp.sh"
  tmp_state=0
  incus exec "$YARD_INSTANCE_NAME" "${PROJ[@]}" -T -- sh -s -- check \
    < "$SCRIPT_DIR/guest-disk-tmp.sh" || tmp_state=$?
  if [ "$tmp_state" = 10 ]; then
    [ "$(incus config get "$YARD_INSTANCE_NAME" volatile.uuid "${PROJ[@]}")" = "$created_uuid" ] \
      || die 'new yard identity changed before temporary storage boot'
    "$SCRIPT_DIR/lifecycle-guard.sh" stop --reconcile \
      || die 'could not safely finish new yard temporary storage setup'
    power_start_guarded "$INCUS_PROJECT" "$YARD_INSTANCE_NAME" "$BRIDGE" || die "$POWER_ERROR"
    incus_wait_yard_agent "new yard agent did not become ready after temporary storage boot" \
      || die "$AGENT_WAIT_ERROR"
    incus exec "$YARD_INSTANCE_NAME" "${PROJ[@]}" -T -- sh -s -- wait-boot \
      < "$SCRIPT_DIR/guest-disk-tmp.sh" || die 'new yard boot did not complete after temporary storage restart'
    incus exec "$YARD_INSTANCE_NAME" "${PROJ[@]}" -T -- sh -s -- check \
      < "$SCRIPT_DIR/guest-disk-tmp.sh" || die 'new yard temporary storage is not disk-backed'
  elif [ "$tmp_state" != 0 ]; then
    die 'new yard temporary storage could not be verified'
  fi
  if timezone=$(subyard_host_timezone /etc); then
    # The guest shell receives the zone as a positional argument.
    # shellcheck disable=SC2016
    timeout --signal=TERM --kill-after=5 30 incus exec "$YARD_INSTANCE_NAME" "${PROJ[@]}" -T -- sh -c '
      zonefile=/usr/share/zoneinfo/$1
      if [ -f "$zonefile" ] && [ "$(head -c 4 -- "$zonefile")" = TZif ]; then
        umask 022
        ln -sfnT -- "$zonefile" /etc/localtime && printf "%s\n" "$1" > /etc/timezone
      fi
    ' _ "$timezone" </dev/null || warn 'could not set the new yard timezone from the host'
  fi
fi
# Cloud-image seeding can replace QEMU during the agent wait.
# Scope its replacement before guest preparation can fail.
if [ -n "${VM_CPU_WEIGHT:-}" ]; then
  power_start_guarded "$INCUS_PROJECT" "$YARD_INSTANCE_NAME" "$BRIDGE" || die "$POWER_ERROR"
fi
if [ "${SRV_VOLUME_TYPE:-filesystem}" = block ]; then
  vm_storage_mount
fi
if [ "$YARD_KIND" = vm ] && [ "${VM_PIN_IPV4:-0}" != 1 ]; then
  vm_ipv4="$(incus_instance_primary_ipv4 "$INCUS_PROJECT" "$YARD_INSTANCE_NAME")" \
    || die 'could not inspect VM primary IPv4 address after guest boot'
  [ -n "$vm_ipv4" ] || die 'VM has no primary IPv4 address'
  pinned_ipv4="$(incus query "/1.0/instances/$YARD_INSTANCE_NAME?project=$INCUS_PROJECT" |
    jq -r '(.expanded_devices // .devices).eth0["ipv4.address"] // ""')"
  if [ -n "$pinned_ipv4" ]; then
    [ "$pinned_ipv4" = "$vm_ipv4" ] || die 'VM primary IPv4 pin is divergent'
  elif device_exists eth0; then
    incus config device set "$YARD_INSTANCE_NAME" eth0 "ipv4.address=$vm_ipv4" "${PROJ[@]}"
  else
    incus config device override "$YARD_INSTANCE_NAME" eth0 "ipv4.address=$vm_ipv4" "${PROJ[@]}"
  fi
fi
if vm_page_reporting_required; then
  vm_page_reporting_prepare_guest "$INCUS_PROJECT" "$YARD_INSTANCE_NAME" \
    || die 'VM Free Page Reporting guest configuration failed'
fi

# --- summary -----------------------------------------------------------------
echo
ok "Phase 2 (instance) done."
cat <<MSG

Verify:
  incus list "${PROJ[@]}"                  # $YARD_INSTANCE_NAME is RUNNING

Next:
  - scripts/05-mount-host-paths.sh   (host dirs under $HOST_BASE + /mnt/host/* mounts)
  - Phase 3 provisioning (packages, user '$DEV_USER', Docker, SSH)
MSG
