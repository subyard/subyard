#!/usr/bin/env bash
# Runs a command inside the yard (bash -c TEXT NAME COMMAND...) so that stopping it
# leaves nothing running there. Incus signals only this one process, and only kills
# it when the owner disconnects, so the work runs in a scope that is stopped whole.
unit=subyard-guest-work.scope
# Holds the process ID of the work until it ends by itself. A mark that an interrupted run left
# behind, also before a reboot, makes the next one finish its packages; no others are touched.
mark=/var/lib/subyard/guest-work-running
stop() { systemctl stop "$unit" >/dev/null 2>&1; }

# Work of a command that was killed may still be stopping, and a yard that is starting may
# have no system bus yet, which a scope needs. Once it has, a boot job that hangs is no matter.
# systemd 259 expands $ in the command by default.
scope=(systemd-run --scope --quiet --collect --expand-environment=no --unit="$unit" --property=TimeoutStopSec=5s --)
refuse() { echo "$1" >&2; exit 75; }
state='' told=''
while :; do
  case "$(systemctl show -P ActiveState "$unit" 2>/dev/null)" in
    active | activating | deactivating) now=busy ;;
    *)
      timeout 5 systemd-run --scope --quiet --collect --expand-environment=no -- true </dev/null >/dev/null 2>&1 && break
      now="$(systemctl is-system-running 2>/dev/null | sed s/initializing/starting/)"
      ;;
  esac
  [ "$now" = "$state" ] || state="$now" since=$SECONDS
  waited=$((SECONDS - since))
  case "$state" in
    busy) [ "$waited" -lt 30 ] || refuse "earlier work is still running in this yard ($unit); run the command again when it has ended" ;;
    stopping) refuse 'the yard is shutting down; run the command again when it has started' ;;
    starting) # The bound of guest-disk-tmp.sh for a boot.
      [ "$waited" -lt 900 ] || refuse 'the yard has not finished starting; run the command again'
      [ "$waited" -lt 3 ] || [ -n "$told" ] || { told=1; echo 'waiting for the yard to finish starting' >&2; }
      ;;
    *) # The bus is broken or missing. The work may be its repair.
      [ "$waited" -lt 5 ] || {
        echo 'warning: this yard has no working system bus (D-Bus); if you stop this command, its work may go on in the yard' >&2
        scope=()
        break
      } ;;
  esac
  sleep 0.5
done

exec 3<&0
# If this process is killed, the watcher reads end of file instead of a line. The
# second stop covers a scope that was only being created during the first.
exec 9> >(
  trap '' HUP INT TERM
  exec 3<&- >/dev/null 2>&1
  read -r _ || { stop; sleep 1; stop; }
)
child=
# shellcheck disable=SC2317 # called by the trap
interrupted() {
  [ -z "$child" ] || kill "$child" 2>/dev/null
  stop
  echo >&9
  exit 143
}
trap interrupted HUP INT TERM
# shellcheck disable=SC2016 # expanded by the inner shell
"${scope[@]}" bash -c '
  mark="$1"
  shift
  unfinished() { [ -n "$(dpkg --audit 2>/dev/null)" ] || [ -n "$(ls /var/lib/dpkg/updates 2>/dev/null)" ]; }
  # A dpkg or apt that runs right now, by the lock both hold.
  locked() { inode="$(stat -c %i /var/lib/dpkg/lock-frontend 2>/dev/null)" && grep -q "POSIX.*:$inode " /proc/locks; }
  apt() { apt-get -y -qq -o APT::Get::Remove=false -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold "$@" </dev/null >&2; }
  # Packages whose unpacking was cut off, and the version that was configured before.
  cut_off() { dpkg-query -W -f "\${db:Status-Eflag} \${binary:Package} \${Config-Version}\n" | sed -n "s/^reinstreq //p"; }
  repair() ( # a subshell: the work keeps its own environment
    export DEBIAN_FRONTEND=noninteractive
    echo "finishing an interrupted package installation in the yard" >&2
    for attempt in 1 2 3; do
      case "$attempt" in
        2) # apt reinstalls nothing while other packages lack a dependency; dpkg does.
          apt update
          mapfile -t names < <(cut_off | cut -d " " -f 1)
          if archives="$(mktemp -d)" && cd "$archives"; then
            apt -o APT::Sandbox::User=root download "${names[@]}"
            for archive in "$archives"/*.deb; do [ ! -e "$archive" ] || dpkg --force-confdef --force-confold --unpack "$archive" </dev/null >&2; done
            cd / && rm -rf -- "$archives"
          fi ;;
        3) # No archive to be had. One that never worked can go: whoever needs it installs it.
          while read -r name configured; do
            [ -n "$configured" ] || dpkg --force-remove-reinstreq --force-depends --remove "$name" </dev/null >&2
          done < <(cut_off) ;;
      esac
      # This comes first: apt refuses to work before dpkg has read its own journal.
      dpkg --force-confdef --force-confold --configure -a </dev/null >&2
      # dpkg does not configure such a package, and apt alone does not always reinstall it.
      mapfile -t names < <(cut_off | cut -d " " -f 1)
      [ "${#names[@]}" = 0 ] || apt -f install --reinstall "${names[@]}"
      apt -f install
      [ -n "$(cut_off)" ] || break
    done
  )
  owner=$$
  if command -v dpkg >/dev/null && unfinished; then
    if locked; then
      [ ! -e "$mark" ] || owner=later
      echo "another package manager is running in the yard; its packages are left alone" >&2
    else
      [ ! -e "$mark" ] || repair
      # Without a mark the packages may belong to the operator.
      ! unfinished || echo "the yard has unfinished packages; to finish them, run there as root: dpkg --configure -a; apt-get -f install --reinstall --allow-change-held-packages" \
        $(dpkg-query -W -f "\${db:Status-Abbrev} \${binary:Package}\n" | sed -n "/^.[ inc] /!s/.* //p") >&2
    fi
  fi
  mkdir -p "${mark%/*}" && echo "$owner" >"$mark"
  exec "$@"
' subyard-guest-work "$mark" "$@" <&3 3<&- 9>&- &
child=$!
exec 3<&-
wait "$child"
status=$?
# Above 128 a signal ended the work, as when the yard goes down.
[ "$status" -gt 128 ] || [ "$(cat "$mark" 2>/dev/null)" != "$child" ] || rm -f "$mark"
stop
echo >&9
exit "$status"
