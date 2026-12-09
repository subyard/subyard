#!/usr/bin/env bash
# Prints the kernel faults of this boot that a nested VM failure needs for analysis: crashed user
# processes (segfault, trap), kernel bugs and oopses, and kernel warnings. Hosted Periodic runs
# print it from a leased VM whose check failed, so a process that died in the leased VM is named.
# Read-only and bounded: the log is streamed through a filter that never copies message text. It
# prints the timestamp, the fault kind and fixed parsed fields only, at most RECORD_BYTES per
# fault, for the newest MAX_LINES faults. A failed log read or filter prints a fixed unavailable
# line instead.
# Usage: kernel-faults.sh HOST, where HOST labels the level (lease).
set -uo pipefail

host="${1:-}"
[[ "$host" =~ ^[a-z][a-z0-9-]{0,31}$ ]] && [ "$#" = 1 ] \
  || { printf 'usage: kernel-faults.sh HOST (a short lowercase level label)\n' >&2; exit 2; }
MAX_LINES=40
RECORD_BYTES=200
SYMBOL_BYTES=96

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

# Lines are "[ seconds] message" (dmesg) or "[ seconds] host kernel: message" (journal). Output,
# each record cut to RECORD_BYTES:
#   [stamp] kind=segfault comm="NAME" pid=N at=HEX error=N
#   [stamp] kind=trap comm="NAME" pid=N
#   [stamp] kind=warning cpu=N pid=N [at=SYMBOL+0xHEX/0xHEX]
#   [stamp] kind=bug
#   [stamp] kind=oops [code=HHHH] [die=N]
# A segfault or trap is printed only in the kernel's own format: the message starts with the task
# name, 1 to 15 characters (TASK_COMM_LEN - 1), then the bracketed PID right before ": segfault at"
# or " trap". The name is printed only when it is entirely in [A-Za-z0-9_ #./:-]; otherwise the
# record keeps its kind, PID and address fields without it.
filter() {
  awk -v record_bytes="$RECORD_BYTES" -v symbol_bytes="$SYMBOL_BYTES" '
    function task(text, start) { # the bracketed PID at start ends the task name
      comm = substr(text, 1, start - 1); pid = substr(text, start + 1, index(substr(text, start), "]") - 2)
      if (length(comm) < 1 || length(comm) > 15) return 0
      name = comm ~ /^[A-Za-z0-9_ #.\/:-]+$/ ? " comm=\"" comm "\"" : ""
      return 1
    }
    function hex(text) { return text ~ /^[0-9a-f]+$/ }
    {
      if (!match($0, /^\[ *[0-9]+\.[0-9]+\] /)) next
      stamp = substr($0, 1, RLENGTH - 1); message = substr($0, RLENGTH + 1)
      if (match(message, /^[^ ]+ kernel: /)) message = substr(message, RLENGTH + 1)
      fault = ""
      if (match(message, /\[[0-9]+\]: segfault at [0-9a-f]+ ip [0-9a-f]+ sp [0-9a-f]+ error [0-9a-f]+/)) {
        split(substr(message, RSTART + index(substr(message, RSTART), "]") + 1, RLENGTH), field, " ")
        if (task(message, RSTART))
          fault = "kind=segfault" name " pid=" pid " at=" field[3] " error=" field[9]
      } else if (message ~ /^traps: / && match(substr(message, 8), /\[[0-9]+\] (trap |general protection fault)/)) {
        if (task(substr(message, 8), RSTART)) fault = "kind=trap" name " pid=" pid
      } else if (match(message, /^WARNING: CPU: [0-9]+ PID: [0-9]+/)) {
        split(substr(message, 1, RLENGTH), field, " ")
        fault = "kind=warning cpu=" field[3] " pid=" field[5]
        count = split(substr(message, RLENGTH + 1), field, " ")
        for (i = 2; i <= count; i++) {
          token = field[i]; sub(/,$/, "", token)
          if (field[1] == "at" && token ~ /^[A-Za-z0-9_.]+\+0x[0-9a-f]+\/0x[0-9a-f]+$/) {
            fault = fault " at=" substr(token, 1, symbol_bytes); break
          }
        }
      } else if (message ~ /^BUG: /) {
        fault = "kind=bug"
      } else if (message ~ /^Oops: /) {
        fault = "kind=oops"
        count = split(message, field, " ")
        code = ""
        for (i = 2; i <= count; i++) {
          if (length(field[i]) == 4 && hex(field[i]) && code == "") { code = field[i]; fault = fault " code=" code }
          else if (field[i] ~ /^\[#[0-9]+\]$/) { fault = fault " die=" substr(field[i], 3, length(field[i]) - 3); break }
        }
      }
      if (fault != "") print substr(stamp " " fault, 1, record_bytes)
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
