#!/usr/bin/env python3
"""Unprivileged Android lease client; the same client runs in L1, L2 and on the owner."""
import argparse
import contextlib
import ipaddress
import json
import os
from pathlib import Path
import queue
import re
import secrets
import select
import shutil
import signal
import socket
import socketserver
import stat
import subprocess
import sys
import tempfile
import threading
import time

CONTROL = os.environ.get('ANDROID_PUBLIC_ROOT', '/srv/cache/android-sdk/.subyard') + '/control.sock'
TTL = 1200
HEARTBEAT = 300
VIEWER_START_TIMEOUT = 60
ADB_PREFLIGHT_TIMEOUT = 30
SDK_INSTALL_TIMEOUT = 1800
OWNER_SSH_ROUTE = '/etc/subyard/ssh.json'
POOL_CONFIG = '/etc/subyard-android.json'
SHARE_MAX_SIZE = 1024
# Printed commands carry these paths and names; everything else is refused before sharing.
SHARE_PATH = re.compile(r'(/[A-Za-z0-9._+@-]+)+')
SHARE_NAME = re.compile(r'[A-Za-z0-9._][A-Za-z0-9._+@-]*')


class Error(Exception):
    def __init__(self, code, message):
        self.code = code
        super().__init__(message)


class AdbFailure(Error):
    pass


def line(stream):
    data = bytearray()
    while not data.endswith(b'\n'):
        part = stream.recv(1) if isinstance(stream, socket.socket) else stream.read(1)
        if not part or len(data) >= 1024 * 1024:
            raise Error('transport', 'Android pool response interrupted or oversized; verify the selected yard is running and its owner runtime is current')
        data.extend(part)
    return json.loads(data)


def transport():
    if command := os.environ.get('SUBYARD_RESOURCE_SESSION_TRANSPORT'):
        return json.loads(command)
    if os.environ.get('SUBYARD_EMU_INSTANCE'):
        return ['incus', 'exec', os.environ['SUBYARD_EMU_INSTANCE'], '--project',
                os.environ['SUBYARD_EMU_PROJECT'], '--', 'python3',
                '/usr/local/lib/subyard-android/client.py', '_wire']
    return None


def connection(request, timeout=400):
    command = transport()
    if command:
        process = subprocess.Popen(command, stdin=subprocess.PIPE, stdout=subprocess.PIPE)
        process.stdin.write(json.dumps(request).encode() + b'\n')
        process.stdin.flush()
        return process
    stream = socket.socket(socket.AF_UNIX)
    stream.settimeout(timeout)
    try:
        stream.connect(CONTROL)
        stream.sendall(json.dumps(request).encode() + b'\n')
    except OSError:
        stream.close()
        raise
    return stream


def response(channel):
    result = line(channel if isinstance(channel, socket.socket) else channel.stdout)
    if not result.get('ok'):
        raise Error(result.get('error', 'transport'), result.get('message', 'Android pool request failed'))
    return result.get('result')


def close(channel):
    if isinstance(channel, socket.socket):
        channel.close()
    else:
        channel.stdin.close()
        channel.stdout.close()
        if channel.poll() is None:
            channel.terminate()
        try:
            channel.wait(timeout=3)
        except subprocess.TimeoutExpired:
            channel.kill()
            channel.wait()


def rpc(operation, timeout=400, **values):
    channel = connection(dict(operation=operation, **values), timeout)
    try:
        return response(channel)
    finally:
        close(channel)


def bridge(local, channel):
    """Each authenticated stream is tied to the lease; owner drain closes both ends."""
    remote_read = channel if isinstance(channel, socket.socket) else channel.stdout
    def copy_to_remote():
        try:
            while data := local.recv(65536):
                if isinstance(channel, socket.socket):
                    channel.sendall(data)
                else:
                    channel.stdin.write(data)
                    channel.stdin.flush()
        except (OSError, ValueError):
            pass
        finally:
            with contextlib.suppress(OSError, ValueError):
                if isinstance(channel, socket.socket):
                    channel.shutdown(socket.SHUT_WR)
                else:
                    channel.stdin.close()
    worker = threading.Thread(target=copy_to_remote, daemon=True)
    worker.start()
    try:
        while True:
            data = channel.recv(65536) if isinstance(channel, socket.socket) else remote_read.read1(65536)
            if not data:
                break
            local.sendall(data)
    except OSError:
        pass
    finally:
        with contextlib.suppress(OSError):
            local.shutdown(socket.SHUT_RDWR)
        close(channel)
        worker.join(timeout=3)


class Relay(socketserver.ThreadingUnixStreamServer):
    daemon_threads = True
    block_on_close = False


def proc_address(value):
    host, port = value.split(':')
    raw = bytes.fromhex(host)
    # /proc/net/tcp{,6} print each 32-bit address word in host (little-endian) order.
    address = ipaddress.ip_address(b''.join(raw[i:i + 4][::-1] for i in range(0, len(raw), 4)))
    if address.version == 6 and address.ipv4_mapped:
        address = address.ipv4_mapped
    return str(address), int(port, 16)


TCP_STATES = {'01': 'ESTABLISHED', '02': 'SYN_SENT', '03': 'SYN_RECV', '04': 'FIN_WAIT1', '05': 'FIN_WAIT2',
              '06': 'TIME_WAIT', '07': 'CLOSE', '08': 'CLOSE_WAIT', '09': 'LAST_ACK', '0A': 'LISTEN', '0B': 'CLOSING'}


def loopback_peer(local, peer, tables=('/proc/net/tcp', '/proc/net/tcp6')):
    """Owner uid of the connecting loopback socket, or None when it is not uniquely known,
    and the kernel states of the rows naming that socket."""
    owners, states = set(), []
    for table in tables:
        try:
            rows = Path(table).read_text().splitlines()[1:]
        except OSError:
            continue
        for row in rows:
            fields = row.split()
            if len(fields) < 10:
                continue
            try:
                if proc_address(fields[1]) != tuple(peer) or proc_address(fields[2]) != tuple(local):
                    continue
            except ValueError:
                continue
            # A closed connection's orphaned or timewait row has no inode and no owner.
            states.append(TCP_STATES.get(fields[3], fields[3]) + ('/orphan' if fields[9] == '0' else ''))
            # Only the established connecting socket identifies its owner.
            if fields[3] == '01' and fields[9] != '0':
                owners.add(int(fields[7]))
    return (owners.pop() if len(owners) == 1 else None), states


class RefusalLog:
    """Writes relay refusals on its own thread: a stalled stderr drops and counts records,
    and never blocks the relay's accept loop."""

    def __init__(self, limit=64):
        self.records, self.dropped = queue.Queue(limit), 0
        threading.Thread(target=self.write, daemon=True).start()

    def add(self, record):
        try:
            self.records.put_nowait(record)
        except queue.Full:
            self.dropped += 1

    def write(self):
        # An unbuffered write holds no interpreter lock, so a stalled stderr never blocks exit.
        while True:
            record = self.records.get()
            try:
                os.write(2, (record + '\n').encode())
            except (OSError, ValueError):
                self.dropped += 1


class TcpRelay(socketserver.ThreadingTCPServer):
    """Loopback ADB server port for clients such as ddmlib that cannot use ADB_SERVER_SOCKET."""
    daemon_threads = True
    block_on_close = False

    def verify_request(self, request, client_address):
        # Loopback is shared by every local account; accept only this client's own uid.
        # accept() already named the peer; a peer reset since then must not stop this server.
        try:
            local = request.getsockname()[:2]
        except OSError:
            peer_uid, states = None, ['unreadable']
        else:
            peer_uid, states = loopback_peer(local, client_address[:2])
        expected_uid = os.getuid()
        if peer_uid == expected_uid:
            return True
        self.refusals += 1
        reason = 'whose owner is unknown' if peer_uid is None else 'owned by another account'
        self.refusal_log.add(f'Android ADB relay: refused a loopback connection {reason} '
                             f'peer_uid={peer_uid if peer_uid is not None else "unknown"} expected_uid={expected_uid} '
                             f'peer_state={",".join(states) or "absent"} '
                             f'peer_port={client_address[1]} relay_port={self.server_address[1]} '
                             f'refusals={self.refusals} unlogged={self.refusal_log.dropped} time={time.time():.3f}')
        return False


class RelayHandler(socketserver.BaseRequestHandler):
    prefix = b''

    def handle(self):
        channel = None
        try:
            channel = connection(dict(operation='tunnel', token=self.server.token))
            response(channel)
            if isinstance(channel, socket.socket):
                channel.settimeout(None)
                channel.sendall(self.prefix)
            elif self.prefix:
                channel.stdin.write(self.prefix)
                channel.stdin.flush()
            bridge(self.request, channel)
            channel = None
        except (Error, OSError, ValueError):
            pass
        finally:
            if channel is not None:
                with contextlib.suppress(OSError, ValueError):
                    close(channel)


def adb_read(stream, size):
    data = bytearray()
    while len(data) < size:
        part = stream.recv(size - len(data))
        if not part:
            raise Error('transport', 'viewer ADB connection closed')
        data.extend(part)
    return bytes(data)


def adb_request(stream, command):
    payload = command.encode()
    stream.sendall(f'{len(payload):04x}'.encode() + payload)
    status = adb_read(stream, 4)
    if status == b'FAIL':
        raise AdbFailure('transport', 'viewer ADB service is unavailable')
    if status != b'OKAY':
        raise Error('transport', 'viewer ADB request failed')


def server_kill(service):
    """ADB server services that stop the shared server rather than reach the device."""
    return re.fullmatch(r'host(?:-serial:.+|-transport-id:[0-9]+|-usb|-local)?:kill', service) is not None


class ShareAdbHandler(RelayHandler):
    """Keep the lease's ADB server alive when a laptop adb of another version sends host:kill.

    This protects against a mismatched adb restarting the shared server; it is not a security
    boundary. Anyone who can reach this socket already has the lease's full ADB access."""

    def handle(self):
        try:
            self.request.settimeout(30)
            header = adb_read(self.request, 4)
            service = adb_read(self.request, int(header, 16))
            if server_kill(service.decode(errors='replace')):
                message = b'shared Android ADB server cannot be stopped; use adb with server protocol 41'
                self.request.sendall(b'FAIL' + f'{len(message):04x}'.encode() + message)
                return
            self.request.settimeout(None)
        except (Error, OSError, ValueError):
            return
        self.prefix = header + service
        super().handle()


class ViewerSessions:
    """scrcpy media relay state shared by the loopback viewer and the Unix-socket share."""
    daemon_threads = True
    block_on_close = False
    exclusive = False

    def __init__(self, *args, **kwargs):
        self.clients, self.clients_lock = set(), threading.Lock()
        self.pending, self.setup_order = [], threading.Condition()
        self.closing = False
        super().__init__(*args, **kwargs)

    def process_request(self, request, client_address):
        # scrcpy identifies video/audio/control by connection order, not a header.
        # Record accept order before ThreadingMixIn schedules independent handlers.
        with self.setup_order:
            self.pending.append(request)
        try:
            super().process_request(request, client_address)
        except Exception:
            with self.setup_order:
                self.pending.remove(request)
                self.setup_order.notify_all()
            raise

    @contextlib.contextmanager
    def setup_turn(self, request):
        with self.setup_order:
            self.setup_order.wait_for(lambda: self.closing or self.pending[0] is request)
        try:
            if self.closing:
                raise Error('transport', 'viewer connection closed')
            yield
        finally:
            with self.setup_order:
                self.pending.remove(request)
                self.setup_order.notify_all()

    def server_close(self):
        super().server_close()
        with self.clients_lock:
            self.closing = True
            for stream in self.clients:
                with contextlib.suppress(OSError):
                    stream.shutdown(socket.SHUT_RDWR)
        with self.setup_order:
            self.setup_order.notify_all()


class ViewerRelay(ViewerSessions, socketserver.ThreadingTCPServer):
    pass


class ViewerHandler(socketserver.BaseRequestHandler):
    def handle(self):
        channel = None
        stage = 'forward lookup'
        started = time.monotonic()
        with self.server.clients_lock:
            self.server.clients.add(self.request)
        try:
            # scrcpy's ADB forward lives in the remote runtime namespace. Resolve its
            # exact device socket and carry media through the existing lease facade.
            # TCP connect returns before this handler runs. scrcpy may remove the
            # forward after opening audio/control, so retain the first verified target.
            with self.server.setup_turn(self.request):
                if self.server.exclusive and self.server.target is not None:
                    # A new scrcpy session registers its own forward before connecting. The newest
                    # session wins, so a half-open one left by a sleeping laptop never locks it out.
                    if any(target != self.server.target for target in self.forward_targets()):
                        with self.server.clients_lock:
                            for stream in self.server.clients - {self.request}:
                                with contextlib.suppress(OSError):
                                    stream.shutdown(socket.SHUT_RDWR)
                        self.server.target, self.server.media_started = None, False
                if self.server.target is None:
                    targets = self.forward_targets()
                    if len(targets) != 1:
                        raise Error('transport', 'viewer forward was not found')
                    self.server.target = targets[0]
                    self.server.startup_deadline = time.monotonic() + VIEWER_START_TIMEOUT
                stage = 'server socket'
                retry_delay = 0.1
                while True:
                    remaining = self.server.startup_deadline - time.monotonic()
                    if self.server.closing or (not self.server.media_started and remaining <= 0):
                        raise Error('transport', 'viewer server socket did not become ready')
                    channel = socket.socket(socket.AF_UNIX)
                    channel.settimeout(10 if self.server.media_started else min(10, remaining))
                    channel.connect(self.server.endpoint)
                    stage = 'device transport'
                    adb_request(channel, 'host:transport:' + self.server.serial)
                    stage = 'server socket'
                    try:
                        adb_request(channel, self.server.target)
                        break
                    except AdbFailure:
                        close(channel)
                        channel = None
                        # A cold guest may not have opened scrcpy's device socket yet.
                        # Only its explicit FAIL is retryable; transport/EOF errors
                        # and failures on later media streams remain terminal.
                        remaining = self.server.startup_deadline - time.monotonic()
                        if self.server.media_started or self.server.closing or remaining <= 0:
                            raise
                        readable, _, _ = select.select([self.request], [], [], min(retry_delay, remaining))
                        retry_delay = min(1, retry_delay * 2)
                        if readable and not self.request.recv(1, socket.MSG_PEEK):
                            raise Error('transport', 'viewer connection closed')
                if not self.server.media_started:
                    stage = 'initial media byte'
                    remaining = self.server.startup_deadline - time.monotonic()
                    if remaining <= 0:
                        raise Error('transport', 'viewer server socket did not become ready')
                    channel.settimeout(remaining)
                    # ADB accepting the socket is not scrcpy readiness. Its initial
                    # dummy byte must arrive within the same window and reach the
                    # caller unchanged before later media streams can start.
                    self.request.sendall(adb_read(channel, 1))
                    self.server.media_started = True
            channel.settimeout(None)
            bridge(self.request, channel)
        except (Error, OSError, ValueError) as exc:
            # Report our bounded failure after scrcpy exits, without logging socket
            # paths, request payloads, lease credentials or arbitrary OS messages.
            if not self.server.closing and self.server.failure is None:
                detail = str(exc) if isinstance(exc, Error) else type(exc).__name__
                self.server.failure = f'{stage} after {time.monotonic() - started:.1f}s: {detail}'
        finally:
            if channel is not None:
                close(channel)
            with self.server.clients_lock:
                self.server.clients.discard(self.request)
                if self.server.exclusive and not self.server.clients:
                    self.server.target, self.server.media_started = None, False

    def forward_targets(self):
        with socket.socket(socket.AF_UNIX) as query:
            query.settimeout(10)
            query.connect(self.server.endpoint)
            adb_request(query, 'host:list-forward')
            rows = adb_read(query, int(adb_read(query, 4), 16)).decode().splitlines()
        prefix = [self.server.serial, f'tcp:{self.server.forward_port}']
        return [parts[2] for row in rows if len(parts := row.split()) == 3
                and parts[:2] == prefix
                and re.fullmatch(r'localabstract:scrcpy_[0-9a-f]{8}', parts[2])]


class ShareViewerRelay(ViewerSessions, socketserver.ThreadingUnixStreamServer):
    """A private socket reached over SSH; each laptop scrcpy session gets a fresh target."""
    exclusive = True


def start_viewer_relay(endpoint, serial, server_class=ViewerRelay, address=('127.0.0.1', 0), forward_port=None):
    server = server_class(address, ViewerHandler)
    server.endpoint, server.serial = str(endpoint), serial
    # scrcpy's adb forward names this port; a loopback relay listens on the same one.
    server.forward_port = forward_port or server.server_address[1]
    server.target = None
    server.media_started = False
    server.failure = None
    threading.Thread(target=server.serve_forever, daemon=True).start()
    return server


def read_lease(path):
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
    with os.fdopen(fd) as source:
        info = os.fstat(source.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid() or info.st_mode & 0o077:
            raise Error('credential', 'lease file must be a private regular file owned by the caller')
        return json.load(source)


def save_lease(path, value):
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
    with os.fdopen(fd, 'w') as output:
        json.dump(value, output)
        output.flush()
        os.fsync(output.fileno())


def attribution(args):
    # Display labels never authorize a lease. Caller can explicitly select context outside a workspace.
    project = args.project or os.environ.get('SUBYARD_PROJECT_ID') or Path.cwd().name
    yard = args.yard or os.environ.get('SUBYARD_YARD_NAME') or os.environ.get('YARD_NAME', 'unknown')
    for directory in (Path.cwd(), *Path.cwd().parents):
        metadata = directory / '.subyard-meta.json'
        try:
            present = metadata.is_file()
        except OSError:
            # An unreadable directory (e.g. /root after runuser) has no visible metadata;
            # attribution is display-only and must not fail the command.
            continue
        if present:
            try:
                if metadata.is_symlink() or metadata.stat().st_size > 65536:
                    raise ValueError('invalid metadata file')
                record = json.loads(metadata.read_text())
                if record.get('schema') != 1 or record.get('projectId') != directory.name:
                    raise ValueError('mismatched workspace identity')
                project = args.project or record.get('name', project)
                yard = args.yard or record.get('yard', yard)
            except (OSError, ValueError):
                raise Error('owner', 'workspace attribution metadata is invalid')
            break
    return dict(yard=yard, project=project, run=secrets.token_hex(8), purpose=args.purpose)


def telemetry_correlation(owner, allocation=None, token=None):
    """An optional local observer; no telemetry field changes the native request."""
    if not os.environ.get('SUBYARD_AGENT_RUN_ID') or not os.environ.get('SUBYARD_TELEMETRY_DATA_DIR'):
        return
    helper = Path('/usr/local/lib/subyard-telemetry/broker-correlation.py')
    if not helper.is_file():
        return
    try:
        body = dict(kind='android', owner_id=owner['yard'], yard_id=owner['yard'],
                    project_id=owner['project'], correlation_id=owner['run'], phase='held' if allocation else 'request')
        if allocation:
            import hashlib
            route = dict(control=CONTROL, capability=hashlib.sha256(
                ('subyard-observer/v1:' + token).encode()).hexdigest())
            command = transport()
            if command:
                if (len(command) == 9 and command[0:2] == ['incus', 'exec'] and command[3] == '--project'
                        and command[5:] == ['--', 'python3', '/usr/local/lib/subyard-android/client.py', '_wire']):
                    route.update(instance=command[2], project=command[4])
                else:
                    return  # A transport requiring a new capability is explicitly unsupported.
            body.update(slot_id=allocation['slot_id'], resource_generation=allocation['generation'], transport=route)
        subprocess.run([sys.executable, '-B', str(helper)], input=json.dumps(body).encode(), timeout=0.5,
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=False)
    except (OSError, ValueError, subprocess.SubprocessError):
        pass


def requester_identity(pid):
    if pid <= 1:
        return None
    try:
        # comm can contain spaces and parentheses; starttime follows its final ')'.
        fields = Path(f'/proc/{pid}/stat').read_text().rsplit(')', 1)[1].split()
        return fields[19] if fields[0] not in ('Z', 'X') else None
    except (OSError, IndexError):
        return None


def acquire(args, token, requester_alive=lambda: True):
    request = {key: value for key in ('device', 'api', 'variant', 'abi')
               if (value := getattr(args, key, None)) is not None}
    deadline = time.monotonic() + args.wait
    owner = attribution(args)
    telemetry_correlation(owner)
    while True:
        if not requester_alive():
            raise Error('owner', 'requesting session ended')
        try:
            rpc('reserve', token=token, request=request, owner=owner)
            break
        except Error as exc:
            if exc.code != 'busy' or args.wait == 0:
                raise
            if time.monotonic() >= deadline:
                raise Error('timeout', 'timed out waiting for an Android emulator slot') from exc
            time.sleep(min(1, max(0, deadline - time.monotonic())))
    last_renew = args.last_renew = time.monotonic()
    while True:
        if not requester_alive():
            raise Error('owner', 'requesting session ended')
        result = rpc('allocation', token=token)
        if not requester_alive():
            raise Error('owner', 'requesting session ended')
        if time.monotonic() - last_renew >= HEARTBEAT:
            rpc('renew', token=token)
            last_renew = args.last_renew = time.monotonic()
        if result['state'] == 'held':
            telemetry_correlation(owner, result, token)
            return result
        time.sleep(0.5)


def relay_directory():
    error = Error('transport', 'could not create a private directory with a short ADB socket path')
    try:
        bases = dict.fromkeys((tempfile.gettempdir(), '/tmp'))
    except OSError:
        bases = ('/tmp',)
    for base in bases:
        try:
            directory = Path(tempfile.mkdtemp(prefix='subyard-emu-', dir=base))
        except OSError:
            continue
        if len(os.fsencode(directory / 'adb.sock')) < 108:
            try:
                directory.chmod(0o700)
                return directory
            except OSError:
                pass
        try:
            directory.rmdir()
        except OSError:
            raise error from None
    raise error


def start_relay(token, path):
    server = Relay(str(path), RelayHandler)
    server.token = token
    os.chmod(path, 0o600)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    return server


def tcp_listener():
    listener = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    try:
        listener.bind(('127.0.0.1', 0))
        listener.listen(socket.SOMAXCONN)
    except OSError:
        listener.close()
        raise
    return listener


def start_tcp_relay(token, listener):
    """Serve an already bound loopback listener through the same lease-capability tunnel."""
    server = TcpRelay(listener.getsockname(), RelayHandler, bind_and_activate=False)
    server.socket.close()
    server.socket, server.server_address = listener, listener.getsockname()
    server.token, server.refusals, server.refusal_log = token, 0, RefusalLog()
    threading.Thread(target=server.serve_forever, daemon=True).start()
    return server


def adb_preflight(port):
    """Answer host:version through the TCP relay before any command starts."""
    try:
        with socket.create_connection(('127.0.0.1', port), timeout=ADB_PREFLIGHT_TIMEOUT) as stream:
            adb_request(stream, 'host:version')
            int(adb_read(stream, int(adb_read(stream, 4), 16)), 16)
    except (Error, OSError, ValueError) as exc:
        raise Error('transport', 'allocation ADB server did not answer host:version through the relay; '
                    'the command was not started') from exc


def gradle_without_daemon(options):
    """A Gradle daemon leaves the command's process group, outlives the lease and keeps the
    closed ADB port it read once. Gradle's client honors this property over project settings;
    an explicit caller choice is kept."""
    options = options or ''
    if re.search(r'(?:^|\s)-Dorg\.gradle\.daemon(?:=|\s|$)', options):
        return {}
    return dict(GRADLE_OPTS=(options + ' ' if options.strip() else '') + '-Dorg.gradle.daemon=false')


def context(allocation, endpoint, port=None):
    port = {} if port is None else dict(ANDROID_ADB_SERVER_PORT=str(port))
    return dict(ANDROID_SERIAL=allocation['android_serial'], ADB_SERVER_SOCKET='localfilesystem:' + str(endpoint), **port,
                SUBYARD_EMU_SLOT=allocation['slot_id'], SUBYARD_EMU_GENERATION=str(allocation['generation']),
                SUBYARD_EMU_DEVICE=allocation['request']['device'], SUBYARD_EMU_API=str(allocation['request']['api']),
                SUBYARD_EMU_ANDROID_VERSION=allocation['request']['android_version'],
                SUBYARD_EMU_VARIANT=allocation['request']['variant'], SUBYARD_EMU_ABI=allocation['request']['abi'])


def parser():
    result = argparse.ArgumentParser(description='Exclusive Android emulators; profile defaults: phone, API 36, google_apis/x86_64. '
                                     f'Heartbeat {HEARTBEAT}s; lease TTL {TTL}s. See catalog/status for configured defaults.',
                                     epilog='Agents: use run -- COMMAND for automatic renewal and release. '
                                     'To share your screen, acquire --lease-file ABSOLUTE_PATH and renew the lease while working; '
                                     'the operator opens yard -Y OWNER/YARD emu view --lease-file ABSOLUTE_PATH on their laptop. '
                                     'For a remote yard this path is inside the selected yard. Without Subyard on the laptop, '
                                     'share --web --control --lease-file ABSOLUTE_PATH prints a browser link for the operator, '
                                     'and share without --web prints ssh and scrcpy commands.')
    commands = result.add_subparsers(dest='verb', required=True)
    commands.add_parser('catalog')
    commands.add_parser('status')
    commands.add_parser('down', help='operator: drain all slots')
    commands.add_parser('revoke', help='operator: revoke one slot').add_argument('--slot', required=True)
    for name in ('run', 'acquire', 'view'):
        command = commands.add_parser(name)
        command.add_argument('--device', choices=('phone', 'tablet'))
        command.add_argument('--api', type=int, choices=(34, 35, 36))
        command.add_argument('--variant', choices=('google_apis', 'google_apis_playstore'))
        command.add_argument('--abi', choices=('x86_64',))
        command.add_argument('--wait', type=int, default=0, metavar='SECONDS')
        command.add_argument('--yard')
        command.add_argument('--project')
        command.add_argument('--purpose', default='android-development')
        if name in ('view', 'acquire'):
            command.add_argument('--lease-file', required=name == 'acquire')
        if name == 'view':
            command.add_argument('--control', action='store_true', help='enable viewer input (default view-only)')
        if name in ('view', 'run'):
            command.add_argument('command', nargs=argparse.REMAINDER)
    for name in ('renew', 'release'):
        commands.add_parser(name).add_argument('--lease-file', required=True)
    share = commands.add_parser('share', help='share this lease screen: a browser link or laptop SSH and scrcpy commands',
                                description='Relay the leased screen to scrcpy on an operator laptop that can SSH '
                                'to the owner, or with --web to a browser link served over the owner HTTPS route. '
                                'The share never renews the lease; it stops with release, expiry or unshare, '
                                'and so do the printed SSH command and link. The newest viewer session replaces an earlier one.')
    share.add_argument('--lease-file', required=True)
    share.add_argument('--web', action='store_true',
                       help='print a browser link instead of laptop commands (container yards with owner Tailscale HTTPS)')
    share.add_argument('--control', action='store_true', help='allow viewer input: taps, keys and text (default view-only)')
    share.add_argument('--max-size', type=int, default=SHARE_MAX_SIZE, metavar='PIXELS',
                       help=f'viewer resolution limit (default {SHARE_MAX_SIZE}; 0 keeps the device size)')
    commands.add_parser('unshare', help='stop sharing a lease screen').add_argument('--lease-file', required=True)
    sdk = commands.add_parser('sdk', help='list or add shared build SDK packages').add_subparsers(dest='sdk_verb', required=True)
    sdk.add_parser('list', help='installed packages: defaults and added')
    install = sdk.add_parser('install', help='add packages; Google SDK licenses are accepted automatically')
    install.add_argument('packages', nargs='+', metavar='ID',
                         help="platforms;android-N[.M], build-tools;X.Y.Z[-rcN], ndk;X.Y.Z or cmake;X.Y.Z")
    cache = commands.add_parser('cache').add_subparsers(dest='cache_verb', required=True)
    cache.add_parser('prune').add_argument('--dry-run', action='store_true')
    prepare = cache.add_parser('prepare')
    prepare.add_argument('--api', type=int, choices=(34, 35, 36), required=True)
    prepare.add_argument('--variant', choices=('google_apis', 'google_apis_playstore'))
    prepare.add_argument('--abi', choices=('x86_64',))
    return result


def relay_daemon(path, descriptor):
    listener = socket.socket(fileno=int(descriptor))
    lease = read_lease(path)
    server = start_relay(lease['token'], lease['endpoint'])
    tcp = start_tcp_relay(lease['token'], listener)
    try:
        while True:
            try:
                rpc('allocation', token=lease['token'])
            except (Error, OSError):
                return
            time.sleep(2)
    finally:
        for relay in (tcp, server):
            relay.shutdown()
            relay.server_close()
        Path(lease['endpoint']).unlink(missing_ok=True)
        with contextlib.suppress(OSError):
            Path(lease['endpoint']).parent.rmdir()


def share_directory(lease_file):
    return Path(str(lease_file) + '.share')


def share_record_path(lease_file):
    return share_directory(lease_file) / 'record.json'


def lease_digest(token):
    import hashlib
    return hashlib.sha256(('subyard-share/v1:' + token).encode()).hexdigest()


def live_share(lease_file):
    """The share daemon's record, or None when no daemon of that record still runs."""
    path = share_record_path(lease_file)
    try:
        record = read_lease(path)
    except (FileNotFoundError, ValueError):
        return None
    except OSError as exc:
        # For example <lease>.share is not a directory or the record is a symlink.
        raise Error('credential', f'share record {path} is unreadable: {exc.strerror or exc}') from None
    try:
        alive = requester_identity(record['pid']) == record['start']
    except (KeyError, TypeError):
        return None
    return record if alive else None


SHARE_SOCKETS = ('pool.sock', 'adb.sock', 'media.sock')


@contextlib.contextmanager
def share_lock(lease_file, create=True):
    """Hold the lease's share lock; yields None when there is no share directory and create is false.

    clear_share removes the lock file while holding it, so a waiter retries on a fresh one."""
    import fcntl
    directory = share_directory(lease_file)
    while True:
        if create:
            with contextlib.suppress(FileExistsError):
                directory.mkdir(mode=0o700)
        try:
            info = directory.lstat()
        except FileNotFoundError:
            if create:
                continue
            yield None
            return
        if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.getuid() or info.st_mode & 0o077:
            raise Error('credential', f'share directory {directory} must be a private directory owned by the caller')
        try:
            fd = os.open(directory / 'lock', os.O_RDWR | os.O_CREAT | os.O_NOFOLLOW, 0o600)
        except FileNotFoundError:
            continue
        with os.fdopen(fd) as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            held = os.fstat(fd)
            try:
                current = os.stat(directory / 'lock', follow_symlinks=False)
            except FileNotFoundError:
                continue
            if (current.st_dev, current.st_ino) != (held.st_dev, held.st_ino):
                continue
            yield directory
            return


def clear_share(lease_file):
    """Stop the lease's share daemon and remove its directory; the caller holds no share lock."""
    with share_lock(lease_file, create=False) as directory:
        if directory is None:
            return
        record = live_share(lease_file)
        if record is not None:
            stop_share(record)
        for name in ('record.json', *SHARE_SOCKETS):
            (directory / name).unlink(missing_ok=True)
        (directory / 'lock').unlink()
        with contextlib.suppress(OSError):
            directory.rmdir()


def stop_share(record):
    with contextlib.suppress(ProcessLookupError):
        os.kill(record['pid'], signal.SIGTERM)
    deadline = time.monotonic() + 10
    while requester_identity(record['pid']) == record['start'] and time.monotonic() < deadline:
        time.sleep(0.05)
    if requester_identity(record['pid']) == record['start']:
        raise Error('transport', 'the shared viewer relay did not stop')


def share_daemon(lease_file, options='{}'):
    options = json.loads(options)
    lease = read_lease(lease_file)
    directory = share_directory(lease_file)
    record_path = share_record_path(lease_file)
    def stop(signum, _frame):
        raise SystemExit(128 + signum)
    signal.signal(signal.SIGTERM, stop)
    signal.signal(signal.SIGHUP, stop)
    sockets = [directory / name for name in SHARE_SOCKETS]
    relays = []
    owned = {}
    try:
        for path in sockets:
            path.unlink(missing_ok=True)
        relays.append(start_relay(lease['token'], sockets[0]))
        adb = Relay(str(sockets[1]), ShareAdbHandler)
        adb.token = lease['token']
        os.chmod(sockets[1], 0o600)
        threading.Thread(target=adb.serve_forever, daemon=True).start()
        relays.append(adb)
        forward_port = 27183
        relays.append(start_viewer_relay(sockets[0], lease['allocation']['android_serial'], ShareViewerRelay,
                                         str(sockets[2]), forward_port))
        os.chmod(sockets[2], 0o600)
        web_secret = None
        if options.get('web'):
            import web
            web_secret = secrets.token_urlsafe(24)
            relays.append(web.Gateway(sockets[0], lease['allocation']['android_serial'], web_secret,
                                      options['web']['control'], options['web']['max_size']))
        for path in sockets:
            info = path.lstat()
            owned[path] = (info.st_dev, info.st_ino)
        # Laptop ports differ per share so a still-open tunnel of an earlier share never collides.
        laptop = 20000 + 2 * secrets.randbelow(5000)
        record = dict(pid=os.getpid(), start=requester_identity(os.getpid()), id=secrets.token_hex(4),
                      lease=lease_digest(lease['token']), laptop_adb=laptop, laptop_media=laptop + 1,
                      forward_port=forward_port, web=options.get('web'), web_secret=web_secret)
        staged = directory / ('.record.' + secrets.token_hex(4))
        save_lease(staged, record)
        os.replace(staged, record_path)
        while True:
            # As the lease relay: the share never renews and ends with the lease, release, expiry or unshare.
            try:
                if rpc('allocation', token=lease['token'])['state'] != 'held':
                    return
            except (Error, OSError, ValueError, KeyError):
                return
            time.sleep(2)
    finally:
        for relay in reversed(relays):
            relay.shutdown()
            relay.server_close()
        with contextlib.suppress(OSError, ValueError, KeyError, Error):
            if read_lease(record_path)['pid'] == os.getpid():
                record_path.unlink()
        # A successor daemon may already serve new sockets at these paths; remove only this daemon's.
        for path, identity in owned.items():
            with contextlib.suppress(OSError):
                info = path.lstat()
                if (info.st_dev, info.st_ino) == identity:
                    path.unlink()


def share_wait(lease_file):
    """The owner's second SSH hop runs this; the hop and the laptop tunnel end with the share."""
    while live_share(lease_file) is not None:
        time.sleep(1)


def owner_route():
    """The owner SSH route published by yard setup; refusals name the supported alternative."""
    yard = os.environ.get('SUBYARD_YARD_NAME') or os.environ.get('YARD_NAME')
    repair = f'yard -Y {yard} init' if yard and re.fullmatch(r'[a-z0-9][a-z0-9-]*', yard) else 'yard init'
    try:
        route = json.loads(Path(OWNER_SSH_ROUTE).read_text())
    except FileNotFoundError:
        return None, f'this yard has no owner SSH route; run {repair} on the owner, or use yard emu view'
    except (OSError, ValueError):
        return None, f'the owner SSH route in {OWNER_SSH_ROUTE} is unreadable; run {repair} on the owner'
    if (not isinstance(route, dict) or route.get('version') != 1 or type(route.get('port')) is not int
            or not 0 < route['port'] < 65536 or not all(isinstance(route.get(key), str) for key in ('user', 'alias', 'home'))
            or not isinstance(route.get('host', ''), str) or not re.fullmatch(r'|[A-Za-z0-9][A-Za-z0-9.:-]*', route.get('host', ''))):
        return None, f'the owner SSH route in {OWNER_SSH_ROUTE} is invalid; run {repair} on the owner'
    unusable = [f'{key} {route[key]!r}' for key, pattern in (('user', SHARE_NAME), ('alias', SHARE_NAME), ('home', SHARE_PATH))
                if not pattern.fullmatch(route[key])]
    if unusable:
        return None, ('the owner ' + ', '.join(unusable) + ' cannot form share socket paths and commands; '
                      'use yard emu view')
    if not route.get('host'):
        return None, ('the owner has no Tailscale or private address; set OWNER_SSH_HOST and run '
                      f'{repair} on the owner, or use yard emu view')
    return route, None


def owner_socket_directory(route, record):
    return f"{route['home']}/.cache/subyard-emu/{record['id']}"


def share_commands(route, allocation, record, args):
    import shlex
    owner = owner_socket_directory(route, record)
    socket_dir = share_directory(args.lease_file)
    wait = shlex.join(['python3', str(Path(__file__).resolve()), '_share-wait', args.lease_file])
    # The owner's socket directory lives only as long as the hop.
    remove = shlex.join(['rm', '-f', f'{owner}/adb.sock', f'{owner}/media.sock']) + '; ' + shlex.join(['rmdir', owner])
    hop = shlex.join(['sh', '-c', 'umask 077 && ' + shlex.join(['mkdir', '-p', owner]) + ' || exit 1; '
                      + 'trap ' + shlex.quote(remove) + " EXIT; trap 'exit 129' HUP INT TERM; " + shlex.join(
        ['ssh', '-t', '-o', 'ControlPath=none', '-o', 'ExitOnForwardFailure=yes', '-o', 'StreamLocalBindUnlink=yes',
         '-L', f'{owner}/adb.sock:{socket_dir}/adb.sock', '-L', f'{owner}/media.sock:{socket_dir}/media.sock',
         route['alias'], wait])])
    tunnel = ['ssh', '-t', '-o', 'ControlPath=none', '-o', 'ExitOnForwardFailure=yes', '-p', str(route['port']),
              '-L', f"127.0.0.1:{record['laptop_adb']}:{owner}/adb.sock",
              '-L', f"127.0.0.1:{record['laptop_media']}:{owner}/media.sock",
              f"{route['user']}@{route['host']}", hop]
    viewer = [f"ANDROID_ADB_SERVER_PORT={record['laptop_adb']}", 'scrcpy', '--serial=' + allocation['android_serial'],
              '--no-audio', f'--max-size={args.max_size}', *([] if args.control else ['--no-control']),
              f"--port={record['forward_port']}", '--tunnel-host=127.0.0.1', f"--tunnel-port={record['laptop_media']}"]
    return shlex.join(tunnel), ' '.join(viewer)


def web_port_busy():
    """Whether another lease's browser share already serves this yard's viewer port."""
    import web
    with socket.socket() as probe:
        probe.settimeout(1)
        return probe.connect_ex(('127.0.0.1', web.PORT)) == 0


def share(args):
    args.lease_file = str(Path(args.lease_file).absolute())
    refusals = []
    # Positive L1 detection: only the yard holds the pool configuration and the owner route.
    l1 = transport() is None and Path(POOL_CONFIG).is_file()
    if not l1:
        refusals.append('share runs in the L1 yard, not in a project environment or on the owner; '
                        'give the operator the yard and lease path for yard -Y OWNER/YARD emu view --lease-file PATH')
    directory = share_directory(args.lease_file)
    route = web_url = None
    if args.web:
        import web
        web_url, problem = web.route()
        if problem:
            refusals.append(problem)
    else:
        route, problem = owner_route()
        if problem:
            refusals.append(problem)
        if not SHARE_PATH.fullmatch(args.lease_file):
            refusals.append('the lease file path may contain only letters, digits and . _ + @ - for shared commands; '
                            'choose another path')
        if route and len(os.fsencode(owner_socket_directory(route, dict(id='0' * 8)) + '/media.sock')) >= 108:
            refusals.append(f"the owner share socket path under {route['home']} exceeds 107 bytes; use yard emu view")
    if len(os.fsencode(directory / 'media.sock')) >= 108:
        refusals.append(f'the share socket path {directory}/media.sock exceeds 107 bytes; choose a shorter lease file path')
    allocation = None
    try:
        lease = read_lease(args.lease_file)
    except Error as exc:
        refusals.append(str(exc))
    except (OSError, ValueError):
        refusals.append('lease file is unreadable')
    else:
        if l1:
            try:
                allocation = rpc('allocation', token=lease['token'])
                if allocation['state'] != 'held':
                    refusals.append('lease is not ready for a viewer')
            except Error as exc:
                refusals.append(f'lease is not active: {exc}')
    if refusals:
        raise Error('share', '; '.join(refusals))
    wanted = dict(control=args.control, max_size=args.max_size) if args.web else None
    # Concurrent shares of one lease start one daemon.
    with share_lock(args.lease_file):
        record = live_share(args.lease_file)
        if record is not None and (record.get('lease') != lease_digest(lease['token'])
                                   or (wanted and record.get('web') != wanted)):
            # A daemon of an earlier lease in this file never serves the new one; a changed
            # browser view restarts the daemon, which ends its earlier link and sessions.
            stop_share(record)
            record = None
        if record is None:
            busy = Error('share', 'the browser viewer port is in use: another lease in this yard is shared in a '
                         'browser; its agent runs android-broker unshare first, or share this lease without --web')
            if wanted and web_port_busy():
                raise busy
            share_record_path(args.lease_file).unlink(missing_ok=True)
            options = json.dumps(dict(web=wanted) if wanted else {})
            process = subprocess.Popen([sys.executable, str(Path(__file__).resolve()), '_share', args.lease_file, options],
                                       stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                                       start_new_session=True)
            deadline = time.monotonic() + 10
            while (record := live_share(args.lease_file)) is None and process.poll() is None and time.monotonic() < deadline:
                time.sleep(0.05)
            if record is None or record['pid'] != process.pid:
                with contextlib.suppress(ProcessLookupError):
                    process.terminate()
                # The viewer port bind decides between concurrent shares of different leases.
                if wanted and web_port_busy():
                    raise busy
                raise Error('transport', 'could not start the shared viewer relay')
    if args.web:
        print('Share this link with the operator; it opens the Android screen in a browser'
              f"{' with input' if args.control else ' (view only)'}:\n"
              f"   {web_url}#{record['web_secret']}\n"
              'The newest browser tab replaces an earlier one. The link ends with the lease, release or unshare.\n'
              f'Stop sharing: android-broker unshare --lease-file {args.lease_file}')
        return 0
    tunnel, viewer = share_commands(route, allocation, record, args)
    print('Share this Android screen with an operator who can SSH to the owner. On their computer:\n'
          f'1. keep this running; it ends when sharing stops:\n   {tunnel}\n'
          f'2. in another terminal (scrcpy 2.0 or newer):\n   {viewer}\n'
          f'Stop sharing: android-broker unshare --lease-file {args.lease_file}')
    return 0


def unshare(args):
    args.lease_file = str(Path(args.lease_file).absolute())
    clear_share(args.lease_file)
    print('Android screen is not shared')
    return 0


def wire():
    # Owner-side byte transport: first line is private control data, never an argument or log.
    request = json.loads(sys.stdin.buffer.readline(16385))
    if request.get('operation') == 'lease':
        try:
            path = request.get('lease_file', '')
            if not isinstance(path, str) or not Path(path).is_absolute():
                raise Error('credential', 'remote lease file requires an absolute path in the selected yard')
            lease = read_lease(path)
            payload = dict(ok=True, result=dict(token=lease['token']))
        except (OSError, ValueError, KeyError, Error):
            payload = dict(ok=False, error='credential',
                           message='remote lease file must exist in the selected yard and be a private regular file owned by the yard user')
        sys.stdout.buffer.write(json.dumps(payload).encode() + b'\n')
        sys.stdout.buffer.flush()
        return
    stream = socket.socket(socket.AF_UNIX)
    config = json.loads(Path(POOL_CONFIG).read_text())
    address = (Path(config['state_root']) / 'admin.sock' if request.get('operation') in ('drain', 'revoke')
               else Path(config['public_root']) / 'control.sock')
    stream.connect(str(address))
    stream.sendall(json.dumps(request).encode() + b'\n')
    if request.get('operation') != 'tunnel':
        payload = line(stream)
        sys.stdout.buffer.write(json.dumps(payload).encode() + b'\n')
        sys.stdout.buffer.flush()
        stream.close()
        return
    payload = line(stream)
    sys.stdout.buffer.write(json.dumps(payload).encode() + b'\n')
    sys.stdout.buffer.flush()
    if not payload.get('ok'):
        stream.close()
        return
    def send():
        try:
            while data := os.read(sys.stdin.fileno(), 65536):
                stream.sendall(data)
        finally:
            with contextlib.suppress(OSError):
                stream.shutdown(socket.SHUT_WR)
    thread = threading.Thread(target=send, daemon=True)
    thread.start()
    try:
        while data := stream.recv(65536):
            sys.stdout.buffer.write(data)
            sys.stdout.buffer.flush()
    finally:
        stream.close()


def validate(argv=None):
    args = parser().parse_args(argv)
    if hasattr(args, 'wait') and not 0 <= args.wait <= 3600:
        parser().error('--wait must be between 0 and 3600 seconds')
    if args.verb == 'view' and os.environ.get('SUBYARD_RESOURCE_SESSION_TRANSPORT') and args.lease_file and not Path(args.lease_file).is_absolute():
        parser().error('--lease-file requires an absolute path in the selected remote yard')
    if args.verb == 'share' and not 0 <= args.max_size <= 4096:
        parser().error('--max-size must be between 0 and 4096')
    if args.verb == 'run' and (not args.command or args.command[0] != '--' or len(args.command) == 1):
        parser().error('run requires -- COMMAND [ARG...]')
    return args


def assessment(argv):
    args = validate(argv)
    changed = args.verb not in ('status', 'catalog')
    consequences = []
    if args.verb == 'cache' and getattr(args, 'dry_run', False):
        changed = False
    if args.verb in ('down', 'revoke'):
        slots = rpc('status')['slots']
        if args.verb == 'revoke':
            slots = [slot for slot in slots if slot['slot_id'] == args.slot]
            if not slots:
                raise Error('request', 'unknown Android pool slot')
        changed = any(slot['state'] != 'available' for slot in slots)
        if changed:
            consequences = ['close selected Android leases and stop their runtimes']
    print(json.dumps(dict(schema='yard.resource-action-assessment.v1', action=args.verb,
                          changed=changed, consequences=consequences), separators=(',', ':')))


def main(argv=None):
    args = validate(argv)
    if args.verb in ('status', 'catalog'):
        print(json.dumps(rpc(args.verb), indent=2))
        return 0
    if args.verb == 'sdk':
        if args.sdk_verb == 'list':
            result = rpc('sdk-list')
        else:
            result = rpc('sdk-install', timeout=SDK_INSTALL_TIMEOUT + 60, packages=args.packages)
            if result.get('accepted_for'):
                print('Android: accepted Google Android SDK licenses for ' + ', '.join(result['accepted_for']),
                      file=sys.stderr)
        print(json.dumps(result, indent=2))
        return 0
    if args.verb == 'cache':
        if args.cache_verb == 'prune':
            result = rpc('prune', dry_run=args.dry_run)
        else:
            request = {key: value for key in ('api', 'variant', 'abi') if (value := getattr(args, key)) is not None}
            result = rpc('prepare', timeout=960, request=request)
        print(json.dumps(result, indent=2))
        return 0
    if args.verb in ('revoke', 'down'):
        print(json.dumps(rpc('revoke' if args.verb == 'revoke' else 'drain', slot=getattr(args, 'slot', None))))
        return 0
    if args.verb == 'share':
        return share(args)
    if args.verb == 'unshare':
        return unshare(args)
    if args.verb in ('renew', 'release'):
        lease = read_lease(args.lease_file)
        print(json.dumps(rpc(args.verb, token=lease['token']), indent=2))
        if args.verb == 'release':
            # A share ends with its lease; remove its yard directory too.
            clear_share(str(Path(args.lease_file).absolute()))
        return 0
    if args.verb == 'view':
        for program in ('scrcpy', 'adb'):
            if shutil.which(program) is None:
                raise Error('viewer', f'{program} must be installed on the machine running emu view')
    attached = args.verb == 'view' and args.lease_file
    if attached and os.environ.get('SUBYARD_RESOURCE_SESSION_TRANSPORT'):
        try:
            token = rpc('lease', lease_file=args.lease_file)['token']
        except Error as exc:
            if exc.code == 'request' and str(exc) == 'unknown Android pool operation':
                raise Error('transport', 'remote Android client is outdated; run yard -Y OWNER/YARD provision android to refresh it') from exc
            raise
    else:
        token = read_lease(args.lease_file)['token'] if attached else secrets.token_hex(32)
    retained = False
    server = None
    tcp_server = None
    listener = None
    viewer_server = None
    temporary = None
    child = None
    finished = threading.Event()
    heartbeat_failed = threading.Event()
    requester = os.getppid()
    identity = requester_identity(requester)
    def requester_alive():
        return identity is not None and os.getppid() == requester and requester_identity(requester) == identity
    def interrupted(signum, _frame):
        raise SystemExit(128 + signum)
    signal.signal(signal.SIGINT, interrupted)
    signal.signal(signal.SIGTERM, interrupted)
    signal.signal(signal.SIGHUP, interrupted)
    try:
        allocation = rpc('allocation', token=token) if attached else acquire(args, token, requester_alive)
        if allocation['state'] != 'held':
            raise Error('unavailable', 'lease is not ready for a viewer')
        temporary = relay_directory()
        endpoint = temporary / 'adb.sock'
        port = None
        if args.verb in ('run', 'acquire'):
            # ddmlib (AGP connected tests) uses only a loopback TCP ADB server port.
            listener = tcp_listener()
            port = listener.getsockname()[1]
        environment = context(allocation, endpoint, port)
        if args.verb == 'acquire':
            save_lease(args.lease_file, dict(token=token, endpoint=str(endpoint), adb_port=port, allocation=allocation))
            process = subprocess.Popen([sys.executable, str(Path(__file__).resolve()), '_relay', args.lease_file,
                                        str(listener.fileno())], pass_fds=(listener.fileno(),),
                                       stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                                       start_new_session=True)
            listener.close()
            listener = None
            deadline = time.monotonic() + 10
            while not endpoint.exists() and process.poll() is None and time.monotonic() < deadline:
                time.sleep(0.05)
            if not endpoint.exists():
                raise Error('transport', 'could not start allocation ADB relay')
            adb_preflight(port)
            retained = True
            print(json.dumps(dict(allocation=allocation, environment=environment, lease_file=args.lease_file), indent=2))
            return 0
        server = start_relay(token, endpoint)
        if listener is not None:
            tcp_server = start_tcp_relay(token, listener)
            listener = None
            adb_preflight(port)
        def heartbeat():
            last_renew = args.last_renew
            while not finished.wait(1):
                try:
                    if not requester_alive():
                        raise Error('owner', 'requesting session ended')
                    if time.monotonic() - last_renew < HEARTBEAT:
                        continue
                    rpc('renew', token=token)
                    last_renew = time.monotonic()
                except (Error, OSError, ValueError):
                    heartbeat_failed.set()
                    if child is not None:
                        with contextlib.suppress(ProcessLookupError):
                            os.killpg(child.pid, signal.SIGTERM)
                        try:
                            child.wait(timeout=5)
                        except subprocess.TimeoutExpired:
                            with contextlib.suppress(ProcessLookupError):
                                os.killpg(child.pid, signal.SIGKILL)
                    return
        command = args.command[1:] if args.command and args.command[0] == '--' else args.command
        if args.verb == 'view':
            viewer_server = start_viewer_relay(endpoint, allocation['android_serial'])
            port = str(viewer_server.server_address[1])
            command = ['scrcpy', *(command or []), *([] if args.control else ['--no-control']),
                       '--port=' + port, '--tunnel-host=127.0.0.1', '--tunnel-port=' + port]
        child_environment = dict(os.environ, **environment)
        if args.verb == 'run':
            child_environment.update(gradle_without_daemon(os.environ.get('GRADLE_OPTS')))
        child = subprocess.Popen(command, env=child_environment, start_new_session=True)
        if not attached:
            threading.Thread(target=heartbeat, daemon=True).start()
        code = child.wait()
        if args.verb == 'view' and code:
            print(f'Android viewer: child returncode {code}', file=sys.stderr)
        if code and viewer_server and viewer_server.failure:
            print('Android viewer: ' + viewer_server.failure, file=sys.stderr)
        if heartbeat_failed.is_set():
            raise Error('heartbeat', 'lease renewal failed; command was stopped')
        return code if code >= 0 else 128 - code
    finally:
        finished.set()
        if child is not None:
            with contextlib.suppress(ProcessLookupError):
                os.killpg(child.pid, signal.SIGTERM)
            try:
                child.wait(timeout=5)
            except subprocess.TimeoutExpired:
                pass
            with contextlib.suppress(ProcessLookupError):
                os.killpg(child.pid, signal.SIGKILL)
            child.wait()
        if not retained and not attached:
            try:
                rpc('release', token=token)
            except (Error, OSError, ValueError):
                print('Android release unconfirmed; pool owner will expire/drain the lease', file=sys.stderr)
        if viewer_server:
            viewer_server.shutdown()
            viewer_server.server_close()
        if listener is not None:
            listener.close()
        if tcp_server:
            tcp_server.shutdown()
            tcp_server.server_close()
        if server:
            server.shutdown()
            server.server_close()
        if temporary and not retained:
            (temporary / 'adb.sock').unlink(missing_ok=True)
            temporary.rmdir()


if __name__ == '__main__':
    try:
        if sys.argv[1:2] == ['_validate']:
            validate(sys.argv[2:])
            code = 0
        elif sys.argv[1:2] == ['_assessment']:
            assessment(sys.argv[2:])
            code = 0
        elif sys.argv[1:2] == ['_ready']:
            rpc('status')
            code = 0
        elif sys.argv[1:2] == ['_wire']:
            wire()
            code = 0
        elif sys.argv[1:2] == ['_relay']:
            relay_daemon(sys.argv[2], sys.argv[3])
            code = 0
        elif sys.argv[1:2] == ['_share']:
            share_daemon(*sys.argv[2:4])
            code = 0
        elif sys.argv[1:2] == ['_share-wait']:
            share_wait(sys.argv[2])
            code = 0
        else:
            code = main()
        raise SystemExit(code)
    except Error as exc:
        print(f'Android {exc.code}: {exc}', file=sys.stderr)
        raise SystemExit(3 if exc.code == 'busy' else 4 if exc.code == 'timeout' else 1)
    except (OSError, ValueError):
        print('Android pool unavailable; run yard provision android on the owner', file=sys.stderr)
        raise SystemExit(1)
