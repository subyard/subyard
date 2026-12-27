import copy
import itertools
import json
import os
from pathlib import Path
import shutil
import tempfile
import threading
import time
import unittest
from unittest import mock

from support import Catalog, git, init_git, project


class ReconcileTests(unittest.TestCase):
    def setUp(self):
        from discovery import discover
        from reconcile import reconcile
        from transport import RpcError
        self.discover = discover
        self.reconcile = reconcile
        self.error = RpcError
        self.tmp = tempfile.TemporaryDirectory(dir="/tmp")
        self.addCleanup(self.tmp.cleanup)
        self.workspaces = Path(self.tmp.name) / "workspaces"
        self.state = Path(self.tmp.name) / "state"
        self.root = project(self.workspaces)
        self.rpc = Catalog()
        self.host_name = "owner-host"

    def run_sync(self, apply=True):
        return self.reconcile(self.discover(self.workspaces), self.rpc, self.state, apply=apply,
                              host_name=self.host_name)

    def prepare_missing_repo(self):
        init_git(self.root / "gone")
        self.assertTrue(self.run_sync()["ready"])
        repo = next(repo for repo in self.rpc.repos if repo["path"] == str(self.root / "gone"))
        shutil.rmtree(self.root / "gone")
        return repo

    def sidecar(self):
        return json.loads((self.state / "subyard-registration.json").read_text())

    def test_approved_registration_survives_unrelated_group_rename(self):
        self.assertTrue(self.run_sync()["ready"])
        unrelated = {"id": "unrelated", "name": "Personal"}
        self.rpc.groups.append(unrelated)
        self.host_name = "renamed-host"
        approved = self.run_sync(apply=False)
        unrelated["name"] = "Personal projects"
        with mock.patch.dict(os.environ, {"SUBYARD_ORCA_REGISTRATION_SCOPE": approved["catalogDigest"]}):
            applied = self.run_sync()
        self.assertTrue(applied["ready"], applied["errors"])
        self.assertEqual(applied["scopeDigest"], approved["scopeDigest"])

    def test_approved_registration_binds_only_fields_the_plan_does_not_derive(self):
        converted = {"kind": "git", "externalWorktreeVisibility": "hide"}
        cases = (("wanted record", "wanted", converted, True),
                 ("wanted record name", "wanted", {"displayName": "Renamed"}, False),
                 ("wanted record group", "wanted", {"projectGroupId": None}, False),
                 ("cleanup candidate", "missing", converted, False),
                 ("record of another host", "other-host", converted, False),
                 ("record of another connection", "other-connection", converted, False),
                 ("folder itself", "", {}, False))
        for name, target, change, accepted in cases:
            with self.subTest(name):
                self.setUp()
                self.assertTrue(self.run_sync()["ready"])
                root = str(self.root)
                wanted = next(repo for repo in self.rpc.repos if repo["path"] == root)
                self.assertEqual(wanted["kind"], "folder")
                extra = {"missing": {"path": root + "/missing"},
                         "other-host": {"path": root, "executionHostId": "other"},
                         "other-connection": {"path": root, "connectionId": "other"}}.get(target)
                record = wanted
                if extra:
                    record = {"id": target, "displayName": target, "kind": "folder", **extra}
                    self.rpc.repos.append(record)
                if target:
                    init_git(self.root)
                approved = self.run_sync(apply=False)["catalogDigest"]
                record.update(change)
                if not target:
                    init_git(self.root)
                self.rpc.calls.clear()
                with mock.patch.dict(os.environ, {"SUBYARD_ORCA_REGISTRATION_SCOPE": approved}):
                    report = self.run_sync()
                refused = "the Orca project list changed while the command ran; run it again" in report["errors"]
                self.assertEqual(refused, not accepted, report["errors"])
                if accepted:
                    self.assertTrue(report["ready"], report["errors"])
                    self.assertEqual({key: wanted[key] for key in converted}, converted)
                else:
                    self.assertFalse(any(method not in ("repo.list", "projectGroup.list", "folderWorkspace.list")
                                         for method, _ in self.rpc.calls))

    def test_exact_scope_rejects_new_root_before_registration_writes(self):
        approved = self.run_sync(apply=False)["catalogDigest"]
        init_git(self.root / "new-root")
        self.rpc.calls.clear()
        with mock.patch.dict(os.environ, {"SUBYARD_ORCA_REGISTRATION_SCOPE": approved}):
            report = self.run_sync()
        self.assertFalse(report["ready"])
        self.assertIn("changed while the command ran", " ".join(report["errors"]))
        self.assertFalse(any(method not in ("repo.list", "projectGroup.list", "folderWorkspace.list")
                             for method, _ in self.rpc.calls))

    def test_exact_catalog_rejects_new_missing_record_before_any_write(self):
        self.assertTrue(self.run_sync()["ready"])
        approved = self.run_sync(apply=False)["catalogDigest"]
        self.rpc.repos.append({"id": "new-missing", "path": str(self.root / "missing"),
                               "kind": "git", "projectGroupId": self.rpc.groups[0]["id"]})
        self.rpc.calls.clear()
        with mock.patch.dict(os.environ, {"SUBYARD_ORCA_REGISTRATION_SCOPE": approved}):
            report = self.run_sync()
        self.assertIn("changed while the command ran", " ".join(report["errors"]))
        self.assertFalse(any(method not in ("repo.list", "projectGroup.list", "folderWorkspace.list")
                             for method, _ in self.rpc.calls))

    def test_known_nested_root_binding_rejects_drift_without_recursive_discovery(self):
        # Config-file identity alone (for example a .git/config symlink retarget to
        # identical content) is not drift: Git resolves the same repository.
        for change in ("missing root", "missing Git metadata", "catalog membership",
                       "replaced repository", "replaced root directory",
                       "work tree redirected", "bare repository",
                       "linked Git marker retargeted", "replaced linked Git directory",
                       "replaced symlinked Git directory", "symlinked Git marker retargeted"):
            with self.subTest(change=change), tempfile.TemporaryDirectory(dir="/tmp") as directory:
                workspaces = Path(directory) / "workspaces"
                state = Path(directory) / "state"
                nested = project(workspaces) / ".build" / "nested"
                rpc = Catalog()
                if change in ("linked Git marker retargeted", "replaced linked Git directory"):
                    upstream = Path(directory) / "upstream"
                    init_git(upstream, commit=True)
                    git(upstream, "worktree", "add", "-q", "--detach", str(nested))
                elif change == "symlinked Git marker retargeted":
                    for name in ("first", "second"):
                        init_git(Path(directory) / name, commit=True)
                    marker = Path(directory) / "marker"
                    marker.write_text("gitdir: " + str(Path(directory) / "first" / ".git") + "\n")
                    nested.mkdir(parents=True)
                    (nested / ".git").symlink_to(marker)
                else:
                    init_git(nested)
                if change in ("bare repository", "replaced symlinked Git directory"):
                    metadata = Path(directory) / "Git-metadata"
                    (nested / ".git").rename(metadata)
                    (nested / ".git").symlink_to(metadata, target_is_directory=True)
                self.assertTrue(self.reconcile(self.discover(workspaces), rpc, state)["ready"])

                def known_sync(apply):
                    return self.reconcile(self.discover(workspaces, recursive=False),
                                          rpc, state, apply=apply,
                                          host_name=self.host_name, known_paths=[str(nested)])

                approved = known_sync(False)["catalogDigest"]
                if change == "missing root":
                    shutil.rmtree(nested)
                elif change == "missing Git metadata":
                    shutil.rmtree(nested / ".git")
                elif change == "replaced repository":
                    nested.rename(Path(directory) / "original-repository")
                    init_git(nested)
                elif change == "replaced root directory":
                    # The same Git directory moved into a new root directory.
                    nested.rename(Path(directory) / "original-root")
                    nested.mkdir()
                    (Path(directory) / "original-root" / ".git").rename(nested / ".git")
                elif change == "work tree redirected":
                    (Path(directory) / "elsewhere").mkdir()
                    git(nested, "config", "core.worktree", str(Path(directory) / "elsewhere"))
                elif change == "bare repository":
                    git(nested, "config", "core.bare", "true")
                elif change == "replaced symlinked Git directory":
                    # Same symlink and the same resolved path, but another repository.
                    metadata.rename(Path(directory) / "original-Git-metadata")
                    init_git(Path(directory) / "other")
                    (Path(directory) / "other" / ".git").rename(metadata)
                elif change == "symlinked Git marker retargeted":
                    # Same .git symlink; the marker it names now selects another repository.
                    with marker.open("w") as output:
                        output.write("gitdir: " + str(Path(directory) / "second" / ".git") + "\n")
                elif change == "linked Git marker retargeted":
                    other = Path(directory) / "other-worktree"
                    git(upstream, "worktree", "add", "-q", "--detach", str(other))
                    # Rewrite in place: same inode, only the named Git directory differs.
                    with (nested / ".git").open("w") as output:
                        output.write((other / ".git").read_text())
                elif change == "replaced linked Git directory":
                    # Same marker content, but the named Git directory is a copy.
                    admin = Path((nested / ".git").read_text().removeprefix("gitdir: ").strip())
                    shutil.copytree(admin, admin.with_name("copy"), symlinks=True)
                    admin.rename(admin.with_name("original"))
                    admin.with_name("copy").rename(admin)
                else:
                    repo = next(repo for repo in rpc.repos if repo["path"] == str(nested))
                    repo["projectGroupId"] = None
                rpc.calls.clear()
                with mock.patch.dict(os.environ, {"SUBYARD_ORCA_REGISTRATION_SCOPE": approved}):
                    report = known_sync(True)
                self.assertFalse(report["ready"])
                self.assertIn("changed while the command ran", " ".join(report["errors"]))
                self.assertFalse(any(method not in ("repo.list", "projectGroup.list", "folderWorkspace.list")
                                     for method, _ in rpc.calls))

    def test_unobservable_root_is_reported_without_losing_the_catalog_digest(self):
        import discovery
        init_git(self.root)
        broken = project(self.workspaces, "broken-id", "Broken")
        init_git(broken)
        (broken / ".git" / "config").write_text("[core\n")
        report = self.run_sync()
        self.assertRegex(report.get("catalogDigest", ""), "^[0-9a-f]{64}$")
        self.assertIn("Git root could not be verified: " + str(broken), report["errors"])
        self.assertEqual([str(self.root)], [repo["path"] for repo in self.rpc.repos])
        with mock.patch.object(discovery.subprocess, "run", side_effect=FileNotFoundError("git")):
            report = self.run_sync(apply=False)
        self.assertRegex(report.get("catalogDigest", ""), "^[0-9a-f]{64}$")
        self.assertIn("Git root could not be verified: " + str(self.root), report["errors"])

    def test_approved_binding_survives_ordinary_project_activity(self):
        for recursive in (True, False):
            with self.subTest(recursive=recursive), tempfile.TemporaryDirectory(dir="/tmp") as directory:
                workspaces = Path(directory) / "workspaces"
                state = Path(directory) / "state"
                root = project(workspaces)
                nested = root / "nested"
                upstream = Path(directory) / "upstream.git"
                init_git(nested, commit=True)
                git(Path(directory), "init", "-q", "--bare", str(upstream))
                git(upstream, "config", "uploadpack.allowFilter", "true")
                git(nested, "push", "-q", str(upstream), "HEAD:refs/heads/shared")
                rpc = Catalog()
                self.assertTrue(self.reconcile(self.discover(workspaces), rpc, state)["ready"])

                def sync(apply):
                    return self.reconcile(self.discover(workspaces, recursive=recursive),
                                          rpc, state, apply=apply, host_name=self.host_name,
                                          known_paths=None if recursive else [str(nested)])

                approved = sync(False)["catalogDigest"]
                (root / "notes.txt").write_text("root work\n")
                (nested / "change.txt").write_text("nested work\n")
                git(nested, "add", "change.txt")
                git(nested, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
                    "commit", "-q", "-m", "Work")
                git(nested, "branch", "feature")
                git(nested, "remote", "add", "origin", str(upstream))
                git(nested, "fetch", "-q", "origin")
                git(nested, "push", "-q", "-u", "origin", "HEAD:refs/heads/topic")
                git(nested, "branch", "--set-upstream-to", "origin/shared", "feature")
                git(nested, "config", "core.abbrev", "12")
                git(nested, "fetch", "-q", "--filter=blob:none", "origin")
                (nested / "sparse").mkdir()
                git(nested, "sparse-checkout", "set", "sparse")
                # Include keys may embed credentials; they never enter the binding.
                git(nested, "config", "includeIf.hasconfig:remote.*.url:"
                    "https://user:secret@example.invalid/r.path", "included")
                git(nested, "config", "include.path", "included")
                self.assertIn("repositoryformatversion = 1", (nested / ".git" / "config").read_text())
                rpc.calls.clear()
                with mock.patch.dict(os.environ, {"SUBYARD_ORCA_REGISTRATION_SCOPE": approved}):
                    report = sync(True)
                self.assertTrue(report["ready"], report["errors"])
                self.assertEqual(report["catalogDigest"], approved)
                self.assertNotIn("changed while the command ran", " ".join(report["errors"]))

    def test_exact_scope_does_not_prune_record_appearing_after_first_write(self):
        self.assertTrue(self.run_sync()["ready"])
        self.host_name = "renamed-host"
        approved = self.run_sync(apply=False)["catalogDigest"]
        new_record = {"id": "newly-appeared", "path": str(self.root / "missing-new"),
                      "kind": "git", "projectGroupId": self.rpc.groups[0]["id"]}
        def appeared(method, _):
            if method == "projectGroup.update":
                self.rpc.repos.append(new_record)
        self.rpc.after = appeared
        with mock.patch.dict(os.environ, {"SUBYARD_ORCA_REGISTRATION_SCOPE": approved}):
            report = self.run_sync()
        self.assertFalse(report["ready"])
        self.assertIn("changed while the command ran", " ".join(report["errors"]))
        self.assertIn(new_record, self.rpc.repos)
        self.assertFalse(any(method == "repo.rm" and params["repo"] == "id:newly-appeared"
                             for method, params in self.rpc.calls))

    def test_exact_scope_does_not_prune_checkout_lost_after_first_write(self):
        for drift in ("retargeted record", "directory removed"):
            with self.subTest(drift=drift):
                self.setUp()
                self.assertTrue(self.run_sync()["ready"])
                self.host_name = "renamed-host"
                existing = self.root / "existing"
                existing.mkdir()
                record = {"id": "not-approved", "path": str(existing), "kind": "git",
                          "projectGroupId": self.rpc.groups[0]["id"]}
                self.rpc.repos.append(record)
                approved = self.run_sync(apply=False)["catalogDigest"]

                def lose_checkout(method, _):
                    if method == "projectGroup.update":
                        if drift == "retargeted record":
                            record["path"] = str(self.root / "missing-new")
                        else:
                            existing.rmdir()

                self.rpc.after = lose_checkout
                with mock.patch.dict(os.environ, {"SUBYARD_ORCA_REGISTRATION_SCOPE": approved}):
                    applied = self.run_sync()
                self.assertIn("the Orca project list changed while the command ran; run it again", applied["errors"])
                self.assertIn(record, self.rpc.repos)

    def test_known_root_disappearing_during_binding_observation_fails_before_writes(self):
        scan = self.discover(self.workspaces, recursive=False)
        self.root.rmdir()
        report = self.reconcile(scan, self.rpc, self.state)
        self.assertFalse(report["ready"])
        self.assertIn("root disappeared during observation", " ".join(report["errors"]))
        self.assertFalse(any(method not in ("repo.list", "projectGroup.list", "folderWorkspace.list")
                             for method, _ in self.rpc.calls))

    def fill_catalog(self, total):
        # Catalog-only rows: admission regressions create no mass Git fixtures.
        self.rpc.repos.extend({"id": "manual-" + str(index), "path": "/manual/" + str(index),
                               "kind": "folder", "executionHostId": "remote"}
                              for index in range(len(self.rpc.repos), total))

    def test_admission_rechecks_growth_after_the_cached_catalog_read(self):
        self.assertTrue(self.run_sync()["ready"])
        self.fill_catalog(999)
        init_git(self.root / "new-checkout")
        original = self.rpc.call
        reads = 0

        def changed(method, params=None, **kwargs):
            nonlocal reads
            result = original(method, params, **kwargs)
            if method == "repo.list":
                reads += 1
                if reads == 1:
                    self.fill_catalog(1000)
            return result

        self.rpc.call = changed
        self.rpc.calls.clear()
        report = self.run_sync()
        self.assertEqual(1, report["deferred"])
        self.assertEqual(1000, len(self.rpc.repos))
        self.assertFalse(any(method == "repo.add" for method, _ in self.rpc.calls))

    def test_definitely_rejected_add_does_not_reserve_capacity(self):
        self.assertTrue(self.run_sync()["ready"])
        self.fill_catalog(999)
        rejected = self.root / "a-rejected"
        accepted = self.root / "b-accepted"
        init_git(rejected)
        init_git(accepted)
        original = self.rpc.call

        def reject_one(method, params=None, before_send=None):
            if method == "repo.add" and params["path"] == str(rejected):
                before_send(self.rpc.runtime_id)
                raise self.error("request rejected")
            return original(method, params, before_send=before_send)

        self.rpc.call = reject_one
        report = self.run_sync()
        self.assertFalse(report["ready"])
        self.assertEqual(1000, len(self.rpc.repos))
        self.assertIn(str(accepted), [repo["path"] for repo in self.rpc.repos])
        self.assertNotIn(str(rejected), [repo["path"] for repo in self.rpc.repos])
        self.assertEqual(1, report["deferred"])
        self.rpc.call = original
        self.rpc.repos = [repo for repo in self.rpc.repos if repo["path"] != str(accepted)]
        shutil.rmtree(accepted)
        self.assertTrue(self.run_sync()["ready"])
        self.assertIn(str(rejected), [repo["path"] for repo in self.rpc.repos])

    def test_admission_stops_at_1000_and_existing_records_remain_repairable(self):
        self.fill_catalog(999)
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual(1000, len(self.rpc.repos))
        existing = self.rpc.repos[-1]
        existing.update(displayName="My project", sessionIds=["saved-session"])
        existing_id = existing["id"]
        init_git(self.root)
        init_git(self.root / "new-checkout")
        self.rpc.calls.clear()
        report = self.run_sync()
        self.assertFalse(report["ready"])
        self.assertEqual(1, report["deferred"])
        self.assertIn("admission limit reached", " ".join(report["errors"]))
        self.assertEqual(1000, len(self.rpc.repos))
        self.assertFalse(any(method in ("repo.add", "repo.rm") for method, _ in self.rpc.calls))
        self.assertEqual((existing_id, "My project", ["saved-session"], "git"),
                         tuple(existing[key] for key in ("id", "displayName", "sessionIds", "kind")))
        # A pre-existing over-cap catalog is retained, too.
        self.rpc.repos.append({"id": "outside-limit", "path": "/manual/outside", "kind": "folder"})
        self.rpc.repos[-2]["externalWorktreeVisibility"] = "show"
        self.assertFalse(self.run_sync()["ready"])
        self.assertEqual(1001, len(self.rpc.repos))
        self.assertEqual("hide", existing["externalWorktreeVisibility"])

    def test_at_capacity_no_new_project_group_or_add_intent_is_created(self):
        self.fill_catalog(1000)
        before = copy.deepcopy(self.rpc.repos)
        report = self.run_sync()
        self.assertFalse(report["ready"])
        self.assertEqual(1, report["deferred"])
        self.assertEqual(before, self.rpc.repos)
        self.assertEqual([], self.rpc.groups)
        self.assertEqual({}, self.sidecar()["projects"]["sample-id"]["pending_repos"])
        self.assertTrue(all(method.endswith(".list") for method, _ in self.rpc.calls))
        self.assertEqual(1, self.run_sync(apply=False)["deferred"])

    def test_pending_unknown_add_reserves_the_last_slot_across_projects(self):
        project(self.workspaces, "other-id", "Other")
        self.fill_catalog(999)
        original = self.rpc.call
        requests = []

        def delayed(method, params=None, before_send=None):
            if method == "repo.add":
                before_send(self.rpc.runtime_id)
                requests.append(params)
                raise self.error("lost response", unknown=True)
            return original(method, params, before_send=before_send)

        self.rpc.call = delayed
        report = self.run_sync()
        self.assertFalse(report["ready"])
        self.assertEqual(1, len(requests))
        self.assertEqual(1, report["deferred"])
        self.assertFalse(self.run_sync()["ready"])
        self.assertEqual(1, len(requests))
        # The old service can no longer finish the unknown request.
        self.rpc.runtime_id = "runtime-2"
        self.rpc.call = original
        report = self.run_sync()
        self.assertFalse(report["ready"])
        self.assertEqual(1000, len(self.rpc.repos))
        self.assertEqual(1, report["registered"])
        self.assertEqual(1, report["deferred"])

    def test_cap_deferral_does_not_suppress_safe_pruning_and_next_sync_admits(self):
        gone = self.prepare_missing_repo()
        init_git(self.root / "new-checkout")
        self.fill_catalog(1000)
        report = self.run_sync()
        self.assertFalse(report["ready"])
        self.assertNotIn(gone["id"], [repo["id"] for repo in self.rpc.repos])
        self.assertEqual(999, len(self.rpc.repos))
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual(1000, len(self.rpc.repos))

    def test_cap_rejections_reuse_catalog_and_skip_per_root_git_probes(self):
        from discovery import Root
        from reconcile import verify_root
        self.assertTrue(self.run_sync()["ready"])
        self.fill_catalog(1000)
        scan = self.discover(self.workspaces)
        for index in range(10):
            path = self.root / ("new-" + str(index))
            init_git(path)
            scan.projects[0].roots.append(Root(str(path), "New", "git"))
        self.rpc.calls.clear()
        with mock.patch("reconcile.verify_root", wraps=verify_root) as verify:
            report = self.reconcile(scan, self.rpc, self.state, host_name=self.host_name)
        self.assertEqual(10, report["deferred"])
        self.assertFalse(report["ready"])
        self.assertEqual([str(self.root)], [call.args[0].path for call in verify.call_args_list])
        self.assertEqual(2, sum(method == "repo.list" for method, _ in self.rpc.calls))
        self.assertTrue(all(method in ("repo.list", "projectGroup.list") for method, _ in self.rpc.calls))

    def test_create_exact_names_and_one_group_per_project_id_despite_same_name(self):
        init_git(self.root / "packages/backend")
        other = project(self.workspaces, "other-id")
        report = self.run_sync()
        self.assertTrue(report["ready"], report)
        self.assertEqual((3, 3), (report["registered"], report["total"]))
        self.assertEqual(["Sample / owner-host"] * 2, [g["name"] for g in self.rpc.groups])
        repos = {r["path"]: r for r in self.rpc.repos}
        self.assertEqual("Sample", repos[str(self.root)]["displayName"])
        self.assertEqual("packages/backend", repos[str(self.root / "packages/backend")]["displayName"])
        self.assertEqual(repos[str(self.root)]["projectGroupId"], repos[str(self.root / "packages/backend")]["projectGroupId"])
        self.assertNotEqual(repos[str(self.root)]["projectGroupId"], repos[str(other)]["projectGroupId"])
        before = copy.deepcopy((self.rpc.groups, self.rpc.repos))
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual(before, (self.rpc.groups, self.rpc.repos))
        self.assertEqual(2, len(self.sidecar()["projects"]))

    def test_legacy_group_name_and_host_rename_converge_without_replacing_group(self):
        self.host_name = ""
        self.assertTrue(self.run_sync()["ready"])
        group = self.rpc.groups[0]
        group.update(color="purple", tabOrder=31)
        original = copy.deepcopy(group)
        sidecar = self.sidecar()
        del sidecar["projects"]["sample-id"]["group_name"]
        (self.state / "subyard-registration.json").write_text(json.dumps(sidecar))
        for host in ("owner-host", "renamed-host"):
            self.host_name = host
            self.assertFalse(self.run_sync(apply=False)["ready"])
            self.assertTrue(self.run_sync()["ready"])
            self.assertEqual(dict(original, name="Sample / " + host), group)
            self.rpc.calls.clear()
            self.assertTrue(self.run_sync()["ready"])
            self.assertFalse(any(method == "projectGroup.update" for method, _ in self.rpc.calls))

    def test_group_rename_unknown_response_requires_readback(self):
        self.assertTrue(self.run_sync()["ready"])
        self.host_name = "renamed-host"
        def lost(method, params):
            if method == "projectGroup.update":
                raise self.error("lost response", unknown=True)
        self.rpc.after = lost
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual("Sample / renamed-host", self.rpc.groups[0]["name"])

        original_call = self.rpc.call
        def not_applied(method, params=None, **kwargs):
            if method == "projectGroup.update":
                raise self.error("lost response", unknown=True)
            return original_call(method, params, **kwargs)
        self.rpc.call = not_applied
        self.host_name = "another-host"
        self.assertFalse(self.run_sync()["ready"])

    def test_existing_manual_group_and_names_preserved_while_only_project_repos_move(self):
        group = self.rpc.call("projectGroup.create", {"name": "Manual", "createdFrom": "manual"})["group"]
        self.rpc.groups[0].update(color="purple", tabOrder=31)
        for path in (str(self.root), "/unrelated/project"):
            repo = self.rpc.call("repo.add", {"path": path, "kind": "folder"})["repo"]
            self.rpc.call("repo.update", {"repo": "id:" + repo["id"], "updates": {"displayName": "Manual name", "badgeColor": "orange"}})
            self.rpc.call("projectGroup.moveProject", {"repo": "id:" + repo["id"], "groupId": group["id"], "order": 42})
        before_group = copy.deepcopy(self.rpc.groups[0])
        before_other = copy.deepcopy(self.rpc.repos[1])
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual(before_group, self.rpc.groups[0])
        self.assertEqual(before_other, self.rpc.repos[1])
        self.assertEqual("Manual name", self.rpc.repos[0]["displayName"])
        self.assertEqual("orange", self.rpc.repos[0]["badgeColor"])
        self.assertEqual(42, self.rpc.repos[0]["projectGroupOrder"])
        self.assertNotEqual(group["id"], self.rpc.repos[0]["projectGroupId"])
        self.rpc.groups[1].update(name="Renamed group", color="blue", tabOrder=19)
        self.rpc.repos[0].update(displayName="Renamed root", projectGroupOrder=9)
        self.host_name = "renamed-host"
        before = copy.deepcopy((self.rpc.groups, self.rpc.repos))
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual(before, (self.rpc.groups, self.rpc.repos))

    def test_root_kind_changes_in_place_keep_name_membership_order_sessions(self):
        self.assertTrue(self.run_sync()["ready"])
        original = self.rpc.repos[0]
        original.update(displayName="My root", badgeColor="red", projectGroupOrder=99,
                        sessionIds=["retained-session"], externalWorktreeVisibility="show")
        stable = {k: original[k] for k in ("id", "path", "displayName", "badgeColor", "projectGroupId", "projectGroupOrder", "sessionIds")}
        init_git(self.root)
        self.assertFalse(self.run_sync(apply=False)["ready"])
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual("git", original["kind"])
        self.assertEqual("hide", original["externalWorktreeVisibility"])
        shutil.rmtree(self.root / ".git")
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual("folder", original["kind"])
        self.assertEqual(stable, {k: original[k] for k in stable})

    def test_deleted_records_or_group_recreated_for_existing_directories(self):
        self.assertTrue(self.run_sync()["ready"])
        self.rpc.groups.clear()
        self.rpc.repos.clear()
        self.assertFalse(self.run_sync(apply=False)["ready"])
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual((1, 1), (len(self.rpc.groups), len(self.rpc.repos)))

    def test_stale_paths_and_former_nested_git_remain_with_warning(self):
        init_git(self.root / "nested")
        self.assertTrue(self.run_sync()["ready"])
        before = copy.deepcopy(self.rpc.repos)
        shutil.rmtree(self.root / "nested/.git")
        report = self.run_sync()
        self.assertTrue(report["ready"], report)
        self.assertTrue(report["warnings"])
        self.assertEqual(1, report["total"])
        self.assertEqual(before, self.rpc.repos)
        shutil.rmtree(self.root)
        report = self.run_sync()
        self.assertTrue(report["ready"], report)
        self.assertEqual(0, report["total"])
        self.assertTrue(report["warnings"])
        self.assertEqual(before, self.rpc.repos)
        self.assertFalse(self.root.exists())

    def test_missing_nested_checkout_pruned_but_existing_former_git_retained(self):
        init_git(self.root / "gone")
        init_git(self.root / "former")
        self.assertTrue(self.run_sync()["ready"])
        shutil.rmtree(self.root / "gone")
        shutil.rmtree(self.root / "former/.git")
        before = copy.deepcopy(self.rpc.repos)
        self.assertTrue(self.run_sync(apply=False)["ready"])
        self.assertEqual(before, self.rpc.repos)
        report = self.reconcile(self.discover(self.workspaces, recursive=False),
                                self.rpc, self.state, known_paths=[])
        self.assertTrue(report["ready"], report)
        self.assertEqual([str(self.root), str(self.root / "former")], [r["path"] for r in self.rpc.repos])
        self.assertTrue(report["warnings"])
        self.assertTrue((self.root / "former").is_dir())
        self.assertTrue(self.run_sync()["ready"])

    def test_removed_project_prunes_owned_records_and_empty_group(self):
        init_git(self.root / "nested")
        self.assertTrue(self.run_sync()["ready"])
        shutil.rmtree(self.root.parent)
        report = self.run_sync()
        self.assertTrue(report["ready"], report)
        self.assertEqual([], self.rpc.repos)
        self.assertEqual([], self.rpc.groups)
        self.assertEqual({}, self.sidecar()["projects"])

    def test_failed_empty_group_delete_remains_pending_in_read_only_status(self):
        self.assertTrue(self.run_sync()["ready"])
        group_id = self.rpc.groups[0]["id"]
        shutil.rmtree(self.root.parent)
        original = self.rpc.call

        def fail_delete(method, params=None, **kwargs):
            if method == "projectGroup.delete":
                raise self.error("group deletion rejected")
            return original(method, params, **kwargs)

        self.rpc.call = fail_delete
        self.assertFalse(self.run_sync()["ready"])
        self.assertEqual([], self.rpc.repos)
        self.assertEqual(group_id, self.sidecar()["projects"]["sample-id"]["group_id"])
        before = self.sidecar()
        self.rpc.calls.clear()
        report = self.run_sync(apply=False)
        self.assertFalse(report["ready"])
        self.assertFalse(report["cleanupReady"])
        self.assertEqual([], report["errors"])
        self.assertEqual([], report["warnings"])
        self.assertEqual([{"projectId": "sample-id", "path": str(self.root), "groupId": group_id,
                           "repoId": None, "removedProject": True,
                           "reason": "project group removal is pending", "nextAction": "Retry Orca sync",
                       "retention": "pending"}],
                         report["cleanup"])
        self.assertEqual(before, self.sidecar())
        self.assertTrue(all(method in ("repo.list", "projectGroup.list", "folderWorkspace.list")
                            for method, _ in self.rpc.calls))
        self.rpc.call = original
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual([], self.rpc.groups)
        self.assertEqual({}, self.sidecar()["projects"])

    def test_missing_unconfirmed_ungrouped_checkouts_are_retained(self):
        self.assertTrue(self.run_sync()["ready"])
        path = self.root / ".build/cleanup-trial/checkout"
        init_git(path)
        repo = self.rpc.call("repo.add", {"path": str(path), "kind": "git"})["repo"]
        # Legacy or interrupted registration has no managed membership.
        # Neither the discovery inventory nor sidecar knows this root.
        retained = []
        for label, changes in (
                ("manual", {"projectGroupId": "manual"}),
                ("unknown-group", {"projectGroupId": "unknown"}),
                ("remote", {"executionHostId": "remote"}),
                ("connected", {"connectionId": "remote"}),
                ("folder", {"kind": "folder"}),
                ("saved", {})):
            record = dict(repo, id=label, path=str(path / label), **changes)
            self.rpc.repos.append(record)
            retained.append(copy.deepcopy(record))
        self.rpc.snapshots = [{"worktree": "saved::/old/worktree", "tabs": [{"id": "saved"}]}]
        shutil.rmtree(path)
        before = copy.deepcopy(self.rpc.repos)
        self.assertTrue(self.run_sync(apply=False)["ready"])
        self.assertEqual(before, self.rpc.repos)
        report = self.reconcile(self.discover(self.workspaces, recursive=False),
                                self.rpc, self.state, known_paths=[])
        self.assertTrue(report["ready"], report)
        self.assertEqual(before, self.rpc.repos)
        self.assertTrue(any(item["repoId"] == repo["id"]
                            and item["reason"] == "legacy repository identity is unconfirmed"
                            for item in report["cleanup"]))
        self.assertFalse(any(method == "repo.rm" for method, _ in self.rpc.calls))

    def test_confirmed_identity_is_saved_before_naming_and_membership_failure(self):
        for method in ("repo.update", "projectGroup.moveProject"):
            with self.subTest(method=method):
                self.rpc = Catalog()
                self.state = Path(self.tmp.name) / method
                original = self.rpc.call

                def fail_write(current, params=None, **kwargs):
                    if current == method:
                        repo = self.rpc.repos[0]
                        self.assertEqual(repo["id"], self.sidecar()["projects"]["sample-id"]
                                         ["confirmed_repos"][str(self.root)])
                        raise self.error("write rejected")
                    return original(current, params, **kwargs)

                self.rpc.call = fail_write
                self.assertFalse(self.run_sync()["ready"])
                repo = self.rpc.repos[0]
                self.assertEqual(repo["id"], self.sidecar()["projects"]["sample-id"]
                                 ["confirmed_repos"][str(self.root)])
                self.rpc.call = original
                self.assertTrue(self.run_sync()["ready"])

    def test_removed_confirmed_ungrouped_project_and_absent_group_are_pruned(self):
        for absent_group in (False, True):
            with self.subTest(absent_group=absent_group):
                self.rpc = Catalog()
                self.state = Path(self.tmp.name) / str(absent_group)
                if not self.root.exists():
                    self.root = project(self.workspaces)
                self.assertTrue(self.run_sync()["ready"])
                self.rpc.repos[0]["projectGroupId"] = None
                if absent_group:
                    self.rpc.groups.clear()
                shutil.rmtree(self.root.parent)
                before = self.sidecar()
                report = self.run_sync(apply=False)
                self.assertFalse(report["ready"])
                self.assertEqual("repository removal is pending", report["cleanup"][0]["reason"])
                self.assertEqual([], report["warnings"])
                self.assertEqual(before, self.sidecar())
                self.assertTrue(self.run_sync()["ready"])
                self.assertEqual([], self.rpc.repos)
                self.assertEqual([], self.rpc.groups)
                self.assertEqual({}, self.sidecar()["projects"])
                self.assertTrue(self.run_sync()["ready"])

    def test_removed_project_failed_hook_keeps_identity_for_later_sync(self):
        init_git(self.root / "nested")
        self.assertTrue(self.run_sync()["ready"])
        for repo in self.rpc.repos:
            repo["projectGroupId"] = None
        shutil.rmtree(self.root.parent)
        original = self.rpc.call
        remaining = self.rpc.repos[1]

        def fail_second(method, params=None, **kwargs):
            if method == "repo.rm" and params["repo"] == "id:" + remaining["id"]:
                raise self.error("removal rejected")
            return original(method, params, **kwargs)

        self.rpc.call = fail_second
        report = self.run_sync()
        self.assertFalse(report["ready"])
        self.assertEqual(remaining["id"],
                         self.sidecar()["projects"]["sample-id"]["confirmed_repos"][remaining["path"]])
        self.assertEqual(remaining["id"], report["cleanup"][0]["repoId"])
        self.rpc.call = original
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual({}, self.sidecar()["projects"])

    def test_replacement_appearing_after_remove_keeps_original_identity_across_retries(self):
        self.assertTrue(self.run_sync()["ready"])
        original = copy.deepcopy(self.rpc.repos[0])
        replacement = dict(original, id="replacement", projectGroupId=None)
        shutil.rmtree(self.root.parent)

        def replace_after_remove(method, params):
            if method == "repo.rm" and params["repo"] == "id:" + original["id"]:
                self.rpc.repos.append(replacement)

        self.rpc.after = replace_after_remove
        for apply in (True, True, False, True):
            report = self.run_sync(apply=apply)
            self.assertFalse(report["ready"])
            self.assertEqual([replacement], self.rpc.repos)
            self.assertEqual(original["id"], self.sidecar()["projects"]["sample-id"]
                             ["confirmed_repos"][original["path"]])
            self.assertEqual("repository identity changed", report["cleanup"][0]["reason"])
        self.assertEqual(["id:" + original["id"]],
                         [params["repo"] for method, params in self.rpc.calls if method == "repo.rm"])

    def test_delayed_replacement_during_partial_cleanup_keeps_original_identity(self):
        init_git(self.root / "nested")
        self.assertTrue(self.run_sync()["ready"])
        original, held = copy.deepcopy(self.rpc.repos)
        self.hold_with_ambiguous_terminal(held)
        shutil.rmtree(self.root.parent)
        self.assertFalse(self.run_sync()["ready"])
        self.assertEqual(original["id"], self.sidecar()["projects"]["sample-id"]
                         ["confirmed_repos"][original["path"]])
        replacement = dict(original, id="delayed-replacement", projectGroupId=None)
        self.rpc.repos.append(replacement)
        self.rpc.snapshots.clear()
        self.rpc.terminals.clear()
        for apply in (True, False, True):
            report = self.run_sync(apply=apply)
            self.assertFalse(report["ready"])
            self.assertEqual([replacement], self.rpc.repos)
            self.assertEqual("repository identity changed", report["cleanup"][0]["reason"])
            self.assertEqual(original["id"], self.sidecar()["projects"]["sample-id"]
                             ["confirmed_repos"][original["path"]])

    def test_removed_project_recovers_interrupted_group_creation_without_recreating(self):
        from state import StateError

        def interrupted(method, params):
            if method == "projectGroup.create":
                raise StateError("interrupted create")

        # Leave the native group and fsynced intent at the interrupted boundary.
        self.rpc.after = interrupted
        self.assertFalse(self.run_sync()["ready"])
        self.assertIn("pending_group", self.sidecar()["projects"]["sample-id"])
        self.rpc.after = None
        shutil.rmtree(self.root.parent)
        self.rpc.calls.clear()
        before = self.sidecar()
        report = self.run_sync(apply=False)
        self.assertFalse(report["ready"])
        self.assertFalse(report["cleanupReady"])
        self.assertEqual("project group creation identity is pending", report["cleanup"][0]["reason"])
        self.assertEqual(before, self.sidecar())
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual([], self.rpc.groups)
        self.assertEqual({}, self.sidecar()["projects"])
        self.assertFalse(any(method in ("projectGroup.create", "projectGroup.update") for method, _ in self.rpc.calls))

    def test_removed_project_pending_intents_settle_only_after_runtime_recovery(self):
        self.assertTrue(self.run_sync()["ready"])
        self.rpc.groups.clear()
        self.rpc.repos.clear()
        data = self.sidecar()
        entry = data["projects"]["sample-id"]
        entry.pop("group_id")
        entry["pending_group"] = {"before_ids": [], "runtime_id": self.rpc.runtime_id, "name": "Sample"}
        entry["pending_repos"][str(self.root / "pending")] = {
            "before_ids": [], "runtime_id": self.rpc.runtime_id, "name": "pending"}
        (self.state / "subyard-registration.json").write_text(json.dumps(data))
        shutil.rmtree(self.root.parent)
        for apply in (False, True):
            report = self.run_sync(apply=apply)
            self.assertFalse(report["ready"])
            self.assertEqual(2, len(report["cleanup"]))
            self.assertIn("pending_group", self.sidecar()["projects"]["sample-id"])
        self.rpc.runtime_id = "recovered-runtime"
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual({}, self.sidecar()["projects"])
        self.assertTrue(self.run_sync()["ready"])

    def test_removed_project_ambiguous_pending_group_remains_visible_and_retained(self):
        from state import StateError

        def interrupted(method, params):
            if method == "projectGroup.create":
                raise StateError("interrupted create")

        self.rpc.after = interrupted
        self.assertFalse(self.run_sync()["ready"])
        self.rpc.after = None
        self.rpc.groups.append(dict(self.rpc.groups[0], id="ambiguous-group"))
        shutil.rmtree(self.root.parent)
        before = self.sidecar()
        groups = copy.deepcopy(self.rpc.groups)
        self.rpc.calls.clear()
        report = self.run_sync()
        self.assertFalse(report["ready"])
        self.assertFalse(report["cleanupReady"])
        self.assertIn("Ambiguous pending Orca group identity", " ".join(report["errors"]))
        self.assertEqual("project group creation identity is pending", report["cleanup"][0]["reason"])
        self.assertEqual(before, self.sidecar())
        self.assertEqual(groups, self.rpc.groups)
        self.assertFalse(any(method == "projectGroup.delete" for method, _ in self.rpc.calls))

    def hold_with_ambiguous_terminal(self, repo):
        # A saved PTY attributed to another record makes the close undetermined.
        self.rpc.snapshots = [{"worktree": repo["id"] + "::/saved",
                               "tabs": [{"id": "saved", "ptyId": "shared"}]}]
        self.rpc.terminals = [{"ptyId": "shared", "worktreeId": "other::/other", "handle": "other",
                               "executionHostId": "local", "connected": True}]

    def test_empty_group_does_not_erase_retained_removed_project_identity(self):
        self.assertTrue(self.run_sync()["ready"])
        repo = self.rpc.repos[0]
        repo["projectGroupId"] = None
        self.hold_with_ambiguous_terminal(repo)
        shutil.rmtree(self.root.parent)
        report = self.run_sync()
        self.assertFalse(report["ready"])
        self.assertTrue(report["settled"])
        self.assertEqual([], self.rpc.groups)
        self.assertEqual(repo["id"], self.sidecar()["projects"]["sample-id"]
                         ["confirmed_repos"][repo["path"]])
        self.assertEqual("session identity is ambiguous; repository is retained", report["cleanup"][0]["reason"])
        self.assertEqual("protected", report["cleanup"][0]["retention"])
        self.assertEqual(1, len(self.rpc.snapshots[0]["tabs"]))
        self.assertFalse(any(method in ("session.tabs.close", "terminal.close", "terminal.stopExact")
                             for method, _ in self.rpc.calls))
        before = self.sidecar()
        self.assertFalse(self.run_sync(apply=False)["ready"])
        self.assertEqual(before, self.sidecar())
        self.rpc.terminals.clear()
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual({}, self.sidecar()["projects"])

    def test_removed_confirmed_identity_excludes_replacement_foreign_and_remote(self):
        for changes, reason in (({"id": "replacement"}, "repository identity changed"),
                                ({"projectGroupId": "manual"}, "repository belongs to another project group"),
                                ({"executionHostId": "remote"}, "repository belongs to another execution host"),
                                ({"connectionId": "remote"}, "repository belongs to another execution host"),
                                ({"path": "/manual/moved"}, "repository path changed")):
            with self.subTest(changes=changes):
                self.rpc = Catalog()
                self.state = Path(self.tmp.name) / reason / next(iter(changes))
                if not self.root.exists():
                    self.root = project(self.workspaces)
                self.assertTrue(self.run_sync()["ready"])
                self.rpc.repos[0].update(changes)
                before = copy.deepcopy(self.rpc.repos)
                shutil.rmtree(self.root.parent)
                report = self.run_sync()
                self.assertFalse(report["ready"])
                self.assertEqual(before, self.rpc.repos)
                self.assertEqual(reason, report["cleanup"][0]["reason"])
                self.assertIn("sample-id", self.sidecar()["projects"])

    def test_removed_legacy_ungrouped_known_paths_are_pruned(self):
        init_git(self.root / "nested")
        self.assertTrue(self.run_sync()["ready"])
        data = self.sidecar()
        del data["projects"]["sample-id"]["confirmed_repos"]
        (self.state / "subyard-registration.json").write_text(json.dumps(data))
        for repo in self.rpc.repos:
            repo["projectGroupId"] = None
        shutil.rmtree(self.root.parent)
        report = self.run_sync(apply=False)
        self.assertFalse(report["ready"])
        self.assertEqual(2, len(report["cleanup"]))
        self.assertEqual({"repository removal is pending"}, {item["reason"] for item in report["cleanup"]})
        self.assertEqual(data, self.sidecar())
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual([], self.rpc.repos)
        self.assertEqual({}, self.sidecar()["projects"])
        self.assertTrue(self.run_sync()["ready"])

    def test_legacy_unremembered_missing_path_retains_manual_diagnostic(self):
        self.assertTrue(self.run_sync()["ready"])
        repo = self.rpc.call("repo.add", {"path": str(self.root / "unknown"), "kind": "git"})["repo"]
        shutil.rmtree(self.root.parent)
        for apply in (False, True, True):
            report = self.run_sync(apply=apply)
            self.assertFalse(report["ready"])
            detail = next(item for item in report["cleanup"] if item["repoId"] == repo["id"])
            self.assertEqual("legacy repository identity is unconfirmed", detail["reason"])
            self.assertIn("in Orca", detail["nextAction"])
            self.assertIn(repo, self.rpc.repos)
            self.assertIn("sample-id", self.sidecar()["projects"])

    def test_removed_legacy_pending_add_pins_native_identity_before_failed_remove(self):
        self.assertTrue(self.run_sync()["ready"])
        data = self.sidecar()
        del data["projects"]["sample-id"]["confirmed_repos"]
        pending_path = str(self.root / "pending")
        data["projects"]["sample-id"]["pending_repos"][pending_path] = {
            "before_ids": [self.rpc.repos[0]["id"]], "name": "pending", "runtime_id": self.rpc.runtime_id}
        (self.state / "subyard-registration.json").write_text(json.dumps(data))
        pending = self.rpc.call("repo.add", {"path": pending_path, "kind": "git"})["repo"]
        self.rpc.repos[0]["projectGroupId"] = None
        shutil.rmtree(self.root.parent)
        original = self.rpc.call

        def fail_remove(method, params=None, **kwargs):
            if method == "repo.rm" and params["repo"] == "id:" + pending["id"]:
                self.assertEqual(pending["id"], self.sidecar()["projects"]["sample-id"]
                                 ["confirmed_repos"][pending_path])
                raise self.error("removal rejected")
            return original(method, params, **kwargs)

        self.rpc.call = fail_remove
        self.assertFalse(self.run_sync()["ready"])
        self.assertIn(pending_path, self.sidecar()["projects"]["sample-id"]["pending_repos"])
        self.rpc.call = original
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual({}, self.sidecar()["projects"])

    def test_remove_rechecks_new_sessions_and_identity_at_send_boundary(self):
        for change in ("saved", "live", "path", "group", "remote", "runtime", "directory"):
            with self.subTest(change=change):
                self.rpc = Catalog()
                self.state = Path(self.tmp.name) / ("send-" + change)
                if not self.root.exists():
                    self.root = project(self.workspaces)
                self.assertTrue(self.run_sync()["ready"])
                repo = self.rpc.repos[0]
                shutil.rmtree(self.root.parent)
                original = self.rpc.call

                def changed(method, params=None, before_send=None):
                    if method == "repo.rm":
                        if change == "saved":
                            self.rpc.snapshots = [{"worktree": repo["id"] + "::/saved", "tabs": [{"id": "saved"}]}]
                        elif change == "live":
                            self.rpc.terminals = [{"ptyId": "new-live", "worktreeId": repo["id"] + "::/live",
                                                   "executionHostId": "local", "connected": True}]
                        elif change == "path":
                            repo["path"] = "/manual/moved"
                        elif change == "group":
                            repo["projectGroupId"] = "manual"
                        elif change == "remote":
                            repo["executionHostId"] = "remote"
                        elif change == "runtime":
                            self.rpc.runtime_id = "new-runtime"
                        else:
                            self.root.mkdir(parents=True)
                    return original(method, params, before_send=before_send)

                self.rpc.call = changed
                report = self.run_sync()
                self.assertFalse(report["ready"])
                self.assertIn(repo, self.rpc.repos)
                self.assertIn("sample-id", self.sidecar()["projects"])
                self.assertFalse(any(method == "repo.rm" for method, _ in self.rpc.calls))

    def test_confirmed_identity_state_validation_is_strict(self):
        self.assertTrue(self.run_sync()["ready"])
        before = self.sidecar()
        invalid = (["repo"], {str(self.root): ""}, {str(self.root): 1},
                   {str(self.root / "../outside"): "repo"}, {"/elsewhere": "repo"},
                   {str(self.root): "repo", str(self.root / "nested"): "repo"})
        for confirmed in invalid:
            with self.subTest(confirmed=confirmed):
                data = copy.deepcopy(before)
                data["projects"]["sample-id"]["confirmed_repos"] = confirmed
                (self.state / "subyard-registration.json").write_text(json.dumps(data))
                self.rpc.calls.clear()
                report = self.run_sync()
                self.assertFalse(report["ready"])
                self.assertIn("state is unavailable or invalid", " ".join(report["errors"]))
                self.assertEqual([], self.rpc.calls)

    def test_cleanup_preserves_session_tabs_manual_and_remote_records(self):
        init_git(self.root / "gone")
        self.assertTrue(self.run_sync()["ready"])
        repo = self.rpc.repos[1]
        # A disconnected tab on another worktree still belongs to this repo.
        self.rpc.snapshots = [{"worktree": repo["id"] + "::/old/worktree", "tabs": [{"id": "saved"}]}]
        for changes in ({"id": "manual", "projectGroupId": "manual", "path": str(self.root / "manual")},
                        {"id": "outside", "path": str(self.root) + "-outside"},
                        {"id": "remote", "executionHostId": "remote"},
                        {"id": "manual-folder", "path": str(self.root / "manual-folder"), "kind": "folder"}):
            self.rpc.repos.append(dict(repo, **changes))
        shutil.rmtree(self.root / "gone")
        before = copy.deepcopy(self.rpc.repos)
        report = self.run_sync()
        self.assertTrue(report["ready"], report)
        self.assertEqual(before, self.rpc.repos)
        self.assertTrue(any("session tabs" in warning for warning in report["warnings"]))
        self.rpc.snapshots.clear()
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual(before[:1] + before[2:], self.rpc.repos)

    def pending_terminal_snapshot(self, repo):
        return {"worktree": repo["id"] + "::" + repo["path"], "tabs": [{
            "id": "saved-terminal", "type": "terminal", "status": "pending-handle",
            "terminal": None, "ptyId": "old-pty",
        }]}

    def test_missing_checkout_with_stale_terminal_layout_is_pruned(self):
        repo = self.prepare_missing_repo()
        self.rpc.snapshots = [self.pending_terminal_snapshot(repo)]
        self.assertTrue(self.run_sync(apply=False)["ready"])
        self.assertIn(repo, self.rpc.repos)
        self.assertEqual(1, len(self.rpc.snapshots))
        report = self.run_sync()
        self.assertTrue(report["ready"], report)
        self.assertNotIn(repo, self.rpc.repos)
        self.assertEqual([dict(self.pending_terminal_snapshot(repo), tabs=[])], self.rpc.snapshots)
        closes = [params for method, params in self.rpc.calls if method == "session.tabs.close"]
        self.assertEqual([{"worktree": "id:" + repo["id"] + "::" + repo["path"],
                           "tabId": "saved-terminal", "reason": "user"}], closes)
        methods = [method for method, _ in self.rpc.calls]
        self.assertLess(methods.index("session.tabs.close"), methods.index("repo.rm"))
        census = [params for method, params in self.rpc.calls if method == "terminal.list"]
        self.assertTrue(census)
        self.assertTrue(all(params.get("requireFreshPtyLiveness") is True for params in census))
        self.assertFalse(any("worktree" in params or "handles" in params for params in census))

    def test_cleanup_retains_saved_tabs_without_explicit_stale_terminal_proof(self):
        for index, changes in enumerate((
                {"type": "browser"}, {"type": "editor"}, {"status": "ready"},
                {"terminal": "live-handle"}, {"ptyId": None}, {"status": None},
                {"sessionId": "saved-session"}, {"agentSessionId": "agent-session"},
                {"agentStatus": {"providerSession": "resumable-session"}},
                {"launchDraft": {"command": "retained draft"}},
                {"parentLayout": {"buffersByLeafId": {"leaf": "saved buffer"}}},
                {"parentLayout": {"scrollbackRefsByLeafId": {"leaf": "saved scrollback"}}},
                {"parentLayout": {"chatLeafId": "saved-chat"}}, {"parentLayout": "unknown"},
                {"parentTabId": []}, {"parentTabId": ""})):
            with self.subTest(changes=changes):
                self.rpc = Catalog()
                self.state = Path(self.tmp.name) / ("saved-" + str(index))
                repo = self.prepare_missing_repo()
                snapshot = self.pending_terminal_snapshot(repo)
                snapshot["tabs"][0].update(changes)
                self.rpc.snapshots = [snapshot]
                report = self.run_sync()
                self.assertTrue(report["ready"], report)
                self.assertIn(repo, self.rpc.repos)
                self.assertFalse(any(method in ("session.tabs.close", "terminal.close", "terminal.stopExact")
                                     for method, _ in self.rpc.calls))

    def test_cleanup_retains_stale_layout_for_a_different_worktree(self):
        repo = self.prepare_missing_repo()
        snapshot = self.pending_terminal_snapshot(repo)
        snapshot["worktree"] = repo["id"] + "::/another/worktree"
        self.rpc.snapshots = [snapshot]
        report = self.run_sync()
        self.assertTrue(report["ready"], report)
        self.assertIn(repo, self.rpc.repos)

    def test_cleanup_retains_live_orphan_by_worktree_or_saved_pty(self):
        for index, (pty, worktree) in enumerate((
                ("different-pty", "same"), ("different-pty", "related"), ("old-pty", "other::/elsewhere"))):
            with self.subTest(pty=pty, worktree=worktree):
                self.rpc = Catalog()
                self.state = Path(self.tmp.name) / ("live-" + str(index))
                repo = self.prepare_missing_repo()
                self.rpc.snapshots = [self.pending_terminal_snapshot(repo)]
                key = repo["id"] + "::" + repo["path"] if worktree == "same" else (
                    repo["id"] + "::/linked" if worktree == "related" else worktree)
                self.rpc.terminals = [{"ptyId": pty, "worktreeId": key, "executionHostId": "local",
                                       "connected": True, "orphaned": True}]
                report = self.run_sync()
                self.assertTrue(report["ready"], report)
                self.assertIn(repo, self.rpc.repos)
                self.assertEqual(1, len(self.rpc.snapshots))

    def test_stale_terminal_cleanup_refuses_incomplete_or_invalid_live_inventory(self):
        complete = {"terminals": [], "totalCount": 0, "truncated": False,
                    "hostScope": {"hostIds": ["local"], "omittedHostIds": []}}
        variants = (
            {}, dict(complete, truncated=True), dict(complete, totalCount=1),
            dict(complete, hostScope={"hostIds": [], "omittedHostIds": ["local"]}),
            dict(complete, hostScope={"hostIds": ["local"], "omittedHostIds": ["local"]}),
            dict(complete, terminals=[{"ptyId": "pty", "worktreeId": None,
                                      "executionHostId": "local", "connected": True}], totalCount=1),
        )
        for index, inventory in enumerate(variants):
            with self.subTest(inventory=inventory):
                self.rpc = Catalog()
                self.state = Path(self.tmp.name) / ("incomplete-" + str(index))
                repo = self.prepare_missing_repo()
                self.rpc.snapshots = [self.pending_terminal_snapshot(repo)]
                self.rpc.terminal_inventory = inventory
                report = self.run_sync()
                self.assertFalse(report["ready"], report)
                self.assertIn(repo, self.rpc.repos)
                self.assertFalse(any(method == "repo.rm" for method, _ in self.rpc.calls))

    def test_stale_terminal_cleanup_retains_new_saved_tab_before_removal(self):
        repo = self.prepare_missing_repo()
        self.rpc.snapshots = [self.pending_terminal_snapshot(repo)]
        reads = 0

        def new_saved_tab(method, _):
            nonlocal reads
            if method == "session.tabs.listAll":
                reads += 1
                if reads == 2:
                    self.rpc.snapshots[0]["tabs"].append({"id": "new-browser", "type": "browser"})

        self.rpc.after = new_saved_tab
        report = self.run_sync()
        self.assertTrue(report["ready"], report)
        self.assertEqual(2, reads)
        self.assertIn(repo, self.rpc.repos)

    def test_stale_terminal_cleanup_keeps_record_when_fresh_liveness_fails(self):
        repo = self.prepare_missing_repo()
        self.rpc.snapshots = [self.pending_terminal_snapshot(repo)]
        original = self.rpc.call

        def unavailable(method, params=None, **kwargs):
            if method == "terminal.list":
                raise self.error("fresh terminal liveness unavailable", timed_out=True)
            return original(method, params, **kwargs)

        self.rpc.call = unavailable
        report = self.run_sync()
        self.assertFalse(report["ready"], report)
        self.assertIn(repo, self.rpc.repos)
        self.assertFalse(any(method == "repo.rm" for method, _ in self.rpc.calls))

    def test_stale_terminal_cleanup_refuses_runtime_replaced_after_proof(self):
        repo = self.prepare_missing_repo()
        self.rpc.snapshots = [self.pending_terminal_snapshot(repo)]

        def replaced(method, _):
            if method == "terminal.list":
                self.rpc.runtime_id = "replacement-runtime"

        self.rpc.after = replaced
        report = self.run_sync()
        self.assertFalse(report["ready"], report)
        self.assertIn(repo, self.rpc.repos)
        self.assertIn("Orca cleanup runtime changed; retry sync", report["errors"])
        self.assertFalse(any(method == "repo.rm" for method, _ in self.rpc.calls))

    def test_stale_layout_close_rereads_snapshot_before_sending(self):
        repo = self.prepare_missing_repo()
        self.rpc.snapshots = [self.pending_terminal_snapshot(repo)]

        def new_tab(method, _):
            if method == "terminal.list":
                self.rpc.snapshots[0]["tabs"].append({"id": "new-editor", "type": "editor"})

        self.rpc.after = new_tab
        report = self.run_sync()
        self.assertFalse(report["ready"], report)
        self.assertIn(repo, self.rpc.repos)
        self.assertFalse(any(method in ("session.tabs.close", "repo.rm") for method, _ in self.rpc.calls))

    def test_stale_layout_close_refreshes_liveness_before_sending(self):
        repo = self.prepare_missing_repo()
        self.rpc.snapshots = [self.pending_terminal_snapshot(repo)]
        reads = 0

        def revived(method, _):
            nonlocal reads
            if method == "session.tabs.listAll":
                reads += 1
                if reads == 3:
                    self.rpc.terminals = [{"ptyId": "revived-pty",
                        "worktreeId": repo["id"] + "::" + repo["path"],
                        "executionHostId": "local", "connected": True}]

        self.rpc.after = revived
        report = self.run_sync()
        self.assertFalse(report["ready"], report)
        self.assertIn(repo, self.rpc.repos)
        self.assertFalse(any(method in ("session.tabs.close", "repo.rm") for method, _ in self.rpc.calls))

    def test_stale_layout_closes_each_parent_once_and_keeps_unrelated_tabs(self):
        repo = self.prepare_missing_repo()
        snapshot = self.pending_terminal_snapshot(repo)
        snapshot["tabs"][0]["parentTabId"] = "parent-one"
        snapshot["tabs"].extend([
            dict(snapshot["tabs"][0], id="second-leaf", ptyId="second-pty"),
            dict(snapshot["tabs"][0], id="third-leaf", ptyId="third-pty", parentTabId="parent-two"),
        ])
        other = {"worktree": "unrelated::/checkout", "tabs": [{"id": "kept", "type": "browser"}]}
        self.rpc.snapshots = [snapshot, other]
        report = self.run_sync()
        self.assertTrue(report["ready"], report)
        self.assertNotIn(repo, self.rpc.repos)
        self.assertEqual([], self.rpc.snapshots[0]["tabs"])
        self.assertEqual(other, self.rpc.snapshots[1])
        closes = [params["tabId"] for method, params in self.rpc.calls if method == "session.tabs.close"]
        self.assertEqual(["parent-one", "parent-two"], closes)

    def test_stale_layout_close_unknown_reply_uses_readback_without_retry(self):
        repo = self.prepare_missing_repo()
        self.rpc.snapshots = [self.pending_terminal_snapshot(repo)]

        def lost_reply(method, _):
            if method == "session.tabs.close":
                raise self.error("lost close reply", unknown=True)

        self.rpc.after = lost_reply
        report = self.run_sync()
        self.assertTrue(report["ready"], report)
        self.assertNotIn(repo, self.rpc.repos)
        self.assertEqual(1, sum(method == "session.tabs.close" for method, _ in self.rpc.calls))

    def test_stale_layout_close_requires_confirmed_removal_before_repo_rm(self):
        repo = self.prepare_missing_repo()
        self.rpc.snapshots = [self.pending_terminal_snapshot(repo)]
        original = self.rpc.call

        def refused(method, params=None, before_send=None):
            if method == "session.tabs.close":
                if before_send:
                    before_send(self.rpc.runtime_id)
                self.rpc.calls.append((method, params))
                return {"closed": True, "refused": True}
            return original(method, params, before_send=before_send)

        self.rpc.call = refused
        report = self.run_sync()
        item = next(item for item in report["cleanup"] if item["repoId"] == repo["id"])
        # A definitive refusal keeps the record protected and asks for a manual close.
        self.assertEqual(("Orca refused a session close; repository is retained", "protected", True),
                         (item["reason"], item["retention"], item["attention"]))
        self.assertIn("by hand", item["nextAction"])
        self.assertIn(repo, self.rpc.repos)
        self.assertTrue(self.rpc.snapshots[0]["tabs"])
        self.assertFalse(any(method == "repo.rm" for method, _ in self.rpc.calls))
        self.assertEqual(1, sum(method == "session.tabs.close" for method, _ in self.rpc.calls))

    def test_stale_layout_close_keeps_repo_if_followup_tab_identity_is_invalid(self):
        repo = self.prepare_missing_repo()
        self.rpc.snapshots = [self.pending_terminal_snapshot(repo)]

        def malformed(method, _):
            if method == "session.tabs.close":
                self.rpc.snapshots[0]["tabs"].append("invalid-tab")

        self.rpc.after = malformed
        report = self.run_sync()
        # A tab without identity cannot be addressed exactly: the record stays protected.
        self.assertIn(repo, self.rpc.repos)
        self.assertEqual(("session identity is ambiguous; repository is retained", "protected"),
                         next((item["reason"], item["retention"]) for item in report["cleanup"]
                              if item["repoId"] == repo["id"]))
        self.assertFalse(any(method == "repo.rm" for method, _ in self.rpc.calls))

    def test_timed_out_saved_tab_read_retries_once_and_positive_result_preserves_repo(self):
        repo = self.prepare_missing_repo()
        original_call = self.rpc.call
        deadline = 12345.0
        self.rpc.deadline = deadline
        list_calls = 0
        observed_deadlines = []

        def timeout_then_saved_tab(method, params=None, **kwargs):
            nonlocal list_calls
            if method == "session.tabs.listAll":
                list_calls += 1
                observed_deadlines.append(self.rpc.deadline)
                if list_calls == 1:
                    raise self.error("first read timed out", timed_out=True)
                return {"snapshots": [{"worktree": repo["id"] + "::/old/worktree",
                                       "tabs": [{"id": "saved"}]}]}
            return original_call(method, params, **kwargs)

        self.rpc.call = timeout_then_saved_tab
        report = self.run_sync()
        self.assertTrue(report["ready"], report)
        self.assertEqual(2, list_calls)
        self.assertEqual([deadline, deadline], observed_deadlines)
        self.assertEqual(deadline, self.rpc.deadline)
        self.assertIn(repo, self.rpc.repos)
        self.assertTrue(any("session tabs" in warning for warning in report["warnings"]))
        self.assertFalse(any(method == "repo.rm" for method, _ in self.rpc.calls))

    def test_positive_fallback_stops_all_later_repo_and_empty_group_pruning(self):
        first_path = self.root / "gone-first"
        later_path = self.root / "gone-later"
        retired_root = project(self.workspaces, "zz-retired")
        for path in (first_path, later_path, retired_root):
            init_git(path)
        self.assertTrue(self.run_sync()["ready"])
        first = next(repo for repo in self.rpc.repos if repo["path"] == str(first_path))
        later = next(repo for repo in self.rpc.repos if repo["path"] == str(later_path))
        retired = next(repo for repo in self.rpc.repos if repo["path"] == str(retired_root))
        shutil.rmtree(first_path)
        shutil.rmtree(later_path)
        shutil.rmtree(retired_root.parent)

        # Fix candidate order so the positive fallback occurs before another
        # missing repo and an otherwise deletable project group.
        active = [repo for repo in self.rpc.repos
                  if repo["path"] == str(self.root)]
        self.rpc.repos = active + [first, later]
        self.assertNotIn(retired, self.rpc.repos)
        before_repos = copy.deepcopy(self.rpc.repos)
        before_groups = copy.deepcopy(self.rpc.groups)
        original_call = self.rpc.call
        list_calls = 0

        def timeout_then_saved_tab(method, params=None, **kwargs):
            nonlocal list_calls
            if method == "session.tabs.listAll":
                list_calls += 1
                if list_calls == 1:
                    raise self.error("first read timed out", timed_out=True)
                return {"snapshots": [{"worktree": first["id"] + "::/old/worktree",
                                       "tabs": [{"id": "saved"}]}]}
            return original_call(method, params, **kwargs)

        self.rpc.call = timeout_then_saved_tab
        report = self.run_sync()
        self.assertFalse(report["ready"], report)
        self.assertFalse(report["cleanupReady"])
        self.assertTrue(any(item.get("groupId") == retired["projectGroupId"]
                            and item["reason"] == "project group removal is pending"
                            for item in report["cleanup"]))
        self.assertEqual(before_groups, self.rpc.groups)
        self.assertEqual(before_repos, self.rpc.repos)
        self.assertEqual(2, list_calls)
        self.assertFalse(any(method in ("repo.rm", "projectGroup.delete")
                             for method, _ in self.rpc.calls))
        self.assertTrue(any("session tabs" in warning for warning in report["warnings"]))

    def test_timed_out_saved_tab_read_never_prunes_without_positive_retry_evidence(self):
        outcomes = (
            ("empty", {"snapshots": []}),
            ("unrelated", {"snapshots": [{"worktree": "other::/worktree", "tabs": [{"id": "saved"}]}]}),
            ("invalid", {"snapshots": [{"worktree": "missing-tabs"}]}),
            ("second-timeout", self.error("second read timed out", timed_out=True)),
        )
        for index, (name, retry_result) in enumerate(outcomes):
            with self.subTest(name=name):
                self.rpc = Catalog()
                self.state = Path(self.tmp.name) / ("state-" + str(index))
                repo = self.prepare_missing_repo()
                original_call = self.rpc.call
                list_calls = 0

                def timeout_then_result(method, params=None, **kwargs):
                    nonlocal list_calls
                    if method == "session.tabs.listAll":
                        list_calls += 1
                        if list_calls == 1:
                            raise self.error("original saved-tab read timed out", timed_out=True)
                        if isinstance(retry_result, Exception):
                            raise retry_result
                        return retry_result
                    return original_call(method, params, **kwargs)

                self.rpc.call = timeout_then_result
                report = self.run_sync()
                self.assertFalse(report["ready"], report)
                self.assertEqual(2, list_calls)
                self.assertIn("original saved-tab read timed out", " ".join(report["errors"]))
                self.assertIn(repo, self.rpc.repos)
                self.assertFalse(any(method == "repo.rm" for method, _ in self.rpc.calls))

    def test_saved_tab_read_retries_only_typed_known_timeout(self):
        for index, error in enumerate((self.error("known read failure"),
                                        self.error("ambiguous timeout", unknown=True, timed_out=True))):
            with self.subTest(unknown=error.unknown, timed_out=error.timed_out):
                self.rpc = Catalog()
                self.state = Path(self.tmp.name) / ("state-no-retry-" + str(index))
                self.prepare_missing_repo()
                original_call = self.rpc.call
                list_calls = 0

                def fail_without_retry(method, params=None, **kwargs):
                    nonlocal list_calls
                    if method == "session.tabs.listAll":
                        list_calls += 1
                        raise error
                    return original_call(method, params, **kwargs)

                self.rpc.call = fail_without_retry
                report = self.run_sync()
                self.assertFalse(report["ready"], report)
                self.assertEqual(1, list_calls)
                self.assertFalse(any(method == "repo.rm" for method, _ in self.rpc.calls))

    def test_cleanup_skips_incomplete_scan_and_unavailable_or_changed_workspace(self):
        init_git(self.root / "gone")
        self.assertTrue(self.run_sync()["ready"])
        shutil.rmtree(self.root / "gone")
        before = copy.deepcopy(self.rpc.repos)
        scan = self.discover(self.workspaces)
        scan.errors.append("scan incomplete")
        self.assertFalse(self.reconcile(scan, self.rpc, self.state)["ready"])
        self.assertEqual(before, self.rpc.repos)
        scan = self.discover(self.workspaces)
        self.workspaces.rename(Path(self.tmp.name) / "old")
        self.assertFalse(self.run_sync()["ready"])
        self.assertEqual(before, self.rpc.repos)
        self.workspaces.mkdir()
        self.reconcile(scan, self.rpc, self.state)
        self.assertEqual(before, self.rpc.repos)

    def test_cleanup_rechecks_reappearing_directory_and_rejects_invalid_session_catalog(self):
        init_git(self.root / "gone")
        self.assertTrue(self.run_sync()["ready"])
        shutil.rmtree(self.root / "gone")
        self.rpc.snapshots = [{"worktree": "invalid"}]
        self.assertFalse(self.run_sync()["ready"])
        self.assertEqual(2, len(self.rpc.repos))
        self.rpc.snapshots = []
        def reappear(method, params):
            if method == "session.tabs.listAll":
                (self.root / "gone").mkdir(exist_ok=True)
        self.rpc.after = reappear
        self.assertFalse(self.run_sync()["ready"])
        self.assertEqual(2, len(self.rpc.repos))

    def test_cleanup_unknown_remove_reply_is_verified_and_failed_removal_retried(self):
        init_git(self.root / "gone")
        self.assertTrue(self.run_sync()["ready"])
        shutil.rmtree(self.root / "gone")
        original = self.rpc.call
        def rejected(method, params=None, **kwargs):
            if method == "repo.rm":
                raise self.error("rejected")
            return original(method, params, **kwargs)
        with mock.patch.object(self.rpc, "call", side_effect=rejected):
            self.assertFalse(self.run_sync()["ready"])
        self.assertEqual(2, len(self.rpc.repos))
        def lost(method, params):
            if method == "repo.rm":
                raise self.error("lost reply", unknown=True)
        self.rpc.after = lost
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual(1, len(self.rpc.repos))

    def test_removed_project_group_preserves_manual_children_and_native_folders(self):
        self.assertTrue(self.run_sync()["ready"])
        group_id = self.rpc.groups[0]["id"]
        shutil.rmtree(self.root.parent)
        self.rpc.groups.append({"id": "child", "parentGroupId": group_id})
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual(2, len(self.rpc.groups))
        self.rpc.groups.pop()
        self.rpc.folders.append({"id": "folder", "projectGroupId": group_id})
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual(1, len(self.rpc.groups))
        self.rpc.folders.clear()
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual([], self.rpc.groups)

    def test_one_rejected_repo_does_not_skip_other_repos_or_projects(self):
        init_git(self.root / "broken")
        init_git(self.root / "healthy")
        other = project(self.workspaces, "zzz-id", "Second")
        original = self.rpc.call

        def call(method, params=None, **kwargs):
            if method == "repo.add" and params["path"].endswith("/broken"):
                raise self.error("Orca runtime rejected repo.add")
            return original(method, params, **kwargs)

        self.rpc.call = call
        report = self.run_sync()
        self.assertFalse(report["ready"])
        self.assertEqual((3, 4), (report["registered"], report["total"]))
        self.assertTrue(report["errors"])
        self.assertIn(str(other), [r["path"] for r in self.rpc.repos])
        self.rpc.call = original
        self.assertTrue(self.run_sync()["ready"])

    def test_partial_discovery_never_claims_ready_but_applies_known_roots(self):
        scan = self.discover(self.workspaces)
        scan.errors.append("Fixture partial scan")
        report = self.reconcile(scan, self.rpc, self.state)
        self.assertFalse(report["ready"])
        self.assertEqual((1, 1), (report["registered"], report["total"]))

    @unittest.skipIf(os.geteuid() == 0, "root bypasses directory search permissions")
    def test_unsearchable_directory_does_not_skip_healthy_siblings(self):
        blocked = self.root / "packages/aaa-blocked"
        sibling = self.root / "packages/zzz-healthy"
        later = self.root / "zzz-other"
        for checkout in (blocked / "hidden-checkout", sibling, later):
            init_git(checkout)
        self.addCleanup(blocked.chmod, 0o755)
        blocked.chmod(0o444)

        report = self.run_sync()

        self.assertCountEqual([str(self.root), str(sibling), str(later)],
                              [repo["path"] for repo in self.rpc.repos])
        self.assertFalse(report["ready"], report)
        self.assertEqual((3, 3), (report["registered"], report["total"]))
        self.assertTrue(any(str(blocked) in error for error in report["errors"]), report)
        self.assertEqual(0o444, blocked.stat().st_mode & 0o777)
        blocked.chmod(0o755)
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual(4, len(self.rpc.repos))

    def test_unknown_git_probe_never_mutates_kind(self):
        self.assertTrue(self.run_sync()["ready"])
        (self.root / ".git").write_text("gitdir: /nonexistent/orca-fixture\n")
        report = self.run_sync()
        self.assertFalse(report["ready"])
        self.assertEqual("folder", self.rpc.repos[0]["kind"])

    def test_lost_group_reply_recovers_by_durable_pending_identity_without_duplicate(self):
        def lost(method, params):
            if method == "projectGroup.create":
                self.assertIn("pending_group", self.sidecar()["projects"]["sample-id"])
                self.rpc.after = None
                raise self.error("lost response", unknown=True)
        self.rpc.after = lost
        self.assertTrue(self.run_sync()["ready"])
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual(1, len(self.rpc.groups))

    def test_interruption_after_group_create_before_mapping_recovers_across_invocations(self):
        def interrupted(method, params):
            if method == "projectGroup.create":
                raise KeyboardInterrupt()
        self.rpc.after = interrupted
        with self.assertRaises(KeyboardInterrupt):
            self.run_sync()
        self.rpc.after = None
        self.rpc.groups[0]["name"] = "Manual rename while interrupted"
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual(1, len(self.rpc.groups))
        self.assertEqual("Manual rename while interrupted", self.rpc.groups[0]["name"])

    def test_ambiguous_pending_group_refuses_adoption_and_further_create(self):
        def interrupted(method, params):
            if method == "projectGroup.create":
                raise KeyboardInterrupt()
        self.rpc.after = interrupted
        with self.assertRaises(KeyboardInterrupt):
            self.run_sync()
        self.rpc.after = None
        self.rpc.groups.append(dict(self.rpc.groups[0], id="foreign-group"))
        report = self.run_sync()
        self.assertFalse(report["ready"])
        self.assertIn("ambiguous", " ".join(report["errors"]).lower())
        self.assertEqual(2, len(self.rpc.groups))

    def test_unknown_create_absent_is_not_blindly_repeated_in_same_runtime(self):
        original = self.rpc.call

        def lost(method, params=None, **kwargs):
            if method == "projectGroup.create":
                raise self.error("unknown write", unknown=True)
            return original(method, params, **kwargs)
        self.rpc.call = lost
        self.assertFalse(self.run_sync()["ready"])
        self.rpc.call = original
        self.assertFalse(self.run_sync()["ready"])
        self.assertEqual([], self.rpc.groups)
        self.rpc.runtime_id = "runtime-2"
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual(1, len(self.rpc.groups))

    def test_interrupted_first_repo_add_finishes_initial_name_but_keeps_manual_rename(self):
        def interrupted(method, params):
            if method == "repo.add":
                raise KeyboardInterrupt()
        self.rpc.after = interrupted
        with self.assertRaises(KeyboardInterrupt):
            self.run_sync()
        self.rpc.after = None
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual("Sample", self.rpc.repos[0]["displayName"])
        self.assertEqual(1, len(self.rpc.repos))

    def test_lost_initial_name_reply_does_not_overwrite_manual_name_on_retry(self):
        def interrupted(method, params):
            if method == "repo.update":
                raise KeyboardInterrupt()
        self.rpc.after = interrupted
        with self.assertRaises(KeyboardInterrupt):
            self.run_sync()
        self.rpc.after = None
        self.rpc.repos[0]["displayName"] = "Changed manually"
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual("Changed manually", self.rpc.repos[0]["displayName"])

    def test_status_does_not_create_sidecar_or_mutate_existing_catalog(self):
        self.assertFalse(self.run_sync(apply=False)["ready"])
        self.assertFalse(self.state.exists())
        self.assertTrue(self.run_sync()["ready"])
        before = {p.name: (p.read_bytes(), p.stat().st_mtime_ns) for p in self.state.iterdir()}
        self.rpc.calls.clear()
        self.assertTrue(self.run_sync(apply=False)["ready"])
        self.assertTrue(all(method.endswith(".list") for method, _ in self.rpc.calls))
        after = {p.name: (p.read_bytes(), p.stat().st_mtime_ns) for p in self.state.iterdir()}
        self.assertEqual(before, after)

    def test_corrupt_sidecar_fails_without_catalog_writes(self):
        self.state.mkdir()
        (self.state / "subyard-registration.json").write_text("not-json")
        report = self.run_sync()
        self.assertFalse(report["ready"])
        self.assertEqual([], self.rpc.groups)

    def test_two_concurrent_invocations_share_one_group_and_repo(self):
        barrier = threading.Barrier(2)
        results = []
        failures = []

        def run():
            try:
                scan = self.discover(self.workspaces)
                barrier.wait(timeout=10)
                results.append(self.reconcile(scan, self.rpc, self.state))
            except Exception as exc:
                failures.append(exc)
        threads = [threading.Thread(target=run) for _ in range(2)]
        for thread in threads:
            thread.start()
        for thread in threads:
            thread.join(30)
            self.assertFalse(thread.is_alive())
        self.assertEqual([], failures)
        self.assertEqual(2, len(results))
        self.assertTrue(all(r["ready"] for r in results), results)
        self.assertEqual((1, 1), (len(self.rpc.groups), len(self.rpc.repos)))

    def test_metadata_rotation_before_create_send_does_not_permit_unknown_create_retry(self):
        original = self.rpc.call
        creates = []

        def rotated(method, params=None, before_send=None):
            if method == "projectGroup.create":
                creates.append(params)
                self.rpc.runtime_id = "runtime-rotated"
                if before_send:
                    before_send(self.rpc.runtime_id)
                raise self.error("lost response", unknown=True)
            return original(method, params)
        self.rpc.call = rotated
        self.assertFalse(self.run_sync()["ready"])
        self.assertEqual(1, len(creates))

    def test_git_checkout_visibility_is_verified_and_repaired(self):
        self.assertTrue(self.run_sync()["ready"])
        init_git(self.root)
        original = self.rpc.call

        def bad_visibility(method, params=None, **kwargs):
            result = original(method, params, **kwargs)
            if method == "repo.update" and "kind" in params["updates"]:
                self.rpc.repos[0]["externalWorktreeVisibility"] = "show"
            return result
        self.rpc.call = bad_visibility
        self.assertFalse(self.run_sync()["ready"])
        self.assertFalse(self.run_sync(apply=False)["ready"])
        self.rpc.call = original
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual("hide", self.rpc.repos[0]["externalWorktreeVisibility"])

    def test_remote_same_path_record_is_not_adopted_or_mutated(self):
        self.rpc.call("repo.add", {"path": str(self.root), "kind": "folder"})["repo"]
        self.rpc.repos[0].update(executionHostId="ssh:foreign", connectionId="foreign",
                                 displayName="Remote checkout", projectGroupId="manual")
        before = copy.deepcopy(self.rpc.repos[0])
        other = project(self.workspaces, "zzz-id", "Other")
        report = self.run_sync()
        self.assertFalse(report["ready"])
        self.assertEqual(before, self.rpc.repos[0])
        self.assertEqual(1, report["registered"])
        self.assertIn(str(other), [r["path"] for r in self.rpc.repos])
        self.assertFalse(self.run_sync(apply=False)["ready"])

    def test_local_record_is_selected_when_foreign_host_has_same_path(self):
        self.assertTrue(self.run_sync()["ready"])
        remote = dict(self.rpc.repos[0], id="remote-id", executionHostId="runtime:foreign",
                      displayName="Remote copy", projectGroupId="foreign-group")
        self.rpc.repos.insert(0, remote)
        before = copy.deepcopy(remote)
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual(before, self.rpc.repos[0])

    def test_git_changed_after_scan_does_not_apply_stale_kind(self):
        self.assertTrue(self.run_sync()["ready"])
        init_git(self.root)
        scan = self.discover(self.workspaces)
        shutil.rmtree(self.root / ".git")
        report = self.reconcile(scan, self.rpc, self.state)
        self.assertFalse(report["ready"])
        self.assertEqual("folder", self.rpc.repos[0]["kind"])

    def test_adopt_legacy_unnamed_records_once_preserving_id_and_explicit_basename(self):
        init_git(self.root / "nested")
        root = self.rpc.call("repo.add", {"path": str(self.root), "kind": "folder"})["repo"]
        self.rpc.call("repo.add", {"path": str(self.root / "nested"), "kind": "git"})
        self.rpc.repos[0].pop("displayName")
        self.rpc.repos[1]["displayName"] = ""
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual(root["id"], self.rpc.repos[0]["id"])
        self.assertEqual(["Sample", "nested"], [repo["displayName"] for repo in self.rpc.repos])
        self.rpc.repos[0]["displayName"] = "src"
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual("src", self.rpc.repos[0]["displayName"])

    def test_existing_group_identity_with_remote_host_fails_without_moving_repos(self):
        self.assertTrue(self.run_sync()["ready"])
        self.rpc.groups[0]["executionHostId"] = "runtime:foreign"
        before = copy.deepcopy(self.rpc.repos)
        self.assertFalse(self.run_sync()["ready"])
        self.assertFalse(self.run_sync(apply=False)["ready"])
        self.assertEqual(before, self.rpc.repos)

    def test_status_rejects_sidecar_project_root_mismatch(self):
        self.assertTrue(self.run_sync()["ready"])
        data = self.sidecar()
        data["projects"]["sample-id"]["root"] = "/different/root"
        (self.state / "subyard-registration.json").write_text(json.dumps(data))
        self.assertFalse(self.run_sync(apply=False)["ready"])

    def test_lost_repo_add_reply_recovers_initial_name_without_duplicate(self):
        def lost(method, params):
            if method == "repo.add":
                self.rpc.after = None
                raise self.error("lost reply", unknown=True)
        self.rpc.after = lost
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual(1, len(self.rpc.repos))
        self.assertEqual("Sample", self.rpc.repos[0]["displayName"])

    def test_delayed_repo_add_is_not_resent_until_runtime_replacement(self):
        original = self.rpc.call
        requests = []

        def delayed(method, params=None, before_send=None):
            if method == "repo.add":
                if before_send:
                    before_send(self.rpc.runtime_id)
                requests.append(dict(params))
                raise self.error("response timed out before insertion", unknown=True)
            return original(method, params, before_send=before_send)

        self.rpc.call = delayed
        self.assertFalse(self.run_sync()["ready"])
        self.assertFalse(self.run_sync()["ready"])
        self.assertEqual(1, len(requests))
        self.rpc.runtime_id = "runtime-replacement"
        self.assertFalse(self.run_sync()["ready"])
        self.assertEqual(2, len(requests))
        self.assertFalse(self.run_sync()["ready"])
        self.assertEqual(2, len(requests))
        # The outstanding request eventually completes; exact-path recovery
        # finishes naming and membership without submitting another add.
        original("repo.add", requests[-1])
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual(2, len(requests))
        self.assertEqual(1, len(self.rpc.repos))
        self.assertEqual("Sample", self.rpc.repos[0]["displayName"])

    def test_repo_intent_uses_runtime_at_send_after_metadata_rotation(self):
        original = self.rpc.call
        requests = []

        def rotated(method, params=None, before_send=None):
            if method == "repo.add":
                self.rpc.runtime_id = "rotated-runtime"
                if before_send:
                    before_send(self.rpc.runtime_id)
                requests.append(dict(params))
                raise self.error("lost reply", unknown=True)
            return original(method, params, before_send=before_send)

        self.rpc.call = rotated
        self.assertFalse(self.run_sync()["ready"])
        pending = self.sidecar()["projects"]["sample-id"]["pending_repos"][str(self.root)]
        self.assertEqual("rotated-runtime", pending.get("runtime_id"))
        self.assertFalse(self.run_sync()["ready"])
        self.assertEqual(1, len(requests))

    def test_rejected_repo_add_can_be_retried_in_same_runtime(self):
        original = self.rpc.call

        def rejected(method, params=None, before_send=None):
            if method == "repo.add":
                if before_send:
                    before_send(self.rpc.runtime_id)
                raise self.error("request rejected")
            return original(method, params, before_send=before_send)

        self.rpc.call = rejected
        self.assertFalse(self.run_sync()["ready"])
        self.rpc.call = original
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual(1, len(self.rpc.repos))

    def test_lost_group_readback_does_not_discard_pending_create_identity(self):
        original = self.rpc.call
        created = False

        def lost(method, params=None, **kwargs):
            nonlocal created
            if method == "projectGroup.list" and created:
                raise self.error("readback unavailable")
            result = original(method, params, **kwargs)
            if method == "projectGroup.create":
                created = True
                raise self.error("lost reply", unknown=True)
            return result
        self.rpc.call = lost
        self.assertFalse(self.run_sync()["ready"])
        self.assertIn("pending_group", self.sidecar()["projects"]["sample-id"])
        self.rpc.call = original
        self.assertTrue(self.run_sync()["ready"])
        self.assertEqual(1, len(self.rpc.groups))

    def test_atomic_sidecar_replace_failure_prevents_create(self):
        from unittest import mock
        with mock.patch("state.os.replace", side_effect=OSError("fixture")):
            report = self.run_sync()
        self.assertFalse(report["ready"])
        self.assertEqual([], self.rpc.groups)
        self.assertFalse((self.state / "subyard-registration.json").exists())

    def test_duplicate_local_catalog_path_is_incomplete(self):
        self.assertTrue(self.run_sync()["ready"])
        self.rpc.repos.append(dict(self.rpc.repos[0], id="duplicate-id"))
        self.assertFalse(self.run_sync()["ready"])

    def test_malformed_catalog_response_is_incomplete(self):
        original = self.rpc.call

        def invalid(method, params=None, **kwargs):
            if method == "repo.list":
                return {"repos": [{"id": "without-path"}]}
            return original(method, params, **kwargs)
        self.rpc.call = invalid
        self.assertFalse(self.run_sync()["ready"])


class RemovedProjectSessionTests(unittest.TestCase):
    """A project whose whole workspace directory is absent was removed from Subyard."""

    def setUp(self):
        from discovery import discover
        from reconcile import reconcile
        from transport import RpcError
        self.discover = discover
        self.reconcile = reconcile
        self.error = RpcError
        self.tmp = tempfile.TemporaryDirectory(dir="/tmp")
        self.addCleanup(self.tmp.cleanup)
        self.workspaces = Path(self.tmp.name) / "workspaces"
        self.state = Path(self.tmp.name) / "state"
        self.root = project(self.workspaces)
        init_git(self.root / "linked")
        self.other_root = project(self.workspaces, "other-id", "Other")
        self.rpc = Catalog()
        self.assertTrue(self.run_sync()["ready"])
        self.repo = self.repo_at(self.root)
        self.linked = self.repo_at(self.root / "linked")
        self.other = self.repo_at(self.other_root)
        # A foreign record whose ID extends this repository ID must never match it.
        self.neighbour = dict(self.other, id=self.repo["id"] + "0", path=str(self.other_root) + "-neighbour",
                              projectGroupId=None)
        self.rpc.repos.append(self.neighbour)

    def run_sync(self, apply=True, scan=None):
        return self.reconcile(scan or self.discover(self.workspaces), self.rpc, self.state,
                              apply=apply, host_name="owner-host")

    def repo_at(self, path):
        return next(repo for repo in self.rpc.repos if repo["path"] == str(path))

    def terminal(self, repo, pty, handle, worktree=None):
        return {"ptyId": pty, "worktreeId": worktree or repo["id"] + "::" + repo["path"], "handle": handle,
                "executionHostId": "local", "connected": True}

    def sessions(self):
        self.rpc.snapshots = [
            {"worktree": self.repo["id"] + "::" + self.repo["path"],
             "tabs": [{"id": "agent", "type": "terminal", "ptyId": "agent-pty", "sessionId": "s"},
                      {"id": "split", "parentTabId": "agent", "ptyId": "split-pty"}]},
            # A saved linked worktree of the same record is closed too.
            {"worktree": self.repo["id"] + "::/srv/linked-elsewhere", "tabs": [{"id": "linked-tab"}]},
            {"worktree": self.other["id"] + "::" + self.other["path"], "tabs": [{"id": "other-tab"}]},
            {"worktree": self.neighbour["id"] + "::" + self.neighbour["path"], "tabs": [{"id": "neighbour-tab"}]},
        ]
        self.rpc.terminals = [
            self.terminal(self.repo, "orphan-pty", "orphan"),
            self.terminal(self.other, "other-pty", "other"),
            self.terminal(self.neighbour, "neighbour-pty", "neighbour"),
        ]

    def closes(self):
        return [(method, params) for method, params in self.rpc.calls
                if method in ("session.tabs.close", "terminal.close", "terminal.stopExact")]

    def assert_untouched(self):
        tabs = {tab["id"] for item in self.rpc.snapshots for tab in item["tabs"]}
        self.assertTrue({"other-tab", "neighbour-tab"} <= tabs)
        self.assertEqual({"other", "neighbour"} & {t["handle"] for t in self.rpc.terminals}, {"other", "neighbour"})
        self.assertIn(self.other, self.rpc.repos)
        self.assertIn(self.neighbour, self.rpc.repos)

    def test_whole_directory_absent_closes_exact_sessions_and_deletes_record(self):
        self.sessions()
        shutil.rmtree(self.root.parent)
        status = self.run_sync(apply=False)
        self.assertFalse(status["settled"])
        self.assertTrue(all(item["retention"] == "pending" for item in status["cleanup"]), status["cleanup"])
        self.assertEqual([], self.closes())
        report = self.run_sync()
        self.assertTrue(report["ready"], report)
        self.assertTrue(report["settled"])
        # The live orphan PTY is stopped through the server-side worktree fence first.
        self.assertEqual([("terminal.stopExact", {"worktree": "id:" + self.repo["id"] + "::" + self.repo["path"],
                                                 "expectedPtyIds": ["orphan-pty"], "targetOnly": True}),
                          ("session.tabs.close", {"worktree": "id:" + self.repo["id"] + "::/srv/linked-elsewhere",
                                                 "tabId": "linked-tab", "reason": "user"}),
                          ("session.tabs.close", {"worktree": "id:" + self.repo["id"] + "::" + self.repo["path"],
                                                 "tabId": "agent", "reason": "user"})], self.closes())
        self.assertNotIn(self.repo["id"], {repo["id"] for repo in self.rpc.repos})
        self.assertNotIn(self.linked["id"], {repo["id"] for repo in self.rpc.repos})
        self.assertNotIn("sample-id", self.sidecar()["projects"])
        self.assert_untouched()

    def sidecar(self):
        return json.loads((self.state / "subyard-registration.json").read_text())

    def assert_protected_without_close(self, report):
        self.assertEqual([], self.closes())
        self.assertIn(self.repo, self.rpc.repos)
        self.assertTrue(report["cleanup"])
        self.assertTrue(all(item["retention"] == "protected" for item in report["cleanup"]), report["cleanup"])
        self.assertTrue(report["settled"], report)
        self.assert_untouched()

    def test_only_missing_checkout_of_active_project_keeps_sessions(self):
        self.sessions()
        shutil.rmtree(self.root)
        self.assert_protected_without_close(self.run_sync())

    def test_remaining_project_directory_keeps_sessions(self):
        # A bind mountpoint or other project files at the address are not a removal.
        self.sessions()
        shutil.rmtree(self.root)
        (self.root.parent / ".subyard-meta.json").unlink()
        report = self.run_sync()
        self.assertFalse(report["ready"])
        self.assertTrue(all(item["removedProject"] for item in report["cleanup"]))
        self.assert_protected_without_close(report)

    def test_changed_workspace_boundary_or_scan_error_closes_nothing(self):
        self.sessions()
        shutil.rmtree(self.root.parent)
        changed = self.discover(self.workspaces)
        changed.identity = (0, 0)
        failed = self.discover(self.workspaces)
        failed.errors.append("Directory scan failed: fixture")
        for scan in (changed, failed):
            report = self.run_sync(scan=scan)
            self.assertFalse(report["settled"])
            self.assertTrue(all(item["retention"] == "undetermined" for item in report["cleanup"]), report["cleanup"])
            self.assertEqual([], self.closes())
            self.assertIn(self.repo, self.rpc.repos)
            self.assert_untouched()

    def test_recreated_project_directory_before_close_refuses_send(self):
        self.sessions()
        shutil.rmtree(self.root.parent)

        def recreate(method, params):
            if method == "terminal.list" and not self.root.parent.exists():
                self.root.parent.mkdir()
        self.rpc.after = recreate
        report = self.run_sync()
        # Files at the address again mean the project is not removed: protected, nothing sent.
        self.assertEqual([], self.closes())
        self.assertIn(self.repo, self.rpc.repos)
        self.assertEqual("protected", next(item for item in report["cleanup"]
                                           if item["repoId"] == self.repo["id"])["retention"])

    def test_unknown_close_reply_uses_readback(self):
        self.sessions()
        shutil.rmtree(self.root.parent)
        original = self.rpc.call

        def lost_reply(method, params=None, **kwargs):
            result = original(method, params, **kwargs)
            if method in ("session.tabs.close", "terminal.close"):
                raise self.error("lost reply", unknown=True)
            return result
        self.rpc.call = lost_reply
        self.assertTrue(self.run_sync()["settled"])
        self.assertNotIn(self.repo["id"], {repo["id"] for repo in self.rpc.repos})

    def test_unresolved_terminal_close_keeps_record(self):
        self.sessions()
        shutil.rmtree(self.root.parent)
        original = self.rpc.call

        def ignored(method, params=None, **kwargs):
            if method == "terminal.stopExact":
                raise self.error("Orca runtime rejected terminal.stopExact", rejected=True)
            if method == "terminal.close":
                raise self.error("lost reply", unknown=True)
            return original(method, params, **kwargs)
        self.rpc.call = ignored
        import time
        report = self.reconcile(self.discover(self.workspaces), self.rpc, self.state,
                                deadline=time.monotonic() + 1.5, host_name="owner-host")
        self.assertFalse(report["settled"])
        self.assertIn("session cleanup is unconfirmed", " ".join(report["errors"]))
        self.assertIn(self.repo, self.rpc.repos)
        self.assertIn("orphan", {t["handle"] for t in self.rpc.terminals})

    def test_pty_attributed_to_another_record_closes_nothing(self):
        self.sessions()
        self.rpc.terminals.append(self.terminal(self.other, "agent-pty", "foreign"))
        shutil.rmtree(self.root.parent)
        report = self.run_sync()
        self.assertTrue(report["settled"])
        self.assertEqual("protected", next(item for item in report["cleanup"]
                                           if item["repoId"] == self.repo["id"])["retention"])
        self.assertFalse(any(params["worktree"].startswith("id:" + self.repo["id"] + "::")
                             for method, params in self.closes() if method == "session.tabs.close"))
        self.assertIn("foreign", {t["handle"] for t in self.rpc.terminals})
        self.assertIn(self.repo, self.rpc.repos)

    def test_unvisited_record_after_cold_session_read_is_never_protected(self):
        # Outcomes are keyed by repository ID: a sibling whose path prefixes another's never inherits it.
        shutil.rmtree(self.root.parent)
        self.rpc.repos.sort(key=lambda repo: repo["path"] != self.linked["path"])
        original = self.rpc.call
        reads = 0

        def cold(method, params=None, **kwargs):
            nonlocal reads
            if method == "session.tabs.listAll":
                reads += 1
                if reads == 1:
                    raise self.error("cold read timed out", timed_out=True)
                return {"snapshots": [{"worktree": self.linked["id"] + "::/saved", "tabs": [{"id": "t"}]}]}
            return original(method, params, **kwargs)
        self.rpc.call = cold
        report = self.run_sync()
        self.assertFalse(report["settled"])
        reasons = {item["path"]: (item["reason"], item["retention"]) for item in report["cleanup"]}
        self.assertEqual(("cleanup safety checks are incomplete; repository is retained", "undetermined"),
                         reasons[self.repo["path"]])
        self.assertEqual([], self.closes())
        self.assertIn(self.repo, self.rpc.repos)

    def test_exhausted_budget_never_settles(self):
        self.sessions()
        shutil.rmtree(self.root.parent)
        report = self.reconcile(self.discover(self.workspaces), self.rpc, self.state,
                                deadline=0, host_name="owner-host")
        self.assertFalse(report["settled"])
        self.assertFalse(report["ready"])
        self.assertIn(self.repo, self.rpc.repos)

    def test_retention_classes(self):
        from reconcile import RemovalEvidence, retention
        scan = self.discover(self.workspaces)
        evidence = RemovalEvidence(scan, [])
        root = str(self.root)
        for reason, removed, expected in (
                ("repository identity changed", True, "protected"),
                ("repository belongs to another execution host", True, "protected"),
                ("repository belongs to another project group", True, "protected"),
                ("legacy repository identity is unconfirmed", True, "protected"),
                ("repository path changed", True, "protected"),
                ("session tabs are retained", False, "protected"),
                ("live terminals are retained", False, "protected"),
                ("session tabs are retained", True, "protected"),
                ("project root is missing; repository is retained", False, "protected"),
                ("repository removal is pending", True, "pending"),
                ("project group removal is pending", True, "pending"),
                ("workspace absence is unverified", True, "undetermined"),
                ("session inventory is unavailable; cleanup is retained", True, "undetermined"),
                ("cleanup safety checks are incomplete; repository is retained", True, "undetermined"),
                ("repository creation identity is pending", True, "undetermined"),
                ("an unknown future reason", True, "undetermined")):
            self.assertEqual(expected, retention("sample-id", root, removed, reason, evidence), reason)
        shutil.rmtree(self.root.parent)
        self.assertEqual("pending", retention("sample-id", root, True, "session tabs are retained", evidence))
        self.assertEqual("undetermined", retention("sample-id", root, True, "session tabs are retained",
                                                   RemovalEvidence(scan, ["scan error"])))

    def during_send(self, method, effect):
        """Run effect(nested_method) after each read made inside method's pre-send check."""
        original = self.rpc.call

        def call(name, params=None, before_send=None):
            if before_send is None or name != method:
                return original(name, params, before_send=before_send)

            def checked(runtime_id):
                previous = self.rpc.after
                self.rpc.after = lambda nested, _: effect(nested)
                try:
                    before_send(runtime_id)
                finally:
                    self.rpc.after = previous
            return original(name, params, before_send=checked)
        self.rpc.call = call

    def test_address_reappearing_during_any_pre_send_read_refuses_send(self):
        for method, read in (("session.tabs.close", "session.tabs.listAll"), ("session.tabs.close", "terminal.list"),
                             ("session.tabs.close", "repo.list"), ("terminal.stopExact", "terminal.list"),
                             ("terminal.stopExact", "session.tabs.listAll")):
            with self.subTest(method=method, read=read):
                self.setUp()
                self.sessions()
                if method == "terminal.stopExact":
                    self.rpc.snapshots = [item for item in self.rpc.snapshots
                                          if not item["worktree"].startswith(self.repo["id"] + "::")]
                shutil.rmtree(self.root.parent)
                self.during_send(method, lambda nested, read=read: nested == read
                                 and self.root.parent.mkdir(exist_ok=True))
                report = self.run_sync()
                self.assertFalse(report["settled"])
                self.assertFalse(any(name == method for name, _ in self.closes()), self.closes())
                self.assertIn(self.repo, self.rpc.repos)

    def test_pty_attributed_elsewhere_before_a_close_refuses_it(self):
        self.sessions()
        shutil.rmtree(self.root.parent)
        foreign = self.terminal(self.other, "split-pty", "foreign")

        def appear(nested):
            if nested == "session.tabs.listAll" and foreign not in self.rpc.terminals:
                self.rpc.terminals.append(foreign)
        self.during_send("session.tabs.close", appear)
        report = self.run_sync()
        self.assertTrue(report["settled"])
        self.assertFalse(any(method == "session.tabs.close" for method, _ in self.closes()))
        self.assertEqual("session identity is ambiguous; repository is retained",
                         next(item for item in report["cleanup"] if item["repoId"] == self.repo["id"])["reason"])
        self.assertIn("foreign", {t["handle"] for t in self.rpc.terminals})

    def test_own_terminal_whose_pty_is_saved_by_another_record_closes_nothing(self):
        self.sessions()
        self.rpc.snapshots[2]["tabs"][0]["ptyId"] = "orphan-pty"
        shutil.rmtree(self.root.parent)
        for apply in (False, True):
            report = self.run_sync(apply=apply)
            item = next(item for item in report["cleanup"] if item["repoId"] == self.repo["id"])
            self.assertEqual(("session identity is ambiguous; repository is retained", "protected"),
                             (item["reason"], item["retention"]))
            self.assertIn("shares with another repository", item["nextAction"])
        self.assertTrue(report["settled"])
        self.assertEqual([], self.closes())
        self.assertIn("orphan", {t["handle"] for t in self.rpc.terminals})

    def test_remote_terminal_sharing_a_saved_pty_protects_the_record(self):
        self.sessions()
        remote = dict(self.terminal(self.repo, "agent-pty", "remote"), executionHostId="ssh-1")
        self.rpc.terminals.append(remote)
        shutil.rmtree(self.root.parent)
        for apply in (False, True):
            report = self.run_sync(apply=apply)
            item = next(item for item in report["cleanup"] if item["repoId"] == self.repo["id"])
            self.assertEqual("protected", item["retention"])
        self.assertEqual([], self.closes())

    def test_unrelated_rootless_project_does_not_block_removed_cleanup(self):
        self.sessions()
        shutil.rmtree(self.root.parent)
        shutil.rmtree(self.other_root)
        report = self.run_sync()
        self.assertTrue(report["settled"], report)
        self.assertNotIn(self.repo["id"], {repo["id"] for repo in self.rpc.repos})
        other = next(item for item in report["cleanup"] if item["repoId"] == self.other["id"])
        self.assertEqual(("project root is missing; repository is retained", "protected", False),
                         (other["reason"], other["retention"], other["removedProject"]))
        self.assert_untouched()

    def test_close_readback_polls_until_teardown_finishes(self):
        import reconcile
        self.sessions()
        self.rpc.terminals = [t for t in self.rpc.terminals if t["handle"] != "orphan"]
        shutil.rmtree(self.root.parent)
        original = self.rpc.call
        closing = []
        reads = 0

        def slow_teardown(method, params=None, **kwargs):
            nonlocal reads
            if method == "session.tabs.close":
                snapshot = next(item for item in self.rpc.snapshots if item["worktree"] == params["worktree"][3:])
                kept = copy.deepcopy(snapshot["tabs"])
                result = original(method, params, **kwargs)
                closing.append((snapshot, snapshot["tabs"]))
                snapshot["tabs"] = kept
                reads = 0
                return result
            if method == "session.tabs.listAll" and closing:
                reads += 1
                if reads == 5:
                    for snapshot, tabs in closing:
                        snapshot["tabs"] = tabs
                    closing.clear()
            return original(method, params, **kwargs)
        self.rpc.call = slow_teardown
        with mock.patch.object(reconcile, "READBACK_INTERVAL", 0.01), \
                mock.patch.object(reconcile, "READBACK_MAX_INTERVAL", 0.02):
            report = self.run_sync()
        self.assertTrue(report["settled"], report)
        self.assertNotIn(self.repo["id"], {repo["id"] for repo in self.rpc.repos})

    def test_incomplete_pass_of_an_active_project_never_settles(self):
        init_git(self.root / "second")
        self.assertTrue(self.run_sync()["ready"])
        second = self.repo_at(self.root / "second")
        shutil.rmtree(self.root / "linked")
        shutil.rmtree(self.root / "second")
        self.rpc.repos.sort(key=lambda repo: repo["path"] != self.linked["path"])
        original = self.rpc.call
        reads = 0

        def cold(method, params=None, **kwargs):
            nonlocal reads
            if method == "session.tabs.listAll":
                reads += 1
                if reads == 1:
                    raise self.error("cold read timed out", timed_out=True)
                return {"snapshots": [{"worktree": self.linked["id"] + "::/saved", "tabs": [{"id": "t"}]}]}
            return original(method, params, **kwargs)
        self.rpc.call = cold
        report = self.run_sync()
        item = next(item for item in report["cleanup"] if item["repoId"] == second["id"])
        self.assertEqual(("undetermined", False), (item["retention"], item["removedProject"]))
        self.assertFalse(report["settled"])


    def test_attribution_or_shared_pty_changing_during_pre_send_reads_refuses_send(self):
        def reattribute(nested):
            if nested == "session.tabs.listAll":
                for terminal in self.rpc.terminals:
                    if terminal["handle"] == "orphan":
                        terminal["worktreeId"] = self.other["id"] + "::" + self.other["path"]
        for method, effect in (("terminal.stopExact", reattribute), ("terminal.close", reattribute)):
            with self.subTest(method=method):
                self.setUp()
                self.sessions()
                self.rpc.snapshots = [item for item in self.rpc.snapshots
                                      if not item["worktree"].startswith(self.repo["id"] + "::")]
                shutil.rmtree(self.root.parent)
                original = self.rpc.call
                if method == "terminal.close":
                    def refuse_stop(name, params=None, **kwargs):
                        if name == "terminal.stopExact":
                            raise self.error("Orca runtime rejected terminal.stopExact", rejected=True)
                        return original(name, params, **kwargs)
                    self.rpc.call = refuse_stop
                self.during_send(method, effect)
                self.run_sync()
                # The re-attributed terminal is no longer this record's; it is never addressed.
                self.assertFalse(any(name == method for name, _ in self.closes()), self.closes())
                self.assertIn("orphan", {t["handle"] for t in self.rpc.terminals})
                self.assertNotIn("orphan-pty", self.rpc.killed)

    def test_foreign_shared_pty_added_during_catalog_read_refuses_tab_close(self):
        self.sessions()
        self.rpc.terminals = [t for t in self.rpc.terminals if t["handle"] != "orphan"]
        shutil.rmtree(self.root.parent)
        foreign = self.terminal(self.other, "split-pty", "foreign")
        self.during_send("session.tabs.close", lambda nested: nested == "repo.list"
                         and foreign not in self.rpc.terminals and self.rpc.terminals.append(foreign))
        report = self.run_sync()
        self.assertEqual([], self.closes())
        self.assertEqual(("session identity is ambiguous; repository is retained", "protected"),
                         next((item["reason"], item["retention"]) for item in report["cleanup"]
                              if item["repoId"] == self.repo["id"]))

    def test_linked_worktree_tab_inside_an_active_project_is_closed_with_its_record(self):
        # The tab belongs to the removed record by repository ID, wherever its path lives.
        self.sessions()
        inside = self.repo["id"] + "::" + str(self.other_root / "linked-checkout")
        self.rpc.snapshots.append({"worktree": inside, "tabs": [{"id": "inside-tab"}]})
        shutil.rmtree(self.root.parent)
        self.assertTrue(self.run_sync()["settled"])
        self.assertIn(("session.tabs.close", {"worktree": "id:" + inside, "tabId": "inside-tab", "reason": "user"}),
                      self.closes())
        self.assert_untouched()

    def test_terminal_rows_sharing_a_pty_across_records_protect_without_any_send(self):
        # Astra r3: no saved tabs; two local live rows share one PTY across a removed and an active record.
        self.rpc.snapshots = []
        self.rpc.terminals = [self.terminal(self.repo, "shared", "h-removed"),
                              self.terminal(self.other, "shared", "h-active")]
        shutil.rmtree(self.root.parent)
        report = self.run_sync()
        self.assertEqual([], self.closes())
        self.assertEqual(set(), self.rpc.killed)
        self.assertEqual(("session identity is ambiguous; repository is retained", "protected"),
                         next((item["reason"], item["retention"]) for item in report["cleanup"]
                              if item["repoId"] == self.repo["id"]))
        self.assertTrue(report["settled"])

    def test_definitive_refusals_protect_and_lost_replies_stay_undetermined(self):
        import time
        for case in ("rejected", "refused-reply", "lost"):
            with self.subTest(case=case):
                self.setUp()
                self.sessions()
                self.rpc.terminals = [t for t in self.rpc.terminals if t["handle"] != "orphan"]
                shutil.rmtree(self.root.parent)
                original = self.rpc.call

                def close(method, params=None, before_send=None):
                    if method != "session.tabs.close":
                        return original(method, params, before_send=before_send)
                    before_send(self.rpc.runtime_id)
                    self.rpc.calls.append((method, params))
                    if case == "rejected":
                        raise self.error("Orca runtime rejected session.tabs.close", rejected=True)
                    if case == "refused-reply":
                        return {"closed": True, "refused": True, "refusalReason": "live-host-pty"}
                    raise self.error("lost reply", unknown=True, timed_out=True)
                self.rpc.call = close
                report = self.reconcile(self.discover(self.workspaces), self.rpc, self.state,
                                        deadline=time.monotonic() + 1.5, host_name="owner-host")
                item = next(item for item in report["cleanup"] if item["repoId"] == self.repo["id"])
                self.assertIn(self.repo, self.rpc.repos)
                self.assertEqual(1, sum(method == "session.tabs.close" for method, _ in self.rpc.calls))
                if case == "lost":
                    self.assertEqual("undetermined", item["retention"])
                    self.assertFalse(report["settled"])
                else:
                    self.assertEqual(("protected", True), (item["retention"], item.get("attention")))
                    self.assertIn("by hand", item["nextAction"])
                    self.assertTrue(report["settled"], report)

    def fail_pre_send_read(self, write_method, read_method="terminal.list", rejected=False):
        """Fail one read inside write_method's pre-send check: a cold, incomplete or rejected read."""
        original = self.rpc.call
        state = {"armed": False, "done": False}

        def call(method, params=None, before_send=None):
            if method == write_method and not state["done"]:
                state["armed"] = True
            if method == read_method and state["armed"] and not state["done"]:
                state["armed"], state["done"] = False, True
                if rejected:
                    raise self.error("Orca runtime rejected " + read_method, rejected=True)
                raise self.error("Orca runtime request timed out: " + read_method, timed_out=True)
            return original(method, params, before_send=before_send)
        self.rpc.call = call

    def test_pre_send_failure_is_neither_a_refusal_nor_a_fallback(self):
        for method, rejected in itertools.product(("session.tabs.close", "terminal.stopExact"), (False, True)):
            with self.subTest(method=method, rejected_read=rejected):
                self.setUp()
                self.sessions()
                if method == "session.tabs.close":
                    self.rpc.terminals = [t for t in self.rpc.terminals if t["handle"] != "orphan"]
                shutil.rmtree(self.root.parent)
                self.fail_pre_send_read(method, rejected=rejected)
                report = self.run_sync()
                item = next(item for item in report["cleanup"] if item["repoId"] == self.repo["id"])
                # Nothing was sent, so this pass is undetermined: no protection, no attention,
                # and no unfenced terminal.close in place of the failed fenced stop.
                self.assertEqual("undetermined", item["retention"])
                self.assertNotIn("attention", item)
                self.assertFalse(report["settled"])
                self.assertFalse(any(name in ("terminal.close", method) for name, _ in self.closes()),
                                 self.closes())
                self.assertIn(self.repo, self.rpc.repos)

    def test_record_turning_protected_just_before_removal_is_kept_and_the_pass_continues(self):
        self.sessions()
        shutil.rmtree(self.root.parent)
        state = {"reads": 0, "done": False}

        def after(method, params):
            empty = (not any(t["worktreeId"].startswith(self.repo["id"] + "::") for t in self.rpc.terminals)
                     and not any(i["worktree"].startswith(self.repo["id"] + "::") and i["tabs"]
                                 for i in self.rpc.snapshots))
            if method == "session.tabs.listAll" and empty and not state["done"]:
                state["reads"] += 1
                if state["reads"] == 3:
                    # Inside repo.rm's pre-send read: a PTY now shared with another record appears.
                    state["done"] = True
                    self.rpc.terminals += [self.terminal(self.repo, "shared", "h-a"),
                                           self.terminal(self.other, "shared", "h-b")]
        self.rpc.after = after
        report = self.run_sync()
        self.assertTrue(state["done"])
        self.assertEqual([], report["errors"])
        self.assertEqual(("session identity is ambiguous; repository is retained", "protected"),
                         next((item["reason"], item["retention"]) for item in report["cleanup"]
                              if item["repoId"] == self.repo["id"]))
        self.assertIn(self.repo, self.rpc.repos)
        self.assertNotIn("shared", self.rpc.killed)
        self.assertNotIn(self.linked["id"], {repo["id"] for repo in self.rpc.repos})
        self.assertTrue(report["settled"], report)

    def test_identified_and_unidentified_tabs_of_one_worktree_protect_without_failing(self):
        from reconcile import _ownership
        snapshots = [{"worktree": self.repo["id"] + "::" + self.repo["path"],
                      "tabs": [{"id": "t1"}, {"title": "no identity"}]}]
        closable, tabs, _ = _ownership(self.repo, self.rpc.repos, snapshots, [])
        self.assertFalse(closable)
        self.assertEqual(2, len(tabs))
        self.rpc.snapshots = snapshots
        shutil.rmtree(self.root.parent)
        report = self.run_sync()
        self.assertEqual([], report["errors"])
        self.assertEqual([], self.closes())
        self.assertEqual("protected", next(item["retention"] for item in report["cleanup"]
                                           if item["repoId"] == self.repo["id"]))

    def refuse_tab_closes(self):
        original = self.rpc.call

        def close(method, params=None, before_send=None):
            if method != "session.tabs.close":
                return original(method, params, before_send=before_send)
            before_send(self.rpc.runtime_id)
            self.rpc.calls.append((method, params))
            return {"closed": True, "refused": True, "refusalReason": "live-host-pty"}
        self.rpc.call = close
        return original

    def test_refused_close_stays_protected_across_passes_until_its_target_is_gone(self):
        self.sessions()
        self.rpc.terminals = [t for t in self.rpc.terminals if t["handle"] != "orphan"]
        shutil.rmtree(self.root.parent)
        original = self.refuse_tab_closes()
        first = self.run_sync()
        sent = len(self.closes())
        self.assertEqual(1, sent)
        for apply in (False, True, False):
            report = self.run_sync(apply=apply)
            item = next(item for item in report["cleanup"] if item["repoId"] == self.repo["id"])
            self.assertEqual(("Orca refused a session close; repository is retained", "protected", True),
                             (item["reason"], item["retention"], item.get("attention")), apply)
            self.assertIn("by hand", item["nextAction"])
            self.assertTrue(report["settled"], report)
            self.assertEqual(sent, len(self.closes()), "a refused close was sent again")
        self.assertTrue(first["settled"])
        refused = self.sidecar()["projects"]["sample-id"]["refused_closes"][self.repo["id"]]
        self.assertEqual([["tab", self.repo["id"] + "::/srv/linked-elsewhere", "linked-tab"]], refused)
        # Once the refused tab is gone (closed in Orca by hand), the marker clears and cleanup completes.
        self.rpc.call = original
        for snapshot in self.rpc.snapshots:
            snapshot["tabs"] = [tab for tab in snapshot["tabs"] if tab["id"] != "linked-tab"]
        report = self.run_sync()
        self.assertTrue(report["settled"], report)
        self.assertNotIn(self.repo["id"], {repo["id"] for repo in self.rpc.repos})
        self.assertNotIn("sample-id", self.sidecar()["projects"])

    def test_refused_close_marker_clears_when_its_target_is_gone_but_the_record_remains(self):
        self.sessions()
        self.rpc.terminals = [t for t in self.rpc.terminals if t["handle"] != "orphan"]
        shutil.rmtree(self.root.parent)
        self.refuse_tab_closes()
        self.run_sync()
        for snapshot in self.rpc.snapshots:
            snapshot["tabs"] = [tab for tab in snapshot["tabs"] if tab["id"] != "linked-tab"]
        report = self.run_sync()
        # The next target is refused too: only it is remembered now.
        self.assertEqual([["tab", self.repo["id"] + "::" + self.repo["path"], "agent"]],
                         self.sidecar()["projects"]["sample-id"]["refused_closes"][self.repo["id"]])
        self.assertTrue(report["settled"])

    def test_state_without_refusals_loads_and_malformed_refusals_are_rejected(self):
        from state import State, StateError
        import time
        path = self.state / "subyard-registration.json"
        data = self.sidecar()
        self.assertNotIn("refused_closes", data["projects"]["sample-id"])
        with State(self.state, False, time.monotonic() + 5):
            pass
        for value in ({"x": []}, {"x": [["tab", "w"]]}, {"": [["tab", "w", "t"]]}, []):
            data["projects"]["sample-id"]["refused_closes"] = value
            path.write_text(json.dumps(data))
            with self.assertRaises(StateError):
                with State(self.state, False, time.monotonic() + 5):
                    pass

    def test_foreign_tab_without_identity_still_shares_its_pty(self):
        self.rpc.snapshots = [
            {"worktree": self.repo["id"] + "::" + self.repo["path"],
             "tabs": [{"id": "mine", "type": "terminal", "ptyId": "shared"}]},
            {"worktree": self.other["id"] + "::" + self.other["path"], "tabs": [{"type": "terminal", "ptyId": "shared"}]},
        ]
        self.rpc.terminals = [self.terminal(self.repo, "shared", "h")]
        shutil.rmtree(self.root.parent)
        report = self.run_sync()
        self.assertEqual([], self.closes())
        self.assertEqual(set(), self.rpc.killed)
        self.assertEqual("protected", next(item["retention"] for item in report["cleanup"]
                                           if item["repoId"] == self.repo["id"]))

    def test_refused_fenced_stop_falls_back_to_the_handle_close_before_any_tab_close(self):
        self.rpc.snapshots = [{"worktree": self.repo["id"] + "::" + self.repo["path"],
                               "tabs": [{"id": "tab", "type": "terminal", "ptyId": "live"}]}]
        self.rpc.terminals = [self.terminal(self.repo, "live", "h-live")]
        shutil.rmtree(self.root.parent)
        original = self.rpc.call

        def refuse_stop(method, params=None, **kwargs):
            if method == "terminal.stopExact":
                raise self.error("Orca runtime rejected terminal.stopExact", rejected=True)
            return original(method, params, **kwargs)
        self.rpc.call = refuse_stop
        self.assertTrue(self.run_sync()["settled"])
        methods = [method for method, _ in self.closes()]
        self.assertEqual(["terminal.close", "session.tabs.close"], methods)

    def attempts(self, refuse):
        """Record every destructive attempt in order; refuse(method, params) rejects definitively."""
        original = self.rpc.call
        attempted = []

        def call(method, params=None, before_send=None):
            if method in ("terminal.stopExact", "terminal.close", "session.tabs.close"):
                attempted.append((method, params))
                if refuse(method, params):
                    if before_send:
                        before_send(self.rpc.runtime_id)
                    raise self.error("Orca runtime rejected " + method, rejected=True)
            return original(method, params, before_send=before_send)
        self.rpc.call = call
        return attempted

    def test_refused_stop_is_followed_directly_by_its_handle_close_with_two_live_ptys(self):
        self.rpc.snapshots = [{"worktree": self.repo["id"] + "::" + self.repo["path"],
                               "tabs": [{"id": "tab", "type": "terminal", "ptyId": "p"}]}]
        self.rpc.terminals = [self.terminal(self.repo, "p", "h-p"), self.terminal(self.repo, "q", "h-q")]
        shutil.rmtree(self.root.parent)
        attempted = self.attempts(lambda method, params: method == "terminal.stopExact"
                                  and params["expectedPtyIds"] == ["p"])
        self.assertTrue(self.run_sync()["settled"])
        self.assertEqual([("terminal.stopExact", "p"), ("terminal.close", "h-p"), ("terminal.stopExact", "q"),
                          ("session.tabs.close", "tab")],
                         [(method, (params.get("expectedPtyIds") or [params.get("terminal") or params.get("tabId")])[0])
                          for method, params in attempted])

    def test_refused_terminal_close_persists_and_handle_turnover_resumes_with_one_resend(self):
        self.rpc.snapshots = []
        self.rpc.terminals = [self.terminal(self.repo, "p", "h-old")]
        shutil.rmtree(self.root.parent)
        attempted = self.attempts(lambda method, params: method in ("terminal.stopExact", "terminal.close"))
        closes = lambda: [params["terminal"] for method, params in attempted if method == "terminal.close"]
        refused = lambda: self.sidecar()["projects"]["sample-id"]["refused_closes"][self.repo["id"]]
        self.assertTrue(self.run_sync()["settled"])
        self.assertEqual(["h-old"], closes())
        self.assertEqual([["close", "h-old", "p"]], refused())
        before = len(attempted)
        for apply in (True, False, True):
            report = self.run_sync(apply=apply)
            item = next(item for item in report["cleanup"] if item["repoId"] == self.repo["id"])
            self.assertEqual(("protected", True), (item["retention"], item.get("attention")))
        self.assertEqual(before, len(attempted), "a refused terminal close was sent again")
        # An Orca restart issues a new handle for the same PTY: the old marker no longer matches.
        self.rpc.terminals = [self.terminal(self.repo, "p", "h-new")]
        self.assertTrue(self.run_sync()["settled"])
        self.assertEqual(["h-old", "h-new"], closes())
        self.assertEqual([["close", "h-new", "p"]], refused())
        self.run_sync()
        self.assertEqual(["h-old", "h-new"], closes())

    def test_foreign_tab_without_identity_still_shares_its_terminal_handle(self):
        self.rpc.snapshots = [
            {"worktree": self.other["id"] + "::" + self.other["path"], "tabs": [{"type": "terminal", "terminal": "h"}]},
        ]
        self.rpc.terminals = [self.terminal(self.repo, "mine", "h")]
        shutil.rmtree(self.root.parent)
        report = self.run_sync()
        self.assertEqual([], self.closes())
        self.assertEqual(set(), self.rpc.killed)
        self.assertEqual("protected", next(item["retention"] for item in report["cleanup"]
                                           if item["repoId"] == self.repo["id"]))

    def test_refusal_markers_clear_when_the_record_is_no_longer_a_cleanup_candidate(self):
        for case in ("directory-reappears", "record-gone"):
            with self.subTest(case=case):
                self.setUp()
                self.rpc.snapshots = []
                self.rpc.terminals = [self.terminal(self.repo, "p", "h")]
                shutil.rmtree(self.root.parent)
                self.attempts(lambda method, params: True)
                self.run_sync()
                self.assertIn("refused_closes", self.sidecar()["projects"]["sample-id"])
                if case == "directory-reappears":
                    # Project files at the address again: the project is active once more.
                    project(self.workspaces)
                else:
                    self.rpc.repos = [repo for repo in self.rpc.repos if repo["id"] != self.repo["id"]]
                self.run_sync()
                self.assertNotIn("refused_closes", self.sidecar()["projects"].get("sample-id", {}))

class StateLockTests(unittest.TestCase):
    def test_applying_pass_waits_for_another_invocation_within_its_budget(self):
        import fcntl
        import time
        from state import State, StateError
        with tempfile.TemporaryDirectory(dir="/tmp") as directory:
            with State(directory, True, time.monotonic() + 5):
                pass
            holder = os.open(Path(directory) / "subyard-registration.lock", os.O_RDWR)
            self.addCleanup(os.close, holder)
            fcntl.flock(holder, fcntl.LOCK_EX)
            with self.assertRaisesRegex(StateError, "holds the lock"):
                with State(directory, True, time.monotonic() + 0.2):
                    pass
            release = threading.Timer(0.3, fcntl.flock, (holder, fcntl.LOCK_UN))
            started = time.monotonic()
            release.start()
            self.addCleanup(release.join)
            with State(directory, True, time.monotonic() + 5):
                self.assertGreaterEqual(time.monotonic() - started, 0.25)


class OwnershipInvariantTests(unittest.TestCase):
    """Enumerated small states under the PTY-kill effect model: cleaning removed record A never
    affects an object with another or unknown owner, and a completed cleanup leaves A empty."""

    A = {"id": "a", "path": "/w/a/src", "executionHostId": "local", "connectionId": None}
    B = {"id": "b", "path": "/w/b/src", "executionHostId": "local", "connectionId": None}
    WT = {"A": "a::/w/a/src", "B": "b::/w/b/src"}

    class Fence:
        def __init__(self, rpc):
            self.rpc = rpc

        def same_runtime(self, runtime_id):
            pass

        def read(self):
            from reconcile import _records, _session_snapshots, _terminal_census
            return (_records(self.rpc, "repo.list", "repos"), _session_snapshots(self.rpc),
                    _terminal_census(self.rpc))

        def authorize(self, read_set):
            pass

    def states(self):
        tab_opts = [None] + [(o, p, h, True) for o in "AB" for p in ("p", "q", None) for h in (None, "hx")]
        # The second tab may also lack any identity while still naming a PTY.
        second = tab_opts[:7] + [(o, p, None, False) for o in "AB" for p in ("p", "q")]
        row_opts = [None] + [(o, host, p, h) for o in "AB" for host in ("local", "remote")
                             for p in ("p", "q") for h in ("unique", "hx")]
        for t1, t2, r1, r2 in itertools.product(tab_opts, second, row_opts, row_opts):
            snapshots = {}
            for index, tab in enumerate((t1, t2)):
                if tab:
                    item = {"ptyId": tab[1]}
                    if tab[3]:
                        item["id"] = "t%d" % index
                    if tab[2]:
                        item["terminal"] = tab[2]
                    snapshots.setdefault(self.WT[tab[0]], []).append(item)
            rows = [{"ptyId": row[2], "worktreeId": self.WT[row[0]], "executionHostId": row[1],
                     "handle": "h%d" % index if row[3] == "unique" else "hx", "connected": True}
                    for index, row in enumerate((r1, r2)) if row]
            yield [{"worktree": w, "tabs": tabs} for w, tabs in snapshots.items()], rows

    def test_no_foreign_object_is_ever_affected(self):
        import reconcile
        from reconcile import _ownership, _remove_sessions
        counts = {"states": 0, "cleaned": 0, "protected": 0, "unresolved": 0, "violations": 0}
        with mock.patch.object(reconcile, "READBACK_INTERVAL", 0.0001), \
                mock.patch.object(reconcile, "READBACK_MAX_INTERVAL", 0.0001):
            for snapshots, rows in self.states():
                counts["states"] += 1
                rpc = Catalog()
                rpc.repos = [dict(self.A), dict(self.B)]
                rpc.snapshots, rpc.terminals = copy.deepcopy(snapshots), copy.deepcopy(rows)
                own_a = lambda worktree, host="local": worktree.startswith("a::") and host == "local"
                foreign_tabs = [tab for item in snapshots if not own_a(item["worktree"]) for tab in item["tabs"]]
                foreign_rows = [row for row in rows if not own_a(row["worktreeId"], row["executionHostId"])]
                foreign_keys = ({tab.get("ptyId") for tab in foreign_tabs} | {row["ptyId"] for row in foreign_rows}) - {None}
                try:
                    _remove_sessions(rpc, self.A, self.Fence(rpc), time.monotonic() + 0.05)
                    outcome = "cleaned"
                except reconcile.AmbiguousSession:
                    outcome = "protected"
                except reconcile.RpcError:
                    outcome = "unresolved"
                counts[outcome] += 1
                remaining_tabs = [tab for item in rpc.snapshots for tab in item["tabs"]]
                violated = (bool(foreign_keys & rpc.killed)
                            or any(tab not in remaining_tabs for tab in foreign_tabs)
                            or any(row not in rpc.terminals for row in foreign_rows))
                if outcome == "cleaned":
                    _, tabs, own_rows = _ownership(self.A, rpc.repos, rpc.snapshots, rpc.terminals)
                    violated = violated or bool(tabs or own_rows)
                counts["violations"] += violated
                self.assertFalse(violated, (snapshots, rows, outcome, rpc.killed))
        print("\nownership invariant:", counts)
        self.assertGreater(counts["cleaned"], 0)
        self.assertGreater(counts["protected"], 0)
