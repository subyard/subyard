"""Remove what the removed OpenLIT profile (v0.19.0-v0.29.0) left in a guest.

Subyard no longer manages OpenLIT, so everything in its namespace goes: the
subyard-openlit compose projects with their networks and volumes, state
directories and units.
Shared images go only while no container uses them, and agent settings change
only where an exporter points to the removed local collector. Every step is
idempotent; an interrupted cleanup resumes by running it again as guest root.

Usage: python3 - assess YARD_USER | apply YARD_USER GROUP,GROUP. assess prints one
pending group per line, "kept AGENT KEY" for a recorded setting someone changed and
"refused AGENT" for a linked agent directory, and exits 10 while work remains.
apply removes only the approved groups and prints the groups left outside them.
apply exits 1 when any removal failed; the next update retries.
"""
import json
import os
import pwd
import shutil
import subprocess
import sys
import tomllib
from urllib.parse import urlsplit

import tomli_w

ROOT = os.environ.get('SUBYARD_GUEST_TEST_ROOT', '')
DIRECTORIES = ['/var/lib/subyard/openlit', '/var/lib/subyard/openlit-traces-workaround']
LEDGER = ROOT + '/var/lib/subyard/openlit/native.json'
UNITS = ROOT + '/etc/systemd/system'
PROJECTS = ('subyard-openlit', 'subyard-openlit-traces-workaround')
VOLUMES = tuple(project + '_' for project in PROJECTS)
IMAGES = ('ghcr.io/openlit/openlit', 'clickhouse/clickhouse-server', 'otel/opentelemetry-collector-contrib')
COLLECTOR = {('127.0.0.1', 4318), ('127.0.0.1', 4319), ('localhost', 4318), ('localhost', 4319)}
AGENTS = {'claude': ('.claude/settings.json', 'env'), 'codex': ('.codex/config.toml', 'otel')}
PENDING = 10
failures = []
kept = set()
refused = set()
ledger_home = None


class DockerDown(Exception):
    pass


def docker(*arguments):
    result = subprocess.run(['docker', *arguments], capture_output=True, text=True, timeout=60, check=False)
    if result.returncode:
        raise RuntimeError('docker ' + ' '.join(arguments[:2]) + ' failed')
    return result.stdout.split()


def has_docker():
    if shutil.which('docker') is None:
        return False
    try:
        docker('info', '--format', '{{.ID}}')
    except (RuntimeError, subprocess.TimeoutExpired):
        # A CLI whose daemon does not answer cannot prove that nothing is left.
        raise DockerDown from None
    return True


def containers():
    return [item for project in PROJECTS for item in docker('ps', '-aq', '--filter', 'label=com.docker.compose.project=' + project)]


def networks():
    return [item for project in PROJECTS for item in docker('network', 'ls', '-q', '--filter', 'label=com.docker.compose.project=' + project)]


def images():
    """Image references of the recipes' repositories that only our containers use."""
    ours = set(containers())
    unused = []
    # Docker fills in the digest of an untagged image only with --digests.
    rows = docker('image', 'ls', '--digests', '--no-trunc', '--format', '{{.Repository}}|{{.Tag}}|{{.Digest}}|{{.ID}}')
    for row in rows:
        repository, tag, digest, identity = row.split('|')
        if repository not in IMAGES or set(docker('ps', '-aq', '--filter', 'ancestor=' + identity)) - ours:
            continue
        if tag != '<none>':
            unused.append(repository + ':' + tag)
        else:
            unused.append(repository + '@' + digest if digest != '<none>' else identity)
    return unused


def volumes():
    return [name for name in docker('volume', 'ls', '-q') if name.startswith(VOLUMES)]


def directories():
    return [path for path in DIRECTORIES if os.path.lexists(ROOT + path)]


def units():
    if not os.path.isdir(UNITS):
        return []
    return sorted(name for name in os.listdir(UNITS) if name.startswith('subyard-openlit') and name.endswith(('.service', '.timer')))


def user_home(user):
    """The yard user's home, the one the ledger describes."""
    if ROOT:
        return ROOT + '/home/' + user
    try:
        return pwd.getpwnam(user).pw_dir
    except KeyError:
        return None


def homes():
    if ROOT:
        return [ROOT + home for home in os.environ.get('SUBYARD_GUEST_TEST_HOMES', '').split(':') if home]
    return sorted({entry.pw_dir for entry in pwd.getpwall() if 1000 <= entry.pw_uid < 60000 and os.path.isdir(entry.pw_dir)})


def collector_endpoint(value):
    """Whether a setting sends telemetry to the removed local collector."""
    if isinstance(value, dict):
        return any(collector_endpoint(item) for item in value.values())
    if not isinstance(value, str) or '://' not in value:
        return False
    try:
        address = urlsplit(value)
        return (address.hostname, address.port) in COLLECTOR
    except ValueError:
        return False


def ledger():
    try:
        with open(LEDGER, encoding='utf-8') as source:
            value = json.load(source)
    except (OSError, ValueError):
        return {}
    agents = value.get('agents') if isinstance(value, dict) else None
    return agents if isinstance(agents, dict) else {}


def restore(group, key, record):
    if record.get('present') and not collector_endpoint(record.get('value')):
        group[key] = record['value']
    else:
        del group[key]


def settings(apply, recorded):
    """Restore settings the profile recorded as its own while they still hold
    its value, and drop other exporters that point to the removed collector.
    A recorded setting someone changed since stays and is reported as kept."""
    changed = False
    for home in homes():
        for agent, (relative, section) in AGENTS.items():
            path = os.path.join(home, relative)
            if any(os.path.islink(os.path.join(home, *relative.split('/')[:depth])) for depth in range(3)):
                # Like the profile itself, never follow a linked home or agent directory.
                refused.add(agent)
                continue
            if not os.path.isfile(path):
                continue
            with open(path, 'rb') as source:
                original = source.read()
            try:
                document = tomllib.loads(original.decode()) if agent == 'codex' else json.loads(original)
            except ValueError:
                continue
            group = document.get(section) if isinstance(document, dict) else None
            if not isinstance(group, dict):
                continue
            # The ledger described the yard user's home only.
            owned = recorded.get(agent) if home == ledger_home and isinstance(recorded.get(agent), dict) else {}
            edited = False
            for key in list(group):
                record = owned.get(key) if isinstance(owned.get(key), dict) else None
                if record is None:
                    if collector_endpoint(group[key]):
                        restore(group, key, {})
                        edited = True
                elif group[key] in [record.get('managed'), *(record.get('previous') or [])]:
                    restore(group, key, record)
                    edited = True
                elif not record.get('present') or group[key] != record.get('value'):
                    kept.add(agent + ' ' + key)
            if not edited:
                continue
            changed = True
            if not apply:
                continue
            if not group:
                del document[section]
            content = tomli_w.dumps(document).encode() if agent == 'codex' else (json.dumps(document, indent=2) + '\n').encode()
            replace(path, original, content)
    return changed


def replace(path, original, content):
    info = os.lstat(path)
    staging = path + '.subyard-openlit-cleanup'
    try:
        with open(staging, 'xb') as target:
            target.write(content)
            os.fchown(target.fileno(), info.st_uid, info.st_gid)
            os.fchmod(target.fileno(), info.st_mode & 0o7777)
        with open(path, 'rb') as current:
            if current.read() != original:
                raise RuntimeError('changed while cleaning')
        os.replace(staging, path)
    except (OSError, RuntimeError) as error:
        failures.append('agent settings in ' + path + ': ' + str(error))
    finally:
        if os.path.lexists(staging):
            os.unlink(staging)


def attempt(description, action, *arguments):
    try:
        action(*arguments)
    except (OSError, RuntimeError, subprocess.TimeoutExpired) as error:
        failures.append(description + ': ' + str(error))


def found():
    """The groups with something left, in plan order."""
    groups = []
    if has_docker():
        for group, items in (('containers', containers()), ('networks', networks()), ('volumes', volumes()), ('images', images())):
            if items:
                groups.append(group)
    for group, items in (('directories', directories()), ('units', units()), ('agent-settings', settings(False, ledger()))):
        if items:
            groups.append(group)
    return groups


def assess():
    pending = found()
    print('\n'.join(pending + ['kept ' + item for item in sorted(kept)] + ['refused ' + item for item in sorted(refused)]))
    return PENDING if pending else 0


def apply(approved):
    """Remove only the approved groups and report what is left outside them."""
    present = has_docker()
    if 'agent-settings' in approved:
        # Settings restore from the ledger before its directory goes.
        settings(True, ledger())
    if 'units' in approved:
        for name in units():
            subprocess.run(['systemctl', 'disable', '--now', name], capture_output=True, timeout=60, check=False)
    if present:
        if 'containers' in approved:
            for identity in containers():
                attempt('container ' + identity, docker, 'rm', '-f', identity)
        if 'networks' in approved:
            for identity in networks():
                attempt('network ' + identity, docker, 'network', 'rm', identity)
        if 'volumes' in approved:
            for name in volumes():
                attempt('volume ' + name, docker, 'volume', 'rm', name)
        if 'images' in approved:
            for reference in images():
                attempt('image ' + reference, docker, 'image', 'rm', reference)
    if 'units' in approved:
        removed = units()
        for name in removed:
            attempt('unit ' + name, os.unlink, os.path.join(UNITS, name))
        if removed:
            subprocess.run(['systemctl', 'daemon-reload'], capture_output=True, timeout=60, check=False)
    kept.clear()
    refused.clear()
    left = [group for group in found() if group not in approved]
    # The state directory holds the ledger that settings left for later still need.
    if 'directories' in approved and not failures and 'agent-settings' not in left:
        for path in directories():
            attempt('directory ' + path, remove, ROOT + path)
    if 'directories' in approved and directories() and not failures:
        left.append('directories')  # Kept for the settings left for later.
    for failure in failures:
        print('openlit-guest-cleanup: cannot remove ' + failure, file=sys.stderr)
    print('\n'.join(left))
    return 1 if failures else 0


def remove(path):
    if os.path.islink(path) or not os.path.isdir(path):
        os.unlink(path)
    else:
        shutil.rmtree(path)


def main():
    global ledger_home
    action, user, approved = (sys.argv[1:] + ['', '', ''])[:3]
    if not (action == 'assess' and len(sys.argv) == 3 or action == 'apply' and len(sys.argv) == 4):
        print('openlit-guest-cleanup: expected assess USER or apply USER GROUPS', file=sys.stderr)
        return 2
    ledger_home = user_home(user)
    try:
        return assess() if action == 'assess' else apply(set(approved.split(',')) - {''})
    except DockerDown:
        print('openlit-guest-cleanup: the Docker daemon does not answer', file=sys.stderr)
        return 3
    except (RuntimeError, subprocess.TimeoutExpired) as error:
        print('openlit-guest-cleanup: ' + str(error), file=sys.stderr)
        return 1


sys.exit(main())
