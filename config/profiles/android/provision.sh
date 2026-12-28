#!/usr/bin/env bash
# subyard-provision-check-v1
# config/profiles/android/provision.sh — install the Android toolchain into the yard (run as root
# inside the yard by the Go provision workflow; idempotent).
set -euo pipefail

check_only=0
case "${1:-}" in
  --check) check_only=1; shift ;;
  "") ;;
  *) printf 'android provision: unknown argument %s\n' "$1" >&2; exit 2 ;;
esac
[ "$#" -eq 0 ] || { printf 'android provision: unexpected argument\n' >&2; exit 2; }

PROFILE_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=config/profiles/android/provision-helpers.sh
. "$PROFILE_DIR/provision-helpers.sh"
download_helper="$PROFILE_DIR/download.sh"
[ -f "$download_helper" ] || download_helper="$PROFILE_DIR/../../../scripts/lib/download.sh"
# shellcheck source=scripts/lib/download.sh
. "$download_helper"
TOOLCHAIN_MANIFEST="$PROFILE_DIR/toolchain.json"
# Selected defaults come from profile configuration, including direct hook invocations.
selection="$(python3 "$PROFILE_DIR/toolchain.py" defaults "$TOOLCHAIN_MANIFEST")"
IFS=$'\t' read -r ANDROID_API JDK_VERSION <<< "$selection"
export ANDROID_API JDK_VERSION
ANDROID_SDK_ROOT="${ANDROID_SDK_ROOT:-/srv/cache/android-sdk}"
# profile.conf's GRADLE_USER_HOME is for L2; L1 agents share this yard-local cache.
GRADLE_USER_HOME="${YARD_GRADLE_USER_HOME:-/srv/cache/gradle}"
GRADLE_RETENTION_INIT=init.d/subyard-cache-retention.gradle
GRADLE_CACHE_RETENTION_DAYS="${GRADLE_CACHE_RETENTION_DAYS:-3}"
DEV_USER="${DEV_USER:-dev}"
JDK_HOME="/opt/jdk-${JDK_VERSION}"
PUBLIC_ROOT="${ANDROID_PUBLIC_ROOT:-$ANDROID_SDK_ROOT/.subyard}"
# Validate the complete selection before any provision side effects.
toolchain_plan="$(python3 "$PROFILE_DIR/toolchain.py" plan "$TOOLCHAIN_MANIFEST")"
emulator_libraries=(libpulse0 libnss3)
skill_delivery() {
  local helper="$PROFILE_DIR/agent-skills.py"
  [ -f "$helper" ] || helper="$PROFILE_DIR/../../skills/deliver.py"
  if [ ! -f "$helper" ]; then
    helper="${ANDROID_TEST_ROOT:-}/usr/local/libexec/subyard/agent-skills"
  fi
  [ -z "${ANDROID_TEST_ROOT:-}" ] || helper="$ANDROID_TEST_ROOT/usr/local/libexec/subyard/agent-skills"
  python3 "$helper" "$1" --provider profile-android --source "$PROFILE_DIR/skills" --home "$(getent passwd "$DEV_USER" | cut -d: -f6)" --uid "$(id -u "$DEV_USER")" --gid "$(id -g "$DEV_USER")"
}


if [ "$check_only" -eq 1 ]; then
  root_prefix="${ANDROID_TEST_ROOT:-}"
  rooted() { printf '%s%s' "$root_prefix" "$1"; }
  changed=0
  skill_delivery check-registered || changed=1
  for command in curl unzip flock setsid cage Xwayland python3 socat systemctl docker slirp4netns ip; do
    command -v "$command" >/dev/null 2>&1 || changed=1
  done
  for library in "${emulator_libraries[@]}"; do
    [ "$(dpkg-query -W -f='${Status}' "$library" 2>/dev/null)" = 'install ok installed' ] || changed=1
  done
  jdk_home="$(rooted "$JDK_HOME")"
  sdk_root="$(rooted "$ANDROID_SDK_ROOT")"
  gradle_root="$(rooted "$GRADLE_USER_HOME")"
  python3 "$PROFILE_DIR/toolchain.py" check "$TOOLCHAIN_MANIFEST" "$root_prefix" || changed=1
  expected_owner="$(id -u "$DEV_USER"):$(id -g "$DEV_USER")"
  [ -d "$gradle_root" ] && [ ! -L "$gradle_root" ] \
    && [ "$(stat -c '%u:%g' "$gradle_root" 2>/dev/null)" = "$expected_owner" ] || changed=1
  gradle_init="$gradle_root/$GRADLE_RETENTION_INIT"
  [ ! -L "$gradle_init" ] && android_gradle_retention_script "$GRADLE_CACHE_RETENTION_DAYS" | cmp -s - "$gradle_init" || changed=1
  [ "$(docker image inspect -f '{{.Config.User}}' subyard-android-env:1 2>/dev/null)" = "$expected_owner" ] || changed=1
  profile_env="$(rooted /etc/profile.d/subyard-android.sh)"
  [ -f "$profile_env" ] && [ ! -L "$profile_env" ] \
    && grep -Fxq "export JAVA_HOME=\"$JDK_HOME\"" "$profile_env" \
    && grep -Fxq "export ANDROID_HOME=\"$ANDROID_SDK_ROOT\"" "$profile_env" \
    && grep -Fxq "export ANDROID_SDK_ROOT=\"$ANDROID_SDK_ROOT\"" "$profile_env" \
    && grep -Fxq "export GRADLE_USER_HOME=\"$GRADLE_USER_HOME\"" "$profile_env" \
    && grep -Fxq "export PATH=\"$PUBLIC_ROOT/bin:$JDK_HOME/bin:$ANDROID_SDK_ROOT/platform-tools:$ANDROID_SDK_ROOT/cmdline-tools/latest/bin:\$PATH\"" "$profile_env" \
    || changed=1
  install_root="$(rooted /usr/local/lib/subyard-android)"
  for source in pool.py client.py web.py viewer.html runtime.sh toolchain.json toolchain-metadata.xml; do
    [ -f "$install_root/$source" ] && [ ! -L "$install_root/$source" ] \
      && cmp -s "$PROFILE_DIR/$source" "$install_root/$source" || changed=1
  done
  IFS=$'\t' read -r _ viewer_digest <<< "$(python3 "$PROFILE_DIR/toolchain.py" viewer-server "$TOOLCHAIN_MANIFEST")"
  [ -f "$install_root/scrcpy-server" ] && [ ! -L "$install_root/scrcpy-server" ] \
    && [ "$(sha256sum < "$install_root/scrcpy-server" | cut -d' ' -f1)" = "$viewer_digest" ] || changed=1
  root_owner='0:0'
  [ -z "$root_prefix" ] || root_owner="$(id -u):$(id -g)"
  [ "$(stat -c '%u:%g' "$jdk_home" 2>/dev/null)" = "$root_owner" ] || changed=1
  [ "$(stat -c '%u:%g' "$sdk_root" 2>/dev/null)" = "$root_owner" ] || changed=1
  public_root="$(rooted "$PUBLIC_ROOT")"
  [ -x "$public_root/bin/android-broker" ] || changed=1
  for retired in yard yard-emu; do
    if [ -e "$public_root/bin/$retired" ] || [ -L "$public_root/bin/$retired" ]; then
      changed=1
    fi
  done
  config="$(rooted /etc/subyard-android.json)"
  python3 - "$config" "$ANDROID_SDK_ROOT" "$PUBLIC_ROOT" "${EMULATOR_POOL_SIZE:-2}" \
    "$ANDROID_API" "${EMULATOR_DEVICE:-phone}" "${ANDROID_VARIANT:-google_apis}" \
    "${ANDROID_ABI:-x86_64}" "${EMULATOR_GPU:-host}" "$DEV_USER" "$JDK_HOME" <<'PYCONFIG' || changed=1
import json, pathlib, sys
path, sdk, public, size, api, device, variant, abi, gpu, user, java = sys.argv[1:]
try:
    actual = json.loads(pathlib.Path(path).read_text())
    expected = dict(sdk_root=sdk, state_root='/var/lib/subyard-android', public_root=public,
                    size=int(size), api=int(api), device=device, variant=variant, abi=abi,
                    gpu=gpu, dev_user=user, runtime_user='subyard-android', java_home=java, image_policy='latest-stable')
    if actual != expected:
        raise ValueError('configuration drift')
except (OSError, ValueError):
    raise SystemExit(1)
PYCONFIG
  # The configuration alone does not prove the pool runs with this size and has every slot's account.
  android_pool_size_matches "$(rooted /var/lib/subyard-android/pool.json)" "${EMULATOR_POOL_SIZE:-2}" || changed=1
  unit="$(rooted /etc/systemd/system/subyard-android-pool.service)"
  [ -f "$unit" ] && grep -Fxq 'ExecStart=/usr/bin/python3 /usr/local/lib/subyard-android/pool.py serve' "$unit" \
    && grep -Fxq 'KillMode=control-group' "$unit" && grep -Fxq 'TimeoutStopSec=120' "$unit" \
    && grep -Fxq 'MemoryAccounting=yes' "$unit" && grep -Fxq 'MemoryMax=2G' "$unit" \
    && grep -Fxq 'MemorySwapMax=2G' "$unit" && grep -Fxq 'Slice=system.slice' "$unit" || changed=1
  systemctl is-enabled --quiet subyard-android-pool.service >/dev/null 2>&1 || changed=1
  systemctl is-active --quiet subyard-android-pool.service >/dev/null 2>&1 || changed=1
  [ -S "$public_root/control.sock" ] || changed=1
  shopt -s nullglob
  for lp in "$(rooted /srv/workspaces)"/*/src/local.properties; do
    d="$(sed -n 's/^[[:space:]]*sdk\.dir[[:space:]]*=[[:space:]]*//p' "$lp" | tail -n1)"
    d="${d%$'\r'}"
    case "$d" in ""|"$ANDROID_SDK_ROOT") continue ;; esac
    android_reconcile_sdk_alias check "$ANDROID_SDK_ROOT" "$d" "$root_prefix" || changed=1
  done
  shopt -u nullglob
  [ "$changed" -eq 0 ] && exit 0
  exit 10
fi


export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq curl unzip util-linux python3 socat systemd cage xwayland slirp4netns iproute2 \
  libgl1-mesa-dri libegl-mesa0 libgbm1 libglx-mesa0 "${emulator_libraries[@]}"
# Headless HW GLES for -gpu host: Mesa + a tiny wlroots compositor (cage) + Xwayland. The emulator's
# GLES uses GLX (needs an X display); the passed-through render node only does HW GL via EGL → the
# launcher bridges with a headless wlroots compositor on the render node → Xwayland → HW GLX.

# Refuse only the profile's known pre-pool runtime. User AVD/data remains untouched.
# shellcheck source=resources/emulator/process-identity.sh
. "$PROFILE_DIR/resources/emulator/process-identity.sh"
if pgrep -u "$DEV_USER" -f -- "$EMU_PROCESS_PATTERN" >/dev/null 2>&1; then
  printf 'android provision: legacy Android emulator is active; stop it explicitly before activating the pool\n' >&2
  exit 1
fi

# Exclusive SDK maintenance waits for all emulator read leases to finish.
android_lock_sdk "$PROFILE_DIR/client.py" "$PUBLIC_ROOT"
export SUBYARD_ANDROID_SDK_LOCKED=1

# Selected archives converge under the same exclusive lock used by image/read leases.
# A receipt alone is insufficient: the helper verifies installed revision and payload bytes.
if [ -e "$ANDROID_SDK_ROOT" ] && { [ -L "$ANDROID_SDK_ROOT" ] || [ ! -d "$ANDROID_SDK_ROOT" ]; }; then
  printf 'android provision: SDK root is not a managed directory\n' >&2; exit 1
fi
install -d -o root -g root "$ANDROID_SDK_ROOT"
install -d -o "$DEV_USER" -g "$DEV_USER" "$GRADLE_USER_HOME"
export JAVA_HOME="$JDK_HOME" PATH="$JDK_HOME/bin:$PATH"
export ANDROID_HOME="$ANDROID_SDK_ROOT" ANDROID_SDK_ROOT
started=$SECONDS
tmp="$(mktemp -d)"
trap 'rm -rf -- "$tmp"' EXIT
while IFS=$'\t' read -r component url digest; do
  if python3 "$PROFILE_DIR/toolchain.py" component-check "$TOOLCHAIN_MANIFEST" "$component"; then
    printf 'android provision: component=%s state=reused\n' "$component" >&2
    continue
  fi
  android_download "$url" "$tmp/archive" "$component" "$digest"
  python3 "$PROFILE_DIR/toolchain.py" install "$TOOLCHAIN_MANIFEST" "$component" "$tmp/archive"
  rm -f -- "$tmp/archive"
done <<< "$toolchain_plan"
# The browser viewer pushes this pinned scrcpy-server to leased devices.
IFS=$'\t' read -r viewer_url viewer_digest <<< "$(python3 "$PROFILE_DIR/toolchain.py" viewer-server "$TOOLCHAIN_MANIFEST")"
viewer_server=/usr/local/lib/subyard-android/scrcpy-server
# Redirect stderr first: the shell itself reports a missing input file.
if [ "$(sha256sum 2>/dev/null < "$viewer_server" | cut -d' ' -f1)" != "$viewer_digest" ] || [ -L "$viewer_server" ]; then
  android_download "$viewer_url" "$tmp/scrcpy-server" viewer-server "$viewer_digest"
  install -D -m 0644 -o root -g root "$tmp/scrcpy-server" "$viewer_server"
fi
# AGP sees archive-installed components on a read-only SDK only through package.xml; write the
# SDK manager's metadata for the verified archives (and earlier profile defaults still on disk).
python3 "$PROFILE_DIR/toolchain.py" metadata "$TOOLCHAIN_MANIFEST"
# Google SDK licenses are accepted automatically and offline from the vendored metadata; the
# helper logs the accepted packages and keeps existing hashes.
python3 "$PROFILE_DIR/toolchain.py" licenses "$TOOLCHAIN_MANIFEST"
printf 'android provision: toolchain elapsed_seconds=%s installed_bytes=%s\n' \
  "$((SECONDS - started))" "$(du -sb "$ANDROID_SDK_ROOT" "$JDK_HOME" | awk '{total += $1} END {print total}')" >&2
rm -rf -- "$tmp"
trap - EXIT

# 5. sdkmanager runs as root; leases download system images into private state instead.
chown -R root:root "$ANDROID_SDK_ROOT" "$JDK_HOME"
# Normalize existing SDK/JDK permissions without changing the public Unix socket's mode.
find "$ANDROID_SDK_ROOT" "$JDK_HOME" -type d -exec chmod a+rx,go-w {} +
find "$ANDROID_SDK_ROOT" "$JDK_HOME" -type f -exec chmod a+rX,go-w {} +
android_gradle_retention_script "$GRADLE_CACHE_RETENTION_DAYS" \
  | install -D -m 0644 /dev/stdin "$GRADLE_USER_HOME/$GRADLE_RETENTION_INIT"
chown -R "$DEV_USER:$DEV_USER" "$GRADLE_USER_HOME"

# 6. System-wide toolchain env for login shells / Gradle.
cat > /etc/profile.d/subyard-android.sh <<EOF
export JAVA_HOME="$JDK_HOME"
export ANDROID_HOME="$ANDROID_SDK_ROOT"
export ANDROID_SDK_ROOT="$ANDROID_SDK_ROOT"
export GRADLE_USER_HOME="$GRADLE_USER_HOME"
export PATH="$PUBLIC_ROOT/bin:$JDK_HOME/bin:$ANDROID_SDK_ROOT/platform-tools:$ANDROID_SDK_ROOT/cmdline-tools/latest/bin:\$PATH"
export PATH
EOF
chmod 0644 /etc/profile.d/subyard-android.sh

# 7. sdk.dir reconciliation. AGP precedence is sdk.dir > ANDROID_HOME and a missing sdk.dir is fatal;
#    a bind-mounted project's local.properties (host-only) pins a host path absent here → symlink that
#    host path to the in-yard SDK (discovered per project; never edit the shared file).
shopt -s nullglob
for lp in /srv/workspaces/*/src/local.properties; do
  d="$(sed -n 's/^[[:space:]]*sdk\.dir[[:space:]]*=[[:space:]]*//p' "$lp" | tail -n1)"; d="${d%$'\r'}"
  case "$d" in ""|"$ANDROID_SDK_ROOT") continue ;; esac
  android_reconcile_sdk_alias apply "$ANDROID_SDK_ROOT" "$d"
done
shopt -u nullglob

# L2 uses a local base image. Docker is already a yard prerequisite; do not add a core branch.
docker info >/dev/null
dev_uid="$(id -u "$DEV_USER")"
dev_gid="$(id -g "$DEV_USER")"
if [ "$(docker image inspect -f '{{.Config.User}}' subyard-android-env:1 2>/dev/null || :)" != "$dev_uid:$dev_gid" ]; then
  docker build --build-arg DEV_UID="$dev_uid" --build-arg DEV_GID="$dev_gid" -t subyard-android-env:1 - <<'EOF'
FROM ubuntu:24.04
ARG DEV_UID
ARG DEV_GID
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends python3 openjdk-17-jdk libgl1 libegl1 libgbm1 && rm -rf /var/lib/apt/lists/*
RUN mkdir -p /home/dev && chown "$DEV_UID:$DEV_GID" /home/dev
ENV HOME=/home/dev
USER ${DEV_UID}:${DEV_GID}
EOF
fi
bash "$PROFILE_DIR/pool-install.sh"

skill_delivery apply

echo "android provision OK: jdk=$("$JDK_HOME/bin/java" -version 2>&1 | sed -n '1p') sdk=$ANDROID_SDK_ROOT api=$ANDROID_API"
