"""Act as a person's paired Orca client on a disposable test yard.

Orca lets only a person's client answer chat approvals and change a chat's permission mode; the
local runtime socket belongs to the CLI that agents use. This client signs in with a link from
`yard orca pair`, as Orca Desktop and mobile do. Test code only: the product never does this.

Run as a program it signs in once. Orca forgets a link that nobody used when it restarts; after the
first sign-in the client stays paired.
"""

import base64
import json
import time

PAIRING_FILE = '/tmp/subyard-orca-person.pairing'
METADATA = '/srv/agents/orca/config/orca/orca-runtime.json'
CAPABILITIES = ['agent-session.structured.v1', 'agent-session.structured.claude.v1']


def refusal(frame):
    """The type and code of Orca's answer; never its other fields, which can carry a credential."""
    error = frame.get('error')
    return json.dumps({'type': frame.get('type'), 'code': error.get('code') if isinstance(error, dict) else None})


class PersonRPC:
    """One connection per call, so a client restart or an Orca restart needs no recovery."""

    def __init__(self, pairing_file=PAIRING_FILE, timeout=30):
        with open(pairing_file, encoding='utf-8') as source:
            code = source.read().strip().removeprefix('orca://pair?code=')
        self.offer = json.loads(base64.urlsafe_b64decode(code + '=' * (-len(code) % 4)))
        self.timeout = timeout

    def call(self, method=None, params=None):
        """Sign in and send one request, or only sign in."""
        import nacl.public
        import websocket
        with open(METADATA, encoding='utf-8') as source:
            endpoint = next(item['endpoint'] for item in json.load(source)['transports']
                            if item['kind'] == 'websocket')
        # The advertised endpoint is the owner's; inside the yard Orca listens on its own port.
        port = endpoint.rstrip('/').rsplit(':', 1)[1]
        key = nacl.public.PrivateKey.generate()
        box = nacl.public.Box(key, nacl.public.PublicKey(base64.b64decode(self.offer['publicKeyB64'])))
        deadline = time.monotonic() + self.timeout
        connection = websocket.create_connection('ws://127.0.0.1:' + port, timeout=self.timeout,
                                                  suppress_origin=True)

        def send(message):
            connection.send(base64.b64encode(bytes(box.encrypt(json.dumps(message).encode()))).decode())

        def receive():
            connection.settimeout(max(0.1, deadline - time.monotonic()))
            return json.loads(box.decrypt(base64.b64decode(connection.recv())))

        try:
            connection.send(json.dumps({'type': 'e2ee_hello',
                                        'publicKeyB64': base64.b64encode(bytes(key.public_key)).decode()}))
            ready = json.loads(connection.recv())
            assert ready.get('type') == 'e2ee_ready', 'Orca refused the paired client hello: ' + refusal(ready)
            token = self.offer['deviceToken']
            send({'type': 'e2ee_auth', 'deviceToken': token, 'clientCapabilities': CAPABILITIES})
            answer = receive()
            assert answer.get('type') == 'e2ee_authenticated', 'Orca refused the paired client: ' + refusal(answer)
            if method is None:
                return None
            send({'id': 'person', 'deviceToken': token, 'method': method, 'params': params})
            while time.monotonic() < deadline:
                frame = receive()
                if frame.get('id') != 'person':
                    continue
                assert frame.get('ok') is True, method + ' was rejected for a paired person: ' + json.dumps(
                    frame.get('error'))[:500]
                return frame['result']
            raise AssertionError(method + ' got no answer for a paired person')
        finally:
            connection.close()


if __name__ == '__main__':
    PersonRPC().call()
