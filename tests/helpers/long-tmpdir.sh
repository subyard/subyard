#!/usr/bin/env bash
# Run named Go regression cases with long temporary paths inside the test run.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
[ "$#" -gt 0 ] || { printf 'FAIL: empty long TMPDIR selection\n' >&2; exit 1; }
for selection in "$@"; do
  [[ "$selection" =~ ^\./(internal|config|dev)/[A-Za-z0-9_/-]+:Test[A-Za-z0-9_]+(\|Test[A-Za-z0-9_]+)*$ ]] \
    || { printf 'FAIL: invalid long TMPDIR selection: %s\n' "$selection" >&2; exit 1; }
done
printf -v padding '%0239d' 0
long_root="$(mktemp -d "${SUBYARD_RUN_TEMP:-${TMPDIR:-/tmp}}/long-$padding.XXXXXX")"
trap 'rmdir -- "$long_root"' EXIT
export TMPDIR="$long_root" GOTMPDIR="$long_root"
printf 'Long TMPDIR check: %s bytes\n' "$(printf %s "$long_root" | wc -c)"
for selection in "$@"; do
  package="${selection%%:*}"
  pattern="^(${selection#*:})$"
  IFS='|' read -r -a names <<< "${selection#*:}"
  available="$(go -C "$ROOT" test -list "$pattern" "$package")"
  for name in "${names[@]}"; do
    grep -Fxq "$name" <<< "$available" \
      || { printf 'FAIL: selected long TMPDIR test missing: %s %s\n' "$package" "$name" >&2; exit 1; }
  done
  printf 'Long TMPDIR selection: cases=%s package=%s\n' "${#names[@]}" "$package"
  if output="$(go -C "$ROOT" test -v -count=1 -run "$pattern" "$package" 2>&1)"; then
    printf '%s\n' "$output"
  else
    rc=$?
    printf '%s\n' "$output"
    exit "$rc"
  fi
  if grep -Eq '^[[:space:]]*--- SKIP:' <<< "$output"; then
    printf 'FAIL: selected long TMPDIR test skipped in %s\n' "$package" >&2
    exit 1
  fi
done
