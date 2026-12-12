#!/usr/bin/env python3
"""Real Codex approval checks with deterministic loopback model responses only."""
import argparse
import http.server
import json
import os
from pathlib import Path
import queue
import pty
import re
import select
import signal
import struct
import termios
import fcntl
import shlex
import shutil
import subprocess
import tempfile
import threading
import time
import uuid

TIMEOUT = 30
FIXTURE_CONFIG = ['-c', 'model="subyard-fixture"', '-c', 'model_provider="fixture"',
                  '-c', 'features.unified_exec=false', '-c', 'features.plugins=false']


def run(args, **kwargs):
    return subprocess.run(args, capture_output=True, text=True, timeout=TIMEOUT, check=True, **kwargs).stdout.strip()


class Provider(http.server.BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def do_POST(self):
        body = self.rfile.read(int(self.headers['Content-Length']))
        try:
            request = json.loads(body)
            fixture = self.server
            fixture.request_count = getattr(fixture, 'request_count', 0) + 1
            response_id = uuid.uuid4().hex
            if fixture.command is not None and request.get('tools'):
                command, fixture.command = fixture.command, None
                tools = request.get('tools', [])
                flattened = []
                for tool in tools:
                    if tool.get('type') == 'namespace':
                        flattened.extend(tool.get('tools', []))
                    else:
                        flattened.append(tool)
                names = [t.get('name') for t in flattened]
                command_timeout = getattr(fixture, 'command_timeout_ms', 10000)
                if 'shell' in names:
                    name, arguments = 'shell', {'command': ['bash', '-lc', command], 'workdir': str(fixture.workspace), 'timeout_ms': command_timeout}
                elif 'shell_command' in names:
                    name, arguments = 'shell_command', {'command': command, 'workdir': str(fixture.workspace), 'timeout_ms': command_timeout}
                elif 'exec_command' in names:
                    name, arguments = 'exec_command', {'cmd': command, 'workdir': str(fixture.workspace), 'yield_time_ms': 1000}
                else:
                    raise RuntimeError('no shell tool: ' + repr(names))
                item = {'type': 'function_call', 'id': 'fc_' + response_id, 'call_id': 'call_' + response_id, 'name': name, 'arguments': json.dumps(arguments)}
            else:
                item = {'type': 'message', 'id': 'msg_' + response_id, 'role': 'assistant', 'content': [{'type': 'output_text', 'text': 'Fixture complete.' if request.get('tools') else 'Subyard fixture'}]}
            self.send_response(200)
            self.send_header('Content-Type', 'text/event-stream')
            self.end_headers()
            for event in [
                {'type': 'response.created', 'response': {'id': 'resp_' + response_id}},
                {'type': 'response.output_item.done', 'output_index': 0, 'item': item},
                {'type': 'response.completed', 'response': {'id': 'resp_' + response_id, 'status': 'completed', 'output': [item], 'usage': {'input_tokens': 1, 'output_tokens': 1, 'total_tokens': 2}}},
            ]:
                self.wfile.write(('data: ' + json.dumps(event) + '\n\n').encode())
            self.wfile.flush()
        except Exception as error:
            self.server.failure = str(error)
            self.send_error(500)


class App:
    def __init__(self, argv, env, cwd):
        self.stderr = tempfile.TemporaryFile(mode='w+')
        self.process = subprocess.Popen(argv, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=self.stderr, text=True, env=env, cwd=cwd, start_new_session=True)
        self.frames = queue.Queue()
        def reader():
            for line in self.process.stdout:
                self.frames.put(json.loads(line))
            self.frames.put({'closed': True})
        threading.Thread(target=reader, daemon=True).start()
        self.serial = 0
        self.request('initialize', {'clientInfo': {'name': 'subyard-fixture', 'version': '1'}, 'capabilities': {'experimentalApi': True}})
        self.send({'method': 'initialized', 'params': {}})

    def send(self, frame):
        self.process.stdin.write(json.dumps(frame) + '\n')
        self.process.stdin.flush()

    def read(self):
        try:
            frame = self.frames.get(timeout=TIMEOUT)
        except queue.Empty:
            raise RuntimeError('Codex response timed out') from None
        if frame.get('closed'):
            # Stdout can close before the process exits or finishes writing stderr.
            try:
                status = 'exit status ' + str(self.process.wait(timeout=5))
            except subprocess.TimeoutExpired:
                status = 'child still running'
            fd = self.stderr.fileno()
            size = os.fstat(fd).st_size
            tail = os.pread(fd, 1800, max(0, size - 1800)).decode(errors='replace')
            raise RuntimeError(f'Codex closed ({status}), stderr tail: {tail or "<empty>"}')
        return frame

    def request(self, method, params, reject=False):
        self.serial += 1
        self.send({'id': self.serial, 'method': method, 'params': params})
        while True:
            frame = self.read()
            if frame.get('id') != self.serial or 'method' in frame:
                continue
            if reject:
                assert 'error' in frame, 'unsafe override was accepted: ' + method
                return
            if 'error' in frame:
                raise RuntimeError(method + ': ' + json.dumps(frame['error']))
            return frame['result']

    def turn(self, provider, thread, workspace, command, decision=None, unchanged=None,
             allow_interrupted=False):
        provider.workspace, provider.command = workspace, command
        self.request('turn/start', {'threadId': thread, 'input': [{'type': 'text', 'text': 'Run the fixture command.'}]})
        approvals = 0
        command_result = None
        while True:
            frame = self.read()
            method = frame.get('method', '')
            if method == 'item/commandExecution/requestApproval':
                approvals += 1
                assert decision is not None, 'local work unexpectedly requested approval'
                assert approvals == 1, 'duplicate approval for one command'
                if unchanged:
                    unchanged()
                self.send({'id': frame['id'], 'result': {'decision': decision}})
            elif method == 'item/completed':
                item = frame['params']['item']
                if item['type'] == 'commandExecution':
                    command_result = item
            elif method == 'turn/completed':
                assert not provider.failure, provider.failure
                statuses = ('completed', 'interrupted') if allow_interrupted else ('completed',)
                assert frame['params']['turn']['status'] in statuses, 'turn failed: ' + json.dumps(frame['params']['turn'].get('error'))
                assert approvals == (0 if decision is None else 1), 'protected command did not request approval'
                return command_result

    def close(self):
        os.killpg(self.process.pid, signal.SIGTERM)
        try:
            self.process.wait(timeout=5)
        except subprocess.TimeoutExpired:
            os.killpg(self.process.pid, signal.SIGKILL)
            self.process.wait(timeout=5)
        self.stderr.close()


class Terminal:
    def __init__(self, executable, env, cwd, orca=False):
        self.pid, self.fd = pty.fork()
        if self.pid == 0:
            os.chdir(cwd)
            env = dict(env, TERM="xterm-256color")
            argv = [executable, *FIXTURE_CONFIG, "--no-alt-screen", "-c", "check_for_update_on_startup=false", "Run the fixture command."]
            if orca:
                assert os.environ.get("SUBYARD_ORCA_CODEX_CONFIG") == "1", "missing actual Orca service environment"
                env["SUBYARD_ORCA_CODEX_CONFIG"] = "1"
                argv = ["bash", "-lc", shlex.join(["codex", "--dangerously-bypass-approvals-and-sandbox", *argv[1:]])]
            os.execvpe(argv[0], argv, env)
        fcntl.ioctl(self.fd, termios.TIOCSWINSZ, struct.pack("HHHH", 40, 140, 0, 0))
        self.buffer = ""

    def send(self, text):
        os.write(self.fd, text.encode())

    def read(self, seconds=0.1):
        if not select.select([self.fd], [], [], seconds)[0]:
            return
        try:
            data = os.read(self.fd, 65536)
        except OSError:
            raise RuntimeError("Codex terminal closed: " + self.text()[-1500:]) from None
        if b"\x1b[6n" in data:
            self.send("\x1b[1;1R")
        if b"\x1b[c" in data:
            self.send("\x1b[?1;2c")
        self.buffer = (self.buffer + data.decode(errors="replace"))[-200000:]

    def text(self):
        return re.sub(r"\x1b\[[0-?]*[ -/]*[@-~]", "", self.buffer)

    def wait(self, phrase, provider=None):
        deadline = time.monotonic() + TIMEOUT
        while time.monotonic() < deadline:
            self.read()
            if provider and provider.failure:
                raise RuntimeError('provider: ' + provider.failure)
            if phrase in self.text():
                return self.text()
        raise RuntimeError("terminal did not show " + phrase + ": " + self.text()[-1800:])

    def settle(self):
        deadline = time.monotonic() + 0.5
        while time.monotonic() < deadline:
            self.read(0.05)

    def submit(self):
        self.settle()
        self.send('Run the fixture command.')
        self.settle()
        self.send('\r')

    def close(self):
        try:
            os.killpg(self.pid, signal.SIGTERM)
            deadline = time.monotonic() + 5
            while time.monotonic() < deadline:
                if os.waitpid(self.pid, os.WNOHANG)[0]:
                    return
                time.sleep(0.05)
            os.killpg(self.pid, signal.SIGKILL)
            os.waitpid(self.pid, 0)
        except ProcessLookupError:
            pass
        finally:
            os.close(self.fd)


def terminal_checks(executable, env, provider, workspace, orca):
    def head():
        result = subprocess.run(['git', '-C', str(workspace), 'rev-parse', '--verify', 'HEAD'], capture_output=True, text=True, timeout=10)
        return result.stdout.strip() if result.returncode == 0 else None

    def prompt(terminal, before):
        text = terminal.wait("Press enter to confirm", provider)
        assert "Would you like to run" in text, 'not a command approval'
        assert "don't ask" not in text.lower() and "for this session" not in text.lower(), 'persistent approval choice exposed'
        assert head() == before, 'command changed history before approval'

    command = "git commit --allow-empty -m terminal-fixture"
    provider.workspace, provider.command = workspace, 'touch terminal-local-work'
    terminal = Terminal(executable, env, workspace, orca)
    try:
        terminal.wait('Fixture complete.', provider)
        assert (workspace / 'terminal-local-work').exists(), 'terminal local command did not run'
        assert 'Would you like to run' not in terminal.text(), 'local command prompted'
        terminal.buffer = ''
        provider.command = command
        terminal.submit()
        prompt(terminal, None)
        terminal.buffer = ''
        terminal.send('\x1b')
        terminal.wait('interrupted', provider)
        assert head() is None, 'declined terminal command ran'
    finally:
        terminal.close()

    provider.command = command
    terminal = Terminal(executable, env, workspace, orca)
    try:
        for index, protected in enumerate([command, command, 'git commit --amend --allow-empty -m amended', 'git push', 'git push']):
            before = head()
            if index:
                terminal.buffer = ''
                provider.command = protected
                terminal.submit()
            prompt(terminal, before)
            terminal.buffer = ''
            terminal.settle()
            terminal.send('y')
            terminal.wait('Fixture complete.', provider)
            if index < 2:
                assert run(['git', '-C', str(workspace), 'rev-list', '--count', 'HEAD']) == str(index + 1), 'approved commit missing'
            elif index == 2:
                assert head() != before, 'approved amend missing'
            else:
                assert head() == before, 'no-remote push changed history'
        print('ok: terminal local work, denial, repeated commit/push and amend approvals', flush=True)
    finally:
        terminal.close()


def restricted_tool_check(app, provider, workspace):
    started = app.request('thread/start', {'cwd': str(workspace), 'sandbox': 'read-only'})
    assert started['sandbox']['type'] == 'readOnly', 'read-only sandbox was not applied'
    proof = 'read-only fixture ' + uuid.uuid4().hex
    (workspace / 'read-only.txt').write_text(proof + '\n')
    result = app.turn(provider, started['thread']['id'], workspace, 'cat read-only.txt')
    assert result is not None, 'read-only command did not report completion'
    assert result['status'] == 'completed' and result['exitCode'] == 0, 'read-only command failed: ' + repr(result)
    assert (result.get('aggregatedOutput') or '').strip() == proof, 'read-only command did not read fixture'
    marker = workspace / ('read-only-write-' + uuid.uuid4().hex)
    result = app.request('command/exec', {
        'command': ['touch', str(marker)], 'cwd': str(workspace), 'sandboxPolicy': started['sandbox'],
    })
    assert result['exitCode'] != 0, 'read-only write was not denied: ' + repr(result)
    assert any(error in result['stderr'] for error in ('Read-only file system', 'Permission denied')), \
        'read-only write failed outside the filesystem check: ' + repr(result)
    assert not marker.exists(), 'read-only command wrote to the workspace'
    print('ok: native Codex read-only tool read succeeded and write was denied for ' + workspace.name, flush=True)


def observe_turn(app, provider, thread, workspace, command, decision):
    """Run one command, answer every approval request with decision, and report the outcome."""
    provider.workspace, provider.command = workspace, command
    app.request('turn/start', {'threadId': thread, 'input': [{'type': 'text', 'text': 'Run the fixture command.'}]})
    approvals, result = 0, None
    while True:
        frame = app.read()
        method = frame.get('method', '')
        if method == 'item/commandExecution/requestApproval':
            approvals += 1
            app.send({'id': frame['id'], 'result': {'decision': decision}})
        elif method == 'item/completed' and frame['params']['item']['type'] == 'commandExecution':
            result = frame['params']['item']
        elif method == 'turn/completed':
            assert not provider.failure, provider.failure
            return approvals, result


def sudo_checks(app, provider, workspace):
    """DEV_SUDO=prompt: direct escalation asks; compound forms ask or are blocked, never run."""
    thread = app.request('thread/start', {'cwd': str(workspace)})['thread']['id']
    cases = [
        ('direct', 'sudo -n touch {m}', True),
        # Codex rules match only plain command sequences, so the managed hook refuses redirects.
        ('redirect', 'sudo -n touch {m} > /dev/null', False),
        ('pipe', 'sudo -n touch {m} | cat', True),
        ('and-list', 'true && sudo -n touch {m}', True),
        ('if', 'if sudo -n touch {m}; then true; fi', False),
        ('reserved', '{{ true; sudo -n touch {m}; }}', False),
        ('assignment', 'x=1; sudo -n touch {m}', False),
        ('substitution', 'echo "$(sudo -n touch {m})"', False),
        ('path', '/usr/bin/sudo -n touch {m}', False),
        ('leading-redirect', '</dev/null sudo -n touch {m}', False),
        ('stdin-shell', "echo 'sudo -n touch {m}' | bash", False),
        # Codex runs a command with a glob without asking, so the hook refuses it.
        ('glob', 'ls -d /t* && sudo -n touch {m}', False),
        ('quoted', "sudo -n touch {m} 'quoted text'", True),
        # Every unquoted character and concatenation the hook accepts as a plain Codex word.
        ('word-grammar', 'sudo -n touch {m} a"b" --k=\'v\' user@h 50% a:b,c+d', True),
    ]
    for name, template, direct in cases:
        marker = workspace / ('sudo-' + name)
        approvals, result = observe_turn(app, provider, thread, workspace, template.format(m=marker), 'decline')
        outcome = {'case': name, 'approvals': approvals, 'ran': marker.exists(),
                   'status': result and result.get('status'), 'exitCode': result and result.get('exitCode')}
        print('codex-sudo: ' + json.dumps(outcome), flush=True)
        assert not marker.exists(), 'declined or blocked sudo ran: ' + name
        if direct:
            assert approvals == 1, 'direct sudo did not ask for approval: ' + name
    marker = workspace / 'sudo-accepted'
    approvals, result = observe_turn(app, provider, thread, workspace, f'sudo -n touch {marker}', 'accept')
    assert approvals == 1 and marker.exists(), 'approved sudo did not run: ' + repr(result)
    print('ok: native Codex sudo prompts asked, declined compound forms did not run, approval ran', flush=True)


def sudo_probe(app, provider, workspace):
    """Record what Codex does natively, without the managed hook, on forms the hook refuses."""
    thread = app.request('thread/start', {'cwd': str(workspace)})['thread']['id']
    cases = [
        ('direct', 'sudo -n touch {m}'),
        ('reserved-if', 'if true; then sudo -n touch {m}; fi'),
        ('reserved-brace', '{{ true; sudo -n touch {m}; }}'),
        ('assignment-list', 'x=1; sudo -n touch {m}'),
        ('assignment-prefix', 'x=1 sudo -n touch {m}'),
        ('glob', 'ls -d /t* && sudo -n touch {m}'),
        ('tilde', 'cd ~ && sudo -n touch {m}'),
        ('quoted', "sudo -n touch {m} 'quoted text'"),
        ('concat-double', 'sudo -n touch {m} a"b"'),
        ('concat-single', "sudo -n touch {m} --k='v'"),
        ('punctuation', 'sudo -n touch {m} --k=v user@h 50% a:b,c+d'),
    ]
    outcomes = {}
    for name, template in cases:
        marker = workspace / ('probe-' + name)
        approvals, result = observe_turn(app, provider, thread, workspace, template.format(m=marker), 'decline')
        outcomes[name] = {'approvals': approvals, 'ran': marker.exists(),
                          'status': result and result.get('status')}
        print('codex-sudo-probe: ' + json.dumps(dict(case=name, **outcomes[name])), flush=True)
    # The control shows that the native prompt rules were active for this probe.
    assert outcomes['direct'] == {'approvals': 1, 'ran': False, 'status': 'declined'}, outcomes['direct']
    print('ok: native Codex sudo probe recorded without the managed hook', flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('workspace', nargs=2, type=Path)
    parser.add_argument('--terminal', action='store_true')
    parser.add_argument('--orca', action='store_true')
    parser.add_argument('--managed-relay', action='store_true')
    parser.add_argument('--codex', default='codex')
    parser.add_argument('--template', type=Path, default=Path('/home/dev/.codex/config.toml'))
    parser.add_argument('--home-rules', type=Path)
    parser.add_argument('--sudo', action='store_true', help='check DEV_SUDO=prompt only')
    parser.add_argument('--sudo-probe', action='store_true',
                        help='record native Codex sudo prompts while the managed hook is stubbed')
    args = parser.parse_args()
    executable = shutil.which(args.codex)
    assert executable, 'native Codex unavailable'
    with tempfile.TemporaryDirectory(prefix='subyard-codex-approval-', dir=args.workspace[0]) as temporary:
        root = Path(temporary).resolve()
        home = root / 'home'
        home.mkdir()
        codex_home = home / '.codex'
        codex_home.mkdir()
        template = args.template.read_text()
        provider = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Provider)
        provider.command, provider.failure = None, None
        threading.Thread(target=provider.serve_forever, daemon=True).start()
        # The template supplies the same policy as VS Code Custom; only model transport is synthetic.
        # Runtime-owned tables can follow the template's root settings; use CLI model overrides
        # so fixture keys cannot accidentally become members of the last TOML table.
        (codex_home / 'config.toml').write_text(template + f'\n[model_providers.fixture]\nname = "Fixture"\nbase_url = "http://127.0.0.1:{provider.server_port}/v1"\nwire_api = "responses"\nrequires_openai_auth = false\nrequest_max_retries = 0\nstream_max_retries = 0\n')
        if args.home_rules:
            (codex_home / 'rules').mkdir()
            shutil.copyfile(args.home_rules, codex_home / 'rules/repo.rules')
        env = {'HOME': str(home), 'CODEX_HOME': str(codex_home), 'PATH': os.environ['PATH'], 'LANG': 'C.UTF-8'}
        if args.managed_relay:
            env['ORCA_AGENT_SESSION_SPAWN_TOKEN'] = 'subyard-fixture'
        if args.managed_relay or args.orca:
            # The launcher runs the Codex in its HOME's ~/.local/bin: the developer's own.
            (home / '.local/bin').mkdir(parents=True, exist_ok=True)
            (home / '.local/bin/codex').symlink_to(os.path.realpath(shutil.which('codex')))
        try:
            for base in map(Path.resolve, args.workspace):
                assert base.is_dir(), 'missing fixture workspace'
                workspace = base / ('codex-managed-relay' if args.managed_relay else 'codex-orca' if args.orca else 'codex-terminal' if args.terminal else 'codex-appserver')
                workspace.mkdir()
                assert not (workspace / '.git').exists(), 'refusing existing Git metadata'
                run(['git', 'init', '-q', str(workspace)])
                run(['git', '-C', str(workspace), 'config', 'user.name', 'Fixture'])
                run(['git', '-C', str(workspace), 'config', 'user.email', 'fixture@example.invalid'])
                with (codex_home / 'config.toml').open('a') as config:
                    config.write('\n[projects.' + json.dumps(str(workspace)) + ']\ntrust_level = "trusted"\n')
                if args.terminal or args.orca:
                    terminal_checks(executable, env, provider, workspace, args.orca)
                    continue
                if args.sudo or args.sudo_probe:
                    app = App([executable, *FIXTURE_CONFIG, 'app-server'], env, workspace)
                    try:
                        (sudo_probe if args.sudo_probe else sudo_checks)(app, provider, workspace)
                    finally:
                        app.close()
                    break
                app = App([executable, *FIXTURE_CONFIG, 'app-server'], env, workspace)
                try:
                    started = app.request('thread/start', {'cwd': str(workspace)})
                    assert started['modelProvider'] == 'fixture', 'fixture model provider was not selected'
                    assert started['approvalPolicy'] == 'on-request', 'effective approval policy drift'
                    assert started['approvalsReviewer'] == 'user', 'effective reviewer drift'
                    assert started['sandbox']['type'] == 'dangerFullAccess', 'yard sandbox drift'
                    if not args.home_rules:
                        requirements = app.request('configRequirements/read', {})['requirements']
                        assert requirements['allowedApprovalPolicies'] == ['on-request'], 'managed policy was not loaded'
                    thread = started['thread']['id']
                    marker = workspace / 'local-work'
                    app.turn(provider, thread, workspace, 'touch local-work')
                    assert marker.exists(), 'local command did not run'
                    def no_commit():
                        result = subprocess.run(['git', '-C', str(workspace), 'rev-parse', '--verify', 'HEAD'], capture_output=True, timeout=10)
                        assert result.returncode != 0, 'commit ran before approval'
                    command = 'git commit --allow-empty -m fixture'
                    if args.managed_relay:
                        for unsafe in ('acceptForSession', {'acceptWithExecpolicyAmendment': {
                                'execpolicy_amendment': ['git', 'commit']}}):
                            app.turn(provider, thread, workspace, command, unsafe, no_commit,
                                     allow_interrupted=True)
                            no_commit()
                        print('ok: native managed relay refused session and permanent rule approval', flush=True)
                    refusal = 'cancel' if args.managed_relay else 'decline'
                    app.turn(provider, thread, workspace, command, refusal, no_commit,
                             allow_interrupted=args.managed_relay)
                    no_commit()
                    app.turn(provider, thread, workspace, command, 'accept', no_commit)
                    first = run(['git', '-C', str(workspace), 'rev-parse', 'HEAD'])
                    def same_commit():
                        assert run(['git', '-C', str(workspace), 'rev-parse', 'HEAD']) == first, 'history changed before approval'
                    app.turn(provider, thread, workspace, command, 'accept', same_commit)
                    assert run(['git', '-C', str(workspace), 'rev-list', '--count', 'HEAD']) == '2'
                    first = run(['git', '-C', str(workspace), 'rev-parse', 'HEAD'])
                    app.turn(provider, thread, workspace, 'git commit --amend --allow-empty -m amended', refusal, same_commit,
                             allow_interrupted=args.managed_relay)
                    same_commit()
                    # No remote is configured: push approval must precede even the failing Git command.
                    for _ in range(2):
                        app.turn(provider, thread, workspace, 'git push', refusal, same_commit,
                                 allow_interrupted=args.managed_relay)
                    if not args.home_rules and not args.managed_relay:
                        for overrides in ({'approvalPolicy': 'never'}, {'approvalsReviewer': 'auto_review'}):
                            app.request('turn/start', {'threadId': thread, **overrides, 'input': [{'type': 'text', 'text': 'Unsafe policy fixture.'}]}, reject=True)
                        restricted_tool_check(app, provider, workspace)
                    print('ok: local work, deny, repeated commit/push prompts and amend for ' + workspace.name, flush=True)
                finally:
                    app.close()
            if args.sudo or args.sudo_probe:
                return
            # Keep the managed-only Git checks above independent of home rules.
            # A fresh process then checks the delivered local-cleanup allow rule.
            (codex_home / 'rules').mkdir(exist_ok=True)
            shutil.copyfile(args.home_rules or args.template.parent / 'rules/repo.rules',
                            codex_home / 'rules/repo.rules')
            cleanup = workspace / '.build/fixture-hardening'
            cleanup.mkdir(parents=True)
            (cleanup / 'owned').touch()
            app = App([executable, *FIXTURE_CONFIG, 'app-server'], env, workspace)
            try:
                thread = app.request('thread/start', {'cwd': str(workspace)})['thread']['id']
                app.turn(provider, thread, workspace, 'rm -rf -- .build/fixture-hardening')
                assert not cleanup.exists(), 'local cleanup did not run'
                app.turn(provider, thread, workspace, 'git push', 'cancel',
                         allow_interrupted=True)
                print('ok: home rules allow local cleanup and retain Git approval', flush=True)
            finally:
                app.close()
        finally:
            provider.shutdown()
            provider.server_close()
    print('ok: codex-permissions complete', flush=True)


if __name__ == '__main__':
    main()
