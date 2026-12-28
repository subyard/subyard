import json
import os
import shutil
from pathlib import Path
import socket
import subprocess
import sys
import tempfile
import threading
import unittest
from unittest import mock

from support import Catalog, COMPONENT, SOURCE, git, init_git, project


class MainTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(dir="/tmp")
        self.addCleanup(self.tmp.cleanup)
        self.workspaces = Path(self.tmp.name) / "workspaces"
        self.root = project(self.workspaces)
        self.state = Path(self.tmp.name) / "state"
        self.rpc = Catalog()

    def run_cli(self, command, *extra):
        # The hook searches first and hands the result to discover.
        found = subprocess.run([sys.executable, "-B", str(COMPONENT / "main.py"), "search",
                                "--workspaces", str(self.workspaces)],
                               capture_output=True, text=True, timeout=60, check=True).stdout if command == "discover" else ""
        result = subprocess.run([sys.executable, "-B", str(COMPONENT / "main.py"), command,
                                 "--host-name", "owner-host",
                                 "--workspaces", str(self.workspaces), "--state", str(self.state), *extra],
                                input=found, capture_output=True, text=True, timeout=60)
        self.assertEqual("", result.stderr)
        self.assertEqual(1, len(result.stdout.splitlines()))
        return result.returncode, json.loads(result.stdout)

    def start_server(self):
        metadata = self.state / "config/orca/orca-runtime.json"
        metadata.parent.mkdir(parents=True)
        self.state.chmod(0o700)
        endpoint = str(Path(self.tmp.name) / "socket")
        metadata.write_text(json.dumps({"transports": [{"kind": "unix", "endpoint": endpoint}],
                                       "runtimeId": "runtime-1", "authToken": "fixture-token"}))
        listener = socket.socket(socket.AF_UNIX)
        listener.bind(endpoint)
        listener.listen()
        listener.settimeout(0.05)
        stopped = threading.Event()
        failures = []
        workers = []

        def respond(connection):
            try:
                with connection:
                    connection.settimeout(2)
                    with connection.makefile("rb") as source:
                        request = json.loads(source.readline())
                    if request["authToken"] != "fixture-token":
                        raise AssertionError("wrong token")
                    result = self.rpc.call(request["method"], request.get("params"))
                    response = {"id": request["id"], "ok": True, "result": result,
                                "_meta": {"runtimeId": "runtime-1"}}
                    connection.sendall(json.dumps(response).encode() + b"\n")
            except Exception as error:
                failures.append(error)

        def serve():
            while not stopped.is_set():
                try:
                    connection, _ = listener.accept()
                except socket.timeout:
                    continue
                # Native Orca accepts parallel connections; pre-send fences read
                # through another connection while the mutation socket waits.
                worker = threading.Thread(target=respond, args=(connection,))
                workers.append(worker)
                worker.start()
            listener.close()

        thread = threading.Thread(target=serve)
        thread.start()

        def finish():
            stopped.set()
            thread.join(10)
            self.assertFalse(thread.is_alive())
            for worker in workers:
                worker.join(10)
                self.assertFalse(worker.is_alive())
            self.assertEqual([], failures)
        self.addCleanup(finish)

    def test_unavailable_runtime_outputs_nonzero_json_without_creating_status_state(self):
        code, report = self.run_cli("status")
        self.assertNotEqual(0, code)
        self.assertFalse(report["ready"])
        self.assertFalse(report["settled"])
        self.assertEqual(1, report["total"])
        self.assertTrue(report["errors"])
        self.assertFalse(self.state.exists())

    def test_settlement_is_reported_and_exit_code_stays_strict_readiness(self):
        self.start_server()
        code, report = self.run_cli("sync")
        self.assertEqual((0, True, True), (code, report["ready"], report["settled"]))
        # A protected record of a removed project settles the pass; readiness stays strict.
        self.rpc.repos[0]["projectGroupId"] = "foreign-group"
        shutil.rmtree(self.root.parent)
        for command in ("sync", "status"):
            code, report = self.run_cli(command)
            self.assertEqual((1, False, True), (code, report["ready"], report["settled"]), report)
            self.assertEqual("protected", report["cleanup"][0]["retention"])

    def test_exhausted_shared_deadline_never_settles(self):
        code, report = self.run_cli("sync", "--deadline", "0")
        self.assertEqual((1, False, False), (code, report["ready"], report["settled"]))
        self.assertTrue(report["errors"])

    def assert_source_observer_binding_survives_helper_repair(self, change, shadow=None):
        nested = self.root / ".build" / "nested"
        init_git(nested)
        self.start_server()
        self.assertEqual(0, self.run_cli("discover")[0])

        def metadata():
            return {str(path): (path.stat().st_ino, path.stat().st_mode, path.stat().st_size,
                                path.stat().st_mtime_ns, path.stat().st_ctime_ns)
                    for base in (self.workspaces, self.state)
                    for path in (base, *base.rglob("*"))}

        before = metadata()
        output = Path(self.tmp.name) / "observations"
        output.mkdir()
        environment = dict(os.environ, ORCA_TEST_NATIVE_WORKSPACES=str(self.workspaces),
                           ORCA_TEST_NATIVE_STATE=str(self.state))
        cwd = None
        marker = Path(self.tmp.name) / "shadow-imported"
        if shadow:
            imports = Path(self.tmp.name) / "shadow-imports"
            imports.mkdir()
            module = "dataclasses" if shadow == "cwd" else "ctypes"
            (imports / (module + ".py")).write_text(
                f"with open({str(marker)!r}, 'w') as marker:\n    marker.write('executed')\n"
                "raise RuntimeError('untrusted fixture import executed')\n")
            if shadow == "cwd":
                cwd = imports
            else:
                environment["PYTHONPATH"] = str(imports)
        fixture = SOURCE.parents[2] / "tests" / "orca-profile-resource.sh"
        # This batch includes multiple observations, drift checks and helper repair.
        result = subprocess.run(["bash", str(fixture), "--source-observer-fixture", str(output)],
                                env=environment, cwd=cwd, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=300)
        self.assertFalse(marker.exists(), "source observer executed an untrusted import")
        self.assertEqual(0, result.returncode, result.stdout + result.stderr)
        observations = [json.loads((output / (name + ".json")).read_text())
                        for name in ("current", "stale", "repaired")]
        self.assertEqual(["current", "stale", "current"], [item["state"] for item in observations])
        binding = observations[0]["hook_binding"]
        self.assertEqual(64, len(binding))
        self.assertTrue(all(item["hook_binding"] == binding for item in observations))
        self.assertEqual(before, metadata(), "read-only source observation changed native files")
        if change == "replace":
            nested.rename(Path(self.tmp.name) / "original-repository")
            init_git(nested)
        else:
            # Git now resolves another work tree for the same repository.
            elsewhere = Path(self.tmp.name) / "elsewhere"
            elsewhere.mkdir()
            git(nested, "config", "core.worktree", str(elsewhere))
        self.rpc.calls.clear()
        with mock.patch.dict(os.environ, {"SUBYARD_ORCA_REGISTRATION_SCOPE": binding}):
            code, report = self.run_cli("sync")
        self.assertNotEqual(0, code)
        self.assertIn("changed while the command ran", " ".join(report["errors"]))
        self.assertTrue(all(method.endswith(".list") for method, _ in self.rpc.calls))

    def test_stale_helper_source_binding_rejects_repository_replacement_after_repair(self):
        self.assert_source_observer_binding_survives_helper_repair("replace")

    def test_stale_helper_source_binding_rejects_Git_config_drift_after_repair(self):
        self.assert_source_observer_binding_survives_helper_repair("config")

    def test_source_observer_ignores_cwd_stdlib_shadow(self):
        self.assert_source_observer_binding_survives_helper_repair("replace", shadow="cwd")

    def test_source_observer_ignores_PYTHONPATH_stdlib_shadow(self):
        self.assert_source_observer_binding_survives_helper_repair("config", shadow="path")

    def test_full_cli_wire_sync_status_and_manual_membership_repair(self):
        init_git(self.root / "nested")
        self.start_server()
        self.assertEqual(0, self.run_cli("discover")[0])
        code, report = self.run_cli("sync")
        self.assertEqual(0, code, report)
        self.assertEqual((2, 2), (report["registered"], report["total"]))
        self.assertEqual("Sample / owner-host", self.rpc.groups[0]["name"])
        self.rpc.calls.clear()
        code, report = self.run_cli("status")
        self.assertEqual(0, code, report)
        self.assertTrue(all(method.endswith(".list") for method, _ in self.rpc.calls))
        self.rpc.repos[1]["projectGroupId"] = None
        code, report = self.run_cli("status")
        self.assertNotEqual(0, code)
        self.assertEqual((1, 2), (report["registered"], report["total"]))
        self.assertEqual(0, self.run_cli("sync")[0])
        self.assertEqual(1, len(self.rpc.groups))

    @unittest.skipIf(os.geteuid() == 0, "root bypasses directory permissions")
    def test_discover_only_warns_about_a_directory_it_cannot_search(self):
        closed = self.root / "closed"
        closed.mkdir(mode=0)
        self.addCleanup(closed.chmod, 0o755)
        init_git(self.root / "nested")
        self.start_server()
        code, report = self.run_cli("discover")
        self.assertEqual((0, 2), (code, report["registered"]), report)
        self.assertEqual(["Directories that cannot be searched for repositories: 1, such as " + str(closed)],
                         report["warnings"])
        self.assertEqual([], self.run_cli("status")[1]["warnings"])

    def test_broken_nested_git_does_not_stop_the_cleanup_of_a_deleted_checkout(self):
        deleted, broken = self.root / "deleted", self.root / "broken"
        init_git(deleted)
        self.start_server()
        self.assertEqual(2, self.run_cli("discover")[1]["registered"])
        shutil.rmtree(deleted)
        broken.mkdir()
        (broken / ".git").write_text("gitdir: /nonexistent\n")
        code, report = self.run_cli("discover")
        self.assertEqual(0, code, report)
        self.assertEqual([str(self.root)], [repo["path"] for repo in self.rpc.repos])
        self.assertEqual(["Repositories that Git could not verify: 1, such as " + str(broken)], report["warnings"])

    def test_cli_capacity_refuses_new_roots_and_recovers_after_a_slot_is_freed(self):
        # Synthetic native records exercise real CLI/RPC without mass Git roots.
        self.rpc.repos = [{"id": "manual-" + str(index), "path": "/manual/" + str(index),
                           "kind": "folder"} for index in range(1000)]
        self.start_server()
        for command in ("discover", "status", "sync"):
            code, report = self.run_cli(command)
            self.assertNotEqual(0, code)
            self.assertEqual(1, report["deferred"])
            self.assertIn("admission limit reached", " ".join(report["errors"]))
            self.assertEqual(1000, len(self.rpc.repos))
            self.assertEqual([], self.rpc.groups)
        self.assertTrue(all(method.endswith(".list") for method, _ in self.rpc.calls))
        self.rpc.repos.pop()
        code, report = self.run_cli("sync")
        self.assertEqual(0, code, report)
        self.assertEqual((1, 1, 0), (report["registered"], report["total"], report["deferred"]))
        self.assertEqual(1000, len(self.rpc.repos))
        self.assertEqual(str(self.root), self.rpc.repos[-1]["path"])

    def test_sync_and_periodic_discovery_prune_missing_ungrouped_git_checkouts(self):
        self.start_server()
        self.assertEqual(0, self.run_cli("sync")[0])
        for command in ("sync", "discover"):
            with self.subTest(command=command):
                path = self.root / ".build/cleanup-trial" / command
                init_git(path)
                repo = self.rpc.call("repo.add", {"path": str(path), "kind": "git"})["repo"]
                # Confirm the real native identity while the checkout is present.
                self.assertEqual(0, self.run_cli("sync")[0])
                self.rpc.repos[-1]["projectGroupId"] = None
                shutil.rmtree(path)
                code, report = self.run_cli(command)
                self.assertEqual(0, code, report)
                self.assertNotIn(repo["id"], [record["id"] for record in self.rpc.repos])
                self.assertEqual(0, self.run_cli(command)[0])

    def test_fifo_project_metadata_fails_promptly_without_hanging_discovery(self):
        metadata = self.root.parent / ".subyard-meta.json"
        metadata.unlink()
        os.mkfifo(metadata)
        code, report = self.run_cli("status")
        self.assertNotEqual(0, code)
        self.assertTrue(report["errors"])

    def test_fifo_runtime_metadata_fails_promptly_without_hanging_transport(self):
        metadata = self.state / "config/orca/orca-runtime.json"
        metadata.parent.mkdir(parents=True)
        os.mkfifo(metadata)
        code, report = self.run_cli("status")
        self.assertNotEqual(0, code)
        self.assertTrue(report["errors"])

    def test_concurrent_cli_processes_share_durable_group_identity(self):
        self.start_server()
        command = [sys.executable, "-B", str(COMPONENT / "main.py"), "sync",
                   "--workspaces", str(self.workspaces), "--state", str(self.state)]
        children = [subprocess.Popen(command, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
                    for _ in range(2)]
        for child in children:
            stdout, stderr = child.communicate(timeout=60)
            self.assertEqual("", stderr)
            self.assertEqual(0, child.returncode, stdout)
            self.assertTrue(json.loads(stdout)["ready"])
        self.assertEqual((1, 1), (len(self.rpc.groups), len(self.rpc.repos)))

    def test_nonregular_lock_file_is_rejected_without_blocking(self):
        self.state.mkdir()
        os.mkfifo(self.state / "subyard-registration.lock")
        code, report = self.run_cli("status")
        self.assertNotEqual(0, code)
        self.assertTrue(report["errors"])

    def test_missing_metadata_projection_matches_native_catalog_after_publication(self):
        import discovery
        from reconcile import reconcile
        metadata = self.root.parent / '.subyard-meta.json'
        payload = metadata.read_text()
        metadata.unlink()
        projection = {'schema': 1, 'missingMetadata': [
            {'root': str(self.root.parent), 'payload': payload}]}
        with mock.patch.object(discovery, 'metadata_projection', projection):
            projected_scan = discovery.discover(self.workspaces)
            projected = reconcile(projected_scan, self.rpc, self.state, apply=False,
                                  host_name='owner-host')
        self.assertFalse(metadata.exists())
        metadata.write_text(payload)
        actual = reconcile(discovery.discover(self.workspaces), self.rpc, self.state,
                           apply=False, host_name='owner-host')
        self.assertEqual(projected['scopeDigest'], actual['scopeDigest'])
        self.assertEqual(projected['catalogDigest'], actual['catalogDigest'])
        # Only native catalog changes that affect the projected registration are bound.
        record = {'id': 'foreign', 'path': '/elsewhere', 'kind': 'folder'}
        self.rpc.repos.append(record)
        unrelated = reconcile(discovery.discover(self.workspaces), self.rpc, self.state,
                              apply=False, host_name='owner-host')
        self.assertEqual(projected['catalogDigest'], unrelated['catalogDigest'])
        record['path'] = str(self.root)
        drift = reconcile(discovery.discover(self.workspaces), self.rpc, self.state,
                          apply=False, host_name='owner-host')
        self.assertNotEqual(projected['catalogDigest'], drift['catalogDigest'])
