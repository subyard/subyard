#!/usr/bin/env python3
"""Private, bounded producer spool. Collection failures never fail workloads."""
from contextlib import contextmanager
import ctypes
import datetime
import errno
import fcntl
import hashlib
import http.client
import itertools
import json
import os
from pathlib import Path
import re
import socket
import subprocess
import sys
import stat
import time
import uuid

# The owner bundle carries a sibling copy. Installed launchers use the shared
# guest library, and source-checkout tools use the repository copy.
_here = Path(__file__).resolve().parent
for _directory in (_here, _here.parent/'subyard-python', _here/'../../../internal/safefs'):
    if (_directory/'safefs.py').is_file():
        sys.path.insert(0, str(_directory.resolve()))
        break
import safefs

SCHEMA = 'subyard.telemetry.record/v1'
POLICY_VERSION = 'subyard.telemetry.capture/v1'
TIMESTAMP = re.compile(r'[0-9]{4}-[0-9]{2}-[0-9]{2}T(?:[01][0-9]|2[0-3]):[0-5][0-9]:[0-5][0-9](?:[.,][0-9]{1,9})?(?:Z|[+-](?:[01][0-9]|2[0-3]):[0-5][0-9])')
MAX_RECORDS = 4096
MAX_BYTES = 64*1024*1024
FRAME_BYTES = 64*1024
SEGMENT_BYTES = 256*1024
MARKER_SLOT = 4096
SPOOL_VERSION = b'subyard-spool/1'
LOCK_WAIT = 0.05
# A required run registration gates the native command, so it waits for the lock holders'
# bounded work (a segment fsync or a policy publish) instead of the hook budget above.
# The bound only guards against a stuck holder.
REGISTRATION_LOCK_WAIT = 10
LOSS_LEDGERS = {
    'producer_spool_capacity': 'spool-loss',
    'producer_spool_lock_contention': 'spool-loss-lock-contention',
    'producer_spool_unavailable': 'spool-loss-unavailable',
}


class LockBusy(BlockingIOError):
    pass


class SpoolCapacity(OSError):
    pass


def timestamp(value):
    if not isinstance(value, str) or not TIMESTAMP.fullmatch(value):
        return None
    try:
        utc = datetime.datetime.fromisoformat(value.replace('Z', '+00:00')).astimezone(datetime.timezone.utc)
    except (ValueError, OverflowError):
        return None
    fraction = re.match(r'[.,]([0-9]+)', value[19:])
    digits = fraction[1].ljust(9, '0') if fraction else '000000000'
    return utc.isoformat(timespec='seconds')[:-6]+'.'+digits+'Z'


def now():
    return datetime.datetime.now(datetime.timezone.utc).isoformat()


def compact_json(value):
    return json.dumps(value, sort_keys=True, separators=(',', ':')).encode()


def collector_binary():
    installed = Path(__file__).with_name('subyard-telemetry')
    if installed.is_file():
        return installed
    return Path(os.environ.get('SUBYARD_TELEMETRY_COLLECTOR', installed))


def sanitize_state(family, value, binary=None):
    try:
        result = subprocess.run([binary or collector_binary(), 'sanitize', '--family', family],
                                input=compact_json(value), capture_output=True, timeout=2, check=False)
        if result.returncode == 0:
            return json.loads(result.stdout)
    except (OSError, subprocess.TimeoutExpired, ValueError, TypeError):
        pass
    raise ValueError('invalid or unavailable telemetry sanitizer')


def operational_directory(data_dir):
    path = Path(data_dir)
    if path.name in ('', '..'):
        path = Path(os.path.abspath(path))
    return private_directory(path.with_name(path.name+'-private'))


def private_directory(path):
    """Create the private leaf or finish an owned leaf with narrower permissions."""
    path = Path(path)
    for parent in (path, *path.parents):
        if parent.is_symlink():
            raise ValueError('unsafe directory')
    try:
        if path.name in ('', '..'):
            fd = os.open(path, os.O_PATH | os.O_DIRECTORY | os.O_NOFOLLOW)
        else:
            fd, _ = safefs.open_dir(path, owner=(os.getuid(), -1), parent_mode=0o700,
                                    existing=safefs.REPAIR, durability=safefs.BEST_EFFORT)
    except safefs.Unsafe as error:
        if error.reason == safefs.SYMLINK:
            raise ValueError('unsafe directory') from None
        if error.reason == safefs.NOT_DIRECTORY:
            raise FileExistsError(errno.EEXIST, os.strerror(errno.EEXIST), str(path)) from None
        raise ValueError('private directory required') from None
    try:
        repair_private(fd)
        info = os.fstat(fd)
        if info.st_uid != os.getuid() or not private_mode(info, 0o700):
            raise ValueError('private directory required')
    finally:
        os.close(fd)
    return path


def repair_private(target):
    """Narrow our own broader file or directory; the caller's check reports what remains."""
    try:
        safefs.repair_mode(target, 0o077)
    except (OSError, safefs.Unsafe):
        pass


def private_mode(info, owner):
    """Owner access as required and none for group or others.

    Narrower owner modes stay refused: retired or sealed state uses them.
    """
    mode = stat.S_IMODE(info.st_mode)
    return not mode & 0o077 and mode & owner == owner


def atomic_json(path, value, *, family=None):
    if family is not None:
        value = sanitize_state(family, value)
    path = Path(path)
    private_directory(path.parent)
    if path.is_symlink():
        raise ValueError('unsafe file')
    if path.exists():
        repair_private(path)
        info = path.stat()
        if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1 or info.st_uid != os.getuid() or not private_mode(info, 0o600):
            raise ValueError('private file required')
    content = compact_json(value)+b'\n'
    if len(content) > 65536:
        raise ValueError('record too large')
    try:
        safefs.write_file(path, content, prefix='.', suffix='.tmp')
    except safefs.Unsafe as error:
        if error.reason == safefs.SYMLINK:
            raise ValueError('unsafe file') from None
        raise ValueError('private file required') from None


def checked_file(fd, maximum):
    repair_private(fd)
    info = os.fstat(fd)
    if (not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid() or info.st_nlink != 1
            or not private_mode(info, 0o600) or info.st_size > maximum):
        raise ValueError('private file required')
    return info


def open_private(path):
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    try:
        checked_file(fd, FRAME_BYTES)
        return os.fdopen(fd, 'rb')
    except (OSError, ValueError):
        os.close(fd)
        raise


def read_private(path):
    with open_private(path) as source:
        return json.load(source)


def lock_until(fd, mode, deadline):
    while True:
        try:
            fcntl.flock(fd, mode | fcntl.LOCK_NB)
            return
        except BlockingIOError:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise LockBusy(errno.EWOULDBLOCK, 'telemetry lock wait exhausted') from None
            time.sleep(min(0.005, remaining))

sync_directory = safefs.sync_dir


@contextmanager
def directory_lock(path, mode, deadline=None):
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        if deadline is None:
            fcntl.flock(fd, mode)
        else:
            lock_until(fd, mode, deadline)
        yield fd
    finally:
        os.close(fd)


def read_producer_state(directory):
    directory = Path(directory)
    for path in (directory, directory/'spool'):
        repair_private(path)
        info = path.lstat()
        if not stat.S_ISDIR(info.st_mode) or not private_mode(info, 0o700) or info.st_uid != os.getuid():
            raise ValueError('invalid telemetry producer directory')
    with open_private(directory/'spool-loss') as slot:
        if os.fstat(slot.fileno()).st_size != 2*MARKER_SLOT:
            raise ValueError('invalid telemetry loss slot')
    return {'producer': read_private(directory/'producer.json'),
            'policy': read_private(directory/'spool-policy.json')}


def validate_producer_state(state, binary=None):
    producer, policy = state['producer'], state['policy']
    if (sanitize_state('producer_state', state, binary) != state
            or producer['origin_id'] != policy['origin_id']):
        raise ValueError('invalid telemetry producer state')
    return {**producer, **policy}


def load_producer_state(directory, binary=None):
    """Read and validate the same state used by emit, readiness and repair."""
    return validate_producer_state(read_producer_state(directory), binary)


class LocalConnection(http.client.HTTPConnection):
    def __enter__(self):
        return self

    def __exit__(self, *_exception):
        self.close()

    def __init__(self, path):
        super().__init__('localhost', timeout=0.5)
        self.path = path

    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.settimeout(self.timeout)
        self.sock.connect(str(self.path))


def append_frame(spool, stream, frame, deadline=None, *, run=None):
    if deadline is None:
        deadline = time.monotonic()+LOCK_WAIT
    target = spool/(stream+'.open')
    for attempt in itertools.count():
        # Always try the uncontended path once. Bound waits and retries.
        if attempt and time.monotonic() >= deadline:
            raise LockBusy(errno.EWOULDBLOCK, 'telemetry spool retry budget exhausted')
        try:
            fd = os.open(target, os.O_RDWR | os.O_APPEND | os.O_NOFOLLOW | os.O_NONBLOCK)
        except FileNotFoundError:
            with directory_lock(spool, fcntl.LOCK_EX, deadline) as directory:
                if target.exists() or target.is_symlink():
                    continue
                limit = min(MAX_RECORDS, MAX_BYTES//SEGMENT_BYTES)
                with os.scandir(directory) as entries:
                    names = [entry.name for entry in itertools.islice(entries, limit)]
                if len(names) >= limit:
                    raise SpoolCapacity('telemetry spool segment quota exhausted')
                sealed = max((name for name in names if re.fullmatch(
                    re.escape(stream)+r'\.[0-9a-f]{32}\.[0-9]{16}\.sealed', name)), default='')
                generation, number = (sealed.split('.')[1:3] if sealed else (uuid.uuid4().hex, '0'))
                fd = os.open(spool, os.O_TMPFILE | os.O_RDWR | os.O_APPEND, 0o600)
                try:
                    os.fchmod(fd, 0o600)
                    fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                    # Linux fallocate(KEEP_SIZE) reserves bytes without hiding EOF.
                    fallocate = ctypes.CDLL(None, use_errno=True).fallocate
                    if fallocate(fd, 1, ctypes.c_longlong(0), ctypes.c_longlong(SEGMENT_BYTES)):
                        raise OSError(ctypes.get_errno(), 'spool segment allocation failed')
                    fields = [SPOOL_VERSION, stream.encode(), generation.encode(), f'{int(number)+1:016d}'.encode()]
                    if run:
                        fields.append(run.encode())
                    header = b' '.join(fields)+b'\n'
                    write_frame(fd, header+frame)
                    os.link(f'/proc/self/fd/{fd}', target.name, dst_dir_fd=directory)
                    os.fsync(directory)
                finally:
                    os.close(fd)
                return True
        try:
            lock_until(fd, fcntl.LOCK_EX, deadline)
            info = checked_file(fd, SEGMENT_BYTES)
            try:
                current = target.lstat()
            except FileNotFoundError:
                continue
            if not os.path.samestat(info, current):
                continue
            fields = os.pread(fd, 1024, 0).split(b'\n', 1)[0].split(b' ')
            if (len(fields) != (5 if run else 4) or fields[4:] != ([run.encode()] if run else []) or fields[:2] != [SPOOL_VERSION, stream.encode()]
                    or not re.fullmatch(rb'[0-9a-f]{32}', fields[2]) or not re.fullmatch(rb'[0-9]{16}', fields[3])):
                raise ValueError('unsupported spool segment')
            if os.pread(fd, 1, info.st_size-1) == b'\n' and info.st_size+len(frame) <= SEGMENT_BYTES:
                # A previous appender may have died just after linking this inode.
                sync_directory(spool)
                write_frame(fd, frame)
                return True
            # The sealed reader treats any bytes after the last newline as a gap.
            with directory_lock(spool, fcntl.LOCK_EX, deadline) as directory:
                sealed = spool/('.'.join(part.decode() for part in fields[1:4])+'.sealed')
                if sealed.exists() or sealed.is_symlink():
                    raise ValueError('spool segment collision')
                os.rename(target, sealed)
                os.fsync(directory)
        finally:
            os.close(fd)


def write_frame(fd, data):
    if os.write(fd, data) != len(data):
        raise OSError('short spool write')
    os.fsync(fd)


def loss_marker(fd, run):
    slots = []
    for offset in (0, MARKER_SLOT):
        raw = os.pread(fd, MARKER_SLOT, offset).rstrip(b'\0')
        if not raw:
            continue
        digest, _, data = raw.partition(b' ')
        if digest == hashlib.sha256(data).hexdigest().encode():
            slots.append(json.loads(data))
    previous = max(slots, key=lambda item: item['revision'], default={'revision': 0, 'count': 0})
    now_at = timestamp(now())
    count, revision = previous.get('count', 0), previous['revision']
    if any(type(n) is not int or not 0 <= n < 2**63-1 for n in (revision, count)):
        raise ValueError('invalid telemetry loss counters')
    first = previous['first'] if count else now_at
    if count and (not re.fullmatch(r'[0-9a-f]{32}', previous['id']) or not first or timestamp(first) != first):
        raise ValueError('invalid telemetry loss marker')
    value = dict(revision=revision+1, count=count+1, last=now_at, first=first,
                 id=previous['id'] if count else uuid.uuid4().hex)
    if run and (not count or previous.get('run') == run):
        value['run'] = run
    return value


def write_loss_marker(path, run, *, fallback=False):
    fd = None
    try:
        try:
            fd = os.open(path, os.O_RDWR | os.O_NOFOLLOW | os.O_NONBLOCK)
            info = checked_file(fd, 2*MARKER_SLOT)
            if fallback and info.st_size != 2*MARKER_SLOT:
                raise ValueError('invalid telemetry loss slot size')
            lock_until(fd, fcntl.LOCK_EX, time.monotonic()+LOCK_WAIT)
            value = loss_marker(fd, run)
        except (OSError, ValueError, KeyError, TypeError):
            if fallback:
                return False
            raise
        # A failed write or sync can leave a readable count in this ledger.
        data = compact_json(value)
        slot = (hashlib.sha256(data).hexdigest().encode()+b' '+data).ljust(MARKER_SLOT, b'\0')
        if os.pwrite(fd, slot, (value['revision']%2)*MARKER_SLOT) != MARKER_SLOT:
            raise OSError('short loss marker write')
        os.fsync(fd)
        return True
    finally:
        if fd is not None:
            os.close(fd)


def note_loss(directory, run, reason):
    if run:
        try:
            run = sanitize_state('loss_slot', {'revision': 0, 'run': run}).get('run')
        except ValueError:
            run = None
    name = LOSS_LEDGERS[reason]
    if name != 'spool-loss' and write_loss_marker(directory/name, run, fallback=True):
        return
    write_loss_marker(directory/'spool-loss', run)


class StateChanged(ValueError):
    pass


def frame_for(state, fields):
    """Validate the producer state and sanitize one record under its policy, holding no lock."""
    settings = validate_producer_state(state)
    record = dict(schema=SCHEMA, origin_id=settings['origin_id'], source_id=fields['source_id'] or settings['source_id'],
                  event_id=fields['event_id'], source_version='1', source_time=fields['source_time'],
                  kind=fields['kind'], body=fields['body'])
    policy = {field: settings[field] for field in ('attributes', 'span_names', 'event_names')}
    policy['schema'] = settings['policy_version']
    record = sanitize_state('record', {'record': record, 'policy': policy})
    return record, compact_json(record)+b'\n'


def append_current(directory, state, record, frame, broker, seen, spool_deadline=None):
    with directory_lock(directory, fcntl.LOCK_SH, time.monotonic()+LOCK_WAIT):
        if read_producer_state(directory) != state:
            raise StateChanged('telemetry producer state changed')
        if not broker:
            seen['run'] = record['body'].get('agent_run_id')
        run = seen['run']
        stream = hashlib.sha256(run.encode()).hexdigest()[:32] if run else 'broker'
        if len(frame) > FRAME_BYTES:
            raise ValueError('telemetry frame too large')
        return append_frame(directory/'spool', stream, frame, spool_deadline, run=run)


def emit(data_dir, kind, body, source_id=None, source_time=None, event_id=None, *, broker=False, on_refusal=None,
         lock_wait=None):
    """Append one record. With lock_wait, a required run registration waits up to that many seconds
    for spool lock holders instead of refusing after the hook budget."""
    directory = Path(data_dir)
    seen = {'run': None}
    fields = dict(source_id=source_id, event_id=event_id or str(uuid.uuid4()), source_time=source_time or now(),
                  kind=kind, body=body)
    try:
        if lock_wait is None:
            state = read_producer_state(directory)
            record, frame = frame_for(state, fields)
            return append_current(directory, state, record, frame, broker, seen)
        # The record is sanitized once per producer state. Each try holds the shared data-dir lock
        # only for one non-blocking spool attempt, and the wait between tries holds nothing, so the
        # collector's exclusive policy publication proceeds. A changed state is read and applied.
        deadline = time.monotonic()+lock_wait
        pause, prepared = 0.005, None
        while True:
            if prepared is None:
                # The collector replaces the state files under its exclusive lock.
                with directory_lock(directory, fcntl.LOCK_SH, deadline):
                    state = read_producer_state(directory)
                prepared = (state, *frame_for(state, fields))
            try:
                return append_current(directory, *prepared, broker, seen, spool_deadline=time.monotonic())
            except StateChanged:
                if time.monotonic() >= deadline:
                    raise
                prepared = None
            except LockBusy:
                remaining = deadline-time.monotonic()
                if remaining <= 0:
                    raise
                time.sleep(min(pause, remaining))
                pause = min(2*pause, 0.05)
    except LockBusy:
        reason = 'producer_spool_lock_contention'
    except OSError as error:
        reason = ('producer_spool_capacity' if isinstance(error, SpoolCapacity) or error.errno in (errno.ENOSPC, errno.EDQUOT)
                  else 'producer_spool_unavailable')
    except (ValueError, KeyError, TypeError):
        reason = 'producer_spool_unavailable'
    try:
        note_loss(directory, seen['run'], reason)
    except (OSError, ValueError, KeyError, TypeError):
        print('Telemetry coverage gap could not be saved', file=sys.stderr, flush=True)
    if on_refusal is not None:
        on_refusal(reason)
    return False
