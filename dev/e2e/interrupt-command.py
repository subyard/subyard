#!/usr/bin/env python3
"""Interrupt a yard command while it installs packages in a guest, then prove that nothing is left.

usage: interrupt-command.py int|term|hangup PROJECT INSTANCE LOG LEFTOVER_SECONDS -- COMMAND...
LEFTOVER_SECONDS is 0 when the command itself must wait for all of its work.
"""
import os
import pty
import signal
import subprocess
import sys
import time


# The yard's own package timers are not work of the command.
GUEST_WORK = """for pid in $(pgrep -x 'apt-get|dpkg|apt'); do
  grep -q 'apt-daily\\|unattended' "/proc/$pid/cgroup" 2>/dev/null || ps -o pid=,stat=,args= -p "$pid"
done
systemctl is-active --quiet subyard-guest-work.scope && echo 'the work scope is active'
true"""


def guest_work(project, instance):
    result = subprocess.run(
        ["sudo", "-n", "/usr/bin/incus", "exec", instance, "--project", project, "--",
         "sh", "-c", GUEST_WORK],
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
    while "apt" not in guest_work(project, instance):
        drain(terminal, output)
        done, status = os.waitpid(child, os.WNOHANG)
        if done:
            sys.exit(f"the command ended before it installed guest packages: status {status}")
        if time.monotonic() > deadline:
            os.kill(child, signal.SIGTERM)
            sys.exit("the command installed no guest packages in time")
        time.sleep(0.2)
    started = time.monotonic()
    if kind == "int":
        os.write(terminal, b"\x03")
    elif kind == "term":
        os.kill(child, signal.SIGTERM)
    else:
        # The last reference to the terminal: the kernel hangs up the session.
        os.close(terminal)
    while True:
        if kind != "hangup":
            drain(terminal, output)
        done, status = os.waitpid(child, os.WNOHANG)
        if done:
            break
        if time.monotonic() - started > 120:
            sys.exit(f"the command did not stop; still running: {host_work(child, instance)}")
        time.sleep(0.05)
    stopped = time.monotonic()
    if status == 0:
        sys.exit("the interrupted command reported success")
    if kind != "hangup":
        drain(terminal, output)
    while True:
        left = host_work(child, instance)
        if work := guest_work(project, instance):
            left.append("guest: " + work)
        if not left:
            break
        if time.monotonic() - stopped >= float(limit):
            sys.exit(f"work survived the command: {left}")
        time.sleep(0.5)
    print(f"evidence: signal={kind} stopped_in={stopped - started:.1f}s "
          f"nothing_left_after={time.monotonic() - stopped:.1f}s status={status}")


main()
