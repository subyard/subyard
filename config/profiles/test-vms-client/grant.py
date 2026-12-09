#!/usr/bin/env python3
"""Owner-side test-VM pool grant of one yard.

Selecting test-vms-client grants the yard access to the owner's test-VM pool:
the yard's client public key is recorded in yards/<yard>/test-vms-grant.json
below the configuration root. The engine builds the broker grant list from all
records; this hook writes or removes only its yard's record and asks the
engine to deliver the list. Delivery is best effort: the host sink repeats it
every minute.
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
# The route mount of the test-vms service; yards that had it reached the pool.
ROUTE_DEVICE = "subyard-e2e-routes"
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
REGISTERS = "registers this yard's test-VM client key with the pool"
WAITS = "the yard is stopped; its test-VM pool access waits for its next init"
REMOVED_AT_INIT = "its test-VM pool access is removed at its next init"
DELIVERY_SECONDS = 20
LOSES = "loses test-VM pool access; select test-vms-client to keep it"


def ed25519_key(text):
    """The canonical key, or "" unless ssh-keygen reads it as one Ed25519 key."""
    key = " ".join(text.split()[:2])
    if not KEY.fullmatch(key):
        return ""
    try:
        result = subprocess.run(["ssh-keygen", "-l", "-f", "/dev/stdin"], input=key + "\n",
                                capture_output=True, text=True, timeout=30)
    except (OSError, subprocess.SubprocessError):
        return ""
    fields = result.stdout.split()
    if result.returncode or len(result.stdout.splitlines()) != 1 or not fields or fields[-1] != "(ED25519)":
        return ""
    return key


class Grant:
    def __init__(self, environment):
        self.env = environment
        self.yard = environment.get("SUBYARD_YARD") or "default"
        if not YARD.fullmatch(self.yard):
            raise ValueError("unsafe yard name")
        self.config = pathlib.Path(environment["SUBYARD_CONFIG_HOME"])
        self.record = self.config / "yards" / self.yard / RECORD
        self.project = environment["INCUS_PROJECT"]
        self.instance = environment["YARD_INSTANCE_NAME"]
        self.user = environment["DEV_USER"]

    def incus(self, *arguments):
        return subprocess.run(["incus", *arguments], capture_output=True, text=True, check=True, timeout=120)

    def power(self):
        """The instance status, as lib-power.sh reads it; "" without the instance."""
        rows = self.incus("list", self.instance, "--project", self.project, "-f", "csv", "-c", "ns").stdout
        for row in rows.splitlines():
            name, _, status = row.partition(",")
            if name == self.instance:
                return status.strip().upper()
        return ""

    def route_mounted(self):
        instance = json.loads(self.incus("query", f"/1.0/instances/{self.instance}?project={self.project}").stdout)
        return ROUTE_DEVICE in (instance.get("devices") or {})

    def guest_key(self, apply):
        result = self.incus("exec", self.instance, "--project", self.project, "--", "sh", "-c", GUEST, "subyard",
                            "apply" if apply else "observe", self.user)
        if not result.stdout.strip():
            return ""
        key = ed25519_key(result.stdout)
        if not key:
            raise ValueError("the yard's test-VM client key is not an Ed25519 public key")
        return key

    def recorded_key(self):
        """The recorded key, "" for an unusable record, None without one."""
        try:
            data = json.loads(self.record.read_text())
        except FileNotFoundError:
            return None
        except (OSError, ValueError):
            return ""
        if not isinstance(data, dict) or data.get("schema_version") != 1 or data.get("types") != "*" \
                or not isinstance(data.get("key"), str):
            return ""
        return data["key"]

    def write_record(self, key):
        self.record.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
        text = json.dumps({"schema_version": 1, "key": key, "types": "*"}, sort_keys=True) + "\n"
        descriptor, temporary = tempfile.mkstemp(dir=self.record.parent, prefix=".subyard-grant.")
        try:
            with os.fdopen(descriptor, "w") as handle:
                handle.write(text)
                os.fchmod(handle.fileno(), 0o600)
            os.replace(temporary, self.record)
        except BaseException:
            os.unlink(temporary)
            raise
        self.deliver()

    def remove_record(self):
        self.record.unlink(missing_ok=True)
        self.deliver()

    def deliver(self):
        """Best effort: the recorded grant stands; the host sink retries delivery."""
        engine = self.env.get("SUBYARD_DISPATCHER_PATH", "")
        try:
            process = subprocess.Popen([engine, "_test-vms-grants", "deliver"], env=self.env, stdin=subprocess.DEVNULL,
                                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, start_new_session=True)
        except OSError:
            process = None
        try:
            failed = process is None or process.wait(timeout=DELIVERY_SECONDS) != 0
        except subprocess.TimeoutExpired:
            os.killpg(process.pid, 9)
            process.wait()
            failed = True
        if failed:
            print("test-vms-client: the grant is recorded; brokers receive it from the host sink within a minute",
                  file=sys.stderr)

    def assess(self, selected, apply):
        """Return (state, consequence) and converge when apply is set.

        The state is "current", "stale" or "deferred"; a deferred consequence
        waits for the yard's next init.
        """
        power = self.power()
        if power == "":
            return "absent", ""
        recorded = self.recorded_key()
        if not selected:
            # The owner service's retirement at the yard's next init removes the grant.
            if recorded is not None:
                return "deferred", REMOVED_AT_INIT
            return ("deferred", LOSES) if self.route_mounted() else ("absent", "")
        if power != "RUNNING":
            return "deferred", "" if recorded else WAITS
        key = self.guest_key(apply)
        if key and recorded == key:
            return "current", ""
        if apply and key:
            self.write_record(key)
        return "stale", REGISTERS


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
        state, consequence = grant.assess(selected, apply)
        if state in ("absent", "deferred"):
            return {"state": state, **({"consequence": consequence} if consequence else {})}
        if state == "current":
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
    grant = Grant(environment)
    if action == "--remove":
        grant.remove_record()
        return 0
    selected = environment.get("SUBYARD_PROFILE_SELECTED") == "1"
    if not selected:
        if action == "--yes":
            grant.remove_record()
            return 0
        return 0 if grant.recorded_key() is None else 1
    state, _ = grant.assess(selected, action == "--yes")
    # A stopped yard waits for its next init; its check does not start it.
    return 0 if action == "--yes" or state != "stale" else 1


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
