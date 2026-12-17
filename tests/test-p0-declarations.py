#!/usr/bin/env python3
"""Reconcile P0's owner declarations with its real lane inventory."""
from collections import Counter
from pathlib import Path
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "dev"))
import test_declarations as declarations


def main():
    script = ["bash", "dev/e2e/p0-acceptance.sh"]
    listed = subprocess.check_output([*script, "--list-lanes"], cwd=ROOT, text=True).splitlines()
    catalog = declarations.load_core(ROOT)
    entries = [entry for entry in catalog["checks"] if entry["command"][:2] == script]
    lanes = {}
    for entry in entries:
        args = entry["command"][2:]
        assert not args or args[:1] == ["--lane"] and len(args) >= 2, entry["id"]
        lanes[entry["id"]] = args[1] if args else "smoke"
    expected = Counter(row.split("\t")[0] for row in listed if not row.startswith("split-covered\t"))
    actual = Counter(lanes.values())
    assert actual == expected, f"P0 declarations missing {expected - actual} or unexpected {actual - expected}"
    for lane in ("cleanup", "peer-cleanup"):
        assert lane not in actual, f"standalone P0 lane {lane} is still declared"
        # With no slot, even a mistakenly accepted lane cannot allocate VMs.
        refused = subprocess.run([*script, "--lane", lane], cwd=ROOT, text=True, capture_output=True)
        assert refused.returncode == 2 and f"unknown lane '{lane}'" in refused.stderr, refused
    groups = dict(row.split("\t", 1) for row in listed if "\t" in row)
    full, = [entry for entry in entries if lanes[entry["id"]] == "full"]
    assert [lanes[name] for name in catalog["p0_full_order"]] == groups["full"].split(), "full P0 order differs"
    split = [entry for entry in entries if entry["id"] in full["requires"]]
    split_lanes = Counter(lanes[entry["id"]] for entry in split)
    assert split_lanes == Counter(groups["split-covered"].split()), "full P0 split checks differ"
    for entry in split:
        name = entry["id"]
        expected_alias = f"p0:{lanes[name]}"
        alias = entry.get("periodic_id")
        assert alias == expected_alias, f"{name}: expected Periodic alias {expected_alias}, got {alias!r}"


if __name__ == "__main__":
    main()
