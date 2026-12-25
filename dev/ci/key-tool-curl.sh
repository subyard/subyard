#!/usr/bin/env bash
# The curl of hosted runners and their leased guests (key-tool-archives.sh). The real curl always
# runs first, so the download stays tested. Only when GitHub refuses an age or SOPS archive does the
# stored copy take its place; the installer checks its pinned SHA-256 like any other download.
set -uo pipefail
real="${SUBYARD_E2E_REAL_CURL:-/usr/bin/curl}"
url='' output='' report=0 previous='' result=0
for argument in "$@"; do
  case "$previous" in -o|--output) output="$argument" ;; -w|--write-out) report=1 ;; esac
  case "$argument" in
    https://github.com/FiloSottile/age/releases/download/*|https://github.com/getsops/sops/releases/download/*) url="$argument" ;;
  esac
  previous="$argument"
done
stored="$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")/${url##*/}"
[ -n "$url" ] && [ -n "$output" ] && [ -f "$stored" ] || exec "$real" "$@"
# The installer's own write-out is this one; earlier releases have none.
http="$("$real" "$@" --write-out '%{http_code}')" || result=$?
case "$result:$http" in
  22:403|22:429|22:5??)
    printf 'key-tool-curl: HTTP %s for %s; using the stored copy\n' "$http" "$url" >&2
    cp -- "$stored" "$output" || exit 23
    http=200 result=0 ;;
esac
[ "$report" = 0 ] || printf '%s' "$http"
exit "$result"
