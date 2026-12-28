#!/usr/bin/env bash
# Teardown permits unfinished/unreachable guests, but protects proven SSH sessions.
# shellcheck source=scripts/lib/ssh-listener.sh
. "$SCRIPT_DIR/lib/ssh-listener.sh"
# shellcheck source=scripts/lib-power.sh
. "$SCRIPT_DIR/lib-power.sh"

teardown_ssh_state() {
  ssh_listener_command exec "$SSH_LISTENER_INSTANCE" "${SSH_LISTENER_PROJECT[@]}" -- \
    sh -s -- check-ssh < "$SCRIPT_DIR/vscode-remote-maintenance.sh" 2>/dev/null || printf 'unavailable\n'
}

teardown_session_guard() {
  [ "${have_incus:-0}" = 1 ] || return 0
  local instance="$1" capture_rc=0 result paused="" state
  state="$(incus_instance_state "$INCUS_PROJECT" "$instance" 5s)" \
    || incus_unread "the state of yard instance '$instance'"
  [ "$state" = RUNNING ] || return 0
  ssh_listener_capture "$instance" 5s || capture_rc=$?
  case "$capture_rc" in
    0) ;;
    1) return 0 ;;
    2) die "cannot safely fence new SSH sessions before teardown: ssh.service KillMode must be process" ;;
    *) die "could not inspect the yard SSH listener before teardown" ;;
  esac
  TEARDOWN_SESSION_PROFILES=""
  teardown_session_restore() {
    ! ssh_listener_gone || return 0
    ssh_listener_restore || printf 'could not restore the yard SSH listener after the teardown stopped; restart the yard to reach it by SSH\n' >&2
    [ -z "$TEARDOWN_SESSION_PROFILES" ] || "$SCRIPT_DIR/profile-services.sh" --resume "$TEARDOWN_SESSION_PROFILES" || true
  }
  trap teardown_session_restore EXIT
  ssh_listener_fence || die "could not fence new SSH sessions before teardown"
  # A failed first init can already have installed owner services, so every
  # installed one is paused. In a guest init never provisioned, an owner whose
  # state lives only in the guest has nothing to pause there.
  if power_guest_never_provisioned "$INCUS_PROJECT" "$instance"; then
    export SUBYARD_GUEST_NEVER_PROVISIONED=1
  fi
  paused="$("$SCRIPT_DIR/profile-services.sh" --pause)" || die "could not pause profile owner services before teardown"
  TEARDOWN_SESSION_PROFILES="$paused"
  # The same all-user SSH probe works before the developer account exists.
  result="$(teardown_ssh_state)"
  if [ -n "$paused" ]; then
    for _ in {1..10}; do
      [ "$result" = active ] || break
      sleep 0.2
      result="$(teardown_ssh_state)"
    done
  fi
  [ "$result" != active ] || die "VS Code Remote-SSH, the SSH agent forwarder or another SSH session is still connected to yard instance '$instance' — if the SSH agent is unlocked, run '$(yard_cmd_hint) ssh-agent lock'; close every remote window (File > Close Remote Connection) and shell, then retry teardown; with no open window, an idle multiplexed connection of a 'yard remote add' controller closes itself within 60 s after its last command, so wait and retry"
}

# Removes every profile owner service. A removed owner has nothing to resume, so
# each one leaves the resume list as soon as its removal is reported: when this or
# a later teardown step fails or is interrupted, only paused owners still installed resume.
teardown_remove_profiles() {
  local line rc=1
  while IFS= read -r line; do
    case "$line" in
      --exit=*) rc="${line#--exit=}" ;;
      *) teardown_forget_profile "$line" ;;
    esac
  done < <(status=0; "$SCRIPT_DIR/profile-services.sh" --remove || status=$?; printf -- '--exit=%s\n' "$status")
  return "$rc"
}

teardown_forget_profile() {
  local name remaining=""
  for name in ${TEARDOWN_SESSION_PROFILES:-}; do
    [ "$name" = "$1" ] || remaining="${remaining:+$remaining }$name"
  done
  TEARDOWN_SESSION_PROFILES="$remaining"
}
