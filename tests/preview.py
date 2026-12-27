#!/usr/bin/env python3
"""Host-free HTTP and process contracts for the foreground preview helper."""

import fcntl
import http.client
import json
import os
from pathlib import Path
import runpy
import selectors
import shlex
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import unittest


HELPER = Path(__file__).resolve().parents[1] / "config/preview/subyard-preview"
with socket.socket() as reservation:
    reservation.bind(("127.0.0.1", 0))
    ADDRESS = reservation.getsockname()
URL = "http://%s:%d/" % ADDRESS
PREVIEW = runpy.run_path(str(HELPER))
LAUNCH = (
    # Background test runners can inherit SIG_IGN for SIGINT. Give the child
    # the handler whose foreground lifecycle this fixture exercises.
    "import runpy, signal, sys; signal.signal(signal.SIGINT, signal.default_int_handler); "
    "helper = runpy.run_path(sys.argv.pop(1)); "
    "settings = helper['main'].__globals__; "
    "settings['ENDPOINT_FILE'] = sys.argv.pop(1); "
    "settings['ADDRESS'] = ('127.0.0.1', int(sys.argv.pop(1))); "
    "settings['URL'] = 'http://%s:%d/' % settings['ADDRESS']; "
    "sys.exit(helper['main']())"
)


class PreviewControllerCleanupTest(unittest.TestCase):
    def test_stops_preview_alias_control_master(self):
        source = (HELPER.parents[2] / "dev/e2e/preview-lifecycle.sh").read_text()
        stop_sessions = source[source.index("stop_ssh_master() {"):source.index("cleanup_canonical_preset() {")]
        with tempfile.TemporaryDirectory(prefix="subyard-preview-sessions-", dir="/tmp") as state:
            program = r'''
set -euo pipefail
STATE=$1
HELPER_PID='' NORMAL_PID='' BUSY_PID=''
PREVIEW_SSH_ALIAS=yard-preview-remote
ssh() {
  [ "$1:$3" = "-O:yard-preview-remote" ] || return 8
  case "$2" in
    check) [ ! -e "$STATE/master-closed" ] ;;
    exit) touch "$STATE/master-closed" ;;
    *) return 8 ;;
  esac
}
'''
            result = subprocess.run(
                ["bash", "-c", program + stop_sessions + "\nstop_sessions\n", "bash", state],
                capture_output=True, timeout=10,
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertTrue((Path(state) / "master-closed").exists())

    def test_controller_bounds_log_retention_and_preserves_active_runs(self):
        repository = HELPER.parents[2]
        with tempfile.TemporaryDirectory(prefix="subyard-preview-retain-", dir="/tmp") as temporary:
            root = Path(temporary)
            script = root / "dev/e2e/preview-acceptance.sh"
            script.parent.mkdir(parents=True)
            shutil.copyfile(repository / "dev/e2e/preview-acceptance.sh", script)
            shutil.copyfile(repository / "dev/test-run-temp.py", root / "dev/test-run-temp.py")
            (root / "dev/agent-e2e.sh").write_text("""
LEASE_REQUESTED_SLOT=''
declare -A GUEST_DIRS=()
set_requested_slot() { LEASE_REQUESTED_SLOT="$1"; }
enter_lane_run_temp() { :; }
release_run_temp() { :; }
release_lease() { :; }
acquire_lease() {
  if flock -xn "$CLEANUP_LOG_DIR" true; then exit 24; fi
  exit 23
}
""")
            logs = root / ".build/test-runs"
            active = logs / "preview.active"
            active.mkdir(parents=True)
            other = logs / "hermes.other"
            other.mkdir()
            os.utime(active, (0, 0))
            os.utime(other, (0, 0))
            for index in range(12):
                old = logs / f"preview.old-{index}"
                old.mkdir()
                os.utime(old, (index + 1, index + 1))
            fd = os.open(active, os.O_RDONLY | os.O_DIRECTORY)
            try:
                fcntl.flock(fd, fcntl.LOCK_EX)
                result = subprocess.run(
                    ["bash", str(script), "--slot", "1"], capture_output=True, timeout=10,
                    env=dict(os.environ, TMPDIR=temporary),
                )
                self.assertEqual(result.returncode, 23, result.stderr)
                self.assertTrue(active.is_dir())
                self.assertTrue(other.is_dir())
                self.assertEqual(len(list(logs.glob("preview.*"))), 11)
                output = Path(os.fsdecode(result.stdout.split(b"cleanup logs in ", 1)[1].strip()))
                self.assertEqual(output.parent, logs)
                self.assertTrue((output / "release-lease.log").is_file())
            finally:
                os.close(fd)

    def test_cleanup_reports_each_failure_and_keeps_full_logs(self):
        source = (HELPER.parents[2] / "dev/e2e/preview-acceptance.sh").read_text()
        cleanup = source[source.index("cleanup_step() {"):source.index("trap cleanup_acceptance EXIT")]
        with tempfile.TemporaryDirectory(prefix="subyard-preview-cleanup-", dir="/tmp") as log_dir:
            program = r'''
set -euo pipefail
CLEANUP_LOG_DIR=$1
LOCAL_TEMP=/tmp/subyard-agent-e2e.fixture
declare -A GUEST_DIRS=([1]=fixture [2]=fixture)
failure() { seq 1 30 | sed "s/^/$1 /" >&2; return 7; }
payload() { failure owner-cleanup; }
cleanup_guest() { failure "cleanup-guest-$1"; }
release_lease() { failure release-lease; }
find() { failure local-cleanup; }
release_run_temp() { failure release-run-temp; }
'''
            result = subprocess.run(
                ["bash", "-c", program + cleanup + "\ntrap cleanup_acceptance EXIT\nexit 5", "bash", log_dir],
                capture_output=True, timeout=10,
            )
            self.assertEqual(result.returncode, 3, result.stderr)
            self.assertIn(b"cleanup failed (workload exit 5)", result.stderr)
            for step in ("owner-cleanup", "cleanup-guest-1", "cleanup-guest-2",
                         "release-lease", "local-cleanup", "release-run-temp"):
                with self.subTest(step=step):
                    self.assertIn(f"{step} failed (exit 7)".encode(), result.stderr)
                    self.assertIn(f"{step} 30\n".encode(), result.stderr)
                    self.assertNotIn(f"{step} 1\n".encode(), result.stderr)
                    self.assertIn(f"{step} 1\n", (Path(log_dir) / f"{step}.log").read_text())


class PreviewPresetCleanupTest(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix="subyard-preview-preset-", dir="/tmp")
        self.addCleanup(temporary.cleanup)
        self.state = Path(temporary.name)
        self.state.chmod(0o755)
        self.runtime = self.state / "runtime/releases/fixture"
        self.presets = self.runtime / "config/yards/profiles"
        self.presets.mkdir(parents=True)
        (self.runtime / "bin").mkdir()
        (self.runtime / "bin/yard").write_text("#!/bin/sh\n")
        (self.state / "bin").mkdir()
        (self.state / "bin/yard").symlink_to(self.runtime / "bin/yard")
        self.marker = "subyard-preview-acceptance-v1:1234abcd:2"
        (self.state / ".marker").write_text(self.marker + "\n")
        (self.state / ".marker").chmod(0o644)
        self.config = self.state / "config/yards/named/config.env"
        self.config.parent.mkdir(parents=True)
        self.before = "# " + self.marker + "\nSSH_PORT=2222\n"
        self.config.write_text(self.before + "YARD_TEMPLATE=canonical-no-projects\n")
        self.config.chmod(0o600)
        (self.state / "project-role-config.backup").write_text(self.before)
        (self.state / "project-role-config.backup").chmod(0o600)
        self.preset = self.presets / "canonical-no-projects.env"
        self.neighbor = self.presets / "ordinary.env"
        self.neighbor.write_text("ALLOWS_PROJECTS=true\n")
        self.neighbor.chmod(0o644)
        source = (HELPER.parents[2] / "dev/e2e/preview-lifecycle.sh").read_text()
        fixture_logs = source[source.index("print_fixture_logs() {"):source.index("\nyard() {")]
        stop_ssh_master = source[source.index("stop_ssh_master() {"):source.index("stop_sessions() {")]
        self.cleanup = fixture_logs + "\n" + stop_ssh_master + source[source.index("cleanup_canonical_preset() {"):source.index('\n[ ! -e "$STATE" ]')]
        create = source.split("<<'PRESET_RECEIPT'\n", 1)[1].split("\nPRESET_RECEIPT", 1)[0]
        subprocess.run([sys.executable, "-c", create, str(self.state), str(self.runtime), str(self.preset)], check=True)

    def cleanup_fixture(self):
        assignments = {"STATE": self.state, "MARKER": self.marker, "NAME": "named", "RUN_ID": "1234abcd", "VM": "2", "KIND": "container", "HOME": self.state, "SUBYARD_CONFIG_HOME": self.state / "config"}
        program = "set -euo pipefail\nPHASE=owner-cleanup\nPREVIEW_SSH_ALIAS=''\n"
        program += "\n".join(key + "=" + shlex.quote(str(value)) for key, value in assignments.items()) + "\n"
        program += '''stop_sessions() { :; }
incus() { printf true; }
ssh() {
  [ "$1:$3" = "-O:yard-preview-remote" ] || return 8
  case "$2" in
    check) [ -e "$STATE/master-active" ] && [ ! -e "$STATE/master-expired" ] ;;
    exit)
      touch "$STATE/master-exit-called"
      if [ -e "$STATE/expire-on-exit" ]; then touch "$STATE/master-expired"; fi
      printf 'fixture exit request refused\\n' >&2
      return 7 ;;
    *) return 8 ;;
  esac
}
yard() {
  # Model only the owning admission prerequisite, not the core inventory parser.
  [ ! -e "$STATE/runtime/releases/fixture/config/yards/profiles/canonical-no-projects.env" ] || return 1
  if [ "$*" = "network isolation off --yes" ]; then
    [ -f "$STATE/teardown-complete" ] || return 1
    printf 'isolation disabled after teardown\\n'
    return
  fi
  if [ -f "$STATE/fail-teardown" ]; then
    printf 'fixture teardown refused\\n' >&2
    return 7
  fi
  touch "$STATE/teardown-complete"
  printf 'teardown reached after sealed fixture restoration\\n'
}
sudo() { [ "$1:$2" = -n:find ]; }
'''
        result = subprocess.run(["bash", "-c", program + self.cleanup], capture_output=True, timeout=10)
        self.assertEqual(self.config.read_text(), self.before)
        self.assertEqual(self.neighbor.read_text(), "ALLOWS_PROJECTS=true\n")
        return result

    def test_restores_role_then_removes_only_owned_runtime_preset(self):
        result = self.cleanup_fixture()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(self.preset.exists())
        self.assertFalse((self.state / "canonical-preset.json").exists())
        self.assertIn(b"teardown reached after sealed fixture restoration", (self.state / "cleanup-named.log").read_bytes())

    def test_disables_isolation_after_teardown(self):
        (self.state / "isolation-enabled").touch()
        result = self.cleanup_fixture()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((self.state / "isolation-cleanup.log").read_text(), "isolation disabled after teardown\n")

    def test_remote_cleanup_checks_master_without_preview_session(self):
        remote = self.config.parent.parent / "preview-remote" / "config.env"
        remote.parent.mkdir()
        remote.touch()
        result = self.cleanup_fixture()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse((self.state / "master-exit-called").exists())

        (self.state / "master-active").touch()
        result = self.cleanup_fixture()
        self.assertNotEqual(result.returncode, 0)
        self.assertTrue((self.state / "master-exit-called").exists())
        self.assertIn(b"SSH control master still active for yard-preview-remote", result.stderr)
        self.assertIn(b"fixture exit request refused", result.stderr)

        (self.state / "expire-on-exit").touch()
        result = self.cleanup_fixture()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue((self.state / "master-expired").exists())

    def test_owner_cleanup_failure_keeps_newest_fixture_log_in_tail(self):
        (self.state / "fail-teardown").touch()
        older = self.state / "older.log"
        older.write_text("older fixture output\n" * 30)
        os.utime(older, (0, 0))
        result = self.cleanup_fixture()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn(b"preview-lifecycle: older.log", result.stderr)
        self.assertEqual(result.stderr.splitlines()[-2:], [
            b"preview-lifecycle: cleanup-named.log", b"fixture teardown refused",
        ])

    def test_changed_preset_identity_or_content_is_retained(self):
        for drift in ("content", "ownership", "symlink", "parent"):
            with self.subTest(drift=drift):
                # A fresh real filesystem fixture per distinct refusal.
                self.setUp()
                receipt = self.state / "canonical-preset.json"
                if drift == "content":
                    self.preset.write_text("ALLOWS_PROJECTS=true\n")
                elif drift == "ownership":
                    record = json.loads(receipt.read_text())
                    record["preset"][2] += 1
                    receipt.write_text(json.dumps(record))
                elif drift == "symlink":
                    self.preset.unlink()
                    self.preset.symlink_to(self.neighbor)
                else:
                    self.presets.rename(self.presets.with_name("original-profiles"))
                    self.presets.mkdir()
                    self.preset.write_text("ALLOWS_PROJECTS=false\n")
                    self.preset.chmod(0o644)
                    self.neighbor.write_text("ALLOWS_PROJECTS=true\n")
                before = (self.preset.lstat(), self.preset.read_bytes())
                result = self.cleanup_fixture()
                self.assertNotEqual(result.returncode, 0)
                self.assertTrue(receipt.exists())
                self.assertEqual(self.preset.lstat().st_ino, before[0].st_ino)
                self.assertEqual(self.preset.read_bytes(), before[1])


class PreviewTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="subyard-preview-test-", dir="/tmp")
        self.addCleanup(self.temp.cleanup)
        self.base = Path(self.temp.name)
        self.endpoint = self.base / "preview.json"
        self.checkout = self.base / "checkout"
        self.checkout.mkdir(mode=0o700)
        subprocess.run(["git", "init", "-q", str(self.checkout)], check=True)
        self.site = self.checkout / "site"
        self.site.mkdir(mode=0o700)
        self.write(self.site / "index.html", b"first preview")
        # Same command line shape as the installed helper: python3 <path>/subyard-preview.
        self.launcher = self.base / "bin/subyard-preview"
        self.launcher.parent.mkdir()
        self.write(self.launcher, LAUNCH.encode())
        self.nested = self.checkout / "nested"
        self.nested.mkdir(mode=0o700)

    def write(self, path, content, mode=0o600):
        path.write_bytes(content)
        path.chmod(mode)

    def launch(self, *args, cwd=None):
        process = subprocess.Popen(
            [sys.executable, str(self.launcher), str(HELPER), str(self.endpoint), str(ADDRESS[1]), *args],
            cwd=cwd or self.nested,
            stdout=subprocess.PIPE, stderr=subprocess.PIPE,
        )
        self.addCleanup(self.stop, process)
        return process

    def stop(self, process):
        if process.poll() is None:
            process.terminate()
            try:
                process.wait(timeout=5)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait(timeout=5)
        process.stdout.close()
        process.stderr.close()

    def start(self, directory="site", cwd=None, url=URL):
        process = self.launch(directory, cwd=cwd)
        with selectors.DefaultSelector() as selector:
            selector.register(process.stdout, selectors.EVENT_READ)
            self.assertTrue(selector.select(timeout=5), "preview did not report readiness")
        line = process.stdout.readline()
        self.assertEqual(line, ("Preview: " + url + "\n").encode())
        self.assertIsNone(process.poll())
        return process

    def request(self, path="/", method="GET"):
        connection = http.client.HTTPConnection(*ADDRESS, timeout=10)
        try:
            connection.request(method, path)
            response = connection.getresponse()
            return response.status, dict(response.getheaders()), response.read()
        finally:
            connection.close()

    def denied(self, path):
        status, headers, body = self.request(path)
        self.assertEqual(status, 404, path)
        self.assertEqual(headers["Cache-Control"], "no-store")
        self.assertEqual(body, b"Not found\n")
        self.assertNotIn(str(self.base).encode(), body)

    def reject(self, directory, cwd=None):
        process = self.launch(directory, cwd=cwd)
        stdout, stderr = process.communicate(timeout=5)
        self.assertNotEqual(process.returncode, 0)
        self.assertEqual(stdout, b"")
        self.assertTrue(stderr.startswith(b"subyard-preview: "))
        self.assertNotIn(str(self.base).encode(), stderr)
        return stderr

    def test_http_live_edits_and_lifecycle(self):
        process = self.start()
        # A wildcard listener would also reserve this other loopback address.
        with socket.socket() as other_address:
            other_address.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            other_address.bind(("127.0.0.2", ADDRESS[1]))
            with self.assertRaises(OSError):
                socket.create_connection(("127.0.0.2", ADDRESS[1]), timeout=1)
        status, headers, body = self.request()
        self.assertEqual((status, body), (200, b"first preview"))
        self.assertEqual(headers["Cache-Control"], "no-store")
        self.assertEqual(headers["Content-Type"], "text/html")
        self.assertEqual(self.request("/?reload=1")[2], b"first preview")
        self.write(self.site / "index.html", b"edited preview")
        self.assertEqual(self.request()[2], b"edited preview")
        status, headers, body = self.request(method="HEAD")
        self.assertEqual((status, body), (200, b""))
        self.assertEqual(headers["Content-Length"], str(len(b"edited preview")))
        self.assertEqual(headers["Cache-Control"], "no-store")
        self.stop(process)
        with self.assertRaises(OSError):
            socket.create_connection(ADDRESS, timeout=1)
        # The fixed address is reusable as soon as the foreground process exits.
        restarted = self.start()
        restarted.send_signal(signal.SIGINT)
        self.assertEqual(restarted.wait(timeout=5), 0)
        self.assertEqual(restarted.stderr.read(), b"")

    def test_stalled_download_allows_another_request_and_shutdown(self):
        size = 64 * 1024 * 1024
        large_file = self.site / "large.bin"
        with large_file.open("wb") as target:
            target.truncate(size)
        large_file.chmod(0o600)
        process = self.start()

        with socket.socket() as slow_reader:
            # Limit the advertised receive window before connecting, then
            # leave the response body unread so the server cannot send it all.
            slow_reader.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 4096)
            slow_reader.settimeout(3)
            slow_reader.connect(ADDRESS)
            slow_reader.sendall(b"GET /large.bin HTTP/1.0\r\n\r\n")
            with http.client.HTTPResponse(slow_reader) as response:
                response.begin()
                self.assertEqual(response.status, 200)
                self.assertEqual(response.getheader("Content-Length"), str(size))
                status, _, body = self.request()
                self.assertEqual((status, body), (200, b"first preview"))

                process.send_signal(signal.SIGINT)
                self.assertEqual(process.wait(timeout=5), 0)
                self.assertEqual(process.stderr.read(), b"")

    def test_requests_cannot_escape_or_list(self):
        outside = self.base / "outside.html"
        self.write(outside, b"outside secret")
        (self.site / "listing").mkdir(mode=0o700)
        self.write(self.site / "listing/item.txt", b"must not list")
        (self.site / "linked-file").symlink_to(outside)
        (self.site / "linked-dir").symlink_to(self.base, target_is_directory=True)
        (self.site / "internal-link").symlink_to("index.html")
        os.mkfifo(self.site / "fifo", 0o600)
        self.write(self.site / "unreadable", b"private", 0o000)
        process = self.start()
        for path in (
            "/missing", "/listing/", "/../outside.html", "/%2e%2e/outside.html",
            "/%2e%2e%2foutside.html", "/linked-file", "/linked-dir/outside.html",
            "/internal-link", "/fifo", "/unreadable", "/.git/config", "/%00",
        ):
            with self.subTest(path=path):
                self.denied(path)
        status, headers, body = self.request("/missing", "HEAD")
        self.assertEqual((status, body), (404, b""))
        self.assertEqual(headers["Cache-Control"], "no-store")
        status, headers, body = self.request("/outside.html", "POST")
        self.assertEqual((status, body), (501, b"Request failed\n"))
        self.assertEqual(headers["Cache-Control"], "no-store")
        self.assertEqual(self.request()[0], 200, "special files must not block the server")
        process.terminate()
        stdout, stderr = process.communicate(timeout=5)
        self.assertEqual((stdout, stderr), (b"", b""))

    def test_runtime_replacements_and_directory_indexes(self):
        self.write(self.base / "outside.html", b"outside secret")
        child = self.site / "child"
        child.mkdir(mode=0o700)
        self.write(child / "index.html", b"child page")
        self.start()
        self.assertEqual(self.request("/child/")[2], b"child page")
        (child / "index.html").unlink()
        (child / "index.html").symlink_to(self.site / "index.html")
        self.denied("/child/")
        self.write(self.site / "asset.txt", b"original")
        self.assertEqual(self.request("/asset.txt")[2], b"original")
        (self.site / "asset.txt").unlink()
        os.mkfifo(self.site / "asset.txt", 0o600)
        self.denied("/asset.txt")
        child.rename(self.site / "old-child")
        child.symlink_to(self.base, target_is_directory=True)
        self.denied("/child/outside.html")

    def test_cli_checkout_and_root_validation(self):
        outside = self.base / "outside"
        outside.mkdir(mode=0o700)
        (self.checkout / "escape").symlink_to(outside, target_is_directory=True)
        (self.checkout / "internal-link").symlink_to("site", target_is_directory=True)
        os.mkfifo(self.checkout / "fifo", 0o600)
        (self.checkout / "unreadable").mkdir(mode=0o700)
        (self.checkout / "unreadable").chmod(0o000)
        for directory in (
            str(self.site), "../outside", "site/../site", "escape", "internal-link",
            "missing", "site/index.html", "fifo", "unreadable", ".git", "",
        ):
            with self.subTest(directory=directory):
                self.reject(directory)
        self.reject("site", cwd=outside)
        self.reject("site", cwd=self.checkout / ".git")
        bare = self.base / "bare"
        subprocess.run(["git", "init", "--bare", "-q", str(bare)], check=True)
        self.reject(".", cwd=bare)
        process = self.launch()
        self.assertNotEqual(process.wait(timeout=5), 0)

    def test_workspace_root_blocks_git_metadata(self):
        self.write(self.checkout / "index.html", b"workspace page")
        self.start(".")
        self.assertEqual(self.request()[2], b"workspace page")
        self.denied("/.git/config")

    def test_busy_port_has_no_readiness_or_remap(self):
        with socket.socket() as listener:
            listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            listener.bind(ADDRESS)
            listener.listen()
            self.assertIn(("%s:%d is already in use" % ADDRESS).encode(), self.reject("site"))
            self.write(self.endpoint, b'{"version":1,"host":"100.64.1.20","port":32222}', 0o644)
            self.assertIn(("%s:%d is already in use" % ADDRESS).encode(), self.reject("site"))

    def test_new_run_replaces_previous_preview(self):
        previous = self.start()
        other = self.checkout / "other"
        other.mkdir(mode=0o700)
        self.write(other / "index.html", b"second preview")
        self.reject("missing")
        self.assertEqual(self.request()[2], b"first preview")
        current = self.start("other")
        self.assertEqual(previous.wait(timeout=5), -signal.SIGTERM)
        self.assertEqual(self.request()[2], b"second preview")
        current.send_signal(signal.SIGSTOP)
        self.start()
        self.assertEqual(current.wait(timeout=5), -signal.SIGTERM)

    def test_unusable_bind_host_keeps_previous_preview(self):
        self.start()
        self.write(self.endpoint, json.dumps({"version": 1, "host": "192.168.1.2",
                   "port": 32222, "bindHost": "10.255.255.254"}).encode(), 0o644)
        self.reject("site")
        self.assertEqual(self.request()[2], b"first preview")

    def test_concurrent_starts_leave_one_preview(self):
        processes = [self.launch("site") for _ in range(4)]
        for process in processes:
            with selectors.DefaultSelector() as selector:
                selector.register(process.stdout, selectors.EVENT_READ)
                self.assertTrue(selector.select(timeout=10))
            self.assertIn(process.stdout.readline(), (b"", ("Preview: " + URL + "\n").encode()))
        self.assertEqual(self.request()[2], b"first preview")
        alive = [process for process in processes if process.poll() is None]
        self.assertEqual(len(alive), 1)
        for process in processes:
            if process not in alive:
                self.assertEqual((process.returncode, process.stderr.read()), (-signal.SIGTERM, b""))

    def test_starter_waits_for_another_takeover(self):
        previous = self.start()
        with HELPER.open() as lock, selectors.DefaultSelector() as selector:
            fcntl.flock(lock, fcntl.LOCK_EX)
            waiting = self.launch("site")
            selector.register(waiting.stdout, selectors.EVENT_READ)
            self.assertFalse(selector.select(timeout=1))
            self.assertIsNone(previous.poll())
            fcntl.flock(lock, fcntl.LOCK_UN)
            self.assertTrue(selector.select(timeout=5))
        self.assertEqual(previous.wait(timeout=5), -signal.SIGTERM)

    def test_unrelated_server_with_helper_name_is_not_stopped(self):
        directory = self.base / "served/subyard-preview"
        directory.mkdir(parents=True)
        server = subprocess.Popen(
            [sys.executable, "-u", "-m", "http.server", str(ADDRESS[1]), "--bind", ADDRESS[0],
             "--directory", str(directory)], stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        self.addCleanup(self.stop, server)
        server.stdout.readline()
        self.assertIn(b"already in use", self.reject("site"))
        self.assertIsNone(server.poll())

    def test_installed_endpoint_advertises_owner_but_serves_guest_loopback(self):
        endpoint = {"version": 1, "host": "100.64.1.20", "port": 32222}
        self.write(self.endpoint, json.dumps(endpoint).encode(), 0o644)
        process = self.start(url="http://100.64.1.20:32222/")
        self.assertEqual(self.request()[2], b"first preview")
        with socket.socket() as other_address:
            other_address.bind(("127.0.0.2", ADDRESS[1]))
        self.stop(process)
        self.write(self.endpoint, json.dumps({"version": 1, "host": ADDRESS[0], "port": ADDRESS[1]}).encode(), 0o644)
        self.start()
        self.assertEqual(self.request()[2], b"first preview")

    def test_endpoint_schema_and_address_validation(self):
        self.assertEqual(PREVIEW["ADDRESS"], ("127.0.0.1", 8765))
        for host, port in (("127.0.0.1", 8765), ("100.64.0.0", 1024), ("100.127.255.255", 65535)):
            payload = json.dumps({"version": 1, "host": host, "port": port})
            self.assertEqual(PREVIEW["parse_endpoint"](payload), ("http://%s:%d/" % (host, port), None))
        for host in ("10.1.2.3", "172.16.0.1", "172.31.255.254", "192.168.1.2"):
            endpoint = {"version": 1, "host": host, "port": 32222, "bindHost": "10.80.0.2"}
            self.assertEqual(PREVIEW["parse_endpoint"](json.dumps(endpoint)),
                             ("http://%s:32222/" % host, "10.80.0.2"))
        valid = {"version": 1, "host": "100.64.1.20", "port": 32222}
        invalid = [
            {}, [], None, {**valid, "extra": 1}, {**valid, "version": 2},
            {**valid, "version": True}, {**valid, "version": 1.0},
            {**valid, "port": True}, {**valid, "port": "32222"}, {**valid, "port": 32222.0},
            {**valid, "port": 1023}, {**valid, "port": 65536},
            {**valid, "host": "127.0.0.1"}, {**valid, "host": "127.0.0.2"},
            {**valid, "host": "100.63.255.255"}, {**valid, "host": "100.128.0.0"},
            {**valid, "host": "100.064.1.20"}, {**valid, "host": "::1"},
            {**valid, "host": "owner.example"}, {**valid, "host": 100},
            {**valid, "host": "8.8.8.8"}, {**valid, "host": "172.32.0.1"},
            {**valid, "host": "169.254.1.2"}, {**valid, "host": "198.18.0.1"},
            {**valid, "bindHost": "0.0.0.0"}, {**valid, "bindHost": "127.0.0.1"},
            {**valid, "bindHost": "8.8.8.8"}, {**valid, "bindHost": None},
            {**valid, "bindHost": "100.64.1.2"},
            {"version": 1, "host": "127.0.0.1", "port": 8765, "bindHost": "10.80.0.2"},
        ]
        for endpoint in invalid:
            with self.subTest(endpoint=endpoint), self.assertRaises(ValueError):
                PREVIEW["parse_endpoint"](json.dumps(endpoint))
        for payload in ("not JSON", '{"version":1,"host":"127.0.0.1","port":8765,"port":8765}'):
            with self.subTest(payload=payload), self.assertRaises(ValueError):
                PREVIEW["parse_endpoint"](payload)

    def test_unavailable_vm_bind_fails_and_releases_loopback(self):
        self.write(self.endpoint, json.dumps({"version": 1, "host": "192.168.1.2",
                   "port": 32222, "bindHost": "10.255.255.254"}).encode(), 0o644)
        self.assertEqual(self.reject("site"), ("subyard-preview: cannot listen on 10.255.255.254:%d\n" % ADDRESS[1]).encode())
        with socket.socket() as listener:
            listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            listener.bind(ADDRESS)

    def test_help_provides_operator_tunnel_recipe(self):
        process = self.launch("--help")
        stdout, stderr = process.communicate(timeout=5)
        self.assertEqual((process.returncode, stderr), (0, b""))
        self.assertIn(b"ssh -S none -N -L 127.0.0.1:<local-port>:127.0.0.1:8765 <yard-alias>", stdout)
        self.assertIn(b"operator's ~/.ssh/subyard*.config", stdout)

    def test_invalid_endpoint_metadata_fails_before_listening(self):
        valid = json.dumps({"version": 1, "host": ADDRESS[0], "port": ADDRESS[1]}).encode()
        for payload, mode in ((b"invalid JSON", 0o644), (valid + b" " * 1024, 0o644), (valid, 0o664), (valid, 0o646)):
            with self.subTest(payload=payload[:20], mode=mode):
                self.write(self.endpoint, payload, mode)
                self.assertEqual(self.reject("site"), b"subyard-preview: invalid preview endpoint metadata\n")
        self.endpoint.unlink()
        for kind in ("symlink", "fifo", "directory"):
            with self.subTest(kind=kind):
                if kind == "symlink":
                    self.endpoint.symlink_to(self.base / "missing")
                elif kind == "fifo":
                    os.mkfifo(self.endpoint, 0o600)
                else:
                    self.endpoint.mkdir(mode=0o700)
                self.assertEqual(self.reject("site"), b"subyard-preview: invalid preview endpoint metadata\n")
                if kind == "directory":
                    self.endpoint.rmdir()
                else:
                    self.endpoint.unlink()
        with socket.socket() as listener:
            listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            listener.bind(ADDRESS)


if __name__ == "__main__":
    unittest.main()
