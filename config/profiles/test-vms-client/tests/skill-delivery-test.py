#!/usr/bin/env python3
"""The client profile registers its skill and client, links Hermes, and retires on deselection."""
import importlib.util
import json
import os
from pathlib import Path
import re
import shlex
import subprocess
import sys
import tempfile
import unittest

sys.dont_write_bytecode = True
PROFILE = Path(__file__).resolve().parents[1]
ROOT = PROFILE.parents[2]
SKILL = PROFILE / 'skills/subyard-test-vms'
LINKS = ('.agents/skills', '.claude/skills', '.config/opencode/skills', '.pi/agent/skills', '.hermes/skills')
sys.path.insert(0, str(ROOT / 'tests/helpers'))
from skill_guidance import examples, require_guide

spec = importlib.util.spec_from_file_location('deliver', ROOT / 'config/skills/deliver.py')
deliver = importlib.util.module_from_spec(spec)
spec.loader.exec_module(deliver)


class ClientProfile(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory(dir='/tmp')
        self.root = Path(self.temporary.name)
        self.home = self.root / 'home' / 'agent'
        self.home.mkdir(parents=True)
        self.canonical = self.root / 'usr/local/share/subyard/skills/subyard-test-vms'

    def tearDown(self):
        self.temporary.cleanup()

    def provision(self, *arguments):
        environment = dict(os.environ, TEST_VMS_CLIENT_TEST_ROOT=str(self.root), DEV_USER='agent')
        return subprocess.run(['bash', str(PROFILE / 'provision.sh'), *arguments], env=environment,
                              capture_output=True, text=True).returncode

    def refresh(self, mode):
        # The same provider operation scripts/refresh-agent-skills.sh performs.
        args = type('Args', (), dict(root=self.root, home=self.home, uid=os.getuid(), gid=os.getgid(),
                                     provider='profile-test-vms-client', mode=mode, source=PROFILE / 'skills',
                                     registered=True, extra=False))()
        return deliver.delivery(args)

    def assert_delivered(self):
        for name in ('SKILL.md', 'client.sh', 'service-route.py'):
            path = self.canonical / name
            self.assertEqual(path.read_bytes(), (SKILL / name).read_bytes())
            self.assertEqual(path.stat().st_mode & 0o777, 0o644)
        self.assertEqual(self.canonical.stat().st_mode & 0o777, 0o755)
        for adapter in LINKS:
            link = self.home / adapter / 'subyard-test-vms'
            self.assertTrue(link.is_symlink(), adapter)
            self.assertEqual(os.readlink(link), str(self.canonical))

    def assert_retired(self):
        self.assertFalse(self.canonical.exists())
        for adapter in LINKS + ('.codex/skills',):
            self.assertFalse(os.path.lexists(self.home / adapter / 'subyard-test-vms'), adapter)
        self.assertFalse((self.root / 'var/lib/subyard/agent-skills/profile-test-vms-client.json').exists())

    def test_enable_refresh_disable_and_enable_again(self):
        self.assertEqual(self.provision('--check'), 10)
        self.assertEqual(self.provision(), 0)
        self.assert_delivered()
        text = (self.canonical / 'SKILL.md').read_text()
        opening, front, body = text.split('---\n', 2)
        self.assertEqual(opening, '')
        metadata = json.loads(subprocess.check_output(
            ['go', 'run', './tests/helpers/yaml-to-json'], cwd=ROOT, input=front, text=True))
        self.assertEqual(metadata['name'], self.canonical.name)
        self.assertTrue(metadata['description'].strip())
        require_guide(body, 'test-vms.md', 'pool-facts-for-agents')
        self.check_guidance(body)
        self.assertEqual(self.provision('--check'), 0)
        receipt = json.loads((self.root / 'var/lib/subyard/agent-skills/profile-test-vms-client.json').read_text())
        self.assertTrue(receipt['extra'])
        # Static refresh keeps the Hermes and pi links recorded at registration.
        self.assertEqual(self.refresh('check'), 0)
        (self.home / '.hermes/skills/subyard-test-vms').unlink()
        self.assertEqual(self.refresh('check'), 10)
        self.assertEqual(self.refresh('apply'), 0)
        self.assert_delivered()
        self.assertEqual(self.provision(), 0)
        self.assertEqual(self.refresh('check'), 0)
        # Deselection: static refresh removes the client, skill and every link.
        self.assertEqual(self.refresh('check-removed'), 10)
        self.assertEqual(self.refresh('remove'), 0)
        self.assert_retired()
        self.assertEqual(self.refresh('check-removed'), 0)
        self.assertEqual(self.provision('--check'), 10)
        self.assertEqual(self.provision(), 0)
        self.assert_delivered()

    def test_unrelated_user_skill_survives_retirement(self):
        user = self.home / '.hermes/skills/own-skill'
        user.mkdir(parents=True)
        (user / 'SKILL.md').write_text('---\nname: own-skill\ndescription: mine\n---\n')
        self.assertEqual(self.provision(), 0)
        self.assertEqual(self.refresh('remove'), 0)
        self.assertTrue((user / 'SKILL.md').is_file())

    def test_static_transport_carries_the_client(self):
        files = json.loads(subprocess.check_output([sys.executable, '-B', str(ROOT / 'config/skills/package.py'), 'files', str(ROOT)]))
        for name in ('SKILL.md', 'client.sh', 'service-route.py'):
            self.assertIn(f'config/profiles/test-vms-client/skills/subyard-test-vms/{name}', files)
        self.assertFalse([path for path in files if '__pycache__' in path or path.endswith('.pyc')])

    def check_guidance(self, body):
        prose = ' '.join(body.lower().split())
        self.assertLessEqual(len(prose.split()), 520, 'keep the skill brief enough for discovery')
        for state in ('available', 'held', 'busy', 'provisioning', 'draining', 'recovering', 'capacity',
                      'quarantined', 'stopped', 'legacy', 'unavailable'):
            self.assertRegex(prose, rf'\b{state}\b')
        for topic in (r'\broot\b', r'(?:reset|renew|extend)\w* .{0,25}idle', r'(?:cannot|can.t) reach',
                      r'private networks?', r'other slots', r'(?:nothing|no data) .{0,30}surviv',
                      r'(?:release|expiry).{0,20}(?:release|expiry)', r'e2e_quarantine',
                      r'capacity.{0,80}wait|wait.{0,80}capacity', r'recovering.{0,60}retry|retry.{0,60}recovering'):
            self.assertRegex(prose, topic)
        client = self.canonical / 'client.sh'
        help_text = subprocess.check_output(['bash', str(client), '--help'], text=True)
        known = set(re.findall(r'^  (\w+)\b', help_text, re.M))
        seen = set()
        handle = self.root / 'handles' / 'aabbccdd'
        handle.mkdir(parents=True)
        for name in ('active.lock', 'lease.json'):
            (handle / name).touch()
        for span in examples(body):
            args = shlex.split(span)
            if args[:2] == ['yard', 'test-vms']:
                self.assertIn(args[2], {'logs', 'recover'})
                self.assertEqual(args[3:5], ['--slot', 'N'])
                self.assertEqual(len(args), 5)
                continue
            if args[:1] == ['bash']:
                self.assertEqual(args[1], '/usr/local/share/subyard/skills/subyard-test-vms/client.sh')
                args = args[2:]
            elif args[:1] == ['client.sh']:
                args = args[1:]
            elif len(args) > 1 and args[0].startswith('--'):
                args = ['acquire', '--slot', 'N', *args]
            elif len(args) < 2:
                # Inline mentions such as "copy results out with exec" are references.
                continue
            elif args[0] not in known and 'HANDLE' not in args and not any(word.startswith('--') for word in args[1:]):
                continue
            self.assertIn(args[0], known, span)
            seen.add(tuple(args[:4]))
            value_index = args.index('--image') + 1 if '--image' in args else len(args) - 1
            self.assertLess(value_index, len(args), span)
            variants = args[value_index].split('|') if '--image' in args else [args[value_index]]
            for value in variants:
                invocation = [*args[:value_index], value, *args[value_index + 1:]]
                invocation = [{'N': '2', 'HANDLE': handle.name, 'COMMAND': 'true'}.get(word, word)
                              for word in invocation if word != '[ARG...]']
                result = subprocess.run(['bash', '-ec', '''
                    source "$1"
                    HANDLE_BASE="$2"
                    shift 2
                    # Stub the service and lease transport after the real CLI parser.
                    resolve_service_selection() { exit 0; }
                    load_handle() { VM_COUNT=2; CLIENT_CONFIG=fixture; }
                    handle_keeper_running() { :; }
                    release_handle() { :; }
                    ssh() { :; }
                    client_main "$@"
                ''', 'skill-example', str(client), str(handle.parent), *invocation], capture_output=True, text=True)
                self.assertEqual(result.returncode, 0, f'{span}: {result.stderr}')
        self.assertLessEqual({'status', 'acquire', 'exec', 'release', 'leases', 'logs', 'errors'},
                             {command[0] for command in seen})
        self.assertIn(('exec', 'HANDLE', '--', 'true'), seen, 'include an idle-renewal example')


if __name__ == '__main__':
    unittest.main()
