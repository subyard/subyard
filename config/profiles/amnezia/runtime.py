#!/usr/bin/env python3
"""Prepare the dedicated VPN environment; Amnezia owns VPN containers and peers."""
import argparse
import fcntl
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import pwd
import re
import shutil
import stat
import subprocess
import sys
import tempfile
import time

ROOT = Path(__file__).resolve().parent
STATE = Path('/srv/amnezia')
UNIT = 'subyard-amnezia.service'
ADMIN = 'amnezia'
MARKER = 'subyard-amnezia-native-v1'
SSH_POLICY = (f'Match User {ADMIN}\n AuthenticationMethods publickey\n PasswordAuthentication no\n'
              ' KbdInteractiveAuthentication no\n DisableForwarding yes\nMatch all\n')
TABLE = 'subyard_amnezia'
FIREWALL_STATE = Path('/run/subyard-amnezia-firewall.json')
DOCKER_CONFIG = Path('/etc/docker/daemon.json')
PUBLIC_DNS = ['1.1.1.1', '1.0.0.1']
DENIED = ('0.0.0.0/8', '10.0.0.0/8', '100.64.0.0/10', '127.0.0.0/8',
          '169.254.0.0/16', '172.16.0.0/12', '192.0.0.0/24', '192.0.2.0/24',
          '192.168.0.0/16', '198.18.0.0/15', '198.51.100.0/24',
          '203.0.113.0/24', '224.0.0.0/4', '240.0.0.0/4')


def run(*args, data=None, check=True):
    result = subprocess.run(args, input=data, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
    if check and result.returncode:
        raise RuntimeError('environment command failed: ' + args[0])
    return result


def protected(path, directory=False, modes=(0o600,)):
    info = path.lstat()
    if info.st_uid != 0 or stat.S_IMODE(info.st_mode) not in ((0o700,) if directory else modes):
        raise RuntimeError('VPN environment state has unsafe ownership or permissions')
    if not (stat.S_ISDIR(info.st_mode) if directory else stat.S_ISREG(info.st_mode)):
        raise RuntimeError('VPN environment state has an unsafe file type')


def atomic(path, content, mode=0o600):
    if path.exists() or path.is_symlink():
        protected(path, modes=(0o600, mode))
    descriptor, temporary = tempfile.mkstemp(prefix='.amnezia-', dir=path.parent)
    try:
        with os.fdopen(descriptor, 'w') as output:
            os.fchmod(output.fileno(), mode)
            os.fchown(output.fileno(), 0, 0)
            output.write(content)
            output.flush()
            os.fsync(output.fileno())
        os.replace(temporary, path)
        directory = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
        try:
            os.fsync(directory)
        finally:
            os.close(directory)
    finally:
        if os.path.exists(temporary):
            os.unlink(temporary)


def require_state_mount():
    if not stat.S_ISDIR(STATE.parent.lstat().st_mode) or not os.path.ismount(STATE.parent):
        raise RuntimeError('VPN state volume is not mounted at /srv')


def check_state():
    require_state_mount()
    if STATE.exists() or STATE.is_symlink():
        protected(STATE, True)
        if not (STATE / 'environment').exists():
            raise RuntimeError('legacy or unowned VPN state; use a fresh dedicated VPN yard')
        protected(STATE / 'environment')
        if (STATE / 'environment').read_text() != MARKER + '\n':
            raise RuntimeError('VPN environment ownership does not match')
        protected(STATE / 'settings.json')
        return True
    return False


def initialize():
    if check_state():
        return
    staging = Path(tempfile.mkdtemp(prefix='.amnezia-', dir=STATE.parent))
    os.chmod(staging, 0o700)
    try:
        atomic(staging / 'environment', MARKER + '\n')
        atomic(staging / 'settings.json', json.dumps(dict(enabled=False, endpoint='', port=0)) + '\n')
        os.rename(staging, STATE)
    finally:
        if staging.exists():
            shutil.rmtree(staging)


def settings():
    require_state_mount()
    protected(STATE, True)
    protected(STATE / 'environment')
    if (STATE / 'environment').read_text() != MARKER + '\n':
        raise RuntimeError('VPN environment ownership does not match')
    protected(STATE / 'settings.json')
    value = json.loads((STATE / 'settings.json').read_text())
    if set(value) != {'enabled', 'endpoint', 'port'} or not isinstance(value['enabled'], bool):
        raise RuntimeError('invalid VPN environment settings')
    if value['endpoint']:
        value['endpoint'] = str(ipaddress.IPv4Address(value['endpoint']))
    if type(value['port']) is not int or not 0 <= value['port'] <= 65535:
        raise RuntimeError('invalid VPN environment port')
    if value['enabled'] and (not value['endpoint'] or not value['port']):
        raise RuntimeError('enabled VPN route has no endpoint')
    return value


def xray_settings():
    """Read XRay ingress state; absent until the first xray up.

    It lives beside settings.json so releases without XRay keep reading theirs.
    """
    path = STATE / 'xray.json'
    if not path.exists() and not path.is_symlink():
        return dict(enabled=False, endpoint='', port=0)
    protected(path)
    value = json.loads(path.read_text())
    if set(value) != {'enabled', 'endpoint', 'port'} or not isinstance(value['enabled'], bool):
        raise RuntimeError('invalid XRay environment settings')
    if value['endpoint']:
        value['endpoint'] = str(ipaddress.IPv4Address(value['endpoint']))
    if type(value['port']) is not int or not 0 <= value['port'] <= 65535 or value['port'] == 22:
        raise RuntimeError('invalid XRay environment port')
    if value['enabled'] and (not value['endpoint'] or not value['port']):
        raise RuntimeError('enabled XRay route has no endpoint')
    return value


def storage_bound(service, name):
    result = run('systemctl', 'show', service, '--property=MainPID', '--value', check=False)
    pid = result.stdout.decode().strip()
    if result.returncode or not pid.isdecimal() or int(pid) == 0:
        return False
    try:
        target = (STATE / name).stat()
        mounted = Path(f'/proc/{pid}/root/var/lib/{name}').stat()
        return (target.st_dev, target.st_ino) == (mounted.st_dev, mounted.st_ino)
    except OSError:
        return False


def storage_views_bound():
    return all(storage_bound(service + '.service', name)
               for service in ('docker', 'containerd') for name in ('docker', 'containerd'))


def storage_policy(name):
    dropin = Path('/etc/systemd/system') / (name + '.service.d') / '90-subyard-amnezia-storage.conf'
    content = ('# Managed by the Subyard Amnezia environment.\n'
               '[Unit]\nRequiresMountsFor=/srv\nAssertPathIsMountPoint=/srv\n'
               'Requires=var-lib-docker.mount var-lib-containerd.mount\n'
               'After=var-lib-docker.mount var-lib-containerd.mount\n'
               '[Service]\n'
               + ('ExecStartPre=/usr/bin/python3 /usr/local/lib/subyard-amnezia/runtime.py start\n'
                  if name == 'docker' else ''))
    return dropin, content


def storage_mount_policy(name):
    unit = Path('/etc/systemd/system') / f'var-lib-{name}.mount'
    content = ('# Managed by the Subyard Amnezia environment.\n'
               '[Unit]\nRequiresMountsFor=/srv\nAssertPathIsMountPoint=/srv\n'
               f'AssertPathIsDirectory={STATE / name}\n'
               f'[Mount]\nWhat={STATE / name}\nWhere=/var/lib/{name}\nType=none\nOptions=bind\n')
    return unit, content


def storage_file_ready(dropin, content):
    try:
        info = dropin.lstat()
        return (not dropin.parent.is_symlink() and stat.S_ISREG(info.st_mode)
                and info.st_uid == 0 and info.st_gid == 0 and stat.S_IMODE(info.st_mode) == 0o644
                and dropin.read_text() == content)
    except OSError:
        return False


def storage_policy_ready(name):
    return storage_file_ready(*storage_policy(name))


def storage_global_bound(name):
    target = Path('/var/lib') / name
    mounted = run('findmnt', '--task', '1', '--mountpoint', str(target), '--noheadings', '--output', 'TARGET', check=False)
    if mounted.returncode or mounted.stdout.decode().strip() != str(target):
        return False
    try:
        source, destination = (STATE / name).stat(), (Path('/proc/1/root/var/lib') / name).stat()
        return (source.st_dev, source.st_ino) == (destination.st_dev, destination.st_ino)
    except OSError:
        return False


def storage_mounts_ready():
    return all(storage_file_ready(*storage_mount_policy(name)) and storage_global_bound(name)
               for name in ('docker', 'containerd'))


def storage_preflight():
    fstab = Path('/etc/fstab')
    if fstab.exists() or fstab.is_symlink():
        protected(fstab, modes=(0o600, 0o644))
        if fstab.lstat().st_gid != 0:
            raise RuntimeError('filesystem definitions have unsafe ownership')
        for line in fstab.read_text().splitlines():
            fields = line.split('#', 1)[0].split()
            if len(fields) >= 2 and re.sub(r'\\([0-7]{3})', lambda value: chr(int(value[1], 8)), fields[1]) in (
                    '/var/lib/docker', '/var/lib/containerd'):
                raise RuntimeError('container storage conflicts with an existing filesystem definition')
    for name in ('docker', 'containerd'):
        target = Path('/var/lib') / name
        for view in (target, Path('/proc/1/root/var/lib') / name):
            if view.exists() or view.is_symlink():
                info = view.lstat()
                if not stat.S_ISDIR(info.st_mode) or info.st_uid != 0 or info.st_gid != 0 or info.st_mode & 0o022:
                    raise RuntimeError('container storage has an unsafe file type or ownership')
        unit, _ = storage_mount_policy(name)
        for directory in ('/usr/lib/systemd/system', '/lib/systemd/system', '/run/systemd/system',
                          '/run/systemd/generator', '/run/systemd/generator.early', '/run/systemd/generator.late'):
            foreign = Path(directory) / unit.name
            if foreign.exists() or foreign.is_symlink():
                raise RuntimeError('container storage conflicts with a foreign mount unit')
        for directory in ('/etc/systemd/system', '/usr/lib/systemd/system', '/lib/systemd/system', '/run/systemd/system',
                          '/run/systemd/generator', '/run/systemd/generator.early', '/run/systemd/generator.late'):
            dropins = Path(directory) / (unit.name + '.d')
            if dropins.exists() or dropins.is_symlink():
                raise RuntimeError('container storage conflicts with foreign mount configuration')
        fragment = run('systemctl', 'show', unit.name, '--property=FragmentPath', '--value', check=False).stdout.decode().strip()
        if fragment and fragment != str(unit):
            raise RuntimeError('container storage conflicts with a foreign mount unit')
        for path, _ in (storage_policy(name), storage_mount_policy(name)):
            if path.parent.is_symlink():
                raise RuntimeError('container service directory must not be a symlink')
            if path.parent.exists():
                info = path.parent.lstat()
                if not stat.S_ISDIR(info.st_mode) or info.st_uid != 0 or info.st_gid != 0 or info.st_mode & 0o022:
                    raise RuntimeError('container service directory has unsafe ownership or permissions')
            if path.exists() or path.is_symlink():
                protected(path, modes=(0o600, 0o644))
                if path.lstat().st_gid != 0 or not path.read_text().startswith('# Managed by the Subyard Amnezia environment.\n'):
                    raise RuntimeError('refusing foreign container service configuration')
        mounted = run('findmnt', '--task', '1', '--mountpoint', str(target), '--noheadings', '--output', 'TARGET', check=False)
        if mounted.returncode == 0 and (not storage_initialized() or not storage_global_bound(name)):
            raise RuntimeError('refusing an unexpected container storage mount')


def docker_settings():
    if DOCKER_CONFIG.parent.is_symlink():
        raise RuntimeError('Docker configuration directory must not be a symlink')
    if not DOCKER_CONFIG.exists() and not DOCKER_CONFIG.is_symlink():
        return {}
    protected(DOCKER_CONFIG, modes=(0o600, 0o644))
    if DOCKER_CONFIG.lstat().st_gid != 0:
        raise RuntimeError('Docker configuration has unsafe ownership')
    value = json.loads(DOCKER_CONFIG.read_text())
    if not isinstance(value, dict):
        raise RuntimeError('Docker configuration must be a JSON object')
    return value


def docker_dns_ready():
    try:
        return docker_settings().get('dns') == PUBLIC_DNS
    except (OSError, ValueError, RuntimeError):
        return False


def prepare_docker_dns():
    value = docker_settings()
    if value.get('dns') == PUBLIC_DNS:
        return False
    if DOCKER_CONFIG.parent.is_symlink():
        raise RuntimeError('Docker configuration directory must not be a symlink')
    DOCKER_CONFIG.parent.mkdir(mode=0o755, exist_ok=True)
    value['dns'] = PUBLIC_DNS
    mode = stat.S_IMODE(DOCKER_CONFIG.lstat().st_mode) if DOCKER_CONFIG.exists() else 0o644
    atomic(DOCKER_CONFIG, json.dumps(value, sort_keys=True) + '\n', mode=mode)
    return True


def storage_initialized():
    seeded = STATE / 'storage-seeded'
    try:
        protected(seeded)
        return seeded.read_text() == MARKER + '\n'
    except (OSError, RuntimeError):
        return False


def prepare_storage(force_restart=False):
    # Global mounts let dockerd and containerd's shims share runtime rootfs mounts.
    # Service-private BindPaths block propagation even when directory inodes match.
    require_state_mount()
    seeded = STATE / 'storage-seeded'
    unseeded = not seeded.exists() and not seeded.is_symlink()
    if unseeded:
        for name in ('docker', 'containerd'):
            destination = STATE / name
            if destination.is_symlink() or (destination.exists() and not destination.is_dir()):
                raise RuntimeError('unseeded persistent container storage has an unsafe file type')
            if destination.exists() and any(destination.iterdir()):
                raise RuntimeError('persistent container storage has data but no ownership marker; preserve it for recovery')
            if destination.exists():
                info = destination.lstat()
                if info.st_uid != 0 or info.st_gid != 0 or info.st_mode & 0o022:
                    raise RuntimeError('unseeded persistent container storage has unsafe ownership or permissions')
    else:
        protected(seeded)
        if seeded.read_text() != MARKER + '\n':
            raise RuntimeError('container storage ownership does not match')
        for name in ('docker', 'containerd'):
            destination = STATE / name
            info = destination.lstat()
            if not stat.S_ISDIR(info.st_mode) or info.st_uid != 0 or info.st_gid != 0 or info.st_mode & 0o022:
                raise RuntimeError('persistent container storage has an unsafe file type or ownership')
    storage_preflight()
    policies = [policy(name) for name in ('docker', 'containerd')
                for policy in (storage_policy, storage_mount_policy)]
    changed = any(not storage_file_ready(path, content) for path, content in policies)
    repair = unseeded or force_restart or changed or not storage_mounts_ready() or not storage_views_bound()
    if repair:
        run('systemctl', 'stop', 'docker.service', 'docker.socket', 'containerd.service')
    if unseeded:
        for name in ('docker', 'containerd'):
            destination = STATE / name
            if destination.is_symlink():
                raise RuntimeError('persistent container storage must not be a symlink')
            destination.mkdir(mode=0o700, exist_ok=True)
            source = Path('/var/lib') / name
            if source.exists():
                if source.is_symlink() or not source.is_dir():
                    raise RuntimeError('container storage has an unsafe file type')
                # Native stores include special files and hardlinks, not just regular files.
                run('cp', '--archive', '--', str(source) + '/.', str(destination))
        atomic(seeded, MARKER + '\n')
    for dropin, content in policies:
        destination = dropin.parent
        destination.mkdir(mode=0o755, exist_ok=True)
        if not storage_file_ready(dropin, content):
            run('install', '-o', '0', '-g', '0', '-m', '0644', '/dev/stdin', str(dropin),
                data=content.encode())
    if changed:
        run('systemctl', 'daemon-reload')
    if repair:
        run('systemctl', 'start', 'var-lib-docker.mount', 'var-lib-containerd.mount')
        run('systemctl', 'start', 'containerd.service', 'docker.service')
    if not all(storage_policy_ready(name) for name in ('docker', 'containerd')) or not storage_mounts_ready() or not storage_views_bound():
        raise RuntimeError('container storage is not bound to the persistent state volume')


def admin_ready():
    key = STATE / 'admin.key'
    if not key.exists():
        return False
    protected(key)
    groups = run('id', '-nG', ADMIN, check=False)
    if groups.returncode or b'sudo' not in groups.stdout.split():
        return False
    public = run('ssh-keygen', '-y', '-f', str(key)).stdout.decode().strip()
    home = Path('/home') / ADMIN
    authorized = home / '.ssh' / 'authorized_keys'
    grant = Path('/etc/sudoers.d/91-subyard-amnezia-admin')
    policy = Path('/etc/ssh/sshd_config.d/01-subyard-amnezia-admin.conf')
    try:
        uid = pwd.getpwnam(ADMIN).pw_uid
        for path, owner, mode, directory in ((home / '.ssh', uid, 0o700, True),
                                              (authorized, uid, 0o600, False),
                                              (grant, 0, 0o440, False), (policy, 0, 0o644, False)):
            info = path.lstat()
            if info.st_uid != owner or stat.S_IMODE(info.st_mode) != mode or not (
                    stat.S_ISDIR(info.st_mode) if directory else stat.S_ISREG(info.st_mode)):
                return False
    except (OSError, KeyError):
        return False
    return (authorized.read_text() == 'restrict ' + public + '\n'
            and grant.read_text() == ADMIN + ' ALL=(ALL) NOPASSWD:ALL\n'
            and policy.read_text() == SSH_POLICY
            and run('sshd', '-t', check=False).returncode == 0
            and run('systemctl', 'is-active', '--quiet', 'ssh', check=False).returncode == 0)


def prepare_admin():
    key = STATE / 'admin.key'
    if not key.exists() and not key.is_symlink():
        run('ssh-keygen', '-q', '-t', 'ed25519', '-N', '', '-f', str(key))
        os.chmod(key, 0o600)
        os.chmod(Path(str(key) + '.pub'), 0o600)
    protected(key)
    public = run('ssh-keygen', '-y', '-f', str(key)).stdout.decode().strip()
    if run('id', '-u', ADMIN, check=False).returncode:
        run('useradd', '--create-home', '--shell', '/bin/bash', ADMIN)
    home = Path('/home') / ADMIN
    if home.is_symlink() or (home / '.ssh').is_symlink():
        raise RuntimeError('administrative home must not be a symlink')
    # Stock Amnezia checks sudo-group membership before evaluating sudoers grants.
    if b'sudo' not in run('id', '-nG', ADMIN).stdout.split():
        run('usermod', '--append', '--groups', 'sudo', ADMIN)
    run('install', '-d', '-o', ADMIN, '-g', ADMIN, '-m', '0700', str(home / '.ssh'))
    authorized = home / '.ssh' / 'authorized_keys'
    if authorized.is_symlink():
        raise RuntimeError('administrative authorization must not be a symlink')
    run('install', '-o', ADMIN, '-g', ADMIN, '-m', '0600', '/dev/stdin', str(authorized),
        data=('restrict ' + public + '\n').encode())
    grant = Path('/etc/sudoers.d/91-subyard-amnezia-admin')
    if grant.is_symlink():
        raise RuntimeError('administrative sudo policy must not be a symlink')
    run('install', '-o', '0', '-g', '0', '-m', '0440', '/dev/stdin', str(grant),
        data=(ADMIN + ' ALL=(ALL) NOPASSWD:ALL\n').encode())
    run('visudo', '-cf', str(grant))
    dropin = Path('/etc/ssh/sshd_config.d/01-subyard-amnezia-admin.conf')
    if dropin.is_symlink():
        raise RuntimeError('administrative SSH policy must not be a symlink')
    run('install', '-o', '0', '-g', '0', '-m', '0644', '/dev/stdin', str(dropin), data=SSH_POLICY.encode())
    run('sshd', '-t')
    run('systemctl', 'reload', 'ssh')
    if not admin_ready():
        raise RuntimeError('administrative SSH preparation did not converge')


def firewall_exists():
    value = json.loads(run('nft', '-j', 'list', 'tables').stdout)
    return any(item.get('table', {}).get('name') == TABLE and
               item.get('table', {}).get('family') == 'inet' for item in value['nftables'])


def firewall_owned():
    if not firewall_exists():
        return False
    value = json.loads(run('nft', '-j', 'list', 'table', 'inet', TABLE).stdout)
    if not any(item.get('table', {}).get('comment') == MARKER for item in value['nftables']):
        raise RuntimeError('refusing a foreign VPN boundary table')
    return True


def uplink():
    routes = json.loads(run('ip', '-4', '-j', 'route', 'get', '1.1.1.1').stdout)
    if not isinstance(routes, list) or len(routes) != 1 or not isinstance(routes[0], dict):
        raise RuntimeError('VPN VM requires one IPv4 uplink route')
    interface = routes[0].get('dev', '')
    if not isinstance(interface, str) or not re.fullmatch(r'[A-Za-z0-9_.-]{1,15}', interface) or interface == 'lo':
        raise RuntimeError('VPN VM uplink interface is invalid')
    links = json.loads(run('ip', '-j', 'link', 'show', 'dev', interface).stdout)
    if not isinstance(links, list) or len(links) != 1 or not isinstance(links[0], dict) or \
            links[0].get('ifname') != interface or not isinstance(links[0].get('flags'), list) or \
            'UP' not in links[0]['flags']:
        raise RuntimeError('VPN VM uplink interface is not active')
    return interface


def firewall_policy():
    value = settings()
    xray = xray_settings()
    interface = uplink()
    outbound = f'iifname != "{interface}" oifname "{interface}"'
    endpoints = sorted({item['endpoint'] + '/32' for item in (value, xray) if item['endpoint']})
    blocked = ', '.join((*DENIED, *endpoints))
    closed, replies = '', ''
    for protocol, item in (('udp', value), ('tcp', xray)):
        port = item['port']
        if port and not item['enabled']:
            closed += f'iifname "{interface}" {protocol} dport {port} drop\n'
        # Encrypted replies may reach a private test peer; decrypted new flows may not.
        if port and item['enabled']:
            replies += (f'{outbound} {protocol} sport {port} ct direction reply '
                        f'ct original proto-dst {port} accept\n')
    return f'''table inet {TABLE} {{
 comment "{MARKER}"
 chain input {{
  type filter hook input priority -200; policy accept;
  {closed}
  iifname "lo" accept
  iifname "{interface}" accept
  drop
 }}
 chain forward {{
  type filter hook forward priority -200; policy accept;
  {closed}
  {outbound} meta nfproto ipv6 drop
  {replies}
  {outbound} ip daddr {{ {blocked} }} drop
 }}
}}
'''


def firewall_digest():
    value = json.loads(run('nft', '-j', 'list', 'table', 'inet', TABLE).stdout)
    records = [{kind: {key: value for key, value in record.items() if key != 'handle'}}
               for item in value['nftables'] for kind, record in item.items() if kind != 'metainfo']
    return hashlib.sha256(json.dumps(records, sort_keys=True).encode()).hexdigest()


def firewall_ready():
    if not firewall_owned() or not FIREWALL_STATE.exists():
        return False
    protected(FIREWALL_STATE)
    signature = json.loads(FIREWALL_STATE.read_text())
    return (signature.get('policy') == hashlib.sha256(firewall_policy().encode()).hexdigest()
            and signature.get('effective') == firewall_digest())


def firewall():
    present = firewall_owned()
    policy = firewall_policy()
    batch = (f'delete table inet {TABLE}\n' if present else '') + policy
    run('nft', '-f', '-', data=batch.encode())
    atomic(FIREWALL_STATE, json.dumps(dict(
        policy=hashlib.sha256(policy.encode()).hexdigest(), effective=firewall_digest())) + '\n')
    if not firewall_ready():
        raise RuntimeError('VPN environment boundary did not converge')


def native_status(port):
    installed, running = False, False
    for name in ('amnezia-awg2', 'amnezia-awg'):
        result = run('docker', 'container', 'inspect', name, check=False)
        if result.returncode:
            continue
        container = json.loads(result.stdout)[0]
        installed = True
        if container['State']['Running']:
            probe = run('docker', 'exec', name, 'awg', 'show', 'awg0', 'listen-port', check=False)
            running = running or (bool(port) and probe.returncode == 0 and probe.stdout.strip() == str(port).encode())
    return dict(vpn_installed=installed, vpn_running=running)


def xray_native_status(port):
    result = run('docker', 'container', 'inspect', 'amnezia-xray', check=False)
    if result.returncode:
        return dict(xray_installed=False, xray_running=False)
    container = json.loads(result.stdout)[0]
    # The stock app publishes the same host and container port.
    bindings = (container.get('NetworkSettings') or {}).get('Ports') or {}
    published = any(isinstance(item, dict) and item.get('HostPort') == str(port)
                    for item in bindings.get(f'{port}/tcp') or [])
    return dict(xray_installed=True, xray_running=bool(port) and container['State']['Running'] and published)


def management_ready():
    return storage_initialized() and admin_ready() and docker_dns_ready() and all(
        storage_policy_ready(name) for name in ('docker', 'containerd')) and storage_mounts_ready() and storage_views_bound()


def observe_management():
    settings()
    return dict(management_ready=management_ready())


def observe():
    value = settings()
    xray = xray_settings()
    managed = management_ready()
    boundary_ready = firewall_ready()
    enabled = value['enabled']
    return dict(ready=managed and boundary_ready, running=enabled and boundary_ready,
                enabled=enabled, management_ready=managed, **native_status(value['port']),
                xray_enabled=xray['enabled'], xray_active=xray['enabled'] and boundary_ready,
                **xray_native_status(xray['port']))


def up(endpoint, port, xray=False):
    settings()
    xray_settings()
    address = str(ipaddress.IPv4Address(endpoint))
    if xray and (not 1 <= port <= 65535 or port == 22):
        raise RuntimeError('XRay port must be in 1..65535 and not 22')
    if not xray and not 1024 <= port <= 65535:
        raise RuntimeError('VPN port must be in 1024..65535')
    path = STATE / ('xray.json' if xray else 'settings.json')
    atomic(path, json.dumps(dict(enabled=True, endpoint=address, port=port)) + '\n')
    run('systemctl', 'restart', UNIT)
    # The boundary unit finishes before Docker during guest boot.
    deadline = time.monotonic() + 60
    while not observe()['ready']:
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise RuntimeError('VPN environment readiness timed out')
        time.sleep(min(1, remaining))


def down(xray=False):
    value = xray_settings() if xray else settings()
    value['enabled'] = False
    atomic(STATE / ('xray.json' if xray else 'settings.json'), json.dumps(value) + '\n')
    run('systemctl', 'restart', UNIT)
    keys = ('xray_active', 'xray_enabled') if xray else ('running', 'enabled')
    if any(observe()[key] for key in keys):
        raise RuntimeError('VPN network shutdown did not converge')


def provision():
    phase = 'state'
    try:
        initialize()
        phase = 'docker-dns'
        restart = prepare_docker_dns()
        phase = 'storage'
        prepare_storage(force_restart=restart)
        phase = 'admin'
        prepare_admin()
        phase = 'service'
        run('systemctl', 'enable', UNIT)
        run('systemctl', 'restart', UNIT)
        phase = 'readiness'
        if not observe()['ready']:
            raise RuntimeError('VPN environment preparation did not converge')
    except (OSError, ValueError, KeyError) as error:
        kind = 'OSError' if isinstance(error, OSError) else 'ValueError' if isinstance(error, ValueError) else 'KeyError'
        number = getattr(error, 'errno', None)
        code = str(number) if type(number) is int and 0 <= number <= 4095 else 'unknown'
        raise RuntimeError(f'environment preparation failed: phase={phase} exception={kind} errno={code}') from None


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('command', choices=['observe', 'observe-management', 'provision', 'up', 'down', 'xray-up', 'xray-down', 'start', 'check-state'])
    parser.add_argument('--endpoint')
    parser.add_argument('--port', type=int, default=51820)
    args = parser.parse_args()
    if os.geteuid() != 0:
        raise RuntimeError('run inside the dedicated VM as root')
    if args.command == 'check-state':
        check_state()
        return
    if args.command == 'start':
        # systemd serializes starts. Lifecycle callers already hold this lock
        # while waiting for their child unit; taking it here would deadlock.
        firewall()
        return
    with open('/run/subyard-amnezia.lock', 'a', opener=lambda path, flags: os.open(
            path, flags | os.O_NOFOLLOW, 0o600)) as lock:
        info = os.fstat(lock.fileno())
        if info.st_uid == 0 and stat.S_ISREG(info.st_mode) and stat.S_IMODE(info.st_mode) != 0o600:
            os.fchmod(lock.fileno(), 0o600)
            info = os.fstat(lock.fileno())
        if info.st_uid != 0 or stat.S_IMODE(info.st_mode) != 0o600 or not stat.S_ISREG(info.st_mode):
            raise RuntimeError('VPN environment lock has unsafe ownership or permissions')
        fcntl.flock(lock, fcntl.LOCK_EX)
        if args.command == 'observe':
            print(json.dumps(observe()))
        elif args.command == 'observe-management':
            print(json.dumps(observe_management()))
        elif args.command == 'provision':
            provision()
        elif args.command in ('up', 'xray-up'):
            up(args.endpoint, args.port, xray=args.command == 'xray-up')
        elif args.command in ('down', 'xray-down'):
            down(xray=args.command == 'xray-down')


if __name__ == '__main__':
    try:
        main()
    except RuntimeError as error:
        # Runtime errors contain bounded diagnostics, never configuration contents.
        print('amnezia: ' + str(error), file=sys.stderr)
        sys.exit(1)
    except (OSError, ValueError, KeyError):
        print('amnezia: environment operation failed', file=sys.stderr)
        sys.exit(1)
