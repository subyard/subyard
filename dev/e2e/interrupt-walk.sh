#!/usr/bin/env bash
# Interrupt yard commands at every change they make in Incus: each repeat must finish the command.
# --removal walks the commands that remove data, and init that is killed. Runs on a disposable VM.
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

install_candidate() {
  configure_owner
  launcher="$(native_owner bash -c '. "$1/tests/helpers/release-candidate.sh"; release_candidate_install "$1" "$2"' _ "$ROOT" "$STATE")"
  configure_yard
}
# A finding does not hide the ones of the later commands: they start from a removed or a new yard.
walk() { # LABEL KIND LEFTOVER_SECONDS NEXT COMMAND...
  local label="$1" kind="$2" limit="$3" next="$4"
  shift 4
  printf 'walk %s: yard %s\n' "$label" "$*"
  if native_owner python3 "$ROOT/dev/e2e/interrupt-command.py" "walk-$kind" "subyard-$NAME" "yard-$NAME" \
    "$STATE/$label.log" "$limit" -- "$launcher" "$@"; then return; fi
  failed+=" $label"
  printf 'FINDING: %s\n' "$label" >&2
  yard -Y "$NAME" teardown --yes || die "cannot clean up after $label"
  [ "$next" = removed ] || yard -Y "$NAME" init --yes || die "cannot continue after $label"
}
converged() { # after init
  yard -Y "$NAME" init --yes > "$STATE/converged.log" 2>&1 || die 'init of a finished yard failed'
  grep -q 'Everything is already set up' "$STATE/converged.log" || die 'init of a finished yard still had work'
  yard check
  yard -Y "$NAME" security
}
removed() { # after teardown
  ! incus project show "subyard-$NAME" >/dev/null 2>&1 || die 'the removed yard left its project'
  yard -Y "$NAME" teardown --yes
}

prepare_owner
install_candidate
if [ "${1:-}" != --removal ]; then
  walk init int 0 present -Y "$NAME" init --yes
  converged
  yard -Y "$NAME" start --yes
  walk stop int 0 present -Y "$NAME" stop --yes
  walk start int 0 present -Y "$NAME" start --yes
  walk teardown-keep-data int 0 removed -Y "$NAME" teardown --keep-data --yes
  yard -Y "$NAME" init --yes # over the kept data
  converged
  walk teardown int 0 removed -Y "$NAME" teardown --yes
  removed
else
  yard -Y "$NAME" init --yes
  yard -Y "$NAME" start --yes
  install -d "$STATE/host/copy"
  git -C "$STATE/host/copy" init -q
  printf 'kept\n' > "$STATE/host/copy/file"
  yard -Y "$NAME" sync "$STATE/host/copy" --name copy --yes
  walk cleanup-hard int 0 present -Y "$NAME" cleanup --hard --yes
  [[ "$failed" = *cleanup-hard* ]] || {
    yard -Y "$NAME" start --yes
    [ "$(incus exec "yard-$NAME" --project "subyard-$NAME" -- cat /srv/workspaces/copy/src/file)" = kept ] \
      || die 'cleanup --hard lost a project file'
  }
  # Near its end the removal deletes its own launcher and names a yard on PATH to continue.
  PATH="$PATH:$ROOT/.subyard-acceptance/runtime/bin" walk teardown-full int 0 removed teardown --full --yes
  ! incus project show "subyard-$NAME" >/dev/null 2>&1 || die 'full removal left the project'
  [ ! -e "$SUBYARD_HOME.uninstall" ] || die 'full removal left its recovery directory'
  install_candidate
  walk init-killed kill 900 present -Y "$NAME" init --yes
  converged
fi
[ -z "$failed" ] || die "commands whose repeat did not finish:$failed"
printf 'evidence: interrupt_walk%s=PASS seconds=%s\n' "${1:-}" "$SECONDS"
