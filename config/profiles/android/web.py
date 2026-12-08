"""Browser viewer for a shared lease: scrcpy-server video and input over one WebSocket.

The share daemon serves this on the yard's loopback viewer port; the owner publishes that port
over HTTPS. Only the viewer holding the share secret (the URL fragment) gets a session, and the
newest authenticated viewer replaces the previous one."""
import base64
import contextlib
import hashlib
import hmac
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import secrets
import socket
import struct
import subprocess
import threading
import time

HERE = Path(__file__).resolve().parent
# The yard's loopback viewer port, which the owner route forwards to; host-free tests use another.
PORT = int(os.environ['SUBYARD_ANDROID_WEB_PORT']) if os.environ.get('SUBYARD_ANDROID_WEB_TEST') == '1' else 8766
ROUTE = '/etc/subyard/emu-web.json'
SERVER_JAR = HERE / 'scrcpy-server'
DEVICE_JAR = '/data/local/tmp/subyard-scrcpy-server.jar'
START_TIMEOUT = 60
GUID = '258EAFA5-E914-47DA-95CA-C5AB0DC85B11'
# scrcpy control messages a viewer may send: type -> exact size, or None for injected text.
CONTROL_SIZES = {0: 14, 1: None, 2: 32, 3: 21, 4: 2}
TEXT_LIMIT = 300
# Connections that have not sent the share secret: how many, and for how long.
UNAUTHENTICATED_LIMIT = 8
UNAUTHENTICATED_TIMEOUT = 10


class Refused(Exception):
    pass


def route():
    """The owner's published HTTPS origin, or a refusal naming why it is missing."""
    try:
        value = json.loads(Path(ROUTE).read_text())
    except FileNotFoundError:
        return None, ('this yard has no browser viewer route; the operator enables it with yard init on the owner '
                      '(owners with Tailscale HTTPS only)')
    except (OSError, ValueError):
        return None, f'the browser viewer route in {ROUTE} is unreadable; the operator repeats yard init'
    if not isinstance(value, dict) or value.get('version') != 1:
        return None, f'the browser viewer route in {ROUTE} is invalid; the operator repeats yard init'
    if isinstance(value.get('unavailable'), str):
        return None, 'the browser viewer route is unavailable: ' + value['unavailable'][:300]
    url = value.get('url')
    if not isinstance(url, str) or not url.startswith('https://') or not url.endswith('/') or any(
            c in url for c in '#?@ \\') or len(url) > 300:
        return None, f'the browser viewer route in {ROUTE} is invalid; the operator repeats yard init'
    return url, None


def adb_request(stream, command):
    stream.sendall(f'{len(command):04x}{command}'.encode())
    status = read_exact(stream, 4)
    if status != b'OKAY':
        raise OSError('adb refused ' + command.split(':', 1)[0])


def read_exact(stream, size):
    data = bytearray()
    while len(data) < size:
        part = stream.recv(size - len(data))
        if not part:
            raise EOFError
        data.extend(part)
    return bytes(data)


class Session:
    """One scrcpy-server run on the device and its video and control sockets."""

    def __init__(self, gateway):
        self.gateway = gateway
        self.scid = '%08x' % secrets.randbelow(0x80000000)
        self.process = None
        self.sockets = []
        self.closed = False

    def adb(self, *args, **kwargs):
        environment = dict(os.environ, ADB_SERVER_SOCKET='localfilesystem:' + self.gateway.endpoint)
        return subprocess.Popen([self.gateway.adb, '-s', self.gateway.serial, *args], env=environment,
                                stdin=subprocess.DEVNULL, start_new_session=True, **kwargs)

    def connect(self, deadline):
        while True:
            stream = socket.socket(socket.AF_UNIX)
            stream.settimeout(10)
            try:
                stream.connect(self.gateway.endpoint)
                adb_request(stream, 'host:transport:' + self.gateway.serial)
                adb_request(stream, f'localabstract:scrcpy_{self.scid}')
                return stream
            except (OSError, EOFError):
                stream.close()
                if self.closed or time.monotonic() > deadline or (self.process and self.process.poll() is not None):
                    raise
                time.sleep(0.2)

    def start(self):
        deadline = time.monotonic() + START_TIMEOUT
        self.gateway.push()
        self.process = self.adb(
            'shell', f'CLASSPATH={DEVICE_JAR}', 'app_process', '/', 'com.genymobile.scrcpy.Server', self.gateway.version,
            f'scid={self.scid}', 'log_level=warn', 'tunnel_forward=true', 'audio=false', 'video_codec=h264',
            f'control={str(self.gateway.control).lower()}', f'max_size={self.gateway.max_size}',
            'clipboard_autosync=false', 'cleanup=true', stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        video = self.connect(deadline)
        self.sockets.append(video)
        # The first socket carries the dummy byte; a cold server may take a while to send it.
        video.settimeout(max(1, deadline - time.monotonic()))
        read_exact(video, 1)
        if self.gateway.control:
            self.sockets.append(self.connect(deadline))
        read_exact(video, 64)  # device name
        if read_exact(video, 4) != b'h264':
            raise OSError('unexpected video codec')
        video.settimeout(None)
        if self.gateway.control:
            threading.Thread(target=self.drain, args=(self.sockets[1],), daemon=True).start()
        return video

    def packets(self, video):
        """Each scrcpy session header or media packet, with its 12-byte header."""
        while True:
            header = read_exact(video, 12)
            if header[0] & 0x80:
                yield header
                continue
            size = struct.unpack('>I', header[8:])[0]
            if size > 16 * 1024 * 1024:
                raise OSError('oversized video packet')
            yield header + read_exact(video, size)

    @staticmethod
    def drain(stream):
        # Device messages (clipboard, acknowledgements) are not forwarded to the browser.
        with contextlib.suppress(OSError):
            while stream.recv(65536):
                pass

    def send_control(self, message):
        if len(self.sockets) > 1:
            self.sockets[1].sendall(message)

    def close(self):
        self.closed = True
        for stream in self.sockets:
            with contextlib.suppress(OSError):
                stream.shutdown(socket.SHUT_RDWR)
            stream.close()
        if self.process and self.process.poll() is None:
            with contextlib.suppress(ProcessLookupError):
                os.killpg(self.process.pid, 15)
            with contextlib.suppress(subprocess.TimeoutExpired):
                self.process.wait(timeout=5)


def valid_control(message):
    if not message or message[0] not in CONTROL_SIZES:
        return False
    size = CONTROL_SIZES[message[0]]
    if size is None:
        return 5 <= len(message) <= 5 + TEXT_LIMIT and struct.unpack('>I', message[1:5])[0] == len(message) - 5
    return len(message) == size


class WebSocket:
    """A minimal RFC 6455 server endpoint: single-frame messages, no extensions."""

    def __init__(self, stream):
        self.stream, self.lock = stream, threading.Lock()

    def receive(self):
        """(opcode, payload) of the next message; ping is answered and skipped."""
        while True:
            first, second = read_exact(self.stream, 2)
            opcode, size = first & 0x0F, second & 0x7F
            if not first & 0x80 or not second & 0x80:
                raise OSError('fragmented or unmasked frame')
            if size == 126:
                size = struct.unpack('>H', read_exact(self.stream, 2))[0]
            elif size == 127:
                size = struct.unpack('>Q', read_exact(self.stream, 8))[0]
            if size > 65536:
                raise OSError('oversized frame')
            mask = read_exact(self.stream, 4)
            payload = bytes(b ^ mask[i % 4] for i, b in enumerate(read_exact(self.stream, size)))
            if opcode == 9:
                self.send(payload, 10)
                continue
            if opcode == 8:
                raise EOFError
            return opcode, payload

    def send(self, payload, opcode=2):
        size = len(payload)
        if size < 126:
            header = struct.pack('>BB', 0x80 | opcode, size)
        elif size < 65536:
            header = struct.pack('>BBH', 0x80 | opcode, 126, size)
        else:
            header = struct.pack('>BBQ', 0x80 | opcode, 127, size)
        with self.lock:
            self.stream.sendall(header + payload)

    def close(self):
        with contextlib.suppress(OSError):
            self.send(b'', 8)
        with contextlib.suppress(OSError):
            self.stream.shutdown(socket.SHUT_RDWR)


class Handler(BaseHTTPRequestHandler):
    protocol_version = 'HTTP/1.1'
    timeout = UNAUTHENTICATED_TIMEOUT  # a viewer's stream lifts it once authenticated
    server_version = 'subyard-emu'
    sys_version = ''

    def log_message(self, *args):
        pass

    def end_headers(self):
        self.send_header('Cache-Control', 'no-store')
        self.send_header('Referrer-Policy', 'no-referrer')
        super().end_headers()

    def do_GET(self):
        if self.path == '/':
            body = self.server.gateway.page
            self.send_response(200)
            self.send_header('Content-Type', 'text/html; charset=utf-8')
            self.send_header('Content-Security-Policy', "default-src 'none'; script-src 'unsafe-inline'; "
                             "style-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'")
            self.send_header('Content-Length', str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return
        if self.path != '/ws' or self.headers.get('Upgrade', '').lower() != 'websocket' or not (
                key := self.headers.get('Sec-WebSocket-Key')):
            self.send_error(404)
            return
        accept = base64.b64encode(hashlib.sha1((key + GUID).encode()).digest()).decode()
        self.send_response(101)
        self.send_header('Upgrade', 'websocket')
        self.send_header('Connection', 'Upgrade')
        self.send_header('Sec-WebSocket-Accept', accept)
        self.end_headers()
        self.wfile.flush()
        self.close_connection = True
        self.server.gateway.serve(WebSocket(self.connection))


class Server(ThreadingHTTPServer):
    """Serves at most UNAUTHENTICATED_LIMIT connections that have not sent the share secret."""
    daemon_threads = True
    block_on_close = False
    allow_reuse_address = True

    def server_bind(self):
        super().server_bind()
        self.pending = threading.BoundedSemaphore(UNAUTHENTICATED_LIMIT)
        self.local = threading.local()

    def process_request(self, request, client_address):
        if not self.pending.acquire(blocking=False):
            self.shutdown_request(request)
            return
        super().process_request(request, client_address)

    def process_request_thread(self, request, client_address):
        self.local.pending = True
        try:
            super().process_request_thread(request, client_address)
        finally:
            self.authenticated()

    def authenticated(self):
        if getattr(self.local, 'pending', False):
            self.local.pending = False
            self.pending.release()


class Gateway:
    def __init__(self, endpoint, serial, secret, control, max_size, port=PORT):
        self.endpoint, self.serial, self.secret = str(endpoint), serial, secret
        self.control, self.max_size = control, max_size
        self.adb = str(Path(os.environ.get('ANDROID_SDK_ROOT', '/srv/cache/android-sdk')) / 'platform-tools/adb')
        self.page = (HERE / 'viewer.html').read_bytes()
        # scrcpy-server refuses a client version other than its own; provisioning pins both.
        self.version = json.loads((HERE / 'toolchain.json').read_text())['viewer_server']['version']
        self.lock = threading.Lock()
        self.current = None  # (websocket, session) of the newest viewer
        self.failure = None
        self.http = Server(('127.0.0.1', port), Handler)
        self.http.gateway = self
        threading.Thread(target=self.http.serve_forever, daemon=True).start()

    def push(self):
        # scrcpy-server deletes its jar once loaded, so every viewer session copies it again.
        with self.lock:
            process = Session(self).adb('push', str(SERVER_JAR), DEVICE_JAR,
                                        stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            if process.wait(timeout=START_TIMEOUT) != 0:
                raise OSError('could not copy the viewer server to the device')

    def replace(self, current):
        with self.lock:
            previous, self.current = self.current, current
        if previous:
            previous[0].close()
            previous[1].close()

    def serve(self, websocket):
        websocket.stream.settimeout(UNAUTHENTICATED_TIMEOUT)
        try:
            opcode, payload = websocket.receive()
        except (OSError, EOFError):
            return
        if opcode != 1 or not hmac.compare_digest(payload, self.secret.encode()):
            websocket.send(b'{"error":"this link is no longer valid"}', 1)
            websocket.close()
            return
        websocket.stream.settimeout(None)
        self.http.authenticated()
        session = Session(self)
        self.replace((websocket, session))
        reader = threading.Thread(target=self.input, args=(websocket, session), daemon=True)
        try:
            websocket.send(json.dumps(dict(state='starting', control=self.control)).encode(), 1)
            video = session.start()
            reader.start()
            for packet in session.packets(video):
                websocket.send(packet)
        except (OSError, EOFError, subprocess.SubprocessError) as exc:
            if not session.closed:
                self.failure = type(exc).__name__
                with contextlib.suppress(OSError):
                    websocket.send(b'{"error":"the device stream ended"}', 1)
        finally:
            session.close()
            websocket.close()
            with self.lock:
                if self.current and self.current[1] is session:
                    self.current = None

    def input(self, websocket, session):
        with contextlib.suppress(OSError, EOFError):
            while True:
                opcode, payload = websocket.receive()
                if opcode == 2 and self.control and valid_control(payload):
                    session.send_control(payload)
        session.close()

    # The share daemon stops the gateway like its relays.
    def shutdown(self):
        self.http.shutdown()

    def server_close(self):
        self.http.server_close()
        self.replace(None)
