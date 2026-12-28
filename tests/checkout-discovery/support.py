"""Fixtures for the shared checkout discovery library."""

import json
from pathlib import Path
import subprocess
import sys
import time

LIBRARY = Path(__file__).resolve().parents[2] / "scripts/lib/checkout-discovery"
sys.path.insert(0, str(LIBRARY))


def project(workspaces, project_id="sample-id", name="Sample"):
    directory = Path(workspaces) / project_id
    directory.mkdir(parents=True)
    (directory / ".subyard-meta.json").write_text(json.dumps({
        "schema": 1, "projectId": project_id, "name": name,
    }))
    root = directory / "src"
    root.mkdir()
    return root


def git(directory, *args):
    return subprocess.run(["git", "-C", str(directory), *args], check=True,
                          stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True).stdout


def init_git(directory, commit=False):
    Path(directory).mkdir(parents=True, exist_ok=True)
    git(directory, "init", "-q")
    if commit:
        git(directory, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
            "commit", "-q", "--allow-empty", "-m", "Fixture")


def search(workspaces, budget=20):
    """One periodic run: search below each project's src and verify what was found."""
    from discovery import discover, include_known, nested_repositories
    deadline = time.monotonic() + budget
    scan = discover(workspaces, deadline=deadline)
    found, warnings = nested_repositories(scan, deadline)
    include_known(scan, found, deadline)
    scan.warnings.extend(warnings)
    return scan
