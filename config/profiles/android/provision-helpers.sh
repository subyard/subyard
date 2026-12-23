# shellcheck shell=bash
# Source-only provision boundaries; callers own installation and shell options.
android_lock_sdk() {
  local status=0
  # Reserve exit 78 for contention. Other flock errors retain their own diagnostics.
  flock -E 78 -w "$1" "$2" || status=$?
  if [ "$status" -eq 78 ]; then
    android_report_sdk_slots "$3" "$4" || true
    printf 'subyard-adapter-refusal-v1 %s %s %s %s\n' \
      'Android SDK is in use. Run yard [-Y YARD] emu status to check the affected pool.' \
      'Let sessions finish or release leases with android-broker release --lease-file FILE.' \
      'For a quarantined slot, run yard emu revoke --slot ID with the same yard selection.' \
      'Wait for any android-broker sdk install or cache prepare to finish, then retry provisioning.' >&2
  fi
  return "$status"
}

android_report_sdk_slots() {
  # A status snapshot can miss a lease that has just ended. The lock decides admission.
  python3 -B - "$1" "$2" <<'PYSTATUS' >&2
import json
import subprocess
import sys

try:
    output = subprocess.check_output(
        [sys.executable, "-B", sys.argv[1], "status"],
        env={"ANDROID_PUBLIC_ROOT": sys.argv[2]}, stderr=subprocess.DEVNULL, timeout=2,
    )
    slots = json.loads(output)["slots"]
except (KeyError, OSError, TypeError, ValueError, subprocess.SubprocessError):
    sys.exit(0)
if not isinstance(slots, list):
    sys.exit(0)
for slot in slots:
    if not isinstance(slot, dict) or slot.get("state") in (None, "available"):
        continue
    owner = slot.get("owner")
    if not isinstance(owner, dict):
        owner = {}
    fields = dict(slot=slot.get("slot_id"), yard=owner.get("yard"), project=owner.get("project"),
                  purpose=owner.get("purpose"), state=slot.get("state"))
    details = " ".join(f"{key}={json.dumps(value if isinstance(value, str) else '-')}"
                       for key, value in fields.items())
    print(f"android provision: SDK {details}")
PYSTATUS
}

# The pool owner records one state entry per slot when it starts, and each slot runs as its own account.
android_pool_size_matches() {
  local slot user size
  size="$(python3 -B - "$1" "$2" <<'PYSIZE'
import json, pathlib, sys
try:
    size = int(sys.argv[2])
    if len(json.loads(pathlib.Path(sys.argv[1]).read_text())['slots']) != size:
        sys.exit(1)
    print(size)
except (KeyError, OSError, TypeError, ValueError):
    sys.exit(1)
PYSIZE
)" || return 1
  for ((slot=1; slot<=size; slot++)); do
    printf -v user 'subyard-android-%03d' "$slot"
    getent passwd "$user" >/dev/null || return 1
  done
}

# Refuse a pool change that would stop or lose an occupied slot. A running owner must be idle;
# a stopped one recovers recorded slots at start, so only slots beyond the new size block it.
android_require_idle_slots() {
  local occupied remedy status=0
  occupied="$(python3 -B - "$1" "$2" "$3" <<'PYIDLE'
import json, pathlib, sys
path, size, active = pathlib.Path(sys.argv[1]), int(sys.argv[2]), sys.argv[3] == 'active'
try:
    state = json.loads(path.read_text())
    if state['schema'] != 'subyard.android-pool.v1':
        raise ValueError('unsupported schema')
    slots = state['slots'] if active else state['slots'][size:]
    print(' '.join(f"{slot['slot_id']}({slot['state']})" for slot in slots if slot['state'] != 'available'))
    print(len(state['slots']))
except FileNotFoundError:
    sys.exit(active)
except (KeyError, OSError, TypeError, ValueError):
    sys.exit(1)
PYIDLE
)" || status=$?
  if [ "$status" -ne 0 ]; then
    printf 'android provision: cannot read the Android pool state %s\n' "$1" >&2
    return 1
  fi
  local installed="${occupied##*$'\n'}"
  occupied="${occupied%%$'\n'*}"
  [ -n "$occupied" ] || return 0
  if [ "$3" = active ]; then
    remedy='Let sessions finish or release leases with android-broker release --lease-file FILE. For a quarantined slot, run yard [-Y YARD] emu revoke --slot ID. Then retry yard provision.'
  else
    remedy="The pool service is stopped and only a start with $installed slots recovers them: set EMULATOR_POOL_SIZE to $installed, run yard provision, then repeat with the smaller size."
  fi
  printf 'subyard-adapter-refusal-v1 Android pool slots in use: %.200s. Nothing in the pool was changed. %s\n' \
    "$occupied" "$remedy" >&2
  return 78
}

# Downloads resume within a bounded retry count; toolchain.py verifies the pinned
# checksum before consuming an archive, including a resumed partial file.
android_download() {
  local status=0 stage="$3" started=$SECONDS output_bytes=unknown attempt
  printf 'android provision: download stage=%s state=start\n' "$stage" >&2
  for attempt in 1 2 3 4; do
    # SDK/JDK archives need time on slow links; below 1 KiB/s for 120s is a stall.
    if curl --fail --silent --location --connect-timeout 15 \
      --speed-limit 1024 --speed-time 120 --continue-at - --output "$2" "$1"; then
      status=0
      break
    else
      status=$?
    fi
    [ "$attempt" = 4 ] || sleep 1
  done
  if [ -f "$2" ] && [ ! -L "$2" ]; then
    output_bytes="$(stat -c %s -- "$2" 2>/dev/null)" || output_bytes=unknown
    case "$output_bytes" in ''|*[!0-9]*) output_bytes=unknown ;; esac
  fi
  if [ "$status" -eq 0 ]; then
    printf 'android provision: download stage=%s state=complete elapsed_seconds=%s archive_bytes=%s\n' \
      "$stage" "$((SECONDS - started))" "$output_bytes" >&2
    return 0
  fi
  printf 'android provision: download stage=%s state=failed exit=%s elapsed_seconds=%s last_output_bytes=%s\n' \
    "$stage" "$status" "$((SECONDS - started))" "$output_bytes" >&2
  rm -f -- "$2"
  return "$status"
}


android_refresh_legacy_helpers() {
  local legacy_root="$1" profile_root="$2"
  if [ -d "$legacy_root" ] && [ ! -L "$legacy_root" ]; then
    install -m 0755 "$profile_root/emulator-run.sh" "$legacy_root"/emulator-run.sh
    install -m 0755 "$profile_root/emulator-control.sh" "$legacy_root"/emulator-control.sh
  fi
}

# local.properties is project-owned input. Reconcile only aliases in ordinary
# yard storage, never an entry in a retained workspace or an external mount.
android_reconcile_sdk_alias() {
  python3 -B - "$@" <<'PYSDKALIAS'
import os, pathlib, re, sys
mode, sdk, alias = sys.argv[1:4]
root = pathlib.Path(sys.argv[4]) if len(sys.argv) > 4 and sys.argv[4] else pathlib.Path('/')
mountinfo = pathlib.Path(sys.argv[5] if len(sys.argv) > 5 else '/proc/self/mountinfo')
def inside(path, parent):
    return path == parent or parent in path.parents
def unescape(value):
    return re.sub(r'\\([0-7]{3})', lambda match: chr(int(match[1], 8)), value)
try:
    entry = pathlib.PurePosixPath(alias)
    if not alias.startswith('/') or '..' in entry.parts or alias in ('/', sdk):
        raise ValueError('not an eligible absolute alias')
    destination = root / alias.lstrip('/')
    mounts = []
    inventory = mountinfo.read_text()
    for line in inventory.splitlines():
        fields = line.split()
        if len(fields) < 7 or '-' not in fields:
            raise ValueError('invalid mount inventory')
        mount = unescape(fields[4])
        if mount not in ('/', '/srv'):
            mounts.append(root / mount.lstrip('/'))
    if not inventory.strip():
        raise ValueError('missing mount inventory')
    def safe_parent():
        resolved = destination.parent.resolve() / destination.name
        if not inside(resolved, root.resolve()):
            return False
        protected = [root / 'srv/workspaces'] + mounts
        return not any(inside(path, parent) for path in (destination, resolved) for parent in protected)
    if not safe_parent():
        raise ValueError('project or mounted destination')
    try:
        current = destination.lstat()
    except FileNotFoundError:
        current = None
    if current is not None:
        # local.properties cannot establish ownership of an existing entry.
        print('android provision: existing sdk.dir alias left unchanged', file=sys.stderr)
        sys.exit(0)
    if mode == 'check':
        sys.exit(10)
    if mode != 'apply':
        raise ValueError('invalid alias operation')
    destination.parent.mkdir(parents=True, exist_ok=True)
    if not safe_parent():
        raise ValueError('alias parent changed')
    destination.symlink_to(root / sdk.lstrip('/'))
except (OSError, ValueError, RuntimeError):
    print('android provision: sdk.dir alias skipped outside ordinary yard storage', file=sys.stderr)
PYSDKALIAS
}
