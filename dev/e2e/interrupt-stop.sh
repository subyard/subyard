#!/usr/bin/env bash
# Ctrl+C, SIGTERM and a closed terminal during a guest package installation stop all of a
# command, and the same command then finishes. Runs on a disposable VM.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
if [ "${1:-}" = --preflight ]; then
  python3 -B -c 'import ast,sys; ast.parse(open(sys.argv[1]).read())' "$ROOT/dev/e2e/interrupt-command.py"
  bash "$ROOT/tests/guest-work.sh"
  cd "$ROOT"
  go test ./internal/childwork
  exit
fi
RUN_ID="${SUBYARD_E2E_RUN_ID:?run through dev/agent-e2e.sh}"
[ "${SUBYARD_E2E_VM:-}" = 1 ] || exit 2
[ -f "$ROOT/.subyard-acceptance/candidate.json" ] || exit 2
BASELINE=0.42.1
STATE="$(mktemp -d /var/tmp/subyard-interrupt.XXXXXX)"
printf '%s\n' "$RUN_ID" > "$STATE/.fixture-run"
NAME="${STATE##*.}"
NAME="stop-${NAME,,}"
launcher=''
die() { printf 'interrupt-stop: %s\n' "$*" >&2; exit 1; }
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
  if [ -n "$launcher" ]; then
    if [ -f "$SUBYARD_CONFIG_HOME/yards/$NAME/config.env" ]; then yard -Y "$NAME" teardown --yes || cleanup_exit=3; fi
    yard service remove test-vms --yes || cleanup_exit=3
  fi
  if [ "$cleanup_exit" = 0 ] && [ ! -L "$STATE" ] && [ "$(cat "$STATE/.fixture-run" 2>/dev/null)" = "$RUN_ID" ]; then
    sudo -n find "$STATE" -depth -delete || cleanup_exit=3
  fi
  printf 'interrupt-stop: original_exit=%s cleanup_exit=%s\n' "$original" "$cleanup_exit"
  [ "$original" != 0 ] || original=$cleanup_exit
  exit "$original"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

interrupt() { # LOG KIND YARD LEFTOVER_SECONDS COMMAND...
  local log="$STATE/$1.log" kind="$2" name="$3" limit="$4"
  shift 4
  native_owner python3 "$ROOT/dev/e2e/interrupt-command.py" "$kind" "subyard-$name" "yard-$name" "$log" "$limit" \
    -- "$launcher" "$@" || die "$kind during yard $*"
}
reinstall_needed() { # YARD
  # The state dpkg leaves when it is killed at the end of unpacking a new package.
  incus exec "yard-$1" --project "subyard-$1" -- sh -ec '
    test -s /var/lib/subyard/guest-work-running # the interrupted command left its mark
    dpkg --set-selections </dev/null # takes over the journal of the killed dpkg
    sed -i "/^Package: debian-archive-keyring\$/,/^\$/s/^Status: .*/Status: install reinstreq unpacked/" /var/lib/dpkg/status
    [ "$(dpkg-query -W -f "\${db:Status-Abbrev}" debian-archive-keyring)" = iUR ]' || die "cannot cut off a package of yard $1"
}
packages_finished() { # YARD
  local audit
  audit="$(incus exec "yard-$1" --project "subyard-$1" -- dpkg --audit)" || die "cannot read the packages of yard $1"
  [ -z "$audit" ] || die "yard $1 kept unfinished packages"
  incus exec "yard-$1" --project "subyard-$1" -- test ! -e /var/lib/subyard/guest-work-running \
    || die "a finished command left its mark in yard $1"
}

for command in incus jq sudo sg python3 curl; do command -v "$command" >/dev/null || die "$command is required"; done
sudo -n true || die 'disposable VM requires passwordless root helpers'
bash "$ROOT/dev/e2e/p0-guest.sh" fixture-platform "$(date +%s)"
export SUBYARD_KEYS_SYSTEMD_SKIP_ENABLE=1 MIN_DISK_GIB=1
export SUBYARD_OPERATOR_HOME="$STATE/home" SUBYARD_CONFIG_HOME="$STATE/config" SUBYARD_HOME="$STATE/data"
export YARD_RUNTIME_ROOT="$STATE/runtime" YARD_BIN_DIR="$STATE/bin" YARD_SHELL_RC="$STATE/bashrc" \
  YARD_LOGIN_RC="$STATE/profile" YARD_RELEASE_CACHE="$STATE/releases"
install -d -m 0700 "$SUBYARD_OPERATOR_HOME" "$SUBYARD_CONFIG_HOME" "$SUBYARD_HOME"
storage="$(incus storage get default source)"
unset STORAGE_PATH
(umask 077; printf 'STORAGE_PATH=%q\n' "$storage" > "$SUBYARD_CONFIG_HOME/config.env")

IFS=$'\t' read -r installer_sha256 bundle_sha256 < <(awk -F '\t' -v version="$BASELINE" '$1 == version {print $2 "\t" $3}' \
  "$ROOT/dev/e2e/published-upgrade-baselines.tsv") || die "published-upgrade-baselines.tsv has no pin of $BASELINE"
curl -fsSL --proto '=https' --tlsv1.2 --retry 5 --retry-delay 5 --connect-timeout 15 --max-time 180 \
  "https://github.com/Subyard/Subyard/releases/download/v$BASELINE/subyard-install.sh" -o "$STATE/subyard-install.sh"
[ "$(sha256sum "$STATE/subyard-install.sh" | cut -d' ' -f1)" = "$installer_sha256" ] || die 'published installer checksum changed'
native_owner bash "$STATE/subyard-install.sh" --version "$BASELINE" --yes
[ "$(readlink "$YARD_RUNTIME_ROOT/current")" = "releases/$BASELINE-${bundle_sha256:0:12}" ] || die 'published runtime differs from its pin'
launcher="$YARD_BIN_DIR/yard"
yard service install test-vms --yes

# The update activates the candidate and updates the service yard in place. The published controller kills
# the candidate engine at once, so its work ends shortly after the prompt returns.
candidate="$(jq -er .version "$ROOT/.subyard-acceptance/candidate.json")"
export YARD_RELEASE_BASE_URL="file://$ROOT/.subyard-acceptance/release" YARD_RELEASE_VERSION="$candidate"
# Record the installed Incus as an older one, as in staging-reliability.sh, so that the update installs it.
incus exec yard-test-yard --project subyard-test-yard -- bash -euo pipefail -c '
  version="$(dpkg-query -W -f="\${Version}" incus-base)"
  sed -i "s|${version//./\\.}|1:6.0.0-subyard-interrupt|g" /var/lib/dpkg/status' || die 'could not leave an Incus upgrade pending'
service_yard="$(incus config get yard-test-yard volatile.uuid --project subyard-test-yard)"
interrupt update-published int test-yard 30 update --yes
[[ "$(readlink "$YARD_RUNTIME_ROOT/current")" == "releases/$candidate-"* ]] || die 'the candidate was not active yet'
# The repeated update finishes the same service yard.
yard update --yes 2>&1 | tee "$STATE/update-again.log"
[ "$(yard version)" = "yard $candidate" ] || die 'the update did not finish'
[ "$(incus config get yard-test-yard volatile.uuid --project subyard-test-yard)" = "$service_yard" ] \
  || die 'the update replaced the service yard'
packages_finished test-yard
[ "$(incus exec yard-test-yard --project subyard-test-yard -- dpkg-query -W -f='${Version}' incus-base)" != 1:6.0.0-subyard-interrupt ] \
  || die 'the repeated update did not install Incus'
yard -Y test-yard test-vms status --json | jq -e '.status == "ok"' >/dev/null || die 'the updated broker does not answer'
yard service remove test-vms --yes

# From here on the candidate drives every command.
interrupt service-install int test-yard 0 service install test-vms --yes
yard service install test-vms --yes
packages_finished test-yard

yard service remove test-vms --yes
# The second Ctrl+C kills incus exec; the guest then ends the work on its own.
interrupt service-install-twice int-twice test-yard 15 service install test-vms --yes
grep -Fq 'Cleanup skipped.' "$STATE/service-install-twice.log" || die 'the second Ctrl+C did not skip the cleanup'
interrupt service-install-closed hangup test-yard 0 service install test-vms --yes
reinstall_needed test-yard
yard service install test-vms --yes
packages_finished test-yard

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
# Its first start waits in this client, so Ctrl+C always arrives before it.
install -d "$STATE/hold"
cat > "$STATE/hold/incus" <<HOLD
#!/bin/sh
[ "\$1 \$2" != 'start yard-$NAME' ] || { : > '$STATE/init-created.log.held'; exec sleep 600; }
exec /usr/bin/incus "\$@"
HOLD
chmod 0755 "$STATE/hold/incus"
PATH="$STATE/hold:$PATH" interrupt init-created int-created "$NAME" 0 -Y "$NAME" init --yes
last_power="$(incus config get "yard-$NAME" volatile.last_state.power --project "subyard-$NAME")" \
  || die 'the interrupted init left no instance'
[ -z "$last_power" ] || die 'the instance had already started'
# This init first finishes the instance that the interrupted one left behind.
interrupt init term "$NAME" 0 -Y "$NAME" init --yes
grep -Fq 'to continue, run:' "$STATE/init.log" || die 'the stopped command does not name its continuation'
[ -n "$(incus exec "yard-$NAME" --project "subyard-$NAME" -- dpkg --audit)" ] || die 'the stopped init left no package to finish'
yard -Y "$NAME" init --yes 2>&1 | tee "$STATE/init-again.log"
grep -Fq 'finishing an interrupted package installation' "$STATE/init-again.log" || die 'the unfinished packages were not repaired first'
# init leaves a new named yard stopped.
yard -Y "$NAME" start --yes
packages_finished "$NAME"
printf 'evidence: interrupt_stop=PASS seconds=%s\n' "$SECONDS"
