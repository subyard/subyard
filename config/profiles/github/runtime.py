#!/usr/bin/env python3
"""Bind repeatable activation to public runtime inputs and installed identities."""
import hashlib
import json
import os
from pathlib import Path
import pwd
import re
import runpy
import shutil
import signal
import subprocess
import sys
import time


SOURCE = Path(__file__).resolve().parent
OWNER_BARRIER = SOURCE.parents[2]/'scripts/lib/native-owner-barrier.py'
OWNER_TIMEOUT = 90
OWNER_CANCEL_SECONDS = 2
CHECK_REASONS = {'boot-link-missing', 'boot-link-target-mismatch', 'unit-fragment-mismatch',
                 'boot-dependency-unloaded', 'unit-inactive', 'transport-unavailable'}


def apply_owner(environment):
    """Keep the ordinary owner and its foreground children inside one lifetime.

    Its own process group stays in the operator's session: sudo authorization
    may be bound to that terminal, or still has to be asked for there."""
    child = subprocess.Popen([str(SOURCE/'owner.sh'), '--yes'], env=environment,
                             stdout=sys.stderr, process_group=0,
                             pass_fds=runpy.run_path(str(OWNER_BARRIER))['inherited_owner_descriptors']())
    previous = {s: signal.getsignal(s) for s in (signal.SIGINT, signal.SIGTERM)}
    def cancel(signum, frame):
        raise SystemExit(128+signum)
    for s in previous:
        signal.signal(s, cancel)
    try:
        # Keep the leader unreaped until its group is drained, including a
        # child that outlives an already exited owner shell.
        deadline = time.monotonic()+OWNER_TIMEOUT
        while True:
            result = os.waitid(os.P_PID, child.pid, os.WEXITED|os.WNOHANG|os.WNOWAIT)
            if result:
                status = result.si_status if result.si_code == os.CLD_EXITED else -result.si_status
                if status:
                    raise subprocess.CalledProcessError(status, child.args)
                return
            if time.monotonic() >= deadline:
                raise subprocess.TimeoutExpired(child.args, OWNER_TIMEOUT)
            time.sleep(min(0.05, max(0, deadline-time.monotonic())))
    finally:
        for s in previous:
            signal.signal(s, signal.SIG_IGN)
        try:
            try:
                os.killpg(child.pid, signal.SIGTERM)
            except ProcessLookupError:
                pass
            # Allow normal traps to finish before terminating surviving children.
            deadline = time.monotonic()+OWNER_CANCEL_SECONDS
            while time.monotonic() < deadline:
                time.sleep(min(0.05, max(0, deadline-time.monotonic())))
            try:
                os.killpg(child.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            child.wait(timeout=1)
        finally:
            for s, handler in previous.items():
                signal.signal(s, handler)


def digest(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True, separators=(',', ':')).encode()).hexdigest()


def metadata(path):
    try:
        info = path.lstat()
        return [info.st_dev, info.st_ino, info.st_uid, info.st_gid, info.st_mode,
                info.st_size, info.st_mtime_ns, info.st_ctime_ns]
    except FileNotFoundError:
        return None


def run_probe(command, **options):
    """A slow probe is unavailable like a failed one, not an observation failure."""
    try:
        return subprocess.run(command, capture_output=True, **options)
    except subprocess.TimeoutExpired:
        return subprocess.CompletedProcess(command, 124, b'', b'')


class Refusal(ValueError):
    """A refusal whose diagnostic names the cause and the next step."""


def native_engine(selected):
    """The broker executable the selected owner installs, or None when unselected.

    A symlinked candidate is unsafe whether or not the profile is selected."""
    packaged = SOURCE/'bin/broker'
    built = SOURCE.parents[2]/'.build/profiles/github/bin/broker'
    unsafe = [str(candidate) for candidate in (packaged, built) if candidate.is_symlink()]
    if unsafe:
        raise Refusal('unsafe native GitHub runtime source: symlinked broker ' + ', '.join(unsafe))
    if not selected:
        return None
    # Same executable choice as owner.sh, which installs it.
    for candidate in (packaged, built):
        if candidate.is_file() and os.access(candidate, os.X_OK):
            return candidate
    raise Refusal('native GitHub broker engine is missing: selected profile github needs '
                  f'{packaged} or {built}; build it with make build')


def root_command(manager_environment):
    """The host command owner.sh apply runs through host_sudo, or None.

    Mirrors owner.sh: lingering first, then a stopped user manager."""
    if os.geteuid() == 0:
        return None
    operator = os.environ.get('SUBYARD_USER') or pwd.getpwuid(os.getuid()).pw_name
    if not re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9._-]{0,31}', operator):
        return None
    # A probe that is missing or slow names no root step; apply keeps its own.
    try:
        linger = run_probe(['loginctl', 'show-user', operator, '-p', 'Linger', '--value'], timeout=3)
        if linger.returncode == 124:
            return None
        if linger.stdout.strip() != b'yes':
            return f'loginctl enable-linger {operator}'
        uid = pwd.getpwnam(operator).pw_uid
        if uid != os.getuid():
            return None
        manager = run_probe(['systemctl', '--user', 'show-environment'], env=manager_environment, timeout=3)
    except (OSError, KeyError):
        return None
    if manager.returncode not in (0, 124):
        return f'systemctl start user@{uid}.service'
    return None


def observe():
    yard = os.environ.get('SUBYARD_YARD') or 'default'
    if not re.fullmatch('[a-zA-Z0-9_-]+', yard):
        raise ValueError('invalid GitHub runtime yard')
    descriptor = json.loads((SOURCE/'profile.json').read_text())
    selected = ('github' in os.environ['ENVIRONMENT_PROFILES'].split()
                if 'ENVIRONMENT_PROFILES' in os.environ else yard in descriptor.get('default_yards', []))
    selected = selected and not any(os.environ.get(key) == value
                                   for key, value in descriptor.get('disabled_when', {}).items())
    inputs = {name: hashlib.sha256((SOURCE/name).read_bytes()).hexdigest()
              for name in ('profile.json', 'owner.sh', 'runtime.sh', 'runtime.py', 'provision.sh', 'SKILL.md', 'skills.json', 'bin/subyard-github', 'bin/git-remote-subyard-github', 'git_wiring.py')}
    engine = native_engine(selected)
    # Only a selected profile installs the broker, so only then is it an input.
    # Source runs build no profile natives; an unselected profile needs none.
    if engine is not None:
        inputs['engine'] = hashlib.sha256(engine.read_bytes()).hexdigest()
    inputs['skill_delivery'] = hashlib.sha256((SOURCE.parents[1]/'skills/deliver.py').read_bytes()).hexdigest()
    # These are transport paths and settings; connection contents never enter a fingerprint.
    settings = {key: os.environ.get(key, '') for key in ('SUBYARD_YARD', 'INCUS_PROJECT',
        'YARD_INSTANCE_NAME', 'SUBYARD_HOME', 'SUBYARD_CONFIG_HOME', 'SUBYARD_OPERATOR_HOME',
        'SUBYARD_KEYS_CONSUMER_ROOT', 'SUBYARD_USER', 'DEV_USER', 'SSH_PORT', 'GITHUB_GIT_MODE')}
    desired = digest({'schema': 1, 'selected': selected, 'inputs': inputs, 'settings': settings})
    state = Path(os.environ['SUBYARD_HOME'])/'github-broker'
    unit = Path(os.environ['SUBYARD_OPERATOR_HOME'])/'.config/systemd/user'/f'subyard-github-{yard}.service'
    boot_link = unit.parent/'default.target.wants'/unit.name
    paths = [state, state/f'{yard}.json', state/f'{yard}-engine', unit.parent, unit, boot_link]
    facts = {'selected': selected}
    reason = None
    environment = dict(os.environ, SUBYARD_PROFILE_SELECTED='1' if selected else '0')
    try:
        result = subprocess.run([str(SOURCE/'owner.sh'), '--check'], env=environment,
                                stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, timeout=15)
        ready = result.returncode == 0
        facts['check_status'] = result.returncode
        if not ready and shutil.which('jq') is None and re.search(rb'[0-9]+ ?: jq ?: ', result.stderr or b''):
            # No broker drift: the apply would stop on the same command.
            sys.stderr.buffer.write(result.stderr)
            raise Refusal('its owner check needs jq on this host')
        if not ready:
            for candidate in CHECK_REASONS:
                if result.stderr == f'subyard-profile-readiness-v1 {candidate}\n'.encode():
                    reason = candidate
                    if reason not in ('unit-inactive', 'transport-unavailable'):
                        facts['check_reason'] = reason
                    break
    except subprocess.TimeoutExpired:
        facts['check_timeout'] = True
        ready = False
    # The selected owner's full check already verifies installed payloads,
    # boot registration and the loaded broker/client handshake. Stopped-profile
    # checks deliberately omit the guest and transport, so retain their probes.
    if selected and ready and environment.get('SUBYARD_PROFILE_STOPPED') != '1':
        return {'state': 'current', 'actual': desired, 'desired': desired}, environment
    facts['paths'] = {str(path): metadata(path) for path in paths}
    facts['ready'] = ready
    guest = ['incus', 'exec', os.environ['YARD_INSTANCE_NAME'], '--project', os.environ['INCUS_PROJECT'], '--']
    probe = r'''home="$(getent passwd "$1" | cut -d: -f6)"
[ -n "$home" ] || exit 2
for path in /usr/local/libexec/subyard/github-client /usr/local/bin/subyard-github /usr/local/bin/git-remote-subyard-github; do
    if [ -e "$path" ] || [ -L "$path" ]; then
        stat -c '%F|%a|%u|%g|%i|%s|%Y|%Z' "$path" && sha256sum "$path" || exit 2
    fi
done
runuser -u "$1" -- /usr/bin/python3 -I -B - "$home" "$2" observe || printf '%s\n' git-wiring-unavailable
'''
    git_mode = (environment.get('GITHUB_GIT_MODE') or 'off') if selected else 'off'
    installed = run_probe(guest + ['sh', '-c', probe, 'subyard', os.environ.get('DEV_USER', 'dev'), git_mode],
                          input=(SOURCE/'git_wiring.py').read_bytes(), timeout=3)
    if installed.returncode == 0 and len(installed.stdout) < 4096:
        facts['guest'] = installed.stdout.decode().splitlines()
    facts['guest_available'] = 'guest' in facts and 'git-wiring-unavailable' not in facts['guest']
    ready = ready and facts['guest_available']
    facts['ready'] = ready
    manager_environment = dict(environment, XDG_RUNTIME_DIR=f'/run/user/{os.getuid()}',
                               DBUS_SESSION_BUS_ADDRESS=f'unix:path=/run/user/{os.getuid()}/bus')
    manager = run_probe(['systemctl', '--user', 'show', unit.name,
                         '--property=ActiveState,UnitFileState,MainPID,LoadState'],
                        env=manager_environment, timeout=3)
    if manager.returncode in (0, 4) and len(manager.stdout) < 4096:
        manager_fields = dict(line.split('=', 1) for line in manager.stdout.decode().splitlines() if '=' in line)
        facts['manager'] = {key: manager_fields[key] for key in ('UnitFileState', 'LoadState') if key in manager_fields}
    else:
        manager_fields = {}
    # The ordinary disabled check proves owned skills, links and socket absent.
    # Also require both copied executables and every host path to be absent, and
    # no loaded service. Probe failure or a remaining guest client is not absence.
    if (not selected and ready and all(metadata(path) is None for path in paths[1:3]+[unit])
            and installed.returncode == 0 and installed.stdout == b''
            and manager_fields.get('LoadState') == 'not-found'
            and manager_fields.get('ActiveState') == 'inactive' and manager_fields.get('MainPID') == '0'):
        return {'state': 'current', 'actual': desired, 'desired': desired,
                'ownership_absent': True}, environment
    # Loaded identity binds stale/partial state before apply. A proven absent
    # installation has no loaded client whose diagnostic would be retained.
    loaded = run_probe(guest + ['timeout', '--kill-after=1', '2', 'runuser', '-u',
                       os.environ.get('DEV_USER', 'dev'), '--', '/usr/local/bin/subyard-github',
                       'status', '--runtime'], timeout=4)
    if loaded.returncode == 0 and len(loaded.stdout) < 4096:
        try:
            identity = json.loads(loaded.stdout)
            if identity.get('protocol') == 1 and all(re.fullmatch('[a-f0-9]{64}', identity.get(key, ''))
                                                    for key in ('broker_sha256', 'client_sha256')):
                # A fleeting handshake with the installed payloads does not
                # change repair authority. A loaded predecessor still does.
                host_engine = paths[2]
                broker = None
                try:
                    if host_engine.is_file() and not host_engine.is_symlink():
                        broker = hashlib.sha256(host_engine.read_bytes()).hexdigest()
                except OSError:
                    ready = facts['ready'] = False
                client = next((line[:64] for line in facts.get('guest', [])
                               if re.fullmatch(r'[a-f0-9]{64}  /usr/local/libexec/subyard/github-client', line)), None)
                mismatches = {key: identity[key] for key, installed_hash in
                              (('broker_sha256', broker), ('client_sha256', client)) if identity[key] != installed_hash}
                if mismatches:
                    facts['loaded'] = mismatches
        except (ValueError, TypeError, AttributeError):
            pass
    observation = {'state': 'current' if ready else 'stale',
                   'actual': desired if ready else digest(facts), 'desired': desired}
    if selected and not ready:
        command = root_command(manager_environment)
        if command:
            observation['root_command'] = command
    if not ready and os.environ.get('SUBYARD_PROFILE_DIAGNOSTICS') == '1':
        diagnostics = [{'parameter': 'github.' + (reason if reason in CHECK_REASONS else 'readiness'),
                        'installed': 'not-ready' if reason in CHECK_REASONS else 'unknown', 'desired': 'ready'}]
        if not facts.get('guest_available', False):
            diagnostics.append({'parameter': 'github.guest', 'installed': 'unknown', 'desired': 'ready'})
        if selected:
            for field, expected in (('ActiveState', 'active'), ('UnitFileState', 'enabled')):
                value = manager_fields.get(field)
                if value != expected:
                    diagnostics.append({'parameter': 'github.service.' + field,
                                        'installed': value if value in ('active', 'inactive', 'enabled', 'disabled', 'failed', 'not-found') else 'unknown',
                                        'desired': expected})
        observation['diagnostics'] = diagnostics
    return observation, environment


def main():
    arguments = sys.argv[1:]
    if (arguments[:1]==['identity-observe'] and len(arguments)==3) or (arguments[:1]==['identity-apply'] and len(arguments)==2):
        import identity
        identity.run(arguments)
        return
    if arguments == ['observe']:
        result, _ = observe()
    elif len(arguments) == 4 and arguments[0] == 'apply':
        if not re.fullmatch('[a-zA-Z0-9_-]+', arguments[1]) or any(
                not re.fullmatch('[a-f0-9]{64}', item) for item in arguments[2:]):
            raise ValueError('invalid GitHub runtime activation arguments')
        result, environment = observe()
        if result['state'] == 'current' and result['actual'] == arguments[3]:
            print(json.dumps(result))
            return
        if result['actual'] != arguments[2] or result['desired'] != arguments[3]:
            raise ValueError('GitHub runtime assessment changed before apply')
        apply_owner(environment)
        result, _ = observe()
        if result['state'] != 'current' or result['desired'] != arguments[3]:
            raise ValueError('GitHub runtime activation did not converge')
    else:
        raise ValueError('invalid GitHub runtime activation action')
    print(json.dumps(result))


if __name__ == '__main__':
    try:
        main()
    except (ValueError, OSError, KeyError, subprocess.SubprocessError) as error:
        if sys.argv[1:2] in (['identity-observe'], ['identity-apply']):
            import identity
            print(identity.refusal(error), file=sys.stderr)
        elif isinstance(error, Refusal):
            print(f'GitHub runtime refused: {error}', file=sys.stderr)
        print('GitHub runtime activation failed; inspect the selected broker service', file=sys.stderr)
        sys.exit(1)
