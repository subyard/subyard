#!/usr/bin/env bash
# Host-free release orchestration, binding and recovery contracts.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PYTHONDONTWRITEBYTECODE=1 python3 -B "$ROOT/tests/helpers/hosted-diagnostics-test.py"
PYTHONDONTWRITEBYTECODE=1 python3 -B - "$ROOT" <<'PY'
import base64
import copy
import hashlib
import importlib.util
import io
import itertools
import json
import os
import re
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest
import zipfile
import zlib
from unittest.mock import patch
from contextlib import redirect_stdout

ROOT = Path(sys.argv[1])
sys.argv = [sys.argv[0]]
spec = importlib.util.spec_from_file_location("publication", ROOT / "dev/release-publication.py")
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)

# A fixture lane controller: one clean lease recorded with the collector's lane ID, as the real client prints it.
LANE_CONTROLLER = r"""#!/bin/bash
slot="$(printf 'slot-%03d' "${@: -1}")"
record() { printf 'E2E_LEASE lane=%s run=0123abcd slot=%s event=%s\n' "$SUBYARD_E2E_LANE" "$slot" "$*"; }
record request
printf 'E2E lease: yard=sample project=p run=0123abcd purpose=t slot=%s type=subyard-pair vms=2 base=%064d\n' "$slot" 0
record grant type=subyard-pair vms=2 base="$(printf %064d 0)"
record release exit_code=0
"""
FIXTURE_LANE = "0123456789abcdef" * 2
LANE_HEADER = f"E2E_LANE id={FIXTURE_LANE}\n"


def lease_record(event, run="0f1c7e00", slot=2):
    return f"E2E_LEASE lane={FIXTURE_LANE} run={run} slot=slot-{slot:03d} event={event}\n"


# A collected lane log: the collector's lane header and the lane's own clean lease on slot 1.
LANE_LOG = (LANE_HEADER + "".join(lease_record(event, "0123abcd", 1) for event in
            ("request", "grant type=subyard-pair vms=2 base=" + "b" * 64, "release exit_code=0"))
            + "synthetic passing evidence fixture\n")


# Two clean leases on slot 1 whose typed grants are D, then B: environments keep grant order.
TWO_GRANTS_LOG = LANE_HEADER + "".join(lease_record(event, run, 1) for run, base in (("0123abcd", "d" * 64), ("0123abce", "b" * 64))
                                       for event in ("request", "grant type=subyard-pair vms=2 base=" + base, "release exit_code=0"))
TWO_GRANTS = [{"type": "subyard-pair", "vm_count": 2, "base_fingerprint": base * 64} for base in ("d", "b")]


def clean_lease(run="0f1c7e00", staged=(1, 2), base="b" * 64, middle=""):
    """A standalone controller's own lease on slot 2 with every staged VM cleaned before release."""
    return (lease_record("request", run) + lease_record(f"grant type=subyard-pair vms=2 base={base}", run) + "".join(lease_record(f"work vm={vm}", run) for vm in staged) + middle
            + "".join(lease_record(f"cleaned vm={vm} exit_code=0", run) for vm in staged) + lease_record("release exit_code=0", run))


def fixture(directory, lanes=(), external_required=None, inventory_entries=0, optional_vms=False, current_contract=True,
            manifest_sources=False, split_catalog=False, tiered=False):
    root = directory / "source"
    if split_catalog or tiered:
        # A split-covered full check that requires one sibling check of the same candidate.
        (root / "dev/e2e").mkdir(parents=True)
        (root / "dev/e2e/release-vm-checks.json").write_text(json.dumps({"schema_version": 2 if tiered else 1, "checks": [
            {"id": "p0-full", "command": ["bash", "dev/e2e/release-vm-check.sh", "--split-covered"],
             "requires": ["p0-split"], "timeout_seconds": 60},
            {"id": "p0-split", "command": ["bash", "dev/e2e/release-vm-check.sh"], "timeout_seconds": 60}]}))
    for name in ("dev/agent-e2e.sh", "config/profiles/test-vms-client/skills/subyard-test-vms/client.sh", "scripts/lib/runtime.sh", "tests/helpers/source-files.sh"):
        target = root / name
        target.parent.mkdir(parents=True, exist_ok=True)
        shutil.copy2(ROOT / name, target)
    (root / ".gitignore").write_text("/.build/\n/private/\n/.subyard-acceptance/\n")
    (root / "untracked-public.txt").write_text("frozen input\n")
    if inventory_entries:
        inventory = root / "config/inventory"
        inventory.mkdir(parents=True)
        for index in range(inventory_entries):
            (inventory / f"source-{index:04}.txt").write_text(str(index))
    (root / "dev/test-profiles.sh").write_text("#!/bin/bash\nprintf 'runner\\tsample\\tconfig/profiles/sample/tests/e2e/acceptance.sh\\n'\n")
    profile = root / "config/profiles/sample/tests/e2e"
    profile.mkdir(parents=True)
    (profile / "acceptance.sh").write_text(LANE_CONTROLLER)
    if tiered:
        (profile / "acceptance.sh").write_text(LANE_CONTROLLER.replace("record grant type=subyard-pair",
            'if [ "$SUBYARD_E2E_TIER" = vm ]; then kind=subyard-pair; else kind=system-container; fi\n'
            'record grant type=$kind').replace('base="$(printf %064d 0)"', 'base="$(printf %064d 0)" image=debian-13 arch=arm64'))
        (profile / "acceptance-lanes.json").write_text(json.dumps({"schema_version": 1, "tier": "system-container"}))
    if lanes:
        (profile / "acceptance-lanes.json").write_text(json.dumps({"schema_version": 1, "lanes": [
            {"id": lane, "arguments": ["--lane", lane]} for lane in lanes]}))
    external = {"id": "fixture-external", "description": "fixture obligation", "required_inputs": ["fixture account"]}
    if external_required is not None:
        external["required"] = external_required
    (profile / "external-obligations.json").write_text(json.dumps({"schema_version": 1, "obligations": [external]}))
    (root / "dev/package-engine.sh").write_text("#!/bin/bash\necho 'must not repackage'; exit 99\n")
    if current_contract:
        # Pinned candidate code declares CI-counted checks and release levels; release.yml is the reviewed policy.
        (root / ".github/workflows").mkdir(parents=True)
        shutil.copy2(ROOT / ".github/workflows/release.yml", root / ".github/workflows/release.yml")
        if not optional_vms:
            (root / "dev/release-acceptance.py").write_text("CI_PREPARED_CHECKS = {}\n")
        (root / "dev/release-publication.py").write_text("def release_level():\n    pass\n" +
                                                         ("def expand_manifests():\n    pass\n" if manifest_sources else ""))
    prepared = directory / "prepared"
    prepared.mkdir()
    assets = prepared / "assets"
    assets.mkdir()
    version = "1.2.3"
    names = ["subyard-install.sh", "subyard-install-runtime-release.sh", "subyard-install-runtime-release.sh.sha256",
             f"subyard-{version}-yard-rpc-v1.tar.gz", f"subyard-{version}-yard-rpc-v1.tar.gz.sha256"]
    for arch in ("amd64", "arm64"):
        for artifact in (f"yard-{version}-linux-{arch}", f"subyard-{version}-linux-{arch}.tar.gz"):
            names += [artifact, artifact + ".sha256", artifact + ".manifest.json", artifact + ".provenance.json"]
    for name in names:
        (assets / name).write_text("prepared exact CI bytes: " + name + "\n")
    for name in names:
        if name.endswith(".sha256"):
            artifact = name.removesuffix(".sha256")
            (assets / name).write_text(m.a.digest(assets / artifact) + "  " + artifact + "\n")
        if name.endswith(".provenance.json"):
            artifact = name.removesuffix(".provenance.json")
            (assets / name).write_text(json.dumps({"schemaVersion": 1, "artifact": artifact,
                "sha256": m.a.digest(assets / artifact), "version": version, "sourceRevision": "a" * 40}))
    if optional_vms:
        shutil.copy2(ROOT / "dev/release-acceptance.py", root / "dev/release-acceptance.py")
        shutil.copy2(ROOT / "dev/test_declarations.py", root / "dev/test_declarations.py")
    m.a.bundle(root, prepared / "source.tar.gz")
    identity = {"schema_version": 1, "candidate_id": "r123-a1", "repository": m.REPOSITORY,
        "version": version, "commit": "a" * 40, "source_fingerprint": m.a.source_fingerprint(root),
        "source_archive_sha256": m.a.digest(prepared / "source.tar.gz"),
        "release_files": {name: m.a.digest(assets / name) for name in names}}
    m.write_json(prepared / "identity.json", identity)
    return root, prepared, identity


REAL_RELEASE_SCOPE = m.release_scope
REAL_BASELINE_REFUSALS = m.published_upgrade_baseline_refusals
ORDINARY_LEVEL = {"level": "ordinary", "reason": "no migration or update-contract changes since v1.2.2",
                  "baseline": "v1.2.2", "migration_changes": []}


def accepted(directory, prepared, identity, external_passed=True, with_vms=True):
    output = directory / "acceptance"
    with patch.object(m.a, "execution_environment", return_value={"system": "Linux", "machine": "x86_64", "go": "go version fixture"}):
        m.a.prepare(output, identity["version"], prepared)
    root, receipt = m.a.load_bound(output)
    for name, command in m.a.commands(root, identity["version"], receipt["profiles"]).items():
        if command and (with_vms or name == "p0-release-smoke" or not m.a.is_live(name)):
            log = output / (name.replace(":", "-").replace("/", "-") + ".log")
            log.write_text(LANE_LOG if m.a.is_live(name) else "synthetic passing evidence fixture\n")
            receipt["checks"][name] = {"status": "passed", "exit_code": 0, "log": log.name,
                "log_sha256": m.a.digest(log), "command": m.a.command_identity(command, root),
                "execution_environment": receipt["environment"]}
            if m.a.is_live(name):
                receipt["checks"][name].update(slot=1, environments=[{"type": "subyard-pair", "vm_count": 2, "base_fingerprint": "b" * 64}])
                if m.a.tiered_catalog(root):
                    kind = "system-container" if name == "profile:sample" else "subyard-pair"
                    image = m.a.SMOKE_IMAGES.get(name, "debian-13")
                    log.write_text(LANE_LOG.replace("type=subyard-pair", "type=" + kind).replace(
                        "b" * 64, "b" * 64 + f" image={image} arch=arm64"))
                    receipt["checks"][name].update(log_sha256=m.a.digest(log),
                        environments=m.a.grant_environments([(kind, 2, "b" * 64, image, "arm64")]))
    if external_passed:
        for item in receipt["external_obligations"].values():
            item.update({"status": "passed", "evidence_sha256": "c" * 64})
    receipt["release_level"] = ORDINARY_LEVEL
    m.a.save(output, receipt)
    return output, root, m.attestation(output, identity)



def capture_attempts(output, names=None):
    root, receipt = m.a.load_bound(output)
    for name, result in receipt["checks"].items():
        if name == "package" or result["status"] != "passed" or result.get("inherited") or names is not None and name not in names:
            continue
        result.update(termination="exit", capture_status="recorded", duration_seconds=1)
        if m.a.is_live(name):
            result.update(environment_evidence="recorded", cleanup_status="recorded",
                          cleanup={"lease-release": {"exit_code": 0, "duration_seconds": 1}})
        result["original_attempt"] = m.a.completed_attempt(output, root, receipt, name, result)
    m.a.save(output, receipt)
    return root, receipt

CURRENT_POLICY = m.git_blob_sha((ROOT / ".github/workflows/release.yml").read_bytes())


class FakeGitHub:
    repository = m.REPOSITORY
    def __init__(self, identity):
        self.identity = identity
        self.run_repository = self.repository
        self.ref = None
        self.tag = None
        self.release = None
        self.assets = []
        self.data = {}
        self.blobs = {}
        self.calls = []
        self.fail = None
        self.successful_run = True
        self.complete_jobs = True
        self.workflow_revision = "b" * 40
        self.workflow_blob = "e952002eada45e0d6f245fbc61f5403c7325ae5d"
        self.host_free_verify = True
        self.immutable = True
        # Release workflow files by ref: the candidate commit and a default branch at that commit.
        workflow_files = dict(zip(m.WORKFLOW_REF_FILES, (CURRENT_POLICY, "1" * 40, "2" * 40)))
        self.files = {identity["commit"]: workflow_files, "master": dict(workflow_files)}
        self.default_branch = "master"
        self.heads = ["master"]
        self.branch_heads = {"master": identity["commit"]}

    def api(self, path, method="GET", payload=None, missing=False):
        self.calls.append((path, method))
        if path == "git/blobs" and method == "POST":
            content = base64.b64decode(payload["content"], validate=True)
            sha = m.git_blob_sha(content)
            self.blobs[sha] = content
            return {"sha": sha}
        if path == "actions/workflows/release.yml":
            return {"id": 9}
        if path == "contents/.github/workflows/release.yml?ref=" + self.workflow_revision:
            return {"type": "file", "path": ".github/workflows/release.yml", "sha": self.workflow_blob}
        if path == "":
            return {"default_branch": self.default_branch}
        if path == "commits/" + self.identity["commit"] + "/branches-where-head":
            return [{"name": name, "commit": {"sha": self.identity["commit"]}} for name in self.heads]
        if path.startswith("contents/") and "?ref=" in path:
            name, ref = path.removeprefix("contents/").split("?ref=", 1)
            blob = self.files.get(m.urllib.parse.unquote(ref), {}).get(name)
            if blob is None and missing:
                return None
            return {"type": "file", "path": name, "sha": blob}
        if path.startswith("actions/runs/") and path.endswith("/attempts/1"):
            return {"workflow_id": 9, "event": "workflow_dispatch", "status": "completed",
                "conclusion": "success" if self.successful_run else "failure", "run_attempt": 1,
                "repository": {"full_name": self.run_repository}, "head_sha": self.workflow_revision}
        if path.startswith("git/ref/tags/"):
            return copy.deepcopy(self.ref)
        if path.startswith("git/ref/heads/"):
            name = m.urllib.parse.unquote(path.removeprefix("git/ref/heads/"))
            if name in self.files and name != self.identity["commit"]:
                return {"ref": "refs/heads/" + name, "object": {
                    "type": "commit", "sha": self.branch_heads.get(name, self.identity["commit"])}}
            return None if missing else {}
        if path == "commits/" + self.identity["commit"]:
            return {"sha": self.identity["commit"]} if self.identity["commit"] in self.files else None
        if path == "git/tags" and method == "POST":
            self.tag = {"message": payload["message"], "object": {"type": "commit", "sha": payload["object"]}, "sha": "t" * 40}
            return self.tag
        if path == "git/refs" and method == "POST":
            self.ref = {"object": {"type": "tag", "sha": payload["sha"]}}
            self.maybe_fail("ref")
            return self.ref
        if path.startswith("git/tags/"):
            return copy.deepcopy(self.tag)
        if path == "releases" and method == "POST":
            self.release = {**payload, "id": 7, "immutable": False, "html_url": "https://fixture/release"}
            self.maybe_fail("draft")
            return copy.deepcopy(self.release)
        if path == "releases/7" and method == "PATCH":
            self.release.update({"draft": False, "immutable": self.immutable})
            self.maybe_fail("published")
            return copy.deepcopy(self.release)
        if path == "releases/7":
            return copy.deepcopy(self.release)
        if path.startswith("releases/assets/") and method == "DELETE":
            asset_id = int(path.split("/")[-1])
            self.assets = [item for item in self.assets if item["id"] != asset_id]
            return None
        raise AssertionError((path, method, payload))

    def pages(self, path, key=None):
        if path.startswith("actions/runs/") and path.endswith("/jobs"):
            names = ["validate", "native-engine-arm64", "prepare"]
            if self.host_free_verify:
                names.append("host-free-verify")
            if not self.complete_jobs:
                names.remove("native-engine-arm64")
            return [{"name": name, "status": "completed", "conclusion": "success"} for name in names]
        if path == "releases":
            return [copy.deepcopy(self.release)] if self.release else []
        if path == "releases/7/assets":
            return copy.deepcopy(self.assets)
        raise AssertionError(path)

    def upload(self, release_id, path):
        asset_id = len(self.data) + 1
        self.data[asset_id] = path.read_bytes()
        self.assets.append({"id": asset_id, "name": path.name, "state": "uploaded", "size": path.stat().st_size})
        self.maybe_fail("upload")

    def download(self, path, destination):
        destination.write_bytes(self.data[int(path.split("/")[-1])])

    def attestation_blob(self, sha, size):
        self.calls.append(("git/blobs/" + sha, "GET"))
        if sha not in self.blobs:
            raise ValueError("fixture missing attestation blob")
        return self.blobs[sha]

    def maybe_fail(self, point):
        if self.fail == point:
            self.fail = None
            raise ValueError("fixture lost response " + point)


class ReadRetries(unittest.TestCase):
    def test_discover_matches_exact_request_without_event_filter(self):
        workflow_runs = "actions/workflows/release.yml/runs"
        request = "fixture-request"
        match = {"id": 123, "run_attempt": 2, "display_title": "Subyard " + request}
        mismatch = {"id": 456, "run_attempt": 1, "display_title": "Subyard " + request + "-other"}
        listings = {workflow_runs: [mismatch, match], workflow_runs + "?event=workflow_dispatch": []}
        github = m.GitHub()
        with patch.object(github, "pages", side_effect=lambda path, key: listings[path]):
            self.assertEqual(m.discover(github, "release.yml", request), match)
            self.assertIsNone(m.discover(github, "release.yml", "fixture"))
            listings[workflow_runs].append(match.copy())
            self.assertEqual(m.discover(github, "release.yml", request), match)
            listings[workflow_runs].append({**match, "id": 789})
            with self.assertRaisesRegex(ValueError, "ambiguous dispatch identity"):
                m.discover(github, "release.yml", request)

    def test_running_status_deadline_keeps_request_and_resume_guidance(self):
        now = 0
        run = {"id": 123, "run_attempt": 1, "status": "in_progress", "conclusion": None,
               "html_url": "https://fixture/run", "display_title": "Subyard fixture-request"}
        def clock():
            return now
        def sleep(seconds):
            nonlocal now
            now += seconds
        def request(command, **kwargs):
            nonlocal now
            if "workflows/" in command[2]:
                return subprocess.CompletedProcess(command, 0, stdout=json.dumps({"workflow_runs": [run]}), stderr="")
            now += kwargs["timeout"]
            raise subprocess.TimeoutExpired(command, kwargs["timeout"])
        with tempfile.TemporaryDirectory() as raw, patch.object(m.time, "monotonic", side_effect=clock), \
             patch.object(m.time, "sleep", side_effect=sleep), patch.object(m.subprocess, "run", side_effect=request):
            path = Path(raw) / "request.json"
            state = {"request": "fixture-request", "workflow_ref": "master", "dispatch_started": True}
            with self.assertRaisesRegex(ValueError, "^run status unknown; repeat command resumes the same request$"):
                m.dispatch(m.GitHub(), "release.yml", {}, state, path)
            self.assertEqual(json.loads(path.read_text())["status"], "running")
            self.assertEqual(state["run_id"], 123)
            self.assertEqual(state["request"], "fixture-request")
            self.assertLessEqual(now, 120)

    def test_discovery_polls_are_spaced_within_deadline(self):
        now, polls = 0, []
        def clock():
            return now
        def sleep(seconds):
            nonlocal now
            now += seconds
        def discover(*args, **kwargs):
            polls.append(now)
            return None
        with tempfile.TemporaryDirectory() as raw, patch.object(m.time, "monotonic", side_effect=clock), \
             patch.object(m.time, "sleep", side_effect=sleep), patch.object(m, "discover", side_effect=discover):
            state = {"request": "fixture-request", "workflow_ref": "master", "dispatch_started": True}
            with self.assertRaisesRegex(ValueError, "^dispatch outcome unknown"):
                m.dispatch(m.GitHub(), "release.yml", {}, state, Path(raw) / "request.json")
            self.assertGreater(len(polls), 1)
            self.assertTrue(all(right - left >= 2 for left, right in zip(polls, polls[1:])))
            self.assertLessEqual(now, 120)

    def test_deadlines_preserve_discovery_and_rerun_outcome_messages(self):
        for rerun in (False, True):
            now, timeouts = 0, []
            run = {"id": 123, "run_attempt": 1, "status": "completed", "conclusion": "failure",
                   "display_title": "Subyard fixture-request"}
            def clock():
                return now
            def sleep(seconds):
                nonlocal now
                now += seconds
            def request(command, **kwargs):
                nonlocal now
                if command[command.index("--method") + 1] == "POST":
                    return subprocess.CompletedProcess(command, 0, stdout="", stderr="")
                timeout = kwargs["timeout"]
                duration = 0.7 if rerun else 0.6
                now += min(timeout, duration)
                if timeout < duration:
                    timeouts.append(timeout)
                    raise subprocess.TimeoutExpired(command, timeout)
                value = {"workflow_runs": [run] if rerun else []} if "workflows/" in command[2] else run
                return subprocess.CompletedProcess(command, 0, stdout=json.dumps(value), stderr="")
            with self.subTest(rerun=rerun), tempfile.TemporaryDirectory() as raw, \
                 patch.object(m.time, "monotonic", side_effect=clock), \
                 patch.object(m.time, "sleep", side_effect=sleep), \
                 patch.object(m.subprocess, "run", side_effect=request):
                state = {"request": "fixture-request", "workflow_ref": "master", "dispatch_started": True}
                with self.assertRaisesRegex(ValueError, "^rerun outcome unknown" if rerun else "^dispatch outcome unknown"):
                    m.dispatch(m.GitHub(), "release.yml", {}, state, Path(raw) / "request.json")
                self.assertEqual(len(timeouts), 1)
                self.assertTrue(state["dispatch_started"])
                if rerun:
                    self.assertEqual(state["rerun_attempt"], 2)

    def test_expired_deadline_does_not_start_a_request(self):
        with patch.object(m.time, "monotonic", return_value=120), patch.object(m.subprocess, "run") as run:
            with self.assertRaisesRegex(m.GitHubReadDeadline, "deadline"):
                m.GitHub().api("actions/runs/123", retry_until=120)
            run.assert_not_called()

    def test_dispatch_retries_discovery_and_wait_reads_without_repeating_dispatch(self):
        run = {"id": 123, "run_attempt": 1, "status": "completed", "conclusion": "success",
               "html_url": "https://fixture/run", "display_title": "Subyard fixture-request"}
        responses = [(0, None), (1, "HTTP 503"), (0, {"workflow_runs": [run]}),
                     (1, "HTTP 500"), (0, run)]
        def request(command, **kwargs):
            code, value = responses.pop(0)
            return subprocess.CompletedProcess(command, code, stdout=json.dumps(value) if not code else "",
                                               stderr=value if code else "")
        with tempfile.TemporaryDirectory() as raw, patch.object(m.time, "monotonic", return_value=0), \
             patch.object(m.time, "sleep") as sleep, patch.object(m.subprocess, "run", side_effect=request) as requested:
            path = Path(raw) / "request.json"
            state = {"request": "fixture-request", "workflow_ref": "master"}
            self.assertEqual(m.dispatch(m.GitHub(), "release.yml", {}, state, path), run)
            self.assertEqual(json.loads(path.read_text())["status"], "passed")
            commands = [call.args[0] for call in requested.call_args_list]
            self.assertEqual([command[command.index("--method") + 1] for command in commands],
                             ["POST", "GET", "GET", "GET", "GET"])
            self.assertEqual(commands[1], commands[2])
            self.assertEqual(commands[3], commands[4])
            self.assertEqual([call.args[0] for call in sleep.call_args_list], [2, 2])

    def test_wait_reads_recover_but_permanent_errors_and_writes_do_not_retry(self):
        for error, method, retry, expected in (
            ("HTTP 500", "GET", True, 2), ("HTTP 503", "GET", True, 2),
            ("HTTP 429", "GET", True, 2), ("dial tcp: connection reset by peer", "GET", True, 2),
            ("error connecting to api.github.com", "GET", True, 2),
            ("HTTP 408", "GET", True, 1), ("HTTP 403", "GET", True, 1),
            ("HTTP 404", "GET", True, 1), ("HTTP 503", "POST", True, 1),
            ("HTTP 503", "GET", False, 1), ("unknown flag: --fixture", "GET", True, 1)):
            with self.subTest(error=error, method=method, retry=retry), \
                 patch.object(m.time, "monotonic", return_value=0), patch.object(m.time, "sleep") as sleep, \
                 patch.object(m.subprocess, "run", side_effect=[
                     subprocess.CompletedProcess([], 1, stdout="", stderr=error),
                     subprocess.CompletedProcess([], 0, stdout='{"ok":true}', stderr="")]) as run:
                github = m.GitHub()
                if expected == 2:
                    self.assertEqual(github.api("actions/runs/123", method, retry_until=120 if retry else None), {"ok": True})
                else:
                    with self.assertRaises(ValueError):
                        github.api("actions/runs/123", method, retry_until=120 if retry else None)
                self.assertEqual(run.call_count, expected)
                self.assertEqual(sleep.call_args_list, [unittest.mock.call(2)] if expected == 2 else [])

    def test_read_retry_attempts_and_wall_time_are_bounded(self):
        for duration, budget, calls, delays in ((0, 120, 6, [2, 4, 8, 16, 32]),
                                                (20, 120, 5, [2, 4, 8, 16]),
                                                (0, 3, 2, [2]), (0, 6, 2, [2])):
            now = 0
            def clock():
                return now
            def sleep(seconds):
                nonlocal now
                now += seconds
            def request(*args, **kwargs):
                nonlocal now
                self.assertLess(now, budget)
                self.assertLessEqual(kwargs["timeout"], budget - now)
                now += min(duration, kwargs["timeout"])
                raise subprocess.TimeoutExpired(args[0], kwargs["timeout"])
            with self.subTest(duration=duration, budget=budget), \
                 patch.object(m.time, "monotonic", side_effect=clock), \
                 patch.object(m.time, "sleep", side_effect=sleep) as sleeping, \
                 patch.object(m.subprocess, "run", side_effect=request) as run:
                expected_error = "GitHub API failed" if calls == 6 else "GitHub read retry deadline"
                with self.assertRaisesRegex(ValueError, expected_error):
                    m.GitHub().api("actions/runs/123", retry_until=budget)
                self.assertEqual(run.call_count, calls)
                self.assertEqual([call.args[0] for call in sleeping.call_args_list], delays)
                self.assertLessEqual(now, budget)


class Downloads(unittest.TestCase):
    def test_attestation_blob_reads_only_fixed_repository_and_bounded_bytes(self):
        github = m.GitHub()
        for payload, status in ((b"abc", 0), (b"abcd", 0), (b"ab", 0), (b"abc", 1)):
            with self.subTest(payload=payload, status=status), patch.object(m.subprocess, "Popen") as popen:
                process = popen.return_value.__enter__.return_value
                process.stdout = io.BytesIO(payload)
                process.wait.return_value = status
                if payload == b"abc" and status == 0:
                    self.assertEqual(github.attestation_blob("a" * 40, 3), payload)
                else:
                    with self.assertRaises(ValueError):
                        github.attestation_blob("a" * 40, 3)
                self.assertEqual(popen.call_args.args[0], ["gh", "api", github.prefix + "git/blobs/" + "a" * 40,
                    "-H", "Accept: application/vnd.github.raw+json"])
                self.assertEqual(process.kill.called, len(payload) > 3)
        with patch.object(m.subprocess, "Popen") as popen:
            for sha, size in (("../foreign", 3), ("a" * 40, True), ("a" * 40, m.ATTESTATION_BLOB_BYTE_LIMIT + 1)):
                with self.assertRaises(ValueError):
                    github.attestation_blob(sha, size)
            popen.assert_not_called()

    def test_download_media_types(self):
        with tempfile.TemporaryDirectory(prefix="subyard-download-", dir="/tmp") as directory:
            destination = Path(directory) / "download"
            for path, accept in (("actions/artifacts/123/zip", "application/json"),
                                 ("releases/assets/456", "application/octet-stream")):
                with self.subTest(path=path), patch.object(m.subprocess, "run",
                        return_value=subprocess.CompletedProcess([], 0, stderr=b"")) as run:
                    m.GitHub().download(path, destination)
                    self.assertEqual(run.call_args.args[0], ["gh", "api", m.GitHub().prefix + path,
                                                            "-H", "Accept: " + accept])

    def test_download_failure_reports_only_http_status(self):
        with tempfile.TemporaryDirectory(prefix="subyard-download-", dir="/tmp") as directory:
            with patch.object(m.subprocess, "run", return_value=subprocess.CompletedProcess(
                    [], 1, stderr=b"private response detail (HTTP 415)")):
                with self.assertRaises(ValueError) as caught:
                    m.GitHub().download("actions/artifacts/123/zip", Path(directory) / "download")
            self.assertEqual(str(caught.exception),
                             "GitHub download failed HTTP 415; retry with retained candidate")


class Contracts(unittest.TestCase):
    def test_prepared_candidate_counts_ci_preparation_jobs_and_publication_rechecks_policy(self):
        # Changing release.yml requires reviewing that its jobs still run these commands.
        self.assertIn(CURRENT_POLICY, m.CI_COUNTED_POLICIES)
        self.assertEqual(m.CI_COUNTED_POLICIES - set(m.PREPARATION_WORKFLOW_POLICIES), set())
        output = self.directory / "ci-counted"
        with patch.object(m.a, "execution_environment", return_value=self.document["environment"]):
            m.a.prepare(output, self.identity["version"], self.prepared)
        root, receipt = m.a.load_bound(output)
        for name, result in receipt["checks"].items():
            if name in m.a.CI_PREPARED_CHECKS:
                self.assertEqual((result["status"], result["command"]), ("passed", ["ci-prepared", "r123-a1", m.a.CI_PREPARED_CHECKS[name]]))
            elif name != "package" and result["status"] == "pending":
                log = output / (name.replace(":", "-").replace("/", "-") + ".log")
                log.write_text(LANE_LOG if m.a.is_live(name) else "synthetic passing evidence fixture\n")
                receipt["checks"][name] = {"status": "passed", "exit_code": 0, "log": log.name, "log_sha256": m.a.digest(log),
                    "command": m.a.command_identity(m.a.commands(root, receipt["version"], receipt["profiles"])[name], root),
                    "execution_environment": receipt["environment"],
                    **({"slot": 1, "environments": [{"type": "subyard-pair", "vm_count": 2, "base_fingerprint": "b" * 64}]} if m.a.is_live(name) else {})}
        for item in receipt["external_obligations"].values():
            item.update({"status": "passed", "evidence_sha256": "c" * 64})
        m.a.save(output, receipt)
        with redirect_stdout(io.StringIO()), patch.object(m.a, "execution_environment", return_value=receipt["environment"]), \
             patch.object(m.a, "execute") as execute:
            self.assertEqual(m.a.run_checks(output, [1], [], False, with_vms=True), 0)
            execute.assert_not_called()
        document = m.attestation(output, self.identity)
        self.assertEqual({name: result.get("ci_job") for name, result in document["checks"].items() if "ci_job" in result},
                         m.a.CI_PREPARED_CHECKS)
        self.github.workflow_blob = CURRENT_POLICY
        with redirect_stdout(io.StringIO()) as printed:
            self.assertEqual(m.publish_remote(self.github, self.prepared, document, root)["html_url"], "https://fixture/release")
        self.assertIn("PUBLICATION ci_counted=compatibility,local-adapters,shellcheck,verify execution=ci-preparation\n", printed.getvalue())
        self.github.workflow_blob = "e952002eada45e0d6f245fbc61f5403c7325ae5d"
        with patch.object(m, "CI_COUNTED_POLICIES", frozenset()), \
             self.assertRaisesRegex(ValueError, "does not run the counted checks: compatibility,local-adapters,shellcheck,verify"):
            m.publish_remote(self.github, self.prepared, document, root)
        for mutate in (lambda d: d["checks"]["verify"].update(ci_job="prepare"),
                       lambda d: d["checks"]["p0-release-smoke"].update(execution="ci-preparation", ci_job="prepare"),
                       lambda d: d["checks"]["verify"].pop("ci_job")):
            invalid = copy.deepcopy(document)
            mutate(invalid)
            with self.assertRaises(ValueError):
                m.validate_attestation(invalid, self.identity, root)
        for mutate in (lambda r: r["checks"]["verify"].update(command=["ci-prepared", "r999-a1", "host-free-verify"]),
                       lambda r: r["checks"]["p0-release-smoke"].update(execution="ci-preparation", command=["ci-prepared", "r123-a1", "prepare"]),
                       lambda r: r.pop("preparation") and r["checks"]["package"].update(command=["bash"])):
            changed = copy.deepcopy(receipt)
            mutate(changed)
            m.a.save(output, changed)
            with self.assertRaises(ValueError):
                m.a.load_bound(output)
        m.a.save(output, receipt)
        # Counted CI results are not command-bound local evidence for any other candidate.
        _, other = m.a.load_bound(self.output)
        other["checks"]["local-adapters"] = {"status": "pending"}
        m.a.save(self.output, other)
        review = self.directory / "ci-review.json"
        review.write_text(json.dumps({"schema_version": 1, "check": "local-adapters", "tested": m.a.transfer_candidate(receipt),
            "target": m.a.transfer_candidate(other), "source_receipt_sha256": m.a.digest(output / "receipt.json"),
            "review": {"unchanged_scope": "Same inputs", "reason": "Fixture", "authorization_reference": "fixture"}, "standalone": None}))
        with self.assertRaisesRegex(ValueError, "original passing command-bound evidence"):
            m.a.transfer_evidence(self.output, output, "local-adapters", review)

    def test_historical_candidate_code_keeps_local_checks_and_needs_no_release_level(self):
        for name, mutate in (("old-code", None), ("unreviewed-policy", "edit")):
            directory = self.directory / name
            directory.mkdir()
            root, prepared, identity = fixture(directory, current_contract=mutate is not None)
            if mutate:
                release = root / ".github/workflows/release.yml"
                release.write_text(release.read_text() + "# unreviewed\n")
                m.a.bundle(root, prepared / "source.tar.gz")
                identity.update(source_fingerprint=m.a.source_fingerprint(root),
                                source_archive_sha256=m.a.digest(prepared / "source.tar.gz"))
                m.write_json(prepared / "identity.json", identity)
            output = directory / "acceptance"
            with redirect_stdout(io.StringIO()):
                m.a.prepare(output, identity["version"], prepared)
            _, receipt = m.a.load_bound(output)
            self.assertEqual([check for check, result in receipt["checks"].items() if result.get("execution") == "ci-preparation"], [])
            self.assertEqual(receipt["checks"]["verify"], {"status": "pending"})
            self.assertEqual(m.a.source_declares(output / "source", "dev/release-publication.py", "release_level"), mutate is not None)

    def test_preparation_workflow_revision_policies(self):
        current = "e952002eada45e0d6f245fbc61f5403c7325ae5d"
        latest = m.git_blob_sha((ROOT / ".github/workflows/release.yml").read_bytes())
        for blob, host_free in ((current, True), (latest, True)):
            self.github.workflow_blob = blob
            self.github.host_free_verify = host_free
            self.assertEqual(m.verify_run(self.github, "r123-a1")["head_sha"], self.github.workflow_revision)
        for removed in ("bb9852249013520480a165571dac6c604c487e86",
                        "6dd2faac91a1b2f21192f8d5cfd78b670c9081e4",
                        "dcc7d9d2cd7f1f20c41bb7993ffd279af644380f"):
            self.github.workflow_blob = removed
            with self.assertRaisesRegex(ValueError, "unknown preparation workflow policy"):
                m.verify_run(self.github, "r123-a1")
        self.github.workflow_blob = current
        self.github.host_free_verify = False
        with self.assertRaisesRegex(ValueError, "job inventory"):
            m.verify_run(self.github, "r123-a1")
        for host_free in (False, True):
            self.github.workflow_blob = "f" * 40
            self.github.host_free_verify = host_free
            with self.assertRaisesRegex(ValueError, "unknown preparation workflow"):
                m.verify_run(self.github, "r123-a1")
        self.github.workflow_blob = current
        self.github.workflow_revision = "master"
        with self.assertRaisesRegex(ValueError, "workflow revision"):
            m.verify_run(self.github, "r123-a1")
        self.github.workflow_revision = "b" * 40
        api = self.github.api
        for changes in ({"type": "dir"}, {"path": ".github/workflows/foreign.yml"}):
            def altered(path, method="GET", payload=None, missing=False):
                result = api(path, method, payload, missing)
                return {**result, **changes} if path.startswith("contents/") else result
            with patch.object(self.github, "api", side_effect=altered), self.assertRaisesRegex(ValueError, "workflow file"):
                m.verify_run(self.github, "r123-a1")

    def test_publication_preflight_pending_snapshot_is_diagnostic_and_checks_blob_access(self):
        output = self.directory / "pending"
        m.a.prepare(output, self.identity["version"], self.prepared)
        before = (output / "receipt.json").read_bytes()
        root, receipt = m.a.load_bound(output)
        manifest = self.directory / "planned-manifest.json"
        manifest.write_text(json.dumps(m.a.candidate_manifest(root, receipt)))
        argv = ["release-publication", "preflight", "--output", str(output), "--manifest", str(manifest), "--manifest", str(manifest)]
        stdout = io.StringIO()
        with patch.object(sys, "argv", argv), patch.object(m, "GitHub", return_value=self.github), redirect_stdout(stdout):
            self.assertEqual(m.main(), 0)
        result = json.loads(stdout.getvalue())
        self.assertTrue(result["diagnostic"])
        self.assertFalse(result["acceptance"])
        self.assertEqual(result["transport"], m.ATTESTATION_BLOB_TRANSPORT)
        self.assertEqual(result["manifest_count"], 1)
        projected = json.loads(zlib.decompress(next(iter(self.github.blobs.values()))))
        self.assertEqual(projected["checks"]["p0-release-smoke"]["status"], "pending")
        self.assertEqual(projected["checks"]["verify"]["ci_job"], "host-free-verify")
        self.assertNotIn("log", projected["checks"]["package"])
        self.assertEqual((output / "receipt.json").read_bytes(), before)
        self.assertIsNone(self.github.ref)
        self.assertIsNone(self.github.release)
        with patch.object(self.github, "api", side_effect=ValueError("fixture access denied")), patch.object(m.a, "run_checks") as checks:
            with self.assertRaisesRegex(ValueError, "access denied"):
                m.publication_preflight(output, [], self.github)
            checks.assert_not_called()
        invalid = self.directory / "invalid-manifest.json"
        invalid.write_text('{}')
        with patch.object(self.github, "api") as api, self.assertRaisesRegex(ValueError, "invalid candidate manifest"):
            m.publication_preflight(output, [invalid], self.github)
        api.assert_not_called()

    def test_repository_case_aliases_preserve_preparation_identity_and_request(self):
        with tempfile.TemporaryDirectory(prefix="subyard-repository-case-", dir="/tmp") as temporary:
            directory = Path(temporary)
            _, prepared, identity = fixture(directory)
            identity["repository"] = "subyard/subyard"
            m.write_json(prepared / "identity.json", identity)
            original_identity = (prepared / "identity.json").read_bytes()
            archive = directory / "candidate.zip"
            with zipfile.ZipFile(archive, "w") as zipped:
                for path in prepared.rglob("*"):
                    if path.is_file():
                        zipped.write(path, path.relative_to(prepared))
            github = FakeGitHub(identity)
            github.run_repository = identity["repository"]
            pages = github.pages
            state_dir = directory / "state"
            argv = ["release-publication", "--state-dir", str(state_dir), "--repository", "Subyard/Subyard",
                    "prepare", "--version", identity["version"], "--commit", identity["commit"]]
            with patch.object(m, "GitHub", return_value=github), redirect_stdout(io.StringIO()):
                github.repository = "Subyard/Subyard"
                with patch.object(github, "pages", side_effect=lambda path, key=None:
                        [{"id": 42, "name": "release-candidate-1", "expired": False}]
                        if path.endswith("/artifacts") else pages(path, key)), \
                        patch.object(github, "download", side_effect=lambda path, destination: shutil.copyfile(archive, destination)), \
                        patch.object(m, "dispatch", return_value={"id": 123, "run_attempt": 1}), \
                        patch.object(sys, "argv", argv):
                    self.assertEqual(m.main(), 0)
                    request = state_dir / "requests" / (identity["version"] + "-" + identity["commit"] + ".json")
                    original_request = request.read_bytes()
                    acceptance = state_dir / identity["candidate_id"] / "acceptance" / "receipt.json"
                    checks = json.loads(acceptance.read_text())["checks"]
                    self.assertEqual(checks["package"]["status"], "passed")
                    self.assertEqual({name: (checks[name]["execution"], checks[name]["command"][2]) for name in m.a.CI_PREPARED_CHECKS},
                                     {"shellcheck": ("ci-preparation", "host-free-verify"), "verify": ("ci-preparation", "host-free-verify"),
                                      "local-adapters": ("ci-preparation", "prepare"), "compatibility": ("ci-preparation", "prepare")})
                    self.assertEqual(checks["p0-release-smoke"], {"status": "pending"})
                    original_acceptance = acceptance.read_bytes()
                    argv[4] = github.repository = "subyard/subyard"
                    self.assertEqual(m.main(), 0)
                    self.assertEqual(request.read_bytes(), original_request)
                    self.assertEqual(acceptance.read_bytes(), original_acceptance)
                    argv[4] = github.repository = "foreign/subyard"
                    with self.assertRaisesRegex(ValueError, "request repository mismatch"):
                        m.main()
                local = state_dir / identity["candidate_id"] / "prepared"
                self.assertEqual((local / "identity.json").read_bytes(), original_identity)
                github.repository = argv[4] = "SUBYARD/Subyard"
                argv[5:] = ["accept", "--candidate", identity["candidate_id"], "--slots", "slot-1"]
                with patch.object(sys, "argv", argv), patch.object(m.a, "run_checks", return_value=1) as run, \
                     patch.object(m.a, "reuse_isolated_tests", wraps=m.a.reuse_isolated_tests) as reuse:
                    self.assertEqual(m.main(), 1)
                    reuse.assert_called_once_with(state_dir / identity["candidate_id"] / "acceptance", [])
                    self.assertEqual(run.call_args.kwargs["previous"], reuse.call_args.args[1])
                    argv[4] = github.repository = "foreign/subyard"
                    with self.assertRaisesRegex(ValueError, "another candidate/repository"):
                        m.main()
                github.repository = "Subyard/Subyard"
                for repository in ("foreign/subyard", "subyard/foreign", "", "subyard/subyard/", "ſubyard/subyard"):
                    with self.subTest(repository=repository):
                        github.run_repository = repository
                        with self.assertRaisesRegex(ValueError, "run/attempt did not pass"):
                            m.verify_run(github, identity["candidate_id"])
            self.assertEqual((local / "identity.json").read_bytes(), original_identity)

    def test_v5_deduplicates_manifests_and_rejects_extra_dangling_conflicting_references(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            _, prepared, identity = fixture(directory)
            output, root, legacy = accepted(directory, prepared, identity)
            self.assertEqual(legacy["schema_version"], 1)
            capture_attempts(output)
            document = m.attestation(output, identity)
            self.assertEqual(document["schema_version"], 5)
            self.assertEqual(len(document["manifests"]), 1)
            self.assertGreater(sum("original_attempt" in item for item in document["checks"].values()), 2)
            m.validate_attestation(m.decode_attestation(json.loads(base64.b64decode(m.encode_attestation(document)))), identity, root)
            name = "verify"
            for mutate in (lambda item: item["manifests"].update({"a" * 64: next(iter(item["manifests"].values()))}),
                           lambda item: item["checks"][name]["original_attempt"].update(manifest_sha256="e" * 64),
                           lambda item: item["checks"][name].update(attempt_sha256="d" * 64),
                           lambda item: item["checks"][name]["original_attempt"]["result"].update(capture_status=None),
                           lambda item: item["checks"][name]["original_attempt"].update(extra=True)):
                invalid = copy.deepcopy(document)
                mutate(invalid)
                with self.assertRaises(ValueError):
                    m.validate_attestation(invalid, identity, root)
            invalid = copy.deepcopy(document)
            extra = copy.deepcopy(next(iter(invalid["manifests"].values())))
            extra["environment"]["go"] += " other controller"
            invalid["manifests"][m.a.evidence_hash(extra)] = extra
            with self.assertRaisesRegex(ValueError, "extra or dangling"):
                m.validate_attestation(invalid, identity, root)
            invalid = copy.deepcopy(document)
            other = next(key for key, value in invalid["checks"].items() if key != name and "original_attempt" in value)
            record = invalid["checks"][other]["original_attempt"]
            record["id"] = invalid["checks"][name]["original_attempt"]["id"]
            invalid["checks"][other]["attempt_sha256"] = m.a.evidence_hash(record)
            with self.assertRaisesRegex(ValueError, "conflicting"):
                m.validate_attestation(invalid, identity, root)
            invalid = copy.deepcopy(document)
            invalid["extra"] = "x" * m.ATTESTATION_BYTE_LIMIT
            with self.assertRaisesRegex(ValueError, "byte limit"):
                m.validate_attestation(invalid, identity, root)

    def split_candidate(self, directory, with_vms):
        _, prepared, identity = fixture(directory, optional_vms=True, split_catalog=True)
        output, root, _ = accepted(directory, prepared, identity, with_vms=with_vms)
        return output, root, identity

    def test_tiered_release_requires_every_check_and_each_smoke_image(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            _, prepared, identity = fixture(directory, tiered=True)
            output, root, document = accepted(directory, prepared, identity)
            self.assertEqual(document["release_level"], "ordinary")
            self.assertIsNone(m.validate_attestation(document, identity, root))
            profile = document["checks"]["profile:sample"]["environments"]
            self.assertEqual((profile[0]["tier"], profile[0]["arch"]), ("system-container", "arm64"))
            for name, image in m.a.SMOKE_IMAGES.items():
                self.assertEqual(document["checks"][name]["environments"][0]["image"], image)
            invalid = copy.deepcopy(document)
            invalid["release_level"] = "full"
            invalid["checks"]["vm:p0-release-smoke/ubuntu-26.04"]["environments"][0]["image"] = "ubuntu-24.04"
            invalid["checks"]["vm:p0-split"] = {"status": "pending"}
            with self.assertRaises(ValueError) as rejected:
                m.validate_attestation(invalid, identity, root)
            for refusal in ("profile:sample requires at least the vm tier", "requires a VM on ubuntu-26.04",
                            "vm:p0-split lacks complete tier, image and architecture evidence"):
                self.assertIn(refusal, str(rejected.exception))
            _, receipt = m.a.load_bound(output)
            receipt["checks"]["profile:sample"]["environments"][0]["arch"] = "amd64"
            m.a.save(output, receipt)
            with self.assertRaisesRegex(ValueError, "receipt environments differ"):
                m.a.load_bound(output)
            receipt["checks"]["profile:sample"]["environments"][0]["arch"] = "arm64"
            receipt["release_level"] = {**ORDINARY_LEVEL, "level": "full"}
            m.a.save(output, receipt)
            _, full = m.a.load_bound(output)
            self.assertEqual(full["checks"]["profile:sample"]["status"], "failed")
            self.assertEqual(full["checks"]["p0-release-smoke"]["status"], "passed")
            with self.assertRaisesRegex(ValueError, "profile:sample"):
                m.attestation(output, identity)

            with patch.object(m.a, "execution_environment", return_value=receipt["environment"]), \
                    patch.object(m.a, "broker_slots", return_value={1: "available"}):
                self.assertEqual(m.a.run_checks(output, [1], ["profile:sample"], False), 0)
            document = m.attestation(output, identity)
            self.assertEqual(document["release_level"], "full")
            self.assertEqual(document["checks"]["profile:sample"]["environments"][0]["tier"], "vm")

    def test_tiered_profile_deferral_keeps_other_placement_requirements(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            _, prepared, identity = fixture(directory, tiered=True)
            output, root, _ = accepted(directory, prepared, identity)
            _, receipt = m.a.load_bound(output)
            name = "profile:sample"
            (output / receipt["checks"][name]["log"]).unlink()
            receipt["checks"][name] = {"status": "pending"}
            m.a.save(output, receipt)
            document = m.attestation(output, identity, (), [name], "Unrun fixture", "operator:fixture")
            m.validate_attestation(document, identity, root)
            self.assertEqual(document["checks"][name]["execution"], "operator-deferred")
            self.assertNotIn("environments", document["checks"][name])
            self.assertEqual(m.a.commands(root, identity["version"], receipt["profiles"])["p0-release-smoke"],
                             ["bash", "dev/e2e/p0-acceptance.sh"])
            document["checks"]["p0-release-smoke"].pop("environments")
            with self.assertRaisesRegex(ValueError, "p0-release-smoke lacks complete"):
                m.validate_attestation(document, identity, root)

    def test_split_requirement_refuses_unrun_required_check_in_attestation(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            output, root, identity = self.split_candidate(Path(temporary), with_vms=True)
            document = m.attestation(output, identity)
            m.validate_attestation(document, identity, root)
            forged = copy.deepcopy(document)
            forged["checks"]["vm:p0-split"] = m.a.OPTIONAL_VM_NOT_RUN.copy()
            with self.assertRaisesRegex(ValueError, "vm:p0-split is required by vm:p0-full but was not run"):
                m.validate_attestation(forged, identity, root)
            # Without the passed owner, the same not-run check stays optional.
            forged["checks"]["vm:p0-full"] = m.a.OPTIONAL_VM_NOT_RUN.copy()
            m.validate_attestation(forged, identity, root)
            with redirect_stdout(io.StringIO()) as printed:
                m.report_unrun_checks({**document, "checks": {**document["checks"], "vm:p0-split": m.a.OPTIONAL_VM_NOT_RUN.copy()}}, root)
            self.assertNotIn("vm:p0-split", printed.getvalue())

    def test_split_requirement_survives_profile_deferral(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            output, root, identity = self.split_candidate(Path(temporary), with_vms=False)
            _, receipt = m.a.load_bound(output)
            log = output / "vm-p0-full.log"
            log.write_text(LANE_LOG)
            receipt["checks"]["vm:p0-full"] = {"status": "passed", "exit_code": 0, "slot": 1, "log": log.name, "log_sha256": m.a.digest(log),
                "command": m.a.command_identity(m.a.commands(root, identity["version"], receipt["profiles"])["vm:p0-full"], root),
                "execution_environment": receipt["environment"],
                "environments": [{"type": "subyard-pair", "vm_count": 2, "base_fingerprint": "b" * 64}]}
            receipt["checks"]["profile:sample"] = {"status": "pending"}
            m.a.save(output, receipt)
            self.assertEqual(receipt["result"], "incomplete")
            with self.assertRaisesRegex(ValueError, "complete passing"):
                m.attestation(output, identity)
            with self.assertRaisesRegex(ValueError, "vm:p0-split is required by vm:p0-full but was not run"):
                m.attestation(output, identity, (), ["profile:sample"], "Known fixture issue", "operator:fixture")

    def test_v5_preserves_legacy_transfer_and_profile_deferral(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            _, prepared, identity = fixture(directory)
            source, _, _ = accepted(directory, prepared, identity)
            _, old = m.a.load_bound(source)
            target_dir = directory / "target"
            target_dir.mkdir()
            target, root, _ = accepted(target_dir, prepared, identity)
            _, current = m.a.load_bound(target)
            for name in ("verify", "profile:sample"):
                if name == "profile:sample":
                    (target / current["checks"][name]["log"]).unlink()  # Remove only the synthetic fixture's unrun log.
                current["checks"][name] = {"status": "pending"}
            m.a.save(target, current)
            review = {"schema_version": 1, "check": "verify", "tested": m.a.transfer_candidate(old),
                "target": m.a.transfer_candidate(current), "source_receipt_sha256": m.a.digest(source / "receipt.json"),
                "review": {"unchanged_scope": "Exact synthetic check", "reason": "Same inputs", "authorization_reference": "fixture-review"},
                "standalone": None}
            path = directory / "review-v1.json"
            path.write_text(json.dumps(review))
            self.assertEqual(m.a.transfer_evidence(target, source, "verify", path), 0)
            capture_attempts(target)
            document = m.attestation(target, identity, (), ["profile:sample"], "Known fixture issue", "operator:fixture")
            self.assertEqual(document["schema_version"], 5)
            self.assertEqual(document["checks"]["verify"]["evidence_transfer"]["schema_version"], 1)
            self.assertEqual(document["profile_deferrals"], ["profile:sample"])
            self.assertEqual(document["checks"]["profile:sample"]["status"], "not-run")
            m.validate_attestation(document, identity, root)

    def test_policy_reuse_publishes_as_inherited_and_is_rechecked_from_source(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            _, prepared, identity = fixture(directory)
            source, _, _ = accepted(directory, prepared, identity)
            capture_attempts(source)
            target_dir = directory / "target"
            target_dir.mkdir()
            target, root, _ = accepted(target_dir, prepared, identity)
            _, current = m.a.load_bound(target)
            current["checks"]["profile:sample"] = {"status": "pending"}
            m.a.save(target, current)
            with redirect_stdout(io.StringIO()):
                self.assertEqual(m.a.reuse_isolated_tests(target, [source]), [("profile:sample", str(source.resolve()), 0)])
            capture_attempts(target)
            document = m.attestation(target, identity)
            result = document["checks"]["profile:sample"]
            self.assertEqual((document["schema_version"], result["execution"]), (5, "inherited"))
            self.assertEqual(result["evidence_transfer"]["review"]["authorization_reference"], m.a.ISOLATED_TESTS_POLICY)
            m.validate_attestation(document, identity, root)
            with redirect_stdout(io.StringIO()) as printed:
                m.report_inherited_checks(document)
            self.assertEqual(printed.getvalue(), "PUBLICATION inherited=profile:sample authorization=" + m.a.ISOLATED_TESTS_POLICY
                             + " reason=Automatic reuse: none of the changed files is an input of this check.\n")
            forged = copy.deepcopy(document)
            forged["checks"]["profile:sample"]["evidence_transfer"]["review"]["reason"] = "Reviewed elsewhere"
            with self.assertRaisesRegex(ValueError, "policy transfer"):
                m.validate_attestation(forged, identity, root)

    def test_accept_offers_earlier_same_version_candidates_newest_first(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            state = Path(temporary)
            identity = {"version": "1.2.3", "repository": m.REPOSITORY}
            for name, version, repository in (("r5-a1", "1.2.3", m.REPOSITORY), ("r7-a2", "1.2.3", m.REPOSITORY.lower()),
                                              ("r7-a1", "1.2.3", m.REPOSITORY), ("r9-a1", "1.2.4", m.REPOSITORY),
                                              ("r3-a1", "1.2.3", "foreign/subyard"), ("r8-a1", "1.2.3", m.REPOSITORY), ("notes", "1.2.3", m.REPOSITORY)):
                (state / name / "acceptance").mkdir(parents=True)
                (state / name / "acceptance/receipt.json").write_text("{}")
                (state / name / "identity.json").write_text(json.dumps({"version": version, "repository": repository}))
            (state / "r6-a1").mkdir()
            self.assertEqual(m.earlier_candidates(state, state / "r8-a1", identity),
                             [state / name / "acceptance" for name in ("r7-a2", "r7-a1", "r5-a1")])

    def test_v2_attempt_transfer_publishes_with_shared_v5_manifests(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            _, prepared, identity = fixture(directory)
            source, _, _ = accepted(directory, prepared, identity)
            _, old = capture_attempts(source)
            target_dir = directory / "target"
            target_dir.mkdir()
            target, root, _ = accepted(target_dir, prepared, identity)
            _, current = m.a.load_bound(target)
            current["checks"]["verify"] = {"status": "pending"}
            m.a.save(target, current)
            record, source_manifest = m.a.original_attempt(source, old, "verify", old["checks"]["verify"])
            target_manifest = m.a.candidate_manifest(root, current)
            review = {"schema_version": 2, "check": "verify", "tested_manifest_sha256": m.a.evidence_hash(source_manifest),
                "target_manifest_sha256": m.a.evidence_hash(target_manifest), "original_attempt": old["checks"]["verify"]["original_attempt"],
                "review": {"unchanged_scope": "Exact synthetic check", "reason": "Same inputs", "authorization_reference": "fixture-review"},
                "standalone": None}
            path = directory / "review-v2.json"
            path.write_text(json.dumps(review))
            self.assertEqual(m.a.transfer_evidence(target, source, "verify", path), 0)
            capture_attempts(target)
            document = m.attestation(target, identity)
            self.assertEqual(document["schema_version"], 5)
            self.assertEqual(document["reviewed_transfers"], ["verify"])
            # Each transport-bound identity appears once even when many checks share it.
            self.assertEqual(set(document["manifests"]), {review["tested_manifest_sha256"], review["target_manifest_sha256"]})
            m.validate_attestation(document, identity, root)
            github = FakeGitHub(identity)
            self.assertEqual(m.publish_remote(github, prepared, document, root)["html_url"], "https://fixture/release")
            invalid = copy.deepcopy(document)
            invalid["checks"]["verify"]["evidence_transfer"]["original_attempt"]["id"] = "d" * 32
            with self.assertRaises(ValueError):
                m.validate_attestation(invalid, identity, root)

    def test_v2_attempt_transfer_of_a_lane_without_cleanup_measurements(self):
        # r5: a slot lane's original attempt transfers on its lane records, without untagged cleanup phases.
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            _, prepared, identity = fixture(directory)
            source, _, _ = accepted(directory, prepared, identity)
            name = "profile:sample"
            root, old = m.a.load_bound(source)
            result = old["checks"][name]
            (source / result["log"]).write_text(TWO_GRANTS_LOG)
            result.update(termination="exit", capture_status="recorded", duration_seconds=1, environment_evidence="recorded",
                          log_sha256=m.a.digest(source / result["log"]), environments=TWO_GRANTS)
            result["original_attempt"] = m.a.completed_attempt(source, root, old, name, result)
            m.a.save(source, old)
            target_dir = directory / "target"
            target_dir.mkdir()
            target, root, _ = accepted(target_dir, prepared, identity)
            _, current = m.a.load_bound(target)
            current["checks"][name] = {"status": "pending"}
            m.a.save(target, current)
            _, source_manifest = m.a.original_attempt(source, old, name, result)
            review = {"schema_version": 2, "check": name, "tested_manifest_sha256": m.a.evidence_hash(source_manifest),
                "target_manifest_sha256": m.a.evidence_hash(m.a.candidate_manifest(root, current)), "original_attempt": result["original_attempt"],
                "review": {"unchanged_scope": "Exact synthetic check", "reason": "Same inputs", "authorization_reference": "fixture-review"},
                "standalone": None}
            path = directory / "review-v2.json"
            path.write_text(json.dumps(review))
            self.assertEqual(m.a.transfer_evidence(target, source, name, path), 0)
            # The reload keeps the grant order D, B that the immutable attempt records.
            reloaded = m.a.load_bound(target)[1]["checks"][name]
            self.assertEqual((reloaded["status"], reloaded["environments"]), ("passed", TWO_GRANTS))

    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory(prefix="subyard-publication-", dir="/tmp")
        self.directory = Path(self.temporary.name)
        self.root, self.prepared, self.identity = fixture(self.directory)
        self.output, self.frozen, self.document = accepted(self.directory, self.prepared, self.identity)
        self.github = FakeGitHub(self.identity)
        self.enterContext(patch.object(m, "release_scope", return_value=("v1.2.2", [])))
        self.enterContext(patch.object(m, "published_upgrade_baseline_refusals", return_value=[]))

    def tearDown(self):
        self.temporary.cleanup()

    def publish(self):
        return m.publish_remote(self.github, self.prepared, self.document, self.frozen)

    def test_repository_case_alias_publishes_without_rewriting_identity(self):
        original = (self.prepared / "identity.json").read_bytes()
        self.github.repository = self.identity["repository"].swapcase()
        self.github.run_repository = self.identity["repository"].lower()
        self.assertTrue(self.publish()["immutable"])
        self.assertEqual((self.prepared / "identity.json").read_bytes(), original)
        self.assertIn(m.identity_hash(self.identity), self.github.release["body"])
        self.github.repository = "foreign/subyard"
        self.github.calls.clear()
        with self.assertRaisesRegex(ValueError, "source/repository mismatch"):
            self.publish()
        self.assertEqual(self.github.calls, [])

    def test_exact_import_no_rebuild_and_changed_public_inputs_reject(self):
        frozen, receipt = m.a.load_bound(self.output)
        self.assertEqual(receipt["release_files"], self.identity["release_files"])
        self.assertEqual((frozen / "untracked-public.txt").read_text(), "frozen input\n")
        self.assertEqual(receipt["preparation"], self.identity)
        release = frozen / ".subyard-acceptance/release"
        self.assertEqual((release / "yard-1.2.3-linux-amd64").stat().st_mode & 0o777, 0o755)
        self.assertEqual((release / "yard-1.2.3-linux-amd64.sha256").stat().st_mode & 0o777, 0o644)
        self.assertIn("Imported exact prepared CI assets", (self.output / "package-ci.log").read_text())
        (frozen / "untracked-public.txt").write_text("changed")
        with self.assertRaisesRegex(ValueError, "source fingerprint"):
            m.attestation(self.output, self.identity)

    def test_release_requires_passed_smoke_but_allows_unrun_optional_profiles(self):
        directory = self.directory / "r123-a1"
        directory.mkdir()
        _, prepared, identity = fixture(directory, external_required=False, optional_vms=True)
        output, frozen, document = accepted(directory, prepared, identity, external_passed=False, with_vms=False)
        live = [name for name in document["checks"] if m.a.is_live(name)]
        self.assertEqual(set(live), {"p0-release-smoke", "profile:sample"})
        self.assertEqual(document["checks"]["p0-release-smoke"]["status"], "passed")
        self.assertEqual(document["checks"]["profile:sample"], m.a.OPTIONAL_VM_NOT_RUN)
        self.assertEqual(document["schema_version"], 1)
        github = FakeGitHub(identity)
        captured = io.StringIO()
        for slots in ([], ["--slots", "slot-1"]):
            with patch.object(m, "GitHub", return_value=github), \
                 patch.object(m.a, "execution_environment", return_value=document["environment"]), \
                 patch.object(m.a, "execute", side_effect=AssertionError("default accept dispatched a VM")), \
                 patch.object(m.signal, "signal"), redirect_stdout(captured), \
                 patch.object(sys, "argv", ["release", "--state-dir", str(self.directory),
                                           "accept", "--candidate", identity["candidate_id"], *slots]):
                self.assertEqual(m.main(), 0)
        self.assertIn("vm_optional_not_run=", captured.getvalue())
        with redirect_stdout(captured):
            self.assertTrue(m.publish_remote(github, prepared, document, frozen)["immutable"])
        self.assertIn("PUBLICATION vm_optional_not_run=", captured.getvalue())
        # Both local collector state and remote attestation reject attempted or fake execution.
        _, receipt = m.a.load_bound(output)
        original = copy.deepcopy(receipt)
        for name in (*live, "verify"):
            mutations = [{"status": status} for status in ("pending", "failed", "blocked", "running", "unknown")]
            mutations += [{**m.a.OPTIONAL_VM_NOT_RUN, key: value} for key, value in
                          (("exit_code", 0), ("log_sha256", "c" * 64), ("original_attempt", {}), ("environments", []))]
            if name in ("verify", "p0-release-smoke"):
                mutations.append(m.a.OPTIONAL_VM_NOT_RUN.copy())
            for result in mutations:
                invalid = copy.deepcopy(document)
                invalid["checks"][name] = result
                refusing = FakeGitHub(identity)
                with self.subTest(name=name, result=result), self.assertRaises(ValueError):
                    m.publish_remote(refusing, prepared, invalid, frozen)
                self.assertFalse(any(method in ("POST", "PATCH", "DELETE") for _, method in refusing.calls))
                broken = copy.deepcopy(original)
                broken["checks"][name] = result
                m.a.save(output, broken)
                with self.assertRaises(ValueError):
                    m.attestation(output, identity)
        m.a.save(output, original)
        # A frozen candidate predating this declaration retains its mandatory physical gates.
        legacy = copy.deepcopy(self.document)
        legacy["checks"]["p0-release-smoke"] = m.a.OPTIONAL_VM_NOT_RUN.copy()
        with self.assertRaises(ValueError):
            m.validate_attestation(legacy, self.identity, self.output / "source")
        native_execute = m.a.execute
        def execute_profile(*args):
            # The lane controller's typed grant is its environment.
            return native_execute(*args)
        with patch.object(m, "GitHub", return_value=github), \
             patch.object(m.a, "execution_environment", return_value=document["environment"]), \
             patch.object(m.a, "broker_slots", return_value={4: "available"}), \
             patch.object(m.a, "execute", side_effect=execute_profile) as execute, \
             patch.object(m.signal, "signal"), \
             patch.object(sys, "argv", ["release", "--state-dir", str(self.directory),
                                       "accept", "--candidate", identity["candidate_id"], "--with-vms"]):
            self.assertEqual(m.main(), 0)
        execute.assert_called_once()
        self.assertEqual((execute.call_args.args[0], execute.call_args.args[-1]), ("profile:sample", 4))

    def test_release_scope_uses_previous_merged_tag_and_product_migration_paths(self):
        repository = self.directory / "scope-repository"
        repository.mkdir()
        def git(*arguments):
            return subprocess.check_output(["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
                                            "-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false", *arguments],
                                           cwd=repository, text=True).strip()
        commits = []
        def commit(*paths):
            commits.append(paths)
            for path in paths:
                (repository / path).parent.mkdir(parents=True, exist_ok=True)
                (repository / path).write_text(f"{path} {len(commits)}\n")
            git("add", "-A")
            git("commit", "-q", "-m", "fixture")
            return git("rev-parse", "HEAD")
        git("init", "-q", "-b", "main")
        with patch.object(m, "ROOT", repository):
            first = commit("README.md")
            self.assertEqual(REAL_RELEASE_SCOPE("1.2.3", first), (None, None))
            git("tag", "v1.2.1")
            commit("internal/migration/old.go")
            git("tag", "v1.2.2")
            git("tag", "v1.2.3")
            git("tag", "v1.3.0")
            git("tag", "v1.2.4-rc1")
            head = commit("docs/migration.md", "internal/migration/new_test.go", "tests/fixtures/migrations/x.json",
                          "dev/e2e/release-transition.sh", "scripts/other.sh")
            self.assertEqual(REAL_RELEASE_SCOPE("1.2.3", head), ("v1.2.2", []))
            changed = commit("internal/releasetransition/plan.go", "config/identity/transition.py")
            self.assertEqual(REAL_RELEASE_SCOPE("1.2.3", changed),
                             ("v1.2.2", ["config/identity/transition.py", "internal/releasetransition/plan.go"]))
            self.assertEqual(REAL_RELEASE_SCOPE("1.2.3", "f" * 40), (None, None))
            git("checkout", "-q", "-b", "side", first)
            side = commit("scripts/side.sh")
            self.assertEqual(REAL_RELEASE_SCOPE("1.2.3", side), ("v1.2.1", []))

    def test_release_level_decision_requires_full_for_migration_changes(self):
        clean, changed, unknown = ("v1.2.2", []), ("v1.2.2", ["internal/migration/a.go"]), (None, None)
        self.assertEqual(m.release_level("ordinary", None, clean), ORDINARY_LEVEL)
        with self.assertRaisesRegex(ValueError, "full release required: .* since v1.2.2: internal/migration/a.go; rerun accept with --level full"):
            m.release_level("ordinary", "Operator says it is fine", changed)
        with self.assertRaisesRegex(ValueError, "cannot determine migration changes"):
            m.release_level("ordinary", None, unknown)
        self.assertEqual(m.release_level("ordinary", "Hotfix commit checked by hand", unknown),
                         {"level": "ordinary", "reason": "Hotfix commit checked by hand", "baseline": None, "migration_changes": None})
        self.assertEqual(m.release_level("full", None, changed)["reason"],
                         "migration or update-contract changes since v1.2.2: internal/migration/a.go")
        with self.assertRaisesRegex(ValueError, "requires --level-reason"):
            m.release_level("full", None, clean)
        recorded = m.release_level("full", None, changed)
        with self.assertRaisesRegex(ValueError, "full release required: .* since v1.2.2: internal/migration/a.go"):
            m.release_level("ordinary", "Baseline tag is not fetched here", unknown, recorded)
        with self.assertRaisesRegex(ValueError, "one line of at most 500 characters; full release required"):
            m.release_level("ordinary", "two\nlines", changed)
        self.assertEqual(m.release_level("full", "Operator request", clean)["reason"], "Operator request")
        for reason in ("", " ", "two\nlines", "x" * 501):
            with self.assertRaisesRegex(ValueError, "one line"):
                m.release_level("full", reason, changed)

    def test_published_baseline_requires_known_scope_and_a_pinned_previous_release(self):
        repository = self.directory / "baseline-repository"
        repository.mkdir()
        def git(*arguments):
            return subprocess.check_output(["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
                                            "-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false", *arguments],
                                           cwd=repository, text=True).strip()
        git("init", "-q", "-b", "main")
        git("commit", "-q", "--allow-empty", "-m", "fixture")
        with patch.object(m, "ROOT", repository), patch.object(m, "release_scope", side_effect=REAL_RELEASE_SCOPE):
            self.assertIn("fetch release tags", REAL_BASELINE_REFUSALS("1.2.3", "HEAD")[0])
            git("tag", "v1.2.2")
            self.assertIn("cannot read", REAL_BASELINE_REFUSALS("1.2.3", "HEAD")[0])
            pins = repository / "dev/e2e/published-upgrade-baselines.tsv"
            pins.parent.mkdir(parents=True)
            pins.write_text("1.2.1\t" + "a" * 64 + "\t" + "b" * 64 + "\tdirect\n")
            git("add", "dev")
            git("commit", "-q", "-m", "fixture pins")
            self.assertIn("v1.2.2 is missing", REAL_BASELINE_REFUSALS("1.2.3", "HEAD")[0])
            with pins.open("a") as stream:
                stream.write("1.2.2\t" + "c" * 64 + "\t" + "d" * 64 + "\tdirect\n")
            # A dirty pin must not authorize a candidate that lacks it.
            self.assertIn("v1.2.2 is missing", REAL_BASELINE_REFUSALS("1.2.3", "HEAD")[0])
            pins.write_text(pins.read_text().replace("1.2.2\t" + "c" * 64 + "\t" + "d" * 64 + "\tdirect", "1.2.2\t" + "c" * 64 + "\t" + "d" * 64 + "\trefusal"))
            git("add", "dev")
            git("commit", "-q", "-m", "refusal fixture pin")
            self.assertIn("v1.2.2 is missing", REAL_BASELINE_REFUSALS("1.2.3", "HEAD")[0])
            pins.write_text(pins.read_text().replace("\trefusal\n", "\tdirect\n"))
            git("add", "dev")
            git("commit", "-q", "-m", "complete fixture pins")
            self.assertEqual(REAL_BASELINE_REFUSALS("1.2.3", "HEAD"), [])
            # An unmerged hotfix is still the latest published release.
            git("switch", "-q", "-c", "hotfix")
            git("commit", "-q", "--allow-empty", "-m", "side-branch hotfix")
            git("tag", "v1.2.3")
            git("switch", "-q", "main")
            self.assertEqual(subprocess.run(["git", "merge-base", "--is-ancestor", "v1.2.3", "HEAD"],
                                          cwd=repository).returncode, 1)
            self.assertIn("v1.2.3 is missing", REAL_BASELINE_REFUSALS("1.2.4", "HEAD")[0])
            with pins.open("a") as stream:
                stream.write("1.2.3\t" + "e" * 64 + "\t" + "f" * 64 + "\tanchor\n")
            git("add", "dev")
            git("commit", "-q", "-m", "pin side-branch release")
            self.assertEqual(REAL_BASELINE_REFUSALS("1.2.4", "HEAD"), [])
            # The hop is a fix release of the anchor and also a direct baseline.
            git("tag", "v1.2.4")
            self.assertIn("v1.2.4 is missing", REAL_BASELINE_REFUSALS("1.2.5", "HEAD")[0])
            with pins.open("a") as stream:
                stream.write("1.2.4\t" + "e" * 64 + "\t" + "f" * 64 + "\thop\n")
            git("add", "dev")
            git("commit", "-q", "-m", "pin hop release")
            self.assertEqual(REAL_BASELINE_REFUSALS("1.2.5", "HEAD"), [])
            # Hotfix branches retain the original three-column direct-pin format.
            pins.write_text("\n".join("\t".join(line.split("\t")[:3]) for line in pins.read_text().splitlines()) + "\n")
            git("add", "dev")
            git("commit", "-q", "-m", "legacy hotfix pin format")
            self.assertEqual(REAL_BASELINE_REFUSALS("1.2.4", "HEAD"), [])

    def test_accept_records_release_level_and_full_level_requires_every_vm_check(self):
        directory = self.directory / "r123-a1"
        directory.mkdir()
        _, prepared, identity = fixture(directory, external_required=False, optional_vms=True)
        output, _, document = accepted(directory, prepared, identity, external_passed=False, with_vms=False)
        _, receipt = m.a.load_bound(output)
        receipt.pop("release_level")
        m.a.save(output, receipt)
        github = FakeGitHub(identity)
        def run(action, *option, scope=("v1.2.2", [])):
            with patch.object(m, "GitHub", return_value=github), patch.object(m, "release_scope", return_value=scope), \
                 patch.object(m.a, "execution_environment", return_value=document["environment"]), \
                 patch.object(m.signal, "signal"), patch.object(m.a, "run_checks", return_value=1) as checks, \
                 patch.object(sys, "argv", ["release", "--state-dir", str(self.directory), action, "--candidate", identity["candidate_id"], *option]), \
                 redirect_stdout(io.StringIO()) as printed:
                self.assertEqual(m.main(), 1)
            return checks.call_args.kwargs["with_vms"], json.loads((output / "receipt.json").read_text())["release_level"], printed.getvalue()
        with patch.object(m, "GitHub", return_value=github), \
             patch.object(sys, "argv", ["release", "--state-dir", str(self.directory), "publish", "--candidate", identity["candidate_id"]]):
            with self.assertRaisesRegex(ValueError, "release level is not recorded; run accept"):
                m.main()
        with_vms, level, printed = run("accept")
        self.assertEqual((with_vms, level), (False, ORDINARY_LEVEL))
        self.assertIn("RELEASE_LEVEL ordinary reason=no migration or update-contract changes since v1.2.2\n", printed)
        migration = ("v1.2.2", ["internal/migration/a.go"])
        before = (output / "receipt.json").read_bytes()
        with self.assertRaisesRegex(ValueError, "full release required"):
            run("accept", "--level", "ordinary", scope=migration)
        self.assertEqual((output / "receipt.json").read_bytes(), before)
        with_vms, level, _ = run("accept", "--level", "full", "--slots", "slot-1", scope=migration)
        self.assertEqual((with_vms, level["level"], level["migration_changes"]), (True, "full", ["internal/migration/a.go"]))
        with_vms, recorded, _ = run("accept", "--slots", "slot-1")  # The recorded level persists.
        self.assertEqual((with_vms, recorded), (True, level))
        with self.assertRaisesRegex(ValueError, "full release requires every VM check; not run: profile:sample"):
            m.attestation(output, identity)

    def test_optional_vm_receipt_reset_refuses_publication_with_retained_history(self):
        directory = self.directory / "optional-history"
        directory.mkdir()
        _, prepared, identity = fixture(directory, external_required=False, optional_vms=True)
        output, frozen, document = accepted(directory, prepared, identity, external_passed=False, with_vms=False)
        _, receipt = m.a.load_bound(output)
        name = "profile:sample"
        receipt["checks"][name] = {"status": "pending"}
        m.a.save(output, receipt)
        m.a.Invocation(output, receipt, {name}, [name], []).finish("interrupted")
        receipt["checks"][name] = m.a.OPTIONAL_VM_NOT_RUN.copy()
        m.a.save(output, receipt)
        before = (output / "receipt.json").read_bytes()
        with self.assertRaisesRegex(ValueError, "optional VM.*previous request"):
            m.attestation(output, identity)
        self.assertEqual((output / "receipt.json").read_bytes(), before)

    def test_optional_coverage_and_historical_required_publication(self):
        original = (self.output / "receipt.json").read_bytes()
        root, receipt = m.a.load_bound(self.output)
        receipt["checks"]["process-coverage"] = m.a.PROCESS_COVERAGE_DIAGNOSTIC.copy()
        m.a.save(self.output, receipt)
        optional = m.attestation(self.output, self.identity)
        self.assertEqual(optional["checks"]["process-coverage"], {"status": "not-applicable"})
        receipt["checks"]["process-coverage"] = {"status": "pending"}
        m.a.save(self.output, receipt)
        with self.assertRaisesRegex(ValueError, "complete passing"):
            m.attestation(self.output, self.identity)
        command = m.a.commands(root, receipt["version"], receipt["profiles"])["process-coverage"]
        log = self.output / "historical-coverage.log"
        log.write_text("historical process coverage evidence\n")
        receipt["checks"]["process-coverage"] = {"status": "passed", "exit_code": 0, "command": command,
            "log": log.name, "log_sha256": m.a.digest(log), "execution_environment": receipt["environment"]}
        m.a.save(self.output, receipt)
        legacy = m.attestation(self.output, self.identity)
        m.validate_attestation(legacy, self.identity, root)
        del legacy["checks"]["process-coverage"]
        with self.assertRaisesRegex(ValueError, "inventory"):
            m.validate_attestation(legacy, self.identity, root)
        (self.output / "receipt.json").write_bytes(original)

    def test_success_same_bytes_full_inventory_immutable_and_repeat(self):
        self.assertTrue(self.publish()["immutable"])
        self.assertEqual(len(self.github.assets), len(self.identity["release_files"]))
        before = copy.deepcopy(self.github.assets)
        self.assertTrue(self.publish()["immutable"])
        self.assertEqual(self.github.assets, before)
        self.assertFalse(any(method == "DELETE" for _, method in self.github.calls))

    def test_optional_external_not_run_publishes_without_credentials(self):
        directory = self.directory / "r123-a1"
        directory.mkdir()
        _, prepared, identity = fixture(directory, external_required=False)
        output, frozen, document = accepted(directory, prepared, identity, external_passed=False)
        name = "sample:fixture-external"
        self.assertEqual(document["external_obligations"], {name: {"status": "not-run"}})
        self.assertEqual(json.loads((output / "receipt.json").read_text())["result"], "passed")
        github = FakeGitHub(identity)
        captured = io.StringIO()
        with patch.object(m, "GitHub", return_value=github), \
             patch.object(m.a, "execution_environment", return_value=document["environment"]), \
             patch.object(m.a, "execute", side_effect=AssertionError("already passed")), \
             patch.object(m.signal, "signal"), redirect_stdout(captured), \
             patch.object(sys, "argv", ["release", "--state-dir", str(self.directory),
                                       "accept", "--candidate", identity["candidate_id"], "--slots", "slot-1"]):
            self.assertEqual(m.main(), 0)
        self.assertIn("external_optional_not_run=" + name, captured.getvalue())
        self.assertEqual(json.loads((directory / "attestation.json").read_text())["external_obligations"],
                         {name: {"status": "not-run"}})
        self.assertTrue(m.publish_remote(github, prepared, document, frozen)["immutable"])
        # The same strict schema derives optionality from the frozen source.
        self.assertEqual(document["schema_version"], 1)
        for invalid_result in ({"status": "failed"}, {"status": "unknown"}, {"status": "pending"},
                               {"status": "not-run", "evidence_sha256": "c" * 64},
                               {"status": "not-run", "exit_code": 1},
                               {"status": "not-run", "required": False}):
            invalid = copy.deepcopy(document)
            invalid["external_obligations"][name] = invalid_result
            refusing = FakeGitHub(identity)
            with self.subTest(result=invalid_result), self.assertRaises(ValueError):
                m.publish_remote(refusing, prepared, invalid, frozen)
            self.assertFalse(any(method in ("POST", "PATCH", "DELETE") for _, method in refusing.calls))
        for key in (name, "extra:check"):
            invalid = copy.deepcopy(document)
            if key == name:
                del invalid["external_obligations"][key]
            else:
                invalid["external_obligations"][key] = {"status": "not-run"}
            with self.assertRaisesRegex(ValueError, "inventory"):
                m.validate_attestation(invalid, identity, frozen)
        # Optional external checks cannot waive local, physical or profile gates.
        for check in ("verify", "p0-release-smoke", "profile:sample"):
            invalid = copy.deepcopy(document)
            invalid["checks"][check] = {"status": "not-run"}
            with self.subTest(check=check), self.assertRaises(ValueError):
                m.validate_attestation(invalid, identity, frozen)
        _, receipt = m.a.load_bound(output)
        original = copy.deepcopy(receipt)
        for mutation in ({"status": "failed"}, {"status": "unknown"}, {"status": "pending"},
                         {"status": "not-run", "evidence_sha256": "c" * 64}, {"required": True},
                         {"required": 0}, {"required": None},
                         {"deferral": {"reason": "fixture", "authorization_reference": "fixture",
                                       "candidate_sha256": m.identity_hash(identity)}, "exit_code": 1}):
            receipt = copy.deepcopy(original)
            receipt["external_obligations"][name].update(mutation)
            m.a.save(output, receipt)
            with self.subTest(mutation=mutation), self.assertRaises(ValueError):
                m.attestation(output, identity)
        receipt = copy.deepcopy(original)
        del receipt["external_obligations"][name]["required"]
        m.a.save(output, receipt)
        with self.assertRaisesRegex(ValueError, "external obligations changed"):
            m.attestation(output, identity)
        # Frozen-source policy cannot be changed underneath its candidate identity.
        manifest = frozen / "config/profiles/sample/tests/e2e/external-obligations.json"
        contents = json.loads(manifest.read_text())
        contents["obligations"][0]["required"] = True
        manifest.write_text(json.dumps(contents))
        with self.assertRaisesRegex(ValueError, "source/repository mismatch"):
            m.publish_remote(FakeGitHub(identity), prepared, document, frozen)

    def test_historical_external_manifest_remains_required(self):
        name = "sample:fixture-external"
        document = copy.deepcopy(self.document)
        document["external_obligations"][name] = {"status": "not-run"}
        with self.assertRaisesRegex(ValueError, "external obligation evidence"):
            m.validate_attestation(document, self.identity, self.frozen)
        _, receipt = m.a.load_bound(self.output)
        original = copy.deepcopy(receipt)
        for result in ({"status": "not-run"}, {"status": "not-run", "required": False}):
            receipt = copy.deepcopy(original)
            receipt["external_obligations"][name] = {**m.a.external_inventory(self.frozen)[name], **result}
            m.a.save(self.output, receipt)
            with self.subTest(result=result), self.assertRaises(ValueError):
                m.attestation(self.output, self.identity)

    def test_reviewed_transfer_survives_attestation_and_rejects_remote_provenance_drift(self):
        target = self.directory / "transferred"
        with patch.object(m.a, "execution_environment", return_value=self.document["environment"]):
            m.a.prepare(target, self.identity["version"], self.prepared)
        target_root, receipt = m.a.load_bound(target)
        source_root, source = m.a.load_bound(self.output)
        name = "verify"
        receipt["checks"][name] = {"status": "pending"}  # A rerun replaced the counted CI result.
        m.a.save(target, receipt)
        review = {"schema_version": 1, "check": name, "tested": m.a.transfer_candidate(source),
            "target": m.a.transfer_candidate(receipt), "source_receipt_sha256": m.a.digest(self.output / "receipt.json"),
            "review": {"unchanged_scope": "Exact unchanged verification scope", "reason": "Original native PASS reviewed",
                       "authorization_reference": "operator-confirmation:fixture"}, "standalone": None}
        declaration = self.directory / "review.json"
        declaration.write_text(json.dumps(review))
        m.a.transfer_evidence(target, self.output, name, declaration)
        _, receipt = m.a.load_bound(target)
        for check, result in source["checks"].items():
            if check in ("package", name):
                continue
            receipt["checks"][check] = copy.deepcopy(result)
            shutil.copyfile(self.output / result["log"], target / result["log"])
        receipt["external_obligations"] = copy.deepcopy(source["external_obligations"])
        m.a.save(target, receipt)
        document = m.attestation(target, self.identity)
        self.assertEqual(document["schema_version"], 2)
        self.assertEqual(document["reviewed_transfers"], [name])
        transferred = document["checks"][name]
        self.assertEqual(transferred["execution"], "inherited")
        self.assertEqual(transferred["evidence_transfer"]["artifacts"]["receipt"], review["source_receipt_sha256"])
        self.assertNotIn("evidence_files", transferred)
        self.assertNotIn(str(self.directory), json.dumps(document))
        m.validate_attestation(document, self.identity, target_root)
        for mutate in (lambda d: d["checks"][name]["evidence_transfer"]["review"].update(authorization_reference=""),
                       lambda d: d["checks"][name]["evidence_transfer"]["target"].update(source_fingerprint="f" * 64),
                       lambda d: d["checks"][name]["evidence_transfer"].update(actual_command=["foreign-command"]),
                       lambda d: d["checks"][name].pop("evidence_transfer"),
                       lambda d: d.update(schema_version=1),
                       lambda d: d.update(reviewed_transfers=[])):
            invalid = copy.deepcopy(document)
            mutate(invalid)
            with self.assertRaises(ValueError):
                m.validate_attestation(invalid, self.identity, target_root)
        self.assertEqual(self.document["schema_version"], 1)
        m.validate_attestation(self.document, self.identity, self.frozen)

    def test_large_reviewed_attestation_roundtrips_existing_workflow_and_retained_request(self):
        large = self.directory / "large"
        _, prepared, identity = fixture(large, ("one", "two", "three", "four"), inventory_entries=5000)
        source_output, _, _ = accepted(large, prepared, identity)
        _, source = m.a.load_bound(source_output)
        for name, result in source["checks"].items():
            if name != "package":
                result["duration_seconds"] = 123.5
        m.a.save(source_output, source)
        _, source = capture_attempts(source_output)
        state_dir = self.directory / "publication"
        candidate = state_dir / identity["candidate_id"]
        candidate.mkdir(parents=True)
        shutil.copytree(prepared, candidate / "prepared")
        output = candidate / "acceptance"
        with patch.object(m.a, "execution_environment", return_value={**source["environment"], "go": "go version target fixture"}):
            m.a.prepare(output, identity["version"], candidate / "prepared")
        root, receipt = m.a.load_bound(output)
        # This fixture explicitly transfers diagnostic execution and local runs as historical evidence.
        for name in ("process-coverage", *m.a.CI_PREPARED_CHECKS):
            receipt["checks"][name] = {"status": "pending"}
        receipt["release_level"] = ORDINARY_LEVEL
        m.a.save(output, receipt)
        names = sorted(set(source["checks"]) - {"package"})
        self.assertEqual(len(names), 10)
        for name in names:
            record, manifest = m.a.original_attempt(source_output, source, name, source["checks"][name])
            review = {"schema_version": 2, "check": name, "tested_manifest_sha256": m.a.evidence_hash(manifest),
                "target_manifest_sha256": m.a.evidence_hash(m.a.candidate_manifest(root, receipt)),
                "original_attempt": source["checks"][name]["original_attempt"],
                "review": {"unchanged_scope": "Reviewed unchanged scope. " * 70,
                           "reason": "Retain original passing evidence. " * 30,
                           "authorization_reference": "operator-confirmation:fixture"}, "standalone": None}
            declaration = self.directory / "large-review.json"
            declaration.write_text(json.dumps(review))
            m.a.transfer_evidence(output, source_output, name, declaration)
        m.a.defer_external(output, ["sample:fixture-external"], "External account unavailable", "fixture-authorization")
        document = m.attestation(output, identity)
        original = m.canonical(document).encode()
        self.assertEqual(document["schema_version"], 5)
        self.assertEqual(len(document["manifests"]), 2)
        self.assertGreater(len(original), 1 << 20)
        self.assertGreater(len(base64.b64encode(original)), m.DISPATCH_INPUT_LIMIT)
        self.assertEqual(document["reviewed_transfers"], names)
        github = FakeGitHub(identity)
        pointer = json.loads(base64.b64decode(m.encode_attestation(document, github)))
        self.assertEqual(pointer["transport"], m.ATTESTATION_BLOB_TRANSPORT)
        self.assertEqual(m.decode_attestation(pointer, github), document)
        preflight = m.publication_preflight(output, [], github)
        self.assertGreater(preflight["canonical_bytes"], 1 << 20)
        self.assertEqual(preflight["manifest_count"], 2)
        self.assertEqual(preflight["transport"], m.ATTESTATION_BLOB_TRANSPORT)
        invalids = [{**pointer, **change} for change in (
            {"repository": "foreign/repository"}, {"blob_sha": "../foreign"}, {"blob_sha": "0" * 40},
            {"sha256": "f" * 64}, {"compressed_bytes": True}, {"compressed_bytes": pointer["compressed_bytes"] - 1},
            {"compressed_bytes": m.ATTESTATION_BLOB_BYTE_LIMIT + 1}, {"uncompressed_bytes": True},
            {"uncompressed_bytes": m.ATTESTATION_BYTE_LIMIT + 1}, {"extra": True})]
        compressed = github.blobs[pointer["blob_sha"]]
        for payload in (compressed[:-1], compressed + b"trailing", compressed + compressed,
                        zlib.compress(b"x" * (m.ATTESTATION_BYTE_LIMIT + 1))):
            sha = m.git_blob_sha(payload)
            github.blobs[sha] = payload
            invalids.append({**pointer, "blob_sha": sha, "compressed_bytes": len(payload)})
        noncanonical = b'{ "noncanonical": true }'
        payload = zlib.compress(noncanonical)
        sha = m.git_blob_sha(payload)
        github.blobs[sha] = payload
        invalids.append({**pointer, "blob_sha": sha, "compressed_bytes": len(payload),
                        "uncompressed_bytes": len(noncanonical), "sha256": hashlib.sha256(noncanonical).hexdigest()})
        invalid_document = copy.deepcopy(document)
        invalid_document["checks"]["verify"]["log_sha256"] = "0" * 64
        invalids.append(json.loads(base64.b64decode(m.encode_attestation(invalid_document, github))))
        for invalid in invalids:
            github.calls.clear()
            with self.subTest(pointer_change=set(invalid)), self.assertRaises(ValueError):
                m.publish_remote(github, prepared, invalid, root)
            self.assertTrue(all(method == "GET" for _, method in github.calls))
            self.assertIsNone(github.ref)
        with patch.object(github, "attestation_blob", return_value=b"x" * len(compressed)):
            with self.assertRaisesRegex(ValueError, "blob size or hash"):
                m.publish_remote(github, prepared, pointer, root)
        with patch.object(github, "api", return_value={"sha": "0" * 40}):
            with self.assertRaisesRegex(ValueError, "uploaded.*mismatch"):
                m.encode_attestation(document, github)
        dispatched = []
        run = {"id": 456, "status": "completed", "conclusion": "success", "run_attempt": 1,
               "html_url": "https://fixture/run"}
        original_api = github.api
        def api(path, method="GET", payload=None, missing=False, **kwargs):
            if path.endswith("/dispatches"):
                self.assertNotIn("next_action_at", json.loads((candidate / "publication.json").read_text()))
                dispatched.append(copy.deepcopy(payload["inputs"]))
                self.assertLessEqual(len(m.canonical(payload["inputs"])), m.DISPATCH_INPUT_LIMIT)
                print(f"TRANSPORT original_bytes={len(original)} plain_base64_characters={len(base64.b64encode(original))} "
                      f"complete_input_characters={len(m.canonical(payload['inputs']))}")
                # The unchanged first checkout decodes outer Base64 JSON and persists it.
                envelope = json.loads(base64.b64decode(payload["inputs"]["attestation"], validate=True))
                worker_file = self.directory / "worker-attestation.json"
                m.write_json(worker_file, envelope)
                self.assertEqual(worker_file.stat().st_mode & 0o777, 0o600)
                decoded = m.decode_attestation(m.read_attestation(worker_file), github)
                self.assertEqual(decoded, document)
                self.assertEqual(decoded["external_obligations"]["sample:fixture-external"]["status"], "not-run")
                # The pinned second checkout validates the entire original document.
                m.publish_remote(github, candidate / "prepared", m.read_attestation(worker_file), root)
                return None
            if path == "actions/runs/456":
                return run
            if path == "releases/tags/v1.2.3":
                return copy.deepcopy(github.release)
            return original_api(path, method, payload, missing)
        github.api = api
        argv = ["release-publication", "--state-dir", str(state_dir), "publish", "--candidate", identity["candidate_id"]]
        with patch.object(sys, "argv", argv), patch.object(m, "GitHub", return_value=github), patch.object(m, "discover", return_value=run):
            # A lost upload response retains the same request before dispatch.
            def lost_upload(path, method="GET", payload=None, missing=False):
                result = original_api(path, method, payload, missing)
                if path == "git/blobs":
                    raise ValueError("fixture lost blob upload response")
                return result
            with patch.object(github, "api", side_effect=lost_upload), self.assertRaisesRegex(ValueError, "lost blob upload"):
                m.main()
            pending = json.loads((candidate / "publication.json").read_text())
            request = pending["request"]
            self.assertNotIn("dispatch_started", pending)
            github.branch_heads["master"] = "d" * 40
            with self.assertRaisesRegex(ValueError, "master: head .* is not candidate") as refused:
                m.main()
            branch = m.release_branch(identity["version"], identity["commit"])
            self.assertIn("--workflow-ref " + branch, str(refused.exception))
            self.assertEqual(json.loads((candidate / "publication.json").read_text()), pending)
            github.files[branch] = dict(github.files[identity["commit"]])
            github.branch_heads[branch] = identity["commit"]
            argv.extend(["--workflow-ref", branch])
            self.assertEqual(m.main(), 0)
            self.assertEqual(json.loads((candidate / "publication.json").read_text())["workflow_ref"], branch)
            github.branch_heads[branch] = "d" * 40
            github.blobs.clear()  # Dangling remote objects have no retention guarantee.
            self.assertEqual(m.main(), 0)
            with patch.object(sys, "argv", argv[:-1] + ["master"]), self.assertRaisesRegex(ValueError, "already uses workflow ref"):
                m.main()
        retained = json.loads((candidate / "publication.json").read_text())
        self.assertEqual(retained["attestation_sha256"], m.identity_hash(document))
        self.assertEqual(retained["request"], dispatched[0]["request"])
        self.assertEqual(retained["request"], request)
        self.assertEqual(len(dispatched), 1)
        self.assertEqual(retained["status"], "published")
        self.assertIsNotNone(retained["observed_at"])
        self.assertGreaterEqual(retained["next_action_at"], retained["observed_at"])

    def test_plain_attestation_inputs_keep_working(self):
        encoded = base64.b64encode(m.canonical(self.document).encode()).decode()
        path = self.directory / "legacy-attestation.json"
        m.write_json(path, json.loads(base64.b64decode(encoded, validate=True)))
        self.assertEqual(m.decode_attestation(m.read_attestation(path)), self.document)
        self.assertTrue(m.publish_remote(self.github, self.prepared, m.read_attestation(path), self.frozen)["immutable"])

    def test_compressed_envelope_refuses_malformed_truncated_oversized_and_bomb_before_mutation(self):
        valid = json.loads(base64.b64decode(m.encode_attestation(self.document), validate=True))
        compressed = base64.b64decode(valid["payload"], validate=True)
        invalids = []
        for changes in ({"transport": "unknown"}, {"extra": True}, {"payload": "!invalid"},
                        {"uncompressed_bytes": True}, {"uncompressed_bytes": m.ATTESTATION_BYTE_LIMIT + 1},
                        {"uncompressed_bytes": valid["uncompressed_bytes"] - 1}, {"sha256": "f" * 64},
                        {"payload": base64.b64encode(compressed[:-1]).decode()},
                        {"payload": base64.b64encode(compressed + b"trailing").decode()},
                        {"payload": base64.b64encode(compressed + compressed).decode()},
                        {"payload": "A" * m.DISPATCH_INPUT_LIMIT},
                        {"payload": base64.b64encode(zlib.compress(b"x" * (m.ATTESTATION_BYTE_LIMIT + 1))).decode()}):
            invalids.append({**valid, **changes})
        for invalid in invalids:
            with self.subTest(changes=set(invalid)), self.assertRaises(ValueError):
                m.publish_remote(self.github, self.prepared, invalid, self.frozen)
            self.assertEqual(self.github.calls, [])
            self.assertIsNone(self.github.ref)
        for document in ({"padding": "x" * m.ATTESTATION_BYTE_LIMIT}, [],
                         {"transport": m.ATTESTATION_TRANSPORT}):
            with self.assertRaises(ValueError):
                m.decode_attestation(document)
        with self.assertRaises(ValueError):
            m.encode_attestation({"padding": "x" * m.ATTESTATION_BYTE_LIMIT})
        path = self.directory / "oversized-attestation.json"
        path.write_bytes(b" " * (m.ATTESTATION_BYTE_LIMIT + 1))
        with self.assertRaises(ValueError):
            m.read_attestation(path)

    def test_compressed_attestation_preserves_original_validation_before_mutation(self):
        for change in ("candidate", "inventory", "status", "identity"):
            document = copy.deepcopy(self.document)
            if change == "candidate":
                document["candidate_id"] = "r124-a1"
            elif change == "inventory":
                del document["checks"]["verify"]
            elif change == "status":
                document["checks"]["verify"]["status"] = "failed"
            else:
                document["identity_sha256"] = "d" * 64
            envelope = json.loads(base64.b64decode(m.encode_attestation(document), validate=True))
            with self.subTest(change=change), self.assertRaises(ValueError):
                m.publish_remote(self.github, self.prepared, envelope, self.frozen)
            self.assertFalse(any(method != "GET" for _, method in self.github.calls))
            self.assertIsNone(self.github.ref)

    def operator_failure(self, name="profile:sample", lanes=()):
        source_output = self.directory / "original-failure"
        _, prepared, identity = fixture(source_output, lanes)
        identity["candidate_id"] = "r122-a1"
        m.write_json(prepared / "identity.json", identity)
        original_output, original_root, _ = accepted(source_output, prepared, identity)
        _, original = m.a.load_bound(original_output)
        original["checks"][name] = {"status": "pending"}
        m.a.save(original_output, original)
        _, target = m.a.load_bound(self.output)
        target["checks"][name] = {"status": "pending"}
        m.a.save(self.output, target)
        command = m.a.command_identity(m.a.commands(original_root, identity["version"], original["profiles"])[name], original_root)
        argv = ["timeout", "--signal=TERM", "--kill-after=300s", "90m", "env", "TMPDIR=/tmp",
                "SUBYARD_E2E_CONTROLLER_WORKSPACE=" + str(self.directory / "controller"),
                "SUBYARD_E2E_CANDIDATE_BUNDLE=" + str(original_output / "candidate-bundle.tar.gz"),
                "SUBYARD_E2E_CANDIDATE_SHA256=" + original["candidate_bundle_sha256"], "SUBYARD_E2E_LANE=" + FIXTURE_LANE,
                *command, "--slot", "2"]
        launch = {"argv": argv, "cwd": str(original_root), "started_at": "2026-10-12T00:00:00+00:00", "started_monotonic": 1000.0}
        timing = {**launch, "ended_at": "2026-10-12T00:02:03.500000+00:00", "ended_monotonic": 1123.5,
                  "whole_duration_seconds": 123.5, "exit_code": 1}
        native = {"exit_code": 1, "chunk_id": "fixture", "wall_time_seconds": 0.1, "output": "native failure"}
        files = {role: self.directory / ("failure-" + role + ".json") for role in ("native", "launch", "timing")}
        for role, data in (("native", native), ("launch", launch), ("timing", timing)):
            m.write_json(files[role], data)
        files["log"] = self.directory / "failure.log"
        files["log"].write_text(LANE_HEADER + clean_lease(middle="  [fail] phase=fixture/init\n")
            + "E2E_PHASE phase=cleanup/release state=end duration_seconds=12 exit_code=0\n")
        declaration = {"schema_version": 1, "check": name, "target": self.identity, "tested": m.a.transfer_candidate(original),
            "command": command, "decision": {"reason": "Accept this known failure for this exact release",
                "authorization_reference": "operator-decision:fixture", "repair_reference": "p0-repair:fixture"},
            "source": {"output": str(original_output), "receipt_sha256": m.a.digest(original_output / "receipt.json")},
            "artifacts": {role: {"path": str(path), "sha256": m.a.digest(path)} for role, path in files.items()}}
        path = self.directory / "operator-acceptance.json"
        m.write_json(path, declaration)
        return path, files, original_output

    def unrun_profile(self, name="profile:sample"):
        _, receipt = m.a.load_bound(self.output)
        # Construct unrun fixture state; no real execution evidence is erased.
        (self.output / receipt["checks"][name]["log"]).unlink()
        receipt["checks"][name] = {"status": "pending"}
        m.a.save(self.output, receipt)
        return receipt

    def profile_deferral_attestation(self, names=("profile:sample",), paths=()):
        return m.attestation(self.output, self.identity, paths, names, "Known profile issue; postpone this check", "operator:fixture")

    def test_profile_deferral_cli_publication_preserves_receipt_and_exact_retry(self):
        self.unrun_profile()
        state_dir = self.directory / "publication"
        candidate = state_dir / self.identity["candidate_id"]
        candidate.mkdir(parents=True)
        shutil.copytree(self.prepared, candidate / "prepared")
        shutil.copytree(self.output, candidate / "acceptance")
        self.output = candidate / "acceptance"
        root = self.output / "source"
        before = (self.output / "receipt.json").read_bytes()
        document = self.profile_deferral_attestation()
        result = document["checks"]["profile:sample"]
        self.assertEqual((result["status"], result["execution"]), ("not-run", "operator-deferred"))
        self.assertEqual(set(result), {"status", "execution", "profile_deferral"})
        decision = result["profile_deferral"]
        self.assertEqual((decision["target"], decision["original_status"], decision["receipt_sha256"]),
                         (self.identity, "pending", m.a.digest(self.output / "receipt.json")))
        self.assertEqual(decision["command"], ["bash", "config/profiles/sample/tests/e2e/acceptance.sh"])
        self.assertNotIn(str(self.directory), json.dumps(document))
        dispatched = []
        run = {"id": 456, "status": "completed", "conclusion": "success", "run_attempt": 1, "html_url": "https://fixture/run"}
        original_api = self.github.api
        def api(path, method="GET", payload=None, missing=False, **kwargs):
            if path.endswith("/dispatches"):
                self.assertEqual(payload["ref"], "master")
                dispatched.append(copy.deepcopy(payload["inputs"]))
                envelope = json.loads(base64.b64decode(payload["inputs"]["attestation"], validate=True))
                m.publish_remote(self.github, candidate / "prepared", envelope, root)
                return None
            if path == "actions/runs/456":
                return run
            if path == "releases/tags/v1.2.3":
                return copy.deepcopy(self.github.release)
            return original_api(path, method, payload, missing)
        self.github.api = api
        argv = ["release-publication", "--state-dir", str(state_dir), "publish", "--candidate", self.identity["candidate_id"],
                "--defer-profile", "profile:sample", "--deferral-reason", "Known profile issue; postpone this check",
                "--deferral-authorization-reference", "operator:fixture"]
        with patch.object(sys, "argv", argv), patch.object(m, "GitHub", return_value=self.github), patch.object(m, "discover", return_value=run):
            self.github.files["release/0.26.y"] = {**self.github.files["master"], "dev/release-assets.sh": "e" * 40}
            with patch.object(sys, "argv", argv + ["--workflow-ref", "release/0.26.y"]), \
                 self.assertRaisesRegex(ValueError, "release/0.26.y: dev/release-assets.sh differs from the candidate"):
                m.main()
            self.assertFalse((candidate / "publication.json").exists())
            # Identical workflow files cannot publish through a different branch head.
            self.github.branch_heads["master"] = "d" * 40
            with self.assertRaisesRegex(ValueError, "master: head .* is not candidate"):
                m.main()
            self.assertFalse((candidate / "publication.json").exists())
            # A saved request without dispatch intent must satisfy the same constraint.
            pending = {"request": "retained-publication", "workflow_ref": "master",
                       "attestation_sha256": m.identity_hash(document)}
            m.write_json(candidate / "publication.json", pending)
            retained = (candidate / "publication.json").read_bytes()
            with self.assertRaisesRegex(ValueError, "master: head .* is not candidate"):
                m.main()
            self.assertEqual((candidate / "publication.json").read_bytes(), retained)
            self.assertEqual(dispatched, [])
            self.github.branch_heads["master"] = self.identity["commit"]
            self.assertEqual(m.main(), 0)
            # A retained publication request keeps its workflow ref after the branch moves.
            self.github.files["master"][".github/workflows/release-publish.yml"] = "e" * 40
            self.github.branch_heads["master"] = "d" * 40
            self.assertEqual(m.main(), 0)
            with patch.object(sys, "argv", argv + ["--workflow-ref", "release/0.26.y"]), \
                 self.assertRaisesRegex(ValueError, "already uses workflow ref master"):
                m.main()
            retained = (candidate / "publication.json").read_bytes()
            attestation_before = (candidate / "attestation.json").read_bytes()
            changed = argv.copy()
            changed[changed.index("--deferral-reason") + 1] = "Different decision"
            with patch.object(sys, "argv", changed), self.assertRaisesRegex(ValueError, "attestation changed"):
                m.main()
            self.assertEqual((candidate / "publication.json").read_bytes(), retained)
            self.assertEqual((candidate / "attestation.json").read_bytes(), attestation_before)
        self.assertEqual(len(dispatched), 1)
        self.assertEqual(before, (self.output / "receipt.json").read_bytes())
        self.assertEqual(json.loads(before)["result"], "incomplete")
        with self.assertRaisesRegex(ValueError, "complete passing"):
            m.attestation(self.output, self.identity)

    def test_profile_deferral_refuses_attempts_and_other_gates_before_mutation(self):
        receipt = self.unrun_profile()
        document = self.profile_deferral_attestation()
        for names in (("profile:unknown",), ("verify",), ("package",), ("p0-release-smoke",), ("profile:sample", "profile:sample")):
            with self.subTest(names=names), self.assertRaises(ValueError):
                self.profile_deferral_attestation(names)
        with self.assertRaises(ValueError):
            m.attestation(self.output, self.identity, (), ["profile:sample"], "reason", " ")
        for status in ("failed", "interrupted", "blocked", "passed", "not-applicable"):
            invalid = copy.deepcopy(receipt)
            invalid["checks"]["profile:sample"] = {"status": status}
            m.a.save(self.output, invalid)
            with self.subTest(status=status), self.assertRaises(ValueError):
                self.profile_deferral_attestation()
        m.a.save(self.output, receipt)
        for mutate in (lambda d: d["checks"]["profile:sample"]["profile_deferral"]["target"].update(candidate_id="r124-a1"),
                       lambda d: d["checks"]["profile:sample"]["profile_deferral"].update(command=["true"]),
                       lambda d: d["checks"]["profile:sample"]["profile_deferral"].update(receipt_sha256="d" * 64),
                       lambda d: d["checks"]["profile:sample"].update(status="passed"),
                       lambda d: d["checks"]["verify"].update(status="failed"),
                       lambda d: d["checks"]["p0-release-smoke"].update(status="pending"),
                       lambda d: d.update(profile_deferrals=[]), lambda d: d.update(schema_version=3)):
            invalid = copy.deepcopy(document)
            mutate(invalid)
            with self.assertRaises(ValueError):
                m.publish_remote(self.github, self.prepared, invalid, self.frozen)
            self.assertIsNone(self.github.ref)
            self.assertFalse(any(method != "GET" for _, method in self.github.calls))
        log = self.output / "profile-sample-12345678.log"
        log.write_text("original execution evidence")
        with self.assertRaisesRegex(ValueError, "execution logs"):
            self.profile_deferral_attestation()
        log.unlink()
        m.a.event(self.output, "check-start", check="profile:sample", slot=1)
        with self.assertRaisesRegex(ValueError, "previously attempted"):
            self.profile_deferral_attestation()

    def test_profile_deferral_coexists_with_transfers_failures_and_external_deferrals(self):
        mixed = self.directory / "mixed"
        lanes = ("one", "two", "three")
        self.root, self.prepared, self.identity = fixture(mixed, lanes)
        self.output, self.frozen, _ = accepted(mixed, self.prepared, self.identity)
        self.github = FakeGitHub(self.identity)
        failure, _, original_output = self.operator_failure("profile:sample/one", lanes)
        self.unrun_profile("profile:sample/three")
        original_root, original = m.a.load_bound(original_output)
        original["checks"]["profile:sample/two"] = {"status": "pending"}
        m.a.save(original_output, original)
        _, original = capture_attempts(original_output, ["local-adapters"])
        # The operator declaration binds this synthetic source receipt's final evidence inventory.
        decision = json.loads(failure.read_text())
        decision["source"]["receipt_sha256"] = m.a.digest(original_output / "receipt.json")
        m.write_json(failure, decision)
        _, receipt = m.a.load_bound(self.output)
        for name in ("verify", "local-adapters", "profile:sample/two"):
            receipt["checks"][name] = {"status": "pending"}
        external = receipt["external_obligations"]["sample:fixture-external"]
        external["status"] = "not-run"
        del external["evidence_sha256"]
        m.a.save(self.output, receipt)
        target_manifest = m.a.candidate_manifest(self.frozen, receipt)
        source_manifest = m.a.candidate_manifest(original_root, original)
        review_text = {"unchanged_scope": "Exact synthetic fixture behavior", "reason": "Reviewed complete candidate delta",
                       "authorization_reference": "operator:batch-fixture"}
        native, launch, log = (self.directory / ("standalone-" + role) for role in ("native", "launch", "log"))
        native.write_text(json.dumps({"exit_code": 0, "chunk_id": "original", "output": "", "wall_time_seconds": 1}))
        command = m.a.commands(original_root, self.identity["version"], original["profiles"])["profile:sample/two"]
        launch.write_text(json.dumps({"cwd": str(original_root), "source_fingerprint": original["source_fingerprint"],
            "runtime_sha256": original["runtime_sha256"], "bundle_sha256": original["candidate_bundle_sha256"],
            "acceptance_script_sha256": m.a.digest(original_root / command[1]),
            "argv": ["timeout", "--signal=TERM", "--kill-after=300s", "90m", "env", "TMPDIR=/tmp",
                "SUBYARD_E2E_CONTROLLER_WORKSPACE=/fixture/controller",
                "SUBYARD_E2E_CANDIDATE_BUNDLE=" + str(original_output / "candidate-bundle.tar.gz"),
                "SUBYARD_E2E_CANDIDATE_SHA256=" + original["candidate_bundle_sha256"], "SUBYARD_E2E_LANE=" + FIXTURE_LANE,
                *command, "--slot", "2"]}))
        log.write_text(LANE_HEADER + clean_lease() + "E2E_PHASE phase=cleanup/release state=end duration_seconds=1 exit_code=0\n")
        standalone = {role: {"path": str(path), "sha256": m.a.digest(path)} for role, path in
                      (("native", native), ("launch", launch), ("log", log))}
        request = {"schema_version": 1, "target": m.a.transfer_candidate(receipt), "checks": []}
        for name in ("verify", "local-adapters", "profile:sample/two"):
            reference = original["checks"][name].get("original_attempt")
            if reference:
                review = {"schema_version": 2, "check": name, "tested_manifest_sha256": m.a.evidence_hash(source_manifest),
                    "target_manifest_sha256": m.a.evidence_hash(target_manifest), "original_attempt": reference,
                    "review": review_text, "standalone": None}
            else:
                review = {"schema_version": 1, "check": name, "tested": m.a.transfer_candidate(original),
                    "target": m.a.transfer_candidate(receipt), "source_receipt_sha256": m.a.digest(original_output / "receipt.json"),
                    "review": review_text, "standalone": standalone if name == "profile:sample/two" else None}
            path = self.directory / (name.replace(":", "-").replace("/", "-") + "-batch-review.json")
            m.write_json(path, review)
            request["checks"].append({"check": name, "source": str(original_output), "attempt": reference,
                                      "review": {"path": str(path), "sha256": m.a.digest(path)}})
        request_path = self.directory / "batch-request.json"
        m.write_json(request_path, request)
        with patch.object(m.a, "source_entries", wraps=m.a.source_entries) as scans, patch.object(m.a, "save", wraps=m.a.save) as saved:
            self.assertEqual(m.a.transfer_batch(self.output, request_path), 0)
        self.assertEqual((scans.call_count, saved.call_count), (2, 1))
        m.a.load_bound(self.output)
        m.a.defer_external(self.output, ["sample:fixture-external"], "External account unavailable", "operator:fixture")
        before = (self.output / "receipt.json").read_bytes()
        document = self.profile_deferral_attestation(["profile:sample/three"], [failure])
        self.assertEqual(document["schema_version"], 5)
        self.assertEqual((document["reviewed_transfers"], document["operator_acceptances"], document["profile_deferrals"]),
                         (["local-adapters", "profile:sample/two", "verify"], ["profile:sample/one"], ["profile:sample/three"]))
        self.assertEqual(document["checks"]["profile:sample/two"]["evidence_transfer"]["origin"], "standalone")
        self.assertEqual(document["checks"]["profile:sample/one"]["status"], "failed")
        self.assertEqual(document["external_obligations"]["sample:fixture-external"]["status"], "not-run")
        encoded = json.loads(base64.b64decode(m.encode_attestation(document)))
        self.assertTrue(m.publish_remote(self.github, self.prepared, encoded, self.frozen)["immutable"])
        print(f"MEASURE batch_checks=3 unique_scans=2 attestation_bytes={len(m.canonical(document).encode())}")
        self.assertEqual(before, (self.output / "receipt.json").read_bytes())

    def test_explicit_profile_failure_decision_preserves_native_failure_and_receipts(self):
        path, files, original_output = self.operator_failure()
        before = [(output / "receipt.json").read_bytes() for output in (self.output, original_output)]
        document = m.attestation(self.output, self.identity, [path])
        self.assertEqual(document["schema_version"], 3)
        self.assertEqual(document["operator_acceptances"], ["profile:sample"])
        self.assertEqual(document["reviewed_transfers"], [])
        result = document["checks"]["profile:sample"]
        self.assertEqual((result["status"], result["exit_code"], result["execution"]), ("failed", 1, "operator-accepted"))
        decision = result["operator_acceptance"]
        self.assertEqual(decision["duration_seconds"], 123.5)
        self.assertEqual(decision["native_status"], "failed")
        self.assertEqual(decision["target"], self.identity)
        self.assertEqual(decision["source_status"], "pending")
        self.assertEqual(decision["target_status"], "pending")
        self.assertEqual(decision["artifacts"]["native"], m.a.digest(files["native"]))
        self.assertNotIn(str(self.directory), json.dumps(document))
        envelope = json.loads(base64.b64decode(m.encode_attestation(document), validate=True))
        self.assertEqual(m.decode_attestation(envelope), document)
        self.assertTrue(m.publish_remote(self.github, self.prepared, envelope, self.frozen)["immutable"])
        self.assertEqual(before, [(output / "receipt.json").read_bytes() for output in (self.output, original_output)])
        with self.assertRaisesRegex(ValueError, "complete passing"):
            m.attestation(self.output, self.identity)

    def test_operator_declaration_unknown_core_wrong_candidate_version_command_and_tamper_refuse(self):
        path, files, _ = self.operator_failure()
        declaration = json.loads(path.read_text())
        for change in ("unknown", "core", "candidate", "version", "typed-target", "tested", "command", "authorization", "repair", "artifact", "extra"):
            invalid = copy.deepcopy(declaration)
            if change == "unknown":
                invalid["check"] = "profile:unknown"
            elif change == "core":
                invalid["check"] = "verify"
            elif change == "candidate":
                invalid["target"]["candidate_id"] = "r124-a1"
            elif change == "version":
                invalid["target"]["version"] = "1.2.4"
            elif change == "typed-target":
                invalid["target"]["schema_version"] = True
            elif change == "tested":
                invalid["tested"]["runtime_sha256"] = "f" * 64
            elif change == "command":
                invalid["command"] = ["true"]
            elif change in ("authorization", "repair"):
                invalid["decision"][change + "_reference"] = ""
            elif change == "artifact":
                invalid["artifacts"]["log"]["sha256"] = "f" * 64
            else:
                invalid["automatic"] = True
            m.write_json(path, invalid)
            with self.subTest(change=change), self.assertRaises(ValueError):
                m.attestation(self.output, self.identity, [path])
        m.write_json(path, declaration)
        files["log"].write_text("tampered original failure\n")
        with self.assertRaisesRegex(ValueError, "artifact changed"):
            m.attestation(self.output, self.identity, [path])

    def test_operator_acceptance_nonterminal_pass_signal_bad_timing_and_cleanup_refuse(self):
        path, files, _ = self.operator_failure()
        declaration = json.loads(path.read_text())
        originals = {role: file.read_bytes() for role, file in files.items()}
        for change in ("nonterminal", "pass", "signal", "timeout", "kill", "timing", "transport", "cleanup", "release", "second", "second-cleanup",
                       "no-header", "other-header"):
            for role, content in originals.items():
                files[role].write_bytes(content)
            if change in ("nonterminal", "pass", "signal", "timeout", "kill"):
                data = json.loads(files["native"].read_text())
                data.update({"session_id": 99} if change == "nonterminal" else
                            {"exit_code": {"pass": 0, "signal": 143, "timeout": 124, "kill": 137}[change]})
                m.write_json(files["native"], data)
            elif change in ("timing", "transport"):
                role = "timing" if change == "timing" else "launch"
                data = json.loads(files[role].read_text())
                if role == "timing":
                    data["whole_duration_seconds"] = 0.1
                else:
                    data["argv"][8] = "SUBYARD_E2E_CANDIDATE_SHA256=" + "f" * 64
                m.write_json(files[role], data)
            else:
                content = originals["log"].decode()
                if change == "cleanup":
                    content = content.replace("cleaned vm=2 exit_code=0", "cleaned vm=2 exit_code=1")
                elif change == "release":
                    content = content.replace(lease_record("release exit_code=0"), "")
                elif change in ("no-header", "other-header"):
                    # r4: the log header must name the launcher's lane.
                    content = content.replace(LANE_HEADER, "" if change == "no-header" else LANE_HEADER.replace(FIXTURE_LANE, "f" * 32))
                elif change == "second":
                    # A later lease of the same lane that was never released.
                    content += lease_record("request", "5ec0d000") + lease_record("grant type=subyard-pair vms=1 base=" + "c" * 64, "5ec0d000")
                else:
                    content += clean_lease("5ec0d000", staged=(1,)).replace(lease_record("cleaned vm=1 exit_code=0", "5ec0d000"), "")
                files["log"].write_text(content)
            declaration["artifacts"] = {role: {"path": str(file), "sha256": m.a.digest(file)} for role, file in files.items()}
            m.write_json(path, declaration)
            reason = {"no-header": "no lane header", "other-header": "differs from the log header"}.get(change, "")
            with self.subTest(change=change), self.assertRaisesRegex(ValueError, reason):
                m.attestation(self.output, self.identity, [path])

    def test_operator_acceptance_counts_every_lease_and_accepts_two_clean_ones(self):
        path, files, _ = self.operator_failure()
        declaration = json.loads(path.read_text())
        log = files["log"].read_text()
        nested = "fedcba9876543210" * 2
        # The second lease's staged VM is cleaned before its release; a nested client's lease belongs to another lane.
        second = clean_lease("5ec0d000", staged=(1,), base="c" * 64, middle=(
            "E2E lease: yard=y project=p run=0e57ed00 purpose=t slot=slot-001 type=subyard-pair vms=1 base=" + "d" * 64 + "\n"
            + f"E2E_LEASE lane={nested} run=0e57ed00 slot=slot-001 event=grant type=subyard-pair vms=1 base=" + "d" * 64 + "\n"))
        files["log"].write_text(log + second)
        declaration["artifacts"]["log"]["sha256"] = m.a.digest(files["log"])
        m.write_json(path, declaration)
        decision = m.attestation(self.output, self.identity, [path])["checks"]["profile:sample"]["operator_acceptance"]
        self.assertEqual(sorted((item["vm_count"], item["base_fingerprint"][0]) for item in decision["environments"]), [(2, "b"), (2, "c")])
        self.assertEqual(decision["cleanup"]["guest_cleanup"], [{"vm": 1, "exit_code": 0}, {"vm": 2, "exit_code": 0}])
        for code in (124, 137):
            with self.subTest(code=code), self.assertRaises(ValueError):
                m.validate_operator_acceptance(dict(decision, exit_code=code), "profile:sample", decision["command"], self.identity)
        # The summary names only cleaned VMs, in order, within the leased VM count.
        for cleaned in ([{"vm": 2, "exit_code": 0}, {"vm": 1, "exit_code": 0}], [{"vm": 3, "exit_code": 0}],
                        [{"vm": 1, "exit_code": 1}], [{"vm": 1, "exit_code": 0}, {"vm": 1, "exit_code": 0}], ["vm1"]):
            invalid = dict(decision, cleanup=dict(decision["cleanup"], guest_cleanup=cleaned))
            with self.subTest(cleaned=cleaned), self.assertRaises(ValueError):
                m.validate_operator_acceptance(invalid, "profile:sample", decision["command"], self.identity)
        # A VM without staged work has no cleanup to claim.
        files["log"].write_text(LANE_HEADER + clean_lease(staged=(1,)) + "E2E_PHASE phase=cleanup/release state=end duration_seconds=12 exit_code=0\n")
        declaration["artifacts"]["log"]["sha256"] = m.a.digest(files["log"])
        m.write_json(path, declaration)
        decision = m.attestation(self.output, self.identity, [path])["checks"]["profile:sample"]["operator_acceptance"]
        self.assertEqual(decision["cleanup"]["guest_cleanup"], [{"vm": 1, "exit_code": 0}])

    def test_attestation_reports_the_environment_of_the_typed_grant(self):
        # r5: a stored environment that contradicts the lane's typed grant is never published.
        _, receipt = m.a.load_bound(self.output)
        receipt["checks"]["profile:sample"]["environments"] = [{"type": "android-test", "vm_count": 1, "base_fingerprint": "c" * 64}]
        m.a.save(self.output, receipt)
        document = m.attestation(self.output, self.identity)
        self.assertEqual(document["checks"]["profile:sample"]["environments"],
                         [{"type": "subyard-pair", "vm_count": 2, "base_fingerprint": "b" * 64}])

    def test_operator_acceptance_cannot_waive_other_gates_or_remote_binding(self):
        path, _, _ = self.operator_failure()
        document = m.attestation(self.output, self.identity, [path])
        _, receipt = m.a.load_bound(self.output)
        for name in ("verify", "p0-release-smoke"):
            invalid = copy.deepcopy(receipt)
            invalid["checks"][name]["status"] = "failed"
            m.a.save(self.output, invalid)
            with self.subTest(other_gate=name), self.assertRaises(ValueError):
                m.attestation(self.output, self.identity, [path])
        m.a.save(self.output, receipt)
        for change in ("candidate", "version", "typed-target", "inventory", "core", "pass", "zero", "inherited", "cleanup", "repair", "downgrade", "other-gate"):
            invalid = copy.deepcopy(document)
            result = invalid["checks"]["profile:sample"]
            decision = result["operator_acceptance"]
            if change in ("candidate", "version"):
                decision["target"]["candidate_id" if change == "candidate" else "version"] = "r124-a1" if change == "candidate" else "1.2.4"
            elif change == "typed-target":
                decision["target"]["schema_version"] = True
            elif change == "inventory":
                invalid["operator_acceptances"] = []
            elif change == "core":
                invalid["checks"]["verify"] = result
                del invalid["checks"]["profile:sample"]
            elif change == "pass":
                result["status"] = "passed"
            elif change == "zero":
                result["exit_code"] = decision["exit_code"] = 0
            elif change == "inherited":
                result["execution"] = "inherited"
            elif change == "cleanup":
                decision["cleanup"]["release_exit_code"] = 1
            elif change == "repair":
                decision["decision"]["repair_reference"] = ""
            elif change == "downgrade":
                invalid["schema_version"] = 2
                del invalid["operator_acceptances"]
            else:
                invalid["checks"]["verify"]["status"] = "failed"
            envelope = json.loads(base64.b64decode(m.encode_attestation(invalid), validate=True))
            with self.subTest(change=change), self.assertRaises(ValueError):
                m.publish_remote(self.github, self.prepared, envelope, self.frozen)
            self.assertIsNone(self.github.ref)
            self.assertFalse(any(method != "GET" for _, method in self.github.calls))

    def deferred(self):
        receipt = json.loads((self.output / "receipt.json").read_text())
        receipt["external_obligations"]["sample:fixture-external"].update({"status": "not-run"})
        del receipt["external_obligations"]["sample:fixture-external"]["evidence_sha256"]
        m.a.save(self.output, receipt)
        with self.assertRaisesRegex(ValueError, "actual evidence SHA-256 or authorized deferral"):
            m.attestation(self.output, self.identity)
        m.a.defer_external(self.output, ["sample:fixture-external"],
            "External account unavailable for this release", "operator-authorization-1")
        self.document = m.attestation(self.output, self.identity)
        return json.loads((self.output / "receipt.json").read_text())

    def test_authorized_deferral_publishes_without_claiming_external_pass(self):
        receipt = self.deferred()
        self.assertEqual(receipt["reproducible_result"], "passed")
        self.assertEqual(receipt["result"], "incomplete")
        with patch.object(m.a, "execution_environment", return_value=receipt["environment"]):
            self.assertEqual(m.a.run_checks(self.output, [], [], False), 1)
        self.document = m.attestation(self.output, self.identity)
        self.assertEqual(self.document["receipt_sha256"], m.a.digest(self.output / "receipt.json"))
        external = self.document["external_obligations"]["sample:fixture-external"]
        self.assertEqual(external["status"], "not-run")
        self.assertEqual(external["deferral"]["candidate_sha256"], m.identity_hash(self.identity))
        self.assertEqual(external["deferral"]["authorization_reference"], "operator-authorization-1")
        self.assertNotIn("evidence_sha256", external)
        self.assertTrue(self.publish()["immutable"])

    def test_deferral_attestation_rejects_missing_authorization_unknown_ids_and_wrong_candidate(self):
        self.deferred()
        for change in ("no-deferral", "missing-reason", "missing-authorization", "blank-authorization",
                       "unknown", "failed", "passed", "false-evidence", "candidate", "extra"):
            with self.subTest(change=change):
                document = copy.deepcopy(self.document)
                external = document["external_obligations"]["sample:fixture-external"]
                if change == "no-deferral":
                    del external["deferral"]
                elif change == "missing-reason":
                    del external["deferral"]["reason"]
                elif change == "missing-authorization":
                    del external["deferral"]["authorization_reference"]
                elif change == "blank-authorization":
                    external["deferral"]["authorization_reference"] = " "
                elif change == "unknown":
                    document["external_obligations"]["unknown"] = external.copy()
                elif change in ("failed", "passed"):
                    external["status"] = change
                elif change == "false-evidence":
                    external["evidence_sha256"] = "c" * 64
                elif change == "candidate":
                    external["deferral"]["candidate_sha256"] = "d" * 64
                else:
                    external["deferral"]["override"] = True
                with self.assertRaises(ValueError):
                    m.publish_remote(self.github, self.prepared, document, self.frozen)
                self.assertIsNone(self.github.ref)
        other = copy.deepcopy(self.identity)
        other["candidate_id"] = "r124-a1"
        document = copy.deepcopy(self.document)
        document.update(candidate_id=other["candidate_id"], identity_sha256=m.identity_hash(other))
        with self.assertRaisesRegex(ValueError, "candidate binding"):
            m.validate_attestation(document, other, self.frozen)

    def test_deferral_cannot_waive_local_physical_or_superseded_acceptance(self):
        original = self.deferred()
        for name in ("verify", "p0-release-smoke", "profile:sample"):
            for status in ("pending", "failed"):
                with self.subTest(check=name, status=status):
                    receipt = copy.deepcopy(original)
                    receipt["checks"][name]["status"] = status
                    m.a.save(self.output, receipt)
                    with self.assertRaisesRegex(ValueError, "complete passing"):
                        m.attestation(self.output, self.identity)
                    document = copy.deepcopy(self.document)
                    document["checks"][name]["status"] = status
                    with self.assertRaises(ValueError):
                        m.publish_remote(self.github, self.prepared, document, self.frozen)
                    self.assertIsNone(self.github.ref)
        receipt = copy.deepcopy(original)
        receipt["superseded"] = True
        m.a.save(self.output, receipt)
        with self.assertRaisesRegex(ValueError, "complete passing"):
            m.attestation(self.output, self.identity)
        for name in ("verify", "p0-release-smoke"):
            receipt = copy.deepcopy(original)
            receipt["checks"][name]["command"] = ["true"]
            m.a.save(self.output, receipt)
            with self.assertRaisesRegex(ValueError, "command provenance changed"):
                m.attestation(self.output, self.identity)
        m.a.save(self.output, original)
        asset = self.frozen / ".subyard-acceptance/release" / original["runtime_file"]
        asset.write_text("changed release bytes")
        with self.assertRaisesRegex(ValueError, "release assets changed"):
            m.attestation(self.output, self.identity)

    def test_lost_responses_resume_ref_draft_partial_upload_and_published(self):
        for point in ("ref", "draft", "upload", "published"):
            with self.subTest(point=point):
                self.github = FakeGitHub(self.identity)
                self.github.fail = point
                with self.assertRaisesRegex(ValueError, "lost response"):
                    self.publish()
                self.assertTrue(self.publish()["immutable"])
                self.assertEqual(len(self.github.assets), len(self.identity["release_files"]))

    def test_failed_preparation_and_missing_or_extra_evidence_never_create_ref(self):
        self.github.successful_run = False
        with self.assertRaisesRegex(ValueError, "did not pass"):
            self.publish()
        self.assertIsNone(self.github.ref)
        self.github.successful_run = True
        self.github.complete_jobs = False
        with self.assertRaisesRegex(ValueError, "job inventory"):
            self.publish()
        self.assertIsNone(self.github.ref)
        self.github.complete_jobs = True
        for change in ("missing", "extra", "failed", "external", "environment", "identity"):
            with self.subTest(change=change):
                document = copy.deepcopy(self.document)
                if change == "missing":
                    del document["checks"]["p0-release-smoke"]
                elif change == "extra":
                    document["checks"]["unknown"] = {"status": "passed"}
                elif change == "failed":
                    document["checks"]["p0-release-smoke"]["status"] = "failed"
                elif change == "external":
                    document["external_obligations"] = {}
                elif change == "environment":
                    document["checks"]["p0-release-smoke"]["environments"] = []
                else:
                    document["identity_sha256"] = "d" * 64
                with self.assertRaises(ValueError):
                    m.publish_remote(self.github, self.prepared, document, self.frozen)
                self.assertIsNone(self.github.ref)

    def test_local_incomplete_acceptance_and_changed_logs_reject(self):
        receipt = json.loads((self.output / "receipt.json").read_text())
        receipt["checks"]["p0-release-smoke"]["status"] = "pending"
        m.a.save(self.output, receipt)
        with self.assertRaisesRegex(ValueError, "complete passing"):
            m.attestation(self.output, self.identity)
        receipt["checks"]["p0-release-smoke"]["status"] = "passed"
        m.a.save(self.output, receipt)
        (self.output / receipt["checks"]["verify"]["log"]).write_text("altered evidence")
        with self.assertRaisesRegex(ValueError, "evidence is missing or changed"):
            m.attestation(self.output, self.identity)

    def test_foreign_tags_drafts_published_releases_and_different_candidate_refuse(self):
        self.github.ref = {"object": {"type": "commit", "sha": self.identity["commit"]}}
        with self.assertRaisesRegex(ValueError, "occupied"):
            self.publish()
        self.assertIsNone(self.github.release)
        self.github = FakeGitHub(self.identity)
        self.github.release = {"tag_name": "v1.2.3", "body": "foreign", "draft": True, "prerelease": False}
        with self.assertRaisesRegex(ValueError, "foreign"):
            self.publish()
        self.assertIsNone(self.github.ref)
        self.github.release["draft"] = False
        with self.assertRaisesRegex(ValueError, "foreign"):
            self.publish()
        self.github = FakeGitHub(self.identity)
        self.github.fail = "ref"
        with self.assertRaises(ValueError):
            self.publish()
        self.github.tag["message"] = "another candidate"
        with self.assertRaisesRegex(ValueError, "another candidate"):
            self.publish()

    def test_starter_upload_can_resume_only_on_owned_unpublished_draft(self):
        self.github.fail = "draft"
        with self.assertRaises(ValueError):
            self.publish()
        name = next(iter(self.identity["release_files"]))
        self.github.assets = [{"id": 99, "name": name, "state": "starter", "size": 0}]
        self.assertTrue(self.publish()["immutable"])
        self.assertIn(("releases/assets/99", "DELETE"), self.github.calls)
        self.github.assets[0].update({"state": "starter", "size": 0})
        with self.assertRaisesRegex(ValueError, "contradictory"):
            self.publish()

    def test_mismatching_bytes_extra_assets_and_mutable_release_never_report_success(self):
        self.github.fail = "upload"
        with self.assertRaises(ValueError):
            self.publish()
        self.github.data[1] = b"wrong bytes"
        with self.assertRaisesRegex(ValueError, "hash mismatch"):
            self.publish()
        self.assertTrue(self.github.release["draft"])
        self.github.assets.append({"name": "foreign", "id": 999})
        with self.assertRaisesRegex(ValueError, "foreign"):
            self.publish()
        self.github = FakeGitHub(self.identity)
        self.github.immutable = False
        with self.assertRaisesRegex(ValueError, "not immutable"):
            self.publish()
        self.assertFalse(self.github.release["draft"])

    def test_provenance_checksum_inventory_and_candidate_attempt_binding(self):
        self.assertEqual(m.checked_identity(self.prepared), self.identity)
        path = next(path for path in (self.prepared / "assets").iterdir() if path.name.endswith(".provenance.json"))
        original = path.read_text()
        value = json.loads(original)
        value["sourceRevision"] = "f" * 40
        path.write_text(json.dumps(value))
        changed = copy.deepcopy(self.identity)
        changed["release_files"][path.name] = m.a.digest(path)
        m.write_json(self.prepared / "identity.json", changed)
        with self.assertRaisesRegex(ValueError, "provenance"):
            m.checked_identity(self.prepared)
        path.write_text(original)
        m.write_json(self.prepared / "identity.json", self.identity)
        (self.prepared / "assets/extra").write_text("unrecognized")
        with self.assertRaisesRegex(ValueError, "inventory"):
            m.checked_identity(self.prepared)
        for invalid in ("r123", "r123-a0", "../r123-a1"):
            with self.assertRaises(ValueError):
                m.candidate_parts(invalid)

    def test_workflow_contract_no_tag_trigger_pinned_checks_serialized_publication(self):
        prep = (ROOT / ".github/workflows/release.yml").read_text()
        publish = (ROOT / ".github/workflows/release-publish.yml").read_text()
        policy = m.PREPARATION_WORKFLOW_POLICIES.get(m.git_blob_sha((ROOT / ".github/workflows/release.yml").read_bytes()))
        self.assertEqual(policy, {"validate", "host-free-verify", "native-engine-arm64", "prepare"})
        self.assertNotIn("  push:", prep)
        self.assertNotIn("git/refs", prep)
        self.assertIn("contents: read", prep)
        self.assertNotIn("          ref:", prep)
        self.assertEqual(prep.count("uses: actions/checkout@"), prep.count("name: Require exact workflow and candidate commit"))
        self.assertEqual(prep.count("uses: actions/setup-go@"), prep.count("cache: false"))
        for gate in ("native-engine-arm64", "make verify", "make cli-docs-check",
                     "dev/test-profiles.sh --e2e --list", "tests/real-host/adapter-contracts.sh", "dev/verify-release-upgrades.py"):
            self.assertIn(gate, prep)
        self.assertIn("release-candidate-${{ github.run_attempt }}", prep)
        verify = prep.split("  host-free-verify:\n", 1)[1].split("\n  prepare:", 1)[0]
        self.assertIn("needs: validate", verify)
        packages = next(line.split() for line in verify.splitlines() if "bash dev/ci/apt-install.sh " in line)
        self.assertIn("acl", packages)
        self.assertNotIn("ui-browser-test.py", verify)
        self.assertIn("Preserve failed host-free diagnostics", verify)
        self.assertIn("needs: [host-free-verify, native-engine-arm64]", prep)
        self.assertIn("group: subyard-release-publication-stable", publish)
        self.assertIn("cancel-in-progress: false", publish)
        self.assertIn("queue: max", publish)
        self.assertNotIn("  push:", publish)
        self.assertIn("ref: ${{ steps.candidate.outputs.commit }}", publish)
        install = "bash dev/ci/apt-install.sh ripgrep"
        self.assertIn(install, publish)
        self.assertLess(publish.index(install), publish.index("dev/release-publication.py publish-ci"))

    def test_two_operator_candidates_same_version_cannot_adopt_or_overwrite(self):
        self.github.fail = "ref"
        with self.assertRaises(ValueError):
            self.publish()
        first_ref = copy.deepcopy(self.github.ref)
        second = self.directory / "second-prepared"
        shutil.copytree(self.prepared, second)
        identity = copy.deepcopy(self.identity)
        identity["candidate_id"] = "r124-a1"
        m.write_json(second / "identity.json", identity)
        document = copy.deepcopy(self.document)
        document["candidate_id"] = identity["candidate_id"]
        document["identity_sha256"] = m.identity_hash(identity)
        with self.assertRaisesRegex(ValueError, "another candidate"):
            m.publish_remote(self.github, second, document, self.frozen)
        self.assertEqual(self.github.ref, first_ref)
        self.assertIsNone(self.github.release)
        self.assertTrue(self.publish()["immutable"])

    def test_native_retry_preserves_request_inputs_and_waits_for_new_attempt(self):
        path = self.directory / "retry.json"
        state = {"request": "fixture-request", "workflow_ref": "master", "dispatch_started": True,
                 "run_attempt": 1, "observed_at": "old", "completed_at": "old", "github_updated_at": "old", "next_action_at": "old"}
        original = {"id": 456, "status": "completed", "conclusion": "failure", "run_attempt": 1,
                    "html_url": "https://fixture/run"}
        retried = {**original, "run_attempt": 2, "conclusion": "success"}
        class Retry:
            repository = "fixture/repository"
            calls = []
            def api(self, path, method="GET", payload=None, **kwargs):
                self.calls.append((path, method, payload))
                return retried
        github = Retry()
        with patch.object(m, "discover", return_value=original):
            actual = m.dispatch(github, "release-publish.yml", {"candidate": "r123-a1"}, state, path)
        self.assertEqual(actual["run_attempt"], 2)
        self.assertEqual(state["rerun_attempt"], 2)
        self.assertIn(("actions/runs/456/rerun", "POST", None), github.calls)
        self.assertFalse(any("dispatches" in path for path, _, _ in github.calls))
        self.assertEqual(json.loads(path.read_text())["status"], "passed")
        self.assertNotEqual(state["observed_at"], "old")
        self.assertIsNone(state["completed_at"])
        self.assertNotIn("next_action_at", state)

    def test_dispatch_terminal_timestamps_preserve_first_observation_and_failure(self):
        path = self.directory / "observed.json"
        run = {"id": 456, "run_attempt": 1, "status": "completed", "conclusion": "success",
               "updated_at": "2026-01-01T00:00:00Z", "html_url": "https://fixture/run"}
        state = {"request": "fixture-request", "workflow_ref": "master", "dispatch_started": True}
        with patch.object(m, "discover", return_value=run), patch.object(self.github, "api", return_value=run), \
             patch.object(m, "utc_now", side_effect=["2026-01-01T00:00:01Z", "2026-01-01T00:00:02Z"]):
            m.dispatch(self.github, "release.yml", {}, state, path)
            m.dispatch(self.github, "release.yml", {}, state, path)
        self.assertEqual(state["observed_at"], "2026-01-01T00:00:01Z")
        self.assertEqual(state["github_updated_at"], run["updated_at"])
        self.assertIsNone(state["completed_at"])
        self.assertNotIn("next_action_at", state)
        failed = {**run, "run_attempt": 2, "conclusion": "failure", "completed_at": "2026-01-01T00:00:03Z"}
        with patch.object(m, "discover", return_value={**failed, "status": "in_progress"}), \
             patch.object(self.github, "api", return_value=failed), patch.object(m, "utc_now", return_value="2026-01-01T00:00:04Z"):
            with self.assertRaisesRegex(ValueError, "workflow failed"):
                m.dispatch(self.github, "release.yml", {}, state, path)
        self.assertEqual(state["observed_at"], "2026-01-01T00:00:04Z")
        self.assertEqual(state["completed_at"], failed["completed_at"])
        self.assertNotIn("next_action_at", state)

    def test_dispatch_bounds_whole_inputs_including_candidate_and_request_before_intent(self):
        path = self.directory / "oversized-request.json"
        state = {"request": "fixture-request", "workflow_ref": "master"}
        inputs = {"candidate": "r123-a1", "attestation": ""}
        overhead = len(m.canonical({**inputs, "request": state["request"]}))
        inputs["attestation"] = "A" * (m.DISPATCH_INPUT_LIMIT - overhead)
        class Dispatch:
            calls = []
            def api(self, path, method="GET", payload=None):
                self.calls.append(payload)
                raise ValueError("fixture lost response")
        github = Dispatch()
        for field in ("candidate", "attestation", "request"):
            invalid = copy.deepcopy(inputs)
            attempted = copy.deepcopy(state)
            if field == "request":
                attempted[field] += "x"
            else:
                invalid[field] += "x"
            with self.subTest(field=field), self.assertRaisesRegex(ValueError, "65535-character"):
                m.dispatch(github, "release-publish.yml", invalid, attempted, path)
            self.assertEqual(github.calls, [])
            self.assertNotIn("dispatch_started", attempted)
            self.assertFalse(path.exists())
        with self.assertRaisesRegex(ValueError, "lost response"):
            m.dispatch(github, "release-publish.yml", inputs, state, path)
        self.assertEqual(len(m.canonical(github.calls[0]["inputs"])), m.DISPATCH_INPUT_LIMIT)
        self.assertTrue(json.loads(path.read_text())["dispatch_started"])

    def test_interrupted_watch_retains_request_and_terminal_status(self):
        path = self.directory / "interrupted.json"
        state = {"request": "fixture-request", "workflow_ref": "master", "dispatch_started": True}
        run = {"id": 456, "status": "in_progress", "run_attempt": 1, "html_url": "https://fixture/run"}
        class Watching:
            repository = "fixture/repository"
            def api(self, path, method="GET", payload=None, **kwargs):
                raise KeyboardInterrupt
        with patch.object(m, "discover", return_value=run):
            with self.assertRaises(KeyboardInterrupt):
                m.dispatch(Watching(), "release-publish.yml", {}, state, path)
        retained = json.loads(path.read_text())
        self.assertEqual(retained["status"], "interrupted")
        self.assertTrue(retained["dispatch_started"])
        self.assertEqual(retained["run_id"], 456)

    def test_dispatch_lost_response_persists_intent_and_does_not_duplicate(self):
        path = self.directory / "request.json"
        state = {"request": "fixture-request", "workflow_ref": "master"}
        inputs = {"candidate": self.identity["candidate_id"], "attestation": m.encode_attestation(self.document)}
        class Dispatch:
            def api(self, *args, **kwargs):
                raise ValueError("fixture lost response")
        with self.assertRaisesRegex(ValueError, "lost response"):
            m.dispatch(Dispatch(), "release-publish.yml", inputs, state, path)
        self.assertTrue(json.loads(path.read_text())["dispatch_started"])
        with patch.object(m, "discover", return_value=None), patch.object(m.time, "monotonic", side_effect=[0, 121]):
            with self.assertRaisesRegex(ValueError, "outcome unknown"):
                m.dispatch(Dispatch(), "release-publish.yml", inputs, state, path)


class WorkflowRef(unittest.TestCase):
    """Dispatch workflow refs must run the candidate's own release workflows."""

    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory(prefix="subyard-workflow-ref-", dir="/tmp")
        self.directory = Path(self.temporary.name)
        _, self.prepared, self.identity = fixture(self.directory)
        self.commit = self.identity["commit"]
        self.github = FakeGitHub(self.identity)
        self.state_dir = self.directory / "state"
        self.request = self.state_dir / "requests" / ("1.2.3-" + self.commit + ".json")
        self.branch = "release/1.2.3-" + self.commit[:12]
        self.dispatched = []
        self.enterContext(patch.object(m, "published_upgrade_baseline_refusals", return_value=[]))

    def tearDown(self):
        self.temporary.cleanup()

    def move_master(self):
        self.github.files["master"][".github/workflows/release.yml"] = "e" * 40
        self.github.branch_heads["master"] = "d" * 40
        self.github.heads.remove("master")

    def hotfix_branch(self, name="release/0.26.y"):
        self.github.files[name] = dict(self.github.files[self.commit])
        self.github.heads.append(name)

    def prepare(self, *extra):
        def dispatch(github, workflow, inputs, state, path):
            self.dispatched.append(state["workflow_ref"])
            return {"id": 123, "run_attempt": 1}
        def fetch(github, candidate, destination):
            shutil.copytree(self.prepared, destination)
            return self.identity
        argv = ["release-publication", "--state-dir", str(self.state_dir), "prepare",
                "--version", "1.2.3", "--commit", self.commit, *extra]
        with patch.object(sys, "argv", argv), patch.object(m, "GitHub", return_value=self.github), \
             patch.object(m, "dispatch", side_effect=dispatch), patch.object(m, "fetch", side_effect=fetch), \
             redirect_stdout(io.StringIO()):
            return m.main()

    def refused(self, *extra):
        with self.assertRaises(ValueError) as refused:
            self.prepare(*extra)
        self.assertEqual(self.dispatched, [])
        self.assertFalse(self.request.exists())
        self.assertTrue(str(refused.exception).endswith("Nothing was dispatched."))
        return str(refused.exception)

    def test_default_branch_is_preferred_and_hotfix_branch_is_selected_after_master_moves(self):
        self.hotfix_branch("a-branch")
        self.assertEqual(m.select_workflow_ref(self.github, "1.2.3", self.commit), ("master", []))
        self.move_master()
        self.hotfix_branch("release/0.26.y")
        self.assertEqual(m.select_workflow_ref(self.github, "1.2.3", self.commit), ("release/0.26.y", []))
        self.assertEqual(self.prepare(), 0)
        self.assertEqual(self.dispatched, ["release/0.26.y"])
        self.assertEqual(json.loads(self.request.read_text())["workflow_ref"], "release/0.26.y")

    def test_only_default_and_release_branches_are_dispatch_refs(self):
        allowed = "use the default branch master or a release/** branch"
        # A candidate-headed branch outside the release environment's deployment branches.
        self.move_master()
        self.hotfix_branch("a-branch")
        message = self.refused()
        self.assertIn("    a-branch: not allowed; " + allowed + "\n", message)
        self.assertLess(message.index("master: head "), message.index("a-branch: not allowed"))
        self.assertIn("git push origin " + self.branch, message)
        message = self.refused("--workflow-ref", "a-branch")
        self.assertIn("--workflow-ref a-branch is not allowed; " + allowed, message)
        self.assertNotIn("a-branch: head", message)
        message = self.refused("--workflow-ref", "missing-branch")
        self.assertIn("--workflow-ref missing-branch is not allowed; " + allowed, message)
        self.assertIn("--workflow-ref missing-branch is not a branch", message)
        # A release branch at the candidate passes, selected or explicit; the other branch stays unused.
        self.hotfix_branch(self.branch)
        self.assertEqual(m.select_workflow_ref(self.github, "1.2.3", self.commit), (self.branch, []))
        self.assertEqual(m.select_workflow_ref(self.github, "1.2.3", self.commit, self.branch), (self.branch, []))
        self.assertEqual(self.prepare("--workflow-ref", self.branch), 0)
        self.assertEqual(self.dispatched, [self.branch])

    def test_identical_workflow_files_do_not_allow_a_non_candidate_default_head(self):
        self.github.branch_heads["master"] = "d" * 40
        self.github.heads.remove("master")
        for extra in ((), ("--workflow-ref", "master")):
            message = self.refused(*extra)
            self.assertIn("master: head " + "d" * 40 + " is not candidate " + self.commit, message)
            self.assertIn("git push origin " + self.branch, message)
        self.hotfix_branch()
        self.assertEqual(self.prepare(), 0)
        self.assertEqual(self.dispatched, ["release/0.26.y"])

    def test_candidate_head_inventory_is_rechecked_before_selection(self):
        self.move_master()
        self.hotfix_branch()
        self.github.branch_heads["release/0.26.y"] = "c" * 40
        self.assertIn("release/0.26.y: head " + "c" * 40 + " is not candidate", self.refused())
        del self.github.files["release/0.26.y"]
        self.assertIn("release/0.26.y: branch not found", self.refused())

    def test_undispatched_retained_preparation_can_retarget_a_validated_candidate_branch(self):
        self.request.parent.mkdir(parents=True)
        state = {"request": "retained", "version": "1.2.3", "commit": self.commit,
                 "repository": self.github.repository, "workflow_ref": "master"}
        m.write_json(self.request, state)
        retained = self.request.read_bytes()
        self.github.branch_heads["master"] = "d" * 40
        with self.assertRaisesRegex(ValueError, "master: head .* is not candidate"):
            self.prepare()
        self.assertEqual(self.dispatched, [])
        self.assertEqual(self.request.read_bytes(), retained)
        self.hotfix_branch(self.branch)
        self.github.branch_heads[self.branch] = "c" * 40
        with self.assertRaisesRegex(ValueError, "head .* is not candidate"):
            self.prepare("--workflow-ref", self.branch)
        self.assertEqual(self.request.read_bytes(), retained)
        self.github.branch_heads[self.branch] = self.commit
        self.assertEqual(self.prepare("--workflow-ref", self.branch), 0)
        self.assertEqual(self.dispatched, [self.branch])
        recorded = json.loads(self.request.read_text())
        self.assertEqual(recorded["workflow_ref"], self.branch)
        self.assertEqual(recorded["request"], state["request"])

    def test_missing_published_baseline_blocks_preparation_and_reports_other_refusals(self):
        self.move_master()
        with patch.object(m, "published_upgrade_baseline_refusals", return_value=["published release v1.2.2 is missing from the baseline matrix"]):
            message = self.refused()
        self.assertIn("no workflow ref runs candidate", message)
        self.assertIn("published release v1.2.2 is missing", message)

    def test_each_release_workflow_file_must_match_the_candidate(self):
        for path in m.WORKFLOW_REF_FILES[1:]:
            with self.subTest(path=path):
                self.github.files["master"] = dict(self.github.files[self.commit], **{path: "e" * 40})
                ref, refusals = m.select_workflow_ref(self.github, "1.2.3", self.commit)
                self.assertIsNone(ref)
                self.assertIn("master: " + path + " differs from the candidate", refusals[0])

    def test_missing_branch_names_exact_release_branch_commands(self):
        self.move_master()
        message = self.refused()
        self.assertIn("no workflow ref runs candidate " + self.commit + " unchanged:", message)
        self.assertIn("master: head " + "d" * 40 + " is not candidate " + self.commit, message)
        self.assertIn("master: .github/workflows/release.yml differs from the candidate", message)
        self.assertIn("then repeat this command:\n    git branch " + self.branch + " " + self.commit +
                      "\n    git push origin " + self.branch + "\n", message)
        files, self.github.files = self.github.files, {}
        message = self.refused()
        self.assertIn("candidate commit " + self.commit + " is not on GitHub\n", message)
        self.assertIn("git push origin " + self.branch, message)
        self.github.files = {self.commit: {}, "master": files["master"]}
        message = self.refused()
        self.assertIn("candidate commit " + self.commit + " has no release workflow files", message)
        self.assertNotIn("git branch", message)

    def test_unknown_policy_refuses_without_branch_hint(self):
        for ref in (self.commit, "master"):
            self.github.files[ref][".github/workflows/release.yml"] = "f" * 40
        message = self.refused()
        self.assertIn("blob " + "f" * 40 + " has an unknown preparation workflow policy", message)
        self.assertNotIn("git branch", message)
        del self.github.files[self.commit]["dev/release-assets.sh"]
        message = self.refused()
        self.assertIn("lacks dev/release-assets.sh", message)
        self.assertIn("unknown preparation workflow policy", message)

    def test_explicit_ref_is_checked_like_a_selected_ref(self):
        self.move_master()
        self.hotfix_branch()
        message = self.refused("--workflow-ref", "master")
        self.assertIn("master: .github/workflows/release.yml differs", message)
        self.assertIn("repeat this command with --workflow-ref " + self.branch + ":", message)
        self.assertIn("--workflow-ref missing-branch is not a branch", self.refused("--workflow-ref", "missing-branch"))
        self.assertIn("--workflow-ref " + self.commit + " is not a branch", self.refused("--workflow-ref", self.commit))
        for invalid in ("../master", "-x", "branch/", "a b"):
            with self.subTest(ref=invalid):
                self.assertIn("invalid --workflow-ref", self.refused("--workflow-ref=" + invalid))
        self.assertEqual(self.prepare("--workflow-ref", "release/0.26.y"), 0)
        self.assertEqual(self.dispatched, ["release/0.26.y"])

    def test_occupied_stable_tag_refuses_with_every_independent_refusal(self):
        self.move_master()
        self.github.ref = {"object": {"type": "commit", "sha": self.commit}}
        message = self.refused()
        self.assertLess(message.index("master: "), message.index("stable tag v1.2.3 is already occupied"))
        self.assertIn("git branch " + self.branch, message)
        self.github.files["master"] = dict(self.github.files[self.commit])
        self.github.ref = {"object": {"type": "tag", "sha": "t" * 40}}
        self.github.tag = {"message": "Subyard candidate r9-a2 identity " + "c" * 64 + "\n",
                           "object": {"type": "commit", "sha": self.commit}}
        message = self.refused()
        self.assertIn("v1.2.3 already belongs to candidate r9-a2 of this commit; continue it with: "
                      "dev/release.sh publish --candidate r9-a2", message)
        self.github.tag["object"]["sha"] = "d" * 40
        self.assertIn("v1.2.3 is already occupied", self.refused())

    def test_resume_keeps_retained_ref_after_master_moves_and_refuses_a_conflicting_one(self):
        self.assertEqual(self.prepare(), 0)
        state = json.loads(self.request.read_text())
        state["dispatch_started"] = True
        m.write_json(self.request, state)
        self.move_master()
        # The stable tag of this candidate's own publication must not block a resume.
        self.github.ref = {"object": {"type": "commit", "sha": self.commit}}
        self.assertEqual(self.prepare(), 0)
        self.assertEqual(self.prepare("--workflow-ref", "master"), 0)
        self.assertEqual(self.dispatched, ["master"] * 3)
        retained = self.request.read_bytes()
        self.hotfix_branch()
        with self.assertRaises(ValueError) as refused:
            self.prepare("--workflow-ref", "release/0.26.y")
        self.assertIn("already uses workflow ref master; repeat the command without --workflow-ref "
                      "or with --workflow-ref master", str(refused.exception))
        self.assertEqual(self.dispatched, ["master"] * 3)
        self.assertEqual(self.request.read_bytes(), retained)


class BrokerRepository(unittest.TestCase):
    def test_refresh_is_bounded_and_preserves_401_when_no_retry_fits(self):
        for budget, refreshed in ((5, True), (5, False), (None, False)):
            now = 0
            def clock():
                return now
            def request(command, **kwargs):
                nonlocal now
                if command[0] == "gh":
                    now += 1
                    return subprocess.CompletedProcess(command, 1, stdout="", stderr="gh: failed (HTTP 401)")
                expected_timeout = 4 if budget else 20
                self.assertEqual(kwargs["timeout"], expected_timeout)
                now += kwargs["timeout"]
                if not refreshed:
                    raise subprocess.TimeoutExpired(command, kwargs["timeout"])
                return subprocess.CompletedProcess(command, 0, stdout="fixture-refreshed", stderr="")
            with self.subTest(budget=budget, refreshed=refreshed), \
                 patch.dict(os.environ, {m.BROKER_RUN_CONTEXT: "{}"}), \
                 patch.object(m.time, "monotonic", side_effect=clock), \
                 patch.object(m.subprocess, "run", side_effect=request) as calls:
                with self.assertRaisesRegex(ValueError, "GitHub API failed: GET actions/runs/123 HTTP 401"):
                    m.GitHub().api("actions/runs/123", retry_until=budget)
                self.assertEqual(calls.call_count, 2)

    def test_expired_broker_token_is_refreshed_once(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as raw:
            directory = Path(raw)
            calls, broker_calls = directory / "gh-calls", directory / "broker-calls"
            fake = directory / "bin"
            fake.mkdir()
            (fake / "gh").write_text(
                '#!/bin/sh\nprintf "call\\n" >> "$TEST_GH_CALLS"\n'
                'if [ "$GH_TOKEN" = expired ] || [ "$TEST_RETRY_OK" = no ]; then\n'
                '  printf partial\n  printf "gh: failed (HTTP %s)\\n" "$TEST_HTTP_STATUS" >&2\n  exit 1\nfi\n'
                'printf \'{"ok":true}\\n\'\n')
            (fake / "subyard-github").write_text(
                '#!/bin/sh\nprintf "%s\\n" "$*" >> "$TEST_BROKER_CALLS"\n'
                '[ "$TEST_REFRESH_OK" = yes ] || exit 1\nprintf "refreshed\\n"\n')
            for name in ("gh", "subyard-github"):
                (fake / name).chmod(0o755)
            for broker, status, refresh_ok, retry_ok in ((True, 401, True, True), (False, 401, True, True),
                                                       (True, 403, True, True), (True, 401, False, True),
                                                       (True, 401, True, False)):
                for download in (False, True):
                    with self.subTest(broker=broker, status=status, refresh_ok=refresh_ok,
                                      retry_ok=retry_ok, download=download):
                        calls.unlink(missing_ok=True)
                        broker_calls.unlink(missing_ok=True)
                        env = {**os.environ, "PATH": str(fake) + os.pathsep + os.environ["PATH"],
                               "GH_TOKEN": "expired", "TEST_HTTP_STATUS": str(status),
                               "TEST_REFRESH_OK": "yes" if refresh_ok else "no",
                               "TEST_RETRY_OK": "yes" if retry_ok else "no",
                               "TEST_GH_CALLS": str(calls), "TEST_BROKER_CALLS": str(broker_calls)}
                        env.pop(m.BROKER_RUN_CONTEXT, None)
                        if broker:
                            env[m.BROKER_RUN_CONTEXT] = "{}"
                        refreshed = broker and status == 401 and refresh_ok
                        destination = directory / "download"
                        with patch.dict(os.environ, env, clear=True):
                            github = m.GitHub("owner/release")
                            def call():
                                return github.download("releases/assets/123", destination) if download else github.api("actions/runs/123")
                            if refreshed and retry_ok:
                                result = call()
                                self.assertEqual(json.loads(destination.read_text()) if download else result, {"ok": True})
                            else:
                                with self.assertRaisesRegex(ValueError, "GitHub (API|download) failed.* HTTP " + str(status)):
                                    call()
                            self.assertEqual(os.environ["GH_TOKEN"], "refreshed" if refreshed else "expired")
                        self.assertEqual(calls.read_text().splitlines(), ["call"] * (2 if refreshed else 1))
                        if broker and status == 401:
                            self.assertEqual(broker_calls.read_text(), "run --repo owner/release -- printenv GH_TOKEN\n")
                        else:
                            self.assertFalse(broker_calls.exists())

    def test_guard_accepts_only_the_release_repository_under_the_broker(self):
        broker = {m.BROKER_RUN_CONTEXT: "{}"}
        m.broker_repository_guard("Subyard/Subyard", [], {})
        m.broker_repository_guard("Subyard/Subyard", [], {"GH_REPO": "other/repo"})
        m.broker_repository_guard("Subyard/Subyard", [], {**broker, "GH_REPO": "subyard/subyard"})
        for environ, issued in (({**broker, "GH_REPO": "owner/private"}, "repository owner/private"),
                                (broker, "the broker default installation")):
            with self.assertRaises(ValueError) as refused:
                m.broker_repository_guard("Subyard/Subyard", ["preflight", "--output", "a b"], environ)
            self.assertIn(issued, str(refused.exception))
            self.assertTrue(str(refused.exception).endswith(
                "\n    subyard-github run --repo Subyard/Subyard -- dev/release.sh preflight --output 'a b'"))

    def test_mismatched_broker_repository_refuses_before_any_github_call(self):
        with tempfile.TemporaryDirectory() as raw:
            directory = Path(raw)
            calls = directory / "gh-calls"
            fake = directory / "bin"
            fake.mkdir()
            (fake / "gh").write_text("#!/bin/sh\necho \"$@\" >> " + str(calls) + "\nexit 1\n")
            (fake / "gh").chmod(0o755)
            env = {**os.environ, "PATH": str(fake) + os.pathsep + os.environ["PATH"],
                   m.BROKER_RUN_CONTEXT: "{}", "GH_REPO": "owner/private", "GITHUB_REPOSITORY": "Subyard/Subyard"}
            for action in (["preflight", "--output", str(directory / "out")],
                           ["prepare", "--version", "1.2.3", "--commit", "a" * 40],
                           ["publish", "--candidate", "c1"]):
                result = subprocess.run([sys.executable, "-B", str(ROOT / "dev/release-publication.py"),
                                         "--state-dir", str(directory / "state"), *action],
                                        env=env, text=True, capture_output=True)
                self.assertEqual(result.returncode, 2, result.stderr)
                self.assertIn("issued for repository owner/private, but this release targets Subyard/Subyard", result.stderr)
                self.assertIn("subyard-github run --repo Subyard/Subyard -- dev/release.sh --state-dir", result.stderr)
            self.assertFalse(calls.exists())
            self.assertFalse((directory / "state").exists())

class HostedChecks(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory(prefix="subyard-ci-hosted-", dir="/tmp")
        self.addCleanup(self.temporary.cleanup)
        self.directory = Path(self.temporary.name)
        _, self.prepared, self.identity = fixture(self.directory)
        self.output, self.root, _ = accepted(self.directory, self.prepared, self.identity)
        remote = self.directory / "remote"
        remote.mkdir()
        self.remote, _, _ = accepted(remote, self.prepared, self.identity)
        receipt = json.loads((self.remote / "receipt.json").read_text())
        receipt["environment"] = {"system": "Linux", "machine": "x86_64", "go": "go version hosted-runner"}
        result = receipt["checks"]["profile:sample"]
        result["execution_environment"] = receipt["environment"]
        # Independent prepared collectors can produce different gzip transport bytes.
        with (self.remote / "candidate-bundle.tar.gz").open("ab") as stream:
            stream.write(b"\n")
        receipt["candidate_bundle_sha256"] = m.a.digest(self.remote / "candidate-bundle.tar.gz")
        m.a.save(self.remote, receipt)
        capture_attempts(self.remote, {"profile:sample"})
        root, receipt = m.a.load_bound(self.output)
        receipt["checks"]["profile:sample"] = {"status": "pending"}
        m.a.save(self.output, receipt)
        self.policy = next(iter(m.a.CI_HOSTED_POLICIES))
        self.run = {"id": 456, "run_attempt": 1, "status": "completed", "conclusion": "success",
                    "workflow_id": 88, "event": "workflow_dispatch", "head_sha": self.identity["commit"],
                    "repository": {"full_name": m.REPOSITORY}, "display_title": "Subyard hosted-request"}
        self.job = {"id": 789, "name": "profile:sample", "status": "completed", "conclusion": "success",
                    "head_sha": self.identity["commit"]}
        self.state = {"request": "hosted-request", "identity_sha256": m.identity_hash(self.identity), "checks": ["profile:sample"]}
        m.write_json(self.directory / "ci-hosted.json", self.state)
        owner = self
        self.attempt_jobs, self.reruns = {}, []
        self.artifacts = [{"id": 99, "name": "ci-hosted-0", "expired": False, "size_in_bytes": 10000}]
        # Nested retry runs: run dicts, their jobs by (run, attempt) and their artifacts by run.
        self.chain, self.chain_jobs, self.chain_artifacts = [], {}, {}
        class HostedGitHub(FakeGitHub):
            def api(self, path, method="GET", payload=None, missing=False):
                if path == "actions/workflows/release-vm.yml":
                    return {"id": 88}
                for run in owner.chain:
                    if path.startswith(f"actions/runs/{run['id']}/attempts/"):
                        return {**copy.deepcopy(run), "run_attempt": int(path.rsplit("/", 1)[1])}
                if path.startswith("actions/runs/456/attempts/"):
                    return {**copy.deepcopy(owner.run), "run_attempt": int(path.rsplit("/", 1)[1])}
                if path == "actions/runs/456":
                    return copy.deepcopy(owner.run)
                if path == "actions/runs/456/rerun-failed-jobs" and method == "POST":
                    owner.reruns.append(owner.run["run_attempt"])
                    owner.run.update(run_attempt=owner.run["run_attempt"] + 1, status="queued")
                    return None
                if path.startswith("contents/.github/workflows/release-vm.yml?ref="):
                    return {"type": "file", "path": ".github/workflows/release-vm.yml", "sha": owner.policy}
                return super().api(path, method, payload, missing)
            def pages(self, path, key=None):
                if path == "actions/workflows/release-vm.yml/runs":
                    return copy.deepcopy([owner.run, *owner.chain])
                if (match := re.fullmatch(r"actions/runs/([0-9]+)/attempts/([0-9]+)/jobs", path)) and int(match[1]) in {run["id"] for run in owner.chain}:
                    return copy.deepcopy(owner.chain_jobs.get((int(match[1]), int(match[2])), []))
                if (match := re.fullmatch(r"actions/runs/([0-9]+)/artifacts", path)) and int(match[1]) in {run["id"] for run in owner.chain}:
                    return copy.deepcopy(owner.chain_artifacts.get(int(match[1]), []))
                if path.startswith("actions/runs/456/attempts/") and path.endswith("/jobs"):
                    attempt = int(path.split("/")[4])
                    return copy.deepcopy(owner.attempt_jobs.get(attempt, [owner.job] if attempt == 1 else []))
                if path == "actions/runs/456/artifacts":
                    return copy.deepcopy(owner.artifacts)
                return super().pages(path, key)
            def download(self, path, destination):
                artifacts = [*owner.artifacts, *itertools.chain.from_iterable(owner.chain_artifacts.values())]
                artifact = next((item for item in artifacts if path == f"actions/artifacts/{item['id']}/zip"), None)
                if artifact:
                    destination.write_bytes(owner.archive(artifact.get("attempt"), artifact.get("run", 456)))
                    return
                return super().download(path, destination)
        self.github = HostedGitHub(self.identity)
        self.addCleanup(patch.stopall)
        patch.object(m.a, "CI_HOSTED_CHECKS", frozenset({"profile:sample"})).start()
        self.receipt_mutation = lambda value: None
        self.execution_attempt = 1

    def archive(self, attempt=None, run_id=456):
        receipt = json.loads((self.remote / "receipt.json").read_text())
        self.receipt_mutation(receipt)
        selected = {"selected": ["profile:sample"], "state": "finished", "capture_status": "recorded", "selected_status": "passed"}
        raw = (json.dumps(receipt, sort_keys=True) + "\n").encode()
        selected["receipt_sha256"] = hashlib.sha256(raw).hexdigest()
        stream = io.BytesIO()
        with zipfile.ZipFile(stream, "w") as archive:
            archive.writestr("receipt.json", raw)
            archive.writestr("runs/" + "d" * 32 + ".json", json.dumps(selected))
            archive.writestr("ci-execution.json", json.dumps({"run_id": run_id, "run_attempt": attempt or self.execution_attempt,
                "head_sha": self.identity["commit"], "check": "profile:sample"}))
            for pattern in ("*.log", "attempts/*.json", "manifests/*.json"):
                for path in self.remote.glob(pattern):
                    archive.write(path, str(path.relative_to(self.remote)))
        return stream.getvalue()

    def collect(self):
        with redirect_stdout(io.StringIO()) as report:
            m.collect_ci(self.github, self.directory, self.identity)
        _, receipt = m.a.load_bound(self.output)
        return receipt["checks"]["profile:sample"], report.getvalue()

    def test_success_preserves_original_attempt_runner_and_exact_candidate(self):
        result, report = self.collect()
        self.assertEqual(result["execution"], "ci-hosted")
        self.assertIn("CI-HOSTED profile:sample run=456 job=789", report)
        record, manifest = m.a.original_attempt(self.output, m.a.load_bound(self.output)[1], "profile:sample", result)
        self.assertEqual(record["result"]["execution_environment"]["go"], "go version hosted-runner")
        self.assertEqual(manifest["candidate"]["candidate_sha256"], m.identity_hash(self.identity))
        self.assertNotEqual(manifest["candidate"]["candidate_bundle_sha256"], m.a.load_bound(self.output)[1]["candidate_bundle_sha256"])
        document = m.attestation(self.output, self.identity)
        m.validate_attestation(document, self.identity, self.root)
        self.assertTrue(m.publish_remote(self.github, self.prepared, document, self.root)["immutable"])
        self.assertFalse((self.directory / "ci-hosted-downloads/456-1-99/source").exists())
        self.assertEqual(self.collect()[1], "")

    def test_wrong_sha_failed_job_unknown_policy_foreign_candidate_missing_cleanup_and_stale_attempt_stay_open(self):
        def foreign(receipt):
            receipt["preparation"]["candidate_id"] = "r999-a1"
        def cleanup(receipt):
            receipt["checks"]["profile:sample"].pop("cleanup", None)
        for case in ("sha", "job", "policy", "candidate", "cleanup", "attempt", "running"):
            with self.subTest(case=case):
                original_run, original_job, original_policy = copy.deepcopy(self.run), copy.deepcopy(self.job), self.policy
                if case == "sha": self.run["head_sha"] = "f" * 40
                if case == "job": self.job["conclusion"] = "failure"
                if case == "policy": self.policy = "f" * 40
                if case == "candidate": self.receipt_mutation = foreign
                if case == "cleanup": self.receipt_mutation = cleanup
                if case == "attempt": self.execution_attempt = 2
                if case == "running": self.job["status"] = "in_progress"
                result, report = self.collect()
                self.assertEqual(result, {"status": "pending"})
                self.assertIn("CI-HOSTED-SKIP profile:sample:", report)
                self.run, self.job, self.policy = original_run, original_job, original_policy
                self.receipt_mutation = lambda value: None
                self.execution_attempt = 1
                shutil.rmtree(self.directory / "ci-hosted-downloads", ignore_errors=True)

    def test_hosted_pass_that_fails_the_lane_rule_stays_open(self):
        counts = m.a.pass_counts
        def hosted(directory, name, result, declared=None, tier=None):
            return ((False, "granted lease has no confirmed release", None) if result.get("execution") == "ci-hosted"
                    else counts(directory, name, result, declared, tier))
        with patch.object(m.a, "pass_counts", side_effect=hosted) as counted:
            result, report = self.collect()
        self.assertEqual(result, {"status": "pending"})
        self.assertIn("profile:sample: hosted evidence is not a complete PASS: granted lease has no confirmed release", report)
        self.assertTrue(any(call.args[2].get("execution") == "ci-hosted" for call in counted.call_args_list))

    def test_hosted_pass_keeps_grant_order_through_collection_and_reload(self):
        # r5: two typed grants, D then B, stay in grant order as the immutable attempt records them.
        root, receipt = m.a.load_bound(self.remote)
        result = receipt["checks"]["profile:sample"]
        (self.remote / result["log"]).write_text(TWO_GRANTS_LOG)
        result.update(log_sha256=m.a.digest(self.remote / result["log"]), environments=TWO_GRANTS)
        result["original_attempt"] = m.a.completed_attempt(self.remote, root, receipt, "profile:sample", result)
        m.a.save(self.remote, receipt)
        result, _ = self.collect()
        self.assertEqual((result["execution"], result["environments"]), ("ci-hosted", TWO_GRANTS))
        self.assertEqual(m.a.load_bound(self.output)[1]["checks"]["profile:sample"]["environments"], TWO_GRANTS)
        m.attestation(self.output, self.identity)

    def test_hosted_pass_without_cleanup_measurements_counts_by_its_lane_records(self):
        # r5: untagged guest cleanup phases never decide a slot lane, absent or failed.
        root, receipt = m.a.load_bound(self.remote)
        result = receipt["checks"]["profile:sample"]
        for key in ("cleanup", "cleanup_status"):
            result.pop(key, None)
        result["original_attempt"] = m.a.completed_attempt(self.remote, root, receipt, "profile:sample", result)
        m.a.save(self.remote, receipt)
        result, _ = self.collect()
        self.assertEqual((result["status"], result["execution"]), ("passed", "ci-hosted"))

    def test_publication_rechecks_job_and_refuses_tampered_hosted_policy_or_runner(self):
        self.collect()
        document = m.attestation(self.output, self.identity)
        for field, value in (("policy", "f" * 40), ("head_sha", "f" * 40), ("candidate_sha256", "f" * 64)):
            invalid = copy.deepcopy(document)
            invalid["checks"]["profile:sample"]["ci_hosted"][field] = value
            with self.subTest(field=field), self.assertRaises(ValueError):
                m.validate_attestation(invalid, self.identity, self.root)
        invalid = copy.deepcopy(document)
        invalid["checks"]["profile:sample"]["execution_environment"]["go"] = "tampered"
        with self.assertRaises(ValueError):
            m.validate_attestation(invalid, self.identity, self.root)
        self.job["conclusion"] = "failure"
        with self.assertRaisesRegex(ValueError, "job has not passed"):
            m.publish_remote(self.github, self.prepared, document, self.root)
        self.assertIsNone(self.github.release)

    def test_candidate_without_v6_publisher_keeps_v5_and_v6_candidate_shares_manifest_sources(self):
        capture_attempts(self.output)
        self.collect()
        # Publication runs the candidate's own publisher, so a candidate without v6 support keeps v5.
        self.assertFalse(m.supports_manifest_sources(self.root))
        document = m.attestation(self.output, self.identity)
        self.assertEqual(document["schema_version"], 5)
        self.assertEqual(len(document["manifests"]), 2)
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            self.assertTrue(m.supports_manifest_sources(fixture(Path(temporary), manifest_sources=True)[0]))
        compact, sources = m.compact_manifests(document["manifests"])
        self.assertEqual(len(sources), 1)
        v6 = {**document, "schema_version": 6, "manifests": compact, "manifest_sources": sources}
        with patch.object(m, "supports_manifest_sources", return_value=True):
            compacted = m.attestation(self.output, self.identity)
            self.assertEqual(m.publication_preflight(self.output, [], self.github)["manifest_count"], 2)
        self.assertEqual(compacted, v6)
        self.assertEqual(m.v5_attestation(compacted), document)
        pointer = json.loads(base64.b64decode(m.encode_attestation(compacted, self.github, force_blob=True)))
        self.assertEqual(m.decode_attestation(pointer, self.github), compacted)
        source, manifest = next(iter(sources)), next(iter(compact))
        other = next(sha for sha in compact if sha != manifest)
        def entry(item):
            next(iter(item["manifest_sources"][source].values()))[1] = "0" * 64
        for mutate in (lambda item: item["manifest_sources"].update({"a" * 64: item["manifest_sources"][source]}),
                       lambda item: item["manifest_sources"].update({"b" * 64: {}}), entry,
                       lambda item: item["manifests"][manifest].update(source_entries_sha256="c" * 64),
                       lambda item: item["manifests"][manifest].update(source_entries={}),
                       lambda item: item["manifests"][manifest]["candidate"].update(candidate_bundle_sha256="d" * 64),
                       lambda item: item["manifests"].update({manifest: item["manifests"][other]}),
                       lambda item: item.pop("manifest_sources"),
                       lambda item: item.update(schema_version=5)):
            invalid = copy.deepcopy(compacted)
            mutate(invalid)
            with self.assertRaises(ValueError):
                m.validate_attestation(invalid, self.identity, self.root)
        with patch.object(m, "ATTESTATION_EXPANDED_MANIFEST_BYTE_LIMIT", len(m.a.evidence_bytes(sources[source]))), \
             self.assertRaisesRegex(ValueError, "expanded attestation manifests exceed"):
            m.validate_attestation(compacted, self.identity, self.root)
        # publish_remote is publish-ci validation by the candidate's own module.
        self.assertTrue(m.publish_remote(self.github, self.prepared, pointer, self.root)["immutable"])

    def test_resume_keeps_dispatched_v5_state_and_rebinds_undispatched_v5_state(self):
        capture_attempts(self.output)
        self.collect()
        legacy = m.attestation(self.output, self.identity)
        with patch.object(m, "supports_manifest_sources", return_value=True):
            document = m.attestation(self.output, self.identity)
        self.assertEqual(document["schema_version"], 6)
        state = {"request": "r", "attestation_sha256": m.identity_hash(document)}
        self.assertIs(m.resumed_attestation(state, document), document)
        state = {"request": "r", "attestation_sha256": m.identity_hash(legacy), "dispatch_started": True}
        self.assertEqual(m.resumed_attestation(state, document), legacy)
        self.assertEqual(state["attestation_sha256"], m.identity_hash(legacy))
        state = {"request": "r", "attestation_sha256": m.identity_hash(legacy)}
        with redirect_stdout(io.StringIO()) as printed:
            self.assertIs(m.resumed_attestation(state, document), document)
        self.assertEqual(state["attestation_sha256"], m.identity_hash(document))
        self.assertIn("replaces_undispatched_v5=" + m.identity_hash(legacy), printed.getvalue())
        state = {"request": "r", "attestation_sha256": "f" * 64}
        self.assertIs(m.resumed_attestation(state, document), document)
        self.assertEqual(state["attestation_sha256"], "f" * 64)  # Other changes still refuse in publish.

    def test_many_hosted_manifests_fit_transport_limits_with_shared_sources(self):
        # Shape of a full release: one manifest per hosted check, identical ~250 KiB source inventories.
        entries = {f"src/file-{index:05}.go": ["regular", hashlib.sha256(str(index).encode()).hexdigest()]
                   for index in range(2500)}
        candidate = {"version": "1.2.3", "source_fingerprint": "1" * 64, "runtime_file": "subyard.tar.gz",
                     "runtime_sha256": "2" * 64, "release_files": {"subyard.tar.gz": "2" * 64}, "candidate_sha256": "3" * 64}
        manifests = {}
        for index in range(100):
            manifest = {"schema_version": 1, "environment": {"system": "Linux", "machine": "x86_64", "go": "go"},
                        "candidate": {**candidate, "candidate_bundle_sha256": hashlib.sha256(str(index).encode()).hexdigest()},
                        "source_entries": entries}
            manifests[m.a.evidence_hash(manifest)] = manifest
        self.assertGreater(len(m.a.evidence_bytes(entries)), 200 << 10)
        self.assertGreater(len(m.canonical(manifests).encode()), m.ATTESTATION_BYTE_LIMIT)
        compact, sources = m.compact_manifests(manifests)
        compact_bytes = m.canonical({"manifests": compact, "manifest_sources": sources}).encode()
        self.assertLess(len(compact_bytes), 1 << 20)
        self.assertLess(len(zlib.compress(compact_bytes)), m.ATTESTATION_BLOB_BYTE_LIMIT)
        self.assertEqual(m.expand_manifests(compact, sources), manifests)

    def test_async_dispatch_persists_lost_response_and_resume_does_not_dispatch_again(self):
        path = self.directory / "async.json"
        state = {"request": "hosted-request", "workflow_ref": "release-branch"}
        class Lost:
            def api(self, *args):
                raise ValueError("lost response")
        with self.assertRaisesRegex(ValueError, "lost response"):
            m.dispatch(Lost(), "release-vm.yml", {"checks": "[]"}, state, path, asynchronous=True)
        self.assertTrue(json.loads(path.read_text())["dispatch_started"])
        with patch.object(m, "discover", return_value=self.run):
            self.assertEqual(m.dispatch(Lost(), "release-vm.yml", {}, state, path, asynchronous=True), self.run)
        self.assertEqual(json.loads(path.read_text())["run_id"], 456)

    def test_artifact_source_members_refuse_without_import(self):
        stream = io.BytesIO(self.archive())
        with zipfile.ZipFile(stream, "a") as archive:
            archive.writestr("source/foreign.txt", "must never be imported")
        with patch.object(self, "archive", return_value=stream.getvalue()):
            result, report = self.collect()
        self.assertEqual(result, {"status": "pending"})
        self.assertIn("unsafe hosted artifact member", report)
        self.assertFalse(any((self.directory / "ci-hosted-downloads").rglob("foreign.txt")))

    def test_counted_hosted_evidence_cannot_be_transferred(self):
        self.collect()
        source = m.a.EvidenceCandidate(self.output)
        target_dir = self.directory / "transfer-target"
        target_dir.mkdir()
        target_output, _, _ = accepted(target_dir, self.prepared, self.identity)
        _, receipt = m.a.load_bound(target_output)
        receipt["checks"]["profile:sample"] = {"status": "pending"}
        m.a.save(target_output, receipt)
        target = m.a.EvidenceCandidate(target_output)
        with self.assertRaisesRegex(ValueError, "cannot be transfer sources"):
            m.a.batch_guard(target.root, target.receipt, source.root, source.receipt, "profile:sample", target.context, source.context)
        with self.assertRaisesRegex(ValueError, "cannot be transfer sources"):
            m.a.prepare_transfer(target, source, "profile:sample", self.directory / "unused", {})
        self.assertFalse(m.a.complete_direct_pass("profile:sample", source.receipt["checks"]["profile:sample"],
            source.context["commands"]["profile:sample"], source.receipt["environment"]))

    def test_start_requires_candidate_head_branch_and_resumes_one_request(self):
        (self.directory / "ci-hosted.json").unlink()
        self.github.heads = []
        with patch.object(m.a, "hosted_checks", return_value=["profile:sample"]), \
             patch.object(m, "dispatch", return_value=self.run) as dispatch, redirect_stdout(io.StringIO()) as report:
            m.start_ci_hosted(self.github, self.directory, self.identity)
            dispatch.assert_not_called()
            self.assertIn("no branch at candidate commit", report.getvalue())
            self.github.heads = ["release-branch"]
            m.start_ci_hosted(self.github, self.directory, self.identity)
            first = json.loads((self.directory / "ci-hosted.json").read_text())
            m.start_ci_hosted(self.github, self.directory, self.identity)
            second = json.loads((self.directory / "ci-hosted.json").read_text())
            self.assertEqual(first["request"], second["request"])
            self.assertEqual(first["workflow_ref"], "release-branch")
            # A candidate-headed release branch wins over the default branch, the preparation's ref over both.
            (self.directory / "ci-hosted.json").unlink()
            self.github.heads = ["master", "release/1.2.3-b", "release/1.2.3-c"]
            m.start_ci_hosted(self.github, self.directory, self.identity)
            self.assertEqual(json.loads((self.directory / "ci-hosted.json").read_text())["workflow_ref"], "release/1.2.3-b")
            (self.directory / "ci-hosted.json").unlink()
            m.start_ci_hosted(self.github, self.directory, self.identity, "release/1.2.3-c")
            self.assertEqual(json.loads((self.directory / "ci-hosted.json").read_text())["workflow_ref"], "release/1.2.3-c")
            first = json.loads((self.directory / "ci-hosted.json").read_text())
            self.assertTrue(dispatch.call_args.kwargs["asynchronous"])
            self.assertEqual(json.loads(dispatch.call_args.args[2]["checks"]), first["checks"])
            m.write_json(self.directory / "ci-hosted.json", {**first, "checks": []})
            self.assertEqual(m.hosted_open(self.directory, self.output), [])
            with self.assertRaisesRegex(ValueError, "check inventory changed"):
                m.start_ci_hosted(self.github, self.directory, self.identity)

    def test_export_preserves_incomplete_aggregate_and_uses_terminal_selection(self):
        spec = importlib.util.spec_from_file_location("hosted_export", ROOT / "dev/ci/release-vm.py")
        helper = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(helper)
        _, receipt = m.a.load_bound(self.remote)
        receipt["checks"]["p0-release-smoke"] = {"status": "pending"}
        m.a.save(self.remote, receipt)
        runs = self.remote / "runs"
        runs.mkdir()
        selection = {"selected": ["profile:sample"], "state": "finished", "capture_status": "recorded", "selected_status": "passed"}
        (runs / ("d" * 32 + ".json")).write_text(json.dumps(selection))
        destination = self.directory / "export"
        with patch.dict(os.environ, {"GITHUB_RUN_ID": "456", "GITHUB_RUN_ATTEMPT": "1", "GITHUB_SHA": self.identity["commit"]}):
            helper.export(self.remote, destination, "profile:sample")
            exported = json.loads((destination / "receipt.json").read_text())
            self.assertEqual(exported["checks"]["p0-release-smoke"], {"status": "pending"})
            self.assertEqual(exported["reproducible_result"], "incomplete")
            self.assertFalse((destination / "source").exists())
            selection["state"] = "running"
            (runs / ("d" * 32 + ".json")).write_text(json.dumps(selection))
            with self.assertRaisesRegex(ValueError, "terminal|did not finish"):
                helper.export(self.remote, self.directory / "failed-export", "profile:sample")
            self.assertFalse((self.directory / "failed-export").exists())

    def test_failed_selection_has_diagnostics_and_never_pass_evidence(self):
        spec = importlib.util.spec_from_file_location("hosted_export", ROOT / "dev/ci/release-vm.py")
        helper = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(helper)
        source, receipt = m.a.load_bound(self.remote)
        result = receipt["checks"]["profile:sample"]
        log = self.remote / "profile-sample-12345678.log"
        log.write_text("fixture failure: missing guest socket\n"
                       "E2E_PHASE phase=cleanup/release state=end exit_code=0\n")
        result.update(status="failed", exit_code=1, log=log.name, log_sha256=m.a.digest(log))
        result["original_attempt"] = m.a.completed_attempt(self.remote, source, receipt, "profile:sample", result)
        m.a.save(self.remote, receipt)
        (self.remote / "events.jsonl").write_text('{"event":"check-result","status":"failed"}\n')
        runs = self.remote / "runs"
        runs.mkdir()
        selection = {"selected": ["profile:sample"], "state": "finished", "capture_status": "recorded", "selected_status": "failed"}
        record = runs / ("d" * 32 + ".json")
        record.write_text(json.dumps(selection))
        for outcome, native_status, code, termination, state in (
            ("failure", "failed", 1, "exit", "finished"),
            ("timeout", "failed", 124, "timeout", "finished"),
            ("cancelled", "interrupted", 143, "signal", "running"),
        ):
            with self.subTest(outcome=outcome):
                result.update(status=native_status, exit_code=code, termination=termination)
                result["original_attempt"] = m.a.completed_attempt(self.remote, source, receipt, "profile:sample", result)
                m.a.save(self.remote, receipt)
                selection["state"] = state
                record.write_text(json.dumps(selection))
                destination = self.directory / outcome
                with redirect_stdout(io.StringIO()) as printed:
                    helper.diagnostic_snapshot(self.remote, destination, "profile:sample", "failure" if outcome == "timeout" else outcome)
                self.assertIn("fixture failure: missing guest socket", printed.getvalue())
                self.assertIn("cleanup/release", (destination / "cleanup.log").read_text())
                self.assertTrue((destination / "acceptance" / log.name).is_file())
                self.assertTrue((destination / "acceptance/events.jsonl").is_file())
                self.assertTrue((destination / "acceptance/receipt.json").is_file())
                self.assertTrue(list((destination / "acceptance/attempts").glob("*.json")))
                self.assertTrue((destination / "acceptance/runs" / record.name).is_file())
                self.assertEqual(json.loads((destination / "summary.json").read_text())["kind"], "diagnostics-only")
                self.assertFalse((destination / "ci-execution.json").exists())
                self.assertFalse((destination / "acceptance/source").exists())
                with self.assertRaisesRegex(ValueError, "complete PASS"):
                    helper.export(self.remote, self.directory / (outcome + "-evidence"), "profile:sample")
                self.assertFalse((self.directory / (outcome + "-evidence")).exists())

    def test_p0_failure_logs_and_early_probe_tail_are_retained_without_other_evidence(self):
        spec = importlib.util.spec_from_file_location("hosted_export", ROOT / "dev/ci/release-vm.py")
        helper = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(helper)
        state = self.directory / "e2e-state"
        logs = self.directory / "probe-logs"
        logs.mkdir()
        (logs / "results.tsv").write_text("prepare-host\tfail(23)\t1\ncheck:fixture\tskip\t0\n")
        (logs / "prepare-host.log").write_text("fixture package install refused\n")
        for route in ("services/owner/pool/generation", "yards/test-yard"):
            evidence = state / route / "evidence"
            evidence.mkdir(parents=True)
            (evidence / "p0-fixture.failure.log").write_text("padding\n" * 1000 +
                "lease keeper: failed\nbroker status: unreachable\ncapacity: exhausted\n"
                "reachability: refused\nkernel: oom-kill\npassword=fixture-p0-secret\n")
            (evidence / "source.json").write_text("must not be collected")
            (evidence / "assets.tar.gz").write_bytes(b"must not be collected")
            (evidence / "p0-linked.failure.log").symlink_to(evidence / "p0-fixture.failure.log")
        for check in ("vm:p0-full-uninstall", "p0:boundary"):
            destination = self.directory / check.replace(":", "-")
            with patch.dict(os.environ, {"FIXTURE_PASSWORD": "fixture-p0-secret"}), \
                 patch.object(helper, "DIAGNOSTIC_FILE_BYTES", 1024), redirect_stdout(io.StringIO()) as printed:
                helper.diagnostic_snapshot(self.directory / "absent", destination, check, "failure", logs, state)
            self.assertIn("fixture package install refused", printed.getvalue())
            captured = list((destination / "p0").rglob("p0-fixture.failure.log"))
            self.assertEqual(len(captured), 2)
            for path in captured:
                text = path.read_text()
                self.assertLessEqual(path.stat().st_size, 1024)
                for reason in ("lease keeper", "broker status", "capacity", "reachability", "oom-kill"):
                    self.assertIn(reason, text)
                self.assertNotIn("fixture-p0-secret", text)
            self.assertFalse(list(destination.rglob("source.json")))
            self.assertFalse(list(destination.rglob("assets.tar.gz")))
            self.assertFalse(list(destination.rglob("p0-linked.failure.log")))

    def test_partial_malformed_and_oversized_sibling_artifacts_do_not_hide_success(self):
        self.run["conclusion"] = "failure"
        pages, download = self.github.pages, self.github.download
        for index, case in enumerate(("header-only", "malformed-receipt", "malformed-zip", "oversized")):
            with self.subTest(case=case):
                stream = io.BytesIO()
                with zipfile.ZipFile(stream, "w") as archive:
                    archive.writestr("ci-execution.json", json.dumps({"run_id": 456, "run_attempt": 1,
                        "head_sha": self.identity["commit"], "check": "profile:failed"}))
                    if case == "malformed-receipt":
                        archive.writestr("receipt.json", "invalid JSON")
                payload = b"invalid zip" if case == "malformed-zip" else stream.getvalue()
                sibling = {"id": 100 + index, "name": "ci-hosted-1", "expired": False,
                           "size_in_bytes": (128 << 20) + 1 if case == "oversized" else len(payload)}
                def sibling_pages(path, key=None):
                    items = pages(path, key)
                    if path == "actions/runs/456/artifacts":
                        return [sibling, *items]  # Failed sibling precedes the valid artifact.
                    if path == "actions/runs/456/attempts/1/jobs":
                        return [*items, {**self.job, "id": 790, "name": "profile:failed", "conclusion": "failure"}]
                    return items
                def sibling_download(path, destination):
                    if path == f"actions/artifacts/{sibling['id']}/zip":
                        self.assertNotEqual(case, "oversized")
                        destination.write_bytes(payload)
                    else:
                        download(path, destination)
                with patch.object(m.a, "CI_HOSTED_CHECKS", frozenset({"profile:sample", "profile:failed"})), \
                     patch.object(self.github, "pages", side_effect=sibling_pages), \
                     patch.object(self.github, "download", side_effect=sibling_download):
                    result, report = self.collect()
                self.assertEqual(result["execution"], "ci-hosted")
                self.assertIn("CI-HOSTED profile:sample run=456 job=789", report)
                _, receipt = m.a.load_bound(self.output)
                receipt["checks"]["profile:sample"] = {"status": "pending"}
                m.a.save(self.output, receipt)

    def test_matching_partial_or_malformed_artifact_keeps_check_open(self):
        for case in ("header-only", "malformed-receipt"):
            with self.subTest(case=case):
                stream = io.BytesIO()
                with zipfile.ZipFile(stream, "w") as archive:
                    archive.writestr("ci-execution.json", json.dumps({"run_id": 456, "run_attempt": 1,
                        "head_sha": self.identity["commit"], "check": "profile:sample"}))
                    if case == "malformed-receipt":
                        archive.writestr("receipt.json", "invalid JSON")
                with patch.object(self, "archive", return_value=stream.getvalue()):
                    result, report = self.collect()
                self.assertEqual(result, {"status": "pending"})
                self.assertIn("CI-HOSTED-SKIP profile:sample:", report)
                shutil.rmtree(self.directory / "ci-hosted-downloads")

    def test_matching_malformed_check_mapping_or_result_keeps_check_open(self):
        for case in ("mapping", "result"):
            with self.subTest(case=case):
                def malformed(receipt):
                    if case == "mapping":
                        receipt["checks"] = []
                    else:
                        receipt["checks"]["profile:sample"] = []
                # archive() recomputes the selection's receipt digest after mutation,
                # so the malformed result reaches the matching evidence validator.
                self.receipt_mutation = malformed
                result, report = self.collect()
                self.assertEqual(result, {"status": "pending"})
                self.assertIn("CI-HOSTED-SKIP profile:sample: matching hosted artifact check result is malformed", report)
                shutil.rmtree(self.directory / "ci-hosted-downloads")

    def test_successful_job_counts_when_sibling_run_fails(self):
        self.run["conclusion"] = "failure"
        result, _ = self.collect()
        self.assertEqual(result["execution"], "ci-hosted")
        m.publish_remote(self.github, self.prepared, m.attestation(self.output, self.identity), self.root)

    def test_accept_runs_local_checks_before_waiting_for_hosted_ones(self):
        calls = []
        record = lambda name, value=0: lambda *args, **kwargs: calls.append((name, kwargs.get("exclude", ()), args[2] if name == "run" else None)) or value
        for wait in (60, 0):
            calls.clear()
            with patch.object(m, "hosted_open", return_value=["profile:sample"]), \
                 patch.object(m.a, "run_checks", side_effect=record("run")), \
                 patch.object(m, "wait_ci_hosted", side_effect=record("wait", None)), \
                 patch.object(m, "collect_ci", side_effect=record("collect", set())):
                self.assertEqual(m.accept_checks(self.github, self.directory, self.identity, [1], [], True, [], wait), 0)
            self.assertEqual(calls, [("run", ["profile:sample"], []), ("wait", (), None), ("collect", (), None),
                                     ("run", (), ["profile:sample"])])
        # Ordinary acceptance leaves optional hosted VM checks not run and does not wait.
        calls.clear()
        with patch.object(m, "hosted_open", return_value=["profile:sample"]), \
             patch.object(m.a, "run_checks", side_effect=record("run")), \
             patch.object(m, "wait_ci_hosted", side_effect=record("wait")):
            m.accept_checks(self.github, self.directory, self.identity, [], [], False, [], 60)
        self.assertEqual(calls, [("run", (), [])])
        # A failed local pass is reported without waiting for hosted jobs or running them locally.
        calls.clear()
        _, receipt = m.a.load_bound(self.output)
        receipt["checks"]["p0-release-smoke"]["status"] = "failed"
        m.a.save(self.output, receipt)
        with patch.object(m, "hosted_open", return_value=["profile:sample"]), \
             patch.object(m.a, "run_checks", side_effect=lambda *args, **kwargs: calls.append(("run", kwargs.get("exclude", ()), args[2])) or 1), \
             patch.object(m, "wait_ci_hosted", side_effect=record("wait")), \
             patch.object(m, "collect_ci", side_effect=record("collect")):
            self.assertEqual(m.accept_checks(self.github, self.directory, self.identity, [1], [], True, [], 60), 1)
        self.assertEqual([call[0] for call in calls], ["run", "collect"])

    def test_targeted_accept_falls_back_despite_a_failure_of_an_unselected_check(self):
        # Another check, local or a second open hosted lane, failed earlier: a targeted retry of
        # the hosted check still waits for its job and then runs it locally.
        _, receipt = m.a.load_bound(self.output)
        receipt["checks"]["p0-release-smoke"]["status"] = "failed"
        m.a.save(self.output, receipt)
        self.assertEqual(json.loads((self.output / "receipt.json").read_text())["result"], "failed")
        for hosted in (["profile:sample"], ["p0-release-smoke", "profile:sample"]):
            with self.subTest(hosted=hosted), \
                 patch.object(m, "hosted_open", return_value=hosted), \
                 patch.object(m.a, "run_checks", return_value=1) as run, \
                 patch.object(m, "wait_ci_hosted", return_value=None), \
                 patch.object(m, "collect_ci", return_value=set()), redirect_stdout(io.StringIO()) as printed:
                self.assertEqual(m.accept_checks(self.github, self.directory, self.identity, [1], ["profile:sample"], True, [], 60), 1)
                self.assertEqual([(call.args[2], call.kwargs.get("exclude", ())) for call in run.call_args_list],
                                 [(["profile:sample"], ["profile:sample"]), (["profile:sample"], ())])
                self.assertNotIn("CI-HOSTED-SKIP all", printed.getvalue())

    def test_attempt_n_pass_counts_and_publication_rechecks_that_attempt(self):
        self.run.update(run_attempt=2)
        self.attempt_jobs = {1: [{**self.job, "conclusion": "failure"}], 2: [{**self.job, "id": 790}]}
        # A foreign-attempt artifact name is skipped even when its header claims the counted attempt.
        self.artifacts = [{"id": 100, "name": "ci-hosted-0-1", "expired": False, "size_in_bytes": 10000, "attempt": 2},
                          {"id": 101, "name": "ci-hosted-0-2", "expired": False, "size_in_bytes": 10000, "attempt": 2}]
        result, report = self.collect()
        self.assertEqual((result["ci_hosted"]["run_attempt"], result["ci_hosted"]["job_id"]), (2, 790))
        self.assertIn("CI-HOSTED profile:sample run=456 job=790", report)
        self.assertTrue(m.publish_remote(self.github, self.prepared, m.attestation(self.output, self.identity), self.root)["immutable"])

    def test_job_carried_into_a_rerun_keeps_its_original_attempt_in_both_listing_shapes(self):
        # GitHub lists a job carried into attempt 2 either with a new ID and run_attempt 2 or as the original job.
        for shape in ({**self.job, "id": 791}, self.job):
            with self.subTest(job=shape["id"]):
                self.run.update(run_attempt=2)
                self.attempt_jobs = {1: [self.job], 2: [shape]}
                result, _ = self.collect()
                self.assertEqual((result["ci_hosted"]["run_attempt"], result["ci_hosted"]["job_id"]), (1, 789))
                m.validate_attestation(m.attestation(self.output, self.identity), self.identity, self.root)
                _, receipt = m.a.load_bound(self.output)
                receipt["checks"]["profile:sample"] = {"status": "pending"}
                m.a.save(self.output, receipt)
                shutil.rmtree(self.directory / "ci-hosted-downloads")

    def test_running_hosted_jobs_stay_pending_and_only_failed_ones_fall_back(self):
        self.run.update(status="in_progress", conclusion=None)
        self.job.update(status="in_progress", conclusion=None)
        with redirect_stdout(io.StringIO()):
            self.assertEqual(m.collect_ci(self.github, self.directory, self.identity), {"profile:sample"})
            self.job.update(status="completed", conclusion="failure")
            self.assertEqual(m.collect_ci(self.github, self.directory, self.identity), set())
            with patch.object(m, "discover_chain", return_value=([], False)):
                self.assertEqual(m.collect_ci(self.github, self.directory, self.identity), {"profile:sample"})
        for wait in (60, 0):
            for owned, lost, expected in (({"profile:sample"}, None, 1), ({"profile:sample"}, True, 0), (set(), None, 0)):
                with self.subTest(wait=wait, owned=owned, lost=lost), \
                     patch.object(m, "hosted_open", return_value=["profile:sample"]), \
                     patch.object(m.a, "run_checks", return_value=0) as run, \
                     patch.object(m, "wait_ci_hosted", return_value=lost), \
                     patch.object(m, "collect_ci", return_value=owned), redirect_stdout(io.StringIO()) as printed:
                    self.assertEqual(m.accept_checks(self.github, self.directory, self.identity, [1], [], True, [], wait), expected)
                    # The first pass excludes hosted checks; a fallback pass runs only what no hosted job owns.
                    self.assertEqual([call.args[2] for call in run.call_args_list], [[]] + ([["profile:sample"]] if expected == 0 else []))
                    self.assertEqual("CI-HOSTED pending: profile:sample" in printed.getvalue(), expected == 1)

    def test_retry_hosted_refuses_run_with_wrong_event(self):
        self.run.update(event="push", conclusion="failure")
        self.job.update(conclusion="failure")
        self.assertEqual(m.retry_hosted(self.github, self.directory, self.identity),
                         (False, "refused: hosted run was not triggered by workflow_dispatch"))
        self.assertEqual(self.reruns, [])

    def test_retry_hosted_reruns_failed_jobs_once_and_refuses_without_work(self):
        retry = lambda: m.retry_hosted(self.github, self.directory, self.identity)
        self.run.update(status="in_progress", conclusion=None)
        self.assertEqual(retry(), (True, "CI-HOSTED attempt=1 running"))
        self.run.update(status="completed", conclusion="success")
        self.assertEqual(retry(), (False, "refused: hosted run passed; nothing to retry"))
        self.run.update(conclusion="failure")
        self.job.update(conclusion="failure")
        _, receipt = m.a.load_bound(self.output)
        receipt["checks"]["profile:sample"] = {"status": "failed"}  # Already tried locally: attempt N would not count.
        m.a.save(self.output, receipt)
        self.assertEqual(retry(), (False, "refused: no failed hosted job of a check still open here; use retry CHECK"))
        receipt["checks"]["profile:sample"] = {"status": "pending"}
        m.a.save(self.output, receipt)
        self.assertEqual(retry(), (True, "CI-HOSTED-RETRY run=456 attempt=2 checks=profile:sample"))
        # Repeating after a lost response discovers the started attempt instead of posting again.
        self.assertEqual(retry(), (True, "CI-HOSTED attempt=2 running"))
        self.assertEqual(self.reruns, [1])
        (self.directory / "ci-hosted.json").unlink()
        self.assertEqual(retry(), (False, "refused: no hosted request for this candidate"))

    def test_control_channel_retry_hosted_makes_accept_wait_for_the_new_attempt(self):
        self.run.update(conclusion="failure")
        self.job.update(conclusion="failure")
        waits, replies = [], []
        def wait(github, directory, identity, seconds):
            waits.append(self.run["run_attempt"])
            if len(waits) == 1:
                replies.append(m.a.control_request(self.output, {"action": "retry-hosted"}))
            else:
                self.run.update(status="completed", conclusion="success")
                self.attempt_jobs = {2: [{**self.job, "id": 790, "conclusion": "success"}]}
                self.artifacts = [{"id": 101, "name": "ci-hosted-0-2", "expired": False, "size_in_bytes": 10000, "attempt": 2}]
        with m.a.control(self.output), patch.object(m, "hosted_open", return_value=["profile:sample"]), \
             patch.object(m.a, "run_checks", return_value=0) as run, patch.object(m, "wait_ci_hosted", side_effect=wait), \
             redirect_stdout(io.StringIO()):
            self.assertEqual(m.accept_checks(self.github, self.directory, self.identity, [1], [], True, [], 60), 0)
            self.assertEqual(m.a.control_request(self.output, {"action": "retry-hosted"}),
                             {"accepted": False, "reason": "refused: hosted checks already fall back to local runs; use retry CHECK"})
        self.assertEqual(replies, [{"accepted": True, "reason": "CI-HOSTED-RETRY run=456 attempt=2 checks=profile:sample"}])
        self.assertEqual(waits, [1, 2])
        _, receipt = m.a.load_bound(self.output)
        self.assertEqual(receipt["checks"]["profile:sample"]["ci_hosted"]["run_attempt"], 2)
        self.assertEqual(len(run.call_args_list), 2)
        m.a.CONTROL.clear()

    def test_retry_hosted_during_final_collection_keeps_the_new_attempt_checks_pending(self):
        # Past the deadline (always with wait 0) an accepted or unconfirmed rerun is read again before fallback.
        outcomes = {"accepted": (True, "CI-HOSTED-RETRY run=456 attempt=2 checks=profile:sample"),
                    "timeout": ValueError("rerun outcome unknown; repeat retry-hosted to discover the new attempt"),
                    # The POST timed out and the second read still shows the completed attempt.
                    "timeout-unseen": ValueError("rerun outcome unknown; repeat retry-hosted to discover the new attempt")}
        for case, outcome in outcomes.items():
            collected, replies = [], []
            def collect(github, directory, identity):
                collected.append(len(collected))
                if len(collected) == 1:
                    replies.append(m.a.CONTROL["retry-hosted"]({"action": "retry-hosted"}))
                    return set()
                return set() if case == "timeout-unseen" else {"profile:sample"}
            with self.subTest(case=case), patch.object(m, "hosted_open", return_value=["profile:sample"]), \
                 patch.object(m.a, "run_checks", return_value=0) as run, patch.object(m, "wait_ci_hosted", return_value=None), \
                 patch.object(m, "retry_hosted", side_effect=[outcome]), patch.object(m, "collect_ci", side_effect=collect), \
                 redirect_stdout(io.StringIO()) as printed:
                self.assertEqual(m.accept_checks(self.github, self.directory, self.identity, [1], [], True, [], 0), 1)
                self.assertEqual(replies, [outcome] if case == "accepted" else [(False, "refused: rerun outcome unknown; repeat "
                    "retry-hosted to discover the new attempt; this accept keeps open hosted checks pending, so repeat retry-hosted after it exits")])
                self.assertEqual("CI-HOSTED-RETRY outcome unknown" in printed.getvalue(), case != "accepted")
                self.assertEqual(collected, [0, 1])
                self.assertEqual([call.args[2] for call in run.call_args_list], [[]])  # No local fallback run.
                self.assertIn("CI-HOSTED pending: profile:sample", printed.getvalue())

    def test_wait_is_bounded_and_zero_override_collects_without_wait(self):
        with patch.object(m, "discover_chain") as discover:
            m.wait_ci_hosted(self.github, self.directory, self.identity, 0)
            discover.assert_not_called()
        with patch.object(m, "discover_chain", return_value=([{**self.run, "status": "in_progress"}], False)), \
             patch.object(m.time, "monotonic", side_effect=itertools.count(0, 11).__next__):
            m.wait_ci_hosted(self.github, self.directory, self.identity, 10)
        # A request that never produced a run stops waiting after discovery time, not the whole budget.
        with patch.object(m, "discover_chain", return_value=([], False)), patch.object(m.a.STOP, "wait"), \
             patch.object(m.time, "monotonic", side_effect=itertools.count(0, m.DISCOVERY_SECONDS).__next__), \
             redirect_stdout(io.StringIO()) as printed:
            m.wait_ci_hosted(self.github, self.directory, self.identity, 21600)
        self.assertIn("has no hosted run", printed.getvalue())

    def nested_chain(self, retries, dispatched=True, dispatched_at=None):
        """The main run and `retries` nested retry runs, every copy on AMD, each run but the last
        with a successful reschedule dispatch. Returns the retry runs, oldest first."""
        self.enterContext(patch.object(m.a, "hosted_nested_checks", return_value={"profile:sample"}))
        self.state["nested"] = ["profile:sample"]
        m.write_json(self.directory / "ci-hosted.json", self.state)
        self.artifacts = []
        when = dispatched_at or m.utc_now()
        def jobs(run_id, last):
            copies = [self.copy_job(run_id * 10 + copy, copy, ran=False) for copy in (1, 2, 3)]
            step = {"name": m.HOSTED_DISPATCH_STEP, "conclusion": "success" if not last or dispatched else "skipped",
                    "completed_at": when}
            return copies + [{"id": run_id * 10 + 9, "name": "reschedule", "status": "completed", "conclusion": "success",
                              "completed_at": when, "steps": [step]}]
        self.attempt_jobs = {1: jobs(456, retries == 0)}
        self.chain = [{**self.run, "id": 500 + attempt, "display_title": f"Subyard hosted-request nested attempt {attempt}"}
                      for attempt in range(1, retries + 1)]
        self.chain_jobs = {(run["id"], 1): jobs(run["id"], index == retries - 1) for index, run in enumerate(self.chain)}
        return self.chain

    def copy_job(self, job_id, copy_number, ran=True, conclusion="success", status="completed"):
        return {"id": job_id, "name": f"profile:sample #{copy_number}", "status": status, "conclusion": conclusion,
                "head_sha": self.identity["commit"],
                "steps": [{"name": "Require a runner CPU on which nested VMs work for these checks", "conclusion": "success"},
                          {"name": m.HOSTED_RUN_STEP, "conclusion": conclusion if ran else "skipped"}]}

    def land_on_intel(self, run, outcomes):
        """Copies of the check ran on Intel in `run` with these conclusions by copy number."""
        jobs = self.chain_jobs[(run["id"], 1)]
        for copy_number, conclusion in outcomes.items():
            jobs[copy_number - 1] = self.copy_job(run["id"] * 10 + copy_number, copy_number, conclusion=conclusion)
        self.chain_artifacts[run["id"]] = [
            {"id": run["id"] * 100 + copy_number, "name": f"ci-hosted-copy{copy_number}-{copy_number - 1}-1", "expired": False,
             "size_in_bytes": 10000, "attempt": 1, "run": run["id"]}
            for copy_number, conclusion in outcomes.items() if conclusion == "success"]

    def test_nested_chain_counts_the_first_intel_copy_of_attempt_3_once(self):
        retries = self.nested_chain(3)
        # Copies 2 and 3 both ran on Intel; AMD copies elsewhere left no evidence.
        self.land_on_intel(retries[2], {2: "success", 3: "success"})
        with redirect_stdout(io.StringIO()):
            self.assertEqual(m.collect_ci(self.github, self.directory, self.identity), set())
        result = m.a.load_bound(self.output)[1]["checks"]["profile:sample"]
        self.assertEqual(result["execution"], "ci-hosted")
        self.assertEqual((result["ci_hosted"]["run_id"], result["ci_hosted"]["run_attempt"], result["ci_hosted"]["job_id"]),
                         (503, 1, 5032))
        events = [json.loads(line) for line in (self.output / "events.jsonl").read_text().splitlines()]
        self.assertEqual(len([event for event in events if event.get("event") == "ci-hosted-counted"]), 1)
        document = m.attestation(self.output, self.identity)
        m.validate_attestation(document, self.identity, self.root)
        self.assertTrue(m.publish_remote(self.github, self.prepared, document, self.root)["immutable"])

    def test_nested_intel_failure_fails_the_attempt_and_publication_refuses_its_sibling(self):
        retries = self.nested_chain(1)
        self.land_on_intel(retries[0], {1: "success", 2: "failure"})
        result, report = self.collect()
        self.assertEqual(result, {"status": "pending"})
        self.assertIn("failed on a supported runner in the same attempt", report)
        # A finished chain owns nothing: the check falls back to a local run.
        with redirect_stdout(io.StringIO()):
            self.assertEqual(m.collect_ci(self.github, self.directory, self.identity), set())
        metadata = {"run_id": 501, "run_attempt": 1, "job_id": 5011, "policy": self.policy,
                    "head_sha": self.identity["commit"], "candidate_sha256": m.identity_hash(self.identity)}
        with self.assertRaisesRegex(ValueError, "another copy of the hosted check failed"):
            m.hosted_run_job(self.github, self.identity, "profile:sample", metadata, {"profile:sample"})
        # A copy that skipped the check on AMD is never the counted job.
        with self.assertRaisesRegex(ValueError, "did not run the check"):
            m.hosted_run_job(self.github, self.identity, "profile:sample", {**metadata, "job_id": 5013}, {"profile:sample"})

    def test_live_nested_chain_owns_its_checks_and_a_dead_one_falls_back(self):
        old = "2026-01-01T00:00:00Z"
        cases = {"running": (2, True, None, {"profile:sample"}), "dispatched": (2, True, None, {"profile:sample"}),
                 "lost-dispatch": (2, True, old, set()), "exhausted-or-branch-moved": (2, False, None, set()),
                 "duplicate": (2, True, None, set()), "intel-running": (2, True, None, {"profile:sample"})}
        for case, (retries, dispatched, when, owned) in cases.items():
            with self.subTest(case=case):
                chain = self.nested_chain(retries, dispatched, when)
                if case == "running":
                    chain[-1].update(status="in_progress", conclusion=None)
                if case == "duplicate":
                    self.chain.append({**chain[-1], "id": 599})
                if case == "intel-running":
                    # One copy still runs on Intel in a finished-looking listing: undecided, still owned.
                    chain[-1].update(status="in_progress", conclusion=None)
                    self.chain_jobs[(chain[-1]["id"], 1)][0] = self.copy_job(5021, 1, conclusion=None, status="in_progress")
                with redirect_stdout(io.StringIO()) as report:
                    self.assertEqual(m.collect_ci(self.github, self.directory, self.identity), owned)
                    alive = m.chain_alive(self.github, *m.discover_chain(self.github, "hosted-request"))
                self.assertEqual(alive, bool(owned))
                self.assertEqual("claim nested attempt 2" in report.getvalue(), case == "duplicate")
                with patch.object(m.a.STOP, "wait"), patch.object(m.time, "monotonic", side_effect=itertools.count(0, 11).__next__), \
                     redirect_stdout(io.StringIO()):
                    # A dead chain ends the wait at once; a live one holds it until the deadline.
                    self.assertIsNone(m.wait_ci_hosted(self.github, self.directory, self.identity, 30))
                self.assertEqual(m.hosted_open(self.directory, self.output), ["profile:sample"])

    def test_nested_check_that_finished_before_the_chain_ended_is_no_longer_owned(self):
        retries = self.nested_chain(2)
        retries[-1].update(status="in_progress", conclusion=None)
        self.land_on_intel(retries[0], {3: "failure"})
        with redirect_stdout(io.StringIO()) as report:
            self.assertEqual(m.collect_ci(self.github, self.directory, self.identity), set())
        self.assertIn("CI-HOSTED-SKIP profile:sample: job missing", report.getvalue())

    def test_start_sends_nested_only_to_a_workflow_blob_that_declares_it(self):
        (self.directory / "ci-hosted.json").unlink()
        self.github.heads = ["release/1.2.3-abc"]
        names = ["profile:nested", "profile:sample"]
        for nested_policy in (True, False):
            with self.subTest(nested_policy=nested_policy), \
                 patch.object(m.a, "hosted_checks", return_value=names), \
                 patch.object(m.a, "hosted_nested_checks", return_value={"profile:nested"}), \
                 patch.object(m.a, "CI_HOSTED_NESTED_POLICIES", frozenset({self.policy} if nested_policy else ())), \
                 patch.object(m, "dispatch", return_value=self.run) as dispatch, redirect_stdout(io.StringIO()) as report:
                m.start_ci_hosted(self.github, self.directory, self.identity)
                inputs = dispatch.call_args.args[2]
                state = json.loads((self.directory / "ci-hosted.json").read_text())
                if nested_policy:
                    self.assertEqual((inputs["checks"], inputs["nested"]), ('["profile:sample"]', '["profile:nested"]'))
                    self.assertEqual((state["checks"], state["nested"]), (names, ["profile:nested"]))
                else:
                    self.assertNotIn("nested", inputs)
                    self.assertEqual(inputs["checks"], '["profile:sample"]')
                    self.assertEqual((state["checks"], state["inventory"]), (["profile:sample"], names))
                    self.assertIn("CI-HOSTED-SKIP profile:nested: hosted workflow policy runs no nested VM checks", report.getvalue())
                # Resuming the retained request keeps its inputs.
                m.start_ci_hosted(self.github, self.directory, self.identity)
                self.assertEqual(dispatch.call_args.args[2], inputs)
                (self.directory / "ci-hosted.json").unlink()

    def test_nested_copy_counts_only_after_its_run_attempt_completed(self):
        retries = self.nested_chain(1)
        # Copy 1 passed on Intel while copy 2 still runs there and may yet fail.
        self.land_on_intel(retries[0], {1: "success"})
        retries[0].update(status="in_progress", conclusion=None)
        self.chain_jobs[(501, 1)][1] = self.copy_job(5012, 2, conclusion=None, status="in_progress")
        with redirect_stdout(io.StringIO()) as report:
            self.assertEqual(m.collect_ci(self.github, self.directory, self.identity), {"profile:sample"})
        self.assertIn("CI-HOSTED-SKIP profile:sample: job missing", report.getvalue())
        self.assertEqual(m.a.load_bound(self.output)[1]["checks"]["profile:sample"], {"status": "pending"})
        metadata = {"run_id": 501, "run_attempt": 1, "job_id": 5011, "policy": self.policy,
                    "head_sha": self.identity["commit"], "candidate_sha256": m.identity_hash(self.identity)}
        with self.assertRaisesRegex(ValueError, "has not finished"):
            m.hosted_run_job(self.github, self.identity, "profile:sample", metadata, {"profile:sample"})
        # Once the attempt completed with both copies passing, the first copy counts.
        retries[0].update(status="completed", conclusion="success")
        self.chain_jobs[(501, 1)][1] = self.copy_job(5012, 2)
        result, _ = self.collect()
        self.assertEqual(result["ci_hosted"]["job_id"], 5011)

    def test_main_run_with_running_checks_keeps_a_finished_chain_alive(self):
        # The retry finished without dispatching another, while ordinary checks of the main run still run.
        self.nested_chain(1, dispatched=False)
        self.run.update(status="in_progress", conclusion=None)
        self.assertTrue(m.chain_alive(self.github, *m.discover_chain(self.github, "hosted-request")))
        self.run.update(status="completed", conclusion="success")
        self.assertFalse(m.chain_alive(self.github, *m.discover_chain(self.github, "hosted-request")))

    def test_retry_hosted_reruns_failed_nested_copies_with_ordinary_jobs(self):
        self.nested_chain(0)
        self.state["checks"] = ["profile:other", "profile:sample"]
        m.write_json(self.directory / "ci-hosted.json", self.state)
        _, receipt = m.a.load_bound(self.output)
        receipt["checks"]["profile:other"] = {"status": "pending"}
        m.a.save(self.output, receipt)
        self.run.update(conclusion="failure")
        self.attempt_jobs[1][0] = self.copy_job(4561, 1, conclusion="failure")
        self.attempt_jobs[1].append({**self.job, "id": 4570, "name": "profile:other", "conclusion": "failure"})
        self.assertEqual(m.retry_hosted(self.github, self.directory, self.identity),
                         (True, "CI-HOSTED-RETRY run=456 attempt=2 checks=profile:other,profile:sample; nested copies "
                          "profile:sample rerun on any CPU, a result counts only from Intel, otherwise they fall back to local runs"))
        self.assertEqual(self.reruns, [1])
        # Only a failed nested copy still reruns, with the same note.
        receipt["checks"]["profile:other"] = {"status": "failed"}
        m.a.save(self.output, receipt)
        self.run.update(status="completed", conclusion="failure")
        self.attempt_jobs[2] = copy.deepcopy(self.attempt_jobs[1])
        self.assertTrue(m.retry_hosted(self.github, self.directory, self.identity)[1].startswith(
            "CI-HOSTED-RETRY run=456 attempt=3 checks=profile:sample; nested copies profile:sample"))

unittest.main()
PY
