#!/usr/bin/env python3
"""Android owns the installed skill's delivery and broker example."""
import importlib.util
import os
from pathlib import Path
import re
import shlex
import subprocess
import sys
import tempfile
import unittest

PROFILE = Path(__file__).resolve().parents[1]
ROOT = PROFILE.parents[2]
spec = importlib.util.spec_from_file_location('deliver', ROOT/'config/skills/deliver.py')
deliver = importlib.util.module_from_spec(spec)
spec.loader.exec_module(deliver)


class AndroidSkill(unittest.TestCase):
    def test_delivery_and_content(self):
        with tempfile.TemporaryDirectory(dir='/tmp') as temporary:
            root = Path(temporary)
            home = root/'home'
            home.mkdir()
            args = type('Args', (), dict(root=root, home=home, uid=os.getuid(), gid=os.getgid(), provider='profile-android', mode='apply', source=PROFILE/'skills', registered=False, extra=False))()
            deliver.delivery(args)
            skill = home/'.agents/skills/subyard-android/SKILL.md'
            content = skill.read_text()
            source = PROFILE/'skills/subyard-android/SKILL.md'
            self.assertEqual(skill.read_bytes(), source.read_bytes())
            client_spec = importlib.util.spec_from_file_location('client', PROFILE/'client.py')
            client = importlib.util.module_from_spec(client_spec)
            client_spec.loader.exec_module(client)
            subprocess.run([sys.executable, str(PROFILE/'client.py'), '--help'], capture_output=True, check=True)
            validated = 0
            for block in re.findall(r'^```(?:sh|bash|shell)[ \t]*\n(.*?)^```[ \t]*$', content, re.M | re.S):
                for line in block.replace('\\\n', '').splitlines():
                    if command := shlex.split(line, comments=True):
                        self.assertEqual(command[0], 'android-broker', line)
                        try:
                            client.validate(command[1:])
                        except SystemExit as exc:
                            self.assertEqual(exc.code, 0, line)
                        validated += 1
            self.assertGreater(validated, 0, 'skill must contain at least one shell example command')
            self.assertEqual(skill.resolve(),(home/'.claude/skills/subyard-android/SKILL.md').resolve())
            args.mode='remove'
            deliver.delivery(args)
            self.assertFalse(skill.exists())


if __name__ == '__main__':
    unittest.main()
