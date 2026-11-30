#!/bin/sh
# Report whether VS Code or another SSH session is active inside a yard.
set -eu
PROC_ROOT="${SUBYARD_PROC_ROOT:-/proc}"

target_identity() {
  if [ -n "${VSCODE_USER:-}" ]; then
    TARGET_UID="$(id -u "$VSCODE_USER" 2>/dev/null)" || return 1
    TARGET_HOME="$(getent passwd "$VSCODE_USER" 2>/dev/null | cut -d: -f6)"
  else
    TARGET_UID="$(id -u)"
    TARGET_HOME="${HOME:-}"
  fi
  [ -n "$TARGET_HOME" ]
}

root_active() { # <server-root>
  root="$1"
  for proc in "$PROC_ROOT"/[0-9]*; do
    [ -r "$proc/cmdline" ] || continue
    [ "$(stat -c %u "$proc" 2>/dev/null || true)" = "$TARGET_UID" ] || continue
    cmd="$(tr '\000' '\n' 2>/dev/null < "$proc/cmdline" || true)"
    case "$cmd" in
      *"$root/"*)
        case "$cmd" in
          *--type=extensionHost*) ROOT_ACTIVE_REASON=extensionHost; ROOT_ACTIVE_PID=${proc##*/}; return 0 ;;
          *command-shell*) ROOT_ACTIVE_REASON=command-shell; ROOT_ACTIVE_PID=${proc##*/}; return 0 ;;
        esac
        ;;
    esac
  done
  return 1
}

any_active() {
  root_active "$TARGET_HOME/.vscode-server" \
    || root_active "$TARGET_HOME/.vscode-server-insiders"
}

ssh_session_active() {
  for proc in "$PROC_ROOT"/[0-9]*; do
    comm="$(tr -d '\n' 2>/dev/null < "$proc/comm" || true)"
    case "$comm" in sshd | sshd-session) return 0 ;; esac
  done
  return 1
}

ssh_diagnostics() {
  # Never publish cmdline or environment: they can contain credentials. ss reports
  # kernel command names, PIDs and endpoints; /proc adds sshd without sockets.
  printf 'SSH guard diagnostics (at most 20 connections and 20 processes):\n'
  if ssh_session_active; then
    printf 'check_active_reason=sshd\n'
  elif target_identity && any_active; then
    printf 'check_active_reason=%s pid=%s\n' "$ROOT_ACTIVE_REASON" "$ROOT_ACTIVE_PID"
  else
    printf 'check_active_reason=no-longer-active-or-unknown\n'
  fi
  printf 'guest connections (proxy peers): local peer process\n'
  if command -v ss >/dev/null 2>&1; then
    ss -Htnp state established '( sport = :22 )' 2>/dev/null \
      | head -n 20 | cut -c 1-400
    printf 'guest listening sockets: local process\n'
    ss -Hltnp '( sport = :22 )' 2>/dev/null | head -n 20 | cut -c 1-400
  else
    printf 'ss unavailable\n'
  fi
  printf 'processes: pid command ppid uid\n'
  count=0
  for proc in "$PROC_ROOT"/[0-9]*; do
    comm="$(tr -d '\n' 2>/dev/null < "$proc/comm" || true)"
    case "$comm" in
      sshd | sshd-session)
        # stat's fields after the closing comm parenthesis begin with state, PPID.
        ppid="$(awk '{sub(/^.*\) /, ""); print $2}' "$proc/stat" 2>/dev/null || true)"
        uid="$(awk '$1 == "Uid:" {print $2}' "$proc/status" 2>/dev/null || true)"
        printf '%s %s ppid=%s uid=%s\n' "${proc##*/}" "$comm" "${ppid:-unavailable}" "${uid:-unavailable}"
        count=$((count + 1))
        [ "$count" -lt 20 ] || break
        ;;
    esac
  done
}

check_active() {
  if ! target_identity; then
    printf 'unknown\n'
  elif ssh_session_active; then
    printf 'check_active_reason=sshd\n' >&2
    printf 'active\n'
  elif any_active; then
    printf 'check_active_reason=%s pid=%s\n' "$ROOT_ACTIVE_REASON" "$ROOT_ACTIVE_PID" >&2
    printf 'active\n'
  else
    printf 'idle\n'
  fi
}

case "${1:-}" in
  diagnose-ssh) ssh_diagnostics ;;
  check-active) check_active ;;
  check-ssh)
    if ssh_session_active; then
      printf 'check_active_reason=sshd\n' >&2
      printf 'active\n'
    else
      printf 'idle\n'
    fi
    ;;
  *) printf 'usage: check-active\n' >&2; exit 2 ;;
esac
