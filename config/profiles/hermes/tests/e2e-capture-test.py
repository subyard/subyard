#!/usr/bin/env python3
"""Exercise actual Hermes capture and cleanup with disposable transport."""
import fcntl
import json
import shlex
import os
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile
import time

SOURCE = Path(__file__).resolve().parent / 'e2e'
DIAGNOSTIC = b'controlled broker failure: connection refused; token=private-fixture\n'


def check_runtime_wait_and_route():
    with tempfile.TemporaryDirectory(prefix='subyard-hermes-runtime-', dir='/tmp') as temporary:
        root = Path(temporary)
        engine = root/'yard'
        engine.write_text(r'''#!/usr/bin/python3
import json, os, pathlib, sys
root=pathlib.Path(__file__).parent
assert sys.argv[1:] == ['-Y', 'fixture', 'profile', 'status', 'github', '--json']
calls=root/'calls'
count=int(calls.read_text())+1 if calls.exists() else 1
calls.write_text(str(count))
mode=os.environ['WAIT_MODE']
print('PRIVATE_RUNTIME_CANARY', file=sys.stderr)
if mode == 'invalid': print('PRIVATE_RUNTIME_CANARY')
else: print(json.dumps({'runtime':'ready' if mode in ('ready','native','timeout') or mode == 'retry' and count == 3 else 'pending', 'ready':False}))
raise SystemExit(23 if mode == 'native' else 124 if mode == 'timeout' else 0)
''')
        engine.chmod(0o700)
        script = r'''set -euo pipefail
. "$1"
YARD=fixture YARD_BIN=$2 STATE=$3
before=$(pwd; set +o; trap -p)
. "$1"
[ "$before" = "$(pwd; set +o; trap -p)" ]
SECONDS=0
timeout() { [ "$1 $2 $3" = '--signal=TERM --kill-after=2 5' ] || exit 99; shift 3; "$@"; }
sleep() { SECONDS=$((SECONDS + 200)); }
hermes_capture_release_readiness() { printf '%s\n' "$1" > "$STATE/capture"; return 59; }
hermes_wait_github_runtime_or_report 600
'''
        parser_exit = subprocess.run(['jq', '-e', '.runtime == "ready"'], input=b'PRIVATE_RUNTIME_CANARY\n', capture_output=True).returncode
        for mode, expected, count in (('ready',0,1), ('retry',0,3), ('stale',1,3), ('native',23,3), ('timeout',124,3), ('invalid',parser_exit,3)):
            (root/'calls').unlink(missing_ok=True)
            (root/'capture').unlink(missing_ok=True)
            result = subprocess.run(['bash', '-c', script, 'fixture', str(SOURCE/'failure-capture.sh'), str(engine), str(root)],
                env=dict(os.environ, WAIT_MODE=mode), capture_output=True, timeout=5)
            assert result.returncode == expected, (mode, result.returncode, result.stderr)
            assert b'PRIVATE_RUNTIME_CANARY' not in result.stdout+result.stderr
            assert (root/'calls').read_text() == str(count)
            assert (root/'capture').exists() == bool(expected)
            if expected: assert (root/'capture').read_text() == str(expected)+'\n'
        route = r'''set -euo pipefail
. "$1"
STATE=$2 mode=$3 YARD=fixture TAILSCALE_IP=100.127.1.1 dashboard_port=34123
hermes_capture_release_readiness() { printf 'capture %s\n' "$1" >> "$STATE/route"; return 59; }
yard() {
  printf '%s\n' "$*" >> "$STATE/route"
  case "$*" in
    'fixture config set HERMES_DASHBOARD_ADVERTISE_HOST 100.127.1.1 --scope yard --yes') [ "$mode" != first ] || return 23 ;;
    'fixture config set HERMES_DASHBOARD_HOST_PORT 34123 --scope yard --yes') [ "$mode" != second ] || return 37 ;;
    *) exit 99 ;;
  esac
}
hermes_configure_dashboard_route
'''
        for mode, expected, setters in (('success',0,2), ('first',23,1), ('second',37,2)):
            (root/'route').unlink(missing_ok=True)
            result = subprocess.run(['bash', '-c', route, 'fixture', str(SOURCE/'failure-capture.sh'), str(root), mode], capture_output=True, timeout=5)
            assert result.returncode == expected
            lines=(root/'route').read_text().splitlines()
            assert sum(' config set ' in line for line in lines) == setters
            if expected: assert lines[-1] == 'capture '+str(expected)


def check_repeat_init_diagnostic():
    repeat = 'setting() { printf fixture; }\nROOT=$REPEAT_ROOT SUBYARD_CONFIG_HOME=$REPEAT_ROOT\nhermes_repeat_init\n'
    with tempfile.TemporaryDirectory(prefix='subyard-hermes-readiness-', dir='/tmp') as temporary:
        root = Path(temporary)
        (root/'dev/e2e').mkdir(parents=True)
        (root/'dev/e2e/lib-repeat-init-signature.sh').write_text('repeat_init_signature() { printf stable; }\n')
        engine = root/'yard'
        engine.write_text('''#!/usr/bin/python3
import json, os, pathlib, sys, time
root = pathlib.Path(__file__).parent
args = sys.argv[1:]
with (root/'calls').open('a') as output: output.write(json.dumps(args)+'\\n')
assert args[:2] == ['-Y', 'fixture']
if args[2:] == ['profile', 'status', 'github', '--json']:
    if os.environ['READINESS_MODE'] == 'timeout': time.sleep(2)
    print(json.dumps(dict(runtime='ready' if len((root/'calls').read_text().splitlines()) > 1 else 'unavailable', configured=False, ready=False)))
    raise SystemExit()
assert args[2:] == ['migrate', '--check', '--json']
print('PRIVATE_SENTINEL', file=sys.stderr)
print((root/'response').read_text())
raise SystemExit({'native-failure': 17, 'oversize': 23}.get(os.environ['READINESS_MODE'], 0))
''')
        engine.chmod(0o700)
        bound = root/'timeout'
        bound.write_text('''#!/bin/sh
test "$1 $2" = '--signal=TERM --kill-after=2' || exit 99
deadline=$3
case "$deadline" in 1|2|3|4|5|15) ;; *) exit 99 ;; esac
shift 3
if [ "$deadline" = 15 ]; then
    test "$*" = "${0%/*}/yard -Y fixture migrate --check --json" || exit 99
    : > "${0%/*}/inspection-attempted" || exit 99
    # Model a deadline that expires before the engine can start.
    [ "$READINESS_MODE" != repeat-timeout ] || exit 124
elif [ "$READINESS_MODE" = timeout ]; then
    exec /usr/bin/timeout --signal=TERM --kill-after=0.1 0.1 "$@"
fi
exec "$@"
''')
        bound.chmod(0o700)
        report = {'schemaVersion': 1, 'outcome': {'status': 'migration-required',
            'code': 'transition-required', 'reachedGoal': False, 'message': 'PRIVATE_SENTINEL'},
            'plan': 'PRIVATE_SENTINEL', 'consequences': ['PRIVATE_SENTINEL'],
            'decisions': [{'resource': 'activation.github-runtime', 'scope': 'activation',
                          'decision': 'canonicalize', 'result': 'converged'},
                         {'resource': 'activation.PRIVATE_SENTINEL', 'scope': 'activation',
                          'decision': 'canonicalize', 'result': 'PRIVATE_SENTINEL'}],
            'blockers': [{'code': 'dependency-unavailable', 'message': 'PRIVATE_SENTINEL'}]}
        script = '''set -euo pipefail
. "$1"
YARD=fixture YARD_BIN="$2"
yard() {
  case "$*" in
    'fixture start --yes') return 0 ;;
    'fixture init --yes') return "$REPEAT_EXIT" ;;
    *) exit 99 ;;
  esac
}
''' + repeat
        for mode, original, native, capture in (('report', 23, 0, 0), ('invalid', 23, 0, 2),
                ('native-failure', 23, 17, 0), ('oversize', 37, 23, 2),
                ('repeat-timeout', 23, 124, 2), ('success', 0, 0, 0)):
            (root/'inspection-attempted').unlink(missing_ok=True)
            (root/'calls').unlink(missing_ok=True)
            (root/'response').write_text({'invalid': 'PRIVATE_SENTINEL', 'oversize': 'PRIVATE_SENTINEL' * 131072}
                                        .get(mode, json.dumps(report)))
            result = subprocess.run(['bash', '-c', script, 'fixture', str(SOURCE/'failure-capture.sh'), str(engine)],
                env=dict(os.environ, PATH=str(root)+':'+os.environ['PATH'], READINESS_MODE=mode, REPEAT_ROOT=str(root),
                         REPEAT_EXIT=str(original)), capture_output=True, text=True, timeout=5)
            assert result.returncode == original, 'repeat-init failure was replaced'
            assert 'PRIVATE_SENTINEL' not in result.stdout+result.stderr, 'private inspection bytes escaped'
            assert (root/'inspection-attempted').exists() == bool(original), mode
            assert (root/'calls').exists() == bool(original and mode != 'repeat-timeout'), mode
            if not original:
                assert result.stdout == '' and result.stderr == ''
                continue
            expected = f'HERMES_RELEASE_DIAGNOSTIC original_exit_code={original} native_exit_code={native} capture_exit_code={capture}'
            assert expected in result.stdout, 'inspection native/capture exits were conflated'
            if capture == 0:
                line, = [line for line in result.stdout.splitlines() if line.startswith('HERMES_RELEASE_READINESS=')]
                value = json.loads(line.split('=', 1)[1])
                assert value['changed_activation_owners'] == ['activation.github-runtime']
                assert value['other_changed_decisions'] == 1
                assert value['blocker_codes'] == {'dependency-unavailable': 1}

        (root/'response').write_text(json.dumps(report))
        wait = 'hermes_wait_github_runtime_or_report\n'
        route = 'hermes_configure_dashboard_route\n'
        script = '''set -euo pipefail
. "$1"
YARD=fixture YARD_BIN="$2" TAILSCALE_IP=100.127.254.20 dashboard_port=19119
sleep() { SECONDS=$((SECONDS + 10)); }
yard() { printf '%s\\n' "$*" >>"$YARD_BIN.route-calls"; return 23; }
'''
        for mode in ('reconnect', 'timeout', 'route-failure'):
            (root/'calls').unlink(missing_ok=True)
            started = time.monotonic()
            result = subprocess.run(['bash', '-c', script + (route if mode == 'route-failure' else wait),
                'fixture', str(SOURCE/'failure-capture.sh'), str(engine)], capture_output=True, text=True,
                env=dict(os.environ, PATH=str(root)+':'+os.environ['PATH'], READINESS_MODE=mode, REPEAT_ROOT=str(root)), timeout=7)
            assert result.returncode == {'reconnect': 0, 'timeout': 124, 'route-failure': 23}[mode]
            assert time.monotonic() - started < 5, 'reconnect wait was not bounded'
            assert 'PRIVATE_SENTINEL' not in result.stdout+result.stderr
            calls = [json.loads(line)[2:] for line in (root/'calls').read_text().splitlines()]
            if mode == 'reconnect':
                assert calls == [['profile', 'status', 'github', '--json']]*2
                assert not result.stdout and not result.stderr
            else:
                assert calls[-1] == ['migrate', '--check', '--json']
                assert '"changed_activation_owners": ["activation.github-runtime"]' in result.stdout
            route_calls = root/'yard.route-calls'
            if mode == 'route-failure':
                assert route_calls.read_text().splitlines() == [
                    'fixture config set HERMES_DASHBOARD_ADVERTISE_HOST 100.127.254.20 --scope yard --yes']
            else:
                assert not route_calls.exists(), 'runtime wait performed a mutation'


def check(original=23, cleanup=0, fault=''):
    with tempfile.TemporaryDirectory(prefix='subyard-hermes-capture-', dir='/tmp') as temporary:
        root = Path(temporary)
        target = root / 'config/profiles/hermes/tests/e2e'
        target.mkdir(parents=True)
        for name in ('acceptance.sh', 'failure-capture.sh'):
            shutil.copyfile(SOURCE / name, target / name)
        (root / 'dev').mkdir()
        shutil.copyfile(SOURCE.parents[4] / 'dev/test-run-temp.py', root / 'dev/test-run-temp.py')
        (root / 'bin').mkdir()
        for name in ('systemctl', 'journalctl', 'incus'):
            command = root / 'bin' / name
            command.write_text('#!/bin/sh\ncat "$FIXTURE_DIAGNOSTIC"\n'
                               '[ "$FIXTURE_FAULT" != probe ] || exit 17\n')
            command.chmod(0o700)
        diagnostic = root / 'diagnostic'
        diagnostic.write_bytes(DIAGNOSTIC)
        if fault == 'probe-size':
            diagnostic.write_bytes(b'x' * 65537)
        yard_bin = root / 'bin/yard'
        yard_bin.write_text('#!/bin/sh\nprintf "effective: controlled\\n"\n')
        yard_bin.chmod(0o700)
        transport = root / 'bin/ssh'
        transport.write_text('''#!/usr/bin/env bash
set -euo pipefail
test "$1 $2 $3 $4 $5" = "-F $FIXTURE_ROOT/client-config -T e2e-vm-1 --"
directory="$FIXTURE_ROOT/worktree/src/.build/hermes-failure"
case "$FIXTURE_FAULT" in
  transport) exit 19 ;;
  stalled-transport)
    trap 'touch "$FIXTURE_ROOT/transport-stopped"; exit 0' TERM
    while :; do sleep 1; done ;;
  symlink) mv "$directory/journal" "$directory/original"; ln -s original "$directory/journal" ;;
  mode) chmod 0644 "$directory/journal" ;;
  size) head -c 65537 /dev/zero > "$directory/journal" ;;
esac
exec bash -c "$6"
''')
        transport.chmod(0o700)
        (root / 'guest.sh').write_text('''set -euo pipefail
ROOT="$FIXTURE_ROOT/worktree/src"
. "$ROOT/config/profiles/hermes/tests/e2e/failure-capture.sh"
YARD=hermes-controlled
YARD_BIN="$FIXTURE_ROOT/bin/yard"
STATE="$FIXTURE_ROOT/runtime"
TAILSCALE_IP=''
SUBYARD_CONFIG_HOME="$STATE/config"
mkdir -p "$SUBYARD_CONFIG_HOME/yards/$YARD"
touch "$SUBYARD_CONFIG_HOME/yards/$YARD/config.env"
setting() { printf '%s\\n' controlled; }
yard() { return "$FIXTURE_CLEANUP"; }
cleanup_fixture_pool() { find "$STATE" -depth -delete; return "$FIXTURE_CLEANUP"; }
trap hermes_cleanup EXIT
exit "$FIXTURE_ORIGINAL"
''')
        (root / 'dev/agent-e2e.sh').write_text('. '+shlex.quote(str(SOURCE.parents[4] / 'dev/agent-e2e.sh'))+'\n'+'''LEASE_KEEPER_PID=''
CLIENT_CONFIG="$FIXTURE_ROOT/client-config"
declare -A GUEST_DIRS=()
set_requested_slot() { test "$1" = 7; }
phase_start() { :; }
phase_end() { :; }
phase_marker() { :; }
acquire_lease() {
  test "$VM_COUNT_REQUESTED:$VM_COUNT:$LEASE_PURPOSE" = 1:1:hermes-profile
}
start_lease_keeper() { :; }
build_bundle() { printf 'controlled frozen bundle' > "$2"; }
run_guest() {
  test "$1" = 1
  test "$4 $5" = 'bash config/profiles/hermes/tests/e2e/hermes-profile.sh'
  GUEST_DIRS[1]="$FIXTURE_ROOT/worktree"
  mkdir -p "${GUEST_DIRS[1]}/src/config/profiles/hermes/tests/e2e"
  cp "$FIXTURE_ROOT/config/profiles/hermes/tests/e2e/failure-capture.sh" \
    "${GUEST_DIRS[1]}/src/config/profiles/hermes/tests/e2e/"
  bash "$FIXTURE_ROOT/guest.sh"
}
cleanup_guest() {
  test "$1" = 1
  test ! -e "$FIXTURE_ROOT/runtime"
  find "$FIXTURE_ROOT/worktree" -depth -delete
  return "$FIXTURE_CLEANUP"
}
release_lease() { touch "$FIXTURE_ROOT/released"; return "$FIXTURE_CLEANUP"; }
''')
        environment = dict(os.environ, PATH=str(root / 'bin') + ':' + os.environ['PATH'],
                           FIXTURE_ROOT=str(root), FIXTURE_DIAGNOSTIC=str(diagnostic),
                           FIXTURE_ORIGINAL=str(original), FIXTURE_CLEANUP=str(cleanup),
                           FIXTURE_FAULT=fault)
        command = ['bash', str(target / 'acceptance.sh')]
        missing = subprocess.run(command, env=environment, capture_output=True, timeout=10)
        assert missing.returncode == 2 and not (root / 'released').exists()
        logs = root / '.build/test-runs'
        active = logs / 'hermes.active'
        active.mkdir(parents=True)
        os.utime(active, (0, 0))
        for name in ('run.x', 'amnezia.x'):
            (logs / name).mkdir()
            os.utime(logs / name, (0, 0))
        for index in range(10):
            older = logs / f'hermes.old-{index}'
            older.mkdir()
            os.utime(older, (index + 1, index + 1))
        fd = os.open(active, os.O_RDONLY | os.O_DIRECTORY)
        try:
            fcntl.flock(fd, fcntl.LOCK_EX)
            started = time.monotonic()
            result = subprocess.run(command + ['--slot', '7'], env=environment, capture_output=True, timeout=27)
            assert active.is_dir() and len(list(logs.glob('hermes.*'))) == 11
            assert (logs / 'run.x').is_dir() and (logs / 'amnezia.x').is_dir()
        finally:
            os.close(fd)
        if fault == 'stalled-transport':
            assert 19 <= time.monotonic() - started < 25, 'local capture deadline was not enforced'
            assert (root / 'transport-stopped').exists(), 'stalled transport was not terminated'
        assert result.returncode == (original or (3 if cleanup else 0)), 'original failure was lost'
        assert DIAGNOSTIC.strip() not in result.stdout + result.stderr, 'private bytes reached terminal'
        assert (root / 'released').exists() and not (root / 'worktree').exists(), 'cleanup did not run'
        output, = (path.parent for path in logs.glob('hermes.*/result'))
        assert output.stat().st_mode & 0o777 == 0o700
        assert all(path.stat().st_mode & 0o777 == 0o600 for path in output.iterdir())
        receipt = (output / 'result').read_text()
        assert f'original_exit_code={original}\n' in receipt
        assert f'cleanup_exit_code={3 if cleanup else 0}\n' in receipt
        assert f'capture_exit_code={1 if fault else 0}\n' in receipt
        archive_path = output / 'failure.tar'
        if original and not fault:
            assert archive_path.stat().st_size <= 220000
            with tarfile.open(archive_path) as archive:
                assert archive.extractfile('journal').read() == DIAGNOSTIC
                assert archive.extractfile('unit').read() == DIAGNOSTIC
                assert archive.extractfile('client').read() == DIAGNOSTIC
                assert f'original_exit_code={original}\n'.encode() in archive.extractfile('result').read()
        elif not original:
            assert not archive_path.exists()


check_runtime_wait_and_route()
check_repeat_init_diagnostic()
for mask in (0o002, 0o077):
    previous = os.umask(mask)
    try:
        check()
        check(cleanup=7)
        for failure in ('transport', 'symlink', 'mode', 'size', 'probe', 'probe-size'):
            check(cleanup=7, fault=failure)
        check(original=0)
    finally:
        os.umask(previous)
check(cleanup=7, fault='stalled-transport')
print('ok: Hermes original diagnostics survive cleanup; failures, bounds and private modes preserved')
