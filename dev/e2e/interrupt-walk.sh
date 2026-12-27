#!/usr/bin/env bash
# Interrupt yard commands at every change they make in Incus: each repeat must finish the command.
# --removal walks the commands that remove data. Runs on a disposable VM.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
if [ "${1:-}" = --preflight ]; then
  python3 -B -c 'import ast,sys; ast.parse(open(sys.argv[1]).read())' "$ROOT/dev/e2e/interrupt-command.py"
  exit
fi
case "$#:${1:-}" in 0:|1:--removal) ;; *) printf 'usage: interrupt-walk.sh [--removal]\n' >&2; exit 2 ;; esac
LANE=interrupt-walk
# shellcheck source=dev/e2e/lib-interrupt.sh
. "$ROOT/dev/e2e/lib-interrupt.sh"
failed=''

# A finding does not hide the ones of the later commands: they start from a removed or a new yard.
walk() { # LABEL NEXT CHECK COMMAND... : NEXT is the state to continue from after a finding
  local label="$1" next="$2" check="$3"
  shift 3
  printf 'walk %s: yard %s\n' "$label" "$*"
  if native_owner python3 "$ROOT/dev/e2e/interrupt-command.py" walk "subyard-$NAME" "yard-$NAME" \
    "$STATE/$label.log" 0 -- "$launcher" "$@" && ("$check"); then return; fi
  failed+=" $label"
  printf 'FINDING: %s\n' "$label" >&2
  yard -Y "$NAME" teardown --yes || die "cannot clean up after $label"
  [ "$next" = removed ] || yard -Y "$NAME" init --yes || die "cannot continue after $label"
  [ "$next" != running ] || yard -Y "$NAME" start --yes || die "cannot continue after $label"
}
# The checks run in a condition, where set -e is off: each step names its failure.
facts() {
  local path
  for path in 'projects?recursion=1' 'instances?recursion=1&all-projects=true' 'network-acls?recursion=1' \
    'storage-pools/default/volumes?recursion=1&all-projects=true'; do
    incus query "/1.0/$path" || return
  done | jq -S 'walk(if type == "array" then sort else . end)'
}
unchanged() { # COMMAND... : one more repeat of a finished command
  local before after
  before="$(facts)" || die 'cannot read the Incus state'
  yard -Y "$NAME" "$@" --yes || die "a repeat of the finished $* failed"
  after="$(facts)" || die 'cannot read the Incus state'
  [ "$before" = "$after" ] || { diff <(printf '%s\n' "$before") <(printf '%s\n' "$after") >&2; die "a repeat of the finished $* changed Incus"; }
}
power() { # STATUS INTENT
  incus query "/1.0/instances/yard-$NAME?project=subyard-$NAME" \
    | jq -e --arg status "$1" --arg intent "$2" '.status == $status and .config["user.subyard.desired_power"] == $intent' >/dev/null \
    || die "the yard is not $2 with that intent recorded"
}
stopped() { power Stopped stopped; unchanged stop; }
running() { power Running running; ready; unchanged start; }
ready() { yard -Y "$NAME" shell -- true || die 'the started yard is not ready'; }
data_kept() { # its project stays, because it holds the volume
  local instances
  instances="$(incus list --project "subyard-$NAME" -f csv -c n)" || die 'the project of the kept data is gone'
  [ -z "$instances" ] || die 'the removed yard left its instance'
  unchanged teardown --keep-data
}
converged() {
  yard -Y "$NAME" init --yes > "$STATE/converged.log" 2>&1 || die 'init of a finished yard failed'
  grep -q 'Everything is already set up' "$STATE/converged.log" || die 'init of a finished yard still had work'
  yard check || die 'check failed'
  yard -Y "$NAME" security || die 'security failed'
}
removed() {
  ! incus project show "subyard-$NAME" >/dev/null 2>&1 || die 'the removed yard left its project'
  yard -Y "$NAME" teardown --yes || die 'teardown of a removed yard failed'
}
copy_kept() {
  yard -Y "$NAME" start --yes || die 'cannot start the yard after cleanup --hard'
  [ "$(in_yard cat /srv/workspaces/copy/src/file)" = kept ] || die 'cleanup --hard lost a project file'
  local volumes
  volumes="$(incus query '/1.0/storage-pools/default/volumes?recursion=1&all-projects=true' | jq -r '.[].name')" || die 'cannot read the volumes'
  ! grep -E '^(subyard-cleanup|cleanup-restore)-' <<< "$volumes" >&2 || die 'cleanup --hard left a backup volume'
  ! compgen -G "$SUBYARD_HOME/cleanup/*/journal.json" >&2 || die 'cleanup --hard left its journal'
}
all_removed() {
  ! incus project show "subyard-$NAME" >/dev/null 2>&1 || die 'full removal left the project'
  [ ! -e "$SUBYARD_HOME.uninstall" ] || die 'full removal left its recovery directory'
}
in_yard() { incus exec "yard-$NAME" --project "subyard-$NAME" -- "$@"; }

prepare_owner
launcher="$(native_owner bash -c '. "$1/tests/helpers/release-candidate.sh"; release_candidate_install "$1" "$2"' _ "$ROOT" "$STATE")"
configure_yard
if [ "${1:-}" != --removal ]; then
  walk init present converged -Y "$NAME" init --yes
  yard -Y "$NAME" start --yes
  walk stop present stopped -Y "$NAME" stop --yes
  walk start running running -Y "$NAME" start --yes
  in_yard sh -c 'printf kept > /srv/interrupt-walk'
  walk teardown-keep-data removed data_kept -Y "$NAME" teardown --keep-data --yes
  yard -Y "$NAME" init --yes # over the kept data
  converged
  yard -Y "$NAME" start --yes
  [[ "$failed" = *keep-data* ]] || [ "$(in_yard cat /srv/interrupt-walk)" = kept ] || die 'teardown --keep-data lost a file'
  walk teardown removed removed -Y "$NAME" teardown --yes
else
  yard -Y "$NAME" init --yes
  yard -Y "$NAME" start --yes
  install -d "$STATE/copy"
  git -C "$STATE/copy" init -q
  printf 'kept\n' > "$STATE/copy/file"
  yard -Y "$NAME" sync "$STATE/copy" --name copy --yes
  walk cleanup-hard removed copy_kept -Y "$NAME" cleanup --hard --yes
  [ -z "$failed" ] || die 'cleanup --hard did not finish; its journal refuses the full removal'
  # Full removal stops the operator's user services, as in full-uninstall.sh.
  if [ ! -e "/var/lib/systemd/linger/$(id -un)" ]; then
    systemctl is-active --quiet "user@$(id -u).service" || user_manager="user@$(id -u).service"
    lingering="$(id -un)"
    sudo -n loginctl enable-linger "$lingering"
  fi
  sudo -n systemctl start "user@$(id -u).service"
  XDG_RUNTIME_DIR="/run/user/$(id -u)"
  export XDG_RUNTIME_DIR
  # Near its end the removal deletes its own launcher and names a yard on PATH to continue.
  PATH="$PATH:$ROOT/.subyard-acceptance/runtime/bin" walk teardown-full removed all_removed teardown --full --yes
fi
[ -z "$failed" ] || die "commands whose repeat did not finish:$failed"
printf 'evidence: interrupt_walk%s=PASS seconds=%s\n' "${1:-}" "$SECONDS"
