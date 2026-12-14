"""Remove the Claude copy that earlier Orca launches installed under Orca's data home.

Claude's native installer keeps its versions under $XDG_DATA_HOME/claude and its update locks
under $XDG_STATE_HOME/claude, so a Claude that Orca launched with its own data homes installed
and updated a second copy there. Orca now launches Claude through the yard launcher with the
developer's data homes; the old copy goes once no Claude can still run or update it.
"""
import os
from pathlib import Path
import pwd
import shutil
import sys

ORCA = Path('/srv/agents/orca')
TRASH = '.claude.subyard-removing'


def _claude(executable):
    # Claude's native install runs each release as .../claude/versions/X.Y.Z; its installer runs a
    # downloaded claude-X.Y.Z-<platform> that writes the release into $XDG_DATA_HOME/claude, and
    # Orca's own runtime runs as .../agent-runtimes/claude/X.Y.Z/claude.
    path = Path(executable)
    return ((path.parent.name == 'versions' and path.parent.parent.name == 'claude')
            or path.name == 'claude' or path.name.startswith('claude-'))


def _orca_data_home(pid, data):
    try:
        environ = Path('/proc', pid, 'environ').read_bytes().split(b'\0')
    except OSError:
        return True  # An environment that cannot be read may name Orca's data home.
    # A process that has just started or is exiting shows no environment yet; it counts too.
    return environ == [b''] or b'XDG_DATA_HOME=' + str(data).encode() in environ


def _in_use(copy, data):
    """A process runs from the copy, or a Claude may still run with Orca's data home and update into it."""
    for entry in Path('/proc').iterdir():
        if not entry.name.isdigit():
            continue
        try:
            executable = os.readlink(entry / 'exe').removesuffix(' (deleted)')
        except OSError:
            continue  # Another user's process cannot run from the developer's private copy.
        if executable.startswith(f'{copy}/') or (_claude(executable) and _orca_data_home(entry.name, data)):
            return True
    return False


def _remove(path):
    # Rename first, so an interrupted removal never leaves a partial copy under the live name.
    trash = path.parent / TRASH
    if path.is_dir() and not path.is_symlink():
        if trash.exists():
            shutil.rmtree(trash)
        path.rename(trash)
    if trash.is_dir() and not trash.is_symlink():
        shutil.rmtree(trash)


def retire(home, orca=ORCA):
    """Return True when the copy was removed; keep it while it may run or be the developer's command."""
    data = orca / 'data'
    copy = data / 'claude'
    leftovers = [path for path in (copy, data / TRASH, orca / 'state/claude', orca / 'state' / TRASH)
                 if path.is_dir() and not path.is_symlink()]
    if not leftovers:
        return False
    real = os.path.realpath(copy)
    # Claude's updater links ~/.local/bin/claude to the copy it installed last; that copy stays
    # until the developer's Claude updates itself into the developer's data home.
    if os.path.realpath(home / '.local/bin/claude').startswith(f'{real}/') or _in_use(real, data):
        return False
    for path in (copy, orca / 'state/claude'):
        _remove(path)
    return True


def main():
    home = Path(pwd.getpwuid(os.getuid()).pw_dir)
    try:
        if retire(home):
            print(f"Removed Orca's separate Claude copy in {ORCA / 'data/claude'}; Orca runs the developer's Claude")
    except OSError:
        # Best effort: a later project or discovery pass tries again.
        print(f"Orca's separate Claude copy in {ORCA / 'data/claude'} could not be removed yet", file=sys.stderr)
    return 0


if __name__ == '__main__':
    sys.exit(main())
