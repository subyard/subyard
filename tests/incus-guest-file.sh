#!/usr/bin/env bash
# Host-free contract for fixture installation over Incus exec.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=tests/helpers/test-lib.sh
. "$ROOT/tests/helpers/test-lib.sh"
# shellcheck source=dev/e2e/lib-incus-file.sh
. "$ROOT/dev/e2e/lib-incus-file.sh"

work="$(mktemp -d "${TMPDIR:-/tmp}/subyard-incus-guest-file.XXXXXXXX")"
trap 'find "$work" -depth -delete' EXIT
input="$work/source"
target="$work/missing/nested/fixture with ' and \$"
printf 'install\0payload\n' > "$input"
chmod 0640 "$input"
expected_size="$(stat -c %s -- "$input")"
expected_uid="$(id -u)"
expected_gid="$(id -g)"

incus() {
  [ "$#" = 20 ] && [ "$1 $2 $3 $4 $5 $6 $7 $8 $9" = \
    'exec fixture-yard --project fixture-project --mode=non-interactive -- sh -eu -c' ] \
    || fail 'unexpected Incus exec command'
  shift 9
  [ "$2" = subyard-e2e-install-file ] && [ "$3" = "$target" ] \
    && [ "$4" = "$expected_size" ] \
    && [ "$5:$6:$7" = "$overrides" ] && [ "$8:$9:${10}" = "$expected_uid:$expected_gid:640" ] \
    && [ "${11}" = "$create_parents" ] || fail 'unexpected guest script arguments'
  if [ "$truncate_stream" = yes ]; then
    head -c 1 | sh -eu -c "$@"
  else
    sh -eu -c "$@"
  fi
}

overrides="$expected_uid:$expected_gid:0755"
create_parents=yes
truncate_stream=no
umask 077
e2e_install_guest_file fixture-project fixture-yard "$input" "$target" \
  --uid "$expected_uid" --gid "$expected_gid" --mode 0755 --create-dirs -- incus
cmp "$input" "$target"
[ "$(stat -c '%u:%g:%a' -- "$target")" = "$expected_uid:$expected_gid:755" ] || fail 'wrong file attributes'
for parent in "$work/missing" "$work/missing/nested"; do
  [ "$(stat -c '%u:%g:%a' -- "$parent")" = "$expected_uid:$expected_gid:755" ] || fail 'wrong parent attributes'
done

overrides=::
create_parents=no
printf 'old payload\n' > "$work/previous"
cat "$work/previous" > "$target"
truncate_stream=yes
if e2e_install_guest_file fixture-project fixture-yard "$input" "$target" 2>"$work/error"; then
  fail 'a short transfer succeeded'
fi
grep -Fxq "incomplete guest file transfer: $target" "$work/error" || fail 'missing size mismatch diagnostic'
cmp "$work/previous" "$target"

truncate_stream=no
e2e_install_guest_file fixture-project fixture-yard "$input" "$target"
cmp "$input" "$target"
[ "$(stat -c '%a' -- "$target")" = 755 ] || fail 'overwrite lost the existing mode'

target="$work/short-option/new-file"
create_parents=yes
e2e_install_guest_file fixture-project fixture-yard "$input" "$target" -p
cmp "$input" "$target"
[ "$(stat -c '%a' -- "$target")" = 640 ] || fail 'new file lost the source mode'
[ -z "$(find "$work" -name '*.new.*' -print)" ] || fail 'temporary upload remained'
