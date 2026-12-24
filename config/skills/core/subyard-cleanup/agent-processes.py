#!/usr/bin/python3 -IS
"""End what Claude Code and Codex leave running.

hook          SessionStart: give the agent and its tree their own cgroup and start a watcher
status        list agents and the processes they left; ends nothing

The watcher waits for the agent to end, however it ends, and then ends the rest of its cgroup.
Running agents with their trees and shared daemons are never ended. If the cgroup cannot be made
at the agent's start, the agent runs as it would without this file.
"""
import contextlib
import glob
import json
import os
import select
import signal
import subprocess
import sys
import syslog
import time

FS = "/sys/fs/cgroup"
BUS = f"/run/user/{os.getuid()}/bus"
MARK = "subyard-agent-"
# Lines of a program or script name and exact arguments, shipped in the skill of the profile that owns the daemon.
SHARED = "/usr/local/share/subyard/skills/*/shared-daemons"
RULES = set()
GRACE = 2.0
CLOCK = os.sysconf("SC_CLK_TCK")


def read(path):
    try:
        with open(path, errors="replace") as stream:
            return stream.read()
    except OSError:
        return ""


def write(path, value):
    with open(path, "w") as stream:
        stream.write(str(value))


def stat(pid):
    """Fields of /proc/PID/stat from the state on: [1] is the parent, [19] the start time."""
    return read(f"/proc/{pid}/stat").rpartition(") ")[2].split() or ["X"] + ["0"] * 20


def boot_ticks():
    return int(time.clock_gettime(time.CLOCK_BOOTTIME) * CLOCK)


def identity(pid):
    return f"{MARK}{pid}-{stat(pid)[19]}"


def cgroup(pid):
    return read(f"/proc/{pid}/cgroup").strip().partition("::")[2]


def command(pid):
    # An agent may rewrite its command line into one word with spaces.
    return read(f"/proc/{pid}/cmdline").replace("\0", " ").split() or [""]


def program(pid):
    try:
        return os.readlink(f"/proc/{pid}/exe").removesuffix(" (deleted)")
    except OSError:
        return ""


def is_agent(pid):
    path = program(pid)
    file = os.path.basename(path)
    kind = "claude" if "/claude/versions/" in path else file
    # Both clients also run their own binary as a plain tool under another name, such as ugrep.
    return kind in ("claude", "codex") and os.path.basename(command(pid)[0]) in (kind, file) and stat(pid)[0] not in "ZX"


def is_server(pid):
    """A daemon that upstream shares between sessions: `claude --bg` and plain `codex` use one."""
    return "--managed-daemon" in command(pid) or "/app-server-daemon/" in program(pid) or command(pid)[1:2] == ["daemon"]


def parents():
    return {int(pid): int(stat(pid)[1]) for pid in os.listdir("/proc") if pid.isdigit()}


def tree(roots, parent):
    found = set(roots)
    while more := {pid for pid, above in parent.items() if above in found} - found:
        found |= more
    return found


def alive(name):
    """Whether this group or watcher belongs to an agent that still runs."""
    return name.startswith(MARK) and name == identity(name.split("-")[2])


def watched(name, parent):
    return any(command(pid)[-2:] == ["watch", name] for pid in parent)


def load_rules():
    """Add the current rules to those read before: a rollback removes the files while old sessions still run."""
    RULES.update(tuple(line.split()) for path in glob.glob(SHARED) for line in read(path).splitlines() if line.strip())


def is_shared(pid):
    words = command(pid)
    names = {os.path.basename(program(pid)), *map(os.path.basename, words[1:2])}
    return any(rule[0] in names and set(rule[1:]) <= set(words) for rule in RULES)


def held(parent):
    """Running agents and shared daemons with their trees, and what a running agent runs under."""
    load_rules()
    agents, roots, above = set(), set(), set()
    for pid in parent:
        if is_agent(pid):
            agents.add(pid)
        elif alive(command(pid)[-1]) or is_shared(pid):
            roots.add(pid)
    for pid in agents:
        while pid := parent.get(pid, 0):
            # Such as a terminal server that an earlier agent started, with its other terminals.
            (roots if MARK in cgroup(pid) else above).add(pid)
    return above | tree(agents | roots, parent)


def checked(group):
    """Only a group made for an agent may be swept or removed: never the root, never a foreign one."""
    if os.path.normpath(group) != group or not group.startswith(f"{FS}/") or not os.path.basename(group).startswith(MARK):
        raise ValueError(f"not an agent's group: {group!r}")
    return group


def place(name):
    """The agent's own group, or None once the agent is gone or while it has none."""
    path = cgroup(name.split("-")[2]).split("/")
    own = next((part for part in path if part in (name, f"{name}.scope")), None)
    return FS + "/".join(path[:path.index(own) + 1]) if own and alive(name) else None


def members(group):
    """Processes of the group, without inner groups whose own agent still runs."""
    pids = set()
    for root, inner, _ in os.walk(group):
        inner[:] = [name for name in inner if not alive(name)]
        pids |= set(map(int, read(f"{root}/cgroup.procs").split()))
    return pids


def finish(choose):
    """SIGTERM, after the grace period SIGKILL. Each choice is confirmed on an open pidfd."""
    started, told = time.monotonic(), set()
    while (pids := choose()) and (passed := time.monotonic() - started) < 2 * GRACE:
        fds = {}
        for pid in pids if passed > GRACE else pids - told:
            try:
                fds[pid] = os.pidfd_open(pid)
            except OSError:
                pass
        confirmed = choose() if fds else set()
        for pid, fd in fds.items():
            try:
                if pid in confirmed:
                    signal.pidfd_send_signal(fd, signal.SIGKILL if passed > GRACE else signal.SIGTERM)
            except OSError:  # it has ended or runs as another user
                pass
            os.close(fd)
        told |= pids
        time.sleep(0.05)


def sweep(group, before=float("inf")):
    checked(group)

    def rest():
        parent = parents()
        return {pid for pid in members(group) - held(parent) - {os.getpid()} if int(stat(pid)[19]) <= before}
    finish(rest)


def manager(method, *arguments):
    subprocess.run(["/usr/bin/busctl", "--user", "call", "org.freedesktop.systemd1", "/org/freedesktop/systemd1",
                    "org.freedesktop.systemd1.Manager", method, *map(str, arguments)], check=True, timeout=3,
                   stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                   env={"DBUS_SESSION_BUS_ADDRESS": f"unix:path={BUS}"})


def attach(scope, pids):
    try:
        manager("AttachProcessesToUnit", "ssau", scope, "", len(pids), *pids)
    except subprocess.CalledProcessError:  # one process that has ended fails the whole call
        if half := len(pids) // 2:
            attach(scope, pids[:half])
            attach(scope, pids[half:])


def enter(name):
    """Move the agent, then its descendants in the group it leaves. What the agent starts later is already inside."""
    pid, deadline = int(name.split("-")[2]), time.monotonic() + 10  # the hook itself waits for less
    origin = cgroup(pid)
    base = FS + origin
    if not alive(name):
        raise ProcessLookupError("the agent has ended")
    if os.access(f"{base}/cgroup.procs", os.W_OK):
        # Inside the current group, so that a pane, a measured run or a service keeps its hold on the agent.
        group = checked(f"{base}/{name}")
        os.mkdir(group)

        def move(pids):
            for one in pids:
                with contextlib.suppress(OSError):  # it has ended meanwhile
                    write(f"{group}/cgroup.procs", one)
        try:
            write(f"{group}/cgroup.procs", pid)
        except OSError:
            os.rmdir(group)
            raise
    else:
        # A login session's group belongs to root; the user's service manager can take over the process.
        manager("StartTransientUnit", "ssa(sv)a(sa(sv))", f"{name}.scope", "fail", 2,
                "PIDs", "au", 1, pid, "Delegate", "b", "true", 0)
        while not (group := place(name)):
            if time.monotonic() > deadline:
                raise OSError("the user scope did not take the agent")
            time.sleep(0.01)

        def move(pids):
            attach(f"{name}.scope", pids)
    # Any other group belongs to someone else: an inner agent, or a job in a scope of its own.
    with contextlib.suppress(subprocess.TimeoutExpired):  # the agent is inside and gets its watcher anyway
        for _ in range(3):
            parent = parents()
            own = tree({pid}, parent)
            # An inner agent gets a group through its own hook, perhaps at this moment.
            inner = tree({one for one in own - {pid} if is_agent(one)}, parent)
            late = [one for one in own - inner - {os.getpid()} if cgroup(one) == origin and stat(one)[0] not in "ZX"]
            if not late:
                break
            move(late)
    return group


def watch(name):
    pid = int(name.split("-")[2])
    agent = os.pidfd_open(pid)
    load_rules()
    group = place(name) or enter(name)  # a group is there already when an earlier watcher has died
    os.close(1)  # the hook waits for this
    select.select([agent], [], [])
    sweep(group)
    if os.path.basename(group) == name:
        for one in members(group):
            with contextlib.suppress(OSError):  # it has ended meanwhile or runs as another user
                write(f"{os.path.dirname(group)}/cgroup.procs", one)
        with contextlib.suppress(OSError, ValueError):
            while True:  # an outer agent may have ended first
                os.rmdir(checked(group))
                group = os.path.dirname(group)


def hook():
    source = json.load(sys.stdin).get("source")
    pid = os.getppid()
    while pid and not is_agent(pid):
        pid = int(stat(pid)[1])
    if not pid or is_server(pid):
        return
    name, verbs = identity(pid), []
    if place(name):
        if not watched(name, parents()):
            verbs.append("watch")
        # One app-server can serve several conversations, so /clear in one ends nothing there.
        if source == "clear" and "app-server" not in command(pid):
            verbs.append("clear")
    elif source in ("clear", "compact"):
        return  # no agent starts here: this one got no group at its start, or is older than this file
    elif time.time() - (boot_ticks() - int(stat(pid)[19])) / CLOCK < os.stat(__file__).st_ctime - 0.05:
        return  # an agent older than this file, after /resume
    else:
        verbs.append("watch")
    # The empty environment keeps the agent's tokens and marks out of the watcher.
    for verb in verbs:
        worker = subprocess.Popen(["/usr/bin/python3", "-IS", os.path.realpath(__file__), verb, name], stdin=subprocess.DEVNULL,
                                  stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, env={}, cwd="/", start_new_session=True)
        select.select([worker.stdout], [], [], 2)


def left():
    """Processes that carry an agent's mark while no running agent has them in its tree."""
    parent = parents()
    for pid in sorted(set(parent) - held(parent)):
        marks = dict(item.partition("=")[::2] for item in read(f"/proc/{pid}/environ").split("\0"))
        if "CODEX_THREAD_ID" in marks:
            yield pid, f"codex thread {marks['CODEX_THREAD_ID']}"
        elif "CLAUDE_PID" in marks or MARK in cgroup(pid):
            yield pid, f"claude {marks['CLAUDE_PID']}" if "CLAUDE_PID" in marks else "an agent"


def status():
    parent = parents()
    for pid in sorted(filter(is_agent, parent)):
        if is_server(pid):
            print(f"agent {pid}: shared by its sessions, not owned")
        elif place(identity(pid)):
            print(f"agent {pid}: " + ("owned; what it leaves ends with it" if watched(identity(pid), parent) else
                                      "not owned; its watcher has died, /clear or resume starts a new one"))
        elif not is_agent(parent[pid]):
            print(f"agent {pid}: not owned; it uses a shared server, is older than this feature or got no cgroup at its start")
    count = 0
    for count, (pid, source) in enumerate(left(), 1):
        age = (boot_ticks() - int(stat(pid)[19])) // CLOCK
        print(f"left {pid}: from {source}, {age // 60} min, {' '.join(command(pid))[:100]}")
    print(f"{count} left; end one with: kill PID")


def main():
    verb, *arguments = sys.argv[1:] or [""]
    if verb == "status" and not arguments:
        status()
    elif verb in ("hook", "watch", "clear"):
        try:
            if verb == "hook":
                hook()
            elif verb == "watch":
                watch(arguments[0])
            else:
                started, group = boot_ticks(), place(arguments[0])
                os.close(1)
                if group:
                    sweep(group, started)
        except Exception as error:  # the agent goes on without an owner
            syslog.openlog("subyard-agent-processes")
            syslog.syslog(f"{verb}: {type(error).__name__}: {error}")
    else:
        sys.exit(__doc__)


if __name__ == "__main__":
    main()
