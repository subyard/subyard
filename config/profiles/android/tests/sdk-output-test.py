#!/usr/bin/env python3
"""A failed SDK manager leaves its last lines in the service journal, not in the client error."""
import contextlib
import importlib.util
import io
from pathlib import Path
import tempfile
import threading
import unittest

PROFILE = Path(__file__).resolve().parents[1]
spec = importlib.util.spec_from_file_location('android_pool', PROFILE / 'pool.py')
pool = importlib.util.module_from_spec(spec)
spec.loader.exec_module(pool)


class SdkOutputTest(unittest.TestCase):
    def fail_installer(self, body):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            manager = root / 'cmdline-tools/latest/bin/sdkmanager'
            manager.parent.mkdir(parents=True)
            manager.write_text('#!/bin/sh\n' + body + 'exit 7\n')
            manager.chmod(0o755)
            with contextlib.redirect_stderr(io.StringIO()) as journal, self.assertRaises(pool.PoolError) as raised:
                pool.SdkManagerRun().run(root, root, ['platforms;android-36'], '/opt/jdk', root, root,
                                         threading.Event(), 30, root, 0, 'image installation', 'cancelled')
        return str(raised.exception), journal.getvalue()

    def test_last_lines_reach_only_the_journal_without_credentials(self):
        message, journal = self.fail_installer(
            "printf '[===      ] 10%% Computing updates...\\r[====     ] 20%%\\r\\n'\n"
            "echo 'Warning: Observed package id in inconsistent location'\n"
            "echo 'Download https://user:canary@dl.example.test/image.zip?sig=canary failed'\n"
            "echo 'Authorization: Bearer canary'\n")
        self.assertEqual(journal.splitlines(), [
            'Android SDK image installation: Warning: Observed package id in inconsistent location',
            'Android SDK image installation: Download https://dl.example.test/image.zip failed',
            'Android SDK image installation: <redacted>'])
        self.assertIn('exit 7', message)
        self.assertNotIn('inconsistent location', message)

    def test_silence_is_reported(self):
        self.assertEqual(self.fail_installer('')[1], 'Android SDK image installation: no output\n')


if __name__ == '__main__':
    unittest.main()
