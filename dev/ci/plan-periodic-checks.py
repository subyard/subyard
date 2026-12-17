#!/usr/bin/env python3
"""Print the Periodic E2E matrices from the owners' check declarations."""
import argparse
import json
import pathlib
import sys
from collections import Counter
from importlib import import_module

ROOT = pathlib.Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "dev"))
import test_declarations as declarations

SLOT = 1
SCHEDULED_IMAGES = declarations.IMAGES[:2]


def published_lanes(root, core):
    """Keep automatic agent-free runs for TSV baselines outside the release catalog."""
    for name, version, expectation in declarations.periodic_baselines(root, core):
        agents = "none" if expectation in ("direct", "anchor", "hop") else "refusal"
        placement = {"images": core.get("published_images", declarations.IMAGES)}
        if tuple(map(int, version.split("."))) < (0, 34, 0):
            placement["tier_reason"] = "legacy-route-guard"
        yield placement, {"id": name,
                          "command": [*declarations.slot_command(["dev/agent-e2e.sh"], SLOT), "--purpose", "published-upgrade",
                                      "--vm-count", "1", "--vm", "1", "--", "bash", "dev/e2e/published-upgrade.sh",
                                      version, agents]}


def matrix_check(entry, command, periodic_id=None):
    check = {"id": periodic_id or entry["id"], "command": command}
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
                # A declared bound that the command does not apply, as for a split P0 lane.
                command = [*command[:2], "timeout", "--signal=TERM", "--kill-after=600s", f"{seconds}s", *command[2:]]
            batch.append({"id": check["id"], "command": command, "timeout_seconds": seconds})
        first[checks[0]["id"]] = {"id": f"batch:{batches['tier']}/{number}", "tier": batches["tier"],
                                  "checks": batch}
    return [(first[check["id"]], nested) if check["id"] in first else (check, nested)
            for check, nested in include if check["id"] in first or check["id"] not in order]


def periodic_tier(entry, image):
    tier = entry.get("tier_by_image", {}).get(image, declarations.declared_tier(entry))
    return tier if tier != "runner" or image == declarations.RUNNER_IMAGE else None


def scheduled(entry, image):
    return entry.get("schedule") != "dispatch" and image in entry.get("images", declarations.IMAGES)


def release_vm_checks(root, include):
    collector = import_module("release-acceptance")
    runner = collector.hosted_runner_checks(root)
    promoted = set()
    for entry, check in include:
        if not entry.get("release") or collector.resolve_tier(entry, "full", entry["id"], runner) != "vm":
            continue
        tiers = {tier for image in SCHEDULED_IMAGES if scheduled(entry, image)
                 and (tier := periodic_tier(entry, image))}
        if tiers and "vm" not in tiers:
            promoted.add(check["id"])
    return promoted


def plan(root=ROOT, image=declarations.IMAGES[0], checks=None, batch=False, release_vm=False):
    if release_vm and image != SCHEDULED_IMAGES[0]:
        raise SystemExit(f"Periodic release VM checks run on {SCHEDULED_IMAGES[0]}")
    core = declarations.load_core(root)
    profiles = declarations.profile_inventory(root)
    profile_checks = [entry for name, profile in profiles.items() for entry in declarations.profile_checks(name, profile)]
    declared = {entry["id"]: entry for entry in core["checks"]}
    full_order = core.get("p0_full_order", [])
    # A null Periodic ID keeps a catalog check out of both parts of the matrix.
    ordinary = [entry for name, entry in declared.items()
                if name not in full_order and entry.get("periodic_id", name) is not None]
    include = [matrix_check(entry, declarations.slot_command(declarations.release_command(entry), SLOT)
                            if entry["id"].startswith("vm:") else declarations.launch_command(entry, SLOT))
               for entry in ordinary if entry["release"]]
    include.extend(matrix_check(entry, declarations.launch_command(entry, SLOT)) for entry in profile_checks if entry["schedule"] == "periodic")
    p0 = []
    for name in full_order:
        entry = declared[name]
        periodic_id = entry.get("periodic_id", name)
        if periodic_id is None:
            continue
        # The split checks keep their separate Periodic IDs and their existing workflow budget.
        if periodic_id != name:
            command = declarations.slot_command(entry["command"], SLOT, entry.get("slot_index"))
        else:
            command = declarations.launch_command(entry, SLOT)
        p0.append(matrix_check(entry, command, periodic_id))
    include.extend(p0)
    include.extend(published_lanes(root, core))
    include.extend(matrix_check(entry, declarations.launch_command(entry, SLOT)) for entry in ordinary if not entry["release"])
    include.extend(matrix_check(entry, declarations.launch_command(entry, SLOT)) for entry in profile_checks if entry["schedule"] == "dispatch")

    check_ids = Counter(check["id"] for _, check in include)
    duplicates = sorted(name for name, count in check_ids.items() if count > 1)
    if duplicates:
        raise SystemExit("plan-periodic-checks: duplicate check IDs: " + " ".join(duplicates))

    promoted = release_vm_checks(root, include) if release_vm else set()
    available = {}
    for entry, check in include:
        if release_vm and check["id"] not in promoted:
            continue
        tier = "vm" if release_vm else periodic_tier(entry, image)
        if tier is None:
            continue
        check["tier"] = tier
        if (cpu := entry.get("lease", {}).get("cpu")) is not None:
            check["cpu"] = cpu
        if reason := entry.get("tier_reason"):
            check["tier_reason"] = declarations.TIER_REASONS[reason]
        if not release_vm and not scheduled(entry, image):
            check["manual"] = True
        check["command"] = ["--image", image, *check["command"]]
        available[check["id"]] = (check, declarations.needs_nested_hosted_cpu(entry, tier))
    requested = set((checks or "").split())
    # The workflow treats any non-empty input as a selected run, so such a run must name IDs.
    if checks and not requested:
        raise SystemExit("Periodic checks: the checks input names no check IDs; "
                         "leave it empty to run the default checks")
    if unavailable := requested - available.keys():
        reason = "is not in the daily release VM selection" if release_vm else f"runs on {declarations.RUNNER_IMAGE}"
        reasons = [f"{name} {reason}" if name in check_ids else f"unknown check {name}"
                   for name in sorted(unavailable)]
        raise SystemExit(f"Periodic checks unavailable for {image}: " + "; ".join(reasons))
    include = list(available.values())
    if requested:
        include = [item for item in include if item[0]["id"] in requested]
    elif checks is not None:
        include = [item for item in include if not item[0].get("manual")]
    if batch:
        declared.update((entry["id"], entry) for entry in profile_checks)
        declared.update((check["id"], entry | {"id": check["id"]}) for entry, check in p0)
        if groups := declarations.load_groups(root, declared):
            include = pack(include, image, groups["periodic_batches"], declared)
    return {"checks": {"include": [check for check, nested in include if not nested]},
            "nested": {"include": [check for check, nested in include if nested]}}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--image", choices=declarations.IMAGES, default=declarations.IMAGES[0])
    parser.add_argument("--checks", help="space-separated dispatch check IDs; empty selects default checks")
    parser.add_argument("--batch", action="store_true", help="pack the check group's short checks into shared runners")
    parser.add_argument("--release-vm", action="store_true", help="plan the daily release VM checks on Debian 13")
    args = parser.parse_args()
    json.dump(plan(image=args.image, checks=args.checks, batch=args.batch, release_vm=args.release_vm),
              sys.stdout, separators=(",", ":"))
    print()
