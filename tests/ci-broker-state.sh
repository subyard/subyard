#!/usr/bin/env bash
# Host-free contract for the lane broker state capture: it prints a quarantine's cause and the
# spool without identities or keys, and nothing at all when the broker's redactor fails.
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
    state, tools, drained = fixture / "state", fixture / "bin", fixture / "drained"
    for directory in (state / "spool/events", state / "spool/incidents", tools, drained):
        directory.mkdir(parents=True)
    # The collector redacts through the engine's hidden verb, as the test yard's broker binary.
    engine = fixture / "engine"
    subprocess.run(["go", "build", "-o", str(engine), "./cmd/yard"], cwd=root, check=True)
    secret = "secret-identity-value"
    (state / "leases.json").write_text(json.dumps({"slots": [{
        "slot_id": "slot-001", "state": "quarantined",
        "failure_reason": "incus exec --env WORKER_KEY=ssh-ed25519 AAAAC3Nzcanary --env TOKEN=\"lease canary\"",
        "state_note": secret, "lease_id": secret, "client_id": secret, "capability_hash": secret,
        "controller_fingerprint": secret, "acquire_owner": {"pid": 1, "id": secret}}]}))
    (state / "images.json").write_text(json.dumps({
        "last_error": "base_build_failed", "owner": secret,
        "build": {"project": "builder", "worker_key": secret,
                  "incident_slot": {"slot_id": "slot-001", "client_id": secret}}}))
    (state / "spool/events/0001.json").write_text('{"kind":"lease.acquire","token":"canary"}')
    (state / "spool/incidents/0001.json").write_text(json.dumps({
        "incident_id": "i-1", "command": {"error": "builder init failure token=canary"},
        "diagnostics": {"vm_1_state": "STOPPED", "vm_1_console_log": "console private_key=canary\n"}}))
    (state / "spool/incidents/0002.json").write_text('{"incident_id":"i-2", "token":"canary", truncated')
    (drained / "0003.json").write_text('{"incident_id":"i-3"}')
    # Journals and errors can quote keys too; stderr is part of the uploaded log.
    for tool, body in (("incus", "echo incus ran"), ("df", "echo df ran"), ("journalctl", """echo journalctl ran
echo "agent key ssh-rsa AAAAB3canary secret: 'stderr canary'" >&2
printf -- '-----BEGIN OPENSSH PRIVATE KEY-----\\ncanary\\n-----END OPENSSH PRIVATE KEY-----\\n'""")):
        (tools / tool).write_text(f"#!/bin/sh\n{body}\n")
        (tools / tool).chmod(0o700)

    def capture(redactor, *arguments):
        result = subprocess.run(["bash", str(script), *arguments], capture_output=True, text=True, env=dict(
            os.environ, PATH=f"{tools}:{os.environ['PATH']}", SUBYARD_CI_BROKER_STATE=str(state),
            SUBYARD_CI_BROKER_REDACTOR=str(redactor)))
        assert result.returncode == 0, result
        assert secret not in result.stdout + result.stderr and "canary" not in result.stdout + result.stderr, result
        return result.stdout, result.stderr

    out, _ = capture(engine)
    for expected in ('"state": "quarantined"', "base_build_failed", '"lease.acquire"', "builder init failure",
                     "vm_1_state:\nSTOPPED\n", '"incident_id":"i-2"', "journalctl ran", "incus ran", "df ran"):
        assert expected in out, (expected, out)
    assert '"incident_id": "i-3"' in capture(engine, "--drained", str(drained))[0]

    # Without the redactor no collected byte reaches the log; its own output can quote its input.
    (tools / "failing-engine").write_text("#!/bin/sh\ncat >&2\nexit 1\n")
    (tools / "failing-engine").chmod(0o700)
    for redactor in (fixture / "missing-engine", tools / "failing-engine"):
        assert capture(redactor) == ("broker state withheld: the broker redactor failed\n", ""), redactor

    # Unreadable state still prints the other sections.
    (state / "leases.json").write_text("{")
    assert "journalctl ran" in capture(engine)[0]
print("ok: lane diagnostics keep the test yard broker state without identities or keys")
PY
