# Shell helpers for the Orca system-container fixtures.

orca_seeded_image=local:subyard-e2e-debian-13-minimal-container

orca_disable_incus_catalog() {
  local pid dropin=/etc/systemd/system/incus.service.d/orca-fixture.conf
  incus image info "$orca_seeded_image" --project default >/dev/null || die 'seeded image is unavailable'
  sudo -n install -d -m 0755 "${dropin%/*}"
  # Read the pipe directly. install must be able to reopen its source path.
  sudo -n install -m 0644 /dev/null "$dropin" || die 'cannot create the Incus catalog drop-in'
  printf '%s\n' '[Service]' 'Environment=INCUS_SKIP_INSTANCE_TYPES=true' |
    sudo -n tee "$dropin" >/dev/null || die 'cannot write the Incus catalog drop-in'
  sudo -n systemctl daemon-reload
  sudo -n systemctl restart incus.service
  if ! incus admin waitready --timeout 120; then
    stat -c '%n %F %a %U:%G' /var/lib/incus/unix.socket >&2 || true
    systemctl show incus.service -p ActiveState -p SubState -p Result -p MainPID >&2 || true
    sudo -n journalctl -u incus.service -n 40 --no-pager >&2 || true
    die 'Incus did not become ready after the fixture restart'
  fi
  pid="$(systemctl show incus.service --property=MainPID --value)"
  [[ "$pid" =~ ^[1-9][0-9]*$ ]] \
    && sudo -n cat "/proc/$pid/environ" | tr '\0' '\n' | grep -Fx 'INCUS_SKIP_INSTANCE_TYPES=true' >/dev/null \
    || die 'running Incus daemon has not disabled instance-type downloads'
}

orca_init_seeded_project() {
  local project="$1" init_rc=0 instances
  shift
  "$@" || init_rc=$?
  [ "$init_rc" != 0 ] || return 0
  # Ordinary init owns the project. Expose the seed only to its empty image namespace.
  [ "$(incus project get "$project" user.subyard.installation)" = 1 ] \
    && [ "$(incus project get "$project" user.subyard.operator_uid)" = "$(id -u)" ] \
    && [ "$(incus project get "$project" user.subyard.data_home)" = "$SUBYARD_HOME" ] \
    && [ "$(incus project get "$project" user.subyard.config_home)" = "$SUBYARD_CONFIG_HOME" ] \
    && [ "$(incus project get "$project" features.images)" = true ] \
    && instances="$(incus list --project "$project" --format=csv -c n)" && [ -z "$instances" ] \
    || return "$init_rc"
  incus project set "$project" features.images=false || return "$?"
  "$@"
}
