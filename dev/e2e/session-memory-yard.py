#!/usr/bin/env python3
"""In `yard shell` of the session-memory lane: a session that uses too much memory ends alone.

A copy of Python stands for the client and calls the installed hook. Every process that fills memory ends by itself
after LIFE seconds. Nothing starts outside the disposable yard that the lane script has marked for exactly this check."""
import contextlib
import json
import os
from pathlib import Path
import pty
import re
import select
import shutil
import signal
import stat
import subprocess
import sys
import tempfile
import time

HELPER = '/usr/bin/python3 -IS /usr/local/share/subyard/skills/subyard-cleanup/agent-processes.py'
FS = '/sys/fs/cgroup'
LIFE = 120
# Written by root of the lane, for one yard and for the checks whose limits it has just set.
PERMIT = Path('/run/subyard-session-memory-lane.json')
USER = os.getuid()
MANAGER = {'XDG_RUNTIME_DIR': f'/run/user/{USER}', 'DBUS_SESSION_BUS_ADDRESS': f'unix:path=/run/user/{USER}/bus'}
SERVICE = 'session-memory-service'
CLIENT = '''import os, subprocess
for line in os.fdopen(os.open('ask', os.O_RDWR)):
    with open('answer', 'w') as answer:
        subprocess.run(['bash', '-c', line], stdout=answer)
'''
# Each process keeps 16 MiB, so that memory runs out before the scope's task limit, and starts three more, one every 0.3 s, until the common end.
AVALANCHE = '''import subprocess, sys, time
end, kept = float(sys.argv[1]), bytearray(b'x') * (16 << 20)
for _ in range(3):
    if time.time() < end:
        subprocess.Popen([sys.executable, *sys.argv], start_new_session=True)
        time.sleep(.3)
time.sleep(max(0, end - time.time()))
'''
# Tells in a file how far it came.
HOG = '''import os, sys, time
end, kept = float(sys.argv[1]), []
def tell(text):
    with open(f'hog-{os.getpid()}', 'w') as stream:
        stream.write(text)
tell('started')
for _ in range(int(sys.argv[2])):
    kept.append(bytearray(b'x') * (1 << 20))
    time.sleep(.004)
tell('reached')
time.sleep(max(0, end - time.time()))
tell('ended')
'''


def read(path):
    with contextlib.suppress(OSError):
        return Path(path).read_text().strip()
    return ''


def output(*command):
    return subprocess.run(command, stdout=subprocess.PIPE, text=True, env={**os.environ, **MANAGER}).stdout.strip()


def count(script):
    return int(output('pgrep', '-fc', f'python3 .*/{script}') or 0)


def meminfo(name):
    """MiB that this machine shows."""
    return int(re.search(rf'{name}: +(\d+)', read('/proc/meminfo'))[1]) >> 10


def admit(check):
    """Refuses, before any memory is used, unless this is the lane's own yard with its limits."""
    permit = json.loads(read(PERMIT) or '{}')
    owner = os.lstat(PERMIT) if permit else None
    name = json.loads(read('/etc/subyard/guest-runtime.json') or '{}').get('target', {}).get('yard', {}).get('name', '')
    tasks = read(f'{FS}/pids.max')
    refusals = [text for text, refused in (
        ('no permit of the session-memory lane', not permit or owner.st_uid != 0 or not stat.S_ISREG(owner.st_mode)),
        ('the permit is for another machine', permit.get('machine') != read('/etc/machine-id')),
        ('the permit is for another check', check not in permit.get('checks', ())),
        ('not the disposable yard of the lane', not re.fullmatch('stop-[a-z0-9]{6}', name) or name != permit.get('yard')),
        ('the yard shows more memory than the lane set', not 0 < meminfo('MemTotal') <= permit.get('memory', 0)),
        ('the yard has no limit of processes', not tasks.isdecimal() or int(tasks) > 4000)) if refused]
    if refusals:
        sys.exit(f'session-memory-yard.py {check}: refused: {"; ".join(refusals)}')


def until(condition, seconds, text):
    deadline = time.monotonic() + seconds
    while not (value := condition()):
        assert time.monotonic() < deadline, text
        time.sleep(.2)
    return value


class Session:
    def __init__(self, root, name, launch):
        self.home = root / name
        self.home.mkdir()
        shutil.copy(os.path.realpath('/usr/bin/python3'), self.home / 'claude')
        for file, text in {'client': CLIENT, 'avalanche.py': AVALANCHE, 'hog.py': HOG}.items():
            (self.home / file).write_text(text)
        for fifo in ('ask', 'answer'):
            os.mkfifo(self.home / fifo)
        launch(self.home)
        told = self.run(f"echo '{json.dumps({'source': 'startup'})}' | {HELPER} hook")
        assert told == '', told
        self.pid = int(self.run('echo $PPID'))
        self.fd = os.pidfd_open(self.pid)
        self.group = FS + read(f'/proc/{self.pid}/cgroup').partition('::')[2]
        self.limit = [int(read(f'{self.group}/{file}')) for file in ('memory.max', 'memory.swap.max')]
        print(f'session {name}: memory {self.limit[0] >> 20} MiB, swap {self.limit[1] >> 20} MiB, group {self.group}', flush=True)

    def run(self, command):
        (self.home / 'ask').write_text(command + '\n')
        return (self.home / 'answer').read_text().strip()

    def start(self, script, *arguments, life=LIFE):
        self.run(f'cd {self.home}; setsid python3 {self.home / script} {time.time() + life} {" ".join(map(str, arguments))} > /dev/null 2>&1 &')

    def hogs(self):
        """What each hog of this session told last."""
        return [path.read_text() for path in self.home.glob('hog-*')]

    def alive(self):
        return not select.select([self.fd], [], [], 0)[0]

    def end(self):
        with contextlib.suppress(ProcessLookupError):
            signal.pidfd_send_signal(self.fd, signal.SIGKILL)


def in_terminal(home):
    """A terminal that lacks the variables of the user's service manager."""
    _, terminal = pty.openpty()
    subprocess.Popen([home / 'claude', 'client'], cwd=home, stdin=terminal, stdout=terminal, stderr=terminal, start_new_session=True,
                     env={name: value for name, value in os.environ.items() if name not in MANAGER})


def herdr(method, **params):
    """One call to the installed Core over a new connection, as after a reconnect."""
    core = subprocess.Popen([Path.home() / '.local/bin/herdr-core', 'connect'], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
    try:
        for number, (name, values) in enumerate((('hello', {'generation': 1}), (method, params)), 1):
            core.stdin.write(json.dumps({'jsonrpc': '2.0', 'id': number, 'method': name, 'params': values}) + '\n')
            core.stdin.flush()
            while (reply := json.loads(core.stdout.readline())).get('id') != number:
                pass
            assert 'error' not in reply, (name, reply)
        return reply['result']
    finally:
        core.kill()
        core.communicate()


def services():
    """What must survive, by process: the same process has to be there afterwards."""
    return {'user manager': output('systemctl', 'show', f'user@{USER}', '-p', 'MainPID', '--value'),
            'user bus': output('pgrep', '-o', '-u', str(USER), '-x', 'dbus-daemon'),
            'user service': output('systemctl', '--user', 'show', SERVICE, '-p', 'MainPID', '--value'),
            'docker': output('systemctl', 'show', 'docker', '-p', 'MainPID', '--value'),
            'herdr': output('pgrep', '-o', '-u', str(USER), 'herdr-core')}


@contextlib.contextmanager
def surviving(sessions):
    """Runs the body, which may end sessions, and requires that every service is still the same process."""
    output('systemd-run', '--user', '--quiet', f'--unit={SERVICE}', 'sleep', '600')
    before = services()
    assert all(value not in ('', '0') for value in before.values()), before
    try:
        yield
        after = services()
        print(f'services lost: {[name for name in before if before[name] != after[name]] or "none"}', flush=True)
        assert before == after, (before, after)
    finally:
        for session in sessions:
            session.end()
        output('systemctl', '--user', 'stop', SERVICE)


def check_avalanche(root):
    sessions, shown = [], {}
    keeper = herdr('terminal.run', name='session-memory-other', argv=['/bin/sleep', '600'], cwd='/tmp')['address']

    def in_herdr(home):
        shown.update(herdr('terminal.run', name=f'session-memory-{home.name}', argv=[str(home / 'claude'), 'client'], cwd=str(home)))
    with surviving(sessions):
        sessions.append(first := Session(root, 'first', in_herdr))
        sessions.append(second := Session(root, 'second', in_terminal))
        wanted = dict(line.split('=') for line in output(*HELPER.split(), 'limits').splitlines())
        for session in sessions:
            assert [value >> 12 for value in session.limit] == [int(wanted[key]) >> 12 for key in ('MemoryMax', 'MemorySwapMax')]
        job = int(second.run('sleep 600 > /dev/null & echo $!'))
        started, most = time.monotonic(), 0
        first.start('avalanche.py')
        while first.alive() and time.monotonic() - started < LIFE - 20:
            most = max(most, count('avalanche.py'))
            time.sleep(.2)
        print(f'avalanche: at least {most} processes; first session alive after {time.monotonic() - started:.0f} s: {first.alive()}')
        time.sleep(3)
        print(f'avalanche: {count("avalanche.py")} processes left; second session alive: {second.alive()}', flush=True)
        assert not first.alive() and second.alive() and not count('avalanche.py') and Path(f'/proc/{job}').exists()
        until(lambda: not Path(first.group).exists(), 15, 'the group of the ended session stayed')
    # What a person sees: the ended terminal has the reason on it, and the other terminal goes on.
    state = until(lambda: (now := herdr('terminal.get', terminal=shown['address'])['state']) != 'live' and now, 15, 'Herdr shows the ended session as live')
    text = herdr('terminal.read', terminal=shown['address'])['text'].strip()
    print(f'Herdr: {state}: {text}', flush=True)
    assert 'ended by its memory limit' in ' '.join(text.split())
    assert herdr('terminal.get', terminal=keeper)['state'] == 'live'
    # Closing the terminal still ends the session, which is no longer in Herdr's own group, and what it left.
    closed = Session(root, 'closed', in_herdr)
    job = int(closed.run('setsid sleep 600 > /dev/null & echo $!'))
    herdr('terminal.kill', terminal=shown['address'])
    until(lambda: not closed.alive() and not Path(f'/proc/{job}').exists(), 15, 'the session of a closed terminal goes on')
    herdr('terminal.kill', terminal=keeper)
    report = output(*HELPER.split(), 'status')
    print(report)
    assert re.search(rf'out of memory: .*subyard-agent-{first.pid}-', report)


def check_build(root):
    """A large build with much file traffic stays below the limit."""
    size, sessions = meminfo('MemTotal'), []
    with surviving(sessions):
        sessions.append(session := Session(root, 'build', in_terminal))
        session.start('hog.py', size * 64 // 100, life=90)
        until(lambda: session.hogs() == ['reached'], 60, 'the build did not reach its memory')
        traffic = session.run(f'set -e; cd {session.home}; dd if=/dev/zero of=big bs=1M count={size // 2} 2> dd.log || {{ cat dd.log; exit 1; }}; '
                              'stat -c %s big; for i in 1 2 3; do cat big > /dev/null; done; rm big; echo ok')
        if traffic.split() != [str(size // 2 << 20), 'ok']:
            time.sleep(3)
            raise AssertionError(f'file traffic: {traffic!r}, session alive: {session.alive()}, hogs: {session.hogs()}, '
                                 f'events: {read(f"{session.group}/memory.events")!r}, {output(*HELPER.split(), "status")}')
        until(lambda: not count('hog.py'), 90, 'the build did not end')
        assert session.hogs() == ['ended'], session.hogs()
        events = dict(line.split() for line in read(f'{session.group}/memory.events').splitlines())
        print(f'build: peak {int(read(f"{session.group}/memory.peak")) >> 20} of {session.limit[0] >> 20} MiB, events {events}')
        assert session.alive() and events['oom'] == '0'


def check_shortage(root):
    """Two sessions stay below their limits, but together need more than the machine has."""
    sessions, lowest, hogs = [], meminfo('MemTotal'), 14
    with surviving(sessions):
        for name in ('first', 'second'):
            sessions.append(Session(root, name, in_terminal))
        for _ in range(hogs // 2):
            for session in sessions:
                session.start('hog.py', meminfo('MemTotal') // 10, life=60)
        deadline, ended = time.monotonic() + 50, 0
        while time.monotonic() < deadline:
            lowest, ended = min(lowest, meminfo('MemAvailable')), hogs - count('hog.py')
            time.sleep(.5)
        started = sum(len(session.hogs()) for session in sessions)
        assert started == hogs, f'only {started} of {hogs} processes started'
        print(f'shortage: lowest available {lowest} MiB; {ended} of {hogs} processes ended; sessions alive: {[session.alive() for session in sessions]}')
        print(output(*HELPER.split(), 'status'), flush=True)
        assert ended, 'the fixture did not reach a shortage'


def main():
    os.environ.update({name: value for name, value in MANAGER.items() if name not in os.environ})
    signal.alarm(300)
    for check in sys.argv[1:]:
        admit(check)
        with tempfile.TemporaryDirectory(prefix='session-memory-', ignore_cleanup_errors=True) as name:
            {'avalanche': check_avalanche, 'build': check_build, 'shortage': check_shortage}[check](Path(name))
        print(f'ok: {check}', flush=True)


main()
