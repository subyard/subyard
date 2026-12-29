#!/usr/bin/env python3
"""Owning activation CAS, selection and credential-preservation regressions."""
import importlib.util
import contextlib
import ctypes
from hashlib import sha256
import io
import json
import os
import shlex
from pathlib import Path
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from unittest.mock import patch

NATIVE_RUN = subprocess.run

spec = importlib.util.spec_from_file_location('github_runtime', Path(__file__).parents[1]/'runtime.py')
runtime = importlib.util.module_from_spec(spec)
spec.loader.exec_module(runtime)
identity_spec = importlib.util.spec_from_file_location('github_identity', Path(__file__).parents[1]/'identity.py')
identity = importlib.util.module_from_spec(identity_spec)
identity_spec.loader.exec_module(identity)


class IdentityRecoveryTest(unittest.TestCase):
    def test_rename_restores_the_active_state_and_refuses_a_changed_installation(self):
        for planned, state, foreign, accepted in (
                ('active', 'failed', '', True),
                ('active', 'activating', '', True),
                ('active', 'deactivating', '', True),
                ('inactive', 'active', '', True),
                ('active', 'failed', 'unit', False),
                ('active', 'inactive', 'intent', False)):
            with self.subTest(planned=planned, state=state, foreign=foreign), tempfile.TemporaryDirectory(dir='/tmp') as temporary:
                root = Path(temporary)
                state_dir = root/'data/github-broker'; state_dir.mkdir(parents=True)
                path = state_dir/'sample.json'; engine = state_dir/'sample-engine'
                unit = root/'home/.config/systemd/user/subyard-github-sample.service'
                unit.parent.mkdir(parents=True)
                transport = dict(app_config='retained-app', key_file='retained-key', ssh_port=2222,
                                 developer='old', identity_file='retained-id', known_hosts_file='retained-hosts')
                if planned == 'active':  # a broker installed before the proxy mode has no access mode
                    transport['access_mode'] = 'proxy'
                before = json.dumps(transport).encode()
                self.assertEqual(json.loads(identity.projected(before, 'new')), dict(transport, developer='new'))
                for artifact, content, mode in ((path,before,0o600),(engine,b'owned-engine',0o700),(unit,b'owned-unit',0o644)):
                    artifact.write_bytes(content); artifact.chmod(mode)
                expected = dict(ActiveState=planned, UnitFileState='enabled', FragmentPath=str(unit))
                recipe = dict(original={'user':'old'},target={'user':'new'},broker=dict(installed=True,
                    before=identity.digest(before),after=identity.digest(identity.projected(before,'new')),
                    unit=identity.digest(unit.read_bytes()),engine=identity.digest(engine.read_bytes()),manager=expected))
                response = dict(recipe=recipe,phase='prepared')
                fields = dict(expected,ActiveState=state)
                if foreign == 'unit': unit.write_bytes(b'foreign-unit')
                if foreign == 'intent': fields['UnitFileState']='disabled'
                calls=[]
                def manager(name,*args):
                    if args[0]=='show':
                        return ''.join(key+'='+value+'\n' for key,value in fields.items() if key in args[1])
                    calls.append(args[0]); fields['ActiveState']='inactive' if args[0]=='stop' else 'active'
                    return ''
                environment=dict(SUBYARD_HOME=str(root/'data'),SUBYARD_OPERATOR_HOME=str(root/'home'),SUBYARD_YARD='sample',DEV_USER='old')
                with patch.dict(os.environ,environment), patch.object(identity,'guest',return_value=response), patch.object(identity,'manager',manager), contextlib.redirect_stdout(io.StringIO()):
                    if not accepted:
                        with self.assertRaises(ValueError): identity.run(['identity-apply','source'])
                        self.assertEqual(calls,[]);self.assertEqual(path.read_bytes(),before)
                        continue
                    identity.run(['identity-observe','new','source'])
                    self.assertEqual(calls,[])
                    identity.run(['identity-apply','source'])
                    self.assertEqual(calls,['stop'])
                    self.assertEqual(path.read_bytes(),before)
                    response['phase']='account-ready'
                    identity.run(['identity-apply','source'])
                    identity.run(['identity-apply','source'])
                    self.assertEqual(fields,expected)
                    self.assertEqual(json.loads(path.read_bytes()),dict(json.loads(before),developer='new'))
                    self.assertEqual(engine.read_bytes(),b'owned-engine')


class RuntimeTest(unittest.TestCase):
    def test_identity_observation_does_not_write_into_published_source(self):
        with tempfile.TemporaryDirectory(dir='/tmp') as temporary:
            root=Path(temporary)
            profile=root/'config/profiles/github'
            profile.mkdir(parents=True)
            for name in ('runtime.sh','runtime.py','identity.py'):
                (profile/name).write_bytes((Path(__file__).parents[1]/name).read_bytes())
            before={str(path.relative_to(root)):path.read_bytes() for path in root.rglob('*') if path.is_file()}
            # The omitted authority module stops the actual identity import path
            # before any Incus command. Source immutability still applies on failure.
            result=NATIVE_RUN(['bash',str(profile/'runtime.sh'),'identity-observe','next','a'*64],
                                  env={'PATH':os.defpath,'DEV_USER':'dev'},capture_output=True)
            self.assertEqual(result.returncode,1)
            self.assertIn(b'GitHub runtime activation failed',result.stderr)
            after={str(path.relative_to(root)):path.read_bytes() for path in root.rglob('*') if path.is_file()}
            self.assertEqual(after,before)
            self.assertFalse(list(root.rglob('__pycache__')))


    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory(dir='/tmp')
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)
        self.source = self.root/'config/profiles/github'
        (self.source/'bin').mkdir(parents=True)
        for name in ('owner.sh', 'runtime.sh', 'runtime.py', 'provision.sh', 'SKILL.md', 'skills.json', 'bin/subyard-github', 'bin/git-remote-subyard-github', 'git_wiring.py', 'bin/broker'):
            (self.source/name).write_text(name)
        (self.source/'bin/broker').chmod(0o755)
        (self.source/'profile.json').write_text('{"default_yards":["default"],"disabled_when":{"NESTED_E2E_VMS":"1"}}')
        shared = self.root/'config/skills'
        shared.mkdir()
        (shared/'deliver.py').write_text('shared skill delivery fixture')
        self.ready = False
        self.check_status = 1
        self.check_reason = ''
        self.guest = 'installed-old'
        self.loaded = {'protocol': 1, 'broker_sha256': 'a'*64, 'client_sha256': 'b'*64}
        self.manager = b'ActiveState=active\nMainPID=22\nLoadState=loaded\n'
        self.probe_code = 0
        self.linger = b'yes\n'
        self.user_manager_code = 0
        self.applies = 0
        self.commands = []
        self.remove_on_apply = False
        self.environment = {'SUBYARD_YARD': 'test', 'SUBYARD_HOME': str(self.root/'data'),
            'SUBYARD_OPERATOR_HOME': str(self.root/'home'), 'SUBYARD_CONFIG_HOME': str(self.root/'config'),
            'YARD_INSTANCE_NAME': 'yard', 'INCUS_PROJECT': 'project', 'ENVIRONMENT_PROFILES': 'github'}
        self.addCleanup(patch.stopall)
        patch.object(runtime, 'SOURCE', self.source).start()
        patch.dict(os.environ, self.environment, clear=True).start()
        patch.object(subprocess, 'run', self.fake_run).start()
        patch.object(runtime, 'apply_owner', self.fake_apply).start()

    def fake_apply(self, environment):
        self.fake_run([str(self.source/'owner.sh'), '--yes'], env=environment)

    def fake_run(self, argv, **kwargs):
        self.commands.append(argv)
        if argv[0] == str(self.source/'owner.sh'):
            if argv[1] == '--yes':
                self.applies += 1
                self.ready = True
                if self.remove_on_apply:
                    self.guest = ''
                    self.manager = b'ActiveState=inactive\nMainPID=0\nLoadState=not-found\n'
                    (self.root/'data/github-broker/test-engine').unlink()
            return subprocess.CompletedProcess(argv, 0 if self.ready or argv[1] == '--yes' else self.check_status,
                stderr=(f'subyard-profile-readiness-v1 {self.check_reason}\n'.encode() if self.check_reason else b''))
        if argv[0] == 'incus':
            if 'status' in argv:
                return subprocess.CompletedProcess(argv, 0, json.dumps(self.loaded).encode())
            return subprocess.CompletedProcess(argv, self.probe_code, self.guest.encode())
        if argv[0] == 'loginctl':
            if isinstance(self.linger, BaseException):
                raise self.linger
            return subprocess.CompletedProcess(argv, 0, self.linger)
        if argv[-1] == 'show-environment':
            return subprocess.CompletedProcess(argv, self.user_manager_code, b'')
        return subprocess.CompletedProcess(argv, 0, self.manager)

    def test_stale_owner_names_the_host_command_apply_runs_with_root(self):
        operator = runtime.pwd.getpwuid(os.getuid()).pw_name
        with patch.object(runtime.os, 'geteuid', return_value=1000):
            self.assertNotIn('root_command', runtime.observe()[0])
            self.user_manager_code = 1
            self.assertEqual(runtime.observe()[0]['root_command'], f'systemctl start user@{os.getuid()}.service')
            # Lingering comes first: enabling it also starts the user manager.
            self.linger = b'no\n'
            observed, _ = runtime.observe()
            self.assertEqual(observed['state'], 'stale')
            self.assertEqual(observed['root_command'], f'loginctl enable-linger {operator}')
            self.assertIn(['loginctl', 'show-user', operator, '-p', 'Linger', '--value'], self.commands)
            # Probe output never changes the assessment the plan binds.
            self.linger = b'yes\n'
            self.user_manager_code = 0
            self.assertEqual(runtime.observe()[0]['actual'], observed['actual'])
            # A ready owner applies nothing, and an unsafe operator name is never echoed.
            self.linger = b'no\n'
            self.ready = True
            self.assertNotIn('root_command', runtime.observe()[0])
            self.ready = False
            with patch.dict(os.environ, {'SUBYARD_USER': 'bad name;'}):
                self.assertNotIn('root_command', runtime.observe()[0])
        with patch.object(runtime.os, 'geteuid', return_value=0):
            self.assertNotIn('root_command', runtime.observe()[0])
        # A missing or slow probe names no root step and never fails observation.
        with patch.object(runtime.os, 'geteuid', return_value=1000):
            for failure in (FileNotFoundError('loginctl'), subprocess.TimeoutExpired('loginctl', 3)):
                self.linger = failure
                observed, _ = runtime.observe()
                self.assertEqual(observed['state'], 'stale')
                self.assertNotIn('root_command', observed)

    def test_selected_ready_uses_only_the_complete_owner_check(self):
        self.ready = True
        observed, _ = runtime.observe()
        self.assertEqual(observed, {'state': 'current', 'actual': observed['desired'],
                                    'desired': observed['desired']})
        self.assertEqual(self.commands, [[str(self.source/'owner.sh'), '--check']])
        # A later observation must still run the authoritative live check.
        self.ready = False
        self.check_reason = 'transport-unavailable'
        self.assertEqual(runtime.observe()[0]['state'], 'stale')
        self.assertEqual(sum(command[0] == str(self.source/'owner.sh') for command in self.commands), 2)

    def test_stopped_selected_owner_does_not_bypass_guest_transport_check(self):
        self.ready = True
        os.environ['SUBYARD_PROFILE_STOPPED'] = '1'
        self.probe_code = 1
        observed, _ = runtime.observe()
        self.assertEqual(observed['state'], 'stale')
        self.assertTrue(any(command[0] == 'incus' for command in self.commands))

    def test_failed_or_malformed_native_diagnostics_cannot_make_stale_owner_ready(self):
        for status, output in ((1, b''), (0, b'{broken'), (0, b'[]'),
                               (0, b'{"protocol":1,"broker_sha256":"wrong"}')):
            with self.subTest(status=status, output=output):
                def native(argv, **kwargs):
                    if argv[0] == 'incus' and 'status' in argv:
                        return subprocess.CompletedProcess(argv, status, output)
                    return self.fake_run(argv, **kwargs)
                with patch.object(subprocess, 'run', native):
                    self.assertEqual(runtime.observe()[0]['state'], 'stale')

    def test_slow_probes_are_unavailable_rather_than_an_observation_failure(self):
        # A ready owner shows what each timeout decides: only the guest probe gates readiness.
        self.ready = True
        self.guest = ''
        os.environ['SUBYARD_PROFILE_STOPPED'] = '1'
        for selected in ('github', ''):
            for slow, match, state in (('guest', lambda argv: argv[0] == 'incus' and 'sh' in argv, 'stale'),
                                       ('manager', lambda argv: argv[0] == 'systemctl', 'current'),
                                       ('loaded', lambda argv: argv[0] == 'incus' and 'status' in argv, 'current')):
                with self.subTest(selected=selected, slow=slow):
                    def native(argv, **kwargs):
                        if match(argv):
                            raise subprocess.TimeoutExpired(argv, kwargs['timeout'])
                        return self.fake_run(argv, **kwargs)
                    os.environ['ENVIRONMENT_PROFILES'] = selected
                    with patch.object(subprocess, 'run', native):
                        observed, _ = runtime.observe()
                    self.assertEqual(observed['state'], state)
                    if slow != 'loaded':
                        self.assertFalse(observed.get('ownership_absent', False))

    def test_unselected_absence_requires_all_guest_and_loaded_owner_artifacts_absent(self):
        os.environ['ENVIRONMENT_PROFILES'] = ''
        self.ready = True  # ordinary removal check: no owned skills/links/socket
        self.guest = ''
        self.manager = b'ActiveState=inactive\nMainPID=0\nLoadState=not-found\n'
        absent, _ = runtime.observe()
        self.assertEqual(absent['state'], 'current')
        self.assertEqual(absent['actual'], absent['desired'])
        self.assertTrue(absent['ownership_absent'])
        self.assertEqual(len(self.commands), 3)
        self.assertFalse(any('status' in command for command in self.commands))
        self.guest = 'remaining-copied-guest-engine'
        self.assertFalse(runtime.observe()[0].get('ownership_absent', False))
        self.guest = ''
        self.probe_code = 1
        self.assertEqual(runtime.observe()[0]['state'], 'stale')
        self.probe_code = 0
        self.manager = b'ActiveState=active\nMainPID=44\nLoadState=loaded\n'
        self.assertFalse(runtime.observe()[0].get('ownership_absent', False))
        self.manager = b'ActiveState=inactive\nMainPID=0\nLoadState=not-found\n'
        self.ready = False  # an owned skill/link/socket remains
        self.assertFalse(runtime.observe()[0].get('ownership_absent', False))
        self.ready = True
        state = self.root/'data/github-broker'
        state.mkdir(parents=True)
        (state/'test-engine').write_text('remaining owner executable')
        self.assertFalse(runtime.observe()[0].get('ownership_absent', False))
        (state/'test-engine').unlink()
        os.environ['ENVIRONMENT_PROFILES'] = 'github'
        self.assertFalse(runtime.observe()[0].get('ownership_absent', False))

    def test_deselected_cleanup_apply_retains_target_digest_and_proves_absence(self):
        os.environ['ENVIRONMENT_PROFILES'] = ''
        self.remove_on_apply = True
        state = self.root/'data/github-broker'
        state.mkdir(parents=True)
        (state/'test-engine').write_text('owned predecessor executable')
        before, _ = runtime.observe()
        self.assertEqual(before['state'], 'stale')
        arguments = ['runtime.py', 'apply', 'cleanup', before['actual'], before['desired']]
        with patch.object(sys, 'argv', arguments), contextlib.redirect_stdout(io.StringIO()) as output:
            runtime.main()
        after = json.loads(output.getvalue())
        self.assertEqual(after, {'state': 'current', 'actual': before['desired'],
                                 'desired': before['desired'], 'ownership_absent': True})
        with patch.object(sys, 'argv', arguments), contextlib.redirect_stdout(io.StringIO()):
            runtime.main()
        self.assertEqual(self.applies, 1)

    def test_approved_repair_survives_broker_retry_and_unrelated_git_config_edit(self):
        for activity in ('pid', 'active state', 'git config'):
            with self.subTest(activity=activity):
                self.manager = b'ActiveState=activating\nMainPID=22\nLoadState=loaded\n'
                self.loaded = {}
                config = self.root/'git-config'
                config.write_text('[user]\n    name = Before\n')
                approved_stat = config.stat().st_mtime_ns

                with patch.object(subprocess, 'run', self.git_probe(config)):
                    self.ready, self.applies = False, 0
                    before, _ = runtime.observe()
                    self.assertEqual(before['state'], 'stale')
                    if activity == 'pid':
                        self.manager = self.manager.replace(b'22', b'23')
                    elif activity == 'active state':
                        self.manager = self.manager.replace(b'activating', b'failed')
                    else:
                        config.write_text('[user]\n    name = Edited\n')
                        os.utime(config, ns=(approved_stat, approved_stat + 2_000_000_000))
                    args = ['runtime.py', 'apply', 'repair', before['actual'], before['desired']]
                    with patch.object(sys, 'argv', args), contextlib.redirect_stdout(io.StringIO()):
                        runtime.main()
                    self.assertEqual(self.applies, 1)

    def git_probe(self, config, payload=None):
        wiring = Path(__file__).parents[1]/'git_wiring.py'
        (self.source/'git_wiring.py').write_bytes(wiring.read_bytes())
        home = self.root/'developer'
        owned = home/'.config/subyard/github-git.conf'
        checkout_config = home/'.config/git/config'
        for path in (owned, checkout_config):
            path.parent.mkdir(parents=True, exist_ok=True)
        owned.write_text('# subyard-managed-github-git-v1\n')
        os.environ['GITHUB_GIT_MODE'] = 'broker-first'

        def native(argv, **kwargs):
            if argv[0] == 'incus' and 'sh' in argv:
                checkout_config.write_bytes(config.read_bytes())
                shell = argv[argv.index('-c') + 1]
                client = '/usr/local/libexec/subyard/github-client'
                guest_paths = {client: payload or self.root/'missing-client',
                               '/usr/local/bin/subyard-github': self.root/'missing-wrapper',
                               '/usr/local/bin/git-remote-subyard-github': self.root/'missing-remote'}
                for guest_path, local_path in guest_paths.items():
                    shell = shell.replace(guest_path, shlex.quote(str(local_path)))
                shim = '''
getent() { printf 'dev:x:1000:1000::%s:/bin/sh\n' "$PROBE_HOME"; }
runuser() { shift 3; "$@"; }
'''
                result = NATIVE_RUN(['sh', '-c', shim + shell, 'subyard', *argv[-2:]],
                                    env=dict(os.environ, PROBE_HOME=str(home)), input=kwargs['input'],
                                    capture_output=True, check=True)
                if payload is not None:
                    result.stdout = result.stdout.replace(os.fsencode(payload), client.encode())
                return result
            return self.fake_run(argv, **kwargs)

        return native

    def test_managed_git_wiring_drift_invalidates_approved_repair(self):
        config = self.root/'git-config'
        config.write_text('[user]\n    name = Before\n')
        with patch.object(subprocess, 'run', self.git_probe(config)):
            before, _ = runtime.observe()
            for edit in ('[include]\n    path = '+str(self.root/'developer/.config/subyard/github-git.conf')+'\n',
                         '[url "https://mirror.invalid/"]\n    insteadOf = https://github.com/\n'):
                with self.subTest(edit=edit):
                    config.write_text(edit)
                    args = ['runtime.py', 'apply', 'repair', before['actual'], before['desired']]
                    with patch.object(sys, 'argv', args), self.assertRaisesRegex(ValueError, 'assessment changed'):
                        runtime.main()
            config.write_text('[user]\n    name = Before\n')
            (self.root/'developer/.config/subyard/github-git.conf').write_text('# subyard-managed-github-git-v1\n# changed\n')
            with patch.object(sys, 'argv', args), self.assertRaisesRegex(ValueError, 'assessment changed'):
                runtime.main()
        self.assertEqual(self.applies, 0)

    def test_matching_handshake_does_not_change_approved_repair(self):
        state = self.root/'data/github-broker'
        state.mkdir(parents=True)
        engine = state/'test-engine'
        engine.write_bytes(b'installed broker')
        broker = sha256(engine.read_bytes()).hexdigest()
        client = 'c'*64
        self.guest = f'{client}  /usr/local/libexec/subyard/github-client\n'
        self.loaded = {}
        self.check_reason = 'unit-inactive'
        approved, _ = runtime.observe()
        self.check_reason = 'transport-unavailable'
        self.loaded = {'protocol': 1, 'broker_sha256': broker, 'client_sha256': client}
        self.assertEqual(runtime.observe()[0], approved)
        self.check_reason = 'loaded-configuration-mismatch'
        self.assertEqual(runtime.observe()[0], approved)

    def test_unreadable_wiring_keeps_payload_bound_across_broker_retry(self):
        config = self.root/'git-config'
        config.write_text('[broken\n')
        guest_client = self.root/'installed-client'
        guest_client.write_bytes(b'installed client')
        state = self.root/'data/github-broker'
        state.mkdir(parents=True)
        host_engine = state/'test-engine'
        host_engine.write_bytes(b'installed broker')
        self.loaded = {}
        self.check_reason = 'unit-inactive'
        with patch.object(subprocess, 'run', self.git_probe(config, guest_client)):
            approved, _ = runtime.observe()
            self.assertEqual(approved['state'], 'stale')
            self.check_reason = 'transport-unavailable'
            self.loaded = {'protocol': 1, 'broker_sha256': sha256(host_engine.read_bytes()).hexdigest(),
                           'client_sha256': sha256(guest_client.read_bytes()).hexdigest()}
            self.assertEqual(runtime.observe()[0], approved)
            args = ['runtime.py', 'apply', 'repair', approved['actual'], approved['desired']]
            with patch.object(sys, 'argv', args):
                with contextlib.redirect_stdout(io.StringIO()):
                    runtime.main()
                self.assertEqual(self.applies, 1)
                self.ready = False
                self.loaded = {}
                guest_client.write_bytes(b'replacement client')
                with self.assertRaisesRegex(ValueError, 'assessment changed'):
                    runtime.main()
            self.assertEqual(self.applies, 1)

    def test_unreadable_installed_broker_yields_stale_observation(self):
        state = self.root/'data/github-broker'
        state.mkdir(parents=True)
        engine = state/'test-engine'
        engine.write_bytes(b'installed broker')
        self.ready = True
        os.environ['SUBYARD_PROFILE_STOPPED'] = '1'
        read_bytes = Path.read_bytes

        def read(path):
            if path == engine:
                raise PermissionError('synthetic broker read refusal')
            return read_bytes(path)

        with patch.object(Path, 'read_bytes', read):
            observed, _ = runtime.observe()
        self.assertEqual(observed['state'], 'stale')

    def test_delivery_change_invalidates_stale_assessment_before_apply(self):
        old, _ = runtime.observe()
        self.guest = 'delivered-new-but-not-restarted'
        changed, _ = runtime.observe()
        self.assertNotEqual(old['actual'], changed['actual'])
        with patch.object(sys, 'argv', ['runtime.py', 'apply', 'op', old['actual'], old['desired']]):
            with self.assertRaises(ValueError):
                runtime.main()
        self.assertEqual(self.applies, 0)

    def test_loaded_process_change_binds_assessment_with_same_installed_files(self):
        old, _ = runtime.observe()
        self.loaded['broker_sha256'] = 'c'*64
        changed, _ = runtime.observe()
        self.assertNotEqual(old['actual'], changed['actual'])
        with patch.object(sys, 'argv', ['runtime.py', 'apply', 'op', old['actual'], old['desired']]):
            with self.assertRaises(ValueError):
                runtime.main()
        self.assertEqual(self.applies, 0)

    def test_boot_registration_reason_binds_assessment_without_extending_wire(self):
        self.check_reason = 'boot-link-missing'
        old, _ = runtime.observe()
        self.check_reason = 'boot-dependency-unloaded'
        changed, _ = runtime.observe()
        self.assertNotEqual(old['actual'], changed['actual'])
        self.assertEqual(set(changed), {'state', 'actual', 'desired'})
        with patch.object(sys, 'argv', ['runtime.py', 'apply', 'op', old['actual'], old['desired']]):
            with self.assertRaises(ValueError):
                runtime.main()
        self.assertEqual(self.applies, 0)

    def test_opt_in_runtime_diagnostics_use_closed_reason(self):
        self.check_reason = 'boot-link-missing'
        with patch.dict(os.environ, {'SUBYARD_PROFILE_DIAGNOSTICS': '0'}):
            default, _ = runtime.observe()
        self.assertNotIn('diagnostics', default)
        with patch.dict(os.environ, {'SUBYARD_PROFILE_DIAGNOSTICS': '1'}):
            result, _ = runtime.observe()
        self.assertIn({'parameter': 'github.boot-link-missing', 'installed': 'not-ready', 'desired': 'ready'}, result['diagnostics'])
        self.assertEqual({key: value for key, value in result.items() if key != 'diagnostics'}, default)
        self.check_reason = 'private-sentinel-do-not-copy'
        with patch.dict(os.environ, {'SUBYARD_PROFILE_DIAGNOSTICS': '1'}):
            result, _ = runtime.observe()
        self.assertNotIn('private-sentinel-do-not-copy', str(result))
        self.assertEqual(result['diagnostics'][0]['installed'], 'unknown')

    def test_unknown_check_diagnostics_do_not_enter_runtime_facts(self):
        old, _ = runtime.observe()
        self.check_reason = 'private-sentinel-do-not-copy'
        changed, _ = runtime.observe()
        self.assertEqual(old, changed)

    def test_retry_then_noop_preserves_credentials(self):
        protected = self.root/'private-connection'
        protected.write_text('private-fixture-data')
        old, _ = runtime.observe()
        with patch.object(sys, 'argv', ['runtime.py', 'apply', 'op', old['actual'], old['desired']]):
            runtime.main()
            runtime.main()
        self.assertEqual(self.applies, 1)
        self.assertEqual(protected.read_text(), 'private-fixture-data')

    def test_shared_skill_helper_is_a_desired_runtime_input(self):
        before, _ = runtime.observe()
        (self.source.parents[1]/'skills/deliver.py').write_text('updated delivery implementation')
        after, _ = runtime.observe()
        self.assertNotEqual(before['desired'],after['desired'])

    def test_selection_and_native_recipe_are_desired_inputs(self):
        old, _ = runtime.observe()
        os.environ['ENVIRONMENT_PROFILES'] = ''
        disabled, _ = runtime.observe()
        self.assertNotEqual(old['desired'], disabled['desired'])
        os.environ['ENVIRONMENT_PROFILES'] = 'github'
        (self.source/'bin/broker').write_text('new-native-runtime')
        changed, _ = runtime.observe()
        self.assertNotEqual(old['desired'], changed['desired'])

    def test_unselected_source_run_needs_no_native_engine(self):
        # A run from plain source builds no profile natives; nothing selects the broker.
        os.environ['ENVIRONMENT_PROFILES'] = ''
        self.ready = True
        self.guest = ''
        self.manager = b'ActiveState=inactive\nMainPID=0\nLoadState=not-found\n'
        packaged, _ = runtime.observe()
        (self.source/'bin/broker').unlink()
        source, environment = runtime.observe()
        self.assertEqual(source, packaged)
        self.assertTrue(source['ownership_absent'])
        self.assertEqual(environment['SUBYARD_PROFILE_SELECTED'], '0')
        with patch.object(sys, 'argv', ['runtime.py', 'observe']), \
                contextlib.redirect_stdout(io.StringIO()) as output:
            runtime.main()
        self.assertEqual(json.loads(output.getvalue()), packaged)

    def test_selected_profile_refuses_a_missing_or_unsafe_engine(self):
        built = self.root/'.build/profiles/github/bin/broker'
        packaged = self.source/'bin/broker'
        packaged.unlink()
        cases = (('missing', lambda: None, 'native GitHub broker engine is missing', ('github',)),
                 ('not executable', lambda: (packaged.write_text('broker'), packaged.chmod(0o644)),
                  'native GitHub broker engine is missing', ('github',)),
                 ('symlinked packaged', lambda: packaged.symlink_to(self.root/'elsewhere'),
                  'symlinked broker '+str(packaged), ('github', '')),
                 ('symlinked built', lambda: (built.parent.mkdir(parents=True, exist_ok=True),
                                              built.symlink_to(self.root/'elsewhere')),
                  'symlinked broker '+str(built), ('github', '')),
                 ('both symlinked', lambda: (packaged.symlink_to(self.root/'elsewhere'),
                                             built.symlink_to(self.root/'elsewhere')),
                  'symlinked broker '+str(packaged)+', '+str(built), ('github', '')))
        for name, arrange, message, selections in cases:
            for selected in selections:
                with self.subTest(case=name, selected=selected):
                    for path in (packaged, built):
                        if path.is_symlink() or path.exists():
                            path.unlink()
                    arrange()
                    os.environ['ENVIRONMENT_PROFILES'] = selected
                    self.commands.clear()
                    with self.assertRaisesRegex(runtime.Refusal, message):
                        runtime.observe()
                    self.assertEqual(self.commands, [])

    def test_refusal_diagnostic_reaches_the_command_entry_point(self):
        (self.source/'runtime.py').write_bytes((Path(__file__).parents[1]/'runtime.py').read_bytes())
        (self.source/'bin/broker').unlink()
        result = NATIVE_RUN([sys.executable, '-B', str(self.source/'runtime.py'), 'observe'],
                            env=dict(self.environment, PATH=os.defpath), capture_output=True, text=True, timeout=30)
        self.assertEqual(result.returncode, 1)
        self.assertEqual(result.stdout, '')
        self.assertIn('GitHub runtime refused: native GitHub broker engine is missing: selected profile github needs '
                      f'{self.source/"bin/broker"} or {self.root/".build/profiles/github/bin/broker"}; build it with make build',
                      result.stderr)
        self.assertIn('GitHub runtime activation failed', result.stderr)

    def test_selected_source_run_uses_the_built_engine(self):
        (self.source/'bin/broker').unlink()
        built = self.root/'.build/profiles/github/bin/broker'
        built.parent.mkdir(parents=True)
        built.write_text('built-native-runtime')
        built.chmod(0o755)
        first, _ = runtime.observe()
        built.write_text('rebuilt-native-runtime')
        self.assertNotEqual(runtime.observe()[0]['desired'], first['desired'])

    def test_git_mode_binds_runtime_assessment(self):
        old, _ = runtime.observe()
        for name, mode in (('GITHUB_GIT_MODE', 'broker-first'), ('GITHUB_GIT_MODE', 'broker-last'), ('GITHUB_GIT_MODE', 'off'),
                           ('GITHUB_ACCESS_MODE', 'proxy'), ('GITHUB_ACCESS_MODE', 'token')):
            os.environ[name] = mode
            changed, _ = runtime.observe()
            self.assertNotEqual(old['desired'], changed['desired'])
            old = changed

    def test_implicit_default_and_disabled_nested_selection_match_descriptor(self):
        os.environ['SUBYARD_YARD'] = 'default'
        os.environ.pop('ENVIRONMENT_PROFILES')
        implicit, environment = runtime.observe()
        self.assertEqual(environment['SUBYARD_PROFILE_SELECTED'], '1')
        os.environ['ENVIRONMENT_PROFILES'] = ''
        empty, environment = runtime.observe()
        self.assertEqual(environment['SUBYARD_PROFILE_SELECTED'], '0')
        self.assertNotEqual(implicit['desired'], empty['desired'])
        os.environ['ENVIRONMENT_PROFILES'] = 'github'
        os.environ['NESTED_E2E_VMS'] = '1'
        _, environment = runtime.observe()
        self.assertEqual(environment['SUBYARD_PROFILE_SELECTED'], '0')

    def test_default_yard_contexts_observe_apply_and_retry(self):
        os.environ.pop('ENVIRONMENT_PROFILES')
        for value in (None, '', 'default'):
            with self.subTest(yard=value):
                if value is None:
                    os.environ.pop('SUBYARD_YARD', None)
                else:
                    os.environ['SUBYARD_YARD'] = value
                self.ready = False
                before, environment = runtime.observe()
                self.assertEqual(before['state'], 'stale')
                self.assertEqual(environment['SUBYARD_PROFILE_SELECTED'], '1')
                applies = self.applies
                arguments = ['runtime.py', 'apply', 'default-yard', before['actual'], before['desired']]
                with patch.object(sys, 'argv', arguments), contextlib.redirect_stdout(io.StringIO()) as output:
                    runtime.main()
                after = json.loads(output.getvalue())
                self.assertEqual(after, {'state': 'current', 'actual': before['desired'],
                                         'desired': before['desired']})
                with patch.object(sys, 'argv', arguments), contextlib.redirect_stdout(io.StringIO()):
                    runtime.main()
                self.assertEqual(self.applies, applies + 1)

    def test_invalid_yard_context_is_rejected(self):
        for value in ('../default', 'yard/name', 'bad yard'):
            with self.subTest(yard=value):
                os.environ['SUBYARD_YARD'] = value
                with self.assertRaisesRegex(ValueError, 'invalid GitHub runtime yard'):
                    runtime.observe()
        self.assertEqual(self.applies, 0)


class OwnerProcessTest(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory(prefix='subyard-github-owner-', dir='/tmp')
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)
        self.pids = self.root/'children'
        self.published = self.root/'published'
        self.owner = self.root/'owner.sh'
        self.owner.write_text('#!/bin/bash\nset -euo pipefail\n'
                              'python3 -c '+shlex.quote('import os,signal,time; signal.signal(signal.SIGTERM, signal.SIG_IGN); '
                              'open('+repr(str(self.pids))+', "w").write(str(os.getpid())); time.sleep(30)')+' &\n'
                              'wait\ntouch '+str(self.published)+'\n')
        self.owner_script = self.owner.read_text()
        self.owner.chmod(0o700)
        self.libc = ctypes.CDLL(None, use_errno=True)
        self.previous = ctypes.c_int()
        self.assertEqual(self.libc.prctl(37, ctypes.byref(self.previous), 0, 0, 0), 0)
        self.assertEqual(self.libc.prctl(36, 1, 0, 0, 0), 0)
        self.addCleanup(lambda: self.libc.prctl(36, self.previous.value, 0, 0, 0))
        self.addCleanup(self.reap_child)
        for patcher in (patch.object(runtime, 'SOURCE', self.root),
                        patch.object(runtime, 'OWNER_TIMEOUT', 30),
                        patch.object(runtime, 'OWNER_CANCEL_SECONDS', 0.1)):
            patcher.start()
            self.addCleanup(patcher.stop)

    def apply_owner_past_its_limit(self, environment):
        original = subprocess.Popen
        def running(*args, **options):
            # The limit starts only once the owner's child exists.
            process = original(*args, **options)
            end = time.monotonic()+30
            while not self.child_started() and time.monotonic() < end:
                time.sleep(0.01)
            return process
        with patch.object(runtime, 'OWNER_TIMEOUT', 0.1), patch.object(runtime.subprocess, 'Popen', side_effect=running), \
                self.assertRaises(subprocess.TimeoutExpired):
            runtime.apply_owner(environment)

    def child_started(self):
        return self.pids.exists() and self.pids.stat().st_size > 0

    def reap_child(self):
        if not self.pids.exists():
            return
        pid = int(self.pids.read_text())
        end = time.monotonic()+10
        while time.monotonic() < end:
            try:
                if os.waitpid(pid, os.WNOHANG)[0]:
                    return
            except ChildProcessError:
                return
            time.sleep(0.01)
        os.kill(pid, 9)
        os.waitpid(pid, 0)
        self.fail('GitHub owner cancellation left a live foreground child')

    def test_timeout_drains_owner_children_before_return(self):
        self.apply_owner_past_its_limit(os.environ.copy())
        self.assertTrue(self.pids.exists())
        self.assertFalse(self.published.exists())
        self.reap_child()

    def test_owner_keeps_the_session_its_sudo_authorization_needs(self):
        ids = self.root/'ids'
        self.owner.write_text('#!/bin/bash\npython3 -c "import os; print(os.getsid(0), os.getpgid(0), os.getpid())" > '
                              + shlex.quote(str(ids))+'\n')
        for preauthorized in '1', '0':
            with self.subTest(preauthorized=preauthorized):
                runtime.apply_owner(dict(os.environ, SUBYARD_SUDO_PREAUTHORIZED=preauthorized))
                sid, pgid, pid = map(int, ids.read_text().split())
                self.assertEqual(sid, os.getsid(0))
                # Either way the owner leads its own group, which cancellation drains.
                self.assertNotEqual(pgid, os.getpgid(0))
        # A preauthorized owner is still drained on timeout.
        self.owner.write_text(self.owner_script)
        self.apply_owner_past_its_limit(dict(os.environ, SUBYARD_SUDO_PREAUTHORIZED='1'))
        self.assertTrue(self.pids.exists())
        self.reap_child()

    def test_exited_owner_cannot_hide_a_surviving_child(self):
        self.owner.write_text(self.owner.read_text().replace('wait\ntouch',
            'for attempt in {1..2000}; do [ ! -s '+str(self.pids)+' ] || break; sleep 0.005; done\nexit 0\ntouch'))
        runtime.apply_owner(os.environ.copy())
        self.assertTrue(self.pids.exists())
        self.reap_child()

    def test_signal_cancellation_drains_owner_children(self):
        done = threading.Event()
        def cancel():
            end = time.monotonic()+10
            while not done.wait(0.005) and time.monotonic() < end:
                if self.child_started():
                    os.kill(os.getpid(), 15)
                    return
        thread = threading.Thread(target=cancel)
        thread.start()
        try:
            with self.assertRaises(SystemExit) as caught:
                runtime.apply_owner(os.environ.copy())
            self.assertEqual(caught.exception.code, 143)
        finally:
            done.set()
            thread.join(timeout=10)
        self.assertFalse(self.published.exists())
        self.reap_child()


if __name__ == '__main__':
    unittest.main()
