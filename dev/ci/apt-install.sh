#!/usr/bin/env bash
# Installs Ubuntu packages on a disposable GitHub-hosted runner. Runner images ship a
# packages.microsoft.com source that no job installs from, so its outages must not block a job.
# Apt uses the runner's default route and retries individual downloads.
# Any other apt failure stops this script, so the step that needs the packages fails at once.
set -euo pipefail

die() { printf 'apt-install: %s\n' "$*" >&2; exit 2; }
say() { printf 'apt-install: %s %s\n' "$(date -u +%H:%M:%S)" "$*"; }

[ "${GITHUB_ACTIONS:-}" = true ] && [ "${RUNNER_ENVIRONMENT:-}" = github-hosted ] \
  || die 'refusing to change apt sources outside a disposable GitHub-hosted runner'
[ "$#" -gt 0 ] || die 'usage: dev/ci/apt-install.sh [APT-INSTALL-OPTION...] PACKAGE...'

# Overridable only so host-free tests can use fixture directories and short limits.
sources="${SUBYARD_CI_APT_SOURCES:-/etc/apt/sources.list.d}"
disabled="${SUBYARD_CI_APT_DISABLED:-/etc/apt/sources.disabled-by-ci}"
conf="${SUBYARD_CI_APT_CONF:-/etc/apt/apt.conf.d}/80-subyard-ci-network"
# Both normally take seconds. A stalled operation ends here, names itself and shows the apt
# processes, so it frees the shared runner instead of holding it until the job's own limit.
update_limit="${SUBYARD_CI_APT_UPDATE_TIMEOUT:-300}"
install_limit="${SUBYARD_CI_APT_INSTALL_TIMEOUT:-900}"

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
  grep -q 'packages\.microsoft\.com' "$source" || continue
  sudo -n install -d -m 0755 "$disabled"
  sudo -n mv -- "$source" "$disabled/"
  printf 'apt-install: disabled unused runner source %s\n' "$source"
done

run_apt() {
  local limit="$1" rc=0
  shift
  say "apt-get $1 started"
  sudo -n timeout --kill-after=30 "$limit" env DEBIAN_FRONTEND=noninteractive apt-get "$@" || rc=$?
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

# Each source's fetch is listed, so a slow mirror shows in the log.
run_apt "$update_limit" update -q
run_apt "$install_limit" install -y "$@"
