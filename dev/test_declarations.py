"""Load physical check declarations and the formats recorded by older candidates."""
from collections import Counter
import json
import os
from pathlib import Path
import re
import shutil
import subprocess

CORE_VM_CATALOG = "dev/e2e/release-vm-checks.json"
BASELINE_PINS = "dev/e2e/published-upgrade-baselines.tsv"
ROLLBACK_SNAPSHOT = "internal/releasetransition/testdata/published-rollback-baseline.json"
UPGRADE_SCRIPT = "dev/e2e/published-upgrade.sh"
UPGRADE_LANE = "vm:published-upgrade/"
CORE_VM_ID = re.compile(r"[a-z0-9][a-z0-9.-]{0,63}(?:/[a-z0-9][a-z0-9.-]{0,63})?")
IMAGES = ("debian-13", "ubuntu-24.04", "ubuntu-26.04")
RUNNER_IMAGE = "ubuntu-24.04"
RELEASE_SMOKE = "p0-release-smoke"
RELEASE_SMOKE_IMAGES = {RELEASE_SMOKE: IMAGES[0], **{f"vm:{RELEASE_SMOKE}/{image}": image for image in IMAGES[1:]}}
CORE_PREFIXES = ("vm:", "p0:", "periodic:", "published:")
RELEASE_WRAPPER = "dev/e2e/release-vm-check.sh"


def load_core(root):
    path = root / CORE_VM_CATALOG
    if not path.is_file():
        return {}
    document = json.loads(path.read_text())
    if isinstance(document, dict) and document.get("schema_version") == 3:
        validate_checks(root, path, document)
    else:
        legacy_core_checks(document)
    return document


def baseline_rows(root):
    """The published pins as (version, installer SHA-256, archive SHA-256, role), oldest first."""
    rows = [tuple(line.split("\t")) for line in (root / BASELINE_PINS).read_text().splitlines() if line]
    return sorted(rows, key=lambda row: version_key(row[0]))


def version_key(version):
    return tuple(map(int, version.split(".")))


def published_classes(document):
    """Groups of published baselines, oldest first, that are equal in the contracts an update reads."""
    classes = document.get("published_classes", [])
    if not isinstance(classes, list) or not all(
            isinstance(members, list) and len(members) > 1
            and all(isinstance(version, str) and re.fullmatch(r"\d+\.\d+\.\d+", version, re.ASCII) for version in members)
            for members in classes):
        raise ValueError("published_classes must list groups of at least two X.Y.Z versions")
    return classes


def covered_baselines(rows, document):
    """Group members without a lane of their own: all but the oldest and the previous release."""
    previous = rows[-1][0] if rows else None
    return {version for members in published_classes(document) for version in members[1:] if version != previous}


def periodic_baselines(root, core):
    """Published baselines that Periodic runs outside the release catalog."""
    declared = {entry["id"] for entry in core["checks"] if entry["release"]}
    rows = baseline_rows(root)
    covered = covered_baselines(rows, core)
    for version, _, _, expectation in rows:
        catalog_version = expectation if expectation in ("anchor", "hop") else version
        if expectation != "pin" and version not in covered and UPGRADE_LANE + catalog_version not in declared:
            yield "published:" + version, version, expectation


# Direct baselines older than this release have no release lane; Periodic E2E covers them.
FIRST_BASELINE_LANE = (0, 31, 0)


def baseline_lanes(root):
    """The release lanes that the pinned published baselines require, as {check ID: version}.

    They come from the pins and their groups, never from the catalog's checks, so a lane missing there is refused."""
    lanes = {}
    catalog = root / CORE_VM_CATALOG
    rows = baseline_rows(root)
    covered = covered_baselines(rows, json.loads(catalog.read_text()) if catalog.is_file() else {})
    for version, _, _, role in rows:
        if role == "anchor":
            lanes[UPGRADE_LANE + "anchor"] = role
        elif role == "direct" and version_key(version) >= FIRST_BASELINE_LANE and version not in covered:
            lanes[UPGRADE_LANE + version] = version
    return lanes


def version_boundaries(root):
    """Yield (first version after it, description) for every boundary an update or its lane depends on."""
    for boundary in json.loads((root / "config/release-rollback.json").read_text())["boundaries"]:
        through = boundary["throughVersion"]
        yield (*version_key(through), 1), f"{boundary['component']} rollback boundary through {through}"
    for boundary in json.loads((root / "config/release-update-path.json").read_text())["boundaries"]:
        yield version_key(boundary["anchor"]), f"update anchor {boundary['anchor']}"
    # The lane script selects its version-dependent checks by minor version or one exact version.
    script = (root / UPGRADE_SCRIPT).read_text()
    minors = re.findall(r'"\$old_minor" -ge (\d+)', script)
    if len(minors) != len(re.findall(r"\$\{?old_minor", script)):
        raise ValueError(f"{UPGRADE_SCRIPT}: compare the baseline minor version only with -ge")
    for version in [f"0.{minor}.0" for minor in minors] + re.findall(r'"\$OLD_VERSION" = (\d+\.\d+\.\d+)', script):
        yield version_key(version), f"{UPGRADE_SCRIPT} checks from {version}"


def published_class_refusals(root, document, lanes):
    """Why a group cannot share the lane of its oldest member. Contract bytes are compared by TestPublishedClassContracts."""
    try:
        classes = published_classes(document)
        rows = baseline_rows(root)
    except (OSError, ValueError) as error:
        yield str(error)
        return
    boundaries, profiles = [], None
    try:
        boundaries = list(version_boundaries(root))
    except (OSError, KeyError, ValueError) as error:
        yield f"published_classes: cannot read the version boundaries: {error}"
    try:
        profiles = json.loads((root / ROLLBACK_SNAPSHOT).read_text())["profileInputs"]
    except (OSError, KeyError, ValueError) as error:
        yield f"published_classes: cannot read the published profile formats: {error}"
    pins = {row[0]: row for row in rows}
    grouped = Counter(version for members in classes for version in members)
    for version in sorted((version for version, count in grouped.items() if count > 1), key=version_key):
        yield f"published_classes: {version} is listed more than once"
    covered = covered_baselines(rows, document)
    for members in classes:
        first, last = version_key(members[0]), version_key(members[-1])
        label = f"published class {members[0]}-{members[-1]}"
        for version in members:
            if version not in pins or pins[version][3] != "direct":
                yield f"{label}: {version} is not a direct baseline"
            elif version in covered and UPGRADE_LANE + version in lanes:
                yield f"{label}: {version} is covered by the {members[0]} lane; remove {UPGRADE_LANE}{version}"
            elif version not in covered and UPGRADE_LANE + version not in lanes:
                yield f"{label}: missing {UPGRADE_LANE}{version}"
            if profiles is not None and version not in profiles:
                yield f"{label}: {version} has no profile formats; run dev/update-rollback-baseline.py"
        if members != sorted(members, key=version_key):
            yield f"{label}: list the members oldest first"
        for version in pins:
            if first < version_key(version) < last and version not in members:
                yield f"{label}: skips baseline {version}"
        if len({pins[version][1] for version in members if version in pins}) > 1:
            yield f"{label}: installer SHA-256 differs"
        if len({json.dumps({name: inputs["runtime"]["format"] for name, inputs in profiles[version].items()
                            if "format" in inputs.get("runtime", {})}, sort_keys=True)
                for version in members if version in (profiles or {})}) > 1:
            yield f"{label}: profile runtime formats differ"
        for start, description in boundaries:
            if first < start <= last:
                yield f"{label}: {description} lies inside the group"


CHECK_GROUPS = "dev/e2e/check-groups.json"
BATCH_FIELDS = {"tier", "runner_minutes", "setup_minutes", "timeout_minutes", "checks"}


def load_groups(root, declared):
    """Load the check selections; a batch lists declared checks of its tier with their median minutes."""
    path = root / CHECK_GROUPS
    if not path.is_file():
        return {}
    document = json.loads(path.read_text())
    batches = document.get("periodic_batches") if isinstance(document, dict) else None
    if (not isinstance(document, dict) or document.get("schema_version") != 1
            or set(document) != {"schema_version", "periodic_batches"}
            or not isinstance(batches, dict) or set(batches) != BATCH_FIELDS):
        raise ValueError(f"{CHECK_GROUPS}: invalid check group document")
    refusals = []
    # Runner leases are single-use per hosted job and VM checks keep a runner each.
    if batches["tier"] != "system-container":
        refusals.append("periodic_batches: only system-container checks share a runner")
    for field in ("runner_minutes", "setup_minutes", "timeout_minutes"):
        if type(batches[field]) is not int or not 1 <= batches[field] <= 300:
            refusals.append(f"periodic_batches: {field} must be an integer from 1 to 300")
    if (type(batches["runner_minutes"]) is int and type(batches["setup_minutes"]) is int
            and batches["setup_minutes"] >= batches["runner_minutes"]):
        refusals.append("periodic_batches: setup_minutes must leave runner time for checks")
    checks = batches["checks"]
    if not isinstance(checks, dict) or not checks:
        refusals.append("periodic_batches: checks must map check IDs to median minutes")
        checks = {}
    for name, minutes in checks.items():
        entry = declared.get(name)
        if entry is None:
            refusals.append(f"{name}: not a declared check")
        elif entry.get("tier") != batches["tier"]:
            refusals.append(f"{name}: declared tier {entry.get('tier', 'vm')} is not {batches['tier']}")
        if type(minutes) is not int or not 1 <= minutes <= 300:
            refusals.append(f"{name}: median minutes must be an integer from 1 to 300")
    if refusals:
        raise ValueError(f"{CHECK_GROUPS}: " + "; ".join(refusals))
    return document


def release_vm_entry(entry):
    """Keep the original wrapper IDs and launch inputs for release VM checks."""
    projected = {key: entry[key] for key in ("command", "timeout_seconds", "tier", "needs", "tier_reason")
                 if key in entry}
    projected["id"] = entry["id"].removeprefix("vm:")
    if "requires" in entry:
        projected["requires"] = [name.removeprefix("vm:") for name in entry["requires"]]
    lease = entry["lease"]
    if lease["driver"] == "guest":
        projected["lease"] = {"type": lease["type"]} if lease["type"] else {}
    return projected


def core_checks(catalog):
    if catalog.get("schema_version") == 3:
        return catalog["checks"]
    checks = []
    for entry in catalog.get("checks", []):
        lease_type = entry.get("lease", {}).get("type")
        # Older typed leases let the broker choose the count for the selected type.
        lease = {"driver": "guest" if "lease" in entry else "controller",
                 "type": lease_type, "vms": None if lease_type else 1}
        checks.append(entry | {"id": "vm:" + entry["id"], "release": True, "lease": lease})
    return checks


def release_command(entry):
    """Keep the command identity recorded by the collector, with the slot supplied later."""
    name = entry["id"]
    if (name.startswith("vm:") or entry["lease"]["driver"] == "guest"
            or entry["timeout_seconds"] is not None or "slot_index" in entry):
        if name == RELEASE_SMOKE:
            return ["python3", "-B", "dev/release-acceptance.py", "launch-check", name]
        return ["bash", RELEASE_WRAPPER, name.removeprefix("vm:")]
    return entry["command"]


def slot_command(command, slot, index=None):
    index = len(command) if index is None else index
    return [*command[:index], "--slot", str(slot), *command[index:]]


def launch_command(entry, slot, *, release=False, token=None, image=None):
    """Build the physical invocation, preserving the existing release and Periodic timeout boundaries."""
    command = entry["command"]
    if token is not None:
        command = [arg.replace("@TOKEN@", token) for arg in command]
    lease = entry["lease"]
    guest = lease["driver"] == "guest"
    timeout = []
    if seconds := entry["timeout_seconds"]:
        duration = f"{seconds // 60}m" if not release and seconds % 60 == 0 else str(seconds)
        grace = ("60" if guest else "120") if release else "600s"
        timeout = ["timeout", "--signal=TERM", "--kill-after=" + grace, duration]
    image_args = ["--image", image] if image else []
    if not guest:
        return [*timeout, *slot_command([*command, *image_args], slot, entry.get("slot_index"))]

    lease_args = []
    if lease["type"]:
        lease_args.extend(["--type", lease["type"]])
    if lease["vms"] is not None:
        lease_args.extend(["--vm-count", str(lease["vms"])])
    purpose = entry["id"].split(":", 1)[-1].replace("/", "-")
    if release:
        purpose = "release-" + purpose
    launcher = [*slot_command(["dev/agent-e2e.sh"], slot), *lease_args, *image_args, "--vm", "1",
                "--purpose", entry.get("purpose", purpose), "--"]
    if entry.get("source_only"):
        # Rebundle the source unpacked from the frozen candidate without its release assets.
        launcher = ["env", "-u", "SUBYARD_E2E_CANDIDATE_BUNDLE", "-u", "SUBYARD_E2E_CANDIDATE_SHA256", *launcher]
    return [*launcher, *timeout, *command] if release else [*timeout, *launcher, *command]


def is_live(name):
    return name == RELEASE_SMOKE or name.startswith(("profile:", *CORE_PREFIXES))


CHECK_FIELDS = {"id", "command", "tier", "needs", "lease", "timeout_seconds", "images", "release", "schedule"}
CORE_FIELDS = {"requires", "p0_full", "periodic_id", "slot_index", "purpose", "source_only"}
CHECK_ID = re.compile(r"[a-z0-9][a-z0-9.-]{0,63}(?::[a-z0-9][a-z0-9.-]{0,63})?(?:/[A-Za-z0-9][A-Za-z0-9._-]{0,79})?")
LEASE_NAME = re.compile(r"[a-z][a-z0-9-]{0,63}")
SCRIPT = re.compile(r"(?:dev|config/profiles)/[A-Za-z0-9_./-]+\.sh")


def validate_checks(root, path, document, profile=None):
    """Validate the common schema and report independent findings in declaration order."""
    optional = {"preflight"} if profile else {"p0_excluded", "p0_full_order", "published_images", "published_classes"}
    checks = document.get("checks")
    if (type(document.get("schema_version")) is not int or set(document) - {"schema_version", "checks"} - optional
            or not isinstance(checks, list) or not checks):
        raise ValueError(f"{path.relative_to(root)}: invalid check declaration document")
    refusals = []
    ids = Counter()
    release_ids = set()
    prefix = f"profile:{profile}" if profile else None
    for index, entry in enumerate(checks):
        if not isinstance(entry, dict):
            refusals.append(f"entry {index}: expected a check object")
            continue
        name = entry.get("id")
        valid_id = isinstance(name, str) and CHECK_ID.fullmatch(name)
        label = name if valid_id else f"entry {index}"
        if (not valid_id or (prefix and name != prefix and not name.startswith(prefix + "/"))
                or (not profile and not (name == RELEASE_SMOKE or name.startswith(CORE_PREFIXES)))):
            refusals.append(f"{label}: invalid check ID for this owner")
        else:
            ids[name] += 1
            if entry.get("release") is True:
                release_ids.add(name)
        fields = CHECK_FIELDS | {"tier_reason", "tier_by_image"} | (set() if profile else CORE_FIELDS)
        if entry.keys() - fields or CHECK_FIELDS - entry.keys():
            refusals.append(f"{label}: unexpected or missing check fields")
        refusals.extend(f"{label}: {problem}" for problem in check_refusals(root, path, entry, profile))
    refusals.extend(f"{name}: duplicate check" for name, count in sorted(ids.items()) if count > 1)
    if profile:
        if "preflight" in document:
            try:
                profile_preflight(root, profile, document["preflight"])
            except ValueError as error:
                refusals.append(str(error))
        if prefix in release_ids and release_ids - {prefix}:
            refusals.append(f"{prefix}: a profile cannot declare both aggregate and lane release checks")
    else:
        for name in sorted(ids):
            if name.startswith("vm:") and name.removeprefix("vm:") in ids:
                refusals.append(f"{name}: bare selector collides with another declared check")
        for name in sorted(ids.keys() & (RELEASE_SMOKE_IMAGES.keys() - {RELEASE_SMOKE})):
            refusals.append(f"{name}: reserved for a release smoke image")
        excluded = document.get("p0_excluded", [])
        if (not isinstance(excluded, list) or any(not isinstance(lane, str) or not LEASE_NAME.fullmatch(lane) for lane in excluded)
                or len(excluded) != len(set(excluded))):
            refusals.append("p0_excluded must list distinct lane names")
        full = document.get("p0_full_order", [])
        if (not isinstance(full, list) or any(not isinstance(name, str) or name not in ids for name in full)
                or len(full) != len(set(full))):
            refusals.append("p0_full_order must list distinct declared check IDs")
        else:
            for entry in checks:
                if isinstance(entry, dict) and isinstance(entry.get("periodic_id"), str) and entry.get("id") not in full:
                    refusals.append(f"{entry.get('id')}: a Periodic alias must belong to p0_full_order")
        if "published_images" in document and not valid_images(document["published_images"]):
            refusals.append("published_images must list distinct supported default images")
        if "published_classes" in document:
            refusals.extend(published_class_refusals(root, document, release_ids))
        release_vm_checks = [entry for entry in checks if isinstance(entry, dict) and entry.get("release") is True
                             and isinstance(entry.get("id"), str) and entry["id"].startswith("vm:")]
        refusals.extend(requirement_refusals(release_vm_checks))
    if refusals:
        raise ValueError(f"{path.relative_to(root)}: " + "; ".join(refusals))


def valid_images(images):
    return (isinstance(images, list) and images and all(image in IMAGES for image in images)
            and len(images) == len(set(images)))


def check_refusals(root, path, entry, profile):
    try:
        declared_tier(entry)
    except ValueError as error:
        yield str(error)
    if type(entry.get("release")) is not bool or entry.get("schedule") not in ("periodic", "dispatch"):
        yield "release must be boolean and schedule must be periodic or dispatch"
    if not valid_images(entry.get("images")):
        yield "images must list distinct supported default images"
    image_tiers = entry.get("tier_by_image", {})
    if not isinstance(image_tiers, dict) or any(image not in IMAGES or tier not in TIERS for image, tier in image_tiers.items()):
        yield "tier_by_image must map supported images to supported tiers"
    else:
        for image, tier in image_tiers.items():
            try:
                declared_tier(entry | {"tier": tier})
            except ValueError as error:
                yield f"{image}: {error}"
    lease = entry.get("lease")
    if (not isinstance(lease, dict) or set(lease) != {"type", "vms", "cpu", "driver"}
            or lease["driver"] not in ("guest", "controller")
            or type(lease["vms"]) is not int or lease["vms"] not in (1, 2)
            or lease["cpu"] is not None and (type(lease["cpu"]) is not int or lease["cpu"] <= 0)
            or lease["type"] is not None and (not isinstance(lease["type"], str) or not LEASE_NAME.fullmatch(lease["type"]))):
        yield "invalid lease type, VM count, CPU count or driver"
    driver = lease.get("driver") if isinstance(lease, dict) else None
    timeout = entry.get("timeout_seconds")
    name = entry.get("id")
    if (timeout is not None and (type(timeout) is not int or not 60 <= timeout <= 86400)
            or timeout is None and entry.get("release") is True and not profile
            and isinstance(name, str) and name.startswith("vm:")):
        yield "timeout_seconds must be an integer from 60 to 86400, or null for a controller or workflow budget"
    command = entry.get("command")
    if not valid_command(root, path, command, profile, driver):
        yield "command must run an owner shell entry point without slot, image or timeout arguments"
    if "slot_index" in entry and (driver != "controller" or type(entry["slot_index"]) is not int
                                  or not isinstance(command, list) or not 2 <= entry["slot_index"] <= len(command)):
        yield "invalid controller slot_index"
    for field in ("p0_full", "source_only"):
        if field in entry and type(entry[field]) is not bool:
            yield f"{field} must be boolean"
    if (alias := entry.get("periodic_id")) is not None and (
            not isinstance(alias, str) or not alias.startswith("p0:") or not CHECK_ID.fullmatch(alias)
            or entry.get("release") is not True or driver != "controller"):
        yield "periodic_id must be null or a P0 alias for a release controller check"
    if "purpose" in entry and (driver != "guest" or not isinstance(entry["purpose"], str) or not LEASE_NAME.fullmatch(entry["purpose"])):
        yield "purpose must name a guest lease"
    if "requires" in entry and (entry["requires"] is None or entry.get("release") is not True
                                or not isinstance(name, str) or not name.startswith("vm:")):
        yield "requires must list other release VM checks"
    if entry.get("source_only") and driver != "guest":
        yield "source_only applies only to guest checks"


def valid_command(root, path, command, profile, driver):
    if (not isinstance(command, list) or len(command) < 2
            or any(not isinstance(arg, str) or not arg or any(ord(char) < 32 or ord(char) == 127 for char in arg)
                   or arg == "timeout" or arg.split("=", 1)[0] in ("--slot", "--image", "--timeout") for arg in command)):
        return False
    argv = command
    if driver == "guest" and not profile:
        if argv[0] == "env":
            assignments = 0
            for arg in argv[1:]:
                if not re.match(r"[A-Za-z_][A-Za-z0-9_]*=", arg):
                    break
                assignments += 1
            argv = argv[assignments + 1:]
        # A legacy guest fixture builds the engine before handing off to its shell entry point.
        if len(argv) == 3 and argv[:2] == ["bash", "-ec"]:
            return True
    if len(argv) < 2 or argv[0] != "bash" or not SCRIPT.fullmatch(argv[1]) or ".." in Path(argv[1]).parts:
        return False
    if profile:
        script = root / argv[1]
        return script.parent == path.parent and script.is_file() and not script.is_symlink()
    return True


def runner_problem(root, command):
    """Why a profile command does not start with an executable runner and an interpreter's script, or None."""
    runner = root / command[0] if "/" in command[0] else shutil.which(command[0])
    if not runner or not Path(runner).is_file():
        return f"runner {command[0]} not found"
    if not os.access(runner, os.X_OK):
        return f"runner {command[0]} is not executable"
    if command[0] in ("bash", "sh", "python3") and (len(command) < 2 or not (root / command[1]).is_file()):
        return f"{command[0]} script {command[1] if len(command) > 1 else '(none)'} not found"
    return None


TIERS = ("system-container", "runner", "vm")
VM_NEEDS = {"reboot", "kernel", "host-network", "disk-quota", "distro"}
RUNNER_NEEDS = {"kvm", "idmap-shift", "apparmor", "nested-vm", "nested-kvm"}
TIER_REASONS = {
    "needs-agent-session-store": "needs mapped write access to the private agent-session store; system-container leases mount it unshifted",
    "needs-idmap-shift": "needs idmapped shift=true mounts unavailable in system-container leases",
    "needs-apparmor": "the live AppArmor confinement probe requires shifted Incus mounts",
    "needs-kvm-vsock": "the test-vms role requires KVM and vsock devices unavailable in system-container leases",
    "legacy-route-guard": "the published baseline's route guard rejects the veth uplink of a system-container lease",
}


def declared_tier(entry):
    tier, needs = entry.get("tier", "vm"), entry.get("needs", [])
    if tier not in TIERS:
        raise ValueError(f"unknown acceptance tier {tier!r}")
    if "tier_reason" in entry:
        reason = entry["tier_reason"]
        if not isinstance(reason, str) or reason not in TIER_REASONS:
            raise ValueError(f"unknown tier_reason code {reason!r}")
    if (not isinstance(needs, list) or any(not isinstance(n, str) or n not in VM_NEEDS | RUNNER_NEEDS for n in needs)
            or len(needs) != len(set(needs))):
        raise ValueError(f"invalid acceptance needs {needs!r}")
    if tier != "vm" and (VM_NEEDS.intersection(needs) or tier == "system-container" and needs):
        raise ValueError(f"{tier} cannot provide declared needs {needs}")
    lease = entry.get("lease", {})
    if tier == "system-container" and isinstance(lease, dict) and lease.get("type") == "android-test":
        raise ValueError("system-container cannot provide an android-test lease")
    return tier


def needs_nested_hosted_cpu(entry, tier):
    # The hosted nested job requires Intel and excludes the Xeon Platinum 8573C.
    # On runner tier there is no leased VM between the workload and the hosted runner,
    # unless the check runs KVM inside a VM on the runner (nested-kvm).
    needs = entry.get("needs", [])
    return tier == "vm" and "nested-vm" in needs or tier == "runner" and "nested-kvm" in needs


def profile_inventory(root):
    rows = subprocess.check_output(["bash", "dev/test-profiles.sh", "--e2e", "--list"],
                                   cwd=root, text=True, stderr=subprocess.DEVNULL).splitlines()
    result = {}
    lane_fields = {"lanes": {"periodic_only"}, "dispatch_lanes": {"script", "timeout_minutes"}}
    for row in rows:
        kind, name, path = row.split("\t")
        if kind not in ("runner", "not-applicable") or name in result:
            raise ValueError("invalid profile acceptance inventory")
        result[name] = {"kind": kind, "path": path}
        if kind == "not-applicable":
            result[name]["reason"] = (root / path).read_text().strip()
        manifest = (root / path).parent / "acceptance-lanes.json"
        if manifest.exists():
            document = json.loads(manifest.read_text())
            if kind == "runner" and isinstance(document, dict) and document.get("schema_version") == 3:
                validate_checks(root, manifest, document, name)
                if "preflight" in document:
                    result[name]["preflight"] = document["preflight"]
                result[name]["checks"] = document["checks"]
                continue
            if (kind != "runner" or not isinstance(document, dict) or document.get("schema_version") != 1
                or not document.keys() & (lane_fields.keys() | {"preflight", "tier", "needs"})):
                raise ValueError("invalid profile acceptance lanes")
            declared_tier(document)
            result[name].update({key: document[key] for key in ("tier", "needs", "tier_reason") if key in document})
            if "preflight" in document:
                result[name]["preflight"] = profile_preflight(root, name, document["preflight"])
            ids = set()
            for field, optional_keys in lane_fields.items():
                if field not in document:
                    continue
                lanes = document[field]
                if not isinstance(lanes, list) or not lanes:
                    raise ValueError("invalid profile acceptance lanes")
                for lane in lanes:
                    if (not isinstance(lane, dict) or set(lane) - (optional_keys | {"tier", "needs", "tier_reason"}) != {"id", "arguments"}
                        or lane.get("periodic_only", True) is not True
                        or not isinstance(lane["id"], str) or not re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9._-]{0,79}", lane["id"])
                        or lane["id"] in ids or not isinstance(lane["arguments"], list)
                        or any(not isinstance(arg, str) or len(arg) > 256 or any(ord(c) < 32 or ord(c) == 127 for c in arg) for arg in lane["arguments"])
                        or "--slot" in lane["arguments"]):
                        raise ValueError("invalid or duplicate profile acceptance lane")
                    if field == "dispatch_lanes":
                        minutes = lane.get("timeout_minutes")
                        script = lane.get("script", "acceptance.sh")
                        if (type(minutes) is not int or minutes <= 0
                            or not isinstance(script, str) or not re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9._-]*\.sh", script)):
                            raise ValueError(f"invalid dispatch lane controller for {name}/{lane['id']}")
                        if (controller := manifest.with_name(script)).is_symlink() or not controller.is_file():
                            raise ValueError(f"dispatch lane script missing or unsafe for {name}/{lane['id']}: {script}")
                    declared_tier(result[name] | lane)
                    ids.add(lane["id"])
                result[name][field] = lanes
    if not result:
        raise ValueError("empty profile acceptance inventory")
    return result


def profile_preflight(root, name, command):
    if (not isinstance(command, list) or not command
            or any(not isinstance(arg, str) or not arg or len(arg) > 256 or any(ord(c) < 32 or ord(c) == 127 for c in arg) for arg in command)
            or "--slot" in command):
        raise ValueError("invalid profile acceptance preflight command")
    if problem := runner_problem(root, command):
        raise ValueError(f"invalid profile acceptance preflight command for {name}: {problem}")
    return command


# These rules apply to inventories from before profiles declared nested placement and images.
LEGACY_NESTED_PROFILES = {
    "profile:amnezia", "profile:telemetry/local", "profile:telemetry/resources",
    "profile:android/gradle", "profile:android/memory-lease",
    "profile:test-vms/broker-cold-upgrade", "profile:test-vms/memory-boundary",
}


def profile_checks(name, profile):
    """Give both consumers the same checks without rewriting a legacy profile receipt."""
    if "checks" in profile:
        return profile["checks"]
    if profile["kind"] != "runner":
        return []
    checks = []
    for lanes, dispatch in ((profile.get("lanes", [{}]), False), (profile.get("dispatch_lanes", []), True)):
        for lane in lanes:
            placement = profile | lane
            suffix = "/" + lane["id"] if "id" in lane else ""
            check_id = "profile:" + name + suffix
            tier = placement.get("tier", "vm")
            needs = placement.get("needs", [])
            legacy_nested = check_id in LEGACY_NESTED_PROFILES
            if tier != "system-container" and (legacy_nested or dispatch and "kvm" in needs) and "nested-vm" not in needs:
                needs = [*needs, "nested-vm"]
            images = IMAGES if legacy_nested or name.startswith("test-vms") else IMAGES[:2]
            command = Path(profile["path"])
            if dispatch:
                command = command.with_name(lane.get("script", "acceptance.sh"))
            checks.append({"id": check_id, "command": ["bash", str(command), *lane.get("arguments", [])],
                           "tier": tier, "needs": needs,
                           "lease": {"driver": "controller"}, "timeout_seconds": lane["timeout_minutes"] * 60 if dispatch else None,
                           "release": not dispatch and not lane.get("periodic_only"), "schedule": "dispatch" if dispatch else "periodic",
                           "images": images,
                           **({"tier_reason": placement["tier_reason"]} if "tier_reason" in placement else {})})
    return checks


def requirement_refusals(entries):
    refusals = []
    ids = {entry["id"] for entry in entries if isinstance(entry, dict) and isinstance(entry.get("id"), str)}
    for entry in entries:
        if not isinstance(entry, dict) or not isinstance(entry.get("id"), str):
            continue
        requires = entry.get("requires")
        split = isinstance(entry.get("command"), list) and "--split-covered" in entry["command"]
        if requires is None:
            if split:
                refusals.append(f"{entry['id']}: --split-covered needs the checks that run its split lanes in requires")
        elif (not isinstance(requires, list) or not requires or len(set(map(str, requires))) != len(requires)
              or any(not isinstance(name, str) or name == entry["id"] or name not in ids for name in requires)):
            refusals.append(f"{entry['id']}: requires must list distinct other catalog checks")
        elif not split:
            refusals.append(f"{entry['id']}: requires applies only to a --split-covered full P0 run")
    return refusals


def legacy_core_checks(document):
    entries = document.get("checks") if isinstance(document, dict) else None
    if not isinstance(document, dict) or set(document) != {"schema_version", "checks"} or document["schema_version"] not in (1, 2) \
            or not isinstance(entries, list) or not entries:
        raise ValueError("invalid core VM check catalog")
    refusals = []
    for index, entry in enumerate(entries):
        label = entry.get("id") if isinstance(entry, dict) and isinstance(entry.get("id"), str) else f"entry {index}"
        lease = entry.get("lease", {}) if isinstance(entry, dict) else None
        if (not isinstance(entry, dict) or set(entry) - {"id", "lease", "timeout_seconds", "command", "requires", "tier", "needs", "tier_reason"}
                or not isinstance(entry.get("id"), str) or not CORE_VM_ID.fullmatch(entry["id"])):
            refusals.append(f"{label}: invalid identity or fields")
            continue
        try:
            declared_tier(entry)
        except ValueError as err:
            refusals.append(f"{label}: {err}")
        if type(entry.get("timeout_seconds")) is not int or not 60 <= entry["timeout_seconds"] <= 86400:
            refusals.append(f"{label}: timeout_seconds must be an integer from 60 to 86400")
        command = entry.get("command")
        if (not isinstance(command, list) or len(command) < 2 or command[0] != "bash"
                or any(not isinstance(item, str) or not item or any(ord(c) < 32 for c in item) for item in command)
                or not re.fullmatch(r"(?:dev|config/profiles)/[A-Za-z0-9_./-]+\.sh", command[1]) or ".." in command[1].split("/")):
            refusals.append(f"{label}: command must run a repository shell script with bash")
        if not isinstance(lease, dict) or set(lease) - {"type"} or (
                "type" in lease and (not isinstance(lease["type"], str) or not re.fullmatch(r"[a-z][a-z0-9-]{0,63}", lease["type"]))):
            refusals.append(f"{label}: lease accepts only an environment type")
    ids = [entry["id"] for entry in entries if isinstance(entry, dict) and isinstance(entry.get("id"), str)]
    refusals += [f"{name}: duplicate check" for name in sorted({name for name in ids if ids.count(name) > 1})]
    refusals.extend(requirement_refusals(entries))
    if refusals:
        raise ValueError("invalid core VM check catalog: " + "; ".join(refusals))
    return entries
