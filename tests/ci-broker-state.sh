#!/usr/bin/env bash
# Host-free contract for the lane broker state capture: periodic-e2e.sh keeps it with the other
# diagnostics, and it prints a quarantine's cause and the spool without identities or keys.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
python3 -B - "$ROOT" <<'PY'
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile

root = Path(sys.argv[1])
script = root / "dev/ci/broker-state.sh"

with tempfile.TemporaryDirectory(prefix="subyard-ci-broker-state-", dir="/tmp") as temporary:
    fixture = Path(temporary)
    state, tools = fixture / "state", fixture / "bin"
    for directory in (state / "spool/events", state / "spool/incidents", tools):
        directory.mkdir(parents=True)
    # The collector redacts through the engine's hidden verb, as the test yard's broker binary.
    engine = fixture / "engine"
    subprocess.run(["go", "build", "-o", str(engine), "./cmd/yard"], cwd=root, check=True)
    secret = "secret-identity-value"
    (state / "leases.json").write_text(json.dumps({"slots": [{
        "slot_id": "slot-001", "state": "quarantined", "lease_epoch": 1,
        "failure_reason": "incus exec e2e-vm-1 --env WORKER_KEY=ssh-ed25519 AAAAC3Nzworker --env x=1: exit status 1"
                          " --env TOKEN=\"lease canary\"",
        "state_note": secret,
        "lease_id": secret, "client_id": secret, "capability_hash": secret,
        "controller_fingerprint": secret, "acquire_owner": {"pid": 1, "id": secret}}]}))
    (state / "images.json").write_text(json.dumps({
        "last_error": "base_build_failed", "retry_attempt": 1, "owner": secret,
        "build": {"project": "subyard-e2e-vms-builder", "incident_id": "",
                  "readiness_failure": {"phase": "builder-preparation"}, "worker_key": secret,
                  "incident_slot": {"slot_id": "slot-001", "lease_epoch": 1, "client_id": secret}}}))
    (state / "spool/events/0001.json").write_text('{"kind":"lease.acquire","token":"tok-value"}')
    (state / "spool/events/0002.json").write_text(json.dumps(
        {"kind": "slot.quarantined", "error": "start password='spool canary' next\nlast"}))
    (state / "spool/incidents/0001.json").write_text('{"incident_id":"i-1","error":"redacted"}')
    # A large journal sorts before the VM fields and once pushed the stop evidence past the cap.
    (state / "spool/incidents/0002.json").write_text(json.dumps({
        "incident_id": "i-2", "failure_reason": "waiting for e2e-base-1 Incus agent: VM stopped during boot",
        "command": {"command": "incus init", "exit_code": 1,
                    "error": "fixture native builder init failure token=builder-test-token"},
        "diagnostics": {
            "allocation_pressure": "{}", "capacity": "memory capacity {}",
            "service_journal": "journal-line\n" * 4000 + 'level=warn msg="Instance stopped" reason=disconnect\n',
            "vm_1_qmp_log": "QUERY: {}\n" * 2000 + "[t] REPLY: last-qmp-reply\n",
            "vm_1_console_log": "console private_key=console-secret\n",
            "vm_1_info_log": "Name: e2e-base-1\nStatus: STOPPED\n\nLog:\nqemu-stderr-line\n",
            "vm_1_state": "STOPPED",
            "vm_1_guest_journal": "guest-journal-line\n",
            "builder_incus_events": "16:00:12.750 debug Instance stopped reason=guest-shutdown target=stop",
            "readiness": json.dumps({"phase": "incus-agent", "last_probe": "error_kind=vm_stopped"})}}))
    (state / "spool/incidents/0003.json").write_text('{"incident_id":"i-3", truncated')
    for index, name in enumerate(("0001.json", "0002.json", "0003.json")):
        os.utime(state / "spool/incidents" / name, (1000 + index, 1000 + index))
    for tool in ("journalctl", "incus", "df"):
        (tools / tool).write_text(f"#!/bin/sh\necho {tool} ran\n")
        (tools / tool).chmod(0o700)
    # Journals and errors can quote keys too; stderr is part of the uploaded log.
    (tools / "journalctl").write_text("#!/bin/sh\necho journalctl ran\n"
                                      "echo 'agent key ssh-rsa AAAAB3journal' >&2\n"
                                      "echo \"stderr secret: 'stderr canary'\" >&2\n"
                                      "echo \"journal token=\\\"journal canary\\\"\"\n"
                                      "printf -- '-----BEGIN OPENSSH PRIVATE KEY-----\\nkeybody\\n"
                                      "-----END OPENSSH PRIVATE KEY-----\\n'\n")
    env = dict(os.environ, PATH=f"{tools}:{os.environ['PATH']}", SUBYARD_CI_BROKER_STATE=str(state),
               SUBYARD_CI_BROKER_REDACTOR=str(engine))
    result = subprocess.run(["bash", str(script)], env=env, capture_output=True, text=True)
    assert result.returncode == 0, result
    out = result.stdout
    for expected in ("--env WORKER_KEY=ssh-key [redacted] --env x=1: exit status 1", '"state": "quarantined"',
                     '"token":[redacted]', "agent key ssh-key [redacted]", "private-key [redacted]",
                     "journal token=[redacted]", "stderr secret:[redacted]",
                     "base_build_failed", "builder-preparation", '"lease.acquire"', '"incident_id": "i-1"',
                     '"error": "fixture native builder init failure token=[redacted]',
                     "journalctl ran", "incus ran", "df ran", "vm_1_state:\nSTOPPED\n", "[t] REPLY: last-qmp-reply",
                     'msg="Instance stopped" reason=disconnect', "qemu-stderr-line", "private_key=[redacted]",
                     "unparsed incident (JSONDecodeError):\n{\"incident_id\":\"i-3\", truncated"):
        assert expected in out, (expected, out)
    for leaked in (secret, "AAAAC3Nzworker", "AAAAB3journal", "tok-value", "keybody", "console-secret", "builder-test-token",
                   "canary"):
        assert leaked not in out + result.stderr, (leaked, out)
    incident = out[out.index("-- 0002.json"):out.index("-- 0003.json")]
    names = [line[:-1] for line in incident.splitlines() if line in (
        "readiness:", "vm_1_state:", "vm_1_info_log:", "vm_1_qmp_log:", "vm_1_console_log:", "vm_1_guest_journal:",
        "builder_incus_events:", "allocation_pressure:", "service_journal:")]
    # The builder's event records follow every VM field, so they cannot push out a guest journal.
    assert names == ["readiness", "vm_1_state", "vm_1_info_log", "vm_1_qmp_log", "vm_1_console_log",
                     "vm_1_guest_journal", "builder_incus_events", "allocation_pressure", "service_journal"], names
    assert "reason=guest-shutdown target=stop" in incident, incident
    # Each field keeps its own newest bytes, so one large field cannot hide another.
    assert incident.count("bytes omitted]") == 2 and len(incident) < 20000, len(incident)

    # A cold builder can fill the native fields and every guest log. Its previous
    # boot journal and apt terminal output must both reach the hosted artifact.
    builder_logs = ("previous_boot_reboot_journal", "previous_boot_journal", "current_boot_journal",
                    "apt_term", "apt_history", "cloud_init")
    diagnostics = {f"builder_{name}": "x" * 3000 + f"\n{name}-tail" for name in builder_logs}
    diagnostics.update({f"vm_1_{name}": "y" * 12000 for name in ("info_log", "console_log", "qmp_log", "instance")})
    diagnostics.update(builder_incus_events="z" * 12000, builder_toolchain_output="w" * 12000,
                       service_journal="s" * 12000, vm_1_state="RUNNING")
    (state / "spool/incidents/builder.json").write_text(json.dumps({"incident_id": "builder", "diagnostics": diagnostics}))
    result = subprocess.run(["bash", str(script)], env=env, capture_output=True, text=True)
    assert result.returncode == 0, result
    incident = result.stdout.split("-- builder.json", 1)[1].split("== Incus and broker journal", 1)[0]
    for name in builder_logs:
        assert f"builder_{name}:\n" + "x" * 3000 + f"\n{name}-tail" in incident, name
    assert (incident.index("builder_previous_boot_reboot_journal:") <
            incident.index("builder_previous_boot_journal:") < incident.index("builder_incus_events:"))

    # The broker writes incidents up to 2 MiB; a full spool of large ones keeps the leading sections.
    for index in range(12):
        large = {"incident_id": f"large-{index}", "diagnostics": {
            "readiness": "large-readiness", "vm_1_state": "STOPPED",
            "service_journal": "j" * (1536 << 10) + "\nnewest-journal-line",
            **{f"zz_field_{field:02d}": "f" * 8000 for field in range(10)}}}
        path = state / f"spool/incidents/large-{index:02d}.json"
        path.write_text(json.dumps(large))
        os.utime(path, (2000 + index, 2000 + index))
        assert 1 << 20 < path.stat().st_size < 2 << 20
    oversized = state / "spool/incidents/oversized.json"
    oversized.write_text(json.dumps({"incident_id": "oversized", "diagnostics": {"x": "o" * (2 << 20)}}))
    os.utime(oversized, (3000, 3000))
    result = subprocess.run(["bash", str(script)], env=env, capture_output=True, text=True)
    assert result.returncode == 0, result
    out = result.stdout
    for expected in ("state directory: ", "leases.json slots:", '"lease.acquire"', "-- large-11.json",
                     '"incident_id": "large-11"', "vm_1_state:\nSTOPPED", "newest-journal-line",
                     "[incident budget reached; omitted fields: zz_field_",
                     "unparsed incident (ValueError):\n{\"incident_id\": \"oversized\""):
        assert expected in out, (expected, out[:2000])
    assert "[earlier output omitted]" not in out and len(out) < 1 << 20, len(out)
    large = out[out.index("-- large-11.json"):out.index("-- oversized.json")]
    assert len(large) < 49 << 10, len(large)

    # In a two-VM incident the failed VM's stop evidence comes first, and both VMs' stop
    # evidence is spent before any guest or other field.
    stop = ("state", "info_log", "qmp_log", "console_log")
    for marker in ("readiness", "force_stop_vm"):
        for path in (state / "spool/incidents").iterdir():
            path.unlink()
        diagnostics = {f"vm_{vm}_{field}": f"vm{vm}-{field}-old\n" + "x" * 12000 + f"\nvm{vm}-{field}-newest"
                       for vm in (1, 2) for field in stop + ("guest_journal", "guest_jobs")}
        diagnostics["service_journal"] = "s" * 12000
        if marker == "readiness":
            diagnostics["readiness"] = json.dumps({"vm": "e2e-vm-2", "last_probe": "error_kind=vm_stopped"})
        else:
            diagnostics["force_stop_vm"] = "e2e-vm-2"
        (state / "spool/incidents/pair.json").write_text(json.dumps({"incident_id": "pair", "diagnostics": diagnostics}))
        result = subprocess.run(["bash", str(script)], env=env, capture_output=True, text=True)
        assert result.returncode == 0, result
        incident = result.stdout[result.stdout.index("-- pair.json"):result.stdout.index("== Incus and broker journal")]
        printed = [line[:-1] for line in incident.splitlines() if line.endswith(":") and line.startswith("vm_")]
        assert printed[:8] == [f"vm_{vm}_{field}" for vm in (2, 1) for field in stop], (marker, printed)
        for vm in (1, 2):
            for field in stop:
                assert f"vm{vm}-{field}-newest" in incident, (marker, vm, field)
        assert "omitted fields: " in incident and "vm_1_guest_journal" in incident.split("omitted fields: ")[1], incident[-300:]
        if marker == "readiness":
            diagnostics.update(boot_console_log="boot console tail", boot_qemu_log="boot QEMU tail",
                               builder_incus_events="QEMU exit event")
            (state / "spool/incidents/pair.json").write_text(json.dumps({"incident_id": "pair", "diagnostics": diagnostics}))
            logs, artifact = fixture / "logs", fixture / "artifact"
            drained = fixture / "home/logs/test-vms-broker-incidents"
            drained.mkdir(parents=True)
            (drained / "0009.json").write_text(json.dumps({"incident_id": "drained", "diagnostics": {
                "boot_qemu_process": "CoreDumping: 1"}}))
            fake_sudo = tools / "sudo"
            fake_sudo.write_text("""#!/bin/bash
[ "$#" = 9 ] && [ "$*" = '-n /usr/bin/incus exec yard-test-yard --project subyard-test-yard -- bash -s' ] || exit 99
shift 7
exec "$@"
""")
            fake_sudo.chmod(0o700)
            subprocess.run(["bash", "-ec", """
                source "$1"
                LOGS="$2"
                DIAGNOSTICS_PREFIX='fixture-'
                EVENT_MARK=unscoped
                UNSCOPED_EVENTS='fixture has no event mark'
                keep_diagnostics
            """, "broker-state-test", str(root / "dev/ci/periodic-e2e.sh"), str(logs)],
                env=dict(env, SUBYARD_HOME=str(fixture / "home")), capture_output=True, check=True)
            subprocess.run([sys.executable, "-B", str(root / "dev/ci/release-vm.py"), "--diagnostics",
                            "--output", str(fixture / "acceptance"), "--logs", str(logs), "--destination", str(artifact),
                            "--check", "vm:p0-dependencies", "--status", "failure"], capture_output=True, check=True)
            uploaded = (artifact / "runner/fixture-broker-state.log").read_text()
            assert "boot_qemu_process:\nCoreDumping: 1\n" in (artifact / "runner/fixture-drained-incidents.log").read_text()
            for value in ("boot console tail", "boot QEMU tail", "QEMU exit event"):
                assert value in uploaded, (value, uploaded)
                assert uploaded.index(value) < uploaded.index("vm_2_state:"), uploaded

    # Without the broker redactor no collected byte reaches the log.
    # A failing redactor's own output can quote its input.
    (tools / "failing-engine").write_text("#!/bin/sh\ncat >&2\nexit 1\n")
    (tools / "failing-engine").chmod(0o700)
    for engine_path in (fixture / "missing-engine", tools / "failing-engine"):
        result = subprocess.run(["bash", str(script)], env=dict(env, SUBYARD_CI_BROKER_REDACTOR=str(engine_path)),
                                capture_output=True, text=True)
        assert result.returncode == 0 and result.stdout == "broker state withheld: the broker redactor failed\n", result
        assert result.stderr == "", (engine_path, result.stderr[:300])

    # Unreadable state still prints the journal and Incus sections.
    for name in ("leases.json", "images.json"):
        (state / name).write_text("{")
    result = subprocess.run(["bash", str(script)], env=env, capture_output=True, text=True)
    assert result.returncode == 0 and "leases.json: unreadable" in result.stdout, result
    assert "journalctl ran" in result.stdout, result.stdout
print("ok: lane diagnostics keep the test yard broker state without identities or keys")
PY
