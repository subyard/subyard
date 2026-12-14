"""Read-only classification of Orca's native Claude installation."""
import json
import os
import re
import stat
import sys
from pathlib import Path

VERSION = re.compile(r'\d+\.\d+\.\d+')


def _private_directories(uid, *directories):
    for directory in directories:
        info = directory.lstat()
        if not stat.S_ISDIR(info.st_mode) or info.st_uid != uid or info.st_mode & 0o022:
            return False
    return True


def _private_executable(path, uid):
    info = path.lstat()
    return bool(stat.S_ISREG(info.st_mode) and info.st_uid == uid
                and info.st_mode & 0o111 and not info.st_mode & 0o022)


def _native_copy(data, uid):
    # Claude's native installer keeps each release as <data>/claude/versions/X.Y.Z.
    versions = data / 'claude/versions'
    if not _private_directories(uid, data, data / 'claude', versions):
        return False
    return any(VERSION.fullmatch(path.name) and _private_executable(path, uid)
               for path in versions.iterdir())


def _orca_runtime_copy(user_data, uid):
    # Orca keeps its own Claude as <userData>/agent-runtimes/claude/X.Y.Z/claude.
    runtimes = user_data / 'agent-runtimes/claude'
    if not _private_directories(uid, user_data, user_data / 'agent-runtimes', runtimes):
        return False
    for release in runtimes.iterdir():
        try:
            if (VERSION.fullmatch(release.name) and _private_directories(uid, release)
                    and _private_executable(release / 'claude', uid)):
                return True
        except OSError:
            # A partial or concurrently removed release does not hide a complete one.
            continue
    return False


def _developer_command(home, uid):
    # Orca's Claude launcher runs ~/.local/bin/claude; without the selected integration nothing
    # manages it. Its native link is read, never executed.
    return _private_executable(Path(os.path.realpath(home / '.local/bin/claude')), uid)


def installed(home, uid, data=Path('/srv/agents/orca/data'),
              user_data=Path('/srv/agents/orca/config/orca')):
    # Do not execute an unselected program.
    for probe, root in ((_developer_command, home), (_native_copy, data), (_orca_runtime_copy, user_data)):
        try:
            if probe(root, uid):
                return True
        except OSError:
            pass
    return False


if __name__ == '__main__':
    home, uid = Path(sys.argv[1]), int(sys.argv[2])
    print(json.dumps({'state': 'unmanaged' if installed(home, uid) else 'absent'}))
