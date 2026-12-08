#!/usr/bin/env bash
# Prints the kernel faults of this boot that a nested VM failure needs for analysis: crashed user
# processes (segfault at, traps:), kernel bugs and oopses, and kernel warnings. Hosted Periodic
# runs print it from a leased VM whose check failed, so a process that died in the leased VM is
# named. Read-only and bounded: the newest MAX_LINES matching lines, each cut to LINE_BYTES.
# Usage: kernel-faults.sh HOST, where HOST labels the level (lease).
set -uo pipefail

host="${1:-}"
[[ "$host" =~ ^[a-z][a-z0-9-]{0,31}$ ]] && [ "$#" = 1 ] \
  || { printf 'usage: kernel-faults.sh HOST (a short lowercase level label)\n' >&2; exit 2; }
MAX_LINES=40
LINE_BYTES=300
PATTERN='segfault at|traps:|BUG:|Oops|WARNING:'

kernel_log() {
  # SUBYARD_KERNEL_FAULTS_LOG exists only so host-free tests can use a fixture kernel log.
  if [ -n "${SUBYARD_KERNEL_FAULTS_LOG:-}" ]; then
    cat -- "$SUBYARD_KERNEL_FAULTS_LOG"
  elif command -v journalctl >/dev/null 2>&1; then
    journalctl -k -b --no-pager -o short-monotonic
  else
    dmesg
  fi
}

if ! log="$(timeout 30 bash -c "$(declare -f kernel_log); kernel_log" </dev/null 2>/dev/null)"; then
  printf 'kernel-faults host=%s: unavailable\n' "$host"
  exit 0
fi
faults="$(grep -E -- "$PATTERN" <<<"$log" | tail -n "$MAX_LINES" | cut -c "1-$LINE_BYTES")"
if [ -z "$faults" ]; then
  printf 'kernel-faults host=%s: none\n' "$host"
  exit 0
fi
while IFS= read -r line; do
  printf 'kernel-faults host=%s: %s\n' "$host" "$line"
done <<<"$faults"
