import importlib.util
import hashlib
import json
import os
import pathlib
import tempfile
import subprocess
import signal
import shlex
import time
import unittest
from unittest import mock


PROFILE = pathlib.Path(__file__).resolve().parents[1]
spec = importlib.util.spec_from_file_location("sink_full_cleanup", PROFILE / "full-cleanup.py")
owner = importlib.util.module_from_spec(spec)
spec.loader.exec_module(owner)


class SinkOwnershipTests(unittest.TestCase):
    def test_route_namespace_removes_empty_producer_ancestors_and_preserves_peers(self):
        declaration = json.loads((PROFILE / "profile.json").read_bytes())
        script = (owner.ROOT / "scripts/03-create-subyard.sh").read_text()
        start = script.index("service_route_device() {")
        producer = script[start:script.index("\n", start) + 1]
        start = script.index("reconcile_service_route_mount() {")
        producer += script[start:script.index("\n}\n", start) + 3]
        route_root = declaration["infrastructure_service"]["route_root"]
        for mode in ("empty", "foreign"):
            with self.subTest(mode=mode):
                home = self.root / mode
                home.mkdir(mode=0o700)
                # Execute the actual producer function with only its Incus/logging
                # boundaries doubled; do not copy its mkdir or mount implementation.
                subprocess.run(["bash", "-eu", "-c", "PROJ=(--project fixture); device_exists() { return 1; }; incus() { :; }; ok() { :; };\n" + producer + "\nreconcile_service_route_mount " + shlex.quote(route_root)],
                               env=dict(os.environ, SUBYARD_HOME=str(home), YARD_INSTANCE_NAME="fixture"), check=True, capture_output=True)
                route = home / "e2e/routes/default"
                if mode != "empty":
                    route.mkdir()
                    (route / "route.tsv").write_text("synthetic owned route")
                    peer = home / "e2e/routes/foreign-yard"
                    peer.mkdir()
                    (peer / "foreign.control").write_text("preserve")
                    (home / "e2e/foreign.control").write_text("preserve")
                paths = [item["path"].replace("{yard}", "default") for item in declaration.get("managed_paths", []) if item["root"] == "data"]
                engine = str(owner.ROOT / "bin/yard")
                tree = json.loads(subprocess.run([engine, "_teardown-guard", "capture-tree"], input=json.dumps({"Path": str(home), "Entries": [], "Scoped": True, "OwnedPaths": paths}).encode(),
                                                 check=True, capture_output=True).stdout)
                plan = {"Installation": {"operatorUid": os.getuid()}, "Trees": [tree]}
                path = self.root / (mode + ".plan.json")
                body = json.dumps(plan).encode()
                self.write(path, body, 0o600)
                subprocess.run([engine, "_teardown-guard", "remove-files"],
                               env=dict(os.environ, SUBYARD_TEARDOWN_PLAN=str(path), SUBYARD_TEARDOWN_PLAN_SHA256=hashlib.sha256(body).hexdigest()), check=True, capture_output=True)
                self.assertFalse(route.exists())
                if mode == "empty":
                    self.assertFalse(home.exists(), "approved artifact remains: data")
                else:
                    self.assertEqual((peer / "foreign.control").read_text(), "preserve")
                    self.assertEqual((home / "e2e/foreign.control").read_text(), "preserve")

    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory(prefix="subyard-sink-cleanup-", dir="/tmp")
        self.addCleanup(self.temporary.cleanup)
        self.root = pathlib.Path(self.temporary.name)
        self.service = self.root / "subyard-test-vms-host-sink.service"
        self.timer = self.root / "subyard-test-vms-host-sink.timer"
        self.helper = self.root / "sink"
        self.engine = self.root / "engine"
        self.environment = {
            "SUBYARD_HOME": str(self.root / "owner-data"),
            "SUBYARD_TEST_VMS_SINK_PATH": str(self.helper),
            "SUBYARD_TEST_VMS_SINK_SERVICE_PATH": str(self.service),
            "SUBYARD_TEST_VMS_SINK_TIMER_PATH": str(self.timer),
            "SUBYARD_DISPATCHER_PATH": str(self.engine),
        }

    def write(self, path, data, mode):
        path.write_bytes(data)
        path.chmod(mode)

    def render_service(self, home):
        # Run the installer's own rendering with only its inputs supplied.
        script = (owner.ROOT / "scripts/install-test-vms-host-sink.sh").read_text()
        start = script.index('sink_replacement="${SINK_PATH')
        end = script.index('"$SERVICE_TEMPLATE" > "$service_candidate"\n', start)
        renderer = script[start:end] + '"$SERVICE_TEMPLATE"\n'
        environment = dict(os.environ, SINK_PATH=str(self.helper), SUBYARD_HOME=home, SUBYARD_CONFIG_HOME=str(self.root / "owner-config"),
                           operator_gid=str(os.getgid()), SERVICE_TEMPLATE=str(owner.ROOT / "config/systemd/subyard-test-vms-host-sink.service.in"))
        return subprocess.run(["bash", "-euc", renderer], env=environment, check=True, capture_output=True).stdout

    def install(self, home=None, service=None):
        self.write(self.service, service if service is not None else self.render_service(home or self.environment["SUBYARD_HOME"]), 0o644)
        self.write(self.timer, (owner.ROOT / "config/systemd/subyard-test-vms-host-sink.timer.in").read_bytes(), 0o644)
        self.write(self.engine, b"synthetic native engine", 0o755)
        self.write(self.helper, self.engine.read_bytes(), 0o755)
        wants = self.root / "timers.target.wants"
        wants.mkdir(mode=0o755)
        (wants / self.timer.name).symlink_to(self.timer)

    def test_matching_inventory_is_read_only_and_complete(self):
        self.install()
        before = {str(path): (path.lstat().st_mode, path.lstat().st_uid, path.lstat().st_gid, path.lstat().st_ino, path.lstat().st_size, path.lstat().st_mtime_ns, path.lstat().st_ctime_ns) for path in self.root.rglob("*")}
        plan = owner.assess(self.environment, system_uid=os.getuid(), inventory=[])
        self.assertEqual(len(plan["artifacts"]), 4)
        self.assertEqual(plan["services"][0]["units"], [self.timer.name, self.service.name])
        self.assertFalse(plan["preserved"])
        after = {str(path): (path.lstat().st_mode, path.lstat().st_uid, path.lstat().st_gid, path.lstat().st_ino, path.lstat().st_size, path.lstat().st_mtime_ns, path.lstat().st_ctime_ns) for path in self.root.rglob("*")}
        self.assertEqual(before, after)

    def test_failed_assessment_names_its_reason_on_stderr(self):
        self.install()
        self.service.unlink()
        result = subprocess.run(["python3", "-B", str(PROFILE / "full-cleanup.py"), "--assess"], env=dict(os.environ, **self.environment),
                                capture_output=True, text=True, timeout=60)
        self.assertEqual(result.returncode, 1)
        self.assertEqual(result.stdout, "")
        self.assertEqual(result.stderr.strip().splitlines()[-1],
                         "test-vms full cleanup ownership assessment failed: sink artifacts lack a service establishing their installation owner; preserve sink artifacts")

    def test_failure_reasons_are_one_bounded_line(self):
        self.assertEqual(owner.failure_reason(KeyError("SUBYARD_HOME")), "missing context SUBYARD_HOME")
        self.assertEqual(owner.failure_reason(subprocess.CalledProcessError(1, ["incus", "list"])), "incus exited 1")
        self.assertEqual(owner.failure_reason(subprocess.TimeoutExpired(["/usr/bin/incus", "list"], 10)), "incus timed out")
        self.assertEqual(owner.failure_reason(PermissionError(13, "Permission denied", "/private/file")), "Permission denied: /private/file")
        self.assertEqual(owner.failure_reason(FileNotFoundError("/missing")), "FileNotFoundError: /missing")
        self.assertEqual(owner.failure_reason(owner.OwnershipError("first\nsecond" + "x" * 400)), ("first second" + "x" * 400)[:300])
        self.assertEqual(owner.failure_reason(ValueError("invalid literal for int() with base 10: 'environment value'")), "ValueError")

    def test_service_rendered_by_the_previous_installer_is_owned(self):
        rendered = self.render_service(self.environment["SUBYARD_HOME"])
        line = b'Environment="SUBYARD_CONFIG_HOME=' + str(self.root / "owner-config").encode() + b'"\n'
        self.assertIn(line, rendered)
        self.install(service=rendered.replace(line, b""))
        plan = owner.assess(self.environment, system_uid=os.getuid(), inventory=[])
        self.assertEqual(len(plan["artifacts"]), 4)

    def test_edited_service_is_not_owned(self):
        rendered = self.render_service(self.environment["SUBYARD_HOME"])
        for edited in (rendered + b"# foreign edit\n", rendered.replace(b"SUBYARD_CONFIG_HOME=/", b"SUBYARD_CONFIG_HOME=")):
            with self.subTest(edited=edited):
                self.install(service=edited)
                with self.assertRaisesRegex(ValueError, "differs from its exact owned template"):
                    owner.assess(self.environment, system_uid=os.getuid(), inventory=[])
                for path in (self.root / "timers.target.wants").iterdir():
                    path.unlink()
                (self.root / "timers.target.wants").rmdir()

    def test_foreign_data_home_preserves_another_producer(self):
        self.install(str(self.root / "foreign-data"))
        plan = owner.assess(self.environment, system_uid=os.getuid(), inventory=[])
        self.assertFalse(plan["artifacts"])
        self.assertFalse(plan["services"])
        self.assertTrue(plan["preserved"])
        self.assertTrue(self.helper.is_file())

    def test_other_producer_retains_shared_service_and_evidence(self):
        self.install()
        foreign = [{"project": "foreign-project", "expanded_config": {"user.subyard.test_vms_spool_schema": "1"}}]
        plan = owner.assess(self.environment, system_uid=os.getuid(), inventory=foreign)
        self.assertFalse(plan["artifacts"])
        self.assertFalse(plan["services"])
        self.assertTrue(plan["preservedRoots"])
        self.assertTrue(self.service.exists())

    def test_retained_incident_without_owner_refuses_full_cleanup(self):
        self.install()
        directory = pathlib.Path(self.environment["SUBYARD_HOME"]) / "logs/test-vms-broker-incidents"
        directory.mkdir(mode=0o700, parents=True)
        path = directory / "retained.json"
        self.write(path, b'{"source":"unknown-producer"}', 0o640)
        plan = owner.assess(self.environment, system_uid=os.getuid(), inventory=[])
        self.assertTrue(plan["blockers"])
        self.assertFalse(plan["artifacts"])
        self.assertTrue(path.exists())

    def test_private_matching_incident_is_conditional_and_checked_without_mutation(self):
        self.install()
        self.environment["SUBYARD_FULL_CLEANUP_SOURCES"] = '["default"]'
        directory = pathlib.Path(self.environment["SUBYARD_HOME"]) / "logs/test-vms-broker-incidents"
        directory.mkdir(mode=0o700, parents=True)
        record = directory / "retained.json"
        self.write(record, b'{"source":"default"}', 0o600)
        host = directory / "host"
        host.mkdir(mode=0o700)
        self.write(host / record.name, b'{"observed_at":"2026-10-13T00:00:00Z","timing":"after incident"}', 0o600)
        with mock.patch.object(owner, "verify_evidence", side_effect=PermissionError()):
            plan = owner.assess(self.environment, system_uid=os.getuid(), inventory=[])
        self.assertTrue(plan["conditional"])
        self.assertFalse(plan["blockers"])
        self.assertTrue(plan["services"])
        before = {str(path): path.read_bytes() for path in directory.rglob("*.json")}
        owner.verify_private(self.environment, inventory=[])
        self.assertEqual(before, {str(path): path.read_bytes() for path in directory.rglob("*.json")})
        self.write(record, b'{"source":"foreign"}', 0o600)
        with self.assertRaises(ValueError):
            owner.verify_private(self.environment, inventory=[])
        self.assertTrue(self.service.exists())
        self.assertTrue(record.exists())

    def test_private_proof_refuses_new_foreign_producer_and_orphan_host_evidence(self):
        self.install()
        self.environment["SUBYARD_FULL_CLEANUP_SOURCES"] = '["default"]'
        with self.assertRaises(ValueError):
            owner.verify_private(self.environment, inventory=[{"project":"foreign", "config":{"user.subyard.test_vms_spool_schema":"1"}}])
        directory = pathlib.Path(self.environment["SUBYARD_HOME"]) / "logs/test-vms-broker-incidents/host"
        directory.mkdir(mode=0o700, parents=True)
        self.write(directory / "orphan.json", b'{"observed_at":"2026-10-13T00:00:00Z","timing":"after incident"}', 0o600)
        with self.assertRaises(ValueError):
            owner.verify_private(self.environment, inventory=[])

    def test_missing_owner_unsafe_helper_and_foreign_uid_refuse(self):
        self.install()
        with self.assertRaises(ValueError):
            owner.assess(self.environment, system_uid=os.getuid() + 1, inventory=[])
        self.helper.unlink()
        self.helper.symlink_to(self.engine)
        with self.assertRaises(ValueError):
            owner.assess(self.environment, system_uid=os.getuid(), inventory=[])
        self.service.unlink()
        with self.assertRaises(ValueError):
            owner.assess(self.environment, system_uid=os.getuid(), inventory=[])


class RecipePreflightTests(unittest.TestCase):
    def test_installer_precedes_required_recipe_cases_and_failures_stop(self):
        required = ["TestBaseRecipeInstallerContract", "TestBaseRecipeInstallerContract/subyard-pair",
                    "TestBaseRecipeInstallerContract/android-test",
                    "TestServicePoolFenceIsAtomicWithAdmissionAndDoesNotRevokeBeforeStop",
                    "TestServiceProfileAndNativePoolBindingAgree",
                    "TestServiceContextRereadsShippedPresetAndPreservesCustomPort",
                    "TestServiceRemovedRuntimeIsAbsentForReleaseAdmission"]
        for kind in ("pass", "missing", "skip", "installer-failure", "full", "full-after-core", "preflight-after-core"):
            with self.subTest(kind=kind), tempfile.TemporaryDirectory(dir="/tmp") as directory:
                root = pathlib.Path(directory)
                runner = root / "config/profiles/test-vms/tests/run.sh"
                runner.parent.mkdir(parents=True)
                runner.write_bytes((PROFILE / "tests/run.sh").read_bytes())
                (root / "tests").mkdir()
                (root / "tests/install-incus-data-home.sh").write_text(
                    'printf "installer\\n" >> "$CHECK_ORDER"\nexit "${INSTALLER_EXIT:-0}"\n')
                (runner.parent / "test_full_cleanup.py").write_text('')
                (runner.parent / "test_service_route.py").write_text('')
                observer = root / "dev/e2e/staging-reliability-test.py"
                observer.parent.mkdir(parents=True)
                observer.write_text('')
                (observer.parent / 'pregrant-creation-observer-test.py').write_text('')
                tools = root / "tools"
                tools.mkdir()
                events = [dict(Action="skip" if kind == "skip" and index == 1 else "pass", Test=name)
                          for index, name in enumerate(required) if kind != "missing" or index != 1]
                go = tools / "go"
                go.write_text('#!/bin/bash\nprintf "go\\n" >> "$CHECK_ORDER"\n' +
                              'printf \'%s\\n\' ' + shlex.quote('\n'.join(map(json.dumps, events))) + '\n')
                go.chmod(0o700)
                order = root / "order"
                environment = dict(os.environ, PATH=str(tools)+":"+os.environ["PATH"], CHECK_ORDER=str(order),
                                   INSTALLER_EXIT="23" if kind == "installer-failure" else "0")
                environment.pop("SUBYARD_E2E_LOCAL_EVIDENCE", None)
                environment.pop("SUBYARD_CORE_INSTALLER_CHECKED", None)
                if kind.endswith("-after-core"):
                    environment["SUBYARD_CORE_INSTALLER_CHECKED"] = "1"
                # Only a full run after the passed core suite of `make verify` skips the installer.
                arguments = [] if kind.startswith("full") else ["--preflight"]
                result = subprocess.run(["bash", str(runner), *arguments], env=environment,
                                        capture_output=True, text=True, timeout=5)
                self.assertEqual(result.returncode == 0, kind not in ("missing", "skip", "installer-failure"),
                                 result.stdout + result.stderr)
                expected = {"installer-failure": ["installer"], "full-after-core": ["go"]}.get(kind, ["installer", "go"])
                self.assertEqual(order.read_text().splitlines(), expected)


class AcceptanceRunnerTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix="subyard-sink-acceptance-", dir="/tmp")
        self.addCleanup(temporary.cleanup)
        self.root = pathlib.Path(temporary.name)
        self.root.chmod(0o700)
        for directory in ("config", "config/profiles", "config/profiles/test-vms",
                          "config/profiles/test-vms/tests", "config/profiles/test-vms/tests/e2e",
                          "dev", "dev/e2e"):
            (self.root / directory).mkdir(mode=0o700)
        self.runner = self.root / "config/profiles/test-vms/tests/e2e/acceptance.sh"
        self.runner.write_bytes((PROFILE / "tests/e2e/acceptance.sh").read_bytes())
        self.runner.chmod(0o755)
        controller = self.root / "dev/e2e/p0-acceptance.sh"
        controller.write_text("""#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$@" > "$CONTROLLER_STATE/argv"
printf '%s\\n' "$$" > "$CONTROLLER_STATE/pid"
printf 'controller output\\n'
printf 'controller error\\n' >&2
if [ "${CONTROLLER_SIGNAL:-0}" = 1 ]; then exec sleep 30; fi
exit "${CONTROLLER_EXIT:-0}"
""")
        controller.chmod(0o755)
        preflight = self.root / "config/profiles/test-vms/tests/run.sh"
        preflight.write_text('exit "${PREFLIGHT_EXIT:-0}"\n')
        broker = self.root / "dev/agent-e2e.sh"
        broker.write_text('printf "%s\\n" "$@" > "$CONTROLLER_STATE/broker-argv"\nprintf "invocation\\n" >> "$CONTROLLER_STATE/broker-history"\nprintf "%s\\n" "$@" >> "$CONTROLLER_STATE/broker-history"\nexit "${BROKER_EXIT:-0}"\n')
        self.bundle = self.root / "candidate.tar.gz"
        self.bundle.write_bytes(b"frozen candidate")
        self.environment = dict(os.environ, CONTROLLER_STATE=str(self.root),
                                SUBYARD_E2E_CANDIDATE_BUNDLE=str(self.bundle),
                                SUBYARD_E2E_CANDIDATE_SHA256=hashlib.sha256(self.bundle.read_bytes()).hexdigest())
        self.environment.pop("SUBYARD_E2E_ROLLOUT_YARD", None)

    def test_full_uninstall_lane_slot_and_native_exit_are_preserved(self):
        for code in (0, 23):
            with self.subTest(code=code):
                result = subprocess.run(["bash", str(self.runner), "--slot", "2", "--lane", "full-uninstall"],
                                        env=dict(self.environment, CONTROLLER_EXIT=str(code)),
                                        capture_output=True, text=True, timeout=5)
                self.assertEqual(result.returncode, code)
                self.assertEqual((self.root / "argv").read_text().splitlines(),
                                 ["--slot", "2", "--lane", "full-uninstall"])
                self.assertTrue(result.stdout.endswith("controller output\n"))
                self.assertEqual(result.stderr, "controller error\n")

    def test_default_preserves_all_required_lanes(self):
        result = subprocess.run(["bash", str(self.runner), "--slot", "2"],
                                env=self.environment, capture_output=True, text=True, timeout=5)
        self.assertEqual(result.returncode, 0, result.stderr)
        invocations = (self.root / "broker-history").read_text().split("invocation\n")[1:]
        self.assertEqual(len(invocations), 3)
        arguments = invocations[0].splitlines()
        self.assertEqual(arguments[:10], ["--slot", "2", "--type", "android-test", "--purpose", "broker-cold-upgrade", "--vm", "1",
                                          "--disk", "50GiB"])
        self.assertEqual(arguments[-2:], ["dev/e2e/staging-reliability.sh", "--supported-upgrade"])
        service_arguments = invocations[1].splitlines()
        self.assertEqual(service_arguments[:8], ["--slot", "2", "--type", "android-test", "--purpose", "service-container", "--vm", "1"])
        self.assertEqual(service_arguments[-1], "config/profiles/test-vms/tests/e2e/service-container-guest.sh")
        memory_arguments = invocations[2].splitlines()
        self.assertEqual(memory_arguments[:8], ["--slot", "2", "--type", "android-test", "--purpose", "broker-memory-boundary", "--vm", "1"])
        self.assertEqual(memory_arguments[9:], ["timeout", "--signal=TERM", "--kill-after=120", "7200", "bash",
                                              "config/profiles/test-vms/tests/e2e/broker-memory-boundary.sh", "--lease-expiry"])
        self.assertEqual((self.root / "argv").read_text().splitlines(), ["--slot", "2", "--lane", "full-uninstall"])

    def test_memory_boundary_uses_lease_expiry_mode_without_cold_upgrade_bundle(self):
        for status in (0, 23):
            with self.subTest(status=status):
                environment = dict(self.environment, BROKER_EXIT=str(status),
                                   SUBYARD_E2E_CANDIDATE_BUNDLE="", SUBYARD_E2E_CANDIDATE_SHA256="",
                                   SUBYARD_E2E_ROLLOUT_YARD="existing-broker")
                result = subprocess.run(["bash", str(self.runner), "--slot", "2", "--lane", "memory-boundary"],
                                        env=environment, capture_output=True, text=True, timeout=5)
                self.assertEqual(result.returncode, status, result.stderr)
                arguments = (self.root / "broker-argv").read_text().splitlines()
                self.assertEqual(arguments[:4], ["--yard", "existing-broker", "--slot", "2"])
                self.assertEqual(arguments[-7:], ["timeout", "--signal=TERM", "--kill-after=120", "7200", "bash",
                                                 "config/profiles/test-vms/tests/e2e/broker-memory-boundary.sh", "--lease-expiry"])
                self.assertFalse((self.root / "argv").exists())

    def test_explicit_rollout_route_is_preserved(self):
        result = subprocess.run(["bash", str(self.runner), "--slot", "2", "--lane", "service-container"],
                                env=dict(self.environment, SUBYARD_E2E_ROLLOUT_YARD="existing-broker"),
                                capture_output=True, text=True, timeout=5)
        self.assertEqual(result.returncode, 0, result.stderr)
        arguments = (self.root / "broker-argv").read_text().splitlines()
        self.assertEqual(arguments[:4], ["--yard", "existing-broker", "--slot", "2"])

    def test_failed_prerequisite_or_cold_lane_stops_dependent_work(self):
        for setting in ({"PREFLIGHT_EXIT": "23"}, {"BROKER_EXIT": "23"},
                        {"SUBYARD_E2E_CANDIDATE_SHA256": "0" * 64}):
            with self.subTest(setting=setting):
                result = subprocess.run(["bash", str(self.runner), "--slot", "2"],
                                        env=dict(self.environment, **setting), capture_output=True, text=True, timeout=5)
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse((self.root / "argv").exists())
                if "PREFLIGHT_EXIT" in setting:
                    self.assertFalse((self.root / "broker-argv").exists())

    def test_invalid_arguments_never_enter_controller(self):
        for arguments in ([], ["--slot"], ["--slot", "0"], ["--slot", "-1"],
                          ["--slot", "01"], ["--slot", "x"], ["--slot", "1", "extra"],
                          ["--slot", "1", "--slot", "2"], ["--slot", "1", "--lane", "smoke"]):
            with self.subTest(arguments=arguments):
                result = subprocess.run(["bash", str(self.runner), *arguments],
                                        env=self.environment, capture_output=True, timeout=5)
                self.assertEqual(result.returncode, 2)
                self.assertFalse((self.root / "argv").exists())

    def test_controller_replaces_adapter_and_receives_signal(self):
        process = subprocess.Popen(["bash", str(self.runner), "--slot", "1", "--lane", "full-uninstall"],
                                   env=dict(self.environment, CONTROLLER_SIGNAL="1"),
                                   stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                                   start_new_session=True)
        try:
            deadline = time.monotonic() + 5
            while not (self.root / "pid").exists() and time.monotonic() < deadline:
                self.assertIsNone(process.poll())
                time.sleep(0.01)
            self.assertEqual(int((self.root / "pid").read_text()), process.pid)
            process.send_signal(signal.SIGTERM)
            self.assertEqual(process.wait(timeout=5), -signal.SIGTERM)
        finally:
            if process.poll() is None:
                os.killpg(process.pid, signal.SIGKILL)
                process.wait(timeout=5)


if __name__ == "__main__":
    unittest.main()
