#!/usr/bin/env bash
# Converge the profile-owned pool only after active leases release their SDK read locks.
set -euo pipefail
PROFILE_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=config/profiles/android/provision-helpers.sh
. "$PROFILE_DIR/provision-helpers.sh"
selection="$(python3 "$PROFILE_DIR/toolchain.py" defaults "$PROFILE_DIR/toolchain.json")"
IFS=$'\t' read -r ANDROID_API jdk_major <<< "$selection"
SDK_ROOT="${ANDROID_SDK_ROOT:-/srv/cache/android-sdk}"
PUBLIC_ROOT="${ANDROID_PUBLIC_ROOT:-$SDK_ROOT/.subyard}"
STATE_ROOT="${ANDROID_STATE_ROOT:-/var/lib/subyard-android}"
DEV_USER="${DEV_USER:-dev}"
INSTALL_ROOT=/usr/local/lib/subyard-android
UNIT=/etc/systemd/system/subyard-android-pool.service
[ "${EMULATOR_SHARING:-shared}" = shared ] || { echo 'Android pool supports EMULATOR_SHARING=shared only' >&2; exit 1; }
if [ "${SUBYARD_ANDROID_SDK_LOCKED:-}" != 1 ]; then
  install -d -o root -g root -m 0700 /run/lock/subyard-android
  exec 9>/run/lock/subyard-android/sdk.lock
  flock -w 30 9 || { echo 'Android SDK is in use; retry after leases finish' >&2; exit 1; }
fi
# The manifest owns image revision selection policy as well as toolchain pins.
image_policy="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["image_policy"])' "$PROFILE_DIR/toolchain.json")"
[ "$image_policy" = latest-stable ] || { echo 'unsupported Android image policy' >&2; exit 1; }
stage="$(mktemp -d)"
trap 'rm -rf -- "$stage"' EXIT
python3 - "$stage/config.json" "$SDK_ROOT" "$STATE_ROOT" "$PUBLIC_ROOT" "${EMULATOR_POOL_SIZE:-2}" \
  "$ANDROID_API" "${EMULATOR_DEVICE:-phone}" "${ANDROID_VARIANT:-google_apis}" \
  "${ANDROID_ABI:-x86_64}" "${EMULATOR_GPU:-host}" "$DEV_USER" "${JAVA_HOME:-/opt/jdk-$jdk_major}" "$image_policy" <<'PY'
import json, pathlib, sys
output, sdk, state, public, size, api, device, variant, abi, gpu, user, java, image_policy = sys.argv[1:]
if not (1 <= int(size) <= 32 and int(api) in (34, 35, 36) and device in ('phone', 'tablet')
        and variant in ('google_apis', 'google_apis_playstore') and abi == 'x86_64' and gpu in ('host', 'software', 'software-gles')):
    raise SystemExit('invalid Android pool configuration')
for path in (sdk, state, public, java):
    if not pathlib.Path(path).is_absolute() or any(c.isspace() for c in path):
        raise SystemExit('Android paths must be absolute without whitespace')
pathlib.Path(output).write_text(json.dumps(dict(sdk_root=sdk, state_root=state, public_root=public,
    size=int(size), api=int(api), device=device, variant=variant, abi=abi, gpu=gpu,
    dev_user=user, runtime_user='subyard-android', java_home=java, image_policy=image_policy), separators=(',', ':')) + '\n')
PY
cat > "$stage/unit" <<'EOF'
[Unit]
Description=Subyard Android emulator pool
After=network-online.target

[Service]
Type=simple
User=root
Slice=system.slice
ExecStart=/usr/bin/python3 /usr/local/lib/subyard-android/pool.py serve
Restart=on-failure
KillMode=control-group
TimeoutStopSec=120
MemoryAccounting=yes
MemoryMax=2G
MemorySwapMax=2G

[Install]
WantedBy=multi-user.target
EOF
update=0
for source in pool.py client.py web.py viewer.html runtime.sh toolchain.json toolchain-metadata.xml; do
  cmp -s "$PROFILE_DIR/$source" "$INSTALL_ROOT/$source" || update=1
done
cmp -s "$stage/config.json" /etc/subyard-android.json || update=1
cmp -s "$stage/unit" "$UNIT" || update=1
# The staged number is canonical; the setting may carry a sign or leading zeros.
pool_size="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["size"])' "$stage/config.json")"
# A size edited in the installed file takes effect only when the owner restarts.
android_pool_size_matches "$STATE_ROOT/pool.json" "$pool_size" || update=1
if [ "$update" = 1 ]; then
  # Exclusive SDK lock prevents a concurrent acquire between this check and service replacement.
  # Refuse before the first change, so a repeat starts from the previous pool.
  service=stopped
  ! systemctl is-active --quiet subyard-android-pool.service || service=active
  android_require_idle_slots "$STATE_ROOT/pool.json" "$pool_size" "$service"
fi
for group in kvm render video; do
  getent group "$group" >/dev/null || groupadd --system "$group"
done
# Accounts of removed slots stay: they own no lease data and a later growth reuses them.
for ((slot=1; slot<=pool_size; slot++)); do
  printf -v runtime_user 'subyard-android-%03d' "$slot"
  if ! getent passwd "$runtime_user" >/dev/null; then
    useradd --system --user-group --home-dir /nonexistent --no-create-home --shell /usr/sbin/nologin "$runtime_user"
  fi
  usermod -a -G kvm,render,video "$runtime_user"
done
# Stop only once the accounts exist, so a failure to create one leaves the pool running.
if [ "$update" = 1 ] && [ "$service" = active ]; then
  systemctl stop subyard-android-pool.service
fi
install -d -o root -g root -m 0711 "$STATE_ROOT"
install -d -o root -g root -m 0700 "$STATE_ROOT/images"
install -d -o root -g root -m 0755 "$STATE_ROOT/runtimes" "$PUBLIC_ROOT" "$PUBLIC_ROOT/bin" "$INSTALL_ROOT"
for source in pool.py client.py web.py viewer.html runtime.sh toolchain.json toolchain-metadata.xml; do
  install -m 0644 -o root -g root "$PROFILE_DIR/$source" "$INSTALL_ROOT/$source"
done
chmod 0755 "$INSTALL_ROOT/runtime.sh"
install -m 0644 "$stage/config.json" /etc/subyard-android.json
install -m 0644 "$stage/unit" "$UNIT"
# -D supports repeated streamed installation with Rust coreutils as well as GNU.
install -D -m 0755 /dev/stdin "$PUBLIC_ROOT/bin/android-broker" <<'EOF'
#!/usr/bin/env bash
exec /usr/bin/python3 /usr/local/lib/subyard-android/client.py "$@"
EOF
# Remove only the retired clients in the profile-owned SDK directory.
rm -f -- "$PUBLIC_ROOT/bin/yard" "$PUBLIC_ROOT/bin/yard-emu"
# Retire the old staged entrypoints without touching any user AVD or unknown process.
android_refresh_legacy_helpers /tmp/subyard-android "$PROFILE_DIR"
systemctl daemon-reload
systemctl enable subyard-android-pool.service >/dev/null
systemctl start subyard-android-pool.service
for _ in {1..50}; do
  if [ -S "$PUBLIC_ROOT/control.sock" ] && \
      ANDROID_PUBLIC_ROOT="$PUBLIC_ROOT" timeout 2 python3 "$INSTALL_ROOT/client.py" status >/dev/null 2>&1; then
    exit 0
  fi
  sleep 0.1
done
echo 'Android pool did not become ready' >&2
exit 1
