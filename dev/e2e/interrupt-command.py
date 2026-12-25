#!/usr/bin/env python3
"""Interrupt a yard command while it installs packages in a guest, then prove that nothing is left.

usage: interrupt-command.py int|int-created|int-twice|term|hangup PROJECT INSTANCE LOG LEFTOVER_SECONDS -- COMMAND...
The signal waits until dpkg has unpacked packages that it has not configured yet.
int-created presses Ctrl+C as soon as the instance exists, before its first start.
int-twice makes the guest work ignore TERM and presses Ctrl+C again when the command offers it, so
that `incus exec` is killed instead of asked.
LEFTOVER_SECONDS is 0 when the command itself must wait for all of its work.
"""
import os
import pty
import signal
import subprocess
import sys
import time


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


def created(project, instance):
    return subprocess.run(
        ["sudo", "-n", "/usr/bin/incus", "config", "get", instance, "volatile.uuid", "--project", project],
        stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True).stdout.strip()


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


def main():
    kind, project, instance, log, limit = sys.argv[1:6]
    command = sys.argv[7:]
    if sys.argv[6] != "--" or not command:
        sys.exit(__doc__)
    child, terminal = pty.fork()
    if child == 0:
        os.execvp(command[0], command)
    os.set_blocking(terminal, False)
    output = open(log, "wb")
    deadline = time.monotonic() + 1800
    while True:
        if kind == "int-created":
            if created(project, instance):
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
        if time.monotonic() - started > 120:
            sys.exit(f"the command did not stop; still running: {host_work(child, instance)}")
        time.sleep(0.05)
    stopped = time.monotonic()
    if status == 0:
        sys.exit("the interrupted command reported success")
    if not pressed_again:
        sys.exit("the command ended without offering the second Ctrl+C")
    if kind != "hangup":
        drain(terminal, output)
    while True:
        left = host_work(child, instance)
        if work := in_guest(project, instance, GUEST_WORK):
            left.append("guest: " + work)
        if not left:
            break
        if time.monotonic() - stopped >= float(limit):
            sys.exit(f"work survived the command: {left}")
        time.sleep(0.5)
    print(f"evidence: signal={kind} stopped_in={stopped - started:.1f}s "
          f"nothing_left_after={time.monotonic() - stopped:.1f}s status={os.waitstatus_to_exitcode(status)}")


main()
