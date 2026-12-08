#!/usr/bin/env bash
# Prints the kernel faults of this boot that a nested VM failure needs for analysis: crashed user
# processes (segfault, trap), kernel bugs and oopses, and kernel warnings. Hosted Periodic runs
# print it from a leased VM whose check failed, so a process that died in the leased VM is named.
# Read-only and bounded: the log is streamed through a filter that never copies message text. It
# prints the timestamp, the fault kind and fixed parsed fields only, for the newest MAX_LINES
# faults. A failed log read or filter prints a fixed unavailable line instead.
# Usage: kernel-faults.sh HOST, where HOST labels the level (lease).
set -uo pipefail

host="${1:-}"
[[ "$host" =~ ^[a-z][a-z0-9-]{0,31}$ ]] && [ "$#" = 1 ] \
  || { printf 'usage: kernel-faults.sh HOST (a short lowercase level label)\n' >&2; exit 2; }
MAX_LINES=40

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

# Lines are "[ seconds] message" (dmesg) or "[ seconds] host kernel: message" (journal). Output:
#   [stamp] kind=segfault comm="NAME" pid=N at=HEX error=N
#   [stamp] kind=trap comm="NAME" pid=N
#   [stamp] kind=warning cpu=N pid=N [at=SYMBOL+0xHEX/0xHEX]
#   [stamp] kind=bug
#   [stamp] kind=oops [code=HHHH] [die=N]
# A comm is the text before the bracketed PID, at most 32 printable characters, without quotes.
filter() {
  awk '
    function comm_field(text) {
      text = substr(text, 1, 32)
      gsub(/[^ -~]/, "?", text)
      gsub(/"/, "?", text)
      return "comm=\"" text "\""
    }
    function pid_of(text) { gsub(/[^0-9]/, "", text); return text }
    function hex(text) { return text ~ /^[0-9a-f]+$/ }
    {
      if (!match($0, /^\[ *[0-9]+\.[0-9]+\] /)) next
      stamp = substr($0, 1, RLENGTH - 1); message = substr($0, RLENGTH + 1)
      if (match(message, /^[^ ]+ kernel: /)) message = substr(message, RLENGTH + 1)
      fault = ""
      if (match(message, /\[[0-9]+\]: segfault at [0-9a-f]+ ip [0-9a-f]+ sp [0-9a-f]+ error [0-9a-f]+/) && RSTART > 1) {
        count = split(substr(message, RSTART, RLENGTH), field, " ")
        fault = "kind=segfault " comm_field(substr(message, 1, RSTART - 1)) " pid=" pid_of(field[1]) \
          " at=" field[4] " error=" field[count]
      } else if (message ~ /^traps: / && match(substr(message, 8), /\[[0-9]+\] /) && RSTART > 1) {
        rest = substr(message, 8)
        fault = "kind=trap " comm_field(substr(rest, 1, RSTART - 1)) " pid=" pid_of(substr(rest, RSTART, RLENGTH))
      } else if (match(message, /^WARNING: CPU: [0-9]+ PID: [0-9]+/)) {
        split(substr(message, 1, RLENGTH), field, " ")
        fault = "kind=warning cpu=" field[3] " pid=" field[5]
        count = split(substr(message, RLENGTH + 1), field, " ")
        for (i = 2; i <= count; i++) {
          token = field[i]; sub(/,$/, "", token)
          if (field[1] == "at" && token ~ /^[A-Za-z0-9_.]+\+0x[0-9a-f]+\/0x[0-9a-f]+$/) { fault = fault " at=" token; break }
        }
      } else if (message ~ /^BUG: /) {
        fault = "kind=bug"
      } else if (message ~ /^Oops: /) {
        fault = "kind=oops"
        count = split(message, field, " ")
        for (i = 2; i <= count; i++) {
          if (length(field[i]) == 4 && hex(field[i]) && code == "") { code = field[i]; fault = fault " code=" code }
          else if (field[i] ~ /^\[#[0-9]+\]$/) { fault = fault " die=" substr(field[i], 3, length(field[i]) - 3); break }
        }
        code = ""
      }
      if (fault != "") print stamp " " fault
    }'
}

if ! faults="$(kernel_log </dev/null 2>/dev/null | filter | tail -n "$MAX_LINES")"; then
  printf 'kernel-faults host=%s: unavailable\n' "$host"
  exit 0
fi
if [ -z "$faults" ]; then
  printf 'kernel-faults host=%s: none\n' "$host"
  exit 0
fi
while IFS= read -r line; do
  printf 'kernel-faults host=%s: %s\n' "$host" "$line"
done <<<"$faults"
