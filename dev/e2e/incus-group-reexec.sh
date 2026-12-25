#!/usr/bin/env bash
# Real-host regression: an installed Incus without the operator's incus-admin
# membership, the public installer, and the first init that grants native access.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
STATE=''
MARKER=''
OPERATOR=''
OPERATOR_HOME=''
SUDOERS=''
PROJECT=''
INSTANCE=''
POWER_UNIT=''
POWER_RECONCILER=''
SG_PROOF=''
YARD_NAME=''
RELEASE=''
VERSION=''
LAUNCHER=''
OPERATOR_UID=''
ACCESS_SOCKET=''
SOCKET_ID=''
SOCKET_ACL=''
SEED_IMAGE=subyard-e2e-debian-13-minimal-container
# shellcheck source=tests/helpers/incus-seed-remote.bash
. "$ROOT/tests/helpers/incus-seed-remote.bash"
POLICY_LOCK=/run/lock/subyard-network/policy.lock
POLICY_LOCK_ID=''
POLICY_LOCK_ACL=''

die() { printf 'incus-group-reexec-e2e: %s\n' "$*" >&2; exit 2; }
info() { printf '  [ .. ] %s\n' "$*"; }
ok() { printf '  [ ok ] %s\n' "$*"; }

[ "${SUBYARD_E2E_VM:-}" = 1 ] \
  || die 'run on VM1 through dev/agent-e2e.sh'

if [ "$(id -u)" -ne 0 ]; then
  for command in go sudo; do
    command -v "$command" >/dev/null 2>&1 || die "$command is required"
  done
  info 'building and packaging the current development candidate'
  "$ROOT/dev/build-engine.sh" --force
  if [ ! -f "$ROOT/.subyard-acceptance/candidate.json" ]; then
    rm -rf "$ROOT/.build/group-reexec-release"
    "$ROOT/dev/package-engine.sh" --version 1.0.0-group-reexec.e2e \
      --output-dir "$ROOT/.build/group-reexec-release" >&2
  fi
  exec sudo -n env \
    SUBYARD_E2E_VM="$SUBYARD_E2E_VM" \
    SUBYARD_E2E_TYPE="${SUBYARD_E2E_TYPE:-}" \
    SUBYARD_GROUP_REEXEC_ROOT=1 \
    SUBYARD_E2E_CALLER="$(id -un)" \
    bash "$ROOT/dev/e2e/incus-group-reexec.sh"
fi

[ "${SUBYARD_GROUP_REEXEC_ROOT:-}" = 1 ] \
  || die 'run as the disposable VM operator, not directly as root'
for command in python3 getent grep runuser sg sha256sum ss systemctl timeout useradd userdel visudo; do
  command -v "$command" >/dev/null 2>&1 || die "$command is required"
done
[ -x "$ROOT/.build/yard" ] || die 'development candidate was not built'
[ -x /usr/bin/sg ] || die '/usr/bin/sg is required'

incus() { /usr/bin/incus "$@"; }

operator_env() {
  timeout --foreground 1800 /usr/sbin/runuser -u "$OPERATOR" -- bash -c '
    cd "$1"
    shift
    exec "$@"
  ' _ "$OPERATOR_HOME" env -i \
      PATH="$STATE/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" \
      LANG=C.UTF-8 \
      HOME="$OPERATOR_HOME" \
      USER="$OPERATOR" \
      LOGNAME="$OPERATOR" \
      SHELL=/bin/bash \
      SUBYARD_OPERATOR_HOME="$OPERATOR_HOME" \
      SUBYARD_CONFIG_HOME="$OPERATOR_HOME/.config/subyard" \
      SUBYARD_HOME="$OPERATOR_HOME/.subyard" \
      STORAGE_PATH="$OPERATOR_HOME/.subyard/incus/storage" \
      SUBYARD_NO_AUDIT=1 \
      SUBYARD_KEYS_SYSTEMD_SKIP_ENABLE=1 \
      SUBYARD_POWER_LIBEXEC_DIR="$STATE/power" \
      MIN_DISK_GIB=1 \
      "$@"
}

operator_yard() {
  operator_env "$LAUNCHER" "$@"
}

setting() {
  local yard_name="$1" name="$2" output
  output="$(operator_yard -Y "$yard_name" config show "$name")"
  printf '%s\n' "$output" | sed -n 's/^effective: //p'
}

cleanup_power_fixture() {
  local expected unit_name
  [ -n "$POWER_UNIT" ] || return 0
  case "$POWER_UNIT" in
    /etc/systemd/system/subyard-group-reexec-e2e-v1-*.service) ;;
    *) return 1 ;;
  esac
  if [ -e "$POWER_UNIT" ]; then
    [ -f "$POWER_UNIT" ] && [ ! -L "$POWER_UNIT" ] || return 1
    expected="$(sed "s|@SUBYARD_POWER_RECONCILER@|$POWER_RECONCILER|g" \
      "$ROOT/config/systemd/subyard-power-reconcile.service.in")"
    [ "$(cat "$POWER_UNIT")" = "$expected" ] || return 1
    unit_name="${POWER_UNIT##*/}"
    systemctl disable --now "$unit_name" >/dev/null 2>&1 || true
    find "$POWER_UNIT" -maxdepth 0 -type f -delete || return 1
    systemctl daemon-reload || return 1
  fi
  [ ! -e "$POWER_UNIT" ]
}

cleanup_policy_lock_grant() {
  [ -n "$POLICY_LOCK_ID" ] || return 0
  # Pin the recorded inode: a privileged pathname tool must never select a
  # replacement or a symlink. Failure retains the account instead of reusing its UID.
  python3 - "$POLICY_LOCK" "$POLICY_LOCK_ID" "$OPERATOR_UID" "$POLICY_LOCK_ACL" <<'PYACL'
import fcntl, os, stat, subprocess, sys
path, identity, uid, unrelated = sys.argv[1:]
fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_CLOEXEC)
try:
    fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
    def key(value):
        return f"{value.st_dev}:{value.st_ino}:{value.st_uid}:{value.st_gid}:{stat.S_IMODE(value.st_mode):o}"
    def check():
        pinned, current = os.fstat(fd), os.lstat(path)
        if not stat.S_ISREG(pinned.st_mode) or pinned.st_nlink != 1 or key(pinned) != identity or key(current) != identity:
            raise RuntimeError("recorded policy lock changed")
    def acl():
        result = subprocess.run(["/usr/bin/getfacl", "-cpnE", "--", f"/proc/self/fd/{fd}"],
                                pass_fds=(fd,), check=True, capture_output=True, text=True, timeout=10)
        return result.stdout.strip().splitlines()
    check()
    before = acl()
    expected = [line for line in before if not line.startswith(f"user:{uid}:") and not line.startswith("mask:")]
    if "\n".join(expected) != unrelated:
        raise RuntimeError("unrelated policy lock access changed")
    actor = [line for line in before if line.startswith(f"user:{uid}:")]
    if actor and actor != [f"user:{uid}:rw-"]:
        raise RuntimeError("fixture actor grant is ambiguous")
    check()
    if actor:
        subprocess.run(["/usr/bin/setfacl", "-n", "-x", f"u:{uid}", "--", f"/proc/self/fd/{fd}"],
                       pass_fds=(fd,), check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=10)
    check()
    after = acl()
    if any(line.startswith(f"user:{uid}:") for line in after) or "\n".join(line for line in after if not line.startswith("mask:")) != unrelated:
        raise RuntimeError("policy lock grant cleanup did not preserve native access")
finally:
    os.close(fd)
PYACL
}

cleanup() {
  local rc=$? project_marker='' account_home='' expected_sudoers keep_state=0
  trap - EXIT INT TERM
  set +e

  if [ -n "$PROJECT" ] && command -v incus >/dev/null 2>&1 \
    && incus project show "$PROJECT" >/dev/null 2>&1; then
    project_marker="$(incus project get "$PROJECT" user.subyard.e2e 2>/dev/null)"
    if { [ -z "$project_marker" ] || [ "$project_marker" = "$MARKER" ]; } \
      && [ -x "$LAUNCHER" ] && [ -f "$OPERATOR_HOME/.config/subyard/config.env" ] \
      && grep -Fqx "# $MARKER" "$OPERATOR_HOME/.config/subyard/config.env"; then
      operator_yard -Y "$YARD_NAME" teardown --yes >/dev/null 2>&1 || rc=3
    else
      printf 'incus-group-reexec-e2e: refusing to remove ambiguous project %s\n' \
        "$PROJECT" >&2
      rc=3
    fi
  fi

  e2e_seed_close || rc=3

  if [ -n "$PROJECT" ] && command -v incus >/dev/null 2>&1 \
    && incus project show "$PROJECT" >/dev/null 2>&1; then
    printf 'incus-group-reexec-e2e: retaining fixture after incomplete yard teardown\n' >&2
    rc=3
    keep_state=1
  fi

  if [ "$keep_state" = 0 ]; then
    if ! cleanup_power_fixture; then
      printf 'incus-group-reexec-e2e: retaining fixture after incomplete power cleanup\n' >&2
      rc=3
      keep_state=1
    fi
  fi
  if [ -n "$SUDOERS" ] && [ -e "$SUDOERS" ]; then
    expected_sudoers="$OPERATOR ALL=(root) NOPASSWD: ALL"
    case "$SUDOERS" in /etc/sudoers.d/subyard-group-reexec-*) ;;
      *) rc=3; expected_sudoers='' ;;
    esac
    if [ -n "$expected_sudoers" ] && [ -f "$SUDOERS" ] && [ ! -L "$SUDOERS" ] \
      && [ "$(cat "$SUDOERS")" = "$expected_sudoers" ] \
      && [ "$(stat -c '%u:%g:%a' "$SUDOERS")" = 0:0:440 ]; then
      find "$SUDOERS" -maxdepth 0 -type f -delete || rc=3
    else
      printf 'incus-group-reexec-e2e: refusing to remove changed sudoers file %s\n' \
        "$SUDOERS" >&2
      rc=3
    fi
  fi

  if [ "$keep_state" = 0 ] && [ -n "$OPERATOR" ] \
    && getent passwd "$OPERATOR" >/dev/null 2>&1; then
    account_home="$(getent passwd "$OPERATOR" | cut -d: -f6)"
    if [[ "$OPERATOR" = sy-group-* ]] && [ "$account_home" = "$OPERATOR_HOME" ] \
      && [ -f "$OPERATOR_HOME/.subyard-group-reexec-home" ] \
      && [ "$(cat "$OPERATOR_HOME/.subyard-group-reexec-home")" = "$MARKER" ]; then
      if [ -n "$ACCESS_SOCKET" ] && [ -S "$ACCESS_SOCKET" ] && [ ! -L "$ACCESS_SOCKET" ] \
        && [ "$(stat -c '%d:%i:%u:%g:%a' "$ACCESS_SOCKET")" = "$SOCKET_ID" ]; then
        if /usr/bin/getfacl -cpnE -- "$ACCESS_SOCKET" | grep -Fx >/dev/null "user:$OPERATOR_UID:rw-"; then
          /usr/bin/setfacl -n -x "u:$OPERATOR_UID" -- "$ACCESS_SOCKET" || { rc=3; keep_state=1; }
        fi
      elif [ -n "$ACCESS_SOCKET" ] && [ -S "$ACCESS_SOCKET" ] \
        && /usr/bin/getfacl -cpnE -- "$ACCESS_SOCKET" | grep -Fx >/dev/null "user:$OPERATOR_UID:rw-"; then
        printf 'incus-group-reexec-e2e: retaining operator after socket identity changed\n' >&2
        rc=3; keep_state=1
      fi
      if [ "$keep_state" = 0 ] && ! cleanup_policy_lock_grant; then
        printf 'incus-group-reexec-e2e: retaining operator after ambiguous policy-lock ACL cleanup\n' >&2
        rc=3; keep_state=1
      fi
      if [ "$keep_state" = 0 ]; then
        [ "$(id -u "$OPERATOR")" = "$OPERATOR_UID" ] || { rc=3; keep_state=1; }
      fi
      if [ "$keep_state" = 0 ]; then
        userdel "$OPERATOR" >/dev/null 2>&1 || rc=3
      fi
    else
      printf 'incus-group-reexec-e2e: refusing to remove ambiguous fixture account %s\n' \
        "$OPERATOR" >&2
      rc=3
    fi
  fi

  if [ "$keep_state" = 0 ] && [ -n "$STATE" ] \
    && [[ "$STATE" = /var/tmp/subyard-group-reexec.* ]] \
    && [ -f "$STATE/.marker" ] && [ "$(cat "$STATE/.marker")" = "$MARKER" ] \
    && ! getent passwd "$OPERATOR" >/dev/null 2>&1; then
    find "$STATE" -depth -delete || rc=3
  fi
  exit "$rc"
}
trap cleanup EXIT INT TERM

ensure_incus_platform() {
  local base_operator base_home platform_root marker temporary
  if command -v incus >/dev/null 2>&1 \
    && [ -x /usr/bin/getfacl ] && [ -x /usr/bin/setfacl ] \
    && incus info >/dev/null 2>&1 \
    && incus storage show default --project default >/dev/null 2>&1 \
    && incus network show incusbr0 --project default >/dev/null 2>&1; then
    return
  fi

  base_operator="${SUBYARD_E2E_CALLER:-}"
  getent passwd "$base_operator" >/dev/null 2>&1 \
    || die 'could not resolve the disposable VM operator for platform setup'
  base_home="$(getent passwd "$base_operator" | cut -d: -f6)"
  platform_root="$base_home/.cache/subyard-e2e-platform"
  marker="$platform_root/.subyard-e2e-platform-marker"
  info 'reconciling the real Incus platform with the product installer'
  install -d -o "$base_operator" -g "$(id -gn "$base_operator")" -m 0700 \
    "$platform_root"
  /usr/sbin/runuser -u "$base_operator" -- env -i \
    PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    LANG=C.UTF-8 HOME="$base_home" USER="$base_operator" LOGNAME="$base_operator" \
    SHELL=/bin/bash ROOT="$ROOT" PLATFORM_ROOT="$platform_root" \
    SUBYARD_USER="$base_operator" bash -c '
      set -euo pipefail
      . "$ROOT/tests/helpers/test-context.sh"
      setup_test_context "$PLATFORM_ROOT/bootstrap"
      export SUBYARD_USER SUBYARD_OPERATOR_HOME="$HOME"
      export SUBYARD_DISPATCHER_PATH="$ROOT/.build/yard"
      export SUBYARD_CONFIG_DIR="$ROOT/config"
      export SUBYARD_CONFIG_HOME="$PLATFORM_ROOT/bootstrap-config"
      export SUBYARD_HOME="$PLATFORM_ROOT"
      export STORAGE_PATH="$PLATFORM_ROOT/incus/incus/storage"
      export HOST_BASE="$PLATFORM_ROOT/bootstrap-host-data"
      export RESTRICTED_DISK_PATHS="$HOST_BASE"
      set -a
      . "$ROOT/config/host.env"
      set +a
      bash "$ROOT/scripts/01-install-incus.sh" --yes --zabbly
    '
  [ -x /usr/bin/incus ] || die 'product installer did not install Incus'
  incus info >/dev/null 2>&1 || die 'Incus owner API is unavailable after reconciliation'
  incus storage show default --project default >/dev/null 2>&1 \
    || die 'Incus default storage pool is unavailable after reconciliation'
  incus network show incusbr0 --project default >/dev/null 2>&1 \
    || die 'Incus managed bridge is unavailable after reconciliation'
  if [ -e "$marker" ]; then
    [ "$(cat "$marker")" = subyard-e2e-platform-v1 ] \
      || die "unexpected shared E2E platform marker: $marker"
  else
    temporary="$(mktemp "$platform_root/.platform-marker.XXXXXX")"
    printf '%s\n' subyard-e2e-platform-v1 > "$temporary"
    chown "$base_operator:$(id -gn "$base_operator")" "$temporary"
    chmod 0600 "$temporary"
    mv -f -- "$temporary" "$marker"
  fi
}

STATE="$(mktemp -d /var/tmp/subyard-group-reexec.XXXXXX)"
# The installer pins and reads every ancestor of the operator home.
chmod 0755 "$STATE"
token="$(printf '%s' "${STATE##*.}" | tr '[:upper:]' '[:lower:]')"
MARKER="subyard-group-reexec-e2e-v1-$token"
printf '%s\n' "$MARKER" > "$STATE/.marker"
chmod 0600 "$STATE/.marker"
OPERATOR="sy-group-$token"
OPERATOR_HOME="$STATE/home"
SUDOERS="/etc/sudoers.d/subyard-group-reexec-$token"
# Plain init of a new named yard writes its own definition: no yard file exists
# beforehand, so the first init runs on a cold installation.
YARD_NAME="group-reexec-$token"
PROJECT="subyard-$YARD_NAME"
INSTANCE="yard-$YARD_NAME"
POWER_UNIT="/etc/systemd/system/$MARKER.service"
POWER_RECONCILER="$STATE/power/yard-boot-reconcile"
SG_PROOF="$STATE/sg-invocations"
RELEASE="$STATE/release"
LAUNCHER="$STATE/home/.local/bin/yard"

ensure_incus_platform
getent passwd "$OPERATOR" >/dev/null 2>&1 \
  && die "refusing existing fixture account $OPERATOR"
[ ! -e "$SUDOERS" ] || die "refusing existing sudoers fixture $SUDOERS"
[ ! -e "$POWER_UNIT" ] || die "refusing existing power unit fixture $POWER_UNIT"
incus project show "$PROJECT" >/dev/null 2>&1 \
  && die "refusing existing Incus project $PROJECT"

useradd --user-group --no-create-home --home-dir "$OPERATOR_HOME" \
  --shell /bin/bash "$OPERATOR"
install -d -o "$OPERATOR" -g "$OPERATOR" -m 0700 \
  "$OPERATOR_HOME" "$OPERATOR_HOME/.config/subyard" \
  "$OPERATOR_HOME/.subyard" "$OPERATOR_HOME/host"
printf '%s\n' "$MARKER" > "$OPERATOR_HOME/.subyard-group-reexec-home"
chown "$OPERATOR:$OPERATOR" "$OPERATOR_HOME/.subyard-group-reexec-home"
chmod 0600 "$OPERATOR_HOME/.subyard-group-reexec-home"
[ "$(cat "$OPERATOR_HOME/.subyard-group-reexec-home")" = "$MARKER" ] \
  || die 'fixture home ownership marker changed before initialization'
chown -R "$OPERATOR:$OPERATOR" "$OPERATOR_HOME"
[ -z "$(find "$OPERATOR_HOME" \! -user "$OPERATOR" -print -quit)" ] \
  || die 'fixture operator does not own its fresh home tree'

if [ -f "$ROOT/.subyard-acceptance/candidate.json" ]; then
  VERSION="$(jq -er .version "$ROOT/.subyard-acceptance/candidate.json")"
  cp -a "$ROOT/.subyard-acceptance/release" "$RELEASE"
else
  VERSION=1.0.0-group-reexec.e2e
  cp -a "$ROOT/.build/group-reexec-release" "$RELEASE"
fi
chown -R "$OPERATOR:$OPERATOR" "$RELEASE"

printf '%s ALL=(root) NOPASSWD: ALL\n' "$OPERATOR" > "$STATE/sudoers"
chmod 0440 "$STATE/sudoers"
visudo -cf "$STATE/sudoers" >/dev/null
install -o root -g root -m 0440 "$STATE/sudoers" "$SUDOERS"

install -d -m 0755 "$STATE/bin"
cat > "$STATE/bin/sg" <<EOF
#!/usr/bin/env bash
set -euo pipefail
if [ "\$#" -eq 3 ] && [ "\$1" = incus-admin ] && [ "\$2" = -c ]; then
  printf 'incus-admin\n' >> '$SG_PROOF'
fi
exec /usr/bin/sg "\$@"
EOF
chmod 0755 "$STATE/bin/sg"
install -o "$OPERATOR" -g "$OPERATOR" -m 0600 /dev/null "$SG_PROOF"

id -nG "$OPERATOR" | tr ' ' '\n' | grep -Fx >/dev/null incus-admin \
  && die 'fresh fixture account unexpectedly belongs to incus-admin'
operator_env id -nG | tr ' ' '\n' | grep -Fx >/dev/null incus-admin \
  && die 'fresh fixture process unexpectedly has incus-admin active'
if operator_env /usr/bin/incus info >/dev/null 2>&1; then
  die 'fresh fixture process can already reach Incus without incus-admin'
fi
ok 'isolated operator starts without Incus group membership or socket access'

OPERATOR_UID="$(id -u "$OPERATOR")"
ACCESS_SOCKET=/var/lib/incus/unix.socket
[ ! -S /run/incus/unix.socket ] || ACCESS_SOCKET=/run/incus/unix.socket
[ -S "$ACCESS_SOCKET" ] && [ ! -L "$ACCESS_SOCKET" ] || die 'native socket is unavailable'
[ -x /usr/bin/getfacl ] && [ -x /usr/bin/setfacl ] || die 'native ACL tools are unavailable'
SOCKET_ID="$(stat -c '%d:%i:%u:%g:%a' "$ACCESS_SOCKET")"
SOCKET_ACL="$(/usr/bin/getfacl -cpnE -- "$ACCESS_SOCKET" | sed '/^mask:/d')"

# A minimal system has neither jq nor git. The driver keeps its own jq, which
# the fixture operator does not find.
install -m 0755 "$(command -v jq)" "$STATE/driver-jq"
jq() { "$STATE/driver-jq" "$@"; }
remove_packages() {
  local tool
  DEBIAN_FRONTEND=noninteractive apt-get remove -y -qq "$@" >/dev/null || die "could not remove $*"
  for tool in "$@"; do
    if operator_env bash -c 'command -v "$1"' _ "$tool" >/dev/null; then die "$tool is still available"; fi
  done
}
remove_packages jq git

info 'checking the host with the public installer'
install_check="$STATE/install-check.json"
operator_env YARD_RELEASE_BASE_URL="file://$RELEASE" \
  bash "$RELEASE/subyard-install.sh" --version "$VERSION" --check --json > "$install_check" \
  || die 'installer check failed'
jq -e --arg version "$VERSION" '.schemaVersion == 1 and .version == $version and .missingTools == []
  and .refusals == [] and .existingRuntime == null' "$install_check" >/dev/null \
  || { cat "$install_check" >&2; die 'installer check did not accept a fresh host'; }
[ ! -e "$OPERATOR_HOME/.subyard/runtime" ] || die 'installer check created the runtime'

info 'installing the packaged candidate through the public installer without Incus access'
install_output="$STATE/install.out"
if ! operator_env YARD_RELEASE_BASE_URL="file://$RELEASE" \
  bash "$RELEASE/subyard-install.sh" --version "$VERSION" --yes > "$install_output" 2>&1; then
  tail -n 80 "$install_output" >&2 || true
  die 'public installer failed on a host whose Incus this operator cannot reach'
fi
[ -x "$LAUNCHER" ] || die 'public installer did not publish the yard entrypoint'
operator_yard migrate --check --json | jq -e '.outcome.status == "ready"' >/dev/null \
  || die 'installed release is not ready without Incus access'
[ "$(stat -c '%d:%i:%u:%g:%a' "$ACCESS_SOCKET")" = "$SOCKET_ID" ] \
  && [ "$(/usr/bin/getfacl -cpnE -- "$ACCESS_SOCKET" | sed '/^mask:/d')" = "$SOCKET_ACL" ] \
  || die 'public installer changed native socket access'
id -nG "$OPERATOR" | tr ' ' '\n' | grep -Fx >/dev/null incus-admin \
  && die 'public installer changed incus-admin membership'
[ ! -s "$SG_PROOF" ] || die 'public installer invoked sg'
ok 'public installer completed the cold release transition without Incus access'


base_image=subyard-e2e-debian-13-container
fallback_image=images:ubuntu/24.04
if [ "${SUBYARD_E2E_TYPE:-}" = system-container ]; then
  # Serve the local seed over loopback to its otherwise isolated image namespace.
  e2e_seed_open "$STATE" "$SEED_IMAGE" operator_env /usr/bin/incus || die 'cannot serve the seeded image'
  base_image="${seed_image:?loopback image unavailable}"
  fallback_image="$base_image"
elif ! incus image info "$base_image" --project default >/dev/null 2>&1; then
  base_image=images:debian/13
fi
# Host-wide settings are not yard state: the installation stays cold. Host
# paths stay per-yard derivations, so the new yard shares none with default.
cat > "$OPERATOR_HOME/.config/subyard/config.env" <<EOF
# $MARKER
YARD_IMAGE=$base_image
YARD_IMAGE_FALLBACK=$fallback_image
CODING_TOOL_INTEGRATIONS=
ENVIRONMENT_PROFILES=
HOST_MOUNTS=
FORWARD_SSH_AGENT=0
# Release readiness observes persisted power paths, not command overrides.
SUBYARD_POWER_RECONCILER_PATH=$POWER_RECONCILER
SUBYARD_POWER_UNIT_PATH=$POWER_UNIT
EOF
if [ "${SUBYARD_E2E_TYPE:-}" = system-container ]; then
  printf 'SHIFT_MODE=acl\n' >> "$OPERATOR_HOME/.config/subyard/config.env"
fi
chown "$OPERATOR:$OPERATOR" "$OPERATOR_HOME/.config/subyard/config.env"
chmod 0600 "$OPERATOR_HOME/.config/subyard/config.env"

[ "$(setting default SSH_PORT)" = 2222 ] \
  || die 'fresh default yard did not start with shipped SSH_PORT 2222'
[ ! -e "$OPERATOR_HOME/.config/subyard/yards/$YARD_NAME" ] \
  || die 'named yard definition exists before its first init'

# Initialize only the existing native lock contract, without actor grants or
# network readiness. Its retained inode is the unrelated-access preservation oracle.
"$ROOT/.build/yard" _network-lock ensure || die 'native policy lock initialization failed'
[ -f "$POLICY_LOCK" ] && [ ! -L "$POLICY_LOCK" ] \
  && [ "$(stat -c '%u:%g:%a:%h' "$POLICY_LOCK")" = "0:$(getent group incus-admin | cut -d: -f3):660:1" ] \
  || die 'native policy lock ownership or permissions are unsafe'
POLICY_LOCK_ID="$(stat -c '%d:%i:%u:%g:%a' "$POLICY_LOCK")"
POLICY_LOCK_ACL="$(/usr/bin/getfacl -cpnE -- "$POLICY_LOCK" | sed '/^mask:/d')"
if operator_yard _network-lock check >/dev/null 2>&1; then
  die 'fresh actor can already check the native policy lock'
fi
if operator_env python3 - "$POLICY_LOCK" >/dev/null 2>&1 <<'PYLOCK'
import fcntl, os, sys
fd = os.open(sys.argv[1], os.O_RDWR | os.O_NOFOLLOW)
try:
    fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
finally:
    os.close(fd)
PYLOCK
then
  die 'fresh actor can already acquire the native policy lock'
fi
info 'running the first named init of the installed runtime while retaining its approved parent'

first_output="$STATE/first-init.out"
if ! operator_env DEV_UID=1357 "$LAUNCHER" -Y "$YARD_NAME" init --yes > "$first_output" 2>&1; then
  tail -n 160 "$first_output" >&2 || true
  # Owner-level readiness facts only: plan step IDs, decisions and the outcome.
  operator_yard migrate --check --json 2>/dev/null | jq -c 'del(.domains)' 2>/dev/null | { head -c 8000 && cat >/dev/null; } >&2 || true
  printf '\n' >&2
  operator_yard migrate --check 2>&1 | sed -nE 's/^  \[(apply|skip|conditional)\] ([A-Za-z0-9_.:-]+).*/  [\1] \2/p; /observed:|desired:/p' | sed -n '1,80p' >&2 || true
  die 'first named init did not survive incus-admin activation'
fi
named_port="$(setting "$YARD_NAME" SSH_PORT)"
case "$named_port" in ''|2222|*[!0-9]*) die "named yard did not receive its own SSH port: $named_port" ;; esac
grep -Fq "added $OPERATOR to incus-admin" "$first_output" \
  || die 'product installer did not add the fixture operator to incus-admin'
grep -Fq 'install the missing packages jq, git' "$first_output" \
  && operator_env jq --version >/dev/null && operator_env git --version >/dev/null \
  || die 'first init did not name and install the missing packages'
grep -Fq "SSH_PORT $named_port is unique across configured yards" "$first_output" \
  || die 'retained init did not validate the named SSH port in isolated contexts'
grep -Fq 'Subyard initialized' "$first_output" \
  || die 'retained first init did not complete'
[ ! -s "$SG_PROOF" ] || die 'first init replaced its approved parent through sg'
[ "$(stat -c '%d:%i:%u:%g:%a' "$ACCESS_SOCKET")" = "$SOCKET_ID" ] \
  || die 'operator activation changed native socket identity or permissions'
/usr/bin/getfacl -cpnE -- "$ACCESS_SOCKET" | grep -Fx >/dev/null "user:$OPERATOR_UID:rw-" \
  || die 'first native init did not grant the captured operator socket access'
[ "$(/usr/bin/getfacl -cpnE -- "$ACCESS_SOCKET" | sed "/^user:$OPERATOR_UID:/d; /^mask:/d")" = "$SOCKET_ACL" ] \
  || die 'operator activation changed unrelated native socket access'

[ "$(stat -c '%d:%i:%u:%g:%a' "$POLICY_LOCK")" = "$POLICY_LOCK_ID" ] \
  || die 'operator activation changed native policy-lock identity or permissions'
/usr/bin/getfacl -cpnE -- "$POLICY_LOCK" | grep -Fx >/dev/null "user:$OPERATOR_UID:rw-" \
  || die 'first native init did not grant the captured operator policy-lock access'
[ "$(/usr/bin/getfacl -cpnE -- "$POLICY_LOCK" | sed "/^user:$OPERATOR_UID:/d; /^mask:/d")" = "$POLICY_LOCK_ACL" ] \
  || die 'operator activation changed unrelated native policy-lock access'
ok 'retained native parent verified and acquired the original policy lock without sg'

id -nG "$OPERATOR" | tr ' ' '\n' | grep -Fx >/dev/null incus-admin \
  || die 'product installer did not persist incus-admin membership'
incus project show "$PROJECT" >/dev/null 2>&1 \
  || die 'first init did not create its Incus project'
incus info "$INSTANCE" --project "$PROJECT" >/dev/null 2>&1 \
  || die 'first init did not create its Incus instance'
incus project set "$PROJECT" user.subyard.e2e="$MARKER"
incus config set "$INSTANCE" user.subyard.e2e="$MARKER" --project "$PROJECT"
initial_state="$(incus list "$INSTANCE" --project "$PROJECT" -f csv -c s)"
case "$initial_state" in STOPPED | RUNNING) ;;
  *) die "first init left unexpected instance state $initial_state" ;;
esac
info 'starting the initialized yard (a no-op when running) to inspect its provisioned identity'
start_output="$STATE/start.out"
if ! operator_yard -Y "$YARD_NAME" start --yes > "$start_output" 2>&1; then
  tail -n 120 "$start_output" >&2 || true
  die 'could not start the initialized yard for identity verification'
fi
running_state="$(incus list "$INSTANCE" --project "$PROJECT" -f csv -c s)"
[ "$running_state" = RUNNING ] \
  || die "yard start completed with unexpected instance state $running_state"
if ! actual_dev_uid="$(incus exec "$INSTANCE" --project "$PROJECT" -- id -u dev)"; then
  die 'running yard did not expose its provisioned dev account for UID verification'
fi
[ "$actual_dev_uid" = 1357 ] \
  || die "explicit DEV_UID launch override resolved to $actual_dev_uid instead of 1357"
[ "$(setting default SSH_PORT)" = 2222 ] \
  || die 'named init polluted the default SSH port'
[ "$(setting "$YARD_NAME" SSH_PORT)" = "$named_port" ] \
  || die 'named init changed the named SSH port'
ok 'retained parent preserved the explicit override and named-yard boundary'

instance_snapshot() {
  local state config_hash init_start
  state="$(incus list "$INSTANCE" --project "$PROJECT" -f csv -c s)"
  config_hash="$(incus config show "$INSTANCE" --project "$PROJECT" | sha256sum \
    | awk '{print $1}')"
  init_start="$(incus exec "$INSTANCE" --project "$PROJECT" -- awk '{print $22}' \
    /proc/1/stat)"
  printf '%s:%s:%s\n' "$state" "$config_hash" "$init_start"
}

before="$(instance_snapshot)"
retry_output="$STATE/retry-init.out"
info 're-running init to verify convergence'
if ! operator_env DEV_UID=1357 "$LAUNCHER" -Y "$YARD_NAME" init --yes > "$retry_output" 2>&1; then
  tail -n 160 "$retry_output" >&2 || true
  die 'repeated init failed'
fi
if ! grep -Fq 'Everything is already set up' "$retry_output"; then
  # Only canonical decisions and IDs: no config, target or private binding payload.
  sed -nE 's/^  \[(apply|skip|conditional)\] (init\.[A-Za-z0-9_.-]+):.*/  [\1] \2/p' \
    "$retry_output" | tail -n 40 >&2
  die 'repeated init did not report convergence'
fi
[ "$(instance_snapshot)" = "$before" ] \
  || die 'repeated init restarted or mutated the converged yard'
[ ! -s "$SG_PROOF" ] || die 'converged retry unexpectedly invoked sg'
[ "$(setting default SSH_PORT)" = 2222 ] \
  || die 'converged retry polluted the default SSH port'

info 'removing jq from the set-up host'
remove_packages jq
stop_output="$STATE/stop-without-jq.out"
operator_yard -Y "$YARD_NAME" stop --yes > "$stop_output" 2>&1 \
  || { tail -n 40 "$stop_output" >&2; die 'stop failed without jq'; }
[ "$(incus list "$INSTANCE" --project "$PROJECT" -f csv -c s)" = STOPPED ] || die 'stop without jq left the yard running'
host_snapshot() {
  find "$OPERATOR_HOME/.config/subyard" -type f -exec sha256sum {} + | sort
  incus config show "$INSTANCE" --project "$PROJECT"
  incus list "$INSTANCE" --project "$PROJECT" -f csv -c s
}
before="$(host_snapshot)"
refused_output="$STATE/refused-start.out"
if operator_yard -Y "$YARD_NAME" start --yes > "$refused_output" 2>&1; then
  die 'start continued on a set-up host without jq'
fi
grep -Fq "not installed on this host: jq; run yard -Y $YARD_NAME init, then repeat the command" "$refused_output" \
  || { tail -n 40 "$refused_output" >&2; die 'start did not name jq and the command that installs it'; }
[ "$(host_snapshot)" = "$before" ] || die 'the refused start changed the installation'
repair_output="$STATE/repair-init.out"
if ! operator_env DEV_UID=1357 "$LAUNCHER" -Y "$YARD_NAME" init --yes > "$repair_output" 2>&1; then
  tail -n 160 "$repair_output" >&2 || true
  die 'init failed on a set-up host without jq'
fi
grep -Fq 'install the missing packages jq' "$repair_output" && operator_env jq --version >/dev/null \
  || die 'init did not name and install the missing jq'
operator_yard -Y "$YARD_NAME" start --yes > "$start_output" 2>&1 \
  || { tail -n 120 "$start_output" >&2; die 'the repeated start failed after init installed jq'; }
[ "$(incus list "$INSTANCE" --project "$PROJECT" -f csv -c s)" = RUNNING ] || die 'the repeated start left the yard stopped'
ok 'a set-up host without jq stops its yard, refuses its start and gets jq from the next init'

info 'removing jq again while the yard runs'
before="$(instance_snapshot)"
remove_packages jq
if ! operator_env DEV_UID=1357 "$LAUNCHER" -Y "$YARD_NAME" init --yes > "$repair_output" 2>&1; then
  tail -n 160 "$repair_output" >&2 || true
  die 'init failed on a running yard without jq'
fi
grep -Fq 'install the missing packages jq' "$repair_output" && operator_env jq --version >/dev/null \
  || die 'init of the running yard did not name and install the missing jq'
after="$(instance_snapshot)"
[ "${after%%:*}" = RUNNING ] && [ "${after##*:}" = "${before##*:}" ] || die 'installing jq restarted the yard'
if ! operator_env DEV_UID=1357 "$LAUNCHER" -Y "$YARD_NAME" init --yes > "$repair_output" 2>&1; then
  tail -n 160 "$repair_output" >&2 || true
  die 'init failed after it installed jq in place'
fi
grep -Fq 'Everything is already set up' "$repair_output" || die 'init did not converge after it installed jq'
ok 'init of a running yard installs jq without a restart and then converges'

printf 'ok: the public installer and first named init work before incus-admin membership is active, retaining exact approval through native operator access\n'
