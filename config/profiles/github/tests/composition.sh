#!/usr/bin/env bash
# The GitHub acceptance lane exercises the live skill link for this preset.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../.." && pwd)"
unset ENVIRONMENT_PROFILES
. "$ROOT/config/profiles/hermes/yard.env"
read -r -a profiles <<< "${ENVIRONMENT_PROFILES:-}"
if [ "${#profiles[@]}" != 2 ] || [[ " ${profiles[*]} " != *' hermes '* || " ${profiles[*]} " != *' github '* ]]; then
  printf 'FAIL: the Hermes preset must select Hermes and GitHub\n' >&2
  exit 1
fi
printf 'ok: the Hermes preset selects GitHub\n'
