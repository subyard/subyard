#!/usr/bin/env python3
"""Host-free contract of the test-VM pool grant owner hook and runtime."""
import json
import os
import pathlib
import subprocess
import sys
import tempfile

PROFILE = pathlib.Path(__file__).resolve().parents[1]
FAKE_INCUS = r'''#!/usr/bin/env python3
import json, os, pathlib, sys
state = pathlib.Path(os.environ["FAKE_STATE"])
args = sys.argv[1:]
with open(state / "calls", "a") as log:
    log.write(" ".join(args[:2]) + "\n")
if args[:1] == ["list"]:
    power = (state / "power").read_text().strip()
    # Incus lists name matches by prefix; only the exact row counts.
    print(args[1] + "-other,RUNNING")
    if power != "missing":
        print(args[1] + "," + power)
elif args[:1] == ["query"]:
    devices = {"subyard-e2e-routes": {"type": "disk"}} if (state / "route").exists() else {}
    print(json.dumps({"devices": devices}))
elif args[:2] == ["exec", "yard"]:
    key = state / "guest-key"
    if args[-2] == "apply" and not key.exists():
        key.write_text(os.environ["FAKE_KEY"] + " subyard-e2e-agent\n")
    if key.exists():
        sys.stdout.write(key.read_text())
else:
    sys.exit("unexpected incus call: " + " ".join(args))
'''
FAKE_ENGINE = r'''#!/bin/sh
printf '%s\n' "$*" >> "$FAKE_STATE/deliveries"
case "$(cat "$FAKE_STATE/engine")" in
  fail) exit 1 ;;
  hang) sleep 300 ;;
esac
'''


def keypair(directory, name):
    path = directory / name
    subprocess.run(["ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", name, "-f", str(path)], check=True)
    return " ".join(path.with_suffix(".pub").read_text().split()[:2])


def main():
    with tempfile.TemporaryDirectory() as directory:
        root = pathlib.Path(directory)
        state, binaries, config, keys = root / "state", root / "bin", root / "config", root / "keys"
        for path in (state, binaries, config, keys):
            path.mkdir(parents=True)
        yard_key = keypair(keys, "yard")
        for name, body in (("incus", FAKE_INCUS), ("engine", FAKE_ENGINE)):
            (binaries / name).write_text(body)
            (binaries / name).chmod(0o755)
        (state / "engine").write_text("ok\n")
        base = dict(PATH=f"{binaries}:{os.environ['PATH']}", FAKE_STATE=str(state), FAKE_KEY=yard_key,
                    SUBYARD_CONFIG_HOME=str(config), SUBYARD_HOME=str(root / "data"), SUBYARD_YARD="alpha",
                    INCUS_PROJECT="p", YARD_INSTANCE_NAME="yard", DEV_USER="dev",
                    SUBYARD_DISPATCHER_PATH=str(binaries / "engine"))
        record = config / "yards" / "alpha" / "test-vms-grant.json"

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

        def deliveries():
            path = state / "deliveries"
            count = len(path.read_text().splitlines()) if path.exists() else 0
            path.write_text("")
            return count

        # A stopped yard is deferred and named until its next init; nothing changes.
        (state / "power").write_text("STOPPED\n")
        check(run("--check").returncode == 0, "a stopped yard's check reported drift")
        check(observe() == {"state": "deferred", "consequence": "the yard is stopped; its test-VM pool access waits for its next init"},
              "a stopped yard's pending grant is not disclosed")
        check(not record.exists() and not (state / "guest-key").exists() and deliveries() == 0, "a stopped yard was changed")

        # A running yard's key is created when absent, recorded and delivered.
        (state / "power").write_text("RUNNING\n")
        check(run("--check").returncode == 1, "a missing grant was converged")
        running = observe()
        check(running["state"] == "stale" and running["consequence"].startswith("registers"), f"running yard: {running}")
        stale = run("apply", "operation", running["actual"], "0" * 64, runtime=True)
        check(stale.returncode != 0 and not record.exists(), "apply accepted a changed assessment")
        applied = run("apply", "operation", running["actual"], running["desired"], runtime=True)
        check(applied.returncode == 0 and json.loads(applied.stdout)["state"] == "current", f"running apply: {applied.stderr}")
        check(json.loads(record.read_text()) == {"key": yard_key, "schema_version": 1, "types": "*"}, "grant record differs")
        check(oct(record.stat().st_mode & 0o777) == "0o600", "grant record mode differs")
        check(deliveries() == 1, "the grant was not delivered")
        check(run("--check").returncode == 0 and observe()["state"] == "current", "granted yard is not converged")
        # The grant record and its binding do not name the developer account:
        # after a DEV_USER rename the same guest key keeps the grant current.
        granted = record.read_bytes()
        base["DEV_USER"] = "next"
        check(run("--check").returncode == 0 and observe()["state"] == "current", "a renamed developer lost the grant")
        check(record.read_bytes() == granted and deliveries() == 0, "a renamed developer changed the grant")
        base["DEV_USER"] = "dev"
        # A stopped granted yard discloses nothing.
        (state / "power").write_text("STOPPED\n")
        check(observe() == {"state": "deferred"}, "a granted stopped yard disclosed work")
        (state / "power").write_text("RUNNING\n")

        # A guest key that ssh-keygen does not read as Ed25519 is never recorded.
        record.unlink()
        (state / "guest-key").write_text("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIInvalid\n")
        check(run("--yes").returncode == 2 and not record.exists(), "an invalid guest key was recorded")
        (state / "guest-key").write_text(yard_key + "\n")

        # Failed or hanging delivery leaves the recorded grant and does not fail the hook.
        for mode in ("fail", "hang"):
            (state / "engine").write_text(mode + "\n")
            record.unlink(missing_ok=True)
            result = run("--yes")
            check(result.returncode == 0 and record.exists() and "host sink" in result.stderr, f"{mode} delivery failed the hook")
        (state / "engine").write_text("ok\n")
        deliveries()

        # Deselection is revoked by the owner retirement at the yard's next init.
        for power in ("STOPPED", "RUNNING"):
            (state / "power").write_text(power + "\n")
            check(observe(selected=False) == {"state": "deferred", "consequence": "its test-VM pool access is removed at its next init"},
                  f"a {power} deselected yard is not disclosed")
        check(run("--check", selected=False).returncode == 1, "a deselected grant was converged")
        (state / "calls").write_text("")
        check(run("--yes", selected=False).returncode == 0 and not record.exists() and deliveries() == 1, "deselection kept the grant")
        check(run("--check", selected=False).returncode == 0, "a revoked grant drifted")
        record.write_text(json.dumps({"key": yard_key, "schema_version": 1, "types": "*"}))
        check(run("--remove").returncode == 0 and not record.exists() and deliveries() == 1, "removal kept the grant")
        check("exec yard" not in (state / "calls").read_text(), "revocation entered the guest")

        # A yard without the profile that still has the route mount loses access.
        (state / "route").write_text("")
        for power in ("RUNNING", "STOPPED"):
            (state / "power").write_text(power + "\n")
            check(observe(selected=False) == {"state": "deferred", "consequence": "loses test-VM pool access; select test-vms-client to keep it"},
                  f"{power} yard losing access is not named")
        (state / "route").unlink()
        check(run("--check", selected=False).returncode == 0 and observe(selected=False) == {"state": "absent"}, "unselected yard drifted")
        check("exec yard" not in (state / "calls").read_text() and deliveries() == 0, "an unselected yard was changed")
    print("ok: test-VM pool grants follow the yard's profile selection and client key")


if __name__ == "__main__":
    main()
