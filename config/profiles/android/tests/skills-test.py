#!/usr/bin/env python3
"""Android owns the installed skill's delivery and broker example."""
import importlib.util
import json
import os
from pathlib import Path
import shlex
import subprocess
import sys
import tempfile
import unittest

PROFILE = Path(__file__).resolve().parents[1]
ROOT = PROFILE.parents[2]
sys.path.insert(0, str(ROOT/'tests/helpers'))
from skill_guidance import examples, require_guide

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
            require_guide(body, 'android.md', 'additional-sdk-packages')
            client_spec = importlib.util.spec_from_file_location('client', PROFILE/'client.py')
            client = importlib.util.module_from_spec(client_spec)
            client_spec.loader.exec_module(client)
            pool_spec = importlib.util.spec_from_file_location('pool', PROFILE/'pool.py')
            pool = importlib.util.module_from_spec(pool_spec)
            pool_spec.loader.exec_module(pool)
            subprocess.run([sys.executable, str(PROFILE/'client.py'), '--help'], capture_output=True, check=True)
            self.check_guidance(body, client, pool.SdkPackages.validate)
            self.assertEqual(skill.resolve(),(home/'.claude/skills/subyard-android/SKILL.md').resolve())
            args.mode='remove'
            deliver.delivery(args)
            self.assertFalse(skill.exists())

    def check_guidance(self, body, client, validate_packages):
        spans = set(examples(body))
        defaults = subprocess.check_output(['bash', '-ec', '''
            source "$1"
            printf '%s\n' "$ANDROID_HOME" "$JAVA_HOME" "$GRADLE_USER_HOME" "$YARD_GRADLE_USER_HOME"
        ''', 'profile-defaults', str(PROFILE/'profile.conf')], text=True).splitlines()
        daemon_flag = client.gradle_without_daemon(None)['GRADLE_OPTS']
        self.assertLessEqual(set(defaults) | {daemon_flag, 'GRADLE_OPTS', '--no-daemon',
            '/etc/profile.d/subyard-android.sh', 'ANDROID_SERIAL', 'ADB_SERVER_SOCKET', 'ANDROID_ADB_SERVER_PORT'}, spans)
        prose = ' '.join(body.lower().split())
        for topic in (r'login shell', r'read.only', r'licenses? .{0,55}automat',
                      r'add.only|only adds', r'readiness .{0,25}unknown|cannot .{0,25}readiness'):
            self.assertRegex(prose, topic)
        seen = set()
        for span in spans:
            args = shlex.split(span)
            bounded = args[:1] == ['timeout']
            if bounded:
                self.assertTrue(args[1].isdigit() and 0 < int(args[1]) <= 30, span)
                self.assertEqual(args[2], 'android-broker', span)
                args = args[2:]
            if args[:1] == ['android-broker']:
                args = args[1:]
            elif args != ['unshare'] and '--lease-file' not in args:
                continue
            # The prose names the install command before referring readers to its package grammar.
            if args == ['sdk', 'install']:
                args.append('platforms;android-35')
            if args == ['unshare']:
                args.extend(['--lease-file', 'ABSOLUTE_PATH'])
            parsed = client.validate(args)
            seen.add((parsed.verb, getattr(parsed, 'sdk_verb', None)))
            if parsed.verb in {'catalog', 'status'}:
                self.assertTrue(bounded, span)
            if getattr(parsed, 'sdk_verb', None) == 'install':
                validate_packages(parsed.packages)
            if parsed.verb == 'run':
                self.assertEqual(parsed.command[:2], ['--', './gradlew'])
                self.assertIn(':app:connectedDebugAndroidTest', parsed.command[2:])
        self.assertLessEqual({('catalog', None), ('status', None), ('run', None), ('acquire', None),
                              ('share', None), ('unshare', None), ('sdk', 'list'), ('sdk', 'install')}, seen)


if __name__ == '__main__':
    unittest.main()
