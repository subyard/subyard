#!/usr/bin/env bash
# subyard-provision-check-v1
# Install the L1 development toolchain for Subyard. Debian Go is only the bootstrap; the repository
# go.mod selects and downloads the exact compiler into the persistent module cache.
set -euo pipefail

check_only=0
with_rust=0
while [ "$#" -gt 0 ]; do
  case "$1" in
    --check) check_only=1 ;;
    --rust) with_rust=1 ;;
    *) printf 'subyard-dev provision: unknown argument %s\n' "$1" >&2; exit 2 ;;
  esac
  shift
done

if [ "$(id -u)" -ne 0 ] && [ "${SUBYARD_DEV_TEST_ALLOW_NON_ROOT:-0}" != 1 ]; then
  printf 'subyard-dev provision: must run as root\n' >&2
  exit 1
fi

DEV_USER="${DEV_USER:-dev}"
DEV_GROUP="${DEV_GROUP:-$(id -gn "$DEV_USER")}"
DEV_HOME="${SUBYARD_DEV_HOME:-$(getent passwd "$DEV_USER" | cut -d: -f6)}"
DEV_HOME="${DEV_HOME:-/home/$DEV_USER}"
GOCACHE="${GOCACHE:-/srv/cache/go-build}"
GOMODCACHE="${GOMODCACHE:-/srv/cache/go-mod}"
SUBYARD_NPM_PUBLIC_CACHE="${SUBYARD_NPM_PUBLIC_CACHE:-/srv/cache/npm-public}"
SYSTEM_ROOT="${SUBYARD_DEV_SYSTEM_ROOT:-}"
PROFILE_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
download_helper="$PROFILE_DIR/download.sh"
[ -f "$download_helper" ] || download_helper="$PROFILE_DIR/../../../scripts/lib/download.sh"
# shellcheck source=scripts/lib/download.sh
. "$download_helper"
SUBYARD_GOCACHE_LIMIT="${SUBYARD_GOCACHE_LIMIT:-30G}"
python3 "$PROFILE_DIR/trim-gocache.py" --validate "$GOCACHE" "$SUBYARD_GOCACHE_LIMIT"
SUBYARD_CARGO_TARGET_LIMIT="${SUBYARD_CARGO_TARGET_LIMIT:-30G}"
CARGO_TRIM_ROOTS=(/srv/workspaces /srv/cache/cargo-build)
python3 "$PROFILE_DIR/trim-cargo-targets.py" --validate "$SUBYARD_CARGO_TARGET_LIMIT" "${CARGO_TRIM_ROOTS[@]}"

# Paths are passed as systemd quoted arguments; specifiers must remain literal.
unit_argument() {
  local value="$1"
  value="${value//\\/\\\\}"
  value="${value//\"/\\\"}"
  value="${value//%/%%}"
  value="${value//\$/\$\$}"
  value="${value//$'\n'/\\n}"
  value="${value//$'\r'/\\r}"
  printf '"%s"' "$value"
}
cache_service() {
  cat <<EOF
[Unit]
Description=Trim Subyard development Go build cache
[Service]
Type=oneshot
User=$DEV_USER
Group=$DEV_GROUP
Nice=19
IOSchedulingClass=idle
ExecStart=/usr/bin/python3 /usr/local/lib/subyard-dev/trim-gocache.py $(unit_argument "$GOCACHE") $SUBYARD_GOCACHE_LIMIT
EOF
}
cache_timer() {
  cat <<'EOF'
[Unit]
Description=Trim Subyard development Go build cache four times daily
[Timer]
OnCalendar=*-*-* 00,06,12,18:00:00
Persistent=true
RandomizedDelaySec=30m
[Install]
WantedBy=timers.target
EOF
}
# Cargo has no stable target-directory GC; trim whole idle profile directories under Cargo's locks.
cargo_trim_service() {
  local root roots=""
  for root in "${CARGO_TRIM_ROOTS[@]}"; do roots+=" $(unit_argument "$root")"; done
  cat <<EOF
[Unit]
Description=Trim Subyard development Cargo target directories
[Service]
Type=oneshot
User=$DEV_USER
Group=$DEV_GROUP
Nice=19
IOSchedulingClass=idle
ExecStart=/usr/bin/python3 /usr/local/lib/subyard-dev/trim-cargo-targets.py $SUBYARD_CARGO_TARGET_LIMIT$roots
EOF
}
cargo_trim_timer() {
  cat <<'EOF'
[Unit]
Description=Trim Subyard development Cargo target directories four times daily
[Timer]
OnCalendar=*-*-* 00,06,12,18:00:00
Persistent=true
RandomizedDelaySec=30m
[Install]
WantedBy=timers.target
EOF
}
check_cargo_trim_timer() {
  cmp -s "$PROFILE_DIR/trim-cargo-targets.py" "$SYSTEM_ROOT/usr/local/lib/subyard-dev/trim-cargo-targets.py" &&
    cmp -s <(cargo_trim_service) "$SYSTEM_ROOT/etc/systemd/system/subyard-dev-cargo-trim.service" &&
    cmp -s <(cargo_trim_timer) "$SYSTEM_ROOT/etc/systemd/system/subyard-dev-cargo-trim.timer" &&
    systemctl is-enabled --quiet subyard-dev-cargo-trim.timer &&
    systemctl is-active --quiet subyard-dev-cargo-trim.timer
}
# Host-free runners sweep abandoned run roots on entry; the timer catches those no run followed.
# test-run-temp.py is a byte copy of dev/test-run-temp.py, which the yard does not receive.
RUN_ROOTS_HELPER="$PROFILE_DIR/test-run-temp.py"
run_roots_service() {
  cat <<EOF
[Unit]
Description=Remove unlocked Subyard test run roots older than seven days
[Service]
Type=oneshot
User=$DEV_USER
Group=$DEV_GROUP
Nice=19
IOSchedulingClass=idle
ExecStart=/usr/bin/python3 /usr/local/lib/subyard-dev/test-run-temp.py sweep 7
EOF
}
run_roots_timer() {
  cat <<'EOF'
[Unit]
Description=Remove abandoned Subyard test run roots daily
[Timer]
OnCalendar=daily
Persistent=true
RandomizedDelaySec=30m
[Install]
WantedBy=timers.target
EOF
}
check_run_roots_timer() {
  cmp -s "$RUN_ROOTS_HELPER" "$SYSTEM_ROOT/usr/local/lib/subyard-dev/test-run-temp.py" &&
    cmp -s <(run_roots_service) "$SYSTEM_ROOT/etc/systemd/system/subyard-dev-run-roots-trim.service" &&
    cmp -s <(run_roots_timer) "$SYSTEM_ROOT/etc/systemd/system/subyard-dev-run-roots-trim.timer" &&
    systemctl is-enabled --quiet subyard-dev-run-roots-trim.timer &&
    systemctl is-active --quiet subyard-dev-run-roots-trim.timer
}
check_cache_timer() {
  cmp -s "$PROFILE_DIR/trim-gocache.py" "$SYSTEM_ROOT/usr/local/lib/subyard-dev/trim-gocache.py" &&
    cmp -s <(cache_service) "$SYSTEM_ROOT/etc/systemd/system/subyard-dev-gocache-trim.service" &&
    cmp -s <(cache_timer) "$SYSTEM_ROOT/etc/systemd/system/subyard-dev-gocache-trim.timer" &&
    systemctl is-enabled --quiet subyard-dev-gocache-trim.timer &&
    systemctl is-active --quiet subyard-dev-gocache-trim.timer
}

# PAM launches, login shells (including IDE/agent command shells), and future
# user-manager processes get the same absolute paths despite isolated app XDG.
cache_environment() {
  printf '%s\n' "GOCACHE=$GOCACHE" "GOMODCACHE=$GOMODCACHE" \
    "CARGO_HOME=$DEV_HOME/.cargo" "RUSTUP_HOME=$DEV_HOME/.rustup" \
    "SUBYARD_NPM_PUBLIC_CACHE=$SUBYARD_NPM_PUBLIC_CACHE"
}
# Rustup's installer adds Cargo's directory only to the developer's own shell files, which dotfiles
# may replace. Other users' login shells do not search a directory that the developer writes.
login_environment() {
  local lines
  mapfile -t lines < <(cache_environment)
  printf 'export %s\n' "${lines[@]}"
  # shellcheck disable=SC2016 # The login shell expands HOME and PATH.
  printf '[ "${HOME-}" != "%s" ] || export PATH="%s/.cargo/bin:$PATH"\n' "$DEV_HOME" "$DEV_HOME"
}
check_environment() {
  local temporary status=0
  temporary="$(mktemp /tmp/subyard-dev-environment.XXXXXX)"
  cache_environment > "$temporary"
  cmp -s "$temporary" "$SYSTEM_ROOT/etc/environment.d/60-subyard-dev.conf" || status=1
  while IFS= read -r line; do
    grep -Fxq "$line" "$SYSTEM_ROOT/etc/environment" 2>/dev/null || status=1
  done < "$temporary"
  cmp -s <(login_environment) "$SYSTEM_ROOT/etc/profile.d/subyard-dev.sh" || status=1
  rm -f -- "$temporary"
  return "$status"
}


run_as_dev() {
  if [ "$(id -un)" = "$DEV_USER" ]; then
    (
      cd "$DEV_HOME"
      HOME="$DEV_HOME" "$@"
    )
  else
    runuser -u "$DEV_USER" -- env HOME="$DEV_HOME" \
      sh -c 'cd "$HOME" && exec "$@"' sh "$@"
  fi
}

run_go_as_dev() {
  run_as_dev env -u GOCACHE -u GOMODCACHE -u GOTOOLCHAIN GOENV="$DEV_HOME/.config/go/env" go "$@"
}

run_rustup_as_dev() {
  run_as_dev env -u RUSTUP_TOOLCHAIN CARGO_HOME="$DEV_HOME/.cargo" \
    RUSTUP_HOME="$DEV_HOME/.rustup" PATH="$DEV_HOME/.cargo/bin:$PATH" "$RUSTUP_PROGRAM" "$@"
}

# Ignore a root caller's temporary Cargo PATH. Reuse only the developer's
# normal installation or distro proxies, without replacing distro Rust.
RUSTUP_PROGRAM=""
if [ "$with_rust" = 1 ]; then
  RUSTUP_PROGRAM="$(run_as_dev env PATH="$DEV_HOME/.cargo/bin:/usr/bin:/bin" sh -c 'command -v rustup' || true)"
fi

bootstrap_rustup() (
  case "$(uname -m)" in x86_64) triple=x86_64-unknown-linux-gnu ;; aarch64) triple=aarch64-unknown-linux-gnu ;; *) exit 2 ;; esac
  tool="$(run_as_dev mktemp -d "$DEV_HOME/.cargo/.rustup-init.XXXXXX")"
  trap 'run_as_dev rm -rf -- "$tool"' EXIT
  # The developer owns the directory, so the download runs as the developer too.
  download_as_dev() {
    run_as_dev bash -c "$(declare -f _subyard_download_retryable subyard_download_https_atomic)
      subyard_download_https_atomic \"\$@\"" download "$@"
  }
  url="https://static.rust-lang.org/rustup/dist/$triple/rustup-init"
  download_as_dev "$url.sha256" "$tool/rustup-init.sha256"
  digest="$(run_as_dev cut -d' ' -f1 "$tool/rustup-init.sha256")"
  download_as_dev --checksum "$digest" "$url" "$tool/rustup-init" 0700
  # The standard user installer establishes persistent Cargo PATH. Stable is
  # installed explicitly below; preserve any existing default toolchain.
  run_as_dev env CARGO_HOME="$DEV_HOME/.cargo" RUSTUP_HOME="$DEV_HOME/.rustup" \
    timeout 600 "$tool/rustup-init" -y --profile minimal --default-toolchain none
)

# Node comes from nodejs.org, because distributions package other majors. A Node of this major or
# newer that another profile installed is kept; the copy recorded here follows the pin.
NODE_VERSION=24.24.0
NODE_RECORD="$SYSTEM_ROOT/usr/local/lib/subyard-dev/node-version"
node_ready() {
  local version
  version="$(PATH="$SYSTEM_ROOT/usr/local/bin:$PATH" node --version 2>/dev/null)" || return 1
  [[ $version =~ ^v([0-9]+)\. ]] && [ "${BASH_REMATCH[1]}" -ge "${NODE_VERSION%%.*}" ] || return 1
  [ "$version" = "v$NODE_VERSION" ] || [ "$version" != "$(cat "$NODE_RECORD" 2>/dev/null)" ]
}

install_node() (
  case "$(uname -m)" in x86_64) machine=x64 ;; aarch64) machine=arm64 ;; *) exit 2 ;; esac
  name="node-v$NODE_VERSION-linux-$machine" url="https://nodejs.org/dist/v$NODE_VERSION"
  tool="$(mktemp -d)"
  trap 'rm -rf -- "$tool"' EXIT
  subyard_download_https_atomic "$url/SHASUMS256.txt" "$tool/node.sha256"
  digest="$(awk -v name="$name.tar.gz" '$2 == name { print $1 }' "$tool/node.sha256")"
  subyard_download_https_atomic --checksum "$digest" "$url/$name.tar.gz" "$tool/$name.tar.gz"
  install -d -m 0755 "$SYSTEM_ROOT/usr/local" "$(dirname "$NODE_RECORD")"
  # Unpacking keeps files that a new release dropped, which breaks npm.
  rm -rf -- "$SYSTEM_ROOT/usr/local/lib/node_modules/npm" "$SYSTEM_ROOT/usr/local/lib/node_modules/corepack"
  tar -xzf "$tool/$name.tar.gz" -C "$SYSTEM_ROOT/usr/local" --strip-components=1 \
    --no-same-owner --no-overwrite-dir "$name/bin" "$name/include" "$name/lib" "$name/share"
  printf 'v%s\n' "$NODE_VERSION" > "$NODE_RECORD"
)

if [ "$check_only" -eq 1 ]; then
  changed=0
  command -v go >/dev/null 2>&1 || changed=1
  command -v shellcheck >/dev/null 2>&1 || changed=1
  for tool in jq rg readelf pipx; do
    command -v "$tool" >/dev/null 2>&1 || changed=1
  done
  node_ready || changed=1
  if [ "$with_rust" = 1 ]; then
    [ -n "$RUSTUP_PROGRAM" ] && run_rustup_as_dev --version >/dev/null 2>&1 || changed=1
  fi
  group_id="$(getent group "$DEV_GROUP" | cut -d: -f3)"
  expected_owner="$(id -u "$DEV_USER"):$group_id"
  directories=("$GOCACHE" "$GOMODCACHE" "$SUBYARD_NPM_PUBLIC_CACHE" "$DEV_HOME/.config/go")
  [ "$with_rust" = 0 ] || directories+=("$DEV_HOME/.cargo" "$DEV_HOME/.rustup")
  for directory in "${directories[@]}"; do
    if [ ! -d "$directory" ] || [ -L "$directory" ] \
      || [ "$(stat -c '%u:%g' "$directory" 2>/dev/null)" != "$expected_owner" ]; then
      changed=1
    fi
  done
  check_environment || changed=1
  check_cache_timer || changed=1
  check_cargo_trim_timer || changed=1
  check_run_roots_timer || changed=1
  if [ "$changed" -eq 0 ]; then
    mapfile -t go_env < <(run_go_as_dev env GOCACHE GOMODCACHE GOTOOLCHAIN)
    [ "${go_env[0]-}" = "$GOCACHE" ] || changed=1
    [ "${go_env[1]-}" = "$GOMODCACHE" ] || changed=1
    [ "${go_env[2]-}" = auto ] || changed=1
    [ "${#go_env[@]}" -eq 3 ] || changed=1
  fi
  if [ "$changed" -eq 0 ] && [ "$with_rust" = 1 ]; then
    # Explicit installed-toolchain queries stay local; proxy resolution can
    # otherwise install a missing toolchain during a readiness check.
    run_rustup_as_dev run stable cargo --version >/dev/null 2>&1 || changed=1
    run_rustup_as_dev run stable rustc --version >/dev/null 2>&1 || changed=1
    targets="$(run_rustup_as_dev target list --installed --toolchain stable)" || changed=1
    for target in x86_64-unknown-linux-musl aarch64-unknown-linux-musl; do
      grep -Fxq "$target" <<< "$targets" || changed=1
    done
    components="$(run_rustup_as_dev component list --installed --toolchain stable)" || changed=1
    for component in rustfmt clippy; do
      grep -Eq "^$component(-|$)" <<< "$components" || changed=1
    done
  fi
  [ "$changed" -eq 0 ] && exit 0
  exit 10
fi

export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install --no-remove -y -qq golang-go shellcheck jq ripgrep binutils curl ca-certificates pipx
if ! node_ready; then install_node; fi

install -d -o "$DEV_USER" -g "$DEV_GROUP" "$GOCACHE" "$GOMODCACHE" "$DEV_HOME/.config/go"
install -d -o "$DEV_USER" -g "$DEV_GROUP" "$SUBYARD_NPM_PUBLIC_CACHE"
install -d -m 0755 "$SYSTEM_ROOT/etc/profile.d" "$SYSTEM_ROOT/etc/environment.d"
# Preserve other profiles' PAM settings; replace only our marked block.
[ ! -L "$SYSTEM_ROOT/etc/environment" ] || { printf 'subyard-dev provision: environment must not be a symlink\n' >&2; exit 1; }
touch "$SYSTEM_ROOT/etc/environment"
sed -i '/^# >>> subyard-dev >>>$/,/^# <<< subyard-dev <<<$/d' "$SYSTEM_ROOT/etc/environment"
{
  printf '# >>> subyard-dev >>>\n'
  cache_environment
  printf '# <<< subyard-dev <<<\n'
} >> "$SYSTEM_ROOT/etc/environment"
cache_environment > "$SYSTEM_ROOT/etc/environment.d/60-subyard-dev.conf"
login_environment > "$SYSTEM_ROOT/etc/profile.d/subyard-dev.sh"
chmod 0644 "$SYSTEM_ROOT/etc/environment" "$SYSTEM_ROOT/etc/environment.d/60-subyard-dev.conf" "$SYSTEM_ROOT/etc/profile.d/subyard-dev.sh"

install -d -m 0755 "$SYSTEM_ROOT/usr/local/lib/subyard-dev" "$SYSTEM_ROOT/etc/systemd/system"
install -m 0644 "$PROFILE_DIR/trim-gocache.py" "$SYSTEM_ROOT/usr/local/lib/subyard-dev/trim-gocache.py"
cache_service > "$SYSTEM_ROOT/etc/systemd/system/subyard-dev-gocache-trim.service"
cache_timer > "$SYSTEM_ROOT/etc/systemd/system/subyard-dev-gocache-trim.timer"
chmod 0644 "$SYSTEM_ROOT/etc/systemd/system/subyard-dev-gocache-trim."{service,timer}
install -m 0644 "$PROFILE_DIR/trim-cargo-targets.py" "$SYSTEM_ROOT/usr/local/lib/subyard-dev/trim-cargo-targets.py"
cargo_trim_service > "$SYSTEM_ROOT/etc/systemd/system/subyard-dev-cargo-trim.service"
cargo_trim_timer > "$SYSTEM_ROOT/etc/systemd/system/subyard-dev-cargo-trim.timer"
chmod 0644 "$SYSTEM_ROOT/etc/systemd/system/subyard-dev-cargo-trim."{service,timer}
install -m 0644 "$RUN_ROOTS_HELPER" "$SYSTEM_ROOT/usr/local/lib/subyard-dev/test-run-temp.py"
run_roots_service > "$SYSTEM_ROOT/etc/systemd/system/subyard-dev-run-roots-trim.service"
run_roots_timer > "$SYSTEM_ROOT/etc/systemd/system/subyard-dev-run-roots-trim.timer"
chmod 0644 "$SYSTEM_ROOT/etc/systemd/system/subyard-dev-run-roots-trim."{service,timer}
systemctl daemon-reload
systemctl enable --now subyard-dev-gocache-trim.timer
systemctl enable --now subyard-dev-cargo-trim.timer
systemctl enable --now subyard-dev-run-roots-trim.timer

if [ "$with_rust" = 1 ]; then
for directory in "$DEV_HOME/.cargo" "$DEV_HOME/.rustup"; do
  [ ! -L "$directory" ] || { printf 'subyard-dev provision: Rust home must not be a symlink\n' >&2; exit 1; }
  install -d -m 0700 -o "$DEV_USER" -g "$DEV_GROUP" "$directory"
done
if [ -z "$RUSTUP_PROGRAM" ] || ! run_rustup_as_dev --version >/dev/null 2>&1; then
  bootstrap_rustup
  RUSTUP_PROGRAM="$DEV_HOME/.cargo/bin/rustup"
fi
run_rustup_as_dev toolchain install stable --profile minimal --component rustfmt \
  --component clippy --target x86_64-unknown-linux-musl --target aarch64-unknown-linux-musl

fi

run_go_as_dev env -w GOCACHE="$GOCACHE" GOMODCACHE="$GOMODCACHE" GOTOOLCHAIN=auto
run_go_as_dev env GOCACHE GOMODCACHE GOTOOLCHAIN
printf 'subyard-dev provision OK: %s; shellcheck %s\n' \
  "$(run_go_as_dev version)" \
  "$(shellcheck --version | awk '!found && /^version:/ { print $2; found=1 }')"
