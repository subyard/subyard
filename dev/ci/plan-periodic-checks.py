#!/usr/bin/env python3
"""Print the periodic E2E matrices from release owners and periodic-only checks."""
import argparse
import importlib.util
import json
import pathlib
import subprocess
import sys
from collections import Counter

ROOT = pathlib.Path(__file__).resolve().parents[2]
SLOT = ["--slot", "1"]
IMAGES = ("debian-13", "ubuntu-24.04", "ubuntu-26.04")
RUNNER_IMAGE = "ubuntu-24.04"
YARD_MAINTENANCE = "vm:p0-yard-maintenance"


def leased_guest(name, duration, *guest_command, source_only=False, **placement):
    # Rebundle the source unpacked from the frozen candidate without its release assets.
    bundle_env = (["env", "-u", "SUBYARD_E2E_CANDIDATE_BUNDLE", "-u", "SUBYARD_E2E_CANDIDATE_SHA256"]
                  if source_only else [])
    return {"id": "periodic:" + name,
            **placement,
            "command": ["timeout", "--signal=TERM", "--kill-after=600s", duration, *bundle_env,
                        "dev/agent-e2e.sh", *SLOT, "--vm-count", "1", "--vm", "1",
                        "--purpose", name, "--", *(guest_command or ("bash", f"dev/e2e/{name}.sh"))]}


def controller(check_id, duration, script, *args, **placement):
    return {"id": check_id,
            **placement,
            "command": ["timeout", "--signal=TERM", "--kill-after=600s", duration,
                        "bash", script, *args, *SLOT]}


# Checks that boot a VM inside the leased VM. On AMD hosted runners such a VM boots far too slowly
# under the runner's hypervisor for these checks to finish, so on the vm tier they run only on Intel
# runners, and not on the Xeon Platinum 8573C (see the nested job in periodic-e2e.yml). On the
# runner tier the hosted job itself is the host and nothing nests.
NESTED = {"p0-release-smoke", "p0:release", "p0:nested-teardown", "p0:real-incus", "profile:amnezia",
          "profile:telemetry/local", "profile:telemetry/resources",
          "profile:android/gradle", "profile:android/memory-lease", "profile:test-vms/broker-cold-upgrade", "profile:test-vms/memory-boundary",
          "vm:staging-reliability", "periodic:disk-tmp-acceptance",
          "periodic:yard-adoption", "periodic:broker-storage-contract",
          YARD_MAINTENANCE}
# The release catalog runs the full P0 matrix as one check; here its lanes run on separate runners.
SPLIT = {"vm:p0-full"}
P0_PLACEMENT = {
    "nested-teardown": {"tier": "vm", "needs": ["kvm"]},
    "release": {"tier": "vm", "needs": ["kvm"]},
    "newer-release": {"tier": "vm", "tier_reason": "legacy-route-guard"},
    "release-smoke": {"tier": "vm", "needs": ["reboot"]},
    "init-settings": {"tier": "vm", "tier_reason": "needs-agent-session-store"},
    "dependencies": {"tier": "system-container", "manual": True},
    "transport": {"tier": "system-container"},
    "peer": {"tier": "system-container"},
}
# Checks whose contract does not depend on the lease image run by default only on some images;
# on the others they run when a dispatch names them. Upgrades from the oldest published releases
# follow one path on every image, and the Zabbly key download is the same HTTPS fetch. The Zabbly
# repository suite follows the guest OS, so an Ubuntu suite is checked only when a dispatch names it.
FIRST_IMAGE_ONLY = {"vm:published-upgrade/anchor", "periodic:zabbly-download-smoke"}
FIRST_IMAGE_ONLY_PREFIXES = ("published:",)
# Profile lanes test profile services inside yards whose images do not follow the lease image,
# so the Debian and Ubuntu LTS hosts cover them. Test-VM pool lanes and nested checks stay on
# every image they already run on.
PROFILE_IMAGES = IMAGES[:2]


def default_images(check_id):
    if check_id in FIRST_IMAGE_ONLY or check_id.startswith(FIRST_IMAGE_ONLY_PREFIXES):
        return IMAGES[:1]
    if check_id.startswith("profile:") and not check_id.startswith("profile:test-vms") and check_id not in NESTED:
        return PROFILE_IMAGES
    return IMAGES


# A hosted run took 17 minutes; 45m leaves room for slower runners. The 10m TERM grace covers
# two 120s guest cleanups and the 180s lease release.
PERIODIC_ONLY = [{"id": "periodic:config-sync", "tier": "system-container",
                  "command": ["timeout", "--signal=TERM", "--kill-after=600s", "45m",
                              "bash", "dev/e2e/config-sync-acceptance.sh", *SLOT]},
                 # Physical regression outside the release acceptance catalog; uses the normal candidate bundle.
                 {"id": "vm:incus-apparmor-probe", "needs": ["apparmor", "idmap-shift"],
                  "tier_reason": "needs-apparmor",
                  "command": ["dev/agent-e2e.sh", "--slot", "1", "--vm-count", "1", "--vm", "1",
                              "--purpose", "apparmor-probe", "--", "bash", "dev/e2e/incus-apparmor-probe.sh"]},
                 leased_guest("cleanup-acceptance", "60m", "env",
                              "SUBYARD_E2E_CLEANUP_CACHE_HELPER=config/profiles/subyard-dev/tests/e2e/cleanup-cache.sh",
                              "bash", "dev/e2e/cleanup-acceptance.sh",
                              needs=["idmap-shift"], tier_reason="needs-idmap-shift"),
                 # Guest /tmp policy: container and nested VM creation, reboot, ageing and rollback.
                 leased_guest("disk-tmp-acceptance", "60m", tier="vm", needs=["kvm", "reboot"]),
                 # Same-host links, isolation, spoofing and host reboot with real yards.
                 controller("periodic:yard-network-policy", "90m", "dev/e2e/yard-network-policy.sh",
                            tier="vm", needs=["host-network", "reboot"]),
                 # The power service waiting for a delayed proxy address across a real reboot.
                 controller("periodic:proxy-address-boot", "60m", "dev/e2e/proxy-address-boot.sh",
                            tier="vm", needs=["reboot"]),
                 leased_guest("sudo-terminal-ownership", "45m", needs=["idmap-shift"],
                              tier_reason="needs-idmap-shift"),
                 leased_guest("zabbly-download-smoke", "15m", tier="system-container"),
                 leased_guest("incus-group-reexec", "30m", manual=True, tier="system-container"),
                 # A system-container lease on the candidate pool: acquire, guest SSH, release, empty project.
                 {"id": "periodic:container-pool", "tier": "system-container",
                  "command": ["bash", "dev/ci/container-pool.sh", *SLOT]}]
# Both NM guard lanes keep their ordinary candidate bundle and own their lease/reboots.
PERIODIC_ONLY += [{"id": f"periodic:nm-guard/{lane}", "needs": ["host-network", "reboot"],
                   "command": ["timeout", "--signal=TERM", "--kill-after=600s", "90m",
                               "bash", "dev/e2e/nm-admin-uplink.sh", *SLOT,
                               "--lane", lane]}
                  for lane in ("fresh", "upgrade")]

# Standalone leased-VM checks keep the same entry points and use the workflow's candidate bundle.
PERIODIC_ONLY += [
    controller("p0:real-incus", "90m", "dev/e2e/p0-acceptance.sh", "--lane", "real-incus",
               manual=True, needs=["kvm"]),
    controller("p0:reboot-verify", "90m", "dev/e2e/p0-acceptance.sh", "--lane", "reboot-verify",
               manual=True, needs=["reboot"]),
    controller("periodic:entity-naming-acceptance", "60m", "dev/e2e/entity-naming-acceptance.sh", manual=True),
    controller("periodic:preview-acceptance", "90m", "dev/e2e/preview-acceptance.sh", "--tailnet", manual=True),
    controller("periodic:preview-acceptance/canonical", "90m", "dev/e2e/preview-acceptance.sh",
               "--remote-only", "--canonical", manual=True),
    controller("periodic:preview-acceptance/codex-export", "90m", "dev/e2e/preview-acceptance.sh",
               "--codex-export", manual=True),
    leased_guest("status-fast-acceptance", "45m", "bash", "-ec",
                 "bash dev/build-engine.sh && "
                 "exec sudo -n --preserve-env=SUBYARD_E2E_RUN_ID,SUBYARD_E2E_VM bash dev/e2e/status-fast-acceptance.sh",
                 manual=True),
    # Allow 30m for lease and base setup beyond the documented 90m guest budget.
    leased_guest("producer-lifecycle", "120m", manual=True),
    leased_guest("yard-adoption", "60m", manual=True, needs=["kvm", "idmap-shift"]),
    # The fixture builds a runtime with its own synthetic profile.
    leased_guest("integration-remote", "60m", source_only=True, manual=True, tier_reason="needs-agent-session-store"),
    leased_guest("operator-extras-upgrade", "60m", manual=True, needs=["kvm"],
                 tier_reason="legacy-route-guard"),
    leased_guest("broker-storage-contract", "45m", manual=True, needs=["kvm"]),
]


def collector():
    spec = importlib.util.spec_from_file_location("release_acceptance", ROOT / "dev/release-acceptance.py")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def published_upgrade(version, agents):
    return ["dev/agent-e2e.sh", "--slot", "1", "--purpose", "published-upgrade", "--vm-count", "1",
            "--vm", "1", "--", "bash", "dev/e2e/published-upgrade.sh", version, agents]


def plan(root=ROOT, image=IMAGES[0], checks=None):
    module = collector()
    inventory = module.profile_inventory(root)
    declarations = module.check_declarations(root, inventory)
    declared = module.commands(root, "0.0.0", inventory, periodic=True)
    # The same release checks the collector runs: every shipped profile lane, the core VM catalog
    # with its agent upgrade baselines, and the release smoke check, plus periodic-only lanes.
    include = [{"id": name, "command": command + SLOT} for name, command in declared.items()
               if command and module.is_live(name) and name not in SPLIT]
    lanes = subprocess.check_output(["bash", "dev/e2e/p0-acceptance.sh", "--list-lanes"],
                                    cwd=root, text=True).splitlines()
    full = [line.split("\t", 1)[1].split() for line in lanes if line.startswith("full\t")]
    if len(full) != 1 or not full[0]:
        raise SystemExit("plan-periodic-checks: P0 full lane inventory is missing")
    # Release acceptance runs these full lanes as their own catalog checks; here they keep their p0: lane run.
    split = [line.split("\t", 1)[1].split() for line in lanes if line.startswith("split-covered\t")]
    split_lanes = split[0] if len(split) == 1 else []
    split_checks = {}
    catalog = module.core_vm_catalog(root)
    for entry in catalog:
        command = entry["command"]
        if command[:3] == ["bash", "dev/e2e/p0-acceptance.sh", "--lane"] and len(command) == 4 and command[3] in split_lanes:
            split_checks.setdefault(command[3], []).append("vm:" + entry["id"])
    # The collector counts the split-covered full run only together with exactly these checks.
    owners = [set(required) for name, required in module.core_vm_requirements(root).items()]
    if (not split_lanes or not set(split_lanes) <= set(full[0])
            or any(len(split_checks.get(lane, [])) != 1 for lane in split_lanes)
            or owners != [{checks[0] for checks in split_checks.values()}]):
        raise SystemExit("plan-periodic-checks: each P0 split lane needs exactly one release catalog check, "
                         "all required by the split-covered full check")
    for lane, (check_id,) in split_checks.items():
        declarations["p0:" + lane] = declarations[check_id]
    include = [check for check in include if [check["id"]] not in split_checks.values()]
    # The workflow's pool gate already runs boundary. The cleanup lane verifies a previous
    # lane's leftovers, and a fresh runner has none.
    include += [{"id": "p0:" + lane,
                 **P0_PLACEMENT.get(lane, {}),
                 "command": ["bash", "dev/e2e/p0-acceptance.sh", "--lane", lane, *SLOT]}
                for lane in full[0] if lane not in ("boundary", "cleanup")]
    # The release catalog upgrades a few baselines with agents; the rest keep an agent-free run here.
    baselines = (root / "dev/e2e/published-upgrade-baselines.tsv").read_text().splitlines()
    for line in baselines:
        if not line:
            continue
        version, _, _, expectation = line.split("\t")
        if expectation == "pin":
            continue
        catalog_version = expectation if expectation in ("anchor", "hop") else version
        if "vm:published-upgrade/" + catalog_version not in declared:
            include.append({"id": "published:" + version,
                            **({"tier": "vm", "tier_reason": "legacy-route-guard"}
                               if tuple(map(int, version.split("."))) < (0, 34, 0) else {}),
                            "command": published_upgrade(version, "none" if expectation in ("direct", "anchor", "hop") else "refusal")})
    include += [{"id": "p0:" + lane, **P0_PLACEMENT[lane],
                 "command": ["bash", "dev/e2e/p0-acceptance.sh", "--lane", lane, *SLOT]}
                for lane in ("init-settings", "dependencies")]
    include.extend(check.copy() for check in PERIODIC_ONLY)
    nested_ids = {name for name in NESTED
                  if not name.startswith("profile:") or name.removeprefix("profile:").split("/", 1)[0] in inventory}
    for name, profile in inventory.items():
        for lane in profile.get("dispatch_lanes", []):
            check_id = f"profile:{name}/{lane['id']}"
            declaration = profile | lane
            declarations[check_id] = declaration
            script = pathlib.Path(profile["path"]).with_name(lane.get("script", "acceptance.sh"))
            needs = declaration.get("needs", [])
            placement = {"needs": needs} if needs else {}
            include.append(controller(check_id, f"{lane['timeout_minutes']}m", str(script),
                                      *lane["arguments"], manual=True, **placement))
            if "kvm" in needs:
                nested_ids.add(check_id)
    check_ids = Counter(check["id"] for check in include)
    duplicates = sorted(name for name, count in check_ids.items() if count > 1)
    if duplicates:
        raise SystemExit("plan-periodic-checks: duplicate check IDs: " + " ".join(duplicates))
    missing = sorted(SPLIT - set(declared))
    if missing:
        raise SystemExit("plan-periodic-checks: split checks left the collector: " + " ".join(missing))
    unknown = sorted(nested_ids - check_ids.keys())
    if unknown:
        raise SystemExit("plan-periodic-checks: unknown nested checks: " + " ".join(unknown))
    # Every planned command leases through the hosted controller. Its image flag
    # applies to every acquisition without changing the release lane entrypoints.
    # Catalog declarations own placement; periodic-only checks carry their own.
    # Runner-tier jobs use the hosted machine itself and run once per image cycle.
    for check in include:
        if image not in default_images(check["id"]):
            check["manual"] = True
        declaration = declarations.get(check["id"], check)
        tier = module.resolve_tier(declaration)
        if reason := declaration.get("tier_reason"):
            check["tier_reason"] = module.TIER_REASONS[reason]
        # Maintenance exercises OS-specific behavior on every image.
        if check["id"] == YARD_MAINTENANCE and image != RUNNER_IMAGE:
            tier = "vm"
        check["tier"] = tier
        check["command"] = ["--image", image, *check["command"]]
    available = {check["id"]: check for check in include
                 if check["tier"] != "runner" or image == RUNNER_IMAGE}
    requested = set((checks or "").split())
    # The run title, concurrency group and supersede job treat any non-empty checks input as a
    # run of selected checks, and workflow expressions cannot trim it; such a run must name checks.
    if checks and not requested:
        raise SystemExit("Periodic checks: the checks input names no check IDs; "
                         "leave it empty to run the default checks")
    if unavailable := requested - available.keys():
        reasons = [f"{name} runs on {RUNNER_IMAGE}" if name in check_ids else f"unknown check {name}"
                   for name in sorted(unavailable)]
        raise SystemExit(f"Periodic checks unavailable for {image}: " + "; ".join(reasons))
    include = list(available.values())
    if requested:
        include = [check for check in include if check["id"] in requested]
    elif checks is not None:
        # A dispatch with no IDs uses the default matrix. Catalog listings include manual checks.
        include = [check for check in include if not check.get("manual")]
    nested = [check for check in include if check["id"] in nested_ids and check["tier"] == "vm"]
    return {"checks": {"include": [c for c in include if c not in nested]},
            "nested": {"include": nested}}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--image", choices=IMAGES, default=IMAGES[0])
    parser.add_argument("--checks", help="space-separated dispatch check IDs; empty selects default checks")
    args = parser.parse_args()
    json.dump(plan(image=args.image, checks=args.checks), sys.stdout, separators=(",", ":"))
    print()
