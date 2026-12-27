#!/usr/bin/env python3
import contextlib
import importlib.util
import io
import os
from pathlib import Path
import signal
import subprocess
import sys
import tempfile
import time
import unittest
from unittest.mock import patch

SCRIPT = Path(__file__).resolve().parents[1] / "dev/e2e/interrupt-command.py"
spec = importlib.util.spec_from_file_location("interrupt_command", SCRIPT)
interrupt = importlib.util.module_from_spec(spec)
spec.loader.exec_module(interrupt)

# Follows the file of events as `incus monitor` follows the daemon: only what comes after its start.
MONITOR = """#!/usr/bin/env python3
import os, time
open(os.environ["FAKE"] + "/monitor.pid", "w").write(str(os.getpid()))
with open(os.environ["FAKE"] + "/events") as events:
    events.seek(0, 2)
    while True:
        if line := events.readline(): print(line, end="", flush=True)
        else: time.sleep(0.02)
"""
COMMAND = """echo $$ > "$FAKE/command.pid"
change() { printf '{"metadata": {"action": "%s", "source": "/1.0/x"}}\\n' "$1" >> "$FAKE/events"; sleep 0.5; }
"""


class WalkTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        (self.root / "events").touch()
        (self.root / "incus").write_text(MONITOR)
        (self.root / "incus").chmod(0o755)
        environment = patch.dict(os.environ, FAKE=str(self.root), PATH=f"{self.root}:{os.environ['PATH']}")
        environment.start()
        self.addCleanup(environment.stop)

    def command(self, text):
        return ["bash", "-c", COMMAND + text]

    def walk(self, text):
        """Return the output and the refusal of a walk, once none of its processes is left."""
        output, refusal = io.StringIO(), None
        with patch.object(interrupt, "in_guest", return_value=""), contextlib.redirect_stdout(output):
            try:
                interrupt.walk("project", "instance", str(self.root / "log"), 0, self.command(text))
            except SystemExit as error:
                refusal = str(error)
        self.nothing_left()
        return output.getvalue(), refusal

    def nothing_left(self):
        for name in ("monitor.pid", "command.pid"):
            with self.assertRaises(ProcessLookupError, msg=name):
                os.kill(int((self.root / name).read_text()), 0)

    def test_every_change_is_cut_until_the_command_finishes(self):
        output, refusal = self.walk("change a; change b; change a")
        self.assertIsNone(refusal)
        self.assertIn("cuts=3 finished_first=0", output)

    def test_a_command_that_ignores_the_only_interruption_fails(self):
        output, refusal = self.walk("trap '' INT; change a")
        self.assertEqual(refusal, "no interruption took effect")
        self.assertIn("not cut, the command finished first: a /1.0/x #1", output)

    def test_a_command_without_changes_fails(self):
        self.assertEqual(self.walk("true")[1], "the command made no change in Incus")

    def test_a_change_at_the_end_is_counted_apart(self):
        output, refusal = self.walk("change a; trap '' INT; change b")
        self.assertIsNone(refusal)
        self.assertIn("not cut, the command finished first: b /1.0/x #1", output)
        self.assertIn("cuts=1 finished_first=1", output)

    def test_a_repeat_that_fails_is_a_finding(self):
        output, refusal = self.walk('[ ! -e "$FAKE/seen" ] || { echo refused; exit 3; }; : > "$FAKE/seen"; change a')
        self.assertIn("cut 1 at", output)
        self.assertIn("failed with status 3", refusal)
        self.assertIn("| refused", refusal)

    def test_an_attempt_without_a_cut_is_bounded(self):
        with patch.object(interrupt, "ATTEMPT_LIMIT", 1):
            self.assertIn("did not finish in 1 s", self.walk("sleep 60")[1])

    def test_a_command_that_does_not_stop_is_bounded(self):
        with patch.object(interrupt, "STOP_LIMIT", 1):
            self.assertIn("did not stop after", self.walk("trap '' INT; change a; sleep 60")[1])

    def test_a_signal_ends_the_command_and_the_monitor(self):
        for number in (signal.SIGTERM, signal.SIGHUP, signal.SIGINT):
            with self.subTest(number):
                (self.root / "command.pid").unlink(missing_ok=True)
                process = subprocess.Popen([sys.executable, "-B", str(SCRIPT), "walk", "project", "instance",
                                            str(self.root / "log"), "0", "--", *self.command("sleep 60")])
                deadline = time.monotonic() + 20
                while not (self.root / "command.pid").exists() and time.monotonic() < deadline:
                    time.sleep(0.05)
                time.sleep(0.2)
                process.send_signal(number)
                self.assertEqual(process.wait(timeout=20), 128 + number)
                self.nothing_left()


unittest.main()
