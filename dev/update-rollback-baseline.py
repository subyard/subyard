#!/usr/bin/env python3
"""Pin rollback inputs from the latest published baseline's local release tag, and
profile registration inputs from every supported direct baseline's tag.

Run after updating published-upgrade-baselines.tsv. No network or installation.
"""
import hashlib
import json
import pathlib
import subprocess
import tempfile
import io
import tarfile

ROOT = pathlib.Path(__file__).resolve().parent.parent


def git(*args):
    return subprocess.check_output(["git", "-C", str(ROOT), *args])


def profile_inputs(tag):
    """Each shipped profile's registration inputs as the release ships them: the
    `yard.env` preset that `init --profile` copies, the declared settings and the
    runtime declaration."""
    result = {}
    for line in git("ls-tree", tag, "config/profiles/").decode().splitlines():
        meta, path = line.split("\t", 1)
        if meta.split()[1] != "tree":
            continue
        files = git("ls-tree", "--name-only", tag, path + "/").decode().splitlines()
        inputs = {}
        if path + "/yard.env" in files:
            inputs["preset"] = git("show", f"{tag}:{path}/yard.env").decode()
        if path + "/profile.json" in files:
            declaration = json.loads(git("show", f"{tag}:{path}/profile.json"))
            if declaration.get("settings"):
                inputs["settings"] = declaration["settings"]
            if declaration.get("runtime"):
                inputs["runtime"] = declaration["runtime"]
        result[path.rsplit("/", 1)[1]] = inputs
    return result


def main():
    rows = [line.split() for line in
            (ROOT / "dev/e2e/published-upgrade-baselines.tsv").read_text().splitlines()]
    key = lambda row: tuple(map(int, row[0].split(".")))
    version, installer, bundle, _ = max(rows, key=key)
    # Supported direct sources: every anchor, hop and direct row from the current update-path anchor.
    path = json.loads((ROOT / "config/release-update-path.json").read_text())
    floor = tuple(map(int, path["boundaries"][-1]["anchor"].split(".")))
    gated = sorted((row for row in rows if row[3] in ("anchor", "hop", "direct") and key(row) >= floor), key=key)
    tag = f"v{version}"
    # Published as subyard-install.sh; another script of the release has a similar name.
    if hashlib.sha256(git("show", f"{tag}:dev/bootstrap-runtime.sh")).hexdigest() != installer:
        raise SystemExit(f"{version}: the pinned installer SHA-256 is not that of subyard-install.sh")
    declaration = (json.loads(git("show", f"{tag}:config/release-rollback.json"))
                   if git("ls-tree", tag, "config/release-rollback.json").strip() else {})
    # The same Go inventory and canonical record ordering serve both readers.
    with tempfile.TemporaryDirectory(prefix="subyard-published-inventory-", dir="/tmp") as temporary:
        source = pathlib.Path(temporary) / "source"
        source.mkdir()
        tracked = git("ls-tree", "-r", "--name-only", tag).decode().splitlines()
        archive = git("archive", tag)
        with tarfile.open(fileobj=io.BytesIO(archive)) as release:
            release.extractall(source, filter="data")
        manifest = pathlib.Path(temporary) / "tracked.json"
        manifest.write_text(json.dumps(sorted(tracked)))
        inventory = json.loads(subprocess.check_output(
            ["go", "run", "./dev/rollback-inventory", str(source), str(manifest)], cwd=ROOT))
    snapshot = {"version": version, "bundleSHA256": bundle,
                "agentSourcesDigest": inventory["digest"], "profiles": inventory["profiles"],
                "profileInputs": {row[0]: profile_inputs(f"v{row[0]}") for row in gated},
                "registryFeatures": declaration.get("registryFeatures", []),
                "predecessorRegistryDigest": declaration.get("predecessorRegistryDigest", "")}
    fixtures = ROOT / "internal/releasetransition/testdata"
    (fixtures / "published-rollback-baseline.json").write_text(json.dumps(snapshot, indent=2, sort_keys=True) + "\n")
    (fixtures / f"{tag}-release-transition.json").write_bytes(git("show", f"{tag}:config/release-transition.json"))


if __name__ == "__main__":
    main()
