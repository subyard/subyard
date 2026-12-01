#!/usr/bin/env python3
"""Owned yard-local timer installation, readiness and opt-out."""
import fcntl
import grp
import hashlib
import json
import os
from pathlib import Path
import pwd
import re
import secrets
import shutil
import stat
import subprocess
import sys
import tempfile
from types import SimpleNamespace

MARKER = '# Managed by Subyard git-fetch profile.\n'
SERVICE = 'subyard-git-fetch.service'
TIMER = 'subyard-git-fetch.timer'


def systemctl(*args):
    result = subprocess.run(['systemctl', *args], stdin=subprocess.DEVNULL,
                            stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=15)
    if result.returncode:
        raise ValueError('system manager operation failed')
    return result.stdout.decode().strip()


class Runtime:
    def __init__(self, source, user, selected, stopped=False,
                 state=Path('/var/lib/subyard/git-fetch'), units=Path('/etc/systemd/system'), account=None, group=None):
        self.source, self.state, self.units = source, state, units
        self.selected, self.stopped = selected, stopped
        self.custody_guard = None
        account = account or pwd.getpwnam(user)
        if not re.fullmatch(r'[a-zA-Z_][a-zA-Z0-9_-]*', user) or account.pw_uid == 0:
            raise ValueError('invalid developer account')
        home = account.pw_dir
        if not re.fullmatch(r'/[a-zA-Z0-9_./-]+', home):
            raise ValueError('unsupported developer home')
        group = group or grp.getgrgid(account.pw_gid).gr_name
        if not re.fullmatch(r'[a-zA-Z_][a-zA-Z0-9_-]*', group):
            raise ValueError('unsupported developer group')
        service = (source/(SERVICE+'.in')).read_text()
        for key, value in (('USER', user), ('GROUP', group), ('HOME', home)):
            service = service.replace('@'+key+'@', value)
        self.user, self.group, self.home = user, group, home
        self.uid, self.gid = account.pw_uid, account.pw_gid
        self.assets = {state/'fetch.py': (source/'fetch.py').read_bytes(),
                       units/SERVICE: service.encode(), units/TIMER: (source/TIMER).read_bytes()}

    def identity_runtime(self, record):
        account = SimpleNamespace(pw_uid=record['uid'], pw_gid=record['gid'], pw_dir=record['home'])
        result = Runtime(self.source, record['user'], self.selected, self.stopped,
                         state=self.state, units=self.units, account=account, group=record['group'])
        result.safe = self.safe
        return result

    def identity_observe(self, target, binding):
        observed = self.observe(binding)
        if observed['state'] not in ('current', 'absent'):
            raise ValueError('identity transition requires verified profile assets')
        original = dict(user=self.user, uid=self.uid, gid=self.gid, home=self.home, group=self.group)
        if target['uid'] != self.uid or target['gid'] != self.gid:
            raise ValueError('identity transition cannot change numeric ownership')
        wanted = self.identity_runtime(target)
        return dict(schema=1, source=binding, original=original, target=target,
                    installed=observed['state'] != 'absent',
                    files={str(path): [hashlib.sha256(content).hexdigest(), hashlib.sha256(wanted.assets[path]).hexdigest()]
                           for path, content in self.assets.items()},
                    manager={unit: list(self.manager(unit)) for unit in (TIMER, SERVICE)})

    def identity_check(self, plan, phase):
        # The transport supplies only the recipe stored in the protected generic
        # identity journal. Both old and new bytes are reconstructed from this
        # owner's current source, never accepted from arbitrary journal payloads.
        if phase not in ('quiesce', 'rebind') or plan.get('schema') != 1:
            raise ValueError('invalid identity owner request')
        original = dict(user=self.user, uid=self.uid, gid=self.gid, home=self.home, group=self.group)
        if original != plan['original'] or plan['target']['uid'] != self.uid or plan['target']['gid'] != self.gid:
            raise ValueError('identity owner account changed')
        wanted = self.identity_runtime(plan['target'])
        files = {str(path): [hashlib.sha256(content).hexdigest(), hashlib.sha256(wanted.assets[path]).hexdigest()]
                 for path, content in self.assets.items()}
        if files != plan['files'] or not re.fullmatch('[a-f0-9]{64}', plan['source']):
            raise ValueError('identity owner source changed')
        if not plan['installed']:
            if self.owned() or any(self.fact(path) is not None for path in self.assets):
                raise ValueError('identity owner installation changed')
            return
        if not self.owned():
            raise ValueError('identity owner installation disappeared')
        for path, content in self.assets.items():
            allowed = [[0o644, content]]
            if phase == 'rebind':
                allowed.append([0o644, wanted.assets[path]])
            if self.fact(path) not in allowed:
                raise ValueError('identity owner asset changed')
        for unit in (TIMER, SERVICE):
            fields = self.manager_details(unit)
            if not self.loaded_owned(unit, fields) and not (phase == 'rebind' and wanted.loaded_owned(unit, fields)):
                raise ValueError('identity owner manager changed')
            active, enabled = self.manager(unit)
            if enabled != plan['manager'][unit][1] or not (active in (plan['manager'][unit][0], 'inactive') or (getattr(self,'identity_rebooted',False) and (active=='failed' or enabled=='enabled' and active=='active'))):
                raise ValueError('identity owner intent changed')
        return wanted

    def identity_apply(self, plan, phase):
        wanted = self.identity_check(plan, phase)
        if not plan['installed']:
            return
        self.guard_custody()
        wanted.custody_guard = self.custody_guard
        if phase == 'quiesce':
            self.stop_owned_units()
            return
        for path, content in wanted.assets.items():
            if wanted.fact(path) != [0o644, content]:
                wanted.publish(path, content)
        systemctl('daemon-reload')
        if plan['manager'][TIMER][0] == 'active':
            systemctl('start', TIMER)
        elif self.manager(TIMER)[0] == 'active':
            systemctl('stop', TIMER)
        if not wanted.check(refresh=True):
            raise ValueError('identity owner verification failed')

    def safe(self, path):
        # Parent traversal must never turn an installed root asset into a symlink write.
        for ancestor in reversed(path.parents):
            try:
                info = ancestor.lstat()
            except FileNotFoundError:
                break
            if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.getuid() or info.st_mode & 0o022:
                raise ValueError('unsafe managed parent')
        if path.is_symlink():
            raise ValueError('unsafe managed path')

    def fact(self, path):
        self.safe(path)
        if not path.exists():
            return None
        info = path.stat()
        if not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid() or info.st_nlink != 1 or info.st_mode & 0o022:
            raise ValueError('unsafe managed file')
        return [info.st_mode & 0o777, path.read_bytes()]

    def owned(self):
        self.safe(self.state)
        if not self.state.exists():
            return False
        info = self.state.stat()
        if not self.state.is_dir() or info.st_uid != os.getuid() or info.st_mode & 0o777 != 0o755:
            raise ValueError('unsafe runtime directory')
        marker = self.state/'marker'
        if self.fact(marker) != [0o644, MARKER.encode()]:
            raise ValueError('foreign runtime directory')
        return True

    def manager_details(self, unit, startup=False):
        raw = systemctl('show', unit, '--property=ActiveState,UnitFileState,LoadState,FragmentPath,NeedDaemonReload,DropInPaths,User,Group,Type,KillMode,UMask,LimitCORE,TimeoutStartUSec,TimeoutStopUSec,ExecStart,ExecStartPre,ExecStartPost,ExecStop,ExecStopPost,Environment,EnvironmentFiles,TimersMonotonic,AccuracyUSec'+(',Job' if startup else ''))
        fields = {}
        for line in raw.splitlines():
            if '=' in line:
                key, value = line.split('=', 1)
                fields.setdefault(key, []).append(value)
        return {key: ' '.join(values) for key, values in fields.items()}

    def loaded_owned(self, unit, fields):
        if fields.get('LoadState') != 'loaded' or fields.get('FragmentPath') != str(self.units/unit):
            return False
        dropins = fields.get('DropInPaths', '').split()
        # Container images may generate type-wide service policy. The required
        # effective envelope and setpriv preserve our worker's security boundary.
        if any(unit != SERVICE or Path(path).parent.name != 'service.d' for path in dropins):
            return False
        if unit == TIMER:
            return (sorted(re.findall(r'(On\w+USec)=([^ ;}]+)', fields.get('TimersMonotonic', ''))) == [('OnBootUSec', '5min'), ('OnUnitInactiveUSec', '5min')]
                    and fields.get('AccuracyUSec') == '1s')
        expected = {'User': self.user, 'Group': self.group, 'Type': 'oneshot',
                    'KillMode': 'control-group', 'UMask': '0077', 'LimitCORE': '0',
                    'TimeoutStartUSec': 'infinity', 'TimeoutStopUSec': '5s',
                    'Environment': f'HOME={self.home} SSH_AUTH_SOCK={self.home}/.ssh/subyard-agent.sock',
                    'EnvironmentFiles': '', 'ExecStartPre': '', 'ExecStartPost': '',
                    'ExecStop': '', 'ExecStopPost': ''}
        command = '/usr/bin/setpriv --no-new-privs /usr/bin/python3 -B /var/lib/subyard/git-fetch/fetch.py'
        start = fields.get('ExecStart', '')
        return (all(fields.get(key, '') == value for key, value in expected.items())
                and start.startswith('{ path=/usr/bin/setpriv ; argv[]='+command+' ; ignore_errors=no ; ')
                and start.count('argv[]=') == 1)

    def manager(self, unit):
        fields = self.manager_details(unit)
        return fields.get('ActiveState'), fields.get('UnitFileState')

    def check(self, stopped=None, refresh=False):
        installed = self.owned()
        ready = installed
        present = False
        for path, content in self.assets.items():
            actual = self.fact(path) if path.parent.exists() else None
            if path.parent == self.units and actual is not None and not path.read_text().startswith(MARKER):
                raise ValueError('foreign service unit')
            present = present or actual is not None
            ready = ready and actual == [0o644, content]
        details = {unit: self.manager_details(unit) for unit in (TIMER, SERVICE)}
        for unit, fields in details.items():
            if fields.get('LoadState') != 'not-found' and not self.loaded_owned(unit, fields):
                raise ValueError('foreign loaded service unit')
            ready = ready and fields.get('LoadState') == 'loaded' and fields.get('NeedDaemonReload') == 'no'
        if not installed and not self.selected and not present:
            return True
        active, enabled = details[TIMER].get('ActiveState'), details[TIMER].get('UnitFileState')
        if refresh and self.selected and enabled == 'disabled':
            return ready and active == 'inactive' and details[SERVICE].get('ActiveState') in ('inactive', 'failed')
        if self.selected:
            stopped = self.stopped if stopped is None else stopped
            return (ready and enabled == 'enabled' and active == ('inactive' if stopped else 'active')
                    and (not stopped or details[SERVICE].get('ActiveState') in ('inactive', 'failed')))
        return ready and enabled == 'disabled' and active == 'inactive' and details[SERVICE].get('ActiveState') in ('inactive', 'failed')

    def startup(self):
        # The timer can be queued behind boot work after the guest agent answers.
        # Preserve disabled intent and stable payload drift for ordinary repair.
        if self.check():
            return {'state': 'ready'}
        details = {unit: self.manager_details(unit, startup=True) for unit in (TIMER, SERVICE)}
        if (not self.selected or self.stopped or not self.owned()
                or any(not self.loaded_owned(unit, fields) for unit, fields in details.items())
                or details[TIMER].get('UnitFileState') != 'enabled'):
            return {'state': 'drift'}
        job = details[TIMER].get('Job', '').split()
        if details[TIMER].get('ActiveState') != 'failed' and job and job[0].isdigit() and int(job[0]) > 0:
            return {'state': 'starting', 'reason': 'fetch timer start job is pending',
                    'hint': 'run yard migrate to repair; inspect the guest fetch timer'}
        return {'state': 'drift'}

    def publish(self, path, content):
        self.safe(path)
        fd, temporary = tempfile.mkstemp(prefix='.'+path.name+'.', dir=path.parent)
        try:
            with os.fdopen(fd, 'wb') as output:
                os.fchmod(output.fileno(), 0o644)
                output.write(content)
            os.replace(temporary, path)
        finally:
            if os.path.exists(temporary):
                os.unlink(temporary)

    def stop_owned_units(self, installed=True):
        units = []
        for unit in (TIMER, SERVICE):
            fields = self.manager_details(unit)
            if fields.get('LoadState') == 'not-found':
                continue
            if (not installed or fields.get('LoadState') != 'loaded'
                    or not self.loaded_owned(unit, fields)):
                raise ValueError('foreign loaded service unit')
            units.append(unit)
        if units:
            self.guard_custody()
            systemctl('stop', *units)

    def pause(self):
        if not self.owned():
            return False
        for unit in (TIMER, SERVICE):
            path = self.units/unit
            if self.fact(path) != [0o644, self.assets[path]]:
                raise ValueError('installed unit identity changed')
        active, _ = self.manager(TIMER)
        service_active, _ = self.manager(SERVICE)
        if active == 'active' or service_active in ('active', 'activating'):
            self.stop_owned_units()
            return True
        return False

    def resume(self):
        if not self.owned() or not self.selected:
            return
        # Resume accepts both a verified paused timer and an already restored one.
        # Every source/loaded identity check still applies before systemctl start.
        if not self.check(stopped=self.manager(TIMER)[0] == 'inactive'):
            raise ValueError('paused runtime identity changed')
        if self.manager(TIMER)[0] != 'active':
            self.guard_custody()
            systemctl('start', TIMER)

    def create_state(self):
        # Publish the directory and marker together. A crash before rename leaves
        # only an unpublished staging directory, never an unowned final runtime.
        if not self.state.parent.exists():
            self.safe(self.state.parent)
            self.state.parent.mkdir(mode=0o755)
            self.state.parent.chmod(0o755)
        staging = Path(tempfile.mkdtemp(prefix='.git-fetch.', dir=self.state.parent))
        try:
            self.publish(staging/'marker', MARKER.encode())
            os.chmod(staging, 0o755)
            self.safe(self.state)
            if self.state.exists():
                raise ValueError('runtime directory appeared during publication')
            os.rename(staging, self.state)
        finally:
            if staging.exists():
                shutil.rmtree(staging)

    def apply(self, refresh=False):
        if self.check(refresh=refresh):
            return True
        self.guard_custody()
        installed = self.owned()
        if refresh and not installed:
            raise ValueError('release refresh requires owned installation')
        disabled = refresh and self.manager(TIMER)[1] == 'disabled'
        self.stop_owned_units(installed)
        if not installed:
            self.create_state()
        for path, content in self.assets.items():
            self.guard_custody()
            self.publish(path, content)
        self.guard_custody()
        systemctl('daemon-reload')
        if self.selected and not disabled:
            self.guard_custody()
            systemctl('enable', TIMER)
            if not self.stopped:
                self.guard_custody()
                systemctl('start', TIMER)
        else:
            self.guard_custody()
            systemctl('disable', TIMER)
        if not self.check(refresh=refresh):
            raise ValueError('runtime verification failed')
        return True

    def observe(self, binding):
        if not re.fullmatch('[a-f0-9]{64}', binding):
            raise ValueError('invalid release source binding')
        ready = self.check(refresh=True)
        installed = self.owned()
        if not installed:
            # check() also rejects orphan/foreign units before absence is trusted.
            if any(self.fact(path) is not None for path in self.assets):
                raise ValueError('unowned runtime artifacts')
            return {'state': 'absent'}
        details = {unit: self.manager_details(unit) for unit in (TIMER, SERVICE)}
        desired = digest({'source': binding, 'selected': self.selected,
                          'disabled': self.selected and details[TIMER].get('UnitFileState') == 'disabled',
                          'assets': {str(path): hashlib.sha256(content).hexdigest()
                                     for path, content in self.assets.items()}})
        facts = {}
        for path in (self.state, self.state/'marker', *self.assets):
            self.safe(path)
            try:
                info = path.lstat()
                facts[str(path)] = [info.st_dev, info.st_ino, info.st_uid, info.st_gid,
                                    info.st_mode]
                if path != self.state:
                    facts[str(path)].extend([info.st_size, info.st_mtime_ns, info.st_ctime_ns,
                                             hashlib.sha256(path.read_bytes()).hexdigest()])
            except FileNotFoundError:
                facts[str(path)] = None
        # check() validates the effective security envelope. The oneshot
        # can run between observations; apply quiesces it before publication.
        facts['manager'] = {unit: {key: fields.get(key, '') for key in
                            ('UnitFileState', 'LoadState', 'NeedDaemonReload')}
                            for unit, fields in details.items()}
        facts['manager'][TIMER]['ActiveState'] = details[TIMER].get('ActiveState', '')
        result = {'state': 'current' if ready else 'stale',
                  'actual': desired if ready else digest(facts), 'desired': desired}
        if not ready:
            diagnostics = []
            for path, content in self.assets.items():
                observed = self.fact(path)
                if observed != [0o644, content]:
                    diagnostics.append({'parameter': 'git-fetch.asset.' + path.name,
                                        'installed': 'missing' if observed is None else 'changed', 'desired': 'current'})
            if not diagnostics:
                diagnostics.append({'parameter': 'git-fetch.runtime', 'installed': 'unknown', 'desired': 'ready'})
            result['diagnostics'] = diagnostics
        return result

    def refresh(self, binding, operation, actual, desired):
        if not re.fullmatch('[a-zA-Z0-9_-]+', operation) or any(
                not re.fullmatch('[a-f0-9]{64}', value) for value in (actual, desired)):
            raise ValueError('invalid release activation request')
        observed = self.observe(binding)
        if observed.get('desired') != desired:
            raise ValueError('release inputs changed before apply')
        if observed['state'] == 'current' and observed['actual'] == desired:
            return observed
        if observed.get('actual') != actual:
            raise ValueError('runtime changed before apply')
        self.apply(refresh=True)
        verified = self.observe(binding)
        if verified != {'state': 'current', 'actual': desired, 'desired': desired}:
            raise ValueError('release runtime verification failed')
        return verified

    def guard_custody(self):
        if self.custody_guard is not None:
            self.custody_guard()

    def custody_path(self):
        # This sibling belongs to the profile, outside the observed installed
        # directory. Claiming a generation must not alter the consented runtime
        # baseline merely by changing its parent directory timestamps.
        return self.state.parent/('.'+self.state.name+'.native-custody.json')

    def custody_generation(self):
        path = self.custody_path()
        fact = self.fact(path)
        if fact is None:
            return '0'
        if fact[0] != 0o600:
            raise ValueError('unsafe native custody mode')
        if len(fact[1]) > 4096:
            raise ValueError('native custody record bound')
        value = json.loads(fact[1])
        if (not isinstance(value, dict) or set(value) != {'version', 'owner', 'generation'}
                or type(value['version']) is not int or value['version'] != 1
                or value['owner'] != 'git-fetch-runtime'
                or not isinstance(value['generation'], str)
                or not re.fullmatch('[a-f0-9]{64}', value['generation'])):
            raise ValueError('invalid native custody generation')
        raw = (json.dumps(value, sort_keys=True, separators=(',', ':'))+'\n').encode()
        if raw != fact[1]:
            raise ValueError('noncanonical native custody generation')
        return value['generation']

    def claim_custody(self, allowed, generation, lock_fd, lock_path, allow_absent_install=False):
        validate_lock(lock_fd, lock_path)
        fcntl.flock(lock_fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        validate_lock(lock_fd, lock_path)
        if ((not self.owned() and not allow_absent_install) or not re.fullmatch('[a-f0-9]{64}', generation)
                or any(value != '0' and not re.fullmatch('[a-f0-9]{64}', value) for value in allowed)):
            raise ValueError('invalid native custody claim')
        current = self.custody_generation()
        if current not in {*allowed, generation}:
            raise ValueError('native custody generation changed')
        if current != generation:
            path = self.custody_path()
            self.safe(path)
            if not path.parent.exists():
                path.parent.mkdir(mode=0o755)
                path.parent.chmod(0o755)
            raw = (json.dumps({'version': 1, 'owner': 'git-fetch-runtime', 'generation': generation},
                              sort_keys=True, separators=(',', ':'))+'\n').encode()
            fd, temporary = tempfile.mkstemp(prefix='.'+path.name+'.', dir=path.parent)
            try:
                with os.fdopen(fd, 'wb') as output:
                    os.fchmod(output.fileno(), 0o600)
                    output.write(raw)
                    output.flush()
                    os.fsync(output.fileno())
                os.replace(temporary, path)
            finally:
                if os.path.exists(temporary):
                    os.unlink(temporary)
        # Repeating an already visible CAS repairs a prior file/parent fsync
        # failure; visibility alone is not durable native fencing.
        path = self.custody_path()
        generation_fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
        parent = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        try:
            os.fsync(generation_fd)
            os.fsync(parent)
        finally:
            os.close(generation_fd)
            os.close(parent)
        if self.custody_generation() != generation:
            raise ValueError('native custody publication changed')
        validate_lock(lock_fd, lock_path)
        return {'generation': generation}


def validate_lock(fd, path):
    opened = os.fstat(fd)
    named = path.lstat()
    if (not stat.S_ISREG(opened.st_mode) or opened.st_uid != os.getuid()
            or opened.st_nlink != 1 or opened.st_mode & 0o777 != 0o600
            or stat.S_ISLNK(named.st_mode)
            or (opened.st_dev, opened.st_ino) != (named.st_dev, named.st_ino)):
        raise ValueError('unsafe or replaced lifecycle lock')


def digest(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True, separators=(',', ':')).encode()).hexdigest()


def ordinary_custody(runtime, fd, lock):
    # Share the complete lifecycle lock with native claims. A no-op never
    # reaches the guard; the first effect invalidates every older claim.
    generation = None
    def guard():
        nonlocal generation
        validate_lock(fd, lock)
        if generation is None:
            current = runtime.custody_generation()
            generation = secrets.token_hex(32)
            runtime.claim_custody((current,), generation, fd, lock, allow_absent_install=True)
        elif runtime.custody_generation() != generation:
            raise ValueError('native custody changed before effect')
    runtime.custody_guard = guard


def main():
    mode, selected, user, stopped, *extra = sys.argv[1:]
    if mode not in ('check', 'startup', 'apply', 'pause', 'resume', 'observe', 'refresh', 'custody-observe', 'custody-refresh', 'custody-fence', 'identity-observe', 'identity-apply') or selected not in ('0', '1') or stopped not in ('0', '1'):
        raise ValueError('invalid lifecycle request')
    if len(extra) != {'observe': 1, 'refresh': 4, 'custody-observe': 1, 'custody-refresh': 6, 'custody-fence': 4, 'identity-observe': 3, 'identity-apply': 2}.get(mode, 0):
        raise ValueError('invalid lifecycle arguments')
    if os.geteuid() != 0:
        raise ValueError('invalid lifecycle authority')
    identity_recipe = None
    identity_phase = None
    if mode in ('identity-observe', 'identity-apply'):
        import authority
        binding, *identity_arguments = extra
        source = identity_arguments[-1]
        if authority.JOURNAL.exists() or authority.JOURNAL.is_symlink():
            journal, identity_recipe = authority.load(source, 'git-fetch')
            record = identity_recipe['original']
            account = SimpleNamespace(pw_uid=record['uid'], pw_gid=record['gid'], pw_dir=record['home'])
            runtime = Runtime(Path(__file__).resolve().parent, record['user'], selected == '1', stopped == '1', account=account, group=record['group'])
            if identity_recipe['source'] != binding:
                raise ValueError('identity owner source changed')
            runtime.identity_rebooted = authority.rebooted(journal)
            identity_phase = 'rebind' if journal['phase'] in ('account-ready', 'rebind', 'complete') else 'quiesce'
            if mode == 'identity-apply' and journal['phase'] in ('complete',):
                raise ValueError('identity owner phase is not applicable')
            runtime.identity_check(identity_recipe, identity_phase)
        else:
            if mode != 'identity-observe':
                raise ValueError('identity owner requires protected authority')
            runtime = Runtime(Path(__file__).resolve().parent, user, selected == '1', stopped == '1')
            target = dict(user=identity_arguments[0], uid=runtime.uid, gid=runtime.gid,
                          home='/home/'+identity_arguments[0], group=identity_arguments[0])
            identity_recipe = runtime.identity_observe(target, binding)
        if mode == 'identity-observe':
            print(json.dumps(identity_recipe))
            return
    else:
        runtime = Runtime(Path(__file__).resolve().parent, user, selected == '1', stopped == '1')
    if mode == 'observe':
        print(json.dumps(runtime.observe(*extra)))
        return
    if mode == 'startup':
        print(json.dumps(runtime.startup()))
        return
    if mode == 'check':
        if not runtime.check():
            print('git-fetch-drift')
        return
    # Serialize profile reconciliation against concurrent profile operations.
    lock = Path('/run/subyard-git-fetch-install.lock')
    actual = runtime.fact(lock)
    if actual is not None and actual[0] != 0o600:
        raise ValueError('unsafe lifecycle lock')
    if mode == 'custody-observe' and actual is None:
        print(json.dumps({'generation': runtime.custody_generation()}))
        return
    flags = os.O_RDONLY if mode == 'custody-observe' else os.O_CREAT | os.O_WRONLY
    fd = os.open(lock, flags | os.O_NOFOLLOW, 0o600)
    try:
        if mode != 'custody-observe':
            os.fchmod(fd, 0o600)
        validate_lock(fd, lock)
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        validate_lock(fd, lock)
        if mode == 'identity-apply':
            ordinary_custody(runtime, fd, lock)
            runtime.identity_apply(identity_recipe, identity_phase)
            return
        if mode == 'custody-observe':
            print(json.dumps({'generation': runtime.custody_generation()}))
            return
        if mode in ('custody-refresh', 'custody-fence'):
            if not re.fullmatch('[a-f0-9]{64}', extra[0]):
                raise ValueError('invalid native custody source binding')
            if mode == 'custody-fence':
                _, expected, generation, successor = extra
                if successor in (expected, generation):
                    raise ValueError('native custody successor is not fresh')
                validate_lock(fd, lock)
                result = runtime.claim_custody((expected, generation), successor, fd, lock)
                validate_lock(fd, lock)
                print(json.dumps(result))
                return
            binding, operation, actual, desired, expected, generation = extra
            if not re.fullmatch('[a-zA-Z0-9_-]+', operation) or any(
                    not re.fullmatch('[a-f0-9]{64}', value) for value in (actual, desired)):
                raise ValueError('invalid release activation request')
            validate_lock(fd, lock)
            runtime.claim_custody((expected,), generation, fd, lock)
            def guard():
                validate_lock(fd, lock)
                if runtime.custody_generation() != generation:
                    raise ValueError('native custody changed before effect')
            runtime.custody_guard = guard
            guard()
            print(json.dumps(runtime.refresh(binding, operation, actual, desired)))
            guard()
            return
        # Every current ordinary mutator invalidates delayed native authority
        # under the same lock before its first real effect. Checks and no-op
        # lifecycle calls leave the durable generation untouched.
        ordinary_custody(runtime, fd, lock)
        if mode == 'refresh':
            print(json.dumps(runtime.refresh(*extra)))
            return
        if mode in ('pause', 'resume'):
            if mode == 'pause' and runtime.pause():
                print('paused')
            elif mode == 'resume':
                runtime.resume()
            return
        runtime.apply()
    finally:
        os.close(fd)


def failure_reason(error):
    # Only fixed source-owned reasons cross this transport. Never render a
    # native exception, filesystem path, JSON value or system-manager output.
    public = {
        'unsafe managed parent', 'unsafe managed path', 'unsafe managed file',
        'invalid developer account', 'unsupported developer home', 'unsupported developer group',
        'unsafe runtime directory', 'foreign runtime directory', 'foreign service unit',
        'foreign loaded service unit', 'runtime directory appeared during publication',
        'runtime verification failed', 'system manager operation failed',
        'unsafe lifecycle lock', 'unsafe or replaced lifecycle lock',
        'native custody generation changed', 'native custody changed before effect',
    }
    if type(error) is ValueError and str(error) in public:
        return str(error)
    if isinstance(error, subprocess.TimeoutExpired):
        return 'native operation timed out'
    if isinstance(error, OSError):
        return 'native filesystem operation failed'
    return 'profile request could not be verified'


if __name__ == '__main__':
    try:
        main()
    except (OSError, ValueError, KeyError, subprocess.SubprocessError) as error:
        if sys.argv[1:2] in (['identity-observe'], ['identity-apply']):
            import authority
            print(authority.refusal('Git-fetch', error), file=sys.stderr)
        print('git-fetch: '+failure_reason(error)+'; inspect owned timer state', file=sys.stderr)
        sys.exit(2)
