#!/usr/bin/env python3
"""Host-free contract of the test-VM pool grant owner hook and runtime."""
import json
import os
import pathlib
import subprocess
import sys
import tempfile

PROFILE = pathlib.Path(__file__).resolve().parents[1]
YARD_KEY = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGrantYardKeyFixture000000000000000000000"
OWNER_KEY = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGrantOwnerKeyFixture00000000000000000000"
FAKE_INCUS = r'''#!/usr/bin/env python3
import json, os, pathlib, sys
state = pathlib.Path(os.environ["FAKE_STATE"])
args = sys.argv[1:]
with open(state / "calls", "a") as log:
    log.write(" ".join(args[:3]) + "\n")
if args[:2] == ["list", "--all-projects"]:
    print(json.dumps([{"name": "broker", "project": "p", "status": "Running",
                       "expanded_config": {"user.subyard.test_vms_spool_schema": "1"}},
                      {"name": "other", "project": "p", "status": "Running"}]))
elif args[:1] == ["list"]:
    power = (state / "power").read_text().strip()
    print(json.dumps([] if power == "missing" else [{"status": power}]))
elif args[:2] == ["exec", "broker"]:
    (state / "delivered").write_text(sys.stdin.read())
elif args[:2] == ["exec", "yard"]:
    mode = args[-2]
    key = state / "guest-key"
    if mode == "apply" and not key.exists():
        key.write_text(os.environ["FAKE_KEY"] + " subyard-e2e-agent\n")
    if key.exists():
        sys.stdout.write(key.read_text())
else:
    sys.exit("unexpected incus call: " + " ".join(args))
'''


def main():
    with tempfile.TemporaryDirectory() as directory:
        root = pathlib.Path(directory)
        state, binaries, config, data = root / "state", root / "bin", root / "config", root / "data"
        for path in (state, binaries, config, data / "e2e"):
            path.mkdir(parents=True)
        (data / "e2e" / "id_ed25519.pub").write_text(OWNER_KEY + " owner\n")
        incus = binaries / "incus"
        incus.write_text(FAKE_INCUS)
        incus.chmod(0o755)
        base = dict(PATH=f"{binaries}:{os.environ['PATH']}", FAKE_STATE=str(state), FAKE_KEY=YARD_KEY,
                    SUBYARD_CONFIG_HOME=str(config), SUBYARD_HOME=str(data), SUBYARD_YARD="alpha",
                    INCUS_PROJECT="p", YARD_INSTANCE_NAME="yard", DEV_USER="dev")
        record = config / "yards" / "alpha" / "test-vms-grant.json"
        grants = data / "e2e" / "test-vms-grants"

        def run(*arguments, selected=True, runtime=False):
            env = dict(base)
            if runtime:
                env["ENVIRONMENT_PROFILES"] = "github test-vms-client" if selected else "github"
            else:
                env["SUBYARD_PROFILE_SELECTED"] = "1" if selected else "0"
            prefix = ["--runtime"] if runtime else []
            return subprocess.run([sys.executable, "-B", str(PROFILE / "grant.py"), *prefix, *arguments],
                                  env=env, capture_output=True, text=True)

        def check(condition, message):
            if not condition:
                sys.exit("FAIL: " + message)

        def observe(selected=True):
            result = run("observe", selected=selected, runtime=True)
            check(result.returncode == 0, f"observe failed: {result.stderr}")
            return json.loads(result.stdout)

        # A stopped yard is listed by the release plan and keeps a pending grant.
        (state / "power").write_text("STOPPED\n")
        check(run("--check").returncode == 0, "a stopped yard's check reported drift")
        stopped = observe()
        check(stopped["state"] == "stale" and "next init" in stopped["consequence"], f"stopped yard: {stopped}")
        applied = run("apply", "operation", stopped["actual"], stopped["desired"], runtime=True)
        check(applied.returncode == 0 and json.loads(applied.stdout)["state"] == "current", f"stopped apply: {applied.stderr}")
        check(json.loads(record.read_text())["key"] == "", "a stopped yard's grant carries a key")
        check(not (state / "guest-key").exists(), "a stopped yard's guest was entered")

        # A running yard's key is created when absent, recorded and delivered.
        (state / "power").write_text("RUNNING\n")
        check(run("--check").returncode == 1, "a pending grant was converged")
        running = observe()
        check(running["state"] == "stale" and "registers" in running["consequence"], f"running yard: {running}")
        stale = run("apply", "operation", running["actual"], "0" * 64, runtime=True)
        check(stale.returncode != 0 and not grants.exists(), "apply accepted a changed assessment")
        applied = run("apply", "operation", running["actual"], running["desired"], runtime=True)
        check(applied.returncode == 0 and json.loads(applied.stdout)["state"] == "current", f"running apply: {applied.stderr}")
        check(json.loads(record.read_text()) == {"key": YARD_KEY, "schema_version": 1, "types": "*"}, "grant record differs")
        check(grants.read_text() == f"alpha {YARD_KEY}\n", "yard grant list differs")
        check(oct(grants.stat().st_mode & 0o777) == "0o644", "yard grant list mode differs")
        check((state / "delivered").read_text() == f"- {OWNER_KEY}\nalpha {YARD_KEY}\n", "brokers received another list")
        check(run("--check").returncode == 0 and observe()["state"] == "current", "granted yard is not converged")

        # The derived list follows the records.
        grants.unlink()
        check(run("--check").returncode == 1, "a missing grant list was converged")
        check(run("--yes").returncode == 0 and grants.read_text() == f"alpha {YARD_KEY}\n", "owner apply did not restore the list")

        # Deselection revokes; an unselected yard without a record is untouched.
        check(run("--check", selected=False).returncode == 1, "a deselected grant was converged")
        check(observe(selected=False)["consequence"].startswith("removes"), "revocation is not disclosed")
        (state / "calls").write_text("")
        check(run("--remove").returncode == 0 and not record.exists(), "removal kept the grant")
        check(grants.read_text() == "" and (state / "delivered").read_text() == f"- {OWNER_KEY}\n", "revocation was not delivered")
        check("exec yard" not in (state / "calls").read_text(), "revocation entered the guest")
        (state / "calls").write_text("")
        check(run("--check", selected=False).returncode == 0 and observe(selected=False) == {"state": "absent"}, "unselected yard drifted")
        check((state / "calls").read_text() == "", "an unselected yard was inspected")
    print("ok: test-VM pool grants follow the yard's profile selection and client key")


if __name__ == "__main__":
    main()
