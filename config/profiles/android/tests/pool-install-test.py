#!/usr/bin/env python3
"""Host-free contract of the pool installer: resizing, busy refusals and repeats."""
import contextlib
import importlib.util
import io
import json
from pathlib import Path
import re
import socket
import subprocess
import tempfile
import threading
import unittest

PROFILE = Path(__file__).resolve().parents[1]
REFUSAL = re.compile(r'(?:\A|\n)subyard-adapter-refusal-v1 ([!-~][ -~]{0,511})\n\Z')

# Starts the installed pool owner's state machine as the service does, without emulators or root.
FAKE_SYSTEMCTL = r'''#!/usr/bin/env python3
import importlib.util, json, os, sys
from pathlib import Path
root = Path(os.environ['FAKE_ROOT'])
active, args = root / 'active', sys.argv[1:]
with (root / 'calls').open('a') as calls:
    print(*args, file=calls)
if args[0] == 'is-active':
    sys.exit(0 if active.exists() else 3)
if args[0] == 'stop':
    active.unlink()
if args[0] == 'start' and (root / 'fail-start').exists():
    sys.exit(1)
if args[0] == 'start' and not active.exists():
    spec = importlib.util.spec_from_file_location('pool', root / 'lib/pool.py')
    pool = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(pool)
    class Runtime:
        def stop(self, slot):
            pass
    config = json.loads((root / 'etc/subyard-android.json').read_text())
    try:
        owner = pool.Pool(dict(config, sdk_lock=str(root / 'lock/sdk.lock')), Runtime(), object())
        owner.reap(recovery=True)
    except pool.PoolError as error:
        sys.exit(f'pool owner refused to start: {error}')
    active.touch()
'''
FAKES = {
    'systemctl': FAKE_SYSTEMCTL,
    'getent': '#!/bin/sh\n[ "$1" = group ] || grep -Fxq "$2" "$FAKE_ROOT/accounts"\n',
    'useradd': '#!/bin/sh\n[ ! -e "$FAKE_ROOT/fail-useradd" ] || exit 1\nfor name; do :; done\nprintf "%s\\n" "$name" >> "$FAKE_ROOT/accounts"\n',
    'usermod': '#!/bin/sh\nexit 0\n',
    'timeout': '#!/bin/sh\nexit 0\n',  # the client's readiness probe
    # Ownership needs root; everything else is the real tool.
    'install': '#!/bin/bash\nargs=()\nwhile [ $# -gt 0 ]; do case "$1" in -o|-g) shift 2 ;; '
               '*) args+=("$1"); shift ;; esac; done\nexec /usr/bin/install "${args[@]}"\n',
}


class PoolInstallTest(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix='pool-', dir='/tmp')
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        for name in ('bin', 'etc', 'profile', 'sdk/.subyard'):
            (self.root / name).mkdir(parents=True)
        (self.root / 'accounts').touch()
        for name, text in FAKES.items():
            path = self.root / 'bin' / name
            path.write_text(text)
            path.chmod(0o755)
        # The real installer with its fixed system paths moved under the fixture.
        for path in PROFILE.iterdir():
            if path.name != 'pool-install.sh':
                (self.root / 'profile' / path.name).symlink_to(path)
        text = (PROFILE / 'pool-install.sh').read_text()
        for old, new in (('INSTALL_ROOT=/usr/local/lib/subyard-android', f'INSTALL_ROOT={self.root}/lib'),
                         ('UNIT=/etc/systemd/system/', f'UNIT={self.root}/etc/'),
                         (' /etc/subyard-android.json', f' {self.root}/etc/subyard-android.json'),
                         (' /tmp/subyard-android ', f' {self.root}/legacy ')):
            self.assertIn(old, text)
            text = text.replace(old, new)
        (self.root / 'profile/pool-install.sh').write_text(text)
        with socket.socket(socket.AF_UNIX) as control:
            control.bind(str(self.root / 'sdk/.subyard/control.sock'))

    def install(self, size=None):
        environment = dict(PATH=f'{self.root}/bin:/usr/sbin:/usr/bin:/sbin:/bin', FAKE_ROOT=str(self.root),
                           TMPDIR='/tmp', DEV_USER='dev', SUBYARD_ANDROID_SDK_LOCKED='1',
                           ANDROID_SDK_ROOT=str(self.root / 'sdk'), ANDROID_STATE_ROOT=str(self.root / 'state'))
        if size is not None:
            environment['EMULATOR_POOL_SIZE'] = str(size)
        (self.root / 'calls').write_text('')
        return subprocess.run(['bash', str(self.root / 'profile/pool-install.sh')], env=environment,
                              capture_output=True, text=True, timeout=60)

    def apply(self, size=None):
        result = self.install(size)
        self.assertEqual(result.returncode, 0, result.stderr)

    def refusal(self, size):
        """A refusal is actionable and leaves the configuration, accounts, state and service alone."""
        before = self.snapshot()
        result = self.install(size)
        self.assertEqual(result.returncode, 78, result.stderr)
        self.assertEqual(self.snapshot(), before)
        self.assertEqual((self.root / 'calls').read_text().splitlines(),
                         ['is-active --quiet subyard-android-pool.service'])
        record = REFUSAL.search(result.stderr)
        self.assertIsNotNone(record, result.stderr)
        return record[1]

    def snapshot(self):
        return [(self.root / name).read_text() for name in
                ('etc/subyard-android.json', 'accounts', 'state/pool.json')] + [(self.root / 'active').exists()]

    def state(self):
        return json.loads((self.root / 'state/pool.json').read_text())

    def occupy(self, index, state='held'):
        data = self.state()
        data['slots'][index].update(state=state, generation=7)
        (self.root / 'state/pool.json').write_text(json.dumps(data))

    def restarted(self):
        return 'stop subyard-android-pool.service' in (self.root / 'calls').read_text()

    def check(self, size, accounts=None):
        """The configuration, the running pool and the slot accounts agree on the size."""
        config = json.loads((self.root / 'etc/subyard-android.json').read_text())
        self.assertEqual(config['size'], size)
        self.assertEqual([slot['slot_id'] for slot in self.state()['slots']],
                         [f'{index:03}' for index in range(1, size + 1)])
        self.assertEqual((self.root / 'accounts').read_text().split(),
                         [f'subyard-android-{index:03}' for index in range(1, (accounts or size) + 1)])
        self.assertTrue((self.root / 'active').exists())

    def test_failed_sdk_manager_logs_its_last_lines_without_credentials(self):
        spec = importlib.util.spec_from_file_location('android_pool', PROFILE / 'pool.py')
        pool = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(pool)
        manager = self.root / 'cmdline-tools/latest/bin/sdkmanager'
        manager.parent.mkdir(parents=True)
        manager.write_text("#!/bin/sh\nprintf '[===      ] 10%% Computing updates...\\r[====     ] 20%%\\r\\n'\n"
                           "echo 'Warning: Observed package id in inconsistent location'\n"
                           "echo 'Download https://user:canary@dl.example.test/image.zip?sig=canary failed'\n"
                           "echo 'Authorization: Bearer canary'\nexit 7\n")
        manager.chmod(0o755)
        with contextlib.redirect_stderr(io.StringIO()) as journal, self.assertRaises(pool.PoolError) as raised:
            pool.SdkManagerRun().run(self.root, self.root, ['platforms;android-36'], '/opt/jdk', self.root, self.root,
                                     threading.Event(), 30, self.root, 0, 'image installation', 'cancelled')
        self.assertEqual(journal.getvalue().splitlines(), [
            'Android SDK image installation: Warning: Observed package id in inconsistent location',
            'Android SDK image installation: Download https://dl.example.test/image.zip failed',
            'Android SDK image installation: <redacted>'])
        self.assertNotIn('inconsistent location', str(raised.exception))

    def test_default_grow_shrink_and_repeat(self):
        self.apply()
        self.check(2)
        self.apply(3)
        self.assertTrue(self.restarted())
        self.check(3)
        self.apply(3)
        self.assertFalse(self.restarted())
        self.occupy(2, 'available')  # slot 3 already served seven leases
        self.apply(1)
        self.check(1, accounts=3)  # accounts of removed slots stay
        self.apply(3)
        self.check(3)
        self.assertEqual(self.state()['slots'][2]['generation'], 7)

    def test_noncanonical_sizes_install_their_number(self):
        self.apply('08')
        self.check(8)
        self.apply('+3')
        self.check(3, accounts=8)

    def test_edited_installed_size_converges_to_the_setting(self):
        self.apply(2)
        path = self.root / 'etc/subyard-android.json'
        config = json.loads(path.read_text())
        # The edit equals the setting, but the running owner still has two slots.
        path.write_text(json.dumps(dict(config, size=3), separators=(',', ':')) + '\n')
        self.apply(3)
        self.check(3)
        path.write_text(json.dumps(dict(config, size=5), separators=(',', ':')) + '\n')
        self.apply(3)
        self.check(3)

    def test_busy_pool_refuses_whole_and_repeat_succeeds(self):
        self.apply(2)
        self.occupy(0)
        self.occupy(1, 'quarantined')
        for size in (3, 1):
            message = self.refusal(size)
            self.assertIn('001(held) 002(quarantined)', message)
            self.assertIn('emu revoke --slot ID', message)
            self.assertIn('retry yard provision', message)
        self.occupy(0, 'available')
        self.occupy(1, 'available')
        self.apply(3)
        self.check(3)

    def test_failed_account_keeps_the_pool_and_failed_start_converges_on_repeat(self):
        self.apply(2)
        before = self.snapshot()
        failure = self.root / 'fail-useradd'
        failure.touch()
        self.assertNotEqual(self.install(3).returncode, 0)
        self.assertEqual(self.snapshot(), before)
        self.assertFalse(self.restarted())
        failure.unlink()
        # A failure after the stop leaves the new configuration for the repeat to start.
        failure = self.root / 'fail-start'
        failure.touch()
        self.assertNotEqual(self.install(3).returncode, 0)
        self.assertTrue(self.restarted())
        self.assertFalse((self.root / 'active').exists())
        failure.unlink()
        self.apply(3)
        self.check(3)

    def test_full_busy_pool_refusal_fits_the_record(self):
        self.apply(32)
        for index in range(32):
            self.occupy(index, 'quarantined')
        self.assertIn('retry yard provision', self.refusal(31))

    def test_stopped_owner_recovers_leases_before_losing_their_slots(self):
        self.apply(3)
        self.occupy(2)
        (self.root / 'active').unlink()
        message = self.refusal(2)
        self.assertIn('003(held)', message)
        self.assertIn('set EMULATOR_POOL_SIZE to 3', message)
        self.apply(3)  # the documented way out
        self.apply(2)
        self.check(2, accounts=3)
        # Slots that remain are recovered by the start itself.
        self.occupy(0)
        (self.root / 'active').unlink()
        self.apply(1)
        self.check(1, accounts=3)


if __name__ == '__main__':
    unittest.main()
