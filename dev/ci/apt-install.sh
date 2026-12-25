#!/usr/bin/env bash
# Installs Ubuntu packages on a disposable GitHub-hosted runner. Runner images ship a
# packages.microsoft.com source that no job installs from, so its outages must not block a job.
# A runner whose image left no binary package source gets the Ubuntu archive sources restored.
# Apt uses the runner's default route and retries individual downloads.
# Any other apt failure stops this script, so the step that needs the packages fails at once.
set -euo pipefail

die() { printf 'apt-install: %s\n' "$*" >&2; exit 2; }
say() { printf 'apt-install: %s %s\n' "$(date -u +%H:%M:%S)" "$*"; }

[ "${GITHUB_ACTIONS:-}" = true ] && [ "${RUNNER_ENVIRONMENT:-}" = github-hosted ] \
  || die 'refusing to change apt sources outside a disposable GitHub-hosted runner'
[ "$#" -gt 0 ] || die 'usage: dev/ci/apt-install.sh [FLAG-OPTION...] PACKAGE[=VERSION|/RELEASE]...'

# Overridable only so host-free tests can use fixture directories and short limits.
sources="${SUBYARD_CI_APT_SOURCES:-/etc/apt/sources.list.d}"
disabled="${SUBYARD_CI_APT_DISABLED:-/etc/apt/sources.disabled-by-ci}"
conf="${SUBYARD_CI_APT_CONF:-/etc/apt/apt.conf.d}/80-subyard-ci-network"
# Both normally take seconds. A stalled operation ends here, names itself and shows the apt
# processes, so it frees the shared runner instead of holding it until the job's own limit.
update_limit="${SUBYARD_CI_APT_UPDATE_TIMEOUT:-120}"
install_limit="${SUBYARD_CI_APT_INSTALL_TIMEOUT:-900}"
# An update can stall on a slow mirror, or succeed while archive indexes stay missing or partial.
# It is repeated this many times in all, this many seconds apart, until every requested package has
# a candidate.
update_attempts="${SUBYARD_CI_APT_UPDATE_ATTEMPTS:-3}"
retry_delay="${SUBYARD_CI_APT_RETRY_DELAY:-30}"
[[ "$update_attempts" =~ ^[1-9][0-9]*$ ]] \
  || die "SUBYARD_CI_APT_UPDATE_ATTEMPTS must be a positive integer, got '$update_attempts'"
[[ "$retry_delay" =~ ^[0-9]+$ ]] || die "SUBYARD_CI_APT_RETRY_DELAY must be a whole number of seconds, got '$retry_delay'"
main_list="${SUBYARD_CI_APT_MAIN_LIST:-/etc/apt/sources.list}"
lists="${SUBYARD_CI_APT_LISTS:-/var/lib/apt/lists}"

# Requested package names, without version and release suffixes. Callers pass archive packages
# and options without a separate value; an option value or a local package file would be read as
# a package name below, so they are refused.
packages=()
for arg in "$@"; do
  case "$arg" in
    -o | -t | -c | -a | --option | --target-release | --default-release | --config-file | --host-architecture)
      die "option $arg takes a separate value, which this helper does not accept; usage: dev/ci/apt-install.sh [FLAG-OPTION...] PACKAGE[=VERSION|/RELEASE]..." ;;
    -*) ;;
    */* | *.deb) [[ "$arg" =~ ^[a-z0-9][a-z0-9+.-]*/[A-Za-z0-9.~+-]+$ ]] \
      || die "not an archive package: $arg; usage: dev/ci/apt-install.sh [FLAG-OPTION...] PACKAGE[=VERSION|/RELEASE]..."
      packages+=("${arg%%/*}") ;;
    *) packages+=("${arg%%=*}") ;;
  esac
done
[ "${#packages[@]}" -gt 0 ] || die 'usage: dev/ci/apt-install.sh [FLAG-OPTION...] PACKAGE[=VERSION|/RELEASE]...'

# Runner images can start apt's periodic update or unattended upgrades soon after boot. Stop them
# so they neither hold the apt and dpkg locks nor compete for the mirror; the runner is discarded.
say 'stopping periodic apt jobs'
sudo -n timeout 120 systemctl stop apt-daily.timer apt-daily-upgrade.timer \
  apt-daily.service apt-daily-upgrade.service unattended-upgrades.service \
  || say 'some periodic apt units could not be stopped; apt waits for their locks below'

# Apt waits 1, 2, 4, 8 and 16 seconds between attempts at one file, gives up on a connection
# that stays silent for 30 seconds, and waits up to 2 minutes for a lock another apt holds.
printf '%s\n' 'Acquire::Retries "5";' 'Acquire::http::Timeout "30";' 'Acquire::https::Timeout "30";' \
  'DPkg::Lock::Timeout "120";' \
  | sudo -n install -m 0644 /dev/stdin "$conf"

shopt -s nullglob
for source in "$sources"/*.list "$sources"/*.sources; do
  # Only an active entry counts; a comment that mentions the host leaves the file in place.
  grep -Eq '^[[:space:]]*(deb|deb-src|URIs:)[[:space:]].*packages\.microsoft\.com' "$source" || continue
  sudo -n install -d -m 0755 "$disabled"
  sudo -n mv -- "$source" "$disabled/"
  printf 'apt-install: disabled unused runner source %s\n' "$source"
done

list_sources() {
  local source
  for source in "$main_list" "$sources"/*.list "$sources"/*.sources; do
    if [ -f "$source" ]; then printf '  %s bytes %s\n' "$(stat -Lc %s -- "$source")" "$source" >&2; fi
  done
}

# APT itself reads the sources, with the update's privileges, and prints the indexes an update
# would fetch, without fetching or locking anything. Packages are installed from binary indexes
# only, so a source without one is not usable. APT's own output can name mirror credentials and
# is never printed.
has_binary_source() {
  local listing rc=0
  listing="$(sudo -n apt-get -o Debug::NoLocking=1 -o Dir::Etc::SourceList="$main_list" \
    -o Dir::Etc::SourceParts="$sources" -o Dir::State::Lists="$lists" --print-uris update 2>/dev/null)" \
    || rc=$?
  if [ "$rc" != 0 ]; then
    say "apt cannot read the configured sources (apt-get exited $rc); source files:" >&2
    list_sources
    exit 2
  fi
  grep -Eq "^'[^']+' [^ ]+_Packages " <<<"$listing"
}

# A hosted runner can start with its Ubuntu source file left without any entry, so that every
# update fetches nothing. The runner is disposable: restore the distribution's own archive.
if ! has_binary_source; then
  printf '::warning title=APT sources missing::The runner image has no binary package source; restoring the Ubuntu archive sources\n'
  say 'the runner image has no binary package source; source files and their sizes:' >&2
  list_sources
  os_release="${SUBYARD_CI_OS_RELEASE:-/etc/os-release}"
  distribution="$(sed -n 's/^ID=//p' "$os_release" | tr -d '"')"
  codename="$(sed -n 's/^VERSION_CODENAME=//p' "$os_release" | tr -d '"')"
  if [ "$distribution" != ubuntu ] || ! [[ "$codename" =~ ^[a-z]+$ ]]; then
    die "no binary package source, and $os_release names no Ubuntu release to restore (ID=$distribution, VERSION_CODENAME=$codename)"
  fi
  architecture="${SUBYARD_CI_APT_ARCH:-$(dpkg --print-architecture)}"
  case "$architecture" in
    # The security suite also lists the archive, which serves the same pool when the security
    # host lacks a file its index names.
    amd64 | i386) archive=http://archive.ubuntu.com/ubuntu/
      security="http://security.ubuntu.com/ubuntu/ $archive" ;;
    *) archive=http://ports.ubuntu.com/ubuntu-ports/ security="$archive" ;;
  esac
  keyring="${SUBYARD_CI_APT_KEYRING:-/usr/share/keyrings/ubuntu-archive-keyring.gpg}"
  [ -f "$keyring" ] \
    || die "no binary package source, and the Ubuntu archive keyring $keyring that would sign restored sources is missing"
  restored="$sources/subyard-ci-ubuntu.sources"
  sudo -n install -d -m 0755 "$sources"
  printf '%s\n' 'Types: deb' "URIs: $archive" "Suites: $codename $codename-updates $codename-backports" \
    'Components: main restricted universe multiverse' "Signed-By: $keyring" '' \
    'Types: deb' "URIs: $security" "Suites: $codename-security" \
    'Components: main restricted universe multiverse' "Signed-By: $keyring" \
    | sudo -n install -m 0644 /dev/stdin "$restored"
  say "restored Ubuntu $codename archive sources in $restored"
fi

# The update's output streams to the log and is kept for the diagnostics below; the runner's
# temporary directory is discarded with the runner.
update_log="$(mktemp "${RUNNER_TEMP:-/tmp}/subyard-apt-update.XXXXXX")"
run_apt() {
  local limit="$1" rc=0
  shift
  say "apt-get $1 started"
  if [ "$1" = update ]; then
    sudo -n timeout --kill-after=30 "$limit" env DEBIAN_FRONTEND=noninteractive apt-get "$@" 2>&1 \
      | tee "$update_log" || rc=$?
  else
    sudo -n timeout --kill-after=30 "$limit" env DEBIAN_FRONTEND=noninteractive apt-get "$@" || rc=$?
  fi
  case "$rc" in
    0) say "apt-get $1 finished" ;;
    124|137)
      say "apt-get $1 did not finish within ${limit}s and was stopped; other apt and dpkg processes still running:" >&2
      ps -eo pid,ppid,etimes,stat,comm | awk 'NR == 1 || $5 ~ /^(apt|dpkg|unattended|http|gpgv)/' >&2 || true
      return 124 ;;
    *) say "apt-get $1 failed with status $rc" >&2 ;;
  esac
  return "$rc"
}

# Packages apt knows no installable version of, after the last update.
missing_candidates() {
  local package
  for package in "${packages[@]}"; do
    # grep reads all of apt-cache's output, so apt-cache never ends on a closed pipe.
    LC_ALL=C apt-cache policy -- "$package" 2>/dev/null | grep -E '^ *Candidate: [^(]' >/dev/null \
      || printf '%s\n' "$package"
  done
}

# Source entries without credentials, the index files apt holds and the update's fetch failures.
index_diagnostics() {
  local source
  printf 'Fetch failures reported by apt-get update:\n'
  grep -E '^(Err:|W: |E: )' "$update_log" || printf '(none)\n'
  printf 'Enabled apt sources:\n'
  for source in "$main_list" "$sources"/*.list "$sources"/*.sources; do
    [ -f "$source" ] || continue
    printf '%s\n' "$source"
    grep -E '^[[:space:]]*(deb|deb-src|Types|URIs|Suites|Components|Enabled):?[[:space:]]' "$source" \
      | sed -E 's#(://)[^/@[:space:]]+@#\1***@#g; s/^/  /' || true
  done
  printf 'Package indexes in %s:\n' "$lists"
  find "$lists" -maxdepth 1 -type f -name '*_Packages*' -printf '  %s %f\n' 2>/dev/null | sort -k2 | sed -n '1,60p' \
    || true
}

attempt=1
while :; do
  # Each source's fetch is listed, so a slow mirror shows in the log.
  rc=0
  run_apt "$update_limit" update -q || rc=$?
  if [ "$rc" = 124 ]; then
    [ "$attempt" -lt "$update_attempts" ] || exit 124
    say "apt-get update attempt $attempt of $update_attempts stalled; repeating it" >&2
    attempt=$((attempt + 1))
    sleep "$retry_delay"
    continue
  fi
  [ "$rc" = 0 ] || exit "$rc"
  missing="$(missing_candidates | xargs)"
  [ -n "$missing" ] || break
  say "after apt-get update attempt $attempt of $update_attempts no installation candidate for: $missing" >&2
  index_diagnostics >&2
  if [ "$attempt" -ge "$update_attempts" ]; then
    printf '::error title=APT indexes incomplete::After %s apt-get update attempts no installation candidate for: %s\n' \
      "$update_attempts" "$missing"
    exit 100
  fi
  attempt=$((attempt + 1))
  sleep "$retry_delay"
done
run_apt "$install_limit" install -y "$@"
