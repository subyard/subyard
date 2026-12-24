#!/usr/bin/env python3
"""The installed adb wrapper run below real process trees, with a recording stand-in for the real adb."""
from pathlib import Path
import shlex
import shutil
import signal
import socket
import subprocess
import tempfile
import unittest

PROFILE = Path(__file__).resolve().parents[1]
ENDED = 'adb: the emulator lease this process was started in has ended\n'
REAL_ADB = '''#!/bin/sh
printf 'server=%s port=%s\\n' "${ADB_SERVER_SOCKET-unset}" "${ANDROID_ADB_SERVER_PORT-unset}"
printf 'argument=[%s]\\n' "$@"
[ "$1" != wait ] || printf 'pid=%s\\n' "$$"
[ "$1" != input ] || cat
[ "$1" != wait ] || exec sleep 60
exit 7
'''


class AdbWrapperTest(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix='adb-', dir='/tmp')
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.adb = self.root / 'sdk/platform-tools/adb'
        real = self.adb.parent / '.subyard/adb'
        real.parent.mkdir(parents=True)
        real.write_text(REAL_ADB)
        real.chmod(0o755)
        shutil.copyfile(PROFILE / 'adb-wrapper.sh', self.adb)
        self.adb.chmod(0o755)
        self.first, self.second = self.lease('one'), self.lease('two')

    def lease(self, name):
        path = self.root / f'subyard-emu-{name}/adb.sock'
        path.parent.mkdir()
        with socket.socket(socket.AF_UNIX) as server:
            server.bind(str(path))
        return dict(ADB_SERVER_SOCKET=f'localfilesystem:{path}', ANDROID_ADB_SERVER_PORT='40001')

    def command(self, layers, arguments, adb=None):
        """adb below one shell per layer, outermost first; each has exactly its layer's environment."""
        line = shlex.join([str(adb or self.adb), *arguments])
        for index, layer in enumerate(reversed(layers)):
            values = [f'{key}={value}' for key, value in layer.items()]
            # Only the innermost layer may become adb; the others stay its ancestors.
            line = shlex.join(['env', '-i', 'PATH=/usr/bin:/bin', *values, 'sh', '-c',
                               ('exec ' + line) if index == 0 else line + '; exit $?'])
        return ['sh', '-c', line]

    def run_adb(self, layers, *arguments, adb=None, **options):
        return subprocess.run(self.command(layers, arguments, adb), capture_output=True, text=True, timeout=30, **options)

    def server(self, layers, *arguments, adb=None):
        result = self.run_adb(layers, *(arguments or ('devices',)), adb=adb)
        self.assertEqual((result.returncode, result.stderr), (7, ''))
        return result.stdout.splitlines()[0]

    def test_worker_without_variables_uses_the_nearest_lease(self):
        found = f'server={self.first["ADB_SERVER_SOCKET"]} port=unset'
        self.assertEqual(self.server([self.first, {}]), found)
        self.assertEqual(self.server([self.first, {}, {}, {}], '-s', 'emulator-5554', 'shell', 'ls', '-P'), found)
        self.assertEqual(self.server([self.second, self.first, {}]), found)
        # A project's sdk.dir alias and a link to adb itself reach the same tools.
        (self.root / 'alias').symlink_to(self.root / 'sdk')
        (self.root / 'link').symlink_to(self.adb)
        for adb in (self.root / 'alias/platform-tools/adb', self.root / 'link'):
            self.assertEqual(self.server([self.first, {}], adb=adb), found)

    def test_without_a_lease_nothing_changes(self):
        self.assertEqual(self.server([{}, {}]), 'server=unset port=unset')
        # Another nearer server is not a lease, and hides the lease around it.
        self.assertEqual(self.server([self.first, dict(ADB_SERVER_SOCKET='tcp:5038'), {}]), 'server=unset port=unset')

    def test_explicit_choices_win(self):
        self.assertEqual(self.server([self.first, self.second]),
                         f'server={self.second["ADB_SERVER_SOCKET"]} port=40001')
        self.assertEqual(self.server([self.first, dict(ANDROID_ADB_SERVER_PORT='5038')]), 'server=unset port=5038')
        self.assertEqual(self.server([self.first, dict(ANDROID_ADB_SERVER_ADDRESS='127.0.0.1')]), 'server=unset port=unset')
        for option in (['-H', 'localhost'], ['-P', '5038'], ['-P5038'], ['-L', 'tcp:5038'], ['-s', 'serial', '-P', '5038']):
            with self.subTest(option=option):
                self.assertEqual(self.server([self.first, {}], *option, 'devices'), 'server=unset port=unset')

    def test_a_released_lease_is_reported_and_never_replaced(self):
        Path(self.first['ADB_SERVER_SOCKET'].partition(':')[2]).unlink()
        result = self.run_adb([self.second, self.first, {}], 'devices')
        self.assertEqual((result.returncode, result.stderr), (7, ENDED))
        self.assertIn(f'server={self.first["ADB_SERVER_SOCKET"]} ', result.stdout)

    def test_arguments_input_and_signals_reach_the_real_adb(self):
        result = self.run_adb([self.first, {}], 'input', 'two words', '', '*', input='payload\n')
        self.assertEqual(result.stdout.splitlines()[1:],
                         ['argument=[input]', 'argument=[two words]', 'argument=[]', 'argument=[*]', 'payload'])
        process = subprocess.Popen([self.adb, 'wait'], stdout=subprocess.PIPE, text=True)
        with process:
            # The real adb replaces the wrapper, so its caller holds the real process.
            self.assertEqual([process.stdout.readline() for _ in range(3)][2], f'pid={process.pid}\n')
            process.terminate()
            self.assertEqual(process.wait(timeout=10), -signal.SIGTERM)


if __name__ == '__main__':
    unittest.main()
