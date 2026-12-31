#!/usr/bin/env python3
"""In `yard shell`: a killed native Claude or Codex, run against a synthetic model, leaves nothing behind,
and `/clear` in Claude ends what left its process tree but not its own background task."""
import contextlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import pty
import select
import signal
import subprocess
import sys
import tempfile
import termios
import threading
import time

OWNER = '/usr/local/share/subyard/skills/subyard-cleanup/agent-processes.py'
BIN = Path.home() / '.local/bin'
COMMAND = 'setsid sleep 600 & echo $! > left; sleep 300'
BACKGROUND = '(setsid sleep 600 & echo $! > left); echo $$ > task; exec sleep 600'


class Model(BaseHTTPRequestHandler):
    """Asks for one shell command, which outlasts the check, or for a background task and nothing more."""
    def log_message(self, *_):
        pass

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers['Content-Length'])) or '{}')
        names = [tool.get('name') for tool in body.get('tools') or []]
        if self.path.endswith('/responses'):
            name = next(name for name in ('exec_command', 'shell_command') if name in names)
            argument = {'exec_command': 'cmd', 'shell_command': 'command'}[name]
            item = {'type': 'function_call', 'id': 'fc_1', 'call_id': 'call_1', 'name': name,
                    'arguments': json.dumps({argument: COMMAND})}
            events = [('response.created', {'response': {'id': 'r1'}}),
                      ('response.output_item.done', {'output_index': 0, 'item': item}),
                      ('response.completed', {'response': {'id': 'r1', 'status': 'completed', 'output': [item],
                                                           'usage': {'input_tokens': 1, 'output_tokens': 1, 'total_tokens': 2}}})]
        elif 'Bash' in names:
            message = {'id': 'm1', 'type': 'message', 'role': 'assistant', 'model': body['model'], 'content': [],
                       'stop_reason': None, 'stop_sequence': None, 'usage': {'input_tokens': 1, 'output_tokens': 1}}
            messages, stop = json.dumps(body['messages']), 'tool_use'
            block = {'type': 'tool_use', 'id': 'toolu_1', 'name': 'Bash', 'input': {}}
            background = 'background fixture' in messages
            delta = {'type': 'input_json_delta', 'partial_json': json.dumps(
                {'command': BACKGROUND if background else COMMAND, 'description': 'fixture', 'run_in_background': background})}
            if 'tool_result' in messages:
                block, delta, stop = {'type': 'text', 'text': ''}, {'type': 'text_delta', 'text': 'done'}, 'end_turn'
            events = [('message_start', {'message': message}),
                      ('content_block_start', {'index': 0, 'content_block': block}),
                      ('content_block_delta', {'index': 0, 'delta': delta}), ('content_block_stop', {'index': 0}),
                      ('message_delta', {'delta': {'stop_reason': stop, 'stop_sequence': None}, 'usage': {'output_tokens': 1}}),
                      ('message_stop', {})]
        else:
            self.send_error(404)
            return
        self.send_response(200)
        self.send_header('Content-Type', 'text/event-stream')
        self.end_headers()
        for name, data in events:
            self.wfile.write(f"event: {name}\ndata: {json.dumps({'type': name, **data})}\n\n".encode())


def started(path, agent):
    deadline = time.monotonic() + 90
    while not path.exists() or not path.read_text().strip():
        assert agent.poll() is None and time.monotonic() < deadline, f'the agent did not start {path.name}'
        time.sleep(.1)
    return os.pidfd_open(int(path.read_text()))


def ended(process, seconds=0):
    return bool(select.select([process], [], [], seconds)[0])


def claude_environment(home, port):
    return {'HOME': home, 'PATH': '/usr/bin:/bin', 'TERM': 'xterm-256color', 'ANTHROPIC_BASE_URL': f'http://127.0.0.1:{port}',
            'ANTHROPIC_AUTH_TOKEN': 'synthetic', 'CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC': '1'}


def check_clear(port):
    with tempfile.TemporaryDirectory(prefix='agent-processes-yard-', ignore_cleanup_errors=True) as name:
        home = Path(name)
        (home / '.claude.json').write_text(json.dumps({'hasCompletedOnboarding': True, 'projects': {
            name: {'hasTrustDialogAccepted': True, 'hasCompletedProjectOnboarding': True}}}))
        screen, terminal = pty.openpty()
        termios.tcsetwinsize(terminal, (40, 120))
        # The auto mode would ask the synthetic model for its safety check.
        agent = subprocess.Popen([BIN / 'claude', 'run the background fixture', '--permission-mode', 'default', '--allowedTools', 'Bash'],
                                 cwd=home, env=claude_environment(name, port), stdin=terminal, stdout=terminal, stderr=terminal,
                                 start_new_session=True)

        def drain():
            with contextlib.suppress(OSError):
                while os.read(screen, 65536):
                    pass
        threading.Thread(target=drain, daemon=True).start()
        try:
            left, task = started(home / 'left', agent), started(home / 'task', agent)
            assert not ended(left) and not ended(task), 'the fixture ended before /clear'
            for _ in range(10):  # the client may still be busy with its turn
                os.write(screen, b'/clear')
                time.sleep(.5)
                os.write(screen, b'\r')
                if ended(left, 3):
                    break
            else:
                raise AssertionError('/clear ended nothing')
            while subprocess.run(['pgrep', '-f', f'clear subyard-agent-{agent.pid}-'], stdout=subprocess.DEVNULL).returncode == 0:
                time.sleep(.1)
            assert not ended(task) and agent.poll() is None, '/clear ended a background task of Claude'
            agent.kill()
            assert ended(task, 15), 'the background task survived a killed claude'
        finally:
            agent.kill()
            agent.wait()
    print('ok: /clear kept the background task of claude and ended the rest')


def check(client, port):
    # A home of its own keeps the developer's settings and sign-in out of the check.
    with tempfile.TemporaryDirectory(prefix='agent-processes-yard-', ignore_cleanup_errors=True) as name:
        home = Path(name)
        environment = claude_environment(name, port)
        if client == 'claude':
            arguments = ['-p', 'run the fixture', '--allowedTools', 'Bash']
        else:
            (home / 'config.toml').write_text(
                'model = "fixture"\nmodel_provider = "fixture"\nsandbox_mode = "danger-full-access"\n'
                f'[model_providers.fixture]\nname = "fixture"\nbase_url = "http://127.0.0.1:{port}/v1"\nwire_api = "responses"\n')
            environment['CODEX_HOME'] = name
            arguments = ['exec', '--skip-git-repo-check', 'run the fixture']
        agent = subprocess.Popen([BIN / client, *arguments], cwd=home, env=environment, stdin=subprocess.DEVNULL)
        try:
            left = started(home / 'left', agent)
            status = subprocess.run(['/usr/bin/python3', '-IS', OWNER, 'status'], check=True, capture_output=True, text=True).stdout
            # The line ends here only when the session has its memory limit.
            assert f'agent {agent.pid}: owned; what it leaves ends with it\n' in status, status
            assert not ended(left), 'the detached process ended before its agent'
            agent.kill()
            if not ended(left, 15):
                signal.pidfd_send_signal(left, signal.SIGKILL)
                raise AssertionError(f'a detached process survived {client}')
        finally:
            agent.kill()
            agent.wait()
    print(f'ok: a killed {client} left nothing in a yard shell')


def main():
    group = '/sys/fs/cgroup' + Path('/proc/self/cgroup').read_text().strip().partition('::')[2]
    assert not os.access(f'{group}/cgroup.procs', os.W_OK), f'expected a cgroup of root, not {group}'
    server = ThreadingHTTPServer(('127.0.0.1', 0), Model)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    for client in sys.argv[1:]:
        check(client, server.server_port)
    if 'claude' in sys.argv[1:]:
        check_clear(server.server_port)


main()
