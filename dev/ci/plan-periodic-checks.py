#!/usr/bin/env python3
"""Print the Periodic E2E matrices from the owners' check declarations."""
import argparse
import json
import pathlib
import subprocess
import sys
from collections import Counter

ROOT = pathlib.Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "dev"))
import test_declarations as declarations

SLOT = 1
P0_SCRIPT = ["bash", "dev/e2e/p0-acceptance.sh", "--lane"]


def p0_lanes(root, catalog):
    lines = subprocess.check_output([*P0_SCRIPT[:2], "--list-lanes"], cwd=root, text=True).splitlines()
    full = [line.split("\t", 1)[1].split() for line in lines if line.startswith("full\t")]
    if len(full) != 1 or not full[0]:
        raise SystemExit("plan-periodic-checks: P0 full lane inventory is missing")
    split = [line.split("\t", 1)[1].split() for line in lines if line.startswith("split-covered\t")]
    split_lanes = split[0] if len(split) == 1 else []
    split_owners = {entry["id"]: set(entry["requires"]) for entry in catalog["checks"]
                    if "requires" in entry and "--split-covered" in entry["command"]}
    split_checks = {}
    for entry in catalog["checks"]:
        command = entry["command"]
        if entry["release"] and command[:3] == P0_SCRIPT and len(command) == 4 and command[3] in split_lanes:
            split_checks.setdefault(command[3], []).append(entry)
    # The collector counts the split-covered run together with exactly these checks.
    if (not split_lanes or not set(split_lanes) <= set(full[0])
            or any(len(split_checks.get(lane, [])) != 1 for lane in split_lanes)
            or list(split_owners.values()) != [{entries[0]["id"] for entries in split_checks.values()}]):
        raise SystemExit("plan-periodic-checks: each P0 split lane needs exactly one release catalog check, "
                         "all required by the split-covered full check")

    placements = {entry["id"]: entry for entry in catalog["checks"] if entry.get("p0_full")}
    if missing := placements.keys() - {"p0:" + lane for lane in full[0]}:
        raise SystemExit("plan-periodic-checks: declarations for missing P0 lanes: " + " ".join(sorted(missing)))
    for lane, (entry,) in split_checks.items():
        placements["p0:" + lane] = entry
    lanes = []
    # The pool job covers its boundary separately. A fresh runner has no earlier lane's leftovers.
    for lane in full[0]:
        if lane not in catalog.get("p0_excluded", []):
            name = "p0:" + lane
            entry = placements.get(name, {})
            if entry.get("p0_full"):
                lanes.append(matrix_check(entry, declarations.launch_command(entry, SLOT)))
            else:
                lanes.append((entry, {"id": name, "command": declarations.slot_command([*P0_SCRIPT, lane], SLOT)}))
    return lanes, split_owners.keys() | set().union(*split_owners.values())


def published_lanes(root, core):
    """Keep automatic agent-free runs for TSV baselines outside the release catalog."""
    declared = {entry["id"] for entry in core["checks"] if entry["release"]}
    for line in (root / "dev/e2e/published-upgrade-baselines.tsv").read_text().splitlines():
        if not line:
            continue
        version, _, _, expectation = line.split("\t")
        catalog_version = expectation if expectation in ("anchor", "hop") else version
        if expectation == "pin" or "vm:published-upgrade/" + catalog_version in declared:
            continue
        agents = "none" if expectation in ("direct", "anchor", "hop") else "refusal"
        placement = {"images": core.get("published_images", declarations.IMAGES)}
        if tuple(map(int, version.split("."))) < (0, 34, 0):
            placement["tier_reason"] = "legacy-route-guard"
        yield placement, {"id": "published:" + version,
                          "command": [*declarations.slot_command(["dev/agent-e2e.sh"], SLOT), "--purpose", "published-upgrade",
                                      "--vm-count", "1", "--vm", "1", "--", "bash", "dev/e2e/published-upgrade.sh",
                                      version, agents]}


def matrix_check(entry, command):
    check = {"id": entry["id"], "command": command}
    # Keep the existing matrix fields while the declarations also describe nested placement.
    profile_periodic = entry["id"].startswith("profile:") and entry["schedule"] == "periodic"
    if not entry["release"] and not profile_periodic and (needs := [need for need in entry["needs"] if need not in ("nested-vm", "nested-kvm")]):
        check["needs"] = needs
    return entry, check


def pack(include, image, batches, declared):
    """Run short checks of one tier one after another on a shared pool, a runner's worth per batch."""
    minutes = batches["checks"]
    # A check that alone fills a runner keeps its own job; the others still share runners. A check
    # that declares its pool CPU keeps its own job too, since a job installs one pool.
    members = [check for check, nested in include if not nested and check["tier"] == batches["tier"]
               and "cpu" not in check and check["id"] in minutes
               and minutes[check["id"]] + batches["setup_minutes"] <= batches["runner_minutes"]]
    if len(members) < 2:
        return include
    order = {check["id"]: index for index, check in enumerate(members)}
    # Longest checks first, each onto the least loaded runner; add runners until each fits.
    for count in range(1, len(members) + 1):
        loads, bins = [0] * count, [[] for _ in range(count)]
        for check in sorted(members, key=lambda check: (-minutes[check["id"]], order[check["id"]])):
            index = loads.index(min(loads))
            loads[index] += minutes[check["id"]]
            bins[index].append(check)
        if max(loads) + batches["setup_minutes"] <= batches["runner_minutes"]:
            break
    first, number = {}, 0
    for checks in sorted((sorted(checks, key=lambda check: order[check["id"]]) for checks in bins),
                         key=lambda checks: order[checks[0]["id"]]):
        if len(checks) == 1:
            first[checks[0]["id"]] = checks[0]
            continue
        batch, number = [], number + 1
        for check in checks:
            entry = declared[check["id"]]
            # A check without its own bound gets the batch bound, so one hang cannot hold the others.
            seconds = entry["timeout_seconds"] or batches["timeout_minutes"] * 60
            command = check["command"]
            if not entry["timeout_seconds"]:
                command = ["--image", image, *declarations.launch_command(entry | {"timeout_seconds": seconds}, SLOT)]
            elif command[2:3] != ["timeout"]:
                # A declared bound that the command does not apply, as for a P0 lane outside p0_full.
                command = [*command[:2], "timeout", "--signal=TERM", "--kill-after=600s", f"{seconds}s", *command[2:]]
            batch.append({"id": check["id"], "command": command, "timeout_seconds": seconds})
        first[checks[0]["id"]] = {"id": f"batch:{batches['tier']}/{number}", "tier": batches["tier"],
                                  "checks": batch}
    return [(first[check["id"]], nested) if check["id"] in first else (check, nested)
            for check, nested in include if check["id"] in first or check["id"] not in order]


def plan(root=ROOT, image=declarations.IMAGES[0], checks=None, batch=False):
    core = declarations.load_core(root)
    profiles = declarations.profile_inventory(root)
    profile_checks = [entry for name, profile in profiles.items() for entry in declarations.profile_checks(name, profile)]
    p0, split = p0_lanes(root, core)
    include = [matrix_check(entry, declarations.slot_command(declarations.release_command(entry), SLOT)
                            if entry["id"].startswith("vm:") else declarations.launch_command(entry, SLOT))
               for entry in core["checks"] if entry["release"] and entry["id"] not in split and not entry.get("p0_full")]
    include.extend(matrix_check(entry, declarations.launch_command(entry, SLOT)) for entry in profile_checks if entry["schedule"] == "periodic")
    include.extend(p0)
    include.extend(published_lanes(root, core))
    include.extend(matrix_check(entry, declarations.launch_command(entry, SLOT)) for entry in core["checks"]
                   if not entry["release"] and not entry.get("p0_full"))
    include.extend(matrix_check(entry, declarations.launch_command(entry, SLOT)) for entry in profile_checks if entry["schedule"] == "dispatch")

    check_ids = Counter(check["id"] for _, check in include)
    duplicates = sorted(name for name, count in check_ids.items() if count > 1)
    if duplicates:
        raise SystemExit("plan-periodic-checks: duplicate check IDs: " + " ".join(duplicates))

    available = {}
    for entry, check in include:
        if entry.get("id") == declarations.RELEASE_SMOKE:
            entry = declarations.smoke_image_entry(entry, image)
            check["command"] = declarations.launch_command(entry, SLOT)
        tier = entry.get("tier_by_image", {}).get(image, declarations.declared_tier(entry))
        if tier == "runner" and image != declarations.RUNNER_IMAGE:
            continue
        check["tier"] = tier
        if (cpu := entry.get("lease", {}).get("cpu")) is not None:
            check["cpu"] = cpu
        if reason := entry.get("tier_reason"):
            check["tier_reason"] = declarations.TIER_REASONS[reason]
        if entry.get("schedule") == "dispatch" or image not in entry.get("images", declarations.IMAGES):
            check["manual"] = True
        check["command"] = ["--image", image, *check["command"]]
        available[check["id"]] = (check, declarations.needs_nested_hosted_cpu(entry, tier))
    requested = set((checks or "").split())
    # The workflow treats any non-empty input as a selected run, so such a run must name IDs.
    if checks and not requested:
        raise SystemExit("Periodic checks: the checks input names no check IDs; "
                         "leave it empty to run the default checks")
    if unavailable := requested - available.keys():
        reasons = [f"{name} runs on {declarations.RUNNER_IMAGE}" if name in check_ids else f"unknown check {name}"
                   for name in sorted(unavailable)]
        raise SystemExit(f"Periodic checks unavailable for {image}: " + "; ".join(reasons))
    include = list(available.values())
    if requested:
        include = [item for item in include if item[0]["id"] in requested]
    elif checks is not None:
        include = [item for item in include if not item[0].get("manual")]
    if batch:
        declared = {entry["id"]: entry for entry in [*core["checks"], *profile_checks]}
        if groups := declarations.load_groups(root, declared):
            include = pack(include, image, groups["periodic_batches"], declared)
    return {"checks": {"include": [check for check, nested in include if not nested]},
            "nested": {"include": [check for check, nested in include if nested]}}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--image", choices=declarations.IMAGES, default=declarations.IMAGES[0])
    parser.add_argument("--checks", help="space-separated dispatch check IDs; empty selects default checks")
    parser.add_argument("--batch", action="store_true", help="pack the check group's short checks into shared runners")
    args = parser.parse_args()
    json.dump(plan(image=args.image, checks=args.checks, batch=args.batch), sys.stdout, separators=(",", ":"))
    print()
