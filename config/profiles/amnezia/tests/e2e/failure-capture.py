#!/usr/bin/env python3
"""Stream bounded, private diagnostics for the exact disposable VPN instance."""
import json
import os
from pathlib import Path
import re
import resource
import signal
import stat
import subprocess
import sys
import tarfile
import tempfile
import time

INSTANCE = 'yard-vpn-e2e'
PROJECT = 'subyard-vpn-e2e'
LIMIT = 65536
# Each XRay settings save removes the container and image and rebuilds them with
# `docker build --no-cache --pull`, so a stalled apply shows as an absent container
# beside a long-running build.
XRAY_PROBE = r"""
now=$(date +%s)
if state=$(docker inspect --format '{{.State.Status}} {{.State.Running}} {{.State.Restarting}} {{.State.ExitCode}} {{.State.StartedAt}}' amnezia-xray 2>/dev/null); then
  set -- $state
  config=$(docker exec amnezia-xray stat -c %Y /opt/amnezia/xray/server.json 2>/dev/null || echo "$now")
  container="$1 $2 $3 $4 $(date -d "$5" +%s) $config"
else
  container="absent false false 0 $now $now"
fi
builds=$(ps -eo etimes=,args= | awk '$2 == "docker" && $3 == "build" { n++; if ($1 > age) age = $1 } END { printf "%d %d", n, age }')
if docker image inspect amnezia-xray >/dev/null 2>&1; then image=present; else image=absent; fi
printf '%s %s %s %s\n' "$container" "$now" "$builds" "$image"
"""
# Processes the native app's session started on the server, by name and age only (no
# arguments), plus package-lock holders and periodic apt units, to explain a stalled apply.
PROCESS_PROBE = r"""
ps -eo etimes=,ppid=,comm= | awk '$1 < 900 && $2 != 2 { printf "recent %d %s\n", $1, $3 }'
for fd in /proc/[0-9]*/fd/*; do
  case "$(readlink "$fd" 2>/dev/null)" in
    /var/lib/dpkg/lock | /var/lib/dpkg/lock-frontend | /var/lib/apt/lists/lock | /var/cache/apt/archives/lock)
      pid=${fd#/proc/}; pid=${pid%%/*}; printf 'lock %s\n' "$(cat "/proc/$pid/comm" 2>/dev/null)" ;;
  esac
done
for unit in apt-daily.service apt-daily-upgrade.service unattended-upgrades.service; do
  printf 'unit %s %s\n' "$unit" "$(systemctl is-active "$unit" 2>/dev/null)"
done
"""
PROBES = {
    'managed': ['incus', 'config', 'get', INSTANCE, 'user.subyard.managed', '--project', PROJECT],
    'state': ['incus', 'query', f'/1.0/instances/{INSTANCE}/state?project={PROJECT}'],
    'cpu': ['incus', 'config', 'get', INSTANCE, 'limits.cpu', '--project', PROJECT],
    'memory': ['incus', 'config', 'get', INSTANCE, 'limits.memory', '--project', PROJECT],
    'secureboot': ['incus', 'config', 'get', INSTANCE, 'security.secureboot', '--project', PROJECT],
    'xray-ingress': ['incus', 'config', 'get', INSTANCE, 'user.subyard.resource.amnezia-xray', '--project', PROJECT],
    'ingress': ['incus', 'config', 'get', INSTANCE, 'user.subyard.resource.amnezia-vpn', '--project', PROJECT],
    'observe': ['incus', 'exec', INSTANCE, '--project', PROJECT, '--', 'python3',
                '/usr/local/lib/subyard-amnezia/runtime.py', 'observe'],
    'services': ['incus', 'exec', INSTANCE, '--project', PROJECT, '--', 'systemctl', 'show',
                 'incus-agent.service', 'docker.service', 'containerd.service', 'subyard-amnezia.service',
                 '-p', 'Id', '-p', 'LoadState', '-p', 'ActiveState', '-p', 'SubState',
                 '-p', 'Result', '-p', 'ExecMainStatus', '-p', 'NRestarts'],
    'container': ['incus', 'exec', INSTANCE, '--project', PROJECT, '--', 'docker', 'inspect',
                  '--format', '{{.State.Status}}|{{.State.Running}}|{{.State.Restarting}}|{{.State.ExitCode}}',
                  'amnezia-awg2'],
    # Whether a settings apply restarted the native XRay server and rewrote its configuration.
    'xray': ['incus', 'exec', INSTANCE, '--project', PROJECT, '--', 'sh', '-c', XRAY_PROBE],
    'processes': ['incus', 'exec', INSTANCE, '--project', PROJECT, '--', 'sh', '-c', PROCESS_PROBE],
    # sshd's accept, timeout and disconnect history: its keepalive policy closes a stalled
    # client's session long before the capture runs.
    'sshd': ['incus', 'exec', INSTANCE, '--project', PROJECT, '--', 'sh', '-c',
             'date +%s; journalctl -b -t sshd -t sshd-session -o short-unix --no-pager | tail -n 400'],
    # The newest console bytes explain a stall; a long log must not fail the probe.
    'console': ['bash', '-o', 'pipefail', '-c', 'incus console "$1" --project "$2" --show-log | tail -c 60000',
                'console', INSTANCE, PROJECT],
    # The VPN VM's boot identity and history show whether it restarted under the failed step.
    'boot': ['incus', 'exec', INSTANCE, '--project', PROJECT, '--', 'sh', '-c',
             'cat /proc/sys/kernel/random/boot_id /proc/uptime; journalctl --list-boots --no-pager | tail -n 5'],
    'owner-memory': ['free', '-b'],
    # Keep the existing five-second probe budget while retaining contention failures.
    'owner-power': ['bash', '-o', 'pipefail', '-c',
                    'systemctl show subyard-power-reconcile.service subyard-amnezia-control.service '
                    'subyard-amnezia-priority-{100,1000}.service '
                    '-p Id -p LoadState -p ActiveState -p SubState -p Result -p ExecMainStatus -p NRestarts; '
                    'sudo -n journalctl --no-pager -o cat -n 60 '
                    '-u subyard-amnezia-priority-100.service -u subyard-amnezia-priority-1000.service'],
    'owner-oom': ['bash', '-o', 'pipefail', '-c', 'journalctl -k -b --no-pager -n 200 | '
                  '{ grep -iE "out of memory|oom-kill|killed process" || test "$?" = 1; } | tail -n 30'],
    # Kernel faults of the owner itself, such as a segfault or a hypervisor stall.
    'owner-kernel': ['bash', '-o', 'pipefail', '-c',
                     'sudo -n journalctl -k -b --no-pager -o short-monotonic -n 400 | tail -c 60000'],
    'steps': ['cat', '/var/tmp/subyard-amnezia-profile-e2e/recovery.steps'],
    'down': ['cat', '/var/tmp/subyard-amnezia-profile-e2e/recovery-state-mount.down'],
}
MEMBERS = sorted(['result.json', *[name + suffix for name in PROBES for suffix in ('.stdout', '.stderr')]])
# Recovery phases alone write these files; elsewhere their absence is not a capture failure.
OPTIONAL = {'steps', 'down'}
# Only these lines leave the private archive, and only with addresses masked.
KERNEL_FAULT = re.compile(r'segfault at|traps:|general protection|BUG:|Oops|panic|reboot:|soft lockup|hard LOCKUP|'
                          r'rcu_.*stall|blocked for more than|Out of memory|oom-kill|kvm|vsock|Call Trace', re.I)
PRIORITY = re.compile(r'^(?:Id|LoadState|ActiveState|SubState|Result|ExecMainStatus|NRestarts)=')
PRIORITY_FRAME = re.compile(r'^\s*File "(?:[^"\n]*/)?cpu-priority\.py", line ([0-9]+), in ([\w<>]+)$')
PRIORITY_EXCEPTION = re.compile(r'^((?:[\w]+\.)*[A-Z]\w*)(?::.*)?$')
PRIORITY_MESSAGES = {
    'AssertionError: ordinary yard workload did not start',
    'AssertionError: CPU workload ended before measurement',
    'AssertionError: both yards must receive CPU time',
    'AssertionError: VPN client probe did not finish under CPU contention',
    'AssertionError: CPU contention ended before VPN probe',
    'RuntimeError: CPU contention probe interrupted',
}


# Only native error phrases leave the private journal: no argv, credentials,
# paths, addresses or arbitrary remote error payloads are published.
EXEC_ERROR = re.compile(
    r"VM agent (?:isn't|is not) (?:currently )?running|Instance is not running|Instance is frozen|"
    r"Timed out waiting for websockets to connect|Failed connecting to agent|Failed to connect to the agent|"
    r"context deadline exceeded|context canceled|i/o timeout|connection refused|connection reset by peer|"
    r"resource temporarily unavailable|cannot allocate memory|too many open files|permission denied|"
    r"no such file or directory|exec format error|unexpected EOF|\bEOF\b|bad handshake|broken pipe|"
    r"use of closed network connection|(?:read|write|dial) vsock|signal: (?:killed|terminated)", re.I)


def priority_exec_lines(line):
    try:
        item = json.loads(line.removeprefix('amnezia_priority_exec '))
        targets = {'subyard-vpn-e2e': 'yard-vpn-e2e', 'subyard-work-e2e': 'yard-work-e2e'}
        if (item['project'] not in targets or targets[item['project']] != item['instance'] or
                not re.fullmatch(r'subyard-amnezia-priority-workload-(100|1000)-[01]\.pid', item['marker']) or
                type(item['exit_code']) is not int or type(item['stderr_bytes']) is not int or
                type(item['stderr_truncated']) is not bool or not isinstance(item['stderr'], str)):
            return []
        metadata = ('amnezia_priority_exec project={project} instance={instance} marker={marker} '
                    'exit_code={exit_code} stderr_bytes={stderr_bytes} truncated={stderr_truncated}').format(**item)
        phrases = list(dict.fromkeys(match[0] for match in EXEC_ERROR.finditer(item['stderr'][-4096:])))
        error = '; '.join(phrases[-8:]) if phrases else '[unrecognized or empty stderr redacted]'
        return [metadata, 'amnezia_priority_exec_stderr ' + error]
    except (ValueError, KeyError, TypeError):
        return []


def priority_lines(text):
    exception = None
    for line in text.splitlines():
        if line.startswith('amnezia_priority_exec '):
            yield from priority_exec_lines(line)
        if PRIORITY.search(line):
            yield line
        frame = PRIORITY_FRAME.fullmatch(line)
        if frame:
            yield f'File "cpu-priority.py", line {frame[1]}, in {frame[2]}'
        found = PRIORITY_EXCEPTION.fullmatch(line)
        if found:
            exception = line if line in PRIORITY_MESSAGES else found[1]
            if found[1] in ('subprocess.CalledProcessError', 'CalledProcessError'):
                status = re.search(r' returned non-zero exit status ([0-9]+)\.$', line)
                if status:
                    exception += f': returned non-zero exit status {status[1]}.'
    if exception:
        yield exception


# The boot probe prints a boot ID, /proc/uptime and journalctl --list-boots rows; nothing else leaves.
STAMP = r'[A-Z][a-z]{2} [0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2} [A-Z0-9+-]{1,6}'
BOOT = re.compile(r'[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}|[0-9]+\.[0-9]+ [0-9]+\.[0-9]+|'
                  r' *IDX BOOT ID +FIRST ENTRY +LAST ENTRY *| *-?[0-9]+ [0-9a-f]{32} ' + STAMP + ' ' + STAMP)
# IPv4, IPv6 (four or more groups, or compressed) and MAC addresses; clock times stay readable.
ADDRESS = re.compile(r'\b(?:[0-9]{1,3}\.){3}[0-9]{1,3}\b|\b(?:[0-9a-f]{1,4}:){4,7}[0-9a-f]{1,4}\b|'
                     r'\b(?:[0-9a-f]{1,4}:)*[0-9a-f]{0,4}::(?:[0-9a-f]{1,4}:)*[0-9a-f]{1,4}\b', re.I)


def child_limits():
    resource.setrlimit(resource.RLIMIT_FSIZE, (LIMIT, LIMIT))


def collect():
    # Each probe has a native process-group deadline and separate byte caps.
    with tempfile.TemporaryDirectory(prefix='subyard-amnezia-capture-', dir='/tmp') as temporary:
        directory = Path(temporary)
        os.chmod(directory, 0o700)
        results = {}
        owned = False
        for name, command in PROBES.items():
            paths = [directory / (name + suffix) for suffix in ('.stdout', '.stderr')]
            files = [path.open('wb') for path in paths]
            for path in paths:
                os.chmod(path, 0o600)
            started = time.monotonic()
            code = None
            timed_out = absent = False
            try:
                allowed = name == 'managed' or owned
                if name in OPTIONAL:
                    path = Path(command[1])
                    absent = owned and not path.exists() and not path.is_symlink()
                    info = None if absent else path.lstat()
                    allowed = (not absent and owned and stat.S_ISREG(info.st_mode) and stat.S_IMODE(info.st_mode) == 0o600
                               and not path.parent.is_symlink()
                               and (path.parent / '.marker').read_text() == 'subyard-amnezia-e2e-v1\n')
                if allowed:
                    with subprocess.Popen(command, stdin=subprocess.DEVNULL, stdout=files[0], stderr=files[1],
                                          start_new_session=True, preexec_fn=child_limits) as child:
                        try:
                            code = child.wait(timeout=5)
                        except subprocess.TimeoutExpired:
                            timed_out = True
                            os.killpg(child.pid, signal.SIGKILL)
                            code = child.wait()
            except OSError:
                code = 127
            finally:
                for output in files:
                    output.close()
            sizes = [path.stat().st_size for path in paths]
            results[name] = dict(exit_code=code, timed_out=timed_out, absent=absent,
                                 duration_seconds=round(time.monotonic() - started, 3),
                                 stdout_bytes=sizes[0], stderr_bytes=sizes[1],
                                 truncated=any(size >= LIMIT for size in sizes))
            if name == 'managed':
                owned = code == 0 and paths[0].read_bytes().strip() == b'true'
        result = directory / 'result.json'
        result.write_text(json.dumps(dict(owned=owned, probes=results)) + '\n')
        os.chmod(result, 0o600)
        with tarfile.open(fileobj=sys.stdout.buffer, mode='w|') as archive:
            for name in MEMBERS:
                archive.add(directory / name, arcname=name, recursive=False)


def validate(path):
    if Path(path).stat().st_size > 3145728:
        return 1
    with tarfile.open(path) as archive:
        members = archive.getmembers()
        if sorted(item.name for item in members) != MEMBERS or any(
                not item.isfile() or item.mode != 0o600 or item.size > LIMIT for item in members):
            return 1
        result = json.load(archive.extractfile('result.json'))
        if not isinstance(result, dict) or result.get('owned') is not True or not isinstance(result.get('probes'), dict):
            return 1
        if set(result['probes']) != set(PROBES) or any(not isinstance(item, dict) for item in result['probes'].values()):
            return 1
        # A failed, stalled or truncated probe is evidence of the failure, not a capture failure.
        # The capture is complete when every probe ran, or is an optional file that is absent.
        return int(any(item.get('exit_code') is None and not (name in OPTIONAL and item.get('absent') is True)
                       for name, item in result['probes'].items()))


def summary(path):
    # Public lines for the uploaded check log: probe outcomes, kernel faults and VPN VM boots.
    with tarfile.open(path) as archive:
        result = json.load(archive.extractfile('result.json'))
        for name, item in sorted(result['probes'].items()):
            print('amnezia_capture_probe name={} exit_code={} timed_out={} absent={} truncated={}'.format(
                name, item.get('exit_code'), item.get('timed_out'), item.get('absent'), item.get('truncated')))
        # The VPN VM console is read through Incus even when its agent stalls.
        for member, prefix, keep in (('owner-power.stdout', 'amnezia_capture_owner_priority', PRIORITY),
                                     ('owner-kernel.stdout', 'amnezia_capture_owner_kernel', KERNEL_FAULT),
                                     ('console.stdout', 'amnezia_capture_vpn_console', KERNEL_FAULT),
                                     ('boot.stdout', 'amnezia_capture_vpn_boot', None)):
            text = archive.extractfile(member).read().decode('utf-8', 'replace')
            lines = (list(priority_lines(text)) if keep is PRIORITY else
                     [line for line in text.splitlines()
                      if (BOOT.fullmatch(line) if keep is None else keep.search(line))])
            for line in lines[-40:]:
                print(prefix, ADDRESS.sub('[address]', line)[:400])
        print(xray_line(archive.extractfile('xray.stdout').read().decode('utf-8', 'replace')))
        for line in sshd_lines(archive.extractfile('sshd.stdout').read().decode('utf-8', 'replace'))[-60:]:
            print('amnezia_capture_vpn_sshd', line)
        text = archive.extractfile('processes.stdout').read().decode('utf-8', 'replace')
        for line in [line for line in text.splitlines() if PROCESS.fullmatch(line)][-60:]:
            print('amnezia_capture_vpn_process', line)
    return 0


XRAY = re.compile(r'([a-z]{1,12}) (true|false) (true|false) (-?[0-9]{1,5}) ([0-9]{1,12}) ([0-9]{1,12}) ([0-9]{1,12})'
                  r' ([0-9]{1,3}) ([0-9]{1,9}) (present|absent)')


SSHD_EVENTS = (('Accepted publickey', 'accepted'), ('session opened', 'session-opened'),
               ('session closed', 'session-closed'), ('Timeout, client not responding', 'timeout'),
               ('Received disconnect', 'disconnect'), ('Disconnected from', 'disconnected'),
               ('Connection closed', 'closed'), ('Connection reset', 'reset'))


def sshd_lines(text):
    # Fixed event names with their age at capture time; users, addresses and keys stay out.
    lines = text.splitlines()
    try:
        now = int(lines[0])
    except (IndexError, ValueError):
        return []
    result = []
    for line in lines[1:]:
        stamp = line.split(' ', 1)[0]
        event = next((name for phrase, name in SSHD_EVENTS if phrase in line), None)
        try:
            if event:
                result.append(f'age_s={now - int(float(stamp))} event={event}')
        except ValueError:
            continue
    return result


PROCESS = re.compile(r'recent [0-9]{1,9} [A-Za-z0-9_.:/()+@-]{1,16}|lock [A-Za-z0-9_.:/()+@-]{0,16}'
                     r'|unit [a-z-]{1,32}\.service [a-z-]{0,16}')


def xray_line(text):
    # Fixed fields only: container state, the ages of its start and configuration file,
    # running image builds and whether the image exists.
    match = XRAY.fullmatch(text.strip())
    if not match:
        return 'amnezia_capture_xray unavailable'
    status, running, restarting, code, started, config, now, builds, build_age, image = match.groups()
    return (f'amnezia_capture_xray status={status} running={running} restarting={restarting} exit_code={code} '
            f'started_age_s={int(now) - int(started)} config_age_s={int(now) - int(config)} '
            f'builds={builds} build_age_s={build_age} image={image}')


def mask():
    # Transport errors can name the owner's address, for example "connect to host <address>".
    for line in sys.stdin.buffer.read().decode('utf-8', 'replace').splitlines():
        print(ADDRESS.sub('[address]', line)[:400])
    return 0


if __name__ == '__main__':
    try:
        if sys.argv[1:] == ['collect']:
            collect()
        elif len(sys.argv) == 3 and sys.argv[1] == 'validate':
            sys.exit(validate(sys.argv[2]))
        elif len(sys.argv) == 3 and sys.argv[1] == 'summary':
            sys.exit(summary(sys.argv[2]))
        elif sys.argv[1:] == ['mask']:
            sys.exit(mask())
        else:
            sys.exit(2)
    except (OSError, ValueError, KeyError, TypeError, tarfile.TarError):
        sys.exit(1)
