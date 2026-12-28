import argparse
import contextlib
import copy
import importlib.util
import io
import json
import os
from pathlib import Path
import socket
import subprocess
import tempfile
import threading
import unittest
from unittest.mock import patch

import support
from reconcile import _records
from transport import RpcError

spec = importlib.util.spec_from_file_location(
    "stock_probe", Path(__file__).resolve().parents[1] / "e2e/orca-projects-helper.py"
)
probe = importlib.util.module_from_spec(spec)
spec.loader.exec_module(probe)


class StockProbeTests(unittest.TestCase):
    def rpc_reply(self, error=None, method="terminal.stopExact", correlation=None, result=None):
        """Exercise the real framing/parser over one fixture-owned local socket."""
        with tempfile.TemporaryDirectory(prefix="orca-safe-rpc-", dir="/tmp") as directory:
            root = Path(directory)
            root.chmod(0o700)
            metadata = root / "config/orca"
            metadata.mkdir(parents=True, mode=0o700)
            metadata.parent.chmod(0o700)
            endpoint = root / "rpc.sock"
            metadata_file = metadata / "orca-runtime.json"
            metadata_file.write_text(json.dumps({
                "transport": {"kind": "unix", "endpoint": str(endpoint)},
                "authToken": "synthetic-private-payload", "runtimeId": "fixture-runtime",
            }))
            metadata_file.chmod(0o600)
            requests, failures = [], []
            with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as server:
                server.bind(str(endpoint))
                server.listen(1)
                server.settimeout(3)

                def respond():
                    try:
                        with server.accept()[0] as connection:
                            connection.settimeout(3)
                            with connection.makefile("rb") as stream:
                                request = json.loads(stream.readline(16384))
                            requests.append(request)
                            frame = {"id": request["id"], "ok": result is not None,
                                     "_meta": {"runtimeId": "fixture-runtime"},
                                     "error": error, "result": result}
                            if correlation == "id":
                                frame["id"] = "other-request"
                            elif correlation == "runtime":
                                frame["_meta"]["runtimeId"] = "other-runtime"
                            connection.sendall(json.dumps(frame).encode() + b"\n")
                    except Exception as failure:
                        failures.append(type(failure).__name__)

                worker = threading.Thread(target=respond, daemon=True)
                worker.start()
                arguments = argparse.Namespace(
                    state=str(root), method=method,
                    params=json.dumps({"worktree": "id:fixture::/synthetic/project",
                                       "expectedPtyIds": ["fixture-pty"], "keepHistory": True}),
                )
                stdout, stderr = io.StringIO(), io.StringIO()
                with patch.object(probe, "read_runtime_metadata", wraps=probe.read_runtime_metadata) as read:
                    with contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
                        code = probe.rpc_call(arguments)
                    read.assert_called_once()
                worker.join(timeout=4)
                self.assertFalse(worker.is_alive())
                self.assertEqual([], failures)
                self.assertEqual(1, len(requests))
                self.assertEqual(method, requests[0]["method"])
                self.assertEqual(json.loads(arguments.params), requests[0]["params"])
                return code, stdout.getvalue(), stderr.getvalue()

    def test_stop_exact_refusals_report_only_safe_categories(self):
        categories = {
            "selector_not_found": "selector_missing",
            "terminal_stop_pty_set_mismatch": "pty_set_mismatch",
            "terminal_liveness_unavailable": "liveness_unavailable",
            "terminal_exact_stop_unavailable": "stop_unavailable",
            "terminal_exact_stop_failed": "stop_failed",
        }
        for native, category in categories.items():
            with self.subTest(category=category):
                code, stdout, stderr = self.rpc_reply({
                    "message": native, "details": "synthetic-private-payload"})
                self.assertEqual(1, code)
                self.assertEqual("", stdout)
                self.assertEqual("orca-projects-helper: terminal.stopExact: runtime rejected method "
                                 f"({category})\n", stderr)
        for error in (None, [], 7, {}, {"message": []}, "synthetic-private-payload",
                      {"code": "synthetic-private-payload", "message": "synthetic-private-payload"},
                      {"code": "selector_not_found", "message": "terminal_exact_stop_failed"}):
            with self.subTest(shape=type(error).__name__):
                code, stdout, stderr = self.rpc_reply(error)
                self.assertEqual((1, "", "orca-projects-helper: terminal.stopExact: "
                                  "runtime rejected method (unknown)\n"), (code, stdout, stderr))

    def test_rpc_refusal_preserves_correlation_and_other_methods(self):
        error = {"message": "terminal_exact_stop_failed", "details": "synthetic-private-payload"}
        for correlation, reason in (("id", "response correlation mismatch"),
                                    ("runtime", "response runtime mismatch")):
            with self.subTest(correlation=correlation):
                self.assertEqual((1, "", f"orca-projects-helper: terminal.stopExact: {reason}\n"),
                                 self.rpc_reply(error, correlation=correlation))
        self.assertEqual((1, "", "orca-projects-helper: terminal.list: runtime rejected method\n"),
                         self.rpc_reply(error, method="terminal.list"))

    def test_stop_exact_success_keeps_original_result(self):
        result = {"stopped": 1, "postStopVerified": True}
        self.assertEqual((0, json.dumps(result, separators=(",", ":")) + "\n", ""),
                         self.rpc_reply(result=result))

    def test_valid_snapshot_and_recovery_shapes(self):
        snapshots = {"snapshots": [{"worktree": "repo-1::/synthetic/project",
                                    "tabs": [{"id": "tab-1", "type": "terminal"}]}]}
        self.assertEqual(snapshots["snapshots"], probe.snapshot_tabs(snapshots))
        self.assertEqual([], probe.snapshot_tabs({"snapshots": []}))
        for enabled in (True, False):
            document = {"settings": {"codexTerminalServerIsolation": enabled},
                        "repos": [{"id": "repo-1", "path": "/synthetic/project"}]}
            before = copy.deepcopy(document)
            self.assertIs(document, probe.recovery_document(document))
            self.assertEqual(before, document)
        self.assertEqual({"storage": "json"}, probe.cli_result(
            {"ok": True, "result": {"storage": "json"}}))

    def test_invalid_snapshots_and_settings_are_sanitized(self):
        marker = "synthetic-private-payload"
        for value in (None, [], {}, {"snapshots": None}, {"snapshots": {}},
                      {"snapshots": [marker]}, {"snapshots": [{"worktree": 1, "tabs": []}]},
                      {"snapshots": [{"worktree": marker, "tabs": {}}]},
                      {"snapshots": [{"worktree": marker, "tabs": [None]}]},
                      {"snapshots": [{"worktree": marker, "tabs": [{"id": ""}]}]}):
            with self.subTest(value=value), self.assertRaises(probe.SafeRpcError) as error:
                probe.snapshot_tabs(value)
            self.assertNotIn(marker, str(error.exception))
        for value in (None, [], {}, {"settings": []}, {"settings": {}},
                      {"settings": {"codexTerminalServerIsolation": marker}},
                      {"settings": {"codexTerminalServerIsolation": 1}}):
            with self.subTest(value=value), self.assertRaises(probe.SafeRpcError) as error:
                probe.recovery_document(value)
            self.assertNotIn(marker, str(error.exception))
        for value in (None, [], {}, {"ok": 1, "result": {}},
                      {"ok": True, "result": []}, {"ok": False, "error": marker}):
            with self.subTest(value=value), self.assertRaises(probe.SafeRpcError) as error:
                probe.cli_result(value)
            self.assertNotIn(marker, str(error.exception))

    def test_project_catalog_uses_registration_validation(self):
        rpc = support.Catalog()
        rpc.repos = [{"id": "repo-1", "path": "/synthetic/project", "kind": "folder"}]
        self.assertEqual(rpc.repos, _records(rpc, "repo.list", "repos"))
        for records in (None, [{}], [{"id": "repo-1", "path": None}], rpc.repos * 2):
            rpc.repos = records
            with self.subTest(records=records), self.assertRaises(RpcError):
                _records(rpc, "repo.list", "repos")

    def test_version_mismatch_is_unavailable_without_runtime_or_ambient_environment(self):
        arguments = argparse.Namespace(binary="/synthetic/orca", version="1.4.218",
                                       registration=str(support.COMPONENT))
        with patch.object(probe.subprocess, "run", return_value=subprocess.CompletedProcess(
            [], 0, stdout=b"1.4.212\n")) as run, patch.object(probe.subprocess, "Popen") as start:
            with contextlib.redirect_stderr(io.StringIO()) as output:
                self.assertEqual(2, probe.stock_probe(arguments))
            self.assertIn("unavailable", output.getvalue())
            start.assert_not_called()
            self.assertEqual(1, run.call_count)
            environment = run.call_args.kwargs["env"]
            self.assertEqual({"PATH", "HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME",
                              "ORCA_ELECTRON_NO_SANDBOX"},
                             set(environment))
            self.assertNotEqual(str(Path.home()), environment["HOME"])

    def test_unreachable_runtime_reports_redacted_output_tail(self):
        arguments = argparse.Namespace(binary="/synthetic/orca", version="1.4.218",
                                       registration=str(support.COMPONENT))
        marker = "synthetic-private-payload"

        def serve(command, **kwargs):
            self.assertEqual(subprocess.STDOUT, kwargs["stderr"])
            self.assertEqual(["serve", "--no-pairing", "--bind", "127.0.0.1", "--port"], command[1:-1])
            self.assertEqual("1", kwargs["env"]["ORCA_ELECTRON_NO_SANDBOX"])
            os.write(kwargs["stdout"], "".join(f"noise {index}\n" for index in range(30)).encode()
                     + f"\x1b[31mfatal: synthetic listen failure \u2014\x1b[0m\nurl orca://pair/{marker}\n"
                       f"authToken={marker}\n{'A' * 64}\n".encode())
            return unittest.mock.Mock(pid=4242, poll=unittest.mock.Mock(return_value=1))

        with patch.object(probe.subprocess, "run", return_value=subprocess.CompletedProcess(
            [], 0, stdout=b"1.4.218\n")) as cli, patch.object(probe.subprocess, "Popen", side_effect=serve), \
                patch.object(probe.os, "killpg"):
            # A strict ASCII stderr must not mask the original failure.
            output = io.TextIOWrapper(io.BytesIO(), encoding="ascii", errors="strict")
            with contextlib.redirect_stderr(output):
                self.assertEqual(1, probe.stock_probe(arguments))
            self.assertEqual("1", cli.call_args.kwargs["env"]["ORCA_ELECTRON_NO_SANDBOX"])
        output.flush()
        text = output.buffer.getvalue().decode("ascii")
        lines = text.splitlines()
        prefix = "orca-stock-probe: stock runtime output: "
        self.assertEqual(21, len(lines))
        self.assertTrue(all(line.startswith(prefix) for line in lines[:20]))
        self.assertEqual(prefix + "fatal: synthetic listen failure \\u2014", lines[16])
        self.assertEqual([prefix + "url <redacted>"] + [prefix + "<redacted>"] * 2, lines[17:20])
        self.assertEqual("orca-stock-probe: startup: stock runtime did not become reachable "
                         "(exited with status 1; last: no runtime metadata)", lines[20])
        self.assertNotIn(marker, text)

    def test_stalled_runtime_reports_its_processes_and_newest_files(self):
        with tempfile.TemporaryDirectory() as directory:
            (Path(directory) / "home").mkdir()
            (Path(directory) / "home/unpacked.asar").write_text("synthetic-private-payload")
            # The profile suite has a "sleep" in PATH that ends at once.
            process = subprocess.Popen(["/usr/bin/sleep", "60"], start_new_session=True)
            try:
                with contextlib.redirect_stderr(io.StringIO()) as output:
                    probe.print_stalled_session(process.pid, Path(directory), "state")
            finally:
                process.kill()
                process.wait()
        self.assertRegex(output.getvalue(), rf"(?m)^state: +{process.pid} \S.* sleep$")
        self.assertRegex(output.getvalue(), r"(?m)^state: written \d+s ago: 25 bytes home/unpacked\.asar$")
        self.assertNotIn("synthetic-private-payload", output.getvalue())

    def test_native_failure_does_not_echo_cli_output(self):
        arguments = argparse.Namespace(binary="/synthetic/orca", version="1.4.218",
                                       registration=str(support.COMPONENT))
        with patch.object(probe.subprocess, "run", side_effect=subprocess.CalledProcessError(
            1, [], output=b"synthetic-private-payload")):
            with contextlib.redirect_stderr(io.StringIO()) as output:
                self.assertEqual(1, probe.stock_probe(arguments))
            self.assertEqual("orca-stock-probe: version: stock CLI exited with status 1\n", output.getvalue())

    def test_isolation_recovery_preserves_full_document_for_both_values(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            data_file = root / "data.json"
            document = {"settings": {"codexTerminalServerIsolation": True,
                                     "other": "synthetic-private-payload"},
                        "repos": [{"id": "repo-1"}], "grants": [{"id": "client-1"}]}
            data_file.write_text(json.dumps(document))
            cli = unittest.mock.Mock(side_effect=lambda *command: json.dumps({
                "ok": True, "result": {"dataFile": str(data_file)} if command[2] == "exports"
                else {"storage": "json", "restoredPath": str(data_file)}
            }))
            for before, value in ((True, False), (False, True)):
                self.assertIs(value, probe.isolation_settings(cli, root, value, before))
                document["settings"]["codexTerminalServerIsolation"] = value
                self.assertEqual(document, json.loads(data_file.read_text()))
                self.assertIs(value, probe.isolation_settings(cli, root, expected=value))
            self.assertEqual([
                unittest.mock.call("profile", "state", "exports", "--json"),
                unittest.mock.call("profile", "state", "rollback", "--current-sqlite", "--json"),
                unittest.mock.call("profile", "state", "rollback", "--current-json", "--json"),
                unittest.mock.call("profile", "state", "exports", "--json"),
                unittest.mock.call("profile", "state", "rollback", "--current-sqlite", "--json"),
            ] * 2, cli.call_args_list)

    def test_isolation_readback_mismatch_stops_before_write(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            data_file = root / "data.json"
            before = json.dumps({"settings": {"codexTerminalServerIsolation": True}})
            data_file.write_text(before)
            cli = unittest.mock.Mock(side_effect=[
                json.dumps({"ok": True, "result": {"dataFile": str(data_file)}}),
                json.dumps({"ok": True, "result": {}}),
            ])
            with self.assertRaisesRegex(probe.SafeRpcError, "readback mismatch"):
                probe.isolation_settings(cli, root, value=True, expected=False)
            self.assertEqual(before, data_file.read_text())
            self.assertEqual(2, cli.call_count)

    def test_isolation_export_rejects_escape_and_symlink_before_recovery(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            link = root / "link.json"
            link.symlink_to(root / "data.json")
            for path in (root.parent / "synthetic-private-payload.json", link):
                cli = unittest.mock.Mock(return_value=json.dumps({
                    "ok": True, "result": {"dataFile": str(path)}}))
                with self.subTest(path=path), self.assertRaises(probe.SafeRpcError) as error:
                    probe.isolation_settings(cli, root, False)
                self.assertEqual("recovery export escaped profile", str(error.exception))
                self.assertEqual(1, cli.call_count)

    def test_isolation_import_result_is_validated(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            data_file = root / "data.json"
            for result in ({}, {"storage": "sqlite", "restoredPath": str(data_file)},
                           {"storage": "json", "restoredPath": "synthetic-private-payload"}):
                data_file.write_text(json.dumps({"settings": {"codexTerminalServerIsolation": True}}))
                cli = unittest.mock.Mock(side_effect=[
                    json.dumps({"ok": True, "result": {"dataFile": str(data_file)}}),
                    json.dumps({"ok": True, "result": {}}),
                    json.dumps({"ok": True, "result": result}),
                ])
                with self.subTest(result=result), self.assertRaises(probe.SafeRpcError) as error:
                    probe.isolation_settings(cli, root, False)
                self.assertEqual("invalid recovery import result", str(error.exception))
                self.assertEqual(3, cli.call_count)

    def test_isolation_command_failure_does_not_echo_private_payload(self):
        arguments = argparse.Namespace(binary="/synthetic/orca", state="/synthetic/profile",
                                       value="false", expect=None)
        with patch.object(probe.subprocess, "run", side_effect=subprocess.CalledProcessError(
            1, [], output=b"synthetic-private-payload")):
            with contextlib.redirect_stderr(io.StringIO()) as output:
                self.assertEqual(1, probe.set_isolation(arguments))
            self.assertEqual("orca-isolation: stock recovery failed\n", output.getvalue())

    def test_resource_settings_mode_is_opt_in(self):
        for flags, expected in (([], False), (["--resource-settings"], True)):
            with patch.object(probe.sys, "argv", ["helper", "stock-probe", "--version", "1.4.218", *flags]):
                with patch.object(probe, "stock_probe", return_value=0) as run:
                    self.assertEqual(0, probe.main())
            self.assertIs(expected, run.call_args.args[0].resource_settings)


if __name__ == "__main__":
    unittest.main()
