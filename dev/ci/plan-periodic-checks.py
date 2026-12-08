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

SLOT = ["--slot", "1"]
P0_SCRIPT = ["bash", "dev/e2e/p0-acceptance.sh", "--lane"]


def launch(entry):
    command = entry["command"]
    lease = entry["lease"]
    if lease["driver"] == "guest":
        purpose = entry.get("purpose", entry["id"].split(":", 1)[-1].replace("/", "-"))
        command = ["dev/agent-e2e.sh", *SLOT, "--vm-count", str(lease["vms"]), "--vm", "1",
                   "--purpose", purpose, "--", *command]
        if lease["type"]:
            command[3:3] = ["--type", lease["type"]]
        if entry.get("source_only"):
            # Rebundle the source unpacked from the frozen candidate without its release assets.
            command = ["env", "-u", "SUBYARD_E2E_CANDIDATE_BUNDLE", "-u", "SUBYARD_E2E_CANDIDATE_SHA256", *command]
    else:
        slot_index = entry.get("slot_index", len(command))
        command = [*command[:slot_index], *SLOT, *command[slot_index:]]
    if seconds := entry["timeout_seconds"]:
        duration = f"{seconds // 60}m" if seconds % 60 == 0 else str(seconds)
        command = ["timeout", "--signal=TERM", "--kill-after=600s", duration, *command]
    return command


def p0_lanes(root, catalog):
    lines = subprocess.check_output([*P0_SCRIPT[:2], "--list-lanes"], cwd=root, text=True).splitlines()
    full = [line.split("\t", 1)[1].split() for line in lines if line.startswith("full\t")]
    if len(full) != 1 or not full[0]:
        raise SystemExit("plan-periodic-checks: P0 full lane inventory is missing")
    split = [line.split("\t", 1)[1].split() for line in lines if line.startswith("split-covered\t")]
    split_lanes = split[0] if len(split) == 1 else []
    split_owners = {entry["id"]: set(entry["requires"]) for entry in catalog["checks"] if "requires" in entry}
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
            if entry and not entry["release"]:
                lanes.append(matrix_check(entry, launch(entry)))
            else:
                lanes.append((entry, {"id": name, "command": [*P0_SCRIPT, lane, *SLOT]}))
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
                          "command": ["dev/agent-e2e.sh", *SLOT, "--purpose", "published-upgrade",
                                      "--vm-count", "1", "--vm", "1", "--", "bash", "dev/e2e/published-upgrade.sh",
                                      version, agents]}


def matrix_check(entry, command):
    check = {"id": entry["id"], "command": command}
    # Keep the existing matrix fields while the declarations also describe nested placement.
    if not entry["release"] and (needs := [need for need in entry["needs"] if need != "nested-vm"]):
        check["needs"] = needs
    return entry, check


def plan(root=ROOT, image=declarations.IMAGES[0], checks=None):
    core = declarations.load_core(root)
    profiles = declarations.profile_inventory(root)
    profile_checks = [entry for profile in profiles.values() for entry in profile.get("checks", [])]
    p0, split = p0_lanes(root, core)
    include = [matrix_check(entry, [*declarations.core_release_command(entry), *SLOT])
               for entry in core["checks"] if entry["release"] and entry["id"] not in split]
    include.extend(matrix_check(entry, launch(entry)) for entry in profile_checks if entry["schedule"] == "periodic")
    include.extend(p0)
    include.extend(published_lanes(root, core))
    include.extend(matrix_check(entry, launch(entry)) for entry in core["checks"]
                   if not entry["release"] and not entry.get("p0_full"))
    include.extend(matrix_check(entry, launch(entry)) for entry in profile_checks if entry["schedule"] == "dispatch")

    check_ids = Counter(check["id"] for _, check in include)
    duplicates = sorted(name for name, count in check_ids.items() if count > 1)
    if duplicates:
        raise SystemExit("plan-periodic-checks: duplicate check IDs: " + " ".join(duplicates))

    available = {}
    for entry, check in include:
        tier = entry.get("tier_by_image", {}).get(image, declarations.declared_tier(entry))
        if tier == "runner" and image != declarations.RUNNER_IMAGE:
            continue
        check["tier"] = tier
        if reason := entry.get("tier_reason"):
            check["tier_reason"] = declarations.TIER_REASONS[reason]
        if entry.get("schedule") == "dispatch" or image not in entry.get("images", declarations.IMAGES):
            check["manual"] = True
        check["command"] = ["--image", image, *check["command"]]
        # VM-tier checks that boot a VM in the lease use the Intel-gated job; on runner tier
        # the hosted machine itself provides the host and nothing nests.
        nested = tier == "vm" and "nested-vm" in entry.get("needs", [])
        available[check["id"]] = (check, nested)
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
    return {"checks": {"include": [check for check, nested in include if not nested]},
            "nested": {"include": [check for check, nested in include if nested]}}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--image", choices=declarations.IMAGES, default=declarations.IMAGES[0])
    parser.add_argument("--checks", help="space-separated dispatch check IDs; empty selects default checks")
    args = parser.parse_args()
    json.dump(plan(image=args.image, checks=args.checks), sys.stdout, separators=(",", ":"))
    print()
