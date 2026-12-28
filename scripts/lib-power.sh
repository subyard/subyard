#!/usr/bin/env bash
# lib-power.sh — pure helpers for persisted yard power intent and host-network safety.
# Source it from host lifecycle scripts or from the installed boot reconciler. It deliberately
# does not source Subyard settings: the root boot service trusts only Incus metadata.

[ -n "${SUBYARD_LIBPOWER_SOURCED:-}" ] && return 0
SUBYARD_LIBPOWER_SOURCED=1

# shellcheck disable=SC2034 # exported to sourced callers
POWER_KEY_MANAGED=user.subyard.managed
# shellcheck disable=SC2034 # exported to sourced callers
POWER_KEY_NAME=user.subyard.name
# shellcheck disable=SC2034 # exported to sourced callers
POWER_KEY_BRIDGE=user.subyard.bridge
# shellcheck disable=SC2034 # exported to sourced callers
POWER_KEY_DESIRED=user.subyard.desired_power
# shellcheck disable=SC2034 # exported to sourced callers
POWER_KEY_INITIALIZED=user.subyard.initialized
# Written by the first finished init and never cleared; a re-init keeps it.
POWER_KEY_EVER_INITIALIZED=user.subyard.ever_initialized
POWER_ERROR=

power_fail() {
  POWER_ERROR="$*"
  return 1
}

# The CSV <columns> of exactly <instance>, without its name, or nothing when it
# is absent: `incus list NAME` also lists every instance whose name starts with NAME.
# A bare return would keep the status from before an EXIT trap that calls this, so name it.
# Column 4 (IPv4) prints only the first address line; an empty value means none.
incus_instance_columns() { # <project> <instance> <columns> [timeout]
  local rows
  if [ -n "${4:-}" ]; then
    rows="$(timeout "$4" incus list "$2" --project "$1" -f csv -c "n$3" 2>/dev/null)" || return 1
  else
    rows="$(incus list "$2" --project "$1" -f csv -c "n$3" 2>/dev/null)" || return 1
  fi
  printf '%s\n' "$rows" | awk -v prefix="$2," '!found && index($0, prefix) == 1 { print substr($0, length(prefix) + 1); found=1 }'
}

power_state() { incus_instance_columns "$1" "$2" s; } # <project> <instance>

# The helpers below tell absence from a failed read: only a successful list without the object
# means that it is absent. Those that name die or incus_unread end the script, so call them in
# the script's own shell, never in $(...) or a pipeline.
incus_unread() { die "$(incus_unread_text "$1")"; }
incus_unread_text() {
  local cause='once Incus answers'
  command -v jq >/dev/null 2>&1 || cause="'jq' is not installed; after installing it"
  printf 'could not read %s from Incus; %s, run the same command again' "$1" "$cause"
}

# Whether an API collection such as /1.0/projects lists <name>: 0 yes, 1 no, 2 unread.
incus_lists() { # <collection> <name> [timeout]
  local body rc=0
  body="$(${3:+timeout "$3"} incus query "$1")" || return 2
  jq -en --arg name "$2" 'input | if type == "array" then . else error("not a list") end
    | any(.[]; (split("?")[0] | split("/")[-1]) == ($name | @uri))' <<<"$body" >/dev/null || rc=$?
  [ "$rc" -le 1 ] || return 2
  return "$rc"
}

# Dies when the collection cannot be read.
incus_has_object() { # <kind> <collection> <name>
  local rc=0
  incus_lists "$2" "$3" || rc=$?
  [ "$rc" != 2 ] || incus_unread "whether $1 '$3' exists"
  return "$rc"
}

# power_state that is also empty when the whole project is absent.
incus_instance_state() { # <project> <instance> [timeout]
  local rc=0
  incus_instance_columns "$1" "$2" s "${3:-}" && return 0
  incus_lists /1.0/projects "$1" "${3:-}" || rc=$?
  [ "$rc" = 1 ]
}

# Set YARD_STATE, empty when the yard does not exist. Dies when it cannot be read.
incus_read_yard_state() {
  YARD_STATE="$(incus_instance_state "$INCUS_PROJECT" "$YARD_INSTANCE_NAME")" \
    || incus_unread "the state of yard instance '$YARD_INSTANCE_NAME'"
}
yard_is_running() { incus_read_yard_state; [ "$YARD_STATE" = RUNNING ]; }
incus_require_yard() { # <what to run first>
  incus_read_yard_state
  [ -n "$YARD_STATE" ] || die "instance '$YARD_INSTANCE_NAME' missing — run $1 first"
}

# Succeeds only for a managed instance whose init has never finished:
# initialized=false without the completion mark. A yard from a release before
# the mark has initialized=true. Any failed read is not never-initialized.
power_never_initialized() { # <project> <instance>
  local managed initialized ever
  managed="$(incus config get "$2" "$POWER_KEY_MANAGED" --project "$1" 2>/dev/null)" || return 1
  initialized="$(incus config get "$2" "$POWER_KEY_INITIALIZED" --project "$1" 2>/dev/null)" || return 1
  ever="$(incus config get "$2" "$POWER_KEY_EVER_INITIALIZED" --project "$1" 2>/dev/null)" || return 1
  [ "$managed" = true ] && [ "$initialized" = false ] && [ "$ever" != true ]
}

# Succeeds only for a running never-initialized instance whose guest lacks the
# substrate provisioning installs first (python3 and /srv/agents), so no later
# init stage has run there. It does not depend on the current developer name,
# which a rename can change. Only an explicit answer of a successful probe counts.
power_guest_never_provisioned() { # <project> <instance>
  local answer
  power_never_initialized "$1" "$2" || return 1
  [ "$(power_state "$1" "$2")" = RUNNING ] || return 1
  answer="$(incus exec "$2" --project "$1" -- sh -c \
    'if command -v python3 >/dev/null && test -d /srv/agents; then echo provisioned; else echo unprovisioned; fi' \
    2>/dev/null)" || return 1
  [ "$answer" = unprovisioned ]
}

# Validate the effective NetworkManager configuration, not merely our drop-in file: a later distro
# file can override unmanaged-devices and recreate the route-hijack incident. No active NM is safe.
power_nm_active() {
  local state
  if ! command -v systemctl >/dev/null 2>&1; then
    power_nm_binary >/dev/null 2>&1 || return 1
    power_fail "cannot inspect NetworkManager service state"
    return 2
  fi
  state="$(systemctl is-active NetworkManager 2>/dev/null)" || true
  case "$state" in
    active | activating | reloading | deactivating) return 0 ;;
    inactive | failed | unknown) return 1 ;;
    *) power_fail "cannot inspect NetworkManager service state"; return 2 ;;
  esac
}

power_nm_binary() {
  local path
  for path in /usr/sbin/NetworkManager /usr/bin/NetworkManager /sbin/NetworkManager; do
    [ -x "$path" ] && { printf '%s\n' "$path"; return 0; }
  done
  return 1
}

# Root steps never prompt after the parent command asked for root, nor where it set
# SUBYARD_ROOT_REFUSAL to ask, or refuse, itself, nor on the private SUBYARD_ROOT_TERMINAL of an
# RPC session, where nobody sees a prompt.
root_never_prompts() {
  [ "${SUBYARD_SUDO_PREAUTHORIZED:-0}" = 1 ] || [ -n "${SUBYARD_ROOT_REFUSAL:-}${SUBYARD_ROOT_TERMINAL:-}" ]
}

# Whether root is available without a prompt. Otherwise ROOT_REFUSED says why, and the parent
# command reads from the file SUBYARD_ROOT_REFUSAL what the step it did not foresee does as root.
root_ready() { # <what the step does>
  sudo -n true </dev/null 2>/dev/null && return 0
  ROOT_REFUSED="sudo authorization expired; re-run the yard command in an operator terminal"
  if [ -n "${SUBYARD_ROOT_REFUSAL:-}" ]; then
    ROOT_REFUSED="sudo authorization is required to $1"
    printf '%s\n' "$1" > "$SUBYARD_ROOT_REFUSAL"
  elif [ -n "${SUBYARD_ROOT_TERMINAL:-}" ]; then
    ROOT_REFUSED="sudo authorization is required to $1; repeat the operation in your client and answer its password dialog"
  elif [ "${SUBYARD_SUDO_PREAUTHORIZED:-0}" != 1 ]; then
    ROOT_REFUSED="sudo authorization expired or was never given; run 'sudo -v' in an operator terminal and re-run the yard command"
  fi
  return 1
}

# An ordinary start sets this: without root authorization it may read as the user. Every other
# caller brings root, whose read also covers NetworkManager's internal file.
POWER_NM_USER_READ=0

# Prints the configuration only when every source NetworkManager reads and this account can see
# is open (hostruntime.NetworkManagerUserReader); otherwise it fails and names what is closed.
power_nm_user_config() {
  local binary engine="${SUBYARD_DISPATCHER_PATH:-}"
  binary="$(power_nm_binary)" && [ -n "$engine" ] && [ -x "$engine" ] || return 1
  "$engine" _nm-user-config "$binary"
}

power_nm_prepare_reader() {
  local rc closed=''
  if power_nm_active; then :; else
    rc=$?; [ "$rc" -eq 1 ] && return 0
    return "$rc"
  fi
  [ "$(id -u)" -ne 0 ] || return 0
  if [ "$POWER_NM_USER_READ" = 1 ] && [ "${SUBYARD_SUDO_PREAUTHORIZED:-0}" != 1 ]; then
    closed="$(power_nm_user_config 2>&1 >/dev/null)" && return 0
    closed="${closed:+$closed; }"
  fi
  command -v sudo >/dev/null 2>&1 \
    || { power_fail "${closed}sudo is required to verify NetworkManager configuration"; return 1; }
  # `sudo -v` demands a password when any matching sudoers rule does, even with NOPASSWD:ALL.
  if root_ready "read NetworkManager's settings"; then
    :
  elif root_never_prompts; then
    power_fail "$ROOT_REFUSED"
    return 1
  elif ! power_operator_terminal; then
    power_fail "${closed}sudo authorization is required to verify NetworkManager configuration; re-run the yard command in an operator terminal"
    return 1
  else
    sudo -v \
      || { power_fail "could not authorize NetworkManager configuration check"; return 1; }
  fi
  export SUBYARD_SUDO_PREAUTHORIZED=1
}

# sudo prompts on the controlling terminal; without one, `sudo -v` can only fail.
power_operator_terminal() { { : </dev/tty; } 2>/dev/null && ! power_background_group; }

# The kernel stops a process that reads the terminal from a background process group, and the
# engine runs its scripts in such a group.
power_background_group() {
  local line
  { : </dev/tty; } 2>/dev/null && read -r line < /proc/self/stat || return 1
  # shellcheck disable=SC2086 # fields after the command name: state ppid pgrp session tty tpgid
  set -- ${line##*) }
  [ "$3" != "$6" ]
}

power_nm_print_config() {
  local binary
  binary="$(power_nm_binary)" || return 1
  if [ "$(id -u)" -eq 0 ]; then
    "$binary" --print-config
  elif [ "${SUBYARD_SUDO_PREAUTHORIZED:-0}" != 1 ]; then
    if [ "$POWER_NM_USER_READ" = 1 ]; then power_nm_user_config; else "$binary" --print-config; fi
  else
    command -v sudo >/dev/null 2>&1 || return 1
    sudo -n -- "$binary" --print-config
  fi
}

# The entries every guard lists besides the Incus-managed bridges; scripts/lib/host.sh renders
# them, and the Go validator requires them (hostruntime.NetworkManagerGuardStaticEntries).
# shellcheck disable=SC2034 # consumed by scripts/lib/host.sh
POWER_NM_GUARD_STATIC="type:veth driver:veth interface-name:tap????????"
POWER_NM_GUARD_CONF=/etc/NetworkManager/conf.d/zz-subyard-unmanaged.conf
# Which guard NetworkManager has read: boot ID, the guard file's identity (inode:ctime, compared
# only for equality), sha256 of its static content and held|unread init|migration. It persists
# across boots, so losing it can only refuse starts.
POWER_NM_GUARD_STATE=/var/lib/subyard/nm-guard-state

# Findings go to stdout, one per line. A failed invocation cannot validate the config.
power_nm_config_violations() { # <bridge...>; stdin: NetworkManager --print-config
  local engine="${SUBYARD_DISPATCHER_PATH:-}"
  [ -n "$engine" ] && [ -x "$engine" ] || return 1
  "$engine" _nm-guard-violations "$@"
}

# Existing yard bridges that NetworkManager manages, one per line. A failed or empty nmcli
# read fails: it never stands for an empty device list.
power_nm_managed_bridges() { # <bridge...>
  local devices device state bridge
  command -v nmcli >/dev/null 2>&1 || return 1
  devices="$(nmcli -t -f DEVICE,STATE device 2>/dev/null)" || return 1
  [ -n "$devices" ] || return 1
  while IFS=: read -r device state; do
    for bridge in "$@"; do
      if [ "$device" = "$bridge" ] && [ "$state" != unmanaged ]; then printf '%s\n' "$device"; fi
    done
  done <<< "$devices"
}

POWER_NM_GUARD_COMMAND="${POWER_NM_GUARD_COMMAND:-yard init}"

power_nm_boot_id() { cat /proc/sys/kernel/random/boot_id 2>/dev/null; }

# The guard's static content, as hostruntime.NetworkManagerGuardStatic (shared vectors in
# tests/fixtures/nm-guard-static): trimmed lines without comments or blank lines, and
# match-device without exact interface names (the Incus bridges, which need no reboot because
# each one is pinned unmanaged). The file is read through any symlink.
power_nm_guard_static_text() { # stdin: guard content -> its static content
  awk '
    { line = $0; gsub(/^[[:space:]]+|[[:space:]]+$/, "", line) }
    line == "" || line ~ /^#/ { next }
    {
      key = line; sub(/[[:space:]]*=.*/, "", key)
      if (key == "match-device" && index(line, "=") > 0) {
        value = substr(line, index(line, "=") + 1)
        count = split(value, entries, /[,;]/); kept = ""
        for (index_ = 1; index_ <= count; index_++) {
          entry = entries[index_]; gsub(/^[[:space:]]+|[[:space:]]+$/, "", entry)
          if (entry == "" || entry ~ /^interface-name:[A-Za-z0-9_.:-]+$/) continue
          kept = kept (kept == "" ? "" : ",") entry
        }
        line = "match-device=" kept
      }
      print line
    }
  '
}

power_nm_guard_text_hash() { # <guard content>
  power_nm_guard_static_text <<< "$1" | sha256sum | cut -d ' ' -f1
}

power_nm_guard_static_hash() { # <conf>: fails when the guard cannot be read
  local content
  content="$(cat -- "$1" 2>/dev/null)" || return 1
  power_nm_guard_text_hash "$content"
}

# Use the same native lstat as the Go reader, retaining nanoseconds on hosts whose stat
# command truncates them. Links, FIFOs and other non-regular files are never opened.
power_nm_file_id() { # <path>
  local engine="${SUBYARD_DISPATCHER_PATH:-${BASH_SOURCE[0]%/*}/../bin/yard}"
  [ -x "$engine" ] || return 1
  "$engine" _nm-guard-file-id "$1"
}

# The pure read-state rule, shared with hostruntime.NetworkManagerGuardState and checked on
# tests/fixtures/nm-guard-state.txt. A record binds one guard file (its identity) and its static
# content; without that binding the state is `unbound`, which init repairs by recording the file
# as unread. A bound record is loaded when it is `held` or names another boot (NetworkManager read
# the file when it started). Prints loaded, loaded-reboot (a held migration waiting for the
# reboot), unread-init, unread-migration or unbound.
power_nm_guard_state_rule() { # <record> <current boot> <file identity> <static hash>
  local boot file hash state kind extra
  read -r boot file hash state kind extra <<< "$1"
  # 0.31.0 used the caller's decimal separator for ctime. Only that spelling may differ.
  file="${file/,/.}"
  [ -n "$2" ] || { printf 'unread-init\n'; return; }
  if [ -n "$kind" ] && [ -z "$extra" ] && [ -n "$boot" ] && [ -n "$3" ] && [ "$file" = "$3" ] \
    && [ -n "$4" ] && [ "$hash" = "$4" ] \
    && { [ "$state" = held ] || [ "$state" = unread ]; } && { [ "$kind" = init ] || [ "$kind" = migration ]; }; then
    if [ "$boot" != "$2" ]; then printf 'loaded\n'; return; fi
    if [ "$state" = held ]; then
      [ "$kind" = migration ] && printf 'loaded-reboot\n' || printf 'loaded\n'
    else
      printf 'unread-%s\n' "$kind"
    fi
    return
  fi
  printf 'unbound\n'
}

# shellcheck disable=SC2120 # callers name another conf only in tests
power_nm_guard_state() { # [conf]: the read state of the guard on disk
  local conf="${1:-$POWER_NM_GUARD_CONF}" record='' hash boot file
  boot="$(power_nm_boot_id)" || boot=''
  [ -n "$boot" ] || { printf 'unread-init\n'; return; }
  # Subyard writes a regular file; a link could be retargeted and restored behind the record, and
  # the type is part of the identity read, so nothing else is ever opened.
  file="$(power_nm_file_id "$conf")" || { printf 'unbound\n'; return; }
  hash="$(power_nm_guard_static_hash "$conf")" || { printf 'unbound\n'; return; }
  # The identity read after the content: a concurrent rewrite changes it, never the reverse.
  [ "$(power_nm_file_id "$conf")" = "$file" ] || { printf 'unbound\n'; return; }
  if [ -e "$POWER_NM_GUARD_STATE" ] || [ -L "$POWER_NM_GUARD_STATE" ]; then
    { IFS= read -r record < "$POWER_NM_GUARD_STATE"; } 2>/dev/null || [ -n "$record" ] || { printf 'unbound\n'; return; }
  fi
  power_nm_guard_state_rule "$record" "$boot" "$file" "$hash"
}

power_nm_reboot_pending() { # a migrated guard waits for the host reboot
  case "$(power_nm_guard_state)" in loaded-reboot|unread-migration) return 0 ;; *) return 1 ;; esac
}

power_join() { # stdin lines -> one "; "-separated line
  local out='' line
  while IFS= read -r line; do [ -z "$line" ] || out+="${out:+; }$line"; done
  printf '%s' "$out"
}

power_join_comma() { # stdin lines -> one ", "-separated line
  local out='' line
  while IFS= read -r line; do [ -z "$line" ] || out+="${out:+, }$line"; done
  printf '%s' "$out"
}

power_nm_guard_effective() { # <bridge...>: every independent finding, next steps in order
  local config violations='' managed rc remedy='' reboot=0 next_step="$POWER_NM_GUARD_COMMAND"
  if power_nm_active; then :; else
    rc=$?; [ "$rc" -eq 1 ] && return 0
    return "$rc"
  fi
  if ! config="$(power_nm_print_config 2>/dev/null)"; then
    if [ "$(id -u)" -eq 0 ]; then
      violations="cannot read NetworkManager's effective configuration"
      remedy="fix 'NetworkManager --print-config', then "
    else
      violations="cannot read NetworkManager's effective configuration as root"
      remedy="check that 'sudo -n NetworkManager --print-config' works, then "
    fi
  elif ! violations="$(power_nm_config_violations "$@" <<< "$config")"; then
    violations="cannot validate NetworkManager's effective configuration with the Subyard engine"
  else
    if grep -Eq 'no \[device-subyard\]|match-device lacks' <<< "$violations"; then
      remedy="run yard init, then "
    elif [ -n "$violations" ]; then
      remedy="correct the NetworkManager configuration, then " reboot=1
    fi
  fi
  case "$(power_nm_guard_state)" in
    unread-init|unread-migration)
      violations+="${violations:+$'\n'}NetworkManager has not read the Subyard guard on disk since this boot began"
      reboot=1 ;;
    unbound)
      # Only init can tell what NetworkManager holds: it records the guard as unread.
      if { [ -e "$POWER_NM_GUARD_CONF" ] || [ -L "$POWER_NM_GUARD_CONF" ]; } && ! power_nm_file_id "$POWER_NM_GUARD_CONF" >/dev/null; then
        violations+="${violations:+$'\n'}the Subyard guard $POWER_NM_GUARD_CONF is not a regular file (a link, for example); init replaces it with a file"
      else
        violations+="${violations:+$'\n'}no Subyard record binds the guard on disk to what NetworkManager read"
      fi
      case "$remedy" in *'run yard init'*) ;; *) remedy+="run yard init, then " ;; esac
      reboot=1 ;;
  esac
  [ "$reboot" = 0 ] || remedy+="reboot the host once, then "
  if ! managed="$(power_nm_managed_bridges "$@")"; then
    violations+="${violations:+$'\n'}cannot read NetworkManager's devices with nmcli"
  elif [ -n "$managed" ]; then
    [ -n "$violations" ] || next_step="yard init"
    while IFS= read -r rc; do
      violations+="${violations:+$'\n'}NetworkManager manages yard bridge $rc"
    done <<< "$managed"
  fi
  [ -z "$violations" ] && return 0
  power_fail "NetworkManager guard is not effective: $(power_join <<< "$violations") — ${remedy}rerun $next_step"
}

# Subyard's own devices only: yard bridges, veths and Incus tap devices.
power_route_device_unsafe() { # <device> [bridge...]
  local dev="$1" bridge details
  shift
  for bridge in "$@"; do [ "$dev" = "$bridge" ] && return 0; done
  case "$dev" in veth*) return 0 ;; esac
  [[ "$dev" =~ ^tap.{8}$ ]] && return 0
  details="$(ip -d link show dev "$dev" 2>/dev/null)" || details=
  case " $details " in *' veth '*|*' veth@'*)
    # Incus gives the primary host interface this name inside a system container.
    if [ "$dev" = eth0 ] && [ "$(systemd-detect-virt --container 2>/dev/null)" = lxc ]; then return 1; fi
    return 0 ;;
  esac
  return 1
}

# Fail when any IPv4 default route points through an Incus/container interface. No default route is
# acceptable here: this predicate protects route ownership; it is not an Internet liveness check.
power_routes_safe() { # [bridge...]
  local routes line token expect_dev=0
  command -v ip >/dev/null 2>&1 \
    || { power_fail "ip is required for the host route guard"; return 1; }
  routes="$(ip -4 route show default 2>/dev/null)" \
    || { power_fail "cannot inspect host IPv4 default routes"; return 1; }
  while IFS= read -r line; do
    [ -n "$line" ] || continue
    expect_dev=0
    for token in $line; do
      if [ "$expect_dev" = 1 ]; then
        if power_route_device_unsafe "$token" "$@"; then
          power_fail "unsafe host default route uses '$token': $line"
          return 1
        fi
        expect_dev=0
      elif [ "$token" = dev ]; then
        expect_dev=1
      fi
    done
  done <<<"$routes"
  return 0
}

# Both guards always run, so a refusal names every independent problem.
power_host_safe() { # <bridge...>
  local refusals=()
  [ "$#" -gt 0 ] || { power_fail "power_host_safe needs at least one managed bridge"; return 1; }
  power_nm_guard_effective "$@" || refusals+=("$POWER_ERROR")
  power_routes_safe "$@" || refusals+=("$POWER_ERROR")
  [ "${#refusals[@]}" -eq 0 ] && return 0
  power_fail "$(printf '%s\n' "${refusals[@]}" | power_join)"
}

power_start_guarded() { # <project> <instance> <bridge...>
  local project="$1" instance="$2" current err
  shift 2
  power_host_safe "$@" || return 1
  if [ "${SUBYARD_ENGINE_CONTEXT:-}" = 1 ] && [ -n "${SUBYARD_DISPATCHER_PATH:-}" ] && [ -x "$SUBYARD_DISPATCHER_PATH" ]; then
    local publication_wait engine="${SUBYARD_DISPATCHER_PATH:-}"
    [ -n "$engine" ] && [ -x "$engine" ] || { power_fail 'optional publication engine is unavailable'; return 1; }
    publication_wait="$("$engine" _publications "$project" "$instance")" \
      || { power_fail 'could not reconcile optional owner publication'; return 1; }
    if [ -n "$publication_wait" ]; then
      printf 'Optional owner publication waiting for address: %s\n' "$publication_wait"
    fi
  fi
  current="$(power_state "$project" "$instance")" \
    || { power_fail "could not read the power state of $project/$instance from Incus; it was not started, retry"; return 1; }
  if [ "$current" != RUNNING ]; then
    # QEMU reads raw.qemu.conf only when it starts, and Incus refuses to change
    # it on a running VM: the engine writes the owner value of a stopped VM here.
    if [ "${YARD_KIND:-}" = vm ]; then
      local policy_engine="${SUBYARD_DISPATCHER_PATH:-}"
      [ -n "$policy_engine" ] && [ -x "$policy_engine" ] \
        || { power_fail 'VM start policy engine is unavailable'; return 1; }
      "$policy_engine" _vm-start-policy "$project" "$instance" "${SUBYARD_INCUS_SOCKET:-${INCUS_SOCKET:-}}" \
        || { power_fail "could not apply the VM QEMU device policy before starting $project/$instance"; return 1; }
    fi
    local output hint='' rc=0
    output="$(incus start "$instance" --project "$project" 2>&1)" || rc=$?
    [ -z "$output" ] || printf '%s\n' "$output" >&2
    if [ "$rc" -ne 0 ]; then
      if [ -x "${SUBYARD_DISPATCHER_PATH:-}" ]; then
        hint="$("$SUBYARD_DISPATCHER_PATH" _proxy-port-hint <<<"$output" 2>/dev/null)" || hint=''
      fi
      power_fail "failed to start $project/$instance${hint:+: $hint}"
      return 1
    fi
  fi
  if ! power_host_safe "$@"; then
    err="$POWER_ERROR"
    if incus stop "$instance" --project "$project" --force >/dev/null 2>&1; then
      POWER_ERROR="$err; $project/$instance was stopped fail-closed"
    else
      POWER_ERROR="$err; FAILED to stop unsafe $project/$instance"
    fi
    return 1
  fi
  if [ -n "${VM_CPU_WEIGHT:-}" ]; then
    local engine="${SUBYARD_DISPATCHER_PATH:-}" rc=0
    err='VM CPU scheduling failed'
    if [ -z "$engine" ] || [ ! -x "$engine" ]; then
      err='VM CPU scheduling engine is unavailable'
      rc=1
    else
      "$engine" _vm-cpu apply "$project" "$instance" "${SUBYARD_INCUS_SOCKET:-${INCUS_SOCKET:-}}" || rc=$?
    fi
    if [ "$rc" -ne 0 ]; then
      incus stop "$instance" --project "$project" --force >/dev/null 2>&1 \
        || { power_fail "$err; FAILED to stop $project/$instance"; return 1; }
      power_fail "$err; $project/$instance was stopped fail-closed"
      return 1
    fi
  fi
}

power_guest_start_failed() { # <project> <instance> <error>
  local project="$1" instance="$2" err="$3" current
  if [ -n "${VM_CPU_WEIGHT:-}" ]; then
    current="$(power_state "$project" "$instance")" || current=
    if [ "$current" != STOPPED ]; then
      if incus stop "$instance" --project "$project" --force >/dev/null 2>&1; then
        err="$err; $project/$instance was stopped fail-closed"
      else
        power_fail "$err; FAILED to stop $project/$instance"
        return 1
      fi
    fi
  fi
  power_fail "$err"
}

power_stop_instance() { # <project> <instance>
  local current
  current="$(power_state "$1" "$2")"
  case "$current" in
    RUNNING) incus stop "$2" --project "$1" ;;
    STOPPED) return 0 ;;
    *) power_fail "cannot stop $1/$2 from state '${current:-unknown}'"; return 1 ;;
  esac
}
