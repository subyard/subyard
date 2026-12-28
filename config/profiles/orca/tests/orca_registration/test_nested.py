import json
from pathlib import Path
import shutil
import tempfile
import time
import unittest

from support import Catalog, init_git, project
from discovery import discover, nested_repositories
from reconcile import reconcile


class NestedTests(unittest.TestCase):
    """Only the periodic run searches; sync and status know the roots from their records."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="subyard-orca-nested.", dir="/tmp")
        self.addCleanup(self.tmp.cleanup)
        self.workspaces = Path(self.tmp.name) / "workspaces"
        self.root = project(self.workspaces)
        self.state = Path(self.tmp.name) / "state"
        self.rpc = Catalog()

    def sync(self, apply=True, search=False):
        scan = discover(self.workspaces)
        found = nested_repositories(scan, time.monotonic() + 15)[0] if search else []
        return reconcile(scan, self.rpc, self.state, apply=apply, known_paths=found)

    def test_periodic_run_adds_late_build_git_and_rename_prunes_only_proven_absence(self):
        self.assertTrue(self.sync(search=True)["ready"])
        init_git(self.root / ".build/new")
        self.assertEqual(1, self.sync()["registered"])
        self.assertEqual(2, self.sync(search=True)["registered"])
        self.assertEqual(2, self.sync()["registered"])
        old = next(repo for repo in self.rpc.repos if repo["path"].endswith("/.build/new"))
        (self.root / ".build/new").rename(self.root / ".build/renamed")
        self.rpc.snapshots = [{"worktree": old["id"] + "::main", "tabs": [{}]}]
        report = self.sync(search=True)
        self.assertTrue(report["ready"], report)
        self.assertTrue(report["warnings"])
        self.assertEqual(3, len(self.rpc.repos))
        self.rpc.snapshots.clear()
        self.assertTrue(self.sync()["ready"])
        self.assertEqual(2, len(self.rpc.repos))

    def test_known_roots_survive_missing_catalog_record_without_a_search(self):
        upstream = Path(self.tmp.name) / "upstream"
        init_git(upstream)
        for index in range(3):
            checkout = self.root / ".build" / str(index)
            checkout.mkdir(parents=True)
            # Each path remains a native Git root while sharing one fixture repository.
            (checkout / ".git").write_text(f"gitdir: {upstream / '.git'}\n")
        self.assertEqual(4, self.sync(search=True)["registered"])
        self.rpc.calls.clear()
        self.assertEqual(4, self.sync()["registered"])
        self.assertLessEqual(sum(method == "repo.list" for method, _ in self.rpc.calls), 2)
        self.rpc.repos.pop()
        self.assertFalse(self.sync(apply=False)["ready"])
        self.assertTrue(self.sync()["ready"])

    def test_unavailable_workspace_or_known_git_still_fails_ready(self):
        init_git(self.root / "nested")
        self.assertTrue(self.sync(search=True)["ready"])
        shutil.rmtree(self.root / "nested/.git")
        (self.root / "nested/.git").write_text("gitdir: /missing-fixture\n")
        self.assertFalse(self.sync(apply=False)["ready"])
        self.workspaces.rename(Path(self.tmp.name) / "unavailable")
        self.assertFalse(self.sync(apply=False)["ready"])

    def test_failed_probe_keeps_adopted_root_after_native_record_disappears(self):
        nested = self.root / "nested"
        init_git(nested)
        # Adopt a native root before a periodic run has found it.
        self.rpc.repos.append({"id": "adopted", "path": str(nested), "kind": "git"})
        self.assertTrue(self.sync()["ready"])
        shutil.rmtree(nested / ".git")
        (nested / ".git").write_text("gitdir: /missing-fixture\n")
        self.assertFalse(self.sync()["ready"])
        registry = json.loads((self.state / "subyard-registration.json").read_text())
        self.assertIn(str(nested), registry["projects"]["sample-id"]["known_roots"])
        self.rpc.repos = [repo for repo in self.rpc.repos if repo["path"] != str(nested)]
        self.assertFalse(self.sync(apply=False)["ready"])
