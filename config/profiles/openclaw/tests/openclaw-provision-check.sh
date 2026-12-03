#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../../" && pwd)"
HOOK="$ROOT/config/profiles/openclaw/provision.sh"
tmp="$(mktemp -d "${TMPDIR:-/tmp}/subyard-openclaw-provision.XXXXXX")"
trap 'rm -rf -- "$tmp"' EXIT
test_root="$tmp/root"
dev_home="$tmp/home"

# Exercise the production extraction command against a disposable prefix. Archive
# directory ownership is foreign; host-free coverage proves metadata preservation,
# while the owning VM lane verifies root extraction and the generic guest guard.
archive_root="$tmp/node-archive"
node_prefix="$tmp/node-prefix"
mkdir -p "$archive_root" "$node_prefix"/{bin,lib,include,share}
chmod 0750 "$node_prefix"/{bin,lib,include,share}
for directory in bin lib include share; do
  printf 'retained %s\n' "$directory" > "$node_prefix/$directory/retained"
done
python3 - "$archive_root/node-fixture.tar.xz" <<'NODE_ARCHIVE'
import io, sys, tarfile
with tarfile.open(sys.argv[1], 'w:xz') as archive:
    for name in ('bin', 'lib', 'include', 'share', 'lib/node_modules'):
        member = tarfile.TarInfo('node-fixture/' + name)
        member.type = tarfile.DIRTYPE
        member.mode = 0o777
        member.uid, member.gid = 424242, 424243
        archive.addfile(member)
    member = tarfile.TarInfo('node-fixture/lib/node_modules/fixture.txt')
    member.uid, member.gid, member.mode = 424242, 424243, 0o644
    payload = b'installed fixture\n'
    member.size = len(payload)
    archive.addfile(member, io.BytesIO(payload))
NODE_ARCHIVE
# Exercise the actual download loop without running root-only provisioning.
node_download="$(awk '/^  for attempt in / { copy=1 } copy { print }
  copy && /^  done$/ { exit } END { if (!copy) exit 1 }' "$HOOK")"
(
  curl() {
    local output='' speed='' seconds='' resume=''
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --max-time|--retry|--retry-max-time) return 91 ;;
        --speed-limit) speed="$2"; shift 2 ;;
        --speed-time) seconds="$2"; shift 2 ;;
        --continue-at|-C) resume="$2"; shift 2 ;;
        -o|--output) output="$2"; shift 2 ;;
        *) shift ;;
      esac
    done
    [ "$speed:$seconds:$resume" = '1024:120:-' ] || return 92
    if [ ! -f "$output" ]; then
      head -c 8 "$archive_root/node-fixture.tar.xz" > "$output"
      return 28
    fi
    [ "$(stat -c %s "$output")" = 8 ] || return 93
    tail -c +9 "$archive_root/node-fixture.tar.xz" >> "$output"
  }
  sleep() { :; }
  export tmp="$archive_root" base=node-download NODE_VERSION=fixture na=x64
  eval "$node_download"
)
cmp "$archive_root/node-fixture.tar.xz" "$archive_root/node-download.tar.xz"
printf 'ok: Node artifact stalls then resumes without a total deadline\n'
node_extract="$(awk '/^  tar -xJf / && / -C \/usr\/local --strip-components=1/ {
  sub(/-C \/usr\/local/, "-C \"$target_prefix\""); print; found++
} END { if (found != 1) exit 1 }' "$HOOK")"
prefix_before="$(stat -c '%u:%g:%a:%i' "$node_prefix"/{bin,lib,include,share})"
for extraction in first repeat; do
  tmp="$archive_root" base=node-fixture target_prefix="$node_prefix" bash -c "$node_extract"
  prefix_after="$(stat -c '%u:%g:%a:%i' "$node_prefix"/{bin,lib,include,share})"
  [ "$prefix_before" = "$prefix_after" ] \
    || { printf 'FAIL: %s Node extraction changed existing prefix metadata\n' "$extraction" >&2; exit 1; }
  for directory in bin lib include share; do
    printf 'retained %s\n' "$directory" | cmp -s - "$node_prefix/$directory/retained" \
      || { printf 'FAIL: Node extraction changed retained content\n' >&2; exit 1; }
  done
  printf 'installed fixture\n' | cmp -s - "$node_prefix/lib/node_modules/fixture.txt" \
    || { printf 'FAIL: Node extraction did not install its payload\n' >&2; exit 1; }
done
printf 'ok: Node extraction preserves existing prefix metadata and contents (first/repeat; root ownership requires VM)\n'

# Exercise the venv bootstrap with a fresh prefix and a fake apt transaction.
venv_bootstrap="$(awk '/^# 3\. Python dev venv/ { copy=1 } /^# 4\./ { exit } copy { print }' "$HOOK")"
(
  apt-get() { printf 'apt %s\n' "$*"; }
  python3() {
    printf 'python %s\n' "$*"
    mkdir -p "$3/bin"
    printf '#!/bin/sh\nprintf "venv %%s\\n" "$*"\n' > "$3/bin/python"
    chmod 0755 "$3/bin/python"
  }
  venv_prefix='"$test_root"/opt/venv'
  eval "${venv_bootstrap//\/opt\/venv/$venv_prefix}"
) > "$tmp/venv-bootstrap"
cat <<EOF | cmp - "$tmp/venv-bootstrap"
apt update -qq
apt install -y -qq --no-remove python3-venv
python -m venv $test_root/opt/venv
venv -m pip --no-cache-dir install -q --upgrade pip setuptools wheel
EOF

optional_packages="$(awk '/^# 5\. OPTIONAL_FEATURES/ { copy=1 } /^# 6\./ { exit } copy { print }' "$HOOK")"
(
  apt-get() { printf '%s\n' "$*"; }
  loginctl() { :; }
  runuser() { :; }
  export DEV_USER
  DEV_USER="$(id -un)"
  export OPTIONAL_FEATURES=
  [ -z "$(eval "$optional_packages")" ]
  export OPTIONAL_FEATURES=sandbox_tests
  expected='install -y -qq --no-remove docker-ce-rootless-extras fuse-overlayfs slirp4netns bubblewrap dbus-user-session uidmap'
  [ "$(eval "$optional_packages")" = "$expected" ]
)

mkdir -p "$test_root/usr/local/bin" "$test_root/opt/venv/bin" \
  "$test_root/srv/cache/pnpm" "$test_root/srv/cache/pip" "$test_root/srv/cache/npm" "$test_root/srv/cache/playwright" \
  "$test_root/etc/profile.d" "$test_root/etc/subyard" "$dev_home/.config/pip"

cat > "$test_root/usr/local/bin/node" <<'NODE'
#!/usr/bin/env bash
printf 'v24.15.0\n'
NODE
cat > "$test_root/usr/local/bin/corepack" <<'COREPACK'
#!/usr/bin/env bash
case "${1:-}" in
  --version) printf '0.31.0\n' ;;
  pnpm@11.2.2) printf '11.2.2\n' ;;
  *) printf 'FAIL: unpinned or unexpected package manager\n' >&2; exit 1 ;;
esac
COREPACK
# shellcheck disable=SC1090
. <(awk '/^render_browser_policy\(\) \{/ { render=1 } render { print } render && /^\}$/ { exit }' "$HOOK")
# Use the actual renderer without running the root-only provision entry point.
awk '/^render_pnpm_wrapper\(\) \{/ { render=1 } render { print } render && /^\}$/ { exit }' \
  "$HOOK" > "$tmp/render.sh"
# shellcheck disable=SC1091
. "$tmp/render.sh"
CACHE_PNPM_STORE=/srv/cache/pnpm PNPM_VERSION=11.2.2 \
  render_pnpm_wrapper > "$test_root/usr/local/bin/pnpm"
cp "$ROOT/config/profiles/openclaw/cache/sy-cache.sh" "$test_root/usr/local/bin/sy-cache"
: > "$test_root/srv/cache/.sy-cache.lock"
chmod 0644 "$test_root/srv/cache/.sy-cache.lock"
for entry in npm npx; do
  # shellcheck disable=SC1090
  . <(awk '/^render_npm_wrapper\(\) \{/ { render=1 } render { print } render && /^\}$/ { exit }' "$HOOK")
  render_npm_wrapper "/usr/local/lib/node_modules/npm/bin/$entry-cli.js" > "$test_root/usr/local/bin/$entry"
done
site_dir="$test_root/opt/venv/lib/python/site-packages"
mkdir -p "$site_dir"
cp "$ROOT/config/profiles/openclaw/cache/subyard_cache.py" "$site_dir/"
printf 'import subyard_cache\n' > "$site_dir/subyard_cache.pth"
printf '%s\n' /srv/cache/pip > "$site_dir/subyard_cache_root"
cat > "$test_root/opt/venv/bin/python" <<PYTHON
#!/usr/bin/env bash
printf '%s\\n' '$site_dir'
PYTHON
cat > "$test_root/opt/venv/bin/pip" <<'PIP'
#!/usr/bin/env bash
exit 0
PIP
chmod +x "$test_root/usr/local/bin/"* "$test_root/opt/venv/bin/"*

cat > "$dev_home/.npmrc" <<'NPMRC'
# >>> subyard-openclaw >>>
cache=/srv/cache/npm
# <<< subyard-openclaw <<<
NPMRC
cat > "$dev_home/.config/pip/pip.conf" <<'PIPCONF'
# GENERATED by Subyard openclaw provision.sh — shared pip cache.
[global]
cache-dir = /srv/cache/pip
PIPCONF
printf 'export SUBYARD_OPENCLAW_DOCS=/etc/subyard/openclaw-l1.md\n' \
  > "$test_root/etc/profile.d/subyard-openclaw.sh"
cat > "$test_root/etc/environment" <<'ENVIRONMENT'
# >>> subyard-openclaw >>>
SUBYARD_OPENCLAW_DOCS=/etc/subyard/openclaw-l1.md
# <<< subyard-openclaw <<<
ENVIRONMENT
cp "$ROOT/config/profiles/openclaw/openclaw-l1.md" "$test_root/etc/subyard/openclaw-l1.md"

# Isolate readiness from tools and packages on the host running the test.
mkdir "$tmp/check-bin"
for tool in bash cat cmp cut dirname getent grep id stat; do
  ln -s "$(command -v "$tool")" "$tmp/check-bin/$tool"
done
cat > "$tmp/check-bin/dpkg-query" <<'DPKG'
#!/bin/bash
[ "$#" -eq 3 ] && [ "$1" = -W ] && [ "$2" = '-f=${db:Status-Status}' ] || exit 99
case "$3" in
  python3-venv|docker-ce-rootless-extras) ;;
  *) exit 99 ;;
esac
[ "$3" != "${MISSING_OPENCLAW_PACKAGE:-}" ] || exit 1
printf installed
DPKG
cat > "$tmp/check-bin/python3" <<'PYTHON'
#!/bin/bash
[ "$*" = '-m ensurepip --version' ] || exit 99
[ "${MISSING_OPENCLAW_ENSUREPIP:-0}" = 0 ]
PYTHON
chmod 0755 "$tmp/check-bin/"{dpkg-query,python3}

common_env=(
  PATH="$test_root/usr/local/bin:$tmp/check-bin"
  OPENCLAW_TEST_ROOT="$test_root"
  OPENCLAW_DEV_HOME="$dev_home"
  OPENCLAW_TEST_ALLOW_NON_ROOT=1
  DEV_USER="$(id -un)"
  PIP_CACHE_DIR=/srv/cache/pip
  npm_config_cache=/srv/cache/npm
  npm_config_store_dir=/srv/cache/pnpm
  OPTIONAL_FEATURES=
)

before="$(find "$tmp" -type f -exec sha256sum {} + | sort | sha256sum)"
env "${common_env[@]}" bash "$HOOK" --check >/dev/null
after="$(find "$tmp" -type f -exec sha256sum {} + | sort | sha256sum)"
[ "$before" = "$after" ] || { printf 'FAIL: OpenClaw check mutated state\n' >&2; exit 1; }

expect_dependency_drift() {
  local status=0
  env "${common_env[@]}" "$@" bash "$HOOK" --check >/dev/null || status=$?
  [ "$status" -eq 10 ] || { printf 'FAIL: %s readiness status=%s, want 10\n' "$*" "$status" >&2; exit 1; }
}

# Keep /opt/venv intact so these checks isolate the ability to build another venv.
expect_dependency_drift MISSING_OPENCLAW_PACKAGE=python3-venv
expect_dependency_drift MISSING_OPENCLAW_ENSUREPIP=1

sandbox_tools=(dockerd-rootless-setuptool.sh fuse-overlayfs slirp4netns bwrap newuidmap newgidmap)
expect_dependency_drift OPTIONAL_FEATURES=sandbox_tests
for tool in "${sandbox_tools[@]}"; do
  printf '#!/bin/sh\nexit 0\n' > "$tmp/check-bin/$tool"
  chmod 0755 "$tmp/check-bin/$tool"
done
env "${common_env[@]}" OPTIONAL_FEATURES=sandbox_tests bash "$HOOK" --check >/dev/null
env "${common_env[@]}" MISSING_OPENCLAW_PACKAGE=docker-ce-rootless-extras bash "$HOOK" --check >/dev/null
expect_dependency_drift OPTIONAL_FEATURES=sandbox_tests MISSING_OPENCLAW_PACKAGE=docker-ce-rootless-extras
for tool in "${sandbox_tools[@]}"; do
  mv "$tmp/check-bin/$tool" "$tmp/saved-tool"
  env "${common_env[@]}" bash "$HOOK" --check >/dev/null
  expect_dependency_drift OPTIONAL_FEATURES=sandbox_tests "MISSING_SANDBOX_TOOL=$tool"
  mv "$tmp/saved-tool" "$tmp/check-bin/$tool"
done

# Captured non-default roots must converge with both the hook default and pip.conf.
custom_pip="$tmp/custom pip cache"
printf '%s\n' "$custom_pip" > "$site_dir/subyard_cache_root"
printf '[global]\ncache-dir = %s\n' "$custom_pip" > "$dev_home/.config/pip/pip.conf"
env "${common_env[@]}" PIP_CACHE_DIR="$custom_pip" bash "$HOOK" --check >/dev/null
printf '%s\n' /srv/cache/pip > "$site_dir/subyard_cache_root"
set +e
env "${common_env[@]}" PIP_CACHE_DIR="$custom_pip" bash "$HOOK" --check >/dev/null
status=$?
set -e
[ "$status" -eq 10 ] || { printf 'FAIL: stale pip hook root status=%s, want 10\n' "$status" >&2; exit 1; }
printf '[global]\ncache-dir = /srv/cache/pip\n' > "$dev_home/.config/pip/pip.conf"

printf '\nStale onboarding instructions.\n' >> "$test_root/etc/subyard/openclaw-l1.md"
set +e
env "${common_env[@]}" bash "$HOOK" --check >/dev/null
status=$?
set -e
[ "$status" -eq 10 ] || { printf 'FAIL: stale OpenClaw docs status=%s, want 10\n' "$status" >&2; exit 1; }
cp "$ROOT/config/profiles/openclaw/openclaw-l1.md" "$test_root/etc/subyard/openclaw-l1.md"

cp "$test_root/usr/local/bin/pnpm" "$tmp/current-pnpm"
sed -i 's/corepack "pnpm@$pnpm_version"/corepack pnpm/' "$test_root/usr/local/bin/pnpm"
set +e
env "${common_env[@]}" bash "$HOOK" --check >/dev/null
status=$?
set -e
[ "$status" -eq 10 ] || { printf 'FAIL: unpinned pnpm status=%s, want 10\n' "$status" >&2; exit 1; }
cp "$tmp/current-pnpm" "$test_root/usr/local/bin/pnpm"

sed -i 's/v24\.15\.0/v0.0.0/' "$test_root/usr/local/bin/node"
set +e
env "${common_env[@]}" bash "$HOOK" --check >/dev/null
status=$?
set -e
[ "$status" -eq 10 ] || { printf 'FAIL: OpenClaw drift status=%s, want 10\n' "$status" >&2; exit 1; }

sed -i 's/v0\.0\.0/v24.15.0/' "$test_root/usr/local/bin/node"
env "${common_env[@]}" bash "$HOOK" --check >/dev/null
cp "$test_root/usr/local/bin/sy-cache" "$tmp/cache-current"
printf '\n# stale helper\n' >> "$test_root/usr/local/bin/sy-cache"
set +e
env "${common_env[@]}" bash "$HOOK" --check >/dev/null
status=$?
set -e
[ "$status" -eq 10 ] || { printf 'FAIL: stale cache helper status=%s\n' "$status" >&2; exit 1; }
cp "$tmp/cache-current" "$test_root/usr/local/bin/sy-cache"

printf 'ok: OpenClaw provision check\n'
