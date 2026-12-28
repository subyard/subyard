#!/usr/bin/env python3
"""Android profile's private pool owner. No consumer can select paths or commands."""
import contextlib
import ctypes
import datetime
import fcntl
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import platform
import pwd
import re
import secrets
import select
import shutil
import signal
import socket
import socketserver
import stat
import struct
import subprocess
import sys
import tempfile
import threading
import time
import traceback
import urllib.request
import xml.etree.ElementTree as ET

TTL = 1200
HEARTBEAT = 300
BOOT_TIMEOUT = 1200
BOOT_SAMPLE_INTERVAL = 2
BOOT_SAMPLE_GAP_MARGIN = 2  # Consecutive probes can take different amounts of time.
BOOT_SETTLE_SECONDS = 20
BOOT_CPU_PRESSURE_LIMIT = 20.0
BOOT_MEMORY_PRESSURE_LIMIT = 5.0
SCHEMA = 'subyard.android-pool.v1'
VERSIONS = {34: '14', 35: '15', 36: '16'}
# Emulator 37.1.11 raised the tested phone to 2.5GiB. The current upstream
# large-screen API 33+ floor is 4GiB, so keep tablet below three megapixels.
# Reserve effective guest RAM, not lower requested values. See
# https://android.googlesource.com/platform/external/qemu/+/refs/heads/emu-main-dev/android/android-emu/android/main-common.c
PRESETS = {'phone': (1080, 1920, 420, 2560), 'tablet': (800, 1280, 160, 2560)}
RUNTIME_OVERHEAD_MIB = 1024
# SwiftShader rendering plus a screen encoder exhausts the base overhead; viewers then trigger the OOM killer.
SOFTWARE_GRAPHICS_OVERHEAD_MIB = 1024
MEMORY_RESERVE = 512 * 1024**2
VARIANTS = {'google_apis', 'google_apis_playstore'}


class PoolError(Exception):
    def __init__(self, code, message):
        self.code = code
        super().__init__(message)


def require(ok, code, message):
    if not ok:
        raise PoolError(code, message)


def sdk_properties(directory):
    properties = {}
    for line in (directory / 'source.properties').read_text().splitlines():
        if '=' in line and not line.startswith('#'):
            key, value = line.split('=', 1)
            properties[key.strip()] = value.strip()
    return properties


def atomic(path, value):
    path = Path(path)
    temporary = path.with_name(path.name + '.new')
    with open(temporary, 'w', encoding='utf-8') as stream:
        os.chmod(temporary, 0o600)
        json.dump(value, stream, separators=(',', ':'))
        stream.flush()
        os.fsync(stream.fileno())
    os.replace(temporary, path)
    fd = os.open(path.parent, os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def in_maintenance(sdk_lock):
    """Provisioning holds maintenance.lock from before it waits for the SDK lock until it ends, however it ends."""
    with open(Path(sdk_lock).with_name('maintenance.lock'), 'a') as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_SH | fcntl.LOCK_NB)
        except BlockingIOError:
            return True
    return False


def require_no_maintenance(sdk_lock, alternative=''):
    require(not in_maintenance(sdk_lock), 'busy',
            'Android pool maintenance is in progress; retry after yard provision ends' + alternative)


def lock_sdk(path, operation, busy):
    """Take the SDK lock without waiting; the caller closes the returned file.

    Current holders finish during maintenance, but nothing new may start and prolong its wait."""
    require_no_maintenance(path)
    lock = open(path, 'a')
    try:
        fcntl.flock(lock, operation | fcntl.LOCK_NB)
    except BlockingIOError:
        lock.close()
        raise PoolError('busy', busy) from None
    return lock


def run(args, **kwargs):
    return subprocess.run(args, check=kwargs.pop('check', True), timeout=kwargs.pop('timeout', 60),
                          stdout=subprocess.PIPE, stderr=subprocess.PIPE, **kwargs)


def utc(timestamp):
    return time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime(timestamp)) if timestamp else None


def report_failure(exc):
    # Log code locations, never exception values, requests or lease credentials.
    frames = traceback.extract_tb(exc.__traceback__)
    locations = ' -> '.join(f'{Path(f.filename).name}:{f.lineno}:{f.name}' for f in frames)
    print(f'Android pool: {type(exc).__name__} at {locations}', file=sys.stderr, flush=True)


def sdk_output_labels(output):
    # Only recognized failure labels cross the public boundary, never native text.
    return ','.join(name for name, pattern in (
        ('dns', rb'\bUnknownHostException\b'),
        ('tls', rb'\bSSLHandshakeException\b'),
        ('connect', rb'\bConnectException\b'),
        ('network_timeout', rb'\bSocketTimeoutException\b'),
        ('no_space', rb'No space left on device'),
        ('license_rejected', rb'license[^\n]{0,256}(?:not accepted|not been accepted)'),
        ('checksum', rb'checksum (?:mismatch|verification failed)'),
        ('package_missing', rb'Failed to find package'),
    ) if re.search(pattern, output, re.IGNORECASE)) or 'unknown'


def log_sdk_output(subject, output):
    """Log the installer's last lines to the service journal, without credentials or progress bars."""
    text = re.sub(r'(?i)([a-z][a-z0-9+.-]*://)[^\s/@]*@', r'\1', output.decode('utf-8', 'replace'))
    text = re.sub(r'(?i)([a-z][a-z0-9+.-]*://[^\s?#]+)[?#]\S*', r'\1', text)
    text = re.sub(r'(?im)^.*(?:authorization|bearer|token|secret|password|cookie|credential|api[_-]?key).*$', '<redacted>', text)
    lines = [''.join(c for c in line if c.isprintable()).strip()[:300] for line in re.split(r'[\r\n]+', text)]
    lines = [line for line in lines if line and not re.match(r'\[[= ]*\] \d+%', line)]
    for line in lines[-20:] or ['no output']:
        print(f'Android SDK {subject}: {line}', file=sys.stderr)
    sys.stderr.flush()


class SdkManagerRun:
    """One bounded installed-SDK-manager run into a private staging root.

    Output is drained without blocking guards. Clients see only bounded labels of it; the
    service journal keeps the last lines of a failed run."""
    def __init__(self):
        self.process = None
        self.prefix, self.tail, self.seen = b'', b'', 0

    def run(self, sdk, root, packages, java_home, home, temporary, cancel, timeout, disk_root, headroom,
            subject, cancel_message):
        self.process = process = subprocess.Popen([
            str(Path(sdk) / 'cmdline-tools/latest/bin/sdkmanager'), '--sdk_root=' + str(root), *packages],
            env=dict(os.environ, JAVA_HOME=java_home, HOME=str(home), TMPDIR=str(temporary),
                     ANDROID_USER_HOME=str(Path(home) / '.android'), XDG_CACHE_HOME=str(Path(home) / '.cache')),
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE, stderr=subprocess.STDOUT, start_new_session=True)
        deadline = time.monotonic() + timeout
        nonblocking = False

        def drain():
            drained = 0
            # At most 64 KiB per turn; noisy output cannot starve guards.
            for _ in range(4):
                try:
                    chunk = os.read(process.stdout.fileno(), 16384)
                except BlockingIOError:
                    break
                if not chunk:
                    break
                drained += len(chunk)
                self.seen += len(chunk)
                take = min(len(chunk), 8192 - len(self.prefix))
                self.prefix += chunk[:take]
                self.tail = (self.tail + chunk[take:])[-8192:]
            return drained

        def exited():
            # Observe exit without reaping: the zombie leader keeps its process group id reserved.
            try:
                return os.waitid(os.P_PID, process.pid, os.WEXITED | os.WNOHANG | os.WNOWAIT) is not None
            except ChildProcessError:
                return True

        try:
            os.set_blocking(process.stdout.fileno(), False)
            nonblocking = True
            while not exited():
                drained = drain()
                require(not cancel.wait(0 if drained else 0.2), 'cancelled', cancel_message)
                require(time.monotonic() < deadline, 'download', f'{subject} exceeded {timeout} seconds')
                require(shutil.disk_usage(disk_root).free > headroom, 'capacity',
                        f'{subject} stopped to preserve yard disk headroom')
        finally:
            # Also stop helpers left in the installer's session, such as the Android CLI's
            # background metrics upload, before staging is removed.
            with contextlib.suppress(ProcessLookupError, PermissionError):
                os.killpg(process.pid, signal.SIGKILL)
            process.wait()
            try:
                if nonblocking:
                    drain()
            finally:
                process.stdout.close()
        if process.returncode != 0:
            truncated = self.seen > len(self.prefix) + len(self.tail)
            output = self.prefix + (b'\n' if truncated else b'') + self.tail
            observed = sdk_output_labels(output)
            log_sdk_output(subject, output)
            try:
                free_bytes = shutil.disk_usage(disk_root).free
            except OSError:
                free_bytes = -1
            raise PoolError('download',
                f'SDK {subject} failed (exit {process.returncode}); '
                'check licensing, disk space and download access; '
                f'observed={observed} free_bytes={free_bytes} '
                f'truncated={int(truncated)}')

    def facts(self, phase, exc):
        facts = f'phase={phase} exception={type(exc).__name__[:64]}'
        if isinstance(getattr(exc, 'errno', None), int):
            facts += f' errno={exc.errno}'
        if self.process is not None:
            facts += f' sdk_exit={self.process.returncode} sdk_tail={sdk_output_labels((self.prefix + self.tail)[-8192:])}'
        return facts


class Images:
    """Only this private directory is pruneable; build SDK and user AVDs are external."""
    def __init__(self, root, sdk, java_home='/opt/jdk-17', disk_headroom=1024**3, image_policy='latest-stable'):
        self.root, self.sdk = Path(root), Path(sdk)
        require(image_policy == 'latest-stable', 'config', 'unsupported Android image policy')
        self.java_home = java_home
        self.disk_headroom = disk_headroom
        self.root.mkdir(parents=True, exist_ok=True)
        os.chmod(self.root, 0o700)
        self.lock = threading.RLock()
        self.metadata_lock = threading.Lock()
        # Called only by the singleton owner, before any downloads start.
        for stage in self.root.glob('download-*'):
            if stage.is_symlink() or not re.fullmatch('download-[a-f0-9]{24}', stage.name):
                continue
            try:
                marker = json.loads((stage / '.download-owner.json').read_text())
            except (OSError, ValueError):
                # A crash can occur between mkdir and the atomic ownership marker.
                if stage.is_dir() and stage.stat().st_uid == os.geteuid() and not any(stage.iterdir()):
                    stage.rmdir()
                continue
            if marker == {'schema': SCHEMA, 'kind': 'image-download'}:
                shutil.rmtree(stage)

    def packages(self, variant):
        with self.metadata_lock:
            return self._packages(variant)

    def _packages(self, variant):
        manifest = self.root / (variant + '.xml')
        if not manifest.exists() or time.time() - manifest.stat().st_mtime > 86400:
            try:
                url = f'https://dl.google.com/android/repository/sys-img/{variant}/sys-img2-3.xml'
                with urllib.request.urlopen(url, timeout=30) as response:
                    data = response.read(8 * 1024 * 1024 + 1)
                require(len(data) <= 8 * 1024 * 1024, 'download', 'repository metadata too large')
                ET.fromstring(data)
                temporary = manifest.with_suffix('.new')
                temporary.write_bytes(data)
                temporary.replace(manifest)
            except (OSError, ET.ParseError) as exc:
                raise PoolError('download', 'Android image catalog download failed') from exc
        try:
            tree = ET.fromstring(manifest.read_bytes())
        except (OSError, ET.ParseError) as exc:
            raise PoolError('download', 'Android image catalog is invalid') from exc
        result = {}
        for node in tree.iter():
            if node.tag.rsplit('}', 1)[-1] != 'remotePackage':
                continue
            # Child elements are unqualified in Google's repository schema.
            channel = node.find('channelRef')
            if (channel is not None and channel.get('ref') != 'channel-0') or node.find('revision/preview') is not None:
                continue
            revision = node.find('revision')
            if revision is None:
                continue
            revision = '.'.join(revision.findtext(part, '0') for part in ('major', 'minor', 'micro'))
            for archive in node.findall('./archives/archive'):
                if archive.findtext('host-os', 'linux') != 'linux':
                    continue
                complete = archive.find('complete')
                if complete is None:
                    continue
                filename = complete.findtext('url', '')
                if not re.fullmatch(r'[A-Za-z0-9_.-]+\.zip', filename):
                    continue
                package = node.attrib['path']
                digest = complete.findtext('checksum', '')
                if not re.fullmatch('[a-fA-F0-9]{40}', digest):
                    continue
                if package in result and tuple(map(int, result[package]['revision'].split('.'))) >= tuple(map(int, revision.split('.'))):
                    continue
                result[package] = dict(package=package, revision=revision,
                    url=f'https://dl.google.com/android/repository/sys-img/{variant}/{filename}',
                    sha1=digest.lower(), size=int(complete.findtext('size', '0')))
        return result

    def resolve(self, request):
        package = f"system-images;android-{request['api']};{request['variant']};{request['abi']}"
        entry = self.packages(request['variant']).get(package)
        require(entry is not None, 'unsupported', 'requested Android image is unavailable')
        key = hashlib.sha256((package + '@' + entry['revision']).encode()).hexdigest()
        return dict(entry, key=key)

    def cached(self, image):
        directory = self.root / image['key']
        if directory.is_symlink() or not (directory / 'owned.json').is_file():
            return False
        try:
            receipt = json.loads((directory / 'owned.json').read_text())
            return all(receipt.get(k) == image.get(k) for k in ('key', 'package', 'revision', 'sha1')) \
                and (directory / 'image/system.img').is_file()
        except (OSError, ValueError):
            return False

    @contextlib.contextmanager
    def download_lock(self, cancel):
        while not self.lock.acquire(timeout=0.2):
            require(not cancel.is_set(), 'cancelled', 'allocation cancelled while waiting for image cache')
        try:
            require(not cancel.is_set(), 'cancelled', 'allocation cancelled')
            yield
        finally:
            self.lock.release()

    def ensure(self, image, cancel):
        with self.download_lock(cancel):
            if self.cached(image):
                return self.root / image['key'] / 'image'
            require(shutil.disk_usage(self.root).free > max(image['size'] * 6, 8 * 1024**3) + self.disk_headroom,
                    'capacity', 'insufficient space for image download and extraction')
            stage = self.root / ('download-' + secrets.token_hex(12))
            stage.mkdir(mode=0o700)
            phase, installer = 'stage', SdkManagerRun()
            try:
                atomic(stage / '.download-owner.json', dict(schema=SCHEMA, kind='image-download'))
                sdk = stage / 'sdk'
                sdk.mkdir()
                home, temporary = stage / 'home', stage / 'tmp'
                home.mkdir()
                temporary.mkdir()
                if (self.sdk / 'licenses').is_dir():
                    shutil.copytree(self.sdk / 'licenses', sdk / 'licenses')
                # Use the installed SDK tool's licensing, integrity and extraction semantics.
                # Command-line Tools 23 replaced --licenses with Android CLI installation policy.
                phase = 'sdk-start'
                installer.run(self.sdk, sdk, [image['package']], self.java_home, home, temporary, cancel,
                              900, self.root, self.disk_headroom, 'image installation',
                              'allocation cancelled')
                phase = 'metadata'
                installed = sdk.joinpath(*image['package'].split(';'))
                properties = sdk_properties(installed)
                package = image['package'].split(';')
                require(properties.get('AndroidVersion.ApiLevel') == package[1][8:]
                        and properties.get('SystemImage.Abi') == package[3]
                        and properties.get('SystemImage.TagId') == package[2],
                        'download', 'installed image does not match requested API, variant and ABI')
                revision = properties.get('Pkg.Revision', '').split('.')
                revision = '.'.join((revision + ['0', '0'])[:3])
                if revision != image['revision']:
                    with self.metadata_lock:
                        (self.root / (package[2] + '.xml')).unlink(missing_ok=True)
                    raise PoolError('revision', 'repository revision changed; retry with refreshed catalog')
                require((installed / 'system.img').is_file(), 'download', 'installed image has no system image')
                phase = 'staging'
                installed.rename(stage / 'image')
                shutil.rmtree(sdk)
                shutil.rmtree(home)
                shutil.rmtree(temporary)
                atomic(stage / 'owned.json', image)
                # Immutable image data is readable by the runtime account, never writable by dev.
                for directory, _, files in os.walk(stage):
                    os.chmod(directory, 0o755)
                    for name in files:
                        os.chmod(Path(directory) / name, 0o644)
                require(not cancel.is_set(), 'cancelled', 'allocation cancelled')
                destination = self.root / image['key']
                require(not destination.exists(), 'cache', 'unrecognized image cache entry; refusing replacement')
                phase = 'publish'
                stage.rename(destination)
                fd = os.open(self.root, os.O_DIRECTORY)
                try:
                    os.fsync(fd)
                finally:
                    os.close(fd)
                return destination / 'image'
            except PoolError:
                raise
            except (OSError, ValueError) as exc:
                if phase == 'sdk-start' and installer.process is not None:
                    phase = 'sdk-install'
                raise PoolError('download', f'Android image download/extraction failed ({installer.facts(phase, exc)})') from exc
            finally:
                if stage.exists():
                    shutil.rmtree(stage)

    def prune(self, pinned, dry_run):
        removed, skipped, freed = [], [], 0
        with self.lock:
            for directory in sorted(self.root.iterdir()):
                if directory.is_symlink() or not re.fullmatch('[a-f0-9]{64}', directory.name):
                    continue
                try:
                    receipt = json.loads((directory / 'owned.json').read_text())
                except (OSError, ValueError):
                    continue
                if receipt.get('key') != directory.name or not self.cached(receipt):
                    continue
                if directory.name in pinned:
                    skipped.append(receipt['package'] + '@' + receipt['revision'])
                    continue
                size = sum(p.stat().st_size for p in directory.rglob('*') if p.is_file())
                if not dry_run:
                    shutil.rmtree(directory)
                removed.append(dict(package=receipt['package'], revision=receipt['revision'], bytes=size))
                freed += size
        return dict(dry_run=dry_run, candidates=removed if dry_run else [],
                    removed=[] if dry_run else removed, skipped=skipped, bytes=freed)


# Agent-installable SDK packages beside the provisioned defaults: stable platforms (including
# minor API levels and SDK extensions), build tools, NDK and CMake. Platform previews and betas,
# system images (pool-owned), add-ons, sources, extras and the tools the pool runs are refused.
SDK_PACKAGE = re.compile(r'platforms;android-[1-9][0-9]{0,2}(?:\.[0-9]{1,2}|-ext[1-9][0-9]{0,2})?'
                         r'|build-tools;[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}(?:-rc[0-9]{1,2})?'
                         r'|ndk;[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,10}'
                         r'|cmake;[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,10}(?:\.[0-9]{1,10})?')
# Provisioned default identifiers and vendored repository entries, installed beside the pool.
TOOLCHAIN_MANIFEST = Path(__file__).with_name('toolchain.json')
TOOLCHAIN_METADATA = Path(__file__).with_name('toolchain-metadata.xml')
SDK_INSTALL_TIMEOUT = 1800
SDK_BASE = {'cmdline-tools;latest': 'cmdline-tools/latest', 'platform-tools': 'platform-tools', 'emulator': 'emulator'}


class SdkPackages:
    """Add-only installation into the shared, read-only build SDK.

    A package is installed by the installed SDK manager into private staging, verified, and
    published by one rename of a directory that did not exist. Existing component directories,
    including binaries a running emulator uses, are never replaced. Installation holds the SDK
    maintenance lock shared: emulator leases continue, while provisioning and image preparation
    (exclusive holders) are serialized against it; one install runs at a time."""
    STAGING = '.subyard-staging'

    def __init__(self, sdk, java_home='/opt/jdk-17', disk_headroom=1024**3,
                 sdk_lock='/run/lock/subyard-android/sdk.lock', manifest=TOOLCHAIN_MANIFEST,
                 metadata=TOOLCHAIN_METADATA):
        self.metadata = Path(metadata)
        self.sdk, self.java_home, self.disk_headroom, self.sdk_lock = Path(sdk), java_home, disk_headroom, sdk_lock
        try:
            self.defaults = set(json.loads(Path(manifest).read_text())['sdk'])
        except (OSError, ValueError, KeyError, TypeError):
            self.defaults = set()
        self.lock = threading.Lock()
        # Called only by the singleton owner: remove interrupted, marker-owned installs.
        staging = self.sdk / self.STAGING
        if staging.is_dir() and not staging.is_symlink():
            for stage in staging.glob('install-*'):
                if stage.is_symlink() or not re.fullmatch('install-[a-f0-9]{24}', stage.name):
                    continue
                try:
                    marker = json.loads((stage / '.install-owner.json').read_text())
                except (OSError, ValueError):
                    if stage.is_dir() and stage.stat().st_uid == os.geteuid() and not any(stage.iterdir()):
                        stage.rmdir()
                    continue
                if marker == {'schema': SCHEMA, 'kind': 'sdk-install'}:
                    shutil.rmtree(stage)

    @staticmethod
    def validate(packages):
        require(isinstance(packages, list) and packages and len(packages) <= 16
                and all(isinstance(package, str) for package in packages),
                'request', 'sdk install accepts 1 to 16 package identifiers')
        # Report every invalid identifier at once, in request order.
        invalid = [package for package in packages if not SDK_PACKAGE.fullmatch(package)]
        require(not invalid, 'request', 'unsupported SDK package identifiers: ' + ', '.join(
            repr(package[:80]) for package in invalid) + '; allowed: platforms;android-N[.M], '
            'platforms;android-N-extM, build-tools;X.Y.Z[-rcN], ndk;X.Y.Z, cmake;X.Y.Z[.W]')
        return list(dict.fromkeys(packages))

    def path(self, package):
        return self.sdk.joinpath(*package.split(';'))

    @staticmethod
    def revision(directory):
        try:
            values = sdk_properties(directory)
        except (OSError, ValueError):
            return None
        return values.get('Pkg.Revision') or None

    @staticmethod
    def declared(directory):
        """The package path recorded by the SDK manager in package.xml."""
        try:
            tree = ET.fromstring((directory / 'package.xml').read_bytes())
        except (OSError, ET.ParseError):
            return None
        paths = [node.get('path') for node in tree.iter() if node.tag.rsplit('}', 1)[-1] == 'localPackage']
        return paths[0] if len(paths) == 1 else None

    def installed(self, package):
        # Only package.xml makes a component visible to AGP on the read-only SDK.
        directory = self.path(package)
        return (not directory.is_symlink() and directory.is_dir()
                and (directory / 'source.properties').is_file() and self.declared(directory) == package)

    def vendored(self, package):
        """Whether provisioning can write package.xml for this receipted component: the profile
        vendors the repository entry for its recorded archive."""
        try:
            digest = json.loads((self.path(package) / '.subyard-toolchain.json').read_text())['archive']
            text = self.metadata.read_text()
        except (OSError, ValueError, KeyError, TypeError):
            return False
        if not isinstance(digest, str) or not re.fullmatch('[a-f0-9]{40}', digest):
            return False
        return any(digest in block for block in re.findall(
            r'<remotePackage\b[^>]*\bpath="' + re.escape(package) + r'"[^>]*>.*?</remotePackage>', text, re.S))

    def source(self, package, directory):
        # Provisioning records a receipt for every component it installs. A receipted component
        # that is no longer a default stays on disk and is never replaced.
        if (directory / '.subyard-toolchain.json').is_file():
            return 'default' if package in self.defaults else 'previous-default'
        return 'added'

    def list(self):
        packages = []
        candidates = [(package, self.sdk / relative) for package, relative in SDK_BASE.items()]
        for category in ('platforms', 'build-tools', 'ndk', 'cmake'):
            root = self.sdk / category
            if root.is_dir() and not root.is_symlink():
                candidates += [(category + ';' + child.name, child) for child in sorted(root.iterdir())
                               if not child.name.startswith('.')]
        for package, directory in candidates:
            if directory.is_symlink() or not directory.is_dir() or not (directory / 'source.properties').is_file():
                continue
            packages.append(dict(package=package, revision=self.revision(directory),
                                 source=self.source(package, directory), metadata=self.declared(directory) == package))
        return dict(sdk_root=str(self.sdk), packages=packages)

    def verify(self, directory, package):
        require(not directory.is_symlink() and directory.is_dir(), 'download',
                f'SDK manager did not install {package}')
        require(self.declared(directory) == package and self.revision(directory), 'download',
                f'installed {package} does not match its requested identifier')
        if package.startswith('platforms;'):
            values = sdk_properties(directory)
            level, _, extension = package.removeprefix('platforms;android-').partition('-ext')
            require(values.get('AndroidVersion.ApiLevel') == level
                    and (not extension or values.get('AndroidVersion.ExtensionLevel') == extension),
                    'download', f'installed {package} has a different API or extension level')

    def merge_licenses(self, staged):
        accepted = []
        target = self.sdk / 'licenses'
        if not staged.is_dir():
            return accepted
        require(not target.is_symlink() and (target.is_dir() or not target.exists()),
                'ownership', 'SDK license directory is not a managed directory')
        target.mkdir(mode=0o755, exist_ok=True)
        for source in sorted(staged.iterdir()):
            if not re.fullmatch(r'[a-z0-9-]{1,64}', source.name) or source.is_symlink() or not source.is_file():
                continue
            hashes = [line.strip() for line in source.read_text().splitlines() if re.fullmatch('[a-f0-9]{40}', line.strip())]
            if not hashes:
                continue
            existing = target / source.name
            current = []
            if existing.is_file() and not existing.is_symlink():
                current = [line.strip() for line in existing.read_text().splitlines()
                           if re.fullmatch('[a-f0-9]{40}', line.strip())]
            merged = current + [value for value in hashes if value not in current]
            if merged != current:
                temporary = target / ('.' + source.name + '.new')
                temporary.write_text(''.join('\n' + value for value in merged))
                os.chmod(temporary, 0o644)
                os.replace(temporary, existing)
            accepted.append(source.name)
        return accepted

    def install(self, packages, cancel):
        packages = self.validate(packages)
        require(self.lock.acquire(blocking=False), 'busy', 'another Android SDK package installation is in progress')
        try:
            sdk_lock = lock_sdk(self.sdk_lock, fcntl.LOCK_SH,
                                'Android SDK maintenance is in progress; retry after provisioning or image preparation')
            try:
                return self._install(packages, cancel)
            finally:
                sdk_lock.close()
        finally:
            self.lock.release()

    @staticmethod
    def announce(packages):
        if packages:
            print('Android: accepted Google Android SDK licenses for ' + ', '.join(packages), file=sys.stderr, flush=True)

    def _install(self, packages, cancel):
        present = [package for package in packages if self.installed(package)]
        missing = [package for package in packages if package not in present]
        staging = self.sdk / self.STAGING
        # Every independent refusal, in stable order.
        refusals = []
        sdk_ready = not self.sdk.is_symlink() and self.sdk.is_dir()
        if not sdk_ready:
            refusals.append(PoolError('preflight', 'Android SDK is not installed'))
        unrepaired = [package for package in missing
                      if (self.path(package) / '.subyard-toolchain.json').is_file() and not self.path(package).is_symlink()]
        blocked = [package for package in missing if os.path.lexists(self.path(package)) and package not in unrepaired]
        repairable = [package for package in unrepaired if self.vendored(package)]
        kept = [package for package in unrepaired if package not in repairable]
        if repairable:
            refusals.append(PoolError('ownership', 'profile-installed SDK packages lack package metadata and are never '
                                      'replaced here, repair them with yard provision android: ' + ', '.join(repairable)))
        if kept:
            refusals.append(PoolError('ownership', 'profile-installed SDK packages are kept without package metadata '
                                      'and are not replaced: ' + ', '.join(kept)))
        if blocked:
            refusals.append(PoolError('ownership', 'existing SDK paths are not installed packages, refusing replacement: '
                                      + ', '.join(blocked)))
        if missing and (staging.is_symlink() or (os.path.lexists(staging) and not staging.is_dir())):
            refusals.append(PoolError('ownership', 'SDK staging path is not a pool-owned directory'))
        if missing and sdk_ready:
            try:
                free = shutil.disk_usage(self.sdk).free
            except OSError:
                free = -1
            if free <= 8 * 1024**3 + self.disk_headroom:
                refusals.append(PoolError('capacity', 'insufficient space for SDK package download and extraction'))
        if refusals:
            raise PoolError(refusals[0].code, '; '.join(str(refusal) for refusal in refusals))
        result = dict(installed=[], already_installed=present, licenses=[], accepted_for=[])
        if not missing:
            return result
        staging.mkdir(mode=0o700, exist_ok=True)
        os.chmod(staging, 0o700)
        stage = staging / ('install-' + secrets.token_hex(12))
        stage.mkdir(mode=0o700)
        phase, installer = 'stage', SdkManagerRun()
        try:
            atomic(stage / '.install-owner.json', dict(schema=SCHEMA, kind='sdk-install'))
            root, home, temporary = stage / 'sdk', stage / 'home', stage / 'tmp'
            for directory in (root, home, temporary):
                directory.mkdir()
            phase = 'sdk-start'
            installer.run(self.sdk, root, missing, self.java_home, home, temporary, cancel, SDK_INSTALL_TIMEOUT,
                          self.sdk, self.disk_headroom, 'package installation', 'Android pool is stopping')
            phase = 'metadata'
            staged = {package: root.joinpath(*package.split(';')) for package in missing}
            for package, directory in staged.items():
                self.verify(directory, package)
            phase = 'license'
            result['licenses'] = self.merge_licenses(root / 'licenses')
            phase = 'publish'
            try:
                for package, directory in staged.items():
                    require(not cancel.is_set(), 'cancelled', 'Android pool is stopping')
                    destination = self.path(package)
                    # Never replace an existing component; another route may have added it meanwhile.
                    if os.path.lexists(destination):
                        result['already_installed'].append(package)
                        continue
                    for path, directories, files in os.walk(directory):
                        os.chmod(path, 0o755)
                        for name in files:
                            file = Path(path) / name
                            if not file.is_symlink():
                                os.chmod(file, (os.stat(file).st_mode & 0o111 and 0o755) or 0o644)
                    destination.parent.mkdir(mode=0o755, parents=True, exist_ok=True)
                    directory.rename(destination)
                    fd = os.open(destination.parent, os.O_DIRECTORY)
                    try:
                        os.fsync(fd)
                    finally:
                        os.close(fd)
                    result['installed'].append(package)
            except (PoolError, OSError) as exc:
                # Each publication is one atomic rename; report exactly what became visible.
                published = result['installed']
                self.announce(published if result['licenses'] else [])
                code = exc.code if isinstance(exc, PoolError) else 'download'
                reason = str(exc) if isinstance(exc, PoolError) else f'publication failed ({type(exc).__name__})'
                raise PoolError(code, f'{reason}; published before the failure: {", ".join(published) or "none"}') from exc
            result['accepted_for'] = list(result['installed']) if result['licenses'] else []
            self.announce(result['accepted_for'])
            return result
        except PoolError:
            raise
        except (OSError, ValueError) as exc:
            if phase == 'sdk-start' and installer.process is not None:
                phase = 'sdk-install'
            raise PoolError('download', f'Android SDK package installation failed ({installer.facts(phase, exc)})') from exc
        finally:
            if stage.exists():
                shutil.rmtree(stage)
            # Leave no staging directory for provisioning to normalize between installs.
            with contextlib.suppress(OSError):
                staging.rmdir()


class Runtime:
    NETNS_ROOT = Path('/run/netns')
    PROC_ROOT = Path('/proc')
    CGROUP_ROOT = Path('/sys/fs/cgroup')
    HOST_MEMORY = Path('/var/lib/subyard/host-meminfo')
    DRM_CLASS = Path('/sys/class/drm')
    # DRM_IOWR(DRM_COMMAND_BASE + DRM_VIRTGPU_GETPARAM, struct drm_virtgpu_getparam)
    VIRTGPU_GETPARAM = 0xC0106443
    VIRTGPU_PARAM_3D_FEATURES = 1

    @classmethod
    def virtio_3d_features(cls, node):
        value = struct.pack('i', 0)
        buffer = bytearray(value)
        address = (ctypes.c_char * len(buffer)).from_buffer(buffer)
        request = bytearray(struct.pack('QQ', cls.VIRTGPU_PARAM_3D_FEATURES, ctypes.addressof(address)))
        descriptor = os.open(node, os.O_RDWR | os.O_CLOEXEC)
        try:
            fcntl.ioctl(descriptor, cls.VIRTGPU_GETPARAM, request)
        finally:
            os.close(descriptor)
        return struct.unpack('i', bytes(buffer))[0]

    @classmethod
    def software_render_node(cls, node):
        """An emulated virtio display without 3D renders through Mesa's software fallback."""
        device = cls.DRM_CLASS / Path(node).name / 'device'
        try:
            identity = ((device / 'vendor').read_text().strip(), (device / 'device').read_text().strip())
        except OSError:
            return False
        if identity != ('0x1af4', '0x1050'):
            return False
        try:
            return cls.virtio_3d_features(node) == 0
        except OSError:
            return True

    def __init__(self, config):
        self.config = config
        self.root = Path(config['state_root']) / 'runtimes'
        self.root.mkdir(parents=True, exist_ok=True)
        self.sdk = Path(config['sdk_root'])

    @staticmethod
    def memory_budget(request, gpu):
        extra = SOFTWARE_GRAPHICS_OVERHEAD_MIB if gpu in ('software', 'software-gles') else 0
        return (PRESETS[request['device']][3] + RUNTIME_OVERHEAD_MIB + extra) * 1024**2

    def budget(self, request):
        return self.memory_budget(request, self.config.get('gpu', 'host'))

    @staticmethod
    def meminfo(body):
        values = {}
        for line in body.splitlines():
            fields = line.split()
            if fields and fields[0] in ('MemTotal:', 'MemAvailable:'):
                require(len(fields) == 3 and fields[2] == 'kB' and fields[1].isdigit()
                        and fields[0][:-1] not in values, 'memory_source', 'invalid memory counters')
                values[fields[0][:-1]] = int(fields[1]) * 1024
        require(set(values) == {'MemTotal', 'MemAvailable'} and values['MemTotal'] > 0
                and values['MemAvailable'] <= values['MemTotal'],
                'memory_source', 'memory counters unavailable')
        return values

    def physical_memory(self, mountinfo):
        path = self.HOST_MEMORY
        required = any(len(fields := line.split()) >= 10 and fields[4] == '/proc/meminfo'
                       and fields[fields.index('-') + 1] == 'fuse.lxcfs'
                       for line in mountinfo.splitlines() if ' - ' in line)
        if not os.path.lexists(path):
            require(not required, 'memory_source', 'physical memory source required for virtualized counters')
            return None
        for parent in (path, *path.parents):
            require(not parent.is_symlink(), 'memory_source', 'physical memory source is unsafe')
        fd = os.open(path, os.O_RDONLY | os.O_CLOEXEC | os.O_NOFOLLOW | os.O_NONBLOCK)
        with os.fdopen(fd) as stream:
            descriptor = (self.PROC_ROOT / f'self/fdinfo/{fd}').read_text()
            ids = [line.split()[1] for line in descriptor.splitlines() if line.startswith('mnt_id:')]
            require(len(ids) == 1, 'memory_source', 'physical memory mount evidence unavailable')
            mounts = [line.split() for line in mountinfo.splitlines() if line.split()[0] == ids[0]]
            require(len(mounts) == 1, 'memory_source', 'physical memory mount evidence unavailable')
            fields = mounts[0]
            require(fields[3] == '/meminfo' and fields[4] == str(path)
                    and fields[fields.index('-') + 1] == 'proc'
                    and 'ro' in fields[5].split(',') and 'rw' not in fields[5].split(',')
                    and os.fstatvfs(fd).f_flag & os.ST_RDONLY,
                    'memory_source', 'physical memory source is not an exact read-only procfs bind')
            body = stream.read(65537)
            require(len(body) <= 65536, 'memory_source', 'physical memory counters unavailable')
            return self.meminfo(body)

    def memory_capacity(self):
        try:
            visible = self.meminfo((self.PROC_ROOT / 'meminfo').read_text())
            physical = self.physical_memory((self.PROC_ROOT / 'self/mountinfo').read_text())
            available, total, source = visible['MemAvailable'], visible['MemTotal'], 'visible'
            if physical is not None:
                total = min(total, physical['MemTotal'])
                if physical['MemAvailable'] < available:
                    available, source = physical['MemAvailable'], 'physical'
            # Runtime units explicitly use system.slice, outside the owner's service ceiling.
            current = self.CGROUP_ROOT / 'system.slice'
            require(current.is_dir(), 'memory_source', 'runtime allocation cgroup unavailable')
            headroom = None
            while True:
                maximum = current / 'memory.max'
                if maximum.exists():
                    limit = maximum.read_text().strip()
                    used = int((current / 'memory.current').read_text().strip())
                    require(used >= 0 and (limit == 'max' or limit.isdigit()),
                            'memory_source', 'invalid allocation memory limit')
                    if limit != 'max':
                        limit = int(limit)
                        free = max(0, limit - used)
                        total = min(total, limit)
                        headroom = min(headroom, free) if headroom is not None else free
                        if free < available:
                            available, source = free, 'cgroup'
                else:
                    require(current == self.CGROUP_ROOT
                            and 'memory' in (current / 'cgroup.controllers').read_text().split(),
                            'memory_source', 'allocation memory controller unavailable')
                if current == self.CGROUP_ROOT:
                    break
                current = current.parent
            return dict(visible_available_bytes=visible['MemAvailable'],
                        physical_available_bytes=physical['MemAvailable'] if physical else None,
                        cgroup_headroom_bytes=headroom, available_bytes=available, total_bytes=total,
                        limiting_source=source, reserve_bytes=MEMORY_RESERVE)
        except (OSError, ValueError, IndexError) as exc:
            raise PoolError('memory_source', 'allocation memory evidence unavailable') from exc

    def check_capacity(self, request, reserved):
        capacity = self.memory_capacity()
        pending = sum(self.budget(item['request']) for item in reserved
                      if item['state'] != 'held' and 'ready_at' not in item)
        committed = sum(self.budget(item['request']) for item in reserved)
        required = self.budget(request)
        # The declared total less held budgets bounds admission like the measured headroom.
        held = committed - pending
        available, source = capacity['available_bytes'], capacity['limiting_source']
        if capacity['total_bytes'] - held < available:
            available, source = max(0, capacity['total_bytes'] - held), 'total'
        require(required + pending + MEMORY_RESERVE <= available, 'capacity',
                f'insufficient memory: required={required} available={available} '
                f'reserve={MEMORY_RESERVE} pending={pending} source={source}; no slot was preempted')

    def broker_memory(self, process='self'):
        try:
            memberships = [line[3:] for line in (self.PROC_ROOT / str(process) / 'cgroup').read_text().splitlines()
                           if line.startswith('0::/')]
            require(len(memberships) == 1 and '..' not in memberships[0].split('/')
                    and memberships[0].endswith('/system.slice/subyard-android-pool.service'),
                    'memory_source', 'broker memory scope unavailable')
            current = self.CGROUP_ROOT / memberships[0].lstrip('/')
            own = current
            limits = []
            while True:
                if (current / 'memory.max').exists():
                    value = (current / 'memory.max').read_text().strip()
                    if value != 'max':
                        limits.append(int(value))
                else:
                    require(current == self.CGROUP_ROOT, 'memory_source', 'broker memory limit unavailable')
                if current == self.CGROUP_ROOT:
                    break
                current = current.parent
            memory = int((own / 'memory.max').read_text().strip())
            swap = int((own / 'memory.swap.max').read_text().strip())
            require(memory == 2 * 1024**3 and swap == 2 * 1024**3 and min(limits) >= memory,
                    'memory_source', 'broker requires 2 GiB RAM and 2 GiB swap limits within ancestor RAM ceilings')
            return dict(ram_limit_bytes=memory, swap_limit_bytes=swap,
                        ram_current_bytes=int((own / 'memory.current').read_text().strip()),
                        swap_current_bytes=int((own / 'memory.swap.current').read_text().strip()),
                        effective_ram_limit_bytes=min(limits))
        except (OSError, ValueError) as exc:
            raise PoolError('memory_source', 'broker memory evidence unavailable') from exc

    @staticmethod
    def unit(slot):
        return f"subyard-android-slot-{slot['slot_id']}-{slot['generation']}.service"

    @classmethod
    def network_unit(cls, slot):
        return cls.unit(slot).removesuffix('.service') + '-egress.service'

    @classmethod
    def namespace_name(cls, slot):
        name = cls.unit(slot).removesuffix('.service')
        require(re.fullmatch(r'subyard-android-slot-[0-9]{3}-[1-9][0-9]*', name) is not None,
                'ownership', 'invalid Android runtime namespace name')
        return name

    @classmethod
    def namespace_path(cls, slot):
        return cls.NETNS_ROOT / cls.namespace_name(slot)

    @classmethod
    def namespace_directory(cls):
        root = cls.NETNS_ROOT
        if os.path.lexists(root):
            info = os.lstat(root)
            require(stat.S_ISDIR(info.st_mode) and not stat.S_ISLNK(info.st_mode),
                    'ownership', 'Android namespace directory is unsafe')
        return root

    @classmethod
    def create_namespace(cls, slot, directory):
        root, name = cls.namespace_directory(), cls.namespace_name(slot)
        path = root / name
        require(not os.path.lexists(path), 'ownership', 'Android runtime namespace already exists')
        result = run(['ip', 'netns', 'add', name], check=False)
        root = cls.namespace_directory()
        path = root / name
        require(result.returncode == 0 and os.path.lexists(path), 'network',
                'cannot create isolated Android runtime namespace')
        info = os.lstat(path)
        require(stat.S_ISREG(info.st_mode) and not stat.S_ISLNK(info.st_mode),
                'ownership', 'Android runtime namespace path is unsafe')
        inode = cls.namespace_inode(path)
        require(inode != os.stat('/proc/self/ns/net').st_ino, 'network',
                'Android runtime namespace is not isolated from the pool owner')
        atomic(directory / 'network-namespace.json', dict(name=name, inode=inode))
        result = run(['ip', '-n', name, 'link', 'set', 'lo', 'up'], check=False)
        require(result.returncode == 0, 'network', 'cannot enable Android runtime loopback')
        return path

    @classmethod
    def namespace_inode(cls, path):
        try:
            return os.stat(path).st_ino
        except OSError as exc:
            raise PoolError('network', 'cannot inspect Android runtime namespace') from exc

    @classmethod
    def namespace_receipt(cls, slot, directory):
        receipt = Path(directory) / 'network-namespace.json'
        try:
            info = os.lstat(receipt)
            require(stat.S_ISREG(info.st_mode) and not stat.S_ISLNK(info.st_mode),
                    'ownership', 'Android runtime namespace receipt is unsafe')
            value = json.loads(receipt.read_text())
        except (OSError, ValueError, json.JSONDecodeError) as exc:
            raise PoolError('ownership', 'Android runtime namespace receipt is missing or invalid') from exc
        require(isinstance(value, dict) and set(value) == {'name', 'inode'}
                and value['name'] == cls.namespace_name(slot)
                and type(value['inode']) is int and value['inode'] > 0,
                'ownership', 'Android runtime namespace receipt is invalid')
        return value

    @classmethod
    def verify_namespace(cls, slot, pid, path, directory):
        receipt = cls.namespace_receipt(slot, directory)
        expected = cls.namespace_inode(path)
        require(expected == receipt['inode'], 'ownership', 'Android runtime namespace identity changed')
        try:
            actual = os.stat(f'/proc/{pid}/ns/net').st_ino
        except OSError as exc:
            raise PoolError('network', 'cannot inspect Android runtime network namespace') from exc
        require(actual == expected, 'network', 'Android runtime did not join its allocated network namespace')
        for other in cls.namespace_directory().iterdir():
            if other == path or not re.fullmatch(r'subyard-android-slot-[0-9]{3}-[1-9][0-9]*', other.name):
                continue
            info = os.lstat(other)
            require(stat.S_ISREG(info.st_mode) and not stat.S_ISLNK(info.st_mode),
                    'ownership', 'another Android runtime namespace path is unsafe')
            require(cls.namespace_inode(other) != expected, 'network',
                    'Android runtime namespace collides with another slot')

    @classmethod
    def delete_namespace(cls, slot, directory):
        root, name = cls.namespace_directory(), cls.namespace_name(slot)
        path = root / name
        if not os.path.lexists(path):
            return
        receipt = cls.namespace_receipt(slot, directory)
        info = os.lstat(path)
        require(stat.S_ISREG(info.st_mode) and not stat.S_ISLNK(info.st_mode),
                'ownership', 'Android runtime namespace path is unsafe')
        require(cls.namespace_inode(path) == receipt['inode'], 'ownership',
                'Android runtime namespace identity changed')
        result = run(['ip', 'netns', 'delete', name], check=False)
        require(result.returncode == 0 and not os.path.lexists(path), 'stop',
                'Android runtime namespace removal could not be confirmed')

    @staticmethod
    def nameservers():
        for path in ('/etc/resolv.conf', '/run/systemd/resolve/resolv.conf'):
            try:
                addresses = [line.split()[1] for line in Path(path).read_text().splitlines()
                             if line.startswith('nameserver ') and len(line.split()) >= 2]
                addresses = [ipaddress.ip_address(address) for address in addresses]
                addresses = [str(address) for address in addresses if address.version == 4
                             and not (address.is_loopback or address.is_unspecified or address.is_multicast
                                      or address.is_link_local or address.is_reserved)]
                if addresses:
                    return addresses
            except (OSError, ValueError):
                pass
        raise PoolError('preflight', 'Android egress requires a configured non-loopback IPv4 DNS server')

    def preflight(self, request, reserved, slot):
        # Report every independently determinable refusal in stable order; only
        # checks that depend on a failed one are skipped.
        refusals = []

        def check(ok, code, message):
            if not ok:
                refusals.append(PoolError(code, message))
            return bool(ok)

        def attempt(action):
            try:
                action()
                return True
            except PoolError as exc:
                refusals.append(exc)
                return False

        gpu = self.config.get('gpu', 'host')
        check(gpu in ('host', 'software', 'software-gles'), 'config', 'EMULATOR_GPU must be host, software or software-gles')
        check(platform.machine() == 'x86_64', 'unsupported', 'Android pool currently requires x86_64 KVM')
        kvm = check(os.access('/dev/kvm', os.R_OK | os.W_OK), 'preflight', 'KVM is unavailable in this yard')
        installed = check((self.sdk / 'emulator/emulator').is_file(), 'preflight', 'Android emulator is not installed')
        check(shutil.which('slirp4netns') and shutil.which('ip'), 'preflight', 'Android egress tools are not installed')
        attempt(self.nameservers)
        account = self.config['runtime_user'] + '-' + slot['slot_id']
        devices = ['/dev/kvm'] if kvm else []
        render = None
        if gpu == 'host':
            render_nodes = sorted(Path('/dev/dri').glob('renderD*'))
            if check(render_nodes, 'preflight', 'no graphics render node in this yard') and \
                    check(not self.software_render_node(render_nodes[0]), 'preflight',
                          'EMULATOR_GPU=host needs a hardware render node, but this yard has only an emulated '
                          'virtio display without 3D, which renders in software; select EMULATOR_GPU=software-gles'):
                render = str(render_nodes[0])
                devices.append(render)
        accessible = set()
        for device in devices:
            results = [run(['runuser', '-u', account, '--', 'test', permission, device], check=False)
                       for permission in ('-r', '-w')]
            if check(all(result.returncode == 0 for result in results), 'preflight',
                     f'pool runtime account cannot access {device}; converge yard device permissions'):
                accessible.add(device)
        if installed:
            for binary in ('platform-tools/adb', 'emulator/emulator'):
                result = run(['runuser', '-u', account, '--', 'test', '-x', str(self.sdk / binary)], check=False)
                check(result.returncode == 0, 'preflight',
                      f'pool runtime account cannot execute SDK {binary}; rerun yard provisioning')
        # The graphics probe runs cage on the render node only, so it does not wait for KVM access.
        if render in accessible:
            probe = Path(tempfile.mkdtemp(prefix='subyard-android-graphics-', dir='/run'))
            try:
                account_info = pwd.getpwnam(account)
                os.chown(probe, account_info.pw_uid, account_info.pw_gid)
                result = run(['timeout', '--kill-after=2', '10', 'runuser', '-u', account, '--', 'env',
                              'HOME=' + str(probe), 'XDG_RUNTIME_DIR=' + str(probe / 'xdg'),
                              'EMULATOR_GPU=host',
                              '/usr/local/lib/subyard-android/runtime.sh', '--check-graphics'],
                             check=False, timeout=15)
                check(result.returncode == 0, 'preflight',
                      'hardware graphics unavailable; converge the render device before allocation')
            except (OSError, subprocess.TimeoutExpired):
                check(False, 'preflight', 'hardware graphics unavailable; converge the render device before allocation')
            finally:
                shutil.rmtree(probe, ignore_errors=True)

        attempt(lambda: self.check_capacity(request, reserved))
        if refusals:
            raise PoolError(refusals[0].code, '; '.join(str(refusal) for refusal in refusals))

    def start(self, slot, image, cancel):
        request = slot['request']
        width, height, density, memory = PRESETS[request['device']]
        # Require initial free-space headroom for every slot; this is not a userdata quota.
        require(shutil.disk_usage(self.root).free > (2 * self.config['size'] + 1) * 1024**3,
                'capacity', 'insufficient space for disposable Android userdata and yard disk headroom')
        directory = self.root / self.unit(slot).removesuffix('.service')
        require(not directory.exists(), 'ownership', 'runtime directory already exists')
        directory.mkdir(mode=0o711)
        account = pwd.getpwnam(self.config['runtime_user'] + '-' + slot['slot_id'])
        home = directory / 'home'
        home.mkdir(mode=0o700)
        resolver = directory / 'resolv.conf'
        resolver.write_text(''.join(f'nameserver {address}\n' for address in self.nameservers()))
        resolver.chmod(0o444)
        base_image = directory / 'base-image'
        base_image.mkdir()
        avds = home / 'avd'
        avds.mkdir()
        avd = avds / 'managed.avd'
        avd.mkdir()
        (avds / 'managed.ini').write_text(f'avd.ini.encoding=UTF-8\npath={avd}\ntarget=android-{request["api"]}\n')
        cores = 2
        config = {'AvdId': 'managed', 'avd.ini.displayname': 'Managed disposable emulator',
                  'abi.type': 'x86_64', 'hw.cpu.arch': 'x86_64', 'hw.cpu.ncore': cores,
                  'hw.lcd.width': width, 'hw.lcd.height': height, 'hw.lcd.density': density,
                  'hw.ramSize': memory, 'hw.keyboard': 'yes', 'hw.gpu.enabled': 'yes',
                  'hw.gpu.mode': 'host' if self.config.get('gpu', 'host') == 'host' else 'swiftshader', 'hw.mainKeys': 'no', 'hw.device.name': request['device'],
                  'image.sysdir.1': str(base_image) + '/', 'tag.id': request['variant'],
                  'disk.dataPartition.size': '2G', 'fastboot.forceColdBoot': 'yes',
                  'showDeviceFrame': 'no', 'skin.dynamic': 'yes'}
        (avd / 'config.ini').write_text(''.join(f'{key}={value}\n' for key, value in config.items()))
        for parent, dirs, files in os.walk(home):
            os.chown(parent, account.pw_uid, account.pw_gid)
            for name in files:
                os.chown(Path(parent) / name, account.pw_uid, account.pw_gid)
        require(not cancel.is_set(), 'cancelled', 'allocation cancelled')
        namespace = self.create_namespace(slot, directory)
        launched = time.monotonic()
        run(['systemd-run', '--quiet', '--collect', '--unit', self.unit(slot), '--service-type=exec',
             '--property=User=' + account.pw_name, '--property=KillMode=control-group',
             '--property=Slice=system.slice', '--property=CPUAccounting=yes', '--property=IOAccounting=yes',
             '--property=NetworkNamespacePath=' + str(namespace), '--property=PrivateTmp=yes', '--property=NoNewPrivileges=yes',
             '--property=ProtectHome=yes', '--property=ProtectSystem=strict',
             '--property=ReadWritePaths=' + str(home),
             '--property=BindReadOnlyPaths=' + str(image) + ':' + str(base_image)
             + ' ' + str(resolver) + ':/etc/resolv.conf',
             '--property=TimeoutStopSec=30',
             '--property=MemoryMax=' + str(self.budget(request) // 1024**2) + 'M', '--property=OOMPolicy=kill',
             '--property=Restart=no', '--property=BindsTo=subyard-android-pool.service',
             '--property=After=subyard-android-pool.service',
             '--setenv=HOME=' + str(home), '--setenv=ANDROID_AVD_HOME=' + str(avds),
             '--setenv=SUBYARD_NETWORK_READY=' + str(directory / 'network.ready'),
             '--setenv=ANDROID_HOME=' + str(self.sdk), '--setenv=ANDROID_SDK_ROOT=' + str(self.sdk),
             '--setenv=EMULATOR_GPU=' + self.config.get('gpu', 'host'),
             '/usr/local/lib/subyard-android/runtime.sh'])
        self.start_network(slot, directory, cancel, namespace)
        self.wait_for_boot(slot, cancel, cores, launched)

    def wait_for_boot(self, slot, cancel, cores, launched):
        started = time.monotonic()
        deadline = started + BOOT_TIMEOUT
        wifi_state = {}
        stable_since = stable_framework = first_package = peak_pressure = peak_memory_pressure = None
        framework = pressure = memory_pressure = last_sample = None
        settled = False
        while (probe_started := time.monotonic()) < deadline:
            require(not cancel.is_set(), 'cancelled', 'allocation cancelled')
            # Probe the existing ADB server directly. An adb CLI here could auto-start an
            # unowned root daemon outside the runtime cgroup when the server is not ready yet.
            process = None
            framework = None
            probe_deadline = min(deadline, probe_started + 5)
            try:
                require(self.pid(slot, deadline=probe_deadline) > 0, 'boot', 'Android runtime exited before readiness')
                process = self.connect(slot, deadline=probe_deadline)
                framework, _ = self.adb_ready(process, timeout=probe_deadline - time.monotonic(), wifi_state=wifi_state)
            except PoolError as exc:
                if exc.code == 'boot':
                    raise
            except (subprocess.SubprocessError, OSError):
                pass
            finally:
                if process is not None:
                    with contextlib.suppress(OSError):
                        process.stdin.close()
                    if process.poll() is None:
                        with contextlib.suppress(OSError, ProcessLookupError):
                            process.kill()
                    with contextlib.suppress(OSError, subprocess.SubprocessError):
                        process.wait(timeout=min(5, max(0, deadline - time.monotonic())))
                    with contextlib.suppress(OSError):
                        process.stdout.close()
            now = time.monotonic()
            if framework is not None and first_package is None:
                first_package = round(now - started, 1)
            # The emulator cgroup covers the runtime and renderer, and can be read without guest privileges.
            pressure = self.boot_pressure(slot, 'cpu')
            memory_pressure = self.boot_pressure(slot, 'memory')
            if pressure is not None:
                peak_pressure = pressure if peak_pressure is None else max(pressure, peak_pressure)
            if memory_pressure is not None:
                peak_memory_pressure = (memory_pressure if peak_memory_pressure is None
                                        else max(peak_memory_pressure, memory_pressure))
            now = time.monotonic()
            if (framework is None or pressure is None or pressure > BOOT_CPU_PRESSURE_LIMIT
                    or memory_pressure is None or memory_pressure > BOOT_MEMORY_PRESSURE_LIMIT):
                stable_since = None
            elif (stable_since is None or stable_framework != framework
                  or now - last_sample > BOOT_SAMPLE_INTERVAL + BOOT_SAMPLE_GAP_MARGIN):
                stable_since, stable_framework = now, framework
            elif now - stable_since >= BOOT_SETTLE_SECONDS and now < deadline:
                settled = True
                break
            last_sample = now
            cancel.wait(max(0, min(deadline, probe_started + BOOT_SAMPLE_INTERVAL) - now))
        finished = time.monotonic()
        print(f'android boot readiness cores={cores} settled={str(settled).lower()} '
              f'boot_to_ready_seconds={finished - launched:.1f} elapsed_seconds={finished - started:.1f} '
              f'first_package_seconds={first_package} peak_cpu_some_avg10={peak_pressure} '
              f'peak_memory_some_avg10={peak_memory_pressure}', file=sys.stderr, flush=True)
        if not settled:
            cpu = 'unavailable' if pressure is None else f'{pressure:g}%'
            memory = 'unavailable' if memory_pressure is None else f'{memory_pressure:g}%'
            guest = 'passed' if framework is not None else 'did not pass'
            raise PoolError('boot_timeout', f'Android boot did not settle within {BOOT_TIMEOUT} seconds. '
                            f'The last boot, network and package manager probe {guest}. '
                            f'Cgroup CPU PSI was {cpu} (limit {BOOT_CPU_PRESSURE_LIMIT:g}%) and memory PSI was '
                            f'{memory} (limit {BOOT_MEMORY_PRESSURE_LIMIT:g}%). Readiness needs '
                            f'{BOOT_SETTLE_SECONDS} consecutive seconds with a responsive framework and low pressure.')

    def boot_pressure(self, slot, resource):
        try:
            path = self.CGROUP_ROOT / 'system.slice' / self.unit(slot) / f'{resource}.pressure'
            match = re.search(r'^some avg10=([0-9]{1,3}\.[0-9]{2}) ', path.read_text(), re.M)
        except OSError:
            return None
        if match and float(match[1]) <= 100:
            return float(match[1])
        return None

    @staticmethod
    def adb_ready(process, timeout=5, wifi_state=None):
        """Return (ready framework PID or None, Wi-Fi submission)."""
        if wifi_state is None:
            wifi_state = {}
        deadline = time.monotonic() + timeout
        buffered = bytearray()

        def read(size):
            while len(buffered) < size:
                remaining = deadline - time.monotonic()
                if remaining <= 0 or not select.select([process.stdout], [], [], remaining)[0]:
                    return None
                data = os.read(process.stdout.fileno(), 4096)
                if not data:
                    return None
                buffered.extend(data)
            result = bytes(buffered[:size])
            del buffered[:size]
            return result

        def request(command):
            payload = command.encode()
            process.stdin.write(f'{len(payload):04x}'.encode() + payload)
            process.stdin.flush()

        request('host:transport:emulator-5554')
        if read(4) != b'OKAY':
            return None, False
        # Android can report boot completion while its initial Wi-Fi setting is still off.
        # Initialize the guest radio explicitly, then wait for local IPv4 configuration.
        # A clean image can retain a disabled default network even after radio enable.
        # Submission is asynchronous, and boot-complete can survive a framework restart.
        # Submit once per observed framework/service lifetime, without interrupting pending DHCP.
        # wifi_on is the desired setting; wait for the radio to finish enabling.
        submitted_for = wifi_state.get('submitted_for', '')
        if not re.fullmatch(r'[1-9][0-9]{0,9}', str(submitted_for)):
            submitted_for = ''
        request('shell:if [ "$(getprop sys.boot_completed)" = 1 ]; then '
                'framework=$(pidof system_server); '
                'case "$framework" in ""|*[!0-9]*|0*) exit 1;; esac; '
                '[ "${#framework}" -le 10 ] || exit 1; '
                'case "$(service check wifi)" in '
                '"Service wifi: not found") printf "%s:missing\\n" "$framework"; exit;; '
                '"Service wifi: found") ;; *) exit 1;; esac; '
                'if [ "$(settings get global wifi_on)" = 0 ]; then svc wifi enable >/dev/null || exit 1; fi; '
                'if ip -4 addr show scope global | grep -q " inet "; then '
                'if package=$(cmd package path android 2>/dev/null); then '
                'case "$package" in package:/*) printf "%s:ready\\n" "$framework";; esac; fi; '
                f'elif [ "$framework" != "{submitted_for}" ] && '
                'cmd wifi status 2>/dev/null | { IFS= read -r radio; [ "$radio" = "Wifi is enabled" ]; } && '
                'cmd wifi connect-network AndroidWifi open >/dev/null 2>&1; then '
                'printf "%s:submitted\\n" "$framework"; '
                'else printf "%s:pending\\n" "$framework"; fi; fi')
        if read(4) != b'OKAY':
            return None, False
        line = bytearray()
        while len(line) < 1024:
            byte = read(1)
            if byte is None:
                return None, False
            line.extend(byte)
            if byte == b'\n':
                match = re.fullmatch(rb'([1-9][0-9]{0,9}):(ready|submitted|pending|missing)', line.strip())
                if not match:
                    return None, False
                framework, state = match.groups()
                if state == b'missing':
                    wifi_state.pop('submitted_for', None)
                elif state == b'submitted':
                    wifi_state['submitted_for'] = framework.decode('ascii')
                return (framework if state == b'ready' else None), state == b'submitted'
        return None, False

    def start_network(self, slot, directory, cancel, namespace):
        pid = self.pid(slot)
        require(pid > 0, 'boot', 'Android runtime exited before network setup')
        require(self.unit(slot) in Path(f'/proc/{pid}/cgroup').read_text() and self.pid(slot) == pid,
                'boot', 'runtime identity changed before network setup')
        self.verify_namespace(slot, pid, namespace, directory)
        existing = run(['nsenter', '--net=' + str(namespace), 'ip', 'link', 'show', 'dev', 'tap0'], check=False)
        require(existing.returncode != 0, 'network', 'Android runtime namespace already has tap0')
        # The sibling starts outside the namespace and provides outbound-only traffic through this
        # generation-owned bind-mounted namespace, never the pool owner's descriptor table.
        run(['systemd-run', '--quiet', '--collect', '--unit', self.network_unit(slot),
             '--service-type=exec', '--property=KillMode=control-group',
             '--property=BindsTo=' + self.unit(slot), '--property=After=' + self.unit(slot),
             '--property=PartOf=' + self.unit(slot), '--property=Restart=no',
             '--property=TimeoutStopSec=15', '--property=NoNewPrivileges=yes',
             '--property=ProtectSystem=strict', '--property=ProtectHome=yes', '--property=PrivateTmp=yes',
             '/usr/bin/slirp4netns', '--configure', '--netns-type=path', '--disable-host-loopback',
             '--disable-dns', '--mtu=1500', str(namespace), 'tap0'])
        deadline = time.monotonic() + 15
        while time.monotonic() < deadline:
            require(not cancel.is_set(), 'cancelled', 'allocation cancelled during network setup')
            require(self.pid(slot) == pid, 'boot', 'runtime identity changed during network setup')
            self.verify_namespace(slot, pid, namespace, directory)
            egress = run(['systemctl', 'show', self.network_unit(slot),
                          '--property=ActiveState,MainPID'], check=False)
            route = run(['nsenter', '--net=' + str(namespace), 'ip', '-4', 'route', 'show', 'default'], check=False)
            values = dict(line.split('=', 1) for line in egress.stdout.decode(errors='replace').splitlines()
                          if '=' in line)
            active = (egress.returncode == 0 and values.get('ActiveState') == 'active'
                      and values.get('MainPID', '').isdigit() and int(values['MainPID']) > 0)
            if egress.returncode == 0 and values.get('ActiveState') == 'failed':
                raise PoolError('network', 'Android egress helper exited before readiness')
            if active and b'dev tap0' in route.stdout:
                (directory / 'network.ready').touch()
                return
            cancel.wait(0.1)
        raise PoolError('network', 'Android egress did not become ready')

    def pid(self, slot, *, deadline=None):
        timeout = 60 if deadline is None else max(0, deadline - time.monotonic())
        result = run(['systemctl', 'show', self.unit(slot), '--property=MainPID', '--value'], timeout=timeout)
        return int(result.stdout.strip() or '0')

    def observe(self, slot, *, cgroup_root=Path('/sys/fs/cgroup'), proc_root=Path('/proc')):
        """Read only the exact generation-owned runtime; never accept caller paths."""
        unit = self.unit(slot)
        result = dict(slot_id=slot['slot_id'], resource_generation=slot['generation'],
                      selector='emulator', state=slot['state'], phase='periodic',
                      source_time=datetime.datetime.now(datetime.timezone.utc).isoformat(timespec='microseconds'), monotonic_ns=time.monotonic_ns(),
                      counter_generation=None, final_complete=False)
        names = ('cpu_ns', 'memory_bytes', 'memory_peak_bytes', 'swap_bytes',
                 'io_read_bytes', 'io_write_bytes', 'io_read_ops', 'io_write_ops')
        result.update(dict.fromkeys(names))
        try:
            properties = run(['systemctl', 'show', unit, '--property=ControlGroup,ActiveState,MainPID'], timeout=2)
            properties = dict(line.split('=', 1) for line in properties.stdout.decode().splitlines() if '=' in line)
            group = properties.get('ControlGroup')
            require(group == '/system.slice/' + unit and properties.get('ActiveState') in ('active', 'activating'),
                    'observation', 'runtime counters unavailable')
            root = cgroup_root / group.lstrip('/')
            before = root.stat().st_ino
            boot = (proc_root / 'sys/kernel/random/boot_id').read_text().strip()
            result['boot_id'] = boot
            result['counter_generation'] = hashlib.sha256(f'{boot}:{unit}:{before}'.encode()).hexdigest()
            def counter(name):
                try:
                    value = (root / name).read_text().strip()
                    return int(value) if value.isdecimal() else None
                except OSError:
                    return None
            for field, name in [('memory_bytes', 'memory.current'), ('memory_peak_bytes', 'memory.peak'),
                                ('swap_bytes', 'memory.swap.current')]:
                result[field] = counter(name)
            try:
                cpu = dict(line.split() for line in (root / 'cpu.stat').read_text().splitlines())
                if cpu.get('usage_usec', '').isdecimal():
                    result['cpu_ns'] = int(cpu['usage_usec']) * 1000
            except (OSError, ValueError):
                pass
            try:
                totals = dict(rbytes=0, wbytes=0, rios=0, wios=0)
                for line in (root / 'io.stat').read_text().splitlines():
                    for field in line.split()[1:]:
                        key, value = field.split('=', 1)
                        if key in totals:
                            require(value.isdecimal(), 'observation', 'invalid I/O counter')
                            totals[key] += int(value)
                for field, key in [('io_read_bytes', 'rbytes'), ('io_write_bytes', 'wbytes'),
                                   ('io_read_ops', 'rios'), ('io_write_ops', 'wios')]:
                    result[field] = totals[key]
            except (OSError, ValueError, PoolError):
                pass
            require(root.stat().st_ino == before, 'observation', 'runtime counters changed generation')
        except (OSError, ValueError, subprocess.SubprocessError, PoolError):
            result.update(dict.fromkeys(names))
            result['counter_generation'] = None
        result['missing'] = [name for name in names if result[name] is None]
        return result

    def stop(self, slot):
        unit = self.unit(slot)
        self.stop_unit(self.network_unit(slot))
        self.stop_unit(unit)
        directory = self.root / unit.removesuffix('.service')
        self.delete_namespace(slot, directory)
        if directory.exists():
            require(not directory.is_symlink(), 'ownership', 'runtime ownership is ambiguous')
            shutil.rmtree(directory)

    @staticmethod
    def stop_unit(unit):
        def inspect():
            result = run(['systemctl', 'show', unit,
                          '--property=LoadState,ActiveState,MainPID,ControlGroup'], check=False)
            properties = dict(line.split('=', 1) for line in result.stdout.decode().splitlines() if '=' in line)
            require(result.returncode == 0 or properties.get('LoadState') == 'not-found',
                    'stop', 'cannot inspect runtime unit')
            return properties
        before = inspect()
        group = before.get('ControlGroup') or '/system.slice/' + unit
        if before.get('LoadState') != 'not-found':
            run(['systemctl', 'stop', unit], timeout=45)
            after = inspect()
            # --collect may unload a transient unit immediately after confirmed stop.
            require(after.get('LoadState') == 'not-found' or
                    (after.get('ActiveState') in ('inactive', 'failed') and after.get('MainPID') == '0'),
                    'stop', 'runtime stop could not be confirmed')
        events = Path('/sys/fs/cgroup') / group.lstrip('/') / 'cgroup.events'
        require(not events.exists() or 'populated 1' not in events.read_text(),
                'stop', 'runtime cgroup is still populated')

    def recover(self, slots):
        output = run(['systemctl', 'list-units', '--all', '--plain', '--no-legend',
                      'subyard-android-slot-*.service']).stdout.decode()
        known = {self.unit(slot): slot for slot in slots}
        known.update({self.network_unit(slot): slot for slot in slots})
        for line in output.splitlines():
            unit = line.split()[0]
            require(unit in known, 'ownership', 'unrecorded Android runtime requires operator resolution')
            slot = known[unit]
            if slot['state'] == 'available':
                self.stop(slot)
        expected = {self.unit(slot).removesuffix('.service') for slot in slots}
        require(all(path.name in expected for path in self.root.iterdir()),
                'ownership', 'unrecorded Android data requires operator resolution')

    def connect(self, slot, *, deadline=None):
        pid = self.pid(slot, deadline=deadline)
        require(pid > 0, 'unavailable', 'Android runtime is not running')
        directory = self.root / self.unit(slot).removesuffix('.service')
        namespace = self.namespace_path(slot)
        require(self.unit(slot) in Path(f'/proc/{pid}/cgroup').read_text() and self.pid(slot, deadline=deadline) == pid,
                'unavailable', 'runtime identity changed')
        self.verify_namespace(slot, pid, namespace, directory)
        return subprocess.Popen(['nsenter', '--net=' + str(namespace), 'socat', '-', 'TCP:127.0.0.1:5037'],
                                stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)


class Pool:
    def __init__(self, config, runtime=None, images=None, clock=time.time):
        self.config, self.clock = config, clock
        self.root = Path(config['state_root'])
        self.root.mkdir(parents=True, exist_ok=True)
        # /run is cleared on yard reboot; service startup must recreate the maintenance lock directory.
        self.sdk_lock = config.get('sdk_lock', '/run/lock/subyard-android/sdk.lock')
        Path(self.sdk_lock).parent.mkdir(mode=0o700, parents=True, exist_ok=True)
        self.state_path = self.root / 'pool.json'
        self.lock = threading.RLock()
        self.changed = threading.Condition(self.lock)
        self.closed = False
        self.cancelled = {}
        self.boot_failures = {}
        self.runtime = runtime or Runtime(config)
        self.images = images or Images(self.root / 'images', config['sdk_root'],
                                      config.get('java_home', '/opt/jdk-17'), (2 * config['size'] + 1) * 1024**3, config.get('image_policy', 'latest-stable'))
        self.sdk_packages = SdkPackages(config['sdk_root'], config.get('java_home', '/opt/jdk-17'),
                                        (2 * config['size'] + 1) * 1024**3,
                                        self.sdk_lock)
        self.cancel, self.workers, self.connections, self.sdk_locks = {}, {}, {}, {}
        self.prepare_cancel = threading.Event()
        data = {}
        if self.state_path.exists():
            data = json.loads(self.state_path.read_text())
            require(data.get('schema') == SCHEMA, 'state', 'unsupported Android pool state')
            self.slots = data['slots']
        else:
            self.slots = []
        self.generation_floor = data.get('generation_floor', 0)
        require(type(self.generation_floor) is int and self.generation_floor >= 0,
                'state', 'invalid Android pool generation floor')
        self.generation_floor = max([self.generation_floor] + [slot['generation'] for slot in self.slots])
        size = config.get('size', 2)
        require(type(size) is int and 1 <= size <= 32, 'config', 'pool size must be between 1 and 32')
        require(config.get('gpu', 'host') in ('host', 'software', 'software-gles'), 'config',
                'EMULATOR_GPU must be host, software or software-gles')
        require(all(s['state'] == 'available' for s in self.slots[size:]),
                'busy', 'cannot shrink an occupied Android pool')
        self.slots = self.slots[:size]
        while len(self.slots) < size:
            self.slots.append(dict(slot_id=f'{len(self.slots)+1:03}', generation=self.generation_floor, state='available'))
        self.save()

    def save(self):
        # Retain removed slots' allocation fences through idle shrink/grow and restart.
        self.generation_floor = max([self.generation_floor] + [slot['generation'] for slot in self.slots])
        atomic(self.state_path, dict(schema=SCHEMA, generation_floor=self.generation_floor, slots=self.slots))

    @staticmethod
    def observer_capability(token):
        require(isinstance(token, str) and re.fullmatch('[0-9a-f]{64}', token), 'credential', 'invalid lease credential')
        return hashlib.sha256(('subyard-observer/v1:' + token).encode()).hexdigest()

    def record_observation(self, slot, phase):
        # Optional evidence failure never changes resource admission, fencing or cleanup.
        try:
            owner = slot.get('observer')
            if not owner:
                return
            snapshot = self.public(dict(slot, state='draining')) if phase == 'stopped' else self.public(slot)
            snapshot['state'] = slot['state']
            record = dict(event_id=f'{time.time_ns():020d}-{secrets.token_hex(8)}',
                          source_time=datetime.datetime.fromtimestamp(self.clock(), datetime.timezone.utc).isoformat(timespec='microseconds'),
                          kind='allocation', allocation=snapshot)
            if phase in ('baseline', 'pre_stop'):
                sample = self.runtime.observe(slot)
                sample['phase'] = phase
                record['observations'] = [sample]
            record['phase'] = phase
            directory = self.root / 'observations' / owner
            directory.mkdir(mode=0o700, parents=True, exist_ok=True)
            os.chmod(directory.parent, 0o700)
            os.chmod(directory, 0o700)
            atomic(directory / (record['event_id'] + '.json'), record)
            # Bounded independent journal; never the broker host-sink spool.
            files = sorted((self.root / 'observations').glob('*/*.json'), key=lambda path: path.name)
            total = sum(path.stat().st_size for path in files)
            for path in files:
                if len(files) <= 4096 and total <= 16 * 1024**2:
                    break
                total -= path.stat().st_size
                path.unlink()
                files = files[1:]
        except Exception:
            pass

    def observe(self, capability, cursor='-', count=100):
        require(isinstance(capability, str) and re.fullmatch('[0-9a-f]{64}', capability),
                'request', 'invalid observer capability')
        require(isinstance(cursor, str) and (cursor == '-' or re.fullmatch('[0-9]{20}-[0-9a-f]{16}', cursor))
                and type(count) is int and 1 <= count <= 200, 'request', 'invalid observer cursor or count')
        owner = self.digest(capability)
        directory = self.root / 'observations' / owner
        files = sorted(directory.glob('*.json'))
        gap = cursor != '-' and not any(path.stem == cursor for path in files)
        events = []
        for path in files:
            if not re.fullmatch('[0-9]{20}-[0-9a-f]{16}', path.stem) or (not gap and path.stem <= cursor):
                continue
            info = path.lstat()
            if (stat.S_ISREG(info.st_mode) and info.st_uid == os.geteuid() and info.st_nlink == 1
                    and stat.S_IMODE(info.st_mode) != 0o600):
                fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK | os.O_CLOEXEC)
                try:
                    if os.path.samestat(os.fstat(fd), info):
                        os.fchmod(fd, 0o600)
                finally:
                    os.close(fd)
                info = path.lstat()
            require(stat.S_ISREG(info.st_mode) and stat.S_IMODE(info.st_mode) == 0o600 and info.st_size <= 16384,
                    'observation', 'unsafe observer record')
            event = json.loads(path.read_text())
            require(event.get('event_id') == path.stem, 'observation', 'invalid observer record')
            events.append(event)
            if len(events) > count:
                break
        with self.lock:
            slots = [dict(slot) for slot in self.slots if slot.get('observer') == owner and slot['state'] != 'available']
        samples = [self.runtime.observe(slot) for slot in slots]
        with self.lock:
            samples = [sample for sample in samples if any(slot.get('observer') == owner
                       and slot['slot_id'] == sample['slot_id'] and slot['generation'] == sample['resource_generation']
                       and slot['state'] != 'available' for slot in self.slots)]
            allocations = [self.public(slot) for slot in self.slots if slot.get('observer') == owner and slot['state'] != 'available']
        machine = Path('/etc/machine-id').read_text().strip()
        require(re.fullmatch('[0-9a-fA-F]{32}', machine), 'observation', 'owner identity unavailable')
        owner_id = hashlib.sha256((machine + ':' + str(self.root)).encode()).hexdigest()
        return dict(owner_id=owner_id, observed_at=datetime.datetime.now(datetime.timezone.utc).isoformat(timespec='microseconds'),
                    allocations=allocations, events=events[:count], next_cursor=events[min(count, len(events)) - 1]['event_id'] if events else cursor,
                    gap=gap, more=len(events) > count, observations=samples)

    def normalize(self, request):
        require(isinstance(request, dict) and set(request) <= {'device', 'api', 'variant', 'abi'},
                'request', 'allocation accepts only device, api, variant and abi')
        defaults = self.config
        resolved = {name: request.get(name, defaults.get(name, value)) for name, value in
                    [('device', 'phone'), ('api', 36), ('variant', 'google_apis'), ('abi', 'x86_64')]}
        require(resolved['device'] in PRESETS, 'unsupported', 'device must be phone or tablet')
        require(type(resolved['api']) is int and resolved['api'] in VERSIONS, 'unsupported', 'supported APIs: 34, 35, 36')
        require(resolved['variant'] in VARIANTS and resolved['abi'] == 'x86_64',
                'unsupported', 'unsupported image variant or ABI')
        return dict(resolved, android_version=VERSIONS[resolved['api']])

    def public(self, slot):
        result = {key: slot[key] for key in ('slot_id', 'generation', 'state')}
        if slot['state'] != 'available':
            for key in ('owner', 'request', 'failure'):
                if key in slot:
                    result[key] = slot[key]
            for key in ('acquired_at', 'ready_at', 'last_heartbeat_at', 'expires_at'):
                result[key] = utc(slot.get(key))
        if 'request' in slot:
            result['reserved_memory_bytes'] = self.runtime.budget(slot['request'])
        result['lease'] = dict(contract='resource-lease/v1', resource_type='android-emulator',
                               resource_id='emulator', slot_id=slot['slot_id'],
                               generation=slot['generation'], state=('draining' if slot['state'] in ('provisioning', 'held')
                                   and slot.get('expires_at', 0) <= self.clock() else slot['state']),
                               owner=slot.get('owner'), expires_at=utc(slot.get('expires_at')))
        if slot.get('failure'):
            result['lease']['failure'] = slot['failure']
        return result

    def status(self):
        with self.lock:
            result = dict(schema=SCHEMA, schema_version=1, resource_type='android-emulator', resource_id='emulator',
                        defaults=self.normalize({}), graphics_mode=self.config.get('gpu', 'host'), heartbeat_seconds=HEARTBEAT,
                        ttl_seconds=TTL, capabilities=['resource-observe-v1'],
                        maintenance=in_maintenance(self.sdk_lock), slots=[self.public(s) for s in self.slots])
            try:
                capacity = self.runtime.memory_capacity()
                capacity['pending_bytes'] = sum(self.runtime.budget(s['request']) for s in self.slots
                                                if 'request' in s and s['state'] != 'held' and 'ready_at' not in s)
                capacity['admission_headroom_bytes'] = max(0, capacity['available_bytes']
                                                          - MEMORY_RESERVE - capacity['pending_bytes'])
                result['memory'] = capacity
            except PoolError as exc:
                result['memory_error'] = exc.code
            try:
                result['broker_memory'] = self.runtime.broker_memory()
            except PoolError as exc:
                result['broker_memory_error'] = exc.code
            return result

    def catalog(self):
        images = []
        for variant in sorted(VARIANTS):
            packages = self.images.packages(variant)
            for api, version in VERSIONS.items():
                package = f'system-images;android-{api};{variant};x86_64'
                if package in packages:
                    image = self.images.resolve(dict(api=api, variant=variant, abi='x86_64'))
                    images.append(dict(api=api, android_version=version, variant=variant, abi='x86_64',
                                       revision=image['revision'], cached=self.images.cached(image)))
        return dict(defaults=self.normalize({}), devices=list(PRESETS), images=images)

    @staticmethod
    def digest(token):
        require(isinstance(token, str) and re.fullmatch('[a-f0-9]{64}', token), 'credential', 'invalid lease credential')
        return hashlib.sha256(token.encode()).hexdigest()

    def find(self, digest):
        for slot in self.slots:
            if secrets.compare_digest(slot.get('credential', ''), digest):
                return slot
        raise PoolError('stale', 'lease is expired, released or unknown')

    def boot_failure(self, digest):
        failure = self.boot_failures.get(digest)
        if failure is not None:
            expires, message = failure
            if self.clock() < expires:
                return message
        return None

    def reserve(self, request, token, owner):
        request = self.normalize(request)
        digest = self.digest(token)
        require(isinstance(owner, dict) and set(owner) == {'yard', 'project', 'run', 'purpose'},
                'owner', 'owner requires yard, project, run and purpose')
        require(all(isinstance(v, str) and re.fullmatch(r'[\w .:/-]{1,100}', v, re.ASCII)
                    for v in owner.values()), 'owner', 'invalid owner attribution')
        # First, so that a waiting client is told to retry also while the service stops for its restart.
        require_no_maintenance(self.sdk_lock, ', or request a slot with --wait SECONDS')
        with self.lock:
            require(not self.closed, 'unavailable', 'Android pool is stopping')
            require(any(s['state'] != 'quarantined' for s in self.slots),
                    'unavailable', 'all Android emulator slots are quarantined')
            require(any(s['state'] == 'available' and s['slot_id'] not in self.workers for s in self.slots),
                    'busy', 'all Android emulator slots are occupied')
        # Resolve outside the state lock; no image is removed/downloaded before reservation pins it.
        image = self.images.resolve(request)
        with self.lock:
            self.cancelled = {key: expiry for key, expiry in self.cancelled.items() if expiry > self.clock()}
            require(digest not in self.cancelled, 'cancelled', 'allocation was cancelled before reservation')
            require(not self.closed, 'unavailable', 'Android pool is stopping')
            require(self.boot_failure(digest) is None and not any(s.get('credential') == digest for s in self.slots),
                    'credential', 'credential already used')
            slot = next((s for s in self.slots if s['state'] == 'available' and s['slot_id'] not in self.workers), None)
            require(any(s['state'] != 'quarantined' for s in self.slots),
                    'unavailable', 'all Android emulator slots are quarantined')
            require(slot is not None, 'busy', 'all Android emulator slots are occupied')
            self.runtime.preflight(request, [s for s in self.slots if 'request' in s], slot)
            sdk_lock = lock_sdk(self.sdk_lock, fcntl.LOCK_SH, 'Android SDK maintenance is in progress')
            self.sdk_locks[slot['slot_id']] = sdk_lock
            slot.update(state='provisioning', generation=slot['generation'] + 1,
                        credential=digest, observer=self.digest(self.observer_capability(token)), request=request, image=image, owner=owner,
                        acquired_at=self.clock(), last_heartbeat_at=self.clock(), expires_at=self.clock() + TTL)
            slot.pop('failure', None)
            slot.pop('failure_message', None)
            self.save()
            self.record_observation(slot, 'acquired')
            cancel = self.cancel[slot['slot_id']] = threading.Event()
            worker = threading.Thread(target=self.provision, args=(slot, cancel), daemon=True)
            self.workers[slot['slot_id']] = worker
            worker.start()
            return self.public(slot)

    def provision(self, slot, cancel):
        try:
            image = self.images.ensure(slot['image'], cancel)
            with self.lock:
                require(not cancel.is_set(), 'cancelled', 'allocation cancelled')
                self.runtime.check_capacity(slot['request'], [s for s in self.slots if 'request' in s and s is not slot])
            self.runtime.start(slot, image, cancel)
            with self.lock:
                require(slot['state'] == 'provisioning' and not cancel.is_set(), 'cancelled', 'allocation cancelled')
                slot.update(state='held', ready_at=self.clock())
                self.save()
                self.record_observation(slot, 'baseline')
        except Exception as exc:
            report_failure(exc)
            with self.lock:
                slot['failure'] = exc.code if isinstance(exc, PoolError) else 'provisioning_failed'
                slot['failure_message'] = str(exc) if isinstance(exc, PoolError) else 'Android provisioning failed'
                if slot['state'] != 'draining':
                    slot['state'] = 'draining'
                    self.save()
            self.finish_stop(slot)
        finally:
            with self.lock:
                if self.workers.get(slot['slot_id']) is threading.current_thread():
                    self.workers.pop(slot['slot_id'], None)
                self.changed.notify_all()

    def allocation(self, token, renew=False):
        with self.lock:
            digest = self.digest(token)
            if (message := self.boot_failure(digest)) is not None:
                raise PoolError('boot_timeout', message)
            slot = self.find(digest)
            if slot['state'] in ('draining', 'available') and slot.get('failure'):
                message = slot.get('failure_message', 'Android provisioning failed')
                if slot['state'] == 'available':
                    message += '; runtime was stopped'
                raise PoolError(slot['failure'], message)
            require(slot['state'] in ('provisioning', 'held') and self.clock() < slot['expires_at'],
                    'stale', 'lease is no longer active')
            if renew:
                slot.update(last_heartbeat_at=self.clock(), expires_at=self.clock() + TTL)
                self.save()
            result = self.public(slot)
            if slot['state'] == 'held':
                result.update(android_serial='emulator-5554', image_revision=slot['image']['revision'])
            return result

    def fence(self, slot):
        event = self.cancel.get(slot['slot_id'])
        if event:
            event.set()
        for connection, process in self.connections.get(slot['slot_id'], {}).copy().items():
            with contextlib.suppress(OSError):
                connection.shutdown(socket.SHUT_RDWR)
            with contextlib.suppress(ProcessLookupError):
                process.terminate()
            try:
                process.wait(timeout=3)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait(timeout=3)
        slot['state'] = 'draining'
        self.save()
        self.record_observation(slot, 'draining')

    def finish_stop(self, slot):
        try:
            self.record_observation(slot, 'pre_stop')
            self.runtime.stop(slot)
            with self.lock:
                stopped = dict(slot, state='available')
                self.record_observation(stopped, 'stopped')
                if slot.get('failure') == 'boot_timeout':
                    # A new reservation can reuse the slot before the client polls.
                    message = slot.pop('failure_message', 'Android boot timed out') + '; runtime was stopped'
                    self.boot_failures[slot['credential']] = self.clock() + TTL, message
                    del slot['failure']
                # Keep last credential hash solely for idempotent release until next allocation.
                for key in list(slot):
                    if key not in ('slot_id', 'generation', 'credential', 'failure', 'failure_message'):
                        del slot[key]
                slot['state'] = 'available'
                self.save()
                sdk_lock = self.sdk_locks.pop(slot['slot_id'], None)
                if sdk_lock:
                    sdk_lock.close()
        except Exception:
            with self.lock:
                slot.update(state='quarantined', failure='stop_unconfirmed')
                self.save()
                self.record_observation(slot, 'quarantined')

    def stop_slot(self, slot, expected_generation=None):
        with self.lock:
            if expected_generation is not None and slot['generation'] != expected_generation:
                return
            if slot['state'] == 'available':
                return
            generation = slot['generation']
            self.fence(slot)
            worker = self.workers.get(slot['slot_id'])
        if worker:
            worker.join(timeout=360)
            require(not worker.is_alive(), 'quarantined', 'provisioning cancellation is still draining')
        with self.lock:
            # Another release can finish before this waiter returns. Never stop its successor.
            if slot['generation'] != generation:
                return
            if slot['state'] != 'available':
                self.finish_stop(slot)
            require(slot['state'] == 'available', 'quarantined', 'runtime stop is unconfirmed; slot quarantined')

    def release(self, token):
        with self.lock:
            digest = self.digest(token)
            try:
                slot = self.find(digest)
            except PoolError as exc:
                if exc.code == 'stale':
                    # A cancellation can overtake a reserve while it resolves repository metadata.
                    self.cancelled[digest] = self.clock() + TTL
                    return dict(released=True)
                raise
            generation = slot['generation']
        self.stop_slot(slot, generation)
        return dict(released=True)

    def prepare(self, request):
        require(isinstance(request, dict) and set(request) <= {'api', 'variant', 'abi'},
                'request', 'cache preparation accepts only api, variant and abi')
        request = self.normalize(request)
        with self.lock:
            require(not self.closed and not self.prepare_cancel.is_set(), 'unavailable', 'Android pool is stopping')
            require(all(slot['state'] == 'available' for slot in self.slots), 'busy',
                    'Android cache preparation requires every slot to be idle')
            sdk_lock = lock_sdk(self.sdk_lock, fcntl.LOCK_EX, 'Android SDK is in use by an emulator lease')
        try:
            image = self.images.resolve(request)
            self.images.ensure(image, self.prepare_cancel)
            return dict(api=request['api'], variant=request['variant'], abi=request['abi'], revision=image['revision'],
                        cached=True)
        finally:
            sdk_lock.close()

    def sdk_install(self, packages):
        with self.lock:
            require(not self.closed and not self.prepare_cancel.is_set(), 'unavailable', 'Android pool is stopping')
        # A disconnected client does not cancel bounded installation; pool shutdown does.
        return self.sdk_packages.install(packages, self.prepare_cancel)

    def sdk_list(self):
        return self.sdk_packages.list()

    def reap(self, recovery=False):
        with self.lock:
            now = self.clock()
            self.boot_failures = {digest: failure for digest, failure in self.boot_failures.items() if failure[0] > now}
            victims = [(s, s['generation']) for s in self.slots if s['state'] != 'available'
                       and (recovery or s.get('expires_at', 0) <= now)]
            for slot, _ in victims:
                self.fence(slot)
        for slot, generation in victims:
            with self.lock:
                if slot['generation'] != generation or slot['state'] == 'available':
                    continue
                if slot['slot_id'] in self.workers:
                    continue  # The cancelled worker owns its in-flight launch and stop.
                self.finish_stop(slot)

    def drain(self):
        with self.lock:
            self.closed = True
            slots = list(self.slots)
        try:
            for slot in slots:
                self.stop_slot(slot)
        finally:
            with self.lock:
                self.closed = False

    def shutdown(self):
        with self.lock:
            self.closed = True
            self.prepare_cancel.set()
        for slot in list(self.slots):
            with contextlib.suppress(PoolError):
                self.stop_slot(slot)

    def prune(self, dry_run):
        # Never wait for a download while holding the pool lock: renewals must stay responsive.
        if not self.images.lock.acquire(blocking=False):
            return dict(dry_run=dry_run, candidates=[], removed=[], skipped=['image cache busy'], bytes=0)
        try:
            # ponytail: pool-wide pin/prune transaction; shard only if measured contention matters.
            with self.lock:
                pins = {s['image']['key'] for s in self.slots if 'image' in s}
                return self.images.prune(pins, dry_run)
        finally:
            self.images.lock.release()

    def tunnel(self, token, connection):
        with self.lock:
            slot = self.find(self.digest(token))
            require(slot['state'] == 'held' and self.clock() < slot['expires_at'], 'stale', 'lease is no longer active')
            process = self.runtime.connect(slot)
            connections = self.connections.setdefault(slot['slot_id'], {})
            connections[connection] = process
        try:
            relay(connection, process)
        finally:
            with self.lock:
                connections.pop(connection, None)


def relay(connection, process):
    def upstream():
        try:
            while data := connection.recv(65536):
                process.stdin.write(data)
                process.stdin.flush()
        except (OSError, ValueError):
            pass
        finally:
            with contextlib.suppress(OSError):
                process.stdin.close()
    thread = threading.Thread(target=upstream, daemon=True)
    thread.start()
    try:
        # Include the initial acknowledgement in the same transport teardown.
        connection.sendall(b'{"ok":true}\n')
        while data := os.read(process.stdout.fileno(), 65536):
            connection.sendall(data)
    except OSError:
        pass
    finally:
        with contextlib.suppress(OSError):
            connection.shutdown(socket.SHUT_RDWR)
        process.terminate()
        try:
            process.wait(timeout=3)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait()
        thread.join(timeout=3)
        process.stdout.close()


class Server(socketserver.ThreadingUnixStreamServer):
    daemon_threads = True
    block_on_close = False


class Handler(socketserver.StreamRequestHandler):
    def handle(self):
        self.connection.settimeout(30)
        try:
            raw = self.rfile.readline(16385)
            require(len(raw) <= 16384 and raw.endswith(b'\n'), 'request', 'invalid request size')
            request = json.loads(raw)
            operation = request.get('operation')
            pool = self.server.pool
            if operation == 'tunnel':
                self.connection.settimeout(None)
                pool.tunnel(request.get('token'), self.connection)
                return
            if operation == 'observe-v1':
                require(set(request) <= {'operation', 'capability', 'cursor', 'count'}, 'request', 'invalid observer request')
                result = pool.observe(request.get('capability'), request.get('cursor', '-'), request.get('count', 100))
            elif operation == 'status':
                result = pool.status()
            elif operation == 'catalog':
                result = pool.catalog()
            elif operation == 'reserve':
                result = pool.reserve(request.get('request', {}), request.get('token'), request.get('owner'))
            elif operation in ('allocation', 'renew'):
                result = pool.allocation(request.get('token'), operation == 'renew')
            elif operation == 'release':
                result = pool.release(request.get('token'))
            elif operation == 'prune':
                require(type(request.get('dry_run')) is bool, 'request', 'dry_run must be boolean')
                result = pool.prune(request['dry_run'])
            elif operation == 'prepare':
                result = pool.prepare(request.get('request', {}))
            elif operation == 'sdk-install':
                require(set(request) <= {'operation', 'packages'}, 'request', 'invalid SDK install request')
                result = pool.sdk_install(request.get('packages'))
            elif operation == 'sdk-list':
                result = pool.sdk_list()
            elif operation in ('revoke', 'drain'):
                _, uid, _ = struct.unpack('3i', self.connection.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
                require(getattr(self.server, 'admin', False) and uid == 0, 'permission', 'operator authority required')
                if operation == 'drain':
                    pool.drain()
                else:
                    with pool.lock:
                        slots = [s for s in pool.slots if s['slot_id'] == request.get('slot')]
                        require(len(slots) == 1, 'request', 'unknown slot')
                    pool.stop_slot(slots[0])
                result = dict(stopped=True)
            else:
                raise PoolError('request', 'unknown Android pool operation')
            payload = dict(ok=True, result=result)
        except PoolError as exc:
            payload = dict(ok=False, error=exc.code, message=str(exc))
        except Exception as exc:
            report_failure(exc)
            payload = dict(ok=False, error='unavailable', message='Android pool operation failed')
        with contextlib.suppress(OSError):
            self.wfile.write(json.dumps(payload).encode() + b'\n')


def serve():
    require(os.getuid() == 0, 'permission', 'pool owner requires root')
    config = json.loads(Path('/etc/subyard-android.json').read_text())
    root = Path(config['state_root'])
    root.mkdir(mode=0o711, parents=True, exist_ok=True)
    os.chmod(root, 0o711)
    lock = open(root / 'owner.lock', 'a')
    os.chmod(root / 'owner.lock', 0o600)
    fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
    public = Path(config['public_root'])
    public.mkdir(mode=0o755, parents=True, exist_ok=True)
    address = public / 'control.sock'
    if address.exists():
        require(stat.S_ISSOCK(address.lstat().st_mode), 'ownership', 'pool socket path is occupied')
        address.unlink()
    pool = Pool(config)
    # A broker restart revokes old capabilities and cleans every recorded runtime before serving.
    pool.reap(recovery=True)
    pool.runtime.recover(pool.slots)
    pool.runtime.broker_memory()
    server = Server(str(address), Handler)
    server.pool = pool
    os.chmod(address, 0o666)
    admin_path = root / 'admin.sock'
    admin_path.unlink(missing_ok=True)
    admin_server = Server(str(admin_path), Handler)
    admin_server.pool, admin_server.admin = pool, True
    os.chmod(admin_path, 0o600)
    threading.Thread(target=admin_server.serve_forever, daemon=True).start()
    stopping = threading.Event()
    def stop(_signum, _frame):
        stopping.set()
        pool.prepare_cancel.set()
    signal.signal(signal.SIGTERM, stop)
    signal.signal(signal.SIGINT, stop)
    server.timeout = 1
    try:
        last = 0
        while not stopping.is_set():
            server.handle_request()
            if time.monotonic() - last >= 5:
                pool.reap()
                last = time.monotonic()
    finally:
        pool.shutdown()
        server.server_close()
        admin_server.shutdown()
        admin_server.server_close()
        admin_path.unlink(missing_ok=True)
        address.unlink(missing_ok=True)
        lock.close()


if __name__ == '__main__':
    try:
        serve()
    except (PoolError, OSError, ValueError):
        # Never emit state/credentials or subprocess arguments to the system journal.
        raise SystemExit('Android pool startup failed; check profile convergence and owned runtime state')
