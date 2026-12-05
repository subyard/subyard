#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=tests/helpers/test-lib.sh
. "$ROOT/tests/helpers/test-lib.sh"
# shellcheck source=dev/e2e/lib-power-upgrade-contracts.sh
. "$ROOT/dev/e2e/lib-power-upgrade-contracts.sh"

test_root="$(mktemp -d "${TMPDIR:-/tmp}/published-baseline-init.XXXXXX")"
trap 'find "$test_root" -maxdepth 1 -depth -delete' EXIT

# Each fake invocation consumes one scripted result from the assertion's stdin.
operator_yard() {
  local result diagnostic
  [ "$#" = 2 ] && [ "$1" = init ] && [ "$2" = --yes ] || fail 'unexpected yard arguments'
  read -r result diagnostic || fail 'unexpected extra init attempt'
  printf '%s\n' "$diagnostic" >&2
  return "$result"
}

assert_init() {
  local expected_status="$1" expected_output="$2" output status=0
  output="$(published_baseline_init "$test_root/init.log" 2>&1)" || status=$?
  [ "$status" = "$expected_status" ] || fail "expected exit $expected_status, got $status: $output"
  [ "$output" = "$expected_output" ] || fail "unexpected init output: $output"
}

disconnect='error receiving version packet from server: server unexpectedly closed connection'
retry='  [warn] retrying published baseline init after the Incus file server disconnected'
assert_init 0 "$disconnect" <<< "0 $disconnect"
assert_init 0 "$(printf '%s\n' "yard: $disconnect" "$retry" 'baseline ready')" <<EOF
17 yard: $disconnect
0 baseline ready
EOF
assert_init 23 "$(printf '%s\n' "$disconnect" "$retry" "$disconnect")" <<EOF
17 $disconnect
23 $disconnect
EOF
other_error='error receiving version packet from server: server unexpectedly closed the connection'
assert_init 17 "$other_error" <<< "17 $other_error"

# The fake init stays running until its first diagnostic reaches the caller.
operator_yard() {
  local response
  printf 'baseline init started\n' >&2
  read -r response && [ "$response" = continue ]
}
coproc BASELINE_INIT { published_baseline_init "$test_root/init.log"; }
init_pid="$BASELINE_INIT_PID"
IFS= read -r -t 5 started <&"${BASELINE_INIT[0]}" || fail 'init output did not stream'
[ "$started" = 'baseline init started' ] || fail "unexpected streamed diagnostic: $started"
printf 'continue\n' >&"${BASELINE_INIT[1]}"
wait "$init_pid" || fail 'streaming init did not complete successfully'
printf 'PASS: published baseline init streams output and retries only the Incus file server disconnect, once\n'
