#!/usr/bin/env python3
"""Exercise boot registration and repair through the actual owner hook."""
from concurrent.futures import ThreadPoolExecutor
import hashlib
import json
import os
from pathlib import Path
import pwd
import shutil
import subprocess
import tempfile
import unittest


PROFILE = Path(__file__).resolve().parents[1]
ROOT = PROFILE.parents[2]


class OwnerFixture(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory(prefix='github-registration-', dir='/tmp')
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)
        package = self.root/'runtime/config/profiles/github'
        for name in ('owner.sh', 'provision.sh', 'git_wiring.py', 'SKILL.md', 'skills.json',
                     'bin/subyard-github', 'bin/git-remote-subyard-github'):
            (package/name).parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(PROFILE/name, package/name)
        self.owner = package/'owner.sh'
        engine = package/'bin/broker'
        engine.write_bytes(b'fixture native engine\n')
        engine.chmod(0o700)
        self.digest = hashlib.sha256(engine.read_bytes()).hexdigest()
        for name in ('lib/engine-context.sh', 'lib/ui.sh', 'lib/host.sh',
                     'lib/download.sh', 'lib-power.sh'):
            target = self.root/'runtime/scripts'/name
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(ROOT/'scripts'/name, target)
        shared = self.root/'runtime/config/skills'
        shared.mkdir()
        shutil.copy2(ROOT/'config/skills/deliver.py', shared/'deliver.py')
        self.home = self.root/'home'
        self.home.mkdir()
        self.unit = self.home/'.config/systemd/user/subyard-github-fixture.service'
        self.link = self.unit.parent/'default.target.wants'/self.unit.name
        self.control = self.root/'control.json'
        self.log = self.root/'calls.jsonl'
        self.save({'active': False, 'enabled': False, 'graph': False, 'fragment': str(self.unit)})
        commands = self.root/'commands'
        commands.mkdir()
        shim = commands/'shim'
        shim.write_text('''#!/usr/bin/env python3
import hashlib,json,os,pathlib,sys,time
args=sys.argv[1:]; name=pathlib.Path(sys.argv[0]).name
control=pathlib.Path(os.environ['CONTROL']); state=json.loads(control.read_text())
with open(os.environ['CALLS'],'a') as log: log.write(json.dumps([name,*args])+'\\n')
unit=pathlib.Path(os.environ['UNIT']); link=unit.parent/'default.target.wants'/unit.name
def save(): control.write_text(json.dumps(state))
def digest(data): return hashlib.sha256(data).hexdigest()
data=pathlib.Path(os.environ['SUBYARD_HOME'])/'github-broker'
def load():
    # A starting broker reads the installed engine and its transport file.
    state['loaded']=[digest((data/'fixture-engine').read_bytes()),json.loads((data/'fixture.json').read_text()).get('access_mode')]
def guest(args,payload):
    # The yard's side keeps what the real owner delivered to it.
    joined=' '.join(args)
    if 'mktemp /usr/local/libexec' in joined: state['guest_digest']=digest(payload)
    elif 'bash' in args:
        mode=next(value.split('=',1)[1] for value in args if value.startswith('GITHUB_ACCESS_MODE='))
        if args[-1]=='subyard': state['guest_mode']=mode
        elif args[-1]=='--check' and state['guest_mode']!=mode: sys.exit(10)
    elif 'status' in args:
        broker,mode=state['loaded']
        state['status_output']=json.dumps(dict(protocol=1,broker_sha256=broker,client_sha256=state['guest_digest'],**({'mode':mode} if mode else {})))
    save()
if name=='loginctl': print(state.get('linger','yes')); sys.exit(0)
if name=='incus':
    payload=sys.stdin.buffer.read()
    if 'model' in state: guest(args,payload)
    if 'sha256sum' in args: print(state.get('guest_digest',os.environ['ENGINE_DIGEST'])+'  client')
    if 'status' in args:
        print(state.get('status_output',json.dumps(dict(configured=False,protocol=1,broker_sha256=os.environ['ENGINE_DIGEST'],client_sha256=os.environ['ENGINE_DIGEST']))))
        sys.exit(state.get('status_exit',0))
    sys.exit(0)
assert args.pop(0)=='--user'
action=args.pop(0)
if action=='is-enabled': sys.exit(0 if state['enabled'] else 1)
if action=='is-active': sys.exit(0 if state['active'] else 3)
if action=='show':
    if '--property=NeedDaemonReload' in args: print('yes' if state.get('model') and state['unit']!=digest(unit.read_bytes()) else state.get('reload','no'))
    elif 'default.target' in args: print(unit.name if state['graph'] else '')
    elif '--property=FragmentPath' in args: print(state['fragment'])
    elif '--property=ActiveState,SubState,ActiveEnterTimestampMonotonic,Job' in args:
        print('ActiveState='+state.get('active_state','active' if state['active'] else 'inactive'))
        print('SubState='+state.get('sub_state','running'))
        print('ActiveEnterTimestampMonotonic='+str(state.get('active_since',int(time.monotonic()*1000000))))
        print('Job='+state.get('job',''))
    else: raise AssertionError(args)
elif action=='enable':
    link.parent.mkdir(parents=True,exist_ok=True)
    if not link.is_symlink(): link.symlink_to(unit)
    state['enabled']=True; state['graph']=True; save()
elif action=='daemon-reload': state['graph']=link.is_symlink(); state['unit']=digest(unit.read_bytes()); save()
elif action in ('start','restart'):
    state['active']=True
    if 'model' in state: load()
    save()
elif action=='show-environment': sys.exit(state.get('manager_exit',0))
else: raise AssertionError([action,*args])
''')
        shim.chmod(0o755)
        for name in ('incus', 'systemctl', 'loginctl'):
            (commands/name).symlink_to(shim)
        self.environment = dict(os.environ, PATH=str(commands)+':'+os.environ['PATH'],
            CONTROL=str(self.control), CALLS=str(self.log), UNIT=str(self.unit), ENGINE_DIGEST=self.digest,
            SUBYARD_ENGINE_CONTEXT='1', SUBYARD_ENGINE_CONTEXT_SCHEMA='1',
            SUBYARD_OPERATOR_HOME=str(self.home), SUBYARD_CONFIG_DIR=str(self.root/'runtime/config'),
            SUBYARD_CONFIG_HOME=str(self.root/'config'), SUBYARD_HOME=str(self.root/'data'),
            STORAGE_PATH=str(self.root/'storage'), HOST_BASE=str(self.root/'host'),
            RESTRICTED_DISK_PATHS=str(self.root/'host'), ACCESS_KIND='local', YARD_KIND='container',
            YARD_INSTANCE_NAME='fixture', INCUS_PROJECT='fixture', INCUS_BRIDGE='fixture',
            SSH_HOST='fixture', SSH_PORT='2222', DEV_USER='dev', DEV_UID='1000', DEV_SUDO='no',
            FORWARD_SSH_AGENT='0', NESTED_E2E_VMS='0', SUBYARD_YARD='fixture', SUBYARD_PROFILE_SELECTED='1')
        self.run_owner('--yes')
        self.log.write_text('')

    def save(self, state):
        self.control.write_text(json.dumps(state))

    def drift(self, **changes):
        state = json.loads(self.control.read_text())
        state.update(changes)
        self.save(state)

    def run_owner(self, argument, success=True):
        result = subprocess.run(['bash', str(self.owner), argument], env=self.environment, stdin=subprocess.DEVNULL,
                                capture_output=True, text=True, timeout=30)
        if success:
            self.assertEqual(result.returncode, 0, result.stderr)
        else:
            self.assertEqual(result.returncode, 1, result.stderr)
        return result

    def calls(self):
        return [json.loads(line) for line in self.log.read_text().splitlines()]

class OwnerRegistrationTest(OwnerFixture):
    def test_startup_distinguishes_transport_delay_from_stable_payload_drift(self):
        def startup():
            result = self.run_owner('--startup-check')
            self.assertEqual(result.stderr, '')
            self.assertFalse(any(call[0] == 'systemctl' and call[2] in
                ('start', 'restart', 'enable', 'daemon-reload') for call in self.calls()))
            self.assertFalse(any('--check' in call for call in self.calls()))
            return json.loads(result.stdout)
        self.assertEqual(startup(), {'state': 'ready'})
        self.drift(active=False)
        self.assertEqual(startup(), {'state': 'drift'})
        for state, sub in (('failed','failed'), ('activating','auto-restart')):
            self.drift(active_state=state, sub_state=sub)
            self.assertEqual(startup(), {'state': 'drift'})
        self.drift(active_state='activating', sub_state='start')
        self.assertEqual(startup()['reason'], 'unit-start-pending')
        self.drift(active_state='active', sub_state='running')
        self.drift(active=True, status_exit=1)
        self.assertEqual(startup()['reason'], 'transport-unavailable')
        self.drift(active_since=1)
        self.assertEqual(startup(), {'state': 'drift'})
        self.drift(active_since=int(__import__('time').monotonic()*1000000))
        (self.root/'data/github-broker/fixture-engine').write_bytes(b'stable predecessor engine')
        self.drift(status_exit=0, guest_digest='b'*64,
                   status_output=json.dumps(dict(configured=False, protocol=1, broker_sha256='c'*64, client_sha256='b'*64)))
        self.assertEqual(startup(), {'state': 'drift'})
        self.drift(status_output=json.dumps(dict(configured=False)))
        self.assertEqual(startup(), {'state': 'drift'})
        # Deferred repair still waits for the installed broker connection.
        self.drift(status_exit=1)
        self.assertEqual(startup()['state'], 'starting')
        self.drift(enabled=False)
        self.assertEqual(startup(), {'state': 'drift'})

    def test_startup_anchor_keeps_reconnect_transient_until_core_refuses(self):
        def startup():
            result = self.run_owner('--startup-check')
            self.assertEqual(result.stderr, '')
            return json.loads(result.stdout)
        self.drift(active_state='activating', sub_state='auto-restart', active_since=1)
        self.assertEqual(startup(), {'state':'drift'})
        for budget in ('30000', '1', '0'):
            self.environment['SUBYARD_STARTUP_REMAINING_MS'] = budget
            result = startup()
            self.assertEqual(result['state'], 'starting')
            self.assertEqual(result['reason'], 'broker-reconnecting')
            self.assertIn('yard migrate', result['hint'])
            self.drift(active_state='active', sub_state='running', status_exit=1)
            self.assertEqual(startup()['reason'], 'transport-unavailable')
            self.drift(active_state='activating', sub_state='auto-restart')
        self.environment.pop('SUBYARD_STARTUP_REMAINING_MS')
        self.drift(active_state='active', sub_state='running')
        self.assertEqual(startup(), {'state':'drift'})
        self.environment['SUBYARD_STARTUP_REMAINING_MS'] = '30000'
        self.drift(active_state='failed', job='')
        self.assertEqual(startup(), {'state':'drift'})
        self.drift(active_state='inactive', job='')
        self.assertEqual(startup(), {'state':'drift'})
        self.drift(job='17')
        self.assertEqual(startup()['reason'], 'unit-start-pending')

    def test_read_only_check_requires_exact_link_fragment_and_loaded_dependency(self):
        for kind in ('missing', 'dangling', 'foreign', 'fragment', 'graph'):
            with self.subTest(kind=kind):
                self.link.unlink(missing_ok=True)
                self.link.parent.mkdir(parents=True, exist_ok=True)
                self.link.symlink_to(self.unit)
                self.drift(graph=True, fragment=str(self.unit))
                if kind == 'missing':
                    self.link.unlink()
                elif kind in ('dangling', 'foreign'):
                    self.link.unlink()
                    target = self.root/kind
                    if kind == 'foreign':
                        target.write_text('foreign unit')
                    self.link.symlink_to(target)
                else:
                    self.drift(**({'fragment': '/foreign/unit'} if kind == 'fragment' else {'graph': False}))
                self.log.write_text('')
                result = self.run_owner('--check', success=False)
                reason = {'missing': 'boot-link-missing', 'dangling': 'boot-link-target-mismatch',
                          'foreign': 'boot-link-target-mismatch', 'fragment': 'unit-fragment-mismatch',
                          'graph': 'boot-dependency-unloaded'}[kind]
                self.assertEqual(result.stderr, f'subyard-profile-readiness-v1 {reason}\n')
                self.assertFalse(any(call[0] == 'systemctl' and call[2] in
                    ('start', 'restart', 'enable', 'daemon-reload') for call in self.calls()))
                self.environment['SUBYARD_PROFILE_STOPPED'] = '1'
                self.run_owner('--check', success=False)
                self.environment.pop('SUBYARD_PROFILE_STOPPED')

    def test_check_root_follows_lingering_and_the_user_manager(self):
        self.run_owner('--check-root')
        # Work without root stays without root.
        self.drift(active=False)
        self.run_owner('--check-root')
        for change in ({'linger': 'no'}, {'linger': 'yes', 'manager_exit': 1}):
            self.drift(**change)
            self.run_owner('--check-root', success=False)
        self.environment['SUBYARD_PROFILE_SELECTED'] = '0'
        self.run_owner('--check-root')
        self.assertFalse(any(call[0] == 'systemctl' and call[2] != 'show-environment' for call in self.calls()))

    def test_complete_selected_check_probes_installed_and_loaded_guest_once(self):
        self.run_owner('--check')
        guest = [call for call in self.calls() if call[0] == 'incus']
        self.assertEqual(len(guest), 3)
        self.assertEqual(sum('sha256sum' in call for call in guest), 1)
        self.assertEqual(sum('--check' in call for call in guest), 1)
        self.assertEqual(sum('status' in call for call in guest), 1)
        self.assertFalse(any(call[0] == 'systemctl' and call[2] in
            ('start', 'restart', 'enable', 'daemon-reload') for call in self.calls()))

    def test_selected_check_rejects_failed_or_malformed_loaded_identity(self):
        for output, status in (('{broken', 0), ('[]', 0),
                               (json.dumps(dict(protocol=1,broker_sha256='c'*64,client_sha256=self.digest)), 0),
                               (json.dumps(dict(protocol=1,broker_sha256=self.digest,client_sha256=self.digest)), 1)):
            with self.subTest(output=output, status=status):
                self.drift(status_output=output, status_exit=status)
                result = self.run_owner('--check', success=False)
                self.assertEqual(result.stderr, 'subyard-profile-readiness-v1 transport-unavailable\n')

    def test_selected_check_rejects_installed_guest_engine_drift(self):
        self.drift(guest_digest='c'*64)
        self.run_owner('--check', success=False)
        self.assertFalse(any('status' in call for call in self.calls()))

    def test_selected_check_rejects_inactive_service(self):
        self.drift(active=False)
        result = self.run_owner('--check', success=False)
        self.assertEqual(result.stderr, 'subyard-profile-readiness-v1 unit-inactive\n')
        self.assertFalse(any(call[0] == 'incus' for call in self.calls()))

    def test_registration_only_repair_preserves_payloads_and_healthy_process(self):
        protected = [self.unit, self.root/'data/github-broker/fixture.json',
                     self.root/'data/github-broker/fixture-engine']
        before = [(p.read_bytes(), p.stat().st_ino) for p in protected]
        self.drift(graph=False)
        self.run_owner('--yes')
        self.assertTrue(json.loads(self.control.read_text())['graph'])
        self.assertEqual(before, [(p.read_bytes(), p.stat().st_ino) for p in protected])
        self.assertFalse(any(call[0] == 'systemctl' and call[2] == 'restart' for call in self.calls()))
        self.log.write_text('')
        self.run_owner('--yes')
        self.assertFalse(any(call[0] == 'systemctl' and call[2] in
            ('start', 'restart', 'enable', 'daemon-reload') for call in self.calls()))

    def test_foreign_registration_is_preserved_and_refused(self):
        self.link.unlink()
        foreign = self.root/'foreign.service'
        foreign.write_text('foreign service')
        self.link.symlink_to(foreign)
        self.run_owner('--yes', success=False)
        self.assertEqual(self.link.readlink(), foreign)
        self.assertEqual(foreign.read_text(), 'foreign service')

    def test_inactive_broker_recovers_without_payload_reinstallation(self):
        before = self.unit.stat().st_ino
        self.drift(active=False, graph=False)
        self.run_owner('--yes')
        self.assertEqual(self.unit.stat().st_ino, before)
        self.assertTrue(json.loads(self.control.read_text())['active'])
        self.run_owner('--check')

    def test_payload_drift_still_reinstalls_and_restarts(self):
        installed = self.root/'data/github-broker/fixture-engine'
        installed.write_text('obsolete engine')
        self.run_owner('--yes')
        self.assertEqual(hashlib.sha256(installed.read_bytes()).hexdigest(), self.digest)
        self.assertTrue(any(call[0] == 'systemctl' and call[2] == 'restart' for call in self.calls()))

    def test_unrepairable_loaded_fragment_refuses_before_start(self):
        self.drift(active=False, fragment='/foreign/unit')
        self.run_owner('--yes', success=False)
        self.assertFalse(any(call[0] == 'systemctl' and call[2] in
            ('start', 'restart') for call in self.calls()))


class AccessModeActivationTest(OwnerFixture):
    """Kill the real owner run after each of its steps, then let the next run finish."""

    def setUp(self):
        super().setUp()
        self.steps = self.root/'steps'
        real = self.root/'real'
        real.mkdir()
        for name in ('mv', 'incus', 'systemctl'):
            (real/name).symlink_to(shutil.which(name) if name == 'mv' else self.root/'commands/shim')
            wrapper = self.root/'commands'/name
            wrapper.unlink(missing_ok=True)
            # A finished step is counted; the chosen one takes the owner down like SIGKILL.
            wrapper.write_text(f"""#!/bin/bash
{real/name} "$@"; code=$?
case "$*" in *is-active*|*is-enabled*|*show*|*--check*|*sha256sum*|*status*) exit $code ;; esac
[ -n "${{KILL_AT:-}}" ] || exit $code
printf '%s\\n' "{name} ${{*%%$'\\n'*}}" >> "$STEPS"
[ "$(wc -l < "$STEPS")" != "$KILL_AT" ] || kill -KILL 0
exit $code
""")
            wrapper.chmod(0o755)
        self.environment['STEPS'] = str(self.steps)

    def install(self, mode, predecessor=False):
        """Converge on one mode; a predecessor has another engine and reports no mode."""
        self.environment['GITHUB_ACCESS_MODE'] = mode
        self.drift(model=True, guest_digest=self.digest, guest_mode='', loaded=['', None], unit='')
        self.run_owner('--yes')
        if predecessor:
            engine = self.root/'data/github-broker/fixture-engine'
            engine.write_bytes(b'published engine')
            self.unit.write_text(self.unit.read_text().replace('256M', '128M'))
            old = hashlib.sha256(b'published engine').hexdigest()
            self.drift(guest_digest=old, loaded=[old, None], unit=hashlib.sha256(self.unit.read_bytes()).hexdigest())
        else:
            self.run_owner('--check')

    def interrupt(self, number):
        self.steps.write_text('')
        result = subprocess.run(['bash', str(self.owner), '--yes'], env=dict(self.environment, KILL_AT=str(number)),
                                stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=20, start_new_session=True)
        return result.returncode == -9

    @staticmethod
    def copy(source, target):
        if source.is_file():
            shutil.copy2(source, target)
            return
        if target.exists():
            shutil.rmtree(target)
        shutil.copytree(source, target, symlinks=True)

    def restart_broker(self):
        files = self.root/'data/github-broker'
        self.drift(loaded=[hashlib.sha256((files/'fixture-engine').read_bytes()).hexdigest(),
                           json.loads((files/'fixture.json').read_text()).get('access_mode')])

    def loaded(self):
        return json.loads(self.control.read_text())['loaded']

    def interruption_variant(self, before, after, predecessor=False, broker_restarts=False):
        self.install(before, predecessor)
        saved = {path: self.root/f'saved-{path.name}' for path in (self.home, self.root/'data', self.control)}
        for path, copy in saved.items():
            self.copy(path, copy)
        self.environment['GITHUB_ACCESS_MODE'] = after
        self.assertFalse(self.interrupt(1000), 'the owner run has no end')
        steps = self.steps.read_text().splitlines()
        restart = next(number for number, step in enumerate(steps, 1) if ' restart ' in step)
        numbers = range(1, len(steps)+1)
        self.assertGreaterEqual(len(numbers), 9, 'the owner run was not interrupted at each step')
        if broker_restarts:
            # systemd replaces a broker that lost its transport. That matters only
            # between the new transport file and the owner's own restart.
            numbers = range(next(number for number, step in enumerate(steps, 1) if step.startswith('mv ') and 'fixture.json' in step), restart+1)
        for number in numbers:
            for path, copy in saved.items():
                self.copy(copy, path)
            where = f'{before} to {after}, predecessor={predecessor}, killed after: {steps[number-1]}'
            self.assertTrue(self.interrupt(number), where)
            if broker_restarts:
                self.restart_broker()
            checked = subprocess.run(['bash', str(self.owner), '--check'], env=self.environment, stdin=subprocess.DEVNULL,
                                     capture_output=True, text=True, timeout=30)
            if checked.returncode == 0:
                self.assertEqual(self.loaded(), [self.digest, after], 'an old broker looks current; '+where)
            if not broker_restarts and number < restart:
                self.assertNotEqual(checked.returncode, 0, 'the old broker is not reported; '+where)
            self.run_owner('--yes')
            self.assertEqual(self.loaded(), [self.digest, after], where)
        self.run_owner('--check')

    def test_every_interruption_is_visible_and_repaired(self):
        def run(variant):
            fixture = AccessModeActivationTest()
            try:
                fixture.setUp()
                fixture.interruption_variant(**variant)
            finally:
                fixture.doCleanups()
        variants = (dict(before='token', after='proxy', predecessor=True), dict(before='proxy', after='token'),
                    dict(before='token', after='proxy', broker_restarts=True))
        with ThreadPoolExecutor(len(variants)) as pool:
            for result in [pool.submit(run, variant) for variant in variants]:
                result.result()

    def test_unrestarted_broker_is_named_and_only_restarted(self):
        self.install('token')
        self.environment['GITHUB_ACCESS_MODE'] = 'proxy'
        self.run_owner('--yes')
        self.drift(loaded=[self.digest, 'token'])
        result = self.run_owner('--check', success=False)
        self.assertEqual(result.stderr, 'subyard-profile-readiness-v1 loaded-configuration-mismatch\n')
        before = self.unit.stat().st_ino
        self.run_owner('--yes')
        self.assertEqual((self.loaded(), self.unit.stat().st_ino), ([self.digest, 'proxy'], before))

    def test_unloaded_unit_change_is_not_current(self):
        self.install('proxy')
        self.drift(unit='previous')
        self.assertIn('loaded-configuration-mismatch', self.run_owner('--check', success=False).stderr)
        self.run_owner('--yes')
        self.run_owner('--check')


class InstalledCommandTest(unittest.TestCase):
    def test_installed_commands_carry_the_access_mode(self):
        """Run the whole provisioning below a scratch prefix, then its commands."""
        with tempfile.TemporaryDirectory(prefix='github-provision-', dir='/tmp') as temporary:
            root = Path(temporary)
            package, commands, home = root/'package', root/'commands', root/'home'
            shutil.copytree(PROFILE/'bin', package/'bin', ignore=shutil.ignore_patterns('broker'))
            for directory in (commands, home):
                directory.mkdir()
            for name in ('git_wiring.py', 'SKILL.md', 'skills.json'):
                shutil.copy2(PROFILE/name, package/name)
            (package/'provision.sh').write_text((PROFILE/'provision.sh').read_text().replace('/usr/local/', f'{root}/usr/'))
            (package/'agent-skills.py').write_text('')  # skills have their own tests
            engine = root/'usr/libexec/subyard/github-client'
            engine.parent.mkdir(parents=True)
            engine.write_text('#!/bin/sh\nprintf "%s\\n" "$*"\n')
            engine.chmod(0o755)
            user = pwd.getpwuid(os.getuid()).pw_name
            # The account lookup leads to the scratch home; ownership stays the caller's.
            for name, body in (('getent', f'echo "{user}:x:1:1::{home}:/bin/sh"'), ('gh', 'exit 0'),
                               ('id', '[ "$*" != -u ] || { echo 0; exit; }; exec /usr/bin/id "$@"')):
                (commands/name).write_text('#!/bin/sh\n'+body+'\n')
                (commands/name).chmod(0o755)
            for mode, option in (('token', ''), ('proxy', '--proxy '), ('token', '')):
                subprocess.run(['bash', str(package/'provision.sh')], check=True, capture_output=True, timeout=30,
                               env=dict(os.environ, PATH=f'{commands}:{os.environ["PATH"]}', DEV_USER=user, GITHUB_ACCESS_MODE=mode))
                for name, action in (('subyard-github', '_github-client'), ('git-remote-subyard-github', '_github-git-remote')):
                    # The installed command names its engine absolutely.
                    installed = root/'usr/bin'/name
                    command = root/name
                    command.write_text(installed.read_text().replace('/usr/local/', f'{root}/usr/'))
                    result = subprocess.run(['sh', str(command), 'status', 'a b'], capture_output=True, text=True, check=True, timeout=10)
                    self.assertEqual(result.stdout, f'{action} {option}status a b\n')
                    self.assertEqual(installed.stat().st_mode & 0o777, 0o755)


if __name__ == '__main__':
    unittest.main()
