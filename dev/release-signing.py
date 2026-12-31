#!/usr/bin/env python3
"""Verify a prepared release candidate on GitHub, sign its files with the release key and create its tag.

The sign job runs this file with both keys after the owner's approval, so it uses only the standard
library, gh, openssl, git and ssh and runs no other repository code. dev/release-publication.py imports the
shared parts."""
import argparse
import base64
import hashlib
import json
import os
from pathlib import Path
import re
import shlex
import subprocess
import sys
import tempfile
import time
import zipfile

ROOT = Path(__file__).resolve().parent.parent
REPOSITORY = os.environ.get("GITHUB_REPOSITORY", "Subyard/Subyard")
# The public keys that yard update accepts; the first one signs releases.
RELEASE_KEYS = "internal/adapters/releaseruntime/release-keys.pem"
ED25519_SPKI_PREFIX = bytes.fromhex("302a300506032b6570032100")
PREPARATION_JOBS = frozenset({"validate", "host-free-verify", "native-engine-arm64", "prepare"})
PARALLEL_PREPARATION_JOBS = PREPARATION_JOBS | {
    "host-free-go", "host-free-shell-1", "host-free-shell-2", "host-free-shell-3", "host-free-profiles"}
# https://docs.github.com/en/authentication/keeping-your-account-and-data-secure/githubs-ssh-key-fingerprints
GITHUB_HOST_KEY = "github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"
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
    # host-free-verify also runs every profile preflight within 90 minutes; preparation jobs are unchanged.
    "79380f0e9a349c5581363a98565fa65271cdbf19": PREPARATION_JOBS,
    # host-free-verify succeeds only after the parallel parts that run its commands, and they build the
    # test engine above the 0.36.0 update anchor.
    "8e8776a7af6b893f36b92467c33b8cebfe087ac7": PARALLEL_PREPARATION_JOBS,
}


def canonical(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":"))


def digest(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def identity_hash(identity):
    return hashlib.sha256(canonical(identity).encode()).hexdigest()


def release_marker(identity):
    """The message of the stable tag and of the release, which names the candidate that owns them."""
    return "Subyard candidate " + identity["candidate_id"] + " identity " + identity_hash(identity)


def same_repository(left, right):
    return (all(isinstance(value, str) and re.fullmatch(r"[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+", value)
                for value in (left, right)) and left.lower() == right.lower())


# The Subyard GitHub broker marks every `subyard-github run` child with this
# context and exports GH_REPO only when it selected a repository. Its token is
# scoped to that repository's App installation, which the checkout origin or
# working directory can make differ from the release repository.
BROKER_RUN_CONTEXT = "SUBYARD_GITHUB_RUN_CONTEXT_V1"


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
    """Return the identity of a downloaded preparation whose files have the hashes it states."""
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
    if (not isinstance(identity["release_files"], dict)
        or any(path.is_symlink() or not path.is_file() for path in assets.iterdir())
        or {path.name: digest(path) for path in assets.iterdir()} != identity["release_files"]
        or digest(prepared / "source.tar.gz") != identity["source_archive_sha256"]):
        raise ValueError("prepared inventory or hashes mismatch")
    for name in identity["release_files"]:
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


def require_prepared_commit(run, identity):
    """The run's own revision decides what was built; the identity file only states it."""
    if run["head_sha"] != identity["commit"]:
        raise ValueError("the preparation run built commit " + run["head_sha"] + ", not " + identity["commit"])


def fetch(github, candidate, destination):
    run = verify_run(github, candidate)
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
    require_prepared_commit(run, identity)
    return identity


def release_keys(text):
    """Return the DER public keys of a key list, the working key first."""
    keys = [base64.b64decode("".join(body.split())) for body in
            re.findall(r"-----BEGIN PUBLIC KEY-----(.*?)-----END PUBLIC KEY-----", text, re.DOTALL)]
    if not keys or any(len(key) != 44 or not key.startswith(ED25519_SPKI_PREFIX) for key in keys):
        raise ValueError(RELEASE_KEYS + " has no valid list of Ed25519 public keys")
    return keys


def write_release_description(prepared, identity):
    """Write the statement that a release signature covers; the same candidate always gives the same bytes."""
    path = prepared / f"subyard-{identity['version']}.release.json"
    path.write_text(json.dumps({"kind": "subyard-release-v1", "repository": identity["repository"],
                                "version": identity["version"], "commit": identity["commit"],
                                "candidate": identity["candidate_id"], "files": identity["release_files"]},
                               indent=2, sort_keys=True) + "\n")
    return path


def verify_release_signature(description, signature, key):
    with tempfile.TemporaryDirectory(prefix="subyard-release-key-") as temporary:
        public = Path(temporary) / "key.der"
        public.write_bytes(key)
        verified = subprocess.run(["openssl", "pkeyutl", "-verify", "-pubin", "-keyform", "DER", "-inkey", str(public),
                                   "-rawin", "-in", str(description), "-sigfile", str(signature)],
                                  stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    return verified.returncode == 0


def verify_owned_ref(github, tag, marker, commit, ref=None):
    ref = ref if ref is not None else github.api("git/ref/tags/" + tag)
    if ref["object"]["type"] != "tag":
        raise ValueError("stable tag is occupied by foreign/legacy state")
    obj = github.api("git/tags/" + ref["object"]["sha"])
    if (obj["message"].strip() != marker or obj["object"].get("type") != "commit"
        or obj["object"].get("sha") != commit):
        raise ValueError("stable tag belongs to another candidate")
    return ref


def write_private_key(path, text):
    with os.fdopen(os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), "w") as stream:
        stream.write(text.strip() + "\n")


def sign_release(directory, identity, key, signing_key):
    """Write the release description and its signature; signing_key must belong to the public key."""
    description = write_release_description(directory, identity)
    signature = Path(str(description) + ".sig")
    with tempfile.TemporaryDirectory(prefix="subyard-release-key-") as temporary:
        private = Path(temporary) / "key.pem"
        write_private_key(private, signing_key)
        # openssl may quote its input in an error, so its output is dropped.
        signed = subprocess.run(["openssl", "pkeyutl", "-sign", "-inkey", str(private), "-rawin", "-in", str(description),
                                 "-out", str(signature)], stdin=subprocess.DEVNULL,
                                stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    if signed.returncode or not verify_release_signature(description, signature, key):
        raise ValueError("the secret RELEASE_SIGNING_KEY does not belong to the working key, the first one in "
                         + RELEASE_KEYS + "; nothing was changed on GitHub")


def push_release_tag(github, identity, tag_key):
    """Create the annotated stable tag with the deploy key; a repeated run finds its own tag."""
    tag, marker = "v" + identity["version"], release_marker(identity)
    ref = github.api("git/ref/tags/" + tag, missing=True)
    if ref is not None:
        verify_owned_ref(github, tag, marker, identity["commit"], ref)
        return
    tagger = "github-actions[bot] <41898282+github-actions[bot]@users.noreply.github.com>"
    # User and system settings could send the push elsewhere (url.*.insteadOf).
    environment = {**os.environ, "GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1"}
    made = subprocess.run(["git", "mktag"], cwd=ROOT, env=environment, text=True, check=True, stdout=subprocess.PIPE,
                          input=f"object {identity['commit']}\ntype commit\ntag {tag}\n"
                                f"tagger {tagger} {int(time.time())} +0000\n\n{marker}\n").stdout.strip()
    with tempfile.TemporaryDirectory(prefix="subyard-release-tag-") as temporary:
        private, hosts = Path(temporary) / "key", Path(temporary) / "known_hosts"
        write_private_key(private, tag_key)
        hosts.write_text(GITHUB_HOST_KEY + "\n")
        ssh = ["ssh", "-F", "/dev/null", "-i", str(private)]
        for option in ("IdentitiesOnly=yes", "IdentityAgent=none", "BatchMode=yes", "StrictHostKeyChecking=yes",
                       "UserKnownHostsFile=" + str(hosts), "GlobalKnownHostsFile=/dev/null", "ConnectTimeout=30"):
            ssh += ["-o", option]
        # Without force, git refuses to replace a tag that appeared meanwhile.
        pushed = subprocess.run(["git", "push", "--quiet", f"ssh://git@github.com/{github.repository}.git",
                                 made + ":refs/tags/" + tag], cwd=ROOT, text=True, stdin=subprocess.DEVNULL,
                                stdout=subprocess.DEVNULL, stderr=subprocess.PIPE,
                                env={**environment, "GIT_SSH_COMMAND": shlex.join(ssh)})
    if pushed.returncode:
        raise ValueError(f"cannot create {tag} with the deploy key in the secret RELEASE_TAG_KEY; nothing was published, "
                         "repeat the command once this is corrected:\n" + pushed.stderr.strip())


def main():
    # gh, openssl, git and ssh do not inherit the keys.
    keys = {name: os.environ.pop(name, "") for name in ("RELEASE_SIGNING_KEY", "RELEASE_TAG_KEY")}
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--candidate", required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    missing = [name for name, value in keys.items() if not value.strip()]
    if missing:
        raise ValueError("missing secrets of the environment release: " + ", ".join(missing) + "; nothing was changed on GitHub")
    key = release_keys((ROOT / RELEASE_KEYS).read_text())[0]
    with tempfile.TemporaryDirectory(prefix="subyard-release-candidate-") as temporary:
        github = GitHub()
        identity = fetch(github, args.candidate, Path(temporary) / "prepared")
    # The owner approved the commit of this run, which the run page shows.
    if identity["commit"] != os.environ.get("GITHUB_SHA"):
        raise ValueError("the candidate is not built from the commit of this publication run")
    args.output.mkdir(parents=True)
    sign_release(args.output, identity, key, keys["RELEASE_SIGNING_KEY"])
    push_release_tag(github, identity, keys["RELEASE_TAG_KEY"])
    print(f"SIGNED {args.candidate} version={identity['version']} commit={identity['commit']}", flush=True)
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (ValueError, KeyError, TypeError, AttributeError, OSError, subprocess.SubprocessError, zipfile.BadZipFile) as error:
        message = str(error) if isinstance(error, (ValueError, KeyError)) else type(error).__name__
        print("release: " + message, file=sys.stderr)
        sys.exit(2)
