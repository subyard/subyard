#!/usr/bin/env bash
# Root provisioner for the inner VM backend.
set -euo pipefail

if ! declare -F subyard_download_https_atomic >/dev/null; then
  _subyard_e2e_lib_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../lib" && pwd)"
  # shellcheck source=scripts/lib/download.sh
  . "$_subyard_e2e_lib_dir/download.sh"
  unset _subyard_e2e_lib_dir
fi

run_with_progress() {
  local label="$1" ticker rc started=$SECONDS
  shift
  printf '  [ .. ] %s\n' "$label"
  (
    # A ticker that outlives a killed step must not keep the lease store locked.
    [ -z "${pool_lock_fd:-}" ] || exec {pool_lock_fd}>&-
    while sleep 10; do
      printf '  [ .. ] %s (still working, %ss elapsed)\n' "$label" "$((SECONDS - started))"
    done
  ) &
  ticker=$!
  if "$@"; then rc=0; else rc=$?; fi
  kill "$ticker" 2>/dev/null || true
  wait "$ticker" 2>/dev/null || true
  return "$rc"
}

inner_incus() {
  # This provisioner is executed with `bash -s`, so its stdin is the script body itself. Incus
  # create commands accept YAML on stdin; never let a child consume the remaining shell program.
  incus "$@" </dev/null
}

inner_apparmor_dropin() {
  printf '%s\n' "${SUBYARD_INNER_INCUS_APPARMOR_DROPIN:-/etc/systemd/system/incus.service.d/subyard-nested-e2e.conf}"
}

wait_inner_incus_active() {
  local _
  for _ in $(seq 1 30); do
    systemctl is-active --quiet incus.service && return 0
    sleep 1
  done
  return 1
}

reconcile_inner_incus_service() {
  local action="$1" attempt
  for attempt in 1 2 3; do
    if systemctl "$action" incus.service; then
      wait_inner_incus_active && return 0
    elif wait_inner_incus_active; then
      printf '  [warn] inner Incus recovered through systemd automatic restart\n' >&2
      return 0
    fi
    [ "$attempt" -lt 3 ] || break
    printf '  [warn] inner Incus %s failed; retrying start (%s/3)\n' \
      "$action" "$((attempt + 1))" >&2
    systemctl reset-failed incus.service >/dev/null 2>&1 || true
    action=start
  done
  systemctl --no-pager --full status incus.service >&2 || true
  journalctl -u incus.service -b --no-pager -n 120 >&2 || true
  return 1
}

# New leases are refused until SECONDS from now. The end is in the file, so an
# interrupted update opens the pool again by itself; the broker ignores an end
# more than 15 minutes away.
fence_test_vm_pool() {
  local fence="${E2E_VM_STATE_DIR:-/var/lib/subyard/test-vms}/leases.json.update-until"
  printf '%s\n' "$(($(date +%s) + $1))" > "$fence.new"
  mv -fT -- "$fence.new" "$fence"
}

open_test_vm_pool() {
  rm -f -- "${E2E_VM_STATE_DIR:-/var/lib/subyard/test-vms}/leases.json.update-until"
}

# A restart of the inner Incus breaks an acquire that is creating its VMs. Refuse
# new leases, then take the lease store's lock while no slot is provisioning: held
# leases keep running, and every broker request waits for release_test_vm_pool.
hold_test_vm_pool() {
  local store="${E2E_VM_STATE_DIR:-/var/lib/subyard/test-vms}/leases.json"
  local deadline=$((SECONDS + ${E2E_POOL_WAIT_SECONDS:-1800}))
  [ -z "${pool_lock_fd:-}" ] && [ -f "$store" ] || return 0
  exec {pool_lock_fd}>>"$store.lock"
  while :; do
    fence_test_vm_pool 120
    flock "$pool_lock_fd"
    if ! grep -Eq '"state": ?"provisioning"' "$store"; then
      fence_test_vm_pool "$((${E2E_POOL_HOLD_SECONDS:-600} + 60))"
      return 0
    fi
    flock -u "$pool_lock_fd"
    [ "$SECONDS" -lt "$deadline" ] || break
    sleep 2
  done
  open_test_vm_pool
  exec {pool_lock_fd}>&-
  pool_lock_fd=''
  printf 'test VMs are still being created; repeat yard update when the acquire has finished\n' >&2
  return 1
}

release_test_vm_pool() {
  open_test_vm_pool
  [ -n "${pool_lock_fd:-}" ] || return 0
  flock -u "$pool_lock_fd"
  exec {pool_lock_fd}>&-
  pool_lock_fd=''
}

# The wait before the engine is replaced. New leases stay refused for the few
# steps until the package step takes the pool again, and during a repair of packages.
wait_test_vm_pool() {
  hold_test_vm_pool
  [ -n "${pool_lock_fd:-}" ] || return 0
  fence_test_vm_pool 840
  flock -u "$pool_lock_fd"
  exec {pool_lock_fd}>&-
  pool_lock_fd=''
}

inner_apparmor_unit() {
  printf '%s\n' \
    '# Managed by Subyard: the outer yard profile remains the L0 security boundary.' \
    '[Service]' \
    'Environment=INCUS_SECURITY_APPARMOR=false' \
    'TimeoutStartSec=45s'
}

reconcile_inner_apparmor_compat() {
  local dropin temp changed=0
  dropin="$(inner_apparmor_dropin)"
  install -d -m 0755 "$(dirname "$dropin")"
  temp="$(mktemp)"
  inner_apparmor_unit > "$temp"
  if ! cmp -s "$temp" "$dropin"; then
    install -m 0644 "$temp" "$dropin"
    changed=1
  fi
  rm -f "$temp"

  systemctl daemon-reload
  systemctl enable incus.service >/dev/null
  if [ "$changed" = 1 ] && systemctl is-active --quiet incus.service; then
    # Incus reads INCUS_SECURITY_APPARMOR only at daemon startup. QEMU processes are independent
    # of the daemon, so this does not stop an already-running VM during an idempotent init rerun.
    hold_test_vm_pool
    reconcile_inner_incus_service restart
  else
    reconcile_inner_incus_service start
  fi
}

restore_inner_apparmor_default() {
  local dropin
  dropin="$(inner_apparmor_dropin)"
  [ -e "$dropin" ] || return 0
  rm -f "$dropin"
  systemctl daemon-reload
  if systemctl is-active --quiet incus.service; then
    systemctl restart incus.service
  fi
}

remove_group_member() {
  local user="$1" group="$2"
  getent group "$group" >/dev/null 2>&1 || return 0
  id -nG "$user" 2>/dev/null | tr ' ' '\n' | grep -Fx >/dev/null "$group" || return 0
  gpasswd -d "$user" "$group" >/dev/null
}

disable_agent_account() {
  local user="${E2E_AGENT_USER:-subyard-e2e-agent}" home="${E2E_AGENT_HOME:-/var/lib/subyard/e2e-agent}"
  local account
  for account in "$user" $(getent passwd | cut -d: -f1 | grep '^subyard-e2e-slot-' || true); do
    id -u "$account" >/dev/null 2>&1 || continue
    if command -v pkill >/dev/null 2>&1; then
      pkill -KILL -u "$account" >/dev/null 2>&1 || true
    fi
    userdel --remove "$account" >/dev/null 2>&1 || usermod --lock "$account" >/dev/null 2>&1 || true
  done
  rm -rf "$home" /var/lib/subyard/e2e-slots
  rm -f /usr/local/libexec/subyard/test-vms-authorized-key
}

disable_agent_sshd_policy() {
  local policy=/etc/ssh/sshd_config.d/90-subyard-e2e-agent.conf
  [ -e "$policy" ] || return 0
  rm -f "$policy"
  rm -f /etc/sudoers.d/subyard-test-vms-facade
  sshd -t
  systemctl reload ssh.service
}

# Optional output paths keep host-free callers inside their fixture.
# shellcheck disable=SC2120
reconcile_agent_sshd_policy() {
  local helper="${1:-/usr/local/libexec/subyard/test-vms-authorized-key}"
  local sudoers="${2:-/etc/sudoers.d/subyard-test-vms-facade}"
  local policy="${3:-/etc/ssh/sshd_config.d/90-subyard-e2e-agent.conf}"
  local grants="${4:-/var/lib/subyard/test-vms-grants}"
  # Only keys in the owner's grant list authenticate; the forced facade
  # attributes the lease to the granted yard ("-" is the owner host).
  {
    printf "#!/bin/sh\nset -eu\ngrants='%s'\n" "$grants"
    cat <<'EOF'
user="${1:-}"
key_type="${2:-}"
key_blob="${3:-}"
[ "$user" = "${E2E_AGENT_USER:-subyard-e2e-agent}" ] || exit 0
[ "$key_type" = ssh-ed25519 ] || exit 0
case "$key_blob" in '' | *[!A-Za-z0-9+/=]*) exit 0 ;; esac
[ -f "$grants" ] || exit 0
while read -r grantee type blob; do
  [ "$type" = "$key_type" ] && [ "$blob" = "$key_blob" ] || continue
  case "$grantee" in -) ;; '' | [!a-z0-9]* | *[!a-z0-9_-]*) exit 0 ;; esac
  printf 'restrict,command="sudo -n /usr/local/libexec/subyard/test-vms-inner _test-vms-facade %s" %s %s\n' \
    "$grantee" "$key_type" "$key_blob"
  exit 0
done < "$grants"
EOF
  } > "$helper"
  chmod 0755 "$helper"
  cat > "$sudoers" <<'EOF'
Defaults:subyard-e2e-agent env_keep += "SSH_ORIGINAL_COMMAND"
subyard-e2e-agent ALL=(root) NOPASSWD: /usr/local/libexec/subyard/test-vms-inner _test-vms-facade *
EOF
  chmod 0440 "$sudoers"
  visudo -cf "$sudoers" >/dev/null
  install -d -m 0755 "$(dirname "$policy")"
  cat > "$policy" <<'EOF'
# Managed by Subyard; key authentication only.
PasswordAuthentication no
KbdInteractiveAuthentication no
Match User subyard-e2e-agent
    AuthorizedKeysFile none
    AuthorizedKeysCommand /usr/local/libexec/subyard/test-vms-authorized-key %u %t %k
    AuthorizedKeysCommandUser nobody
EOF
  chmod 0644 "$policy"
  sshd -t
  systemctl reload ssh.service
}

reconcile_agent_account() {
  local user="$E2E_AGENT_USER" home="$E2E_AGENT_HOME" primary group directory keys
  if ! id -u "$user" >/dev/null 2>&1; then
    useradd --system --create-home --home-dir "$home" --shell /bin/sh "$user"
  fi
  # Unlock key login with an invalid password hash; sshd disables password login.
  usermod --home "$home" --shell /bin/sh --password x "$user"
  primary="$(id -gn "$user")"
  while IFS= read -r group; do
    [ -n "$group" ] && [ "$group" != "$primary" ] || continue
    gpasswd -d "$user" "$group" >/dev/null
  done < <(id -nG "$user" | tr ' ' '\n')
  for directory in "$home" "$home/.ssh"; do
    if [ -e "$directory" ] || [ -L "$directory" ]; then
      [ -d "$directory" ] && [ ! -L "$directory" ] \
        || { printf 'agent account directory %s is unsafe\n' "$directory" >&2; return 1; }
    fi
  done
  install -d -m 0755 -o root -g root "$home"
  install -d -m 0750 -o root -g "$primary" "$home/.ssh"
  keys="$home/.ssh/authorized_keys"
  if [ -e "$keys" ] || [ -L "$keys" ]; then
    [ -f "$keys" ] && [ ! -L "$keys" ] &&
      [ "$(stat -c '%u:%h' "$keys")" = 0:1 ] \
      || { printf 'agent authorized_keys is unsafe\n' >&2; return 1; }
    chmod 0640 "$keys"
    chown root:"$primary" "$keys"
  else
    install -m 0640 -o root -g "$primary" /dev/null "$keys"
  fi
}

retire_agent_static_keys() {
  local user="$E2E_AGENT_USER" home="$E2E_AGENT_HOME" primary keys candidate
  id -u "$user" >/dev/null 2>&1 \
    || { printf 'agent account disappeared before key retirement\n' >&2; return 1; }
  primary="$(id -gn "$user")"
  keys="$home/.ssh/authorized_keys"
  [ -d "$home" ] && [ ! -L "$home" ] &&
    [ -d "$home/.ssh" ] && [ ! -L "$home/.ssh" ] &&
    [ -f "$keys" ] && [ ! -L "$keys" ] &&
    [ "$(stat -c '%U:%G:%a:%h' "$keys")" = "root:$primary:640:1" ] \
    || { printf 'agent authorized_keys changed before retirement\n' >&2; return 1; }
  candidate="$(mktemp "$home/.ssh/.authorized_keys.XXXXXX")"
  if ! chmod 0640 "$candidate" ||
     ! chown root:"$primary" "$candidate" ||
     ! mv -fT -- "$candidate" "$keys"; then
    rm -f -- "$candidate"
    return 1
  fi
}

slot_home_has_managed_marker() {
  local home="$1" marker="$1/.subyard-managed"
  [ -f "$marker" ] \
    && [ ! -L "$marker" ] \
    && [ "$(stat -c '%u:%g:%a' "$marker")" = 0:0:644 ] \
    && [ "$(cat "$marker" 2>/dev/null || true)" = test-vms-v1 ]
}

legacy_slot_home_is_recognizable() {
  local home="$1" ssh_dir="$1/.ssh" keys="$1/.ssh/authorized_keys"
  local ssh_gid keys_gid
  [ -d "$home" ] && [ ! -L "$home" ] \
    && [ "$(stat -c '%u:%g:%a' "$home")" = 0:0:755 ] \
    && [ -d "$ssh_dir" ] && [ ! -L "$ssh_dir" ] \
    && [ "$(stat -c '%u:%a' "$ssh_dir")" = 0:750 ] \
    && [ -f "$keys" ] && [ ! -L "$keys" ] && [ ! -s "$keys" ] \
    && [ "$(stat -c '%u:%a' "$keys")" = 0:640 ] \
    || return 1
  ssh_gid="$(stat -c '%g' "$ssh_dir")"
  keys_gid="$(stat -c '%g' "$keys")"
  [ "$ssh_gid" = "$keys_gid" ] && [ "$ssh_gid" -ne 0 ]
}

# Optional output paths keep host-free callers inside their fixture.
# shellcheck disable=SC2120
reconcile_slot_accounts() {
  local slot user home primary entry actual_home actual_shell created
  local homes="${1:-/var/lib/subyard/e2e-slots}"
  for slot in $(seq 1 "$E2E_VM_SLOT_COUNT"); do
    user="subyard-e2e-slot-$slot"
    home="$homes/$slot"
    created=0
    if id -u "$user" >/dev/null 2>&1; then
      entry="$(getent passwd "$user")" \
        || { printf 'cannot inspect existing slot account %s\n' "$user" >&2; return 1; }
      IFS=: read -r _ _ _ _ _ actual_home actual_shell <<<"$entry"
      [ "$actual_home" = "$home" ] && [ "$actual_shell" = /bin/sh ] \
        || { printf 'existing slot account %s is not Subyard-shaped\n' "$user" >&2; return 1; }
      [ -e "$home" ] \
        || { printf 'existing slot account %s has no managed home\n' "$user" >&2; return 1; }
    else
      if [ -e "$home" ]; then
        if [ -e "$home/.subyard-managed" ] || [ -L "$home/.subyard-managed" ]; then
          slot_home_has_managed_marker "$home" \
            || { printf 'existing slot home %s is not Subyard-managed\n' "$home" >&2; return 1; }
        else
          legacy_slot_home_is_recognizable "$home" \
            || { printf 'existing slot home %s is not Subyard-managed\n' "$home" >&2; return 1; }
        fi
      fi
      useradd --system --create-home --home-dir "$home" --shell /bin/sh "$user"
      created=1
    fi
    if [ -e "$home/.subyard-managed" ] || [ -L "$home/.subyard-managed" ]; then
      slot_home_has_managed_marker "$home" \
        || { printf 'slot home %s has an unexpected managed marker\n' "$home" >&2; return 1; }
    elif [ "$created" = 0 ] && [ -e "$home" ]; then
      # Upgrade only the exact pre-marker layout created by older test-vms
      # releases. A merely colliding account or directory is never adopted.
      legacy_slot_home_is_recognizable "$home" \
        || { printf 'legacy slot home %s is not safely recognizable\n' "$home" >&2; return 1; }
    fi
    usermod --home "$home" --shell /bin/sh --password x "$user"
    primary="$(id -gn "$user")"
    install -d -m 0755 -o root -g root "$home"
    install -d -m 0750 -o root -g "$primary" "$home/.ssh"
    touch "$home/.ssh/authorized_keys"
    chmod 0640 "$home/.ssh/authorized_keys"
    chown root:"$primary" "$home/.ssh/authorized_keys"
    printf 'test-vms-v1\n' > "$home/.subyard-managed"
    chmod 0644 "$home/.subyard-managed"
    chown root:root "$home/.subyard-managed"
  done
}

reconcile_test_vm_state_directory() {
  if [ "$(id -u)" = 0 ]; then
    install -d -m 0700 -o root -g root "$E2E_VM_STATE_DIR"
  else
    install -d -m 0700 "$E2E_VM_STATE_DIR"
  fi
  # Five digits clear legacy setgid on the existing 2770 directory.
  chmod 00700 "$E2E_VM_STATE_DIR"
  # writeJSONAtomic creates root-owned 0600 .lease-state.* files and renames them concurrently.
  # Leave only those transient files out of the legacy permission repair.
  if [ "$(id -u)" = 0 ]; then
    find "$E2E_VM_STATE_DIR" -ignore_readdir_race -mindepth 1 -maxdepth 1 \
      ! -name '.lease-state.*' -type f \
      -exec chown root:root -- {} + -exec chmod 0600 -- {} +
  else
    find "$E2E_VM_STATE_DIR" -ignore_readdir_race -mindepth 1 -maxdepth 1 \
      ! -name '.lease-state.*' -type f \
      -exec chmod 0600 -- {} +
  fi
}

# Optional output paths keep host-free callers inside their fixture.
# shellcheck disable=SC2120
install_inner_firewall() {
  local helper="${1:-/usr/local/libexec/subyard/test-vms-firewall}"
  local service="${2:-/etc/systemd/system/subyard-test-vms-firewall.service}"
  cat > "$helper" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
case "${1:-}" in
  apply)
    nft delete table inet subyard_e2e >/dev/null 2>&1 || true
    nft -f - <<'RULES'
table inet subyard_e2e {
  chain input {
    type filter hook input priority -10; policy accept;
    iifname "e2e-vm-net-*" ct direction reply ct state established,related accept
    iifname "e2e-vm-net-*" udp dport { 53, 67 } accept
    iifname "e2e-vm-net-*" tcp dport 53 accept
    iifname "e2e-vm-net-*" drop
  }
  chain forward {
    type filter hook forward priority -10; policy accept;
    iifname "e2e-vm-net-*" oifname "e2e-vm-net-*" drop
  }
}
RULES
    ;;
  remove) nft delete table inet subyard_e2e >/dev/null 2>&1 || true ;;
  *) printf 'usage: test-vms-firewall apply|remove\n' >&2; exit 2 ;;
esac
EOF
  chmod 0755 "$helper"
  cat > "$service" <<'EOF'
[Unit]
Description=Isolate disposable nested VMs from the privileged yard
After=network-online.target incus.service
Wants=network-online.target

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/local/libexec/subyard/test-vms-firewall apply
ExecStop=/usr/local/libexec/subyard/test-vms-firewall remove

[Install]
WantedBy=multi-user.target
EOF
  systemctl daemon-reload
  systemctl enable --now subyard-test-vms-firewall.service
  "$helper" apply
}

disable_inner_firewall() {
  systemctl disable --now subyard-test-vms-firewall.service >/dev/null 2>&1 || true
  if command -v nft >/dev/null 2>&1; then
    nft delete table inet subyard_e2e >/dev/null 2>&1 || true
  fi
}

remove_stale_inner_pool() {
  # A /srv volume kept by `teardown --keep-data` can still hold the inner pool from before it moved
  # to the default path. Remove that directory only while no inner pool uses it.
  # Compare resolved paths, so another spelling or a symlink to the old pool still counts as in use.
  local pools pool source
  [ -d /srv/incus-e2e ] && [ ! -L /srv/incus-e2e ] || return 0
  pools="$(inner_incus storage list --format csv -c n)" || return 1
  [ -n "$pools" ] || return 0
  for pool in $pools; do
    source="$(inner_incus storage get "$pool" source)" || return 1
    [ -n "$source" ] || return 0
    source="$(realpath -m -- "$source")" || return 1
    case "$source" in
      /srv/incus-e2e | /srv/incus-e2e/*) return 0 ;;
    esac
  done
  rm -rf --one-file-system -- /srv/incus-e2e
  printf '  [ ok ] removed the stale inner pool under /srv/incus-e2e\n'
}

# Bridges from an older provisioner or broker still request Incus' filter rules. Turn them off on
# incusbr0 and on the broker's marked slot networks. Without the filter, Incus no longer rejects
# forwarding for a bridge with routing turned off, so such a bridge is refused instead of changed.
# Incus retries a bridge that failed to start once a minute with its current configuration. Wait
# for that work instead of restarting the daemon, whose restart would also drain held leases.
reconcile_inner_bridge_firewalls() {
  local names name marker firewall routing down attempt bridges=()
  names="$(inner_incus network list --project default --format csv -c n)" || return 1
  while IFS= read -r name; do
    case "$name" in
      incusbr0) ;;
      e2e-vm-net-*)
        marker="$(inner_incus network get "$name" user.subyard.managed --project default)" || return 1
        [ "$marker" = test-vms-v1 ] || continue ;;
      *) continue ;;
    esac
    bridges+=("$name")
    firewall="$(inner_incus network get "$name" ipv4.firewall --project default)" || return 1
    case "${firewall,,}" in false | 0 | no | off) continue ;; esac
    routing="$(inner_incus network get "$name" ipv4.routing --project default)" || return 1
    case "${routing,,}" in
      false | 0 | no | off)
        printf 'inner network %s turns ipv4.routing off, which needs the Incus bridge filter; unset it\n' \
          "$name" >&2
        return 1 ;;
    esac
    inner_incus network set "$name" ipv4.firewall=false --project default || return 1
  done <<<"$names"
  [ "${#bridges[@]}" -gt 0 ] || return 0
  for attempt in $(seq 0 36); do
    [ "$attempt" = 0 ] || sleep 5
    down="$(inner_bridges_down "${bridges[@]}")" || return 1
    [ -n "$down" ] || return 0
    [ "$attempt" != 0 ] || printf '  [ .. ] waiting for Incus to start bridges:%s\n' "$down"
  done
  printf 'inner Incus bridges did not start:%s\n' "$down" >&2
  return 1
}

# Print each listed bridge that is not CREATED on this server; fail when the states cannot be read.
inner_bridges_down() {
  local states name state
  states="$(inner_incus network list --project default --format csv -c ns)" || return 1
  for name in "$@"; do
    state="$(awk -F, -v name="$name" '$1 == name { print $2 }' <<<"$states")"
    [ "${state^^}" = CREATED ] || printf ' %s' "$name"
  done
}

reconcile_inner_incus() {
  local output

  # Build the three bootstrap resources independently so a network failure never strands the
  # daemon halfway through one monolithic `incus admin init`. Nested AppArmor can deny dnsmasq's
  # syslog socket; retry that one resource with a log inside Incus' own allowed state directory.

  # Keep the pool at Incus' default path on the yard root: newer Incus builds cannot remount
  # instance disks read-only below the nosuid /srv device of a nested container.
  if ! inner_incus storage show default --project default >/dev/null 2>&1; then
    inner_incus storage create default dir --project default
  fi
  remove_stale_inner_pool

  # Incus' own bridge filter rules include a UDP checksum rewrite. Kernels that refuse nftables
  # payload writes from a non-initial user namespace fail the whole bridge setup with EPERM in an
  # unprivileged yard. Those rules only accept traffic; the bridge keeps NAT and DHCP without them.
  if ! inner_incus network show incusbr0 --project default >/dev/null 2>&1; then
    if ! output="$(inner_incus network create incusbr0 ipv4.address=auto ipv6.address=none \
      ipv4.firewall=false --project default 2>&1)"; then
      case "$output" in
        *"cannot open log"*)
          inner_incus network create incusbr0 ipv4.address=auto ipv6.address=none \
            ipv4.firewall=false \
            raw.dnsmasq=log-facility=/var/lib/incus/networks/incusbr0/dnsmasq.log \
            --project default ;;
        *) printf '%s\n' "$output" >&2; return 1 ;;
      esac
    fi
  fi
  reconcile_inner_bridge_firewalls || return 1

  inner_incus profile show default --project default >/dev/null 2>&1 \
    || inner_incus profile create default --project default
  if ! inner_incus profile device list default --project default 2>/dev/null | grep -x root >/dev/null; then
    inner_incus profile device add default root disk pool=default path=/ --project default
  fi
  if ! inner_incus profile device list default --project default 2>/dev/null | grep -x eth0 >/dev/null; then
    inner_incus profile device add default eth0 nic network=incusbr0 --project default
  fi
}

reconcile_inner_zabbly_repo() {
  local suite arch
  suite="$(. /etc/os-release && printf '%s' "${UBUNTU_CODENAME:-${VERSION_CODENAME:-}}")"
  [ -n "$suite" ] || { printf 'cannot resolve apt suite for the Incus LTS repository\n' >&2; return 1; }
  arch="$(dpkg --print-architecture)"
  install -d -m 0755 /etc/apt/keyrings
  if [ ! -s /etc/apt/keyrings/zabbly.asc ]; then
    subyard_download_https_atomic \
      https://pkgs.zabbly.com/key.asc /etc/apt/keyrings/zabbly.asc 0644 root root
  fi
  cat > /etc/apt/sources.list.d/zabbly-incus-lts-6.0.sources <<EOF
Enabled: yes
Types: deb
URIs: https://pkgs.zabbly.com/incus/lts-6.0
Suites: $suite
Components: main
Architectures: $arch
Signed-By: /etc/apt/keyrings/zabbly.asc
EOF
  chmod 0644 /etc/apt/sources.list.d/zabbly-incus-lts-6.0.sources
}

# Optional output paths keep host-free callers inside their fixture.
# shellcheck disable=SC2120
prepare_test_vm_config() {
  local config_dir="${1:-/etc/subyard}"
  : "${NESTED_E2E_VMS:=0}"
  : "${DEV_USER:=dev}"
  # The engine resolves admission budgets before streaming this adapter.
  for e2e_budget_name in E2E_DISK_BUDGET E2E_CACHE_BUDGET E2E_DISK_RESERVE E2E_MEMORY_RESERVE E2E_VM_OVERHEAD; do
    [ -n "${!e2e_budget_name:-}" ] || { printf 'missing %s\n' "$e2e_budget_name" >&2; exit 1; }
  done
  E2E_RECIPE_ROOT=/usr/local/libexec/subyard/e2e-recipes
  : "${E2E_VM_IMAGE:=images:debian/13/cloud}"
  : "${E2E_VM_CPU:=4}"
  : "${E2E_VM_MEMORY:=4GiB}"
  : "${E2E_VM_DISK:=20GiB}"
  : "${E2E_VM_SLOT_COUNT:=2}"
  : "${E2E_VM_BOOT_TIMEOUT:=300}"
  : "${E2E_VM_MAX_CPU:=auto}"
  : "${E2E_VM_MAX_MEMORY:=12GiB}"
  : "${E2E_VM_MAX_DISK:=100GiB}"
  : "${E2E_VM_STATE_DIR:=/var/lib/subyard/test-vms}"
  : "${E2E_BROKER_SOURCE:=test-yard}"
  : "${E2E_AGENT_USER:=subyard-e2e-agent}"
  : "${E2E_AGENT_HOME:=/var/lib/subyard/e2e-agent}"
  : "${E2E_AGENT_PUBLIC_KEY:=}"

  case "$NESTED_E2E_VMS" in 0 | 1) ;; *) printf 'invalid NESTED_E2E_VMS\n' >&2; exit 1 ;; esac
  [[ "$DEV_USER" =~ ^[a-z_][a-z0-9_-]*$ ]] || { printf 'invalid DEV_USER\n' >&2; exit 1; }
  [[ "$E2E_VM_CPU" =~ ^[1-9][0-9]*$ ]] || { printf 'invalid E2E_VM_CPU\n' >&2; exit 1; }
  [[ "$E2E_VM_MEMORY" =~ ^[1-9][0-9]*(MiB|GiB)$ ]] || { printf 'invalid E2E_VM_MEMORY\n' >&2; exit 1; }
  [[ "$E2E_VM_DISK" =~ ^[1-9][0-9]*(MiB|GiB)$ ]] || { printf 'invalid E2E_VM_DISK\n' >&2; exit 1; }
  [[ "$E2E_VM_MAX_CPU" =~ ^(auto|[1-9][0-9]*)$ ]] || { printf 'invalid E2E_VM_MAX_CPU\n' >&2; exit 1; }
  [[ "$E2E_VM_MAX_MEMORY" =~ ^[1-9][0-9]*(MiB|GiB)$ ]] || { printf 'invalid E2E_VM_MAX_MEMORY\n' >&2; exit 1; }
  [[ "$E2E_VM_MAX_DISK" =~ ^[1-9][0-9]*(MiB|GiB)$ ]] || { printf 'invalid E2E_VM_MAX_DISK\n' >&2; exit 1; }
  for e2e_budget_name in E2E_DISK_BUDGET E2E_CACHE_BUDGET E2E_DISK_RESERVE E2E_MEMORY_RESERVE E2E_VM_OVERHEAD; do
    if [ "$e2e_budget_name" = E2E_DISK_BUDGET ] && [ "${!e2e_budget_name}" = 0GiB ]; then continue; fi
    [[ "${!e2e_budget_name}" =~ ^[1-9][0-9]*(MiB|GiB)$ ]] \
      || { printf 'invalid %s\n' "$e2e_budget_name" >&2; exit 1; }
  done
  case "$E2E_VM_DISK" in
    *GiB) e2e_disk_mib=$(( ${E2E_VM_DISK%GiB} * 1024 )) ;;
    *MiB) e2e_disk_mib=${E2E_VM_DISK%MiB} ;;
  esac
  [ "$e2e_disk_mib" -ge 10240 ] \
    || { printf 'E2E_VM_DISK must be at least 10GiB\n' >&2; exit 1; }
  case "$E2E_VM_IMAGE" in '' | -* | *[!A-Za-z0-9._:/@+-]*) printf 'invalid E2E_VM_IMAGE\n' >&2; exit 1 ;; esac
  [[ "$E2E_VM_SLOT_COUNT" =~ ^[1-9][0-9]*$ ]] \
    || { printf 'invalid E2E_VM_SLOT_COUNT\n' >&2; exit 1; }
  [[ "$E2E_VM_BOOT_TIMEOUT" =~ ^[0-9]+$ ]] \
    && [ "$E2E_VM_BOOT_TIMEOUT" -ge 30 ] && [ "$E2E_VM_BOOT_TIMEOUT" -le 1800 ] \
    || { printf 'invalid E2E_VM_BOOT_TIMEOUT\n' >&2; exit 1; }
  case "$E2E_VM_STATE_DIR" in /var/lib/subyard/*) ;; *) printf 'unsafe E2E_VM_STATE_DIR\n' >&2; exit 1 ;; esac
  case "$E2E_BROKER_SOURCE" in
    ''|*$'\n'*|*$'\r'*|*$'\t'*) printf 'unsafe E2E_BROKER_SOURCE\n' >&2; exit 1 ;;
  esac
  [ "${#E2E_BROKER_SOURCE}" -le 96 ] || { printf 'unsafe E2E_BROKER_SOURCE\n' >&2; exit 1; }
  case "$E2E_AGENT_USER" in '' | -* | *[!a-z0-9_-]*) printf 'invalid E2E_AGENT_USER\n' >&2; exit 1 ;; esac
  case "$E2E_AGENT_HOME" in /var/lib/subyard/*) ;; *) printf 'unsafe E2E_AGENT_HOME\n' >&2; exit 1 ;; esac
  if [ -n "$E2E_AGENT_PUBLIC_KEY" ]; then
    [[ "$E2E_AGENT_PUBLIC_KEY" != *$'\n'* && "$E2E_AGENT_PUBLIC_KEY" != *$'\r'* ]] \
      || { printf 'E2E_AGENT_PUBLIC_KEY must be one line\n' >&2; exit 1; }
    [[ "$E2E_AGENT_PUBLIC_KEY" =~ ^ssh-ed25519[[:space:]][A-Za-z0-9+/=]+([[:space:]].*)?$ ]] \
      || { printf 'E2E_AGENT_PUBLIC_KEY must be an Ed25519 public key\n' >&2; exit 1; }
    agent_key_check="$(mktemp)"
    read -r agent_key_type agent_key_blob _agent_key_comment <<<"$E2E_AGENT_PUBLIC_KEY"
    printf '%s %s\n' "$agent_key_type" "$agent_key_blob" > "$agent_key_check"
    if ! ssh-keygen -l -f "$agent_key_check" >/dev/null 2>&1; then
      rm -f "$agent_key_check"
      printf 'E2E_AGENT_PUBLIC_KEY is not a valid Ed25519 public key\n' >&2
      exit 1
    fi
    rm -f "$agent_key_check"
  fi

  install -d -m 0755 "$config_dir"
  config_candidate="$(mktemp "$config_dir/.test-vms.env.XXXXXX")"
  trap 'rm -f -- "$config_candidate"' EXIT
  {
    printf 'NESTED_E2E_VMS=%q\n' "$NESTED_E2E_VMS"
    printf 'DEV_USER=%q\n' "$DEV_USER"
    printf 'E2E_DISK_BUDGET=%q\n' "$E2E_DISK_BUDGET"
    printf 'E2E_CACHE_BUDGET=%q\n' "$E2E_CACHE_BUDGET"
    printf 'E2E_DISK_RESERVE=%q\n' "$E2E_DISK_RESERVE"
    printf 'E2E_MEMORY_RESERVE=%q\n' "$E2E_MEMORY_RESERVE"
    printf 'E2E_VM_OVERHEAD=%q\n' "$E2E_VM_OVERHEAD"
    printf 'E2E_RECIPE_ROOT=%q\n' "$E2E_RECIPE_ROOT"
    printf 'E2E_VM_IMAGE=%q\n' "$E2E_VM_IMAGE"
    printf 'E2E_VM_CPU=%q\n' "$E2E_VM_CPU"
    printf 'E2E_VM_MEMORY=%q\n' "$E2E_VM_MEMORY"
    printf 'E2E_VM_DISK=%q\n' "$E2E_VM_DISK"
    printf 'E2E_VM_SLOT_COUNT=%q\n' "$E2E_VM_SLOT_COUNT"
    printf 'E2E_VM_BOOT_TIMEOUT=%q\n' "$E2E_VM_BOOT_TIMEOUT"
    printf 'E2E_VM_MAX_CPU=%q\n' "$E2E_VM_MAX_CPU"
    printf 'E2E_VM_MAX_MEMORY=%q\n' "$E2E_VM_MAX_MEMORY"
    printf 'E2E_VM_MAX_DISK=%q\n' "$E2E_VM_MAX_DISK"
    printf 'E2E_VM_STATE_DIR=%q\n' "$E2E_VM_STATE_DIR"
    printf 'E2E_BROKER_SOURCE=%q\n' "$E2E_BROKER_SOURCE"
    printf 'E2E_AGENT_USER=%q\n' "$E2E_AGENT_USER"
    printf 'E2E_AGENT_HOME=%q\n' "$E2E_AGENT_HOME"
    printf 'E2E_AGENT_PUBLIC_KEY=%q\n' "$E2E_AGENT_PUBLIC_KEY"
  } > "$config_candidate"
  chmod 0644 "$config_candidate"
}

version_ok() {
  command -v incus >/dev/null 2>&1 \
    && dpkg --compare-versions "$(incus --version 2>/dev/null)" ge 6.0.7
}

INNER_PACKAGES=(incus qemu-system-x86 qemu-utils ovmf openssh-client nftables genisoimage)

# Fetch the packages without installing them, so a dead source changes nothing.
download_inner_packages() {
  if ! version_ok; then
    reconcile_inner_zabbly_repo
  fi
  export DEBIAN_FRONTEND=noninteractive
  run_with_progress "updating inner VM backend packages" apt-get update -qq
  run_with_progress "downloading inner Incus and QEMU" \
    apt-get install --download-only -y -qq --no-install-recommends "${INNER_PACKAGES[@]}"
}

# An interrupted installation leaves only packages to configure. An unknown plan
# counts as a change.
inner_packages_change() {
  local plan
  plan="$(apt-get -s install --no-install-recommends "${INNER_PACKAGES[@]}")" || return 0
  grep -Eq '^(Inst|Conf|Remv) ' <<<"$plan"
}

# The caller announces the wait and closes the pool only for a restart.
report_inner_incus_restart() {
  if inner_packages_change || ! inner_apparmor_unit | cmp -s - "$(inner_apparmor_dropin)"; then
    printf 'inner-incus=restarts\n'
  fi
}

# Broker requests wait while the pool is held. Two of its minutes are left for the
# start of Incus, so a client does not give up its lease.
install_inner_packages() {
  local limit=() rc=0
  [ -z "${pool_lock_fd:-}" ] || limit=(timeout -k 10 "$((${E2E_POOL_HOLD_SECONDS:-600} - 120))")
  "${limit[@]}" apt-get install -y -qq --no-install-recommends "${INNER_PACKAGES[@]}" || rc=$?
  case "$rc" in
    124|137)
      printf 'the installation of the inner packages took too long and was stopped; repeat yard update\n' >&2
      # guest-work.sh lets the next run repair the packages only after a status of a signal.
      return 143 ;;
  esac
  return "$rc"
}

reconcile_inner_packages() {
  [ "${E2E_PROVISION_STEP:-all}" = install ] || download_inner_packages
  export DEBIAN_FRONTEND=noninteractive
  if inner_packages_change; then
    run_with_progress "waiting for test VMs that are being created" hold_test_vm_pool
  fi
  run_with_progress "installing inner Incus and QEMU" install_inner_packages
  apt-get clean
  command -v mkisofs >/dev/null 2>&1 \
    || { printf 'mkisofs is required for VM cloud-init metadata disks\n' >&2; exit 1; }
  version_ok || { printf 'Incus 6.0.7 or newer is required inside the yard\n' >&2; exit 1; }
}

reconcile_test_vm_access() {
  getent group incus-admin >/dev/null 2>&1 || groupadd --system incus-admin
  id -u "$DEV_USER" >/dev/null 2>&1 || { printf 'yard user is missing: %s\n' "$DEV_USER" >&2; exit 1; }
  getent group yard >/dev/null 2>&1 || groupadd --system yard
  remove_group_member "$DEV_USER" incus-admin
  remove_group_member "$DEV_USER" yard
  reconcile_test_vm_state_directory
  reconcile_agent_account
  reconcile_slot_accounts
  reconcile_agent_sshd_policy
  retire_agent_static_keys
}

# Written before the packages: a package upgrade restarts Incus, and a unit
# that requires it would stop with it and drain every lease. An optional output
# path keeps host-free callers inside their fixture.
# shellcheck disable=SC2120
write_test_vm_broker_units() {
  local system_dir="${1:-/etc/systemd/system}"
  # This top-level slice contains only broker workers. The Go entrypoint
  # execs systemd-run as the stdio transport; PID1 starts each real worker inside
  # the slice. Existing SSH/lifecycle transport ceilings remain in place, and
  # Incus guests and builders are daemon-created outside the process budget.
  cat > "$system_dir/subyardtestvms.slice" <<'EOF'
[Unit]
Description=Subyard test VM broker process memory budget

[Slice]
MemoryAccounting=yes
MemoryMax=2G
MemorySwapMax=2G
EOF

  # Container images may reset LoadCredential in a type-wide LXC drop-in.
  # Restore only this worker family's credential after that reset, preserving
  # every other image/operator setting. %N binds the source to the exact unit.
  install -d -m 0755 "$system_dir/subyard-test-vms-worker-.service.d"
  cat > "$system_dir/subyard-test-vms-worker-.service.d/zzzz-subyard-credentials.conf" <<'EOF'
[Service]
LoadCredential=subyard-broker-request:/run/subyard-test-vms-workers/%N.json
EOF
  chmod 0644 "$system_dir/subyard-test-vms-worker-.service.d/zzzz-subyard-credentials.conf"

  systemctl disable --now subyard-test-vms-gc.timer >/dev/null 2>&1 || true
  rm -f "$system_dir/subyard-test-vms-gc.service" \
    "$system_dir/subyard-test-vms-gc.timer"
  cat > "$system_dir/subyard-test-vms-lease-reaper.service" <<'EOF'
[Unit]
Description=Fence expired Subyard test VM leases
After=incus.service subyardtestvms.slice
Wants=incus.service
Requires=subyardtestvms.slice

[Service]
Type=oneshot
Slice=subyardtestvms.slice
ExecStart=/usr/local/libexec/subyard/test-vms-inner _test-vms-worker gc
EOF
  cat > "$system_dir/subyard-test-vms-lease-reaper.timer" <<'EOF'
[Unit]
Description=Check Subyard test VM lease heartbeats

[Timer]
OnBootSec=1min
OnUnitActiveSec=1min
Persistent=true

[Install]
WantedBy=timers.target
EOF
  cat > "$system_dir/subyard-test-vms-broker.service" <<'EOF'
[Unit]
Description=Subyard test VM lease broker lifecycle
After=incus.service subyardtestvms.slice
Wants=incus.service
Requires=subyardtestvms.slice

[Service]
Type=oneshot
Slice=subyardtestvms.slice
RemainAfterExit=yes
ExecStart=/usr/local/libexec/subyard/test-vms-inner _test-vms-worker broker-start
ExecStart=/usr/local/libexec/subyard/test-vms-inner _test-vms-worker gc
ExecStop=/usr/local/libexec/subyard/test-vms-inner _test-vms-worker drain-all
TimeoutStopSec=10min

[Install]
WantedBy=multi-user.target
EOF
  systemctl daemon-reload
}

# shellcheck disable=SC2120
reconcile_test_vm_broker() {
  local config_path="${1:-/etc/subyard/test-vms.env}"
  local worker="${2:-/usr/local/libexec/subyard/test-vms-inner}"
  systemctl start subyardtestvms.slice
  # Apply changed limits to an already-active slice on a repeated setup.
  systemctl set-property --runtime subyardtestvms.slice MemoryMax=2G MemorySwapMax=2G

  SUBYARD_TEST_VMS_CONFIG="$config_candidate" \
    "$worker" _test-vms-worker reconcile-pool --yes
  mv -f -- "$config_candidate" "$config_path"
  trap - EXIT

  systemctl enable --now subyard-test-vms-lease-reaper.timer
  systemctl enable --now subyard-test-vms-broker.service
}

# Production streams this file into L1 with `bash -s`, where BASH_SOURCE has no element 0. Treat
# that as execution; return early only when a test explicitly sources the file from another script.
[ "${BASH_SOURCE[0]:-$0}" = "$0" ] || return 0

[ "$(id -u)" = 0 ] || { printf 'test-vms provision requires root inside the yard\n' >&2; exit 1; }
case "${E2E_PROVISION_STEP:-all}" in
  download) download_inner_packages; report_inner_incus_restart; exit 0 ;;
  wait) wait_test_vm_pool; exit 0 ;;
esac
prepare_test_vm_config

if [ "$NESTED_E2E_VMS" = 0 ]; then
  systemctl disable --now subyard-test-vms-gc.timer >/dev/null 2>&1 || true
  systemctl disable --now subyard-test-vms-lease-reaper.timer >/dev/null 2>&1 || true
  systemctl disable --now subyard-test-vms-broker.service >/dev/null 2>&1 || true
  disable_inner_firewall
  disable_agent_account
  disable_agent_sshd_policy
  restore_inner_apparmor_default
  mv -f -- "$config_candidate" /etc/subyard/test-vms.env
  trap - EXIT
  exit 0
fi

for node in /dev/kvm /dev/vsock /dev/vhost-vsock /dev/net/tun; do
  [ -c "$node" ] || { printf 'nested VM device missing inside yard: %s\n' "$node" >&2; exit 1; }
done

write_test_vm_broker_units
reconcile_inner_packages
# AppArmor 4.1 userspace emits AF_UNIX rules that the 6.8 kernel rejects with a type/protocol ABI
# mismatch. Disable only the inner daemon's per-instance profiles. The trusted L1 container remains
# confined by its L0 AppArmor profile and the inner daemon has no L0 socket or host paths.
reconcile_inner_apparmor_compat
release_test_vm_pool

reconcile_test_vm_access

reconcile_inner_incus
install_inner_firewall

reconcile_test_vm_broker
