from pathlib import Path
import json
import os
import shutil
import tempfile
import time
import unittest
from unittest import mock

from support import git, init_git, project, search


class DiscoveryTests(unittest.TestCase):
    def setUp(self):
        from discovery import discover
        self.discover = discover
        self.tmp = tempfile.TemporaryDirectory(prefix="subyard-checkout-discovery.", dir="/tmp")
        self.addCleanup(self.tmp.cleanup)
        self.workspaces = Path(self.tmp.name) / "workspaces"
        self.root = project(self.workspaces)

    def test_missing_metadata_projection_matches_published_scope_without_writes(self):
        import discovery
        metadata = self.root.parent / ".subyard-meta.json"
        payload = metadata.read_text()
        metadata.unlink()
        self.assertEqual([], self.discover(self.workspaces).projects)
        projection = {"schema": 1, "missingMetadata": [
            {"root": str(self.root.parent), "payload": payload}]}
        with mock.patch.object(discovery, "metadata_projection", projection):
            projected = self.discover(self.workspaces)
        self.assertFalse(metadata.exists())
        metadata.write_text(payload)
        actual = self.discover(self.workspaces)
        self.assertEqual(projected.projects, actual.projects)
        self.assertEqual([], projected.errors)
        # Real metadata is authoritative; projected data never replaces it.
        projection["missingMetadata"][0]["payload"] = json.dumps(
            {"schema": 1, "projectId": self.root.parent.name, "name": "Other"})
        with mock.patch.object(discovery, "metadata_projection", projection):
            self.assertEqual(actual.projects, self.discover(self.workspaces).projects)

    def test_folder_root_and_nested_checkout_names_include_ignored_hidden_deep_directories(self):
        for name in ("private", "private/fixtures/deep", ".hidden", ".build/lane/checkout"):
            init_git(self.root / name)
        (self.root / ".gitignore").write_text("private/\n.hidden/\n.build/\n")
        scan = search(self.workspaces)
        self.assertEqual([], scan.errors + scan.warnings)
        self.assertEqual([("Sample", "folder"), (".build/lane/checkout", "git"), (".hidden", "git"),
                          ("private", "git"), ("private/fixtures/deep", "git")],
                         [(r.name, r.kind) for r in scan.projects[0].roots])

    def test_dependency_directories_are_not_searched_but_known_checkouts_there_stay(self):
        from discovery import include_known
        inside = self.root / "app/node_modules/package"
        init_git(inside)
        scan = search(self.workspaces)
        self.assertEqual(["Sample"], [r.name for r in scan.projects[0].roots])
        include_known(scan, [str(inside)], time.monotonic() + 20)
        self.assertEqual([str(self.root), str(inside)], [r.path for r in scan.projects[0].roots])

    def test_cut_off_search_only_warns_and_later_runs_reach_every_project(self):
        import discovery
        init_git(self.root / "nested")
        init_git(project(self.workspaces, "other-id", "Other") / "nested")
        scan = self.discover(self.workspaces)
        reached = set()
        for _ in range(60):
            # Time for one project: its src, the nested directory and the Git probe there.
            clock = iter([0, 0, 0])
            with mock.patch.object(discovery.time, "monotonic", side_effect=lambda: next(clock, 100)):
                found, warnings = discovery.nested_repositories(scan, 50)
            self.assertEqual((1, 1), (len(found), len(warnings)))
            self.assertIn("time limit", warnings[0])
            reached.update(found)
        self.assertEqual(2, len(reached))
        self.assertEqual([], scan.errors)

    @unittest.skipIf(os.geteuid() == 0, "root bypasses directory permissions")
    def test_unreadable_directory_warns_and_is_not_absence_but_a_deleted_one_is(self):
        from discovery import absence, include_known
        closed, nested = self.root / "closed", self.root / "closed/nested"
        init_git(nested)
        init_git(self.root / "healthy")
        closed.chmod(0)
        self.addCleanup(lambda: closed.exists() and closed.chmod(0o755))
        scan = search(self.workspaces)
        self.assertEqual([], scan.errors)
        self.assertEqual(["Directories that cannot be searched for repositories: 1, such as " + str(closed)], scan.warnings)
        self.assertEqual(["Sample", "healthy"], [r.name for r in scan.projects[0].roots])
        self.assertIsNone(absence(scan, str(nested)))
        include_known(scan, [str(nested)], time.monotonic() + 20)
        self.assertEqual(["Known Git root could not be verified: " + str(nested)], scan.errors)
        closed.chmod(0o755)
        shutil.rmtree(closed)
        self.assertTrue(absence(scan, str(nested)))

    @unittest.skipIf(os.geteuid() == 0, "root bypasses directory permissions")
    def test_many_unusable_directories_give_one_warning_of_each_kind(self):
        for index in range(20):
            broken = self.root / f"broken-{index:02}"
            broken.mkdir()
            (broken / ".git").write_text("gitdir: /nonexistent\n")
            closed = self.root / f"closed-{index:02}"
            closed.mkdir(mode=0)
            self.addCleanup(closed.chmod, 0o755)
        init_git(self.root / "healthy")
        scan = search(self.workspaces)
        self.assertEqual(([], ["Sample", "healthy"]), (scan.errors, [r.name for r in scan.projects[0].roots]))
        first = lambda kind: ", ".join(str(self.root / f"{kind}-0{index}") for index in range(3))
        self.assertEqual(["Directories that cannot be searched for repositories: 20, such as " + first("closed"),
                          "Repositories that Git could not verify: 20, such as " + first("broken")], scan.warnings)

    def test_git_root_does_not_stop_scan_and_symlink_targets_are_not_discovered(self):
        init_git(self.root)
        init_git(self.root / "nested")
        init_git(Path(self.tmp.name) / "outside")
        (self.root / "loop").symlink_to(self.root, target_is_directory=True)
        (self.root / "alias").symlink_to(self.root / "nested", target_is_directory=True)
        (self.root / "outside").symlink_to(Path(self.tmp.name) / "outside", target_is_directory=True)
        init_git(self.root / ".git/hidden-repo")
        scan = search(self.workspaces)
        self.assertEqual([], scan.errors)
        self.assertEqual([("Sample", "git"), ("nested", "git")],
                         [(r.name, r.kind) for r in scan.projects[0].roots])

    def test_git_files_for_submodule_and_two_worktrees_are_distinct(self):
        init_git(self.root, commit=True)
        upstream = Path(self.tmp.name) / "upstream"
        init_git(upstream, commit=True)
        git(self.root, "-c", "protocol.file.allow=always", "submodule", "add", "-q",
            str(upstream), "module")
        git(upstream, "worktree", "add", "-q", "--detach", str(self.root / "checkout-one"))
        git(upstream, "worktree", "add", "-q", "--detach", str(self.root / "checkout-two"))
        scan = search(self.workspaces)
        self.assertEqual([], scan.errors)
        self.assertEqual(["Sample", "checkout-one", "checkout-two", "module"],
                         [r.name for r in scan.projects[0].roots])
        self.assertNotIn(str(upstream), [r.path for r in scan.projects[0].roots])

    def test_broken_git_is_error_and_not_folder_transition(self):
        (self.root / ".git").write_text("gitdir: /nonexistent/checkout-fixture\n")
        scan = self.discover(self.workspaces)
        self.assertTrue(scan.errors)
        self.assertEqual("unknown", scan.projects[0].roots[0].kind)

    def test_checkout_path_preserves_whitespace_and_unicode(self):
        name = "packages/checkout café\n"
        init_git(self.root / name)
        scan = search(self.workspaces)
        self.assertEqual([], scan.errors)
        self.assertEqual([("Sample", "folder"), (name, "git")],
                         [(root.name, root.kind) for root in scan.projects[0].roots])

    def test_invalid_metadata_and_symlink_root_cannot_be_ready(self):
        (self.root.parent / ".subyard-meta.json").write_text('{"schema":1,"projectId":"different","name":"Wrong"}')
        self.assertTrue(self.discover(self.workspaces).errors)
        other = project(self.workspaces, "other-id")
        other.rmdir()
        other.symlink_to(self.root, target_is_directory=True)
        self.assertTrue(self.discover(self.workspaces).errors)

    def test_missing_root_is_warning_and_not_desired(self):
        self.root.rmdir()
        scan = self.discover(self.workspaces)
        self.assertEqual([], scan.errors)
        self.assertTrue(scan.warnings)
        self.assertEqual([], scan.projects[0].roots)

    def test_missing_path_requires_same_available_workspace_and_no_symlinks(self):
        from discovery import verify_missing
        scan = self.discover(self.workspaces)
        missing = str(self.root / "removed/nested")
        self.assertTrue(verify_missing(scan, missing))
        self.assertFalse(verify_missing(scan, str(self.root)))
        self.assertFalse(verify_missing(scan, str(self.root / "../outside")))
        self.assertFalse(verify_missing(scan, str(Path(self.tmp.name) / "outside")))
        (self.root / "removed").symlink_to(self.root / "absent")
        self.assertFalse(verify_missing(scan, missing))
        self.workspaces.rename(Path(self.tmp.name) / "old")
        self.assertFalse(verify_missing(scan, missing))
        self.workspaces.mkdir()
        self.assertFalse(verify_missing(scan, missing))

    def test_missing_path_rejects_ancestor_replaced_during_recheck(self):
        import discovery
        scan = self.discover(self.workspaces)
        original = discovery._open_dir
        def replace(path, parent=None):
            if path == "gone":
                self.root.rename(self.root.parent / "old-src")
                (self.root / "gone").mkdir(parents=True)
            return original(path, parent)
        with mock.patch.object(discovery, "_open_dir", side_effect=replace):
            self.assertFalse(discovery.verify_missing(scan, str(self.root / "gone")))

    def test_exhausted_budget_fails_closed(self):
        limited = self.discover(self.workspaces, max_entries=1)
        self.assertEqual(["Workspace discovery entry limit reached; expected repository set is incomplete"], limited.errors)
        expired = self.discover(self.workspaces, deadline=time.monotonic() - 1)
        self.assertEqual(["Workspace discovery time limit reached; expected repository set is incomplete"], expired.errors)

    def test_unreadable_project_does_not_skip_later_projects(self):
        project(self.workspaces, "zzz-healthy", "Healthy")
        import discovery
        original = discovery._open_dir

        def denied(path, parent=None):
            if path == "sample-id":
                raise PermissionError("fixture")
            return original(path, parent)
        with mock.patch.object(discovery, "_open_dir", side_effect=denied):
            scan = self.discover(self.workspaces)
        self.assertTrue(scan.errors)
        self.assertEqual(["Healthy"], [p.name for p in scan.projects])

    def test_changed_ancestor_symlink_is_rejected_before_git_probe(self):
        import discovery
        root = self.discover(self.workspaces).projects[0].roots[0]
        outside = Path(self.tmp.name) / "outside"
        (outside / "src").mkdir(parents=True)
        original = discovery._open_dir

        def replace_ancestor(path, parent=None):
            self.root.parent.rename(Path(self.tmp.name) / "original-project")
            self.root.parent.symlink_to(outside, target_is_directory=True)
            return original(path, parent)
        with mock.patch.object(discovery, "_open_dir", side_effect=replace_ancestor):
            with mock.patch.object(discovery.subprocess, "run") as probe:
                self.assertFalse(discovery.verify_root(root, time.monotonic() + 2))
                self.assertEqual(0, probe.call_count, "Git must not inspect a replaced workspace")
