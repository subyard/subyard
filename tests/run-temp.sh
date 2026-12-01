#!/usr/bin/env bash
# Real exec, directory locks, interruption and conservative recovery, without the full suite.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
[ "${SUBYARD_TEST_PROCESS_OWNER:-}" = "$PPID" ] \
  || exec python3 "$ROOT/dev/test-processes.py" bash "$0" "$@"
python3 -B - "$ROOT/dev/test-processes.py" <<'PY'
import os
from pathlib import Path
import runpy
import signal
import subprocess
import sys
import tempfile
import time
from unittest.mock import patch

helper = sys.argv[1]
signal.signal(signal.SIGHUP, signal.SIG_DFL)
ignore_chld = 'import os,signal,sys; signal.signal(signal.SIGCHLD,signal.SIG_IGN); os.execvp(sys.argv[1],sys.argv[1:])'
result = subprocess.run([sys.executable, '-c', ignore_chld, sys.executable, helper, 'bash', '-c', 'exit 23'],
                        capture_output=True, text=True, timeout=10)
assert result.returncode == 23, (result.returncode, result.stderr)
module = runpy.run_path(helper)
with patch.object(Path, 'read_text', side_effect=PermissionError('fixture unreadable proc')), \
        patch.object(module['subprocess'], 'Popen') as launch:
    try:
        module['main'](os.getppid())
    except PermissionError:
        pass
    else:
        raise AssertionError('unreadable descendant tracking was accepted')
    launch.assert_not_called()

with tempfile.TemporaryDirectory() as temporary:
    root = Path(temporary)
    worker = root / 'worker.py'
    worker.write_text('''import os, signal, subprocess, sys, time
from pathlib import Path
if sys.argv[2] == 'escalation': signal.signal(signal.SIGTERM, signal.SIG_IGN)
child_code = """import signal, subprocess, sys, time
from pathlib import Path
signal.signal(signal.SIGINT, signal.SIG_IGN)
def stop(*_):
    Path(sys.argv[2]).touch()
    sys.exit(0)
signal.signal(signal.SIGTERM, stop)
grandchild = subprocess.Popen([sys.executable, '-c', 'import time; time.sleep(600)']) if sys.argv[3] in ('leak', 'ignored-chld') else None
ready = Path(sys.argv[1])
ready.with_suffix('.tmp').write_text(str(grandchild.pid if grandchild else 0))
ready.with_suffix('.tmp').replace(ready)
time.sleep(600)
"""
ready = Path(sys.argv[1] + '.child-ready')
child = subprocess.Popen([sys.executable, '-c', child_code, str(ready), sys.argv[1] + '.child-term', sys.argv[2]], start_new_session=True)
deadline = time.monotonic() + 10
while not ready.exists():
    assert child.poll() is None and time.monotonic() < deadline
    time.sleep(.01)
Path(sys.argv[1]).write_text(f'{os.getpid()} {child.pid}')
if sys.argv[2] in ('leak', 'ignored-chld'): sys.exit(0)
while True: time.sleep(1)
''')
    def alive(pid):
        try:
            return Path(f'/proc/{pid}/stat').read_text().rsplit(')', 1)[1].split()[0] not in ('Z', 'X')
        except (FileNotFoundError, ProcessLookupError):
            return False

    for error in (FileNotFoundError, ProcessLookupError):
        with patch.object(Path, 'read_text', side_effect=error('process vanished')):
            assert not alive(123), f'{error.__name__}: vanished process is alive'

    for mode, sig, expected in (('term', signal.SIGTERM, -signal.SIGTERM), ('int', signal.SIGINT, -signal.SIGINT),
                                ('escalation', signal.SIGTERM, -signal.SIGTERM),
                                ('killed-test', signal.SIGKILL, -signal.SIGKILL),
                                ('killed-runner', signal.SIGKILL, -signal.SIGKILL),
                                ('killed-runner-group', signal.SIGKILL, -signal.SIGKILL), ('leak', None, 1),
                                ('ignored-chld', None, 1),
                                ('killed-caller', signal.SIGKILL, -signal.SIGKILL)):
        marker = root / mode
        command = [sys.executable, helper, sys.executable, str(worker), str(marker), mode]
        if mode == 'ignored-chld':
            command = [sys.executable, '-c', ignore_chld, *command]
        if mode == 'killed-caller':
            command = [sys.executable, '-c', 'import subprocess,sys,time; subprocess.Popen(sys.argv[1:]); time.sleep(600)', *command]
        with (root / (mode + '.log')).open('w') as log:
            process = subprocess.Popen(command, stdout=log, stderr=log, start_new_session=True)
            pids = []
            try:
                deadline = time.monotonic() + 10
                while not marker.exists() or len(marker.read_text().split()) != 2:
                    assert process.poll() is None and time.monotonic() < deadline, mode
                    time.sleep(.02)
                pids = list(map(int, marker.read_text().split()))
                if mode in ('leak', 'ignored-chld'):
                    pids.append(int(Path(str(marker) + '.child-ready').read_text()))
                if sig:
                    target = pids[0] if mode == 'killed-test' else process.pid
                    (os.killpg if mode == 'killed-runner-group' else os.kill)(target, sig)
                assert process.wait(timeout=15) == expected, mode
                deadline = time.monotonic() + 15
                while any(map(alive, pids)):
                    assert time.monotonic() < deadline, (mode, pids)
                    time.sleep(.02)
                if mode == 'int':
                    assert Path(str(marker) + '.child-term').exists(), 'adopted child missed TERM on Ctrl-C'
                if mode in ('leak', 'ignored-chld'):
                    diagnostic = (root / (mode + '.log')).read_text()
                    assert 'ChildProcessError' not in diagnostic, diagnostic
                    assert all(f'PID {pid}:' in diagnostic for pid in pids[1:]), diagnostic
                    assert sys.executable in diagnostic, diagnostic
            finally:
                for pid in [process.pid, *pids]:
                    try:
                        os.kill(pid, signal.SIGKILL)
                    except ProcessLookupError:
                        pass
                process.wait(timeout=5)

    # nohup deliberately detaches the run from the lifetime of its launching shell.
    script = root / 'long.sh'
    script.write_text('printf "%s" "$$" > "$1"\nwhile [ ! -e "$2" ]; do sleep .02; done\ntouch "$3"\n')
    marker, release, finished = (root / name for name in ('nohup-ready', 'nohup-release', 'nohup-finished'))
    launcher_pid = root / 'nohup-pid'
    result = subprocess.run(['bash', '-c',
                             'log=$1; pidfile=$2; shift 2; nohup "$@" > "$log" 2>&1 & '
                             'printf "%s" "$!" > "$pidfile"; sleep 0.3; exit 0', '_',
                             str(root / 'nohup.log'), str(launcher_pid), sys.executable, helper,
                             'bash', str(script), str(marker), str(release), str(finished)], timeout=10)
    assert result.returncode == 0
    pid = int(launcher_pid.read_text())
    try:
        deadline = time.monotonic() + 10
        while not marker.exists():
            assert alive(pid) and time.monotonic() < deadline, 'nohup run died with its launching shell'
            time.sleep(.02)
        assert alive(pid) and not finished.exists(), 'nohup run did not survive its launching shell'
        release.touch()
        while not finished.exists() or alive(pid):
            assert time.monotonic() < deadline, 'nohup run did not finish'
            time.sleep(.02)
    finally:
        release.touch()
        if alive(pid):
            os.kill(pid, signal.SIGTERM)
print('ok: descendant tracking, signals, detached leaks and nohup ownership')
PY
python3 -B - "$ROOT" <<'PY'
import fcntl
import importlib.util
import json
import os
from pathlib import Path
import re
import shutil
import signal
import subprocess
import sys
import tempfile
import time
import uuid
from unittest.mock import patch

source = Path(sys.argv[1]) / 'dev'
# Fixture scratch templates honor the runner's TMPDIR; guest-command contract
# strings are not local scratch allocations.
for path in [*source.parent.glob('config/profiles/*/tests/**/*.sh'), *source.parent.glob('tests/**/*.sh')]:
    assert not re.search(r'\$\(mktemp (?:-d )?/tmp/', path.read_text()), path
prefix = f'subyard-test-run-{os.getuid()}-fixture-{uuid.uuid4().hex}-'
environment = {k: v for k, v in os.environ.items() if not k.startswith('SUBYARD_RUN_TEMP')}

with tempfile.TemporaryDirectory(prefix='subyard-run-temp-test-', dir='/tmp') as temporary:
    fixture = Path(temporary)
    helper = fixture / 'test-run-temp.py'
    helper.write_text((source / helper.name).read_text().replace(
        'PREFIX = "syr."', f'PREFIX = {prefix!r}'))
    spec = importlib.util.spec_from_file_location('run_temp', helper)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    wrapper = fixture / 'with-test-temp.sh'
    shutil.copyfile(source / wrapper.name, wrapper)
    command = ['bash', str(wrapper)]
    processes = []
    detached = []
    protected = []

    def roots():
        return set(Path('/tmp').glob(prefix + '*'))

    def run(*args, code=0):
        result = subprocess.run(command + list(args), env=environment, capture_output=True, text=True)
        assert result.returncode == code, (result.returncode, result.stdout, result.stderr)
        return result.stdout.strip()

    def wait_for(path):
        deadline = time.monotonic() + 10
        while not path.exists():
            assert time.monotonic() < deadline, f'timed out waiting for {path}'
            time.sleep(.02)

    def blocked(name, body=''):
        marker = fixture / name
        fifo = fixture / (name + '.fifo')
        os.mkfifo(fifo)
        script = body + '\nprintf "%s" "$TMPDIR" > "$1"\nread -r _ < "$2"'
        process = subprocess.Popen(['python3', str(helper), 'enter', 'bash', '-c', script, '_', str(marker), str(fifo)],
                                   env=environment, start_new_session=True)
        processes.append(process)
        wait_for(marker)
        return process, Path(marker.read_text())

    try:
        # Success/failure delete all scratch. Nested entry reuses the root without sweeping.
        for code in (0, 23):
            scratch = Path(run('bash', '-c', 'test "$TMPDIR" = "$GOTMPDIR"; mktemp -d; exit "$1"', '_', str(code), code=code))
            assert scratch.parent.name.startswith(prefix) and scratch.parent.parent == Path('/tmp')
            assert not scratch.exists(), scratch
            assert not roots(), roots()
        run('bash', '-c', 'before=$TMPDIR; bash "$1" bash -c \'test "$TMPDIR" = "$1"\' _ "$before"', '_', str(wrapper))
        assert not roots(), roots()

        # A matching PID marker alone is not inherited ownership.
        result = subprocess.run(['bash', '-c', 'export SUBYARD_RUN_TEMP_ENTERED=$$; exec bash "$@"',
                                 '_', str(wrapper), 'bash', '-c', 'printf "%s" "$TMPDIR"'],
                                env={**environment, 'TMPDIR': '/tmp'}, capture_output=True, text=True, check=True)
        assert Path(result.stdout).name.startswith(prefix), result
        assert not roots(), roots()

        for mode in (0o500, 0):
            process, root = blocked('permissions-' + str(mode))
            child = root / 'restricted'
            child.mkdir()
            (child / 'file').touch()
            child.chmod(mode)
            os.kill(process.pid, signal.SIGKILL)
            process.wait(timeout=10)
            run('true')
            assert not root.exists(), root

        # Once authorized, a failed sweep reports the retained root in one line.
        process, root = blocked('sweep-failure')
        os.kill(process.pid, signal.SIGKILL)
        process.wait(timeout=10)
        import io
        diagnostic = io.StringIO()
        parent = os.open('/tmp', os.O_RDONLY | os.O_DIRECTORY)
        try:
            with patch.object(module, 'remove', side_effect=PermissionError('fixture refusal')), patch('sys.stderr', diagnostic):
                module.sweep(parent)
        finally:
            os.close(parent)
        assert len(diagnostic.getvalue().splitlines()) == 1 and str(root) in diagnostic.getvalue()
        run('true')

        # The timer sweep removes only abandoned roots created more than the given days ago.
        # Every entry sweeps unlocked roots, so all three exist before any is abandoned.
        aged = [blocked(name) for name in ('aged-old', 'aged-new', 'aged-live')]
        for process, _ in aged[:2]:
            os.kill(process.pid, signal.SIGKILL)
            process.wait(timeout=10)
        for _, root in (aged[0], aged[2]):
            old = time.time() - 8 * 86400
            os.utime(root / module.RECEIPT, (old, old), follow_symlinks=False)
        unrelated = Path(tempfile.mkdtemp(prefix='subyard-run-temp-unrelated-', dir='/tmp'))
        os.utime(unrelated, (time.time() - 30 * 86400,) * 2)
        try:
            for days in ('0', 'x'):
                assert subprocess.run(['python3', str(helper), 'sweep', days], env=environment,
                                      capture_output=True).returncode != 0, days
            subprocess.run(['python3', str(helper), 'sweep', '7'], env=environment, check=True)
            assert [root.exists() for _, root in aged] == [False, True, True], aged
            assert unrelated.is_dir()
        finally:
            os.kill(aged[2][0].pid, signal.SIGKILL)
            aged[2][0].wait(timeout=10)
            unrelated.rmdir()
        run('true')
        assert not roots(), roots()

        # Failed cleanup preserves the command status, including a successful command.
        original = helper.read_text()
        helper.write_text(original.replace('if sys.argv[1] == "clean":',
                                          'if sys.argv[1] == "clean":\n        raise OSError("fixture cleanup failure")'))
        try:
            run('bash', '-c', 'exit 23', code=23)
            run('true', code=1)
        finally:
            helper.write_text(original)
        run('true')

        # PID-only TERM forwards promptly and waits for the command to finish cleanup.
        marker, verdict = fixture / 'term-ready', fixture / 'term-verdict'
        worker = fixture / 'term-worker.py'
        worker.write_text('''import os
from pathlib import Path
import signal
import sys
import time
marker, verdict = map(Path, sys.argv[1:])
root = Path(os.environ['TMPDIR'])
def stop(signum, _frame):
    time.sleep(.5)
    (root / 'term-cleanup').touch()
    verdict.write_text('ok')
    sys.exit(128 + signum)
signal.signal(signal.SIGTERM, stop)
marker.write_text(str(root))
while True:
    time.sleep(30)
''')
        with (fixture / 'term.out').open('wb') as output:
            process = subprocess.Popen(command + ['python3', str(worker), str(marker), str(verdict)],
                                       env=environment, stdout=output, stderr=output, start_new_session=True)
            processes.append(process)
            wait_for(marker)
            root = Path(marker.read_text())
            started = time.monotonic()
            os.kill(process.pid, signal.SIGTERM)
            assert process.wait(timeout=5) == 143
            assert time.monotonic() - started < 5
            assert verdict.read_text() == 'ok' and not root.exists()

        # A detached fd holder outlives cleanup's grace without losing its scratch.
        original = helper.read_text()
        helper.write_text(original.replace('GRACE = 5', 'GRACE = .15'))
        marker, release = fixture / 'detached-ready', fixture / 'detached-release'
        descendant = fixture / 'detached.py'
        descendant.write_text('''import os
from pathlib import Path
import sys
import time
marker, release = map(Path, sys.argv[1:])
root = Path(os.environ['TMPDIR'])
marker.write_text(f'{os.getpid()} {root}')
while not release.exists():
    assert root.is_dir(), 'detached descendant lost scratch'
    time.sleep(.02)
''')
        try:
            launch = '''import subprocess, sys, time
from pathlib import Path
subprocess.Popen([sys.executable, *sys.argv[1:]], close_fds=False, start_new_session=True,
                 stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
while not Path(sys.argv[2]).exists():
    time.sleep(.01)
sys.exit(23)
'''
            result = subprocess.run(command + ['python3', '-c', launch, str(descendant), str(marker), str(release)],
                                    env=environment, capture_output=True, text=True, timeout=5)
            assert result.returncode == 23, result
            pid, root = marker.read_text().split()
            detached.append(int(pid))
            root = Path(root)
            assert root.exists(), 'cleanup removed a locked root'
            assert len(result.stderr.splitlines()) == 1 and 'still in use' in result.stderr, result.stderr
            print(result.stderr.strip())
            run('true')
            assert root.exists(), 'next run removed a live detached descendant root'
            release.touch()
            deadline = time.monotonic() + 5
            while root.exists():
                assert time.monotonic() < deadline, 'detached lock did not close'
                time.sleep(.02)
                run('true')
        finally:
            release.touch()
            if marker.exists():
                try:
                    os.kill(int(marker.read_text().split()[0]), signal.SIGKILL)
                except ProcessLookupError:
                    pass
            helper.write_text(original)

        for whole_group in (False, True):
            process, root = blocked('kill-' + str(whole_group), 'sleep 60 &' if whole_group else '')
            (os.killpg if whole_group else os.kill)(process.pid, signal.SIGKILL)
            process.wait(timeout=10)
            assert root.exists()
            run('true')
            assert not roots(), roots()

        # Receipt-less, forged, and symlink candidates are never deletion authority.
        for name in ('unknown', 'no-receipt', 'fake', 'oversized', 'typed'):
            path = Path('/tmp') / (prefix + name)
            path.mkdir(mode=0o700)
            protected.append(path)
            (path / 'sentinel').touch()
        fake = protected[2] / '.test-run.json'
        fake.write_text(json.dumps({'version': 1, 'root': [0, 0], 'uid': os.getuid()}))
        fake.chmod(0o600)
        for path in protected[3:]:
            info = path.stat()
            state = {'version': True if path.name.endswith('typed') else 1,
                     'root': [info.st_dev, info.st_ino], 'uid': os.getuid()}
            receipt = path / '.test-run.json'
            receipt.write_text(json.dumps(state) + (' ' * 1024 if path.name.endswith('oversized') else ''))
            receipt.chmod(0o600)
        link = Path('/tmp') / (prefix + 'symlink')
        link.symlink_to(protected[0], target_is_directory=True)
        protected.append(link)
        run('true')
        assert roots() == set(protected), roots()
        assert all((path / 'sentinel').exists() for path in protected)

        process, live = blocked('live')
        run('true')
        assert live.exists(), 'concurrent runner lost its root'
        os.kill(process.pid, signal.SIGKILL)
        process.wait(timeout=10)
        run('true')
        assert roots() == set(protected), roots()

        # The namespace descendant inherits the directory fd without special propagation.
        if shutil.which('bwrap'):
            ready, release = fixture / 'namespace-ready', fixture / 'release'
            body = ('bwrap --ro-bind / / --bind ' + str(fixture) + ' ' + str(fixture) + ' --unshare-pid --proc /proc -- bash -ec '
                    + "'test -d /proc/self/fd/$SUBYARD_RUN_TEMP_FD; touch " + str(ready)
                    + '; while [ ! -f ' + str(release) + ' ]; do sleep .02; done' + "' &\n"
                    + 'while [ ! -f ' + str(ready) + ' ]; do sleep .02; done')
            process, root = blocked('namespace', body)
            os.kill(process.pid, signal.SIGKILL)
            process.wait(timeout=10)
            run('true')
            assert root.exists(), 'namespace descendant lost inherited ownership'
            release.touch()
            deadline = time.monotonic() + 10
            while root.exists():
                assert time.monotonic() < deadline, 'namespace lock did not close'
                time.sleep(.02)
                run('true')
        else:
            print('SKIP: bwrap namespace descendant (bwrap unavailable)')

        logs = fixture / '.build/test-runs'
        logs.mkdir(parents=True)
        for index in range(12):
            path = logs / f'run.{index:02}'
            path.mkdir()
            os.utime(path, (index, index))
        active = os.open(logs / 'run.00', os.O_RDONLY | os.O_DIRECTORY)
        fcntl.flock(active, fcntl.LOCK_EX)
        subprocess.run(['python3', str(helper), 'retain', str(logs)], check=True)
        assert (logs / 'run.00').exists(), 'retention deleted active logs'
        assert not (logs / 'run.01').exists(), 'retention stopped at an active run'
        os.close(active)
        subprocess.run(['python3', str(helper), 'retain', str(logs)], check=True)
        assert sorted(p.name for p in logs.iterdir()) == [f'run.{i:02}' for i in range(2, 12)]

        for error in (FileNotFoundError, PermissionError):
            stale = logs / 'run.old'
            stale.mkdir(exist_ok=True)
            os.utime(stale, (0, 0))
            original_open = os.open

            def fail_open(path, *args, **kwargs):
                if path == 'run.old':
                    raise error('fixture retention race or refusal')
                return original_open(path, *args, **kwargs)

            with patch.object(module.os, 'open', side_effect=fail_open):
                module.retain(logs)
            assert stale.exists()
        # Concurrent deletion during enumeration is harmless too.
        original_stat = os.stat

        def vanished(path, *args, **kwargs):
            if path == 'run.old':
                raise FileNotFoundError('fixture concurrent delete')
            return original_stat(path, *args, **kwargs)

        with patch.object(module.os, 'stat', side_effect=vanished):
            module.retain(logs)
        subprocess.run(['python3', str(helper), 'retain', str(logs)], check=True)

        # Exercise the direct engine-release exit trap with a tiny fixture in place of its build.
        (fixture / 'tests').mkdir()
        (fixture / 'dev').mkdir()
        shutil.copyfile(helper, fixture / 'dev/test-run-temp.py')
        engine_release = fixture / 'tests/engine-release.sh'
        engine_source = (source.parent / 'tests/engine-release.sh').read_text()
        engine_release.write_text(engine_source.split("# Copy today's public inputs")[0]
                                  + 'touch "$TMP/fixture.log"\nexit "$1"\n')
        active = os.open(logs / 'run.02', os.O_RDONLY | os.O_DIRECTORY)
        try:
            fcntl.flock(active, fcntl.LOCK_EX)
            for code, count in ((0, 10), (23, 11)):
                run('env', '-u', 'SUBYARD_TEST_LOG_DIR', 'SUBYARD_KEEP_FAILED=0',
                    'bash', str(engine_release), str(code), code=code)
                assert (logs / 'run.02').exists()
                assert len(list(logs.glob('run.*'))) == count
            assert len(list(logs.glob('run.*/fixture.log'))) == 1
        finally:
            os.close(active)
        run('env', '-u', 'SUBYARD_TEST_LOG_DIR', 'SUBYARD_KEEP_FAILED=0', 'bash', str(engine_release), '0')
        assert not (logs / 'run.02').exists()
        assert len(list(logs.glob('run.*'))) == 10

        # Exercise the real test runner prologue with a controllable workload.
        agent_test = fixture / 'tests/agent-e2e.sh'
        agent_source = (source.parent / 'tests/agent-e2e.sh').read_text()
        agent_test.write_text(agent_source.split('# A caller\'s prepared candidate')[0] + '''
printf '%s %s\n' "$$" "$TMP" > "$ROOT/agent-ready.tmp"
mv "$ROOT/agent-ready.tmp" "$ROOT/agent-ready"
if [ "$1" = wait ]; then read -r _ < "$ROOT/agent-fifo"; fi
exit "$1"
''')
        (fixture / 'dev/agent-e2e.sh').write_text(
            f'. "{source / "agent-e2e.sh"}"\nREPO_ROOT="$ROOT"\n')
        shutil.copyfile(source / 'test-processes.py', fixture / 'dev/test-processes.py')
        agent = ['bash', str(agent_test)]
        ready = fixture / 'agent-ready'
        env = dict(environment, SUBYARD_TEST_PROCESS_OWNER='')
        for code in (0, 23):
            completed = subprocess.run(agent + [str(code)], env=env, timeout=10)
            assert completed.returncode == code
            scratch = Path(ready.read_text().split()[1])
            assert scratch.parent.name.startswith(prefix) and not scratch.parent.exists()
        run('bash', '-c', 'bash "$1" 0; read -r _ scratch < "$2"; '
            'test "${scratch%/*}" = "$TMPDIR"; test ! -e "$scratch"; test -d "$TMPDIR"',
            '_', str(agent_test), str(ready))
        ready.unlink()
        os.mkfifo(fixture / 'agent-fifo')
        process = subprocess.Popen(agent + ['wait'], env=env, start_new_session=True)
        processes.append(process)
        wait_for(ready)
        pid, path = ready.read_text().split()
        os.kill(int(pid), signal.SIGKILL)
        assert process.wait(timeout=10) == -signal.SIGKILL
        assert Path(path).exists(), path
        assert subprocess.run(agent + ['0'], env=env, timeout=10).returncode == 0
        assert not Path(path).parent.exists(), path
        assert roots() == set(protected), roots()
    finally:
        (fixture / 'release').touch()
        for pid in detached:
            try:
                os.kill(pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
        for process in processes:
            try:
                os.killpg(process.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            process.wait(timeout=10)
        # Only this fixture's explicitly created paths; never sweep generic /tmp entries.
        for path in protected:
            if path.is_symlink():
                path.unlink()
            else:
                shutil.rmtree(path)
        run('true')
print('ok: test run cleanup, crash recovery, inherited ownership and log retention')
PY

# Lane controllers that source dev/agent-e2e.sh keep their scratch in an owned run root.
python3 -B - "$ROOT" <<'PY'
import os
from pathlib import Path
import re
import shutil
import signal
import subprocess
import sys
import tempfile
import time
import uuid

root = Path(sys.argv[1])
SOURCES = re.compile(r'^\s*\. "\$ROOT/([^"]+\.sh)"', re.M)
LOCAL_TEMP = re.compile(r'LOCAL_TEMP="\$\(mktemp [^\n]*')
IN_RUN_ROOT = re.compile(r'LOCAL_TEMP="\$\(mktemp -d "\$\{TMPDIR:-/tmp\}/')
FIXED_TMP = re.compile(r'mktemp (?:-d )?"?/tmp/')
EXIT_TRAP = re.compile(r"""^\s*trap (?:'([^']*)'|([A-Za-z_][A-Za-z0-9_]*)) EXIT\b""", re.M)
RELEASES = ('release_run_temp', 'cleanup_on_exit')


def function_body(text, name):
    match = re.search(rf'^(\s*){name}\(\) {{\n', text, re.M)
    if not match:
        return ''
    end = re.compile(rf'^{match.group(1)}}}$', re.M).search(text, match.end())
    return text[match.end():end.start() if end else len(text)]


# Every core and profile controller that sources the runner and allocates local lease scratch
# enters a run root first, keeps all its local scratch there and releases the root from its exit trap.
controllers = 0
for path in sorted([*root.glob('dev/e2e/*.sh'), *root.glob('config/profiles/*/tests/e2e/*.sh')]):
    text = path.read_text()
    allocations = list(LOCAL_TEMP.finditer(text))
    if 'dev/agent-e2e.sh' not in SOURCES.findall(text) or not allocations:
        continue
    controllers += 1
    for allocation in allocations:
        assert IN_RUN_ROOT.match(allocation.group()), f'{path}: lease scratch outside the run root: {allocation.group()}'
    entry = text.find('enter_lane_run_temp "')
    assert -1 < entry < allocations[0].start(), f'{path} allocates scratch before entering a run root'
    # A controller that also runs as its guest side dispatches on SUBYARD_E2E_VM first.
    local = text.split('case "${SUBYARD_E2E_VM:-}" in', 1)[0]
    for line in local.splitlines():
        assert not FIXED_TMP.search(line) or 'guest ' in line, f'{path}: local scratch outside the run root: {line}'
    owned = text + ''.join((root / name).read_text() for name in SOURCES.findall(text) if name != 'dev/agent-e2e.sh')
    handlers = [inline or function_body(owned, name) for inline, name in EXIT_TRAP.findall(local)]
    assert any(release in handler for handler in handlers for release in RELEASES), \
        f'{path}: no exit trap releases its run root'
assert controllers >= 10, controllers

prefix = f'subyard-test-run-{os.getuid()}-controller-{uuid.uuid4().hex}-'
environment = {k: v for k, v in os.environ.items() if not k.startswith('SUBYARD_RUN_TEMP')}
environment['TMPDIR'] = '/tmp'
with tempfile.TemporaryDirectory(prefix='subyard-controller-run-root-', dir='/tmp') as temporary:
    fixture = Path(temporary)
    (fixture / 'dev').mkdir()
    (fixture / 'dev/test-run-temp.py').write_text((root / 'dev/test-run-temp.py').read_text().replace(
        'PREFIX = "syr."', f'PREFIX = {prefix!r}'))
    controller = fixture / 'controller.sh'
    # The shape of the lane controllers: their cleanup first restores default signal handling, then
    # takes a while for guest cleanup and lease release while the controller still waits on a child.
    controller.write_text('''#!/usr/bin/env bash
set -euo pipefail
. "$REAL_ROOT/dev/agent-e2e.sh"
REPO_ROOT="$FIXTURE_ROOT"
enter_lane_run_temp "$@"
# A controller that fails before it installs its own exit trap (a local preflight) still releases.
if [ "${1:-}" = --exit ]; then exit 7; fi
LOCAL_TEMP="$(mktemp -d "${TMPDIR:-/tmp}/subyard-agent-e2e.XXXXXX")"
child=''
cleanup() {
  local rc=$?
  trap - EXIT INT TERM
  set +e
  [ -z "$child" ] || { kill "$child" 2>/dev/null; wait "$child" 2>/dev/null; }
  sleep 1
  find "$LOCAL_TEMP" -depth -delete
  release_run_temp
  printf 'cleanup %s\\n' "$rc" >> "$FIXTURE_ROOT/log"
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
sleep 600 &
child=$!
printf '%s\\n' "$LOCAL_TEMP" > "$FIXTURE_ROOT/ready"
wait "$child"
''')
    environment.update(REAL_ROOT=str(root), FIXTURE_ROOT=str(fixture))

    def roots():
        return set(Path('/tmp').glob(prefix + '*'))

    def start():
        (fixture / 'ready').unlink(missing_ok=True)
        process = subprocess.Popen(['bash', str(controller)], env=environment, start_new_session=True,
                                   stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True)
        deadline = time.monotonic() + 60
        while not (fixture / 'ready').is_file() or not (fixture / 'ready').read_text().endswith('\n'):
            assert process.poll() is None and time.monotonic() < deadline, process.stderr.read()
            time.sleep(.05)
        scratch = Path((fixture / 'ready').read_text().strip())
        assert scratch.parent.name.startswith(prefix) and scratch.parent.parent == Path('/tmp'), scratch
        return process, scratch

    def group_gone(process):
        deadline = time.monotonic() + 30
        while subprocess.run(['pgrep', '-g', str(process.pid)], capture_output=True).returncode == 0:
            assert time.monotonic() < deadline, 'controller group did not exit'
            time.sleep(.05)

    try:
        # A group-wide interrupt (release collector, timeout, Ctrl-C) reaches the controller once,
        # so its cleanup runs to the end and removes the run root.
        for number, code in ((signal.SIGTERM, 143), (signal.SIGINT, 130)):
            (fixture / 'log').unlink(missing_ok=True)
            process, scratch = start()
            os.killpg(process.pid, number)
            assert process.wait(timeout=60) == code, (number, process.returncode, process.stderr.read())
            group_gone(process)
            log = (fixture / 'log').read_text() if (fixture / 'log').exists() else ''
            assert log == f'cleanup {code}\n', f'{number!r} cut the controller cleanup short: {log!r}'
            assert not scratch.parent.exists() and not roots(), (number, roots())
        # A killed controller leaves only its unlocked root; the next controller run removes it.
        process, scratch = start()
        os.killpg(process.pid, signal.SIGKILL)
        process.wait(timeout=10)
        group_gone(process)
        assert scratch.is_dir() and (scratch.parent / '.test-run.json').is_file(), scratch
        early = subprocess.run(['bash', str(controller), '--exit'], env=environment, timeout=60)
        assert early.returncode == 7 and not roots(), (early.returncode, roots())
    finally:
        for path in roots():
            shutil.rmtree(path)
print('ok: sourced lane controllers keep scratch in owned run roots and finish cleanup on interrupt')
PY
