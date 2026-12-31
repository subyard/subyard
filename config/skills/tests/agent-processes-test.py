#!/usr/bin/env python3
"""Agent process owner with real processes and cgroups; a copy of Python stands for each client."""
import contextlib
import importlib.util
import json
import os
from pathlib import Path
import pty
import select
import shutil
import signal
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
        if self.unlimited and output:
            self.assertRegex(json.loads(output)['systemMessage'], f'no memory limit: .*{self.unlimited}')
        else:
            self.assertEqual(output, '')

    @staticmethod
    def job(name, body='exec sleep 600'):
        """A command that records its PID; its output is closed so that the client does not wait for it."""
        return f"bash -c 'echo $$ >> {name}; {body}' > /dev/null 2>&1"

    def jobs(self, name, count=1):
        """Pidfds of started jobs, so that no later check meets a reused PID."""
        path, deadline = self.root / name, time.monotonic() + WAIT
        while len(pids := path.read_text().split() if path.exists() else []) < count:
            self.assertLess(time.monotonic(), deadline, f'{name} did not start')
            time.sleep(.01)
        fds = [os.pidfd_open(int(pid)) for pid in pids]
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
        self.assertEqual(self.limit(server)[:2], self.expected_limit())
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
        return [int(values[key]) // PAGE * PAGE for key in ('MemoryMax', 'MemorySwapMax')]

    def limit(self, agent, above=0):
        group = Path(FS + self.group(agent).strip().partition('::')[2])
        group = [group, *group.parents][above]
        return [int((group / file).read_text()) for file in ('memory.max', 'memory.swap.max', 'memory.oom.group')]

    def small(self, **changes):
        """A machine whose sessions may use 30 MiB."""
        (self.root / 'meminfo').write_text('MemTotal: 40960 kB\nSwapTotal: 0 kB\n')
        self.install({'"/proc/meminfo"': repr(str(self.root / 'meminfo')), **changes})

    def test_limit_is_a_share_of_what_the_machine_has(self):
        (self.root / 'meminfo').write_text('MemTotal: 8388608 kB\nMemFree: 1 kB\nSwapTotal: 4194304 kB\n')
        self.install({'"/proc/meminfo"': repr(str(self.root / 'meminfo'))})
        self.assertEqual(self.expected_limit(), [6 * 2**30, 2**30])
        for shares, limit in (({'memory': '50'}, [4 * 2**30, 2**30]), ({'memory': '100', 'swap': '0'}, [8 * 2**30, 0])):
            (self.root / 'facts').write_text(json.dumps(shares))
            self.assertEqual(self.expected_limit(), limit)

    def test_a_limit_switched_off_leaves_the_session_owned_and_says_nothing(self):
        (self.root / 'facts').write_text(json.dumps({'memory': 'off'}))
        agent = self.agent()
        self.assertIn(f'agent {agent.pid}: owned; what it leaves ends with it; memory limit switched off\n', self.status())
        left = self.leave(agent, 'left')
        self.kill(agent)
        self.assert_ends(left)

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

    def ask(self, name='input'):
        """The writer of a FIFO that gives commands to an agent which is not a child of this test."""
        os.mkfifo(self.root / name)
        requests = open(os.open(self.root / name, os.O_RDWR), 'w')
        self.addCleanup(requests.close)

        def ask(command):
            requests.write(json.dumps(command) + '\n')
            requests.flush()
        return ask

    @staticmethod
    def user(*command):
        return subprocess.run(command, text=True, capture_output=True, check=True,
                              env={**os.environ, 'XDG_RUNTIME_DIR': f'/run/user/{os.getuid()}'}).stdout.strip()

    def test_measured_run_carries_the_limit_and_keeps_counting(self):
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
        launcher = subprocess.Popen(['systemd-run', '--user', '--scope', '-q', f'--unit={unit}', '-p', 'Delegate=yes', sys.executable, 'launcher'],
                                    cwd=self.root, stdout=subprocess.DEVNULL, env={**os.environ, 'XDG_RUNTIME_DIR': f'/run/user/{os.getuid()}'})
        self.addCleanup(lambda: (launcher.kill(), launcher.wait()))
        ask(f"echo '{{}}' | {self.hook_command} > told; setsid {self.job('left')} & echo $PPID > agent")
        agent, left = self.jobs('agent')[0], self.jobs('left')[0]
        self.assertEqual((self.root / 'told').read_text(), '')
        pid = (self.root / 'agent').read_text().strip()
        place = Path(f'/proc/{pid}/cgroup').read_text().strip().partition('::')[2]
        self.assertRegex(place, rf'/{unit}/{run}/workload/subyard-agent-{pid}-[0-9]+$')
        group = Path(FS + place).parents[1]
        self.assertEqual([int((group / f'memory.{file}').read_text()) for file in ('max', 'swap.max', 'oom.group')], [*self.expected_limit(), 1])
        watcher = next(path.parent for path in Path('/proc').glob('[0-9]*/cmdline') if f'watch\0subyard-agent-{pid}-' in path.read_text())
        self.assertTrue((watcher / 'cgroup').read_text().endswith(f'/{unit}/manager\n'))
        self.end(agent)
        self.assert_ends(left)

    def test_a_foreign_group_gets_no_limit_even_when_it_holds_only_the_agent(self):
        ask, unit = self.ask(), f'foreign-{os.getpid()}'
        self.addCleanup(subprocess.run, ['systemctl', '--user', 'stop', unit], env={'XDG_RUNTIME_DIR': f'/run/user/{os.getuid()}'}, stderr=subprocess.DEVNULL)
        self.service(ask, unit, self.root / 'claude', 'client')
        self.assertEqual(self.user('systemctl', '--user', 'show', '-P', 'MemoryMax', unit), 'infinity')
        group = self.user('systemctl', '--user', 'show', '-P', 'ControlGroup', unit)
        self.assertEqual(Path(f'{FS}{group}/memory.max').read_text(), 'max\n')

    def service(self, ask, unit, *command, options=()):
        """An agent in a service of the user manager, with a job that it leaves; both are in the agent's own scope."""
        for name in ('agent', 'left', 'told'):
            (self.root / name).unlink(missing_ok=True)
        self.user('systemd-run', '--user', '-q', f'--unit={unit}', '-p', f'WorkingDirectory={self.root}', '-p', f'StandardInput=file:{self.root}/input',
                  *options, *map(str, command))
        ask(f"echo '{{}}' | {self.hook_command} > told; setsid {self.job('left')} & echo $PPID > agent")
        found = [*self.jobs('agent'), *self.jobs('left')]
        self.assertEqual((self.root / 'told').read_text(), '')
        pid = (self.root / 'agent').read_text().strip()
        self.assertRegex(Path(f'/proc/{pid}/cgroup').read_text(), rf'/subyard-agent-{pid}-[0-9]+\.scope\n$')
        return found

    def test_agent_of_a_user_service_ends_with_the_service(self):
        ask, direct = self.ask(), (self.root / 'claude', 'client')
        script = ('bash', '-c', './claude client <&0 & wait')
        for number, (command, options, end) in enumerate((
                (direct, (), 'stop'), (script, (), 'stop'), (script, ('-pKillMode=mixed',), 'stop'),
                (script, ('--on-active=0', '--timer-property=AccuracySec=1ms', '-pType=oneshot'), 'stop'),
                (('bash', '-c', './claude client <&0 & until [ -s done ]; do sleep .01; done'), (), 'by itself'))):
            with self.subTest(command=command, options=options, end=end):
                unit = f'service-{os.getpid()}-{number}'
                found = self.service(ask, unit, *command, options=options)
                if end == 'stop':
                    self.user('systemctl', '--user', 'stop', unit)
                else:
                    (self.root / 'done').write_text('done')
                self.assert_ends(*found)

    def test_agent_outlives_a_service_that_leaves_its_processes_alone(self):
        """Such as Herdr's, whose terminals go on when it is restarted."""
        ask, unit = self.ask(), f'keeper-{os.getpid()}'
        found = self.service(ask, unit, 'bash', '-c', './claude client <&0 & wait', options=('-pKillMode=process',))
        self.user('systemctl', '--user', 'stop', unit)
        time.sleep(1)
        self.assert_alive(*found)
        self.end(found[0])
        self.assert_ends(found[1])

    def test_a_silent_bus_leaves_the_session_owned_and_told_in_time(self):
        (self.root / 'busctl').write_text('#!/bin/sh\nexec sleep 60\n')
        (self.root / 'busctl').chmod(0o755)
        self.install({'"/usr/bin/busctl"': repr(str(self.root / 'busctl'))})
        self.unlimited, started = 'TimeoutExpired', time.monotonic()
        agent = self.agent()
        self.assertLess(time.monotonic() - started, 4.3)
        self.assertRegex(self.status(), f'agent {agent.pid}: owned; .*; no memory limit\n')
        # The same when the hook no longer listens.
        self.install({'"/usr/bin/busctl"': repr(str(self.root / 'busctl')), 'HOOK_WAIT, BUS_WAIT = 4.3, 3': 'HOOK_WAIT, BUS_WAIT = 0, 1'})
        self.unlimited, agent = '', self.agent()
        deadline = time.monotonic() + WAIT
        while f'subyard-agent-{agent.pid}-' not in self.group(agent):
            self.assertLess(time.monotonic(), deadline)
            time.sleep(.01)
        left = self.leave(agent, 'left')
        self.kill(agent)
        self.assert_ends(left)

    def test_a_wrong_share_gives_no_limit_and_a_reason(self):
        for text in ('{"memory": "0"}', '{"memory": "9"}', '{"memory": "101"}', '{"memory": "5.5"}', '{"memory": null}', '{"swap": "off"}', '{"swap": "-1"}', '[]', 'x', ''):
            with self.subTest(text=text):
                (self.root / 'facts').write_text(text)
                result = subprocess.run([sys.executable, '-IS', self.script, 'limits'], text=True, capture_output=True)
                self.assertNotEqual((result.returncode, result.stdout), (0, ''))
                self.assertNotIn('MemoryMax', result.stdout)
        self.unlimited = 'wrong share of memory: 0'
        (self.root / 'facts').write_text('{"memory": "0"}')
        agent = self.agent()
        self.assertRegex(self.status(), f'(?s)new sessions get no memory limit: .*wrong share.*agent {agent.pid}: owned; .*; no memory limit\n')

    def test_the_reason_names_only_a_real_kill(self):
        spec = importlib.util.spec_from_file_location('hook', self.script)
        hook = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(hook)
        name = hook.identity(os.getpid())
        peaks = {'memory.peak': str(20 << 20), 'memory.swap.peak': '0'}
        for events, peak, text in (({'oom': '3', 'oom_kill': '0'}, peaks, 'peak memory 20 MiB, peak swap 0 MiB'),
                                   ({'oom': '1', 'oom_kill': '2'}, {}, 'ended by its memory limit of 30 MiB'),
                                   ({'oom': '0', 'oom_kill': '2'}, {}, 'ended because the whole machine ran out of memory'),
                                   ({}, {}, None)):
            with self.subTest(events=events), patch.multiple(hook, enter=lambda name: (f'/nonexistent/{name}', ''), place=lambda name: None, terminal=lambda pid: None,
                    outcome=lambda *_, seen={'memory.max': str(30 << 20), **events, **peak}: seen, sweep=lambda group: None), \
                    patch.object(hook, 'log') as log, patch.object(hook.os, 'close'):
                hook.watch(name)
                self.assertEqual([call.args[0] for call in log.call_args_list], [f'{name}: {text}'] if text else [])

    def test_exceeded_limit_ends_the_whole_session_and_no_other(self):
        self.small()
        neighbour = self.agent()
        other = self.leave(neighbour, 'other')
        screen, terminal = pty.openpty()
        self.addCleanup(os.close, screen)
        agent = subprocess.Popen([self.root / 'claude', 'client'], cwd=self.root, text=True, start_new_session=True,
                                 preexec_fn=lambda: os.close(os.open(os.ttyname(terminal), os.O_RDWR)),
                                 stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=terminal)
        self.addCleanup(lambda: (agent.kill(), agent.communicate()))
        os.close(terminal)
        self.hook(agent, 'startup')
        left, watcher = self.leave(agent, 'left'), self.watcher(agent)
        # One process that touches a fixed 40 MiB, above the limit of 30 MiB.
        agent.stdin.write(json.dumps("/usr/bin/python3 -c 'bytearray(40 * 2**20)'") + '\n')
        agent.stdin.flush()
        self.assert_ends(watcher, left)
        # The kernel kills the group and the user manager stops the scope; either may reach the agent first.
        self.assertIn(agent.wait(WAIT), (-signal.SIGKILL, -signal.SIGTERM))
        self.assert_alive(other, os.pidfd_open(neighbour.pid))
        end = r'ended by its memory limit of 30 MiB; peak memory (29|30) MiB, peak swap 0 MiB'
        self.assertRegex(os.read(screen, 4096).decode(), rf'^\r+\nSubyard: this session and all it had started {end}\.\r+\n$')
        self.assertRegex(self.status(), rf'out of memory: .* subyard-agent-{agent.pid}-[0-9]+: {end}\n')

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
        self.run_in(agent, f"""{self.job('early')} & until [ -s early ]; do sleep .01; done
            echo '{{}}' | {self.hook_command}""")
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

    def test_agent_without_a_user_manager_is_owned_without_a_limit(self):
        self.install({'/run/user/': '/nonexistent/'})
        self.unlimited = 'No such file'
        agent = self.agent()
        self.assertIn(f'agent {agent.pid}: owned; what it leaves ends with it; no memory limit\n', self.status())
        left = self.leave(agent, 'left')
        self.kill(agent)
        self.assert_ends(left)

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
        deadline = time.monotonic() + WAIT
        while group.exists():  # the user manager removes the scope
            self.assertLess(time.monotonic(), deadline)
            time.sleep(.01)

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
