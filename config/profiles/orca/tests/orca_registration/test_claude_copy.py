import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import time
import unittest

import support  # noqa: F401 - Adds the standalone component directory to the import path.
from claude_copy import retire


class ClaudeCopyTests(unittest.TestCase):
    def setUp(self):
        root = Path(tempfile.mkdtemp(prefix='subyard-claude-copy.', dir='/tmp'))
        self.addCleanup(shutil.rmtree, root)
        self.home, self.orca = root / 'home', root / 'orca'
        self.data, self.locks = self.orca / 'data', self.orca / 'state/claude/locks'
        self.copy = self.release(self.data)
        self.locks.mkdir(parents=True)
        self.developer = self.release(self.home / '.local/share')
        (self.home / '.local/bin').mkdir(parents=True)
        (self.home / '.local/bin/claude').symlink_to(self.developer)

    @staticmethod
    def release(data):
        """A native Claude release: <data>/claude/versions/X.Y.Z, here a copy of sleep."""
        versions = data / 'claude/versions'
        versions.mkdir(parents=True)
        # The real sleep, not a fixture stub that PATH may find first.
        shutil.copy2(shutil.which('sleep', path='/usr/bin:/bin'), versions / '2.1.300')
        return versions / '2.1.300'

    def running(self, executable, data_home=None):
        environment = {'PATH': '/usr/bin:/bin'}
        if data_home:
            environment['XDG_DATA_HOME'] = str(data_home)
        process = subprocess.Popen([executable, '30'], env=environment)
        self.addCleanup(process.wait)
        self.addCleanup(process.kill)
        # Wait until the process runs the executable and shows its environment.
        proc = Path('/proc', str(process.pid))
        deadline = time.monotonic() + 10
        while os.readlink(proc / 'exe') != str(executable) or proc.joinpath('environ').read_bytes() in (b'', b'\0'):
            self.assertLess(time.monotonic(), deadline, 'the process did not start')
            time.sleep(0.01)
        return process

    def assert_kept_until(self, stop):
        self.assertFalse(retire(self.home, self.orca))
        self.assertTrue(self.copy.exists() and self.locks.exists())
        stop()
        self.retired()
        self.assert_removed()

    def retired(self):
        # Any Claude on this host that is starting or exiting shows no environment and holds the
        # copy for that moment, as in the yard, where the next discovery pass retries.
        deadline = time.monotonic() + 10
        while not retire(self.home, self.orca):
            self.assertLess(time.monotonic(), deadline, 'the unused copy was not removed')
            time.sleep(0.1)

    def assert_removed(self):
        self.assertEqual([], [path.name for path in self.data.iterdir()])
        self.assertEqual([], [path.name for path in (self.orca / 'state').iterdir()])
        self.assertTrue(self.developer.exists(), "the developer's Claude must stay")

    def stopped(self, process):
        process.kill()
        process.wait()

    def test_unused_copy_and_its_locks_are_removed_once_even_after_an_interruption(self):
        (self.data / 'claude').rename(self.data / '.claude.subyard-removing')
        self.release(self.data)
        self.retired()
        self.assert_removed()
        self.assertFalse(retire(self.home, self.orca))

    def test_copy_stays_while_a_claude_runs_from_it(self):
        process = self.running(self.copy)
        self.assert_kept_until(lambda: self.stopped(process))

    def test_copy_stays_while_a_claude_with_orca_data_home_can_update_into_it(self):
        self.running(self.developer)  # The developer's own sessions do not hold the copy.
        runtime = self.orca / 'config/orca/agent-runtimes/claude/2.1.300'
        downloads = self.home / '.claude/downloads'
        for directory in (runtime, downloads):
            directory.mkdir(parents=True)
        shutil.copy2(self.developer, runtime / 'claude')
        # The native installer's downloaded binary, while it writes a release into Orca's data home.
        shutil.copy2(self.developer, downloads / 'claude-2.1.300-linux-x64')
        for executable in (self.developer, runtime / 'claude', downloads / 'claude-2.1.300-linux-x64'):
            with self.subTest(executable=executable):
                process = self.running(executable, self.data)
                self.assert_kept_until(lambda: self.stopped(process))
                self.copy = self.release(self.data)
                self.locks.mkdir(parents=True)

    def test_copy_stays_while_it_is_the_developer_command(self):
        command = self.home / '.local/bin/claude'
        command.unlink()
        command.symlink_to(self.copy)

        def developer_updated():
            command.unlink()
            command.symlink_to(self.developer)
        self.assert_kept_until(developer_updated)


if __name__ == '__main__':
    unittest.main()
