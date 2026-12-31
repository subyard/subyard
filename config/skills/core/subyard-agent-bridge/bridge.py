"""File-based cross-vendor workers using native stdio protocols."""

import argparse
from collections import deque
from contextlib import nullcontext, suppress
from datetime import UTC, datetime
import fcntl
import json
import math
import os
from pathlib import Path
import re
import selectors
import shlex
import shutil
import signal
import stat
import subprocess
import sys
import tempfile
import threading
import time
import urllib.parse
import uuid


EXIT_CODES = {'done': 0, 'failed': 1, 'interrupted': 130}
ACTIVE_STATES = ('launching', 'running')
RESUME_COMMAND = 'resume --dir {} --task FILE'
# --compact-window sets the native auto-compact threshold: a Claude environment value or a Codex config key.
COMPACT_SETTINGS = {'claude': 'CLAUDE_CODE_AUTO_COMPACT_WINDOW', 'codex': 'model_auto_compact_token_limit'}
CLEANUP_UNVERIFIED = 'Cleanup unverified. Could not verify that the systemd user scope is empty or gone.'
CODEX_SANDBOXES = {'read-only': 'readOnly', 'workspace-write': 'workspaceWrite',
                   'danger-full-access': 'dangerFullAccess'}
CODEX_FAMILIES = {'developer': 'sol', 'reviewer': 'astra', 'observer': 'luna'}
CLAUDE_MODELS = {'developer': 'opus', 'reviewer': 'opus', 'observer': 'haiku'}
CODEX_APPROVAL_TOOLS = {
    'item/commandExecution/requestApproval': 'commandExecution',
    'item/fileChange/requestApproval': 'fileChange',
    'item/permissions/requestApproval': 'permissions',
    'execCommandApproval': 'commandExecution',
    'applyPatchApproval': 'fileChange',
}
SECRET_NAME = r'token|secret|password|passwd|passphrase|credentials?|cookie|api[_-]?key|private[_-]?key|access[_-]?key|signing[_-]?key'
SECRET_ENV = re.compile(rf'(?:^|_)(?:{SECRET_NAME})(?:_|$)', re.IGNORECASE)
SECRET_HEADER = re.compile(r'(?i)(\b(?:(?:proxy-)?authorization[ \t]*[:=]|(?:set-)?cookie[ \t]*:))[^\r\n]*')
SECRET_TEXT = re.compile(
    rf'(?i)(\b(?:[a-z0-9]+[_-])*(?:{SECRET_NAME}|authorization)(?:[_-][a-z0-9]+)*["\x27]?\s*[:=]\s*)'
    r'(?:(?:basic|bearer)\s+)?(?:"(?:\\[^\r\n]|[^"\\\r\n])*"|\x27(?:\\[^\r\n]|[^\x27\\\r\n])*\x27|[^\s,;]+)'
    r'|\bbearer [\w.+/=-]+|\b(?:gh[pousr]_|github_pat_|sk-)[\w-]{16,}'
    r'|\beyJ[\w-]+\.eyJ[\w-]+\.[\w-]+')
# Bounded activity log: decisions and native protocol summaries, never message or prompt text.
# The previous generation is kept as activity.log.1, so the log holds at most twice the limit.
ACTIVITY_LOG = 'activity.log'
ACTIVITY_LIMIT = 128 * 1024
# Codex parent notices: run retries after these delays, then status, wait and resume retry at once.
NOTICE_DELAYS = (0.5, 1, 2)
NOTICE_ATTEMPTS = 6
NOTICE_TIMEOUT = 5
PRIVATE_KEY = re.compile(r'-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|\Z)',
                         re.DOTALL)


class BridgeError(ValueError):
    """A bridge-authored diagnostic safe to display."""


def event_redactor(env):
    values = {value for name, value in env.items() if SECRET_ENV.search(name)
              and not name.upper().endswith(('_FILE', '_PATH', '_DIR', '_SOCK')) and len(value) >= 8}
    exact = re.compile('|'.join(re.escape(value) for value in sorted(values, key=len, reverse=True))) if values else None

    def redact(text):
        text = PRIVATE_KEY.sub('[redacted]', text)
        text = SECRET_HEADER.sub(r'\1 [redacted]', text)
        if exact:
            text = exact.sub('[redacted]', text)
        return SECRET_TEXT.sub(lambda match: (match[1] or '') + '[redacted]', text)

    def redact_fields(value):
        if isinstance(value, str):
            return redact(value)
        if isinstance(value, list):
            return [redact_fields(item) for item in value]
        if isinstance(value, dict):
            return {redact(key): '[redacted]' if SECRET_ENV.fullmatch(key) else redact_fields(item)
                    for key, item in value.items()}
        return value

    return redact_fields


def codex_sandbox(mode):
    if mode not in CODEX_SANDBOXES:
        raise BridgeError('unknown Codex sandbox mode ' + json.dumps(mode))
    return CODEX_SANDBOXES[mode]


def codex_arguments(args):
    arguments = []
    sandbox = None
    args = iter(args)
    for arg in args:
        option, equals, value = arg.partition('=')
        if arg.startswith(('-s', '-c')) and not arg.startswith('--') and len(option) > 2:
            option, equals, value = arg[:2], '=', arg[2:]
        if option in ('-s', '--sandbox'):
            mode = value if equals else next(args, '')
            sandbox = codex_sandbox(mode)
            arguments.extend(['-c', 'sandbox_mode=' + json.dumps(mode)])
        elif option in ('-c', '--config'):
            config = value if equals else next(args, '')
            arguments.extend(['-c', config])
            key, _, setting = config.partition('=')
            if key.strip().strip('"\'') == 'sandbox_mode':
                sandbox = codex_sandbox(setting.strip().strip('"\''))
        else:
            arguments.append(arg)
    return arguments, sandbox


# Each CLI sets its own session marker for its tools; a worker must not inherit its parent's
# marker, or a nested start would name the grandparent instead of its own parent.
SESSION_MARKERS = ('CLAUDE_CODE_SESSION_ID', 'CLAUDE_PID', 'CODEX_THREAD_ID')


def worker_preamble(own):
    """Name the parent like a native subagent knows it; replies reach it only as the final message."""
    parent = ('a Claude Code session' if own.get('CLAUDE_CODE_SESSION_ID') else
              'a Codex session' if own.get('CODEX_THREAD_ID') else 'another agent session')
    return (f'You are a worker started by {parent}, your parent agent, through a bridge. Its messages '
            'arrive as user messages; it reads only your final message, so put your full report there.\n\n')


def parent_session_hint(env, own):
    """Name the starting agent's session as an OpenTelemetry resource attribute."""
    parent = own.get('CLAUDE_CODE_SESSION_ID') or own.get('CODEX_THREAD_ID')
    if not parent:
        return env
    key = 'subyard.parent_session.id'
    # Resource attribute values are percent-encoded; a nested start replaces the inherited link.
    kept = [item for item in env.get('OTEL_RESOURCE_ATTRIBUTES', '').split(',')
            if item.strip() and item.split('=', 1)[0].strip() != key]
    return {**env, 'OTEL_RESOURCE_ATTRIBUTES': ','.join([*kept, key + '=' + urllib.parse.quote(parent, safe='')])}


def reviewer_scratch(env):
    return str(Path(env.get('TMPDIR', '/tmp')).resolve())


def role_arguments(config, env):
    if config.get('role') != 'reviewer':
        return []
    cwd = config['cwd']
    scratch = reviewer_scratch(env)
    if cwd in ('/tmp', scratch) or Path(cwd) in Path('/tmp').parents or Path(cwd) in Path(scratch).parents:
        raise BridgeError('reviewer cwd must be distinct from temporary roots')
    if config['vendor'] == 'codex':
        filesystem = {'/tmp': 'write', scratch: 'write', cwd: 'read'}
        return ['-c', 'default_permissions="bridge-reviewer"',
                '-c', 'permissions.bridge-reviewer={extends=":read-only",filesystem={' + ','.join(
                    json.dumps(path) + '=' + json.dumps(mode) for path, mode in filesystem.items()) + '}}']
    # Bash is sandboxed; file tools use explicit deny rules for repository writes.
    settings = {'sandbox': {'enabled': True, 'failIfUnavailable': True,
                           'allowUnsandboxedCommands': False, 'excludedCommands': [],
                           'autoAllowBashIfSandboxed': False,
                           'filesystem': {'denyWrite': [cwd], 'allowWrite': ['/tmp', scratch]}},
                'permissions': {'deny': ['Edit(/' + cwd + '/**)']}}
    return ['--settings', json.dumps(settings)]


def add_usage(totals, usage):
    for key, value in usage.items():
        if type(value) is int:
            totals[key] = totals.get(key, 0) + value
    return totals


def private_open(path, flags, mode, *, require_private=True):
    fd = os.open(path, flags | os.O_NOFOLLOW | os.O_NONBLOCK, 0o600)
    try:
        info = os.fstat(fd)
        # Caller-supplied read-only inputs need only be regular files.
        if not stat.S_ISREG(info.st_mode) or (require_private and (
                info.st_uid != os.getuid() or info.st_mode & 0o077 or info.st_nlink != 1)):
            raise BridgeError('unsafe state file')
        return os.fdopen(fd, mode)
    except BaseException:
        os.close(fd)
        raise


def read(path):
    # Assignment and reply files can be supplied by the caller.
    with private_open(path, os.O_RDONLY, 'r', require_private=False) as stream:
        return stream.read()


def write(path, text):
    fd, temporary = tempfile.mkstemp(prefix='.bridge-', dir=path.parent)
    try:
        with os.fdopen(fd, 'w') as stream:
            os.fchmod(stream.fileno(), 0o600)
            stream.write(text)
            stream.flush()
            os.fsync(stream.fileno())
        os.replace(temporary, path)
    finally:
        if os.path.exists(temporary):
            os.unlink(temporary)


def repair_state_directory(path):
    """Give our own state directory mode 0700 through a pinned inode.

    O_PATH pins even a directory its owner cannot read. The skill ships without
    the shared safefs module; like safefs.repair_mode, a directory keeps its
    set-ID and sticky bits.
    """
    try:
        fd = os.open(path, os.O_PATH | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_CLOEXEC)
    except OSError:
        return
    try:
        info = os.fstat(fd)
        mode = stat.S_IMODE(info.st_mode)
        if stat.S_ISDIR(info.st_mode) and info.st_uid == os.getuid() and mode & 0o777 != 0o700:
            os.chmod(f'/proc/self/fd/{fd}', mode & 0o7000 | 0o700)
    finally:
        os.close(fd)


def directory(path, *, create=True):
    if create:
        try:
            path.mkdir(mode=0o700)
            path.chmod(0o700)
        except FileExistsError:
            pass
    repair_state_directory(path)
    info = path.lstat()
    if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.getuid() or info.st_mode & 0o077:
        raise BridgeError('state directories must be owned by you with mode 0700')


def locked(path, blocking=True):
    stream = private_open(path, os.O_CREAT | os.O_RDWR, 'w')
    try:
        os.fchmod(stream.fileno(), 0o600)
        fcntl.flock(stream, fcntl.LOCK_EX if blocking else fcntl.LOCK_EX | fcntl.LOCK_NB)
    except OSError:
        stream.close()
        raise
    return stream


def lock_until(path, deadline):
    while True:
        try:
            return locked(path, blocking=False)
        except BlockingIOError:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                return None
            time.sleep(min(0.02, remaining))


def claim_turn(root, generation):
    while True:
        state = json.loads(read(root / 'state'))
        if state['status'] != 'launching' or state['generation'] != generation:
            return None
        try:
            return locked(root / 'worker.lock', blocking=False)
        except BlockingIOError:
            time.sleep(0.02)


def append(path):
    return private_open(path, os.O_WRONLY | os.O_APPEND, 'a')


def timestamp():
    return datetime.now(UTC).isoformat(timespec='milliseconds')


def record_event(root, kind, **fields):
    with append(root / 'events.jsonl') as stream:
        stream.write(json.dumps({'type': kind, 'timestamp': timestamp(), **fields}) + '\n')


def trace(root, kind, **fields):
    """Append one entry to the bounded activity log; logging never fails the worker."""
    line = json.dumps({'timestamp': timestamp(), 'event': kind, **fields}, default=str) + '\n'
    path = root / ACTIVITY_LOG
    with suppress(OSError, ValueError):
        for rotated in (False, True):
            with private_open(path, os.O_CREAT | os.O_WRONLY | os.O_APPEND, 'a') as stream:
                os.fchmod(stream.fileno(), 0o600)
                size = os.fstat(stream.fileno()).st_size
                if not rotated and size and size + len(line) > ACTIVITY_LIMIT:
                    os.replace(path, path.with_name(ACTIVITY_LOG + '.1'))
                    continue
                stream.write(line)
                return


def short(value, limit=300):
    value = str(value)
    return value if len(value) <= limit else value[:limit - 3] + '...'


def pick(mapping, *keys):
    return {key: mapping[key] for key in keys if isinstance(mapping, dict) and mapping.get(key) is not None}


def exit_cause(child, timeout=2):
    """Describe how the native process ended, waiting briefly after its stream closed."""
    try:
        code = child.wait(timeout=timeout)
    except subprocess.TimeoutExpired:
        return {'process': 'running'}
    if code < 0:
        with suppress(ValueError):
            return {'exit_signal': signal.Signals(-code).name}
    return {'exit_code': code}


def cancel_approval(root, path):
    try:
        path.unlink()
    except FileNotFoundError:
        pass
    else:
        record_event(root, 'approval_decision', id=path.stem, decision='canceled')
    path.with_suffix('.reply').unlink(missing_ok=True)


def turn_dir(root, state):
    generation = state['generation']
    if not re.fullmatch(r'[0-9a-f]{32}', generation):
        raise BridgeError('invalid turn generation')
    return root / 'turns' / generation


def save_state(root, state):
    write(root / 'state', json.dumps(state) + '\n')


def publish_result(root, state, model, tokens=None, duration=None, answers=()):
    turn = turn_dir(root, state)
    result = {'state': state['status'], 'exit_code': EXIT_CODES[state['status']],
              'session_id': state.get('session_id'), 'vendor': state['vendor'],
              'model': model, 'duration_seconds': duration, 'tokens': tokens}
    if state.get('error'):
        result['error'] = state['error']
    if state.get('cause'):
        result['cause'] = state['cause']
    if 'model_fallback' in state:
        result['model_fallback'] = state['model_fallback']
    if state.get('background_tasks'):
        result['background_tasks'] = state['background_tasks']
    write(turn / 'result.json', json.dumps(result) + '\n')
    if state['status'] == 'done':
        write(turn / 'final.md', '\n\n'.join(answers) + '\n')
        state['final_file'] = str(turn / 'final.md')
    else:
        (turn / 'final.md').unlink(missing_ok=True)
    state['result_file'] = str(turn / 'result.json')
    save_state(root, state)


class Codex:
    def __init__(self, worker):
        self.w = worker
        self.requests = {}
        self.items = {}
        self.counter = 0
        self.sent = set()
        self.turn_error = None
        self.best_model = None
        self.model_cursors = set()
        self.arguments, self.sandbox = codex_arguments(worker.config.get('vendor_args', []))
        # Pin the complete reviewer profile after native overrides.
        self.arguments.extend(role_arguments(worker.config, worker.env))

    def request(self, method, params, callback=lambda result: None):
        self.counter += 1
        self.requests[self.counter] = (method, callback)
        self.w.send({'id': self.counter, 'method': method, 'params': params})

    def start(self):
        self.request('initialize', {'clientInfo': {'name': 'subyard-agent-bridge', 'version': '1'}},
                     self.initialized)

    def initialized(self, result):
        self.w.send({'method': 'initialized'})
        if session := self.w.state.get('session_id'):
            self.request('thread/resume', {'cwd': self.w.config['cwd'], 'threadId': session}, self.thread)
            return
        model = self.w.config['model']
        if not model and self.w.config.get('role'):
            self.request('model/list', {}, self.model_list)
        else:
            self.start_thread(model)

    def model_list(self, result):
        if not isinstance(result, dict) or not isinstance(result.get('data'), list):
            self.model_fallback('error')
            return
        family = CODEX_FAMILIES[self.w.config['role']]
        for entry in result['data']:
            if (not isinstance(entry, dict) or not isinstance(entry.get('model'), str)
                    or not isinstance(entry.get('hidden'), bool)):
                self.model_fallback('error')
                return
            model = entry['model']
            match = re.fullmatch(rf'gpt-([0-9]+(?:\.[0-9]+)*)-{family}', model)
            if match and not entry['hidden']:
                try:
                    version = tuple(map(int, match[1].split('.')))
                except ValueError:
                    self.model_fallback('error')
                    return
                candidate = (version, model)
                if self.best_model is None or candidate > self.best_model:
                    self.best_model = candidate
        cursor = result.get('nextCursor')
        if cursor is not None:
            if not isinstance(cursor, str) or not cursor or cursor in self.model_cursors:
                self.model_fallback('error')
                return
            self.model_cursors.add(cursor)
            self.request('model/list', {'cursor': cursor}, self.model_list)
        elif self.best_model:
            self.start_thread(self.best_model[1])
        else:
            self.model_fallback('no_match')

    def model_fallback(self, reason):
        self.w.state['model_fallback'] = reason
        self.w.save()
        self.start_thread()

    def start_thread(self, model=None):
        params = {'cwd': self.w.config['cwd']}
        if model:
            params['model'] = model
        self.request('thread/start', params, self.thread)

    def thread(self, result):
        session = result['thread']['id']
        if self.w.state.get('session_id') not in (None, session):
            raise BridgeError('Codex resumed a different session')
        sandbox = result.get('sandbox') or {}
        if self.w.config.get('role') == 'reviewer':
            profile = result.get('activePermissionProfile') or {}
            if (sandbox.get('type') != 'workspaceWrite'
                    or set(sandbox.get('writableRoots') or ()) != {'/tmp', reviewer_scratch(self.w.env)}
                    or profile.get('id') != 'bridge-reviewer' or profile.get('extends') != ':read-only'):
                raise BridgeError('Codex did not apply the reviewer permissions.')
        if self.sandbox and sandbox.get('type') != self.sandbox:
            raise BridgeError('Codex did not apply the requested sandbox.')
        self.w.model = result.get('model', self.w.model)
        self.w.state.update(session_id=session, model=self.w.model)
        queued = [self.w.root / 'inbox' / name for name in self.w.state.pop('carryover', [])]
        self.w.save()
        self.request('turn/start', {'threadId': self.w.state['session_id'],
                     'input': [{'type': 'text', 'text': text} for text in
                               [self.w.task, *(read(path) for path in queued)]],
                     'effort': self.w.config['effort']}, lambda result: self.turn(result, queued))

    def turn(self, result, queued):
        for path in queued:
            path.unlink()
        self.w.state['turn_id'] = result['turn']['id']
        self.w.save()

    def own(self, params):
        """Codex reports its own sub-agent threads on the same connection; only the worker thread counts."""
        session = self.w.state.get('session_id')
        return session is not None and isinstance(params, dict) and params.get('threadId') == session

    def summary(self, event, *, outgoing=False):
        params = event.get('params') if isinstance(event.get('params'), dict) else {}
        summary = pick(event, 'method')
        # Log only IDs of the bridge's own requests; native IDs and error messages can carry private text.
        if outgoing and 'method' in event:
            summary.update(pick(event, 'id'))
        elif not outgoing and 'method' not in event and event.get('id') in self.requests:
            summary.update(id=event['id'], request=self.requests[event['id']][0])
        summary.update(pick(params, 'threadId', 'turnId', 'expectedTurnId', 'itemId', 'willRetry'))
        result = event.get('result') if isinstance(event.get('result'), dict) else {}
        for key, fields in (('item', ('type', 'id', 'status')), ('turn', ('id', 'status')),
                            ('thread', ('id',))):
            if value := pick(params[key] if key in params else result.get(key), *fields):
                summary[key] = value
        error = params.get('error') if 'error' in params else event.get('error')
        if isinstance(error, dict):
            summary['error'] = pick(error, 'code', 'codexErrorInfo')
        if outgoing and result:
            summary['decision'] = short(result.get('decision', sorted(result)), 80)
        return summary

    def steer(self):
        if not self.w.state.get('turn_id'):
            return
        for path in sorted((self.w.root / 'inbox').glob('*.md')):
            if path.name not in self.sent:
                self.sent.add(path.name)
                self.request('turn/steer', {'threadId': self.w.state['session_id'],
                             'expectedTurnId': self.w.state['turn_id'],
                             'input': [{'type': 'text', 'text': read(path)}]},
                             lambda result, path=path: path.unlink())

    def interrupt(self):
        if self.w.state.get('turn_id'):
            self.request('turn/interrupt', {'threadId': self.w.state['session_id'],
                         'turnId': self.w.state['turn_id']})

    def error_message(self, error):
        if not isinstance(error, dict):
            return None
        info = error.get('codexErrorInfo')
        if info == 'modelNotFound':
            return 'Codex model was not found (modelNotFound).'
        if info == 'badRequest' or error.get('code') in (-32600, -32602):
            return 'Codex rejected the request as invalid (badRequest).'
        return None

    def approval(self, event):
        method, params = event['method'], event['params']
        item = self.items.get(params.get('itemId') or params.get('callId'), {})
        if method == 'item/permissions/requestApproval':
            # The native API has turn and session grants. Use the shorter scope.
            accept = {'permissions': params['permissions'], 'scope': 'turn'}
            decline = {'permissions': {}, 'scope': 'turn'}
        elif method in ('execCommandApproval', 'applyPatchApproval'):
            accept = {'decision': 'approved'}
            decline = {'decision': {'denied': {'rejection': 'Operator denied this request.'}}}
        else:
            offered = params.get('availableDecisions')
            accept = {'decision': 'accept'} if offered is None or 'accept' in offered else None
            # Codex accepts a decline even when the advertised options only include cancel.
            # Cancel aborts the turn, while decline rejects the action.
            decline = {'decision': 'decline'}

        def reply(allow, sent):
            if allow and accept is None:
                raise BridgeError('single-use approval unavailable')
            self.w.send({'id': event['id'], 'result': accept if allow else decline}, sent)

        self.w.approval(event, params.get('command') or item.get('command', ''),
                        params.get('reason') or '', CODEX_APPROVAL_TOOLS[method], reply,
                        item=item or None, method=method, cwd=params.get('cwd') or item.get('cwd'),
                        can_approve=accept is not None)

    def event(self, event):
        method = event.get('method')
        if method is None and 'id' in event:
            request, callback = self.requests.pop(event['id'])
            if request == 'model/list':
                callback(None if 'error' in event else event.get('result'))
                return
            if 'error' in event:
                if request == 'turn/steer':
                    # The inbox file has not been acknowledged. Deliver it on the next turn.
                    self.w.record('message_deferred')
                    return
                raise BridgeError(self.error_message(event['error']) or 'Codex request failed')
            callback(event['result'])
        elif method in CODEX_APPROVAL_TOOLS:
            self.approval(event)
        elif method in ('item/started', 'item/completed'):
            params = event['params']
            item = params['item']
            own = self.own(params)
            if item['type'] == 'agentMessage' and method == 'item/completed':
                if own:
                    self.w.message(item['text'])
                else:
                    self.w.trace('decision', action='ignore_subagent_message', thread_id=params.get('threadId'))
            elif item['type'] in ('commandExecution', 'fileChange', 'mcpToolCall'):
                thread = {} if own else {'thread_id': params.get('threadId')}
                self.w.record('tool', tool=item['type'], status=item.get('status'), stage=method, **thread)
                if method == 'item/started':
                    self.items[item['id']] = item
                else:
                    self.items.pop(item.get('id'), None)
        elif method == 'error':
            params = event['params']
            turn_id = params.get('turnId')
            reason = self.error_message(params.get('error'))
            if params.get('threadId') is not None and not self.own(params):
                self.w.record('subagent', method=method, thread_id=params['threadId'], turn_id=turn_id,
                              will_retry=params.get('willRetry'), message=reason)
            elif turn_id and not params.get('willRetry') and reason:
                self.turn_error = (turn_id, reason)
        elif method == 'turn/completed':
            params = event['params']
            turn = params['turn']
            status = turn['status']
            native = {'native_status': status, 'thread_id': params.get('threadId'), 'turn_id': turn.get('id')}
            if not self.own(params):
                # A sub-agent turn ends on its own or when the worker interrupts it; the worker turn continues.
                self.w.record('subagent', method=method, **native)
                self.w.trace('decision', action='ignore_subagent_turn_end', **native)
                return
            if turn.get('id') != self.w.state.get('turn_id') and self.w.state.get('turn_id'):
                self.w.trace('decision', action='ignore_stale_turn_end', current_turn=self.w.state['turn_id'], **native)
                return
            if status == 'failed':
                reason = self.error_message(turn.get('error'))
                if not reason and self.turn_error and self.turn_error[0] == turn.get('id'):
                    reason = self.turn_error[1]
                self.w.state['error'] = reason or 'Codex turn failed.'
                self.w.record('error', message=self.w.state['error'])
            self.w.outcome = {'completed': 'done', 'interrupted': 'interrupted', 'failed': 'failed'}[status]
            self.w.cause = {'source': 'native', **native}
            self.w.trace('decision', action='turn_end', outcome=self.w.outcome, cause=self.w.cause)
        elif method == 'thread/tokenUsage/updated':
            if self.own(event['params']):
                self.w.tokens = event['params']['tokenUsage']
        elif 'id' in event and method:
            self.w.record('unsupported_request', request=event)
            raise BridgeError('unsupported Codex server request: ' + self.w.redact(method))


class Claude:
    def __init__(self, worker):
        self.w = worker
        self.inflight = None
        self.answer_start = 0
        # The CLI reports each user message's lifecycle by our UUID: queued, started, completed.
        # A result between queued and started ends an earlier turn, such as a background task
        # notification on resume. Without a queued report, every result ends the turn.
        self.command = None
        self.phase = None
        self.held = None
        self.tasks = []

    def start(self):
        self.user(self.w.task)

    def user(self, text):
        self.answer_start = len(self.w.answers)
        self.command, self.phase, self.held = str(uuid.uuid4()), 'sent', None
        self.w.send({'type': 'user', 'uuid': self.command, 'message': {'role': 'user', 'content': [
            {'type': 'text', 'text': text}]}})

    def next_turn(self):
        self.inflight = next(iter(sorted((self.w.root / 'inbox').glob('*.md'))), None)
        if self.inflight:
            self.w.trace('decision', action='next_turn')
            self.user(read(self.inflight))
            return True
        return False

    def summary(self, event, *, outgoing=False):
        summary = pick(event, 'type', 'subtype', 'session_id', 'parent_tool_use_id', 'is_error', 'request_id',
                       'uuid', 'command_uuid', 'state', 'task_id', 'status')
        message = event.get('message')
        if isinstance(message, dict) and isinstance(message.get('content'), list):
            summary['blocks'] = [short(':'.join(filter(None, (block.get('type'), block.get('name')))), 80)
                                 for block in message['content'][:20] if isinstance(block, dict)]
        for key in ('request', 'response'):
            if value := pick(event.get(key), 'subtype', 'tool_name', 'request_id'):
                summary[key] = value
        return summary

    def interrupt(self):
        self.w.send({'type': 'control_request', 'request_id': 'interrupt-' + uuid.uuid4().hex,
                     'request': {'subtype': 'interrupt'}})
        self.report_tasks()

    def report_tasks(self):
        """Name background tasks still running at turn end; the next resume or stop ends them."""
        tasks = self.w.redact(self.tasks)
        self.w.state['background_tasks'] = tasks
        if tasks:
            self.w.record('background_tasks', tasks=tasks)

    def event(self, event):
        kind = event.get('type')
        if kind == 'control_request':
            request = event['request']
            if request['subtype'] != 'can_use_tool':
                raise BridgeError('unsupported Claude control request')
            inputs = request['input']
            self.w.approval(event, inputs.get('command', ''), request.get('decision_reason', ''),
                            request['tool_name'], lambda allow, sent: self.w.send({
                                'type': 'control_response', 'response': {
                                    'subtype': 'success', 'request_id': event['request_id'],
                                    'response': ({'behavior': 'allow', 'updatedInput': inputs} if allow else
                                                 {'behavior': 'deny', 'message': 'Operator denied this request.'})}}, sent),
                            method='can_use_tool', cwd=inputs.get('cwd'))
        elif kind == 'system' and event.get('subtype') == 'init':
            self.w.model = event.get('model', self.w.model)
            session = event['session_id']
            if self.w.state.get('session_id') not in (None, session):
                raise BridgeError('Claude resumed a different session')
            self.w.state['session_id'] = session
            self.w.save()
        elif kind == 'system' and event.get('subtype') == 'background_tasks_changed':
            self.tasks = [pick(task, 'task_id', 'task_type', 'description') for task in event.get('tasks') or ()]
        elif kind == 'command_lifecycle' and self.command and event.get('command_uuid') == self.command:
            state = event.get('state')
            if state == 'queued' and self.phase == 'sent':
                self.phase = 'queued'
            elif state == 'started':
                self.phase = 'started'
                self.answer_start = len(self.w.answers)
            elif state == 'completed':
                # Our message ended without a result after it started: use the held result, if any.
                self.turn_end(self.held or {})
        elif kind == 'assistant':
            # Task tool sub-agents stream their messages with the parent tool call ID.
            parent = event.get('parent_tool_use_id')
            for block in event['message']['content']:
                if block['type'] == 'text':
                    if parent:
                        self.w.trace('decision', action='ignore_subagent_message', parent_tool_use_id=parent)
                    else:
                        self.w.message(block['text'])
                elif block['type'] == 'tool_use':
                    self.w.record('tool', tool=block['name'], **({'parent_tool_use_id': parent} if parent else {}))
        elif kind == 'result':
            if self.phase == 'queued':
                self.held = event
                self.w.trace('decision', action='ignore_stale_turn_end', **self.native(event))
            else:
                self.turn_end(event)

    @staticmethod
    def native(event):
        return {'native_status': event.get('subtype'), 'is_error': bool(event.get('is_error')),
                'session_id': event.get('session_id')}

    def turn_end(self, event):
        self.command = self.phase = self.held = None
        if self.inflight:
            self.inflight.unlink()
            self.inflight = None
        if usage := event.get('usage'):
            self.w.tokens = add_usage(self.w.tokens or {}, usage)
        answer = event.get('result')
        answers = self.w.answers[self.answer_start:]
        if answer and (not answers or answer not in (answers[-1], '\n\n'.join(answers))):
            self.w.message(answer)
        self.w.outcome = 'failed' if event.get('is_error') or event.get('subtype') != 'success' else 'done'
        self.w.cause = {'source': 'native', **self.native(event)}
        self.report_tasks()
        self.w.trace('decision', action='turn_end', outcome=self.w.outcome, cause=self.w.cause)


class Worker:
    def __init__(self, root, state):
        self.root = root
        self.config = json.loads(read(root / 'config.json'))
        self.state = state
        self.turn = turn_dir(root, state)
        self.approvals = self.turn / 'approvals'
        self.task = read(self.turn / 'task.md')
        if self.config.get('role') == 'reviewer':
            self.task = 'Review read-only. Do not modify the repository. Write test/build outputs only in /tmp or TMPDIR.\n' + self.task
        elif self.config.get('role') == 'observer':
            self.task = 'Observe the assigned checks. Do not change repository sources.\n' + self.task
        self.task = worker_preamble(os.environ) + self.task
        inherited = {key: value for key, value in os.environ.items() if key not in SESSION_MARKERS}
        self.env = parent_session_hint({**inherited, **self.config.get('env', {})}, os.environ)
        self.redact = event_redactor(self.env)
        self.pending = {}
        self.replying = set()
        self.outgoing = deque()
        self.approval_ids = set()
        self.outcome = None
        self.answers = []
        self.model = self.state['model']
        self.tokens = None
        self.interrupted = False
        self.interrupt_cause = None
        self.cause = None
        self.parent_check = 0
        self.notifier = None
        self.adapter = Codex(self) if self.config['vendor'] == 'codex' else Claude(self)

    def save(self):
        self.state['pending_approvals'] = sorted(self.pending)
        save_state(self.root, self.state)

    def record(self, kind, **fields):
        record_event(self.root, kind, **self.redact(fields))

    def trace(self, kind, **fields):
        trace(self.root, kind, **self.redact(fields))

    def trace_frame(self, kind, event, outgoing=False):
        try:
            summary = self.adapter.summary(event, outgoing=outgoing)
        except Exception:
            # The log is diagnostic; an unexpected frame shape must not fail the worker.
            summary = {'summary': 'unavailable'}
        self.trace(kind, **summary)

    def interrupt_by(self, cause):
        self.interrupted = True
        self.interrupt_cause = self.interrupt_cause or cause

    def watch_parent(self):
        """About once a second: stop when the recorded parent session's process is gone; send owed notices."""
        if time.monotonic() < self.parent_check:
            return
        self.parent_check = time.monotonic() + 1
        parent = self.state.get('parent')
        if parent and parent.get('pid') and not parent_alive(parent):
            self.interrupt_by({'source': 'parent_exit', 'parent_vendor': parent['vendor'], 'parent_pid': parent['pid']})
        if owed_notices(self.state) and not (self.notifier and self.notifier.is_alive()):
            # Codex may be slow; approvals, steering and the parent check must not wait for it.
            self.notifier = threading.Thread(target=notify_parent, daemon=True, args=(
                self.root, {**self.state, 'pending_approvals': list(self.state['pending_approvals'])},
                time.monotonic() + 2 * NOTICE_TIMEOUT), kwargs={'timed': True})
            self.notifier.start()

    def interrupt_file(self):
        path = self.turn / 'interrupt'
        if not path.exists():
            return False
        requested = None
        with suppress(OSError, ValueError):
            requested = read(path).strip() or None
        self.interrupt_by({'source': 'interrupt_file', **({'requested_by': requested} if requested else {})})
        return True

    def message(self, text):
        self.answers.append(text)
        self.record('message', text=text)

    def send(self, event, sent=None):
        self.trace_frame('send', event, outgoing=True)
        if not self.outgoing:
            self.selector.register(self.child.stdin, selectors.EVENT_WRITE)
        self.outgoing.append((memoryview((json.dumps(event) + '\n').encode()), sent))

    def flush(self):
        frame, sent = self.outgoing[0]
        try:
            count = os.write(self.child.stdin.fileno(), frame)
        except BlockingIOError:
            return
        if count < len(frame):
            self.outgoing[0] = (frame[count:], sent)
            return
        self.outgoing.popleft()
        if not self.outgoing:
            self.selector.unregister(self.child.stdin)
        if sent:
            sent()

    def approval(self, request, command, reason, tool, reply, *, method, cwd=None, item=None, can_approve=True):
        request_id = request.get('request_id', request.get('id'))
        if not isinstance(request_id, (str, int)) or request_id in self.approval_ids:
            raise BridgeError('invalid or duplicate approval id')
        self.approval_ids.add(request_id)
        self.state['approval_sequence'] += 1
        # Persist the sequence before publication, so a crash cannot reuse a displayed ID.
        self.save()
        name = f'{self.state["approval_sequence"]:06d}'
        path = self.approvals / (name + '.json')
        # A reply must follow publication of this request, never preauthorize a future one.
        if os.path.lexists(path.with_suffix('.reply')):
            raise BridgeError('unsolicited approval reply')
        details = {'vendor': self.config['vendor'], 'tool': tool, 'method': method,
                   'command': command, 'reason': reason, 'request': request, 'item': item, 'can_approve': can_approve}
        if cwd or self.config['vendor'] == 'codex':
            details['cwd'] = cwd or self.config['cwd']
        details = self.redact(details)
        write(path, json.dumps(details) + '\n')
        self.pending[name] = reply
        record_event(self.root, 'approval', id=name, **details)
        self.save()

    def reply_sent(self, path, decision):
        name = path.stem
        path.with_suffix('.json').unlink()
        self.pending.pop(name)
        self.replying.remove(name)
        self.save()
        # Keep the reply visible until both the request file and pending ID are gone.
        path.unlink()
        self.record('approval_decision', id=name, decision=decision)

    def controls(self):
        self.watch_parent()
        self.interrupt_file()
        if self.interrupted:
            return
        for path in sorted(self.approvals.glob('*.reply')):
            name = path.stem
            if name in self.replying:
                continue
            if name not in self.pending:
                raise BridgeError('unsolicited approval reply')
            reply = self.pending[name]
            decision = read(path).strip()
            if decision not in ('allow', 'deny'):
                raise BridgeError('approval reply must be allow or deny')
            self.replying.add(name)
            reply(decision == 'allow', lambda path=path, decision=decision: self.reply_sent(path, decision))
        if isinstance(self.adapter, Codex):
            self.adapter.steer()

    def run(self):
        self.watch_parent()
        if self.interrupt_file() or self.interrupted:
            self.outcome = 'interrupted'
            self.cause = self.interrupt_cause
            return
        env = self.env
        executable = self.config.get('executable')
        if not executable:
            installed = '/usr/local/bin/' + self.config['vendor']
            executable = installed if Path(installed).is_file() else shutil.which(self.config['vendor'], path=env.get('PATH'))
        if not executable:
            raise BridgeError('worker executable missing')
        if self.config['vendor'] == 'codex':
            argv = [executable, *self.adapter.arguments, 'app-server']
        else:
            extra = role_arguments(self.config, env) + self.config.get('vendor_args', [])
            argv = [executable, '-p', '--input-format', 'stream-json', '--output-format', 'stream-json',
                    '--verbose', '--model', self.config['model'], '--effort', self.config['effort'],
                    *extra, '--permission-prompt-tool', 'stdio']
            if self.state.get('session_id'):
                argv.append('--resume=' + self.state['session_id'])
        for number in (signal.SIGTERM, signal.SIGINT):
            signal.signal(number, lambda number, _: self.interrupt_by(
                {'source': 'signal', 'signal': signal.Signals(number).name}))
        self.child = subprocess.Popen(argv, cwd=self.config['cwd'], stdin=subprocess.PIPE,
                                      stdout=subprocess.PIPE, env=env, bufsize=0)
        self.trace('spawn', vendor=self.config['vendor'], pid=self.child.pid,
                   resume=bool(self.state.get('session_id')))
        self.selector = selectors.DefaultSelector()
        os.set_blocking(self.child.stdin.fileno(), False)
        self.selector.register(self.child.stdout, selectors.EVENT_READ)
        buffer = b''
        try:
            self.save()
            self.adapter.start()
            while not self.outcome:
                self.controls()
                if self.interrupted:
                    # An interrupt cannot overtake a partially sent JSON frame.
                    if not self.outgoing:
                        self.adapter.interrupt()
                        if self.outgoing:
                            self.flush()
                    self.outcome = 'interrupted'
                    self.cause = self.interrupt_cause
                    self.trace('decision', action='interrupt', cause=self.cause)
                    break
                for key, events in self.selector.select(0.1):
                    if self.outcome:
                        break
                    if events == selectors.EVENT_WRITE:
                        self.flush()
                        continue
                    chunk = os.read(key.fileobj.fileno(), 65536)
                    if not chunk:
                        self.cause = {'source': 'stream_closed', **exit_cause(self.child)}
                        raise BridgeError('worker stream closed before completion')
                    buffer += chunk
                    while b'\n' in buffer and not self.outcome:
                        frame, buffer = buffer.split(b'\n', 1)
                        if len(frame) > 16 * 1024 * 1024:
                            raise BridgeError('worker frame too large')
                        event = json.loads(frame)
                        method = event.get('method') if isinstance(event, dict) else None
                        if not (isinstance(method, str) and method.endswith(('Delta', '/delta'))):
                            self.trace_frame('recv', event)
                        self.adapter.event(event)
                    if len(buffer) > 16 * 1024 * 1024:
                        raise BridgeError('worker frame too large')
                if self.outcome == 'done':
                    if self.pending:
                        raise BridgeError('worker completed with unanswered approvals')
                    # Serialize the last inbox scan and terminal publication with send.
                    with locked(self.root / 'inbox.lock'):
                        if self.config['vendor'] == 'claude' and self.adapter.next_turn():
                            self.outcome = None
                        else:
                            self.finish()
        finally:
            self.selector.close()
            self.child.stdin.close()
            self.child.stdout.close()

    def finish(self):
        for name in self.pending:
            cancel_approval(self.root, self.approvals / (name + '.json'))
        self.state.update(status=self.outcome or 'failed', pending_approvals=[],
                          cause=self.redact(self.cause or {'source': 'unknown'}))
        # The terminal event and log entry precede the result, which is what wait and readers observe.
        with suppress(OSError, ValueError):
            self.record(self.state['status'], cause=self.state['cause'])
        self.trace('decision', action='publish', status=self.state['status'], cause=self.state['cause'])
        publish_result(self.root, self.state, self.model, self.tokens,
                       round(time.time() - self.state['started_at'], 3), self.answers)


def process_stat(pid):
    try:
        fields = Path(f'/proc/{pid}/stat').read_text().rsplit(') ', 1)[1].split()
        return None if fields[0] == 'Z' else fields
    except (FileNotFoundError, ProcessLookupError):
        return None


def process_identity(pid):
    fields = process_stat(pid)
    return fields and fields[19]


def process_executable(pid):
    try:
        return os.readlink(f'/proc/{pid}/exe').removesuffix(' (deleted)')
    except OSError:
        return None


def process_arguments(pid):
    try:
        return Path(f'/proc/{pid}/cmdline').read_bytes().split(b'\0')[1:]
    except OSError:
        return []


def parent_link(env):
    """Name the nearest ancestor agent session: Claude by CLAUDE_PID, Codex by its executable.

    A Codex app or exec server serves many threads and outlives each, so its PID is not watched.
    """
    claude, claude_pid, thread = env.get('CLAUDE_CODE_SESSION_ID'), env.get('CLAUDE_PID'), env.get('CODEX_THREAD_ID')
    pid = os.getppid()
    for _ in range(64):
        fields = pid > 1 and process_stat(pid)
        start = fields and process_identity(pid)
        if not start:
            return None
        if claude and claude_pid == str(pid):
            return dict(vendor='claude', session=claude, pid=pid, start_time=start)
        if thread and Path(executable := process_executable(pid) or '').name == 'codex':
            server = {b'app-server', b'exec-server'} & set(process_arguments(pid))
            return dict(vendor='codex', session=thread, pid=None if server else pid,
                        start_time=None if server else start, codex_exe=executable)
        pid = int(fields[1])
    return None


def parent_alive(parent):
    return process_identity(parent['pid']) == parent['start_time']


def notice_text(root, state, event):
    name = ''.join(char if char.isprintable() else '?' for char in str(state.get('name', root.name)))
    folder = shlex.quote(str(root))
    status = 'waiting for approval ' + event[len('approval-'):] if event.startswith('approval-') else event
    return (f'[subyard-bridge] worker {name} ({folder}, generation {state["generation"]}) {status}; read with: '
            f'python3 {shlex.quote(str(Path(__file__).resolve()))} status --dir {folder}')


def send_notice(parent, text, timeout):
    """Queue one message for the Codex parent thread; return None or the failure reason."""
    executable = parent.get('codex_exe')
    if not executable or not os.access(executable, os.X_OK):
        # A self-updated Codex removes its previous versioned executable.
        executable = shutil.which('codex')
    if not executable:
        return 'Codex executable unavailable'
    try:
        result = subprocess.run([executable, 'queue', '--thread', parent['session'], '--message', text],
                                stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=timeout)
    except (OSError, subprocess.TimeoutExpired) as error:
        return type(error).__name__
    if result.returncode == 0:
        return None
    line = (result.stderr.strip().splitlines() or [''])[-1]
    return short(event_redactor(os.environ)(f'exit {result.returncode}: {line}'), 200)


def owed_notices(state):
    """Codex parents get one notice per generation for the terminal status and for each pending approval."""
    if (state.get('parent') or {}).get('vendor') != 'codex' or not state.get('generation'):
        return []
    if state['status'] in EXIT_CODES:
        return [state['status']]
    return ['approval-' + name for name in state.get('pending_approvals', ())] if state['status'] == 'running' else []


def notify_parent(root, state, deadline, *, timed=False):
    """Send each owed notice until it is sent, within the monotonic deadline; a failed send is never fatal.

    The run retries with backoff (``timed``), sleeping without the lock; status, wait and resume
    retry an unsent notice once. Delivery is at least once.
    """
    owed = owed_notices(state)
    while owed:
        wake = None
        with suppress(OSError, ValueError, KeyError, TypeError):
            lock = lock_until(root / 'notice.lock', deadline)
            if lock is None:
                return
            with lock:
                path = root / 'notices.json'
                notices = json.loads(read(path)) if path.exists() else {}
                for event in owed:
                    record = notices.setdefault(state['generation'] + ':' + event, {'status': 'pending', 'attempts': 0})
                    delay = record.get('retry_at', 0) - time.time() if timed else 0
                    remaining = deadline - time.monotonic()
                    if record['status'] != 'pending' or remaining <= 0:
                        continue
                    if delay > 0:
                        wake = min(wake or delay, delay)
                        continue
                    reason = send_notice(state['parent'], notice_text(root, state, event), min(NOTICE_TIMEOUT, remaining))
                    record['attempts'] += 1
                    record.pop('retry_at', None)
                    if reason is None:
                        record.update(status='sent', reason=None)
                    elif record['attempts'] >= NOTICE_ATTEMPTS:
                        record.update(status='refused', reason=reason)
                    else:
                        delay = NOTICE_DELAYS[min(record['attempts'], len(NOTICE_DELAYS)) - 1]
                        record.update(reason=reason, retry_at=time.time() + delay)
                        wake = min(wake or delay, delay)
                    write(path, json.dumps(notices) + '\n')
        if not timed or wake is None or wake > deadline - time.monotonic():
            return
        time.sleep(wake)


def snapshot(root):
    path = root / 'state'
    while True:
        raw = read(path)
        state = json.loads(raw)
        if state['status'] not in ACTIVE_STATES:
            break
        pid, start = state.get('pid'), state.get('process_start')
        if pid and start and process_identity(pid) == start:
            break
        if read(path) == raw:
            error = 'Bridge process exited without a terminal state.'
            if memory_limit_reached(state):
                error = 'The worker ran out of memory and was ended with everything it had started.'
            state.setdefault('cause', {'source': 'bridge_exit', 'previous_status': state['status']})
            state.update(status='failed', pending_approvals=[], cleanup='unverified', error=state.get('error', error))
            break
    state['queued_messages'] = sorted(path.name for path in (root / 'inbox').glob('*.md'))
    return state


def unanswered_approvals(root, state):
    requests = []
    for name in state['pending_approvals']:
        path = turn_dir(root, state) / 'approvals' / (name + '.json')
        reply = path.with_suffix('.reply')
        if os.path.lexists(reply):
            continue
        try:
            request = json.loads(read(path))
        except FileNotFoundError:
            continue
        if 'method' not in request:
            # An already-running worker may still write the old, unredacted record.
            env = json.loads(read(root / 'config.json')).get('env', {})
            request = event_redactor({**os.environ, **env})(request)
        if not os.path.lexists(reply):
            requests.append({**request, 'id': name, 'file': str(path)})
    return requests


def approval_view(root, state):
    requests = unanswered_approvals(root, state)
    state['pending_approvals'] = [request['id'] for request in requests]
    state['approval_requests'] = requests


def approval_summary(approval):
    def shorten(value):
        value = str(value)
        return value if len(value) <= 160 else value[:157] + '...'

    native = approval.get('request') or {}
    params = native.get('params') or {}
    item = approval.get('item') or {}
    inputs = (native.get('request') or {}).get('input') or {}
    permissions = params.get('permissions') or params.get('additionalPermissions') or {}
    filesystem = permissions.get('fileSystem') or {}
    summary = {'method': shorten(approval.get('method') or native.get('method') or approval.get('tool') or 'approval')}
    if command := approval.get('command'):
        summary['command'] = shorten(shlex.join(map(str, command)) if isinstance(command, list) else command)
    paths = [*(params.get('fileChanges') or {}), *(change.get('path') for change in item.get('changes', [])),
             *(filesystem.get('read') or []), *(filesystem.get('write') or []), params.get('grantRoot'),
             inputs.get('file_path') or inputs.get('path')]
    for entry in filesystem.get('entries') or []:
        path = entry.get('path') or {}
        paths.append(path.get('path') or path.get('pattern'))
    paths = list(dict.fromkeys(path for path in paths if isinstance(path, str) and path))
    if paths:
        summary['paths'] = [shorten(path) for path in paths[:3]]
        if len(paths) > 3:
            summary['paths'].append(f'+{len(paths) - 3} more')
    if network := params.get('networkApprovalContext'):
        if endpoint := ' '.join(filter(None, (network.get('protocol'), network.get('host')))):
            summary['network'] = shorten(endpoint)
    if reason := approval.get('reason'):
        summary['reason'] = shorten(reason)
    return summary


def manager_env():
    # A terminal of a service may lack the variables that name the user's service manager.
    runtime = f'/run/user/{os.getuid()}'
    return {'XDG_RUNTIME_DIR': runtime, 'DBUS_SESSION_BUS_ADDRESS': f'unix:path={runtime}/bus', **os.environ}


def scope_command(*args, timeout=10):
    return subprocess.run(['systemctl', '--user', *args], stdin=subprocess.DEVNULL, env=manager_env(),
                          capture_output=True, text=True, timeout=timeout)


def memory_limit():
    """The limit that every agent session gets; the worker starts without it when it is unavailable."""
    owner = Path(__file__).resolve().parent.parent / 'subyard-cleanup/agent-processes.py'
    try:
        result = subprocess.run(['/usr/bin/python3', '-IS', str(owner), 'limits'], stdin=subprocess.DEVNULL,
                                capture_output=True, text=True, timeout=5, check=True)
        return ['--property=' + line for line in result.stdout.splitlines()]
    except (OSError, subprocess.SubprocessError) as error:
        reason = (getattr(error, 'stderr', None) or str(error)).strip().splitlines()[-1]
        print(f'No memory limit for this worker: {reason}', file=sys.stderr)
        return []


def memory_limit_reached(state):
    with suppress(OSError, subprocess.TimeoutExpired):
        return bool(state.get('scope')) and \
            scope_command('show', '--property=Result', state['scope']).stdout.strip() == 'Result=oom-kill'
    return False


def scope_stopped(root, state, *, terminate=False, deadline=None):
    scope = state.get('scope')
    if not scope or scope != 'subyard-bridge-' + turn_dir(root, state).name + '.scope':
        return False
    try:
        if terminate:
            scope_command('stop', scope)
        remaining = 10 if deadline is None else min(10, deadline - time.monotonic())
        if remaining <= 0:
            return False
        result = scope_command('show', '--property=LoadState,ActiveState,ControlGroup', scope, timeout=remaining)
        properties = dict(line.split('=', 1) for line in result.stdout.splitlines() if '=' in line)
        if result.returncode != 0 or properties.get('ActiveState') not in ('inactive', 'failed'):
            return False
        group = properties.get('ControlGroup')
        if group is None or properties.get('LoadState') not in ('loaded', 'not-found'):
            return False
        if not group:
            return True
        events = Path('/sys/fs/cgroup') / group.lstrip('/') / 'cgroup.events'
        try:
            return 'populated 0' in events.read_text().splitlines()
        except FileNotFoundError:
            return True
    except (OSError, subprocess.TimeoutExpired):
        return False


def publish_failure(root, state, deadline=None):
    path = root / 'inbox.lock'
    lock = locked(path) if deadline is None else lock_until(path, deadline)
    if lock is None:
        return False
    with lock:
        with suppress(OSError, ValueError):
            record_event(root, state['status'], cause=state.get('cause'))
        trace(root, 'decision', action='publish', status=state['status'], cause=state.get('cause'))
        publish_result(root, state, state.get('model'))
    return True


def recover(root, state, deadline, stopped=False):
    if state.get('cleanup') == 'verified' or (not state.get('scope') and not state.get('error')):
        return True
    if state.get('scope'):
        # Publish the fence and failure result before contacting the manager. A
        # delayed _run can enter this scope but cannot start the vendor.
        if not state.get('result_file') and not publish_failure(root, state, deadline):
            print('Timed out waiting for the bridge inbox lock.', file=sys.stderr)
            return False
        if stopped or scope_stopped(root, state, terminate=True):
            for path in sorted((turn_dir(root, state) / 'approvals').iterdir()):
                if path.suffix == '.json':
                    cancel_approval(root, path)
                elif path.suffix == '.reply':
                    path.unlink(missing_ok=True)
            state['cleanup'] = 'verified'
            save_state(root, state)
            return True
    print(CLEANUP_UNVERIFIED, file=sys.stderr)
    return False


def launch(root, state, config, task, deadline):
    config.setdefault('name', root.name)
    lock = lock_until(root / 'worker.lock', deadline)
    if lock is None:
        print('Timed out waiting for the bridge worker lock; use stop to recover.', file=sys.stderr)
        return 124
    with lock:
        if not recover(root, state, deadline):
            return 1
        # Keep the last model for status and failure results.
        model = state.get('model', config['model'])
        generation = uuid.uuid4().hex
        scope = 'subyard-bridge-' + generation + '.scope'
        state = dict(session_id=state['session_id'], approval_sequence=state['approval_sequence'],
                     status='launching', pid=os.getpid(), process_start=process_identity(os.getpid()),
                     turn_id=None, pending_approvals=[], generation=generation, scope=scope,
                     cleanup='unverified', vendor=config['vendor'], name=config['name'],
                     model=model, started_at=time.time(), parent=parent_link(os.environ))
        directory(root / 'turns')
        turn = turn_dir(root, state)
        directory(turn)
        directory(turn / 'approvals')
        write(turn / 'task.md', task)
        write(root / 'task.md', task)
        write(root / 'config.json', json.dumps(config) + '\n')
        if config['vendor'] == 'codex':
            state['carryover'] = sorted(path.name for path in (root / 'inbox').glob('*.md'))
        for name in ('events.jsonl', 'bridge.log'):
            if not (root / name).exists():
                write(root / name, '')
        save_state(root, state)
        try:
            with append(root / 'bridge.log') as log:
                child = subprocess.Popen(['systemd-run', '--user', '--scope', '--quiet',
                                          '--unit=' + scope, '--property=TimeoutStopSec=2s', *memory_limit(), '--',
                                          sys.executable, str(Path(__file__).resolve()), '_run', '--dir', str(root),
                                          '--generation', generation],
                                         stdin=subprocess.DEVNULL, stdout=log, stderr=log, env=manager_env(),
                                         start_new_session=True)
        except (OSError, BridgeError) as error:
            reason = str(error) if isinstance(error, BridgeError) else 'Systemd user scope launcher could not start.'
            # Keep the refusal in the launching state until the inbox lock allows terminal publication.
            state.update(error=reason, cause={'source': 'launch', 'error': reason})
            save_state(root, state)
            state['status'] = 'failed'
            published = publish_failure(root, state, deadline)
            if isinstance(error, BridgeError):
                with suppress(OSError, BridgeError):
                    record_event(root, 'error', message=reason)
            if not published:
                print('Launch failed and the bridge inbox lock timed out; use stop to recover.', file=sys.stderr)
                return 124
            raise
        state.update(pid=child.pid, process_start=process_identity(child.pid))
        save_state(root, state)
        trace(root, 'launch', generation=generation, resume=bool(state['session_id']), launcher_pid=child.pid)
    print(json.dumps({'status': 'launching', 'pid': child.pid, 'dir': str(root)}))
    return 0


def wait(root, deadline, stopping=False):
    while True:
        state = snapshot(root)
        if not stopping:
            approval_view(root, state)
        if state['status'] not in ACTIVE_STATES:
            return state, EXIT_CODES[state['status']]
        if not stopping and state['pending_approvals']:
            return state, 2
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            return state, 124
        time.sleep(min(0.1, remaining))


def stop(root, deadline):
    state = snapshot(root)
    if state['status'] in ACTIVE_STATES:
        write(turn_dir(root, state) / 'interrupt', 'stop\n')
        trace(root, 'stop', action='interrupt_requested', status=state['status'])
    state, _ = wait(root, deadline, stopping=True)
    lock_path = root / 'worker.lock'
    lock = lock_until(lock_path, deadline)
    forced = lock is None
    if forced:
        if not scope_stopped(root, state, terminate=True):
            print(CLEANUP_UNVERIFIED, file=sys.stderr)
            return snapshot(root), 1
        lock = lock_until(lock_path, deadline)
        if lock is None:
            print('Scope stopped, but worker state is still locked.', file=sys.stderr)
            return snapshot(root), 1
    with lock:
        state = snapshot(root)
        if state['status'] in ACTIVE_STATES:
            # A launcher may still be waiting to enter its scope. The worker
            # lock and terminal state fence it off from starting the vendor.
            state.update(status='interrupted', pending_approvals=[],
                         cause={'source': 'stop', 'previous_status': state['status']})
        if forced and not state.get('result_file'):
            # The turn did not end within the timeout; stop terminated its scope.
            state['cause'] = {'source': 'stop_timeout', 'previous': state.get('cause')}
        recovered = recover(root, state, deadline, stopped=forced)
    return state, 0 if recovered else 1


def worker_view(root, state, deadline=None):
    if state['status'] in EXIT_CODES:
        state['cleanup'] = 'verified' if scope_stopped(root, state, deadline=deadline) else 'unverified'
    state['activity_log'] = str(root / ACTIVITY_LOG)
    with suppress(OSError, ValueError):
        state['parent_notified'] = json.loads(read(root / 'notices.json'))
    return state


def print_worker_table(workers):
    columns = ('name', 'vendor', 'status', 'cleanup', 'dir')
    rows = [tuple(column.upper() for column in columns)]
    for state in workers:
        rows.append(tuple(''.join(char if char.isprintable() else repr(char)[1:-1]
                                  for char in str(state.get(column, '-'))) for column in columns))
    widths = [max(map(len, column)) for column in zip(*rows)]
    for row in rows:
        print('  '.join(cell.ljust(width) for cell, width in zip(row, widths)).rstrip())


def parse_args():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest='command', required=True, metavar='COMMAND')
    descriptions = {
        'start': 'Start a worker in a new state directory.',
        'resume': 'Continue a finished or stopped worker in the same session.',
        'send': 'Send a message to an active turn.',
        'interrupt': 'Request interruption of the active turn.',
        'stop': 'Interrupt the worker and verify scope cleanup.',
        'status': 'Show the current worker state.',
        'wait': 'Wait for completion or a pending approval.',
        'tail': 'Show recent messages, tool events, approvals, and errors.',
        'approvals': 'List pending approval requests.',
        'approve': 'Allow a pending request once.',
        'deny': 'Deny a pending request.',
        'list': 'List workers below a parent directory.',
    }
    for name, description in descriptions.items():
        command = commands.add_parser(name, help=description, description=description)
        if name == 'list':
            command.add_argument('--root', '--dir', type=Path, required=True, help='parent of worker directories')
            command.add_argument('--json', action='store_true', help='show full worker records as JSON')
            command.add_argument('--mine', action='store_true', help='only workers started or resumed by this session')
        else:
            command.add_argument('--dir', type=Path, required=True, help='worker state directory')
        if name in ('approve', 'deny'):
            command.add_argument('id', help='pending approval ID')
        if name in ('start', 'resume'):
            command.add_argument('--task', type=Path, help='assignment file (defaults to task.md in the state directory)')
        if name not in ('list', 'status', 'tail', 'approvals'):
            command.add_argument('--timeout', type=float, default=60,
                                 help='maximum wait seconds (default: 60)')
        if name == 'start':
            command.add_argument('--vendor', choices=['codex', 'claude'], required=True)
            command.add_argument('--cwd', type=Path, required=True)
            command.add_argument('--model')
            command.add_argument('--effort')
            command.add_argument('--role', choices=['developer', 'reviewer', 'observer'])
            command.add_argument('--name')
            command.add_argument('--env', action='append', default=[], metavar='K=V')
            command.add_argument('--compact-window', type=int, metavar='TOKENS',
                                 help='auto-compact the worker context at this many tokens')
            command.add_argument('--executable', type=Path,
                                 help='explicit native CLI path (otherwise /usr/local/bin, then PATH)')
            command.epilog = 'Pass native vendor arguments after --.'
        if name == 'resume':
            command.epilog = f'Run {RESUME_COMMAND.format("DIR")}.'
        if name == 'send':
            command.add_argument('--message', help='send text; defaults to stdin')
        if name == 'tail':
            command.add_argument('-n', type=int, default=20, help='number of summarized events')
    internal = commands.add_parser('_run')
    internal.add_argument('--dir', type=Path, required=True)
    internal.add_argument('--generation', required=True)
    arguments = sys.argv[1:]
    separator = arguments.index('--') if '--' in arguments else len(arguments)
    args = parser.parse_args(arguments[:separator])
    if hasattr(args, 'timeout') and (args.timeout < 0 or not math.isfinite(args.timeout)):
        raise BridgeError('timeout must be finite and nonnegative')
    vendor_args = arguments[separator + 1:]
    if vendor_args and args.command != 'start':
        raise BridgeError('vendor arguments are set at start and retained on resume')
    return args, vendor_args


def start_config(args, vendor_args, root):
    """Return the worker configuration, the assignment and every independent start refusal, in stable order."""
    refusals, task = [], None
    if (root / 'state').exists():
        refusals.append('worker already exists; use resume')
    try:
        task = read(args.task or root / 'task.md')
    except FileNotFoundError:
        refusals.append('start requires an assignment file. Supply --task FILE or put task.md in the worker directory.')
    except (OSError, ValueError):
        # Includes symlinks, non-regular files, unreadable files and invalid text.
        refusals.append('The assignment file must be a readable regular text file, not a symlink.')
    if args.role:
        if args.vendor == 'claude':
            args.model = args.model or CLAUDE_MODELS[args.role]
        args.effort = args.effort or ('medium' if args.role == 'observer' else 'high')
    if not args.role and (not args.model or not args.effort):
        refusals.append('start requires --role or explicit --model and --effort')
    cwd = args.cwd.is_dir()
    if not cwd:
        refusals.append('worker cwd is not a directory')
    env = {}
    entries = [entry.partition('=') for entry in args.env]
    valid_env = all(separator and key and '\0' not in key + value for key, separator, value in entries)
    if valid_env:
        env = {key: value for key, _, value in entries}
    else:
        refusals.append('invalid environment override')
    native, sandbox = [], None
    if args.vendor == 'codex':
        try:
            native, sandbox = codex_arguments(vendor_args)
        except BridgeError as error:
            refusals.append(str(error))
    if args.role == 'reviewer' and args.vendor == 'codex' and sandbox:
        refusals.append('An explicit --sandbox or sandbox_mode conflicts with --role reviewer, '
                        'which fixes the sandbox.')
    if args.compact_window is not None:
        if args.compact_window <= 0:
            refusals.append('--compact-window must be a positive number of tokens.')
        explicit = ([key for key, _, _ in entries] if args.vendor == 'claude' else
                    [setting.partition('=')[0].strip().strip('"\'')
                     for option, setting in zip(native, native[1:]) if option == '-c'])
        if COMPACT_SETTINGS[args.vendor] in explicit:
            refusals.append(f'An explicit {COMPACT_SETTINGS[args.vendor]} conflicts with --compact-window.')
    if args.compact_window and args.vendor == 'claude':
        env[COMPACT_SETTINGS['claude']] = str(args.compact_window)
    elif args.compact_window:
        vendor_args = [*vendor_args, '-c', f'{COMPACT_SETTINGS["codex"]}={args.compact_window}']
    config = dict(vendor=args.vendor, model=args.model, effort=args.effort, cwd=str(args.cwd.resolve()),
                  role=args.role, name=args.name or root.name, env=env, vendor_args=vendor_args,
                  executable=str(args.executable.resolve()) if args.executable else None)
    if cwd and valid_env:
        try:
            role_arguments(config, {**os.environ, **env})
        except BridgeError as error:
            refusals.append(str(error))
    return config, task, refusals


def require_active_turn(root, state):
    if state.get('status') in ACTIVE_STATES:
        return
    if state.get('session_id'):
        path = str(root)
        command = RESUME_COMMAND.format(shlex.quote(path) if path.isprintable() else 'DIR')
        raise BridgeError(f'send requires an active turn. To continue a finished or stopped worker, use {command}.')
    raise BridgeError('send requires an active turn. This worker has no session ID. Start a new worker in a new --dir.')


def main():
    args, vendor_args = parse_args()
    if args.command == 'list':
        root = args.root
        mine = parent_link(os.environ) if args.mine else None
        if args.mine and not mine:
            raise BridgeError('list --mine requires a Claude Code or Codex session')
        if os.path.lexists(root):
            directory(root, create=False)
        workers = []
        deadline = time.monotonic() + 1
        for path in sorted(root.rglob('state')):
            try:
                if not stat.S_ISREG(path.lstat().st_mode):
                    continue
                directory(path.parent, create=False)
                state = worker_view(path.parent, snapshot(path.parent), deadline)
                if mine and pick(state.get('parent'), 'vendor', 'session') != pick(mine, 'vendor', 'session'):
                    continue
                workers.append({'dir': str(path.parent), **state})
            except (OSError, ValueError, KeyError):
                if mine:
                    continue
                workers.append({'dir': str(path.parent), 'status': 'failed', 'cleanup': 'unverified'})
        if args.json:
            print(json.dumps(workers))
        else:
            print_worker_table(workers)
        return 0
    root = args.dir.absolute()
    if args.command == 'stop' and not (root / 'state').exists():
        return 0
    inspect = args.command in ('status', 'tail', 'wait', 'approvals')
    starting = args.command == 'start'
    if starting:
        if os.path.lexists(root):
            directory(root, create=False)
        # Refuse before creating the worker directory; the command lock below fences a concurrent start.
        config, task, refusals = start_config(args, vendor_args, root)
        if refusals:
            print('\n'.join(refusals), file=sys.stderr)
            return 1
    try:
        directory(root, create=starting)
    except FileNotFoundError as error:
        if starting:
            raise
        raise BridgeError('worker state is missing') from error
    if not inspect and not starting and not (root / 'state').exists():
        raise BridgeError('worker state is missing')
    if not inspect or os.path.lexists(root / 'inbox'):
        directory(root / 'inbox', create=not inspect)
    if args.command == '_run':
        lock = claim_turn(root, args.generation)
        if lock is None:
            return 1
        with lock:
            state = snapshot(root)
            if (state['status'] != 'launching' or state['generation'] != args.generation
                    or state['pid'] != os.getpid()):
                return 1
            state.pop('queued_messages', None)
            state['status'] = 'running'
            save_state(root, state)
            worker = None
            try:
                worker = Worker(root, state)
                worker.run()
            except Exception as error:
                # Native errors and protocol bodies can contain credentials.
                if isinstance(error, BridgeError):
                    state['error'] = str(error)
                message = state.get('error', 'Worker executable, protocol or state operation failed.')
                if worker is None:
                    state['status'] = 'failed'
                    state.setdefault('error', 'Worker initialization failed.')
                    state['cause'] = {'source': 'error', 'error': state['error']}
                    publish_failure(root, state)
                    record_event(root, 'error', message=state['error'])
                else:
                    worker.outcome = 'interrupted' if worker.interrupted else 'failed'
                    if worker.interrupted:
                        worker.cause = {**(worker.interrupt_cause or {'source': 'interrupt'}), 'error': message}
                    elif (worker.cause or {}).get('source') == 'stream_closed':
                        worker.cause = {**worker.cause, 'error': message}
                    else:
                        worker.cause = {'source': 'error', 'error': message, 'error_type': type(error).__name__}
                    worker.record('error', message=message, error_type=type(error).__name__)
            if worker and not state.get('result_file'):
                with locked(root / 'inbox.lock'):
                    worker.finish()
        # Notify after releasing the worker lock, so stop and resume need not wait for Codex.
        notify_parent(root, state, time.monotonic() + 4, timed=True)
        # Stop the whole scope after publishing the result. Explicit stop and
        # resume verify cleanup independently.
        scope_command('--no-block', 'stop', state['scope'])
        return 0
    if args.command == 'wait':
        deadline = time.monotonic() + args.timeout
        state, code = wait(root, deadline)
        notify_parent(root, state, deadline)
        if code == 2:
            for request in state['approval_requests']:
                summary = approval_summary(request)
                method = json.dumps(summary.pop('method'))[1:-1]
                details = ' '.join(json.dumps(value) for value in summary.values())
                print(f'PENDING APPROVAL {request["id"]}: {method} {details}'.rstrip(), file=sys.stderr)
        print(json.dumps(worker_view(root, state, deadline)))
        return code
    if args.command == 'status':
        state = snapshot(root)
        approval_view(root, state)
        notify_parent(root, state, time.monotonic() + 2)
        print(json.dumps(worker_view(root, state)))
        return 0
    if args.command == 'tail':
        if args.n < 0:
            raise BridgeError('tail count must not be negative')
        if args.n == 0:
            return 0
        lines = deque(maxlen=args.n)
        with private_open(root / 'events.jsonl', os.O_RDONLY, 'r', require_private=False) as stream:
            for line in stream:
                if not line.endswith('\n'):
                    continue
                event = json.loads(line)
                if event['type'] in ('approval', 'unsupported_request'):
                    fields = {key: event[key] for key in ('type', 'timestamp', 'id') if key in event}
                    request = event if event['type'] == 'approval' else {'method': event['request'].get('method')}
                    lines.append(json.dumps({**fields, **approval_summary(request)}))
                elif event['type'] in ('message', 'tool', 'approval_decision', 'error'):
                    lines.append(line.rstrip('\n'))
        print('\n'.join(lines), end='\n' if lines else '')
        return 0
    if args.command == 'approvals':
        print(json.dumps(unanswered_approvals(root, snapshot(root))))
        return 0
    if args.command == 'send':
        original = snapshot(root)
        require_active_turn(root, original)
        if args.message is None and sys.stdin.isatty():
            raise BridgeError('send requires --message or piped stdin')
        message = args.message if args.message is not None else sys.stdin.read()
        lock = lock_until(root / 'inbox.lock', time.monotonic() + args.timeout)
        with lock if lock is not None else nullcontext():
            current = snapshot(root)
            require_active_turn(root, current)
            if current['generation'] != original['generation']:
                raise BridgeError('send refused because the active turn changed before enqueueing the message.')
            if lock is None:
                print('Timed out waiting for the bridge inbox lock.', file=sys.stderr)
                return 124
            write(root / 'inbox' / (f'{time.time_ns():020d}-' + uuid.uuid4().hex + '.md'), message)
        print('Queued for the next available Claude turn.' if current['vendor'] == 'claude'
              else 'Queued for steering the Codex turn.')
        return 0
    deadline = time.monotonic() + args.timeout
    lock = lock_until(root / 'command.lock', deadline)
    if lock is None:
        print('Timed out waiting for the bridge command lock.', file=sys.stderr)
        if args.command in ('stop', 'resume') and (root / 'state').exists():
            print(json.dumps(snapshot(root)))
        return 124
    with lock:
        if args.command in ('approve', 'deny'):
            state = snapshot(root)
            name = args.id
            if not name.isascii() or not name.isdigit() or len(name) < 6 or name not in state['pending_approvals']:
                raise BridgeError('approval is not pending')
            reply = turn_dir(root, state) / 'approvals' / (name + '.reply')
            if os.path.lexists(reply):
                raise BridgeError('approval already answered')
            request = json.loads(read(reply.with_suffix('.json')))
            if args.command == 'approve' and not request.get('can_approve', True):
                raise BridgeError('single-use approval unavailable')
            write(reply, 'allow\n' if args.command == 'approve' else 'deny\n')
            return 0
        if args.command in ('start', 'resume'):
            if args.command == 'start':
                if (root / 'state').exists():
                    raise BridgeError('worker already exists; use resume')
                state = dict(session_id=None, approval_sequence=0)
            else:
                state = snapshot(root)
                if state['status'] in ACTIVE_STATES or not state['session_id']:
                    raise BridgeError('resume requires a stopped worker with a session id')
                notify_parent(root, state, deadline)
                config = json.loads(read(root / 'config.json'))
                task = read(args.task or root / 'task.md')
            return launch(root, state, config, task, deadline)
        if args.command == 'stop':
            state, code = stop(root, deadline)
            print(json.dumps(state))
            return code
        if args.command == 'interrupt':
            state = snapshot(root)
            if state['status'] not in ACTIVE_STATES:
                raise BridgeError('worker is not running')
            write(turn_dir(root, state) / 'interrupt', 'interrupt\n')
            trace(root, 'interrupt', action='interrupt_requested', status=state['status'])
    return 0


if __name__ == '__main__':
    try:
        raise SystemExit(main())
    except BridgeError as error:
        print(error, file=sys.stderr)
        raise SystemExit(1)
    except (OSError, ValueError, KeyError, TypeError):
        print('Bridge command failed; check arguments, private state directory and worker state.', file=sys.stderr)
        raise SystemExit(1)
