#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=tests/helpers/test-lib.sh
. "$ROOT/tests/helpers/test-lib.sh"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/subyard-vscode-remote-maintenance.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

export HOME="$TMP/home" SUBYARD_PROC_ROOT="$TMP/proc"
mkdir -p "$HOME/.vscode-server" "$SUBYARD_PROC_ROOT"
out="$(sh "$ROOT/scripts/vscode-remote-maintenance.sh" check-active)"
[ "$out" = idle ] || fail "idle VS Code state was $out"

mkdir "$SUBYARD_PROC_ROOT/123"
printf '%s\0%s\0' "$HOME/.vscode-server/server" '--type=extensionHost' \
  > "$SUBYARD_PROC_ROOT/123/cmdline"
: > "$SUBYARD_PROC_ROOT/123/comm"
out="$(sh "$ROOT/scripts/vscode-remote-maintenance.sh" check-active)"
[ "$out" = active ] || fail "active VS Code state was $out"

out="$(VSCODE_USER=missing-user sh "$ROOT/scripts/vscode-remote-maintenance.sh" check-active)"
[ "$out" = unknown ] || fail "missing VS Code user was reported as $out"
out="$(VSCODE_USER=missing-user sh "$ROOT/scripts/vscode-remote-maintenance.sh" check-ssh)"
[ "$out" = idle ] || fail "SSH-only probe included a background editor or required a user"
for process in sshd sshd-session; do
  printf '%s\n' "$process" > "$SUBYARD_PROC_ROOT/123/comm"
  out="$(VSCODE_USER=missing-user sh "$ROOT/scripts/vscode-remote-maintenance.sh" check-ssh 2> "$TMP/reason")"
  [ "$out" = active ] || fail "SSH-only probe missed $process without the developer account"
  grep -Fxq 'check_active_reason=sshd' "$TMP/reason" || fail 'original SSH check reason missing'
  out="$(VSCODE_USER=missing-user sh "$ROOT/scripts/vscode-remote-maintenance.sh" check-active)"
  [ "$out" = unknown ] || fail "SSH-only action changed check-active's missing-user protocol"
done
# Diagnostics expose endpoints and kernel command names, never process arguments.
mkdir -p "$TMP/bin"
cat > "$TMP/bin/ss" <<'SH'
#!/bin/sh
printf '%s\n' "$*" >> "$MOCK_SS_ARGS"
kind=connection
case "$*" in *-Hltnp*) kind=listener ;; esac
i=0
while [ "$i" -lt 5000 ]; do
  if [ "$kind" = listener ]; then
    printf 'LISTEN 0 128 0.0.0.0:22 users:(("sshd",pid=1,fd=3))\n'
  else
    printf '0 0 192.0.2.1:22 192.0.2.45:54321 users:(("sshd",pid=123,fd=4))\n'
  fi
  i=$((i + 1))
done
SH
chmod +x "$TMP/bin/ss"
printf '123 (sshd-session) S 42 0 0 0\n' > "$SUBYARD_PROC_ROOT/123/stat"
printf 'Uid:\t1001\t1001\t1001\t1001\n' > "$SUBYARD_PROC_ROOT/123/status"
printf 'ssh --password=secret-canary\0'  > "$SUBYARD_PROC_ROOT/123/cmdline"
for number in $(seq 124 150); do
  mkdir "$SUBYARD_PROC_ROOT/$number"
  printf 'sshd\n' > "$SUBYARD_PROC_ROOT/$number/comm"
done
export MOCK_SS_ARGS="$TMP/ss.args"
PATH="$TMP/bin:$PATH" bash -o pipefail "$ROOT/scripts/vscode-remote-maintenance.sh" diagnose-ssh > "$TMP/diagnostics"
grep -Fq '192.0.2.45:54321 users:(("sshd",pid=123,fd=4))' "$TMP/diagnostics" \
  || fail 'SSH diagnostics omitted peer, PID or command'
grep -Fxq '123 sshd-session ppid=42 uid=1001' "$TMP/diagnostics" || fail 'SSH diagnostics omitted socketless sshd process'
[ "$(grep -c '^0 0 ' "$TMP/diagnostics")" = 20 ] || fail 'SSH connection diagnostics were not bounded'
[ "$(grep -Ec '^[0-9]+ sshd' "$TMP/diagnostics")" = 20 ] || fail 'SSH process diagnostics were not bounded'
! grep -Fq secret-canary "$TMP/diagnostics" || fail 'SSH diagnostics exposed command arguments'
grep -Fxq -- '-Htnp state established ( sport = :22 )' "$MOCK_SS_ARGS" \
  || fail 'SSH diagnostics did not restrict sockets to established SSH connections'
grep -Fq 'LISTEN 0 128 0.0.0.0:22' "$TMP/diagnostics" || fail 'SSH listener diagnostics missing'
[ "$(grep -c '^LISTEN ' "$TMP/diagnostics")" = 20 ] || fail 'SSH listener diagnostics were not bounded'
# Remove only the fake process identities; retain their fixtures and editor command.
for number in $(seq 123 150); do : > "$SUBYARD_PROC_ROOT/$number/comm"; done
for reason in extensionHost command-shell; do
  printf '%s\0%s\0' "$HOME/.vscode-server/server" "--type=$reason" > "$SUBYARD_PROC_ROOT/123/cmdline"
  PATH="$TMP/bin:$PATH" bash -o pipefail "$ROOT/scripts/vscode-remote-maintenance.sh" diagnose-ssh > "$TMP/diagnostics"
  out="$(sh "$ROOT/scripts/vscode-remote-maintenance.sh" check-active 2> "$TMP/reason")"
  [ "$out" = active ] || fail 'VS Code observation protocol changed'
  grep -Fxq "check_active_reason=$reason pid=123" "$TMP/reason" || fail 'original VS Code check reason missing'
done
if sh "$ROOT/scripts/vscode-remote-maintenance.sh" sync >/dev/null 2>&1; then
  fail "retired extension-sync action is still accepted"
fi

printf 'ok: VS Code session probe distinguishes idle, active and unknown states\n'
