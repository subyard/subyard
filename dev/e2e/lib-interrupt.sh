# shellcheck shell=bash
# Shared fixture of interrupt-stop.sh and interrupt-walk.sh. The caller sets ROOT and LANE and, once
# it has one, launcher. A test-vms service that the lane installs is named by service_yard,
# an account whose linger it enabled by lingering, and a user manager it started by user_manager.
RUN_ID="${SUBYARD_E2E_RUN_ID:?run through dev/agent-e2e.sh}"
[ "${SUBYARD_E2E_VM:-}" = 1 ] || exit 2
[ -f "$ROOT/.subyard-acceptance/candidate.json" ] || exit 2
STATE="$(mktemp -d /var/tmp/subyard-interrupt.XXXXXX)"
printf '%s\n' "$RUN_ID" > "$STATE/.fixture-run"
NAME="${STATE##*.}"
NAME="stop-${NAME,,}"
launcher='' service_yard='' lingering='' user_manager=''
die() { printf '%s: %s\n' "$LANE" "$*" >&2; exit 1; }
incus() { sudo -n /usr/bin/incus "$@"; }
native_owner() {
  local command
  command=$(python3 -c 'import shlex,sys; print(shlex.join(sys.argv[1:]))' "$@") || return
  sg incus-admin -c "exec $command"
}
yard() { native_owner "$launcher" "$@"; }
cleanup() {
  local original=$? cleanup_exit=0 log
  trap - EXIT
  set +e
  if [ "$original" != 0 ]; then
    for log in "$STATE"/*.log; do
      [ ! -f "$log" ] || { printf '%s\n' "--- $log"; tail -n 40 "$log"; } >&2
    done
  fi
  if [ -x "$launcher" ]; then
    if [ -f "$SUBYARD_CONFIG_HOME/yards/$NAME/config.env" ]; then yard -Y "$NAME" teardown --yes || cleanup_exit=3; fi
    [ -z "$service_yard" ] || yard service remove test-vms --yes || cleanup_exit=3
  fi
  [ -z "$lingering" ] || sudo -n loginctl disable-linger "$lingering" || cleanup_exit=3
  [ -z "$user_manager" ] || sudo -n systemctl stop "$user_manager" || cleanup_exit=3
  if [ "$cleanup_exit" = 0 ] && [ ! -L "$STATE" ] && [ "$(cat "$STATE/.fixture-run" 2>/dev/null)" = "$RUN_ID" ]; then
    sudo -n find "$STATE" -depth -delete || cleanup_exit=3
  fi
  printf '%s: original_exit=%s cleanup_exit=%s\n' "$LANE" "$original" "$cleanup_exit"
  [ "$original" != 0 ] || original=$cleanup_exit
  exit "$original"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

prepare_owner() { # an empty installation of its own on the platform's Incus
  local command storage
  for command in incus jq sudo sg python3 curl; do command -v "$command" >/dev/null || die "$command is required"; done
  sudo -n true || die 'disposable VM requires passwordless root helpers'
  bash "$ROOT/dev/e2e/p0-guest.sh" fixture-platform "$(date +%s)"
  export SUBYARD_KEYS_SYSTEMD_SKIP_ENABLE=1 MIN_DISK_GIB=1
  export SUBYARD_OPERATOR_HOME="$STATE/home" SUBYARD_CONFIG_HOME="$STATE/config" SUBYARD_HOME="$STATE/data"
  export YARD_RUNTIME_ROOT="$STATE/runtime" YARD_BIN_DIR="$STATE/bin" YARD_SHELL_RC="$STATE/bashrc" \
    YARD_LOGIN_RC="$STATE/profile" YARD_RELEASE_CACHE="$STATE/releases"
  storage="$(incus storage get default source)"
  unset STORAGE_PATH
  owner_config="STORAGE_PATH=$(printf %q "$storage")"
  configure_owner
}
configure_owner() {
  install -d -m 0700 "$SUBYARD_OPERATOR_HOME" "$SUBYARD_CONFIG_HOME" "$SUBYARD_HOME"
  (umask 077; printf '%s\n' "$owner_config" > "$SUBYARD_CONFIG_HOME/config.env")
}
configure_yard() { # a container yard without profiles
  install -d -m 0700 "$SUBYARD_CONFIG_HOME/yards/$NAME"
  cat > "$SUBYARD_CONFIG_HOME/yards/$NAME/config.env" <<CONFIG
SSH_PORT=$((35000 + $$ % 10000))
YARD_KIND=container
CODING_TOOL_INTEGRATIONS=
ENVIRONMENT_PROFILES=
HOST_BASE=$STATE/host
RESTRICTED_DISK_PATHS=$STATE/host
FORWARD_SSH_AGENT=0
CONFIG
  chmod 0600 "$SUBYARD_CONFIG_HOME/yards/$NAME/config.env"
}
