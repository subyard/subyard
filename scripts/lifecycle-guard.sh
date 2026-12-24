#!/usr/bin/env bash
# Physical start/stop boundary. Go owns parsing, desired state and the transaction.
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/lib/engine-context.sh
. "$SCRIPT_DIR/lib/engine-context.sh"
subyard_require_engine_context
# shellcheck source=scripts/lib/ui.sh
. "$SCRIPT_DIR/lib/ui.sh"
# shellcheck source=scripts/lib-power.sh
. "$SCRIPT_DIR/lib-power.sh"
# shellcheck source=scripts/lib/host.sh
. "$SCRIPT_DIR/lib/host.sh"
# shellcheck source=scripts/lib/ssh-listener.sh
. "$SCRIPT_DIR/lib/ssh-listener.sh"
# shellcheck disable=SC2034 # read by lib-power.sh diagnostics
POWER_NM_GUARD_COMMAND="yard start"
INCUS_PROJECT="${INCUS_PROJECT:-subyard}"
YARD_INSTANCE_NAME="${YARD_INSTANCE_NAME:-yard}"
DEV_USER="${DEV_USER:-dev}"
SSH_HOST="${SSH_HOST:-yard}"
PROJ=(--project "$INCUS_PROJECT")

action="${1:-}"; shift || true
force=0 reconcile=0 publication_retry=0 interrupt_sessions=0
for a in "$@"; do
  case "$a" in
    --force) force=1 ;;
    --interrupt-sessions) interrupt_sessions=1 ;;
    --reconcile) reconcile=1 ;;
    --publication-retry-only) publication_retry=1 ;;
    -*) die "unknown option '$a'" ;;
    *) ;;
  esac
done
[ "$force" = 0 ] || [ "$action" = stop ] || die "--force is only valid with stop"
# A restart the operator approved in a plan still fences and probes, but reports live sessions.
[ "$interrupt_sessions" = 0 ] || { [ "$action" = stop ] && [ "$force" = 0 ] && [ "$reconcile" = 0 ]; } \
  || die "--interrupt-sessions needs an ordinary stop"
[ "$reconcile" = 0 ] || case "$action" in start | stop) ;; *) die "--reconcile needs start or stop" ;; esac

incus_preflight "$action"
incus info "$YARD_INSTANCE_NAME" "${PROJ[@]}" >/dev/null 2>&1 \
  || die "instance '$YARD_INSTANCE_NAME' missing — run '$(yard_cmd_hint) init' first"

state() { power_state "$INCUS_PROJECT" "$YARD_INSTANCE_NAME"; }
BRIDGE="${INCUS_BRIDGE:-${INCUS_NETWORK:-incusbr0}}"
if [ "$publication_retry" = 1 ]; then
  [ "$action" = start ] && [ "$force" = 0 ] && [ "$reconcile" = 0 ] || die 'publication retry needs ordinary start'
  # Without the operation's root authorization, never stop a started yard at a password prompt.
  noninteractive=(-n)
  [ "${SUBYARD_SUDO_PREAUTHORIZED:-0}" != 1 ] || noninteractive=()
  sudo ${noninteractive[@]+"${noninteractive[@]}"} systemctl start --no-block subyard-power-reconcile.service
  exit
fi


# A container stop cannot gracefully close desktop windows or SSH shells. Refuse to cross an active
# session after closing the SSH listener to new connections.
# A guest that init never provisioned may lack the developer account; it gets
# the all-user SSH session check that teardown uses before that account exists.
NEVER_PROVISIONED=0
vscode_remote_state() {
  local result line observed=unknown reason=
  local -a probe=(--env VSCODE_USER="$DEV_USER" -- sh -s -- check-active)
  [ "$NEVER_PROVISIONED" = 0 ] || probe=(-- sh -s -- check-ssh)
  if result="$(incus exec "$YARD_INSTANCE_NAME" "${PROJ[@]}" "${probe[@]}" \
      < "$SCRIPT_DIR/vscode-remote-maintenance.sh" 2>&1)"; then
    # Preserve the reason from this exact observation, even if it disappears
    # before a refused stop collects its detailed socket/process snapshot.
    while IFS= read -r line; do
      case "$line" in active | idle | unknown) observed="$line" ;; esac
      if [[ "$line" =~ ^check_active_reason=(sshd|extensionHost\ pid=[0-9]+|command-shell\ pid=[0-9]+)$ ]]; then
        reason="$line"
      fi
    done <<< "$result"
    printf '%s|%s\n' "$observed" "$reason"
  else
    printf 'unknown|\n'
  fi
}

PROFILE_RESTORE_NEEDED=0
paused_profiles=""

restore_ssh_listener_on_exit() {
  local restore_failed=0
  ssh_listener_restore || { warn "could not restore the yard SSH listener after cancelling stop"; restore_failed=1; }
  if [ "$PROFILE_RESTORE_NEEDED" = 1 ]; then
    "$SCRIPT_DIR/profile-services.sh" --resume "$paused_profiles" || { warn 'could not resume profile owner services'; restore_failed=1; }
  fi
  [ "$restore_failed" = 0 ] || exit 1
}
trap restore_ssh_listener_on_exit EXIT


case "$action" in
  start)
    # shellcheck disable=SC2034 # read by lib-power.sh
    [ "$reconcile" = 1 ] || POWER_NM_USER_READ=1
    power_nm_prepare_reader || die "$POWER_ERROR"
    info "starting $YARD_INSTANCE_NAME"
    power_start_guarded "$INCUS_PROJECT" "$YARD_INSTANCE_NAME" "$BRIDGE" || die "$POWER_ERROR"
    info "waiting for $YARD_INSTANCE_NAME agent"
    incus_wait_yard_agent "instance '$YARD_INSTANCE_NAME' agent did not become ready" "retry '$(yard_cmd_hint) start'" \
      || power_guest_start_failed "$INCUS_PROJECT" "$YARD_INSTANCE_NAME" "$AGENT_WAIT_ERROR" || die "$POWER_ERROR"
    # Cloud-image seeding can replace the QEMU process scoped at first start.
    if [ -n "${VM_CPU_WEIGHT:-}" ]; then
      power_start_guarded "$INCUS_PROJECT" "$YARD_INSTANCE_NAME" "$BRIDGE" || die "$POWER_ERROR"
    fi
    ;;
  stop)
    cur="$(state)"
    if [ "$cur" = RUNNING ]; then
      if [ "$force" = 0 ] && [ "$reconcile" = 0 ]; then
        quiesce_rc=0
        ssh_listener_capture "$YARD_INSTANCE_NAME" || quiesce_rc=$?
        if [ "$quiesce_rc" = 0 ]; then
          ssh_listener_fence || quiesce_rc=4
        fi
        case "$quiesce_rc" in
          0) ;;
          2) die "cannot safely pause new SSH connections: ssh.service KillMode is not 'process'; use '$(yard_cmd_hint) stop --force' only for emergency shutdown" ;;
          *) die "could not pause new SSH connections before checking VS Code; retry, or use '$(yard_cmd_hint) stop --force' for emergency shutdown" ;;
        esac
        # A failed first init can already have installed owner services, so
        # every installed one is paused. In a guest init never provisioned, an
        # owner whose state lives only in the guest has nothing to pause there.
        if power_guest_never_provisioned "$INCUS_PROJECT" "$YARD_INSTANCE_NAME"; then
          NEVER_PROVISIONED=1
          export SUBYARD_GUEST_NEVER_PROVISIONED=1
        fi
        paused_profiles="$("$SCRIPT_DIR/profile-services.sh" --pause)" \
          || die 'could not pause profile owner services before checking SSH sessions'
        [ -z "$paused_profiles" ] || PROFILE_RESTORE_NEEDED=1
        IFS='|' read -r vcstate vcreason <<< "$(vscode_remote_state)"
        # Remote sshd children can briefly outlive any closed transport,
        # including init's login probe when no profile service was paused.
        for _ in {1..10}; do
          [ "$vcstate" = active ] || break
          sleep 0.2
          IFS='|' read -r vcstate vcreason <<< "$(vscode_remote_state)"
        done
        case "$interrupt_sessions:$vcstate" in
          1:active)
            [ -z "$vcreason" ] || printf '%s\n' "$vcreason" >&2
            warn "interrupting active SSH connections to '$SSH_HOST', as approved in the operation plan"
            ;;
          1:unknown)
            warn "could not verify SSH connections in '$SSH_HOST'; stopping as approved in the operation plan"
            ;;
          *:active)
            [ -z "$vcreason" ] || printf '%s\n' "$vcreason" >&2
            ssh_listener_diagnostics
            ssh_listener_restore || warn "could not restore the yard SSH listener after cancelling stop"
            die "An SSH connection is still active in '$SSH_HOST' — close remote clients and shells, then retry. If the SSH agent is unlocked, run '$(yard_cmd_hint) ssh-agent lock'. Use '$(yard_cmd_hint) stop --force' only for emergency shutdown."
            ;;
          *:unknown)
            ssh_listener_restore || warn "could not restore the yard SSH listener after cancelling stop"
            die "could not verify that SSH connections are idle — retry, or use '$(yard_cmd_hint) stop --force' for emergency shutdown"
            ;;
        esac
      elif [ "$reconcile" = 0 ]; then
        warn "--force bypasses the active SSH connection guard"
      fi
      info "stopping $YARD_INSTANCE_NAME"
      if ! power_stop_instance "$INCUS_PROJECT" "$YARD_INSTANCE_NAME"; then
        ssh_listener_restore || warn "could not restore the yard SSH listener after cancelling stop"
        die "could not stop $YARD_INSTANCE_NAME"
      fi
      SSH_LISTENER_RESTORE_NEEDED=0
    else
      info "$YARD_INSTANCE_NAME already stopped (${cur:-unknown})"
    fi
    ;;
  *)
    die "unknown action '$action' (expected: start | stop)"
    ;;
esac
