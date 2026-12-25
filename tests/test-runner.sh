#!/usr/bin/env bash
# Exercise the real runner against a tiny checkout, without recursively running this suite.
set -euo pipefail
export TMPDIR="${SUBYARD_RUN_TEMP:-/tmp}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
[ "${SUBYARD_TEST_PROCESS_OWNER:-}" = "$PPID" ] \
  || exec python3 "$ROOT/dev/test-processes.py" bash "$0" "$@"
# shellcheck source=tests/helpers/test-lib.sh
. "$ROOT/tests/helpers/test-lib.sh"
tmp="$(mktemp -d "${TMPDIR:-/tmp}/subyard-test-runner.XXXXXX")"
cleanup() {
  local rc=$?
  trap - EXIT
  rm -rf -- "${tmp:?}"
  exit "$rc"
}
trap cleanup EXIT
fixture="$tmp/source with spaces"
mkdir -p "$fixture"/{bin,cmd,internal,scripts/lib,dev,config/profiles,config/agents,tests/suites,tests/helpers} "$tmp/tools"
cp "$ROOT/tests/run.sh" "$fixture/tests/run.sh"
cp "$ROOT/dev/test-run-temp.py" "$ROOT/dev/test-processes.py" "$ROOT/dev/with-test-temp.sh" "$fixture/dev/"
cp "$ROOT/tests/helpers/go-permission-umasks.sh" "$fixture/tests/helpers/go-permission-umasks.sh"
cp "$ROOT/tests/helpers/permission-umasks.sh" "$fixture/tests/helpers/permission-umasks.sh"
cp "$ROOT/tests/helpers/long-tmpdir.sh" "$fixture/tests/helpers/long-tmpdir.sh"
printf '#!/usr/bin/env bash\n' > "$fixture/bin/yard"
printf '#!/usr/bin/env bash\nexit 0\n' > "$tmp/tools/go"
cp "$tmp/tools/go" "$tmp/tools/gofmt"
cat > "$tmp/tools/go" <<'SH'
#!/usr/bin/env bash
set -eu
run_temp="${SUBYARD_RUN_TEMP:-/tmp}"
if [[ " $* " == *' test -v '* || "${TMPDIR:-}" != "$run_temp" ]]; then
  [[ " $* " == *' test -list '* || " $* " == *' test -v '* ]] || exit 25
  [[ "${TMPDIR:-}" == "$run_temp"/long-* && ${#TMPDIR} -ge 249 && "${GOTMPDIR:-}" == "$TMPDIR" ]] || exit 25
fi
[ -z "${RUNNER_BASIC_GO_LOG:-}" ] || printf '%s\n' "$*" >> "$RUNNER_BASIC_GO_LOG"
case " $* " in
  *' test -list '*)
    if [ "${RUNNER_FAIL_LIST:-}" = 1 ]; then
      printf '%s\n' 'fixture permission test discovery failed'
      exit 28
    fi
    while [ "$1" != -list ]; do shift; done
    shift
    # List exactly the explicitly requested top-level names, as go test does.
    tr '|()^$' '\n' <<< "$1" | while IFS= read -r name; do
      [ -z "$name" ] || [ "$name" = "${RUNNER_MISSING_TEST:-}" ] || printf '%s\n' "$name"
    done
    ;;
  *' test -race '*)
    printf '%s %s\n' "$(umask)" "$*" >> "$RUNNER_GO_LOG"
    if [ "$(umask)" = "${RUNNER_FAIL_UMASK:-}" ]; then
      printf '%s\n' '--- FAIL: TestEarlyFailure' '    fixture_test.go:1: expected failure detail'
      for ((i=0; i<50; i++)); do printf 'ok trailing/package/%s\n' "$i"; done
      exit 24
    fi
    if [ "$(umask)" = "${RUNNER_BLOCK_UMASK:-}" ] && [ -n "${RUNNER_SIGNAL_MARKER:-}" ]; then
      : > "$RUNNER_SIGNAL_MARKER"
      while :; do sleep 1; done
    fi
    ;;
esac
SH
chmod +x "$tmp/tools/"*
cat > "$fixture/dev/build-engine.sh" <<'SH'
#!/usr/bin/env bash
set -eu
root="$(cd "$(dirname "$0")/.." && pwd)"
printf '#!/usr/bin/env bash\n' > "$root/.build/yard"
chmod +x "$root/.build/yard"
SH
chmod +x "$fixture/dev/build-engine.sh"
cat > "$fixture/dev/build-profiles.sh" <<'SH'
#!/usr/bin/env bash
set -eu
if [ "${RUNNER_FAIL_NATIVE:-0}" -ne 0 ]; then
  printf 'fixture native bootstrap failed\n' >&2
  exit "$RUNNER_FAIL_NATIVE"
fi
SH
chmod +x "$fixture/dev/build-profiles.sh"
# The Makefile gates build and verify on the RPC vocabulary check; the fixture has no vocabulary.
printf '#!/usr/bin/env python3\n' > "$fixture/dev/generate-rpc-vocabulary.py"
cp "$ROOT/Makefile" "$fixture/Makefile"
cat > "$fixture/dev/package-engine.sh" <<'SH'
#!/usr/bin/env bash
set -eu
root="$(cd "$(dirname "$0")/.." && pwd)"
mkdir -p "$root/.build/runtime/releases/fixture/bin"
cp "$root/.build/yard" "$root/.build/runtime/releases/fixture/bin/yard-engine"
printf 'fixture\n' > "$root/.build/runtime/releases/fixture/runtime-files.sha256"
ln -sfn releases/fixture "$root/.build/runtime/current"
SH
chmod +x "$fixture/dev/package-engine.sh"

for suite in preflight unit contract integration; do
  printf '%s.sh\n' "$suite" > "$fixture/tests/suites/$suite.list"
  printf '#!/usr/bin/env bash\n[ "$(umask)" = 0022 ] || exit 30\nprintf "hidden successful output\\n"\n' > "$fixture/tests/$suite.sh"
done
# A child that reads stdin must not consume the remaining manifest entries.
printf 'contract.sh\nafter-input.sh\n' > "$fixture/tests/suites/contract.list"
printf '#!/usr/bin/env bash\ncat >/dev/null\nprintf "hidden successful output\\n"\n' \
  > "$fixture/tests/contract.sh"
printf '#!/usr/bin/env bash\nprintf "following test ran\\nSKIP: fixture reason\\n"\n' > "$fixture/tests/after-input.sh"

run_fixture() {
  local label="$1"; shift
  env PATH="$tmp/tools:$PATH" RUNNER_GO_LOG="$tmp/$label.go" TMPDIR="$fixture/.build" \
    bash "$fixture/tests/run.sh" "$@" > "$tmp/$label.out" 2>&1
}
summary_path() { sed -n 's/^RESULTS //p' "$tmp/$1.out"; }

(umask 0077; run_fixture success)
# Spoofing the entry PID must still allocate and validate a private root.
env -u SUBYARD_RUN_TEMP_FD -u SUBYARD_RUN_TEMP -u SUBYARD_RUN_TEMP_OWNER \
  PATH="$tmp/tools:$PATH" RUNNER_GO_LOG="$tmp/spoof.go" TMPDIR=/tmp \
  bash -c 'export SUBYARD_RUN_TEMP_ENTERED=$$; exec bash "$1"' _ "$fixture/tests/run.sh" \
  > "$tmp/spoof.out" 2>&1
awk '$1 != "0002" && $1 != "0022" && $1 != "0077" { exit 1 }
  !/-count=1/ { exit 1 }
  $1 == "0022" && /-run / { exit 1 }
  $1 != "0022" && (!/-run / || /\.\/cmd\/\.\.\./ || /\.\/internal\/\.\.\./) { exit 1 }
  { masks[$1]++; count++ }
  END { if (count != 3 || masks["0002"] != 1 || masks["0022"] != 1 || masks["0077"] != 1) exit 1 }
' "$tmp/success.go" || fail 'full/focused Go race runs did not preserve uncached umask coverage'
grep -Fq './cmd/... ./internal/...' "$tmp/success.go" || fail 'full core race suite was narrowed'
summary="$(summary_path success)"
awk -F '\t' '
  NR == 1 { if ($0 != "kind\tsuite\tcheck\tstatus\texit_code\tduration_seconds\tlog") exit 1; next }
  $4 != "passed" || $5 != 0 || $6 !~ /^[0-9]+$/ { exit 1 }
  $1 == "check" && $3 == "tests/preflight.sh" { preflight=NR }
  $1 == "check" && $3 == "build" { if (!preflight || preflight >= NR) exit 1; native=NR }
  $1 == "check" && $3 == "go-race" { if (!native || native >= NR || race) exit 1; race=NR }
  $1 == "check" && $3 == "go-long-tmpdir" { if (!race || race >= NR) exit 1; long_tmp++ }
  $1 == "check" && $3 ~ /^tests\// { suites[$2]++ }
  $1 == "run" { completed++ }
  END { if (!native || !race || long_tmp != 1 || suites["unit"] != 1 || suites["contract"] != 2 || suites["integration"] != 1 || completed != 1) exit 1 }
' "$summary" || fail 'successful result is incomplete or malformed'
! grep -q 'hidden successful output' "$tmp/success.out" || fail 'successful output leaked to console'
grep -Fxq 'SKIP: fixture reason' "$tmp/success.out" || fail 'a passed check hid what it skipped'
while IFS=$'\t' read -r kind _ _ _ _ _ log; do
  [ "$kind" != check ] || [ -f "$(dirname "$summary")/$log" ] || fail 'missing check log'
done < "$summary"
unit_log="$(awk -F '\t' '$3 == "tests/unit.sh" { print $7 }' "$summary")"
grep -q 'hidden successful output' "$(dirname "$summary")/$unit_log" || fail 'successful log was lost'
(umask 0002; run_fixture second)
[ "$(summary_path second)" != "$summary" ] && [ -f "$summary" ] || fail 'second run overwrote first run'

# Shuffle across suites, preserve the selected checks, and replay the same seed.
awk -F '\t' '$3 ~ /^tests\/(unit|contract|integration)\.sh$/ { print $3 }' "$summary" > "$tmp/default.order"
for test_name in unit contract integration; do
  cat > "$fixture/tests/$test_name.sh" <<'SH'
#!/usr/bin/env bash
set -eu
[ "$TMPDIR" = "$GOTMPDIR" ] && [ "$TMPDIR" = "$SUBYARD_OWNER_LOCK_ROOT" ]
[ -d "$SUBYARD_TEST_LOG_DIR" ] && [ ! -e "$TMPDIR/fixture" ]
: > "$TMPDIR/fixture"
SH
done
for label in shuffled replay; do
  run_fixture "$label" --shell --shuffle 1 unit.sh contract.sh integration.sh
  grep -Fxq 'SHUFFLE seed=1' "$tmp/$label.out" || fail 'shuffle seed was not printed'
  awk -F '\t' '$3 ~ /^tests\// { print $3 }' "$(summary_path "$label")" > "$tmp/$label.order"
done
cmp -s "$tmp/shuffled.order" "$tmp/replay.order" || fail 'same seed changed execution order'
cmp -s <(sort "$tmp/shuffled.order") <(sort "$tmp/default.order") || fail 'shuffle changed the selected checks'
! cmp -s "$tmp/shuffled.order" "$tmp/default.order" || fail 'seed 1 did not change the default order'

# The parts of the shell checks are disjoint and cover the whole selection, also for a check
# without a measured duration.
printf '40 part-1\n30 unit.sh\n20 contract.sh\n' > "$fixture/tests/suites/shell-seconds.txt"
run_fixture whole-shell --shell
part_checks() { awk -F '\t' '$1 == "check" && $3 !~ /^(go-toolchain|build|checkout-unchanged)$/ { print $3 }' "$(summary_path "$1")"; }
part_checks whole-shell | sort > "$tmp/whole-shell.checks"
for parts in 2 3; do
  : > "$tmp/parts.checks"
  for ((part = 1; part <= parts; part++)); do
    run_fixture "part-$part" --shell --part "$part/$parts" --shuffle "$part"
    part_checks "part-$part" > "$tmp/part-$part.checks"
    grep -q '^tests/' "$tmp/part-$part.checks" || fail "part $part/$parts has no test"
    cat "$tmp/part-$part.checks" >> "$tmp/parts.checks"
  done
  cmp -s <(sort "$tmp/parts.checks") "$tmp/whole-shell.checks" || fail "$parts parts do not run each shell check once"
done
for arguments in '--shell --part 0/2' '--shell --part 3/2' '--shell --part 1' '--part 1/2' '--go --part 1/2' '--shell --part 1/2 unit.sh'; do
  rc=0
  # shellcheck disable=SC2086 # Each case is a list of plain words.
  run_fixture part-refusal $arguments || rc=$?
  [ "$rc" -eq 2 ] || fail "accepted: $arguments"
done

# Permission failures stop before any expensive Go/build stages.
printf '#!/usr/bin/env bash\nexit 31\n' > "$fixture/tests/preflight.sh"
rc=0
run_fixture preflight-failure || rc=$?
[ "$rc" -eq 31 ] || fail 'preflight hid its native failure'
! grep -Fxq 'RUN go-toolchain' "$tmp/preflight-failure.out" || fail 'preflight did not stop before Go'
printf '#!/usr/bin/env bash\nexit 0\n' > "$fixture/tests/preflight.sh"

# Native prerequisites must fail before any Go race checks, preserving their exit.
rc=0
RUNNER_FAIL_NATIVE=27 run_fixture native-failure || rc=$?
[ "$rc" -eq 2 ] || fail 'native bootstrap failure lost its original exit'
summary="$(summary_path native-failure)"
awk -F '\t' '$1 == "check" && $3 == "build" && $4 == "failed" && $5 == 2 { found=1 }
  END { exit !found }' "$summary" || fail 'native bootstrap failure missing from summary'
tail -n 1 "$summary" | grep >/dev/null $'^run\tall\tall\tfailed\t2\t' || fail 'native bootstrap run reported incorrectly'
grep -q 'fixture native bootstrap failed' "$tmp/native-failure.out" || fail 'native bootstrap failure detail was suppressed'
! grep -Fxq 'RUN go-race' "$tmp/native-failure.out" || fail 'runner tested Go after native bootstrap failure'

# Child commands must not consume the manifest supplying the runner's loop.
printf '#!/usr/bin/env bash\ncat >/dev/null\n' > "$fixture/tests/unit.sh"
printf 'unit.sh\nafter-stdin.sh\n' > "$fixture/tests/suites/unit.list"
printf '#!/usr/bin/env bash\nexit 0\n' > "$fixture/tests/after-stdin.sh"
run_fixture stdin-consuming
summary="$(summary_path stdin-consuming)"
awk -F '\t' '$1 == "check" && $3 == "tests/after-stdin.sh" && $4 == "passed" { found=1 }
  END { exit !found }' "$summary" || fail 'child stdin consumption skipped the next declared check'
printf 'unit.sh\n' > "$fixture/tests/suites/unit.list"
rm "$fixture/tests/after-stdin.sh"

rc=0
RUNNER_FAIL_UMASK=0022 run_fixture umask-failure || rc=$?
[ "$rc" -eq 24 ] || fail 'umask matrix hid a failed Go run'
grep -Fq -- '--- FAIL: TestEarlyFailure' "$tmp/umask-failure.out" \
  && grep -Fq 'fixture_test.go:1: expected failure detail' "$tmp/umask-failure.out" \
  || fail 'early Go failure was hidden by trailing package output'
! grep -q '^0077 ' "$tmp/umask-failure.go" || fail 'umask matrix continued after failure'
! sed -n '/RUN go-race/,$p' "$tmp/umask-failure.out" | grep -Fx >/dev/null 'RUN build' || fail 'runner built the engine after a failed Go run'

rc=0
RUNNER_FAIL_UMASK=0002 run_fixture focused-failure || rc=$?
[ "$rc" -eq 24 ] || fail 'focused permission checks hid a failed Go run'
[ "$(wc -l < "$tmp/focused-failure.go")" -eq 2 ] || fail 'focused failure did not stop before umask 0077'
grep -Fq -- '--- FAIL: TestEarlyFailure' "$tmp/focused-failure.out" \
  || fail 'focused Go failure detail was suppressed'
! sed -n '/RUN go-race/,$p' "$tmp/focused-failure.out" | grep -Fx >/dev/null 'RUN build' || fail 'runner built the engine after a focused Go failure'

rc=0
RUNNER_MISSING_TEST=TestProjectStoreConformance run_fixture missing-selection || rc=$?
[ "$rc" -eq 1 ] || fail 'renamed/deleted permission test was silently skipped'
grep -Fq 'selected Go permission test missing: TestProjectStoreConformance' "$tmp/missing-selection.out" \
  || fail 'missing permission test was not identified'
[ "$(wc -l < "$tmp/missing-selection.go")" -eq 1 ] || fail 'missing selection ran extra masks'
rc=0
RUNNER_FAIL_LIST=1 run_fixture list-failure || rc=$?
[ "$rc" -eq 28 ] || fail 'permission test discovery hid its native failure'
grep -Fq 'fixture permission test discovery failed' "$tmp/list-failure.out" \
  || fail 'permission test discovery output was lost'

# Preserve the child's exact failure and stop before the next test/suite.
printf '#!/usr/bin/env bash\nprintf "expected failure detail\\n" >&2\nexit 23\n' > "$fixture/tests/unit.sh"
rc=0
run_fixture failure || rc=$?
[ "$rc" -eq 23 ] || fail "expected exit 23, got $rc"
summary="$(summary_path failure)"
awk -F '\t' '$1 == "check" && $3 == "tests/unit.sh" && $4 == "failed" && $5 == 23 { found=1 }
  END { exit !found }' "$summary" || fail 'failed test missing from summary'
tail -n 1 "$summary" | grep >/dev/null $'^run\tall\tall\tfailed\t23\t' || fail 'failed run reported incorrectly'
grep -q 'expected failure detail' "$tmp/failure.out" || fail 'failure detail was suppressed'
! grep -q 'RUN tests/contract.sh' "$tmp/failure.out" || fail 'runner continued after failure'

# Signals during a foreground check must finalize the active check and run as failed.
python3 - "$fixture/tests/run.sh" "$tmp" <<'PY'
import csv
import os
from pathlib import Path
import signal
import subprocess
import sys
import time

runner = Path(sys.argv[1])
root = Path(sys.argv[2])
signal.signal(signal.SIGINT, signal.default_int_handler)

def interrupted_case(name, sig, expected_status):
    case = root / name
    case.mkdir()
    marker = case / 'blocked'
    output_path = case / 'runner.out'
    # This detached fixture models a separate top-level run, with fresh ownership.
    env = {key: value for key, value in os.environ.items() if not key.startswith('SUBYARD_RUN_TEMP')}
    env.update({
        'PATH': str(root / 'tools') + os.pathsep + env.get('PATH', ''),
        'RUNNER_GO_LOG': str(case / 'go.log'),
        'RUNNER_BLOCK_UMASK': '0077',
        'RUNNER_SIGNAL_MARKER': str(marker),
        'TMPDIR': str(root / 'source with spaces' / '.build'),
    })
    with output_path.open('w') as output:
        process = subprocess.Popen(
            ['bash', str(runner)], stdout=output, stderr=subprocess.STDOUT,
            env=env, start_new_session=True,
        )
        try:
            deadline = time.monotonic() + 10
            while not marker.exists() and process.poll() is None and time.monotonic() < deadline:
                time.sleep(0.05)
            if not marker.exists():
                raise AssertionError(f'{name}: runner did not reach blocked umask 0077 check')
            summary = next(line.removeprefix('RESULTS ') for line in output_path.read_text().splitlines()
                           if line.startswith('RESULTS '))
            live_logs = Path(summary).parent
            for index in range(11):
                padding = live_logs.parent / f'run.padding-{index}'
                padding.mkdir(exist_ok=True)
                os.utime(padding, (time.time() + 100, time.time() + 100))
            subprocess.run(['python3', runner.parent.parent / 'dev/test-run-temp.py',
                            'retain', live_logs.parent], check=True)
            assert live_logs.exists(), 'retention removed active core logs'
            os.killpg(process.pid, sig)
            status = process.wait(timeout=10)
        except BaseException:
            if process.poll() is None:
                try:
                    os.killpg(process.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
                process.wait(timeout=5)
            raise

    output = output_path.read_text()
    summaries = [line.removeprefix('RESULTS ') for line in output.splitlines()
                 if line.startswith('RESULTS ')]
    if len(summaries) != 1:
        raise AssertionError(f'{name}: missing unique summary path')
    with Path(summaries[0]).open(newline='') as summary_file:
        rows = list(csv.DictReader(summary_file, delimiter='\t'))
    checks = [row for row in rows if row['kind'] == 'check']
    runs = [row for row in rows if row['kind'] == 'run']
    if status != -sig:
        raise AssertionError(f'{name}: native status {status}, expected signal {-sig}')
    summary_code = str(expected_status)
    if not checks or (checks[-1]['suite'], checks[-1]['check'], checks[-1]['status'], checks[-1]['exit_code']) != (
            'go', 'go-race', 'failed', summary_code):
        raise AssertionError(f'{name}: interrupted check summary is wrong: {checks!r}')
    if len(runs) != 1 or (runs[0]['status'], runs[0]['exit_code']) != ('failed', summary_code):
        raise AssertionError(f'{name}: run summary is wrong: {runs!r}')
    if any(line in ('RUN go-fuzz', 'RUN observation-fuzz', 'RUN build', 'RUN build-layout', 'RUN manifests')
           or line.startswith('RUN tests/') for line in output.split('RUN go-race', 1)[-1].splitlines()):
        raise AssertionError(f'{name}: runner continued after the interrupted check')


for name, sig, expected in (('signal-int', signal.SIGINT, 130), ('signal-term', signal.SIGTERM, 143)):
    interrupted_case(name, sig, expected)
print('ok: SIGINT/SIGTERM fail the active check and stop the runner')
PY

# A failure inside a composite function must still stop it, even if its last command would pass.
printf 'if\n' > "$fixture/scripts/00-broken.sh"
rc=0
run_fixture syntax || rc=$?
[ "$rc" -ne 0 ] || fail 'syntax failure was ignored'
summary="$(summary_path syntax)"
awk -F '\t' '$1 == "check" && $3 == "syntax" && $4 == "failed" { found=1 }
  END { exit !found }' "$summary" || fail 'syntax failure missing from summary'
! grep -q 'RUN go-toolchain' "$tmp/syntax.out" || fail 'runner continued after syntax failure'

# Profiles own their test entrypoints; discovery does not require core registration.
cp "$ROOT/dev/test-profiles.sh" "$fixture/dev/test-profiles.sh"
cp "$ROOT/dev/run-profile-tests.py" "$fixture/dev/run-profile-tests.py"
mkdir -p "$fixture/config/profiles/example/tests"
printf '#!/usr/bin/env bash\n[ "$TMPDIR" = "$SUBYARD_RUN_TEMP" ] || exit 25\nprintf "profile check ran\\n"\n' \
  > "$fixture/config/profiles/example/tests/run.sh"
(umask 0002; TMPDIR="$fixture/.build" bash "$fixture/dev/test-profiles.sh") > "$tmp/profiles.out" 2>&1
env -u SUBYARD_RUN_TEMP_FD -u SUBYARD_RUN_TEMP -u SUBYARD_RUN_TEMP_OWNER TMPDIR=/tmp \
  bash -c 'export SUBYARD_RUN_TEMP_ENTERED=$$; exec bash "$1"' _ "$fixture/dev/test-profiles.sh" \
  > "$tmp/profiles-spoof.out" 2>&1
grep -Fxq 'PROFILE TESTS example passed' "$tmp/profiles.out" || fail 'profile tests were not discovered'
grep -Fxq 'profile check ran' "$fixture"/.build/profile-test-runs/run.*/example/output.log \
  || fail 'successful profile output was not retained'
cp "$ROOT/Makefile" "$fixture/Makefile"
mv "$fixture/scripts/00-broken.sh" "$tmp/00-broken.sh"
printf 'agent-skills.sh\n' >> "$fixture/tests/suites/preflight.list"
printf 'install-incus-data-home.sh\n' >> "$fixture/tests/suites/contract.list"
printf '#!/usr/bin/env bash\nexit 0\n' > "$fixture/tests/agent-skills.sh"
cp "$fixture/tests/agent-skills.sh" "$fixture/tests/install-incus-data-home.sh"
TMPDIR="$fixture/.build" PATH="$tmp/tools:$PATH" RUNNER_BASIC_GO_LOG="$tmp/make-test.go" \
  make -s -C "$fixture" test > "$tmp/make-test.out" 2>&1
grep -Fxq 'test -count=1 -timeout=20m ./cmd/... ./internal/...' "$tmp/make-test.go" \
  || fail 'make test must rerun core Go checks to detect changed repository inventories'
grep -Fxq 'PROFILE TESTS example passed' "$tmp/make-test.out" || fail 'make test skipped profile tests'

# The Go helper is also a supported direct entrypoint, without the profile wrapper.
mkdir -p "$fixture/tests/helpers"
cp "$ROOT/tests/helpers/profile-go.sh" "$fixture/tests/helpers/profile-go.sh"
(umask 0077; TMPDIR="$fixture/.build" PATH="$tmp/tools:$PATH" RUNNER_GO_LOG="$tmp/profile-go.log" \
  bash "$fixture/tests/helpers/profile-go.sh" example) > "$tmp/profile-go.out" 2>&1
[ "$(wc -l < "$tmp/profile-go.log")" -eq 1 ] \
  || fail 'standalone profile Go checks did not complete with isolated fixtures'
grep -q '^0022 .*test -race -count=1 ./config/profiles/example/tests$' "$tmp/profile-go.log" \
  || fail 'descriptor profile tests did not run once under umask 0022'

printf '#!/usr/bin/env bash\nexit 29\n' > "$fixture/config/profiles/example/tests/run.sh"
rc=0
bash "$fixture/dev/test-profiles.sh" > "$tmp/profiles-failure.out" 2>&1 || rc=$?
[ "$rc" -eq 29 ] || fail 'profile runner hid the original failure'
mkdir -p "$fixture/config/profiles/example/tests/e2e"
cat > "$fixture/config/profiles/example/tests/e2e/acceptance.sh" <<'SH'
#!/usr/bin/env bash
[ -z "${EXPECTED_TMPDIR:-}" ] || [ "$TMPDIR" = "$EXPECTED_TMPDIR" ] || exit 26
[ -z "${EXPECTED_UMASK:-}" ] || [ "$(umask)" = "$EXPECTED_UMASK" ] || exit 30
printf 'profile e2e %s\n' "$*"
SH
(umask 0002; TMPDIR="$fixture/.build" EXPECTED_TMPDIR="$fixture/.build" EXPECTED_UMASK=0002 \
  bash "$fixture/dev/test-profiles.sh" --e2e --slot 7) > "$tmp/profiles-e2e.out" 2>&1
grep -Fxq 'profile e2e --slot 7' "$tmp/profiles-e2e.out" \
  || fail 'profile E2E selection or arguments were lost'
bash "$fixture/dev/test-profiles.sh" --e2e --list > "$tmp/profiles-list.out"
grep -Fxq $'runner\texample\tconfig/profiles/example/tests/e2e/acceptance.sh' \
  "$tmp/profiles-list.out" || fail 'profile runner listing is incomplete'
! grep -q 'profile e2e' "$tmp/profiles-list.out" \
  || fail 'profile listing executed an acceptance runner'

# Discovery must never turn an omitted profile obligation into a passing gate.
mkdir -p "$fixture/config/profiles/undeclared/tests/e2e"
rc=0
bash "$fixture/dev/test-profiles.sh" --e2e > "$tmp/profiles-missing.out" 2>&1 || rc=$?
[ "$rc" -ne 0 ] || fail 'missing profile acceptance runner was silently skipped'
grep -q 'undeclared incomplete' "$tmp/profiles-missing.out" || fail 'missing profile was not identified'
rc=0
bash "$fixture/dev/test-profiles.sh" --e2e --list > "$tmp/profiles-list-missing.out" 2>&1 || rc=$?
[ "$rc" -ne 0 ] || fail 'profile listing accepted a missing required runner'
grep -q 'undeclared incomplete' "$tmp/profiles-list-missing.out" \
  || fail 'profile listing did not identify the missing runner'
! grep -q '^profile e2e' "$tmp/profiles-missing.out" \
  || fail 'a profile ran before the complete acceptance inventory was validated'
printf ' \n\t\n' > "$fixture/config/profiles/undeclared/tests/e2e/acceptance.not-applicable"
rc=0
bash "$fixture/dev/test-profiles.sh" --e2e > "$tmp/profiles-empty-reason.out" 2>&1 || rc=$?
[ "$rc" -ne 0 ] || fail 'not-applicable without a reason was accepted'
printf 'No runtime assets; reserved fixture directory.\n' \
  > "$fixture/config/profiles/undeclared/tests/e2e/acceptance.not-applicable"
bash "$fixture/dev/test-profiles.sh" --e2e > "$tmp/profiles-exempt.out" 2>&1
grep -q 'undeclared not-applicable: No runtime assets' "$tmp/profiles-exempt.out" \
  || fail 'explicit not-applicable reason was lost'
printf '#!/usr/bin/env bash\nexit 0\n' > "$fixture/config/profiles/undeclared/tests/e2e/acceptance.sh"
rc=0
bash "$fixture/dev/test-profiles.sh" --e2e > "$tmp/profiles-conflict.out" 2>&1 || rc=$?
[ "$rc" -ne 0 ] || fail 'conflicting runner and exemption were accepted'

empty="$tmp/empty"
mkdir -p "$empty/dev" "$empty/config/profiles"
cp "$ROOT/dev/test-profiles.sh" "$empty/dev/test-profiles.sh"
rc=0
bash "$empty/dev/test-profiles.sh" > "$tmp/profiles-empty.out" 2>&1 || rc=$?
[ "$rc" -ne 0 ] || fail 'empty profile discovery passed'
rm "$fixture/config/profiles/undeclared/tests/e2e/acceptance.sh"
rm "$fixture/config/profiles/undeclared/tests/e2e/acceptance.not-applicable"
rmdir "$fixture/config/profiles/undeclared/tests/e2e" "$fixture/config/profiles/undeclared/tests" "$fixture/config/profiles/undeclared"

# The second profile can start while the first is still running, and a failure
# prints its output while preserving both logs and the original exit code.
mkdir -p "$fixture/config/profiles/second/tests"
cat > "$fixture/config/profiles/example/tests/run.sh" <<'SH'
#!/usr/bin/env bash
[[ "$#" == 1 && "$1" == 'forwarded argument' ]] || exit 32
[ ! -e "$TMPDIR/fixture" ] || exit 35
: > "$TMPDIR/fixture"
if [[ "${SUBYARD_PROFILE_TESTS_SERIAL:-}" != 1 ]]; then
  for ((i=0; i<100; i++)); do
    [[ ! -f "$PROFILE_MARKER" ]] || break
    sleep 0.1
  done
  [[ -f "$PROFILE_MARKER" ]] || exit 34
  [[ "$TMPDIR" != "$(cat "$PROFILE_MARKER")" ]] || exit 35
fi
printf 'failure stdout\n'
printf 'failure stderr\n' >&2
exit 29
SH
cat > "$fixture/config/profiles/second/tests/run.sh" <<'SH'
#!/usr/bin/env bash
[[ "$#" == 1 && "$1" == 'forwarded argument' ]] || exit 32
[ ! -e "$TMPDIR/fixture" ] || exit 35
printf '%s\n' "$TMPDIR" > "$PROFILE_MARKER.pending"
mv "$PROFILE_MARKER.pending" "$PROFILE_MARKER"
printf 'second profile output\n'
SH
rc=0
env -u SUBYARD_PROFILE_TESTS_SERIAL PROFILE_MARKER="$tmp/parallel-started" \
  bash "$fixture/dev/test-profiles.sh" --shuffle 1 -- 'forwarded argument' > "$tmp/parallel.out" 2>&1 || rc=$?
[ "$rc" -eq 29 ] || fail 'parallel runner lost the failing profile exit'
grep -Fxq 'PROFILE TESTS SHUFFLE seed=1' "$tmp/parallel.out" || fail 'profile shuffle seed was not printed'
grep -Fxq 'failure stdout' "$tmp/parallel.out" && grep -Fxq 'failure stderr' "$tmp/parallel.out" \
  || fail 'parallel runner lost failing profile output'
grep -Fxq 'PROFILE TESTS second passed' "$tmp/parallel.out" || fail 'parallel runner missed a sibling result'
logs="$(sed -n 's/^PROFILE TESTS logs: //p' "$tmp/parallel.out")"
grep -Fxq 'failure stderr' "$logs/example/output.log" && grep -Fxq 'second profile output' "$logs/second/output.log" \
  || fail 'parallel runner did not keep separate profile logs'
rc=0
SUBYARD_PROFILE_TESTS_SERIAL=1 PROFILE_MARKER="$tmp/serial-started" \
  bash "$fixture/dev/test-profiles.sh" -- 'forwarded argument' > "$tmp/serial.out" 2>&1 || rc=$?
[ "$rc" -eq 29 ] && [ ! -e "$tmp/serial-started" ] || fail 'serial opt-out lost fail-fast execution'

# PID-only signals drain running profiles without forwarding; group signals reach children.
env -u SUBYARD_PROFILE_TESTS_SERIAL python3 - "$tmp" "$fixture/dev/test-profiles.sh" <<'PYCASE'
import os
from pathlib import Path
import signal
import subprocess
import sys
import time
import uuid
from unittest.mock import patch

tmp, wrapper = map(Path, sys.argv[1:])
root = tmp / "interrupt"
(root / "dev").mkdir(parents=True)
prefix = f"syr.runner-{uuid.uuid4().hex[:12]}."
helper = root / "dev/test-run-temp.py"
helper.write_text((wrapper.parent / helper.name).read_text().replace('PREFIX = "syr."', f'PREFIX = {prefix!r}'))
for name in ("test-profiles.sh", "run-profile-tests.py", "with-test-temp.sh"):
    (root / "dev" / name).write_bytes(wrapper.with_name(name).read_bytes())
(root / "dev/build-engine.sh").write_text("exit 0\n")
worker = root / "worker.py"
worker.write_text('''import os
from pathlib import Path
import signal
import sys
import time
marker = Path(sys.argv[1])
scratch = Path(os.environ["TMPDIR"])
def stop(signum, _frame):
    time.sleep(.5)
    try:
        (scratch / marker.name).write_text("cleanup")
        verdict = "ok"
    except OSError as error:
        verdict = str(error)
    marker.with_suffix(".verdict").write_text(verdict)
    sys.exit(128 + signum)
signal.signal(signal.SIGINT, stop)
signal.signal(signal.SIGTERM, stop)
pending = marker.with_suffix('.pending')
pending.write_text(f"{os.getppid()} {os.getpid()}")
pending.replace(marker)
while not (marker.parent / 'release').exists():
    assert scratch.is_dir(), 'running profile lost scratch'
    time.sleep(.02)
(scratch / marker.name).write_text('finished')
marker.with_suffix('.verdict').write_text('finished')
''')
bystander = root / 'bystander.py'
bystander.write_text('''import os
from pathlib import Path
import signal
import sys
import time
marker = Path(sys.argv[1])
def stop(signum, _frame):
    marker.with_suffix('.signal').write_text(str(signum))
signal.signal(signal.SIGINT, stop)
signal.signal(signal.SIGTERM, stop)
marker.write_text(str(os.getpid()))
while not marker.with_suffix('.release').exists():
    time.sleep(.02)
''')
for index in range(5):
    profile = root / "config" / "profiles" / str(index) / "tests"
    profile.mkdir(parents=True)
    # Keep bash as the runner, with a foreground child rather than an exec.
    (profile / "run.sh").write_text(f'python3 "{worker}" "$1/{index}"\n: \n')
environment = {key: value for key, value in os.environ.items()
               if not key.startswith('SUBYARD_RUN_TEMP')}
signal.signal(signal.SIGINT, signal.default_int_handler)
signal.signal(signal.SIGHUP, signal.SIG_DFL)


def state(pid):
    try:
        return Path(f"/proc/{pid}/stat").read_text().rsplit(")", 1)[1].split()
    except (FileNotFoundError, ProcessLookupError):
        return None


def alive(pid):
    fields = state(pid)
    return fields is not None and fields[0] != "Z"


# A process can exit after /proc enumeration, including after opening its stat file.
for error in (FileNotFoundError, ProcessLookupError):
    with patch.object(Path, 'read_text', side_effect=error('process vanished')):
        assert state(123) is None, f'{error.__name__}: vanished process has state'
        assert not alive(123), f'{error.__name__}: vanished process is alive'
with patch.object(Path, 'read_text', return_value='123 (fixture worker) S 1 123'):
    assert state(123) == ['S', '1', '123'] and alive(123), 'live process was ignored'
with patch.object(Path, 'read_text', return_value='123 (fixture worker) Z 1 123'):
    assert not alive(123), 'zombie process is alive'
with patch.object(Path, 'read_text', side_effect=PermissionError('stat denied')):
    try:
        state(123)
    except PermissionError:
        pass
    else:
        raise AssertionError('unexpected stat read failure was ignored')
print('ok: process state handles vanished processes and preserves live/error checks')


def roots():
    return set(Path('/tmp').glob(prefix + '*'))


def sweep():
    subprocess.run(['bash', root / 'dev/with-test-temp.sh', 'true'], env=environment, check=True)


for label, sig, target, expected, serial in (
        ("int-group", signal.SIGINT, "group", 130, False),
        ("int-pid", signal.SIGINT, "wrapper", 130, False),
        ("int-dispatcher", signal.SIGINT, "dispatcher", 130, False),
        ("term-group", signal.SIGTERM, "group", 143, False),
        ("term-pid", signal.SIGTERM, "wrapper", 143, False),
        ("term-dispatcher", signal.SIGTERM, "dispatcher", 143, False),
        ("serial-term", signal.SIGTERM, "wrapper", 143, True),
        ("serial-dispatcher", signal.SIGTERM, "dispatcher", 143, True),
        ("serial-int-group", signal.SIGINT, "group", 130, True),
        ("kill-group", signal.SIGKILL, "group", -signal.SIGKILL, False),
        ("hup-group", signal.SIGHUP, "group", -signal.SIGHUP, False)):
    marked = tmp / ("interrupt-started-" + label)
    marked.mkdir()
    output = tmp / ("profile-interrupt-" + label + ".out")
    command = ["bash", str(root / "dev/test-profiles.sh"), str(marked)]
    sibling = marked / 'bystander'
    if target != 'group':
        # Start an unrelated caller-group member before the wrapper owns any locks.
        command = ['python3', '-c', '''import os, subprocess, sys
subprocess.Popen([sys.executable, sys.argv[1], sys.argv[2]])
os.execvp(sys.argv[3], sys.argv[3:])
''', str(bystander), str(sibling), *command]
    with output.open("wb") as log:
        process = subprocess.Popen(command,
                                   stdout=log, stderr=log, start_new_session=True,
                                   env={**environment, 'SUBYARD_PROFILE_TESTS_SERIAL': str(int(serial))})
        try:
            deadline = time.monotonic() + 10
            wanted = 1 if serial else 3
            while len(list(marked.glob('[0-9]'))) < wanted or (target != 'group' and not sibling.exists()):
                assert process.poll() is None and time.monotonic() < deadline, "pool did not fill"
                time.sleep(.01)
            pids = [int(pid) for marker in marked.glob('[0-9]') for pid in marker.read_text().split()]
            assert all(int(state(pid)[2]) == process.pid for pid in pids), (
                'runner or child changed the caller process group'
            )
            live_roots = roots()
            assert len(live_roots) == 1, live_roots
            live_logs = Path(next(line.removeprefix('PROFILE TESTS logs: ') for line in
                                  output.read_text().splitlines() if line.startswith('PROFILE TESTS logs: ')))
            for index in range(11):
                padding = live_logs.parent / f'run.padding-{index}'
                padding.mkdir(exist_ok=True)
                os.utime(padding, (time.time() + 100, time.time() + 100))
            retain = ['python3', helper, 'retain', live_logs.parent]
            subprocess.run(retain, check=True)
            assert live_logs.exists(), 'retention removed active profile logs'
            started = time.monotonic()
            if target == "group":
                os.killpg(process.pid, sig)
            else:
                pid = int(state(pids[0])[1]) if target == "dispatcher" else process.pid
                os.kill(pid, sig)
                # Longer than the worker's signal cleanup: a forwarded signal must fail.
                time.sleep(.75)
                assert process.poll() is None, f'{label}: wrapper did not wait for running profiles'
                assert all(alive(pid) for pid in pids), f'{label}: PID signal killed a runner'
                assert not list(marked.glob('*.verdict')), f'{label}: PID signal reached a runner'
                assert not sibling.with_suffix('.signal').exists(), f'{label}: signal reached unrelated process'
                assert alive(int(sibling.read_text())), f'{label}: unrelated process died'
                assert roots() == live_roots, f'{label}: running profiles lost scratch'
                sweep()
                assert roots() == live_roots, f'{label}: sweep removed live scratch'
                assert sorted(p.name for p in marked.glob('[0-9]')) == [str(i) for i in range(wanted)]
                (marked / 'release').touch()
            code = process.wait(timeout=5)
            assert time.monotonic() - started < 5, label
            assert code == expected, f"profile runner returned {code} after {label}"
            assert sorted(p.name for p in marked.glob('[0-9]')) == [str(i) for i in range(wanted)], (
                "interruption started a waiting profile"
            )
            if sig in (signal.SIGKILL, signal.SIGHUP):
                deadline = time.monotonic() + 5
                while any(alive(pid) for pid in pids):
                    assert time.monotonic() < deadline, f'runner survived {label}'
                    time.sleep(.01)
                if sig == signal.SIGKILL:
                    assert roots() == live_roots, 'KILL did not leave scratch for recovery'
                # Bash may run EXIT cleanup on HUP; KILL always needs the next run's sweep.
                assert not list(marked.glob('*.verdict')), 'fatal signal ran graceful cleanup'
                sweep()
                subprocess.run(retain, check=True)
                assert not live_logs.exists(), 'abandoned profile logs not removed'
            else:
                assert all(not alive(pid) for pid in pids), f'runner survived {label}'
                verdicts = list(marked.glob('*.verdict'))
                verdict = 'ok' if target == 'group' else 'finished'
                assert len(verdicts) == wanted and all(p.read_text() == verdict for p in verdicts), (
                    f'{label}: children lost scratch during cleanup: {verdicts}'
                )
            if target != 'group':
                assert not sibling.with_suffix('.signal').exists(), f'{label}: signal reached unrelated process'
                sibling.with_suffix('.release').touch()
                deadline = time.monotonic() + 5
                while alive(int(sibling.read_text())):
                    assert time.monotonic() < deadline, f'{label}: unrelated process did not finish'
                    time.sleep(.01)
            # The wrapper and dispatcher group must be drained at wrapper exit.
            for stat in Path('/proc').glob('[0-9]*/stat'):
                fields = state(stat.parent.name)
                assert fields is None or fields[0] == 'Z' or int(fields[2]) != process.pid, (
                    f'wrapper group survived {label}: {stat.parent.name}'
                )
            assert not roots(), f'{label}: scratch root leaked: {roots()}'
        finally:
            try:
                os.killpg(process.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            for marker in marked.glob('[0-9]'):
                for pid in marker.read_text().split():
                    try:
                        os.kill(int(pid), signal.SIGKILL)
                    except ProcessLookupError:
                        pass
            process.wait(timeout=5)
            sweep()
print('ok: profile cancellation drains children, preserves scratch and inherits run locks')
PYCASE

# A cleanup refusal cannot replace a profile failure with status 1.
python3 - "$fixture/dev/test-run-temp.py" <<'PYCASE'
from pathlib import Path
import sys
path = Path(sys.argv[1])
path.write_text(path.read_text().replace('if sys.argv[1] == "clean":',
    'if sys.argv[1] == "clean":\n        raise OSError("fixture cleanup failure")'))
PYCASE
rc=0
SUBYARD_PROFILE_TESTS_SERIAL=1 bash "$fixture/dev/test-profiles.sh" -- 'forwarded argument' \
  > "$tmp/profile-cleanup-failure.out" 2>&1 || rc=$?
[ "$rc" -eq 29 ] || fail 'profile cleanup replaced the native failure'
cp "$ROOT/dev/test-run-temp.py" "$fixture/dev/test-run-temp.py"
# The refusal intentionally left a root; recover it before the fixture is removed.
bash "$fixture/dev/with-test-temp.sh" true

# The selected matrix uses real children/masks, rejects empty/missing checks,
# and preserves the first operation failure before later masks.
cat > "$tmp/permission-check.py" <<'PYCASE'
import os
import unittest
class Permission(unittest.TestCase):
    def test_actual_mask(self):
        mask = os.umask(0)
        os.umask(mask)
        self.assertIn(mask, (0o22, 0o2, 0o77))
        print(f'actual-mask={mask:04o}')
PYCASE
cat > "$tmp/permission-check.sh" <<'SH'
#!/usr/bin/env bash
printf 'shell-mask=%s\n' "$(umask)"
exit "${RUNNER_PERMISSION_FAILURE:-0}"
SH
bash "$fixture/tests/helpers/permission-umasks.sh" "$tmp/permission-check.py" "$tmp/permission-check.sh" > "$tmp/matrix.out" 2>&1
for mask in 0022 0002 0077; do
  grep -Fxq "actual-mask=$mask" "$tmp/matrix.out" || fail 'Python matrix mask overridden'
  grep -Fxq "shell-mask=$mask" "$tmp/matrix.out" || fail 'Shell matrix mask overridden'
done
for selection in empty missing zero; do
  args=()
  case "$selection" in
    missing) args=("$tmp/missing.py") ;;
    zero) printf 'import unittest\n' > "$tmp/zero.py"; args=("$tmp/zero.py") ;;
  esac
  rc=0
  bash "$fixture/tests/helpers/permission-umasks.sh" "${args[@]}" > "$tmp/matrix-$selection.out" 2>&1 || rc=$?
  [ "$rc" -ne 0 ] || fail "matrix accepted $selection selection"
done
rc=0
RUNNER_PERMISSION_FAILURE=34 bash "$fixture/tests/helpers/permission-umasks.sh" "$tmp/permission-check.sh" > "$tmp/matrix-failed.out" 2>&1 || rc=$?
[ "$rc" -eq 34 ] || fail 'matrix hid native Shell exit'
! grep -q 'umask=0002' "$tmp/matrix-failed.out" || fail 'matrix continued after operation failed'

printf 'ok: runners preserve results, logs, fail-fast and failure exit codes\n'
