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
# Other yards: {"project/instance": {"power": ..., "config": {...}}}; any other name is absent.
# A project exists when this yard or another uses it, or state lists it; reads of others fail.
others = state.get('others', {})
projects = {'subyard', *(key.split('/')[0] for key in others), *state.get('projects', [])}
def other(name):
    return others.get(f'{project}/{name}')
if args[:2] == ['project', 'list']:
    if state.get('project_list') == 'fail':
        sys.exit('Error: cannot reach the daemon')
    print(json.dumps([dict(name=name) for name in sorted(projects)]))
elif args[:1] == ['list'] and project not in projects:
    sys.exit('Error: Project not found')
elif args[:1] == ['query'] and args[1].startswith('/1.0/instances?'):
    if state.get('instances_query') == 'fail':
        sys.exit('Error: cannot reach the daemon')
    rows = [dict(name=key.split('/')[1], project=key.split('/')[0], config=value['config'])
            for key, value in others.items()]
    if state['power']:
        rows.append(dict(name='yard-demo', project='subyard', config=state['config']))
    print(json.dumps(rows))
elif args[:1] == ['list']:
    if other(args[1]) is not None:
        print(f"{args[1]},{other(args[1])['power']}")
    elif args[1] == 'yard-demo' and project == 'subyard' and state['power']:
        print(f"{args[1]},{state['power']}")
elif args[:2] == ['config', 'get'] and args[2] != 'yard-demo':
    if other(args[2]) is None:
        sys.exit('Error: Instance not found')
    print(other(args[2])['config'].get(args[3], ''))
elif args[:4] == ['config', 'device', 'get', args[3] if len(args) > 3 else '']:
    name, key = args[4], args[5]
    if name == 'ssh':
        print('tcp:127.0.0.1:2222')
    elif name in state['devices']:
        print(state['devices'][name].get(key, ''))
    else:
        sys.exit(1)
elif args[:2] == ['config', 'get']:
    print(state['config'].get(args[3], ''))
elif args[:2] == ['config', 'set']:
    state['config'][args[3]] = args[4]; save()
elif args[:2] == ['config', 'unset']:
    state['config'].pop(args[3], None); save()
elif args[:1] == ['query']:
    print(json.dumps(dict(devices=state['devices'])))
elif args[:3] == ['config', 'device', 'add']:
    state['devices'][args[4]] = dict([item.split('=', 1) for item in args[6:]], type=args[5]); save()
    state['log'].append('device-add'); save()
elif args[:3] == ['config', 'device', 'remove']:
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
import json, os, sys
path = os.environ['FAKE_STATE']
state = json.load(open(path))
args = [a for a in sys.argv[1:] if a not in ('--quiet', '--now')]
units = state.setdefault('units', {})
if args[0] in ('is-enabled', 'is-active'):
    sys.exit(0 if units.get(args[1], {}).get('enabled' if args[0] == 'is-enabled' else 'active') else 1)
if os.environ.get('FAKE_ROOT') != '1':
    sys.exit('systemctl change without root: ' + ' '.join(sys.argv[1:]))
state['log'].append('systemctl ' + ' '.join(sys.argv[1:]))
if args[0] == 'enable':
    units.setdefault(args[1], {})['enabled'] = True
elif args[0] == 'restart':
    units.setdefault(args[1], {})['active'] = True
elif args[0] == 'disable':
    if units.get(args[1], {}).get('stuck'):
        sys.exit('Failed to stop ' + args[1])
    units[args[1]] = dict(enabled=False, active=False)
elif args[0] != 'daemon-reload':
    sys.exit('unexpected systemctl call: ' + ' '.join(sys.argv[1:]))
json.dump(state, open(path, 'w'))
'''
SOCKET, SERVICE = f'subyard-emu-web-{PORT}.socket', f'subyard-emu-web-{PORT}@.service'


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
        for name, body in (('incus', FAKE_INCUS), ('tailscale', FAKE_TAILSCALE), ('systemctl', FAKE_SYSTEMCTL),
                           ('ssh', '#!/bin/sh\nexit 0\n'),
                           ('sudo', '#!/bin/sh\necho "$*" >> "$FAKE_SUDO_LOG"\n'
                                    '[ -z "${FAKE_SUDO_FAIL:-}" ] || { echo "a password is required" >&2; exit 1; }\n'
                                    '[ "$1" = -- ] && shift\nFAKE_ROOT=1 exec "$@"\n'),
                           ('ss', '#!/bin/sh\nfor l in ${FAKE_LISTENERS:-}; do echo "LISTEN 0 4096 $l 0.0.0.0:*"; done\n')):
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
        path = [str(self.bin), '/usr/bin', '/bin']
        if not tailscale:
            (self.bin / 'tailscale').unlink(missing_ok=True)
        environment = dict(
            PATH=':'.join(path), HOME=str(self.root), FAKE_STATE=str(self.state), FAKE_LISTENERS=listeners,
            FAKE_SUDO_LOG=str(self.root / 'sudo.log'), FAKE_SUDO_FAIL='1' if sudo_fails else '', **settings,
            SUBYARD_ENGINE_CONTEXT='1', SUBYARD_ENGINE_CONTEXT_SCHEMA='1', SUBYARD_PROFILE_SELECTED=selected,
            YARD_KIND=kind, YARD_INSTANCE_NAME='yard-demo', INCUS_PROJECT='subyard', DEV_USER='dev', DEV_UID='1000',
            DEV_SUDO='no', YARD_NAME='demo',
            SUBYARD_ANDROID_SYSTEMD_DIR=str(self.units), **{name: '' for name in (
                'SUBYARD_OPERATOR_HOME', 'SUBYARD_CONFIG_DIR', 'SUBYARD_CONFIG_HOME', 'SUBYARD_HOME', 'STORAGE_PATH',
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

    def test_publishes_https_route_once_and_check_converges(self):
        self.assertEqual(self.hook('--check').returncode, 1)
        result = self.hook('--yes')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.route(), dict(version=1, url=f'https://{DOMAIN}:{PORT}/'))
        device, marker, handler = self.published()
        self.assertEqual(device, dict(type='proxy', bind='host', listen=f'tcp:127.0.0.1:{PORT}',
                                      connect='tcp:127.0.0.1:8766'))
        self.assertEqual(marker, f'v1:{PORT}')
        self.assertEqual(handler, {'Handlers': {'/': {'Proxy': TARGET}}})
        self.assertEqual(self.hook('--check').returncode, 0)
        self.assertEqual(self.hook('--yes').returncode, 0)
        self.assertEqual(self.read_state()['log'], ['device-add', f'serve --bg --https={PORT} {TARGET}'])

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
                device, marker, _handler = self.published()
                self.assertIsNone(device)
                self.assertIsNone(marker)
        # HTTPS disabled: the serve entry was still readable and was withdrawn; logged out: nothing left.
        self.assertIn(f'serve --https={PORT} off', self.read_state()['log'])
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
        self.assertEqual(self.read_state()['log'], [])

    def test_foreign_device_is_refused(self):
        self.update(lambda s: s['devices'].update({'subyard-emu-web': dict(type='proxy', listen='tcp:0.0.0.0:1')}))
        result = self.hook('--yes')
        self.assertEqual(result.returncode, 2)
        self.assertIn('foreign subyard-emu-web device', result.stderr)

    def test_deselected_yards_withdraw_everything(self):
        for kind, selected in (('vm', '0'), ('container', '0')):
            with self.subTest(kind=kind, selected=selected):
                self.assertEqual(self.hook('--yes').returncode, 0)
                result = self.hook('--yes', kind=kind, selected=selected)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIsNone(self.route())
                self.assertEqual(self.published(), (None, None, None))
                self.assertEqual(self.hook('--check', kind=kind, selected=selected).returncode, 0)

    def test_teardown_removal_withdraws_only_the_owner_serve_entry(self):
        # The confirmed teardown plan binds the instance's config and devices; they go with it.
        for power in ('RUNNING', 'STOPPED'):
            with self.subTest(power=power):
                self.update(lambda s: s.update(power='RUNNING'))
                self.assertEqual(self.hook('--yes').returncode, 0)
                self.update(lambda s, power=power: s.update(power=power, log=[]))
                result = self.hook('--remove')
                self.assertEqual(result.returncode, 0, result.stderr)
                device, marker, handler = self.published()
                self.assertIsNotNone(device)
                self.assertEqual(marker, f'v1:{PORT}')
                self.assertIsNone(handler)
                self.assertEqual(self.read_state()['log'], [f'serve --https={PORT} off'])
                self.assertEqual(self.hook('--remove').returncode, 0)
                self.assertEqual(self.read_state()['log'], [f'serve --https={PORT} off'])

    def test_stopped_yard_is_left_for_the_next_init(self):
        self.update(lambda s: s.update(power='STOPPED'))
        self.assertEqual(self.hook('--yes').returncode, 0)
        self.assertEqual(self.hook('--check').returncode, 0)
        self.assertEqual(self.read_state()['log'], [])

    def sudo_calls(self):
        log = self.root / 'sudo.log'
        return log.read_text().splitlines() if log.exists() else []

    def test_checks_never_use_sudo_and_skip_tailscale_for_other_yards(self):
        # Yards without this route read nothing from Tailscale and never ask for sudo.
        for kind, selected in (('vm', '0'), ('container', '0')):
            with self.subTest(kind=kind, selected=selected):
                self.assertEqual(self.hook('--check', kind=kind, selected=selected).returncode, 0)
                self.assertEqual(self.hook('--yes', kind=kind, selected=selected).returncode, 0)
        self.assertEqual(self.hook('--check', tailscale=False).returncode, 1)
        self.assertEqual(self.read_state().get('reads', 0), 0)
        self.assertEqual(self.sudo_calls(), [])
        # A published route is checked without sudo.
        self.assertEqual(self.hook('--yes').returncode, 0)
        published = len(self.sudo_calls())
        self.assertEqual(self.hook('--check', sudo_fails=True).returncode, 0)
        self.assertEqual(len(self.sudo_calls()), published)

    def test_failed_sudo_keeps_the_marker_until_the_serve_entry_is_gone(self):
        self.assertEqual(self.hook('--yes').returncode, 0)
        self.update(lambda s: s['tailscale']['status'].update(CertDomains=[]))
        for mode in ('--yes', '--remove'):
            with self.subTest(mode=mode):
                result = self.hook(mode, sudo_fails=True)
                self.assertEqual(result.returncode, 2)
                self.assertIn(f'could not withdraw owner Tailscale HTTPS port {PORT}', result.stderr)
                device, marker, handler = self.published()
                self.assertEqual((marker, handler), (f'v1:{PORT}', {'Handlers': {'/': {'Proxy': TARGET}}}))
                self.assertIsNotNone(device)
        self.assertEqual(self.hook('--check', sudo_fails=True).returncode, 1)
        result = self.hook('--yes', sudo_fails=True, selected='0')
        self.assertEqual(result.returncode, 2)
        self.assertEqual(self.published()[1], f'v1:{PORT}')

    def test_unreadable_serve_settings_fail_instead_of_looking_empty(self):
        self.assertEqual(self.hook('--yes').returncode, 0)
        self.update(lambda s: s['tailscale'].update(serve_read='fail'))
        for mode, selected in (('--check', '1'), ('--yes', '1'), ('--remove', '1'), ('--yes', '0')):
            with self.subTest(mode=mode, selected=selected):
                result = self.hook(mode, selected=selected)
                self.assertEqual(result.returncode, 2, result.stderr)
                self.assertIn('cannot read the owner Tailscale serve settings', result.stderr)
                self.assertIn('repeat the teardown' if mode == '--remove' else 'repeat yard init', result.stderr)
                self.assertEqual(self.published()[1], f'v1:{PORT}')
        # Nothing recorded as this yard's: teardown has nothing known to withdraw.
        self.update(lambda s: s.update(devices={}, config={}))
        self.assertEqual(self.hook('--remove').returncode, 0)
        self.assertEqual(self.hook('--yes', selected='0').returncode, 0)

    def test_teardown_without_marker_or_instance_withdraws_the_derived_port(self):
        for case in ('marker', 'instance'):
            with self.subTest(case=case):
                self.update(lambda s: s.update(power='RUNNING'))
                self.assertEqual(self.hook('--yes').returncode, 0)
                if case == 'marker':
                    self.update(lambda s: s.update(devices={}, config={}))
                    result = self.hook('--remove')
                else:
                    self.update(lambda s: s.update(power=''))
                    result = self.hook('--remove', SSH_PORT='2222')
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIsNone(self.published()[2])

    def test_teardown_of_a_yard_without_the_route_leaves_owner_entries_alone(self):
        # The operator's own serve entry on the derived port, even with the same target.
        entry = {'Handlers': {'/': {'Proxy': TARGET}}}
        for power in ('RUNNING', ''):
            for kind, selected in (('container', '0'), ('vm', '0')):
                with self.subTest(power=power, kind=kind, selected=selected):
                    self.update(lambda s, power=power: s.update(power=power, devices={}, config={}))
                    self.update(lambda s: s['tailscale'].update(serve={'Web': {f'{DOMAIN}:{PORT}': entry}}))
                    result = self.hook('--remove', kind=kind, selected=selected, SSH_PORT='2222')
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(self.published()[2], entry)
        self.assertEqual(self.sudo_calls(), [])
        self.assertEqual(self.read_state().get('reads', 0), 0)

    def test_viewer_port_setting_is_used(self):
        self.assertEqual(self.hook('--yes', ANDROID_WEB_HOST_PORT='40000').returncode, 0)
        self.assertEqual(self.route(), dict(version=1, url=f'https://{DOMAIN}:40000/'))
        self.assertIsNone(self.published()[2])  # nothing on the derived port
        self.assertEqual(self.read_state()['config']['user.subyard.emu_web'], 'v1:40000')
        # Moving the port withdraws the earlier entry.
        self.assertEqual(self.hook('--yes').returncode, 0)
        self.assertNotIn(f'{DOMAIN}:40000', self.read_state()['tailscale']['serve'].get('Web', {}))
        self.assertEqual(self.published()[1], f'v1:{PORT}')

    def test_stopped_deselected_yard_reports_drift_and_withdraws(self):
        self.assertEqual(self.hook('--yes').returncode, 0)
        self.update(lambda s: s.update(power='STOPPED'))
        self.assertEqual(self.hook('--check', selected='0').returncode, 1)
        self.assertEqual(self.hook('--yes', selected='0').returncode, 0)
        self.assertEqual(self.published(), (None, None, None))
        self.assertEqual(self.hook('--check', selected='0').returncode, 0)

    def test_every_independent_reason_is_recorded(self):
        self.update(lambda s: s['tailscale']['status'].update(CertDomains=[]))
        self.update(lambda s: s['tailscale']['serve'].update(TCP={str(PORT): {'TCPForward': '127.0.0.1:22'}}))
        self.assertEqual(self.hook('--yes', listeners=f'127.0.0.1:{PORT}').returncode, 0)
        reason = self.route()['unavailable']
        for part in ('HTTPS certificates are not enabled', 'already serves something else', f'owner port {PORT} is in use'):
            self.assertIn(part, reason)

    def test_foreground_serve_session_is_foreign(self):
        self.update(lambda s: s['tailscale']['serve'].update(Foreground={'session': {
            'Web': {f'{DOMAIN}:{PORT}': {'Handlers': {'/': {'Proxy': TARGET}}}}}}))
        self.assertEqual(self.hook('--yes').returncode, 0)
        self.assertIn('already serves something else', self.route()['unavailable'])
        self.assertEqual(self.sudo_calls(), [])

    def unit_files(self):
        return {path.name: path.read_text() for path in sorted(self.units.iterdir())}

    def test_vm_yard_serves_each_connection_over_the_yard_ssh_alias(self):
        self.assertEqual(self.hook('--check', kind='vm').returncode, 1)
        result = self.hook('--yes', kind='vm')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.route(), dict(version=1, url=f'https://{DOMAIN}:{PORT}/'))
        self.assertEqual(self.published(), (None, f'v1:{PORT}', {'Handlers': {'/': {'Proxy': TARGET}}}))
        files = self.unit_files()
        self.assertEqual(sorted(files), [SOCKET, SERVICE])
        identity = '# subyard-emu-web v1 subyard/yard-demo\n'
        self.assertTrue(files[SOCKET].startswith(identity) and files[SERVICE].startswith(identity))
        for line in (f'ListenStream=127.0.0.1:{PORT}', 'Accept=yes', 'WantedBy=sockets.target'):
            self.assertIn(line + '\n', files[SOCKET])
        user = subprocess.check_output(['id', '-un'], text=True).strip()
        self.assertIn(f'User={user}\n', files[SERVICE])
        self.assertIn(f'ExecStart={self.bin}/ssh -F {self.root}/.ssh/subyard-demo.config -o BatchMode=yes '
                      '-o ControlPath=none -W 127.0.0.1:8766 yard-demo-alias\n', files[SERVICE])
        self.assertIn('StandardInput=socket\n', files[SERVICE])
        self.assertEqual(self.read_state()['log'], [
            'systemctl daemon-reload', f'systemctl enable {SOCKET}', f'systemctl restart {SOCKET}',
            f'serve --bg --https={PORT} {TARGET}'])
        # Converged: checks read without elevation and a repeated init changes nothing.
        elevated = len(self.sudo_calls())
        self.assertEqual(self.hook('--check', kind='vm', sudo_fails=True).returncode, 0)
        self.assertEqual(len(self.sudo_calls()), elevated)
        self.assertEqual(self.hook('--yes', kind='vm').returncode, 0)
        self.assertEqual(len(self.read_state()['log']), 4)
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
        self.assertIn(f'systemctl disable --now {SOCKET}', self.read_state()['log'])
        self.assertEqual(self.hook('--check', kind='vm').returncode, 0)
        # Teardown withdraws the serve entry and the units, with or without the instance.
        self.update(lambda s: s['tailscale']['status'].update(CertDomains=[DOMAIN]))
        for power in ('RUNNING', ''):
            with self.subTest(power=power):
                self.update(lambda s: s.update(power='RUNNING', devices={}, config={}))
                self.assertEqual(self.hook('--yes', kind='vm').returncode, 0)
                self.assertEqual(len(self.unit_files()), 2)
                self.update(lambda s, power=power: s.update(power=power))
                result = self.hook('--remove', kind='vm', SSH_PORT='2222')
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(self.unit_files(), {})
                self.assertIsNone(self.published()[2])

    def test_vm_route_leaves_foreign_units_and_listeners_alone(self):
        foreign = '# another service\n[Socket]\nListenStream=127.0.0.1:1\n'
        (self.units / SOCKET).write_text(foreign)
        self.assertEqual(self.hook('--yes', kind='vm').returncode, 0)
        self.assertIn(f'owner viewer units for port {PORT} belong to something else', self.route()['unavailable'])
        self.assertEqual(self.unit_files(), {SOCKET: foreign})
        self.assertEqual(self.hook('--remove', kind='vm').returncode, 0)
        self.assertEqual(self.unit_files(), {SOCKET: foreign})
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
        self.assertEqual(self.hook('--yes', kind='vm', listeners=f'127.0.0.1:{PORT}').returncode, 0)
        self.assertIn(f'owner port {PORT} is in use', self.route()['unavailable'])
        self.assertEqual(self.unit_files(), {})

    def test_stale_marked_units_are_cleaned_by_any_yard(self):
        def units(port, yard, active=True):
            mark = f'# subyard-emu-web v1 {yard}\n' if yard else '# another service\n'
            for name in (f'subyard-emu-web-{port}.socket', f'subyard-emu-web-{port}@.service'):
                (self.units / name).write_text(mark + '[Unit]\n')
            self.update(lambda s: s.setdefault('units', {}).update(
                {f'subyard-emu-web-{port}.socket': dict(enabled=active, active=active)}))
        # A removed yard holds the viewer port of this yard; a deselected yard lost its marker;
        # a live yard and an unmarked service keep theirs.
        units(PORT, 'subyard/yard-gone')
        units(40001, 'subyard/yard-deselected')
        units(40002, 'subyard/yard-live')
        units(40003, 'other/yard-moved')
        units(40004, None)
        self.update(lambda s: s.update(others={
            'subyard/yard-deselected': dict(power='RUNNING', config={}),
            'subyard/yard-live': dict(power='STOPPED', config={'user.subyard.emu_web': 'v1:40002'}),
            'other/yard-moved': dict(power='RUNNING', config={'user.subyard.emu_web': 'v1:40009'})}))
        kept = {name: text for name, text in self.unit_files().items() if '40002' in name or '40004' in name}
        self.assertEqual(self.hook('--check', kind='vm', sudo_fails=True).returncode, 1)
        result = self.hook('--yes', kind='vm')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.route(), dict(version=1, url=f'https://{DOMAIN}:{PORT}/'))
        files = self.unit_files()
        self.assertTrue(files.pop(SOCKET).startswith('# subyard-emu-web v1 subyard/yard-demo\n'))
        self.assertTrue(files.pop(SERVICE).startswith('# subyard-emu-web v1 subyard/yard-demo\n'))
        self.assertEqual(files, kept)
        log = self.read_state()['log']
        for port in (PORT, 40001, 40003):
            self.assertIn(f'systemctl disable --now subyard-emu-web-{port}.socket', log)
        self.assertEqual(self.hook('--check', kind='vm').returncode, 0)
        # A container yard and a yard without the profile clean them too; a failed read keeps them.
        for kind, selected in (('container', '1'), ('vm', '0')):
            with self.subTest(kind=kind, selected=selected):
                units(40001, 'subyard/yard-deselected')
                self.assertEqual(self.hook('--yes', kind=kind, selected=selected).returncode, 0)
                self.assertNotIn('subyard-emu-web-40001.socket', self.unit_files())
        units(40001, 'subyard/yard-deselected')
        self.update(lambda s: s['others'].pop('subyard/yard-deselected'))
        (self.bin / 'incus').write_text((self.bin / 'incus').read_text().replace(
            "if args[:1] == ['list']:", "if args[:1] == ['list'] and args[1] == 'yard-deselected':\n    sys.exit(1)\n"
            "if args[:1] == ['list']:", 1))
        self.assertEqual(self.hook('--yes', kind='vm').returncode, 0)
        self.assertIn('subyard-emu-web-40001.socket', self.unit_files())

    def test_vm_units_belong_to_this_yard_only_when_both_files_do(self):
        self.assertEqual(self.hook('--yes', kind='vm').returncode, 0)
        foreign = '# another service\n[Service]\nExecStart=/bin/true\n'
        (self.units / SERVICE).write_text(foreign)
        self.assertEqual(self.hook('--yes', kind='vm').returncode, 0)
        self.assertIn(f'owner viewer units for port {PORT} belong to something else', self.route()['unavailable'])
        self.assertEqual(self.unit_files()[SERVICE], foreign)
        # With the route withdrawn, this yard's leftover socket is stale; the foreign file stays.
        self.assertEqual(self.hook('--yes', kind='vm').returncode, 0)
        self.assertEqual(self.unit_files(), {SERVICE: foreign})
        self.assertEqual(self.hook('--remove', kind='vm').returncode, 0)
        self.assertEqual(self.unit_files(), {SERVICE: foreign})

    def test_teardown_leaves_a_port_another_yard_records(self):
        other = dict(power='RUNNING', config={'user.subyard.emu_web': f'v1:{PORT}'})
        handler = {'Handlers': {'/': {'Proxy': TARGET}}}
        for power in ('RUNNING', ''):
            for change in (lambda s: s.update(others={'subyard/yard-other': other}),
                           lambda s: s.update(others={}, instances_query='fail')):
                with self.subTest(power=power):
                    self.update(lambda s: s.update(power=power, config={}, others={}, instances_query=None))
                    self.update(lambda s: s['tailscale']['serve'].update(Web={f'{DOMAIN}:{PORT}': handler}))
                    self.update(change)
                    result = self.hook('--remove', kind='vm', SSH_PORT='2222')
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(self.published()[2], handler)
        # Without another claim the unrecorded entry on the derived port is withdrawn.
        self.update(lambda s: s.update(power='RUNNING', others={}, instances_query=None))
        self.assertEqual(self.hook('--remove', kind='vm', SSH_PORT='2222').returncode, 0)
        self.assertIsNone(self.published()[2])

    def test_a_socket_that_does_not_stop_keeps_its_files(self):
        self.assertEqual(self.hook('--yes', kind='vm').returncode, 0)
        self.update(lambda s: s['units'][SOCKET].update(stuck=True))
        self.update(lambda s: s['tailscale']['status'].update(CertDomains=[]))
        result = self.hook('--yes', kind='vm')
        self.assertEqual(result.returncode, 2)
        self.assertIn(f'could not stop the owner viewer socket on port {PORT}', result.stderr)
        self.assertEqual(sorted(self.unit_files()), sorted([SERVICE, SOCKET]))
        # A stuck stale socket keeps both of its files and fails the run once this yard is done.
        self.update(lambda s: s['units'][SOCKET].update(stuck=False))
        self.update(lambda s: s['tailscale']['status'].update(CertDomains=[DOMAIN]))
        self.assertEqual(self.hook('--yes', kind='vm').returncode, 0)
        for port, stuck in ((40001, True), (40002, False)):
            for name in (f'subyard-emu-web-{port}.socket', f'subyard-emu-web-{port}@.service'):
                (self.units / name).write_text('# subyard-emu-web v1 subyard/yard-gone\n[Unit]\n')
            self.update(lambda s, port=port, stuck=stuck: s['units'].update(
                {f'subyard-emu-web-{port}.socket': dict(enabled=True, active=True, stuck=stuck)}))
        result = self.hook('--yes', kind='vm')
        self.assertEqual(result.returncode, 2)
        self.assertIn('could not stop the stale owner viewer socket subyard-emu-web-40001.socket', result.stderr)
        self.assertIn('url', self.route())
        self.assertEqual(sorted(self.unit_files()), sorted(
            [SERVICE, SOCKET, 'subyard-emu-web-40001.socket', 'subyard-emu-web-40001@.service']))

    def test_units_of_a_yard_whose_project_is_gone_are_stale(self):
        for name in ('subyard-emu-web-40001.socket', 'subyard-emu-web-40001@.service'):
            (self.units / name).write_text('# subyard-emu-web v1 removed-project/yard-old\n[Unit]\n')
        # An unreadable project list keeps them; a listing without their project removes them.
        self.update(lambda s: s.update(project_list='fail'))
        self.assertEqual(self.hook('--yes', kind='vm').returncode, 0)
        self.assertIn('subyard-emu-web-40001.socket', self.unit_files())
        self.update(lambda s: s.update(project_list=None))
        self.assertEqual(self.hook('--check', kind='vm').returncode, 1)
        self.assertEqual(self.hook('--yes', kind='vm').returncode, 0)
        self.assertEqual(sorted(self.unit_files()), sorted([SERVICE, SOCKET]))
        self.assertEqual(self.hook('--check', kind='vm').returncode, 0)

    def test_refusals_come_before_stale_cleanup(self):
        for name in ('subyard-emu-web-40001.socket', 'subyard-emu-web-40001@.service'):
            (self.units / name).write_text('# subyard-emu-web v1 subyard/yard-gone\n[Unit]\n')
        self.update(lambda s: s.update(config={'user.subyard.emu_web': 'v2:1'},
                                       devices={'subyard-emu-web': dict(type='proxy')}))
        for mode in ('--check', '--yes'):
            with self.subTest(mode=mode):
                result = self.hook(mode, kind='vm')
                self.assertEqual(result.returncode, 2)
                self.assertIn('invalid viewer route ownership marker', result.stderr)
                self.assertIn('android: ', result.stderr)
                self.assertIn('subyard-emu-web-40001.socket', self.unit_files())
        self.update(lambda s: s.update(config={}))
        result = self.hook('--check', kind='vm')
        self.assertEqual(result.returncode, 2)
        self.assertIn('refusing to replace a foreign subyard-emu-web device', result.stderr)

    def test_vm_route_without_a_usable_ssh_alias_is_unavailable(self):
        result = self.hook('--yes', kind='vm', SSH_HOST='bad alias')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('the yard has no usable SSH alias', self.route()['unavailable'])
        self.assertEqual(self.unit_files(), {})


if __name__ == '__main__':
    unittest.main()
