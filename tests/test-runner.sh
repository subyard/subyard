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
case " $* " in
  *' test -list '*)
    [ "${RUNNER_FAIL_LIST:-}" != 1 ] || exit 28
    while [ "$1" != -list ]; do shift; done
    shift
    # List exactly the explicitly requested top-level names, as go test does.
    tr '|()^$' '\n' <<< "$1" | while IFS= read -r name; do
      [ -z "$name" ] || [ "$name" = "${RUNNER_MISSING_TEST:-}" ] || printf '%s\n' "$name"
    done
    ;;
  *' test -v '*)
    [ "${#TMPDIR}" -ge 249 ] && [ "$GOTMPDIR" = "$TMPDIR" ] || exit 25 # the long-path check on a short path
    printf '%s\n' "${RUNNER_VERBOSE_RESULT:-ok}" ;;
  *' test -race '*)
    [ "$TMPDIR" = "${SUBYARD_RUN_TEMP:-/tmp}" ] || exit 25
    printf '%s %s\n' "$(umask)" "$*" >> "$RUNNER_GO_LOG"
    [ "$(umask)" != "${RUNNER_FAIL_UMASK:-}" ] || exit 24
    if [ "$(umask)" = "${RUNNER_BLOCK_UMASK:-}" ]; then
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
[ "${RUNNER_FAIL_BUILD:-}" != 1 ] || exit 27
root="$(cd "$(dirname "$0")/.." && pwd)"
printf '#!/usr/bin/env bash\n' > "$root/.build/yard"
chmod +x "$root/.build/yard"
SH
chmod +x "$fixture/dev/build-engine.sh"
printf '#!/usr/bin/env bash\n' > "$fixture/dev/build-profiles.sh"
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
  cat > "$fixture/tests/$suite.sh" <<'SH'
#!/usr/bin/env bash
set -eu
[ "$(umask)" = 0022 ]
[ "$TMPDIR" = "$GOTMPDIR" ] && [ "$TMPDIR" = "$SUBYARD_OWNER_LOCK_ROOT" ] || exit 1
[ -d "$SUBYARD_TEST_LOG_DIR" ] && [ ! -e "$TMPDIR/fixture" ] || exit 1
: > "$TMPDIR/fixture"
# A child that reads stdin must not consume the remaining manifest entries.
cat >/dev/null
SH
done
printf 'contract.sh\nafter-input.sh\n' > "$fixture/tests/suites/contract.list"
printf '#!/usr/bin/env bash\nprintf "SKIP: fixture reason\\n"\n' > "$fixture/tests/after-input.sh"

run_fixture() {
  local label="$1"; shift
  env PATH="$tmp/tools:$PATH" RUNNER_GO_LOG="$tmp/$label.go" TMPDIR="$fixture/.build" \
    bash "$fixture/tests/run.sh" "$@" > "$tmp/$label.out" 2>&1
}
# recorded LABEL: "CHECK STATUS EXIT" for every check and the final run, in execution order.
recorded() {
  awk -F '\t' 'NR > 1 { print ($1 == "run" ? "run" : $3), $4, $5 }' "$(sed -n 's/^RESULTS //p' "$tmp/$1.out")"
}
# refused EXIT CHECK LABEL [ARG...]: the check fails, nothing runs after it, and the run keeps its exit.
refused() {
  local expected="$1" check="$2" rc=0
  shift 2
  run_fixture "$@" || rc=$?
  [ "$rc" -eq "$expected" ] || fail "$1: exit $rc, expected $expected"
  [ "$(recorded "$1" | tail -n 2)" = "$check failed $expected"$'\n'"run failed $expected" ] \
    || fail "$1: the failure is not the last recorded check"
}

(umask 0077; run_fixture success)
awk '!/-count=1/ { exit 1 }
  $1 == "0022" && (/-run / || !/\.\/cmd\/\.\.\. \.\/internal\/\.\.\./) { exit 1 }
  $1 != "0022" && (!/-run / || /\.\/cmd\/\.\.\./ || /\.\/internal\/\.\.\./) { exit 1 }
  { masks[$1]++; count++ }
  END { if (count != 3 || masks["0002"] != 1 || masks["0022"] != 1 || masks["0077"] != 1) exit 1 }
' "$tmp/success.go" || fail 'full/focused Go race runs did not preserve uncached umask coverage'
! recorded success | grep -v ' passed 0$' || fail 'successful run recorded a failure'
for check in syntax gofmt go-vet build build-layout go-race go-long-tmpdir go-fuzz observation-fuzz manifests \
  tests/{preflight,unit,contract,after-input,integration}.sh checkout-unchanged run; do
  [ "$(recorded success | grep -c "^$check ")" = 1 ] || fail "successful run did not record $check once"
done
grep -Fxq 'SKIP: fixture reason' "$tmp/success.out" || fail 'a passed check hid what it skipped'

# The parts of the shell checks are disjoint and cover the whole selection, also when shuffled
# and for a check without a measured duration.
printf '40 part-1\n30 unit.sh\n20 contract.sh\n' > "$fixture/tests/suites/shell-seconds.txt"
part_checks() { recorded "$1" | grep -Ev '^(go-toolchain|build|checkout-unchanged|run) ' || true; }
run_fixture whole-shell --shell
for part in 1 2 3; do
  run_fixture "part-$part" --shell --part "$part/3" --shuffle "$part"
  part_checks "part-$part" | grep '^tests/' >/dev/null || fail "part $part/3 has no test"
done
cmp -s <(for part in 1 2 3; do part_checks "part-$part"; done | sort) <(part_checks whole-shell | sort) \
  || fail 'the parts do not run each shell check once'
for arguments in '--shell --part 0/2' '--shell --part 3/2' '--shell --part 1' '--part 1/2' '--go --part 1/2' '--shell --part 1/2 unit.sh' '--shell missing.sh'; do
  rc=0
  # shellcheck disable=SC2086 # Each case is a list of plain words.
  run_fixture part-refusal $arguments || rc=$?
  [ "$rc" -eq 2 ] || fail "accepted: $arguments"
done

printf '#!/usr/bin/env bash\nexit 23\n' > "$fixture/tests/unit.sh"
refused 23 tests/unit.sh failure --shell
RUNNER_FAIL_UMASK=0022 refused 24 go-race umask-failure
RUNNER_FAIL_UMASK=0002 refused 24 go-race focused-failure
RUNNER_FAIL_LIST=1 refused 28 go-race list-failure
RUNNER_FAIL_BUILD=1 refused 2 build build-failure # make reports 2 for a failed recipe
RUNNER_MISSING_TEST=TestProjectStoreConformance refused 1 go-race missing-selection
RUNNER_VERBOSE_RESULT='--- SKIP: TestFixture' refused 1 go-long-tmpdir skipped-selection
printf 'unlisted\n' > "$fixture/tests/unlisted.sh"
refused 1 manifests unlisted-test --shell
rm "$fixture/tests/unlisted.sh"
# A failure inside a composite function must still stop it, even if its last command would pass.
printf 'if\n' > "$fixture/scripts/00-broken.sh"
refused 2 syntax syntax-failure
rm "$fixture/scripts/00-broken.sh"

# Signals during a foreground check must finalize the active check and run as failed.
python3 - "$fixture/tests/run.sh" "$tmp" <<'PY'
import os
from pathlib import Path
import signal
import subprocess
import sys
import time

runner, root = map(Path, sys.argv[1:])
signal.signal(signal.SIGINT, signal.default_int_handler)
for sig in (signal.SIGINT, signal.SIGTERM):
    marker, output = root / f'blocked-{sig}', root / f'signal-{sig}.out'
    # This detached fixture models a separate top-level run, with fresh ownership.
    env = {key: value for key, value in os.environ.items() if not key.startswith('SUBYARD_RUN_TEMP')}
    env.update(PATH=f"{root / 'tools'}:{env['PATH']}", RUNNER_GO_LOG=str(root / 'signal.go'),
               RUNNER_BLOCK_UMASK='0077', RUNNER_SIGNAL_MARKER=str(marker))
    with output.open('w') as log:
        process = subprocess.Popen(['bash', runner], stdout=log, stderr=log, env=env, start_new_session=True)
    try:
        deadline = time.monotonic() + 10
        while not marker.exists():
            assert process.poll() is None and time.monotonic() < deadline, 'runner did not reach the blocked check'
            time.sleep(.05)
        os.killpg(process.pid, sig)
        assert process.wait(timeout=10) == -sig, process.returncode
    finally:
        if process.poll() is None:
            os.killpg(process.pid, signal.SIGKILL)
            process.wait(timeout=5)
    summary = next(line for line in output.read_text().splitlines() if line.startswith('RESULTS '))[8:]
    rows = [line.split('\t') for line in Path(summary).read_text().splitlines()]
    assert [row[2:5] for row in rows[-2:]] == [
        ['go-race', 'failed', str(128 + sig)], ['all', 'failed', str(128 + sig)]], rows[-2:]
PY

# Profiles own their test entrypoints; discovery does not require core registration.
cp "$ROOT/dev/test-profiles.sh" "$ROOT/dev/run-profile-tests.py" "$fixture/dev/"
profiles() { TMPDIR="$fixture/.build" bash "$fixture/dev/test-profiles.sh" "$@" > "$tmp/profiles.out" 2>&1; }
profiles_refused() {
  local rc=0
  profiles "${@:2}" || rc=$?
  [ "$rc" -eq "$1" ] || fail "profile runner returned $rc, expected $1: ${*:2}"
}
example="$fixture/config/profiles/example/tests"
undeclared="$fixture/config/profiles/undeclared/tests/e2e"
profiles_refused 1
mkdir -p "$example/e2e"
printf '#!/usr/bin/env bash\n[ "$TMPDIR" = "$SUBYARD_RUN_TEMP" ] && [ "$(umask)" = 0022 ] || exit 25\n' > "$example/run.sh"
(umask 0002; profiles)
grep -Fxq 'PROFILE TESTS example passed' "$tmp/profiles.out" || fail 'profile tests were not discovered'
cp "$example/run.sh" "$tmp/profile-run.sh"
printf 'kill -KILL "$$"\n' > "$example/run.sh"
profiles_refused 137
cp "$tmp/profile-run.sh" "$example/run.sh"

# The Go helper is also a supported direct entrypoint, without the profile wrapper.
cp "$ROOT/tests/helpers/profile-go.sh" "$fixture/tests/helpers/profile-go.sh"
(umask 0077; TMPDIR="$fixture/.build" PATH="$tmp/tools:$PATH" RUNNER_GO_LOG="$tmp/profile-go.log" \
  bash "$fixture/tests/helpers/profile-go.sh" example) > "$tmp/profile-go.out" 2>&1
[ "$(cat "$tmp/profile-go.log")" = "0022 -C $fixture test -race -count=1 ./config/profiles/example/tests" ] \
  || fail 'descriptor profile tests did not run once under umask 0022'

# Discovery must never turn an omitted profile obligation into a passing gate, and refuses
# before any acceptance runner starts.
printf '#!/usr/bin/env bash\nprintf "profile e2e %%s\\n" "$*"\n' > "$example/e2e/acceptance.sh"
profiles --e2e --slot 7
grep -Fxq 'profile e2e --slot 7' "$tmp/profiles.out" || fail 'profile E2E selection or arguments were lost'
mkdir -p "$undeclared"
incomplete() {
  profiles_refused 1 --e2e
  ! grep -q '^profile e2e' "$tmp/profiles.out" || fail "$1: a profile ran before the inventory was validated"
  profiles_refused 1 --e2e --list
}
incomplete 'missing runner'
printf ' \n\t\n' > "$undeclared/acceptance.not-applicable"
incomplete 'exemption without a reason'
printf 'No runtime assets; reserved fixture directory.\n' > "$undeclared/acceptance.not-applicable"
profiles --e2e --list
grep -Fxq $'runner\texample\tconfig/profiles/example/tests/e2e/acceptance.sh' "$tmp/profiles.out" \
  && grep -Fxq $'not-applicable\tundeclared\tconfig/profiles/undeclared/tests/e2e/acceptance.not-applicable' "$tmp/profiles.out" \
  || fail 'profile runner listing is incomplete'
printf '#!/usr/bin/env bash\n' > "$undeclared/acceptance.sh"
incomplete 'runner with an exemption'
rm "$undeclared/acceptance.sh" "$undeclared/acceptance.not-applicable"
rmdir "$undeclared" "$fixture/config/profiles/undeclared/tests" "$fixture/config/profiles/undeclared"

# Profiles run in parallel with their own scratch, and one failure keeps its exit code.
mkdir -p "$fixture/config/profiles/second/tests"
cat > "$example/run.sh" <<'SH'
#!/usr/bin/env bash
[ "$*" = 'forwarded argument' ] && [ ! -e "$TMPDIR/fixture" ] || exit 35
: > "$TMPDIR/fixture"
for ((i=0; i<100; i++)); do
  [ "${SUBYARD_PROFILE_TESTS_SERIAL:-}" != 1 ] && [ ! -f "$PROFILE_MARKER" ] || exit 29
  sleep 0.1
done
exit 34
SH
cat > "$fixture/config/profiles/second/tests/run.sh" <<'SH'
#!/usr/bin/env bash
[ "$*" = 'forwarded argument' ] && [ ! -e "$TMPDIR/fixture" ] || exit 35
: > "$TMPDIR/fixture"
: > "$PROFILE_MARKER"
SH
unset SUBYARD_PROFILE_TESTS_SERIAL
PROFILE_MARKER="$tmp/parallel-started" profiles_refused 29 --shuffle 1 -- 'forwarded argument'
grep -Fxq 'PROFILE TESTS second passed' "$tmp/profiles.out" || fail 'parallel runner missed a sibling result'
SUBYARD_PROFILE_TESTS_SERIAL=1 PROFILE_MARKER="$tmp/serial-started" profiles_refused 29 -- 'forwarded argument'
[ ! -e "$tmp/serial-started" ] || fail 'serial opt-out lost fail-fast execution'

# A cleanup refusal cannot replace a profile failure with status 1.
python3 - "$fixture/dev/test-run-temp.py" <<'PYCASE'
from pathlib import Path
import sys
path = Path(sys.argv[1])
path.write_text(path.read_text().replace('if sys.argv[1] == "clean":',
    'if sys.argv[1] == "clean":\n        raise OSError("fixture cleanup failure")'))
PYCASE
SUBYARD_PROFILE_TESTS_SERIAL=1 profiles_refused 29 -- 'forwarded argument'
grep -q 'fixture cleanup failure' "$tmp/profiles.out" || fail 'the cleanup fixture did not fail'
cp "$ROOT/dev/test-run-temp.py" "$fixture/dev/test-run-temp.py"
# The refusal intentionally left a root; recover it before the fixture is removed.
bash "$fixture/dev/with-test-temp.sh" true

# PID-only signals drain running profiles without forwarding; group signals reach children. No
# waiting profile starts, the run is not a pass, and no process or live scratch is lost.
python3 - "$tmp" "$fixture/dev" <<'PYCASE'
import os
from pathlib import Path
import signal
import subprocess
import sys
import time
import uuid

tmp, dev = map(Path, sys.argv[1:])
root = tmp / 'interrupt'
(root / 'dev').mkdir(parents=True)
prefix = f'syr.runner-{uuid.uuid4().hex[:12]}.'
for name in ('test-profiles.sh', 'run-profile-tests.py', 'with-test-temp.sh', 'test-run-temp.py'):
    (root / 'dev' / name).write_text((dev / name).read_text().replace('PREFIX = "syr."', f'PREFIX = {prefix!r}'))
(root / 'dev/build-engine.sh').write_text('exit 0\n')
worker = root / 'worker.py'
worker.write_text("""import os, signal, sys, time
from pathlib import Path
marker, scratch = Path(sys.argv[1]), Path(os.environ['TMPDIR'])
def finish(verdict, code):
    (scratch / marker.name).write_text(verdict)
    marker.with_suffix('.verdict').write_text(verdict)
    sys.exit(code)
def stop(signum, _frame):
    time.sleep(.3)
    finish('signalled', 128 + signum)
signal.signal(signal.SIGINT, stop)
signal.signal(signal.SIGTERM, stop)
marker.with_suffix('.pending').write_text(str(os.getpid()))
marker.with_suffix('.pending').replace(marker)
while not (marker.parent / 'release').exists():
    time.sleep(.02)
finish('finished', 0)
""")
for index in range(5):
    profile = root / 'config/profiles' / str(index) / 'tests'
    profile.mkdir(parents=True)
    # Keep bash as the runner, with a foreground child rather than an exec.
    (profile / 'run.sh').write_text(f'python3 "{worker}" "$1/{index}"\n: \n')
environment = {key: value for key, value in os.environ.items() if not key.startswith('SUBYARD_RUN_TEMP')}
signal.signal(signal.SIGINT, signal.default_int_handler)


def alive(pid):
    try:
        return Path(f'/proc/{pid}/stat').read_text().rsplit(')', 1)[1].split()[0] != 'Z'
    except (FileNotFoundError, ProcessLookupError):
        return False


def parent(pid):
    return int(Path(f'/proc/{pid}/stat').read_text().rsplit(')', 1)[1].split()[1])


def roots():
    return set(Path('/tmp').glob(prefix + '*'))


def sweep():
    subprocess.run(['bash', root / 'dev/with-test-temp.sh', 'true'], env=environment, check=True)


for label, sig, group, expected, serial in (
        ('int-group', signal.SIGINT, True, 130, False), ('int-pid', signal.SIGINT, False, 130, False),
        ('term-pid', signal.SIGTERM, False, 143, False), ('serial-term', signal.SIGTERM, False, 143, True),
        ('dispatcher', signal.SIGTERM, False, 143, False), ('serial-dispatcher', signal.SIGTERM, False, 143, True),
        ('kill-group', signal.SIGKILL, True, -signal.SIGKILL, False)):
    marked = tmp / ('interrupt-' + label)
    marked.mkdir()
    wanted = ['0'] if serial else ['0', '1', '2']
    started = lambda: sorted(path.name for path in marked.glob('[0-9]'))
    verdicts = lambda: [path.read_text() for path in marked.glob('*.verdict')]
    with (marked / 'output').open('wb') as log:
        process = subprocess.Popen(['bash', root / 'dev/test-profiles.sh', marked], stdout=log, stderr=log,
                                   start_new_session=True,
                                   env={**environment, 'SUBYARD_PROFILE_TESTS_SERIAL': str(int(serial))})
    try:
        deadline = time.monotonic() + 10
        while started() != wanted:
            assert process.poll() is None and time.monotonic() < deadline, f'{label}: pool did not fill'
            time.sleep(.01)
        pids, live = [int((marked / name).read_text()) for name in wanted], roots()
        assert len(live) == 1, live
        # The dispatcher is the parent of the worker's bash runner; its own cancellation is not a pass.
        target = parent(parent(pids[0])) if label.endswith('dispatcher') else process.pid
        (os.killpg if group else os.kill)(target, sig)
        if not group:
            # Longer than the worker's signal cleanup: a forwarded signal must fail.
            time.sleep(.6)
            sweep()
            assert process.poll() is None and all(map(alive, pids)) and not verdicts() and roots() == live, (
                f'{label}: a PID signal did not wait for the running profiles')
            (marked / 'release').touch()
        code = process.wait(timeout=5)
        assert code == expected and started() == wanted, (label, code, started())
        if sig == signal.SIGKILL:
            deadline = time.monotonic() + 5
            while any(map(alive, pids)):
                assert time.monotonic() < deadline, f'runner survived {label}'
                time.sleep(.01)
            sweep()
        else:
            assert not any(map(alive, pids)), f'runner survived {label}'
            assert verdicts() == ['signalled' if group else 'finished'] * len(wanted), (label, verdicts())
        assert not roots(), f'{label}: scratch root leaked: {roots()}'
    finally:
        for target in (process.pid,):
            try:
                os.killpg(target, signal.SIGKILL)
            except ProcessLookupError:
                pass
        process.wait(timeout=5)
        sweep()
PYCASE

# The selected matrix uses real children/masks, rejects empty/missing/skipped checks,
# and preserves the first operation failure before later masks.
matrix="$fixture/tests/helpers/permission-umasks.sh"
cat > "$tmp/permission-check.py" <<'PYCASE'
import os
import unittest
class Permission(unittest.TestCase):
    def test_actual_mask(self):
        mask = os.umask(0)
        os.umask(mask)
        print(f'actual-mask={mask:04o}')
PYCASE
printf '#!/usr/bin/env bash\nprintf "shell-mask=%%s\\n" "$(umask)"\nexit "${RUNNER_PERMISSION_FAILURE:-0}"\n' > "$tmp/permission-check.sh"
bash "$matrix" "$tmp/permission-check.py" "$tmp/permission-check.sh" > "$tmp/matrix.out" 2>&1
for mask in 0022 0002 0077; do
  grep -Fxq "actual-mask=$mask" "$tmp/matrix.out" && grep -Fxq "shell-mask=$mask" "$tmp/matrix.out" \
    || fail 'permission matrix mask overridden'
done
printf 'import unittest\n' > "$tmp/zero.py"
printf 'import unittest\n@unittest.skip("fixture")\nclass Skipped(unittest.TestCase):\n    def test(self): pass\n' > "$tmp/skipped.py"
for selection in '' "$tmp/missing.py" "$tmp/zero.py" "$tmp/skipped.py"; do
  ! bash "$matrix" ${selection:+"$selection"} > "$tmp/matrix.out" 2>&1 || fail "matrix accepted selection: $selection"
done
rc=0
RUNNER_PERMISSION_FAILURE=34 bash "$matrix" "$tmp/permission-check.sh" > "$tmp/matrix.out" 2>&1 || rc=$?
[ "$rc" -eq 34 ] && [ "$(grep -c shell-mask "$tmp/matrix.out")" = 1 ] || fail 'matrix hid a native failure'

printf 'ok: runners preserve results, fail-fast and failure exit codes\n'
