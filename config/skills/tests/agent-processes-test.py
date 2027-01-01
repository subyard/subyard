#!/usr/bin/env python3
"""Agent process owner with real processes and cgroups; a copy of Python stands for each client."""
import concurrent.futures
import contextlib
import importlib.util
import json
import os
from pathlib import Path
import pty
import select
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import time
import unittest
from unittest.mock import patch
import uuid

SOURCE = Path(__file__).resolve().parents[1] / 'core/subyard-cleanup/agent-processes.py'
WAIT = 20
# Runs each input line in a shell of its own, as the clients do, and answers with the shell's output.
CLIENT = '''import json, subprocess, sys
for line in sys.stdin:
    result = subprocess.run(['bash', '-c', json.loads(line)], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    print(json.dumps([result.returncode, result.stdout]), flush=True)
'''


FS = '/sys/fs/cgroup'
PAGE = os.sysconf('SC_PAGE_SIZE')
# Answers for the agent under test come from a list; after the last one the agent has been reaped.
REAPED = '''def cgroup(pid, answers=%r):
    if str(pid) == '%d':
        if answers:
            return answers.pop(0)
        with contextlib.suppress(ProcessLookupError):
            os.kill(int(pid), signal.SIGKILL)
        while os.path.exists(f'/proc/{pid}'):
            time.sleep(.01)
        return %r
'''


def own_cgroup():
    return Path('/proc/self/cgroup').read_text().strip().partition('::')[2]


def root(script):
    subprocess.run(['sudo', '-n', 'sh', '-ec', script], check=True)


@contextlib.contextmanager
def runner():
    """A CI runner gets the writable cgroup and the user manager that a yard has, for the time of the tests."""
    before, group, user = own_cgroup(), f'{FS}/subyard-test-{os.getpid()}', os.getuid()
    made = not os.access(f'{FS}{before}/cgroup.procs', os.W_OK)
    linger = not os.access(f'/run/user/{user}/bus', os.W_OK)
    if made:
        root(f'mkdir {group}; chown -R {user} {group}; echo {os.getpid()} > {group}/cgroup.procs')
    try:
        if linger:
            root(f'loginctl enable-linger {user}; systemctl start user@{user}.service')
        yield
    finally:
        if linger:
            root(f'loginctl disable-linger {user}; systemctl stop user@{user}.service')
        if made:
            root(f'echo {os.getpid()} > {FS}{before}/cgroup.procs')
            root(f'for i in $(seq 50); do ! rmdir {group} 2>/dev/null || exit 0; sleep .1; done; rmdir {group}')


class Test(unittest.TestCase):
    def setUp(self):
        self.root = Path(tempfile.mkdtemp(prefix='agent-processes-'))
        self.addCleanup(shutil.rmtree, self.root)
        self.rules = self.root / 'shared-daemons'
        self.unlimited = ''  # what the hook tells an agent without a memory limit
        self.script = self.install({})
        self.hook_command = f'/usr/bin/python3 -IS {self.script} hook'
        for name in ('claude', 'codex'):
            shutil.copy(os.path.realpath('/usr/bin/python3'), self.root / name)
        for name in ('client', 'daemon'):
            (self.root / name).write_text(CLIENT)
        (self.root / 'tool').write_text("import os, time\nprint(os.getpid(), file=open('pid', 'a'), flush=True)\ntime.sleep(600)\n")

    def install(self, changes):
        text = SOURCE.read_text()
        for old, new in {'/usr/local/share/subyard/skills/*/shared-daemons': str(self.rules),
                         '/etc/subyard/session-limits.json': str(self.root / 'facts'), **changes}.items():
            self.assertIn(old, text)
            text = text.replace(old, new)
        path = self.root / 'agent-processes.py'
        path.write_text(text)
        return path

    def agent(self, *arguments, name='claude', source='startup'):
        agent = subprocess.Popen([self.root / name, *(arguments or ['client'])], cwd=self.root, text=True,
                                 stdin=subprocess.PIPE, stdout=subprocess.PIPE)
        self.addCleanup(lambda: (agent.kill(), agent.communicate()))
        if source:
            self.hook(agent, source)
        return agent

    def run_in(self, agent, command):
        mark = f'CLAUDE_PID={agent.pid}' if agent.args[0].name == 'claude' else 'CODEX_THREAD_ID=thread-1'
        agent.stdin.write(json.dumps(f'export {mark}; {command}') + '\n')
        agent.stdin.flush()
        code, output = json.loads(agent.stdout.readline())
        self.assertEqual(code, 0, output)
        return output

    def hook(self, agent, source):
        output = self.run_in(agent, f"echo '{json.dumps({'source': source})}' | {self.hook_command}")
        if self.unlimited and source == 'startup':
            self.assertRegex(json.loads(output)['systemMessage'], f'no memory limit: .*{self.unlimited}')
        else:
            self.assertEqual(output, '')

    @staticmethod
    def job(name, body='exec sleep 600'):
        """A command that records its PID; its output is closed so that the client does not wait for it."""
        return f"bash -c 'echo $$ >> {name}; {body}' > /dev/null 2>&1"

    def until(self, condition, text='nothing changed'):
        deadline = time.monotonic() + WAIT
        while not condition():
            self.assertLess(time.monotonic(), deadline, text)
            time.sleep(.01)

    def jobs(self, name, count=1):
        """Pidfds of started jobs, so that no later check meets a reused PID."""
        path = self.root / name
        self.until(lambda: path.exists() and len(path.read_text().split()) >= count, f'{name} did not start')
        fds = [os.pidfd_open(int(pid)) for pid in path.read_text().split()]
        for fd in fds:
            self.addCleanup(os.close, fd)
            self.addCleanup(self.end, fd)
        return fds

    @staticmethod
    def end(fd):
        try:
            signal.pidfd_send_signal(fd, signal.SIGKILL)
        except (ProcessLookupError, PermissionError):  # a process of root is ended by its own test
            pass

    def leave(self, agent, name, body='exec sleep 600'):
        self.run_in(agent, f'setsid {self.job(name, body)} &')
        return self.jobs(name)[0]

    def workers(self, verb, agent):
        """Pidfds of the processes that watch or clear for this agent."""
        fds = []
        for path in Path('/proc').glob('[0-9]*/cmdline'):
            with contextlib.suppress(OSError):
                if f'{verb}\0subyard-agent-{agent.pid}-' in path.read_text():
                    fds.append(os.pidfd_open(int(path.parent.name)))
                    self.addCleanup(os.close, fds[-1])
        return fds

    def watcher(self, agent):
        fds = self.workers('watch', agent)
        self.assertEqual(len(fds), 1, 'the agent needs one watcher')
        return fds[0]

    def kill(self, agent):
        """End the agent and wait until its watcher has ended all that it is going to end."""
        watcher = self.watcher(agent)
        agent.kill()
        self.assert_ends(watcher)

    def clear(self, agent):
        """The hook returns when its worker runs, so afterwards the worker is either there or done."""
        self.hook(agent, 'clear')
        self.assert_ends(*self.workers('clear', agent))

    def assert_alive(self, *fds):
        self.assertEqual(select.select(fds, [], [], 0)[0], [], 'process ended')

    def assert_ends(self, *fds):
        for fd in fds:
            self.assertTrue(select.select([fd], [], [], WAIT)[0], 'process survived')

    def status(self):
        return subprocess.run([sys.executable, '-IS', self.script, 'status'], text=True, capture_output=True, check=True).stdout

    @staticmethod
    def group(agent):
        return Path(f'/proc/{agent.pid}/cgroup').read_text()

    def test_leftovers_end_with_a_killed_agent_and_no_other(self):
        agent, neighbour = self.agent(), self.agent()
        other = self.leave(neighbour, 'other')
        started = 'until [ -s {0} ]; do sleep .01; done; kill $!'
        self.run_in(agent, f'{self.job("pipe")} | {self.job("reader")} & {started.format("pipe")}')
        self.run_in(agent, f'cd . && {self.job("directory")} & {started.format("directory")}')
        left = [*self.jobs('pipe'), *self.jobs('directory'), self.leave(agent, 'detached'),
                self.leave(agent, 'deaf', 'trap "" TERM; while :; do sleep 600; done')]
        self.assert_alive(*left)
        self.kill(agent)
        self.assert_ends(*left)
        self.assert_alive(other)

    def test_clear_ends_what_is_outside_the_tree(self):
        agent = self.agent()
        left = self.leave(agent, 'left')
        self.hook(agent, 'compact')
        self.assert_alive(left)
        # The shell that runs this hook has a tracked child meanwhile, as a client has a background task.
        self.run_in(agent, f'''{self.job("tracked")} & echo '{{"source": "clear"}}' | {self.hook_command}
            while [ -e /proc/$(cat left) ]; do sleep .05; done; kill -0 $!''')
        self.assert_ends(left)
        after = self.leave(agent, 'after')
        self.assert_alive(after)
        agent.kill()
        self.assert_ends(after)

    def test_clear_in_one_conversation_of_an_app_server_ends_nothing(self):
        agent = self.agent('client', 'app-server', name='codex')
        left = self.leave(agent, 'left')
        self.clear(agent)
        self.assert_alive(left)
        agent.kill()
        self.assert_ends(left)

    def test_clear_spares_what_starts_while_it_waits(self):
        agent = self.agent()
        self.run_in(agent, """setsid bash -c 'trap "" TERM; echo $$ >> deaf; while :; do sleep 600; done' > /dev/null 2>&1 &""")
        deaf = self.jobs('deaf')[0]
        self.hook(agent, 'clear')
        workers, after = self.workers('clear', agent), self.leave(agent, 'after')
        self.assert_alive(deaf, *workers)
        self.assert_ends(deaf, *workers)
        self.assert_alive(after)

    def test_client_binary_as_a_plain_tool_ends_with_its_agent(self):
        agent = self.agent()
        self.run_in(agent, "setsid bash -c 'exec -a ugrep ./claude tool' > /dev/null 2>&1 &")
        tool = self.jobs('pid')[0]
        self.assert_alive(tool)
        agent.kill()
        self.assert_ends(tool)

    def check_shared_server(self, *arguments, name):
        server = self.agent(*arguments, name=name)
        self.assertEqual(self.limit(server)[:3], self.expected_limit())
        self.assertIn(f'agent {server.pid}: shared by its sessions, not owned\n', self.status())
        left = self.leave(server, 'left')
        self.clear(server)
        self.kill(server)
        self.assert_alive(left)

    def test_claude_background_daemon_gets_only_a_limit(self):
        self.check_shared_server('daemon', 'run', name='claude')

    def test_codex_shared_daemon_gets_only_a_limit(self):
        self.check_shared_server('client', 'app-server', '--managed-daemon', name='codex')

    def expected_limit(self):
        output = subprocess.run([sys.executable, '-IS', self.script, 'limits'], text=True, capture_output=True, check=True).stdout
        values = dict(line.split('=') for line in output.splitlines())
        self.assertEqual(values['OOMPolicy'], 'kill')
        return [int(values[key]) // PAGE * PAGE for key in ('MemoryHigh', 'MemoryMax', 'MemorySwapMax')]

    def limit(self, agent):
        group = Path(FS + self.group(agent).strip().partition('::')[2])
        return [int((group / file).read_text()) for file in ('memory.high', 'memory.max', 'memory.swap.max', 'memory.oom.group')]

    def test_limit_is_a_share_of_what_the_machine_has(self):
        (self.root / 'meminfo').write_text('MemTotal: 8388608 kB\nMemFree: 1 kB\nSwapTotal: 4194304 kB\n')
        self.install({'"/proc/meminfo"': repr(str(self.root / 'meminfo'))})
        for shares, limit, swap in (({}, 6 * 2**30, 2**30), ({'memory': '50'}, 4 * 2**30, 2**30), ({'memory': '100', 'swap': '0'}, 8 * 2**30, 0)):
            (self.root / 'facts').write_text(json.dumps(shares))
            self.assertEqual(self.expected_limit(), [limit * 95 // 100 // PAGE * PAGE, limit, swap])

    def test_a_limit_switched_off_leaves_the_session_owned_and_says_nothing(self):
        (self.root / 'facts').write_text(json.dumps({'memory': 'off'}))
        agent = self.agent()
        self.assertIn(f'agent {agent.pid}: owned; what it leaves ends with it; memory limit switched off\n', self.status())

    def test_session_and_all_it_starts_share_one_limit(self):
        agent = self.agent(source=None)
        self.run_in(agent, f"{self.job('early')} & until [ -s early ]; do sleep .01; done; echo '{{}}' | {self.hook_command}")
        self.assertEqual(self.limit(agent), [*self.expected_limit(), 1])
        self.assertNotIn('no memory limit', self.status())
        self.run_in(agent, 'echo $PPID $(cat early) $BASHPID > pids; cat /proc/$PPID/oom_score_adj')
        for pid in (self.root / 'pids').read_text().split()[:2]:
            self.assertEqual(Path(f'/proc/{pid}/oom_score_adj').read_text(), '500\n')
        self.run_in(agent, f"""printf '%s\\n' '"echo {{}} | {self.hook_command} > told; echo $PPID > inner; sleep 600"' > ask
            ./claude client < ask > /dev/null 2>&1 &""")
        self.jobs('inner')
        inner = (self.root / 'inner').read_text().strip()
        self.assertEqual((self.root / 'told').read_text(), '')
        self.assertIn(f'agent {inner}: owned; what it leaves ends with it\n', self.status())
        self.assertRegex(Path(f'/proc/{inner}/cgroup').read_text(), rf'/subyard-agent-{agent.pid}-[0-9]+\.scope/subyard-agent-{inner}-')

    def ask(self):
        """The writer of a FIFO that gives commands to an agent which is not a child of this test."""
        os.mkfifo(self.root / 'input')
        requests = open(os.open(self.root / 'input', os.O_RDWR), 'w')
        self.addCleanup(requests.close)

        def ask(command):
            requests.write(json.dumps(command) + '\n')
            requests.flush()
        return ask

    @staticmethod
    def user(*command):
        return subprocess.run(command, text=True, capture_output=True, check=True,
                              env={**os.environ, 'XDG_RUNTIME_DIR': f'/run/user/{os.getuid()}'}).stdout.strip()

    def measured_run(self):
        """The layout of the telemetry launcher: its own group, and one group for each run."""
        run = f'run-{uuid.uuid4()}'
        (self.root / 'launcher').write_text(f"""import os, subprocess
from pathlib import Path
root = Path('{FS}' + Path('/proc/self/cgroup').read_text().strip().partition('::')[2])
(root / 'manager').mkdir()
(root / 'manager/cgroup.procs').write_text(str(os.getpid()))
(root / 'cgroup.subtree_control').write_text('+memory')
(root / '{run}/workload').mkdir(parents=True)
(root / '{run}/cgroup.subtree_control').write_text('+memory')
subprocess.run(['./claude', 'client'], stdin=open('input'), preexec_fn=lambda: (root / '{run}/workload/cgroup.procs').write_text(str(os.getpid())))
""")
        ask, unit = self.ask(), f'measured-{os.getpid()}.scope'
        launcher = subprocess.Popen(['systemd-run', '--user', '--scope', '-q', f'--unit={unit}', '-p', 'Delegate=yes', '-p', 'OOMPolicy=continue', sys.executable, 'launcher'],
                                    cwd=self.root, stdout=subprocess.DEVNULL, env={**os.environ, 'XDG_RUNTIME_DIR': f'/run/user/{os.getuid()}'})
        self.addCleanup(lambda: (launcher.kill(), launcher.wait()))
        ask(f"echo '{{}}' | {self.hook_command} > told; setsid {self.job('left')} & echo $PPID > agent")
        agent, left = self.jobs('agent')[0], self.jobs('left')[0]
        self.assertEqual((self.root / 'told').read_text(), '')
        pid = (self.root / 'agent').read_text().strip()
        place = Path(f'/proc/{pid}/cgroup').read_text().strip().partition('::')[2]
        self.assertRegex(place, rf'/{unit}/{run}/workload/subyard-agent-{pid}-[0-9]+$')
        group = Path(FS + place).parents[1]
        self.assertEqual([int((group / f'memory.{file}').read_text()) for file in ('high', 'max', 'swap.max', 'oom.group')], [*self.expected_limit(), 1])
        watcher = next(path.parent for path in Path('/proc').glob('[0-9]*/cmdline') if f'watch\0subyard-agent-{pid}-' in path.read_text())
        self.assertTrue((watcher / 'cgroup').read_text().endswith(f'/{unit}/manager\n'))
        return ask, pid, agent, left, os.pidfd_open(int(watcher.name))

    def test_measured_run_carries_the_limit_and_keeps_counting(self):
        _, _, agent, left, watcher = self.measured_run()
        self.addCleanup(os.close, watcher)
        self.end(agent)
        self.assert_ends(left)

    def test_counters_that_stay_name_the_limit(self):
        self.small_machine()
        ask, pid, agent, left, watcher = self.measured_run()
        self.addCleanup(os.close, watcher)
        ask(self.EXCEED)
        self.assert_ends(agent, left, watcher)
        self.assertRegex(self.status(), rf'out of memory: .* subyard-agent-{pid}-[0-9]+: {self.OWN}\n')

    def test_agent_leaves_only_a_unit_that_neither_ends_nor_limits_it(self):
        ask = self.ask()  # KillMode=process is how Herdr's terminals outlive its restart
        for mode, kind, place, told in (('process', 'service', '', '^$'),
                                        ('control-group', 'service', '/{0}', 'no memory limit: it runs in {0}, which ends or limits'),
                                        ('limited', 'scope', '/{0}', 'no memory limit: it runs in {0}, which ends or limits')):
            with self.subTest(mode=mode):
                unit = f'unit-{mode}-{os.getpid()}.{kind}'
                start = ['systemd-run', '--user', '-q', f'--unit={unit}']
                client = ['bash', '-c', './claude client <&0 & wait']
                if kind == 'scope':
                    with open(self.root / 'input') as requests:
                        runner = subprocess.Popen([*start, '--scope', '-pMemoryMax=1G', *client], cwd=self.root, stdin=requests,
                                                  env={**os.environ, 'XDG_RUNTIME_DIR': f'/run/user/{os.getuid()}'})
                    self.addCleanup(runner.wait)
                else:
                    self.user(*start, f'-pKillMode={mode}', f'-pWorkingDirectory={self.root}',
                              f'-pStandardInput=file:{self.root}/input', *client)
                ask(f"echo '{{}}' | {self.hook_command} > told-{mode}; setsid {self.job('left-' + mode)} & echo $PPID > agent-{mode}")
                agent, left = self.jobs(f'agent-{mode}')[0], self.jobs(f'left-{mode}')[0]
                self.assertRegex((self.root / f'told-{mode}').read_text(), told.format(unit))
                pid = (self.root / f'agent-{mode}').read_text().strip()
                group = Path(f'/proc/{pid}/cgroup').read_text().strip().partition('::')[2]
                self.assertRegex(group, rf'{place.format(unit)}/subyard-agent-{pid}-[0-9]+{"$" if place else ".scope$"}')
                if not place:
                    self.assertEqual(int(Path(f'{FS}{group}/memory.max').read_text()), self.expected_limit()[1])
                self.user('systemctl', '--user', 'stop', unit)
                if not place:
                    time.sleep(1)
                    self.assert_alive(agent, left)
                    self.end(agent)
                self.assert_ends(agent, left)

    def test_a_late_scope_is_not_replaced_and_gets_its_watcher_at_the_next_event(self):
        # The call goes on although the hook has given up, as a message that the user manager has already received.
        (self.root / 'busctl').write_text("""#!/bin/sh
setsid sh -c 'sleep 4; exec /usr/bin/busctl "$@"' sh "$@" > /dev/null 2>&1 &
exec sleep 60
""")
        (self.root / 'busctl').chmod(0o755)
        self.install({'"/usr/bin/busctl"': repr(str(self.root / 'busctl'))})
        self.unlimited, agent, started = 'the user manager did not answer in 3 s', self.agent(source=None), time.monotonic()
        before = self.group(agent)
        self.hook(agent, 'startup')
        self.assertLess(time.monotonic() - started, 4.3)
        self.assertEqual(self.group(agent), before)
        self.until(lambda: self.group(agent) != before)
        self.assertEqual(self.limit(agent), [*self.expected_limit(), 1])
        self.assertEqual(self.workers('watch', agent), [])
        self.hook(agent, 'compact')
        left = self.leave(agent, 'left')
        self.kill(agent)
        self.assert_ends(left)

    def test_a_wrong_share_gives_no_limit_and_a_reason(self):
        for text in ('{"memory": "9"}', '{"memory": "101"}', '{"memory": null}', '{"swap": "-1"}', '[]', ''):
            with self.subTest(text=text):
                (self.root / 'facts').write_text(text)
                result = subprocess.run([sys.executable, '-IS', self.script, 'limits'], text=True, capture_output=True)
                self.assertNotEqual((result.returncode, result.stdout), (0, ''))
                self.assertNotIn('MemoryMax', result.stdout)
        self.unlimited = 'wrong share of memory: 0'
        (self.root / 'facts').write_text('{"memory": "0"}')
        agent = self.agent()
        self.assertRegex(self.status(), f'(?s)new sessions get no memory limit: .*wrong share.*agent {agent.pid}: owned; .*; no memory limit\n')

    def load(self):
        spec = importlib.util.spec_from_file_location('hook', self.script)
        hook = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(hook)
        return hook

    def test_a_late_journal_still_gives_the_result(self):
        """The reader waits before the journal has any entry, and then finds both at once: it is held while they are written."""
        journal, late, unit = '/run/systemd/journal/socket', str(self.root / 'journal'), f'late-{uuid.uuid4()}.scope'
        self.install({repr(journal).replace("'", '"'): repr(late)})
        readers, popen = [], subprocess.Popen

        def start(*arguments, **options):
            readers.append(popen(*arguments, **options))
            return readers[-1]
        with socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM) as inbox, concurrent.futures.ThreadPoolExecutor() as pool:
            inbox.bind(late)
            hook = self.load()
            with patch.object(hook.subprocess, 'Popen', start):
                answer = pool.submit(hook.ran_out, unit)
                self.until(lambda: readers and 'poll' in Path(f'/proc/{readers[0].pid}/wchan').read_text(), 'the reader does not wait')
            readers[0].send_signal(signal.SIGSTOP)
            try:
                for entry in (f'MESSAGE=a test\nUSER_UNIT={unit}\nUNIT_RESULT=oom-kill\n'.encode(), inbox.recv(4096)):
                    inbox.sendto(entry, journal)
                self.until(lambda: self.user('journalctl', '-q', f'USER_UNIT={unit}', 'UNIT_RESULT=unknown'), 'the journal took no entry')
            finally:
                readers[0].send_signal(signal.SIGCONT)
            self.assertTrue(answer.result())

    def test_the_reason_names_only_a_real_kill(self):
        hook = self.load()
        name = hook.identity(os.getpid())
        for events, text in (({'oom': '3', 'oom_kill': '0'}, None), ({'lost': True}, None), ({'oom': '1', 'oom_kill': '2'}, 'ended by its memory limit of 30 MiB'),
                             ({'oom': '0', 'oom_kill': '2'}, 'ended because the whole machine ran out of memory'), ({}, None)):
            with self.subTest(events=events), patch.multiple(hook, enter=lambda name: (f'/nonexistent/{name}', '', 0), place=lambda name: None, terminal=lambda pid: None,
                    outcome=lambda *_, seen={'memory.max': str(30 << 20), **events}: seen, sweep=lambda group: None), \
                    patch.object(hook, 'log') as log, patch.object(hook.os, 'close'):
                hook.watch(name)
                self.assertEqual([call.args[0] for call in log.call_args_list], [f'{name}: {text}'] if text else [])

    # One process that touches a fixed 40 MiB, above the limit of 30 MiB.
    EXCEED = "/usr/bin/python3 -c 'bytearray(40 * 2**20)'"
    OWN = r'ended by its memory limit of 30 MiB'
    UNCLEAR = r'ended because memory ran out, by its memory limit of 30 MiB or on the whole machine'

    def small_machine(self):
        """A machine whose sessions may use 30 MiB."""
        (self.root / 'meminfo').write_text('MemTotal: 40960 kB\nSwapTotal: 0 kB\n')
        self.install({'"/proc/meminfo"': repr(str(self.root / 'meminfo'))})

    def agent_on_a_terminal(self):
        screen, terminal = pty.openpty()
        self.addCleanup(os.close, screen)
        agent = subprocess.Popen([self.root / 'claude', 'client'], cwd=self.root, text=True, start_new_session=True,
                                 preexec_fn=lambda: os.close(os.open(os.ttyname(terminal), os.O_RDWR)),
                                 stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=terminal)
        self.addCleanup(lambda: (agent.kill(), agent.communicate()))
        os.close(terminal)
        self.hook(agent, 'startup')
        return agent, screen

    def exceed(self, agent):
        agent.stdin.write(json.dumps(self.EXCEED) + '\n')
        agent.stdin.flush()

    def assert_told(self, agent, screen, end):
        """The terminal and the report give the same reason."""
        text = os.read(screen, 4096).decode()
        self.assertRegex(text, rf'^\r+\nSubyard: this session and all it had started {end}\.\r+\n$')
        told = text.strip().partition(' had started ')[2].rstrip('.')
        self.assertRegex(self.status(), rf'out of memory: .* subyard-agent-{agent.pid}-[0-9]+: {told}\n')

    def test_exceeded_limit_ends_the_whole_session_and_no_other(self):
        self.small_machine()
        neighbour = self.agent()
        other = self.leave(neighbour, 'other')
        agent, screen = self.agent_on_a_terminal()
        left, watcher = self.leave(agent, 'left'), self.watcher(agent)
        self.exceed(agent)
        self.assert_ends(watcher, left)
        # The kernel kills the group and the user manager stops the scope; either may reach the agent first.
        self.assertIn(agent.wait(WAIT), (-signal.SIGKILL, -signal.SIGTERM))
        self.assert_alive(other, os.pidfd_open(neighbour.pid))
        # The user manager may remove the group with its counters before the watcher runs.
        self.assert_told(agent, screen, f'({self.OWN}|{self.UNCLEAR})')

    def test_the_reason_outlives_the_counters(self):
        """The watcher is held until the user manager has removed the group."""
        self.small_machine()
        for ending in ('limit', 'exit', 'stop'):
            with self.subTest(ending=ending):
                agent, screen = self.agent_on_a_terminal()
                watcher, group = self.watcher(agent), Path(FS + self.group(agent).strip().partition('::')[2])
                self.addCleanup(self.end, watcher)
                signal.pidfd_send_signal(watcher, signal.SIGSTOP)
                if ending == 'limit':
                    self.exceed(agent)
                elif ending == 'exit':
                    agent.kill()
                else:
                    self.user('systemctl', '--user', 'stop', group.name)
                agent.wait(WAIT)
                self.until(lambda: not group.exists(), 'the group stayed')
                signal.pidfd_send_signal(watcher, signal.SIGCONT)
                self.assert_ends(watcher)
                if ending == 'limit':
                    self.assert_told(agent, screen, self.UNCLEAR)
                else:
                    with self.assertRaises(OSError):  # closed without a word
                        os.read(screen, 4096)
                    self.assertNotIn(f'subyard-agent-{agent.pid}-', self.status())

    def test_listed_daemon_survives_with_its_workers(self):
        (self.root / 'server').write_text('echo $$ >> $1; sleep 600 & echo $! >> $1; wait\n')
        self.rules.write_text('server serve\n')
        agent = self.agent()
        self.run_in(agent, 'setsid bash server kept serve > /dev/null 2>&1 & setsid bash server ended > /dev/null 2>&1 &')
        kept, ended = self.jobs('kept', 2), self.jobs('ended', 2)
        self.kill(agent)
        self.assert_ends(*ended)
        self.assert_alive(*kept)

    def test_running_agent_outlives_the_agent_that_started_it(self):
        outer = self.agent()
        start = f"echo '{{}}' | {self.hook_command}; setsid {self.job('own')} & echo $PPID > inner"
        (self.root / 'start').write_text(json.dumps(start) + '\n')
        terminal = self.leave(outer, 'terminal', '(cat start; echo $BASHPID > feeder; exec sleep 600) | ./claude client')
        self.jobs('feeder')
        own = self.jobs('own')[0]
        self.kill(outer)
        self.assert_alive(terminal, own)
        self.end(self.jobs('inner')[0])
        self.assert_ends(own)

    def check_late_start(self):
        """An outer agent that starts late takes neither other agents nor what has a group of its own."""
        ask_inner = self.ask()
        ask_inner(f"""{self.job('child')} & until [ -s child ]; do sleep .01; done
            echo '{{}}' | {self.hook_command}; setsid {self.job('before')} &""")
        outer = self.agent(source=None)
        self.run_in(outer, f"""export XDG_RUNTIME_DIR=/run/user/$UID; systemd-run --user --scope --expand-environment=no -q {self.job('scoped')} &
            ./claude client < input > /dev/null 2>&1 & echo $! > inner; {self.job('early')} &
            ./claude tool > /dev/null 2>&1 &
            until [ -s scoped ] && [ -s before ] && [ -s early ] && [ -s pid ]; do sleep .01; done
            echo '{{}}' | {self.hook_command}""")
        inner, scoped, child, before, early, _ = (
            self.jobs(name)[0] for name in ('inner', 'scoped', 'child', 'before', 'early', 'pid'))
        # The second inner agent has no group yet: only its own hook may give it one.
        unowned = (self.root / 'pid').read_text().strip()
        self.assertEqual(Path(f'/proc/{unowned}/cgroup').read_text(), f'0::{own_cgroup()}\n')
        ask_inner(f'setsid {self.job("after")} &')
        after, left = self.jobs('after')[0], self.leave(outer, 'left')
        self.clear(outer)
        self.assert_ends(left, early)
        self.assert_alive(inner, scoped, child, before, after)
        self.end(inner)
        self.assert_ends(child, before, after)
        self.kill(outer)
        self.assert_alive(scoped)

    def test_late_start_without_a_user_manager_leaves_other_groups_alone(self):
        self.install({'/run/user/': '/nonexistent/'})
        self.check_late_start()

    def test_late_start_in_a_user_scope_leaves_other_groups_alone(self):
        self.install({'os.access(f"{base}/cgroup.procs", os.W_OK)': 'False'})
        self.check_late_start()

    def test_agent_is_owned_although_moving_its_children_timed_out(self):
        self.install({'os.access(f"{base}/cgroup.procs", os.W_OK)': 'False',
                      '        manager("AttachProcessesToUnit"':
                      '        raise subprocess.TimeoutExpired("busctl", 3)\n        manager("AttachProcessesToUnit"'})
        agent = self.agent(source=None)
        told = self.run_in(agent, f"""{self.job('early')} & until [ -s early ]; do sleep .01; done
            echo '{{}}' | {self.hook_command}""")
        self.assertEqual(json.loads(told), {'systemMessage': 'Subyard: 1 processes started before the hook are outside its memory limit'})
        self.assertIn(f'agent {agent.pid}: owned', self.status())
        early, left = self.jobs('early')[0], self.leave(agent, 'left')
        self.kill(agent)
        self.assert_ends(left)
        self.assert_alive(early)

    def test_failed_start_stays_unowned(self):
        self.unlimited = 'No such file'
        self.install({f'"{FS}"': repr(str(self.root / 'fs')), '/run/user/': '/nonexistent/'})
        agent = self.agent()
        before = self.group(agent)
        (self.root / 'fs').symlink_to(FS)  # from now on a group could be made
        for source in ('clear', 'compact'):
            self.hook(agent, source)
            self.assertEqual(self.group(agent), before)
        self.assertIn(f'agent {agent.pid}: not owned', self.status())
        self.hook(agent, 'startup')
        self.assertNotEqual(self.group(agent), before)
        self.kill(agent)

    def test_older_agent_is_left_alone(self):
        agent = self.agent(source=None)
        time.sleep(.2)  # more than the resolution of a start time
        self.install({})
        before = self.group(agent)
        self.hook(agent, 'resume')
        self.assertEqual(self.group(agent), before)

    def test_agent_runs_without_a_usable_cgroup(self):
        self.install({f'"{FS}"': '"/nonexistent"', '/run/user/': '/nonexistent/'})
        self.unlimited = 'No such file'
        agent = self.agent()
        self.assertEqual(self.run_in(agent, 'echo works'), 'works\n')
        self.assertRegex(self.status(), f'agent {agent.pid}: not owned.*; no memory limit\n')

    def test_user_scope_replaces_a_group_that_belongs_to_root(self):
        self.install({'os.access(f"{base}/cgroup.procs", os.W_OK)': 'False'})
        agent = self.agent()
        self.assertRegex(self.group(agent), rf'/subyard-agent-{agent.pid}-[0-9]+\.scope\n')
        left = self.leave(agent, 'left')
        agent.kill()
        self.assert_ends(left)

    def test_reaped_agent_ends_no_bystander(self):
        """The sweep must not fall back to the root, or to the group of a process that got the agent's PID."""
        private = Path(f'{FS}{own_cgroup()}/private-{os.getpid()}')
        foreign = private / 'foreign'
        foreign.mkdir(parents=True)
        self.addCleanup(private.rmdir)
        self.addCleanup(foreign.rmdir)
        for verb, scope, last in ((verb, scope, last) for verb, scope in (('clear', False), ('watch', False), ('watch', True))
                                  for last in ('', '/foreign')):
            with self.subTest(verb=verb, scope=scope, last=last):
                bystander = subprocess.Popen(['sleep', '600'])
                (foreign / 'cgroup.procs').write_text(str(bystander.pid))
                agent = self.agent(source=None)
                name = f"subyard-agent-{agent.pid}-{Path(f'/proc/{agent.pid}/stat').read_text().rpartition(') ')[2].split()[19]}"
                answers = {'clear': []}.get(verb, ['', '', f'/{name}.scope'] if scope else ['', ''])
                changes = {f'"{FS}"': repr(str(private)), 'def cgroup(pid):\n': REAPED % (answers, agent.pid, last)}
                if scope:
                    changes |= {'os.access(f"{base}/cgroup.procs", os.W_OK)': 'False', 'manager("': '(lambda *_: None)("'}
                script = self.install(changes)
                sweep = subprocess.Popen([sys.executable, '-IS', script, verb, name], stdout=subprocess.PIPE)
                agent.wait(WAIT)
                sweep.communicate(timeout=WAIT)
                ended = bystander.poll()
                bystander.kill()
                bystander.wait()
                self.assertIsNone(ended)
                self.assertEqual([path.name for path in private.iterdir() if path.is_dir()], ['foreign'])

    def test_rules_outlive_their_files(self):
        self.rules.write_text('server serve\n')
        (self.root / 'server').write_text('echo $$ >> $1; sleep 600 & echo $! >> $1; wait\n')
        agent = self.agent()
        self.run_in(agent, 'setsid bash server kept serve > /dev/null 2>&1 &')
        kept, left = self.jobs('kept', 2), self.leave(agent, 'left')
        self.rules.unlink()
        self.kill(agent)
        self.assert_ends(left)
        self.assert_alive(*kept)

    def test_dead_watcher_is_reported_and_replaced(self):
        agent = self.agent()
        self.assertIn(f'agent {agent.pid}: owned', self.status())
        watcher, before, place = self.watcher(agent), self.leave(agent, 'before'), self.group(agent)
        self.end(watcher)
        self.assert_ends(watcher)
        self.assertIn(f'agent {agent.pid}: not owned', self.status())
        self.hook(agent, 'compact')
        self.assertIn(f'agent {agent.pid}: owned', self.status())
        self.assertEqual(self.group(agent), place)
        left, group = self.leave(agent, 'left'), Path(FS + place.strip().partition('::')[2])
        self.kill(agent)
        self.assert_ends(before, left)
        self.until(lambda: not group.exists())  # the user manager removes the scope

    def test_status_lists_what_a_shared_server_left(self):
        server = self.agent('client', '--managed-daemon', name='codex')
        left = self.leave(server, 'left')
        pid = (self.root / 'left').read_text().strip()
        self.assertIn(f'left {pid}: from codex thread thread-1', self.status())
        self.assert_alive(left)


if __name__ == '__main__':
    if not os.environ.get('CI'):
        # The tests use the caller's cgroup and user manager, which live agent sessions may share.
        print('SKIP: agent-processes-test needs CI=1, on a CI runner or a disposable VM')
    else:
        with runner():
            unittest.main()
