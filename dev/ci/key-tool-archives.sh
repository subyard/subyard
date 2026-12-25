#!/usr/bin/env bash
# Hosted checks only. GitHub can refuse a runner's release downloads for longer than any retry, so
# this puts the pinned age and SOPS archives beside a curl that uses them after such a refusal
# (key-tool-curl.sh). Leased guests get the same directory from dev/agent-e2e.sh.
# Usage: key-tool-archives.sh CACHE_DIR [PREFIX]
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cache="${1:?usage: key-tool-archives.sh CACHE_DIR [PREFIX]}" prefix="${2:-/usr/local}"
store="$prefix/lib/subyard-key-tool-archives"
# The installer's own pins.
# shellcheck source=/dev/null
. <(grep -E '^: "\$\{SUBYARD_(AGE|SOPS)_' "$ROOT/config/host.env")
arch="$(dpkg --print-architecture)"
age_sha="SUBYARD_AGE_SHA256_${arch^^}" sops_sha="SUBYARD_SOPS_SHA256_${arch^^}"
complete=true

verified() { sha256sum --check --status <<<"$2  $1" 2>/dev/null; }

keep() { # URL SHA256
  local file="$cache/${1##*/}"
  if ! verified "$file" "$2"; then
    : > "$file"
    curl --fail --silent --show-error --location --proto '=https' --proto-redir '=https' --tlsv1.2 \
      --retry 4 --retry-all-errors --retry-delay 10 --connect-timeout 20 --speed-limit 1024 --speed-time 120 \
      --continue-at - --output "$file" "$1" || true
  fi
  if verified "$file" "$2"; then
    sudo -n install -m 0644 "$file" "$store/"
  else
    complete=false
    printf '::warning::no verified copy of %s; only its direct download is left\n' "${1##*/}"
  fi
}

mkdir -p "$cache"
sudo -n install -d -m 0755 "$store"
keep "https://github.com/FiloSottile/age/releases/download/v$SUBYARD_AGE_VERSION/age-v$SUBYARD_AGE_VERSION-linux-$arch.tar.gz" "${!age_sha}"
keep "https://github.com/getsops/sops/releases/download/v$SUBYARD_SOPS_VERSION/sops-v$SUBYARD_SOPS_VERSION.linux.$arch" "${!sops_sha}"
sudo -n install -m 0755 "$ROOT/dev/ci/key-tool-curl.sh" "$store/curl"
sudo -n ln -sfn "$store/curl" "$prefix/bin/curl"
printf 'complete=%s\n' "$complete" >> "${GITHUB_OUTPUT:-/dev/null}"
printf 'SUBYARD_E2E_KEY_TOOL_ARCHIVES=%s\n' "$store" >> "${GITHUB_ENV:-/dev/null}"
