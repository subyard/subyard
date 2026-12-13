#!/usr/bin/env bash
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
[ "${SUBYARD_TEST_PROCESS_OWNER:-}" = "$PPID" ] \
  || exec python3 "$ROOT/dev/test-processes.py" bash "$0" "$@"
PYTHONDONTWRITEBYTECODE=1 python3 -B - "$ROOT" <<'PY'
import copy
import importlib.util
from functools import partial
import hashlib
import io
import json
import os
from pathlib import Path
import re
import shlex
import shutil
import subprocess
import sys
import tarfile
import tempfile
import threading
import time
import unittest
from contextlib import redirect_stderr, redirect_stdout
from unittest.mock import patch

root = Path(sys.argv[1])

# A fixture lane controller: one clean lease recorded with the collector's lane ID, as the real
# client prints it, then a successful cleanup/release end.
LANE_RECORD = r"""slot="$(printf 'slot-%03d' "${@: -1}")"
record() { printf 'E2E_LEASE lane=%s run=0123abcd slot=%s event=%s\n' "$SUBYARD_E2E_LANE" "$slot" "$*"; }
"""
LANE_CONTROLLER = "#!/bin/bash\n" + LANE_RECORD + r"""record request
printf 'E2E lease: yard=sample project=p run=0123abcd purpose=t slot=%s type=subyard-pair vms=2 base=%064d\n' "$slot" 0
record grant type=subyard-pair vms=2 base=$(printf %064d 0)
record release exit_code=0
printf 'E2E_PHASE phase=cleanup/release state=end duration_seconds=1 exit_code=0\n'
"""
CLEAN_LANE = ["bash", "-c", LANE_CONTROLLER, "lane"]
FIXTURE_LANE = "0123456789abcdef" * 2
LANE_HEADER = f"E2E_LANE id={FIXTURE_LANE}\n"
GRANT = "grant type=subyard-pair vms=1 base=" + "a" * 64


def lease_record(event, slot=2, run="0123abcd", lane=FIXTURE_LANE):
    return f"E2E_LEASE lane={lane} run={run} slot=slot-{slot:03d} event={event}\n"


def clean_lease(slot=2, vms=1, staged=(1,), run="0123abcd", base="a" * 64, lane=FIXTURE_LANE):
    """A lane's own complete lease: request, typed grant, staged VMs cleaned, release."""
    record = partial(lease_record, slot=slot, run=run, lane=lane)
    return (record("request") + record(f"grant type=subyard-pair vms={vms} base={base}") + "".join(record(f"work vm={vm}") for vm in staged)
            + "".join(record(f"cleaned vm={vm} exit_code=0") for vm in staged) + record("release exit_code=0"))

def published_baseline_refusals(source, catalog, previous=None):
    errors, pins, unique = [], {}, {"anchor": [], "hop": []}
    path = source / "dev/e2e/published-upgrade-baselines.tsv"
    for index, line in enumerate(path.read_text().splitlines(), 1):
        fields = line.split("\t")
        if len(fields) != 4 or not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+", fields[0]):
            errors.append(f"baseline row {index}: expected version, two pins and role")
            continue
        version, installer, archive, role = fields
        if tuple(map(int, version.split("."))) < (0, 28, 0):
            errors.append(f"baseline {version}: below the minimum test release 0.28.0")
        if version in pins:
            errors.append(f"baseline {version}: duplicate version")
        if not all(re.fullmatch(r"[0-9a-f]{64}", pin) for pin in (installer, archive)):
            errors.append(f"baseline {version}: invalid immutable asset pins")
        if role not in ("anchor", "hop", "direct", "refusal", "pin"):
            errors.append(f"baseline {version}: unknown role {role}")
        pins[version] = role
        if role in unique:
            unique[role].append(version)
    anchors, hops = unique["anchor"], unique["hop"]
    for role, versions in unique.items():
        if len(versions) != 1:
            errors.append(f"expected exactly one {role} row")
    constants = {}
    try:
        *prior, current = upgrade_verifier.update_boundaries(source)
    except ValueError as error:
        errors.append(str(error))
        prior = []
    else:
        for role, name, value in zip(("anchor", "hop"), ("UpdateAnchorVersion", "UpdateHopVersion"), current):
            constants[role] = value
            for version in unique[role]:
                if version != value:
                    errors.append(f"{role} {version}: differs from {name} {value}")
    # Retired boundaries stay pinned so every hop a refusal chain names keeps its immutable assets.
    for boundary in prior:
        for role, version in zip(("anchor", "hop"), boundary):
            if pins.get(version) not in ("refusal", "pin"):
                errors.append(f"prior {role} {version}: expected a refusal or pin baseline, has role {pins.get(version)}")
    key = lambda version: tuple(map(int, version.split(".")))
    if "anchor" in constants and "hop" in constants and key(constants["hop"]) < key(constants["anchor"]):
        errors.append(f"hop {constants['hop']}: below anchor {constants['anchor']}")
    if "anchor" in constants:
        for version, role in pins.items():
            if role == "refusal" and not (0, 11, 0) <= key(version) < key(constants["anchor"]):
                errors.append(f"refusal {version}: outside the supported refusal window")
    for entry in catalog["checks"]:
        command = entry["command"]
        if command[1] != "dev/e2e/published-upgrade.sh":
            continue
        version, mode = command[2:4]
        if version in unique:
            if len(unique[version]) != 1:
                errors.append(f"{entry['id']}: {version} baseline is unavailable")
            role = version
        else:
            role = pins.get(version)
        allowed = ("refusal",) if mode == "refusal" else ("anchor", "hop", "direct")
        if role not in allowed:
            errors.append(f"{entry['id']}: {mode} source {version} has role {role}")
    if previous is not None and pins.get(previous) not in ("anchor", "hop"):
        if pins.get(previous) != "direct":
            errors.append(f"previous release {previous}: expected direct baseline")
        if not any(entry["command"] == ["bash", "dev/e2e/published-upgrade.sh", previous, "all"]
                   for entry in catalog["checks"]):
            errors.append(f"previous release {previous}: missing catalog check with all agents")
    return errors

sys.argv = [sys.argv[0]]
spec = importlib.util.spec_from_file_location("acceptance", root / "dev/release-acceptance.py")
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)
verifier_spec = importlib.util.spec_from_file_location("upgrade_verifier", root / "dev/verify-release-upgrades.py")
upgrade_verifier = importlib.util.module_from_spec(verifier_spec)
sys.modules[verifier_spec.name] = upgrade_verifier
verifier_spec.loader.exec_module(upgrade_verifier)


def fixture_checkout(directory, optional_vms=False):
    checkout = directory / "checkout"
    for name in ("dev/agent-e2e.sh", "config/profiles/test-vms-client/skills/subyard-test-vms/client.sh", "dev/e2e/p0-acceptance.sh", "scripts/lib/runtime.sh", "tests/helpers/source-files.sh"):
        target = checkout / name
        target.parent.mkdir(parents=True, exist_ok=True)
        shutil.copy2(root / name, target)
    (checkout / ".gitignore").write_text("/.build/\n/private/\n/.subyard-acceptance/\n")
    (checkout / "Makefile").write_text("verify:\n\ttrue\n")
    inventory = checkout / "dev/test-profiles.sh"
    # Like the shipped inventory, name profile test paths only through a pattern.
    inventory.write_text("#!/bin/bash\nfor profile in sample peer; do printf 'runner\\t%s\\tconfig/profiles/%s/tests/e2e/acceptance.sh\\n' \"$profile\" \"$profile\"; done\n")
    for profile in ("sample", "peer"):
        runner = checkout / f"config/profiles/{profile}/tests/e2e/acceptance.sh"
        runner.parent.mkdir(parents=True)
        runner.write_text(LANE_CONTROLLER)
    (checkout / "config/profiles/sample/tests/e2e/acceptance-lanes.json").write_text(json.dumps({
        "schema_version": 1, "lanes": [{"id": name, "arguments": ["--lane", name]} for name in ("one", "two")]}))
    (checkout / "dev/package-engine.sh").write_text('''#!/usr/bin/env bash
set -euo pipefail
printf 'packaged candidate\\n' > "$2/subyard-$4-linux-ARCH.tar.gz"
printf 'packaged engine\\n' > "$2/yard-$4-linux-ARCH"
python3 - "$2" "$4" <<'PY_PROVENANCE'
import hashlib, json, os, sys
from pathlib import Path
directory, version = Path(sys.argv[1]), sys.argv[2]
for filename in (f"yard-{version}-linux-ARCH", f"subyard-{version}-linux-ARCH.tar.gz"):
    sha = hashlib.sha256((directory / filename).read_bytes()).hexdigest()
    (directory / (filename + ".sha256")).write_text(sha + "  " + filename + "\\n")
    (directory / (filename + ".manifest.json")).write_text(json.dumps({"schemaVersion": 1, "version": version}) + "\\n")
    provenance = {"schemaVersion": 1, "artifact": filename, "sha256": sha, "version": version,
        "sourceRepository": "github.com/Dmitry-Borodin/Subyard", "canonicalRepository": "github.com/Subyard/Subyard",
        "sourceRevision": "unknown", "generatedAt": os.environ.get("SUBYARD_FIXTURE_GENERATED_AT", "2026-01-01T00:00:00Z")}
    provenance.update(json.loads(os.environ.get("SUBYARD_FIXTURE_PROVENANCE_OVERRIDES", "{}")))
    (directory / (filename + ".provenance.json")).write_text(json.dumps(provenance) + "\\n")
(directory / "subyard-install.sh").write_text("fixture installer\\n")
PY_PROVENANCE
'''.replace("ARCH", {"x86_64": "amd64", "aarch64": "arm64"}[m.platform.machine()]))
    if optional_vms:
        shutil.copy2(root / "dev/release-acceptance.py", checkout / "dev/release-acceptance.py")
        shutil.copy2(root / "dev/test_declarations.py", checkout / "dev/test_declarations.py")
    return checkout


def prepare_fixture(checkout, output):
    check_output = m.subprocess.check_output
    def tools(command, **kwargs):
        return "go version fixture" if command == ["go", "version"] else check_output(command, **kwargs)
    with patch.object(m, "ROOT", checkout), patch.object(m.subprocess, "check_output", side_effect=tools):
        m.prepare(output, "test")
    return m.load_bound(output)


class TestAcceptance(unittest.TestCase):
    def setUp(self):
        self.enterContext(patch.object(m, "broker_slots", return_value={1: "available", 2: "available"}))

    def test_every_grant_must_meet_the_check_minimum(self):
        grants = {}
        for kind, tier in m.GRANT_TIERS.items():
            grants[tier] = m.grant_environments([(kind, 1, "b" * 64, "ubuntu-24.04", "arm64")])[0]
        for tier in m.TIERS:
            for actual in m.TIERS:
                with self.subTest(tier=tier, actual=actual):
                    self.assertEqual(m.placement_issue("profile:sample", [grants["vm"], grants[actual]], tier) is None,
                                     m.TIERS.index(actual) >= m.TIERS.index(tier))
        legacy = m.grant_environments([("subyard-pair", 1, "b" * 64)])[0]
        self.assertTrue(m.valid_environment(legacy))
        self.assertIsNotNone(m.placement_issue("vm:fixture", [legacy], "vm"))
        for changes in ({"type": "invented"}, {"arch": "unknown"}, {"tier": "runner"}, {"image": "ubuntu-99"}):
            self.assertFalse(m.valid_environment(grants["vm"] | changes))
        self.assertFalse(m.valid_environment(grants["runner"] | {"vm_count": 2}))
        self.assertFalse(m.valid_environment(grants["runner"] | {"image": "debian-13"}))

    def test_shellcheck_command_preserves_historical_receipts(self):
        self.assertEqual(m.commands(root, "test", {})["shellcheck"], ["bash", "dev/shellcheck.sh"])
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            self.assertEqual(m.commands(Path(temporary), "test", {})["shellcheck"], [
                "bash", "-c", 'mapfile -t files < <(find scripts dev config/profiles config/agents tests -type f -name "*.sh" -print | sort); shellcheck -x -S warning bin/yard completions/yard.bash "${files[@]}"',
            ])

    def test_hosted_acceptance_installs_collector_tools_before_verification(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            tools = directory / "bin"
            tools.mkdir()
            script = (root / "dev/ci/periodic-e2e.sh").read_text()
            # Replace only the opaque VM boundary; execute the real dispatch and
            # package helper with unavailable tools until the mocked install.
            script, count = re.subn(r"(?ms)^check_probes\(\) \{.*?^\}",
                'check_probes() { printf "probes %s cpu=%s\\\\n" "${SUBYARD_E2E_TIER:-vm}" "${SUBYARD_E2E_POOL_CPU:-}" >> "$TRACE"; }', script, count=1)
            self.assertEqual(count, 1)
            runner = directory / "runner.sh"
            runner.write_text(script)
            # The runner calls the shared apt helper beside it; no fixture source needs disabling.
            shutil.copy2(root / "dev/ci/apt-install.sh", directory / "apt-install.sh")
            (directory / "sources").mkdir()
            (directory / "apt.conf.d").mkdir()
            # The helper runs every privileged command through timeout; apt runs non-interactively.
            (tools / "sudo").write_text('''#!/bin/bash
[ "$1" = -n ] || exit 99
if [ "$2" = install ]; then shift; exec "$@"; fi
# The source probe finds the runner's binary package index.
if [ "$2" = apt-get ] && [ "${*: -2}" = "--print-uris update" ]; then
  printf "'http://archive.example/ubuntu/dists/noble/main/binary-amd64/Packages.xz' archive.example_ubuntu_dists_noble_main_binary-amd64_Packages 0 \\\\n"
  exit 0
fi
[ "$2" = timeout ] || exit 99
shift 2
[ "${1#--kill-after=}" = "$1" ] || shift
shift
[ "$1" = systemctl ] && exit 0
[ "$1 $2" = "env DEBIAN_FRONTEND=noninteractive" ] && shift 2
[ "$1" = apt-get ] || exit 99
shift
printf '%s\\n' "$1" >> "$TRACE"
if [ "$1" = update ]; then exit "$UPDATE_EXIT"; fi
[ "$1" = install ] || exit 99
case " $* " in *' jq '*) ;; *) exit 98;; esac
case " $* " in *' ripgrep '*) ;; *) exit 98;; esac
[ "$INSTALL_EXIT" = 0 ] || exit "$INSTALL_EXIT"
touch "$READY"
''')
            # Every requested package has a candidate after the update.
            (tools / "apt-cache").write_text('''#!/bin/bash
[ "$1" = policy ] || exit 99
printf '%s:\\n  Candidate: 1.0-1\\n' "$3"
''')
            (tools / "python3").write_text('''#!/bin/bash
[ -f "$READY" ] || exit 127
if [ "$1" = -B ] && [ "$3" = hosted-tier ] && [ "$5" = --with-cpu ]; then printf '%s\\n' "$HOSTED_TIER"; exit 0; fi
[ "$1" = -B ] && [ "$3" = prepare ] && [ "$4" = --prepared ] || exit 97
printf 'collector\\n' >> "$TRACE"
exit "$COLLECTOR_EXIT"
''')
            for tool in tools.iterdir():
                tool.chmod(0o700)
            # A CI_HOSTED_RUNNER check runs its probes on this runner at the runner tier.
            for update, install, collector, expected, trace, hosted in (
                (0, 0, 0, 0, ["update", "install", "collector", "probes vm cpu=5"], "vm 5"),
                (0, 0, 0, 0, ["update", "install", "collector", "probes runner cpu="], "runner"),
                (23, 0, 0, 23, ["update"], "vm"),
                (0, 24, 0, 24, ["update", "install"], "vm"),
                (0, 0, 25, 25, ["update", "install", "collector"], "vm"),
            ):
                with self.subTest(update=update, install=install, collector=collector, hosted=hosted):
                    ready, log = directory / "ready", directory / "trace"
                    ready.unlink(missing_ok=True)
                    log.unlink(missing_ok=True)
                    env = dict(os.environ, PATH=str(tools) + ":" + os.environ["PATH"],
                        GITHUB_ACTIONS="true", RUNNER_ENVIRONMENT="github-hosted", READY=str(ready), TRACE=str(log),
                        RUNNER_TEMP=str(directory), HOSTED_TIER=hosted, UPDATE_EXIT=str(update), INSTALL_EXIT=str(install), COLLECTOR_EXIT=str(collector),
                        SUBYARD_CI_APT_SOURCES=str(directory / "sources"),
                        SUBYARD_CI_APT_CONF=str(directory / "apt.conf.d"))
                    result = subprocess.run(["bash", str(runner), "acceptance", "fixture", "prepared", "output", "test"],
                        cwd=directory, env=env, capture_output=True, text=True)
                    self.assertEqual(result.returncode, expected, result.stderr)
                    self.assertEqual(log.read_text().splitlines(), trace)

    def test_hosted_probe_preserves_failure_exit_and_captures_log(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            script = (root / "dev/ci/periodic-e2e.sh").read_text().split("\nrequire_runner\n")[0]
            script += '\ninstall -d -m 0700 "$LOGS"\n: > "$RESULTS"\n'
            script += "probe fixture bash -c 'echo fixture failure; exit 23'\nwrite_summary fixture\n"
            # Exact Incus builds come from dpkg on the runner and inside the test yard.
            tools = directory / "bin"
            tools.mkdir()
            (tools / "dpkg-query").write_text("#!/bin/sh\nprintf 'ii  incus=1:6.0.7-%s\\nun  incus-extra=\\n' \"${BUILD:-host}\"\n")
            (tools / "sudo").write_text('#!/bin/sh\n[ "$1 $2 $3 $4 $5 $6" = "-n /usr/bin/incus exec yard-test-yard --project subyard-test-yard" ] || exit 9\n'
                                        'shift 7\nexec env BUILD=yard "$@"\n')
            for tool in tools.iterdir():
                tool.chmod(0o700)
            env = {**os.environ, "PATH": f"{tools}:{os.environ['PATH']}", "RUNNER_TEMP": str(directory),
                   "GITHUB_STEP_SUMMARY": str(directory / "summary")}
            result = subprocess.run(["bash", "-c", script], cwd=directory, env=env, text=True, capture_output=True)
            self.assertEqual(result.returncode, 1, result.stderr)
            self.assertIn("fail(23)", (directory / "hosted-logs/results.tsv").read_text())
            self.assertIn("fixture failure", (directory / "hosted-logs/fixture.log").read_text())
            summary = (directory / "summary").read_text()
            self.assertIn("Incus on the runner: incus=1:6.0.7-host\nIncus in the test yard: incus=1:6.0.7-yard\n", summary)
            # The builds recorded after pool installation win over a later live read.
            (directory / "hosted-logs/incus-builds.log").write_text("recorded builds\n")
            result = subprocess.run(["bash", "-c", script], cwd=directory, env=env, text=True, capture_output=True)
            self.assertEqual(result.returncode, 1, result.stderr)
            self.assertTrue((directory / "summary").read_text().endswith("\nrecorded builds\n"))

    def test_hosted_diagnostics_subcommand_reads_both_routes_without_a_candidate_bundle(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            workspace = directory / "workspace"
            (workspace / "dev").mkdir(parents=True)
            agent = workspace / "dev/agent-e2e.sh"
            agent.write_text('#!/bin/sh\nprintf "%s\\n" "$*" >> "$TRACE"\nprintf \'{"events":"fixture"}\\n\'\n')
            agent.chmod(0o700)
            script = (root / "dev/ci/periodic-e2e.sh").read_text()
            self.assertEqual(script.count("WORKSPACE=/srv/workspaces/Subyard/src"), 1)
            runner = directory / "runner.sh"
            runner.write_text(script.replace("WORKSPACE=/srv/workspaces/Subyard/src", "WORKSPACE=" + str(workspace)))
            env = {**os.environ, "RUNNER_TEMP": str(directory), "HOME": str(directory / "home"),
                   "TRACE": str(directory / "calls"), "GITHUB_ACTIONS": "true", "RUNNER_ENVIRONMENT": "github-hosted"}
            result = subprocess.run(["bash", str(runner), "diagnostics"], env=env, text=True, capture_output=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            # The two routes are read at once, in either order.
            self.assertEqual(sorted((directory / "calls").read_text().splitlines()), [
                "--logs --slot 1 -n 200 --json", "--yard test-yard --logs --slot 1 -n 200 --json"])
            for route in ("service", "yard"):
                self.assertEqual(json.loads((directory / f"hosted-logs/{route}-events.json").read_text()),
                                 {"events": "fixture"})
            env["GITHUB_ACTIONS"] = "false"
            refused = subprocess.run(["bash", str(runner), "diagnostics"], env=env, text=True, capture_output=True)
            self.assertEqual(refused.returncode, 2)
            self.assertEqual(len((directory / "calls").read_text().splitlines()), 2)

    def test_early_collector_failure_identifies_command_and_exit_without_output(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            tool = directory / "rg"
            tool.write_text("#!/bin/sh\nprintf 'fixture-secret-output\\n' >&2\nexit 47\n")
            tool.chmod(0o700)
            env = dict(os.environ, PATH=str(directory) + ":" + os.environ["PATH"], FIXTURE_SECRET="fixture-secret-env")
            result = subprocess.run([sys.executable, "-B", str(root / "dev/release-acceptance.py"),
                "prepare", "--output", str(directory / "candidate"), "--version", "test"],
                cwd=directory, env=env, capture_output=True, text=True)
            self.assertEqual(result.returncode, 2, result.stderr)
            self.assertIn('command=["bash", "tests/helpers/source-files.sh", ".", "--include-client-aliases"]', result.stderr)
            self.assertIn("exit_code=47", result.stderr)
            self.assertNotIn("fixture-secret", result.stderr)

    def test_subprocess_failure_redacts_arbitrary_argv_and_shell_programs(self):
        for command in (["bash", "-c", "fixture-secret-script"],
                        ["env", "TOKEN=fixture-secret-env", "bash"], "fixture-secret-command"):
            with self.subTest(command=command):
                error = subprocess.CalledProcessError(19, command, output="fixture-secret-output", stderr="fixture-secret-stderr")
                message = m.subprocess_failure_message(error)
                self.assertIn("exit_code=19", message)
                self.assertNotIn("fixture-secret", message)

    def test_release_check_gets_eof_and_preserves_operator_input(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            output = Path(temporary)
            reader, writer = os.pipe()
            saved = os.dup(0)
            try:
                os.write(writer, b"retained operator input\n")
                os.dup2(reader, 0)
                child = [sys.executable, "-c", "import os,sys; sys.exit(0 if os.read(0, 1) == b'' else 37)"]
                with redirect_stdout(io.StringIO()), redirect_stderr(io.StringIO()):
                    result = m.execute("stdin", child, output, output, m.clean_environment())
                self.assertEqual(result["exit_code"], 0, result)
                self.assertEqual(os.read(reader, 128), b"retained operator input\n")
            finally:
                os.dup2(saved, 0)
                for descriptor in (saved, reader, writer):
                    os.close(descriptor)

    def test_release_smoke_is_required_even_without_optional_vm_selection(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            checkout = fixture_checkout(directory, optional_vms=True)
            output = directory / "candidate"
            _, receipt = prepare_fixture(checkout, output)
            self.assertEqual(receipt["checks"]["p0-release-smoke"], {"status": "pending"})
            self.assertFalse(m.optional_vm_not_run("p0-release-smoke", m.OPTIONAL_VM_NOT_RUN))
            with redirect_stdout(io.StringIO()), redirect_stderr(io.StringIO()):
                report = m.preflight(output, slots=[1])
                with self.assertRaisesRegex(ValueError, "p0-release-smoke.*required"):
                    m.preflight(output, exclude=["p0-release-smoke"])
                with patch.object(m, "execution_environment", return_value=receipt["environment"]), self.assertRaisesRegex(ValueError, "p0-release-smoke.*required"):
                    m.run_checks(output, [], [], False, exclude=["p0-release-smoke"])
            smoke = next(item for item in report["checks"] if item["id"] == "p0-release-smoke")
            self.assertTrue(smoke["required"])
            receipt["checks"]["p0-release-smoke"] = m.OPTIONAL_VM_NOT_RUN.copy()
            m.save(output, receipt)
            with self.assertRaises(ValueError):
                m.load_bound(output)

    def test_owning_preflight_reuses_only_validated_local_receipt(self):
        with tempfile.TemporaryDirectory(dir='/tmp') as temporary:
            directory = Path(temporary)
            checkout = fixture_checkout(directory)
            for name in ('dev/release-acceptance.py', 'dev/test_declarations.py', 'config/profiles/github/tests/run.sh'):
                target = checkout/name
                target.parent.mkdir(parents=True, exist_ok=True)
                shutil.copy2(root/name, target)
            output = directory/'accepted'
            source, receipt = prepare_fixture(checkout, output)
            receipt['checks']['verify'] = m.execute('verify', ['make','verify'], source, output, m.clean_environment())
            receipt['checks']['verify']['execution_environment'] = receipt['environment']
            m.save(output, receipt)
            tools = directory/'tools'
            tools.mkdir()
            go = tools/'go'
            go.write_text('#!/bin/sh\n[ "$*" = version ] || exit 99\nprintf "go version fixture\\n"\n')
            go.chmod(0o700)
            env = dict(os.environ, PATH=str(tools)+':'+os.environ['PATH'], SUBYARD_E2E_LOCAL_EVIDENCE=str(output))
            runner = source/'config/profiles/github/tests/run.sh'
            result = subprocess.run(['bash',str(runner),'--preflight'], env=env, capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn('reuse validated make verify PASS', result.stdout)
            receipt['checks']['verify']['command'] = ['true']
            m.save(output, receipt)
            result = subprocess.run(['bash',str(runner),'--preflight'], env=env, capture_output=True, text=True)
            self.assertNotEqual(result.returncode, 0)

    def test_owning_preflights_reuse_only_bound_ci_prepared_verify(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            checkout = fixture_checkout(directory)
            runners = [f"config/profiles/{profile}/tests/run.sh" for profile in ("github", "test-vms")]
            for name in ["dev/release-acceptance.py", "dev/test_declarations.py", ".github/workflows/release.yml", *runners]:
                target = checkout / name
                target.parent.mkdir(parents=True, exist_ok=True)
                shutil.copy2(root / name, target)
            prepared = directory / "prepared"
            local_source, local_receipt = prepare_fixture(checkout, prepared)
            m.bundle(checkout, prepared / "source.tar.gz")
            shutil.copytree(local_source / ".subyard-acceptance/release", prepared / "assets")
            identity = {key: local_receipt[key] for key in ("version", "source_fingerprint", "release_files")}
            identity.update(candidate_id="own-candidate", source_archive_sha256=m.digest(prepared / "source.tar.gz"))
            (prepared / "identity.json").write_text(json.dumps(identity))
            output = directory / "accepted"
            with patch.object(m, "ROOT", checkout), patch.object(m, "execution_environment", return_value=local_receipt["environment"]):
                m.prepare(output, "test", prepared)
            source, receipt = m.load_bound(output)
            # CI evidence does not depend on the local runner's Go/toolchain identity.
            receipt["checks"]["verify"]["execution_environment"] = {"go": "CI toolchain"}
            env = dict(os.environ, SUBYARD_E2E_LOCAL_EVIDENCE=str(output))
            for candidate_id, status in ((identity["candidate_id"], "passed"), ("foreign-candidate", "passed"),
                                         (identity["candidate_id"], "failed")):
                receipt["checks"]["verify"].update(command=m.ci_prepared_result("verify", candidate_id), status=status)
                m.save(output, receipt)
                for name in runners:
                    with self.subTest(runner=name, candidate_id=candidate_id, status=status):
                        result = subprocess.run(["bash", str(source / name), "--preflight"],
                                                env=env, capture_output=True, text=True)
                        self.assertEqual(result.returncode == 0, candidate_id == identity["candidate_id"] and status == "passed",
                                         result.stdout + result.stderr)
                        if result.returncode == 0:
                            self.assertIn("reuse validated make verify PASS", result.stdout)

    def test_fast_default_keeps_vm_inventory_honest_and_source_bound(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            checkout = fixture_checkout(directory, optional_vms=True)
            output = directory / "candidate"
            source, receipt = prepare_fixture(checkout, output)
            live = [name for name in receipt["checks"] if m.is_live(name) and name != "p0-release-smoke"]
            self.assertTrue(live)
            self.assertTrue(all(receipt["checks"][name] == m.OPTIONAL_VM_NOT_RUN for name in live))
            frozen = (output / "receipt.json").read_bytes()
            with redirect_stdout(io.StringIO()), redirect_stderr(io.StringIO()):
                report = m.preflight(output, slots=[1])
                requested = m.preflight(output, slots=[1], with_vms=True)
            self.assertEqual((output / "receipt.json").read_bytes(), frozen)
            self.assertTrue(all(not item["selected"] and not item["required"] for item in report["checks"] if item["physical"] and item["id"] != "p0-release-smoke"))
            self.assertTrue(all(item["selected"] and item["required"] for item in requested["checks"] if item["physical"]))
            self.assertEqual(report["capacity_summary"]["planning"], "not-required")
            calls, execute = [], m.execute
            def local(name, command, root, output, env, slot=None):
                self.assertFalse(m.is_live(name), "slots alone dispatched a VM")
                calls.append(name)
                result = execute(name, ["true"], root, output, env)
                result["command"] = m.command_identity(command, root)
                return result
            with patch.object(m, "execution_environment", return_value=receipt["environment"]), patch.object(m, "execute", side_effect=local):
                self.assertEqual(m.run_checks(output, [1], [], False), 1)
                self.assertEqual(m.run_checks(output, [1], [], False, exclude=live), 1)
                self.assertEqual(m.run_checks(output, [], ["verify"], False), 1)
            self.assertEqual(calls, ["verify", "shellcheck", "local-adapters", "compatibility"])
            _, receipt = m.load_bound(output)
            self.assertEqual(receipt["result"], "incomplete")
            self.assertTrue(all(receipt["checks"][name] == m.OPTIONAL_VM_NOT_RUN for name in live))
            self.assertEqual(set(receipt["profile_results"].values()), {"not-run"})
            for name, broken in ((live[0], {**m.OPTIONAL_VM_NOT_RUN, "log_sha256": "a" * 64}),
                                 ("verify", m.OPTIONAL_VM_NOT_RUN.copy())):
                original = receipt["checks"][name]
                receipt["checks"][name] = broken
                m.save(output, receipt)
                with self.assertRaisesRegex(ValueError, "optional VM"):
                    m.load_bound(output)
                receipt["checks"][name] = original
            m.save(output, receipt)
            # Historical source cannot gain the new policy by editing its receipt.
            legacy = fixture_checkout(directory / "legacy")
            legacy_output = directory / "legacy-candidate"
            _, old = prepare_fixture(legacy, legacy_output)
            old["checks"][live[0]] = m.OPTIONAL_VM_NOT_RUN.copy()
            m.save(legacy_output, old)
            with self.assertRaisesRegex(ValueError, "frozen policy"):
                m.load_bound(legacy_output)

    def test_optional_vm_reset_cannot_erase_retained_attempt_or_request(self):
        for state in ("failed", "attempt-only", "requested", "requested-excluded"):
            with self.subTest(state=state), tempfile.TemporaryDirectory(dir="/tmp") as temporary:
                directory = Path(temporary)
                checkout = fixture_checkout(directory, optional_vms=True)
                runner = checkout / "config/profiles/sample/tests/e2e/acceptance.sh"
                runner.write_text("#!/bin/bash\nexit 23\n")
                output = directory / "candidate"
                source, receipt = prepare_fixture(checkout, output)
                name = "profile:sample/one"
                if state in ("failed", "attempt-only"):
                    command = m.commands(source, "test", receipt["profiles"])[name]
                    result = m.execute(name, command, source, output, m.clean_environment())
                    self.assertEqual(result["exit_code"], 23)
                    result["execution_environment"] = receipt["environment"]
                    result["original_attempt"] = m.completed_attempt(output, source, receipt, name, result)
                    receipt["checks"][name] = result
                    m.save(output, receipt)
                else:
                    with patch.object(m, "execution_environment", return_value=receipt["environment"]):
                        m.STOP.set()
                        try:
                            self.assertEqual(m.run_checks(output, [1], [name], False,
                                exclude=[name] if state == "requested-excluded" else []), 1)
                        finally:
                            m.STOP.clear()
                    receipt = m.load_bound(output)[1]
                    self.assertEqual(receipt["checks"][name], {"status": "pending"})
                    (output / "events.jsonl").unlink()  # The invocation alone retains this request.
                if state == "attempt-only":
                    (output / result["log"]).unlink()
                    (output / "events.jsonl").unlink()
                receipt["checks"][name] = m.OPTIONAL_VM_NOT_RUN.copy()
                m.save(output, receipt)
                before = (output / "receipt.json").read_bytes()
                with self.assertRaisesRegex(ValueError, "optional VM.*(request|execution|attempt)"):
                    m.load_bound(output)
                self.assertEqual((output / "receipt.json").read_bytes(), before)

    def test_optional_vm_history_fails_closed_on_corrupt_retained_records(self):
        name = "profile:sample/one"
        for filename, value in (("events.jsonl", "[]\n"), ("events.jsonl", '{"checks":null}\n'),
                                ("runs/sample.json", '{"schema_version":1,"selected":null}'),
                                ("runs/sample.json", '{"schema_version":1,"selected":[],"requested":42}'),
                                ("attempts/sample.json", "{}"), ("events.jsonl", '{"event":')):
            with self.subTest(filename=filename, value=value), tempfile.TemporaryDirectory(dir="/tmp") as temporary:
                output = Path(temporary)
                path = output / filename
                path.parent.mkdir(exist_ok=True)
                path.write_text(value)
                with self.assertRaises(ValueError):
                    m.validate_optional_vm_history(output, {name})
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            output = Path(temporary)
            m.event(output, "run-start", checks=[name])
            with self.assertRaisesRegex(ValueError, "previous request"):
                m.validate_optional_vm_history(output, {name})

    def test_requested_vm_remains_required_after_stop_exclusion_or_failed_attempt(self):
        # Scheduler fixture: the real binding and immutable attempts are covered above and below.
        self.enterContext(patch.object(m, "completed_attempt", return_value={"id": "a" * 32, "sha256": "b" * 64}))
        for mode in ("only", "with-vms", "first", "excluded", "failed", "blocked", "running", "malformed"):
            with self.subTest(mode=mode), tempfile.TemporaryDirectory(dir="/tmp") as temporary:
                output = Path(temporary)
                name = "profile:sample/one"
                vm = m.OPTIONAL_VM_NOT_RUN.copy()
                if mode in ("failed", "blocked", "running"):
                    vm = {"status": mode}
                elif mode == "malformed":
                    vm["exit_code"] = 0
                receipt = {"version": "test", "source_fingerprint": "a" * 64,
                    "candidate_bundle_sha256": "b" * 64, "profiles": {}, "external_obligations": {},
                    "environment": {}, "checks": {"verify": {"status": "passed"}, name: vm}}
                with patch.object(m, "load_bound", return_value=(output, receipt)), \
                     patch.object(m, "execution_environment", return_value={}), \
                     patch.object(m, "commands", return_value={key: ["true"] for key in receipt["checks"]}), \
                     patch.object(m, "source_fingerprint", return_value="a" * 64), \
                     patch.object(m, "execute", side_effect=AssertionError("stopped/unrequested VM ran")):
                    if mode in ("only", "with-vms", "first", "excluded"):
                        m.STOP.set()
                    try:
                        self.assertEqual(m.run_checks(output, [1], [name] if mode == "only" else [], False,
                            first=[name] if mode == "first" else [], exclude=[name] if mode in ("excluded", "failed", "blocked", "running", "malformed") else [],
                            with_vms=mode in ("with-vms", "excluded")), 1)
                    finally:
                        m.STOP.clear()
                saved = json.loads((output / "receipt.json").read_text())
                self.assertNotEqual(saved["checks"][name], m.OPTIONAL_VM_NOT_RUN)
                self.assertNotEqual(saved["result"], "passed")

    def test_optional_process_coverage_preserves_frozen_required_evidence(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            checkout = fixture_checkout(directory)
            output = directory / "candidate"
            source, receipt = prepare_fixture(checkout, output)
            self.assertEqual(receipt["checks"]["process-coverage"], m.PROCESS_COVERAGE_DIAGNOSTIC)
            with patch.object(m, "execution_environment", return_value=receipt["environment"]), patch.object(m, "execute", side_effect=AssertionError("default diagnostic ran")):
                m.run_checks(output, [], [], False, exclude=[name for name in m.commands(source, "test", receipt["profiles"]) if name not in ("process-coverage", "p0-release-smoke")])
            # Historical pending remains required, and load is read-only.
            receipt["checks"]["process-coverage"] = {"status": "pending"}
            m.save(output, receipt)
            frozen = (output / "receipt.json").read_bytes()
            self.assertEqual(m.load_bound(output)[1]["checks"]["process-coverage"], {"status": "pending"})
            self.assertEqual((output / "receipt.json").read_bytes(), frozen)
            command = m.commands(source, "test", receipt["profiles"])["process-coverage"]
            log = output / "legacy-coverage.log"
            log.write_text("historical coverage evidence\n")
            receipt["checks"]["process-coverage"] = {"status": "passed", "exit_code": 0, "command": command,
                "log": log.name, "log_sha256": m.digest(log), "execution_environment": receipt["environment"]}
            m.save(output, receipt)
            m.load_bound(output)
            original = (output / "receipt.json").read_bytes()
            target = directory / "imported"
            prepare_fixture(checkout, target)
            m.import_evidence(target, output, ["process-coverage"])
            imported = m.load_bound(target)[1]["checks"]["process-coverage"]
            self.assertEqual(imported["status"], "passed")
            self.assertTrue(imported["inherited"])
            self.assertEqual((output / "receipt.json").read_bytes(), original)
            receipt["checks"]["process-coverage"]["command"] = ["true"]
            m.save(output, receipt)
            with self.assertRaisesRegex(ValueError, "command provenance"):
                m.load_bound(output)
            for missing in ("process-coverage", "verify"):
                broken = dict(receipt, checks={k: v for k, v in receipt["checks"].items() if k != missing})
                m.save(output, broken)
                with self.assertRaisesRegex(ValueError, "inventory"):
                    m.load_bound(output)

    def test_optional_coverage_skips_live_prerequisite_but_can_be_selected(self):
        # This scheduler/reporting fixture supplies synthetic receipts; immutable evidence has separate real fixtures.
        self.enterContext(patch.object(m, "completed_attempt", return_value={"id": "a" * 32, "sha256": "b" * 64}))
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            output = Path(temporary)
            receipt = {"version": "test", "source_fingerprint": "a" * 64, "candidate_bundle_sha256": "b" * 64, "profiles": {}, "external_obligations": {},
                "environment": {}, "checks": {"verify": {"status": "passed"},
                    "process-coverage": m.PROCESS_COVERAGE_DIAGNOSTIC.copy(), "p0-release-smoke": {"status": "pending"}}}
            calls = []
            def execute(name, *args):
                calls.append(name)
                return {"status": "passed", "exit_code": 0}
            with patch.object(m, "load_bound", return_value=(output, receipt)), patch.object(m, "execution_environment", return_value={}), \
                 patch.object(m, "commands", return_value={name: ["true"] for name in receipt["checks"]}), \
                 patch.object(m, "source_fingerprint", return_value="a" * 64), patch.object(m, "execute", side_effect=execute):
                self.assertEqual(m.run_checks(output, [1], [], False, with_vms=True), 0)
                self.assertEqual(calls, ["p0-release-smoke"])
                self.assertEqual(m.run_checks(output, [], ["process-coverage"], False), 0)
                self.assertEqual(calls, ["p0-release-smoke", "process-coverage"])

    def transfer_fixture(self, directory, standalone=False):
        checkout = fixture_checkout(directory)
        first, second = directory / "old", directory / "new"
        adapter = checkout / "tests/real-host/adapter-contracts.sh"
        adapter.parent.mkdir(parents=True, exist_ok=True)
        adapter.write_text("#!/bin/bash\nexit 0\n")
        old_root, old = prepare_fixture(checkout, first)
        # verify and p0-release-smoke transfer only between identical sources.
        name = "profile:sample/one" if standalone else "local-adapters"
        command = m.commands(old_root, "test", old["profiles"])[name]
        artifacts = None
        if standalone:
            log, native, launch = directory / "original.log", directory / "native.json", directory / "launch.json"
            log.write_text(LANE_HEADER + clean_lease()
                + "  [ ok ] worktree bundle ready (sha256=" + old["candidate_bundle_sha256"] + ")\n"
                + "".join(f"E2E_PHASE phase={phase} state=end duration_seconds=1 exit_code=0 vm=1\n"
                          for phase in ("transport", "guest", "guest-cleanup"))
                + "E2E_PHASE phase=cleanup/release state=end duration_seconds=1 exit_code=0\n")
            native.write_text(json.dumps({"chunk_id": "original", "exit_code": 0, "output": "", "wall_time_seconds": 1.5}))
            launch.write_text(json.dumps({"cwd": str(old_root), "source_fingerprint": old["source_fingerprint"],
                "runtime_sha256": old["runtime_sha256"], "bundle_sha256": old["candidate_bundle_sha256"],
                "acceptance_script_sha256": m.digest(old_root / command[1]), "launched_at_utc": "2026-01-01T00:00:00+00:00",
                "argv": ["timeout", "--signal=TERM", "--kill-after=300s", "90m", "env", "TMPDIR=/tmp",
                    "SUBYARD_E2E_CONTROLLER_WORKSPACE=/fixture/workspace", "SUBYARD_E2E_CANDIDATE_BUNDLE=" + str(first / "candidate-bundle.tar.gz"),
                    "SUBYARD_E2E_CANDIDATE_SHA256=" + old["candidate_bundle_sha256"], "SUBYARD_E2E_LANE=" + FIXTURE_LANE,
                    *command, "--slot", "2"]}))
            artifacts = {role: {"path": str(path), "sha256": m.digest(path)} for role, path in (("log", log), ("native", native), ("launch", launch))}
        else:
            old["checks"][name] = m.execute(name, command, old_root, first, m.clean_environment())
            old["checks"][name]["execution_environment"] = old["environment"]
            m.save(first, old)
        package = checkout / "dev/package-engine.sh"
        package.write_text(package.read_text().replace("packaged candidate", "changed reviewed runtime"))
        _, new = prepare_fixture(checkout, second)
        review = {"schema_version": 1, "check": name, "tested": m.transfer_candidate(old), "target": m.transfer_candidate(new),
            "source_receipt_sha256": m.digest(first / "receipt.json"), "review": {"unchanged_scope": "Synthetic check behavior is unchanged",
            "reason": "Reviewed unrelated fixture runtime change", "authorization_reference": "operator-confirmation:fixture"}, "standalone": artifacts}
        declaration = directory / "review.json"
        declaration.write_text(json.dumps(review))
        return first, second, name, declaration, review

    def test_source_fingerprint_preserves_raw_path_mode_and_link_order(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            paths = [b"executable", b"link", b"\xff", "\uf000".encode()]
            for raw in paths:
                path = directory / os.fsdecode(raw)
                if raw == b"link":
                    path.symlink_to("missing-target")
                else:
                    path.write_bytes(b"source bytes " + raw)
                    path.chmod(0o755 if raw == b"executable" else 0o644)
            expected = hashlib.sha256()
            for raw in sorted(paths):
                path = directory / os.fsdecode(raw)
                expected.update(raw + b"\0" + (b"755\0" if path.lstat().st_mode & 0o111 else b"644\0"))
                expected.update(b"link\0missing-target" if path.is_symlink() else bytes.fromhex(m.digest(path)))
            with patch.object(m.subprocess, "check_output", return_value=b"\0".join(reversed(paths)) + b"\0") as listing:
                self.assertEqual(m.source_fingerprint(directory), expected.hexdigest())
            self.assertEqual(listing.call_count, 1)

    def test_shared_skill_alias_is_preserved_and_bound_without_traversal(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            checkout = fixture_checkout(directory)
            skills = checkout / ".agents/skills"
            skills.mkdir(parents=True)
            (skills / "SKILL.md").write_text("public skill instructions\n")
            alias = checkout / ".claude/skills"
            alias.parent.mkdir()
            alias.symlink_to("../.agents/skills")
            regular = subprocess.check_output(["bash", str(checkout / "tests/helpers/source-files.sh"), str(checkout)]).split(b"\0")
            self.assertIn(b".agents/skills/SKILL.md", regular)
            self.assertNotIn(b".claude/skills", regular)
            self.assertFalse(any(path.startswith(b".claude/skills/") for path in regular))
            entries = m.source_entries(checkout)
            self.assertEqual(entries[".claude/skills"][1], "link:../.agents/skills")
            self.assertIn(".agents/skills/SKILL.md", entries)
            self.assertNotIn(".claude/skills/SKILL.md", entries)
            archive = directory / "source.tar.gz"
            m.bundle(checkout, archive)
            copied = directory / "copied"
            copied.mkdir()
            with tarfile.open(archive) as bundle:
                member = bundle.getmember(".claude/skills")
                self.assertTrue(member.issym())
                self.assertEqual(member.linkname, "../.agents/skills")
                self.assertNotIn(".claude/skills/SKILL.md", bundle.getnames())
                bundle.extractall(copied, filter="data")
            self.assertEqual(m.source_fingerprint(checkout), m.source_fingerprint(copied))
            self.assertEqual((copied / ".claude/skills/SKILL.md").read_bytes(), (skills / "SKILL.md").read_bytes())
            frozen, receipt = prepare_fixture(checkout, directory / "prepared")
            self.assertEqual(receipt["source_fingerprint"], m.source_fingerprint(checkout))
            self.assertTrue((frozen / ".claude/skills").is_symlink())
            self.assertEqual((frozen / ".claude/skills/SKILL.md").read_bytes(), (skills / "SKILL.md").read_bytes())
            m.validate_standalone_bundle(frozen, receipt)
            original = m.source_fingerprint(checkout)
            private = checkout / "private"
            private.mkdir()
            (private / "secret").write_text("excluded fixture input")
            for target in ("../private", "../../", "../.agents/../.agents/skills"):
                with self.subTest(target=target):
                    alias.unlink()
                    alias.symlink_to(target)
                    self.assertNotEqual(original, m.source_fingerprint(checkout))
                    with self.assertRaises(subprocess.CalledProcessError):
                        m.bundle(checkout, directory / "refused.tar.gz")
            alias.unlink()
            alias.symlink_to("../.agents/skills")
            # Ordinary directory aliases still hit the symlinked-parent guard.
            (checkout / "private-alias").symlink_to("private")
            with self.assertRaises(subprocess.CalledProcessError):
                m.bundle(checkout, directory / "private-alias.tar.gz")

    def test_prepare_refuses_unsafe_shared_alias_archive_members(self):
        for fault in ("foreign-link", "private-target", "outside-target", "alias-child", "duplicate-alias", "missing-target", "hardlink"):
            with self.subTest(fault=fault), tempfile.TemporaryDirectory(dir="/tmp") as temporary:
                directory = Path(temporary)
                checkout = fixture_checkout(directory)
                def unsafe_bundle(_root, destination, *_extra):
                    with tarfile.open(destination, "w:gz") as archive:
                        alias = tarfile.TarInfo("other" if fault == "foreign-link" else ".claude/skills")
                        alias.type = tarfile.LNKTYPE if fault == "hardlink" else tarfile.SYMTYPE
                        alias.linkname = {"private-target": "../private", "outside-target": "../../outside"}.get(fault, "../.agents/skills")
                        archive.addfile(alias)
                        if fault == "duplicate-alias":
                            archive.addfile(alias)
                        if fault != "missing-target":
                            archive.addfile(tarfile.TarInfo(".agents/skills/SKILL.md"), io.BytesIO())
                        if fault == "alias-child":
                            archive.addfile(tarfile.TarInfo(".claude/skills/injected"), io.BytesIO())
                with patch.object(m, "ROOT", checkout), patch.object(m, "bundle", side_effect=unsafe_bundle), patch.object(m, "execute") as execute:
                    with self.assertRaises(ValueError):
                        m.prepare(directory / "refused", "test")
                    execute.assert_not_called()

    def test_single_transfer_uses_shared_writer_without_batch_admission_guards(self):
        for version in (1, 2):
            with self.subTest(version=version), tempfile.TemporaryDirectory(dir="/tmp") as temporary:
                directory = Path(temporary)
                fixture = self.transfer_fixture if version == 1 else self.immutable_transfer_fixture
                source, _, name, declaration, review = fixture(directory)
                checkout = directory / "checkout"
                lanes = checkout / "config/profiles/peer/tests/e2e/acceptance-lanes.json"
                lanes.write_text(json.dumps({"schema_version": 1, "lanes": [{"id": "new", "arguments": ["--lane", "new"]}]}))
                target = directory / "third"
                target_root, receipt = prepare_fixture(checkout, target)
                receipt["environment"]["go"] = "go version another valid preparation"
                m.save(target, receipt)
                if version == 1:
                    review["target"] = m.transfer_candidate(receipt)
                else:
                    review["target_manifest_sha256"] = m.evidence_hash(m.candidate_manifest(target_root, receipt))
                declaration.write_text(json.dumps(review))
                before = (target / "receipt.json").read_bytes()
                with patch.object(m.shutil, "copyfileobj", side_effect=OSError("copy interrupted")):
                    with self.assertRaises(OSError):
                        m.transfer_evidence(target, source, name, declaration)
                self.assertEqual((target / "receipt.json").read_bytes(), before)
                self.assertEqual(list(target.glob("transfer-*")), [])
                self.assertEqual(list(target.glob(".transfer-*")), [])
                captured = io.StringIO()
                with patch.object(m, "event", side_effect=OSError("event capture unavailable")), redirect_stdout(captured):
                    with self.assertRaisesRegex(ValueError, "commit state committed"):
                        m.transfer_evidence(target, source, name, declaration)
                self.assertIn("TRANSFER state=committed", captured.getvalue())
                _, committed = m.load_bound(target)
                self.assertEqual(committed["checks"][name]["status"], "passed")
                self.assertNotIn("transfer_batch_sha256", committed["checks"][name])
                self.assertTrue(all((target / path).exists() for path in committed["checks"][name]["evidence_files"].values()))

    def batch_fixture(self, directory):
        checkout = fixture_checkout(directory)
        adapter = checkout / "tests/real-host/adapter-contracts.sh"
        adapter.parent.mkdir(parents=True)
        adapter.write_text("#!/bin/bash\nexit 0\n")
        (checkout / "dev/verify-release-upgrades.py").write_text("raise SystemExit(0)\n")
        source, target = directory / "source-candidate", directory / "target-candidate"
        source_root, old = prepare_fixture(checkout, source)
        names = ("compatibility", "local-adapters")
        for name in names:
            old["checks"][name] = m.execute(name, m.commands(source_root, "test", old["profiles"])[name], source_root, source, m.clean_environment())
            result = old["checks"][name]
            result["execution_environment"] = old["environment"]
            result["original_attempt"] = m.completed_attempt(source, source_root, old, name, result)
        m.save(source, old)
        (checkout / "reviewed-document.txt").write_text("Unrelated reviewed fixture documentation\n")
        with patch.dict(os.environ, {"SUBYARD_FIXTURE_GENERATED_AT": "2026-01-02T00:00:00Z"}):
            _, current = prepare_fixture(checkout, target)
        request = {"schema_version": 1, "target": m.transfer_candidate(current), "checks": [
            {"check": name, "source": str(source), "attempt": old["checks"][name]["original_attempt"], "review": None} for name in names]}
        path = directory / "batch.json"
        path.write_text(json.dumps(request))
        with redirect_stdout(io.StringIO()):
            report = m.transfer_batch(target, path, plan=True)
        for item, decision in zip(request["checks"], report["checks"]):
            review = decision["review_draft"]
            review["review"] = {"unchanged_scope": "Only synthetic documentation changed", "reason": "Reviewed fixture delta",
                                "authorization_reference": "operator:batch-fixture"}
            review_path = directory / (item["check"] + "-review.json")
            review_path.write_text(json.dumps(review))
            item["review"] = {"path": str(review_path), "sha256": m.digest(review_path)}
        path.write_text(json.dumps(request))
        return source, target, path, request

    def test_batch_transfers_to_untouched_optional_vm_check_only(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            checkout = fixture_checkout(directory, optional_vms=True)
            # r5: the lane prints no cleanup measurement; its own records decide, here as on every path.
            (checkout / "config/profiles/sample/tests/e2e/acceptance.sh").write_text(
                LANE_CONTROLLER.replace("printf 'E2E_PHASE phase=cleanup/release state=end duration_seconds=1 exit_code=0\\n'\n", ""))
            source, target = directory / "source-candidate", directory / "target-candidate"
            source_root, old = prepare_fixture(checkout, source)
            name = "profile:sample/one"
            old["checks"][name] = m.execute(name, m.commands(source_root, "test", old["profiles"])[name], source_root, source, m.clean_environment(), slot=1)
            result = old["checks"][name]
            self.assertEqual((result["status"], result["cleanup_status"]), ("passed", "unknown"))
            self.assertNotIn("cleanup", result)
            result["execution_environment"] = old["environment"]
            result["original_attempt"] = m.completed_attempt(source, source_root, old, name, result)
            m.save(source, old)
            (checkout / "reviewed-document.txt").write_text("Unrelated reviewed fixture documentation\n")
            with patch.dict(os.environ, {"SUBYARD_FIXTURE_GENERATED_AT": "2026-01-02T00:00:00Z"}):
                _, current = prepare_fixture(checkout, target)
            self.assertEqual(current["checks"][name], m.OPTIONAL_VM_NOT_RUN)
            request = {"schema_version": 1, "target": m.transfer_candidate(current), "checks": [
                {"check": name, "source": str(source), "attempt": result["original_attempt"], "review": None}]}
            path = directory / "batch.json"
            path.write_text(json.dumps(request))
            with redirect_stdout(io.StringIO()):
                review = m.transfer_batch(target, path, plan=True)["checks"][0]["review_draft"]
            review["review"] = {"unchanged_scope": "Only synthetic documentation changed", "reason": "Reviewed fixture delta",
                                "authorization_reference": "operator:batch-fixture"}
            review_path = directory / "review.json"
            review_path.write_text(json.dumps(review))
            request["checks"][0]["review"] = {"path": str(review_path), "sha256": m.digest(review_path)}
            path.write_text(json.dumps(request))
            receipt_path = target / "receipt.json"
            pristine = receipt_path.read_bytes()
            for closed in ({"status": "not-run", "reason": "operator skipped"}, {"status": "failed", "exit_code": 23}):
                refused = json.loads(pristine)
                refused["checks"][name] = closed
                m.save(target, refused)
                before = receipt_path.read_bytes()
                with self.subTest(closed=closed["status"]), redirect_stdout(io.StringIO()), self.assertRaises(ValueError):
                    m.transfer_batch(target, path)
                self.assertEqual(receipt_path.read_bytes(), before)
            receipt_path.write_bytes(pristine)
            with redirect_stdout(io.StringIO()):
                self.assertEqual(m.transfer_batch(target, path), 0)
            _, receipt = m.load_bound(target)
            self.assertEqual(receipt["checks"][name]["status"], "passed")
            self.assertTrue(receipt["checks"][name]["inherited"])
            applied = receipt_path.read_bytes()
            with redirect_stdout(io.StringIO()):
                self.assertEqual(m.transfer_batch(target, path), 0)
            self.assertEqual(receipt_path.read_bytes(), applied)

    def live_profile_candidates(self, directory, change, shared_reference=False, revisions=None, extra_checks=(), content=None):
        checkout = fixture_checkout(directory, optional_vms=True)
        controller = (
            LANE_CONTROLLER)
        (checkout / "config/profiles/sample/tests/e2e/acceptance.sh").write_text(controller)
        if "vm:fixture" in extra_checks:
            (checkout / "dev/e2e/release-vm-check.sh").write_text(controller)
            (checkout / m.CORE_VM_CATALOG).write_text(json.dumps({"schema_version": 1, "checks": [
                {"id": "fixture", "command": ["bash", "dev/e2e/release-vm-check.sh"], "timeout_seconds": 60}]}))
        if "p0-release-smoke" in extra_checks:
            (checkout / "dev/e2e/p0-acceptance.sh").write_text(controller)
        if shared_reference:
            (checkout / "dev/e2e").mkdir(parents=True, exist_ok=True)
            (checkout / "dev/e2e/uses-peer.sh").write_text("bash config/profiles/peer/tests/e2e/acceptance.sh\n")
        source, target = directory / "source-candidate", directory / "target-candidate"
        overrides = lambda index: {"SUBYARD_FIXTURE_PROVENANCE_OVERRIDES": json.dumps({"sourceRevision": revisions[index]})} if revisions else {}
        with patch.dict(os.environ, overrides(0)):
            source_root, old = prepare_fixture(checkout, source)
        name = "profile:sample/one"
        for check in (name, *extra_checks):
            result = m.execute(check, m.commands(source_root, "test", old["profiles"])[check], source_root, source,
                               m.clean_environment(), **({"slot": 1} if m.is_live(check) else {}))
            self.assertEqual(result["status"], "passed")
            result["execution_environment"] = old["environment"]
            result["original_attempt"] = m.completed_attempt(source, source_root, old, check, result)
            old["checks"][check] = result
        m.save(source, old)
        path = checkout / change
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content if content is not None else "#!/bin/bash\n# changed after the original run\nexit 0\n")
        with patch.dict(os.environ, {"SUBYARD_FIXTURE_GENERATED_AT": "2026-01-02T00:00:00Z", **overrides(1)}):
            prepare_fixture(checkout, target)
        return source, target, name

    def test_reuse_transfers_only_when_other_profiles_unshared_tests_changed(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            source, target, name = self.live_profile_candidates(Path(temporary), "config/profiles/peer/tests/e2e/acceptance.sh")
            with redirect_stdout(io.StringIO()) as printed:
                self.assertEqual(m.reuse_isolated_tests(target, [source]), [(name, str(source), 1)])
            self.assertIn("REUSE " + name, printed.getvalue())
            root, receipt = m.load_bound(target)
            result = receipt["checks"][name]
            self.assertEqual((result["status"], result["execution"]), ("passed", "inherited"))
            transfer = result["evidence_transfer"]
            self.assertEqual(transfer["review"], m.isolated_tests_review(["config/profiles/peer/tests/e2e/acceptance.sh"]))
            manifests = {transfer[key]: m.read_transfer_json(target / result["evidence_files"][role])
                         for key, role in (("tested_manifest_sha256", "manifest"), ("target_manifest_sha256", "target_manifest"))}
            arguments = (transfer, name, transfer["command"], m.transfer_candidate(receipt), result["log_sha256"], manifests)
            m.validate_evidence_transfer(*arguments, root)
            with self.assertRaisesRegex(ValueError, "policy transfer"):
                m.validate_evidence_transfer(*arguments)
            forged = copy.deepcopy(transfer)
            forged["review"]["unchanged_scope"] += " and nothing else"
            with self.assertRaisesRegex(ValueError, "policy transfer"):
                m.validate_evidence_transfer(forged, *arguments[1:], root)
            before = (target / "receipt.json").read_bytes()
            with redirect_stdout(io.StringIO()):
                self.assertEqual(m.reuse_isolated_tests(target, [source]), [])
            self.assertEqual((target / "receipt.json").read_bytes(), before)

    def test_harness_reuse_profiles_and_vms_but_never_final_or_local_gates(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            source, target, name = self.live_profile_candidates(Path(temporary), "docs/review.md",
                extra_checks=("vm:fixture", "p0-release-smoke", "verify"), revisions=("a" * 40, "b" * 40))
            before = m.read_transfer_json(target / "receipt.json")
            with redirect_stdout(io.StringIO()) as printed:
                self.assertEqual([item[0] for item in m.reuse_isolated_tests(target, [source])], [name, "vm:fixture"])
            self.assertIn("policy=" + m.HARNESS_ONLY_POLICY, printed.getvalue())
            target_root, receipt = m.load_bound(target)
            for check in ("p0-release-smoke", "verify"):
                self.assertEqual(receipt["checks"][check], before["checks"][check])
            for check in (name, "vm:fixture"):
                result = receipt["checks"][check]
                transfer = result["evidence_transfer"]
                self.assertEqual(transfer["review"], m.harness_only_review(["docs/review.md"]))
                manifests = {transfer[key]: m.read_transfer_json(target / result["evidence_files"][role])
                             for key, role in (("tested_manifest_sha256", "manifest"), ("target_manifest_sha256", "target_manifest"))}
                arguments = (check, transfer["command"], m.transfer_candidate(receipt), result["log_sha256"], manifests)
                m.validate_evidence_transfer(transfer, *arguments, target_root)
                forged = copy.deepcopy(transfer)
                forged["review"]["unchanged_scope"] += " tampered"
                with self.assertRaisesRegex(ValueError, "policy transfer"):
                    m.validate_evidence_transfer(forged, *arguments, target_root)
                with self.assertRaisesRegex(ValueError, "policy transfer"):
                    m.validate_evidence_transfer(transfer, *arguments)
            tested, destination = m.EvidenceCandidate(source).manifest, m.EvidenceCandidate(target).manifest
            for path in ("dev/release-publication.py", "dev/release.sh", "dev/ci/check.sh", ".github/workflows/ci.yml", "README.md"):
                altered = copy.deepcopy(destination)
                altered["source_entries"][path] = ["regular", "a" * 64]
                self.assertIn(path, m.harness_only_changes(target_root, "vm:fixture", tested, altered))
            peer_path = "config/profiles/peer/tests/e2e/acceptance.sh"
            destination["source_entries"][peer_path][1] = "a" * 64
            self.assertEqual(m.harness_only_changes(target_root, name, tested, destination), [peer_path, "docs/review.md"])
            self.assertIsNone(m.harness_only_changes(target_root, "vm:fixture", tested, destination))

    def test_harness_reuse_refuses_collector_lane_and_migration_changes(self):
        cases = (("dev/release-acceptance.py", (root / "dev/release-acceptance.py").read_text() + "\n# changed\n"),
                 ("dev/e2e/release-vm-check.sh", None), ("dev/ci/migration.py", None),
                 ("config/profiles/sample/tests/e2e/acceptance-lanes.json", json.dumps({"schema_version": 1,
                     "lanes": [{"id": lane, "arguments": ["--lane", lane, "--changed"]} for lane in ("one", "two")]})))
        for change, content in cases:
            with self.subTest(change=change), tempfile.TemporaryDirectory(dir="/tmp") as temporary:
                source, target, _ = self.live_profile_candidates(Path(temporary), change, extra_checks=("vm:fixture",), content=content)
                before = (target / "receipt.json").read_bytes()
                with redirect_stdout(io.StringIO()) as printed:
                    self.assertEqual(m.reuse_isolated_tests(target, [source]), [])
                self.assertIn("REUSE-SKIP", printed.getvalue())
                self.assertEqual((target / "receipt.json").read_bytes(), before)

    def test_prepare_reviews_writes_unsigned_drafts_and_explains_skips(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            source, target, name = self.live_profile_candidates(directory, "dev/release-acceptance.py",
                extra_checks=("vm:fixture", "p0-release-smoke", "verify"),
                content=(root / "dev/release-acceptance.py").read_text() + "\n# reviewed change\n")
            before = {path: (path / "receipt.json").read_bytes() for path in (source, target)}
            request_path = directory / "REQUEST.json"
            with redirect_stdout(io.StringIO()) as printed:
                request = m.prepare_reviews(target, [target, source, source], request_path)
            self.assertEqual([item["check"] for item in request["checks"]], [name, "vm:fixture"])
            self.assertTrue(all(item["review"] is None for item in request["checks"]))
            self.assertIn("REVIEW-SKIP p0-release-smoke:", printed.getvalue())
            self.assertIn("must run on the final candidate bytes", printed.getvalue())
            self.assertIn("REVIEW-SKIP profile:sample/two:", printed.getvalue())
            self.assertIn("no complete original direct PASS", printed.getvalue())
            m.batch_request(request_path)
            for item, path in zip(request["checks"], sorted((directory / "REQUEST-reviews").glob("*.json"))):
                draft = m.read_transfer_json(path)
                self.assertEqual(draft["check"], item["check"])
                self.assertEqual(draft["review"]["reason"], "")
                self.assertEqual(draft["review"]["authorization_reference"], "")
                self.assertIn("dev/release-acceptance.py", draft["review"]["unchanged_scope"])
                self.assertIn(".provenance.json", draft["review"]["unchanged_scope"])
                draft["review"] = {"unchanged_scope": "Reviewed collector-only change", "reason": "Fixture scope review",
                                   "authorization_reference": "operator:fixture"}
                path.write_text(json.dumps(draft))
                item["review"] = {"path": str(path), "sha256": m.digest(path)}
            for path, contents in before.items():
                self.assertEqual((path / "receipt.json").read_bytes(), contents)
            request_path.write_text(json.dumps(request))
            with redirect_stdout(io.StringIO()):
                self.assertEqual(m.transfer_batch(target, request_path), 0)

    def test_reuse_and_import_accept_distinct_commit_provenance_only_for_isolated_tests(self):
        # CI candidates of different commits record different sourceRevision values.
        for operation in ("reuse", "import"):
            with self.subTest(operation=operation), tempfile.TemporaryDirectory(dir="/tmp") as temporary:
                source, target, name = self.live_profile_candidates(
                    Path(temporary), "config/profiles/peer/tests/e2e/acceptance.sh", revisions=("a" * 40, "b" * 40))
                with redirect_stdout(io.StringIO()):
                    if operation == "reuse":
                        self.assertEqual(len(m.reuse_isolated_tests(target, [source])), 1)
                    else:
                        self.assertEqual(m.import_evidence(target, source, [name], True), 0)
                _, receipt = m.load_bound(target)
                self.assertEqual(receipt["checks"][name]["status"], "passed")
                if operation == "import":
                    provenance = receipt["checks"][name]["inherited_from"]["release_provenance"]
                    self.assertEqual(provenance["scope"], "generated-at-and-revision")
                    self.assertEqual({(item["source_revision"], item["target_revision"]) for item in provenance["files"].values()},
                                     {("a" * 40, "b" * 40)})
                    for change in ({"target_revision": "c" * 40}, {"source_revision": "b" * 40}):
                        forged = copy.deepcopy(receipt)
                        next(iter(forged["checks"][name]["inherited_from"]["release_provenance"]["files"].values())).update(change)
                        m.save(target, forged)
                        with self.assertRaisesRegex(ValueError, "inherited release provenance changed"):
                            m.load_bound(target)
                    m.save(target, receipt)
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            source, target, name = self.live_profile_candidates(
                Path(temporary), "config/profiles/peer/tests/e2e/acceptance.sh", revisions=("unknown", "b" * 40))
            with redirect_stdout(io.StringIO()) as printed:
                self.assertEqual(m.reuse_isolated_tests(target, [source]), [])
            self.assertIn("REUSE-SKIP " + name + ": source-candidate: evidence import release provenance identity differs", printed.getvalue())

    def test_update_contract_and_migration_paths_exclude_tests(self):
        self.assertEqual(m.migration_paths([
            "scripts/install-runtime-release.sh", "internal/cli/update.go", "internal/cli/release_transition.go",
            "internal/adapters/releaseruntime/retained.go", "dev/release-assets.sh", "dev/bootstrap-runtime.sh",
            "config/migrations.json", "internal/migration/step.go", "internal/cli/update_test.go", "docs/update.md",
            "dev/e2e/release-transition.sh", "tests/fixtures/migrations/a.json", "internal/cli/status.go", "dev/package-engine.sh"]),
            ["config/migrations.json", "dev/bootstrap-runtime.sh", "dev/release-assets.sh", "internal/adapters/releaseruntime/retained.go",
             "internal/cli/release_transition.go", "internal/cli/update.go", "internal/migration/step.go", "scripts/install-runtime-release.sh"])

    def test_reuse_and_import_refuse_owner_product_and_shared_test_changes(self):
        for change, shared in (("config/profiles/sample/tests/e2e/helper.sh", False),
                               ("scripts/product.sh", False),
                               ("config/profiles/peer/tests/e2e/acceptance.sh", True)):
            with self.subTest(change=change), tempfile.TemporaryDirectory(dir="/tmp") as temporary:
                source, target, name = self.live_profile_candidates(Path(temporary), change, shared)
                before = (target / "receipt.json").read_bytes()
                with redirect_stdout(io.StringIO()) as printed:
                    self.assertEqual(m.reuse_isolated_tests(target, [source]), [])
                self.assertIn("REUSE-SKIP " + name + ": source-candidate: ", printed.getvalue())
                self.assertEqual((target / "receipt.json").read_bytes(), before)
                with self.assertRaisesRegex(ValueError, "(source identity|owning profile or shared inputs|candidate identity)"):
                    m.import_evidence(target, source, [name], True)
                self.assertEqual((target / "receipt.json").read_bytes(), before)

    def test_transfer_never_crosses_migration_changes_or_final_bytes_checks(self):
        same, other = "a" * 64, "b" * 64
        old = {"internal/cli/update.go": ["regular", "1" * 64], "docs/migration.md": ["regular", "2" * 64]}
        docs = {**old, "docs/migration.md": ["regular", "3" * 64]}
        migration = {**old, "internal/releasetransition/plan.go": ["regular", "4" * 64], "config/identity/transition.py": ["regular", "5" * 64]}
        self.assertEqual(m.transfer_scope_refusals("local-adapters", same, other, old, docs), [])
        self.assertEqual(m.transfer_scope_refusals("verify", same, same, old, old), [])
        refusals = m.transfer_scope_refusals("verify", same, other, old, migration)
        self.assertEqual(len(refusals), 2)
        self.assertIn("verify must run on the final candidate bytes", refusals[0])
        self.assertIn("config/identity/transition.py, internal/releasetransition/plan.go", refusals[1])
        self.assertEqual(m.transfer_scope_refusals("p0-release-smoke", same, other), [
            "p0-release-smoke must run on the final candidate bytes; rerun it on this candidate"])
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            first, _, name, declaration, review = self.transfer_fixture(directory)
            checkout = directory / "checkout"
            (checkout / "internal/migration").mkdir(parents=True)
            (checkout / "internal/migration/step.go").write_text("package migration\n")
            third = directory / "third"
            _, receipt = prepare_fixture(checkout, third)
            review["target"] = m.transfer_candidate(receipt)
            declaration.write_text(json.dumps(review))
            before = (third / "receipt.json").read_bytes()
            with self.assertRaisesRegex(ValueError, "migration or update-contract changes .*internal/migration/step.go"):
                m.transfer_evidence(third, first, name, declaration)
            self.assertEqual((third / "receipt.json").read_bytes(), before)

    def test_batch_plan_scans_unique_candidates_once_and_does_not_mutate_evidence(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            source, target, path, request = self.batch_fixture(Path(temporary))
            before = (target / "receipt.json").read_bytes()
            inventory = sorted(str(item.relative_to(target)) for item in target.rglob("*"))
            with patch.object(m, "source_entries", wraps=m.source_entries) as scans, \
                 patch.object(m, "source_fingerprint", side_effect=AssertionError("redundant source fingerprint scan")), \
                 redirect_stdout(io.StringIO()):
                report = m.transfer_batch(target, path, plan=True)
            self.assertEqual(scans.call_count, 2)
            self.assertEqual({call.args[0] for call in scans.call_args_list}, {source / "source", target / "source"})
            self.assertEqual((target / "receipt.json").read_bytes(), before)
            self.assertEqual(sorted(str(item.relative_to(target)) for item in target.rglob("*")), inventory)
            self.assertEqual(len(report["manifests"]), 2)
            self.assertEqual(len(report["pairs"]), 1)
            self.assertEqual(set(report["pairs"][0]["source_changes"]), {"reviewed-document.txt"})
            self.assertEqual(report["pairs"][0]["release_scope"], "generated-at-only")
            for decision in report["checks"]:
                self.assertNotIn("source_entries", decision)
                self.assertTrue(all(value == "" for value in decision["review_draft"]["review"].values()))
            shared_bytes = len(m.evidence_bytes(report))
            repeated_bytes = sum(len(m.evidence_bytes(report["manifests"])) for _ in report["checks"])
            self.assertLess(shared_bytes, repeated_bytes)
            print(f"MEASURE batch_checks=2 unique_scans=2 shared_plan_bytes={shared_bytes} repeated_manifest_bytes={repeated_bytes}")
            with self.assertRaisesRegex(ValueError, "1 MiB"):
                m.bounded_batch({"padding": "x" * (1 << 20)})
            invalid = copy.deepcopy(request)
            invalid["checks"].append(copy.deepcopy(invalid["checks"][0]))
            path.write_text(json.dumps(invalid))
            with self.assertRaisesRegex(ValueError, "duplicate"):
                m.transfer_batch(target, path, plan=True)

    def test_batch_atomic_application_ordered_locks_and_idempotent_retry(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            source, target, path, request = self.batch_fixture(directory)
            alias = directory / "source-alias"
            alias.symlink_to(source, target_is_directory=True)
            request["checks"][1]["source"] = str(alias)
            path.write_text(json.dumps(request))
            acquired, native_lock = [], m.acceptance_lock
            @m.contextmanager
            def lock(output, shared=False):
                acquired.append((output, shared))
                with native_lock(output, shared):
                    yield
            with patch.object(m, "acceptance_lock", side_effect=lock), patch.object(m, "save", wraps=m.save) as saved, \
                 patch.object(m, "source_entries", wraps=m.source_entries) as scans:
                self.assertEqual(m.transfer_batch(target, path), 0)
            self.assertEqual(saved.call_count, 1)
            self.assertEqual(scans.call_count, 2)
            self.assertEqual(acquired, [(candidate, candidate != target) for candidate in sorted((source, target), key=str)])
            _, receipt = m.load_bound(target)
            self.assertTrue(all(receipt["checks"][item["check"]]["inherited"] for item in request["checks"]))
            # Shared canonical target/source manifests are copied once for the whole transaction.
            self.assertEqual(len({receipt["checks"][item["check"]]["evidence_files"]["manifest"] for item in request["checks"]}), 1)
            before = (target / "receipt.json").read_bytes()
            with patch.object(m, "save", side_effect=AssertionError("retry rewrote receipt")), \
                 patch.object(m.shutil, "copyfileobj", side_effect=AssertionError("retry copied evidence")):
                self.assertEqual(m.transfer_batch(target, path), 0)
            self.assertEqual((target / "receipt.json").read_bytes(), before)
            # A later terminal failure supersedes the source attempt, but cannot erase the committed target fact.
            source_root, old = m.load_bound(source)
            name = request["checks"][0]["check"]
            result = copy.deepcopy(old["checks"][name])
            result.pop("original_attempt")
            result.update(status="failed", exit_code=23)
            old["checks"][name] = result
            result["original_attempt"] = m.completed_attempt(source, source_root, old, name, result)
            m.save(source, old)
            self.assertEqual(m.transfer_batch(target, path), 0)
            invalid = copy.deepcopy(request)
            invalid["checks"][0]["attempt"] = result["original_attempt"]
            path.write_text(json.dumps(invalid))
            with self.assertRaisesRegex(ValueError, "conflicts"):
                m.transfer_batch(target, path)

    def test_batch_precommit_failures_preserve_receipt_and_foreign_staging(self):
        for failure in ("authorization", "copy", "save", "failed-target", "self-source", "review-mutation", "request-mutation", "chain", "stale-attempt"):
            with self.subTest(failure=failure), tempfile.TemporaryDirectory(dir="/tmp") as temporary:
                source, target, path, request = self.batch_fixture(Path(temporary))
                foreign = target / ".transfer-unowned"
                foreign.mkdir()
                (foreign / "keep").write_text("unowned orphan staging is never applied\n")
                if failure == "authorization":
                    descriptor = request["checks"][1]["review"]
                    review_path = Path(descriptor["path"])
                    review = json.loads(review_path.read_text())
                    review["review"]["authorization_reference"] = ""
                    review_path.write_text(json.dumps(review))
                    descriptor["sha256"] = m.digest(review_path)
                if failure == "self-source":
                    request["checks"][1]["source"] = str(target)
                if failure == "chain":
                    _, original = m.load_bound(source)
                    result = original["checks"]["local-adapters"]
                    result.pop("original_attempt")
                    result.update(inherited=True, from_receipt_sha256="a" * 64, from_log_sha256=result["log_sha256"],
                                  inherited_from={"scope": "exact-source", "source_fingerprint": original["source_fingerprint"],
                                                  "target_source_fingerprint": original["source_fingerprint"]})
                    request["checks"][1]["attempt"] = None
                    m.save(source, original)
                if failure == "stale-attempt":
                    request["checks"][1]["attempt"]["id"] = "f" * 32
                if failure == "failed-target":
                    _, receipt = m.load_bound(target)
                    receipt["checks"]["local-adapters"] = {"status": "failed", "exit_code": 23}
                    m.save(target, receipt)
                path.write_text(json.dumps(request))
                before = (target / "receipt.json").read_bytes()
                native_copy = m.shutil.copyfileobj
                mutated = []
                def copyfile(original, destination, *args):
                    if not mutated:
                        mutated.append(True)
                        if failure == "copy":
                            with Path(original.name).open("ab") as stream:
                                stream.write(b"tamper during copy")
                        if failure == "review-mutation":
                            with Path(request["checks"][0]["review"]["path"]).open("ab") as stream:
                                stream.write(b" ")
                        if failure == "request-mutation":
                            with path.open("ab") as stream:
                                stream.write(b" ")
                    return native_copy(original, destination, *args)
                with patch.object(m.shutil, "copyfileobj", side_effect=copyfile):
                    if failure == "save":
                        with patch.object(m, "save", side_effect=OSError("precommit write failed")), self.assertRaises(OSError):
                            m.transfer_batch(target, path)
                    else:
                        with self.assertRaises(ValueError):
                            m.transfer_batch(target, path)
                self.assertEqual((target / "receipt.json").read_bytes(), before)
                self.assertTrue((foreign / "keep").exists())
                self.assertEqual(list(target.glob("transfer-*")), [])
                self.assertEqual(list(target.glob(".transfer-*")), [foreign])

    def test_batch_postcommit_failures_preserve_references_and_report_committed(self):
        for failure in ("event", "after-replace", "unknown-replace"):
            with self.subTest(failure=failure), tempfile.TemporaryDirectory(dir="/tmp") as temporary:
                _, target, path, request = self.batch_fixture(Path(temporary))
                native_save, native_read = m.save, m.read_transfer_json
                replaced = []
                def save(output, receipt):
                    native_save(output, receipt)
                    replaced.append(True)
                    if failure != "event":
                        raise OSError("directory durability confirmation unavailable")
                def read(filename):
                    if failure == "unknown-replace" and replaced and filename == target / "receipt.json":
                        raise OSError("receipt read unavailable")
                    return native_read(filename)
                capture = io.StringIO()
                with patch.object(m, "save", side_effect=save), patch.object(m, "read_transfer_json", side_effect=read), \
                     patch.object(m, "event", side_effect=OSError("event sink unavailable")), redirect_stdout(capture):
                    with self.assertRaisesRegex(ValueError, "commit state"):
                        m.transfer_batch(target, path)
                self.assertIn("state=" + ("unknown" if failure == "unknown-replace" else "committed"), capture.getvalue())
                _, receipt = m.load_bound(target)
                for item in request["checks"]:
                    result = receipt["checks"][item["check"]]
                    for filename in result["evidence_files"].values():
                        self.assertTrue((target / filename).is_file())
                self.assertEqual(m.transfer_batch(target, path), 0)

    def test_batch_cli_flags_and_nonblocking_lock_refusal(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            source, target, path, _ = self.batch_fixture(Path(temporary))
            before = (target / "receipt.json").read_bytes()
            with m.acceptance_lock(source):
                with self.assertRaisesRegex(ValueError, "already in use"):
                    m.transfer_batch(target, path)
            self.assertEqual((target / "receipt.json").read_bytes(), before)
            for flags in (("--batch", str(path), "--check", "verify"), ("--plan",), ("--from", str(source), "--check", "verify")):
                with patch.object(sys, "argv", ["release-acceptance", "transfer", "--output", str(target), *flags]), \
                     redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as result:
                    m.main()
                self.assertEqual(result.exception.code, 2)

    def immutable_transfer_fixture(self, directory):
        first, second, name, declaration, review = self.transfer_fixture(directory)
        source_root, source = m.load_bound(first)
        result = source["checks"][name]
        result["original_attempt"] = m.completed_attempt(first, source_root, source, name, result)
        m.save(first, source)
        record, manifest = m.original_attempt(first, source, name, result)
        target_root, target = m.load_bound(second)
        review = {"schema_version": 2, "check": name, "tested_manifest_sha256": m.evidence_hash(manifest),
            "target_manifest_sha256": m.evidence_hash(m.candidate_manifest(target_root, target)),
            "original_attempt": result["original_attempt"], "review": review["review"], "standalone": None}
        declaration.write_text(json.dumps(review))
        return first, second, name, declaration, review

    def test_immutable_transfer_survives_unrelated_receipt_updates_and_rejects_tampering(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            first, second, name, declaration, review = self.immutable_transfer_fixture(Path(temporary))
            source_root, source = m.load_bound(first)
            record, manifest = m.original_attempt(first, source, name, source["checks"][name])
            for path in (first / "attempts" / (record["id"] + ".json"), first / source["checks"][name]["log"],
                         first / "manifests" / (record["manifest_sha256"] + ".json")):
                contents = path.read_bytes()
                path.write_bytes(contents + b" ")
                with self.assertRaises(ValueError):
                    m.transfer_evidence(second, first, name, declaration)
                path.write_bytes(contents)
            for mutate in (lambda item: item.update(extra=True),
                           lambda item: item["original_attempt"].update(id="c" * 32),
                           lambda item: item.update(target_manifest_sha256="d" * 64)):
                invalid = copy.deepcopy(review)
                mutate(invalid)
                declaration.write_text(json.dumps(invalid))
                with self.assertRaises(ValueError):
                    m.transfer_evidence(second, first, name, declaration)
            declaration.write_text(json.dumps(review))
            old_digest = m.digest(first / "receipt.json")
            source["unrelated_note"] = "another check continued"
            m.save(first, source)
            self.assertNotEqual(m.digest(first / "receipt.json"), old_digest)
            self.assertEqual(m.transfer_evidence(second, first, name, declaration), 0)
            _, target = m.load_bound(second)
            self.assertEqual(target["checks"][name]["evidence_transfer"]["schema_version"], 2)
            self.assertNotIn("from_receipt_sha256", target["checks"][name])
            self.assertNotIn("original_attempt", target["checks"][name])
            m.supersede(first)
            with self.assertRaises(ValueError):
                m.transfer_evidence(second, first, name, declaration)

    def test_current_attempt_crash_failure_and_orphan_never_restore_old_pass(self):
        for crash in ("execute", "aggregate", "failed", "interrupted"):
            with self.subTest(crash=crash), tempfile.TemporaryDirectory(dir="/tmp") as temporary:
                first, second, name, declaration, _ = self.immutable_transfer_fixture(Path(temporary))
                _, before = m.load_bound(first)
                old_reference = before["checks"][name]["original_attempt"]
                terminal_execute = m.execute
                def execute(check, command, root, output, env, slot=None):
                    persisted = json.loads((output / "receipt.json").read_text())["checks"][check]
                    self.assertEqual(persisted["status"], "running")
                    self.assertNotIn("original_attempt", persisted)
                    if crash == "execute":
                        raise OSError("controller crashed")
                    result = terminal_execute(check, command, root, output, env, slot)
                    if crash in ("failed", "interrupted"):
                        result.update(status=crash, exit_code=23 if crash == "failed" else -15,
                                      termination="exit" if crash == "failed" else "signal")
                    return result
                save, count = m.save, []
                def save_until_terminal(output, receipt):
                    count.append(True)
                    if crash == "aggregate" and len(count) == 3:
                        raise OSError("aggregate commit failed")
                    save(output, receipt)
                with patch.object(m, "execute", side_effect=execute), patch.object(m, "save", side_effect=save_until_terminal), \
                     patch.object(m, "execution_environment", return_value=before["environment"]):
                    if crash in ("execute", "aggregate"):
                        with self.assertRaises(OSError):
                            m.run_checks(first, [], [name], True)
                    else:
                        self.assertEqual(m.run_checks(first, [], [name], True), 1)
                _, after = m.load_bound(first)
                current = after["checks"][name]
                self.assertEqual(current["status"], "running" if crash in ("execute", "aggregate") else crash)
                self.assertNotEqual(current.get("original_attempt"), old_reference)
                attempts = list((first / "attempts").glob("*.json"))
                self.assertEqual(len(attempts), 1 if crash == "execute" else 2)
                with self.assertRaises(ValueError):
                    m.transfer_evidence(second, first, name, declaration)
                # The historical PASS remains intact, including after an unindexed terminal record.
                self.assertEqual(json.loads((first / "attempts" / (old_reference["id"] + ".json")).read_text())["result"]["status"], "passed")

    def test_immutable_creation_exact_modes_and_incomplete_foreign_records(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            first, _, name, _, _ = self.immutable_transfer_fixture(Path(temporary))
            _, source = m.load_bound(first)
            result = source["checks"][name]
            record, manifest = m.original_attempt(first, source, name, result)
            legacy = {"schema_version": 1, "check": name, "tested": manifest["candidate"], "target": manifest["candidate"],
                "command": record["command"], "origin": "receipt", "preparation_environment": manifest["environment"],
                "artifacts": {"receipt": m.digest(first / "receipt.json"), "review": "a" * 64, "log": result["log_sha256"]},
                "review": {"unchanged_scope": "Synthetic scope", "reason": "Fixture review", "authorization_reference": "fixture"},
                **m.attempt_facts(record)}
            m.validate_evidence_transfer(legacy, name, result["command"], manifest["candidate"], result["log_sha256"])
            # Immutable v1 manifests retain their original accepted text; transfer declarations have narrower public bounds.
            for field, value in (("version", "v" * 65), ("version", " "), ("version", "test\nversion"),
                                 ("runtime_file", "r" * 129), ("runtime_file", "runtime\nfile"), ("asset", "a" * 129)):
                with self.subTest(field=field, value=value):
                    compatible = copy.deepcopy(manifest)
                    candidate = compatible["candidate"]
                    if field == "runtime_file":
                        candidate["release_files"][value] = candidate["release_files"].pop(candidate["runtime_file"])
                    if field == "asset":
                        candidate["release_files"][value] = "b" * 64
                    else:
                        candidate[field] = value
                    m.validate_manifest(compatible)
                    transfer = {**legacy, "tested": candidate, "target": candidate}
                    with self.assertRaisesRegex(ValueError, "transferred candidate"):
                        m.validate_evidence_transfer(transfer, name, result["command"], candidate, result["log_sha256"])
            for field, value in (("version", ""), ("version", None), ("runtime_file", "../foreign"), ("runtime_sha256", "c" * 64)):
                invalid = copy.deepcopy(manifest)
                invalid["candidate"][field] = value
                with self.assertRaises(ValueError):
                    m.validate_manifest(invalid)
            path = first / "attempts" / (record["id"] + ".json")
            self.assertEqual(path.stat().st_mode & 0o777, 0o600)
            self.assertEqual(path.parent.stat().st_mode & 0o777, 0o700)
            original = path.read_bytes()
            with self.assertRaises(FileExistsError):
                m.immutable_json(path, {"replacement": True})
            self.assertEqual(path.read_bytes(), original)
            for mutate in (lambda item: item["result"].update(capture_status=None),
                           lambda item: item["result"].update(duration_seconds=None),
                           lambda item: item["result"].update(execution_environment=None),
                           lambda item: item.update(manifest_sha256="f" * 64),
                           lambda item: item["result"].update(extra=True)):
                invalid = copy.deepcopy(record)
                mutate(invalid)
                with self.assertRaises(ValueError):
                    m.validate_attempt(invalid, manifest, name, result["command"], result["log_sha256"])
            # Every terminal state is checked against its candidate, reference and log.
            result.update(status="failed", exit_code=23)
            result["original_attempt"] = m.completed_attempt(first, first / "source", source, name, result)
            m.save(first, source)
            path = first / "attempts" / (result["original_attempt"]["id"] + ".json")
            path.write_bytes(path.read_bytes() + b" ")
            with self.assertRaises(ValueError):
                m.load_bound(first)

    def test_reviewed_receipt_transfer_retains_old_identity_and_strict_import(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            first, second, name, declaration, review = self.transfer_fixture(Path(temporary))
            old_receipt = (first / "receipt.json").read_bytes()
            with self.assertRaises(ValueError):
                m.import_evidence(second, first, [name])
            self.assertEqual(m.transfer_evidence(second, first, name, declaration), 0)
            _, target = m.load_bound(second)
            result = target["checks"][name]
            self.assertNotEqual(result["evidence_transfer"]["tested"]["runtime_sha256"], target["runtime_sha256"])
            self.assertEqual(result["evidence_transfer"]["target"], review["target"])
            self.assertEqual(result["execution"], "inherited")
            self.assertEqual(target["coverage"]["inherited"], [name])
            self.assertNotIn(name, target["coverage"]["executed"])
            self.assertEqual(target["checks"]["compatibility"]["status"], "pending")
            self.assertEqual((first / "receipt.json").read_bytes(), old_receipt)
            for filename in result["evidence_files"].values():
                self.assertEqual((second / filename).stat().st_mode & 0o777, 0o600)
            result["evidence_transfer"]["actual_command"] = ["wrong-command"]
            m.save(second, target)
            with self.assertRaises(ValueError):
                m.load_bound(second)

    def test_ordinary_import_rejects_reviewed_transfer_before_batch_writes(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            first, second, name, declaration, _ = self.transfer_fixture(directory)
            self.assertEqual(m.transfer_evidence(second, first, name, declaration), 0)
            source_root, source = m.load_bound(second)
            executed = "profile:sample/two"
            command = m.commands(source_root, "test", source["profiles"])[executed]
            source["checks"][executed] = m.execute(executed, command, source_root, second, m.clean_environment(), 1)
            m.save(second, source)
            third = directory / "third"
            prepare_fixture(directory / "checkout", third)
            before = {path.name: path.read_bytes() for path in third.iterdir() if path.is_file()}
            with self.assertRaisesRegex(ValueError, "cannot chain reviewed evidence transfers"):
                m.import_evidence(third, second, [executed, name])
            self.assertEqual({path.name: path.read_bytes() for path in third.iterdir() if path.is_file()}, before)
            _, target = m.load_bound(third)
            self.assertEqual(target["checks"][name]["status"], "pending")
            self.assertEqual(target["checks"][executed]["status"], "pending")
            self.assertEqual(m.import_evidence(third, second, [executed]), 0)
            _, target = m.load_bound(third)
            self.assertEqual(target["checks"][executed]["status"], "passed")

    def test_reviewed_transfer_rejects_missing_authorization_binding_and_original_pass(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            first, second, name, declaration, review = self.transfer_fixture(Path(temporary))
            before = (second / "receipt.json").read_bytes()
            for change in (lambda r: r["review"].update(authorization_reference=""),
                           lambda r: r.update(schema_version=True),
                           lambda r: r["review"].update(unchanged_scope=""),
                           lambda r: r["target"].update(runtime_sha256="f" * 64),
                           lambda r: r.update(check="compatibility")):
                invalid = copy.deepcopy(review)
                change(invalid)
                declaration.write_text(json.dumps(invalid))
                with self.assertRaises(ValueError):
                    m.transfer_evidence(second, first, name, declaration)
                self.assertEqual((second / "receipt.json").read_bytes(), before)
            _, old = m.load_bound(first)
            declaration.write_text(json.dumps(review)[:-1] + ', "check": "verify"}')
            with self.assertRaisesRegex(ValueError, "duplicate"):
                m.transfer_evidence(second, first, name, declaration)
            original = copy.deepcopy(old["checks"][name])
            for status, code in (("failed", 1), ("interrupted", -15), ("pending", None), ("passed", 1), ("passed", True)):
                old["checks"][name] = {**original, "status": status, "exit_code": code}
                m.save(first, old)
                review["source_receipt_sha256"] = m.digest(first / "receipt.json")
                declaration.write_text(json.dumps(review))
                with self.assertRaises(ValueError):
                    m.transfer_evidence(second, first, name, declaration)
                self.assertEqual((second / "receipt.json").read_bytes(), before)

    def test_standalone_transfer_requires_original_complete_native_and_controller_evidence(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            first, second, name, declaration, review = self.transfer_fixture(Path(temporary), standalone=True)
            before = (second / "receipt.json").read_bytes()
            for role, mutate in (("native", lambda r: r.update(exit_code=1)),
                                 ("native", lambda r: r.update(session_id=123)),
                                 ("launch", lambda r: r["argv"].__setitem__(-4, "foreign.sh"))):
                path = Path(review["standalone"][role]["path"])
                original = path.read_bytes()
                invalid = json.loads(original)
                mutate(invalid)
                path.write_text(json.dumps(invalid))
                review["standalone"][role]["sha256"] = m.digest(path)
                declaration.write_text(json.dumps(review))
                with self.assertRaises(ValueError):
                    m.transfer_evidence(second, first, name, declaration)
                self.assertEqual((second / "receipt.json").read_bytes(), before)
                path.write_bytes(original)
                review["standalone"][role]["sha256"] = m.digest(path)
            log = Path(review["standalone"]["log"]["path"])
            original_log = log.read_bytes()
            log.write_text("incomplete controller\n")
            review["standalone"]["log"]["sha256"] = m.digest(log)
            declaration.write_text(json.dumps(review))
            with self.assertRaises(ValueError):
                m.transfer_evidence(second, first, name, declaration)
            log.write_bytes(original_log.replace(b"cleaned vm=1 exit_code=0", b"cleaned vm=1 exit_code=1"))
            review["standalone"]["log"]["sha256"] = m.digest(log)
            declaration.write_text(json.dumps(review))
            with self.assertRaises(ValueError):
                m.transfer_evidence(second, first, name, declaration)
            log.write_bytes(original_log)
            review["standalone"]["log"]["sha256"] = m.digest(log)
            declaration.write_text(json.dumps(review))
            self.assertEqual(m.transfer_evidence(second, first, name, declaration), 0)
            _, target = m.load_bound(second)
            result = target["checks"][name]
            self.assertIsNone(result["duration_seconds"])
            self.assertIsNone(result["execution_environment"])
            self.assertEqual(result["evidence_transfer"]["launched_at_utc"], "2026-01-01T00:00:00+00:00")
            self.assertEqual(result["environments"][0]["base_fingerprint"], "a" * 64)
            self.assertEqual(json.loads((first / "receipt.json").read_text())["checks"][name]["status"], "pending")
            (second / result["evidence_files"]["native"]).write_text("tampered")
            with self.assertRaises(ValueError):
                m.load_bound(second)

    def test_standalone_direct_controller_keeps_optional_phases_unknown(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            first, second, name, declaration, review = self.transfer_fixture(Path(temporary), standalone=True)
            old_receipt = (first / "receipt.json").read_bytes()
            before = (second / "receipt.json").read_bytes()
            log, launch = Path(review["standalone"]["log"]["path"]), Path(review["standalone"]["launch"]["path"])
            record = partial(lease_record, slot=2)
            nested = "E2E lease: yard=nested project=p run=fedcba98 purpose=t slot=slot-003 type=android-test vms=1 base=" + "b" * 64 + "\n"
            direct = (clean_lease(vms=2, staged=(1, 2)).replace(record("cleaned vm=1 exit_code=0"), nested + record("cleaned vm=1 exit_code=0"))
                + "sample_source_bundle_sha256=" + review["tested"]["candidate_bundle_sha256"] + " base_fingerprint=" + "a" * 64 + " lane=one\n")
            second_lease = clean_lease(run="0123abce").replace(record("cleaned vm=1 exit_code=0", run="0123abce"), "")
            def write(text, argv=None):
                log.write_text(text)
                review["standalone"]["log"]["sha256"] = m.digest(log)
                if argv is not None:
                    launch.write_text(json.dumps(dict(json.loads(launch.read_text()), argv=argv)))
                    review["standalone"]["launch"]["sha256"] = m.digest(launch)
                declaration.write_text(json.dumps(review))
            argv = json.loads(launch.read_text())["argv"]
            for label, invalid, launcher, reason in (
                    ("staged VM without cleanup", LANE_HEADER + direct.replace(record("cleaned vm=2 exit_code=0"), ""), argv, "staged VM2 has no confirmed"),
                    ("failed guest cleanup", LANE_HEADER + direct.replace("cleaned vm=2 exit_code=0", "cleaned vm=2 exit_code=3"), argv, "guest cleanup of VM2 exited 3"),
                    ("no release", LANE_HEADER + direct.replace(record("release exit_code=0"), ""), argv, "no confirmed release"),
                    ("final typed refusal", LANE_HEADER + direct + record("request", run="0123abce") + record("refused resource=memory", run="0123abce"), argv, "refused for memory"),
                    ("release for another slot", LANE_HEADER + direct.replace(record("release exit_code=0"), lease_record("release exit_code=0", slot=3)), argv, "not the lane slot"),
                    ("second lease without cleanup", LANE_HEADER + direct + second_lease, argv, "staged VM1 has no confirmed"),
                    ("records of another lane", LANE_HEADER + direct.replace(FIXTURE_LANE, "f" * 32), argv, "completed no lease"),
                    # r4: the header is required and must name the launcher's lane.
                    ("log without a lane header", direct, argv, "no lane header"),
                    ("header of another lane", LANE_HEADER.replace(FIXTURE_LANE, "f" * 32) + direct, argv, "differs from the log header"),
                    ("launcher without a lane ID", LANE_HEADER + direct, [value for value in argv if not value.startswith("SUBYARD_E2E_LANE=")], "assigns no SUBYARD_E2E_LANE")):
                with self.subTest(label):
                    write(invalid, launcher)
                    with self.assertRaisesRegex(ValueError, reason):
                        m.transfer_evidence(second, first, name, declaration)
                    self.assertEqual((second / "receipt.json").read_bytes(), before)
            # r4: untagged phase output never changes the verdict: P0's expected guest exit 23, a guest's
            # own failed cleanup, failed fixture phases and markers, and no cleanup/release end.
            noise = ("E2E_PHASE phase=guest state=end duration_seconds=1 exit_code=23 vm=1\n"
                     "E2E_PHASE phase=guest-cleanup state=end duration_seconds=1 exit_code=1 vm=2\n"
                     "E2E_PHASE phase=guest-cleanup state=end duration_seconds=1 exit_code=3\n"
                     "E2E_PHASE phase=fixture/sample state=end duration_seconds=1 exit_code=1\n  [fail] phase=sample\n")
            # A typed capacity refusal before the lease is recovered, as it is for a collected result.
            write(LANE_HEADER + "E2E_PHASE phase=allocation state=end duration_seconds=1 exit_code=4\n" + record("request", run="0123abce")
                  + record("refused resource=memory", run="0123abce") + direct.replace(nested, nested + noise), argv)
            self.assertEqual(m.transfer_evidence(second, first, name, declaration), 0)
            _, target = m.load_bound(second)
            result = target["checks"][name]
            self.assertEqual(result["execution"], "inherited")
            # The nested guest client's grant is not an environment of this lane.
            self.assertEqual(result["environments"], [{"type": "subyard-pair", "vm_count": 2, "base_fingerprint": "a" * 64}])
            self.assertIsNone(result["duration_seconds"])
            self.assertNotIn("phases", result)
            self.assertEqual((first / "receipt.json").read_bytes(), old_receipt)
            # r4: a changed hash-bound artifact is a provenance error, never a PASS to rerun.
            copied = second / result["evidence_files"]["launch"]
            copied.write_text("{}")
            with self.assertRaisesRegex(ValueError, "artifact changed"):
                m.load_bound(second, context={})

    def test_retained_launcher_with_another_lane_id_is_rerun(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            first, second, name, declaration, review = self.transfer_fixture(Path(temporary), standalone=True)
            launch = Path(review["standalone"]["launch"]["path"])
            argv = [("SUBYARD_E2E_LANE=" + "f" * 32 if value.startswith("SUBYARD_E2E_LANE=") else value)
                    for value in json.loads(launch.read_text())["argv"]]
            launch.write_text(json.dumps(dict(json.loads(launch.read_text()), argv=argv)))
            review["standalone"]["launch"]["sha256"] = m.digest(launch)
            declaration.write_text(json.dumps(review))
            # r5: an earlier collector committed this transfer without comparing launcher and header.
            reader = m.lane_evidence
            with patch.object(m, "lane_evidence", side_effect=lambda log, slot, declared=None: reader(log, slot)):
                self.assertEqual(m.transfer_evidence(second, first, name, declaration), 0)
            _, loaded = m.load_bound(second, context={"attempts": {}})
            self.assertEqual((loaded["checks"][name]["status"], loaded["checks"][name]["reason"]),
                             ("failed", "the launcher lane ID differs from the log header"))

    def raw_standalone_fixture(self, directory):
        first, second, name, declaration, review = self.transfer_fixture(directory, standalone=True)
        launch_path = Path(review["standalone"]["launch"]["path"])
        launch = json.loads(launch_path.read_text())
        launch = {"cwd": launch["cwd"], "argv": launch["argv"],
                  "started_at": "2026-01-01T00:00:00+00:00", "started_monotonic": 123.5}
        launch_path.write_text(json.dumps(launch))
        review["standalone"]["launch"]["sha256"] = m.digest(launch_path)
        declaration.write_text(json.dumps(review))
        return first, second, name, declaration, review

    def test_raw_standalone_launch_binds_original_bundle_without_rewriting_evidence(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            first, second, name, declaration, review = self.raw_standalone_fixture(directory)
            originals = {role: Path(item["path"]).read_bytes() for role, item in review["standalone"].items()}
            receipt = (first / "receipt.json").read_bytes()
            self.assertEqual(m.transfer_evidence(second, first, name, declaration), 0)
            _, target = m.load_bound(second)
            result = target["checks"][name]
            self.assertEqual((result["status"], result["exit_code"], result["execution"]), ("passed", 0, "inherited"))
            self.assertIsNone(result["duration_seconds"])
            self.assertIsNone(result["execution_environment"])
            self.assertEqual(result["evidence_transfer"]["launched_at_utc"], "2026-01-01T00:00:00+00:00")
            self.assertEqual((first / "receipt.json").read_bytes(), receipt)
            for role, original in originals.items():
                self.assertEqual(Path(review["standalone"][role]["path"]).read_bytes(), original)
                self.assertEqual((second / result["evidence_files"][role]).read_bytes(), original)
            first.rename(directory / "retired-original")
            self.assertEqual(m.load_bound(second)[1]["checks"][name], result)
            copied = second / result["evidence_files"]["launch"]
            data = json.loads(copied.read_text())
            data["started_at"] = "not-a-time"
            copied.write_text(json.dumps(data))
            with self.assertRaises(ValueError):
                m.load_bound(second)

    def test_raw_standalone_launch_rejects_malformed_binding_time_transport_and_native(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            first, second, name, declaration, review = self.raw_standalone_fixture(Path(temporary))
            files = {role: Path(item["path"]) for role, item in review["standalone"].items()}
            launch = json.loads(files["launch"].read_text())
            native = json.loads(files["native"].read_text())
            before = (second / "receipt.json").read_bytes()
            for change in ("partial-rich", "bad-source", "bad-runtime", "bad-bundle", "bad-script", "cwd", "wrapper", "hash", "path", "env", "command", "slot", "lane", "missing-time", "bad-time", "naive-time", "clock", "contradictory-time", "failed", "nonterminal"):
                invalid_launch, invalid_native = copy.deepcopy(launch), copy.deepcopy(native)
                if change in ("partial-rich", "bad-source", "bad-runtime", "bad-bundle", "bad-script"):
                    if change == "partial-rich":
                        invalid_launch["source_fingerprint"] = review["tested"]["source_fingerprint"]
                    else:
                        invalid_launch.update(source_fingerprint=review["tested"]["source_fingerprint"],
                            runtime_sha256=review["tested"]["runtime_sha256"], bundle_sha256=review["tested"]["candidate_bundle_sha256"],
                            acceptance_script_sha256=m.digest(first / "source" / launch["argv"][11]))
                        key = {"bad-source": "source_fingerprint", "bad-runtime": "runtime_sha256", "bad-bundle": "bundle_sha256", "bad-script": "acceptance_script_sha256"}[change]
                        invalid_launch[key] = None
                elif change == "cwd":
                    invalid_launch["cwd"] = str(second / "source")
                elif change in ("wrapper", "hash", "path", "env", "command", "slot", "lane"):
                    index, value = {"wrapper": (0, "sh"), "hash": (8, "SUBYARD_E2E_CANDIDATE_SHA256=" + "f" * 64),
                        "path": (7, "SUBYARD_E2E_CANDIDATE_BUNDLE=/wrong/bundle"), "env": (6, "OTHER=/wrong"),
                        "command": (11, "foreign.sh"), "slot": (-1, "0"), "lane": (9, "SUBYARD_E2E_LANE=short")}[change]
                    invalid_launch["argv"][index] = value
                elif change == "missing-time":
                    del invalid_launch["started_at"]
                elif change in ("bad-time", "naive-time", "clock", "contradictory-time"):
                    key, value = {"bad-time": ("started_at", "not-a-time"), "naive-time": ("started_at", "2026-01-01T00:00:00"),
                        "clock": ("started_monotonic", "unknown"), "contradictory-time": ("launched_at_utc", "2026-01-02T00:00:00+00:00")}[change]
                    invalid_launch[key] = value
                else:
                    invalid_native.update({"exit_code": 1} if change == "failed" else {"session_id": 123})
                files["launch"].write_text(json.dumps(invalid_launch))
                files["native"].write_text(json.dumps(invalid_native))
                for role in ("launch", "native"):
                    review["standalone"][role]["sha256"] = m.digest(files[role])
                declaration.write_text(json.dumps(review))
                with self.subTest(change=change), self.assertRaises(ValueError):
                    m.transfer_evidence(second, first, name, declaration)
                self.assertEqual((second / "receipt.json").read_bytes(), before)

    def test_raw_standalone_launch_refuses_checksum_consistent_but_different_bundle(self):
        for change in ("source", "mode", "runtime", "metadata", "extra"):
            with self.subTest(change=change), tempfile.TemporaryDirectory(dir="/tmp") as temporary:
                directory = Path(temporary)
                first, second, name, declaration, review = self.raw_standalone_fixture(directory)
                _, receipt = m.load_bound(first)
                bundle = first / "candidate-bundle.tar.gz"
                replacement = directory / "changed-bundle.tar.gz"
                selected = {"source": "config/profiles/sample/tests/e2e/acceptance.sh", "mode": "config/profiles/sample/tests/e2e/acceptance.sh",
                    "runtime": ".subyard-acceptance/release/" + receipt["runtime_file"], "metadata": ".subyard-acceptance/candidate.json"}.get(change)
                with tarfile.open(bundle, "r:gz") as original, tarfile.open(replacement, "w:gz") as changed:
                    for member in original.getmembers():
                        data = original.extractfile(member).read()
                        member = copy.copy(member)
                        if member.name == selected:
                            if change == "mode":
                                member.mode ^= 0o111
                            else:
                                data += b"tampered"
                                member.size = len(data)
                        changed.addfile(member, io.BytesIO(data))
                    if change == "extra":
                        member = tarfile.TarInfo("unbound-source.txt")
                        member.mode, member.size = 0o644, 4
                        changed.addfile(member, io.BytesIO(b"oops"))
                replacement.replace(bundle)
                receipt["candidate_bundle_sha256"] = m.digest(bundle)
                m.save(first, receipt)
                review["tested"] = m.transfer_candidate(receipt)
                review["source_receipt_sha256"] = m.digest(first / "receipt.json")
                launch_path = Path(review["standalone"]["launch"]["path"])
                launch = json.loads(launch_path.read_text())
                launch["argv"][8] = "SUBYARD_E2E_CANDIDATE_SHA256=" + receipt["candidate_bundle_sha256"]
                launch_path.write_text(json.dumps(launch))
                review["standalone"]["launch"]["sha256"] = m.digest(launch_path)
                declaration.write_text(json.dumps(review))
                before = (second / "receipt.json").read_bytes()
                with self.assertRaisesRegex(ValueError, "tested bundle"):
                    m.transfer_evidence(second, first, name, declaration)
                self.assertEqual((second / "receipt.json").read_bytes(), before)

    def test_raw_standalone_bundle_bounds_directory_members(self):
        for change in ("ancestor", "unowned", "duplicate"):
            with self.subTest(change=change), tempfile.TemporaryDirectory(dir="/tmp") as temporary:
                directory = Path(temporary)
                first, second, name, declaration, review = self.raw_standalone_fixture(directory)
                _, receipt = m.load_bound(first)
                bundle, replacement = first / "candidate-bundle.tar.gz", directory / "changed-bundle.tar.gz"
                directories = (["config"] if change == "ancestor" else ["config", "config"]
                               if change == "duplicate" else [f"unowned-directory-{i}" for i in range(32)])
                with tarfile.open(bundle, "r:gz") as original, tarfile.open(replacement, "w:gz") as changed:
                    for path in directories:
                        member = tarfile.TarInfo(path)
                        member.type = tarfile.DIRTYPE
                        changed.addfile(member)
                    for member in original:
                        changed.addfile(member, original.extractfile(member))
                replacement.replace(bundle)
                receipt["candidate_bundle_sha256"] = m.digest(bundle)
                m.save(first, receipt)
                review["tested"] = m.transfer_candidate(receipt)
                review["source_receipt_sha256"] = m.digest(first / "receipt.json")
                launch_path = Path(review["standalone"]["launch"]["path"])
                launch = json.loads(launch_path.read_text())
                launch["argv"][8] = "SUBYARD_E2E_CANDIDATE_SHA256=" + receipt["candidate_bundle_sha256"]
                launch_path.write_text(json.dumps(launch))
                review["standalone"]["launch"]["sha256"] = m.digest(launch_path)
                declaration.write_text(json.dumps(review))
                before = (second / "receipt.json").read_bytes()
                with patch.object(m.tarfile.TarFile, "getmembers", side_effect=AssertionError("eager archive loading")):
                    if change == "ancestor":
                        self.assertEqual(m.transfer_evidence(second, first, name, declaration), 0)
                    else:
                        with self.assertRaisesRegex(ValueError, "unsafe standalone tested bundle member"):
                            m.transfer_evidence(second, first, name, declaration)
                        self.assertEqual((second / "receipt.json").read_bytes(), before)

    def test_rich_standalone_clock_validation_without_optional_timestamp(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            first, second, name, declaration, review = self.transfer_fixture(Path(temporary), standalone=True)
            source, receipt = m.load_bound(first)
            files = {role: Path(item["path"]) for role, item in review["standalone"].items()}
            launch = json.loads(files["launch"].read_text())
            del launch["launched_at_utc"]
            command = m.commands(source, "test", receipt["profiles"])[name]
            before = (second / "receipt.json").read_bytes()
            for clock in ("unknown", None, True, -1, float("inf"), float("nan")):
                files["launch"].write_text(json.dumps({**launch, "started_monotonic": clock}))
                review["standalone"]["launch"]["sha256"] = m.digest(files["launch"])
                declaration.write_text(json.dumps(review))
                with self.subTest(clock=clock), self.assertRaisesRegex(ValueError, "invalid standalone launch time"):
                    m.transfer_evidence(second, first, name, declaration)
                self.assertEqual((second / "receipt.json").read_bytes(), before)
            for valid in (launch, {**launch, "started_monotonic": 0}, {**launch, "started_monotonic": 123.5}):
                files["launch"].write_text(json.dumps(valid))
                self.assertIsNone(m.standalone_result(source, receipt, name, command, files)["launched_at_utc"])

    def test_prepare_uses_plain_sources_and_retains_only_needed_artifacts(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            checkout = directory / "checkout"
            for name in ("dev/agent-e2e.sh", "config/profiles/test-vms-client/skills/subyard-test-vms/client.sh", "scripts/lib/runtime.sh", "tests/helpers/source-files.sh"):
                target = checkout / name
                target.parent.mkdir(parents=True, exist_ok=True)
                shutil.copy2(root / name, target)
            (checkout / ".gitignore").write_text("/.build/\n/private/\n/.subyard-acceptance/\n")
            (checkout / "input.txt").write_text("current uncommitted input\n")
            (checkout / "private").mkdir()
            (checkout / "private/excluded.txt").write_text("excluded fixture\n")
            package = checkout / "dev/package-engine.sh"
            package.write_text('''#!/usr/bin/env bash
set -euo pipefail
[ "$1" = --output-dir ] && [ "$3" = --version ]
printf 'packaged candidate\\n' > "$2/subyard-$4-linux-ARCH.tar.gz"
'''.replace("ARCH", {"x86_64": "amd64", "aarch64": "arm64"}[m.platform.machine()]))
            output = checkout / ".build/acceptance"
            inventory = {"sample": {"kind": "runner", "path": "sample-acceptance.sh"}}
            check_output = m.subprocess.check_output
            def tool_output(command, **kwargs):
                if command == ["go", "version"]:
                    return "go version fixture"
                return check_output(command, **kwargs)
            with patch.object(m, "ROOT", checkout), \
                 patch.object(m, "profile_inventory", return_value=inventory), \
                 patch.object(m, "external_inventory", return_value={}), \
                 patch.object(m.subprocess, "check_output", side_effect=tool_output):
                m.prepare(output, "test")
                source, receipt = m.load_bound(output)
                self.assertEqual(source, output / "source")
                self.assertEqual((source / "input.txt").read_text(), "current uncommitted input\n")
                self.assertEqual({path.name for path in output.iterdir()},
                                 {"source", "candidate-bundle.tar.gz", "receipt.json", "events.jsonl", receipt["checks"]["package"]["log"]})
                self.assertEqual(output.stat().st_mode & 0o777, 0o700)
                for name in ("receipt.json", "events.jsonl", receipt["checks"]["package"]["log"], "candidate-bundle.tar.gz"):
                    self.assertEqual((output / name).stat().st_mode & 0o777, 0o600)
                self.assertFalse(list(source.rglob(".git")))
                self.assertFalse((source / "private").exists())
                with tarfile.open(output / "candidate-bundle.tar.gz") as archive:
                    names = set(archive.getnames())
                    self.assertIn("input.txt", names)
                    self.assertIn(".subyard-acceptance/candidate.json", names)
                    self.assertIn(".subyard-acceptance/release/" + receipt["runtime_file"], names)
                    self.assertFalse(any(".git" in Path(name).parts for name in names))
                    self.assertNotIn(".subyard-e2e-index", names)
                (source / "input.txt").write_text("changed after preparation\n")
                with self.assertRaisesRegex(ValueError, "frozen source fingerprint mismatch"):
                    m.load_bound(output)
                (source / "input.txt").write_text("current uncommitted input\n")
                runtime = source / ".subyard-acceptance/release" / receipt["runtime_file"]
                runtime.write_text("changed runtime\n")
                with self.assertRaisesRegex(ValueError, "candidate release assets changed"):
                    m.load_bound(output)

    def test_complete_status_requires_every_obligation(self):
        for check, external, expected in (
            ("pending", "passed", "incomplete"),
            ("passed", "not-run", "incomplete"),
            ("failed", "passed", "failed"),
            ("passed", "passed", "passed"),
        ):
            receipt = {"checks": {"verify": {"status": check}},
                       "external_obligations": {"x": {"status": external}}}
            m.update_result(receipt)
            self.assertEqual(receipt["result"], expected)

    def test_external_required_policy_and_optional_execution_status(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            checkout = fixture_checkout(Path(temporary))
            manifest = checkout / "config/profiles/sample/tests/e2e/external-obligations.json"
            declaration = {"id": "account", "description": "Live account check", "required_inputs": ["account"]}
            for required in (None, True, False):
                item = {**declaration, **({"required": required} if required is not None else {})}
                manifest.write_text(json.dumps({"schema_version": 1, "obligations": [item]}))
                inventory = m.external_inventory(checkout)
                self.assertEqual(inventory, {"sample:account": {**item, "status": "not-run"}})
                with patch.object(m, "ROOT", checkout), redirect_stdout(io.StringIO()), redirect_stderr(io.StringIO()):
                    report = m.preflight(only=["verify"])
                self.assertEqual(report["external_prerequisites"][0]["required"], required is not False)
                for status in ("not-run", "passed", "failed", "unknown", "pending"):
                    receipt = {"checks": {"verify": {"status": "passed"}},
                               "external_obligations": {"sample:account": {**item, "status": status}}}
                    m.update_result(receipt)
                    self.assertEqual(receipt["result"], "passed" if status == "passed" or
                                     status == "not-run" and required is False else "incomplete")
                    self.assertEqual(receipt["external_obligations"]["sample:account"]["status"], status)
            for required in (0, 1, "false", [], {}):
                manifest.write_text(json.dumps({"schema_version": 1, "obligations": [{**declaration, "required": required}]}))
                with self.subTest(required=required), self.assertRaises(ValueError):
                    m.external_inventory(checkout)

    def test_explicit_external_deferral_preserves_execution_and_candidate_binding(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            checkout = fixture_checkout(directory)
            manifest = checkout / "config/profiles/sample/tests/e2e/external-obligations.json"
            manifest.write_text(json.dumps({"schema_version": 1, "obligations": [
                {"id": "account", "description": "Authorized account acceptance", "required_inputs": ["account"]}]}))
            output = directory / "acceptance"
            _, receipt = prepare_fixture(checkout, output)
            for obligations, reason, authorization in (
                (["unknown"], "Unavailable external account", "operator-authorization-1"),
                (["verify"], "Unavailable external account", "operator-authorization-1"),
                (["sample:account", "sample:account"], "Unavailable external account", "operator-authorization-1"),
                (["sample:account"], " ", "operator-authorization-1"),
                (["sample:account"], "Unavailable external account", ""),
                (["sample:account"], "Unavailable\naccount", "operator-authorization-1"),
            ):
                before = (output / "receipt.json").read_bytes()
                with self.assertRaises(ValueError):
                    m.defer_external(output, obligations, reason, authorization)
                self.assertEqual((output / "receipt.json").read_bytes(), before)
            self.assertEqual(m.defer_external(output, ["sample:account"],
                "Unavailable external account", "operator-authorization-1"), 0)
            _, receipt = m.load_bound(output)
            external = receipt["external_obligations"]["sample:account"]
            self.assertEqual(external["status"], "not-run")
            self.assertNotIn("evidence_sha256", external)
            self.assertEqual(external["deferral"]["candidate_sha256"], m.deferral_candidate_sha256(receipt))
            self.assertEqual(receipt["checks"]["verify"]["status"], "pending")
            self.assertEqual(receipt["result"], "incomplete")
            with self.assertRaisesRegex(ValueError, "already recorded"):
                m.defer_external(output, ["sample:account"], "Another reason", "operator-authorization-1")
            external["deferral"]["candidate_sha256"] = "f" * 64
            m.save(output, receipt)
            with self.assertRaisesRegex(ValueError, "candidate binding"):
                m.load_bound(output)
            external["deferral"]["candidate_sha256"] = m.deferral_candidate_sha256(receipt)
            external["status"] = "failed"
            m.save(output, receipt)
            with self.assertRaisesRegex(ValueError, "deferral"):
                m.load_bound(output)
            del external["deferral"]
            m.save(output, receipt)
            with self.assertRaisesRegex(ValueError, "deferral"):
                m.defer_external(output, ["sample:account"], "Unavailable external account", "operator-authorization-1")

    def test_transport_and_capacity_defaults_are_scoped_to_physical_controllers(self):
        # This scheduler/reporting fixture supplies synthetic receipts; immutable evidence has separate real fixtures.
        self.enterContext(patch.object(m, "completed_attempt", return_value={"id": "a" * 32, "sha256": "b" * 64}))
        for capacity_wait in (None, "7s"):
            with self.subTest(capacity_wait=capacity_wait), tempfile.TemporaryDirectory(dir="/tmp") as temporary:
                output = Path(temporary)
                root = output / "source"
                receipt = {"version": "test", "source_fingerprint": "a" * 64, "profiles": {},
                           "candidate_bundle_sha256": "b" * 64, "external_obligations": {},
                           "checks": {name: {"status": "pending"} for name in ("verify", "profile:sample")}}
                observed = {}
                def execute(name, command, root, output, environment, slot=None):
                    observed[name] = dict(environment)
                    return {"status": "passed", "exit_code": 0}
                with patch.object(m, "load_bound", return_value=(root, receipt)), \
                     patch.object(m, "commands", return_value={"verify": ["true"], "profile:sample": ["true"]}), \
                     patch.object(m, "source_fingerprint", return_value="a" * 64), \
                     patch.object(m, "execute", side_effect=execute), \
                     patch.dict(os.environ, {"SUBYARD_E2E_CANDIDATE_BUNDLE": "ambient",
                                             "SUBYARD_E2E_CONTROLLER_WORKSPACE": "ambient"}):
                    if capacity_wait is None:
                        os.environ.pop("SUBYARD_E2E_CAPACITY_WAIT", None)
                    else:
                        os.environ["SUBYARD_E2E_CAPACITY_WAIT"] = capacity_wait
                    self.assertEqual(m.run_checks(output, [1], [], False, with_vms=True), 0)
                self.assertNotIn("SUBYARD_E2E_CANDIDATE_BUNDLE", set(observed["verify"]))
                self.assertNotIn("SUBYARD_E2E_CONTROLLER_WORKSPACE", set(observed["verify"]))
                self.assertNotIn("SUBYARD_E2E_CAPACITY_WAIT", set(observed["verify"]))
                self.assertEqual(observed["profile:sample"]["SUBYARD_E2E_CAPACITY_WAIT"], capacity_wait or m.LIVE_CAPACITY_WAIT)
                self.assertEqual(observed["profile:sample"]["SUBYARD_E2E_CONTROLLER_WORKSPACE"], str(m.ROOT))
                self.assertEqual(observed["profile:sample"]["SUBYARD_E2E_CANDIDATE_BUNDLE"],
                                 str(output / "candidate-bundle.tar.gz"))

    def test_lane_inventory_family_exact_selection_and_complete_aggregate(self):
        with tempfile.TemporaryDirectory() as temporary:
            checkout = fixture_checkout(Path(temporary))
            inventory = m.profile_inventory(checkout)
            checks = m.commands(checkout, "test", inventory)
            self.assertEqual(list(checks)[-3:], ["profile:sample/one", "profile:sample/two", "profile:peer"])
            self.assertEqual(m.select_checks(checks, ["profile:sample"]), {"profile:sample/one", "profile:sample/two"})
            self.assertEqual(m.select_checks(checks, ["profile:sample/two"]), {"profile:sample/two"})
            receipt = {"profiles": inventory, "external_obligations": {},
                       "checks": {name: {"status": "passed"} for name in checks}}
            receipt["checks"]["profile:sample/two"]["status"] = "pending"
            m.update_result(receipt)
            self.assertEqual(receipt["profile_results"]["sample"], "incomplete")
            self.assertEqual(receipt["result"], "incomplete")
            receipt["checks"]["profile:sample/two"]["status"] = "passed"
            m.update_result(receipt)
            self.assertEqual(receipt["profile_results"]["sample"], "passed")
            self.assertEqual(receipt["result"], "passed")
            manifest = checkout / "config/profiles/sample/tests/e2e/acceptance-lanes.json"
            manifest.write_text(json.dumps({"schema_version": 1, "lanes": [{"id": "one", "arguments": ["--slot", "2"]}]}))
            with self.assertRaisesRegex(ValueError, "invalid or duplicate"):
                m.profile_inventory(checkout)

    def test_catalog_placement(self):
        self.assertEqual(m.resolve_tier({}), "vm")
        for tier in m.TIERS:
            self.assertEqual(m.resolve_tier({"tier": tier}), tier)
            self.assertEqual(m.resolve_tier({"tier": tier}, "full"), "vm")
        for entry in ({"tier": "system-container", "lease": {"type": "android-test"}}, {"tier": "lxc"}, {"needs": "kvm"}, {"needs": ["unknown"]},
                      {"tier": "runner", "needs": ["reboot"]}, {"tier": "system-container", "needs": ["kvm"]},
                      {"tier_reason": ""}, {"tier_reason": "two\nlines"}, {"tier_reason": True},
                      {"tier_reason": "needs-unlisted-capability"}):
            with self.assertRaises(ValueError):
                m.resolve_tier(entry)
        with tempfile.TemporaryDirectory() as temporary:
            checkout = fixture_checkout(Path(temporary))
            p = checkout / "config/profiles/sample/tests/e2e/acceptance-lanes.json"
            manifest = json.loads(p.read_text())
            manifest["tier"] = "system-container"
            manifest["lanes"][0]["tier"] = "runner"
            manifest["lanes"][0]["tier_reason"] = "needs-idmap-shift"
            p.write_text(json.dumps(manifest))
            declarations = m.check_declarations(checkout, m.profile_inventory(checkout))
            self.assertEqual(m.resolve_tier(declarations["profile:sample/one"]), "runner")
            self.assertEqual(declarations["profile:sample/one"]["tier_reason"], "needs-idmap-shift")
            self.assertEqual(m.resolve_tier(declarations["profile:sample/two"]), "system-container")
            manifest["lanes"][0]["tier_reason"] = "needs-unlisted-capability"
            p.write_text(json.dumps(manifest))
            with self.assertRaisesRegex(ValueError, "unknown tier_reason code"):
                m.profile_inventory(checkout)
            manifest["lanes"][0]["tier_reason"] = "needs-idmap-shift"
            manifest["lanes"][1]["needs"] = ["bogus"]
            p.write_text(json.dumps(manifest))
            with self.assertRaisesRegex(ValueError, "needs"):
                m.profile_inventory(checkout)

    def test_periodic_only_lane_is_never_a_release_check(self):
        with tempfile.TemporaryDirectory() as temporary:
            checkout = fixture_checkout(Path(temporary))
            manifest = checkout / "config/profiles/sample/tests/e2e/acceptance-lanes.json"
            lanes = json.loads(manifest.read_text())
            lanes["lanes"].append({"id": "history", "arguments": ["--lane", "history"], "periodic_only": True})
            manifest.write_text(json.dumps(lanes))
            inventory = m.profile_inventory(checkout)
            self.assertNotIn("profile:sample/history", m.commands(checkout, "test", inventory))
            self.assertEqual(m.select_checks(m.commands(checkout, "test", inventory), ["profile:sample"]),
                             {"profile:sample/one", "profile:sample/two"})
            self.assertEqual(m.commands(checkout, "test", inventory, periodic=True)["profile:sample/history"],
                             ["bash", inventory["sample"]["path"], "--lane", "history"])
            for value in (False, "true", 1):
                lanes["lanes"][-1]["periodic_only"] = value
                manifest.write_text(json.dumps(lanes))
                with self.assertRaisesRegex(ValueError, "invalid or duplicate"):
                    m.profile_inventory(checkout)

    def test_preflight_does_not_package_allocate_authenticate_or_write(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            checkout = fixture_checkout(directory)
            obligation = checkout / "config/profiles/sample/tests/e2e/external-obligations.json"
            obligation.write_text(json.dumps({"schema_version": 1, "obligations": [{"id": "account",
                "description": "Authorized account acceptance", "required_inputs": ["authorized account"]}]}))
            before = set(checkout.rglob("*"))
            status = directory / "status.json"
            readiness = directory / "readiness.json"
            readiness.write_text('{"sample:account":"available"}')
            status.write_text(json.dumps({"schema_version": 1, "status": "ok", "private": "do-not-export",
                "pool": {"slots": [{"slot_id": "slot-1", "state": "available", "credential": "do-not-export"}]},
                "resources": {"memory": {"available_bytes": 42, "unknown": "do-not-export"},
                              "storage": {"physical_free_bytes": 100}}}))
            inventory = m.profile_inventory(checkout)
            with patch.object(m, "ROOT", checkout), patch.object(m, "execute", side_effect=AssertionError("execution")), \
                 patch.object(m, "bundle", side_effect=AssertionError("packaging")), \
                 patch.object(m, "profile_inventory", return_value=inventory), \
                 patch.object(m.subprocess, "run", side_effect=AssertionError("mutation/authentication")), \
                 redirect_stdout(io.StringIO()):
                report = m.preflight(only=["profile:sample"], exclude=["profile:sample/two"], broker_status=status,
                                     external_readiness=readiness)
            self.assertEqual(before, set(checkout.rglob("*")))
            self.assertIn("profile:sample/two", report["pending"])
            excluded = next(item for item in report["checks"] if item["id"] == "profile:sample/two")
            self.assertTrue(excluded["excluded"])
            self.assertEqual(excluded["status"], "pending")
            self.assertNotIn("do-not-export", json.dumps(report))
            self.assertEqual(report["broker"]["memory"]["available_bytes"], 42)
            self.assertEqual(report["capacity_summary"]["planning"], "unknown")
            self.assertIsNone(report["capacity_summary"]["observed_at"])
            self.assertIsNone(report["capacity_summary"]["headroom_bytes"]["memory"])
            self.assertIn("GitHub CI", report["architecture_responsibility"]["arm64"])
            self.assertEqual(report["external_prerequisites"][0]["readiness"], "available")
            self.assertEqual(report["external_prerequisites"][0]["status"], "not-run")
            readiness.write_text('{"sample:account":"passed"}')
            with patch.object(m, "ROOT", checkout), self.assertRaisesRegex(ValueError, "invalid external readiness"):
                m.preflight(external_readiness=readiness)

    def test_capacity_planning_complete_incomplete_legacy_and_observation_freshness(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            checkout = fixture_checkout(directory)
            status = directory / "status.json"
            value = {"schema_version": 1, "status": "ok", "private": "do-not-export",
                "pool": {"slots": [{"slot_id": "slot-001", "state": "available",
                    "environment": {"type": "subyard-pair", "credential": "do-not-export"}}]},
                "resources": {"memory": {"available_bytes": 1000},
                    "storage": {"physical_free_bytes": 2000, "budget_used_bytes": 100},
                    "budgets": {"memory_reserve_bytes": 100, "disk_reserve_bytes": 200, "disk_bytes": 0},
                    "slots": [{"remaining_memory_growth_bytes": 300, "remaining_disk_growth_bytes": 400}],
                    "builder": {"reserved_memory_bytes": 50, "reserved_disk_peak_bytes": 60}}}
            inventory = m.profile_inventory(checkout)
            def inspect(only=("profile:sample",), prerequisites="managed-environment"):
                status.write_text(json.dumps(value))
                compact = io.StringIO()
                with patch.object(m, "ROOT", checkout), patch.object(m, "profile_inventory", return_value=inventory), \
                     patch.object(m, "execute", side_effect=AssertionError("execution")), \
                     patch.object(m, "bundle", side_effect=AssertionError("packaging")), \
                     patch.object(m.subprocess, "run", side_effect=AssertionError("mutation/authentication")), \
                     redirect_stderr(compact), redirect_stdout(io.StringIO()):
                    report = m.preflight(only=only, broker_status=status, slots=[1], types=["subyard-pair"])
                self.assertEqual(len(compact.getvalue().splitlines()), 1)
                self.assertIn("CAPACITY slots=slot-001:", compact.getvalue())
                self.assertIn("types=subyard-pair", compact.getvalue())
                self.assertIn(f" prerequisites={prerequisites} ", compact.getvalue())
                self.assertNotIn("approved-slots", compact.getvalue())
                self.assertNotIn("do-not-export", compact.getvalue())
                return report
            before = set(checkout.rglob("*"))
            report = inspect()
            summary = report["capacity_summary"]
            self.assertEqual(summary["selected_slots"], [{"id": "slot-001", "state": "available", "type": "subyard-pair"}])
            self.assertEqual(summary["selected_types"], ["subyard-pair"])
            self.assertEqual(summary["headroom_bytes"], {"memory": 550, "disk": 1340})
            self.assertEqual(summary["planning"], "unknown")  # Positive headroom does not prove a request fits.
            self.assertIsNone(summary["observed_at"])
            self.assertIsNone(summary["age_seconds"])
            self.assertTrue(summary["prerequisites"]["physical"])
            self.assertNotIn("do-not-export", json.dumps(report))
            self.assertEqual(before, set(checkout.rglob("*")))
            value["pool"]["slots"][0]["environment"]["type"] = "do-not-export"
            self.assertNotIn("do-not-export", json.dumps(inspect()))
            value["pool"]["slots"][0]["environment"]["type"] = "subyard-pair"
            del value["resources"]["slots"][0]["remaining_memory_growth_bytes"]
            self.assertIsNone(inspect()["capacity_summary"]["headroom_bytes"]["memory"])
            value["resources"]["slots"][0]["remaining_memory_growth_bytes"] = 300
            value["resources"]["errors"] = ["legacy_reservation_unknown", "do-not-export"]
            self.assertEqual(inspect()["capacity_summary"]["headroom_bytes"], {"memory": None, "disk": None})
            del value["resources"]["errors"]
            measured_now = m.datetime(2026, 1, 1, 0, 1, tzinfo=m.timezone.utc)
            for observed, age, freshness in (("2026-01-01T00:00:00Z", 60, "supplied file snapshot"),
                ("2026-01-01T00:02:00Z", None, "unknown; observation timestamp is in the future"),
                ("2026-01-01T00:00:00", None, "unknown"), ("2026-99-01T00:00:00Z", None, "unknown"),
                ("0001-01-01T00:00:00+01:00", None, "unknown"),
                ("do-not-export", None, "unknown")):
                value["observed_at"] = observed
                with patch.object(m, "datetime", wraps=m.datetime) as clock:
                    clock.now.return_value = measured_now
                    summary = inspect()["capacity_summary"]
                self.assertEqual(summary["age_seconds"], age)
                self.assertIn(freshness, summary["freshness"])
                self.assertNotIn("do-not-export", json.dumps(summary))
                if observed == "2026-01-01T00:00:00Z":
                    self.assertEqual(summary["observed_at"], "2026-01-01T00:00:00+00:00")
            value["resources"]["memory"]["available_bytes"] = 100
            summary = inspect()["capacity_summary"]
            self.assertEqual(summary["planning"], "insufficient")
            self.assertEqual(summary["shortages"], ["memory headroom exhausted"])
            value["resources"]["memory"]["available_bytes"] = 1000
            value["pool"]["slots"][0]["state"] = "held"
            self.assertEqual(inspect()["capacity_summary"]["shortages"], ["slot-001: held"])
            local_summary = inspect(only=["verify"], prerequisites="none")["capacity_summary"]
            self.assertEqual(local_summary["planning"], "not-required")
            self.assertEqual(local_summary["shortages"], [])
            status.write_text(json.dumps(value))
            with patch.object(m, "ROOT", checkout), patch.object(m, "profile_inventory", return_value=inventory), \
                 patch.object(m, "execute", side_effect=AssertionError("execution")), \
                 patch.object(sys, "argv", ["acceptance", "preflight", "--broker-status", str(status),
                                          "--slots", "slot-1", "--types", "subyard-pair", "--with-vms"]), redirect_stdout(io.StringIO()):
                self.assertEqual(m.main(), 1)
            self.assertEqual(before, set(checkout.rglob("*")))

    def test_live_duration_order_preserves_local_gates_priorities_and_unknown_order(self):
        self.enterContext(patch.object(m, "completed_attempt", return_value={"id": "a" * 32, "sha256": "b" * 64}))
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            output = Path(temporary)
            names = ("verify", "p0-release-smoke", "vm:slow", "vm:fast", "vm:unknown",
                     "profile:sample/one", "profile:sample/two", "profile:sample/tie", "profile:sample/excluded")
            checks = {name: ["true"] for name in names}
            receipt = {"version": "test", "profiles": {}, "source_fingerprint": "a" * 64,
                       "candidate_bundle_sha256": "b" * 64, "external_obligations": {},
                       "checks": {name: {"status": "pending"} for name in names}}
            receipt["checks"]["vm:fast"] = {"status": "passed", "duration_seconds": 80}
            previous = [output / name for name in ("newer", "older")]
            for directory, durations in zip(previous, (
                {"p0-release-smoke": 10, "vm:slow": 600, "vm:fast": 8000, "profile:sample/one": 300,
                 "profile:sample/two": 1, "profile:sample/tie": 10, "profile:sample/excluded": 9000},
                {"vm:fast": 9000, "profile:sample/tie": 1000},
            )):
                directory.mkdir()
                (directory / "receipt.json").write_text(json.dumps({"checks": {
                    name: {"status": "passed", "duration_seconds": duration} for name, duration in durations.items()}}))
            started = []
            def execute(name, *args):
                started.append(name)
                return {"status": "passed", "exit_code": 0}
            with patch.object(m, "load_bound", return_value=(output / "source", receipt)), \
                 patch.object(m, "commands", return_value=checks), \
                 patch.object(m, "source_fingerprint", return_value="a" * 64), \
                 patch.object(m, "execute", side_effect=execute):
                self.assertEqual(m.run_checks(output, [1], [], True,
                    first=["profile:sample/two", "profile:sample/one"], exclude=["profile:sample/excluded"],
                    with_vms=True, previous=previous), 1)
            self.assertEqual(started, ["verify", "profile:sample/two", "profile:sample/one", "vm:slow", "vm:fast",
                                       "p0-release-smoke", "profile:sample/tie", "vm:unknown"])

    def test_duration_hints_ignore_incomplete_invalid_and_unreadable_history(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            output = Path(temporary)
            for value in ({"checks": {"vm:one": {"status": "passed", "duration_seconds": 7}}},
                          {"checks": []}, [], "invalid json"):
                (output / "receipt.json").write_text(value if isinstance(value, str) else json.dumps(value))
                for status, duration in (("blocked", 1800), ("failed", 9000), ("interrupted", 2000),
                                         ("passed", None), ("passed", True), ("passed", -1),
                                         ("passed", float("inf")), ("passed", float("nan"))):
                    receipt = {"checks": {"vm:one": {"status": status, "duration_seconds": duration}}}
                    expected = {"vm:one": 7} if isinstance(value, dict) and isinstance(value["checks"], dict) else {}
                    self.assertEqual(m.duration_estimates(receipt, [output / "missing", output]), expected)

    def test_first_order_dynamic_dispatch_resume_and_exclusions(self):
        # This scheduler/reporting fixture supplies synthetic receipts; immutable evidence has separate real fixtures.
        self.enterContext(patch.object(m, "completed_attempt", return_value={"id": "a" * 32, "sha256": "b" * 64}))
        with tempfile.TemporaryDirectory() as temporary:
            output = Path(temporary)
            checks = {name: ["true"] for name in ("verify", "compatibility", "p0-release-smoke", "profile:sample/one", "profile:sample/two", "profile:sample/three")}
            receipt = {"version": "test", "profiles": {}, "source_fingerprint": "a" * 64,
                       "candidate_bundle_sha256": "b" * 64, "external_obligations": {},
                       "checks": {name: {"status": "pending"} for name in checks}}
            started = []
            active = set()
            lock = threading.Lock()
            release_slow = threading.Event()
            def execute(name, command, root, output, env, slot=None):
                with lock:
                    self.assertNotIn(slot, active if slot else set())
                    if slot:
                        active.add(slot)
                    started.append((name, slot))
                if name == "profile:sample/one":
                    self.assertTrue(release_slow.wait(3))
                if name == "p0-release-smoke":
                    release_slow.set()
                with lock:
                    active.discard(slot)
                return {"status": "passed", "exit_code": 0}
            with patch.object(m, "load_bound", return_value=(output / "source", receipt)), \
                 patch.object(m, "commands", return_value=checks), \
                 patch.object(m, "source_fingerprint", return_value="a" * 64), \
                 patch.object(m, "execute", side_effect=execute):
                self.assertEqual(m.run_checks(output, [1, 2], [], False,
                    first=["profile:sample/one", "profile:sample/two"], exclude=["profile:sample/three"], with_vms=True), 1)
                self.assertEqual([name for name, slot in started[:2]], ["verify", "compatibility"])
                # The two first-order checks start concurrently, so only their set is ordered.
                self.assertEqual(sorted(name for name, slot in started[2:4]), ["profile:sample/one", "profile:sample/two"])
                self.assertEqual(started[4][0], "p0-release-smoke")
                slots_by_name = dict(started[2:])
                self.assertEqual(slots_by_name["profile:sample/two"], slots_by_name["p0-release-smoke"])
                started.clear()
                self.assertEqual(m.run_checks(output, [1], ["profile:sample"], False), 0)
                self.assertEqual(started, [("profile:sample/three", 1)])

    def test_native_failure_signal_timeout_and_cleanup_remain_distinct(self):
        with tempfile.TemporaryDirectory() as temporary:
            output = Path(temporary)
            script = output / "outcome.sh"
            for suffix, expected, termination, category in (
                ('exit 23', 23, 'exit', 'product'),
                ('exit 124', 124, 'timeout', 'timeout'),
                ('kill -TERM $$', -15, 'signal', 'product')):
                with self.subTest(suffix=suffix):
                    script.write_text("#!/bin/bash\n"
                        "printf 'E2E_PHASE phase=packing state=end duration_seconds=2 exit_code=0\\n'\n"
                        "printf 'E2E_BUDGET phase=guest-cleanup budget_seconds=120 grace_seconds=5 vm=1\\n'\n"
                        "printf 'E2E_RELEASE state=start duration_seconds=0 budget_seconds=180 grace_seconds=5 exit_code=0\\n'\n"
                        "printf 'E2E_RELEASE state=end duration_seconds=4 budget_seconds=180 grace_seconds=5 exit_code=7\\n'\n"
                        "printf 'E2E_PHASE phase=cleanup/release state=end duration_seconds=1 exit_code=3\\n'\n"
                        "printf 'E2E_FAILURE class=product\\n'\n" + suffix + "\n")
                    result = m.execute("native", ["bash", str(script)], output, output, m.clean_environment())
                    self.assertEqual(result['exit_code'], expected)
                    self.assertEqual(result['termination'], termination)
                    self.assertEqual(result['failure_class'], category)
                    self.assertEqual(result['last_completed_phase'], 'packing')
                    self.assertEqual(result['cleanup']['cleanup/release']['exit_code'], 3)
                    self.assertEqual(result['cleanup']['lease-release'], {'exit_code':7, 'duration_seconds':4})
                    self.assertEqual(result['phase_budgets']['guest-cleanup/vm1'], {'budget_seconds':120, 'grace_seconds':5})
                    self.assertEqual(result['phase_budgets']['lease-release'], {'budget_seconds':180, 'grace_seconds':5})

    def test_required_local_failure_blocks_every_live_allocation(self):
        # This scheduler/reporting fixture supplies synthetic receipts; immutable evidence has separate real fixtures.
        self.enterContext(patch.object(m, "completed_attempt", return_value={"id": "a" * 32, "sha256": "b" * 64}))
        with tempfile.TemporaryDirectory() as temporary:
            output = Path(temporary)
            checks = {name: ['true'] for name in ('verify', 'compatibility', 'p0-release-smoke', 'profile:sample')}
            receipt = {'version':'test', 'profiles':{}, 'external_obligations':{},
                       'checks':{name:{'status':'pending'} for name in checks}}
            m.update_result(receipt)  # save is patched; the stop summary reads the initial result.
            executed = []
            def execute(name, command, root, output, env, slot=None):
                self.assertIsNone(slot, 'local failure reached VM allocation')
                executed.append(name)
                return {'status':'failed', 'exit_code':23}
            with patch.object(m, 'load_bound', return_value=(output, receipt)), \
                 patch.object(m, 'commands', return_value=checks), patch.object(m, 'save'), \
                 patch.object(m, 'execute', side_effect=execute):
                self.assertEqual(m.run_checks(output, [1, 2], [], False, with_vms=True), 1)
            self.assertEqual(executed, ['verify'])

    def test_capacity_phase_heartbeat_and_interruption_evidence(self):
        with tempfile.TemporaryDirectory() as temporary:
            output = Path(temporary)
            script = output / "check.sh"
            # The lane's own client records its request and the final typed refusal with the lane ID.
            record = "record() { printf 'E2E_LEASE lane=%s run=%s slot=slot-001 event=%s\\n' \"$SUBYARD_E2E_LANE\" \"$@\"; }\n"
            script.write_text("#!/bin/bash\n" + record + "printf 'E2E_PHASE phase=allocation state=start duration_seconds=0 exit_code=0\\n'\n"
                              "record 0123abcd request\nrecord 0123abcd 'refused resource=memory'\nexit 4\n")
            m.STOP.clear()
            result = m.execute("profile:sample/one", ["bash", str(script)], output, output, m.clean_environment(), 1)
            self.assertEqual((result["status"], result["exit_code"], result["reason"]), ("blocked", 4, "capacity_memory"))
            self.assertEqual(result["log_sha256"], m.digest(output / result["log"]))
            script.write_text("#!/bin/bash\nprintf 'E2E_PHASE phase=guest state=start duration_seconds=0 exit_code=0 vm=1\\n'\nsleep 10\n")
            timer = threading.Timer(0.4, m.STOP.set)
            timer.start()
            try:
                with patch.object(m, "HEARTBEAT_SECONDS", 0.05):
                    result = m.execute("profile:sample/two", ["bash", str(script)], output, output, m.clean_environment(), 1)
            finally:
                timer.cancel()
                m.STOP.clear()
            self.assertEqual(result["status"], "interrupted")
            self.assertGreater(result["duration_seconds"], 0)
            self.assertNotEqual(result["exit_code"], 0)
            events = [json.loads(line) for line in (output / "events.jsonl").read_text().splitlines()]
            self.assertTrue(any(item["event"] == "heartbeat" for item in events))
            self.assertTrue(any(item["event"] == "controller-phase" and item["phase"] == "guest" and item["state"] == "start" for item in events))
            self.assertFalse(any(item["event"] == "controller-phase" and item["phase"] == "guest" and item["state"] == "end" for item in events))
            self.assertEqual(events[-1]["status"], "interrupted")
            # A later acquire of a multi-lease lane blocks on capacity after a clean release.
            clean = "record 0123abcd request\nrecord 0123abcd '" + GRANT + "'\nrecord 0123abcd 'release exit_code=0'\n"
            for following, expected in (("record 0123abce request\nrecord 0123abce 'refused resource=disk'\n", ("blocked", "capacity_disk")),
                                        ("record 0123abce request\nrecord 0123abce 'refused resource=slot state=provisioning'\n", ("blocked", "capacity_slot")),
                                        ("record 0123abce request\nrecord 0123abce 'refused resource=disk'\nrecord 0123abcf request\n",
                                         ("failed", "lease request ended without a grant or typed refusal")),
                                        ("", ("failed", "the lane completed no lease"))):
                script.write_text("#!/bin/bash\n" + record + (clean if following else "") + following + "exit 4\n")
                result = m.execute("profile:sample/three", ["bash", str(script)], output, output, m.clean_environment(), 1)
                self.assertEqual((result["status"], result["exit_code"], result["reason"]), (expected[0], 4, expected[1]))

    def test_lane_evidence_reads_only_the_lanes_own_records(self):
        lane, record = FIXTURE_LANE, partial(lease_record, slot=1)
        def stage(phase, state, code=0, vm=None):
            return f"E2E_PHASE phase={phase} state={state} duration_seconds=0 exit_code={code}" + (f" vm={vm}" if vm else "") + "\n"
        def lease(run="0123abcd", staged=(1,), vms=1):
            return clean_lease(slot=1, vms=vms, staged=staged, run=run)
        def guest(vm, text):
            return stage("guest", "start", vm=vm) + text + stage("guest", "end", vm=vm)
        # A client nested in a guest has no lane ID, or one of another collector: it prints only its own lines.
        nested = ("E2E lease: yard=nested project=p run=fedcba98 purpose=t slot=slot-002 type=android-test vms=1 base=" + "b" * 64 + "\n"
                  + stage("guest-cleanup", "end", vm=2) + lease_record("cleaned vm=2 exit_code=0", slot=2, run="fedcba98", lane="e" * 32)
                  + "E2E_RELEASE state=end duration_seconds=1 budget_seconds=180 grace_seconds=5 exit_code=1\n")
        staged = record("request") + record(GRANT.replace("vms=1", "vms=2")) + record("work vm=1") + record("work vm=2")
        refused = record("request", run="0123abce") + record("refused resource=memory", run="0123abce")
        cases = (
            ("one clean lease", lease(), None, None),
            ("an unstaged VM needs no guest cleanup", lease(staged=(1,), vms=2), None, None),
            ("two sequential clean leases", lease() + lease(run="0123abce"), None, None),
            ("refused request followed by a clean lease", refused + lease(), None, None),
            ("final typed refusal after a clean lease", lease() + refused, None, "memory"),
            ("nested guest output is ignored", lease().replace(record("cleaned vm=1 exit_code=0"), guest(1, nested) + record("cleaned vm=1 exit_code=0")), None, None),
            # r2/r3: a nested client inside VM1's guest window cleans its own VM2; the lane's VM2 stays uncleaned.
            ("nested client cleans its own VM2 inside a guest window", staged + guest(1, nested) + record("cleaned vm=1 exit_code=0")
                + record("release exit_code=0"), "staged VM2 has no confirmed guest cleanup before release", None),
            ("staged VM without cleanup", record("request") + record(GRANT) + record("work vm=1") + record("release exit_code=0"),
                "staged VM1 has no confirmed guest cleanup before release", None),
            ("work after the last cleanup", lease().replace(record("release exit_code=0"), record("work vm=1") + record("release exit_code=0")),
                "staged VM1 has no confirmed guest cleanup before release", None),
            # r4: a second staging of a VM before its cleanup leaves one directory uncleaned.
            # r5: work and cleanup name only VMs within the grant, as operator summaries require.
            ("work beyond the granted VMs", lease().replace(record("work vm=1"), record("work vm=2")).replace("cleaned vm=1", "cleaned vm=2"),
                "lease work for VM2 outside its 1-VM grant", None),
            ("cleanup beyond the granted VMs", lease().replace(record("release exit_code=0"), record("cleaned vm=2 exit_code=0") + record("release exit_code=0")),
                "lease cleaned for VM2 outside its 1-VM grant", None),
            ("VM staged twice before its cleanup", lease().replace(record("work vm=1"), record("work vm=1") * 2),
                "VM1 staged again before its guest cleanup", None),
            ("VM staged again after its cleanup", lease().replace(record("release exit_code=0"),
                record("work vm=1") + record("cleaned vm=1 exit_code=0") + record("release exit_code=0")), None, None),
            ("failed guest cleanup", lease().replace("cleaned vm=1 exit_code=0", "cleaned vm=1 exit_code=3"), "guest cleanup of VM1 exited 3", None),
            ("failed release", lease().replace("release exit_code=0", "release exit_code=1"), "lease release exited 1", None),
            ("unreleased second lease", lease() + record("request", run="0123abce") + record(GRANT, run="0123abce"),
                "granted lease has no confirmed release", None),
            ("missing cleanup of a second lease", lease() + lease(run="0123abce").replace(record("cleaned vm=1 exit_code=0", run="0123abce"), ""),
                "staged VM1 has no confirmed guest cleanup before release", None),
            ("unanswered request", lease() + record("request", run="0123abce"), "lease request ended without a grant or typed refusal", None),
            # r3: only a refusal of the lane's own request and slot answers it.
            ("refusal for another slot", record("request") + lease_record("refused resource=memory", slot=2),
                "lease record for slot-002, not the lane slot", None),
            ("grant for another slot", record("request") + lease_record(GRANT, slot=2), "lease record for slot-002, not the lane slot", None),
            # r3: a legacy grant and release after an answered request is no lease of this lane.
            ("legacy grant after an answered request", refused + "E2E lease: yard=y project=p run=0123abcf purpose=t slot=slot-001 type=subyard-pair vms=1 base="
                + "a" * 64 + "\nE2E lease released: slot=slot-001 run=0123abcf\n", None, "memory"),
            # r3: a cleanup end without its VM is malformed, never a clean or ignored end.
            ("cleanup record without a VM", lease().replace("cleaned vm=1 exit_code=0", "cleaned exit_code=3"), "malformed lane lease record", None),
            ("unknown refusal resource", record("request") + record("refused resource=cpu"), "malformed lane lease record", None),
            *(("transient slot refusal: " + state, record("request") + record("refused resource=slot state=" + state), None, "slot")
              for state in ("provisioning", "held", "draining", "recovering")),
            *(("invalid slot refusal: " + fields, record("request") + record("refused " + fields), "malformed lane lease record", None)
              for fields in ("resource=slot", "resource=slot state=quarantined", "resource=slot state=unavailable",
                             "resource=memory state=held", "resource=disk state=provisioning")),
            ("exit code out of range", lease().replace("release exit_code=0", "release exit_code=256"), "malformed lane lease record", None),
            # The typed grant names a valid environment; an all-decimal fingerprint is still one.
            ("untyped grant", lease().replace(GRANT, "grant"), "malformed lane lease record", None),
            ("android-test grant with two VMs", lease().replace(GRANT, "grant type=android-test vms=2 base=" + "a" * 64), "malformed lane lease record", None),
            ("all-decimal fingerprint", lease().replace("a" * 64, "9" * 64), None, None),
            # Guest output cannot forge the lane's records without its random ID.
            ("forged records of another ID", lease().replace(lane, "f" * 32), None, None),
            ("forged records without an ID", lease().replace(f"lane={lane} ", ""), None, None),
            ("forged refusal of another ID", lease() + refused.replace(lane, "f" * 32), None, None),
            # Framing: a record ends its line; it may follow unterminated output, never precede more text.
            ("record after unterminated output", lease().replace(record("release exit_code=0"), "x" * 5000 + record("release exit_code=0")), None, None),
            ("text after a record", lease().replace(record("release exit_code=0"), record("release exit_code=0")[:-1] + " x\n"), "malformed lane lease record", None),
            ("two records on one line", lease().replace(record("release exit_code=0"), record("release exit_code=0")[:-1] + record("release exit_code=0")),
                "malformed lane lease record", None),
            ("own prefix far before the line end", lease() + record("request", run="0123abce")[:-1] + "x" * 5000 + "\n", "malformed lane lease record", None),
            # r4: a truncated capture cannot hide a final request.
            ("unterminated final request", lease() + record("request", run="0123abce")[:-1], "unterminated lane lease record", None),
            ("unterminated other output", lease() + "guest output without newline", None, None),
        )
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            log = Path(temporary) / "lane.log"
            for label, text, issue, refusal in cases:
                with self.subTest(label):
                    log.write_text(LANE_HEADER + text)
                    self.assertEqual(m.lane_evidence(log, 1)[:2], (issue, refusal))
            # r4: environments come only from the lane's typed grants, never from untagged lease lines.
            untagged = lambda base: f"E2E lease: yard=y project=p run=0123abcd purpose=t slot=slot-001 type=subyard-pair vms=2 base={base}\n"
            log.write_text(LANE_HEADER + lease(staged=(1, 2), vms=2).replace(record("cleaned vm=1 exit_code=0"), guest(1, nested) + record("cleaned vm=1 exit_code=0"))
                           .replace(record("request"), record("request") + untagged("c" * 64) + "guest text " + untagged("d" * 64)))
            self.assertEqual(m.lane_evidence(log, "1"), (None, None, [("subyard-pair", 2, "a" * 64)], [1, 2], 1))
            # r4: the header names the lane; a declared launcher ID must equal it.
            self.assertEqual(m.lane_evidence(log, 1, lane).completed, 1)
            self.assertEqual(m.lane_evidence(log, 1, "f" * 32).issue, "the launcher lane ID differs from the log header")
            self.assertEqual(m.lane_status({"exit_code": 0}, m.lane_evidence(log, None))[0], "failed")
            log.write_text(log.read_text().replace(LANE_HEADER, LANE_HEADER.replace(lane, "f" * 32)))
            self.assertEqual(m.lane_status({"exit_code": 0}, m.lane_evidence(log, 1)), ("failed", "the lane completed no lease"))
            for header in ("", "E2E_LANE id=short\n", LANE_HEADER[:-1] + " extra\n", "output\n" + LANE_HEADER):
                log.write_text(header + lease())
                self.assertEqual(m.lane_evidence(log, 1).issue, "the lane log has no lane header; evidence from before lane records never counts")
            # One decision for PASS, capacity block and failure, from own records and the native exit only.
            log.write_text(LANE_HEADER + lease())
            evidence = m.lane_evidence(log, 1)
            self.assertEqual(m.lane_status({"exit_code": 0}, evidence), ("passed", None))
            # Untagged cleanup phases are recorded but never decide.
            self.assertEqual(m.lane_status({"exit_code": 0, "cleanup": {"guest-cleanup/vm2": {"exit_code": 1}}}, evidence), ("passed", None))
            for result in ({"exit_code": 0, "capture_status": "failed"}, {"exit_code": 4}, {"exit_code": 143}, {"exit_code": 23}):
                self.assertEqual(m.lane_status(result, evidence)[0], "failed", result)
            log.write_text(LANE_HEADER + lease() + refused)
            evidence = m.lane_evidence(log, 1)
            self.assertEqual(m.lane_status({"exit_code": 4}, evidence), ("blocked", "capacity_memory"))
            self.assertEqual(m.lane_status({"exit_code": 0}, evidence), ("failed", "final lease request was refused for memory"))
            self.assertEqual(m.lane_status({"exit_code": 124}, evidence)[0], "failed")
            # A check without a slot is not a lane: its exit and its own cleanup phases decide.
            self.assertEqual(m.lane_status({"exit_code": 0}, None), ("passed", None))
            self.assertEqual(m.lane_status({"exit_code": 0, "cleanup": {"cleanup/release": {"exit_code": 3}}}, None), ("failed", "cleanup/release exited 3"))
            self.assertEqual([m.termination(code) for code in (0, 1, 4, 124, 130, 137, 143, -9, None)],
                             ["exit", "exit", "exit", "timeout", "signal", "signal", "signal", "signal", "unknown"])

    def test_lane_evidence_state_table(self):
        # Every event in every run state is a transition or an issue; an open state at the end of the log is its own issue.
        record = partial(lease_record, slot=1)
        states = {"absent": "", "requested": record("request"), "granted": record("request") + record(GRANT),
                  "refused": record("request") + record("refused resource=memory"),
                  "released": record("request") + record(GRANT) + record("release exit_code=0")}
        events = ("request", GRANT, "refused resource=memory", "work vm=1", "cleaned vm=1 exit_code=0", "release exit_code=0")
        unanswered, unreleased = "lease request ended without a grant or typed refusal", "granted lease has no confirmed release"
        def outside(event):
            return f"lease {event.split()[0]} outside a held lease"
        def unopened(event):
            return f"lease {event.split()[0]} without an open request"
        expected = {
            "absent": [unanswered, unopened(GRANT), unopened("refused"), outside("work"), outside("cleaned"), outside("release")],
            "requested": ["repeated lease request", unreleased, None, outside("work"), outside("cleaned"), outside("release")],
            "granted": ["repeated lease request", unopened(GRANT), unopened("refused"), unreleased, unreleased, None],
            "refused": ["repeated lease request", unopened(GRANT), unopened("refused"), outside("work"), outside("cleaned"), outside("release")],
            "released": ["repeated lease request", unopened(GRANT), unopened("refused"), outside("work"), outside("cleaned"), outside("release")],
        }
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            log = Path(temporary) / "lane.log"
            for state, prefix in states.items():
                for event, issue in zip(events, expected[state]):
                    with self.subTest(state=state, event=event):
                        log.write_text(LANE_HEADER + prefix + record(event))
                        self.assertEqual(m.lane_evidence(log, 1).issue, issue)

    def test_lane_header_and_environment_reach_only_the_lane_process(self):
        with tempfile.TemporaryDirectory() as temporary:
            output = Path(temporary)
            script = output / "lane.sh"
            nested = "E2E lease: yard=nested project=p run=fedcba98 purpose=t slot=slot-002 type=android-test vms=1 base=" + "b" * 64
            script.write_text(LANE_CONTROLLER + f"printf '%s\\n' {shlex.quote(nested)}\n")
            with patch.dict(os.environ, {"SUBYARD_E2E_LANE": "c" * 32}):
                env = m.clean_environment()
            self.assertNotIn("SUBYARD_E2E_LANE", env)
            result = m.execute("profile:sample/one", ["bash", str(script)], output, output, env, 1)
            log = output / result["log"]
            header = lambda path: path.read_text().split("\n", 1)[0].removeprefix("E2E_LANE id=")
            lane = header(log)
            self.assertRegex(lane, "^[0-9a-f]{32}$")
            self.assertTrue(log.read_text().startswith(f"E2E_LANE id={lane}\nE2E_LEASE lane={lane} run=0123abcd slot=slot-001 event=request\n"))
            self.assertEqual(result["status"], "passed")
            self.assertEqual(result["environments"], [{"type": "subyard-pair", "vm_count": 2, "base_fingerprint": "0" * 64}])
            # Each lane run has its own ID; a check without a slot gets neither header nor ID.
            self.assertNotEqual(header(output / m.execute("profile:sample/one", ["bash", str(script)], output, output, env, 1)["log"]), lane)
            # r4: untagged guest phases, such as P0's expected guest exit 23 or a guest's own failed
            # cleanup, are recorded but never decide the lane's verdict.
            script.write_text(LANE_CONTROLLER.replace("record release", "printf 'E2E_PHASE phase=guest state=end duration_seconds=1 exit_code=23 vm=1\\n'\n"
                "printf 'E2E_PHASE phase=guest-cleanup state=end duration_seconds=1 exit_code=1 vm=2\\n'\nrecord release"))
            result = m.execute("profile:sample/one", ["bash", str(script)], output, output, env, 1)
            self.assertEqual((result["status"], result["cleanup"]["guest-cleanup/vm2"]["exit_code"]), ("passed", 1))
            result = m.execute("verify", ["bash", "-c", 'printf "lane=%s\\n" "${SUBYARD_E2E_LANE:-none}"'], output, output, env)
            self.assertEqual((output / result["log"]).read_text(), "lane=none\n")
            self.assertEqual(result["status"], "passed")

    def test_client_handle_release_evidence_records_cleanup_after_a_lane_failure(self):
        # The standalone client's acquire line and handle-release markers, then a lane failure.
        with tempfile.TemporaryDirectory() as temporary:
            output = Path(temporary)
            script = output / "client-lane.sh"
            script.write_text("#!/bin/bash\n"
                "printf 'E2E lease: yard=hermes project=hermes run=0123abcd purpose=test-vms-client slot=slot-001 type=subyard-pair vms=1 base=%s\\n' " + "a" * 64 + " >&2\n"
                "printf 'E2E_RELEASE state=start duration_seconds=0 budget_seconds=180 grace_seconds=5 exit_code=0\\n' >&2\n"
                "printf 'E2E_RELEASE state=end duration_seconds=2 budget_seconds=180 grace_seconds=5 exit_code=0\\n' >&2\n"
                "printf 'E2E lease released: handle=0123abcd slot=slot-001 reason=explicit\\n' >&2\n"
                "exit 1\n")
            result = m.execute("profile:test-vms-client", ["bash", str(script)], output, output, m.clean_environment(), 1)
            self.assertEqual((result["status"], result["exit_code"]), ("failed", 1))
            self.assertEqual(result["cleanup"]["lease-release"], {"exit_code": 0, "duration_seconds": 2})
            script.write_text(script.read_text().replace("duration_seconds=2 budget_seconds=180 grace_seconds=5 exit_code=0", "duration_seconds=2 budget_seconds=180 grace_seconds=5 exit_code=1"))
            result = m.execute("profile:test-vms-client", ["bash", str(script)], output, output, m.clean_environment(), 1)
            self.assertEqual(result["cleanup"]["lease-release"], {"exit_code": 1, "duration_seconds": 2})

    def test_recorded_pass_without_lane_records_is_rerun_and_never_moved(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            checkout = fixture_checkout(directory)
            source = directory / "source"
            root, receipt = prepare_fixture(checkout, source)
            name = "profile:sample/one"
            result = m.execute(name, m.commands(root, "test", receipt["profiles"])[name], root, source, m.clean_environment(), 1)
            self.assertEqual(result["status"], "passed")
            # The attempt record of a PASS keeps untagged cleanup phases without judging them.
            m.completed_attempt(source, root, receipt, name, dict(result, execution_environment=receipt["environment"],
                cleanup={**result.get("cleanup", {}), "guest-cleanup/vm2": {"exit_code": 1, "duration_seconds": 1}}))
            # r5: a check without a slot fails on its own cleanup, in its attempt record as in lane_status.
            local = m.execute("verify", ["bash", "-c", "printf 'E2E_PHASE phase=cleanup/release state=end duration_seconds=1 exit_code=3\\n'"],
                              root, source, m.clean_environment())
            self.assertEqual((local["status"], local["reason"]), ("failed", "cleanup/release exited 3"))
            with self.assertRaisesRegex(ValueError, "invalid or incomplete original attempt PASS"):
                m.completed_attempt(source, root, receipt, "verify", dict(local, status="passed", execution_environment=receipt["environment"]))
            # An older collector wrote no lane header and still counted the PASS.
            log = source / result["log"]
            log.write_text(log.read_text().split("\n", 1)[1])
            result.update(log_sha256=m.digest(log), execution_environment=receipt["environment"])
            result["original_attempt"] = m.completed_attempt(source, root, receipt, name, result)
            receipt["checks"][name] = result
            m.save(source, receipt)
            saved = (source / "receipt.json").read_bytes()
            context = {}
            _, loaded = m.load_bound(source, context=context)
            reason = m.lane_evidence(log, 1).issue
            self.assertEqual(loaded["checks"][name], {"status": "failed", "reason": reason,
                **{key: result[key] for key in ("command", "log", "log_sha256", "exit_code", "slot")}})
            self.assertNotIn(name, context["attempts"])
            self.assertEqual((source / "receipt.json").read_bytes(), saved)
            with redirect_stdout(io.StringIO()):
                self.assertIn(name, m.preflight(source)["pending"])
            target = directory / "target"
            prepare_fixture(checkout, target)
            with self.assertRaisesRegex(ValueError, "passing command-bound"):
                m.import_evidence(target, source, [name])
            source_candidate, target_candidate = m.EvidenceCandidate(source), m.EvidenceCandidate(target)
            review = {"schema_version": 2, "check": name, "tested_manifest_sha256": m.evidence_hash(source_candidate.manifest),
                      "target_manifest_sha256": m.evidence_hash(target_candidate.manifest),
                      "original_attempt": result["original_attempt"], "review": {}, "standalone": None}
            with self.assertRaisesRegex(ValueError, "still counts as PASS"):
                m.prepare_transfer(target_candidate, source_candidate, name, directory / "review.json", review)
            # Every transfer consults the same rule on its staged copy before the receipt is written.
            before = (target / "receipt.json").read_bytes()
            prepared = [(name, None, {"artifacts": {"log": result["log_sha256"]}}, {"log": log})]
            with patch.object(m, "transfer_result", return_value=dict(result, inherited=True)), \
                 patch.object(m, "validate_transferred_result"), \
                 self.assertRaisesRegex(ValueError, "transferred evidence is not a complete PASS"):
                m.apply_transfers(target_candidate, prepared)
            self.assertEqual((target / "receipt.json").read_bytes(), before)

    def test_explicit_import_identity_closure_and_tamper_guards(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            checkout = fixture_checkout(directory)
            first = checkout / ".build/first"
            source_root, source = prepare_fixture(checkout, first)
            name = "profile:sample/one"
            source["checks"][name] = m.execute(name, m.commands(source_root, "test", source["profiles"])[name],
                                              source_root, first, m.clean_environment(), 1)
            source["checks"]["verify"] = m.execute("verify", ["make", "verify"], source_root, first, m.clean_environment())
            source["checks"]["verify"]["execution_environment"] = source["environment"]
            m.save(first, source)
            second = checkout / ".build/second"
            target_root, target = prepare_fixture(checkout, second)
            fresh = checkout / ".build/fresh"
            _, failed = prepare_fixture(checkout, fresh)
            failed["checks"][name] = {"status": "failed", "exit_code": 23}
            m.save(fresh, failed)
            with self.assertRaisesRegex(ValueError, "already attempted"):
                m.import_evidence(fresh, first, [name])
            self.assertEqual(m.load_bound(fresh)[1]["checks"][name], {"status": "failed", "exit_code": 23})
            self.assertEqual(m.import_evidence(second, first, [name]), 0)
            _, target = m.load_bound(second)
            self.assertTrue(target["checks"][name]["inherited"])
            self.assertEqual(target["checks"][name]["from_receipt_sha256"], m.digest(first / "receipt.json"))
            self.assertEqual(target["checks"]["profile:sample/two"]["status"], "pending")
            direct_name = "profile:sample/two"
            target["checks"][direct_name] = m.execute(direct_name,
                m.commands(target_root, "test", target["profiles"])[direct_name],
                target_root, second, m.clean_environment(), 1)
            m.save(second, target)
            chained = checkout / ".build/chained"
            prepare_fixture(checkout, chained)
            before = {path: path.read_bytes() for output in (first, second, chained)
                      for path in output.iterdir() if path.is_file()}
            with self.assertRaisesRegex(ValueError, "cannot chain inherited evidence"):
                # Validate the whole batch before copying even the direct result.
                m.import_evidence(chained, second, [direct_name, name])
            after = {path: path.read_bytes() for output in (first, second, chained)
                     for path in output.iterdir() if path.is_file()}
            self.assertEqual(after, before)
            with redirect_stdout(io.StringIO()):
                frozen_report = m.preflight(second)
            self.assertEqual(frozen_report["candidate"], "frozen")
            self.assertNotIn(name, frozen_report["pending"])
            with self.assertRaisesRegex(ValueError, "passing command-bound"):
                m.import_evidence(second, first, ["profile:sample/two"])
            (checkout / "config/profiles/peer/tests/e2e/acceptance.sh").write_text("#!/bin/bash\n# independent peer change\nexit 0\n")
            third = checkout / ".build/third"
            prepare_fixture(checkout, third)
            with self.assertRaisesRegex(ValueError, "source identity differs"):
                m.import_evidence(third, first, [name])
            self.assertEqual(m.import_evidence(third, first, [name], True), 0)
            _, inherited = m.load_bound(third)
            self.assertEqual(inherited["checks"][name]["inherited_from"]["scope"], "other-profile-tests-only")
            self.assertEqual(len(inherited["checks"][name]["inherited_from"]["closure_sha256"]), 64)
            (checkout / "config/profiles/sample/tests/e2e/acceptance.sh").write_text("#!/bin/bash\n# own input change\nexit 0\n")
            fourth = checkout / ".build/fourth"
            prepare_fixture(checkout, fourth)
            with self.assertRaisesRegex(ValueError, "owning profile or shared"):
                m.import_evidence(fourth, first, [name], True)
            with self.assertRaisesRegex(ValueError, "source identity differs"):
                m.import_evidence(third, first, ["verify"], True)
            (checkout / "config/profiles/sample/tests/e2e/acceptance.sh").write_text("#!/bin/bash\nexit 0\n")
            (checkout / "shared-input.txt").write_text("shared input change\n")
            fifth = checkout / ".build/fifth"
            prepare_fixture(checkout, fifth)
            with self.assertRaisesRegex(ValueError, "owning profile or shared"):
                m.import_evidence(fifth, first, [name], True)
            package = checkout / "dev/package-engine.sh"
            package.write_text(package.read_text().replace("packaged candidate", "different runtime"))
            sixth = checkout / ".build/sixth"
            prepare_fixture(checkout, sixth)
            with self.assertRaisesRegex(ValueError, "candidate identity differs"):
                m.import_evidence(sixth, first, [name], True)
            (third / inherited["checks"][name]["log"]).write_text("tampered\n")
            with self.assertRaisesRegex(ValueError, "passing result evidence"):
                m.load_bound(third)
            m.supersede(second)
            _, target = m.load_bound(second)
            self.assertTrue(target["superseded"])
            self.assertEqual(target["result"], "incomplete")
            self.assertEqual(target["checks"][name]["status"], "passed")
            with self.assertRaisesRegex(ValueError, "superseded"):
                m.run_checks(second, [1], [], False)

    def test_own_group_drain_waits_for_child_cleanup_and_kills_term_ignored_child(self):
        with tempfile.TemporaryDirectory() as temporary:
            output = Path(temporary)
            parent = output / "parent.py"
            child = output / "child.py"
            ready = output / "ready"
            finished = output / "finished"
            child.write_text('''import signal, sys, time
from pathlib import Path
def finish(signum, frame):
    time.sleep(0.3)
    Path(sys.argv[2]).write_text("cleanup completed")
    print("child cleanup completed", flush=True)
    sys.exit(0)
signal.signal(signal.SIGTERM, finish)
Path(sys.argv[1]).write_text("ready")
while True: time.sleep(1)
''')
            parent.write_text('''import subprocess, sys, time
from pathlib import Path
subprocess.Popen([sys.executable, sys.argv[1], sys.argv[2], sys.argv[3]])
while not Path(sys.argv[2]).exists(): time.sleep(0.01)
while True: time.sleep(1)
''')
            def interrupt_when_ready():
                deadline = time.monotonic() + 3
                while not ready.exists():
                    if cancelled.wait(0.01):
                        return
                    if time.monotonic() >= deadline:
                        break
                readiness["ready"] = ready.exists()
                # A startup failure also drains our group, but cannot satisfy the
                # handler-ready assertion for the intended interruption below.
                if not cancelled.is_set():
                    m.STOP.set()
            for ignores_term in (False, True):
                ready.unlink(missing_ok=True)
                finished.unlink(missing_ok=True)
                if ignores_term:
                    child.write_text(child.read_text().replace("signal.signal(signal.SIGTERM, finish)",
                                                             "signal.signal(signal.SIGTERM, signal.SIG_IGN)"))
                m.STOP.clear()
                cancelled = threading.Event()
                readiness = {"ready": False}
                timer = threading.Thread(target=interrupt_when_ready)
                timer.start()
                try:
                    with patch.object(m, "TERM_GRACE_SECONDS", 2), patch.object(m, "KILL_GRACE_SECONDS", 1):
                        result = m.execute("profile:sample/one", [sys.executable, str(parent), str(child), str(ready), str(finished)],
                                           output, output, m.clean_environment(), 1)
                finally:
                    cancelled.set()
                    timer.join(3)
                    m.STOP.clear()
                self.assertFalse(timer.is_alive())
                self.assertTrue(readiness["ready"])
                self.assertEqual(result["cleanup_status"], "drained")
                self.assertEqual(result["status"], "interrupted")
                self.assertEqual(result["exit_code"], -15)
                if not ignores_term:
                    self.assertTrue(finished.exists())
                    self.assertTrue("child cleanup completed" in (output / result["log"]).read_text())
                else:
                    self.assertFalse(finished.exists())
                self.assertEqual(result["log_sha256"], m.digest(output / result["log"]))

    def test_execution_environment_drift_rejected_before_any_check(self):
        with tempfile.TemporaryDirectory() as temporary:
            output = Path(temporary)
            receipt = {"version": "test", "profiles": {}, "checks": {},
                       "environment": {"system": "Linux", "machine": "old-machine", "go": "old-toolchain"}}
            with patch.object(m, "load_bound", return_value=(output / "source", receipt)), \
                 patch.object(m, "execution_environment", return_value={"system": "Linux", "machine": "new-machine", "go": "new-toolchain"}), \
                 patch.object(m, "execute", side_effect=AssertionError("check executed")):
                with self.assertRaisesRegex(ValueError, "environment changed"):
                    m.run_checks(output, [1], [], False, with_vms=True)

    def test_provenance_generation_time_only_reuse_preserves_raw_identities(self):
        with tempfile.TemporaryDirectory() as temporary:
            checkout = fixture_checkout(Path(temporary))
            first = checkout / ".build/provenance-first"
            source_root, source = prepare_fixture(checkout, first)
            name = "profile:sample/one"
            source["checks"][name] = m.execute(name, m.commands(source_root, "test", source["profiles"])[name],
                                              source_root, first, m.clean_environment(), 1)
            m.save(first, source)
            second = checkout / ".build/provenance-second"
            with patch.dict(os.environ, {"SUBYARD_FIXTURE_GENERATED_AT": "2026-01-02T00:00:00Z"}):
                _, target = prepare_fixture(checkout, second)
            self.assertEqual(source["source_fingerprint"], target["source_fingerprint"])
            self.assertEqual(source["runtime_sha256"], target["runtime_sha256"])
            self.assertNotEqual(source["release_files"], target["release_files"])
            self.assertEqual(m.import_evidence(second, first, [name]), 0)
            target_root, inherited = m.load_bound(second)
            binding = inherited["checks"][name]["inherited_from"]["release_provenance"]
            self.assertEqual(binding["scope"], "generated-at-only")
            self.assertEqual(len(binding["files"]), 2)
            for filename, evidence in binding["files"].items():
                self.assertEqual(evidence["source_sha256"], source["release_files"][filename])
                self.assertEqual(evidence["target_sha256"], target["release_files"][filename])
                self.assertEqual(evidence["source_generated_at"], "2026-01-01T00:00:00Z")
                self.assertEqual(evidence["target_generated_at"], "2026-01-02T00:00:00Z")
            (checkout / "config/profiles/peer/tests/e2e/acceptance.sh").write_text("#!/bin/bash\n# other profile test change\nexit 0\n")
            third = checkout / ".build/provenance-third"
            with patch.dict(os.environ, {"SUBYARD_FIXTURE_GENERATED_AT": "2026-01-03T00:00:00Z"}):
                prepare_fixture(checkout, third)
            self.assertEqual(m.import_evidence(third, first, [name], True), 0)
            _, combined = m.load_bound(third)
            self.assertEqual(combined["checks"][name]["inherited_from"]["scope"], "other-profile-tests-only")
            self.assertEqual(combined["checks"][name]["inherited_from"]["release_provenance"]["scope"], "generated-at-only")
            for index, overrides in enumerate(({"sourceRevision": "a" * 40}, {"sha256": "b" * 64},
                {"version": "different"}, {"canonicalRepository": "different"}, {"unknownField": "unknown"},
                {"generatedAt": "malformed"})):
                with self.subTest(overrides=overrides), patch.dict(os.environ, {
                    "SUBYARD_FIXTURE_GENERATED_AT": "2026-01-04T00:00:00Z",
                    "SUBYARD_FIXTURE_PROVENANCE_OVERRIDES": json.dumps(overrides)}):
                    invalid = checkout / f".build/provenance-invalid-{index}"
                    prepare_fixture(checkout, invalid)
                    with self.assertRaisesRegex(ValueError, "provenance"):
                        m.import_evidence(invalid, first, [name], True)
            filename = next(iter(binding["files"]))
            metadata = target_root / ".subyard-acceptance/release" / filename
            original = metadata.read_text()
            for malformed in ("{", "{}", original[:-2] + ',"schemaVersion":1}\n'):
                metadata.write_text(malformed)
                with self.assertRaises(ValueError):
                    m.release_provenance_identity(target_root, target, filename)
            metadata.write_text(original)
            inherited["checks"][name]["inherited_from"]["release_provenance"]["files"][filename]["target_sha256"] = "c" * 64
            m.save(second, inherited)
            with self.assertRaisesRegex(ValueError, "inherited release provenance changed"):
                m.load_bound(second)

    def test_broker_headroom_subtracts_reservations_reserves_and_builder(self):
        with tempfile.TemporaryDirectory() as temporary:
            status = Path(temporary) / "status.json"
            value = {"schema_version": 1, "status": "ok", "pool": {"slots": []}, "resources": {
                "memory": {"available_bytes": 1000}, "storage": {"physical_free_bytes": 2000, "budget_used_bytes": 100},
                "budgets": {"memory_reserve_bytes": 100, "disk_reserve_bytes": 200, "disk_bytes": 0},
                "slots": [{"remaining_memory_growth_bytes": 300, "remaining_disk_growth_bytes": 400}],
                "builder": {"reserved_memory_bytes": 50, "reserved_disk_peak_bytes": 60}}}
            status.write_text(json.dumps(value))
            headroom = m.public_broker_status(status)["headroom"]
            self.assertEqual((headroom["memory_bytes"], headroom["disk_bytes"]), (550, 1340))
            value["resources"]["budgets"]["disk_bytes"] = 1000
            status.write_text(json.dumps(value))
            self.assertEqual(m.public_broker_status(status)["headroom"]["disk_bytes"], 440)
            del value["resources"]["slots"][0]["remaining_memory_growth_bytes"]
            status.write_text(json.dumps(value))
            self.assertIsNone(m.public_broker_status(status)["headroom"]["memory_bytes"])
            status.write_text('{"schema_version":1,"status":"error","message":"do-not-export"}')
            self.assertNotIn("do-not-export", json.dumps(m.public_broker_status(status)))

    def test_long_partial_lines_terminal_phases_and_environment_projection(self):
        with tempfile.TemporaryDirectory() as temporary:
            output = Path(temporary)
            log = output / "markers.log"
            log.write_bytes(b"x" * 12000)
            seen = set()
            offset = m.phase_events(output, "profile:sample/one", log, 0, seen)
            with log.open("ab") as stream:
                stream.write(b"\n")
                for _ in range(220):
                    stream.write(b"ordinary controller line\n")
                for kind, count, fingerprint in ((b"subyard-pair", b"2", b"a"),
                                                  (b"subyard-pair", b"1", b"b"),
                                                  (b"android-test", b"1", b"c"),
                                                  (b"android-test", b"2", b"d")):
                    stream.write(b"E2E lease: secret-do-not-export type=" + kind + b" vms=" + count
                                 + b" base=" + fingerprint * 64 + b"\n")
                stream.write(b"E2E_PHASE phase=cleanup/release state=end duration_seconds=3 exit_code=0\n")
                stream.write(b"E2E_PHASE phase=guest state=start duration_seconds=4 exit_code=0 vm=1\n")
            m.phase_events(output, "profile:sample/one", log, offset, seen, final=True)
            events = [json.loads(line) for line in (output / "events.jsonl").read_text().splitlines()]
            self.assertEqual([item["event"] for item in events], ["environment"] * 3 + ["controller-phase"])
            environments = [(item["type"], item["vm_count"], item["base_fingerprint"]) for item in events[:3]]
            self.assertEqual(environments, [("subyard-pair", 2, "a" * 64),
                                            ("subyard-pair", 1, "b" * 64),
                                            ("android-test", 1, "c" * 64)])
            self.assertEqual({marker for marker in seen if marker[0] == "environment"},
                             {("environment", *environment) for environment in environments})
            self.assertEqual(events[3]["phase"], "cleanup/release")
            self.assertNotIn("secret-do-not-export", json.dumps(events))

    def test_fixture_phases_are_bounded_and_preserve_failure(self):
        with tempfile.TemporaryDirectory() as temporary:
            output = Path(temporary)
            log = output / "markers.log"
            log.write_bytes(
                b"E2E_PHASE phase=fixture/setup state=start duration_seconds=0 exit_code=0\n"
                b"E2E_PHASE phase=fixture/setup state=end duration_seconds=17 exit_code=23\n"
                b"E2E_PHASE phase=fixture/cleanup state=start duration_seconds=0 exit_code=0\n"
                b"E2E_PHASE phase=fixture/cleanup state=end duration_seconds=2 exit_code=0\n"
                b"E2E_PHASE phase=fixture/private=do-not-export state=end duration_seconds=1 exit_code=0\n"
                b"E2E_PHASE phase=fixture/setup state=start duration_seconds=1 exit_code=0\n"
                b"E2E_PHASE phase=fixture/setup state=end duration_seconds=1 exit_code=256\n"
                b"E2E_PHASE phase=fixture/setup state=end duration_seconds=-1 exit_code=0\n"
                b"E2E_PHASE phase=fixture/setup state=end duration_seconds=1 exit_code=0 vm=1\n"
                b"E2E_PHASE phase=fixture/" + b"x" * 61 +
                b" state=end duration_seconds=1 exit_code=0\n" + b"x" * 5000 + b"\n"
                b"E2E_PHASE phase=fixture/unfinished state=start duration_seconds=0 exit_code=0\n"
                b"E2E_PHASE phase=fixture/unfinished state=end duration_seconds=1 exit_code=0")
            m.phase_events(output, "profile:sample", log, 0, set(), final=True)
            events = [json.loads(line) for line in (output / "events.jsonl").read_text().splitlines()]
            self.assertEqual([(item["phase"], item["state"], item["duration_seconds"], item["exit_code"])
                              for item in events], [
                ("fixture/setup", "start", 0, 0), ("fixture/setup", "end", 17, 23),
                ("fixture/cleanup", "start", 0, 0), ("fixture/cleanup", "end", 2, 0),
                ("fixture/unfinished", "start", 0, 0)])
            self.assertNotIn("do-not-export", json.dumps(events))

    def test_prelease_capacity_refusal_retries_once_and_later_continues_same_candidate(self):
        # This scheduler/reporting fixture supplies synthetic receipts; immutable evidence has separate real fixtures.
        self.enterContext(patch.object(m, "completed_attempt", return_value={"id": "a" * 32, "sha256": "b" * 64}))
        for resource in ("memory", "disk"):
            with self.subTest(resource=resource), tempfile.TemporaryDirectory(dir='/tmp') as temporary:
                output = Path(temporary)
                source = output / "source"
                source.mkdir()
                available = output / "capacity-available"
                controller = source / "controller.sh"
                controller.write_text("#!/bin/bash\n" + LANE_RECORD + "record request\n"
                    'if test -f "$1"; then record grant type=subyard-pair vms=2 base=$(printf %064d 0); record release exit_code=0; exit 0; fi\n'
                    "record refused resource=" + resource + "\nexit 4\n")
                blocked, following = "profile:sample/one", "profile:sample/two"
                checks = {"verify": ["true"], blocked: ["bash", str(controller), str(available)], following: CLEAN_LANE}
                receipt = {"version": "test", "profiles": {}, "source_fingerprint": "a" * 64,
                           "candidate_bundle_sha256": "b" * 64, "external_obligations": {},
                           "checks": {name: {"status": "passed" if name == "verify" else "pending"} for name in checks}}
                calls, original = [], {}
                execute = m.execute
                def observe(name, *args):
                    calls.append((name, args[-1]))
                    self.assertEqual(args[3]["SUBYARD_E2E_CAPACITY_WAIT"], m.LIVE_CAPACITY_WAIT)
                    result = execute(name, *args)
                    original[name] = copy.deepcopy(result)
                    return result
                with patch.object(m, "load_bound", return_value=(source, receipt)), \
                     patch.object(m, "commands", return_value=checks), \
                     patch.object(m, "source_fingerprint", return_value="a" * 64), \
                     patch.object(m, "execute", side_effect=observe):
                    self.assertEqual(m.run_checks(output, [1], [], False, with_vms=True), 1)
                    self.assertEqual(calls, [(blocked, 1), (following, 1), (blocked, 1)])
                    persisted = json.loads((output / "receipt.json").read_text())
                    self.assertEqual(persisted["result"], "incomplete")
                    self.assertEqual(persisted["checks"][blocked], original[blocked] | {
                        "execution_environment": m.execution_environment(), "original_attempt": {"id": "a" * 32, "sha256": "b" * 64}})
                    self.assertEqual(persisted["checks"][blocked]["reason"], "capacity_" + resource)
                    self.assertEqual(persisted["checks"][following]["status"], "passed")
                    events = [json.loads(line) for line in (output / "events.jsonl").read_text().splitlines()]
                    attempts = [item for item in events if item["event"] == "check-result"]
                    self.assertEqual([(item["check"], item["status"]) for item in attempts],
                                     [(blocked, "blocked"), (following, "passed"), (blocked, "blocked")])
                    self.assertEqual(events[-1]["status"], "incomplete")
                    blocked_log = output / original[blocked]["log"]
                    log_bytes = blocked_log.read_bytes()
                    available.touch()
                    calls.clear()
                    self.assertEqual(m.run_checks(output, [1], [blocked], False), 0)
                    self.assertEqual(calls, [(blocked, 1)])
                    retried = json.loads((output / "receipt.json").read_text())
                    self.assertEqual(retried["result"], "passed")
                    self.assertEqual(retried["checks"][following], persisted["checks"][following])
                    for key in ("source_fingerprint", "candidate_bundle_sha256"):
                        self.assertEqual(retried[key], persisted[key])
                    self.assertEqual(blocked_log.read_bytes(), log_bytes)
                    self.assertEqual((output / "events.jsonl").read_text().splitlines()[:len(events)],
                                     [json.dumps(item, sort_keys=True) for item in events])

    def test_capacity_retry_waits_for_active_checks_and_records_both_attempts(self):
        for slow_exit, resource in ((0, "memory"), (23, "memory"), (0, "slot"), (23, "slot")):
            with self.subTest(slow_exit=slow_exit, resource=resource), tempfile.TemporaryDirectory(dir="/tmp") as temporary:
                directory = Path(temporary)
                source, receipt = prepare_fixture(fixture_checkout(directory), directory / "acceptance")
                output = directory / "acceptance"
                blocked, slow, following = "profile:sample/one", "profile:sample/two", "profile:peer"
                marker = output / "capacity-retried"
                command = ["bash", "-c", LANE_RECORD + 'record request\nif test -f "$1"; then record grant type=subyard-pair vms=2 base=$(printf %064d 0); record release exit_code=0; exit 0; fi\n'
                    f'touch "$1"\nrecord refused resource={resource}' + (' state=held' if resource == 'slot' else '') + '\nexit 4', "controller", str(marker)]
                slow_lane = LANE_CONTROLLER + "exit " + str(slow_exit) + "\n"
                checks = {blocked: command, slow: ["bash", "-c", slow_lane, "lane"], following: CLEAN_LANE}
                # Local gate behavior is covered separately; use real execution and immutable records here.
                receipt["checks"] = {name: {"status": "pending"} for name in checks}
                started, finished = threading.Event(), threading.Event()
                following_done = threading.Event()
                calls = []
                execute = m.execute
                def observe(name, command, root, output, env, slot=None):
                    calls.append((name, slot))
                    if name == blocked:
                        if marker.exists():
                            self.assertTrue(finished.is_set(), "capacity retry overlapped an active first-pass check")
                        else:
                            self.assertTrue(started.wait(3))
                    if name == slow:
                        started.set()
                        self.assertTrue(following_done.wait(3))
                    result = execute(name, command, root, output, env, slot)
                    if name == following:
                        following_done.set()
                    if name == slow:
                        finished.set()
                    return result
                with patch.object(m, "load_bound", return_value=(source, receipt)), \
                     patch.object(m, "commands", return_value=checks), \
                     patch.object(m, "execution_environment", return_value=receipt["environment"]), \
                     patch.object(m, "execute", side_effect=observe):
                    self.assertEqual(m.run_checks(output, [1, 2], [], False, with_vms=True), 0 if slow_exit == 0 else 1)
                self.assertEqual([name for name, _ in calls].count(blocked), 2)
                self.assertEqual([name for name, _ in calls].count(slow), 1, "a failure was retried")
                self.assertEqual(calls[-1][0], blocked)
                if slow_exit:
                    self.assertEqual(calls[-1][1], next(slot for name, slot in calls if name == blocked))
                records = [json.loads(path.read_text()) for path in (output / "attempts").glob("*.json")]
                attempts = [record for record in records if record["check"] == blocked]
                self.assertCountEqual([record["result"]["status"] for record in attempts], ["blocked", "passed"])
                self.assertEqual(len({record["id"] for record in attempts}), 2)
                logs = [item for item in (output / "events.jsonl").read_text().splitlines()
                        if json.loads(item)["event"] == "check-result" and json.loads(item)["check"] == blocked]
                self.assertEqual(len({json.loads(item)["log"] for item in logs}), 2)
                persisted = json.loads((output / "receipt.json").read_text())
                record, _ = m.original_attempt(output, persisted, blocked, persisted["checks"][blocked])
                self.assertEqual(record["result"]["status"], "passed")

    def test_unknown_refusals_and_started_work_require_broker_confirmation(self):
        # This scheduler/reporting fixture supplies synthetic receipts; immutable evidence has separate real fixtures.
        self.enterContext(patch.object(m, "completed_attempt", return_value={"id": "a" * 32, "sha256": "b" * 64}))
        record = partial(lease_record, slot=1, lane="{lane}")
        request, typed = record("request"), record("refused resource=memory")
        for text, code in (("", 4), (request + typed.replace("memory", "cpu"), 4), (request + typed, 23),
                           (request + typed + record(GRANT), 4), (request + record(GRANT) + typed, 4),
                           (request + typed + record("request", run="0123abce"), 4),
                           (request + typed.replace("slot-001", "slot-002"), 4),
                           # A typed refusal forged without the lane's own ID, for example by guest output.
                           (request.replace("{lane}", "f" * 32) + typed.replace("{lane}", "f" * 32), 4)):
            with self.subTest(text=text, code=code), tempfile.TemporaryDirectory(dir='/tmp') as temporary:
                output = Path(temporary)
                blocked, following = "profile:sample/one", "profile:sample/two"
                command = ["python3", "-c", "import os, sys; sys.stdout.write(" + repr(text) + ".replace('{lane}', os.environ['SUBYARD_E2E_LANE'])); sys.exit(" + str(code) + ")"]
                checks = {"verify": ["true"], blocked: command, following: CLEAN_LANE}
                receipt = {"version": "test", "profiles": {}, "source_fingerprint": "a" * 64,
                           "candidate_bundle_sha256": "b" * 64, "external_obligations": {},
                           "checks": {name: {"status": "passed" if name == "verify" else "pending"} for name in checks}}
                with patch.object(m, "load_bound", return_value=(output, receipt)), \
                     patch.object(m, "commands", return_value=checks), \
                     patch.object(m, "source_fingerprint", return_value="a" * 64), \
                     patch.object(m, "broker_slots", return_value={1: "available"}) as broker:
                    self.assertEqual(m.run_checks(output, [1], [], False, with_vms=True), 1)
                self.assertEqual(broker.call_count, 2)
                persisted = json.loads((output / "receipt.json").read_text())
                attempt = persisted["checks"][blocked]
                self.assertEqual(attempt["status"], "failed")
                self.assertEqual(attempt["exit_code"], code)
                self.assertEqual(attempt["termination"], "exit")
                self.assertEqual(attempt["failure_class"], "unknown")
                self.assertFalse(attempt.get("reason", "").startswith("capacity_"))
                self.assertEqual(persisted["result"], "failed")
                self.assertEqual(persisted["checks"][following]["status"], "passed")
                events = [json.loads(line) for line in (output / "events.jsonl").read_text().splitlines()]
                self.assertEqual([item["check"] for item in events if item["event"] == "check-start"], [blocked, following])
                results = [item for item in events if item["event"] == "check-result"]
                self.assertEqual([(item["check"], item["status"]) for item in results],
                                 [(blocked, "failed"), (following, "passed")])
                self.assertEqual((results[0]["exit_code"], results[0]["failure_class"]), (code, "unknown"))
                self.assertFalse(results[0].get("reason", "").startswith("capacity_"))
                self.assertEqual(events[-1]["status"], "failed")

    def test_interrupted_attempt_saved_and_untyped_block_leaves_queue_pending_at_deadline(self):
        # This scheduler/reporting fixture supplies synthetic receipts; immutable evidence has separate real fixtures.
        self.enterContext(patch.object(m, "completed_attempt", return_value={"id": "a" * 32, "sha256": "b" * 64}))
        with tempfile.TemporaryDirectory() as temporary:
            output = Path(temporary)
            names = ["verify", "profile:sample/one", "profile:sample/two"]
            checks = {name: ["true"] for name in names}
            receipt = {"version": "test", "profiles": {}, "source_fingerprint": "a" * 64,
                       "candidate_bundle_sha256": "b" * 64, "external_obligations": {},
                       "checks": {name: {"status": "passed" if name == "verify" else "pending"} for name in names}}
            calls = []
            def execute(name, command, root, output, env, slot=None):
                calls.append(name)
                return {"status": "blocked", "exit_code": 4, "duration_seconds": 1.2}
            with patch.object(m, "load_bound", return_value=(output / "source", receipt)), \
                 patch.object(m, "commands", return_value=checks), \
                 patch.object(m, "source_fingerprint", return_value="a" * 64), \
                 patch.object(m, "execute", side_effect=execute):
                with patch.object(m, "dispatch_live", partial(m.dispatch_live, recovery_wait_seconds=0)), \
                     patch.object(m, "broker_slots", side_effect=[{1: "available"}, {1: "draining"}]):
                    self.assertEqual(m.run_checks(output, [1], [], False, with_vms=True), 1)
                self.assertEqual(calls, ["profile:sample/one"])
                persisted = json.loads((output / "receipt.json").read_text())
                self.assertEqual(persisted["checks"]["profile:sample/two"]["status"], "pending")
                self.assertEqual(persisted["checks"]["profile:sample/one"]["exit_code"], 4)
                self.assertEqual(persisted["result"], "incomplete")
                def interrupt(name, *args):
                    m.STOP.set()
                    return {"status": "interrupted", "exit_code": -15, "duration_seconds": 0.7}
                with patch.object(m, "execute", side_effect=interrupt):
                    self.assertEqual(m.run_checks(output, [1], [], False, with_vms=True), 1)
                persisted = json.loads((output / "receipt.json").read_text())
                self.assertEqual(persisted["checks"]["profile:sample/one"]["status"], "interrupted")
                self.assertEqual(persisted["checks"]["profile:sample/one"]["duration_seconds"], 0.7)
                self.assertEqual(persisted["checks"]["verify"]["status"], "passed")
                m.STOP.clear()
                calls.clear()
                def pass_after_capacity_change(name, *args):
                    calls.append(name)
                    return {"status": "passed", "exit_code": 0, "duration_seconds": 1}
                with patch.object(m, "execute", side_effect=pass_after_capacity_change):
                    self.assertEqual(m.run_checks(output, [1], ["profile:sample/one"], False), 1)
                persisted = json.loads((output / "receipt.json").read_text())
                self.assertEqual(calls, ["profile:sample/one"])
                self.assertEqual(persisted["checks"]["verify"]["status"], "passed")
                self.assertEqual(persisted["checks"]["profile:sample/two"]["status"], "pending")
                self.assertEqual(persisted["source_fingerprint"], "a" * 64)
                self.assertEqual(persisted["candidate_bundle_sha256"], "b" * 64)
                self.assertEqual(persisted["result"], "incomplete")

    def test_invocation_selected_pass_reuse_and_final_receipt_binding(self):
        # This scheduler/reporting fixture supplies synthetic receipts; immutable evidence has separate real fixtures.
        self.enterContext(patch.object(m, "completed_attempt", return_value={"id": "a" * 32, "sha256": "b" * 64}))
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            output = Path(temporary)
            checks = {"verify": ["true"], "compatibility": ["true"]}
            receipt = {"version": "test", "profiles": {}, "source_fingerprint": "a" * 64,
                       "candidate_bundle_sha256": "b" * 64, "external_obligations": {},
                       "checks": {name: {"status": "pending"} for name in checks}}
            def result():
                return json.loads(max((output / "runs").glob("*.json"), key=lambda path: path.stat().st_mtime_ns).read_text())
            with patch.object(m, "load_bound", return_value=(output, receipt)), \
                 patch.object(m, "commands", return_value=checks), \
                 patch.object(m, "source_fingerprint", return_value="a" * 64):
                self.assertEqual(m.run_checks(output, [], ["verify"], False), 1)
                first = result()
                self.assertEqual((first["state"], first["selected_status"], first["overall_status"]),
                                 ("finished", "passed", "incomplete"))
                self.assertEqual(first["attempted"], ["verify"])
                self.assertEqual(first["reused"], [])
                self.assertEqual(first["receipt_sha256"], m.digest(output / "receipt.json"))
                saved = json.loads((output / "receipt.json").read_text())
                self.assertIn("execution_environment", saved["checks"]["verify"])
                self.assertNotIn("execution_environment", first["checks"]["verify"])
                self.assertEqual(first["checks"]["verify"]["log"], saved["checks"]["verify"]["log"])
                frozen = (output / "receipt.json").read_bytes()
                m.Invocation(output, receipt, {"verify"}, [], []).write("finished")
                self.assertEqual((output / "receipt.json").read_bytes(), frozen, "sidecar changed receipt digest")
                self.assertEqual(m.run_checks(output, [], ["verify"], False), 1)
                reused = result()
                self.assertNotEqual(first["invocation_id"], reused["invocation_id"])
                self.assertEqual(reused["reused"], ["verify"])
                self.assertEqual(reused["attempted"], [])
                self.assertEqual(reused["selected_status"], "passed")
                self.assertEqual(len(list((output / "runs").glob("*.json"))), 3)
                for path in (output / "runs").glob("*.json"):
                    self.assertEqual(path.stat().st_mode & 0o777, 0o600)
                events = [json.loads(line) for line in (output / "events.jsonl").read_text().splitlines()]
                self.assertEqual(events[-1]["invocation_id"], reused["invocation_id"])
                self.assertEqual(events[-1]["receipt_sha256"], reused["receipt_sha256"])
                # The actual producer journal projects a final pointer to this exact saved result.
                projector = root / "dev/project-run-events.py"
                projected = subprocess.run([sys.executable, "-B", str(projector), "--compact", str(output / "events.jsonl")],
                                           capture_output=True, text=True, check=True)
                final = json.loads(projected.stdout)["events"][-1]
                self.assertEqual(final["result"], "runs/" + reused["invocation_id"] + ".json")
                self.assertEqual(final["selected_status"], "passed")
                self.assertEqual(json.loads((output / final["result"]).read_text())["receipt_sha256"], final["receipt_sha256"])

    def test_invocation_prerequisite_rerun_stop_capacity_and_interruption(self):
        # This scheduler/reporting fixture supplies synthetic receipts; immutable evidence has separate real fixtures.
        self.enterContext(patch.object(m, "completed_attempt", return_value={"id": "a" * 32, "sha256": "b" * 64}))
        for case in ("prerequisite", "rerun", "blocked", "interrupted", "excluded", "stopped"):
            with self.subTest(case=case), tempfile.TemporaryDirectory(dir="/tmp") as temporary:
                output = Path(temporary)
                checks = {"verify": ["true"], "compatibility": ["true"], "profile:sample": ["true"]}
                receipt = {"version": "test", "profiles": {}, "source_fingerprint": "a" * 64,
                           "candidate_bundle_sha256": "b" * 64, "external_obligations": {},
                           "checks": {name: {"status": "passed" if case in ("rerun", "blocked", "interrupted", "excluded", "stopped") else "pending"}
                                      for name in checks}}
                calls = []
                def execute(name, *args):
                    calls.append(name)
                    if case == "interrupted":
                        m.STOP.set()
                        return {"status": "interrupted", "exit_code": -15, "cleanup_status": "drained"}
                    if case == "blocked":
                        return {"status": "blocked", "exit_code": 4, "termination": "exit", "reason": "capacity_memory"}
                    return {"status": "failed", "exit_code": 23}
                selected = ["profile:sample"] if case in ("prerequisite", "blocked", "interrupted") else []
                with patch.object(m, "load_bound", return_value=(output, receipt)), \
                     patch.object(m, "commands", return_value=checks), \
                     patch.object(m, "source_fingerprint", return_value="a" * 64), \
                     patch.object(m, "save", wraps=m.save) as saved, \
                     patch.object(m, "execute", side_effect=execute):
                    try:
                        if case == "stopped":
                            m.STOP.set()
                        self.assertEqual(m.run_checks(output, [1], selected, case in ("rerun", "blocked", "interrupted", "stopped"),
                                                      exclude=["compatibility"] if case == "excluded" else [], with_vms=True), 1)
                    finally:
                        m.STOP.clear()
                invocation = json.loads(next((output / "runs").glob("*.json")).read_text())
                if case == "prerequisite":
                    self.assertEqual(saved.call_count, 1, "display-only prerequisite summary rewrote the receipt")
                    self.assertEqual(calls, [])
                    self.assertEqual(invocation["attempted"], [])
                    self.assertEqual(invocation["not_started"], [{"check": "profile:sample", "reason": "prerequisite-stop"}])
                elif case == "rerun":
                    self.assertEqual(invocation["selected_status"], "failed")
                    self.assertEqual(invocation["checks"]["compatibility"]["status"], "not-started")
                    self.assertEqual(invocation["checks"]["profile:sample"]["status"], "not-started")
                    self.assertEqual(invocation["reused"], [])
                elif case == "stopped":
                    self.assertEqual(calls, [])
                    self.assertEqual(invocation["attempted"], [])
                    self.assertEqual(invocation["selected_status"], "incomplete")
                    self.assertEqual(invocation["state"], "interrupted")
                    self.assertEqual({item["status"] for item in invocation["checks"].values()}, {"not-started"})
                elif case == "excluded":
                    self.assertEqual(invocation["selected_status"], "passed")
                    self.assertEqual(invocation["overall_status"], "incomplete")
                else:
                    self.assertEqual(invocation["selected_status"], "incomplete")
                    self.assertEqual(invocation["checks"]["profile:sample"]["exit_code"], -15 if case == "interrupted" else 4)
                    self.assertEqual(invocation["state"], "interrupted" if case == "interrupted" else "finished")

    def test_invocation_errors_and_stale_running_do_not_certify_pass(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            output = Path(temporary)
            checks = {"verify": ["true"]}
            receipt = {"version": "test", "profiles": {}, "source_fingerprint": "a" * 64,
                       "candidate_bundle_sha256": "b" * 64, "external_obligations": {},
                       "checks": {"verify": {"status": "passed", "exit_code": 0}}}
            m.save(output, receipt)
            stale = m.Invocation(output, receipt, {"verify"}, [], [])
            self.assertEqual(stale.document["selected_status"], "incomplete")
            stale_bytes = stale.path.read_bytes()
            with patch.object(m, "load_bound", return_value=(output, receipt)), \
                 patch.object(m, "commands", return_value=checks), \
                 patch.object(m, "execute", side_effect=OSError("capture unavailable")):
                with self.assertRaises(OSError):
                    m.run_checks(output, [], [], True)
            self.assertEqual(stale.path.read_bytes(), stale_bytes)
            failed = [json.loads(path.read_text()) for path in (output / "runs").glob("*.json")
                      if path != stale.path][0]
            self.assertEqual((failed["state"], failed["selected_status"], failed["capture_status"]),
                             ("error", "incomplete", "failed"))
            self.assertEqual(failed["checks"]["verify"]["cleanup_status"], "unknown")
            count = len(list((output / "runs").glob("*.json")))
            with patch.object(m, "load_bound", return_value=(output, receipt)), \
                 patch.object(m, "commands", return_value=checks):
                with self.assertRaises(ValueError):
                    m.run_checks(output, [], ["unknown-check"], False)
            self.assertEqual(len(list((output / "runs").glob("*.json"))), count)
            with patch.object(m.Invocation, "write", side_effect=OSError("sidecar unavailable")), \
                 patch.object(m, "load_bound", return_value=(output, receipt)), \
                 patch.object(m, "commands", return_value=checks), \
                 patch.object(m, "execute", side_effect=AssertionError("capture failure dispatched work")):
                with self.assertRaises(OSError):
                    m.run_checks(output, [], [], True)
            self.assertEqual(stale.path.read_bytes(), stale_bytes)

    def test_invocation_capture_failure_preserves_last_successful_receipt(self):
        # This scheduler/reporting fixture supplies synthetic receipts; immutable evidence has separate real fixtures.
        self.enterContext(patch.object(m, "completed_attempt", return_value={"id": "a" * 32, "sha256": "b" * 64}))
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            output = Path(temporary)
            receipt = {"version": "test", "profiles": {}, "source_fingerprint": "a" * 64,
                       "candidate_bundle_sha256": "b" * 64, "external_obligations": {},
                       "checks": {"verify": {"status": "pending"}}}
            save, saves = m.save, []
            def fail_after_initial(output, receipt):
                saves.append(True)
                if len(saves) > 1:
                    raise OSError("receipt capture unavailable")
                save(output, receipt)
            with patch.object(m, "load_bound", return_value=(output, receipt)), \
                 patch.object(m, "commands", return_value={"verify": ["true"]}), \
                 patch.object(m, "save", side_effect=fail_after_initial):
                with self.assertRaises(OSError):
                    m.run_checks(output, [], [], False)
            sidecar = json.loads(next((output / "runs").glob("*.json")).read_text())
            self.assertEqual((sidecar["state"], sidecar["selected_status"], sidecar["overall_status"]),
                             ("error", "incomplete", "incomplete"))
            self.assertIsNone(sidecar["checks"]["verify"]["exit_code"])  # Durable pre-dispatch write failed; no native execution.
            self.assertEqual(sidecar["receipt_sha256"], m.digest(output / "receipt.json"))
            self.assertEqual(json.loads((output / "receipt.json").read_text())["checks"]["verify"]["status"], "pending")
            # Failure to persist the terminal sidecar leaves this invocation running, never a prior result.
            with patch.object(m, "load_bound", return_value=(output, receipt)), \
                 patch.object(m, "commands", return_value={"verify": ["true"]}), \
                 patch.object(m, "source_fingerprint", return_value="a" * 64), \
                 patch.object(m.Invocation, "finish", side_effect=OSError("sidecar capture unavailable")):
                with self.assertRaises(OSError):
                    m.run_checks(output, [], [], False)
            documents = [json.loads(path.read_text()) for path in (output / "runs").glob("*.json")]
            running = next(item for item in documents if item["state"] == "running")
            self.assertEqual(running["selected_status"], "incomplete")
            self.assertNotEqual(running["invocation_id"], sidecar["invocation_id"])

        for case in ("start-capture-error", "stop-during-start"):
            with self.subTest(case=case), tempfile.TemporaryDirectory(dir="/tmp") as temporary:
                output = Path(temporary)
                receipt = {"version": "test", "profiles": {}, "source_fingerprint": "a" * 64,
                           "candidate_bundle_sha256": "b" * 64, "external_obligations": {},
                           "checks": {"verify": {"status": "passed", "exit_code": 0}}}
                write = m.Invocation.write
                injected = []
                def dispatch_write(invocation, *args, **kwargs):
                    if invocation.attempted and not injected:
                        injected.append(True)
                        if case == "start-capture-error":
                            raise OSError("dispatch sidecar capture unavailable")
                        result = write(invocation, *args, **kwargs)
                        m.STOP.set()  # Arrives while persisting the start, before execute.
                        return result
                    return write(invocation, *args, **kwargs)
                with patch.object(m, "load_bound", return_value=(output, receipt)), \
                     patch.object(m, "commands", return_value={"verify": ["true"]}), \
                     patch.object(m, "source_fingerprint", return_value="a" * 64), \
                     patch.object(m.Invocation, "write", dispatch_write), \
                     patch.object(m, "execute", side_effect=AssertionError("undispatched check executed")):
                    try:
                        if case == "start-capture-error":
                            with self.assertRaises(OSError):
                                m.run_checks(output, [], [], True)
                        else:
                            self.assertEqual(m.run_checks(output, [], [], True), 1)
                    finally:
                        m.STOP.clear()
                invocation = json.loads(next((output / "runs").glob("*.json")).read_text())
                self.assertEqual(invocation["state"], "error" if case == "start-capture-error" else "interrupted")
                self.assertEqual(invocation["attempted"], [])
                self.assertEqual(invocation["reused"], [])
                self.assertEqual(invocation["selected_status"], "incomplete")
                self.assertEqual(invocation["checks"]["verify"]["status"], "not-started")
                self.assertEqual(invocation["not_started"], [{"check": "verify", "reason":
                    "dispatch-capture-error" if case == "start-capture-error" else "interrupted-before-dispatch"}])

    def test_zero_workload_exit_does_not_hide_cleanup_or_capture_failure(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            output = Path(temporary)
            script = output / "cleanup.sh"
            script.write_text("printf 'E2E_PHASE phase=cleanup/release state=end duration_seconds=1 exit_code=3\\n'\nexit 0\n")
            result = m.execute("cleanup", ["bash", str(script)], output, output, m.clean_environment())
            self.assertEqual((result["status"], result["exit_code"], result["cleanup_status"]), ("failed", 0, "recorded"))
            self.assertEqual(result["cleanup"]["cleanup/release"]["exit_code"], 3)
            event = m.event
            def capture(output, kind, **fields):
                if kind == "check-result":
                    raise OSError("capture unavailable")
                return event(output, kind, **fields)
            with patch.object(m, "event", side_effect=capture):
                result = m.execute("capture", ["true"], output, output, m.clean_environment())
            self.assertEqual((result["status"], result["exit_code"], result["capture_status"]), ("failed", 0, "failed"))
            self.assertEqual(result["cleanup_status"], "unknown")

    def test_core_vm_catalog_is_pinned_optional_and_selectable(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            checkout = fixture_checkout(directory, optional_vms=True)
            (checkout / "dev/e2e/release-vm-checks.json").write_text(json.dumps({"schema_version": 1, "checks": [
                {"id": "lane-a", "timeout_seconds": 60, "command": ["bash", "dev/e2e/p0-acceptance.sh", "--lane", "a"]},
                {"id": "group/b", "lease": {}, "timeout_seconds": 60, "command": ["bash", "dev/e2e/b.sh"]}]}))
            source, receipt = prepare_fixture(checkout, directory / "candidate")
            self.assertEqual(m.core_vm_checks(source), ["lane-a", "group/b"])
            commands = m.commands(source, "test", receipt["profiles"])
            self.assertEqual(commands["vm:group/b"], ["bash", "dev/e2e/release-vm-check.sh", "group/b"])
            for name in ("vm:lane-a", "vm:group/b"):
                self.assertTrue(m.is_live(name))
                self.assertEqual(receipt["checks"][name], m.OPTIONAL_VM_NOT_RUN)
                self.assertTrue(m.optional_vm_not_run(name, receipt["checks"][name]))
            self.assertEqual(m.select_checks(receipt["checks"], ["vm:group"]), {"vm:group/b"})
            # Candidates prepared before the catalog keep their exact check set.
            _, legacy = prepare_fixture(fixture_checkout(directory / "legacy", optional_vms=True), directory / "legacy-candidate")
            self.assertFalse([name for name in legacy["checks"] if name.startswith("vm:")])

    def test_core_vm_catalog_reports_every_invalid_entry(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            source = Path(temporary)
            (source / "dev/e2e").mkdir(parents=True)
            (source / "dev/e2e/release-vm-checks.json").write_text(json.dumps({"schema_version": 1, "checks": [
                {"id": "slow", "timeout_seconds": 10, "command": ["bash", "dev/e2e/a.sh"]},
                {"id": "outside", "timeout_seconds": 60, "command": ["bash", "../a.sh"]},
                {"id": "typed", "lease": {"vm_count": 2}, "timeout_seconds": 60, "command": ["bash", "dev/e2e/a.sh"]},
                {"id": "slow", "timeout_seconds": 60, "command": ["bash", "dev/e2e/a.sh"]}]}))
            with self.assertRaisesRegex(ValueError, "slow: timeout_seconds.*; outside: command.*; typed: lease.*; slow: duplicate check"):
                m.core_vm_checks(source)

    def test_shipped_core_vm_catalog_names_existing_scripts(self):
        catalog = {"checks": m.core_vm_catalog(root)}
        declarations = json.loads((root / m.CORE_VM_CATALOG).read_text())
        self.assertEqual(declarations["schema_version"], 3)
        self.assertEqual(m.core_vm_checks(root), [entry["id"].removeprefix("vm:") for entry in declarations["checks"]
                                                 if entry["release"] and entry["id"].startswith("vm:")])
        default = next(entry for entry in catalog["checks"] if entry["id"] == "integration-selection/default")
        self.assertEqual(default["command"], ["bash", "dev/e2e/integration-selection.sh", "default"])
        self.assertEqual(default["lease"], {})
        for entry in catalog["checks"]:
            self.assertTrue((root / entry["command"][1]).is_file(), entry["id"])
        baselines = (root / "dev/e2e/published-upgrade-baselines.tsv").read_text().splitlines()
        previous = max((line.split("\t")[0] for line in baselines),
                       key=lambda version: tuple(map(int, version.split("."))))
        self.assertEqual(published_baseline_refusals(root, catalog, previous), [])
        self.assertEqual({entry["id"]: entry["command"][2:] for entry in catalog["checks"]
                          if entry["command"][1] == "dev/e2e/published-upgrade.sh"}, {
            "published-upgrade/anchor": ["anchor", "claude opencode pi"],
            "published-upgrade/0.31.0": ["0.31.0", "all"],
            "published-upgrade/0.32.0": ["0.32.0", "all"],
            "published-upgrade/0.33.0": ["0.33.0", "all"],
            "published-upgrade/0.34.0": ["0.34.0", "all"],
            "published-upgrade/0.35.0": ["0.35.0", "all"],
            "published-upgrade/0.36.0": ["0.36.0", "all"],
            "published-upgrade/0.37.0": ["0.37.0", "all"],
            "published-upgrade/0.38.0": ["0.38.0", "all"],
        })
        for role in ("anchor", "hop"):
            pin = getattr(upgrade_verifier, "published_" + role)(root)
            shell = subprocess.check_output(["bash", "-c",
                '. "$1/dev/e2e/lib-power-upgrade-contracts.sh"; ROOT="$1"; published_' + role, "_", str(root)], text=True)
            self.assertEqual(shell.strip().split("\t"), pin)
            self.assertEqual(pin[3], role)
        self.assertEqual(upgrade_verifier.MINIMUM_BASELINE, upgrade_verifier.published_anchor(root)[0])
        self.assertEqual(upgrade_verifier.MINIMUM_BASELINE_SHA256["amd64"], upgrade_verifier.published_anchor(root)[2])

    def test_published_baseline_contract_reports_independent_violations(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            source = Path(temporary)
            (source / "dev/e2e").mkdir(parents=True)
            (source / "internal/adapters/releaseruntime").mkdir(parents=True)
            policy = source / "internal/adapters/releaseruntime/source_policy.go"
            policy.write_text('const UpdateAnchorVersion = "2.0.0"\nconst UpdateHopVersion = "1.5.0"\n'
                              'var priorUpdateBoundaries = []updateBoundary{}\n')
            (source / "dev/e2e/published-upgrade-baselines.tsv").write_text(
                "1.0.0\t"+"a"*64+"\t"+"b"*64+"\tanchor\n"+
                "1.1.0\t"+"a"*64+"\t"+"b"*64+"\thop\n"+
                "1.2.0\t"+"a"*64+"\t"+"b"*64+"\thop\n"+
                "3.0.0\t"+"c"*64+"\t"+"d"*64+"\trefusal\n")
            catalog = {"checks": [{"id": "anchor-refusal", "command": ["bash", "dev/e2e/published-upgrade.sh", "1.0.0", "refusal"]},
                                  {"id": "hop-refusal", "command": ["bash", "dev/e2e/published-upgrade.sh", "1.1.0", "refusal"]},
                                  {"id": "hop-direct", "command": ["bash", "dev/e2e/published-upgrade.sh", "hop", "none"]}]}
            self.assertEqual(published_baseline_refusals(source, catalog), [
                "expected exactly one hop row",
                "anchor 1.0.0: differs from UpdateAnchorVersion 2.0.0",
                "hop 1.1.0: differs from UpdateHopVersion 1.5.0",
                "hop 1.2.0: differs from UpdateHopVersion 1.5.0",
                "hop 1.5.0: below anchor 2.0.0",
                "refusal 3.0.0: outside the supported refusal window",
                "anchor-refusal: refusal source 1.0.0 has role anchor",
                "hop-refusal: refusal source 1.1.0 has role hop",
                "hop-direct: hop baseline is unavailable"])
            (source / "dev/e2e/published-upgrade-baselines.tsv").write_text("")
            self.assertEqual(published_baseline_refusals(source, catalog), [
                "expected exactly one anchor row", "expected exactly one hop row", "hop 1.5.0: below anchor 2.0.0",
                "anchor-refusal: refusal source 1.0.0 has role None",
                "hop-refusal: refusal source 1.1.0 has role None",
                "hop-direct: hop baseline is unavailable"])
            # A second boundary: the retired pair stays pinned and refusals print the whole chain.
            policy.write_text('const UpdateAnchorVersion = "2.0.0"\nconst UpdateHopVersion = "2.0.1"\n'
                              'var priorUpdateBoundaries = []updateBoundary{\n\t{anchor: "1.0.0", hop: "1.1.0"},\n}\n')
            (source / "dev/e2e/published-upgrade-baselines.tsv").write_text(
                "0.28.0\t"+"a"*64+"\t"+"b"*64+"\trefusal\n"+
                "1.1.0\t"+"a"*64+"\t"+"b"*64+"\tdirect\n"+
                "2.0.0\t"+"a"*64+"\t"+"b"*64+"\tanchor\n"+
                "2.0.1\t"+"a"*64+"\t"+"b"*64+"\thop\n")
            self.assertEqual(published_baseline_refusals(source, {"checks": []}), [
                "prior anchor 1.0.0: expected a refusal or pin baseline, has role None",
                "prior hop 1.1.0: expected a refusal or pin baseline, has role direct"])
            (source / "dev/e2e/published-upgrade-baselines.tsv").write_text("".join(
                f"{version}\t{'a'*64}\t{'b'*64}\t{role}\n" for version, role in
                (("0.28.0", "refusal"), ("1.0.0", "pin"), ("1.1.0", "refusal"), ("2.0.0", "anchor"), ("2.0.1", "hop"))))
            self.assertEqual(published_baseline_refusals(source, {"checks": []}), [])
            self.assertEqual(upgrade_verifier.update_boundaries(source), [("1.0.0", "1.1.0"), ("2.0.0", "2.0.1")])
            self.assertEqual([upgrade_verifier.update_chain(source, version) for version in ("0.28.0", "1.0.0", "2.0.0")], [
                "yard update --version 1.1.0 && yard update --version 2.0.1 && yard update",
                "yard update --version 2.0.1 && yard update", "yard update"])
            policy.write_text('const UpdateAnchorVersion = "2.0.0"\nconst UpdateHopVersion = "2.0.1"\n')
            self.assertEqual(published_baseline_refusals(source, {"checks": []}), [
                "cannot parse the update boundaries in internal/adapters/releaseruntime/source_policy.go"])

    def test_previous_release_requires_direct_row_and_all_agent_check(self):
        catalog = {"checks": m.core_vm_catalog(root)}
        self.assertEqual(published_baseline_refusals(root, catalog, "99.0.0"), [
            "previous release 99.0.0: expected direct baseline",
            "previous release 99.0.0: missing catalog check with all agents"])
        for previous in ("0.28.0", "0.28.1"):
            self.assertEqual(published_baseline_refusals(root, catalog, previous), [])
        catalog["checks"] = [entry for entry in catalog["checks"] if entry["id"] != "published-upgrade/0.38.0"]
        self.assertEqual(published_baseline_refusals(root, catalog, "0.38.0"), [
            "previous release 0.38.0: missing catalog check with all agents"])

    def test_core_vm_check_wrapper_runs_the_declared_command_on_its_slot(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            checkout = Path(temporary)
            (checkout / "dev/e2e").mkdir(parents=True)
            shutil.copy2(root / "dev/e2e/release-vm-check.sh", checkout / "dev/e2e/release-vm-check.sh")
            shutil.copy2(root / "dev/release-acceptance.py", checkout / "dev/release-acceptance.py")
            shutil.copy2(root / "dev/test_declarations.py", checkout / "dev/test_declarations.py")
            record = checkout / "argv"
            for name in ("dev/agent-e2e.sh", "dev/e2e/fixture.sh"):
                (checkout / name).write_text('#!/bin/bash\nprintf "%s\\n" "$0" "$@" >> "$RECORD"\n')
                (checkout / name).chmod(0o755)
            (checkout / "dev/e2e/release-vm-checks.json").write_text(json.dumps({"schema_version": 1, "checks": [
                {"id": "own", "tier": "system-container", "timeout_seconds": 60, "command": ["bash", "dev/e2e/fixture.sh", "--lane", "x"]},
                {"id": "group/leased", "lease": {}, "timeout_seconds": 90, "command": ["bash", "dev/e2e/fixture.sh", "run", "@TOKEN@"]},
                {"id": "typed", "lease": {"type": "android-test"}, "timeout_seconds": 120, "command": ["bash", "dev/e2e/fixture.sh"]}]}))
            def invoke(command):
                record.unlink(missing_ok=True)
                result = subprocess.run(command, cwd=checkout,
                                        env={**os.environ, "RECORD": str(record)}, capture_output=True, text=True)
                return result.returncode, record.read_text().splitlines() if record.exists() else [], result.stderr

            def run(*arguments):
                return invoke(["bash", m.declarations.RELEASE_WRAPPER, *arguments])
            fixture = checkout / "dev/e2e/fixture.sh"
            fixture.write_text(fixture.read_text() + '[ "$SUBYARD_E2E_TIER" = system-container ]\n')
            code, argv, _ = run("own", "--slot", "7")
            self.assertEqual((code, argv[1:]), (0, ["--lane", "x", "--slot", "7"]))
            code, argv, _ = run("group/leased", "--slot", "2")
            self.assertEqual(code, 0)
            self.assertEqual(argv[1:8], ["--slot", "2", "--vm-count", "1", "--vm", "1", "--purpose"])
            self.assertEqual(argv[8:15], ["release-group-leased", "--", "timeout", "--signal=TERM", "--kill-after=60", "90", "bash"])
            self.assertEqual(argv[15:17], ["dev/e2e/fixture.sh", "run"])
            self.assertRegex(argv[17], r"^[0-9]{11,13}$")
            code, argv, _ = run("typed", "--slot", "3")
            self.assertEqual((code, argv[3:7]), (0, ["--type", "android-test", "--vm", "1"]))
            for arguments in (("missing", "--slot", "1"), ("own", "--slot", "0"), ("own", "--slot", "01"), ("own",),
                              ("own", "--slot", "2", "--slot", "7")):
                code, argv, error = run(*arguments)
                self.assertEqual((code, argv), (2, []), arguments)
                self.assertIn("release-vm-check:", error)

            catalog = checkout / m.CORE_VM_CATALOG
            old_checks = json.loads(catalog.read_text())["checks"]
            checks = [{**entry, "id": "vm:" + entry["id"], "release": True, "schedule": "periodic",
                       "images": ["debian-13"], "needs": [], "tier": entry.get("tier", "vm"),
                       "lease": {"type": entry.get("lease", {}).get("type"), "vms": 1, "cpu": None,
                                 "driver": "guest" if "lease" in entry else "controller"}}
                      for entry in old_checks]
            checks.append(checks[0] | {"id": "vm:dispatch-only", "release": False, "schedule": "dispatch"})
            checks.append(checks[2] | {"id": "vm:typed-standard", "lease": checks[2]["lease"] | {"type": "subyard-pair"}})
            smoke = checks[0] | {"id": m.declarations.RELEASE_SMOKE}
            qualified_smoke = smoke | {"id": "vm:" + smoke["id"], "command": ["bash", "dev/e2e/fixture.sh", "--lane", "other"]}
            launch = [sys.executable, "-B", "dev/release-acceptance.py", "launch-check"]
            catalog.write_text(json.dumps({"schema_version": 3, "checks": [*checks, qualified_smoke]}))
            code, argv, _ = run(smoke["id"], "--slot", "7")
            self.assertEqual((code, argv[1:]), (0, ["--lane", "other", "--slot", "7"]))
            code, argv, _ = invoke([*launch, qualified_smoke["id"], "--slot", "7"])
            self.assertEqual((code, argv[1:]), (0, ["--lane", "other", "--slot", "7"]))
            code, argv, error = invoke([*launch, smoke["id"], "--slot", "7"])
            self.assertEqual((code, argv), (2, []))
            self.assertIn("unknown check", error)
            catalog.write_text(json.dumps({"schema_version": 3, "checks": [*checks, smoke, qualified_smoke]}))
            with self.assertRaisesRegex(ValueError, "vm:p0-release-smoke: bare selector collides"):
                m.declarations.load_core(checkout)
            code, argv, error = run(smoke["id"], "--slot", "7")
            self.assertEqual((code, argv), (2, []))
            self.assertIn("bare selector collides", error)
            reserved = qualified_smoke | {"id": qualified_smoke["id"] + "/ubuntu-26.04"}
            catalog.write_text(json.dumps({"schema_version": 3, "checks": [*checks, smoke, reserved]}))
            with self.assertRaisesRegex(ValueError, "reserved for a release smoke image"):
                m.declarations.load_core(checkout)

            checks.append(smoke)
            catalog.write_text(json.dumps({"schema_version": 3, "checks": checks}))
            code, argv, _ = run("own", "--slot", "7")
            self.assertEqual((code, argv[1:]), (0, ["--lane", "x", "--slot", "7"]))
            code, argv, _ = run("typed", "--slot", "3")
            self.assertEqual((code, argv[3:9]), (0, ["--type", "android-test", "--vm-count", "1", "--vm", "1"]))
            code, argv, _ = run("typed-standard", "--slot", "3")
            self.assertEqual((code, argv[3:9]), (0, ["--type", "subyard-pair", "--vm-count", "1", "--vm", "1"]))
            command = m.commands(checkout, "test", {})["vm:p0-release-smoke/ubuntu-26.04"]
            code, argv, _ = invoke([*command, "--slot", "7"])
            self.assertEqual((code, argv[1:]), (0, ["--lane", "x", "--image", "ubuntu-26.04", "--slot", "7"]))
            code, argv, error = run("dispatch-only", "--slot", "7")
            self.assertEqual((code, argv), (2, []))
            self.assertIn("unknown check", error)

    def test_promoted_checks_use_live_dispatch_and_the_declared_launch(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            checkout = fixture_checkout(directory, optional_vms=True)
            shutil.copy2(root / m.declarations.RELEASE_WRAPPER, checkout / m.declarations.RELEASE_WRAPPER)
            core = next(entry for entry in m.declarations.load_core(root)["checks"] if entry["id"] == "periodic:config-sync")
            no_lease = core | {"id": "periodic:no-lease", "release": True, "command": ["bash", "dev/e2e/no-lease.sh"]}
            (checkout / m.CORE_VM_CATALOG).write_text(json.dumps({"schema_version": 3, "checks": [core | {"release": True}, no_lease]}))
            lease = LANE_CONTROLLER.replace("record grant type=subyard-pair vms=2 base=$(printf %064d 0)",
                                            "record grant type=subyard-pair vms=1 base=$(printf %064d 0) image=debian-13 arch=amd64")
            (checkout / core["command"][1]).write_text(lease)
            (checkout / no_lease["command"][1]).write_text("exit 0\n")

            name = "fixture-owner"
            profile_path = f"config/profiles/{name}/tests/e2e/acceptance.sh"
            (checkout / "dev/test-profiles.sh").write_text(f"printf '%s\\n' 'runner\t{name}\t{profile_path}'\n")
            (checkout / profile_path).parent.mkdir(parents=True)
            (checkout / profile_path).write_text(lease)
            service = {"id": f"profile:{name}/service-container", "command": ["bash", profile_path],
                       "tier": "vm", "needs": ["kvm", "nested-vm"], "release": False, "schedule": "dispatch",
                       "images": list(m.declarations.IMAGES), "timeout_seconds": 7200,
                       "lease": {"driver": "controller", "type": None, "vms": 1, "cpu": None}}
            guest = service | {"id": f"profile:{name}/guest", "release": True,
                               "lease": {"driver": "guest", "type": "subyard-pair", "vms": 1, "cpu": None}}
            aggregate = service | {"id": f"profile:{name}"}
            profile_checks = [aggregate, service | {"release": True}, guest]
            manifest = (checkout / profile_path).with_name("acceptance-lanes.json")
            manifest.write_text(json.dumps({"schema_version": 3, "checks": profile_checks}))
            inventory = m.profile_inventory(checkout)
            with self.assertRaisesRegex(ValueError, "both aggregate and lane release checks"):
                manifest.write_text(json.dumps({"schema_version": 3, "checks": [aggregate | {"release": True}, *profile_checks[1:]]}))
                m.profile_inventory(checkout)
            manifest.write_text(json.dumps({"schema_version": 3, "checks": profile_checks}))

            agent = checkout / "dev/agent-e2e.sh"
            agent.write_text('#!/bin/bash\nprintf "guest arg=%s\\n" "$@"\nset -- "$2"\n' + lease)
            tools = checkout / "bin"
            tools.mkdir()
            timeout = tools / "timeout"
            timeout.write_text('#!/bin/bash\nprintf "timeout seconds=%s\\n" "$3"\nshift 3\nexec "$@"\n')
            timeout.chmod(0o700)
            commands = m.commands(checkout, "test", inventory)
            physical = {entry["id"] for entry in (core, no_lease, service, guest)}
            self.assertNotIn(aggregate["id"], commands)
            self.assertEqual(set(commands) & physical, physical)
            output = directory / "candidate"
            output.mkdir()
            receipt = {"version": "test", "profiles": inventory, "source_fingerprint": "a" * 64,
                       "candidate_bundle_sha256": "b" * 64,
                       "external_obligations": {}, "checks": {key: {"status": "pending" if key in physical else "passed"}
                                                              for key in commands}}
            with patch.object(m, "load_bound", return_value=(checkout, receipt)), \
                 patch.object(m, "execution_environment", return_value={}), \
                 patch.object(m, "source_fingerprint", return_value=receipt["source_fingerprint"]), \
                 patch.object(m, "completed_attempt", return_value={"id": "a" * 32, "sha256": "b" * 64}), \
                 patch.dict(os.environ, {"PATH": str(tools) + os.pathsep + os.environ["PATH"]}):
                with redirect_stdout(io.StringIO()), redirect_stderr(io.StringIO()):
                    report = m.preflight(output, only=sorted(physical))
                self.assertEqual({item["id"] for item in report["checks"] if item["physical"]}, physical)
                self.assertEqual(m.run_checks(output, [2], sorted(physical), False), 1)

            for entry in (core, service, guest, no_lease):
                with self.subTest(check=entry["id"]):
                    result = receipt["checks"][entry["id"]]
                    self.assertEqual(result["slot"], 2)
                    self.assertEqual(result["command"], commands[entry["id"]])
                    self.assertEqual(result["status"], "failed" if entry == no_lease else "passed")
                    self.assertEqual(result["environment_evidence"], "unknown" if entry == no_lease else "recorded")
                    log = (output / result["log"]).read_text()
                    if entry == guest:
                        self.assertIn("guest arg=--vm-count\nguest arg=1\n", log)
                        self.assertIn("guest arg=--kill-after=60\nguest arg=7200\n", log)
                    else:
                        self.assertIn(f"timeout seconds={entry['timeout_seconds']}\n", log)

    def test_live_failure_reuses_slot_after_broker_confirmation(self):
        # This scheduler fixture supplies synthetic receipts; immutable evidence has separate real fixtures.
        self.enterContext(patch.object(m, "completed_attempt", return_value={"id": "a" * 32, "sha256": "b" * 64}))
        lease = {"status": "failed", "termination": "exit", "exit_code": 1, "duration_seconds": 1,
                 "environment_evidence": "recorded", "environments": [], "cleanup_status": "recorded",
                 "cleanup": {"guest-cleanup": {"exit_code": 0}, "lease-release": {"exit_code": 0}}}
        for name, failure in (("lease", lease),
                              ("cleanup", {**lease, "exit_code": 3}),
                              ("cleanup-phase", {**lease, "cleanup": {**lease["cleanup"], "guest-cleanup": {"exit_code": 1}}}),
                              ("no-cleanup-witness", {**lease, "cleanup": {}, "cleanup_status": "unknown"}),
                              ("no-lease-release", {**lease, "cleanup": {"guest-cleanup": {"exit_code": 0}}}),
                              ("failed-lease-release", {**lease, "cleanup": {**lease["cleanup"], "lease-release": {"exit_code": 1}}}),
                              ("unallocated", {**lease, "environment_evidence": "unknown"}),
                              ("timeout", {**lease, "termination": "timeout", "exit_code": 124})):
            with self.subTest(name=name), tempfile.TemporaryDirectory(dir="/tmp") as temporary:
                output = Path(temporary)
                names = ["verify", "vm:one", "vm:two"]
                checks = {item: ["true"] for item in names}
                receipt = {"version": "test", "profiles": {}, "source_fingerprint": "a" * 64,
                           "candidate_bundle_sha256": "b" * 64, "external_obligations": {},
                           "checks": {item: {"status": "passed" if item == "verify" else "pending"} for item in names}}
                calls = []
                def execute(check, command, root, output, env, slot=None):
                    calls.append(check)
                    return dict(failure) if check == "vm:one" else {"status": "passed", "exit_code": 0, "duration_seconds": 1}
                with patch.object(m, "load_bound", return_value=(output / "source", receipt)), \
                     patch.object(m, "commands", return_value=checks), \
                     patch.object(m, "source_fingerprint", return_value="a" * 64), \
                     patch.object(m, "execute", side_effect=execute), \
                     patch.object(m, "broker_slots", return_value={1: "available"}) as broker:
                    self.assertEqual(m.run_checks(output, [1], [], False, with_vms=True), 1)
                self.assertEqual(broker.call_count, 2)
                self.assertEqual(calls, ["vm:one", "vm:two"])
                persisted = json.loads((output / "receipt.json").read_text())
                self.assertEqual(persisted["checks"]["vm:one"]["status"], "failed")
                self.assertEqual(persisted["checks"]["vm:two"]["status"], "passed")
                self.assertEqual(persisted["result"], "failed")

    def test_single_collector_lock(self):
        with tempfile.TemporaryDirectory() as temporary:
            output = Path(temporary)
            with m.acceptance_lock(output):
                with self.assertRaisesRegex(ValueError, "already in use"):
                    with m.acceptance_lock(output):
                        self.fail("second collector acquired lock")
            self.assertEqual((output / "collector.lock").stat().st_mode & 0o777, 0o600)


def split_catalog_checkout(directory):
    """A synthetic catalog whose split-covered full check requires one sibling check."""
    checkout = fixture_checkout(directory, optional_vms=True)
    (checkout / "dev/e2e/release-vm-check.sh").write_text(
        LANE_CONTROLLER)
    (checkout / m.CORE_VM_CATALOG).write_text(json.dumps({"schema_version": 1, "checks": [
        {"id": "p0-full", "command": ["bash", "dev/e2e/release-vm-check.sh", "--split-covered"],
         "requires": ["p0-split"], "timeout_seconds": 60},
        {"id": "p0-split", "command": ["bash", "dev/e2e/release-vm-check.sh"], "timeout_seconds": 60}]}))
    return checkout


def run_live(output, root, receipt, name):
    result = m.execute(name, m.commands(root, "test", receipt["profiles"])[name], root, output, m.clean_environment(), slot=1)
    assert result["status"] == "passed", result
    result["execution_environment"] = receipt["environment"]
    result["original_attempt"] = m.completed_attempt(output, root, receipt, name, result)
    receipt["checks"][name] = result
    m.save(output, receipt)


class FullSplitRequirement(unittest.TestCase):
    def assert_requires_split(self, receipt, owner="vm:p0-full", split=("vm:p0-split",)):
        # Every other check passes: the aggregate then depends only on the split checks.
        forged = copy.deepcopy(receipt)
        for name in forged["checks"]:
            if name not in split:
                forged["checks"][name] = {"status": "passed"}
        m.update_result(forged)
        self.assertEqual(forged["result"], "incomplete")
        for name in split:
            forged["checks"][name] = {"status": "passed"}
        m.update_result(forged)
        self.assertEqual(forged["result"], "passed")

    def test_shipped_requirements_match_the_p0_split_lanes(self):
        # Independent of the collector: the P0 script's split lanes and the raw catalog commands.
        lanes = subprocess.check_output(["bash", "dev/e2e/p0-acceptance.sh", "--list-lanes"], cwd=root, text=True)
        split = next(line.split("\t", 1)[1].split() for line in lanes.splitlines() if line.startswith("split-covered\t"))
        catalog = [entry for entry in json.loads((root / m.CORE_VM_CATALOG).read_text())["checks"] if entry["release"]]
        owner = [entry["id"] for entry in catalog if "--split-covered" in entry["command"]]
        lane_checks = {entry["command"][3]: entry["id"] for entry in catalog
                       if entry["command"][1:3] == ["dev/e2e/p0-acceptance.sh", "--lane"] and len(entry["command"]) == 4}
        self.assertEqual(len(owner), 1)
        self.assertEqual({name: set(required) for name, required in m.core_vm_requirements(root).items()},
                         {owner[0]: {lane_checks[lane] for lane in split}})

    def test_periodic_physical_diagnostics_are_outside_release_acceptance(self):
        names = {"cleanup-acceptance", "sudo-terminal-ownership", "zabbly-download-smoke"}
        scripts = {f"dev/e2e/{name}.sh" for name in names}
        commands = m.commands(root, "0.0.0", m.profile_inventory(root))
        catalog = m.core_vm_catalog(root)
        self.assertFalse(names & {name.rsplit(":", 1)[-1] for name in commands})
        for command in [*commands.values(), *(entry["command"] for entry in catalog)]:
            self.assertFalse(scripts.intersection(command or []))

    def test_catalog_requirements_fail_loudly(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            checkout = split_catalog_checkout(Path(temporary))
            path = checkout / m.CORE_VM_CATALOG
            document = json.loads(path.read_text())
            for change, message in ((lambda d: d["checks"][0].pop("requires"), "needs the checks that run its split lanes"),
                                    (lambda d: d["checks"][0].update(requires=["absent"]), "distinct other catalog checks"),
                                    (lambda d: d["checks"][1].update(requires=["p0-full"]), "only to a --split-covered")):
                mutated = copy.deepcopy(document)
                change(mutated)
                path.write_text(json.dumps(mutated))
                with self.subTest(message=message), self.assertRaisesRegex(ValueError, message):
                    m.core_vm_requirements(checkout)

    def test_aggregate_counts_requirements_of_any_recorded_owner_state(self):
        base = {"version": "test", "external_obligations": {}, "requirements": {"vm:p0-full": ["vm:p0-split"]},
                "checks": {"verify": {"status": "passed"}, "vm:p0-full": m.OPTIONAL_VM_NOT_RUN.copy(),
                           "vm:p0-split": m.OPTIONAL_VM_NOT_RUN.copy()}}
        for owner, expected in ((m.OPTIONAL_VM_NOT_RUN.copy(), "passed"), ({"status": "passed"}, "incomplete"),
                                ({"status": "failed"}, "failed"), ({"status": "pending"}, "incomplete")):
            receipt = copy.deepcopy(base)
            receipt["checks"]["vm:p0-full"] = owner
            m.update_result(receipt)
            self.assertEqual(receipt["result"], expected, owner)
        receipt = copy.deepcopy(base)
        receipt["checks"]["vm:p0-full"] = {"status": "passed"}
        del receipt["checks"]["vm:p0-split"]
        m.update_result(receipt)
        self.assertEqual(receipt["result"], "incomplete")

    def test_prepare_records_and_binds_requirements(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            output = directory / "candidate"
            _, receipt = prepare_fixture(split_catalog_checkout(directory), output)
            self.assertEqual(receipt["requirements"], {"vm:p0-full": ["vm:p0-split"]})
            with redirect_stdout(io.StringIO()), redirect_stderr(io.StringIO()):
                report = m.preflight(output, only=["vm:p0-full"], with_vms=True)
            rows = {item["id"]: item for item in report["checks"]}
            self.assertTrue(rows["vm:p0-split"]["required"] and rows["vm:p0-split"]["selected"])
            # A recorded but unselected owner still makes its split check required.
            recorded = copy.deepcopy(receipt)
            recorded["checks"]["vm:p0-full"] = {"status": "pending"}
            m.save(output, recorded)
            with redirect_stdout(io.StringIO()), redirect_stderr(io.StringIO()):
                report = m.preflight(output)
            rows = {item["id"]: item for item in report["checks"]}
            self.assertTrue(rows["vm:p0-split"]["required"] and not rows["vm:p0-split"]["selected"])
            forged = copy.deepcopy(receipt)
            forged["requirements"] = {}
            m.save(output, forged)
            with self.assertRaisesRegex(ValueError, "check requirements changed"):
                m.load_bound(output)

    def test_summary_and_worktree_preflight_report_required_split_checks(self):
        receipt = {"external_obligations": {}, "requirements": {"vm:p0-full": ["vm:p0-split"]},
                   "reproducible_result": "incomplete", "result": "incomplete",
                   "checks": {"vm:p0-full": {"status": "passed"}, "vm:p0-split": m.OPTIONAL_VM_NOT_RUN.copy(),
                              "vm:other": m.OPTIONAL_VM_NOT_RUN.copy()}}
        with redirect_stdout(io.StringIO()) as printed:
            m.print_acceptance_summary(Path("/output"), receipt)
        lines = printed.getvalue().splitlines()
        self.assertIn("ACCEPTANCE vm_optional_not_run=vm:other status=not-run", lines)
        self.assertIn("ACCEPTANCE vm_required=vm:p0-split status=not-run reason=required-by-vm:p0-full", lines)
        with redirect_stdout(io.StringIO()), redirect_stderr(io.StringIO()):
            report = m.preflight(only=["vm:p0-full"], with_vms=True)
        rows = {item["id"]: item for item in report["checks"]}
        for name in m.core_vm_requirements(root)["vm:p0-full"]:
            self.assertTrue(rows[name]["required"] and rows[name]["selected"], name)

    def test_run_only_full_runs_its_split_checks(self):
        # Synthetic receipt: an otherwise passing candidate with optional VM checks not run.
        self.enterContext(patch.object(m, "completed_attempt", return_value={"id": "a" * 32, "sha256": "b" * 64}))
        self.enterContext(patch.object(m, "broker_slots", return_value={1: "available"}))
        checks = {name: ["true"] for name in ("verify", "p0-release-smoke", "vm:p0-full", "vm:p0-split")}
        for case, split, rerun, exclude, calls_expected, code, result in (
                ("fresh", m.OPTIONAL_VM_NOT_RUN.copy(), False, [], ["vm:p0-full", "vm:p0-split"], 0, "passed"),
                ("passed-split-not-rerun", {"status": "passed"}, True, [], ["vm:p0-full"], 0, "passed"),
                ("excluded-split", m.OPTIONAL_VM_NOT_RUN.copy(), False, ["vm:p0-split"], ["vm:p0-full"], 1, "incomplete")):
            with self.subTest(case=case), tempfile.TemporaryDirectory() as temporary:
                output = Path(temporary)
                receipt = {"version": "test", "profiles": {}, "source_fingerprint": "a" * 64,
                           "candidate_bundle_sha256": "b" * 64, "external_obligations": {},
                           "requirements": {"vm:p0-full": ["vm:p0-split"]},
                           "checks": {"verify": {"status": "passed"}, "p0-release-smoke": {"status": "passed"},
                                      "vm:p0-full": m.OPTIONAL_VM_NOT_RUN.copy(), "vm:p0-split": split}}
                calls, stdout = [], io.StringIO()
                def execute(name, *args, **kwargs):
                    calls.append(name)
                    return {"status": "passed", "exit_code": 0}
                with patch.object(m, "load_bound", return_value=(output, receipt)), \
                     patch.object(m, "commands", return_value=checks), \
                     patch.object(m, "execution_environment", return_value={}), \
                     patch.object(m, "source_fingerprint", return_value="a" * 64), \
                     patch.object(m, "execute", side_effect=execute), redirect_stdout(stdout):
                    self.assertEqual(m.run_checks(output, [1], ["vm:p0-full"], rerun, exclude=exclude), code)
                self.assertEqual(calls, calls_expected)
                self.assertEqual(receipt["result"], result)
                self.assertIn("overall=" + result, stdout.getvalue())
                invocation = json.loads(next((output / "runs").glob("*.json")).read_text())
                selected = ["vm:p0-full"] if exclude else ["vm:p0-full", "vm:p0-split"]
                self.assertEqual((invocation["selected"], invocation["requested"]), (selected, ["vm:p0-full", "vm:p0-split"]))
                if exclude:
                    # Required, not run, and recorded as an operator exclusion that keeps the result incomplete.
                    self.assertEqual(receipt["checks"]["vm:p0-split"]["status"], "pending")
                    self.assertEqual(receipt["operator_exclusions"], ["vm:p0-split"])

    def test_imported_full_requires_split_checks(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            checkout = split_catalog_checkout(directory)
            source, target = directory / "source", directory / "target"
            source_root, old = prepare_fixture(checkout, source)
            run_live(source, source_root, old, "vm:p0-full")
            prepare_fixture(checkout, target)
            with redirect_stdout(io.StringIO()):
                self.assertEqual(m.import_evidence(target, source, ["vm:p0-full"]), 0)
            _, receipt = m.load_bound(target)
            self.assertTrue(receipt["checks"]["vm:p0-full"]["inherited"])
            self.assertEqual(receipt["checks"]["vm:p0-split"], m.OPTIONAL_VM_NOT_RUN)
            self.assert_requires_split(receipt)

    def test_transferred_full_requires_split_checks(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            directory = Path(temporary)
            checkout = split_catalog_checkout(directory)
            source, target, name = directory / "source", directory / "target", "vm:p0-full"
            source_root, old = prepare_fixture(checkout, source)
            run_live(source, source_root, old, name)
            (checkout / "reviewed-document.txt").write_text("Unrelated reviewed fixture documentation\n")
            with patch.dict(os.environ, {"SUBYARD_FIXTURE_GENERATED_AT": "2026-01-02T00:00:00Z"}):
                _, current = prepare_fixture(checkout, target)
            request = {"schema_version": 1, "target": m.transfer_candidate(current), "checks": [
                {"check": name, "source": str(source), "attempt": old["checks"][name]["original_attempt"], "review": None}]}
            path = directory / "batch.json"
            path.write_text(json.dumps(request))
            with redirect_stdout(io.StringIO()):
                review = m.transfer_batch(target, path, plan=True)["checks"][0]["review_draft"]
            review["review"] = {"unchanged_scope": "Only synthetic documentation changed", "reason": "Reviewed fixture delta",
                                "authorization_reference": "operator:batch-fixture"}
            review_path = directory / "review.json"
            review_path.write_text(json.dumps(review))
            request["checks"][0]["review"] = {"path": str(review_path), "sha256": m.digest(review_path)}
            path.write_text(json.dumps(request))
            with redirect_stdout(io.StringIO()):
                self.assertEqual(m.transfer_batch(target, path), 0)
            _, receipt = m.load_bound(target)
            self.assertTrue(receipt["checks"][name]["inherited"])
            self.assertEqual(receipt["checks"]["vm:p0-split"], m.OPTIONAL_VM_NOT_RUN)
            self.assert_requires_split(receipt)


class LiveRetry(unittest.TestCase):
    def retry(self, output, check):
        return subprocess.run([sys.executable, "-B", str(root / "dev/release-acceptance.py"), "retry", "--output", str(output), check],
                              text=True, capture_output=True, timeout=60)

    def raw(self, output, payload):
        with m.socket.socket(m.socket.AF_UNIX, m.socket.SOCK_STREAM) as client:
            client.connect(m.control_address(output))
            try:
                client.sendall(payload)
            except BrokenPipeError:
                pass  # A refused peer can get its reply before the collector reads the request.
            return m.read_message(client)

    def test_control_exit_stops_its_server_before_releasing_the_address(self):
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            output = Path(temporary)
            for _ in range(20):
                before = set(threading.enumerate())
                with m.control(output):
                    pass
                # A server thread still in accept would hold the socket and fail the next bind.
                self.assertEqual(set(threading.enumerate()) - before, set())
                with m.socket.socket(m.socket.AF_UNIX, m.socket.SOCK_STREAM) as probe:
                    probe.bind(m.control_address(output))

    def test_second_process_retries_one_lane_while_sibling_runs_and_idle_retry_runs_it(self):
        self.enterContext(patch.object(m, "completed_attempt", return_value={"id": "a" * 32, "sha256": "b" * 64}))
        self.enterContext(patch.object(m, "SLOT_POLL_SECONDS", 0.2))
        self.enterContext(patch.object(m, "broker_slots", return_value={1: "available", 2: "available"}))
        killed, done, long = "profile:sample/killed", "profile:sample/done", "profile:sample/long"
        checks = {name: ["true"] for name in ("verify", killed, done, long)}
        receipt = {"version": "test", "profiles": {}, "source_fingerprint": "a" * 64, "candidate_bundle_sha256": "b" * 64,
                   "external_obligations": {}, "checks": {name: {"status": "pending"} for name in checks}}
        receipt["checks"]["verify"] = {"status": "passed"}
        started, release = [], threading.Event()
        def execute(name, command, root, output, env, slot=None):
            started.append((name, slot))
            if name == long:
                self.assertTrue(release.wait(60))
            if name == killed and len([item for item in started if item[0] == killed]) == 1:
                return {"status": "failed", "exit_code": -9, "termination": "signal", "signal": 9}
            return {"status": "passed", "exit_code": 0}
        def until(condition):
            deadline = time.monotonic() + 30
            while not condition():
                self.assertLess(time.monotonic(), deadline)
                time.sleep(0.05)
        with tempfile.TemporaryDirectory(dir="/tmp") as temporary:
            output = Path(temporary)
            self.enterContext(patch.object(m, "load_bound", return_value=(output, receipt)))
            self.enterContext(patch.object(m, "commands", return_value=checks))
            self.enterContext(patch.object(m, "source_fingerprint", return_value="a" * 64))
            self.enterContext(patch.object(m, "execute", side_effect=execute))
            outcome = []
            def collector():
                with m.control(output), redirect_stdout(io.StringIO()):
                    outcome.append(m.run_checks(output, (1, 2), [], False, with_vms=True))
            thread = threading.Thread(target=collector)
            thread.start()
            until(lambda: receipt["checks"][killed]["status"] == "failed" and any(name == long for name, _ in started))
            with self.assertRaisesRegex(ValueError, "already in use"), m.control(output):
                pass
            refusals = {done: "refused: status is passed; force it with run --only CHECK --rerun after this collector finishes",
                        "verify": "refused: not selected by the running collector; retry after it finishes (hosted checks: wait or use retry-hosted)"}
            for name, reason in refusals.items():
                result = self.retry(output, name)
                self.assertEqual((result.returncode, result.stdout.strip()), (1, reason), result.stderr)
            result = self.retry(output, long)
            self.assertEqual(result.returncode, 1)
            self.assertRegex(result.stdout, r"^refused: running on slot-[12]$")
            self.assertEqual(self.raw(output, b"not json\n"), {"accepted": False, "reason": "refused: malformed request"})
            self.assertEqual(self.raw(output, b'{"action": ["retry"]}\n')["reason"], "refused: malformed request")
            with patch.object(m.os, "geteuid", return_value=os.geteuid() + 1):
                self.assertEqual(self.raw(output, b'{"action": "retry", "check": "x"}\n')["reason"], "refused: request from another user")
            result = self.retry(output, killed)
            self.assertEqual((result.returncode, result.stdout.strip()), (0, f"accepted: {killed} queued"), result.stderr)
            until(lambda: receipt["checks"][killed]["status"] == "passed")
            self.assertEqual(receipt["checks"][done]["status"], "passed")
            release.set()
            thread.join(60)
            self.assertEqual(outcome, [0])
            # No runner after the command: the idle path needs a real frozen candidate.
            self.assertEqual(self.retry(output, killed).returncode, 2)
            self.assertEqual([name for name, _ in started].count(killed), 2)
            # With no runner, retry runs the one check under the collector lock.
            receipt["checks"][killed] = {"status": "failed"}
            with patch.object(sys, "argv", ["release-acceptance.py", "retry", "--output", str(output), "--slot-count", "1", killed]), \
                 redirect_stdout(io.StringIO()):
                self.assertEqual(m.main(), 0)
            self.assertEqual(started[-1], (killed, 1))
            self.assertEqual(receipt["checks"][long]["status"], "passed")


class PreparationCounting(unittest.TestCase):
    def test_profile_preflights_count_only_under_a_preflight_policy(self):
        inventory = {"declared": {"kind": "runner", "preflight": ["true"]}, "plain": {"kind": "runner"}}
        with tempfile.TemporaryDirectory() as temporary:
            frozen = Path(temporary)
            (frozen / "dev").mkdir()
            (frozen / "dev/release-acceptance.py").write_text("CI_PREPARED_CHECKS = {}\n")
            (frozen / ".github/workflows").mkdir(parents=True)
            workflow = frozen / ".github/workflows/release.yml"
            shutil.copyfile(root / ".github/workflows/release.yml", workflow)
            self.assertIn(m.git_blob_sha(workflow.read_bytes()), m.CI_PREFLIGHT_POLICIES)
            self.assertEqual(m.ci_prepared_checks(frozen, inventory),
                             {**m.CI_PREPARED_CHECKS, "profile-preflight:declared": "host-free-verify"})
            self.assertEqual(m.ci_prepared_result("profile-preflight:declared", "r1-a1"), ["ci-prepared", "r1-a1", "host-free-verify"])
            # An earlier counted policy runs no preflights: they stay pending for the collector.
            with patch.object(m, "CI_PREFLIGHT_POLICIES", frozenset()):
                self.assertEqual(m.ci_prepared_checks(frozen, inventory), m.CI_PREPARED_CHECKS)
            with patch.object(m, "CI_COUNTED_POLICIES", frozenset()):
                self.assertEqual(m.ci_prepared_checks(frozen, inventory), {})
        self.assertIsNone(m.ci_prepared_job("profile:declared"))

    def test_run_preflights_reports_every_failure(self):
        inventory = {"a": {"kind": "runner", "preflight": ["false"]}, "b": {"kind": "runner", "preflight": ["true"]},
                     "c": {"kind": "runner", "preflight": ["false"]}, "d": {"kind": "runner"}}
        with patch.object(m, "profile_inventory", return_value=inventory), \
             redirect_stdout(io.StringIO()) as printed, redirect_stderr(io.StringIO()) as errors:
            self.assertEqual(m.run_preflights(root), 1)
        self.assertEqual([line for line in printed.getvalue().splitlines() if "exit" in line],
                         ["PREFLIGHT a: exit 1", "PREFLIGHT b: exit 0", "PREFLIGHT c: exit 1"])
        self.assertEqual(errors.getvalue(), "PREFLIGHT failed: a,c\n")


class HostedInventory(unittest.TestCase):
    def test_nested_cpu_placement_follows_candidate_declarations(self):
        name = "profile:fixture"
        pinned = (name, "profile:android/share")
        entry = {"tier": "runner", "needs": ["nested-vm"], "lease": {"cpu": None}}
        with patch.object(m, "CI_HOSTED_CHECKS", frozenset(pinned)), \
             patch.object(m, "check_declarations", return_value=dict.fromkeys(pinned, entry)):
            self.assertEqual(m.hosted_nested_checks(root, {}), {name})
            entry["needs"] = []
            self.assertEqual(m.hosted_nested_checks(root, {}), set())
        # Older frozen candidates declared the same policy with a literal set in the collector.
        with tempfile.TemporaryDirectory() as temporary, \
             patch.object(m, "CI_HOSTED_CHECKS", frozenset(pinned)), \
             patch.object(m, "check_declarations", return_value={name: {}}):
            frozen = Path(temporary)
            (frozen / "dev").mkdir()
            (frozen / "dev/release-acceptance.py").write_text(
                f"CI_HOSTED_NESTED = CI_HOSTED_CHECKS & frozenset({{ {name!r} }})\n"
                "raise AssertionError('candidate executed')\n")
            self.assertEqual(m.hosted_nested_checks(frozen, {}), {name})

    def test_pre_intel_candidate_keeps_frozen_cpu_placement(self):
        ordinary, nested = "profile:fixture", "vm:p0-full"
        frozen_entries = {ordinary: {"needs": ["reboot"]}, nested: {"needs": ["kvm"]}}
        controller_entries = {
            ordinary: {"needs": ["nested-vm"], "lease": {"cpu": None}},
            nested: {"needs": [], "lease": {"cpu": None}},
        }
        with tempfile.TemporaryDirectory() as temporary, \
             patch.object(m, "CI_HOSTED_CHECKS", {ordinary, nested}), \
             patch.object(m, "profile_inventory", return_value={}), \
             patch.object(m, "check_declarations", side_effect=[frozen_entries, controller_entries]):
            self.assertEqual(m.hosted_nested_checks(Path(temporary), {}), {nested})

    def test_runner_tier_hosted_check_leases_its_own_runner(self):
        # The share lane needs a responsive emulator UI; a VM inside the hosted runner VM is too slow.
        self.assertEqual(m.CI_HOSTED_RUNNER, {"profile:android/share"})
        hosted = ("SUBYARD_E2E_TIER", "GITHUB_ACTIONS", "RUNNER_ENVIRONMENT")
        environment = {key: value for key, value in os.environ.items() if key not in hosted}
        broker = []
        def status(command, **kwargs):
            broker.append(command)
            raise subprocess.CalledProcessError(1, command)
        with patch.dict(os.environ, dict(environment, SUBYARD_CI_VM_TIER="1"), clear=True), \
             patch.object(m.subprocess, "check_output", side_effect=status):
            self.assertEqual(m.local_lease_tier("runner"), "vm")
            # Outside a GitHub-hosted job the runner tier variable grants nothing; the broker decides.
            for local in ({"SUBYARD_E2E_TIER": "runner"},
                          {"SUBYARD_E2E_TIER": "runner", "GITHUB_ACTIONS": "true"},
                          {"SUBYARD_E2E_TIER": "runner", "GITHUB_ACTIONS": "true", "RUNNER_ENVIRONMENT": "self-hosted"}):
                with self.subTest(local=local), patch.dict(os.environ, local):
                    self.assertEqual(m.local_lease_tier("runner"), "vm")
                    broker.clear()
                    self.assertEqual(m.broker_slots(m.clean_environment()), {})
                    self.assertEqual(len(broker), 1)
            os.environ.update(SUBYARD_E2E_TIER="runner", GITHUB_ACTIONS="true", RUNNER_ENVIRONMENT="github-hosted")
            self.assertEqual(m.local_lease_tier("runner"), "runner")
            self.assertEqual(m.local_lease_tier("vm"), "vm")
            # Child environments never carry the hosted tier; the collector's own environment does.
            self.assertEqual(m.broker_slots(m.clean_environment()), {1: "available"})
        # The full release level requires a VM for every physical check except CI_HOSTED_RUNNER.
        runner = {"tier": "runner", "needs": ["kvm"]}
        self.assertEqual(m.resolve_tier(runner, "full"), "vm")
        self.assertEqual(m.resolve_tier(runner, "full", "profile:android/full"), "vm")
        self.assertEqual(m.resolve_tier(runner, "full", "profile:android/share"), "runner")
        self.assertEqual(m.resolve_tier({}, "full", "profile:android/share"), "vm")
        inventory = m.profile_inventory(m.ROOT)
        self.assertFalse(m.CI_HOSTED_RUNNER & m.hosted_nested_checks(m.ROOT, inventory))
        full = m.placement_tiers(m.ROOT, inventory, "full")
        self.assertEqual({name for name, tier in full.items() if tier != "vm"}, {"profile:android/share"})
        self.assertEqual(m.placement_tiers(m.ROOT, inventory, "ordinary")["profile:android/share"], "runner")
        for check, tier in (("profile:android/share", "runner"), ("profile:android/full", "vm")):
            with patch.object(sys, "argv", ["release-acceptance.py", "hosted-tier", check]), \
                 redirect_stdout(io.StringIO()) as printed:
                self.assertEqual(m.main(), 0)
            self.assertEqual(printed.getvalue(), tier + "\n")
        for check, placement in (("profile:android/full", "vm 3"), ("vm:p0-full", "vm")):
            with patch.object(sys, "argv", ["release-acceptance.py", "hosted-tier", check, "--with-cpu"]), \
                 redirect_stdout(io.StringIO()) as printed:
                self.assertEqual(m.main(), 0)
            self.assertEqual(printed.getvalue(), placement + "\n")

    def test_runner_tier_hosted_run_needs_no_broker(self):
        # The hosted share job has no test-VM service: a broker status call fails there.
        name = "profile:android/share"
        self.enterContext(patch.object(m, "completed_attempt", return_value={"id": "a" * 32, "sha256": "b" * 64}))
        check_output = m.subprocess.check_output
        status_calls = []
        def broker_unavailable(command, **kwargs):
            if "--status" in command:
                status_calls.append(command)
                raise subprocess.CalledProcessError(1, command)
            return check_output(command, **kwargs)
        started = []
        def execute(check, command, root, output, env, slot=None):
            started.append((check, slot, env.get("SUBYARD_E2E_TIER")))
            grant = m.grant_environments([("runner", 1, "b" * 64, "ubuntu-24.04", "amd64")])
            return {"status": "passed", "exit_code": 0, "environments": grant}
        declaration = {"tier": "runner", "needs": ["kvm"]}
        with tempfile.TemporaryDirectory() as temporary:
            output = Path(temporary)
            receipt = {"version": "test", "profiles": {}, "source_fingerprint": "a" * 64,
                       "candidate_bundle_sha256": "b" * 64, "external_obligations": {},
                       "release_level": {"level": "full"}, "checks": {name: {"status": "pending"}}}
            environment = {key: value for key, value in os.environ.items() if key not in ("SUBYARD_E2E_TIER", "SUBYARD_CI_VM_TIER")}
            environment.update(GITHUB_ACTIONS="true", RUNNER_ENVIRONMENT="github-hosted")
            # A regression waits for broker capacity; a zero wait fails at once instead of hanging.
            with patch.dict(os.environ, dict(environment, SUBYARD_E2E_TIER="runner", SUBYARD_E2E_CAPACITY_WAIT="0s"), clear=True), \
                 patch.object(m, "load_bound", return_value=(output / "source", receipt)), \
                 patch.object(m, "commands", return_value={name: ["true"]}), \
                 patch.object(m, "receipt_tiers", return_value={name: m.resolve_tier(declaration, "full", name)}), \
                 patch.object(m, "source_fingerprint", return_value="a" * 64), \
                 patch.object(m.subprocess, "check_output", side_effect=broker_unavailable), \
                 patch.object(m, "execute", side_effect=execute):
                self.assertEqual(m.run_checks(output, [1], [name], False), 0)
        self.assertEqual(status_calls, [])
        self.assertEqual(started, [(name, 1, "runner")])

    def test_every_runnable_release_check_runs_in_ci(self):
        # Publication counts only CI results, so a release check outside CI could never pass.
        inventory = m.profile_inventory(root)
        runnable = {name for name, command in m.commands(root, "0.0.0", inventory).items() if command}
        in_ci = set(m.hosted_checks(root, "0.0.0", inventory)) | set(m.ci_prepared_checks(root, inventory))
        # Process coverage is an optional diagnostic that the receipt records as not applicable.
        self.assertEqual(runnable - in_ci, {"process-coverage"})

    def test_hosted_inventory_uses_exact_commands_reviewed_for_controller_and_candidate(self):
        inventory = m.profile_inventory(root)
        nested = m.hosted_nested_checks(root, inventory)
        added = {
            "vm:integration-selection/default", "profile:user-dotfiles", "profile:user-skills",
            "vm:published-upgrade/0.34.0", "vm:published-upgrade/0.35.0", "vm:published-upgrade/0.36.0",
            "profile:android/full", "profile:herdr/lifecycle", "profile:test-vms-client", *nested,
        }
        current = set(m.hosted_checks(root, "0.0.0", inventory))
        self.assertEqual(current, m.CI_HOSTED_CHECKS)
        self.assertEqual(len(current), 50)
        self.assertTrue(added <= current)

        # The same controller can prepare or resume a frozen 25-job candidate.
        with tempfile.TemporaryDirectory(dir="/tmp") as directory:
            frozen = Path(directory)
            catalog = frozen / m.CORE_VM_CATALOG
            catalog.parent.mkdir(parents=True)
            shutil.copyfile(root / m.CORE_VM_CATALOG, catalog)
            source = frozen / "dev/release-acceptance.py"
            previous = current - added
            source.write_text(f"CI_HOSTED_CHECKS = frozenset({previous!r})\nraise AssertionError('candidate executed')\n")
            self.assertEqual(m.hosted_checks(frozen, "0.0.0", inventory), sorted(previous))
            # An older candidate's pinned list never sends checks it lacks, nested or not.
            self.assertFalse({"profile:android/full", "profile:herdr/lifecycle", "profile:test-vms-client",
                              *nested} & set(m.hosted_checks(frozen, "0.0.0", inventory)))
            # A runnable command outside the controller's reviewed set stays local.
            with patch.object(m, "CI_HOSTED_CHECKS", current - {"profile:github"}):
                self.assertEqual(m.hosted_checks(frozen, "0.0.0", inventory), sorted(previous - {"profile:github"}))
            source.write_text("CI_HOSTED_CHECKS = frozenset({'vm:unknown'})\n")
            with self.assertRaisesRegex(ValueError, "unknown CI hosted checks: vm:unknown"):
                m.hosted_checks(frozen, "0.0.0", inventory)
            source.write_text("CI_HOSTED_CHECKS = frozenset(read_ids())\n")
            with self.assertRaisesRegex(ValueError, "invalid pinned CI_HOSTED_CHECKS"):
                m.hosted_checks(frozen, "0.0.0", inventory)


unittest.main()
PY
node "$ROOT/dev/observer-poll-test.mjs"
python3 -B "$ROOT/tests/helpers/release-scheduler-test.py"
