import json
from pathlib import Path
import socket
import tempfile
import threading
import time
import unittest
from unittest.mock import MagicMock, call, patch

import support  # noqa: F401 - Adds the standalone component directory to the import path.


class TransportTests(unittest.TestCase):
    def setUp(self):
        from transport import RpcError, RuntimeRPC
        self.error = RpcError
        self.client = RuntimeRPC
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.metadata = Path(self.tmp.name) / "metadata.json"
        self.endpoint = str(Path(self.tmp.name) / "socket")
        self.write_metadata("runtime-1", "fixture-token-one")

    def write_metadata(self, runtime, token):
        self.metadata.write_text(json.dumps({"runtimeId": runtime, "authToken": token,
            "transports": [{"kind": "unix", "endpoint": self.endpoint}], "pid": 1, "startedAt": 1}))

    def server(self, respond, calls=1):
        server = socket.socket(socket.AF_UNIX)
        server.bind(self.endpoint)
        server.listen()
        server.settimeout(2)
        failures = []

        def serve():
            try:
                for index in range(calls):
                    connection, _ = server.accept()
                    with connection:
                        connection.settimeout(10)
                        with connection.makefile("rb") as reader:
                            request = json.loads(reader.readline())
                        answer = respond(request, index)
                        if answer is not None:
                            connection.sendall(answer)
            except Exception as exc:
                failures.append(exc)
            finally:
                server.close()

        thread = threading.Thread(target=serve)
        thread.start()

        def finish():
            thread.join(10)
            self.assertFalse(thread.is_alive())
            if failures:
                raise failures[0]

        self.addCleanup(finish)

    def frame(self, request, **changes):
        result = {"id": request["id"], "ok": True, "result": {"repos": []},
                  "_meta": {"runtimeId": "runtime-1"}}
        result.update(changes)
        return json.dumps(result).encode() + b"\n"

    def test_wire_params_omitted_for_list_and_metadata_rotation_on_next_call(self):
        def answer(request, index):
            self.assertNotIn("params", request)
            self.assertEqual("repo.list", request["method"])
            self.assertEqual(["fixture-token-one", "fixture-token-two"][index], request["authToken"])
            return b'{"_keepalive":true}\n' + self.frame(request, _meta={"runtimeId": "runtime-" + str(index + 1)})
        self.server(answer, 2)
        client = self.client(self.metadata, timeout=10)
        self.assertEqual({"repos": []}, client.call("repo.list"))
        self.write_metadata("runtime-2", "fixture-token-two")
        self.assertEqual({"repos": []}, client.call("repo.list"))

    def test_mismatched_id_is_unknown_write_and_not_retried(self):
        self.server(lambda request, _: self.frame(request, id="wrong"))
        with self.assertRaises(self.error) as caught:
            self.client(self.metadata).call("repo.add", {"path": "/fixture", "kind": "folder"})
        self.assertTrue(caught.exception.unknown)
        self.assertIn("id", str(caught.exception))

    def test_runtime_mismatch_is_rejected(self):
        self.server(lambda request, _: self.frame(request, _meta={"runtimeId": "different"}))
        with self.assertRaises(self.error):
            self.client(self.metadata).call("repo.list")

    def test_runtime_mismatch_reports_the_answering_runtime_before_failing(self):
        answered = []
        self.server(lambda request, _: self.frame(request, _meta={"runtimeId": "different"}))
        with self.assertRaises(self.error) as caught:
            self.client(self.metadata).call("agentSession.setOption", {}, before_send=lambda _: None,
                                            on_runtime_mismatch=answered.append)
        self.assertEqual(["different"], answered)
        self.assertTrue(caught.exception.unknown)

    def stalled_server(self):
        """Serve one request without an answer; the returned call waits for that request."""
        requests, received, release = [], threading.Event(), threading.Event()

        def stall(request, _):
            requests.append(request["method"])
            received.set()
            release.wait(3)  # A client still waiting then has ignored its limit.

        self.server(stall)
        self.addCleanup(release.set)

        def seen():
            self.assertTrue(received.wait(10))
            return requests
        return seen

    def stopped_clock(self):
        # Only the socket's own timeout may end the call: a slow start must not use up the budget.
        now = time.monotonic()
        return patch("transport.time.monotonic", side_effect=lambda: now)

    def test_timeout_and_disconnect_after_write_are_unknown(self):
        self.stalled_server()
        with self.stopped_clock(), self.assertRaises(self.error) as caught:
            self.client(self.metadata, timeout=0.04).call("projectGroup.create", {"name": "Fixture"})
        self.assertTrue(caught.exception.unknown)
        self.assertTrue(caught.exception.timed_out)
        self.assertIn("projectGroup.create", str(caught.exception))
        self.assertNotIn("fixture-token", str(caught.exception))

    def test_read_timeout_is_known_and_never_retried_by_transport(self):
        seen = self.stalled_server()
        with self.stopped_clock(), self.assertRaises(self.error) as caught:
            self.client(self.metadata, timeout=0.04).call("session.tabs.listAll")
        self.assertFalse(caught.exception.unknown)
        self.assertTrue(caught.exception.timed_out)
        self.assertEqual(["session.tabs.listAll"], seen())

    def test_fresh_terminal_inventory_timeout_is_known_read(self):
        self.stalled_server()
        with self.stopped_clock(), self.assertRaises(self.error) as caught:
            self.client(self.metadata, timeout=0.04).call("terminal.list", {
                "requireFreshPtyLiveness": True, "includeVisualLayouts": False,
            })
        self.assertFalse(caught.exception.unknown)
        self.assertTrue(caught.exception.timed_out)

    def cleanup_frames(self, errors, replacement=False):
        def answer(request, index):
            method = ("repo.list", "session.tabs.listAll", "terminal.list")[index % 3]
            self.assertEqual(method, request["method"])
            if replacement and index == 3:
                return self.frame(request, _meta={"runtimeId": "runtime-2"})
            if method == "repo.list":
                return self.frame(request, result={"repos": []})
            if method == "session.tabs.listAll":
                return self.frame(request, result={"snapshots": []})
            self.assertIs(request["params"]["requireFreshPtyLiveness"], True)
            error = errors[index // 3]
            if error is not None:
                return self.frame(request, ok=False, error=error)
            return self.frame(request, result={"terminals": [], "totalCount": 0, "truncated": False,
                "hostScope": {"hostIds": ["local"], "omittedHostIds": []}})

        self.server(answer, 3 * len(errors) + int(replacement))

    def cleanup_read_set(self, budget=5):
        from reconcile import CatalogRPC, _cleanup_read_set
        deadline = time.monotonic() + budget
        return _cleanup_read_set(CatalogRPC(self.client(self.metadata, deadline=deadline)), deadline, "runtime-1")

    def test_fresh_terminal_inventory_recovers_from_stock_liveness_rejection(self):
        # The pinned Orca maps this exception to a generic wire code.
        self.cleanup_frames([{"code": "runtime_error", "message": "terminal_liveness_unavailable"},
                             {"message": "uncoded rejection"}, None])
        with patch("reconcile.time.sleep") as sleep:
            self.assertEqual(([], [], []), self.cleanup_read_set())
        self.assertEqual([call(0.25)] * 2, sleep.call_args_list)

    def test_persistent_liveness_rejection_stops_after_eight_attempts(self):
        self.cleanup_frames([{"code": "terminal_liveness_unavailable", "message": "fixture-token-one"}] * 8)
        with patch("reconcile.time.sleep") as sleep, self.assertRaises(self.error) as caught:
            self.cleanup_read_set()
        self.assertEqual([call(0.25)] * 7, sleep.call_args_list)
        self.assertTrue(caught.exception.rejected)
        self.assertIn("terminal_liveness_unavailable", str(caught.exception))
        self.assertNotIn("fixture-token-one", str(caught.exception))

    def test_liveness_rejection_is_preserved_when_deadline_cannot_fit_a_retry(self):
        self.cleanup_frames([{"code": "runtime_error", "message": "terminal_liveness_unavailable"}])
        with patch("reconcile.time.sleep") as sleep, self.assertRaises(self.error) as caught:
            self.cleanup_read_set(budget=0.2)
        sleep.assert_not_called()
        self.assertTrue(caught.exception.rejected)
        self.assertIn("runtime_error", str(caught.exception))
        self.assertIn("terminal_liveness_unavailable", str(caught.exception))

    def test_fresh_terminal_inventory_does_not_retry_other_coded_rejections(self):
        self.cleanup_frames([{"code": "forbidden", "message": "fixture-token-one"}])
        with patch("reconcile.time.sleep") as sleep, self.assertRaises(self.error) as caught:
            self.cleanup_read_set()
        sleep.assert_not_called()
        self.assertIn("forbidden", str(caught.exception))
        self.assertNotIn("fixture-token-one", str(caught.exception))

    def test_terminal_inventory_retry_refuses_a_replacement_runtime(self):
        self.cleanup_frames([{"code": "terminal_liveness_unavailable"}], replacement=True)
        with patch("reconcile.time.sleep", side_effect=lambda _: self.write_metadata(
                "runtime-2", "fixture-token-two")), self.assertRaises(self.error) as caught:
            self.cleanup_read_set()
        self.assertIn("runtime changed", str(caught.exception))

    def test_tab_saved_during_backoff_prevents_repo_removal(self):
        from discovery import discover
        from reconcile import reconcile
        from support import Catalog, init_git, project

        base = Path(self.tmp.name)
        workspaces, state = base / "workspaces", base / "state"
        root = project(workspaces) / "gone"
        init_git(root)
        catalog = Catalog()
        self.assertTrue(reconcile(discover(workspaces), catalog, state)["ready"])
        repo = next(repo for repo in catalog.repos if repo["path"] == str(root))
        root.rename(base / "removed")
        snapshot = {"worktree": repo["id"] + "::" + repo["path"],
                    "tabs": [{"id": "saved-during-backoff", "type": "browser"}]}

        def answer(request, index):
            self.assertEqual("terminal.list", request["method"])
            if index == 0:
                return self.frame(request, ok=False, error={"code": "runtime_error",
                    "message": "terminal_liveness_unavailable"})
            return self.frame(request, result=original("terminal.list", request["params"]))

        self.server(answer, 2)
        client = self.client(self.metadata)
        original = catalog.call
        removing = False

        def request(method, params=None, before_send=None):
            nonlocal removing
            if method == "repo.rm":
                removing = True
            if method == "terminal.list" and removing:
                return client.call(method, params)
            return original(method, params, before_send=before_send)

        def save_tab(interval):
            self.assertEqual(0.25, interval)
            catalog.snapshots = [snapshot]

        catalog.call = request
        # Only reconcile's own clock: discovery's git probes wait on the real time.sleep.
        with patch("reconcile.time", wraps=time) as clock:
            clock.sleep.side_effect = save_tab
            report = reconcile(discover(workspaces), catalog, state)
        clock.sleep.assert_called_once()
        self.assertTrue(removing)
        self.assertIn(repo, catalog.repos)
        self.assertEqual([snapshot], catalog.snapshots)
        self.assertIn("Orca cleanup session state changed; retry sync", report["errors"])
        self.assertFalse(any(method == "repo.rm" for method, _ in catalog.calls))

    def test_repo_remove_cleanup_retries_share_write_deadline(self):
        from reconcile import CatalogRPC, _cleanup_read_set

        for census_time, censuses in ((1.0, 4), (0.9, 5)):
            with self.subTest(census_time=census_time):
                now = 100.0
                sent = []
                errors = iter([{"code": "terminal_liveness_unavailable"}] * 7 + [None])

                def advance(seconds):
                    nonlocal now
                    now += seconds

                def connection(*_):
                    sock = MagicMock()
                    sock.__enter__.return_value = sock
                    request = None

                    def send(data):
                        nonlocal request
                        request = json.loads(data)
                        sent.append((request["method"], now))

                    def receive(_):
                        method = request["method"]
                        if method == "repo.list":
                            return self.frame(request, result={"repos": []})
                        if method == "session.tabs.listAll":
                            return self.frame(request, result={"snapshots": []})
                        self.assertEqual("terminal.list", method)
                        remaining = sock.settimeout.call_args.args[0]
                        advance(min(remaining, census_time))
                        if remaining < census_time:
                            raise TimeoutError()
                        error = next(errors)
                        if error is not None:
                            return self.frame(request, ok=False, error=error)
                        return self.frame(request, result={"terminals": [], "totalCount": 0, "truncated": False,
                            "hostScope": {"hostIds": ["local"], "omittedHostIds": []}})

                    sock.sendall.side_effect = send
                    sock.recv.side_effect = receive
                    return sock

                client = self.client(self.metadata, timeout=5, deadline=165)
                rpc = CatalogRPC(client)
                with patch("time.monotonic", side_effect=lambda: now), patch("time.sleep", side_effect=advance), \
                        patch("transport.socket.socket", side_effect=connection):
                    with self.assertRaises(self.error) as caught:
                        rpc.call("repo.rm", {"repo": "id:fixture"}, before_send=lambda runtime:
                                 _cleanup_read_set(rpc, 165, runtime))
                    self.assertFalse(caught.exception.unknown or caught.exception.rejected)
                    self.assertEqual(["repo.list", "session.tabs.listAll", "terminal.list"] * censuses,
                                     [method for method, _ in sent])
                    self.assertTrue(all(at < 105 for _, at in sent), sent)
                    self.assertLessEqual(now, 105)
                    advance(1)
                    self.assertEqual({"repos": []}, client.call("repo.list"))

    def test_global_budget_timeout_preserves_read_timeout_flags(self):
        seen = self.stalled_server()
        with self.stopped_clock(), self.assertRaises(self.error) as caught:
            self.client(self.metadata, timeout=5, deadline=time.monotonic() + 0.04).call("session.tabs.listAll")
        self.assertEqual("Orca registration time budget exhausted", str(caught.exception))
        self.assertFalse(caught.exception.unknown)
        self.assertTrue(caught.exception.timed_out)
        self.assertEqual(["session.tabs.listAll"], seen())

    def test_global_budget_timeout_preserves_unknown_write(self):
        seen = self.stalled_server()
        with self.stopped_clock(), self.assertRaises(self.error) as caught:
            self.client(self.metadata, timeout=5, deadline=time.monotonic() + 0.04).call(
                "projectGroup.create", {"name": "Fixture"})
        self.assertEqual("Orca registration time budget exhausted", str(caught.exception))
        self.assertTrue(caught.exception.unknown)
        self.assertTrue(caught.exception.timed_out)
        self.assertEqual(["projectGroup.create"], seen())

    def test_rpc_rejection_is_known_failure_without_server_secret_text(self):
        self.server(lambda request, _: self.frame(request, ok=False,
            error={"code": "fixture-token-one", "message": "fixture-token-one secret"}))
        with self.assertRaises(self.error) as caught:
            self.client(self.metadata).call("repo.add", {"path": "/fixture"})
        self.assertFalse(caught.exception.unknown)
        self.assertFalse(caught.exception.timed_out)
        self.assertNotIn("fixture-token-one", str(caught.exception))

    def test_rejection_keeps_orca_error_data_outside_the_message(self):
        refusal = {"refusal": {"code": "agent_session_identity_required", "details": {"reason": "recordMissing"}}}
        self.server(lambda request, _: self.frame(request, ok=False, error={
            "code": "runtime_error", "message": "agent_session_identity_required", "data": refusal}))
        with self.assertRaises(self.error) as caught:
            self.client(self.metadata).call("agentSession.history", {"sessionId": "s", "direction": "tail"})
        self.assertTrue(caught.exception.rejected)
        self.assertEqual(refusal, caught.exception.data)
        self.assertEqual("Orca runtime rejected agentSession.history (runtime_error)", str(caught.exception))

    def test_chat_history_waits_only_while_orca_cannot_snapshot_the_chat(self):
        from transport import call_busy_chat, chat_history

        def refusal(reason, code="agent_session_journal_unreadable"):
            return self.error("refused", rejected=True, data={"refusal": {"code": code, "details": {"reason": reason}}})
        busy = refusal("journalUnavailable")
        page = {"page": {"fence": 1}}
        rpc = MagicMock()
        rpc.call.side_effect = [busy, busy, page]
        with patch("transport.time.sleep"):
            self.assertEqual(page, chat_history(rpc, "chat"))
        self.assertEqual([call("agentSession.history", {"sessionId": "chat", "direction": "tail"})] * 3,
                         rpc.call.call_args_list)

        last = refusal("journalUnavailable")
        rpc.call.side_effect = [busy, busy, last]
        with patch("transport.time.sleep"), patch("transport.time.monotonic", side_effect=[0, 4, 9, 10]), \
                self.assertRaises(self.error) as caught:
            call_busy_chat(rpc, "agentSession.create", {"envelope": "same"}, wait=10)
        self.assertIs(last, caught.exception)
        self.assertEqual([call("agentSession.create", {"envelope": "same"})] * 3, rpc.call.call_args_list[-3:])

        for other in (refusal("journalCorrupt"), refusal("journalUnavailable", "agent_session_conflict"),
                      self.error("unavailable"), self.error("refused", data={"refusal": "journalUnavailable"})):
            with self.subTest(data=other.data):
                rpc.call.reset_mock()
                rpc.call.side_effect = [other]
                with self.assertRaises(self.error) as caught:
                    chat_history(rpc, "chat")
                self.assertIs(other, caught.exception)

    def test_bad_metadata_has_sanitized_failure(self):
        self.metadata.write_text('{"authToken":"fixture-token-one", invalid')
        with self.assertRaises(self.error) as caught:
            self.client(self.metadata).call("repo.list")
        self.assertFalse(caught.exception.unknown)
        self.assertNotIn("fixture-token-one", str(caught.exception))

    def test_malformed_frame_and_missing_runtime_are_rejected(self):
        self.server(lambda request, _: self.frame(request, _meta={}))
        with self.assertRaises(self.error):
            self.client(self.metadata).call("repo.list")

    def test_before_send_observes_actual_bootstrap_runtime_and_precedes_wire_write(self):
        captured = []

        def answer(request, _):
            self.assertEqual(["runtime-1"], captured)
            self.assertEqual({"name": "Fixture"}, request["params"])
            return self.frame(request)
        self.server(answer)
        self.client(self.metadata).call("projectGroup.create", {"name": "Fixture"}, before_send=captured.append)

    def test_budget_spent_by_pre_send_checks_is_known_and_never_sent(self):
        listener = socket.socket(socket.AF_UNIX)
        listener.bind(self.endpoint)
        listener.listen()
        self.addCleanup(listener.close)
        now = [time.monotonic()]
        client = self.client(self.metadata, timeout=5, deadline=now[0] + 0.2)

        def spend(_):
            now[0] += 0.3
        with patch("transport.time.monotonic", side_effect=lambda: now[0]), self.assertRaises(self.error) as raised:
            client.call("repo.rm", {"repo": "id:fixture"}, before_send=spend)
        self.assertEqual("Orca registration time budget exhausted", str(raised.exception))
        self.assertTrue(raised.exception.timed_out)
        self.assertFalse(raised.exception.unknown)
        listener.settimeout(0.5)
        connection, _ = listener.accept()
        with connection:
            connection.settimeout(0.5)
            self.assertEqual(b"", connection.recv(1))

    def test_only_an_answered_rejection_is_definitive(self):
        self.server(lambda request, _: (json.dumps({"id": request["id"], "ok": False, "error": {"message": "x"},
                                                    "_meta": {"runtimeId": "runtime-1"}}) + "\n").encode())
        with self.assertRaises(self.error) as raised:
            self.client(self.metadata).call("session.tabs.close", {"worktree": "id:a::/w", "tabId": "t"})
        self.assertTrue(raised.exception.rejected)
        self.assertFalse(raised.exception.unknown)
        self.metadata.unlink()
        with self.assertRaises(self.error) as raised:
            self.client(self.metadata).call("session.tabs.close", {"worktree": "id:a::/w", "tabId": "t"})
        self.assertFalse(raised.exception.rejected or raised.exception.unknown)

    def test_rejection_raised_by_a_pre_send_check_is_not_this_requests_answer(self):
        listener = socket.socket(socket.AF_UNIX)
        listener.bind(self.endpoint)
        listener.listen()
        self.addCleanup(listener.close)

        def nested_rejection(_):
            raise self.error("Orca runtime rejected terminal.list", rejected=True)
        with self.assertRaises(self.error) as raised:
            self.client(self.metadata).call("session.tabs.close", {"worktree": "id:a::/w", "tabId": "t"},
                                            before_send=nested_rejection)
        self.assertFalse(raised.exception.rejected or raised.exception.unknown)

    def test_deliberate_unknown_from_a_pre_send_check_is_kept(self):
        listener = socket.socket(socket.AF_UNIX)
        listener.bind(self.endpoint)
        listener.listen()
        self.addCleanup(listener.close)

        def still_pending(_):
            raise self.error("Orca repository creation is still pending", unknown=True)
        with self.assertRaises(self.error) as raised:
            self.client(self.metadata).call("repo.add", {"path": "/w", "kind": "git"}, before_send=still_pending)
        self.assertTrue(raised.exception.unknown)
        self.assertFalse(raised.exception.rejected)


class LostAddResendTests(unittest.TestCase):
    """Over the real RuntimeRPC: a lost repo.add is never re-sent into the runtime that may still
    apply it, even when a pre-send check refuses with its deliberate unknown result."""

    def test_lost_add_is_not_resent_into_the_same_runtime(self):
        import os
        from discovery import discover
        from reconcile import reconcile
        from support import Catalog, project
        from transport import RuntimeRPC
        tmp = tempfile.TemporaryDirectory(dir="/tmp")
        self.addCleanup(tmp.cleanup)
        base = Path(tmp.name)
        workspaces, state = base / "w", base / "state"
        workspaces.mkdir()
        (state / "config/orca").mkdir(parents=True)
        project(workspaces)
        endpoint, meta = str(base / "s"), state / "config/orca/orca-runtime.json"

        def publish(runtime):
            temporary = str(meta) + ".t"
            Path(temporary).write_text(json.dumps({"transport": {"kind": "unix", "endpoint": endpoint},
                                                   "authToken": "t", "runtimeId": runtime}))
            os.replace(temporary, meta)

        fake, adds, mode = Catalog(), [], {"flip": False, "lists": 0}
        listener = socket.socket(socket.AF_UNIX)
        listener.bind(endpoint)
        listener.listen()
        listener.settimeout(0.2)
        stopped = threading.Event()
        self.addCleanup(stopped.set)

        def serve():
            while not stopped.is_set():
                try:
                    connection, _ = listener.accept()
                except OSError:
                    continue
                with connection:
                    connection.settimeout(1.0)
                    try:
                        line = connection.makefile("rb").readline()
                    except OSError:
                        continue
                    if not line:
                        continue
                    request = json.loads(line)
                    runtime = json.loads(meta.read_text())["runtimeId"]
                    if request["method"] == "repo.add":
                        adds.append(runtime)
                        continue  # unanswered: the add may still insert later
                    result = fake.call(request["method"], request.get("params"))
                    if mode["flip"] and request["method"] == "repo.list":
                        mode["lists"] += 1
                        if mode["lists"] == 2:
                            publish("X")  # metadata names X again right before the add connects
                    connection.sendall(json.dumps({"id": request["id"], "ok": True, "result": result,
                                                   "_meta": {"runtimeId": runtime}}).encode() + b"\n")
            listener.close()
        worker = threading.Thread(target=serve, daemon=True)
        worker.start()
        self.addCleanup(worker.join, 10)

        def run():
            rpc = RuntimeRPC(meta, timeout=3, deadline=time.monotonic() + 30)
            reconcile(discover(str(workspaces), recursive=False), rpc, str(state), deadline=time.monotonic() + 30)

        publish("X")
        run()
        publish("W")
        mode["flip"] = True
        run()
        mode["flip"] = False
        publish("X")
        run()
        self.assertEqual(1, adds.count("X"), adds)
