#!/usr/bin/env python3
"""Freeze the Yard RPC v1 contract of a published release from its local tag.

Run after updating published-upgrade-baselines.tsv (default: its latest version). A release
whose contract equals the latest frozen revision maps to it; otherwise its tree becomes the
next revision. Frozen revisions are never rewritten. No network or installation.
"""
import argparse
import hashlib
import io
import json
import pathlib
import subprocess
import sys
import tarfile

ROOT = pathlib.Path(__file__).resolve().parent.parent
CONTRACT = "api/yard-rpc/v1"
REVISIONS = ROOT / "api/yard-rpc/revisions"


def version_key(version):
    return tuple(map(int, version.split(".")))


def tree_digest(files):
    """SHA-256 of the sorted `sha256sum` listing; TestYardRPCContractRevisions uses the same rule."""
    listing = "".join(f"{hashlib.sha256(files[name]).hexdigest()}  {name}\n" for name in sorted(files))
    return hashlib.sha256(listing.encode()).hexdigest()


def tagged_contract(tag):
    archive = subprocess.check_output(["git", "-C", str(ROOT), "archive", tag, CONTRACT])
    files = {}
    with tarfile.open(fileobj=io.BytesIO(archive)) as release:
        for member in release.getmembers():
            if member.isdir():
                continue
            if not member.isfile():
                raise ValueError(f"{tag}: contract entry is not a regular file: {member.name}")
            files[member.name.removeprefix(CONTRACT + "/")] = release.extractfile(member).read()
    if not files:
        raise ValueError(f"{tag} has no {CONTRACT}")
    return files


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--version", help="published release (default: latest published baseline)")
    args = parser.parse_args()
    version = args.version
    if version is None:
        rows = [line.split() for line in
                (ROOT / "dev/e2e/published-upgrade-baselines.tsv").read_text().splitlines()]
        version = max((row[0] for row in rows), key=version_key)
    manifest_path = REVISIONS / "released.json"
    manifest = (json.loads(manifest_path.read_text()) if manifest_path.exists()
                else {"schemaVersion": 1, "releases": {}, "revisions": {}})
    releases, revisions = manifest["releases"], manifest["revisions"]
    if releases and version_key(version) < max(map(version_key, releases)):
        raise SystemExit(f"freeze-rpc-contract: {version} is older than a frozen release")
    files = tagged_contract(f"v{version}")
    digest = tree_digest(files)
    latest = max(map(int, revisions), default=0)
    if version in releases:
        if revisions[str(releases[version])] != digest:
            raise SystemExit(f"freeze-rpc-contract: v{version} differs from its frozen revision")
        return 0
    if latest and revisions[str(latest)] == digest:
        releases[version] = latest
    else:
        latest += 1
        target = REVISIONS / f"r{latest}"
        target.mkdir(parents=True, exist_ok=False)
        for name, content in files.items():
            (target / name).parent.mkdir(parents=True, exist_ok=True)
            (target / name).write_bytes(content)
        revisions[str(latest)] = digest
        releases[version] = latest
    manifest_path.write_text(json.dumps(manifest, indent=2) + "\n")
    print(f"v{version}: Yard RPC contract revision {latest}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
