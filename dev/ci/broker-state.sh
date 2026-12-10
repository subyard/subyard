#!/usr/bin/env bash
# Runs as root inside a hosted runner's disposable test yard when lane diagnostics are kept and
# prints the broker state that explains a refusal or quarantine. Lease events read by the
# controller can lack the cause, for example when a base build fails before its builder VM exists.
# Slot and image records are reduced to allowlisted fields without lease, client or controller
# identities. All output, journals and errors included, passes the broker's own redaction of SSH
# keys, secret-named fields and private keys, since failure reasons can quote command lines.
set -uo pipefail

section() { printf '\n== %s\n' "$*"; }
newest() {
  find "$state/spool/$1" -maxdepth 1 -type f -name '*.json' -printf '%T@ %p\n' 2>/dev/null | sort -n | tail -n 12
}

# Keep the builder command allowlist in sync with builder_diagnostics.go. Retained
# registry and spool records can predate the broker's structured evidence rule.
native_evidence="$(cat <<'PY'
import json

def safe_native(value):
    if isinstance(value, str):
        try:
            value = json.loads(value)
        except ValueError:
            return None
    if not isinstance(value, dict):
        return None
    verbs = "config delete exec image info init list operation profile project publish query start stop".split()
    command = value.get("command")
    miss = "Failed getting remote image info: Failed getting image: The requested image couldn't be found"
    result = {"command": command if command in ["incus " + verb for verb in verbs] else "incus",
              "error": miss if value.get("error") == miss else "native output withheld"}
    result.update({key: value[key] for key in ("exit_code", "duration_ms") if type(value.get(key)) is int})
    return result
PY
)"

incidents="$(cat <<'PY'
import json
import re
import sys

FIELD = 5 << 10
# The broker writes incidents up to 2 MiB (maxIncidentBytes in events.go). Twelve incidents at
# this budget, the events and the journals stay well inside the final 1 MiB tail cut, so the
# leading state sections are never dropped.
INCIDENT_FILE = 2 << 20
# Two VMs' four stop fields at FIELD each fit in one incident's budget.
INCIDENT = 48 << 10
BUILDER_INCIDENT = 64 << 10
# Native readiness and live boot failure evidence come first, followed by every VM's
# stop evidence (failed VM first), other VM fields, then the remaining builder evidence.
ORDER = ("readiness", "resource", "builder_native_failure", "builder_incident", "failure_reason", "force_stop_vm", "force_stop_state")
BOOT = ("boot_console_log", "boot_qemu_log", "boot_qemu_process", "builder_incus_events")
STOP = ("state", "info_log", "qmp_log", "console_log")
VM = ("instance", "allocation_verified", "guest_jobs", "guest_journal")
BUILDER_GUEST = ("builder_previous_boot_reboot_journal", "builder_previous_boot_journal",
                 "builder_apt_term", "builder_current_boot_journal",
                 "builder_apt_history", "builder_cloud_init")
AFTER_VM = BUILDER_GUEST[:3] + ("builder_incus_events", "builder_toolchain_output") + BUILDER_GUEST[3:] + (
    "builder_guest_log_status",)


def failed_vm(diagnostics):
    # Broker VM names end with their selector: e2e-vm-2 is vm_2, a builder's e2e-base-1 is vm_1.
    names = [diagnostics.get("force_stop_vm")]
    try:
        names.append(json.loads(diagnostics.get("readiness") or "{}").get("vm"))
    except (AttributeError, TypeError, ValueError):
        pass
    for name in names:
        match = re.search(r"-([0-9]+)$", name) if isinstance(name, str) else None
        if match:
            return int(match[1])
    return None


def rank(name, failed, boot_capture):
    if name in ORDER:
        return (0, ORDER.index(name), 0, 0, name)
    if boot_capture and name in BOOT:
        return (0, len(ORDER) + BOOT.index(name), 0, 0, name)
    match = re.fullmatch(r"vm_([0-9]+)_(.+)", name)
    if match and match[2] in STOP + VM:
        selector = int(match[1])
        tier, order = (1, STOP.index(match[2])) if match[2] in STOP else (2, VM.index(match[2]))
        return (tier, selector != failed, selector, order, name)
    if name in AFTER_VM:
        return (3, AFTER_VM.index(name), 0, 0, name)
    return (4, 0, 0, 0, name)


def tail(text):
    data = text.encode("utf-8", "surrogateescape")
    if len(data) <= FIELD:
        return text
    return "[earlier %d bytes omitted]\n" % (len(data) - FIELD) + data[-FIELD:].decode("utf-8", "replace")


for line in sys.stdin:
    path = line.split(" ", 1)[1].rstrip("\n")
    print("--", path.rsplit("/", 1)[-1])
    raw = b""
    try:
        with open(path, "rb") as stream:
            raw = stream.read(INCIDENT_FILE + 1)
        if len(raw) > INCIDENT_FILE:
            raise ValueError("incident exceeds the broker size limit")
        record = json.loads(raw)
        if not isinstance(record, dict):
            raise ValueError("incident is not an object")
    except (OSError, ValueError) as error:
        print("unparsed incident (%s):" % type(error).__name__)
        print(raw[:8192].decode("utf-8", "replace"))
        continue
    diagnostics = record.pop("diagnostics", None)
    header = json.dumps(record, sort_keys=True)
    print(header[:FIELD])
    if isinstance(diagnostics, dict):
        budget = BUILDER_INCIDENT if any(name in diagnostics for name in BUILDER_GUEST) else INCIDENT
        remaining, omitted = budget - min(len(header), FIELD), []
        failed = failed_vm(diagnostics)
        boot_capture = any(section in diagnostics for section in BOOT[:3])
        for name in sorted(diagnostics, key=lambda item: rank(item, failed, boot_capture)):
            value = diagnostics[name]
            if name == "builder_native_failure":
                value = safe_native(value)
            text = "%s:\n%s" % (name, tail(value if isinstance(value, str) else json.dumps(value)))
            size = len(text.encode("utf-8", "surrogateescape")) + 1
            if size > remaining:
                omitted.append(name)
                continue
            remaining -= size
            print(text)
        if omitted:
            print("[incident budget reached; omitted fields: %s]" % ", ".join(omitted))
PY
)"

collect() {
  local state="${SUBYARD_CI_BROKER_STATE:-/var/lib/subyard/test-vms}" configured
  # SUBYARD_CI_BROKER_STATE exists only so host-free tests can use a fixture state directory.
  if [ -z "${SUBYARD_CI_BROKER_STATE:-}" ] && [ -r /etc/subyard/test-vms.env ]; then
    configured="$(sed -n 's/^E2E_VM_STATE_DIR=//p' /etc/subyard/test-vms.env | tail -n 1)"
    # provision.sh writes the value with printf %q; a plain absolute path needs no unquoting.
    case "$configured" in /*) state="$configured" ;; esac
  fi
  printf 'state directory: %s\n' "$state"

  section 'lease slots and image registry'
  python3 -I -c "$native_evidence"$'\n'"$(cat <<'PY'
import json
import sys
from pathlib import Path

state = Path(sys.argv[1])
SLOT = ("slot_id", "state", "failure_reason", "last_failure_event_id", "incident_id",
        "recovery_attempt", "next_recovery_at", "recovery_started_at", "provisioning_started_at",
        "lease_epoch", "resource_generation", "environment", "base_fingerprint", "reserved")
BUILD = ("key", "environment", "image", "project", "memory_bytes", "disk_peak_bytes",
         "readiness_failure", "incident_id", "native_failure")
BASE = ("key", "environment", "image", "upstream", "architecture", "fingerprint", "created_at",
        "last_used_at", "compressed_bytes", "unusable")


def load(name):
    try:
        return json.loads((state / name).read_text())
    except (OSError, ValueError) as error:
        print(f"{name}: unreadable ({type(error).__name__})")
        return None


def pick(record, keys):
    return {key: record[key] for key in keys if key in record} if isinstance(record, dict) else None


leases = load("leases.json")
if isinstance(leases, dict):
    print("leases.json slots:", json.dumps([pick(slot, SLOT) for slot in leases.get("slots") or []],
                                           indent=1, sort_keys=True))
images = load("images.json")
if isinstance(images, dict):
    build = pick(images.get("build"), BUILD)
    if build is not None:
        if "native_failure" in build:
            build["native_failure"] = safe_native(build["native_failure"])
        build["incident_slot"] = pick(images["build"].get("incident_slot"),
                                      ("slot_id", "resource_generation", "lease_epoch"))
    summary = {key: images.get(key) for key in ("last_error", "retry_attempt", "retry_after",
                                                "build_retries", "cleanup_retry")}
    summary["bases"] = [pick(base, BASE) for base in images.get("bases") or []]
    summary["build"] = build
    print("images.json:", json.dumps(summary, indent=1, sort_keys=True))
PY
)" "$state"

  section 'newest spooled broker events'
  newest events | while read -r _ path; do
    printf -- '-- %s\n' "${path##*/}"
    head -c 8192 -- "$path"
    printf '\n'
  done
  # A whole-file byte cap cut the VM state, QMP and console evidence that explains a stop.
  # Print the readiness and per-VM native evidence first, each field with its own tail cap.
  section 'newest spooled broker incidents'
  newest incidents | python3 -I -c "$native_evidence"$'\n'"$incidents"

  # Each read is bounded on its own, so a hung daemon costs one section, not the rest.
  section 'Incus and broker journal'
  timeout -k 2s 10s journalctl --no-pager -o short-iso -n 300 -u incus.service \
    -u subyard-test-vms-broker.service -u subyard-test-vms-lease-reaper.service
  section 'Incus operations'
  timeout -k 2s 10s incus operation list --all-projects
  section 'disk'
  timeout -k 2s 10s df -h / /srv
  timeout -k 2s 10s incus storage info default
}

# The same patterns as sanitizeBrokerText in internal/adapters/testvmsruntime/events.go.
redact="$(cat <<'PY'
import re
import sys

NAMES = r"capability(?:_hash)?|private_key|controller_fingerprint|token|password|secret"
# Split characters from bounded reads must not depend on the locale's error handler.
text = sys.stdin.buffer.read().decode("utf-8", "surrogateescape")
for pattern, replacement in (
    (r"\bssh-(?:ed25519|rsa)\s+[A-Za-z0-9+/=]+", "ssh-key [redacted]"),
    (r"(?i)\b(" + NAMES + r")(\s*=\s*)[^\s,\"']+", r"\1\2[redacted]"),
    (r'(?i)("(?:' + NAMES + r')"\s*:\s*)"(?:\\.|[^"\\])*"', r'\1"[redacted]"'),
    (r"(?im)^([ \t]*(?:" + NAMES + r")[ \t]*:[ \t]*).*$", r"\1[redacted]"),
    (r"(?s)-----BEGIN [^-]*PRIVATE KEY-----.*?-----END [^-]*PRIVATE KEY-----", "private-key [redacted]"),
):
    text = re.sub(pattern, replacement, text)
# Keep the uploaded log bounded; the newest records come last, so keep the tail.
data = text.encode("utf-8", "surrogateescape")
if len(data) > 1 << 20:
    data = b"[earlier output omitted]\n" + data[-(1 << 20):]
sys.stdout.buffer.write(data)
PY
)"
collect 2>&1 | python3 -I -c "$redact"
