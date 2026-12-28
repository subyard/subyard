#!/usr/bin/env python3
"""Exact generic release observations use the declared owning transport."""
import errno
import json
import io
import os
import shutil
from contextlib import redirect_stderr, redirect_stdout
from pathlib import Path
import runpy
import subprocess
import sys
import tempfile
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))


def copy_shared_assets(repository, profile):
    shutil.copytree(repository/'config/profiles/telemetry/skills', profile/'skills')
    helper = profile.parents[1]/'skills/deliver.py'
    helper.parent.mkdir(parents=True)
    shutil.copyfile(repository/'config/skills/deliver.py', helper)
    helper = profile.parents[2]/'internal/safefs/safefs.py'
    helper.parent.mkdir(parents=True)
    shutil.copyfile(repository/'internal/safefs/safefs.py', helper)


class OwnerTest(unittest.TestCase):
    def test_exact_owner_check_distinguishes_fresh_drift_from_failure_and_applies(self):
        source = Path(__file__).resolve().parents[1]
        repository = source.parents[2]
        with tempfile.TemporaryDirectory(prefix='telemetry-owner-contract-',dir='/tmp') as name:
            root = Path(name)
            profile = root/'config/profiles/telemetry'
            profile.mkdir(parents=True)
            for path in source.glob('*.py'):
                shutil.copyfile(path,profile/path.name)
            shutil.copyfile(source/'profile.sh',profile/'profile.sh')
            copy_shared_assets(repository, profile)
            (root/'scripts/lib').mkdir(parents=True)
            shutil.copyfile(repository/'scripts/lib/engine-context.sh',root/'scripts/lib/engine-context.sh')
            (root/'internal/adapters/configmaterial').mkdir(parents=True)
            shutil.copyfile(repository/'internal/adapters/configmaterial/tomli_w.py',root/'internal/adapters/configmaterial/tomli_w.py')
            (profile/'bin').mkdir()
            (profile/'bin/subyard-telemetry').write_bytes(b'synthetic native asset')
            (profile/'bin/subyard-telemetry').chmod(0o755)
            binary = root/'bin'
            binary.mkdir()
            incus = binary/'incus'
            incus.write_text('''#!/usr/bin/env python3
import json,os,pathlib,sys,tarfile,tempfile
args=sys.argv[1:]
if os.environ.get('TELEMETRY_FIXTURE_TRANSPORT_FAIL')=='1': sys.exit(1)
if args[0]=='list': assert args[-2:]==['-c','ns']; print(args[1]+'-neighbour,STOPPED'); print(args[1]+',RUNNING'); sys.exit()
assert args[0]=='exec'
arguments=args[args.index('subyard')+1:]
with tempfile.TemporaryDirectory(dir='/tmp',prefix='telemetry-guest-contract-') as temporary:
    stage=pathlib.Path(temporary)
    with tarfile.open(fileobj=sys.stdin.buffer,mode='r|') as archive:
        for member in archive:
            skill = 'skills/subyard-telemetry/SKILL.md'
            assert member.isfile() and (pathlib.Path(member.name).name==member.name or member.name==skill)
            destination = stage/member.name
            destination.parent.mkdir(parents=True, exist_ok=True)
            destination.write_bytes(archive.extractfile(member).read())
    assert (stage/'agent-skills.py').is_file() and (stage/skill).is_file() and (stage/'safefs.py').is_file()
    if os.environ.get('TELEMETRY_DISK_BUDGET')=='2GiB':
        assert args[args.index('SUBYARD_TELEMETRY_DISK_BYTES=2147483648')-1]=='--env'
    if arguments[0]=='startup':
        assert not (stage/'subyard-telemetry').exists()
        assert '--env' in args and 'SUBYARD_STARTUP_REMAINING_MS=1234' in args
    sys.path.insert(0,str(stage))
    import guest
    if os.environ.get('TELEMETRY_FIXTURE_BAD_OUTPUT')=='1': print('unexpected-check-output')
    marker=pathlib.Path(os.environ['TELEMETRY_FIXTURE_MARKER'])
    class Runtime:
        def __init__(self,source,user,selected,agents):
            self.selected=selected
            if os.environ.get('TELEMETRY_FIXTURE_TEMPLATE')=='1':
                assert (source/'claude.template').read_bytes()==b'{}'
                assert not (source/'codex.template').exists()
        def observe(self):
            if os.environ.get('TELEMETRY_FIXTURE_STATE')=='unsafe': raise ValueError('foreign control state')
            observation=dict(state='current' if marker.exists() else ('stale' if self.selected else 'absent'),actual='',desired='')
            if os.environ.get('TELEMETRY_FIXTURE_DIAGNOSTICS')=='1':
                observation['diagnostics']=[dict(parameter='telemetry.asset.collector.py',installed='changed',desired='current')]
            return observation
        def startup(self): return {'state':'ready' if marker.exists() else 'drift'}
        def raw_refused(self): return os.environ.get('TELEMETRY_FIXTURE_ADVISORY')=='1'
        def over_budget(self): return os.environ.get('TELEMETRY_FIXTURE_ADVISORY')=='2'
        def apply(self): marker.write_text(str(int(self.selected)))
    guest.Runtime=Runtime
    guest.os.getuid=lambda:0
    guest.sys.argv=['guest.py',*arguments]
    try: guest.main()
    except (OSError,ValueError,KeyError,guest.subprocess.SubprocessError) as error:
        print(guest.failure_diagnostic(error),file=sys.stderr);sys.exit(2)
''')
            incus.chmod(0o755)
            environment = dict(os.environ,PATH=str(binary)+os.pathsep+os.environ['PATH'],
                               SUBYARD_ENGINE_CONTEXT='1',SUBYARD_ENGINE_CONTEXT_SCHEMA='1',
                               SUBYARD_PROFILE_SELECTED='1',CODING_TOOL_INTEGRATIONS='',TELEMETRY_FIXTURE_MARKER=str(root/'applied'))
            for key in ('SUBYARD_OPERATOR_HOME','SUBYARD_CONFIG_DIR','SUBYARD_CONFIG_HOME','SUBYARD_HOME',
                        'STORAGE_PATH','HOST_BASE','RESTRICTED_DISK_PATHS','ACCESS_KIND','YARD_KIND','YARD_INSTANCE_NAME',
                        'INCUS_PROJECT','INCUS_BRIDGE','SSH_HOST','DEV_USER','DEV_UID','DEV_SUDO','FORWARD_SSH_AGENT','NESTED_E2E_VMS'):
                environment[key] = 'dev' if key=='DEV_USER' else 'fixture'
            def invoke(action, *arguments, **overrides):
                return subprocess.run(['bash',str(profile/'profile.sh'),action,*arguments],env=dict(environment,**overrides),
                                      capture_output=True,timeout=5)
            startup = invoke('--startup-check', SUBYARD_STARTUP_REMAINING_MS='1234')
            self.assertEqual(startup.returncode, 0, startup.stderr)
            self.assertEqual(json.loads(startup.stdout), {'state':'drift'})
            self.assertEqual(invoke('--check').returncode,1,'fresh selected profile must be measured drift, not an unavailable adapter')
            self.assertEqual(invoke('--check',SUBYARD_PROFILE_SELECTED='0').returncode,0)
            self.assertEqual(invoke('--check',SUBYARD_PROFILE_SELECTED='0',TELEMETRY_DISK_BUDGET='2GiB').returncode,0)
            invalid = invoke('--check',TELEMETRY_DISK_BUDGET='2GB')
            self.assertEqual(invalid.returncode,2)
            self.assertIn(b'TELEMETRY_DISK_BUDGET must be a positive MiB or GiB value',invalid.stderr)
            self.assertEqual(invoke('--check',TELEMETRY_FIXTURE_STATE='unsafe').returncode,2)
            self.assertEqual(invoke('--check',TELEMETRY_FIXTURE_BAD_OUTPUT='1').returncode,2)
            self.assertEqual(invoke('--check',TELEMETRY_FIXTURE_TRANSPORT_FAIL='1').returncode,2)
            self.assertFalse((root/'applied').exists(),'read-only checks must not apply the profile')
            observations = []
            for enabled in ('0', '1'):
                result = invoke('--runtime', 'observe', ENVIRONMENT_PROFILES='telemetry',
                                TELEMETRY_FIXTURE_DIAGNOSTICS='1', SUBYARD_PROFILE_DIAGNOSTICS=enabled)
                self.assertEqual(result.returncode, 0, result.stderr)
                observations.append(json.loads(result.stdout))
            self.assertNotIn('diagnostics', observations[0])
            self.assertEqual(observations[1].pop('diagnostics'),
                             [dict(parameter='telemetry.asset.collector.py', installed='changed', desired='current')])
            self.assertEqual(observations[0], observations[1])
            self.assertFalse((root/'applied').exists(), 'diagnostic observation applied the profile')
            self.assertEqual(invoke('--yes').returncode,0)
            self.assertEqual((root/'applied').read_text(),'1')
            self.assertEqual(invoke('--check').returncode,0)
            advisory = invoke('--check',TELEMETRY_FIXTURE_ADVISORY='1')
            self.assertEqual((advisory.returncode,advisory.stderr),(0,b'subyard-profile-advisory-v1 storage-capacity\n'))
            advisory = invoke('--check',TELEMETRY_FIXTURE_ADVISORY='2')
            self.assertEqual((advisory.returncode,advisory.stderr),(0,b'subyard-profile-advisory-v1 storage-capacity\n'))
            managed_source = root/'settings.json'
            managed_source.write_text('{}')
            result = invoke('--check', CODING_TOOL_INTEGRATIONS='claude codex',
                            AGENT_claude_CONFIG=str(managed_source), AGENT_codex_CONFIG='',
                            AGENT_claude_CONFIG_DEST='.claude/settings.json', AGENT_codex_CONFIG_DEST='.codex/config.toml',
                            TELEMETRY_FIXTURE_TEMPLATE='1')
            self.assertEqual(result.returncode, 0, result.stderr)
            missing_source = root/'missing-managed.json'
            result = invoke('--check', CODING_TOOL_INTEGRATIONS='claude', AGENT_claude_CONFIG=str(missing_source),
                            AGENT_claude_CONFIG_DEST='.claude/settings.json', YARD_NAME='secondary', SUBYARD_YARD='caller-yard')
            self.assertEqual(result.returncode, 2, result.stderr)
            self.assertIn(b'missing, unsafe or unreadable telemetry template for claude', result.stderr)
            prefix = 'subyard-profile-observation-refusal-v1 '
            refusal = next(json.loads(line[len(prefix):]) for line in result.stderr.decode().splitlines() if line.startswith(prefix))
            self.assertEqual(refusal['retry'], 'run yard -Y secondary config paths')
            self.assertEqual((root/'applied').read_text(),'1')
            # A guest that init never provisioned is not entered for removal,
            # pause or resume.
            for action in ('--remove', '--pause', '--resume'):
                self.assertEqual(invoke(action, SUBYARD_GUEST_NEVER_PROVISIONED='1').returncode,0)
                self.assertEqual((root/'applied').read_text(),'1')
            self.assertEqual(invoke('--remove').returncode,0)
            self.assertEqual((root/'applied').read_text(),'0')

    def runtime_fixture(self, root):
        """A copied profile whose fake Incus records each guest archive's members."""
        source = Path(__file__).resolve().parents[1]
        repository = source.parents[2]
        profile = root/'config/profiles/telemetry'
        profile.mkdir(parents=True)
        for path in source.glob('*.py'):
            shutil.copyfile(path, profile/path.name)
        copy_shared_assets(repository, profile)
        for name in ('profile.sh', 'runtime.sh'):
            shutil.copyfile(source/name, profile/name)
            (profile/name).chmod(0o755)
        (root/'scripts/lib').mkdir(parents=True)
        shutil.copyfile(repository/'scripts/lib/engine-context.sh', root/'scripts/lib/engine-context.sh')
        (root/'internal/adapters/configmaterial').mkdir(parents=True)
        shutil.copyfile(repository/'internal/adapters/configmaterial/tomli_w.py', root/'internal/adapters/configmaterial/tomli_w.py')
        commands = root/'commands'
        commands.mkdir()
        (commands/'incus').write_text("""#!/usr/bin/env python3
import json,os,sys,tarfile
args=sys.argv[1:]
if args[0]=='list': assert args[-2:]==['-c','ns']; print(args[1]+'-neighbour,STOPPED'); print(args[1]+',RUNNING'); sys.exit()
with tarfile.open(fileobj=sys.stdin.buffer,mode='r|') as archive:
    members=sorted(member.name for member in archive)
with open(os.environ['TELEMETRY_FIXTURE_EXEC'],'a') as log: log.write(json.dumps(members)+'\\n')
print(json.dumps({'state':'absent','actual':'','desired':''}))
""")
        (commands/'incus').chmod(0o755)
        environment = dict(os.environ, PATH=str(commands)+os.pathsep+os.environ['PATH'],
                           SUBYARD_ENGINE_CONTEXT='1', SUBYARD_ENGINE_CONTEXT_SCHEMA='1', CODING_TOOL_INTEGRATIONS='',
                           ENVIRONMENT_PROFILES='', TELEMETRY_FIXTURE_EXEC=str(root/'exec.log'))
        for key in ('SUBYARD_OPERATOR_HOME','SUBYARD_CONFIG_DIR','SUBYARD_CONFIG_HOME','SUBYARD_HOME',
                    'STORAGE_PATH','HOST_BASE','RESTRICTED_DISK_PATHS','ACCESS_KIND','YARD_KIND','YARD_INSTANCE_NAME',
                    'INCUS_PROJECT','INCUS_BRIDGE','SSH_HOST','DEV_USER','DEV_UID','DEV_SUDO','FORWARD_SSH_AGENT','NESTED_E2E_VMS'):
            environment[key] = 'dev' if key == 'DEV_USER' else 'fixture'
        def observe(*action, **overrides):
            log = root/'exec.log'
            if log.exists():
                log.unlink()
            result = subprocess.run(['bash', str(profile/'runtime.sh'), *(action or ['observe'])], env=dict(environment, **overrides),
                                    capture_output=True, text=True, timeout=10)
            archives = [json.loads(line) for line in log.read_text().splitlines()] if log.exists() else []
            return result, archives
        return profile, observe

    def test_disk_budget_matches_core_size_validation(self):
        owner = runpy.run_path(str(Path(__file__).resolve().parents[1]/'owner.py'))
        # Core validateSize: a MiB or GiB suffix on a positive strconv.Atoi integer.
        for value, expected in (('', None), ('30GiB', 30 << 30), ('+2GiB', 2 << 30), ('01MiB', 1 << 20),
                                ('9223372036854775807MiB', (1 << 63) - 1), ('9223372036854775808MiB', 0),
                                ('0GiB', 0), ('-1GiB', 0), ('2GB', 0), ('2 GiB', 0), ('1_0GiB', 0), ('GiB', 0)):
            with self.subTest(value=value):
                self.assertEqual(owner['disk_budget'](value), expected)

    def test_unselected_runtime_needs_no_collector_binary(self):
        with tempfile.TemporaryDirectory(prefix='telemetry-owner-unselected-', dir='/tmp') as name:
            root = Path(name)
            profile, observe = self.runtime_fixture(root)
            source_run, source_archives = observe()
            self.assertEqual(source_run.returncode, 0, source_run.stderr)
            (profile/'bin').mkdir()
            (profile/'bin/subyard-telemetry').write_bytes(b'synthetic native asset')
            (profile/'bin/subyard-telemetry').chmod(0o755)
            packaged_run, packaged_archives = observe()
            self.assertEqual(packaged_run.returncode, 0, packaged_run.stderr)
            self.assertEqual((source_run.stdout, source_archives), (packaged_run.stdout, packaged_archives))
            self.assertEqual(len(source_archives), 1)
            self.assertNotIn('subyard-telemetry', source_archives[0])
            selected_run, selected_archives = observe(ENVIRONMENT_PROFILES='telemetry')
            self.assertEqual(selected_run.returncode, 0, selected_run.stderr)
            self.assertIn('subyard-telemetry', selected_archives[0])

    def test_native_refusals_keep_the_config_paths_step(self):
        from unittest.mock import patch
        owner = runpy.run_path(str(Path(__file__).resolve().parents[1]/'owner.py'))
        with patch.dict(os.environ, YARD_NAME='secondary'), \
                self.assertRaisesRegex(owner['Refusal'], 'unsafe or foreign telemetry policy') as refused:
            owner['run']([sys.executable, '-c', 'import sys; print(sys.argv[1], file=sys.stderr); sys.exit(2)',
                          'telemetry-native-refusal-v2 [["unsafe-policy","codex"]]'])
        self.assertEqual(refused.exception.retry, 'run yard -Y secondary config paths')

    def test_unsafe_or_missing_collector_refuses_before_any_guest_effect(self):
        with tempfile.TemporaryDirectory(prefix='telemetry-owner-refusal-', dir='/tmp') as name:
            root = Path(name)
            profile, observe = self.runtime_fixture(root)
            packaged = profile/'bin/subyard-telemetry'
            built = root/'.build/profiles/telemetry/bin/subyard-telemetry'
            packaged.parent.mkdir()
            built.parent.mkdir(parents=True)
            missing = (f'native telemetry collector is missing: selected profile telemetry needs {packaged} or {built}; '
                       'build it with make build')
            def unexecutable():
                packaged.write_bytes(b'collector')
                packaged.chmod(0o644)
            def both_symlinked():
                packaged.symlink_to(root/'elsewhere')
                built.symlink_to(root/'elsewhere')
            cases = (
                ('missing', lambda: None, 'telemetry', [missing]),
                ('not executable', unexecutable, 'telemetry', [f'native telemetry collector is not executable: {packaged}']),
                ('symlinked packaged', lambda: packaged.symlink_to(root/'elsewhere'), 'telemetry',
                 [f'unsafe native telemetry source: symlinked collector {packaged}']),
                ('symlinked unselected', lambda: built.symlink_to(root/'elsewhere'), '',
                 [f'unsafe native telemetry source: symlinked collector {built}']),
                ('both symlinked', both_symlinked, 'telemetry',
                 [f'unsafe native telemetry source: symlinked collector {packaged}, {built}']),
                ('every refusal', lambda: None, 'telemetry',
                 [missing, 'missing, unsafe or unreadable telemetry template for codex']),
            )
            for case, arrange, selected, refusals in cases:
                with self.subTest(case=case):
                    for path in (packaged, built):
                        if path.is_symlink() or path.exists():
                            path.unlink()
                    arrange()
                    overrides = dict(ENVIRONMENT_PROFILES=selected)
                    if case == 'every refusal':
                        overrides.update(CODING_TOOL_INTEGRATIONS='codex', AGENT_codex_CONFIG=str(root/'missing.toml'))
                    result, archives = observe(**overrides)
                    self.assertEqual(result.returncode, 2)
                    self.assertEqual(archives, [], 'a refusal must precede the guest transport')
                    self.assertIn('telemetry: refused: '+'; '.join(refusals)+'\n', result.stderr)

    def test_failed_guest_forwards_only_closed_public_diagnostic(self):
        owner = runpy.run_path(str(Path(__file__).resolve().parents[1]/'owner.py'))
        safe = 'telemetry: local reconciliation failed (PermissionError at native.py:28)'
        for message, expected in [
                ('PRIVATE_CREDENTIAL /private/config\n'+safe+'\nPRIVATE_ARGV', safe+'\nsubyard-profile-observation-diagnostic-v1 PermissionError native.py:28\n'),
                (safe+' PRIVATE_CREDENTIAL', ''),
                (safe.replace('native.py', '/private/native.py'), ''),
                (safe.replace(':28', ':0'), ''),
                ('telemetry-native-refusal-v1 PRIVATE_CREDENTIAL', ''),
                ('telemetry-native-refusal-v2 '+json.dumps([['legacy-config', 'claude', 'owner', 0, 0, 1000, 1001, 'PRIVATE_CREDENTIAL']]), ''),
                ('telemetry-native-refusal-v2 '+json.dumps([['legacy-config', 'claude', 'owner', 0, 0, 1000, 1001, '/home/dev\nPRIVATE_CREDENTIAL']]), ''),
                ('telemetry-native-refusal-v2 '+json.dumps([['legacy-config', 'claude', 'owner', 0, 0, 1000, 1001, '/home/../PRIVATE_CREDENTIAL']]), ''),
                ('telemetry-native-refusal-v2 [["template-conflict","codex","PRIVATE_CREDENTIAL"]]', ''),
                ('telemetry-native-refusal-v2 [["unsafe-policy","PRIVATE_CREDENTIAL"]]', ''),
                ('telemetry-native-refusal-v2 [["check-refusal","PRIVATE_CREDENTIAL"]]', ''),
                ('telemetry-native-refusal-v2 [["check-errno","PRIVATE_CREDENTIAL",20]]', ''),
                ('telemetry-native-refusal-v2 [["check-errno","native","PRIVATE_CREDENTIAL"]]', ''),
                (safe.replace('PermissionError','PRIVATE_CREDENTIAL'), ''),
                ('telemetry-unconverged-v1 [["telemetry.subyard-telemetry-runs.service.NoNewPrivs","unverified"],["telemetry.inventory","changed"]]\n'+safe,
                 'telemetry: unconverged settings: telemetry.subyard-telemetry-runs.service.NoNewPrivs (unverified), telemetry.inventory (changed)\n'
                 +safe+'\nsubyard-profile-observation-diagnostic-v1 PermissionError native.py:28\n'),
                ('telemetry-unconverged-v1 [["telemetry.asset./PRIVATE","changed"]]', ''),
                ('telemetry-unconverged-v1 [["telemetry.inventory","PRIVATE_VALUE"]]', ''),
                ('telemetry-unconverged-v1 [["telemetry.inventory","changed","PRIVATE"]]', ''),
                ('telemetry-unconverged-v1 PRIVATE_CREDENTIAL', '')]:
            with self.subTest(message_class=bool(expected)):
                stderr = io.StringIO()
                with redirect_stderr(stderr), self.assertRaisesRegex(ValueError,'telemetry owner transport failed'):
                    owner['run']([sys.executable,'-c','import sys;sys.stderr.write(sys.argv[1]);sys.exit(7)', message])
                self.assertEqual(stderr.getvalue(), expected)
                self.assertNotIn('PRIVATE', stderr.getvalue())

    def test_identity_refusal_fits_the_line_that_core_shows(self):
        owner = Path(__file__).resolve().parents[1]/'owner.py'
        with tempfile.TemporaryDirectory() as name:
            incus = Path(name)/'incus'
            reasons = json.dumps([['check-refusal', 'managed asset changed']]*11)
            for state, action, expected in (
                    ('RUNNING', ['identity-observe', 'next', 'a'*64], 'managed asset changed; '),
                    ('STOPPED', ['identity-observe', 'next', 'a'*64], 'the yard is not running'),
                    ('STOPPED', ['identity-apply', 'a'*64], 'the yard is not running')):
                incus.write_text(f'#!/bin/sh\n[ "$1" != list ] || {{ echo yard,{state}; exit; }}\n'
                                 f"cat >/dev/null; echo 'telemetry-native-refusal-v2 {reasons}' >&2; exit 2\n")
                incus.chmod(0o755)
                result = subprocess.run([sys.executable, '-B', str(owner), '--runtime', *action], capture_output=True, text=True,
                                        env=dict(PATH=name+':/usr/bin:/bin', INCUS_PROJECT='project', YARD_INSTANCE_NAME='yard', DEV_USER='dev'))
                self.assertEqual(result.returncode, 2, result.stderr)
                self.assertRegex(result.stderr, '(?m)^Telemetry identity: (?='+expected+')[ -~]{1,200}$')

    def test_module_and_policy_refusals_reach_the_owner_in_order(self):
        owner = runpy.run_path(str(Path(__file__).resolve().parents[1]/'owner.py'))
        path = '/etc/codex/managed_config.toml'
        with self.assertRaisesRegex(owner['Refusal'], 'managed asset changed; unsafe or foreign telemetry policy '+path):
            owner['run']([sys.executable, '-c',
                          "import sys; print(sys.argv[1], file=sys.stderr); sys.exit(2)",
                          'telemetry-native-refusal-v2 [["check-refusal","managed asset changed"],["unsafe-policy","codex"]]'])

    def test_combined_module_and_native_errnos_reach_the_owner_in_order(self):
        owner = runpy.run_path(str(Path(__file__).resolve().parents[1]/'owner.py'))
        reasons = [('check-errno', 'safefs', errno.EACCES), ('check-errno', 'native', errno.ENOTDIR)]
        with self.assertRaises(owner['Refusal']) as raised:
            owner['run']([sys.executable, '-c',
                          "import sys; print(sys.argv[1], file=sys.stderr); sys.exit(2)",
                          'telemetry-native-refusal-v2 '+json.dumps(reasons)])
        self.assertEqual(str(raised.exception),
                         f'shared safefs module check failed ([Errno {errno.EACCES}] {os.strerror(errno.EACCES)}); '
                         f'native telemetry check failed ([Errno {errno.ENOTDIR}] {os.strerror(errno.ENOTDIR)})')

    def test_all_exact_absent_release_observations_are_declared(self):
        from unittest.mock import patch
        source = Path(__file__).resolve().parents[4]
        package = Path(__file__).resolve().parents[1]
        owner = runpy.run_path(str(package/'owner.py'))
        provider = runpy.run_path(str(Path(__file__).with_name('release-observation.py')))
        verifier = runpy.run_path(str(source/'dev/verify-release-upgrades.py'))
        with tempfile.TemporaryDirectory(dir='/tmp') as name:
            root = Path(name)
            control, unexpected = root/'control.json', root/'unexpected'
            control.write_text('{"instances": []}')
            verifier['write_observation_incus'](root, control, unexpected)
            commands = provider['read_only_commands'](Path(__file__).resolve().parents[1])
            self.assertEqual(len(commands), 4)
            # Retained owners with the older optional binding keep their exact ABI.
            legacy = root/'legacy'
            legacy.mkdir()
            (legacy/'owner.py').write_text('GUEST_SCRIPT = '+repr(owner['GUEST_SCRIPT'])+'\nmanaged = "managed="\n')
            legacy_commands = provider['read_only_commands'](legacy)
            self.assertEqual(len(legacy_commands), 9)
            for arguments, response in commands:
                result = subprocess.run([str(root/'incus'), *arguments], input=b'fixture', capture_output=True, timeout=10)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(json.loads(result.stdout), json.loads(response))
            def transport(arguments, **kwargs):
                if arguments[1] == 'list':
                    return 'yard,RUNNING'
                captured = subprocess.run([str(root/'incus'), *arguments[1:]], input=b'fixture',
                                          capture_output=True, check=True, timeout=10)
                return captured.stdout.decode()

            for agents in ('', 'claude', 'codex', 'claude codex'):
                env = dict(INCUS_PROJECT='subyard', YARD_INSTANCE_NAME='yard', DEV_USER='dev',
                           ENVIRONMENT_PROFILES='', CODING_TOOL_INTEGRATIONS=agents)
                with patch.dict(os.environ, env, clear=True), patch.object(sys, 'argv', ['owner.py','--runtime','observe']), \
                        patch.dict(owner['main'].__globals__, run=transport), redirect_stdout(io.StringIO()):
                    self.assertEqual(owner['main'](), 0)
            self.assertFalse(unexpected.exists())


if __name__ == '__main__':
    unittest.main()
