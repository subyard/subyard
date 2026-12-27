#!/usr/bin/env python3
"""Pin, freeze and verify Yard RPC v1 contract revisions in api/yard-rpc/revisions.

pin     Run after any change to api/yard-rpc/v1. When the current revision is released, opens
        the next one; sets `since` of entries added after the latest released revision to it,
        regenerates the Go vocabulary and pins the tree digest on the revision's line.
freeze  Run with --version after a release is published. Records the
        release on its revision's line and keeps a snapshot of the latest released revision
        from its tag. If the default branch moved past the tag, its tree becomes the next
        revision (as by pin).
verify  Checks the contract against the pin of the current revision and the latest released
        snapshot against its pin and release tags, and checks pins of older revisions against
        any of their tags available locally. Every published baseline
        since the first frozen release must be recorded. --fetch REMOTE fetches missing tags of
        the latest released revision.

A contract change and a freeze rewrite the same revisions.json line, so a contract pull request
based on a pre-freeze default branch conflicts instead of merging stale revision numbers.
"""
import argparse
import hashlib
import io
import json
import pathlib
import re
import stat
import subprocess
import sys
import tarfile
import time

CONTRACT = "api/yard-rpc/v1"
REVISIONS = "api/yard-rpc/revisions"
SNAPSHOT = f"{REVISIONS}/released"
SECTIONS = ("capabilities", "methods", "errorCodes", "events", "refusalCodes")
# The first supported contract revision and the first release that ships it; every published
# baseline since that release must be frozen. Older contracts are not supported.
FIRST_REVISION = 3
FIRST_FROZEN = "0.34.0"


def version_key(version):
    return tuple(map(int, version.split(".")))


def tree_digest(files):
    """SHA-256 of the sorted `sha256sum` listing; TestYardRPCContractRevisions uses the same rule."""
    listing = "".join(f"{hashlib.sha256(files[name]).hexdigest()}  {name}\n" for name in sorted(files))
    return hashlib.sha256(listing.encode()).hexdigest()


def directory_files(directory):
    return {path.relative_to(directory).as_posix(): path.read_bytes()
            for path in sorted(directory.rglob("*")) if path.is_file()}


def released_snapshot_files(root):
    """Read the whole snapshot before freeze can mutate it. A missing snapshot returns None."""
    snapshot = root / SNAPSHOT
    for path in (*reversed(snapshot.parents), snapshot):
        if not path.is_relative_to(root):
            continue
        try:
            mode = path.lstat().st_mode
        except FileNotFoundError:
            if path == snapshot:
                return None
            raise
        if not stat.S_ISDIR(mode):
            raise ValueError(f"{path.relative_to(root)} must be a directory")

    files = {}
    pending = [snapshot]
    while pending:
        for path in sorted(pending.pop().iterdir()):
            info = path.lstat()
            if stat.S_ISDIR(info.st_mode):
                pending.append(path)
            elif stat.S_ISREG(info.st_mode) and info.st_nlink == 1:
                files[path.relative_to(snapshot).as_posix()] = path.read_bytes()
            else:
                raise ValueError(f"{path.relative_to(root)} must be a regular file with no other links")
    return files


def tagged_contract(root, tag):
    if subprocess.run(["git", "-C", str(root), "rev-parse", "-q", "--verify", f"refs/tags/{tag}"],
                      stdout=subprocess.DEVNULL, check=False).returncode != 0:
        raise SystemExit(f"rpc-contract-revision: release tag {tag} is not available locally; "
                         f"fetch it first: git fetch origin tag {tag}")
    archive = subprocess.check_output(["git", "-C", str(root), "archive", tag, CONTRACT])
    files = {}
    with tarfile.open(fileobj=io.BytesIO(archive)) as release:
        for member in release.getmembers():
            if member.isdir():
                continue
            if not member.isfile():
                raise SystemExit(f"rpc-contract-revision: {tag}: not a regular file: {member.name}")
            files[member.name.removeprefix(CONTRACT + "/")] = release.extractfile(member).read()
    if not files:
        raise SystemExit(f"rpc-contract-revision: {tag} has no {CONTRACT}")
    return files


def published_versions(root):
    lines = (root / "dev/e2e/published-upgrade-baselines.tsv").read_text().splitlines()
    return [line.split()[0] for line in lines if line.strip()]


def load(root):
    return json.loads((root / REVISIONS / "revisions.json").read_text())


def render(manifest):
    # One line per revision: pin and freeze edits of a revision always touch the same line.
    items = sorted(manifest["revisions"].items(), key=lambda item: int(item[0]))
    lines = ["{", f'  "schemaVersion": {manifest["schemaVersion"]},', '  "revisions": {']
    lines += [f"    {json.dumps(key)}: {json.dumps(value, sort_keys=True)}" + ("," if index < len(items) - 1 else "")
              for index, (key, value) in enumerate(items)]
    return "\n".join([*lines, "  }", "}", ""])


def save(root, manifest):
    (root / REVISIONS / "revisions.json").write_text(render(manifest))


def latest_released(revisions):
    return max((int(key) for key, value in revisions.items() if value.get("releases")), default=0)


def misordered(revisions):
    """Releases sorted by version must map to non-decreasing revisions, as the Go gate requires."""
    releases = sorted(((version_key(version), int(key)) for key, value in revisions.items()
                       for version in value.get("releases", [])))
    return any(later[1] < earlier[1] for earlier, later in zip(releases, releases[1:]))


def pin(root, manifest):
    revisions = manifest["revisions"]
    released = latest_released(revisions)
    path = root / CONTRACT / "vocabulary.json"
    text = path.read_text()
    vocabulary = json.loads(text)
    if (vocabulary["revision"] == released
            and tree_digest(directory_files(root / CONTRACT)) == revisions[str(released)]["sha256"]):
        manifest["revisions"] = {key: value for key, value in revisions.items() if int(key) <= released}
        save(root, manifest)
        return released
    # Before the first release nothing is compared: only missing since values are filled.
    target = released + 1 if released else FIRST_REVISION
    previous = json.loads((root / SNAPSHOT / "vocabulary.json").read_text()) if released else None
    vocabulary["revision"] = target
    for section in SECTIONS:
        for name, entry in vocabulary[section].items():
            before = (previous or {}).get(section, {}).get(name)
            # Methods carry no since; their capability does.
            if section != "methods" and (previous is None and "since" not in entry or previous and before is None):
                entry["since"] = target
            # A deprecation added after the latest release belongs to the open revision.
            if section == "capabilities" and entry.get("deprecated") is not None and (before or {}).get("deprecated") is None:
                entry["deprecated"] = target
    updated = json.dumps(vocabulary, indent=2) + "\n"
    if updated != text:
        path.write_text(updated)
    subprocess.run([sys.executable, str(root / "dev/generate-rpc-vocabulary.py")], check=True)
    manifest["revisions"] = {key: value for key, value in revisions.items() if int(key) <= released}
    manifest["revisions"][str(target)] = {"sha256": tree_digest(directory_files(root / CONTRACT))}
    save(root, manifest)
    return target


def freeze(root, manifest, version):
    if version_key(version) < version_key(FIRST_FROZEN):
        raise SystemExit(f"rpc-contract-revision: v{version} predates the first supported contract release {FIRST_FROZEN}")
    revisions = manifest["revisions"]
    files = tagged_contract(root, f"v{version}")
    digest = tree_digest(files)
    for key, value in revisions.items():
        if version in value.get("releases", []):
            if value["sha256"] != digest:
                raise SystemExit(f"rpc-contract-revision: v{version} differs from its frozen revision {key}")
            return int(key)
    released, current = latest_released(revisions), max(map(int, revisions))
    matched = [int(key) for key, value in revisions.items() if value["sha256"] == digest]
    if matched:
        # Includes a patch release on an older line that ships an already released contract.
        revision = max(matched)
    elif current > released and json.loads(files["vocabulary.json"])["revision"] == current:
        # The default branch changed the contract after the tag; the tag's tree is this revision.
        revision = current
    else:
        raise SystemExit(f"rpc-contract-revision: the v{version} contract matches no open revision")
    entry = revisions[str(revision)]
    entry["sha256"] = digest
    entry["releases"] = sorted({*entry.get("releases", []), version}, key=version_key)
    if misordered(revisions):
        raise SystemExit(f"rpc-contract-revision: v{version} would map to revision {revision}, "
                         "older than the revision of an earlier release")
    snapshot = root / SNAPSHOT
    previous = None
    if revision >= released:
        try:
            previous = released_snapshot_files(root)
        except (OSError, ValueError) as err:
            raise SystemExit(f"rpc-contract-revision: {err}") from err
    if revision == released and previous is not None:
        if tree_digest(previous) != digest:
            raise SystemExit(f"rpc-contract-revision: released snapshot for revision {revision} differs from v{version}")
    elif revision >= released:
        previous = previous or {}
        for name in sorted(previous.keys() - files.keys()):
            (snapshot / name).unlink()
        for path in sorted(snapshot.rglob("*"), reverse=True):
            if path.is_dir() and not any(path.iterdir()):
                path.rmdir()
        for name, content in files.items():
            if previous.get(name) == content:
                continue
            (snapshot / name).parent.mkdir(parents=True, exist_ok=True)
            (snapshot / name).write_bytes(content)
    save(root, manifest)
    if revision >= released:
        pin(root, manifest)
    return revision


def verify(root, manifest, remote):
    refusals = []
    if (root / REVISIONS / "revisions.json").read_text() != render(manifest):
        refusals.append("revisions.json must keep one line per revision; run python3 dev/rpc-contract-revision.py pin")
    revisions = manifest["revisions"]
    released = latest_released(revisions)
    snapshot = root / SNAPSHOT
    for path in (root / REVISIONS).iterdir():
        if path.name != "revisions.json" and (path != snapshot or not released):
            refusals.append(f"unexpected revisions entry: {path.name}")
    if released:
        try:
            files = released_snapshot_files(root)
        except (OSError, ValueError) as err:
            refusals.append(str(err))
        else:
            if files is None or tree_digest(files) != revisions[str(released)].get("sha256"):
                refusals.append(f"released snapshot for revision {released} differs from its pinned digest")
    current = max(revisions, key=int)
    if tree_digest(directory_files(root / CONTRACT)) != revisions[current].get("sha256"):
        refusals.append(f"{CONTRACT} differs from the pin of revision {current}; "
                        "run python3 dev/rpc-contract-revision.py pin")
    frozen = set()
    for key, value in sorted(revisions.items(), key=lambda item: int(item[0])):
        pin_digest = value.get("sha256")
        if not isinstance(pin_digest, str) or not re.fullmatch(r"[0-9a-f]{64}", pin_digest):
            refusals.append(f"revision {key}: sha256 must be 64 lowercase hexadecimal digits")
        for version in value.get("releases", []):
            frozen.add(version)
            tag = f"v{version}"
            present = subprocess.run(["git", "-C", str(root), "rev-parse", "-q", "--verify", f"refs/tags/{tag}"],
                                     stdout=subprocess.DEVNULL, check=False).returncode == 0
            if not present and int(key) != released:
                continue
            if not present and remote:
                # Fetch only the tag's commit into a shallow checkout; never make a full clone shallow.
                shallow = subprocess.run(["git", "-C", str(root), "rev-parse", "--is-shallow-repository"],
                                         capture_output=True, text=True, check=False).stdout.strip() == "true"
                for attempt in range(3):  # Tolerate a transient fetch failure.
                    if subprocess.run(["git", "-C", str(root), "fetch", "-q", "--no-tags",
                                       *(["--depth=1"] if shallow else []), remote,
                                       f"refs/tags/{tag}:refs/tags/{tag}"], check=False).returncode == 0:
                        break
                    time.sleep(2 * (attempt + 1))
            try:
                digest = tree_digest(tagged_contract(root, tag))
            except (subprocess.CalledProcessError, SystemExit):
                refusals.append(f"revision {key}: release tag {tag} is unavailable")
                continue
            if digest != pin_digest:
                refusals.append(f"revision {key}: the {tag} contract differs from the pinned revision")
    for version in published_versions(root):
        if version_key(version) >= version_key(FIRST_FROZEN) and version not in frozen:
            refusals.append(f"published release {version} has no frozen contract; run "
                            f"python3 dev/rpc-contract-revision.py freeze --version {version}")
    if misordered(revisions):
        refusals.append("a later release maps to an older revision")
    for refusal in sorted(set(refusals)):
        print(f"rpc-contract-revision: {refusal}", file=sys.stderr)
    return 1 if refusals else 0


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--root", type=pathlib.Path, default=pathlib.Path(__file__).resolve().parent.parent,
                        help=argparse.SUPPRESS)
    commands = parser.add_subparsers(dest="command", required=True)
    commands.add_parser("pin", help="pin the current contract tree")
    frozen = commands.add_parser("freeze", help="freeze a published release")
    frozen.add_argument("--version", required=True, help="published release to freeze")
    checked = commands.add_parser("verify", help="check released revisions against their tags")
    checked.add_argument("--fetch", metavar="REMOTE", help="fetch missing release tags from REMOTE")
    args = parser.parse_args()
    root = args.root.resolve()
    manifest = load(root)
    if args.command == "pin":
        print(f"Yard RPC contract revision {pin(root, manifest)}")
    elif args.command == "freeze":
        version = args.version
        print(f"v{version}: Yard RPC contract revision {freeze(root, manifest, version)}")
    else:
        return verify(root, manifest, args.fetch)
    return 0


if __name__ == "__main__":
    sys.exit(main())
