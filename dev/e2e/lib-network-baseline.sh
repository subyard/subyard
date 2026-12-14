#!/usr/bin/env bash
# A fixture owns the yard network policy only on a new host: no saved policy
# key and no Incus instance in any project, where its first yard init enables
# isolation. Callers record that before init and restore it on cleanup.

# Prints new or retained; fails when a read fails.
network_host_baseline() {
  local key value instances
  for key in network_policy network_pairs network_services; do
    value="$(incus project get default "user.subyard.$key")" || return
    [ -z "$value" ] || { echo retained; return 0; }
  done
  instances="$(incus list --all-projects --format csv -c n)" || return
  [ -z "$instances" ] && echo new || echo retained
}

# Restores the unsaved policy of a new host once the fixture's yards are gone
# and isolation is off: it refuses a policy that still binds a yard.
network_restore_new_host() {
  local key policy
  policy="$(incus project get default user.subyard.network_policy)" || return
  [ -z "$policy" ] || jq -e '(.isolation // false) == false and ((.bindings // []) | length == 0) and
    ((.pendingStart // []) | length == 0) and ((.removing // []) | length == 0)' <<<"$policy" >/dev/null || return
  for key in network_policy network_pairs network_services; do
    incus project unset default "user.subyard.$key" >/dev/null 2>&1 || true
    [ -z "$(incus project get default "user.subyard.$key")" ] || return
  done
}
