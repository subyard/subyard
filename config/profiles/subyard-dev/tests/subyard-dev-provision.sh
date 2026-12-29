#!/usr/bin/env bash
# Subyard development profile checks with fake package and toolchain commands.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../../" && pwd)"
PROFILE="$ROOT/config/profiles/subyard-dev/profile.conf"
HOOK="$ROOT/config/profiles/subyard-dev/provision.sh"
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

[ -x "$HOOK" ] || fail "subyard-dev provision hook is not executable"
# shellcheck source=config/profiles/subyard-dev/profile.conf
. "$PROFILE"
[ "$PROFILE_NAME" = subyard-dev ] || fail "profile name drifted"
[ "$GOCACHE" = /srv/cache/go-build ] || fail "Go build cache drifted"
[ "$GOMODCACHE" = /srv/cache/go-mod ] || fail "Go module cache drifted"
for cache in /srv/cache/go-build /srv/cache/go-mod; do
  case " $CACHES " in
    *" $cache "*) ;;
    *) fail "persistent Go cache is not declared: $cache" ;;
  esac
done

tmp="$(mktemp -d "${TMPDIR:-/tmp}/subyard-dev-provision.XXXXXX")"
adapter_cwd="$tmp/adapter-cwd"
trap 'chmod 0700 "$adapter_cwd" 2>/dev/null || true; rm -rf "$tmp"' EXIT
mkdir -p "$tmp/fake-bin" "$tmp/home" "$adapter_cwd"

# Developer provisioning must not require or change a user manager.
export SUBYARD_DEV_MANAGER_LOG="$tmp/manager-invocations"
cat > "$tmp/fake-bin/loginctl" <<'SH'
#!/bin/sh
: > "${SUBYARD_DEV_MANAGER_LOG:?}"
exit 99
SH
chmod +x "$tmp/fake-bin/loginctl"

cat > "$tmp/fake-bin/systemctl" <<'SH'
#!/bin/sh
case "$*" in
  daemon-reload|'enable --now subyard-dev-gocache-trim.timer'|'is-enabled --quiet subyard-dev-gocache-trim.timer'|'is-active --quiet subyard-dev-gocache-trim.timer') exit 0 ;;
  'enable --now subyard-dev-cargo-trim.timer'|'is-enabled --quiet subyard-dev-cargo-trim.timer'|'is-active --quiet subyard-dev-cargo-trim.timer') exit 0 ;;
  'enable --now subyard-dev-run-roots-trim.timer'|'is-enabled --quiet subyard-dev-run-roots-trim.timer'|'is-active --quiet subyard-dev-run-roots-trim.timer') exit 0 ;;
  *) exit 99 ;;
esac
SH
cat > "$tmp/fake-bin/apt-get" <<'APT'
#!/usr/bin/env bash
printf '%s\n' "$*" >> "$SUBYARD_DEV_APT_LOG"
APT
cat > "$tmp/fake-bin/go" <<'GO'
#!/usr/bin/env bash
set -euo pipefail
[ "$(pwd -P)" = "$SUBYARD_DEV_EXPECT_CWD" ] || {
  printf 'go ran from %s, want %s\n' "$(pwd -P)" "$SUBYARD_DEV_EXPECT_CWD" >&2
  exit 91
}
[ "$GOENV" = "$HOME/.config/go/env" ] || exit 98
case "${1:-}" in
  env)
    if [ "${2:-}" = -w ]; then
      printf '%s\n' "${*:3}" >> "$SUBYARD_DEV_GO_LOG"
    else
      printf '%s\n' \
        "$SUBYARD_DEV_EXPECT_GOCACHE" "$SUBYARD_DEV_EXPECT_GOMODCACHE" auto
    fi
    ;;
  version) printf '%s\n' 'go version go1.24.0 linux/amd64' ;;
  *) exit 90 ;;
esac
GO
cat > "$tmp/fake-bin/shellcheck" <<'SHELLCHECK'
#!/usr/bin/env bash
printf '%s\n' 'ShellCheck - shell script analysis tool' 'version: 0.10.0'
SHELLCHECK
cat > "$tmp/fake-bin/rustup" <<'RUSTUP'
#!/usr/bin/env bash
set -euo pipefail
[ "$(pwd -P)" = "$SUBYARD_DEV_EXPECT_CWD" ] || exit 92
[ "$CARGO_HOME" = "$HOME/.cargo" ] && [ "$RUSTUP_HOME" = "$HOME/.rustup" ] || exit 93
case "$*" in
  --version) printf 'rustup fixture\n' ;;
  'toolchain install stable --profile minimal --component rustfmt --component clippy --target x86_64-unknown-linux-musl --target aarch64-unknown-linux-musl')
    [ "${SUBYARD_DEV_TEST_INSTALL_FAIL:-0}" != 1 ] || exit 70
    printf '%s\n' "$*" >> "$SUBYARD_DEV_RUSTUP_LOG" ;;
  'run stable cargo --version') printf 'cargo fixture\n' ;;
  'run stable rustc --version') printf 'rustc fixture\n' ;;
  'target list --installed --toolchain stable')
    printf 'x86_64-unknown-linux-musl\n'
    [ "${SUBYARD_DEV_TEST_MISSING_TARGET:-0}" = 1 ] || printf 'aarch64-unknown-linux-musl\n' ;;
  'component list --installed --toolchain stable') printf 'rustfmt-x86_64-unknown-linux-gnu\nclippy-x86_64-unknown-linux-gnu\n' ;;
  *) exit 94 ;;
esac
RUSTUP
for tool in jq rg readelf pipx; do
  printf '#!/bin/sh\nexit 0\n' > "$tmp/fake-bin/$tool"
done
printf '#!/bin/sh\necho v20.19.2\n' > "$tmp/fake-bin/node" # The distribution's Node.
cat > "$tmp/fake-bin/curl" <<'CURL'
#!/usr/bin/env bash
set -euo pipefail
speed='' seconds='' resume='' total=0 url=''
while [ "$#" -gt 0 ]; do
  case "$1" in
    --output) output="$2"; shift 2 ;;
    --speed-limit) speed="$2"; shift 2 ;;
    --speed-time) seconds="$2"; shift 2 ;;
    --continue-at) resume="$2"; shift 2 ;;
    --max-time) total=1; shift 2 ;;
    https://*) url="$1"; shift ;;
    *) shift ;;
  esac
done
case "$url" in https://nodejs.org/*) log="$SUBYARD_DEV_NODE_LOG" ;; *) log="$SUBYARD_DEV_CURL_LOG" ;; esac
printf '%s\n' download >> "$log"
case "$url" in *.sha256|*SHASUMS256.txt) ;; *) [ "$speed:$seconds:$resume:$total" = '1024:120:-:0' ] || exit 98 ;; esac
# Checksums come first, so they are those of the file that the next request returns.
store="$SUBYARD_DEV_STORE"
case "$url" in
  */SHASUMS256.txt)
    version="${url%/*}"; version="${version##*/}"
    case "$(uname -m)" in x86_64) name="node-$version-linux-x64" ;; *) name="node-$version-linux-arm64" ;; esac
    root="$(mktemp -d)"
    mkdir -p "$root/$name/bin" "$root/$name/include" "$root/$name/lib/node_modules/npm" "$root/$name/share"
    printf '#!/bin/sh\necho %s\n' "$version" > "$root/$name/bin/node"
    chmod 0755 "$root/$name/bin/node"
    tar -czf "$store/$name.tar.gz" -C "$root" "$name"; rm -rf -- "$root"
    (cd "$store" && sha256sum "$name.tar.gz") > "$output" ;;
  */rustup-init.sha256)
    cat > "$store/rustup-init" <<'INIT'
#!/usr/bin/env bash
set -euo pipefail
[ "$CARGO_HOME" = "$HOME/.cargo" ] && [ "$RUSTUP_HOME" = "$HOME/.rustup" ] || exit 95
[ "$(id -un)" = "$DEV_USER" ] || exit 96
[ "$*" = '-y --profile minimal --default-toolchain none' ] || exit 97
printf '%s\n' installed >> "$SUBYARD_DEV_INIT_LOG"
install -m 0755 "$SUBYARD_DEV_RUSTUP_FIXTURE" "$CARGO_HOME/bin/rustup"
printf 'export PATH="$HOME/.cargo/bin:$PATH"\n' > "$HOME/.profile"
INIT
    (cd "$store" && sha256sum rustup-init) > "$output" ;;
  *) cp -- "$store/${url##*/}" "$output" ;;
esac
[ "${SUBYARD_DEV_TEST_BAD_CHECKSUM:-0}" != 1 ] || case "$url" in
  *.sha256|*SHASUMS256.txt) sed -i 's/^[^ ]*/'"$(printf '%064d' 0)"'/' "$output" ;;
esac
CURL
chmod +x "$tmp"/fake-bin/*
install -d -m 0700 "$tmp/home/.cargo" "$tmp/home/.cargo/bin"
cp "$tmp/fake-bin/rustup" "$tmp/home/.cargo/bin/rustup"

export SUBYARD_DEV_APT_LOG="$tmp/apt.log"
export SUBYARD_DEV_GO_LOG="$tmp/go.log"
export SUBYARD_DEV_RUSTUP_LOG="$tmp/rustup.log"
export SUBYARD_DEV_CURL_LOG="$tmp/curl.log" SUBYARD_DEV_STORE="$tmp/store"
mkdir "$SUBYARD_DEV_STORE"
export SUBYARD_DEV_NODE_LOG="$tmp/node.log"
export SUBYARD_DEV_INIT_LOG="$tmp/init.log"
export SUBYARD_DEV_RUSTUP_FIXTURE="$tmp/fake-bin/rustup"
test_cache="$tmp/cache/go-build"
test_mod_cache="$tmp/cache/go-mod"
common_env=(
  PATH="$tmp/fake-bin:$PATH"
  CARGO_HOME="$tmp/forbidden-cargo-home"
  RUSTUP_HOME="$tmp/forbidden-rustup-home"
  SUBYARD_DEV_TEST_ALLOW_NON_ROOT=1
  DEV_USER="$(id -un)"
  DEV_GROUP="$(id -gn)"
  SUBYARD_DEV_HOME="$tmp/home"
  GOCACHE="$test_cache"
  GOMODCACHE="$test_mod_cache"
  SUBYARD_NPM_PUBLIC_CACHE="$tmp/cache/npm-public"
  SUBYARD_DEV_SYSTEM_ROOT="$tmp/system"
  SUBYARD_DEV_EXPECT_CWD="$tmp/home"
  SUBYARD_DEV_EXPECT_GOCACHE="$test_cache"
  SUBYARD_DEV_EXPECT_GOMODCACHE="$test_mod_cache"
)

run_hook() {
  chmod 0700 "$adapter_cwd"
  (
    cd "$adapter_cwd"
    chmod 000 .
    env "${common_env[@]}" bash "$HOOK" --rust >/dev/null
  )
  chmod 0700 "$adapter_cwd"
}

run_hook
[ -d "$test_cache" ] || fail "Go build cache was not created"
[ -d "$test_mod_cache" ] || fail "Go module cache was not created"
[ -d "$tmp/home/.config/go" ] || fail "Go user config directory was not created"
# An agent shell sources the system profile while retaining its isolated XDG.
env -i PATH="$PATH" XDG_CONFIG_HOME="$tmp/agent-config" bash --noprofile --norc -c \
  '. "$1"; [ "$GOCACHE" = "$2" ] && [ "$GOMODCACHE" = "$3" ] && [ "$XDG_CONFIG_HOME" = "$4" ] && [ "$CARGO_HOME" = "$5/.cargo" ] && [ "$RUSTUP_HOME" = "$5/.rustup" ]' \
  sh "$tmp/system/etc/profile.d/subyard-dev.sh" "$test_cache" "$test_mod_cache" "$tmp/agent-config" "$tmp/home" \
  || fail "fresh isolated agent shell did not inherit absolute cache paths"
# Only the developer's shell finds the Rust tools, whatever their own shell files contain.
login_path() { env -i HOME="$1" PATH=/usr/bin:/bin sh -euc '. "$1"; printf %s "$PATH"' sh "$tmp/system/etc/profile.d/subyard-dev.sh"; }
[ "$(login_path "$tmp/home")" = "$tmp/home/.cargo/bin:/usr/bin:/bin" ] || fail "developer shell does not find the Rust tools"
[ "$(login_path /root)" = /usr/bin:/bin ] || fail "another user's shell searches the developer's directory"

grep -Fxq 'update -qq' "$SUBYARD_DEV_APT_LOG" || fail "apt metadata was not refreshed"
grep -Fxq 'install --no-remove -y -qq golang-go shellcheck jq ripgrep binutils curl ca-certificates pipx' "$SUBYARD_DEV_APT_LOG" \
  || fail "bootstrap dependencies were not installed"
grep -Fxq "GOCACHE=$test_cache GOMODCACHE=$test_mod_cache GOTOOLCHAIN=auto" \
  "$SUBYARD_DEV_GO_LOG" || fail "persistent Go environment was not configured"

[ -d "$tmp/home/.cargo" ] && [ -d "$tmp/home/.rustup" ] || fail "normal dev Rust homes missing"
[ ! -e "$tmp/forbidden-cargo-home" ] && [ ! -e "$tmp/forbidden-rustup-home" ] || fail "caller Rust homes were used"
[ "$(wc -l < "$SUBYARD_DEV_RUSTUP_LOG")" -eq 1 ] || fail "normal Rust toolchain was not installed"

# Re-provisioning converges to the same settings.
run_hook
[ "$(wc -l < "$SUBYARD_DEV_GO_LOG")" -eq 2 ] \
  || fail "Go environment was not re-applied exactly once per provision"

# The pinned Node replaces the distribution's older one, and only once.
node="$tmp/system/usr/local/bin/node"
node_pin="v$(sed -n 's/^NODE_VERSION=//p' "$HOOK")"
[ "$("$node")" = "$node_pin" ] || fail "pinned Node was not installed"
[ "$(wc -l < "$SUBYARD_DEV_NODE_LOG")" -eq 2 ] || fail "Node was downloaded again"
expect_node() { # INSTALLED CHECK_STATUS MESSAGE
  printf '#!/bin/sh\necho %s\n' "$1" > "$node"
  status=0
  env "${common_env[@]}" bash "$HOOK" --check || status=$?
  [ "$status" -eq "$2" ] || fail "$3"
}
expect_node v24.1.0 0 "another profile's Node 24 was not accepted"
expect_node v25.0.0 0 "a newer Node was not accepted"
printf 'v24.1.0\n' > "$tmp/system/usr/local/lib/subyard-dev/node-version"
expect_node v24.1.0 10 "an outdated Node of this profile did not report drift"
if env "${common_env[@]}" SUBYARD_DEV_TEST_BAD_CHECKSUM=1 bash "$HOOK" >/dev/null 2>&1; then
  fail "unverified Node archive was accepted"
fi
[ "$("$node")" = v24.1.0 ] || fail "unverified Node archive replaced the installed one"
env "${common_env[@]}" bash "$HOOK" >/dev/null
[ "$("$node")" = "$node_pin" ] || fail "an outdated Node of this profile was not updated"

# Missing or changed units/helper must be reported as drift.
for artifact in etc/systemd/system/subyard-dev-gocache-trim.service etc/systemd/system/subyard-dev-gocache-trim.timer usr/local/lib/subyard-dev/trim-gocache.py \
  etc/systemd/system/subyard-dev-cargo-trim.service etc/systemd/system/subyard-dev-cargo-trim.timer usr/local/lib/subyard-dev/trim-cargo-targets.py \
  etc/systemd/system/subyard-dev-run-roots-trim.service etc/systemd/system/subyard-dev-run-roots-trim.timer usr/local/lib/subyard-dev/test-run-temp.py; do
  cp "$tmp/system/$artifact" "$tmp/saved-artifact"
  printf 'drift\n' >> "$tmp/system/$artifact"
  status=0
  env "${common_env[@]}" bash "$HOOK" --check || status=$?
  [ "$status" -eq 10 ] || fail "changed $artifact did not report drift"
  rm "$tmp/system/$artifact"
  status=0
  env "${common_env[@]}" bash "$HOOK" --check || status=$?
  [ "$status" -eq 10 ] || fail "missing $artifact did not report drift"
  cp "$tmp/saved-artifact" "$tmp/system/$artifact"
done
grep -Fxq 'Persistent=true' "$tmp/system/etc/systemd/system/subyard-dev-gocache-trim.timer"
grep -Fxq 'OnCalendar=*-*-* 00,06,12,18:00:00' "$tmp/system/etc/systemd/system/subyard-dev-gocache-trim.timer"
cmp -s <(grep -v '^Description=' "$tmp/system/etc/systemd/system/subyard-dev-gocache-trim.timer") \
  <(grep -v '^Description=' "$tmp/system/etc/systemd/system/subyard-dev-cargo-trim.timer") \
  || fail "Cargo trim timer schedule differs from the Go trim timer"
grep -Fxq 'ExecStart=/usr/bin/python3 /usr/local/lib/subyard-dev/trim-cargo-targets.py 30G "/srv/workspaces" "/srv/cache/cargo-build"' \
  "$tmp/system/etc/systemd/system/subyard-dev-cargo-trim.service" && grep -Fxq 'IOSchedulingClass=idle' \
  "$tmp/system/etc/systemd/system/subyard-dev-cargo-trim.service" || fail "Cargo trim service drifted"
# The run-root timer runs the shared run-root helper's aged sweep; the profile ships its exact copy.
cmp -s "$ROOT/dev/test-run-temp.py" "$ROOT/config/profiles/subyard-dev/test-run-temp.py" \
  || fail "config/profiles/subyard-dev/test-run-temp.py differs from dev/test-run-temp.py; copy it again"
cmp -s "$ROOT/dev/test-run-temp.py" "$tmp/system/usr/local/lib/subyard-dev/test-run-temp.py" \
  && grep -Fxq 'ExecStart=/usr/bin/python3 /usr/local/lib/subyard-dev/test-run-temp.py sweep 7' \
    "$tmp/system/etc/systemd/system/subyard-dev-run-roots-trim.service" \
  && grep -Fxq 'Persistent=true' "$tmp/system/etc/systemd/system/subyard-dev-run-roots-trim.timer" \
  || fail "run-root timer drifted from the shared helper"
status=0
env "${common_env[@]}" SUBYARD_GOCACHE_LIMIT=invalid bash "$HOOK" --check >"$tmp/invalid.out" 2>&1 || status=$?
[ "$status" -eq 2 ] || fail "invalid limit accepted"
grep -Fq 'limit must be a positive integer' "$tmp/invalid.out"
status=0
env "${common_env[@]}" SUBYARD_CARGO_TARGET_LIMIT=30GB bash "$HOOK" --check >"$tmp/invalid.out" 2>&1 || status=$?
[ "$status" -eq 2 ] && grep -Fq 'limit must be a positive integer' "$tmp/invalid.out" || fail "invalid Cargo limit accepted"

# Ordinary Go preparation/checks neither create Rust homes nor install Rust.
mv "$tmp/home/.cargo" "$tmp/saved-cargo"
mv "$tmp/home/.rustup" "$tmp/saved-rustup"
rust_before="$(wc -l < "$SUBYARD_DEV_RUSTUP_LOG")"
env "${common_env[@]}" SUBYARD_DEV_TEST_MISSING_TARGET=1 bash "$HOOK" >/dev/null
env "${common_env[@]}" SUBYARD_DEV_TEST_MISSING_TARGET=1 bash "$HOOK" --check >/dev/null \
  || fail "ordinary Go readiness unexpectedly required Rust"
# Use a closed PATH so a host copy of pipx cannot mask the missing fixture executable.
mkdir "$tmp/check-bin"
for tool in bash cat cmp cut dirname env getent grep id mktemp python3 rm stat; do
  ln -s "$(command -v "$tool")" "$tmp/check-bin/$tool"
done
check_path="$tmp/fake-bin:$tmp/check-bin"
env "${common_env[@]}" PATH="$check_path" bash "$HOOK" --check >/dev/null
mv "$tmp/fake-bin/pipx" "$tmp/saved-pipx"
status=0
env "${common_env[@]}" PATH="$check_path" bash "$HOOK" --check >/dev/null || status=$?
[ "$status" -eq 10 ] || fail "missing pipx returned $status, want 10"
mv "$tmp/saved-pipx" "$tmp/fake-bin/pipx"
[ "$(wc -l < "$SUBYARD_DEV_RUSTUP_LOG")" -eq "$rust_before" ] || fail "ordinary Go provision installed Rust"
[ ! -e "$tmp/home/.cargo" ] && [ ! -e "$tmp/home/.rustup" ] || fail "ordinary Go provision created Rust homes"
mv "$tmp/saved-cargo" "$tmp/home/.cargo"
mv "$tmp/saved-rustup" "$tmp/home/.rustup"
rustup_lines="$(wc -l < "$SUBYARD_DEV_RUSTUP_LOG")"
apt_lines="$(wc -l < "$SUBYARD_DEV_APT_LOG")"
go_lines="$(wc -l < "$SUBYARD_DEV_GO_LOG")"
env "${common_env[@]}" bash "$HOOK" --rust --check >/dev/null \
  || fail "converged provision check failed"
[ "$(wc -l < "$SUBYARD_DEV_APT_LOG")" -eq "$apt_lines" ] \
  || fail "provision check mutated apt state"
[ "$(wc -l < "$SUBYARD_DEV_GO_LOG")" -eq "$go_lines" ] \
  || fail "provision check rewrote Go settings"

[ "$(wc -l < "$SUBYARD_DEV_RUSTUP_LOG")" -eq "$rustup_lines" ] || fail "check downloaded a Rust toolchain"
set +e
env "${common_env[@]}" SUBYARD_DEV_TEST_MISSING_TARGET=1 bash "$HOOK" --rust --check >/dev/null
check_status=$?
set -e
[ "$check_status" -eq 10 ] || fail "missing musl target check returned $check_status, want 10"

rm -rf -- "$test_mod_cache"
set +e
env "${common_env[@]}" bash "$HOOK" --rust --check >/dev/null
check_status=$?
set -e
[ "$check_status" -eq 10 ] || fail "drifted provision check returned $check_status, want 10"

set +e
env "${common_env[@]}" SUBYARD_DEV_TEST_INSTALL_FAIL=1 bash "$HOOK" --rust >/dev/null
install_status=$?
set -e
[ "$install_status" -eq 70 ] || fail "failed Rust installation returned $install_status, want 70"

# An existing usable Rustup is reused without downloads. A broken/missing
# user installation is bootstrapped without removing a distro compiler.
[ ! -e "$SUBYARD_DEV_CURL_LOG" ] || fail "existing Rustup was downloaded again"
printf '#!/bin/sh\nprintf distro-preserved\n' > "$tmp/fake-bin/rustc"
chmod 0755 "$tmp/fake-bin/rustc"
distro_before="$(sha256sum "$tmp/fake-bin/rustc")"
printf '#!/bin/sh\nexit 127\n' > "$tmp/home/.cargo/bin/rustup"
chmod 0755 "$tmp/home/.cargo/bin/rustup"
run_hook
[ "$(sha256sum "$tmp/fake-bin/rustc")" = "$distro_before" ] || fail "distro Rust was replaced"
[ "$(wc -l < "$SUBYARD_DEV_CURL_LOG")" -eq 2 ] || fail "Rustup bootstrap did not verify its download"
[ "$(wc -l < "$SUBYARD_DEV_INIT_LOG")" -eq 1 ] || fail "Rustup init did not run as developer"
grep -Fq '.cargo/bin' "$tmp/home/.profile" || fail "Rustup init omitted persistent user PATH"

printf '#!/bin/sh\nexit 127\n' > "$tmp/home/.cargo/bin/rustup"
set +e
env "${common_env[@]}" SUBYARD_DEV_TEST_BAD_CHECKSUM=1 bash "$HOOK" --rust >"$tmp/bad-checksum.out" 2>&1
checksum_status=$?
set -e
[ "$checksum_status" -ne 0 ] || fail "unverified Rustup installer was accepted"
[ "$(wc -l < "$SUBYARD_DEV_INIT_LOG")" -eq 1 ] || fail "corrupt Rustup download executed"

if [ "$(id -u)" -ne 0 ]; then
  if env PATH="$tmp/fake-bin:$PATH" DEV_USER="$(id -un)" \
    SUBYARD_DEV_HOME="$tmp/home" GOCACHE="$test_cache" GOMODCACHE="$test_mod_cache" \
    bash "$HOOK" --rust >"$tmp/non-root.out" 2>&1; then
    fail "non-root provision unexpectedly succeeded"
  fi
  grep -Fq 'must run as root' "$tmp/non-root.out" || fail "root requirement is unclear"
fi

[ ! -e "$SUBYARD_DEV_MANAGER_LOG" ] || fail "provision invoked a user manager command"
printf 'ok: subyard-dev provision\n'
