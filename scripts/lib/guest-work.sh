#!/usr/bin/env bash
# Runs a command inside the yard (bash -c TEXT NAME COMMAND...) so that stopping it
# leaves nothing running there. Incus signals only this one process, and only kills
# it when the owner disconnects, so the work runs in a scope that is stopped whole.
unit=subyard-guest-work.scope
stop() { systemctl stop "$unit" >/dev/null 2>&1; }

# Work of a command that was killed may still be stopping, and a yard that is starting may
# have no system bus yet, which a scope needs. Once it has, a boot job that hangs is no matter.
scope=(systemd-run --scope --quiet --collect --unit="$unit" --property=TimeoutStopSec=5s --)
refuse() { echo "$1" >&2; exit 75; }
state='' told=''
while :; do
  case "$(systemctl show -P ActiveState "$unit" 2>/dev/null)" in
    active | activating | deactivating) now=busy ;;
    *)
      timeout 5 systemd-run --scope --quiet --collect -- true </dev/null >/dev/null 2>&1 && break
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
  unfinished() { [ -n "$(dpkg --audit 2>/dev/null)" ] || [ -n "$(ls /var/lib/dpkg/updates 2>/dev/null)" ]; }
  if command -v dpkg >/dev/null && unfinished; then
    echo "finishing an interrupted package installation in the yard" >&2
    DEBIAN_FRONTEND=noninteractive dpkg --force-confdef --force-confold --configure -a </dev/null >&2
    DEBIAN_FRONTEND=noninteractive apt-get -y -qq -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold -f install </dev/null >&2
    ! unfinished || echo "the yard still has unfinished packages; inspect them with: dpkg --audit" >&2
  fi
  exec "$@"
' subyard-guest-work "$@" <&3 3<&- 9>&- &
child=$!
exec 3<&-
wait "$child"
status=$?
stop
echo >&9
exit "$status"
