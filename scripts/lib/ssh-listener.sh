#!/usr/bin/env bash
# Capture and fence only the SSH listener; established sessions survive.
# Callers own unavailable-guest policy, profile services and EXIT recovery.
# shellcheck disable=SC2016
SSH_LISTENER_RESTORE_NEEDED=0

ssh_listener_command() {
  if [ -n "$SSH_LISTENER_DEADLINE" ]; then
    timeout "$SSH_LISTENER_DEADLINE" incus "$@"
  else
    incus "$@"
  fi
}

ssh_listener_capture() {
  # 1: unavailable, 2: unsupported KillMode, 3: malformed observation.
  SSH_LISTENER_INSTANCE="$1"
  SSH_LISTENER_PROJECT=("${PROJ[@]}")
  SSH_LISTENER_DEADLINE="${2:-}"
  SSH_LISTENER_RESTORE_NEEDED=0
  local snapshot rest
  snapshot="$(ssh_listener_command exec "$SSH_LISTENER_INSTANCE" "${SSH_LISTENER_PROJECT[@]}" -- sh -eu -c '
    service=0; socket=0
    if systemctl is-active --quiet ssh; then service=1; fi
    if systemctl is-active --quiet ssh.socket; then socket=1; fi
    if [ "$service" = 1 ] && [ "$(systemctl show ssh --property=KillMode --value)" != process ]; then
      printf "unsupported\n"; exit 0
    fi
    printf "snapshot:%s:%s\n" "$service" "$socket"
  ' 2>/dev/null)" || return 1
  case "$snapshot" in
    snapshot:[01]:[01])
      rest="${snapshot#snapshot:}"
      SSH_LISTENER_SERVICE="${rest%%:*}"
      SSH_LISTENER_SOCKET="${rest##*:}"
      ;;
    unsupported) return 2 ;;
    *) return 3 ;;
  esac
}

ssh_listener_fence() {
  # Arm recovery before stopping either listener, including partial failure.
  SSH_LISTENER_RESTORE_NEEDED=1
  ssh_listener_command exec "$SSH_LISTENER_INSTANCE" "${SSH_LISTENER_PROJECT[@]}" \
    --env SERVICE="$SSH_LISTENER_SERVICE" --env SOCKET="$SSH_LISTENER_SOCKET" -- sh -eu -c '
      [ "$SOCKET" = 0 ] || systemctl stop ssh.socket
      [ "$SERVICE" = 0 ] || systemctl stop ssh
    ' >/dev/null 2>&1
}

# Whether a successful read shows no running yard. An unknown state is not gone: the captured
# listeners start again, which changes nothing when they run and cannot reach a stopped yard.
ssh_listener_gone() {
  local state
  # SSH_LISTENER_PROJECT is (--project NAME); incus_instance_state comes from lib-power.sh.
  state="$(incus_instance_state "${SSH_LISTENER_PROJECT[1]}" "$SSH_LISTENER_INSTANCE" "$SSH_LISTENER_DEADLINE" 2>/dev/null)" \
    && [ "$state" != RUNNING ]
}

ssh_listener_restore() {
  [ "$SSH_LISTENER_RESTORE_NEEDED" = 1 ] || return 0
  if ssh_listener_gone || [ "$SSH_LISTENER_SERVICE:$SSH_LISTENER_SOCKET" = 0:0 ]; then
    SSH_LISTENER_RESTORE_NEEDED=0
    return 0
  fi
  ssh_listener_command exec "$SSH_LISTENER_INSTANCE" "${SSH_LISTENER_PROJECT[@]}" \
    --env SERVICE="$SSH_LISTENER_SERVICE" --env SOCKET="$SSH_LISTENER_SOCKET" -- sh -eu -c '
      [ "$SOCKET" = 0 ] || systemctl start ssh.socket
      [ "$SERVICE" = 0 ] || systemctl start ssh
    ' >/dev/null 2>&1 || return 1
  SSH_LISTENER_RESTORE_NEEDED=0
}

ssh_listener_diagnostics() {
  # Best effort: diagnostics must neither hang shutdown refusal nor replace it.
  printf 'SSH guard host clients: local peer process\n' >&2
  # Guest peers are proxies. The host destination port identifies actual clients.
  if ! timeout --kill-after=1s 5s ss -Htnp state established "( dst 127.0.0.1 and dport = :$SSH_PORT )" 2>/dev/null \
      | LC_ALL=C tr -cd '\11\12\40-\176' | { head -n 20 && cat >/dev/null; } | cut -c 1-400 >&2; then
    printf 'SSH guard host diagnostics unavailable or incomplete\n' >&2
  fi
  if ! timeout --kill-after=1s 5s incus exec "$SSH_LISTENER_INSTANCE" "${SSH_LISTENER_PROJECT[@]}" \
      --env VSCODE_USER="${DEV_USER:-dev}" -- sh -s -- diagnose-ssh < "$SCRIPT_DIR/vscode-remote-maintenance.sh" 2>/dev/null \
      | LC_ALL=C tr -cd '\11\12\40-\176' | { head -c 12288 && cat >/dev/null; } >&2; then
    printf 'SSH guard diagnostics unavailable or incomplete\n' >&2
  fi
}
