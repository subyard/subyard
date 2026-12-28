#!/usr/bin/env python3
"""Prepared emulators on the real pool; run as root inside the fixture-owned Android yard."""
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import time

STORE = Path('/var/lib/subyard-android/prepared')
AS_DEV = ['runuser', '-u', 'dev', '--', 'env', 'HOME=/home/dev',
          'PATH=/srv/cache/android-sdk/.subyard/bin:/srv/cache/android-sdk/platform-tools:/usr/bin:/bin']
MARKER = '/data/local/tmp/subyard-prepared-marker'


def step(message):
    print('android prepared: ' + message, flush=True)


def broker(*arguments):
    result = subprocess.run([*AS_DEV, 'android-broker', *arguments], cwd='/home/dev', stdin=subprocess.DEVNULL,
                            capture_output=True, text=True, timeout=1500)
    if result.returncode:
        sys.exit(f'android prepared: {arguments[0]} failed ({result.returncode}): {result.stderr[-600:]}')
    return json.loads(result.stdout)


def wait_for(ready, limit, message):
    deadline = time.monotonic() + limit
    while time.monotonic() < deadline:
        status = broker('status')
        if ready(status):
            return
        failed = [item['reason'] for item in status['prepared']['missing'] if 'failed' in item['reason']]
        assert not failed, failed
        time.sleep(2)
    sys.exit(f'android prepared: {message}: {status["prepared"]}')


def acquire(directory, name, expected, *arguments):
    started, path = time.monotonic(), f'{directory}/{name}.json'
    lease = broker('acquire', '--purpose', 'android-prepared', '--lease-file', path, *arguments)
    allocation = lease['allocation']
    step(f'{name}: start={allocation["start"]} slot={allocation["slot_id"]} seconds={time.monotonic() - started:.0f} '
         f'reason={allocation.get("start_reason")}')
    assert allocation['start'] == lease['environment']['SUBYARD_EMU_START'] == expected, allocation
    return path, lease


def state(lease, change=''):
    """The marker file and setting that a lease sees, after its own change."""
    variables = [f'{key}={value}' for key, value in lease['environment'].items()]
    result = subprocess.run([*AS_DEV, *variables, 'adb', 'shell', f'{change} cat {MARKER} 2>/dev/null; '
                             'settings get global subyard_prepared'], stdin=subprocess.DEVNULL,
                            capture_output=True, text=True, timeout=120)
    assert result.returncode == 0, result.stderr[-400:]
    return result.stdout.split()


def checksums():
    result = {}
    for path in STORE.glob('*/**/*'):
        if path.is_file():
            with path.open('rb') as stream:
                result[str(path)] = hashlib.file_digest(stream, 'sha256').hexdigest()
    return result


def main():
    with tempfile.TemporaryDirectory(prefix='subyard-prepared-', dir='/home/dev') as directory:
        os.chmod(directory, 0o777)
        for number in (1, 2):
            path, _ = acquire(directory, f'fresh-{number}', 'fresh')
            broker('release', '--lease-file', path)
        wait_for(lambda status: any((slot.get('owner') or {}).get('purpose') == 'prepare-emulator'
                                    for slot in status['slots']), 600, 'no preparation started in an idle pool')
        path, _ = acquire(directory, 'cancels-the-build', 'fresh', '--fresh')
        assert not list(STORE.glob('build-*')), 'the cancelled build left files'
        broker('release', '--lease-file', path)
        step('a lease cancelled the build')
        wait_for(lambda status: status['prepared']['bases'], 2700, 'no base was prepared')
        step('prepared ' + json.dumps(broker('status')['prepared']['bases']))
        before = checksums()

        (first_path, first), (second_path, second) = [acquire(directory, name, 'snapshot') for name in ('first', 'second')]
        assert first['allocation']['slot_id'] != second['allocation']['slot_id']
        assert state(first, f'echo first > {MARKER}; settings put global subyard_prepared first; sync;') == ['first', 'first']
        assert state(second) == ['null'], 'a lease sees the changes of another one'
        for path in (first_path, second_path):
            broker('release', '--lease-file', path)
        path, third = acquire(directory, 'third', 'snapshot')
        assert state(third) == ['null'], 'a lease sees the changes of an earlier one'
        broker('release', '--lease-file', path)
        assert before and checksums() == before, 'a lease changed the base'
        step('two leases at once and a later one are isolated; the base is unchanged')

        saved, = STORE.glob('*/snapshots/base/snapshot.pb')
        saved.write_bytes(bytes(saved.stat().st_size))
        path, damaged = acquire(directory, 'damaged', 'fresh')
        assert 'did not load' in damaged['allocation']['start_reason'], damaged['allocation']
        broker('release', '--lease-file', path)
        print('android_prepared=PASS', flush=True)


if __name__ == '__main__':
    main()
