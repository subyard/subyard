#!/usr/bin/env bash
# Run tests owned by each profile, separately from the core suite.
set -euo pipefail
# Host-free profile tests must not inherit the outer allocation route of a live collector.
unset SUBYARD_E2E_ROLLOUT_YARD
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
original_args=("$@")
suite=run.sh
list=0
seed=''
while [ "$#" -gt 0 ]; do
  case "$1" in
    --shuffle)
      [[ "${2:-}" =~ ^[0-9]+$ ]] || { printf 'PROFILE TESTS --shuffle needs an integer seed\n' >&2; exit 2; }
      seed="$2"; shift 2 ;;
    --e2e) suite=e2e/acceptance.sh; shift ;;
    --list) list=1; shift ;;
    --) shift; break ;;
    *) break ;;
  esac
done
if [ -n "$seed" ] && { [ "$suite" != run.sh ] || [ "$list" = 1 ]; }; then
  printf 'PROFILE TESTS --shuffle applies only when running host-free checks\n' >&2
  exit 2
fi
if [ "$list" = 1 ] && [ "$#" -gt 0 ]; then
  printf 'PROFILE TESTS --list does not accept runner arguments\n' >&2
  exit 2
fi
count=0
runners=()
records=()
for profile in "$ROOT"/config/profiles/*; do
  [ -d "$profile" ] || continue
  count=$((count + 1))
  runner="$profile/tests/$suite"
  exemption="${runner%.sh}.not-applicable"
  if [ -L "$profile" ] || [ -L "$profile/tests" ] || [ -L "$(dirname "$runner")" ]; then
    printf 'PROFILE TESTS %s incomplete: test directory must not be a symlink\n' "${profile##*/}" >&2
    exit 1
  fi
  if [ -f "$exemption" ] && [ ! -L "$exemption" ] && grep -q '[^[:space:]]' "$exemption" && [ ! -e "$runner" ] && [ ! -L "$runner" ]; then
    records+=("not-applicable"$'\t'"${profile##*/}"$'\t'"${exemption#"$ROOT/"}")
    continue
  fi
  if [ ! -f "$runner" ] || [ -L "$runner" ] || [ -e "$exemption" ] || [ -L "$exemption" ]; then
    printf 'PROFILE TESTS %s incomplete: required runner missing, unsafe, or conflicting exemption: %s\n' \
      "${profile##*/}" "${runner#"$ROOT/"}" >&2
    exit 1
  fi
  records+=("runner"$'\t'"${profile##*/}"$'\t'"${runner#"$ROOT/"}")
  runners+=("$runner")
done
[ "$count" -gt 0 ] || { printf 'PROFILE TESTS incomplete: no shipped profiles found\n' >&2; exit 1; }
if [ "$list" = 1 ]; then
  printf '%s\n' "${records[@]}"
  exit 0
fi
if [ "$suite" = run.sh ]; then
  if ! python3 "$ROOT/dev/test-run-temp.py" check; then
    exec python3 "$ROOT/dev/test-run-temp.py" enter bash "$0" "${original_args[@]}"
  fi
  finish() {
    local rc="$1"
    trap - EXIT
    # Release this shell's lock reference; the root goes only when no user remains.
    exec {SUBYARD_RUN_TEMP_FD}<&-
    python3 "$ROOT/dev/test-run-temp.py" clean || { [ "$rc" -ne 0 ] || rc=1; }
    exit "$rc"
  }
  trap 'finish "$?"' EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  umask 0022
fi
# Check the complete inventory before a live runner can acquire a lease.
for record in "${records[@]}"; do
  IFS=$'\t' read -r kind profile path <<<"$record"
  if [ "$kind" = not-applicable ]; then
    reason="$(tr '\n' ' ' < "$ROOT/$path")"
    printf 'PROFILE TESTS %s not-applicable: %s\n' "$profile" "$reason"
  fi
done
if [ "$suite" = run.sh ]; then
  [ "${#runners[@]}" -gt 0 ] || exit 0
  mkdir -p "$ROOT/.build/profile-test-runs"
  log_dir="$(mktemp -d "$ROOT/.build/profile-test-runs/run.XXXXXX")"
  exec {run_log_fd}<"$log_dir"
  flock -x "$run_log_fd"
  python3 "$ROOT/dev/test-run-temp.py" retain "$ROOT/.build/profile-test-runs"
  printf 'PROFILE TESTS logs: %s\n' "$log_dir"
  # Prepare the source launcher's engine once, as the core runner does; fresh builds are reused.
  YARD_BUILD_VERSION="${SUBYARD_TEST_BUILD_VERSION:-0.42.0-test}" bash "$ROOT/dev/build-engine.sh"
  export SUBYARD_TEST_BUILD_ENGINE="$ROOT/.build/yard"
  python3 "$ROOT/dev/run-profile-tests.py" "$log_dir" "$seed" "${#runners[@]}" "${runners[@]}" "$@" &
  profile_pid=$!
  trap 'kill -INT "$profile_pid" 2>/dev/null || :; wait "$profile_pid" || :; exit 130' INT
  trap 'kill -TERM "$profile_pid" 2>/dev/null || :; wait "$profile_pid" || :; exit 143' TERM
  wait "$profile_pid"
  exit 0
fi
for runner in "${runners[@]}"; do
  printf 'PROFILE TESTS %s\n' "${runner#"$ROOT/"}"
  bash "$runner" "$@"
done
