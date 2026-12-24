#!/bin/sh
# Installed as platform-tools/adb; the unmodified adb is platform-tools/.subyard/adb.
# Build tools may start adb without the variables of their emulator lease (AGP 9.5 test workers do).
# Such a call uses the ADB socket of the nearest leased ancestor process. Explicit choices win, and
# whenever the lookup finds nothing the real adb runs unchanged.
socket=''

explicit_server() {
  [ -z "${ADB_SERVER_SOCKET+x}${ANDROID_ADB_SERVER_PORT+x}${ANDROID_ADB_SERVER_ADDRESS+x}" ] || return 0
  # Only options before the command are adb's own.
  while [ "$#" -gt 0 ]; do
    case "$1" in
      -H*|-P*|-L*) return 0 ;;
      -s|-t|--one-device|--reply-fd) [ "$#" -ge 2 ] || return 1; shift 2 ;;
      -*) shift ;;
      *) return 1 ;;
    esac
  done
  return 1
}

# Sets socket. An ancestor that is gone, unreadable or owned by another user ends the search.
find_lease_socket() {
  pid=$$ user=''
  while [ "$pid" -gt 0 ]; do
    parent=0 ids=''
    while read -r key real effective _; do
      case "$key" in
        PPid:) parent="$real" ;;
        Uid:) ids="$real $effective"; break ;;
      esac
    done < "/proc/$pid/status"
    [ -n "$ids" ] && [ "$ids" = "${user:=$ids}" ] || return 0
    if [ "$pid" != "$$" ]; then
      found="$(LC_ALL=C /usr/bin/grep -z -a -m 1 '^ADB_SERVER_SOCKET=' "/proc/$pid/environ")"
      case "$?:$found" in
        # The path android-broker gives a lease.
        0:ADB_SERVER_SOCKET=localfilesystem:/*/subyard-emu-*/adb.sock) socket="${found#*=}"; return 0 ;;
        1:*) ;;
        *) return 0 ;;
      esac
    fi
    pid="$parent"
  done
}

directory="${0%/*}"
if [ -L "$0" ] || [ "$directory" = "$0" ]; then
  directory="$(readlink -f -- "$0")"
  directory="${directory%/*}"
fi
if ! explicit_server "$@"; then
  find_lease_socket 2>/dev/null
  if [ -n "$socket" ]; then
    # Keep the ended lease's socket: adb then fails instead of reaching another server.
    [ -S "${socket#localfilesystem:}" ] \
      || printf 'adb: the emulator lease this process was started in has ended\n' >&2
    export ADB_SERVER_SOCKET="$socket"
  fi
fi
exec "$directory/.subyard/adb" "$@"
