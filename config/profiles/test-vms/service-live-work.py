#!/usr/bin/env python3
"""Read-only live work of the broker runtime for the question of a release update."""
import argparse
import json
import re
import subprocess
import sys

LIVE_STATES = ('provisioning', 'held', 'draining')
YARD = re.compile(r'[a-z0-9][a-z0-9_-]{0,62}')
SSH_PORT = '0016'
ESTABLISHED = '01'


def leases(response):
    """Slots whose lease is being provisioned, held or drained."""
    pool = response.get('pool')
    if response.get('status') != 'ok' or not isinstance(pool, dict) or pool.get('resource_id') != 'test-vms':
        raise ValueError('invalid broker status')
    items = []
    for slot in pool.get('slots', []):
        slot_id, state = slot.get('slot_id'), slot.get('state')
        if not isinstance(slot_id, str) or not re.fullmatch(r'slot-[0-9]{3}', slot_id) or not isinstance(state, str):
            raise ValueError('invalid broker slot')
        if state in LIVE_STATES:
            item = dict(kind='lease', id=slot_id, state=state)
            yard = slot.get('yard')
            if isinstance(yard, str) and YARD.fullmatch(yard):
                item['yard'] = yard
            items.append(item)
    return sorted(items, key=lambda item: item['id'])


def ssh_connections(tables):
    """Established TCP connections to the guest SSH port in /proc/net/tcp{,6}."""
    count = 0
    for line in tables.splitlines():
        fields = line.split()
        if len(fields) < 4 or fields[0] == 'sl':
            continue
        if fields[1].rpartition(':')[2].upper() == SSH_PORT and fields[3] == ESTABLISHED:
            count += 1
    return [dict(kind='ssh-connections', id=str(count), state='established')] if count else []


def guest(args, *command):
    return subprocess.run(['incus', 'exec', args.instance, '--project', args.project, '--', *command],
                          stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=8, check=True).stdout


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--project', required=True)
    parser.add_argument('--instance', required=True)
    args = parser.parse_args()
    if any(not re.fullmatch(r'[a-z0-9][a-z0-9_-]*', value) for value in (args.project, args.instance)):
        sys.exit('service live work unavailable')
    try:
        status = guest(args, '/usr/local/libexec/subyard/test-vms-inner', '_test-vms-worker', 'status')
        if len(status) > 65536:
            raise ValueError('oversized broker status')
        # A guest without IPv6 has no tcp6 table.
        tables = guest(args, 'sh', '-c', 'cat /proc/net/tcp && { cat /proc/net/tcp6 2>/dev/null || true; }')
        if len(tables) > 1 << 20:
            raise ValueError('oversized connection table')
        items = leases(json.loads(status)) + ssh_connections(tables.decode('ascii'))
        print(json.dumps(dict(schema_version=1, items=items[:64])))
    except (OSError, subprocess.SubprocessError, ValueError, TypeError, KeyError, AttributeError, UnicodeDecodeError):
        sys.exit('service live work unavailable')


if __name__ == '__main__':
    main()
