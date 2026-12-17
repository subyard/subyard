#!/usr/bin/env bash
# Owning host-free behavior checks; installed systemd evidence belongs to E2E.
set -euo pipefail
umask 0022
export TMPDIR="${SUBYARD_RUN_TEMP:-/tmp}"
profile="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
root="$(cd "$profile/../../.." && pwd)"
scratch="$(mktemp -d "$TMPDIR/git-fetch.XXXXXX")"
trap 'find "$scratch" -depth -delete' EXIT
export GIT_FETCH_TEST_GITHUB_CLIENT="$scratch/github-client"
go -C "$root" build -o "$GIT_FETCH_TEST_GITHUB_CLIENT" ./config/profiles/github/cmd/broker
python3 -B "$profile/tests/fetch-test.py"
python3 -B "$profile/tests/guest-test.py"
python3 -B "$profile/tests/release-observation-test.py"
bash "$profile/tests/owner-lifecycle.sh"
bash -n "$profile/owner.sh" "$profile/runtime.sh" "$profile/tests/"*.sh "$profile/tests/e2e/"*.sh
shellcheck -S warning "$profile/owner.sh" "$profile/runtime.sh" "$profile/tests/"*.sh "$profile/tests/e2e/"*.sh
bash "$profile/tests/e2e/acceptance.sh" --help >/dev/null
bash "$profile/tests/e2e/acceptance.sh" --preflight
