#!/usr/bin/env bash
# Prints the kernel faults of this boot that a nested VM failure needs for analysis: crashed user
# processes (segfault, trap), kernel bugs and oopses, and kernel warnings. Hosted Periodic runs
# print it from a leased VM whose check failed, so a process that died in the leased VM is named.
# Read-only and bounded: the log is streamed through the filter, which keeps only the fault
# signature at the start of a kernel message, in a fixed character set, and the newest MAX_LINES
# matches cut to LINE_BYTES. Other kernel records are never printed.
# Usage: kernel-faults.sh HOST, where HOST labels the level (lease).
set -uo pipefail

host="${1:-}"
[[ "$host" =~ ^[a-z][a-z0-9-]{0,31}$ ]] && [ "$#" = 1 ] \
  || { printf 'usage: kernel-faults.sh HOST (a short lowercase level label)\n' >&2; exit 2; }
MAX_LINES=40
LINE_BYTES=300

kernel_log() {
  # SUBYARD_KERNEL_FAULTS_LOG exists only so host-free tests can use a fixture kernel log.
  if [ -n "${SUBYARD_KERNEL_FAULTS_LOG:-}" ]; then
    cat -- "$SUBYARD_KERNEL_FAULTS_LOG"
  elif command -v journalctl >/dev/null 2>&1; then
    timeout 30 journalctl -k -b --no-pager -o short-monotonic
  else
    timeout 30 dmesg
  fi
}

# Lines are "[ seconds] message" (dmesg) or "[ seconds] host kernel: message" (journal).
filter() {
  awk -v max_bytes="$LINE_BYTES" '
    {
      if (!match($0, /^\[ *[0-9]+\.[0-9]+\] /)) next
      stamp = substr($0, 1, RLENGTH - 1); message = substr($0, RLENGTH + 1)
      if (match(message, /^[^ ]+ kernel: /)) message = substr(message, RLENGTH + 1)
      fault = ""
      if (match(message, /^[^][ ]+\[[0-9]+\]: segfault at [0-9a-f]+ ip [0-9a-f]+ sp [0-9a-f]+ error [0-9a-f]+/) ||
          match(message, /^traps: [^][ ]+\[[0-9]+\] [a-z ]+ ip:[0-9a-f]+ sp:[0-9a-f]+ error:[0-9a-f]+/)) {
        fault = substr(message, 1, RLENGTH)
      } else if (message ~ /^(BUG: |Oops: |WARNING: CPU: [0-9]+ PID: [0-9]+ at )/ &&
                 message ~ /^[][A-Za-z0-9 _:,.#!()\/+<>-]+$/) {
        fault = message
      }
      if (fault != "") print substr(stamp " " fault, 1, max_bytes)
    }'
}

faults="$(kernel_log </dev/null 2>/dev/null | filter | tail -n "$MAX_LINES"; exit "${PIPESTATUS[0]}")" || {
  printf 'kernel-faults host=%s: unavailable\n' "$host"
  exit 0
}
if [ -z "$faults" ]; then
  printf 'kernel-faults host=%s: none\n' "$host"
  exit 0
fi
while IFS= read -r line; do
  printf 'kernel-faults host=%s: %s\n' "$host" "$line"
done <<<"$faults"
