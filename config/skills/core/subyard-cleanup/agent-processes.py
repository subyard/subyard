#!/usr/bin/python3 -IS
"""End what Claude Code and Codex leave running.

hook          SessionStart: give the agent and its tree their own cgroup with a memory limit and start a watcher
status        list agents, the processes they left and recent sessions that ran out of memory; ends nothing
limits        print the memory limit of a session as systemd properties

The kernel ends a session above the limit as a whole. The watcher waits for the agent to end, however it ends,
and then ends the rest of its cgroup.
Running agents with their trees and shared daemons are never ended. If the cgroup cannot be made
at the agent's start, the agent runs as it would without this file.
"""
import contextlib
import glob
import json
import os
import re
import select
import signal
import socket
import subprocess
import sys
import syslog
import time

FS = "/sys/fs/cgroup"
BUS = f"/run/user/{os.getuid()}/bus"
MARK = "subyard-agent-"
SESSION = (MARK, "subyard-bridge-")
# The group that managed telemetry makes for one measured run, and for nothing else.
RUN = re.compile("(.*/run-[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})/workload")
# One session's share of the memory and swap that this machine shows: the default and the least value. The last
# finished yard init wrote the settings SESSION_MEMORY_PERCENT and SESSION_SWAP_PERCENT to the file.
SHARES = {"memory": (75, 10), "swap": (25, 0)}
LIMITS = "/etc/subyard/session-limits.json"
# Percent of the limit from where a session is slowed down, so that the kernel has time to write page cache back.
HIGH = 95
# Above every service, so that the kernel and earlyoom choose sessions first when the whole host runs out of memory.
OOM_SCORE_ADJ = 500
# Lines of a program or script name and exact arguments, shipped in the skill of the profile that owns the daemon.
SHARED = "/usr/local/share/subyard/skills/*/shared-daemons"
RULES = set()
GRACE = 2.0
# The clients give the hook 5 s. It waits for the watcher's word, whose calls to the user manager share a shorter time.
HOOK_WAIT, BUS_WAIT = 4.3, 3
# The most that the watcher of an ended session waits for the journal.
RESULT_WAIT = 10
STARTED = time.monotonic()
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


def log(text):
    syslog.openlog("subyard-agent-processes")
    syslog.syslog(text)


def limits():
    """The limit of a new session in bytes; nothing when the operator switched it off."""
    shares = json.loads(read(LIMITS)) if os.path.exists(LIMITS) else {}
    if shares.get("memory") == "off":
        return {}
    percent = {}
    for name, (default, least) in SHARES.items():
        value = str(shares.get(name, default))
        if not value.isdecimal() or not least <= int(value) <= 100:
            raise ValueError(f"{LIMITS} has a wrong share of {name}: {value[:20]}")
        percent[name] = int(value)
    total = {name: int(value.split()[0]) * 1024 for name, _, value in
             (line.partition(":") for line in read("/proc/meminfo").splitlines()) if value}
    if not total["MemTotal"]:
        raise ValueError("the size of the memory is unknown")
    limit = total["MemTotal"] * percent["memory"] // 100
    return {"MemoryHigh": limit * HIGH // 100, "MemoryMax": limit, "MemorySwapMax": total["SwapTotal"] * percent["swap"] // 100}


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


def limited(pid):
    """The group whose memory limit ends this process together with everything else in it."""
    group = FS + cgroup(pid)
    while group.startswith(f"{FS}/"):
        if read(f"{group}/memory.max").strip() not in ("", "max") and read(f"{group}/memory.oom.group").strip() == "1":
            return group
        group = os.path.dirname(group)
    return None


def step_out(pid):
    """Move this watcher to the group of what started the agent, so that the agent's limit does not end it."""
    write(f"{FS}{cgroup(int(stat(pid)[1]))}/cgroup.procs", os.getpid())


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


def remaining():
    """Seconds that the user manager still has for its answers."""
    if (seconds := STARTED + BUS_WAIT - time.monotonic()) <= 0:
        raise subprocess.TimeoutExpired("the user manager", BUS_WAIT)
    return seconds


def bus(*command):
    return subprocess.run(command, check=True, timeout=remaining(), capture_output=True, text=True,
                          env={"DBUS_SESSION_BUS_ADDRESS": f"unix:path={BUS}", "XDG_RUNTIME_DIR": os.path.dirname(BUS)}).stdout


def manager(method, *arguments):
    bus("/usr/bin/busctl", "--user", "call", "org.freedesktop.systemd1", "/org/freedesktop/systemd1",
        "org.freedesktop.systemd1.Manager", method, *map(str, arguments))


def owner(origin):
    """The unit of the user manager that the agent must not leave, because it ends its own processes or limits their memory."""
    found = re.match(rf"(.*/user@{os.getuid()}\.service/(?:[^/]+/)*?([^/]+\.(service|scope)))(?:/|$)", origin)
    # Herdr, for one, keeps its terminals with KillMode=process.
    return found[2] if found and (
        read(f"{FS}{found[1]}/memory.max").strip() not in ("", "max") or
        found[3] == "service" and bus("/usr/bin/systemctl", "--user", "show", "-P", "KillMode", found[2]).strip() not in ("process", "none")) else None


def attach(scope, pids):
    try:
        manager("AttachProcessesToUnit", "ssau", scope, "", len(pids), *pids)
    except subprocess.CalledProcessError:  # one process that has ended fails the whole call
        if half := len(pids) // 2:
            attach(scope, pids[:half])
            attach(scope, pids[half:])


def scope(name, values):
    """A group from the user's service manager, which can take a process over from a group of root."""
    properties = [("PIDs", "au", 1, name.split("-")[2]), ("Delegate", "b", "true"), ("CollectMode", "s", "inactive-or-failed")]
    properties += [(key, "t", value) for key, value in values.items()]
    if values:
        properties.append(("OOMPolicy", "s", "kill"))
    manager("StartTransientUnit", "ssa(sv)a(sa(sv))", f"{name}.scope", "fail", len(properties), *sum(properties, ()), 0)
    while not (group := place(name)):
        time.sleep(min(0.01, remaining()))
    return group


def reason(error):
    if isinstance(error, subprocess.TimeoutExpired):
        return f"the user manager did not answer in {BUS_WAIT} s"
    return (getattr(error, "stderr", None) or f"{type(error).__name__}: {error}").strip()


def enter(name):
    """Move the agent, then its descendants in the group it leaves. What the agent starts later is already inside.

    Returns the agent's group, why no memory limit covers it, and how many earlier processes are outside the limit."""
    pid = int(name.split("-")[2])
    origin = cgroup(pid)
    base = FS + origin
    if not alive(name):
        raise ProcessLookupError("the agent has ended")
    for one in sorted(tree({pid}, parents()) - {os.getpid()}, key=pid.__ne__):  # the agent first: what it starts inherits
        with contextlib.suppress(OSError, ValueError):  # it has ended meanwhile or runs as another user
            if int(read(f"/proc/{one}/oom_score_adj")) < OOM_SCORE_ADJ:
                write(f"/proc/{one}/oom_score_adj", OOM_SCORE_ADJ)
    writable = os.access(f"{base}/cgroup.procs", os.W_OK)
    group, problem, values = None, "", {}
    try:
        values = limits()
    except Exception as error:  # the agent still gets its group, without a limit
        problem = reason(error)
    wanted = values or problem
    try:
        if any(part.startswith(SESSION) for part in origin.split("/")):
            problem = problem or "the session that started it has none"
        elif values and (run := RUN.fullmatch(origin)):
            step_out(pid)
            if f"{cgroup('self')}/".startswith(f"{run[1]}/"):
                raise OSError("the watcher cannot leave the group of the measured run")
            for file, value in (("oom.group", 1), ("swap.max", values["MemorySwapMax"]), ("high", values["MemoryHigh"]), ("max", values["MemoryMax"])):
                write(f"{FS}{run[1]}/memory.{file}", value)
        elif values and (unit := owner(origin)):
            problem = f"it runs in {unit}, which ends or limits its own processes"
        elif values or not writable:
            group = scope(name, values)
    except subprocess.TimeoutExpired:  # the scope may still come, so make no other group; a later event starts its watcher
        raise
    except Exception as error:
        problem = reason(error)
        if not writable:
            return None, problem, 0
    if not group:
        group = checked(f"{base}/{name}")
        os.mkdir(group)
        try:
            write(f"{group}/cgroup.procs", pid)
        except OSError:
            os.rmdir(group)
            raise

    def outside():
        """Any other group belongs to someone else: an inner agent, or a job in a scope of its own."""
        parent = parents()
        own = tree({pid}, parent)
        # An inner agent gets a group through its own hook, perhaps at this moment.
        inner = tree({one for one in own - {pid} if is_agent(one)}, parent)
        return [one for one in own - inner - {os.getpid()} if cgroup(one) == origin and stat(one)[0] not in "ZX"]
    with contextlib.suppress(subprocess.TimeoutExpired):  # the agent is inside and gets its watcher anyway
        for _ in range(3):
            if not (late := outside()):
                break
            if group.endswith(".scope"):
                attach(f"{name}.scope", late)
                continue
            for one in late:
                with contextlib.suppress(OSError):  # it has ended meanwhile
                    write(f"{group}/cgroup.procs", one)
    if not limited(pid):
        return group, (problem or "the memory controller is not available") if wanted else "", 0
    parent, own, one = parents(), set(), os.getppid()
    while one and one != pid:  # the hook itself is about to end
        own.add(one)
        one = parent.get(one, 0)
    return group, "", sum(not limited(one) for one in outside() if one not in own)


def terminal(pid):
    """The agent's own terminal, opened anew so that writing never blocks and the agent's descriptor stays as it is."""
    for number in (2, 1, 0):
        with contextlib.suppress(OSError):
            fd = os.open(f"/proc/{pid}/fd/{number}", os.O_WRONLY | os.O_NOCTTY | os.O_NONBLOCK)
            if os.isatty(fd) and os.fstat(fd).st_rdev == int(stat(pid)[4]):
                return fd
            os.close(fd)
    return None


def outcome(agent, group):
    """Wait for the agent's end. The kernel's counters are read at once, but the group may go even before that: then they are "lost"."""
    waiting, seen, events, ended = select.poll(), {"memory.max": read(f"{group}/memory.max")}, None, False
    waiting.register(agent, select.POLLIN)
    with contextlib.suppress(OSError):
        events = os.open(f"{group}/memory.events", os.O_RDONLY)
        waiting.register(events, select.POLLPRI)
    while True:
        if events is not None:
            try:
                seen.update(line.split() for line in os.pread(events, 4096, 0).decode().splitlines())
            except OSError:  # the group is gone
                waiting.unregister(events)
                events, seen["lost"] = None, True
        if ended:
            return seen
        ended = any(fd == agent for fd, _ in waiting.poll())


def ran_out(unit):
    """Whether the user manager ended this scope for lack of memory. It forgets the scope at once, so its journal entry tells.

    It wrote the entry before it removed the group, and the journal keeps the order: the entry sent here ends the search.
    Without --no-tail, systemd before 259 skips the first of two entries that arrive together."""
    with contextlib.suppress(OSError):
        with socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM) as journal:
            journal.settimeout(RESULT_WAIT)
            journal.sendto(f"MESSAGE={unit} was gone before its counters were read\nSYSLOG_IDENTIFIER=subyard-agent-processes\nPRIORITY=6\n"
                           f"USER_UNIT={unit}\nUNIT_RESULT=unknown\n".encode(), "/run/systemd/journal/socket")
        with subprocess.Popen(["/usr/bin/journalctl", "-q", "-f", "--no-tail", "-o", "json", "--output-fields=UNIT_RESULT", f"USER_UNIT={unit}",
                               "UNIT_RESULT=oom-kill", "UNIT_RESULT=unknown"], stdout=subprocess.PIPE, stderr=subprocess.DEVNULL) as entries:
            first = entries.stdout.readline() if select.select([entries.stdout], [], [], RESULT_WAIT)[0] else b""
            entries.kill()
        return b'"oom-kill"' in first
    return False


def watch(name):
    pid = int(name.split("-")[2])
    agent, server, screen = os.pidfd_open(pid), is_server(pid), terminal(pid)
    load_rules()
    problem, outside = "", 0
    try:
        # A group is there already when an earlier watcher has died or the user manager answered too late for it.
        if group := place(name):
            with contextlib.suppress(OSError):
                step_out(pid)
        else:
            group, problem, outside = enter(name)
    except Exception as error:
        group, problem = None, reason(error)
    notice = f"this session has no memory limit: {problem}" if problem else \
        f"{outside} processes started before the hook are outside its memory limit" if outside else ""
    if notice:
        log(f"{name}: {notice}")
        with contextlib.suppress(OSError):  # the hook hands this to the client, unless it has given up waiting
            os.write(1, json.dumps({"systemMessage": f"Subyard: {notice}"}).encode())
    os.close(1)  # the hook waits for this
    if not group:
        return
    own = sum(part.startswith(MARK) for part in group.split("/")) == 1  # the limit of an inner agent belongs to the outer one
    seen = outcome(agent, limited(pid) if own else None)
    end, killed = "", int(seen.get("oom_kill", 0))
    if killed or "lost" in seen and group.endswith(".scope") and ran_out(os.path.basename(group)):
        limit = f"its memory limit of {int(seen['memory.max']) >> 20} MiB"
        if int(seen.get("oom", 0)):  # this alone ends nothing, but tells whose memory ran out
            end = f"ended by {limit}"
        else:
            end = "ended because the whole machine ran out of memory" if killed else f"ended because memory ran out, by {limit} or on the whole machine"
        log(f"{name}: {end}")
    if screen is not None:
        if end:
            with contextlib.suppress(OSError):  # the terminal is gone or stopped
                os.write(screen, f"\r\nSubyard: this session and all it had started {end}.\r\n".encode())
        os.close(screen)
    if server:  # what its sessions left stays, and so does a daemon that replaced it
        return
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
    if not pid:
        return
    name, verbs = identity(pid), []
    if place(name):
        if not watched(name, parents()):
            verbs.append("watch")
        # One app-server can serve several conversations, so /clear in one ends nothing there.
        if source == "clear" and "app-server" not in command(pid) and not is_server(pid):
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
        if select.select([worker.stdout], [], [], HOOK_WAIT)[0]:
            sys.stdout.write(os.read(worker.stdout.fileno(), 4096).decode())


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
    parent, wanted = parents(), True
    try:
        wanted = limits()
    except Exception as error:
        print(f"new sessions get no memory limit: {reason(error)}")
    for pid in sorted(filter(is_agent, parent)):
        unlimited = "" if limited(pid) else "; no memory limit" if wanted else "; memory limit switched off"
        if is_server(pid):
            print(f"agent {pid}: shared by its sessions, not owned{unlimited}")
        elif place(identity(pid)):
            print(f"agent {pid}: " + ("owned; what it leaves ends with it" if watched(identity(pid), parent) else
                                      "not owned; its watcher has died, /clear or resume starts a new one") + unlimited)
        elif not is_agent(parent[pid]):
            print(f"agent {pid}: not owned; it uses a shared server, is older than this feature or got no cgroup at its start{unlimited}")
    count = 0
    for count, (pid, source) in enumerate(left(), 1):
        age = (boot_ticks() - int(stat(pid)[19])) // CLOCK
        print(f"left {pid}: from {source}, {age // 60} min, {' '.join(command(pid))[:100]}")
    print(f"{count} left; end one with: kill PID")
    with contextlib.suppress(OSError, subprocess.SubprocessError):
        journal = subprocess.run(["/usr/bin/journalctl", "-q", "-t", "subyard-agent-processes", "-n", "1000", "-o", "short-iso", "--no-pager"],
                                 capture_output=True, text=True, timeout=5).stdout
        for line in [line for line in journal.splitlines() if ": ended b" in line][-5:]:
            print(f"out of memory: {line}")


def main():
    verb, *arguments = sys.argv[1:] or [""]
    if verb == "status" and not arguments:
        status()
    elif verb == "limits" and not arguments:
        if values := limits():
            print("\n".join(f"{key}={value}" for key, value in {**values, "OOMPolicy": "kill"}.items()))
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
            log(f"{verb}: {type(error).__name__}: {error}")
    else:
        sys.exit(__doc__)


if __name__ == "__main__":
    main()
