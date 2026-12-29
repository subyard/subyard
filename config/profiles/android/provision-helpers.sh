# shellcheck shell=bash
# Source-only provision boundaries; callers own installation and shell options.

# Stop new work in the pool, then wait until running leases and SDK operations release the SDK.
# The pool refuses new work while fd 8 is locked; a pool installed before that lock existed is only
# waited for. The kernel drops both locks however the caller ends. Only root can open the files.
# The default limit outlasts an abandoned lease, which ends 20 minutes after its last renewal, and
# leaves 20 of the engine's 45 minutes for the work itself.
# Standard output reaches the operator at once, standard error only when the hook ends.
android_lock_sdk() {
  local client="$1" public_root="$2" limit="${3:-1500}" directory="${4:-/run/lock/subyard-android}"
  local deadline=$((SECONDS + limit)) pause=0 status=0 report='' current slots shown=''
  install -d -o root -g root -m 0700 "$directory"
  exec 8>"$directory/maintenance.lock" 9>"$directory/sdk.lock"
  # Reserve exit 78 for contention. Other flock errors retain their own diagnostics.
  flock -E 78 -w 30 8 || status=$?
  if [ "$status" -eq 78 ]; then
    printf 'subyard-adapter-refusal-v1 Another Android provisioning is running in this yard. Retry when it ends.\n' >&2
  fi
  [ "$status" -eq 0 ] || return "$status"
  while :; do
    status=0
    flock -E 78 -w "$pause" 9 || status=$?
    [ "$status" -eq 78 ] || return "$status"
    # Without an answer from the pool the last known slots stay.
    if current="$(android_report_sdk_slots "$client" "$public_root")"; then report="$current"; fi
    slots="${report%%$'\n'*}"
    if [[ "$slots" == *'(quarantined)'* ]]; then
      printf '%s\n' "${report#*$'\n'}" >&2
      printf 'subyard-adapter-refusal-v1 A quarantined Android slot does not become free by itself: %.200s. %s\n' "$slots" \
        'Nothing in the pool was changed. Run yard [-Y YARD] emu revoke --slot ID for it, then retry provisioning.' >&2
      return 78
    fi
    if [ "$SECONDS" -ge "$deadline" ]; then
      [ -z "$slots" ] || printf '%s\n' "${report#*$'\n'}" >&2
      printf 'subyard-adapter-refusal-v1 Android SDK is in use after %s minutes: %.160s. %s %s %s\n' "$((limit / 60))" \
        "${slots:-no slot is reported}" \
        'Nothing in the pool was changed. Let sessions finish, release leases with android-broker release --lease-file FILE' \
        'or run yard [-Y YARD] emu revoke --slot ID.' \
        'Wait for any android-broker sdk install or cache prepare, then retry provisioning.' >&2
      return 78
    fi
    [ "$pause" -ne 0 ] || printf 'android provision: Android SDK is in use, waiting up to %s minutes; %s\n' "$((limit / 60))" \
      'other yard commands of this installation wait meanwhile; Ctrl-C stops the wait'
    if [ "$pause" -eq 0 ] || [ "$slots" != "$shown" ]; then
      printf 'android provision: waiting for %s\n' "${slots:-an SDK installation or image preparation}"
      shown="$slots"
    fi
    pause=$((deadline - SECONDS))
    [ "$pause" -le 10 ] || pause=10
    [ "$pause" -ge 1 ] || pause=1
  done
}

# Prints the occupied slots in one line, then one line of details for each.
# A status snapshot can miss a lease that has just ended. The lock decides admission.
android_report_sdk_slots() {
  python3 -B - "$1" "$2" <<'PYSTATUS'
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
    sys.exit(1)
if not isinstance(slots, list):
    sys.exit(1)
summary, lines = [], []
for slot in slots:
    if not isinstance(slot, dict) or slot.get("state") in (None, "available"):
        continue
    owner = slot.get("owner")
    if not isinstance(owner, dict):
        owner = {}
    fields = dict(slot=slot.get("slot_id"), yard=owner.get("yard"), project=owner.get("project"),
                  purpose=owner.get("purpose"), state=slot.get("state"))
    fields = {key: value if isinstance(value, str) else "-" for key, value in fields.items()}
    summary.append("{slot}({state}) {project}".format(**fields))
    lines.append("android provision: SDK " + " ".join(f"{key}={json.dumps(value)}" for key, value in fields.items()))
print(", ".join(summary))
print("\n".join(lines))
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

# Sorts before the file name of Gradle's documentation, so the developer's own retention wins.
ANDROID_GRADLE_RETENTION_INIT=init.d/00-subyard-cache-retention.gradle

# Prints the init script that shortens Gradle's own 7-day retention. Gradle before 8.0 has no such setting.
android_gradle_retention_script() { # <days>
  cat <<EOF
// Managed by Subyard; provisioning replaces changes. Set GRADLE_CACHE_RETENTION_DAYS instead.
if (GradleVersion.current() >= GradleVersion.version('8.0')) {
    beforeSettings { settings ->
        settings.caches.createdResources.removeUnusedEntriesAfterDays = $1
        // Gradle 8.8 moved the build cache's retention into caches.
        def buildCache = settings.caches.hasProperty('buildCache') ? settings.caches.buildCache : settings.buildCache.local
        buildCache.removeUnusedEntriesAfterDays = $1
    }
}
EOF
}

# The developer owns the Gradle home and may link init.d elsewhere, so the developer writes the file.
android_install_gradle_retention() { # <Gradle home> <days>
  local target="$1/$ANDROID_GRADLE_RETENTION_INIT" as_dev=()
  [ "$(id -un)" = "$DEV_USER" ] || as_dev=(runuser -u "$DEV_USER" --)
  # shellcheck disable=SC2016 # The inner shell expands its own arguments.
  "${as_dev[@]}" bash -c 'mkdir -p -- "${1%/*}" && tmp="$(mktemp -- "$1.XXXXXX")" || exit
    printf "%s\n" "$2" > "$tmp" && chmod 0644 -- "$tmp" && mv -fT -- "$tmp" "$1" || { rm -f -- "$tmp"; exit 1; }' \
    android-gradle "$target" "$(android_gradle_retention_script "$2")" 2>/dev/null && return
  printf 'subyard-adapter-refusal-v1 %s cannot write %.300s. Make its directory writable for %s, then retry provisioning.\n' \
    "$DEV_USER" "$target" "$DEV_USER" >&2
  return 78
}

# provision.sh loads the shared download helper; these lines name the stage and its time.
android_download() { # <url> <destination> <stage> <checksum>
  local status=0 stage="$3" started=$SECONDS
  printf 'android provision: download stage=%s state=start\n' "$stage" >&2
  subyard_download_https_atomic --checksum "$4" "$1" "$2" || status=$?
  if [ "$status" -eq 0 ]; then
    printf 'android provision: download stage=%s state=complete elapsed_seconds=%s archive_bytes=%s\n' \
      "$stage" "$((SECONDS - started))" "$(stat -c %s -- "$2")" >&2
  else
    printf 'android provision: download stage=%s state=failed exit=%s elapsed_seconds=%s\n' \
      "$stage" "$status" "$((SECONDS - started))" >&2
  fi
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
