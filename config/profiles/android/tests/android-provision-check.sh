#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../../" && pwd)"
HOOK="$ROOT/config/profiles/android/provision.sh"
tmp="$(mktemp -d "${TMPDIR:-/tmp}/a.XXXXXX")"
trap 'rm -rf -- "$tmp"' EXIT
test_root="$tmp/root"
fake_bin="$tmp/bin"
mkdir -p "$fake_bin" "$test_root/srv/cache/gradle" \
  "$test_root/srv/cache/android-sdk/.subyard/bin" "$test_root/etc/profile.d" \
  "$test_root/etc/systemd/system" "$test_root/usr/local/lib/subyard-android" \
  "$test_root/var/lib/subyard-android"

# Exercise the same lock as apply, using separate file descriptions on a disposable inode. These
# status answers have no maintenance field, like a pool installed before provisioning announced itself.
# shellcheck source=config/profiles/android/provision-helpers.sh
. "$ROOT/config/profiles/android/provision-helpers.sh"
install() { mkdir -p -- "${!#}"; } # Ownership needs root.
exec 7>"$tmp/sdk.lock"
flock -s 7
expect_sdk_busy() {
  local output record status=0
  output="$(android_lock_sdk "$1" "$tmp" 0 "$tmp" 2>&1)" || status=$?
  record="${output##*$'\n'}"
  if [ "$status" -ne 78 ] || [[ "$record" != 'subyard-adapter-refusal-v1 Android SDK is in use after '* ||
    "$record" != *"$2"*'Nothing in the pool was changed'*'android-broker release --lease-file'* ||
    "$record" != *'emu revoke --slot ID'*'android-broker sdk install'*'cache prepare'* ]] ||
    ! LC_ALL=C grep -Exq '[ -~]{1,512}' <<< "${record#subyard-adapter-refusal-v1 }"; then
    printf 'FAIL: Android SDK lock returned status=%s, stderr=%s\n' "$status" "$output" >&2
    return 1
  fi
  printf '%s\n' "$output"
}

refusal="$(expect_sdk_busy "$ROOT/config/profiles/android/client.py" 'no slot is reported')"
[[ "$refusal" != *$'\n'* ]] || { printf 'FAIL: unavailable pool emitted diagnostics\n' >&2; exit 1; }
cat > "$tmp/status.py" <<'PYSTATUS'
import json
import sys

assert sys.argv[1:] == ["status"]
owner = dict(yard="demo", project="app", purpose="UI test", run="unused")
print(json.dumps(dict(slots=[
    dict(slot_id="001", state="held", owner=owner),
    dict(slot_id="002", state="available"),
    dict(slot_id="003", state="draining", owner=owner),
])))
PYSTATUS
attributed="$(expect_sdk_busy "$tmp/status.py" '001(held) app, 003(draining) app')"
grep -Fxq 'android provision: SDK slot="001" yard="demo" project="app" purpose="UI test" state="held"' <<< "$attributed"
grep -Fxq 'android provision: SDK slot="003" yard="demo" project="app" purpose="UI test" state="draining"' <<< "$attributed"
[[ "$attributed" != *'002'* && "$attributed" != *unused* ]]
flock -u 7
android_lock_sdk "$tmp/status.py" "$tmp" 0 "$tmp"
exec 7>&- 8>&- 9>&-
unset -f install

# One explicit fixture selection drives preparation and the real shell/CLI check.
fixture_versions="$(python3 -c 'import json,sys; m=json.load(open(sys.argv[1])); print(m["android_api"]+"\t"+m["jdk"]["major"]+"\t"+m["build_tools"])' "$ROOT/config/profiles/android/toolchain.json")"
IFS=$'\t' read -r fixture_api fixture_jdk fixture_build <<< "$fixture_versions"
common_env=(
  PATH="$fake_bin:$PATH"
  TMPDIR=/tmp
  ANDROID_TEST_ROOT="$test_root"
  DEV_USER="$(id -un)"
  ANDROID_API="$fixture_api"
  JDK_VERSION="$fixture_jdk"
  BUILD_TOOLS_VERSION="$fixture_build"
  ANDROID_SDK_ROOT=/srv/cache/android-sdk
  ANDROID_PUBLIC_ROOT=/srv/cache/android-sdk/.subyard
  GRADLE_USER_HOME=/srv/cache/gradle
  YARD_GRADLE_USER_HOME=/srv/cache/gradle
)

# Populate the same selected identities used by production check, without downloads.
env "${common_env[@]}" python3 -B - "$ROOT/config/profiles/android" "$test_root" <<'PYTOOLCHAIN'
import importlib.util, os, pathlib, sys
profile, root = map(pathlib.Path, sys.argv[1:])
spec = importlib.util.spec_from_file_location('fixture', profile / 'tests/toolchain-fixture.py')
fixture = importlib.util.module_from_spec(spec)
spec.loader.exec_module(fixture)
entries = fixture.toolchain.selected(profile / 'toolchain.json', environment=os.environ, architecture='x86_64')
for name, entry in entries.items():
    fixture.fixture(pathlib.Path(str(root) + entry['destination']), name, entry)
PYTOOLCHAIN
# The SDK manager records accepted license hashes; the check requires one per default license.
install -d "$test_root/srv/cache/android-sdk/licenses"
printf '\n%s' "$(printf '%040d' 0 | tr 0 a)" > "$test_root/srv/cache/android-sdk/licenses/android-sdk-license"
cat > "$test_root/etc/profile.d/subyard-android.sh" <<ENV
export JAVA_HOME="/opt/jdk-$fixture_jdk"
export ANDROID_HOME="/srv/cache/android-sdk"
export ANDROID_SDK_ROOT="/srv/cache/android-sdk"
export GRADLE_USER_HOME="/srv/cache/gradle"
export PATH="/srv/cache/android-sdk/.subyard/bin:/opt/jdk-$fixture_jdk/bin:/srv/cache/android-sdk/platform-tools:/srv/cache/android-sdk/cmdline-tools/latest/bin:\$PATH"
ENV
printf '{"sdk_root":"/srv/cache/android-sdk","state_root":"/var/lib/subyard-android","public_root":"/srv/cache/android-sdk/.subyard","size":2,"api":%s,"device":"phone","variant":"google_apis","abi":"x86_64","gpu":"host","dev_user":"%s","runtime_user":"subyard-android","java_home":"/opt/jdk-%s","image_policy":"latest-stable"}\n' "$fixture_api" "$(id -un)" "$fixture_jdk" \
  > "$test_root/etc/subyard-android.json"
printf '{"schema":"subyard.android-pool.v1","slots":[{"slot_id":"001"},{"slot_id":"002"}]}\n' \
  > "$test_root/var/lib/subyard-android/pool.json"
cat > "$test_root/etc/systemd/system/subyard-android-pool.service" <<'UNIT'
ExecStart=/usr/bin/python3 /usr/local/lib/subyard-android/pool.py serve
KillMode=control-group
TimeoutStopSec=120
MemoryAccounting=yes
MemoryMax=2G
MemorySwapMax=2G
Slice=system.slice
UNIT
# The developer's other init scripts stay as they are.
gradle_home="$test_root/srv/cache/gradle"
mkdir "$gradle_home/init.d"
printf 'println "mine"\n' > "$gradle_home/init.d/mine.gradle"
DEV_USER="$(id -un)"
android_install_gradle_retention "$gradle_home" 3
for source in pool.py client.py web.py viewer.html runtime.sh toolchain.json toolchain-metadata.xml; do
  cp "$ROOT/config/profiles/android/$source" "$test_root/usr/local/lib/subyard-android/$source"
done
# The pinned viewer server is a download; this stand-in reports the pinned digest.
printf 'fixture scrcpy-server\n' > "$test_root/usr/local/lib/subyard-android/scrcpy-server"
viewer_digest="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["viewer_server"]["digest"])' \
  "$ROOT/config/profiles/android/toolchain.json")"
cat > "$fake_bin/sha256sum" <<SHA
#!/usr/bin/env bash
[ "\$#" = 0 ] || exec /usr/bin/sha256sum "\$@"
input="\$(cat)"
if [ "\$input" = 'fixture scrcpy-server' ]; then printf '%s  -\n' '$viewer_digest'; else printf '%s\n' "\$input" | /usr/bin/sha256sum; fi
SHA
chmod +x "$fake_bin/sha256sum"
printf '#!/usr/bin/env bash\nexit 0\n' > "$test_root/srv/cache/android-sdk/.subyard/bin/android-broker"
chmod +x "$test_root/srv/cache/android-sdk/.subyard/bin/android-broker"
# Use a relative address so the nested TMPDIR does not count toward the socket path limit.
/usr/bin/python3 - "$test_root" <<'PYSOCKET'
import os
import socket
import sys

os.chdir(sys.argv[1])
with socket.socket(socket.AF_UNIX) as server:
    server.bind("srv/cache/android-sdk/.subyard/control.sock")
PYSOCKET
for command in curl unzip flock setsid cage Xwayland socat systemctl slirp4netns ip; do
  printf '#!/usr/bin/env bash\nexit 0\n' > "$fake_bin/$command"
  chmod +x "$fake_bin/$command"
done
printf '#!/usr/bin/env bash\nprintf "%%s\\n" "%s:%s"\n' "$(id -u)" "$(id -g)" > "$fake_bin/docker"
chmod +x "$fake_bin/docker"
printf '#!/usr/bin/env bash\nexit 99\n' > "$fake_bin/apt-get"
chmod +x "$fake_bin/apt-get"
cat > "$fake_bin/dpkg-query" <<'EOF'
#!/usr/bin/env bash
[ "${@: -1}" != "${FAKE_ANDROID_MISSING_LIBRARY:-}" ] || exit 1
printf 'install ok installed\n'
EOF
chmod +x "$fake_bin/dpkg-query"

# Only this disposable fixture models an x86_64 toolchain on every CI architecture.
# The production helper has no architecture override; toolchain-test.py checks rejection.
cat > "$fake_bin/python3" <<'PYTHON'
#!/usr/bin/python3
import os
from pathlib import Path
import platform
import runpy
import sys
if len(sys.argv) > 1 and Path(sys.argv[1]).name == 'toolchain.py':
    platform.machine = lambda: 'x86_64'
    sys.argv = sys.argv[1:]
    runpy.run_path(sys.argv[0], run_name='__main__')
else:
    os.execv('/usr/bin/python3', ['/usr/bin/python3', *sys.argv[1:]])
PYTHON
chmod +x "$fake_bin/python3"


# Exercise the actual protected registration contract inside the disposable root.
mkdir -p "$test_root/usr/local/libexec/subyard" "$tmp/guest-home"
cat > "$test_root/usr/local/libexec/subyard/agent-skills" <<WRAPPER
import runpy,sys
sys.argv += ['--root', '$test_root']
runpy.run_path('$ROOT/config/skills/deliver.py',run_name='__main__')
WRAPPER
chmod 0755 "$test_root/usr/local/libexec/subyard/agent-skills"
cat > "$fake_bin/getent" <<GETENT
#!/usr/bin/env bash
[ "\$2" != "\${FAKE_ANDROID_MISSING_ACCOUNT:-}" ] || exit 2
printf '%s:x:%s:%s:fixture:%s:/bin/bash\n' '$(id -un)' '$(id -u)' '$(id -g)' '$tmp/guest-home'
GETENT
chmod 0755 "$fake_bin/getent"
env "${common_env[@]}" python3 "$ROOT/config/skills/deliver.py" apply --root "$test_root" --provider profile-android \
  --source "$ROOT/config/profiles/android/skills" --home "$tmp/guest-home" --uid "$(id -u)" --gid "$(id -g)"


expect_check() {
  local expected="$1" status=0
  shift
  env "${common_env[@]}" "$@" bash "$HOOK" --check >/dev/null 2>&1 || status=$?
  [ "$status" -eq "$expected" ] || {
    printf 'FAIL: Android check at line %s: status=%s, want %s\n' "${BASH_LINENO[0]}" "$status" "$expected" >&2; exit 1;
  }
}

before="$(find "$tmp" -type f -exec sha256sum {} + | sort | sha256sum)"
expect_check 0
after="$(find "$tmp" -type f -exec sha256sum {} + | sort | sha256sum)"
[ "$before" = "$after" ] || { printf 'FAIL: Android check mutated state\n' >&2; exit 1; }

# A missing, outdated, foreign or linked Gradle init script is drift, and installing it again converges.
gradle_init="$gradle_home/$ANDROID_GRADLE_RETENTION_INIT"
cp "$gradle_init" "$tmp/gradle-init"
expect_check 10 GRADLE_CACHE_RETENTION_DAYS=5
rm "$gradle_init"
expect_check 10
ln -s "$tmp/gradle-init" "$gradle_init"
expect_check 10
android_install_gradle_retention "$gradle_home" 5
expect_check 10
expect_check 0 GRADLE_CACHE_RETENTION_DAYS=5
android_install_gradle_retention "$gradle_home" 3
expect_check 0
cmp "$tmp/gradle-init" "$gradle_init"
[ "$(stat -c '%F %a' "$gradle_init")" = 'regular file 644' ]
[ "$(cat "$gradle_home/init.d/mine.gradle")" = 'println "mine"' ]
[ "$(find "$gradle_home/init.d" -type f | wc -l)" = 2 ] # no temporary file stays
# An unusable init.d is refused with one record.
mkdir "$tmp/linked-gradle"
ln -s missing "$tmp/linked-gradle/init.d"
status=0
refusal="$(android_install_gradle_retention "$tmp/linked-gradle" 3 2>&1)" || status=$?
if [ "$status" != 78 ] || [[ "$refusal" != 'subyard-adapter-refusal-v1 '*"$tmp/linked-gradle/init.d"* || "$refusal" = *$'\n'* ]]; then
  printf 'FAIL: unusable init.d returned status=%s, stderr=%s\n' "$status" "$refusal" >&2
  exit 1
fi

# Static content drift belongs to common config refresh, not SDK/pool provisioning.
printf '\nChanged guidance.\n' >> "$test_root/usr/local/share/subyard/skills/subyard-android/SKILL.md"
expect_check 0
receipt="$test_root/var/lib/subyard/agent-skills/profile-android.json"
mv "$receipt" "$tmp/registration"
expect_check 10
mv "$tmp/registration" "$receipt"
chmod 0644 "$receipt"
expect_check 10
chmod 0600 "$receipt"


# The renamed client is required; retired aliases must trigger upgrade cleanup.
client_bin="$test_root/srv/cache/android-sdk/.subyard/bin"
mv "$client_bin/android-broker" "$tmp/android-broker"
expect_check 10
mv "$tmp/android-broker" "$client_bin/android-broker"
for retired in yard yard-emu; do
  ln -s missing-client "$client_bin/$retired"
  expect_check 10
  rm "$client_bin/$retired"
done
expect_check 0

# The configured size must match the installed file, the running pool and the slot accounts.
expect_check 0 EMULATOR_POOL_SIZE=02
expect_check 10 EMULATOR_POOL_SIZE=3
pool_config="$test_root/etc/subyard-android.json"
cp "$pool_config" "$tmp/pool-config"
sed -i 's/"size":2/"size":3/' "$pool_config"
expect_check 10
expect_check 10 EMULATOR_POOL_SIZE=3 # edited file, pool not restarted
pool_state="$test_root/var/lib/subyard-android/pool.json"
cp "$pool_state" "$tmp/pool-state"
sed -i 's/{"slot_id":"002"}/&,{"slot_id":"003"}/' "$pool_state"
expect_check 0 EMULATOR_POOL_SIZE=3
expect_check 10 EMULATOR_POOL_SIZE=3 FAKE_ANDROID_MISSING_ACCOUNT=subyard-android-003
cp "$tmp/pool-config" "$pool_config"
expect_check 10 # the pool still runs more slots than the setting and the file
cp "$tmp/pool-state" "$pool_state"
expect_check 0

# Runtime dependencies must converge even when SDK binaries already exist.
for library in libpulse0 libnss3; do
  expect_check 10 FAKE_ANDROID_MISSING_LIBRARY="$library"
done

# SDK command discovery remains part of ordinary builds, independent of emulator leases.
profile_env="$test_root/etc/profile.d/subyard-android.sh"
cp "$profile_env" "$tmp/profile-env"
sed -i 's@:/srv/cache/android-sdk/cmdline-tools/latest/bin@@' "$profile_env"
expect_check 10
cp "$tmp/profile-env" "$profile_env"

# Every default package and the accepted SDK license are part of the converged toolchain.
license_file="$test_root/srv/cache/android-sdk/licenses/android-sdk-license"
mv "$license_file" "$tmp/license"
expect_check 10
printf 'unrecorded\n' > "$license_file"
expect_check 10
mv "$tmp/license" "$license_file"
minor_platform="$test_root/srv/cache/android-sdk/platforms/android-37.2"
mv "$minor_platform" "$tmp/minor-platform"
expect_check 10
mv "$tmp/minor-platform" "$minor_platform"
# Without package.xml AGP cannot see a component on the read-only SDK.
mv "$minor_platform/package.xml" "$tmp/package.xml"
expect_check 10
mv "$tmp/package.xml" "$minor_platform/package.xml"
# A broker-added package beside the defaults is not configuration drift.
install -d "$test_root/srv/cache/android-sdk/platforms/android-33"
expect_check 0

rm -f "$test_root/srv/cache/android-sdk/platform-tools/adb"
expect_check 10

# Exercise the owning download boundary with native curl against a local server.
# No provision/install commands or remote downloads run on the host.
env "${common_env[@]}" PATH=/usr/bin:/bin python3 - "$ROOT" <<'PYDOWNLOAD'
import hashlib
import http.server
import os
import pathlib
import socket
import ssl
import struct
import subprocess
import sys
import tempfile
import threading

checkout = pathlib.Path(sys.argv[1])
canary = 'android-download-private-canary'
payload = b'complete toolchain input with enough bytes for four partial responses\n'

class Handler(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_GET(self):
        self.server.calls += 1
        offset = int(self.headers.get('Range', 'bytes=0-')[6:-1])
        self.server.offsets.append(offset)
        self.send_response(206 if offset else 200)
        self.send_header('Content-Length', str(len(payload) - offset))
        if offset:
            self.send_header('Content-Range', f'bytes {offset}-{len(payload)-1}/{len(payload)}')
        self.end_headers()
        if self.server.scenario == 'transient' and self.server.calls >= 3:
            self.wfile.write(payload[offset:])
            return
        # A partial response followed by a reset must be resumed, not restarted.
        self.wfile.write(payload[offset:offset+8])
        self.wfile.flush()
        self.connection.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER, struct.pack('ii', 1, 0))
        self.close_connection = True

with tempfile.TemporaryDirectory(prefix='subyard-android-download-', dir='/tmp') as directory:
    root = pathlib.Path(directory)
    destination = root / 'download'
    key, certificate = root / 'key.pem', root / 'ca.pem'
    subprocess.run(['openssl', 'req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '2', '-subj', '/CN=127.0.0.1',
                    '-addext', 'subjectAltName=IP:127.0.0.1', '-keyout', key, '-out', certificate],
                   check=True, stderr=subprocess.DEVNULL)
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(certificate, key)
    # The pauses between attempts prove nothing here.
    sleep = root / 'sleep'
    sleep.write_text('#!/bin/sh\nexit 0\n')
    sleep.chmod(0o700)
    def download(url, stage):
        env = dict(os.environ, NO_PROXY='127.0.0.1', no_proxy='127.0.0.1', CURL_CA_BUNDLE=str(certificate),
                   PATH=f'{root}:{os.environ["PATH"]}')
        return subprocess.run(['bash', '-eu', '-c', '. "$5/scripts/lib/download.sh"; '
                               '. "$5/config/profiles/android/provision-helpers.sh"; android_download "$1" "$2" "$3" "$4"',
                               'android-download-test', url, str(destination), stage,
                               hashlib.sha1(payload).hexdigest(), str(checkout)],
                              env=env, capture_output=True, timeout=15)

    for scenario in ('transient', 'exhausted'):
        # A completed prior scenario must not become this scenario's resume input.
        destination = root / f'download-{scenario}'
        stage = 'jdk' if scenario == 'transient' else 'cmdline-tools'
        with http.server.HTTPServer(('127.0.0.1', 0), Handler) as server:
            server.scenario, server.calls = scenario, 0
            server.offsets = []
            server.socket = context.wrap_socket(server.socket, server_side=True)
            thread = threading.Thread(target=server.serve_forever, daemon=True)
            thread.start()
            try:
                result = download(f'https://127.0.0.1:{server.server_port}/archive?{canary}', stage)
            finally:
                server.shutdown()
                thread.join()
            assert canary.encode() not in result.stdout + result.stderr
            assert result.stdout == b''
            assert server.offsets == [8 * index for index in range(server.calls)]
            if scenario == 'transient':
                assert result.returncode == 0 and server.calls == 3
                assert destination.read_bytes() == payload  # Resumed ranges reconstruct the original payload.
            else:
                assert result.returncode != 0 and server.calls == 5
                assert not destination.exists()
print('ok: bounded Android downloads recover or fail without publishing partial inputs')
PYDOWNLOAD

# The declaration keeps the pre-existing migration target visible to the generic runner.
env "${common_env[@]}" python3 - "$ROOT/config/profiles/android" "$tmp" <<'PYLEGACY'
import pathlib, subprocess, sys
profile, fixture = map(pathlib.Path, sys.argv[1:])
paths = (profile / 'provision-tmp-paths').read_text().splitlines()
assert paths == ['/tmp/subyard-android']
legacy = fixture / "legacy ' root"
legacy.mkdir()
unrelated = legacy / 'operator-avd'
unrelated.write_bytes(b'untouched')
def refresh(root):
    script = '''before=$(pwd; set +o; trap -p)
. "$1"
[ "$before" = "$(pwd; set +o; trap -p)" ]
android_refresh_legacy_helpers "$2" "$3"
'''
    subprocess.run(['bash', '-euc', script,
                    'android-legacy-test', str(profile/'provision-helpers.sh'), str(root), str(profile)],
                   check=True)
refresh(legacy)
assert unrelated.read_bytes() == b'untouched'
missing = fixture/'missing-legacy'
refresh(missing)
assert not missing.exists()
target = fixture/'foreign-target'
target.mkdir()
linked = fixture/'linked-legacy'
linked.symlink_to(target, target_is_directory=True)
refresh(linked)
assert linked.is_symlink() and not list(target.iterdir())
for name in ('emulator-run.sh', 'emulator-control.sh'):
    assert (legacy / name).read_bytes() == (profile / name).read_bytes()
    assert (legacy / name).stat().st_mode & 0o777 == 0o755
PYLEGACY

# Execute the real SDK alias boundary; no full installer or privileged mounts.
python3 -B - "$ROOT/config/profiles/android" "$tmp" <<'PYSDKTEST'
import pathlib, subprocess, sys
profile, fixture = map(pathlib.Path, sys.argv[1:])
root = fixture / 'alias-root'
(root / 'srv/workspaces/alpha/src').mkdir(parents=True)
(root / 'srv/cache/android-sdk').mkdir(parents=True)
(root / 'opt').mkdir()
(root / 'opt/project-link').symlink_to(root / 'srv/workspaces/alpha/src')
mountinfo = fixture / 'alias-mountinfo'
mountinfo.write_text('1 0 0:1 / / rw - ext4 root rw\n2 1 0:2 / /srv rw - ext4 srv rw\n3 1 0:3 / /mnt/host rw - ext4 host rw\n')
def reconcile(mode, alias):
    result = subprocess.run(['bash', '-euc', '. "$1"; shift; android_reconcile_sdk_alias "$@"',
                             'sdk-alias-fixture', str(profile/'provision-helpers.sh'), mode,
                             '/srv/cache/android-sdk', alias, str(root), str(mountinfo)], capture_output=True)
    return result.returncode
for alias in ('/srv/workspaces/alpha/src/sdk', '/opt/project-link/sdk',
              '/srv/workspaces/alpha/src/../sdk', 'relative/sdk', '/mnt/host/sdk'):
    assert reconcile('check', alias) == 0
    assert reconcile('apply', alias) == 0
    assert not (root / 'srv/workspaces/alpha/src/sdk').exists()
assert not (root/'mnt').exists()
wrong = root/'srv/workspaces/alpha/src/wrong'
wrong.symlink_to('/nonexistent-project-owned-target')
assert reconcile('apply','/srv/workspaces/alpha/src/wrong') == 0
assert wrong.readlink() == pathlib.Path('/nonexistent-project-owned-target')
assert reconcile('check','/home/host/Android/Sdk') == 10
assert reconcile('apply','/home/host/Android/Sdk') == 0
alias = root/'home/host/Android/Sdk'
assert alias.is_symlink() and alias.resolve() == root/'srv/cache/android-sdk'
assert reconcile('check','/home/host/Android/Sdk') == 0
before=alias.lstat()
assert reconcile('apply','/home/host/Android/Sdk') == 0 and alias.lstat() == before
alias.unlink();alias.symlink_to('/missing')
identity = (alias.lstat().st_dev, alias.lstat().st_ino, alias.lstat().st_mode)
for mode in ('check', 'apply'):
    assert reconcile(mode,'/home/host/Android/Sdk') == 0
    assert alias.readlink() == pathlib.Path('/missing')
    assert (alias.lstat().st_dev, alias.lstat().st_ino, alias.lstat().st_mode) == identity
# Untrusted sdk.dir=/bin must never replace an usrmerge or other rootfs link.
(root/'usr/bin').mkdir(parents=True)
(root/'bin').symlink_to('usr/bin')
identity = (root/'bin').lstat().st_ino
for mode in ('check', 'apply'):
    assert reconcile(mode, '/bin') == 0
    assert (root/'bin').readlink() == pathlib.Path('usr/bin')
    assert (root/'bin').lstat().st_ino == identity
alias.unlink();alias.mkdir();(alias/'user-data').write_text('keep')
assert reconcile('check','/home/host/Android/Sdk') == 0
assert reconcile('apply','/home/host/Android/Sdk') == 0 and (alias/'user-data').read_text() == 'keep'
mountinfo.write_text('invalid')
assert reconcile('apply','/home/other/Sdk') == 0 and not (root/'home/other').exists()
print('ok: SDK alias reconciliation preserves project entries, parent links and external mounts')
PYSDKTEST

printf 'ok: Android provision check\n'
