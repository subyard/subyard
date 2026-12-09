#!/usr/bin/env python3
import concurrent.futures
import errno
import fcntl
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import threading
import time
import unittest
import uuid
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import records
from spool_fixture import prepare, spooled


def loss_count(path):
    marker = path.read_bytes()
    slots = [json.loads(slot.split(b' ', 1)[1].rstrip(b'\0')) for slot in
             (marker[:records.MARKER_SLOT], marker[records.MARKER_SLOT:]) if slot.strip(b'\0')]
    return max(slots, key=lambda slot: slot['revision'])['count']


class RecordsTest(unittest.TestCase):
    def test_dot_data_directory_keeps_relative_paths_usable(self):
        with tempfile.TemporaryDirectory(dir='/tmp') as directory:
            root = Path(directory)
            data = root/'data'
            data.mkdir(mode=0o700)
            data.chmod(0o700)
            program = '''
import sys
from pathlib import Path
from unittest import TestCase
from unittest.mock import patch
sys.path.insert(0, sys.argv[1])
import launcher
import records
with patch.object(sys, 'argv', ['launcher.py', 'manager', '--data-dir', '.']), \
        patch.object(launcher, 'run_manager', return_value=0) as run:
    assert launcher.main() == 0
    run.assert_called_once_with('.', 5)
assert records.private_directory('.').name == ''
records.atomic_json('current.json', {'ready': True})
assert records.operational_directory('.') == records.Path(sys.argv[2])
Path('file').touch()
with TestCase().assertRaises(NotADirectoryError):
    records.private_directory('file/../unintended')
assert not Path('unintended').exists()
Path('broader').mkdir()
Path('broader').chmod(0o755)
records.private_directory('broader')
assert Path('broader').stat().st_mode & 0o777 == 0o700
Path('.').chmod(0o500)
with TestCase().assertRaisesRegex(ValueError, 'private directory required'):
    records.private_directory('.')
assert Path('.').stat().st_mode & 0o777 == 0o500
'''
            subprocess.run([sys.executable, '-B', '-c', program, str(Path(records.__file__).parent),
                            str(root/'data-private')], cwd=data, check=True, timeout=5)
            self.assertEqual(records.read_private(data/'current.json'), {'ready': True})

    def test_concurrent_streams_respect_quota_and_preserve_reserved_loss(self):
        with tempfile.TemporaryDirectory(dir='/tmp') as directory:
            root = prepare(Path(directory))
            source = str(Path(records.__file__).parent)
            script = """
import sys
sys.path.insert(0, sys.argv[1])
import records
records.MAX_RECORDS = 2
# Stream creation fsyncs under the spool lock; keep the wait below the run timeout.
records.LOCK_WAIT = 2
for index in range(6):
    body = {'agent_run_id': sys.argv[3], 'state': 'starting'}
    assert records.emit(sys.argv[2], 'run', body, broker=sys.argv[3] == 'broker')
"""
            with concurrent.futures.ThreadPoolExecutor(2) as pool:
                runs = [pool.submit(subprocess.run, [sys.executable, '-B', '-c', script, source, directory, stream],
                                    check=True, timeout=5) for stream in ('run-one', 'broker')]
                for run in runs:
                    run.result()
            self.assertEqual(len(list((root/'spool').iterdir())), 2)
            self.assertEqual(len(list(spooled(root))), 12)
            with patch.object(records, 'MAX_RECORDS', 2):
                for _ in range(2):
                    self.assertFalse(records.emit(root, 'run', {'agent_run_id':'overflow'}))
            marker = (root/'spool-loss').read_bytes()
            slots = [json.loads(slot.split(b' ', 1)[1].rstrip(b'\0')) for slot in
                     (marker[:records.MARKER_SLOT], marker[records.MARKER_SLOT:])]
            loss = max(slots, key=lambda slot: slot['revision'])
            self.assertEqual(loss['count'], 2)
            self.assertEqual(loss['run'], 'overflow')
            self.assertTrue(loss['first'] <= loss['last'])

    def test_existing_segment_append_under_directory_contention(self):
        with tempfile.TemporaryDirectory(dir='/tmp') as directory:
            root = prepare(Path(directory))
            with patch.object(records, 'LOCK_WAIT', 0):
                self.assertTrue(records.emit(root, 'gap', {}, broker=True))
            marker = (root/'spool-loss').read_bytes()
            with records.directory_lock(root/'spool', fcntl.LOCK_EX):
                self.assertTrue(records.emit(root, 'gap', {}, broker=True))
            self.assertEqual(len(list(spooled(root))), 2)
            self.assertEqual((root/'spool-loss').read_bytes(), marker)

    def test_new_segment_creation_under_directory_contention(self):
        with tempfile.TemporaryDirectory(dir='/tmp') as directory:
            root = prepare(Path(directory))
            with records.directory_lock(root/'spool', fcntl.LOCK_EX):
                self.assertFalse(records.emit(root, 'gap', {}, broker=True))
            self.assertEqual(list((root/'spool').iterdir()), [])
            self.assertEqual(loss_count(root/'spool-loss-lock-contention'), 1)
            self.assertEqual((root/'spool-loss').read_bytes(), bytes(2*records.MARKER_SLOT))
            # A longer bounded wait succeeds once the holder releases the lock.
            script = """
import sys, time
sys.path.insert(0, sys.argv[1])
import records
records.LOCK_WAIT = 30
sleep = time.sleep
def waiting(seconds):
    if not waiting.told:
        waiting.told = True
        print('waiting', flush=True)
    sleep(seconds)
waiting.told = False
time.sleep = waiting
sys.exit(0 if records.emit(sys.argv[2], 'gap', {}, broker=True) else 1)
"""
            with records.directory_lock(root/'spool', fcntl.LOCK_EX):
                child = subprocess.Popen([sys.executable, '-B', '-c', script, str(Path(records.__file__).parent), directory],
                                         stdout=subprocess.PIPE, text=True)
                try:
                    self.assertEqual(child.stdout.readline(), 'waiting\n')
                except BaseException:
                    child.kill()
                    raise
            self.assertEqual(child.wait(timeout=30), 0)
            child.stdout.close()
            self.assertEqual(len(list(spooled(root))), 1)

    def test_hook_budget_starts_after_sanitizing(self):
        with tempfile.TemporaryDirectory(dir='/tmp') as directory:
            root = prepare(Path(directory))
            sanitize, lock, left = records.sanitize_state, records.directory_lock, []
            def slow(*args, **kwargs):
                time.sleep(3*records.LOCK_WAIT)
                return sanitize(*args, **kwargs)
            def measured(path, mode, deadline=None):
                left.append(deadline-time.monotonic())
                return lock(path, mode, deadline)
            with patch.object(records, 'sanitize_state', slow), patch.object(records, 'directory_lock', measured):
                self.assertTrue(records.emit(root, 'gap', {}, broker=True))
            self.assertGreater(left[0], 0.8*records.LOCK_WAIT)

    def registration_under_held_spool(self, root, during_wait=None):
        """Registers a run while the spool lock is held until the registration has waited longer than
        the hook budget. Returns the result, sanitizer calls and refusals."""
        sanitize, sleep, calls, refusals = records.sanitize_state, time.sleep, [], []
        spool = os.open(root/'spool', os.O_RDONLY | os.O_DIRECTORY)
        data = os.open(root, os.O_RDONLY | os.O_DIRECTORY)
        self.addCleanup(os.close, spool)
        self.addCleanup(os.close, data)
        fcntl.flock(spool, fcntl.LOCK_EX)
        state = {'since': None, 'sleeps': 0}
        def counted(*args, **kwargs):
            calls.append(args[0])
            return sanitize(*args, **kwargs)
        def waiting(seconds):
            # The wait holds no lock: the collector could take the data directory exclusively now.
            fcntl.flock(data, fcntl.LOCK_EX | fcntl.LOCK_NB)
            fcntl.flock(data, fcntl.LOCK_UN)
            state['since'] = state['since'] or time.monotonic()
            state['sleeps'] += 1
            if state['sleeps'] == 1 and during_wait:
                during_wait()
            if time.monotonic()-state['since'] > 2*records.LOCK_WAIT:
                fcntl.flock(spool, fcntl.LOCK_UN)
            sleep(seconds)
        with patch.object(records, 'sanitize_state', counted), patch.object(records.time, 'sleep', waiting):
            registered = records.emit(root, 'run', {'agent_run_id': 'registration', 'state': 'starting'},
                                      on_refusal=refusals.append, lock_wait=records.REGISTRATION_LOCK_WAIT)
        self.assertGreater(state['sleeps'], 1)
        return registered, calls, refusals

    def test_registration_waits_for_the_spool_holding_nothing(self):
        with tempfile.TemporaryDirectory(dir='/tmp') as directory:
            root = prepare(Path(directory))
            # An ordinary emit refuses after the hook budget.
            with records.directory_lock(root/'spool', fcntl.LOCK_EX):
                self.assertFalse(records.emit(root, 'gap', {}, broker=True))
            ledgers = {path.name: path.read_bytes() for path in root.glob('spool-loss*')}
            registered, calls, refusals = self.registration_under_held_spool(root)
            self.assertTrue(registered)
            self.assertEqual(calls, ['producer_state', 'record'])
            self.assertEqual(refusals, [])
            self.assertEqual({path.name: path.read_bytes() for path in root.glob('spool-loss*')}, ledgers)
            self.assertEqual([frame['body']['agent_run_id'] for frame in spooled(root)], ['registration'])

    def test_registration_reads_a_consistent_producer_state(self):
        with tempfile.TemporaryDirectory(dir='/tmp') as directory:
            root = prepare(Path(directory))
            read, frame_for, published, refusals = records.read_private, records.frame_for, [], []
            done = threading.Event()
            def publish():
                # A publication replaces both state files with a new origin under the exclusive lock.
                with records.directory_lock(root, fcntl.LOCK_EX):
                    origin = uuid.uuid4().hex
                    for name in ('producer.json', 'spool-policy.json'):
                        records.atomic_json(root/name, {**read(root/name), 'origin_id': origin})
                published.append(origin)
                done.set()
            def after_publication(*args):
                # Prepared outside the lock, after the waiting publication ran.
                self.assertTrue(done.wait(10))
                return frame_for(*args)
            def publishing(path):
                value = read(path)
                if Path(path).name == 'producer.json' and not published:
                    # The publication starts between the registration's two state reads.
                    data = os.open(root, os.O_RDONLY | os.O_DIRECTORY)
                    try:
                        fcntl.flock(data, fcntl.LOCK_EX | fcntl.LOCK_NB)
                        fcntl.flock(data, fcntl.LOCK_UN)
                        publish()
                    except BlockingIOError:
                        waiter = threading.Thread(target=publish)
                        waiter.start()
                        self.addCleanup(waiter.join)
                    finally:
                        os.close(data)
                return value
            with patch.object(records, 'read_private', publishing), patch.object(records, 'frame_for', after_publication):
                self.assertTrue(records.emit(root, 'run', {'agent_run_id': 'registration', 'state': 'starting'},
                                             on_refusal=refusals.append, lock_wait=records.REGISTRATION_LOCK_WAIT))
            self.assertEqual(refusals, [])
            self.assertEqual([frame['origin_id'] for frame in spooled(root)], published)

    def test_registration_applies_a_policy_changed_while_waiting(self):
        with tempfile.TemporaryDirectory(dir='/tmp') as directory:
            root = prepare(Path(directory))
            def change_policy():
                policy = records.read_private(root/'spool-policy.json')
                policy['attributes'] = [name for name in policy['attributes'] if name != 'agent.version']
                with records.directory_lock(root, fcntl.LOCK_EX):
                    records.atomic_json(root/'spool-policy.json', policy)
            registered, calls, refusals = self.registration_under_held_spool(root, change_policy)
            self.assertTrue(registered)
            self.assertEqual(calls, ['producer_state', 'record']*2)
            self.assertEqual(refusals, [])

    # A registration that reports when its spool contention outlasts twice the hook budget.
    REGISTRATION = """
import sys, time
sys.path.insert(0, sys.argv[1])
import records
sleep = time.sleep
def waiting(seconds):
    waiting.since = waiting.since or time.monotonic()
    if not waiting.told and time.monotonic()-waiting.since > 2*records.LOCK_WAIT:
        waiting.told = True
        print('contended', flush=True)
    sleep(seconds)
waiting.since, waiting.told = None, False
time.sleep = waiting
registered = records.emit(sys.argv[2], 'run', {'agent_run_id': sys.argv[3], 'state': 'starting'},
                          lock_wait=records.REGISTRATION_LOCK_WAIT)
sys.exit(0 if registered else 1)
"""

    def test_waiting_registrations_leave_policy_publication_to_the_collector(self):
        with tempfile.TemporaryDirectory(dir='/tmp') as directory:
            root = prepare(Path(directory))
            runs = [f'registration-{index}' for index in range(12)]
            with records.directory_lock(root/'spool', fcntl.LOCK_EX):
                children = [subprocess.Popen([sys.executable, '-B', '-c', self.REGISTRATION,
                                              str(Path(records.__file__).parent), directory, run],
                                             stdout=subprocess.PIPE, text=True) for run in runs]
                self.addCleanup(lambda: [child.stdout.close() for child in children])
                self.addCleanup(lambda: [child.kill() for child in children if child.poll() is None])
                for child in children:
                    self.assertEqual(child.stdout.readline(), 'contended\n')
                # The collector publishes its policy under an exclusive data-dir lock with a 500 ms deadline.
                subprocess.run([records.collector_binary(), 'prepare', '--data-dir', directory], check=True, timeout=30)
            for child in children:
                self.assertEqual(child.wait(timeout=30), 0)
            self.assertEqual(sorted(frame['body']['agent_run_id'] for frame in spooled(root)), sorted(runs))

    def test_loss_falls_back_when_reason_ledger_is_unavailable(self):
        with tempfile.TemporaryDirectory(dir='/tmp') as directory:
            root = prepare(Path(directory))
            ledger = root/'spool-loss-lock-contention'
            ledger.write_bytes(b'')
            with records.directory_lock(root, fcntl.LOCK_EX), patch.object(records, 'LOCK_WAIT', 0):
                self.assertFalse(records.emit(root, 'run', {'agent_run_id': 'wrong-size'}))
                ledger.unlink()
                self.assertFalse(records.emit(root, 'run', {'agent_run_id': 'missing'}))
                target = root/'spool-loss-unavailable'
                ledger.symlink_to(target)
                self.assertFalse(records.emit(root, 'run', {'agent_run_id': 'symlink'}))
                self.assertEqual(target.read_bytes(), bytes(2*records.MARKER_SLOT))
                ledger.unlink()
                ledger.write_bytes(bytes(records.MARKER_SLOT) + b'torn first write'.ljust(records.MARKER_SLOT, b'\0'))
                ledger.chmod(0o600)
                self.assertFalse(records.emit(root, 'run', {'agent_run_id': 'corrupt'}))
                self.assertEqual(loss_count(ledger), 1)
                ledger.write_bytes(bytes(2*records.MARKER_SLOT))
                ledger.chmod(0o400)
                self.assertFalse(records.emit(root, 'run', {'agent_run_id': 'bad-mode'}))
                original_open = os.open

                def deny_ledger(path, *args, **kwargs):
                    if path == ledger:
                        raise PermissionError(errno.EACCES, 'fixture denies ledger')
                    return original_open(path, *args, **kwargs)

                with patch.object(os, 'open', deny_ledger):
                    self.assertFalse(records.emit(root, 'run', {'agent_run_id': 'access-denied'}))
            self.assertEqual(loss_count(root/'spool-loss'), 5)
            self.assertTrue(records.emit(root, 'run', {'agent_run_id': 'still-admitted'}))

    def test_loss_recovers_after_torn_first_legacy_marker(self):
        with tempfile.TemporaryDirectory(dir='/tmp') as directory:
            root = prepare(Path(directory))
            ledger = root/'spool-loss'
            ledger.write_bytes(bytes(records.MARKER_SLOT) + b'torn first write'.ljust(records.MARKER_SLOT, b'\0'))
            with patch.object(records, 'MAX_RECORDS', 0):
                self.assertFalse(records.emit(root, 'run', {'agent_run_id': 'after-tear', 'state': 'starting'}))
            self.assertEqual(loss_count(ledger), 1)

    def test_loss_run_sanitizer_failure_still_records_gap(self):
        with tempfile.TemporaryDirectory(dir='/tmp') as directory:
            root = prepare(Path(directory))
            original = records.sanitize_state

            def sanitize(family, value, binary=None):
                if family == 'loss_slot':
                    raise ValueError('fixture sanitizer failure')
                return original(family, value, binary)

            with patch.object(records, 'sanitize_state', sanitize), patch.object(records, 'MAX_RECORDS', 0):
                self.assertFalse(records.emit(root, 'run', {'agent_run_id': 'must-not-bind', 'state': 'starting'}))
            marker = (root/'spool-loss').read_bytes()[records.MARKER_SLOT:]
            value = json.loads(marker.split(b' ', 1)[1].rstrip(b'\0'))
            self.assertEqual(value['count'], 1)
            self.assertNotIn('run', value)

    def test_loss_run_sanitization_does_not_hold_ledger_lock(self):
        with tempfile.TemporaryDirectory(dir='/tmp') as directory:
            root = prepare(Path(directory))
            entered, resume = threading.Event(), threading.Event()
            original = records.sanitize_state
            reason = 'producer_spool_unavailable'

            def sanitize(family, value):
                if family == 'loss_slot' and value.get('run') == 'paused-run':
                    entered.set()
                    self.assertTrue(resume.wait(5))
                return original(family, value)

            with concurrent.futures.ThreadPoolExecutor(1) as pool, patch.object(records, 'sanitize_state', sanitize):
                paused = pool.submit(records.note_loss, root, 'paused-run', reason)
                try:
                    self.assertTrue(entered.wait(5))
                    records.note_loss(root, 'other-run', reason)
                finally:
                    resume.set()
                paused.result(timeout=5)
            self.assertEqual(loss_count(root/'spool-loss-unavailable'), 2)

    def test_policy_and_path_validation_fail_closed(self):
        with tempfile.TemporaryDirectory(dir='/tmp') as directory:
            root = Path(directory)
            self.assertFalse(records.emit(root, 'gap', {}))
            self.assertFalse((root/'spool').exists())
            prepare(root)
            value = records.read_private(root/'spool-policy.json')
            records.atomic_json(root/'spool-policy.json', dict(value, policy_version='unsupported'))
            self.assertFalse(records.emit(root, 'gap', {}))
            records.atomic_json(root/'spool-policy.json', value)
            self.assertTrue(records.emit(root, 'gap', {'reason':'private reason', 'text': 'private'}))
            self.assertEqual(next(spooled(root))['body'], {})
            spool = root/'spool'
            self.assertEqual(spool.stat().st_mode & 0o777, 0o700)
            for path in spool.iterdir():
                self.assertEqual(path.stat().st_mode & 0o777, 0o600)
                path.unlink()
            os.mkfifo(spool/'broker.open', 0o600)
            self.assertFalse(records.emit(root, 'gap', {}))
            self.assertTrue((spool/'broker.open').is_fifo())

if __name__ == '__main__':
    unittest.main()
