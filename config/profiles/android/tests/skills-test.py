#!/usr/bin/env python3
"""Android owns the installed skill's delivery and broker example."""
import importlib.util
import json
import os
from pathlib import Path
import re
import shlex
import subprocess
import tempfile
import unittest
from urllib.parse import urlsplit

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
            opening, front, body = content.split('---\n', 2)
            self.assertEqual(opening, '')
            metadata = json.loads(subprocess.check_output(
                ['go', 'run', './tests/helpers/yaml-to-json'], cwd=ROOT, input=front, text=True))
            self.assertEqual(metadata['name'], skill.parent.name)
            self.assertTrue(metadata['description'].strip())
            links = [urlsplit(link) for link in re.findall(r'\]\(([^)\s]+)\)', body)]
            self.assertTrue(any(link.path.endswith('/docs/android.md') and
                                link.fragment == 'additional-sdk-packages' for link in links))
            examples = re.findall(r'^```(?:sh|bash|shell)\n(.*?)^```$', body, re.MULTILINE | re.DOTALL)
            commands = (shlex.split(example) for example in examples)
            invocation = next((command for command in commands if command[:2] == ['android-broker', 'run']), None)
            self.assertIsNotNone(invocation, 'skill needs an android-broker run example')
            client_spec = importlib.util.spec_from_file_location('client', PROFILE/'client.py')
            client = importlib.util.module_from_spec(client_spec)
            client_spec.loader.exec_module(client)
            parsed = client.parser().parse_args(invocation[1:])
            self.assertEqual(parsed.command[:2], ['--', './gradlew'])
            self.assertIn(':app:connectedDebugAndroidTest', parsed.command[2:])
            self.assertEqual(skill.resolve(),(home/'.claude/skills/subyard-android/SKILL.md').resolve())
            args.mode='remove'
            deliver.delivery(args)
            self.assertFalse(skill.exists())


if __name__ == '__main__':
    unittest.main()
