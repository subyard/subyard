#!/usr/bin/env python3
"""Host-free bridge checks with native-shaped fake stdio agents."""

from datetime import UTC, datetime
import fcntl
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import signal
import sys
import tempfile
import time
import unittest
from unittest.mock import patch


BRIDGE = Path(__file__).resolve().parents[1] / 'core/subyard-agent-bridge/bridge.py'
CREDENTIAL_HEADERS = ('Authorization: Basic synthetic-basic-value\n'
                      'Cookie: session=synthetic-cookie\n'
                      'Set-Cookie: id=synthetic-set-cookie; HttpOnly\n'
                      'Authorization = Basic Zml4dHVyZTphdXRo\n'
                      'Proxy-Authorization = Basic Zml4dHVyZTpwcm94eQ==\n'
                      'Visible line after headers.')
ESCAPED_PASSWORD = json.dumps({'password': 'prefix" with synthetic escaped suffix'})
SCOPE_FIXTURE = r'''#!/usr/bin/env python3
import os
from pathlib import Path
import signal
import sys
import time

scopes = Path(__file__).parent.parent / 'scopes'
args = sys.argv[1:]
if (scopes / 'offline').exists():
    sys.exit(1)

if Path(__file__).name == 'systemd-run':
    unit = scopes / next(arg[7:] for arg in args if arg.startswith('--unit='))
    (scopes.parent / 'launch').write_text('\n'.join([os.environ['XDG_RUNTIME_DIR'], os.environ['DBUS_SESSION_BUS_ADDRESS'], *args]))
    gate = os.environ.get('BRIDGE_TEST_SCOPE_GATE')
    if gate:
        Path(gate + '.pid').write_text(str(os.getpid()))
        deadline = time.monotonic() + 8
        while not Path(gate).exists() and time.monotonic() < deadline:
            time.sleep(0.02)
    unit.write_text(str(os.getpid()))
    argv = args[args.index('--') + 1:]
    if os.environ.get('BRIDGE_TEST_RESULT_CRASH') or os.environ.get('BRIDGE_TEST_REPLY_GATE'):
        argv[1:1] = ['-B', '-c', """
import os, runpy, signal, sys, time
from pathlib import Path
main = runpy.run_path(sys.argv.pop(1))['main']
namespace = main.__globals__
save = namespace['save_state']
def crash(root, state):
    if state['status'] == 'done' and (point := os.environ.get('BRIDGE_TEST_RESULT_CRASH')):
        if point in ('after', 'suspend'):
            save(root, state)
        if point == 'suspend':
            os.kill(os.getpid(), signal.SIGSTOP)
            return
        os._exit(92)
    save(root, state)
namespace['save_state'] = crash
if gate := os.environ.get('BRIDGE_TEST_REPLY_GATE'):
    unlink = Path.unlink
    def pause_request_removal(path, *args, **kwargs):
        if path.suffix == '.json' and path.parent.name == 'approvals' and not args and not kwargs:
            Path(gate + '.held').touch()
            deadline = time.monotonic() + 6
            while not Path(gate).exists():
                assert time.monotonic() < deadline
                time.sleep(0.02)
        return unlink(path, *args, **kwargs)
    Path.unlink = pause_request_removal
main()
"""]
    os.execv(argv[0], argv)

unit = scopes / args[-1]
try:
    pid = int(unit.read_text())
except FileNotFoundError:
    pid = None
if 'show' in args:
    slow_probe = scopes / 'slow-probe'
    if slow_probe.exists():
        with slow_probe.open('a') as log:
            log.write(unit.name + '\n')
        time.sleep(2)
    print('LoadState=loaded\nActiveState=active\nControlGroup=/fixture' if pid else
          'LoadState=not-found\nActiveState=inactive\nControlGroup=')
    print('Result=' + ('oom-kill' if (scopes / 'oom').exists() else 'success'))
elif pid and not (scopes / 'busy').exists():
    unit.unlink(missing_ok=True)
    try:
        os.killpg(pid, signal.SIGKILL)
    except ProcessLookupError:
        pass

    def running():
        for stat in Path('/proc').glob('[0-9]*/stat'):
            try:
                fields = stat.read_text().rsplit(')', 1)[1].split()
            except (OSError, IndexError):
                continue
            if fields[0] != 'Z' and int(fields[2]) == pid:
                return True
        return False

    # Like systemctl stop, return once the scope's processes have exited and released their files.
    deadline = time.monotonic() + 5
    while '--no-block' not in args and running() and time.monotonic() < deadline:
        time.sleep(0.01)
'''
FAKE = r'''#!/usr/bin/env python3
import json
import os
from pathlib import Path
import select
import subprocess
import sys
import time

codex = Path(sys.argv[0]).name == 'codex'
if sys.argv[1:2] == ['queue']:
    log = Path(os.environ['BRIDGE_TEST_QUEUE_LOG'])
    message = sys.argv[sys.argv.index('--message') + 1]
    calls = [json.loads(line) for line in log.read_text().splitlines()] if log.exists() else []
    with log.open('a') as stream:
        stream.write(json.dumps(sys.argv[1:]) + '\n')
    if sum(call[-1] == message for call in calls) < int(os.environ.get('BRIDGE_TEST_QUEUE_FAILS', '0')):
        sys.exit('Error: fixture queue failure')
    sys.exit(0)
session = 'fixture-session'
resumed = any(arg == '--resume=' + session for arg in sys.argv)
scenario = ''
model_list_mode = os.environ.get('BRIDGE_TEST_MODEL_LIST')
model_list_count = 0
if marker := os.environ.get('BRIDGE_TEST_NOT_READING'):
    assert select.select([sys.stdin], [], [], 5)[0], 'assignment never reached stdin'
    Path(marker).write_text(str(os.getpid()))
    time.sleep(60)
    sys.exit(0)
if os.environ.get('BRIDGE_TEST_CAPTURE'):
    Path(os.environ['BRIDGE_TEST_CAPTURE']).write_text(json.dumps({
        'argv': sys.argv[1:], 'cwd': os.getcwd(),
        'env': {key: os.environ.get(key) for key in ('BRIDGE_TEST_VALUE', 'TMPDIR', 'PATH')},
        'otel': os.environ.get('OTEL_RESOURCE_ATTRIBUTES'),
        'compact': os.environ.get('CLAUDE_CODE_AUTO_COMPACT_WINDOW'),
        'sessions': [key for key in ('CLAUDE_CODE_SESSION_ID', 'CODEX_THREAD_ID') if key in os.environ]}))

def emit(message):
    if codex and 'method' in message and 'id' not in message:
        # Like app-server, name the thread (and turn) of every notification; sub-agent fixtures set their own.
        message['params'].setdefault('threadId', session)
        if message['method'] == 'turn/completed':
            message['params']['turn'].setdefault('id', 'fixture-turn')
    print(json.dumps(message), flush=True)

def subagents():
    sub = {'threadId': 'fixture-subagent', 'turnId': 'fixture-subagent-turn'}
    if codex:
        emit({'method': 'item/started', 'params': {**sub, 'item': {
            'id': 'sub-call', 'type': 'commandExecution', 'status': 'inProgress'}}})
        emit({'method': 'item/completed', 'params': {**sub, 'item': {
            'type': 'agentMessage', 'text': 'Sub-agent report.'}}})
        emit({'method': 'thread/tokenUsage/updated', 'params': {**sub, 'tokenUsage': {'last': {'totalTokens': 999}}}})
        emit({'method': 'error', 'params': {**sub, 'willRetry': False, 'error': {
            'codexErrorInfo': 'badRequest', 'message': 'Sub-agent request failed.'}}})
        for number, status in enumerate(('completed', 'interrupted', 'failed')):
            emit({'method': 'turn/completed', 'params': {'threadId': sub['threadId'], 'turn': {
                'id': f'fixture-subagent-turn-{number}', 'status': status}}})
        emit({'method': 'turn/completed', 'params': {'turn': {'id': 'stale-turn', 'status': 'interrupted'}}})
    else:
        emit({'type': 'assistant', 'parent_tool_use_id': 'toolu_fixture', 'message': {'content': [
            {'type': 'tool_use', 'name': 'Read'}, {'type': 'text', 'text': 'Sub-agent report.'}]}})
    finish('Main report.')

def finish(text):
    if codex:
        emit({'method': 'thread/tokenUsage/updated', 'params': {'tokenUsage': {
            'last': {'inputTokens': 3, 'outputTokens': 2, 'totalTokens': 5}}}})
        emit({'method': 'item/completed', 'params': {'item': {
            'type': 'agentMessage', 'text': text}}})
        emit({'method': 'turn/completed', 'params': {'turn': {'status': 'completed'}}})
    else:
        emit({'type': 'result', 'subtype': 'success', 'is_error': False, 'result': text, 'session_id': session,
              'usage': {'input_tokens': 3, 'output_tokens': 2,
                        'cache_creation': {'ephemeral_5m_input_tokens': 1}, 'example_flag': True}})

def say(text):
    if codex:
        emit({'method': 'item/completed', 'params': {'item': {'type': 'agentMessage', 'text': text}}})
    else:
        emit({'type': 'assistant', 'message': {'content': [{'type': 'text', 'text': text}]}})

def await_gate(suffix=''):
    gate = Path(os.environ['BRIDGE_TEST_HOLD_RESULT'] + suffix)
    deadline = time.monotonic() + 8
    while not gate.exists():
        assert time.monotonic() < deadline
        assert not select.select([sys.stdin], [], [], 0.02)[0], 'a follow-up arrived before the result'
    assert not select.select([sys.stdin], [], [], 0)[0], 'a follow-up arrived before the result'

def approval():
    if codex:
        method = 'item/commandExecution/requestApproval'
        params = {'threadId': session, 'turnId': 'fixture-turn', 'itemId': 'tool-call',
                  'startedAtMs': 123, 'reason': 'fixture-reason'}
        if scenario == 'file-approval':
            method = 'item/fileChange/requestApproval'
            params['grantRoot'] = None
            emit({'method': 'item/started', 'params': {'item': {
                'id': 'tool-call', 'type': 'fileChange', 'status': 'inProgress',
                'changes': [{'path': 'fixture.txt', 'kind': {'type': 'add'}, 'diff': '+fixture'}]}}})
        elif scenario == 'legacy-exec-approval':
            method = 'execCommandApproval'
            params = {'conversationId': session, 'callId': 'tool-call', 'approvalId': None,
                      'command': ['fixture-command', 'arg with spaces'], 'cwd': os.getcwd(),
                      'reason': 'fixture-reason', 'parsedCmd': []}
        elif scenario == 'legacy-patch-approval':
            method = 'applyPatchApproval'
            params = {'conversationId': session, 'callId': 'tool-call', 'grantRoot': None, 'reason': 'fixture-reason',
                      'fileChanges': {'/tmp/fixture.txt': {'type': 'add', 'content': 'fixture'}}}
        elif scenario == 'permissions-approval':
            method = 'item/permissions/requestApproval'
            params.update(cwd=os.getcwd(), environmentId=None, permissions={
                'network': {'enabled': True}, 'fileSystem': {'read': None, 'write': ['/tmp/fixture.txt']}})
            if os.environ.get('BRIDGE_TEST_PARTIAL_APPROVAL'):
                params['permissions']['fileSystem']['entries'] = [
                    {'access': 'read'}, {'access': 'read', 'path': None}]
        elif scenario in ('unsupported', 'mcp-elicitation'):
            marker = os.environ.get('BRIDGE_TEST_TOKEN', '')
            method = 'item/tool/requestUserInput'
            params = {'threadId': session, 'turnId': 'fixture-turn', 'itemId': 'tool-call',
                      'questions': [{'id': 'question', 'header': 'Fixture', 'question': 'Continue? ' + marker}],
                      'isBlocking': True, 'autoResolutionMs': None}
            if scenario == 'mcp-elicitation':
                method = 'mcpServer/elicitation/request'
                params = {'threadId': session, 'turnId': None, 'environmentId': None, 'serverName': 'fixture',
                          'mode': 'form', 'message': 'Continue? ' + marker, '_meta': None,
                          'requestedSchema': {'type': 'object', 'properties': {}}}
        else:
            params.update(kind='command', command='fixture-command', cwd=os.getcwd(), environmentId=None,
                          availableDecisions=['accept', 'acceptForSession', 'cancel'])
            if scenario == 'network-approval':
                params.update(command=None, cwd=None, availableDecisions=None,
                              networkApprovalContext={'host': 'example.test', 'protocol': 'https'},
                              reason='fixture-reason ' + os.environ['BRIDGE_TEST_TOKEN'])
                if field := os.environ.get('BRIDGE_TEST_OMIT_NETWORK_FIELD'):
                    params['networkApprovalContext'].pop(field)
            elif scenario == 'restricted-approval':
                params['availableDecisions'] = ['acceptForSession', 'cancel']
        request = {'id': 'approval-1', 'method': method, 'params': params}
    else:
        request = {'type': 'control_request', 'request_id': 'approval-1', 'request': {
            'subtype': 'unsupported' if scenario == 'unsupported' else 'can_use_tool',
            'tool_name': 'Bash', 'input': {'command': 'fixture-command'},
            'decision_reason': 'fixture-reason'}}
    emit(request)
    if scenario == 'duplicate':
        emit(request)


def fail_turn(error=None):
    if codex:
        emit({'method': 'turn/completed', 'params': {'turn': {
            'id': 'fixture-turn', 'status': 'failed', 'error': error}}})
    else:
        emit({'type': 'result', 'subtype': 'error_during_execution', 'is_error': True})


def begin(text):
    global scenario
    assert 'your parent agent, through a bridge' in text
    assert 'put your full report there' in text
    if os.environ.get('BRIDGE_TEST_PREAMBLE'):
        Path(os.environ['BRIDGE_TEST_PREAMBLE']).write_text(text.split('\n')[0])
    scenario = text.split('\n')[-1]
    if codex:
        emit({'method': 'item/started', 'params': {'item': {
            'id': 'tool-call', 'type': 'commandExecution', 'status': 'inProgress'}}})
    else:
        emit({'type': 'assistant', 'message': {'content': [{'type': 'tool_use', 'name': 'Bash'}]}})
    if scenario.endswith('-approval') or scenario in ('approval', 'pending', 'unsupported', 'mcp-elicitation', 'duplicate'):
        approval()
    elif scenario == 'eof':
        sys.exit(7)
    elif scenario == 'malformed':
        print('not json', flush=True)
    elif scenario == 'unknown-response':
        emit({'id': 'fixture-private-native-body', 'result': {}})
    elif scenario == 'result-error':
        fail_turn({'codexErrorInfo': 'modelNotFound', 'message': 'The model "fixture-unknown-model" does not exist.',
                   'additionalDetails': 'fixture-private-native-body'})
    elif scenario == 'notification-error':
        emit({'method': 'error', 'params': {'willRetry': False, 'error': {
            'codexErrorInfo': 'badRequest', 'message': 'Unassociated error.'}}})
        emit({'method': 'error', 'params': {'turnId': 'fixture-turn', 'willRetry': False, 'error': {
            'codexErrorInfo': 'badRequest', 'message': 'Invalid request for this model.',
            'additionalDetails': 'fixture-private-native-body'}}})
        fail_turn()
    elif scenario == 'raw-request-error':
        fail_turn({'codexErrorInfo': 'badRequest',
                   'message': 'Unexpected status 400: fixture-private-native-body'})
    elif scenario == 'subagents':
        subagents()
    elif scenario == 'chatty':
        for number in range(2000):
            emit({'method': 'item/started', 'params': {'threadId': 'fixture-subagent', 'turnId': 'fixture-subagent-turn',
                  'item': {'id': f'sub-call-{number}', 'type': 'commandExecution', 'status': 'inProgress'}}})
        finish('Main report.')
    elif scenario == 'report':
        say('The complete report.')
        if not codex:
            say('I sent the report to the parent.')
        finish('I sent the report to the parent.')
    elif scenario == 'credentials':
        say('Report text. Echoed value: ' + os.environ['BRIDGE_TEST_TOKEN'])
        say(os.environ['BRIDGE_TEST_HEADERS'])
        say(os.environ['BRIDGE_TEST_JSON'])
        finish('ghp_' + 'X' * 36)
    elif scenario == 'background':
        emit({'type': 'system', 'subtype': 'background_tasks_changed', 'session_id': session, 'tasks': [
            {'task_id': 'fixture-task', 'task_type': 'local_bash', 'description': 'Fixture background task'}]})
        Path('fixture-background-task').touch()
        finish('started:background')
    elif scenario == 'no-result':
        emit({'type': 'command_lifecycle', 'command_uuid': command, 'state': 'completed', 'session_id': session})
    elif scenario == 'large':
        assert text.split('\n')[-2] == 'x' * (1024 * 1024)
        finish('complete large frame')
    elif scenario == 'message':
        if not codex:
            await_gate()
            finish('first result')
    elif scenario != 'steer-race':
        finish(('resumed:' if resumed else 'started:') + scenario)


for line in sys.stdin:
    message = json.loads(line)
    if codex:
        method = message.get('method')
        if method == 'initialize':
            emit({'id': message['id'], 'result': {}})
        elif method == 'model/list':
            assert model_list_mode != 'forbidden', 'explicit model must skip discovery'
            model_list_count += 1
            cursor = message['params'].get('cursor')
            if model_list_mode == 'repeated-cursor':
                assert model_list_count <= 2, 'bridge requested a page after the cursor repeated'
            if cursor is None and (marker := os.environ.get('BRIDGE_TEST_MODEL_LIST_MARKER')):
                Path(marker).touch(exist_ok=False)
            if model_list_mode == 'error':
                emit({'id': message['id'], 'error': {'code': -32601, 'message': 'Method not found'}})
            elif model_list_mode == 'malformed' and cursor == 'next':
                emit({'id': message['id'], 'result': {'data': {}}})
            else:
                models = ['gpt-6.2-sol', 'gpt-6.10-sol', 'gpt-6.1-astra', 'gpt-6.2-luna']
                if cursor == 'next':
                    models = ['gpt-6.2-astra', 'gpt-6.9-sol', 'gpt-6.10-luna']
                entries = [{'model': model, 'hidden': False} for model in models]
                if model_list_mode == 'no-match':
                    entries = [{'model': 'gpt-99-astra', 'hidden': False}]
                entries.append({'model': 'gpt-99-sol', 'hidden': True})
                if model_list_mode == 'null-hidden':
                    entries.append({'model': 'gpt-99-sol', 'hidden': None})
                if model_list_mode == 'missing-hidden':
                    entries.append({'model': 'gpt-99-sol'})
                next_cursor = None if cursor and model_list_mode != 'repeated-cursor' else 'next'
                emit({'id': message['id'], 'result': {'data': entries, 'nextCursor': next_cursor}})
        elif method in ('thread/start', 'thread/resume'):
            resumed = method == 'thread/resume'
            if resumed:
                assert message['params']['threadId'] == session
                assert 'model' not in message['params']
            sandbox = 'dangerFullAccess'
            modes = {'read-only': 'readOnly', 'workspace-write': 'workspaceWrite',
                     'danger-full-access': 'dangerFullAccess'}
            for arg in sys.argv:
                if arg.startswith('sandbox_mode='):
                    sandbox = modes[json.loads(arg.split('=', 1)[1])]
            sandbox = os.environ.get('BRIDGE_TEST_EFFECTIVE_SANDBOX', sandbox)
            permissions = {'sandbox': {'type': sandbox}}
            if report := os.environ.get('BRIDGE_TEST_REVIEWER_REPORT'):
                permissions = json.loads(Path(report).read_text())
            model = message['params'].get('model', 'fixture-codex-default')
            if reported := os.environ.get('BRIDGE_TEST_REPORTED_MODEL'):
                if not resumed:
                    assert model == 'override'
                model = reported
            if marker := os.environ.get('BRIDGE_TEST_MODEL_LIST_MARKER'):
                if resumed:
                    model = Path(marker).read_text()
                else:
                    Path(marker).write_text(model)
            reply_session = session
            if resumed and (wrong_thread := os.environ.get('BRIDGE_TEST_WRONG_THREAD')):
                if Path(wrong_thread).exists():
                    reply_session, model = 'wrong-session', 'wrong-model'
            emit({'id': message['id'], 'result': {'thread': {'id': reply_session}, 'model': model, **permissions}})
        elif method == 'turn/start':
            if stamp := os.environ.get('BRIDGE_TEST_TURN_START'):
                Path(stamp).touch()
            text = message['params']['input'][0]['text']
            if text.split('\n')[-1] == 'rpc-error':
                emit({'id': message['id'], 'error': {
                    'code': -32602, 'message': 'Unsupported effort. Authorization: Bearer fixture-native-credential',
                    'data': 'fixture-private-native-body'}})
            else:
                emit({'id': message['id'], 'result': {'turn': {'id': 'fixture-turn'}}})
                if text.split('\n')[-1] == 'carryover':
                    assert resumed
                    finish('received:' + message['params']['input'][1]['text'])
                else:
                    begin(text)
        elif method == 'turn/steer':
            assert message['params']['expectedTurnId'] == 'fixture-turn'
            if scenario == 'steer-race':
                emit({'id': message['id'], 'error': {'code': -32602, 'message': 'turn id mismatch'}})
                finish('Original turn finished.')
            else:
                emit({'id': message['id'], 'result': {}})
                finish('message:' + message['params']['input'][0]['text'])
        elif method == 'turn/interrupt':
            emit({'id': message['id'], 'result': {}})
            emit({'method': 'turn/completed', 'params': {'turn': {'status': 'interrupted'}}})
        elif 'result' in message:
            assert message['id'] == 'approval-1'
            result = message['result']
            if scenario == 'permissions-approval':
                requested = {'network': {'enabled': True},
                             'fileSystem': {'read': None, 'write': ['/tmp/fixture.txt']}}
                assert result == {'permissions': result['permissions'], 'scope': 'turn'}
                assert result['permissions'] in ({}, requested)
                finish('allow' if result['permissions'] else 'deny')
            else:
                decisions = (('approved', {'denied': {'rejection': 'Operator denied this request.'}})
                             if scenario.startswith('legacy-') else ('accept', 'decline'))
                if result['decision'] == 'cancel':
                    emit({'method': 'turn/completed', 'params': {'turn': {'status': 'interrupted'}}})
                    continue
                assert result['decision'] in decisions, 'invalid or persistent permission response'
                allowed = result['decision'] == decisions[0]
                if scenario == 'approval' and not allowed:
                    emit({'method': 'item/completed', 'params': {'item': {
                        'id': 'tool-call', 'type': 'commandExecution', 'status': 'declined'}}})
                finish('allow' if allowed else 'deny')
    else:
        if message.get('type') == 'user':
            text = message['message']['content'][0]['text']
            command = message.get('uuid')
            lifecycle = {'type': 'command_lifecycle', 'command_uuid': command, 'session_id': session}
            emit({**lifecycle, 'state': 'queued'})
            if not scenario and Path('fixture-background-task').exists():
                # Like the CLI, a resumed session first ends a turn for the task the previous process left.
                Path('fixture-background-task').unlink()
                emit({'type': 'system', 'subtype': 'task_notification', 'task_id': 'fixture-task',
                      'status': 'stopped', 'session_id': session})
                emit({'type': 'result', 'subtype': 'success', 'is_error': False, 'result': '', 'session_id': session,
                      'usage': {'input_tokens': 0, 'output_tokens': 0}})
            emit({**lifecycle, 'state': 'started'})
            if scenario:
                if text == 'held follow-up':
                    Path(os.environ['BRIDGE_TEST_HOLD_RESULT'] + '.received').touch()
                    await_gate('.second')
                if text == 'failing follow-up':
                    fail_turn()
                else:
                    finish('message:' + text)
            else:
                assert '--permission-prompt-tool' in sys.argv
                assert sys.argv[sys.argv.index('--permission-prompt-tool') + 1] == 'stdio'
                emit({'type': 'system', 'subtype': 'init', 'session_id': session, 'model': 'fixture-effective'})
                begin(text)
        elif message.get('type') == 'control_response':
            response = message['response']['response']
            assert 'updatedPermissions' not in response
            if response['behavior'] == 'allow':
                assert response['updatedInput'] == {'command': 'fixture-command'}
            finish(response['behavior'])
        elif message.get('type') == 'control_request':
            assert message['request']['subtype'] == 'interrupt'
            finish('interrupted')

if scenario == 'pending' and os.environ.get('BRIDGE_TEST_DESCENDANT'):
    child = subprocess.Popen(['sleep', '60'], stdin=subprocess.DEVNULL,
                             stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, env={},
                             start_new_session=bool(os.environ.get('BRIDGE_TEST_NEW_SESSION')))
    Path(os.environ['BRIDGE_TEST_DESCENDANT']).write_text(str(child.pid))
'''

# A parent agent session: runs bridge commands as its children and stays alive until killed.
PARENT = r'''
import json, os, subprocess, sys
for line in sys.stdin:
    request = json.loads(line)
    env = {**os.environ, **request['env']}
    if 'CLAUDE_CODE_SESSION_ID' in env:
        env['CLAUDE_PID'] = str(os.getpid())
    result = subprocess.run(request['argv'], env=env, text=True, capture_output=True, stdin=subprocess.DEVNULL)
    print(json.dumps([result.returncode, result.stdout, result.stderr]), flush=True)
'''
# A Codex parent is recognized by its executable: report the fixture codex for the calling process,
# optionally as a shared server or with another start time (a reused PID).
CODEX_CLI = r'''
import os, runpy, sys
bridge, executable, start = sys.argv[1:4]
del sys.argv[1:4]
namespace = runpy.run_path(bridge)['main'].__globals__
parent, real_executable, real_identity = os.getppid(), namespace['process_executable'], namespace['process_identity']
namespace['process_executable'] = lambda pid: executable if pid == parent else real_executable(pid)
if start == 'server':
    real_arguments = namespace['process_arguments']
    namespace['process_arguments'] = lambda pid: [b'app-server'] if pid == parent else real_arguments(pid)
elif start:
    namespace['process_identity'] = lambda pid: start if pid == parent else real_identity(pid)
raise SystemExit(namespace['main']())
'''


def process_alive(pid):
    try:
        return (Path('/proc') / str(pid) / 'stat').read_text().rsplit(') ', 1)[1].split()[0] != 'Z'
    except (FileNotFoundError, ProcessLookupError):
        # A task reaped between open() and read() fails the read with ESRCH.
        return False


class Bridge(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix='subyard-agent-bridge-', dir='/tmp')
        self.root = Path(self.temp.name)
        self.bin = self.root / 'bin'
        self.bin.mkdir()
        for vendor in ('codex', 'claude'):
            path = self.bin / vendor
            path.write_text(FAKE)
            path.chmod(0o755)
        self.scopes = self.root / 'scopes'
        self.scopes.mkdir()
        for command in ('systemd-run', 'systemctl'):
            path = self.bin / command
            path.write_text(SCOPE_FIXTURE)
            path.chmod(0o755)
        self.env = {key: value for key, value in os.environ.items()
                    if key not in ('CLAUDE_PID', 'CLAUDE_CODE_SESSION_ID', 'CODEX_THREAD_ID')}
        self.env['PATH'] = str(self.bin) + os.pathsep + os.environ['PATH']
        self.env['BRIDGE_TEST_QUEUE_LOG'] = str(self.root / 'queue.jsonl')
        self.mask = -1
        self.workers = []
        self.addCleanup(self.cleanup)

    def cleanup(self):
        for root in self.workers:
            try:
                self.cli('stop', root, '--timeout', '1')
            except (OSError, AssertionError):
                pass
        self.temp.cleanup()

    def cli(self, command, root, *args, success=True):
        positional = ()
        if command in ('approve', 'deny'):
            positional, args = args[:1], args[1:]
        result = subprocess.run([sys.executable, str(BRIDGE), command, *positional, '--dir', str(root), *args],
                                env=self.env, text=True, capture_output=True, timeout=8, umask=self.mask)
        if success:
            self.assertEqual(result.returncode, 0, result.stderr)
        else:
            self.assertNotEqual(result.returncode, 0)
        return result

    def start(self, vendor, task, *args, preset=False, dirname=None):
        root = self.root / (dirname or str(len(self.workers)))
        root.mkdir(mode=0o700)
        root.chmod(0o700)
        (root / 'task.md').write_text(task)
        self.workers.append(root)
        model = [] if preset else ['--model', 'fixture', '--effort', 'low']
        self.cli('start', root, '--vendor', vendor, *model,
                 '--cwd', str(self.root), '--executable', str(self.bin / vendor), *args)
        return root

    def parent(self, vendor, session, start='', **env):
        """Return a command runner for a live fake parent session; its process is ``runner.process``."""
        process = subprocess.Popen([sys.executable, '-c', PARENT], stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                   text=True, env=self.env)
        self.addCleanup(lambda: (process.kill(), process.wait(), process.stdin.close(), process.stdout.close()))
        env['CLAUDE_CODE_SESSION_ID' if vendor == 'claude' else 'CODEX_THREAD_ID'] = session
        prefix = ([sys.executable, str(BRIDGE)] if vendor == 'claude' else
                  [sys.executable, '-c', CODEX_CLI, str(BRIDGE), str(self.bin / 'codex'), start])

        def run(command, root, *args):
            process.stdin.write(json.dumps({'argv': [*prefix, command, '--dir', *map(str, (root, *args))],
                                            'env': env}) + '\n')
            process.stdin.flush()
            code, stdout, stderr = json.loads(process.stdout.readline())
            self.assertEqual(code, 0, stderr)
            return stdout
        run.process = process
        return run

    def parent_start(self, parent, vendor, task, *args):
        root = self.root / str(len(self.workers))
        root.mkdir(mode=0o700)
        (root / 'task.md').write_text(task)
        self.workers.append(root)
        parent('start', root, '--vendor', vendor, '--model', 'fixture', '--effort', 'low',
               '--cwd', self.root, '--executable', self.bin / vendor, *args)
        return root

    def notices(self, root):
        path = root / 'notices.json'
        return json.loads(path.read_text()) if path.exists() else {}

    def start_message(self, vendor):
        gate = self.root / f'message-gate-{len(self.workers)}'
        root = self.start(vendor, 'message', '--env', f'BRIDGE_TEST_HOLD_RESULT={gate}')
        self.until(lambda: self.state(root).get('session_id'))
        return root, gate

    def until(self, condition):
        deadline = time.monotonic() + 6
        while time.monotonic() < deadline:
            result = condition()
            if result:
                return result
            time.sleep(0.02)
        self.fail('bounded fixture condition did not arrive')

    def state(self, root):
        return json.loads((root / 'state').read_text())

    def done(self, root, status='done'):
        self.until(lambda: self.state(root)['status'] not in ('running', 'launching'))
        state = self.state(root)
        self.assertEqual(state['status'], status, (root / 'events.jsonl').read_text())
        return Path(state['final_file']).read_text().strip() if status == 'done' else None

    def turn(self, root):
        return root / 'turns' / self.state(root)['generation']

    def result(self, root):
        return json.loads(Path(self.state(root)['result_file']).read_text())

    def approval(self, root, command='fixture-command'):
        names = self.until(lambda: self.state(root)['pending_approvals'])
        path = self.turn(root) / 'approvals' / (names[0] + '.json')
        request = json.loads(path.read_text())
        self.assertEqual(request['command'], command)
        self.assertEqual(request['reason'], 'fixture-reason')
        self.assertEqual(path.stat().st_mode & 0o777, 0o600)
        return path

    def reply(self, path, decision):
        temporary = path.with_suffix('.tmp')
        temporary.write_text(decision + '\n')
        temporary.replace(path.with_suffix('.reply'))

    def test_allow_deny_and_single_use_across_resume(self):
        for vendor in ('codex', 'claude'):
            with self.subTest(vendor=vendor):
                root = self.start(vendor, 'approval')
                first = self.approval(root)
                self.reply(first, 'allow')
                self.assertEqual(self.done(root), 'allow')
                self.assertEqual(list((self.turn(root) / 'approvals').iterdir()), [])
                self.assertEqual(self.state(root)['pending_approvals'], [])
                self.cli('resume', root)
                second = self.approval(root)
                self.assertNotEqual(first, second)
                self.assertNotEqual(first.parent, second.parent)
                self.reply(first, 'allow')
                self.assertEqual(self.cli('wait', root, '--timeout', '1', success=False).returncode, 2)
                self.assertEqual(self.state(root)['status'], 'running')
                self.reply(second, 'deny')
                self.assertEqual(self.done(root), 'deny')
                self.assertEqual(list((self.turn(root) / 'approvals').iterdir()), [])

    def test_pending_wait_and_interrupt(self):
        for vendor in ('codex', 'claude'):
            with self.subTest(vendor=vendor):
                root = self.start(vendor, 'pending')
                self.approval(root)
                result = self.cli('wait', root, '--timeout', '0.15', success=False)
                self.assertEqual(result.returncode, 2)
                state = json.loads(self.cli('status', root).stdout)
                self.assertEqual(state['status'], 'running')
                self.assertEqual(len(state['pending_approvals']), 1)
                self.assertIn('PENDING APPROVAL 000001:', result.stderr.splitlines()[0])
                if vendor == 'claude':
                    self.assertNotIn('cwd', state['approval_requests'][0])
                self.assertFalse('final_file' in self.state(root))
                self.cli('interrupt', root)
                self.done(root, 'interrupted')
                self.assertEqual(list((self.turn(root) / 'approvals').iterdir()), [])
                self.assertEqual(json.loads(self.cli('status', root).stdout)['approval_requests'], [])
                events = list(map(json.loads, self.cli('tail', root).stdout.splitlines()))
                event, = [event for event in events if event['type'] == 'approval']
                self.assertEqual(event['command'], 'fixture-command')
                canceled, = [event for event in events if event['type'] == 'approval_decision']
                self.assertEqual((canceled['id'], canceled['decision']), (event['id'], 'canceled'))
                (root / 'task.md').write_text('after-interrupt')
                self.cli('resume', root)
                self.assertEqual(self.done(root), 'resumed:after-interrupt')

    def test_message_resume_and_invalid_commands(self):
        help_text = self.cli('resume', self.root, '--help').stdout
        self.assertIn('finished or stopped', help_text)
        self.assertIn('resume --dir DIR --task FILE', help_text)
        for vendor in ('codex', 'claude'):
            with self.subTest(vendor=vendor):
                root, gate = self.start_message(vendor)
                refused = self.cli('resume', root, success=False)
                self.assertIn('resume requires a stopped worker with a session id', refused.stderr)
                duplicate = self.cli('start', root, '--vendor', vendor, '--cwd', str(self.root), success=False)
                self.assertIn('worker already exists', duplicate.stderr)
                receipt = self.cli('send', root, '--message', 'hello').stdout
                expected = ('Queued for the next available Claude turn.' if vendor == 'claude'
                            else 'Queued for steering the Codex turn.')
                self.assertEqual(receipt.splitlines(), [expected])
                gate.touch()
                self.assertEqual(self.done(root), 'first result\n\nmessage:hello' if vendor == 'claude' else 'message:hello')
                self.assertEqual(list((root / 'inbox').iterdir()), [])
                self.assert_send_refused(root)
                (root / 'task.md').write_text('next-task')
                self.cli('resume', root)
                self.assertEqual(self.done(root), 'resumed:next-task')
                self.assertEqual(self.state(root)['session_id'], 'fixture-session')

    def assert_send_refused(self, root):
        generation = self.state(root)['generation']
        result = self.cli('send', root, '--message', 'late', success=False)
        self.assertIn('finished or stopped', result.stderr)
        self.assertIn(f'resume --dir {root} --task FILE', result.stderr)
        self.assertEqual(self.state(root)['generation'], generation)
        self.assertFalse(list((root / 'inbox').iterdir()))

    def test_claude_followups_stay_queued_until_their_own_results(self):
        root, gate = self.start_message('claude')
        self.cli('send', root, '--message', 'held follow-up')
        self.cli('send', root, '--message', 'another follow-up')
        self.assertEqual(len(list((root / 'inbox').iterdir())), 2)
        gate.touch()
        self.until(gate.with_suffix('.received').exists)
        self.assertEqual(self.cli('wait', root, '--timeout', '0.1', success=False).returncode, 124)
        self.assertEqual(len(list((root / 'inbox').iterdir())), 2)
        gate.with_suffix('.second').touch()
        self.assertEqual(self.done(root), 'first result\n\nmessage:held follow-up\n\nmessage:another follow-up')
        self.assertEqual(list((root / 'inbox').iterdir()), [])
        self.assertEqual(self.result(root)['tokens'], {'input_tokens': 9, 'output_tokens': 6})

    def test_claude_resume_after_a_background_task_runs_the_new_task(self):
        root = self.start('claude', 'background')
        self.assertEqual(self.done(root), 'started:background')
        self.assertEqual(self.result(root)['background_tasks'], [
            {'task_id': 'fixture-task', 'task_type': 'local_bash', 'description': 'Fixture background task'}])
        (root / 'task.md').write_text('next-task')
        self.cli('resume', root)
        self.assertEqual(self.done(root), 'resumed:next-task')
        self.assertNotIn('background_tasks', self.result(root))
        # A started message that completes without a result fails instead of waiting.
        self.done(self.start('claude', 'no-result'), 'failed')

    def test_claude_retires_only_the_followup_that_returned_an_error(self):
        root, gate = self.start_message('claude')
        self.cli('send', root, '--message', 'failing follow-up')
        self.cli('send', root, '--message', 'next follow-up')
        gate.touch()
        self.done(root, 'failed')
        queued = list((root / 'inbox').glob('*.md'))
        self.assertEqual([path.read_text() for path in queued], ['next follow-up'])
        (root / 'task.md').write_text('recover')
        self.cli('resume', root)
        self.assertEqual(self.done(root), 'resumed:recover\n\nmessage:next follow-up')
        self.assertFalse(list((root / 'inbox').iterdir()))

    def test_claude_completion_waits_for_an_accepted_send_to_finish_enqueueing(self):
        held = self.root / 'enqueue-held'
        release = self.root / 'enqueue-release'
        root, gate = self.start_message('claude')
        script = """
import os
from pathlib import Path
import runpy
import sys
import time

bridge, held, release = sys.argv[1:4]
del sys.argv[1:4]
rename = os.replace
def pause(source, target):
    if target.parent.name == 'inbox':
        Path(held).touch()
        deadline = time.monotonic() + 6
        while not Path(release).exists():
            assert time.monotonic() < deadline
            time.sleep(0.02)
    rename(source, target)
os.replace = pause
runpy.run_path(bridge, run_name='__main__')
"""
        with subprocess.Popen([sys.executable, '-B', '-c', script, str(BRIDGE), str(held), str(release),
                               'send', '--dir', str(root), '--message', 'racing message'], env=self.env) as sender:
            try:
                self.until(held.exists)
                gate.touch()
                self.assertEqual(self.cli('wait', root, '--timeout', '0.3', success=False).returncode, 124)
            finally:
                release.touch()
            self.assertEqual(sender.wait(timeout=10), 0)
        self.assertEqual(self.done(root), 'first result\n\nmessage:racing message')
        self.assertEqual(list((root / 'inbox').iterdir()), [])

    def test_rejected_steer_preserves_worker_and_delivers_on_next_turn(self):
        root = self.start('codex', 'steer-race')
        self.until(lambda: self.state(root)['turn_id'])
        self.cli('send', root, '--message', 'racing message')
        self.assertEqual(self.done(root), 'Original turn finished.')
        self.assertEqual(len(list((root / 'inbox').iterdir())), 1)
        (root / 'task.md').write_text('carryover')
        self.cli('resume', root)
        self.assertEqual(self.done(root), 'received:racing message')
        self.assertEqual(self.state(root)['session_id'], 'fixture-session')
        self.assertEqual(list((root / 'inbox').iterdir()), [])

    def test_final_preserves_the_full_report_and_following_message(self):
        for vendor in ('codex', 'claude'):
            with self.subTest(vendor=vendor):
                root = self.start(vendor, 'report')
                self.assertEqual(self.done(root), 'The complete report.\n\nI sent the report to the parent.')

    def activity(self, root):
        return [json.loads(line) for line in (root / 'activity.log').read_text().splitlines()]

    def test_subagent_events_never_end_or_report_the_worker_turn(self):
        for vendor in ('codex', 'claude'):
            with self.subTest(vendor=vendor):
                root = self.start(vendor, 'subagents')
                self.assertEqual(self.done(root), 'Main report.')
                result = self.result(root)
                events = [json.loads(line) for line in (root / 'events.jsonl').read_text().splitlines()]
                self.assertEqual([event['text'] for event in events if event['type'] == 'message'], ['Main report.'])
                terminal, = [event for event in events if event['type'] == 'done']
                self.assertEqual(terminal['cause'], result['cause'])
                decisions = [entry.get('action') for entry in self.activity(root) if entry['event'] == 'decision']
                self.assertEqual(decisions[-1], 'publish')
                self.assertIn('ignore_subagent_message', decisions)
                if vendor == 'codex':
                    self.assertEqual(result['cause'], {'source': 'native', 'native_status': 'completed',
                                                       'thread_id': 'fixture-session', 'turn_id': 'fixture-turn'})
                    self.assertEqual(result['tokens'], {'last': {'inputTokens': 3, 'outputTokens': 2, 'totalTokens': 5}})
                    subagent = [(event['method'], event.get('native_status')) for event in events
                                if event['type'] == 'subagent' and event['thread_id'] == 'fixture-subagent']
                    self.assertEqual(subagent, [('error', None), ('turn/completed', 'completed'),
                                                ('turn/completed', 'interrupted'), ('turn/completed', 'failed')])
                    self.assertEqual(decisions.count('ignore_subagent_turn_end'), 3)
                    self.assertIn('ignore_stale_turn_end', decisions)
                    tool, = [event for event in events if event['type'] == 'tool' and 'thread_id' in event]
                    self.assertEqual(tool['thread_id'], 'fixture-subagent')
                else:
                    self.assertEqual(result['cause'], {'source': 'native', 'native_status': 'success',
                                                       'is_error': False, 'session_id': 'fixture-session'})
                    tool, = [event for event in events if event['type'] == 'tool' and 'parent_tool_use_id' in event]
                    self.assertEqual(tool['tool'], 'Read')
                status = json.loads(self.cli('status', root).stdout)
                self.assertEqual(status['activity_log'], str(root / 'activity.log'))

    def test_turn_end_cause_is_recorded(self):
        for vendor in ('codex', 'claude'):
            with self.subTest(vendor=vendor):
                closed = self.start(vendor, 'eof')
                self.done(closed, 'failed')
                self.assertEqual(self.result(closed)['cause'], {
                    'source': 'stream_closed', 'exit_code': 7, 'error': 'worker stream closed before completion'})
                for command in ('interrupt', 'stop'):
                    root = self.start(vendor, 'pending')
                    self.approval(root)
                    self.cli(command, root)
                    self.done(root, 'interrupted')
                    cause = {'source': 'interrupt_file', 'requested_by': command}
                    self.assertEqual(self.result(root)['cause'], cause)
                    terminal, = [event for event in map(json.loads, (root / 'events.jsonl').read_text().splitlines())
                                 if event['type'] == 'interrupted']
                    self.assertEqual(terminal['cause'], cause)
                failed = self.start(vendor, 'result-error')
                self.done(failed, 'failed')
                self.assertEqual(self.result(failed)['cause']['source'], 'native')

    def test_activity_log_is_bounded_and_omits_message_text(self):
        root = self.start('codex', 'secret-free task text\nchatty')
        self.assertEqual(self.done(root), 'Main report.')
        log, previous = root / 'activity.log', root / 'activity.log.1'
        for path in (log, previous):
            self.assertLessEqual(path.stat().st_size, 128 * 1024)
            self.assertEqual(path.stat().st_mode & 0o777, 0o600)
        text = log.read_text() + previous.read_text()
        self.assertNotIn('secret-free task text', text)
        self.assertNotIn('Main report.', text)
        self.assertNotIn('sub-call-0"', text)
        entries = self.activity(root)
        self.assertEqual((entries[-1]['event'], entries[-1]['action'], entries[-1]['status']),
                         ('decision', 'publish', 'done'))

    def test_event_messages_and_tail_redact_credentials(self):
        for vendor in ('codex', 'claude'):
            with self.subTest(vendor=vendor):
                root = self.start(vendor, 'credentials', '--env', 'BRIDGE_TEST_TOKEN=synthetic-env-value',
                                  '--env', 'BRIDGE_TEST_HEADERS=' + CREDENTIAL_HEADERS,
                                  '--env', 'BRIDGE_TEST_JSON=' + ESCAPED_PASSWORD)
                self.done(root)
                events = (root / 'events.jsonl').read_text()
                secrets = ('synthetic-env-value', 'ghp_' + 'X' * 36, 'synthetic-basic-value',
                           'synthetic-cookie', 'synthetic-set-cookie', 'synthetic escaped suffix',
                           'Zml4dHVyZTphdXRo', 'Zml4dHVyZTpwcm94eQ==')
                activity = (root / 'activity.log').read_text()
                for secret in secrets:
                    self.assertNotIn(secret, events)
                    self.assertNotIn(secret, activity)
                tail = self.cli('tail', root).stdout
                self.assertTrue(set(tail.splitlines()) <= set(events.splitlines()))
                self.assertIn('Report text. Echoed value: [redacted]', tail)
                expected = ('Authorization: [redacted]\nCookie: [redacted]\n'
                            'Set-Cookie: [redacted]\n'
                            'Authorization = [redacted]\nProxy-Authorization = [redacted]\n'
                            'Visible line after headers.')
                self.assertIn(expected, [json.loads(line)['text'] for line in events.splitlines()
                                         if json.loads(line)['type'] == 'message'])

    def test_invalid_and_unsolicited_replies_fail_closed(self):
        for vendor in ('codex', 'claude'):
            for reply in ('allow-for-session', 'unsolicited'):
                with self.subTest(vendor=vendor, reply=reply):
                    root = self.start(vendor, 'approval')
                    path = self.approval(root)
                    target = path.with_suffix('.reply') if reply != 'unsolicited' else path.parent / '999999.reply'
                    self.reply(target.with_suffix('.json'), reply)
                    self.done(root, 'failed')
                    self.assertFalse('final_file' in self.state(root))

    def test_codex_file_approval_and_directory_permissions(self):
        root = self.start('codex', 'file-approval')
        path = self.approval(root, command='')
        self.assertEqual(json.loads(path.read_text())['item']['changes'][0]['path'], 'fixture.txt')
        self.reply(path, 'allow')
        self.assertEqual(self.done(root), 'allow')
        for path in (root / 'state', root / 'config.json', root / 'events.jsonl', root / 'bridge.log',
                     Path(self.state(root)['final_file']), Path(self.state(root)['result_file'])):
            self.assertEqual(path.stat().st_mode & 0o777, 0o600)
        unsafe = self.root / 'unsafe'
        unsafe.mkdir()
        unsafe.chmod(0o755)
        self.cli('status', unsafe, success=False)
        linked = self.root / 'linked'
        linked.symlink_to(root, target_is_directory=True)
        self.cli('status', linked, success=False)

    def test_codex_approval_details_and_wire_decisions(self):
        cases = {
            'approval': ('item/commandExecution/requestApproval', 'fixture-command'),
            'network-approval': ('item/commandExecution/requestApproval', ''),
            'restricted-approval': ('item/commandExecution/requestApproval', 'fixture-command'),
            'file-approval': ('item/fileChange/requestApproval', ''),
            'permissions-approval': ('item/permissions/requestApproval', ''),
            'legacy-exec-approval': ('execCommandApproval', ['fixture-command', 'arg with spaces']),
            'legacy-patch-approval': ('applyPatchApproval', ''),
        }
        for scenario, (method, command) in cases.items():
            for decision in ('approve', 'deny'):
                with self.subTest(scenario=scenario, decision=decision):
                    secret = 'synthetic-approval-secret'
                    root = self.start('codex', scenario, '--env', 'BRIDGE_TEST_TOKEN=' + secret)
                    waited = self.cli('wait', root, '--timeout', '3', success=False)
                    self.assertEqual(waited.returncode, 2, waited.stdout)
                    report = json.loads(waited.stdout)
                    requests = report['approval_requests']
                    self.assertEqual(report['pending_approvals'], ['000001'])
                    self.assertEqual(len(requests), 1)
                    request = requests[0]
                    self.assertEqual(request['id'], '000001')
                    self.assertTrue(waited.stderr.startswith(f'PENDING APPROVAL 000001: {method} '))
                    self.assertEqual(request['request']['method'], method)
                    self.assertEqual(request['command'], command)
                    self.assertEqual(request['cwd'], str(self.root))
                    self.assertIn('fixture-reason', request['reason'])
                    self.assertEqual(json.loads(self.cli('status', root).stdout)['approval_requests'], requests)
                    self.assertEqual(json.loads(self.cli('approvals', root).stdout), requests)
                    stored = Path(request['file'])
                    self.assertEqual(stored.stat().st_mode & 0o777, 0o600)
                    self.assertEqual(json.loads(stored.read_text()),
                                     {k: v for k, v in request.items() if k not in ('id', 'file')})
                    tail = self.cli('tail', root).stdout
                    summary = json.loads(tail.splitlines()[-1])
                    self.assertEqual((summary['type'], summary['id'], summary['method'], summary['reason']),
                                     ('approval', '000001', method, request['reason']))
                    self.assertNotIn('request', summary)
                    self.assertNotIn('item', summary)
                    if command:
                        self.assertIn('fixture-command', summary['command'])
                    events = (root / 'events.jsonl').read_text()
                    event = json.loads(events.splitlines()[-1])
                    self.assertEqual(event.pop('type'), 'approval')
                    event.pop('timestamp')
                    self.assertEqual(event, {k: v for k, v in request.items() if k != 'file'})
                    params = request['request']['params']
                    if scenario == 'network-approval':
                        self.assertEqual(params['networkApprovalContext'], {'host': 'example.test', 'protocol': 'https'})
                        self.assertIn('example.test', tail)
                        for output in (waited.stdout, waited.stderr, tail, stored.read_text(), events):
                            self.assertNotIn(secret, output)
                        self.assertEqual(params['reason'], 'fixture-reason [redacted]')
                    elif scenario == 'permissions-approval':
                        self.assertEqual(params['permissions']['fileSystem']['write'], ['/tmp/fixture.txt'])
                        self.assertEqual(params['permissions']['network'], {'enabled': True})
                        self.assertEqual(summary['paths'], ['/tmp/fixture.txt'])
                    elif scenario == 'legacy-patch-approval':
                        self.assertEqual(params['fileChanges']['/tmp/fixture.txt']['content'], 'fixture')
                        self.assertEqual(summary['paths'], ['/tmp/fixture.txt'])
                    elif scenario == 'file-approval':
                        self.assertEqual(request['item']['changes'][0]['diff'], '+fixture')
                        self.assertEqual(summary['paths'], ['fixture.txt'])
                        self.assertNotIn('+fixture', tail + waited.stderr)
                    if scenario == 'restricted-approval' and decision == 'approve':
                        self.assertFalse(request['can_approve'])
                        refused = self.cli(decision, root, request['id'], success=False)
                        self.assertIn('single-use approval unavailable', refused.stderr)
                        self.assertEqual(self.cli('wait', root, '--timeout', '0', success=False).returncode, 2)
                        continue
                    self.cli(decision, root, request['id'])
                    self.assertEqual(self.done(root), 'allow' if decision == 'approve' else 'deny')
                    if scenario == 'approval' and decision == 'deny':
                        self.cli('wait', root)
                        events = map(json.loads, self.cli('tail', root).stdout.splitlines())
                        self.assertTrue(any(event.get('tool') == 'commandExecution'
                                            and event.get('status') == 'declined' for event in events))
                    self.assertFalse(stored.exists())
                    self.assertIn(method, self.cli('tail', root).stdout)

    def test_codex_partial_approval_details_remain_visible(self):
        for scenario, override, visible in (
            ('permissions-approval', 'BRIDGE_TEST_PARTIAL_APPROVAL=1', '/tmp/fixture.txt'),
            ('network-approval', 'BRIDGE_TEST_OMIT_NETWORK_FIELD=protocol', 'example.test'),
            ('network-approval', 'BRIDGE_TEST_OMIT_NETWORK_FIELD=host', 'https'),
        ):
            with self.subTest(scenario=scenario, override=override):
                root = self.start('codex', scenario, '--env', override,
                                  '--env', 'BRIDGE_TEST_TOKEN=network-fixture-marker')
                waited = self.cli('wait', root, '--timeout', '3', success=False)
                self.assertEqual(waited.returncode, 2, waited.stderr)
                self.assertIn(visible, waited.stderr)
                request, = json.loads(waited.stdout)['approval_requests']
                summary = json.loads(self.cli('tail', root, '-n', '1').stdout)
                self.assertEqual(summary['id'], request['id'])
                self.assertIn(visible, json.dumps(summary))
                self.cli('deny', root, request['id'])
                self.assertEqual(self.done(root), 'deny')

    def test_existing_approval_file_is_redacted_in_views(self):
        root = self.start('codex', 'approval', '--env', 'BRIDGE_TEST_TOKEN=legacy-fixture-marker')
        path = self.approval(root)
        details = json.loads(path.read_text())
        old_record = {key: details[key] for key in ('vendor', 'tool', 'command', 'reason', 'request', 'item')}
        old_record['request']['params']['reason'] = 'fixture-reason legacy-fixture-marker'
        path.write_text(json.dumps(old_record))
        for action in ('status', 'approvals', 'wait'):
            with self.subTest(action=action):
                result = self.cli(action, root, success=action != 'wait')
                self.assertEqual(result.returncode, 2 if action == 'wait' else 0)
                self.assertNotIn('legacy-fixture-marker', result.stdout)
                self.assertIn('fixture-reason [redacted]', result.stdout)
        self.cli('deny', root, path.stem)
        self.assertEqual(self.done(root), 'deny')

    def test_codex_unsupported_requests_are_logged_and_refused(self):
        for scenario, method in (('unsupported', 'item/tool/requestUserInput'),
                                 ('mcp-elicitation', 'mcpServer/elicitation/request')):
            with self.subTest(method=method):
                root = self.start('codex', scenario, '--env', 'BRIDGE_TEST_TOKEN=elicitation-fixture-marker')
                self.done(root, 'failed')
                reason = f'unsupported Codex server request: {method}'
                self.assertEqual(self.result(root)['error'], reason)
                summary, error = map(json.loads, self.cli('tail', root, '-n', '2').stdout.splitlines())
                self.assertEqual(error['message'], reason)
                self.assertEqual(summary.pop('type'), 'unsupported_request')
                summary.pop('timestamp')
                self.assertEqual(summary, {'method': method})
                raw = (root / 'events.jsonl').read_text()
                self.assertNotIn('elicitation-fixture-marker', raw)
                events = list(map(json.loads, raw.splitlines()))
                self.assertEqual([event['type'] for event in events[-3:]],
                                 ['unsupported_request', 'error', 'failed'])
                request = events[-3]['request']
                self.assertEqual((request['method'], request['id']), (method, 'approval-1'))
                self.assertIn('Continue? [redacted]', json.dumps(request))

    def test_state_directory_repair_matches_shared_safefs(self):
        import importlib.util
        spec = importlib.util.spec_from_file_location('bridge_under_test', BRIDGE)
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        # An unreadable owned directory is pinned with O_PATH; special bits stay.
        for mode, want in ((0o300, 0o700), (0o307, 0o700), (0o3755, 0o3700), (0o1777, 0o1700)):
            with self.subTest(mode=oct(mode)):
                path = self.root / f'state-{mode:o}'
                path.mkdir()
                path.chmod(mode)
                module.directory(path, create=False)
                self.assertEqual(path.stat().st_mode & 0o7777, want)
        target = self.root / 'state-target'
        target.mkdir()
        target.chmod(0o755)
        (self.root / 'state-link').symlink_to(target, target_is_directory=True)
        with self.assertRaises(module.BridgeError):
            module.directory(self.root / 'state-link', create=False)
        self.assertEqual(target.stat().st_mode & 0o777, 0o755)

    def test_missing_executable_fails_without_a_session(self):
        root = self.start('codex', 'unused', '--executable', str(self.root / 'missing'))
        self.done(root, 'failed')
        self.assertNotIn('error', self.result(root))
        error = json.loads(self.cli('tail', root, '-n', '1').stdout)
        self.assertEqual(error['error_type'], 'FileNotFoundError')
        self.assertNotIn(str(self.root), error['message'])
        refused = self.cli('send', root, '--message', 'late', success=False)
        self.assertIn('Start a new worker in a new --dir', refused.stderr)
        self.assertNotIn('resume', refused.stderr)
        self.cli('resume', root, success=False)

    def test_exact_modes_under_restrictive_umask(self):
        self.mask = 0o777
        root = self.start('claude', 'approval')
        self.reply(self.approval(root), 'allow')
        self.assertEqual(self.done(root), 'allow')
        for path in (root / 'state', root / 'config.json', root / 'events.jsonl', root / 'bridge.log',
                     root / 'command.lock', root / 'worker.lock',
                     Path(self.state(root)['final_file']), Path(self.state(root)['result_file'])):
            self.assertEqual(path.stat().st_mode & 0o777, 0o600)
        for path in (root, root / 'inbox', self.turn(root), self.turn(root) / 'approvals'):
            self.assertEqual(path.stat().st_mode & 0o777, 0o700)

    def test_passthrough_environment_cwd_and_native_executable(self):
        scratch = self.root / 'scratch'
        scratch.mkdir()
        for vendor in ('codex', 'claude'):
            with self.subTest(vendor=vendor):
                capture = self.root / (vendor + '-capture.json')
                vendor_args = (['-c', 'fixture.key="value"', '--profile', 'fixture-profile',
                                '--sandbox', 'workspace-write'] if vendor == 'codex' else
                               ['--permission-mode', 'manual', '--max-turns', '2',
                                '--append-system-prompt', 'fixture instruction'])
                fixture_path = str(self.bin) + ':/usr/bin'
                root = self.start(vendor, 'complete', '--env', 'BRIDGE_TEST_CAPTURE=' + str(capture),
                                  '--env', 'BRIDGE_TEST_VALUE=fixture-value', '--env', 'TMPDIR=' + str(scratch),
                                  '--env', 'PATH=' + fixture_path, '--', *vendor_args)
                self.done(root)
                info = json.loads(capture.read_text())
                argv = info['argv']
                offset = argv.index(vendor_args[0])
                expected = (vendor_args[:-2] + ['-c', 'sandbox_mode="workspace-write"']
                            if vendor == 'codex' else vendor_args)
                self.assertEqual(argv[offset:offset + len(expected)], expected)
                self.assertEqual(info['cwd'], str(self.root))
                self.assertEqual(info['env'], {'BRIDGE_TEST_VALUE': 'fixture-value',
                                              'TMPDIR': str(scratch), 'PATH': fixture_path})
                (root / 'task.md').write_text('next')
                self.cli('resume', root)
                self.assertEqual(self.done(root), 'resumed:next')
                self.assertEqual(json.loads(capture.read_text())['env'], info['env'])

    def test_compact_window_reaches_each_vendor_and_survives_resume(self):
        self.env.pop('CLAUDE_CODE_AUTO_COMPACT_WINDOW', None)
        for vendor in ('codex', 'claude'):
            for window in (None, '400000'):
                with self.subTest(vendor=vendor, window=window):
                    capture = self.root / f'compact-{vendor}-{window}.json'
                    option = ('--compact-window', window) if window else ()
                    root = self.start(vendor, 'complete', '--env', 'BRIDGE_TEST_CAPTURE=' + str(capture), *option)
                    self.done(root)
                    for command in ('start', 'resume'):
                        if command == 'resume':
                            (root / 'task.md').write_text('next')
                            self.cli('resume', root)
                            self.assertEqual(self.done(root), 'resumed:next')
                        info = json.loads(capture.read_text())
                        limits = [config for option, config in zip(info['argv'], info['argv'][1:])
                                  if option == '-c' and config.startswith('model_auto_compact_token_limit')]
                        self.assertEqual(limits, ['model_auto_compact_token_limit=' + window]
                                         if window and vendor == 'codex' else [])
                        self.assertEqual(info['compact'], window if vendor == 'claude' else None)

    def test_start_reports_every_independent_refusal(self):
        root = self.root / 'refused'
        task = self.root / 'refused-task.md'
        task.write_text('complete')
        assigned = ('--task', str(task))
        fixture = (*assigned, '--model', 'fixture', '--effort', 'low', '--cwd', str(self.root))
        reviewer = (*assigned, '--role', 'reviewer', '--cwd')
        conflict = 'An explicit {} conflicts with --compact-window.'
        positive = '--compact-window must be a positive number of tokens.'
        unreadable = 'The assignment file must be a readable regular text file, not a symlink.'
        link = self.root / 'refused-task-link.md'
        link.symlink_to(task)
        cases = (('claude', (*fixture, '--compact-window', '400000', '--env', 'CLAUDE_CODE_AUTO_COMPACT_WINDOW=3'),
                  [conflict.format('CLAUDE_CODE_AUTO_COMPACT_WINDOW')]),
                 ('codex', (*fixture, '--compact-window', '400000', '--', '-c', 'model_auto_compact_token_limit=3'),
                  [conflict.format('model_auto_compact_token_limit')]),
                 ('codex', (*fixture, '--compact-window', '400000', '--', '--config=model_auto_compact_token_limit=1'),
                  [conflict.format('model_auto_compact_token_limit')]),
                 ('claude', (*fixture, '--compact-window', '0'), [positive]),
                 ('codex', (*reviewer, str(self.root), '--compact-window', '-1', '--',
                            '-s=read-only', '-cmodel_auto_compact_token_limit=1'),
                  ['An explicit --sandbox or sandbox_mode conflicts with --role reviewer, which fixes the sandbox.',
                   positive, conflict.format('model_auto_compact_token_limit')]),
                 ('codex', ('--cwd', str(self.root / 'missing'), '--env', 'NO_SEPARATOR', '--compact-window', '0',
                            '--', '--sandbox', 'bogus'),
                  ['start requires an assignment file. Supply --task FILE or put task.md in the worker directory.',
                   'start requires --role or explicit --model and --effort', 'worker cwd is not a directory',
                   'invalid environment override', 'unknown Codex sandbox mode "bogus"', positive]),
                 ('codex', (*reviewer, '/tmp', '--compact-window', '1', '--', '-c', 'model_auto_compact_token_limit=2'),
                  [conflict.format('model_auto_compact_token_limit'),
                   'reviewer cwd must be distinct from temporary roots']),
                 ('codex', ('--task', str(link), '--model', 'fixture', '--effort', 'low',
                            '--cwd', str(self.root / 'missing')),
                  [unreadable, 'worker cwd is not a directory']),
                 ('claude', ('--task', str(self.root), '--cwd', str(self.root / 'missing')),
                  [unreadable, 'start requires --role or explicit --model and --effort',
                   'worker cwd is not a directory']),
                 # An invalid entry suppresses the environment-dependent reviewer check in either order.
                 ('codex', (*reviewer, '/tmp', '--env', '=x', '--env', 'TMPDIR=/tmp', '--env', 'NO_SEPARATOR'),
                  ['invalid environment override']),
                 ('codex', (*reviewer, '/tmp', '--env', 'NO_SEPARATOR', '--env', '=x', '--env', 'TMPDIR=/tmp'),
                  ['invalid environment override']))
        for vendor, args, refusals in cases:
            with self.subTest(vendor=vendor, args=args):
                result = self.cli('start', root, '--vendor', vendor, *args, success=False)
                self.assertEqual(result.returncode, 1)
                self.assertEqual(result.stderr.splitlines(), refusals)
                self.assertFalse(root.exists())
        existing = self.start('claude', 'complete')
        self.done(existing)
        result = self.cli('start', existing, '--vendor', 'claude', '--cwd', str(self.root), success=False)
        self.assertEqual(result.stderr.splitlines(), ['worker already exists; use resume',
                                                      'start requires --role or explicit --model and --effort'])

    def test_start_rechecks_an_existing_worker_under_the_command_lock(self):
        root = self.root / 'racing-start'
        root.mkdir(mode=0o700)
        root.chmod(0o700)
        (root / 'task.md').write_text('complete')
        scopes = set(self.scopes.iterdir())
        # The bridge accepts only a private lock file; the mode must not depend on the umask.
        (root / 'command.lock').touch(mode=0o600)
        (root / 'command.lock').chmod(0o600)
        with (root / 'command.lock').open() as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            process = subprocess.Popen([sys.executable, str(BRIDGE), 'start', '--dir', str(root),
                                        '--vendor', 'codex', '--model', 'fixture', '--effort', 'low',
                                        '--cwd', str(self.root), '--executable', str(self.bin / 'codex'),
                                        '--timeout', '6'],
                                       env=self.env, text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            # The inbox is created after the preflight passed and before the lock wait.
            self.until(lambda: (root / 'inbox').exists() or process.poll() is not None)
            self.assertIsNone(process.poll())
            (root / 'state').write_text('{}')
            (root / 'state').chmod(0o600)
        _, stderr = process.communicate(timeout=8)
        self.assertEqual((process.returncode, stderr.strip()), (1, 'worker already exists; use resume'))
        self.assertEqual((root / 'state').read_text(), '{}')
        self.assertFalse((root / 'turns').exists())
        self.assertEqual(set(self.scopes.iterdir()), scopes)

    def test_worker_resource_names_the_starting_session(self):
        for name in ('CLAUDE_CODE_SESSION_ID', 'CODEX_THREAD_ID', 'OTEL_RESOURCE_ATTRIBUTES'):
            self.env.pop(name, None)
        cases = [({}, [], None, 'another agent session'),
                 ({'CODEX_THREAD_ID': 'thread-1'}, [], 'subyard.parent_session.id=thread-1', 'a Codex session'),
                 ({'CLAUDE_CODE_SESSION_ID': 'session 1,=%', 'CODEX_THREAD_ID': 'thread-1',
                   'OTEL_RESOURCE_ATTRIBUTES': 'service.namespace=team,subyard.parent_session.id=stale'}, [],
                  'service.namespace=team,subyard.parent_session.id=session%201%2C%3D%25', 'a Claude Code session'),
                 ({'CODEX_THREAD_ID': 'thread-1'}, ['--env', 'OTEL_RESOURCE_ATTRIBUTES=deployment.environment=ci'],
                  'deployment.environment=ci,subyard.parent_session.id=thread-1', 'a Codex session')]
        for index, (own, overrides, expected, parent) in enumerate(cases):
            for vendor in ('codex', 'claude'):
                with self.subTest(case=index, vendor=vendor):
                    capture = self.root / f'otel-{index}-{vendor}.json'
                    preamble = self.root / f'preamble-{index}-{vendor}.txt'
                    args = ('--env', 'BRIDGE_TEST_CAPTURE=' + str(capture),
                            '--env', 'BRIDGE_TEST_PREAMBLE=' + str(preamble), *overrides)
                    # Start through a fixture parent, so the ancestry never reaches a real session.
                    marker = next((name for name in ('CLAUDE_CODE_SESSION_ID', 'CODEX_THREAD_ID') if name in own), None)
                    if marker:
                        rest = {key: value for key, value in own.items() if key != marker}
                        session = self.parent('claude' if marker.startswith('CLAUDE') else 'codex', own[marker], **rest)
                        root = self.parent_start(session, vendor, 'complete', *args)
                    else:
                        root = self.start(vendor, 'complete', *args)
                    self.done(root)
                    self.assertEqual(json.loads(capture.read_text())['otel'], expected)
                    self.assertEqual(json.loads(capture.read_text())['sessions'], [])
                    self.assertIn(f'started by {parent}, your parent agent', preamble.read_text())

    def test_codex_refuses_mismatched_sandbox_before_starting_turn(self):
        flags = (('--sandbox', 'read-only'), ('-s=read-only',), ('-c', 'sandbox_mode="read-only"'))
        for args in flags:
            with self.subTest(flags=args):
                stamp = self.root / 'codex-turn-start'
                root = self.start('codex', 'complete', '--env', 'BRIDGE_TEST_TURN_START=' + str(stamp),
                                  '--env', 'BRIDGE_TEST_EFFECTIVE_SANDBOX=dangerFullAccess', '--', *args)
                self.done(root, 'failed')
                self.assertEqual(self.result(root)['error'], 'Codex did not apply the requested sandbox.')
                self.assertFalse(stamp.exists())
                self.assertEqual(json.loads(self.cli('stop', root).stdout)['cleanup'], 'verified')

    def test_codex_reviewer_refuses_explicit_sandbox_at_start(self):
        root = self.root / 'reviewer'
        task = self.root / 'review-task.md'
        task.write_text('complete')
        for flags in (('--sandbox', 'read-only'), ('-s=workspace-write',), ('-c', 'sandbox_mode="read-only"')):
            with self.subTest(flags=flags):
                result = self.cli('start', root, '--vendor', 'codex', '--role', 'reviewer', '--cwd', str(self.root),
                                  '--task', str(task), '--', *flags, success=False)
                self.assertIn('--role reviewer, which fixes the sandbox', result.stderr)
                self.assertFalse((root / 'state').exists())

    def test_codex_reviewer_rechecks_permissions_on_resume(self):
        report = self.root / 'reviewer-report.json'
        stamp = self.root / 'reviewer-turn-start'
        restricted = {'sandbox': {'type': 'workspaceWrite', 'writableRoots': ['/tmp']},
                      'activePermissionProfile': {'id': 'bridge-reviewer', 'extends': ':read-only'}}
        report.write_text(json.dumps(restricted))
        root = self.start('codex', 'complete', '--role', 'reviewer', '--env', 'TMPDIR=/tmp',
                          '--env', f'BRIDGE_TEST_REVIEWER_REPORT={report}',
                          '--env', f'BRIDGE_TEST_TURN_START={stamp}')
        self.assertEqual(self.done(root), 'started:complete')
        stamp.unlink()
        for incorrect in (
            {**restricted, 'sandbox': {'type': 'dangerFullAccess'}},
            {**restricted, 'sandbox': {'type': 'workspaceWrite', 'writableRoots': ['/tmp', str(self.root)]}},
            {'sandbox': restricted['sandbox']},
        ):
            with self.subTest(permissions=incorrect):
                report.write_text(json.dumps(incorrect))
                self.cli('resume', root)
                self.done(root, 'failed')
                self.assertEqual(self.result(root)['error'], 'Codex did not apply the reviewer permissions.')
                self.assertFalse(stamp.exists())
                self.assertEqual(self.state(root)['session_id'], 'fixture-session')
        report.write_text(json.dumps(restricted))
        self.cli('resume', root)
        self.assertEqual(self.done(root), 'resumed:complete')
        self.assertTrue(stamp.exists())

    def test_codex_discovers_the_newest_model_for_each_role_and_retains_it_on_resume(self):
        report = self.root / 'reviewer-report.json'
        report.write_text(json.dumps({
            'sandbox': {'type': 'workspaceWrite', 'writableRoots': ['/tmp']},
            'activePermissionProfile': {'id': 'bridge-reviewer', 'extends': ':read-only'}}))
        for role, expected in (('developer', 'gpt-6.10-sol'), ('reviewer', 'gpt-6.2-astra'),
                               ('observer', 'gpt-6.10-luna')):
            with self.subTest(role=role):
                marker = self.root / f'{role}-catalog'
                root = self.start('codex', 'complete', '--role', role, '--env', 'TMPDIR=/tmp',
                                  '--env', f'BRIDGE_TEST_REVIEWER_REPORT={report}',
                                  '--env', f'BRIDGE_TEST_MODEL_LIST_MARKER={marker}', preset=True)
                self.done(root)
                self.assertEqual(self.state(root)['model'], expected)
                self.assertEqual(self.result(root)['model'], expected)
                self.cli('resume', root)
                self.assertEqual(self.done(root), 'resumed:complete')
                self.assertEqual(self.result(root)['model'], expected)

    def test_codex_falls_back_to_native_default_when_discovery_is_unavailable(self):
        for mode, reason in (('error', 'error'), ('malformed', 'error'), ('no-match', 'no_match'),
                             ('repeated-cursor', 'error'), ('null-hidden', 'error'), ('missing-hidden', 'error')):
            with self.subTest(mode=mode):
                root = self.start('codex', 'complete', '--role', 'developer',
                                  '--env', f'BRIDGE_TEST_MODEL_LIST={mode}', preset=True)
                self.done(root)
                self.assertEqual(self.state(root)['model'], 'fixture-codex-default')
                self.assertEqual(self.result(root)['model'], 'fixture-codex-default')
                self.assertEqual(self.state(root)['model_fallback'], reason)
                self.assertEqual(self.result(root)['model_fallback'], reason)

    def test_explicit_codex_model_skips_discovery(self):
        root = self.start('codex', 'complete', '--role', 'observer', '--model', 'override',
                          '--env', 'BRIDGE_TEST_MODEL_LIST=forbidden',
                          '--env', 'BRIDGE_TEST_REPORTED_MODEL=resolved-override', preset=True)
        self.done(root)
        self.assertEqual(self.state(root)['model'], 'resolved-override')
        self.assertEqual(self.result(root)['model'], 'resolved-override')
        self.assertNotIn('model_fallback', self.result(root))
        self.cli('resume', root)
        self.assertEqual(self.done(root), 'resumed:complete')
        self.assertEqual(self.result(root)['model'], 'resolved-override')

    def test_rejected_codex_resume_preserves_reported_model_and_thread(self):
        wrong_thread = self.root / 'wrong-thread'
        root = self.start('codex', 'complete', '--model', 'override', '--effort', 'high',
                          '--env', 'BRIDGE_TEST_MODEL_LIST=forbidden',
                          '--env', 'BRIDGE_TEST_REPORTED_MODEL=resolved-override',
                          '--env', f'BRIDGE_TEST_WRONG_THREAD={wrong_thread}', preset=True)
        self.done(root)
        wrong_thread.touch()
        self.cli('resume', root)
        self.done(root, 'failed')
        state, result = self.state(root), self.result(root)
        self.assertEqual(result['error'], 'Codex resumed a different session')
        for record in (state, result):
            self.assertEqual(record['session_id'], 'fixture-session')
            self.assertEqual(record['model'], 'resolved-override')
        wrong_thread.unlink()
        self.cli('resume', root)
        self.assertEqual(self.done(root), 'resumed:complete')
        self.assertEqual(self.result(root)['model'], 'resolved-override')

    def test_role_defaults_overrides_and_reviewer_temporary_writes(self):
        scratch = self.root.parent / (self.root.name + '-scratch')
        scratch.mkdir()
        self.addCleanup(scratch.rmdir)
        for vendor in ('codex', 'claude'):
            for role in ('developer', 'reviewer', 'observer'):
                with self.subTest(vendor=vendor, role=role):
                    capture = self.root / 'role-capture.json'
                    stamp = self.root / f'{vendor}-{role}-turn'
                    # The fake Codex server reports dangerFullAccess without a fixture report.
                    refused = vendor == 'codex' and role == 'reviewer'
                    root = self.start(vendor, 'complete', '--role', role, '--env', 'TMPDIR=' + str(scratch),
                                      '--env', f'BRIDGE_TEST_CAPTURE={capture}',
                                      '--env', f'BRIDGE_TEST_TURN_START={stamp}', preset=True)
                    self.done(root, 'failed' if refused else 'done')
                    if refused:
                        self.assertEqual(self.result(root)['error'], 'Codex did not apply the reviewer permissions.')
                        self.assertFalse(stamp.exists())
                    config = json.loads((root / 'config.json').read_text())
                    self.assertEqual(config['effort'], 'medium' if role == 'observer' else 'high')
                    if vendor == 'claude':
                        self.assertEqual(config['model'], 'haiku' if role == 'observer' else 'opus')
                    if role == 'reviewer':
                        argv = json.loads(capture.read_text())['argv']
                        if vendor == 'codex':
                            profile = next(arg for arg in argv if arg.startswith('permissions.bridge-reviewer='))
                            import tomllib
                            permissions = tomllib.loads(profile)['permissions']['bridge-reviewer']['filesystem']
                            self.assertEqual(permissions[str(self.root)], 'read')
                            self.assertEqual(permissions['/tmp'], 'write')
                            self.assertEqual(permissions[str(scratch)], 'write')
                        else:
                            settings = json.loads(argv[argv.index('--settings') + 1])
                            self.assertEqual(settings['sandbox']['filesystem']['denyWrite'], [str(self.root)])
                            self.assertIn(str(scratch), settings['sandbox']['filesystem']['allowWrite'])
                            self.assertFalse(settings['sandbox']['allowUnsandboxedCommands'])
                            self.assertTrue(settings['sandbox']['failIfUnavailable'])
                    override = self.start(vendor, 'complete', '--role', role)
                    self.done(override, 'failed' if refused else 'done')
                    self.assertEqual(json.loads((override / 'config.json').read_text())['model'], 'fixture')

    def test_wait_exit_codes_result_and_tail(self):
        for vendor in ('codex', 'claude'):
            with self.subTest(vendor=vendor):
                root, gate = self.start_message(vendor)
                timed = self.cli('wait', root, '--timeout', '0.1', success=False)
                self.assertEqual(timed.returncode, 124)
                self.cli('send', root, '--message', 'finished')
                gate.touch()
                self.cli('wait', root, '--timeout', '5')
                result = self.result(root)
                self.assertEqual(result['state'], 'done')
                self.assertEqual(result['exit_code'], 0)
                self.assertEqual(result['session_id'], 'fixture-session')
                self.assertIsNotNone(result['tokens'])
                self.assertGreaterEqual(result['duration_seconds'], 0)
                tail = self.cli('tail', root, '-n', '1').stdout.splitlines()
                self.assertEqual(len(tail), 1)
                message = json.loads(tail[0])
                self.assertEqual(message['text'], 'message:finished')
                events = [json.loads(line) for line in self.cli('tail', root).stdout.splitlines()]
                for event in events:
                    self.assertEqual(datetime.fromisoformat(event['timestamp']).tzinfo, UTC)
                if vendor == 'codex':
                    self.assertEqual(events[0]['stage'], 'item/started')
                    self.assertNotIn('stage', message)
                else:
                    self.assertTrue(all('stage' not in event for event in events))
                self.assertEqual(self.cli('tail', root, '-n', '0').stdout, '')
                failed = self.start(vendor, 'result-error')
                self.assertEqual(self.cli('wait', failed, '--timeout', '5', success=False).returncode, 1)
                self.assertEqual(self.result(failed)['exit_code'], 1)
                self.until(lambda: not (self.scopes / self.state(failed)['scope']).exists())
                failure = self.cli('wait', failed, success=False)
                self.assertEqual(failure.returncode, 1)
                self.assertEqual(json.loads(failure.stdout)['cleanup'], 'verified')
                self.assertEqual(self.state(failed)['cleanup'], 'unverified')
                self.assert_send_refused(failed)
                pending = self.start(vendor, 'pending')
                self.approval(pending)
                self.assertEqual(self.cli('wait', pending, success=False).returncode, 2)
                self.cli('stop', pending, '--timeout', '5')
                self.assertEqual(self.cli('wait', pending, success=False).returncode, 130)
                self.assertEqual(self.result(pending)['exit_code'], 130)
                self.assert_send_refused(pending)
                self.cli('stop', pending)

    def test_approval_commands_and_independent_named_workers(self):
        codex_name = 'codex-worker\t\n\x1b\u200b'
        roots = [self.start('codex', 'approval', '--name', codex_name, dirname='state'),
                 self.start('claude', 'approval', '--name', 'claude-worker')]
        for root in roots:
            self.approval(root)
        listed = json.loads(self.cli('list', self.root, '--json').stdout)
        self.assertEqual({item['dir'] for item in listed}, {str(root) for root in roots})
        self.assertEqual({item['name'] for item in listed}, {codex_name, 'claude-worker'})
        for root, command in zip(roots, ('approve', 'deny')):
            requests = json.loads(self.cli('approvals', root).stdout)
            self.assertEqual(len(requests), 1)
            name = requests[0]['id']
            self.cli(command, root, name)
            self.assertEqual(self.done(root), 'allow' if command == 'approve' else 'deny')
            self.cli(command, root, name, success=False)
            self.assertEqual(json.loads(self.cli('approvals', root).stdout), [])
        self.until(lambda: all(not (self.scopes / self.state(root)['scope']).exists() for root in roots))
        completed = json.loads(self.cli('list', self.root, '--json').stdout)
        self.assertTrue(all(item['cleanup'] == 'verified' for item in completed))
        header, *rows = self.cli('list', self.root).stdout.splitlines()
        self.assertEqual(header.split(), ['NAME', 'VENDOR', 'STATUS', 'CLEANUP', 'DIR'])
        names = {'codex': r'codex-worker\t\n\x1b\u200b', 'claude': 'claude-worker'}
        self.assertCountEqual([row.split(maxsplit=4) for row in rows],
                              [[names[item['vendor']], item['vendor'], 'done', 'verified', item['dir']] for item in listed])

        slow_probe = self.scopes / 'slow-probe'
        slow_probe.touch()
        try:
            for timeout in ('0', '0.1'):
                waited = json.loads(self.cli('wait', roots[0], '--timeout', timeout).stdout)
                self.assertEqual((waited['status'], waited['cleanup']), ('done', 'unverified'))
                if timeout == '0':
                    self.assertEqual(slow_probe.read_text(), '')
            slow_probe.write_text('')
            limited = json.loads(self.cli('list', self.root, '--json').stdout)
            self.assertEqual([item['cleanup'] for item in limited], ['unverified', 'unverified'])
            self.assertLessEqual(len(slow_probe.read_text().splitlines()), 1)
        finally:
            slow_probe.unlink()

    def test_approval_stays_answered_during_request_retirement(self):
        gate = self.root / 'reply-gate'
        self.env['BRIDGE_TEST_REPLY_GATE'] = str(gate)
        root = self.start('codex', 'approval')
        request = self.approval(root)
        pid = self.state(root)['pid']
        try:
            os.kill(pid, signal.SIGSTOP)
            try:
                self.cli('approve', root, request.stem)
                self.assertEqual(json.loads(self.cli('approvals', root).stdout), [])
                waiting = self.cli('wait', root, '--timeout', '0', success=False)
                self.assertEqual(waiting.returncode, 124)
                self.assertEqual(json.loads(waiting.stdout)['pending_approvals'], [])
            finally:
                os.kill(pid, signal.SIGCONT)
            self.until(gate.with_suffix('.held').exists)
            self.assertTrue(request.exists())
            self.assertIn(request.stem, self.state(root)['pending_approvals'])
            refused = self.cli('deny', root, request.stem, success=False)
            self.assertIn('approval already answered', refused.stderr)
            self.assertEqual(request.with_suffix('.reply').read_text().strip(), 'allow')
        finally:
            gate.touch()
        self.assertEqual(self.done(root), 'allow')
        self.assertFalse(request.with_suffix('.reply').exists())

    def test_missing_worker_commands_do_not_create_directories(self):
        missing = self.root / 'missing'
        for command, args in (('send', ('--message', 'hello')), ('resume', ()),
                              ('approve', ('000001',)), ('deny', ('000001',))):
            refused = self.cli(command, missing, *args, success=False)
            self.assertEqual(refused.stderr.strip(), 'worker state is missing')
            self.assertFalse(missing.exists())
        missing.mkdir(mode=0o700)
        refused = self.cli('resume', missing, success=False)
        self.assertEqual(refused.stderr.strip(), 'worker state is missing')
        self.assertFalse(list(missing.iterdir()))
        missing.rmdir()
        for command in ('status', 'tail'):
            refused = self.cli(command, missing, success=False)
            self.assertEqual(refused.stderr.strip(), 'worker state is missing')
            self.assertFalse(missing.exists())
        self.assertEqual(json.loads(self.cli('list', missing, '--json').stdout), [])
        self.assertFalse(missing.exists())
        root = self.start('codex', 'complete')
        self.done(root)
        (root / 'inbox').rmdir()
        for command, directory in (('status', root), ('tail', root), ('list', self.root)):
            self.cli(command, directory)
            self.assertFalse((root / 'inbox').exists())
        (root / 'events.jsonl').unlink()
        self.assertEqual(self.cli('tail', root, '-n', '0').stdout, '')
        self.cli('tail', root, '-n', '1', success=False)

    def test_resume_task_file_and_no_stdin_hang(self):
        root = self.root / 'no-stdin'
        task = self.root / 'assignment.md'
        for task_option in ((), ('--task', str(task))):
            result = self.cli('start', root, '--vendor', 'codex', '--cwd', str(self.root), *task_option,
                              success=False)
            self.assertIn('Supply --task FILE or put task.md in the worker directory', result.stderr)
            self.assertFalse(root.exists())
        root.mkdir(mode=0o700)
        root.chmod(0o700)
        result = self.cli('start', root, '--vendor', 'codex', '--cwd', str(self.root), success=False)
        self.assertIn('start requires an assignment file', result.stderr)
        self.assertFalse(list(root.iterdir()))
        task.write_text('complete')
        process = subprocess.Popen([sys.executable, str(BRIDGE), 'start', '--dir', str(root),
                                    '--vendor', 'codex', '--model', 'fixture', '--effort', 'low',
                                    '--cwd', str(self.root), '--task', str(task),
                                    '--executable', str(self.bin / 'codex')],
                                   env=self.env, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        self.workers.append(root)
        try:
            self.assertEqual(process.wait(timeout=10), 0)
        finally:
            process.stdin.close()
            process.stdout.close()
            process.stderr.close()
        self.done(root)
        task.write_text('task-from-file')
        self.cli('resume', root, '--task', str(task))
        self.assertEqual(self.done(root), 'resumed:task-from-file')
        self.cli('stop', root)
        self.cli('stop', self.root / 'missing-worker')

    def test_stop_and_resume_fence_a_send_waiting_for_eof(self):
        root = self.start('codex', 'pending')
        self.approval(root)
        marker = self.root / 'reading'
        script = """
from pathlib import Path
import runpy
import sys

bridge, marker = sys.argv[1:3]
del sys.argv[1:3]
read = sys.stdin.read
def wait_for_eof():
    Path(marker).touch()
    return read()
sys.stdin.read = wait_for_eof
runpy.run_path(bridge, run_name='__main__')
"""
        sender = subprocess.Popen([sys.executable, '-B', '-c', script, str(BRIDGE), str(marker),
                                   'send', '--dir', str(root)], env=self.env, stdin=subprocess.PIPE,
                                  stderr=subprocess.PIPE, text=True)
        try:
            self.until(marker.exists)
            stopped = json.loads(self.cli('stop', root, '--timeout', '0.1').stdout)
            self.assertEqual(stopped['cleanup'], 'verified')
            self.assertIsNone(sender.poll())
            previous = self.state(root)['generation']
            self.cli('resume', root)
            self.approval(root)
            self.assertNotEqual(previous, self.state(root)['generation'])
            _, diagnostic = sender.communicate('stale message', timeout=10)
            self.assertEqual(sender.returncode, 1)
            self.assertIn('active turn changed', diagnostic)
            self.assertFalse(list((root / 'inbox').iterdir()))
        finally:
            if sender.poll() is None:
                sender.kill()
                sender.communicate(timeout=10)

    def test_lock_timeouts(self):
        timeout = ('--timeout', '0.1')
        with self.subTest(lock='command'):
            root = self.start('codex', 'pending')
            request = self.approval(root)
            with (root / 'command.lock').open() as lock:
                fcntl.flock(lock, fcntl.LOCK_EX)
                for command in ('resume', 'interrupt', 'stop', 'approve', 'deny'):
                    with self.subTest(command=command):
                        approval = [request.stem] if command in ('approve', 'deny') else []
                        waiting = self.cli(command, root, *approval, *timeout, success=False)
                        self.assertEqual(waiting.returncode, 124)
                        self.assertIn('command lock', waiting.stderr)
                # Start refuses an existing worker before it waits for the lock.
                refused = self.cli('start', root, '--vendor', 'codex', '--model', 'fixture', '--effort', 'low',
                                   '--cwd', str(self.root), *timeout, success=False)
                self.assertEqual((refused.returncode, refused.stderr.strip()), (1, 'worker already exists; use resume'))
                self.assertFalse((self.turn(root) / 'interrupt').exists())
                self.assertFalse(request.with_suffix('.reply').exists())
            fresh = self.root / 'locked-start'
            fresh.mkdir(mode=0o700)
            fresh.chmod(0o700)
            (fresh / 'task.md').write_text('complete')
            # The bridge accepts only a private lock file; the mode must not depend on the umask.
            (fresh / 'command.lock').touch(mode=0o600)
            (fresh / 'command.lock').chmod(0o600)
            with (fresh / 'command.lock').open() as lock:
                fcntl.flock(lock, fcntl.LOCK_EX)
                waiting = self.cli('start', fresh, '--vendor', 'codex', '--model', 'fixture', '--effort', 'low',
                                   '--cwd', str(self.root), *timeout, success=False)
                self.assertEqual(waiting.returncode, 124)
                self.assertIn('command lock', waiting.stderr)
                self.assertFalse((fresh / 'state').exists())
            self.cli('stop', root, *timeout)

        for command, scenario in (('send', 'pending'), ('resume', 'complete')):
            with self.subTest(lock='inbox', command=command):
                root = self.start('claude' if command == 'send' else 'codex', scenario)
                options = []
                lock_path = root / 'inbox.lock'
                if command == 'send':
                    self.approval(root)
                    lock_path.touch(mode=0o600)
                    lock_path.chmod(0o600)
                    options = ['--message', 'late']
                else:
                    self.done(root)
                    self.cli('stop', root)
                    (root / 'bridge.log').unlink()
                    (root / 'bridge.log').symlink_to(root / 'task.md')
                with lock_path.open() as lock:
                    fcntl.flock(lock, fcntl.LOCK_EX)
                    waiting = self.cli(command, root, *options, *timeout, success=False)
                    self.assertEqual(waiting.returncode, 124)
                    self.assertIn('inbox lock', waiting.stderr)
                    if command == 'send':
                        self.assertFalse(list((root / 'inbox').iterdir()))
                if command == 'resume':
                    self.assertIn('Launch failed', waiting.stderr)
                    state = json.loads(self.cli('status', root).stdout)
                    self.assertEqual(state['status'], 'failed')
                    self.assertNotIn('result_file', state)
                    stopped = json.loads(self.cli('stop', root).stdout)
                    self.assertEqual(stopped['cleanup'], 'verified')
                    self.assertEqual(self.result(root)['state'], 'failed')
                    self.assertEqual(self.result(root)['error'], 'Systemd user scope launcher could not start.')
                    log = root / 'bridge.log'
                    log.unlink()
                    log.touch()
                    log.chmod(0o644)
                    event_log = root / 'events.jsonl'

                    def error_events():
                        return [event['message'] for line in event_log.read_text().splitlines()
                                if (event := json.loads(line))['type'] == 'error']

                    error_event = 'unsafe state file'
                    previous = error_events()
                    refused = self.cli('resume', root, success=False)
                    self.assertIn('unsafe state file', refused.stderr)
                    self.done(root, 'failed')
                    self.assertEqual(self.result(root)['error'], 'unsafe state file')
                    self.assertEqual(error_events(), previous + [error_event])

                    for unsafe_events in (False, True):
                        with self.subTest(unsafe_events=unsafe_events):
                            if unsafe_events:
                                event_log.chmod(0o644)
                            previous = error_events()
                            with lock_path.open() as lock:
                                fcntl.flock(lock, fcntl.LOCK_EX)
                                refused = self.cli('resume', root, *timeout, success=False)
                                self.assertEqual(refused.returncode, 124)
                                self.assertIn('inbox lock', refused.stderr)
                                self.assertIn('use stop to recover', refused.stderr)
                                failed = json.loads(self.cli('status', root).stdout)
                                self.assertEqual(failed['status'], 'failed')
                                self.assertEqual(failed['error'], 'unsafe state file')
                                self.assertNotIn('result_file', failed)
                            stopped = json.loads(self.cli('stop', root).stdout)
                            self.assertEqual(stopped['cleanup'], 'verified')
                            self.assertEqual(self.result(root)['error'], 'unsafe state file')
                            expected = previous if unsafe_events else previous + [error_event]
                            self.assertEqual(error_events(), expected)

    def test_bridge_crash_is_failed_and_stop_cleans_worker(self):
        root = self.start('codex', 'pending')
        self.approval(root)
        state = self.state(root)
        os.kill(state['pid'], signal.SIGKILL)
        self.until(lambda: json.loads(self.cli('status', root).stdout)['status'] == 'failed')
        self.assertEqual(self.cli('wait', root, success=False).returncode, 1)
        self.cli('stop', root)
        self.cli('stop', root)
        self.assertEqual(self.result(root)['state'], 'failed')
        self.assertEqual(self.result(root)['cause'], {'source': 'bridge_exit', 'previous_status': 'running'})
        self.assertEqual(list((self.turn(root) / 'approvals').iterdir()), [])
        root = self.start('codex', 'pending')
        self.approval(root)
        os.kill(self.state(root)['pid'], signal.SIGTERM)
        self.done(root, 'interrupted')
        self.assertEqual(self.result(root)['cause'], {'source': 'signal', 'signal': 'SIGTERM'})

    def resume_with_gate(self, root, task, point, gate=None):
        script = """
import os
from pathlib import Path
import runpy
import sys
import time

bridge, point = sys.argv[1:3]
del sys.argv[1:3]
main = runpy.run_path(bridge)['main']
module = main.__globals__['subprocess']
popen = module.Popen
def crash(argv, *args, **kwargs):
    if argv[0] != 'systemd-run':
        return popen(argv, *args, **kwargs)
    if point != 'before':
        child = popen(argv, *args, **kwargs)
        stamp = (Path(os.environ['BRIDGE_TEST_SCOPE_GATE'] + '.pid') if point == 'delayed'
                 else Path(os.environ['BRIDGE_TEST_SCOPES']) /
                 next(arg[7:] for arg in argv if arg.startswith('--unit=')))
        deadline = time.monotonic() + 5
        while not stamp.exists():
            assert time.monotonic() < deadline and child.poll() is None
            time.sleep(0.02)
    os._exit(91)
module.Popen = crash
main()
"""
        env = {**self.env, 'BRIDGE_TEST_SCOPES': str(self.scopes)}
        if gate is not None:
            env['BRIDGE_TEST_SCOPE_GATE'] = str(gate)
        crash = subprocess.run([sys.executable, '-B', '-c', script, str(BRIDGE), point,
                                'resume', '--dir', str(root), '--task', str(task)],
                               env=env,
                               capture_output=True, text=True, timeout=8)
        self.assertEqual(crash.returncode, 91, crash.stderr)
        return self.state(root)

    def test_launcher_crash_on_either_side_of_scope_creation(self):
        root = self.start('codex', 'complete')
        self.done(root)
        original_session = self.state(root)['session_id']
        task = self.root / 'retry.md'
        task.write_text('after-launch-crash')
        for point in ('before', 'after'):
            with self.subTest(point=point):
                previous = self.state(root)
                state = self.resume_with_gate(root, task, point)
                self.assertEqual(state['status'], 'launching')
                self.assertGreater(state['pid'], 0)
                self.assertEqual((self.scopes / state['scope']).exists(), point == 'after')
                status = json.loads(self.cli('status', root).stdout)
                self.assertEqual(status['status'], 'failed')
                self.assertFalse('final_file' in status or 'result_file' in status)
                self.assertTrue(Path(previous['final_file']).exists())
                self.assertEqual(self.cli('wait', root, '--timeout', '1', success=False).returncode, 1)
                if point == 'before':
                    self.cli('stop', root, '--timeout', '1')
                    self.assertEqual(self.result(root)['state'], 'failed')
                self.cli('resume', root, '--task', str(task))
                self.assertEqual(self.done(root), 'resumed:after-launch-crash')
                self.assertEqual(self.state(root)['session_id'], original_session)
                self.assertFalse((self.scopes / state['scope']).exists())

    def test_delayed_old_launcher_is_fenced_after_resume(self):
        root = self.start('codex', 'complete')
        self.done(root)
        task = self.root / 'delayed.md'
        task.write_text('approval')
        gate = self.root / 'scope-gate'
        old = self.resume_with_gate(root, task, 'delayed', gate)
        pid = int(gate.with_suffix('.pid').read_text())
        try:
            self.assertFalse((self.scopes / old['scope']).exists())
            task.write_text('pending')
            self.cli('resume', root, '--task', str(task))
            pending = self.approval(root)
            current = self.state(root)
            self.assertNotEqual(current['generation'], old['generation'])
            gate.touch()
            self.until(lambda: not process_alive(pid))
            self.assertEqual(self.state(root), current)
            self.assertFalse(list((root / 'turns' / old['generation'] / 'approvals').iterdir()))
            self.cli('deny', root, pending.stem)
            self.assertEqual(self.done(root), 'deny')
        finally:
            try:
                os.killpg(pid, signal.SIGKILL)
            except ProcessLookupError:
                pass

    def test_large_assignment_is_delivered_intact(self):
        root = self.start('claude', 'x' * (1024 * 1024) + '\nlarge')
        self.assertEqual(self.done(root), 'complete large frame')

    def test_interrupt_and_stop_with_vendor_stdin_backpressure(self):
        for forced in (False, True):
            with self.subTest(forced=forced):
                marker = self.root / f'non-reader-{forced}'
                root = self.start('claude', 'x' * (1024 * 1024),
                                  '--env', 'BRIDGE_TEST_NOT_READING=' + str(marker))
                pid = int(self.until(lambda: marker.read_text() if marker.exists() else None))
                self.assertTrue(process_alive(pid))
                bridge_pid = self.state(root)['pid']
                if forced:
                    os.kill(bridge_pid, signal.SIGSTOP)
                try:
                    if not forced:
                        self.cli('interrupt', root)
                        result = self.cli('wait', root, '--timeout', '2', success=False)
                        self.assertEqual(result.returncode, 130)
                    stopped = json.loads(self.cli('stop', root, '--timeout', '0.1').stdout)
                    self.assertIn(stopped['status'], ('interrupted', 'failed') if forced else ('interrupted',))
                    self.assertEqual(stopped['cleanup'], 'verified')
                    self.until(lambda: not process_alive(pid))
                    self.cli('stop', root, '--timeout', '0')
                finally:
                    if forced and process_alive(bridge_pid):
                        os.kill(bridge_pid, signal.SIGCONT)

    def test_result_publication_has_one_commit_point(self):
        codex_reasons = {
            'result-error': 'Codex model was not found (modelNotFound).',
            **dict.fromkeys(('rpc-error', 'notification-error', 'raw-request-error'),
                            'Codex rejected the request as invalid (badRequest).'),
        }
        failures = ('eof', 'malformed', 'unsupported', 'duplicate')
        for vendor in ('codex', 'claude'):
            extra = ('unknown-response', *codex_reasons) if vendor == 'codex' else ('result-error',)
            scenarios = failures + extra
            for scenario in scenarios:
                with self.subTest(vendor=vendor, scenario=scenario):
                    root = self.start(vendor, scenario)
                    self.done(root, 'failed')
                    self.assertNotIn('final_file', self.state(root))
                    self.assertFalse((self.turn(root) / 'final.md').exists())
                    self.assertFalse(list((self.turn(root) / 'approvals').iterdir()))
                    if vendor == 'codex' and scenario in codex_reasons:
                        result = self.result(root)
                        tail = self.cli('tail', root).stdout
                        self.assertEqual(result['error'], codex_reasons[scenario])
                        events = [json.loads(line) for line in tail.splitlines()]
                        diagnostic, = [event for event in events if event.get('message') == result['error']]
                        self.assertNotIn('stage', diagnostic)
                        activity = (root / 'activity.log').read_text()
                        for private in ('fixture-private-native-body', 'fixture-native-credential',
                                        'Invalid request', 'Unsupported effort', 'does not exist'):
                            self.assertNotIn(private, activity)
                        for private in ('fixture-private-native-body', 'fixture-native-credential'):
                            self.assertNotIn(private, json.dumps(result))
                            self.assertNotIn(private, tail)
                    if scenario == 'unsupported':
                        reason = ('unsupported Codex server request: item/tool/requestUserInput' if vendor == 'codex'
                                  else 'unsupported Claude control request')
                        self.assertEqual(self.result(root)['error'], reason)
                        self.assertEqual(json.loads(self.cli('tail', root, '-n', '1').stdout)['message'], reason)
                    if scenario == 'duplicate':
                        events = list(map(json.loads, self.cli('tail', root).stdout.splitlines()))
                        canceled, = [event for event in events if event['type'] == 'approval_decision']
                        self.assertEqual(canceled['decision'], 'canceled')
                    if scenario == 'unknown-response':
                        error = json.loads(self.cli('tail', root, '-n', '1').stdout)
                        self.assertEqual(error['error_type'], 'KeyError')
                        self.assertNotIn('fixture-private-native-body', json.dumps(error))
                        self.assertNotIn('fixture-private-native-body', json.dumps(self.result(root)))
                        self.assertNotIn('fixture-private-native-body', (root / 'activity.log').read_text())
        for point, status, code in (('before', 'failed', 1), ('after', 'done', 0)):
            with self.subTest(point=point):
                self.env['BRIDGE_TEST_RESULT_CRASH'] = point
                try:
                    root = self.start('codex', 'complete')
                finally:
                    self.env.pop('BRIDGE_TEST_RESULT_CRASH')
                result = self.cli('wait', root, '--timeout', '4', success=(code == 0))
                self.assertEqual(result.returncode, code)
                state = json.loads(result.stdout)
                self.assertEqual(state['status'], status)
                self.assertTrue((self.turn(root) / 'final.md').exists())
                if point == 'before':
                    self.assertFalse('result_file' in state or 'final_file' in state)
                else:
                    self.assertEqual(Path(state['final_file']).read_text().strip(), 'started:complete')
                    self.assertEqual(self.result(root)['state'], 'done')
                self.cli('stop', root)
                self.assertEqual(self.result(root)['state'], status)
                self.assertEqual('final_file' in self.state(root), point == 'after')

    def test_stop_retires_bridge_suspended_after_publishing_done(self):
        self.env['BRIDGE_TEST_RESULT_CRASH'] = 'suspend'
        try:
            root = self.start('codex', 'complete', dirname='worker\t\x1b')
        finally:
            self.env.pop('BRIDGE_TEST_RESULT_CRASH')
        self.assertEqual(self.done(root), 'started:complete')
        published = self.state(root)
        pid = published['pid']
        try:
            stat_file = Path('/proc') / str(pid) / 'stat'
            self.until(lambda: stat_file.read_text().rsplit(') ', 1)[1].startswith('T '))
            result = self.result(root)
            status = json.loads(self.cli('status', root).stdout)
            self.assertEqual(status['cleanup'], 'unverified')
            self.assertEqual(json.loads(self.cli('wait', root).stdout)['cleanup'], 'unverified')
            self.assertTrue(process_alive(pid))
            late = self.cli('send', root, '--message', 'late', '--timeout', '0', success=False)
            self.assertEqual(late.returncode, 1)
            self.assertIn('resume --dir DIR --task FILE', late.stderr)
            self.assertNotIn(root.name, late.stderr)
            resumed = self.cli('resume', root, '--timeout', '0.1', success=False)
            self.assertEqual(resumed.returncode, 124)
            self.assertIn('worker lock', resumed.stderr)
            self.assertEqual(self.state(root), published)
            stopped = json.loads(self.cli('stop', root, '--timeout', '0.1').stdout)
            self.assertEqual(stopped['status'], 'done')
            self.assertEqual(stopped['cleanup'], 'verified')
            self.assertEqual(json.loads(self.cli('status', root).stdout)['cleanup'], 'verified')
            self.assertEqual(stopped['final_file'], published['final_file'])
            self.assertEqual(stopped['result_file'], published['result_file'])
            self.assertEqual(self.result(root), result)
            self.until(lambda: not process_alive(pid))
        finally:
            if process_alive(pid):
                os.kill(pid, signal.SIGCONT)

    def test_worker_gets_the_session_limit_and_needs_no_bus_variables(self):
        for name in ('XDG_RUNTIME_DIR', 'DBUS_SESSION_BUS_ADDRESS'):
            self.env.pop(name, None)
        # Skills of its own, so that the settings of this machine do not matter.
        skills, limits = self.root / 'skills', self.root / 'limits.json'
        shutil.copytree(BRIDGE.parent, skills / BRIDGE.parent.name)
        (skills / 'subyard-cleanup').mkdir()
        source = (BRIDGE.parents[1] / 'subyard-cleanup/agent-processes.py').read_text()
        (skills / 'subyard-cleanup/agent-processes.py').write_text(source.replace('/etc/subyard/session-limits.json', str(limits)))
        limits.write_text('{"memory": "50", "swap": "0"}')
        with patch.dict(globals(), BRIDGE=skills / BRIDGE.parent.name / BRIDGE.name):
            self.done(self.start('codex', 'complete'))
        runtime, bus, *arguments = (self.root / 'launch').read_text().splitlines()
        self.assertEqual((runtime, bus), (f'/run/user/{os.getuid()}', f'unix:path=/run/user/{os.getuid()}/bus'))
        total = int(re.search(r'MemTotal: +(\d+)', Path('/proc/meminfo').read_text())[1]) * 1024
        self.assertLessEqual({f'--property=MemoryHigh={total // 2 * 95 // 100}', f'--property=MemoryMax={total // 2}', '--property=MemorySwapMax=0', '--property=OOMPolicy=kill'},
                             set(arguments[:arguments.index('--')]))

    def test_stop_cleans_descendant_after_bridge_crash(self):
        for new_session in (False, True):
            with self.subTest(new_session=new_session):
                if new_session:
                    self.use_real_manager()
                self.check_scope_cleanup(new_session)

    def use_real_manager(self):
        if not (shutil.which('systemd-run') and shutil.which('systemctl')):
            self.skipTest('systemd user manager tools are unavailable')
        try:
            manager = subprocess.run(['systemctl', '--user', 'show', '--property=Version', '--value'],
                                     capture_output=True, timeout=3)
        except (OSError, subprocess.TimeoutExpired):
            self.skipTest('systemd user manager is unavailable')
        if manager.returncode != 0 or not manager.stdout.strip():
            self.skipTest('systemd user manager is unavailable')
        for command in ('systemd-run', 'systemctl'):
            (self.bin / command).unlink()

    def check_scope_cleanup(self, new_session):
        marker = self.root / f'descendant-pid-{new_session}'
        options = ['--env', 'BRIDGE_TEST_NEW_SESSION=1'] if new_session else []
        root = self.start('codex', 'pending', '--env', 'BRIDGE_TEST_DESCENDANT=' + str(marker), *options)
        self.approval(root)
        old = self.state(root)
        os.kill(old['pid'], signal.SIGKILL)
        self.until(lambda: marker.read_text().strip() if marker.exists() else None)
        pid = int(marker.read_text())

        def clean_up_descendant():
            if process_alive(pid):
                os.kill(pid, signal.SIGKILL)

        self.addCleanup(clean_up_descendant)
        self.assertTrue(process_alive(pid))
        # For a moment after its start the child still shows the environment of its parent.
        self.until(lambda: (Path('/proc') / str(pid) / 'environ').read_bytes() == b'')
        if new_session:
            self.assertEqual(os.getsid(pid), pid)
            self.assertIn(old['scope'], (Path('/proc') / str(pid) / 'cgroup').read_text())
        self.cli('stop', root)
        self.until(lambda: not process_alive(pid))
        self.assertEqual(self.state(root)['cleanup'], 'verified')

    def test_resume_after_bridge_crash_retires_pending_worker(self):
        root = self.start('claude', 'pending')
        request = self.approval(root)
        old = self.state(root)
        os.kill(old['pid'], signal.SIGKILL)
        self.until(lambda: json.loads(self.cli('status', root).stdout)['status'] == 'failed')
        (self.scopes / 'oom').touch()
        for command in (['status', root], ['wait', root, '--timeout', '5'], ['list', self.root, '--json']):
            answer = json.loads(self.cli(*command, success=command[0] != 'wait').stdout)
            self.assertIn('ran out of memory', (answer[0] if command[0] == 'list' else answer)['error'])
        slow_probe, started = self.scopes / 'slow-probe', time.monotonic()
        slow_probe.touch()
        self.cli('wait', root, '--timeout', '0', success=False)
        self.assertLess(time.monotonic() - started, 1)
        slow_probe.unlink()
        (self.scopes / 'oom').unlink()
        task = self.root / 'recovery.md'
        task.write_text('recovered')
        self.cli('resume', root, '--task', str(task))
        self.assertEqual(self.done(root), 'resumed:recovered')
        self.assertEqual(list((self.turn(root) / 'approvals').iterdir()), [])
        self.assertFalse((self.scopes / old['scope']).exists())
        events = list(map(json.loads, self.cli('tail', root).stdout.splitlines()))
        canceled, = [event for event in events if event['type'] == 'approval_decision']
        self.assertEqual((canceled['id'], canceled['decision']), (request.stem, 'canceled'))

    def test_stop_and_resume_refuse_unverified_cleanup(self):
        root = self.start('codex', 'pending')
        self.approval(root)
        old = self.state(root)
        os.kill(old['pid'], signal.SIGKILL)
        for failure in ('offline', 'busy'):
            with self.subTest(failure=failure):
                fault = self.scopes / failure
                fault.touch()
                try:
                    failed = self.cli('stop', root, success=False)
                    self.assertIn('Cleanup unverified', failed.stderr)
                    self.assertEqual(json.loads(failed.stdout)['cleanup'], 'unverified')
                    self.cli('resume', root, success=False)
                    self.assertEqual(self.state(root)['generation'], old['generation'])
                finally:
                    fault.unlink()
        self.cli('stop', root)
        self.assertEqual(self.state(root)['cleanup'], 'verified')

    def test_parent_exit_stops_only_its_own_workers(self):
        first, second = self.parent('claude', 'session-a'), self.parent('claude', 'session-b')
        mine, theirs = self.parent_start(first, 'claude', 'pending'), self.parent_start(second, 'codex', 'pending')
        plain = self.start('codex', 'pending')
        for root in (mine, theirs, plain):
            self.approval(root)
        self.assertEqual({key: self.state(mine)['parent'][key] for key in ('vendor', 'session', 'pid')},
                         {'vendor': 'claude', 'session': 'session-a', 'pid': first.process.pid})
        self.assertIsNone(self.state(plain)['parent'])
        listed = json.loads(first('list', self.root, '--mine', '--json'))
        self.assertEqual([worker['dir'] for worker in listed], [str(mine)])
        first.process.kill()
        self.done(mine, 'interrupted')
        cause = {'source': 'parent_exit', 'parent_vendor': 'claude', 'parent_pid': first.process.pid}
        self.assertEqual(self.result(mine)['cause'], cause)
        self.assertEqual(json.loads((mine / 'events.jsonl').read_text().splitlines()[-1])['cause'], cause)
        time.sleep(1.2)
        self.assertEqual([self.state(root)['status'] for root in (theirs, plain)], ['running', 'running'])
        self.assertIn('session_id', self.state(mine))
        (mine / 'task.md').write_text('complete')
        self.cli('resume', mine)
        self.assertEqual(self.done(mine), 'resumed:complete')
        # A reused parent PID with another start time is a gone parent.
        reused = self.parent('codex', 'thread-b', start='reused')
        root = self.parent_start(reused, 'codex', 'pending')
        self.done(root, 'interrupted')
        self.assertEqual(self.result(root)['cause']['source'], 'parent_exit')
        # A shared Codex server outlives its threads: notices go to the thread, no PID is watched.
        server = self.parent('codex', 'thread-s', start='server')
        root = self.parent_start(server, 'codex', 'complete')
        self.done(root)
        self.assertEqual({key: self.state(root)['parent'][key] for key in ('session', 'pid', 'start_time')},
                         {'session': 'thread-s', 'pid': None, 'start_time': None})

    def test_codex_parent_notices_are_retried_deduplicated_and_bounded(self):
        log = self.root / 'queue.jsonl'
        self.env['BRIDGE_TEST_QUEUE_LOG'] = str(log)
        parent = self.parent('codex', 'thread-a', BRIDGE_TEST_QUEUE_FAILS='1')
        root = self.parent_start(parent, 'claude', 'approval')
        generation = self.state(root)['generation']
        path = self.approval(root)
        self.until(lambda: self.notices(root).get(generation + ':approval-000001', {}).get('status') == 'sent')
        self.reply(path, 'allow')
        self.assertEqual(self.done(root), 'allow')
        self.until(lambda: self.notices(root).get(generation + ':done', {}).get('status') == 'sent')
        self.cli('status', root)
        notified = json.loads(self.cli('wait', root).stdout)['parent_notified']
        self.assertEqual({key: (record['status'], record['attempts']) for key, record in notified.items()},
                         {generation + ':approval-000001': ('sent', 2), generation + ':done': ('sent', 2)})
        calls = [json.loads(line) for line in log.read_text().splitlines()]
        self.assertEqual([call[:3] for call in calls], [['queue', '--thread', 'thread-a']] * 4)
        command = f'status --dir {root}'
        self.assertEqual([call[-1] for call in calls[::2]], [
            f'[subyard-bridge] worker {root.name} ({root}, generation {generation}) {status}; '
            f'read with: python3 {BRIDGE} {command}' for status in ('waiting for approval 000001', 'done')])
        self.assertEqual(calls[::2], calls[1::2])
        # A thread that keeps refusing gets a bounded number of attempts, then the parent uses wait or list.
        log.unlink()
        self.env['BRIDGE_TEST_QUEUE_FAILS'] = '99'
        refusing = self.parent('codex', 'thread-c')
        root = self.parent_start(refusing, 'codex', 'complete')
        key = self.state(root)['generation'] + ':done'
        self.until(lambda: not process_alive(self.state(root)['pid']))
        for _ in range(7):
            self.cli('status', root)
        self.assertEqual((self.notices(root)[key]['status'], self.notices(root)[key]['reason']),
                         ('refused', 'exit 1: Error: fixture queue failure'))
        self.assertEqual(len(log.read_text().splitlines()), 6)


if __name__ == '__main__':
    unittest.main()
