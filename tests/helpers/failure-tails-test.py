#!/usr/bin/env python3
"""Disposable integration diagnostics come only from the owned directory, without following links."""
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


class FailureTailsTest(unittest.TestCase):
    def test_failure_tails_need_the_marker_and_never_follow_links(self):
        helper = Path(__file__).with_name('failure-tails.py')
        with tempfile.TemporaryDirectory(dir='/tmp') as temporary:
            root = Path(temporary)/'state'
            root.mkdir(mode=0o700)
            (root/'.marker').write_text('fixture-owned\n')
            outside = Path(temporary)/'outside'
            outside.write_text('symlink-target-must-not-appear')
            (root/'link.log').symlink_to(outside)
            os.mkfifo(root/'pipe.log')
            (root/'small.log').write_text('complete diagnostic')

            def invoke(state=root, marker='fixture-owned'):
                return subprocess.run([sys.executable, '-B', str(helper), str(state), marker],
                                      capture_output=True, timeout=10)
            result = invoke()
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn(b'complete diagnostic', result.stderr)
            self.assertNotIn(b'symlink-target-must-not-appear', result.stderr)
            self.assertNotEqual(invoke(marker='foreign').returncode, 0)
            linked = Path(temporary)/'linked-state'
            linked.symlink_to(root, target_is_directory=True)
            self.assertNotEqual(invoke(state=linked).returncode, 0)
            (root/'.marker').unlink()
            (root/'.marker').symlink_to(outside)
            self.assertNotEqual(invoke(marker='symlink-target-must-not-appear').returncode, 0)


if __name__ == '__main__':
    unittest.main()
