#!/usr/bin/env python3
"""Own one host-free check's session, including orphaned/detached descendants."""
import ctypes
import os
from pathlib import Path
import signal
import subprocess
import sys
import time

libc = ctypes.CDLL(None, use_errno=True)


def send(pid, signum, group=False):
    try:
        (os.killpg if group else os.kill)(pid, signum)
    except ProcessLookupError:
        pass


def finish(code):
    if code < 0:
        if -code != signal.SIGKILL:
            signal.signal(-code, signal.SIG_DFL)
        os.kill(os.getpid(), -code)
    sys.exit(code)


def command_line(pid):
    try:
        with open(f"/proc/{pid}/cmdline", "rb") as stream:
            return stream.read(512).replace(b"\0", b" ").decode(errors="replace").strip()
    except OSError:
        return "<unavailable>"


def main(owner):
    children = Path(f"/proc/self/task/{os.getpid()}/children")
    children.read_text()  # Refuse before launching anything if descendant tracking is unavailable.
    # Linux subreapers adopt double-forked and setsid children when their owner exits.
    if libc.prctl(36, 1, 0, 0, 0):  # PR_SET_CHILD_SUBREAPER
        raise OSError(ctypes.get_errno(), "could not own test descendants")
    stopped = []

    def stop(signum, _frame):
        if not stopped:
            stopped.append(signum)

    for signum in (signal.SIGINT, signal.SIGTERM):
        signal.signal(signum, stop)
    process = subprocess.Popen(sys.argv[1:], start_new_session=True, close_fds=False,
                               env={**os.environ, "SUBYARD_TEST_PROCESS_OWNER": str(os.getpid())})
    deadline = None
    sent = set()
    leaked = False
    while True:
        code = process.poll()
        live = []
        for pid in map(int, children.read_text().split()):
            if pid == process.pid:
                live.append(pid)
            elif os.waitpid(pid, os.WNOHANG)[0] == 0:
                live.append(pid)
        if not live:
            break
        if os.getppid() != owner:
            stop(signal.SIGTERM, None)
        if code is not None or stopped:
            if deadline is None:
                # Allow naturally finishing children to drain before declaring a leak.
                deadline = time.monotonic() + (0 if stopped else 1)
            if time.monotonic() >= deadline:
                if not stopped and not leaked:
                    print("test left live background processes; stopping them", file=sys.stderr)
                    leaked = True
                for pid in live:
                    if pid not in sent:
                        if leaked:
                            print(f"  PID {pid}: {command_line(pid)!r}", file=sys.stderr)
                        signum = stopped[0] if stopped and pid == process.pid else signal.SIGTERM
                        send(pid, signum, pid == process.pid)
                        sent.add(pid)
                    if time.monotonic() >= deadline + 5:
                        send(pid, signal.SIGKILL)
        time.sleep(.02)
    code = process.wait()
    return -stopped[0] if stopped else code or int(leaked)


if __name__ == "__main__":
    signal.signal(signal.SIGCHLD, signal.SIG_DFL)
    caller = os.getppid()
    # nohup deliberately keeps the run alive after its launching shell exits.
    watch_caller = signal.getsignal(signal.SIGHUP) != signal.SIG_IGN
    if watch_caller and libc.prctl(1, signal.SIGTERM, 0, 0, 0):  # PR_SET_PDEATHSIG
        raise OSError(ctypes.get_errno(), "could not watch test caller")
    # Keep the watchdog outside the visible runner's group so SIGKILL of that
    # runner (or its whole group) cannot remove the only cleanup owner.
    owner = os.getpid()
    watchdog = os.fork()
    if watchdog:
        for signum in (signal.SIGINT, signal.SIGTERM):
            signal.signal(signum, lambda number, _frame: send(watchdog, number))
        if watch_caller and os.getppid() != caller:
            send(watchdog, signal.SIGTERM)
        _, status = os.waitpid(watchdog, 0)
        finish(os.waitstatus_to_exitcode(status))
    os.setsid()
    finish(main(owner))
