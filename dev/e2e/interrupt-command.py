#!/usr/bin/env python3
"""Interrupt a yard command while it installs packages in a guest, then prove that nothing is left.

usage: interrupt-command.py int|int-created|int-twice|term|hangup|walk PROJECT INSTANCE LOG LEFTOVER_SECONDS -- COMMAND...
The signal waits until dpkg has unpacked packages that it has not configured yet.
int-created presses Ctrl+C when LOG.held exists: the first start of a created instance is held there.
int-twice makes the guest work ignore TERM and presses Ctrl+C again when the command offers it, so
that `incus exec` is killed instead of asked.
walk presses Ctrl+C at every change the command makes in Incus and repeats it, or runs the
continuation it names, until it finishes; see walk().
LEFTOVER_SECONDS is 0 when the command itself must wait for all of its work.
"""
import json
import os
import pty
import re
import select
import shlex
import signal
import subprocess
import sys
import time
from collections import Counter

STOP_LIMIT, ATTEMPT_LIMIT = 120, 1800

# The yard's own package timers are not work of the command. An ended process may stay as Z.
GUEST_WORK = """for pid in $(pgrep -x 'apt-get|dpkg|apt'; pgrep -f '[d]eaf-fixture'); do
  grep -q 'apt-daily\\|unattended' "/proc/$pid/cgroup" 2>/dev/null \\
    || ps -o pid=,stat=,args= -p "$pid" | grep -v '^ *[0-9]* Z'
done
systemctl is-active --quiet subyard-guest-work.scope && echo 'the work scope is active'
true"""
# Holds dpkg still while packages are unfinished, so they are when the signal arrives. The stop of
# the work scope ends a held process too.
HOLD_PACKAGES = """held=
for pid in $(pgrep -x dpkg); do
  grep -q 'apt-daily\\|unattended' "/proc/$pid/cgroup" 2>/dev/null || { kill -STOP "$pid" && held="$held $pid"; }
done
[ -n "$held" ] || exit 0
if [ -n "$(dpkg --audit 2>/dev/null)" ]; then echo held; else kill -CONT $held; fi"""
# A process of the work that ignores TERM keeps the stop open until systemd kills it.
DEAF = """group=/sys/fs/cgroup$(systemctl show -P ControlGroup subyard-guest-work.scope)/cgroup.procs
setsid sh -c 'trap "" HUP INT TERM; while :; do sleep 1; done' deaf-fixture </dev/null >/dev/null 2>&1 &
echo $! > "$group" && echo started"""


def in_guest(project, instance, text):
    result = subprocess.run(
        ["sudo", "-n", "/usr/bin/incus", "exec", instance, "--project", project, "--", "sh", "-c", text],
        stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True)
    return result.stdout.strip()


def host_work(session, instance):
    """Living processes of the command's session, and any incus exec into the yard."""
    found = []
    for name in os.listdir("/proc"):
        if not name.isdigit():
            continue
        try:
            with open(f"/proc/{name}/stat") as stat:
                fields = stat.read().rsplit(") ", 1)[1].split()
            with open(f"/proc/{name}/cmdline", "rb") as cmdline:
                arguments = cmdline.read().decode(errors="replace").split("\0")
        except OSError:
            continue
        if fields[0] not in "ZX" and (int(fields[3]) == session or {"exec", instance} <= set(arguments)):
            found.append(f"{name} {' '.join(arguments)[:200]}")
    return found


def drain(terminal, output):
    """Keep the terminal readable, so the command never blocks on its output."""
    try:
        while block := os.read(terminal, 65536):
            output.write(block)
            output.flush()
    except (BlockingIOError, OSError):
        pass


def left_after(session, project, instance, limit):
    """Wait until nothing of a stopped command is left; return what is left after limit seconds."""
    stopped = time.monotonic()
    while True:
        left = host_work(session, instance)
        if work := in_guest(project, instance, GUEST_WORK):
            left.append("guest: " + work)
        if not left or time.monotonic() - stopped >= limit:
            return left
        time.sleep(0.5)


class Changes:
    """The changes in Incus, as "action source", from its lifecycle events."""
    # These events change no Incus object.
    READS = re.compile(r"instance-(exec|console|file|log|metadata|ready|agent)|.*-retrieved$")

    def __init__(self):
        self.monitor, self.partial = None, b""

    def new(self):
        if self.monitor is None or self.monitor.poll() is not None:  # a restart of Incus ends the monitor
            self.monitor, self.partial = subprocess.Popen(
                ["incus", "monitor", "--type=lifecycle", "--format=json", "--all-projects"],
                stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL), b""
            os.set_blocking(self.monitor.stdout.fileno(), False)
            time.sleep(1)
        while block := self.monitor.stdout.read():
            self.partial += block
        *lines, self.partial = self.partial.split(b"\n")
        events = [json.loads(line)["metadata"] for line in lines if line.strip()]
        return [f"{event['action']} {event['source']}" for event in events if not self.READS.match(event["action"])]


def continuation(text, command):
    """The command that the stopped one names, or the same command again."""
    if resume := re.findall(r"^\s*(\S+ _uninstall-resume \S+)\s*$", text, re.M):
        return [*shlex.split(resume[-1]), "--yes"]
    if named := re.findall(r"to continue, run: (.+?)\s*$", text, re.M):
        named = [command[0], *shlex.split(named[-1])[1:]]
        return named if "--yes" in named else [*named, "--yes"]
    return command


def spawn(command):
    child, terminal = pty.fork()
    if child == 0:
        try:
            os.execvp(command[0], command)
        except OSError as error:
            print(error, flush=True)
        finally:
            os._exit(127)
    os.set_blocking(terminal, False)
    return child, terminal


def stop(session, terminal, output):
    """End a command that is still running, and what is left of its session."""
    deadline = time.monotonic() + 60
    try:
        os.kill(session, signal.SIGTERM)
        while not os.waitpid(session, os.WNOHANG)[0] and time.monotonic() < deadline:
            drain(terminal, output)
            time.sleep(0.1)
    except (ProcessLookupError, ChildProcessError):
        pass  # The command itself has ended.
    for process in host_work(session, None):
        try:
            os.kill(int(process.split()[0]), signal.SIGKILL)
        except OSError:
            pass


def walk(project, instance, log, limit, command):
    """Interrupt the command at the first change that no attempt showed before, and repeat it.

    A change is known by its action, its source and how often this attempt has made it. A repeat makes
    some changes again; those pass, so every cut adds a change and the walk ends."""
    changes, passed, cuts, repeat, started = Changes(), set(), [], command, time.monotonic()
    running = terminal = None
    with open(log, "wb") as output:
        try:
            while True:
                changes.new()  # What followed the last cut was not walked.
                shown, seen, fresh, cut_at = output.tell(), Counter(), [], None
                attempt = time.monotonic()
                running, terminal = child, _ = spawn(repeat)
                done = status = 0
                while not done:
                    select.select([terminal, changes.monitor.stdout], [], [], 0.2)
                    drain(terminal, output)
                    done, status = os.waitpid(child, os.WNOHANG)
                    for change in changes.new():
                        seen[change] += 1
                        if (change, seen[change]) not in passed:
                            fresh.append((change, seen[change]))
                    if fresh and not cut_at and not done:
                        cut_at = time.monotonic()
                        os.write(terminal, b"\x03")
                    if cut_at and time.monotonic() - cut_at > STOP_LIMIT:
                        sys.exit(f"the command did not stop after {fresh[0]}; still running: {host_work(child, instance)}")
                    if not cut_at and time.monotonic() - attempt > ATTEMPT_LIMIT:
                        sys.exit(f"the command did not finish in {ATTEMPT_LIMIT} s: {shlex.join(repeat)}")
                drain(terminal, output)
                os.close(terminal)
                with open(log, "rb") as text:
                    text.seek(shown)
                    text = text.read().decode(errors="replace")
                if status == 0:
                    break
                if not cut_at:
                    sys.exit(f"the repeated command failed with status {os.waitstatus_to_exitcode(status)}: {shlex.join(repeat)}\n"
                             + "".join(f"  cut {number}: {name}\n" for number, name in enumerate(cuts, 1))
                             + "".join("  | " + line + "\n" for line in text.splitlines()[-40:]))
                passed.add(fresh[0])
                cuts.append("{} #{}".format(*fresh[0]))
                print(f"cut {len(cuts)} at {time.monotonic() - started:.0f}s: {cuts[-1]}", flush=True)
                if left := left_after(child, project, instance, limit):
                    sys.exit(f"work survived the command after {cuts[-1]}: {left}")
                repeat = continuation(text, command)
            running = None
        finally:
            if running:
                stop(running, terminal, output)
            if changes.monitor:
                changes.monitor.terminate()
                changes.monitor.wait()
                changes.monitor.stdout.close()
    for name in fresh:
        print("not cut, the command finished first: {} #{}".format(*name))
    if not cuts:
        sys.exit("no interruption took effect" if fresh else "the command made no change in Incus")
    print(f"evidence: walk cuts={len(cuts)} finished_first={len(fresh)} seconds={time.monotonic() - started:.0f} "
          f"changes_of_the_last_attempt={sum(seen.values())}")


def end(number, _):
    """Leave through the cleanup of walk(), once."""
    for ignored in (signal.SIGTERM, signal.SIGHUP, signal.SIGINT):
        signal.signal(ignored, signal.SIG_IGN)
    sys.exit(128 + number)


def main():
    kind, project, instance, log, limit = sys.argv[1:6]
    command = sys.argv[7:]
    if sys.argv[6] != "--" or not command:
        sys.exit(__doc__)
    if kind == "walk":
        for number in (signal.SIGTERM, signal.SIGHUP, signal.SIGINT):
            signal.signal(number, end)
        return walk(project, instance, log, float(limit), command)
    child, terminal = spawn(command)
    output = open(log, "wb")
    deadline = time.monotonic() + ATTEMPT_LIMIT
    while True:
        if kind == "int-created":
            if os.path.exists(log + ".held"):
                break
        elif in_guest(project, instance, HOLD_PACKAGES) == "held":
            break
        drain(terminal, output)
        done, status = os.waitpid(child, os.WNOHANG)
        if done:
            sys.exit(f"the command ended before it installed guest packages: status {os.waitstatus_to_exitcode(status)}")
        if time.monotonic() > deadline:
            os.kill(child, signal.SIGTERM)
            sys.exit("the command installed no guest packages in time")
        time.sleep(0.2)
    if kind == "int-twice" and in_guest(project, instance, DEAF) != "started":
        sys.exit("the guest work accepted no process that ignores TERM")
    drain(terminal, output)
    shown = output.tell()
    started = time.monotonic()
    pressed_again = kind != "int-twice"
    if kind.startswith("int"):
        os.write(terminal, b"\x03")
    elif kind == "term":
        os.kill(child, signal.SIGTERM)
    else:
        # The last reference to the terminal: the kernel hangs up the session.
        os.close(terminal)
    while True:
        if kind != "hangup":
            drain(terminal, output)
        if not pressed_again:
            with open(log, "rb") as text:
                text.seek(shown)
                if b"press Ctrl+C again" in text.read():
                    pressed_again = True
                    os.write(terminal, b"\x03")
        done, status = os.waitpid(child, os.WNOHANG)
        if done:
            break
        if time.monotonic() - started > STOP_LIMIT:
            sys.exit(f"the command did not stop; still running: {host_work(child, instance)}")
        time.sleep(0.05)
    stopped = time.monotonic()
    if status == 0:
        sys.exit("the interrupted command reported success")
    if not pressed_again:
        sys.exit("the command ended without offering the second Ctrl+C")
    if kind != "hangup":
        drain(terminal, output)
    if left := left_after(child, project, instance, float(limit)):
        sys.exit(f"work survived the command: {left}")
    print(f"evidence: signal={kind} stopped_in={stopped - started:.1f}s "
          f"nothing_left_after={time.monotonic() - stopped:.1f}s status={os.waitstatus_to_exitcode(status)}")


if __name__ == "__main__":
    main()
