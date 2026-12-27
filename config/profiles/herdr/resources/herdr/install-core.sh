#!/usr/bin/env bash
# Run as the development user. This is the same destination the official clients update.
set -euo pipefail
minimum="$1" generation="$2" digest="$3" mode="$4" login="$5"
bin="$HOME/.local/bin"
binary="$bin/herdr-core"
release=https://releases.herdr.dev/core

case "$(uname -m)" in
  x86_64|aarch64) machine=$(uname -m) ;;
  *) printf 'Herdr: no release for this architecture\n' >&2; exit 1 ;;
esac

version() {
  local result
  result=$("$1" --version) || return 1
  if [[ "$result" =~ ^hc\ ([0-9]+\.[0-9]+\.[0-9]+)$ ]]; then
    printf '%s\n' "${BASH_REMATCH[1]}"
  else
    printf 'Herdr: unknown executable version\n' >&2
    return 1
  fi
}

if [ -L "$binary" ] || { [ -e "$binary" ] && [ ! -x "$binary" ]; }; then
  printf 'Herdr: unsafe canonical binary path\n' >&2
  exit 1
fi
if [ -e "$bin/hc" ] || [ -L "$bin/hc" ]; then
  if [ "$(readlink "$bin/hc" || true)" != herdr-core ]; then
    printf 'Herdr: hc already exists outside Subyard ownership\n' >&2
    exit 1
  fi
fi
installed=
if [ -e "$binary" ]; then installed=$(version "$binary"); fi
if [ "$mode" = check ]; then
  [ -n "$installed" ] && [ -L "$bin/hc" ] && dpkg --compare-versions "$installed" ge "$minimum"
  exit
fi
if [ "$mode" = installed ]; then
  [ -n "$installed" ] && printf '%s\n' "$installed"
  exit
fi

target="$minimum"
# The handler streams this script behind the download helper; a direct run loads it.
# shellcheck source=scripts/lib/download.sh
declare -F subyard_download_https_atomic >/dev/null \
  || . "$(dirname "${BASH_SOURCE[0]:?a streamed script needs scripts/lib/download.sh in front of it}")/../../../../../scripts/lib/download.sh"
mkdir -p "$bin"
stage=$(mktemp -d "$bin/.herdr-release.XXXXXX")
trap 'rm -rf -- "$stage"' EXIT
if [ "$mode" = latest ]; then
  subyard_download_https_atomic --max-bytes 65536 "$release/latest.json" "$stage/latest.json"
  manifest=$(cat "$stage/latest.json")
  target=$(jq -er --argjson generation "$generation" '
    select(.generation == $generation) | .version | select(test("^[0-9]+\\.[0-9]+\\.[0-9]+$"))' <<< "$manifest") || {
      printf 'Herdr: latest release has an unsupported version or protocol generation\n' >&2
      exit 1
    }
  digest=$(jq -er --arg name "linux-$machine" '.targets[$name].sha256 | select(test("^[a-f0-9]{64}$"))' <<< "$manifest")
  if dpkg --compare-versions "$target" lt "$minimum"; then
    printf 'Herdr: latest manifest is behind the minimum verified release\n' >&2
    exit 1
  fi
fi

changed=false
if [ -z "$installed" ] || dpkg --compare-versions "$installed" lt "$target" || \
   { [ "$mode" = force ] && dpkg --compare-versions "$installed" gt "$target"; }; then
  subyard_download_https_atomic --checksum "$digest" --max-bytes 67108864 \
    "$release/$target/herdr-core-linux-$machine.tar.gz" "$stage/release.tar.gz"
  tar -xOzf "$stage/release.tar.gz" -- herdr-core > "$stage/herdr-core"
  chmod 0755 "$stage/herdr-core"
  [ "$(version "$stage/herdr-core")" = "$target" ]
  if [ -z "$installed" ]; then
    mv -T -- "$stage/herdr-core" "$binary"
  elif [ "$mode" = force ]; then
    "$login" update --from "$stage/herdr-core" --force >&2
  else
    "$login" update --from "$stage/herdr-core" >&2
  fi
  changed=true
fi
[ -L "$bin/hc" ] || ln -s herdr-core "$bin/hc"
case "$mode" in latest|force) printf '%s\n' "$changed" ;; esac
