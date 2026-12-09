#!/usr/bin/env bash
# Check OpenClaw acceptance dispatch without acquiring a VM lease.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../.." && pwd)"
manifest="$ROOT/config/profiles/openclaw/tests/e2e/external-obligations.json"
jq -e '.schema_version == 1 and (.obligations | length >= 1) and all(.obligations[]; (.id | type == "string" and length > 0) and (.description | type == "string" and length > 0) and (.required_inputs | type == "array" and length > 0))' \
  "$manifest" >/dev/null
# shellcheck source=tests/helpers/profile-controller.sh
. "$ROOT/tests/helpers/profile-controller.sh"
setup_profile_controller "$ROOT" config/profiles/openclaw/tests/e2e/acceptance.sh
assert_controller_missing_slot
assert_controller_rejects 2 --slot 0
bash "$tmp/$controller" --slot 7 > "$tmp/calls"
grep -Fxq -- '--slot 7 --vm-count 1 --purpose openclaw-provision --vm 1 -- bash config/profiles/openclaw/tests/e2e/owner.sh' "$tmp/calls"
assert_controller_failure --slot 7
printf 'ok: OpenClaw acceptance dispatch, slot requirement and failure propagation\n'

# Report the failed expectation and the evidence it was checked against.
fail() { # <message> [evidence file...]
  local file
  printf 'FAIL: %s\n' "$1" >&2
  shift
  for file in "$@"; do
    printf -- '--- %s\n' "$file" >&2
    if [ -e "$file" ]; then cat -v -- "$file" >&2; else printf '(missing)\n' >&2; fi
  done
  exit 1
}
expect_rc() { # <what> <actual> <expected> [evidence file...]
  [ "$2" = "$3" ] || fail "$1: exit $2, expected $3" "${@:4}"
}
expect_text() { # <file> <text> <what>
  grep -Fq -- "$2" "$1" || fail "$3: missing '$2'" "$1"
}
expect_line() { # <file> <line> <what>
  grep -Fxq -- "$2" "$1" || fail "$3: missing line '$2'" "$1"
}
expect_no_text() { # <file> <text> <what>
  ! grep -Fq -- "$2" "$1" || fail "$3: unexpected '$2'" "$1"
}
expect_removed() { # <path> <what> [evidence file...]
  [ ! -e "$1" ] || fail "$2: $1 still exists" "${@:3}"
}

# Capture must precede cleanup and contain only fixed labels, even on native failure.
owner="$ROOT/config/profiles/openclaw/tests/e2e/owner.sh"
assert_owner_yard_sg_arguments "$owner" > "$tmp/owner-sg.out" 2>&1 \
  || fail 'owner yard function changed arguments or membership refresh' "$tmp/owner-sg.out" "$tmp/sg-invocations"
diagnostic_fixture="$tmp/subyard-openclaw.failure"
install -d -m 0700 "$diagnostic_fixture"
printf 'openclaw-profile-e2e-v1\n' > "$diagnostic_fixture/.marker"
{
  printf 'set -euo pipefail\nSTATE=%q\nTOKEN=\nYARD_NAME=\n' "$diagnostic_fixture"
  printf 'STAGING_TRACE_DIR=\nSTAGING_ORIGINAL_PATH=\nSTAGING_CAPTURE_ACTIVE=0\nSTAGING_STEP=unknown\nSTAGING_STEP_STATE=unknown\n'
  for helper in enable_staging_capture staging_step capture_staging_failure; do
    sed -n "/^$helper() {/,/^}/p" "$owner"
  done
  sed -n '/^cleanup() {/,/^}/p' "$owner" | sed "s|/var/tmp/subyard-openclaw\.|$tmp/subyard-openclaw.|"
  cat <<'FAILURE_FIXTURE'
sudo() { shift; "$@"; }
trap cleanup EXIT
enable_staging_capture
mode="$(stat -c %a "$STAGING_TRACE_DIR")"
[ "$mode" = 700 ] || { printf 'FAIL: trace directory mode %s, expected 700\n' "$mode" >&2; exit 1; }
mode="$(stat -c %a "$STAGING_TRACE_DIR/step")"
[ "$mode" = 600 ] || { printf 'FAIL: trace step mode %s, expected 600\n' "$mode" >&2; exit 1; }
yard() { printf 'synthetic-secret-must-not-leak\n'; return 42; }
staging_step first-start "$STATE/staging-start.out" start --yes
FAILURE_FIXTURE
} > "$tmp/failure.sh"
rc=0
bash "$tmp/failure.sh" > "$tmp/failure.out" 2>&1 || rc=$?
expect_rc 'native failure fixture must keep the native status' "$rc" 42 "$tmp/failure.out"
expect_removed "$diagnostic_fixture" 'native failure cleanup' "$tmp/failure.out"
expect_text "$tmp/failure.out" 'openclaw_e2e_failure original_rc=42 last_step=first-start step_state=start' 'native failure capture'
expect_text "$tmp/failure.out" 'native_match=unknown capture_rc=0' 'native failure capture'
expect_text "$tmp/failure.out" 'original_rc=42 capture_rc=0 cleanup_rc=0' 'native failure result'
expect_no_text "$tmp/failure.out" synthetic-secret 'native failure redaction'
install -d -m 0700 "$diagnostic_fixture"
printf 'openclaw-profile-e2e-v1\n' > "$diagnostic_fixture/.marker"
sed 's/return 42/return 0/' "$tmp/failure.sh" > "$tmp/success.sh"
rc=0
bash "$tmp/success.sh" > "$tmp/success.out" 2>&1 || rc=$?
expect_rc 'native success fixture' "$rc" 0 "$tmp/success.out"
expect_removed "$diagnostic_fixture" 'native success cleanup' "$tmp/success.out"
expect_text "$tmp/success.out" 'original_rc=0 capture_rc=0 cleanup_rc=0' 'native success result'
expect_no_text "$tmp/success.out" openclaw_e2e_failure 'native success capture'
expect_no_text "$tmp/success.out" synthetic-secret 'native success redaction'
# A capture failure is reported separately and cannot replace the original failure.
install -d -m 0700 "$diagnostic_fixture"
printf 'openclaw-profile-e2e-v1\n' > "$diagnostic_fixture/.marker"
sed '/staging_step first-start/i printf "invalid\\n" > "$STAGING_TRACE_DIR/probe.0"; chmod 0644 "$STAGING_TRACE_DIR/probe.0"' \
  "$tmp/failure.sh" > "$tmp/capture-failure.sh"
rc=0
bash "$tmp/capture-failure.sh" > "$tmp/capture-failure.out" 2>&1 || rc=$?
expect_rc 'capture failure fixture must keep the native status' "$rc" 42 "$tmp/capture-failure.out"
expect_removed "$diagnostic_fixture" 'capture failure cleanup' "$tmp/capture-failure.out"
expect_text "$tmp/capture-failure.out" 'original_rc=42 capture_rc=2 cleanup_rc=0' 'capture failure result'
install -d -m 0700 "$diagnostic_fixture"
printf 'openclaw-profile-e2e-v1\n' > "$diagnostic_fixture/.marker"
sed 's/sudo() { shift; "$@"; }/sudo() { return 1; }/' "$tmp/failure.sh" > "$tmp/cleanup-failure.sh"
rc=0
bash "$tmp/cleanup-failure.sh" > "$tmp/cleanup-failure.out" 2>&1 || rc=$?
expect_rc 'cleanup failure fixture must keep the native status' "$rc" 42 "$tmp/cleanup-failure.out"
expect_text "$tmp/cleanup-failure.out" 'original_rc=42 capture_rc=0 cleanup_rc=3' 'cleanup failure result'

# A fatal ownership refusal leaves the foreign tree intact and still tears down the owned yard.
install -d -m 0700 "$tmp/subyard-p0-project-foreign" "$diagnostic_fixture/config/yards/owned"
printf 'openclaw-profile-e2e-v1\n' > "$diagnostic_fixture/.marker"
printf 'fixture\n' > "$diagnostic_fixture/config/yards/owned/config.env"
{
  printf 'set -euo pipefail\nSTATE=%q\nSUBYARD_CONFIG_HOME=%q\nTOKEN=foreign\nYARD_NAME=owned\nMARKER=owned\n' \
    "$diagnostic_fixture" "$diagnostic_fixture/config"
  printf 'STAGING_ORIGINAL_PATH=\nSTAGING_CAPTURE_ACTIVE=0\n'
  sed -n '/^project_contract_clean_tree() {/,/^}/p' "$ROOT/dev/e2e/lib-owner-project-contract.sh" \
    | sed "s|/tmp/subyard-p0-project-|$tmp/subyard-p0-project-|g"
  sed -n '/^cleanup() {/,/^}/p' "$owner" \
    | sed "s|/var/tmp/subyard-openclaw\.|$tmp/subyard-openclaw.|; s|/tmp/subyard-p0-project-|$tmp/subyard-p0-project-|g"
  cat <<'REFUSED_CLEANUP'
die() { printf '%s\n' "$1" >&2; exit 2; }
sudo() { shift; "$@"; }
yard() { printf '%s\n' "$*" > "$STATE/../owned-teardown"; }
trap cleanup EXIT
exit 42
REFUSED_CLEANUP
} > "$tmp/refused-cleanup.sh"
rc=0
bash "$tmp/refused-cleanup.sh" > "$tmp/refused-cleanup.out" 2>&1 || rc=$?
expect_rc 'refused cleanup fixture must keep the native status' "$rc" 42 "$tmp/refused-cleanup.out"
[ -d "$tmp/subyard-p0-project-foreign" ] \
  || fail 'refused cleanup removed the unmarked foreign project tree' "$tmp/refused-cleanup.out"
expect_removed "$diagnostic_fixture" 'refused cleanup must still remove the owned state' "$tmp/refused-cleanup.out"
expect_line "$tmp/owned-teardown" 'teardown --yes' 'refused cleanup must still tear down the owned yard'
expect_line "$tmp/refused-cleanup.out" 'refusing to clean an unmarked project fixture' 'refused cleanup diagnostic'
expect_text "$tmp/refused-cleanup.out" 'original_rc=42 capture_rc=0 cleanup_rc=3' 'refused cleanup result'

# Each launch gets one attempt, and a busy refusal is accepted only alongside a success.
(
  # shellcheck source=dev/e2e/lib-owner-project-contract.sh
  . "$ROOT/dev/e2e/lib-owner-project-contract.sh"
  busy_release_gate() {
    printf '%s\n' \
      'yard: release gate: release operator-action-required (plan-stale): active fixture; this command is not run' \
      'yard: cause: release state is changing; retry' >&2
    return 1
  }
  sync_once() {
    printf 'launch\n' >> "$case_dir/launches"
    if mkdir "$case_dir/first-sync" 2>/dev/null; then
      case "$scenario" in
        one-busy|both-busy) busy_release_gate; return ;;
        other-failure) printf 'yard: a different plan-stale refusal\n' >&2; return 42 ;;
      esac
    fi
    [ "$scenario" != both-busy ] || { busy_release_gate; return; }
    sleep 0.1
    touch "$case_dir/success-finished"
  }
  for scenario in two-successes one-busy both-busy other-failure; do
    case_dir="$tmp/pair-$scenario"
    mkdir "$case_dir"
    : > "$case_dir/launches"
    rc=0
    copies="$(project_contract_sync_pair "$case_dir" sync_once 2>"$case_dir/stderr")" || rc=$?
    launches="$(wc -l < "$case_dir/launches")"
    [ "$launches" = 2 ] || fail "sync pair $scenario: $launches launches, expected 2" "$case_dir/stderr"
    if [ -f "$case_dir/success-finished" ]; then finished=yes
    elif [ ! -e "$case_dir/success-finished" ]; then finished=no
    else finished=not-a-file; fi
    case "$scenario" in
      two-successes) expected=0:2:yes ;;
      one-busy) expected=0:1:yes ;;
      both-busy) expected=1::no ;;
      other-failure) expected=42::yes ;;
    esac
    [ "$rc:$copies:$finished" = "$expected" ] \
      || fail "sync pair $scenario: exit:copies:success-finished $rc:$copies:$finished, expected $expected" \
        "$case_dir/stderr"
  done
  expect_line "$tmp/pair-both-busy/stderr" 'concurrent project sync failed (exits=1,1)' 'sync pair both-busy'
  expect_line "$tmp/pair-other-failure/stderr" 'yard: a different plan-stale refusal' 'sync pair other-failure'
)

# The delegate itself must preserve bytes, exit and process-group cancellation.
(
  for helper in enable_staging_capture capture_staging_failure; do
    eval "$(sed -n "/^$helper() {/,/^}/p" "$owner")"
  done
  STATE="$tmp/delegate"
  install -d -m 0700 "$STATE"
  enable_staging_capture
  printf 'first-start\n' > "$STAGING_TRACE_DIR/step"
  cat > "$tmp/native" <<'NATIVE_FIXTURE'
#!/usr/bin/env bash
if [ "${1:-}" = cancel ]; then
  # Report readiness on the inherited descriptor, which the native process keeps open until it exits.
  printf '%s\n' "$$" >&3
  exec sleep 300
fi
printf '%s\0' "$@" > "$MOCK_NATIVE_ROOT/argv"
cat > "$MOCK_NATIVE_ROOT/stdin"
printf 'native-output\000bytes\n'
printf 'native-error\000bytes\n' >&2
exit 31
NATIVE_FIXTURE
  chmod 0700 "$tmp/native"
  sed "s|/usr/bin/incus|$tmp/native|" "$STAGING_TRACE_DIR/bin/incus" > "$tmp/delegate-script"
  cat "$tmp/delegate-script" > "$STAGING_TRACE_DIR/bin/incus"
  export MOCK_NATIVE_ROOT="$tmp"
  printf 'synthetic-secret-input\000bytes\n' > "$tmp/input"
  printf '%s\0' exec fixture -- docker inspect synthetic-secret-argument > "$tmp/argv.expected"
  rc=0
  "$STAGING_TRACE_DIR/bin/incus" exec fixture -- docker inspect synthetic-secret-argument \
    < "$tmp/input" > "$tmp/stdout" 2> "$tmp/stderr" || rc=$?
  expect_rc 'delegate must keep the native status' "$rc" 31 "$tmp/stdout" "$tmp/stderr"
  cmp "$tmp/argv.expected" "$tmp/argv" || fail 'delegate changed native arguments' "$tmp/argv.expected" "$tmp/argv"
  cmp "$tmp/input" "$tmp/stdin" || fail 'delegate changed native stdin' "$tmp/input" "$tmp/stdin"
  printf 'native-output\000bytes\n' | cmp - "$tmp/stdout" || fail 'delegate changed native stdout' "$tmp/stdout"
  printf 'native-error\000bytes\n' | cmp - "$tmp/stderr" || fail 'delegate changed native stderr' "$tmp/stderr"
  # Exercise reuse of the fixed slots without growing the trace or changing native status.
  for ((probe=0; probe<140; probe++)); do
    rc=0
    "$STAGING_TRACE_DIR/bin/incus" info </dev/null >"$tmp/probe.out" 2>"$tmp/probe.err" || rc=$?
    expect_rc "delegate probe $probe must keep the native status" "$rc" 31 "$tmp/probe.out" "$tmp/probe.err"
  done
  find "$STAGING_TRACE_DIR" -name 'probe.*' -printf '%m %s %p\n' | sort > "$tmp/probes"
  slots="$(wc -l < "$tmp/probes")"
  [ "$slots" -le 128 ] || fail "delegate trace grew to $slots probe slots, expected at most 128" "$tmp/probes"
  [ "$(awk '$1 != 600' "$tmp/probes" | wc -l)" = 0 ] || fail 'delegate probe slot mode is not 0600' "$tmp/probes"
  [ "$(awk '$2 > 256' "$tmp/probes" | wc -l)" = 0 ] || fail 'delegate probe slot exceeds 256 bytes' "$tmp/probes"
  ! grep -Fl synthetic-secret "$STAGING_TRACE_DIR"/probe.* > "$tmp/leaked-probes" \
    || fail 'delegate probe slots recorded native arguments or input' "$tmp/leaked-probes"
  (
    mkfifo -m 0600 "$tmp/cancel.ready"
    setsid "$STAGING_TRACE_DIR/bin/incus" cancel </dev/null > "$tmp/cancel.out" 2>&1 3> "$tmp/cancel.ready" &
    group=$!
    trap 'kill -KILL -- "-$group" 2>/dev/null || true' EXIT
    # Every process of the cancelled group holds the write end, so EOF proves that all of them exited.
    exec 4< "$tmp/cancel.ready"
    # The bounds below only turn a stalled or escaped native process into a failure instead of a hang.
    child=
    if ! read -r -t 60 child <&4 || ! [[ "$child" =~ ^[0-9]+$ ]]; then
      fail "native cancel fixture did not report readiness (read '$child')" "$tmp/cancel.out"
    fi
    stat="$(cat "/proc/$child/stat" 2>/dev/null)" || fail "native process $child exited before cancellation" "$tmp/cancel.out"
    read -r _ _ child_group _ <<<"${stat##*) }"
    [ "$child_group" = "$group" ] \
      || fail "native process $child runs in process group $child_group, expected $group" "$tmp/cancel.out"
    kill -KILL -- "-$group" || fail "could not cancel process group $group" "$tmp/cancel.out"
    rc=0
    wait "$group" 2>/dev/null || rc=$?
    [ "$rc" != 0 ] || fail 'cancelled delegate exited 0' "$tmp/cancel.out"
    timeout 60 cat <&4 >/dev/null \
      || fail "a process of native $child kept the readiness descriptor after group cancellation" "$tmp/cancel.out"
  )
  # shellcheck disable=SC2034 # consumed by the extracted capture helper
  STAGING_STEP=first-start STAGING_STEP_STATE=start
  rc=0
  capture_staging_failure 137 > "$tmp/cancel-capture.out" || rc=$?
  expect_rc 'cancelled delegate capture' "$rc" 0 "$tmp/cancel-capture.out"
  expect_text "$tmp/cancel-capture.out" 'native_match=pending' 'cancelled delegate capture'
  expect_no_text "$tmp/cancel-capture.out" synthetic-secret 'cancelled delegate capture redaction'
)
printf 'ok: OpenClaw pre-cleanup diagnostics preserve native behavior and bounded redacted evidence\n'
