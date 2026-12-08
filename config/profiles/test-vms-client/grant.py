#!/usr/bin/env python3
"""Owner-side test-VM pool grant of one yard.

Selecting test-vms-client grants the yard access to the owner's test-VM pool:
the yard's client public key is recorded in yards/<yard>/test-vms-grant.json
below the configuration root. All records form the yard grant list in the data
root, which the broker reconciler and the host sink deliver to every broker;
this hook also delivers it at once to running brokers.
"""
import hashlib
import json
import os
import pathlib
import re
import subprocess
import sys
import tempfile

PROFILE = "test-vms-client"
RECORD = "test-vms-grant.json"
WORKER = "/usr/local/libexec/subyard/test-vms-inner"
KEY = re.compile(r"ssh-ed25519 [A-Za-z0-9+/]+={0,2}")
YARD = re.compile(r"[a-z0-9][a-z0-9_-]*")
GUEST = r'''set -eu
mode="$1" user="$2"
home="$(getent passwd "$user" | cut -d: -f6)"
[ -n "$home" ] || exit 3
key="$home/.subyard/e2e/id_ed25519"
if [ "$mode" = apply ] && [ ! -e "$key" ] && [ ! -e "$key.pub" ]; then
  runuser -u "$user" -- mkdir -p -m 0700 "$home/.subyard/e2e"
  runuser -u "$user" -- ssh-keygen -q -t ed25519 -N '' -C subyard-e2e-agent -f "$key"
fi
[ -e "$key.pub" ] || exit 0
runuser -u "$user" -- head -c 4096 "$key.pub"
'''


class Grant:
    def __init__(self, environment):
        self.env = environment
        self.yard = environment.get("SUBYARD_YARD") or "default"
        if not YARD.fullmatch(self.yard):
            raise ValueError("unsafe yard name")
        self.config = pathlib.Path(environment["SUBYARD_CONFIG_HOME"])
        self.data = pathlib.Path(environment["SUBYARD_HOME"])
        self.record = self.config / "yards" / self.yard / RECORD
        self.project = environment["INCUS_PROJECT"]
        self.instance = environment["YARD_INSTANCE_NAME"]
        self.user = environment["DEV_USER"]

    def incus(self, *arguments, stdin=None, check=True):
        return subprocess.run(["incus", *arguments], input=stdin, capture_output=True, text=True, check=check, timeout=120)

    def power(self):
        listed = json.loads(self.incus("list", "^" + re.escape(self.instance) + "$", "--project", self.project, "--format=json").stdout)
        if not listed:
            return ""
        return str(listed[0].get("status", "")).upper()

    def guest_key(self, apply):
        result = self.incus("exec", self.instance, "--project", self.project, "--", "sh", "-c", GUEST, "subyard",
                            "apply" if apply else "observe", self.user)
        key = " ".join(result.stdout.split()[:2])
        if not key:
            return ""
        if not KEY.fullmatch(key):
            raise ValueError("the yard's test-VM client key is not an Ed25519 public key")
        return key

    def read_record(self):
        try:
            data = json.loads(self.record.read_text())
        except FileNotFoundError:
            return None
        if not isinstance(data, dict) or data.get("schema_version") != 1 or not isinstance(data.get("key"), str):
            return {"schema_version": 0, "key": ""}
        return data

    def write_record(self, key):
        self.record.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
        atomic(self.record, json.dumps({"schema_version": 1, "key": key, "types": "*"}, sort_keys=True) + "\n", 0o600)

    def grants(self):
        lines = []
        for record in sorted((self.config / "yards").glob("*/" + RECORD)):
            yard = record.parent.name
            try:
                data = json.loads(record.read_text())
            except (OSError, ValueError):
                continue
            key = data.get("key") if isinstance(data, dict) else None
            if YARD.fullmatch(yard) and isinstance(key, str) and KEY.fullmatch(key):
                lines.append(f"{yard} {key}\n")
        return "".join(lines)

    def grant_list(self):
        try:
            return (self.data / "e2e" / "test-vms-grants").read_text()
        except FileNotFoundError:
            return None

    def publish(self):
        grants = self.grants()
        path = self.data / "e2e" / "test-vms-grants"
        if self.grant_list() != grants:
            path.parent.mkdir(mode=0o755, parents=True, exist_ok=True)
            atomic(path, grants, 0o644)
        self.deliver(grants)

    def deliver(self, grants):
        """Best effort: the host sink delivers the same list within a minute."""
        owner = self.data / "e2e" / "id_ed25519.pub"
        payload = grants
        try:
            key = " ".join(owner.read_text().split()[:2])
            if KEY.fullmatch(key):
                payload = f"- {key}\n" + grants
        except OSError:
            pass
        try:
            instances = json.loads(self.incus("list", "--all-projects", "--format=json").stdout)
        except (subprocess.SubprocessError, OSError, ValueError) as error:
            print(f"test-vms-client: test-VM brokers not listed ({error.__class__.__name__}); the host sink delivers the grant", file=sys.stderr)
            return
        for instance in instances:
            config = {**instance.get("config", {}), **instance.get("expanded_config", {})}
            if str(instance.get("status", "")).lower() != "running" or not config.get("user.subyard.test_vms_spool_schema"):
                continue
            result = self.incus("exec", instance["name"], "--project", instance["project"], "--mode=non-interactive", "--",
                                WORKER, "_test-vms-worker", "grants-apply", "--yes", stdin=payload, check=False)
            if result.returncode and "unknown test-vms worker command" not in result.stderr:
                print(f"test-vms-client: grant delivery to {instance['project']}/{instance['name']} failed; the host sink retries", file=sys.stderr)

    def assess(self, selected, apply):
        """Return (converged, consequence) and converge when apply is set."""
        record = self.read_record()
        if not selected:
            if record is None:
                return True, ""
            if apply:
                self.record.unlink()
                self.publish()
            return False, "removes this yard's test-VM pool access"
        state = self.power()
        if state == "":
            return True, ""
        if state != "RUNNING":
            if record is not None:
                return True, ""
            if apply:
                self.write_record("")
            return False, "the yard is stopped; its test-VM pool access waits for its next init"
        key = self.guest_key(apply)
        converged = record is not None and key != "" and record.get("key") == key and record.get("types") == "*"
        if converged and self.grant_list() == self.grants():
            return True, ""
        if apply:
            if record is None or record.get("key") != key or record.get("types") != "*":
                self.write_record(key)
            self.publish()
        return False, "registers this yard's test-VM client key with the pool"


def atomic(path, text, mode):
    descriptor, temporary = tempfile.mkstemp(dir=path.parent, prefix=".subyard-grant.")
    try:
        with os.fdopen(descriptor, "w") as handle:
            handle.write(text)
            os.fchmod(handle.fileno(), mode)
        os.replace(temporary, path)
    except BaseException:
        os.unlink(temporary)
        raise


def binding(grant, selected):
    digest = hashlib.sha256()
    here = pathlib.Path(__file__).resolve().parent
    for name in ("profile.json", "grant.py", "owner.sh", "runtime.sh"):
        digest.update(hashlib.sha256((here / name).read_bytes()).digest())
    digest.update(f"\0{grant.yard}\0{grant.project}\0{grant.instance}\0{grant.user}\0{int(selected)}".encode())
    return digest.hexdigest()


def runtime(arguments, environment):
    grant = Grant(environment)
    selected = PROFILE in environment.get("ENVIRONMENT_PROFILES", "").split()
    desired = binding(grant, selected)

    def observe(apply=False):
        if not selected and grant.read_record() is None:
            return {"state": "absent"}
        if selected and grant.power() == "":
            return {"state": "absent"}
        converged, consequence = grant.assess(selected, apply)
        if converged:
            return {"state": "current", "actual": desired, "desired": desired}
        actual = hashlib.sha256(f"stale\0{desired}\0{consequence}".encode()).hexdigest()
        return {"state": "stale", "actual": actual, "desired": desired, "consequence": consequence}

    if arguments == ["observe"]:
        result = observe()
    elif len(arguments) == 4 and arguments[0] == "apply":
        before = observe()
        if before.get("desired", desired) != arguments[3] or (before["state"] == "stale" and before["actual"] != arguments[2]):
            raise ValueError("test-VM grant changed after its assessment")
        if before["state"] == "stale":
            observe(apply=True)
        result = observe()
    else:
        return 2
    print(json.dumps(result, sort_keys=True))
    return 0


def owner(arguments, environment):
    if len(arguments) != 1:
        return 2
    action = arguments[0]
    if action in ("--pause", "--resume"):
        return 0
    if action not in ("--check", "--yes", "--remove"):
        return 2
    selected = action != "--remove" and environment.get("SUBYARD_PROFILE_SELECTED") == "1"
    grant = Grant(environment)
    if action == "--check":
        # A stopped yard waits for its next init; its check does not start it.
        if selected and grant.power() != "RUNNING":
            return 0
        converged, _ = grant.assess(selected, False)
        return 0 if converged else 1
    grant.assess(selected, True)
    return 0


def main():
    arguments = sys.argv[1:]
    try:
        if arguments[:1] == ["--runtime"]:
            return runtime(arguments[1:], os.environ)
        return owner(arguments, os.environ)
    except subprocess.CalledProcessError as error:
        print(f"test-vms-client: yard command failed ({error.returncode})", file=sys.stderr)
        return 2
    except (KeyError, OSError, ValueError, subprocess.SubprocessError) as error:
        print(f"test-vms-client: {error}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    sys.exit(main())
