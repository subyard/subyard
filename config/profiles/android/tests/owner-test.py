#!/usr/bin/env python3
"""Host-free contract of the Android owner hook that publishes the browser viewer route."""
import json
from pathlib import Path
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[4]
HOOK = ROOT / 'config/profiles/android/owner.sh'
DOMAIN = 'owner.example-tailnet.ts.net'
# SSH port 2222 gives the viewer port 2222 + 31000.
PORT = 33222
TARGET = f'http://127.0.0.1:{PORT}'

FAKE_INCUS = r'''#!/usr/bin/env python3
import json, os, sys
path = os.environ['FAKE_STATE']
state = json.load(open(path))
args = [a for a in sys.argv[1:]]
project = 'subyard'
if '--project' in args:
    index = args.index('--project'); project = args[index + 1]; del args[index:index + 2]
def save():
    json.dump(state, open(path, 'w'))
# The yard's project exists unless state says it is gone; other names are absent.
projects = set() if state.get('project_gone') else {'subyard'}
if args[:2] == ['project', 'list']:
    if state.get('project_list') == 'fail':
        sys.exit('Error: cannot reach the daemon')
    print(json.dumps([dict(name=name) for name in sorted(projects)]))
elif args[:1] == ['list'] and project not in projects:
    sys.exit('Error: Project not found')
elif args[:1] == ['list']:
    if args[1] == 'yard-demo' and project == 'subyard' and state['power']:
        print(f"{args[1]},{state['power']}")
elif args[:2] == ['config', 'get']:
    print(state['config'].get(args[3], ''))
elif args[:2] == ['config', 'set']:
    state['config'][args[3]] = args[4]; save()
elif args[:2] == ['config', 'unset']:
    state['config'].pop(args[3], None); state['log'].append('marker-unset'); save()
elif args[:1] == ['query']:
    if state.get('query_fails'):
        sys.exit('Error: cannot reach the daemon')
    print(json.dumps(dict(devices=dict(state['devices'], ssh=dict(listen='tcp:127.0.0.1:2222')))))
elif args[:3] == ['config', 'device', 'add']:
    state['devices'][args[4]] = dict([item.split('=', 1) for item in args[6:]], type=args[5]); save()
    state['log'].append('device-add'); save()
elif args[:3] == ['config', 'device', 'remove']:
    if state.get('device_remove_fails'):
        sys.exit('Error: failed to remove the device')
    if state.get('device_remove_ignored'):
        sys.exit(0)
    del state['devices'][args[4]]; state['log'].append('device-remove'); save()
elif args[:1] == ['exec']:
    command = args[args.index('--') + 1:]
    if command[:2] == ['rm', '-f']:
        state.pop('file', None); save()
    elif 'cat >' in command[-1]:
        state['file'] = sys.stdin.read().rstrip('\n'); save()
    elif 'file' in state:
        print(state['file'])
else:
    sys.exit('unexpected incus call: ' + ' '.join(sys.argv[1:]))
'''

FAKE_TAILSCALE = r'''#!/usr/bin/env python3
import json, os, sys
path = os.environ['FAKE_STATE']
state = json.load(open(path))
args = sys.argv[1:]
tailnet = state['tailscale']
if args == ['status', '--json']:
    print(json.dumps(tailnet['status']))
elif args == ['serve', 'status', '--json']:
    state['reads'] = state.get('reads', 0) + 1
    json.dump(state, open(path, 'w'))
    if tailnet.get('serve_read') == 'fail':
        sys.exit('failed to connect to local tailscaled')
    print(json.dumps(tailnet['serve']))
elif args[:1] == ['serve'] and os.environ.get('FAKE_ROOT') == '1':
    port = next(a.split('=', 1)[1] for a in args if a.startswith('--https='))
    key = tailnet['status']['Self']['DNSName'].rstrip('.') + ':' + port
    web = tailnet['serve'].setdefault('Web', {})
    if args[-1] == 'off':
        web.pop(key, None)
    else:
        web[key] = dict(Handlers={'/': dict(Proxy=args[-1])})
    state['log'].append(' '.join(args))
    json.dump(state, open(path, 'w'))
else:
    sys.exit('unexpected tailscale call: ' + ' '.join(args))
'''

FAKE_SYSTEMCTL = r'''#!/usr/bin/env python3
import json, os, re, sys
path = os.environ['FAKE_STATE']
state = json.load(open(path))
args = [a for a in sys.argv[1:] if a not in ('--quiet', '--now')]
units = state.setdefault('units', {})
if args[0] in ('is-enabled', 'is-active'):
    sys.exit(0 if units.get(args[1], {}).get('enabled' if args[0] == 'is-enabled' else 'active') else 1)
if os.environ.get('FAKE_ROOT') != '1':
    sys.exit('systemctl change without root: ' + ' '.join(sys.argv[1:]))
state['log'].append('systemctl ' + ' '.join(sys.argv[1:]))
unit = units.setdefault(args[1], {}) if len(args) > 1 and '*' not in args[1] else {}
if args[0] == 'enable':
    if state.get('enable_fails'):
        json.dump(state, open(path, 'w'))
        sys.exit('Failed to enable ' + args[1])
    unit['enabled'] = True
elif args[0] == 'restart':
    text = open(os.path.join(os.environ['SUBYARD_ANDROID_SYSTEMD_DIR'], args[1])).read()
    unit.update(active=True, listen=re.search(r'ListenStream=127\.0\.0\.1:(\d+)', text).group(1))
elif args[0] in ('disable', 'stop'):
    if unit.get('stuck'):
        json.dump(state, open(path, 'w'))
        sys.exit('Failed to stop ' + args[1])
    if '*' not in args[1]:
        unit.update(active=False, **({'enabled': False} if args[0] == 'disable' else {}))
elif args[0] != 'daemon-reload':
    sys.exit('unexpected systemctl call: ' + ' '.join(sys.argv[1:]))
json.dump(state, open(path, 'w'))
'''

# Listeners: FAKE_LISTENERS, the yard's proxy device and active fake socket units.
FAKE_SS = r'''#!/usr/bin/env python3
import json, os, sys
state = json.load(open(os.environ['FAKE_STATE']))
port = sys.argv[-1].rsplit(':', 1)[1]
listeners = os.environ.get('FAKE_LISTENERS', '').split()
listeners += [device['listen'][4:] for device in state['devices'].values() if 'listen' in device]
listeners += [f"127.0.0.1:{unit['listen']}" for unit in state.get('units', {}).values()
              if unit.get('active') and unit.get('listen')]
for listener in listeners:
    if listener.endswith(':' + port):
        print(f'LISTEN 0 4096 {listener} 0.0.0.0:*')
'''

# The engine's teardown guard: approved paths only; removal deletes the file.
FAKE_YARD = r'''#!/usr/bin/env python3
import json, os, sys
path = os.environ['FAKE_STATE']
state = json.load(open(path))
assert sys.argv[1] == '_teardown-guard', sys.argv
mode, artifact = sys.argv[2], sys.argv[3]
state['log'].append(f'guard {mode} {os.path.basename(artifact)}')
json.dump(state, open(path, 'w'))
if artifact not in [item['Path'] for item in json.loads(os.environ.get('SUBYARD_TEARDOWN_ARTIFACTS') or '[]')]:
    sys.exit('teardown artifact was not approved')
if mode == 'remove-artifact' and os.path.exists(artifact):
    os.remove(artifact)
'''
SOCKET, SERVICE = 'subyard-emu-web-demo.socket', 'subyard-emu-web-demo@.service'
LEGACY_SOCKET, LEGACY_SERVICE = f'subyard-emu-web-{PORT}.socket', f'subyard-emu-web-{PORT}@.service'
IDENTITY = '# subyard-emu-web v1 subyard/yard-demo\n'
HANDLER = {'Handlers': {'/': {'Proxy': TARGET}}}


class OwnerHook(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory(prefix='android-owner-')
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.bin = self.root / 'bin'
        self.bin.mkdir()
        self.state = self.root / 'state.json'
        self.write_state(power='RUNNING', devices={}, config={}, log=[], tailscale=dict(
            status=dict(BackendState='Running', Self=dict(DNSName=DOMAIN + '.'), CertDomains=[DOMAIN]), serve={}))
        self.units = self.root / 'units'
        self.units.mkdir()
        self.home = self.root / 'data'
        self.records = self.home / 'android-viewer'
        for name, body in (('incus', FAKE_INCUS), ('tailscale', FAKE_TAILSCALE), ('systemctl', FAKE_SYSTEMCTL),
                           ('ss', FAKE_SS), ('yard', FAKE_YARD), ('ssh', '#!/bin/sh\nexit 0\n'),
                           ('sudo', '#!/bin/sh\necho "$*" >> "$FAKE_SUDO_LOG"\n'
                                    '[ -z "${FAKE_SUDO_FAIL:-}" ] || { echo "a password is required" >&2; exit 1; }\n'
                                    '[ "$1" = -- ] && shift\nFAKE_ROOT=1 exec "$@"\n')):
            (self.bin / name).write_text(body)
            (self.bin / name).chmod(0o755)

    def write_state(self, **values):
        self.state.write_text(json.dumps(values))

    def read_state(self):
        return json.loads(self.state.read_text())

    def update(self, change):
        state = self.read_state()
        change(state)
        self.state.write_text(json.dumps(state))

    def hook(self, mode, kind='container', selected='1', listeners='', tailscale=True, sudo_fails=False, **settings):
        settings.setdefault('SSH_HOST', 'yard-demo-alias')
        yard = settings.setdefault('SUBYARD_YARD', 'demo')
        settings.setdefault('SUBYARD_TEARDOWN_ARTIFACTS', json.dumps([dict(Path=str(self.records / f'{yard}.json'))]))
        # Teardown by default; disable and rename pass "profile".
        if mode == '--remove':
            settings.setdefault('SUBYARD_PROFILE_REMOVE_SCOPE', 'yard')
        settings = {key: value for key, value in settings.items() if value is not None}
        path = [str(self.bin), '/usr/bin', '/bin']
        if not tailscale:
            (self.bin / 'tailscale').unlink(missing_ok=True)
        environment = dict(
            PATH=':'.join(path), HOME=str(self.root), FAKE_STATE=str(self.state), FAKE_LISTENERS=listeners,
            FAKE_SUDO_LOG=str(self.root / 'sudo.log'), FAKE_SUDO_FAIL='1' if sudo_fails else '',
            SUBYARD_DISPATCHER_PATH=str(self.bin / 'yard'), **settings,
            SUBYARD_ENGINE_CONTEXT='1', SUBYARD_ENGINE_CONTEXT_SCHEMA='1', SUBYARD_PROFILE_SELECTED=selected,
            YARD_KIND=kind, YARD_INSTANCE_NAME='yard-demo', INCUS_PROJECT='subyard', DEV_USER='dev', DEV_UID='1000',
            DEV_SUDO='no', YARD_NAME='demo', SUBYARD_HOME=str(self.home),
            SUBYARD_ANDROID_SYSTEMD_DIR=str(self.units), **{name: '' for name in (
                'SUBYARD_OPERATOR_HOME', 'SUBYARD_CONFIG_DIR', 'SUBYARD_CONFIG_HOME', 'STORAGE_PATH',
                'HOST_BASE', 'RESTRICTED_DISK_PATHS', 'ACCESS_KIND', 'INCUS_BRIDGE', 'FORWARD_SSH_AGENT',
                'NESTED_E2E_VMS', 'SUBYARD_PROFILE_GUEST_ENVIRONMENT_HOOKS')})
        return subprocess.run(['bash', str(HOOK), mode], env=environment, capture_output=True, text=True, timeout=60)

    def route(self):
        state = self.read_state()
        return json.loads(state['file']) if 'file' in state else None

    def published(self):
        state = self.read_state()
        return (state['devices'].get('subyard-emu-web'), state['config'].get('user.subyard.emu_web'),
                state['tailscale']['serve'].get('Web', {}).get(f'{DOMAIN}:{PORT}'))

    def record(self, yard='demo'):
        path = self.records / f'{yard}.json'
        return json.loads(path.read_text()) if path.exists() else None

    def write_record(self, yard, instance, port, units=()):
        self.records.mkdir(parents=True, exist_ok=True)
        (self.records / f'{yard}.json').write_text(json.dumps(dict(version=1, instance=instance, port=port,
                                                                   units=list(units))))

    def log(self):
        return self.read_state()['log']

    def clear_log(self):
        self.update(lambda s: s.update(log=[]))

    def sudo_calls(self):
        log = self.root / 'sudo.log'
        return log.read_text().splitlines() if log.exists() else []

    def unit_files(self):
        return {path.name: path.read_text() for path in sorted(self.units.iterdir())}

    def snapshot(self):
        state = self.read_state()
        records = {path.name: path.read_text() for path in sorted(self.records.glob('*.json'))} if self.records.exists() else {}
        return (state['devices'], state['config'], state['tailscale']['serve'], state.get('file'), state.get('units'),
                self.unit_files(), records)

    def test_publishes_https_route_once_and_check_converges(self):
        self.assertEqual(self.hook('--check').returncode, 1)
        result = self.hook('--yes')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.route(), dict(version=1, url=f'https://{DOMAIN}:{PORT}/'))
        device, marker, handler = self.published()
        self.assertEqual(device, dict(type='proxy', bind='host', listen=f'tcp:127.0.0.1:{PORT}',
                                      connect='tcp:127.0.0.1:8766'))
        self.assertIsNone(marker)
        self.assertEqual(handler, HANDLER)
        self.assertEqual(self.record(), dict(version=1, instance='subyard/yard-demo', port=PORT, units=[]))
        self.assertEqual(self.hook('--check').returncode, 0)
        self.assertEqual(self.hook('--yes').returncode, 0)
        self.assertEqual(self.log(), ['device-add', f'serve --bg --https={PORT} {TARGET}'])

    def test_unavailable_reasons_are_recorded_and_withdraw_an_earlier_route(self):
        self.assertEqual(self.hook('--yes').returncode, 0)
        cases = (
            (lambda s: s['tailscale']['status'].update(CertDomains=[]), 'HTTPS certificates are not enabled'),
            (lambda s: s['tailscale']['status'].update(BackendState='NeedsLogin'), 'not running or not logged in'),
        )
        for change, reason in cases:
            with self.subTest(reason=reason):
                self.update(change)
                result = self.hook('--yes')
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIn(reason, self.route()['unavailable'])
                self.assertEqual(self.hook('--check').returncode, 0)
                self.assertIsNone(self.published()[0])
                self.assertIsNone(self.record())
        # HTTPS disabled: the serve entry was still readable and was withdrawn; logged out: nothing left.
        self.assertIn(f'serve --https={PORT} off', self.log())
        self.assertIsNone(self.published()[2])

    def test_without_tailscale_the_route_is_unavailable(self):
        result = self.hook('--yes', tailscale=False)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('no Tailscale', self.route()['unavailable'])
        self.assertEqual(self.hook('--check', tailscale=False).returncode, 0)

    def test_foreign_serve_handler_and_busy_port_are_left_alone(self):
        self.update(lambda s: s['tailscale']['serve'].update(
            Web={f'{DOMAIN}:{PORT}': {'Handlers': {'/': {'Proxy': 'http://127.0.0.1:3000'}}}}))
        self.assertEqual(self.hook('--yes').returncode, 0)
        self.assertIn('already serves something else', self.route()['unavailable'])
        self.assertEqual(self.published()[2], {'Handlers': {'/': {'Proxy': 'http://127.0.0.1:3000'}}})
        self.update(lambda s: s['tailscale'].update(serve={}))
        self.assertEqual(self.hook('--yes', listeners=f'127.0.0.1:{PORT}').returncode, 0)
        self.assertIn(f'owner port {PORT} is in use', self.route()['unavailable'])
        self.assertEqual(self.log(), [])
        self.assertIsNone(self.record())

    def test_deselected_yards_withdraw_everything(self):
        for kind in ('vm', 'container'):
            with self.subTest(kind=kind):
                self.assertEqual(self.hook('--yes', kind=kind).returncode, 0)
                self.assertIsNotNone(self.record())
                result = self.hook('--yes', kind=kind, selected='0')
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIsNone(self.route())
                self.assertEqual(self.published(), (None, None, None))
                self.assertIsNone(self.record())
                self.assertEqual(self.unit_files(), {})
                self.assertEqual(self.hook('--check', kind=kind, selected='0').returncode, 0)

    def test_an_unreadable_instance_is_refused(self):
        self.update(lambda s: s.update(query_fails=True))
        result = self.hook('--yes')
        self.assertEqual(result.returncode, 2)
        self.assertIn('cannot read the yard instance', result.stderr)
        self.assertIsNone(self.record())

    def test_a_device_that_stays_attached_fails_the_withdrawal(self):
        self.assertEqual(self.hook('--yes').returncode, 0)
        self.update(lambda s: s.update(device_remove_ignored=True))
        result = self.hook('--yes', selected='0')
        self.assertEqual(result.returncode, 2)
        self.assertIn('its port is still published', result.stderr)
        self.assertIsNotNone(self.record())
        self.update(lambda s: s.update(device_remove_ignored=False))
        self.assertEqual(self.hook('--yes', selected='0').returncode, 0)
        self.assertEqual(self.published(), (None, None, None))
        self.assertIsNone(self.record())

    def test_teardown_removal_withdraws_only_the_owner_side(self):
        # The confirmed teardown plan binds the instance's config and devices; they go with it.
        for power in ('RUNNING', 'STOPPED'):
            with self.subTest(power=power):
                self.update(lambda s: s.update(power='RUNNING'))
                self.assertEqual(self.hook('--yes').returncode, 0)
                self.update(lambda s, power=power: s.update(power=power, log=[]))
                result = self.hook('--remove')
                self.assertEqual(result.returncode, 0, result.stderr)
                device, _marker, handler = self.published()
                self.assertIsNotNone(device)
                self.assertIsNone(handler)
                self.assertIsNone(self.record())
                self.assertEqual(self.log(), ['guard guard-artifact demo.json', f'serve --https={PORT} off',
                                              'guard remove-artifact demo.json'])
                self.assertEqual(self.hook('--remove').returncode, 0)
                self.assertEqual(len(self.log()), 3)
                self.update(lambda s: s.update(devices={}))

    def test_teardown_of_an_unapproved_record_changes_nothing(self):
        self.assertEqual(self.hook('--yes').returncode, 0)
        before = self.snapshot()
        result = self.hook('--remove', SUBYARD_TEARDOWN_ARTIFACTS='[]')
        self.assertEqual(result.returncode, 75)
        self.assertEqual(self.snapshot(), before)

    def test_stopped_yard_is_left_for_the_next_init(self):
        self.update(lambda s: s.update(power='STOPPED'))
        self.assertEqual(self.hook('--yes').returncode, 0)
        self.assertEqual(self.hook('--check').returncode, 0)
        self.assertEqual(self.log(), [])

    def test_checks_never_use_sudo_and_skip_tailscale_for_other_yards(self):
        # Yards without this route read nothing from Tailscale and never ask for sudo.
        for kind in ('vm', 'container'):
            with self.subTest(kind=kind):
                self.assertEqual(self.hook('--check', kind=kind, selected='0').returncode, 0)
                self.assertEqual(self.hook('--yes', kind=kind, selected='0').returncode, 0)
                self.assertEqual(self.hook('--remove', kind=kind, selected='0').returncode, 0)
        self.assertEqual(self.hook('--check', tailscale=False).returncode, 1)
        self.assertEqual(self.read_state().get('reads', 0), 0)
        self.assertEqual(self.sudo_calls(), [])
        # A published route is checked without sudo.
        self.assertEqual(self.hook('--yes').returncode, 0)
        published = len(self.sudo_calls())
        self.assertEqual(self.hook('--check', sudo_fails=True).returncode, 0)
        self.assertEqual(len(self.sudo_calls()), published)

    def test_check_root_predicts_what_the_apply_elevates(self):
        def predicted(**options):
            before = self.snapshot(), len(self.sudo_calls())
            code = self.hook('--check-root', **options).returncode
            self.assertEqual((self.snapshot(), len(self.sudo_calls())), before)
            result = self.hook('--yes', **options)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(code, 1 if len(self.sudo_calls()) > before[1] else 0, options)
            return code
        self.assertEqual(predicted(selected='0'), 0)
        for kind in ('container', 'vm'):
            with self.subTest(kind=kind):
                self.assertEqual(predicted(kind=kind), 1)
                self.assertEqual(predicted(kind=kind), 0)
                self.assertEqual(predicted(kind=kind, selected='0'), 1)
                self.assertEqual(predicted(kind=kind, selected='0'), 0)
        self.assertEqual(predicted(tailscale=False), 0)

    def test_failed_sudo_keeps_the_record_until_the_serve_entry_is_gone(self):
        self.assertEqual(self.hook('--yes').returncode, 0)
        self.update(lambda s: s['tailscale']['status'].update(CertDomains=[]))
        for mode, selected in (('--yes', '1'), ('--remove', '1'), ('--yes', '0')):
            with self.subTest(mode=mode, selected=selected):
                result = self.hook(mode, selected=selected, sudo_fails=True)
                self.assertEqual(result.returncode, 2)
                self.assertIn(f'could not withdraw owner Tailscale HTTPS port {PORT}', result.stderr)
                device, _marker, handler = self.published()
                self.assertEqual(handler, HANDLER)
                self.assertIsNotNone(device)
                self.assertIsNotNone(self.record())
        self.assertEqual(self.hook('--check', sudo_fails=True).returncode, 1)

    def test_unreadable_serve_settings_fail_instead_of_looking_empty(self):
        self.assertEqual(self.hook('--yes').returncode, 0)
        self.update(lambda s: s['tailscale'].update(serve_read='fail'))
        for mode, selected in (('--check', '1'), ('--yes', '1'), ('--remove', '1'), ('--yes', '0'), ('--check', '0')):
            with self.subTest(mode=mode, selected=selected):
                result = self.hook(mode, selected=selected)
                self.assertEqual(result.returncode, 2, result.stderr)
                self.assertIn('cannot read the owner Tailscale serve settings', result.stderr)
                self.assertIn('repeat the teardown' if mode == '--remove' else 'repeat yard init', result.stderr)
                self.assertIsNotNone(self.record())
        # Nothing recorded as this yard's: teardown has nothing to withdraw.
        (self.records / 'demo.json').unlink()
        self.update(lambda s: s.update(devices={}))
        self.assertEqual(self.hook('--remove').returncode, 0)
        self.assertEqual(self.hook('--yes', selected='0').returncode, 0)

    def test_teardown_of_a_yard_without_the_route_leaves_owner_entries_alone(self):
        # The operator's own serve entry on the derived port, even with the same target.
        for power in ('RUNNING', ''):
            for kind, selected in (('container', '0'), ('vm', '0')):
                with self.subTest(power=power, kind=kind, selected=selected):
                    self.update(lambda s, power=power: s.update(power=power, devices={}, config={}))
                    self.update(lambda s: s['tailscale'].update(serve={'Web': {f'{DOMAIN}:{PORT}': HANDLER}}))
                    result = self.hook('--remove', kind=kind, selected=selected, SSH_PORT='2222')
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(self.published()[2], HANDLER)
        self.assertEqual(self.sudo_calls(), [])
        self.assertEqual(self.read_state().get('reads', 0), 0)

    def test_viewer_port_setting_is_used(self):
        self.assertEqual(self.hook('--yes', ANDROID_WEB_HOST_PORT='40000').returncode, 0)
        self.assertEqual(self.route(), dict(version=1, url=f'https://{DOMAIN}:40000/'))
        self.assertIsNone(self.published()[2])  # nothing on the derived port
        self.assertEqual(self.record()['port'], 40000)
        # Moving the port withdraws the earlier entry before the new one is published.
        self.clear_log()
        self.assertEqual(self.hook('--yes').returncode, 0)
        self.assertNotIn(f'{DOMAIN}:40000', self.read_state()['tailscale']['serve'].get('Web', {}))
        self.assertEqual(self.record()['port'], PORT)
        self.assertEqual(self.log(), ['serve --https=40000 off', 'device-remove', 'device-add',
                                      f'serve --bg --https={PORT} {TARGET}'])

    def test_stopped_deselected_yard_reports_drift_and_withdraws(self):
        self.assertEqual(self.hook('--yes').returncode, 0)
        self.update(lambda s: s.update(power='STOPPED'))
        self.assertEqual(self.hook('--check', selected='0').returncode, 1)
        self.assertEqual(self.hook('--yes', selected='0').returncode, 0)
        self.assertEqual(self.published(), (None, None, None))
        self.assertIsNone(self.record())
        self.assertEqual(self.hook('--check', selected='0').returncode, 0)

    def test_every_independent_reason_is_recorded(self):
        self.update(lambda s: s['tailscale']['status'].update(CertDomains=[]))
        self.update(lambda s: s['tailscale']['serve'].update(TCP={str(PORT): {'TCPForward': '127.0.0.1:22'}}))
        self.write_record('other', 'subyard/yard-other', PORT)
        self.assertEqual(self.hook('--yes', listeners=f'127.0.0.1:{PORT}').returncode, 0)
        reason = self.route()['unavailable']
        for part in ('HTTPS certificates are not enabled', 'already serves something else',
                     f'owner port {PORT} is recorded for the viewer of yard other', f'owner port {PORT} is in use'):
            self.assertIn(part, reason)

    def test_foreground_serve_session_is_foreign(self):
        self.update(lambda s: s['tailscale']['serve'].update(Foreground={'session': {
            'Web': {f'{DOMAIN}:{PORT}': HANDLER}}}))
        self.assertEqual(self.hook('--yes').returncode, 0)
        self.assertIn('already serves something else', self.route()['unavailable'])
        self.assertEqual(self.sudo_calls(), [])

    def test_vm_yard_serves_each_connection_over_the_yard_ssh_alias(self):
        self.assertEqual(self.hook('--check', kind='vm').returncode, 1)
        result = self.hook('--yes', kind='vm')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.route(), dict(version=1, url=f'https://{DOMAIN}:{PORT}/'))
        self.assertEqual(self.published(), (None, None, HANDLER))
        self.assertEqual(self.record(), dict(version=1, instance='subyard/yard-demo', port=PORT, units=[SOCKET, SERVICE]))
        files = self.unit_files()
        self.assertEqual(sorted(files), sorted([SOCKET, SERVICE]))
        self.assertTrue(files[SOCKET].startswith(IDENTITY) and files[SERVICE].startswith(IDENTITY))
        for line in (f'ListenStream=127.0.0.1:{PORT}', 'Accept=yes', 'WantedBy=sockets.target'):
            self.assertIn(line + '\n', files[SOCKET])
        user = subprocess.check_output(['id', '-un'], text=True).strip()
        self.assertIn(f'User={user}\n', files[SERVICE])
        self.assertIn(f'ExecStart={self.bin}/ssh -F {self.root}/.ssh/subyard-demo.config -o BatchMode=yes '
                      '-o ControlPath=none -W 127.0.0.1:8766 yard-demo-alias\n', files[SERVICE])
        self.assertIn('StandardInput=socket\n', files[SERVICE])
        self.assertEqual(self.log(), [
            'systemctl daemon-reload', f'systemctl enable {SOCKET}', f'systemctl restart {SOCKET}',
            f'serve --bg --https={PORT} {TARGET}'])
        # Converged: checks read without elevation and a repeated init changes nothing.
        elevated = len(self.sudo_calls())
        self.assertEqual(self.hook('--check', kind='vm', sudo_fails=True).returncode, 0)
        self.assertEqual(len(self.sudo_calls()), elevated)
        self.assertEqual(self.hook('--yes', kind='vm').returncode, 0)
        self.assertEqual(len(self.log()), 4)
        # A stopped socket is drift that init repairs.
        self.update(lambda s: s['units'][SOCKET].update(active=False))
        self.assertEqual(self.hook('--check', kind='vm').returncode, 1)
        self.assertEqual(self.hook('--yes', kind='vm').returncode, 0)
        self.assertEqual(self.hook('--check', kind='vm').returncode, 0)

    def test_vm_units_go_with_the_route(self):
        self.assertEqual(self.hook('--yes', kind='vm').returncode, 0)
        self.update(lambda s: s['tailscale']['status'].update(CertDomains=[]))
        self.assertEqual(self.hook('--yes', kind='vm').returncode, 0)
        self.assertIn('HTTPS certificates are not enabled', self.route()['unavailable'])
        self.assertEqual(self.unit_files(), {})
        self.assertEqual(self.published(), (None, None, None))
        self.assertIsNone(self.record())
        self.assertIn(f'systemctl disable --now {SOCKET}', self.log())
        self.assertIn('systemctl stop subyard-emu-web-demo@*.service', self.log())
        self.assertEqual(self.hook('--check', kind='vm').returncode, 0)

    def test_vm_route_leaves_foreign_units_and_listeners_alone(self):
        foreign = '# another service\n[Socket]\nListenStream=127.0.0.1:1\n'
        (self.units / SOCKET).write_text(foreign)
        self.assertEqual(self.hook('--yes', kind='vm').returncode, 0)
        self.assertIn(f'owner unit {self.units}/{SOCKET} belongs to something else', self.route()['unavailable'])
        self.assertEqual(self.unit_files(), {SOCKET: foreign})
        self.assertEqual(self.hook('--remove', kind='vm').returncode, 0)
        self.assertEqual(self.unit_files(), {SOCKET: foreign})
        # Even units marked for this yard are not its own without its record.
        (self.units / SOCKET).write_text(IDENTITY)
        self.assertEqual(self.hook('--yes', kind='vm').returncode, 0)
        self.assertIn('belongs to something else', self.route()['unavailable'])
        (self.units / SOCKET).unlink()
        self.assertEqual(self.hook('--yes', kind='vm', listeners=f'127.0.0.1:{PORT}').returncode, 0)
        self.assertIn(f'owner port {PORT} is in use', self.route()['unavailable'])
        self.assertEqual(self.unit_files(), {})
        # Its own active socket never makes the port busy while its unit files change.
        self.assertEqual(self.hook('--yes', kind='vm').returncode, 0)
        (self.units / SERVICE).write_text((self.units / SERVICE).read_text().replace('BatchMode', 'Batch'))
        self.assertEqual(self.hook('--yes', kind='vm', listeners=f'127.0.0.1:{PORT}').returncode, 0)
        self.assertIn('url', self.route())
        self.assertIn('BatchMode', (self.units / SERVICE).read_text())
        # An inactive socket of this yard does not explain another listener on the port.
        self.update(lambda s: s['units'][SOCKET].update(active=False))
        result = self.hook('--yes', kind='vm', listeners=f'127.0.0.1:{PORT}')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn(f'owner port {PORT} is in use', self.route()['unavailable'])
        self.assertEqual(self.unit_files(), {})
        self.assertIsNone(self.record())

    def test_vm_route_without_a_usable_ssh_alias_is_unavailable(self):
        result = self.hook('--yes', kind='vm', SSH_HOST='bad alias')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('the yard has no usable SSH alias', self.route()['unavailable'])
        self.assertEqual(self.unit_files(), {})

    # --- Ownership contract: only the record makes owner state this yard's.

    def test_a_recorded_unit_without_this_yards_mark_refuses_every_mode(self):
        self.assertEqual(self.hook('--yes', kind='vm').returncode, 0)
        (self.units / SERVICE).write_text('# another service\n[Service]\nExecStart=/bin/true\n')
        before, elevated = self.snapshot(), len(self.sudo_calls())
        for mode, selected in (('--check', '1'), ('--yes', '1'), ('--remove', '1'), ('--yes', '0'), ('--check', '0')):
            with self.subTest(mode=mode, selected=selected):
                result = self.hook(mode, kind='vm', selected=selected)
                self.assertEqual(result.returncode, 2)
                self.assertIn(f'refusing to remove unmanaged owner unit {self.units}/{SERVICE}', result.stderr)
                self.assertEqual(self.snapshot(), before)
        self.assertEqual(len(self.sudo_calls()), elevated)

    def test_an_unrecorded_handler_on_the_viewer_port_is_never_this_yards(self):
        for power in ('RUNNING', ''):
            with self.subTest(power=power):
                self.update(lambda s, power=power: s.update(power=power, log=[]))
                self.update(lambda s: s['tailscale'].update(serve={'Web': {f'{DOMAIN}:{PORT}': HANDLER}}))
                for kind in ('container', 'vm'):
                    result = self.hook('--remove', kind=kind, SSH_PORT='2222')
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(self.published()[2], HANDLER)
                    self.assertEqual(self.log(), [])
        self.update(lambda s: s.update(power='RUNNING'))
        for kind in ('container', 'vm'):
            self.assertEqual(self.hook('--yes', kind=kind).returncode, 0)
            self.assertIn('already serves something else', self.route()['unavailable'])
            self.assertEqual(self.published()[2], HANDLER)
            self.assertIsNone(self.record())
        self.assertEqual(self.sudo_calls(), [])

    def test_two_records_of_one_port_refuse_in_every_mode(self):
        self.assertEqual(self.hook('--yes').returncode, 0)
        self.write_record('other', 'subyard/yard-other', PORT)
        before = self.snapshot()
        for mode, selected in (('--check', '1'), ('--yes', '1'), ('--remove', '1'), ('--yes', '0')):
            with self.subTest(mode=mode, selected=selected):
                result = self.hook(mode, selected=selected)
                self.assertEqual(result.returncode, 2)
                self.assertIn(f'owner viewer port {PORT} is also recorded by yard other', result.stderr)
                self.assertEqual(self.snapshot(), before)

    def test_a_legacy_marker_migrates_unless_another_record_holds_its_port(self):
        legacy = {'user.subyard.emu_web': f'v1:{PORT}'}
        device = dict(type='proxy', bind='host', listen=f'tcp:127.0.0.1:{PORT}', connect='tcp:127.0.0.1:8766')
        # Another yard's record holds the port: the marker is not this yard's record.
        self.write_record('other', 'subyard/yard-other', PORT)
        self.update(lambda s: s.update(config=dict(legacy)))
        self.update(lambda s: s['tailscale'].update(serve={'Web': {f'{DOMAIN}:{PORT}': HANDLER}}))
        self.assertEqual(self.hook('--remove').returncode, 0)
        self.assertEqual(self.hook('--yes').returncode, 0)
        self.assertIn('recorded for the viewer of yard other', self.route()['unavailable'])
        self.assertEqual(self.published(), (None, None, HANDLER))
        self.assertNotIn(f'serve --https={PORT} off', self.log())
        (self.records / 'other.json').unlink()
        # A container yard's marker becomes its record and keeps the published route.
        self.update(lambda s: s.update(config=dict(legacy), devices={'subyard-emu-web': device}, log=[]))
        self.assertEqual(self.hook('--check').returncode, 1)
        self.assertEqual(self.hook('--yes').returncode, 0)
        self.assertEqual(self.record(), dict(version=1, instance='subyard/yard-demo', port=PORT, units=[]))
        self.assertEqual(self.published(), (device, None, HANDLER))
        self.assertEqual(self.log(), ['marker-unset'])
        self.assertEqual(self.hook('--check').returncode, 0)
        # A VM yard's port-named units are withdrawn and replaced by the yard's.
        (self.records / 'demo.json').unlink()
        for name in (LEGACY_SOCKET, LEGACY_SERVICE):
            (self.units / name).write_text(IDENTITY + '[Unit]\n')
        self.update(lambda s: s.update(config=dict(legacy), devices={}, log=[], units={
            LEGACY_SOCKET: dict(enabled=True, active=True, listen=str(PORT))}))
        result = self.hook('--yes', kind='vm')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(sorted(self.unit_files()), sorted([SOCKET, SERVICE]))
        self.assertEqual(self.record()['units'], [SOCKET, SERVICE])
        log = self.log()
        self.assertLess(log.index(f'serve --https={PORT} off'), log.index(f'systemctl disable --now {LEGACY_SOCKET}'))
        self.assertEqual(log[-1], f'serve --bg --https={PORT} {TARGET}')
        self.assertEqual(self.hook('--check', kind='vm').returncode, 0)
        # Teardown withdraws a marker's route, which the instance deletion then takes with it.
        (self.records / 'demo.json').unlink()
        self.update(lambda s: s.update(config=dict(legacy)))
        self.assertEqual(self.hook('--remove').returncode, 0)
        self.assertIsNone(self.published()[2])

    def test_a_socket_that_does_not_stop_keeps_its_files_and_record(self):
        self.assertEqual(self.hook('--yes', kind='vm').returncode, 0)
        self.update(lambda s: s['units'][SOCKET].update(stuck=True))
        self.update(lambda s: s['tailscale']['status'].update(CertDomains=[]))
        for mode in ('--yes', '--remove'):
            with self.subTest(mode=mode):
                result = self.hook(mode, kind='vm')
                self.assertEqual(result.returncode, 2)
                self.assertIn(f'could not stop the owner viewer socket {SOCKET}', result.stderr)
                self.assertIsNone(self.published()[2])  # the handler went first
                self.assertEqual(sorted(self.unit_files()), sorted([SERVICE, SOCKET]))
                self.assertIsNotNone(self.record())
        self.update(lambda s: s['units'][SOCKET].update(stuck=False))
        self.assertEqual(self.hook('--yes', kind='vm').returncode, 0)
        self.assertEqual(self.unit_files(), {})
        self.assertIsNone(self.record())

    def test_a_gone_yard_is_cleaned_only_by_its_own_teardown(self):
        for gone in ('instance', 'project'):
            with self.subTest(gone=gone):
                self.update(lambda s: s.update(power='RUNNING', project_gone=False))
                self.assertEqual(self.hook('--yes', kind='vm').returncode, 0)
                self.update(lambda s, gone=gone: s.update(power='') if gone == 'instance' else s.update(project_gone=True))
                result = self.hook('--remove', kind='vm')
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(self.unit_files(), {})
                self.assertIsNone(self.record())
                self.assertIsNone(self.published()[2])
        # An unreadable instance is a refusal, not an absent one.
        self.update(lambda s: s.update(project_gone=False, power='RUNNING'))
        self.assertEqual(self.hook('--yes', kind='vm').returncode, 0)
        self.update(lambda s: s.update(project_gone=True, project_list='fail'))
        result = self.hook('--remove', kind='vm')
        self.assertEqual(result.returncode, 2)
        self.assertIn('cannot read the yard instance subyard/yard-demo', result.stderr)
        self.assertIsNotNone(self.record())
        self.update(lambda s: s.update(project_gone=False, project_list=None))
        self.assertEqual(self.hook('--remove', kind='vm').returncode, 0)
        # Another gone yard's record and units stay; on this yard's port they name that yard.
        other_units = {'subyard-emu-web-old.socket': '# subyard-emu-web v1 subyard/yard-old\n'}
        for name, text in other_units.items():
            (self.units / name).write_text(text)
        self.write_record('old', 'subyard/yard-old', 40001, other_units)
        self.assertEqual(self.hook('--yes', kind='vm').returncode, 0)
        self.assertIn('url', self.route())
        self.assertIn('subyard-emu-web-old.socket', self.unit_files())
        self.assertEqual(self.record('old')['port'], 40001)
        self.assertEqual(self.hook('--yes', kind='vm', ANDROID_WEB_HOST_PORT='40001').returncode, 0)
        self.assertIn('owner port 40001 is recorded for the viewer of yard old', self.route()['unavailable'])
        self.assertIn('subyard-emu-web-old.socket', self.unit_files())
        self.assertEqual(self.record('old')['port'], 40001)

    def test_refusals_are_collected_before_any_change(self):
        self.records.mkdir(parents=True)
        (self.records / 'demo.json').write_text('{"version": 2}')
        (self.records / 'broken.json').write_text('not json')
        self.update(lambda s: s.update(config={'user.subyard.emu_web': 'v2:1'},
                                       devices={'subyard-emu-web': dict(type='proxy')}))
        before = self.snapshot()
        for mode in ('--check', '--yes'):
            with self.subTest(mode=mode):
                result = self.hook(mode, kind='vm')
                self.assertEqual(result.returncode, 2)
                message = result.stderr
                parts = [f'invalid owner viewer record {self.records}/demo.json',
                         f'invalid owner viewer record {self.records}/broken.json',
                         'invalid viewer route ownership marker', 'refusing to replace a foreign subyard-emu-web device']
                positions = [message.index(part) for part in parts]
                self.assertEqual(positions, sorted(positions))
                self.assertEqual(message.count('android: '), 1)
                self.assertEqual(self.snapshot(), before)
        self.assertEqual(self.sudo_calls(), [])
        self.assertEqual(self.log(), [])
        # A record of another instance is refused, not reused.
        self.write_record('demo', 'subyard/yard-before', PORT)
        (self.records / 'broken.json').unlink()
        self.update(lambda s: s.update(config={}, devices={}))
        result = self.hook('--remove')
        self.assertEqual(result.returncode, 2)
        self.assertIn('names another instance, subyard/yard-before', result.stderr)

    def test_the_serve_entry_goes_before_the_socket_and_device(self):
        def order(log, *later):
            off = log.index(f'serve --https={PORT} off')
            for entry in later:
                self.assertLess(off, log.index(entry))
        cases = (
            ('vm', dict(), '--remove', (f'systemctl disable --now {SOCKET}',)),
            ('container', dict(selected='0'), '--yes', ('device-remove',)),
            ('vm', dict(listeners=f'0.0.0.0:{PORT}'), '--yes', (f'systemctl disable --now {SOCKET}',)),
            ('container', dict(ANDROID_WEB_HOST_PORT='40000'), '--yes', ('device-remove',)),
        )
        for kind, options, mode, later in cases:
            with self.subTest(kind=kind, options=options):
                self.update(lambda s: s.update(devices={}, units={}))
                self.assertEqual(self.hook('--yes', kind=kind).returncode, 0)
                if 'listeners' in options:
                    # Another program took the port while the socket was down.
                    self.update(lambda s: s['units'][SOCKET].update(active=False))
                    self.update(lambda s: s['tailscale']['status'].update(CertDomains=[]))
                self.clear_log()
                result = self.hook(mode, kind=kind, **options)
                self.assertEqual(result.returncode, 0, result.stderr)
                order(self.log(), *later)
                self.update(lambda s: s['tailscale']['status'].update(CertDomains=[DOMAIN]))
                self.assertEqual(self.hook('--remove', kind=kind).returncode, 0)
        # A failed serve change keeps the socket and the record.
        self.update(lambda s: s.update(devices={}))
        result = self.hook('--yes', kind='vm')
        self.assertEqual(result.returncode, 0, result.stderr)
        result = self.hook('--remove', kind='vm', sudo_fails=True)
        self.assertEqual(result.returncode, 2)
        self.assertEqual(sorted(self.unit_files()), sorted([SOCKET, SERVICE]))
        self.assertTrue(self.read_state()['units'][SOCKET]['active'])
        self.assertIsNotNone(self.record())

    def test_an_active_socket_without_its_file_is_stopped(self):
        self.assertEqual(self.hook('--yes', kind='vm').returncode, 0)
        (self.units / SOCKET).unlink()
        self.update(lambda s: s['units'][SOCKET].update(stuck=True))
        result = self.hook('--remove', kind='vm')
        self.assertEqual(result.returncode, 2)
        self.assertIn(f'systemctl stop {SOCKET}', self.log())
        self.assertIsNotNone(self.record())
        self.update(lambda s: s['units'][SOCKET].update(stuck=False))
        result = self.hook('--remove', kind='vm')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(self.read_state()['units'][SOCKET]['active'])
        self.assertEqual(self.unit_files(), {})
        self.assertIsNone(self.record())

    def test_a_failed_install_after_the_record_is_finished_by_the_next_init(self):
        self.update(lambda s: s.update(enable_fails=True))
        result = self.hook('--yes', kind='vm')
        self.assertEqual(result.returncode, 2)
        self.assertIn('could not install the owner viewer units of yard demo', result.stderr)
        self.assertIsNotNone(self.record())
        self.assertFalse(any(entry.startswith('serve --bg') for entry in self.log()))
        self.update(lambda s: s.update(enable_fails=False))
        self.assertEqual(self.hook('--yes', kind='vm').returncode, 0)
        self.assertEqual(self.route(), dict(version=1, url=f'https://{DOMAIN}:{PORT}/'))
        self.assertEqual(self.hook('--check', kind='vm').returncode, 0)

    # --- Removal scope: teardown leaves the instance's own state to its deletion; disable and
    # rename keep the yard, so nothing of the route stays.

    def remove_profile(self, **options):
        return self.hook('--remove', SUBYARD_PROFILE_REMOVE_SCOPE='profile', **options)

    def assert_nothing_left(self):
        self.assertEqual(self.published(), (None, None, None))
        self.assertIsNone(self.route())
        self.assertEqual(sorted(self.records.glob('*.json')) if self.records.exists() else [], [])
        self.assertEqual(self.unit_files(), {})

    def test_disabling_the_profile_leaves_nothing_behind(self):
        for kind in ('container', 'vm'):
            with self.subTest(kind=kind):
                self.assertEqual(self.hook('--yes', kind=kind).returncode, 0)
                result = self.remove_profile(kind=kind, selected='0')
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assert_nothing_left()
                self.assertEqual(self.hook('--check', kind=kind, selected='0').returncode, 0)
                elevated, log = len(self.sudo_calls()), self.log()
                self.assertEqual(self.hook('--yes', kind=kind, selected='0').returncode, 0)
                self.assertEqual((len(self.sudo_calls()), self.log()), (elevated, log))
                result = self.hook('--yes', kind=kind)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(self.route(), dict(version=1, url=f'https://{DOMAIN}:{PORT}/'))
                self.assertEqual(self.remove_profile(kind=kind, selected='0').returncode, 0)

    def test_a_renamed_yard_starts_clean_and_a_rollback_republishes(self):
        for kind, target in (('container', 'renamed'), ('vm', 'renamed'), ('container', 'demo')):
            with self.subTest(kind=kind, target=target):
                self.assertEqual(self.hook('--yes', kind=kind).returncode, 0)
                # Rename keeps the selection.
                result = self.remove_profile(kind=kind, selected='1')
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assert_nothing_left()
                result = self.hook('--yes', kind=kind, SUBYARD_YARD=target)
                self.assertEqual(result.returncode, 0, result.stderr)
                units = [f'subyard-emu-web-{target}.socket', f'subyard-emu-web-{target}@.service'] if kind == 'vm' else []
                self.assertEqual(self.record(target), dict(version=1, instance='subyard/yard-demo', port=PORT, units=units))
                self.assertEqual(sorted(path.name for path in self.records.glob('*.json')), [f'{target}.json'])
                self.assertEqual(sorted(self.unit_files()), sorted(units))
                self.assertEqual(self.route(), dict(version=1, url=f'https://{DOMAIN}:{PORT}/'))
                self.assertEqual(self.hook('--check', kind=kind, SUBYARD_YARD=target).returncode, 0)
                self.assertEqual(self.remove_profile(kind=kind, SUBYARD_YARD=target).returncode, 0)
                self.assert_nothing_left()

    def test_an_unknown_removal_scope_refuses_with_every_other_refusal(self):
        self.assertEqual(self.hook('--yes').returncode, 0)
        (self.records / 'broken.json').write_text('not json')
        before, elevated = self.snapshot(), len(self.sudo_calls())
        for scope in (None, '', 'instance'):
            with self.subTest(scope=scope):
                result = self.hook('--remove', SUBYARD_PROFILE_REMOVE_SCOPE=scope)
                self.assertEqual(result.returncode, 2)
                self.assertIn("unknown profile removal scope", result.stderr)
                self.assertIn(f'invalid owner viewer record {self.records}/broken.json', result.stderr)
                self.assertEqual(result.stderr.count('android: '), 1)
                self.assertEqual(self.snapshot(), before)
        self.assertEqual(len(self.sudo_calls()), elevated)

    def test_a_failed_profile_removal_keeps_the_record_until_a_repeat_completes(self):
        for failure in ('sudo', 'device'):
            with self.subTest(failure=failure):
                self.assertEqual(self.hook('--yes').returncode, 0)
                if failure == 'device':
                    self.update(lambda s: s.update(device_remove_fails=True))
                result = self.remove_profile(sudo_fails=failure == 'sudo')
                self.assertEqual(result.returncode, 2)
                self.assertIsNotNone(self.record())
                self.assertIsNotNone(self.published()[0])
                self.update(lambda s: s.update(device_remove_fails=False))
                result = self.remove_profile()
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assert_nothing_left()
        # A route file left after the record went is removed by a repeat.
        self.assertEqual(self.hook('--yes').returncode, 0)
        (self.records / 'demo.json').unlink()
        self.update(lambda s: s.update(devices={}))
        self.assertIsNotNone(self.route())
        self.assertEqual(self.remove_profile().returncode, 0)
        self.assertIsNone(self.route())

    def test_an_unrecorded_device_is_adopted_only_in_its_exact_shape(self):
        expected = dict(type='proxy', bind='host', listen=f'tcp:127.0.0.1:{PORT}', connect='tcp:127.0.0.1:8766')
        self.update(lambda s: s.update(devices={'subyard-emu-web': dict(expected)}))
        before = self.snapshot()
        result = self.remove_profile()
        self.assertEqual(result.returncode, 2)
        self.assertIn('refusing to replace a foreign subyard-emu-web device', result.stderr)
        self.assertEqual(self.snapshot(), before)
        # Teardown leaves the device to the instance deletion.
        self.assertEqual(self.hook('--remove').returncode, 0)
        self.assertEqual(self.snapshot(), before)
        self.assertEqual(self.hook('--check').returncode, 1)
        # An aborted teardown's device: init adopts it, recording it before any change.
        result = self.hook('--yes')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.record(), dict(version=1, instance='subyard/yard-demo', port=PORT, units=[]))
        self.assertEqual(self.published(), (expected, None, HANDLER))
        self.assertEqual(self.log(), [f'serve --bg --https={PORT} {TARGET}'])
        self.assertEqual(self.hook('--check').returncode, 0)
        # Without a route, an adopted device goes and nothing is recorded.
        self.assertEqual(self.remove_profile().returncode, 0)
        self.update(lambda s: s.update(devices={'subyard-emu-web': dict(expected)}))
        self.update(lambda s: s['tailscale']['status'].update(CertDomains=[]))
        self.assertEqual(self.hook('--yes').returncode, 0)
        self.assertIn('HTTPS certificates are not enabled', self.route()['unavailable'])
        self.assertEqual(self.published(), (None, None, None))
        self.assertIsNone(self.record())
        # Any other shape stays foreign.
        self.update(lambda s: s['tailscale']['status'].update(CertDomains=[DOMAIN]))
        self.update(lambda s: s.update(devices={'subyard-emu-web': dict(expected, listen='tcp:127.0.0.1:40000')}))
        before = self.snapshot()
        result = self.hook('--yes')
        self.assertEqual(result.returncode, 2)
        self.assertIn('refusing to replace a foreign subyard-emu-web device', result.stderr)
        self.assertEqual(self.snapshot(), before)

    def test_profile_removal_of_a_stopped_yard_and_of_a_legacy_marker(self):
        self.assertEqual(self.hook('--yes').returncode, 0)
        self.update(lambda s: s.update(power='STOPPED'))
        result = self.remove_profile(selected='0')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.published(), (None, None, None))
        self.assertIsNone(self.record())
        # The guest is not running, so its route file waits for the next init of the started yard.
        self.assertIsNotNone(self.route())
        self.assertEqual(self.hook('--check', selected='0').returncode, 0)
        self.update(lambda s: s.update(power='RUNNING'))
        self.assertEqual(self.hook('--check', selected='0').returncode, 1)
        self.assertEqual(self.hook('--yes', selected='0').returncode, 0)
        self.assert_nothing_left()
        # A route an earlier build marked on the instance is withdrawn like a record.
        self.update(lambda s: s.update(config={'user.subyard.emu_web': f'v1:{PORT}'}, devices={'subyard-emu-web': dict(
            type='proxy', bind='host', listen=f'tcp:127.0.0.1:{PORT}', connect='tcp:127.0.0.1:8766')}))
        self.update(lambda s: s['tailscale'].update(serve={'Web': {f'{DOMAIN}:{PORT}': HANDLER}}))
        result = self.remove_profile()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assert_nothing_left()


if __name__ == '__main__':
    unittest.main()
