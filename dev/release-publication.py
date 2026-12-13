#!/usr/bin/env python3
"""Prepare exact CI assets, collect local acceptance, publish through serialized Actions."""
import argparse
import base64
from contextlib import nullcontext
import copy
from datetime import datetime, timezone
import hashlib
import importlib.util
import json
import math
import os
from pathlib import Path
import re
import shlex
import shutil
import signal
import subprocess
import sys
import tempfile
import threading
import time
import urllib.parse
import uuid
import zipfile
import zlib

ROOT = Path(__file__).resolve().parent.parent
spec = importlib.util.spec_from_file_location("release_acceptance", ROOT / "dev/release-acceptance.py")
a = importlib.util.module_from_spec(spec)
spec.loader.exec_module(a)
REPOSITORY = os.environ.get("GITHUB_REPOSITORY", "Subyard/Subyard")
DISPATCH_INPUT_LIMIT = 65535
ATTESTATION_BYTE_LIMIT = 4 << 20
ATTESTATION_BLOB_BYTE_LIMIT = 2 << 20
# v6 stores each distinct manifest source inventory once; bound the CPU spent re-hashing expanded manifests.
ATTESTATION_EXPANDED_MANIFEST_BYTE_LIMIT = 128 << 20
ATTESTATION_TRANSPORT = "subyard-attestation-zlib-v1"
ATTESTATION_BLOB_TRANSPORT = "subyard-attestation-git-blob-v1"
PREPARATION_JOBS = frozenset({"validate", "host-free-verify", "native-engine-arm64", "prepare"})
# Git blob identities of reviewed release.yml policies. Retain historical entries
# so the first publication checkout can recover earlier successful candidates.
PREPARATION_WORKFLOW_POLICIES = {
    "e952002eada45e0d6f245fbc61f5403c7325ae5d": PREPARATION_JOBS,
    "4089769ddfcdfa54fdfeb1d11498acf6af1fd42f": PREPARATION_JOBS,
    "e392fe64fbd8d45fe359526bde1a1688c56646da": PREPARATION_JOBS,
    # Test release version moved above the 0.28.0 update anchor; engine self-check uses `yard version`.
    "e903d9e71d3d2a92bd04fe401f1b0b50d21b8017": PREPARATION_JOBS,
    # Dispatch at the candidate; checkout uses the workflow SHA with an exact commit guard.
    "c91e74a532fb6624fd04107c3fe167f47ec36f55": PREPARATION_JOBS,
    # host-free-verify job limit raised to 70 minutes; jobs and commands unchanged.
    "9eb85775fcd01585c6f4a745d7b3b32c3d67700e": PREPARATION_JOBS,
    # host-free-verify runs the shared parallel ShellCheck runner.
    "c8c262c85a127ba8034478cbacc1720f15597b56": PREPARATION_JOBS,
    # host-free-verify also uploads profile test logs.
    "4796e78c8e1657f31f89a32a3f8e4f38dd6c0372": PREPARATION_JOBS,
    # actions/setup-go pinned to v7.1.0; commands unchanged.
    "4e5dd6d76dec4c405ebaaa8a6972925cabcdfce3": PREPARATION_JOBS,
    # Test tools install through dev/ci/apt-install.sh; commands unchanged.
    "dd4bdf5d464a4cbf830fd0aa136b757e178b3beb": PREPARATION_JOBS,
    # prepare attests build provenance of the frozen assets; jobs and commands unchanged.
    "e0a8d077cba8ddd5982cd3c17c6e1a848cc185c5": PREPARATION_JOBS,
    # host-free-verify installs acl for the default-ACL transport identity test.
    "71f7ec83f04f6a01b62419b2c95d54dcc1460a98": PREPARATION_JOBS,
    # host-free-verify installs python3-websocket; preparation jobs and commands are unchanged.
    "0ef67f88483eef59ffd15a1801e2be133aecb26f": PREPARATION_JOBS,
    # host-free-verify also runs every profile preflight; preparation jobs are unchanged.
    "a6229a476a8f5857ab00f435dc260a08db0ca888": PREPARATION_JOBS,
}


CI_COUNTED_POLICIES = a.CI_COUNTED_POLICIES


def canonical(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":"))


def identity_hash(identity):
    return hashlib.sha256(canonical(identity).encode()).hexdigest()


def utc_now():
    return datetime.now(timezone.utc).isoformat(timespec="seconds").replace("+00:00", "Z")


def clear_completion(state):
    for key in ("completed_at", "github_updated_at", "observed_at", "next_action_at"):
        state.pop(key, None)


def same_repository(left, right):
    return (all(isinstance(value, str) and re.fullmatch(r"[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+", value)
                for value in (left, right)) and left.lower() == right.lower())


# The Subyard GitHub broker marks every `subyard-github run` child with this
# context and exports GH_REPO only when it selected a repository. Its token is
# scoped to that repository's App installation, which the checkout origin or
# working directory can make differ from the release repository.
BROKER_RUN_CONTEXT = "SUBYARD_GITHUB_RUN_CONTEXT_V1"


def broker_repository_guard(repository, argv, environ=os.environ):
    if BROKER_RUN_CONTEXT not in environ:
        return
    selected = environ.get("GH_REPO", "")
    if selected and same_repository(selected, repository):
        return
    issued = "repository " + selected if selected else "the broker default installation"
    command = shlex.join(["subyard-github", "run", "--repo", repository, "--", "dev/release.sh", *argv])
    raise ValueError("GitHub token was issued for " + issued + ", but this release targets " + repository +
                     "; nothing was sent to GitHub. Rerun with the release repository:\n    " + command)


def git_blob_sha(payload):
    return hashlib.sha1(b"blob " + str(len(payload)).encode() + b"\0" + payload).hexdigest()


def encode_attestation(document, github=None, request="", *, force_blob=False):
    original = canonical(document).encode()
    if len(original) > ATTESTATION_BYTE_LIMIT:
        raise ValueError("acceptance attestation exceeds uncompressed byte limit")
    compressed = zlib.compress(original)
    if len(compressed) > ATTESTATION_BLOB_BYTE_LIMIT:
        raise ValueError("compressed acceptance attestation exceeds blob byte limit")
    envelope = {"transport": ATTESTATION_TRANSPORT, "uncompressed_bytes": len(original),
                "sha256": identity_hash(document), "payload": base64.b64encode(compressed).decode()}
    encoded = base64.b64encode(canonical(envelope).encode()).decode()
    if not force_blob and len(canonical({"candidate": document.get("candidate_id", ""), "attestation": encoded, "request": request})) <= DISPATCH_INPUT_LIMIT:
        return encoded
    if github is None:
        raise ValueError("large acceptance attestation requires GitHub blob transport")
    sha = git_blob_sha(compressed)
    # A dangling blob is temporary transport. Restore identical bytes on every
    # dispatch/resume; the local attestation and durable request remain the evidence.
    uploaded = github.api("git/blobs", "POST", {"content": base64.b64encode(compressed).decode(), "encoding": "base64"})
    if uploaded.get("sha") != sha or github.attestation_blob(sha, len(compressed)) != compressed:
        raise ValueError("uploaded acceptance attestation blob mismatch")
    pointer = {"transport": ATTESTATION_BLOB_TRANSPORT, "repository": github.repository,
               "blob_sha": sha, "compressed_bytes": len(compressed),
               "uncompressed_bytes": len(original), "sha256": identity_hash(document)}
    return base64.b64encode(canonical(pointer).encode()).decode()


def decode_attestation(document, github=None):
    if not isinstance(document, dict):
        raise ValueError("acceptance attestation must be a JSON object")
    if "transport" not in document:
        if len(canonical(document).encode()) > ATTESTATION_BYTE_LIMIT:
            raise ValueError("acceptance attestation exceeds uncompressed byte limit")
        return document  # Existing plain JSON workflow inputs remain valid.
    blob = document.get("transport") == ATTESTATION_BLOB_TRANSPORT
    keys = {"transport", "uncompressed_bytes", "sha256"} | (
        {"repository", "blob_sha", "compressed_bytes"} if blob else {"payload"})
    if (set(document) != keys or document["transport"] not in (ATTESTATION_TRANSPORT, ATTESTATION_BLOB_TRANSPORT)
        or type(document.get("uncompressed_bytes")) is not int
        or not 0 < document["uncompressed_bytes"] <= ATTESTATION_BYTE_LIMIT
        or not isinstance(document["sha256"], str) or not re.fullmatch(r"[0-9a-f]{64}", document["sha256"])
        or len(base64.b64encode(canonical(document).encode())) > DISPATCH_INPUT_LIMIT):
        raise ValueError("invalid acceptance attestation envelope")
    if blob:
        if (github is None or not same_repository(document["repository"], github.repository)
            or not isinstance(document["blob_sha"], str) or not re.fullmatch(r"[0-9a-f]{40}", document["blob_sha"])
            or type(document["compressed_bytes"]) is not int
            or not 0 < document["compressed_bytes"] <= ATTESTATION_BLOB_BYTE_LIMIT):
            raise ValueError("invalid acceptance attestation blob pointer")
        compressed = github.attestation_blob(document["blob_sha"], document["compressed_bytes"])
        if len(compressed) != document["compressed_bytes"] or git_blob_sha(compressed) != document["blob_sha"]:
            raise ValueError("acceptance attestation blob size or hash mismatch")
    else:
        if not isinstance(document["payload"], str):
            raise ValueError("invalid acceptance attestation envelope")
        try:
            compressed = base64.b64decode(document["payload"], validate=True)
        except ValueError as error:
            raise ValueError("invalid compressed acceptance attestation") from error
    if len(compressed) > ATTESTATION_BLOB_BYTE_LIMIT:
        raise ValueError("compressed acceptance attestation exceeds blob byte limit")
    try:
        decoder = zlib.decompressobj()
        original = decoder.decompress(compressed, document["uncompressed_bytes"] + 1)
    except (ValueError, zlib.error) as error:
        raise ValueError("invalid compressed acceptance attestation") from error
    if (len(original) != document["uncompressed_bytes"] or not decoder.eof
        or decoder.unconsumed_tail or decoder.unused_data
        or hashlib.sha256(original).hexdigest() != document["sha256"]):
        raise ValueError("acceptance attestation envelope size, stream or hash mismatch")
    decoded = json.loads(original)
    if not isinstance(decoded, dict) or canonical(decoded).encode() != original:
        raise ValueError("acceptance attestation envelope must contain canonical JSON object")
    return decoded


def supports_manifest_sources(root):
    """Whether the pinned candidate publisher, which validates remote publication, accepts v6."""
    return a.source_declares(root, "dev/release-publication.py", "expand_manifests")


def compact_manifests(manifests):
    """Return manifests referencing shared source inventories by hash, and those inventories."""
    compact, sources = {}, {}
    for sha, manifest in manifests.items():
        entries = a.evidence_hash(manifest["source_entries"])
        sources[entries] = manifest["source_entries"]
        compact[sha] = {**{key: value for key, value in manifest.items() if key != "source_entries"},
                        "source_entries_sha256": entries}
    return compact, sources


def expand_manifests(compact, sources):
    """Rebuild full manifests; callers verify each manifest against its referencing hash."""
    if not isinstance(compact, dict) or not compact or not isinstance(sources, dict) or not sources:
        raise ValueError("missing attestation manifests")
    sizes = {}
    for sha, entries in sources.items():
        if not a.is_sha(sha) or a.evidence_hash(entries) != sha:
            raise ValueError("attestation manifest source hash mismatch")
        sizes[sha] = len(a.evidence_bytes(entries))
    manifests, used, expanded = {}, set(), 0
    for sha, item in compact.items():
        if (not isinstance(item, dict) or set(item) != {"schema_version", "candidate", "environment", "source_entries_sha256"}
            or not isinstance(item["source_entries_sha256"], str) or item["source_entries_sha256"] not in sources):
            raise ValueError("invalid compact attestation manifest")
        reference = item["source_entries_sha256"]
        used.add(reference)
        expanded += sizes[reference]
        if expanded > ATTESTATION_EXPANDED_MANIFEST_BYTE_LIMIT:
            raise ValueError("expanded attestation manifests exceed byte limit")
        manifests[sha] = {**{key: value for key, value in item.items() if key != "source_entries_sha256"},
                          "source_entries": sources[reference]}
    if used != set(sources):
        raise ValueError("extra attestation manifest sources")
    return manifests


def v5_attestation(document):
    """The v5 form of a v6 attestation, for publication state recorded before v6 existed."""
    expanded = {key: value for key, value in document.items() if key != "manifest_sources"}
    return {**expanded, "schema_version": 5, "manifests": expand_manifests(document["manifests"], document["manifest_sources"])}


def resumed_attestation(state, document):
    """Resume publication state that an earlier publisher recorded for the equivalent v5 form."""
    if (document["schema_version"] != 6 or state["attestation_sha256"] == identity_hash(document)
        or state["attestation_sha256"] != identity_hash(v5_attestation(document))):
        return document
    if state.get("dispatch_started"):
        return v5_attestation(document)  # The remote request may carry v5; keep it.
    # An undispatched request was never sent, so it moves to the deduplicated form.
    print("PUBLICATION attestation_schema=6 replaces_undispatched_v5=" + state["attestation_sha256"], flush=True)
    state["attestation_sha256"] = identity_hash(document)
    return document


def read_attestation(path):
    with path.open("rb") as stream:
        raw = stream.read(ATTESTATION_BYTE_LIMIT + 1)
    if len(raw) > ATTESTATION_BYTE_LIMIT:
        raise ValueError("acceptance attestation file exceeds byte limit")
    return json.loads(raw)


def publication_preflight(output, manifest_paths, github):
    root, receipt = a.load_bound(output)
    manifest = a.candidate_manifest(root, receipt)
    manifests = {a.evidence_hash(manifest): manifest}
    checks = {}
    for name, result in receipt["checks"].items():
        checks[name] = {key: result[key] for key in ("status", "exit_code", "log_sha256", "environments", "evidence_transfer") if key in result}
        if result.get("execution") == "ci-preparation":
            checks[name].update(execution="ci-preparation", ci_job=a.ci_prepared_job(name))
        if result.get("execution") == "ci-hosted":
            checks[name].update(execution="ci-hosted", ci_hosted=result["ci_hosted"],
                                execution_environment=result["execution_environment"])
        if "original_attempt" in result:
            record, original = a.original_attempt(output, receipt, name, result)
            checks[name]["original_attempt"] = record
            manifests[record["manifest_sha256"]] = original
        if result.get("evidence_transfer", {}).get("schema_version") == 2:
            for role in ("manifest", "target_manifest"):
                original = a.read_transfer_json(output / result["evidence_files"][role])
                manifests[a.evidence_hash(original)] = original
    for path in manifest_paths:
        original = a.read_transfer_json(path)
        a.validate_manifest(original)
        manifests[a.evidence_hash(original)] = original
    document = {"diagnostic": "publication-preflight-v1", "candidate_id": "diagnostic-local",
                "manifests": manifests, "checks": checks,
                "external_obligations": {name: {"status": item["status"]} for name, item in receipt["external_obligations"].items()}}
    if supports_manifest_sources(root):
        document["manifests"], document["manifest_sources"] = compact_manifests(manifests)
    encoded = encode_attestation(document, github, force_blob=True)
    envelope = json.loads(base64.b64decode(encoded, validate=True))
    if decode_attestation(envelope, github) != document:
        raise ValueError("publication preflight transport roundtrip mismatch")
    return {"diagnostic": True, "acceptance": False, "source_fingerprint": receipt["source_fingerprint"],
            "manifest_count": len(manifests), "canonical_bytes": len(canonical(document).encode()),
            "compressed_bytes": len(zlib.compress(canonical(document).encode())), "transport": envelope["transport"],
            "dispatch_characters": len(canonical({"candidate": document["candidate_id"], "attestation": encoded, "request": ""}))}


def write_json(path, value):
    with a.private_file(path.with_suffix(path.suffix + ".next")) as stream:
        stream.write(canonical(value) + "\n")
        stream.flush()
        os.fsync(stream.fileno())
    path.with_suffix(path.suffix + ".next").replace(path)
    a.sync_directory(path.parent)


class GitHubReadDeadline(ValueError):
    """The caller's read budget cannot accommodate another attempt."""


class GitHub:
    def __init__(self, repository=REPOSITORY):
        if not re.fullmatch(r"[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+", repository):
            raise ValueError("invalid repository")
        self.repository = repository
        self.prefix = "repos/" + repository + "/"

    def _refresh_token(self, result, timeout=20):
        stderr = result.stderr.decode(errors="replace") if isinstance(result.stderr, bytes) else result.stderr
        if BROKER_RUN_CONTEXT not in os.environ or "(HTTP 401)" not in stderr or timeout <= 0:
            return False
        try:
            refreshed = subprocess.run(["subyard-github", "run", "--repo", self.repository, "--", "printenv", "GH_TOKEN"],
                                       text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=timeout)
        except (OSError, subprocess.TimeoutExpired):
            return False
        if refreshed.returncode or not refreshed.stdout.strip():
            return False
        os.environ["GH_TOKEN"] = refreshed.stdout.strip()
        return True

    def api(self, path, method="GET", payload=None, missing=False, retry_until=None):
        # An empty path reads the repository itself.
        command = ["gh", "api", self.prefix + path if path else self.prefix.rstrip("/"), "--method", method]
        if payload is not None:
            command += ["--input", "-"]
        retry = method == "GET" and retry_until is not None
        deadline = min(retry_until, time.monotonic() + 120) if retry else None
        refreshed, delay = False, 2
        for attempt in range(6 if retry else 1):
            for token_attempt in range(2):
                options = {}
                if retry:
                    remaining = deadline - time.monotonic()
                    if remaining <= 0:
                        if token_attempt:
                            break  # Preserve the 401 if its refreshed retry cannot start.
                        raise GitHubReadDeadline("GitHub read retry deadline exhausted")
                    options["timeout"] = min(20, remaining)
                try:
                    result = subprocess.run(command, input=canonical(payload) if payload is not None else None,
                                            text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE, **options)
                except subprocess.TimeoutExpired:
                    result = subprocess.CompletedProcess(command, 1, stdout="", stderr="request timed out")
                if not result.returncode or token_attempt or refreshed or not self._refresh_token(
                        result, timeout=min(20, max(0, deadline - time.monotonic())) if retry else 20):
                    break
                refreshed = True
            if not result.returncode:
                break
            status = re.search(r"HTTP ([0-9]{3})", result.stderr)
            transient = (status[1] == "429" or status[1].startswith("5")) if status else bool(re.search(
                r"(?i)error connecting to |dial tcp|connection (?:reset|refused)|(?:request|i/o) timed? ?out|"
                r"unexpected EOF|TLS handshake timeout|no such host|temporary failure in name resolution|"
                r"network is unreachable|net/http: request canceled|http2:|stream error", result.stderr))
            remaining = deadline - time.monotonic() if retry else 0
            if retry and transient and remaining <= 0:
                raise GitHubReadDeadline("GitHub read retry deadline exhausted")
            if not retry or not transient or attempt == 5:
                break
            if remaining <= delay:
                raise GitHubReadDeadline("GitHub read retry deadline exhausted")
            print(f"GitHub GET {path} failed (attempt {attempt + 1}/6); retrying in {delay}s", flush=True)
            time.sleep(delay)
            delay *= 2
        if result.returncode:
            if missing and "(HTTP 404)" in result.stderr:
                return None
            status = re.search(r"HTTP ([0-9]{3})", result.stderr)
            diagnostic = " HTTP " + status[1] if status else ""
            raise ValueError("GitHub API failed: " + method + " " + path + diagnostic +
                             "; inspect workflow permissions (historical workflow changes may require Workflows:write), then retry; never change the pinned SHA")
        return json.loads(result.stdout) if result.stdout.strip() else None

    def pages(self, path, key=None, retry_until=None):
        rows = []
        for page in range(1, 1001):
            value = self.api(path + ("&" if "?" in path else "?") + f"per_page=100&page={page}",
                             **({"retry_until": retry_until} if retry_until is not None else {}))
            items = value[key] if key else value
            rows.extend(items)
            if len(items) < 100:
                return rows
        raise ValueError("GitHub inventory exceeded pagination limit")

    def attestation_blob(self, sha, size):
        if (not isinstance(sha, str) or not re.fullmatch(r"[0-9a-f]{40}", sha)
            or type(size) is not int or not 0 < size <= ATTESTATION_BLOB_BYTE_LIMIT):
            raise ValueError("invalid acceptance attestation blob request")
        with subprocess.Popen(["gh", "api", self.prefix + "git/blobs/" + sha,
                               "-H", "Accept: application/vnd.github.raw+json"],
                              stdout=subprocess.PIPE, stderr=subprocess.DEVNULL) as process:
            payload = process.stdout.read(size + 1)
            if len(payload) > size:
                process.kill()
            status = process.wait()
        if status or len(payload) != size:
            raise ValueError("acceptance attestation blob unavailable or size mismatch; restore identical blob and retry")
        return payload

    def download(self, path, destination):
        accept = "application/json" if re.fullmatch(r"actions/artifacts/[0-9]+/zip", path) else "application/octet-stream"
        for attempt in range(2):
            with destination.open("wb") as stream:
                result = subprocess.run(["gh", "api", self.prefix + path, "-H", "Accept: " + accept],
                                        stdout=stream, stderr=subprocess.PIPE)
            if not result.returncode or attempt or not self._refresh_token(result):
                break
        if result.returncode:
            status = re.search(rb"HTTP ([0-9]{3})", result.stderr)
            diagnostic = " HTTP " + status[1].decode() if status else ""
            raise ValueError("GitHub download failed" + diagnostic + "; retry with retained candidate")

    def upload(self, release_id, path):
        # gh api supports streaming the exact file body to the uploads endpoint.
        result = subprocess.run(["gh", "api", "https://uploads.github.com/" + self.prefix +
                                 f"releases/{release_id}/assets?name={path.name}", "--method", "POST",
                                 "-H", "Content-Type: application/octet-stream", "--input", str(path)],
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        if result.returncode:
            raise ValueError("asset upload unfinished; retry reconciles remote assets")


def candidate_parts(candidate):
    match = re.fullmatch(r"r([1-9][0-9]*)-a([1-9][0-9]*)", candidate)
    if not match:
        raise ValueError("candidate must be rRUN_ID-aATTEMPT")
    return tuple(map(int, match.groups()))


def checked_identity(prepared):
    for name in ("identity.json", "source.tar.gz"):
        if not (prepared / name).is_file() or (prepared / name).is_symlink():
            raise ValueError("preparation metadata must be regular files")
    identity = json.loads((prepared / "identity.json").read_text())
    expected = {"schema_version", "candidate_id", "repository", "version", "commit", "source_fingerprint",
                "source_archive_sha256", "release_files"}
    if (set(identity) != expected or type(identity["schema_version"]) is not int or identity["schema_version"] != 1
        or not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+", identity["version"])
        or not re.fullmatch(r"[0-9a-f]{40}", identity["commit"])
        or any(not re.fullmatch(r"[0-9a-f]{64}", identity[key]) for key in
               ("source_fingerprint", "source_archive_sha256"))):
        raise ValueError("invalid preparation identity")
    candidate_parts(identity["candidate_id"])
    assets = prepared / "assets"
    names = subprocess.check_output(["bash", str(ROOT / "dev/release-assets.sh"), "--release-dir", str(assets),
                                     "--version", identity["version"]], text=True).splitlines()
    expected_names = {Path(name).name for name in names}
    if (set(identity["release_files"]) != expected_names
        or {path.name for path in assets.iterdir()} != expected_names
        or any(path.is_symlink() or not path.is_file() for path in assets.iterdir())
        or {path.name: a.digest(path) for path in assets.iterdir()} != identity["release_files"]
        or a.digest(prepared / "source.tar.gz") != identity["source_archive_sha256"]):
        raise ValueError("prepared inventory or hashes mismatch")
    for name in expected_names:
        if name.endswith(".provenance.json"):
            value = json.loads((assets / name).read_text())
            artifact = name.removesuffix(".provenance.json")
            if (value.get("sourceRevision") != identity["commit"] or value.get("version") != identity["version"]
                or value.get("sha256") != identity["release_files"][artifact] or value.get("artifact") != artifact):
                raise ValueError("prepared provenance mismatch")
        if name.endswith(".sha256"):
            artifact = name.removesuffix(".sha256")
            if (assets / name).read_text().strip() != identity["release_files"][artifact] + "  " + artifact:
                raise ValueError("prepared checksum mismatch")
    return identity


def verify_run(github, candidate):
    run_id, attempt = candidate_parts(candidate)
    run = github.api(f"actions/runs/{run_id}/attempts/{attempt}")
    workflow = github.api("actions/workflows/release.yml")
    if (run["workflow_id"] != workflow["id"] or run["event"] != "workflow_dispatch"
        or run["status"] != "completed" or run["conclusion"] != "success"
        or run["run_attempt"] != attempt or not same_repository(run["repository"]["full_name"], github.repository)):
        raise ValueError("preparation run/attempt did not pass")
    revision = run.get("head_sha")
    if not isinstance(revision, str) or not re.fullmatch(r"[0-9a-f]{40}", revision):
        raise ValueError("preparation workflow revision is missing or invalid")
    declaration = github.api("contents/.github/workflows/release.yml?ref=" + revision)
    if (declaration.get("type") != "file" or declaration.get("path") != ".github/workflows/release.yml"
        or not isinstance(declaration.get("sha"), str)):
        raise ValueError("invalid preparation workflow file identity")
    required = PREPARATION_WORKFLOW_POLICIES.get(declaration["sha"])
    if required is None:
        raise ValueError("unknown preparation workflow policy")
    jobs = github.pages(f"actions/runs/{run_id}/attempts/{attempt}/jobs", "jobs")
    if (len(jobs) != len(required) or {job["name"] for job in jobs} != required
        or any(job["status"] != "completed" or job["conclusion"] != "success" for job in jobs)):
        raise ValueError("preparation job inventory did not completely pass in this attempt")
    return {**run, "preparation_policy": declaration["sha"]}


def fetch(github, candidate, destination):
    verify_run(github, candidate)
    run_id, attempt = candidate_parts(candidate)
    artifacts = [item for item in github.pages(f"actions/runs/{run_id}/artifacts", "artifacts")
                 if item["name"] == f"release-candidate-{attempt}" and not item["expired"]]
    if len(artifacts) != 1:
        raise ValueError("exact preparation artifact unavailable")
    destination.mkdir(parents=True, exist_ok=False)
    destination.chmod(0o700)
    archive = destination / "download.zip"
    github.download(f"actions/artifacts/{artifacts[0]['id']}/zip", archive)
    with zipfile.ZipFile(archive) as zipped:
        for item in zipped.infolist():
            if item.filename.startswith("/") or ".." in Path(item.filename).parts:
                raise ValueError("unsafe candidate artifact")
        zipped.extractall(destination)
    archive.unlink()
    identity = checked_identity(destination)
    if identity["candidate_id"] != candidate or not same_repository(identity["repository"], github.repository):
        raise ValueError("preparation artifact belongs to another candidate")
    return identity


def export_candidate(output, version, commit, candidate, repository):
    if subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=ROOT, text=True).strip() != commit:
        raise ValueError("CI checkout is not the exact requested commit")
    if subprocess.check_output(["git", "status", "--porcelain", "--untracked-files=all"], cwd=ROOT):
        raise ValueError("CI public checkout changed after the pinned checkout")
    if not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+", version) or not re.fullmatch(r"[0-9a-f]{40}", commit):
        raise ValueError("stable semver and full commit SHA required")
    candidate_parts(candidate)
    output.mkdir(parents=True, exist_ok=False)
    assets = output / "assets"
    assets.mkdir()
    names = subprocess.check_output(["bash", "dev/release-assets.sh", "--release-dir", ".build/release",
                                     "--version", version], cwd=ROOT, text=True).splitlines()
    for name in names:
        shutil.copyfile(ROOT / name, assets / Path(name).name)
    fingerprint = a.source_fingerprint(ROOT)
    a.bundle(ROOT, output / "source.tar.gz")
    if a.source_fingerprint(ROOT) != fingerprint:
        raise ValueError("source changed during preparation")
    identity = {"schema_version": 1, "candidate_id": candidate, "repository": repository,
                "version": version, "commit": commit, "source_fingerprint": fingerprint,
                "source_archive_sha256": a.digest(output / "source.tar.gz"),
                "release_files": {path.name: a.digest(path) for path in sorted(assets.iterdir())}}
    write_json(output / "identity.json", identity)
    checked_identity(output)


def validate_operator_acceptance(document, name, command, identity):
    def sha(value):
        return isinstance(value, str) and re.fullmatch(r"[0-9a-f]{64}", value)
    def text(value, limit):
        return isinstance(value, str) and bool(value.strip()) and len(value) <= limit and not any(ord(c) < 32 for c in value)
    keys = {"schema_version", "check", "target", "tested", "command", "actual_command", "decision", "artifacts",
            "source_status", "target_status", "native_status", "exit_code", "duration_seconds", "launched_at_utc",
            "ended_at_utc", "environments", "cleanup"}
    if (not isinstance(document, dict) or set(document) != keys or type(document["schema_version"]) is not int
        or document["schema_version"] != 1 or not name.startswith("profile:") or document["check"] != name
        or canonical(document["target"]) != canonical(identity) or document["command"] != command
        or document["source_status"] not in ("pending", "failed") or document["target_status"] not in ("pending", "failed")
        or document["native_status"] != "failed" or type(document["exit_code"]) is not int
        or not 1 <= document["exit_code"] <= 255 or a.termination(document["exit_code"]) != "exit"):
        raise ValueError("invalid exact-candidate operator acceptance")
    tested = document["tested"]
    if (not isinstance(tested, dict) or set(tested) != {"version", "source_fingerprint", "runtime_file", "runtime_sha256",
        "candidate_bundle_sha256", "release_files", "candidate_sha256"} or tested["version"] != identity["version"]
        or not text(tested["runtime_file"], 128) or Path(tested["runtime_file"]).name != tested["runtime_file"]
        or any(not sha(tested[key]) for key in ("source_fingerprint", "runtime_sha256", "candidate_bundle_sha256", "candidate_sha256"))
        or not isinstance(tested["release_files"], dict) or not tested["release_files"]
        or any(not text(filename, 128) or Path(filename).name != filename or not sha(value)
               for filename, value in tested["release_files"].items())
        or tested["release_files"].get(tested["runtime_file"]) != tested["runtime_sha256"]):
        raise ValueError("operator acceptance tested candidate identity missing")
    decision = document["decision"]
    if (not isinstance(decision, dict) or set(decision) != {"reason", "authorization_reference", "repair_reference"}
        or any(not text(decision[key], limit) for key, limit in
               (("reason", 1024), ("authorization_reference", 256), ("repair_reference", 256)))):
        raise ValueError("operator acceptance requires public reason, authorization and repair reference")
    if (not isinstance(document["artifacts"], dict)
        or set(document["artifacts"]) != {"receipt", "declaration", "native", "launch", "timing", "log"}
        or any(not sha(value) for value in document["artifacts"].values())):
        raise ValueError("operator acceptance original evidence hashes missing")
    actual = document["actual_command"]
    prefix = ["timeout", "--signal=TERM", "--kill-after=300s", "90m", "env", "TMPDIR=/tmp",
              "SUBYARD_E2E_CONTROLLER_WORKSPACE=${CONTROLLER_WORKSPACE}",
              "SUBYARD_E2E_CANDIDATE_BUNDLE=${TESTED_BUNDLE}",
              "SUBYARD_E2E_CANDIDATE_SHA256=" + tested["candidate_bundle_sha256"]]
    if (not isinstance(actual, list) or actual[:-2] != prefix + command or actual[-2:-1] != ["--slot"]
        or not isinstance(actual[-1], str) or not re.fullmatch(r"[1-9][0-9]{0,2}", actual[-1])):
        raise ValueError("operator acceptance original command differs")
    duration = document["duration_seconds"]
    try:
        started, ended = (datetime.fromisoformat(document[key]) for key in ("launched_at_utc", "ended_at_utc"))
        if (started.utcoffset() is None or ended.utcoffset() is None or ended < started
            or type(duration) not in (int, float) or not math.isfinite(duration) or duration < 0):
            raise ValueError()
    except (TypeError, ValueError):
        raise ValueError("operator acceptance complete timing missing") from None
    environments = document["environments"]
    if not isinstance(environments, list) or not environments:
        raise ValueError("operator acceptance physical environment missing")
    counts = set()
    for item in environments:
        if not a.valid_environment(item):
            raise ValueError("invalid operator acceptance physical environment")
        counts.add(item["vm_count"])
    # Guest cleanup lists the VMs that were cleaned; a VM without a staged run directory needs none.
    cleaned = document["cleanup"].get("guest_cleanup") if isinstance(document["cleanup"], dict) else None
    vms = [item.get("vm") for item in cleaned] if isinstance(cleaned, list) and all(isinstance(item, dict) for item in cleaned) else None
    if (vms is None or any(type(vm) is not int or not 1 <= vm <= max(counts) for vm in vms) or vms != sorted(set(vms))
        or canonical(document["cleanup"]) != canonical({"guest_cleanup": [{"vm": vm, "exit_code": 0} for vm in vms],
                                                        "release_exit_code": 0, "lease_released": True})):
        raise ValueError("operator acceptance cleanup or release unconfirmed")


def operator_acceptances(paths, identity, root, receipt):
    accepted = {}
    required = a.commands(root, identity["version"], receipt["profiles"])
    for path in paths:
        declaration = a.read_transfer_json(path)
        if (not isinstance(declaration, dict) or set(declaration) != {"schema_version", "check", "target", "tested",
            "command", "decision", "source", "artifacts"} or type(declaration["schema_version"]) is not int
            or declaration["schema_version"] != 1):
            raise ValueError("invalid operator acceptance declaration")
        name = declaration["check"]
        if not isinstance(name, str) or not name.startswith("profile:") or name not in required or required[name] is None or name in accepted:
            raise ValueError("operator acceptance requires one exact declared runnable profile check")
        command = a.command_identity(required[name], root)
        source = declaration["source"]
        if not isinstance(source, dict) or set(source) != {"output", "receipt_sha256"} or not isinstance(source["output"], str):
            raise ValueError("operator acceptance source declaration missing")
        source_output = (path.parent / source["output"]).resolve()
        source_root, original = a.load_bound(source_output)
        old_commands = a.commands(source_root, original["version"], original["profiles"])
        if (name not in old_commands or old_commands[name] is None
            or a.command_identity(old_commands[name], source_root) != command
            or declaration["command"] != command or canonical(declaration["target"]) != canonical(identity)
            or declaration["tested"] != a.transfer_candidate(original)
            or source["receipt_sha256"] != a.digest(source_output / "receipt.json")):
            raise ValueError("operator acceptance original or target candidate binding changed")
        descriptors = declaration["artifacts"]
        if not isinstance(descriptors, dict) or set(descriptors) != {"native", "launch", "timing", "log"}:
            raise ValueError("operator acceptance original artifact declarations missing")
        files, hashes = {}, {"receipt": source["receipt_sha256"], "declaration": a.digest(path)}
        for role, descriptor in descriptors.items():
            if not isinstance(descriptor, dict) or set(descriptor) != {"path", "sha256"} or not isinstance(descriptor["path"], str):
                raise ValueError("invalid operator acceptance artifact declaration")
            files[role] = (path.parent / descriptor["path"]).resolve()
            hashes[role] = a.digest(files[role])
            if hashes[role] != descriptor["sha256"]:
                raise ValueError("operator acceptance original artifact changed")
        native, launch, timing = (a.read_transfer_json(files[role]) for role in ("native", "launch", "timing"))
        if (type(native.get("exit_code")) is not int or not 1 <= native["exit_code"] <= 255
            or a.termination(native["exit_code"]) != "exit" or native.get("session_id") is not None
            or not isinstance(native.get("chunk_id"), str) or not native["chunk_id"] or not isinstance(native.get("output"), str)
            or type(native.get("wall_time_seconds")) not in (int, float) or not math.isfinite(native["wall_time_seconds"])
            or native["wall_time_seconds"] < 0):
            raise ValueError("operator acceptance requires complete original native failure")
        prefix = ["timeout", "--signal=TERM", "--kill-after=300s", "90m", "env", "TMPDIR=/tmp"]
        argv = launch.get("argv")
        if (launch.get("cwd") != str(source_root) or not isinstance(argv, list) or not all(isinstance(value, str) for value in argv)
            or argv[:6] != prefix or len(argv) != len(prefix) + 4 + len(command) + 2):
            raise ValueError("operator acceptance original launcher differs")
        # The launcher's lane ID must equal the log header that selects the lane's own records.
        lane = a.launcher_lane(argv[6:10])
        assignments = dict(value.split("=", 1) for value in argv[6:10] if "=" in value)
        if (not lane or set(assignments) != {"SUBYARD_E2E_CONTROLLER_WORKSPACE", "SUBYARD_E2E_CANDIDATE_BUNDLE",
                                            "SUBYARD_E2E_CANDIDATE_SHA256", "SUBYARD_E2E_LANE"}
            or assignments["SUBYARD_E2E_CANDIDATE_BUNDLE"] != str(source_output / "candidate-bundle.tar.gz")
            or assignments["SUBYARD_E2E_CANDIDATE_SHA256"] != original["candidate_bundle_sha256"]
            or a.command_identity(argv[10:-2], source_root) != command or argv[-2] != "--slot"
            or not re.fullmatch(r"[1-9][0-9]{0,2}", argv[-1])):
            raise ValueError("operator acceptance original transport or command differs")
        duration = timing.get("whole_duration_seconds")
        clocks = [timing.get(key) for key in ("started_monotonic", "ended_monotonic")]
        if (any(timing.get(key) != launch.get(key) for key in ("cwd", "argv", "started_at", "started_monotonic"))
            or type(timing.get("exit_code")) is not int or timing["exit_code"] != native["exit_code"]
            or type(duration) not in (int, float) or not math.isfinite(duration) or duration < 0
            or any(type(value) not in (int, float) or not math.isfinite(value) for value in clocks)
            or not math.isclose(clocks[1] - clocks[0], duration, rel_tol=1e-9, abs_tol=1e-6)):
            raise ValueError("operator acceptance original complete timing differs")
        evidence = a.lane_evidence(files["log"], argv[-1], lane)
        if issue := a.lease_issue(evidence):
            raise ValueError("operator acceptance original cleanup or release unconfirmed: " + issue)
        environments = set(evidence.environments)
        for original_result in (original["checks"][name], receipt["checks"][name]):
            if (original_result.get("status") not in ("pending", "failed") or original_result.get("inherited")
                or "evidence_transfer" in original_result or original_result.get("status") == "failed" and
                (original_result.get("exit_code") != native["exit_code"] or original_result.get("log_sha256") != hashes["log"]
                 or original_result.get("command") != command)):
                raise ValueError("operator acceptance collector status or original failure differs")
        public = {"schema_version": 1, "check": name, "target": identity, "tested": declaration["tested"], "command": command,
                  "actual_command": prefix + ["SUBYARD_E2E_CONTROLLER_WORKSPACE=${CONTROLLER_WORKSPACE}",
                      "SUBYARD_E2E_CANDIDATE_BUNDLE=${TESTED_BUNDLE}", "SUBYARD_E2E_CANDIDATE_SHA256=" + original["candidate_bundle_sha256"]] + command + argv[-2:],
                  "decision": declaration["decision"], "artifacts": hashes, "source_status": original["checks"][name]["status"],
                  "target_status": receipt["checks"][name]["status"], "native_status": "failed", "exit_code": native["exit_code"],
                  "duration_seconds": duration, "launched_at_utc": launch.get("started_at"), "ended_at_utc": timing.get("ended_at"),
                  "environments": a.grant_environments(sorted(environments)),
                  "cleanup": {"guest_cleanup": [{"vm": vm, "exit_code": 0} for vm in evidence.cleaned],
                              "release_exit_code": 0, "lease_released": True}}
        validate_operator_acceptance(public, name, command, identity)
        accepted[name] = public
    return accepted


def validate_profile_deferral(document, name, command, identity, receipt_sha256):
    keys = {"schema_version", "check", "target", "command", "decision", "receipt_sha256", "original_status"}
    if (not isinstance(document, dict) or set(document) != keys or type(document["schema_version"]) is not int
        or document["schema_version"] != 1 or not name.startswith("profile:") or not a.is_live(name) or command is None
        or document["check"] != name or canonical(document["target"]) != canonical(identity)
        or document["command"] != command or document["receipt_sha256"] != receipt_sha256
        or document["original_status"] != "pending"):
        raise ValueError("invalid exact-candidate profile deferral")
    decision = document["decision"]
    if (not isinstance(decision, dict) or set(decision) != {"reason", "authorization_reference"}
        or any(not isinstance(decision[key], str) or not decision[key].strip() or len(decision[key]) > limit
               or any(ord(c) < 32 for c in decision[key])
               for key, limit in (("reason", 1024), ("authorization_reference", 256)))):
        raise ValueError("profile deferral requires public reason and authorization reference")


def profile_deferrals(output, names, reason, authorization_reference, identity, root, receipt):
    if not names:
        if reason is not None or authorization_reference is not None:
            raise ValueError("profile deferral reason and authorization require an explicit check")
        return {}
    required = a.commands(root, identity["version"], receipt["profiles"])
    if len(set(names)) != len(names):
        raise ValueError("duplicate profile deferral check")
    deferred = {}
    receipt_sha256 = a.digest(output / "receipt.json")
    for name in names:
        if not isinstance(name, str) or not name.startswith("profile:") or name not in required or required[name] is None:
            raise ValueError("profile deferral requires one exact declared runnable profile check")
        if receipt["checks"][name] != {"status": "pending"}:
            raise ValueError("profile deferral requires an unrun pending check")
        prefix = name.replace(":", "-").replace("/", "-")
        log = output / (prefix + ".log")
        if log.exists() or log.is_symlink() or any(re.fullmatch(re.escape(prefix) + r"-[0-9a-f]{8}\.log", path.name)
                                                  for path in output.glob(prefix + "-*.log")):
            raise ValueError("profile deferral cannot hide existing execution logs")
        deferred[name] = {"schema_version": 1, "check": name, "target": identity,
                          "command": a.command_identity(required[name], root),
                          "decision": {"reason": reason, "authorization_reference": authorization_reference},
                          "receipt_sha256": receipt_sha256, "original_status": "pending"}
        validate_profile_deferral(deferred[name], name, deferred[name]["command"], identity, receipt_sha256)
    events = output / "events.jsonl"
    if events.exists():
        with events.open() as stream:
            for line in stream:
                item = json.loads(line)
                if not isinstance(item, dict):
                    raise ValueError("invalid collector execution event")
                if item.get("check") in deferred:
                    raise ValueError("profile deferral cannot hide a previously attempted check")
    return deferred


def validate_placements(root, inventory, commands, checks, level, deferred):
    tiers = a.placement_tiers(root, inventory, level)
    refusals = []
    for name in sorted(commands.keys() - set(deferred)):
        if commands[name] and a.is_live(name):
            issue = a.placement_issue(name, checks[name].get("environments"), tiers[name])
            if issue:
                refusals.append(issue)
    refuse(refusals)


def attestation(output, identity, operator_acceptance_paths=(), profile_deferral_checks=(),
                deferral_reason=None, deferral_authorization_reference=None):
    root, receipt = a.load_bound(output)
    a.update_result(receipt)
    accepted = operator_acceptances(operator_acceptance_paths, identity, root, receipt)
    deferred_profiles = profile_deferrals(output, profile_deferral_checks, deferral_reason,
                                         deferral_authorization_reference, identity, root, receipt)
    if set(accepted) & set(deferred_profiles):
        raise ValueError("a profile check cannot have both failure acceptance and deferral")
    if a.tiered_catalog(root):
        if receipt.get("release_level", {}).get("level") not in ("ordinary", "full"):
            raise ValueError("missing or invalid release level in candidate receipt")
        checks = receipt["checks"] | accepted
        validate_placements(root, receipt["profiles"], a.commands(root, receipt["version"], receipt["profiles"]),
                            checks, receipt["release_level"]["level"], deferred_profiles)
    if ((receipt["reproducible_result"] != "passed" and not accepted and not deferred_profiles) or receipt.get("superseded") or receipt.get("preparation") != identity
        or receipt["source_fingerprint"] != identity["source_fingerprint"]
        or receipt["release_files"] != identity["release_files"]):
        raise ValueError("complete passing acceptance of this exact candidate is required")
    if receipt.get("release_level", {}).get("level") == "full":
        unrun = sorted(name for name, result in receipt["checks"].items() if a.optional_vm_not_run(name, result))
        if unrun:
            raise ValueError("full release requires every VM check; not run: " + ",".join(unrun))
    checks, manifests = {}, {}
    for name, result in receipt["checks"].items():
        if name in deferred_profiles:
            checks[name] = {"status": "not-run", "execution": "operator-deferred", "profile_deferral": deferred_profiles[name]}
            continue
        if name in accepted:
            decision = accepted[name]
            checks[name] = {"status": "failed", "exit_code": decision["exit_code"], "log_sha256": decision["artifacts"]["log"],
                            "execution": "operator-accepted", "environments": decision["environments"], "operator_acceptance": decision}
            continue
        if a.optional_vm_not_run(name, result):
            checks[name] = result.copy()
            continue
        if result["status"] == "passed":
            if result.get("exit_code") != 0 or not re.fullmatch(r"[0-9a-f]{64}", result.get("log_sha256", "")):
                raise ValueError("passing check lacks evidence")
            if not a.is_live(name) and "evidence_transfer" not in result and result.get("execution_environment") != receipt["environment"]:
                raise ValueError("passing local check execution environment differs")
            if result.get("execution") == "ci-preparation":
                if result.get("command") != a.ci_prepared_result(name, identity["candidate_id"]):
                    raise ValueError("CI preparation result lacks candidate binding")
            elif name != "package" and result.get("command") != a.command_identity(a.commands(root, receipt["version"], receipt["profiles"])[name], root):
                raise ValueError("passing check lacks command binding")
        checks[name] = {"status": result["status"], **({"log_sha256": result["log_sha256"], "exit_code": 0}
                                                     if result["status"] == "passed" else {})}
        if a.is_live(name) and result["status"] == "passed":
            checks[name]["environments"] = result.get("environments", [])
        if result.get("execution") == "ci-preparation":
            checks[name].update(execution="ci-preparation", ci_job=a.ci_prepared_job(name))
        if result.get("execution") == "ci-hosted":
            checks[name].update(execution="ci-hosted", ci_hosted=result["ci_hosted"],
                                execution_environment=result["execution_environment"])
        if "evidence_transfer" in result:
            checks[name]["execution"] = "inherited"
            checks[name]["evidence_transfer"] = result["evidence_transfer"]
            transfer = result["evidence_transfer"]
            if transfer["schema_version"] == 2:
                for key, role in (("tested_manifest_sha256", "manifest"), ("target_manifest_sha256", "target_manifest")):
                    manifests[transfer[key]] = a.read_transfer_json(output / result["evidence_files"][role])
        if "original_attempt" in result:
            record, manifest = a.original_attempt(output, receipt, name, result)
            checks[name]["original_attempt"] = record
            checks[name]["attempt_sha256"] = result["original_attempt"]["sha256"]
            manifests[record["manifest_sha256"]] = manifest
    external = {}
    for name, result in receipt["external_obligations"].items():
        if "deferral" in result:
            a.validate_external_deferral(result, identity_hash(identity))
            external[name] = {"status": "not-run", "deferral": result["deferral"]}
        elif a.optional_external_not_run(result):
            external[name] = {"status": "not-run"}
        else:
            if result["status"] != "passed" or not re.fullmatch(r"[0-9a-f]{64}", result.get("evidence_sha256", "")):
                raise ValueError("external obligation lacks actual evidence SHA-256 or authorized deferral")
            external[name] = {"status": "passed", "evidence_sha256": result["evidence_sha256"]}
    transfers = sorted(name for name, result in checks.items() if "evidence_transfer" in result)
    document = {"schema_version": 5 if manifests else 4 if deferred_profiles else 3 if accepted else 2 if transfers else 1, "candidate_id": identity["candidate_id"], "identity_sha256": identity_hash(identity),
            "receipt_sha256": a.digest(output / "receipt.json"), "environment": receipt["environment"],
            "checks": checks, "external_obligations": external,
            **({"reviewed_transfers": transfers} if transfers or accepted or deferred_profiles or manifests else {}),
            **({"operator_acceptances": sorted(accepted)} if accepted or deferred_profiles or manifests else {}),
            **({"profile_deferrals": sorted(deferred_profiles)} if deferred_profiles or manifests else {}),
            **({"manifests": manifests} if manifests else {})}
    if a.tiered_catalog(root):
        document["release_level"] = receipt.get("release_level", {}).get("level", "ordinary")
    if manifests and supports_manifest_sources(root):
        # The candidate's own publisher validates publication; earlier candidates accept only v5.
        document.update(zip(("manifests", "manifest_sources"), compact_manifests(manifests)), schema_version=6)
    elif manifests and len(canonical(document).encode()) > ATTESTATION_BYTE_LIMIT:
        raise ValueError("acceptance attestation exceeds uncompressed byte limit; this candidate's publisher "
                         "predates shared manifest sources (attestation v6): prepare a candidate that contains them")
    validate_attestation(document, identity, root)
    return document


def validate_attestation(document, identity, root):
    version = document.get("schema_version")
    keys = {"schema_version", "candidate_id", "identity_sha256", "receipt_sha256", "environment", "checks", "external_obligations"}
    tiered = a.tiered_catalog(root)
    if tiered:
        keys.add("release_level")
        if document.get("release_level") not in ("ordinary", "full"):
            raise ValueError("missing or invalid attested release level")
    if version in (2, 3, 4, 5, 6):
        keys.add("reviewed_transfers")
    if version in (3, 4, 5, 6):
        keys.add("operator_acceptances")
    if version in (4, 5, 6):
        keys.add("profile_deferrals")
    if version in (5, 6):
        keys.add("manifests")
    if version == 6:
        keys.add("manifest_sources")
    if len(canonical(document).encode()) > ATTESTATION_BYTE_LIMIT:
        raise ValueError("acceptance attestation exceeds uncompressed byte limit")
    if (set(document) != keys or type(version) is not int or version not in (1, 2, 3, 4, 5, 6) or document["candidate_id"] != identity["candidate_id"]
        or document["identity_sha256"] != identity_hash(identity)
        or not re.fullmatch(r"[0-9a-f]{64}", document["receipt_sha256"])):
        raise ValueError("acceptance attestation identity mismatch")
    transfers = sorted(name for name, result in document["checks"].items() if "evidence_transfer" in result)
    if (version == 1 and transfers or version in (2, 3, 4, 5, 6) and
        (version == 2 and not transfers or document["reviewed_transfers"] != transfers)):
        raise ValueError("reviewed transfer attestation inventory mismatch")
    accepted = sorted(name for name, result in document["checks"].items() if "operator_acceptance" in result)
    if (version not in (3, 4, 5, 6) and accepted or version in (3, 4, 5, 6) and
        (version == 3 and not accepted or document["operator_acceptances"] != accepted)):
        raise ValueError("operator acceptance attestation inventory mismatch")
    deferred_profiles = sorted(name for name, result in document["checks"].items() if "profile_deferral" in result)
    if (version not in (4, 5, 6) and deferred_profiles or version in (4, 5, 6) and
        (version == 4 and not deferred_profiles or document["profile_deferrals"] != deferred_profiles)):
        raise ValueError("profile deferral attestation inventory mismatch")
    manifests, referenced, attempt_ids = document.get("manifests", {}), set(), {}
    def bind_attempt(record):
        identifier, sha = record["id"], a.evidence_hash(record)
        if identifier in attempt_ids and attempt_ids[identifier] != sha:
            raise ValueError("conflicting original attempt references")
        attempt_ids[identifier] = sha

    if version == 6:
        manifests = expand_manifests(manifests, document["manifest_sources"])
    if version in (5, 6):
        if not isinstance(manifests, dict) or not manifests:
            raise ValueError("missing attestation manifests")
        for sha, manifest in manifests.items():
            a.validate_manifest(manifest)
            if not a.is_sha(sha) or a.evidence_hash(manifest) != sha:
                raise ValueError("attestation manifest hash mismatch")
    environment = document["environment"]
    if (not isinstance(environment, dict) or set(environment) != {"system", "machine", "go"}
        or any(not isinstance(value, str) or not value or len(value) > 256 or any(ord(c) < 32 for c in value)
               for value in environment.values())):
        raise ValueError("acceptance execution environment missing")
    inventory = a.profile_inventory(root)
    required = a.commands(root, identity["version"], inventory)
    required["package"] = ["ci-prepared"]
    if set(document["checks"]) != set(required):
        raise ValueError("acceptance attestation check inventory mismatch")
    if tiered:
        validate_placements(root, inventory, required, document["checks"], document["release_level"], deferred_profiles)
    optional_vms = a.vm_checks_optional(root)
    # The ordinary-release gate even when failure acceptance or profile deferral bypasses the aggregate.
    required_vms = a.required_vm_checks(document["checks"], a.core_vm_requirements(root))
    for name, command in required.items():
        result = document["checks"][name]
        if optional_vms and command and a.optional_vm_not_run(name, result):
            if name in required_vms:
                raise ValueError(f"{name} is required by {required_vms[name]} but was not run")
            continue
        if command is None or (name == "process-coverage" and result == {"status": "not-applicable"}):
            if result != {"status": "not-applicable"}:
                raise ValueError("invalid not-applicable attestation")
        else:
            if name in deferred_profiles:
                validate_profile_deferral(result["profile_deferral"], name, a.command_identity(command, root), identity,
                                          document["receipt_sha256"])
                if (set(result) != {"status", "execution", "profile_deferral"} or result["status"] != "not-run"
                    or result["execution"] != "operator-deferred"):
                    raise ValueError("profile deferral must retain not-run execution")
                continue
            if name in accepted:
                decision = result["operator_acceptance"]
                validate_operator_acceptance(decision, name, a.command_identity(command, root), identity)
                if (set(result) != {"status", "exit_code", "log_sha256", "execution", "environments", "operator_acceptance"}
                    or result["status"] != "failed" or type(result["exit_code"]) is not int or result["exit_code"] != decision["exit_code"]
                    or result["log_sha256"] != decision["artifacts"]["log"] or result["execution"] != "operator-accepted"
                    or result["environments"] != decision["environments"]):
                    raise ValueError("operator acceptance original failure changed")
                continue
            keys = {"status", "log_sha256", "exit_code"} | ({"environments"} if a.is_live(name) else set())
            if result.get("execution") == "ci-preparation":
                if a.ci_prepared_job(name) is None or result.get("ci_job") != a.ci_prepared_job(name):
                    raise ValueError("CI preparation result names a different job")
                keys |= {"execution", "ci_job"}
            if result.get("execution") == "ci-hosted":
                keys |= {"execution", "ci_hosted", "execution_environment"}
                if "original_attempt" not in result:
                    raise ValueError("hosted attestation lacks original attempt")
            if "evidence_transfer" in result:
                keys |= {"execution", "evidence_transfer"}
            if "original_attempt" in result:
                keys |= {"original_attempt", "attempt_sha256"}
            if (set(result) != keys or result["status"] != "passed" or type(result["exit_code"]) is not int or result["exit_code"] != 0
                or not re.fullmatch(r"[0-9a-f]{64}", result["log_sha256"])):
                raise ValueError("missing passing acceptance evidence")
            if "evidence_transfer" in result:
                target = {"candidate_sha256": identity_hash(identity), "version": identity["version"],
                          "source_fingerprint": identity["source_fingerprint"], "release_files": identity["release_files"]}
                transfer = result["evidence_transfer"]
                if transfer.get("schema_version") == 2:
                    if version not in (5, 6):
                        raise ValueError("original attempt transfer requires v5 attestation")
                    referenced.update(transfer[key] for key in ("tested_manifest_sha256", "target_manifest_sha256"))
                a.validate_evidence_transfer(transfer, name, a.command_identity(command, root), target, result["log_sha256"], manifests, root)
                if transfer.get("schema_version") == 2:
                    bind_attempt(transfer["original_attempt"])
                if result["execution"] != "inherited" or result.get("environments", []) != result["evidence_transfer"]["environments"]:
                    raise ValueError("reviewed transfer execution provenance changed")
            if "original_attempt" in result:
                record = result["original_attempt"]
                if version not in (5, 6) or "evidence_transfer" in result or not isinstance(record, dict) or record.get("manifest_sha256") not in manifests:
                    raise ValueError("dangling or conflicting original attempt reference")
                manifest_sha = record["manifest_sha256"]
                referenced.add(manifest_sha)
                manifest = manifests[manifest_sha]
                a.validate_attempt(record, manifest, name, a.command_identity(command, root), result["log_sha256"])
                bind_attempt(record)
                if (a.evidence_hash(record) != result["attempt_sha256"] or record["result"]["status"] != "passed"
                    or record["result"]["exit_code"] != 0 or record["result"]["capture_status"] != "recorded"
                    or result.get("execution") != "ci-hosted" and (manifest["environment"] != document["environment"]
                        or record["result"]["execution_environment"] != document["environment"])
                    or result.get("environments", []) != record["result"]["environments"]
                    or any(manifest["candidate"][key] != value for key, value in {
                        "candidate_sha256": identity_hash(identity), "version": identity["version"],
                        "source_fingerprint": identity["source_fingerprint"], "release_files": identity["release_files"]}.items())):
                    raise ValueError("attestation original attempt changed")
                if result.get("execution") == "ci-hosted":
                    hosted = {**record["result"], "execution": "ci-hosted", "ci_hosted": result["ci_hosted"]}
                    arch = {"x86_64": "amd64", "aarch64": "arm64"}.get(manifest["environment"]["machine"])
                    runtime = f"subyard-{identity['version']}-linux-{arch}.tar.gz"
                    candidate = {**manifest["candidate"], "candidate_sha256": identity_hash(identity),
                                 "version": identity["version"], "source_fingerprint": identity["source_fingerprint"],
                                 "release_files": identity["release_files"], "runtime_file": runtime,
                                 "runtime_sha256": identity["release_files"].get(runtime)}
                    a.validate_hosted_binding(name, hosted, candidate, manifest)
                    if (result["execution_environment"] != manifest["environment"]
                        or result["ci_hosted"]["head_sha"] != identity["commit"]
                        or manifest["candidate"]["release_files"].get(manifest["candidate"]["runtime_file"]) != manifest["candidate"]["runtime_sha256"]):
                        raise ValueError("hosted attestation runner or runtime binding changed")
            if a.is_live(name):
                environments = result["environments"]
                if not isinstance(environments, list) or not environments:
                    raise ValueError("physical acceptance environment missing")
                for item in environments:
                    if not a.valid_environment(item):
                        raise ValueError("invalid physical acceptance environment")
    if set(manifests) != referenced:
        raise ValueError("extra or dangling attestation manifest references")
    external = a.external_inventory(root)
    if set(document["external_obligations"]) != set(external):
        raise ValueError("external obligation attestation inventory mismatch")
    for name, result in document["external_obligations"].items():
        if external[name].get("required", True) is False and result == {"status": "not-run"}:
            continue
        if "deferral" in result:
            if set(result) != {"status", "deferral"}:
                raise ValueError("invalid external deferral attestation")
            a.validate_external_deferral(result, identity_hash(identity))
            continue
        if (set(result) != {"status", "evidence_sha256"} or result["status"] != "passed"
            or not re.fullmatch(r"[0-9a-f]{64}", result["evidence_sha256"])):
            raise ValueError("external obligation evidence missing")


# A dispatched ref must point at the candidate. Retain file-policy checks as well:
# release.yml defines preparation, release-publish.yml fetches the candidate with
# the ref's tooling before checking out the pinned commit, and release-assets.sh
# names the expected assets during that fetch.
WORKFLOW_REF_FILES = (".github/workflows/release.yml", ".github/workflows/release-publish.yml", "dev/release-assets.sh")
WORKFLOW_REF_PATTERN = re.compile(r"[A-Za-z0-9][A-Za-z0-9._/-]{0,254}")


def release_branch(version, commit):
    return "release/" + version + "-" + commit[:12]


# The `release` environment of release-publish.yml deploys only from these branches.
RELEASE_REF_PREFIX = "release/"


def allowed_workflow_ref(ref, default):
    return ref == default or ref.startswith(RELEASE_REF_PREFIX)


def allowed_workflow_refs(default):
    return "the default branch " + default + " or a " + RELEASE_REF_PREFIX + "** branch"


def default_branch(github):
    value = github.api("")
    if not isinstance(value, dict) or not isinstance(value.get("default_branch"), str):
        raise ValueError("invalid GitHub branch inventory")
    return value["default_branch"]


def workflow_file_blob(github, path, ref):
    value = github.api("contents/" + path + "?ref=" + urllib.parse.quote(ref, safe=""), missing=True)
    if value is None:
        return None
    if (not isinstance(value, dict) or value.get("type") != "file" or value.get("path") != path
        or not isinstance(value.get("sha"), str) or not re.fullmatch(r"[0-9a-f]{40}", value["sha"])):
        raise ValueError("invalid workflow file identity: " + path + " at " + ref)
    return value["sha"]


def select_workflow_ref(github, version, commit, explicit=None):
    """Return a ref whose dispatched workflows run this candidate unchanged, and refusals.

    Every ref must have the candidate as its head and be the default branch or a release/**
    branch. Prefer the default branch when it qualifies, then release branches in name order.
    Never create or push a branch."""
    refusals, refs, branches, details, disallowed = [], [], {}, [], []
    candidate = {path: workflow_file_blob(github, path, commit) for path in WORKFLOW_REF_FILES}
    absent = [path for path, blob in candidate.items() if blob is None]
    hint = len(absent) in (0, len(WORKFLOW_REF_FILES))
    if not hint:
        refusals.extend("candidate commit " + commit + " lacks " + path for path in absent)
    elif absent and github.api("commits/" + commit, missing=True) is not None:
        hint = False
        refusals.append("candidate commit " + commit + " has no release workflow files")
    elif absent:
        refusals.append("candidate commit " + commit + " is not on GitHub")
    policy = candidate[WORKFLOW_REF_FILES[0]]
    if policy is not None and policy not in PREPARATION_WORKFLOW_POLICIES:
        hint = False
        refusals.append("candidate " + WORKFLOW_REF_FILES[0] + " blob " + policy +
                        " has an unknown preparation workflow policy; register the reviewed blob in this tooling")
    if explicit is not None:
        if not WORKFLOW_REF_PATTERN.fullmatch(explicit) or ".." in explicit or explicit.endswith(("/", ".lock")):
            refusals.append("invalid --workflow-ref " + shlex.quote(explicit))
        else:
            default = default_branch(github)
            allowed = allowed_workflow_ref(explicit, default)
            if not allowed:
                refusals.append("--workflow-ref " + explicit + " is not allowed; use " + allowed_workflow_refs(default))
            branches[explicit] = github.api("git/ref/heads/" + urllib.parse.quote(explicit, safe="/"), missing=True)
            # workflow_dispatch runs only a branch or tag; a commit SHA would fail after dispatch intent.
            if branches[explicit] is None:
                refusals.append("--workflow-ref " + explicit + " is not a branch")
            elif allowed:
                refs = [explicit]
    elif not absent:
        default = default_branch(github)
        heads = github.api("commits/" + commit + "/branches-where-head")
        if (not isinstance(heads, list)
            or any(not isinstance(item, dict) or not isinstance(item.get("name"), str) for item in heads)):
            raise ValueError("invalid GitHub branch inventory")
        others = sorted({item["name"] for item in heads} - {default})
        refs = [default] + [name for name in others if allowed_workflow_ref(name, default)]
        disallowed = [name + ": not allowed; use " + allowed_workflow_refs(default)
                      for name in others if not allowed_workflow_ref(name, default)]
    compatible = None
    for ref in refs if not absent else []:
        branch = branches.get(ref) if ref in branches else github.api(
            "git/ref/heads/" + urllib.parse.quote(ref, safe="/"), missing=True)
        if branch is None:
            details.append(ref + ": branch not found")
            continue
        if (not isinstance(branch, dict) or not isinstance(branch.get("object"), dict)
            or branch["object"].get("type") != "commit"
            or not isinstance(branch["object"].get("sha"), str)
            or not re.fullmatch(r"[0-9a-f]{40}", branch["object"]["sha"])):
            raise ValueError("invalid workflow branch head: " + ref)
        at_candidate = branch["object"]["sha"] == commit
        if not at_candidate:
            details.append(ref + ": head " + branch["object"]["sha"] + " is not candidate " + commit)
        blobs = {path: workflow_file_blob(github, path, ref) for path in WORKFLOW_REF_FILES}
        if all(blob is None for blob in blobs.values()):
            details.append(ref + ": ref not found or has no release workflow files")
            continue
        differs = [path + (" is missing" if blobs[path] is None else " differs from the candidate")
                   for path in WORKFLOW_REF_FILES if blobs[path] != candidate[path]]
        if differs:
            details.append(ref + ": " + "; ".join(differs))
        elif at_candidate and compatible is None:
            compatible = ref
    details.extend(disallowed)
    if details and compatible is None:
        refusals.append("no workflow ref runs candidate " + commit + " unchanged:\n" +
                        "\n".join("    " + line for line in details))
    if compatible is None and hint:
        branch = release_branch(version, commit)
        refusals.append("Create the release branch at the candidate, publish it, then repeat this command" +
                        (" with --workflow-ref " + branch if explicit is not None else "") + ":\n" +
                        "    git branch " + branch + " " + commit + "\n" +
                        "    git push origin " + branch)
    return (None if refusals else compatible), refusals


def stable_tag_refusals(github, version, commit):
    """Refuse a new preparation whose stable version tag already exists."""
    tag = "v" + version
    ref = github.api("git/ref/tags/" + tag, missing=True)
    if ref is None:
        return []
    obj = github.api("git/tags/" + ref["object"]["sha"]) if ref.get("object", {}).get("type") == "tag" else {}
    owner = re.fullmatch(r"Subyard candidate (r[1-9][0-9]*-a[1-9][0-9]*) identity [0-9a-f]{64}",
                         str(obj.get("message", "")).strip())
    if owner and obj.get("object", {}).get("type") == "commit" and obj["object"].get("sha") == commit:
        return ["stable tag " + tag + " already belongs to candidate " + owner[1] +
                " of this commit; continue it with: dev/release.sh publish --candidate " + owner[1]]
    return ["stable tag " + tag + " is already occupied; prepare a free version"]


def retained_workflow_ref(state, explicit):
    if state.get("dispatch_started") and explicit is not None and explicit != state["workflow_ref"]:
        return ["this request already uses workflow ref " + state["workflow_ref"] +
                "; repeat the command without --workflow-ref or with --workflow-ref " + state["workflow_ref"]]
    return []


def refuse(refusals):
    if refusals:
        raise ValueError("\n".join(refusals) + "\nNothing was dispatched.")


def verify_owned_ref(github, tag, marker, commit, ref=None):
    ref = ref if ref is not None else github.api("git/ref/tags/" + tag)
    if ref["object"]["type"] != "tag":
        raise ValueError("stable tag is occupied by foreign/legacy state")
    obj = github.api("git/tags/" + ref["object"]["sha"])
    if (obj["message"].strip() != marker or obj["object"].get("type") != "commit"
        or obj["object"].get("sha") != commit):
        raise ValueError("stable tag belongs to another candidate")
    return ref


def report_inherited_checks(document):
    for name, result in sorted(document["checks"].items()):
        if "evidence_transfer" in result:
            review = result["evidence_transfer"]["review"]
            print(f"PUBLICATION inherited={name} authorization={review['authorization_reference']} reason={review['reason']}", flush=True)


def report_ci_checks(document):
    counted = sorted(name for name, result in document["checks"].items() if result.get("execution") == "ci-preparation")
    if counted:
        print("PUBLICATION ci_counted=" + ",".join(counted) + " execution=ci-preparation", flush=True)


    hosted = sorted(name for name, result in document["checks"].items() if result.get("execution") == "ci-hosted")
    if hosted:
        print("PUBLICATION ci_hosted=" + ",".join(hosted) + " execution=ci-hosted", flush=True)


def report_unrun_checks(document, root):
    required = a.required_vm_checks(document["checks"], a.core_vm_requirements(root))
    optional_vms = [name for name, result in document["checks"].items() if a.optional_vm_unrequired(name, result, required)]
    if optional_vms:
        print("PUBLICATION vm_optional_not_run=" + ",".join(optional_vms) + " status=not-run", flush=True)
    optional = [name for name, result in document["external_obligations"].items() if result == {"status": "not-run"}]
    if optional:
        print("PUBLICATION external_optional_not_run=" + ",".join(optional) + " status=not-run", flush=True)
    if document.get("profile_deferrals"):
        print("PUBLICATION profile_deferred=" + ",".join(document["profile_deferrals"])
              + " status=not-run execution=operator-deferred", flush=True)


def publish_remote(github, prepared, document, root):
    document = decode_attestation(document, github)
    identity = checked_identity(prepared)
    if not same_repository(identity["repository"], github.repository) or a.source_fingerprint(root) != identity["source_fingerprint"]:
        raise ValueError("publication source/repository mismatch")
    run = verify_run(github, identity["candidate_id"])
    validate_attestation(document, identity, root)
    counted = sorted(name for name, result in document["checks"].items() if result.get("execution") == "ci-preparation")
    if counted and run["preparation_policy"] not in CI_COUNTED_POLICIES:
        raise ValueError("preparation workflow policy does not run the counted checks: " + ",".join(counted))
    preflights = [name for name in counted if name.startswith("profile-preflight:")]
    if preflights and run["preparation_policy"] not in a.CI_PREFLIGHT_POLICIES:
        raise ValueError("preparation workflow policy does not run the counted checks: " + ",".join(preflights))
    hosted = {name: result for name, result in document["checks"].items() if result.get("execution") == "ci-hosted"}
    if hosted:
        nested = a.hosted_nested_checks(root, a.profile_inventory(root))
        for name, result in hosted.items():
            hosted_run_job(github, identity, name, result["ci_hosted"], nested)
    report_unrun_checks(document, root)
    report_inherited_checks(document)
    report_ci_checks(document)
    for name in document.get("operator_acceptances", []):
        print(f"PUBLICATION operator_accepted={name} native_status=failed exit_code={document['checks'][name]['exit_code']}", flush=True)
    deferred = [name for name, item in document["external_obligations"].items() if "deferral" in item]
    if deferred:
        print("PUBLICATION external_deferred=" + ",".join(deferred) + " execution=not-run", flush=True)
    marker = "Subyard candidate " + identity["candidate_id"] + " identity " + identity_hash(identity)
    tag = "v" + identity["version"]
    releases = [item for item in github.pages("releases") if item["tag_name"] == tag]
    if len(releases) > 1:
        raise ValueError("ambiguous release state")
    if releases and (releases[0].get("body", "").strip() != marker or releases[0].get("prerelease")):
        raise ValueError("release is foreign or contradictory")
    ref = github.api("git/ref/tags/" + tag, missing=True)
    if ref is None:
        obj = github.api("git/tags", "POST", {"tag": tag, "message": marker, "object": identity["commit"], "type": "commit"})
        github.api("git/refs", "POST", {"ref": "refs/tags/" + tag, "sha": obj["sha"]})
        ref = github.api("git/ref/tags/" + tag)
    ref = verify_owned_ref(github, tag, marker, identity["commit"], ref)
    release = releases[0] if releases else github.api("releases", "POST", {
        "tag_name": tag, "target_commitish": identity["commit"], "name": "Subyard " + identity["version"],
        "body": marker, "draft": True, "prerelease": False})
    if release.get("body", "").strip() != marker or release.get("prerelease"):
        raise ValueError("release is foreign or contradictory")
    expected = identity["release_files"]
    assets = github.pages(f"releases/{release['id']}/assets")
    if len({item["name"] for item in assets}) != len(assets) or any(item["name"] not in expected for item in assets):
        raise ValueError("release has foreign or duplicate assets")
    present = {item["name"]: item for item in assets}
    for name, sha in expected.items():
        if name in present and present[name].get("state") == "starter":
            if not release["draft"] or present[name].get("size") != 0:
                raise ValueError("contradictory unfinished upload")
            # GitHub documents starter assets after HTTP 502 as safe to delete.
            github.api(f"releases/assets/{present[name]['id']}", "DELETE")
            del present[name]
        if name not in present:
            if not release["draft"]:
                raise ValueError("published release inventory incomplete")
            github.upload(release["id"], prepared / "assets" / name)
    if release["draft"]:
        verify_release_assets(github, release["id"], expected)
        github.api(f"releases/{release['id']}", "PATCH", {"draft": False, "make_latest": "true"})
    actual = github.api(f"releases/{release['id']}")
    if (actual["draft"] or actual.get("immutable") is not True or actual["tag_name"] != tag
        or actual.get("body", "").strip() != marker or actual.get("prerelease")):
        raise ValueError("actual release is not immutable and fully published; never roll back")
    final_ref = github.api("git/ref/tags/" + tag)
    if final_ref["object"] != ref["object"]:
        raise ValueError("stable ref changed during publication")
    verify_release_assets(github, release["id"], expected)
    return actual


def verify_release_assets(github, release_id, expected):
    assets = github.pages(f"releases/{release_id}/assets")
    if len(assets) != len(expected) or {item["name"] for item in assets} != set(expected):
        raise ValueError("remote asset inventory incomplete")
    with tempfile.TemporaryDirectory(prefix="subyard-release-assets-", dir="/tmp") as temporary:
        for item in assets:
            if item.get("state") != "uploaded":
                raise ValueError("unfinished asset upload; preserve draft for operator inspection")
            downloaded = Path(temporary) / "asset"
            github.download(f"releases/assets/{item['id']}", downloaded)
            if a.digest(downloaded) != expected[item["name"]] or downloaded.stat().st_size != item["size"]:
                raise ValueError("remote asset hash mismatch; never overwrite")


def discover(github, workflow, request, retry_until=None):
    # GitHub can index new runs in the event-filtered listing much later.
    runs = github.pages(f"actions/workflows/{workflow}/runs", "workflow_runs",
                        **({"retry_until": retry_until} if retry_until is not None else {}))
    matches = {run["id"]: run for run in runs if run["display_title"] == "Subyard " + request}
    if len(matches) > 1:
        raise ValueError("ambiguous dispatch identity")
    return next(iter(matches.values()), None)


def dispatch(github, workflow, inputs, state, path, asynchronous=False):
    request = state["request"]
    if not state.get("dispatch_started"):
        dispatched_inputs = {**inputs, "request": request}
        if len(canonical(dispatched_inputs)) > DISPATCH_INPUT_LIMIT:
            raise ValueError("workflow dispatch inputs exceed 65535-character limit")
        state["dispatch_started"] = True
        state["status"] = "dispatch-outcome-unknown"
        write_json(path, state)  # Persist intent before a possibly lost response.
        github.api(f"actions/workflows/{workflow}/dispatches", "POST", {"ref": state["workflow_ref"], "inputs": dispatched_inputs})
    deadline = time.monotonic() + 120
    while time.monotonic() < deadline:
        try:
            run = discover(github, workflow, request, retry_until=deadline)
        except GitHubReadDeadline:
            break
        if asynchronous:
            if run:
                state.update(run_id=run["id"], run_attempt=run["run_attempt"], status=run["status"])
                write_json(path, state)
            return run
        if run:
            if state.get("run_attempt") != run["run_attempt"]:
                clear_completion(state)
                state["run_attempt"] = run["run_attempt"]
            state["run_id"] = run["id"]
            if run["status"] == "completed" and run["conclusion"] != "success":
                # Persist rerun intent too: response loss must not launch another attempt.
                target = run["run_attempt"] + 1
                if state.get("rerun_attempt", 0) < target:
                    clear_completion(state)
                    state["rerun_attempt"] = target
                    state["status"] = "rerun-outcome-unknown"
                    write_json(path, state)
                    github.api(f"actions/runs/{run['id']}/rerun", "POST")
                while time.monotonic() < deadline:
                    try:
                        run = github.api(f"actions/runs/{run['id']}", retry_until=deadline)
                    except GitHubReadDeadline:
                        raise ValueError("rerun outcome unknown; repeat command to discover retained attempt") from None
                    if run["run_attempt"] >= target:
                        break
                    time.sleep(2)
                else:
                    raise ValueError("rerun outcome unknown; repeat command to discover retained attempt")
            state["status"] = "running"
            write_json(path, state)
            print("RUN " + run["html_url"], flush=True)
            try:
                last_report = 0
                while True:
                    try:
                        run = github.api(f"actions/runs/{run['id']}", retry_until=time.monotonic() + 120)
                    except GitHubReadDeadline:
                        raise ValueError("run status unknown; repeat command resumes the same request") from None
                    if state.get("run_attempt") != run["run_attempt"]:
                        clear_completion(state)
                    state["run_attempt"] = run["run_attempt"]
                    state["status"] = run["status"]
                    write_json(path, state)
                    if run["status"] == "completed":
                        state.setdefault("observed_at", utc_now())
                        state.setdefault("completed_at", run.get("completed_at"))
                        state["github_updated_at"] = run.get("updated_at")
                        state["status"] = "passed" if run["conclusion"] == "success" else run["conclusion"]
                        write_json(path, state)
                        if run["conclusion"] != "success":
                            raise ValueError("workflow failed/cancelled; repeat command resumes the same request")
                        return run
                    if time.monotonic() - last_report >= 60:
                        print(f"WAIT run={run['id']} attempt={run['run_attempt']} status={run['status']}", flush=True)
                        last_report = time.monotonic()
                    time.sleep(20)
            except KeyboardInterrupt:
                state["status"] = "interrupted"
                write_json(path, state)
                raise
        # A dispatch can take time to appear; keep discovery reads spaced and bounded.
        if deadline - time.monotonic() <= 2:
            break
        time.sleep(2)
    raise ValueError("dispatch outcome unknown; repeat command to discover retained request, do not duplicate dispatch")


# release-vm.yml runs each nested check in copies named "CHECK #COPY"; a copy on an unsupported
# runner CPU skips its check step and succeeds without evidence.
HOSTED_NESTED_COPIES = 3
HOSTED_RUN_STEP = "Run exact collector selection through the shared pool setup"
HOSTED_DISPATCH_STEP = "Dispatch nested checks again on new runners"
HOSTED_COPY_JOB = re.compile(r"(.+) #([0-9]+)")


def hosted_job_check(job):
    """A Release VM job's check and its copy number, or None for an ordinary check job."""
    match = HOSTED_COPY_JOB.fullmatch(job.get("name") or "")
    return (match[1], int(match[2])) if match else (job.get("name"), None)


def hosted_copy_ran(job):
    return any(step.get("name") == HOSTED_RUN_STEP and step.get("conclusion") not in (None, "skipped")
               for step in job.get("steps") or ())


def hosted_run_job(github, identity, name, metadata, nested):
    """Recheck GitHub-owned execution facts, independently of artifact claims."""
    run_id, attempt = metadata["run_id"], metadata["run_attempt"]
    run = github.api(f"actions/runs/{run_id}/attempts/{attempt}")
    workflow = github.api("actions/workflows/release-vm.yml")
    if (run.get("workflow_id") != workflow["id"] or run.get("event") != "workflow_dispatch"
        or run.get("head_sha") != identity["commit"] or run.get("run_attempt") != attempt
        or not same_repository(run.get("repository", {}).get("full_name", ""), identity["repository"])):
        raise ValueError("hosted run workflow, candidate SHA or repository mismatch")
    policy = workflow_file_blob(github, ".github/workflows/release-vm.yml", identity["commit"])
    if policy not in a.CI_HOSTED_POLICIES or metadata["policy"] != policy:
        raise ValueError("unknown hosted workflow policy")
    jobs = github.pages(f"actions/runs/{run_id}/attempts/{attempt}/jobs", "jobs")
    matches = [job for job in jobs if job.get("id") == metadata["job_id"]]
    if (len(matches) != 1 or hosted_job_check(matches[0])[0] != name or matches[0].get("status") != "completed"
        or matches[0].get("conclusion") != "success" or matches[0].get("head_sha") != identity["commit"]):
        raise ValueError("hosted check job has not passed on the candidate SHA")
    if hosted_job_check(matches[0])[1] is not None:
        # A copy counts only when it ran the check, every copy of the attempt finished and none
        # that ran it failed.
        copies = [job for job in jobs if hosted_job_check(job)[0] == name and hosted_job_check(job)[1] is not None]
        if name not in nested or not hosted_copy_ran(matches[0]):
            raise ValueError("hosted check copy did not run the check")
        if any(job.get("status") != "completed" for job in copies):
            raise ValueError("another copy of the hosted check has not finished in the same attempt")
        if any(hosted_copy_ran(job) and job.get("conclusion") != "success" for job in copies):
            raise ValueError("another copy of the hosted check failed in the same attempt")
    return run


def start_ci_hosted(github, directory, identity, workflow_ref=None):
    output = directory / "acceptance"
    root, receipt = a.load_bound(output)
    names = a.hosted_checks(root, identity["version"], receipt["profiles"])
    path = directory / "ci-hosted.json"
    if path.exists():
        state = json.loads(path.read_text())
        if state.get("identity_sha256") != identity_hash(identity) or state.get("inventory", state.get("checks")) != names:
            raise ValueError("retained hosted request candidate or check inventory changed")
    else:
        if not names:
            return
        policy = workflow_file_blob(github, ".github/workflows/release-vm.yml", identity["commit"])
        if policy not in a.CI_HOSTED_POLICIES:
            for name in names:
                print(f"CI-HOSTED-SKIP {name}: unknown hosted workflow policy", flush=True)
            return
        nested = a.hosted_nested_checks(root, receipt["profiles"])
        dispatched = names
        if policy not in a.CI_HOSTED_NESTED_POLICIES:
            # Without the Intel gate a nested check cannot finish on hosted runners: it runs locally.
            dispatched = [name for name in names if name not in nested]
            for name in sorted(set(names) - set(dispatched)):
                print(f"CI-HOSTED-SKIP {name}: hosted workflow policy runs no nested VM checks", flush=True)
            if not dispatched:
                return
        heads = github.api("commits/" + identity["commit"] + "/branches-where-head")
        # Nested retries run on this ref and stop once it moves: prefer the preparation's release branch.
        refs = sorted((item["name"] for item in heads if item.get("commit", {}).get("sha") == identity["commit"]),
                      key=lambda ref: (ref != workflow_ref, not ref.startswith("release/"), ref))
        if not refs:
            for name in names:
                print(f"CI-HOSTED-SKIP {name}: no branch at candidate commit", flush=True)
            return
        state = {"request": str(uuid.uuid4()), "workflow_ref": refs[0], "checks": dispatched,
                 "identity_sha256": identity_hash(identity)}
        if dispatched != names:
            state["inventory"] = names
        if policy in a.CI_HOSTED_NESTED_POLICIES:
            state["nested"] = [name for name in names if name in nested]
        write_json(path, state)
    run_id, attempt = candidate_parts(identity["candidate_id"])
    nested = state.get("nested")
    inputs = {"candidate_run": str(run_id), "candidate_attempt": str(attempt), "commit": identity["commit"],
              "version": identity["version"], "checks": canonical([name for name in state["checks"] if name not in (nested or ())])}
    if nested is not None:
        # Only a reviewed workflow blob that declares the input receives it; older ones refuse unknown inputs.
        inputs["nested"] = canonical(nested)
    # Shared durable intent/discovery, without waiting for jobs or automatically rerunning failures.
    run = dispatch(github, "release-vm.yml", inputs, state, path, asynchronous=True)
    if run:
        print(f"CI-HOSTED run={run['id']} candidate={identity['candidate_id']}", flush=True)


def hosted_artifact(github, artifact, destination):
    if artifact.get("size_in_bytes", 0) > 128 << 20:
        raise ValueError("hosted artifact exceeds compressed byte limit")
    archive = destination / "artifact.zip"
    github.download(f"actions/artifacts/{artifact['id']}/zip", archive)
    if archive.stat().st_size > 128 << 20:
        raise ValueError("hosted artifact exceeds compressed byte limit")
    total, seen = 0, set()
    with zipfile.ZipFile(archive) as zipped:
        for item in zipped.infolist():
            name = item.filename
            if (name in seen or not re.fullmatch(r"(?:receipt\.json|ci-execution\.json|events\.jsonl|[A-Za-z0-9._-]+\.log|(?:attempts|manifests|runs)/[0-9a-f]+\.json)", name)
                or item.file_size > 20 << 20 or item.external_attr >> 16 & 0o170000 == 0o120000):
                raise ValueError("unsafe hosted artifact member")
            seen.add(name)
            total += item.file_size
            if total > 128 << 20:
                raise ValueError("hosted evidence exceeds total byte limit")
        zipped.extractall(destination)
    archive.unlink()


def hosted_open(directory, output):
    """Hosted checks of a dispatched request that are not yet passed in the local receipt."""
    path = directory / "ci-hosted.json"
    if not path.exists():
        return []
    requested = json.loads(path.read_text())["checks"]
    checks = json.loads((output / "receipt.json").read_text())["checks"]
    return sorted(name for name in a.CI_HOSTED_CHECKS.intersection(requested) if name in checks and checks[name].get("status") != "passed")


def accept_checks(github, directory, identity, slots, only, with_vms, previous, wait_seconds):
    """Run local checks while hosted jobs are still going; only then wait, count the hosted
    results and run the hosted checks that did not pass there."""
    output = directory / "acceptance"
    # Only checks this invocation would run anyway; ordinary acceptance leaves optional VM checks not run.
    hosted = hosted_open(directory, output) if with_vms or only else []
    wanted = None
    if only:
        # The selection also runs required checks, so their hosted results count here too.
        receipt = json.loads((output / "receipt.json").read_text())
        wanted = a.select_checks(receipt["checks"], only)
        wanted |= a.selected_requirements(receipt, wanted)
        hosted = [name for name in hosted if name in wanted]
    control = {"phase": "local", "retry": False, "unknown": False, "lock": threading.Lock()}

    def retry(request):
        with control["lock"]:
            if control["phase"] == "fallback":
                return False, "refused: hosted checks already fall back to local runs; use retry CHECK"
            try:
                accepted, reason = retry_hosted(github, directory, identity)
            except (ValueError, OSError) as error:
                # A rerun may have started: never run its checks locally in this accept.
                control["retry"] = control["unknown"] = True
                return False, f"refused: {error}; this accept keeps open hosted checks pending, so repeat retry-hosted after it exits"
            control["retry"] = control["retry"] or accepted
            return accepted, reason

    a.CONTROL["retry-hosted"] = retry  # Served until the command exits.
    if hosted:
        with a.acceptance_lock(output):
            first = a.run_checks(output, slots, only, False, exclude=hosted, with_vms=with_vms, previous=previous)
            # Only failures of checks this pass selected stop the hosted fallback; unselected
            # or hosted checks may fail in the receipt without blocking a targeted retry.
            checks = json.loads((output / "receipt.json").read_text())["checks"]
            failed = first and any(checks[name].get("status") == "failed" for name in checks
                                   if (wanted is None or name in wanted) and name not in hosted)
        if failed:
            # Hosted jobs may still run: never duplicate them locally. Count those already finished;
            # the rest stay pending for a later accept, and the receipt keeps the local failure.
            print("CI-HOSTED-SKIP all: a local check failed; not waiting for hosted jobs or running them locally", flush=True)
            with a.acceptance_lock(output):
                collect_ci(github, directory, identity)
            return first
        deadline = time.monotonic() + wait_seconds
        while True:
            with a.acceptance_lock(output):
                lost = wait_ci_hosted(github, directory, identity, max(0, math.ceil(deadline - time.monotonic())))
                owned = collect_ci(github, directory, identity)
            with control["lock"]:
                # A retry-hosted request during this wait started a new attempt: wait for it too.
                retried, control["retry"] = control["retry"] and not lost and not a.STOP.is_set(), False
                if retried and time.monotonic() < deadline:
                    continue
                control["phase"] = "fallback"
            if retried:
                # Past the deadline the new attempt still owns its checks: never run them locally too.
                with a.acceptance_lock(output):
                    owned = collect_ci(github, directory, identity)
            break
        # Running hosted jobs keep their checks pending; only the rest fall back to local runs.
        owned = set() if lost else owned.intersection(hosted)
        if control["unknown"]:
            print("CI-HOSTED-RETRY outcome unknown: open hosted checks stay pending; repeat retry-hosted after this accept exits", flush=True)
            owned = set(hosted).intersection(hosted_open(directory, output))
        if owned:
            print("CI-HOSTED pending: " + ", ".join(sorted(owned)), flush=True)
        # Local failures of the first pass are not repeated; the receipt result covers every check.
        only = [name for name in hosted if name not in owned]
        if not only:
            a.print_acceptance_summary(output, json.loads((output / "receipt.json").read_text()))
            return 1
    with a.acceptance_lock(output):
        return a.run_checks(output, slots, only, False, with_vms=with_vms, previous=previous)


DISCOVERY_SECONDS = 600


def discover_chain(github, request):
    """The hosted run of a request, then the nested retries its reschedule jobs dispatched, in
    attempt order. The flag is true when duplicate runs claim the next attempt: that attempt and
    later ones are refused and the chain ends."""
    titles = {}
    for run in github.pages("actions/workflows/release-vm.yml/runs", "workflow_runs"):
        titles.setdefault(run["display_title"], {})[run["id"]] = run
    main = titles.get("Subyard " + request, {})
    if len(main) > 1:
        raise ValueError("ambiguous dispatch identity")
    chain = list(main.values())
    while chain:
        found = titles.get(f"Subyard {request} nested attempt {len(chain)}", {})
        if len(found) > 1:
            print(f"CI-HOSTED-SKIP nested: {len(found)} hosted runs claim nested attempt {len(chain)}", flush=True)
            return chain, True
        if not found:
            break
        chain.append(next(iter(found.values())))
    return chain, False


def chain_alive(github, chain, broken):
    """Whether the hosted chain may still produce results: one of its runs is incomplete (a retry
    can finish before the main run's ordinary checks), or the latest run's reschedule job
    dispatched the next attempt less than DISCOVERY_SECONDS ago."""
    latest = chain[-1]
    if any(run.get("status") != "completed" for run in chain):
        return True
    if broken:
        return False
    jobs = github.pages(f"actions/runs/{latest['id']}/attempts/{latest['run_attempt']}/jobs", "jobs")
    for job in (job for job in jobs if job.get("name") == "reschedule"):
        for step in job.get("steps") or ():
            if step.get("name") == HOSTED_DISPATCH_STEP and step.get("conclusion") == "success":
                finished = datetime.fromisoformat(step.get("completed_at") or job["completed_at"])
                return (datetime.now(timezone.utc) - finished).total_seconds() < DISCOVERY_SECONDS
    return False


def wait_ci_hosted(github, directory, identity, seconds):
    """Wait for the hosted run and its nested retries; True when the request was given up and
    hosted checks fall back locally."""
    path = directory / "ci-hosted.json"
    if not path.exists() or seconds == 0:
        return
    state = json.loads(path.read_text())
    if state.get("identity_sha256") != identity_hash(identity):
        raise ValueError("retained hosted request candidate changed")
    started = time.monotonic()
    deadline, last_report = started + seconds, 0
    while not a.STOP.is_set():
        try:
            chain, broken = discover_chain(github, state["request"])
            if chain and (chain[0].get("head_sha") != identity["commit"] or not chain_alive(github, chain, broken)):
                return
        except (ValueError, OSError, KeyError, TypeError) as error:
            print(f"CI-HOSTED-SKIP all: {error}", flush=True)
            return True
        # A lost or refused dispatch never produces a run; do not hold acceptance for the whole wait.
        if not chain and time.monotonic() - started >= DISCOVERY_SECONDS:
            print(f"CI-HOSTED-SKIP all: request {state['request']} has no hosted run after {DISCOVERY_SECONDS}s", flush=True)
            return True
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            return
        if time.monotonic() - last_report >= 60:
            status = f"{chain[-1].get('status')} nested_attempt={len(chain) - 1}" if chain else "not-discovered"
            print(f"WAIT CI-HOSTED request={state['request']} status={status} remaining={int(remaining)}s", flush=True)
            last_report = time.monotonic()
        a.STOP.wait(min(20, remaining))


# Groups: nested copy, then the run attempt of names that carry it.
HOSTED_ARTIFACT = re.compile(r"ci-hosted-(?:copy([0-9]+)-)?[0-9]+(?:-([0-9]+))?")


def collect_ci(github, directory, identity):
    """Bounded read of finished successful jobs of every attempt of the hosted run and its nested
    retries; every refusal leaves local work open. Returns the checks whose hosted jobs are still
    running or not yet discovered, and the nested checks a live retry chain still owns."""
    output, state_path = directory / "acceptance", directory / "ci-hosted.json"
    if not state_path.exists():
        return set()
    state = json.loads(state_path.read_text())
    if state.get("identity_sha256") != identity_hash(identity):
        raise ValueError("retained hosted request candidate changed")
    nested = set(state.get("nested", ()))
    # Results are keyed by (position in the chain, run attempt), newest last.
    owned, succeeded, failed, decided = set(), {}, set(), set()
    limit = len(a.CI_HOSTED_CHECKS) + (HOSTED_NESTED_COPIES - 1) * len(nested) + 1
    chain = []
    try:
        chain, broken = discover_chain(github, state["request"])
        artifacts = []
        for index, run in enumerate(chain):
            run_id, latest = run["id"], run["run_attempt"]
            # A rerun lists every job again; a job carried over from an earlier attempt keeps that
            # attempt's artifact, so walk attempts newest first and bind each artifact to its own attempt.
            for attempt in range(latest, 0, -1):
                jobs = github.pages(f"actions/runs/{run_id}/attempts/{attempt}/jobs", "jobs")
                if len(jobs) > limit:
                    raise ValueError("hosted job or artifact inventory exceeds reviewed matrix limit")
                if index == 0 and attempt == latest and run.get("status") != "completed":
                    owned = set(state["checks"]) - nested - {job.get("name") for job in jobs if job.get("status") == "completed"}
                # Nested copies of a run attempt count only once the whole attempt completed.
                finished = attempt < latest or run.get("status") == "completed"
                for job in jobs:
                    name, copy_number = hosted_job_check(job)
                    if (copy_number is None) == (name in nested):
                        continue
                    if copy_number is not None:
                        # A copy that ran on Intel and failed fails its attempt.
                        if not finished or not hosted_copy_ran(job):
                            continue
                        decided.add((name, index, attempt))
                        if job.get("conclusion") != "success":
                            failed.add((name, index, attempt))
                    if job.get("status") == "completed" and job.get("conclusion") == "success":
                        succeeded.setdefault(name, {}).setdefault((index, attempt), []).append(job)
            found = [{**item, "run": run_id, "index": index, "latest": latest}
                     for item in github.pages(f"actions/runs/{run_id}/artifacts", "artifacts")
                     if HOSTED_ARTIFACT.fullmatch(item["name"]) and not item.get("expired")]
            if len(found) > latest * limit:
                raise ValueError("hosted job or artifact inventory exceeds reviewed matrix limit")
            artifacts += found
        if chain and nested and chain_alive(github, chain, broken):
            owned |= nested - {item[0] for item in decided}
    except (ValueError, OSError, KeyError, TypeError) as error:
        for name in state["checks"]:
            print(f"CI-HOSTED-SKIP {name}: {error}", flush=True)
        return set()
    if not chain:
        for name in state["checks"]:
            print(f"CI-HOSTED-SKIP {name}: dispatch not discovered", flush=True)
        return set(state["checks"])
    root, receipt = a.load_bound(output)
    commands = a.commands(root, identity["version"], receipt["profiles"])
    tiers = a.receipt_tiers(root, receipt)
    declared_nested = a.hosted_nested_checks(root, receipt["profiles"]) if nested else set()
    unavailable_artifacts = set()
    for name in state["checks"]:
        if a.STOP.is_set():
            return owned
        if name not in a.CI_HOSTED_CHECKS or name not in commands:
            print(f"CI-HOSTED-SKIP {name}: unknown check", flush=True)
            continue
        if not a.transfer_target_open(name, receipt["checks"][name]):
            continue
        try:
            candidates = succeeded.get(name, {})
            if not candidates:
                raise ValueError("job missing, running or unsuccessful")
            # Reviewed workflow uploads exactly one selection per artifact. Inspect each bounded
            # artifact once per collection, without accepting any source tree or candidate bundle.
            found = []
            for artifact in artifacts:
                if artifact["id"] in unavailable_artifacts:
                    continue
                cached = directory / "ci-hosted-downloads" / f"{artifact['run']}-{artifact['latest']}-{artifact['id']}"
                try:
                    if not cached.exists():
                        cached.parent.mkdir(mode=0o700, exist_ok=True)
                        with tempfile.TemporaryDirectory(dir=cached.parent) as temporary:
                            staging = Path(temporary) / "evidence"
                            staging.mkdir()
                            hosted_artifact(github, artifact, staging)
                            staging.rename(cached)
                    execution = json.loads((cached / "ci-execution.json").read_text())
                    if not isinstance(execution, dict) or not isinstance(execution.get("check"), str):
                        raise ValueError("hosted artifact check identity missing")
                except (ValueError, KeyError, TypeError, OSError, zipfile.BadZipFile) as error:
                    unavailable_artifacts.add(artifact["id"])
                    print(f"CI-HOSTED-ARTIFACT-SKIP artifact={artifact['id']}: {error}", flush=True)
                    continue
                # Failed siblings may upload only their execution header. Associate the
                # artifact before reading any check evidence; matching evidence still fails closed.
                if execution["check"] != name:
                    continue
                copy_number, suffix = HOSTED_ARTIFACT.fullmatch(artifact["name"]).groups()
                attempt, key = execution.get("run_attempt"), None
                if type(attempt) is int:
                    key = (artifact["index"], attempt)
                if (key not in candidates or suffix not in (None, str(attempt))
                    or (copy_number is None) == (name in nested)):
                    continue
                if execution != {"run_id": artifact["run"], "run_attempt": attempt, "head_sha": identity["commit"], "check": name}:
                    raise ValueError("hosted artifact belongs to another run or attempt")
                incoming = json.loads((cached / "receipt.json").read_text())
                selected = [json.loads(path.read_text()) for path in cached.glob("runs/*.json")]
                if (not isinstance(incoming, dict) or len(selected) != 1
                    or not isinstance(selected[0], dict) or selected[0].get("selected") != [name]):
                    raise ValueError("matching hosted artifact selection is incomplete")
                found.append((key, copy_number and int(copy_number), artifact["run"], cached, incoming, selected[0]))
            newest = [item for item in found if item[0] == max(entry[0] for entry in found)]
            if newest and (name, *newest[0][0]) in failed:
                raise ValueError("a copy of the nested check failed on a supported runner in the same attempt")
            if newest and newest[0][1] is not None:
                # Nested copies: the lowest passing copy counts; another passing copy only repeats it.
                newest = [item for item in newest if item[1] == min(entry[1] for entry in newest)]
                jobs = [job for job in candidates[newest[0][0]] if hosted_job_check(job)[1] == newest[0][1]]
            else:
                jobs = candidates[newest[0][0]] if newest else []
            if len(newest) != 1 or len(jobs) != 1:
                raise ValueError("exact hosted selection artifact unavailable or ambiguous")
            (_, attempt), _, run_id, cached, incoming, selected = newest[0]
            job = jobs[0]
            policy = workflow_file_blob(github, ".github/workflows/release-vm.yml", identity["commit"])
            metadata = {"run_id": run_id, "run_attempt": attempt, "job_id": job["id"], "policy": policy,
                        "head_sha": identity["commit"], "candidate_sha256": identity_hash(identity)}
            hosted_run_job(github, identity, name, metadata, declared_nested)
            checks = incoming.get("checks")
            if not isinstance(checks, dict) or not isinstance(checks.get(name), dict):
                raise ValueError("matching hosted artifact check result is malformed")
            result = copy.deepcopy(checks[name])
            if (incoming.get("preparation") != identity or any(incoming.get(key) != receipt.get(key) for key in
                ("version", "source_fingerprint", "runtime_file", "runtime_sha256", "release_files"))
                or selected.get("state") != "finished" or selected.get("capture_status") != "recorded"
                or selected.get("selected_status") != "passed" or selected.get("receipt_sha256") != a.digest(cached / "receipt.json")):
                raise ValueError("foreign candidate or incomplete hosted selection")
            record, manifest = a.original_attempt(cached, incoming, name, result)
            a.validate_attempt(record, manifest, name, a.command_identity(commands[name], root), result.get("log_sha256"))
            result.update(execution="ci-hosted", ci_hosted=metadata)
            a.validate_hosted_binding(name, result, a.transfer_candidate(receipt), manifest)
            counts, reason, environments = a.pass_counts(cached, name, result, tier=tiers.get(name))
            if not counts:
                raise ValueError("hosted evidence is not a complete PASS: " + reason)
            result["environments"] = environments
            # Persist the immutable original evidence before publishing the result reference.
            for relative in ("attempts/" + record["id"] + ".json", "manifests/" + record["manifest_sha256"] + ".json"):
                target = output / relative
                if target.exists() and target.read_bytes() != (cached / relative).read_bytes():
                    raise ValueError("conflicting hosted immutable evidence")
                if not target.exists():
                    a.immutable_json(target, json.loads((cached / relative).read_text()))
            log = "ci-hosted-" + record["id"] + ".log"
            shutil.copyfile(cached / result["log"], output / log)
            result["log"] = log
            receipt["checks"][name] = result
            a.save(output, receipt)
            a.event(output, "ci-hosted-counted", check=name, **metadata)
            print(f"CI-HOSTED {name} run={run_id} job={job['id']}", flush=True)
        except (ValueError, KeyError, TypeError, OSError, zipfile.BadZipFile) as error:
            print(f"CI-HOSTED-SKIP {name}: {error}", flush=True)
    return owned


def retry_hosted(github, directory, identity):
    """Rerun the failed jobs of this candidate's hosted run; GitHub keeps the only retry state."""
    path = directory / "ci-hosted.json"
    if not path.exists():
        return False, "refused: no hosted request for this candidate"
    state = json.loads(path.read_text())
    if state.get("identity_sha256") != identity_hash(identity):
        raise ValueError("retained hosted request candidate changed")
    run = discover(github, "release-vm.yml", state["request"])
    if not run:
        return False, "refused: hosted run not discovered"
    if run.get("event") != "workflow_dispatch":
        return False, "refused: hosted run was not triggered by workflow_dispatch"
    attempt = run["run_attempt"]
    if run["status"] != "completed":
        return True, f"CI-HOSTED attempt={attempt} running"
    if run["conclusion"] == "success":
        return False, "refused: hosted run passed; nothing to retry"
    checks = json.loads((directory / "acceptance/receipt.json").read_text())["checks"]
    jobs = [job for job in github.pages(f"actions/runs/{run['id']}/attempts/{attempt}/jobs", "jobs")
            if job.get("conclusion") in ("failure", "cancelled", "timed_out")]
    # GitHub reruns a failed nested copy on any runner CPU and a rerun attempt never reschedules:
    # its result counts only from Intel once the new attempt completed, otherwise it falls back locally.
    copies = sorted({name for name, copy_number in map(hosted_job_check, jobs) if copy_number is not None
                     and name in state.get("nested", ()) and name in checks and a.transfer_target_open(name, checks[name])})
    failed = sorted(job["name"] for job in jobs if job.get("name") in state["checks"]
                    and job["name"] in checks and a.transfer_target_open(job["name"], checks[job["name"]]))
    note = ("; nested copies " + ",".join(copies) + " rerun on any CPU, a result counts only from Intel, "
            "otherwise they fall back to local runs") if copies else ""
    failed = sorted([*failed, *copies])
    if not failed:
        return False, "refused: no failed hosted job of a check still open here; use retry CHECK"
    github.api(f"actions/runs/{run['id']}/rerun-failed-jobs", "POST")
    deadline = time.monotonic() + 120
    while time.monotonic() < deadline:
        if github.api(f"actions/runs/{run['id']}")["run_attempt"] > attempt:
            return True, f"CI-HOSTED-RETRY run={run['id']} attempt={attempt + 1} checks={','.join(failed)}{note}"
        time.sleep(2)
    raise ValueError("rerun outcome unknown; repeat retry-hosted to discover the new attempt")


def earlier_candidates(state_dir, directory, identity):
    """Other local candidates of the same repository and version, newest attempt first."""
    found = []
    for path in state_dir.iterdir():
        try:
            parts = candidate_parts(path.name)
            other = json.loads((path / "identity.json").read_text())
        except (ValueError, OSError):
            continue
        if (path != directory and (path / "acceptance/receipt.json").is_file() and other.get("version") == identity["version"]
            and same_repository(other.get("repository", ""), identity["repository"])):
            found.append((parts, path / "acceptance"))
    return [path for _, path in sorted(found, reverse=True)]


def release_scope(version, commit):
    """Return the previous release tag merged into commit and the migration paths changed since it.

    The tag or its diff may be unavailable locally; that returns (None, None), never an empty change list."""
    target = tuple(int(part) for part in version.split("."))
    try:
        tags = subprocess.check_output(["git", "tag", "--list", "v[0-9]*", "--merged", commit], cwd=ROOT, text=True,
                                       stderr=subprocess.DEVNULL).split()
        released = sorted((tuple(int(part) for part in tag[1:].split(".")), tag) for tag in tags
                          if re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+", tag) and tuple(int(part) for part in tag[1:].split(".")) < target)
        if not released:
            return None, None
        baseline = released[-1][1]
        paths = subprocess.check_output(["git", "diff", "--name-only", "-z", baseline, commit], cwd=ROOT,
                                        stderr=subprocess.DEVNULL).decode().split("\0")
    except (subprocess.CalledProcessError, OSError):
        return None, None
    return baseline, a.migration_paths(path for path in paths if path)


def release_level(requested, reason, scope, recorded=None):
    """Decide the release level; ordinary needs a known scope without migration or update-contract changes.

    A previously recorded change list keeps applying when the scope is no longer known locally."""
    baseline, changed = scope
    if changed is None and recorded and recorded.get("migration_changes"):
        baseline, changed = recorded["baseline"], recorded["migration_changes"]
    refusals = []
    if reason is not None and (not reason.strip() or len(reason) > 500 or any(ord(c) < 32 for c in reason)):
        refusals.append("release level reason must be one line of at most 500 characters")
    listed = None if not changed else ", ".join(changed[:10]) + (f" and {len(changed) - 10} more" if len(changed) > 10 else "")
    if requested == "ordinary":
        if changed:
            refusals.append(f"full release required: migration or update-contract changes since {baseline}: {listed}; "
                            "rerun accept with --level full")
        elif changed is None and reason is None:
            refusals.append("cannot determine migration changes since the previous release from local tags; "
                            "use --level full, or --level-reason to record why an ordinary release is safe")
        reason = reason or f"no migration or update-contract changes since {baseline}"
    elif reason is None:
        if not changed:
            refusals.append("a full release without migration changes requires --level-reason")
        reason = f"migration or update-contract changes since {baseline}: {listed}"
    if refusals:
        raise ValueError("; ".join(refusals))
    return {"level": requested, "reason": reason, "baseline": baseline, "migration_changes": changed}


def published_upgrade_baseline_refusals(version, commit):
    """Pin the highest earlier stable release across all local branches."""
    target = tuple(int(part) for part in version.split("."))
    try:
        tags = subprocess.check_output(["git", "tag", "--list", "v[0-9]*"], cwd=ROOT, text=True,
                                       stderr=subprocess.DEVNULL).split()
        released = sorted((tuple(map(int, tag[1:].split("."))), tag) for tag in tags
                          if re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+", tag)
                          and tuple(map(int, tag[1:].split("."))) < target)
        baseline = released[-1][1] if released else None
    except (subprocess.CalledProcessError, OSError):
        baseline = None
    if baseline is None:
        return ["cannot determine the previous published release from local tags; fetch release tags before preparing a release"]
    path = "dev/e2e/published-upgrade-baselines.tsv"
    try:
        payload = subprocess.check_output(["git", "show", f"{commit}:{path}"], cwd=ROOT, text=True,
                                          stderr=subprocess.DEVNULL)
        pins = {fields[0] for line in payload.splitlines()
                if len(fields := line.split("\t")) == 3
                or (len(fields) == 4 and fields[3] in ("direct", "anchor", "hop"))}
    except (subprocess.CalledProcessError, OSError):
        return [f"cannot read {path} at the candidate commit"]
    if baseline[1:] not in pins:
        return [f"published release {baseline} is missing from direct baselines in dev/e2e/published-upgrade-baselines.tsv; pin its verified release assets before preparing a release"]
    return []


def record_release_level(output, level):
    with a.acceptance_lock(output):
        _, receipt = a.load_bound(output)
        if receipt.get("release_level") != level:
            receipt["release_level"] = level
            a.save(output, receipt)


def ensure_acceptance(directory, identity, prepared):
    """Create the candidate's acceptance output once; it imports only prepared assets and runs no check."""
    output = directory / "acceptance"
    if not output.exists():
        with tempfile.TemporaryDirectory(prefix=".acceptance-", dir=directory) as temporary:
            staging = Path(temporary) / "acceptance"
            a.prepare(staging, identity["version"], prepared)
            staging.rename(output)
    return output


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--state-dir", type=Path, default=ROOT / ".build/release-publication")
    parser.add_argument("--repository", default=REPOSITORY)
    sub = parser.add_subparsers(dest="action", required=True)
    preflight = sub.add_parser("preflight", help="diagnose publication transport from a frozen local collector; never accept or publish")
    preflight.add_argument("--output", type=Path, required=True, help="frozen local collector directory; checks may be pending")
    preflight.add_argument("--manifest", type=Path, action="append", default=[], help="additional real planned DIRECT v1 manifest; repeat as needed")
    prepare = sub.add_parser("prepare", help="dispatch all preparation gates on a pinned commit; create no stable tag")
    prepare.add_argument("--version", required=True)
    prepare.add_argument("--commit", required=True)
    prepare.add_argument("--workflow-ref", help="dispatch branch at the candidate commit: the release/X.Y.Z-SHORT12 branch, on which hosted nested retries run; without it the default branch is tried first")
    retry = sub.add_parser("retry", help="rerun one failed check; a running accept queues it beside its other lanes")
    retry.add_argument("--candidate", required=True)
    a.add_slot_arguments(retry)
    retry.add_argument("check")
    retry.set_defaults(ci_wait_seconds=21600, with_vms=False, level=None, level_reason=None)
    hosted = sub.add_parser("retry-hosted", help="rerun failed jobs of the candidate's hosted run; accept waits for the new attempt")
    hosted.add_argument("--candidate", required=True)
    for action in ("accept", "publish"):
        command = sub.add_parser(action)
        command.add_argument("--candidate", required=True)
        if action == "accept":
            a.add_slot_arguments(command)
            command.add_argument("--ci-wait-seconds", type=int, default=21600,
                                 help="bounded hosted-check wait (default six hours); 0 collects finished jobs immediately")
            command.add_argument("--with-vms", action="store_true", help="also run optional VM smoke and profile checks")
            command.add_argument("--only", action="append", default=[], help="run one exact check or check family; repeat as needed")
            command.add_argument("--level", choices=("ordinary", "full"),
                                 help="release level; default: the recorded level, else ordinary; full runs every VM check")
            command.add_argument("--level-reason", help="public one-line reason recorded with the release level")
        else:
            command.add_argument("--workflow-ref", help="dispatch branch at the candidate commit: the release/X.Y.Z-SHORT12 branch it was prepared from; without it the default branch is tried first")
            command.add_argument("--operator-acceptance", type=Path, action="append", default=[],
                                 help="explicit exact-candidate profile failure declaration; repeat for each authorized check")
            command.add_argument("--defer-profile", action="append", default=[], metavar="CHECK",
                                 help="explicitly defer one exact unrun live profile check; repeat for each authorized check")
            command.add_argument("--deferral-reason", help="public reason for the named profile deferrals")
            command.add_argument("--deferral-authorization-reference", help="public reference to the profile deferral authorization")
    export = sub.add_parser("export-ci", help="internal CI asset freezing entrypoint")
    for name in ("version", "commit", "candidate"):
        export.add_argument("--" + name, required=True)
    export.add_argument("--output", type=Path, required=True)
    remote = sub.add_parser("publish-ci", help="internal serialized workflow publication entrypoint")
    remote.add_argument("--prepared", type=Path, required=True)
    remote.add_argument("--attestation", type=Path, required=True)
    args = parser.parse_args()
    if args.action not in ("export-ci", "publish-ci"):
        broker_repository_guard(args.repository, sys.argv[1:])
    def interrupted(signum, frame):
        raise KeyboardInterrupt
    signal.signal(signal.SIGTERM, interrupted)
    github = GitHub(args.repository)
    if args.action == "preflight":
        print(canonical(publication_preflight(args.output.resolve(), args.manifest, github)))
        return 0
    if args.action == "export-ci":
        export_candidate(args.output.resolve(), args.version, args.commit, args.candidate, args.repository)
        return 0
    if args.action == "publish-ci":
        # Mutation entrypoint belongs only to the single native concurrency workflow.
        if os.environ.get("GITHUB_ACTIONS") != "true" or os.environ.get("GITHUB_WORKFLOW") != "Release publication":
            raise ValueError("publication must run in the serialized Release publication workflow")
        actual = publish_remote(github, args.prepared.resolve(), read_attestation(args.attestation), ROOT)
        print("PUBLISHED " + actual["html_url"])
        return 0
    state_dir = args.state_dir.resolve()
    if state_dir == ROOT or (ROOT in state_dir.parents and ROOT / ".build" not in state_dir.parents):
        raise ValueError("state directory must be under .build or outside the source checkout")
    state_dir.mkdir(parents=True, exist_ok=True)
    state_dir.chmod(0o700)
    if args.action == "prepare":
        if not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+", args.version) or not re.fullmatch(r"[0-9a-f]{40}", args.commit):
            raise ValueError("stable X.Y.Z and full lowercase 40-character commit SHA required")
        baseline_refusals = published_upgrade_baseline_refusals(args.version, args.commit)
        requests = state_dir / "requests"
        requests.mkdir(exist_ok=True)
        path = requests / (args.version + "-" + args.commit + ".json")
        with a.acceptance_lock(requests):
            if path.exists():
                state = json.loads(path.read_text())
                refusals = [] if same_repository(state["repository"], args.repository) else ["request repository mismatch"]
                refuse(refusals + retained_workflow_ref(state, args.workflow_ref) + baseline_refusals)
                if not state.get("dispatch_started"):
                    workflow_ref, refusals = select_workflow_ref(github, args.version, args.commit,
                                                                 args.workflow_ref or state["workflow_ref"])
                    refuse(refusals)
                    state["workflow_ref"] = workflow_ref
            else:
                workflow_ref, refusals = select_workflow_ref(github, args.version, args.commit, args.workflow_ref)
                refuse(refusals + stable_tag_refusals(github, args.version, args.commit) + baseline_refusals)
                state = {"request": str(uuid.uuid4()), "version": args.version, "commit": args.commit,
                         "repository": args.repository, "workflow_ref": workflow_ref}
            write_json(path, state)
            run = dispatch(github, "release.yml", {"version": args.version, "commit": args.commit}, state, path)
            state.setdefault("next_action_at", utc_now())
            write_json(path, state)
            candidate = f"r{run['id']}-a{run['run_attempt']}"
            directory = state_dir / candidate
            directory.mkdir(exist_ok=True)
            prepared = directory / "prepared"
            if not prepared.exists():
                with tempfile.TemporaryDirectory(prefix=".download-", dir=directory) as temporary:
                    staging = Path(temporary) / "prepared"
                    identity = fetch(github, candidate, staging)
                    if identity["version"] != args.version or identity["commit"] != args.commit:
                        raise ValueError("preparation inputs mismatch")
                    staging.rename(prepared)
            identity = checked_identity(prepared)
            if (identity["candidate_id"] != candidate or not same_repository(identity["repository"], github.repository)
                or identity["version"] != args.version or identity["commit"] != args.commit):
                raise ValueError("local preparation state mismatch")
            write_json(directory / "identity.json", identity)
            with a.acceptance_lock(directory):
                ensure_acceptance(directory, identity, prepared)
                start_ci_hosted(github, directory, identity, state["workflow_ref"])
            print("CANDIDATE " + candidate + " " + str(directory))
            return 0
    candidate_parts(args.candidate)
    directory = state_dir / args.candidate
    if args.action in ("retry", "retry-hosted"):
        # A running accept owns the candidate: hand it the request instead of waiting for its lock.
        reply = a.control_request(directory / "acceptance", {"action": "retry", "check": args.check}
                                  if args.action == "retry" else {"action": "retry-hosted"})
        if reply is not None:
            print(reply["reason"], flush=True)
            return 0 if reply["accepted"] else 1
    directory.mkdir(exist_ok=True)
    directory.chmod(0o700)
    # accept serves retry and retry-hosted requests for the whole command.
    with a.acceptance_lock(directory), (a.control(directory / "acceptance") if args.action in ("accept", "retry") else nullcontext()):
        prepared = directory / "prepared"
        if not prepared.exists():
            with tempfile.TemporaryDirectory(prefix=".download-", dir=directory) as temporary:
                staging = Path(temporary) / "prepared"
                fetch(github, args.candidate, staging)
                staging.rename(prepared)
        identity = checked_identity(prepared)
        if identity["candidate_id"] != args.candidate or not same_repository(identity["repository"], github.repository):
            raise ValueError("local state belongs to another candidate/repository")
        write_json(directory / "identity.json", identity)
        output = directory / "acceptance"
        if args.action == "retry-hosted":
            accepted, reason = retry_hosted(github, directory, identity)
            print(reason, flush=True)
            return 0 if accepted else 1
        if args.action in ("accept", "retry"):
            for signum in (signal.SIGINT, signal.SIGTERM):
                signal.signal(signum, lambda signum, frame: a.STOP.set())
            ensure_acceptance(directory, identity, prepared)
            if args.action == "retry":
                args.only = [args.check]
            if not 0 <= args.ci_wait_seconds <= 86400:
                raise ValueError("--ci-wait-seconds must be from 0 to 86400")
            with a.acceptance_lock(output):
                collect_ci(github, directory, identity)
            recorded = json.loads((output / "receipt.json").read_text()).get("release_level", {})
            requested = args.level or recorded.get("level", "ordinary")
            level = (recorded if args.level is None and args.level_reason is None and recorded
                     else release_level(requested, args.level_reason, release_scope(identity["version"], identity["commit"]), recorded))
            record_release_level(output, level)
            print(f"RELEASE_LEVEL {level['level']} reason={level['reason']}", flush=True)
            previous = earlier_candidates(state_dir, directory, identity)
            a.reuse_isolated_tests(output, previous)
            result = accept_checks(github, directory, identity, a.selected_slots(args), args.only,
                                   args.with_vms or level["level"] == "full" or a.tiered_catalog(output / "source"), previous, args.ci_wait_seconds)
            if result == 0:
                write_json(directory / "attestation.json", attestation(output, identity))
            return result
        with a.acceptance_lock(output, shared=True):
            level = json.loads((output / "receipt.json").read_text()).get("release_level")
            if not level and a.source_declares(output / "source", "dev/release-publication.py", "release_level"):
                raise ValueError("release level is not recorded; run accept for this candidate first")
            document = attestation(output, identity, [path.resolve() for path in args.operator_acceptance], args.defer_profile,
                                   args.deferral_reason, args.deferral_authorization_reference)
            validate_attestation(document, identity, output / "source")
        if level:
            print(f"PUBLICATION release_level={level['level']} reason={level['reason']}", flush=True)
        report_unrun_checks(document, output / "source")
        report_inherited_checks(document)
        report_ci_checks(document)
        deferred = [name for name, item in document["external_obligations"].items() if "deferral" in item]
        if deferred:
            print("PUBLICATION external_deferred=" + ",".join(deferred) + " execution=not-run", flush=True)
        path = directory / "publication.json"
        if path.exists():
            state = json.loads(path.read_text())
            document = resumed_attestation(state, document)
            refuse((["publication attestation changed; preserve original unfinished state"]
                    if state["attestation_sha256"] != identity_hash(document) else [])
                   + retained_workflow_ref(state, args.workflow_ref))
            if not state.get("dispatch_started"):
                workflow_ref, refusals = select_workflow_ref(github, identity["version"], identity["commit"],
                                                             args.workflow_ref or state["workflow_ref"])
                refuse(refusals)
                state["workflow_ref"] = workflow_ref
        else:
            workflow_ref, refusals = select_workflow_ref(github, identity["version"], identity["commit"], args.workflow_ref)
            refuse(refusals)
            state = {"request": str(uuid.uuid4()), "workflow_ref": workflow_ref, "attestation_sha256": identity_hash(document)}
        write_json(directory / "attestation.json", document)
        write_json(path, state)
        encoded = encode_attestation(document, github, state["request"])
        run = dispatch(github, "release-publish.yml", {"candidate": args.candidate, "attestation": encoded}, state, path)
        state.setdefault("next_action_at", utc_now())
        write_json(path, state)
        # A failed/cancelled run can be rerun natively; no second publication request is needed.
        release = github.api("releases/tags/v" + identity["version"])
        marker = "Subyard candidate " + args.candidate + " identity " + identity_hash(identity)
        if (release.get("draft") or release.get("immutable") is not True or release.get("body", "").strip() != marker):
            raise ValueError("actual immutable publication not confirmed")
        verify_owned_ref(github, "v" + identity["version"], marker, identity["commit"])
        verify_release_assets(github, release["id"], identity["release_files"])
        state.update({"status": "published", "release_id": release["id"], "run_id": run["id"]})
        write_json(path, state)
        print("PUBLISHED " + release["html_url"])
        return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except KeyboardInterrupt:
        print("release: interrupted; retained durable state permits retry", file=sys.stderr)
        sys.exit(130)
    except (ValueError, KeyError, TypeError, AttributeError, OSError, subprocess.SubprocessError) as error:
        message = str(error) if isinstance(error, (ValueError, KeyError)) else type(error).__name__
        print("release: " + message, file=sys.stderr)
        sys.exit(2)
