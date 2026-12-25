#!/usr/bin/env bash
# Host-free contract for the CI apt helper: periodic apt jobs are stopped, the runner image's
# packages.microsoft.com source is disabled and libapt retries, timeouts and lock waits are
# configured before apt runs, every apt failure stops the helper with apt's own status, a
# stalled apt operation ends at its limit with the operation named, and an update that stalls or
# leaves a requested package without a candidate is repeated, explained and finally refused before
# install.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
python3 -B - "$ROOT" <<'PY'
import os
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
import subprocess
import sys
import re
import tempfile
import time
from threading import Event, Thread

root = Path(sys.argv[1])
helper = root / "dev/ci/apt-install.sh"

sys.path.insert(0, str(root / "tests/helpers"))
from workflow_yaml import load_workflows, scalar_strings

# The broad deny pattern covers nested shell snippets without evaluating them.
deny = re.compile(r"\bapt(?!-install\.sh(?![\w.-]))")
for name, workflow in load_workflows(root).items():
    assert not any(deny.search(value) for value in scalar_strings(workflow)), f"{name} bypasses apt-install.sh"
runner = root / "dev/ci/periodic-e2e.sh"
assert not deny.search(runner.read_text()), f"{runner.name} bypasses apt-install.sh"

with tempfile.TemporaryDirectory(prefix="subyard-ci-apt-", dir="/tmp") as temporary:
    fixture = Path(temporary)
    tools = fixture / "bin"
    tools.mkdir()
    # Real file operations for the source move and the real timeout; systemctl and apt calls are
    # traced with configurable status, and apt can stall.
    (tools / "sudo").write_text("""#!/bin/bash
[ "$1" = -n ] || exit 99
shift
# Elevated apt calls are recorded apart from the apt trace.
[ "$1" != apt-get ] || printf 'elevated %s\\n' "$*" >> "$TRACE.elevated"
case "$1" in
  install|mv|timeout|apt-get) exec "$@" ;;
esac
exit 98
""")
    (tools / "systemctl").write_text("""#!/bin/bash
printf 'systemctl %s\\n' "$*" >> "$TRACE"
exit "$STOP_EXIT"
""")
    # The source probe is APT's own reading of the fixture sources.
    (tools / "apt-get").write_text("""#!/bin/bash
[[ " $* " != *" --print-uris update "* ]] || exec /usr/bin/apt-get "$@"
[ -f "$CONF" ] || exit 97
[ "$DEBIAN_FRONTEND" = noninteractive ] || exit 96
printf 'apt-get %s\\n' "$*" >> "$TRACE"
[ "$1" != "$HANG" ] || [ "$(grep -c "^apt-get $1" "$TRACE")" -gt "$HANGS" ] || exec sleep 60
case "$1" in
  update) [ -z "$UPDATE_OUTPUT" ] || printf '%s\n' "$UPDATE_OUTPUT"; exit "$UPDATE_EXIT" ;;
  install) exit "$INSTALL_EXIT" ;;
esac
exit 95
""")
    # A package has a candidate once READY_AFTER updates ran, unless it is UNAVAILABLE; an unknown
    # package prints nothing, as apt-cache does.
    (tools / "apt-cache").write_text("""#!/bin/bash
[ "$1" = policy ] && [ "$2" = -- ] && [ "$#" = 3 ] || exit 94
updates="$(grep -c '^apt-get update' "$TRACE" || true)"
[[ " $UNKNOWN " != *" $3 "* ]] || exit 0
# A localized apt names the field differently; the helper reads it in the C locale.
[ "${LC_ALL:-}" = C ] || { printf '%s:\n  Kandidat: 1.0-1\n' "$3"; exit 0; }
printf '%s:\n  Installed: (none)\n' "$3"
if [ "$updates" -ge "$READY_AFTER" ] && [[ " $UNAVAILABLE " != *" $3 "* ]]; then
  printf '  Candidate: 1.0-1\n'
else
  printf '  Candidate: (none)\n'
fi
# A long version table after the candidate line. Its writer's status is apt-cache's, so a reader
# that stops early ends apt-cache with SIGPIPE, as it would the real one.
[ -n "$LONG_POLICY" ] || exit 0
awk 'BEGIN { for (i = 0; i < 200000; i++) print "     1.0-1 500 http://mirror.example/ubuntu noble/main amd64 Packages" }'
""")
    for tool in ("sudo", "systemctl", "apt-get", "apt-cache"):
        (tools / tool).chmod(0o700)

    conf = fixture / "apt.conf.d/80-subyard-ci-network"
    keyring = fixture / "ubuntu-archive-keyring.gpg"
    keyring.write_bytes(b"fixture keyring")

    main_list = fixture / "sources.list"
    main_text = ("# Ubuntu sources moved to ubuntu.sources\n"
                 "deb https://ci-user:index-secret@mirror.example/ubuntu noble main\n")
    package_lists = fixture / "lists"
    package_lists.mkdir()
    (package_lists / "mirror.example_ubuntu_dists_noble_main_binary-amd64_Packages").write_text("Package: jq\n")
    (package_lists / "lock").write_text("")

    def run(update=0, install=0, hosted=True, args=("jq", "ripgrep"), stop=0, hang="", hangs=9, ready_after=1,
            unavailable="", unknown="", update_output="", long_policy="", extra_env=None,
            ubuntu_sources="Types: deb\nURIs: http://archive.ubuntu.com/ubuntu\nSuites: noble\nComponents: main\n",
            universe="deb http://archive.ubuntu.com/ubuntu noble universe\n", main=None, sources_dir=True,
            unreadable=False):
        sources, disabled, trace = fixture / "sources", fixture / "disabled", fixture / "trace"
        aptconf = fixture / "apt.conf.d"
        trace.unlink(missing_ok=True)
        Path(f"{trace}.elevated").unlink(missing_ok=True)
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
        (sources / "ubuntu.sources").write_text(ubuntu_sources)
        main_list.write_text(main if main is not None else main_text)
        (sources / "notes.txt").write_text("https://packages.microsoft.com/ is not an apt source\n")
        # Only a comment mentions the host; the active entry is the Ubuntu archive.
        (sources / "universe.list").write_text("# deb https://packages.microsoft.com/ubuntu/24.04/prod noble main\n"
                                               + universe)
        if unreadable:
            private = sources / "private.list"
            private.write_text("deb http://archive.ubuntu.com/ubuntu noble main\n")
            private.chmod(0)
        if not sources_dir:
            for entry in sources.iterdir():
                entry.unlink()
            sources.rmdir()
        env = dict(os.environ, PATH=f"{tools}:{os.environ['PATH']}", TRACE=str(trace),
                   UPDATE_EXIT=str(update), INSTALL_EXIT=str(install), STOP_EXIT=str(stop), HANG=hang, HANGS=str(hangs),
                   READY_AFTER=str(ready_after), UNAVAILABLE=unavailable, UNKNOWN=unknown,
                   UPDATE_OUTPUT=update_output, SUBYARD_CI_APT_UPDATE_ATTEMPTS="3",
                   SUBYARD_CI_APT_RETRY_DELAY="0", SUBYARD_CI_APT_MAIN_LIST=str(main_list),
                   SUBYARD_CI_APT_LISTS=str(package_lists), LONG_POLICY=long_policy, RUNNER_TEMP=str(fixture),
                   SUBYARD_CI_APT_UPDATE_TIMEOUT="2", SUBYARD_CI_APT_INSTALL_TIMEOUT="2",
                   SUBYARD_CI_APT_SOURCES=str(sources), SUBYARD_CI_APT_DISABLED=str(disabled),
                   SUBYARD_CI_APT_CONF=str(aptconf), CONF=str(conf), SUBYARD_CI_APT_KEYRING=str(keyring))
        env.pop("GITHUB_ACTIONS", None)
        env.pop("RUNNER_ENVIRONMENT", None)
        if hosted:
            env.update(GITHUB_ACTIONS="true", RUNNER_ENVIRONMENT="github-hosted")
        env.update(extra_env or {})
        result = subprocess.run(["bash", str(helper), *args], env=env, capture_output=True, text=True)
        calls = trace.read_text().splitlines() if trace.exists() else []
        left = sorted(entry.name for entry in sources.iterdir()) if sources.exists() else []
        moved = sorted(entry.name for entry in disabled.iterdir()) if disabled.exists() else []
        return result, calls, left, moved

    stop = ("systemctl stop apt-daily.timer apt-daily-upgrade.timer apt-daily.service "
            "apt-daily-upgrade.service unattended-upgrades.service")
    result, calls, left, moved = run()
    assert result.returncode == 0, result.stderr
    assert calls == [stop, "apt-get update -q", "apt-get install -y jq ripgrep"], calls
    assert left == ["notes.txt", "ubuntu.sources", "universe.list"], left
    assert moved == ["microsoft-edge.sources", "microsoft-prod.list"], moved
    # Each apt operation is logged with a time when it starts and ends.
    assert re.search(r"(?m)^apt-install: \d\d:\d\d:\d\d apt-get update started$", result.stdout), result.stdout
    assert re.search(r"(?m)^apt-install: \d\d:\d\d:\d\d apt-get install finished$", result.stdout), result.stdout
    # Apt calls see the network settings: the fake apt-get refuses to run without the file.
    assert conf.read_text() == ('Acquire::Retries "5";\nAcquire::http::Timeout "30";\n'
                                'Acquire::https::Timeout "30";\nDPkg::Lock::Timeout "120";\n'), conf.read_text()
    assert conf.stat().st_mode & 0o777 == 0o644, oct(conf.stat().st_mode)

    # Periodic apt units that cannot be stopped leave apt to wait for their locks.
    result, calls, _, _ = run(stop=5)
    assert result.returncode == 0 and calls[1:] == ["apt-get update -q", "apt-get install -y jq ripgrep"], calls
    assert "periodic apt units could not be stopped" in result.stdout, result.stdout

    # A failed update stops before install with apt's status; the third-party source is already off.
    result, calls, left, moved = run(update=100)
    assert result.returncode == 100, (result.returncode, result.stderr)
    assert calls == [stop, "apt-get update -q"], calls
    assert moved == ["microsoft-edge.sources", "microsoft-prod.list"], moved
    assert "apt-get update failed with status 100" in result.stderr, result.stderr

    result, calls, _, _ = run(install=100, args=("-qq", "--no-install-recommends", "jq"))
    assert result.returncode == 100, (result.returncode, result.stderr)
    assert calls == [stop, "apt-get update -q", "apt-get install -y -qq --no-install-recommends jq"], calls

    # A stalled operation ends at its limit, names itself and runs nothing after it. Only the update
    # is repeated, as often as one that leaves indexes incomplete.
    for operation, expected in (("update", [stop] + ["apt-get update -q"] * 3),
                                ("install", [stop, "apt-get update -q", "apt-get install -y jq ripgrep"])):
        started = time.monotonic()
        result, calls, _, _ = run(hang=operation)
        assert time.monotonic() - started < 20, operation
        assert result.returncode == 124 and calls == expected, (result.returncode, calls)
        assert f"apt-get {operation} did not finish within 2s and was stopped; other apt and dpkg processes still running:" in result.stderr, result.stderr
        # The process list shows names and states, never command lines.
        assert "COMMAND" in result.stderr and "jq ripgrep" not in result.stderr, result.stderr
    result, calls, _, _ = run(hang="update", hangs=1)
    assert result.returncode == 0, (result.returncode, result.stderr)
    assert calls == [stop, "apt-get update -q", "apt-get update -q", "apt-get install -y jq ripgrep"], calls
    assert "apt-get update attempt 1 of 3 stalled; repeating it" in result.stderr, result.stderr

    # An update that apt reports as successful can leave archive indexes missing or partial. The
    # helper repeats it until every requested package has a candidate, and explains each miss.
    partial = ("Hit:1 http://mirror.example/ubuntu noble InRelease\n"
               "Err:2 http://mirror.example/ubuntu noble-updates InRelease\n  Connection failed\n"
               "W: Failed to fetch http://mirror.example/ubuntu/dists/noble-updates/InRelease  Connection failed\n"
               "W: Some index files failed to download. They have been ignored, or old ones used instead.")
    result, calls, _, _ = run(ready_after=2, update_output=partial)
    assert result.returncode == 0, (result.returncode, result.stderr)
    assert calls == [stop, "apt-get update -q", "apt-get update -q", "apt-get install -y jq ripgrep"], calls
    assert "after apt-get update attempt 1 of 3 no installation candidate for: jq ripgrep" in result.stderr, result.stderr
    assert "attempt 2" not in result.stderr, result.stderr
    for detail in ("Fetch failures reported by apt-get update:", "W: Failed to fetch http://mirror.example",
                   "Enabled apt sources:", f"{main_list}\n  deb https://***@mirror.example/ubuntu noble main",
                   "  URIs: http://archive.ubuntu.com/ubuntu", f"Package indexes in {package_lists}:",
                   "  12 mirror.example_ubuntu_dists_noble_main_binary-amd64_Packages"):
        assert detail in result.stderr, (detail, result.stderr)
    # Disabled third-party sources and source comments are not listed; credentials never are.
    assert "packages.microsoft.com" not in result.stderr and "index-secret" not in result.stderr + result.stdout
    assert "moved to ubuntu.sources" not in result.stderr and " lock" not in result.stderr, result.stderr

    # Indexes that stay incomplete stop the helper before install, naming only what is missing.
    # Version and release suffixes and install options do not count as package names.
    for kwargs, missing in ((dict(ready_after=99), "jq ripgrep"), (dict(unavailable="ripgrep"), "ripgrep"),
                            (dict(unknown="jq"), "jq")):
        result, calls, _, _ = run(args=("-qq", "--no-install-recommends", "jq=1.7.1-3", "ripgrep/noble"), **kwargs)
        assert result.returncode == 100, (kwargs, result.returncode, result.stderr)
        assert calls == [stop] + ["apt-get update -q"] * 3, (kwargs, calls)
        assert (f"::error title=APT indexes incomplete::After 3 apt-get update attempts no installation candidate "
                f"for: {missing}\n") in result.stdout, (kwargs, result.stdout)
        assert f"after apt-get update attempt 3 of 3 no installation candidate for: {missing}" in result.stderr
        assert "Fetch failures reported by apt-get update:\n(none)\n" in result.stderr, result.stderr

    # The candidate check reads apt-cache's whole output, so a long version table cannot end it
    # with SIGPIPE under pipefail and turn an available package into a missing one.
    for _ in range(3):
        result, calls, _, _ = run(long_policy="1")
        assert result.returncode == 0, (result.returncode, result.stderr)
        assert calls == [stop, "apt-get update -q", "apt-get install -y jq ripgrep"], calls

    # A runner whose image left no binary package source gets the Ubuntu archive back before the
    # update. APT decides what is active: disabled stanzas, comments, source-only entries and the
    # third-party source the helper disables do not count.
    os_release = fixture / "os-release"
    os_release.write_text('NAME="Ubuntu"\nID=ubuntu\nVERSION_CODENAME=noble\n')
    entry = "Types: deb\nURIs: http://archive.ubuntu.com/ubuntu\nSuites: noble\nComponents: main\n"
    empty = dict(main="# Ubuntu sources moved to ubuntu.sources\n", universe="",
                 ubuntu_sources=entry + "Enabled: no\n\n" + entry.replace("Types: deb", "Types: deb-src") + "\n"
                                + entry + "Enabled: false\n\n" + entry + "Enabled: 0\n\n# " + entry.replace("\n", "\n# "))
    restore_env = dict(SUBYARD_CI_OS_RELEASE=str(os_release))
    for architecture, uris, extra in (
            ("amd64", ["http://archive.ubuntu.com/ubuntu/",
                       "http://security.ubuntu.com/ubuntu/ http://archive.ubuntu.com/ubuntu/"], {}),
            ("arm64", ["http://ports.ubuntu.com/ubuntu-ports/"] * 2, {}),
            # Source packages alone cannot be installed.
            ("amd64", ["http://archive.ubuntu.com/ubuntu/",
                       "http://security.ubuntu.com/ubuntu/ http://archive.ubuntu.com/ubuntu/"],
             dict(ubuntu_sources=entry.replace("Types: deb", "Types: deb-src"),
                  universe="deb-src http://archive.ubuntu.com/ubuntu noble universe\n")),
            # A runner without the sources directory gets it created.
            ("amd64", ["http://archive.ubuntu.com/ubuntu/",
                       "http://security.ubuntu.com/ubuntu/ http://archive.ubuntu.com/ubuntu/"], dict(sources_dir=False))):
        result, calls, left, _ = run(**{**empty, **extra}, extra_env=dict(restore_env, SUBYARD_CI_APT_ARCH=architecture))
        assert result.returncode == 0, (architecture, extra, result.stderr)
        assert calls == [stop, "apt-get update -q", "apt-get install -y jq ripgrep"], calls
        assert "subyard-ci-ubuntu.sources" in left, left
        restored = (fixture / "sources/subyard-ci-ubuntu.sources").read_text()
        assert re.findall(r"(?m)^URIs: (.*)$", restored) == uris, restored
        assert re.findall(r"(?m)^Suites: (.*)$", restored) == ["noble noble-updates noble-backports", "noble-security"]
        assert re.findall(r"(?m)^Signed-By: (.*)$", restored) == [str(keyring)] * 2, restored
        assert ("::warning title=APT sources missing::The runner image has no binary package source; "
                "restoring the Ubuntu archive sources") in result.stdout, result.stdout
        assert "bytes " in result.stderr, result.stderr
    # Without an Ubuntu release or its archive keyring it stops before apt runs and says why.
    os_release.write_text("ID=debian\nVERSION_CODENAME=trixie\n")
    result, calls, left, _ = run(**empty, extra_env=restore_env)
    assert result.returncode == 2 and calls == [stop], (result.returncode, calls)
    assert "no binary package source" in result.stderr and "ID=debian" in result.stderr, result.stderr
    assert "subyard-ci-ubuntu.sources" not in left, left
    os_release.write_text('ID=ubuntu\nVERSION_CODENAME=noble\n')
    result, calls, left, _ = run(**empty, extra_env=dict(restore_env, SUBYARD_CI_APT_KEYRING=str(fixture / "missing.gpg")))
    assert result.returncode == 2 and calls == [stop], (result.returncode, calls)
    assert "archive keyring" in result.stderr and "missing.gpg" in result.stderr, result.stderr
    assert "subyard-ci-ubuntu.sources" not in left, left
    # Sources APT cannot read stop the helper with a fixed message, APT's status and the source file
    # names; APT's own output, which can name mirror credentials, is not shown.
    result, calls, left, _ = run(ubuntu_sources="Types: deb\nURIs: https://ci-user:probe-secret@mirror.example/ubuntu\n",
                                 extra_env=restore_env)
    assert result.returncode == 2 and calls == [stop], (result.returncode, calls)
    assert re.search(r"apt cannot read the configured sources \(apt-get exited [1-9][0-9]*\); source files:",
                     result.stderr), result.stderr
    assert "bytes " in result.stderr and "ubuntu.sources" in result.stderr, result.stderr
    assert "probe-secret" not in result.stderr + result.stdout and "mirror.example" not in result.stderr, result.stderr
    assert "index-secret" not in result.stderr + result.stdout and "Malformed" not in result.stderr, result.stderr
    # The probe reads the sources with the update's privileges, so a source only root can read
    # counts. This fixture cannot elevate: unprivileged, APT skips the file, the sources are restored
    # and the unreadable file's size is still reported.
    result, calls, left, _ = run(**empty, unreadable=True, extra_env=restore_env)
    probes = Path(f"{fixture / 'trace'}.elevated").read_text().splitlines()
    assert len(probes) == 1 and probes[0].startswith("elevated apt-get -o Debug::NoLocking=1 ") \
        and probes[0].endswith(" --print-uris update"), probes
    assert result.returncode == 0, result.stderr
    if os.geteuid() != 0:
        assert "subyard-ci-ubuntu.sources" in left, left
        assert f"  48 bytes {fixture / 'sources/private.list'}" in result.stderr, result.stderr
    else:
        assert "subyard-ci-ubuntu.sources" not in left, left
    # Any entry APT reads as active leaves the sources untouched, in whatever spelling.
    for active in (dict(main="deb http://archive.ubuntu.com/ubuntu noble main\n"),
                   dict(universe="deb http://archive.ubuntu.com/ubuntu noble universe\n"),
                   dict(ubuntu_sources=entry.lower()),
                   dict(ubuntu_sources=entry.replace("URIs: ", "URIs:\n ")),
                   dict(ubuntu_sources=entry + "Enabled: yes\n"),
                   dict(ubuntu_sources=entry.replace("http://archive.ubuntu.com/ubuntu",
                                                     "mirror+file:/etc/apt/apt-mirrors.txt"))):
        result, calls, left, _ = run(**{**empty, **active}, extra_env=restore_env)
        assert result.returncode == 0 and "subyard-ci-ubuntu.sources" not in left, (active, result.stderr, left)
        assert "APT sources missing" not in result.stdout, active

    # Invalid retry settings and arguments the name parser cannot read stop before anything runs.
    for env, message in ((dict(SUBYARD_CI_APT_UPDATE_ATTEMPTS="0"), "must be a positive integer, got '0'"),
                         (dict(SUBYARD_CI_APT_UPDATE_ATTEMPTS="two"), "must be a positive integer, got 'two'"),
                         (dict(SUBYARD_CI_APT_UPDATE_ATTEMPTS="1.5"), "must be a positive integer, got '1.5'"),
                         (dict(SUBYARD_CI_APT_RETRY_DELAY="5s"), "whole number of seconds, got '5s'")):
        result, calls, _, moved = run(extra_env=env)
        assert result.returncode == 2 and message in result.stderr, (env, result.returncode, result.stderr)
        assert calls == [] and moved == [], (env, calls, moved)
    for args, message in ((("-o", "APT::Get::Fix-Broken=true", "jq"), "option -o takes a separate value"),
                          (("--target-release", "noble-backports", "jq"), "option --target-release takes"),
                          (("./tool_1.0_amd64.deb",), "not an archive package: ./tool_1.0_amd64.deb"),
                          (("tool.deb",), "not an archive package: tool.deb"),
                          (("-qq",), "usage: dev/ci/apt-install.sh [FLAG-OPTION...] PACKAGE[=VERSION|/RELEASE]...")):
        result, calls, _, moved = run(args=args)
        assert result.returncode == 2 and message in result.stderr, (args, result.returncode, result.stderr)
        assert calls == [] and moved == [], (args, calls, moved)

    # Outside a GitHub-hosted runner it changes nothing and runs no apt command.
    result, calls, left, moved = run(hosted=False)
    assert result.returncode == 2 and "outside a disposable GitHub-hosted runner" in result.stderr, result
    assert calls == [] and moved == [] and len(left) == 5, (calls, left, moved)
    assert not conf.exists()

    result, calls, _, _ = run(args=())
    assert result.returncode == 2 and "usage:" in result.stderr and calls == [], result
    # Execute the real guest bootstrap prefixes with only /etc relocated.
    (tools / "apt-get").write_text("""#!/bin/bash
printf '%s\\n' "$*" >> "$TRACE"
grep -Fxq 'Acquire::Retries "5";' "$RETRY_CONF" || exit 96
test ! -e "$CONF" && test ! -L "$CONF" || exit 97
""")
    (tools / "apt-get").chmod(0o700)
    conf = fixture / "apt.conf.d/99force-ipv4"
    retry_conf = fixture / "apt.conf.d/99subyard-retries"
    trace = fixture / "guest-trace"
    legacy = b'Acquire::ForceIPv4 "true";\n'
    provision = (root / "scripts/04-provision-subyard.sh").read_text()
    yard = provision.split("cat <<'EOS'\n", 1)[1].split("\ngit lfs install", 1)[0]
    base = (root / "scripts/e2e-lab/base.sh").read_text()
    base = base.split("# The runtime executes this file", 1)[0] + "\nbase_update_distro\n"

    def run_guest(script, shell="bash"):
        script = script.replace("/etc/apt/apt.conf.d", str(conf.parent))
        return subprocess.run([shell, "-euc", script], check=True, capture_output=True, text=True,
                              env=dict(os.environ, PATH=f"{tools}:{os.environ['PATH']}",
                                       CONF=str(conf), RETRY_CONF=str(retry_conf), TRACE=str(trace)))

    conf.write_bytes(legacy)
    for script, count in ((yard, 3), (yard, 3), (base, 2)):
        trace.write_text("")
        run_guest(script)
        assert len(trace.read_text().splitlines()) == count
        assert not conf.exists() and not conf.is_symlink(), conf
        assert retry_conf.read_text() == 'Acquire::Retries "5";\n'
        assert retry_conf.stat().st_mode & 0o777 == 0o644, oct(retry_conf.stat().st_mode)
        if script == yard:
            assert trace.read_text().splitlines() == [
                "clean", "update -qq",
                "install -y -qq ca-certificates curl gnupg lsb-release sudo openssh-server git "
                "git-lfs jq ripgrep rsync make build-essential zip unzip python3",
            ]

    docker = provision.split("\ndocker_install() (", 1)[1].split("\n# Groups", 1)[0]
    docker = "docker_install() (" + docker.replace("/tmp/subyard-docker-install", str(fixture / "docker-install"))
    stubs = f". {root}/scripts/lib/download.sh\n" + r"""
subyard_download_https_atomic() {
    [ "$1" = https://get.docker.com ]
    cat > "$2" <<'INSTALLER'
printf "repo %s\n" "$*" >> "$TRACE"
[ -s "$TRACE.fail" ] || exit 0
code="$(head -n 1 "$TRACE.fail")"; sed -i 1d "$TRACE.fail"; exit "$code"
INSTALLER
}
sleep() { printf 'sleep %s\n' "$1" >> "$TRACE"; }
command() {
    if [ "$*" = "-v docker" ]; then
        declare -F docker >/dev/null
    else
        builtin command "$@"
    fi
}
docker_config_changed=0
docker_forwarding_converge() { printf 'existing %s\n' "$1" >> "$TRACE"; }
dpkg-query() {
    test "$#" -eq 3 && test "$1" = -W && test "$2" = '-f=${db:Status-Status}' || return 99
    case "$3" in
        docker-ce-rootless-extras) test -n "$rootless_status" && printf '%s' "$rootless_status" ;;
        docker-model-plugin) test -n "$model_status" && printf '%s' "$model_status" ;;
        *) return 99 ;;
    esac
}
"""
    # Keep normal recommendations (including apparmor and pigz). Exclude only absent
    # optional packages so repairing Docker preserves previously installed packages.
    cases = (
        ("", "", " docker-ce-rootless-extras- docker-model-plugin-"),
        ("config-files", "installed", " docker-ce-rootless-extras-"),
        ("unpacked", "not-installed", " docker-model-plugin-"),
        ("installed", "installed", ""),
    )
    for rootless, model, exclusions in cases:
        trace.write_text("")
        run_guest(stubs + f"rootless_status={rootless}\nmodel_status={model}\n" + docker)
        expected = ("install -y -qq --no-remove docker-ce docker-ce-cli "
                    "containerd.io docker-compose-plugin docker-buildx-plugin" + exclusions)
        assert trace.read_text().splitlines() == ["repo --setup-repo", expected], trace.read_text()
    # The installer's single key download is retried on transport failures only.
    fail = Path(f"{trace}.fail")
    for failures, status, attempts in (("35 56", 0, 3), ("35 35 35 35", 35, 4), ("100", 100, 1), ("124", 124, 1)):
        trace.write_text("")
        fail.write_text(failures.replace(" ", "\n") + "\n")
        result = subprocess.run(["bash", "-euc", stubs + "rootless_status=installed\nmodel_status=installed\n" + docker],
                                capture_output=True, text=True,
                                env=dict(os.environ, PATH=f"{tools}:{os.environ['PATH']}",
                                         CONF=str(conf), RETRY_CONF=str(retry_conf), TRACE=str(trace)))
        lines = trace.read_text().splitlines()
        assert result.returncode == status, (failures, result.returncode, result.stderr)
        assert lines.count("repo --setup-repo") == attempts, (failures, lines)
        assert [line for line in lines if line.startswith("sleep ")] == [f"sleep {2 ** n}" for n in range(attempts - 1)]
        assert any(line.startswith("install ") for line in lines) == (status == 0), (failures, lines)
    fail.unlink()
    trace.write_text("")
    run_guest(stubs + "docker() { :; }\n" + docker)
    assert trace.read_text().splitlines() == ["existing 0"]

    refresh = (root / "scripts/refresh-installed-guest-runtime.sh").read_text()
    refresh = refresh.split("refresh_facts begin\n", 1)[1].split("-- sh -eu -c '\n", 1)[1].split("\n'\n", 1)[0]
    for snippet, shell in ((yard.split("# Apt retries", 1)[0], "bash"), (refresh, "sh")):
        conf.write_bytes(legacy)
        run_guest(snippet, shell)
        run_guest(snippet, shell)
        assert not conf.exists()
        for foreign in (b'Acquire::ForceIPv4 "false";\n', legacy + b"\n", legacy.rstrip(b"\n")):
            conf.write_bytes(foreign)
            run_guest(snippet, shell)
            assert conf.read_bytes() == foreign
        conf.unlink()
        target = fixture / "operator-apt.conf"
        target.write_bytes(legacy)
        conf.symlink_to(target)
        run_guest(snippet, shell)
        assert conf.is_symlink() and conf.readlink() == target and target.read_bytes() == legacy
        conf.unlink()
print("ok: runner, yard and base-image apt policy enables bounded retries before package operations")

# Run the exact guest probe with systemd-resolved-style fixtures and loopback mirrors.
source = (root / "internal/adapters/testvmsruntime/images.go").read_text()
probe = source.split("func (rt *Runtime) builderAPTNetworkEvidence", 1)[1]
probe = probe.split("const script = `", 1)[1].split("`", 1)[0]
requests = []
release = Event()


class Mirror(BaseHTTPRequestHandler):
    def do_HEAD(self):
        requests.append(self.path)
        if self.path == "/slow":
            release.wait(5)
        else:
            self.send_response(503)
            self.end_headers()

    def log_message(self, *_):
        pass


with tempfile.TemporaryDirectory(prefix="subyard-apt-probe-") as directory, \
        ThreadingHTTPServer(("127.0.0.1", 0), Mirror) as mirror, \
        ThreadingHTTPServer(("127.0.0.1", 0), Mirror) as stalled:
    fixture = Path(directory)
    stub = fixture / "stub-resolv.conf"
    stub.write_text("# Managed by systemd-resolved for local clients.\n" * 22 +
                    "nameserver 127.0.0.53\noptions edns0 trust-ad\n")
    upstream = fixture / "upstream-resolv.conf"
    upstream.write_text("# Upstream DNS servers.\nnameserver 192.0.2.53\nnameserver 2001:db8::53\n")
    probe = probe.replace('"/etc/resolv.conf"', repr(str(stub)))
    probe = probe.replace('"/run/systemd/resolve/resolv.conf"', repr(str(upstream)))
    (fixture / "ip").write_text('#!/bin/sh\nprintf "default %s fixture route\\n" "$1"\n')
    (fixture / "apt-get").write_text(
        '#!/bin/sh\n[ "$*" = "--print-uris update" ] || exit 99\nprintf "%s\\n" "$APT_MIRRORS"\n')
    for tool in ("ip", "apt-get"):
        (fixture / tool).chmod(0o700)
    invalid = "x" * 64 + ".example"
    urls = (f"http://127.0.0.1:{mirror.server_port}/InRelease",
            f"http://127.0.0.1:{mirror.server_port}/Packages",
            f"http://127.0.0.1:{stalled.server_port}/slow",
            f"http://{invalid}/index")
    peers = [Thread(target=server.serve_forever) for server in (mirror, stalled)]
    for peer in peers:
        peer.start()
    try:
        result = subprocess.run(
            ["timeout", "--kill-after=1", "7", sys.executable, "-u", "-c", probe],
            env=dict(os.environ, PATH=f"{fixture}:{os.environ['PATH']}",
                     APT_MIRRORS="\n".join(f"'{url}' index 0" for url in urls)),
            capture_output=True, text=True, timeout=9, check=True)
    finally:
        release.set()
        for server in (mirror, stalled):
            server.shutdown()
        for peer in peers:
            peer.join()
    assert sorted(requests) == ["/InRelease", "/slow"], requests
    expected = ("Default routes (IPv4): default -4 fixture route",
                "Default routes (IPv6): default -6 fixture route", "nameserver 127.0.0.53",
                "nameserver 192.0.2.53", "nameserver 2001:db8::53", "Configured APT mirrors: 3",
                f"http://127.0.0.1:{mirror.server_port} resolved: 127.0.0.1",
                f"http://127.0.0.1:{mirror.server_port} HTTP probe: 503",
                f"http://127.0.0.1:{stalled.server_port} HTTP probe: TimeoutError")
    for detail in expected:
        assert detail in result.stdout.splitlines(), (detail, result.stdout)
    assert any(line.startswith(f"http://{invalid}:80 HTTP probe: Unicode")
               for line in result.stdout.splitlines()), result.stdout
print("ok: builder network probe reads late stub and upstream resolvers and bounds a stalled mirror")
PY
