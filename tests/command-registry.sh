#!/usr/bin/env bash
# The generated command registry matches the engine, and list, help and completion queries use it.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=tests/helpers/test-lib.sh
. "$ROOT/tests/helpers/test-lib.sh"
export SUBYARD_NO_AUDIT=1

rows="$(sed -n '/^[[:space:]]*#/d; /^[[:space:]]*$/d; p' "$ROOT/config/commands.registry")"
core="$(awk -F'|' '$8 == "public" { print $1 }' <<<"$rows")"
listed="$($ROOT/bin/yard --list)"
resources="$($ROOT/bin/yard --resources | cut -f1)"
expected="$(printf '%s\n%s\n' "$core" "$resources" | awk 'NF')"
[ "$listed" = "$expected" ] || fail "yard --list drifted from command/resource registries"

manifest="$($ROOT/bin/yard --command-manifest)"
[ "$manifest" = "$rows" ] || fail "command registry is stale; run make cli-docs"
help="$($ROOT/bin/yard --help)"

while IFS='|' read -r name aliases _ _ _ effect _ visibility _ completion display _ options verbs; do
  [ "$($ROOT/bin/yard --command-completion "$name")" = "$completion" ] \
    || fail "$name completion provider drifted"
  [ "$($ROOT/bin/yard --command-options "$name")" = "$options" ] \
    || fail "$name completion options drifted"
  [ "$($ROOT/bin/yard --command-verbs "$name")" = "$verbs" ] \
    || fail "$name completion verbs drifted"
  [ "$($ROOT/bin/yard --command-effect "$name")" = "$effect" ] \
    || fail "$name command effect drifted"
  for alias in ${aliases//,/ }; do
    [ "$($ROOT/bin/yard --command-completion "$alias")" = "$completion" ] \
      || fail "$alias completion provider drifted"
  done
  if [ "$visibility" = public ]; then
    grep -Fq "$display" <<<"$help" || fail "$name missing from generated help"
  fi
done <<<"$rows"

for name in code shell start; do
  awk -F'|' -v name="$name" '$1 == name && $7 == "never" { found=1 } END { exit !found }' <<<"$rows" \
    || fail "$name must not require confirmation"
done

printf 'ok: command registry drives dispatch metadata, list, help and completions\n'
