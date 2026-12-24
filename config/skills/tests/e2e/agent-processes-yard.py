#!/usr/bin/env python3
"""In `yard shell`: a killed native Claude or Codex, run against a synthetic model, leaves nothing behind."""
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import select
import signal
import subprocess
import sys
import tempfile
import threading
import time

OWNER = '/usr/local/share/subyard/skills/subyard-cleanup/agent-processes.py'
BIN = Path.home() / '.local/bin'
COMMAND = 'setsid sleep 600 & echo $! > left; sleep 300'


class Model(BaseHTTPRequestHandler):
    """Asks for one shell command, which outlasts the check."""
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
            tool = {'type': 'tool_use', 'id': 'toolu_1', 'name': 'Bash', 'input': {}}
            delta = {'type': 'input_json_delta', 'partial_json': json.dumps({'command': COMMAND, 'description': 'fixture'})}
            events = [('message_start', {'message': message}),
                      ('content_block_start', {'index': 0, 'content_block': tool}),
                      ('content_block_delta', {'index': 0, 'delta': delta}), ('content_block_stop', {'index': 0}),
                      ('message_delta', {'delta': {'stop_reason': 'tool_use', 'stop_sequence': None}, 'usage': {'output_tokens': 1}}),
                      ('message_stop', {})]
        else:
            self.send_error(404)
            return
        self.send_response(200)
        self.send_header('Content-Type', 'text/event-stream')
        self.end_headers()
        for name, data in events:
            self.wfile.write(f"event: {name}\ndata: {json.dumps({'type': name, **data})}\n\n".encode())


def check(client, port):
    # A home of its own keeps the developer's settings and sign-in out of the check.
    with tempfile.TemporaryDirectory(prefix='agent-processes-yard-', ignore_cleanup_errors=True) as name:
        home = Path(name)
        environment = {'HOME': name, 'PATH': '/usr/bin:/bin', 'TERM': 'dumb'}
        if client == 'claude':
            environment |= {'ANTHROPIC_BASE_URL': f'http://127.0.0.1:{port}', 'ANTHROPIC_AUTH_TOKEN': 'synthetic',
                            'CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC': '1'}
            arguments = ['-p', 'run the fixture', '--allowedTools', 'Bash']
        else:
            (home / 'config.toml').write_text(
                'model = "fixture"\nmodel_provider = "fixture"\nsandbox_mode = "danger-full-access"\n'
                f'[model_providers.fixture]\nname = "fixture"\nbase_url = "http://127.0.0.1:{port}/v1"\nwire_api = "responses"\n')
            environment['CODEX_HOME'] = name
            arguments = ['exec', '--skip-git-repo-check', 'run the fixture']
        agent = subprocess.Popen([BIN / client, *arguments], cwd=home, env=environment, stdin=subprocess.DEVNULL)
        try:
            deadline = time.monotonic() + 90
            while not (home / 'left').exists() or not (home / 'left').read_text().strip():
                assert agent.poll() is None and time.monotonic() < deadline, f'{client} did not run the command'
                time.sleep(.1)
            left = os.pidfd_open(int((home / 'left').read_text()))
            status = subprocess.run(['/usr/bin/python3', '-IS', OWNER, 'status'], check=True, capture_output=True, text=True).stdout
            assert f'agent {agent.pid}: owned' in status, status
            assert not select.select([left], [], [], 0)[0], 'the detached process ended before its agent'
            agent.kill()
            if not select.select([left], [], [], 15)[0]:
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


main()
