#!/usr/bin/env python3
"""Owned peer reachability and host routing, outside the private VPN client."""
from contextlib import closing
import http.client
import http.server
import ipaddress
import json
import os
import socket
import subprocess
import sys

PORT = 18081
BODY = b'subyard-amnezia-host-control-v1\n'


class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path != '/host-control':
            self.send_error(404)
            return
        self.send_response(200)
        self.send_header('Content-Length', str(len(BODY)))
        self.end_headers()
        self.wfile.write(BODY)

    def log_message(self, *_args):
        pass


def route_state():
    def query(*args):
        return json.loads(subprocess.check_output(['ip', '-j', '-4', *args], timeout=5))
    route, = query('route', 'get', '1.1.1.1')
    assert route.get('dev') and route['dev'] != 'awg0', 'VM2 host public route entered the VPN'
    # Ignore counters/cache flags; retain the actual public route and policy rules.
    return {'route': {key: route.get(key) for key in ('dev', 'gateway', 'prefsrc', 'table')},
            'rules': query('rule', 'show')}


def probe(address, port=PORT):
    ipaddress.IPv4Address(address)
    with closing(http.client.HTTPConnection(address, port, timeout=15)) as connection:
        connection.request('GET', '/host-control')
        response = connection.getresponse()
        assert response.status == 200 and response.read(len(BODY) + 1) == BODY, 'wrong control endpoint'


def serve(address):
    ipaddress.IPv4Address(address)
    with http.server.HTTPServer((address, PORT), Handler) as server:
        # Type=notify makes systemd-run wait for the bound listener, without polling.
        with socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM) as notification:
            notification.connect(os.environ['NOTIFY_SOCKET'].replace('@', '\0', 1))
            notification.sendall(b'READY=1')
        server.serve_forever()


if __name__ == '__main__':
    if sys.argv[1:] == ['route']:
        print(json.dumps(route_state(), sort_keys=True))
    elif len(sys.argv) == 3 and sys.argv[1] == 'probe':
        probe(sys.argv[2])
    elif len(sys.argv) == 3 and sys.argv[1] == 'serve':
        serve(sys.argv[2])
    else:
        raise SystemExit('usage: control-probe.py route|probe IPV4|serve IPV4')
