#!/usr/bin/env python3
"""Behavioral checks for Amnezia's owner handler and guest runtime."""
import contextlib
import copy
import fcntl
import hashlib
import http.client
import importlib.util
import io
import json
import os
import re
import runpy
import shlex
from pathlib import Path
import shutil
import signal
import socket
import ssl
import stat
import subprocess
import sys
import tempfile
import tarfile
import time
from types import SimpleNamespace
import unittest
from unittest import mock


PROFILE = Path(__file__).resolve().parents[1]


def load_module(name, path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


handler = load_module('amnezia_owner_test', PROFILE / 'resources/awg/handler.py')
runtime = load_module('amnezia_guest_test', PROFILE / 'runtime.py')
boot_observer = load_module('amnezia_boot_test', PROFILE / 'tests/e2e/first-boot-observer.py')


def result(stdout=b'', code=0):
    return subprocess.CompletedProcess([], code, stdout, b'')


class AcceptanceDiagnosticsTest(unittest.TestCase):
    def test_controller_bounds_log_retention_on_success_and_failure(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            script = root / 'config/profiles/amnezia/tests/e2e/acceptance.sh'
            script.parent.mkdir(parents=True)
            shutil.copyfile(PROFILE / 'tests/e2e/acceptance.sh', script)
            (root / 'dev').mkdir()
            shutil.copyfile(PROFILE.parents[2] / 'dev/test-run-temp.py', root / 'dev/test-run-temp.py')
            (root / 'dev/agent-e2e.sh').write_text("""LEASE_REQUESTED_SLOT=''
LEASE_KEEPER_PID=''
declare -A GUEST_DIRS=()
set_requested_slot() { LEASE_REQUESTED_SLOT="$1"; }
enter_lane_run_temp() { :; }
release_run_temp() { :; }
release_lease() { :; }
acquire_lease() {
  if [ "$FIXTURE_RESULT" = 0 ]; then
    for index in {1..11}; do mkdir "${OUTPUT%/*}/amnezia.new-$index"; done
    touch -d @0 "$OUTPUT"
    python3 "$ROOT/dev/test-run-temp.py" retain "${OUTPUT%/*}" amnezia.
    test -d "$OUTPUT"
  fi
  exit "$FIXTURE_RESULT"
}
""")
            logs = root / '.build/test-runs'
            active = logs / 'amnezia.active'
            active.mkdir(parents=True)
            os.utime(active, (0, 0))
            for name in ('run.x', 'hermes.x'):
                (logs / name).mkdir()
                os.utime(logs / name, (0, 0))
            for index in range(10):
                older = logs / f'amnezia.old-{index}'
                older.mkdir()
                os.utime(older, (index + 1, index + 1))
            fd = os.open(active, os.O_RDONLY | os.O_DIRECTORY)
            try:
                fcntl.flock(fd, fcntl.LOCK_EX)
                for code, count in ((23, 11), (0, 12)):
                    observed = subprocess.run(['bash', str(script), '--slot', '1'], capture_output=True,
                                              env=dict(os.environ, TMPDIR=temporary, FIXTURE_RESULT=str(code)),
                                              text=True, timeout=10)
                    self.assertEqual(observed.returncode, code, observed.stderr)
                    self.assertTrue(active.is_dir())
                    self.assertEqual(len(list(logs.glob('amnezia.*'))), count)
                    self.assertTrue((logs / 'run.x').is_dir() and (logs / 'hermes.x').is_dir())
            finally:
                os.close(fd)

    def test_owned_control_listener_notifies_readiness_and_rejects_foreign_responses(self):
        import socket
        import threading
        control = load_module('amnezia_owned_control_test', PROFILE / 'tests/e2e/control-probe.py')
        with tempfile.TemporaryDirectory(dir='/tmp') as temporary:
            notify = str(Path(temporary) / 'notify')
            with socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM) as receiver:
                receiver.bind(notify)
                receiver.settimeout(10)
                server = control.http.server.HTTPServer(('127.0.0.1', 0), control.Handler)
                with mock.patch.object(control.http.server, 'HTTPServer', return_value=server), \
                        mock.patch.dict(os.environ, NOTIFY_SOCKET=notify):
                    worker = threading.Thread(target=control.serve, args=('127.0.0.1',))
                    worker.start()
                    try:
                        self.assertEqual(receiver.recv(32), b'READY=1')
                        self.assertEqual(control.Handler.timeout, 10)
                        with mock.patch.object(control.Handler, 'timeout', 0.05), \
                                socket.create_connection(('127.0.0.1', server.server_port), timeout=5) as idle:
                            self.assertEqual(idle.recv(1), b'')
                        control.probe('127.0.0.1', server.server_port)
                        connection = mock.MagicMock()
                        response = connection.getresponse.return_value
                        response.status, response.read.return_value = 200, b'not the owned endpoint'
                        with mock.patch.object(control.http.client, 'HTTPConnection', return_value=connection), \
                                self.assertRaises(AssertionError):
                            control.probe('127.0.0.1', server.server_port)
                        with self.assertRaises(ValueError):
                            control.probe('::1', server.server_port)
                    finally:
                        server.shutdown()
                        worker.join(10)
                    self.assertFalse(worker.is_alive())

    def test_host_route_control_detects_policy_changes_and_tunnel_escape(self):
        control = load_module('amnezia_control_route_test', PROFILE / 'tests/e2e/control-probe.py')
        route = {'dev': 'eth0', 'gateway': '192.0.2.1', 'prefsrc': '192.0.2.2', 'cache': []}
        rules = [{'priority': 32766, 'table': 'main'}]
        def state(value, policy=rules, firewall='filter-before'):
            with mock.patch.object(control, 'output_filter_rules', return_value=firewall), \
                    mock.patch.object(control.subprocess, 'check_output', side_effect=[
                    json.dumps([value]).encode(), json.dumps(policy).encode()]):
                return control.route_state()
        original = state(route)
        self.assertEqual(state(dict(route, cache=['ignored'])), original)
        self.assertNotEqual(state(dict(route, gateway='192.0.2.3')), original)
        self.assertNotEqual(state(route, firewall='kill-switch-after'), original)
        self.assertNotEqual(state(route, rules + [{'priority': 1, 'table': 1234}]), original)
        with self.assertRaises(AssertionError):
            state(dict(route, dev='awg0'))

    def test_output_filter_digest_tracks_reachable_rules_and_ignores_forwarding_counters(self):
        control = load_module('amnezia_control_filter_test', PROFILE / 'tests/e2e/control-probe.py')
        def chain(name, **extra):
            return {'chain': dict(family='ip', table='filter', name=name, **extra)}
        def rule(name, expr):
            return {'rule': dict(family='ip', table='filter', chain=name, expr=expr)}
        records = [chain('OUTPUT', hook='output', type='filter', policy='accept'), chain('guard'),
                   chain('FORWARD', hook='forward', type='filter', policy='accept'),
                   rule('OUTPUT', [{'counter': {'packets': 9, 'bytes': 99}}, {'vmap': {'data': '@verdicts'}}]),
                   {'map': dict(family='ip', table='filter', name='verdicts',
                                elem=[{'val': {'jump': {'target': 'guard'}}}])},
                   rule('guard', [{'match': {'right': '@allowed'}}, {'accept': None}]),
                   {'set': dict(family='ip', table='filter', name='allowed', elem=['192.0.2.2', '192.0.2.1'])},
                   rule('FORWARD', [{'drop': None}])]
        legacy = '*filter\n:OUTPUT ACCEPT [12:34]\n:guard - [0:0]\n:FORWARD ACCEPT [0:0]\n-A OUTPUT -j guard\n-A guard -j ACCEPT\n-A FORWARD -j DROP\nCOMMIT\n'
        def digest(nft_records=records, iptables=legacy):
            with mock.patch.object(control.shutil, 'which', side_effect=lambda name: name), \
                    mock.patch.object(control.subprocess, 'check_output', side_effect=[
                        json.dumps({'nftables': nft_records}).encode(), iptables, iptables]):
                return control.output_filter_digest()
        original = digest()
        empty = chain('OUTPUT', hook='output', type='filter', policy='accept')
        self.assertEqual(digest([], ''), digest([empty], '*filter\n:OUTPUT ACCEPT [9:99]\nCOMMIT\n'))
        self.assertNotEqual(digest([], ''), digest([chain('OUTPUT', hook='output', type='filter', policy='drop')], ''))
        self.assertNotEqual(digest([], ''), digest([empty, rule('OUTPUT', [{'drop': None}])], ''))
        unchanged = copy.deepcopy(records)
        unchanged[3]['rule']['expr'][0]['counter']['packets'] = 9999
        unchanged[6]['set']['elem'].reverse()
        unchanged[-1]['rule']['expr'] = [{'accept': None}]
        self.assertEqual(digest(unchanged, legacy.replace('[12:34]', '[99:999]').replace('-A FORWARD -j DROP', '-A FORWARD -j ACCEPT')), original)
        for index, key, value in ((0, 'chain', {'policy': 'drop'}),
                                  (5, 'rule', {'expr': [{'drop': None}]}),
                                  (6, 'set', {'elem': ['192.0.2.3']})):
            changed = copy.deepcopy(records)
            changed[index][key].update(value)
            self.assertNotEqual(digest(changed), original)
        self.assertNotEqual(digest(iptables=legacy.replace('-A guard -j ACCEPT', '-A guard -j DROP')), original)
        with mock.patch.object(control.shutil, 'which', return_value=None), self.assertRaises(AssertionError):
            control.output_filter_digest()

    def test_control_listener_failed_start_is_owned_and_foreign_units_are_preserved(self):
        source = (PROFILE / 'tests/e2e/acceptance.sh').read_text()
        function = re.search(r'^prepare_control_listener\(\) \{\n.*?^\}', source, re.M | re.S)[0]
        with tempfile.TemporaryDirectory(dir='/tmp') as temporary:
            root = Path(temporary)
            unit = root / 'control.service'
            tool = root / 'systemctl'
            tool.write_text('#!/bin/sh\nprintf "%s\\n" "$*" >> "$CALLS"\n[ "$1" != enable ] || exit 17\n')
            tool.chmod(0o700)
            script = ('set -eu\nCONTROL_SERVER_CREATED=0\n'
                      'GUEST_DIRS=([1]=/var/tmp/subyard-worktree.fixture)\n'
                      'VM_IP=([1]=192.0.2.1 [2]=192.0.2.2)\nHTTPS_PROBE_IP=192.88.99.1\n'
                      'guest() { shift; shift 2; "$@"; }\n' +
                      function.replace('/etc/systemd/system/subyard-amnezia-control.service', str(unit)) +
                      '\nrc=0; prepare_control_listener || rc=$?\nprintf "%s %s\\n" "$rc" "$CONTROL_SERVER_CREATED"\n')
            env = dict(os.environ, PATH=f"{root}:{os.environ['PATH']}", CALLS=str(root / 'calls'))
            observed = subprocess.run(['bash', '-c', script], capture_output=True, text=True, env=env)
            self.assertEqual((observed.returncode, observed.stdout.strip()), (0, '17 1'), observed.stderr)
            self.assertIn('StartLimitIntervalSec=0\n', unit.read_text())
            self.assertIn('Restart=on-failure\nRestartSec=1\n', unit.read_text())
            self.assertEqual(stat.S_IMODE(unit.stat().st_mode), 0o644)
            calls = (root / 'calls').read_text()
            self.assertEqual(calls.splitlines(), ['daemon-reload', 'enable --now subyard-amnezia-control.service'])
            unit.write_text('foreign unit')
            observed = subprocess.run(['bash', '-c', script], capture_output=True, text=True, env=env)
            self.assertEqual(observed.stdout.strip(), '1 0')
            self.assertIn('amnezia-control: refusing an existing listener unit:', observed.stderr)
            self.assertEqual(unit.read_text(), 'foreign unit')
            self.assertEqual((root / 'calls').read_text(), calls)

    def test_listener_cleans_up_only_network_resources_it_added(self):
        source = (PROFILE / 'tests/e2e/acceptance.sh').read_text()
        for vm, name, resource, removal in ((1, 'control', 'route', 'del'), (2, 'https', 'address', 'flush')):
            with self.subTest(vm=vm), tempfile.TemporaryDirectory() as temporary:
                root = Path(temporary)
                unit = root / 'listener.service'
                (root / 'runtime').mkdir()
                commands = root / 'calls'
                (root / 'systemctl').write_text('#!/bin/sh\nexit 0\n')
                (root / 'ip').write_text('''#!/bin/sh
printf '%s %s\n' "$2" "$3" >> "$CALLS"
if [ "$3" = add ]; then exit "$ADD_STATUS"; fi
''')
                for tool in ('systemctl', 'ip'):
                    (root / tool).chmod(0o700)
                function = re.search(r'^prepare_' + name + r'_listener\(\) \{\n.*?^\}', source, re.M | re.S)[0]
                function = function.replace('/etc/systemd/system/subyard-amnezia-control.service', str(unit))
                script = (f'set -eu\nGUEST_DIRS=([1]={root} [2]={root})\n'
                          'VM_IP=([1]=192.0.2.1 [2]=192.0.2.2)\nHTTPS_PROBE_IP=192.88.99.1\n'
                          'guest() { if [ "$1" = 1 ]; then shift 3; else shift; fi; "$@"; }\n'
                          f'{function}\nprepare_{name}_listener\n')
                env = dict(os.environ, PATH=f"{root}:{os.environ['PATH']}", CALLS=str(commands))
                subprocess.run(['bash', '-c', script], check=True, capture_output=True, env=env, timeout=10)
                actions = dict(line.split('=', 1) for line in unit.read_text().splitlines() if line.startswith('Exec'))
                for status in (2, 0):
                    commands.write_text('')
                    for action in ('ExecStartPre', 'ExecStopPost'):
                        command = actions[action].lstrip('-').replace('/usr/sbin/ip', str(root / 'ip'))
                        command = command.replace('/run/subyard-amnezia-control', str(root / 'runtime'))
                        observed = subprocess.run(shlex.split(command), capture_output=True, timeout=5,
                                                  env=dict(env, ADD_STATUS=str(status)))
                        self.assertEqual(observed.returncode, status if action == 'ExecStartPre' else 0)
                    expected = [f'{resource} add']
                    if status == 0:
                        expected.append(f'{resource} {removal}')
                    self.assertEqual(commands.read_text().splitlines(), expected)

    def test_host_control_mismatch_prints_states_and_bounded_selected_rule_diff(self):
        control = load_module('amnezia_control_diff_test', PROFILE / 'tests/e2e/control-probe.py')
        before = dict(route={'dev': 'eth0', 'gateway': '192.0.2.1'}, rules=[{'table': 'main'}],
                      output_filter_sha256='before', output_filter_rules={'nft': [
                          {'rule': {'comment': 'private-canary', 'expr': [{'accept': None}]}}]})
        after = copy.deepcopy(before)
        after['route']['gateway'] = '192.0.2.2'
        after['rules'] = [{'table': 'kill-switch'}]
        after['output_filter_sha256'] = 'after'
        after['output_filter_rules']['nft'][0]['rule']['expr'] = [{'drop': None}]
        def report():
            output = io.StringIO()
            control.report_mismatch(before, after, output)
            return output.getvalue()
        text = report()
        self.assertIn('amnezia_host_control_before ', text)
        self.assertIn('"gateway": "192.0.2.1"', text)
        self.assertIn('"gateway": "192.0.2.2"', text)
        self.assertIn('"table": "kill-switch"', text)
        self.assertIn('amnezia_host_output_diff -nft ', text)
        self.assertIn('amnezia_host_output_diff +nft ', text)
        self.assertIn('"accept": null', text)
        self.assertIn('"drop": null', text)
        self.assertNotIn('private-canary', text)
        after['output_filter_rules']['nft'] = [{'rule': {'expr': [{'drop': i}]}} for i in range(5000)]
        text = report()
        self.assertIn('amnezia_host_output_diff truncated=true', text)
        self.assertLess(len(text), 30000)
        self.assertLessEqual(sum(line.startswith('amnezia_host_output_diff ') for line in text.splitlines()), 61)
        after['output_filter_rules']['nft'] = [{'set': {'elem': ['192.0.2.1'] * 5000}}]
        self.assertIn('[line truncated]', report())

    def test_control_cleanup_attempts_every_step_and_retains_first_failure(self):
        source = (PROFILE / 'tests/e2e/acceptance.sh').read_text()
        cleanup = re.search(r"^CONTROL_SERVER_CLEANUP='(.*?)'\n", source, re.M | re.S)[1]
        for failure, expected in (('disable', 17), ('reload', 19), ('disable+reload', 17), ('unlink', 1), ('none', 0)):
            with self.subTest(failure=failure), tempfile.TemporaryDirectory(dir='/tmp') as temporary:
                root = Path(temporary)
                unit = root / 'control.service'
                directory = root / 'guest'
                directory.mkdir()
                (directory / 'file').write_text('fixture')
                if failure != 'unlink':
                    unit.write_text('fixture unit')
                tool = root / 'systemctl'
                tool.write_text('#!/bin/sh\nprintf "%s\\n" "$*" >> "$CALLS"\n'
                                'case "$FAILURE:$1" in disable*:disable) exit 17 ;; *reload:daemon-reload) exit 19 ;; esac\n')
                tool.chmod(0o700)
                script = cleanup.replace('/etc/systemd/system/subyard-amnezia-control.service', str(unit))
                env = dict(os.environ, PATH=f"{root}:{os.environ['PATH']}",
                           CALLS=str(root / 'calls'), FAILURE=failure)
                observed = subprocess.run(['sh', '-ceu', script, 'sh', str(directory)],
                                          capture_output=True, text=True, env=env)
                self.assertEqual(observed.returncode, expected, observed.stderr)
                self.assertFalse(unit.exists())
                self.assertFalse(directory.exists())
                self.assertEqual((root / 'calls').read_text().splitlines(),
                                 ['disable --now subyard-amnezia-control.service', 'daemon-reload'])
                if expected:
                    self.assertIn(f'step={failure.split("+")[0]} exit_code={expected}', observed.stderr)
                    if failure == 'disable+reload':
                        self.assertIn('step=reload exit_code=19', observed.stderr)

    def test_owned_listener_serves_https_with_the_fixture_certificate(self):
        listener = PROFILE / 'tests/e2e/control-probe.py'
        with tempfile.TemporaryDirectory() as temporary, socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM) as ready:
            root = Path(temporary)
            cert, key = root / 'cert.pem', root / 'key.pem'
            subprocess.run(['openssl', 'req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '1',
                            '-subj', '/CN=fixture', '-addext', 'subjectAltName=IP:127.0.0.2',
                            '-keyout', str(key), '-out', str(cert)], check=True, capture_output=True, timeout=10)
            with socket.socket() as address:
                address.bind(('127.0.0.2', 0))
                port = address.getsockname()[1]
            ready.bind(str(root / 'ready'))
            ready.settimeout(5)
            run = ('import runpy,sys; module=runpy.run_path(sys.argv[1]); module["Handler"].timeout=1; '
                   'module["serve"](*sys.argv[2:-1], int(sys.argv[-1]))')
            with subprocess.Popen([sys.executable, '-c', run, str(listener), '127.0.0.2',
                                   str(cert), str(key), str(port)],
                                  env=dict(os.environ, NOTIFY_SOCKET=str(root / 'ready'))) as server:
                try:
                    self.assertEqual(ready.recv(64), b'READY=1')
                    with socket.create_connection(('127.0.0.2', port), timeout=5) as idle:
                        self.assertEqual(idle.recv(1), b'')
                    trusted = ssl.create_default_context(cafile=str(cert))
                    with contextlib.closing(http.client.HTTPSConnection('127.0.0.2', port, context=trusted, timeout=5)) as connection:
                        connection.request('GET', '/download')
                        response = connection.getresponse()
                        self.assertEqual(response.status, 200)
                        self.assertEqual(len(response.read()), 1048576)
                    with contextlib.closing(http.client.HTTPSConnection('127.0.0.2', port, timeout=5)) as connection:
                        with self.assertRaises(ssl.SSLCertVerificationError):
                            connection.request('GET', '/download')
                finally:
                    server.terminate()

    def test_https_probe_requires_full_download_and_matching_tunnel_transfer(self):
        source = (PROFILE/'tests/e2e/client.sh').read_text()
        acceptance = 'download_metrics='+source.split('download_metrics=', 1)[1].split('\nsh /tmp/subyard-amnezia-dns-probe.sh', 1)[0]
        for codes, size, rx, expected in (([0], 1048576, 1048576, 0), ([28, 0], 1048576, 1048576, 0),
                                          ([28, 28], 1048576, 10, 1), ([0], 64, 1048576, 1),
                                          ([0], 1048576, 10, 1)):
            with self.subTest(codes=codes, size=size, rx=rx), tempfile.TemporaryDirectory(dir='/tmp') as temporary:
                root = Path(temporary)
                (root/'curl').write_text('''#!/usr/bin/env python3
import json,os,pathlib,sys
root=pathlib.Path(os.environ['FIXTURE'])
codes=json.loads(os.environ['CODES'])
path=root/'attempts'
attempt=int(path.read_text())+1 if path.exists() else 1
path.write_text(str(attempt))
assert sys.argv[sys.argv.index('--max-time')+1]=='45'
assert sys.argv[sys.argv.index('--interface')+1]=='awg0'
assert sys.argv[sys.argv.index('--cacert')+1]=='/tmp/subyard-amnezia-https-cert.pem'
assert sys.argv[-1]=='https://192.88.99.1:18081/download'
(root/'download').write_bytes(b'x'*int(os.environ['SIZE']))
print('0.01 0.02 0.03 0.04 1.5 699050')
sys.exit(codes[attempt-1])
''')
                (root/'awg').write_text('''#!/usr/bin/env python3
import os,pathlib
root=pathlib.Path(os.environ['FIXTURE'])
path=root/'counts'
count=int(path.read_text())+1 if path.exists() else 1
path.write_text(str(count))
attempt=int((root/'attempts').read_text()) if (root/'attempts').exists() else 0
from json import loads
codes=loads(os.environ['CODES'])
print('private-peer-key',100+sum(10 if code else int(os.environ['RX']) for code in codes[:attempt]),200+count*5)
''')
                (root/'timeout').write_text('''#!/bin/sh
test "$1" = 95 || exit 99
exec /usr/bin/timeout 95 sh "$PROBE" "$4"
''')
                for name in ('curl', 'awg', 'timeout'):
                    (root/name).chmod(0o755)
                script = ('fail() { printf "%s\\n" "$*" >&2; exit 1; }\n'
                          +acceptance.replace('/tmp/subyard-amnezia-download', str(root/'download'))+'\nprintf "accepted\\n"\n')
                observed = subprocess.run(['sh', '-eu', '-c', script], capture_output=True, text=True, timeout=5,
                    env=dict(os.environ, PATH=str(root)+':'+os.environ['PATH'], FIXTURE=temporary,
                             CODES=json.dumps(codes), SIZE=str(size), RX=str(rx), PROBE_HTTPS_IP='192.88.99.1',
                             PROBE=str(PROFILE/'tests/e2e/https-probe.sh')))
                self.assertEqual(observed.returncode, expected, observed.stderr)
                self.assertEqual((root/'attempts').read_text(), str(len(codes)))
                self.assertEqual('accepted' in observed.stdout, expected == 0)
                self.assertEqual(observed.stderr.count('WARN amnezia-client:'), int(codes == [28, 0]))
                if codes == [28, 0]:
                    self.assertIn('WARN amnezia-client: HTTPS download succeeded only after retry (attempt 1 curl_exit=28)\n', observed.stderr)
                for attempt, code in enumerate(codes, 1):
                    self.assertIn(f'attempt={attempt} curl_exit={code} dns_seconds=0.01 connect_seconds=0.02 tls_seconds=0.03 first_byte_seconds=0.04', observed.stderr)
                    if code:
                        self.assertIn(f'attempt={attempt} rx_bytes_delta=10 tx_bytes_delta=5', observed.stderr)
                self.assertNotIn('private-peer-key', observed.stdout+observed.stderr)

    def test_post_reboot_probes_wait_for_terminal_power_success(self):
        source = (PROFILE / 'tests/e2e/acceptance.sh').read_text()
        functions = '\n'.join(re.search(r'^' + name + r'\(\) \{\n.*?^\}', source, re.M | re.S)[0]
                              for name in ('reboot_owner', 'verify_boot_result'))
        running = '1000000 success 0 active running 1'
        done = '1000000 success 0 inactive dead 2'
        cases = (
            ('queued-start', ['0 success 0 inactive dead 0', '29815732 success 0 activating start 29',
                              '29815732 success 0 inactive dead 31'], 1, 0),
            ('running', [running, done], 1, 0),
            ('retry75', [running, '121000000 exit-code 75 activating auto-restart 121',
                         '241000000 success 0 inactive dead 241'], 120, 0),
            ('retry75-success', [running, '121000000 success 75 activating auto-restart 121',
                                 '241000000 success 0 inactive dead 241'], 120, 0),
            ('failed', ['1000000 exit-code 1 failed failed 1'], 1, 2),
            ('malformed', ['invalid success 0 active running 1'], 1, 2),
            ('future', ['2000000 success 0 active running 1'], 1, 2),
            ('transport', [running], 1, 2),
            ('transport-transient', [running, done], 1, 0),
            ('transport-transient-reboot', [running, done], 1, 2),
            ('queued-deadline', ['0 success 0 inactive dead 0'], 10, 2),
            ('network-online-delayed', ['0 success 0 inactive dead 0'], 10, 2),
            ('stalled-clock', ['1000000 success 75 activating auto-restart 1'], 300, 2))
        for scenario, frames, step, expected in cases:
            with self.subTest(scenario=scenario), tempfile.TemporaryDirectory(dir='/tmp') as temporary:
                directory = Path(temporary)
                (directory / 'frames').write_text('\n'.join(frames)+'\n')
                (directory / 'samples').write_text('0\n')
                script = r'''set -euo pipefail
fixture=$1 scenario=$2 step=$3 clock=0
CLIENT_CONFIG=fixture-config bundle=fixture-bundle bundle_hash=fixture-hash
die() { printf '%s\n' "$*" >&2; exit 2; }
owner_boot_evidence() { :; }
sleep() { clock=$((clock + step)); }
read() { printf -v uptime '%s.00' "$clock"; }
quote_ssh_command() { printf '%q ' "$@"; }
guest() { printf 'old-boot\n'; }
ssh() {
  case "$*" in
    *'systemctl reboot'*) return 0 ;;
    *'-- true') return 255 ;;
    *boot_id*is-system-running*)
      if [ "$scenario" = network-online-delayed ] && [ "$clock" -lt 60 ]; then
        printf 'BootID=new-boot\nstarting\n'
        return 1
      fi
      printf 'BootID=new-boot\nrunning\n' ;;
    *systemctl*show*)
      [ "$scenario" != transport ] || return 255
      boot=new-boot
      case "$scenario" in
        transport-transient*)
          if [ ! -e "$fixture/transport-failed" ]; then
            : > "$fixture/transport-failed"
            return 255
          fi
          [ "$scenario" != transport-transient-reboot ] || boot=other-boot ;;
      esac
      sample=$(cat "$fixture/samples"); sample=$((sample + 1))
      printf '%s\n' "$sample" > "$fixture/samples"
      frame=$(sed -n "${sample}p" "$fixture/frames")
      [ -n "$frame" ] || frame=$(tail -n 1 "$fixture/frames")
      if [ "$scenario" = network-online-delayed ]; then
        if [ "$clock" -lt 60 ]; then
          frame="0 success 0 inactive dead $clock"
        else
          frame="60000000 success 0 inactive dead $clock"
        fi
      fi
      builtin read -r started result status active sub uptime <<<"$frame"
      printf '%s\n' "BootID=$boot" LoadState=loaded "ExecMainStartTimestampMonotonic=$started" \
        "Result=$result" "ExecMainStatus=$status" "ActiveState=$active" "SubState=$sub" "BootUptimeSeconds=$uptime" ;;
    *) return 92 ;;
  esac
}
timeout() {
  while [[ "$1" = --* ]]; do shift; done
  bound=$1; shift
  if [[ "$*" = *systemctl*show* ]]; then
    [ "$bound" -ge 4 ] && [ "$bound" -le 10 ] || return 95
  fi
  "$@"
}
'''
                observed = subprocess.run(['bash', '-c', script+functions+'\nreboot_owner\nprintf "after-wait\n"\n',
                                           '_', temporary, scenario, str(step)], capture_output=True, timeout=5)
                self.assertEqual(observed.returncode, expected, observed.stderr.decode())
                self.assertEqual(b'after-wait' in observed.stdout, expected == 0)
                if expected == 0:
                    self.assertGreaterEqual(int((directory / 'samples').read_text()), len(frames))
                if scenario in ('transport', 'queued-deadline', 'network-online-delayed', 'stalled-clock'):
                    self.assertIn(b'deadline', observed.stderr)
                if scenario == 'transport-transient-reboot':
                    self.assertIn(b'rebooted again', observed.stderr)
                if scenario == 'network-online-delayed':
                    self.assertEqual((directory / 'samples').read_text(), '3\n')

    def test_owner_reboot_retains_worktree_and_captures_unready_boot(self):
        source = (PROFILE / 'tests/e2e/acceptance.sh').read_text()
        functions = '\n'.join(re.search(r'^' + name + r'\(\) \{\n.*?^\}', source, re.M | re.S)[0]
                              for name in ('reboot_owner', 'owner_boot_evidence'))
        script = r'''set -euo pipefail
scenario=$1 fixture=$2
CLIENT_CONFIG=fixture-config bundle=fixture-bundle bundle_hash=fixture-hash
declare -A GUEST_DIRS=([1]="$fixture")
die() { printf '%s\n' "$*" >&2; exit 2; }
cleanup_guest() { unset 'GUEST_DIRS[1]'; }
prepare_guest() { printf 'unexpected worktree transfer\n' >&2; return 19; }
verify_boot_result() {
  [ "${GUEST_DIRS[1]:-}" = "$fixture" ] || return 98
  if [ "$scenario" = transient ]; then
    [ "$(cat "$fixture/samples")" = 2 ] || return 97
  fi
  [ "$scenario" != verification-failed ] || return 23
}
sleep() { SECONDS=$((SECONDS + $1 * 100)); }
quote_ssh_command() { printf '%q ' "$@"; }
guest() {
  [ "$scenario" != initial-read-failed ] || return 42
  printf 'old-boot\n'
}
ssh() {
  case "$*" in
    *'systemctl reboot'*) printf 'reboot\n' >> "$fixture/ssh-calls" ;;
    *'-- true') printf 'down-check\n' >> "$fixture/ssh-calls"; [ "$scenario" = stayed-up ] ;;
    *boot_id*is-system-running*)
      case "$scenario" in
        missing) return 255 ;;
        unready) printf 'BootID=new-boot\nstarting\n'; return 1 ;;
        slow)
          printf 'x' >> "$fixture/samples"
          [ "$(wc -c < "$fixture/samples")" -gt 6 ] || return 255
          printf 'BootID=new-boot\nrunning\n' ;;
        transient)
          sample=$(cat "$fixture/samples"); sample=$((sample + 1))
          printf '%s\n' "$sample" > "$fixture/samples"
          case "$sample" in
            1) printf 'BootID=old-boot\nrunning\n' ;;
            2) printf 'BootID=new-boot\n'; return 255 ;;
            3) printf 'BootID=new-boot\nrunning\n'; return 255 ;;
            4) printf 'running\n' ;;
            5) printf 'BootID=new-boot\ndegraded\n'; return 1 ;;
            *) return 96 ;;
          esac ;;
        *) printf 'BootID=new-boot\nrunning\n' ;;
      esac ;;
    *boot_id*) [ "$scenario" != missing ] || return 255; printf 'BootID=new-boot\n' ;;
    *)
      printf 'diagnostic-call\n' >&2
      printf 'peer 192.0.2.1\n'
      printf 'transport 198.51.100.2\n' >&2
      head -c 100000 /dev/zero | tr '\\0' x
      return 19 ;;
  esac
}
timeout() {
  while [[ "$1" = --* ]]; do shift; done
  bound=$1; shift
  if [[ "$*" = *journalctl* ]]; then [ "$bound" = 30 ] || return 95; fi
  "$@"
}
'''
        for scenario, expected in (('returned', 0), ('transient', 0), ('missing', 2), ('unready', 2),
                                   ('slow', 2), ('initial-read-failed', 42),
                                   ('stayed-up', 2), ('verification-failed', 23)):
            with self.subTest(scenario=scenario), tempfile.TemporaryDirectory(dir='/tmp') as temporary:
                (Path(temporary) / 'samples').write_text('0\n')
                observed = subprocess.run(['bash', '-c', script+functions+'\nreboot_owner\n', '_', scenario, temporary],
                                          capture_output=True, timeout=5)
                evidence = observed.stderr
                self.assertNotIn(b'unexpected worktree transfer', evidence)
                self.assertEqual(observed.returncode, expected, evidence[:1024].decode())
                if scenario == 'transient':
                    self.assertEqual((Path(temporary) / 'samples').read_text(), '5\n')
                if scenario == 'initial-read-failed':
                    self.assertFalse((Path(temporary) / 'ssh-calls').exists())
                if scenario == 'stayed-up':
                    self.assertEqual((Path(temporary) / 'ssh-calls').read_text().splitlines(),
                                     ['reboot'] + ['down-check'] * 60)
                    self.assertIn(b'owner host did not go down for reboot', evidence)
                if scenario == 'slow':
                    self.assertIn(b'needed more than 210 seconds to restart', evidence)
                if expected != 0:
                    self.assertEqual(evidence.count(b'diagnostic-call'), 3)
                    self.assertEqual(evidence.count(b'amnezia_owner_boot_evidence_attempt='), 3)
                    self.assertIn(b'peer IPV4', evidence)
                    self.assertIn(b'transport IPV4', evidence)
                    self.assertNotRegex(evidence.decode(), r'[0-9]{1,3}(\.[0-9]{1,3}){3}')
                    self.assertGreater(len(evidence), 65536)
                    self.assertLess(len(evidence), 3 * 65536 + 1024)
                else:
                    self.assertNotIn(b'owner-boot-evidence', evidence)
                    self.assertNotIn(b'diagnostic-call', evidence)

    def test_private_failure_bytes_survive_cleanup_with_original_exit(self):
        source = (PROFILE / 'tests/e2e/acceptance.sh').read_text()
        functions = source.split('diagnose_failure() {', 1)[1].split('trap cleanup_acceptance EXIT', 1)[0]
        functions = 'diagnose_failure() {' + functions
        for fault, original, cleanup in (('', 23, 1), ('transport', 23, 1), ('stalled', 23, 1), ('signal-during-capture', 23, 1),
                                         ('cleanup-stalled', 23, 1), ('', 0, 0), ('', 0, 1)):
            with self.subTest(fault=fault, original=original, cleanup=cleanup), tempfile.TemporaryDirectory(dir='/tmp') as temporary:
                directory = Path(temporary)
                binary = directory / 'bin'
                binary.mkdir()
                output = directory / 'output'
                output.mkdir(mode=0o700)
                incus = binary / 'incus'
                incus.write_text('''#!/bin/sh
case "$*" in
  *user.subyard.managed*) echo true ;;
  *) echo private-native-canary; echo private-error-canary >&2; exit 255 ;;
esac
''')
                incus.chmod(0o700)
                for name in ('free', 'systemctl', 'journalctl'):
                    stub = binary / name
                    stub.write_text('#!/bin/sh\necho synthetic-native-state\n')
                    stub.chmod(0o700)
                ssh = binary / 'ssh'
                ssh.write_text('''#!/bin/sh
case "$*" in
  *"python3 - collect"*)
    [ "$FAULT" != transport ] || { echo 'ssh: connect to host 10.236.86.147 port 22: Connection refused' >&2; exit 19; }
    [ "$FAULT" != stalled ] || exec sleep 100
    [ "$FAULT" != signal-during-capture ] || sleep 0.3
    cmp -s - "$CAPTURE" || exit 18
    exec python3 "$CAPTURE" collect ;;
  *) [ "$ORIGINAL" = 0 ] || test -s "$OUTPUT/failure.tar"; touch "$CLEANED" ;;
esac
''')
                ssh.chmod(0o700)
                timeout = binary / 'timeout'
                timeout.write_text('''#!/usr/bin/env bash
args=("$@")
if [ "${args[2]:-}" = 110 ] && [ "$FAULT" = stalled ]; then args[2]=0.2; fi
if [ "$FAULT" = cleanup-stalled ] && [ "${args[1]:-}" = 95 ]; then args[1]=0.2; fi
exec /usr/bin/timeout "${args[@]}"
''')
                timeout.chmod(0o700)
                script = '''set -euo pipefail
ROOT="$REPOSITORY"
LOCAL_TEMP="$TEMP_ROOT/local"
mkdir "$LOCAL_TEMP"
GUEST_DIRS[1]=/var/tmp/subyard-worktree.synthetic
LEASE_KEEPER_PID=''
CLIENT_CONFIG=synthetic-config
quote_ssh_command() { printf '%q ' "$@"; }
LEASE_SLOT=slot-001
lane_record() { :; }
release_run_temp() { :; }
release_lease() { touch "$RELEASED"; [ "$FAULT" != cleanup-stalled ] || sleep 100; return "$CLEANUP_FAILURE"; }
''' + functions + f'\ntrap cleanup_acceptance EXIT\nexit {original}\n'
                started = time.monotonic()
                environment = dict(os.environ, PATH=str(binary) + ':' + os.environ['PATH'],
                             OUTPUT=str(output), REPOSITORY=str(PROFILE.parents[2]), TEMP_ROOT=str(directory),
                             CAPTURE=str(PROFILE / 'tests/e2e/failure-capture.py'), FAULT=fault,
                             CLEANED=str(directory / 'cleaned'), RELEASED=str(directory / 'released'),
                             ORIGINAL=str(original), CLEANUP_FAILURE=str(cleanup))
                with subprocess.Popen(['bash', '-c', script], stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                                      env=environment) as process:
                    if fault == 'signal-during-capture':
                        deadline = time.monotonic() + 10
                        while not (output / 'failure.tar').exists() and time.monotonic() < deadline:
                            time.sleep(0.005)
                        process.send_signal(signal.SIGTERM)
                    stdout, stderr = process.communicate(timeout=60)
                    observed = subprocess.CompletedProcess(process.args, process.returncode, stdout, stderr)
                self.assertEqual(observed.returncode, original or (3 if cleanup else 0))
                self.assertLess(time.monotonic() - started, 30)
                self.assertNotIn(b'private-', observed.stdout + observed.stderr)
                self.assertTrue((directory / 'cleaned').exists())
                self.assertTrue((directory / 'released').exists())
                receipt = (output / 'result').read_text()
                self.assertIn(f'original_exit_code={original}\n', receipt)
                # Failed native probes are evidence; only a lost or incomplete archive fails capture.
                lost = original and fault in ('transport', 'stalled')
                self.assertIn(f'capture_exit_code={1 if lost else 0}\n', receipt)
                self.assertIn(f'cleanup_exit_code={3 if cleanup else 0}\n', receipt)
                if original:
                    capture_result = (output / 'capture-result').read_text()
                    transport_code = 19 if fault == 'transport' else 124 if fault == 'stalled' else 0
                    self.assertIn(f'transport_exit_code={transport_code}\n', capture_result)
                    # Hosted runners vanish: the check log itself carries the public capture outcome.
                    self.assertIn(f'amnezia_capture_result transport_exit_code={transport_code}\n'.encode(), observed.stdout)
                    self.assertIn(b'amnezia_capture_probe name=observe exit_code=255 ' if not lost
                                  else b'amnezia_capture_summary unavailable\n', observed.stdout)
                    if fault == 'transport':
                        self.assertIn(b'amnezia_capture_transport ssh: connect to host [address] port 22: '
                                      b'Connection refused\n', observed.stdout)
                    self.assertNotRegex(observed.stdout.decode(), r'[0-9]{1,3}(\.[0-9]{1,3}){3}')
                else:
                    self.assertNotIn(b'amnezia_capture', observed.stdout)
                self.assertTrue(all(stat.S_IMODE(path.stat().st_mode) == 0o600 for path in output.iterdir()))
                if original and fault not in ('transport', 'stalled'):
                    with tarfile.open(output / 'failure.tar') as archive:
                        self.assertEqual(archive.extractfile('observe.stdout').read(), b'private-native-canary\n')
                        self.assertEqual(archive.extractfile('observe.stderr').read(), b'private-error-canary\n')
                        result = json.load(archive.extractfile('result.json'))
                        self.assertEqual(result['probes']['observe']['exit_code'], 255)
                        self.assertEqual(result['probes']['state']['stdout_bytes'], 22)
                        self.assertTrue(all(item.isfile() and item.mode == 0o600 for item in archive.getmembers()))

    def test_acceptance_records_cleanup_of_every_staged_vm_for_release_acceptance(self):
        # The real staging, custom cleanup loop and release record, read by the core lane rule.
        acceptance = load_module('release_acceptance_rule', PROFILE.parents[2] / 'dev/release-acceptance.py')
        source = (PROFILE / 'tests/e2e/acceptance.sh').read_text()
        functions = 'diagnose_failure() {' + source.split('diagnose_failure() {', 1)[1].split('trap cleanup_acceptance EXIT', 1)[0]
        lane = '0123456789abcdef' * 2
        for failed in ('', '2'):
            with self.subTest(failed=failed), tempfile.TemporaryDirectory(dir='/tmp') as temporary:
                directory = Path(temporary)
                binary = directory / 'bin'
                binary.mkdir()
                (binary / 'ssh').write_text('#!/bin/sh\ncase "$*" in *"e2e-vm-$FAILED_VM "*) exit 5 ;; esac\n')
                (binary / 'ssh').chmod(0o700)
                script = '''set -euo pipefail
exec 2>&1
. "$REPOSITORY/dev/agent-e2e.sh"
ROOT="$REPOSITORY"
OUTPUT="$TEMP_ROOT/output"
LOCAL_TEMP="$TEMP_ROOT/local"
mkdir -m 0700 "$OUTPUT" "$LOCAL_TEMP"
CLIENT_CONFIG=synthetic-config LEASE_ID=lease LEASE_SLOT=slot-001 LEASE_RUN=0123abcd LEASE_EPOCH=1 LEASE_CAPABILITY=c
facade_request() { printf '{"status":"ok"}\\n'; }
guest() {
  local vm="$1"; shift
  case "$1" in
    findmnt) printf 'ext4\\n' ;;
    mktemp) printf '/var/tmp/subyard-worktree.vm%s\\n' "$vm" ;;
    dd) cat >/dev/null ;;
    sha256sum) printf '%s  worktree.tar.gz\\n' "$HASH" ;;
    mkdir|tar) ;;
    *) return 97 ;;
  esac
}
lane_record slot-001 request
lane_record slot-001 grant type=subyard-pair vms=2 base=$(printf %064d 0)
bundle="$LOCAL_TEMP/worktree.tar.gz"
: >"$bundle"
HASH="$(sha256sum "$bundle" | cut -d' ' -f1)"
prepare_guest 1 "$bundle" "$HASH"
prepare_guest 2 "$bundle" "$HASH"
''' + functions + '\ntrap cleanup_acceptance EXIT\nexit 0\n'
                environment = dict(os.environ, PATH=str(binary) + ':' + os.environ['PATH'], REPOSITORY=str(PROFILE.parents[2]),
                                   TEMP_ROOT=str(directory), FAILED_VM=failed, SUBYARD_E2E_LANE=lane)
                observed = subprocess.run(['bash', '-c', script], stdout=subprocess.PIPE, env=environment, timeout=30)
                self.assertEqual(observed.returncode, 3 if failed else 0, observed.stdout.decode())
                log = directory / 'lane.log'
                header = f'E2E_LANE id={lane}\n'.encode()
                log.write_bytes(header + observed.stdout)
                evidence = acceptance.lane_evidence(log, 1)
                if failed:
                    self.assertEqual(evidence.issue, 'guest cleanup of VM2 exited 5')
                else:
                    self.assertEqual((evidence.issue, evidence.cleaned, evidence.completed), (None, [1, 2], 1))
                # Without the cleanup records, the staged VMs keep the lease from counting.
                log.write_bytes(header + b''.join(line for line in observed.stdout.splitlines(keepends=True) if b'event=cleaned' not in line))
                self.assertIn('has no confirmed guest cleanup', acceptance.lane_evidence(log, 1).issue)

    def test_native_failure_capture_is_bounded_and_never_changes_the_capture_result(self):
        source = (PROFILE / 'tests/e2e/acceptance.sh').read_text()
        function = re.search(r'^capture_native_failure\(\) \{\n.*?^\}', source, re.M | re.S)[0]
        for fault, guest, code, size in (('', 'set', 0, 3145728), ('transport', 'set', 19, 0), ('', '', None, None)):
            with self.subTest(fault=fault, guest=guest), tempfile.TemporaryDirectory(dir='/tmp') as temporary:
                directory = Path(temporary)
                (directory / 'ssh').write_text('#!/bin/sh\n[ "$FAULT" != transport ] || exit 19\nhead -c 3200000 /dev/zero; exit 0\n')
                (directory / 'ssh').chmod(0o700)
                script = f"""quote_ssh_command() {{ printf '%q ' "$@"; }}
CLIENT_CONFIG=synthetic-config
{'GUEST_DIRS[2]=/var/tmp/subyard-worktree.synthetic' if guest else ''}
{function}
capture_native_failure
"""
                observed = subprocess.run(['bash', '-c', script], capture_output=True, check=False, env=dict(
                    os.environ, PATH=f"{directory}:{os.environ['PATH']}", OUTPUT=str(directory), FAULT=fault))
                self.assertEqual(observed.returncode, 0)
                archive = directory / 'native-failure.tar'
                self.assertEqual(archive.exists(), bool(guest))
                if guest:
                    self.assertEqual(archive.stat().st_size, size)
                    self.assertEqual(stat.S_IMODE(archive.stat().st_mode), 0o600)
                    self.assertIn(f'native_failure_transport_exit_code={code}\n',
                                  (directory / 'capture-result').read_text())

    def test_admin_state_requires_the_retained_client_and_rejects_change(self):
        retained, revoked, admin = 'public-retained', 'public-revoked', 'public-administrator'
        def stdin(clients, peers):
            table = [dict(clientId=key, userData=dict(clientName=name, latestHandshake='ignored'))
                     for key, name in clients.items()]
            return json.dumps(table) + '\nPEERS\n' + ''.join(peer + '\n' for peer in peers)
        good = {retained: 'acceptance-two', admin: 'Admin [synthetic]'}
        retained_missing = 'retained native client is missing from the server'
        revoked_present = 'revoked native client is present on the server'
        peers_differ = 'native clients and live peers differ'
        not_exact = 'native clients are not exactly the retained client and the administrator'
        with tempfile.TemporaryDirectory(dir='/tmp') as temporary:
            directory = Path(temporary)
            binary = directory / 'bin'
            binary.mkdir()
            (binary / 'docker').write_text('#!/bin/sh\ncase "$3" in *-two) echo public-retained ;; *) echo public-revoked ;; esac\n')
            (binary / 'docker').chmod(0o700)
            for client in ('one', 'two'):
                (directory / f'client-{client}.conf').write_text(f'[Interface]\nPrivateKey = synthetic-private-{client}\n')
            def run_state(mode, text):
                return subprocess.run(['python3', '-B', str(PROFILE / 'tests/e2e/admin-state.py'), str(directory), mode],
                                      input=text, capture_output=True, text=True, check=False,
                                      env=dict(os.environ, PATH=f"{binary}:{os.environ['PATH']}"))
            baseline = directory / 'admin-baseline.json'
            other = 'public-other'
            for clients, peers, reasons in (
                    ({admin: good[admin]}, [admin], [retained_missing]),
                    (good, [admin], [retained_missing, peers_differ]),
                    ({**good, revoked: 'acceptance-one'}, [retained, admin],
                     [revoked_present, peers_differ, not_exact]),
                    (good, [retained, admin, revoked], [revoked_present, peers_differ]),
                    ({**good, other: 'Client 3'}, [retained, admin, other], [not_exact]),
                    ({retained: 'acceptance-two', other: 'Client 3'}, [retained, other], [not_exact]),
                    ({retained: 'acceptance-two'}, [retained], [not_exact]),
                    (good, [retained, admin, other], [peers_differ]),
                    ({revoked: 'acceptance-one', other: 'Client 3'}, [revoked],
                     [retained_missing, revoked_present, peers_differ, not_exact])):
                observed = run_state('admin-baseline', stdin(clients, peers))
                self.assertEqual(observed.returncode, 1)
                self.assertEqual(observed.stderr.splitlines(), reasons)
                self.assertFalse(baseline.exists())
            observed = run_state('admin-baseline', stdin(good, [retained, admin]))
            self.assertEqual((observed.returncode, observed.stderr), (0, ''))
            self.assertEqual(stat.S_IMODE(baseline.stat().st_mode), 0o600)
            self.assertIn('clients=2 peers=2 retained=present revoked=absent', observed.stdout)
            self.assertEqual(run_state('admin-check', stdin(good, [admin, retained])).returncode, 0)
            observed = run_state('admin-check', stdin({revoked: 'acceptance-one'}, [revoked]))
            self.assertEqual(observed.stderr.splitlines(), [
                retained_missing, revoked_present, 'native client state changed since its baseline'])
            for text, reason in ((stdin({admin: good[admin]}, [admin]), 'retained native client is missing'),
                                 (stdin(good, [retained, admin, revoked]), 'revoked native client is present'),
                                 (stdin({**good, revoked: 'acceptance-one'}, [retained, admin, revoked]),
                                  'revoked native client is present'),
                                 (stdin({**good, 'public-other': 'other'}, [retained, admin]), 'changed since its baseline'),
                                 (stdin(good, [retained]), 'changed since its baseline'),
                                 ('', 'did not return native client state'),
                                 ('not-json\nPEERS\n', 'did not return native client state')):
                observed = run_state('admin-check', text)
                self.assertEqual(observed.returncode, 1)
                self.assertIn(reason, observed.stderr)
                self.assertNotIn('public-', observed.stdout + observed.stderr)
                self.assertNotIn('synthetic-private', observed.stdout + observed.stderr)

    def test_last_server_check_precedes_the_final_stock_app_discovery(self):
        source = (PROFILE / 'tests/e2e/acceptance.sh').read_text()
        self.assertLess(source.rindex('native_admin admin-check'), source.rindex('native_app discover'))

    def test_capture_retains_failed_contention_unit_evidence(self):
        capture = load_module('amnezia_capture_priority_test', PROFILE / 'tests/e2e/failure-capture.py')
        with tempfile.TemporaryDirectory(dir='/tmp') as temporary:
            tools = Path(temporary)
            (tools / 'systemctl').write_text('#!/bin/sh\nprintf "unit %s\\n" "$*"\nexit 1\n')
            (tools / 'sudo').write_text('#!/bin/sh\nshift\nexec "$@"\n')
            (tools / 'journalctl').write_text('#!/bin/sh\nprintf "journal %s\\n" "$*"\necho "AssertionError: ordinary yard workload did not start"\n')
            for tool in tools.iterdir():
                tool.chmod(0o700)
            observed = subprocess.run(capture.PROBES['owner-power'], capture_output=True, text=True,
                                      env=dict(os.environ, PATH=f"{tools}:{os.environ['PATH']}"))
            self.assertEqual(observed.returncode, 0, observed.stderr)
            self.assertIn('subyard-amnezia-control.service', observed.stdout)
            self.assertIn('subyard-amnezia-priority-100.service', observed.stdout)
            self.assertIn('subyard-amnezia-priority-1000.service', observed.stdout)
            self.assertIn('ExecMainStatus', observed.stdout)
            self.assertIn('AssertionError: ordinary yard workload did not start', observed.stdout)
            self.assertTrue(capture.PRIORITY.search('ExecMainStatus=1'))
            self.assertFalse(capture.PRIORITY.search('private-canary Id=secret'))
            self.assertFalse(capture.PRIORITY.search('private-priority-canary'))

    def test_readiness_exec_preserves_result_and_bounded_stderr_without_retry(self):
        priority = load_module('amnezia_priority_exec_test', PROFILE / 'tests/e2e/cpu-priority.py')
        capture = load_module('amnezia_priority_exec_capture_test', PROFILE / 'tests/e2e/failure-capture.py')
        with tempfile.TemporaryDirectory(dir='/tmp') as temporary:
            root = Path(temporary)
            tool = root / 'incus'
            tool.write_text("#!" + sys.executable + "\n" + '''
import os,sys
from pathlib import Path
root=Path(os.environ['FIXTURE'])
with (root/'calls').open('a') as output: output.write('call\\n')
assert sys.argv[1:6] == ['exec','yard-vpn-e2e','--project','subyard-vpn-e2e','--']
sys.stderr.write('x'*20000+'\\nError: Failed connecting to agent: read vsock 192.0.2.1:8443: i/o timeout; token=private-canary\\n')
sys.exit(int(os.environ['RESULT']))
''')
            tool.chmod(0o700)
            for code in (0, 1, 124, 255):
                journal = io.StringIO()
                with self.subTest(code=code), mock.patch.dict(os.environ,
                        PATH=f"{root}:{os.environ['PATH']}", FIXTURE=temporary, RESULT=str(code)), \
                        contextlib.redirect_stderr(journal):
                    if code:
                        with self.assertRaises(subprocess.CalledProcessError) as failure:
                            priority.wait_marker('subyard-vpn-e2e', 'yard-vpn-e2e',
                                                 '/run/subyard-amnezia-priority-workload-100-0.pid')
                        self.assertEqual(failure.exception.returncode, code)
                        self.assertEqual(len(failure.exception.stderr), 4096)
                    else:
                        priority.wait_marker('subyard-vpn-e2e', 'yard-vpn-e2e',
                                             '/run/subyard-amnezia-priority-workload-100-0.pid')
                        self.assertEqual(journal.getvalue(), '')
                    if code:
                        record = json.loads(journal.getvalue().removeprefix('amnezia_priority_exec '))
                        self.assertGreater(record['stderr_bytes'], 20000)
                        self.assertTrue(record['stderr_truncated'])
                        public = '\n'.join(capture.priority_lines(journal.getvalue()))
                        self.assertIn(f'exit_code={code}', public)
                        self.assertIn('marker=subyard-amnezia-priority-workload-100-0.pid', public)
                        self.assertIn('Failed connecting to agent; read vsock; i/o timeout', public)
                        self.assertNotIn('private-canary', public)
                        self.assertNotIn('192.0.2.1', public)
            self.assertEqual((root / 'calls').read_text().splitlines(), ['call'] * 4)

    def test_readiness_exec_cancellation_stops_the_local_command(self):
        priority = load_module('amnezia_priority_exec_cancel_test', PROFILE / 'tests/e2e/cpu-priority.py')
        process = mock.MagicMock()
        process.__enter__.return_value = process
        process.stderr.read.side_effect = RuntimeError('CPU contention probe interrupted')
        with mock.patch.object(priority.subprocess, 'Popen', return_value=process), self.assertRaises(RuntimeError):
            priority.wait_marker('subyard-vpn-e2e', 'yard-vpn-e2e',
                                 '/run/subyard-amnezia-priority-workload-100-0.pid')
        process.kill.assert_called_once_with()

    def test_priority_exec_public_summary_rejects_unknown_payloads_and_masks_stderr(self):
        capture = load_module('amnezia_priority_exec_safe_test', PROFILE / 'tests/e2e/failure-capture.py')
        record = dict(project='subyard-work-e2e', instance='yard-work-e2e',
                      marker='subyard-amnezia-priority-workload-1000-1.pid', exit_code=255,
                      stderr_bytes=30, stderr_truncated=False, stderr='private-key-canary')
        def public(item):
            return list(capture.priority_lines('amnezia_priority_exec ' + json.dumps(item)))
        self.assertIn('[unrecognized or empty stderr redacted]', public(record)[1])
        self.assertNotIn('private-key-canary', str(public(record)))
        self.assertEqual(public(dict(record, project='private-canary', instance=None)), [])
        self.assertEqual(public(dict(record, marker='/private-canary')), [])
        self.assertEqual(list(capture.priority_lines('amnezia_priority_exec not-json')), [])

    def test_priority_summary_keeps_traceback_frames_and_last_exception_without_secrets(self):
        capture = load_module('amnezia_capture_traceback_test', PROFILE / 'tests/e2e/failure-capture.py')
        for exception, expected in (
                ("subprocess.CalledProcessError: Command '['secret-canary']' returned non-zero exit status 124.",
                 'subprocess.CalledProcessError: returned non-zero exit status 124.'),
                ('AssertionError', 'AssertionError'),
                ('RuntimeError: CPU contention probe interrupted', 'RuntimeError: CPU contention probe interrupted'),
                ('ValueError: secret-canary', 'ValueError'),
                ('subprocess.TimeoutExpired: private command timed out', 'subprocess.TimeoutExpired')):
            traceback = ('Id=subyard-amnezia-priority-100.service\n'
                         'private-canary Id=secret\nTraceback (most recent call last):\n'
                         '  File "/private-canary/cpu-priority.py", line 108, in main\n'
                         '    subprocess.run(secret_canary, check=True)\n'
                         '  File "/usr/lib/python3.13/subprocess.py", line 571, in run\n'
                         '    raise CalledProcessError(retcode, process.args)\n' + exception)
            with self.subTest(exception=exception):
                self.assertEqual(list(capture.priority_lines(traceback)), [
                    'Id=subyard-amnezia-priority-100.service',
                    'File "cpu-priority.py", line 108, in main', expected])
        self.assertEqual(list(capture.priority_lines('TypeError: private-canary\nValueError: secret-canary')),
                         ['ValueError'])

    def test_capture_rejects_unsafe_archives_and_caps_native_output(self):
        capture = load_module('amnezia_capture_test', PROFILE / 'tests/e2e/failure-capture.py')
        with tempfile.TemporaryDirectory(dir='/tmp') as temporary:
            directory = Path(temporary)
            path = directory / 'bad.tar'
            with tarfile.open(path, 'w') as archive:
                item = tarfile.TarInfo('../foreign')
                item.type = tarfile.SYMTYPE
                item.linkname = '/etc/passwd'
                archive.addfile(item)
            self.assertEqual(capture.validate(path), 1)
            incus = directory / 'incus'
            incus.write_text('''#!/bin/sh
case "$*" in
  *user.subyard.managed*) echo true ;;
  *) head -c 70000 /dev/zero ;;
esac
''')
            incus.chmod(0o700)
            for name in ('free', 'systemctl', 'journalctl'):
                stub = directory / name
                stub.write_text('#!/bin/sh\necho synthetic-native-state\n')
                stub.chmod(0o700)
            observed = subprocess.run(['python3', str(PROFILE / 'tests/e2e/failure-capture.py'), 'collect'],
                capture_output=True, timeout=10, env=dict(os.environ, PATH=str(directory) + ':' + os.environ['PATH']))
            self.assertEqual(observed.returncode, 0)
            self.assertLess(len(observed.stdout), 2097152)
            with tarfile.open(fileobj=io.BytesIO(observed.stdout)) as archive:
                self.assertLessEqual(archive.getmember('observe.stdout').size, capture.LIMIT)
                result = json.load(archive.extractfile('result.json'))
                self.assertTrue(result['probes']['observe']['truncated'])

    def test_capture_is_complete_with_failed_probes_and_publishes_only_masked_faults(self):
        capture = load_module('amnezia_capture_summary_test', PROFILE / 'tests/e2e/failure-capture.py')
        boot = ('8a1f6c1e-51d2-4b4c-9d55-2f0e7c3b9a10\n12.50 20.00\nprivate-boot-canary\n'
                'IDX BOOT ID                          FIRST ENTRY                 LAST ENTRY\n'
                ' -1 0123456789abcdef0123456789abcdef Sun 2026-11-29 15:20:01 UTC Sun 2026-11-29 15:27:44 UTC\n'
                '  0 fedcba9876543210fedcba9876543210 Sun 2026-11-29 15:27:50 UTC Sun 2026-11-29 15:28:44 UTC\n')
        kernel = ('[ 10.000000] eth0: link up 10.236.86.147\n'
                  '[ 20.000000] bash[4242]: segfault at 0 ip 00005f0a sp 00007ffd error 4 in bash[5f0a,1000+e0000]\n'
                  '[ 21.000000] vsock: peer 10.236.86.147 fe80::1:2 52:54:00:12:34:56 timed out\n'
                  '[ 22.000000] audit: private-kernel-canary\n')
        console = ('[    1.000000] Linux version 6.12\n[    2.000000] private-console-canary\n'
                   '[  300.000000] Kernel panic - not syncing: Fatal exception at 10.236.86.147\n')
        for steps, ran, expected in (('absent', True, 0), ('foreign', True, 1), ('absent', False, 1)):
            with self.subTest(steps=steps, ran=ran), tempfile.TemporaryDirectory(dir='/tmp') as temporary:
                directory = Path(temporary)
                tools = directory / 'bin'
                tools.mkdir()
                fixture = directory / 'fixture'
                (tools / 'incus').write_text(f'''#!/bin/sh
case "$*" in
  *user.subyard.managed*) echo true ;;
  *list-boots*) printf '%s' '{boot}' ;;
  console*) printf '%s' '{console}' ;;
  *sshd-session*) printf '1000\n900.5 vm sshd-session[7]: Accepted publickey for root from 10.236.86.147 port 2 ssh2\n960.1 vm sshd-session[7]: Timeout, client not responding from user root 10.236.86.147 port 2\n970.0 vm sshd[1]: private-sshd-canary\n' ;;
  *unattended-upgrades*) printf 'recent 42 apt-get\nlock apt-get\nunit apt-daily.service active\nprivate-native-canary 7\n' ;;
  *) echo private-native-canary; exit {0 if ran else 255} ;;
esac
''')
                (tools / 'sudo').write_text(f"#!/bin/sh\ncase \"$*\" in *priority*) shift; exec \"$@\" ;; esac\nprintf '%s' '{kernel}'\n")
                for name in ('free', 'systemctl', 'journalctl'):
                    (tools / name).write_text('#!/bin/sh\necho synthetic-native-state\n')
                for tool in tools.iterdir():
                    tool.chmod(0o700)
                (tools / 'journalctl').write_text('#!/bin/sh\necho "AssertionError: ordinary yard workload did not start"\necho private-priority-canary\n')
                env = dict(os.environ, PATH=f"{tools}:{os.environ['PATH']}")
                if steps == 'foreign':
                    # A recovery file without the private mode is never read: its probe did not run.
                    fixture.mkdir()
                    (fixture / '.marker').write_text('subyard-amnezia-e2e-v1\n')
                    (fixture / 'recovery.steps').write_text('private-steps\n')
                    (fixture / 'recovery.steps').chmod(0o644)
                    script = (f"import runpy,sys\nsys.argv=['capture','collect']\n"
                              f"g=runpy.run_path({str(PROFILE / 'tests/e2e/failure-capture.py')!r}, run_name='lib')\n"
                              f"g['PROBES']['steps']=['cat',{str(fixture / 'recovery.steps')!r}]\ng['collect']()\n")
                    observed = subprocess.run(['python3', '-c', script], capture_output=True, timeout=20, env=env)
                else:
                    observed = subprocess.run(['python3', str(PROFILE / 'tests/e2e/failure-capture.py'), 'collect'],
                                              capture_output=True, timeout=20, env=env)
                self.assertEqual(observed.returncode, 0, observed.stderr)
                archive = directory / 'failure.tar'
                archive.write_bytes(observed.stdout)
                archive.chmod(0o600)
                if not ran:
                    # A probe that ran and failed is evidence; one that never ran makes capture incomplete.
                    with tarfile.open(archive) as source:
                        result = json.load(source.extractfile('result.json'))
                    self.assertEqual(result['probes']['observe']['exit_code'], 255)
                    self.assertEqual(capture.validate(archive), 0)
                    result['probes']['observe']['exit_code'] = None
                    rebuilt = directory / 'rebuilt.tar'
                    with tarfile.open(archive) as source, tarfile.open(rebuilt, 'w') as target:
                        for item in source.getmembers():
                            data = source.extractfile(item).read()
                            if item.name == 'result.json':
                                data = json.dumps(result).encode()
                                item.size = len(data)
                            target.addfile(item, io.BytesIO(data))
                    archive = rebuilt
                self.assertEqual(capture.validate(archive), expected)
                if steps == 'foreign':
                    continue
                summary = subprocess.run(['python3', str(PROFILE / 'tests/e2e/failure-capture.py'), 'summary', str(archive)],
                                         capture_output=True, text=True, timeout=10)
                self.assertEqual(summary.returncode, 0, summary.stderr)
                lines = summary.stdout.splitlines()
                self.assertIn('amnezia_capture_owner_priority AssertionError: ordinary yard workload did not start', lines)
                self.assertNotIn('private-priority-canary', summary.stdout)
                self.assertIn('amnezia_capture_probe name=steps exit_code=None timed_out=False absent=True truncated=False', lines)
                self.assertIn('amnezia_capture_owner_kernel [ 20.000000] bash[4242]: segfault at 0 ip 00005f0a sp 00007ffd '
                              'error 4 in bash[5f0a,1000+e0000]', lines)
                self.assertIn('amnezia_capture_vpn_console [  300.000000] Kernel panic - not syncing: Fatal exception '
                              'at [address]', lines)
                self.assertEqual(sum(line.startswith('amnezia_capture_vpn_console') for line in lines), 1)
                self.assertIn('amnezia_capture_vpn_boot 8a1f6c1e-51d2-4b4c-9d55-2f0e7c3b9a10', lines)
                self.assertIn('amnezia_capture_vpn_boot   0 fedcba9876543210fedcba9876543210 Sun 2026-11-29 15:27:50 UTC '
                              'Sun 2026-11-29 15:28:44 UTC', lines)
                self.assertEqual(sum(line.startswith('amnezia_capture_vpn_boot') for line in lines), 5)
                self.assertEqual([line for line in lines if line.startswith('amnezia_capture_vpn_sshd')],
                                 ['amnezia_capture_vpn_sshd age_s=100 event=accepted',
                                  'amnezia_capture_vpn_sshd age_s=40 event=timeout'])
                self.assertEqual([line for line in lines if line.startswith('amnezia_capture_vpn_process')],
                                 ['amnezia_capture_vpn_process recent 42 apt-get', 'amnezia_capture_vpn_process lock apt-get',
                                  'amnezia_capture_vpn_process unit apt-daily.service active'])
                self.assertIn('amnezia_capture_owner_kernel [ 21.000000] vsock: peer [address] [address] [address] timed out', lines)
                self.assertNotRegex(summary.stdout, r'[0-9]{1,3}(\.[0-9]{1,3}){3}')
                for private in ('private-boot-canary', 'private-native-canary', 'private-kernel-canary', 'private-sshd-canary',
                                'private-console-canary', 'link up'):
                    self.assertNotIn(private, summary.stdout)

    def test_capture_refuses_unowned_instances(self):
        with tempfile.TemporaryDirectory(dir='/tmp') as temporary:
            directory = Path(temporary)
            incus = directory / 'incus'
            incus.write_text('''#!/bin/sh
printf '%s\\n' "$*" >> "$CALLS"
echo false
''')
            incus.chmod(0o700)
            calls = directory / 'calls'
            observed = subprocess.run(['python3', str(PROFILE / 'tests/e2e/failure-capture.py'), 'collect'],
                capture_output=True, timeout=10,
                env=dict(os.environ, PATH=str(directory) + ':' + os.environ['PATH'], CALLS=str(calls)))
            self.assertEqual(observed.returncode, 0)
            self.assertEqual(calls.read_text().splitlines(), [
                'config get yard-vpn-e2e user.subyard.managed --project subyard-vpn-e2e'])
            with tarfile.open(fileobj=io.BytesIO(observed.stdout)) as archive:
                result = json.load(archive.extractfile('result.json'))
                self.assertFalse(result['owned'])
                self.assertEqual(result['probes']['observe']['exit_code'], None)
                self.assertEqual(archive.extractfile('state.stdout').read(), b'')

    def test_recovery_steps_keep_failure_codes_and_deadlines(self):
        source = (PROFILE / 'tests/e2e/owner.sh').read_text()
        function = 'recovery_step() {' + source.split('recovery_step() {', 1)[1].split('case "$phase" in', 1)[0]
        with tempfile.TemporaryDirectory(dir='/tmp') as temporary:
            script = 'set -euo pipefail\nfixture=$1\ninstall -m 0600 /dev/null "$fixture/recovery.steps"\n' + function
            script += '\nrecovery_step refused 30 bash -c "exit 1" || test "$?" = 1\n'
            script += 'recovery_step stalled 0.1 sleep 60\n'
            observed = subprocess.run(['bash', '-c', script, '_', temporary], capture_output=True, timeout=30)
            self.assertEqual(observed.returncode, 124)
            steps = (Path(temporary) / 'recovery.steps').read_text()
            self.assertRegex(steps, r'step=refused state=end duration_seconds=[0-9]+ exit=1')
            self.assertIn('step=stalled state=start limit_seconds=0.1', steps)
            self.assertRegex(steps, r'step=stalled state=end duration_seconds=[0-9]+ exit=124')


class AdministrativeRepeatDownTest(unittest.TestCase):
    def test_running_fixture_waits_for_agent_before_repeating_down(self):
        owner = (PROFILE / 'tests/e2e/owner.sh').read_text()
        functions = owner[owner.index('yard() {'):owner.index('verify_resources() {')]
        phase = re.search(r'\n  admin-down(?:\|admin-down-check)?\)\n(.*?)\n    ;;', owner, re.S).group(1)
        host = (PROFILE.parents[2] / 'scripts/lib/host.sh').read_text()
        readiness = host[host.index('incus_wait_instance_agent() {'):host.index('incus_project_has_isolated_images() {')]
        for scenario, expected in (('ready', 0), ('timeout', 1), ('cancel', -signal.SIGTERM)):
            with self.subTest(scenario=scenario), tempfile.TemporaryDirectory(dir='/tmp') as temporary:
                root = Path(temporary)
                binary = root / 'bin'
                binary.mkdir(mode=0o700)
                driver = binary / 'driver'
                driver.write_text('''#!/usr/bin/python3
import os,signal,sys
from pathlib import Path
root=Path(os.environ['FIXTURE_ROOT'])
name=Path(sys.argv[0]).name
with (root/'calls').open('a') as stream: stream.write(name+'\\n')
if name=='yard':
    assert sys.argv[1:]==['-Y','vpn-e2e','vpn-admin','down','--yes']
    if not (root/'booting').exists():
        (root/'booting').touch()
    elif not (root/'ready').exists():
        sys.exit(97)
elif name=='incus':
    assert sys.argv[1:]==['exec','yard-vpn-e2e','--project','subyard-vpn-e2e','--','true']
    if os.environ['SCENARIO']=='cancel':
        os.kill(int(os.environ['OWNER_SHELL_PID']),signal.SIGTERM)
        sys.exit(1)
    count=(root/'calls').read_text().splitlines().count('incus')
    if os.environ['SCENARIO']=='ready' and count>=2:
        (root/'ready').touch()
    elif not (root/'ready').exists():
        sys.exit(1)
else:
    sys.exit(98)
''')
                driver.chmod(0o700)
                (binary / 'yard').symlink_to(driver)
                (binary / 'incus').symlink_to(driver)
                script = ('set -euo pipefail\nphase=admin-down\nexport OWNER_SHELL_PID=$BASHPID\n'
                          'verify_enabled() { :; }\n' + readiness + functions + '\n' + phase)
                observed = subprocess.run(['bash', '-c', script], capture_output=True, text=True, timeout=8,
                    env=dict(PATH=str(binary)+':/usr/bin:/bin', YARD_BIN=str(binary/'yard'),
                             FIXTURE_ROOT=str(root), SCENARIO=scenario,
                             SUBYARD_INCUS_AGENT_WAIT_TIMEOUT='3' if scenario == 'ready' else '1'))
                self.assertEqual(observed.returncode, expected, observed.stdout + observed.stderr)
                calls = (root / 'calls').read_text().splitlines()
                self.assertEqual(calls[0], 'yard')
                self.assertIn('incus', calls)
                self.assertEqual(calls.count('yard'), 2 if scenario == 'ready' else 1)
                if scenario == 'ready':
                    self.assertEqual(calls[-1], 'yard')
                    self.assertTrue((root / 'ready').exists())


class OwnerHandlerTest(unittest.TestCase):
    def setUp(self):
        values = {
            'SUBYARD_ENGINE_CONTEXT': '1', 'EXCLUSIVE_ENVIRONMENT_PROFILE': 'amnezia',
            'YARD_KIND': 'vm', 'YARD_NAME': 'personal-vpn',
            'ENVIRONMENT_PROFILES': 'amnezia', 'SUBYARD_RESOURCE_MODE': 'prepare',
            'RESOURCE_VPN_IPV4': '', 'RESOURCE_VPN_INTERFACE': '', 'RESOURCE_AWG_PORT': '51820',
        }
        patch = mock.patch.dict(os.environ, values)
        patch.start()
        self.addCleanup(patch.stop)
        handler.YARD = 'yard-personal-vpn'
        handler.PROJECT = 'subyard-personal-vpn'

    def instance(self):
        return {'name': handler.YARD, 'project': handler.PROJECT,
                'type': 'virtual-machine', 'status': 'Running',
                'config': {}, 'devices': {},
                'expanded_devices': {'eth0': {'type': 'nic', 'ipv4.address': '10.80.0.10'}}}

    @contextlib.contextmanager
    def admin_handler(self):
        with mock.patch.object(handler, 'ADMIN', True), \
                mock.patch.object(handler, 'DEVICE', 'amnezia-admin'), \
                mock.patch.object(handler, 'KEY', 'user.subyard.resource.amnezia-admin'):
            yield

    @contextlib.contextmanager
    def xray_handler(self):
        with mock.patch.object(handler, 'XRAY', True), \
                mock.patch.object(handler, 'DEVICE', 'amnezia-xray'), \
                mock.patch.object(handler, 'KEY', 'user.subyard.resource.amnezia-xray'):
            yield

    def test_admin_custom_port_targets_guest_ssh_and_requires_management_ready(self):
        os.environ.update(RESOURCE_VPN_IPV4='10.20.30.40', RESOURCE_VPN_INTERFACE='eth0', RESOURCE_VPN_ADMIN_PORT='22999')
        instance = self.instance()
        links = [{'flags': ['UP'], 'addr_info': [{'local': '10.20.30.40'}]}]
        with self.admin_handler(), mock.patch.object(handler, 'run', return_value=result(json.dumps(links).encode())):
            _, _, port, device = handler.endpoint(instance)
            self.assertEqual(port, '22999')
            self.assertEqual(device['listen'], 'tcp:10.20.30.40:22999')
            self.assertEqual(device['connect'], 'tcp:10.80.0.10:22')
            instance['devices'][handler.DEVICE] = device
            instance['config'][handler.KEY] = handler.fingerprint(device)
            with mock.patch.object(handler, 'runtime_status', return_value=dict(management_ready=False, ready=True, enabled=True)) as status:
                self.assertFalse(handler.ready(instance))
                status.assert_called_once_with(instance, management_only=True)
            with mock.patch.object(handler, 'runtime_status', return_value=dict(management_ready=True, ready=False, enabled=False)) as status:
                self.assertTrue(handler.ready(instance))
                status.assert_called_once_with(instance, management_only=True)

    def test_stopped_admin_route_is_not_ready_and_down_never_reaches_guest(self):
        os.environ.update(SUBYARD_RESOURCE_MODE='apply', SUBYARD_RESOURCE_ACTION='down', SUBYARD_OPERATION_ID='op-test',
                          RESOURCE_VPN_IPV4='10.20.30.40', RESOURCE_VPN_INTERFACE='eth0')
        instance = self.instance()
        instance['status'] = 'Stopped'
        device = dict(type='proxy', bind='host', nat='true', listen='tcp:10.20.30.40:2226', connect='tcp:10.80.0.10:22')
        with self.admin_handler():
            instance['devices'][handler.DEVICE] = device
            instance['config'][handler.KEY] = handler.fingerprint(device)
            links = [{'flags': ['UP'], 'addr_info': [{'local': '10.20.30.40'}]}]
            with mock.patch.object(handler, 'run', return_value=result(json.dumps(links).encode())), \
                    mock.patch.object(handler, 'guest', side_effect=AssertionError('stopped admin guest accessed')):
                self.assertFalse(handler.ready(instance))
            with mock.patch.object(handler, 'inspect', return_value=instance), \
                    mock.patch.object(handler, 'guest', side_effect=AssertionError('admin down changed guest')), \
                    mock.patch.object(handler, 'remove_ingress') as remove, \
                    mock.patch.object(sys, 'argv', ['vpn-admin', 'down']):
                self.assertEqual(handler.main(), 0)
            self.assertEqual(remove.call_args_list, [mock.call(retain_pending=True), mock.call()])

    def test_disabled_status_with_unset_endpoint_is_read_only(self):
        os.environ.update(SUBYARD_RESOURCE_MODE='apply', SUBYARD_RESOURCE_ACTION='status',
                          SUBYARD_OPERATION_ID='op-test')
        del os.environ['RESOURCE_AWG_PORT']  # as in a registration from before 0.39.0
        with mock.patch.object(handler, 'inspect', return_value=self.instance()), \
                mock.patch.object(handler, 'runtime_status', return_value={'ready': False, 'running': False, 'enabled': False}), \
                mock.patch.object(handler, 'incus', side_effect=AssertionError('status wrote Incus state')), \
                mock.patch.object(sys, 'argv', ['awg', 'status']), io.StringIO() as output, contextlib.redirect_stdout(output):
            self.assertEqual(handler.main(), 0)
            status = json.loads(output.getvalue())
        self.assertFalse(status['ready'])
        self.assertFalse(status['ingress'])
        self.assertFalse(status['network_enabled'])
        self.assertFalse(status['vpn_installed'])
        self.assertFalse(status['vpn_running'])
        self.assertEqual(status['management'], dict(application='AmneziaVPN', host='', port=2226, user='amnezia'))
        self.assertIsNone(status['vpn_port'])

    def test_stopped_runtime_status_has_management_and_native_vpn_facts(self):
        instance = self.instance()
        instance['status'] = 'Stopped'
        with mock.patch.object(handler, 'guest', side_effect=AssertionError('stopped guest accessed')):
            self.assertEqual(handler.runtime_status(instance), dict(ready=False, running=False, enabled=False,
                management_ready=False, vpn_installed=False, vpn_running=False, xray_enabled=False,
                xray_active=False, xray_installed=False, xray_running=False))
            self.assertFalse(handler.runtime_status(instance, management_only=True)['management_ready'])
        instance['status'] = 'Running'
        for management_only, command in ((False, 'observe'), (True, 'observe-management')):
            response = dict(management_ready=True) if management_only else dict(ready=True, enabled=True)
            with mock.patch.object(handler, 'guest', return_value=result(json.dumps(response).encode())) as guest:
                self.assertEqual(handler.runtime_status(instance, management_only=management_only), response)
                guest.assert_called_once_with('python3', handler.RUNTIME, command)

    def test_admin_down_on_stopped_vm_assesses_only_owned_route(self):
        instance = self.instance()
        instance['status'] = 'Stopped'
        device = dict(type='proxy', bind='host', nat='true', listen='tcp:10.20.30.40:2226', connect='tcp:10.80.0.10:22')
        admin_key = 'user.subyard.resource.amnezia-admin'
        instance['devices']['amnezia-admin'] = device
        instance['config'][admin_key] = handler.fingerprint(device)
        with mock.patch.object(handler, 'ADMIN', True), \
                mock.patch.object(handler, 'DEVICE', 'amnezia-admin'), \
                mock.patch.object(handler, 'KEY', admin_key), \
                mock.patch.object(handler, 'inspect', return_value=instance), \
                mock.patch.object(handler, 'guest', side_effect=AssertionError('stopped guest accessed')), \
                mock.patch.object(handler, 'incus', side_effect=AssertionError('assessment changed route')), \
                contextlib.redirect_stdout(io.StringIO()) as output:
            handler.prepare('down')
        assessment = json.loads(output.getvalue())
        self.assertTrue(assessment['changed'])
        self.assertEqual([step['id'] for step in assessment['steps']], ['ingress'])

    def test_up_on_stopped_vm_is_refused_without_guest_access(self):
        instance = self.instance()
        instance['status'] = 'Stopped'
        os.environ.update(RESOURCE_VPN_IPV4='10.20.30.40', RESOURCE_VPN_INTERFACE='eth0')
        for mode in (contextlib.nullcontext, self.xray_handler):
            with self.subTest(mode=mode.__name__), mode(), \
                    mock.patch.object(handler, 'inspect', return_value=instance), \
                    mock.patch.object(handler, 'guest', side_effect=AssertionError('stopped guest accessed')), \
                    mock.patch.object(handler, 'runtime_status', side_effect=AssertionError('stopped guest probed')):
                with self.assertRaisesRegex(RuntimeError, 'start the dedicated VPN yard'):
                    handler.prepare('up')

    def test_custom_udp_port_is_preserved_at_guest_boundary(self):
        os.environ.update(RESOURCE_VPN_IPV4='10.20.30.40', RESOURCE_VPN_INTERFACE='eth0', RESOURCE_AWG_PORT='51999')
        links = [{'flags': ['UP'], 'addr_info': [{'local': '10.20.30.40'}]}]
        with mock.patch.object(handler, 'run', return_value=result(json.dumps(links).encode())):
            _, _, port, device = handler.endpoint(self.instance())
        self.assertEqual(port, '51999')
        self.assertEqual(device['listen'], 'udp:10.20.30.40:51999')
        self.assertEqual(device['connect'], 'udp:10.80.0.10:51999')

    def test_native_v2_verifier_reads_real_service_and_ingress_postconditions(self):
        instance = self.instance()
        want = {'type': 'proxy', 'bind': 'host', 'nat': 'true',
                'listen': 'udp:10.20.30.40:51820', 'connect': 'udp:10.80.0.10:51820'}
        instance['devices'][handler.DEVICE] = want
        instance['config'][handler.KEY] = handler.fingerprint(want)
        os.environ.update(RESOURCE_VPN_IPV4='10.20.30.40', RESOURCE_VPN_INTERFACE='eth0',
                          SUBYARD_RESOURCE_MODE='verify')
        with mock.patch.object(handler, 'inspect', return_value=instance), \
                mock.patch.object(handler, 'endpoint', return_value=('10.20.30.40', 'eth0', '51820', want)), \
                mock.patch.object(handler, 'collisions'), \
                mock.patch.object(handler, 'runtime_status', return_value={'ready': True, 'running': True, 'enabled': True}), \
                mock.patch.object(handler, 'incus', side_effect=AssertionError('verify wrote owner state')), \
                mock.patch.object(handler, 'guest', return_value=result()) as guest, \
                mock.patch.object(sys, 'argv', ['awg', 'up']), \
                contextlib.redirect_stdout(io.StringIO()) as output:
            self.assertEqual(handler.main(), 0)
        converged = json.loads(output.getvalue())
        self.assertEqual(converged['schema'], 'yard.resource-action-assessment.v2')
        self.assertFalse(converged['changed'])
        self.assertTrue(all(step['decision'] == 'skip' and step['observed'] == step['desired']
                            for step in converged['steps']))
        guest.assert_called_once_with('find', '/srv/workspaces', '-mindepth', '1', '-maxdepth', '1', '-print', '-quit')
        with mock.patch.object(handler, 'inspect', return_value=instance), \
                mock.patch.object(handler, 'endpoint', return_value=('10.20.30.40', 'eth0', '51820', want)), \
                mock.patch.object(handler, 'collisions'), \
                mock.patch.object(handler, 'runtime_status', return_value={'ready': False, 'running': True, 'enabled': True}), \
                mock.patch.object(handler, 'guest', return_value=result()), \
                contextlib.redirect_stdout(io.StringIO()) as output:
            handler.prepare('up')
        divergent = json.loads(output.getvalue())
        self.assertTrue(divergent['changed'])
        self.assertEqual(divergent['binding'], converged['binding'])
        self.assertEqual([step['decision'] for step in divergent['steps']], ['apply', 'skip'])

    def test_stopped_yard_without_route_allows_endpoint_authoring_and_down(self):
        instance = self.instance()
        instance['status'] = 'Stopped'
        # An inert startup intent left by an earlier release does not matter.
        instance['config']['user.subyard.startup.amnezia-vpn'] = 'pending'
        with mock.patch.object(handler, 'inspect', return_value=instance), \
                mock.patch.object(handler, 'guest', side_effect=AssertionError('stopped guest accessed')), \
                mock.patch.object(handler, 'runtime_status', side_effect=AssertionError('stopped guest probed')), \
                contextlib.redirect_stdout(io.StringIO()) as output:
            handler.prepare('down')
        self.assertFalse(json.loads(output.getvalue())['changed'])
        os.environ.update(SUBYARD_RESOURCE_MODE='apply', SUBYARD_RESOURCE_ACTION='down',
                          SUBYARD_OPERATION_ID='op-test')
        with mock.patch.object(handler, 'inspect', return_value=instance), \
                mock.patch.object(handler, 'guest', side_effect=AssertionError('stopped guest accessed')), \
                mock.patch.object(sys, 'argv', ['awg', 'down']):
            self.assertEqual(handler.main(), 0)

    def test_unselected_up_and_malformed_arguments_never_reach_target(self):
        os.environ['ENVIRONMENT_PROFILES'] = ''
        with mock.patch.object(handler, 'inspect', side_effect=AssertionError('unselected yard inspected')), \
                mock.patch.object(sys, 'argv', ['awg', 'up']):
            with self.assertRaisesRegex(RuntimeError, 'selected'):
                handler.main()
        with mock.patch.object(sys, 'argv', ['awg', 'up', 'extra']), contextlib.redirect_stderr(io.StringIO()):
            self.assertEqual(handler.main(), 2)

    def test_unselected_dedicated_down_prepares_read_only_and_stops_runtime(self):
        os.environ['ENVIRONMENT_PROFILES'] = ''
        instance = self.instance()
        with mock.patch.object(handler, 'inspect', return_value=instance), \
                mock.patch.object(handler, 'runtime_status', return_value={'ready': True, 'running': True, 'enabled': True}), \
                mock.patch.object(handler, 'incus', side_effect=AssertionError('prepare mutated Incus')), \
                mock.patch.object(handler, 'guest', side_effect=AssertionError('prepare stopped guest')), \
                mock.patch.object(sys, 'argv', ['awg', 'down']), \
                contextlib.redirect_stdout(io.StringIO()) as output:
            self.assertEqual(handler.main(), 0)
        assessment = json.loads(output.getvalue())
        self.assertTrue(assessment['changed'])
        self.assertEqual(assessment['action'], 'down')

        os.environ.update(SUBYARD_RESOURCE_MODE='apply', SUBYARD_RESOURCE_ACTION='down',
                          SUBYARD_OPERATION_ID='op-test')
        with mock.patch.object(handler, 'inspect', return_value=instance), \
                mock.patch.object(handler, 'guest') as guest, \
                mock.patch.object(sys, 'argv', ['awg', 'down']):
            self.assertEqual(handler.main(), 0)
        guest.assert_called_once_with('python3', handler.RUNTIME, 'down', timeout=20)

    def test_live_route_requires_durable_service_enablement(self):
        instance = self.instance()
        device = {'type': 'proxy', 'bind': 'host', 'nat': 'true',
                  'listen': 'udp:10.20.30.40:51820', 'connect': 'udp:10.80.0.10:51820'}
        instance['devices'][handler.DEVICE] = device
        instance['config'][handler.KEY] = handler.fingerprint(device)
        with mock.patch.object(handler, 'endpoint', return_value=('', '', '', device)), \
                mock.patch.object(handler, 'runtime_status', return_value={'ready': True, 'enabled': False}):
            self.assertFalse(handler.ready(instance))

    def test_xray_publishes_tcp_host_port_and_refuses_guest_ssh_port(self):
        os.environ.update(RESOURCE_VPN_IPV4='10.20.30.40', RESOURCE_VPN_INTERFACE='eth0')
        links = [{'flags': ['UP'], 'addr_info': [{'local': '10.20.30.40'}]}]
        with self.xray_handler(), mock.patch.object(handler, 'run', return_value=result(json.dumps(links).encode())):
            # A yard registered before XRay has no port: refuse before opening a route security rejects.
            with self.assertRaisesRegex(RuntimeError, 'RESOURCE_XRAY_PORT is not set; set it with yard -Y .* config set RESOURCE_XRAY_PORT PORT --scope yard'):
                handler.endpoint(self.instance())
            os.environ['RESOURCE_XRAY_PORT'] = '443'
            _, _, port, device = handler.endpoint(self.instance())
            self.assertEqual(port, '443')
            self.assertEqual(device['listen'], 'tcp:10.20.30.40:443')
            self.assertEqual(device['connect'], 'tcp:10.80.0.10:443')
            os.environ['RESOURCE_XRAY_PORT'] = '80'
            self.assertEqual(handler.endpoint(self.instance())[2], '80')
            for value in ('22', '0', '65536', '0443', ''):
                os.environ['RESOURCE_XRAY_PORT'] = value
                with self.subTest(port=value), self.assertRaisesRegex(RuntimeError, 'RESOURCE_XRAY_PORT'):
                    handler.endpoint(self.instance())
        os.environ['RESOURCE_AWG_PORT'] = '443'
        with mock.patch.object(handler, 'run', return_value=result(json.dumps(links).encode())), \
                self.assertRaisesRegex(RuntimeError, 'RESOURCE_AWG_PORT must be in 1024..65535'):
            handler.endpoint(self.instance())

    def test_up_prepare_reports_every_independent_refusal(self):
        os.environ.update(RESOURCE_VPN_IPV4='0.0.0.0', RESOURCE_VPN_INTERFACE='bad name!', RESOURCE_XRAY_PORT='22')
        instance = self.instance()
        with self.xray_handler(), mock.patch.object(handler, 'inspect', return_value=instance), \
                mock.patch.object(handler, 'runtime_status', side_effect=json.JSONDecodeError('bad', '', 0)), \
                mock.patch.object(handler, 'collisions', side_effect=AssertionError('collisions need a valid endpoint')), \
                mock.patch.object(handler, 'guest', return_value=result(b'/srv/workspaces/project\n')):
            with self.assertRaises(RuntimeError) as caught:
                handler.prepare('up')
        message = str(caught.exception)
        for refusal in ('RESOURCE_VPN_IPV4 must be the exact owner IPv4', 'RESOURCE_VPN_INTERFACE is required',
                        'RESOURCE_XRAY_PORT must not be 22', 'VPN cannot run in a yard containing work projects',
                        'management could not read state (JSONDecodeError)'):
            self.assertIn(refusal, message)
        self.assertLess(message.index('RESOURCE_VPN_IPV4'), message.index('work projects'))

    def test_xray_lifecycle_uses_its_own_guest_state_and_route(self):
        os.environ.update(RESOURCE_VPN_IPV4='10.20.30.40', RESOURCE_VPN_INTERFACE='eth0', RESOURCE_XRAY_PORT='443',
                          SUBYARD_RESOURCE_MODE='apply', SUBYARD_OPERATION_ID='op-test')
        want = {'type': 'proxy', 'bind': 'host', 'nat': 'true',
                'listen': 'tcp:10.20.30.40:443', 'connect': 'tcp:10.80.0.10:443'}
        instance = self.instance()
        instance['devices']['amnezia-xray'] = want
        instance['config']['user.subyard.resource.amnezia-xray'] = handler.fingerprint(want)
        with self.xray_handler(), mock.patch.object(handler, 'endpoint', return_value=('10.20.30.40', 'eth0', '443', want)):
            for status, expected in ((dict(ready=True, enabled=True, xray_enabled=False), False),
                                     (dict(ready=True, enabled=False, xray_enabled=True), True),
                                     (dict(ready=False, enabled=False, xray_enabled=True), False)):
                with self.subTest(status=status), mock.patch.object(handler, 'runtime_status', return_value=status):
                    self.assertEqual(handler.ready(instance), expected)
            os.environ['SUBYARD_RESOURCE_ACTION'] = 'up'
            with mock.patch.object(handler, 'inspect', return_value=instance), \
                    mock.patch.object(handler, 'collisions') as collisions, \
                    mock.patch.object(handler, 'ensure_ingress') as ensure, \
                    mock.patch.object(handler, 'ready', return_value=True), \
                    mock.patch.object(handler, 'guest') as guest, \
                    mock.patch.object(sys, 'argv', ['xray', 'up']):
                self.assertEqual(handler.main(), 0)
            collisions.assert_called_once_with(want)
            ensure.assert_called_once_with(want)
            guest.assert_called_once_with('python3', handler.RUNTIME, 'xray-up', '--endpoint', '10.20.30.40', '--port', '443')
            os.environ['SUBYARD_RESOURCE_ACTION'] = 'down'
            with mock.patch.object(handler, 'inspect', return_value=instance), \
                    mock.patch.object(handler, 'remove_ingress') as remove, \
                    mock.patch.object(handler, 'guest') as guest, \
                    mock.patch.object(sys, 'argv', ['xray', 'down']):
                self.assertEqual(handler.main(), 0)
            self.assertEqual(remove.call_args_list, [mock.call(retain_pending=True), mock.call()])
            guest.assert_called_once_with('python3', handler.RUNTIME, 'xray-down', timeout=20)
            os.environ['SUBYARD_RESOURCE_ACTION'] = 'status'
            with mock.patch.object(handler, 'inspect', return_value=instance), \
                    mock.patch.object(handler, 'runtime_status', return_value=dict(
                        ready=True, enabled=False, xray_enabled=True, xray_installed=True, xray_running=True)), \
                    mock.patch.object(sys, 'argv', ['xray', 'status']), \
                    io.StringIO() as output, contextlib.redirect_stdout(output):
                self.assertEqual(handler.main(), 0)
                report = json.loads(output.getvalue())
        self.assertEqual({key: report[key] for key in ('ready', 'network_enabled', 'ingress', 'xray_installed', 'xray_running', 'xray_port')},
                         dict(ready=True, network_enabled=True, ingress=True, xray_installed=True, xray_running=True, xray_port=443))

    def test_xray_assessment_describes_tcp_route_and_its_boundary(self):
        os.environ.update(RESOURCE_VPN_IPV4='10.20.30.40', RESOURCE_VPN_INTERFACE='eth0')
        want = {'type': 'proxy', 'bind': 'host', 'nat': 'true',
                'listen': 'tcp:10.20.30.40:443', 'connect': 'tcp:10.80.0.10:443'}
        with self.xray_handler(), mock.patch.object(handler, 'inspect', return_value=self.instance()), \
                mock.patch.object(handler, 'endpoint', return_value=('10.20.30.40', 'eth0', '443', want)), \
                mock.patch.object(handler, 'collisions'), \
                mock.patch.object(handler, 'runtime_status', return_value=dict(ready=True, enabled=True, xray_enabled=False)), \
                mock.patch.object(handler, 'guest', return_value=result()), \
                contextlib.redirect_stdout(io.StringIO()) as output:
            handler.prepare('up')
        assessment = json.loads(output.getvalue())
        self.assertEqual([step['decision'] for step in assessment['steps']], ['apply', 'apply'])
        self.assertIn('Publish TCP 10.20.30.40:443 on eth0 to tcp:10.80.0.10:443', assessment['consequences'][1])

    def test_xray_collision_with_owner_tcp_listener_and_administrative_route(self):
        want = {'type': 'proxy', 'bind': 'host', 'nat': 'true',
                'listen': 'tcp:10.20.30.40:443', 'connect': 'tcp:10.80.0.10:443'}
        with self.xray_handler():
            with mock.patch.object(handler, 'run', return_value=result(b'LISTEN 0 511 0.0.0.0:443 0.0.0.0:*\n')) as run:
                with self.assertRaisesRegex(RuntimeError, 'owner TCP port is already bound'):
                    handler.collisions(want)
            self.assertEqual(run.call_args.args[:2], ('ss', '-Hltn'))
            admin = {'type': 'proxy', 'bind': 'host', 'nat': 'true',
                     'listen': 'tcp:10.20.30.40:443', 'connect': 'tcp:10.80.0.10:22'}
            with mock.patch.object(handler, 'run', return_value=result()), \
                    mock.patch.object(handler, 'query', return_value=[
                        {'name': handler.YARD, 'project': handler.PROJECT, 'expanded_devices': {'amnezia-admin': admin}}]):
                with self.assertRaisesRegex(RuntimeError, 'another Incus proxy'):
                    handler.collisions(want)
            udp = dict(want, listen='udp:10.20.30.40:443')
            with mock.patch.object(handler, 'run', return_value=result()), \
                    mock.patch.object(handler, 'query', side_effect=lambda path: (
                        [{'name': handler.YARD, 'project': handler.PROJECT, 'expanded_devices': {'amnezia-vpn': udp}}]
                        if path.startswith('/1.0/instances') else [])):
                handler.collisions(want)

    def test_owner_collision_and_foreign_proxy_are_rejected(self):
        want = {'type': 'proxy', 'bind': 'host', 'nat': 'true',
                'listen': 'udp:10.20.30.40:51820', 'connect': 'udp:10.80.0.10:51820'}
        with mock.patch.object(handler, 'run', return_value=result(b'udp UNCONN 0 0 10.20.30.40:51820 0.0.0.0:*\n')):
            with self.assertRaisesRegex(RuntimeError, 'already bound'):
                handler.collisions(want)
        for protocol in ('tcp', 'udp'):
            mapped = dict(want, listen=protocol + ':10.20.30.40:51820')
            with mock.patch.object(handler, 'run', return_value=result(
                    b'LISTEN 0 128 [::ffff:10.20.30.40]:51820 [::]:*\n')):
                with self.assertRaisesRegex(RuntimeError, 'already bound'):
                    handler.collisions(mapped)

        def foreign_proxy(*args, **_):
            if args[0] == 'ss':
                return result()
            raise AssertionError(args)

        with mock.patch.object(handler, 'run', side_effect=foreign_proxy), \
                mock.patch.object(handler, 'query', return_value=[
                    {'name': 'other', 'project': 'other', 'expanded_devices': {'route': want}}]):
            with self.assertRaisesRegex(RuntimeError, 'another Incus proxy'):
                handler.collisions(want)
        for listener in ('udp:10.20.30.40:51819-51821',
                         'udp:0.0.0.0:51700,51820', 'udp:[::]:51819,51820-51822'):
            with self.subTest(listener=listener):
                foreign = want | {'listen': listener}
                with mock.patch.object(handler, 'run', side_effect=foreign_proxy), \
                        mock.patch.object(handler, 'query', return_value=[
                            {'name': 'other', 'project': 'other', 'expanded_devices': {'route': foreign}}]):
                    with self.assertRaisesRegex(RuntimeError, 'another Incus proxy'):
                        handler.collisions(want)
        foreign = {'type': 'proxy', 'bind': 'instance',
                   'listen': 'udp:0.0.0.0:51700,51819-51821',
                   'connect': 'udp:127.0.0.1:51820'}
        with mock.patch.object(handler, 'run', side_effect=foreign_proxy), \
                mock.patch.object(handler, 'query', side_effect=lambda path: (
                    [{'name': 'other', 'project': 'other', 'expanded_devices': {'route': foreign}}]
                    if path == '/1.0/instances?recursion=1&all-projects=true' else [])):
            handler.collisions(want)
        with mock.patch.object(handler, 'run', side_effect=foreign_proxy), \
                mock.patch.object(handler, 'query', side_effect=lambda path: (
                    [] if path == '/1.0/instances?recursion=1&all-projects=true' else
                    [{'name': 'incusbr0', 'managed': True}] if path == '/1.0/networks?recursion=1' else
                    [{'listen_address': '10.20.30.40', 'config': {}, 'ports': [
                        {'protocol': 'udp', 'listen_port': '51700,51819-51821'}]}])):
            with self.assertRaisesRegex(RuntimeError, 'network forward'):
                handler.collisions(want)
        instance = self.instance()
        instance['devices'][handler.DEVICE] = want
        instance['config'][handler.KEY] = 'v1:' + '0' * 64
        with self.assertRaisesRegex(RuntimeError, 'foreign or modified'):
            handler.owned(instance)

    def test_pending_route_recovers_and_rollback_removes_only_its_device(self):
        state = self.instance()
        foreign = {'type': 'proxy', 'listen': 'tcp:127.0.0.1:2022'}
        state['devices']['foreign'] = foreign
        state['expanded_devices']['foreign'] = foreign
        state['config'][handler.KEY] = 'v1:pending:' + 'a' * 64
        want = {'type': 'proxy', 'bind': 'host', 'nat': 'true',
                'listen': 'udp:10.20.30.40:51820', 'connect': 'udp:10.80.0.10:51820'}
        writes = []

        def incus(*args, **_):
            writes.append(args)
            if args[:3] == ('config', 'unset', handler.YARD):
                state['config'].pop(handler.KEY, None)
            elif args[:3] == ('config', 'set', handler.YARD):
                state['config'][handler.KEY] = args[4]
            elif args[:3] == ('config', 'device', 'add'):
                self.assertEqual(args[4], handler.DEVICE)
                state['devices'][handler.DEVICE] = want.copy()
                state['expanded_devices'][handler.DEVICE] = want.copy()
            elif args[:3] == ('config', 'device', 'remove'):
                self.assertEqual(args[4], handler.DEVICE)
                state['devices'].pop(handler.DEVICE, None)
                state['expanded_devices'].pop(handler.DEVICE, None)
            else:
                raise AssertionError(args)
            return result()

        with mock.patch.object(handler, 'inspect', side_effect=lambda: copy.deepcopy(state)), \
                mock.patch.object(handler, 'incus', side_effect=incus), \
                mock.patch.object(handler, 'guest', return_value=result()) as guest:
            handler.ensure_ingress(want)
            self.assertEqual(state['config'][handler.KEY], handler.fingerprint(want))
            self.assertEqual(state['devices'][handler.DEVICE], want)
            os.environ.update(SUBYARD_RESOURCE_MODE='apply', SUBYARD_RESOURCE_ACTION='up',
                              SUBYARD_OPERATION_ID='op-test')
            with mock.patch.object(sys, 'argv', ['awg', 'rollback-ingress']):
                self.assertEqual(handler.main(), 0)
        self.assertNotIn(handler.DEVICE, state['devices'])
        self.assertNotIn(handler.KEY, state['config'])
        self.assertEqual(state['devices']['foreign'], foreign)
        self.assertTrue(any(action[:3] == ('config', 'device', 'remove') for action in writes))
        guest.assert_called_once_with('python3', handler.RUNTIME, 'down', timeout=20)

    def test_shutdown_failure_keeps_pending_retry_intent_until_guest_stops(self):
        for verb, action in (('down', 'down'), ('rollback-ingress', 'up')):
            with self.subTest(verb=verb):
                self.check_shutdown_retry(verb, action)

    def test_down_assesses_owned_ingress_when_guest_status_is_unavailable(self):
        device = {'type': 'proxy', 'bind': 'host', 'nat': 'true',
                  'listen': 'udp:10.20.30.40:51820', 'connect': 'udp:10.80.0.10:51820'}
        for pending_only in (False, True):
            with self.subTest(pending_only=pending_only):
                instance = self.instance()
                instance['config'][handler.KEY] = handler.fingerprint(device)
                if pending_only:
                    instance['config'][handler.KEY] = instance['config'][handler.KEY].replace('v1:', 'v1:pending:', 1)
                else:
                    instance['devices'][handler.DEVICE] = device
                with mock.patch.object(handler, 'inspect', return_value=instance), \
                        mock.patch.object(handler, 'runtime_status', side_effect=RuntimeError('guest unavailable')) as status, \
                        mock.patch.object(handler, 'incus', side_effect=AssertionError('prepare mutated Incus')), \
                        mock.patch.object(handler, 'guest', side_effect=AssertionError('prepare changed guest')), \
                        contextlib.redirect_stdout(io.StringIO()) as output:
                    handler.prepare('down')
                status.assert_not_called()
                assessment = json.loads(output.getvalue())
                self.assertTrue(assessment['changed'])
                self.assertIn('pending cleanup', assessment['consequences'][0])
                with mock.patch.object(handler, 'inspect', return_value=instance), \
                        mock.patch.object(handler, 'runtime_status', return_value={
                            'ready': True, 'running': True, 'enabled': True}) as status, \
                        contextlib.redirect_stdout(io.StringIO()) as refreshed:
                    handler.prepare('down')
                status.assert_not_called()
                self.assertEqual(json.loads(refreshed.getvalue()), assessment)
                with mock.patch.object(handler, 'inspect', return_value=instance), \
                        mock.patch.object(handler, 'guest', side_effect=RuntimeError('guest unavailable')), \
                        mock.patch.object(handler, 'runtime_status', side_effect=RuntimeError('guest unavailable')) as status:
                    with self.assertRaisesRegex(RuntimeError, 'guest unavailable'):
                        handler.prepare('up')
                status.assert_called_once_with(instance)
        with mock.patch.object(handler, 'inspect', return_value=self.instance()), \
                mock.patch.object(handler, 'runtime_status', side_effect=RuntimeError('guest unavailable')) as status:
            with self.assertRaisesRegex(RuntimeError, 'guest unavailable'):
                handler.prepare('down')
        status.assert_called_once()

    def test_child_failure_reports_only_known_operation_and_original_exit_code(self):
        private = 'synthetic-private-value'
        cases = [
            (('incus', 'query', private), 'incus query'),
            (('incus', 'exec', private, '--project', private, '--', 'python3', handler.RUNTIME,
              'up', '--endpoint', private), 'incus guest runtime up'),
            (('incus', 'config', 'device', 'add', private, 'amnezia-vpn', 'proxy',
              'listen=' + private), 'incus config device add'),
            (('incus', 'config', 'device', 'remove', private, private), 'incus config device remove'),
            (('incus', 'config', 'set', private, private, private), 'incus config set'),
            (('incus', 'config', 'unset', private, private), 'incus config unset'),
            (('incus', private), 'incus'),
            ((private, private), 'command'),
        ]
        for verb in ('down', 'xray-up', 'xray-down', 'observe', 'observe-management'):
            cases.append((('incus', 'exec', private, '--project', private, '--',
                           'python3', handler.RUNTIME, verb), 'incus guest runtime ' + verb))
        for index, (arguments, operation) in enumerate(cases, 1):
            failure = subprocess.CompletedProcess(arguments, index, private.encode(), private.encode())
            with self.subTest(operation=operation), \
                    mock.patch.object(handler.subprocess, 'run', return_value=failure) as child, \
                    contextlib.redirect_stdout(io.StringIO()) as output, \
                    contextlib.redirect_stderr(io.StringIO()) as errors:
                with self.assertRaises(RuntimeError) as caught:
                    handler.run(*arguments)
                self.assertEqual(str(caught.exception),
                                 f'owner or guest command failed: {operation}; exit={index}')
                self.assertNotIn(private, str(caught.exception))
                self.assertEqual(output.getvalue() + errors.getvalue(), '')
                self.assertEqual(child.call_args.kwargs['stderr'], subprocess.DEVNULL)
                self.assertIs(handler.run(*arguments, check=False), failure)

        failure = subprocess.CompletedProcess([], 23, private.encode(), private.encode())
        with mock.patch.object(subprocess, 'run', return_value=failure), \
                mock.patch.dict(os.environ, SUBYARD_ENGINE_CONTEXT='1', YARD_INSTANCE_NAME=private,
                                INCUS_PROJECT=private), \
                mock.patch.object(sys, 'argv', ['awg', 'up']), \
                contextlib.redirect_stdout(io.StringIO()) as output, \
                contextlib.redirect_stderr(io.StringIO()) as errors:
            with self.assertRaises(SystemExit) as status:
                runpy.run_path(str(PROFILE / 'resources/awg/handler.py'), run_name='__main__')
        self.assertEqual(status.exception.code, 1)
        self.assertEqual(output.getvalue(), '')
        self.assertEqual(errors.getvalue().strip(), 'awg: owner or guest command failed: incus query; exit=23')

    def test_guest_shutdown_timeout_is_bounded_and_reported_as_unverified(self):
        with self.assertRaises(subprocess.TimeoutExpired):
            handler.run(sys.executable, '-c', 'import time; time.sleep(1)', timeout=0.02)
        with mock.patch.object(handler, 'guest', side_effect=subprocess.TimeoutExpired(['incus', 'exec'], 20)) as guest:
            with self.assertRaisesRegex(RuntimeError, 'guest shutdown is unverified') as failure:
                handler.shutdown_guest()
        self.assertIsInstance(failure.exception.__cause__, subprocess.TimeoutExpired)
        guest.assert_called_once_with('python3', handler.RUNTIME, 'down', timeout=20)

    def test_late_up_readiness_failure_keeps_pending_rollback_intent(self):
        os.environ.update(SUBYARD_RESOURCE_MODE='apply', SUBYARD_RESOURCE_ACTION='up',
                          SUBYARD_OPERATION_ID='op-test')
        state = self.instance()
        want = {'type': 'proxy', 'bind': 'host', 'nat': 'true',
                'listen': 'udp:10.20.30.40:51820', 'connect': 'udp:10.80.0.10:51820'}

        def publish(_):
            state['devices'][handler.DEVICE] = want.copy()
            state['expanded_devices'][handler.DEVICE] = want.copy()
            state['config'][handler.KEY] = handler.fingerprint(want)

        def incus(*args, **_):
            if args[:3] == ('config', 'set', handler.YARD):
                state['config'][handler.KEY] = args[4]
            elif args[:3] == ('config', 'device', 'remove'):
                state['devices'].pop(handler.DEVICE, None)
                state['expanded_devices'].pop(handler.DEVICE, None)
            else:
                raise AssertionError(args)
            return result()

        with mock.patch.object(handler, 'inspect', side_effect=lambda: copy.deepcopy(state)), \
                mock.patch.object(handler, 'endpoint', return_value=('10.20.30.40', 'eth0', '51820', want)), \
                mock.patch.object(handler, 'collisions'), \
                mock.patch.object(handler, 'guest', return_value=result()), \
                mock.patch.object(handler, 'ensure_ingress', side_effect=publish), \
                mock.patch.object(handler, 'ready', return_value=False), \
                mock.patch.object(handler, 'incus', side_effect=incus), \
                mock.patch.object(sys, 'argv', ['awg', 'up']):
            with self.assertRaisesRegex(RuntimeError, 'did not converge'):
                handler.main()
        self.assertNotIn(handler.DEVICE, state['devices'])
        self.assertEqual(state['config'][handler.KEY],
                         handler.fingerprint(want).replace('v1:', 'v1:pending:', 1))

    def check_shutdown_retry(self, verb, action):
        os.environ.update(ENVIRONMENT_PROFILES='', SUBYARD_RESOURCE_MODE='apply',
                          SUBYARD_RESOURCE_ACTION=action, SUBYARD_OPERATION_ID='op-test')
        state = self.instance()
        device = {'type': 'proxy', 'bind': 'host', 'nat': 'true',
                  'listen': 'udp:10.20.30.40:51820', 'connect': 'udp:10.80.0.10:51820'}
        state['devices'][handler.DEVICE] = device.copy()
        state['expanded_devices'][handler.DEVICE] = device.copy()
        state['config'][handler.KEY] = handler.fingerprint(device)
        protected_state = {'server': 'synthetic-server-key', 'client': 'synthetic-client-key'}

        def incus(*args, **_):
            if args[:3] == ('config', 'set', handler.YARD):
                state['config'][handler.KEY] = args[4]
            elif args[:3] == ('config', 'device', 'remove'):
                state['devices'].pop(handler.DEVICE, None)
                state['expanded_devices'].pop(handler.DEVICE, None)
            elif args[:3] == ('config', 'unset', handler.YARD):
                state['config'].pop(handler.KEY, None)
            else:
                raise AssertionError(args)
            return result()

        attempts = 0
        def guest(*args, **_):
            nonlocal attempts
            self.assertEqual(args, ('python3', handler.RUNTIME, 'down'))
            self.assertEqual(_.get('timeout'), 20)
            attempts += 1
            if attempts == 1:
                raise RuntimeError('guest shutdown unavailable')
            return result()

        with mock.patch.object(handler, 'inspect', side_effect=lambda: copy.deepcopy(state)), \
                mock.patch.object(handler, 'incus', side_effect=incus), \
                mock.patch.object(handler, 'guest', side_effect=guest), \
                mock.patch.object(sys, 'argv', ['awg', verb]):
            with self.assertRaisesRegex(RuntimeError, 'guest shutdown is unverified'):
                handler.main()
            self.assertNotIn(handler.DEVICE, state['devices'])
            self.assertEqual(state['config'][handler.KEY],
                             handler.fingerprint(device).replace('v1:', 'v1:pending:', 1))
            self.assertEqual(protected_state['server'], 'synthetic-server-key')
            self.assertEqual(handler.main(), 0)
        self.assertNotIn(handler.KEY, state['config'])
        self.assertEqual(attempts, 2)
        self.assertEqual(protected_state['client'], 'synthetic-client-key')


class GuestRuntimeTest(unittest.TestCase):
    @contextlib.contextmanager
    def root_owned_stat(self):
        original = Path.lstat
        with mock.patch.object(Path, 'lstat', lambda path: SimpleNamespace(
                st_uid=0, st_gid=0, st_mode=original(path).st_mode)), \
                mock.patch.object(runtime.os, 'fchown'):
            yield

    @contextlib.contextmanager
    def environment(self):
        with tempfile.TemporaryDirectory() as directory, self.root_owned_stat():
            state = Path(directory) / 'amnezia'
            with mock.patch.object(runtime, 'STATE', state), \
                    mock.patch.object(runtime.os.path, 'ismount', return_value=True):
                runtime.initialize()
                yield state

    def test_state_modes_types_ownership_and_idempotence(self):
        with self.environment() as state:
            before = {path.name: path.read_bytes() for path in state.iterdir()}
            runtime.initialize()
            self.assertEqual(before, {path.name: path.read_bytes() for path in state.iterdir()})
            self.assertEqual(set(before), {'environment', 'settings.json'})
            self.assertEqual(state.stat().st_mode & 0o777, 0o700)
            for path in state.iterdir():
                self.assertEqual(path.stat().st_mode & 0o777, 0o600)
            marker = state / 'environment'
            marker.chmod(0o644)
            with self.assertRaisesRegex(RuntimeError, 'unsafe ownership or permissions'):
                runtime.initialize()
            with self.assertRaisesRegex(RuntimeError, 'unsafe ownership or permissions'):
                runtime.observe_management()
            marker.chmod(0o600)
            marker.write_text('foreign\n')
            with self.assertRaisesRegex(RuntimeError, 'ownership does not match'):
                runtime.initialize()
            with self.assertRaisesRegex(RuntimeError, 'ownership does not match'):
                runtime.observe_management()
            marker.unlink()
            marker.symlink_to(state / 'settings.json')
            with self.assertRaises(RuntimeError):
                runtime.initialize()
            with self.assertRaises(RuntimeError):
                runtime.observe_management()
        with self.environment() as state:
            state.chmod(0o755)
            with self.assertRaises(RuntimeError):
                runtime.initialize()
            with self.assertRaises(RuntimeError):
                runtime.observe_management()

    def test_legacy_state_is_rejected_without_modification(self):
        with tempfile.TemporaryDirectory() as directory, self.root_owned_stat():
            state = Path(directory) / 'amnezia'
            state.mkdir(mode=0o700)
            state.chmod(0o700)
            legacy = state / 'awg0.conf'
            legacy.write_text('synthetic legacy state\n')
            with mock.patch.object(runtime, 'STATE', state), \
                    mock.patch.object(runtime.os.path, 'ismount', return_value=True):
                with self.assertRaisesRegex(RuntimeError, 'legacy or unowned'):
                    runtime.initialize()
            self.assertEqual(list(state.iterdir()), [legacy])
            self.assertEqual(legacy.read_text(), 'synthetic legacy state\n')

    def test_state_preflight_does_not_create_missing_state_or_acquire_lock(self):
        with tempfile.TemporaryDirectory() as directory, self.root_owned_stat(), \
                mock.patch.object(runtime, 'STATE', Path(directory) / 'amnezia'), \
                mock.patch.object(runtime.os.path, 'ismount', return_value=True), \
                mock.patch.object(runtime, 'open', side_effect=AssertionError('preflight wrote lock'), create=True), \
                mock.patch.object(runtime, 'run', side_effect=AssertionError('preflight ran target command')), \
                mock.patch.object(runtime.os, 'geteuid', return_value=0), \
                mock.patch.object(sys, 'argv', ['runtime', 'check-state']):
            self.assertFalse(runtime.check_state())
            with self.assertRaises(OSError):
                runtime.observe_management()
            runtime.main()
            self.assertEqual(list(Path(directory).iterdir()), [])
        with self.environment() as state:
            self.assertTrue(runtime.check_state())
            (state / 'environment').unlink()
            with self.assertRaisesRegex(RuntimeError, 'legacy or unowned'):
                runtime.check_state()

    def test_state_mount_required_before_mutation(self):
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory) / 'amnezia'
            with mock.patch.object(runtime, 'STATE', state), \
                    mock.patch.object(runtime.os.path, 'ismount', return_value=False), \
                    mock.patch.object(runtime, 'run') as run:
                for operation in (runtime.initialize, runtime.settings, runtime.prepare_storage, runtime.observe_management,
                                  lambda: runtime.up('10.20.30.40', 51820), runtime.down):
                    with self.assertRaisesRegex(RuntimeError, 'not mounted'):
                        operation()
                run.assert_not_called()
                self.assertFalse(state.exists())
            link = Path(directory) / 'srv-link'
            link.symlink_to(directory, target_is_directory=True)
            with mock.patch.object(runtime, 'STATE', link / 'amnezia'), \
                    mock.patch.object(runtime.os.path, 'ismount', return_value=True):
                with self.assertRaisesRegex(RuntimeError, 'not mounted'):
                    runtime.initialize()

    def test_readiness_does_not_require_native_vpn_installation(self):
        with self.environment(), mock.patch.object(runtime, 'admin_ready', return_value=True), \
                mock.patch.object(runtime, 'storage_initialized', return_value=True), \
                mock.patch.object(runtime, 'docker_dns_ready', return_value=True), \
                mock.patch.object(runtime, 'storage_policy_ready', return_value=True), \
                mock.patch.object(runtime, 'storage_mounts_ready', return_value=True), \
                mock.patch.object(runtime, 'storage_bound', return_value=True), \
                mock.patch.object(runtime, 'firewall_ready', return_value=True), \
                mock.patch.object(runtime, 'native_status', return_value=dict(vpn_installed=False, vpn_running=False)), \
                mock.patch.object(runtime, 'xray_native_status', return_value=dict(xray_installed=False, xray_running=False)):
            self.assertEqual(runtime.observe(), dict(ready=True, running=False, enabled=False,
                management_ready=True, vpn_installed=False, vpn_running=False, xray_enabled=False,
                xray_active=False, xray_installed=False, xray_running=False))
            with mock.patch.object(runtime, 'firewall_ready', side_effect=AssertionError('management inspected firewall')), \
                    mock.patch.object(runtime, 'native_status', side_effect=AssertionError('management inspected native VPN')):
                self.assertEqual(runtime.observe_management(), dict(management_ready=True))
            with mock.patch.object(runtime, 'storage_bound', return_value=False):
                self.assertFalse(runtime.observe()['ready'])
                self.assertEqual(runtime.observe_management(), dict(management_ready=False))
            with mock.patch.object(runtime, 'storage_mounts_ready', return_value=False):
                self.assertFalse(runtime.observe()['management_ready'])
                self.assertFalse(runtime.observe_management()['management_ready'])
            for missing in (('docker.service', 'containerd'), ('containerd.service', 'docker')):
                with mock.patch.object(runtime, 'storage_bound', side_effect=lambda service, store:
                                       (service, store) != missing):
                    self.assertFalse(runtime.observe()['management_ready'])
                    self.assertFalse(runtime.observe_management()['management_ready'])
            with mock.patch.object(runtime, 'storage_initialized', return_value=False):
                self.assertFalse(runtime.observe()['management_ready'])
                self.assertFalse(runtime.observe_management()['management_ready'])
            with mock.patch.object(runtime, 'storage_policy_ready', return_value=False):
                self.assertFalse(runtime.observe()['ready'])
                self.assertFalse(runtime.observe_management()['management_ready'])
            with mock.patch.object(runtime, 'docker_dns_ready', return_value=False):
                self.assertFalse(runtime.observe()['ready'])
                self.assertFalse(runtime.observe_management()['management_ready'])
            with mock.patch.object(runtime, 'admin_ready', return_value=False):
                self.assertFalse(runtime.observe()['ready'])
                self.assertFalse(runtime.observe_management()['management_ready'])
            with mock.patch.object(runtime, 'firewall_ready', return_value=False):
                self.assertFalse(runtime.observe()['ready'])
                self.assertTrue(runtime.observe_management()['management_ready'])

    def test_native_status_checks_both_names_and_exact_configured_port(self):
        calls = []
        def command(*args, **kwargs):
            calls.append(args)
            if args[:3] == ('docker', 'container', 'inspect'):
                return result(json.dumps([{'State': {'Running': args[3] == 'amnezia-awg2'}}]).encode())
            return result(b'51999\n')
        with mock.patch.object(runtime, 'run', side_effect=command):
            self.assertEqual(runtime.native_status(51999), dict(vpn_installed=True, vpn_running=True))
            self.assertFalse(runtime.native_status(51820)['vpn_running'])
        self.assertTrue(all(args[:3] in (('docker', 'container', 'inspect'), ('docker', 'exec', 'amnezia-awg2'))
                            for args in calls))
        with mock.patch.object(runtime, 'run', return_value=result(code=1)):
            self.assertEqual(runtime.native_status(51999), dict(vpn_installed=False, vpn_running=False))

    def test_network_changes_preserve_native_state_and_never_manage_containers(self):
        with self.environment() as state:
            native = state / 'native-fixture'
            native.write_bytes(b'native application data')
            calls = []
            with mock.patch.object(runtime, 'observe', return_value={'ready': True, 'running': False, 'enabled': False}), \
                    mock.patch.object(runtime, 'run', side_effect=lambda *args, **kwargs: (calls.append(args), result())[1]):
                runtime.up('10.20.30.40', 51999)
                runtime.up('10.20.30.40', 51999)
                self.assertEqual(runtime.settings(), dict(enabled=True, endpoint='10.20.30.40', port=51999))
                runtime.down()
                self.assertEqual(runtime.settings(), dict(enabled=False, endpoint='10.20.30.40', port=51999))
            self.assertEqual(native.read_bytes(), b'native application data')
            self.assertTrue(all(args == ('systemctl', 'restart', runtime.UNIT) for args in calls))
            self.assertFalse((state / 'client.conf').exists())
            self.assertFalse((state / 'awg0.conf').exists())

    def test_up_waits_for_environment_readiness_after_unit_restart(self):
        with self.environment(), mock.patch.object(runtime, 'run', return_value=result()) as run, \
                mock.patch.object(runtime, 'observe', side_effect=[
                    dict(ready=False, management_ready=False, vpn_installed=False, vpn_running=False),
                    dict(ready=True, management_ready=True, vpn_installed=False, vpn_running=False)]) as observe, \
                mock.patch.object(runtime.time, 'monotonic', return_value=0), \
                mock.patch.object(runtime.time, 'sleep') as sleep:
            runtime.up('10.20.30.40', 51820)
            self.assertTrue(runtime.settings()['enabled'])
        run.assert_called_once_with('systemctl', 'restart', runtime.UNIT)
        self.assertEqual(observe.call_count, 2)
        sleep.assert_called_once_with(1)

    def test_up_readiness_timeout_uses_bounded_monotonic_wait(self):
        clock = [0]
        def sleep(seconds):
            self.assertGreater(seconds, 0)
            self.assertLessEqual(seconds, 1)
            clock[0] += seconds
        with self.environment(), mock.patch.object(runtime, 'run', return_value=result()) as run, \
                mock.patch.object(runtime, 'observe', return_value=dict(ready=False)) as observe, \
                mock.patch.object(runtime.time, 'monotonic', side_effect=lambda: clock[0]), \
                mock.patch.object(runtime.time, 'sleep', side_effect=sleep):
            with self.assertRaisesRegex(RuntimeError, '^VPN environment readiness timed out$'):
                runtime.up('10.20.30.40', 51820)
        self.assertEqual(clock[0], 60)
        self.assertGreater(observe.call_count, 1)
        run.assert_called_once_with('systemctl', 'restart', runtime.UNIT)

    def test_up_does_not_retry_observation_errors(self):
        for error in (RuntimeError('environment command failed: nft'), OSError('observation unavailable'),
                      ValueError('invalid state'), KeyError('ready')):
            with self.subTest(error=type(error).__name__), self.environment(), \
                    mock.patch.object(runtime, 'run', return_value=result()), \
                    mock.patch.object(runtime, 'observe', side_effect=[dict(ready=False), error]) as observe, \
                    mock.patch.object(runtime.time, 'monotonic', return_value=0), \
                    mock.patch.object(runtime.time, 'sleep') as sleep:
                with self.assertRaises(type(error)) as failure:
                    runtime.up('10.20.30.40', 51820)
                self.assertIs(failure.exception, error)
            self.assertEqual(observe.call_count, 2)
            sleep.assert_called_once_with(1)

    def test_firewall_boundary_closes_exact_port_and_denies_management_networks(self):
        with self.environment() as state, mock.patch.object(runtime, 'uplink', return_value='eth0'):
            runtime.atomic(state / 'settings.json', json.dumps(dict(enabled=True, endpoint='10.20.30.40', port=51999)))
            policy = runtime.firewall_policy()
            self.assertIn('iifname "lo" accept\n  iifname "eth0" accept\n  drop', policy)
            self.assertIn('iifname != "eth0" oifname "eth0" meta nfproto ipv6 drop', policy)
            self.assertIn('iifname != "eth0" oifname "eth0" ip daddr', policy)
            self.assertNotIn('docker0', policy)
            self.assertNotIn('amn0', policy)
            self.assertNotIn('dport 53 accept', policy)
            self.assertIn('10.20.30.40/32', policy)
            self.assertIn('169.254.0.0/16', policy)
            self.assertIn('udp sport 51999 ct direction reply', policy)
            self.assertLess(policy.index('meta nfproto ipv6 drop'), policy.index('udp sport 51999 ct direction reply'))
            self.assertNotIn('udp dport 51999 drop', policy)
            runtime.atomic(state / 'settings.json', json.dumps(dict(enabled=False, endpoint='10.20.30.40', port=51999)))
            self.assertIn('udp dport 51999 drop', runtime.firewall_policy())
            self.assertNotIn('ct direction reply', runtime.firewall_policy())

    def test_xray_boundary_closes_tcp_port_independently_of_amneziawg(self):
        with self.environment() as state, mock.patch.object(runtime, 'uplink', return_value='eth0'):
            runtime.atomic(state / 'settings.json', json.dumps(dict(enabled=True, endpoint='10.20.30.40', port=51999)))
            policy = runtime.firewall_policy()
            self.assertNotIn('tcp', policy)
            runtime.atomic(state / 'xray.json', json.dumps(dict(enabled=True, endpoint='10.20.30.41', port=443)))
            policy = runtime.firewall_policy()
            self.assertIn('tcp sport 443 ct direction reply ct original proto-dst 443 accept', policy)
            self.assertIn('udp sport 51999 ct direction reply', policy)
            self.assertIn('10.20.30.41/32', policy)
            self.assertNotIn('tcp dport 443 drop', policy)
            self.assertLess(policy.index('meta nfproto ipv6 drop'), policy.index('tcp sport 443 ct direction reply'))
            runtime.atomic(state / 'xray.json', json.dumps(dict(enabled=False, endpoint='10.20.30.41', port=443)))
            policy = runtime.firewall_policy()
            self.assertEqual(policy.count('iifname "eth0" tcp dport 443 drop'), 2)
            self.assertNotIn('tcp sport 443', policy)
            self.assertIn('udp sport 51999 ct direction reply', policy)
            self.assertNotIn('udp dport 51999 drop', policy)

    def test_xray_state_is_separate_strict_and_optional(self):
        with self.environment() as state:
            self.assertEqual(runtime.xray_settings(), dict(enabled=False, endpoint='', port=0))
            for value in (dict(enabled=True, endpoint='10.20.30.40', port=22),
                          dict(enabled=True, endpoint='', port=443),
                          dict(enabled='yes', endpoint='10.20.30.40', port=443),
                          dict(enabled=True, endpoint='10.20.30.40', port=443, extra=1)):
                with self.subTest(value=value):
                    runtime.atomic(state / 'xray.json', json.dumps(value))
                    with self.assertRaises(RuntimeError):
                        runtime.xray_settings()
            (state / 'xray.json').unlink()
            before = (state / 'settings.json').read_text()
            with mock.patch.object(runtime, 'run', return_value=result()) as run, \
                    mock.patch.object(runtime, 'observe', return_value=dict(
                        ready=True, running=False, enabled=False, xray_enabled=False, xray_active=False)):
                runtime.up('10.20.30.40', 443, xray=True)
                self.assertEqual(runtime.xray_settings(), dict(enabled=True, endpoint='10.20.30.40', port=443))
                with self.assertRaisesRegex(RuntimeError, 'XRay port'):
                    runtime.up('10.20.30.40', 22, xray=True)
                runtime.down(xray=True)
                self.assertEqual(runtime.xray_settings(), dict(enabled=False, endpoint='10.20.30.40', port=443))
            self.assertEqual((state / 'settings.json').read_text(), before)
            self.assertEqual(stat.S_IMODE((state / 'xray.json').stat().st_mode), 0o600)
            run.assert_called_with('systemctl', 'restart', runtime.UNIT)
            with mock.patch.object(runtime, 'run', return_value=result()), \
                    mock.patch.object(runtime, 'observe', return_value=dict(xray_enabled=False, xray_active=True)):
                with self.assertRaisesRegex(RuntimeError, 'did not converge'):
                    runtime.down(xray=True)

    def test_xray_native_status_requires_running_container_publishing_the_port(self):
        def inspect(running=True, ports=None):
            payload = [{'State': {'Running': running}, 'NetworkSettings': {'Ports': ports}}]
            return result(json.dumps(payload).encode())
        published = {'443/tcp': [{'HostIp': '0.0.0.0', 'HostPort': '443'}], '443/udp': [{'HostPort': '443'}]}
        for response, port, expected in (
                (inspect(ports=published), 443, dict(xray_installed=True, xray_running=True)),
                (inspect(running=False, ports=published), 443, dict(xray_installed=True, xray_running=False)),
                (inspect(ports={'443/udp': [{'HostPort': '443'}]}), 443, dict(xray_installed=True, xray_running=False)),
                (result(code=1), 443, dict(xray_installed=False, xray_running=False))):
            with self.subTest(port=port, expected=expected), \
                    mock.patch.object(runtime, 'run', return_value=response) as run:
                self.assertEqual(runtime.xray_native_status(port), expected)
            run.assert_called_once_with('docker', 'container', 'inspect', 'amnezia-xray', check=False)

    def test_uplink_discovery_requires_one_safe_active_interface(self):
        with mock.patch.object(runtime, 'run', side_effect=[
                result(b'[{"dev":"eth0"}]'), result(b'[{"ifname":"eth0","flags":["UP"]}]')]) as run:
            self.assertEqual(runtime.uplink(), 'eth0')
        self.assertEqual(run.call_args_list, [mock.call('ip', '-4', '-j', 'route', 'get', '1.1.1.1'),
                                             mock.call('ip', '-j', 'link', 'show', 'dev', 'eth0')])
        for routes in (None, {}, [None], [], [{'dev': 'eth0'}, {'dev': 'eth1'}], [{'dev': 'lo'}],
                       [{'dev': 'bad"name'}], [{'dev': 'bridge@eth0'}], [{}]):
            with self.subTest(routes=routes), mock.patch.object(runtime, 'run', return_value=result(json.dumps(routes).encode())):
                with self.assertRaises(RuntimeError):
                    runtime.uplink()
        for links in (None, {}, [None], [], [{'ifname': 'eth1', 'flags': ['UP']}],
                      [{'ifname': 'eth0', 'flags': 'UP'}], [{'ifname': 'eth0', 'flags': []}]):
            with self.subTest(links=links), mock.patch.object(runtime, 'run', side_effect=[
                    result(b'[{"dev":"eth0"}]'), result(json.dumps(links).encode())]):
                with self.assertRaisesRegex(RuntimeError, 'not active'):
                    runtime.uplink()

    def test_public_docker_dns_preserves_settings_and_repeated_preparation_is_noop(self):
        with self.environment() as state, mock.patch.object(runtime, 'DOCKER_CONFIG', state / 'docker-config/daemon.json'):
            runtime.DOCKER_CONFIG.parent.mkdir()
            original = {'dns': ['10.0.0.1'], 'log-driver': 'local', 'features': {'containerd-snapshotter': True}}
            runtime.DOCKER_CONFIG.write_text(json.dumps(original))
            runtime.DOCKER_CONFIG.chmod(0o600)
            self.assertFalse(runtime.docker_dns_ready())
            with mock.patch.object(runtime.os, 'fchown') as ownership:
                self.assertTrue(runtime.prepare_docker_dns())
                ownership.assert_called_once()
                self.assertEqual(ownership.call_args.args[1:], (0, 0))
            self.assertEqual(runtime.DOCKER_CONFIG.stat().st_mode & 0o777, 0o600)
            self.assertEqual(json.loads(runtime.DOCKER_CONFIG.read_text()), original | {'dns': runtime.PUBLIC_DNS})
            self.assertTrue(runtime.docker_dns_ready())
            with mock.patch.object(runtime, 'atomic', side_effect=AssertionError('unchanged DNS was rewritten')):
                self.assertFalse(runtime.prepare_docker_dns())

    def test_docker_dns_rejects_unsafe_files_and_malformed_configuration(self):
        with self.environment() as state, mock.patch.object(runtime, 'DOCKER_CONFIG', state / 'daemon.json'):
            config = runtime.DOCKER_CONFIG
            for content in ('{broken', '[]', 'null'):
                config.write_text(content)
                config.chmod(0o644)
                self.assertFalse(runtime.docker_dns_ready())
                with self.assertRaises((RuntimeError, ValueError)):
                    runtime.prepare_docker_dns()
                self.assertEqual(config.read_text(), content)
            config.write_text('{}')
            config.chmod(0o644)
            for uid, gid in ((1000, 0), (0, 1000)):
                with mock.patch.object(Path, 'lstat', return_value=SimpleNamespace(
                        st_uid=uid, st_gid=gid, st_mode=config.stat().st_mode)):
                    self.assertFalse(runtime.docker_dns_ready())
                    with self.assertRaisesRegex(RuntimeError, 'unsafe ownership'):
                        runtime.prepare_docker_dns()
            config.chmod(0o666)
            with self.assertRaisesRegex(RuntimeError, 'unsafe ownership or permissions'):
                runtime.prepare_docker_dns()
            config.unlink()
            config.symlink_to(state / 'environment')
            self.assertFalse(runtime.docker_dns_ready())
            with self.assertRaises(RuntimeError):
                runtime.prepare_docker_dns()
            self.assertEqual((state / 'environment').read_text(), runtime.MARKER + '\n')

    def test_provision_passes_dns_change_into_single_storage_restart(self):
        for changed in (False, True):
            with self.subTest(changed=changed), mock.patch.object(runtime, 'initialize'), \
                    mock.patch.object(runtime, 'prepare_docker_dns', return_value=changed), \
                    mock.patch.object(runtime, 'prepare_storage') as storage, \
                    mock.patch.object(runtime, 'prepare_admin'), mock.patch.object(runtime, 'run'), \
                    mock.patch.object(runtime, 'observe', return_value={'ready': True}):
                runtime.provision()
            storage.assert_called_once_with(force_restart=changed)

    def test_preparation_diagnostics_identify_phase_without_private_values(self):
        operations = ('initialize', 'prepare_docker_dns', 'prepare_storage', 'prepare_admin', 'run', 'observe')
        phases = ('state', 'docker-dns', 'storage', 'admin', 'service', 'readiness')
        errors = ((OSError(13, 'synthetic-private-value', '/synthetic-private-path'), 'OSError', '13'),
                  (OSError('synthetic-private-value'), 'OSError', 'unknown'),
                  (ValueError('synthetic-private-value'), 'ValueError', 'unknown'),
                  (KeyError('synthetic-private-value'), 'KeyError', 'unknown'))
        for operation, phase in zip(operations, phases):
            for error, kind, code in errors:
                with self.subTest(phase=phase, kind=kind, errno=code), contextlib.ExitStack() as stack:
                    for name in operations:
                        stack.enter_context(mock.patch.object(runtime, name, return_value={'ready': True},
                                                              side_effect=error if name == operation else None))
                    with self.assertRaises(RuntimeError) as failure:
                        runtime.provision()
                    self.assertEqual(str(failure.exception),
                                     f'environment preparation failed: phase={phase} exception={kind} errno={code}')

    def test_firewall_readiness_detects_effective_rule_drift(self):
        with tempfile.TemporaryDirectory() as directory, self.root_owned_stat():
            record = Path(directory) / 'firewall.json'
            record.write_text(json.dumps({'policy': hashlib.sha256(b'declared-rules').hexdigest(),
                                          'effective': 'expected-rules'}))
            record.chmod(0o600)
            with mock.patch.object(runtime, 'FIREWALL_STATE', record), \
                    mock.patch.object(runtime, 'firewall_owned', return_value=True), \
                    mock.patch.object(runtime, 'firewall_policy', return_value='declared-rules'), \
                    mock.patch.object(runtime, 'firewall_digest', return_value='expected-rules'):
                self.assertTrue(runtime.firewall_ready())
                with mock.patch.object(runtime, 'firewall_digest', return_value='modified-rules'):
                    self.assertFalse(runtime.firewall_ready())

    def test_persistent_storage_seed_and_mounts_are_idempotent(self):
        with self.environment() as state:
            etc = state / 'systemd'
            etc.mkdir()
            etc.chmod(0o755)
            sources = state / 'sources'
            for name in ('docker', 'containerd'):
                (state / name).mkdir(mode=0o700)
                (sources / name).mkdir(parents=True)
                (sources / name).chmod(0o755)
                (sources / name / 'native-data').write_text(name)
            original_path = runtime.Path
            def isolated_path(value):
                if str(value).startswith(('/run/systemd/', '/usr/lib/systemd/', '/lib/systemd/')) or str(value) == '/etc/fstab':
                    return state / 'foreign' / str(value).lstrip('/')
                return {'/var/lib': sources, '/proc/1/root/var/lib': sources,
                        '/etc/systemd/system': etc}.get(str(value), original_path(value))
            calls = []
            foreign_ownership = set()
            missing_views = set()
            global_mounts = set()
            original_run = runtime.run
            def command(*args, data=None, **kwargs):
                if args[:2] == ('systemctl', 'show'):
                    return result()
                if args[0] == 'findmnt':
                    target = args[args.index('--mountpoint') + 1]
                    return result(target.encode(), code=0) if Path(target).name in global_mounts else result(code=1)
                calls.append(args)
                if args[0] == 'cp':
                    return original_run(*args, data=data, **kwargs)
                if args[0] == 'install':
                    Path(args[-1]).write_bytes(data)
                    Path(args[-1]).chmod(0o644)
                    foreign_ownership.discard(Path(args[-1]))
                if args[:3] == ('systemctl', 'start', 'var-lib-docker.mount'):
                    global_mounts.update(('docker', 'containerd'))
                if args[:3] == ('systemctl', 'start', 'containerd.service'):
                    missing_views.clear()
                return result()
            with mock.patch.object(runtime, 'Path', side_effect=isolated_path), \
                    mock.patch.object(runtime, 'storage_bound', side_effect=lambda service, store:
                                      (service, store) not in missing_views), \
                    mock.patch.object(runtime, 'storage_global_bound', side_effect=lambda store: store in global_mounts), \
                    mock.patch.object(runtime, 'run', side_effect=command):
                runtime.prepare_storage()
                preserved = (state / 'docker' / 'native-data').stat().st_ino
                first_calls = len(calls)
                runtime.prepare_storage()
                self.assertEqual(len(calls), first_calls)
                runtime.prepare_storage(force_restart=True)
                repair_commands = [('systemctl', 'stop', 'docker.service', 'docker.socket', 'containerd.service'),
                    ('systemctl', 'start', 'var-lib-docker.mount', 'var-lib-containerd.mount'),
                    ('systemctl', 'start', 'containerd.service', 'docker.service')]
                self.assertEqual(calls[first_calls:], repair_commands)
                for missing in (('docker.service', 'containerd'), ('containerd.service', 'docker')):
                    missing_views.add(missing)
                    before_restart = len(calls)
                    runtime.prepare_storage()
                    self.assertEqual(calls[before_restart:], repair_commands)
                    after_restart = len(calls)
                    runtime.prepare_storage()
                    self.assertEqual(len(calls), after_restart)
                global_mounts.remove('containerd')
                before_restart = len(calls)
                runtime.prepare_storage()
                self.assertEqual(calls[before_restart:], repair_commands)
                self.assertEqual((state / 'docker' / 'native-data').stat().st_ino, preserved)
                for name in ('docker', 'containerd'):
                    self.assertEqual((state / name / 'native-data').read_text(), name)
                    dropin = (etc / (name + '.service.d') / '90-subyard-amnezia-storage.conf').read_text()
                    self.assertIn('AssertPathIsMountPoint=/srv', dropin)
                    self.assertNotIn('BindPaths=', dropin)
                    self.assertIn('Requires=var-lib-docker.mount var-lib-containerd.mount', dropin)
                    self.assertIn('After=var-lib-docker.mount var-lib-containerd.mount', dropin)
                    mount, mount_content = runtime.storage_mount_policy(name)
                    self.assertEqual(mount.read_text(), mount_content)
                    self.assertIn(f'AssertPathIsDirectory={state / name}', mount_content)
                    self.assertIn('AssertPathIsMountPoint=/srv', mount_content)
                    self.assertIn(f'What={state / name}\nWhere=/var/lib/{name}\nType=none\nOptions=bind', mount_content)
                    path, content = runtime.storage_policy(name)
                    self.assertTrue(runtime.storage_policy_ready(name))
                    path.write_text(content + '# drift\n')
                    self.assertFalse(runtime.storage_policy_ready(name))
                    runtime.prepare_storage()
                    self.assertEqual(path.read_text(), content)
                    path.chmod(0o600)
                    self.assertFalse(runtime.storage_policy_ready(name))
                    runtime.prepare_storage()
                    self.assertEqual(path.stat().st_mode & 0o777, 0o644)
                    original_lstat = Path.lstat
                    foreign_ownership.add(path)
                    def foreign_owner(candidate):
                        info = original_lstat(candidate)
                        if candidate in foreign_ownership:
                            return SimpleNamespace(st_uid=1000, st_gid=1000, st_mode=info.st_mode)
                        return info
                    with mock.patch.object(Path, 'lstat', side_effect=foreign_owner, autospec=True):
                        self.assertFalse(runtime.storage_policy_ready(name))
                        before = len(calls)
                        with self.assertRaisesRegex(RuntimeError, 'unsafe ownership'):
                            runtime.prepare_storage()
                        self.assertEqual(len(calls), before)
                    foreign_ownership.clear()
                    path.unlink()
                    path.symlink_to(state / 'environment')
                    self.assertFalse(runtime.storage_policy_ready(name))
                    with self.assertRaisesRegex(RuntimeError, 'unsafe'):
                        runtime.prepare_storage()
                    path.unlink()
                    path.write_text(content)
                    path.chmod(0o644)
                with mock.patch.object(runtime, 'storage_bound', return_value=False):
                    with self.assertRaisesRegex(RuntimeError, 'not bound'):
                        runtime.prepare_storage()

    def test_storage_seed_preserves_special_files_links_and_metadata(self):
        with self.environment() as state:
            sources = state / 'sources'
            etc = state / 'systemd'
            etc.mkdir()
            source = sources / 'docker'
            source.mkdir(parents=True)
            source.chmod(0o710)
            native = source / 'native-data'
            native.write_bytes(b'synthetic native data')
            native.chmod(0o640)
            os.utime(native, ns=(1_700_000_000_000_000_000, 1_700_000_001_000_000_000))
            os.link(native, source / 'hardlink')
            (source / 'symlink').symlink_to('native-data')
            os.mkfifo(source / 'special-file', 0o600)
            (source / 'special-file').chmod(0o600)
            original_path, original_run = runtime.Path, runtime.run
            calls = []
            def isolated_path(value):
                return {'/var/lib': sources, '/etc/systemd/system': etc}.get(str(value), original_path(value))
            def command(*args, **kwargs):
                calls.append(args)
                return original_run(*args, **kwargs) if args[0] == 'cp' else result()
            with mock.patch.object(runtime, 'Path', side_effect=isolated_path), \
                    mock.patch.object(runtime, 'run', side_effect=command), \
                    mock.patch.object(runtime, 'storage_preflight'), \
                    mock.patch.object(runtime, 'storage_file_ready', return_value=True), \
                    mock.patch.object(runtime, 'storage_mounts_ready', return_value=True), \
                    mock.patch.object(runtime, 'storage_policy_ready', return_value=True), \
                    mock.patch.object(runtime, 'storage_bound', return_value=True):
                runtime.prepare_storage()
                first_calls = list(calls)
                runtime.prepare_storage()
            destination = state / 'docker'
            self.assertEqual(calls, first_calls)
            self.assertEqual(calls[0], ('systemctl', 'stop', 'docker.service', 'docker.socket', 'containerd.service'))
            self.assertTrue(stat.S_ISFIFO((destination / 'special-file').lstat().st_mode))
            self.assertEqual((destination / 'special-file').stat().st_mode & 0o777, 0o600)
            self.assertEqual((destination / 'native-data').read_bytes(), native.read_bytes())
            self.assertEqual((destination / 'symlink').readlink(), Path('native-data'))
            self.assertEqual((destination / 'hardlink').stat().st_ino, (destination / 'native-data').stat().st_ino)
            for before, after in ((source, destination), (native, destination / 'native-data')):
                self.assertEqual(before.stat().st_mode, after.stat().st_mode)
                self.assertEqual((before.stat().st_uid, before.stat().st_gid),
                                 (after.stat().st_uid, after.stat().st_gid))
                self.assertEqual(before.stat().st_mtime_ns, after.stat().st_mtime_ns)
            self.assertEqual((state / 'storage-seeded').read_text(), runtime.MARKER + '\n')

    def test_failed_storage_seed_preserves_partial_data_without_marker_or_merge(self):
        with self.environment() as state:
            sources = state / 'sources'
            (sources / 'docker').mkdir(parents=True)
            original_path = runtime.Path
            calls = []
            native = state / 'docker/native-data'
            def isolated_path(value):
                return sources if str(value) == '/var/lib' else original_path(value)
            def command(*args, **kwargs):
                calls.append(args)
                if args[0] == 'cp':
                    native.write_bytes(b'synthetic partial data')
                    raise RuntimeError('environment command failed: cp')
                return result()
            with mock.patch.object(runtime, 'Path', side_effect=isolated_path), \
                    mock.patch.object(runtime, 'storage_preflight'), \
                    mock.patch.object(runtime, 'run', side_effect=command):
                with self.assertRaisesRegex(RuntimeError, 'environment command failed: cp'):
                    runtime.prepare_storage()
                first_calls = list(calls)
                with self.assertRaisesRegex(RuntimeError, 'data but no ownership marker'):
                    runtime.prepare_storage()
            self.assertEqual(calls, first_calls)
            self.assertEqual(native.read_bytes(), b'synthetic partial data')
            self.assertFalse((state / 'storage-seeded').exists())

    def test_storage_rejects_foreign_definitions_and_mounts_before_mutation(self):
        for collision in ('unit', 'vendor', 'generated', 'dropin', 'fragment', 'fstab', 'escaped-fstab', 'symlink', 'writable-target', 'manager-writable-target', 'private-writable', 'private-uid', 'private-gid', 'private-symlink', 'active-mount'):
            with self.subTest(collision=collision), self.environment() as state:
                etc, sources = state / 'systemd', state / 'sources'
                etc.mkdir()
                etc.chmod(0o755)
                for name in ('docker', 'containerd'):
                    (sources / name).mkdir(parents=True)
                    (sources / name).chmod(0o755)
                original_path = runtime.Path
                def isolated_path(value):
                    if str(value).startswith(('/run/systemd/', '/usr/lib/systemd/', '/lib/systemd/')) or str(value) == '/etc/fstab':
                        return state / 'foreign' / str(value).lstrip('/')
                    manager = state / 'manager' if collision == 'manager-writable-target' or collision.startswith('private-') else sources
                    return {'/var/lib': sources, '/proc/1/root/var/lib': manager,
                            '/etc/systemd/system': etc}.get(str(value), original_path(value))
                if collision.startswith('private-'):
                    for name in ('docker', 'containerd'):
                        (state / 'manager' / name).mkdir(parents=True, mode=0o755)
                    if collision == 'private-writable': (sources / 'docker').chmod(0o777)
                    if collision == 'private-symlink':
                        (sources / 'docker').rmdir()
                        (sources / 'docker').symlink_to(state / 'missing')
                if collision == 'unit':
                    (etc / 'var-lib-docker.mount').write_text('[Mount]\nWhat=/foreign\n')
                    (etc / 'var-lib-docker.mount').chmod(0o644)
                elif collision in ('vendor', 'generated'):
                    directory = '/usr/lib/systemd/system' if collision == 'vendor' else '/run/systemd/generator'
                    path = isolated_path(directory) / 'var-lib-docker.mount'
                    path.parent.mkdir(parents=True)
                    path.parent.chmod(0o755)
                    path.write_text('[Mount]\nWhat=/foreign\n')
                    path.chmod(0o644)
                elif collision == 'dropin':
                    (etc / 'var-lib-docker.mount.d').mkdir()
                    (etc / 'var-lib-docker.mount.d').chmod(0o755)
                elif collision in ('fstab', 'escaped-fstab'):
                    path = isolated_path('/etc/fstab')
                    path.parent.mkdir(parents=True)
                    path.parent.chmod(0o755)
                    target = '/var/lib/docker' if collision == 'fstab' else r'/var/lib/\144ocker'
                    path.write_text('/foreign ' + target + ' none bind 0 0\n')
                    path.chmod(0o644)
                elif collision == 'symlink':
                    (sources / 'docker').rmdir()
                    (sources / 'docker').symlink_to(state)
                elif collision == 'writable-target':
                    (sources / 'docker').chmod(0o777)
                elif collision == 'manager-writable-target':
                    (state / 'manager' / 'docker').mkdir(parents=True)
                    (state / 'manager' / 'docker').chmod(0o777)
                calls = []
                def command(*args, **kwargs):
                    calls.append(args)
                    if args[:2] == ('systemctl', 'show'):
                        return result(b'/run/systemd/generator/var-lib-docker.mount' if collision == 'fragment' else b'')
                    if args[0] == 'findmnt':
                        mounted = collision == 'active-mount' and args[1:3] == ('--task', '1')
                        target = args[args.index('--mountpoint') + 1]
                        return result(target.encode(), code=0) if mounted else result(code=1)
                    self.fail('unsafe storage mutated the environment')
                original_lstat = Path.lstat
                def inspected(path):
                    info = original_lstat(path)
                    if path == sources / 'docker' and collision in ('private-uid', 'private-gid'):
                        return SimpleNamespace(st_mode=info.st_mode, st_uid=1000 if collision == 'private-uid' else 0,
                                               st_gid=1000 if collision == 'private-gid' else 0)
                    return info
                with mock.patch.object(runtime, 'Path', side_effect=isolated_path), \
                        mock.patch.object(Path, 'lstat', autospec=True, side_effect=inspected), \
                        mock.patch.object(runtime, 'run', side_effect=command):
                    with self.assertRaises(RuntimeError):
                        runtime.prepare_storage()
                if collision.startswith('private-'):
                    self.assertEqual(calls, [])
                self.assertFalse((state / 'storage-seeded').exists())
                self.assertFalse((state / 'docker').exists())

    def test_global_storage_readiness_requires_mountpoint_and_matching_inode(self):
        with self.environment() as state:
            (state / 'docker').mkdir()
            caller = state / 'private-caller'
            (caller / 'docker').mkdir(parents=True)
            original_path = runtime.Path
            def manager_query(*args, **kwargs):
                # The manager bind exists after the producer's private snapshot.
                if args[1:3] != ('--task', '1'):
                    return result(code=1)
                return result(args[args.index('--mountpoint') + 1].encode())
            with mock.patch.object(runtime, 'Path', side_effect=lambda value:
                                   {'/var/lib': caller, '/proc/1/root/var/lib': state}.get(str(value), original_path(value))), \
                    mock.patch.object(runtime, 'run', side_effect=manager_query):
                self.assertTrue(runtime.storage_global_bound('docker'))
                with mock.patch.object(runtime, 'run', return_value=result(code=1)):
                    self.assertFalse(runtime.storage_global_bound('docker'))
                with mock.patch.object(runtime, 'run', return_value=result(b'/')):
                    self.assertFalse(runtime.storage_global_bound('docker'))
            elsewhere = state / 'other'
            (elsewhere / 'docker').mkdir(parents=True)
            with mock.patch.object(runtime, 'Path', side_effect=lambda value:
                                   {'/var/lib': caller, '/proc/1/root/var/lib': elsewhere}.get(str(value), original_path(value))), \
                    mock.patch.object(runtime, 'run', side_effect=manager_query):
                self.assertFalse(runtime.storage_global_bound('docker'))

    def test_lost_storage_marker_rejects_existing_data_before_commands_or_copy(self):
        with self.environment() as state:
            marker = state / 'storage-seeded'
            runtime.atomic(marker, runtime.MARKER + '\n')
            self.assertTrue(runtime.storage_initialized())
            marker.chmod(0o644)
            self.assertFalse(runtime.storage_initialized())
            marker.chmod(0o600)
            marker.write_text('foreign ownership\n')
            self.assertFalse(runtime.storage_initialized())
            marker.unlink()
            native = state / 'containerd/native-database'
            native.parent.mkdir()
            native.write_bytes(b'synthetic native data')
            with mock.patch.object(runtime, 'run', side_effect=AssertionError('lost marker changed services or copied data')):
                with self.assertRaisesRegex(RuntimeError, 'data but no ownership marker'):
                    runtime.prepare_storage()
            self.assertEqual(native.read_bytes(), b'synthetic native data')
            self.assertFalse(marker.exists())
            self.assertFalse(runtime.storage_initialized())
            with mock.patch.object(runtime, 'admin_ready', return_value=True), \
                    mock.patch.object(runtime, 'docker_dns_ready', return_value=True), \
                    mock.patch.object(runtime, 'storage_policy_ready', return_value=True), \
                    mock.patch.object(runtime, 'storage_bound', return_value=True), \
                    mock.patch.object(runtime, 'firewall_ready', return_value=True), \
                    mock.patch.object(runtime, 'native_status', return_value=dict(vpn_installed=True, vpn_running=True)):
                self.assertFalse(runtime.observe()['management_ready'])
                self.assertFalse(runtime.observe()['ready'])
            marker.symlink_to(state / 'missing-marker')
            self.assertFalse(runtime.storage_initialized())
            with mock.patch.object(runtime, 'run', side_effect=AssertionError('broken marker changed services')):
                with self.assertRaises(RuntimeError):
                    runtime.prepare_storage()
            self.assertEqual(native.read_bytes(), b'synthetic native data')

    def test_unseeded_storage_rejects_symlinks_and_non_directories_without_commands(self):
        for kind in ('file', 'symlink'):
            with self.subTest(kind=kind), self.environment() as state:
                destination = state / 'docker'
                if kind == 'file':
                    destination.write_bytes(b'native data')
                else:
                    destination.symlink_to(state / 'missing')
                with mock.patch.object(runtime, 'run', side_effect=AssertionError('unsafe storage changed services')):
                    with self.assertRaisesRegex(RuntimeError, 'unsafe file type'):
                        runtime.prepare_storage()

    def test_systemd_start_installs_boundary_without_reacquiring_lifecycle_lock(self):
        with self.environment(), mock.patch.object(runtime.os, 'geteuid', return_value=0), \
                mock.patch.object(runtime, 'open', side_effect=AssertionError('start acquired parent lifecycle lock'), create=True), \
                mock.patch.object(runtime.fcntl, 'flock', side_effect=AssertionError('start acquired parent lifecycle lock')), \
                mock.patch.object(runtime, 'firewall') as firewall, \
                mock.patch.object(sys, 'argv', ['runtime', 'start']):
            runtime.main()
        firewall.assert_called_once_with()

    def test_management_observation_command_uses_operation_lock(self):
        lock = mock.mock_open()
        lock.return_value.fileno.return_value = 17
        with mock.patch.object(runtime.os, 'geteuid', return_value=0), \
                mock.patch.object(runtime, 'open', lock, create=True), \
                mock.patch.object(runtime.os, 'fstat', return_value=SimpleNamespace(st_uid=0, st_mode=stat.S_IFREG | 0o600)), \
                mock.patch.object(runtime.fcntl, 'flock') as flock, \
                mock.patch.object(runtime, 'observe_management', return_value=dict(management_ready=True)) as observe, \
                mock.patch.object(sys, 'argv', ['runtime', 'observe-management']), \
                contextlib.redirect_stdout(io.StringIO()) as output:
            runtime.main()
        flock.assert_called_once_with(lock.return_value, runtime.fcntl.LOCK_EX)
        observe.assert_called_once_with()
        self.assertEqual(json.loads(output.getvalue()), dict(management_ready=True))

    def test_runtime_errors_preserve_bounded_diagnostics_without_raw_exception_contents(self):
        for error, message in ((RuntimeError('environment command failed: nft'), 'amnezia: environment command failed: nft'),
                               (OSError('synthetic-private-value'), 'amnezia: environment operation failed'),
                               (ValueError('synthetic-private-value'), 'amnezia: environment operation failed'),
                               (KeyError('synthetic-private-value'), 'amnezia: environment operation failed')):
            with self.subTest(error=type(error).__name__), \
                    mock.patch.object(runtime.os, 'geteuid', return_value=0), \
                    mock.patch.object(subprocess, 'run', side_effect=error), \
                    mock.patch.object(sys, 'argv', ['runtime', 'start']), \
                    contextlib.redirect_stderr(io.StringIO()) as output:
                with self.assertRaises(SystemExit) as exit_status:
                    runpy.run_path(str(PROFILE / 'runtime.py'), run_name='__main__')
            self.assertEqual(exit_status.exception.code, 1)
            self.assertEqual(output.getvalue().strip(), message)

    def test_admin_preparation_reuses_key_and_restricts_authentication(self):
        with self.environment() as state:
            key = state / 'admin.key'
            key.write_text('synthetic fixture\n')
            key.chmod(0o600)
            home = state / 'homes'
            sudoers = state / 'sudoers'
            policy = state / 'sshd.conf'
            original_path = runtime.Path
            def isolated_path(value):
                return {'/home': home, '/etc/sudoers.d/91-subyard-amnezia-admin': sudoers,
                        '/etc/ssh/sshd_config.d/01-subyard-amnezia-admin.conf': policy}.get(str(value), original_path(value))
            calls = []
            groups = [b'amnezia existing-group\n']
            def command(*args, data=None, **kwargs):
                calls.append(args)
                if args[:2] == ('id', '-nG'):
                    return result(groups[0])
                if args[0] == 'usermod':
                    groups[0] += b' sudo\n'
                if args[0] == 'install':
                    mode = int(args[args.index('-m') + 1], 8)
                    if '-d' in args:
                        Path(args[-1]).mkdir(parents=True, exist_ok=True)
                    else:
                        Path(args[-1]).unlink(missing_ok=True)
                        Path(args[-1]).write_bytes(data)
                    Path(args[-1]).chmod(mode)
                return result(b'ssh-ed25519 synthetic\n')
            with mock.patch.object(runtime, 'Path', side_effect=isolated_path), \
                    mock.patch.object(runtime, 'run', side_effect=command), \
                    mock.patch.object(runtime.pwd, 'getpwnam', return_value=SimpleNamespace(pw_uid=0)):
                runtime.prepare_admin()
                self.assertIn(('usermod', '--append', '--groups', 'sudo', runtime.ADMIN), calls)
                calls.clear()
                runtime.prepare_admin()
                self.assertFalse(any(args[0] == 'usermod' for args in calls))
                self.assertTrue(runtime.admin_ready())
                groups[0] = b'amnezia existing-group\n'
                self.assertFalse(runtime.admin_ready())
            self.assertEqual(key.read_text(), 'synthetic fixture\n')
            self.assertFalse(any(args[:2] == ('ssh-keygen', '-q') for args in calls))
            self.assertEqual((home / runtime.ADMIN / '.ssh/authorized_keys').read_text(), 'restrict ssh-ed25519 synthetic\n')
            self.assertIn('AuthenticationMethods publickey', policy.read_text())
            self.assertIn('PasswordAuthentication no', policy.read_text())
            self.assertIn('DisableForwarding yes', policy.read_text())
            self.assertIn(('visudo', '-cf', str(sudoers)), calls)
            self.assertTrue(any(args[:8] == ('install', '-o', runtime.ADMIN, '-g', runtime.ADMIN, '-m', '0600', '/dev/stdin') for args in calls))
            self.assertTrue(any(args[:8] == ('install', '-o', '0', '-g', '0', '-m', '0440', '/dev/stdin') for args in calls))

    def test_admin_key_permissions_and_authorization_symlink_rejected(self):
        with self.environment() as state:
            key = state / 'admin.key'
            key.write_text('synthetic fixture\n')
            key.chmod(0o644)
            with self.assertRaisesRegex(RuntimeError, 'unsafe ownership or permissions'):
                runtime.prepare_admin()
            key.chmod(0o600)
            home = state / 'home'
            home.mkdir()
            (home / '.ssh').symlink_to(state, target_is_directory=True)
            original_path = runtime.Path
            def isolated_path(value):
                return home.parent if str(value) == '/home' else original_path(value)
            with mock.patch.object(runtime, 'ADMIN', 'home'), \
                    mock.patch.object(runtime, 'Path', side_effect=isolated_path), \
                    mock.patch.object(runtime, 'run', return_value=result(b'ssh-ed25519 synthetic\n')) as command:
                with self.assertRaisesRegex(RuntimeError, 'home must not be a symlink'):
                    runtime.prepare_admin()
                self.assertFalse(any(call.args[0] == 'usermod' for call in command.call_args_list))


class ProfileProvisionTest(unittest.TestCase):
    def test_check_detects_modes_and_owner_and_apply_repairs_modes(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            source = root / 'profile'
            source.mkdir()
            destination = root / 'installed'
            unit = root / 'subyard-amnezia.service'
            for name in ('runtime.py', 'subyard-amnezia.service'):
                shutil.copyfile(PROFILE / name, source / name)
            script = (PROFILE / 'provision.sh').read_text().replace(
                'destination=/usr/local/lib/subyard-amnezia', f'destination={destination}').replace(
                'unit=/etc/systemd/system/subyard-amnezia.service', f'unit={unit}')
            provision = source / 'provision.sh'
            provision.write_text(script)
            bin_dir = root / 'bin'
            bin_dir.mkdir()
            commands = {
                'id': '#!/bin/sh\n[ "$1" = -u ] && { echo 0; exit; }; exec /usr/bin/id "$@"\n',
                'dpkg-query': '#!/bin/sh\necho "install ok installed"\n',
                'docker': '#!/bin/sh\nexit 0\n',
                'uname': '#!/bin/sh\necho x86_64\n',
                'python3': '#!/bin/sh\n[ "$1" != -c ] || { cat >/dev/null; exit; }\ncase "$2" in observe) echo \'{"ready":true}\' ;; check-state) [ "${PROFILE_LEGACY:-}" != yes ] || { echo "legacy or unowned VPN state" >&2; exit 1; } ;; provision) : ;; *) exit 2 ;; esac\n',
                'apt-get': '#!/bin/sh\n[ -z "${PROFILE_MUTATION_LOG:-}" ] || echo apt >> "$PROFILE_MUTATION_LOG"\nexit 0\n',
                'systemctl': '#!/bin/sh\nexit 0\n',
                'stat': ('#!/bin/sh\n'
                         '[ "$1" = -c ] && [ "$2" = "%u:%g:%a" ] || exit 2\n'
                         'mode="$(/usr/bin/stat -c %a "$3")" || exit\n'
                         'printf "%s:%s:%s\\n" "${PROFILE_FAKE_UID:-0}" 0 "$mode"\n'),
                'install': ('#!/bin/bash\nset -euo pipefail\n'
                            'owner= group= args=()\n'
                            'while [ "$#" -gt 0 ]; do\n'
                            '  case "$1" in\n'
                            '    -o) owner="$2"; shift 2 ;;\n'
                            '    -g) group="$2"; shift 2 ;;\n'
                            '    *) args+=("$1"); shift ;;\n'
                            '  esac\n'
                            'done\n'
                            '[ "$owner" = 0 ] && [ "$group" = 0 ] || exit 9\n'
                            'exec /usr/bin/install "${args[@]}"\n'),
            }
            for name, body in commands.items():
                path = bin_dir / name
                path.write_text(body)
                path.chmod(0o755)
            environment = os.environ | {'PATH': f'{bin_dir}:{os.environ["PATH"]}',
                                        'EXCLUSIVE_ENVIRONMENT_PROFILE': 'amnezia', 'YARD_KIND': 'vm'}

            def invoke(*arguments, environment_override=None):
                return subprocess.run(['bash', str(provision), *arguments],
                                      env=environment | (environment_override or {}),
                                      capture_output=True, text=True)

            applied = invoke()
            self.assertEqual(applied.returncode, 0, applied.stderr)
            self.assertEqual(invoke('--check').returncode, 0)
            for path, mode in ((destination, 0o777), (destination / 'runtime.py', 0o666),
                               (unit, 0o666)):
                with self.subTest(path=path):
                    path.chmod(mode)
                    self.assertEqual(invoke('--check').returncode, 10)
                    self.assertEqual(invoke().returncode, 0)
                    self.assertEqual(invoke('--check').returncode, 0)
            self.assertEqual(invoke('--check', environment_override={'PROFILE_FAKE_UID': '1000'}).returncode, 10)
            (destination / 'runtime.py').write_bytes(b'synthetic legacy runtime\n')
            unit.write_bytes(b'synthetic legacy unit\n')
            before = ((destination / 'runtime.py').read_bytes(), unit.read_bytes())
            mutation_log = root / 'mutations'
            rejected = invoke(environment_override={'PROFILE_LEGACY': 'yes', 'PROFILE_MUTATION_LOG': str(mutation_log)})
            self.assertNotEqual(rejected.returncode, 0)
            self.assertIn('legacy or unowned', rejected.stderr)
            self.assertEqual(((destination / 'runtime.py').read_bytes(), unit.read_bytes()), before)
            self.assertFalse(mutation_log.exists())
            self.assertEqual(invoke('--check', environment_override={'PROFILE_LEGACY': 'yes'}).returncode, 10)


class FirstBootObserverTest(unittest.TestCase):
    def test_console_waits_for_native_exit_and_monitor_cleanup(self):
        for unavailable in (False, True):
            with self.subTest(console_unavailable=unavailable), tempfile.TemporaryDirectory() as temporary:
                directory = Path(temporary)
                directory.chmod(0o700)
                sampled = directory / 'state-read'
                native = [sys.executable, '-c', '''import sys, time
from pathlib import Path
deadline = time.monotonic() + 5
while not Path(sys.argv[1]).exists():
    if time.monotonic() > deadline: sys.exit(99)
    time.sleep(0.01)
sys.exit(17)
''', str(sampled)]
                event = {'type': 'lifecycle', 'project': boot_observer.PROJECT, 'metadata': {
                    'action': 'instance-started', 'source': f'/1.0/instances/{boot_observer.INSTANCE}'}}
                monitor = [sys.executable, '-c', '''import signal, sys, time
signal.signal(signal.SIGTERM, signal.SIG_IGN)
print(sys.argv[1], flush=True)
time.sleep(60)
''', json.dumps(event)]
                processes = {}
                popen = subprocess.Popen

                def launch(command, **kwargs):
                    process = popen(command, **kwargs)
                    processes['native' if command == native else 'monitor'] = process
                    return process

                def probe(*arguments):
                    if arguments[0] == 'query':
                        self.assertIsNone(processes['native'].poll())
                        sampled.write_text('sampled')
                        sampled.chmod(0o600)
                        return json.dumps({'status': 'Running', 'pid': 123,
                                           'memory': {'usage': 456}}).encode()
                    self.assertEqual(arguments, ('console', boot_observer.INSTANCE,
                                                 '--project', boot_observer.PROJECT, '--show-log'))
                    self.assertEqual(processes['native'].returncode, 17,
                                     'console retrieval competed with the active lifecycle')
                    self.assertIsNotNone(processes['monitor'].returncode)
                    self.assertTrue(processes['monitor'].stdout.closed)
                    if unavailable:
                        raise OSError('synthetic-private-value')
                    return b'BdsDxe Linux version incus-agent synthetic-private-value'

                with mock.patch.object(boot_observer, 'incus_arguments', return_value=monitor), \
                        mock.patch.object(boot_observer.subprocess, 'Popen', side_effect=launch), \
                        mock.patch.object(boot_observer, 'probe', side_effect=probe) as queried, \
                        io.StringIO() as output, contextlib.redirect_stdout(output):
                    self.assertEqual(boot_observer.run(native), 17)
                    retained = output.getvalue()
                rows = [json.loads(line.split('=', 1)[1]) for line in retained.splitlines()]
                self.assertEqual(sum(call.args[0] == 'console' for call in queried.call_args_list), 1)
                self.assertTrue(any(row.get('action') == 'instance-started' for row in rows))
                self.assertTrue(any(row.get('memory_bytes') == 456 for row in rows))
                self.assertTrue(any('memavailable_bytes' in row for row in rows))
                self.assertTrue(any(row.get('observer') == 'stopped' for row in rows))
                self.assertNotIn('synthetic-private-value', retained)
                if unavailable:
                    self.assertTrue(any(row.get('gap') == 'console_unavailable' for row in rows))
                else:
                    self.assertEqual([row['boot_hint'] for row in rows if 'boot_hint' in row],
                                     ['firmware', 'kernel', 'agent'])
                with self.assertRaises(ProcessLookupError):
                    os.kill(processes['monitor'].pid, 0)

    def test_cancel_preserves_owner_process_group_and_native_signal_exit(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            directory.chmod(0o700)
            incus = directory / 'incus'
            incus.write_text('#!/bin/sh\nexit 1\n')
            incus.chmod(0o755)
            marker = directory / 'init-process'
            native = [sys.executable, '-c', '''import json, os, sys, time
fd = os.open(sys.argv[1] + '.tmp', os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
os.write(fd, json.dumps({'pid': os.getpid(), 'group': os.getpgrp()}).encode()); os.close(fd)
os.rename(sys.argv[1] + '.tmp', sys.argv[1])
time.sleep(60)
''', str(marker)]
            wrapper = subprocess.Popen([sys.executable, '-B', boot_observer.__file__, '--', *native],
                                       env=os.environ | {'PATH': f'{directory}:{os.environ["PATH"]}'},
                                       stdout=subprocess.PIPE, stderr=subprocess.PIPE, start_new_session=True)
            process = None
            try:
                deadline = time.monotonic() + 5
                while not marker.exists() and time.monotonic() < deadline:
                    time.sleep(0.01)
                self.assertTrue(marker.exists(), 'native init did not start')
                process = json.loads(marker.read_text())
                self.assertEqual(process['group'], wrapper.pid)
                wrapper.send_signal(signal.SIGTERM)
                wrapper.communicate(timeout=5)
                self.assertEqual(wrapper.returncode, 143)
                with self.assertRaises(ProcessLookupError):
                    os.kill(process['pid'], 0)
            finally:
                try:
                    os.killpg(wrapper.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
                if process is not None:
                    try:
                        os.kill(process['pid'], signal.SIGKILL)
                    except ProcessLookupError:
                        pass
                wrapper.communicate(timeout=5)

    def test_exit_reason_survives_empty_stopped_logs_without_private_or_foreign_fields(self):
        events = [
            {'type': 'lifecycle', 'project': 'foreign', 'metadata': {
                'action': 'instance-started', 'source': '/1.0/instances/yard-vpn-e2e'}},
            {'type': 'logging', 'metadata': {'message': 'Instance stopped', 'context': {
                'project': 'subyard-vpn-e2e', 'instance': 'foreign', 'reason': 'host-error'}}},
            {'type': 'logging', 'metadata': {'message': 'Instance stopped', 'context': {
                'project': 'subyard-vpn-e2e', 'instance': 'yard-vpn-e2e',
                'reason': 'guest-panic', 'target': 'stop', 'private': 'synthetic-private-value'},
                'requestor': 'synthetic-private-value', 'config': 'synthetic-private-value'}},
        ]
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            directory.chmod(0o700)
            fake = directory / 'incus.py'
            fake.write_text('''import json, os, signal, sys, time
from pathlib import Path
root = Path(__file__).parent
def write(name, value=''):
    fd = os.open(root / name, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    os.write(fd, value.encode()); os.close(fd)
if sys.argv[1] == 'monitor':
    signal.signal(signal.SIGTERM, signal.SIG_IGN)
    for event in json.loads((root / 'events').read_text()):
        print(json.dumps(event), flush=True)
    write('monitor-pid', str(os.getpid()))
    time.sleep(60)
elif sys.argv[1] == 'query':
    print(json.dumps({'status': 'Stopped', 'pid': 0, 'memory': {'usage': 0},
                      'private': 'synthetic-private-value'}))
    if not (root / 'state-read').exists(): write('state-read')
elif sys.argv[1] == 'console':
    pass  # The post-stop console is empty, as in the observed failure.
''')
            fake.chmod(0o600)
            (directory / 'events').write_text(json.dumps(events))
            (directory / 'events').chmod(0o600)
            init = [sys.executable, '-c', '''import sys, time
from pathlib import Path
root = Path(sys.argv[1])
deadline = time.monotonic() + 5
while not ((root / 'monitor-pid').exists() and (root / 'state-read').exists()):
    if time.monotonic() > deadline: sys.exit(99)
    time.sleep(0.01)
sys.exit(17)
''', str(directory)]
            pending = [True]
            def arguments(*args):
                if args[0] == 'monitor' and pending:
                    pending.clear()
                    raise OSError('Incus not installed yet')
                return [sys.executable, str(fake), *args]
            with mock.patch.object(boot_observer, 'incus_arguments', side_effect=arguments), \
                    io.StringIO() as output, contextlib.redirect_stdout(output):
                self.assertEqual(boot_observer.run(init), 17)
                retained = output.getvalue()
            rows = [json.loads(line.split('=', 1)[1]) for line in retained.splitlines()]
            self.assertTrue(any(row.get('state') == 'Stopped' for row in rows))
            self.assertEqual(rows[-1]['shutdown_reason'], 'guest-panic')
            self.assertEqual(rows[-1]['subscription'], 'ready')
            self.assertTrue(any(row.get('gap') == 'monitor_unavailable' for row in rows))
            self.assertNotIn('synthetic-private-value', retained)
            self.assertNotIn('host-error', retained)
            self.assertFalse(any('action' in row for row in rows))
            with self.assertRaises(ProcessLookupError):
                os.kill(int((directory / 'monitor-pid').read_text()), 0)

    def test_observation_deadline_preserves_init_and_probe_timeout_reaps_child(self):
        with mock.patch.object(boot_observer, 'incus_arguments', side_effect=OSError), \
                io.StringIO() as output, contextlib.redirect_stdout(output):
            self.assertEqual(boot_observer.run([sys.executable, '-c', 'raise SystemExit(23)']), 23)
            self.assertIn('monitor_unavailable', output.getvalue())
        with io.StringIO() as output, contextlib.redirect_stdout(output):
            self.assertEqual(boot_observer.run([sys.executable, '-c', 'raise SystemExit(24)'], duration=0), 24)
            self.assertIn('deadline', output.getvalue())
            self.assertEqual(boot_observer.run([sys.executable, '-c', 'pass'], duration=0), 0)
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            directory.chmod(0o700)
            pid = directory / 'probe-pid'
            command = [sys.executable, '-c', '''import os, signal, sys, time
signal.signal(signal.SIGTERM, signal.SIG_IGN)
fd = os.open(sys.argv[1], os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
os.write(fd, str(os.getpid()).encode()); os.close(fd)
time.sleep(60)
''', str(pid)]
            with mock.patch.object(boot_observer, 'incus_arguments', return_value=command):
                self.assertIsNone(boot_observer.probe('query'))
            with self.assertRaises(ProcessLookupError):
                os.kill(int(pid.read_text()), 0)


class DNSProbeTest(unittest.TestCase):
    def test_external_dns_recovery_has_a_terminal_budget(self):
        valid = (0, 'NOERROR', '203.0.113.11')
        cases = {
            'immediate': ([valid], 0, 1),
            'transient': ([(9, '', ''), (0, 'SERVFAIL', ''), valid], 0, 3),
            'query-error': ([(9, '', '')] * 3, 1, 3),
            'servfail': ([(0, 'SERVFAIL', '')] * 3, 1, 3),
            'no-answer': ([(0, 'NOERROR', '')] * 3, 1, 3),
            'ipv6-only': ([(0, 'NOERROR', '2001:db8::1')] * 3, 1, 3),
        }
        for name, (responses, exit_code, attempts) in cases.items():
            with self.subTest(name=name), tempfile.TemporaryDirectory() as temporary:
                directory = Path(temporary)
                directory.chmod(0o700)
                (directory / 'responses').write_text(json.dumps(responses))
                dig = directory / 'dig'
                dig.write_text('''#!/usr/bin/env python3
import json
from pathlib import Path
import sys
root = Path(__file__).parent
assert sys.argv[-3:] == ['@1.1.1.1', 'example.com', 'A']
assert '+time=5' in sys.argv and '+tries=1' in sys.argv
count = root / 'count'
index = int(count.read_text()) if count.exists() else 0
count.write_text(str(index + 1))
responses = json.loads((root / 'responses').read_text())
status, rcode, address = responses[min(index, len(responses) - 1)]
print('synthetic-private-response')
print('synthetic-private-error', file=sys.stderr)
if rcode:
    print(';; ->>HEADER<<- opcode: QUERY, status: ' + rcode + ', id: 1')
if address:
    print('example.com. 60 IN A ' + address)
sys.exit(status)
''')
                dig.chmod(0o755)
                sleep = directory / 'sleep'
                sleep.write_text('#!/bin/sh\nexit 0\n')
                sleep.chmod(0o755)
                probe = subprocess.run(['sh', str(PROFILE / 'tests/e2e/dns-probe.sh')],
                                       env={'PATH': str(directory) + os.pathsep + os.environ['PATH']},
                                       capture_output=True, text=True, timeout=10)
                self.assertEqual(probe.returncode, exit_code, probe.stdout + probe.stderr)
                self.assertEqual(int((directory / 'count').read_text()), attempts)
                self.assertEqual(probe.stdout.count('amnezia_dns_probe attempt='), attempts)
                self.assertIn('query_exit=', probe.stdout)
                self.assertNotIn('synthetic-private', probe.stdout + probe.stderr)
                self.assertNotIn('203.0.113.11', probe.stdout)


class RecoveryReleaseDiagnosticsTests(unittest.TestCase):
    def test_release_probe_dispatches_pinned_candidate_without_yard_selector(self):
        owner = (PROFILE / 'tests/e2e/owner.sh').read_text()
        function = 'capture_release_readiness() {' + owner.split(
            'capture_release_readiness() {', 1)[1].split('\nwait_vpn_runtime_settled()', 1)[0]
        with tempfile.TemporaryDirectory(dir='/tmp') as directory:
            root = Path(directory)
            root.chmod(0o700)
            bin_directory = root / 'bin'
            bin_directory.mkdir(mode=0o700)
            poison = bin_directory / 'yard'
            poison.write_text('#!/bin/sh\nprintf poisoned >"$fixture/path-used"\nexit 91\n')
            poison.chmod(0o700)
            pinned = root / 'pinned-cli'
            pinned.write_text("""#!/bin/sh
set -eu
: >"$fixture/pinned-args"
chmod 0600 "$fixture/pinned-args"
printf '%s\n' "$@" >"$fixture/pinned-args"
# Host migration rejects explicit yard selection before rendering its report.
[ "$#" -eq 3 ] && [ "$1" = migrate ] && [ "$2" = --check ] && [ "$3" = --json ] || exit 2
printf '%s\n' '{"journal":{"checkpoint":"complete"},"outcome":{"status":"ready","code":"ready"}}'
""")
            pinned.chmod(0o700)
            environment = os.environ.copy()
            environment.update(fixture=str(root), YARD_BIN=str(pinned),
                               PATH=str(bin_directory) + os.pathsep + environment['PATH'])
            result = subprocess.run(['bash', '-c', function +
                                     '\ncapture_release_readiness before-agent-loss'],
                                    cwd=root, env=environment, capture_output=True,
                                    text=True, timeout=5)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(result.stderr, '')
            self.assertFalse((root / 'path-used').exists())
            self.assertIn('exit=0 journal_complete=true status=ready code=ready', result.stdout)
            self.assertEqual((root / 'pinned-args').read_text().splitlines(),
                             ['migrate', '--check', '--json'])
            self.assertEqual(stat.S_IMODE((root / 'recovery-release.json').stat().st_mode), 0o600)

    def probe(self, payload):
        owner = (PROFILE / 'tests/e2e/owner.sh').read_text()
        section = owner.split('capture_release_readiness() {', 1)[1]
        parser = section.split("<<'PY'\n", 1)[1].split('\nPY\n', 1)[0]
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'release.json'
            path.write_bytes(payload)
            path.chmod(0o600)
            result = subprocess.run([sys.executable, '-c', parser, str(path),
                                     'after-agent-loss-failure', '1'],
                                    capture_output=True, text=True, timeout=10)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stderr, '')
        self.assertNotIn('synthetic-private', result.stdout)
        self.assertNotIn('/private', result.stdout)
        self.assertNotIn('transaction', result.stdout)
        return result.stdout

    def test_counts_and_enums_exclude_native_labels_and_identity(self):
        result = self.probe(json.dumps(dict(
            journal=dict(checkpoint='complete', transaction='synthetic-private'),
            outcome=dict(status='operator-action-required', code='dependency-unavailable',
                         message='synthetic-private', active='/private/source'),
            blockers=[dict(resource='activation.orca-runtime', message='synthetic-private'),
                      dict(resource='activation.materialized-config'),
                      dict(resource='/private/synthetic-private')])).encode())
        self.assertEqual(result, 'amnezia_release_probe=after-agent-loss-failure exit=1 '
                         'journal_complete=true status=operator-action-required '
                         'code=dependency-unavailable runtime_blockers=1 '
                         'materialized_blockers=1 other_blockers=1\n')

    def test_malformed_and_oversized_reports_are_unavailable(self):
        for payload in (b'synthetic-private', b'x' * 65537,
                        b'{"journal":{},"outcome":[]}',
                        b'{"outcome":{},"blockers":["synthetic-private"]}'):
            with self.subTest(size=len(payload)):
                result = self.probe(payload)
                self.assertIn('journal_complete=unavailable status=unavailable code=unavailable', result)
                self.assertIn('runtime_blockers=-1 materialized_blockers=-1 other_blockers=-1', result)


if __name__ == '__main__':
    unittest.main()
