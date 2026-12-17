#!/usr/bin/env python3
"""Generate the coverage and dispatch tables in docs/testing.md."""
import argparse
import json
from pathlib import Path
import re
import shlex

import test_declarations as declarations

ROOT = Path(__file__).resolve().parents[1]
CHECK_REF = re.compile(r"\{\{([\w:./-]+)\}\}")


def table(columns, rows):
    return "\n".join("| " + " | ".join(cell.replace("|", r"\|") for cell in row) + " |"
                     for row in (columns, ["---"] * len(columns), *rows))


def dispatch_row(entry, fixtures):
    name = entry["id"]
    seconds = entry["timeout_seconds"]
    budget = "Default"
    if seconds is not None:
        budget = f"{seconds}s" if seconds % 60 else f"{seconds // 60} min"
    tier = declarations.declared_tier(entry)
    if tier == "runner":
        tier += f" ({declarations.RUNNER_IMAGE})"
    for image, override in sorted(entry.get("tier_by_image", {}).items()):
        tier += f", {override} ({image})"
    vms = entry["lease"].get("vms")
    lease = str(vms) if vms is not None else "Default"
    if lease_type := entry["lease"].get("type"):
        lease += f" (`{lease_type}`)"
    fixture = fixtures.get(name) or f"`{shlex.join(entry['command'])}`"
    return f"`{name}`", budget, tier, lease, fixture


def generated_tables(root):
    core = declarations.load_core(root)
    profiles = declarations.profile_inventory(root)
    checks = [*core["checks"], *(entry for name, profile in sorted(profiles.items())
                                for entry in declarations.profile_checks(name, profile))]
    prose = json.loads((root / "docs/testing-coverage.json").read_text())
    ids = {entry["id"] for entry in checks} | {entry.get("periodic_id") for entry in checks}
    ids.update(name for name, _, _ in declarations.periodic_baselines(root, core))
    dispatch = [entry for entry in checks if entry["schedule"] == "dispatch"
                and entry.get("periodic_id", entry["id"]) is not None]
    fixtures = prose["dispatch_fixtures"]
    refs = {ref for row in prose["ownership"] for field in row for ref in CHECK_REF.findall(field)}
    unknown = (refs - ids) | (fixtures.keys() - {entry["id"] for entry in dispatch})
    if unknown:
        raise ValueError("docs/testing-coverage.json references unknown checks: " + ", ".join(sorted(unknown)))
    ownership = [[CHECK_REF.sub(r"`\1`", field) for field in row] for row in prose["ownership"]]
    yield "coverage-ownership", table(("Contract", "Owning unit checks", "Local integration", "Physical gate", "Trigger"), ownership)
    yield "dispatch-checks", table(("Check ID", "Controller budget", "Tier", "Lease VMs", "Fixture"),
                                   [dispatch_row(entry, fixtures) for entry in dispatch])


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--check", action="store_true", help="fail if the tables are stale")
    args = parser.parse_args()
    path = ROOT / "docs/testing.md"
    original = updated = path.read_text()
    try:
        for name, contents in generated_tables(ROOT):
            begin = f"<!-- BEGIN generated {name} -->\n"
            end = f"\n<!-- END generated {name} -->"
            before, start, rest = updated.partition(begin)
            _, finish, after = rest.partition(end)
            if not start or not finish or updated.count(begin) != 1 or updated.count(end) != 1:
                raise ValueError(f"docs/testing.md needs one pair of markers for {name}")
            updated = before + begin + contents + end + after
    except ValueError as error:
        parser.error(str(error))
    if args.check:
        if original != updated:
            parser.error("Testing coverage tables are stale. Run make testing-docs.")
    elif original != updated:
        path.write_text(updated)


if __name__ == "__main__":
    main()
