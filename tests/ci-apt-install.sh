#!/usr/bin/env bash
# Host-free contract for the CI apt helper: the runner image's packages.microsoft.com source is
# disabled and apt is set to IPv4 with retries before apt runs, and every apt failure stops the
# helper with apt's own status.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
python3 -B - "$ROOT" <<'PY'
import os
from contextlib import redirect_stdout
from http.server import BaseHTTPRequestHandler, HTTPServer
from io import StringIO
from pathlib import Path
import subprocess
import sys
import tempfile
from threading import Thread
from unittest.mock import MagicMock, Mock, mock_open, patch

root = Path(sys.argv[1])
helper = root / "dev/ci/apt-install.sh"

# Workflows and the hosted runner install packages only through the helper, so no apt failure
# can be skipped inside an && list that a later command in the same step outlives.
for path in [*(root / ".github/workflows").glob("*.yml"), root / "dev/ci/periodic-e2e.sh"]:
    assert "apt-get" not in path.read_text(), f"{path.name} calls apt-get instead of dev/ci/apt-install.sh"

with tempfile.TemporaryDirectory(prefix="subyard-ci-apt-", dir="/tmp") as temporary:
    fixture = Path(temporary)
    tools = fixture / "bin"
    tools.mkdir()
    # Real file operations for the source move; apt calls are traced with configurable status.
    (tools / "sudo").write_text("""#!/bin/bash
[ "$1" = -n ] || exit 99
shift
case "$1" in
  install|mv) exec "$@" ;;
  apt-get) [ -f "$CONF" ] || exit 97
    printf '%s\\n' "$*" >> "$TRACE"
    case "$2" in update) exit "$UPDATE_EXIT" ;; install) exit "$INSTALL_EXIT" ;; esac ;;
esac
exit 98
""")
    (tools / "sudo").chmod(0o700)

    conf = fixture / "apt.conf.d/80-subyard-ci-network"

    def run(update=0, install=0, hosted=True, args=("jq", "ripgrep")):
        sources, disabled, trace = fixture / "sources", fixture / "disabled", fixture / "trace"
        aptconf = fixture / "apt.conf.d"
        trace.unlink(missing_ok=True)
        conf.unlink(missing_ok=True)
        aptconf.mkdir(exist_ok=True)
        for directory in (sources, disabled):
            if directory.exists():
                for entry in directory.iterdir():
                    entry.unlink()
                directory.rmdir()
        sources.mkdir()
        (sources / "microsoft-prod.list").write_text(
            "deb [arch=amd64] https://packages.microsoft.com/ubuntu/24.04/prod noble main\n")
        (sources / "microsoft-edge.sources").write_text(
            "Types: deb\nURIs: https://packages.microsoft.com/repos/edge\nSuites: stable\n")
        (sources / "ubuntu.sources").write_text("Types: deb\nURIs: http://archive.ubuntu.com/ubuntu\n")
        (sources / "notes.txt").write_text("https://packages.microsoft.com/ is not an apt source\n")
        env = dict(os.environ, PATH=f"{tools}:{os.environ['PATH']}", TRACE=str(trace),
                   UPDATE_EXIT=str(update), INSTALL_EXIT=str(install),
                   SUBYARD_CI_APT_SOURCES=str(sources), SUBYARD_CI_APT_DISABLED=str(disabled),
                   SUBYARD_CI_APT_CONF=str(aptconf), CONF=str(conf))
        env.pop("GITHUB_ACTIONS", None)
        env.pop("RUNNER_ENVIRONMENT", None)
        if hosted:
            env.update(GITHUB_ACTIONS="true", RUNNER_ENVIRONMENT="github-hosted")
        result = subprocess.run(["bash", str(helper), *args], env=env, capture_output=True, text=True)
        calls = trace.read_text().splitlines() if trace.exists() else []
        left = sorted(entry.name for entry in sources.iterdir())
        moved = sorted(entry.name for entry in disabled.iterdir()) if disabled.exists() else []
        return result, calls, left, moved

    result, calls, left, moved = run()
    assert result.returncode == 0, result.stderr
    assert calls == ["apt-get update -qq", "apt-get install -y jq ripgrep"], calls
    assert left == ["notes.txt", "ubuntu.sources"], left
    assert moved == ["microsoft-edge.sources", "microsoft-prod.list"], moved
    # Apt calls see the network settings: the fake sudo refuses apt without the file.
    assert conf.read_text() == 'Acquire::ForceIPv4 "true";\nAcquire::Retries "5";\n', conf.read_text()
    assert conf.stat().st_mode & 0o777 == 0o644, oct(conf.stat().st_mode)

    # A failed update stops before install with apt's status; the third-party source is already off.
    result, calls, left, moved = run(update=100)
    assert result.returncode == 100, (result.returncode, result.stderr)
    assert calls == ["apt-get update -qq"], calls
    assert moved == ["microsoft-edge.sources", "microsoft-prod.list"], moved

    result, calls, _, _ = run(install=100, args=("-qq", "--no-install-recommends", "jq"))
    assert result.returncode == 100, (result.returncode, result.stderr)
    assert calls == ["apt-get update -qq", "apt-get install -y -qq --no-install-recommends jq"], calls

    # Outside a GitHub-hosted runner it changes nothing and runs no apt command.
    result, calls, left, moved = run(hosted=False)
    assert result.returncode == 2 and "outside a disposable GitHub-hosted runner" in result.stderr, result
    assert calls == [] and moved == [] and len(left) == 4, (calls, left, moved)
    assert not conf.exists()

    result, calls, _, _ = run(args=())
    assert result.returncode == 2 and "usage:" in result.stderr and calls == [], result
    # Execute the real guest bootstrap prefixes with only /etc relocated. All later
    # package operations (including profile installs) inherit the same apt policy.
    (tools / "apt-get").write_text("""#!/bin/bash
printf '%s\\n' "$*" >> "$TRACE"
grep -Fxq 'Acquire::Retries "5";' "$RETRY_CONF" || exit 96
grep -Fxq 'Acquire::ForceIPv4 "true";' "$CONF" || exit 97
""")
    (tools / "apt-get").chmod(0o700)
    for kind in ("yard", "base"):
        conf = fixture / "apt.conf.d/99force-ipv4"
        retry_conf = fixture / "apt.conf.d/99subyard-retries"
        conf.unlink(missing_ok=True)
        retry_conf.unlink(missing_ok=True)
        trace = fixture / "guest-trace"
        trace.unlink(missing_ok=True)
        if kind == "yard":
            script = (root / "scripts/04-provision-subyard.sh").read_text()
            script = script.split("cat <<'EOS'\n", 1)[1].split("\ngit lfs install", 1)[0]
        else:
            script = (root / "scripts/e2e-lab/base.sh").read_text()
            script = script.split("# The runtime executes this file", 1)[0] + "\nbase_update_distro\n"
        script = script.replace("/etc/apt/apt.conf.d", str(fixture / "apt.conf.d"))
        result = subprocess.run(["bash", "-euc", script], capture_output=True, text=True,
                                env=dict(os.environ, PATH=f"{tools}:{os.environ['PATH']}",
                                         CONF=str(conf), RETRY_CONF=str(retry_conf), TRACE=str(trace)))
        assert result.returncode == 0, (kind, result.stderr)
        assert len(trace.read_text().splitlines()) == (3 if kind == "yard" else 2)
        assert conf.stat().st_mode & 0o777 == 0o644, oct(conf.stat().st_mode)
        assert conf.read_text() == 'Acquire::ForceIPv4 "true";\n'
        assert retry_conf.read_text() == 'Acquire::Retries "5";\n'
        assert retry_conf.stat().st_mode & 0o777 == 0o644, oct(retry_conf.stat().st_mode)
print("ok: runner, yard and base-image apt policy enables bounded retries before package operations")

# Load the same fetch guard the builder calls. Drive its observation intervals
# with a fake apt process and exercise the real HTTP probe against fake peers.
program = subprocess.check_output(
    ["bash", "-euc", '. "$1"; python3() { cat; }; base_fetch_apt update -qq',
     "bash", str(root / "scripts/e2e-lab/base.sh")], text=True)
guard = {}
exec(compile(program, "base_fetch_apt", "exec"), guard)
command = ["apt-get", "update", "-qq"]
plan = "'http://configured.example/ubuntu/dists/noble/InRelease' index 0\n"
tick = subprocess.TimeoutExpired(command, 10)

for scenario in ("dead", "recovered", "progress"):
    apt = MagicMock()
    apt.__enter__.return_value = apt
    apt.wait.side_effect = [tick, tick, 0] if scenario != "progress" else [tick, tick, tick, 0]
    apt.poll.return_value = None
    initial = {}
    grown = {"index.partial": 128}
    samples = [initial] * 5 if scenario != "progress" else [
        initial, initial, initial, grown, grown, grown,
    ]
    peer = Mock()
    peer.request.side_effect = [
        OSError("no route to host"),
        None if scenario == "recovered" else OSError("no route to host"),
    ]
    peer.getresponse.return_value.status = 200
    output = StringIO()
    with patch.object(subprocess, "Popen", return_value=apt) as launch, \
            patch.object(subprocess, "run", side_effect=[
                subprocess.CompletedProcess(command, 0, stdout=plan),
                subprocess.CompletedProcess(["ip"], 0, stdout=b"default via 192.0.2.1\n"),
            ]) as run, \
            patch.dict(guard, progress=Mock(side_effect=samples),
                       open=mock_open(read_data=b"nameserver 192.0.2.53\n")), \
            patch("http.client.HTTPConnection", return_value=peer) as connection, \
            patch("time.monotonic", return_value=0), patch("signal.setitimer"), redirect_stdout(output):
        status = guard["fetch"](command)
    launch.assert_called_once()
    assert launch.call_args.args == (command,)
    assert run.call_args_list[0].args[0] == ["apt-get", "update", "--print-uris"]
    assert connection.call_count == 2, scenario
    connection.assert_called_with("configured.example", 80, timeout=3)
    peer.request.assert_called_with("HEAD", "/ubuntu/dists/noble/InRelease")
    if scenario == "dead":
        assert status == 100, status
        apt.terminate.assert_called_once_with()
        evidence = output.getvalue()
        assert "default via 192.0.2.1" in evidence, evidence
        assert "nameserver 192.0.2.53" in evidence, evidence
        assert "http://configured.example:80 OSError" in evidence, evidence
    else:
        assert status == 0, status
        apt.terminate.assert_not_called()
print("ok: builder apt stops on an unreachable mirror and preserves a recovering or progressing fetch")

origin, target = Mock(), Mock()
origin.getresponse.return_value.status = 302
origin.getresponse.return_value.getheader.return_value = "//cdn.example/mirror/index"
def unreachable_target(*_):
    guard["ipv4"]("cdn.example", 80)
    raise TimeoutError


target.request.side_effect = unreachable_target
with patch("http.client.HTTPConnection", side_effect=[origin, target]) as connect, \
        patch.object(subprocess, "run", return_value=subprocess.CompletedProcess(
            ["getent"], 0, stdout="192.0.2.10 STREAM cdn.example\n")), \
        patch("time.monotonic", return_value=0), patch("signal.setitimer") as timer:
    reachable, evidence = guard["mirror_status"](
        {("http", "configured.example", 80): "/redirect"})
assert not reachable and connect.call_count == 2, evidence
assert "http://configured.example:80 HTTP 302" in evidence, evidence
assert "http://cdn.example:80 TimeoutError (IPv4 192.0.2.10)" in evidence, evidence
target.request.assert_called_once_with("HEAD", "/mirror/index")
assert [item.args[1] for item in timer.call_args_list] == [3, 0]

with tempfile.TemporaryDirectory(prefix="subyard-builder-apt-") as directory:
    root_path = Path(directory)
    apt_get = root_path / "apt-get"
    trace = root_path / "trace"
    apt_get.write_text("""#!/bin/bash
printf '%s\n' "$*" >> "$TRACE"
case " $* " in
  *' --print-uris '*)
    if [ -n "${MIRROR:-}" ]; then printf "'%s/index' index 0\n" "$MIRROR"; fi
    exit 0 ;;
  *' --download-only '*) exit "$FETCH_EXIT" ;;
  *' update '*)
    if [ -n "${MIRROR:-}" ]; then printf 'Err: failed index\n'; fi
    printf 'W: Failed to fetch an optional index\n' >&2
    if [ -n "${MIRROR:-}" ]; then exec sleep 60; fi ;;
esac
""")
    apt_get.chmod(0o700)
    for status in (0, 100):
        trace.write_text("")
        env = dict(os.environ, PATH=f"{root_path}:{os.environ['PATH']}",
                   TRACE=str(trace), FETCH_EXIT=str(status))
        result = subprocess.run(
            ["bash", "-euc", '. "$1"; shift; base_fetch_apt "$@"', "bash",
             str(root / "scripts/e2e-lab/base.sh"), "install", "-y", "-qq", "example"],
            env=env, capture_output=True, text=True)
        assert result.returncode == status, result
        prefix = "-o Acquire::http::Timeout=30 -o Acquire::https::Timeout=30"
        expected = [f"{prefix} --download-only install -y example --print-uris",
                    f"{prefix} --download-only install -y -qq example"]
        if status == 0:
            expected.append("--no-download install -y -qq example")
        assert trace.read_text().splitlines() == expected, trace.read_text()
    result = subprocess.run(
        ["bash", "-euc", '. "$1"; base_fetch_apt update -qq', "bash",
         str(root / "scripts/e2e-lab/base.sh")], env=env, capture_output=True, text=True)
    assert result.returncode == 0, result
    assert "W: Failed to fetch an optional index" in result.stdout, result
    assert "[apt fetch diagnostics]" in result.stdout, result

    class Mirror(BaseHTTPRequestHandler):
        def do_HEAD(self):
            self.send_response(200)
            self.end_headers()

        def log_message(self, *_):
            pass

    with HTTPServer(("127.0.0.1", 0), Mirror) as server:
        serving = Thread(target=server.serve_forever)
        serving.start()
        try:
            mirror = f"http://127.0.0.1:{server.server_port}"
            result = subprocess.run(
                ["timeout", "--signal=TERM", "--kill-after=10", "3", "bash", "-euc",
                 '. "$1"; base_fetch_apt update -qq', "bash", str(root / "scripts/e2e-lab/base.sh")],
                env=dict(env, MIRROR=mirror), capture_output=True, text=True, timeout=16)
        finally:
            server.shutdown()
            serving.join()
    assert result.returncode == 124, result
    for detail in ("Err: failed index", "W: Failed to fetch an optional index",
                   "IPv4 routes:", "DNS resolver", f"{mirror} HTTP 200 (IPv4 127.0.0.1)",
                   "[end apt fetch diagnostics]"):
        assert detail in result.stdout, (detail, result)
print("ok: builder probes one redirect and completes the install only after a successful download")
print("ok: builder preserves live apt errors and bounded diagnostics when the fetch times out")
PY
