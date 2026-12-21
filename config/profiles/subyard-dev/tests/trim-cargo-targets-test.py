#!/usr/bin/env python3
import argparse
import fcntl
import importlib.util
import io
import os
from pathlib import Path
import tempfile
import time
import unittest
from contextlib import redirect_stdout
from unittest.mock import patch

spec = importlib.util.spec_from_file_location(
    "trim", Path(__file__).resolve().parents[1] / "trim-cargo-targets.py"
)
trim = importlib.util.module_from_spec(spec)
spec.loader.exec_module(trim)

TAG = trim.SIGNATURE + "\n# This file is a cache directory tag created by cargo.\n"
MIB = 1024 * 1024


def target(path):
    path.mkdir(parents=True)
    (path / "CACHEDIR.TAG").write_text(TAG)
    return path


def unit(target_dir, relative, age, size=MIB, lock=".cargo-lock"):
    """A Cargo profile directory whose build outputs are `age` seconds old."""
    directory = target_dir / relative
    (directory / "deps").mkdir(parents=True)
    (directory / lock).touch()
    artifact = directory / "deps" / "libcrate.rlib"
    artifact.write_bytes(b"x" * size)
    when = time.time() - age
    for path in (artifact, directory / "deps", directory):
        os.utime(path, (when, when))
    return artifact


def run(roots, limit):
    with redirect_stdout(io.StringIO()) as output:
        summary = trim.trim([str(root) for root in roots], limit)
    return summary, output.getvalue()


class TrimCargoTargetsTest(unittest.TestCase):
    def test_oldest_first_to_watermark(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as tmp:
            workspaces, cache = Path(tmp) / "workspaces", Path(tmp) / "cache"
            first = target(workspaces / "project" / "src" / "target")
            second = target(cache / "subyard" / "e87e")
            oldest = unit(first, "debug", 9 * 3600)
            older = unit(first, "x86_64-unknown-linux-musl/release", 8 * 3600)
            old = unit(second, "debug", 7 * 3600, lock=".cargo-build-lock")
            fifo = unit(first, "fifo", 10 * 3600, size=64)  # Oldest, but its lock is a FIFO.
            os.mkfifo(fifo.parent.parent / ".cargo-artifact-lock")
            os.utime(fifo.parent.parent, (time.time() - 10 * 3600,) * 2)
            linked_root = Path(tmp) / "linked-root"
            linked_root.symlink_to(workspaces)
            (first / "doc").mkdir()
            unlocked = first / "doc" / "index.html"  # Counts toward usage only.
            unlocked.write_bytes(b"x" * 64)
            deep = target(workspaces / "a" / "b" / "c" / "d" / "e" / "f" / "g")
            beyond = unit(deep, "debug", 10 * 3600)
            untagged = workspaces / "other" / "target"
            untagged.mkdir(parents=True)
            foreign = unit(untagged, "debug", 10 * 3600)

            summary, _ = run([workspaces, cache], 4 * MIB)
            self.assertEqual(summary["removed"], 0)
            summary, output = run([linked_root, workspaces, cache, Path(tmp) / "missing"], int(2.4 * MIB))
            self.assertEqual((summary["removed"], summary["errors"]), (2, 1))
            self.assertTrue(fifo.exists())
            self.assertFalse(oldest.exists() or older.exists())
            self.assertTrue((first / "debug" / ".cargo-lock").is_file())
            self.assertFalse((first / "debug" / "deps").exists())
            self.assertTrue(old.exists() and unlocked.exists())
            self.assertTrue(beyond.exists() and foreign.exists())
            self.assertIn("skipping root " + str(linked_root), output)
            self.assertIn("cargo target trim: 2 targets, 4 units", output)

    def test_busy_fresh_links_and_devices_are_kept(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as tmp:
            root = Path(tmp) / "workspaces"
            cargo = target(root / "project" / "target")
            busy = unit(cargo, "debug", 9 * 3600)
            fresh = unit(cargo, "release", 60)
            stale = unit(cargo, "check", 9 * 3600)
            outside = target(Path(tmp) / "outside" / "target")
            victim = unit(outside, "debug", 9 * 3600)
            (root / "linked").symlink_to(outside.parent)
            (cargo / "check" / "deps" / "escape").symlink_to(victim.parent)
            mounted = cargo / "check" / "mnt"
            mounted.mkdir()
            (mounted / "kept").write_bytes(b"keep")
            when = time.time() - 9 * 3600
            for path in (cargo / "check" / "deps" / "escape", cargo / "check" / "deps", cargo / "check"):
                os.utime(path, (when, when), follow_symlinks=False)
            mount = mounted.stat().st_ino
            real_stat, real_fstat = os.stat, os.fstat

            def remount(info):
                if info.st_ino != mount:
                    return info
                fields = list(info)
                fields[2] += 1  # st_dev of another filesystem
                return os.stat_result(fields, {name: getattr(info, name) for name in (
                    "st_atime", "st_mtime", "st_ctime", "st_blocks")})

            lock = os.open(cargo / "debug" / ".cargo-lock", os.O_RDONLY)
            try:
                fcntl.flock(lock, fcntl.LOCK_EX)
                with patch.object(trim.os, "stat", side_effect=lambda *a, **k: remount(real_stat(*a, **k))), \
                        patch.object(trim.os, "fstat", side_effect=lambda fd: remount(real_fstat(fd))):
                    summary, _ = run([root], 1)
            finally:
                os.close(lock)
            self.assertEqual((summary["busy"], summary["fresh"], summary["removed"]), (1, 1, 1))
            self.assertTrue(busy.exists() and fresh.exists() and victim.exists())
            self.assertFalse(stale.exists())
            self.assertEqual((mounted / "kept").read_bytes(), b"keep")

    def test_unit_changed_during_pass_is_kept(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as tmp:
            root = Path(tmp) / "workspaces"
            cargo = target(root / "project" / "target")
            artifact = unit(cargo, "debug", 9 * 3600)
            trim_unit = trim.trim_unit

            def build_between_scan_and_trim(*args):
                os.utime(artifact, None)  # A build refreshes an output after the scan.
                return trim_unit(*args)

            with patch.object(trim, "trim_unit", side_effect=build_between_scan_and_trim):
                summary, _ = run([root], 1)
            self.assertEqual((summary["changed"], summary["removed"]), (1, 0))
            self.assertTrue(artifact.exists())

    def test_limits(self):
        self.assertEqual(trim.limit_bytes("30G"), 30 * 1024**3)
        for invalid in ("0", "-1", "1.5G", "30GB", "", "1\n"):
            with self.assertRaises(argparse.ArgumentTypeError):
                trim.limit_bytes(invalid)


if __name__ == "__main__":
    unittest.main()
