"""Stop what the removed OpenClaw profile left running in a guest.

The staging gateway and QA broker containers restart with the yard, poll bots
and hold ports, and no Subyard command manages them any more, so they are
stopped; a container stopped this way stays stopped when Docker starts again.
Containers, bot credentials and test data belong to the operator: the cleanup
names them and deletes nothing.

Usage: python3 - assess YARD_USER | apply YARD_USER running. assess prints
"running" and exits 10 while a container runs, and prints "left container NAME",
"left data PATH" and "left service rootless-docker" for what stays. apply stops
the containers and exits 1 when one still runs; the next update retries.
"""
import os
import pwd
import re
import shutil
import subprocess
import sys

ROOT = os.environ.get('SUBYARD_GUEST_TEST_ROOT', '')
DATA = ('/srv/staging', '/srv/qa-pool', '/srv/env-secrets/qa-pool')
SECRETS = '/srv/env-secrets'
GUIDE = '/etc/subyard/openclaw-l1.md'
LABELS = ('subyard.staging=1', 'subyard.qa-broker=1')
NAME = re.compile(r'[A-Za-z0-9][A-Za-z0-9._-]*')
PENDING = 10


class DockerDown(Exception):
    pass


def docker(*arguments, timeout=60):
    result = subprocess.run(['docker', *arguments], capture_output=True, text=True, timeout=timeout, check=False)
    if result.returncode:
        raise RuntimeError('docker ' + arguments[0] + ' failed')
    return result.stdout.split()


def containers(*options):
    if shutil.which('docker') is None:
        return []
    try:
        docker('info', '--format', '{{.ID}}')
    except (RuntimeError, subprocess.TimeoutExpired):
        # A CLI whose daemon does not answer cannot prove that nothing runs.
        raise DockerDown from None
    return sorted({name for label in LABELS
                   for name in docker('ps', *options, '--filter', 'label=' + label, '--format', '{{.Names}}')})


def data():
    found = [path for path in DATA if os.path.lexists(ROOT + path)]
    # A project named staging-NAME keeps a profile.env in the same place.
    if os.path.isdir(ROOT + SECRETS):
        found += [SECRETS + '/' + name for name in sorted(os.listdir(ROOT + SECRETS))
                  if name.startswith('staging-') and NAME.fullmatch(name)
                  and os.path.lexists(ROOT + SECRETS + '/' + name + '/staging.env')]
    return found


def rootless_docker(user):
    if not os.path.lexists(ROOT + GUIDE):
        return False
    try:
        home = ROOT + '/home/' + user if ROOT else pwd.getpwnam(user).pw_dir
    except KeyError:
        return False
    return os.path.lexists(home + '/.config/systemd/user/docker.service')


def assess(user):
    paths = data()
    # Both services keep their state in these directories: without them none ran here.
    running = containers() if paths else []
    if running:
        print('running')
    for name in containers('-a') if paths else []:
        print('left container ' + name)
    for path in paths:
        print('left data ' + path)
    if rootless_docker(user):
        print('left service rootless-docker')
    return PENDING if running else 0


def apply():
    for name in containers():
        try:
            docker('stop', name, timeout=120)
        except (RuntimeError, subprocess.TimeoutExpired) as error:
            print('openclaw-guest-cleanup: cannot stop ' + name + ': ' + str(error), file=sys.stderr)
    return 1 if containers() else 0


def main():
    if not (len(sys.argv) == 3 and sys.argv[1] == 'assess' or len(sys.argv) == 4 and sys.argv[1] == 'apply'):
        print('openclaw-guest-cleanup: expected assess USER or apply USER GROUPS', file=sys.stderr)
        return 2
    try:
        if sys.argv[1] == 'assess':
            return assess(sys.argv[2])
        return apply() if 'running' in sys.argv[3].split(',') else 0
    except DockerDown:
        print('openclaw-guest-cleanup: the Docker daemon does not answer', file=sys.stderr)
        return 3
    except (RuntimeError, subprocess.TimeoutExpired) as error:
        print('openclaw-guest-cleanup: ' + str(error), file=sys.stderr)
        return 1


sys.exit(main())
