#!/usr/bin/env python3
# Regenerate the goldens with `python3 -B tests/test-lane-matrices.py --update`.
import argparse
import ast
import difflib
import importlib.util
import json
import os
from pathlib import Path
import re
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[1]
FIXTURES = ROOT / "tests/fixtures"
IMAGES = ("debian-13", "ubuntu-24.04", "ubuntu-26.04")


def planner_id_literals(source, catalog):
    ids = {entry["id"] for matrix in catalog.values() for entry in matrix["include"]}
    tokens = {token for node in ast.walk(ast.parse(source)) if isinstance(node, ast.Constant)
              and isinstance(node.value, str) for token in re.findall(r"[\w./:-]+", node.value)}
    return sorted(value for value in tokens if value in ids or
                       re.fullmatch(r"(?:vm|p0|periodic|profile|published):[\w.-]+(?:/[\w.-]+)?", value))


def periodic_sections():
    source = (ROOT / "dev/ci/plan-periodic-checks.py").read_text()
    for image in IMAGES:
        planner = [sys.executable, "-B", "dev/ci/plan-periodic-checks.py", "--image", image]
        # The workflow's default plan, with short container checks packed into batches.
        default = json.loads(subprocess.check_output([*planner, "--checks=", "--batch"], cwd=ROOT))
        catalog = json.loads(subprocess.check_output(planner, cwd=ROOT))
        if misplaced := planner_id_literals(source, catalog):
            raise SystemExit("Periodic planner contains check ID literals: " + ", ".join(misplaced))
        ids = " ".join(entry["id"] for matrix in catalog.values() for entry in matrix["include"])
        full = json.loads(subprocess.check_output([*planner, "--checks", ids], cwd=ROOT))
        if full != catalog:
            raise SystemExit(f"{image}: dispatching all available IDs differs from the planner catalog")
        for selection, plan in (("default", default), ("all", full)):
            for name, matrix in plan.items():
                title = f"{image} {selection} {name}"
                if matrix.keys() != {"include"}:
                    raise SystemExit(f"{title}: expected an include-only matrix")
                yield title, matrix["include"]
    daily = json.loads(subprocess.check_output(
        [sys.executable, "-B", "dev/ci/plan-periodic-checks.py", "--release-vm", "--checks=", "--batch"], cwd=ROOT))
    for name, matrix in daily.items():
        yield f"{IMAGES[0]} daily release VM {name}", matrix["include"]


def release_sections():
    spec = importlib.util.spec_from_file_location("release_acceptance", ROOT / "dev/release-acceptance.py")
    collector = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(collector)
    inventory = collector.profile_inventory(ROOT)
    commands = collector.commands(ROOT, "0.0.0", inventory)
    yield "collector commands", (
        {"id": name, "command": collector.command_identity(command, ROOT) if command is not None else None}
        for name, command in commands.items()
    )
    # The collector's VM commands delegate these launch inputs to release-vm-check.sh.
    launch_fields = {"id", "command", "timeout_seconds", "lease"}
    yield "core VM launch inputs", (
        {key: value for key, value in entry.items() if key in launch_fields}
        for entry in collector.core_vm_catalog(ROOT)
    )
    nested = collector.hosted_nested_checks(ROOT, inventory)
    yield "hosted release assignments", (
        {"id": name, "job": "nested" if name in nested else "check"}
        for name in collector.hosted_checks(ROOT, "0.0.0", inventory)
    )


def snapshot(sections):
    return "\n".join(
        "\n".join([f"[{title}]", *(json.dumps(entry, sort_keys=True) for entry in entries), ""])
        for title, entries in sections
    )


def main():
    parser = argparse.ArgumentParser(description="Check the host-free test lane matrix snapshots.")
    parser.add_argument("--update", action="store_true", help="regenerate both golden fixtures")
    args = parser.parse_args()
    # Profile inventory uses Bash glob order. Keep it independent of the caller's locale.
    os.environ["LC_ALL"] = "C"
    failed = False
    for name, sections in (("periodic-matrices", periodic_sections()), ("release-commands", release_sections())):
        path = FIXTURES / f"{name}.golden"
        actual = snapshot(sections)
        if args.update:
            path.write_text(actual, encoding="utf-8")
            continue
        expected = path.read_text(encoding="utf-8")
        if actual != expected:
            sys.stderr.writelines(difflib.unified_diff(expected.splitlines(keepends=True),
                                                      actual.splitlines(keepends=True),
                                                      fromfile=str(path.relative_to(ROOT)), tofile="actual"))
            failed = True
    return int(failed)


if __name__ == "__main__":
    sys.exit(main())
