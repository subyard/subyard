#!/usr/bin/env python3
"""Freeze a release candidate and run its acceptance checks with local reports."""
import argparse
import ast
import copy
from collections import deque, namedtuple
from concurrent.futures import FIRST_COMPLETED, Future, ThreadPoolExecutor, wait
from contextlib import contextmanager, ExitStack, suppress
from datetime import datetime, timezone
import fcntl
import hashlib
import json
import math
import os
from pathlib import Path
import platform
import re
import shutil
import signal
import socket
import struct
import subprocess
import sys
import tarfile
import tempfile
import time
import threading
import uuid

ROOT = Path(__file__).resolve().parent.parent
EVENT_LOCK = threading.Lock()
MANIFEST_LOCK = threading.Lock()
STOP = threading.Event()
HEARTBEAT_SECONDS = 60
TERM_GRACE_SECONDS = 30
KILL_GRACE_SECONDS = 10


SLOT_COUNTS = (1, 2, 3, 4)
SLOT_POLL_SECONDS = 5
SLOT_STATES = {"available", "held", "provisioning", "draining", "quarantined", "recovering", "unavailable"}


def slot_list(value):
    names = value.split(",")
    if any(not re.fullmatch(r"slot-\d{1,3}", name, re.ASCII) for name in names):
        raise argparse.ArgumentTypeError("use comma-separated slot IDs, e.g. slot-1,slot-2")
    slots = tuple(int(name[5:]) for name in names)
    if 0 in slots or len(set(slots)) != len(slots):
        raise argparse.ArgumentTypeError("slot IDs must be nonzero and unique")
    return slots


class SlotSelection(argparse.Action):
    def __call__(self, parser, namespace, values, option_string=None):
        if getattr(namespace, self.dest) is not None:
            parser.error(f"{option_string} can only be given once")
        setattr(namespace, self.dest, values)


def add_slot_arguments(parser):
    group = parser.add_mutually_exclusive_group()
    group.add_argument("--slots", type=slot_list, action=SlotSelection, metavar="slot-N[,slot-N...]",
                       help="use exactly these slots")
    group.add_argument("--slot-count", type=int, choices=SLOT_COUNTS, action=SlotSelection,
                       help="use slots 1 through N (default: slots 1 through 4)")


def selected_slots(args):
    return SLOT_COUNTS[:args.slot_count] if args.slots is None else args.slots


@contextmanager
def acceptance_lock(output, shared=False):
    with private_file(output / "collector.lock", "a") as stream:
        try:
            fcntl.flock(stream, (fcntl.LOCK_SH if shared else fcntl.LOCK_EX) | fcntl.LOCK_NB)
        except BlockingIOError:
            raise ValueError("candidate is already in use by another collector") from None
        yield


# Request handlers of the running command by action; nothing outlives the process.
CONTROL = {}
RETRYABLE = ("failed", "blocked", "interrupted", "incomplete")


def control_address(output):
    return "\0subyard-acceptance-" + hashlib.sha256(str(Path(output).resolve()).encode()).hexdigest()[:32]


def same_user(connection):
    return struct.unpack("3i", connection.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))[1] == os.geteuid()


def read_message(connection, data=b""):
    while not data.endswith(b"\n"):
        chunk = connection.recv(4096)
        if not chunk or len(data) + len(chunk) > 4096:
            raise ValueError("control message incomplete or too large")
        data += chunk
    return json.loads(data)


@contextmanager
def control(output):
    """Serve same-user requests to this collector while the command runs."""
    server = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    try:
        server.bind(control_address(output))
    except OSError:
        server.close()
        raise ValueError("candidate is already in use by another collector") from None
    server.listen(8)

    def respond(connection):
        connection.settimeout(5)
        if not same_user(connection):
            return False, "refused: request from another user"
        try:
            request = read_message(connection)
            handler = CONTROL.get(request["action"])
        except (ValueError, OSError, KeyError, TypeError):
            return False, "refused: malformed request"
        if handler is None:
            return False, "refused: " + ("no live dispatch in progress" if request["action"] == "retry"
                                         else "no hosted wait in progress")
        try:
            return handler(request)
        except (ValueError, OSError) as error:
            return False, f"refused: {error}"

    def serve():
        while True:
            try:
                connection, _ = server.accept()
            except OSError:
                return
            with connection, suppress(Exception):
                accepted, reason = respond(connection)
                connection.sendall(json.dumps({"accepted": accepted, "reason": reason}).encode() + b"\n")

    thread = threading.Thread(target=serve, daemon=True)
    thread.start()
    try:
        yield
    finally:
        try:
            server.shutdown(socket.SHUT_RDWR)  # Wakes the blocked accept.
        except OSError:
            pass
        else:
            # Close only after the server thread stops using the socket: an accept still
            # in flight keeps the address bound past this exit or reaches a reused fd.
            thread.join()
        finally:
            server.close()


def control_request(output, request):
    """Ask the collector serving output; None when no collector is running."""
    with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as client:
        try:
            client.connect(control_address(output))
        except ConnectionRefusedError:
            return None
        if not same_user(client):
            raise ValueError("control channel belongs to another user")
        client.settimeout(300)
        client.sendall(json.dumps(request).encode() + b"\n")
        reply = read_message(client)
    if not isinstance(reply, dict) or type(reply.get("accepted")) is not bool or not isinstance(reply.get("reason"), str):
        raise ValueError("malformed control reply")
    return reply


class RetryRequests:
    """Hands live retry requests from the control thread to the dispatcher."""
    def __init__(self):
        self.lock, self.items, self.open = threading.Lock(), [], True

    def submit(self, name):
        reply = Future()
        with self.lock:
            if self.open:
                self.items.append((name, reply))
                return reply
        reply.set_result("no live dispatch in progress")
        return reply

    def take(self, close=False):
        with self.lock:
            items, self.items, self.open = self.items, [], self.open and not close
        return items


def private_file(path, mode="w"):
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | (os.O_APPEND if "a" in mode else os.O_TRUNC), 0o600)
    os.fchmod(fd, 0o600)
    return os.fdopen(fd, mode)


def sync_directory(path):
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def event(output, kind, **fields):
    # Only collector-owned fields and validated structured markers enter events.
    with EVENT_LOCK, private_file(output / "events.jsonl", "a") as stream:
        stream.write(json.dumps({"time": datetime.now(timezone.utc).isoformat(),
                                 "event": kind, **fields}, sort_keys=True) + "\n")
        stream.flush()
        os.fsync(stream.fileno())
        sync_directory(output)


def command_identity(command, root):
    return [argument.replace(str(root), "${SOURCE}") for argument in command]


def execution_environment():
    return {"system": platform.system(), "machine": platform.machine(),
            "go": subprocess.check_output(["go", "version"], text=True, stderr=subprocess.DEVNULL).strip()}


def group_alive(group):
    try:
        os.killpg(group, 0)
    except ProcessLookupError:
        return False
    # killpg(0) includes orphan zombies. Only state and pgrp metadata are read;
    # environments, command lines and private configuration are never inspected.
    try:
        for path in Path("/proc").iterdir():
            if not path.name.isdecimal():
                continue
            try:
                fields = (path / "stat").read_text().rsplit(")", 1)[1].split()
            except FileNotFoundError:
                continue
            if int(fields[2]) == group and fields[0] not in ("Z", "X"):
                return True
    except (OSError, ValueError, IndexError):
        return True  # Missing process evidence is never a claim of cleanup.
    return False


def interrupt_group(process):
    def send(signum):
        try:
            os.killpg(process.pid, signum)
        except ProcessLookupError:
            pass
    send(signal.SIGTERM)
    for grace, signum in ((TERM_GRACE_SECONDS, signal.SIGKILL), (KILL_GRACE_SECONDS, None)):
        deadline = time.monotonic() + grace
        while group_alive(process.pid):
            process.poll()  # Reap our leader even while descendants finish traps.
            if time.monotonic() >= deadline:
                break
            time.sleep(0.1)
        if not group_alive(process.pid):
            process.poll()
            return "drained"
        if signum:
            send(signum)
    process.poll()
    return "unconfirmed"


def digest(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def source_fingerprint(root):
    return entries_fingerprint(source_entries(root))


def clean_environment():
    env = os.environ.copy()
    for key in ("SUBYARD_E2E_CANDIDATE_BUNDLE", "SUBYARD_E2E_CANDIDATE_SHA256",
                "SUBYARD_E2E_LOCAL_EVIDENCE", "SUBYARD_E2E_LANE", "SUBYARD_E2E_TIER",
                "SUBYARD_E2E_CONTROLLER_WORKSPACE",
                "SUBYARD_REPOSITORY_ROOT", "YARD_ENGINE_PATH"):
        env.pop(key, None)
    env["PYTHONDONTWRITEBYTECODE"] = "1"
    return env


def bundle(root, destination, *extra_paths):
    subprocess.run(["bash", "-c", '. "$1"; build_bundle "$2" "$3" "${@:4}"',
                    "release-acceptance", str(root / "dev/agent-e2e.sh"),
                    str(root), str(destination), *extra_paths], cwd=root, env=clean_environment(), check=True)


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
RUNNER_NEEDS = {"kvm", "idmap-shift", "apparmor"}
TIER_REASONS = {
    "needs-agent-session-store": "needs mapped write access to the private agent-session store; system-container leases mount it unshifted",
    "needs-idmap-shift": "needs idmapped shift=true mounts unavailable in system-container leases",
    "needs-apparmor": "the live AppArmor confinement probe requires shifted Incus mounts",
    "needs-kvm-vsock": "the test-vms role requires KVM and vsock devices unavailable in system-container leases",
    "legacy-route-guard": "the published baseline's route guard rejects the veth uplink of a system-container lease",
}


def resolve_tier(entry, level="ordinary", name=None):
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
    if level not in ("ordinary", "full"):
        raise ValueError("unknown release level")
    # The full level requires a VM for every physical check except a declared runner-tier
    # CI_HOSTED_RUNNER check, whose emulator UI needs a single nesting level.
    return "vm" if level == "full" and not (tier == "runner" and name in CI_HOSTED_RUNNER) else tier


def hosted_runner():
    # A hosted job for a CI_HOSTED_RUNNER check sets SUBYARD_E2E_TIER=runner and leases its own
    # runner. It is read from the collector's own environment: clean_environment() strips it from
    # every child command, which receives the tier of its own check instead. Only a GitHub-hosted
    # job qualifies, so a stray variable in a local shell never replaces the broker.
    return (os.environ.get("SUBYARD_E2E_TIER") == "runner" and os.environ.get("GITHUB_ACTIONS") == "true"
            and os.environ.get("RUNNER_ENVIRONMENT") == "github-hosted")


def local_lease_tier(tier):
    if tier == "runner" and hosted_runner():
        return "runner"
    return "vm" if tier == "runner" or os.environ.get("SUBYARD_CI_VM_TIER") == "1" else tier


def check_declarations(root, inventory):
    result = {"vm:" + entry["id"]: entry for entry in core_vm_catalog(root)}
    for name, entry in inventory.items():
        if "lanes" in entry:
            for lane in entry["lanes"]:
                result["profile:" + name + "/" + lane["id"]] = entry | lane
        else:
            result["profile:" + name] = entry
    return result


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
            if (kind != "runner" or document.get("schema_version") != 1
                or not document.keys() & (lane_fields.keys() | {"preflight", "tier", "needs"})):
                raise ValueError("invalid profile acceptance lanes")
            resolve_tier(document)
            result[name].update({key: document[key] for key in ("tier", "needs", "tier_reason") if key in document})
            if "preflight" in document:
                command = document["preflight"]
                if (not isinstance(command, list) or not command
                    or any(not isinstance(arg, str) or not arg or len(arg) > 256 or any(ord(c) < 32 or ord(c) == 127 for c in arg) for arg in command)
                    or "--slot" in command):
                    raise ValueError("invalid profile acceptance preflight command")
                if problem := runner_problem(root, command):
                    raise ValueError(f"invalid profile acceptance preflight command for {name}: {problem}")
                result[name]["preflight"] = command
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
                    resolve_tier(result[name] | lane)
                    ids.add(lane["id"])
                result[name][field] = lanes
    if not result:
        raise ValueError("empty profile acceptance inventory")
    return result


def external_inventory(root):
    result = {}
    for path in sorted(root.glob("config/profiles/*/tests/e2e/external-obligations.json")):
        document = json.loads(path.read_text())
        if document.get("schema_version") != 1 or not document.get("obligations"):
            raise ValueError(f"invalid external obligations: {path.relative_to(root)}")
        for item in document["obligations"]:
            key = path.parts[-4] + ":" + item["id"]
            if (key in result or not item.get("description") or not item.get("required_inputs")
                or type(item.get("required", True)) is not bool):
                raise ValueError("invalid or duplicate external obligation")
            # Missing required means true without rewriting historical receipt inventories.
            result[key] = {**item, "status": "not-run"}
    return result


def optional_external_not_run(result):
    return (result.get("required") is False and result.get("status") == "not-run"
            and set(result) <= {"id", "description", "required_inputs", "required", "status"})


def deferral_candidate_sha256(receipt):
    identity = receipt.get("preparation") or {key: receipt[key] for key in
        ("version", "source_fingerprint", "release_files", "candidate_bundle_sha256")}
    return hashlib.sha256(json.dumps(identity, sort_keys=True, separators=(",", ":")).encode()).hexdigest()


def validate_external_deferral(result, candidate_sha256):
    declaration = result.get("deferral")
    if (result.get("status") != "not-run" or "evidence_sha256" in result
        or not isinstance(declaration, dict)
        or set(declaration) != {"reason", "authorization_reference", "candidate_sha256"}
        or declaration["candidate_sha256"] != candidate_sha256
        or any(not isinstance(declaration[key], str) or not declaration[key].strip()
               or len(declaration[key]) > limit or any(ord(c) < 32 for c in declaration[key])
               for key, limit in (("reason", 1024), ("authorization_reference", 256)))):
        raise ValueError("invalid external deferral or candidate binding")


def defer_external(output, obligations, reason, authorization_reference):
    _, receipt = load_bound(output)
    if receipt.get("superseded"):
        raise ValueError("candidate was explicitly superseded; prepare a new candidate")
    if not obligations or len(set(obligations)) != len(obligations) or set(obligations) - set(receipt["external_obligations"]):
        raise ValueError("unknown or duplicate external obligation")
    declaration = {"reason": reason, "authorization_reference": authorization_reference,
                   "candidate_sha256": deferral_candidate_sha256(receipt)}
    for name in obligations:
        result = receipt["external_obligations"][name]
        validate_external_deferral({**result, "deferral": declaration}, declaration["candidate_sha256"])
        if "deferral" in result and result["deferral"] != declaration:
            raise ValueError("external deferral already recorded; preserve its authorization")
    for name in obligations:
        receipt["external_obligations"][name]["deferral"] = declaration.copy()
    save(output, receipt)
    event(output, "external-deferred", obligations=obligations, **declaration)
    print(f"DEFERRED external={','.join(obligations)} overall={receipt['result']} receipt={output / 'receipt.json'}", flush=True)
    return 0


LIVE_CAPACITY_WAIT = "120m"
# Successful release preparation jobs run these exact commands on the exact
# candidate commit and assets; a prepared candidate counts them instead of
# repeating them locally. Publication rechecks the job and workflow policy.
CI_PREPARED_CHECKS = {"shellcheck": "host-free-verify", "verify": "host-free-verify",
                      "local-adapters": "prepare", "compatibility": "prepare"}


# release.yml Git-blob policies reviewed to run each CI_PREPARED_CHECKS command in the
# named job on the exact candidate commit and exported assets.
CI_COUNTED_POLICIES = frozenset({
    "e952002eada45e0d6f245fbc61f5403c7325ae5d",
    # Immutable action pins; exact candidate refs, checks and asset export retained.
    "4089769ddfcdfa54fdfeb1d11498acf6af1fd42f",
    # The engine self-check uses the `yard version` subcommand.
    "e392fe64fbd8d45fe359526bde1a1688c56646da",
    # Test release version moved above the 0.28.0 update anchor; engine self-check uses `yard version`.
    "e903d9e71d3d2a92bd04fe401f1b0b50d21b8017",
    # Dispatch at the candidate; checkout uses the workflow SHA with an exact commit guard.
    "c91e74a532fb6624fd04107c3fe167f47ec36f55",
    # host-free-verify job limit raised to 70 minutes; commands unchanged.
    "9eb85775fcd01585c6f4a745d7b3b32c3d67700e",
    # host-free-verify runs the shared parallel ShellCheck runner.
    "c8c262c85a127ba8034478cbacc1720f15597b56",
    # host-free-verify also uploads profile test logs.
    "4796e78c8e1657f31f89a32a3f8e4f38dd6c0372",
    # actions/setup-go pinned to v7.1.0; commands unchanged.
    "4e5dd6d76dec4c405ebaaa8a6972925cabcdfce3",
    # Test tools install through dev/ci/apt-install.sh; commands unchanged.
    "dd4bdf5d464a4cbf830fd0aa136b757e178b3beb",
    # prepare attests build provenance of the frozen assets; commands unchanged.
    "e0a8d077cba8ddd5982cd3c17c6e1a848cc185c5",
    # host-free-verify installs acl for the default-ACL transport identity test.
    "71f7ec83f04f6a01b62419b2c95d54dcc1460a98",
    # host-free-verify installs python3-websocket for the real CDP timeout exception test.
    "0ef67f88483eef59ffd15a1801e2be133aecb26f",
})


# Exact commands eligible for the reviewed hosted VM workflow. New lanes require review.
CI_HOSTED_CHECKS = frozenset({
    "profile:orca/bootstrap", "profile:orca/existing-yard", "profile:orca/resource",
    "profile:orca/projects", "profile:orca/ssh-agent", "profile:orca/codex-permissions",
    "profile:orca/managed-agents", "profile:orca/identity-rename",
    "vm:published-upgrade/anchor", "vm:published-upgrade/0.31.0",
    "vm:published-upgrade/0.32.0", "vm:published-upgrade/0.33.0",
    "vm:published-upgrade/0.34.0", "vm:published-upgrade/0.35.0",
    "vm:published-upgrade/0.36.0",
    "vm:integration-selection/default", "vm:integration-selection/container",
    "vm:integration-selection/special", "vm:disabled-components",
    "profile:test-vms/full-uninstall", "profile:github", "vm:p0-full-uninstall",
    # Split from vm:p0-full, whose --split-covered matrix keeps only the nested-VM stages.
    "vm:p0-power-systemd", "vm:p0-legacy-continuation",
    "profile:subyard-dev", "profile:openclaw", "profile:git-fetch", "profile:hermes",
    "profile:telemetry/published-rollback", "profile:user-dotfiles", "profile:user-skills",
    "profile:android/full", "profile:herdr/lifecycle", "profile:test-vms-client",
    # Runs on the hosted runner itself, see CI_HOSTED_RUNNER.
    "profile:android/share",
    # Nested-VM checks: release-vm.yml runs them only on Intel runners, see CI_HOSTED_NESTED.
    "profile:amnezia", "profile:android/gradle", "profile:android/memory-lease",
    "profile:telemetry/local", "profile:telemetry/resources",
    "profile:test-vms/broker-cold-upgrade", "profile:test-vms/memory-boundary",
    "vm:staging-reliability", "vm:p0-yard-maintenance",
    "vm:p0-full",
})
# Hosted checks that boot a VM inside the leased VM: the Periodic E2E NESTED and SPLIT checks.
# release-vm.yml runs them in copies on Intel runners only and reschedules those that found none.
CI_HOSTED_NESTED = CI_HOSTED_CHECKS & frozenset({
    "profile:amnezia", "profile:android/gradle", "profile:android/memory-lease",
    "profile:telemetry/local", "profile:telemetry/resources",
    "profile:test-vms/broker-cold-upgrade", "profile:test-vms/memory-boundary",
    "vm:staging-reliability", "vm:p0-yard-maintenance", "vm:p0-full",
})
# Runner-tier hosted checks that keep their declared tier, as in Periodic E2E: the job's own
# ubuntu-24.04 runner is the lease, so the emulator is not nested inside a leased VM. The share
# lane needs an emulator UI that accepts input, which a VM inside the runner VM is too slow for.
# This holds at the full release level too, where every other physical check resolves to the vm tier.
CI_HOSTED_RUNNER = CI_HOSTED_CHECKS & frozenset({"profile:android/share"})
# release-vm.yml Git blobs reviewed to execute one exact collector selection per job.
CI_HOSTED_POLICIES = frozenset({
    "911e6588dded3367817a8c21c5a849dd5b945b2e",
    "836bbd8229d65149c75731a2f9ea46f2aa45e241",
    # Checkout uses the workflow SHA; the exact workflow/candidate commit guard is retained.
    "14d5180368026f77db2f4890ec5b3d0fd9706a24",
    # Evidence artifacts are named per attempt, so a rerun job uploads beside the earlier attempt.
    "bf7eea8d8a2ddc4073a7fe7d4be8a6ce6475a13e",
    # actions/setup-go pinned to v7.1.0; commands unchanged.
    "dcccabd1926c795ef9749c89e770a89875eeaf50",
    # Hosted VM jobs explicitly select the VM tier.
    "db009feebe6cca65e065ad05f8c1f7a7deeeca56",
    # Nested checks run in Intel-only copies; the reschedule job dispatches the next run.
    "f7f01b7da3478cabd211ea7459ae206d609267b2",
})
# release-vm.yml blobs that accept the nested and attempt inputs.
CI_HOSTED_NESTED_POLICIES = frozenset({
    "f7f01b7da3478cabd211ea7459ae206d609267b2",
})


def hosted_checks(root, version, inventory):
    # A hosted job runs the candidate's exporter, which accepts only its pinned inventory.
    node = source_definition(root, "dev/release-acceptance.py", "CI_HOSTED_CHECKS")
    if node is None:
        return []
    match node:
        case ast.Assign(value=ast.Call(func=ast.Name(id="frozenset"), args=[ast.Set(elts=items)], keywords=[])) if all(
                isinstance(item, ast.Constant) and isinstance(item.value, str) for item in items):
            pinned = {item.value for item in items}
        case _:
            raise ValueError("invalid pinned CI_HOSTED_CHECKS declaration")
    declared = commands(root, version, inventory)
    unknown = sorted(pinned - {name for name, command in declared.items() if command})
    if unknown:
        raise ValueError("unknown CI hosted checks: " + ",".join(unknown))
    return sorted(pinned & CI_HOSTED_CHECKS)


def validate_hosted_binding(name, result, candidate, manifest):
    metadata = result.get("ci_hosted")
    if (name not in CI_HOSTED_CHECKS or result.get("execution") != "ci-hosted"
        or result.get("inherited") or "evidence_transfer" in result
        or not isinstance(metadata, dict) or set(metadata) != {"run_id", "run_attempt", "job_id", "policy", "head_sha", "candidate_sha256"}
        or any(type(metadata[key]) is not int or metadata[key] < 1 for key in ("run_id", "run_attempt", "job_id"))
        or metadata["policy"] not in CI_HOSTED_POLICIES
        or not isinstance(metadata["head_sha"], str) or not re.fullmatch(r"[0-9a-f]{40}", metadata["head_sha"])
        or metadata["candidate_sha256"] != candidate["candidate_sha256"]
        or any(manifest["candidate"][key] != value for key, value in candidate.items() if key != "candidate_bundle_sha256")
        or result.get("execution_environment") != manifest["environment"]
        or result.get("status") != "passed" or result.get("capture_status") != "recorded"
        or result.get("environment_evidence") != "recorded" or not result.get("environments")):
        raise ValueError("CI hosted result identity, policy or complete cleanup changed")


def git_blob_sha(data):
    return hashlib.sha1(b"blob %d\0" % len(data) + data).hexdigest()


def source_definition(root, relative, name):
    """Find a top-level declaration without executing pinned candidate code."""
    path = root / relative
    if path.is_file():
        for node in ast.parse(path.read_text()).body:
            if isinstance(node, (ast.FunctionDef, ast.ClassDef)) and node.name == name:
                return node
            if isinstance(node, ast.Assign) and any(isinstance(target, ast.Name) and target.id == name for target in node.targets):
                return node
    return None


def source_declares(root, relative, name):
    return source_definition(root, relative, name) is not None


def counts_ci_preparation(root):
    # The dispatched workflow ref must carry the candidate's own release.yml, so its blob is the run policy.
    workflow = root / ".github/workflows/release.yml"
    return (source_declares(root, "dev/release-acceptance.py", "CI_PREPARED_CHECKS") and workflow.is_file()
            and git_blob_sha(workflow.read_bytes()) in CI_COUNTED_POLICIES)


def ci_prepared_result(name, candidate_id):
    return ["ci-prepared", candidate_id, CI_PREPARED_CHECKS[name]]


def verify_evidence_applies(root, output):
    """Whether validated local or CI-prepared verify evidence covers this source."""
    source, receipt = load_bound(output)
    check = receipt["checks"]["verify"]
    if source.resolve() != root.resolve() or check["status"] != "passed":
        return False
    if check.get("command") == command_identity(["make", "verify"], source):
        return check.get("execution_environment") == execution_environment()
    return (check.get("execution") == "ci-preparation" and "preparation" in receipt
            and counts_ci_preparation(source)
            and check.get("command") == ci_prepared_result("verify", receipt["preparation"]["candidate_id"]))


OPTIONAL_VM_NOT_RUN = {"status": "not-run", "reason": "optional VM check; run explicitly with --with-vms or --only"}


def vm_checks_optional(root):
    # Read the declaration from pinned source; historical candidates keep their policy.
    path = root / "dev/release-acceptance.py"
    if tiered_catalog(root) or not path.is_file():
        return False
    for node in ast.parse(path.read_text()).body:
        if isinstance(node, ast.Assign) and any(isinstance(target, ast.Name) and target.id == "OPTIONAL_VM_NOT_RUN" for target in node.targets):
            return ast.literal_eval(node.value) == OPTIONAL_VM_NOT_RUN
    return False


def optional_vm_not_run(name, result):
    return name.startswith(("profile:", "vm:")) and result == OPTIONAL_VM_NOT_RUN


SMOKE_IMAGES = {"p0-release-smoke": "debian-13", "vm:p0-release-smoke/ubuntu-24.04": "ubuntu-24.04",
                "vm:p0-release-smoke/ubuntu-26.04": "ubuntu-26.04"}
GRANT_TIERS = {"subyard-pair": "vm", "android-test": "vm", "system-container": "system-container", "runner": "runner"}

CORE_VM_CATALOG = "dev/e2e/release-vm-checks.json"
CORE_VM_ID = re.compile(r"[a-z0-9][a-z0-9.-]{0,63}(?:/[a-z0-9][a-z0-9.-]{0,63})?")


def tiered_catalog(root):
    path = root / CORE_VM_CATALOG
    document = json.loads(path.read_text()) if path.is_file() else {}
    return isinstance(document, dict) and document.get("schema_version") == 2


def required_vm_checks(results, requirements):
    """The one split-requirement rule: {required check: owner} for each owner that is requested or
    has any recorded result, i.e. is not an untouched optional VM check. Such a required check is
    never optional, even while it is not run."""
    return {name: owner for owner, names in sorted(requirements.items())
            if not optional_vm_not_run(owner, results.get(owner, OPTIONAL_VM_NOT_RUN)) for name in names}


def optional_vm_unrequired(name, result, required):
    return optional_vm_not_run(name, result) and name not in required


def selected_requirements(receipt, names):
    """Checks that these selected checks require and that a run therefore also selects."""
    return set(required_vm_checks({name: {"status": "pending"} for name in names}, receipt.get("requirements", {}))) - set(names)


def with_requirements(receipt, names):
    """Names plus the checks required when these are requested, together with recorded owners."""
    requested = {**receipt["checks"], **{name: {"status": "pending"} for name in names}}
    return set(names) | set(required_vm_checks(requested, receipt.get("requirements", {})))


def core_vm_checks(root):
    """Core VM release checks declared by the candidate's pinned source, in catalog order.
    Candidates prepared before the catalog declare none."""
    return [entry["id"] for entry in core_vm_catalog(root)]


def core_vm_requirements(root):
    """Catalog checks that count only together with others: {vm:ID: [vm:REQUIRED, ...]}.
    A full P0 run with --split-covered requires the checks that run its split lanes."""
    return {"vm:" + entry["id"]: ["vm:" + name for name in entry["requires"]]
            for entry in core_vm_catalog(root) if "requires" in entry}


def core_vm_catalog(root):
    path = root / CORE_VM_CATALOG
    if not path.is_file():
        return []
    document = json.loads(path.read_text())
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
            resolve_tier(entry)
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
    if refusals:
        raise ValueError("invalid core VM check catalog: " + "; ".join(refusals))
    return entries


def transfer_target_open(name, result):
    # load_bound rejects an optional not-run that hides a request, attempt or log,
    # so the exact value is as untouched as pending. Any other not-run stays closed.
    return result["status"] == "pending" or optional_vm_not_run(name, result)


def validate_optional_vm_history(output, names):
    if not names:
        return
    for name in names:
        prefix = name.replace(":", "-").replace("/", "-")
        log = output / (prefix + ".log")
        if log.exists() or log.is_symlink() or any(re.fullmatch(re.escape(prefix) + r"-[0-9a-f]{8}\.log", path.name)
                                                  for path in output.glob(prefix + "-*.log")):
            raise ValueError("optional VM not-run cannot hide existing execution logs")
    events = output / "events.jsonl"
    if events.exists():
        with events.open() as stream:
            for line in stream:
                item = json.loads(line)
                if (not isinstance(item, dict) or not isinstance(item.get("checks", []), list)
                    or any(not isinstance(name, str) for name in item.get("checks", []))
                    or item.get("check") is not None and not isinstance(item["check"], str)):
                    raise ValueError("invalid retained collector execution event")
                if item.get("check") in names or names.intersection(item.get("checks", [])):
                    raise ValueError("optional VM not-run cannot hide a previous request or execution")
    for path in output.glob("attempts/*.json"):
        item = json.loads(path.read_text())
        if (not isinstance(item, dict) or set(item) != {"schema_version", "id", "manifest_sha256", "check", "command", "result"}
            or item["schema_version"] != 1 or not isinstance(item["check"], str)):
            raise ValueError("invalid retained collector attempt")
        if item["check"] in names:
            raise ValueError("optional VM not-run cannot hide a previous attempt")
    for path in output.glob("runs/*.json"):
        item = json.loads(path.read_text())
        if (not isinstance(item, dict) or item.get("schema_version") != 1
            or any(not isinstance(item.get(key, []), list) or any(not isinstance(name, str) for name in item.get(key, []))
                   for key in ("selected", "requested")) or "selected" not in item):
            raise ValueError("invalid retained collector invocation")
        if names.intersection(item["selected"]) or names.intersection(item.get("requested", [])):
            raise ValueError("optional VM not-run cannot hide a previous request")


PROCESS_COVERAGE_DIAGNOSTIC = {"status": "not-applicable", "reason": "optional process coverage diagnostic; ordinary process contracts run in verify"}


def commands(root, version, inventory, periodic=False):
    release = root / ".subyard-acceptance/release"
    result = {
        "verify": ["make", "verify"],
        # Historical candidates retain the command recorded in their local receipts.
        "shellcheck": ["bash", "dev/shellcheck.sh"] if (root / "dev/shellcheck.sh").is_file() else
            ["bash", "-c", 'mapfile -t files < <(find scripts dev config/profiles config/agents tests -type f -name "*.sh" -print | sort); shellcheck -x -S warning bin/yard completions/yard.bash "${files[@]}"'],
        "process-coverage": ["bash", "dev/process-coverage.sh"],
        "local-adapters": ["bash", "tests/real-host/adapter-contracts.sh"],
        "compatibility": ["python3", "dev/verify-release-upgrades.py", "--release-dir", str(release), "--version", version],
        "p0-release-smoke": ["bash", "dev/e2e/p0-acceptance.sh"],
    }
    if tiered_catalog(root) and not periodic:
        for name, image in SMOKE_IMAGES.items():
            if name not in result:
                result[name] = ["bash", "dev/e2e/p0-acceptance.sh", "--image", image]
    for check in core_vm_checks(root):
        result["vm:" + check] = ["bash", "dev/e2e/release-vm-check.sh", check]
    for name, entry in inventory.items():
        if "preflight" in entry:
            result["profile-preflight:" + name] = entry["preflight"]
        if "lanes" in entry:
            for lane in entry["lanes"]:
                if lane.get("periodic_only") and not periodic:
                    continue
                result["profile:" + name + "/" + lane["id"]] = ["bash", entry["path"], *lane["arguments"]]
        else:
            result["profile:" + name] = ["bash", entry["path"]] if entry["kind"] == "runner" else None
    return result


def update_result(receipt):
    receipt["coverage"] = {kind: sorted(name for name, item in receipt["checks"].items()
        if item["status"] == "passed" and bool(item.get("inherited")) == inherited)
        for kind, inherited in (("executed", False), ("inherited", True))}
    receipt["profile_results"] = {}
    for name in receipt.get("profiles", {}):
        family = "profile:" + name
        children = [value["status"] for key, value in receipt["checks"].items()
                    if key == family or key.startswith(family + "/")]
        receipt["profile_results"][name] = ("failed" if "failed" in children else
            "passed" if children and all(state == "passed" for state in children) else
            "not-applicable" if children == ["not-applicable"] else
            "not-run" if children and all(state == "not-run" for state in children) else "incomplete")
    required = required_vm_checks(receipt["checks"], receipt.get("requirements", {}))
    states = [item["status"] for name, item in receipt["checks"].items() if not optional_vm_unrequired(name, item, required)]
    states += ["missing" for name in required if name not in receipt["checks"]]
    receipt["reproducible_result"] = (
        "failed" if "failed" in states else
        "passed" if all(state in ("passed", "not-applicable") for state in states) else "incomplete")
    if receipt["reproducible_result"] == "passed" and any(
        receipt["checks"].get(name, {}).get("status") != "not-applicable"
        and not optional_vm_unrequired(name, receipt["checks"].get(name, {}), required)
        for name in receipt.get("operator_exclusions", [])):
        receipt["reproducible_result"] = "incomplete"
    receipt["result"] = receipt["reproducible_result"]
    if receipt["result"] == "passed" and any(
        item["status"] != "passed" and not optional_external_not_run(item)
        for item in receipt["external_obligations"].values()):
        receipt["result"] = "incomplete"
    if receipt.get("superseded"):
        receipt["result"] = "incomplete"


def save(output, receipt):
    update_result(receipt)
    receipt["updated_at"] = datetime.now(timezone.utc).isoformat()
    temporary = output / "receipt.json.next"
    with private_file(temporary) as stream:
        stream.write(json.dumps(receipt, indent=2, sort_keys=True) + "\n")
        stream.flush()
        os.fsync(stream.fileno())
    temporary.replace(output / "receipt.json")
    sync_directory(output)


class Invocation:
    """One selection run, distinct from the candidate's accumulated evidence."""
    OUTCOME_FIELDS = ("status", "exit_code", "termination", "signal", "reason", "duration_seconds",
                      "log", "log_sha256", "failure_class", "last_completed_phase", "cleanup",
                      "cleanup_status", "capture_status", "environment_evidence", "slot")

    def __init__(self, output, receipt, selected, pending, excluded, requested=None):
        self.output, self.receipt = output, receipt
        self.id = uuid.uuid4().hex
        self.path = output / "runs" / (self.id + ".json")
        self.selected, self.pending = sorted(selected), set(pending)
        self.attempted, self.outcomes = set(), {}
        self.not_started_reasons = {}
        self.reused = sorted(name for name in selected - self.pending
                             if receipt["checks"][name]["status"] == "passed")
        self.document = {"schema_version": 1, "invocation_id": self.id,
            "candidate": {key: receipt.get(key) for key in
                          ("version", "source_fingerprint", "runtime_sha256", "candidate_bundle_sha256")},
            "started_at": datetime.now(timezone.utc).isoformat(), "selected": self.selected,
            "requested": sorted(selected if requested is None else requested),
            "excluded": sorted(excluded), "state": "running"}
        self.path.parent.mkdir(mode=0o700, exist_ok=True)
        sync_directory(output)
        self.write()
        print(f"INVOCATION id={self.id} result={self.path}", flush=True)

    def start(self, name):
        self.attempted.add(name)
        try:
            self.write()
        except Exception:
            self.attempted.remove(name)
            self.not_started_reasons[name] = "dispatch-capture-error"
            raise

    def cancel_start(self, name):
        self.attempted.remove(name)
        self.not_started_reasons[name] = "interrupted-before-dispatch"
        self.write()

    def record(self, name, result):
        self.outcomes[name] = {key: result[key] for key in self.OUTCOME_FIELDS if key in result}

    def write(self, state="running", reason="not-dispatched", capture_status="recorded"):
        checks = {}
        for name in self.selected:
            if name in self.attempted:
                checks[name] = self.outcomes.get(name, {"status": "incomplete", "reason": "attempt-result-unavailable",
                                                       "exit_code": None, "termination": "unknown",
                                                       "capture_status": "unknown", "cleanup_status": "unknown"})
            elif name in self.reused or name not in self.pending:
                checks[name] = {key: value for key, value in self.receipt["checks"][name].items()
                                if key in self.OUTCOME_FIELDS}
            else:
                checks[name] = {"status": "not-started", "reason": self.not_started_reasons.get(name, reason)}
        statuses = [item["status"] for item in checks.values()]
        selected_status = ("failed" if "failed" in statuses else
                           "passed" if all(status in ("passed", "not-applicable") for status in statuses)
                           else "incomplete")
        # A running or failed capture can never certify the selected invocation.
        if state in ("running", "interrupted", "error") and selected_status == "passed":
            selected_status = "incomplete"
        receipt_bytes = (self.output / "receipt.json").read_bytes() if (self.output / "receipt.json").is_file() else None
        saved_receipt = json.loads(receipt_bytes) if receipt_bytes is not None else {}
        self.document.update(state=state, attempted=sorted(self.attempted), reused=self.reused,
            not_started=[{"check": name, "reason": item["reason"]} for name, item in checks.items()
                         if item["status"] == "not-started"], checks=checks,
            selected_status=selected_status, reproducible_status=saved_receipt.get("reproducible_result", "incomplete"),
            overall_status=saved_receipt.get("result", "incomplete"), capture_status=capture_status,
            receipt="receipt.json", receipt_sha256=hashlib.sha256(receipt_bytes).hexdigest() if receipt_bytes is not None else None)
        if state != "running":
            self.document["finished_at"] = datetime.now(timezone.utc).isoformat()
        temporary = self.path.with_suffix(".json.next")
        with private_file(temporary) as stream:
            stream.write(json.dumps(self.document, indent=2, sort_keys=True) + "\n")
            stream.flush()
            os.fsync(stream.fileno())
        temporary.replace(self.path)
        sync_directory(self.path.parent)

    def finish(self, state, reason="not-dispatched", capture_status="recorded"):
        self.write(state, reason, capture_status)
        event(self.output, "run-result", invocation_id=self.id,
              status="interrupted" if state == "interrupted" else self.document["overall_status"],
              state=state, selected_status=self.document["selected_status"],
              reproducible_status=self.document["reproducible_status"], overall_status=self.document["overall_status"],
              result=f"runs/{self.id}.json", receipt_sha256=self.document["receipt_sha256"],
              capture_status=capture_status)
        print(f"INVOCATION id={self.id} state={state} selected={self.document['selected_status']} "
              f"reproducible={self.document['reproducible_status']} overall={self.document['overall_status']} "
              f"result={self.path}", flush=True)


def execute(name, command, root, output, env, slot=None):
    log = output / (name.replace(":", "-").replace("/", "-") + "-" + uuid.uuid4().hex[:8] + ".log")
    argv = command + (["--slot", str(slot)] if slot else [])
    print(f"RUN {name}" + (f" slot={slot}" if slot else ""), flush=True)
    start = time.monotonic()
    event(output, "check-start", check=name, slot=slot)
    interrupted = False
    cleanup_status = None
    markers = set()
    phases = {}
    offset = 0
    next_heartbeat = start + HEARTBEAT_SECONDS
    process, code, capture_error = None, None, False
    # A random per-lane ID: only the lane's own client prints records with it; guests never receive it.
    lane = uuid.uuid4().hex if slot else None
    try:
        with private_file(log, "wb") as stream:
            if lane:
                stream.write(f"E2E_LANE id={lane}\n".encode())
                stream.flush()
                env = dict(env, SUBYARD_E2E_LANE=lane)
            process = subprocess.Popen(argv, cwd=root, env=env, stdin=subprocess.DEVNULL, stdout=stream,
                                       stderr=subprocess.STDOUT, start_new_session=True)
            while process.poll() is None:
                if STOP.wait(0.2):
                    interrupted = True
                    # This new process group belongs exclusively to this invocation.
                    cleanup_status = interrupt_group(process)
                    break
                if time.monotonic() >= next_heartbeat:
                    event(output, "heartbeat", check=name, slot=slot,
                          duration_seconds=round(time.monotonic() - start, 2))
                    next_heartbeat = time.monotonic() + HEARTBEAT_SECONDS
                offset = phase_events(output, name, log, offset, markers, phases=phases)
            if STOP.is_set() and not interrupted:
                interrupted = True
                cleanup_status = interrupt_group(process)
            code = process.poll() if cleanup_status == "unconfirmed" else process.wait()
            stream.flush()
            os.fsync(stream.fileno())
        phase_events(output, name, log, offset, markers, final=True, phases=phases)
    except (OSError, subprocess.SubprocessError):
        capture_error = True
        if process is not None:
            if process.poll() is None:
                cleanup_status = interrupt_group(process)
            code = process.poll()
    try:
        log_sha256 = digest(log)
    except OSError:
        log_sha256, capture_error = None, True
    evidence = None
    if lane and not capture_error:
        try:
            evidence = lane_evidence(log, slot, lane)
        except OSError:
            capture_error = True
    status, reason = lane_status({"exit_code": code, "capture_status": "failed" if capture_error else "recorded",
                                  "cleanup": phases.get("cleanup")}, evidence)
    status = "interrupted" if interrupted else status
    blocked = reason[len("capacity_"):] if status == "blocked" else None
    result = {"status": status, "exit_code": code,
              "duration_seconds": round(time.monotonic() - start, 2), "log": log.name,
              "log_sha256": log_sha256, "command": command_identity(command, root)}
    result["termination"] = termination(code)
    if result["termination"] == "signal":
        result["signal"] = -code if code < 0 else code - 128
    result["last_completed_phase"] = phases.get("last_completed_phase", "unknown")
    if phases.get("cleanup"):
        result["cleanup"] = phases["cleanup"]
    result["capture_status"] = "failed" if capture_error else "recorded"
    result["cleanup_status"] = "recorded" if phases.get("cleanup") else "unknown"
    if phases.get("budgets"):
        result["phase_budgets"] = phases["budgets"]
    if code != 0:
        result["failure_class"] = ("environment" if blocked else "timeout" if code == 124
                                   else phases.get("failure_class", "unknown"))
    # Only the lane's own grants are its environments; nested guest clients lease their own.
    if slot:
        environments = grant_environments(evidence.environments) if evidence else []
        result["environments"] = environments
        result["environment_evidence"] = "recorded" if environments else "unknown"
    if reason and not interrupted:
        result["reason"] = reason
    if cleanup_status:
        result["cleanup_status"] = cleanup_status
    if slot:
        result["slot"] = slot
    try:
        event(output, "check-result", check=name, **{key: value for key, value in result.items() if key != "command"})
    except OSError:
        result["capture_status"] = "failed"
        if result["status"] == "passed":
            result["status"] = "failed"
    print(f"RESULT {name} {result['status']} exit={code} log={log}", flush=True)
    return result


def phase_events(output, name, log, offset, seen, final=False, phases=None):
    offset, discard = offset if isinstance(offset, tuple) else (offset, False)
    with log.open("rb") as stream:
        stream.seek(offset)
        count = 0
        while final or count < 200:
            count += 1
            line = stream.readline(4097)
            if not line:
                break
            if discard or len(line) > 4096:
                discard = not line.endswith(b"\n")
                offset = stream.tell()
                continue
            if not line.endswith(b"\n"):
                break
            offset = stream.tell()
            marker = re.fullmatch(rb"  \[( \.\. | ok |fail)\] phase=([a-zA-Z0-9_./-]{1,100})(?: [^\r\n]*)?\n", line)
            if marker:
                key = (marker[1], marker[2])
                if key not in seen:
                    seen.add(key)
                    event(output, "phase", check=name, phase=marker[2].decode(),
                          state={b" .. ": "started", b" ok ": "passed", b"fail": "failed"}[marker[1]])
            stage = re.fullmatch(rb"E2E_PHASE phase=(allocation|packing|transport|guest|guest-cleanup|cleanup/release|fixture/[a-z0-9-]{1,60}) state=(start|end) duration_seconds=([0-9]{1,9}) exit_code=([0-9]{1,3})(?: vm=([12]))?\n", line)
            if (stage and int(stage[4]) <= 255
                and (stage[2] != b"start" or (stage[3] == b"0" and stage[4] == b"0"))
                and bool(stage[5]) == (stage[1] in (b"transport", b"guest", b"guest-cleanup"))):
                event(output, "controller-phase", check=name, phase=stage[1].decode(),
                      state=stage[2].decode(), duration_seconds=int(stage[3]),
                      exit_code=int(stage[4]), **({"vm": int(stage[5])} if stage[5] else {}))
                if phases is not None and stage[2] == b"end":
                    phase = stage[1].decode()
                    if phase == "cleanup/release" or "cleanup" in phase:
                        key = phase + ("/vm" + stage[5].decode() if stage[5] else "")
                        phases.setdefault("cleanup", {})[key] = {"exit_code": int(stage[4]), "duration_seconds": int(stage[3])}
                    elif stage[4] == b"0":
                        phases["last_completed_phase"] = phase
            failure = re.fullmatch(rb"E2E_FAILURE class=(product|fixture|environment|timeout|unknown)\n", line)
            if failure and phases is not None:
                phases["failure_class"] = failure[1].decode()
            budget = re.fullmatch(rb"E2E_BUDGET phase=(guest-cleanup|fixture/[a-z0-9-]{1,60}) budget_seconds=([0-9]{1,5}) grace_seconds=([0-9]{1,4})(?: vm=([12]))?\n", line)
            if budget and phases is not None and bool(budget[4]) == (budget[1] == b"guest-cleanup"):
                key = budget[1].decode() + ("/vm" + budget[4].decode() if budget[4] else "")
                phases.setdefault("budgets", {})[key] = {"budget_seconds": int(budget[2]), "grace_seconds": int(budget[3])}
            release = re.fullmatch(rb"E2E_RELEASE state=(start|end) duration_seconds=([0-9]{1,9}) budget_seconds=180 grace_seconds=5 exit_code=([0-9]{1,3})\n", line)
            if release and int(release[3]) <= 255 and (release[1] != b"start" or (release[2] == b"0" and release[3] == b"0")):
                event(output, "lease-release", check=name, state=release[1].decode(), duration_seconds=int(release[2]),
                      budget_seconds=180, grace_seconds=5, exit_code=int(release[3]))
                if phases is not None:
                    phases.setdefault("budgets", {})["lease-release"] = {"budget_seconds":180, "grace_seconds":5}
                    if release[1] == b"end":
                        phases.setdefault("cleanup", {})["lease-release"] = {"exit_code":int(release[3]), "duration_seconds":int(release[2])}
            environment = re.fullmatch(rb"E2E lease: [^\r\n]{0,2000} type=(subyard-pair|system-container|android-test) vms=([12]) base=([0-9a-f]{64})\n", line)
            if environment and (environment[1], environment[2]) in ((b"subyard-pair", b"1"), (b"subyard-pair", b"2"), (b"system-container", b"1"), (b"system-container", b"2"), (b"android-test", b"1")):
                key = ("environment", environment[1].decode(), int(environment[2]), environment[3].decode())
                if key not in seen:
                    seen.add(key)
                    event(output, "environment", check=name, type=key[1], vm_count=key[2], base_fingerprint=key[3])
    return offset, discard


LANE_ID = re.compile(r"[0-9a-f]{32}")
LANE_HEADER = re.compile(rb"E2E_LANE id=([0-9a-f]{32})\n")
LANE_RECORD = re.compile(rb"run=([0-9a-f]{8}) slot=slot-([0-9]{3}) event=([a-z]{1,8})([^\r\n]{0,160})\n")
LANE_EVENTS = {event: re.compile(fields) for event, fields in (
    (b"request", rb""), (b"grant", rb" type=(subyard-pair|system-container|android-test|runner) vms=([12]) base=([0-9a-f]{64})(?: image=(debian-13|ubuntu-24\.04|ubuntu-26\.04) arch=(amd64|arm64))?"),
    (b"refused", rb" resource=(memory|disk|slot)(?: state=(provisioning|held|draining|recovering))?"), (b"work", rb" vm=([12])"),
    (b"cleaned", rb" vm=([12]) exit_code=([0-9]{1,3})"), (b"release", rb" exit_code=([0-9]{1,3})"))}
# The longest well-formed record line, from its `E2E_LEASE lane=ID ` prefix to the newline.
LANE_RECORD_BYTES = 260
LaneEvidence = namedtuple("LaneEvidence", "issue refusal environments cleaned completed")


def termination(code):
    return ("signal" if code is not None and (code < 0 or code in (130, 137, 143))
            else "timeout" if code == 124 else "exit" if code is not None else "unknown")


def lane_evidence(log, slot, declared=None):
    """LaneEvidence from the lane's own `E2E_LEASE lane=ID` records, with ID from the log's
    `E2E_LANE id=ID` header: the first issue, the final typed capacity refusal, the typed grants'
    environments, cleaned VMs and the number of cleanly released leases.

    Each run's request ends in a grant or a typed refusal, and a grant in a release with exit 0
    after every VM staged in it was cleaned with exit 0. Lines with other IDs are ignored; a
    declared launcher ID must equal the header."""
    def refused(issue):
        return LaneEvidence(issue, None, [], [], 0)
    with open(log, "rb") as stream:
        header = LANE_HEADER.fullmatch(stream.readline(64))
        if not header or slot is None:
            return refused("the lane log has no lane header; evidence from before lane records never counts")
        lane = header[1].decode()
        if declared is not None and declared != lane:
            return refused("the launcher lane ID differs from the log header")
        prefix, runs, issue, refusal = f"E2E_LEASE lane={lane} ".encode(), {}, None, None
        environments, cleaned, completed, carry = [], set(), 0, b""
        while chunk := stream.readline(4097):
            line, carry = carry + chunk, b""
            if not chunk.endswith(b"\n"):
                # A record may follow unterminated output on the same line; keep its possible start.
                if 0 <= line.find(prefix) < len(line) - LANE_RECORD_BYTES:
                    issue = issue or "malformed lane lease record"
                carry = line[-LANE_RECORD_BYTES:]
                continue
            if (position := line.find(prefix)) < 0:
                continue
            found, record = None, LANE_RECORD.fullmatch(line, position + len(prefix))
            fields = record and LANE_EVENTS.get(record[3]) and LANE_EVENTS[record[3]].fullmatch(record[4])
            event = record and record[3].decode()
            if (not fields or event in ("cleaned", "release") and int(fields.groups()[-1]) > 255
                    or event == "refused" and (fields[1] == b"slot") != (fields[2] is not None)
                    or event == "grant" and fields[1] in (b"android-test", b"runner") and fields[2] != b"1"):
                issue = issue or "malformed lane lease record"
                continue
            run, state = record[1], runs.get(record[1])
            refusal = fields[1].decode() if event == "refused" else None
            if int(record[2]) != int(slot):
                found = f"lease record for slot-{record[2].decode()}, not the lane slot"
            elif event == "request":
                found = "repeated lease request" if state else None
                runs[run] = {"state": "requested"}
            elif event in ("grant", "refused"):
                if not state or state["state"] != "requested":
                    found = f"lease {event} without an open request"
                elif event == "refused":
                    state["state"] = "refused"
                else:
                    runs[run] = {"state": "granted", "staged": set(), "vms": int(fields[2])}
                    environment = (fields[1].decode(), int(fields[2]), fields[3].decode())
                    if fields[4]:
                        environment += (fields[4].decode(), fields[5].decode())
                    environments.append(environment)
            elif not state or state["state"] != "granted":
                found = f"lease {event} outside a held lease"
            elif event in ("work", "cleaned") and int(fields[1]) > state["vms"]:
                found = f"lease {event} for VM{int(fields[1])} outside its {state['vms']}-VM grant"
            elif event == "work":
                vm = int(fields[1])
                found = f"VM{vm} staged again before its guest cleanup" if vm in state["staged"] else None
                state["staged"].add(vm)
            elif event == "cleaned":
                vm, code = int(fields[1]), int(fields[2])
                if code:
                    found = f"guest cleanup of VM{vm} exited {code}"
                elif vm in state["staged"]:
                    state["staged"].discard(vm)
                    cleaned.add(vm)
            elif int(fields[1]):
                found = f"lease release exited {int(fields[1])}"
            elif state["staged"]:
                found = f"staged VM{min(state['staged'])} has no confirmed guest cleanup before release"
            else:
                state["state"] = "released"
                completed += 1
            issue = issue or found
    if prefix in carry:
        issue = issue or "unterminated lane lease record"
    for state in runs.values():
        issue = issue or {"requested": "lease request ended without a grant or typed refusal",
                          "granted": "granted lease has no confirmed release"}.get(state["state"])
    return LaneEvidence(issue, None if issue else refusal, environments, sorted(cleaned), completed)


def lease_issue(evidence):
    """Why the lane's own leases are not complete and clean; None when at least one lease completed
    and every lease ended cleanly. Standalone and operator evidence use this predicate as is."""
    return (evidence.issue or evidence.refusal and f"final lease request was refused for {evidence.refusal}"
            or (None if evidence.completed else "the lane completed no lease"))


def lane_status(result, evidence):
    """The one PASS decision for a result: (status, reason). A slot lane passes from its own records
    and the native exit alone, when lease_issue finds nothing; evidence None is a check without a
    slot, whose own cleanup phases also decide."""
    code = result.get("exit_code")
    clean = (result.get("termination", termination(code)) == "exit"
             and result.get("capture_status", "recorded") == "recorded")
    if evidence is not None and code == 4 and clean and evidence.issue is None and evidence.refusal:
        return "blocked", "capacity_" + evidence.refusal
    issue = lease_issue(evidence) if evidence is not None else next(
        (f"{key} exited {item.get('exit_code')}" for key, item in (result.get("cleanup") or {}).items() if item.get("exit_code") != 0), None)
    if not issue and code == 0 and clean:
        return "passed", None
    return "failed", issue


def result_slot(result):
    actual = result.get("evidence_transfer", {}).get("actual_command") if isinstance(result.get("evidence_transfer"), dict) else None
    if type(result.get("slot")) is int:
        return result["slot"]
    if isinstance(actual, list) and actual[-2:-1] == ["--slot"] and isinstance(actual[-1], str) and re.fullmatch(r"[1-9][0-9]{0,2}", actual[-1]):
        return int(actual[-1])
    return None


def launcher_lane(argv):
    """The lane ID a standalone launcher assigned, or None."""
    values = [value.split("=", 1)[1] for value in argv if isinstance(value, str) and value.startswith("SUBYARD_E2E_LANE=")] if isinstance(argv, list) else []
    return values[0] if len(values) == 1 and LANE_ID.fullmatch(values[0]) else None


def grant_environments(grants):
    environments = []
    for kind, count, fingerprint, *placement in dict.fromkeys(grants):
        item = {"type": kind, "vm_count": count, "base_fingerprint": fingerprint}
        if placement:
            item.update(tier=GRANT_TIERS[kind], image=placement[0], arch=placement[1])
        environments.append(item)
    return environments


def valid_environment(item):
    keys = {"type", "vm_count", "base_fingerprint"}
    if (not isinstance(item, dict) or not keys <= item.keys() or not isinstance(item["type"], str)
        or not re.fullmatch(r"[a-z][a-z0-9-]{0,79}", item["type"])
        or type(item["vm_count"]) is not int or not 1 <= item["vm_count"] <= 100 or not is_sha(item["base_fingerprint"])):
        return False
    if item.keys() == keys:
        return True  # Historical grant.
    return (item.keys() == keys | {"tier", "image", "arch"} and item["type"] in GRANT_TIERS
            and item["tier"] == GRANT_TIERS[item["type"]] and item["image"] in SMOKE_IMAGES.values()
            and item["arch"] in ("amd64", "arm64") and item["vm_count"] in (1, 2)
            and (item["type"] not in ("android-test", "runner") or item["vm_count"] == 1)
            and (item["type"] != "runner" or item["image"] == "ubuntu-24.04"))


def placement_tiers(root, inventory, level):
    if not tiered_catalog(root):
        return {}
    declarations = dict.fromkeys(SMOKE_IMAGES, {}) | check_declarations(root, inventory)
    return {name: resolve_tier(entry, level, name) for name, entry in declarations.items()}


def receipt_tiers(root, receipt):
    return placement_tiers(root, receipt["profiles"], receipt.get("release_level", {}).get("level", "ordinary"))


def placement_issue(name, environments, tier):
    if tier is None:
        return None
    if not isinstance(environments, list) or not environments or any(not valid_environment(item) or "tier" not in item for item in environments):
        return f"{name} lacks complete tier, image and architecture evidence"
    if any(TIERS.index(item["tier"]) < TIERS.index(tier) for item in environments):
        return f"{name} requires at least the {tier} tier"
    if name in SMOKE_IMAGES and any(item["tier"] != "vm" or item["image"] != SMOKE_IMAGES[name] for item in environments):
        return f"{name} requires a VM on {SMOKE_IMAGES[name]}"
    return None


def require_target_placement(tiers, name, environments):
    if issue := placement_issue(name, environments, tiers.get(name)):
        raise ValueError(issue)


def pass_counts(directory, name, result, declared=None, tier=None):
    """Whether a recorded PASS still counts under lane_status: (counts, reason when not, the typed
    grants' environments of a slot lane or None). declared is a retained launcher's lane ID."""
    evidence = None
    if is_live(name):
        try:
            evidence = lane_evidence(Path(directory) / result["log"], result_slot(result), declared)
        except (OSError, ValueError, KeyError, TypeError):
            return False, "lane evidence is unreadable", None
    status, reason = lane_status(result, evidence)
    environments = evidence and grant_environments(evidence.environments)
    if status == "passed" and tier is not None:
        if environments != result.get("environments"):
            raise ValueError(f"{name}: receipt environments differ from its lane log")
        if issue := placement_issue(name, environments, tier):
            return False, issue, environments
    return status == "passed", reason or "lane evidence is not a complete PASS", environments


def downgraded(result, reason):
    return {"status": "failed", "reason": reason, **{key: result[key] for key in
            ("command", "log", "log_sha256", "exit_code", "slot") if key in result}}


def prepare(output, version, prepared=None):
    output.mkdir(parents=True, exist_ok=True)
    if any(output.iterdir()):
        raise ValueError("prepare requires an empty output directory")
    output.chmod(0o700)
    event(output, "prepare-start", version=version)
    identity = json.loads((prepared / "identity.json").read_text()) if prepared else None
    if identity and identity["version"] != version:
        raise ValueError("prepared version mismatch")
    original = identity["source_fingerprint"] if identity else source_fingerprint(ROOT)
    root = output / "source"
    root.mkdir()
    with tempfile.TemporaryDirectory(prefix=".source-", dir=output) as temporary:
        source_archive = Path(temporary) / "source.tar.gz"
        if prepared:
            if digest(prepared / "source.tar.gz") != identity["source_archive_sha256"]:
                raise ValueError("prepared source archive mismatch")
            shutil.copyfile(prepared / "source.tar.gz", source_archive)
        else:
            bundle(ROOT, source_archive)
        with tarfile.open(source_archive, "r:gz") as archive:
            members = archive.getmembers()
            aliases = [member for member in members if member.name == ".claude/skills" and member.issym()]
            if len(aliases) > 1:
                raise ValueError("duplicate shared skill alias")
            for member in members:
                alias = member in aliases and member.linkname == "../.agents/skills"
                if (member.name.startswith("/") or ".." in Path(member.name).parts
                    or not (member.isfile() or member.isdir() or alias)
                    or (aliases and ".claude/skills" in (str(parent) for parent in Path(member.name).parents))):
                    raise ValueError("unsafe source archive member")
            if aliases and not any(member.isdir() and member.name == ".agents/skills"
                                   or member.isfile() and member.name.startswith(".agents/skills/") for member in members):
                raise ValueError("shared skill alias has no canonical directory")
            archive.extractall(root, filter="data")
            for member in members:
                if member.issym():
                    continue
                path = root / member.name
                path.chmod(0o755 if member.isdir() or member.mode & 0o111 else 0o644)
    if source_fingerprint(root) != original or (not prepared and source_fingerprint(ROOT) != original):
        raise ValueError("source changed while freezing the candidate")
    inventory = profile_inventory(root)  # Fail before packaging or allocating any VM.
    external = external_inventory(root)
    release = root / ".subyard-acceptance/release"
    release.mkdir(parents=True)
    receipt = {"schema_version": 1, "version": version, "source_fingerprint": original,
               "profiles": inventory, "external_obligations": external, "checks": {},
               "environment": execution_environment()}
    requirements = core_vm_requirements(root)
    if requirements:
        receipt["requirements"] = requirements
    for name, command in commands(root, version, inventory).items():
        receipt["checks"][name] = {"status": "pending" if command else "not-applicable"}
        if command is None:
            receipt["checks"][name]["reason"] = inventory[name.split(":", 1)[1]]["reason"]
    receipt["checks"]["process-coverage"] = PROCESS_COVERAGE_DIAGNOSTIC.copy()
    if vm_checks_optional(root):
        for name, command in commands(root, version, inventory).items():
            if command and optional_vm_not_run(name, OPTIONAL_VM_NOT_RUN):
                receipt["checks"][name] = OPTIONAL_VM_NOT_RUN.copy()
    if prepared:
        assets = prepared / "assets"
        actual = {path.name: digest(path) for path in assets.iterdir() if path.is_file() and not path.is_symlink()}
        if actual != identity["release_files"] or len(list(assets.iterdir())) != len(actual):
            raise ValueError("prepared release assets mismatch")
        for path in assets.iterdir():
            shutil.copyfile(path, release / path.name)
            binary_names = {f"yard-{version}-linux-amd64", f"yard-{version}-linux-arm64"}
            (release / path.name).chmod(0o755 if path.name in binary_names or path.name.endswith(".sh") else 0o644)
        receipt["preparation"] = identity
        log = output / "package-ci.log"
        with private_file(log) as stream:
            stream.write("Imported exact prepared CI assets: " + identity["candidate_id"] + "\n")
        receipt["checks"]["package"] = {"status": "passed", "exit_code": 0,
            "log": log.name, "log_sha256": digest(log), "command": ["ci-prepared", identity["candidate_id"]]}
        for name, job in (CI_PREPARED_CHECKS.items() if counts_ci_preparation(root) else ()):
            log = output / (name + "-ci.log")
            with private_file(log) as stream:
                stream.write(f"Counted successful preparation job {job} of {identity['candidate_id']} for {name}\n")
            receipt["checks"][name] = {"status": "passed", "exit_code": 0, "log": log.name, "log_sha256": digest(log),
                                       "command": ci_prepared_result(name, identity["candidate_id"]),
                                       "execution": "ci-preparation", "execution_environment": receipt["environment"]}
    else:
        receipt["checks"]["package"] = execute("package", ["bash", "dev/package-engine.sh", "--output-dir", str(release), "--version", version], root, output, clean_environment())
    receipt["checks"]["package"]["execution_environment"] = receipt["environment"]
    save(output, receipt)
    if receipt["checks"]["package"]["status"] != "passed":
        raise ValueError("packaging failed; see the package log recorded in receipt.json")
    arch = {"x86_64": "amd64", "aarch64": "arm64"}.get(platform.machine())
    runtime = release / f"subyard-{version}-linux-{arch}.tar.gz"
    receipt["runtime_file"] = runtime.name
    receipt["runtime_sha256"] = digest(runtime)
    receipt["release_files"] = {path.name: digest(path) for path in sorted(release.iterdir()) if path.is_file()}
    metadata = {key: receipt[key] for key in ("version", "runtime_file", "runtime_sha256")}
    (root / ".subyard-acceptance/candidate.json").write_text(json.dumps(metadata) + "\n")
    transport = output / "candidate-bundle.tar.gz"
    bundle(root, transport, ".subyard-acceptance/candidate.json",
           *(".subyard-acceptance/release/" + name for name in receipt["release_files"]))
    receipt["candidate_bundle_sha256"] = digest(transport)
    transport.chmod(0o600)
    save(output, receipt)
    print(f"PREPARED {output / 'receipt.json'}", flush=True)


def load_bound(output, entries=None, context=None):
    receipt = json.loads((output / "receipt.json").read_text())
    root = output / "source"
    fingerprint = source_fingerprint(root) if entries is None else entries_fingerprint(entries)
    if receipt.get("schema_version") != 1 or fingerprint != receipt["source_fingerprint"]:
        raise ValueError("frozen source fingerprint mismatch")
    if "preparation" in receipt:
        identity = receipt["preparation"]
        if any(identity.get(key) != receipt.get(key) for key in ("version", "source_fingerprint", "release_files")):
            raise ValueError("prepared candidate receipt binding changed")
        if receipt["checks"].get("package", {}).get("command") != ["ci-prepared", identity.get("candidate_id")]:
            raise ValueError("prepared package provenance changed")
    if not isinstance(receipt.get("environment"), dict) or set(receipt["environment"]) != {"system", "machine", "go"}:
        raise ValueError("candidate execution environment is missing")
    if profile_inventory(root) != receipt["profiles"]:
        raise ValueError("profile obligations changed")
    external = external_inventory(root)
    if set(external) != set(receipt["external_obligations"]) or any(
        ("required" in receipt["external_obligations"][name]) != ("required" in item) or
        receipt["external_obligations"][name].get("required", True) is not item.get("required", True) or
        any(receipt["external_obligations"][name].get(key) != value
            for key, value in item.items() if key != "status") for name, item in external.items()):
        raise ValueError("external obligations changed")
    for name, result in receipt["external_obligations"].items():
        if result["status"] == "not-run" and external[name].get("required", True) is False:
            expected = {**external[name], **({"deferral": result["deferral"]} if "deferral" in result else {})}
            if result != expected:
                raise ValueError("optional external not-run result contains execution evidence")
        if "deferral" in result:
            validate_external_deferral(result, deferral_candidate_sha256(receipt))
    required_commands = commands(root, receipt["version"], receipt["profiles"])
    if context is not None:
        context.update(commands=required_commands, external=external, attempts={})
    if set(receipt["checks"]) != set(required_commands) | {"package"}:
        raise ValueError("required check inventory is incomplete")
    if receipt.get("requirements", {}) != core_vm_requirements(root):
        raise ValueError("check requirements changed")
    if receipt["checks"]["process-coverage"]["status"] == "not-applicable" and receipt["checks"]["process-coverage"] != PROCESS_COVERAGE_DIAGNOSTIC:
        raise ValueError("invalid optional process coverage diagnostic")
    if digest(output / "candidate-bundle.tar.gz") != receipt["candidate_bundle_sha256"]:
        raise ValueError("candidate transport checksum mismatch")
    if Path(receipt["runtime_file"]).name != receipt["runtime_file"]:
        raise ValueError("invalid candidate runtime filename")
    metadata = json.loads((root / ".subyard-acceptance/candidate.json").read_text())
    if metadata != {key: receipt[key] for key in ("version", "runtime_file", "runtime_sha256")}:
        raise ValueError("candidate metadata changed")
    release = root / ".subyard-acceptance/release"
    if {path.name: digest(path) for path in sorted(release.iterdir()) if path.is_file()} != receipt["release_files"]:
        raise ValueError("candidate release assets changed")
    tiers = receipt_tiers(root, receipt)
    optional_vms = vm_checks_optional(root)
    validate_optional_vm_history(output, {name for name, result in receipt["checks"].items() if optional_vm_not_run(name, result)})
    for name, result in receipt["checks"].items():
        if result["status"] == "not-run" and (not optional_vms or not required_commands.get(name) or not optional_vm_not_run(name, result)):
            raise ValueError("invalid optional VM not-run result or frozen policy")
        if result.get("execution") == "ci-hosted" and "original_attempt" not in result:
            raise ValueError("CI hosted result lacks original attempt")
        if "original_attempt" in result:
            attempt = original_attempt(output, receipt, name, result)
            if context is not None:
                context["attempts"][name] = attempt
        if result["status"] == "passed":
            log = result.get("log", "")
            if not log or Path(log).name != log or digest(output / log) != result.get("log_sha256"):
                raise ValueError("passing result evidence is missing or changed")
            if result.get("execution") == "ci-preparation":
                if (name not in CI_PREPARED_CHECKS or "preparation" not in receipt or result.get("inherited")
                    or result.get("command") != ci_prepared_result(name, receipt["preparation"].get("candidate_id"))):
                    raise ValueError("CI preparation result provenance changed")
                continue
            if name in required_commands and required_commands[name] is not None and "command" in result:
                if result["command"] != command_identity(required_commands[name], root):
                    raise ValueError("passing command provenance changed")
            if result.get("inherited") and result.get("evidence_transfer", {}).get("schema_version") != 2 and (not re.fullmatch(r"[0-9a-f]{64}", result.get("from_receipt_sha256", ""))
                                            or result.get("from_log_sha256") != result["log_sha256"]):
                raise ValueError("inherited evidence provenance is incomplete")
            declared = None
            if "evidence_transfer" in result:
                files = transfer_artifacts(output, result)
                if result["evidence_transfer"].get("origin") == "standalone":
                    # An intact launcher whose lane ID is absent or differs from the header is rerun.
                    launch = read_transfer_json(output / files["launch"])
                    declared = launcher_lane(launch.get("argv") if isinstance(launch, dict) else None) or ""
            counts, reason, environments = pass_counts(output, name, result, declared, tiers.get(name))
            if not counts:
                # An earlier collector counted this PASS under a weaker rule: rerun it.
                receipt["checks"][name] = downgraded(result, reason)
                if context is not None:
                    context["attempts"].pop(name, None)
                continue
            if environments is not None:
                # Publication reports the environments of the lane's own typed grants.
                result["environments"] = environments
            if "evidence_transfer" in result:
                if not result.get("inherited"):
                    raise ValueError("reviewed transfer must remain inherited coverage")
                validate_transferred_result(output, receipt, name, result, required_commands[name], root)
                continue
            if result.get("inherited"):
                binding = result.get("inherited_from", {})
                if (binding.get("target_source_fingerprint") != receipt["source_fingerprint"]
                    or not re.fullmatch(r"[0-9a-f]{64}", binding.get("source_fingerprint", ""))):
                    raise ValueError("inherited source provenance is incomplete")
                if binding.get("scope") == "exact-source":
                    if binding["source_fingerprint"] != receipt["source_fingerprint"]:
                        raise ValueError("inherited exact source differs")
                elif binding.get("scope") == "other-profile-tests-only" and name.startswith("profile:"):
                    closure = profile_closure(root, receipt["profiles"], name, entries)
                    if binding.get("closure_sha256") != closure:
                        raise ValueError("inherited profile closure changed")
                else:
                    raise ValueError("invalid inherited source scope")
                provenance = binding.get("release_provenance")
                if provenance is not None:
                    revised = isinstance(provenance, dict) and provenance.get("scope") == "generated-at-and-revision"
                    if (not isinstance(provenance, dict) or set(provenance) != {"scope", "files"}
                        or provenance["scope"] not in ("generated-at-only", "generated-at-and-revision")
                        or revised and binding.get("scope") != "other-profile-tests-only"
                        or not isinstance(provenance["files"], dict) or not provenance["files"]):
                        raise ValueError("invalid inherited release provenance scope")
                    for filename, metadata in provenance["files"].items():
                        identity, generated = release_provenance_identity(root, receipt, filename)
                        expected = {"source_sha256", "target_sha256", "source_generated_at", "target_generated_at", "identity_sha256"}
                        expected |= {"source_revision", "target_revision"} if revised else set()
                        if (not isinstance(metadata, dict) or set(metadata) != expected
                            or any(not isinstance(value, str) for value in metadata.values())
                            or not re.fullmatch(r"[0-9a-f]{64}", metadata["source_sha256"])
                            or metadata["source_sha256"] == metadata["target_sha256"]
                            or metadata["target_sha256"] != receipt["release_files"].get(filename)
                            or metadata["target_generated_at"] != generated
                            or not revised and metadata["source_generated_at"] == generated
                            or revised and (metadata["target_revision"] != identity["sourceRevision"]
                                            or not re.fullmatch(r"[0-9a-f]{40}|[0-9a-f]{64}", metadata["source_revision"])
                                            or metadata["source_revision"] == metadata["target_revision"])
                            or metadata["identity_sha256"] != hashlib.sha256(json.dumps(identity, sort_keys=True).encode()).hexdigest()):
                            raise ValueError("inherited release provenance changed")
    if digest(root / ".subyard-acceptance/release" / receipt["runtime_file"]) != receipt["runtime_sha256"]:
        raise ValueError("candidate runtime checksum mismatch")
    return root, receipt


def select_checks(checks, selectors):
    selected = set()
    for selector in selectors:
        children = [name for name in checks if name == selector or name.startswith(selector + "/")]
        if not children:
            raise ValueError("unknown check selection")
        selected.update(children)
    return selected


def is_live(name):
    return name == "p0-release-smoke" or name.startswith(("profile:", "vm:"))


def preflight(output=None, only=(), exclude=(), broker_status=None, external_readiness=None, slots=SLOT_COUNTS, types=(), with_vms=False):
    if len(set(slots)) != len(slots) or any(type(slot) is not int or slot < 1 or slot > 999 for slot in slots):
        raise ValueError("slots must be unique integers from 1 to 999")
    if any(not re.fullmatch(r"[a-z][a-z0-9-]{0,63}", kind) for kind in types):
        raise ValueError("invalid environment type selection")
    if output:
        root, receipt = load_bound(output)
    else:
        root = ROOT
        inventory = profile_inventory(root)
        receipt = {"version": "preflight", "profiles": inventory, "requirements": core_vm_requirements(root),
                   "external_obligations": external_inventory(root),
                   "checks": {name: {"status": "pending" if command else "not-applicable"}
                              for name, command in commands(root, "preflight", inventory).items()}}
        receipt["checks"]["package"] = {"status": "pending"}
        receipt["checks"]["process-coverage"] = PROCESS_COVERAGE_DIAGNOSTIC.copy()
        if vm_checks_optional(root):
            for name, command in commands(root, "preflight", inventory).items():
                if command and optional_vm_not_run(name, OPTIONAL_VM_NOT_RUN):
                    receipt["checks"][name] = OPTIONAL_VM_NOT_RUN.copy()
    checks = receipt["checks"]
    all_physical = with_vms or tiered_catalog(root)
    selected = select_checks(checks, only) if only else {name for name in checks if all_physical or not is_live(name)}
    selected |= selected_requirements(receipt, selected)
    excluded = select_checks(checks, exclude)
    for smoke in SMOKE_IMAGES:
        if smoke in excluded:
            raise ValueError(f"{smoke} is required and cannot be excluded")
    required = with_requirements(receipt, selected)
    readiness = {}
    if external_readiness:
        if external_readiness.stat().st_size > 1024 * 1024:
            raise ValueError("external readiness declaration is too large")
        readiness = json.loads(external_readiness.read_text())
        if (not isinstance(readiness, dict) or set(readiness) - set(receipt["external_obligations"])
            or any(value not in ("available", "unavailable", "unknown") for value in readiness.values())):
            raise ValueError("invalid external readiness declaration")
    declarations = check_declarations(root, receipt["profiles"])
    report = {"schema_version": 1, "candidate": "frozen" if output else "worktree", "superseded": bool(receipt.get("superseded")),
              "checks": [{"id": name, "status": entry["status"], "required": entry["status"] != "not-applicable" and (name in required or not optional_vm_not_run(name, entry)),
                          "selected": name in selected and name not in excluded,
                          "excluded": name in excluded, "physical": is_live(name),
                          **({"tier": resolve_tier(declarations.get(name, {}), receipt.get("release_level", {}).get("level", "ordinary"), name)} if is_live(name) else {})}
                         for name, entry in checks.items()],
              "pending": [name for name, entry in checks.items() if entry["status"] not in ("passed", "not-applicable")],
              "external_prerequisites": [{"id": name, "status": entry["status"], "required": entry.get("required", True),
                                          "required_inputs": entry["required_inputs"],
                                          "readiness": readiness.get(name, "unknown")}
                                         for name, entry in receipt["external_obligations"].items()],
              "architecture_responsibility": {"local": platform.machine(),
                                               "arm64": "GitHub CI native build and runtime smoke; separate from local physical acceptance"},
              "local_tools": {tool: shutil.which(tool) is not None for tool in
                              ("bash", "python3", "go", "make", "rg", "shellcheck", "git", "jq", "tar", "gzip", "sha256sum", "systemd-analyze", "script")},
              "physical_prerequisites": ["available managed test environment; fresh leases per attempt"],
              "broker": public_broker_status(broker_status)}
    broker = report["broker"]
    observed_slots = {int(slot["id"].split("-")[1]): slot for slot in broker.get("slots", [])}
    selected_slots = [observed_slots.get(slot, {"id": f"slot-{slot}", "state": "unknown"}) for slot in slots]
    headroom = broker.get("headroom", {})
    physical = any(check["physical"] and check["selected"] and check["status"] not in ("passed", "not-applicable")
                   for check in report["checks"])
    shortages = []
    if physical:
        shortages = [slot["id"] + ": " + slot["state"] for slot in selected_slots
                     if slot["state"] not in ("available", "unknown")]
        shortages += [kind + " headroom exhausted" for kind in ("memory", "disk") if headroom.get(kind + "_bytes") == 0]
    report["capacity_summary"] = {
        "selected_slots": selected_slots, "selected_types": list(dict.fromkeys(types)),
        "headroom_bytes": {kind: headroom.get(kind + "_bytes") for kind in ("memory", "disk")},
        "observed_at": broker.get("observed_at"), "age_seconds": broker.get("age_seconds"),
        "freshness": broker.get("freshness", "unknown"),
        "planning": "insufficient" if shortages else "unknown" if physical else "not-required",
        "shortages": shortages,
        "prerequisites": {"physical": report["physical_prerequisites"] if physical else [],
                          "missing_local_tools": [tool for tool, available in report["local_tools"].items() if not available],
                          "external": report["external_prerequisites"]},
        "authority": "planning snapshot only; request requirements and current native broker admission remain authoritative",
        "continuation": "after capacity changes, run --output DIR --only CHECK on the same frozen candidate; passed checks are retained",
    }
    summary = report["capacity_summary"]
    slot_text = ",".join(slot["id"] + ":" + slot["state"] + "/" + slot.get("type", "unknown") for slot in selected_slots) or "unknown"
    missing_tools = ",".join(summary["prerequisites"]["missing_local_tools"]) or "none"
    physical_prerequisites = "managed-environment" if summary["prerequisites"]["physical"] else "none"
    external_unknown = sum(item["readiness"] != "available" for item in report["external_prerequisites"])
    numeric = {key: value if value is not None else "unknown"
               for key, value in {**summary["headroom_bytes"], "age": summary["age_seconds"]}.items()}
    print(f"CAPACITY slots={slot_text} types={','.join(summary['selected_types']) or 'unknown'} "
          f"memory_headroom_bytes={numeric['memory']} disk_headroom_bytes={numeric['disk']} "
          f"observed_at={summary['observed_at'] or 'unknown'} age_seconds={numeric['age']} planning={summary['planning']} "
          f"prerequisites={physical_prerequisites} missing_local_tools={missing_tools} external_not_ready={external_unknown}",
          file=sys.stderr, flush=True)
    print(json.dumps(report, indent=2, sort_keys=True))
    return report


def public_broker_status(path):
    if not path:
        return {"status": "unavailable", "reason": "no supplied public status; no authentication attempted"}
    try:
        if path.stat().st_size > 1024 * 1024:
            raise ValueError("status too large")
        value = json.loads(path.read_text())
        if value.get("schema_version") != 1 or value.get("status") != "ok":
            raise ValueError("invalid status")
        slots = value.get("pool", {}).get("slots", [])
        result = {"status": "observed", "observed_at": None, "age_seconds": None,
                  "freshness": "unknown; supplied file snapshot", "slots": []}
        observed_at = value.get("observed_at")
        if isinstance(observed_at, str) and re.fullmatch(r"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]{1,9})?(?:Z|[+-][0-9]{2}:[0-9]{2})", observed_at):
            try:
                observed = datetime.fromisoformat(observed_at.replace("Z", "+00:00")).astimezone(timezone.utc)
                age = (datetime.now(timezone.utc) - observed).total_seconds()
                result["observed_at"] = observed.isoformat()
                if age >= 0:
                    result.update(age_seconds=int(age), freshness="supplied file snapshot; age is not an admission guarantee")
                else:
                    result["freshness"] = "unknown; observation timestamp is in the future"
            except (ValueError, OverflowError):
                pass
        states = {"available", "unavailable", "held", "provisioning", "draining", "quarantined"}
        for slot in slots[:999]:
            identifier = slot.get("slot_id", "")
            if re.fullmatch(r"slot-[0-9]{1,3}", identifier) and slot.get("state") in states:
                public_slot = {"id": identifier, "state": slot["state"]}
                kind = (slot.get("environment") or {}).get("type")
                if kind in ("subyard-pair", "android-test", "system-container"):
                    public_slot["type"] = kind
                result["slots"].append(public_slot)
        resources = value.get("resources", {})
        for kind, keys in (("memory", ("available_bytes", "cgroup_limit_bytes", "cgroup_current_bytes")),
                           ("storage", ("physical_total_bytes", "physical_used_bytes", "physical_free_bytes", "budget_used_bytes"))):
            result[kind] = {key: amount for key, amount in resources.get(kind, {}).items()
                            if key in keys and type(amount) is int and 0 <= amount < 2**64}
        def amount(mapping, key):
            number = mapping.get(key)
            return number if type(number) is int and 0 <= number < 2**64 else None
        budgets = resources.get("budgets", {})
        reservations = resources.get("slots")
        builder = resources.get("builder") or {}
        def growth(kind):
            if not isinstance(reservations, list) or len(reservations) > 999:
                return None
            parts = [amount(slot, "remaining_" + kind + "_growth_bytes") for slot in reservations]
            parts.append(amount(builder, "reserved_memory_bytes" if kind == "memory" else "reserved_disk_peak_bytes") if builder else 0)
            return None if None in parts else sum(parts)
        memory_parts = [amount(resources.get("memory", {}), "available_bytes"),
                        amount(budgets, "memory_reserve_bytes"), growth("memory")]
        disk_parts = [amount(resources.get("storage", {}), "physical_free_bytes"),
                      amount(budgets, "disk_reserve_bytes"), growth("disk")]
        memory_headroom = max(0, memory_parts[0] - sum(memory_parts[1:])) if None not in memory_parts else None
        disk_headroom = max(0, disk_parts[0] - sum(disk_parts[1:])) if None not in disk_parts else None
        quota = amount(budgets, "disk_bytes")
        used = amount(resources.get("storage", {}), "budget_used_bytes")
        if quota is None or (quota and (used is None or disk_parts[2] is None)):
            disk_headroom = None
        elif quota and disk_headroom is not None:
            disk_headroom = min(disk_headroom, max(0, quota - used - disk_parts[2]))
        if "legacy_reservation_unknown" in resources.get("errors", []):
            memory_headroom = disk_headroom = None
        result["headroom"] = {"memory_bytes": memory_headroom, "disk_bytes": disk_headroom,
                              "evidence": "public snapshot only; native broker admission is final"}
        return result
    except (OSError, ValueError, TypeError, AttributeError):
        return {"status": "unavailable", "reason": "invalid or unreadable public status"}


def duration_estimates(receipt, previous):
    # Advisory ordering only: never discover orphaned attempts or import their evidence.
    history = [receipt]
    for output in previous:
        try:
            history.append(json.loads((output / "receipt.json").read_text()))
        except (OSError, ValueError):
            continue
    durations = {}
    for candidate in history:
        checks = candidate.get("checks", {}) if isinstance(candidate, dict) else {}
        if not isinstance(checks, dict):
            continue
        for name, result in checks.items():
            if not isinstance(result, dict):
                continue
            duration = result.get("duration_seconds")
            if (result.get("status") == "passed" and type(duration) in (int, float)
                and math.isfinite(duration) and duration >= 0):
                durations.setdefault(name, duration)
    return durations


def print_acceptance_summary(output, receipt):
    required = required_vm_checks(receipt["checks"], receipt.get("requirements", {}))
    optional_vms = [name for name, item in receipt["checks"].items() if optional_vm_unrequired(name, item, required)]
    if optional_vms:
        print("ACCEPTANCE vm_optional_not_run=" + ",".join(optional_vms) + " status=not-run", flush=True)
    for name, owner in required.items():
        status = receipt["checks"].get(name, {}).get("status", "missing")
        if status != "passed":
            print(f"ACCEPTANCE vm_required={name} status={status} reason=required-by-{owner}", flush=True)
    optional = [name for name, item in receipt["external_obligations"].items() if optional_external_not_run(item)]
    if optional:
        print("ACCEPTANCE external_optional_not_run=" + ",".join(optional) + " status=not-run", flush=True)
    print(f"ACCEPTANCE reproducible={receipt['reproducible_result']} overall={receipt['result']} receipt={output / 'receipt.json'}", flush=True)


def broker_slots(env):
    if hosted_runner():
        # A runner-tier hosted job has no broker; its single slot is the job's own runner.
        return {1: "available"}
    try:
        response = subprocess.check_output(
            # Broker status includes a resource probe bounded at three seconds.
            ["timeout", "--kill-after=1", str(SLOT_POLL_SECONDS - 1), "bash", "dev/agent-e2e.sh", "--status", "--json"],
            cwd=ROOT, env=env, stdin=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        value = json.loads(response)
        if value["schema_version"] == 1 and value["status"] == "ok":
            pool = value["pool"]
            if not isinstance(pool, dict):
                return {}
            closed = pool.get("admission_closed") is True
            return {int(slot["slot_id"][5:]): "admission-closed" if closed else slot["state"]
                    for slot in pool["slots"]
                    if re.fullmatch(r"slot-[0-9]{1,3}", slot["slot_id"]) and (closed or slot["state"] in SLOT_STATES)}
    except (OSError, subprocess.SubprocessError, ValueError, KeyError, TypeError):
        pass
    return {}


def dispatch_live(live, slots, env, attempt, *, recovery_wait_seconds=None, requests=None, retryable=None):
    if not live:
        return
    pending = deque(live)
    active = {}
    retries = deque()
    retrying = False
    error = None
    deadline = None
    if recovery_wait_seconds is None:
        duration = re.fullmatch(r"([0-9]{1,6})([sm])", env["SUBYARD_E2E_CAPACITY_WAIT"])
        recovery_wait_seconds = int(duration[1]) * (60 if duration[2] == "m" else 1) if duration else 0

    def answer():
        # A retried lane goes first in the current pass; the normal path then picks its slot.
        for name, reply in requests.take() if requests else ():
            slot = next((slot for item, slot in active.values() if item == name), None)
            reason = ("the collector is stopping" if STOP.is_set() else "a result could not be recorded" if error is not None
                      else "not selected by the running collector; retry after it finishes"
                      " (hosted checks: wait or use retry-hosted)" if name not in live
                      else f"running on slot-{slot}" if slot else "already queued" if name in pending or name in retries
                      else retryable(name))
            if reason is None:
                (retries if retrying else pending).appendleft(name)
                print(f"RETRY {name}: queued by a live request", flush=True)
            reply.set_result(reason)

    with ThreadPoolExecutor(max_workers=len(slots)) as pool:
        while pending or active or retries:
            for future in tuple(active):
                if not future.done():
                    continue
                name, _ = active.pop(future)
                try:
                    result = future.result()
                except Exception as exc:
                    # Finish the first pass before surfacing the recording error.
                    if error is None:
                        error = exc
                    continue
                if result is None:
                    continue
                capacity_blocked = (result["status"] == "blocked" and result.get("exit_code") == 4
                                    and result.get("termination") == "exit"
                                    and result.get("reason") in ("capacity_memory", "capacity_disk", "capacity_slot"))
                if capacity_blocked and not retrying:
                    retries.append(name)

            answer()
            poll = SLOT_POLL_SECONDS if requests else None
            if STOP.is_set():
                if not active:
                    break
                wait(active, timeout=poll, return_when=FIRST_COMPLETED)
                continue
            # Match the first-pass drain on master. Once retries are eligible,
            # they can use any available slot while other retries run.
            if not retrying and not pending and not active:
                if error is not None:
                    break
                retrying = True
            ready = retries if retrying else pending
            if not active and not ready:
                break
            if active:
                deadline = None
            busy = {slot for _, slot in active.values()}
            free = [slot for slot in slots if slot not in busy]
            if ready and free and (deadline is None or time.monotonic() < deadline):
                # Select at most one slot from each snapshot. Broker admission
                # still decides whether the controller can acquire the lease.
                observed = broker_slots(env)
                if STOP.is_set():
                    continue
                if deadline is None or time.monotonic() < deadline:
                    slot = next((slot for slot in free if observed.get(slot) == "available"), None)
                    if slot is not None:
                        name = ready.popleft()
                        active[pool.submit(attempt, name, slot)] = (name, slot)
                        deadline = None
                        continue
            if active:
                timeout = SLOT_POLL_SECONDS if ready and free else poll
                wait(active, timeout=timeout, return_when=FIRST_COMPLETED)
            else:
                now = time.monotonic()
                if deadline is None:
                    deadline = now + recovery_wait_seconds
                if now >= deadline:
                    print("INCOMPLETE: no selected slot returned within the capacity wait", flush=True)
                    break
                STOP.wait(min(deadline - now, SLOT_POLL_SECONDS))
    if error is not None:
        raise error


def run_checks(output, slots, only, rerun, first=(), exclude=(), with_vms=False, previous=()):
    slots = slots or SLOT_COUNTS
    root, receipt = load_bound(output)
    if receipt.get("superseded"):
        raise ValueError("candidate was explicitly superseded; prepare a new candidate")
    measured_environment = execution_environment()
    if measured_environment != receipt.get("environment", measured_environment):
        raise ValueError("execution environment changed since candidate preparation")
    checks = commands(root, receipt["version"], receipt["profiles"])
    tiers = receipt_tiers(root, receipt)
    selected = select_checks(checks, only) if only else {name for name in checks if with_vms or tiers or not is_live(name)}
    prioritized = select_checks(checks, first)
    selected |= prioritized
    # A selected check also runs what it requires, such as vm:p0-full its split checks; a
    # required check that already passed is not rerun, and an excluded one stays not run.
    dependencies = selected_requirements(receipt, selected)
    selected |= dependencies
    requested = with_requirements(receipt, selected)
    excluded = select_checks(checks, exclude)
    for smoke in SMOKE_IMAGES:
        if smoke in excluded:
            raise ValueError(f"{smoke} is required and cannot be excluded")
    selected -= excluded
    # Full runs select every preflight. Targeted lanes retain their exact selection
    # for hosted receipt consumers and run their own owning prerequisites.
    preflights = sorted(name for name in checks if name.startswith("profile-preflight:"))
    if not only and any(is_live(name) and checks[name] and (rerun or receipt["checks"][name]["status"] != "passed") for name in selected):
        if excluded.intersection(preflights):
            raise ValueError("profile preflights are required before live checks and cannot be excluded")
    priority_order = [name for selector in first for name in checks
                      if name in prioritized and (name == selector or name.startswith(selector + "/"))]
    order = list(dict.fromkeys([*priority_order, *checks]))
    env = clean_environment()
    capacity_wait = env.pop("SUBYARD_E2E_CAPACITY_WAIT", LIVE_CAPACITY_WAIT)
    pending = [name for name in order if checks[name] and name in selected
               and (name != "process-coverage" or receipt["checks"][name] != PROCESS_COVERAGE_DIAGNOSTIC or only or name in prioritized)
               and ((rerun and name not in dependencies) or receipt["checks"][name]["status"] != "passed")]
    live = [name for name in pending if is_live(name)]
    durations = duration_estimates(receipt, previous)
    live.sort(key=lambda name: (name not in prioritized, 0 if name in prioritized else -durations.get(name, 0)))
    try:
        invocation = Invocation(output, receipt, selected, pending, excluded, requested)
    except OSError:
        print("release-acceptance: invocation capture failed before dispatch", file=sys.stderr)
        raise
    failure_reason = "not-dispatched"
    lock = threading.Lock()
    try:
        receipt["operator_exclusions"] = sorted(excluded)
        for name in requested:
            if optional_vm_not_run(name, receipt["checks"][name]):
                receipt["checks"][name] = {"status": "pending"}
        save(output, receipt)
        event(output, "run-start", invocation_id=invocation.id, checks=pending, slots=slots, exclusions=sorted(excluded))
        for name in invocation.reused:
            origin = "inherited" if receipt["checks"][name].get("inherited") else "direct"
            print(f"REUSE {name} {origin}: validated command, inputs, environment and complete PASS", flush=True)
            event(output, "check-reuse", invocation_id=invocation.id, check=name,
                  origin=origin, reason="validated-applicable-pass")

        def attempt(name, slot=None):
            # Register only immediately before execute: a stopped queue retains no old PASS.
            with lock:
                if STOP.is_set():
                    return None
                invocation.start(name)
            if STOP.is_set():
                with lock:
                    invocation.cancel_start(name)
                return None
            with lock:
                receipt["checks"][name] = {"status": "running", "command": command_identity(checks[name], root)}
                save(output, receipt)  # Invalidate a previous PASS before any child can start.
            check_env = dict(env, SUBYARD_E2E_LOCAL_EVIDENCE=str(output)) if name in preflights else env
            required_tier = tiers.get(name) if slot else None
            if required_tier:
                check_env = dict(check_env, SUBYARD_E2E_TIER=local_lease_tier(required_tier))
            result = execute(name, checks[name], root, output, check_env, slot) if slot else execute(name, checks[name], root, output, check_env)
            if required_tier and result["status"] == "passed":
                issue = placement_issue(name, result.get("environments"), required_tier)
                if issue:
                    result.update(status="failed", reason=issue)
            result["execution_environment"] = measured_environment
            result["original_attempt"] = completed_attempt(output, root, receipt, name, result)
            return result

        for name in [item for item in pending if item not in live and item not in preflights]:
            if STOP.is_set():
                break
            result = attempt(name)
            if result is None:
                break
            receipt["checks"][name] = result
            invocation.record(name, result)
            save(output, receipt)
            invocation.write()
            if result["status"] != "passed":
                failure_reason = "local-check-stop"
                break
        local_names = [name for name in checks if not is_live(name) and name not in preflights] + (["package"] if "package" in receipt["checks"] else [])
        unready_local = [name for name in local_names if receipt["checks"][name]["status"] != "passed"
                         and not (name == "process-coverage" and receipt["checks"][name] == PROCESS_COVERAGE_DIAGNOSTIC)]
        local_ready = not unready_local
        if local_ready:
            # Keep collecting independent refusals in profile-name order.
            for name in preflights:
                if name not in pending or STOP.is_set():
                    continue
                result = attempt(name)
                if result is None:
                    break
                receipt["checks"][name] = result
                invocation.record(name, result)
                save(output, receipt)
                invocation.write()
        # A targeted hosted fallback must honor results recorded by the first pass.
        # Fresh targeted jobs may leave unselected preflights pending.
        stopped = [name for name in preflights
                   if (local_ready and name in selected and receipt["checks"][name]["status"] != "passed")
                   or (live and receipt["checks"][name]["status"] in ("failed", "blocked", "interrupted", "incomplete", "running"))]
        if stopped:
            for label, states in (("refused", ("failed", "blocked")), ("interrupted", ("interrupted",)),
                                  ("incomplete", ("incomplete", "running")), ("not run", ("pending",))):
                names = [name for name in stopped if receipt["checks"][name]["status"] in states]
                if names:
                    print(f"INCOMPLETE: profile preflights {label}: " + ", ".join(names), flush=True)
        waiting_local = not local_ready and (live or (only and failure_reason != "local-check-stop"
                                                     and any(name in pending for name in preflights)))
        if waiting_local:
            waiting = "live checks" if live else "profile preflights"
            print(f"INCOMPLETE: {waiting} await successful local gates", flush=True)
        if stopped or waiting_local:
            invocation.finish("interrupted" if STOP.is_set() else "finished",
                              "profile-preflight-stop" if stopped else "prerequisite-stop")
            print_acceptance_summary(output, receipt)
            return 1
        if (not local_ready and failure_reason == "not-dispatched" and not STOP.is_set()
                and any(name in pending for name in preflights)):
            # For example, an excluded local gate: name it instead of leaving preflights silently not run.
            print("INCOMPLETE: profile preflights await successful local gates; not passed: " + ", ".join(unready_local), flush=True)
            failure_reason = "prerequisite-stop"
        # Only live checks wait for broker memory, disk or slots instead of draining the queue on a
        # transient refusal; a refusal that outlasts this bound still blocks visibly.
        env["SUBYARD_E2E_CAPACITY_WAIT"] = capacity_wait
        # Physical controllers consume the frozen transport; local tests keep normal bundling.
        env.update(SUBYARD_E2E_CANDIDATE_BUNDLE=str(output / "candidate-bundle.tar.gz"),
                   SUBYARD_E2E_CANDIDATE_SHA256=receipt["candidate_bundle_sha256"],
                   SUBYARD_E2E_LOCAL_EVIDENCE=str(output),
                   SUBYARD_E2E_CONTROLLER_WORKSPACE=str(ROOT))
        def collect(name, slot):
            result = attempt(name, slot)
            if result is not None:
                with lock:
                    receipt["checks"][name] = result
                    invocation.record(name, result)
                    save(output, receipt)
                    invocation.write()
            return result

        requests = RetryRequests()

        def retryable(name):
            with lock:
                status = receipt["checks"][name]["status"]
            return None if status in RETRYABLE else f"status is {status}" + (
                "; force it with run --only CHECK --rerun after this collector finishes" if status == "passed" else "")

        def retry(request):
            reason = requests.submit(request.get("check")).result()
            return (True, f"accepted: {request['check']} queued") if reason is None else (False, "refused: " + reason)

        CONTROL["retry"] = retry
        try:
            dispatch_live(live, slots, env, collect, requests=requests, retryable=retryable)
        finally:
            CONTROL.pop("retry", None)
            for _, reply in requests.take(close=True):
                reply.set_result("no live dispatch in progress")
        if source_fingerprint(root) != receipt["source_fingerprint"]:
            receipt["checks"]["verify"]["status"] = "failed"
            receipt["error"] = "source changed during acceptance"
            if "verify" in invocation.outcomes:
                invocation.record("verify", receipt["checks"]["verify"])
        save(output, receipt)
        invocation.finish("interrupted" if STOP.is_set() else "finished",
                          "interrupted-before-dispatch" if STOP.is_set() else failure_reason)
        print_acceptance_summary(output, receipt)
        return 0 if receipt["result"] == "passed" and not STOP.is_set() else 1
    except Exception:
        # Keep the current identity even when capture fails; never fall back to another run.
        try:
            invocation.finish("error", "collector-error", "failed")
        except Exception:
            print(f"release-acceptance: invocation capture failed id={invocation.id} result={invocation.path}", file=sys.stderr)
        raise


def source_entries(root):
    entries = {}
    paths = subprocess.check_output(["bash", "tests/helpers/source-files.sh", ".", "--include-client-aliases"], cwd=root, stderr=subprocess.DEVNULL)
    for raw in filter(None, paths.split(b"\0")):
        name = os.fsdecode(raw)
        if name.startswith(".subyard-acceptance/"):
            continue
        path = root / name
        if not path.exists() and not path.is_symlink():
            continue
        entries[name] = ["executable" if path.lstat().st_mode & 0o111 else "regular",
                         "link:" + os.readlink(path) if path.is_symlink() else digest(path)]
    return entries


# These exact-key wire objects are shared with the publication validator. Hashes bind
# the exact canonical bytes, without a newline, including all measured nulls.
ATTEMPT_FIELDS = ("status", "exit_code", "termination", "signal", "duration_seconds",
    "log_sha256", "execution_environment", "environments", "environment_evidence",
    "slot", "cleanup", "cleanup_status", "capture_status", "last_completed_phase",
    "phase_budgets", "failure_class", "reason")


def evidence_bytes(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":")).encode()


def evidence_hash(value):
    return hashlib.sha256(evidence_bytes(value)).hexdigest()


def is_sha(value):
    return isinstance(value, str) and re.fullmatch(r"[0-9a-f]{64}", value) is not None


def public_text(value, limit):
    return isinstance(value, str) and bool(value.strip()) and len(value) <= limit and not any(ord(c) < 32 for c in value)


def validate_candidate_identity(candidate):
    if (not isinstance(candidate, dict) or set(candidate) != {"version", "source_fingerprint", "runtime_file",
        "runtime_sha256", "candidate_bundle_sha256", "release_files", "candidate_sha256"}
        or not isinstance(candidate["version"], str) or not candidate["version"]
        or not isinstance(candidate["runtime_file"], str) or Path(candidate["runtime_file"]).name != candidate["runtime_file"]
        or any(not is_sha(candidate[key]) for key in ("source_fingerprint", "runtime_sha256", "candidate_bundle_sha256", "candidate_sha256"))
        or not isinstance(candidate["release_files"], dict) or not candidate["release_files"]
        or any(not isinstance(key, str) or not key or Path(key).name != key or not is_sha(value)
               for key, value in candidate["release_files"].items())
        or candidate["release_files"].get(candidate["runtime_file"]) != candidate["runtime_sha256"]):
        raise ValueError("invalid immutable candidate identity")


def entries_fingerprint(entries):
    fingerprint = hashlib.sha256()
    for name, item in sorted(entries.items(), key=lambda entry: os.fsencode(entry[0])):
        fingerprint.update(os.fsencode(name) + b"\0" + (b"755\0" if item[0] == "executable" else b"644\0"))
        fingerprint.update(b"link\0" + os.fsencode(item[1][5:]) if item[1].startswith("link:") else bytes.fromhex(item[1]))
    return fingerprint.hexdigest()


def validate_manifest(manifest):
    if (not isinstance(manifest, dict) or set(manifest) != {"schema_version", "candidate", "source_entries", "environment"}
        or type(manifest["schema_version"]) is not int or manifest["schema_version"] != 1):
        raise ValueError("invalid candidate manifest")
    validate_candidate_identity(manifest["candidate"])
    environment = manifest["environment"]
    if (not isinstance(environment, dict) or set(environment) != {"system", "machine", "go"}
        or any(not isinstance(value, str) or not value or len(value) > 256 or any(ord(c) < 32 for c in value)
               for value in environment.values())):
        raise ValueError("invalid manifest environment")
    entries = manifest["source_entries"]
    if not isinstance(entries, dict) or not entries:
        raise ValueError("missing manifest source inventory")
    for name, item in entries.items():
        if (not isinstance(name, str) or not name or name.startswith("/") or ".." in Path(name).parts
            or name.startswith(".subyard-acceptance/") or not isinstance(item, list) or len(item) != 2
            or item[0] not in ("regular", "executable") or not isinstance(item[1], str)
            or not (is_sha(item[1]) or item[1].startswith("link:"))):
            raise ValueError("invalid manifest source entry")
    if entries_fingerprint(entries) != manifest["candidate"]["source_fingerprint"]:
        raise ValueError("manifest source inventory fingerprint mismatch")


def validate_attempt(record, manifest, name, command, log_sha256=None):
    validate_manifest(manifest)
    if (not isinstance(record, dict) or set(record) != {"schema_version", "id", "manifest_sha256", "check", "command", "result"}
        or type(record["schema_version"]) is not int or record["schema_version"] != 1
        or not isinstance(record["id"], str) or not re.fullmatch(r"[0-9a-f]{32}", record["id"])
        or record["manifest_sha256"] != evidence_hash(manifest) or record["check"] != name or record["command"] != command
        or not isinstance(command, list) or not command or any(not isinstance(value, str) or not value for value in command)):
        raise ValueError("invalid original attempt binding")
    facts = record["result"]
    if (not isinstance(facts, dict) or set(facts) != set(ATTEMPT_FIELDS)
        or facts["status"] not in ("passed", "failed", "interrupted", "blocked")
        or facts["exit_code"] is not None and type(facts["exit_code"]) is not int
        or facts["termination"] not in (None, "exit", "signal", "timeout", "unknown")
        or facts["log_sha256"] is not None and not is_sha(facts["log_sha256"])
        or log_sha256 is not None and facts["log_sha256"] != log_sha256
        or facts["duration_seconds"] is not None and (type(facts["duration_seconds"]) not in (int, float)
            or not math.isfinite(facts["duration_seconds"]) or facts["duration_seconds"] < 0)
        or facts["slot"] is not None and (type(facts["slot"]) is not int or not 1 <= facts["slot"] <= 999)
        or facts["signal"] is not None and (type(facts["signal"]) is not int or facts["signal"] <= 0)
        or facts["execution_environment"] is not None and facts["execution_environment"] != manifest["environment"]
        or not isinstance(facts["environments"], list)):
        raise ValueError("invalid completed attempt result")
    for item in facts["environments"]:
        if not valid_environment(item):
            raise ValueError("invalid attempt physical environment")
    for key, allowed in (("capture_status", (None, "recorded", "failed")),
                         ("environment_evidence", (None, "recorded", "unknown")),
                         ("cleanup_status", (None, "recorded", "unknown", "drained", "unconfirmed")),
                         ("failure_class", (None, "product", "fixture", "environment", "timeout", "unknown"))):
        if facts[key] not in allowed:
            raise ValueError("invalid attempt capture or cleanup state")
    for key in ("reason", "last_completed_phase"):
        if facts[key] is not None and (not isinstance(facts[key], str) or len(facts[key]) > 256
            or any(ord(c) < 32 for c in facts[key])):
            raise ValueError("invalid attempt diagnostic")
    for key, fields in (("cleanup", {"exit_code", "duration_seconds"}), ("phase_budgets", {"budget_seconds", "grace_seconds"})):
        values = facts[key]
        if values is None:
            continue
        if not isinstance(values, dict):
            raise ValueError("invalid attempt phase measurements")
        for phase, item in values.items():
            if (not isinstance(phase, str) or not re.fullmatch(r"[a-zA-Z0-9_./-]{1,100}", phase)
                or not isinstance(item, dict) or set(item) != fields
                or any(type(value) is not int or value < 0 for value in item.values())
                or "exit_code" in item and item["exit_code"] > 255):
                raise ValueError("invalid attempt phase measurement")
    if facts["status"] == "passed" and (facts["exit_code"] != 0 or facts["capture_status"] != "recorded"
        or facts["termination"] != "exit" or not is_sha(facts["log_sha256"])
        or facts["execution_environment"] is None or facts["duration_seconds"] is None
        or not is_live(name) and facts["cleanup"] and any(item["exit_code"] != 0 for item in facts["cleanup"].values())):
        raise ValueError("invalid or incomplete original attempt PASS")


def immutable_json(path, value):
    path.parent.mkdir(mode=0o700, exist_ok=True)
    path.parent.chmod(0o700)
    sync_directory(path.parent.parent)
    data = evidence_bytes(value)
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(fd, "wb") as stream:
        os.fchmod(stream.fileno(), 0o600)
        stream.write(data)
        stream.flush()
        os.fsync(stream.fileno())
    sync_directory(path.parent)
    return hashlib.sha256(data).hexdigest()


def persist_manifest(path, manifest):
    # Concurrent physical completions share the same content-addressed manifest.
    with MANIFEST_LOCK:
        if path.exists():
            if digest(path) != evidence_hash(manifest):
                raise ValueError("candidate manifest changed")
        else:
            immutable_json(path, manifest)


def completed_attempt(output, root, receipt, name, result):
    manifest = candidate_manifest(root, receipt)
    manifest_sha = evidence_hash(manifest)
    manifest_path = output / "manifests" / (manifest_sha + ".json")
    persist_manifest(manifest_path, manifest)
    if result.get("log_sha256") is not None:
        log = result.get("log")
        if not isinstance(log, str) or Path(log).name != log or digest(output / log) != result["log_sha256"]:
            raise ValueError("completed attempt log changed")
        with (output / log).open("rb") as stream:
            os.fsync(stream.fileno())
    record = {"schema_version": 1, "id": uuid.uuid4().hex, "manifest_sha256": manifest_sha,
              "check": name, "command": result["command"],
              "result": {key: result.get(key, [] if key == "environments" else None) for key in ATTEMPT_FIELDS}}
    validate_attempt(record, manifest, name, result["command"])
    sha = immutable_json(output / "attempts" / (record["id"] + ".json"), record)
    return {"id": record["id"], "sha256": sha}


def original_attempt(output, receipt, name, result):
    reference = result.get("original_attempt")
    if (not isinstance(reference, dict) or set(reference) != {"id", "sha256"}
        or not isinstance(reference["id"], str) or not re.fullmatch(r"[0-9a-f]{32}", reference["id"])
        or not is_sha(reference["sha256"])):
        raise ValueError("invalid original attempt reference")
    path = output / "attempts" / (reference["id"] + ".json")
    if digest(path) != reference["sha256"]:
        raise ValueError("original attempt record changed")
    record = read_transfer_json(path)
    if not isinstance(record, dict) or not is_sha(record.get("manifest_sha256")):
        raise ValueError("invalid attempt manifest reference")
    manifest_path = output / "manifests" / (record["manifest_sha256"] + ".json")
    if digest(manifest_path) != record["manifest_sha256"]:
        raise ValueError("original candidate manifest changed")
    manifest = read_transfer_json(manifest_path)
    validate_attempt(record, manifest, name, result.get("command"), result.get("log_sha256"))
    hosted = result.get("execution") == "ci-hosted"
    if hosted:
        validate_hosted_binding(name, result, transfer_candidate(receipt), manifest)
        if result["ci_hosted"]["head_sha"] != receipt.get("preparation", {}).get("commit"):
            raise ValueError("CI hosted result commit changed")
    if not hosted and (manifest["candidate"] != transfer_candidate(receipt) or manifest["environment"] != receipt["environment"]):
        raise ValueError("current original attempt candidate or environment differs")
    if (record["id"] != reference["id"] or result.get("inherited")
        or record["result"] != {key: result.get(key, [] if key == "environments" else None) for key in ATTEMPT_FIELDS}):
        raise ValueError("current original attempt differs")
    if result.get("log_sha256") is not None:
        log = result.get("log")
        if not isinstance(log, str) or Path(log).name != log or digest(output / log) != result["log_sha256"]:
            raise ValueError("original attempt log changed")
    return record, manifest


def attempt_facts(record):
    facts = record["result"]
    return {"actual_command": record["command"] + (["--slot", str(facts["slot"])] if facts["slot"] is not None else []),
            "duration_seconds": facts["duration_seconds"], "launched_at_utc": None,
            "execution_environment": facts["execution_environment"], "environments": facts["environments"]}


# A transfer authorized by this policy needs no human review: the validator recomputes
# its scope from both manifests and the target source.
ISOLATED_TESTS_POLICY = "policy:isolated-other-profile-tests-v1"
HARNESS_ONLY_POLICY = "policy:harness-only-v1"
PROFILE_TESTS_REFERENCE = re.compile(rb"profiles/([a-z0-9][a-z0-9-]*)/tests(?![A-Za-z0-9_.-])")
_shared_profile_tests = {}


def shared_profile_tests(root, entries):
    """Profiles whose tests are named by any non-Markdown file outside that profile."""
    key = (str(Path(root).resolve()), evidence_hash(entries))
    if key not in _shared_profile_tests:
        shared = set()
        for path, (_, value) in entries.items():
            if path.endswith(".md"):
                continue
            data = os.fsencode(value[5:]) if value.startswith("link:") else (Path(root) / path).read_bytes()
            for match in PROFILE_TESTS_REFERENCE.finditer(data):
                profile = match.group(1).decode()
                if not path.startswith("config/profiles/" + profile + "/"):
                    shared.add(profile)
        _shared_profile_tests[key] = frozenset(shared)
    return _shared_profile_tests[key]


def isolated_test_changes(root, name, tested, target):
    """Changed paths when a profile check's product is identical and every change is another
    profile's test file that nothing outside that profile uses; otherwise None."""
    if not name.startswith("profile:"):
        return None
    owner = name.split(":", 1)[1].split("/", 1)[0]
    old, new = tested["candidate"], target["candidate"]
    if (any(old[key] != new[key] for key in ("version", "runtime_file", "runtime_sha256"))
        or set(old["release_files"]) != set(new["release_files"])
        or any(old["release_files"][file] != new["release_files"][file]
               for file in new["release_files"] if not file.endswith(".provenance.json"))):
        return None
    left, right = tested["source_entries"], target["source_entries"]
    changed = sorted(path for path in left.keys() | right.keys() if left.get(path) != right.get(path))
    for path in changed:
        match = re.fullmatch(r"config/profiles/([a-z0-9][a-z0-9-]*)/tests/.+", path)
        if not match or match[1] == owner or match[1] in shared_profile_tests(root, right):
            return None
    return changed


def harness_only_changes(root, name, tested, target):
    """Harness changes, optionally mixed with a profile's isolated test changes."""
    if not name.startswith(("profile:", "vm:")) or name in FINAL_BYTES_CHECKS:
        return None
    old, new = tested["candidate"], target["candidate"]
    if (any(old[key] != new[key] for key in ("version", "runtime_file", "runtime_sha256"))
        or set(old["release_files"]) != set(new["release_files"])
        or any(old["release_files"][file] != new["release_files"][file]
               for file in new["release_files"] if not file.endswith(".provenance.json"))):
        return None
    left, right = tested["source_entries"], target["source_entries"]
    changed = sorted(path for path in left.keys() | right.keys() if left.get(path) != right.get(path))
    harness = [path for path in changed if path in ("dev/release-publication.py", "dev/release.sh")
               or path.startswith(("dev/ci/", ".github/", "docs/")) or "/" not in path and path.endswith(".md")]
    if not harness:
        return None
    # Keep the full target inventory for the existing shared-test reference scan.
    remaining = {path: value for path, value in left.items() if path not in harness}
    remaining.update({path: right[path] for path in harness if path in right})
    if name.startswith("profile:"):
        if isolated_test_changes(root, name, {**tested, "source_entries": remaining}, target) is None:
            return None
    elif any(path not in harness for path in changed):
        return None
    return changed


# Transferred evidence never crosses a migration or update-contract change, and these
# checks always describe the exact published bytes.
MIGRATION_PATH = re.compile(r"migrat|transition", re.IGNORECASE)
TEST_PATH = re.compile(r"(^|/)(tests?|testkit|testdata|e2e)/|_test\.go$|[-_]tests?\.(py|sh)$")


# The update contract: the installer and updater, release asset layout,
# update and release-transition commands, and the release runtime adapter.
UPDATE_CONTRACT_PATH = re.compile(r"^(scripts/install-runtime-release\.sh|dev/bootstrap-runtime\.sh|dev/release-assets\.sh"
                                  r"|internal/cli/(update|release_)[^/]*\.go|internal/adapters/releaseruntime/)")


def migration_paths(paths):
    """Product (non-test, non-Markdown) paths of migrations, release transitions or the update contract."""
    return sorted(path for path in paths if not path.endswith(".md") and not TEST_PATH.search(path)
                  and (MIGRATION_PATH.search(path) or UPDATE_CONTRACT_PATH.search(path)))
FINAL_BYTES_CHECKS = ("verify", *SMOKE_IMAGES)


def transfer_scope_refusals(name, tested_fingerprint, target_fingerprint, tested_entries=None, target_entries=None):
    refusals = []
    if name in FINAL_BYTES_CHECKS and tested_fingerprint != target_fingerprint:
        refusals.append(name + " must run on the final candidate bytes; rerun it on this candidate")
    if tested_entries is not None:
        changed = migration_paths(path for path in tested_entries.keys() | target_entries.keys()
                                  if tested_entries.get(path) != target_entries.get(path))
        if changed:
            refusals.append("evidence cannot cross migration or update-contract changes (" + ", ".join(changed[:5])
                            + (f" and {len(changed) - 5} more" if len(changed) > 5 else "") + "); rerun " + name + " on this candidate")
    return refusals


def isolated_tests_review(changed):
    listed, shown = "", 0
    for shown, path in enumerate(changed, 1):
        candidate = listed + (", " if listed else "") + path
        if len(candidate) > 1800:
            listed += f" and {len(changed) - shown + 1} more"
            break
        listed = candidate
    return {"unchanged_scope": "Identical runtime and release assets; the source differs only in other profiles' unshared test files: " + (listed or "none"),
            "reason": "Automatic reuse: none of the changed files is an input of this check.",
            "authorization_reference": ISOLATED_TESTS_POLICY}


def harness_only_review(changed):
    review = isolated_tests_review(changed)
    review["unchanged_scope"] = review["unchanged_scope"].replace(
        "other profiles' unshared test files:", "harness files and permitted other-profile tests:")
    review["authorization_reference"] = HARNESS_ONLY_POLICY
    return review


def profile_closure(root, profiles, name, entries=None):
    owner = name.split(":", 1)[1].split("/", 1)[0]
    other_prefixes = tuple("config/profiles/" + profile + "/tests/" for profile in profiles if profile != owner)
    closure = {path: value for path, value in (source_entries(root) if entries is None else entries).items() if not path.startswith(other_prefixes)}
    return hashlib.sha256(json.dumps(closure, sort_keys=True).encode()).hexdigest()


def release_provenance_identity(root, receipt, name):
    artifact = name.removesuffix(".provenance.json")
    recognized = re.fullmatch(r"(?:yard-" + re.escape(receipt["version"]) + r"-linux-(?:amd64|arm64)|subyard-" +
                              re.escape(receipt["version"]) + r"-linux-(?:amd64|arm64)\.tar\.gz)", artifact)
    if not name.endswith(".provenance.json") or not recognized or artifact not in receipt["release_files"]:
        raise ValueError("unrecognized release provenance artifact")
    def unique_fields(pairs):
        document = dict(pairs)
        if len(document) != len(pairs):
            raise ValueError("duplicate release provenance fields")
        return document
    path = root / ".subyard-acceptance/release" / name
    if path.stat().st_size > 4096:
        raise ValueError("release provenance is too large")
    document = json.loads(path.read_text(), object_pairs_hook=unique_fields)
    keys = {"schemaVersion", "artifact", "sha256", "version", "sourceRepository", "canonicalRepository", "sourceRevision", "generatedAt"}
    if (not isinstance(document, dict) or set(document) != keys or type(document["schemaVersion"]) is not int
        or document["schemaVersion"] != 1 or any(not isinstance(document[key], str) for key in keys - {"schemaVersion"})
        or document["artifact"] != artifact or document["version"] != receipt["version"]
        or document["sha256"] != receipt["release_files"][artifact]
        or document["sourceRepository"] != "github.com/Dmitry-Borodin/Subyard"
        or document["canonicalRepository"] != "github.com/Subyard/Subyard"
        or not re.fullmatch(r"unknown|[0-9a-f]{40}|[0-9a-f]{64}", document["sourceRevision"])
        or not re.fullmatch(r"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z", document["generatedAt"])):
        raise ValueError("invalid release provenance identity")
    try:
        datetime.strptime(document["generatedAt"], "%Y-%m-%dT%H:%M:%SZ")
    except ValueError:
        raise ValueError("invalid release provenance timestamp") from None
    generated = document.pop("generatedAt")
    return document, generated


def release_import_binding(root, receipt, source_root, source, revisions=False):
    """Bind release assets that differ only in provenance metadata. With revisions, an
    isolated other-profile-tests scope may also differ in sourceRevision between two
    concrete commits: CI candidates of different commits always record different ones."""
    if set(receipt["release_files"]) != set(source["release_files"]):
        raise ValueError("evidence import release inventory differs")
    metadata, revised = {}, False
    for name, target_hash in receipt["release_files"].items():
        source_hash = source["release_files"][name]
        if not name.endswith(".provenance.json"):
            if target_hash != source_hash:
                raise ValueError("evidence import candidate identity differs")
            continue
        target_identity, target_time = release_provenance_identity(root, receipt, name)
        source_identity, source_time = release_provenance_identity(source_root, source, name)
        target_revision, source_revision = target_identity["sourceRevision"], source_identity["sourceRevision"]
        if (target_revision != source_revision and revisions and "unknown" not in (target_revision, source_revision)
                and {**target_identity, "sourceRevision": ""} == {**source_identity, "sourceRevision": ""}):
            revised = True
        elif target_identity != source_identity:
            raise ValueError("evidence import release provenance identity differs")
        if target_hash != source_hash:
            if target_time == source_time and target_revision == source_revision:
                raise ValueError("evidence import release metadata differs beyond timestamp")
            metadata[name] = {"source_sha256": source_hash, "target_sha256": target_hash,
                              "source_generated_at": source_time, "target_generated_at": target_time,
                              "identity_sha256": hashlib.sha256(json.dumps(target_identity, sort_keys=True).encode()).hexdigest()}
            if revised:
                metadata[name].update(source_revision=source_revision, target_revision=target_revision)
    if revised:
        return {"scope": "generated-at-and-revision", "files": metadata}
    return {"scope": "generated-at-only", "files": metadata} if metadata else None


def import_evidence(output, source_output, names, allow_other_profile_tests=False):
    root, receipt = load_bound(output)
    source_root, source = load_bound(source_output)
    if receipt.get("superseded") or source.get("superseded"):
        raise ValueError("superseded candidates cannot import evidence")
    if output == source_output:
        raise ValueError("evidence import requires a different receipt")
    if not names or len(set(names)) != len(names):
        raise ValueError("evidence import requires unique named checks")
    identity_keys = ("version", "runtime_file", "runtime_sha256", "profiles")
    if any(receipt[key] != source[key] for key in identity_keys):
        raise ValueError("evidence import candidate identity differs")
    release_binding = release_import_binding(root, receipt, source_root, source, revisions=allow_other_profile_tests
                                             and source["source_fingerprint"] != receipt["source_fingerprint"])
    source_hash = digest(source_output / "receipt.json")
    check_commands = commands(root, receipt["version"], receipt["profiles"])
    incoming = []
    tiers = receipt_tiers(root, receipt)
    for name in names:
        if name not in check_commands or check_commands[name] is None:
            raise ValueError("evidence import requires an exact executable check name")
        result = source["checks"][name]
        if result.get("execution") == "ci-hosted":
            raise ValueError("CI hosted results cannot be transfer sources")
        if "evidence_transfer" in result:
            raise ValueError("ordinary import cannot chain reviewed evidence transfers")
        if result.get("inherited"):
            raise ValueError("ordinary import cannot chain inherited evidence")
        expected_command = command_identity(check_commands[name], root)
        if result["status"] != "passed" or result.get("command") != expected_command:
            raise ValueError("evidence import requires passing command-bound evidence")
        # Never replace a target attempt, such as a fresh failure, with older evidence.
        if not transfer_target_open(name, receipt["checks"][name]) and receipt["checks"][name] != PROCESS_COVERAGE_DIAGNOSTIC:
            raise ValueError("evidence import target check was already attempted")
        if not is_live(name) and (receipt.get("environment") != source.get("environment")
                                 or result.get("execution_environment") != receipt.get("environment")):
            raise ValueError("evidence import local execution environment differs")
        binding = {"source_fingerprint": source["source_fingerprint"],
                   "target_source_fingerprint": receipt["source_fingerprint"]}
        if release_binding:
            binding["release_provenance"] = release_binding
        if source["source_fingerprint"] != receipt["source_fingerprint"]:
            if not allow_other_profile_tests or not name.startswith("profile:"):
                raise ValueError("evidence import source identity differs")
            changes = isolated_test_changes(root, name, candidate_manifest(source_root, source), candidate_manifest(root, receipt))
            if not changes:
                raise ValueError("evidence import changes owning profile or shared inputs")
            binding["closure_sha256"] = profile_closure(root, receipt["profiles"], name)
            binding["scope"] = "other-profile-tests-only"
        else:
            binding["scope"] = "exact-source"
        require_target_placement(tiers, name, result.get("environments"))
        incoming.append((name, result, binding))
    # Validate the entire requested import before copying evidence or updating state.
    for name, result, binding in incoming:
        log = output / ("import-" + uuid.uuid4().hex + ".log")
        with (source_output / result["log"]).open("rb") as original, private_file(log, "wb") as copied:
            shutil.copyfileobj(original, copied)
            copied.flush()
            os.fsync(copied.fileno())
        if digest(log) != result["log_sha256"]:
            raise ValueError("imported evidence changed during copy")
        receipt["checks"][name] = {**{key: value for key, value in result.items() if key != "original_attempt"}, "log": log.name, "inherited": True,
                                   "from_receipt_sha256": source_hash,
                                   "from_log_sha256": result["log_sha256"],
                                   "inherited_from": binding}
        event(output, "evidence-import", check=name, from_receipt_sha256=source_hash,
              from_log_sha256=result["log_sha256"], inherited_from=binding)
    save(output, receipt)
    return 0


def transfer_candidate(receipt):
    return {key: receipt[key] for key in ("version", "source_fingerprint", "runtime_file",
        "runtime_sha256", "candidate_bundle_sha256", "release_files")} | {
        "candidate_sha256": deferral_candidate_sha256(receipt)}


def read_transfer_json(path):
    def unique(pairs):
        result = dict(pairs)
        if len(result) != len(pairs):
            raise ValueError("duplicate evidence fields")
        return result
    if path.stat().st_size > 16 << 20:
        raise ValueError("evidence JSON is too large")
    return json.loads(path.read_text(), object_pairs_hook=unique)


def validate_evidence_transfer(document, name, command, target, log_sha256, manifests=None, root=None, _attempt=False):
    """Validate the public provenance shared by local receipts and remote publication.
    A policy transfer also needs the target source root to recompute its scope."""
    if isinstance(document, dict) and document.get("schema_version") == 2:
        keys = {"schema_version", "check", "tested_manifest_sha256", "target_manifest_sha256", "original_attempt",
                "command", "actual_command", "origin", "artifacts", "review", "preparation_environment",
                "execution_environment", "environments", "duration_seconds", "launched_at_utc"}
        if set(document) != keys or type(document["schema_version"]) is not int or document["origin"] != "attempt":
            raise ValueError("invalid original attempt transfer")
        if (not isinstance(document["artifacts"], dict) or not isinstance(manifests, dict)
            or any(not is_sha(document[key]) or document[key] not in manifests for key in ("tested_manifest_sha256", "target_manifest_sha256"))):
            raise ValueError("dangling transfer manifest reference")
        tested, destination = (manifests[document[key]] for key in ("tested_manifest_sha256", "target_manifest_sha256"))
        for key, manifest in (("tested_manifest_sha256", tested), ("target_manifest_sha256", destination)):
            validate_manifest(manifest)
            if evidence_hash(manifest) != document[key]:
                raise ValueError("transfer manifest hash mismatch")
        refusals = transfer_scope_refusals(name, tested["candidate"]["source_fingerprint"], destination["candidate"]["source_fingerprint"],
                                           tested["source_entries"], destination["source_entries"])
        if refusals:
            raise ValueError("; ".join(refusals))
        review = document["review"]
        if isinstance(review, dict) and review.get("authorization_reference") == ISOLATED_TESTS_POLICY:
            changed = None if root is None else isolated_test_changes(root, name, tested, destination)
            if changed is None or review != isolated_tests_review(changed):
                raise ValueError("policy transfer scope is not limited to other profiles' unshared tests")
        if isinstance(review, dict) and review.get("authorization_reference") == HARNESS_ONLY_POLICY:
            changed = None if root is None else harness_only_changes(root, name, tested, destination)
            if changed is None or review != harness_only_review(changed):
                raise ValueError("policy transfer scope is not limited to harness-only changes")
        record = document["original_attempt"]
        validate_attempt(record, tested, name, command, log_sha256)
        if (record["result"]["status"] != "passed" or record["result"]["exit_code"] != 0
            or record["result"]["capture_status"] != "recorded"
            or record["result"]["execution_environment"] is None
            or record["result"]["duration_seconds"] is None
            or is_live(name) and record["result"]["environment_evidence"] != "recorded"
            or document["preparation_environment"] != tested["environment"]
            or any(document[key] != value for key, value in attempt_facts(record).items())
            or document["artifacts"] != {"attempt": evidence_hash(record), "manifest": document["tested_manifest_sha256"],
                "target_manifest": document["target_manifest_sha256"], "log": log_sha256, "review": document["artifacts"].get("review")}):
            raise ValueError("transfer original attempt facts changed or incomplete")
        legacy = {key: value for key, value in document.items() if key not in
                  ("tested_manifest_sha256", "target_manifest_sha256", "original_attempt")}
        legacy.update(schema_version=1, origin="receipt", tested=tested["candidate"], target=destination["candidate"],
                      artifacts={"receipt": document["artifacts"]["attempt"], "review": document["artifacts"]["review"], "log": log_sha256})
        validate_evidence_transfer(legacy, name, command, target, log_sha256, _attempt=True)
        return
    keys = {"schema_version", "check", "tested", "target", "command", "actual_command", "origin",
            "artifacts", "review", "preparation_environment", "execution_environment", "environments",
            "duration_seconds", "launched_at_utc"}
    if (not isinstance(document, dict) or set(document) != keys or type(document["schema_version"]) is not int
        or document["schema_version"] != 1 or name == "package" or document["check"] != name or document["command"] != command
        or document["origin"] not in ("receipt", "standalone")):
        raise ValueError("invalid reviewed evidence transfer")
    for candidate in (document["tested"], document["target"]):
        validate_candidate_identity(candidate)
        if (not public_text(candidate["version"], 64) or not public_text(candidate["runtime_file"], 128)
            or any(not public_text(filename, 128) for filename in candidate["release_files"])):
            raise ValueError("invalid transferred candidate identity")
    if (any(document["target"].get(key) != value for key, value in target.items())
        or document["tested"]["version"] != document["target"]["version"]):
        raise ValueError("reviewed transfer target changed")
    refusals = transfer_scope_refusals(name, document["tested"]["source_fingerprint"], document["target"]["source_fingerprint"])
    if refusals:
        raise ValueError("; ".join(refusals))
    review = document["review"]
    if isinstance(review, dict) and review.get("authorization_reference") in (ISOLATED_TESTS_POLICY, HARNESS_ONLY_POLICY) and not _attempt:
        raise ValueError("policy transfer requires original attempt manifests")
    if (not isinstance(review, dict) or set(review) != {"unchanged_scope", "reason", "authorization_reference"}
        or any(not public_text(review[key], limit) for key, limit in
               (("unchanged_scope", 2048), ("reason", 1024), ("authorization_reference", 256)))):
        raise ValueError("reviewed transfer requires scope, reason and authorization")
    roles = {"receipt", "review", "log"} | ({"native", "launch"} if document["origin"] == "standalone" else set())
    if (not isinstance(document["artifacts"], dict) or set(document["artifacts"]) != roles
        or any(not is_sha(value) for value in document["artifacts"].values())
        or document["artifacts"]["log"] != log_sha256):
        raise ValueError("reviewed transfer original evidence missing")
    for key in ("preparation_environment", "execution_environment"):
        environment = document[key]
        if environment is None and key == "execution_environment" and document["origin"] == "standalone":
            continue
        if (not isinstance(environment, dict) or set(environment) != {"system", "machine", "go"}
            or any(not public_text(value, 256) for value in environment.values())):
            raise ValueError("transferred execution provenance missing")
    actual = document["actual_command"]
    if not isinstance(actual, list) or not actual or any(not public_text(value, 4096) for value in actual):
        raise ValueError("transferred actual command missing")
    actual_prefix = (["timeout", "--signal=TERM", "--kill-after=300s", "90m", "env", "TMPDIR=/tmp",
        "SUBYARD_E2E_CONTROLLER_WORKSPACE=${CONTROLLER_WORKSPACE}", "SUBYARD_E2E_CANDIDATE_BUNDLE=${TESTED_BUNDLE}",
        "SUBYARD_E2E_CANDIDATE_SHA256=" + document["tested"]["candidate_bundle_sha256"]]
        if document["origin"] == "standalone" else [])
    base = actual_prefix + command
    if (actual[:len(base)] != base or (actual != base and
        (len(actual) != len(base) + 2 or actual[-2] != "--slot" or not re.fullmatch(r"[1-9][0-9]{0,2}", actual[-1])))
        or document["origin"] == "standalone" and (actual == base or document["duration_seconds"] is not None
                                                    or document["execution_environment"] is not None)):
        raise ValueError("transferred actual check command differs")
    environments = document["environments"]
    if not isinstance(environments, list) or (is_live(name) and not environments):
        raise ValueError("transferred physical environment missing")
    for item in environments:
        if not valid_environment(item):
            raise ValueError("invalid transferred physical environment")
    duration = document["duration_seconds"]
    if duration is not None and (type(duration) not in (int, float) or not math.isfinite(duration) or duration < 0):
        raise ValueError("invalid transferred duration")
    launched = document["launched_at_utc"]
    if launched is not None:
        try:
            if not public_text(launched, 64) or datetime.fromisoformat(launched).utcoffset() is None:
                raise ValueError()
        except (TypeError, ValueError):
            raise ValueError("invalid transferred launch time") from None


def validate_standalone_bundle(root, receipt, entries=None):
    """Bind an older raw launcher to the original frozen source and runtime bytes."""
    if entries is None:
        bound_root, bound = load_bound(root.parent)
        if bound_root != root or transfer_candidate(bound) != transfer_candidate(receipt):
            raise ValueError("standalone original frozen candidate changed")
        entries = source_entries(root)
    paths = sorted(map(os.fsencode, entries))
    extras = {".subyard-acceptance/candidate.json": digest(root / ".subyard-acceptance/candidate.json"),
              **{".subyard-acceptance/release/" + name: sha for name, sha in receipt["release_files"].items()}}
    expected = set(map(os.fsdecode, paths)) | set(extras)
    directories = {str(parent) for name in expected for parent in Path(name).parents if parent != Path(".")}
    try:
        with tarfile.open(root.parent / "candidate-bundle.tar.gz", "r:gz") as archive:
            members = {}
            # Iterate headers and reject before retaining any unowned member;
            # both our inventory and tarfile's header cache stay bounded.
            for member in archive:
                name = member.name.removeprefix("./")
                alias = member.issym() and name == ".claude/skills" and member.linkname == "../.agents/skills"
                if (name.startswith("/") or ".." in Path(name).parts or name in members
                    or not ((member.isfile() or alias) and name in expected or member.isdir() and name in directories)):
                    raise ValueError("unsafe standalone tested bundle member")
                members[name] = member
            if {name for name, member in members.items() if member.isfile() or member.issym()} != expected:
                raise ValueError("standalone tested bundle inventory differs")
            fingerprint = hashlib.sha256()
            for raw in paths:
                member = members[os.fsdecode(raw)]
                fingerprint.update(raw + b"\0")
                fingerprint.update(f"{0o755 if member.mode & 0o111 else 0o644:o}\0".encode())
                if member.issym():
                    fingerprint.update(b"link\0" + os.fsencode(member.linkname))
                    continue
                with archive.extractfile(member) as stream:
                    fingerprint.update(bytes.fromhex(hashlib.file_digest(stream, "sha256").hexdigest()))
            if fingerprint.hexdigest() != receipt["source_fingerprint"]:
                raise ValueError("standalone tested bundle source differs")
            for name, sha in extras.items():
                with archive.extractfile(members[name]) as stream:
                    if hashlib.file_digest(stream, "sha256").hexdigest() != sha:
                        raise ValueError("standalone tested bundle runtime or metadata differs")
    except tarfile.TarError:
        raise ValueError("invalid standalone tested bundle archive") from None


def standalone_result(root, receipt, name, command, files, verify_source=True, entries=None):
    """Verify existing bounded controller evidence, without inventing collector timing."""
    native = read_transfer_json(files["native"])
    if (type(native.get("exit_code")) is not int or native["exit_code"] != 0 or native.get("session_id") is not None
        or not isinstance(native.get("chunk_id"), str) or not isinstance(native.get("output"), str)
        or type(native.get("wall_time_seconds")) not in (int, float)
        or not math.isfinite(native["wall_time_seconds"]) or native["wall_time_seconds"] < 0):
        raise ValueError("standalone native execution is not a complete PASS")
    launch = read_transfer_json(files["launch"])
    if not is_live(name) or launch.get("cwd") != str(root):
        raise ValueError("standalone launcher candidate differs")
    bindings = {"source_fingerprint", "runtime_sha256", "bundle_sha256", "acceptance_script_sha256"}
    raw = not (bindings & set(launch))
    if not raw and (not bindings <= set(launch)
        or launch["source_fingerprint"] != receipt["source_fingerprint"]
        or launch["runtime_sha256"] != receipt["runtime_sha256"]
        or launch["bundle_sha256"] != receipt["candidate_bundle_sha256"]):
        raise ValueError("standalone launcher candidate differs")
    argv = launch.get("argv")
    if not isinstance(argv, list) or any(not isinstance(value, str) for value in argv):
        raise ValueError("standalone launcher command missing")
    # Manual controller launches use this finite outer timeout and only the public
    # transport and lane assignments. Never accept an arbitrary shell wrapper.
    prefix = ["timeout", "--signal=TERM", "--kill-after=300s", "90m", "env", "TMPDIR=/tmp"]
    if argv[:len(prefix)] != prefix or len(argv) < len(prefix) + 4:
        raise ValueError("standalone launcher wrapper differs")
    assignments = argv[len(prefix):len(prefix) + 4]
    env = dict(value.split("=", 1) for value in assignments if "=" in value)
    if not launcher_lane(assignments):
        raise ValueError("standalone launcher assigns no SUBYARD_E2E_LANE; evidence without lane records never counts")
    if (set(env) != {"SUBYARD_E2E_CONTROLLER_WORKSPACE", "SUBYARD_E2E_CANDIDATE_BUNDLE", "SUBYARD_E2E_CANDIDATE_SHA256", "SUBYARD_E2E_LANE"}
        or env["SUBYARD_E2E_CANDIDATE_BUNDLE"] != str(root.parent / "candidate-bundle.tar.gz")
        or env["SUBYARD_E2E_CANDIDATE_SHA256"] != receipt["candidate_bundle_sha256"]):
        raise ValueError("standalone launcher transport differs")
    actual = argv[len(prefix) + 4:]
    if (actual[:len(command)] != command or len(actual) != len(command) + 2
        or actual[-2] != "--slot" or not re.fullmatch(r"[1-9][0-9]{0,2}", actual[-1])):
        raise ValueError("standalone actual check command differs")
    if not raw and command[:1] == ["bash"] and (not isinstance(launch["acceptance_script_sha256"], str)
        or not re.fullmatch(r"[0-9a-f]{64}", launch["acceptance_script_sha256"])
        or verify_source and launch["acceptance_script_sha256"] != digest(root / command[1])):
        raise ValueError("standalone launcher script changed")
    if "started_monotonic" in launch and (type(launch["started_monotonic"]) not in (int, float)
        or not math.isfinite(launch["started_monotonic"]) or launch["started_monotonic"] < 0):
        raise ValueError("invalid standalone launch time")
    launched = launch.get("launched_at_utc", launch.get("started_at"))
    if raw or launched is not None:
        try:
            if not isinstance(launched, str) or not launched or len(launched) > 64 or any(ord(c) < 32 for c in launched):
                raise ValueError()
            parsed = datetime.fromisoformat(launched)
            if parsed.utcoffset() is None:
                raise ValueError()
            if "started_at" in launch and datetime.fromisoformat(launch["started_at"]) != parsed:
                raise ValueError()
        except (TypeError, ValueError):
            raise ValueError("invalid standalone launch time") from None
        if raw:
            launched = parsed.astimezone(timezone.utc).isoformat()
    if raw and verify_source:
        validate_standalone_bundle(root, receipt, entries)
    # The bound source and exact launcher select a checksum-verified bundle.
    # Direct controllers need not use run_guest's transport/guest timing wrapper.
    evidence = lane_evidence(files["log"], actual[-1], launcher_lane(assignments))
    status, issue = lane_status({"exit_code": native["exit_code"]}, evidence)
    if status != "passed":
        raise ValueError(f"standalone controller evidence incomplete: {issue}")
    environments = dict.fromkeys(evidence.environments)
    sanitized = prefix + ["SUBYARD_E2E_CONTROLLER_WORKSPACE=${CONTROLLER_WORKSPACE}",
        "SUBYARD_E2E_CANDIDATE_BUNDLE=${TESTED_BUNDLE}", "SUBYARD_E2E_CANDIDATE_SHA256=" + receipt["candidate_bundle_sha256"]] + command_identity(actual, root)
    return {"actual_command": sanitized, "duration_seconds": None, "launched_at_utc": launched,
            "execution_environment": None, "environments": grant_environments(environments)}


def transfer_artifacts(output, result):
    """The transfer's retained files, each still matching its bound hash: a changed one is a
    provenance error, never a PASS to rerun."""
    transfer, files = result["evidence_transfer"], result.get("evidence_files")
    current = transfer.get("schema_version") == 2
    if not isinstance(files, dict) or set(files) != set(transfer["artifacts"]):
        raise ValueError("original attempt transfer artifacts missing" if current else "reviewed transfer receipt provenance changed")
    for role, filename in files.items():
        if not isinstance(filename, str) or Path(filename).name != filename or digest(output / filename) != transfer["artifacts"][role]:
            raise ValueError("original attempt transfer artifact changed" if current else "reviewed transfer original artifact changed")
    return files


def validate_transferred_result(output, receipt, name, result, command, root):
    transfer = result["evidence_transfer"]
    if transfer.get("schema_version") == 2:
        files = transfer_artifacts(output, result)
        record = read_transfer_json(output / files["attempt"])
        manifests = {transfer[key]: read_transfer_json(output / files[role]) for key, role in
                     (("tested_manifest_sha256", "manifest"), ("target_manifest_sha256", "target_manifest"))}
        validate_evidence_transfer(transfer, name, command_identity(command, root), transfer_candidate(receipt), result["log_sha256"], manifests, root)
        review = read_transfer_json(output / files["review"])
        expected_review = {"schema_version": 2, "check": name, "tested_manifest_sha256": transfer["tested_manifest_sha256"],
            "target_manifest_sha256": transfer["target_manifest_sha256"],
            "original_attempt": {"id": record["id"], "sha256": transfer["artifacts"]["attempt"]}, "review": transfer["review"], "standalone": None}
        if (record != transfer["original_attempt"] or review != expected_review or result.get("execution") != "inherited"
            or type(result.get("exit_code")) is not int or result["exit_code"] != 0
            or result.get("from_attempt_sha256") != transfer["artifacts"]["attempt"]
            or any(result.get(key, []) != transfer[key] for key in ("execution_environment", "environments", "duration_seconds"))):
            raise ValueError("original attempt transfer provenance changed")
        return
    validate_evidence_transfer(transfer, name, command_identity(command, root), transfer_candidate(receipt), result["log_sha256"])
    files = result.get("evidence_files")
    if (not isinstance(files, dict) or set(files) != set(transfer["artifacts"])
        or result.get("execution") != "inherited" or type(result.get("exit_code")) is not int or result["exit_code"] != 0
        or result.get("from_receipt_sha256") != transfer["artifacts"]["receipt"]
        or result.get("execution_environment") != transfer["execution_environment"]
        or result.get("environments", []) != transfer["environments"]):
        raise ValueError("reviewed transfer receipt provenance changed")
    transfer_artifacts(output, result)
    original = json.loads((output / files["receipt"]).read_text())
    review = read_transfer_json(output / files["review"])
    if (transfer_candidate(original) != transfer["tested"] or original["environment"] != transfer["preparation_environment"]
        or review != {"schema_version": 1, "check": name, "tested": transfer["tested"], "target": transfer["target"],
                      "source_receipt_sha256": transfer["artifacts"]["receipt"], "review": transfer["review"],
                      "standalone": review.get("standalone")}):
        raise ValueError("reviewed transfer original identity changed")
    if transfer["origin"] == "receipt":
        original_result = original["checks"][name]
        if (original_result.get("status") != "passed" or type(original_result.get("exit_code")) is not int
            or original_result["exit_code"] != 0 or original_result.get("inherited")
            or original_result.get("command") != transfer["command"]
            or original_result.get("log_sha256") != transfer["artifacts"]["log"]):
            raise ValueError("reviewed transfer original check changed")
        facts = {"actual_command": original_result["command"] + (["--slot", str(original_result["slot"])] if "slot" in original_result else []),
                 "duration_seconds": original_result.get("duration_seconds"), "launched_at_utc": None,
                 "execution_environment": original_result.get("execution_environment"), "environments": original_result.get("environments", [])}
    else:
        if original["checks"][name]["status"] != "pending":
            raise ValueError("standalone original check was already attempted")
        paths = {role: output / filename for role, filename in files.items()}
        launch = read_transfer_json(paths["launch"])
        facts = standalone_result(Path(launch["cwd"]), original, name, transfer["command"], paths, verify_source=False)
        if any(review["standalone"][role]["sha256"] != transfer["artifacts"][role] for role in ("native", "launch", "log")):
            raise ValueError("standalone original declaration changed")
    if any(transfer[key] != value for key, value in facts.items()):
        raise ValueError("reviewed transfer original execution provenance changed")



def candidate_manifest(root, receipt, entries=None):
    manifest = {"schema_version": 1, "candidate": transfer_candidate(receipt),
                "source_entries": source_entries(root) if entries is None else entries, "environment": receipt["environment"]}
    validate_manifest(manifest)
    return manifest


class EvidenceCandidate:
    def __init__(self, output):
        self.output = output
        self.entries = source_entries(output / "source")
        self.context = {}
        self.root, self.receipt = load_bound(output, entries=self.entries, context=self.context)
        self.manifest = candidate_manifest(self.root, self.receipt, self.entries)


def prepare_attempt_transfer(target, source, name, review_path, review):
    receipt, original = target.receipt, source.receipt["checks"][name]
    if original.get("execution") == "ci-hosted":
        raise ValueError("CI hosted results cannot be transfer sources")
    expected = command_identity(target.context["commands"][name], target.root)
    if original.get("status") != "passed":
        raise ValueError("reviewed transfer requires an original attempt that still counts as PASS")
    if name not in source.context["attempts"]:
        raise ValueError("invalid original attempt reference")
    record, manifest = source.context["attempts"][name]
    target_manifest, source_output = target.manifest, source.output
    tested_sha, target_sha = evidence_hash(manifest), evidence_hash(target_manifest)
    reference = {"id": record["id"], "sha256": evidence_hash(record)}
    if (set(review) != {"schema_version", "check", "tested_manifest_sha256", "target_manifest_sha256", "original_attempt", "review", "standalone"}
        or type(review["schema_version"]) is not int or review["check"] != name or review["standalone"] is not None
        or review["tested_manifest_sha256"] != tested_sha or review["target_manifest_sha256"] != target_sha
        or review["original_attempt"] != reference):
        raise ValueError("review declaration original attempt binding differs")
    files = {"attempt": source_output / "attempts" / (record["id"] + ".json"),
             "manifest": source_output / "manifests" / (tested_sha + ".json"),
             "target_manifest": evidence_bytes(target_manifest), "review": review_path, "log": source_output / original["log"]}
    hashes = {role: hashlib.sha256(path).hexdigest() if isinstance(path, bytes) else digest(path) for role, path in files.items()}
    transfer = {"schema_version": 2, "check": name, "tested_manifest_sha256": tested_sha, "target_manifest_sha256": target_sha,
        "original_attempt": record, "command": expected, "origin": "attempt", "artifacts": hashes,
        "review": review["review"], "preparation_environment": manifest["environment"], **attempt_facts(record)}
    validate_evidence_transfer(transfer, name, expected, transfer_candidate(receipt), hashes["log"], {tested_sha: manifest, target_sha: target_manifest}, target.root)
    return transfer, files


def prepare_transfer(target_candidate, source_candidate, name, review_path, review):
    root, receipt = target_candidate.root, target_candidate.receipt
    source_root, source = source_candidate.root, source_candidate.receipt
    required, old_commands = target_candidate.context["commands"], source_candidate.context["commands"]
    if target_candidate.output == source_candidate.output or receipt.get("superseded") or source.get("superseded"):
        raise ValueError("reviewed transfer requires distinct active candidates")
    if name not in required or not required[name] or name not in old_commands or not old_commands[name]:
        raise ValueError("reviewed transfer requires an exact executable check")
    if source["checks"][name].get("execution") == "ci-hosted":
        raise ValueError("CI hosted results cannot be transfer sources")
    expected = command_identity(required[name], root)
    if expected != command_identity(old_commands[name], source_root) or not transfer_target_open(name, receipt["checks"][name]):
        raise ValueError("reviewed transfer command differs or target is already attempted")
    refusals = transfer_scope_refusals(name, source["source_fingerprint"], receipt["source_fingerprint"],
                                       source_candidate.entries, target_candidate.entries)
    if refusals:
        raise ValueError("; ".join(refusals))
    source_output = source_candidate.output
    tested, target = transfer_candidate(source), transfer_candidate(receipt)
    if isinstance(review, dict) and review.get("schema_version") == 2:
        return prepare_attempt_transfer(target_candidate, source_candidate, name, review_path, review)
    if (not isinstance(review, dict) or set(review) != {"schema_version", "check", "tested", "target", "source_receipt_sha256", "review", "standalone"}
        or type(review["schema_version"]) is not int or review["schema_version"] != 1 or review["check"] != name or review["tested"] != tested
        or review["target"] != target or review["source_receipt_sha256"] != digest(source_output / "receipt.json")):
        raise ValueError("review declaration candidate binding differs")
    files = {"receipt": source_output / "receipt.json", "review": review_path}
    original = source["checks"][name]
    if review["standalone"] is None:
        if (original.get("status") != "passed" or type(original.get("exit_code")) is not int or original["exit_code"] != 0
            or original.get("command") != expected or original.get("inherited")):
            raise ValueError("reviewed transfer requires original passing command-bound evidence")
        files["log"] = source_output / original["log"]
        facts = {"actual_command": expected + (["--slot", str(original["slot"])] if "slot" in original else []),
                 "duration_seconds": original.get("duration_seconds"), "launched_at_utc": None,
                 "execution_environment": original.get("execution_environment"), "environments": original.get("environments", [])}
        origin = "receipt"
    else:
        if original["status"] != "pending" or not isinstance(review["standalone"], dict) or set(review["standalone"]) != {"native", "launch", "log"}:
            raise ValueError("standalone transfer requires uncollected original evidence")
        for role, descriptor in review["standalone"].items():
            if not isinstance(descriptor, dict) or set(descriptor) != {"path", "sha256"} or not isinstance(descriptor["path"], str):
                raise ValueError("invalid standalone artifact declaration")
            files[role] = (review_path.parent / descriptor["path"]).resolve()
            if digest(files[role]) != descriptor["sha256"]:
                raise ValueError("standalone original artifact changed")
        facts = standalone_result(source_root, source, name, old_commands[name], files, entries=source_candidate.entries)
        origin = "standalone"
    hashes = {role: hashlib.sha256(path).hexdigest() if isinstance(path, bytes) else digest(path) for role, path in files.items()}
    transfer = {"schema_version": 1, "check": name, "tested": tested, "target": target, "command": expected,
                "origin": origin, "artifacts": hashes, "review": review["review"], "preparation_environment": source["environment"], **facts}
    validate_evidence_transfer(transfer, name, expected, target, hashes["log"])
    return transfer, files


def transfer_evidence(output, source_output, name, review_path):
    target, source = EvidenceCandidate(output), EvidenceCandidate(source_output)
    transfer, files = prepare_transfer(target, source, name, review_path, read_transfer_json(review_path))
    return apply_transfers(target, [(name, target.context["commands"][name], transfer, files)])



BATCH_BYTE_LIMIT = 1 << 20


def bounded_batch(value):
    if len(evidence_bytes(value)) > BATCH_BYTE_LIMIT:
        raise ValueError("batch preparation exceeds 1 MiB byte limit")
    return value


def batch_request(path):
    if path.stat().st_size > BATCH_BYTE_LIMIT:
        raise ValueError("batch request exceeds 1 MiB byte limit")
    document = read_transfer_json(path)
    if (not isinstance(document, dict) or set(document) != {"schema_version", "target", "checks"}
        or type(document["schema_version"]) is not int or document["schema_version"] != 1
        or not isinstance(document["checks"], list) or not document["checks"] or len(document["checks"]) > 1000):
        raise ValueError("invalid batch transfer request")
    validate_candidate_identity(document["target"])
    names, items = set(), []
    for item in document["checks"]:
        if (not isinstance(item, dict) or set(item) != {"check", "source", "attempt", "review"}
            or not isinstance(item["check"], str) or item["check"] in names
            or not isinstance(item["source"], str) or not item["source"]):
            raise ValueError("invalid or duplicate batch check")
        names.add(item["check"])
        attempt = item["attempt"]
        if attempt is not None and (not isinstance(attempt, dict) or set(attempt) != {"id", "sha256"}
            or not isinstance(attempt["id"], str) or not re.fullmatch(r"[0-9a-f]{32}", attempt["id"]) or not is_sha(attempt["sha256"])):
            raise ValueError("invalid batch original attempt reference")
        review = item["review"]
        if review is not None and (not isinstance(review, dict) or set(review) != {"path", "sha256"}
            or not isinstance(review["path"], str) or not review["path"] or not is_sha(review["sha256"])):
            raise ValueError("invalid batch review reference")
        items.append({**item, "source": (path.parent / item["source"]).resolve(),
                      "review": None if review is None else {**review, "path": (path.parent / review["path"]).resolve()}})
    return document, items


def batch_guard(root, receipt, source_root, source, name, target_context, source_context):
    required, previous = target_context["commands"], source_context["commands"]
    if (receipt.get("superseded") or source.get("superseded") or receipt["version"] != source["version"]
        or receipt["profiles"] != source["profiles"]
        or {key: command_identity(value, root) if value else value for key, value in required.items()} !=
           {key: command_identity(value, source_root) if value else value for key, value in previous.items()}
        or target_context["external"] != source_context["external"]):
        raise ValueError("batch requires active candidates with matching complete inventories")
    if name not in required or not required[name] or name == "package" or not transfer_target_open(name, receipt["checks"][name]):
        raise ValueError("batch requires an exact pending or untouched optional executable target check")
    original = source["checks"][name]
    if original.get("execution") == "ci-hosted":
        raise ValueError("CI hosted results cannot be transfer sources")
    if original.get("inherited") or "evidence_transfer" in original:
        raise ValueError("batch cannot chain inherited evidence")
    if receipt["environment"] != source["environment"]:
        raise ValueError("batch execution environment differs")
    return required[name], original


def batch_diff(source_manifest, target_manifest, source_root, source, root, receipt):
    left, right = source_manifest["source_entries"], target_manifest["source_entries"]
    paths = {name: {"tested": left.get(name), "target": right.get(name)}
             for name in sorted(left.keys() | right.keys()) if left.get(name) != right.get(name)}
    assets = {name: {"tested": source["release_files"].get(name), "target": receipt["release_files"].get(name)}
              for name in sorted(source["release_files"].keys() | receipt["release_files"].keys())
              if source["release_files"].get(name) != receipt["release_files"].get(name)}
    try:
        release_scope = "generated-at-only" if release_import_binding(root, receipt, source_root, source) else "identical"
    except ValueError:
        release_scope = "review-required"
    return {"source_changes": paths, "asset_changes": assets, "release_scope": release_scope,
            "runtime_equal": source["runtime_sha256"] == receipt["runtime_sha256"]}


def batch_review_draft(name, original, source_output, source_manifest, target_manifest, standalone=None):
    review = {"unchanged_scope": "", "reason": "", "authorization_reference": ""}
    if "original_attempt" in original:
        return {"schema_version": 2, "check": name, "tested_manifest_sha256": evidence_hash(source_manifest),
            "target_manifest_sha256": evidence_hash(target_manifest), "original_attempt": original["original_attempt"],
            "review": review, "standalone": None}
    return {"schema_version": 1, "check": name, "tested": source_manifest["candidate"], "target": target_manifest["candidate"],
            "source_receipt_sha256": digest(source_output / "receipt.json"), "review": review, "standalone": standalone}


def complete_direct_pass(name, original, command, environment):
    return (original.get("status") == "passed" and type(original.get("exit_code")) is int
            and original["exit_code"] == 0 and original.get("command") == command
            and not original.get("inherited") and "evidence_transfer" not in original
            and original.get("execution") != "ci-hosted"
            and original.get("execution_environment") == environment
            and original.get("duration_seconds") is not None
            and ("original_attempt" not in original or original.get("capture_status") == "recorded")
            and (not is_live(name) or bool(original.get("environments"))
                 and ("original_attempt" not in original or original.get("environment_evidence") == "recorded")))


def prepare_reviews(output, sources, request_path):
    """Write unsigned batch review inputs without transferring any evidence."""
    output, request_path = output.resolve(), request_path.resolve()
    drafts_path = request_path.with_name(request_path.stem + "-reviews")
    if request_path.exists() or drafts_path.exists():
        raise ValueError("review preparation requires new request and draft paths")
    with acceptance_lock(output), ExitStack() as stack:
        target = EvidenceCandidate(output)
        candidates, unavailable = [], []
        for path in dict.fromkeys(Path(path).resolve() for path in sources):
            if path == output:
                unavailable.append(f"{path}: source and target must be distinct")
                continue
            try:
                stack.enter_context(acceptance_lock(path, shared=True))
                candidates.append(EvidenceCandidate(path))
            except (ValueError, OSError, KeyError) as error:
                unavailable.append(f"{path}: {error}")
        items, drafts, pairs = [], [], {}
        for name, command in sorted(target.context["commands"].items()):
            if not command or not transfer_target_open(name, target.receipt["checks"][name]):
                continue
            skipped = list(unavailable)
            for source in candidates:
                try:
                    command, original = batch_guard(target.root, target.receipt, source.root, source.receipt, name,
                                                    target.context, source.context)
                    refusals = transfer_scope_refusals(name, source.receipt["source_fingerprint"],
                        target.receipt["source_fingerprint"], source.entries, target.entries)
                    if refusals:
                        raise ValueError("; ".join(refusals))
                    if not complete_direct_pass(name, original, command_identity(command, target.root), source.receipt["environment"]):
                        raise ValueError("no complete original direct PASS")
                except (ValueError, KeyError) as error:
                    skipped.append(f"{source.output}: {error}")
                    continue
                if source.output not in pairs:
                    pairs[source.output] = batch_diff(source.manifest, target.manifest, source.root, source.receipt,
                                                     target.root, target.receipt)
                diff = pairs[source.output]
                draft = batch_review_draft(name, original, source.output, source.manifest, target.manifest)
                draft["review"]["unchanged_scope"] = "Review required: " + json.dumps({
                    "source_changes": list(diff["source_changes"]), "asset_changes": diff["asset_changes"]}, sort_keys=True)
                items.append({"check": name, "source": str(source.output), "attempt": original.get("original_attempt"), "review": None})
                drafts.append(bounded_batch(draft))
                break
            else:
                print(f"REVIEW-SKIP {name}: " + ("; ".join(skipped) or "no source candidates"), flush=True)
        if not items:
            return None
        request = bounded_batch({"schema_version": 1, "target": transfer_candidate(target.receipt), "checks": items})
        drafts_path.mkdir(mode=0o700)
        drafts_path.chmod(0o700)
        artifacts = [(drafts_path / f"{index:04d}.json", draft) for index, draft in enumerate(drafts, 1)]
        for path, document in [*artifacts, (request_path, request)]:
            fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
            os.fchmod(fd, 0o600)
            with os.fdopen(fd, "w") as stream:
                json.dump(document, stream, sort_keys=True, indent=2)
        for path, draft in artifacts:
            print(f"REVIEW-DRAFT {draft['check']} path={path}", flush=True)
        print(f"REVIEW-REQUEST path={request_path} checks={len(items)}", flush=True)
        return request


def transfer_result(transfer, copied, batch_id):
    hashes = transfer["artifacts"]
    return {"status": "passed", "exit_code": 0, "command": transfer["command"], "log": copied["log"],
        "log_sha256": hashes["log"], "inherited": True, "execution": "inherited", "from_log_sha256": hashes["log"],
        ("from_attempt_sha256" if transfer["schema_version"] == 2 else "from_receipt_sha256"):
            hashes["attempt" if transfer["schema_version"] == 2 else "receipt"],
        "evidence_transfer": transfer, "evidence_files": copied,
        **({"transfer_batch_sha256": batch_id} if batch_id is not None else {}),
        **{key: transfer[key] for key in ("execution_environment", "environments", "duration_seconds")}}


def batch_committed(receipt, names, batch_id):
    return all(receipt["checks"].get(name, {}).get("transfer_batch_sha256") == batch_id
               and receipt["checks"][name].get("status") == "passed" for name in names)


@contextmanager
def batch_locks(output, sources, names, batch_id):
    try:
        with ExitStack() as stack:
            for path in sorted(sources | {output}, key=str):
                stack.enter_context(acceptance_lock(path, shared=path != output))
            yield
    except Exception as error:
        # A retry may encounter a subsequently rerun/busy source. Its earlier commit is still a fact.
        try:
            committed = batch_committed(read_transfer_json(output / "receipt.json"), names, batch_id)
        except (ValueError, OSError, KeyError):
            committed = False
        if committed and "committed" not in str(error):
            print(f"BATCH state=committed retry_validation=failed batch={batch_id}", flush=True)
            raise ValueError("batch already committed; retry validation could not complete") from error
        raise


def transfer_batch(output, request_path, plan=False):
    """Validate once under ordered locks, then publish one receipt replacement."""
    output, request_path = output.resolve(), request_path.resolve()
    request_sha = digest(request_path)
    document, items = batch_request(request_path)
    sources = {item["source"] for item in items}
    if output in sources:
        raise ValueError("batch source and target must be distinct")
    # Review bytes, rather than mutable carrier receipts, identify new-attempt retries.
    identities, reviews = [], {}
    for item in items:
        descriptor = item["review"]
        if descriptor is not None:
            if digest(descriptor["path"]) != descriptor["sha256"]:
                raise ValueError("batch review changed")
            reviews[item["check"]] = read_transfer_json(descriptor["path"])
        elif not plan:
            raise ValueError("batch apply requires bound authorized reviews")
        identities.append({"check": item["check"], "source": str(item["source"]), "attempt": item["attempt"],
                           "review_sha256": None if descriptor is None else descriptor["sha256"]})
    batch_id = evidence_hash({"target": document["target"], "checks": sorted(identities, key=lambda value: value["check"])})
    names = [item["check"] for item in items]
    with batch_locks(output, sources, names, batch_id):
        snapshots = {}
        for path in sorted(sources | {output}, key=str):
            snapshots[path] = EvidenceCandidate(path)
            bounded_batch(snapshots[path].manifest)
        target = snapshots[output]
        root, receipt, target_manifest, target_context = target.root, target.receipt, target.manifest, target.context
        if document["target"] != transfer_candidate(receipt):
            raise ValueError("batch target candidate binding changed")
        if not plan and batch_committed(receipt, names, batch_id):
            if digest(request_path) != request_sha:
                raise ValueError("batch request changed during validation")
            print(f"BATCH state=committed retry=true batch={batch_id} receipt={output / 'receipt.json'}", flush=True)
            return 0
        if any(receipt["checks"].get(name, {}).get("transfer_batch_sha256") for name in names):
            raise ValueError("batch conflicts with committed transfer references")
        table = {evidence_hash(target_manifest): target_manifest}
        pairs, decisions, prepared = {}, [], []
        for item in items:
            name, source_output = item["check"], item["source"]
            source_candidate = snapshots[source_output]
            source_root, source = source_candidate.root, source_candidate.receipt
            entries, manifest, source_context = source_candidate.entries, source_candidate.manifest, source_candidate.context
            command, original = batch_guard(root, receipt, source_root, source, name, target_context, source_context)
            if item["attempt"] != original.get("original_attempt"):
                raise ValueError("batch current original attempt reference changed")
            if "original_attempt" in original:
                if is_live(name) and original.get("environment_evidence") != "recorded":
                    raise ValueError("batch physical attempt lacks recorded environment")
            source_sha = evidence_hash(manifest)
            table[source_sha] = manifest
            if source_output not in pairs:
                pairs[source_output] = batch_diff(manifest, target_manifest, source_root, source, root, receipt)
            review = reviews.get(name)
            standalone = review.get("standalone") if isinstance(review, dict) else None
            if plan:
                if standalone is not None:
                    if not isinstance(standalone, dict) or set(standalone) != {"native", "launch", "log"} or original["status"] != "pending":
                        raise ValueError("invalid standalone batch planning evidence")
                    files = {}
                    for role, descriptor in standalone.items():
                        if not isinstance(descriptor, dict) or set(descriptor) != {"path", "sha256"} or not isinstance(descriptor["path"], str):
                            raise ValueError("invalid standalone artifact declaration")
                        files[role] = (item["review"]["path"].parent / descriptor["path"]).resolve()
                        if digest(files[role]) != descriptor["sha256"]:
                            raise ValueError("standalone original artifact changed")
                    standalone_result(source_root, source, name, command, files, entries=entries)
                elif (original["status"] != "passed" or type(original.get("exit_code")) is not int
                      or original["exit_code"] != 0 or original.get("command") != command_identity(command, root)
                      or original.get("execution_environment") != source["environment"]
                      or is_live(name) and not original.get("environments")):
                    raise ValueError("batch plan requires an original direct PASS")
                draft = batch_review_draft(name, original, source_output, manifest, target_manifest, standalone)
                decisions.append({"check": name, "source": str(source_output), "tested_manifest_sha256": source_sha,
                                  "attempt": item["attempt"], "review_draft": draft})
            else:
                transfer, files = prepare_transfer(target, source_candidate, name, item["review"]["path"], review)
                if transfer["artifacts"]["review"] != item["review"]["sha256"]:
                    raise ValueError("batch review changed during validation")
                prepared.append((name, command, transfer, files))
        report = bounded_batch({"schema_version": 1, "target_manifest_sha256": evidence_hash(target_manifest),
            "manifests": table, "pairs": [{"source": str(path), "tested_manifest_sha256": evidence_hash(snapshots[path].manifest),
                "target_manifest_sha256": evidence_hash(target_manifest), **value} for path, value in pairs.items()], "checks": decisions})
        if digest(request_path) != request_sha or any(item["review"] is not None and
            digest(item["review"]["path"]) != item["review"]["sha256"] for item in items):
            raise ValueError("batch request or review changed during validation")
        if plan:
            print(json.dumps(report, sort_keys=True), flush=True)
            return report
        def verify_inputs():
            if digest(request_path) != request_sha or any(digest(item["review"]["path"]) != item["review"]["sha256"] for item in items):
                raise ValueError("batch request or review changed during copy")
        return apply_transfers(target, prepared, batch_id, verify_inputs)


def reuse_isolated_tests(output, sources):
    """Reuse original profile/VM PASS results under the isolated-tests or harness policy."""
    output = output.resolve()
    with acceptance_lock(output), ExitStack() as stack:
        target = EvidenceCandidate(output)
        receipt, required = target.receipt, target.context["commands"]
        if receipt.get("superseded"):
            return []
        open_checks = [name for name in sorted(required) if required[name] and name.startswith(("profile:", "vm:"))
                       and transfer_target_open(name, receipt["checks"][name])]
        candidates = []
        for path in dict.fromkeys(Path(path).resolve() for path in sources):
            if path == output or not open_checks:
                continue
            try:
                stack.enter_context(acceptance_lock(path, shared=True))
                candidate = EvidenceCandidate(path)
            except (ValueError, OSError, KeyError) as error:
                print(f"REUSE-SKIP candidate {path.parent.name if path.name == 'acceptance' else path.name}: {error}", flush=True)
                continue
            if not candidate.receipt.get("superseded"):
                candidates.append(candidate)
        reviews = Path(stack.enter_context(tempfile.TemporaryDirectory(prefix=".reuse-", dir=output)))
        prepared, reused = [], []
        tiers = receipt_tiers(target.root, receipt)
        for name in open_checks:
            skipped = []
            for source in candidates:
                original = source.receipt["checks"].get(name, {})
                label = source.output.parent.name if source.output.name == "acceptance" else source.output.name
                if original.get("status") != "passed":
                    continue  # Nothing to reuse; not a diagnostic.
                try:
                    require_target_placement(tiers, name, original.get("environments"))
                    command, _ = batch_guard(target.root, receipt, source.root, source.receipt, name, target.context, source.context)
                    refusals = transfer_scope_refusals(name, source.receipt["source_fingerprint"], receipt["source_fingerprint"],
                                                       source.entries, target.entries)
                    if refusals:
                        raise ValueError("; ".join(refusals))
                    if source.receipt["release_files"] != receipt["release_files"]:
                        release_import_binding(target.root, receipt, source.root, source.receipt, revisions=True)
                except (ValueError, KeyError) as error:
                    skipped.append(f"{label}: {error}")
                    continue
                if ("original_attempt" not in original or not complete_direct_pass(
                        name, original, command_identity(command, target.root), source.receipt["environment"])):
                    skipped.append(f"{label}: no complete original direct PASS")
                    continue
                changed = isolated_test_changes(target.root, name, source.manifest, target.manifest)
                policy_review = isolated_tests_review
                if changed is None:
                    changed = harness_only_changes(target.root, name, source.manifest, target.manifest)
                    policy_review = harness_only_review
                if changed is None:
                    skipped.append(f"{label}: changes reach this check's inputs")
                    continue
                review = {"schema_version": 2, "check": name, "tested_manifest_sha256": evidence_hash(source.manifest),
                          "target_manifest_sha256": evidence_hash(target.manifest),
                          "original_attempt": original["original_attempt"], "review": policy_review(changed), "standalone": None}
                review_path = reviews / (uuid.uuid4().hex + ".json")
                with private_file(review_path, "w") as stream:
                    stream.write(json.dumps(review, sort_keys=True))
                transfer, files = prepare_attempt_transfer(target, source, name, review_path, review)
                prepared.append((name, command, transfer, files))
                reused.append((name, str(source.output), len(changed)))
                break
            else:
                if skipped:
                    print(f"REUSE-SKIP {name}: " + "; ".join(skipped), flush=True)
        if prepared:
            policies = {name: transfer["review"]["authorization_reference"] for name, _, transfer, _ in prepared}
            batch_id = evidence_hash({"policy": ISOLATED_TESTS_POLICY if set(policies.values()) == {ISOLATED_TESTS_POLICY} else policies,
                                      "target": transfer_candidate(receipt),
                                      "checks": [[name, transfer["artifacts"]["attempt"]] for name, _, transfer, _ in prepared]})
            apply_transfers(target, prepared, batch_id)
            for name, source, count in reused:
                print(f"REUSE {name} from={source} policy={policies[name]} changed_files={count}", flush=True)
        return reused


def apply_transfers(target, prepared, batch_id=None, verify_inputs=None):
    """Stage, rehash and validate all evidence, then publish exactly one receipt."""
    output, root, receipt = target.output, target.root, target.receipt
    tiers = receipt_tiers(root, receipt)
    names = [name for name, _, _, _ in prepared]
    staging = Path(tempfile.mkdtemp(prefix=".transfer-", dir=output))
    staging.chmod(0o700)
    promoted, committed = [], False
    incoming, copied_cache = copy.deepcopy(receipt), {}
    try:
        for name, command, transfer, files in prepared:
            copied = {}
            for role, path in files.items():
                sha = transfer["artifacts"][role]
                key = (role, sha)
                if key not in copied_cache:
                    destination = staging / ("transfer-" + uuid.uuid4().hex + "-" + role)
                    with private_file(destination, "wb") as stream:
                        if isinstance(path, bytes):
                            stream.write(path)
                        else:
                            with path.open("rb") as original_file:
                                shutil.copyfileobj(original_file, stream)
                        stream.flush()
                        os.fsync(stream.fileno())
                    if digest(destination) != sha:
                        raise ValueError("transfer evidence changed during copy")
                    copied_cache[key] = destination.name
                copied[role] = copied_cache[key]
            result = transfer_result(transfer, copied, batch_id)
            validate_transferred_result(staging, receipt, name, result, command, root)
            counts, reason, _ = pass_counts(staging, name, result, tier=tiers.get(name))
            if not counts:
                raise ValueError(f"{name}: transferred evidence is not a complete PASS: {reason}")
            incoming["checks"][name] = result
        if verify_inputs is not None:
            verify_inputs()
        for path in staging.iterdir():
            destination = output / path.name
            os.link(path, destination)  # Exclusive publication; never overwrite another invocation's artifact.
            promoted.append(destination)
        sync_directory(output)
        try:
            save(output, incoming)
            committed = True
        except Exception:
            # replace may have succeeded before directory fsync raised. Preserve all referenced bytes.
            try:
                saved = read_transfer_json(output / "receipt.json")
                committed = all(saved["checks"].get(name) == incoming["checks"][name] for name in names)
            except (OSError, ValueError, KeyError):
                committed = None  # Unknown replacement outcome must preserve potentially referenced artifacts.
            raise
        if batch_id is not None:
            event(output, "evidence-transfer-batch", batch_sha256=batch_id, checks=sorted(names), state="committed")
            print(f"BATCH state=committed retry=false batch={batch_id} receipt={output / 'receipt.json'}", flush=True)
        else:
            name, _, transfer, _ = prepared[0]
            event(output, "evidence-transfer", check=name, execution="inherited", evidence_transfer=transfer)
            print(f"TRANSFERRED {name} execution=inherited receipt={output / 'receipt.json'}", flush=True)
        return 0
    except Exception as error:
        if committed is not False:
            state = "committed" if committed else "unknown"
            kind = "BATCH" if batch_id is not None else "TRANSFER"
            print(f"{kind} state={state} capture=failed receipt={output / 'receipt.json'}", flush=True)
            raise ValueError(f"transfer commit state {state}; artifacts preserved after capture or durability failure") from error
        for path in promoted:
            path.unlink()
        sync_directory(output)
        raise
    finally:
        shutil.rmtree(staging)  # Only this invocation's newly-created directory.


def supersede(output):
    _, receipt = load_bound(output)
    receipt["superseded"] = True
    receipt["superseded_at"] = datetime.now(timezone.utc).isoformat()
    save(output, receipt)
    event(output, "candidate-superseded", source_fingerprint=receipt["source_fingerprint"])
    return 0


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="action", required=True)
    placement = sub.add_parser("placement", help="resolve a core catalog check's local lease tier")
    placement.add_argument("check")
    hosted_tier = sub.add_parser("hosted-tier", help="print the lease tier of a hosted release job: runner or vm")
    hosted_tier.add_argument("check")
    prep = sub.add_parser("prepare", help="retain an immutable source/artifact candidate")
    prep.add_argument("--version", required=True)
    prep.add_argument("--output", type=Path, required=True)
    prep.add_argument("--prepared", type=Path, help="import bound CI sources/assets without rebuilding")
    run = sub.add_parser("run", help="run pending checks; each live retry acquires fresh VMs")
    run.add_argument("--output", type=Path, required=True)
    add_slot_arguments(run)
    run.add_argument("--with-vms", action="store_true", help="also run optional VM smoke and profile checks")
    run.add_argument("--only", action="append", default=[])
    run.add_argument("--rerun", action="store_true")
    run.add_argument("--first", action="append", default=[], help="prioritize a check/family after required local gates")
    run.add_argument("--exclude", action="append", default=[], help="leave excluded checks incomplete")
    pre = sub.add_parser("preflight", help="read-only obligations and prerequisites; never packages or authenticates")
    pre.add_argument("--output", type=Path, help="inspect a bound frozen receipt instead of the worktree")
    pre.add_argument("--only", action="append", default=[])
    pre.add_argument("--with-vms", action="store_true", help="also select optional VM smoke and profile checks")
    pre.add_argument("--exclude", action="append", default=[])
    pre.add_argument("--broker-status", type=Path, help="already-collected public broker JSON; no live query")
    pre.add_argument("--external-readiness", type=Path, help="JSON obligation IDs mapped to available/unavailable/unknown")
    add_slot_arguments(pre)
    pre.add_argument("--types", nargs="+", default=[], help="environment types being considered; planning inputs only")
    imp = sub.add_parser("import", help="explicitly inherit named passing evidence between bound candidates")
    imp.add_argument("--output", type=Path, required=True)
    imp.add_argument("--from", dest="source_output", type=Path, required=True)
    imp.add_argument("--check", action="append", required=True)
    imp.add_argument("--allow-other-profile-tests", action="store_true", help="allow only changes to other shipped profiles' test files")
    transferred = sub.add_parser("transfer", help="accept one reviewed, target-bound original PASS as inherited coverage")
    transferred.add_argument("--output", type=Path, required=True)
    transferred.add_argument("--from", dest="source_output", type=Path)
    transferred.add_argument("--check", help="one exact declared executable check")
    transferred.add_argument("--review", type=Path, help="target-bound public review declaration JSON")
    transferred.add_argument("--batch", type=Path, help="bound batch request JSON; exclusive with single-check flags")
    transferred.add_argument("--plan", action="store_true", help="print shared manifests, diffs and unsigned review drafts for --batch")
    reviews = sub.add_parser("prepare-reviews", help="draft unsigned batch requests for open checks with original PASS evidence")
    reviews.add_argument("--output", type=Path, required=True)
    reviews.add_argument("--from", dest="sources", type=Path, action="append", required=True, help="earlier candidate; first match wins")
    reviews.add_argument("--request", type=Path, required=True, help="new request JSON path; drafts go beside it")
    reuse = sub.add_parser("reuse", help="transfer profile/VM PASS results under isolated-test or harness-only policies")
    reuse.add_argument("--output", type=Path, required=True)
    reuse.add_argument("--from", dest="sources", type=Path, action="append", required=True, help="earlier candidate; first match wins")
    retry = sub.add_parser("retry", help="rerun one failed check; a running collector queues it beside its other lanes")
    retry.add_argument("--output", type=Path, required=True)
    add_slot_arguments(retry)
    retry.add_argument("check")
    superseded = sub.add_parser("supersede", help="retain original evidence and explicitly retire this candidate")
    superseded.add_argument("--output", type=Path, required=True)
    deferred = sub.add_parser("defer-external", help="record authorized external deferrals; execution stays not-run")
    deferred.add_argument("--output", type=Path, required=True)
    deferred.add_argument("--obligation", action="append", required=True, help="exact declared external obligation ID")
    deferred.add_argument("--reason", required=True, help="public reason for deferring these external checks")
    deferred.add_argument("--authorization-reference", required=True, help="public reference to explicit operator authorization")
    args = parser.parse_args()
    if args.action == "hosted-tier":
        # A hosted job places its check at the full-level tier, the one source of the runner exception.
        declaration = check_declarations(ROOT, profile_inventory(ROOT)).get(args.check, {})
        print("runner" if resolve_tier(declaration, "full", args.check) == "runner" else "vm")
        return 0
    if args.action == "placement":
        declarations = check_declarations(ROOT, {})
        if args.check not in declarations:
            parser.error("unknown core check")
        tier = resolve_tier(declarations[args.check])
        print(local_lease_tier(tier))
        return 0
    if args.action == "preflight":
        report = preflight(args.output.resolve() if args.output else None, args.only, args.exclude,
                           args.broker_status, args.external_readiness, selected_slots(args), args.types, args.with_vms)
        return 1 if report["capacity_summary"]["planning"] == "insufficient" else 0
    output = args.output.resolve()
    if output == ROOT or (ROOT in output.parents and ROOT / ".build" not in output.parents):
        parser.error("output must be under .build or outside the source checkout")
    if args.action == "prepare":
        if not args.version or any(c not in "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._+-" for c in args.version):
            parser.error("unsafe version")
        prepare(output, args.version, args.prepared.resolve() if args.prepared else None)
        return 0
    if args.action == "import":
        with acceptance_lock(output), acceptance_lock(args.source_output.resolve(), shared=True):
            return import_evidence(output, args.source_output.resolve(), args.check, args.allow_other_profile_tests)
    if args.action == "transfer":
        if args.batch:
            if args.source_output or args.check or args.review:
                parser.error("--batch is mutually exclusive with --from, --check and --review")
            result = transfer_batch(output, args.batch, args.plan)
            return 0 if args.plan else result
        if args.plan or not all((args.source_output, args.check, args.review)):
            parser.error("transfer requires --batch or all of --from, --check and --review; --plan requires --batch")
        with acceptance_lock(output), acceptance_lock(args.source_output.resolve(), shared=True):
            return transfer_evidence(output, args.source_output.resolve(), args.check, args.review.resolve())
    if args.action == "reuse":
        reuse_isolated_tests(output, args.sources)
        return 0
    if args.action == "prepare-reviews":
        prepare_reviews(output, args.sources, args.request)
        return 0
    if args.action == "supersede":
        with acceptance_lock(output):
            return supersede(output)
    if args.action == "defer-external":
        with acceptance_lock(output):
            return defer_external(output, args.obligation, args.reason, args.authorization_reference)
    if args.action == "retry":
        reply = control_request(output, {"action": "retry", "check": args.check})
        if reply is not None:
            print(reply["reason"], flush=True)
            return 0 if reply["accepted"] else 1
        args.only, args.rerun, args.first, args.exclude, args.with_vms = [args.check], False, [], [], False
    with acceptance_lock(output), control(output):
        return run_checks(output, selected_slots(args), args.only, args.rerun, args.first, args.exclude, args.with_vms)


def subprocess_failure_message(error):
    # Only fixed collector argv may be printed in full; never print shell
    # programs, environment assignments, arbitrary arguments or subprocess output.
    command = error.cmd
    known = (["bash", "tests/helpers/source-files.sh", ".", "--include-client-aliases"],
             ["bash", "dev/test-profiles.sh", "--e2e", "--list"], ["go", "version"])
    if not isinstance(command, (list, tuple)) or list(command) not in known:
        executable = command[0] if isinstance(command, (list, tuple)) and command else None
        command = [executable if executable in ("bash", "go", "python3") else "<executable redacted>",
                   "<arguments redacted>"]
    return f"CalledProcessError: command={json.dumps(command)} exit_code={error.returncode}"


if __name__ == "__main__":
    for signum in (signal.SIGINT, signal.SIGTERM):
        signal.signal(signum, lambda signum, frame: STOP.set())
    try:
        sys.exit(main())
    except (ValueError, KeyError, OSError, subprocess.SubprocessError) as error:
        message = str(error) if isinstance(error, (ValueError, KeyError)) else type(error).__name__
        if isinstance(error, subprocess.CalledProcessError):
            message = subprocess_failure_message(error)
        print(f"release-acceptance: {message}", file=sys.stderr)
        sys.exit(2)
