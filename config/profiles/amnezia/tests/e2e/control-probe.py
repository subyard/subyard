#!/usr/bin/env python3
"""Owned HTTP and HTTPS probes and host routing observations."""
from contextlib import closing
import difflib
import hashlib
import http.client
import http.server
import ipaddress
import json
import os
import re
import shlex
import shutil
import socket
import ssl
import subprocess
import sys

PORT = 18081
BODY = b'subyard-amnezia-host-control-v1\n'
DOWNLOAD = b'subyard-amnezia-https-fixture-v1' * 32768


class Handler(http.server.BaseHTTPRequestHandler):
    timeout = 10

    def do_GET(self):
        tls = isinstance(self.connection, ssl.SSLSocket)
        if self.path == '/download' and tls:
            body = DOWNLOAD
        elif self.path == '/host-control' and not tls:
            body = BODY
        else:
            self.send_error(404)
            return
        self.send_response(200)
        self.send_header('Content-Length', str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *_args):
        pass


class HTTPSProbeServer(http.server.HTTPServer):
    def __init__(self, address, tls):
        self.tls = tls
        super().__init__(address, Handler)

    def get_request(self):
        connection, address = super().get_request()
        try:
            connection.settimeout(Handler.timeout)
            return self.tls.wrap_socket(connection, server_side=True), address
        except OSError:
            connection.close()
            raise


def nft_output_rules(records):
    chains = [item['chain'] for item in records if 'chain' in item]
    rules = [item['rule'] for item in records if 'rule' in item]
    selected = []
    def references(value, key):
        if isinstance(value, dict):
            for name, child in value.items():
                if name in ('jump', 'goto') and isinstance(child, dict):
                    pending.add((*key[:2], child['target']))
                references(child, key)
        elif isinstance(value, list):
            for child in value:
                references(child, key)
        elif isinstance(value, str) and value.startswith('@'):
            objects.add((*key[:2], value[1:]))
    def clean(value):
        if isinstance(value, dict):
            return {k: (sorted((clean(x) for x in v), key=lambda x: json.dumps(x, sort_keys=True))
                        if k == 'elem' and isinstance(v, list) else clean(v))
                    for k, v in value.items() if k not in ('counter', 'handle', 'index', 'expires')}
        if isinstance(value, list):
            return [clean(v) for v in value]
        return value
    pending = {(c['family'], c['table'], c['name']) for c in chains
               if c.get('hook') == 'output' and c.get('type') == 'filter'
               and not (c.get('policy') == 'accept' and not any(
                   (r['family'], r['table'], r['chain']) == (c['family'], c['table'], c['name']) for r in rules))}
    visited, objects, visited_objects = set(), set(), set()
    while pending or objects - visited_objects:
        if not pending:
            key = min(objects - visited_objects)
            visited_objects.add(key)
            for item in records:
                for kind in ('set', 'map', 'element'):
                    obj = item.get(kind)
                    if obj and (obj['family'], obj['table'], obj['name']) == key:
                        selected.append(item)
                        references(obj, key)
            continue
        key = min(pending)
        pending.remove(key)
        if key in visited:
            continue
        visited.add(key)
        selected.extend({'chain': c} for c in chains if (c['family'], c['table'], c['name']) == key)
        for rule in rules:
            if (rule['family'], rule['table'], rule['chain']) == key:
                selected.append({'rule': rule})
                references(rule, key)
    return clean(selected)


def iptables_output_rules(text):
    lines = text.splitlines()
    if any(line.startswith(':OUTPUT ACCEPT ') for line in lines) and not any(
            line.startswith('-A OUTPUT ') for line in lines):
        return []
    chains = {line.split()[0][1:] for line in lines if line.startswith(':')}
    pending, visited, selected = {'OUTPUT'}, set(), []
    while pending:
        chain = min(pending)
        pending.remove(chain)
        if chain in visited:
            continue
        visited.add(chain)
        for line in lines:
            words = shlex.split(line)
            if line.startswith(':' + chain + ' '):
                selected.append(re.sub(r'\[\d+:\d+\]', '[0:0]', line))
            elif words[:2] == ['-A', chain]:
                selected.append(line)
                for flag in ('-j', '-g', '--jump', '--goto'):
                    if flag in words and words[words.index(flag) + 1] in chains:
                        pending.add(words[words.index(flag) + 1])
    return selected


def output_filter_rules():
    policies = {}
    if shutil.which('nft'):
        data = json.loads(subprocess.check_output(['nft', '-j', 'list', 'ruleset'], timeout=5))
        policies['nft'] = nft_output_rules(data['nftables'])
    for tool in ('iptables-save', 'ip6tables-save'):
        if shutil.which(tool):
            data = subprocess.check_output([tool, '-t', 'filter'], text=True, timeout=5)
            policies[tool] = iptables_output_rules(data)
    assert policies, 'no host OUTPUT filter observer available'
    return policies


def output_filter_digest(policies=None):
    if policies is None:
        policies = output_filter_rules()
    return hashlib.sha256(json.dumps(policies, sort_keys=True).encode()).hexdigest()


def route_state():
    def query(*args):
        return json.loads(subprocess.check_output(['ip', '-j', '-4', *args], timeout=5))
    route, = query('route', 'get', '1.1.1.1')
    assert route.get('dev') and route['dev'] != 'awg0', 'VM2 host public route entered the VPN'
    # Ignore counters/cache flags; retain the actual public route and policy rules.
    filters = output_filter_rules()
    return {'route': {key: route.get(key) for key in ('dev', 'gateway', 'prefsrc', 'table')},
            'rules': query('rule', 'show'), 'output_filter_sha256': output_filter_digest(filters),
            'output_filter_rules': filters}


def report_mismatch(before, after, output=sys.stderr):
    # Comments do not explain packet policy and may contain arbitrary text.
    def public(value):
        if isinstance(value, dict):
            return {k: public(v) for k, v in value.items() if k != 'comment'}
        if isinstance(value, list):
            return [public(v) for v in value]
        if isinstance(value, str) and value.startswith('-A '):
            words = shlex.split(value)
            if '--comment' in words:
                index = words.index('--comment')
                del words[index:index + 2]
            return shlex.join(words)
        return value
    for label, state in (('before', before), ('after', after)):
        view = {key: state[key] for key in ('route', 'rules', 'output_filter_sha256')}
        line = json.dumps(public(view), sort_keys=True)
        print(f'amnezia_host_control_{label} {line[:8192]}', file=output)
        if len(line) > 8192:
            print(f'amnezia_host_control_{label} truncated=true', file=output)
    def lines(state):
        for backend, rules in sorted(state['output_filter_rules'].items()):
            for rule in rules:
                yield backend + ' ' + json.dumps(public(rule), sort_keys=True) + '\n'
    diff = difflib.unified_diff(list(lines(before)), list(lines(after)), fromfile='before', tofile='after')
    budget = 8192
    for index, line in enumerate(diff):
        text = line.rstrip()
        if len(text) > 1000:
            text = text[:980] + ' [line truncated]'
        if index >= 60 or len(text) + 1 > budget:
            print('amnezia_host_output_diff truncated=true', file=output)
            break
        print('amnezia_host_output_diff ' + text, file=output)
        budget -= len(text) + 1


def probe(address, port=PORT):
    ipaddress.IPv4Address(address)
    with closing(http.client.HTTPConnection(address, port, timeout=15)) as connection:
        connection.request('GET', '/host-control')
        response = connection.getresponse()
        assert response.status == 200 and response.read(len(BODY) + 1) == BODY, 'wrong control endpoint'


def serve(address, cert=None, key=None, port=PORT):
    ipaddress.IPv4Address(address)
    if cert:
        tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        tls.load_cert_chain(cert, key)
        listener = HTTPSProbeServer((address, port), tls)
    else:
        listener = http.server.HTTPServer((address, port), Handler)
    with listener as server:
        # Type=notify gates readiness on the bound socket and the loaded certificate.
        with socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM) as notification:
            notification.connect(os.environ['NOTIFY_SOCKET'].replace('@', '\0', 1))
            notification.sendall(b'READY=1')
        server.serve_forever()


if __name__ == '__main__':
    if sys.argv[1:] == ['route']:
        print(json.dumps(route_state(), sort_keys=True))
    elif sys.argv[1:] == ['diff']:
        report_mismatch(json.loads(sys.stdin.readline()), json.loads(sys.stdin.readline()))
    elif len(sys.argv) == 3 and sys.argv[1] == 'probe':
        probe(sys.argv[2])
    elif len(sys.argv) in (3, 5) and sys.argv[1] == 'serve':
        serve(*sys.argv[2:])
    else:
        raise SystemExit('usage: control-probe.py route|diff|probe IPV4|serve IPV4 [CERT KEY]')
