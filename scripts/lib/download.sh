#!/usr/bin/env bash
# download.sh — the only downloader of product scripts, on the host and in a guest.
# A guest script gets this file in front of its own text or, as a profile hook, beside it.

[ -n "${SUBYARD_DOWNLOAD_SOURCED:-}" ] && return 0
SUBYARD_DOWNLOAD_SOURCED=1

_subyard_download_retryable() {
  local curl_status="${1:?curl status is required}" http_status="${2:-000}"
  if [ "$curl_status" -eq 22 ]; then
    case "$http_status" in
      # GitHub refuses a busy address with 403 for a minute or more.
      403 | 408 | 425 | 429 | 5??) return 0 ;;
      *) return 1 ;;
    esac
  fi
  case "$curl_status" in
    # Proxy/host lookup, connection/TLS handshake, partial transfer, timeout, refused resume,
    # empty reply, send/receive and HTTP/2 stream failures are safe to retry.
    5 | 6 | 7 | 16 | 18 | 28 | 33 | 35 | 52 | 55 | 56 | 92) return 0 ;;
    *) return 1 ;;
  esac
}

# subyard_download_https_atomic [--checksum HEX] [--max-bytes N] URL DESTINATION [MODE [OWNER GROUP]]
# Without a checksum the file is small: every attempt fetches it whole within a minute.
# With one (SHA-256, or SHA-1 where the publisher has no other) it may be large: only a stall of two
# minutes ends an attempt, and the next one continues the partial file.
# Returns 1 when the download failed, 2 when it was refused and 3 when the checksum is wrong.
subyard_download_https_atomic() (
  refuse() { printf 'Subyard: download refused: %s\n' "$1" >&2; exit 2; }
  checksum='' tool='' curl_size=() curl_limit=(--max-time 60)
  while :; do
    case "${1:-}" in
      --checksum)
        checksum="${2:-}" curl_limit=(--speed-limit 1024 --speed-time 120 --continue-at -)
        case "${#checksum}" in 64) tool=sha256sum ;; 40) tool=sha1sum ;; *) refuse 'the checksum is not valid' ;; esac ;;
      --max-bytes) curl_size=(--max-filesize "${2:-}") ;;
      *) break ;;
    esac
    shift 2 || refuse "$1 has no value"
  done
  url="${1:-}" destination="${2:-}" mode="${3:-0644}" owner="${4:-}" group="${5:-}"
  # Messages name the URL without a query, which can carry a credential.
  shown="${url%%[?#]*}" authority="${url#*:}"
  authority="${authority#"${authority%%[!/]*}"}"
  case "${authority%%[/?#]*}" in *@*) refuse 'the URL contains credentials' ;; esac
  case "$url" in https://*) ;; *) refuse "$shown is not an https:// URL" ;; esac
  case "$destination" in /*) ;; *) refuse 'the destination is not an absolute path' ;; esac
  case "$mode" in [0-7][0-7][0-7] | [0-7][0-7][0-7][0-7]) ;; *) refuse 'the file mode is not valid' ;; esac
  command -v curl >/dev/null 2>&1 || refuse "curl is missing; install it to download $shown"

  temporary="$(mktemp "$(dirname -- "$destination")/.$(basename -- "$destination").tmp.XXXXXX")" || exit 1
  trap 'rm -f -- "$temporary"' EXIT
  verified() { [ -z "$checksum" ] || printf '%s  %s\n' "$checksum" "$temporary" | "$tool" --check --status; }
  restarted=''
  # The pauses outlast a refusal or an outage of two minutes, and any Retry-After within them.
  for pause in 5 15 40 60 0; do
    status=0 resumed=''
    [ ! -s "$temporary" ] || resumed=yes
    http="$(curl --fail --silent --show-error --location --max-redirs 5 \
      --proto '=https' --proto-redir '=https' --tlsv1.2 --connect-timeout 20 "${curl_limit[@]}" "${curl_size[@]}" \
      --output "$temporary" --write-out '%{http_code}' "$url")" || status=$?
    # An empty file is an incomplete download.
    [ "$status" -ne 0 ] || [ -s "$temporary" ] || status=52
    if [ "$status" -ne 0 ]; then
      reason="curl exit $status, HTTP ${http:-000}"
      [ "$pause" -ne 0 ] && _subyard_download_retryable "$status" "$http" || break
      # Without a checksum, or when the server cannot continue a file, start again.
      [ -n "$checksum" ] && [ "$status" -ne 33 ] || : > "$temporary"
    elif verified; then
      break
    elif [ -n "$resumed" ] && [ -z "$restarted" ] && [ "$pause" -ne 0 ]; then
      # The file may have changed between two parts; fetch it whole once.
      restarted=yes reason='wrong checksum of a continued file'
      : > "$temporary"
    else
      printf 'Subyard: wrong checksum of %s; the file was discarded. Run the command again and report it if it repeats\n' "$shown" >&2
      exit 3
    fi
    printf 'Subyard: download failed (%s): %s; retrying in %ss\n' "$reason" "$shown" "$pause" >&2
    sleep "$pause" || exit 1
  done
  if [ "$status" -ne 0 ]; then
    hint='check the network and proxy, then run the command again'
    case "$status:$http" in
      22:404 | 22:410) hint='the server no longer has this file; update Subyard or report it' ;;
      1:*) hint='the server redirected to an address that is not https://; report it' ;;
      63:*) hint='the file is larger than allowed; report it' ;;
      23:*) hint='check the free disk space, then run the command again' ;;
    esac
    printf 'Subyard: could not download %s (%s); %s\n' "$shown" "$reason" "$hint" >&2
    exit 1
  fi
  chmod "$mode" "$temporary" && { [ -z "$owner" ] || chown "$owner:$group" "$temporary"; } \
    && mv -fT -- "$temporary" "$destination" || exit 1
)
