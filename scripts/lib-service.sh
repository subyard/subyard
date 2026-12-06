#!/usr/bin/env bash
# Shared physical helpers for profile resource handlers.
# shellcheck source=scripts/lib-power.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib-power.sh"

INCUS_PROJECT="${INCUS_PROJECT:-subyard}"
YARD_INSTANCE_NAME="${YARD_INSTANCE_NAME:-yard}"
PROJ=(--project "$INCUS_PROJECT")
yexec() { incus exec "$YARD_INSTANCE_NAME" "${PROJ[@]}" -- "$@"; }

# Stream a regular file and publish it only after the complete payload arrives.
# With no explicit owner, keep the destination owner or inherit the source owner.
svc_install_file() ( # <source> <guest destination> <mode> [uid:gid]
  local source="$1" destination="$2" mode="$3" owner="${4:-}" size uid gid
  exec 3< "$source" || return
  [ -f /proc/self/fd/3 ] || return 1
  read -r size uid gid < <(stat -Lc '%s %u %g' /proc/self/fd/3) || return
  incus exec "$YARD_INSTANCE_NAME" "${PROJ[@]}" --mode=non-interactive -- sh -eu -c '
    destination=$1
    size=$2
    mode=$3
    owner=$4
    source_owner=$5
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
    if [ -z "$owner" ] && [ -f "$destination" ]; then
      chown --reference="$destination" -- "$temporary"
    else
      chown -- "${owner:-$source_owner}" "$temporary"
    fi
    chmod -- "$mode" "$temporary"
    mv -fT -- "$temporary" "$destination"
  ' subyard-install-file "$destination" "$size" "$mode" "$owner" "$uid:$gid" <&3 3<&-
)

# Resource prepare reserves status 2 for command-line usage errors.
svc_usage_error() {
  printf '  %s[fail]%s %s\n' "$C_BAD" "$C_OFF" "$*" >&2
  exit 2
}

svc_require_yard_running() {
  incus_preflight
  incus info "$YARD_INSTANCE_NAME" "${PROJ[@]}" >/dev/null 2>&1 \
    || die "instance '$YARD_INSTANCE_NAME' missing — run '$(yard_cmd_hint) init' first"
  [ "$(power_state "$INCUS_PROJECT" "$YARD_INSTANCE_NAME")" = RUNNING ] \
    || die "yard is not running — start it: $(yard_cmd_hint) start"
}
