#!/usr/bin/env bash
# Install a regular fixture file through Incus exec, which does not use forkfile.
# e2e_install_guest_file PROJECT INSTANCE SOURCE /DEST [--uid ID] [--gid ID]
#   [--mode MODE] [-p|--create-dirs] [-- INCUS_COMMAND...]
e2e_install_guest_file() (
  local project="$1" instance="$2" source="$3" destination="$4"
  local uid='' gid='' mode='' parents=no size source_uid source_gid source_mode
  local -a runner=(incus)
  shift 4
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --uid) uid="${2:?missing UID}"; shift 2 ;;
      --gid) gid="${2:?missing GID}"; shift 2 ;;
      --mode) mode="${2:?missing mode}"; shift 2 ;;
      -p|--create-dirs) parents=yes; shift ;;
      --) shift; runner=("$@"); break ;;
      *) printf 'unknown guest file option: %s\n' "$1" >&2; return 2 ;;
    esac
  done
  [[ "$destination" = /* && "$destination" != */ ]] || {
    printf 'expected an absolute guest file path: %s\n' "$destination" >&2
    return 2
  }
  [ -f "$source" ] || { printf 'expected a regular source file: %s\n' "$source" >&2; return 1; }
  exec 3< "$source" || return
  read -r size source_uid source_gid source_mode < <(stat -Lc '%s %u %g %a' /proc/self/fd/3) || return

  "${runner[@]}" exec "$instance" --project "$project" --mode=non-interactive -- sh -eu -c '
    destination=$1 size=$2 uid=$3 gid=$4 mode=$5
    source_uid=$6 source_gid=$7 source_mode=$8

    ensure_parent() {
      [ -d "${1:-/}" ] && return 0
      ensure_parent "${1%/*}"
      install -d -m 0755 -o "${uid:-$source_uid}" -g "${gid:-$source_gid}" -- "$1"
    }
    if [ "$9" = yes ]; then
      ensure_parent "${destination%/*}"
    fi

    temporary=
    trap '\''if [ -n "$temporary" ]; then rm -f -- "$temporary" || :; fi'\'' EXIT
    trap '\''exit 129'\'' HUP
    trap '\''exit 130'\'' INT
    trap '\''exit 143'\'' TERM
    temporary=$(mktemp -- "$destination.new.XXXXXXXX")
    cat > "$temporary"
    if [ "$(stat -c %s -- "$temporary")" != "$size" ]; then
      printf "incomplete guest file transfer: %s\n" "$destination" >&2
      exit 1
    fi
    # Keep unspecified attributes on an existing destination, as Incus 6.0 does.
    if [ -f "$destination" ]; then
      uid=${uid:-$(stat -Lc %u -- "$destination")}
      gid=${gid:-$(stat -Lc %g -- "$destination")}
      mode=${mode:-$(stat -Lc %a -- "$destination")}
    fi
    chown -- "${uid:-$source_uid}:${gid:-$source_gid}" "$temporary"
    chmod -- "${mode:-$source_mode}" "$temporary"
    mv -fT -- "$temporary" "$destination"
  ' subyard-e2e-install-file "$destination" "$size" "$uid" "$gid" "$mode" \
    "$source_uid" "$source_gid" "$source_mode" "$parents" <&3 3<&-
)
